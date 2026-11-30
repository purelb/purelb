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
	"math/bits"
	"net/netip"
	"reflect"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/kernelversion"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// What the datapath goroutine owes the kernel beyond what dpWant says: a
// full apply, for the causes set (Agent.owed). Watchers set them, the
// datapath goroutine takes them all at the start of a run (Swap) and puts
// them back if the run fails, so none set during a run is lost.
const (
	// Repair: something of the datapath's may be broken.
	oweTunnel   uint32 = 1 << iota // the tunnel device deleted or down
	oweRules                       // an RPDB rule deleted
	oweNft                         // something in the egress table deleted by another
	oweAddrs                       // an address egress placed deleted
	oweLinks                       // pod device events may have been missed
	oweSearch                      // a pod's device only a full apply's search finds
	oweFallback                    // a pod pass fell short
	// Refresh: an input the plan doesn't carry may have changed.
	oweRoutes    // a route the cluster networks, pools or broadcasts read
	oweMarks     // other netfilter rules' mark uses
	oweReconcile // the periodic reconcile
	oweRetry     // a failed run's retry
)

// oweRepair are the causes a full apply runs before anything else for.
const oweRepair = oweTunnel | oweRules | oweNft | oweAddrs | oweLinks | oweSearch | oweFallback

// oweNames are the causes' metric labels, by bit.
var oweNames = []string{"tunnel", "rules", "nft", "addrs", "links", "search", "fallback", "routes", "marks", "reconcile",
	"retry"}

// runKind is what the datapath goroutine runs for a dpWant.
type runKind int

const (
	// runFull is the full apply (applyDatapath).
	runFull runKind = iota
	// runPod is the pod pass: only what this node's pods changed.
	runPod
)

func (k runKind) String() string {
	if k == runPod {
		return "pod"
	}
	return "full"
}

var (
	runSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "datapath_run_duration_seconds",
		Help:    "How long each datapath run took, by kind: a full apply or a pod pass.",
		Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
	}, []string{"kind"})
	podsTagged = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "pods_tagged_total",
		Help: "Pod devices tagged (pl_pod_tag's entry and program in place), by the kind of run that tagged them: a pod pass or a full apply.",
	}, []string{"by"})
	passFallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "pod_pass_fallbacks_total",
		Help: "Pods a pod pass left to a full apply, by reason: device (the device the ADD named doesn't hold the pod's address, or is gone), families (not every address there yet), error (a map, attach or table error).",
	}, []string{"reason"})
	addWaitedFull = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "cni_add_waited_full_total",
		Help: "Selected pods' CNI ADDs that arrived while a full datapath apply ran, and so waited for it.",
	})
	podRepairs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "pod_repairs_total",
		Help: "What a full apply changed for a pod a pod pass had tagged (entry, link), stale source-address entries it removed (pod_src), or a program another went ahead of (overtaken): 0 but for the last, which a CNI attaching late causes.",
	}, []string{"what"})
	fullCauses = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "datapath_full_causes_total",
		Help: "Why full datapath applies ran: the session's start, a changed plan (spec), or a cause a watcher, the reconcile or a retry set; each cause counted once per run.",
	}, []string{"cause"})
)

func init() {
	prometheus.MustRegister(runSeconds, fullCauses, podsTagged, passFallbacks, addWaitedFull, podRepairs)
	for _, k := range []runKind{runFull, runPod} {
		runSeconds.WithLabelValues(k.String())
		podsTagged.WithLabelValues(k.String())
	}
	for _, r := range []string{"device", "families", "error"} {
		passFallbacks.WithLabelValues(r)
	}
	for _, w := range []string{"entry", "link", "overtaken", "pod_src"} {
		podRepairs.WithLabelValues(w)
	}
	for _, c := range append([]string{"start", "spec"}, oweNames...) {
		fullCauses.WithLabelValues(c)
	}
}

// owe returns a kick that sets causes and wakes the datapath.
func (a *Agent) owe(causes uint32) func() {
	return func() {
		a.owed.Or(causes)
		a.add(keyDatapath, false)
	}
}

// decide is what to run for w, given what was last applied and what is
// owed: a full apply at a session's start, when something may be broken,
// and when anything but the pods changed; a pod pass when the pods have
// work and only a refresh is owed (the full apply follows it); otherwise
// a pod pass, which may find nothing to do. Its causes are the labels
// fullCauses counts.
func decide(applied *dpWant, w *dpWant, owed uint32, podWork bool) (runKind, []string) {
	switch {
	case applied == nil || applied.session != w.session:
		return runFull, append([]string{"start"}, oweLabels(owed)...)
	case owed&oweRepair != 0:
		return runFull, oweLabels(owed)
	case !samePodless(applied, w):
		return runFull, append([]string{"spec"}, oweLabels(owed)...)
	case owed != 0 && !podWork:
		return runFull, oweLabels(owed)
	}
	return runPod, nil
}

// oweLabels are owed's causes as metric labels.
func oweLabels(owed uint32) []string {
	var out []string
	for owed != 0 {
		i := bits.TrailingZeros32(owed)
		out = append(out, oweNames[i])
		owed &^= 1 << i
	}
	return out
}

// samePodless reports whether a and b differ in nothing but their pods.
func samePodless(a, b *dpWant) bool {
	x, y := podless(*a), podless(*b)
	return reflect.DeepEqual(&x, &y)
}

// podless is w without what each pod adds: the pods and, in the stage,
// the pods' source addresses and backstop. The stage is copied, never
// changed: its maps are shared with the plan. The placements are left out
// too: the queue goroutine places from them (syncPlacement), the datapath
// never reads them, and a local address's carries a new Still closure on
// every plan, which reflect.DeepEqual never finds equal, so a node holding
// one took a full apply for every pod.
func podless(w dpWant) dpWant {
	w.pods = nil
	w.hold.place = nil
	if w.stage != nil {
		s := *w.stage
		s.Pods, s.Backstop = nil, nil
		w.stage = &s
	}
	return w
}

// sessionSeq numbers egress sessions, so a datapath state an earlier
// session left isn't taken for this one's.
var sessionSeq atomic.Uint64

// tagView is what the datapath last tagged, published whole (Agent.tags):
// each pod address's entry and device, the device read the tag rests on,
// and the devices ADDs named that didn't hold their pods' addresses.
type tagView struct {
	tagged    map[netip.Addr]datapath.PodDev
	devs      map[netip.Addr]datapath.PodDevice
	seq       map[netip.Addr]uint64
	disproved map[int]bool
}

// publishTags publishes st's tags and asks for the waiting ADDs to be
// decided again. Datapath goroutine only.
func (a *Agent) publishTags(st *dpState) {
	a.tags.Store(&tagView{tagged: maps.Clone(st.tagged), devs: maps.Clone(st.tagDevs), seq: maps.Clone(st.tagSeq),
		disproved: maps.Clone(st.disproved)})
	a.add(keyCNI, false)
}

// perFamilyDumps reports whether this kernel dumps one family's addresses
// without RTNL (6.12 and later), unlike a dump of every family.
func perFamilyDumps() bool {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return false
	}
	v, err := kernelversion.Parse(unix.ByteSliceToString(uts.Release[:]))
	return err == nil && v.AtLeast(kernelversion.Version{Major: 6, Minor: 12})
}

// ready reports whether ip is tagged as planned for w's ADD: with podSet
// and hold, from a device read begun after the ADD arrived (a tag an
// earlier pod left on a reused address never answers it), on the device
// the ADD named unless that one was found without the pod's address.
func (tv *tagView) ready(ip netip.Addr, podSet uint8, hold bool, w *waiter) bool {
	if tv == nil {
		return false
	}
	d, ok := tv.tagged[ip]
	if !ok || d.PodSet != podSet || d.Hold != hold || tv.seq[ip] <= w.seq {
		return false
	}
	return w.hint == 0 || tv.devs[ip].Ifindex == w.hint || tv.disproved[w.hint]
}
