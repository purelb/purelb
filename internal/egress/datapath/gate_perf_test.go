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
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The performance gate (Verification 4): spike 10's budgets, approved
// 2026-10-20, with the eBPF stage's raised 2026-11-04 and 2026-11-05. Run in
// a VM per kernel by hack/bpf-vm/stage-perf.sh gate, which also runs the
// address guard's TestBPFNonVIPBudget in the same VM. Every line a budget is
// checked from starts "GATE <key> <value> <unit>":
//
//   - per-packet BPF costs are absolute; the script scales their budgets by
//     the guard measured in the same VM over the guard on the reference VM
//     (tcx 17 ns IPv4, 23 ns IPv6), as spike 10 set them;
//   - the netns parts compare configurations in the same test, so their
//     budgets are ratios, asserted here.

// One TCP direction's median rate and busy CPUs per Gbit/s.
type dirResult struct{ gbps, cpg float64 }

// stream is upload (pod to server), then download.
type stream [2]dirResult

// ratioBudget: the rate at least minRate of the baseline's, CPU per Gbit/s
// at most maxCPU times its.
type ratioBudget struct{ minRate, maxCPU float64 }

var (
	gateTunnel = ratioBudget{0.55, 1.8}
	gateDirect = ratioBudget{0.75, 1.35}
)

func median(v []float64) float64 {
	s := slices.Sorted(slices.Values(v))
	return s[len(s)/2]
}

func gateLog(t *testing.T, key string, v float64, unit string) {
	t.Helper()
	t.Logf("GATE %s %.4g %s", key, v, unit)
}

// gateRatios logs and checks x against the baseline base, both directions.
func gateRatios(t *testing.T, key string, base, x stream, b ratioBudget) {
	t.Helper()
	for i, dir := range []string{"upload", "download"} {
		if base[i].gbps == 0 || x[i].gbps == 0 {
			t.Errorf("%s %s: not measured", key, dir)
			continue
		}
		rate, cpu := x[i].gbps/base[i].gbps, x[i].cpg/base[i].cpg
		gateLog(t, key+"_"+dir+"_rate", rate, "x")
		gateLog(t, key+"_"+dir+"_cpu_per_gbit", cpu, "x")
		assert.GreaterOrEqual(t, rate, b.minRate, "%s %s: rate against the baseline", key, dir)
		assert.LessOrEqual(t, cpu, b.maxCPU, "%s %s: CPU per Gbit/s against the baseline", key, dir)
	}
}

func gateOrSkip(t *testing.T) {
	t.Helper()
	if !*stagePerf {
		t.Skip("run in a VM by hack/bpf-vm/stage-perf.sh gate")
	}
}

// ---- per-packet BPF cost --------------------------------------------------

// TestGateBPF times pl_announce's paths and pl_pod_tag's the guard's way:
// 1,000,000 runs of one packet, the best of five. Repeated runs see the same
// packet: none of these paths rewrites it. Only the agent's capabilities.
func TestGateBPF(t *testing.T) {
	gateOrSkip(t)
	h := newHarness(t)
	require.NoError(t, h.o.SetPoolInterface(1, 3))
	cost := func(p *ebpf.Program, pkt []byte, want uint32) float64 {
		best := math.Inf(1)
		for range 5 {
			ret, d, err := p.Benchmark(pkt, 1_000_000, nil)
			require.NoError(t, err)
			require.Equal(t, want, ret)
			best = min(best, float64(d.Nanoseconds()))
		}
		return best
	}
	// path times pkt, which must be counted under reason (none: uncounted).
	path := func(key string, f family, pkt []byte, want uint32, reason string) {
		var before uint64
		if reason != "" {
			before = h.count(reason, f.v6)
		}
		ns := cost(h.o.PlAnnounceEth, pkt, want)
		if reason != "" {
			require.GreaterOrEqual(t, h.count(reason, f.v6)-before, uint64(5_000_000), "%s: the path timed is %s", key, reason)
		}
		gateLog(t, key, ns, "ns")
	}
	for _, f := range families {
		v := map[bool]string{false: "4", true: "6"}[f.v6]
		path("announce_miss_v"+v, f, packet(f, f.server, f.server, protoTCP, ports(40000, 443)), tcxNext, "")
		path("announce_to_tunnel_v"+v, f, reply(f, slicePort), tcxRedirect, "to_tunnel")
		require.NoError(t, h.o.SetSlice(f.egress, sliceIndex+1, self))
		path("announce_owner_local_v"+v, f, reply(f, (sliceIndex+1)*4096+7), tcxNext, "owner_local")
		var first []byte
		if f.v6 {
			fh := []byte{protoUDP, 0, 0, 1, 0, 0, 0, 9} // offset 0, more fragments
			first = frame(0x86dd, nil, ipv6(f.server, f.egress, 44, append(fh, ports(443, slicePort)...)))
		} else {
			first = frame(0x0800, nil, ipv4(f.server, f.egress, protoUDP, v4opts{moreFrags: true, id: 7}, ports(443, slicePort)))
		}
		path("announce_first_fragment_v"+v, f, first, tcxRedirect, "to_tunnel")
	}

	// pl_pod_tag on the pod's device (lo, a test run's default): not a pod
	// device, an unselected pod, a selected one.
	pkt := packet(families[0], pod4, server4, protoUDP, ports(5000, 443))
	gateLog(t, "pod_tag_unmanaged", cost(h.o.PlPodTag, pkt, tcxNext), "ns")
	require.NoError(t, h.o.SetPodDev(podIfindex, PodDev{V4: pod4, V6: pod6}))
	gateLog(t, "pod_tag_unselected", cost(h.o.PlPodTag, pkt, tcxNext), "ns")
	require.NoError(t, h.o.SetPodDev(podIfindex, PodDev{V4: pod4, V6: pod6, PodSet: 7}))
	gateLog(t, "pod_tag_selected", cost(h.o.PlPodTag, pkt, tcxNext), "ns")
}

// ---- per-packet BPF cost with full maps -------------------------------------

// TestGateBPFCache times TestGateBPF's pl_announce paths and the eBPF stage's
// established flow with their maps full and each packet touching its own
// entries, for working sets from one packet's entries to more than a CPU's
// caches hold. A repeated run keeps its entries in L1, so each packet runs
// once, in a shuffled order (insertion order would let the prefetcher help),
// the median of at least 20,000 runs, less what an empty program takes the
// same way. Reported, not judged: the growth over the one-packet set is what
// cache misses cost on the machine that runs it.
func TestGateBPFCache(t *testing.T) {
	gateOrSkip(t)
	empty, err := ebpf.NewProgram(&ebpf.ProgramSpec{Type: ebpf.SchedCLS, License: "Apache-2.0",
		Instructions: asm.Instructions{asm.Mov.Imm(asm.R0, 0), asm.Return()}})
	require.NoError(t, err)
	defer empty.Close()
	rng := rand.New(rand.NewPCG(1, 2))
	median := func(p *ebpf.Program, pkts [][]byte, want uint32) time.Duration {
		order := make([]int, len(pkts))
		for i := range order {
			order[i] = i
		}
		var ds []time.Duration
		for len(ds) < 20_000 {
			rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
			for _, i := range order {
				ret, d, err := p.Benchmark(pkts[i], 1, nil)
				require.NoError(t, err)
				require.Equal(t, want, ret)
				ds = append(ds, d)
			}
		}
		slices.Sort(ds)
		return ds[len(ds)/2]
	}
	base := median(empty, [][]byte{packet(families[0], server4, egress4, protoTCP, ports(1, 2))}, 0)
	t.Logf("GATEDATA cache: an empty program, one run each: %v", base)
	report := func(key string, p *ebpf.Program, pkts [][]byte, want uint32, sets ...int) {
		for _, n := range sets {
			gateLog(t, fmt.Sprintf("cache_%s_ws%d", key, n), float64((median(p, pkts[:n], want) - base).Nanoseconds()), "ns")
		}
	}

	// pl_announce: 4,000 addresses a family (addr_cfg and egress_traffic hold
	// 8,192), each with 8 slices (slices holds 65,536): slice sliceIndex owned
	// by one of 1,000 other nodes (nodes holds 1,024), the next by this node.
	const perFamily, nodes = 4000, 1000
	h := newHarness(t)
	require.NoError(t, h.o.SetPoolInterface(1, 3))
	ids := make([]uint64, nodes)
	for i := range ids {
		ids[i] = NodeID(fmt.Sprintf("cache-%d", i))
		require.NoError(t, h.o.SetNode(ids[i], Node{V4: nth(netip.MustParseAddr("10.1.0.0"), i),
			V6: nth(netip.MustParseAddr("fd01::"), i), MAC: otherMAC}))
	}
	bases := map[bool]netip.Addr{false: netip.MustParseAddr("100.64.0.0"), true: netip.MustParseAddr("2001:db8:100::")}
	misses := map[bool]netip.Addr{false: netip.MustParseAddr("198.18.0.0"), true: netip.MustParseAddr("2001:db8:eeee::")}
	for _, f := range families {
		for i := range perFamily {
			a := nth(bases[f.v6], i)
			require.NoError(t, percpuRetry(func() error {
				return h.o.SetAddress(a, Address{Held: true, Counted: true, SliceSize: 4096, Base: 1024, Table: 7900})
			}), "address %d", i)
			for idx := range uint16(8) {
				owner := ids[(i+int(idx))%nodes]
				if idx == sliceIndex+1 {
					owner = self
				}
				require.NoError(t, h.o.SetSlice(a, idx, owner))
			}
		}
	}
	sets := []int{1, 64, 1024, perFamily}
	for _, f := range families {
		v := map[bool]string{false: "v4", true: "v6"}[f.v6]
		miss, tunnel, local := make([][]byte, perFamily), make([][]byte, perFamily), make([][]byte, perFamily)
		for i := range perFamily {
			a := nth(bases[f.v6], i)
			miss[i] = packet(f, f.server, nth(misses[f.v6], i), protoTCP, ports(40000, 443))
			tunnel[i] = packet(f, f.server, a, protoUDP, ports(443, slicePort))
			local[i] = packet(f, f.server, a, protoUDP, ports(443, (sliceIndex+1)*4096+7))
		}
		report("announce_miss_"+v, h.o.PlAnnounceEth, miss, tcxNext, sets...)
		before := h.count("to_tunnel", f.v6)
		report("announce_to_tunnel_"+v, h.o.PlAnnounceEth, tunnel, tcxRedirect, sets...)
		require.GreaterOrEqual(t, h.count("to_tunnel", f.v6)-before, uint64(len(sets)*20_000), "the path timed is to_tunnel")
		before = h.count("owner_local", f.v6)
		report("announce_owner_local_"+v, h.o.PlAnnounceEth, local, tcxNext, sets...)
		require.GreaterOrEqual(t, h.count("owner_local", f.v6)-before, uint64(len(sets)*20_000), "the path timed is owner_local")
	}

	// The eBPF stage: 16,000 TCP flows a family, each to its own server
	// (nat holds 65,536 entries, two a flow), then their established packets.
	const flows = 16000
	s := newStageH(t)
	require.NoError(t, s.o.SetPodDev(0, PodDev{V4: pod4, V6: pod6, PodSet: stagePodSet}))
	for _, f := range families {
		v := map[bool]string{false: "v4", true: "v6"}[f.v6]
		ack := make([][]byte, flows)
		for i := range flows {
			dst := nth(misses[f.v6], i)
			_, _, err := s.o.PlPodOutEth.Benchmark(packet(f, s.pod[f.v6], dst, protoTCP, tcpSeg(40000, 443, flagSYN)), 1, nil)
			require.NoError(t, err)
			ack[i] = packet(f, s.pod[f.v6], dst, protoTCP, tcpSeg(40000, 443, flagACK))
		}
		require.Equal(t, uint64(flows), s.count("nat_new", f.v6), "every flow has its entries")
		want, _, err := s.o.PlPodOutEth.Benchmark(ack[0], 1, nil)
		require.NoError(t, err)
		before := s.count("nat_out", f.v6)
		report("stage_established_"+v, s.o.PlPodOutEth, ack, want, 1, 64, 1024, 4000, flows)
		require.GreaterOrEqual(t, s.count("nat_out", f.v6)-before, uint64(5*20_000), "the path timed is the flows'")
	}
}

// nth is base plus i in its last 32 bits.
func nth(base netip.Addr, i int) netip.Addr {
	b := base.As16()
	binary.BigEndian.PutUint32(b[12:], binary.BigEndian.Uint32(b[12:])+uint32(i))
	if base.Is4() {
		return netip.AddrFrom16(b).Unmap()
	}
	return netip.AddrFrom16(b)
}

// ---- the 4-node topology ---------------------------------------------------

const (
	gatePodSet = 10
	gateSlot4  = 1
	gateSlot6  = 2
)

var (
	gatePod4, gatePod6 = netip.MustParseAddr("10.244.1.5"), netip.MustParseAddr("fd44:1::5")
	gateCluster        = []netip.Prefix{netip.MustParsePrefix("10.244.0.0/16"), netip.MustParsePrefix("fd44::/16")}
	gateUnder          = []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2"),
		netip.MustParseAddr("fd00::1"), netip.MustParseAddr("fd00::2")}
)

// gateTopo is spike 10's pod -- A ==underlay== B -- server, in one of:
//
//	plain:  A and B route, and nothing else
//	cni:    A also SNATs the pod's flows to its own address, as a CNI's
//	        masquerade does: conntrack and NAT, nothing of egress
//	direct: A holds the egress addresses on its uplink, which is the pool
//	        interface: the direct path, with the tunnel's hops
//	tunnel: B holds them on its pool interface, and A tunnels to it (c)
//	ebpf:   tunnel, with A running the eBPF stage (newStageTunnel)
//
// In direct and tunnel A is a netfilter-stage pod node as on flannel:
// pl_pod_tag tags the pod's packets with its pod-set id, and egress's table
// classifies on the mark, SNATs into A's slice and routes the slot by its
// rule; both nodes have the hardening chains, the holder pl_announce. Its
// fields are what the measurements need.
type gateTopo struct {
	pod, a, b, srv *host
	counts         func() map[string][2]uint64
	server         map[bool]netip.Addr
}

func newGateTopo(t *testing.T, mode string, c tunCase) *gateTopo {
	t.Helper()
	g := &gateTopo{server: map[bool]netip.Addr{false: netip.MustParseAddr("172.30.10.1"), true: netip.MustParseAddr("fdaa::1")},
		counts: func() map[string][2]uint64 { return nil }}
	if mode == "ebpf" {
		var objA *Objects
		g.pod, g.srv, objA, _ = newStageTunnel(t, c)
		g.counts = func() map[string][2]uint64 { return nonzeroCounts(objA) }
		return g
	}
	nodeA, nodeB := NodeID("node-a"), NodeID("node-b")
	pod, a, b, srv := newHost(t, "pod"), newHost(t, "nodeA"), newHost(t, "nodeB"), newHost(t, "server")
	g.pod, g.a, g.b, g.srv = pod, a, b, srv
	wire(t, pod, "eth0", a, "vpod")
	wire(t, a, "ul", b, "ul")
	wire(t, b, "pool", srv, "eth0")
	pod.addr(t, "eth0", "10.244.1.5/24")
	pod.addr(t, "eth0", "fd44:1::5/64")
	pod.route(t, &netlink.Route{Gw: net.ParseIP("10.244.1.1")})
	pod.route(t, &netlink.Route{Gw: net.ParseIP("fd44:1::1")})
	a.addr(t, "vpod", "10.244.1.1/24")
	a.addr(t, "vpod", "fd44:1::1/64")
	a.addr(t, "ul", "10.0.0.1/24")
	a.addr(t, "ul", "fd00::1/64")
	a.route(t, &netlink.Route{Gw: net.ParseIP("10.0.0.2")})
	a.route(t, &netlink.Route{Gw: net.ParseIP("fd00::2")})
	b.addr(t, "ul", "10.0.0.2/24")
	b.addr(t, "ul", "fd00::2/64")
	b.addr(t, "pool", "172.30.10.2/24")
	b.addr(t, "pool", "fdaa::2/64")
	srv.addr(t, "eth0", "172.30.10.1/24")
	srv.addr(t, "eth0", "fdaa::1/64")
	srv.route(t, &netlink.Route{Gw: net.ParseIP("172.30.10.2")})
	srv.route(t, &netlink.Route{Gw: net.ParseIP("fdaa::2")})
	for _, h := range []*host{a, b} {
		h.sysctl(t, "net.ipv4.ip_forward", "1")
		h.sysctl(t, "net.ipv6.conf.all.forwarding", "1")
		h.sysctl(t, "net.ipv4.conf.all.rp_filter", "0")
	}
	switch mode {
	case "plain", "cni":
		b.route(t, &netlink.Route{Dst: cidr("10.244.1.0/24"), Gw: net.ParseIP("10.0.0.1")})
		b.route(t, &netlink.Route{Dst: cidr("fd44:1::/64"), Gw: net.ParseIP("fd00::1")})
		if mode == "cni" {
			cniMasquerade(t, a, "vpod", map[bool]netip.Addr{false: gateUnder[0], true: gateUnder[2]})
		}
		return g
	case "direct", "tunnel":
	default:
		t.Fatalf("no topology %q", mode)
	}

	objA := load(t)
	g.counts = func() map[string][2]uint64 { return nonzeroCounts(objA) }
	var mac [6]byte
	copy(mac[:], pod.link(t, "eth0").Attrs().HardwareAddr)
	require.NoError(t, objA.SetPodDev(a.link(t, "vpod").Attrs().Index, PodDev{V4: gatePod4, V6: gatePod6, PodSet: gatePodSet, MAC: mac}))
	require.NoError(t, objA.SyncCluster(gateCluster))
	// A strict reverse-path check, which the slot rules and src_valid_mark
	// must pass (design 6.11).
	a.sysctl(t, "net.ipv4.conf.all.rp_filter", "1")
	all := []Destination{{Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}}}
	stage := func(eg4, eg6 netip.Addr, mtu int) *PodStage {
		return &PodStage{Cluster: gateCluster, PodSets: map[uint8][]string{gatePodSet: {"p"}},
			Policies: map[string]Policy{"p": {
				V4: &PolicyFamily{Include: all, Slot: gateSlot4, Address: eg4},
				V6: &PolicyFamily{Include: all, Slot: gateSlot6, Address: eg6}}},
			Slots: map[uint8]Slot{
				gateSlot4: {Addr: eg4, First: stageFirst, Last: stageLast, MSS: uint16(mtu - 40)},
				gateSlot6: {Addr: eg6, First: stageFirst, Last: stageLast, MSS: uint16(mtu - 60)}}}
	}
	table := func(h *host, eg4, eg6 netip.Addr, pods *PodStage) {
		c, err := NftConn(nftables.WithNetNSFd(int(h.ns)))
		require.NoError(t, err)
		require.NoError(t, SyncTable(c, Table{Hardening: Hardening{TunnelPort: 6082, Nodes: gateUnder,
			Egress: []netip.Addr{eg4, eg6}}, Pods: pods}))
	}
	srcValidMark := func(h *host, dev string) {
		idx := h.link(t, dev).Attrs().Index
		require.NoError(t, h.in(func() error {
			_, err := EnsureSrcValidMark(idx, dev)
			return err
		}))
	}

	if mode == "direct" {
		eg4, eg6 := netip.MustParseAddr("10.0.0.110"), netip.MustParseAddr("fd00::110")
		a.addr(t, "ul", "10.0.0.110/32")
		a.addr(t, "ul", "fd00::110/128")
		ul := a.link(t, "ul").Attrs().Index
		require.NoError(t, objA.SetConfig(Config{Self: nodeA, TunIfindex: 1, Underlay4: true, Underlay6: true,
			Self4: gateUnder[0], Self6: gateUnder[2], TunPort: 6082}))
		require.NoError(t, objA.SetPoolInterface(ul, 0))
		for _, e := range []netip.Addr{eg4, eg6} {
			require.NoError(t, objA.SetAddress(e, Address{Held: true, SliceSize: 4096, Base: 1024, Table: uint32(PoolTable(0))}))
			require.NoError(t, objA.SetSlice(e, sliceIndex, nodeA))
		}
		_, err := SyncPoolTables(a.nl, map[int]uint32{ul: 0}, gateCluster)
		require.NoError(t, err)
		require.NoError(t, SyncRules(a.nl, 0, []MarkRule{{PrefReply, 0x80, ReplyTable}, {PrefDirect, 0x81, PoolTable(0)},
			{PrefSlot, gateSlot4, PoolTable(0)}, {PrefSlot, gateSlot6, PoolTable(0)}}))
		srcValidMark(a, "ul")
		table(a, eg4, eg6, stage(eg4, eg6, 1500))
		a.attach(t, "vpod", objA.PlPodTag, ebpf.AttachTCXIngress)
		a.attach(t, "ul", objA.PlAnnounceEth, ebpf.AttachTCXIngress)
		return g
	}

	// The tunnel: B holds the addresses.
	eg4, eg6 := netip.MustParseAddr("172.30.10.110"), netip.MustParseAddr("fdaa::110")
	b.addr(t, "pool", "172.30.10.110/32")
	b.addr(t, "pool", "fdaa::110/128")
	mode2 := ModeL3
	over := 36
	if c.under6 {
		over = 56
	}
	if c.l2 {
		mode2, over = ModeL2, over+14
	}
	pmtu := 1500 - over
	var tunA, tunB netlink.Link
	for _, x := range []struct {
		h  *host
		id uint64
		l  *netlink.Link
	}{{a, nodeA, &tunA}, {b, nodeB, &tunB}} {
		got, l, err := EnsureTunnel(x.h.nl, mode2, 6082, TunnelMAC(x.id))
		require.NoError(t, err)
		require.Equal(t, mode2, got)
		*x.l = l
	}
	a.sysctl(t, "net.ipv4.conf.purelb-eg0.rp_filter", "1")
	b.sysctl(t, "net.ipv4.conf.purelb-eg0.rp_filter", "0")
	underA, underB := Node{V4: gateUnder[0]}, Node{V4: gateUnder[1]}
	if c.under6 {
		underA, underB = Node{V6: gateUnder[2]}, Node{V6: gateUnder[3]}
	}
	underA.MAC, underB.MAC = TunnelMAC(nodeA), TunnelMAC(nodeB)
	objB := load(t)
	require.NoError(t, objA.SetConfig(Config{Self: nodeA, TunIfindex: tunA.Attrs().Index, TunMTU: uint32(pmtu), L2: c.l2,
		TunMAC: TunnelMAC(nodeA), Underlay4: !c.under6, Underlay6: c.under6, Self4: underA.V4, Self6: underA.V6, TunPort: 6082}))
	require.NoError(t, objB.SetConfig(Config{Self: nodeB, TunIfindex: tunB.Attrs().Index, TunMTU: uint32(pmtu), L2: c.l2,
		TunMAC: TunnelMAC(nodeB), Underlay4: !c.under6, Underlay6: c.under6, Self4: underB.V4, Self6: underB.V6, TunPort: 6082}))
	require.NoError(t, objA.SetNode(nodeB, underB))
	require.NoError(t, objB.SetNode(nodeA, underA))
	require.NoError(t, objA.SetSteer(gateSlot4, []uint64{nodeB}))
	require.NoError(t, objA.SetSteer(gateSlot6, []uint64{nodeB}))
	pool := b.link(t, "pool").Attrs().Index
	require.NoError(t, objB.SetPoolInterface(pool, 0))
	for _, e := range []netip.Addr{eg4, eg6} {
		require.NoError(t, objA.SetAddress(e, Address{SliceSize: 4096, Base: 1024}))
		require.NoError(t, objB.SetAddress(e, Address{Held: true, SliceSize: 4096, Base: 1024, Table: uint32(PoolTable(0))}))
		require.NoError(t, objA.SetSlice(e, sliceIndex, nodeA))
		require.NoError(t, objB.SetSlice(e, sliceIndex, nodeA))
	}
	throws := append(slices.Clone(gateCluster), netip.PrefixFrom(gateUnder[1], 32), netip.PrefixFrom(gateUnder[3], 128))
	require.NoError(t, SyncTargets(a.nl, Targets{Tunnel: tunA.Attrs().Index, MTU4: pmtu, MTU6: max(pmtu, 1280), Throws: throws}))
	require.NoError(t, SyncRules(a.nl, 0, []MarkRule{{PrefReply, 0x80, ReplyTable},
		{PrefSlot, gateSlot4, TunnelTable}, {PrefSlot, gateSlot6, TunnelTable}}))
	srcValidMark(a, TunnelName)
	_, err := SyncPoolTables(b.nl, map[int]uint32{pool: 0}, gateCluster)
	require.NoError(t, err)
	srcValidMark(b, "pool")
	table(a, eg4, eg6, stage(eg4, eg6, pmtu))
	table(b, eg4, eg6, nil)
	a.attach(t, "vpod", objA.PlPodTag, ebpf.AttachTCXIngress)
	a.attach(t, TunnelName, objA.PlSteer, ebpf.AttachTCXEgress)
	a.attach(t, TunnelName, objA.PlAnnounceTun, ebpf.AttachTCXIngress)
	b.attach(t, "pool", objB.PlAnnounceEth, ebpf.AttachTCXIngress)
	b.attach(t, TunnelName, objB.PlAnnounceTun, ebpf.AttachTCXIngress)
	return g
}

// cniMasquerade SNATs what arrives on dev to addr, per family, at srcnat
// priority, as flannel's masquerade does.
func cniMasquerade(t *testing.T, h *host, dev string, addr map[bool]netip.Addr) {
	t.Helper()
	c, err := nftables.New(nftables.WithNetNSFd(int(h.ns)))
	require.NoError(t, err)
	tbl := c.AddTable(&nftables.Table{Family: nftables.TableFamilyINet, Name: "gate_cni"})
	post := c.AddChain(&nftables.Chain{Name: "post", Table: tbl, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityRef(100)})
	name := make([]byte, 16)
	copy(name, dev)
	for _, v6 := range []bool{false, true} {
		fam, nfp := uint32(unix.NFPROTO_IPV4), byte(unix.NFPROTO_IPV4)
		if v6 {
			fam, nfp = unix.NFPROTO_IPV6, unix.NFPROTO_IPV6
		}
		c.AddRule(&nftables.Rule{Table: tbl, Chain: post, Exprs: []expr.Any{
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{nfp}},
			&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: name},
			&expr.Immediate{Register: 1, Data: addr[v6].AsSlice()},
			&expr.NAT{Type: expr.NATTypeSourceNAT, Family: fam, RegAddrMin: 1, RegAddrMax: 1},
		}})
	}
	require.NoError(t, c.Flush())
}

// tcp is perfRuns 2-second transfers each way between the pod and the server.
func (g *gateTopo) tcp(t *testing.T, v6 bool) stream {
	t.Helper()
	hp := net.JoinHostPort(g.server[v6].String(), "8000")
	var ln net.Listener
	require.NoError(t, g.srv.in(func() (err error) {
		ln, err = net.Listen("tcp", hp)
		return err
	}))
	defer ln.Close()
	go tcpServe(ln)
	var s stream
	for i, d := range []byte{'U', 'D'} {
		var gb, cp []float64
		for range perfRuns {
			x, busy := tcpLoad(t, g.pod, g.counts, d, hp)
			gb, cp = append(gb, x), append(cp, busy/x)
		}
		s[i] = dirResult{gbps: median(gb), cpg: median(cp)}
		t.Logf("GATEDATA tcp %c | Gbit/s %s | CPUs per Gbit/s %s", d, maxMed(gb), minMed(cp))
	}
	return s
}

// ---- tunnel and direct throughput -------------------------------------------

// TestGateTunnel: TCP through each path against plain routing over the same
// four nodes, both inner families; netfilter-stage tunnels in both modes and
// underlay families, the direct path, and the eBPF stage's tunnels.
func TestGateTunnel(t *testing.T) {
	perfOrSkip(t)
	for _, inner6 := range []bool{false, true} {
		fam := map[bool]string{false: "inner4", true: "inner6"}[inner6]
		var plain stream
		t.Run(fam+"/plain", func(t *testing.T) { plain = newGateTopo(t, "plain", tunCase{}).tcp(t, inner6) })
		t.Run(fam+"/direct", func(t *testing.T) {
			gateRatios(t, "direct_"+fam, plain, newGateTopo(t, "direct", tunCase{}).tcp(t, inner6), gateDirect)
		})
		for _, mode := range []string{"tunnel", "ebpf"} {
			for _, c := range []tunCase{{l2: false}, {under6: true}, {l2: true}, {under6: true, l2: true}} {
				c.inner6 = inner6
				name := fmt.Sprintf("%s_%s_%s_underlay%s", mode, fam, map[bool]string{false: "L3", true: "L2"}[c.l2],
					map[bool]string{false: "4", true: "6"}[c.under6])
				t.Run(name, func(t *testing.T) {
					slab0 := memInfo(t, "Slab")
					gateRatios(t, name, plain, newGateTopo(t, mode, c).tcp(t, inner6), gateTunnel)
					t.Logf("GATEDATA %s slab %+d kB", name, memInfo(t, "Slab")-slab0)
				})
			}
		}
	}
}

// ---- nft per established flow -------------------------------------------------

// TestGateNft: an established flow's rate through the egress table (the
// direct path) against a CNI's masquerade (conntrack and SNAT): 64-byte UDP
// packets and TCP both ways. Plain routing is logged for scale.
func TestGateNft(t *testing.T) {
	perfOrSkip(t)
	for _, v6 := range []bool{false, true} {
		fam := map[bool]string{false: "v4", true: "v6"}[v6]
		mpps := map[string]float64{}
		tcp := map[string]stream{}
		for _, mode := range []string{"plain", "cni", "direct"} {
			t.Run(fam+"/"+mode, func(t *testing.T) {
				g := newGateTopo(t, mode, tunCase{})
				// TCP first: the UDP flood leaves its drop on the server's link.
				tcp[mode] = g.tcp(t, v6)
				m, ns := udpLoad(t, g.pod, g.srv, g.server[v6], g.counts, true)
				t.Logf("GATEDATA nft %s %s udp 64B | Mpps %s | CPU ns/pkt %s", fam, mode, maxMed(m), minMed(ns))
				mpps[mode] = median(m)
			})
		}
		if mpps["cni"] == 0 || mpps["direct"] == 0 {
			t.Errorf("nft %s: not measured", fam)
			continue
		}
		r := mpps["direct"] / mpps["cni"]
		gateLog(t, "nft_udp_small_"+fam+"_rate", r, "x")
		assert.GreaterOrEqual(t, r, 0.70, "64-byte UDP through the egress table against a CNI's SNAT, %s", fam)
		for i, dir := range []string{"upload", "download"} {
			r := tcp["direct"][i].gbps / tcp["cni"][i].gbps
			gateLog(t, "nft_tcp_"+fam+"_"+dir+"_rate", r, "x")
			assert.GreaterOrEqual(t, r, 0.80, "TCP %s through the egress table against a CNI's SNAT, %s", dir, fam)
		}
	}
}

// ---- new flows until the NAT fails ---------------------------------------------

// rawUDP sends whole IP packets from h; send blocks while the socket is full.
func rawUDP(t *testing.T, h *host, v6 bool) (send func(pkt []byte, dst netip.Addr) error, done func()) {
	t.Helper()
	var fd int
	require.NoError(t, h.in(func() (err error) {
		af := unix.AF_INET
		if v6 {
			af = unix.AF_INET6
		}
		fd, err = unix.Socket(af, unix.SOCK_RAW, unix.IPPROTO_RAW)
		return err
	}))
	return func(pkt []byte, dst netip.Addr) error {
		var sa unix.Sockaddr
		if dst.Is6() {
			sa = &unix.SockaddrInet6{Addr: dst.As16()}
		} else {
			sa = &unix.SockaddrInet4{Addr: dst.As4()}
		}
		for {
			err := unix.Sendto(fd, pkt, 0, sa)
			if err == unix.ENOBUFS || err == unix.EAGAIN {
				time.Sleep(time.Millisecond)
				continue
			}
			return err
		}
	}, func() { unix.Close(fd) }
}

// udpIP is one UDP datagram with a valid checksum (conntrack checks it), as
// an IP packet.
func udpIP(src, dst netip.Addr, sport, dport uint16) []byte {
	u := binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, sport), dport)
	u = binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(u, 12), 0)
	u = append(u, "flow"...)
	ps := append(append(src.AsSlice(), dst.AsSlice()...), 0, 0, byte(len(u)>>8), byte(len(u)), 0, 0, 0, protoUDP)
	if src.Is4() {
		ps = append(append(src.AsSlice(), dst.AsSlice()...), 0, protoUDP, byte(len(u)>>8), byte(len(u)))
	}
	binary.BigEndian.PutUint16(u[6:], checksum(append(ps, u...)))
	if src.Is6() {
		return ipv6(src, dst, protoUDP, u)
	}
	return ipv4(src, dst, protoUDP, v4opts{}, u)
}

// ctCount reads h's conntrack entry count.
func ctCount(t *testing.T, h *host) func() int {
	t.Helper()
	var f *os.File
	require.NoError(t, h.in(func() (err error) {
		f, err = os.Open("/proc/sys/net/netfilter/nf_conntrack_count")
		return err
	}))
	t.Cleanup(func() { f.Close() })
	return func() int {
		b := make([]byte, 32)
		n, _ := f.ReadAt(b, 0)
		c, _ := strconv.Atoi(strings.TrimSpace(string(b[:n])))
		return c
	}
}

// TestGateNatFillNft fills one 4,096-port slice with new UDP flows, each one
// packet from its own source port, sent as fast as a raw socket can: the
// first flow that got no conntrack entry must come at 85% of the slice or
// later, and the rate up to 87.5% at least half a CNI masquerade's (which has
// the whole port range). What moves once the slice is full is logged: the
// gate needs an exhaustion count.
func TestGateNatFillNft(t *testing.T) {
	perfOrSkip(t)
	for _, v6 := range []bool{false, true} {
		fam := map[bool]string{false: "v4", true: "v6"}[v6]
		rate := map[string]float64{}
		for _, mode := range []string{"cni", "direct"} {
			t.Run(fam+"/"+mode, func(t *testing.T) {
				g := newGateTopo(t, mode, tunCase{})
				g.a.sysctl(t, "net.netfilter.nf_conntrack_udp_timeout", "600")
				ctnl, err := netlink.NewHandleAt(g.a.ns, unix.NETLINK_NETFILTER)
				require.NoError(t, err)
				defer ctnl.Close()
				count := ctCount(t, g.a)
				send, done := rawUDP(t, g.pod, v6)
				defer done()
				src, dst := gatePod4, g.server[false]
				if v6 {
					src, dst = gatePod6, g.server[true]
				}
				const total, below = 8192, 3584
				pkts := make([][]byte, total)
				for i := range pkts {
					pkts[i] = udpIP(src, dst, uint16(1024+i), 9200)
				}
				var r1 []float64
				for range perfRuns {
					require.NoError(t, ctnl.ConntrackTableFlush(netlink.ConntrackTable))
					time.Sleep(200 * time.Millisecond)
					s := time.Now()
					for j := range below {
						require.NoError(t, send(pkts[j], dst))
					}
					r1 = append(r1, float64(below)/time.Since(s).Seconds())
					for j := below; j < total; j++ {
						require.NoError(t, send(pkts[j], dst))
					}
					time.Sleep(100 * time.Millisecond)
				}
				rate[mode] = median(r1)
				t.Logf("GATEDATA natfill nft %s %s flows 1-%d | flows/s %s", fam, mode, below, maxMed(r1))
				require.NoError(t, ctnl.ConntrackTableFlush(netlink.ConntrackTable))
				time.Sleep(200 * time.Millisecond)
				before := g.counts()
				st0 := ctStats(t, g.a)
				insertFailed := func() (n uint64) {
					require.NoError(t, g.a.in(func() (err error) { n, err = ConntrackInsertFailed(); return err }))
					return n
				}
				ins0 := insertFailed()
				first, c := 0, count()
				for j := range total {
					require.NoError(t, send(pkts[j], dst))
					if n := count(); n == c && first == 0 {
						first = j + 1
					} else {
						c = n
					}
				}
				time.Sleep(100 * time.Millisecond)
				t.Logf("GATEDATA natfill nft %s %s entries %d of %d flows; first with none %d; ct stat changes %s; counters %v -> %v",
					fam, mode, count(), total, first, ctDelta(st0, ctStats(t, g.a)), before, g.counts())
				if mode == "direct" {
					require.NotZero(t, first, "a 4,096-port slice can't take 8,192 flows")
					gateLog(t, "natfill_nft_first_failure_"+fam, float64(first-1)/4096, "of the slice")
					assert.GreaterOrEqual(t, first-1, 4096*85/100, "the first failure, %s", fam)
					// What conntrack_insert_failed_total reads: the flows past the slice.
					failed := insertFailed() - ins0
					gateLog(t, "natfill_nft_insert_failed_"+fam, float64(failed), "flows")
					assert.GreaterOrEqual(t, int(failed), total-count(), "insert_failed counts the refused flows, %s", fam)
				}
			})
		}
		if rate["cni"] > 0 && rate["direct"] > 0 {
			gateLog(t, "natfill_nft_rate_"+fam, rate["direct"]/rate["cni"], "x")
			assert.GreaterOrEqual(t, rate["direct"]/rate["cni"], 0.5, "new-flow rate against a CNI's SNAT, %s", fam)
		}
	}
}

// ctStats is h's conntrack statistics, summed over the CPUs.
func ctStats(t *testing.T, h *host) map[string]uint64 {
	t.Helper()
	var out map[string]uint64
	require.NoError(t, h.in(func() (err error) { out, err = ConntrackStats(); return err }))
	return out
}

func ctDelta(a, b map[string]uint64) string {
	var out []string
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range b {
			if !yield(k) {
				return
			}
		}
	}) {
		if k != "entries" && k != "searched" && k != "found" && k != "search_restart" && b[k] != a[k] {
			out = append(out, fmt.Sprintf("%s+%d", k, b[k]-a[k]))
		}
	}
	return strings.Join(out, " ")
}

// TestGateNatFillEBPF fills one 4,096-port slice through pl_pod_out: the first
// failure at 85% of the slice or later, both families.
func TestGateNatFillEBPF(t *testing.T) {
	gateOrSkip(t)
	for _, f := range families {
		t.Run(f.name, func(t *testing.T) {
			s := newStageH(t)
			first := 0
			for i := range 8192 {
				ret, _, _ := s.out(s.pkt(f, protoUDP, ports(uint16(1024+i), 53)))
				if ret == uint32(tcxDrop) && first == 0 {
					first = i + 1
				}
			}
			require.NotZero(t, first, "a 4,096-port slice can't take 8,192 flows")
			flows, err := s.o.NatFlows()
			require.NoError(t, err)
			t.Logf("GATEDATA natfill ebpf %s: first failure %d, %d flows mapped, nat_insert_failed %d",
				f.name, first, len(flows), s.count("nat_insert_failed", f.v6))
			gateLog(t, "natfill_ebpf_first_failure_"+map[bool]string{false: "v4", true: "v6"}[f.v6], float64(first-1)/4096, "of the slice")
			assert.GreaterOrEqual(t, first-1, 4096*85/100)
			assert.NotZero(t, s.count("nat_insert_failed", f.v6), "exhaustion is counted")
		})
	}
}

// ---- conntrack ---------------------------------------------------------------------

// TestGateConntrack fills the direct path's pod node to 100,000 conntrack
// entries per family, half the pod's egress flows (their slot in the ct
// mark), half another device's: the slab each entry costs, and the time the
// agent's own mark-filtered dump (CtFlows) takes per 1,000 entries.
func TestGateConntrack(t *testing.T) {
	perfOrSkip(t)
	g := newGateTopo(t, "direct", tunCase{})
	require.NoError(t, os.WriteFile("/proc/sys/net/netfilter/nf_conntrack_max", []byte("524288"), 0o644))
	bg := newHost(t, "bg")
	wire(t, bg, "eth0", g.a, "vbg")
	bg.addr(t, "eth0", "10.245.1.5/24")
	bg.addr(t, "eth0", "fd45:1::5/64")
	g.a.addr(t, "vbg", "10.245.1.1/24")
	g.a.addr(t, "vbg", "fd45:1::1/64")
	bg.route(t, &netlink.Route{Gw: net.ParseIP("10.245.1.1")})
	bg.route(t, &netlink.Route{Gw: net.ParseIP("fd45:1::1")})
	g.a.sysctl(t, "net.netfilter.nf_conntrack_udp_timeout", "3600")
	count := ctCount(t, g.a)
	time.Sleep(time.Second) // earlier tests' entries freed (RCU)
	c0, slab0 := count(), memInfo(t, "Slab")
	const per = 100_000
	for _, v6 := range []bool{false, true} {
		sendE, doneE := rawUDP(t, g.pod, v6)
		sendB, doneB := rawUDP(t, bg, v6)
		pod, srv, other := gatePod4, g.server[false], netip.MustParseAddr("10.245.1.5")
		if v6 {
			pod, srv, other = gatePod6, g.server[true], netip.MustParseAddr("fd45:1::5")
		}
		bgDst := func(i int) netip.Addr {
			if v6 {
				a := netip.MustParseAddr("fdbb::").As16()
				a[13], a[14], a[15] = byte(i>>16), byte(i>>8), byte(i)
				return netip.AddrFrom16(a)
			}
			return netip.AddrFrom4([4]byte{172, 31, byte(i >> 8), byte(i)})
		}
		for i := range per / 2 {
			// At most 2,000 flows per server port: well inside one slice.
			require.NoError(t, sendE(udpIP(pod, srv, uint16(30000+i%2000), uint16(10000+i/2000)), srv))
			require.NoError(t, sendB(udpIP(other, bgDst(i), 40000, 9), bgDst(i)))
		}
		doneE()
		doneB()
	}
	time.Sleep(500 * time.Millisecond)
	entries := count() - c0
	perEntry := float64(memInfo(t, "Slab")-slab0) * 1024 / float64(entries)
	t.Logf("GATEDATA conntrack %d entries; slab %s", entries, slabTop(t, 3))
	require.Greater(t, entries, 2*per*95/100, "the flows made their entries")
	gateLog(t, "conntrack_bytes_per_flow", perEntry, "B")
	assert.LessOrEqual(t, perEntry, 300.0, "slab per conntrack entry")

	var ms []float64
	var n int
	for range perfRuns {
		require.NoError(t, g.a.in(func() error {
			s := time.Now()
			fl, err := CtFlows(0, gateSlot4)
			d := time.Since(s)
			n = len(fl)
			ms = append(ms, float64(d.Microseconds())/1000)
			return err
		}))
	}
	require.InDelta(t, per/2, n, per/20, "the dump returns the slot's flows")
	perK := median(ms) / (float64(entries) / 1000)
	t.Logf("GATEDATA conntrack mark-filtered dump of %d entries (%d match) ms %s", entries, n, minMed(ms))
	gateLog(t, "conntrack_dump_ms_per_1k", perK, "ms")
	assert.LessOrEqual(t, perK, 0.3, "mark-filtered dump per 1,000 entries")
}

// ---- map memory -------------------------------------------------------------------

// TestGateMapMemory: the memory the kernel charges for egress's maps, empty
// and with every map full (fdinfo memlock); the agent's resident set leaves
// it out, its memory cgroup does not.
func TestGateMapMemory(t *testing.T) {
	gateOrSkip(t)
	o := load(t)
	type mm struct {
		name string
		m    *ebpf.Map
	}
	var maps []mm
	v := reflect.ValueOf(o.egressMaps)
	for i := range v.NumField() {
		maps = append(maps, mm{v.Type().Field(i).Tag.Get("ebpf"), v.Field(i).Interface().(*ebpf.Map)})
	}
	slices.SortFunc(maps, func(a, b mm) int { return strings.Compare(a.name, b.name) })
	memlock := func(m *ebpf.Map) int {
		b, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", m.FD()))
		require.NoError(t, err)
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "memlock:"); ok {
				n, err := strconv.Atoi(strings.TrimSpace(v))
				require.NoError(t, err)
				return n
			}
		}
		t.Fatal("no memlock in fdinfo")
		return 0
	}
	ncpu, err := ebpf.PossibleCPU()
	require.NoError(t, err)
	var empty, full int
	for _, x := range maps {
		e := memlock(x.m)
		info, err := x.m.Info()
		require.NoError(t, err)
		switch x.m.Type() {
		case ebpf.Hash, ebpf.LRUHash, ebpf.PerCPUHash, ebpf.LRUCPUHash, ebpf.LPMTrie:
			// A per-CPU map takes one value per possible CPU.
			var val any = make([]byte, x.m.ValueSize())
			if x.m.Type() == ebpf.PerCPUHash || x.m.Type() == ebpf.LRUCPUHash {
				elem := reflect.ArrayOf(int(x.m.ValueSize()), reflect.TypeFor[byte]())
				val = reflect.MakeSlice(reflect.SliceOf(elem), ncpu, ncpu).Interface()
			}
			key := make([]byte, x.m.KeySize())
			for i := range int(x.m.MaxEntries()) {
				clear(key)
				if x.m.Type() == ebpf.LPMTrie {
					// The longest prefix its data holds.
					binary.NativeEndian.PutUint32(key, (x.m.KeySize()-4)*8)
					binary.BigEndian.PutUint32(key[len(key)-4:], uint32(i))
				} else {
					binary.NativeEndian.PutUint32(key, uint32(i))
				}
				require.NoError(t, percpuRetry(func() error { return x.m.Put(key, val) }), "%s entry %d", x.name, i)
			}
		}
		f := memlock(x.m)
		empty, full = empty+e, full+f
		t.Logf("GATEDATA map %s %s max %d: memlock empty %d full %d", x.name, info.Type, x.m.MaxEntries(), e, f)
	}
	gateLog(t, "maps_memlock_empty", float64(empty)/(1<<20), "MiB")
	gateLog(t, "maps_memlock_full", float64(full)/(1<<20), "MiB")
}
