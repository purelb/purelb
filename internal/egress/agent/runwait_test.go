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
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"purelb.io/internal/egress/cnisock"
	"purelb.io/internal/egress/datapath"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// A refresh owed (a route event) while the gone pods' flows wait for their
// once-a-second timer runs as a full apply at once: the waiting flows
// aren't pod work, so no pod pass puts the refresh back and requeues.
func TestRefreshRunsWhileFlowsWait(t *testing.T) {
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	var queued atomic.Int64
	enqueue := func(key string, _ bool) {
		if key == keyDatapath {
			queued.Add(1)
		}
	}
	a.enqueue.Store(&enqueue)
	full := 0
	a.apply = func(dpWant) (*purelbv2.EgressCapability, error) { full++; return &purelbv2.EgressCapability{}, nil }
	w := dpWant{session: 1, podsKnown: true}
	a.dp = &dpState{applied: &w, flowsOwed: true, flowsAt: time.Now(), flowsTimer: true}

	a.owed.Store(oweRoutes)
	for i := 0; i < 100 && full == 0; i++ {
		before := queued.Load()
		a.run(&session{}, w)
		if queued.Load() == before {
			break
		}
	}
	assert.Equal(t, 1, full, "the refresh owed ran as a full apply")
	assert.LessOrEqual(t, queued.Load(), int64(1), "requeued %d times without doing anything", queued.Load())
}

// A stage probe whose report never comes (the plugin's connection lost, the
// probe unsent) holds other sandboxes' FailClosed ADDs only until it is
// overdue, then this ADD takes it over (askProbe); one whose sandbox is
// deleted is dropped at the DEL.
func TestOverdueProbeTicketReleasesFailClosedPods(t *testing.T) {
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	now := time.Now()
	a.now = func() time.Time { return now }
	a.prober.Store(&probeTicket{container: "c-lost", at: now.Add(-10 * probeTimeout), failClosed: true, done: make(chan struct{})})
	st := podState{selected: true, failClosed: true, podSet: 3}
	assert.False(t, a.stageGated(st, "c-new"), "held by a ticket %v overdue", 9*probeTimeout)
	a.prober.Store(&probeTicket{container: "c-lost", at: now, failClosed: true, done: make(chan struct{})})
	assert.True(t, a.stageGated(st, "c-new"), "a ticket not yet overdue holds other sandboxes")
	assert.Equal(t, cnisock.ResultReady, a.handleCNI(cnisock.Request{Op: cnisock.OpDel, ContainerID: "c-lost", Namespace: "voice", Name: "p"}).Result)
	assert.Nil(t, a.prober.Load(), "dropped with its sandbox")
}

// The eBPF stage's bypass (selected pods' traffic leaving untranslated,
// PodStageBypassed) has its own gauge, and its own alert: the netfilter
// stage's ForwardBlocked gauge, whose alert blames forward filters, stays
// 0; and the other way round.
func TestBypassHasItsOwnGauge(t *testing.T) {
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	defer a.setForwardBlocked(&dpState{}, nil)
	v6 := fwdKey{ip: "2001:db8::1", family: "ipv6"}
	a.setForwardBlocked(&dpState{}, map[fwdKey]bool{v6: false})
	a.setForwardBlocked(&dpState{ebpf: true}, map[fwdKey]bool{{family: "ipv4"}: true, {family: "ipv6"}: false})
	assert.Zero(t, testutil.CollectAndCount(forwardBlocked), "no address series on the eBPF stage")
	assert.Equal(t, 1.0, testutil.ToFloat64(podStageBypassed.WithLabelValues("ipv4")))
	a.setForwardBlocked(&dpState{}, map[fwdKey]bool{v6: true})
	assert.Equal(t, 1.0, testutil.ToFloat64(forwardBlocked.WithLabelValues(v6.ip, "ipv6")))
	assert.Zero(t, testutil.ToFloat64(podStageBypassed.WithLabelValues("ipv4")))
}

// A pod gone from the node: only the slots its pod-set used are read for
// its flows (each read walks the node's whole conntrack table), not every
// slot; an address with no record (an agent restarted since) is looked
// for in every slot.
func TestGonePodsReadOnlyTheirSlots(t *testing.T) {
	var read []uint8
	defer func(f func(uint8, uint8) ([]datapath.CtFlow, error)) { ctFlows = f }(ctFlows)
	ctFlows = func(_, id uint8) ([]datapath.CtFlow, error) {
		read = append(read, id)
		return nil, nil
	}
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	stage := &datapath.PodStage{PodSets: map[uint8][]string{7: {"p"}}, Slots: map[uint8]datapath.Slot{},
		Policies: map[string]datapath.Policy{"p": {V4: &datapath.PolicyFamily{Slot: 5}}}}
	for id := uint8(1); id <= 127; id++ {
		stage.Slots[id] = datapath.Slot{}
	}
	pod := netip.MustParseAddr("10.1.0.5")
	st := &dpState{podIPs: map[netip.Addr]bool{}, gone: map[netip.Addr]bool{}}
	a.syncConntrack(st, dpWant{stage: stage, pods: []dpPod{{v4: pod, podSet: 7}}})
	assert.Empty(t, read, "nothing gone")
	a.syncConntrack(st, dpWant{stage: stage})
	assert.Equal(t, []uint8{5}, read, "the gone pod's slot only")

	// Selected otherwise while it ran (slot 5, then slot 9): both read.
	stage.PodSets[8], stage.Policies["q"] = []string{"q"}, datapath.Policy{V6: &datapath.PolicyFamily{Slot: 9}}
	read = nil
	a.syncConntrack(st, dpWant{stage: stage, pods: []dpPod{{v4: pod, podSet: 7}}})
	a.syncConntrack(st, dpWant{stage: stage, pods: []dpPod{{v4: pod, podSet: 8}}})
	a.syncConntrack(st, dpWant{stage: stage})
	assert.Equal(t, []uint8{5, 9}, read, "every slot its pod-sets used")

	read = nil
	st = &dpState{podIPs: map[netip.Addr]bool{pod: true}, gone: map[netip.Addr]bool{}} // recovered from the pins
	a.syncConntrack(st, dpWant{stage: stage})
	assert.Len(t, read, 127, "no record: every slot")
}

// The agent keeps policies without their status, and replans for a new
// generation or labels, never for a status write (the allocator rewrites
// status as pods come and go, and every agent receives it).
func TestAgentKeepsPolicySpecOnly(t *testing.T) {
	e := &purelbv2.Egress{ObjectMeta: metav1.ObjectMeta{Name: "e", Generation: 3, ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "x"}}},
		Status: purelbv2.EgressStatus{SelectedPods: 9, Addresses: []purelbv2.EgressAddressStatus{{Address: "192.0.2.1"}}}}
	slim, err := slimPolicy(e)
	require.NoError(t, err)
	assert.Equal(t, purelbv2.EgressStatus{}, slim.(*purelbv2.Egress).Status)
	assert.Nil(t, slim.(*purelbv2.Egress).ManagedFields)
	assert.Equal(t, int32(9), e.Status.SelectedPods, "the cache's object is copied, not changed")
	c := &purelbv2.ClusterEgress{Status: purelbv2.EgressStatus{SelectedPods: 4}}
	slimC, err := slimPolicy(c)
	require.NoError(t, err)
	assert.Equal(t, purelbv2.EgressStatus{}, slimC.(*purelbv2.ClusterEgress).Status)

	statusOnly := e.DeepCopy()
	statusOnly.Status.SelectedPods = 10
	assert.False(t, policyChanged(e, statusOnly), "a status write")
	spec := e.DeepCopy()
	spec.Generation = 4
	assert.True(t, policyChanged(e, spec), "a new generation")
	relabelled := e.DeepCopy()
	relabelled.Labels = map[string]string{"a": "b"}
	assert.True(t, policyChanged(e, relabelled), "labels")
}
