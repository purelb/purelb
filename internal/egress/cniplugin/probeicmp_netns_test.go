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
	"fmt"
	"net"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/cnisock"
)

// An ICMP error a router returns for the first probe datagram (the
// TEST-NET destination refused upstream: the stage bypassed, the datagram
// out of the node) doesn't count the family unsent: the probe sends from an
// unconnected socket, which ICMP errors don't reach. Both an unreachable
// route (a non-fatal error) and a prohibit route (administratively
// prohibited: fatal, which a connected socket's next write returned).
func TestNetnsProbeIgnoresICMPErrors(t *testing.T) {
	for _, rtype := range []int{unix.RTN_UNREACHABLE, unix.RTN_PROHIBIT} {
		t.Run(map[int]string{unix.RTN_UNREACHABLE: "unreachable", unix.RTN_PROHIBIT: "prohibit"}[rtype], func(t *testing.T) {
			probeICMPCase(t, rtype)
		})
	}
}

func probeICMPCase(t *testing.T, rtype int) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	require.NoError(t, err)
	defer orig.Close()
	pname, gname := fmt.Sprintf("purelb-probe-p-%d", os.Getpid()), fmt.Sprintf("purelb-probe-g-%d", os.Getpid())
	pod, err := netns.NewNamed(pname)
	if err != nil {
		if os.Getenv("PURELB_NETNS_TESTS") == "required" {
			t.Fatalf("creating a network namespace: %v", err)
		}
		t.Skipf("creating a network namespace: %v", err)
	}
	defer func() { _ = netns.DeleteNamed(pname) }()
	defer pod.Close()
	gw, err := netns.NewNamed(gname) // now in gw
	require.NoError(t, err)
	defer func() { _ = netns.DeleteNamed(gname) }()
	defer gw.Close()

	// gw: forwards, and has no route to the probe's destination but an
	// unreachable one, so it answers with ICMP host unreachable.
	require.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "gw0"}, PeerName: "eth0",
		PeerNamespace: netlink.NsFd(int(pod))}))
	g0, err := netlink.LinkByName("gw0")
	require.NoError(t, err)
	addr, _ := netlink.ParseAddr("10.244.2.1/24")
	require.NoError(t, netlink.AddrAdd(g0, addr))
	require.NoError(t, netlink.LinkSetUp(g0))
	require.NoError(t, os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644))
	require.NoError(t, netlink.RouteAdd(&netlink.Route{Dst: &net.IPNet{IP: net.IPv4(198, 51, 100, 0), Mask: net.CIDRMask(24, 32)},
		Type: rtype}))

	require.NoError(t, netns.Set(pod))
	lo, err := netlink.LinkByName("lo")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(lo))
	e0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	addr, _ = netlink.ParseAddr("10.244.2.9/24")
	require.NoError(t, netlink.AddrAdd(e0, addr))
	require.NoError(t, netlink.LinkSetUp(e0))
	require.NoError(t, netlink.RouteAdd(&netlink.Route{Gw: net.ParseIP("10.244.2.1")}))
	require.NoError(t, netns.Set(orig))

	sent, err := sendProbe("/var/run/netns/"+pname, []string{"10.244.2.9"})
	t.Logf("sent %v, error %v (probe to %s)", sent, err, cnisock.ProbeV4)
	assert.NoError(t, err)
	assert.Equal(t, []string{"10.244.2.9"}, sent, "the datagrams left: the family is sent")
}
