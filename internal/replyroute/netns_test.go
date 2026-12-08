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

package replyroute_test

import (
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/replyroute"
)

// The test's network: the node (this process's namespace) has two
// uplinks to one router: eth1 holds the default route, eth0 a second one,
// and the VIPs. A pod behind the node serves the VIPs through DNAT, as
// kube-proxy does; a pod on a second node serves another port, through
// DNAT and masquerade; a second pod is an in-cluster client; the node
// itself serves one port (a host-network backend). The router is the off-link
// client, from a /32 on its loopback, and checks the reverse path
// strictly, both families; so does the node.
//
//	router r0 198.51.100.1  2001:db8:100::1 --- eth0 198.51.100.2  2001:db8:100::2  (VIPs .200, ::200)
//	router r1 192.0.2.1     2001:db8:2::1   --- eth1 192.0.2.2     2001:db8:2::2    (default route)
//	pod    p  10.244.0.2    fd00:244::2     --- pod0 10.244.0.1    fd00:244::1
//	client q  10.244.1.2    fd00:245::2     --- pod1 10.244.1.1    fd00:245::1
//	node2 m2  10.250.0.2    fd00:250::2     --- n2   10.250.0.1    fd00:250::1      (its pod 10.244.2.2, fd00:246::2)
var (
	vip4, vip6     = "198.51.100.200", "2001:db8:100::200"
	client4        = "203.0.113.10"
	client6        = "2001:db8:203::10"
	podIP4, podIP6 = "10.244.0.2", "fd00:244::2"
	// A pod on the second node.
	remoteIP4, remoteIP6 = "10.244.2.2", "fd00:246::2"
	hostIP4              = "192.0.2.2"
	hostIP6              = "2001:db8:2::2"
)

// netnsTest skips unless the test runs in a namespace of its own: it
// writes this process's routing rules, tables and nftables. Run it as
//
//	PURELB_REPLYROUTE_NETNS=1 unshare -Urn go test -run Netns ./internal/replyroute/
func netnsTest(t *testing.T) {
	t.Helper()
	if os.Getenv("PURELB_REPLYROUTE_NETNS") == "" {
		t.Skip("set PURELB_REPLYROUTE_NETNS=1 and run in a new network namespace (unshare -Urn)")
	}
	links, err := netlink.LinkList()
	require.NoError(t, err)
	if len(links) != 1 || links[0].Attrs().Name != "lo" {
		t.Fatalf("not a new network namespace (%d links): refusing to write its routing", len(links))
	}
}

// in runs f on a thread in ns.
func in(ns netns.NsHandle, f func() error) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // the thread ends with the goroutine
		if err := netns.Set(ns); err != nil {
			errc <- err
			return
		}
		errc <- f()
	}()
	return <-errc
}

func newNS(t *testing.T) netns.NsHandle {
	t.Helper()
	ch := make(chan netns.NsHandle, 1)
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		ns, err := netns.New()
		errc <- err
		ch <- ns
	}()
	require.NoError(t, <-errc)
	ns := <-ch
	t.Cleanup(func() { _ = ns.Close() })
	return ns
}

func sysctl(path, v string) error {
	return os.WriteFile("/proc/sys/net/"+path, []byte(v), 0o644)
}

func addr(link netlink.Link, cidr string) error {
	a, err := netlink.ParseAddr(cidr)
	if err != nil {
		return err
	}
	a.Flags = unix.IFA_F_NODAD
	return netlink.AddrAdd(link, a)
}

// veth adds a veth from this namespace (name, addrs) to peer in ns (peer,
// peerAddrs), both up.
func veth(t *testing.T, name string, addrs []string, ns netns.NsHandle, peer string, peerAddrs []string) netlink.Link {
	t.Helper()
	require.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: name}, PeerName: peer,
		PeerNamespace: netlink.NsFd(int(ns))}))
	l, err := netlink.LinkByName(name)
	require.NoError(t, err)
	for _, a := range addrs {
		require.NoError(t, addr(l, a))
	}
	require.NoError(t, netlink.LinkSetUp(l))
	require.NoError(t, in(ns, func() error {
		p, err := netlink.LinkByName(peer)
		if err != nil {
			return err
		}
		for _, a := range peerAddrs {
			if err := addr(p, a); err != nil {
				return err
			}
		}
		return netlink.LinkSetUp(p)
	}))
	return l
}

func prefix(cidr string) *net.IPNet {
	_, n, _ := net.ParseCIDR(cidr)
	return n
}

func route(gw string, link netlink.Link, metric int) *netlink.Route {
	return &netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gw), Priority: metric}
}

// rpfilter6 drops, in ns's prerouting, an IPv6 packet whose source the
// mark-aware FIB doesn't route back out of its input interface: firewalld's
// IPv6 reverse-path filter.
func rpfilter6(ns netns.NsHandle) error {
	c, err := nftables.New(nftables.WithNetNSFd(int(ns)))
	if err != nil {
		return err
	}
	tbl := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv6, Name: "rpfilter"})
	ch := c.AddChain(&nftables.Chain{Name: "pre", Table: tbl, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRef(-10)})
	c.AddRule(&nftables.Rule{Table: tbl, Chain: ch, Exprs: []expr.Any{
		&expr.Fib{Register: 1, FlagSADDR: true, FlagMARK: true, FlagIIF: true, ResultOIF: true},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{0, 0, 0, 0}},
		&expr.Verdict{Kind: expr.VerdictDrop},
	}})
	return c.Flush()
}

// dnat is kube-proxy's part: in prerouting and output, a VIP's port goes
// to a backend.
type dnat struct {
	vip     string
	port    uint16
	backend string
	to      uint16
}

func writeDNAT(rules []dnat, masqOut string) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	tbl := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: "kubeproxy"})
	// What leaves for another node is masqueraded, so its replies come
	// back through this one.
	post := c.AddChain(&nftables.Chain{Name: "post", Table: tbl, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource})
	c.AddRule(&nftables.Rule{Table: tbl, Chain: post, Exprs: []expr.Any{
		&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname(masqOut)},
		&expr.Masq{},
	}})
	for _, hook := range []*nftables.ChainHook{nftables.ChainHookPrerouting, nftables.ChainHookOutput} {
		ch := c.AddChain(&nftables.Chain{Name: fmt.Sprintf("nat%d", *hook), Table: tbl, Type: nftables.ChainTypeNAT,
			Hooknum: hook, Priority: nftables.ChainPriorityNATDest})
		for _, d := range rules {
			v, b := netip.MustParseAddr(d.vip), netip.MustParseAddr(d.backend)
			proto, off, fam := byte(unix.NFPROTO_IPV4), uint32(16), uint32(unix.NFPROTO_IPV4)
			if v.Is6() {
				proto, off, fam = unix.NFPROTO_IPV6, 24, unix.NFPROTO_IPV6
			}
			c.AddRule(&nftables.Rule{Table: tbl, Chain: ch, Exprs: []expr.Any{
				&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: off, Len: uint32(v.BitLen() / 8)},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: v.AsSlice()},
				&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{byte(d.port >> 8), byte(d.port)}},
				&expr.Immediate{Register: 1, Data: b.AsSlice()},
				&expr.Immediate{Register: 2, Data: []byte{byte(d.to >> 8), byte(d.to)}},
				&expr.NAT{Type: expr.NATTypeDestNAT, Family: fam, RegAddrMin: 1, RegProtoMin: 2, Specified: true},
			}})
		}
	}
	return c.Flush()
}

func ifname(n string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, n)
	return b
}

// serve answers each connection on ln with size bytes.
func serve(ln net.Listener, size int) {
	body := []byte(strings.Repeat("x", size))
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			_, _ = c.Write(body)
			_ = c.Close()
		}()
	}
}

func listen(t *testing.T, ns netns.NsHandle, network, address string, size int) {
	t.Helper()
	var ln net.Listener
	require.NoError(t, in(ns, func() error {
		var err error
		ln, err = net.Listen(network, address)
		return err
	}))
	t.Cleanup(func() { _ = ln.Close() })
	go serve(ln, size)
}

// fetch connects from local in ns to server and reads the whole reply.
func fetch(ns netns.NsHandle, local, server string) (int, error) {
	n := 0
	err := in(ns, func() error {
		d := net.Dialer{Timeout: 2 * time.Second}
		if local != "" {
			d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(local)}
		}
		c, err := d.Dial("tcp", server)
		if err != nil {
			return err
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		b, err := io.ReadAll(c)
		n = len(b)
		return err
	})
	return n, err
}

func TestNetnsSteering(t *testing.T) {
	netnsTest(t)
	self, err := netns.Get()
	require.NoError(t, err)
	router, pod, cpod, node2 := newNS(t), newNS(t), newNS(t), newNS(t)

	eth0 := veth(t, "eth0", []string{"198.51.100.2/24", "2001:db8:100::2/64"}, router, "r0", []string{"198.51.100.1/24", "2001:db8:100::1/64"})
	eth1 := veth(t, "eth1", []string{"192.0.2.2/24", "2001:db8:2::2/64"}, router, "r1", []string{"192.0.2.1/24", "2001:db8:2::1/64"})
	veth(t, "pod0", []string{"10.244.0.1/24", "fd00:244::1/64"}, pod, "eth0", []string{"10.244.0.2/24", "fd00:244::2/64"})
	veth(t, "pod1", []string{"10.244.1.1/24", "fd00:245::1/64"}, cpod, "eth0", []string{"10.244.1.2/24", "fd00:245::2/64"})
	n2 := veth(t, "n2", []string{"10.250.0.1/24", "fd00:250::1/64"}, node2, "eth0", []string{"10.250.0.2/24", "fd00:250::2/64"})
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: n2.Attrs().Index, Dst: prefix("10.244.2.0/24"), Gw: net.ParseIP("10.250.0.2")}))
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: n2.Attrs().Index, Dst: prefix("fd00:246::/64"), Gw: net.ParseIP("fd00:250::2")}))
	require.NoError(t, in(node2, func() error {
		l, err := netlink.LinkByName("lo")
		if err != nil {
			return err
		}
		if err := netlink.LinkSetUp(l); err != nil {
			return err
		}
		for _, a := range []string{remoteIP4 + "/32", remoteIP6 + "/128"} {
			if err := addr(l, a); err != nil {
				return err
			}
		}
		e, err := netlink.LinkByName("eth0")
		if err != nil {
			return err
		}
		for _, gw := range []string{"10.250.0.1", "fd00:250::1"} {
			if err := netlink.RouteAdd(route(gw, e, 0)); err != nil {
				return err
			}
		}
		return nil
	}))
	lo, err := netlink.LinkByName("lo")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(lo))
	// The VIPs, as the announcer adds them.
	require.NoError(t, addr(eth0, vip4+"/24"))
	require.NoError(t, addr(eth0, vip6+"/64"))
	// eth0's MTU is lower than the pods': the large reply needs path MTU
	// discovery, through the steering.
	require.NoError(t, netlink.LinkSetMTU(eth0, 1280))

	// The node: two defaults, eth1's first; forwarding; strict rp_filter.
	require.NoError(t, netlink.RouteAdd(route("192.0.2.1", eth1, 100)))
	require.NoError(t, netlink.RouteAdd(route("198.51.100.1", eth0, 200)))
	require.NoError(t, netlink.RouteAdd(route("2001:db8:2::1", eth1, 100)))
	require.NoError(t, netlink.RouteAdd(route("2001:db8:100::1", eth0, 200)))
	for _, s := range [][2]string{{"ipv4/ip_forward", "1"}, {"ipv6/conf/all/forwarding", "1"},
		{"ipv4/conf/all/rp_filter", "1"}, {"ipv4/conf/eth0/rp_filter", "1"}, {"ipv4/conf/eth1/rp_filter", "1"}} {
		require.NoError(t, sysctl(s[0], s[1]))
	}
	require.NoError(t, rpfilter6(self))
	// An egress pool rule on eth1 (0x81, egress's value for pool interface
	// 0): steering's values never match it.
	mask := uint32(0xff)
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth1.Attrs().Index, Gw: net.ParseIP("192.0.2.1"), Table: 7900}))
	egressRule := netlink.NewRule()
	egressRule.Priority, egressRule.Mark, egressRule.Mask, egressRule.Table = 81, 0x81, &mask, 7900
	require.NoError(t, netlink.RuleAdd(egressRule))

	// The router: the client on its loopback, strict reverse-path checks.
	require.NoError(t, in(router, func() error {
		l, err := netlink.LinkByName("lo")
		if err != nil {
			return err
		}
		if err := netlink.LinkSetUp(l); err != nil {
			return err
		}
		for _, a := range []string{client4 + "/32", client6 + "/128"} {
			if err := addr(l, a); err != nil {
				return err
			}
		}
		// arp_announce 2: the router asks for the node with its own
		// address, as a router forwarding a client's traffic does, not the
		// client's (the node's strict check would ignore that request).
		for _, s := range [][2]string{{"ipv4/conf/all/rp_filter", "1"}, {"ipv4/conf/r0/rp_filter", "1"}, {"ipv4/conf/r1/rp_filter", "1"},
			{"ipv4/conf/all/arp_announce", "2"}} {
			if err := sysctl(s[0], s[1]); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, rpfilter6(router))
	// The pods: default via the node.
	for ns, gws := range map[netns.NsHandle][2]string{pod: {"10.244.0.1", "fd00:244::1"}, cpod: {"10.244.1.1", "fd00:245::1"}} {
		require.NoError(t, in(ns, func() error {
			l, err := netlink.LinkByName("eth0")
			if err != nil {
				return err
			}
			for _, gw := range gws {
				if err := netlink.RouteAdd(route(gw, l, 0)); err != nil {
					return err
				}
			}
			return nil
		}))
	}

	// kube-proxy: port 80 to the pod, 81 to the node itself, 82 to the
	// pod on the second node.
	require.NoError(t, writeDNAT([]dnat{
		{vip4, 80, podIP4, 8080}, {vip6, 80, podIP6, 8080},
		{vip4, 81, hostIP4, 8081}, {vip6, 81, hostIP6, 8081},
		{vip4, 82, remoteIP4, 8080}, {vip6, 82, remoteIP6, 8080},
	}, "n2"))
	const big = 64 << 10
	listen(t, pod, "tcp4", "0.0.0.0:8080", big)
	listen(t, pod, "tcp6", "[::]:8080", big)
	listen(t, self, "tcp4", "0.0.0.0:8081", 100)
	listen(t, self, "tcp6", "[::]:8081", 100)
	listen(t, node2, "tcp4", "0.0.0.0:8080", big)
	listen(t, node2, "tcp6", "[::]:8080", big)

	type check struct {
		name          string
		ns            netns.NsHandle
		local, server string
		size          int
	}
	offLink := []check{
		{"IPv4 off-link client, pod backend", router, client4, net.JoinHostPort(vip4, "80"), big},
		{"IPv6 off-link client, pod backend", router, client6, net.JoinHostPort(vip6, "80"), big},
		{"IPv4 off-link client, host-network backend", router, client4, net.JoinHostPort(vip4, "81"), 100},
		{"IPv6 off-link client, host-network backend", router, client6, net.JoinHostPort(vip6, "81"), 100},
		{"IPv4 off-link client, pod backend on another node", router, client4, net.JoinHostPort(vip4, "82"), big},
		{"IPv6 off-link client, pod backend on another node", router, client6, net.JoinHostPort(vip6, "82"), big},
	}
	inCluster := []check{
		{"IPv4 pod client on the VIP's node", cpod, "", net.JoinHostPort(vip4, "80"), big},
		{"IPv6 pod client on the VIP's node", cpod, "", net.JoinHostPort(vip6, "80"), big},
		{"IPv4 pod client, host-network backend", cpod, "", net.JoinHostPort(vip4, "81"), 100},
		{"IPv6 pod client, host-network backend", cpod, "", net.JoinHostPort(vip6, "81"), 100},
		{"IPv4 host-network client, pod backend", self, "", net.JoinHostPort(vip4, "80"), big},
		{"IPv6 host-network client, pod backend", self, "", net.JoinHostPort(vip6, "80"), big},
		{"IPv4 host-network client, host-network backend", self, "", net.JoinHostPort(vip4, "81"), 100},
		{"IPv6 host-network client, host-network backend", self, "", net.JoinHostPort(vip6, "81"), 100},
	}

	// Without steering an off-link client gets nothing: the node's strict
	// check drops what eth0 brings, the router's what eth1 does.
	for _, c := range offLink {
		_, err := fetch(c.ns, c.local, c.server)
		assert.Error(t, err, "unsteered: %s", c.name)
	}

	o := replyroute.New(log.NewNopLogger(), replyroute.Deps{
		EnsureSrcValidMark: datapath.EnsureSrcValidMark,
		ResetSrcValidMark:  datapath.ResetSrcValidMark,
	})
	go o.Run()
	o.Want(map[netip.Addr]replyroute.VIP{
		netip.MustParseAddr(vip4): {Ifindex: eth0.Attrs().Index, Ifname: "eth0"},
		netip.MustParseAddr(vip6): {Ifindex: eth0.Attrs().Index, Ifname: "eth0"},
	})
	require.Eventually(t, func() bool {
		s4, ok4 := o.Status(eth0.Attrs().Index, false)
		s6, ok6 := o.Status(eth0.Attrs().Index, true)
		return ok4 && ok6 && s4.Steered() && s6.Steered()
	}, 5*time.Second, 50*time.Millisecond)
	s, _ := o.Status(eth0.Attrs().Index, false)
	assert.Equal(t, "198.51.100.1", s.Via)
	assert.Equal(t, "1", srcValidMark(t, "eth0"))

	for _, c := range append(offLink, inCluster...) {
		n, err := fetch(c.ns, c.local, c.server)
		if assert.NoError(t, err, c.name) {
			assert.Equal(t, c.size, n, c.name)
		}
	}

	// The nft tool reads the tables: operators, and tools that list the
	// ruleset, can't trip on them.
	for fam, vip := range map[string]string{"ip": vip4, "ip6": vip6} {
		out, err := exec.Command(nftPath(t), "list", "table", fam, replyroute.NftTable).CombinedOutput()
		require.NoError(t, err, "nft list table %s: %s", fam, out)
		assert.Contains(t, string(out), vip, fam)
		assert.Contains(t, string(out), "ct original", fam)
	}
	out, err := exec.Command(nftPath(t), "list", "ruleset").CombinedOutput()
	require.NoError(t, err, "nft list ruleset: %s", out)

	// Another program deletes a table (nft flush ruleset): the next sync
	// writes it again.
	c, err := nftables.New()
	require.NoError(t, err)
	c.DelTable(&nftables.Table{Family: nftables.TableFamilyIPv6, Name: replyroute.NftTable})
	require.NoError(t, c.Flush())
	_, err = fetch(router, client6, net.JoinHostPort(vip6, "80"))
	require.Error(t, err, "the ip6 table is gone")
	o.Want(map[netip.Addr]replyroute.VIP{
		netip.MustParseAddr(vip4): {Ifindex: eth0.Attrs().Index, Ifname: "eth0"},
		netip.MustParseAddr(vip6): {Ifindex: eth0.Attrs().Index, Ifname: "eth0"},
	})
	require.Eventually(t, func() bool {
		_, err := c.ListTableOfFamily(replyroute.NftTable, nftables.TableFamilyIPv6)
		return err == nil
	}, 5*time.Second, 50*time.Millisecond)
	for _, c := range offLink {
		n, err := fetch(c.ns, c.local, c.server)
		if assert.NoError(t, err, "rewritten: %s", c.name) {
			assert.Equal(t, c.size, n, c.name)
		}
	}

	// Steering's state, one rule at each pref per family, then gone with
	// the last VIP.
	steeringPrefs := []int{replyroute.PrefLocal, replyroute.PrefMain, replyroute.PrefTable}
	for _, fam := range []int{unix.AF_INET, unix.AF_INET6} {
		rules, err := netlink.RuleList(fam)
		require.NoError(t, err)
		prefs := map[int]int{}
		for _, r := range rules {
			prefs[r.Priority]++
		}
		for _, p := range steeringPrefs {
			assert.Equal(t, 1, prefs[p], "family %d pref %d", fam, p)
		}
	}
	o.Want(nil)
	require.Eventually(t, func() bool {
		_, ok4 := o.Status(eth0.Attrs().Index, false)
		_, ok6 := o.Status(eth0.Attrs().Index, true)
		return !ok4 && !ok6
	}, 5*time.Second, 50*time.Millisecond)
	for _, fam := range []int{unix.AF_INET, unix.AF_INET6} {
		rules, err := netlink.RuleList(fam)
		require.NoError(t, err)
		for _, r := range rules {
			assert.NotContains(t, steeringPrefs, r.Priority, "family %d", fam)
		}
		routes, err := netlink.RouteListFiltered(fam, &netlink.Route{Table: replyroute.TableBase}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		assert.Empty(t, routes, "family %d", fam)
	}
	for _, fam := range []nftables.TableFamily{nftables.TableFamilyIPv4, nftables.TableFamilyIPv6} {
		tables, err := c.ListTablesOfFamily(fam)
		require.NoError(t, err)
		for _, tb := range tables {
			assert.NotEqual(t, replyroute.NftTable, tb.Name, "family %d", fam)
		}
	}
	assert.Equal(t, "0", srcValidMark(t, "eth0"), "reset with the last VIP")
	for _, c := range offLink {
		_, err := fetch(c.ns, c.local, c.server)
		assert.Error(t, err, "unsteered again: %s", c.name)
	}
	o.Close(5 * time.Second)

	// On an egress pool interface src_valid_mark is egress's too: steering
	// turns it on but leaves it on when its last VIP goes.
	pool := replyroute.New(log.NewNopLogger(), replyroute.Deps{
		EnsureSrcValidMark: datapath.EnsureSrcValidMark,
		ResetSrcValidMark:  datapath.ResetSrcValidMark,
		EgressPool:         func(ifindex int) bool { return ifindex == eth0.Attrs().Index },
	})
	go pool.Run()
	pool.Want(map[netip.Addr]replyroute.VIP{netip.MustParseAddr(vip4): {Ifindex: eth0.Attrs().Index, Ifname: "eth0"}})
	require.Eventually(t, func() bool {
		s, ok := pool.Status(eth0.Attrs().Index, false)
		return ok && s.Steered()
	}, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, "1", srcValidMark(t, "eth0"))
	pool.Want(nil)
	require.Eventually(t, func() bool {
		_, ok := pool.Status(eth0.Attrs().Index, false)
		return !ok
	}, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, "1", srcValidMark(t, "eth0"), "an egress pool interface keeps it")
	pool.Close(5 * time.Second)
}

// nftPath is the nft tool: PURELB_NFT, else on the PATH or in /usr/sbin.
func nftPath(t *testing.T) string {
	if p := os.Getenv("PURELB_NFT"); p != "" {
		return p
	}
	if p, err := exec.LookPath("nft"); err == nil {
		return p
	}
	if _, err := os.Stat("/usr/sbin/nft"); err == nil {
		return "/usr/sbin/nft"
	}
	t.Fatal("no nft tool: set PURELB_NFT")
	return ""
}

func srcValidMark(t *testing.T, ifname string) string {
	b, err := os.ReadFile("/proc/sys/net/ipv4/conf/" + ifname + "/src_valid_mark")
	require.NoError(t, err)
	return strings.TrimSpace(string(b))
}
