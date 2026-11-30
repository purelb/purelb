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
	"net"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/cnisock"
)

// The injected probe is the plugin's datagram as a pod sends it to its
// host-side device: its MACs, addresses, the probe's port and payload, and
// checksums that verify (a CNI may drop a bad one; forwarding doesn't check).
func TestProbeFrame(t *testing.T) {
	host, pod := [6]byte{0xee, 0xee, 0xee, 0xee, 0xee, 0xee}, [6]byte{2, 0, 0, 0, 0, 5}
	verifies := func(b []byte) bool { return foldSum(b) == 0xffff || foldSum(b) == 0 }
	for _, tc := range []struct {
		src, dst netip.Addr
		ethType  uint16
		ipLen    int
	}{
		{netip.MustParseAddr("10.1.0.5"), cnisock.ProbeV4, unix.ETH_P_IP, 20},
		{netip.MustParseAddr("fd04::5"), cnisock.ProbeV6, unix.ETH_P_IPV6, 40},
	} {
		f := probeFrame(host, pod, tc.src, tc.dst, 50000)
		assert.Equal(t, host[:], f[0:6], tc.src.String())
		assert.Equal(t, pod[:], f[6:12])
		assert.Equal(t, tc.ethType, binary.BigEndian.Uint16(f[12:]))
		ip, udp := f[14:14+tc.ipLen], f[14+tc.ipLen:]
		if tc.src.Is4() {
			assert.True(t, verifies(ip), "IPv4 header checksum")
			assert.Equal(t, tc.src.AsSlice(), ip[12:16])
			assert.Equal(t, tc.dst.AsSlice(), ip[16:20])
		} else {
			assert.Equal(t, tc.src.AsSlice(), ip[8:24])
			assert.Equal(t, tc.dst.AsSlice(), ip[24:40])
		}
		assert.Equal(t, uint16(cnisock.ProbePort), binary.BigEndian.Uint16(udp[2:]))
		assert.Equal(t, cnisock.ProbePayload, udp[8:])
		assert.NotZero(t, binary.BigEndian.Uint16(udp[6:]), "a UDP checksum, not none")
		pseudo := append(append(tc.src.AsSlice(), tc.dst.AsSlice()...), 0, unix.IPPROTO_UDP, byte(len(udp)>>8), byte(len(udp)))
		assert.True(t, verifies(append(pseudo, udp...)), "UDP checksum")
	}
}

// The injected probe's frame goes where the pod sends its own: a routed
// veth's own MAC; through a bridge (or OVS), the host device holding the
// pod's subnet (flannel's cni0, Antrea's antrea-gw0), in each family.
func TestNetnsGatewayMAC(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "node")
	pod := newHost(t, "pod")
	for _, v := range []string{"vrouted", "vbridged"} {
		require.NoError(t, h.nl.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: v}, PeerName: "eth-" + v,
			PeerNamespace: netlink.NsFd(pod.ns)}))
	}
	require.NoError(t, h.nl.LinkAdd(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "cni0"}}))
	br, bridged, routed := h.link(t, "cni0"), h.link(t, "vbridged"), h.link(t, "vrouted")
	// Its own MAC, as a CNI's gateway has: a bridge left without one takes
	// its port's, which would hide the difference.
	require.NoError(t, h.nl.LinkSetHardwareAddr(br, net.HardwareAddr{0x02, 0, 0, 0, 0, 0x01}))
	require.NoError(t, h.nl.LinkSetMaster(bridged, br))
	require.NotEqual(t, h.link(t, "cni0").Attrs().HardwareAddr, h.link(t, "vbridged").Attrs().HardwareAddr)
	for _, a := range []string{"10.1.0.1/24", "fd01::1/64"} {
		addr, err := netlink.ParseAddr(a)
		require.NoError(t, err)
		addr.Flags = unix.IFA_F_NODAD
		require.NoError(t, h.nl.AddrAdd(br, addr))
	}
	mac := func(l netlink.Link) [6]byte { return [6]byte(h.link(t, l.Attrs().Name).Attrs().HardwareAddr) }
	got := func(ifindex int, src string) ([6]byte, error) {
		var m [6]byte
		var gerr error
		require.NoError(t, h.in(func() error {
			m, gerr = gatewayMAC(ifindex, netip.MustParseAddr(src))
			return nil
		}))
		return m, gerr
	}
	m, err := got(routed.Attrs().Index, "10.1.0.5")
	require.NoError(t, err)
	assert.Equal(t, mac(routed), m, "a routed veth answers for the gateway")
	for _, src := range []string{"10.1.0.5", "fd01::5"} {
		m, err = got(bridged.Attrs().Index, src)
		require.NoError(t, err)
		assert.Equal(t, mac(br), m, "through the bridge, %s", src)
	}
	_, err = got(bridged.Attrs().Index, "10.9.0.5")
	assert.ErrorContains(t, err, "no host device has", "no gateway for that subnet")
}
