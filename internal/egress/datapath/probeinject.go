// Copyright 2026 Acnodal Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package datapath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/cnisock"
)

// xdpMd is the kernel's struct xdp_md, a test run's context.
type xdpMd struct {
	Data, DataEnd, DataMeta, IngressIfindex, RxQueueIndex, EgressIfindex uint32
}

// InjectProbe makes the stage probe's datagrams arrive on dev, a pod's
// host-side device, as the pod's own from each of srcs (design 6.1; user
// decision 2026-11-21): for a pod already running when a policy selected
// it, whose sandbox's ADD never asked the plugin to probe. A test run of a
// program that passes every frame, in live-frames mode, has the kernel
// receive each frame on dev: tcx ingress (the CNI's programs, pl_pod_tag),
// then the bridge or routing and netfilter, as the pod's packets take.
// Each frame goes to the pod's gateway (gatewayMAC). Measured to take the
// pod's path on Calico eBPF (natOutgoing on and off), Cilium veth with eBPF
// host routing, a flannel bridge and Antrea's OVS. Not for netkit:
// its peer's programs run as the pod transmits, before the host side
// receives. Needs CAP_BPF and CAP_NET_ADMIN only.
func InjectProbe(dev PodDevice, srcs []netip.Addr) error {
	if dev.Kind == "netkit" {
		return errors.New("a netkit device's peer programs would be skipped")
	}
	if dev.MAC == ([6]byte{}) {
		return fmt.Errorf("%s: the pod's MAC isn't known", dev.Name)
	}
	prog, err := ebpf.NewProgram(&ebpf.ProgramSpec{Type: ebpf.XDP, License: "Apache-2.0",
		Instructions: asm.Instructions{asm.Mov.Imm(asm.R0, 2 /* XDP_PASS */), asm.Return()}})
	if err != nil {
		return fmt.Errorf("loading the probe's program: %w", err)
	}
	defer prog.Close()
	sport := uint16(49152 + rand.IntN(16384)) // one flow per family, as a socket's
	for _, src := range srcs {
		dst := cnisock.ProbeV4
		if src.Is6() {
			dst = cnisock.ProbeV6
		}
		gw, err := gatewayMAC(dev.Ifindex, src)
		if err != nil {
			return err
		}
		f := probeFrame(gw, dev.MAC, src, dst, sport)
		for range cnisock.ProbeDatagrams {
			if _, err := prog.Run(&ebpf.RunOptions{Data: f, Repeat: 1, Flags: unix.BPF_F_TEST_XDP_LIVE_FRAMES,
				Context: xdpMd{DataEnd: uint32(len(f)), IngressIfindex: uint32(dev.Ifindex)}}); err != nil {
				return fmt.Errorf("injecting the probe on %s: %w", dev.Name, err)
			}
		}
	}
	return nil
}

// gatewayMAC is the MAC a pod at src on the host-side device ifindex sends
// its traffic leaving the pod network to, as the frame must carry it: a
// device on a bridge or OVS reaches the gateway through it, the host device
// with an address whose subnet holds src (flannel's cni0, Antrea's
// antrea-gw0; measured: to the veth's own MAC OVS dropped every frame); a
// routed CNI's veth answers for the gateway itself (Calico, Cilium).
func gatewayMAC(ifindex int, src netip.Addr) ([6]byte, error) {
	var mac [6]byte
	dev, err := netlink.LinkByIndex(ifindex)
	if err != nil {
		return mac, err
	}
	gw := dev
	if dev.Attrs().MasterIndex > 0 {
		gw = nil
		addrs, err := netlink.AddrList(nil, map[bool]int{true: netlink.FAMILY_V4, false: netlink.FAMILY_V6}[src.Is4()])
		if err != nil {
			return mac, err
		}
		for _, a := range addrs {
			p, ok := netip.AddrFromSlice(a.IP)
			if !ok || a.LinkIndex == ifindex {
				continue
			}
			ones, _ := a.Mask.Size()
			if netip.PrefixFrom(p.Unmap(), ones).Contains(src) {
				if gw, err = netlink.LinkByIndex(a.LinkIndex); err != nil {
					return mac, err
				}
				break
			}
		}
		if gw == nil {
			return mac, fmt.Errorf("%s is on a bridge, and no host device has %s's subnet", dev.Attrs().Name, src)
		}
	}
	if len(gw.Attrs().HardwareAddr) != 6 {
		return mac, fmt.Errorf("%s has no Ethernet address", gw.Attrs().Name)
	}
	return [6]byte(gw.Attrs().HardwareAddr), nil
}

// probeFrame is a probe datagram from src to dst as the pod at srcMAC sends
// it to its host-side device at dstMAC.
func probeFrame(dstMAC, srcMAC [6]byte, src, dst netip.Addr, sport uint16) []byte {
	udp := make([]byte, 8+len(cnisock.ProbePayload))
	binary.BigEndian.PutUint16(udp[0:], sport)
	binary.BigEndian.PutUint16(udp[2:], cnisock.ProbePort)
	binary.BigEndian.PutUint16(udp[4:], uint16(len(udp)))
	copy(udp[8:], cnisock.ProbePayload)
	eth := append(append(dstMAC[:], srcMAC[:]...), 0, 0)
	pseudo := append(append(src.AsSlice(), dst.AsSlice()...), 0, unix.IPPROTO_UDP, byte(len(udp)>>8), byte(len(udp)))
	binary.BigEndian.PutUint16(udp[6:], foldSum(append(pseudo, udp...)))
	var ip []byte
	if src.Is4() {
		binary.BigEndian.PutUint16(eth[12:], unix.ETH_P_IP)
		ip = make([]byte, 20)
		ip[0], ip[8], ip[9] = 0x45, 64, unix.IPPROTO_UDP
		binary.BigEndian.PutUint16(ip[2:], uint16(len(ip)+len(udp)))
		copy(ip[12:], src.AsSlice())
		copy(ip[16:], dst.AsSlice())
		binary.BigEndian.PutUint16(ip[10:], foldSum(ip))
	} else {
		binary.BigEndian.PutUint16(eth[12:], unix.ETH_P_IPV6)
		ip = make([]byte, 40)
		ip[0], ip[6], ip[7] = 0x60, unix.IPPROTO_UDP, 64
		binary.BigEndian.PutUint16(ip[4:], uint16(len(udp)))
		copy(ip[8:], src.AsSlice())
		copy(ip[24:], dst.AsSlice())
	}
	return append(append(eth, ip...), udp...)
}

// foldSum is the Internet checksum of b (RFC 1071); never 0, which UDP
// reserves for none.
func foldSum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	if c := ^uint16(sum); c != 0 {
		return c
	}
	return 0xffff
}
