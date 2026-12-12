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
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/logging"
)

// The pod pass (fast-path design rev 3, section 4): a pod's device tagged
// without a full apply, when nothing but the pods changed. A full apply
// starts and stops a session's pods, finds the devices of pods no ADD
// named, and repairs; a pod pass tags the pods whose ADDs named their
// devices, as soon as their ADDs arrive. Datapath goroutine only.

// podWork is what w's pods need of the datapath that it hasn't tagged:
// the pods a pod pass can tag, each with the device to read (the one its
// ADD named, else the one it is tagged on); search: a pod whose device
// only a full apply's search can find (no ADD named it, or the one named
// was found without its address); gone: a tagged address no pod has now.
func (a *Agent) podWork(st *dpState, w *dpWant) (pods []dpPod, search, gone bool) {
	if !w.podsKnown || st.objs == nil {
		return nil, false, false
	}
	// An ADD is answered from a device read begun after it arrived
	// (tagView.ready): its pod's tag, older, is read again.
	waiting := a.waitingSeqs()
	planned := map[netip.Addr]bool{}
	var first []dpPod // with an ADD waiting: tagged first
	for _, p := range w.pods {
		ips := podAddrs(p)
		need, stale := false, false
		for _, ip := range ips {
			planned[ip] = true
			t, ok := st.tagged[ip]
			switch {
			case !ok || t.PodSet != p.podSet || t.Hold != p.hold:
				need = true
			case p.dev > 0 && st.tagDevs[ip].Ifindex != p.dev && !st.disproved[p.dev]:
				need = true
			}
			if s, ok := waiting[ip]; ok && st.tagSeq[ip] <= s {
				need, stale = true, true
			}
		}
		if !need {
			continue
		}
		switch {
		case p.dev > 0 && !st.disproved[p.dev]:
		case len(ips) > 0 && st.tagDevs[ips[0]].Ifindex > 0:
			p.dev = st.tagDevs[ips[0]].Ifindex
		default:
			search = true
			continue
		}
		if stale {
			first = append(first, p)
		} else {
			pods = append(pods, p)
		}
	}
	for ip := range st.tagged {
		if !planned[ip] {
			gone = true
			break
		}
	}
	return append(first, pods...), search, gone
}

// waitingSeqs are, for each pod address an ADD waits for, the newest such
// ADD's device-read number: its tag must rest on a later read
// (tagView.ready). Datapath goroutine only.
func (a *Agent) waitingSeqs() map[netip.Addr]uint64 {
	waiting := map[netip.Addr]uint64{}
	a.waiters.Range(func(_, v any) bool {
		wt := v.(*waiter)
		for _, ip := range wt.ips {
			waiting[ip] = max(waiting[ip], wt.seq)
		}
		return true
	})
	return waiting
}

// podAddrs are p's addresses.
func podAddrs(p dpPod) []netip.Addr {
	var out []netip.Addr
	for _, ip := range []netip.Addr{p.v4, p.v6} {
		if ip.IsValid() {
			out = append(out, ip)
		}
	}
	return out
}

// podPass tags pods (podWork's), each as soon as it is: its device read
// (the peer must hold every one of its addresses), the pods' by-source
// elements in the table (every pod's of the plan, in one transaction,
// before any pod is tagged), its pod_devs entry, PodBySrc for the node's
// first netkit pod, and pl_pod_tag attached; then its tag published. It
// reports a shortfall (a pod it couldn't tag that a full apply may: the
// device without the pod's address, or an error) and an error that
// leaves the table's state unknown.
func (a *Agent) podPass(st *dpState, w dpWant, pods []dpPod, gone bool) (short bool, err error) {
	if err := a.podElements(st, w); err != nil {
		return true, err
	}
	defer func() {
		if gone && err == nil {
			err = a.untagGone(st, w)
		}
	}()
	for _, p := range pods {
		ok, err := a.tagPod(st, p)
		if err != nil {
			passFallbacks.WithLabelValues("error").Inc()
			logging.Info(a.logger, "op", "egressPods", "node", a.node, "pod", p.name, "device", p.dev, "error", err,
				"msg", "the pod pass couldn't tag the pod; a full apply follows")
		}
		short = short || !ok
	}
	return short, nil
}

// podElements brings the table's by-source elements to w's plan: a pod
// pass changes nothing else of the table, and the next full apply finds it
// as it would have written it (st.table is replaced, never changed: its
// maps are shared with the plan).
func (a *Agent) podElements(st *dpState, w dpWant) error {
	if st.ebpf || st.table == nil || st.table.Pods == nil || w.stage == nil {
		return nil
	}
	if err := a.openNft(st); err != nil {
		return err
	}
	next := *st.table.Pods
	if next.SourceIP {
		next.Pods, next.Backstop = w.stage.Pods, nil
	} else {
		next.Pods, next.Backstop = nil, w.stage.Backstop
	}
	changed, err := datapath.SyncPodElements(st.nft, *st.table.Pods, next)
	if err != nil {
		// What the kernel has is unknown now: read back and rewritten.
		a.dropNft(st)
		a.checkTable.Store(true)
		return fmt.Errorf("writing the pods' table elements: %w", err)
	}
	if changed {
		t := *st.table
		t.Pods = &next
		st.table = &t
		if !next.SourceIP && len(next.Backstop) > 0 {
			a.checkUntagged(st)
		}
	}
	return nil
}

// tagPod tags p on device p.dev and publishes it; false when it couldn't.
func (a *Agent) tagPod(st *dpState, p dpPod) (bool, error) {
	var facts *datapath.LinkFacts
	if f, ok := a.devFacts.Load(p.dev); ok {
		lf := f.(datapath.LinkFacts)
		facts = &lf
	}
	dev, peer, seq, err := st.podDevs.ReadOne(st.nl, p.dev, facts, p.mac)
	if err != nil && !errors.Is(err, datapath.ErrPodDeviceGone) {
		return false, err
	}
	ips := podAddrs(p)
	// Gone, not a pod's device, or without the pod's address: the hint is
	// wrong (or stale), and only a full apply's search finds the device.
	if err != nil || !slices.ContainsFunc(ips, func(ip netip.Addr) bool { return slices.Contains(peer, ip) }) {
		if st.disproved == nil {
			st.disproved = map[int]bool{}
		}
		st.disproved[p.dev] = true
		passFallbacks.WithLabelValues("device").Inc()
		logging.Debug(a.logger, "op", "egressPods", "node", a.node, "pod", p.name, "device", p.dev,
			"msg", "the device the pod's ADD named doesn't hold its address; a full apply searches")
		return false, nil
	}
	for _, ip := range ips {
		if !slices.Contains(peer, ip) {
			passFallbacks.WithLabelValues("families").Inc()
			return false, nil // not every family there yet: the full apply follows
		}
	}
	// The pod's earlier device (a sandbox recreated) loses the pod.
	for _, ip := range ips {
		if old, ok := st.tagDevs[ip]; ok && old.Ifindex != dev.Ifindex {
			if err := st.objs.DeletePodDev(old.Ifindex); err != nil {
				return false, err
			}
		}
	}
	pd := datapath.PodDev{V4: p.v4, V6: p.v6, PodSet: p.podSet, Hold: p.hold, MAC: dev.MAC}
	if err := st.objs.SetPodDev(dev.Ifindex, pd); err != nil {
		return false, err
	}
	if dev.Kind == "netkit" && !st.podBySrc {
		// pl_pod_out finds netkit pods by source address (measured).
		st.podBySrc, st.config.PodBySrc = true, true
		if err := st.objs.SetConfig(st.config); err != nil {
			return false, err
		}
	}
	name := podTagPrefix + dev.Name
	if l, ok := st.links[name]; ok && st.linkIfs[name] != dev.Ifindex {
		// The name's earlier device (a pod recreated under it).
		_ = detach(l)
		delete(st.links, name)
		delete(st.linkIfs, name)
		delete(st.linkAt, name)
		delete(st.linkChecks, name)
	}
	if _, ok := st.links[name]; !ok {
		l, err := attachPodTag(st, name, dev)
		if err != nil {
			return false, fmt.Errorf("attaching %s: %w", name, err)
		}
		st.links[name], st.linkIfs[name], st.linkAt[name] = l, dev.Ifindex, a.now()
		delete(st.linkChecks, name)
	}
	for _, ip := range ips {
		st.tagged[ip], st.tagDevs[ip], st.tagSeq[ip] = pd, dev, seq
		st.podIPs[ip] = true // its flows are deleted when it goes
	}
	if st.byPass == nil {
		st.byPass = map[int]datapath.PodDev{}
	}
	st.byPass[dev.Ifindex] = pd
	podsTagged.WithLabelValues(runPod.String()).Inc()
	st.lastPodPass = a.now()
	a.publishTags(st)
	return true, nil
}

// untagGone lets go of the pods no longer planned: each device that
// carries none of the plan's addresses loses its pod_devs entry, and the
// gone addresses their tags. Their flows are deleted by the flows' sync
// (flowsOwed); the program stays on the device until the device goes.
func (a *Agent) untagGone(st *dpState, w dpWant) error {
	planned := map[netip.Addr]bool{}
	for _, p := range w.pods {
		for _, ip := range podAddrs(p) {
			planned[ip] = true
		}
	}
	keep, drop := map[int]bool{}, map[int][]netip.Addr{}
	for ip, d := range st.tagDevs {
		if planned[ip] {
			keep[d.Ifindex] = true
		} else {
			drop[d.Ifindex] = append(drop[d.Ifindex], ip)
		}
	}
	for ifindex, ips := range drop {
		if !keep[ifindex] {
			if err := st.objs.DeletePodDev(ifindex); err != nil {
				return err
			}
		}
		for _, ip := range ips {
			delete(st.tagged, ip)
			delete(st.tagDevs, ip)
			delete(st.tagSeq, ip)
		}
	}
	st.flowsOwed = true
	a.publishTags(st)
	return nil
}

// flowsEvery is how often at most a pod pass syncs the flows with the
// pods gone (deleting theirs, counting drains).
const flowsEvery = time.Second

// runPodPass runs a pod pass for pods and the pods gone, then owes what
// it was owed and whatever it fell short of: the full apply follows (a
// refresh owed waits for the pods, not they for it). The gone pods' flows
// are deleted after the tags went out, at most once a second.
func (a *Agent) runPodPass(w dpWant, pods []dpPod, gone bool, owed uint32) {
	st := a.dp
	if a.dropGoneDevs(st) {
		a.publishTags(st)
	}
	if len(pods) > 0 || gone {
		start := a.now()
		short, err := a.podPass(st, w, pods, gone)
		runSeconds.WithLabelValues(runPod.String()).Observe(a.now().Sub(start).Seconds())
		if err != nil {
			logging.Info(a.logger, "op", "egressPods", "node", a.node, "error", err, "msg", "the pod pass failed; a full apply follows")
		}
		if err != nil || short {
			owed |= oweFallback
		}
		logging.Debug(a.logger, "op", "egressPods", "node", a.node, "pods", len(pods), "short", short,
			"duration", a.now().Sub(start).String(), "msg", "pod pass")
		if err == nil {
			st.applied = &w
		}
	} else {
		st.applied = &w // the same plan: its pods are tagged as planned
	}
	if st.flowsOwed && w.podsKnown {
		if wait := flowsEvery - a.now().Sub(st.flowsAt); wait > 0 {
			if !st.flowsTimer {
				st.flowsTimer = true
				time.AfterFunc(wait, func() { a.add(keyDatapath, false) })
			}
		} else {
			if st.ebpf {
				a.syncNat(st, w)
			} else {
				a.syncConntrack(st, w)
			}
			st.flowsOwed, st.flowsAt, st.flowsTimer = false, a.now(), false
		}
	}
	a.headChecks(st)
	if owed != 0 {
		a.owed.Or(owed)
		a.add(keyDatapath, false)
	}
}

// reconcileHold is how long after a pod pass the reconcile's full apply
// waits, and how often it looks again while an ADD waits.
const reconcileHold = 2 * time.Second

// holdReconcile holds a full apply owed only for the periodic reconcile
// while an ADD waits, a pod pass ran in the last reconcileHold, or a pod is
// starting on this node (trackStarting; user 2026-11-24: measured, a
// reconcile started between a burst's pods being bound and their ADDs ran
// 1.6-1.8 s into the burst, and its ADDs waited for it): owed again, and
// looked at again shortly. Pods don't wait for
// the reconcile; it waits for them, at most one more period.
func (a *Agent) holdReconcile(owed uint32, causes []string) bool {
	if owed != oweReconcile || len(causes) != 1 || !a.reconcileWaits() {
		return false
	}
	a.waitReconcile(owed)
	return true
}

// deferReconcile is owed without the reconcile when it comes with another
// cause while it would wait for the pods on its own (reconcileWaits): the
// other cause runs now, and the reconcile, with its read of every device,
// still waits (user 2026-11-25: a CNI re-sending its routes during a burst
// made a full apply that read every device). The reconcile alone is left
// to holdReconcile. Datapath goroutine only.
func (a *Agent) deferReconcile(owed uint32) uint32 {
	if owed&oweReconcile == 0 || owed == oweReconcile || !a.reconcileWaits() {
		return owed
	}
	a.waitReconcile(oweReconcile)
	return owed &^ oweReconcile
}

// fullReads asks a full apply that runs the reconcile to read every pod
// device and check every link's place (rescanDevs), and to read the table
// back for element deletions no event names (checkTable). Datapath
// goroutine only.
func (a *Agent) fullReads(owed uint32) {
	if owed&oweReconcile != 0 {
		a.rescanDevs.Store(true)
		a.checkTable.Store(true)
	}
}

// waitReconcile owes owed again and wakes the runner after reconcileHold.
// Datapath goroutine only.
func (a *Agent) waitReconcile(owed uint32) {
	a.owed.Or(owed)
	time.AfterFunc(reconcileHold, func() { a.add(keyDatapath, false) })
}

// reconcileWaits reports whether the reconcile's full apply waits for the
// pods: an ADD waiting, a pod pass within reconcileHold, or pods starting;
// at most one reconcile period, after which it runs. Datapath goroutine
// only.
func (a *Agent) reconcileWaits() bool {
	waiting := false
	a.waiters.Range(func(_, _ any) bool { waiting = true; return false })
	now := a.now()
	passed := now.Sub(a.dp.lastPodPass) < reconcileHold
	starting := now.UnixNano() < a.startingUntil.Load()
	if !waiting && !passed && !starting {
		a.dp.reconcileHeld = time.Time{}
		return false
	}
	if a.dp.reconcileHeld.IsZero() {
		a.dp.reconcileHeld = now
	} else if now.Sub(a.dp.reconcileHeld) >= reconcileInterval {
		a.dp.reconcileHeld = time.Time{}
		return false // held a whole period: it runs now
	}
	logging.Debug(a.logger, "op", "egressDatapath", "node", a.node, "addsWaiting", waiting, "podPassed", passed,
		"podsStarting", starting, "since", a.dp.reconcileHeld.Format(time.RFC3339Nano), "msg", "the reconcile's full apply waits for the pods")
	return true
}

// startingFor is how long after it is first seen without an address a pod
// counts as starting: one stuck longer (a failing sandbox, a FailClosed pod
// refused) is not a burst, and doesn't hold every reconcile.
const startingFor = reconcileInterval

// trackStarting publishes until when this node has a pod starting: bound
// here, with a network sandbox to come (not hostNetwork), not terminating,
// Pending and without an address, first seen less than startingFor ago.
// The agent sees a pod when it is bound, before its sandbox and CNI ADD, so
// the reconcile waits for a burst it knows is coming (holdReconcile). Queue
// goroutine only.
func (a *Agent) trackStarting(s *session, pods []*corev1.Pod) {
	now, live := a.now(), map[types.UID]bool{}
	var until time.Time
	for _, p := range pods {
		if p.Spec.HostNetwork || p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodPending || len(p.Status.PodIPs) > 0 {
			continue
		}
		live[p.UID] = true
		seen, ok := s.firstSeen[p.UID]
		if !ok {
			seen = now
			s.firstSeen[p.UID] = now
		}
		if end := seen.Add(startingFor); end.After(now) && end.After(until) {
			until = end
		}
	}
	for uid := range s.firstSeen {
		if !live[uid] {
			delete(s.firstSeen, uid)
		}
	}
	if until.IsZero() {
		a.startingUntil.Store(0)
		return
	}
	a.startingUntil.Store(until.UnixNano())
}

// podDevEvent takes a pod device's link event: its facts kept, for a pod
// pass to read the device without reading it, or, deleted, the datapath
// poked to let it go. A new device needs nothing: its pod's ADD names it.
// Link watch goroutine.
func (a *Agent) podDevEvent(u netlink.LinkUpdate) {
	at := u.Link.Attrs()
	if u.Header.Type == unix.RTM_DELLINK {
		a.devFacts.Delete(at.Index)
		a.goneDevs.Store(at.Index, true)
		a.runner.poke()
		return
	}
	if at.NetNsID >= 0 && at.ParentIndex > 0 {
		a.devFacts.Store(at.Index, datapath.LinkFacts{Name: at.Name, Kind: u.Link.Type(), NsID: at.NetNsID, Peer: at.ParentIndex})
	}
}

// runIdle is the datapath goroutine's work when poked with nothing
// submitted: devices gone, chain checks due, flows to sync, against the
// plan last applied.
func (a *Agent) runIdle() {
	if st := a.dp; st.applied != nil && st.objs != nil {
		a.runPodPass(*st.applied, nil, false, 0)
	}
	a.publishDue(a.dp)
}

// dropGoneDevs lets go of the pod devices deleted (podDevEvent): their
// links closed and unpinned (the kernel detached them), their entries and
// tags removed. A device no link or tag names was another's (a peer moved
// out). It reports whether it untagged any.
func (a *Agent) dropGoneDevs(st *dpState) bool {
	gone := map[int]bool{}
	a.goneDevs.Range(func(k, _ any) bool {
		a.goneDevs.Delete(k)
		gone[k.(int)] = true
		return true
	})
	if len(gone) == 0 {
		return false
	}
	for name, ifindex := range st.linkIfs {
		if gone[ifindex] && strings.HasPrefix(name, podTagPrefix) {
			_ = st.links[name].Unpin()
			_ = st.links[name].Close()
			delete(st.links, name)
			delete(st.linkIfs, name)
			delete(st.linkAt, name)
			delete(st.linkChecks, name)
		}
	}
	untagged := false
	for ip, d := range st.tagDevs {
		if gone[d.Ifindex] {
			delete(st.tagged, ip)
			delete(st.tagDevs, ip)
			delete(st.tagSeq, ip)
			untagged = true
		}
	}
	for ifindex := range gone {
		_ = st.objs.DeletePodDev(ifindex)
	}
	return untagged
}

// headCheckAt are when, after pl_pod_tag is attached, its place at its
// chain's head is checked: a CNI attaches its own programs while it sets
// the pod up, after the device appears (Calico eBPF after the ADD). Each
// check is one query the kernel takes RTNL for; after the last, only the
// reconcile's full pass checks.
var headCheckAt = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute}

// headDue reports whether link name has a check due.
func (a *Agent) headDue(st *dpState, name string) bool {
	n := st.linkChecks[name]
	return n < len(headCheckAt) && !a.now().Before(st.linkAt[name].Add(headCheckAt[n]))
}

// headChecked notes link name checked: every check due so far is done.
func (a *Agent) headChecked(st *dpState, name string) {
	since := a.now().Sub(st.linkAt[name])
	n := 0
	for n < len(headCheckAt) && headCheckAt[n] <= since {
		n++
	}
	if st.linkChecks == nil {
		st.linkChecks = map[string]int{}
	}
	st.linkChecks[name] = n
}

// attachPodTag attaches pl_pod_tag to pod device d as link name: at the
// tcx chain's head, or as the netkit peer's program.
func attachPodTag(st *dpState, name string, d datapath.PodDevice) (link.Link, error) {
	if d.Kind == "netkit" {
		return datapath.AttachNetkitPeer(st.pinDir, name, d.Ifindex, st.objs.PlPodTag)
	}
	return datapath.AttachTCX(st.pinDir, name, d.Ifindex, st.objs.PlPodTag, ebpf.AttachTCXIngress, nil)
}

// headChecks runs the chain checks due (lowest priority: after a pass's
// tags went out): a link another program went ahead of is attached again
// at the head. Then the next check is timed.
func (a *Agent) headChecks(st *dpState) {
	for _, name := range slices.Sorted(maps.Keys(st.links)) {
		if !strings.HasPrefix(name, podTagPrefix) || !a.headDue(st, name) {
			continue
		}
		d, ok := st.podDevs.Device(st.linkIfs[name])
		if !ok {
			continue
		}
		if podTagAtHead(st, d) {
			a.headChecked(st, name)
			continue
		}
		a.reattaching(name, d.Ifindex)
		podRepairs.WithLabelValues("overtaken").Inc()
		_ = detach(st.links[name])
		delete(st.links, name)
		l, err := attachPodTag(st, name, d)
		if err != nil {
			delete(st.linkIfs, name)
			delete(st.linkAt, name)
			delete(st.linkChecks, name)
			logging.Info(a.logger, "op", "egressPods", "node", a.node, "link", name, "error", err,
				"msg", "attaching pl_pod_tag again failed; a full apply follows")
			a.owe(oweFallback)()
			continue
		}
		st.links[name], st.linkAt[name] = l, a.now()
		delete(st.linkChecks, name)
	}
	a.armChecks(st)
}

// armChecks times the next chain check due, poking the datapath then.
func (a *Agent) armChecks(st *dpState) {
	var next time.Time
	for name := range st.links {
		if n := st.linkChecks[name]; strings.HasPrefix(name, podTagPrefix) && n < len(headCheckAt) {
			if at := st.linkAt[name].Add(headCheckAt[n]); next.IsZero() || at.Before(next) {
				next = at
			}
		}
	}
	if next.IsZero() {
		return
	}
	wait := max(next.Sub(a.now()), 0)
	if st.checkTimer == nil {
		st.checkTimer = time.AfterFunc(wait, a.runner.poke)
	} else {
		st.checkTimer.Reset(wait)
	}
}
