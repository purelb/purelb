// Copyright 2020-2026 Acnodal Inc.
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
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/mdlayher/ndp"
	ptu "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"purelb.io/internal/egresshook"
	"purelb.io/internal/replyroute"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

func intPtr(i int) *int {
	return &i
}

func boolPtr(b bool) *bool {
	return &b
}

func TestRenewalKey(t *testing.T) {
	tests := []struct {
		name     string
		svcName  string
		ip       string
		expected string
	}{
		{
			name:     "basic key",
			svcName:  "default/my-service",
			ip:       "192.168.1.100",
			expected: "default/my-service:192.168.1.100",
		},
		{
			name:     "ipv6 address",
			svcName:  "kube-system/lb-svc",
			ip:       "2001:db8::1",
			expected: "kube-system/lb-svc:2001:db8::1",
		},
		{
			name:     "empty namespace",
			svcName:  "/service",
			ip:       "10.0.0.1",
			expected: "/service:10.0.0.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := renewalKey(tt.svcName, tt.ip)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// nopServiceEvent is a k8s.ServiceEvent that discards events, for tests that
// exercise code paths which emit Kubernetes events.
type nopServiceEvent struct{}

func (nopServiceEvent) Infof(runtime.Object, string, string, ...interface{})  {}
func (nopServiceEvent) Errorf(runtime.Object, string, string, ...interface{}) {}
func (nopServiceEvent) ForceSync()                                            {}

func lbSvc(ips ...string) *v1.Service {
	svc := &v1.Service{}
	for _, ip := range ips {
		svc.Status.LoadBalancer.Ingress = append(svc.Status.LoadBalancer.Ingress,
			v1.LoadBalancerIngress{IP: ip})
	}
	return svc
}

// TestReconcileSlots covers the one place that writes this node's
// announcing-* entries: they are rebuilt from slots on every sync, whatever
// the annotation said before.
func TestReconcileSlots(t *testing.T) {
	const nsName = "default/test-svc"
	for _, fam := range []struct {
		name, key, ip, ip2 string
	}{
		{"IPv4", "purelb.io/announcing-IPv4", "192.0.2.10", "192.0.2.11"},
		{"IPv6", "purelb.io/announcing-IPv6", "2001:db8::10", "2001:db8::11"},
	} {
		// run reconciles svc (ingress ips) with the given annotation value
		// on node-a, which holds a slot on eth0 for each address in held.
		run := func(ann string, ingress []string, held ...string) (*v1.Service, *announcer) {
			a := &announcer{myNode: "node-a", client: nopServiceEvent{}, slots: map[string]string{}}
			for _, ip := range held {
				a.slots[renewalKey(nsName, ip)] = "eth0"
			}
			svc := lbSvc(ingress...)
			if ann != "" {
				svc.Annotations = map[string]string{fam.key: ann}
			}
			a.reconcileSlots(svc, nsName)
			return svc, a
		}
		mine, other := "node-a,eth0,"+fam.ip, "node-b,eth0,"+fam.ip
		mine2, other2 := "node-a,eth0,"+fam.ip2, "node-b,eth0,"+fam.ip2

		t.Run(fam.name+" a held address gets an entry, nil annotations included", func(t *testing.T) {
			svc, _ := run("", []string{fam.ip}, fam.ip)
			assert.Equal(t, mine, svc.Annotations[fam.key])
		})

		t.Run(fam.name+" taking an address from another node replaces its entry and counts a steal", func(t *testing.T) {
			before := ptu.ToFloat64(announceSlotSteals.WithLabelValues("node-b"))
			svc, _ := run(other, []string{fam.ip}, fam.ip)
			assert.Equal(t, mine, svc.Annotations[fam.key])
			assert.Equal(t, before+1, ptu.ToFloat64(announceSlotSteals.WithLabelValues("node-b")))
		})

		t.Run(fam.name+" another node's entry for another live address stays (multi-pool)", func(t *testing.T) {
			svc, _ := run(other2, []string{fam.ip, fam.ip2}, fam.ip)
			assert.Equal(t, mine+" "+other2, svc.Annotations[fam.key])
		})

		t.Run(fam.name+" an unchanged entry is rewritten identically, so nothing is written", func(t *testing.T) {
			svc, _ := run(mine, []string{fam.ip}, fam.ip)
			assert.Equal(t, mine, svc.Annotations[fam.key])
		})

		t.Run(fam.name+" an entry for an address this node doesn't hold goes, and the key with it", func(t *testing.T) {
			svc, _ := run(mine, []string{fam.ip})
			_, present := svc.Annotations[fam.key]
			assert.False(t, present, "an empty annotation key is deleted, not left blank")
		})

		t.Run(fam.name+" this node's entry for an address the Service no longer has goes", func(t *testing.T) {
			svc, _ := run(mine+" "+other2, []string{fam.ip2})
			assert.Equal(t, other2, svc.Annotations[fam.key])
		})

		t.Run(fam.name+" without a slot, other nodes' entries stay, stale ones included", func(t *testing.T) {
			// Only a node holding an address sweeps: one that holds nothing
			// writes nothing for other nodes.
			svc, _ := run(other+" "+other2, []string{fam.ip2})
			assert.Equal(t, other+" "+other2, svc.Annotations[fam.key])
		})

		t.Run(fam.name+" holding a slot sweeps other nodes' entries for addresses the Service no longer has", func(t *testing.T) {
			svc, _ := run(other, []string{fam.ip2}, fam.ip2)
			assert.Equal(t, mine2, svc.Annotations[fam.key])
		})
	}

	t.Run("each family is reconciled from its own addresses", func(t *testing.T) {
		a := &announcer{myNode: "node-a", client: nopServiceEvent{},
			slots: map[string]string{renewalKey(nsName, "192.0.2.10"): "eth0"}}
		svc := lbSvc("192.0.2.10", "2001:db8::10")
		svc.Annotations = map[string]string{"purelb.io/announcing-IPv6": "node-b,eth0,2001:db8::10"}
		a.reconcileSlots(svc, nsName)
		assert.Equal(t, "node-a,eth0,192.0.2.10", svc.Annotations["purelb.io/announcing-IPv4"])
		assert.Equal(t, "node-b,eth0,2001:db8::10", svc.Annotations["purelb.io/announcing-IPv6"])
	})
}

// TestOtherAnnouncerOf covers the reference count that decides whether a
// shared IP may be withdrawn. The bug this replaces counted entries in
// svcIngresses, which holds every LoadBalancer Service the node has seen
// whether or not it won the election, so two services sharing an IP each
// found the other and both declined to withdraw -- leaving the address on a
// node that had lost the election while the winner also announced it.
func TestOtherAnnouncerOf(t *testing.T) {
	const shared = "192.168.1.100"

	tests := []struct {
		name      string
		announced []string // keys already in a.announced
		addr      string
		wantOther string
		wantInUse bool
	}{
		{
			name:      "nothing announced",
			announced: nil,
			addr:      shared,
			wantInUse: false,
		},
		{
			name:      "only this service announced it, and it was already removed",
			announced: []string{},
			addr:      shared,
			wantInUse: false,
		},
		{
			name:      "another service on this node still announces it",
			announced: []string{"ns/other:" + shared},
			addr:      shared,
			wantOther: "ns/other",
			wantInUse: true,
		},
		{
			name:      "other service announces a different address",
			announced: []string{"ns/other:192.168.1.101"},
			addr:      shared,
			wantInUse: false,
		},
		{
			name:      "ipv6 shared address splits on the first colon",
			announced: []string{"ns/other:2001:db8::1"},
			addr:      "2001:db8::1",
			wantOther: "ns/other",
			wantInUse: true,
		},
		{
			name:      "ipv6 near-miss is not a match",
			announced: []string{"ns/other:2001:db8::11"},
			addr:      "2001:db8::1",
			wantInUse: false,
		},
		{
			name:      "address that is a suffix of another is not a match",
			announced: []string{"ns/other:110.0.0.1"},
			addr:      "10.0.0.1",
			wantInUse: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &announcer{}
			for _, k := range tt.announced {
				a.announced.Store(k, struct{}{})
			}

			other, inUse := a.otherAnnouncerOf(net.ParseIP(tt.addr))

			assert.Equal(t, tt.wantInUse, inUse)
			if tt.wantInUse {
				assert.Equal(t, tt.wantOther, other)
			}
		})
	}
}

// A Service this node knows about but never announced must not block
// withdrawal. This is the exact shape of the reproduced bug: both services
// sharing the IP are present in svcIngresses, but only the election winner
// holds an entry in announced.
func TestOtherAnnouncerOf_IgnoresUnannouncedServices(t *testing.T) {
	const shared = "192.168.1.100"

	a := &announcer{
		// Both services are known to this node...
		svcIngresses: map[string][]v1.LoadBalancerIngress{
			"ns/svc-a": {{IP: shared}},
			"ns/svc-b": {{IP: shared}},
		},
	}
	// ...but this node announced neither (it lost the election for both).

	other, inUse := a.otherAnnouncerOf(net.ParseIP(shared))
	assert.False(t, inUse, "a service this node never announced must not hold a reference")
	assert.Empty(t, other)
}

func TestGetLocalAddressOptions_Defaults(t *testing.T) {
	// nil snapshot == not configured; the helper must still yield defaults.
	opts := getLocalAddressOptions(nil)

	assert.Equal(t, 300, opts.ValidLft, "default ValidLft should be 300")
	assert.Equal(t, 300, opts.PreferedLft, "default PreferedLft should be 300")
	assert.True(t, opts.NoPrefixRoute, "default NoPrefixRoute should be true")
}

func TestGetLocalAddressOptions_WithConfig(t *testing.T) {
	tests := []struct {
		name              string
		validLifetime     *int
		preferredLifetime *int
		noPrefixRoute     *bool
		expectedValid     int
		expectedPreferred int
		expectedNoPrefix  bool
	}{
		{
			name:              "explicit values",
			validLifetime:     intPtr(600),
			preferredLifetime: intPtr(300),
			noPrefixRoute:     boolPtr(false),
			expectedValid:     600,
			expectedPreferred: 300,
			expectedNoPrefix:  false,
		},
		{
			name:              "permanent (zero lifetime)",
			validLifetime:     intPtr(0),
			preferredLifetime: intPtr(0),
			noPrefixRoute:     boolPtr(true),
			expectedValid:     0,
			expectedPreferred: 0,
			expectedNoPrefix:  true,
		},
		{
			name:              "minimum lifetime enforcement",
			validLifetime:     intPtr(30), // Below 60s minimum
			preferredLifetime: nil,
			noPrefixRoute:     nil,
			expectedValid:     60, // Should be clamped to 60
			expectedPreferred: 60, // Should match valid
			expectedNoPrefix:  true,
		},
		{
			name:              "preferred capped to valid",
			validLifetime:     intPtr(120),
			preferredLifetime: intPtr(300), // Greater than valid
			noPrefixRoute:     nil,
			expectedValid:     120,
			expectedPreferred: 120, // Should be capped to valid
			expectedNoPrefix:  true,
		},
		{
			name:              "only valid lifetime set",
			validLifetime:     intPtr(180),
			preferredLifetime: nil,
			noPrefixRoute:     nil,
			expectedValid:     180,
			expectedPreferred: 180, // Should default to valid
			expectedNoPrefix:  true,
		},
		{
			name:              "edge case: exactly 60s",
			validLifetime:     intPtr(60),
			preferredLifetime: intPtr(60),
			noPrefixRoute:     boolPtr(true),
			expectedValid:     60,
			expectedPreferred: 60,
			expectedNoPrefix:  true,
		},
		{
			name:              "edge case: 59s should clamp to 60s",
			validLifetime:     intPtr(59),
			preferredLifetime: nil,
			noPrefixRoute:     nil,
			expectedValid:     60,
			expectedPreferred: 60,
			expectedNoPrefix:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &announcerConfig{
				spec: &purelbv2.LBNodeAgentLocalSpec{
					AddressConfig: &purelbv2.AddressConfig{
						LocalInterface: &purelbv2.InterfaceAddressConfig{
							ValidLifetime:     tt.validLifetime,
							PreferredLifetime: tt.preferredLifetime,
							NoPrefixRoute:     tt.noPrefixRoute,
						},
					},
				},
			}

			opts := getLocalAddressOptions(c)

			assert.Equal(t, tt.expectedValid, opts.ValidLft, "ValidLft mismatch")
			assert.Equal(t, tt.expectedPreferred, opts.PreferedLft, "PreferedLft mismatch")
			assert.Equal(t, tt.expectedNoPrefix, opts.NoPrefixRoute, "NoPrefixRoute mismatch")
		})
	}
}

func TestGetDummyAddressOptions_Defaults(t *testing.T) {
	// nil snapshot == not configured; the helper must still yield defaults.
	opts := getDummyAddressOptions(nil)

	assert.Equal(t, 0, opts.ValidLft, "default ValidLft should be 0 (permanent)")
	assert.Equal(t, 0, opts.PreferedLft, "default PreferedLft should be 0 (permanent)")
	assert.False(t, opts.NoPrefixRoute, "default NoPrefixRoute should be false")
}

func TestGetDummyAddressOptions_WithConfig(t *testing.T) {
	tests := []struct {
		name              string
		validLifetime     *int
		preferredLifetime *int
		noPrefixRoute     *bool
		expectedValid     int
		expectedPreferred int
		expectedNoPrefix  bool
	}{
		{
			name:              "explicit finite values",
			validLifetime:     intPtr(300),
			preferredLifetime: intPtr(150),
			noPrefixRoute:     boolPtr(true),
			expectedValid:     300,
			expectedPreferred: 150,
			expectedNoPrefix:  true,
		},
		{
			name:              "minimum lifetime enforcement",
			validLifetime:     intPtr(10), // Below 60s minimum
			preferredLifetime: nil,
			noPrefixRoute:     nil,
			expectedValid:     60, // Should be clamped to 60
			expectedPreferred: 60, // Should match valid
			expectedNoPrefix:  false,
		},
		{
			name:              "preferred capped to valid",
			validLifetime:     intPtr(100),
			preferredLifetime: intPtr(200), // Greater than valid
			noPrefixRoute:     nil,
			expectedValid:     100,
			expectedPreferred: 100, // Should be capped to valid
			expectedNoPrefix:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &announcerConfig{
				spec: &purelbv2.LBNodeAgentLocalSpec{
					AddressConfig: &purelbv2.AddressConfig{
						DummyInterface: &purelbv2.InterfaceAddressConfig{
							ValidLifetime:     tt.validLifetime,
							PreferredLifetime: tt.preferredLifetime,
							NoPrefixRoute:     tt.noPrefixRoute,
						},
					},
				},
			}

			opts := getDummyAddressOptions(c)

			assert.Equal(t, tt.expectedValid, opts.ValidLft, "ValidLft mismatch")
			assert.Equal(t, tt.expectedPreferred, opts.PreferedLft, "PreferedLft mismatch")
			assert.Equal(t, tt.expectedNoPrefix, opts.NoPrefixRoute, "NoPrefixRoute mismatch")
		})
	}
}

func TestGetAddressOptions_NilConfigLevels(t *testing.T) {
	// Test various levels of nil config to ensure no panics

	tests := []struct {
		name   string
		config *purelbv2.LBNodeAgentLocalSpec
	}{
		{
			name:   "nil config",
			config: nil,
		},
		{
			name:   "nil AddressConfig",
			config: &purelbv2.LBNodeAgentLocalSpec{},
		},
		{
			name: "nil LocalInterface",
			config: &purelbv2.LBNodeAgentLocalSpec{
				AddressConfig: &purelbv2.AddressConfig{},
			},
		},
		{
			name: "nil DummyInterface",
			config: &purelbv2.LBNodeAgentLocalSpec{
				AddressConfig: &purelbv2.AddressConfig{},
			},
		},
	}

	// A nil spec never appears in a published snapshot -- "not configured"
	// is a nil *announcerConfig -- so that case maps to a nil snapshot.
	snapshot := func(spec *purelbv2.LBNodeAgentLocalSpec) *announcerConfig {
		if spec == nil {
			return nil
		}
		return &announcerConfig{spec: spec}
	}

	for _, tt := range tests {
		t.Run(tt.name+" local", func(t *testing.T) {
			// Should not panic
			opts := getLocalAddressOptions(snapshot(tt.config))
			assert.Equal(t, 300, opts.ValidLft, "default ValidLft")
		})

		t.Run(tt.name+" dummy", func(t *testing.T) {
			// Should not panic
			opts := getDummyAddressOptions(snapshot(tt.config))
			assert.Equal(t, 0, opts.ValidLft, "default ValidLft")
		})
	}
}

func TestScheduleRenewal_PermanentAddress(t *testing.T) {
	a := &announcer{
		logger: log.NewNopLogger(),
	}

	lbIPNet := net.IPNet{
		IP:   net.ParseIP("192.168.1.100"),
		Mask: net.CIDRMask(24, 32),
	}

	// Permanent address (ValidLft=0) should not schedule a renewal
	opts := AddressOptions{ValidLft: 0, PreferedLft: 0}
	a.scheduleRenewal("default/test-svc", lbIPNet, nil, opts)

	// Verify no renewal was scheduled
	key := renewalKey("default/test-svc", "192.168.1.100")
	_, exists := a.addressRenewals.Load(key)
	assert.False(t, exists, "permanent address should not have renewal scheduled")
}

func TestScheduleRenewal_FiniteLifetime(t *testing.T) {
	a := &announcer{
		logger: log.NewNopLogger(),
	}

	lbIPNet := net.IPNet{
		IP:   net.ParseIP("192.168.1.100"),
		Mask: net.CIDRMask(24, 32),
	}

	// Finite lifetime should schedule a renewal
	opts := AddressOptions{ValidLft: 300, PreferedLft: 300}
	a.scheduleRenewal("default/test-svc", lbIPNet, nil, opts)

	// Verify renewal was scheduled
	key := renewalKey("default/test-svc", "192.168.1.100")
	val, exists := a.addressRenewals.Load(key)
	assert.True(t, exists, "finite lifetime should have renewal scheduled")

	renewal := val.(*addressRenewal)
	assert.Equal(t, 150*time.Second, renewal.interval, "renewal interval should be 50% of lifetime")

	// Clean up timer
	renewal.stopTimer()
}

func TestScheduleRenewal_MinimumInterval(t *testing.T) {
	a := &announcer{
		logger: log.NewNopLogger(),
	}

	lbIPNet := net.IPNet{
		IP:   net.ParseIP("192.168.1.100"),
		Mask: net.CIDRMask(24, 32),
	}

	// Very short lifetime should still have minimum 30s interval
	opts := AddressOptions{ValidLft: 60, PreferedLft: 60}
	a.scheduleRenewal("default/test-svc", lbIPNet, nil, opts)

	key := renewalKey("default/test-svc", "192.168.1.100")
	val, exists := a.addressRenewals.Load(key)
	assert.True(t, exists, "renewal should be scheduled")

	renewal := val.(*addressRenewal)
	// 60/2 = 30s, which equals the minimum
	assert.Equal(t, 30*time.Second, renewal.interval, "renewal interval should be at minimum 30s")

	// Clean up timer
	renewal.stopTimer()
}

func TestScheduleRenewal_ReplacesExisting(t *testing.T) {
	a := &announcer{
		logger: log.NewNopLogger(),
	}

	lbIPNet := net.IPNet{
		IP:   net.ParseIP("192.168.1.100"),
		Mask: net.CIDRMask(24, 32),
	}

	// Schedule first renewal
	opts1 := AddressOptions{ValidLft: 300, PreferedLft: 300}
	a.scheduleRenewal("default/test-svc", lbIPNet, nil, opts1)

	key := renewalKey("default/test-svc", "192.168.1.100")
	val1, _ := a.addressRenewals.Load(key)
	renewal1 := val1.(*addressRenewal)
	interval1 := renewal1.interval

	// Schedule second renewal with different options - should replace
	opts2 := AddressOptions{ValidLft: 600, PreferedLft: 600}
	a.scheduleRenewal("default/test-svc", lbIPNet, nil, opts2)

	val2, exists := a.addressRenewals.Load(key)
	assert.True(t, exists, "renewal should still exist")

	renewal2 := val2.(*addressRenewal)
	assert.Equal(t, 300*time.Second, renewal2.interval, "new renewal should have updated interval")
	assert.NotEqual(t, interval1, renewal2.interval, "interval should be different after replacement")

	// Clean up timer
	renewal2.stopTimer()
}

func TestCancelRenewal(t *testing.T) {
	a := &announcer{
		logger: log.NewNopLogger(),
	}

	lbIPNet := net.IPNet{
		IP:   net.ParseIP("192.168.1.100"),
		Mask: net.CIDRMask(24, 32),
	}

	// Schedule a renewal
	opts := AddressOptions{ValidLft: 300, PreferedLft: 300}
	a.scheduleRenewal("default/test-svc", lbIPNet, nil, opts)

	key := renewalKey("default/test-svc", "192.168.1.100")
	_, exists := a.addressRenewals.Load(key)
	assert.True(t, exists, "renewal should be scheduled before cancel")

	// Cancel the renewal
	a.cancelRenewal("default/test-svc", "192.168.1.100")

	_, exists = a.addressRenewals.Load(key)
	assert.False(t, exists, "renewal should be removed after cancel")
}

func TestCancelRenewal_NonExistent(t *testing.T) {
	a := &announcer{
		logger: log.NewNopLogger(),
	}

	// Should not panic when canceling non-existent renewal
	a.cancelRenewal("default/nonexistent", "192.168.1.100")
}

func TestScheduleRenewal_ConcurrentAccess(t *testing.T) {
	a := &announcer{
		logger: log.NewNopLogger(),
	}

	var wg sync.WaitGroup
	numGoroutines := 10

	// Concurrently schedule and cancel renewals
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			ip := net.ParseIP("192.168.1.100")
			lbIPNet := net.IPNet{IP: ip, Mask: net.CIDRMask(24, 32)}
			opts := AddressOptions{ValidLft: 300, PreferedLft: 300}

			// Alternate between scheduling and canceling
			if idx%2 == 0 {
				a.scheduleRenewal("default/test-svc", lbIPNet, nil, opts)
			} else {
				a.cancelRenewal("default/test-svc", "192.168.1.100")
			}
		}(i)
	}

	wg.Wait()

	// Clean up any remaining timers
	a.addressRenewals.Range(func(key, val interface{}) bool {
		val.(*addressRenewal).stopTimer()
		return true
	})
}

func TestAddressOptions_Struct(t *testing.T) {
	// Test that AddressOptions struct works correctly
	opts := AddressOptions{
		ValidLft:      300,
		PreferedLft:   150,
		NoPrefixRoute: true,
	}

	assert.Equal(t, 300, opts.ValidLft)
	assert.Equal(t, 150, opts.PreferedLft)
	assert.True(t, opts.NoPrefixRoute)
	assert.False(t, opts.SkipDAD, "SkipDAD should default to false")
}

func TestAddressOptions_SkipDAD(t *testing.T) {
	opts := AddressOptions{
		ValidLft:      300,
		PreferedLft:   150,
		NoPrefixRoute: true,
		SkipDAD:       true,
	}

	assert.True(t, opts.SkipDAD, "SkipDAD should be true when explicitly set")
	assert.Equal(t, 300, opts.ValidLft, "other fields should be unaffected")
	assert.True(t, opts.NoPrefixRoute, "other fields should be unaffected")
}

// A permanent deprecated address must reach netlink with a non-zero valid
// lifetime: netlink sends IFA_CACHEINFO only when a lifetime is non-zero,
// and without it the kernel adds the address permanent and *preferred* --
// the bug that left validLifetime:0 IPv6 VIPs and every kube-lb0 IPv6 VIP
// eligible as a source address.
func TestNetlinkAddrDeprecated(t *testing.T) {
	ipNet := net.IPNet{IP: net.ParseIP("2001:db8::1"), Mask: net.CIDRMask(64, 128)}

	tests := []struct {
		name                     string
		opts                     AddressOptions
		wantValid, wantPreferred int
	}{
		{"permanent deprecated", AddressOptions{Deprecated: true}, infiniteLifetime, 0},
		{"finite deprecated", AddressOptions{ValidLft: 300, PreferedLft: 300, Deprecated: true}, 300, 0},
		{"permanent preferred", AddressOptions{}, 0, 0},
		{"finite preferred", AddressOptions{ValidLft: 300, PreferedLft: 150}, 300, 150},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, err := netlinkAddr(ipNet, tt.opts)
			require.NoError(t, err)
			assert.Equal(t, tt.wantValid, addr.ValidLft)
			assert.Equal(t, tt.wantPreferred, addr.PreferedLft)
		})
	}

	addr, err := netlinkAddr(ipNet, AddressOptions{Deprecated: true, NoPrefixRoute: true, SkipDAD: true})
	require.NoError(t, err)
	assert.Equal(t, 0x200|0x02, addr.Flags, "deprecation must not disturb the other flags")
}

// Deprecating a permanent address must not make it look finite to the
// renewal scheduler: the infinite lifetime lives only in the netlink
// address, never in the options renewal reads.
func TestScheduleRenewal_PermanentDeprecated(t *testing.T) {
	a := &announcer{logger: log.NewNopLogger()}
	lbIPNet := net.IPNet{IP: net.ParseIP("2001:db8::1"), Mask: net.CIDRMask(64, 128)}

	a.scheduleRenewal("default/test-svc", lbIPNet, nil, AddressOptions{Deprecated: true})

	_, exists := a.addressRenewals.Load(renewalKey("default/test-svc", "2001:db8::1"))
	assert.False(t, exists, "a permanent deprecated address needs no renewal")
}

// What the kernel actually records for a permanent deprecated IPv6 address.
// Needs CAP_NET_ADMIN; skipped without it. The dummy is named distinctively
// and removed on cleanup so a root run leaves nothing behind.
func TestDeprecatedAddressKernelFlags(t *testing.T) {
	const tmpDummy = "purelb-dep0" // IFNAMSIZ: at most 15 characters
	const ifaPermanent, ifaDeprecated = 0x80, 0x20

	link, err := addDummyInterface(tmpDummy)
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("needs CAP_NET_ADMIN: %v", err)
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = removeInterface(link) })

	ipNet := net.IPNet{IP: net.ParseIP("2001:db8:dead::1"), Mask: net.CIDRMask(64, 128)}
	_, err = addNetworkWithOptions(ipNet, link, AddressOptions{Deprecated: true, SkipDAD: true})
	require.NoError(t, err)

	addrs, err := netlink.AddrList(link, netlink.FAMILY_V6)
	require.NoError(t, err)
	for _, a := range addrs {
		if !a.IP.Equal(ipNet.IP) {
			continue
		}
		assert.NotZero(t, a.Flags&ifaPermanent, "address must be permanent, flags=%#x", a.Flags)
		assert.NotZero(t, a.Flags&ifaDeprecated, "address must be deprecated, flags=%#x", a.Flags)
		assert.Equal(t, 0, a.PreferedLft)
		return
	}
	t.Fatalf("%s not found on %s", ipNet.IP, tmpDummy)
}

func TestSkipDADFromServiceAnnotation(t *testing.T) {
	// This tests the annotation-reading pattern used in announceLocal():
	//   opts := a.getLocalAddressOptions()
	//   if svc.Annotations[purelbv2.SkipIPv6DADAnnotation] == "true" {
	//       opts.SkipDAD = true
	//   }

	tests := []struct {
		name        string
		annotations map[string]string
		wantSkipDAD bool
	}{
		{
			name:        "no annotation",
			annotations: map[string]string{},
			wantSkipDAD: false,
		},
		{
			name:        "annotation set to true",
			annotations: map[string]string{purelbv2.SkipIPv6DADAnnotation: "true"},
			wantSkipDAD: true,
		},
		{
			name:        "annotation set to false",
			annotations: map[string]string{purelbv2.SkipIPv6DADAnnotation: "false"},
			wantSkipDAD: false,
		},
		{
			name:        "annotation absent among other annotations",
			annotations: map[string]string{"purelb.io/allocated-by": "PureLB"},
			wantSkipDAD: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Start with default options (as getLocalAddressOptions would return)
			opts := AddressOptions{
				ValidLft:      300,
				PreferedLft:   300,
				NoPrefixRoute: true,
			}

			// Apply the annotation-reading logic from announceLocal
			if tt.annotations[purelbv2.SkipIPv6DADAnnotation] == "true" {
				opts.SkipDAD = true
			}

			assert.Equal(t, tt.wantSkipDAD, opts.SkipDAD)
		})
	}
}

// =================================================================
// v0.17.0: opt-in app-affinity election (buildPreferredNodes)
// =================================================================

// ptrBool returns &b. Required because EndpointConditions fields are pointers.
func ptrBool(b bool) *bool    { return &b }
func ptrStr(s string) *string { return &s }

// makeSlice builds a single-slice EndpointSlice list for tests. Each
// entry is (nodeName, ready, serving). nil nodeName encodes "no
// NodeName" — the helper must skip those.
func makeSlice(entries ...struct {
	nodeName *string
	ready    bool
	serving  bool
}) []*discoveryv1.EndpointSlice {
	eps := make([]discoveryv1.Endpoint, 0, len(entries))
	for _, e := range entries {
		eps = append(eps, discoveryv1.Endpoint{
			NodeName: e.nodeName,
			Conditions: discoveryv1.EndpointConditions{
				Ready:   ptrBool(e.ready),
				Serving: ptrBool(e.serving),
			},
		})
	}
	return []*discoveryv1.EndpointSlice{{Endpoints: eps}}
}

func TestBuildPreferredNodes(t *testing.T) {
	withAnnot := func(annot, sharingKey string) *v1.Service {
		s := &v1.Service{}
		s.Annotations = map[string]string{}
		if annot != "" {
			s.Annotations[purelbv2.NodeAffinityAnnotation] = annot
		}
		if sharingKey != "" {
			s.Annotations[purelbv2.SharingAnnotation] = sharingKey
		}
		return s
	}

	type entry = struct {
		nodeName *string
		ready    bool
		serving  bool
	}

	t.Run("no annotation → returns nil", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot("", ""), makeSlice(entry{ptrStr("a"), true, true}))
		assert.Nil(t, got)
	})

	t.Run("unknown annotation value → returns nil", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot("topology-zone", ""), makeSlice(entry{ptrStr("a"), true, true}))
		assert.Nil(t, got, "future-mode annotation values must opt out (treat as not-set)")
	})

	t.Run("annotation + shared-IP → returns nil (sharing exclusion)", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, "shared-1"),
			makeSlice(entry{ptrStr("a"), true, true}))
		assert.Nil(t, got, "sharing exclusion must fire even with valid annotation")
	})

	t.Run("annotation set, two Ready endpoints on different nodes → both included", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, ""),
			makeSlice(entry{ptrStr("a"), true, true}, entry{ptrStr("b"), true, true}))
		assert.ElementsMatch(t, []string{"a", "b"}, got)
	})

	t.Run("nil NodeName endpoint → skipped", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, ""),
			makeSlice(entry{nil, true, true}, entry{ptrStr("b"), true, true}))
		assert.Equal(t, []string{"b"}, got)
	})

	t.Run("Ready=false, Serving=true → INCLUDED (graceful drain)", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, ""),
			makeSlice(entry{ptrStr("draining"), false, true}))
		assert.Equal(t, []string{"draining"}, got,
			"Serving=true endpoints (terminating but draining) must stay preferred")
	})

	t.Run("Ready=false, Serving=false → skipped", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, ""),
			makeSlice(entry{ptrStr("dead"), false, false}))
		assert.Empty(t, got)
	})

	t.Run("duplicate node across endpoints → deduplicated", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, ""),
			makeSlice(entry{ptrStr("a"), true, true}, entry{ptrStr("a"), true, true}))
		assert.Equal(t, []string{"a"}, got)
	})

	t.Run("nil slice in input list → tolerated (no panic, skipped)", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, ""),
			[]*discoveryv1.EndpointSlice{nil, makeSlice(entry{ptrStr("a"), true, true})[0]})
		assert.Equal(t, []string{"a"}, got)
	})

	t.Run("empty endpoint slice list → empty preferred (NOT nil)", func(t *testing.T) {
		got := buildPreferredNodes(withAnnot(purelbv2.NodeAffinityServiceEndpoints, ""),
			[]*discoveryv1.EndpointSlice{})
		// Returns nil from append-loop never running; this is treated as
		// "opted-in but no endpoints exist" — WinnerWithPreference handles
		// it via the !len(preferred)>0 branch, falling through to standard
		// election (no fallback metric since len(preferred)==0).
		assert.Empty(t, got)
	})
}

func TestCompileLocalInterface(t *testing.T) {
	t.Run("default yields no regex", func(t *testing.T) {
		re, err := compileLocalInterface(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "default"})
		assert.NoError(t, err)
		assert.Nil(t, re)
	})

	t.Run("empty treated as default", func(t *testing.T) {
		re, err := compileLocalInterface(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: ""})
		assert.NoError(t, err)
		assert.Nil(t, re)
	})

	t.Run("regex compiled", func(t *testing.T) {
		re, err := compileLocalInterface(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "^(eth1|eth2)$"})
		assert.NoError(t, err)
		if assert.NotNil(t, re) {
			assert.True(t, re.MatchString("eth1"))
			assert.False(t, re.MatchString("eth10"))
		}
	})

	t.Run("invalid regex errors", func(t *testing.T) {
		re, err := compileLocalInterface(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "["})
		assert.Error(t, err)
		assert.Nil(t, re)
	})
}

func TestFindLocal(t *testing.T) {
	t.Run("resolves loopback address", func(t *testing.T) {
		ipnet, link, err := findLocal(regexp.MustCompile("^lo$"), "", net.ParseIP("127.0.0.1"))
		assert.NoError(t, err)
		assert.Equal(t, "lo", link.Attrs().Name)
		assert.Equal(t, "127.0.0.1/8", ipnet.String())
	})

	t.Run("exclude removes the only match", func(t *testing.T) {
		_, _, err := findLocal(regexp.MustCompile("^lo$"), "lo", net.ParseIP("127.0.0.1"))
		assert.Error(t, err)
	})

	t.Run("no matching interface", func(t *testing.T) {
		_, _, err := findLocal(regexp.MustCompile("^purelb-nomatch$"), "", net.ParseIP("127.0.0.1"))
		assert.Error(t, err)
		assert.False(t, errors.Is(err, errIndeterminate))
	})
}

func TestTryExtraInterfaces(t *testing.T) {
	loV6 := func() bool {
		lo, err := net.InterfaceByName("lo")
		if err != nil {
			return false
		}
		addrs, _ := lo.Addrs()
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() == nil && ipnet.IP.IsLoopback() {
				return true
			}
		}
		return false
	}

	a := &announcer{logger: log.NewNopLogger()}
	// tryExtraInterfaces reads its spec from the snapshot it is handed, not
	// from announcer state, so each case just builds the snapshot it wants.
	cfgFor := func(spec *purelbv2.LBNodeAgentLocalSpec) *announcerConfig {
		return &announcerConfig{spec: spec}
	}

	t.Run("resolves IPv4 on explicit interface", func(t *testing.T) {
		ipnet, link, err := a.tryExtraInterfaces(
			cfgFor(&purelbv2.LBNodeAgentLocalSpec{Interfaces: []string{"lo"}}), net.ParseIP("127.0.0.1"))
		assert.NoError(t, err)
		assert.Equal(t, "lo", link.Attrs().Name)
		assert.Equal(t, "127.0.0.1/8", ipnet.String())
	})

	t.Run("resolves IPv6 on explicit interface", func(t *testing.T) {
		if !loV6() {
			t.Skip("loopback has no IPv6 address")
		}
		_, link, err := a.tryExtraInterfaces(
			cfgFor(&purelbv2.LBNodeAgentLocalSpec{Interfaces: []string{"lo"}}), net.ParseIP("::1"))
		assert.NoError(t, err)
		assert.Equal(t, "lo", link.Attrs().Name)
	})

	t.Run("dummy interface name skipped", func(t *testing.T) {
		_, _, err := a.tryExtraInterfaces(
			cfgFor(&purelbv2.LBNodeAgentLocalSpec{Interfaces: []string{"lo"}, DummyInterface: "lo"}),
			net.ParseIP("127.0.0.1"))
		assert.Error(t, err)
	})

	t.Run("missing interface skipped without error abort", func(t *testing.T) {
		_, link, err := a.tryExtraInterfaces(
			cfgFor(&purelbv2.LBNodeAgentLocalSpec{Interfaces: []string{"purelb-does-not-exist0", "lo"}}),
			net.ParseIP("127.0.0.1"))
		assert.NoError(t, err)
		assert.Equal(t, "lo", link.Attrs().Name)
	})

	t.Run("no candidate matches", func(t *testing.T) {
		_, _, err := a.tryExtraInterfaces(
			cfgFor(&purelbv2.LBNodeAgentLocalSpec{Interfaces: []string{"purelb-does-not-exist0"}}),
			net.ParseIP("127.0.0.1"))
		assert.Error(t, err)
		assert.False(t, errors.Is(err, errIndeterminate))
	})
}

// withdrawalTestAnnouncer builds an announcer that has "announced"
// TEST-NET addresses (192.0.2.0/24 is never on a real interface, so
// deleteAddr's scan is read-only and removes nothing) with a live
// renewal timer, ready to be driven into a withdrawal path.
// A nil config means "not configured" and is published as a nil snapshot,
// which is what nodeSelector deselection and config removal produce.
// Otherwise the snapshot is assembled exactly as SetConfig would, regex
// included, so these tests exercise the same shape the real path publishes.
func withdrawalTestAnnouncer(config *purelbv2.LBNodeAgentLocalSpec) *announcer {
	a := &announcer{
		logger:       log.NewNopLogger(),
		myNode:       "node-a",
		client:       nopServiceEvent{},
		svcIngresses: map[string][]v1.LoadBalancerIngress{},
	}
	if config != nil {
		regex, err := compileLocalInterface(config)
		if err != nil {
			panic(err) // test fixture: a bad regex here is a test bug
		}
		a.cfg.Store(&announcerConfig{
			spec:           config,
			groups:         map[string]*purelbv2.ServiceGroupLocalSpec{},
			remoteGroups:   map[string]*purelbv2.ServiceGroupRemoteSpec{},
			localNameRegex: regex,
		})
	}
	return a
}

// announceForTest simulates a prior successful announcement of ip for
// nsName: an announced-set entry plus a scheduled renewal timer.
func announceForTest(a *announcer, nsName, ip string) {
	a.announced.Store(renewalKey(nsName, ip), struct{}{})
	lbIP := net.ParseIP(ip)
	a.scheduleRenewal(nsName, net.IPNet{IP: lbIP, Mask: net.CIDRMask(24, 32)}, nil,
		AddressOptions{ValidLft: 300, PreferedLft: 300})
}

func TestSetBalancerWithdrawsOnNoLocalInterface(t *testing.T) {
	const slotKey = "purelb.io/announcing-IPv4"
	// withdrawalTestAnnouncer compiles LocalInterface into the snapshot, so
	// the regex no longer has to be poked in separately.
	a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "^purelb-nomatch$"})

	svc := lbSvc("192.0.2.1")
	svc.Namespace = "default"
	svc.Name = "test-svc"
	svc.Annotations = map[string]string{slotKey: "node-a,eth0,192.0.2.1"}
	announceForTest(a, "default/test-svc", "192.0.2.1")

	assert.NoError(t, a.SetBalancer(svc, nil))

	key := renewalKey("default/test-svc", "192.0.2.1")
	_, announced := a.announced.Load(key)
	assert.False(t, announced, "announced entry must be removed")
	_, timerAlive := a.addressRenewals.Load(key)
	assert.False(t, timerAlive, "renewal timer must be cancelled")
	assert.Empty(t, svc.Annotations[slotKey], "announce slot must be cleared")
}

func TestSetBalancerWithdrawsOnNoConfig(t *testing.T) {
	const slotKey = "purelb.io/announcing-IPv4"
	a := withdrawalTestAnnouncer(nil) // nodeSelector deselection / config removal

	svc := lbSvc("192.0.2.1")
	svc.Namespace = "default"
	svc.Name = "test-svc"
	svc.Annotations = map[string]string{slotKey: "node-a,eth0,192.0.2.1"}
	announceForTest(a, "default/test-svc", "192.0.2.1")

	assert.NoError(t, a.SetBalancer(svc, nil))

	key := renewalKey("default/test-svc", "192.0.2.1")
	_, announced := a.announced.Load(key)
	assert.False(t, announced, "announced entry must be removed")
	_, timerAlive := a.addressRenewals.Load(key)
	assert.False(t, timerAlive, "renewal timer must be cancelled")
	assert.Empty(t, svc.Annotations[slotKey], "announce slot must be cleared")
}

// TestSetConfigStoresNilWhenNoAgentSelectsNode covers the single most
// dangerous line of the snapshot change. SetConfig used to blank the
// config on entry, which implicitly meant "no agent => announce nothing".
// Removing that blanking (it was the race window) means the no-agent path
// has to store nil explicitly; if it ever stops doing so, a node whose
// LBNodeAgent was deleted, or that a nodeSelector deselected, would keep
// announcing on its last config forever.
//
// Reachable without CAP_NET_ADMIN because it returns before
// addDummyInterface.
func TestSetConfigStoresNilWhenNoAgentSelectsNode(t *testing.T) {
	a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "^eth0$"})
	assert.NotNil(t, a.cfg.Load(), "fixture should start configured")

	// No agent has a Local spec: deselected, or the CR was deleted.
	assert.NoError(t, a.SetConfig(&purelbv2.Config{Agents: nil}))
	assert.Nil(t, a.cfg.Load(), "no governing agent must publish a nil snapshot")
}

// TestSetConfigStoresNilOnInvalidRegex checks the other fail-safe path: a
// config the announcer rejects must not leave the previous one live, or
// the node would announce on config the operator believes was replaced.
func TestSetConfigStoresNilOnInvalidRegex(t *testing.T) {
	a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "^eth0$"})
	assert.NotNil(t, a.cfg.Load(), "fixture should start configured")

	err := a.SetConfig(&purelbv2.Config{Agents: []*purelbv2.LBNodeAgent{
		{Spec: purelbv2.LBNodeAgentSpec{Local: &purelbv2.LBNodeAgentLocalSpec{LocalInterface: "["}}},
	}})
	assert.Error(t, err, "an uncompilable localInterface must be rejected")
	assert.Nil(t, a.cfg.Load(), "a rejected config must publish a nil snapshot")
}

// TestSetBalancerConcurrentWithConfigSwap is the regression test for the
// crash that restarted every node agent on the test cluster: SetConfig
// (CR-controller goroutine) publishing config while SetBalancer
// (service-sync goroutine) was mid-announcement.
//
// Before the snapshot change this reproduced two distinct failures --
// a nil dereference of the spec pointer in tryExtraInterfaces, and
// "concurrent map iteration and map write" on groups/remoteGroups, the
// latter a runtime fatal error that no recover() can catch.
//
// The writer is the real SetConfig, not a bare a.cfg.Store: driving the
// production writer is what makes this a regression test rather than a
// test of the fixture. Verified by temporarily restoring the pre-fix
// unsynchronized field, which makes this fail with a DATA RACE whose
// stack is the one seen in the crash-looping pods --
// tryExtraInterfaces <- SetBalancer against SetConfig.
//
// SetConfig ends in addDummyInterface, which needs CAP_NET_ADMIN. Both
// outcomes are useful: unprivileged, it fails and publishes a nil
// snapshot (exercising the fail-safe path); privileged, it publishes a
// real one. The interface is named distinctively and removed on cleanup
// so a root test run leaves nothing behind.
//
// TEST-NET-1 addresses are never present on a real interface, so the
// netlink work the reader drives is read-only.
func TestSetBalancerConcurrentWithConfigSwap(t *testing.T) {
	const tmpDummy = "purelb-race-test0"

	a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{
		LocalInterface: "^purelb-nomatch$",
		Interfaces:     []string{"purelb-does-not-exist0", "lo"},
	})

	t.Cleanup(func() {
		if link, err := netlink.LinkByName(tmpDummy); err == nil {
			_ = removeInterface(link)
		}
	})

	// Alternating deliveries: one that selects this node and one that
	// deselects it, so the writer exercises both the publish and the
	// store-nil paths the way a nodeSelector change does.
	configured := &purelbv2.Config{Agents: []*purelbv2.LBNodeAgent{
		{Spec: purelbv2.LBNodeAgentSpec{Local: &purelbv2.LBNodeAgentLocalSpec{
			LocalInterface: "^purelb-nomatch$",
			Interfaces:     []string{"purelb-does-not-exist0", "lo"},
			DummyInterface: tmpDummy,
		}}},
		{Spec: purelbv2.LBNodeAgentSpec{Local: nil}},
	}}
	deselected := &purelbv2.Config{Agents: nil}

	const iterations = 500
	stop := make(chan struct{})
	var writer sync.WaitGroup

	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			// Errors are expected without CAP_NET_ADMIN and are not the
			// point; the point is that the reader never observes a
			// half-applied config.
			if i%4 == 3 {
				_ = a.SetConfig(deselected)
				continue
			}
			_ = a.SetConfig(configured)
		}
	}()

	// Exactly one reader. SetBalancer writes svcIngresses, which is
	// deliberately unsynchronized because production only ever calls it
	// from the single service-sync goroutine; a second reader here would
	// manufacture a map race that cannot happen in the real agent and
	// would test the fixture rather than the fix.
	svc := lbSvc("192.0.2.1")
	svc.Namespace = "default"
	svc.Name = "test-svc"
	for i := 0; i < iterations; i++ {
		// Errors are expected and irrelevant: nothing on this host holds
		// a TEST-NET address. The assertion is that this neither panics
		// nor trips the race detector.
		_ = a.SetBalancer(svc, nil)
	}

	close(stop)
	writer.Wait()
}

// TestRenewalTimerConcurrentWithSchedule is the regression test for the
// addressRenewal.timer race: renewAddress re-arms the timer on the timer's
// own goroutine while scheduleRenewal Stops it on the service-sync
// goroutine, which happens whenever a Service is re-announced as its
// renewal fires.
//
// scheduleRenewal is the pairing that was wide open, because it Stopped the
// superseded timer without consulting cancelled. cancelRenewal and
// WithdrawAll set cancelled before Stop and renewAddress re-checks it, which
// narrows their window to a couple of instructions but does not close it --
// so timer is atomic rather than flag-gated, which fixes all three at once.
//
// Verified to catch the defect by reverting timer to a plain *time.Timer,
// which makes this fail with a DATA RACE pairing renewAddress's re-arm
// against scheduleRenewal's Stop.
//
// A real link is used so renewAddress gets past addNetworkWithOptions;
// unprivileged the call fails, which still falls through to the re-arm.
// TEST-NET-1 means nothing is configured on the host either way.
func TestRenewalTimerConcurrentWithSchedule(t *testing.T) {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		t.Skip("no loopback interface")
	}
	a := &announcer{logger: log.NewNopLogger(), myNode: "node-a", client: nopServiceEvent{}}

	const nsName = "default/renew-race"
	ipnet := net.IPNet{IP: net.ParseIP("192.0.2.1"), Mask: net.CIDRMask(24, 32)}
	key := renewalKey(nsName, ipnet.IP.String())
	opts := AddressOptions{ValidLft: 300, PreferedLft: 300}

	for i := 0; i < 300; i++ {
		r := &addressRenewal{ipNet: ipnet, link: lo, opts: opts, interval: time.Hour}
		r.timer.Store(time.AfterFunc(time.Hour, func() {}))
		a.addressRenewals.Store(key, r)

		var wg sync.WaitGroup
		wg.Add(1)
		go func() { // the fired renewal timer, re-arming itself
			defer wg.Done()
			a.renewAddress(key)
		}()
		// service-sync goroutine re-announcing the same address
		a.scheduleRenewal(nsName, ipnet, lo, opts)
		wg.Wait()
	}

	// Leave no timers behind for other tests in the package.
	a.addressRenewals.Range(func(k, v interface{}) bool {
		v.(*addressRenewal).cancelled.Store(true)
		v.(*addressRenewal).stopTimer()
		a.addressRenewals.Delete(k)
		return true
	})
}

// TestScheduleRenewalCancelsSupersededTimer covers the second half of the
// same fix. scheduleRenewal replaces a renewal wholesale, so the superseded
// one must be marked cancelled and not merely Stopped: an in-flight
// renewAddress re-checks that flag before re-arming, and without it a
// Stopped timer could arm itself again and go on firing untracked, with
// nothing left in the map to cancel it.
func TestScheduleRenewalCancelsSupersededTimer(t *testing.T) {
	a := &announcer{logger: log.NewNopLogger(), myNode: "node-a", client: nopServiceEvent{}}

	const nsName = "default/superseded"
	ipnet := net.IPNet{IP: net.ParseIP("192.0.2.2"), Mask: net.CIDRMask(24, 32)}
	key := renewalKey(nsName, ipnet.IP.String())
	opts := AddressOptions{ValidLft: 300, PreferedLft: 300}

	a.scheduleRenewal(nsName, ipnet, nil, opts)
	first, ok := a.addressRenewals.Load(key)
	assert.True(t, ok, "first renewal should be tracked")

	a.scheduleRenewal(nsName, ipnet, nil, opts)
	second, ok := a.addressRenewals.Load(key)
	assert.True(t, ok, "replacement renewal should be tracked")
	assert.NotSame(t, first, second, "scheduleRenewal should install a new renewal")

	assert.True(t, first.(*addressRenewal).cancelled.Load(),
		"superseded renewal must be marked cancelled, not just stopped")
	assert.False(t, second.(*addressRenewal).cancelled.Load(),
		"the live renewal must not be marked cancelled")

	a.cancelRenewal(nsName, ipnet.IP.String())
}

func TestWithdrawalSharedIPRefcount(t *testing.T) {
	a := withdrawalTestAnnouncer(nil)

	announceForTest(a, "default/svc-a", "192.0.2.1")
	announceForTest(a, "default/svc-b", "192.0.2.1")

	// Withdrawing one service leaves the other's state intact — the
	// shared address must not be removed while another announcer holds it.
	assert.NoError(t, a.deleteAddress("default/svc-a", "test", net.ParseIP("192.0.2.1")))
	_, aAnnounced := a.announced.Load(renewalKey("default/svc-a", "192.0.2.1"))
	assert.False(t, aAnnounced)
	_, bAnnounced := a.announced.Load(renewalKey("default/svc-b", "192.0.2.1"))
	assert.True(t, bAnnounced, "second service's announced entry must survive")
	_, bTimer := a.addressRenewals.Load(renewalKey("default/svc-b", "192.0.2.1"))
	assert.True(t, bTimer, "second service's renewal timer must survive")

	// Withdrawing the second reference releases the address.
	assert.NoError(t, a.deleteAddress("default/svc-b", "test", net.ParseIP("192.0.2.1")))
	_, bAnnounced = a.announced.Load(renewalKey("default/svc-b", "192.0.2.1"))
	assert.False(t, bAnnounced)
	_, bTimer = a.addressRenewals.Load(renewalKey("default/svc-b", "192.0.2.1"))
	assert.False(t, bTimer)
}

// TestBuildUnsolicitedNA pins the wire-level shape of the IPv6
// failover announcement without needing a raw socket: Override set
// (neighbors must replace the moved VIP's cache entry), Solicited and
// Router clear, target = the VIP, with a target link-layer address
// option. ndp.MarshalMessage round-trips through the real wire format.
func TestBuildUnsolicitedNA(t *testing.T) {
	hw := net.HardwareAddr{0x02, 0x00, 0x5e, 0x10, 0x00, 0x01}
	target := netip.MustParseAddr("2001:db8::10")

	na := buildUnsolicitedNA(target, hw)
	assert.True(t, na.Override)
	assert.False(t, na.Solicited)
	assert.False(t, na.Router)
	assert.Equal(t, target, na.TargetAddress)

	raw, err := ndp.MarshalMessage(na)
	assert.NoError(t, err)
	assert.Equal(t, byte(136), raw[0], "ICMPv6 type must be Neighbor Advertisement")

	parsed, err := ndp.ParseMessage(raw)
	assert.NoError(t, err)
	round, ok := parsed.(*ndp.NeighborAdvertisement)
	if assert.True(t, ok) {
		assert.Equal(t, target, round.TargetAddress)
		assert.True(t, round.Override)
		assert.False(t, round.Solicited)
		if assert.Len(t, round.Options, 1) {
			lla, ok := round.Options[0].(*ndp.LinkLayerAddress)
			if assert.True(t, ok) {
				assert.Equal(t, ndp.Target, lla.Direction)
				assert.Equal(t, hw, lla.Addr)
			}
		}
	}
}

func TestSendUnsolicitedNARejectsIPv4(t *testing.T) {
	assert.Error(t, sendUnsolicitedNA("lo", net.ParseIP("192.0.2.1")))
}

// fakeElection reproduces the one condition that mattered: the answer to
// "who owns this address" differs depending on which question you ask.
type fakeElection struct {
	winner     string // what plain Winner would have said
	preferred  string // what WinnerWithPreference says when preferred is non-empty
	sawPreferr []string
	forgot     []string // keys passed to ForgetKey, in order
}

func (f *fakeElection) WinnerWithPreference(_ string, preferred []string) string {
	f.sawPreferr = preferred
	if len(preferred) > 0 {
		return f.preferred
	}
	return f.winner
}

func (f *fakeElection) MemberCount() int { return 3 }

func (f *fakeElection) ForgetKey(key string) { f.forgot = append(f.forgot, key) }

// TestSendGARPSequenceHonoursAffinityPreference is the regression test for
// a bug the e2e migration found: affinity-placed addresses never sent a
// gratuitous ARP or an unsolicited Neighbour Advertisement.
//
// The announce path chooses the node with election.WinnerWithPreference,
// but verify-before-send used plain election.Winner. Those disagree
// exactly when a Service opts into NodeAffinityAnnotation, so the node
// that actually held the address decided it was "no longer winner" and
// skipped every packet. A VIP that moved then received nothing until the
// upstream ARP/ND caches aged out -- minutes of blackhole after a
// failover PureLB itself completed in seconds.
//
// The assertion is "the sequence did not return early", not "a frame
// reached the wire": there is no interface to send on under `go test`, so
// the send fails and counts an error. Sent-or-errored proves the
// ownership check passed; neither moving is the bug.
func TestSendGARPSequenceHonoursAffinityPreference(t *testing.T) {
	const me = "node-b"
	enabled := true
	count := 1

	for _, tc := range []struct {
		name      string
		preferred []string
	}{
		// The bug: preference names this node, plain Winner names another.
		{name: "affinity places it here", preferred: []string{me}},
		// The control: no preference, this node wins outright. This path
		// always worked, and must keep working.
		{name: "no affinity, wins outright", preferred: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeElection{winner: me, preferred: me}
			if len(tc.preferred) > 0 {
				fake.winner = "node-a" // plain Winner would say someone else
			}
			a := &announcer{myNode: me, logger: log.NewNopLogger(), election: fake}
			cfg := &announcerConfig{spec: &purelbv2.LBNodeAgentLocalSpec{
				GARPConfig: &purelbv2.GARPConfig{
					Enabled:      &enabled,
					Count:        &count,
					InitialDelay: "0s",
				},
			}}

			before := ptu.ToFloat64(garpSent) + ptu.ToFloat64(garpErrors)
			a.sendGARPSequence(cfg, net.ParseIP("192.168.1.100"),
				"purelb-test-nonexistent", tc.preferred)

			assert.Eventually(t, func() bool {
				return ptu.ToFloat64(garpSent)+ptu.ToFloat64(garpErrors) > before
			}, 5*time.Second, 20*time.Millisecond,
				"the sequence skipped every packet: verify-before-send asked a "+
					"different question than the announce path did")
			assert.Equal(t, tc.preferred, fake.sawPreferr,
				"verify-before-send must pass the same preferred set the "+
					"announce path used")
		})
	}
}

// recordingServiceEvent captures the events emitted on a Service so a test
// can assert what an operator would see in `kubectl describe svc`.
type recordingServiceEvent struct {
	mu     sync.Mutex
	events []string // "reason: message"
}

func (r *recordingServiceEvent) record(reason, format string, args ...interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, reason+": "+fmt.Sprintf(format, args...))
}

func (r *recordingServiceEvent) Infof(_ runtime.Object, reason, format string, args ...interface{}) {
	r.record(reason, format, args...)
}

func (r *recordingServiceEvent) Errorf(_ runtime.Object, reason, format string, args ...interface{}) {
	r.record(reason, format, args...)
}

func (r *recordingServiceEvent) ForceSync() {}

func (r *recordingServiceEvent) reasons() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.events))
	for _, e := range r.events {
		out = append(out, strings.SplitN(e, ":", 2)[0])
	}
	return out
}

// TestAggregationRequiresALeadingSlash pins the parsing rule that made an
// announcement fail silently on a real cluster.
//
// addVirtualInt builds the mask with net.ParseCIDR("0.0.0.0" + aggregation),
// so the value must carry the slash. The field's own doc comment says "an
// integer in the range 8-128" and the CRD validates nothing, so following the
// documentation produces "0.0.0.032", the announcement fails, and -- before
// the fix in this commit -- the Service still reported that it was being
// announced.
//
// The event ORDERING itself is asserted end to end in
// test/e2e/py/tests/test_remote.py, where a real announcement can actually be
// made and then observed to be absent; a unit test here could only check that
// the fake it was handed got called.
func TestAggregationRequiresALeadingSlash(t *testing.T) {
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "kube-lb0-test"}}

	for _, tc := range []struct {
		name        string
		aggregation string
		wantErr     string
	}{
		{name: "no slash, as the doc comment describes", aggregation: "32",
			wantErr: "invalid CIDR address"},
		{name: "no slash, IPv6", aggregation: "128", wantErr: "invalid CIDR address"},
		{name: "garbage", aggregation: "/not-a-number", wantErr: "invalid CIDR address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := addVirtualInt(net.ParseIP("10.255.8.1"), link,
				"10.255.8.0/24", tc.aggregation, AddressOptions{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// TestElectionLossesMetric verifies election_losses_total is callable without panic.
// Full loss scenarios tested via e2e suite (actual node failovers).
func TestElectionLossesMetric(t *testing.T) {
	before := ptu.ToFloat64(electionLosses)
	RecordElectionLoss()
	assert.Greater(t, ptu.ToFloat64(electionLosses), before,
		"election_losses_total should increment on call")
}

// TestSetBalancerWithdrawsDroppedFamily is the regression test for the
// DualStack -> SingleStack bug: the allocator drops one family from the
// ingress list in place, and the dropped VIP used to stay on the node
// with a live renewal timer re-adding it. The dropped address must be
// withdrawn, its slot cleared and its election key forgotten, while the
// kept address is left to the normal path. svcIngresses holds the raw
// ingress text, which for IPv6 need not be canonical.
func TestSetBalancerWithdrawsDroppedFamily(t *testing.T) {
	const ns, name, nsName = "default", "test-svc", "default/test-svc"
	for _, tc := range []struct {
		desc                     string
		keep, drop, dropRaw      string
		keepSlotKey, dropSlotKey string
	}{
		{"drop IPv6, keep IPv4", "192.0.2.1", "2001:db8::1", "2001:DB8:0::1",
			"purelb.io/announcing-IPv4", "purelb.io/announcing-IPv6"},
		{"drop IPv4, keep IPv6", "2001:db8::1", "192.0.2.1", "192.0.2.1",
			"purelb.io/announcing-IPv6", "purelb.io/announcing-IPv4"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "^purelb-nomatch$"})
			fe := &fakeElection{}
			a.election = fe
			a.svcIngresses[nsName] = []v1.LoadBalancerIngress{{IP: tc.keep}, {IP: tc.dropRaw}}
			announceForTest(a, nsName, tc.drop)

			svc := lbSvc(tc.keep) // the allocator has dropped one family
			svc.Namespace, svc.Name = ns, name
			svc.Annotations = map[string]string{tc.dropSlotKey: "node-a,eth0," + tc.drop}

			assert.NoError(t, a.SetBalancer(svc, nil))

			key := renewalKey(nsName, tc.drop)
			_, announced := a.announced.Load(key)
			assert.False(t, announced, "dropped address must no longer be announced")
			_, timerAlive := a.addressRenewals.Load(key)
			assert.False(t, timerAlive, "dropped address's renewal timer must be cancelled")
			assert.Empty(t, svc.Annotations[tc.dropSlotKey], "dropped family's announce slot must be cleared")
			assert.Contains(t, fe.forgot, tc.drop, "dropped address's election key must be forgotten, canonically")
			assert.NotContains(t, fe.forgot, tc.keep, "kept address must not be forgotten")
		})
	}
}

// TestSetBalancerClearsStaleSlotOnRetry is the regression test for a
// slot left behind when the Service write that removed it is lost. The
// Service moves to new addresses; this node's first sync withdraws the old
// one and clears its slot, but its write loses a conflict to another
// node's. The retry runs from the informer cache, whose annotation still
// holds the slot, while svcIngresses already lists the new addresses: the
// old address no longer looks dropped, and the slot must still go. Only
// this node's slot: another node's entry is that node's to clear.
func TestSetBalancerClearsStaleSlotOnRetry(t *testing.T) {
	const ns, name, nsName = "default", "test-svc", "default/test-svc"
	for _, tc := range []struct {
		desc, oldIP, newIP, slotKey string
	}{
		{"IPv4", "192.0.2.1", "198.51.100.1", "purelb.io/announcing-IPv4"},
		{"IPv6", "2001:db8::1", "2001:db8:2::1", "purelb.io/announcing-IPv6"},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "^purelb-nomatch$"})
			a.election = &fakeElection{}
			a.svcIngresses[nsName] = []v1.LoadBalancerIngress{{IP: tc.oldIP}}
			announceForTest(a, nsName, tc.oldIP)

			// What the cache holds until the write lands: the new address,
			// and the annotation as it was before the move.
			cached := lbSvc(tc.newIP)
			cached.Namespace, cached.Name = ns, name
			cached.Annotations = map[string]string{
				tc.slotKey: "node-a,eth0," + tc.oldIP + " node-b,eth0," + tc.oldIP,
			}

			first := cached.DeepCopy()
			assert.NoError(t, a.SetBalancer(first, nil))
			require.Equal(t, "node-b,eth0,"+tc.oldIP, first.Annotations[tc.slotKey],
				"first sync clears this node's slot (the write that is then lost)")

			retry := cached.DeepCopy()
			assert.NoError(t, a.SetBalancer(retry, nil))
			assert.Equal(t, "node-b,eth0,"+tc.oldIP, retry.Annotations[tc.slotKey],
				"retry must clear this node's stale slot and leave another node's")
		})
	}
}

// TestDeleteBalancerForgetsOnlyUnreferencedIP: a shared address is
// forgotten only when its last Service goes, whatever text form each
// Service's ingress uses; shutdown forgets nothing.
func TestDeleteBalancerForgetsOnlyUnreferencedIP(t *testing.T) {
	a := withdrawalTestAnnouncer(nil)
	fe := &fakeElection{}
	a.election = fe
	a.svcIngresses["default/one"] = []v1.LoadBalancerIngress{{IP: "192.0.2.5"}, {IP: "2001:db8::5"}}
	a.svcIngresses["default/two"] = []v1.LoadBalancerIngress{{IP: "192.0.2.5"}, {IP: "2001:DB8:0::5"}}

	assert.NoError(t, a.DeleteBalancer("default/one", "test", nil))
	assert.Empty(t, fe.forgot, "a shared address still held by another Service must not be forgotten")

	assert.NoError(t, a.DeleteBalancer("default/two", "test", nil))
	assert.ElementsMatch(t, []string{"192.0.2.5", "2001:db8::5"}, fe.forgot,
		"the last Service's addresses are forgotten, in canonical form")

	fe.forgot = nil
	a.svcIngresses["default/three"] = []v1.LoadBalancerIngress{{IP: "192.0.2.6"}}
	a.WithdrawAll()
	assert.Empty(t, fe.forgot, "shutdown must not forget keys")
}

// A node whose fail-closed address guard isn't working announces nothing,
// even with a perfectly good config: every address is withdrawn and the
// slot cleared, exactly as for a deselected node. When the guard works
// again, the same delivery announces normally (not asserted here: that
// path needs netlink).
func TestSetBalancerWithdrawsWhileGuardStandsDown(t *testing.T) {
	for _, tc := range []struct{ ip, slotKey string }{
		{"192.0.2.1", "purelb.io/announcing-IPv4"},
		{"2001:db8::1", "purelb.io/announcing-IPv6"},
	} {
		t.Run(tc.ip, func(t *testing.T) {
			a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "default"})
			down, withheld := true, false
			a.standingDown = func() bool { return down }
			a.withheld = func(net.IP) bool { return withheld }
			// The reason is what tells this path apart: a TEST-NET address has
			// no local interface, so without the stand-down the announcer would
			// still withdraw it -- as noLocalInterface.
			var logs strings.Builder
			a.logger = log.NewLogfmtLogger(&logs)
			withdrawals := func(reason string) int {
				return strings.Count(logs.String(), "event=withdrawAddress ip="+tc.ip+" service=default/test-svc reason="+reason)
			}

			svc := lbSvc(tc.ip)
			svc.Namespace = "default"
			svc.Name = "test-svc"
			svc.Annotations = map[string]string{tc.slotKey: "node-a,eth0," + tc.ip}
			announceForTest(a, "default/test-svc", tc.ip)

			assert.NoError(t, a.SetBalancer(svc, nil))

			key := renewalKey("default/test-svc", tc.ip)
			_, announced := a.announced.Load(key)
			assert.False(t, announced, "announced entry must be removed")
			_, timerAlive := a.addressRenewals.Load(key)
			assert.False(t, timerAlive, "renewal timer must be cancelled")
			assert.Empty(t, svc.Annotations[tc.slotKey], "announce slot must be cleared")
			assert.Equal(t, 1, withdrawals("addressGuardUnavailable"),
				"withdrawn because the guard stands down, not for some other reason")

			// A stand-down can last indefinitely, and every sync lands here
			// again: the address is withdrawn once, not on every sync.
			assert.NoError(t, a.SetBalancer(svc, nil))
			assert.Equal(t, 1, withdrawals("addressGuardUnavailable"), "withdrawn once per stand-down")

			// Back up, but the guard couldn't write this address's rules:
			// withheld, withdrawn once for that reason.
			down, withheld = false, true
			svc.Annotations[tc.slotKey] = "node-a,eth0," + tc.ip
			assert.NoError(t, a.SetBalancer(svc, nil))
			assert.NoError(t, a.SetBalancer(svc, nil))
			assert.Equal(t, 1, withdrawals("addressGuardWithheld"))
			assert.Equal(t, 1, strings.Count(logs.String(), "event=addressGuardWithheld"), "logged once")
			assert.Empty(t, svc.Annotations[tc.slotKey], "a withheld address's slot is cleared")

			// Written: back on the normal path (what it does with a TEST-NET
			// address depends on the host's routes, so only its effect on
			// what follows is checked), and a later stand-down withdraws
			// again.
			withheld = false
			_ = a.SetBalancer(svc, nil)
			withheld = true
			assert.NoError(t, a.SetBalancer(svc, nil))
			assert.Equal(t, 2, withdrawals("addressGuardWithheld"),
				"withheld again after the normal path: withdrawn again, not skipped as already done")
		})
	}
}

// fakeEgress records what the announcer tells egress and answers
// Referenced from a set of addresses.
type fakeEgress struct {
	egresshook.Noop
	referenced map[string]bool
	reports    []string
	placements map[string]*egresshook.ServicePlacement // by address
}

func (f *fakeEgress) Referenced(ip net.IP) bool { return f.referenced[ip.String()] }
func (f *fakeEgress) ServicePlacement(key string, ip net.IP, p *egresshook.ServicePlacement) {
	if f.placements == nil {
		f.placements = map[string]*egresshook.ServicePlacement{}
	}
	if p == nil {
		delete(f.placements, ip.String())
		return
	}
	f.placements[ip.String()] = p
}
func (f *fakeEgress) ServiceAddress(key string, ip net.IP, announced bool) {
	f.reports = append(f.reports, fmt.Sprintf("%s %s %v", key, ip, announced))
}

// Every node reports to egress how the LB path places each Service
// address, whether or not it announces it: a local pool's by the election
// with the Service's node-affinity preference, a remote pool's by every
// node or, under ETP Local, the nodes with a healthy endpoint. A dropped
// address and a deleted Service report nil.
func TestEgressPlacementReports(t *testing.T) {
	a := withdrawalTestAnnouncer(&purelbv2.LBNodeAgentLocalSpec{LocalInterface: "^purelb-nomatch$"})
	a.election = &fakeElection{}
	a.cfg.Load().remoteGroups["routed"] = &purelbv2.ServiceGroupRemoteSpec{
		V4Pool: &purelbv2.AddressPool{Pool: "198.51.100.0/24", Subnet: "198.51.100.0/24"}}
	eg := &fakeEgress{}
	a.egress = eg

	svc := lbSvc("192.0.2.1", "198.51.100.5")
	svc.Namespace, svc.Name = "default", "web"
	svc.Annotations = map[string]string{purelbv2.NodeAffinityAnnotation: purelbv2.NodeAffinityServiceEndpoints}
	svc.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyTypeLocal
	ep := func(node, addr string, ok bool) discoveryv1.Endpoint {
		return discoveryv1.Endpoint{NodeName: ptrStr(node), Addresses: []string{addr},
			Conditions: discoveryv1.EndpointConditions{Ready: ptrBool(ok), Serving: ptrBool(ok)}}
	}
	eps := []*discoveryv1.EndpointSlice{{Endpoints: []discoveryv1.Endpoint{
		ep("node-c", "10.1.0.3", true), ep("node-b", "10.1.0.2", true), ep("node-d", "10.1.0.4", false)}}}
	_ = a.SetBalancer(svc, eps)
	assert.Equal(t, map[string]*egresshook.ServicePlacement{
		"192.0.2.1":    {Preferred: []string{"node-c", "node-b"}},
		"198.51.100.5": {Remote: true, ETPLocal: true, EndpointNodes: []string{"node-b", "node-c"}},
	}, eg.placements, "node-a announces neither, and reports both")

	cluster := svc.DeepCopy()
	cluster.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyTypeCluster
	assert.Equal(t, &egresshook.ServicePlacement{Remote: true}, egressPlacement(cluster, eps, nil, true), "every node")

	svc.Status.LoadBalancer.Ingress = svc.Status.LoadBalancer.Ingress[:1]
	_ = a.SetBalancer(svc, eps)
	assert.NotContains(t, eg.placements, "198.51.100.5", "dropped")
	_ = a.DeleteBalancer("default/web", "test", nil)
	assert.Empty(t, eg.placements, "deleted")
}

// A Service's withdrawal leaves an address egress still uses, and tells
// egress the Service no longer announces it.
func TestWithdrawalKeepsEgressReferencedAddress(t *testing.T) {
	a := withdrawalTestAnnouncer(nil)
	eg := &fakeEgress{referenced: map[string]bool{"192.0.2.1": true}}
	a.egress = eg
	ip := net.ParseIP("192.0.2.1")

	// The address is on no interface here, so the withdrawal counter
	// doesn't move either way: the log says whether it was withdrawn.
	var logs strings.Builder
	a.logger = log.NewLogfmtLogger(&logs)
	withdrawn := func() int { return strings.Count(logs.String(), "event=withdrawAddress ip=192.0.2.1") }

	announceForTest(a, "default/svc-a", "192.0.2.1")
	assert.NoError(t, a.deleteAddress("default/svc-a", "test", ip))
	assert.Equal(t, 0, withdrawn(), "an address egress uses isn't withdrawn")
	assert.Equal(t, []string{"default/svc-a 192.0.2.1 false"}, eg.reports)

	eg.referenced = nil
	announceForTest(a, "default/svc-a", "192.0.2.1")
	assert.NoError(t, a.deleteAddress("default/svc-a", "test", ip))
	assert.Equal(t, 1, withdrawn())
}

// TestNetnsWithdrawalCount: address_withdrawals_total counts an address
// taken off an interface, not a withdrawal of one the node doesn't hold,
// which every node that lost the address's election makes on each sync.
func TestNetnsWithdrawalCount(t *testing.T) {
	a, eth1, _ := placeSandbox(t)
	for _, vip := range []string{"192.0.2.10/32", "2001:db8:1::10/128"} {
		ip, _, err := net.ParseCIDR(vip)
		require.NoError(t, err)
		addr, err := netlink.ParseAddr(vip)
		require.NoError(t, err)
		addr.Flags = syscall.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(eth1, addr))

		before := ptu.ToFloat64(addressWithdrawals)
		require.NoError(t, a.deleteAddress("default/svc", "lostElection", ip))
		assert.Nil(t, addrOn(t, eth1, ip.String()), "%s withdrawn", vip)
		assert.Equal(t, before+1, ptu.ToFloat64(addressWithdrawals), "%s taken off eth1: counted", vip)

		require.NoError(t, a.deleteAddress("default/svc", "lostElection", ip))
		assert.Equal(t, before+1, ptu.ToFloat64(addressWithdrawals), "%s on no interface: not counted", vip)
	}
}

// Additions, election wins and election losses count changes on this node,
// not syncs: a sync of an address the node already holds, or of one another
// node holds, counts nothing.
func TestNetnsAnnounceCounts(t *testing.T) {
	a, eth1, _ := placeSandbox(t)
	a.client = &recordingServiceEvent{}
	cfg := a.cfg.Load()
	for _, vip := range []struct {
		ip   string
		bits int
	}{{"192.0.2.12", 24}, {"2001:db8:1::12", 64}} {
		svc := lbSvc(vip.ip)
		svc.Namespace, svc.Name = "default", "counts"
		svc.Annotations = map[string]string{purelbv2.SkipIPv6DADAnnotation: "true"}
		lbIP := net.ParseIP(vip.ip)
		sync := func(winner string) {
			t.Helper()
			a.election = &fakeElection{winner: winner}
			require.NoError(t, a.announceLocal(cfg, svc, nil, eth1, lbIP, net.IPNet{IP: lbIP, Mask: net.CIDRMask(vip.bits, len(lbIP.To16())*8)}))
		}
		adds, wins, losses := ptu.ToFloat64(addressAdditions), ptu.ToFloat64(electionWins), ptu.ToFloat64(electionLosses)

		sync("n1")
		require.NotNil(t, addrOn(t, eth1, vip.ip))
		sync("n1")
		assert.Equal(t, adds+1, ptu.ToFloat64(addressAdditions), "%s added once", vip.ip)
		assert.Equal(t, wins+1, ptu.ToFloat64(electionWins), "%s won once", vip.ip)
		assert.Equal(t, losses, ptu.ToFloat64(electionLosses), "%s not lost", vip.ip)

		sync("n2")
		require.Nil(t, addrOn(t, eth1, vip.ip))
		sync("n2")
		assert.Equal(t, losses+1, ptu.ToFloat64(electionLosses), "%s lost once", vip.ip)
		assert.Equal(t, wins+1, ptu.ToFloat64(electionWins), "%s won once", vip.ip)
	}
}

// fakeReplies is the reply steering as the announcer sees it: what it was
// last told, and a fixed status per family.
type fakeReplies struct {
	want   map[netip.Addr]replyroute.VIP
	status map[bool]replyroute.Status
}

func (f *fakeReplies) Want(v map[netip.Addr]replyroute.VIP) { f.want = maps.Clone(v) }
func (f *fakeReplies) SetMarkField(string)                  {}
func (f *fakeReplies) Status(_ int, v6 bool) (replyroute.Status, bool) {
	s, ok := f.status[v6]
	return s, ok
}

// A local VIP is handed to the reply steering once it is on its interface
// and taken back once it is off it, not while another Service shares it;
// the AnnouncingLocal event says how its replies leave, a Warning when
// they can't be steered.
func TestNetnsAnnounceLocalSteersReplies(t *testing.T) {
	a, eth1, _ := placeSandbox(t)
	ev := &recordingServiceEvent{}
	a.client = ev
	a.election = &fakeElection{winner: "n1"}
	r := &fakeReplies{status: map[bool]replyroute.Status{
		false: {Ifname: "eth1", Via: "192.0.2.254", VIPs: 1},
		true:  {Ifname: "eth1", Reason: replyroute.ReasonNoGateway, VIPs: 1},
	}}
	a.replies = r
	cfg := a.cfg.Load()
	vip := replyroute.VIP{Ifindex: eth1.Attrs().Index, Ifname: "eth1"}
	announce := func(name, ip string, bits int) {
		t.Helper()
		svc := lbSvc(ip)
		svc.Namespace, svc.Name = "default", name
		svc.Annotations = map[string]string{purelbv2.SkipIPv6DADAnnotation: "true"}
		lbIP := net.ParseIP(ip)
		require.NoError(t, a.announceLocal(cfg, svc, nil, eth1, lbIP, net.IPNet{IP: lbIP, Mask: net.CIDRMask(bits, len(lbIP.To16())*8)}))
	}

	announce("a", "192.0.2.10", 24)
	announce("b", "192.0.2.10", 24) // shared
	announce("c", "2001:db8:1::10", 64)
	assert.Equal(t, map[netip.Addr]replyroute.VIP{
		netip.MustParseAddr("192.0.2.10"):     vip,
		netip.MustParseAddr("2001:db8:1::10"): vip,
	}, r.want)
	require.Len(t, ev.events, 3)
	assert.Equal(t, "AnnouncingLocal: Node n1 announcing 192.0.2.10 on interface eth1, replies via 192.0.2.254 dev eth1", ev.events[0])
	assert.Contains(t, ev.events[2], "AnnouncingLocal: Node n1 announcing 2001:db8:1::10 on interface eth1, but its replies aren't steered back out of eth1")

	require.NoError(t, a.deleteAddress("default/a", "test", net.ParseIP("192.0.2.10")))
	assert.Contains(t, r.want, netip.MustParseAddr("192.0.2.10"), "b still announces it")
	require.NoError(t, a.deleteAddress("default/b", "test", net.ParseIP("192.0.2.10")))
	require.NoError(t, a.deleteAddress("default/c", "test", net.ParseIP("2001:db8:1::10")))
	assert.Empty(t, r.want)
	assert.Nil(t, addrOn(t, eth1, "192.0.2.10"))

	// Without reply steering the event is as before.
	a.replies = nil
	announce("d", "192.0.2.11", 24)
	assert.Equal(t, "AnnouncingLocal: Node n1 announcing 192.0.2.11 on interface eth1", ev.events[3])
	require.NoError(t, a.deleteAddress("default/d", "test", net.ParseIP("192.0.2.11")))
}
