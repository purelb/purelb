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
	"sync"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/datapath"
)

// A new slot's RPDB rule is in place before its nft chain (its classify
// verdict and SNAT): prohibit first, then the chain, then the steering's
// own target. Chain first, the slot's flows were routed by main, with the
// egress address as source, out of a node that doesn't hold it, for the
// apply's window between them (or until a retry, when a step in between
// failed).
func TestNetnsSlotRuleBeforeItsChain(t *testing.T) {
	dir := sandbox(t)
	eth0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	require.NoError(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.ParseIP("10.0.0.254")}))
	pod4 := netip.MustParseAddr("10.244.1.5")
	podNetnsAt(t, "vpod0", "10.244.1.5/24")
	eg, eg2 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	stage := func(slots ...uint8) *datapath.PodStage {
		st := &datapath.PodStage{SourceIP: true, Pods: map[netip.Addr]uint8{pod4: 3}, PodSets: map[uint8][]string{3: {"p0"}},
			Policies: map[string]datapath.Policy{}, Slots: map[uint8]datapath.Slot{}}
		var inc []datapath.Destination
		for i, s := range slots {
			addr := []netip.Addr{eg, eg2}[i]
			st.Slots[s] = datapath.Slot{Addr: addr, First: 20480, Last: 24575}
			inc = append(inc, datapath.Destination{Prefixes: []netip.Prefix{netip.MustParsePrefix([]string{"198.51.100.0/24", "203.0.113.0/24"}[i])}})
			st.Policies[[]string{"p0", "p1"}[i]] = datapath.Policy{V4: &datapath.PolicyFamily{Include: inc[i : i+1], Slot: s, Address: addr}}
		}
		st.PodSets[3] = []string{"p0", "p1"}[:len(slots)]
		return st
	}
	a := newNetnsAgent(dir)
	w := want(node("node-b", "10.0.0.2", ""))
	w.podsKnown = true
	w.pods = []dpPod{{name: "voice/a", v4: pod4, podSet: 3}}
	w.stage = stage(4)
	w.steer = map[uint8]dpSteer{4: {addr: eg, holders: []string{"node-b"}, mtu: 1400}}
	apply(t, a, w)

	// Record the kernel's events for the next apply, which adds slot 5:
	// its chain, then its rule. Subscribed here, on the sandbox's thread.
	type ev struct {
		what string
		at   time.Time
	}
	var mu sync.Mutex
	var evs []ev
	rec := func(s string) {
		mu.Lock()
		evs = append(evs, ev{s, time.Now()})
		mu.Unlock()
	}
	rules, err := nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_IPV4_RULE)
	require.NoError(t, err)
	defer rules.Close()
	go func() {
		for {
			msgs, _, err := rules.Receive()
			if err != nil {
				return
			}
			for _, m := range msgs {
				if m.Header.Type == unix.RTM_NEWRULE {
					rec("rule")
				}
			}
		}
	}()
	c, err := nftables.New()
	require.NoError(t, err)
	// Every action (watchNft: the library's action filter drops every
	// message).
	m := nftables.NewMonitor(nftables.WithMonitorAction(nftables.MonitorActionAny), nftables.WithMonitorObject(nftables.MonitorObjectAny))
	ch, err := c.AddMonitor(m)
	require.NoError(t, err)
	defer m.Close()
	go func() {
		for e := range ch {
			if chn, ok := e.Data.(*nftables.Chain); ok && e.Type == nftables.MonitorEventTypeNewChain && chn.Name == "sn_5" {
				rec("chain sn_5")
			}
		}
	}()

	w.stage = stage(4, 5)
	w.steer = map[uint8]dpSteer{4: {addr: eg, holders: []string{"node-b"}, mtu: 1400},
		5: {addr: eg2, holders: []string{"node-b"}, mtu: 1400}}
	apply(t, a, w)
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, len(evs), 2, "slot 5's rule and chain: %+v", evs)
	assert.Equal(t, "rule", evs[0].what, "the slot's rule before its chain: %+v", evs)
	assert.Contains(t, egressRules(t), "90 0x5 7700", "steering's own target")
	assert.NotContains(t, egressRules(t), "90 0x5 7799", "the interim prohibit rule is gone")
}
