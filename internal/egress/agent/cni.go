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
	"net"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"purelb.io/internal/egress/cnisock"
	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// keyCNI decides the CNI ADDs waiting for their pods (§8.1).
const keyCNI = "agent:cni"

// cniHold is the longest an ADD waits for a selected pod's slice and
// classifier: the measured claim p99 (D17).
const cniHold = 25 * time.Second

// cniUnseenWait is how long an ADD for a pod the agent's pod watch hasn't
// shown yet waits for it, in a namespace a FailOpen policy covers, before
// passing: under a burst kubelet's ADD can beat the watch event, and a
// selected pod would start unclassified. A FailClosed namespace waits up
// to cniHold instead; a namespace no policy covers passes at once.
const cniUnseenWait = 2 * time.Second

var (
	cniRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "cni_requests_total",
		Help: "CNI plugin requests the agent answered, by operation (ADD, DEL, CHECK, other) and result (ready, held, pass, error).",
	}, []string{"op", "result"})
	// cniAddSeconds is by result: a pass is answered at once, a selected
	// pod waits for its slice, and one distribution hid the waits.
	cniAddSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "cni_add_duration_seconds",
		Help:    "How long the agent took to answer a CNI ADD, by result: the wait for a selected pod's slice and classifier.",
		Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25, 30},
	}, []string{"result"})

	cniOps     = []string{cnisock.OpAdd, cnisock.OpDel, cnisock.OpCheck, "other"}
	cniResults = []string{cnisock.ResultReady, cnisock.ResultHeld, cnisock.ResultPass, "error"}
)

func init() {
	prometheus.MustRegister(cniRequests, cniAddSeconds)
	// At 0 from the start, so a first error is an increase alerts see.
	for _, r := range cniResults {
		cniAddSeconds.WithLabelValues(r)
		for _, op := range cniOps {
			cniRequests.WithLabelValues(op, r)
		}
	}
}

// cniSandbox is a pod sandbox as the plugin reported it: its ADD's
// addresses, until its DEL. Replaced, never changed.
type cniSandbox struct {
	namespace, name, uid string
	ips                  []netip.Addr
	// hostIfindex is the host-side device its ADD named, 0 for none; mac
	// the pod interface's MAC it gave, zero for none.
	hostIfindex int
	mac         [6]byte
	// added orders the ADDs: a pod's newest names its device.
	added   time.Time
	deleted bool
}

// podHint is what a pod's newest ADD said of its host-side device: its
// index and the pod interface's MAC (zero: not said).
type podHint struct {
	dev int
	mac [6]byte
	at  time.Time
}

// waiter is an ADD waiting for its pod. verdict is the queue goroutine's
// latest decision, done closed once it is final.
type waiter struct {
	namespace, name, uid string
	ips                  []netip.Addr
	// unseenUntil is when an ADD for a pod not seen yet stops waiting for
	// it (cniUnseenWait).
	unseenUntil time.Time
	// hint is the host-side device the ADD named (0: none); seq the
	// datapath's device-read number when it arrived: it is answered only
	// from a read numbered after (tagView.ready).
	hint int
	seq  uint64
	// duringFull: it arrived while a full apply ran; waited: its pod's
	// tag was waited for (addWaitedFull).
	duringFull bool
	waited     atomic.Bool
	verdict    atomic.Pointer[cniVerdict]
	closed     atomic.Bool
	done       chan struct{}
}

// cniVerdict is what an ADD answers now: a result, or an error that fails
// it; neither while there is nothing to answer yet.
type cniVerdict struct {
	result, err string
	final       bool
	// probe asks the plugin for the stage probe (ADD); gate, that the pod
	// start only once its report is answered (a FailClosed pod).
	probe, gate bool
	// note, when set, is logged at Info with the answer.
	note string
}

func (w *waiter) set(v *cniVerdict) {
	w.verdict.Store(v)
	if v != nil && v.final && w.closed.CompareAndSwap(false, true) {
		close(w.done)
	}
}

// serveCNI answers the plugin on the agent's socket while the session
// runs (D-idle: no socket while egress is off).
func (a *Agent) serveCNI(s *session) {
	l, err := cnisock.Listen(a.sockPath)
	if err != nil {
		logging.Info(a.logger, "op", "egressCNI", "node", a.node, "socket", a.sockPath, "error", err,
			"msg", "the CNI plugin can't reach the agent: new pods are judged by the snapshot")
		return
	}
	go func() {
		<-s.stop
		_ = l.Close()
	}()
	srv := cnisock.Server{Min: cnisock.MinVersion, Max: cnisock.Version, Handle: a.handleCNI}
	if err := srv.Serve(l); err != nil {
		logging.Info(a.logger, "op", "egressCNI", "node", a.node, "error", err)
	}
}

// handleCNI answers one plugin request, on the socket's goroutine: what
// it learns goes to the queue goroutine through the sandbox and waiter
// maps and the work queue.
func (a *Agent) handleCNI(req cnisock.Request) cnisock.Response {
	var ips []netip.Addr
	for _, s := range req.IPs {
		ip, err := netip.ParseAddr(s)
		if err != nil {
			return a.cniAnswer(req, &cniVerdict{err: "bad pod address " + s})
		}
		ips = append(ips, ip)
	}
	if req.ContainerID == "" || req.Namespace == "" || req.Name == "" {
		return a.cniAnswer(req, &cniVerdict{err: "the request names no sandbox or pod"})
	}
	sb := &cniSandbox{namespace: req.Namespace, name: req.Name, uid: req.UID, ips: ips, added: time.Now()}
	if req.Op == cnisock.OpAdd {
		sb.hostIfindex = req.HostIfindex
		if hw, err := net.ParseMAC(req.MAC); err == nil && len(hw) == 6 {
			copy(sb.mac[:], hw)
		}
	}
	switch req.Op {
	case cnisock.OpAdd:
		return a.cniAdd(req, sb)
	case cnisock.OpDel:
		// DEL always succeeds (D26): the pod's addresses leave the plan,
		// and with them its flows (podDeleted).
		sb.deleted = true
		a.sandboxes.Store(req.ContainerID, sb)
		// A probe asked of this sandbox and never reported can't be now:
		// the next selected pod probes instead.
		if t := a.prober.Load(); t != nil && t.container == req.ContainerID && !t.reported.Load() {
			a.prober.CompareAndSwap(t, nil)
		}
		a.add(keyPods, false)
		a.add(keyCNI, false)
		return a.cniAnswer(req, &cniVerdict{result: cnisock.ResultReady})
	case cnisock.OpProbe:
		return a.probeReport(req, ips)
	case cnisock.OpCheck:
		if v, ok := a.sandboxes.Load(req.ContainerID); ok && !v.(*cniSandbox).deleted {
			return a.cniAnswer(req, &cniVerdict{result: cnisock.ResultReady})
		}
		return a.cniAnswer(req, &cniVerdict{err: "the agent has no record of this sandbox"})
	}
	return a.cniAnswer(req, &cniVerdict{err: "unknown operation " + req.Op})
}

// cniAdd records the sandbox and waits up to cniHold for its pod's
// verdict (§8.1).
func (a *Agent) cniAdd(req cnisock.Request, sb *cniSandbox) (resp cnisock.Response) {
	start := time.Now()
	defer func() {
		result := resp.Result
		if resp.Error != "" {
			result = "error"
		}
		cniAddSeconds.WithLabelValues(result).Observe(time.Since(start).Seconds())
	}()
	a.sandboxes.Store(req.ContainerID, sb)
	if req.Namespace == metav1.NamespaceSystem || req.Namespace == a.namespace {
		// Never held (D35); the agent attaches the pod once it knows it.
		a.add(keyPods, false)
		return a.cniAnswer(req, &cniVerdict{result: cnisock.ResultPass})
	}
	w := &waiter{namespace: req.Namespace, name: req.Name, uid: req.UID, ips: sb.ips, done: make(chan struct{}),
		unseenUntil: start.Add(a.cniUnseen), hint: req.HostIfindex, seq: a.readSeq.Load(), duringFull: a.fullRunning.Load()}
	a.waiters.Store(req.ContainerID, w)
	defer a.waiters.Delete(req.ContainerID)
	a.add(keyPods, false)
	a.add(keyCNI, false)
	// Decided again when an unseen pod's wait ends.
	unseen := time.AfterFunc(a.cniUnseen, func() { a.add(keyCNI, false) })
	defer unseen.Stop()
	t := time.NewTimer(a.cniHold)
	defer t.Stop()
	select {
	case <-w.done:
	case <-t.C:
	}
	v := w.verdict.Load()
	if v == nil {
		v = &cniVerdict{err: "the pod's egress isn't in place yet; kubelet retries"}
	}
	if w.duringFull && w.waited.Load() && v.err == "" {
		addWaitedFull.Inc()
	}
	return a.cniAnswer(req, v)
}

// cniAnswer is v as a response, counted and logged.
func (a *Agent) cniAnswer(req cnisock.Request, v *cniVerdict) cnisock.Response {
	result := v.result
	if v.err != "" {
		result = "error"
	}
	op := req.Op
	if !slices.Contains(cniOps[:3], op) {
		op = "other" // the label stays bounded whatever the plugin sends
	}
	cniRequests.WithLabelValues(op, result).Inc()
	kv := []interface{}{"op", "egressCNI", "node", a.node, "request", req.Op, "pod", req.Namespace + "/" + req.Name,
		"sandbox", req.ContainerID, "result", result}
	if v.err != "" {
		logging.Info(a.logger, append(kv, "error", v.err)...)
		return cnisock.Response{Error: v.err}
	}
	if v.probe {
		logging.Info(a.logger, append(kv, "msg", "asking the plugin for the stage probe")...)
		return cnisock.Response{Result: v.result, Probe: true, Gate: v.gate}
	}
	switch {
	case result == cnisock.ResultHeld:
		logging.Info(a.logger, append(kv, "msg", "its slice isn't ready: its traffic leaving the cluster is dropped until it is")...)
	case v.note != "":
		logging.Info(a.logger, append(kv, "msg", v.note)...)
	default:
		logging.Debug(a.logger, kv...)
	}
	return cnisock.Response{Result: v.result}
}

// syncCNI decides each waiting ADD from the pod-node state and the pod
// devices the datapath last tagged. Queue goroutine only.
func (a *Agent) syncCNI() {
	s, pn := a.on, a.podnode
	if s == nil || !s.synced.Load() || pn == nil {
		return
	}
	tv := a.tags.Load()
	a.syncRecords(s, pn)
	c := a.capability.Load()
	a.waiters.Range(func(k, v any) bool {
		w := v.(*waiter)
		st := pn.pods[w.namespace+"/"+w.name]
		if a.stageGated(st, k.(string)) {
			return true // decided again when the stage is known or installed
		}
		verdict := cniDecide(s, pn, c, tv, w)
		if verdict == nil && st.selected {
			w.waited.Store(true) // for its tag
		}
		w.set(a.askProbe(k.(string), st, verdict))
		return true
	})
	a.probeRunning(pn, tv)
}

// sandboxUID is the UID kubelet gives pod's sandboxes (the CNI's
// K8S_POD_UID). A static pod's is its manifest hash, which its mirror pod
// in the API carries in the config.mirror annotation; the mirror pod's
// own UID is another.
func sandboxUID(pod *corev1.Pod) string {
	if h := pod.Annotations[corev1.MirrorPodAnnotationKey]; h != "" {
		return h
	}
	return string(pod.UID)
}

// cniDecide is w's verdict (§8.1): ready once a selected pod's slot and
// classifier are installed; held or passed meanwhile, as its policies'
// failure policy says; nil until its device carries what the plan wants.
func cniDecide(s *session, pn *podNode, c *purelbv2.EgressCapability, tv *tagView, w *waiter) *cniVerdict {
	key := w.namespace + "/" + w.name
	obj, ok, _ := s.pods.GetByKey(key)
	pod, isPod := obj.(*corev1.Pod)
	seen := ok && isPod && (w.uid == "" || sandboxUID(pod) == w.uid)
	st, planned := pn.pods[key]
	// A pod the cache has but the plan doesn't (the plan ran before the
	// pod reached the cache), or planned as another pod of its name, waits
	// as one not seen yet: its plan is queued, and queues this decision.
	if !seen || !planned || st.uid != sandboxUID(pod) {
		switch {
		case pn.failClosedNS[w.namespace]:
			return nil // not planned yet, and may be one a FailClosed policy selects
		case pn.policyNS[w.namespace] && time.Now().Before(w.unseenUntil):
			return nil // not planned yet: a moment for the pod watch and the plan
		case pn.policyNS[w.namespace]:
			return &cniVerdict{result: cnisock.ResultPass, final: true,
				note: "the pod isn't planned yet: it starts unclassified, and is classified once it is"}
		case !seen:
			return &cniVerdict{result: cnisock.ResultPass, final: true}
		}
		return &cniVerdict{result: cnisock.ResultReady, final: true} // no policy covers its namespace
	}
	if !st.selected {
		return &cniVerdict{result: cnisock.ResultReady, final: true}
	}
	if c == nil {
		return nil // the datapath's first probe is still running
	}
	if !c.EgressCapable {
		// Its device isn't tagged here, so a pod a FailClosed policy
		// selects never starts, whether or not its slot is Active.
		if st.hold || st.failClosed {
			return &cniVerdict{err: "this node can't run egress, and a FailClosed policy selects the pod (D29)", final: true}
		}
		return &cniVerdict{result: cnisock.ResultPass, final: true}
	}
	if len(w.ips) == 0 {
		// Neither the primary's result nor the pod's interface gave an
		// address (#25), so no tag can be checked: never Ready. A pod a
		// FailClosed policy selects doesn't start; another starts
		// unclassified and is classified once the API shows its address.
		if st.hold || st.failClosed {
			return &cniVerdict{err: "the pod has no address to classify: neither the primary CNI's result nor the pod's interface has one, and a FailClosed policy selects it", final: true}
		}
		return &cniVerdict{result: cnisock.ResultPass, final: true,
			note: "the pod has no address yet: it starts unclassified, and is classified once the API shows its address"}
	}
	for _, ip := range w.ips {
		if !tv.ready(ip, st.podSet, st.hold, w) {
			return nil
		}
	}
	switch {
	case st.hold:
		// Held until its slot is Active; for good when it has no pod-set
		// (the slot budget is exhausted).
		return &cniVerdict{result: cnisock.ResultHeld, final: !st.pending}
	case st.pending:
		return &cniVerdict{result: cnisock.ResultPass}
	}
	return &cniVerdict{result: cnisock.ResultReady, final: true}
}

// sandboxInput is what the plugin reported, for planPodNode: the
// addresses of pods with a live sandbox, the pods whose sandboxes were
// all deleted, and the host-side device a live sandbox's ADD named, each
// matched to its pod by UID (a pod recreated under the
// same name is another). Records of deleted sandboxes whose addresses
// their pod no longer has, or of pods the API no longer has, are dropped.
// Queue goroutine only.
func (a *Agent) sandboxInput(pods []*corev1.Pod) (map[string][]netip.Addr, map[string]bool, map[string]podHint) {
	byUID, byName := map[string]*corev1.Pod{}, map[string]*corev1.Pod{}
	for _, p := range pods {
		byUID[sandboxUID(p)], byName[p.Namespace+"/"+p.Name] = p, p
	}
	ips, ended, devs := map[string][]netip.Addr{}, map[string]bool{}, map[string]podHint{}
	// live: pods with a live sandbox, whether or not it reported addresses.
	live := map[string]bool{}
	a.sandboxes.Range(func(k, v any) bool {
		sb := v.(*cniSandbox)
		name := sb.namespace + "/" + sb.name
		pod, ok := byUID[sb.uid]
		if sb.uid == "" {
			pod, ok = byName[name]
		}
		if sb.deleted && (!ok || !slices.ContainsFunc(podIPs(pod), func(ip netip.Addr) bool { return slices.Contains(sb.ips, ip) })) {
			a.sandboxes.Delete(k)
			return true
		}
		switch {
		case !ok:
			// A live sandbox of a pod not seen yet: its informer event
			// plans it.
		case sb.deleted:
			if !live[name] {
				ended[name] = true
			}
		default:
			live[name] = true
			// A sandbox that reported no address leaves the pod's
			// addresses to the API (#25): an empty entry here would
			// replace them, and the pod would never be tagged.
			if len(sb.ips) > 0 {
				ips[name] = append(ips[name], sb.ips...)
			}
			if h := devs[name]; sb.hostIfindex > 0 && !sb.added.Before(h.at) {
				devs[name] = podHint{dev: sb.hostIfindex, mac: sb.mac, at: sb.added}
			}
			delete(ended, name)
		}
		return true
	})
	return ips, ended, devs
}
