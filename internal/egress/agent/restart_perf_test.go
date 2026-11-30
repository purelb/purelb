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
	"flag"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"purelb.io/internal/egress"
	"purelb.io/internal/egress/datapath"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

var egressPerf = flag.Bool("egress-perf", false, "run the restart convergence test (VM only: hack/bpf-vm/stage-perf.sh gate)")

// The restart budget (Verification 4, spike 10): at most 2 s from synced
// informers to a converged datapath, at the largest scale.
const restartBudget = 2 * time.Second

// TestPerfRestartConvergence runs the agent's restart at the largest scale
// the datapath takes: the node's whole mark budget in use (120 slots and 7
// pod-sets), 4,096 pods, each in its own network namespace behind its own
// veth, every slice entry the map holds (4,364 held addresses of 15 slices,
// and the pod node's own slice of 60 it doesn't hold), and 500 nodes. Timed:
// the first apply on a node with nothing of egress (a reboot), the same apply
// again (the 30 s reconcile), and a new agent over the pins an exiting one
// left, from planning on its synced caches to its first apply converged. The
// budget is the restart's; the others are reported.
func TestPerfRestartConvergence(t *testing.T) {
	if !*egressPerf {
		t.Skip("run in a VM by hack/bpf-vm/stage-perf.sh gate")
	}
	dir := sandbox(t)
	eth0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.ParseIP("10.0.0.254")}))
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.ParseIP("fd00::fe")}))

	const (
		nPods, nSets, nPolicies = 4096, 7, 120
		nHeld, slicesPer        = 4364, 15
		nNodes                  = 500
	)
	// The pods.
	start := time.Now()
	var pods []*corev1.Pod
	for i := range nPods {
		v4 := netip.AddrFrom4([4]byte{10, 244, byte((i + 1) >> 8), byte(i + 1)})
		v6 := netip.AddrFrom16([16]byte{0xfd, 0x44, 14: byte((i + 1) >> 8), 15: byte(i + 1)})
		podNetnsNamed(t, fmt.Sprintf("pl-gate-%d", i), fmt.Sprintf("vp%d", i), v4, v6)
		pods = append(pods, pnPod("ns", fmt.Sprintf("p%d", i), map[string]string{"app": fmt.Sprint("g", i%nSets)},
			v4.String(), v6.String()))
	}
	t.Logf("GATEDATA restart setup: %d pod namespaces in %v", nPods, time.Since(start).Round(time.Millisecond))

	// The nodes; node-0 is this one.
	w := dpWant{self: "node-a", nodes: []dpNode{node("node-a", "10.0.0.1", "fd00::1")}, podsKnown: true, specGen: 1}
	nodeName := func(i int) string { return fmt.Sprintf("node-%d", i) }
	for i := 1; i < nNodes; i++ {
		w.nodes = append(w.nodes, dpNode{name: nodeName(i), v4: netip.AddrFrom4([4]byte{10, 1, byte(i >> 8), byte(i)}),
			v6: netip.AddrFrom16([16]byte{0xfd, 0x01, 14: byte(i >> 8), 15: byte(i)})})
	}
	w.cluster = []netip.Prefix{netip.MustParsePrefix("10.96.0.0/12"), netip.MustParsePrefix("10.244.0.0/16"),
		netip.MustParsePrefix("fd44::/16"), netip.MustParsePrefix("fd05::/112")}

	// The addresses, alternately IPv4 and IPv6. Half the policies' are
	// held here (direct), half by another node (through the tunnel), in
	// both families.
	addr := func(i int) netip.Addr {
		if i%2 == 0 {
			return netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)})
		}
		return netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 14: byte(i >> 8), 15: byte(i)})
	}
	w.hold.addrs = map[netip.Addr]*datapath.AddressEntries{}
	slicesN := 0
	for i := range nHeld + nPolicies/2 {
		e := &datapath.AddressEntries{Slices: map[uint16]uint64{}, Reserved: map[datapath.PortKey]uint64{},
			Services: map[datapath.PortKey]bool{}}
		if i < nPolicies && (i/2)%2 == 1 {
			// Not held: the pod node's own slice only.
			e.Address = datapath.Address{SliceSize: 4096, Base: 1024}
			e.Slices[5] = datapath.NodeID("node-a")
		} else {
			e.Address = datapath.Address{Held: true, SliceSize: 4096, Base: 1024, Table: 254}
			for s := range slicesPer {
				e.Slices[uint16(1+s)] = datapath.NodeID(nodeName((i*slicesPer + s) % nNodes))
			}
		}
		slicesN += len(e.Slices)
		w.hold.addrs[addr(i)] = e
	}
	held := func(a netip.Addr) bool { return w.hold.addrs[a].Held }

	// The policies, each selecting one pod group, each with one Active
	// slice here.
	in := pnInput{pods: pods, owners: map[string]egress.PolicyRef{}, generation: 1}
	for i := range nPolicies {
		p := &pnPolicy{ref: egress.PolicyRef{Kind: egress.KindEgress, Namespace: "ns", Name: fmt.Sprint("e", i)},
			rank: egress.Rank{Priority: int32(i), UID: fmt.Sprint("e", i)},
			pods: labels.SelectorFromSet(labels.Set{"app": fmt.Sprint("g", i%nSets)}), addrs: []netip.Addr{addr(i)}}
		in.policies = append(in.policies, p)
		ep := "e-" + p.ref.Name
		in.owners[ep] = p.ref
		in.spec.Slices = append(in.spec.Slices, purelbv2.EgressNodeSlice{Endpoints: ep, Address: addr(i).String(),
			Index: 5, State: "Active", SliceSize: 4096})
	}

	plan := func(prev *podNode) (*podNode, time.Duration) {
		s := time.Now()
		pn := planPodNode(in, prev)
		w.pods, w.stage = dpPods(pn), stagePlan(pn, in, 0, false)
		d := time.Since(s)
		w.steer = map[uint8]dpSteer{}
		for id, sl := range w.stage.Slots {
			st := dpSteer{addr: sl.Addr, routed: true, mtu: 1500}
			if !held(sl.Addr) {
				st.holders = []string{nodeName(int(id)%(nNodes-1) + 1)}
			} else {
				st.holders = []string{"node-a"}
			}
			w.steer[id] = st
		}
		return pn, d
	}
	pn, planCold := plan(nil)
	require.Empty(t, pn.short, "the whole budget, nothing short")
	require.Equal(t, slotBudget, pn.used(), "every mark value in use")
	require.Len(t, w.stage.Slots, nPolicies)
	t.Logf("GATEDATA restart scale: %d pods, %d slots, %d pod-sets, %d addresses, %d slice entries, %d nodes",
		len(w.pods), len(w.stage.Slots), len(pn.sets), len(w.hold.addrs), slicesN, len(w.nodes))

	timed := func(a *Agent) time.Duration {
		s := time.Now()
		apply(t, a, w)
		return time.Since(s)
	}
	a := newNetnsAgent(dir)
	cold := timed(a)
	steady := timed(a)
	devs, err := a.dp.objs.RecoverPodDevs()
	require.NoError(t, err)
	require.Len(t, devs, nPods, "every pod's device has its entry")
	got, err := a.dp.objs.RecoverAddresses()
	require.NoError(t, err)
	require.Len(t, got, len(w.hold.addrs))
	t.Logf("GATEDATA restart plan %v, first apply %v, unchanged apply %v", planCold, cold, steady)
	gateLog(t, "restart_first_apply", cold)
	gateLog(t, "restart_unchanged_apply", steady)

	// The agent exits; the next one recovers the ids from the pins and the
	// table, plans from its caches and applies.
	closeAgent(a)
	b := newNetnsAgent(dir)
	defer closeAgent(b)
	s := time.Now()
	b.restoreStage()
	prev := seedPodSets(in, recoveredPodSets(dir))
	recovered, err := tableSlots()
	require.NoError(t, err)
	seedSlots(prev, in, recovered)
	pn2, _ := plan(prev)
	planned := time.Since(s)
	apply(t, b, w)
	restart := time.Since(s)
	assert.Equal(t, pn.slotIDs, pn2.slotIDs, "the restart keeps every slot id")
	assert.Equal(t, pn.setIDs, pn2.setIDs, "and every pod-set id")
	t.Logf("GATEDATA restart: recovered and planned in %v, converged in %v", planned, restart)
	gateLog(t, "restart_convergence", restart)
	assert.LessOrEqual(t, restart, restartBudget, "restart convergence at the largest scale")
}

func gateLog(t *testing.T, key string, d time.Duration) {
	t.Helper()
	t.Logf("GATE %s %.4g ms", key, float64(d.Microseconds())/1000)
}

// podNetnsNamed is a pod: a veth named vethName here, its peer eth0 in a new
// network namespace that a bind mount keeps (4,096 open namespaces would
// pass the descriptor limit), with v4 and v6.
func podNetnsNamed(t *testing.T, name, vethName string, v4, v6 netip.Addr) {
	t.Helper()
	here, err := netns.Get()
	require.NoError(t, err)
	defer here.Close()
	pod, err := netns.NewNamed(name)
	require.NoError(t, err)
	require.NoError(t, netns.Set(here))
	defer pod.Close()
	t.Cleanup(func() { _ = netns.DeleteNamed(name) })
	require.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: vethName}, PeerName: "eth0",
		PeerNamespace: netlink.NsFd(pod)}))
	h, err := netlink.NewHandleAt(pod, unix.NETLINK_ROUTE)
	require.NoError(t, err)
	defer h.Close()
	peer, err := h.LinkByName("eth0")
	require.NoError(t, err)
	for _, ip := range []netip.Addr{v4, v6} {
		require.NoError(t, h.AddrAdd(peer, &netlink.Addr{IPNet: &net.IPNet{IP: ip.AsSlice(), Mask: net.CIDRMask(ip.BitLen(), ip.BitLen())},
			Flags: unix.IFA_F_NODAD}))
	}
	require.NoError(t, h.LinkSetUp(peer))
	host, err := netlink.LinkByName(vethName)
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(host))
}
