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
	"testing"

	"github.com/stretchr/testify/assert"

	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/egresshook"
)

// TestDecide runs a full apply at a session's start, for anything that
// may be broken, and when more than the pods changed; otherwise a pod
// pass, which goes ahead of a refresh only when the pods have work.
func TestDecide(t *testing.T) {
	a4, b4 := netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2")
	plan := func(pods []dpPod, sources, backstop map[netip.Addr]uint8, slots map[uint8]datapath.Slot) *dpWant {
		return &dpWant{session: 1, podsKnown: true, specGen: 3, pods: pods,
			stage: &datapath.PodStage{Pods: sources, Backstop: backstop, Slots: slots}}
	}
	slots := map[uint8]datapath.Slot{1: {Addr: netip.MustParseAddr("192.0.2.1")}}
	applied := plan([]dpPod{{v4: a4, podSet: 1}}, map[netip.Addr]uint8{a4: 1}, map[netip.Addr]uint8{a4: 1}, slots)
	newPod := plan([]dpPod{{v4: a4, podSet: 1}, {v4: b4, podSet: 1}},
		map[netip.Addr]uint8{a4: 1, b4: 1}, map[netip.Addr]uint8{a4: 1, b4: 1}, slots)

	for _, c := range []struct {
		name    string
		applied *dpWant
		w       *dpWant
		owed    uint32
		podWork bool
		kind    runKind
		causes  []string
	}{
		{"the first run", nil, newPod, 0, true, runFull, []string{"start"}},
		{"another session", applied, func() *dpWant { w := *newPod; w.session = 2; return &w }(), oweRoutes, true,
			runFull, []string{"start", "routes"}},
		{"only pods changed", applied, newPod, 0, true, runPod, nil},
		{"nothing changed", applied, applied, 0, false, runPod, nil},
		{"a slot changed", applied, plan(newPod.pods, newPod.stage.Pods, newPod.stage.Backstop,
			map[uint8]datapath.Slot{1: {Addr: netip.MustParseAddr("192.0.2.9")}}), 0, true, runFull, []string{"spec"}},
		{"the spec generation changed", applied, func() *dpWant { w := *newPod; w.specGen = 4; return &w }(), 0, true,
			runFull, []string{"spec"}},
		{"a repair owed", applied, newPod, oweRules | oweRoutes, true, runFull, []string{"rules", "routes"}},
		{"a refresh owed, pods waiting", applied, newPod, oweRoutes | oweReconcile, true, runPod, nil},
		{"a refresh owed, no pod work", applied, applied, oweReconcile, false, runFull, []string{"reconcile"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			kind, causes := decide(c.applied, c.w, c.owed, c.podWork)
			assert.Equal(t, c.kind, kind)
			assert.Equal(t, c.causes, causes)
		})
	}
	// The comparison copies the stage: the plan's maps are untouched.
	assert.Len(t, newPod.stage.Pods, 2)

	// A held local address's placement carries a Still closure, new on
	// every plan; the datapath doesn't read placements, so only the pods
	// changing is still a pod pass, and the plan keeps its placements.
	held := netip.MustParseAddr("192.0.2.7")
	placed := func(w *dpWant) *dpWant {
		x := *w
		x.hold.place = map[netip.Addr]placeWant{held: {placement: placement{key: "egress/u", ifindex: 2},
			p: egresshook.EgressPlacement{Still: func() bool { return true }}}}
		return &x
	}
	applied2, newPod2 := placed(applied), placed(newPod)
	kind, causes := decide(applied2, newPod2, 0, true)
	assert.Equal(t, runPod, kind)
	assert.Nil(t, causes)
	assert.Len(t, newPod2.hold.place, 1)
	assert.Len(t, newPod.stage.Backstop, 2)
	assert.Len(t, newPod.pods, 2)
}

// TestOweLabels names every cause, in bit order.
func TestOweLabels(t *testing.T) {
	assert.Equal(t, []string{"tunnel", "rules", "nft", "addrs", "links", "search", "fallback", "routes", "marks",
		"reconcile", "retry"},
		oweLabels(oweRepair|oweRoutes|oweMarks|oweReconcile|oweRetry))
	assert.Nil(t, oweLabels(0))
}
