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
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"purelb.io/internal/egress/cnisock"
	"purelb.io/internal/egress/datapath"
)

func pc(seen, tagged, forwarded uint64) datapath.ProbeCount {
	return datapath.ProbeCount{Seen: seen, Tagged: tagged, Forwarded: forwarded}
}

// What the probe's counts show (design 6.1), in the families probed.
func TestStageOf(t *testing.T) {
	both := map[string]bool{"4": true, "6": true}
	v4 := map[string]bool{"4": true}
	for _, tc := range []struct {
		name   string
		counts map[string]datapath.ProbeCount
		fams   map[string]bool
		stage  string
		like   string
	}{
		{"tagged and forwarded", map[string]datapath.ProbeCount{"4": pc(1, 1, 1), "6": pc(2, 2, 2)}, both, cnisock.StageMark, "IPv4 1/1/1, IPv6 2/2/2"},
		{"untagged", map[string]datapath.ProbeCount{"4": pc(1, 0, 1), "6": pc(1, 1, 1)}, both, cnisock.StageSourceIP, "IPv4 pod traffic reached classify without"},
		{"some untagged", map[string]datapath.ProbeCount{"4": pc(2, 1, 2)}, v4, cnisock.StageSourceIP, "IPv4"},
		{"neither forwarded", map[string]datapath.ProbeCount{"4": pc(0, 0, 0), "6": pc(0, 0, 0)}, both, cnisock.StageBypassed, "IPv4, IPv6 pod traffic never reached the forward hook"},
		{"one family forwarded, inconclusive", map[string]datapath.ProbeCount{"4": pc(3, 3, 3), "6": pc(0, 0, 0)}, both, "", "IPv6 pod traffic never reached the forward hook, the other family's did"},
		{"seen, not forwarded", map[string]datapath.ProbeCount{"4": pc(1, 1, 0)}, v4, cnisock.StageBypassed, "IPv4 1/1/0"},
		{"an unprobed family ignored", map[string]datapath.ProbeCount{"4": pc(1, 1, 1)}, v4, cnisock.StageMark, "IPv4 1/1/1"},
	} {
		r := stageOf(tc.counts, tc.fams)
		assert.Equal(t, tc.stage, r.stage, tc.name)
		assert.Contains(t, r.detail, tc.like, tc.name)
	}
}

// Who is asked to probe: a selected pod with a pod-set and no hold, whose
// ADD is ready, while the node has no stage; one sandbox at a time, until
// it is overdue; the same sandbox again.
func TestAskProbe(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	a.now = func() time.Time { return now }
	ready := &cniVerdict{result: cnisock.ResultReady, final: true}
	sel := podState{selected: true, podSet: 3}
	for _, tc := range []struct {
		name string
		st   podState
		v    *cniVerdict
	}{
		{"no verdict", sel, nil},
		{"not final", sel, &cniVerdict{result: cnisock.ResultPass}},
		{"held", sel, &cniVerdict{result: cnisock.ResultHeld, final: true}},
		{"not selected", podState{}, ready},
		{"no pod-set", podState{selected: true}, ready},
		{"hold", podState{selected: true, podSet: 3, hold: true}, ready},
	} {
		assert.Equal(t, tc.v, a.askProbe("c0", tc.st, tc.v), tc.name)
		assert.Nil(t, a.prober.Load(), tc.name)
	}
	v := a.askProbe("c1", sel, ready)
	require.True(t, v.probe)
	assert.False(t, v.gate, "a FailOpen pod doesn't wait for its report")
	assert.False(t, a.cniAnswer(cnisock.Request{Op: cnisock.OpAdd}, v).Gate)
	assert.False(t, ready.probe, "the verdict is copied, not changed")
	fc := a.askProbe("c1", podState{selected: true, podSet: 3, failClosed: true}, ready)
	require.True(t, fc.probe)
	assert.True(t, fc.gate, "a FailClosed pod starts only once its report is answered")
	resp := a.cniAnswer(cnisock.Request{Op: cnisock.OpAdd}, fc)
	assert.True(t, resp.Probe && resp.Gate, "the plugin is told")
	assert.False(t, a.askProbe("c2", sel, ready).probe, "c1 is probing")
	assert.True(t, a.askProbe("c1", sel, ready).probe, "c1 again: its answer may have been lost")
	now = now.Add(probeTimeout)
	assert.True(t, a.askProbe("c2", sel, ready).probe, "c1 is overdue")
	a.stage.Store(&stageResult{stage: cnisock.StageMark})
	now = now.Add(probeTimeout)
	assert.False(t, a.askProbe("c3", sel, ready).probe, "the node has its stage")
}

// A FailClosed pod's ADD waits for the node's stage (user decision 2026-11-03):
// its report is held until the stage is known and, for the eBPF stage,
// installed; another's ADD is held while a sandbox probes. Nobody else waits.
func TestStageGated(t *testing.T) {
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	fc := podState{selected: true, failClosed: true}
	fo := podState{selected: true}
	assert.False(t, a.stageGated(fc, "c2"), "no stage and nobody probing: it may be the one asked")
	a.prober.Store(&probeTicket{container: "c1", at: time.Now()})
	assert.True(t, a.stageGated(fc, "c2"), "another is probing")
	assert.False(t, a.stageGated(fc, "c1"), "the one asked isn't held behind itself")
	assert.False(t, a.stageGated(fo, "c2"), "FailOpen pods don't wait")
	assert.False(t, a.stageGated(podState{failClosed: true}, "c2"), "nor unselected ones")
	a.stage.Store(&stageResult{stage: cnisock.StageMark})
	assert.False(t, a.stageGated(fc, "c2"), "a netfilter stage is in place already")
	a.stage.Store(&stageResult{stage: cnisock.StageBypassed})
	assert.True(t, a.stageGated(fc, "c2"), "the eBPF stage isn't installed yet")
	assert.False(t, a.stageGated(fo, "c2"))
	a.ebpfApplied.Store(true)
	assert.False(t, a.stageGated(fc, "c2"), "installed")
}

func TestProbeReportFailClosedWaits(t *testing.T) {
	defer func(d time.Duration) { probeSettle = d }(probeSettle)
	probeSettle = 300 * time.Millisecond
	req := cnisock.Request{Op: cnisock.OpProbe, ContainerID: "c1", Namespace: "voice", Name: "a"}
	ips := []netip.Addr{netip.MustParseAddr("10.1.0.5")}
	report := func(a *Agent) time.Duration {
		a.prober.Store(&probeTicket{container: "c1", at: time.Now(), failClosed: true, done: make(chan struct{})})
		start := time.Now()
		assert.Equal(t, cnisock.ResultReady, a.probeReport(req, ips).Result)
		return time.Since(start)
	}

	// Forwarded at once: no wait to speak of.
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) {
		return map[string]datapath.ProbeCount{"4": pc(1, 1, 1)}, nil
	}
	assert.Less(t, report(a), probeSettle)

	// Never forwarded: the whole settle, then until the stage is installed.
	a = New(log.NewNopLogger(), testNode, "purelb-system")
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) { return map[string]datapath.ProbeCount{}, nil }
	go func() {
		time.Sleep(probeSettle + 200*time.Millisecond)
		a.ebpfApplied.Store(true)
	}()
	assert.GreaterOrEqual(t, report(a), probeSettle+200*time.Millisecond)

	// Never installed: not admitted, and the plugin is told to fail the ADD.
	a = New(log.NewNopLogger(), testNode, "purelb-system")
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) { return map[string]datapath.ProbeCount{}, nil }
	a.prober.Store(&probeTicket{container: "c1", at: time.Now(), failClosed: true, done: make(chan struct{})})
	resp := a.probeReport(req, ips)
	assert.True(t, resp.Retry)
	assert.NotEmpty(t, resp.Error)

	// A FailOpen pod never waits, and is never refused.
	a = New(log.NewNopLogger(), testNode, "purelb-system")
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) { return map[string]datapath.ProbeCount{}, nil }
	open := &probeTicket{container: "c1", at: time.Now(), done: make(chan struct{})}
	a.prober.Store(open)
	resp = a.probeReport(req, ips)
	assert.False(t, resp.Retry)
	assert.Equal(t, cnisock.ResultReady, resp.Result)
	<-open.done // its background watch reads probeSettle
}

// The stage found, the datapath is told at once (found on a Cilium cluster: it waited
// for the next reconcile, and the FailClosed pod for it).
func TestSettledAppliesAtOnce(t *testing.T) {
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	keys := map[string]bool{}
	add := func(k string, _ bool) { keys[k] = true }
	a.enqueue.Store(&add)
	tk := &probeTicket{container: "c1", at: time.Now()}
	tk.result.Store(&stageResult{stage: cnisock.StageBypassed})
	a.prober.Store(tk)
	a.settled()
	assert.Equal(t, cnisock.StageBypassed, a.stage.Load().stage)
	assert.True(t, keys[keyDatapath], "the eBPF stage is installed now")
	assert.True(t, keys[keyCNI], "the ADDs waiting are decided again")
}

func TestProbeReport(t *testing.T) {
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	req := cnisock.Request{Op: cnisock.OpProbe, ContainerID: "c1", Namespace: "voice", Name: "a"}
	ips := []netip.Addr{netip.MustParseAddr("10.1.0.5"), netip.MustParseAddr("fd04::5")}
	assert.Contains(t, a.probeReport(req, ips).Error, "asked no stage probe")
	a.prober.Store(&probeTicket{container: "c1", at: time.Now()})
	assert.Contains(t, a.probeReport(req, nil).Error, "names no pod address")

	defer func(d time.Duration) { probeSettle = d }(probeSettle)
	probeSettle = 2 * time.Second // long enough for a slow runner's reads and return
	// report answers ready at once and settles the ticket in the
	// background; settled takes the result on the queue goroutine.
	report := func(ips []netip.Addr) (*probeTicket, cnisock.Response, time.Duration) {
		tk := &probeTicket{container: "c1", at: time.Now()}
		a.prober.Store(tk)
		start := time.Now()
		resp := a.probeReport(req, ips)
		assert.Less(t, time.Since(start), probeSettle/2, "the plugin isn't kept waiting")
		require.Eventually(t, func() bool { return tk.result.Load() != nil || tk.failed.Load() }, 5*time.Second, 5*time.Millisecond)
		return tk, resp, time.Since(start)
	}

	// The counters can't be read for probeSettle: reported, and the
	// next pod asked.
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) { return nil, errors.New("no table") }
	tk, resp, took := report(ips)
	assert.GreaterOrEqual(t, took, probeSettle, "retried meanwhile")
	assert.Equal(t, cnisock.ResultReady, resp.Result)
	assert.True(t, tk.failed.Load())
	a.settled()
	assert.Nil(t, a.prober.Load())
	assert.Nil(t, a.stage.Load())

	// Counted only after a while: read until forwarded in each family.
	var reads atomic.Int32
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) {
		if reads.Add(1) < 3 {
			return map[string]datapath.ProbeCount{"4": pc(1, 1, 1)}, nil
		}
		return map[string]datapath.ProbeCount{"4": pc(1, 1, 1), "6": pc(1, 1, 1)}, nil
	}
	tk, resp, _ = report(ips)
	assert.Equal(t, cnisock.ResultReady, resp.Result)
	assert.Equal(t, int32(3), reads.Load())
	assert.Nil(t, a.stage.Load(), "until the queue goroutine takes it")
	// A second report of the same ticket starts no second watch.
	assert.Equal(t, cnisock.ResultReady, a.probeReport(req, ips).Result)
	time.Sleep(3 * probePoll)
	assert.Equal(t, int32(3), reads.Load())
	a.settled()
	assert.Equal(t, cnisock.StageMark, a.stage.Load().stage)
	assert.Nil(t, a.prober.Load())
	assert.Contains(t, a.probeReport(req, ips).Error, "asked no stage probe", "once per start")

	// Never forwarded: given up after probeSettle, bypassed.
	a.stage.Store(nil)
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) { return map[string]datapath.ProbeCount{}, nil }
	tk, resp, took = report(ips[:1])
	assert.Equal(t, cnisock.ResultReady, resp.Result)
	assert.GreaterOrEqual(t, took, probeSettle)
	assert.Equal(t, cnisock.StageBypassed, tk.result.Load().stage)

	// A session stopped meanwhile drops it with its ticket.
	a.prober.Store(nil)
	a.settled()
	assert.Nil(t, a.stage.Load())

	// One family forwarded, the other never: inconclusive, no stage; the
	// next selected pod probes again (user decision 2026-11-20).
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) {
		return map[string]datapath.ProbeCount{"4": pc(3, 3, 3)}, nil
	}
	tk, resp, _ = report(ips)
	assert.Equal(t, cnisock.ResultReady, resp.Result)
	assert.Nil(t, tk.result.Load())
	assert.True(t, tk.failed.Load())
	a.settled()
	assert.Nil(t, a.stage.Load(), "no stage")
	assert.Nil(t, a.prober.Load(), "the next selected pod is asked")

	// The counters count for the session: the probe asked again is judged
	// by what its own datagrams added, here nothing in either family (an
	// eBPF-stage node whose first IPv4 datagram went up the stack once, at
	// boot: found on a test cluster).
	tk = &probeTicket{container: "c1", at: time.Now(), base: map[string]datapath.ProbeCount{"4": pc(3, 3, 3)}}
	a.prober.Store(tk)
	a.settleProbe(tk, "ns/p", map[string]bool{"4": true, "6": true})
	require.NotNil(t, tk.result.Load())
	assert.Equal(t, cnisock.StageBypassed, tk.result.Load().stage, "nothing since it was asked")
}

// What each family counted since base; a counter that went back (recreated)
// counts from zero.
func TestProbeCountsSince(t *testing.T) {
	base := map[string]datapath.ProbeCount{"4": pc(3, 3, 3), "6": pc(2, 0, 2)}
	assert.Equal(t, map[string]datapath.ProbeCount{"4": pc(3, 2, 3), "6": pc(1, 0, 1)},
		since(map[string]datapath.ProbeCount{"4": pc(6, 5, 6), "6": pc(1, 0, 1)}, base))
	assert.Equal(t, map[string]datapath.ProbeCount{"4": pc(1, 1, 1)}, since(map[string]datapath.ProbeCount{"4": pc(1, 1, 1)}, nil))
}

// A node classifying by mark moves to source addresses once a FailClosed
// pod's new flow arrived without the mark; nothing else moves it.
func TestMarkCleared(t *testing.T) {
	mark, src := &stageResult{stage: cnisock.StageMark}, &stageResult{stage: cnisock.StageSourceIP}
	assert.True(t, markCleared(map[string]uint64{"4": 1}, mark))
	assert.True(t, markCleared(map[string]uint64{"6": 2}, mark))
	assert.False(t, markCleared(map[string]uint64{"4": 0, "6": 0}, mark), "none untagged")
	assert.False(t, markCleared(map[string]uint64{"4": 3}, src), "already by source address")
	assert.False(t, markCleared(map[string]uint64{"4": 3}, nil), "no stage yet")
}

// A node with no stage and no ADD to ask the plugin probes as a running
// pod's (user decision 2026-11-21): a selected pod with a pod-set and no
// hold, its veth tagged as planned, no ADD of it waiting; one at a time,
// not again for probeTimeout after a failure; judged as the plugin's.
func TestProbeRunning(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	a.now = func() time.Time { return now }
	add := func(string, bool) {}
	a.enqueue.Store(&add)
	defer func(d time.Duration) { probeSettle = d }(probeSettle)
	probeSettle = 2 * time.Second
	type sent struct {
		dev datapath.PodDevice
		ips []netip.Addr
	}
	calls := make(chan sent, 4)
	var injectErr atomic.Pointer[error]
	a.injectProbe = func(d datapath.PodDevice, ips []netip.Addr) error {
		calls <- sent{d, ips}
		if e := injectErr.Load(); e != nil {
			return *e
		}
		return nil
	}
	var counts atomic.Pointer[map[string]datapath.ProbeCount]
	zero := map[string]datapath.ProbeCount{}
	counts.Store(&zero)
	a.probeCounts = func() (map[string]datapath.ProbeCount, error) { return *counts.Load(), nil }

	ip := func(s string) netip.Addr { return netip.MustParseAddr(s) }
	a4, a6, b4, h4, k4, u4, w4 := ip("10.1.0.1"), ip("fd04::1"), ip("10.1.0.2"), ip("10.1.0.3"), ip("10.1.0.4"),
		ip("10.1.0.5"), ip("10.1.0.6")
	sel := func(ips ...netip.Addr) podState { return podState{selected: true, podSet: 3, ips: ips} }
	held := sel(h4)
	held.hold = true
	pn := &podNode{pods: map[string]podState{
		"p/held": held, "p/netkit": sel(k4), "p/plain": {ips: []netip.Addr{u4}}, "p/waiting": sel(w4),
		"p/wrongset": sel(b4), "q/dual": sel(a4, a6)}}
	tagged := map[netip.Addr]datapath.PodDev{a4: {PodSet: 3}, a6: {PodSet: 3}, b4: {PodSet: 2}, h4: {PodSet: 3, Hold: true},
		k4: {PodSet: 3}, u4: {}, w4: {PodSet: 3}}
	veth := func(n string, i int) datapath.PodDevice { return datapath.PodDevice{Ifindex: i, Name: n, Kind: "veth"} }
	devs := map[netip.Addr]datapath.PodDevice{a4: veth("vq", 7), a6: veth("vq", 7), b4: veth("vb", 8), h4: veth("vh", 9),
		k4: {Ifindex: 10, Name: "nk", Kind: "netkit"}, u4: veth("vu", 11), w4: veth("vw", 12)}
	tv := &tagView{tagged: tagged, devs: devs}
	a.waiters.Store("c-w", &waiter{namespace: "p", name: "waiting"})

	// The stage known, or a sandbox probing: nothing sent.
	a.stage.Store(&stageResult{stage: cnisock.StageMark})
	a.probeRunning(pn, tv)
	a.stage.Store(nil)
	a.prober.Store(&probeTicket{container: "c1", at: now})
	a.probeRunning(pn, tv)
	assert.Equal(t, "c1", a.prober.Load().container)
	a.prober.Store(nil)
	assert.Empty(t, calls)

	// The one eligible pod, both its families, on its veth.
	a.probeRunning(pn, tv)
	c := <-calls
	assert.Equal(t, 7, c.dev.Ifindex)
	assert.Equal(t, []netip.Addr{a4, a6}, c.ips)
	tk := a.prober.Load()
	require.NotNil(t, tk)
	assert.Equal(t, "q/dual", tk.pod)
	a.probeRunning(pn, tv)
	assert.Same(t, tk, a.prober.Load(), "one at a time")
	all := map[string]datapath.ProbeCount{"4": pc(3, 3, 3), "6": pc(3, 3, 3)}
	counts.Store(&all)
	require.Eventually(t, func() bool { return tk.result.Load() != nil || tk.failed.Load() }, 5*time.Second, 5*time.Millisecond)
	a.settled()
	require.NotNil(t, a.stage.Load())
	assert.Equal(t, cnisock.StageMark, a.stage.Load().stage, "judged as the plugin's")

	// A failed send: the ticket fails, and the next waits probeTimeout.
	a.stage.Store(nil)
	counts.Store(&zero)
	failure := errors.New("no live frames")
	injectErr.Store(&failure)
	now = now.Add(probeTimeout)
	a.probeRunning(pn, tv)
	<-calls
	tk = a.prober.Load()
	require.NotNil(t, tk)
	require.Eventually(t, tk.failed.Load, 5*time.Second, 5*time.Millisecond)
	a.settled()
	assert.Nil(t, a.prober.Load())
	assert.Nil(t, a.stage.Load())
	a.probeRunning(pn, tv)
	assert.Nil(t, a.prober.Load(), "not again before probeTimeout")
	now = now.Add(probeTimeout)
	injectErr.Store(nil)
	a.probeRunning(pn, tv)
	select {
	case <-calls:
	case <-time.After(5 * time.Second):
		t.Fatal("not sent again after probeTimeout")
	}
	tk = a.prober.Load()
	require.NotNil(t, tk)
	require.Eventually(t, func() bool { return tk.result.Load() != nil || tk.failed.Load() }, 5*time.Second, 5*time.Millisecond)
}
