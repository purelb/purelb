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
	"github.com/go-kit/log"
	"net/netip"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"purelb.io/internal/egress/datapath"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

func TestDPCollector(t *testing.T) {
	t.Cleanup(func() { currentDPMetrics.Store(nil) })
	currentDPMetrics.Store(nil)
	assert.Zero(t, testutil.CollectAndCount(dpCollector{}), "nothing before the datapath reports")

	var tr datapath.Traffic
	tr.Packets[datapath.TrafficOutPod], tr.Bytes[datapath.TrafficOutPod] = 3, 300
	tr.Packets[datapath.TrafficReturnAnnouncer], tr.Bytes[datapath.TrafficReturnAnnouncer] = 2, 200
	both, pod := netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.5")
	currentDPMetrics.Store(&dpMetrics{
		reasons:   map[string][2]uint64{"forged_tunnel": {5, 6}, "transit": {7, 0}},
		traffic:   map[netip.Addr]datapath.Traffic{both: tr, pod: tr},
		roles:     map[netip.Addr]roles{both: {pod: true, announcer: true}, pod: {pod: true}},
		peersDown: []peerDown{{"n2", "ipv4"}, {"n2", "ipv6"}},
	})
	require.NoError(t, testutil.CollectAndCompare(dpCollector{}, strings.NewReader(`
# HELP purelb_egress_tunnel_peers_down Tunnel peers not answering this node's probes. kubectl purelb egress dump names them.
# TYPE purelb_egress_tunnel_peers_down gauge
purelb_egress_tunnel_peers_down 2
# HELP purelb_egress_tunnel_peer_unreachable 1 for each tunnel peer (node) not answering this node's probes in a family (ipv4, ipv6); no series for a peer that answers.
# TYPE purelb_egress_tunnel_peer_unreachable gauge
purelb_egress_tunnel_peer_unreachable{family="ipv4",peer="n2"} 1
purelb_egress_tunnel_peer_unreachable{family="ipv6",peer="n2"} 1
`), "purelb_egress_tunnel_peers_down", "purelb_egress_tunnel_peer_unreachable"))
	require.NoError(t, testutil.CollectAndCompare(dpCollector{}, strings.NewReader(`
# HELP purelb_egress_datapath_packets_total Packets the egress programs handled, by reason, action (pass or drop) and family.
# TYPE purelb_egress_datapath_packets_total counter
purelb_egress_datapath_packets_total{action="drop",family="ipv4",reason="forged_tunnel"} 5
purelb_egress_datapath_packets_total{action="drop",family="ipv6",reason="forged_tunnel"} 6
purelb_egress_datapath_packets_total{action="pass",family="ipv4",reason="transit"} 7
purelb_egress_datapath_packets_total{action="pass",family="ipv6",reason="transit"} 0
`), "purelb_egress_datapath_packets_total"))
	// Only the roles the node has: an address its pods use but it doesn't
	// announce has no announcer series.
	require.NoError(t, testutil.CollectAndCompare(dpCollector{}, strings.NewReader(`
# HELP purelb_egress_packets_total Packets of an egress address on this node, by direction (out, return) and role (pod_node, announcer), for the roles the node has: pod_node, every packet of its pods using the address; announcer, while it announces the address, only tunnel transit for pods on other nodes. Addresses of Redacted groups are left out.
# TYPE purelb_egress_packets_total counter
purelb_egress_packets_total{direction="out",ip="192.0.2.5",role="pod_node"} 3
purelb_egress_packets_total{direction="return",ip="192.0.2.5",role="pod_node"} 0
purelb_egress_packets_total{direction="out",ip="2001:db8::1",role="announcer"} 0
purelb_egress_packets_total{direction="out",ip="2001:db8::1",role="pod_node"} 3
purelb_egress_packets_total{direction="return",ip="2001:db8::1",role="announcer"} 2
purelb_egress_packets_total{direction="return",ip="2001:db8::1",role="pod_node"} 0
`), "purelb_egress_packets_total"))
}

// The traffic counted never goes back: not when a slot's counter starts
// again, a slot moves to another id, or the programs' counter is lower;
// the table's out_pod adds to the programs' counts. An address no counter
// has is forgotten. Both families.
func TestCountTraffic(t *testing.T) {
	a4, a6 := netip.MustParseAddr("192.0.2.5"), netip.MustParseAddr("2001:db8::5")
	bpf := func(out, ret uint64) map[netip.Addr]datapath.Traffic {
		var tr datapath.Traffic
		tr.Packets[datapath.TrafficOutPod], tr.Packets[datapath.TrafficReturnPod] = out, ret
		tr.Bytes[datapath.TrafficOutPod], tr.Bytes[datapath.TrafficReturnPod] = out*100, ret*100
		return map[netip.Addr]datapath.Traffic{a4: tr, a6: tr}
	}
	out := func(addr netip.Addr, st *dpState) [2]uint64 {
		return [2]uint64{st.traffic[addr].Packets[datapath.TrafficOutPod], st.traffic[addr].Bytes[datapath.TrafficOutPod]}
	}
	ret := func(addr netip.Addr, st *dpState) uint64 { return st.traffic[addr].Packets[datapath.TrafficReturnPod] }
	st := &dpState{}
	slots := map[uint8]netip.Addr{1: a4, 2: a6}

	countTraffic(st, bpf(5, 1), slots, map[uint8][2]uint64{1: {10, 1000}, 2: {20, 2000}})
	assert.Equal(t, [2]uint64{15, 1500}, out(a4, st), "programs' and table's")
	assert.Equal(t, [2]uint64{25, 2500}, out(a6, st))

	countTraffic(st, bpf(6, 2), slots, map[uint8][2]uint64{1: {12, 1200}, 2: {3, 300}})
	assert.Equal(t, [2]uint64{18, 1800}, out(a4, st), "+1 +2")
	assert.Equal(t, [2]uint64{29, 2900}, out(a6, st), "a6's counter started again: +1 +3")
	assert.EqualValues(t, 2, ret(a4, st))

	// a4's pods move to slot 3; slot 1 is a6's now.
	slots = map[uint8]netip.Addr{1: a6, 3: a4}
	// Slot 1's count is above what a4 had there: only the address says
	// it is new.
	countTraffic(st, bpf(6, 2), slots, map[uint8][2]uint64{1: {14, 1400}, 3: {2, 200}})
	assert.Equal(t, [2]uint64{20, 2000}, out(a4, st), "slot 3 new: +2")
	assert.Equal(t, [2]uint64{43, 4300}, out(a6, st), "slot 1 now a6's: all new, +14")

	countTraffic(st, bpf(1, 1), slots, map[uint8][2]uint64{1: {14, 1400}, 3: {2, 200}})
	assert.Equal(t, [2]uint64{21, 2100}, out(a4, st), "the programs' counter lower: +1")
	assert.EqualValues(t, 3, ret(a4, st))
	assert.Equal(t, [2]uint64{44, 4400}, out(a6, st), "a6's programs' counter lower too: +1")

	countTraffic(st, map[netip.Addr]datapath.Traffic{}, map[uint8]netip.Addr{1: a6}, map[uint8][2]uint64{1: {14, 1400}})
	assert.NotContains(t, st.traffic, a4, "no counter has a4")
	assert.Equal(t, [2]uint64{44, 4400}, out(a6, st), "unchanged")
}

func TestGroupRedacted(t *testing.T) {
	assert.False(t, groupRedacted(nil))
	assert.False(t, groupRedacted(&purelbv2.ServiceGroup{}))
	g := &purelbv2.ServiceGroup{Spec: purelbv2.ServiceGroupSpec{Egress: &purelbv2.ServiceGroupEgressSpec{
		Tenancy: &purelbv2.EgressTenancy{StatusDetail: "Redacted"}}}}
	assert.True(t, groupRedacted(g))
}

// The metrics tick publishes once per tick, and only after a full apply:
// before one there is nothing to publish from, and the tick waits.
func TestPublishDue(t *testing.T) {
	t.Cleanup(func() { currentDPMetrics.Store(nil) })
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	old := &dpMetrics{}
	currentDPMetrics.Store(old)
	st := &dpState{}

	a.publishDue(st)
	assert.Same(t, old, currentDPMetrics.Load(), "no tick, nothing published")
	a.metricsDue.Store(true)
	a.publishDue(st)
	assert.Same(t, old, currentDPMetrics.Load(), "no apply yet")
	assert.True(t, a.metricsDue.Load(), "the tick waits for one")

	st.applied = &dpWant{}
	a.publishDue(st)
	assert.Nil(t, currentDPMetrics.Load(), "published (no programs: nothing)")
	assert.False(t, a.metricsDue.Load())
	currentDPMetrics.Store(old)
	a.publishDue(st)
	assert.Same(t, old, currentDPMetrics.Load(), "once per tick")
}
