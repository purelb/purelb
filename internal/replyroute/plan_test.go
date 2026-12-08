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

package replyroute

import (
	"net"
	"net/netip"
	"testing"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const eth0, eth1 = 2, 3

func def(link int, gw string, metric int) netlink.Route {
	return netlink.Route{LinkIndex: link, Gw: net.ParseIP(gw), Priority: metric, Type: unix.RTN_UNICAST}
}

func subnet(link int, cidr string) netlink.Route {
	_, n, _ := net.ParseCIDR(cidr)
	return netlink.Route{LinkIndex: link, Dst: n, Type: unix.RTN_UNICAST}
}

// The node the steering was measured on: eth1 holds the default route
// (metric 100), eth0 a second one (metric 200).
var (
	main4 = []netlink.Route{def(eth1, "192.0.2.1", 100), def(eth0, "198.51.100.1", 200),
		subnet(eth0, "198.51.100.0/24"), subnet(eth1, "192.0.2.0/24")}
	main6 = []netlink.Route{def(eth1, "fe80::1", 100), def(eth0, "fe80::2", 200)}
)

func TestPlan(t *testing.T) {
	want := map[netip.Addr]VIP{
		netip.MustParseAddr("198.51.100.200"): {eth0, "eth0"},
		netip.MustParseAddr("198.51.100.201"): {eth0, "eth0"},
		netip.MustParseAddr("192.0.2.200"):    {eth1, "eth1"},
		netip.MustParseAddr("2001:db8::200"):  {eth0, "eth0"},
	}
	status, gws := plan(want, main4, main6)
	assert.Equal(t, Status{Ifname: "eth0", Via: "198.51.100.1", VIPs: 2}, status[Key{eth0, false}])
	assert.True(t, status[Key{eth0, false}].Steered())
	assert.Equal(t, Status{Ifname: "eth1", Default: true, VIPs: 1}, status[Key{eth1, false}], "the default route's interface: nothing to steer")
	assert.Equal(t, Status{Ifname: "eth0", Via: "fe80::2", VIPs: 1}, status[Key{eth0, true}], "IPv6 alike")
	require.Len(t, gws, 2)
	assert.Equal(t, eth0, gws[Key{eth0, false}].LinkIndex)

	// No default out of the interface.
	status, gws = plan(want, main4[:1], main6[:1])
	assert.Equal(t, ReasonNoGateway, status[Key{eth0, false}].Reason)
	assert.Equal(t, ReasonNoGateway, status[Key{eth0, true}].Reason)
	assert.False(t, status[Key{eth0, false}].Steered())
	assert.Empty(t, gws)

	// A family with no default route at all has nothing to steer from.
	status, _ = plan(want, main4, nil)
	assert.True(t, status[Key{eth0, true}].Default)
}

func TestDefaultIfacesMultipath(t *testing.T) {
	mp := netlink.Route{Priority: 100, Type: unix.RTN_UNICAST, MultiPath: []*netlink.NexthopInfo{
		{LinkIndex: eth0, Gw: net.ParseIP("198.51.100.1")}, {LinkIndex: eth1, Gw: net.ParseIP("192.0.2.1")}}}
	assert.Equal(t, map[int]bool{eth0: true, eth1: true}, defaultIfaces([]netlink.Route{mp}), "every hop of the lowest-metric default")
	assert.Equal(t, map[int]bool{eth1: true}, defaultIfaces(main4))
	gw, ok := gatewayRoute([]netlink.Route{mp}, eth0)
	require.True(t, ok)
	assert.Empty(t, gw.MultiPath, "only the interface's own hop, as a plain route")
	assert.Equal(t, "198.51.100.1", gw.Gw.String())
	assert.Equal(t, eth0, gw.LinkIndex)
}

func TestGatewayRoute(t *testing.T) {
	onlink := def(eth0, "198.51.100.1", 300)
	onlink.Flags = unix.RTNH_F_ONLINK
	gw, ok := gatewayRoute([]netlink.Route{onlink, def(eth0, "198.51.100.9", 400), def(eth1, "192.0.2.1", 100)}, eth0)
	require.True(t, ok)
	assert.Equal(t, "198.51.100.1", gw.Gw.String(), "the lowest metric out of the interface")
	assert.Equal(t, unix.RTNH_F_ONLINK, gw.Flags, "onlink is kept")
	_, ok = gatewayRoute([]netlink.Route{{LinkIndex: eth0, Type: unix.RTN_UNICAST}}, eth0)
	assert.False(t, ok, "a device default route has no gateway to copy")

	r := tableRoute(gw, false, TableBase+3)
	assert.Equal(t, TableBase+3, r.Table)
	assert.Equal(t, "0.0.0.0/0", r.Dst.String())
	r = tableRoute(def(eth0, "fe80::2", 200), true, TableBase)
	assert.Equal(t, "::/0", r.Dst.String())
	assert.Equal(t, unix.AF_INET6, r.Family)
}

func TestNumber(t *testing.T) {
	n := number(map[int]int{eth1: 1}, []int{eth0, eth1, 7})
	assert.Equal(t, map[int]int{eth1: 1, eth0: 0, 7: 2}, n, "kept numbers stay, new ones take the lowest free")
	n = number(n, []int{7})
	assert.Equal(t, map[int]int{7: 2}, n, "an interface no longer steered frees its number")
	var many []int
	for i := range MaxInterfaces + 1 {
		many = append(many, 100+i)
	}
	assert.Len(t, number(nil, many), MaxInterfaces)
}

func TestRulesOwned(t *testing.T) {
	for _, shift := range []uint8{0, 8, 16, 24} {
		for _, r := range rules(4, true, shift) {
			back, ok := owned(*r.netlink(), true)
			require.True(t, ok, "%+v", r)
			assert.Equal(t, r, back)
		}
	}
	rs := rules(0, false, 0)
	assert.Equal(t, []rule{
		{false, PrefLocal, 0xc1, 0xff, unix.RT_TABLE_LOCAL},
		{false, PrefMain, 0xc1, 0xff, unix.RT_TABLE_MAIN},
		{false, PrefTable, 0xc1, 0xff, TableBase},
	}, rs)
	assert.Equal(t, 0, rs[1].netlink().SuppressPrefixlen)
	assert.Equal(t, -1, rs[2].netlink().SuppressPrefixlen)

	// Not steering's: egress's pool rule, another mask, a value egress uses,
	// main without suppress_prefixlength, a table outside the range.
	mask := uint32(0xff)
	for _, r := range []netlink.Rule{
		{Priority: 81, Mark: 0x81, Mask: &mask, Table: 7900, SuppressPrefixlen: -1},
		{Priority: PrefTable, Mark: 0xc1, Mask: ptr(0xf0), Table: TableBase, SuppressPrefixlen: -1},
		{Priority: PrefTable, Mark: 0xc0, Mask: &mask, Table: TableBase, SuppressPrefixlen: -1},
		{Priority: PrefMain, Mark: 0xc1, Mask: &mask, Table: unix.RT_TABLE_MAIN, SuppressPrefixlen: -1},
		{Priority: PrefTable, Mark: 0xc1, Mask: &mask, Table: 7900, SuppressPrefixlen: -1},
		{Priority: PrefTable, Mark: 0xc1, Table: TableBase, SuppressPrefixlen: -1},
	} {
		_, ok := owned(r, false)
		assert.False(t, ok, "%+v", r)
	}
}

func ptr(v uint32) *uint32 { return &v }

func TestProgramKey(t *testing.T) {
	p := program{shift: 8, vips: map[int]map[bool][]netip.Addr{0: {false: {netip.MustParseAddr("198.51.100.200")}}}}
	q := p
	q.shift = 0
	assert.NotEqual(t, p.key(), q.key(), "a byte move rewrites the table")
	assert.Empty(t, program{}.key())
	assert.True(t, program{}.empty())
}

// fakeUses reports conflicts on the bytes in use.
func fakeUses(used ...uint8) func() (func(uint8) []string, error) {
	return func() (func(uint8) []string, error) {
		return func(s uint8) []string {
			for _, u := range used {
				if u == s {
					return []string{"inet other chain"}
				}
			}
			return nil
		}, nil
	}
}

func TestChooseByte(t *testing.T) {
	o := New(log.NewNopLogger(), Deps{MarkUses: fakeUses(0)})
	s, c := o.chooseByte()
	assert.Equal(t, uint8(16), s, "auto: the first free byte in egress's order")
	assert.Empty(t, c)

	o.SetMarkField("0x0000ff00")
	s, c = o.chooseByte()
	assert.Equal(t, uint8(8), s, "a markField is kept")
	assert.Empty(t, c)
	o.SetMarkField("0x000000ff")
	s, c = o.chooseByte()
	assert.Equal(t, uint8(0), s, "a markField is never moved")
	assert.Equal(t, []string{"inet other chain"}, c, "its conflict is reported")

	o.MarkByte(24, true)
	s, c = o.chooseByte()
	assert.Equal(t, uint8(24), s, "egress's byte while egress is active")
	assert.Empty(t, c)
	o.MarkByte(0, true)
	s, c = o.chooseByte()
	assert.Equal(t, uint8(0), s, "egress's byte even when other rules use it")
	assert.NotEmpty(t, c, "a conflict for steering")
	o.MarkByte(0, false)
	o.SetMarkField("")
	s, _ = o.chooseByte()
	assert.Equal(t, uint8(16), s, "egress inactive: chosen again")
}

func TestPublishGauge(t *testing.T) {
	changed := 0
	o := New(log.NewNopLogger(), Deps{Changed: func() { changed++ }})
	status := map[Key]Status{
		{eth0, false}: {Ifname: "eth0", Reason: ReasonNoGateway, VIPs: 2},
		{eth0, true}:  {Ifname: "eth0", Reason: ReasonMarkConflict, VIPs: 1},
		{eth1, false}: {Ifname: "eth1", Default: true, VIPs: 3},
		{7, false}:    {Ifname: "eth2", Via: "192.0.2.1", VIPs: 1},
	}
	o.publish(status, map[int]bool{7: true})
	assert.Equal(t, 1, changed)
	assert.Equal(t, 2.0, testutil.ToFloat64(unsteered.WithLabelValues("IPv4", "eth0", ReasonNoGateway)))
	assert.Equal(t, 1.0, testutil.ToFloat64(unsteered.WithLabelValues("IPv6", "eth0", ReasonMarkConflict)))
	assert.Equal(t, 2, testutil.CollectAndCount(unsteered), "steered and default interfaces aren't counted")
	assert.True(t, o.Holds(7))
	assert.False(t, o.Holds(eth0))
	s, ok := o.Status(7, false)
	assert.True(t, ok)
	assert.Equal(t, "192.0.2.1", s.Via)

	o.publish(status, map[int]bool{7: true})
	assert.Equal(t, 1, changed, "nothing changed: no resync")

	o.failed(map[netip.Addr]VIP{netip.MustParseAddr("192.0.2.9"): {7, "eth2"}}, assert.AnError)
	assert.Equal(t, 2, changed)
	assert.Equal(t, 1.0, testutil.ToFloat64(unsteered.WithLabelValues("IPv4", "eth2", ReasonWriteError)))

	o.publish(map[Key]Status{}, map[int]bool{})
	assert.Equal(t, 0, testutil.CollectAndCount(unsteered), "cleared")
	assert.False(t, o.Holds(7))
}
