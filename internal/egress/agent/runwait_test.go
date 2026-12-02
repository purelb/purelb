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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"

	"purelb.io/internal/egress/cnisock"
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
	a.setForwardBlocked(&dpState{ebpf: true}, []string{"IPv4"})
	assert.Zero(t, testutil.ToFloat64(forwardBlocked.WithLabelValues("ipv4")))
	assert.Equal(t, 1.0, testutil.ToFloat64(podStageBypassed.WithLabelValues("ipv4")))
	a.setForwardBlocked(&dpState{}, []string{"IPv6"})
	assert.Equal(t, 1.0, testutil.ToFloat64(forwardBlocked.WithLabelValues("ipv6")))
	assert.Zero(t, testutil.ToFloat64(podStageBypassed.WithLabelValues("ipv4")))
}
