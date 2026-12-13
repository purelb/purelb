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
	"maps"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"purelb.io/internal/bpfpin"
	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

var (
	reasonPacketsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "datapath_packets_total"),
		"Packets the egress programs handled, by reason, action (pass or drop) and family.",
		[]string{"reason", "action", "family"}, nil)
	packetsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "packets_total"),
		"Packets of an egress address on this node, by direction (out, return) and role (pod_node, announcer), for the roles the node has: pod_node, every packet of its pods using the address; announcer, while it announces the address, only tunnel transit for pods on other nodes. Addresses of Redacted groups are left out.",
		[]string{"ip", "direction", "role"}, nil)
	bytesDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "bytes_total"),
		"Bytes of an egress address on this node, by direction (out, return) and role (pod_node, announcer), for the roles the node has: pod_node, every packet of its pods using the address; announcer, while it announces the address, only tunnel transit for pods on other nodes. Addresses of Redacted groups are left out.",
		[]string{"ip", "direction", "role"}, nil)
	hardeningDropsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "hardening_drops_total"),
		"Packets the host hardening chains dropped, by chain: announce_in (a new connection to an egress address, or from the tunnel), out_src (the host sourcing an egress address), tun_fwd (a forwarded packet to a node's tunnel port), tun_out (a host process or hostNetwork pod sending to a node's tunnel port), tun_in (a non-node to this node's tunnel port).",
		[]string{"chain", "family"}, nil)
	peersDownDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "tunnel_peers_down"),
		"Tunnel peers not answering this node's probes. kubectl purelb egress dump names them.",
		nil, nil)
	peerUnreachableDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "tunnel_peer_unreachable"),
		"1 for each tunnel peer (node) not answering this node's probes in a family (ipv4, ipv6); no series for a peer that answers.",
		[]string{"peer", "family"}, nil)
	orphanPinsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "orphan_pins"),
		"Objects still pinned on this node after egress was turned off and its datapath removed.",
		nil, nil)
)

// trafficLabels names each datapath.Traffic kind's direction and role.
var trafficLabels = [datapath.TrafficKinds][2]string{
	datapath.TrafficOutPod:          {"out", "pod_node"},
	datapath.TrafficReturnPod:       {"return", "pod_node"},
	datapath.TrafficOutAnnouncer:    {"out", "announcer"},
	datapath.TrafficReturnAnnouncer: {"return", "announcer"},
}

// trafficPod is whether a Traffic kind is the pod_node role's.
var trafficPod = [datapath.TrafficKinds]bool{datapath.TrafficOutPod: true, datapath.TrafficReturnPod: true}

// roles are the roles a node has for an egress address.
type roles struct{ pod, announcer bool }

func (r roles) has(kind int) bool {
	if trafficPod[kind] {
		return r.pod
	}
	return r.announcer
}

// peerDown is a tunnel peer not answering in a family.
type peerDown struct{ node, family string }

// slotOut is a slot's out_pod counter as last read, with its address.
type slotOut struct {
	addr  netip.Addr
	count [2]uint64 // packets, bytes
}

// dpMetrics is what the datapath goroutine last read for the metrics:
// scrapes never touch the maps, which that goroutine may close. traffic
// has the addresses this node has a role for, roles which.
type dpMetrics struct {
	reasons   map[string][2]uint64
	hardening map[string][2]uint64
	traffic   map[netip.Addr]datapath.Traffic
	roles     map[netip.Addr]roles
	peersDown []peerDown
}

var (
	currentDPMetrics atomic.Pointer[dpMetrics]
	// egressIdle: egress is off and teardown has run, so anything pinned is
	// left over. False until then: pins are normal while an agent starts.
	egressIdle atomic.Bool
)

func init() {
	prometheus.MustRegister(dpCollector{})
}

type dpCollector struct{}

func (dpCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- reasonPacketsDesc
	ch <- hardeningDropsDesc
	ch <- packetsDesc
	ch <- bytesDesc
	ch <- peersDownDesc
	ch <- peerUnreachableDesc
	ch <- orphanPinsDesc
}

func (dpCollector) Collect(ch chan<- prometheus.Metric) {
	if egressIdle.Load() {
		ch <- prometheus.MustNewConstMetric(orphanPinsDesc, prometheus.GaugeValue, float64(datapath.PinnedCount(bpfpin.Dir)))
	}
	m := currentDPMetrics.Load()
	if m == nil {
		return
	}
	for _, p := range m.peersDown {
		ch <- prometheus.MustNewConstMetric(peerUnreachableDesc, prometheus.GaugeValue, 1, p.node, p.family)
	}
	ch <- prometheus.MustNewConstMetric(peersDownDesc, prometheus.GaugeValue, float64(len(m.peersDown)))
	for reason, c := range m.reasons {
		action := datapath.ReasonAction(reason)
		ch <- prometheus.MustNewConstMetric(reasonPacketsDesc, prometheus.CounterValue, float64(c[0]), reason, action, "ipv4")
		ch <- prometheus.MustNewConstMetric(reasonPacketsDesc, prometheus.CounterValue, float64(c[1]), reason, action, "ipv6")
	}
	for chain, c := range m.hardening {
		ch <- prometheus.MustNewConstMetric(hardeningDropsDesc, prometheus.CounterValue, float64(c[0]), chain, "ipv4")
		ch <- prometheus.MustNewConstMetric(hardeningDropsDesc, prometheus.CounterValue, float64(c[1]), chain, "ipv6")
	}
	for addr, t := range m.traffic {
		for kind, l := range trafficLabels {
			if !m.roles[addr].has(kind) {
				continue
			}
			ch <- prometheus.MustNewConstMetric(packetsDesc, prometheus.CounterValue, float64(t.Packets[kind]), addr.String(), l[0], l[1])
			ch <- prometheus.MustNewConstMetric(bytesDesc, prometheus.CounterValue, float64(t.Bytes[kind]), addr.String(), l[0], l[1])
		}
	}
}

// publishMetrics reads the maps for the next scrapes, hold being what the
// node holds as last applied. A read that fails keeps the last values.
// Datapath goroutine only.
func (a *Agent) publishMetrics(st *dpState, hold holdings) {
	if st.objs == nil {
		currentDPMetrics.Store(nil)
		return
	}
	reasons, err := st.objs.Counts()
	if err != nil {
		logging.Debug(a.logger, "op", "egressMetrics", "node", a.node, "error", err, "msg", "reading the reason counters")
		return
	}
	bpf, err := st.objs.TrafficCounts()
	if err != nil {
		logging.Debug(a.logger, "op", "egressMetrics", "node", a.node, "error", err, "msg", "reading the traffic counters")
		return
	}
	var hardening map[string][2]uint64
	if st.nft != nil { // no table written yet
		if hardening, err = datapath.HardeningDrops(st.nft); err != nil {
			a.dropNft(st)
			logging.Debug(a.logger, "op", "egressMetrics", "node", a.node, "error", err, "msg", "reading the hardening counters")
			return
		}
	}
	// The table's slots count their pods' packets in the netfilter stage.
	slots := map[uint8]netip.Addr{}
	var out map[uint8][2]uint64
	if st.table != nil && st.table.Pods != nil {
		for id, slot := range st.table.Pods.Slots {
			slots[id] = slot.Addr
		}
		if out, err = datapath.SlotOut(st.nft, slices.Collect(maps.Keys(slots))); err != nil {
			logging.Debug(a.logger, "op", "egressMetrics", "node", a.node, "error", err, "msg", "reading the slot counters")
			return
		}
	}
	countTraffic(st, bpf, slots, out)

	// The roles: pod_node for the addresses of the slots this node's pods
	// use, in either stage; announcer for those it holds.
	have := map[netip.Addr]roles{}
	for _, addr := range slots {
		have[addr] = roles{pod: true}
	}
	if st.ebpfStage != nil {
		for _, slot := range st.ebpfStage.Slots {
			have[slot.Addr] = roles{pod: true}
		}
	}
	for addr, e := range hold.addrs {
		if e != nil && e.Held {
			r := have[addr]
			r.announcer = true
			have[addr] = r
		}
	}
	traffic := map[netip.Addr]datapath.Traffic{}
	for addr := range have {
		if hold.redacted[addr] {
			delete(have, addr)
			continue
		}
		traffic[addr] = st.traffic[addr]
	}
	currentDPMetrics.Store(&dpMetrics{reasons: reasons, hardening: hardening, traffic: traffic, roles: have,
		peersDown: a.peersDown(st)})
}

// metricsInterval is how often the metrics are published between full
// applies, which publish too: a value is at most this old.
const metricsInterval = 15 * time.Second

// publishDue publishes the metrics if the metrics tick asked, with what the
// node held at the last full apply. Datapath goroutine only.
func (a *Agent) publishDue(st *dpState) {
	if st.applied != nil && a.metricsDue.Swap(false) {
		a.publishMetrics(st, st.applied.hold)
	}
}

// countTraffic adds to st.traffic what each counter gained since its last
// read: bpf, the programs' per address, and out, the table's out_pod per
// slot (slots their addresses). A counter lower than at its last read, or
// a slot now another address's, started again: all it has is new. An
// address no counter has any more is forgotten. Datapath goroutine only.
func countTraffic(st *dpState, bpf map[netip.Addr]datapath.Traffic, slots map[uint8]netip.Addr, out map[uint8][2]uint64) {
	if st.traffic == nil {
		st.traffic = map[netip.Addr]datapath.Traffic{}
	}
	gained := func(now, was uint64) uint64 {
		if now < was {
			return now
		}
		return now - was
	}
	for addr, t := range bpf {
		was, sum := st.trafficBPF[addr], st.traffic[addr]
		for k := range datapath.TrafficKinds {
			sum.Packets[k] += gained(t.Packets[k], was.Packets[k])
			sum.Bytes[k] += gained(t.Bytes[k], was.Bytes[k])
		}
		st.traffic[addr] = sum
	}
	reads := map[uint8]slotOut{}
	for id, c := range out {
		addr := slots[id]
		was := st.trafficSlots[id]
		if was.addr != addr {
			was = slotOut{}
		}
		sum := st.traffic[addr]
		sum.Packets[datapath.TrafficOutPod] += gained(c[0], was.count[0])
		sum.Bytes[datapath.TrafficOutPod] += gained(c[1], was.count[1])
		st.traffic[addr] = sum
		reads[id] = slotOut{addr: addr, count: c}
	}
	st.trafficBPF, st.trafficSlots = bpf, reads
	inSlot := map[netip.Addr]bool{}
	for _, addr := range slots {
		inSlot[addr] = true
	}
	for addr := range st.traffic {
		if _, ok := bpf[addr]; !ok && !inSlot[addr] {
			delete(st.traffic, addr)
		}
	}
}

// peersDown are the tunnel peers not answering this node's probes, by node
// and family. Datapath goroutine only.
func (a *Agent) peersDown(st *dpState) []peerDown {
	p := a.probing.Load()
	if p == nil {
		return nil
	}
	var out []peerDown
	for addr := range a.lostPeers(st) {
		fam := "ipv4"
		if addr.Is6() {
			fam = "ipv6"
		}
		out = append(out, peerDown{node: (*p)[addr].node, family: fam})
	}
	return out
}

// groupRedacted reports whether g hides nodes, slices and per-address metrics.
func groupRedacted(g *purelbv2.ServiceGroup) bool {
	return g != nil && g.Spec.Egress != nil && g.Spec.Egress.Tenancy != nil && g.Spec.Egress.Tenancy.StatusDetail == "Redacted"
}
