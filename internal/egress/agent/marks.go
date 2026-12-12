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
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/google/nftables"
	"github.com/prometheus/client_golang/prometheus"

	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

var (
	markMoves = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "mark_moves_total",
		Help: "Moves of an unset markField to another mark byte, away from one the node's other rules use (D18).",
	})
	markConflict = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "mark_conflict",
		Help: "1 while the node's other netfilter rules use egress's mark byte (MarkConflict), else 0.",
	})
	forwardBlocked = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "forward_blocked",
		Help: "1 while the node's pods' new flows to the address are marked but none reaches its SNAT (ForwardBlocked), else 0. One series per address the node's pods use, on the netfilter pod stage; a Redacted group's addresses share one series per family with no ip.",
	}, []string{"ip", "family"})
	// podStageBypassed is the eBPF stage's own report: selected pods'
	// traffic leaves without reaching it, so untranslated. Not
	// forward_blocked, whose alert blames forward filters.
	podStageBypassed = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "pod_stage_bypassed",
		Help: "1 while selected pods' new flows leave their devices but none reaches the eBPF stage (PodStageBypassed: their traffic leaves untranslated), else 0.",
	}, []string{"family"})
)

func init() {
	prometheus.MustRegister(markMoves, markConflict, forwardBlocked, podStageBypassed)
}

// markCandidates are the bytes an unset markField may use, in order: the
// default, then the bytes the most CNIs leave free, kube-proxy's last
// (resolution 22).
var markCandidates = []uint8{0, 16, 24, 8}

// markReread bounds how often the foreign rules are read: on a changed
// nf_tables generation (legacy iptables has none), at most this often.
// Half the reconcile interval, so each periodic reconcile reads them: a
// change is seen within one.
const markReread = reconcileInterval / 2

// forwardWindow is one ForwardBlocked sample, at least this long: each
// periodic reconcile ends one. forwardWindows in a row with flows marked
// and none translated report it (user, 2026-10-31).
const (
	forwardWindow  = reconcileInterval / 2
	forwardWindows = 2
)

// markRead is the foreign rules as last read: nf_tables' at generation
// gen, and legacy iptables'.
type markRead struct {
	at          time.Time
	gen         uint32
	nft, legacy []datapath.MarkUse
}

// fwdWindow is a family's slot flow counts when its window began, in the
// table whose counters they are, and how many windows in a row had flows
// marked and none translated.
type fwdWindow struct {
	table              uint64 // the table write it counts (dpState.tableGen)
	start              time.Time
	marked, translated uint64
	blocked            int
}

// stepForward moves w on to f, counted now in the table written as write
// number table: a table written again starts a new window (the count of
// blocked windows stays); a window ended is judged, and true returned. A
// pod pass changing only elements writes no table.
func stepForward(w *fwdWindow, table uint64, now time.Time, f datapath.SlotFlows) bool {
	switch {
	case w.table != table:
		*w = fwdWindow{table: table, start: now, marked: f.Marked, translated: f.Translated, blocked: w.blocked}
	case now.Sub(w.start) >= forwardWindow:
		if f.Marked > w.marked && f.Translated == w.translated {
			w.blocked++
		} else {
			w.blocked = 0
		}
		w.start, w.marked, w.translated = now, f.Marked, f.Translated
		return true
	}
	return false
}

// fwdKey is what ForwardBlocked judges (D25): on the netfilter stage an
// address, or a family's Redacted addresses together (redacted, no ip); on
// the eBPF stage a family (no ip). family is "ipv4" or "ipv6".
type fwdKey struct {
	ip, family string
	redacted   bool
}

// String names k in logs and the ForwardPath condition.
func (k fwdKey) String() string {
	fam := strings.Replace(k.family, "ip", "IP", 1)
	switch {
	case k.ip != "":
		return k.ip
	case k.redacted:
		return "Redacted " + fam + " addresses"
	}
	return fam
}

func fwdFamily(addr netip.Addr) string {
	if addr.Is6() {
		return "ipv6"
	}
	return "ipv4"
}

// fieldName is the markField naming the byte at shift.
func fieldName(shift uint8) string {
	return fmt.Sprintf("0x%08x", uint32(0xff)<<shift)
}

// chooseByte is the mark byte to use (D18) and the rules conflicting with
// it: an explicit markField (spec) is never moved; an unset one keeps cur
// while it is free, else takes the first free candidate, else keeps cur.
func chooseByte(uses []datapath.MarkUse, spec string, cur uint8, tag bool) (uint8, []datapath.MarkUse) {
	conflicts := func(shift uint8) []datapath.MarkUse {
		var out []datapath.MarkUse
		for _, u := range uses {
			if u.Conflicts(shift, tag) {
				out = append(out, u)
			}
		}
		return out
	}
	if spec != "" {
		shift := markShift(purelbv2.LBNodeAgentEgressSpec{MarkField: spec})
		return shift, conflicts(shift)
	}
	c := conflicts(cur)
	if len(c) == 0 {
		return cur, nil
	}
	for _, s := range markCandidates {
		if len(conflicts(s)) == 0 {
			return s, nil
		}
	}
	return cur, c
}

// conflictMessage names the rules using the byte at shift and the bits
// each uses there.
func conflictMessage(shift uint8, uses []datapath.MarkUse) string {
	b := uint32(0xff) << shift
	var parts []string
	for _, u := range uses {
		var how []string
		for _, x := range []struct {
			what string
			bits uint32
		}{{"matches mark", u.Mark}, {"sets mark", u.MarkSet}, {"matches ct mark", u.Ct}, {"sets ct mark", u.CtSet}} {
			if x.bits&b != 0 {
				how = append(how, fmt.Sprintf("%s %#x", x.what, x.bits&b))
			}
		}
		parts = append(parts, u.Where+" ("+strings.Join(how, ", ")+")")
	}
	slices.Sort(parts)
	parts = slices.Compact(parts)
	return fmt.Sprintf("markField %s is used by other rules: %s", fieldName(shift), strings.Join(parts, "; "))
}

// uses are a read's mark uses, nf_tables' then legacy iptables'.
func (r *markRead) uses() []datapath.MarkUse {
	return append(slices.Clone(r.nft), r.legacy...)
}

// refreshMarks reads the foreign rules again on c: legacy iptables' each
// time, nf_tables' when its generation moved since the last read. It
// publishes the read (Agent.foreignMarks) and reports whether the uses
// changed. Reading a busy CNI's whole ruleset took about 250 ms, so the
// datapath doesn't wait for it: watchMarks runs it, except for a session's
// first read (readMarks).
func (a *Agent) refreshMarks(c *nftables.Conn) (bool, error) {
	prev := a.foreignMarks.Load()
	gen, err := datapath.RulesetGen()
	if err != nil {
		return false, err
	}
	legacy, err := datapath.LegacyMarks()
	if err != nil {
		return false, err
	}
	next := &markRead{at: a.now(), gen: gen, legacy: legacy}
	if prev != nil && gen == prev.gen {
		next.nft = prev.nft
	} else if next.nft, err = datapath.ForeignMarks(c); err != nil {
		return false, err
	}
	a.foreignMarks.Store(next)
	logging.Debug(a.logger, "op", "egressMarks", "node", a.node, "nft", len(next.nft), "legacy", len(next.legacy),
		"generation", gen, "msg", "read the mark uses of the node's other netfilter rules")
	return prev == nil || !slices.Equal(prev.uses(), next.uses()), nil
}

// readMarks returns the foreign rules' mark uses as last read, reading
// them here only when no read is published yet (a session's first apply,
// before its byte is chosen). Datapath goroutine only.
func (a *Agent) readMarks(st *dpState) ([]datapath.MarkUse, error) {
	if a.foreignMarks.Load() == nil {
		if _, err := a.refreshMarks(st.nft); err != nil {
			return nil, err
		}
	}
	return a.foreignMarks.Load().uses(), nil
}

// watchMarks reads the foreign rules again every markReread, on its own
// lasting connection, and kicks the datapath when their mark uses changed,
// so the byte can move or a conflict be reported (D18).
func (a *Agent) watchMarks(stop <-chan struct{}, kick func()) {
	t := time.NewTicker(markReread)
	defer t.Stop()
	var c *nftables.Conn
	defer func() {
		if c != nil {
			_ = c.CloseLasting()
		}
	}()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if c == nil {
			var err error
			if c, err = datapath.NftConn(nftables.AsLasting()); err != nil {
				logging.Info(a.logger, "op", "egressMarks", "node", a.node, "error", err, "msg", "reading the netfilter rules; retrying")
				c = nil
				continue
			}
		}
		changed, err := a.refreshMarks(c)
		if err != nil {
			logging.Info(a.logger, "op", "egressMarks", "node", a.node, "error", err, "msg", "reading the netfilter rules; retrying")
			_ = c.CloseLasting() // a failed read may leave replies on the socket
			c = nil
			continue
		}
		if changed {
			kick()
		}
	}
}

// syncMarkByte chooses the mark byte (D18) once the pod-node state is
// planned (until then the one an earlier agent pinned stays, with its
// table), and reports a conflict. A move resets the flows marked in the
// old byte (resetMoved). Datapath goroutine only.
func (a *Agent) syncMarkByte(st *dpState, w dpWant) {
	if !w.podsKnown {
		return
	}
	if err := a.openNft(st); err != nil {
		logging.Info(a.logger, "op", "egressMarks", "node", a.node, "error", err, "msg", "reading the netfilter rules; retrying")
		return
	}
	uses, err := a.readMarks(st)
	if err != nil {
		// The byte in use stays, and so does what was reported.
		a.dropNft(st)
		logging.Info(a.logger, "op", "egressMarks", "node", a.node, "error", err, "msg", "reading the netfilter rules; retrying")
		return
	}
	tag := w.stage != nil && !w.stage.SourceIP
	shift, conflicts := chooseByte(uses, w.spec.MarkField, st.shift, tag)
	if shift != st.shift {
		if w.spec.MarkField == "" {
			markMoves.Inc()
			logging.Info(a.logger, "op", "egressMarks", "node", a.node, "from", fieldName(st.shift), "to", fieldName(shift),
				"reason", conflictMessage(st.shift, slices.DeleteFunc(slices.Clone(uses),
					func(u datapath.MarkUse) bool { return !u.Conflicts(st.shift, tag) })),
				"msg", "moved egress's mark byte away from one other rules use; its flows are reset")
		} else {
			logging.Info(a.logger, "op", "egressMarks", "node", a.node, "from", fieldName(st.shift), "to", fieldName(shift),
				"msg", "markField changed; egress's flows are reset")
		}
		from := st.shift
		st.movedFrom = &from
		st.shift = shift
	}
	msg := ""
	if len(conflicts) > 0 {
		msg = conflictMessage(shift, conflicts)
	}
	if msg != st.markConflict {
		if msg != "" {
			// Why the byte stays: an explicit markField is never moved
			// (resolution 9); an unset one moves only to a free byte.
			stays := "markField is set"
			if w.spec.MarkField == "" {
				stays = "no other byte is free"
			}
			logging.Info(a.logger, "op", "egressMarks", "node", a.node, "markField", fieldName(shift), "conflict", msg,
				"stays", stays, "msg", "MarkConflict: other netfilter rules use egress's mark byte")
		} else if st.markConflict != "" {
			logging.Info(a.logger, "op", "egressMarks", "node", a.node, "markField", fieldName(shift),
				"msg", "MarkConflict cleared: no other rule uses egress's mark byte")
		}
		st.markConflict = msg
	}
	markConflict.Set(b2f(msg != ""))
}

// resetMoved deletes, once the mark byte moved, the conntrack entries of
// this node's pods carrying a slot value in the old byte: their packets
// would no longer get their slot back (D18). Entries of other sources in
// that byte are another user's and stay. Kept for the next apply on a
// failure. Datapath goroutine only.
func (a *Agent) resetMoved(st *dpState) {
	if st.movedFrom == nil {
		return
	}
	var errs []error
	n := 0
	for v := uint8(1); v <= slotBudget; v++ {
		flows, err := datapath.CtFlows(*st.movedFrom, v)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range flows {
			if !st.podIPs[f.Src] {
				continue
			}
			if err := datapath.CtDelete(f); err != nil {
				errs = append(errs, err)
				continue
			}
			n++
		}
	}
	if n > 0 {
		ctDeleted.WithLabelValues("markMoved").Add(float64(n))
		logging.Info(a.logger, "op", "egressMarks", "node", a.node, "flows", n, "from", fieldName(*st.movedFrom),
			"msg", "reset egress's flows marked in the old mark byte: deleted their conntrack entries")
	}
	if err := errors.Join(errs...); err != nil {
		logging.Info(a.logger, "op", "egressMarks", "node", a.node, "error", err,
			"msg", "deleting the flows of the old mark byte; retrying")
		return
	}
	st.movedFrom = nil
}

// syncForward samples the slots' flow counters (D25): an address whose
// new flows were marked, none translated, for forwardWindows windows in a
// row is reported ForwardBlocked; a window with one translated, or none
// marked, clears it. The slots of an address are summed; a Redacted
// group's addresses are judged together, per family. Slots routed to
// prohibit are left out: theirs are dropped by design. Datapath goroutine
// only.
func (a *Agent) syncForward(st *dpState, redacted map[netip.Addr]bool) {
	if st.table == nil || st.table.Pods == nil {
		st.fwdWins = nil
		a.setForwardBlocked(st, nil)
		return
	}
	counts, err := datapath.ForwardCounts(st.nft, *st.table.Pods)
	if err != nil {
		logging.Info(a.logger, "op", "egressForward", "node", a.node, "error", err, "msg", "reading the slots' flow counters; retrying")
		return
	}
	a.judgeForward(st, counts, redacted)
}

// judgeForward is syncForward on the slots' flow counts read. Datapath
// goroutine only.
func (a *Agent) judgeForward(st *dpState, counts map[uint8]datapath.SlotFlows, redacted map[netip.Addr]bool) {
	sums := map[fwdKey]datapath.SlotFlows{}
	for id, f := range counts {
		if st.prohibited[id] {
			continue
		}
		addr := st.table.Pods.Slots[id].Addr
		k := fwdKey{ip: addr.String(), family: fwdFamily(addr)}
		if redacted[addr] {
			k = fwdKey{family: k.family, redacted: true}
		}
		s := sums[k]
		s.Marked += f.Marked
		s.Translated += f.Translated
		sums[k] = s
	}
	now := a.now()
	wins := make(map[fwdKey]fwdWindow, len(sums))
	judged := make(map[fwdKey]bool, len(sums))
	for k, f := range sums {
		w := st.fwdWins[k]
		prev := w
		if stepForward(&w, st.tableGen, now, f) {
			logging.Debug(a.logger, "op", "egressForward", "node", a.node, "address", k, "marked", f.Marked-prev.marked,
				"translated", f.Translated-prev.translated, "blocked", w.blocked, "msg", "egress flow window")
		}
		wins[k] = w
		judged[k] = w.blocked >= forwardWindows
	}
	for k := range st.fwdWins {
		if _, ok := wins[k]; !ok {
			forwardBlocked.DeleteLabelValues(k.ip, k.family)
		}
	}
	st.fwdWins = wins
	a.setForwardBlocked(st, judged)
}

// setForwardBlocked records what is judged, and whether blocked:
// addresses as ForwardBlocked on the netfilter stage, families as
// PodStageBypassed on the eBPF stage, each with its own gauge (and alert).
// Nothing judged clears both.
func (a *Agent) setForwardBlocked(st *dpState, judged map[fwdKey]bool) {
	var blocked []fwdKey
	for k, b := range judged {
		if b {
			blocked = append(blocked, k)
		}
	}
	slices.SortFunc(blocked, func(x, y fwdKey) int { return strings.Compare(x.String(), y.String()) })
	what := "ForwardBlocked: pods' new egress flows are marked but none reaches its SNAT"
	if st.ebpf {
		what = "PodStageBypassed: selected pods' new flows leave their devices but none reaches the eBPF stage, so their traffic leaves untranslated"
	}
	if !slices.Equal(blocked, st.forwardBlocked) {
		if len(blocked) > 0 {
			names := make([]string, len(blocked))
			for i, k := range blocked {
				names[i] = k.String()
			}
			logging.Info(a.logger, "op", "egressForward", "node", a.node, "blocked", names, "msg", what)
		} else if len(st.forwardBlocked) > 0 {
			logging.Info(a.logger, "op", "egressForward", "node", a.node, "msg", strings.SplitN(what, ":", 2)[0]+" cleared")
		}
		st.forwardBlocked = blocked
	}
	if st.ebpf || len(judged) == 0 {
		forwardBlocked.Reset()
	}
	if st.ebpf {
		for _, fam := range []string{"ipv4", "ipv6"} {
			podStageBypassed.WithLabelValues(fam).Set(b2f(judged[fwdKey{family: fam}]))
		}
		return
	}
	for k, b := range judged {
		forwardBlocked.WithLabelValues(k.ip, k.family).Set(b2f(b))
	}
	for _, fam := range []string{"ipv4", "ipv6"} {
		podStageBypassed.WithLabelValues(fam).Set(0)
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
