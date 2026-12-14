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
	"fmt"
	"io"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// udpListen receives datagrams on port in h; each payload names its test.
func udpListen(t *testing.T, h *host, port int) <-chan string {
	t.Helper()
	var pc net.PacketConn
	require.NoError(t, h.in(func() error {
		var err error
		pc, err = net.ListenPacket("udp", ":"+strconv.Itoa(port))
		return err
	}))
	t.Cleanup(func() { _ = pc.Close() })
	ch := make(chan string, 64)
	go func() {
		b := make([]byte, 128)
		for {
			n, _, err := pc.ReadFrom(b)
			if err != nil {
				return
			}
			ch <- string(b[:n])
		}
	}()
	return ch
}

func udpSend(t *testing.T, h *host, dst string, port int, payload string) {
	t.Helper()
	require.NoError(t, h.in(func() error {
		c, err := net.Dial("udp", net.JoinHostPort(dst, strconv.Itoa(port)))
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Write([]byte(payload))
		return err
	}))
}

// udpSendMarked is udpSend from a socket carrying mark (SO_MARK).
func udpSendMarked(t *testing.T, h *host, dst string, port int, payload string, mark uint32) {
	t.Helper()
	require.NoError(t, h.in(func() error {
		d := net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
			var serr error
			if err := c.Control(func(fd uintptr) {
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, int(mark))
			}); err != nil {
				return err
			}
			return serr
		}}
		c, err := d.Dial("udp", net.JoinHostPort(dst, strconv.Itoa(port)))
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Write([]byte(payload))
		return err
	}))
}

// received reports whether payload arrives on ch within a short wait.
func received(ch <-chan string, payload string) bool {
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case p := <-ch:
			if p == payload {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// delivered sends payload until it arrives on ch, for up to 5 s: a fresh
// veth's IPv6 neighbour discovery waits for its link-local address's DAD.
// A drop is checked once, after delivered has shown the path works.
func delivered(t *testing.T, h *host, dst string, port int, ch <-chan string, payload string) bool {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		udpSend(t, h, dst, port, payload)
		if received(ch, payload) {
			return true
		}
	}
	return false
}

// dialable is tcpDial retried for up to 5 s, as delivered.
func dialable(h *host, dst string, port int) error {
	var err error
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		if err = tcpDial(h, dst, port); err == nil {
			return nil
		}
	}
	return err
}

func tcpListen(t *testing.T, h *host, port int) {
	t.Helper()
	var ln net.Listener
	require.NoError(t, h.in(func() error {
		var err error
		ln, err = net.Listen("tcp", ":"+strconv.Itoa(port))
		return err
	}))
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
}

func tcpDial(h *host, dst string, port int) error {
	return h.in(func() error {
		d := net.Dialer{Timeout: 300 * time.Millisecond}
		c, err := d.Dial("tcp", net.JoinHostPort(dst, strconv.Itoa(port)))
		if err != nil {
			return err
		}
		defer c.Close()
		// Returns after the server has closed too: a server FIN from an
		// egress address sent after a test installs the table belongs to a
		// flow the table never tracked, and out_src drops it.
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = io.Copy(io.Discard, c)
		return err
	})
}

// TestNetnsHardening checks the hardening chains with real packets, both
// families. Node a and outsider c each reach b over a veth; b routes
// between them and holds egress addresses on lo.
func TestNetnsHardening(t *testing.T) {
	netnsOrSkip(t)
	a, b, c := newHost(t, "a"), newHost(t, "b"), newHost(t, "c")
	wire(t, a, "a0", b, "b0")
	wire(t, c, "c0", b, "b1")
	for _, x := range []struct {
		h         *host
		dev, cidr string
	}{
		{a, "a0", "10.0.1.1/24"}, {a, "a0", "fd01::1/64"}, {b, "b0", "10.0.1.2/24"}, {b, "b0", "fd01::2/64"},
		{c, "c0", "10.0.2.3/24"}, {c, "c0", "fd02::3/64"}, {b, "b1", "10.0.2.2/24"}, {b, "b1", "fd02::2/64"},
		{b, "lo", "10.9.9.9/32"}, {b, "lo", "fd09::9/128"},
	} {
		x.h.addr(t, x.dev, x.cidr)
	}
	c.route(t, &netlink.Route{Dst: cidr("0.0.0.0/0"), Gw: net.ParseIP("10.0.2.2")})
	c.route(t, &netlink.Route{Dst: cidr("::/0"), Gw: net.ParseIP("fd02::2")})
	for _, dst := range []string{"10.0.2.0/24", "10.9.9.9/32"} {
		a.route(t, &netlink.Route{Dst: cidr(dst), Gw: net.ParseIP("10.0.1.2")})
	}
	for _, dst := range []string{"fd02::/64", "fd09::9/128"} {
		a.route(t, &netlink.Route{Dst: cidr(dst), Gw: net.ParseIP("fd01::2")})
	}
	b.sysctl(t, "net.ipv4.ip_forward", "1")
	b.sysctl(t, "net.ipv6.conf.all.forwarding", "1")

	tunB := udpListen(t, b, 6082)
	tunA := udpListen(t, a, 6082)
	otherA := udpListen(t, a, 6083)
	tcpListen(t, b, 8080)
	tcpListen(t, b, 8081)
	// Without the chains everything below gets through, so each drop
	// after them is theirs.
	for _, f := range []struct{ name, bFromC, aFromC, eg string }{
		{"IPv4", "10.0.2.2", "10.0.1.1", "10.9.9.9"},
		{"IPv6", "fd02::2", "fd01::1", "fd09::9"},
	} {
		require.True(t, delivered(t, c, f.bFromC, 6082, tunB, "baseline outsider "+f.name), f.name)
		require.True(t, delivered(t, a, f.bFromC, 6082, tunB, "baseline node to another address "+f.name), f.name)
		require.True(t, delivered(t, c, f.aFromC, 6082, tunA, "baseline forwarded "+f.name), f.name)
		require.NoError(t, dialable(c, f.eg, 8081), f.name)
	}

	nft, err := nftables.New(nftables.WithNetNSFd(int(b.ns)))
	require.NoError(t, err)
	// Something of an earlier agent's in the table: replaced with it.
	stale := nft.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: NftTable})
	nft.AddChain(&nftables.Chain{Name: "stale", Table: stale})
	require.NoError(t, nft.Flush())

	h := Hardening{TunnelPort: 6082,
		Nodes:  []netip.Addr{netip.MustParseAddr("10.0.1.1"), netip.MustParseAddr("fd01::1"), netip.MustParseAddr("10.0.1.2"), netip.MustParseAddr("fd01::2")},
		Self:   []netip.Addr{netip.MustParseAddr("10.0.1.2"), netip.MustParseAddr("fd01::2")},
		Egress: []netip.Addr{netip.MustParseAddr("10.9.9.9"), netip.MustParseAddr("fd09::9")},
		ServicePorts: []ServicePort{{Addr: netip.MustParseAddr("10.9.9.9"), Proto: unix.IPPROTO_TCP, Port: 8080},
			{Addr: netip.MustParseAddr("fd09::9"), Proto: unix.IPPROTO_TCP, Port: 8080}}}
	require.NoError(t, SyncTable(nft, Table{Hardening: h}))

	tbl := &nftables.Table{Family: nftables.TableFamilyINet, Name: NftTable}
	chains, err := nft.ListChainsOfTableFamily(nftables.TableFamilyINet)
	require.NoError(t, err)
	rules := map[string]int{}
	for _, ch := range chains {
		if ch.Table.Name != NftTable {
			continue
		}
		r, err := nft.GetRules(tbl, ch)
		require.NoError(t, err)
		rules[ch.Name] = len(r)
	}
	assert.Equal(t, map[string]int{"announce_in": 6, "out_src": 5, "tun_fwd": 2, "tun_out": 2, "tun_in": 4, "tun_raw": 2, "tun_raw_out": 2}, rules,
		"the stale chain is gone; each family has its rules")

	for _, f := range []struct {
		name                       string
		bFromA, bFromC, aFromC, eg string
	}{
		{"IPv4", "10.0.1.2", "10.0.2.2", "10.0.1.1", "10.9.9.9"},
		{"IPv6", "fd01::2", "fd02::2", "fd01::1", "fd09::9"},
	} {
		t.Run(f.name, func(t *testing.T) {
			// tun_in: the tunnel port takes nodes only.
			assert.True(t, delivered(t, a, f.bFromA, 6082, tunB, "node "+f.name), "from a node")
			udpSend(t, c, f.bFromC, 6082, "outsider "+f.name)
			assert.False(t, received(tunB, "outsider "+f.name), "from a non-node")
			// Only at the node's underlay address: a pod's packet to another
			// of its addresses passes tun_fwd, and a CNI's masquerade gives
			// it its node's source.
			// tun_out: the node's own processes reach a node's tunnel port
			// only with the datapath's mark (pl_steer's, the agent's probe).
			assert.ErrorIs(t, b.in(func() error {
				c, err := net.Dial("udp", net.JoinHostPort(f.aFromC, "6082"))
				if err != nil {
					return err
				}
				defer c.Close()
				_, err = c.Write([]byte("unmarked " + f.name))
				return err
			}), unix.EPERM, "dropped on output: the sender is told")
			assert.False(t, received(tunA, "unmarked "+f.name), "a host process's Geneve to a node")
			// Sent until it arrives, as delivered: one send's 300 ms can be
			// too short on a loaded machine.
			marked := false
			for end := time.Now().Add(5 * time.Second); !marked && time.Now().Before(end); {
				udpSendMarked(t, b, f.aFromC, 6082, "marked "+f.name, uint32(TunnelField))
				marked = received(tunA, "marked "+f.name)
			}
			assert.True(t, marked, "the datapath's")
			udpSend(t, a, f.bFromC, 6082, "node to another address "+f.name)
			assert.False(t, received(tunB, "node to another address "+f.name), "from a node, to an address peers don't tunnel to")
			// tun_fwd: nothing forwarded reaches a node's tunnel port; other
			// ports forward.
			udpSend(t, c, f.aFromC, 6082, "forwarded "+f.name)
			assert.False(t, received(tunA, "forwarded "+f.name), "forwarded to a node's tunnel port")
			assert.True(t, delivered(t, c, f.aFromC, 6083, otherA, "other "+f.name), "forwarded to another port")
			// announce_in: no new connection to an egress address but its
			// Service ports; the node's own addresses are untouched.
			assert.NoError(t, dialable(c, f.eg, 8080), "a Service port of a shared address")
			assert.Error(t, tcpDial(c, f.eg, 8081), "any other port of an egress address")
			assert.NoError(t, dialable(c, f.bFromC, 8081), "the node's own address")
		})
	}
	// Each drop above is counted, in its family; nothing left from an
	// egress address.
	drops, err := HardeningDrops(nft)
	require.NoError(t, err)
	for _, ch := range []string{"announce_in", "tun_fwd", "tun_out", "tun_in"} {
		assert.Positive(t, drops[ch][0], ch+" IPv4")
		assert.Positive(t, drops[ch][1], ch+" IPv6")
	}
	assert.Equal(t, [2]uint64{}, drops["out_src"])

	// TableIntact: true as written, false for other inputs and after a
	// rule, an element or the whole table is deleted.
	intact := func() bool {
		ok, err := TableIntact(nft, Table{Hardening: h})
		require.NoError(t, err)
		return ok
	}
	assert.True(t, intact())
	other := h
	other.Nodes = h.Nodes[:2]
	ok, err := TableIntact(nft, Table{Hardening: other})
	require.NoError(t, err)
	assert.False(t, ok, "another node set")
	other = h
	other.Self = h.Self[:1]
	ok, err = TableIntact(nft, Table{Hardening: other})
	require.NoError(t, err)
	assert.False(t, ok, "another underlay address of its own")
	in, err := nft.ListChain(tbl, "tun_in")
	require.NoError(t, err)
	r, err := nft.GetRules(tbl, in)
	require.NoError(t, err)
	require.NoError(t, nft.DelRule(r[0]))
	require.NoError(t, nft.Flush())
	assert.False(t, intact(), "a rule deleted")
	require.NoError(t, SyncTable(nft, Table{Hardening: h}))
	assert.True(t, intact())
	nodes4, err := nft.GetSetByName(tbl, "nodes4")
	require.NoError(t, err)
	require.NoError(t, nft.SetDeleteElements(nodes4, []nftables.SetElement{{Key: netip.MustParseAddr("10.0.1.1").AsSlice()}}))
	require.NoError(t, nft.Flush())
	assert.False(t, intact(), "an element deleted")
	nft.DelTable(tbl)
	require.NoError(t, nft.Flush())
	assert.False(t, intact(), "the table deleted")

	// Replaced whole: an address no longer egress takes connections.
	h.Egress, h.ServicePorts = nil, nil
	require.NoError(t, SyncTable(nft, Table{Hardening: h}))
	assert.True(t, intact())
	assert.NoError(t, dialable(c, "10.9.9.9", 8081))
	assert.NoError(t, dialable(c, "fd09::9", 8081))

	// Two Nodes naming one address (a node IP swap, between the two
	// updates): the kernel holds the element once, and the table is intact
	// as written, so the agent doesn't rewrite it on every check.
	dup := h
	dup.Nodes = append(append([]netip.Addr(nil), h.Nodes...), netip.MustParseAddr("10.0.1.2"), netip.MustParseAddr("fd01::2"))
	require.NoError(t, RewriteTable(nft, Table{Hardening: dup}))
	ok, err = TableIntact(nft, Table{Hardening: dup})
	require.NoError(t, err)
	assert.True(t, ok, "a node address named twice")
}

// tcpDialFrom is tcpDial from source address src.
func tcpDialFrom(h *host, src, dst string, port int) error {
	return h.in(func() error {
		d := net.Dialer{Timeout: 300 * time.Millisecond, LocalAddr: &net.TCPAddr{IP: net.ParseIP(src)}}
		c, err := d.Dial("tcp", net.JoinHostPort(dst, strconv.Itoa(port)))
		if err == nil {
			_ = c.Close()
		}
		return err
	})
}

// TestNetnsOutSrc: the host never sources an egress address (D20), but for
// its own NA and a Service's replies on a shared one. The egress addresses
// are on the link, so c resolves them, the IPv6 one by ND under the rule.
func TestNetnsOutSrc(t *testing.T) {
	netnsOrSkip(t)
	b, c := newHost(t, "b"), newHost(t, "c")
	wire(t, c, "c0", b, "b1")
	for _, x := range []struct {
		h         *host
		dev, cidr string
	}{
		{b, "b1", "10.0.2.2/24"}, {b, "b1", "fd02::2/64"}, {b, "b1", "10.0.2.9/32"}, {b, "b1", "fd02::9/128"},
		{c, "c0", "10.0.2.3/24"}, {c, "c0", "fd02::3/64"},
	} {
		x.h.addr(t, x.dev, x.cidr)
	}
	tcpListen(t, b, 8080)
	tcpListen(t, c, 8081)
	for _, f := range []struct{ eg, own, c string }{{"10.0.2.9", "10.0.2.2", "10.0.2.3"}, {"fd02::9", "fd02::2", "fd02::3"}} {
		require.NoError(t, dialable(c, f.c, 8081), "baseline")
		require.NoError(t, tcpDialFrom(b, f.eg, f.c, 8081), "baseline: from the egress address")
	}

	nft, err := nftables.New(nftables.WithNetNSFd(int(b.ns)))
	require.NoError(t, err)
	eg4, eg6 := netip.MustParseAddr("10.0.2.9"), netip.MustParseAddr("fd02::9")
	require.NoError(t, SyncTable(nft, Table{Hardening: Hardening{TunnelPort: 6082, Egress: []netip.Addr{eg4, eg6},
		ServicePorts: []ServicePort{{Addr: eg4, Proto: unix.IPPROTO_TCP, Port: 8080}, {Addr: eg6, Proto: unix.IPPROTO_TCP, Port: 8080}}}}))
	// c forgets b's addresses: it has to resolve them again.
	neigh, err := c.nl.NeighList(c.link(t, "c0").Attrs().Index, netlink.FAMILY_ALL)
	require.NoError(t, err)
	for _, n := range neigh {
		_ = c.nl.NeighDel(&n)
	}
	for _, f := range []struct{ name, eg, own, c string }{{"IPv4", "10.0.2.9", "10.0.2.2", "10.0.2.3"}, {"IPv6", "fd02::9", "fd02::2", "fd02::3"}} {
		t.Run(f.name, func(t *testing.T) {
			assert.NoError(t, dialable(c, f.eg, 8080), "a Service port of a shared address: resolved, and its replies leave")
			assert.Error(t, tcpDialFrom(b, f.eg, f.c, 8081), "a connection from the egress address")
			assert.NoError(t, tcpDialFrom(b, f.own, f.c, 8081), "from the node's own address")
		})
	}
	drops, err := HardeningDrops(nft)
	require.NoError(t, err)
	assert.Positive(t, drops["out_src"][0], "IPv4 drops counted")
	assert.Positive(t, drops["out_src"][1], "IPv6 drops counted")
}

// TestNetnsAnnounceInTunnel drops new connections arriving through the
// tunnel device, whatever their destination.
func TestNetnsAnnounceInTunnel(t *testing.T) {
	netnsOrSkip(t)
	b, c := newHost(t, "b"), newHost(t, "c")
	// A veth named as the tunnel stands in for it.
	wire(t, c, "c0", b, TunnelName)
	c.addr(t, "c0", "10.0.2.3/24")
	c.addr(t, "c0", "fd02::3/64")
	b.addr(t, TunnelName, "10.0.2.2/24")
	b.addr(t, TunnelName, "fd02::2/64")
	tcpListen(t, b, 8081)
	require.NoError(t, dialable(c, "10.0.2.2", 8081), "before the chains")
	require.NoError(t, dialable(c, "fd02::2", 8081), "before the chains")
	nft, err := nftables.New(nftables.WithNetNSFd(int(b.ns)))
	require.NoError(t, err)
	require.NoError(t, SyncTable(nft, Table{Hardening: Hardening{TunnelPort: 6082}}))
	assert.Error(t, tcpDial(c, "10.0.2.2", 8081))
	assert.Error(t, tcpDial(c, "fd02::2", 8081))
	drops, err := HardeningDrops(nft)
	require.NoError(t, err)
	assert.Positive(t, drops["announce_in"][0], "IPv4 drops counted")
	assert.Positive(t, drops["announce_in"][1], "IPv6 drops counted")
}

func tableRoutes(t *testing.T, h *host, table int) []string {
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
			if r.Gw != nil {
				dst += " via " + r.Gw.String()
			}
			if r.Type == unix.RTN_THROW {
				dst += " throw"
			}
			out = append(out, dst)
		}
	}
	sort.Strings(out)
	return out
}

// TestNetnsPoolTables mirrors each pool interface's main-table routes
// into its table, both families, reports gateways, and empties the
// tables of interfaces that are no longer pool interfaces.
func TestNetnsPoolTables(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "h")
	for _, name := range []string{"eth1", "eth2"} {
		require.NoError(t, h.nl.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}))
		require.NoError(t, h.nl.LinkSetUp(h.link(t, name)))
	}
	h.addr(t, "eth1", "192.0.2.1/24")
	h.addr(t, "eth1", "2001:db8:1::1/64")
	h.addr(t, "eth2", "198.51.100.1/24")
	eth1, eth2 := h.link(t, "eth1").Attrs().Index, h.link(t, "eth2").Attrs().Index
	h.route(t, &netlink.Route{Dst: cidr("0.0.0.0/0"), Gw: net.ParseIP("192.0.2.254"), LinkIndex: eth1})
	// An RA-learned default counts as the IPv6 gateway (design 6.9).
	ra := &netlink.Route{Dst: cidr("::/0"), Gw: net.ParseIP("2001:db8:1::fe"), LinkIndex: eth1, Protocol: unix.RTPROT_RA}
	h.route(t, ra)
	// A table an earlier agent left with no interface now.
	h.route(t, &netlink.Route{Dst: cidr("203.0.113.0/24"), LinkIndex: eth2, Table: PoolTable(5)})

	// The cluster networks are thrown, except one the mirror routes.
	throws := []netip.Prefix{netip.MustParsePrefix("10.244.0.0/16"), netip.MustParsePrefix("fd44::/48"),
		netip.MustParsePrefix("192.0.2.0/24")}
	status, err := SyncPoolTables(h.nl, map[int]uint32{eth1: 0, eth2: 1}, throws)
	require.NoError(t, err)
	assert.Equal(t, map[int]PoolStatus{eth1: {Gateway4: true, Gateway6: true}, eth2: {}}, status)
	assert.Equal(t, []string{"10.244.0.0/16 throw", "192.0.2.0/24", "2001:db8:1::/64", "default via 192.0.2.254",
		"default via 2001:db8:1::fe", "fd44::/48 throw", "fe80::/64"}, tableRoutes(t, h, PoolTable(0)))
	assert.Equal(t, []string{"10.244.0.0/16 throw", "192.0.2.0/24 throw", "198.51.100.0/24", "fd44::/48 throw", "fe80::/64"},
		tableRoutes(t, h, PoolTable(1)), "eth2 has no default: NoGateway; it doesn't route eth1's subnet")
	assert.Empty(t, tableRoutes(t, h, PoolTable(5)), "a table no interface owns is emptied")

	// A second sync changes nothing; a main-table change is mirrored.
	deleted := routeDeletes(t, h, func() {
		_, err = SyncPoolTables(h.nl, map[int]uint32{eth1: 0, eth2: 1}, throws)
		require.NoError(t, err)
	})
	assert.Zero(t, deleted, "an unchanged sync deletes nothing")
	require.NoError(t, h.nl.RouteDel(ra))
	status, err = SyncPoolTables(h.nl, map[int]uint32{eth1: 0}, throws[:1])
	require.NoError(t, err)
	assert.Equal(t, map[int]PoolStatus{eth1: {Gateway4: true}}, status)
	assert.Equal(t, []string{"10.244.0.0/16 throw", "192.0.2.0/24", "2001:db8:1::/64", "default via 192.0.2.254", "fe80::/64"},
		tableRoutes(t, h, PoolTable(0)))
	assert.Empty(t, tableRoutes(t, h, PoolTable(1)), "eth2 is no longer a pool interface")

	// arp_announce is the larger of the interface's and "all".
	require.NoError(t, h.in(func() error {
		v, err := ArpAnnounce("eth1")
		if err != nil {
			return err
		}
		if v != 0 {
			return fmt.Errorf("arp_announce %d, want 0", v)
		}
		return nil
	}))
	h.sysctl(t, "net.ipv4.conf.all.arp_announce", "2")
	require.NoError(t, h.in(func() error {
		v, err := ArpAnnounce("eth1")
		if err == nil && v != 2 {
			err = fmt.Errorf("arp_announce %d, want 2", v)
		}
		return err
	}))
}
