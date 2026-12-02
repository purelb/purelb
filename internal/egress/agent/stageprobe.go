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
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/nftables"

	"purelb.io/internal/egress/cnisock"
	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/logging"
)

// The stage probe (design 6.1; user decision 2026-11-02): at the first
// ADD after the agent starts of a selected pod pl_pod_tag tags, the
// plugin sends a UDP datagram per pod family from the pod's network
// namespace, and the agent reads where its table saw it. Until then the
// node classifies by source address.

// probeTimeout is how long a sandbox asked to probe has to report; then
// the next one is asked (a plugin too old to probe never reports).
const probeTimeout = 30 * time.Second

// probeSettle bounds watching the counters after the plugin's report: a
// datagram can wait seconds for its first hop's neighbour (a node's first
// pod after boot, IPv6: found on a test cluster). The plugin is
// answered at once and the counters are watched in the background (user
// decision 2026-11-03).
var probeSettle = 10 * time.Second

// stageInstallWait bounds a FailClosed pod's wait for the eBPF stage's install
// once the probe has found it needed.
const stageInstallWait = 5 * time.Second

const probePoll = 50 * time.Millisecond

// stageResult is what this session's probe found.
type stageResult struct {
	stage  string // cnisock.Stage*
	detail string
}

// probeTicket is the sandbox asked to probe, and when; result is what its
// report's counters showed, for the queue goroutine to take (settled).
type probeTicket struct {
	container string
	// pod is the pod probed when the agent sent the probe as it
	// (probeRunning); "" for the plugin's, whose sandbox names it.
	pod string
	at  time.Time
	// failClosed: the pod asked is one a FailClosed policy selects, and its
	// ADD waits for the result (user decision 2026-11-03).
	failClosed bool
	// base are the probe's counters when it was asked, before the plugin
	// sent anything: the counters count for the whole session, and a probe
	// asked again (an inconclusive one) is judged by its own datagrams.
	base     map[string]datapath.ProbeCount
	done     chan struct{}
	reported atomic.Bool
	result   atomic.Pointer[stageResult]
	failed   atomic.Bool
}

// askProbe adds the probe request to v, an ADD's final ready verdict for
// the pod st, when the node has no stage yet and no sandbox is probing:
// the pod must have a pod-set id (it is selected, and pl_pod_tag tags it)
// and no hold (which would drop the probe). Queue goroutine only.
func (a *Agent) askProbe(container string, st podState, v *cniVerdict) *cniVerdict {
	if v == nil || !v.final || v.result != cnisock.ResultReady || st.podSet == 0 || st.hold ||
		a.stage.Load() != nil {
		return v
	}
	// The sandbox asked may ask again (its ADD retried, the answer lost);
	// another waits until the one asked is overdue.
	now := a.now()
	if t := a.prober.Load(); t != nil && t.container != container && now.Sub(t.at) < probeTimeout {
		return v
	}
	// Unreadable (no table yet): judged by the counts themselves, as the
	// session's first probe can be.
	base, _ := a.probeCounts()
	a.prober.Store(&probeTicket{container: container, at: now, failClosed: st.failClosed, base: base, done: make(chan struct{})})
	asked := *v
	asked.probe, asked.gate = true, st.failClosed
	return &asked
}

// probeRunning probes the node's stage as a running pod's when no ADD
// will ask the plugin (user decision 2026-11-21): a node whose selected
// pods were all running before a policy selected them never sees one, and
// it would keep the netfilter stage, which a CNI can route around (Calico
// eBPF with natOutgoing off left a FailClosed pod untranslated; found on a
// test cluster). The pod is selected, has a pod-set id and no hold, its
// devices are tagged as planned, and no ADD of it waits (that ADD asks the
// plugin); its device is a veth, since the frames skip a netkit peer's
// programs (netkit pods are held instead, planPodNode). One at a time, and
// after a failure not again for probeTimeout. Queue goroutine only.
func (a *Agent) probeRunning(pn *podNode, tv *tagView) {
	if a.stage.Load() != nil || a.prober.Load() != nil || a.injectProbe == nil || a.now().Before(a.injectAfter) {
		return
	}
	var tagged map[netip.Addr]datapath.PodDev
	var devs map[netip.Addr]datapath.PodDevice
	if tv != nil {
		tagged, devs = tv.tagged, tv.devs
	}
	waiting := map[string]bool{}
	a.waiters.Range(func(_, v any) bool {
		w := v.(*waiter)
		waiting[w.namespace+"/"+w.name] = true
		return true
	})
	for _, key := range slices.Sorted(maps.Keys(pn.pods)) {
		st := pn.pods[key]
		if !st.selected || st.podSet == 0 || st.hold || waiting[key] || len(st.ips) == 0 {
			continue
		}
		dev, ok := devs[st.ips[0]]
		for _, ip := range st.ips {
			d, has := tagged[ip]
			ok = ok && has && d.PodSet == st.podSet && !d.Hold && devs[ip].Kind == "veth" && devs[ip].Ifindex == dev.Ifindex
		}
		if !ok {
			continue
		}
		base, _ := a.probeCounts() // unreadable: judged by the counts themselves, as askProbe's
		t := &probeTicket{container: "agent:" + key, pod: key, at: a.now(), failClosed: st.failClosed, base: base,
			done: make(chan struct{})}
		a.prober.Store(t)
		a.injectAfter = a.now().Add(probeTimeout)
		logging.Info(a.logger, "op", "egressStageProbe", "node", a.node, "pod", key, "device", dev.Name,
			"msg", "probing the pod stage as a running pod's: no ADD will ask the plugin")
		go a.runInjected(t, key, dev, slices.Clone(st.ips))
		return
	}
}

// runInjected sends t's probe as the pod key's on dev and watches the
// counters as for the plugin's report. Its own goroutine.
func (a *Agent) runInjected(t *probeTicket, key string, dev datapath.PodDevice, ips []netip.Addr) {
	fams := map[string]bool{}
	for _, ip := range ips {
		fams[map[bool]string{true: "4", false: "6"}[ip.Is4()]] = true
	}
	if err := a.injectProbe(dev, ips); err != nil {
		logging.Info(a.logger, "op", "egressStageProbe", "node", a.node, "pod", key, "error", err,
			"msg", "sending the stage probe as a running pod's; tried again in 30 s, or at a selected pod's ADD")
		t.failed.Store(true)
		close(t.done)
		a.add(keyPods, false)
		return
	}
	t.reported.Store(true)
	a.settleProbe(t, key, fams)
}

// probeReport takes the plugin's report that it sent the probe from ips,
// on the socket's goroutine, and watches the counters in the background.
func (a *Agent) probeReport(req cnisock.Request, ips []netip.Addr) cnisock.Response {
	t := a.prober.Load()
	if t == nil || t.container != req.ContainerID {
		return a.cniAnswer(req, &cniVerdict{err: "the agent asked no stage probe of this sandbox"})
	}
	fams := map[string]bool{}
	for _, ip := range ips {
		fams[map[bool]string{true: "4", false: "6"}[ip.Is4()]] = true
	}
	if len(fams) == 0 {
		return a.cniAnswer(req, &cniVerdict{err: "the probe report names no pod address"})
	}
	if t.reported.CompareAndSwap(false, true) {
		go a.settleProbe(t, req.Namespace+"/"+req.Name, fams)
	}
	if t.failClosed && !a.awaitStage(t) {
		// Not admitted untranslated: the ADD fails, kubelet retries, and the
		// retry waits for the stage (stageGated).
		resp := a.cniAnswer(req, &cniVerdict{err: "this node's pod stage isn't in place yet; kubelet retries"})
		resp.Retry = true
		return resp
	}
	return a.cniAnswer(req, &cniVerdict{result: cnisock.ResultReady})
}

// awaitStage holds a FailClosed pod's probe report until the node's stage is
// known and, where it is the eBPF stage, installed, so the pod starts with its
// traffic translated (user decision 2026-11-03). Only until the node has its
// stage, so only the node's first selected pods ever wait, and never past
// probeSettle + stageInstallWait. It reports whether the pod may start.
func (a *Agent) awaitStage(t *probeTicket) bool {
	if t.done == nil {
		return true
	}
	select {
	case <-t.done:
	case <-time.After(probeSettle + stageInstallWait):
		return false
	}
	r := t.result.Load()
	if r == nil {
		return false // the counters couldn't be read: no stage known
	}
	if r.stage != cnisock.StageBypassed {
		return true
	}
	for deadline := time.Now().Add(stageInstallWait); !a.ebpfApplied.Load() && time.Now().Before(deadline); {
		time.Sleep(probePoll)
	}
	return a.ebpfApplied.Load()
}

// stageGated reports whether a FailClosed pod's ADD (st) waits for the node's
// stage: while it isn't known and another sandbox is probing, or it's the eBPF
// stage and not installed yet (user decision 2026-11-03). Queue goroutine only.
func (a *Agent) stageGated(st podState, container string) bool {
	if !st.selected || !st.failClosed {
		return false
	}
	r := a.stage.Load()
	if r == nil {
		// A ticket overdue holds nothing: its report was lost or never
		// sent, and askProbe lets this ADD take it over. Without that, a
		// node where only FailClosed pods start waited until the agent
		// restarted.
		t := a.prober.Load()
		return t != nil && t.container != container && a.now().Sub(t.at) < probeTimeout
	}
	return r.stage == cnisock.StageBypassed && !a.ebpfApplied.Load()
}

// settleProbe reads the probe's counters until every family probed is
// forwarded, or for probeSettle, and leaves the stage they show in t.
func (a *Agent) settleProbe(t *probeTicket, pod string, fams map[string]bool) {
	if t.done != nil {
		defer close(t.done)
	}
	var counts map[string]datapath.ProbeCount
	var err error
	for deadline := time.Now().Add(probeSettle); ; time.Sleep(probePoll) {
		if counts, err = a.probeCounts(); err == nil {
			counts = since(counts, t.base)
		}
		if err == nil && forwarded(counts, fams) || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		logging.Info(a.logger, "op", "egressStageProbe", "node", a.node, "pod", pod, "error", err,
			"msg", "reading the stage probe's counters; the next selected pod probes again")
		t.failed.Store(true)
	} else if r := stageOf(counts, fams); r.stage == "" {
		logging.Info(a.logger, "op", "egressStageProbe", "node", a.node, "pod", pod, "detail", r.detail,
			"msg", "stage probe inconclusive; the next selected pod probes again")
		t.failed.Store(true)
	} else {
		logging.Info(a.logger, "op", "egressStageProbe", "node", a.node, "pod", pod, "stage", r.stage,
			"detail", r.detail, "msg", "stage probe")
		t.result.Store(r)
	}
	a.add(keyPods, false) // the classification, and the capability and conditions
}

// settled takes the stage the asked sandbox's probe found, once its
// counters settled. Queue goroutine only, as stopSession, so a probe
// settling after its session stopped is dropped with its ticket.
func (a *Agent) settled() {
	t := a.prober.Load()
	if t == nil {
		return
	}
	if r := t.result.Load(); r != nil {
		a.stage.Store(r)
		a.prober.Store(nil)
		// Now, not at the next reconcile: the eBPF stage is what a FailClosed
		// pod's ADD is waiting for, and it isn't in the plan's comparison.
		a.add(keyDatapath, false)
		a.add(keyCNI, false)
	} else if t.failed.Load() {
		a.prober.Store(nil)
	}
}

// checkUntagged moves a node classifying by mark to source addresses once
// one of its FailClosed pods' new flows reached classify without
// pl_pod_tag's mark this session: the CNI now clears it (Calico's eBPF
// dataplane once it has finished starting after a boot, which the stage
// probe ran before; found on a test cluster). Those flows were classified
// by source address (Backstop); the other pods would leave unclassified.
// Datapath goroutine; the queue goroutine replans from the new stage.
func (a *Agent) checkUntagged(st *dpState) {
	got, err := datapath.Untagged(st.nft)
	if err != nil {
		logging.Debug(a.logger, "op", "egressStageProbe", "node", a.node, "error", err, "msg", "reading the untagged counters")
		return
	}
	if !markCleared(got, a.stage.Load()) {
		return
	}
	detail := fmt.Sprintf("FailClosed pods' new flows reached classify without pl_pod_tag's mark (IPv4 %d, IPv6 %d)", got["4"], got["6"])
	logging.Info(a.logger, "op", "egressStageProbe", "node", a.node, "stage", cnisock.StageSourceIP, "detail", detail,
		"msg", "the CNI clears pl_pod_tag's mark now: classifying every pod by source address")
	a.stage.Store(&stageResult{stage: cnisock.StageSourceIP, detail: detail})
	a.add(keyPods, false)
}

// markCleared reports whether a node at stage r classifying by mark has
// seen a FailClosed pod's new flow without pl_pod_tag's mark (untagged, by
// family, this session).
func markCleared(untagged map[string]uint64, r *stageResult) bool {
	return r != nil && r.stage == cnisock.StageMark && (untagged["4"] > 0 || untagged["6"] > 0)
}

// since is what each family counted after base (none where a counter went
// back: recreated, as at a session's first table write).
func since(counts, base map[string]datapath.ProbeCount) map[string]datapath.ProbeCount {
	sub := func(a, b uint64) uint64 {
		if a < b {
			return a
		}
		return a - b
	}
	out := map[string]datapath.ProbeCount{}
	for f, c := range counts {
		b := base[f]
		if c.Seen < b.Seen || c.Tagged < b.Tagged || c.Forwarded < b.Forwarded {
			b = datapath.ProbeCount{}
		}
		out[f] = datapath.ProbeCount{Seen: sub(c.Seen, b.Seen), Tagged: sub(c.Tagged, b.Tagged), Forwarded: sub(c.Forwarded, b.Forwarded)}
	}
	return out
}

func forwarded(counts map[string]datapath.ProbeCount, fams map[string]bool) bool {
	for f := range fams {
		if counts[f].Forwarded == 0 {
			return false
		}
	}
	return true
}

// stageOf is the stage the probe's counts show in the families probed:
// Mark when every probe datagram reached classify with pl_pod_tag's mark
// and was forwarded, SourceIP when one lost its mark, Bypassed when none
// was forwarded. One family forwarded and another not is no stage (""):
// both take the CNI's one path, so it is a datagram lost or late, and
// taken as Bypassed it left a netfilter node's FailClosed pods untranslated
// (user decision 2026-11-20).
func stageOf(counts map[string]datapath.ProbeCount, fams map[string]bool) *stageResult {
	var bypassed, untagged, seen []string
	for _, f := range []string{"4", "6"} {
		if !fams[f] {
			continue
		}
		c, name := counts[f], "IPv"+f
		seen = append(seen, fmt.Sprintf("%s %d/%d/%d", name, c.Seen, c.Tagged, c.Forwarded))
		switch {
		case c.Forwarded == 0:
			bypassed = append(bypassed, name)
		case c.Tagged == 0 || c.Tagged < c.Seen:
			untagged = append(untagged, name)
		}
	}
	detail := "seen/tagged/forwarded: " + strings.Join(seen, ", ")
	switch {
	case len(bypassed) > 0 && len(bypassed) < len(seen):
		return &stageResult{detail: strings.Join(bypassed, ", ") + " pod traffic never reached the forward hook, the other family's did (" +
			detail + ")"}
	case len(bypassed) > 0:
		return &stageResult{stage: cnisock.StageBypassed, detail: strings.Join(bypassed, ", ") +
			" pod traffic never reached the forward hook (" + detail + ")"}
	case len(untagged) > 0:
		return &stageResult{stage: cnisock.StageSourceIP, detail: strings.Join(untagged, ", ") +
			" pod traffic reached classify without pl_pod_tag's mark (" + detail + ")"}
	}
	return &stageResult{stage: cnisock.StageMark, detail: detail}
}

// readProbeCounts reads the probe's counters on a connection of its own.
func readProbeCounts() (map[string]datapath.ProbeCount, error) {
	c, err := nftables.New()
	if err != nil {
		return nil, err
	}
	return datapath.ProbeCounts(c)
}
