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

package local

import (
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	ptu "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// A Service address something else deletes is counted and every Service
// synced, which adds it back; both families. Not: an address egress
// placed, our own withdrawal, or an address still on another interface.
func TestNetnsReaddDeleted(t *testing.T) {
	a, eth1, dummy := placeSandbox(t)
	sc := &syncCounter{}
	a.client = sc
	a.election = &fakeElection{winner: "n1"}
	cfg := a.cfg.Load()
	announce := func(name, ip string, bits int) {
		t.Helper()
		svc := lbSvc(ip)
		svc.Namespace, svc.Name = "default", name
		svc.Annotations = map[string]string{purelbv2.SkipIPv6DADAnnotation: "true"}
		lbIP := net.ParseIP(ip)
		require.NoError(t, a.announceLocal(cfg, svc, nil, eth1, lbIP, net.IPNet{IP: lbIP, Mask: net.CIDRMask(bits, len(lbIP.To16())*8)}))
	}
	add := func(link netlink.Link, cidr string) {
		t.Helper()
		addr, err := netlink.ParseAddr(cidr)
		require.NoError(t, err)
		addr.Flags = unix.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(link, addr))
	}
	del := func(link netlink.Link, ip string) { // as listed: ip addr del
		t.Helper()
		addr := addrOn(t, link, ip)
		require.NotNil(t, addr, ip)
		require.NoError(t, netlink.AddrDel(link, addr))
	}
	announce("v4", "192.0.2.30", 24)
	announce("v6", "2001:db8:1::30", 64)
	announce("mine", "192.0.2.31", 24)
	announce("twice", "192.0.2.32", 24)
	add(dummy, "192.0.2.32/32") // also on another interface
	add(eth1, "192.0.2.33/24")
	a.announced.Store(renewalKey("egress/0b7e", "192.0.2.33"), egressPlaced{})

	ch := make(chan netlink.AddrUpdate, 64)
	done := make(chan struct{})
	defer close(done)
	require.NoError(t, netlink.AddrSubscribeWithOptions(ch, done, netlink.AddrSubscribeOptions{}))
	readded, syncs := ptu.ToFloat64(addressReadded), sc.n.Load()

	del(eth1, "192.0.2.30")
	del(eth1, "2001:db8:1::30")
	require.NoError(t, a.deleteAddress("default/mine", "test", net.ParseIP("192.0.2.31")))
	del(eth1, "192.0.2.32")
	del(eth1, "192.0.2.33")

	// The deletions are queued; followDeletes handles them on this
	// thread, which is in the namespace, until stop.
	stop := make(chan struct{})
	time.AfterFunc(500*time.Millisecond, func() { close(stop) })
	a.followDeletes(stop, ch)
	assert.Equal(t, readded+2, ptu.ToFloat64(addressReadded), "the IPv4 and IPv6 Service addresses")
	assert.Equal(t, syncs+2, sc.n.Load(), "a sync for each")
}

// A conflict counts when another host answers both probes; it is reported
// once. Not when the answer goes by the second probe, no host answers, or
// the node stops announcing the address meanwhile.
func TestWatchConflict(t *testing.T) {
	other := net.HardwareAddr{0x02, 0, 0, 0, 0, 0x99}
	for _, tc := range []struct {
		name     string
		answers  []net.HardwareAddr
		withdraw bool
		conflict bool
	}{
		{"answered twice", []net.HardwareAddr{other, other}, false, true},
		{"gone by the recheck", []net.HardwareAddr{other, nil}, false, false},
		{"no answer", []net.HardwareAddr{nil, nil}, false, false},
		{"withdrawn meanwhile", []net.HardwareAddr{other, other}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ip := net.ParseIP("192.0.2.70")
			key := renewalKey("default/web", ip.String())
			a := &announcer{logger: log.NewNopLogger(), conflictWaits: []time.Duration{time.Millisecond, time.Millisecond}}
			a.announced.Store(key, struct{}{})
			var probes atomic.Int32
			a.probe = func(string, net.IP) (net.HardwareAddr, error) {
				n := probes.Add(1)
				if tc.withdraw {
					a.announced.Delete(key)
				}
				return tc.answers[n-1], nil
			}
			before := ptu.ToFloat64(addressConflicts.WithLabelValues(ip.String()))
			reported := make(chan net.HardwareAddr, 2)
			a.watchConflict("eth1", ip, key, func(mac net.HardwareAddr) { reported <- mac })
			require.Eventually(t, func() bool {
				_, busy := a.probing.Load(ip.String())
				return !busy
			}, 5*time.Second, time.Millisecond)
			if tc.conflict {
				assert.Equal(t, before+1, ptu.ToFloat64(addressConflicts.WithLabelValues(ip.String())))
				require.Len(t, reported, 1)
				assert.Equal(t, other, <-reported)
				return
			}
			assert.Equal(t, before, ptu.ToFloat64(addressConflicts.WithLabelValues(ip.String())))
			assert.Empty(t, reported)
		})
	}
}

// probeConflict finds another host answering for the address, and nothing
// when no other host has it. The two ends of a veth pair are the two
// hosts; arp_ignore keeps each end answering only for its own addresses.
func TestNetnsProbeConflict(t *testing.T) {
	_, _, _ = placeSandbox(t)
	require.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "pv0"}, PeerName: "pv1"}))
	for _, name := range []string{"pv0", "pv1"} {
		require.NoError(t, os.WriteFile("/proc/sys/net/ipv4/conf/"+name+"/arp_ignore", []byte("1"), 0o644))
		link, err := netlink.LinkByName(name)
		require.NoError(t, err)
		require.NoError(t, netlink.LinkSetUp(link))
	}
	pv0, err := netlink.LinkByName("pv0")
	require.NoError(t, err)
	pv1, err := netlink.LinkByName("pv1")
	require.NoError(t, err)
	for link, cidr := range map[netlink.Link]string{pv0: "198.51.100.1/24", pv1: "198.51.100.2/24"} {
		addr, err := netlink.ParseAddr(cidr)
		require.NoError(t, err)
		require.NoError(t, netlink.AddrAdd(link, addr))
	}

	mac, err := probeConflict("pv0", net.ParseIP("198.51.100.2"))
	require.NoError(t, err)
	assert.Equal(t, pv1.Attrs().HardwareAddr, mac, "pv1 has it")

	mac, err = probeConflict("pv0", net.ParseIP("198.51.100.9"))
	require.NoError(t, err)
	assert.Nil(t, mac, "no host has it")
}
