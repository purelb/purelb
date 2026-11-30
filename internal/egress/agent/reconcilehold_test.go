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
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestHoldReconcile: the reconcile's full apply (and only it) waits while
// an ADD waits, a pod pass ran in the last reconcileHold, or a pod is
// starting; at most one period.
func TestHoldReconcile(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	setup := func() *Agent {
		a := New(log.NewNopLogger(), testNode, "purelb-system")
		a.now = func() time.Time { return now }
		return a
	}
	rec := []string{"reconcile"}

	a := setup()
	assert.False(t, a.holdReconcile(oweReconcile, rec), "nothing going on: runs")

	a = setup()
	a.waiters.Store("sandbox", &waiter{})
	assert.True(t, a.holdReconcile(oweReconcile, rec), "an ADD waits")
	assert.Equal(t, oweReconcile, a.owed.Load(), "held: owed again")

	a = setup()
	a.dp.lastPodPass = now.Add(-time.Second)
	assert.True(t, a.holdReconcile(oweReconcile, rec), "a pod pass a second ago")
	a.dp.lastPodPass = now.Add(-reconcileHold)
	a.dp.reconcileHeld = time.Time{}
	assert.False(t, a.holdReconcile(oweReconcile, rec), "the pass reconcileHold ago")

	a = setup()
	a.startingUntil.Store(now.Add(time.Second).UnixNano())
	assert.True(t, a.holdReconcile(oweReconcile, rec), "a pod starting")
	a.startingUntil.Store(now.UnixNano())
	a.dp.reconcileHeld = time.Time{}
	assert.False(t, a.holdReconcile(oweReconcile, rec), "the starting deadline passed")

	a = setup()
	a.startingUntil.Store(now.Add(time.Minute).UnixNano())
	assert.False(t, a.holdReconcile(oweReconcile|oweRoutes, []string{"routes", "reconcile"}), "not the reconcile alone: never held")
	assert.False(t, a.holdReconcile(oweRules, []string{"rules"}), "a repair: never held")

	a = setup()
	a.startingUntil.Store(now.Add(time.Hour).UnixNano())
	a.dp.reconcileHeld = now.Add(-reconcileInterval + time.Second)
	assert.True(t, a.holdReconcile(oweReconcile, rec), "held less than a period")
	a.dp.reconcileHeld = now.Add(-reconcileInterval)
	assert.False(t, a.holdReconcile(oweReconcile, rec), "held a whole period: runs whatever starts")
	assert.True(t, a.dp.reconcileHeld.IsZero())

	// With another cause: that one runs, the reconcile waits for the pods
	// as it would alone, and a full apply reads every device only when
	// the reconcile runs.
	a = setup()
	assert.Equal(t, oweReconcile|oweRoutes, a.deferReconcile(oweReconcile|oweRoutes), "nothing going on: both run")
	a.waiters.Store("sandbox", &waiter{})
	assert.Equal(t, oweRoutes, a.deferReconcile(oweReconcile|oweRoutes), "an ADD waits: the routes run alone")
	assert.Equal(t, oweReconcile, a.owed.Load(), "the reconcile owed again")
	assert.Equal(t, oweReconcile, a.deferReconcile(oweReconcile), "the reconcile alone is holdReconcile's")
	assert.Equal(t, oweRoutes, a.deferReconcile(oweRoutes))
	a.dp.reconcileHeld = now.Add(-reconcileInterval)
	assert.Equal(t, oweReconcile|oweRoutes, a.deferReconcile(oweReconcile|oweRoutes), "held a whole period: runs")
	a.fullReads(oweRoutes)
	assert.False(t, a.rescanDevs.Load(), "a route change reads only new devices")
	assert.False(t, a.checkTable.Load())
	a.fullReads(oweRoutes | oweReconcile)
	assert.True(t, a.rescanDevs.Load(), "the reconcile reads every device")
	assert.True(t, a.checkTable.Load())
}

// TestTrackStarting: a pod bound here with a sandbox to come and no address
// yet counts as starting from when it was first seen, for startingFor.
func TestTrackStarting(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	a.now = func() time.Time { return now }
	s := &session{firstSeen: map[types.UID]time.Time{}}
	pod := func(uid string, mut func(*corev1.Pod)) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: uid, Namespace: "ns", UID: types.UID(uid)},
			Spec: corev1.PodSpec{NodeName: testNode}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
		if mut != nil {
			mut(p)
		}
		return p
	}
	withIP := func(p *corev1.Pod) { p.Status.PodIPs = []corev1.PodIP{{IP: "10.244.1.5"}} }

	a.trackStarting(s, []*corev1.Pod{
		pod("host", func(p *corev1.Pod) { p.Spec.HostNetwork = true }),
		pod("going", func(p *corev1.Pod) { p.DeletionTimestamp = &metav1.Time{Time: now} }),
		pod("running", func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning; withIP(p) }),
		pod("addressed", withIP),
	})
	assert.Zero(t, a.startingUntil.Load(), "hostNetwork, terminating, running and addressed pods aren't starting")
	assert.Empty(t, s.firstSeen)

	a.trackStarting(s, []*corev1.Pod{pod("p1", nil)})
	assert.Equal(t, now.Add(startingFor).UnixNano(), a.startingUntil.Load(), "a Pending pod without an address")

	// 10 s later a second pod: the deadline is the latest's; p1 keeps when
	// it was first seen.
	now = now.Add(10 * time.Second)
	a.trackStarting(s, []*corev1.Pod{pod("p1", nil), pod("p2", nil)})
	assert.Equal(t, now.Add(startingFor).UnixNano(), a.startingUntil.Load())
	assert.Equal(t, now.Add(-10*time.Second), s.firstSeen["p1"], "first seen, not seen again")

	// p2 has its address: only p1 counts, from when it was first seen.
	a.trackStarting(s, []*corev1.Pod{pod("p1", nil), pod("p2", withIP)})
	assert.Equal(t, now.Add(startingFor-10*time.Second).UnixNano(), a.startingUntil.Load())
	assert.NotContains(t, s.firstSeen, types.UID("p2"), "an addressed pod is forgotten")

	// p1 still without an address after startingFor: stuck, not starting.
	now = now.Add(startingFor)
	a.trackStarting(s, []*corev1.Pod{pod("p1", nil)})
	assert.Zero(t, a.startingUntil.Load(), "a pod stuck past startingFor doesn't hold the reconcile")

	// Gone from the informer: forgotten.
	a.trackStarting(s, nil)
	assert.Empty(t, s.firstSeen)
}
