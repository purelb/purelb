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

package allocator

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ptu "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"purelb.io/internal/egress"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
	listers "purelb.io/pkg/generated/listers/purelb/v2"
)

// events returns and clears the recorded events.
func (g *gatingFixture) events() []recorded {
	return g.r.recorder.(*recorder).take()
}

func countEvents(evs []recorded, reason string) int {
	n := 0
	for _, e := range evs {
		if e.reason == reason {
			n++
		}
	}
	return n
}

func hasEvent(evs []recorded, reason, contains string) bool {
	for _, e := range evs {
		if e.reason == reason && strings.Contains(e.message, contains) {
			return true
		}
	}
	return false
}

func condition(t *testing.T, e *purelbv2.Egress, typ string) metav1.Condition {
	t.Helper()
	c := apimeta.FindStatusCondition(e.Status.Conditions, typ)
	require.NotNil(t, c, "condition %s", typ)
	return *c
}

// The policy's status reports its selection, each address with its
// slices and capacity, and the conditions, Ready among them.
func TestStatusPublished(t *testing.T) {
	sel := map[string]string{"app": "a"}
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), liveLease("n1", t0), pod("voice", "a-1", "n1", sel), pod("voice", "a-2", "n1", sel),
		egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	ep := g.ep(t)
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: []purelbv2.EgressAnnouncing{
		{Endpoints: ep.Name, Address: ep.Spec.Address, Generation: ep.Generation}}})
	g.reconcile(t, "egress/voice/sip")
	e := g.egress(t, "voice", "sip")
	assert.Equal(t, int32(2), e.Status.SelectedPods)
	require.Len(t, e.Status.Addresses, 1)
	a := e.Status.Addresses[0]
	assert.Equal(t, "192.168.10.10", a.Address)
	assert.Empty(t, a.Slices, "per-node slices aren't in a policy's status (every agent receives it): they're in the EgressEndpoints")
	assert.Equal(t, &purelbv2.EgressCapacity{SlicesTotal: 15, Active: 1, Free: 14}, a.Capacity)
	for _, typ := range append(published, condReady) {
		assert.Equal(t, metav1.ConditionTrue, condition(t, e, typ).Status, typ)
	}
	assert.Equal(t, 1.0, ptu.ToFloat64(slicesGauge.WithLabelValues("192.168.10.10", "active")))
	assert.InDelta(t, 1.0/15, ptu.ToFloat64(sliceUtilization.WithLabelValues("192.168.10.10")), 1e-9)

	evs := g.events()
	assert.True(t, hasEvent(evs, "AddressAllocated", "192.168.10.10"), "%v", evs)
	assert.True(t, hasEvent(evs, "SliceActivated", "on n1"), "%v", evs)
	assert.True(t, hasEvent(evs, "PodSelected", "egress/voice/sip"), "%v", evs)
}

// A Redacted group's status hides nodes and slices, and its node-bearing
// events go to the EgressEndpoints in the PureLB namespace.
func TestRedacted(t *testing.T) {
	sel := map[string]string{"app": "a"}
	sg := group("default")
	sg.Spec.Egress.Tenancy = &purelbv2.EgressTenancy{StatusDetail: "Redacted"}
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{sg}, namespace("voice", nil),
		node("n1", true), pod("voice", "a-1", "n1", sel), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	g.reconcile(t, "egress/voice/sip")
	a := g.egress(t, "voice", "sip").Status.Addresses[0]
	assert.Empty(t, a.Slices)
	assert.Empty(t, a.Announcers)
	assert.NotNil(t, a.Capacity)
	evs := g.events()
	require.True(t, hasEvent(evs, "SliceActivated", "on n1"))
	for _, e := range evs {
		switch e.reason {
		case "SliceActivated":
			assert.IsType(t, &purelbv2.EgressEndpoints{}, e.obj, "node-bearing: to the EgressEndpoints")
		case "AddressAllocated":
			assert.IsType(t, &purelbv2.Egress{}, e.obj, "no node: to the Egress")
		}
	}

	// A node's report reconciles the policy (it has a slice there), whose
	// conditions then count the nodes without naming them.
	g.q.mu.Lock()
	g.q.keys = nil
	g.q.mu.Unlock()
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Conditions: []metav1.Condition{
		{Type: "DatapathCompatible", Status: metav1.ConditionFalse, Reason: "KernelTooOld"}}})
	require.True(t, g.q.has("egress/voice/sip"), "the node's report queues the policy")
	g.reconcile(t, "egress/voice/sip")
	c := condition(t, g.egress(t, "voice", "sip"), condDatapathCompatible)
	assert.Equal(t, "KernelTooOld", c.Reason)
	assert.NotContains(t, c.Message, "n1")
	assert.Contains(t, c.Message, "1 nodes")
}

// Two live nodes announcing a SingleAnnouncer address for two lease
// durations is SplitBrain.
func TestSplitBrain(t *testing.T) {
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), node("n2", true), liveLease("n1", t0), liveLease("n2", t0), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	ep := g.ep(t)
	for _, n := range []string{"n1", "n2"} {
		g.status(t, n, purelbv2.EgressNodeStateStatus{Announcing: []purelbv2.EgressAnnouncing{
			{Endpoints: ep.Name, Address: ep.Spec.Address, Generation: ep.Generation}}})
	}
	g.reconcile(t, "egress/voice/sip")
	assert.Equal(t, []string{"n1", "n2"}, g.ep(t).Status.ObservedAnnouncers)
	assert.Equal(t, metav1.ConditionTrue, condition(t, g.egress(t, "voice", "sip"), condAnnounced).Status, "not yet")

	g.clock = t0.Add(2 * 10 * time.Second)
	g.renew(t, "n1")
	g.renew(t, "n2")
	g.reconcile(t, "egress/voice/sip")
	c := condition(t, g.egress(t, "voice", "sip"), condAnnounced)
	assert.Equal(t, reasonSplitBrain, c.Reason)
	assert.True(t, hasEvent(g.events(), reasonSplitBrain, "192.168.10.10"))
}

// An address no node with a live Lease announces is NoAnnouncer, and stops
// being once one does.
func TestNoAnnouncer(t *testing.T) {
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), liveLease("n1", t0), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	g.reconcile(t, "egress/voice/sip")
	c := condition(t, g.egress(t, "voice", "sip"), condAnnounced)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, reasonNoAnnouncer, c.Reason)

	ep := g.ep(t)
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: []purelbv2.EgressAnnouncing{
		{Endpoints: ep.Name, Address: ep.Spec.Address, Generation: ep.Generation}}})
	g.reconcile(t, "egress/voice/sip")
	assert.Equal(t, metav1.ConditionTrue, condition(t, g.egress(t, "voice", "sip"), condAnnounced).Status)
}

// A slice's transition is recorded once, when the write that makes it
// succeeds: not by every reconcile that plans it again while a refused
// write backs off.
func TestSliceEventOncePerWrite(t *testing.T) {
	defer func(d time.Duration) { writeBackoffFirst = d }(writeBackoffFirst)
	writeBackoffFirst = 2 * time.Second // the reconciles below all fall in the backoff
	sel := map[string]string{"app": "a"}
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), pod("voice", "a-1", "n1", sel), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	g.events()
	var refusing atomic.Bool
	refusing.Store(true)
	var refused atomic.Int32
	g.purelb.PrependReactor("update", "egressendpoints", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !refusing.Load() {
			return false, nil, nil
		}
		refused.Add(1)
		return true, nil, errors.New("injected")
	})
	for range 3 {
		g.reconcile(t, "egress/voice/sip")
	}
	require.Equal(t, int32(1), refused.Load(), "one write refused, the others held by its backoff")
	assert.Zero(t, countEvents(g.events(), "SliceActivated"), "nothing written, nothing recorded")

	refusing.Store(false)
	time.Sleep(writeBackoffFirst)
	g.reconcile(t, "egress/voice/sip")
	require.Equal(t, map[string]string{"n1": sliceActive}, states(g.ep(t)))
	assert.Equal(t, 1, countEvents(g.events(), "SliceActivated"))
}

// A policy deleted and created again gets its released address back under
// the same EgressEndpoints name: the new object's announcers are written
// and their joins reported, whatever was written to the old one.
func TestRecreatedEndpointsAnnouncers(t *testing.T) {
	sel := map[string]string{"app": "a"}
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), liveLease("n1", t0), pod("voice", "a-1", "n1", sel), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	g.reconcile(t, "egress/voice/sip")
	ep := g.ep(t)
	ann := []purelbv2.EgressAnnouncing{{Endpoints: ep.Name, Address: ep.Spec.Address, Generation: ep.Generation}}
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: ann})
	g.reconcile(t, "egress/voice/sip")
	require.Equal(t, []string{"n1"}, g.ep(t).Status.ObservedAnnouncers)

	// Deleted: n1 announces while its slice drains, then the address is a
	// tombstone, which n1 no longer announces, and is released.
	e := g.egress(t, "voice", "sip")
	e.DeletionTimestamp = &metav1.Time{Time: t0}
	g.updateEgress(t, e)
	g.reconcile(t, "egress/voice/sip")
	ep = g.ep(t)
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: []purelbv2.EgressAnnouncing{
		{Endpoints: ep.Name, Address: ep.Spec.Address, Generation: ep.Generation}},
		Drained: []purelbv2.EgressDrained{{Endpoints: ep.Name, Index: ep.Spec.Slices[0].Index}}})
	g.reconcile(t, "egress/voice/sip")
	ep = g.ep(t)
	require.Empty(t, ep.Spec.Slices)
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: []purelbv2.EgressAnnouncing{
		{Endpoints: ep.Name, Address: ep.Spec.Address, Generation: ep.Generation}}})
	g.reconcile(t, "egress/voice/sip")
	require.Equal(t, stateQuarantined, g.ep(t).Spec.State)
	require.Equal(t, []string{"n1"}, g.ep(t).Status.ObservedAnnouncers)
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{})
	g.reconcile(t, "egress/voice/sip")
	require.Empty(t, g.egress(t, "voice", "sip").Finalizers)
	g.clock = t0.Add(time.Hour)
	g.renew(t, "n1")
	require.NoError(t, g.r.Sync(tombstonePrefix+ep.Name))
	g.settle(t)
	require.Empty(t, g.endpoints(t))

	require.NoError(t, g.purelb.PurelbV2().Egresses("voice").Delete(context.Background(), "sip", metav1.DeleteOptions{}))
	_, err := g.purelb.PurelbV2().Egresses("voice").Create(context.Background(), egressObj("voice", "sip", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	g.events()
	g.reconcile(t, "egress/voice/sip")
	g.reconcile(t, "egress/voice/sip")
	again := g.ep(t)
	require.Equal(t, ep.Name, again.Name, "the same address, so the same name")
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: []purelbv2.EgressAnnouncing{
		{Endpoints: again.Name, Address: again.Spec.Address, Generation: again.Generation}}})
	g.reconcile(t, "egress/voice/sip")
	assert.Equal(t, []string{"n1"}, g.ep(t).Status.ObservedAnnouncers)
	assert.True(t, hasEvent(g.events(), "AnnouncerJoined", "announced by n1"))
}

// What the nodes report reaches the policy (§4.8): a holder's address
// fault, a node condition of a holder or pod node, tunnels in different
// modes; UnderlayEncrypted and CNIEgressPolicy are warnings Ready ignores.
func TestNodeReports(t *testing.T) {
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), node("n2", true), liveLease("n1", t0), liveLease("n2", t0), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	ep := g.ep(t)
	addr := ep.Spec.Address
	ann := []purelbv2.EgressAnnouncing{{Endpoints: ep.Name, Address: addr, Generation: ep.Generation}}
	cap3 := &purelbv2.EgressCapability{EgressCapable: true, TunnelEncapsulation: "L3"}
	ok := func(typ string) metav1.Condition {
		return metav1.Condition{Type: typ, Status: metav1.ConditionTrue, Reason: typ}
	}
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: ann, Capability: cap3,
		Conditions: []metav1.Condition{ok("DatapathReady"), ok("DatapathCompatible"), ok("UnderlayEncrypted")}})
	g.reconcile(t, "egress/voice/sip")
	e := g.egress(t, "voice", "sip")
	for _, typ := range []string{condDatapathCompatible, condGuarded, condAddressUnique, condUnderlay, condCNIEgressPolicy} {
		assert.Equal(t, metav1.ConditionTrue, condition(t, e, typ).Status, typ)
	}
	assert.Equal(t, metav1.ConditionTrue, condition(t, e, condReady).Status)

	// Warnings: True Ready all the same.
	g.r.cniEgress.Store(&[]string{"ciliumegressgatewaypolicies.cilium.io"})
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: ann, Capability: cap3,
		Conditions: []metav1.Condition{{Type: "UnderlayEncrypted", Status: metav1.ConditionFalse, Reason: "UnderlayUnencrypted"}}})
	g.reconcile(t, "egress/voice/sip")
	e = g.egress(t, "voice", "sip")
	assert.Equal(t, "UnderlayUnencrypted", condition(t, e, condUnderlay).Reason)
	assert.Equal(t, "CNIEgressPolicy", condition(t, e, condCNIEgressPolicy).Reason)
	assert.Equal(t, metav1.ConditionTrue, condition(t, e, condReady).Status, "warnings only")
	assert.True(t, hasEvent(g.events(), "CNIEgressPolicy", "cilium.io"))
	g.reconcile(t, "egress/voice/sip")
	assert.False(t, hasEvent(g.events(), "CNIEgressPolicy", ""), "the event once, when it turns False")
	g.r.cniEgress.Store(&[]string{})

	// A holder's faults and a node condition; another holder in L2.
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: ann, Capability: cap3,
		AddressFaults: []purelbv2.EgressAddressFault{{Address: addr, Reason: "DADFailed"}},
		Conditions: []metav1.Condition{{Type: "DatapathCompatible", Status: metav1.ConditionFalse, Reason: "KernelTooOld"},
			{Type: "ForwardPath", Status: metav1.ConditionFalse, Reason: "TunnelPortBlocked"}}})
	g.status(t, "n2", purelbv2.EgressNodeStateStatus{Capability: &purelbv2.EgressCapability{TunnelEncapsulation: "L2"},
		AddressFaults: []purelbv2.EgressAddressFault{{Address: addr, Reason: "GuardMapFull"}},
		Conditions:    []metav1.Condition{{Type: "DatapathReady", Status: metav1.ConditionFalse, Reason: "NoGateway"}}})
	g.reconcile(t, "egress/voice/sip")
	e = g.egress(t, "voice", "sip")
	assert.Equal(t, "DADFailed", condition(t, e, condAnnounced).Reason)
	assert.Equal(t, "DADFailed", condition(t, e, condAddressUnique).Reason)
	assert.Equal(t, addr+": nodes n1", condition(t, e, condAddressUnique).Message)
	assert.Equal(t, "GuardMapFull", condition(t, e, condGuarded).Reason)
	assert.Equal(t, "NoGateway", condition(t, e, condDatapathReady).Reason, "n2 reports a fault: a holder")
	dc := condition(t, e, condDatapathCompatible)
	assert.Equal(t, metav1.ConditionFalse, dc.Status)
	assert.Equal(t, "KernelTooOld", dc.Reason, "one reason shown, the first in order")
	assert.Equal(t, metav1.ConditionFalse, condition(t, e, condReady).Status)

	// The reasons the first one hides, one at a time.
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: ann, Capability: cap3,
		Conditions: []metav1.Condition{{Type: "ForwardPath", Status: metav1.ConditionFalse, Reason: "TunnelPortBlocked"}}})
	g.status(t, "n2", purelbv2.EgressNodeStateStatus{Announcing: ann, Capability: cap3})
	g.reconcile(t, "egress/voice/sip")
	assert.Equal(t, "TunnelPortBlocked", condition(t, g.egress(t, "voice", "sip"), condDatapathCompatible).Reason)
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Announcing: ann, Capability: cap3})
	g.status(t, "n2", purelbv2.EgressNodeStateStatus{Announcing: ann, Capability: &purelbv2.EgressCapability{TunnelEncapsulation: "L2"}})
	g.reconcile(t, "egress/voice/sip")
	assert.Equal(t, "TunnelModeMismatch", condition(t, g.egress(t, "voice", "sip"), condDatapathCompatible).Reason)
}

// A pod node out of slots fails its policies' DatapathReady, though it
// holds no address.
func TestPodNodeSlotsRollUp(t *testing.T) {
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), pod("voice", "a-1", "n1", map[string]string{"app": "a"}), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	require.Equal(t, map[string]string{"n1": slicePending}, states(g.ep(t)))
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Capability: &purelbv2.EgressCapability{EgressCapable: true},
		Conditions: []metav1.Condition{{Type: "DatapathReady", Status: metav1.ConditionFalse, Reason: reasonSlotsExhausted}}})
	g.reconcile(t, "egress/voice/sip")
	c := condition(t, g.egress(t, "voice", "sip"), condDatapathReady)
	assert.Equal(t, reasonSlotsExhausted, c.Reason)
	assert.Contains(t, c.Message, "nodes n1")
}

// A pod node's faults with an address fail DatapathCompatible, and don't
// make it a holder: its NoGateway, a holder's problem, isn't reported.
func TestPodNodeFaultsRollUp(t *testing.T) {
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), pod("voice", "a-1", "n1", map[string]string{"app": "a"}), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	addr := g.ep(t).Spec.Address
	for _, reason := range []string{"ProtocolUnsupported", "HelpersUnsupported"} {
		g.status(t, "n1", purelbv2.EgressNodeStateStatus{Capability: &purelbv2.EgressCapability{EgressCapable: true},
			AddressFaults: []purelbv2.EgressAddressFault{{Address: addr, Reason: reason}},
			Conditions:    []metav1.Condition{{Type: "DatapathReady", Status: metav1.ConditionFalse, Reason: "NoGateway"}}})
		g.reconcile(t, "egress/voice/sip")
		e := g.egress(t, "voice", "sip")
		c := condition(t, e, condDatapathCompatible)
		assert.Equal(t, reason, c.Reason)
		assert.Equal(t, addr+": nodes n1", c.Message)
		assert.NotEqual(t, "NoGateway", condition(t, e, condDatapathReady).Reason, "n1 is a pod node, not a holder")
	}
	// A pod node's IPv6 path MTU below 1280: DatapathReady.
	g.status(t, "n1", purelbv2.EgressNodeStateStatus{Capability: &purelbv2.EgressCapability{EgressCapable: true},
		AddressFaults: []purelbv2.EgressAddressFault{{Address: addr, Reason: "PathMTUTooSmall"}}})
	g.reconcile(t, "egress/voice/sip")
	e := g.egress(t, "voice", "sip")
	assert.Equal(t, "PathMTUTooSmall", condition(t, e, condDatapathReady).Reason)
	assert.Equal(t, addr+": nodes n1", condition(t, e, condDatapathReady).Message)
}

// A higher-ranked policy taking every destination of a pod outranks the
// lower one for that pod; one taking only some destinations leaves it
// partially outranked.
func TestOutranking(t *testing.T) {
	sel := map[string]string{"app": "a"}
	narrow := func(s *purelbv2.EgressSpec) {
		s.Destinations = purelbv2.EgressDestinations{Include: []purelbv2.EgressDestination{{CIDRs: []string{"203.0.113.0/24"}}}}
	}
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), pod("voice", "a-1", "n1", sel),
		egressObj("voice", "high", func(s *purelbv2.EgressSpec) { s.Priority = 100 }),
		egressObj("voice", "low", narrow),
		egressObj("voice", "lowwide", func(s *purelbv2.EgressSpec) {
			s.Destinations.Include = append(s.Destinations.Include, purelbv2.EgressDestination{CIDRs: []string{"::/0"}})
		}))
	g.reconcile(t, "egress/voice/high")

	g.reconcile(t, "egress/voice/low")
	low := g.egress(t, "voice", "low")
	assert.Equal(t, reasonOutrankedBy, condition(t, low, condPolicyEffective).Reason)
	assert.Contains(t, condition(t, low, condPolicyEffective).Message, "egress/voice/high")
	assert.Equal(t, []purelbv2.EgressExcludedPod{{Pod: "a-1", Namespace: "voice", Reason: egress.ExcludedOutranked}}, low.Status.ExcludedPods)

	// high has no IPv6 destination: lowwide keeps the pod for ::/0.
	g.reconcile(t, "egress/voice/lowwide")
	lw := g.egress(t, "voice", "lowwide")
	assert.Equal(t, reasonPartiallyOutranked, condition(t, lw, condPolicyEffective).Reason)
	assert.Equal(t, int32(1), lw.Status.SelectedPods)

	assert.Equal(t, metav1.ConditionTrue, condition(t, g.egress(t, "voice", "high"), condPolicyEffective).Status)
}

// A lower-ranked policy taking only what a higher one excludes is fully
// effective: the excluded flows fall through to it.
func TestOutrankingFallThrough(t *testing.T) {
	sel := map[string]string{"app": "a"}
	far := []string{"203.0.113.10/32", "2001:db8:ffff::10/128"}
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("shop", nil),
		node("n1", true), pod("shop", "a-1", "n1", sel),
		egressObj("shop", "internet", func(s *purelbv2.EgressSpec) {
			s.Priority = 10
			s.Destinations = purelbv2.EgressDestinations{
				Include: []purelbv2.EgressDestination{{CIDRs: []string{"0.0.0.0/0", "::/0"}}},
				Exclude: []purelbv2.EgressDestination{{CIDRs: far}}}
		}),
		egressObj("shop", "partner", func(s *purelbv2.EgressSpec) {
			s.Destinations = purelbv2.EgressDestinations{Include: []purelbv2.EgressDestination{{CIDRs: far}}}
		}))
	g.reconcile(t, "egress/shop/internet")
	g.reconcile(t, "egress/shop/partner")

	partner := g.egress(t, "shop", "partner")
	assert.Equal(t, metav1.ConditionTrue, condition(t, partner, condPolicyEffective).Status)
	assert.Equal(t, int32(1), partner.Status.SelectedPods)
	assert.Empty(t, partner.Status.ExcludedPods)
}

// A higher-ranked policy takes flows only in the families it holds an
// address in: elsewhere nodes don't stage it, so its flows fall through.
func TestOutrankingFamilies(t *testing.T) {
	sel := map[string]string{"app": "a"}
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("shop", nil),
		node("n1", true), pod("shop", "a-1", "n1", sel),
		// The group's pool is IPv4 only: v4only holds no IPv6 address.
		egressObj("shop", "v4only", func(s *purelbv2.EgressSpec) {
			s.Priority = 10
			s.Destinations.Include = []purelbv2.EgressDestination{{CIDRs: []string{"0.0.0.0/0", "::/0"}}}
		}),
		egressObj("shop", "v6", func(s *purelbv2.EgressSpec) {
			s.Destinations.Include = []purelbv2.EgressDestination{{CIDRs: []string{"::/0"}}}
		}))
	g.reconcile(t, "egress/shop/v4only")
	g.reconcile(t, "egress/shop/v6")

	v6 := g.egress(t, "shop", "v6")
	assert.Equal(t, metav1.ConditionTrue, condition(t, v6, condPolicyEffective).Status)
	assert.Equal(t, int32(1), v6.Status.SelectedPods)
}

// Only an address entering or leaving Active changes the families a
// policy takes flows in.
func TestActiveChanged(t *testing.T) {
	ep := func(state, addr string) *purelbv2.EgressEndpoints {
		return &purelbv2.EgressEndpoints{Spec: purelbv2.EgressEndpointsSpec{State: state, Address: addr}}
	}
	assert.True(t, activeChanged(nil, ep(stateActive, "192.168.10.10")))
	assert.True(t, activeChanged(ep(stateActive, "192.168.10.10"), nil))
	assert.True(t, activeChanged(ep(stateActive, "192.168.10.10"), ep(stateQuarantined, "192.168.10.10")))
	assert.True(t, activeChanged(ep(stateActive, "192.168.10.10"), ep(stateActive, "2001:db8::10")))
	assert.False(t, activeChanged(ep(stateActive, "192.168.10.10"), ep(stateActive, "192.168.10.10")), "a slice change")
	assert.False(t, activeChanged(nil, ep(stateQuarantined, "192.168.10.10")))
}

func TestDestinationsCover(t *testing.T) {
	d := func(cidrs ...string) purelbv2.EgressDestinations {
		return purelbv2.EgressDestinations{Include: []purelbv2.EgressDestination{{CIDRs: cidrs}}}
	}
	withPorts := func(dst purelbv2.EgressDestinations, ports ...purelbv2.EgressPortRange) purelbv2.EgressDestinations {
		dst.Include[0].Ports = ports
		return dst
	}
	assert.True(t, destinationsCover(d("0.0.0.0/0"), d("10.0.0.0/8")))
	assert.False(t, destinationsCover(d("10.0.0.0/8"), d("0.0.0.0/0")))
	assert.False(t, destinationsCover(d("0.0.0.0/0"), d("::/0")), "families don't cover each other")
	hi := d("0.0.0.0/0")
	hi.Exclude = d("10.0.0.0/8").Include
	assert.False(t, destinationsCover(hi, d("10.1.0.0/16")), "an exclude hands flows back")
	assert.True(t, destinationsCover(hi, d("192.0.2.0/24")), "an exclude lo never reaches")
	lo := d("10.0.0.0/8")
	lo.Exclude = d("10.1.0.0/16").Include
	hi.Exclude = d("10.1.0.0/16").Include
	assert.True(t, destinationsCover(hi, lo), "hi excludes only what lo excludes too")
	assert.True(t, destinationsCover(withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 1, EndPort: ptr(int32(1024))}),
		withPorts(d("10.0.0.0/8"), purelbv2.EgressPortRange{Port: 443})))
	assert.False(t, destinationsCover(withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 443}), d("10.0.0.0/8")),
		"some ports don't cover every port")
	assert.False(t, destinationsCover(withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Protocol: "UDP", Port: 443}),
		withPorts(d("10.0.0.0/8"), purelbv2.EgressPortRange{Port: 443})), "TCP isn't UDP")

	assert.True(t, destinationsOverlap(d("10.0.0.0/8"), d("10.1.0.0/16")))
	assert.False(t, destinationsOverlap(d("10.0.0.0/8"), d("192.0.2.0/24")))
	assert.False(t, destinationsOverlap(d("0.0.0.0/0"), d("::/0")), "families never meet")

	// Everything but TCP 8081 at the far end, and a policy for just that port.
	all := d("0.0.0.0/0", "::/0")
	all.Exclude = withPorts(d("203.0.113.10/32", "2001:db8:ffff::10/128"), purelbv2.EgressPortRange{Port: 8081}).Include
	assert.False(t, destinationsOverlap(all, withPorts(d("203.0.113.10/32"), purelbv2.EgressPortRange{Port: 8081})))
	assert.False(t, destinationsOverlap(all, withPorts(d("2001:db8:ffff::10/128"), purelbv2.EgressPortRange{Port: 8081})))
	assert.True(t, destinationsOverlap(all, withPorts(d("203.0.113.10/32"), purelbv2.EgressPortRange{Protocol: "UDP", Port: 8081})),
		"the exclude is TCP only")
	assert.True(t, destinationsOverlap(all, d("203.0.113.10/32")), "other ports and protocols are shared")
	assert.False(t, destinationsCover(all, d("203.0.113.10/32")))

	// The internet but the far end, and a policy for just the far end.
	internet := d("0.0.0.0/0", "::/0")
	internet.Exclude = d("203.0.113.10/32", "2001:db8:ffff::10/128").Include
	assert.False(t, destinationsOverlap(internet, d("203.0.113.10/32", "2001:db8:ffff::10/128")))
	assert.True(t, destinationsOverlap(internet, d("203.0.113.0/24")), "the rest of the /24 is shared")

	// Ports and protocols: disjoint ranges, TCP and UDP, an exclude of part.
	assert.False(t, destinationsOverlap(withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 1, EndPort: ptr(int32(1023))}),
		withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 1024, EndPort: ptr(int32(2047))})))
	assert.False(t, destinationsOverlap(withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 53}),
		withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Protocol: "UDP", Port: 53})))
	part := d("0.0.0.0/0")
	part.Exclude = withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 80, EndPort: ptr(int32(90))}).Include
	assert.True(t, destinationsOverlap(part, withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 85, EndPort: ptr(int32(95))})))
	assert.False(t, destinationsOverlap(part, withPorts(d("0.0.0.0/0"), purelbv2.EgressPortRange{Port: 85, EndPort: ptr(int32(90))})))

	// Only both excludes together cover the shared flows, one from each policy.
	a := d("10.0.0.0/8")
	a.Exclude = d("10.0.0.0/9").Include
	b := d("10.0.0.0/8")
	b.Exclude = withPorts(d("10.128.0.0/9"), purelbv2.EgressPortRange{Port: 0, EndPort: ptr(int32(65535))},
		purelbv2.EgressPortRange{Protocol: "UDP", Port: 0, EndPort: ptr(int32(65535))}).Include
	assert.True(t, destinationsOverlap(a, b), "SCTP and ICMP to 10.128/9 are shared")
	b.Exclude = d("10.128.0.0/9").Include
	assert.False(t, destinationsOverlap(a, b))
}

// A status already submitted isn't written again while the informer
// catches up; a failed write is retried.
func TestStatusWrittenOnce(t *testing.T) {
	defer func(d time.Duration) { writeBackoffFirst = d }(writeBackoffFirst)
	writeBackoffFirst = time.Millisecond // a refused write is retried after its backoff
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil), egressObj("voice", "sip", nil))
	fail := true
	patches := 0
	g.purelb.PrependReactor("patch", "egresses", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "status" {
			return false, nil, nil
		}
		patches++
		if fail {
			fail = false
			return true, nil, errors.New("injected")
		}
		return false, nil, nil
	})
	require.NoError(t, g.r.Sync("egress/voice/sip"))
	g.settle(t)
	require.Equal(t, 1, patches, "the first write fails")
	time.Sleep(5 * time.Millisecond)
	require.NoError(t, g.r.Sync("egress/voice/sip"))
	require.NoError(t, g.r.Sync("egress/voice/sip")) // before the informer sees it
	g.settle(t)
	assert.Equal(t, 2, patches, "retried once, not rewritten")
	assert.NotEmpty(t, g.egress(t, "voice", "sip").Status.Conditions)
}

func TestStatusCollector(t *testing.T) {
	t.Cleanup(func() { currentStatus.Store(nil) })
	currentStatus.Store(nil)
	assert.Zero(t, ptu.CollectAndCount(statusCollector{}), "nothing until egress's informers sync")

	nsIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	falseCond := func(typ, reason string) metav1.Condition {
		return metav1.Condition{Type: typ, Status: metav1.ConditionFalse, Reason: reason}
	}
	for _, n := range []string{"a", "b"} {
		require.NoError(t, nsIdx.Add(&purelbv2.EgressNodeState{ObjectMeta: metav1.ObjectMeta{Name: n},
			Status: purelbv2.EgressNodeStateStatus{Programmed: "v0.17.0",
				Conditions: []metav1.Condition{falseCond("DatapathCompatible", "ChainMissing"),
					{Type: "DatapathReady", Status: metav1.ConditionTrue, Reason: "DatapathReady"}},
				AddressFaults: []purelbv2.EgressAddressFault{{Address: "192.0.2.1", Reason: "DADFailed"}},
			}}))
	}
	eIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	// Addresses: one announcer names it, several only count, a redacted
	// status (no announcers) counts 0.
	require.NoError(t, eIdx.Add(&purelbv2.Egress{ObjectMeta: metav1.ObjectMeta{Namespace: "x", Name: "e"},
		Status: purelbv2.EgressStatus{Conditions: []metav1.Condition{falseCond("AddressUnique", "SplitBrain")},
			Addresses: []purelbv2.EgressAddressStatus{
				{Address: "192.0.2.10", Family: "IPv4", Pool: "p4", Placement: "SingleAnnouncer", Announcers: []string{"a"}},
				{Address: "2001:db8::10", Family: "IPv6", Pool: "p6", Placement: "MultiAnnouncer", Announcers: []string{"a", "b"}}}}}))
	cIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, cIdx.Add(&purelbv2.ClusterEgress{ObjectMeta: metav1.ObjectMeta{Name: "c"},
		Status: purelbv2.EgressStatus{Conditions: []metav1.Condition{falseCond("AddressUnique", "SplitBrain")},
			Addresses: []purelbv2.EgressAddressStatus{
				{Address: "2001:db8::20", Family: "IPv6", Pool: "p6", Placement: "SingleAnnouncer"}}}}))
	// Egress is programmed on a and b; a's agent renews its Lease, b's
	// doesn't: one agent down.
	lIdx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, lIdx.Add(liveLease("a", time.Now())))
	currentStatus.Store(&statusListers{egresses: listers.NewEgressLister(eIdx),
		clusterEgresses: listers.NewClusterEgressLister(cIdx), nodeStates: listers.NewEgressNodeStateLister(nsIdx),
		leases: lIdx, namespace: testNS})
	// c's group is Redacted: its address is in no per-address series.
	redactedPolicies.Store("clusteregress/c", true)
	t.Cleanup(func() { redactedPolicies.Delete("clusteregress/c") })

	require.NoError(t, ptu.CollectAndCompare(statusCollector{}, strings.NewReader(`
# HELP purelb_egress_address_announcers Announcers of a policy's egress address (status.addresses); announcer names the node when there is exactly one.
# TYPE purelb_egress_address_announcers gauge
purelb_egress_address_announcers{announcer="a",egress="egress/x/e",family="ipv4",ip="192.0.2.10",placement="SingleAnnouncer",pool="p4"} 1
purelb_egress_address_announcers{announcer="",egress="egress/x/e",family="ipv6",ip="2001:db8::10",placement="MultiAnnouncer",pool="p6"} 2
# HELP purelb_egress_agents_down Nodes egress is programmed on (EgressNodeState status.programmed) whose agent's Lease has lapsed.
# TYPE purelb_egress_agents_down gauge
purelb_egress_agents_down 1
# HELP purelb_egress_node_address_faults Faults nodes report on egress addresses (EgressNodeState status.addressFaults), by reason.
# TYPE purelb_egress_node_address_faults gauge
purelb_egress_node_address_faults{reason="DADFailed"} 2
# HELP purelb_egress_node_condition_false An EgressNodeState condition that is False: one series per node and condition.
# TYPE purelb_egress_node_condition_false gauge
purelb_egress_node_condition_false{condition="DatapathCompatible",node="a",reason="ChainMissing"} 1
purelb_egress_node_condition_false{condition="DatapathCompatible",node="b",reason="ChainMissing"} 1
# HELP purelb_egress_node_conditions_false Nodes with an EgressNodeState condition False, by condition and reason.
# TYPE purelb_egress_node_conditions_false gauge
purelb_egress_node_conditions_false{condition="DatapathCompatible",reason="ChainMissing"} 2
# HELP purelb_egress_policy_condition_false An Egress or ClusterEgress condition that is False: one series per policy and condition.
# TYPE purelb_egress_policy_condition_false gauge
purelb_egress_policy_condition_false{condition="AddressUnique",egress="clusteregress/c",reason="SplitBrain"} 1
purelb_egress_policy_condition_false{condition="AddressUnique",egress="egress/x/e",reason="SplitBrain"} 1
# HELP purelb_egress_policy_conditions_false Egress and ClusterEgress policies with a condition False, by condition and reason.
# TYPE purelb_egress_policy_conditions_false gauge
purelb_egress_policy_conditions_false{condition="AddressUnique",reason="SplitBrain"} 2
`)))
}

// An address something else was given too (an external IPAM's doing) makes
// AddressUnique False, with an event and log once, naming no other tenant's
// object; a quarantined object for it, or two policies sharing a Service's
// address, don't count. Its change queues every policy with that address.
func TestAddressGivenOutTwice(t *testing.T) {
	g := newGatingFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil),
		node("n1", true), liveLease("n1", t0), egressObj("voice", "sip", nil))
	g.reconcile(t, "egress/voice/sip")
	ep := g.ep(t)
	addr := ep.Spec.Address
	g.events()

	ctx := context.Background()
	eps := g.purelb.PurelbV2().EgressEndpointses(ep.Namespace)
	dup := &purelbv2.EgressEndpoints{ObjectMeta: metav1.ObjectMeta{Name: "e-other", Namespace: ep.Namespace,
		Labels: map[string]string{egress.LabelKind: egress.KindEgress, egress.LabelNamespace: "tenant", egress.LabelName: "other"}},
		Spec: purelbv2.EgressEndpointsSpec{State: stateActive, Address: addr, ServiceGroup: "default"}}
	dup, err := eps.Create(ctx, dup, metav1.CreateOptions{})
	require.NoError(t, err)
	g.settle(t)
	assert.ElementsMatch(t, []string{"egress/tenant/other", "egress/tenant/other", "egress/voice/sip"}, g.r.endpointsOwners(dup))

	g.reconcile(t, "egress/voice/sip")
	e := g.egress(t, "voice", "sip")
	c := condition(t, e, condAddressUnique)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, reasonAddressInUse, c.Reason)
	assert.Contains(t, c.Message, addr)
	assert.NotContains(t, c.Message, "tenant")
	assert.Equal(t, metav1.ConditionFalse, condition(t, e, condReady).Status)
	evs := g.events()
	assert.True(t, hasEvent(evs, reasonAddressInUse, addr), "%v", evs)
	g.reconcile(t, "egress/voice/sip")
	assert.False(t, hasEvent(g.events(), reasonAddressInUse, ""), "the event once")

	// A tombstone of it is not a claim.
	dup.Spec.State = stateQuarantined
	dup, err = eps.Update(ctx, dup, metav1.UpdateOptions{})
	require.NoError(t, err)
	g.settle(t)
	g.reconcile(t, "egress/voice/sip")
	assert.Equal(t, metav1.ConditionTrue, condition(t, g.egress(t, "voice", "sip"), condAddressUnique).Status)

	// One side shared with a Service and the other dedicated still collide;
	// both shared don't.
	dup.Spec.State, dup.Spec.SharedWith = stateActive, &purelbv2.EgressServiceRef{Name: "web"}
	_, err = eps.Update(ctx, dup, metav1.UpdateOptions{})
	require.NoError(t, err)
	g.settle(t)
	assert.True(t, g.r.addressTaken(ep))
	shared := ep.DeepCopy()
	shared.Spec.SharedWith = &purelbv2.EgressServiceRef{Name: "web"}
	assert.False(t, g.r.addressTaken(shared))

	require.NoError(t, eps.Delete(ctx, dup.Name, metav1.DeleteOptions{}))
	g.settle(t)
	g.reconcile(t, "egress/voice/sip")
	assert.Equal(t, metav1.ConditionTrue, condition(t, g.egress(t, "voice", "sip"), condAddressUnique).Status)
}

// Every agent watches every policy, so a status that changes only its
// counts (a pod came) is written at most once per statusDebounce, the
// rest when it ends; a new generation is written at once.
func TestStatusDebounced(t *testing.T) {
	defer func(d time.Duration) { statusDebounce = d }(statusDebounce)
	statusDebounce = 300 * time.Millisecond
	sel := map[string]string{"app": "a"}
	f := newFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil), node("n1", true),
		pod("voice", "a-1", "n1", sel), egressObj("voice", "sip", nil))
	var patches atomic.Int64
	f.purelb.PrependReactor("patch", "egresses", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() == "status" {
			patches.Add(1)
		}
		return false, nil, nil
	})
	get := func() *purelbv2.Egress {
		e, err := f.purelb.PurelbV2().Egresses("voice").Get(context.Background(), "sip", metav1.GetOptions{})
		require.NoError(t, err)
		return e
	}
	// Settled: the slice active, the conditions final.
	for range 4 {
		f.reconcile(t, "egress/voice/sip")
		time.Sleep(statusDebounce)
	}
	f.q.reset()
	settled := patches.Load()
	f.reconcile(t, "egress/voice/sip")
	require.Equal(t, settled, patches.Load(), "settled")

	_, err := f.kube.CoreV1().Pods("voice").Create(context.Background(), pod("voice", "a-2", "n1", sel), metav1.CreateOptions{})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	f.reconcile(t, "egress/voice/sip")
	if patches.Load() == settled+1 {
		// The first count change since the settled write may be on time.
		_, err := f.kube.CoreV1().Pods("voice").Create(context.Background(), pod("voice", "a-3", "n1", sel), metav1.CreateOptions{})
		require.NoError(t, err)
		time.Sleep(100 * time.Millisecond)
		settled++
		f.q.reset()
		f.reconcile(t, "egress/voice/sip")
	}
	assert.Equal(t, settled, patches.Load(), "a count changed within the debounce: not yet")
	require.Eventually(t, func() bool { return f.q.has("egress/voice/sip") }, 2*time.Second, 10*time.Millisecond,
		"reconciled again when the debounce ends")
	f.reconcile(t, "egress/voice/sip")
	assert.Equal(t, settled+1, patches.Load(), "then written")

	e := get()
	e.Generation++
	e.Spec.Priority = 7
	_, err = f.purelb.PurelbV2().Egresses("voice").Update(context.Background(), e, metav1.UpdateOptions{})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	f.reconcile(t, "egress/voice/sip")
	assert.Equal(t, settled+2, patches.Load(), "a new generation: at once")
}
