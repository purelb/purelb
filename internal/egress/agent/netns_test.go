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

package agent

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/link"
	"github.com/go-kit/log"
	"github.com/google/nftables"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"purelb.io/internal/bpfpin"
	"purelb.io/internal/egress/cnisock"
	"purelb.io/internal/egress/datapath"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// The netns tests run the agent's datapath apply in a network namespace
// with a pin directory in bpffs. They need CAP_SYS_ADMIN (for the
// namespace; the apply itself runs without it, as the agent does),
// CAP_NET_ADMIN, CAP_BPF and the geneve module;
// PURELB_NETNS_TESTS=required turns a skip into a failure.
func skipOrFailNetns(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("PURELB_NETNS_TESTS") == "required" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

// sandbox locks the test to a thread in a new network namespace with an
// underlay interface (eth0: 10.0.0.1/24, fd00::1/64, MTU 1500), and
// returns a pin directory in bpffs.
func sandbox(t *testing.T) string {
	t.Helper()
	runtime.LockOSThread()
	orig, err := netns.Get()
	require.NoError(t, err)
	ns, err := netns.New()
	if err != nil {
		_ = orig.Close()
		runtime.UnlockOSThread()
		skipOrFailNetns(t, "creating a network namespace: %v", err)
	}
	t.Cleanup(func() {
		_ = netns.Set(orig)
		_ = ns.Close()
		_ = orig.Close()
		runtime.UnlockOSThread()
	})
	if !bpfpin.Usable("/sys/fs/bpf") {
		skipOrFailNetns(t, "no bpffs at /sys/fs/bpf")
	}
	dir, err := os.MkdirTemp("/sys/fs/bpf", "egress-agent-test-")
	if err != nil {
		skipOrFailNetns(t, "creating a pin directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	lo, err := netlink.LinkByName("lo")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(lo))
	require.NoError(t, netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth0", MTU: 1500}}))
	eth0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	for _, a := range []string{"10.0.0.1/24", "fd00::1/64"} {
		addr, err := netlink.ParseAddr(a)
		require.NoError(t, err)
		addr.Flags = unix.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(eth0, addr))
	}
	require.NoError(t, netlink.LinkSetUp(eth0))
	return dir
}

// asAgent runs fn on this thread without CAP_SYS_ADMIN, the agent's
// capabilities (CAP_SYS_ADMIN would also count as CAP_PERFMON to the
// verifier). Capabilities are per thread, and the test is locked to its
// thread by sandbox.
func asAgent(t *testing.T, fn func()) {
	t.Helper()
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	require.NoError(t, unix.Capget(&hdr, &data[0]))
	saved := data
	data[0].Effective &^= 1 << unix.CAP_SYS_ADMIN
	require.NoError(t, unix.Capset(&hdr, &data[0]))
	defer func() { require.NoError(t, unix.Capset(&hdr, &saved[0])) }()
	fn()
}

func newNetnsAgent(dir string) *Agent {
	a := New(log.NewNopLogger(), "node-a", "purelb-system")
	a.dp.pinRoot = dir
	return a
}

func want(nodes ...dpNode) dpWant {
	return dpWant{self: "node-a", nodes: append([]dpNode{node("node-a", "10.0.0.1", "fd00::1")}, nodes...)}
}

func node(name, v4, v6 string) dpNode {
	n := dpNode{name: name}
	n.v4, _ = netip.ParseAddr(v4)
	n.v6, _ = netip.ParseAddr(v6)
	return n
}

func apply(t *testing.T, a *Agent, w dpWant) *purelbv2.EgressCapability {
	t.Helper()
	var c *purelbv2.EgressCapability
	var err error
	asAgent(t, func() { c, err = a.applyDatapath(w) })
	require.NoError(t, err)
	require.True(t, c.EgressCapable)
	return c
}

// close stands in for the agent exiting: its descriptors go, its pins
// stay.
func closeAgent(a *Agent) {
	for _, l := range a.dp.links {
		_ = l.Close()
	}
	_ = a.dp.objs.Close()
	a.dp.nl.Close()
}

func progID(t *testing.T, p *ebpf.Program) ebpf.ProgramID {
	t.Helper()
	info, err := p.Info()
	require.NoError(t, err)
	id, ok := info.ID()
	require.True(t, ok)
	return id
}

func chain(t *testing.T, ifindex int, hook ebpf.AttachType) []ebpf.ProgramID {
	t.Helper()
	res, err := link.QueryPrograms(link.QueryOptions{Target: ifindex, Attach: hook})
	require.NoError(t, err)
	var ids []ebpf.ProgramID
	for _, p := range res.Programs {
		ids = append(ids, p.ID)
	}
	return ids
}

// pinnedLink is the ID and interface of the link pinned at path.
func pinnedLink(t *testing.T, path string) (link.ID, int) {
	t.Helper()
	l, err := link.LoadPinnedLink(path, nil)
	require.NoError(t, err)
	defer l.Close()
	info, err := l.Info()
	require.NoError(t, err)
	return info.ID, int(info.TCX().Ifindex)
}

func nodeIDs(t *testing.T, a *Agent) []uint64 {
	t.Helper()
	var ids []uint64
	var k uint64
	var v []byte
	it := a.dp.objs.Nodes.Iterate()
	for it.Next(&k, &v) {
		ids = append(ids, k)
	}
	require.NoError(t, it.Err())
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func ids(names ...string) []uint64 {
	var ids []uint64
	for _, n := range names {
		ids = append(ids, datapath.NodeID(n))
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// setElems is the members of the hardening sets named.
func setElems(t *testing.T, names ...string) []string {
	t.Helper()
	c, err := nftables.New()
	require.NoError(t, err)
	tbl := &nftables.Table{Family: nftables.TableFamilyINet, Name: datapath.NftTable}
	var out []string
	for _, n := range names {
		set, err := c.GetSetByName(tbl, n)
		require.NoError(t, err, n)
		elems, err := c.GetSetElements(set)
		require.NoError(t, err, n)
		for _, e := range elems {
			a, _ := netip.AddrFromSlice(e.Key)
			out = append(out, a.String())
		}
	}
	sort.Strings(out)
	return out
}

// dummy adds an up dummy interface with addrs and returns its ifindex.
func dummy(t *testing.T, name string, addrs ...string) int {
	t.Helper()
	require.NoError(t, netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}))
	l, err := netlink.LinkByName(name)
	require.NoError(t, err)
	for _, a := range addrs {
		addr, err := netlink.ParseAddr(a)
		require.NoError(t, err)
		addr.Flags = unix.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(l, addr))
	}
	require.NoError(t, netlink.LinkSetUp(l))
	return l.Attrs().Index
}

func tableDsts(t *testing.T, table int) []string {
	t.Helper()
	var dsts []string
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		routes, err := netlink.RouteListFiltered(fam, &netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		for _, r := range routes {
			if r.Type == unix.RTN_THROW {
				continue // the cluster networks (throws)
			}
			d := "default"
			if r.Dst != nil {
				if ones, _ := r.Dst.Mask.Size(); ones != 0 {
					d = r.Dst.String()
				}
			}
			dsts = append(dsts, d)
		}
	}
	sort.Strings(dsts)
	return dsts
}

func throws(t *testing.T, table int) []string {
	t.Helper()
	var dsts []string
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		routes, err := netlink.RouteListFiltered(fam, &netlink.Route{Table: table, Type: unix.RTN_THROW},
			netlink.RT_FILTER_TABLE|netlink.RT_FILTER_TYPE)
		require.NoError(t, err)
		for _, r := range routes {
			dsts = append(dsts, r.Dst.String())
		}
	}
	sort.Strings(dsts)
	return dsts
}

// TestNetnsApplyDatapath runs the agent's datapath apply as the agent does:
// a first apply, a repeat that changes nothing, a node leaving, the tunnel
// device deleted under it, and an agent restart that takes over its pins
// with a node gone meanwhile.
func TestNetnsApplyDatapath(t *testing.T) {
	dir := sandbox(t)
	announce := filepath.Join(dir, "pl_announce-"+datapath.TunnelName)
	steer := filepath.Join(dir, "pl_steer-"+datapath.TunnelName)

	// First apply: the tunnel, every other node, both programs, pinned.
	a := newNetnsAgent(dir)
	c := apply(t, a, planned(want(node("node-b", "10.0.0.2", "fd00::2"), node("node-c", "10.0.0.3", ""))))
	assert.Equal(t, datapath.ModeL3, c.TunnelEncapsulation, "Auto resolves to L3 where the kernel supports it")
	assert.Equal(t, dir, a.dp.pinDir)
	tun, err := netlink.LinkByName(datapath.TunnelName)
	require.NoError(t, err)
	g, ok := tun.(*netlink.Geneve)
	require.True(t, ok)
	assert.True(t, g.FlowBased)
	assert.Equal(t, uint16(6082), g.Dport)
	assert.Equal(t, []ebpf.ProgramID{progID(t, a.dp.objs.PlAnnounceTun)}, chain(t, tun.Attrs().Index, ebpf.AttachTCXIngress))
	assert.Equal(t, []ebpf.ProgramID{progID(t, a.dp.objs.PlSteer)}, chain(t, tun.Attrs().Index, ebpf.AttachTCXEgress))
	announceID, ifindex := pinnedLink(t, announce)
	assert.Equal(t, tun.Attrs().Index, ifindex)
	steerID, _ := pinnedLink(t, steer)
	assert.FileExists(t, filepath.Join(dir, "nodes"), "state maps are pinned")
	nf := newNetnsAgent(dir)
	nf.restoreStage()
	assert.Nil(t, nf.stage.Load(), "a netfilter node's pins are no eBPF stage")
	assert.Equal(t, ids("node-b", "node-c"), nodeIDs(t, a), "every node but this one")
	allThrows := []string{"10.0.0.2/32", "10.0.0.3/32", "fd00::2/128"}
	assert.Subset(t, throws(t, datapath.TunnelTable), allThrows)
	assert.Subset(t, throws(t, datapath.ProhibitTable), allThrows)
	assert.Subset(t, throws(t, datapath.ReplyTable), allThrows)
	assert.Equal(t, []string{"80 0x80 7800", "80 0x80 7800"}, egressRules(t), "no slot yet: the reply rule, both families")
	assert.Equal(t, []string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "fd00::1", "fd00::2"}, setElems(t, "nodes4", "nodes6"),
		"the hardening chains admit every node's underlay, this one's included")

	// The same state again changes nothing.
	apply(t, a, planned(want(node("node-b", "10.0.0.2", "fd00::2"), node("node-c", "10.0.0.3", ""))))
	tun2, err := netlink.LinkByName(datapath.TunnelName)
	require.NoError(t, err)
	assert.Equal(t, tun.Attrs().Index, tun2.Attrs().Index, "the tunnel is kept")
	id, _ := pinnedLink(t, announce)
	assert.Equal(t, announceID, id, "the link is kept")
	assert.Len(t, chain(t, tun.Attrs().Index, ebpf.AttachTCXIngress), 1)
	assert.Len(t, chain(t, tun.Attrs().Index, ebpf.AttachTCXEgress), 1)

	// A node leaves: its entry and throw routes go.
	apply(t, a, planned(want(node("node-b", "10.0.0.2", "fd00::2"))))
	assert.Equal(t, ids("node-b"), nodeIDs(t, a))
	assert.Subset(t, throws(t, datapath.TunnelTable), []string{"10.0.0.2/32", "fd00::2/128"})
	assert.NotContains(t, throws(t, datapath.TunnelTable), "10.0.0.3/32")
	assert.Equal(t, []string{"10.0.0.1", "10.0.0.2", "fd00::1", "fd00::2"}, setElems(t, "nodes4", "nodes6"))

	// The tunnel device deleted under the agent: a new one, programs
	// attached to it, the stale pins replaced.
	require.NoError(t, netlink.LinkDel(tun))
	apply(t, a, want(node("node-b", "10.0.0.2", "fd00::2"), node("node-c", "10.0.0.3", "")))
	tun, err = netlink.LinkByName(datapath.TunnelName)
	require.NoError(t, err)
	assert.NotEqual(t, tun2.Attrs().Index, tun.Attrs().Index)
	assert.Equal(t, []ebpf.ProgramID{progID(t, a.dp.objs.PlAnnounceTun)}, chain(t, tun.Attrs().Index, ebpf.AttachTCXIngress))
	assert.Equal(t, []ebpf.ProgramID{progID(t, a.dp.objs.PlSteer)}, chain(t, tun.Attrs().Index, ebpf.AttachTCXEgress))
	announceID, ifindex = pinnedLink(t, announce)
	assert.Equal(t, tun.Attrs().Index, ifindex)
	steerID, ifindex = pinnedLink(t, steer)
	assert.Equal(t, tun.Attrs().Index, ifindex)

	// The agent exits; node-c leaves while it is down; the next agent
	// takes over the tunnel and the pinned links in place, with its own
	// programs, and drops node-c from the pinned node map.
	closeAgent(a)
	assert.Len(t, chain(t, tun.Attrs().Index, ebpf.AttachTCXIngress), 1, "pinned links outlive the agent")
	b := newNetnsAgent(dir)
	apply(t, b, planned(want(node("node-b", "10.0.0.2", "fd00::2"))))
	tun2, err = netlink.LinkByName(datapath.TunnelName)
	require.NoError(t, err)
	assert.Equal(t, tun.Attrs().Index, tun2.Attrs().Index, "the tunnel is kept across the restart")
	id, _ = pinnedLink(t, announce)
	assert.Equal(t, announceID, id, "pl_announce's link is taken over, not replaced")
	id, _ = pinnedLink(t, steer)
	assert.Equal(t, steerID, id, "pl_steer's link is taken over, not replaced")
	assert.Equal(t, []ebpf.ProgramID{progID(t, b.dp.objs.PlAnnounceTun)}, chain(t, tun.Attrs().Index, ebpf.AttachTCXIngress))
	assert.Equal(t, []ebpf.ProgramID{progID(t, b.dp.objs.PlSteer)}, chain(t, tun.Attrs().Index, ebpf.AttachTCXEgress))
	assert.Equal(t, ids("node-b"), nodeIDs(t, b), "a node that left while the agent was down is dropped")
	assert.NotContains(t, throws(t, datapath.TunnelTable), "10.0.0.3/32")
	closeAgent(b)
}

// More Nodes than the node map holds (every Node with an InternalIP counts,
// egress or not): egress spans the first ones by name, the map's size with
// this node included, so every node takes the same set. A node among them
// writes the others and applies in full, again and again; a node past
// them writes no peers and isn't egress-capable (TooManyNodes), so the
// allocator leaves it out.
func TestNetnsApplyDatapathNodeLimit(t *testing.T) {
	dir := sandbox(t)
	const total, self = 1030, 3
	nodesWith := func(self int) []dpNode {
		var nodes []dpNode
		for i := range total {
			n := node(fmt.Sprintf("n%04d", i), fmt.Sprintf("10.1.%d.%d", i>>8, i&0xff), "")
			if i == self {
				n = node(n.name, "10.0.0.1", "fd00::1") // the sandbox's underlay
			}
			nodes = append(nodes, n)
		}
		return nodes
	}
	nodes := nodesWith(self)
	a := newNetnsAgent(dir)
	const limit = 1024 // the node map's size
	var peers []string
	for _, n := range nodes[:limit] {
		if n.name != nodes[self].name {
			peers = append(peers, n.name)
		}
	}
	w := planned(dpWant{self: nodes[self].name, nodes: nodes})
	apply(t, a, w)
	require.Equal(t, uint32(limit), a.dp.objs.Nodes.MaxEntries())
	assert.Equal(t, ids(peers...), nodeIDs(t, a), "the first %d by name, but this one", limit)
	assert.Equal(t, total-limit, a.dp.nodesLeft)
	assert.Empty(t, health(a.dp, w, nil).nodeLimit)
	apply(t, a, w) // again: nothing past the map's size makes it fail
	assert.Len(t, nodeIDs(t, a), limit-1)
	closeAgent(a)

	// Past the set: no peers, not capable, TooManyNodes.
	last := total - 1
	nodes = nodesWith(last)
	b := newNetnsAgent(dir)
	w = planned(dpWant{self: nodes[last].name, nodes: nodes})
	var c *purelbv2.EgressCapability
	var err error
	asAgent(t, func() { c, err = b.applyDatapath(w) })
	require.NoError(t, err)
	assert.False(t, c.EgressCapable)
	assert.Empty(t, nodeIDs(t, b), "no peers: none would take its tunnel traffic")
	conds := b.nodeConditions(c, health(b.dp, w, nil), nil)
	cond := meta.FindStatusCondition(conds, condDatapathCompatible)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "TooManyNodes", cond.Reason)
	assert.Contains(t, cond.Message, "1030 Nodes")
	closeAgent(b)
}

// TestNetnsApplyDatapathL2 forces L2: the device carries this node's
// tunnel MAC and does no ARP.
func TestNetnsApplyDatapathL2(t *testing.T) {
	dir := sandbox(t)
	a := newNetnsAgent(dir)
	w := want(node("node-b", "10.0.0.2", "fd00::2"))
	w.spec.TunnelEncapsulation = datapath.ModeL2
	c := apply(t, a, w)
	defer closeAgent(a)
	assert.Equal(t, datapath.ModeL2, c.TunnelEncapsulation)
	tun, err := netlink.LinkByName(datapath.TunnelName)
	require.NoError(t, err)
	assert.Equal(t, datapath.TunnelMAC(datapath.NodeID("node-a")).String(), tun.Attrs().HardwareAddr.String())
	assert.NotZero(t, tun.Attrs().RawFlags&unix.IFF_NOARP)
	assert.False(t, tun.(*netlink.Geneve).InnerProtoInherit)
}

// TestNetnsApplyDatapathPools numbers pool interfaces, mirrors their
// tables and reports what each lacks; a restarted agent keeps the numbers
// its predecessor gave them.
func TestNetnsApplyDatapathPools(t *testing.T) {
	dir := sandbox(t)
	pool0 := dummy(t, "pool0", "192.0.2.1/24", "2001:db8:1::1/64")
	pool1 := dummy(t, "pool1", "198.51.100.1/24")
	require.NoError(t, netlink.RouteAdd(&netlink.Route{Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
		Gw: net.ParseIP("192.0.2.254"), LinkIndex: pool0}))

	a := newNetnsAgent(dir)
	w := want(node("node-b", "10.0.0.2", "fd00::2"))
	w.pools = map[int]dpPool{pool0: {name: "pool0", v4: true, v6: true}}
	apply(t, a, w)
	assert.Equal(t, map[int]uint32{pool0: 0}, a.dp.pools)
	recovered, err := a.dp.objs.RecoverPoolInterfaces()
	require.NoError(t, err)
	assert.Equal(t, map[int]uint32{pool0: 0}, recovered, "pool_ifs names it")
	assert.Equal(t, []string{"192.0.2.0/24", "2001:db8:1::/64", "default", "fe80::/64"}, tableDsts(t, datapath.PoolTable(0)))
	assert.Contains(t, throws(t, datapath.PoolTable(0)), "198.51.100.0/24",
		"the cluster networks are thrown (here pool1's subnet: no default route leaves it)")
	assert.Equal(t, poolReport{noGateway6: true}, a.dp.reports[pool0], "no IPv6 default, arp_announce 0")
	assert.Equal(t, map[int]bool{pool0: true}, a.poolSet(), "the route watcher follows it")

	w.pools[pool1] = dpPool{name: "pool1", v4: true}
	apply(t, a, w)
	assert.Equal(t, map[int]uint32{pool0: 0, pool1: 1}, a.dp.pools)
	assert.Equal(t, poolReport{noGateway4: true}, a.dp.reports[pool1])

	// On the eBPF stage, a pool interface smaller than the IPv4 default
	// route's MTU is reported (#20); the netfilter stage fragments.
	l1, err := netlink.LinkByIndex(pool1)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetMTU(l1, 1400))
	require.NoError(t, a.syncPools(a.dp, w, nil))
	assert.Equal(t, poolReport{noGateway4: true}, a.dp.reports[pool1], "netfilter stage")
	w.ebpf = true
	require.NoError(t, a.syncPools(a.dp, w, nil))
	assert.Equal(t, poolReport{noGateway4: true, tooBig: 1400}, a.dp.reports[pool1], "eBPF stage")
	assert.Equal(t, poolReport{noGateway6: true}, a.dp.reports[pool0], "the default route's own interface")
	w.ebpf = false

	// Restarted with pool0 gone: pool1 keeps table 7901, pool0's is emptied.
	closeAgent(a)
	b := newNetnsAgent(dir)
	defer closeAgent(b)
	delete(w.pools, pool0)
	apply(t, b, w)
	assert.Equal(t, map[int]uint32{pool1: 1}, b.dp.pools)
	recovered, err = b.dp.objs.RecoverPoolInterfaces()
	require.NoError(t, err)
	assert.Equal(t, map[int]uint32{pool1: 1}, recovered)
	assert.Empty(t, tableDsts(t, datapath.PoolTable(0)))
	assert.Equal(t, []string{"198.51.100.0/24", "fe80::/64"}, tableDsts(t, datapath.PoolTable(1)))
}

// runWatcher runs a watcher on a thread in the test's namespace until the
// test ends, and returns a function reporting whether it kicked within a
// wait. It requires the first kick, made on subscribing.
func runWatcher(t *testing.T, run func(stop <-chan struct{}, kick func())) func(time.Duration) bool {
	t.Helper()
	ns, err := netns.Get()
	require.NoError(t, err)
	kicks := make(chan struct{}, 16)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); _ = ns.Close() })
	go func() {
		runtime.LockOSThread() // discarded with the goroutine
		if netns.Set(ns) != nil {
			return
		}
		run(stop, func() {
			select {
			case kicks <- struct{}{}:
			default:
			}
		})
	}()
	kicked := func(wait time.Duration) bool {
		select {
		case <-kicks:
			return true
		case <-time.After(wait):
			return false
		}
	}
	require.True(t, kicked(2*time.Second), "once on subscribing")
	return kicked
}

// settle drains the kicks one change made.
func settle(kicked func(time.Duration) bool) {
	for kicked(100 * time.Millisecond) {
	}
}

// TestNetnsWatchRoutes wakes the datapath for main-table routes out of a
// pool interface, for routes deleted from the agent's own tables, and for
// any other route outside the local table, which may change the cluster
// networks (design 6.3); not for routes added to its own tables or the
// local table.
func TestNetnsWatchRoutes(t *testing.T) {
	sandbox(t)
	pool0 := dummy(t, "pool0", "192.0.2.1/24", "2001:db8:1::1/64")
	pod0 := dummy(t, "pod0") // stands in for a pod's host-side device
	eth0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	applied := []netip.Prefix{netip.MustParsePrefix("10.244.0.0/16"), netip.MustParsePrefix("fd04::/48")}
	// A route there before the watcher subscribes: read then, so sending
	// it again unchanged doesn't kick. IPv6: the kernel tells of an IPv6
	// route replaced unchanged, not of an IPv4 one.
	before := &netlink.Route{Dst: cidrNet("fd05::/64"), LinkIndex: pod0}
	require.NoError(t, netlink.RouteAdd(before))
	kicked := runWatcher(t, func(stop <-chan struct{}, kick func()) {
		watchRoutes(log.NewNopLogger(), stop, func() map[int]bool { return map[int]bool{pool0: true} },
			func() []netip.Prefix { return applied }, kick)
	})

	for _, r := range []*netlink.Route{
		{Dst: cidrNet("203.0.113.0/24"), Gw: net.ParseIP("192.0.2.254"), LinkIndex: pool0},
		{Dst: cidrNet("2001:db8:9::/64"), Gw: net.ParseIP("2001:db8:1::fe"), LinkIndex: pool0},
		{Dst: cidrNet("203.0.113.0/24"), LinkIndex: eth0.Attrs().Index, Table: 100},
		{Dst: cidrNet("198.18.0.0/24"), Gw: net.ParseIP("10.0.0.254"), LinkIndex: eth0.Attrs().Index},
		// A default route in another table (policy routing) changes the uplinks.
		{Gw: net.ParseIP("10.0.0.254"), LinkIndex: eth0.Attrs().Index, Table: 200},
		// A cluster network applied, itself: a block released, a node gone.
		{Dst: cidrNet("10.244.0.0/16"), LinkIndex: pod0},
		{Dst: cidrNet("fd04::/48"), LinkIndex: pod0},
	} {
		require.NoError(t, netlink.RouteAdd(r))
		assert.True(t, kicked(2*time.Second), "%v", r)
		settle(kicked)
	}
	// Routes the cluster networks can't change by: a CNI's per-pod routes
	// inside an applied network, link-local and multicast ones (a host
	// veth's fe80::/64).
	for _, r := range []*netlink.Route{
		{Dst: cidrNet("10.244.1.5/32"), LinkIndex: pod0},
		{Dst: cidrNet("fd04:0:0:1::5/128"), LinkIndex: pod0},
		{Dst: cidrNet("fe80:1::/64"), LinkIndex: pod0},
		{Dst: cidrNet("ff0e::/16"), LinkIndex: pod0},
		{Dst: cidrNet("239.1.0.0/16"), LinkIndex: pod0},
	} {
		require.NoError(t, netlink.RouteAdd(r))
		assert.False(t, kicked(300*time.Millisecond), "%v", r)
	}
	own := []*netlink.Route{
		{Dst: cidrNet("203.0.113.0/24"), Gw: net.ParseIP("192.0.2.254"), LinkIndex: pool0, Table: datapath.PoolTable(0)},
		{Dst: cidrNet("10.0.0.9/32"), Type: unix.RTN_THROW, Table: datapath.TunnelTable},
		{Dst: cidrNet("fd00::9/128"), Type: unix.RTN_THROW, Table: datapath.ProhibitTable},
	}
	for _, r := range append([]*netlink.Route{
		{Dst: cidrNet("192.0.2.77/32"), LinkIndex: pool0, Table: unix.RT_TABLE_LOCAL, Type: unix.RTN_LOCAL, Scope: netlink.SCOPE_HOST},
	}, own...) {
		require.NoError(t, netlink.RouteAdd(r))
		assert.False(t, kicked(300*time.Millisecond), "added to the local table or the agent's own: %v", r)
	}
	for _, r := range own {
		require.NoError(t, netlink.RouteDel(r))
		assert.True(t, kicked(2*time.Second), "deleted from the agent's own table %d", r.Table)
		settle(kicked)
	}
	// A route sent again unchanged (a CNI replacing its routes as it
	// resyncs them) changes nothing; changed, it kicks.
	for _, r := range []*netlink.Route{
		before,
		{Dst: cidrNet("10.244.0.0/16"), LinkIndex: pod0},
		{Dst: cidrNet("fd04::/48"), LinkIndex: pod0},
	} {
		require.NoError(t, netlink.RouteReplace(r))
		assert.False(t, kicked(500*time.Millisecond), "sent again unchanged: %v", r)
	}
	for _, r := range []*netlink.Route{
		{Dst: cidrNet("10.244.0.0/16"), LinkIndex: pool0},
		{Dst: cidrNet("fd04::/48"), LinkIndex: pool0},
	} {
		require.NoError(t, netlink.RouteReplace(r))
		assert.True(t, kicked(2*time.Second), "changed: %v", r)
		settle(kicked)
	}
}

// TestNetnsWatchTunnel wakes the datapath when the tunnel device goes
// down or away, and when a pod device comes or goes, and for no other
// device; it asks for a full pass (resync) once per subscription, not for
// an event.
func TestNetnsWatchTunnel(t *testing.T) {
	sandbox(t)
	tun := dummy(t, datapath.TunnelName)
	other := dummy(t, "other0")
	var resyncs, podKicks atomic.Int32
	kicked := runWatcher(t, func(stop <-chan struct{}, kick func()) {
		// Pod devices kick on their own (they owe no full apply), counted
		// apart and passed on.
		watchTunnel(log.NewNopLogger(), stop, kick, func(netlink.LinkUpdate) {
			podKicks.Add(1)
			kick()
		}, func() {
			resyncs.Add(1)
			kick()
		})
	})
	require.Eventually(t, func() bool { return resyncs.Load() == 1 }, 2*time.Second, 10*time.Millisecond, "subscribed")
	settle(kicked)

	o, err := netlink.LinkByIndex(other)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetDown(o))
	require.NoError(t, netlink.LinkDel(o))
	assert.False(t, kicked(300*time.Millisecond), "another device")
	l, err := netlink.LinkByIndex(tun)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetDown(l))
	assert.True(t, kicked(2*time.Second), "the tunnel set down")
	settle(kicked)
	require.NoError(t, netlink.LinkDel(l))
	assert.True(t, kicked(2*time.Second), "the tunnel deleted")
	settle(kicked)
	assert.Zero(t, podKicks.Load(), "the tunnel's events aren't a pod device's")

	// A pod device: a veth whose peer is in another namespace.
	require.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "vlocal0"}, PeerName: "vlocal1"}))
	assert.False(t, kicked(300*time.Millisecond), "a veth pair in this namespace isn't a pod's")
	settle(kicked)
	podNetns(t, "vpod0", "10.244.1.5/24")
	assert.True(t, kicked(2*time.Second), "a pod device came")
	settle(kicked)
	v, err := netlink.LinkByName("vpod0")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkDel(v))
	assert.True(t, kicked(2*time.Second), "a pod device went")
	assert.GreaterOrEqual(t, podKicks.Load(), int32(2), "a pod device's events are pod kicks")
	assert.Equal(t, int32(1), resyncs.Load(), "events kick, they don't resync")
}

// TestNetnsWatchAddrs: a placed IPv6 address the kernel deletes because
// DAD failed is reported lost; one another program removes while it is
// still tentative (netplan apply does, at a node address change) only
// kicks, so it is placed again at once instead of backing off as a DAD
// failure. Both kick.
func TestNetnsWatchAddrs(t *testing.T) {
	sandbox(t)
	require.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "dada"}, PeerName: "dadb"}))
	va, err := netlink.LinkByName("dada")
	require.NoError(t, err)
	vb, err := netlink.LinkByName("dadb")
	require.NoError(t, err)
	for _, l := range []netlink.Link{va, vb} {
		dad, err := os.ReadFile("/proc/sys/net/ipv6/conf/" + l.Attrs().Name + "/accept_dad")
		require.NoError(t, err)
		if string(dad) == "0\n" {
			skipOrFailNetns(t, "accept_dad is 0 on %s", l.Attrs().Name)
		}
		require.NoError(t, netlink.LinkSetUp(l))
	}
	// Polled here, not by require.Eventually: its condition runs on
	// another goroutine, outside the sandbox's namespace.
	poll := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(50 * time.Millisecond) {
			require.True(t, time.Now().Before(deadline), what)
		}
	}
	poll("dada up", func() bool {
		l, err := netlink.LinkByName("dada")
		return err == nil && l.Attrs().OperState == netlink.OperUp
	})

	dup := netip.MustParseAddr("2001:db8:dad::1")
	removed := netip.MustParseAddr("2001:db8:dad::2")
	var lostAddrs atomic.Pointer[[]netip.Addr] // lost calls, from the watcher's goroutine
	lostAddrs.Store(&[]netip.Addr{})
	kicked := runWatcher(t, func(stop <-chan struct{}, kick func()) {
		watchAddrs(log.NewNopLogger(), stop,
			func() map[netip.Addr]bool { return map[netip.Addr]bool{dup: true, removed: true} },
			func(a netip.Addr) {
				l := append(append([]netip.Addr{}, *lostAddrs.Load()...), a)
				lostAddrs.Store(&l)
			}, kick)
	})
	settle(kicked)
	add := func(l netlink.Link, a netip.Addr, flags int) *netlink.Addr {
		addr := &netlink.Addr{IPNet: &net.IPNet{IP: a.AsSlice(), Mask: net.CIDRMask(64, 128)},
			Flags: flags, ValidLft: 300, PreferedLft: 300}
		require.NoError(t, netlink.AddrAdd(l, addr))
		return addr
	}
	tentative := func(a netip.Addr) bool {
		list, err := netlink.AddrList(va, netlink.FAMILY_V6)
		require.NoError(t, err)
		for _, x := range list {
			if x.IP.Equal(a.AsSlice()) {
				return x.Flags&unix.IFA_F_TENTATIVE != 0
			}
		}
		return false
	}

	// Removed by a program while tentative: a kick, not lost.
	addr := add(va, removed, 0)
	require.True(t, tentative(removed), "tentative after the add")
	require.NoError(t, netlink.AddrDel(va, addr))
	assert.True(t, kicked(2*time.Second), "the removal kicks")
	settle(kicked)
	assert.Empty(t, *lostAddrs.Load(), "a removal isn't a DAD failure")

	// Another host has it: the kernel deletes it when DAD fails.
	add(vb, dup, unix.IFA_F_NODAD)
	add(va, dup, 0)
	require.True(t, tentative(dup), "tentative after the add")
	poll("the kernel's DAD deletion is lost", func() bool { return len(*lostAddrs.Load()) == 1 })
	assert.Equal(t, []netip.Addr{dup}, *lostAddrs.Load())
}

// TestNetnsWatchNft wakes the datapath when something in the hardening
// table is deleted, and not for other tables, nor for the agent's own
// writes (its connection's port ID).
func TestNetnsWatchNft(t *testing.T) {
	sandbox(t)
	c, err := nftables.New()
	require.NoError(t, err)
	require.NoError(t, datapath.SyncTable(c, datapath.Table{Hardening: datapath.Hardening{TunnelPort: 6082}}))
	var port uint32
	own, err := datapath.NftConn(nftables.AsLasting(), datapath.NftPort(&port))
	require.NoError(t, err)
	t.Cleanup(func() { _ = own.CloseLasting() })
	require.NotZero(t, port)
	kicked := runWatcher(t, func(stop <-chan struct{}, kick func()) {
		watchNft(log.NewNopLogger(), stop, func(p uint32) bool { return p == port }, kick)
	})

	other := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: "other"})
	c.AddChain(&nftables.Chain{Name: "c", Table: other})
	require.NoError(t, c.Flush())
	c.DelTable(other)
	require.NoError(t, c.Flush())
	assert.False(t, kicked(300*time.Millisecond), "another table")

	// The agent's own rewrite deletes and re-adds the table's objects.
	require.NoError(t, datapath.RewriteTable(own, datapath.Table{Hardening: datapath.Hardening{TunnelPort: 6083}}))
	assert.False(t, kicked(300*time.Millisecond), "the agent's own rewrite")

	tbl := &nftables.Table{Family: nftables.TableFamilyINet, Name: datapath.NftTable}
	ch, err := c.ListChain(tbl, "tun_in")
	require.NoError(t, err)
	rules, err := c.GetRules(tbl, ch)
	require.NoError(t, err)
	require.NoError(t, c.DelRule(rules[0]))
	require.NoError(t, c.Flush())
	assert.True(t, kicked(2*time.Second), "a rule deleted")
	settle(kicked)
	c.DelTable(tbl)
	require.NoError(t, c.Flush())
	assert.True(t, kicked(2*time.Second), "the table deleted (a flushed ruleset)")
}

// TestNetnsListAddrFlags lists both families' addresses with their flags
// (one dump per family).
func TestNetnsListAddrFlags(t *testing.T) {
	sandbox(t) // eth0: 10.0.0.1/24, fd00::1/64
	// A dump the kernel interrupts (IPv6 addresses still changing just
	// after the sandbox brings eth0 up) is run again: the agent itself
	// just skips that sync's presence verdicts.
	var got map[netip.Addr]int
	var err error
	for range 5 {
		if got, err = listAddrFlags(); !errors.Is(err, netlink.ErrDumpInterrupted) {
			break
		}
	}
	require.NoError(t, err)
	for _, a := range []string{"10.0.0.1", "fd00::1"} {
		f, ok := got[netip.MustParseAddr(a)]
		if assert.True(t, ok, a) {
			assert.NotZero(t, f&unix.IFA_F_PERMANENT, "%s: flags %#x", a, f)
		}
	}
	assert.NotZero(t, got[netip.MustParseAddr("fd00::1")]&unix.IFA_F_NODAD, "IPv6 flags")
}

// TestNetnsWatchRules kicks on a deleted rule, either family, and not on
// an added one.
func TestNetnsWatchRules(t *testing.T) {
	sandbox(t)
	kicked := runWatcher(t, func(stop <-chan struct{}, kick func()) { watchRules(log.NewNopLogger(), stop, kick) })
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		r := netlink.NewRule()
		r.Family, r.Priority, r.Table, r.Mark = fam, 90, datapath.TunnelTable, 3
		require.NoError(t, netlink.RuleAdd(r))
		assert.False(t, kicked(300*time.Millisecond), "added")
		require.NoError(t, netlink.RuleDel(r))
		assert.True(t, kicked(2*time.Second), "deleted, family %d", fam)
	}
}

// TestNetnsApplyDatapathHeals restores what something else removed: the
// hardening table, an element of it, a detached link, a rule.
func TestNetnsApplyDatapathHeals(t *testing.T) {
	dir := sandbox(t)
	a := newNetnsAgent(dir)
	defer closeAgent(a)
	w := planned(want(node("node-b", "10.0.0.2", "fd00::2")))
	apply(t, a, w)
	rules := egressRules(t)
	r := netlink.NewRule()
	r.Family, r.Priority, r.Table = netlink.FAMILY_V6, 80, datapath.ReplyTable
	r.Mark, r.Mask = 0x80, func(v uint32) *uint32 { return &v }(0xff)
	require.NoError(t, netlink.RuleDel(r))
	assert.NotEqual(t, rules, egressRules(t))
	apply(t, a, w)
	assert.Equal(t, rules, egressRules(t), "the rule is back")
	nodes := setElems(t, "nodes4", "nodes6")
	c, err := nftables.New()
	require.NoError(t, err)
	tbl := &nftables.Table{Family: nftables.TableFamilyINet, Name: datapath.NftTable}

	// The table is read back only when the nftables watch or the periodic
	// reconcile asks (checkTable), as each does here.
	c.DelTable(tbl)
	require.NoError(t, c.Flush())
	a.checkTable.Store(true)
	apply(t, a, w)
	assert.Equal(t, nodes, setElems(t, "nodes4", "nodes6"), "the table is back")

	set, err := c.GetSetByName(tbl, "nodes4")
	require.NoError(t, err)
	require.NoError(t, c.SetDeleteElements(set, []nftables.SetElement{{Key: netip.MustParseAddr("10.0.0.2").AsSlice()}}))
	require.NoError(t, c.Flush())
	apply(t, a, w)
	assert.NotEqual(t, nodes, setElems(t, "nodes4", "nodes6"), "an apply nothing asked to check doesn't read the table")
	a.checkTable.Store(true)
	apply(t, a, w)
	assert.Equal(t, nodes, setElems(t, "nodes4", "nodes6"), "the element is back")

	tun, err := netlink.LinkByName(datapath.TunnelName)
	require.NoError(t, err)
	l, err := link.LoadPinnedLink(filepath.Join(dir, "pl_steer-"+datapath.TunnelName), nil)
	require.NoError(t, err)
	require.NoError(t, l.Unpin())
	require.NoError(t, l.Detach())
	_ = l.Close()
	assert.Empty(t, chain(t, tun.Attrs().Index, ebpf.AttachTCXEgress), "detached outside the agent")
	apply(t, a, w)
	assert.Equal(t, []ebpf.ProgramID{progID(t, a.dp.objs.PlSteer)}, chain(t, tun.Attrs().Index, ebpf.AttachTCXEgress),
		"attached again")
	assert.FileExists(t, filepath.Join(dir, "pl_steer-"+datapath.TunnelName), "and pinned again")
}

func cidrNet(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// TestNetnsApplyDatapathAddresses installs the address entries a holder
// builds, changes and removes them, and prunes, after a restart, the ones
// that went away while the agent was down.
func TestNetnsApplyDatapathAddresses(t *testing.T) {
	dir := sandbox(t)
	a4, a6 := netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("2001:db8::10")
	entries := func(held bool, slices map[uint16]uint64) *datapath.AddressEntries {
		e := &datapath.AddressEntries{Slices: slices, Reserved: map[datapath.PortKey]uint64{}, Services: map[datapath.PortKey]bool{}}
		if held {
			e.Address = datapath.Address{Held: true, SliceSize: 4096, Base: 1024, Table: 254}
			e.Reserved[datapath.PortKey{Proto: 17, Port: 5060}] = datapath.NodeID("node-b")
			e.Services[datapath.PortKey{Proto: 6, Port: 443}] = true
		}
		return e
	}
	recovered := func(a *Agent) map[netip.Addr]*datapath.AddressEntries {
		got, err := a.dp.objs.RecoverAddresses()
		require.NoError(t, err)
		return got
	}
	// What the maps hold for want: counters only where node-a counts, the
	// lookup flags only where there are Service or reserved ports.
	installed := func(want map[netip.Addr]*datapath.AddressEntries) map[netip.Addr]*datapath.AddressEntries {
		out := map[netip.Addr]*datapath.AddressEntries{}
		for addr, e := range want {
			c := *e
			c.Counted = counted(datapath.NodeID("node-a"), e)
			c.ServicePorts = len(e.Services) > 0
			c.ReservedPorts = len(e.Reserved) > 0
			out[addr] = &c
		}
		return out
	}

	a := newNetnsAgent(dir)
	w := want(node("node-b", "10.0.0.2", "fd00::2"))
	w.hold.addrs = map[netip.Addr]*datapath.AddressEntries{
		a4: entries(true, map[uint16]uint64{9: datapath.NodeID("node-b"), 10: datapath.NodeID("node-a")}),
		a6: entries(false, map[uint16]uint64{}),
	}
	apply(t, a, w)
	assert.Equal(t, installed(w.hold.addrs), recovered(a))
	assert.True(t, recovered(a)[a4].Counted, "held: counted")
	assert.False(t, recovered(a)[a6].Counted, "neither held nor with a slice of node-a's: no counters")
	assert.True(t, recovered(a)[a4].ServicePorts && recovered(a)[a4].ReservedPorts, "it has both")
	assert.False(t, recovered(a)[a6].ServicePorts || recovered(a)[a6].ReservedPorts, "it has neither")

	// Its Service and reserved ports go: the flags clear once they are out.
	w.hold.addrs[a4].Services = map[datapath.PortKey]bool{}
	w.hold.addrs[a4].Reserved = map[datapath.PortKey]uint64{}
	apply(t, a, w)
	assert.Equal(t, installed(w.hold.addrs), recovered(a))
	assert.False(t, recovered(a)[a4].ServicePorts || recovered(a)[a4].ReservedPorts, "flags cleared")

	// A slice freed, another moved, the IPv6 address now held too.
	w.hold.addrs[a4] = entries(true, map[uint16]uint64{10: datapath.NodeID("node-b")})
	w.hold.addrs[a6] = entries(true, map[uint16]uint64{12: datapath.NodeID("node-a")})
	apply(t, a, w)
	assert.Equal(t, installed(w.hold.addrs), recovered(a))

	// The agent exits; the IPv4 address goes while it is down.
	closeAgent(a)
	b := newNetnsAgent(dir)
	defer closeAgent(b)
	delete(w.hold.addrs, a4)
	apply(t, b, w)
	assert.Equal(t, installed(w.hold.addrs), recovered(b), "an address gone while the agent was down is pruned")
}

// pl_announce is on the uplinks only while the node holds an egress
// address: without the guard the default-route interfaces and the pool
// interfaces; with it, the guard's interfaces, right behind it. Links to
// interfaces no longer wanted go with their pins, and a restart takes the
// pinned ones over in place.
func TestNetnsApplyDatapathUplinks(t *testing.T) {
	dir := sandbox(t)
	eth0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	for _, gw := range []string{"10.0.0.254", "fd00::fe"} {
		require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.ParseIP(gw)}))
	}
	require.NoError(t, netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "eth1"}}))
	eth1, err := netlink.LinkByName("eth1")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(eth1))
	e0, e1 := eth0.Attrs().Index, eth1.Attrs().Index
	a4 := netip.MustParseAddr("192.0.2.10")
	held := &datapath.AddressEntries{Address: datapath.Address{Held: true, SliceSize: 4096, Base: 1024, Table: 254},
		Slices: map[uint16]uint64{}, Reserved: map[datapath.PortKey]uint64{}, Services: map[datapath.PortKey]bool{}}
	pinned := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}

	a := newNetnsAgent(dir)
	w := want(node("node-b", "10.0.0.2", "fd00::2"))
	w.hold.addrs = map[netip.Addr]*datapath.AddressEntries{a4: {}}
	apply(t, a, w)
	assert.Empty(t, chain(t, e0, ebpf.AttachTCXIngress), "nothing held: no uplink")
	assert.Empty(t, chain(t, e1, ebpf.AttachTCXIngress))

	w.hold.addrs[a4] = held
	w.pools = map[int]dpPool{e1: {name: "eth1", v4: true}}
	apply(t, a, w)
	pl := progID(t, a.dp.objs.PlAnnounceEth)
	assert.Equal(t, []ebpf.ProgramID{pl}, chain(t, e0, ebpf.AttachTCXIngress), "the default-route interface")
	assert.Equal(t, []ebpf.ProgramID{pl}, chain(t, e1, ebpf.AttachTCXIngress), "the pool interface")
	assert.True(t, pinned("pl_announce-eth0"))
	assert.True(t, pinned("pl_announce-eth1"))

	// The guard on eth0 only: pl_announce follows its set, behind it.
	guard, err := ebpf.NewProgram(&ebpf.ProgramSpec{Type: ebpf.SchedCLS, License: "Apache-2.0",
		Instructions: asm.Instructions{asm.Mov.Imm(asm.R0, -1), asm.Return()}})
	require.NoError(t, err)
	defer guard.Close()
	gl, err := link.AttachTCX(link.TCXOptions{Program: guard, Interface: e0, Attach: ebpf.AttachTCXIngress, Anchor: link.Head()})
	require.NoError(t, err)
	defer gl.Close()
	w.guardLinks, w.guardProgs = []int{e0}, []ebpf.ProgramID{9999999, progID(t, guard)}
	apply(t, a, w)
	assert.Equal(t, []ebpf.ProgramID{progID(t, guard), pl}, chain(t, e0, ebpf.AttachTCXIngress))
	assert.Empty(t, chain(t, e1, ebpf.AttachTCXIngress), "not one of the guard's")
	assert.False(t, pinned("pl_announce-eth1"))

	// A restart takes the pinned link over in place. The new agent's first
	// apply comes before it has read the EgressEndpoints: what the last one
	// left stays, the held entry and the uplink (D12).
	closeAgent(a)
	b := newNetnsAgent(dir)
	pend := w
	pend.hold.addrs = map[netip.Addr]*datapath.AddressEntries{a4: {}}
	pend.hold.pending = map[netip.Addr]bool{a4: true}
	apply(t, b, pend)
	kept, err := b.dp.objs.RecoverAddresses()
	require.NoError(t, err)
	assert.True(t, kept[a4].Held, "still held while its EgressEndpoints are read")
	assert.Equal(t, []ebpf.ProgramID{progID(t, guard), progID(t, b.dp.objs.PlAnnounceEth)}, chain(t, e0, ebpf.AttachTCXIngress),
		"the uplink kept: taken over in place, not detached")
	apply(t, b, w)
	assert.Equal(t, []ebpf.ProgramID{progID(t, guard), progID(t, b.dp.objs.PlAnnounceEth)}, chain(t, e0, ebpf.AttachTCXIngress))

	// Holding nothing: off the uplinks, pins gone; the tunnel's stays.
	w.hold.addrs[a4] = &datapath.AddressEntries{}
	apply(t, b, w)
	assert.Equal(t, []ebpf.ProgramID{progID(t, guard)}, chain(t, e0, ebpf.AttachTCXIngress))
	assert.False(t, pinned("pl_announce-eth0"))
	assert.True(t, pinned("pl_announce-"+datapath.TunnelName))

	// A pod here in a slot of the address this node holds: the slot goes
	// direct, in the routed address's table (main); the tunnel's and pool
	// interface's replies have their rules, eth1 its src_valid_mark.
	w.hold.addrs[a4] = held
	w = planned(w)
	w.stage = &datapath.PodStage{Pods: map[netip.Addr]uint8{}, PodSets: map[uint8][]string{},
		Policies: map[string]datapath.Policy{}, Slots: map[uint8]datapath.Slot{5: {Addr: a4, First: 4096, Last: 8191}}}
	w.steer = map[uint8]dpSteer{5: {addr: a4, holders: []string{"node-a", "node-b"}, routed: true}}
	apply(t, b, w)
	assert.Equal(t, []string{"80 0x80 7800", "81 0x81 7900", "90 0x5 254", "80 0x80 7800", "81 0x81 7900", "90 0x5 254"},
		egressRules(t))
	assert.Equal(t, "1", sysctlIn(t, "net/ipv4/conf/eth1/src_valid_mark"))
	assert.Equal(t, "1", sysctlIn(t, "net/ipv4/conf/"+datapath.TunnelName+"/src_valid_mark"))
	// What its acks report as its MTU (D13): a routed address's, the main
	// table's default route's interface's; a local one's, its pool
	// interface's.
	assert.Equal(t, eth0.Attrs().MTU, holderMTU(b.dp, "192.0.2.10"))
	require.NoError(t, netlink.LinkSetMTU(eth1, 1400))
	w.hold.ifaces = map[netip.Addr]int{a4: e1}
	apply(t, b, w)
	assert.Equal(t, 1400, holderMTU(b.dp, "192.0.2.10"))
	assert.Contains(t, egressRules(t), "90 0x5 7900", "now direct in the pool interface's table")
	assert.Zero(t, holderMTU(b.dp, "192.0.2.99"), "not held here")
	w.hold.ifaces = nil

	// eth1 stops being a pool interface: its src_valid_mark is reset
	// (user, 2026-10-31); the tunnel's stays.
	w.pools = nil
	apply(t, b, w)
	assert.Equal(t, "0", sysctlIn(t, "net/ipv4/conf/eth1/src_valid_mark"))
	assert.Equal(t, "1", sysctlIn(t, "net/ipv4/conf/"+datapath.TunnelName+"/src_valid_mark"))
	w.pools = map[int]dpPool{e1: {name: "eth1", v4: true}}
	apply(t, b, w)
	assert.Equal(t, "1", sysctlIn(t, "net/ipv4/conf/eth1/src_valid_mark"))

	// Egress disabled (D26): links and pins, the hardening table, the
	// rules and routing tables and the tunnel all go, and the pool
	// interfaces' src_valid_mark, and egress's flows in conntrack (user,
	// 2026-10-31): those in a slot; one classified not egress (0xff), and
	// another byte's mark, stay. The guard's link stays.
	ctFlow(t, "10.244.1.5", 1000, 5)
	ctFlow(t, "fd04::5", 1001, 0x7f)
	ctFlow(t, "10.244.1.5", 1002, 0xff)
	ctFlow(t, "10.244.1.5", 1003, 0x500)
	reset := testutil.ToFloat64(ctDeleted.WithLabelValues("teardown"))
	var err2 error
	asAgent(t, func() { err2 = b.teardown() })
	require.NoError(t, err2)
	noEgress(t, dir)
	assert.Equal(t, "0", sysctlIn(t, "net/ipv4/conf/eth1/src_valid_mark"))
	assert.Empty(t, ctMarked(t, 0, 5))
	assert.Empty(t, ctMarked(t, 0, 0x7f))
	assert.Equal(t, []string{"10.244.1.5"}, ctMarked(t, 0, 0xff), "not egress")
	assert.Equal(t, []string{"10.244.1.5"}, ctMarked(t, 8, 5), "another byte")
	assert.Equal(t, 2.0, testutil.ToFloat64(ctDeleted.WithLabelValues("teardown"))-reset)
	assert.Equal(t, []ebpf.ProgramID{progID(t, guard)}, chain(t, e0, ebpf.AttachTCXIngress))

	// Enabled again, from nothing, with the mark field in the second byte;
	// then disabled while no agent runs: the next agent removes what the
	// last one left, the src_valid_mark its pins record and the flows in
	// the byte they record included, and a second teardown finds nothing
	// to do.
	w.spec.MarkField = "0x0000ff00"
	apply(t, b, w)
	assert.True(t, pinned("pl_announce-eth0"))
	assert.Equal(t, "1", sysctlIn(t, "net/ipv4/conf/eth1/src_valid_mark"))
	closeAgent(b)
	c := newNetnsAgent(dir)
	asAgent(t, func() { err2 = c.teardown() })
	require.NoError(t, err2)
	noEgress(t, dir)
	assert.Equal(t, "0", sysctlIn(t, "net/ipv4/conf/eth1/src_valid_mark"))
	assert.Empty(t, ctMarked(t, 8, 5), "the second byte's slot flows")
	assert.Equal(t, []string{"10.244.1.5"}, ctMarked(t, 0, 0xff), "the first byte isn't egress's now")
	asAgent(t, func() { err2 = c.teardown() })
	require.NoError(t, err2)
}

// noEgress asserts that nothing of egress's datapath is left (D26).
func noEgress(t *testing.T, dir string) {
	t.Helper()
	_, err := netlink.LinkByName(datapath.TunnelName)
	assert.Error(t, err, "the tunnel is gone")
	assert.False(t, datapath.Pinned(dir), "no egress pins")
	c, err := nftables.New()
	require.NoError(t, err)
	tables, err := c.ListTables()
	require.NoError(t, err)
	for _, tb := range tables {
		assert.NotEqual(t, datapath.NftTable, tb.Name, "the hardening table is gone")
	}
	for _, table := range []int{datapath.TunnelTable, datapath.ProhibitTable, datapath.ReplyTable, datapath.PoolTableBase} {
		for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
			routes, err := netlink.RouteListFiltered(fam, &netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
			require.NoError(t, err)
			assert.Empty(t, routes, "table %d", table)
		}
	}
	assert.Empty(t, egressRules(t), "no rules at egress's preferences")
}

// egressRules lists the rules at preferences 80-99 as "pref mark table",
// IPv4 then IPv6.
func egressRules(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, fam := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		rules, err := netlink.RuleList(fam)
		require.NoError(t, err)
		var fr []string
		for _, r := range rules {
			if r.Priority >= 80 && r.Priority <= 99 {
				fr = append(fr, fmt.Sprintf("%d %#x %d", r.Priority, r.Mark, r.Table))
			}
		}
		sort.Strings(fr)
		out = append(out, fr...)
	}
	return out
}

// sysctlIn reads a sysctl in the sandbox's namespace.
func sysctlIn(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile("/proc/sys/" + path)
	require.NoError(t, err)
	return strings.TrimSpace(string(b))
}

// ctFlow adds a UDP conntrack entry from src carrying mark, in this
// thread's namespace.
func ctFlow(t *testing.T, src string, sport uint16, mark uint32) {
	t.Helper()
	s := net.ParseIP(src)
	fam, d := netlink.InetFamily(unix.AF_INET6), net.ParseIP("2001:db8:9::9")
	if s.To4() != nil {
		// The library sends a 16-byte IPv4 address as it is.
		fam, s, d = unix.AF_INET, s.To4(), net.ParseIP("203.0.113.9").To4()
	}
	require.NoError(t, netlink.ConntrackCreate(netlink.ConntrackTable, fam, &netlink.ConntrackFlow{FamilyType: uint8(fam),
		Forward: netlink.IPTuple{SrcIP: s, DstIP: d, Protocol: unix.IPPROTO_UDP, SrcPort: sport, DstPort: 53},
		Reverse: netlink.IPTuple{SrcIP: d, DstIP: s, Protocol: unix.IPPROTO_UDP, SrcPort: 53, DstPort: sport},
		Mark:    mark, TimeOut: 300}))
}

// ctMarked lists the sources of the conntrack entries whose mark field at
// shift is v, sorted.
func ctMarked(t *testing.T, shift, v uint8) []string {
	t.Helper()
	flows, err := datapath.CtFlows(shift, v)
	require.NoError(t, err)
	var out []string
	for _, f := range flows {
		out = append(out, f.Src.String())
	}
	sort.Strings(out)
	return out
}

// planned is w once the pod-node state is planned: its rules, target
// tables and steering are the agent's to write.
func planned(w dpWant) dpWant {
	w.podsKnown = true
	return w
}

// The eBPF stage on a node (design 6.4): the classification in the maps, not
// the table; no rule routes by mark; pl_pod_out at the head of each uplink's
// egress and pl_pod_inbound on the root cgroup, pinned. A restart keeps them,
// and the stage; a program going ahead of pl_pod_out is overtaken; teardown
// leaves nothing.
func TestNetnsApplyDatapathEBPF(t *testing.T) {
	dir := sandbox(t)
	defer func(r string) { datapath.CgroupRoot = r }(datapath.CgroupRoot)
	datapath.CgroupRoot = "/sys/fs/cgroup"
	if _, err := os.Stat(filepath.Join(datapath.CgroupRoot, "cgroup.procs")); err != nil {
		skipOrFailNetns(t, "no cgroup2 root: %v", err)
	}
	eth0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.ParseIP("10.0.0.254")}))
	veth, podNS := podNetnsAt(t, "vpod0", "10.244.1.5/24", "fd04:0:0:1::5/64")
	_ = podNS
	pod4, pod6 := netip.MustParseAddr("10.244.1.5"), netip.MustParseAddr("fd04:0:0:1::5")
	eg := netip.MustParseAddr("192.0.2.1")
	stage := &datapath.PodStage{SourceIP: true, Pods: map[netip.Addr]uint8{pod4: 3, pod6: 3}, PodSets: map[uint8][]string{3: {"p0"}},
		Policies: map[string]datapath.Policy{"p0": {V4: &datapath.PolicyFamily{
			Include: []datapath.Destination{{Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}}, Slot: 4, Address: eg}}},
		Slots: map[uint8]datapath.Slot{4: {Addr: eg, First: 20480, Last: 24575,
			Helpers: []datapath.Helper{{Name: "ftp", Proto: unix.IPPROTO_TCP, Port: 21}}}}}
	a := newNetnsAgent(dir)
	w := want(node("node-b", "10.0.0.2", "fd00::2"))
	w.podsKnown, w.ebpf = true, true
	w.pods = []dpPod{{name: "voice/a", v4: pod4, v6: pod6, podSet: 3}}
	w.stage = stage
	w.steer = map[uint8]dpSteer{4: {addr: eg, holders: []string{"node-b"}, mtu: 1400}}
	apply(t, a, w)

	assert.Nil(t, a.dp.table.Pods, "no nft pod stage")
	assert.Empty(t, egressRules(t), "no rule routes by mark")
	slots, err := a.dp.objs.RecoverPodSlots()
	require.NoError(t, err)
	assert.Equal(t, datapath.SlotNAT{Addr: eg, First: 20480, Last: 24575}, slots[4])
	assert.Equal(t, []uint64{datapath.NodeID("node-b")}, steerOf(t, a, 4))
	assert.Equal(t, "HelpersUnsupported", a.dp.podFaults[eg].Reason, "no conntrack here, so no helper")
	assert.True(t, datapath.PinnedEBPFStage(dir), "the stage survives a restart")
	assert.True(t, a.ebpfApplied.Load(), "what a FailClosed pod's ADD waits for")
	assert.Equal(t, []ebpf.ProgramID{progID(t, a.dp.objs.PlPodOutEth)}, chain(t, eth0.Attrs().Index, ebpf.AttachTCXEgress))
	assert.Contains(t, chain(t, veth, ebpf.AttachTCXIngress), progID(t, a.dp.objs.PlPodTag))
	for _, name := range []string{"pl_pod_out-eth0", datapath.InboundLink, "pl_pod_tag-vpod0"} {
		_, err := os.Stat(filepath.Join(dir, name))
		assert.NoError(t, err, name)
	}

	// Another apply leaves the links alone: the cgroup's has no device, and a
	// device's is judged by its own kind.
	links := maps.Clone(a.dp.links)
	apply(t, a, w)
	assert.Equal(t, links, a.dp.links, "nothing attached again")

	// Something goes ahead of it (a CNI restarting): overtaken on the next
	// apply. Our own pl_steer stands in for the CNI's program.
	other, err := link.AttachTCX(link.TCXOptions{Program: a.dp.objs.PlSteer, Interface: eth0.Attrs().Index,
		Attach: ebpf.AttachTCXEgress, Anchor: link.Head()})
	require.NoError(t, err)
	defer other.Close()
	apply(t, a, w)
	assert.Equal(t, []ebpf.ProgramID{progID(t, a.dp.objs.PlPodOutEth), progID(t, a.dp.objs.PlSteer)},
		chain(t, eth0.Attrs().Index, ebpf.AttachTCXEgress))
	require.NoError(t, other.Close())

	// A restart: links adopted in place, the slots and stage still there.
	closeAgent(a)
	b := newNetnsAgent(dir)
	b.restoreStage()
	require.NotNil(t, b.stage.Load(), "the restarted agent keeps the stage, with no new pod to probe")
	assert.Equal(t, cnisock.StageBypassed, b.stage.Load().stage)
	recovered, err := b.pinnedSlotsIn(dir)
	require.NoError(t, err)
	assert.Equal(t, datapath.SlotNAT{Addr: eg, First: 20480, Last: 24575}, recovered[4])
	apply(t, b, w)
	assert.Equal(t, []ebpf.ProgramID{progID(t, b.dp.objs.PlPodOutEth)}, chain(t, eth0.Attrs().Index, ebpf.AttachTCXEgress))

	// Teardown: nothing left.
	asAgent(t, func() { require.NoError(t, b.teardown()) })
	noEgress(t, dir)
	assert.Empty(t, chain(t, eth0.Attrs().Index, ebpf.AttachTCXEgress))
	gone := newNetnsAgent(dir)
	gone.restoreStage()
	assert.Nil(t, gone.stage.Load(), "no pins, no stage: the next selected pod probes")
}

// The eBPF stage's upkeep (§5.6, design 6.4): a retired slot's flows are deleted
// and its id freed; a pod gone loses its flows; a Draining slot is reported
// drained once it has none; port-less counts become a fault, past what an
// earlier agent's count already held; SYNs that never reach the stage are
// reported.
func TestNetnsEBPFUpkeep(t *testing.T) {
	sandbox(t)
	a := New(log.NewNopLogger(), "node-a", "purelb-system")
	o, err := datapath.Load("")
	require.NoError(t, err)
	defer o.Close()
	require.NoError(t, o.SetConfig(datapath.Config{Self: datapath.NodeID("node-a"), TunIfindex: 1, EBPFStage: true, TunPort: 6082}))
	st := a.dp
	st.objs, st.ebpf = o, true
	st.podIPs, st.gone = map[netip.Addr]bool{}, map[netip.Addr]bool{}

	eg1, eg2 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	p1, p2 := netip.MustParseAddr("10.244.1.5"), netip.MustParseAddr("10.244.1.6")
	stage := &datapath.PodStage{PodSets: map[uint8][]string{3: {"a"}, 4: {"b"}, 5: {"c"}},
		Policies: map[string]datapath.Policy{
			"a": {V4: &datapath.PolicyFamily{Slot: 1, Address: eg1, Include: []datapath.Destination{{Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}}}},
			"b": {V4: &datapath.PolicyFamily{Slot: 2, Address: eg2, Include: []datapath.Destination{{Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}}}},
			"c": {V4: &datapath.PolicyFamily{Slot: 6, Address: eg2, Include: []datapath.Destination{{Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}}}}},
		},
		Slots: map[uint8]datapath.Slot{1: {Addr: eg1, First: 20480, Last: 24575}, 2: {Addr: eg2, First: 20480, Last: 24575}, 6: {Addr: eg2, First: 24576, Last: 28671}}}
	st.ebpfStage = stage
	routes := map[uint8]datapath.SlotRoute{1: {Target: datapath.TargetTunnel}, 2: {Target: datapath.TargetTunnel}, 6: {Target: datapath.TargetTunnel}}
	require.NoError(t, o.SyncEBPFStage(*stage, routes))

	// Each selected pod's device is the test run's, one at a time: lo's.
	send := func(src netip.Addr, set uint8, sport uint16, proto uint8) {
		t.Helper()
		require.NoError(t, o.SetPodDev(0, datapath.PodDev{V4: src, PodSet: set}))
		b := make([]byte, 14+20+20)
		b[12], b[13] = 0x08, 0x00
		ip := b[14:]
		ip[0], ip[8], ip[9] = 0x45, 64, proto
		binary.BigEndian.PutUint16(ip[2:], 40)
		s := src.As4()
		copy(ip[12:], s[:])
		copy(ip[16:], []byte{198, 51, 100, 7})
		l4 := ip[20:]
		binary.BigEndian.PutUint16(l4[0:], sport)
		binary.BigEndian.PutUint16(l4[2:], 53)
		l4[12], l4[13] = 5<<4, 2 // a SYN, for TCP
		_, _, err := o.PlPodOutEth.Benchmark(b, 1, nil)
		require.NoError(t, err)
	}
	send(p1, 3, 40000, unix.IPPROTO_TCP) // slot 1
	send(p1, 4, 40001, unix.IPPROTO_TCP) // slot 2
	send(p2, 4, 40002, unix.IPPROTO_TCP) // slot 2, another pod
	send(p2, 5, 40003, unix.IPPROTO_TCP) // slot 6
	flows, err := o.NatFlows()
	require.NoError(t, err)
	require.Len(t, flows, 4)

	// Slot 1 retired; slot 2 draining, with flows; slot 6 draining, with flows.
	d2, d6 := purelbv2.EgressDrained{Endpoints: "ee", Index: 2}, purelbv2.EgressDrained{Endpoints: "ee", Index: 6}
	w := dpWant{retired: []uint8{1}, draining: map[uint8]purelbv2.EgressDrained{2: d2, 6: d6},
		pods: []dpPod{{name: "a", v4: p1}, {name: "b", v4: p2}}}
	a.syncNat(st, w)
	flows, err = o.NatFlows()
	require.NoError(t, err)
	assert.Len(t, flows, 3, "the retired slot's flow is gone")
	assert.Equal(t, map[uint8]bool{1: true}, *a.ctFlushed.Load(), "its id is free")
	assert.Empty(t, *a.drained.Load(), "both Draining slots have flows")

	// A pod gone: its flows go; slot 6 had only its flow and is drained.
	w.pods = []dpPod{{name: "a", v4: p1}}
	a.syncNat(st, w)
	flows, err = o.NatFlows()
	require.NoError(t, err)
	require.Len(t, flows, 1)
	assert.Equal(t, p1, flows[0].Pod)
	assert.Equal(t, []purelbv2.EgressDrained{d6}, *a.drained.Load())
	assert.Empty(t, st.gone, "done with")

	// A slot's port-less count: what an earlier agent left is no fault; a rise is.
	send(p1, 3, 0, 47)
	require.NoError(t, a.readPortlessEBPF(st))
	assert.Zero(t, st.portless[eg1].rose, "the first read only takes the count")
	send(p1, 3, 0, 47)
	require.NoError(t, a.readPortlessEBPF(st))
	assert.NotZero(t, st.portless[eg1].rose)

	// SYNs seen at the pod's device and none at the NIC, window after window.
	now := time.Unix(1700000000, 0)
	a.now = func() time.Time { return now }
	tag := func() {
		t.Helper()
		require.NoError(t, o.SetPodDev(1, datapath.PodDev{V4: p1, PodSet: 3}))
		require.NoError(t, o.SyncCluster(nil))
		b := make([]byte, 14+20+20)
		b[12], b[13] = 0x08, 0x00
		ip := b[14:]
		ip[0], ip[8], ip[9] = 0x45, 64, unix.IPPROTO_TCP
		binary.BigEndian.PutUint16(ip[2:], 40)
		s := p1.As4()
		copy(ip[12:], s[:])
		copy(ip[16:], []byte{198, 51, 100, 7})
		l4 := ip[20:]
		binary.BigEndian.PutUint16(l4[0:], 40100)
		binary.BigEndian.PutUint16(l4[2:], 443)
		l4[12], l4[13] = 5<<4, 2
		_, _, err := o.PlPodTag.Benchmark(b, 1, nil)
		require.NoError(t, err)
	}
	a.syncStageSeen(st)
	for range forwardWindows + 1 {
		tag()
		now = now.Add(forwardWindow)
		a.syncStageSeen(st)
	}
	assert.Equal(t, []fwdKey{{family: "ipv4"}}, st.forwardBlocked, "reported")
	assert.Equal(t, 1.0, testutil.ToFloat64(podStageBypassed.WithLabelValues("ipv4")))
	assert.Zero(t, testutil.CollectAndCount(forwardBlocked), "no address series on the eBPF stage")
	send(p1, 3, 40200, unix.IPPROTO_TCP) // pl_pod_out sees one
	tag()
	now = now.Add(forwardWindow)
	a.syncStageSeen(st)
	assert.Empty(t, st.forwardBlocked, "cleared")
}
