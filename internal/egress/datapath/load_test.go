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
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"purelb.io/internal/bpfpin"
)

// load loads the programs as the agent does, with CAP_BPF and
// CAP_NET_ADMIN only when the test runs that way (the bpf-test job and the
// VM matrix). EGRESS_BPF_TESTS=required turns a skip into a failure.
func load(t *testing.T) *Objects {
	t.Helper()
	o, err := Load("")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, ebpf.ErrNotSupported) {
		if os.Getenv("EGRESS_BPF_TESTS") == "required" {
			t.Fatalf("BPF tests required but not permitted: %v", err)
		}
		t.Skipf("needs CAP_BPF and CAP_NET_ADMIN: %v", err)
	}
	var ve *ebpf.VerifierError
	if errors.As(err, &ve) {
		t.Fatalf("verifier: %+v", ve)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = o.Close() })
	return o
}

// Every program loads under the agent's capabilities.
func TestLoad(t *testing.T) {
	load(t)
}

// RecoverNodes reads back what SetNode wrote, both families, and removes
// underlay addresses whose node is gone or no longer has them.
func TestRecoverNodes(t *testing.T) {
	o := load(t)
	a := Node{V4: netip.MustParseAddr("10.0.0.2"), V6: netip.MustParseAddr("fd00::2"), MAC: TunnelMAC(NodeID("a"))}
	b := Node{V4: netip.MustParseAddr("10.0.0.3"), MAC: TunnelMAC(NodeID("b"))}
	require.NoError(t, o.SetNode(NodeID("a"), a))
	require.NoError(t, o.SetNode(NodeID("b"), b))
	// Orphans: an underlay address of a node not in the map, and one its
	// node no longer has.
	require.NoError(t, o.SetNode(NodeID("gone"), Node{V6: netip.MustParseAddr("fd00::9")}))
	require.NoError(t, o.Nodes.Delete(NodeID("gone")))
	require.NoError(t, o.NodeByUnderlay.Put(&egressUnderlayKey{Addr: [4]uint32{binary.NativeEndian.Uint32([]byte{10, 0, 0, 8})}},
		NodeID("b")))

	nodes, err := o.RecoverNodes()
	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, a.V4, nodes[NodeID("a")].V4)
	assert.Equal(t, a.V6, nodes[NodeID("a")].V6)
	assert.Equal(t, a.MAC.String(), nodes[NodeID("a")].MAC.String())
	assert.Equal(t, b.V4, nodes[NodeID("b")].V4)
	assert.False(t, nodes[NodeID("b")].V6.IsValid())

	var k egressUnderlayKey
	var id uint64
	have := map[netip.Addr]uint64{}
	it := o.NodeByUnderlay.Iterate()
	for it.Next(&k, &id) {
		have[unwords(k.Addr, k.V6 != 0)] = id
	}
	require.NoError(t, it.Err())
	assert.Equal(t, map[netip.Addr]uint64{a.V4: NodeID("a"), a.V6: NodeID("a"), b.V4: NodeID("b")}, have)
}

// underlayOwners reads the underlay address -> node map.
func underlayOwners(t *testing.T, o *Objects) map[netip.Addr]uint64 {
	t.Helper()
	var k egressUnderlayKey
	var id uint64
	have := map[netip.Addr]uint64{}
	it := o.NodeByUnderlay.Iterate()
	for it.Next(&k, &id) {
		have[unwords(k.Addr, k.V6 != 0)] = id
	}
	require.NoError(t, it.Err())
	return have
}

// Two nodes swap addresses (both families), their Nodes updated one at a
// time in either order: once both updates are in, each address belongs to
// the node that has it, and so it does for an agent that started between
// the two updates (it writes both nodes on the shared address, in map
// order, so the stale one may own it). Before the fix the second update
// deleted the address the first node had just taken.
func TestSyncNodesSwap(t *testing.T) {
	o := load(t)
	a, b, c := NodeID("a"), NodeID("b"), NodeID("c")
	node := func(id uint64, i int) Node {
		return Node{V4: netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}),
			V6: netip.MustParseAddr(fmt.Sprintf("fd00::%d", i)), MAC: TunnelMAC(id)}
	}
	owners := func(m map[uint64]Node) map[netip.Addr]uint64 {
		w := map[netip.Addr]uint64{}
		for id, n := range m {
			w[n.V4], w[n.V6] = id, id
		}
		return w
	}
	sync := func(have, want map[uint64]Node) map[uint64]Node {
		got, _, err := o.SyncNodes(have, want)
		require.NoError(t, err)
		require.Equal(t, want, got)
		read, err := o.ReadNodes()
		require.NoError(t, err)
		require.Equal(t, len(want), len(read))
		return got
	}
	start := map[uint64]Node{a: node(a, 4), b: node(b, 5), c: node(c, 6)}
	swapped := map[uint64]Node{a: node(a, 5), b: node(b, 4), c: node(c, 6)}
	have := sync(map[uint64]Node{}, start)
	assert.Equal(t, owners(start), underlayOwners(t, o))

	// a's Node first, then b's.
	have = sync(have, map[uint64]Node{a: node(a, 5), b: node(b, 5), c: node(c, 6)})
	have = sync(have, swapped)
	assert.Equal(t, owners(swapped), underlayOwners(t, o), "a first, then b")

	// Back again, b's Node first.
	have = sync(have, map[uint64]Node{a: node(a, 5), b: node(b, 5), c: node(c, 6)})
	have = sync(have, start)
	assert.Equal(t, owners(start), underlayOwners(t, o), "b first, then a")
	have = sync(have, map[uint64]Node{})
	assert.Empty(t, underlayOwners(t, o))

	// An agent that starts between the updates; map order picks the
	// shared address's owner, so repeat until both have owned it.
	seen := map[uint64]bool{}
	for i := 0; i < 64 && len(seen) < 2; i++ {
		have = sync(have, map[uint64]Node{a: node(a, 5), b: node(b, 5), c: node(c, 6)})
		seen[underlayOwners(t, o)[node(a, 5).V4]] = true
		have = sync(have, swapped)
		require.Equal(t, owners(swapped), underlayOwners(t, o), "started mid-swap, run %d", i)
		have = sync(have, map[uint64]Node{})
	}
	assert.Len(t, seen, 2, "both nodes owned the shared address at some start")
	_ = have
}

// TestSyncNodesLimit: past the node map's 1,024 entries every node that
// fits is written and the error names the limit once, not per node.
func TestSyncNodesLimit(t *testing.T) {
	o := load(t)
	max := int(o.Nodes.MaxEntries())
	require.Equal(t, 1024, max)
	want := map[uint64]Node{}
	for i := range max + 3 {
		id := NodeID(fmt.Sprintf("n%d", i))
		want[id] = Node{V4: netip.AddrFrom4([4]byte{10, 1, byte(i >> 8), byte(i)}),
			V6: netip.MustParseAddr(fmt.Sprintf("fd00::1:%x", i)), MAC: TunnelMAC(id)}
	}
	got, changed, err := o.SyncNodes(map[uint64]Node{}, want)
	assert.True(t, changed)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "egress supports at most 1024 nodes; 3 not written")
	assert.Equal(t, 1, strings.Count(err.Error(), "argument list too long"), err.Error())
	assert.Len(t, got, max)
	read, err := o.ReadNodes()
	require.NoError(t, err)
	assert.Len(t, read, max)
}

// RecoverAddresses reads back what SetAddress, SetSlice, SetReserved and
// SetServicePort wrote, both families, including entries of an address
// without an addr_cfg entry; an address not held can have no slice size.
func TestRecoverAddresses(t *testing.T) {
	o := load(t)
	a4, a6, orphan := netip.MustParseAddr("192.0.2.7"), netip.MustParseAddr("2001:db8::7"), netip.MustParseAddr("192.0.2.9")
	require.NoError(t, o.SetAddress(a4, Address{Held: true, ServicePorts: true, ReservedPorts: true, SliceSize: 4096,
		Base: 1024, Table: 7900}))
	require.NoError(t, o.SetAddress(a6, Address{}))
	require.Error(t, o.SetAddress(a6, Address{Held: true}), "a held address needs its slice size")
	require.NoError(t, o.SetSlice(a4, 9, NodeID("b")))
	require.NoError(t, o.SetReserved(a4, 17, 5060, NodeID("c")))
	require.NoError(t, o.SetServicePort(a4, 6, 443))
	require.NoError(t, o.SetSlice(orphan, 3, NodeID("b")))

	got, err := o.RecoverAddresses()
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, Address{Held: true, ServicePorts: true, ReservedPorts: true, SliceSize: 4096, Base: 1024,
		Table: 7900}, got[a4].Address)
	assert.Equal(t, map[uint16]uint64{9: NodeID("b")}, got[a4].Slices)
	assert.Equal(t, map[PortKey]uint64{{Proto: 17, Port: 5060}: NodeID("c")}, got[a4].Reserved)
	assert.Equal(t, map[PortKey]bool{{Proto: 6, Port: 443}: true}, got[a4].Services)
	assert.Equal(t, Address{}, got[a6].Address, "not held, no slice size")
	var e egressAddrEntry
	k := addrKey(a6)
	require.NoError(t, o.AddrCfg.Lookup(&k, &e))
	assert.Zero(t, e.Shift, "an unknown slice size is written as shift 0")
	assert.Equal(t, Address{}, got[orphan].Address)
	assert.Equal(t, map[uint16]uint64{3: NodeID("b")}, got[orphan].Slices)
}

// What is pinned can be read back read-only and removed, and only what egress
// pinned counts.
func TestPinnedReadAndRemove(t *testing.T) {
	load(t) // skips without the capabilities
	if !bpfpin.Usable("/sys/fs/bpf") {
		t.Skip("needs a bpffs at /sys/fs/bpf")
	}
	dir, err := os.MkdirTemp("/sys/fs/bpf", "egress-pin-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	assert.Zero(t, PinnedCount(dir))

	o, err := Load(dir)
	require.NoError(t, err)
	addr := netip.MustParseAddr("192.0.2.7")
	require.NoError(t, o.SetAddress(addr, Address{Held: true, Counted: true, SliceSize: 4096, Base: 1024}))
	require.NoError(t, o.Close())
	assert.Positive(t, PinnedCount(dir))
	assert.True(t, Pinned(dir))

	ro, err := OpenPinned(dir)
	require.NoError(t, err)
	got, err := ro.RecoverAddresses()
	require.NoError(t, err)
	assert.True(t, got[addr].Held)
	tr, err := ro.TrafficCounts()
	require.NoError(t, err)
	assert.Contains(t, tr, addr, "an address has its traffic entry")
	require.NoError(t, ro.Close())

	require.NoError(t, RemovePins(dir))
	assert.Zero(t, PinnedCount(dir))
}

// TestAddressCounters: an address has traffic counters only while it is
// Counted, recovery reads that back, and counters with no addr_cfg entry
// are recovered so the next apply prunes them.
func TestAddressCounters(t *testing.T) {
	o := load(t)
	a, orphan := netip.MustParseAddr("192.0.2.7"), netip.MustParseAddr("2001:db8::9")
	has := func(addr netip.Addr) bool {
		tr, err := o.TrafficCounts()
		require.NoError(t, err)
		_, ok := tr[addr]
		return ok
	}
	recovered := func() map[netip.Addr]*AddressEntries {
		got, err := o.RecoverAddresses()
		require.NoError(t, err)
		return got
	}
	require.NoError(t, o.SetAddress(a, Address{SliceSize: 4096, Base: 1024}))
	assert.False(t, has(a), "not counted: no counters")
	assert.False(t, recovered()[a].Counted)
	require.NoError(t, o.SetAddress(a, Address{Counted: true, SliceSize: 4096, Base: 1024}))
	assert.True(t, has(a))
	assert.True(t, recovered()[a].Counted)
	require.NoError(t, o.SetAddress(a, Address{SliceSize: 4096, Base: 1024}))
	assert.False(t, has(a), "no longer counted: counters removed")

	require.NoError(t, o.EnsureTraffic(orphan))
	got := recovered()[orphan]
	require.NotNil(t, got)
	assert.True(t, got.Counted)
	assert.Zero(t, got.SliceSize)
	require.NoError(t, o.DeleteAddress(orphan))
	assert.False(t, has(orphan))
}

func TestPinPrefixes(t *testing.T) {
	spec, err := loadEgress()
	require.NoError(t, err)
	for _, n := range []string{"pl_announce-eth0", "pl_steer-purelb-eg0", "pl_pod_tag-veth1", "pl_pod_out-eth0", InboundLink, "addr_cfg"} {
		assert.True(t, isEgressPin(spec, n), n)
	}
	assert.False(t, isEgressPin(spec, "addrguard-tcx-eth0"), "the guard's are left")
}

// TestBPFStackStores: without CAP_PERFMON (the agent has none) the verifier
// puts a speculation barrier, an lfence on x86 of about 5 ns, after every
// store to the BPF stack. No function on a per-packet path stores there
// (egress.c's header says how); only the rare paths below may. Read from
// the object, so it needs no privileges.
func TestBPFStackStores(t *testing.T) {
	rare := map[string]string{
		"uplink_ptb":     "a Packet Too Big, rate limited",
		"pod_out_ptb":    "a Packet Too Big to a pod, rate limited",
		"nat_icmp_error": "an ICMP error to an egress address",
		"tun_probe":      "a tunnel peer probe",
		"walk_ext":       "bpf_loop's context: IPv6 extension headers",
		"clamp_mss":      "bpf_loop's context: a SYN's MSS clamp",
	}
	spec, err := loadEgress()
	require.NoError(t, err)
	stores := map[string]int{}
	for name, p := range spec.Programs {
		fn, per := name, map[string]int{}
		for _, ins := range p.Instructions {
			if sym := ins.Symbol(); sym != "" {
				fn = sym
			}
			per[fn] += 0
			if ins.OpCode.Class().IsStore() && ins.Dst == asm.R10 {
				per[fn]++
			}
		}
		for f, n := range per {
			stores[f] = max(stores[f], n)
		}
	}
	require.Contains(t, stores, "pl_announce_eth", "the object's functions are listed")
	for f, n := range stores {
		if _, ok := rare[f]; ok {
			t.Logf("%s: %d stack stores (%s)", f, n, rare[f])
			continue
		}
		assert.Zero(t, n, "%s stores to the stack: a speculation barrier per store without CAP_PERFMON", f)
	}
}
