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

package cniplugin

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/cnisock"
)

const probeGap = 50 * time.Millisecond

// sendProbe sends cnisock.ProbeDatagrams probe datagrams from each of ips, inside the network
// namespace at netnsPath, and returns the addresses it sent from.
func sendProbe(netnsPath string, ips []string) ([]string, error) {
	target, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", netnsPath, err)
	}
	defer target.Close()
	// The namespace belongs to the thread: keep this goroutine on it, and
	// let the thread go only once it is back in its own.
	runtime.LockOSThread()
	orig, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		return nil, err
	}
	defer orig.Close()
	if err := netns.Set(target); err != nil {
		runtime.UnlockOSThread()
		return nil, fmt.Errorf("entering %s: %w", netnsPath, err)
	}
	defer func() {
		if netns.Set(orig) == nil {
			runtime.UnlockOSThread()
		}
	}()
	var sent []string
	var errs []error
	for _, s := range ips {
		ip, err := netip.ParseAddr(s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		to := cnisock.ProbeV4
		if ip.Is6() {
			to = cnisock.ProbeV6
		}
		// Unconnected: an ICMP error for one datagram (a firewall's reject
		// past a bypassed stage) would fail a connected socket's next write,
		// counting the family unsent though its datagrams left.
		conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: ip.AsSlice()})
		if err == nil {
			dst := &net.UDPAddr{IP: to.AsSlice(), Port: cnisock.ProbePort}
			// A few, apart: "never forwarded" switches the node to the eBPF
			// stage, so one datagram lost mustn't say so (user decision
			// 2026-11-03).
			for i := range cnisock.ProbeDatagrams {
				if i > 0 {
					time.Sleep(probeGap)
				}
				if _, werr := conn.WriteToUDP(cnisock.ProbePayload, dst); werr != nil {
					err = werr
				}
			}
			_ = conn.Close()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("from %s: %w", s, err))
			continue
		}
		sent = append(sent, s)
	}
	return sent, errors.Join(errs...)
}

// hostDevice is the host-side index of the pod's interface ifName in the
// network namespace at netnsPath: its veth's or netkit's peer (IFLA_LINK),
// 0 when it is neither, its peer is in the same namespace, or it can't be
// read. The agent reads that device's peer for the pod's addresses, so a
// wrong index costs it one read, nothing more.
func hostDevice(netnsPath, ifName string) int {
	ns, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return 0
	}
	defer ns.Close()
	h, err := netlink.NewHandleAt(ns, unix.NETLINK_ROUTE)
	if err != nil {
		return 0
	}
	defer h.Close()
	l, err := h.LinkByName(ifName)
	if err != nil {
		return 0
	}
	if t := l.Type(); t != "veth" && t != "netkit" {
		return 0
	}
	if a := l.Attrs(); a.NetNsID >= 0 {
		return a.ParentIndex
	}
	return 0
}

// netnsAddrs are the global addresses on the pod's interface ifName in the
// network namespace at netnsPath, for a primary whose result gives the pod
// none (#25); none when they can't be read.
func netnsAddrs(netnsPath, ifName string) []string {
	ns, err := netns.GetFromPath(netnsPath)
	if err != nil {
		return nil
	}
	defer ns.Close()
	h, err := netlink.NewHandleAt(ns, unix.NETLINK_ROUTE)
	if err != nil {
		return nil
	}
	defer h.Close()
	l, err := h.LinkByName(ifName)
	if err != nil {
		return nil
	}
	addrs, err := h.AddrList(l, netlink.FAMILY_ALL)
	if err != nil {
		return nil
	}
	var ips []string
	for _, a := range addrs {
		if a.IP.IsGlobalUnicast() {
			ips = append(ips, a.IP.String())
		}
	}
	return ips
}

// sysNet is where sysfs lists the host's network devices (tests use their
// own).
var sysNet = "/sys/class/net"

// fromResult picks, from the primary's result, the pod's host-side device
// and the MAC of the pod's own interface (ifName), without netlink (each
// read takes RTNL, which a burst of pods contends for): the host side is
// an entry with no sandbox whose device links to another one, as a veth or
// netkit links to its peer (sysfs iflink differs from ifindex; a bridge's
// doesn't), its index read from sysfs; the MAC is the pod interface's
// entry's. 0 and a zero MAC when the result doesn't say (Cilium's lists
// only the pod's interface): the device is then read from the pod's
// namespace (hostDevice), and the agent reads the MAC.
func fromResult(prev types.Result, ifName string) (int, [6]byte) {
	var mac [6]byte
	r, err := current.NewResultFromResult(prev)
	if err != nil {
		return 0, mac
	}
	host := 0
	for _, i := range r.Interfaces {
		switch {
		case i.Sandbox != "" && i.Name == ifName:
			if hw, err := net.ParseMAC(i.Mac); err == nil && len(hw) == 6 {
				copy(mac[:], hw)
			}
		case i.Sandbox == "" && host == 0 && i.Name != "" && !strings.Contains(i.Name, "/"):
			idx, err1 := sysInt(i.Name, "ifindex")
			link, err2 := sysInt(i.Name, "iflink")
			if err1 == nil && err2 == nil && idx > 0 && link != idx {
				host = idx
			}
		}
	}
	return host, mac
}

// sysInt reads device dev's integer attribute attr from sysfs.
func sysInt(dev, attr string) (int, error) {
	b, err := os.ReadFile(filepath.Join(sysNet, dev, attr))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}
