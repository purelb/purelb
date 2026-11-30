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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// routeDeletes counts the routes deleted in h while fn runs.
func routeDeletes(t *testing.T, h *host, fn func()) int {
	t.Helper()
	ch := make(chan netlink.RouteUpdate, 256)
	done := make(chan struct{})
	require.NoError(t, netlink.RouteSubscribeWithOptions(ch, done, netlink.RouteSubscribeOptions{Namespace: &h.ns}))
	fn()
	// Events after fn are its own; a marker route ends them.
	marker := &netlink.Route{Dst: cidr("192.0.2.123/32"), Type: unix.RTN_BLACKHOLE, Table: 99}
	h.route(t, marker)
	n := 0
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u := <-ch:
			if u.Table == 99 {
				require.NoError(t, h.nl.RouteDel(marker))
				close(done)
				return n
			}
			if u.Type == unix.RTM_DELROUTE {
				n++
			}
		case <-deadline:
			t.Fatal("no marker route event")
		}
	}
}

// targetDump lists a table's routes as "dst type dev mtu[ lock]".
func targetDump(t *testing.T, h *host, table int) []string {
	t.Helper()
	var out []string
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		routes, err := h.nl.RouteListFiltered(fam, &netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		for _, r := range routes {
			dst := "default"
			if r.Dst != nil && !isDefault(r) {
				dst = r.Dst.String()
			}
			if fam == netlink.FAMILY_V6 && dst == "default" {
				dst = "default6"
			}
			typ := map[int]string{unix.RTN_UNICAST: "unicast", unix.RTN_THROW: "throw", unix.RTN_PROHIBIT: "prohibit"}[r.Type]
			s := fmt.Sprintf("%s %s", dst, typ)
			if r.LinkIndex != 0 && r.Type == unix.RTN_UNICAST {
				s += fmt.Sprintf(" dev%d", r.LinkIndex)
			}
			if r.MTU != 0 {
				s += fmt.Sprintf(" mtu%d", r.MTU)
			}
			if r.MTULock {
				s += " lock"
			}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// SyncTargets makes the three target tables exactly what Targets says,
// both families, rewriting nothing that already matches.
func TestNetnsSyncTargets(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "node")
	require.NoError(t, h.nl.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "tun"}}))
	require.NoError(t, h.nl.LinkSetUp(h.link(t, "tun")))
	tun := h.link(t, "tun").Attrs().Index
	// Something an earlier agent, or anyone, left in a target table.
	h.route(t, &netlink.Route{Dst: cidr("203.0.113.0/24"), LinkIndex: tun, Table: TunnelTable})

	tg := Targets{Tunnel: tun, MTU4: 1400, MTU6: 1380, Throws: []netip.Prefix{
		netip.MustParsePrefix("10.0.0.2/32"), netip.MustParsePrefix("fd00::2/128"),
		netip.MustParsePrefix("10.244.0.0/16"), netip.MustParsePrefix("10.244.0.0/16"), netip.MustParsePrefix("fd44::/48")}}
	require.NoError(t, SyncTargets(h.nl, tg))
	throws := []string{"10.0.0.2/32 throw", "10.244.0.0/16 throw", "fd00::2/128 throw", "fd44::/48 throw"}
	dev := fmt.Sprintf(" dev%d", tun)
	assert.ElementsMatch(t, append([]string{"default unicast" + dev + " mtu1400", "default6 unicast" + dev + " mtu1380 lock"}, throws...),
		targetDump(t, h, TunnelTable), "IPv6's MTU is locked, so a pod gets Packet Too Big")
	assert.ElementsMatch(t, append([]string{"default prohibit", "default6 prohibit"}, throws...), targetDump(t, h, ProhibitTable))
	assert.ElementsMatch(t, append([]string{"default unicast" + dev, "default6 unicast" + dev}, throws...), targetDump(t, h, ReplyTable))

	assert.Zero(t, routeDeletes(t, h, func() { require.NoError(t, SyncTargets(h.nl, tg)) }), "an unchanged sync deletes nothing")

	tg.MTU4, tg.Throws = 1300, tg.Throws[2:3]
	require.NoError(t, SyncTargets(h.nl, tg))
	assert.ElementsMatch(t, []string{"default unicast" + dev + " mtu1300", "default6 unicast" + dev + " mtu1380 lock", "10.244.0.0/16 throw"},
		targetDump(t, h, TunnelTable))

	require.NoError(t, SyncTargets(h.nl, Targets{}))
	for _, table := range []int{TunnelTable, ProhibitTable, ReplyTable} {
		assert.Empty(t, targetDump(t, h, table), "table %d", table)
	}
}

// What the kernel does with the rules and tables together, in both families
// (ip route get): a slot's mark leaves by the tunnel, a thrown destination by
// the underlay, and that includes the outer packet, whose destination is
// another node: routed back into the tunnel it would loop. A slot with no
// holder is refused.
func TestNetnsSlotRouting(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "node")
	for _, name := range []string{"tun", "eth0"} {
		require.NoError(t, h.nl.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}))
		require.NoError(t, h.nl.LinkSetUp(h.link(t, name)))
	}
	tun, eth0 := h.link(t, "tun").Attrs().Index, h.link(t, "eth0").Attrs().Index
	h.addr(t, "eth0", "10.0.0.1/24")
	h.addr(t, "eth0", "fd00::1/64")
	h.addr(t, "tun", "192.0.2.1/32")
	h.addr(t, "tun", "2001:db8::1/128")
	h.route(t, &netlink.Route{Dst: cidr("0.0.0.0/0"), LinkIndex: eth0, Gw: net.ParseIP("10.0.0.254")})
	h.route(t, &netlink.Route{Dst: cidr("::/0"), LinkIndex: eth0, Gw: net.ParseIP("fd00::fe")})
	require.NoError(t, SyncTargets(h.nl, Targets{Tunnel: tun, MTU4: 1400, MTU6: 1380, Throws: []netip.Prefix{
		netip.MustParsePrefix("10.0.0.2/32"), netip.MustParsePrefix("fd00::2/128")}}))
	const tunnelSlot, heldSlot = 3, 4
	require.NoError(t, SyncRules(h.nl, 8, []MarkRule{{PrefSlot, tunnelSlot, TunnelTable}, {PrefSlot, heldSlot, ProhibitTable}}))

	for _, c := range []struct{ server, node string }{{"203.0.113.9", "10.0.0.2"}, {"2001:db8:1::9", "fd00::2"}} {
		get := func(dst string, slot uint32) (int, error) {
			routes, err := h.nl.RouteGetWithOptions(net.ParseIP(dst), &netlink.RouteGetOptions{Mark: slot << 8})
			if err != nil {
				return 0, err
			}
			require.Len(t, routes, 1)
			return routes[0].LinkIndex, nil
		}
		dev, err := get(c.server, 0)
		require.NoError(t, err)
		assert.Equal(t, eth0, dev, "%s unmarked: main", c.server)
		dev, err = get(c.server, tunnelSlot)
		require.NoError(t, err)
		assert.Equal(t, tun, dev, "%s on a slot: the tunnel", c.server)
		dev, err = get(c.node, tunnelSlot)
		require.NoError(t, err)
		assert.Equal(t, eth0, dev, "%s, the outer packet on a slot: the underlay, never back into the tunnel", c.node)
		_, err = get(c.server, heldSlot)
		assert.Error(t, err, "%s with no holder: refused", c.server)
	}
}

// ruleDump lists the rules at preferences 70-109 as "fam pref mark/mask table".
func ruleDump(t *testing.T, h *host) []string {
	t.Helper()
	var out []string
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		rules, err := h.nl.RuleList(fam)
		require.NoError(t, err)
		for _, r := range rules {
			if r.Priority < 70 || r.Priority > 109 {
				continue
			}
			mask := uint32(0)
			if r.Mask != nil {
				mask = *r.Mask
			}
			out = append(out, fmt.Sprintf("%d %d %#x/%#x %d", fam, r.Priority, r.Mark, mask, r.Table))
		}
	}
	sort.Strings(out)
	return out
}

// SyncRules owns preferences 80-99: what it computes is there, in both
// families, at the mark field's byte; anything else there goes; rules
// elsewhere stay.
func TestNetnsSyncRules(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "node")
	mask := uint32(0xff00)
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		for _, r := range []struct {
			pref, table int
			mark        uint32
		}{{85, 100, 0x500}, {100, 100, 0x500}} {
			nr := netlink.NewRule()
			nr.Family, nr.Priority, nr.Table, nr.Mark, nr.Mask = fam, r.pref, r.table, r.mark, &mask
			require.NoError(t, h.nl.RuleAdd(nr))
		}
	}
	want := []MarkRule{{PrefReply, 0x80, ReplyTable}, {PrefDirect, 0x81, PoolTable(0)},
		{PrefSlot, 3, TunnelTable}, {PrefSlot, 4, ProhibitTable}}
	require.NoError(t, SyncRules(h.nl, 8, want))
	expect := func(slot3 int) []string {
		var out []string
		for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
			out = append(out,
				fmt.Sprintf("%d 80 0x8000/0xff00 %d", fam, ReplyTable),
				fmt.Sprintf("%d 81 0x8100/0xff00 %d", fam, PoolTable(0)),
				fmt.Sprintf("%d 90 0x300/0xff00 %d", fam, slot3),
				fmt.Sprintf("%d 90 0x400/0xff00 %d", fam, ProhibitTable),
				fmt.Sprintf("%d 100 0x500/0xff00 100", fam))
		}
		sort.Strings(out)
		return out
	}
	assert.Equal(t, expect(TunnelTable), ruleDump(t, h), "pref 85 was not computed: gone; pref 100 isn't egress's")

	// Slot 3's holder is now this node: its rule moves to the pool table.
	want[2].Table = PoolTable(0)
	require.NoError(t, SyncRules(h.nl, 8, want))
	assert.Equal(t, expect(PoolTable(0)), ruleDump(t, h))

	require.NoError(t, SyncRules(h.nl, 0, nil))
	assert.Equal(t, []string{"10 100 0x500/0xff00 100", "2 100 0x500/0xff00 100"}, ruleDump(t, h))
}

// EnsureSrcValidMark turns src_valid_mark on through rtnetlink, once;
// ResetSrcValidMark turns it off, once.
func TestNetnsSrcValidMark(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "node")
	require.NoError(t, h.nl.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth9"}}))
	idx := h.link(t, "eth9").Attrs().Index
	read := func() string {
		var v string
		require.NoError(t, h.in(func() error {
			b, err := os.ReadFile("/proc/sys/net/ipv4/conf/eth9/src_valid_mark")
			v = strings.TrimSpace(string(b))
			return err
		}))
		return v
	}
	require.Equal(t, "0", read())
	for _, step := range []struct {
		fn    func(int, string) (bool, error)
		wrote bool
		value string
	}{{EnsureSrcValidMark, true, "1"}, {EnsureSrcValidMark, false, "1"},
		{ResetSrcValidMark, true, "0"}, {ResetSrcValidMark, false, "0"}} {
		require.NoError(t, h.in(func() error {
			wrote, err := step.fn(idx, "eth9")
			if err == nil && wrote != step.wrote {
				err = fmt.Errorf("wrote %v, want %v", wrote, step.wrote)
			}
			return err
		}))
		assert.Equal(t, step.value, read())
	}
}

// SyncSteer writes the slots it's given and, pruning, removes the others.
func TestSyncSteer(t *testing.T) {
	o := load(t)
	get := func(slot uint32) []uint64 {
		var v egressHolders
		if err := o.Steer.Lookup(slot, &v); err != nil {
			return nil
		}
		return append([]uint64(nil), v.Holders[:v.N]...)
	}
	require.NoError(t, o.SyncSteer(map[uint8][]uint64{3: {1, 2}, 4: {5}}, true))
	require.NoError(t, o.SyncSteer(map[uint8][]uint64{3: {2}, 6: {7}}, false))
	assert.Equal(t, []uint64{2}, get(3))
	assert.Equal(t, []uint64{5}, get(4), "not pruned yet")
	assert.Equal(t, []uint64{7}, get(6))
	require.NoError(t, o.SyncSteer(map[uint8][]uint64{3: {2}, 6: {7}}, true))
	assert.Nil(t, get(4), "pruned")
	assert.Equal(t, []uint64{2}, get(3))
}

// CtFlows lists only the default zone's entries of one mark field value,
// both families, each with its original source; CtDelete removes one,
// CtDeleteFlows the rest, and entries of other values, outside the field,
// or in another zone (Antrea's OVS marks its own, zone 65520) stay.
func TestNetnsConntrack(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "node")
	flow := func(src, dst string, sport uint16, mark uint32) error {
		s, d := net.ParseIP(src), net.ParseIP(dst)
		fam := netlink.InetFamily(unix.AF_INET)
		if s.To4() == nil {
			fam = unix.AF_INET6
		} else {
			s, d = s.To4(), d.To4() // the library sends a 16-byte IPv4 address as it is
		}
		return netlink.ConntrackCreate(netlink.ConntrackTable, fam, &netlink.ConntrackFlow{FamilyType: uint8(fam),
			Forward: netlink.IPTuple{SrcIP: s, DstIP: d, Protocol: unix.IPPROTO_UDP, SrcPort: sport, DstPort: 53},
			Reverse: netlink.IPTuple{SrcIP: d, DstIP: s, Protocol: unix.IPPROTO_UDP, SrcPort: 53, DstPort: sport},
			Mark:    mark, TimeOut: 300})
	}
	srcs := func(shift, v uint8) []string {
		var out []string
		require.NoError(t, h.in(func() error {
			fs, err := CtFlows(shift, v)
			for _, f := range fs {
				out = append(out, f.Src.String())
			}
			return err
		}))
		sort.Strings(out)
		return out
	}
	// zoned is a UDP entry of mark 0x0300 in zone 65520, or, with dir, in
	// zone 7 for that direction only (the library creates no zone).
	zoned := func(src string, sport uint16, dir uint16) error {
		tuple := func(typ int, s, d string, sp, dp uint16, zone bool) *nl.RtAttr {
			t := nl.NewRtAttr(typ|unix.NLA_F_NESTED, nil)
			ip := t.AddRtAttr(nl.CTA_TUPLE_IP|unix.NLA_F_NESTED, nil)
			ip.AddRtAttr(nl.CTA_IP_V4_SRC, net.ParseIP(s).To4())
			ip.AddRtAttr(nl.CTA_IP_V4_DST, net.ParseIP(d).To4())
			pr := t.AddRtAttr(nl.CTA_TUPLE_PROTO|unix.NLA_F_NESTED, nil)
			pr.AddRtAttr(nl.CTA_PROTO_NUM, []byte{unix.IPPROTO_UDP})
			pr.AddRtAttr(nl.CTA_PROTO_SRC_PORT, nl.BEUint16Attr(sp))
			pr.AddRtAttr(nl.CTA_PROTO_DST_PORT, nl.BEUint16Attr(dp))
			if zone {
				t.AddRtAttr(ctaTupleZone, nl.BEUint16Attr(7))
			}
			return t
		}
		req := ctRequest(nl.IPCTNL_MSG_CT_NEW, unix.NLM_F_CREATE|unix.NLM_F_EXCL|unix.NLM_F_ACK, unix.AF_INET)
		req.AddData(tuple(nl.CTA_TUPLE_ORIG, src, "192.0.2.1", sport, 53, dir == nl.CTA_TUPLE_ORIG))
		req.AddData(tuple(nl.CTA_TUPLE_REPLY, "192.0.2.1", src, 53, sport, dir == nl.CTA_TUPLE_REPLY))
		req.AddData(nl.NewRtAttr(nl.CTA_TIMEOUT, nl.BEUint32Attr(300)))
		req.AddData(nl.NewRtAttr(nl.CTA_MARK, nl.BEUint32Attr(0x0300)))
		if dir == 0 {
			req.AddData(nl.NewRtAttr(nl.CTA_ZONE, nl.BEUint16Attr(65520)))
		}
		_, err := req.Execute(unix.NETLINK_NETFILTER, 0)
		return err
	}
	require.NoError(t, h.in(func() error {
		return errors.Join(flow("10.0.0.5", "192.0.2.1", 1000, 0x0300), flow("10.0.0.6", "192.0.2.1", 1001, 0x0300),
			flow("fd00::5", "2001:db8::1", 1002, 0x0300), flow("10.0.0.7", "192.0.2.1", 1003, 0x0400),
			flow("10.0.0.8", "192.0.2.1", 1004, 0x0003), flow("10.0.0.9", "192.0.2.1", 1005, 0x10300),
			zoned("10.0.0.20", 1006, 0), zoned("10.0.0.21", 1007, nl.CTA_TUPLE_ORIG),
			zoned("10.0.0.22", 1008, nl.CTA_TUPLE_REPLY))
	}))
	zones := func() []string { // every entry of mark 0x0300, any zone
		var out []string
		require.NoError(t, h.in(func() error {
			fs, err := netlink.ConntrackTableList(netlink.ConntrackTable, unix.AF_INET)
			for _, f := range fs {
				if f.Mark == 0x0300 && f.Forward.SrcIP.Equal(net.ParseIP("10.0.0.20")) {
					out = append(out, fmt.Sprintf("%s zone %d", f.Forward.SrcIP, f.Zone))
				}
				if f.Mark == 0x0300 && (f.Forward.SrcIP.Equal(net.ParseIP("10.0.0.21")) || f.Forward.SrcIP.Equal(net.ParseIP("10.0.0.22"))) {
					out = append(out, f.Forward.SrcIP.String())
				}
			}
			return err
		}))
		sort.Strings(out)
		return out
	}
	require.Equal(t, []string{"10.0.0.20 zone 65520", "10.0.0.21", "10.0.0.22"}, zones(), "the zoned entries exist")

	assert.Equal(t, []string{"10.0.0.5", "10.0.0.6", "10.0.0.9", "fd00::5"}, srcs(8, 3),
		"the field's value 3, whatever is outside the field")
	assert.Equal(t, []string{"10.0.0.8"}, srcs(0, 3), "the field at another byte")
	require.NoError(t, h.in(func() error {
		fs, err := CtFlows(8, 3)
		for _, f := range fs {
			if f.Src == netip.MustParseAddr("fd00::5") {
				err = errors.Join(err, CtDelete(f), CtDelete(f))
			}
		}
		return err
	}), "a second delete of the same entry is no error")
	assert.Equal(t, []string{"10.0.0.5", "10.0.0.6", "10.0.0.9"}, srcs(8, 3))
	require.NoError(t, h.in(func() error {
		fs, err := CtFlows(8, 3)
		n, derr := CtDeleteFlows(fs)
		if err == nil && n != 3 {
			err = fmt.Errorf("deleted %d, want the 3 left in zone 0", n)
		}
		_, again := CtDeleteFlows(fs)
		return errors.Join(err, derr, again)
	}), "the rest; deleting them again is no error")
	assert.Empty(t, srcs(8, 3))
	assert.Equal(t, []string{"10.0.0.7"}, srcs(8, 4), "another value stays")
	assert.Equal(t, []string{"10.0.0.8"}, srcs(0, 3))
	assert.Equal(t, []string{"10.0.0.20 zone 65520", "10.0.0.21", "10.0.0.22"}, zones(), "another zone's entries stay")
}
