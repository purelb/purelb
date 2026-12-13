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
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"purelb.io/internal/addrguard"
	"purelb.io/internal/egress"
	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/egresshook"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// winners is an Elector whose winners the test sets, by address.
type winners struct {
	m       atomic.Pointer[map[string]string]
	renewed atomic.Int64
	// ready is what the agent last set on its lease (SetEgressReady),
	// also sent to calls when set, in order with a placer's calls.
	ready atomic.Bool
	calls chan string
	// quiet and forgot are the keys asked quietly and forgotten.
	quiet, forgot sync.Map
}

func (w *winners) set(m map[string]string) { w.m.Store(&m) }

func (w *winners) WinnerAmong(key string, _ func(string) bool, _ []string, quiet bool) string {
	if quiet {
		w.quiet.Store(key, true)
	}
	return (*w.m.Load())[key]
}
func (w *winners) ForgetKey(key string) { w.forgot.Store(key, true) }
func (w *winners) SteeringWinner(key string, _ func(string) bool, _ []string) string {
	return (*w.m.Load())[key]
}
func (w *winners) SteeringLive() []string  { return nil }
func (w *winners) SteeringReady() []string { return nil }
func (w *winners) SetEgressReady(r bool) {
	w.ready.Store(r)
	if w.calls != nil {
		w.calls <- fmt.Sprintf("lease ready=%v", r)
	}
}
func (w *winners) OnSteeringChange(func()) {}

// LastRenewal is renewed (nanoseconds; 0: just now), LeaseDuration 10 s.
func (w *winners) LastRenewal() time.Time {
	if n := w.renewed.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Now()
}
func (w *winners) LeaseDuration() time.Duration { return 10 * time.Second }

// fakeGuard records UpdateEgress calls and refuses the addresses in fail.
type fakeGuard struct {
	calls chan string
	fail  map[netip.Addr]bool // set before the agent starts
	down  atomic.Bool
}

func (g *fakeGuard) StandingDown() bool { return g.down.Load() }

func (g *fakeGuard) Interfaces() []int { return nil }

func (g *fakeGuard) ProgramIDs() []ebpf.ProgramID { return nil }

func (g *fakeGuard) SetLinksHook(func()) {}

// fakePlacer places addresses into its own address list, which the
// agent's addrFlags reads; the pool interface is "eth1" (ifindex 7).
type fakePlacer struct {
	calls   chan string
	present sync.Map // netip.Addr: IFA flags
	fail    atomic.Bool
}

func (p *fakePlacer) EgressInterface(net.IP) (int, string, error) { return 7, "eth1", nil }

func (p *fakePlacer) PlaceEgress(key string, ip net.IP, pl egresshook.EgressPlacement) error {
	addr, _ := netip.AddrFromSlice(ip)
	if p.fail.Load() {
		p.calls <- fmt.Sprintf("place failed %s", addr.Unmap())
		return errors.New("no such interface")
	}
	p.present.Store(addr.Unmap(), 0)
	p.calls <- fmt.Sprintf("place %s %s routed=%v %s%s skipDAD=%v", key, addr.Unmap(), pl.Routed, pl.Subnet,
		pl.Aggregation, pl.SkipDAD)
	return nil
}

func (p *fakePlacer) WithdrawEgress(key string, ip net.IP) error {
	addr, _ := netip.AddrFromSlice(ip)
	p.present.Delete(addr.Unmap())
	p.calls <- fmt.Sprintf("withdraw %s %s", key, addr.Unmap())
	return nil
}

func (p *fakePlacer) flags() (map[netip.Addr]int, error) {
	out := map[netip.Addr]int{}
	p.present.Range(func(k, v any) bool {
		out[k.(netip.Addr)] = v.(int)
		return true
	})
	return out, nil
}

// next returns the next placer call.
func (p *fakePlacer) next(t *testing.T) string {
	t.Helper()
	select {
	case c := <-p.calls:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no placer call")
		return ""
	}
}

func (g *fakeGuard) UpdateEgress(a netip.Addr, present bool, ports []addrguard.EgressPort, sl []addrguard.EgressSlice) error {
	g.calls <- fmt.Sprintf("%s %v ports=%v slices=%v", a, present, ports, sl)
	if g.fail[a] {
		return fmt.Errorf("ag_egress: %w", addrguard.ErrMapFull)
	}
	return nil
}

func (g *fakeGuard) drain() []string {
	var out []string
	for {
		select {
		case c := <-g.calls:
			out = append(out, c)
		default:
			return out
		}
	}
}

const ns = "purelb-system"

func address(name, ip, poolType, ee string) *purelbv2.EgressAddress {
	a := &purelbv2.EgressAddress{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: purelbv2.EgressAddressSpec{State: "Active", Address: ip, Family: "IPv4", ServiceGroup: "sg",
			PoolType: poolType, Placement: "SingleAnnouncer"}}
	if ee != "" {
		a.OwnerReferences = []metav1.OwnerReference{{Kind: "EgressEndpoints", Name: ee}}
	}
	return a
}

func endpoints(name, ip, poolType string, gen int64, slices ...purelbv2.EgressSlice) *purelbv2.EgressEndpoints {
	return &purelbv2.EgressEndpoints{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Generation: gen,
		Labels: map[string]string{egress.LabelServiceGroup: "sg"}},
		Spec: purelbv2.EgressEndpointsSpec{State: "Active", Address: ip, Family: "IPv4", ServiceGroup: "sg",
			PoolType: poolType, SliceSize: 4096, Slices: slices}}
}

// holding starts an egress-enabled agent on objs with the winners and guard
// given, and the ServiceGroup "sg".
func holding(t *testing.T, w *winners, g *fakeGuard, objs ...runtime.Object) *fixture {
	t.Helper()
	return holdingWith(t, w, g, &fakePlacer{calls: make(chan string, 100)}, nil, objs...)
}

// holdingWith is holding with placer p, and hook run on each desired
// state the datapath applies: its error fails the apply.
func holdingWith(t *testing.T, w *winners, g *fakeGuard, p *fakePlacer, hook func(dpWant) error,
	objs ...runtime.Object) *fixture {
	t.Helper()
	return holdingOn(t, newFixture(t, true, objs...), w, g, p, hook)
}

// holdingOn is holdingWith on a fixture the test made.
func holdingOn(t *testing.T, f *fixture, w *winners, g *fakeGuard, p *fakePlacer, hook func(dpWant) error) *fixture {
	t.Helper()
	if hook != nil {
		apply := f.a.apply
		f.a.apply = func(dw dpWant) (*purelbv2.EgressCapability, error) {
			c, err := apply(dw)
			if herr := hook(dw); herr != nil {
				return c, herr
			}
			return c, err
		}
	}
	f.a.SetElection(w)
	f.a.SetGuard(g)
	f.placer = p
	f.a.SetPlacer(f.placer)
	f.a.addrFlags = f.placer.flags
	cfg := agentWith(&purelbv2.LBNodeAgentEgressSpec{Enabled: true})
	cfg.Groups = []*purelbv2.ServiceGroup{{ObjectMeta: metav1.ObjectMeta{Name: "sg"},
		Spec: purelbv2.ServiceGroupSpec{Egress: &purelbv2.ServiceGroupEgressSpec{},
			Remote: &purelbv2.ServiceGroupRemoteSpec{V4Pool: &purelbv2.AddressPool{
				Pool: "198.51.100.0/24", Subnet: "198.51.100.0/24", Aggregation: "/32"}}}}}
	f.a.Configure(cfg)
	return f
}

// until returns the first desired state that pred accepts.
func (f *fixture) until(t *testing.T, pred func(dpWant) bool) dpWant {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case w := <-f.wants:
			if pred(w) {
				return w
			}
		case <-deadline:
			t.Fatal("no desired state matched")
			return dpWant{}
		}
	}
}

// A local address this node wins is held once its EgressEndpoints is
// read: its slices, reserved ports and table go to the datapath and the
// guard, and the installed generation is acked; one another node wins is
// only known, guarded with nothing allowed. Losing the election drops the
// address and its ack.
func TestHoldLocal(t *testing.T) {
	w := &winners{}
	w.set(map[string]string{"192.0.2.10": testNode, "192.0.2.11": "n2"})
	g := &fakeGuard{calls: make(chan string, 100)}
	ee := endpoints("ee1", "192.0.2.10", "Local", 3,
		purelbv2.EgressSlice{Index: 9, Node: "n2", State: "Active"},
		purelbv2.EgressSlice{Index: 10, Node: testNode, State: "Pending"},
		purelbv2.EgressSlice{Index: 11, State: "Active"}) // an unassigned reserve
	ee.Spec.Reserved = []purelbv2.EgressReservedAssignment{{Protocol: "UDP", Port: 5060, Node: "n2"}}
	f := holding(t, w, g, testNodeObj, address("a1", "192.0.2.10", "Local", "ee1"), ee,
		address("a2", "192.0.2.11", "Local", "ee2"))

	got := f.until(t, func(w dpWant) bool { return len(w.hold.acks) > 0 })
	a1, a2 := netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")
	assert.Equal(t, &datapath.AddressEntries{
		Address:  datapath.Address{Held: true, SliceSize: 4096, Base: egress.FirstSlicePort},
		Slices:   map[uint16]uint64{9: datapath.NodeID("n2"), 10: datapath.NodeID(testNode)},
		Reserved: map[datapath.PortKey]uint64{{Proto: 17, Port: 5060}: datapath.NodeID("n2")},
		Services: map[datapath.PortKey]bool{},
	}, got.hold.addrs[a1])
	assert.Equal(t, &datapath.AddressEntries{}, got.hold.addrs[a2], "known, not held")
	assert.ElementsMatch(t, []netip.Addr{a1, a2}, got.hold.egress)
	assert.Equal(t, []purelbv2.EgressAnnouncing{{Endpoints: "ee1", Address: "192.0.2.10", Generation: 3}}, got.hold.acks)
	require.Eventually(t, func() bool {
		ens := f.nodeState()
		return ens != nil && len(ens.Status.Announcing) == 1 && ens.Status.Announcing[0].Generation == 3
	}, 5*time.Second, 20*time.Millisecond, "acked in status.announcing")
	calls := g.drain()
	assert.Contains(t, calls, "192.0.2.10 true ports=[{17 5060}] slices=[{36864 4096} {40960 4096}]")
	assert.Contains(t, calls, "192.0.2.11 true ports=[] slices=[]")

	// Another node wins it now: not held, no ack.
	w.set(map[string]string{"192.0.2.10": "n2", "192.0.2.11": "n2"})
	f.a.add(keyDatapath, false)
	got = f.until(t, func(w dpWant) bool { return len(w.hold.acks) == 0 })
	assert.Equal(t, &datapath.AddressEntries{}, got.hold.addrs[a1])
	require.Eventually(t, func() bool {
		ens := f.nodeState()
		return ens != nil && len(ens.Status.Announcing) == 0
	}, 5*time.Second, 20*time.Millisecond, "the ack withdrawn")

	// An address gone is forgotten by the election, so its per-address
	// series and cached winner go with it; one still there is not.
	require.NoError(t, f.purelb.PurelbV2().EgressAddresses(ns).Delete(context.Background(), "a2", metav1.DeleteOptions{}))
	f.until(t, func(w dpWant) bool { return len(w.hold.egress) == 1 })
	_, forgot2 := w.forgot.Load("192.0.2.11")
	_, forgot1 := w.forgot.Load("192.0.2.10")
	assert.True(t, forgot2, "a removed address is forgotten")
	assert.False(t, forgot1, "a live address is not")
	_, quiet := w.quiet.Load("192.0.2.10")
	assert.False(t, quiet, "not a Redacted group: its winner changes are counted")
}

// A routed address is held by every advertiser (D7): an egress-capable
// node the group's selector picks, through the label-selector watch. The
// node becoming capable (its label) is acted on at once, not at the next
// periodic reconcile.
func TestHoldRouted(t *testing.T) {
	w := &winners{}
	w.set(map[string]string{})
	g := &fakeGuard{calls: make(chan string, 100)}
	f := holding(t, w, g, testNodeObj.DeepCopy(), address("r1", "198.51.100.5", "Routed", ""),
		endpoints("er1", "198.51.100.5", "Routed", 7, purelbv2.EgressSlice{Index: 8, Node: "n3", State: "Active"}))
	got := f.until(t, func(w dpWant) bool { return len(w.hold.egress) == 1 })
	assert.Empty(t, got.hold.acks, "not egress-capable yet: no advertiser")

	node := testNodeObj.DeepCopy()
	node.Labels = map[string]string{purelbv2.EgressCapableLabel: "true"}
	_, err := f.kube.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{})
	require.NoError(t, err)
	got = f.until(t, func(w dpWant) bool { return len(w.hold.acks) > 0 })
	e := got.hold.addrs[netip.MustParseAddr("198.51.100.5")]
	assert.True(t, e.Held)
	assert.Equal(t, uint32(254), e.Table, "routed transit in the main table")
	assert.Equal(t, []purelbv2.EgressAnnouncing{{Endpoints: "er1", Address: "198.51.100.5", Generation: 7}}, got.hold.acks)
}

// Turning egress off on a holder withdraws its acks with its capability,
// so the allocator stops gating on it (D6).
func TestDisableClearsAcks(t *testing.T) {
	w := &winners{}
	w.set(map[string]string{"192.0.2.10": testNode})
	g := &fakeGuard{calls: make(chan string, 100)}
	f := holding(t, w, g, testNodeObj, address("a1", "192.0.2.10", "Local", "ee1"),
		endpoints("ee1", "192.0.2.10", "Local", 3, purelbv2.EgressSlice{Index: 9, Node: "n2", State: "Active"}))
	require.Eventually(t, func() bool {
		ens := f.nodeState()
		return ens != nil && len(ens.Status.Announcing) == 1 && len(ens.Status.Conditions) > 0
	}, 5*time.Second, 20*time.Millisecond)
	f.a.Configure(agentWith(&purelbv2.LBNodeAgentEgressSpec{Enabled: false}))
	// Off holds nothing: no ack, and no condition or fault left to go on
	// failing its policies.
	require.Eventually(t, func() bool {
		ens := f.nodeState()
		return ens != nil && !ens.Status.Capability.EgressCapable && len(ens.Status.Announcing) == 0 &&
			len(ens.Status.Conditions) == 0 && len(ens.Status.AddressFaults) == 0
	}, 5*time.Second, 20*time.Millisecond)
	assert.Contains(t, g.drain(), "192.0.2.10 false ports=[] slices=[]", "out of the guard")
}

// A shared address is held where its Service is announced (Inherit), with
// the Service ports from its EgressEndpoints in the hardening sets.
func TestHoldShared(t *testing.T) {
	w := &winners{}
	w.set(map[string]string{})
	g := &fakeGuard{calls: make(chan string, 100)}
	ea := address("s1", "192.0.2.20", "Local", "es1")
	ea.Spec.SharedWith = &purelbv2.EgressServiceRef{Name: "web"}
	ee := endpoints("es1", "192.0.2.20", "Local", 2)
	// Several ports, from a map: always listed in one order (else the
	// table is rewritten for nothing).
	ee.Spec.ServicePorts = []purelbv2.EgressServicePort{{Protocol: "TCP", Port: 443}, {Protocol: "UDP", Port: 53},
		{Protocol: "TCP", Port: 80}, {Protocol: "TCP", Port: 8443}, {Protocol: "UDP", Port: 443},
		{Protocol: "TCP", Port: 22}, {Protocol: "UDP", Port: 5060}, {Protocol: "TCP", Port: 53}}
	f := newFixture(t, true, testNodeObj, ea, ee)
	f.a.SetElection(w)
	f.a.SetGuard(g)
	p := &fakePlacer{calls: make(chan string, 100)}
	f.a.SetPlacer(p)
	f.a.addrFlags = p.flags
	// Before the session: nothing else runs on the queue goroutine yet.
	f.a.ServiceAddress("app/web", net.ParseIP("192.0.2.20"), true)
	cfg := agentWith(&purelbv2.LBNodeAgentEgressSpec{Enabled: true})
	cfg.Groups = []*purelbv2.ServiceGroup{{ObjectMeta: metav1.ObjectMeta{Name: "sg"},
		Spec: purelbv2.ServiceGroupSpec{Egress: &purelbv2.ServiceGroupEgressSpec{}}}}
	f.a.Configure(cfg)

	got := f.until(t, func(w dpWant) bool { return len(w.hold.acks) > 0 })
	addr := netip.MustParseAddr("192.0.2.20")
	assert.True(t, got.hold.addrs[addr].Held)
	assert.Equal(t, []datapath.ServicePort{{Addr: addr, Proto: 6, Port: 22}, {Addr: addr, Proto: 6, Port: 53},
		{Addr: addr, Proto: 6, Port: 80}, {Addr: addr, Proto: 6, Port: 443}, {Addr: addr, Proto: 6, Port: 8443},
		{Addr: addr, Proto: 17, Port: 53}, {Addr: addr, Proto: 17, Port: 443}, {Addr: addr, Proto: 17, Port: 5060}},
		got.hold.services)
	// Its table is the pool interface's the Service placed it on, but
	// egress never places it (D31); it is announced, so it is acked.
	assert.Equal(t, map[netip.Addr]int{addr: 7}, got.hold.ifaces)
	assert.Equal(t, map[int]dpPool{7: {name: "eth1", v4: true}}, got.pools)
	require.Eventually(t, func() bool {
		ens, err := f.purelb.PurelbV2().EgressNodeStates().Get(context.Background(), testNode, metav1.GetOptions{})
		return err == nil && len(ens.Status.Announcing) == 1
	}, 5*time.Second, 20*time.Millisecond)
	assert.Empty(t, p.calls, "a shared address is the Service's to place")
	// Planned twice from the same inputs (its EgressNodeState there: one
	// more input), the plans are the same, so the datapath runs nothing
	// but a pod pass for the second (runkind.go).
	f.a.add(keyDatapath, false)
	first := f.until(t, func(w dpWant) bool { return w.draining != nil })
	f.a.add(keyDatapath, false)
	again := f.until(t, func(dpWant) bool { return true })
	assert.True(t, samePodless(&first, &again), "the same inputs plan the same")
}

// An address the guard refuses (its map full) is not acked, so its slices
// stay Pending (§6.10).
func TestHoldGuardRefuses(t *testing.T) {
	w := &winners{}
	w.set(map[string]string{"192.0.2.10": testNode})
	a1 := netip.MustParseAddr("192.0.2.10")
	g := &fakeGuard{calls: make(chan string, 100), fail: map[netip.Addr]bool{a1: true}}
	f := holding(t, w, g, testNodeObj, address("a1", "192.0.2.10", "Local", "ee1"),
		endpoints("ee1", "192.0.2.10", "Local", 3, purelbv2.EgressSlice{Index: 9, Node: "n2", State: "Pending"}))
	require.Eventually(t, func() bool {
		for _, c := range g.drain() {
			if c == "192.0.2.10 true ports=[] slices=[{36864 4096}]" {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "the guard was asked")
	got := f.until(t, func(dpWant) bool { return true })
	assert.Empty(t, got.hold.acks)
	assert.False(t, got.hold.addrs[a1].Held)
	// Reported for the policy (Guarded=False GuardMapFull), not acked.
	require.Eventually(t, func() bool {
		ens, err := f.purelb.PurelbV2().EgressNodeStates().Get(context.Background(), testNode, metav1.GetOptions{})
		return err == nil && len(ens.Status.AddressFaults) == 1 && ens.Status.AddressFaults[0].Reason == "GuardMapFull"
	}, 5*time.Second, 20*time.Millisecond)
	assert.Empty(t, f.announcing())
}

// TestCounted: a node keeps traffic counters only for addresses its programs
// can count: held, PerPod-owned, or with a slice of its own.
func TestCounted(t *testing.T) {
	self, other := datapath.NodeID("self"), datapath.NodeID("other")
	entries := func(a datapath.Address, slices map[uint16]uint64) *datapath.AddressEntries {
		return &datapath.AddressEntries{Address: a, Slices: slices}
	}
	assert.True(t, counted(self, entries(datapath.Address{Held: true}, nil)), "held")
	assert.True(t, counted(self, entries(datapath.Address{WholeOwner: self}, nil)), "PerPod here")
	assert.True(t, counted(self, entries(datapath.Address{}, map[uint16]uint64{1: other, 2: self})), "a slice of its own")
	assert.False(t, counted(self, entries(datapath.Address{WholeOwner: other}, nil)), "PerPod elsewhere")
	assert.False(t, counted(self, entries(datapath.Address{}, map[uint16]uint64{1: other})), "others' slices")
	assert.False(t, counted(self, entries(datapath.Address{}, nil)), "known only")
}
