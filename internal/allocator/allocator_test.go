// Copyright 2017 Google Inc.
// Copyright 2020-2026 Acnodal Inc.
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

package allocator

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/go-kit/log"
	"github.com/google/go-cmp/cmp"
	ptu "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	ipamv1 "purelb.io/api/ipam/v1"
	"purelb.io/internal/egresshook"
	"purelb.io/internal/k8s"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

var (
	allocatorTestLogger = log.NewNopLogger()
)

func TestNotifyExisting(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	pools := map[string]Pool{
		"default": mustLocalPool(t, "default", "192.168.1.2/31"),
	}
	alloc.state.Store(&allocatorState{pools: pools})
	st := alloc.Snapshot()
	ip1 := net.ParseIP("192.168.1.2")
	ip2 := net.ParseIP("192.168.1.3")

	svc1 := service("svc1", ports("tcp/80"), "")
	svc2 := service("svc2", ports("tcp/80"), "")

	// Tell the allocator that ip1 is in use
	svc1.Annotations[purelbv2.PoolAnnotation] = "default"
	addIngress(localPoolTestLogger, &svc1, ip1)
	assert.Nil(t, alloc.NotifyExisting(pools, &svc1), "Notify failed")

	// Allocate an address to svc2 - it should get ip2 since ip1 is in
	// use by svc1
	err := alloc.Allocate(st, &svc2)
	assert.Nil(t, err, "Allocating an address failed")
	assert.Equal(t, ip2.String(), svc2.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")
}

func TestAssignment(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	pools := map[string]Pool{
		"test0": mustLocalPool(t, "test0", "1.2.3.4/31"),
		"test1": mustLocalPool(t, "test1", "1000::4/127"),
		"test2": mustLocalPool(t, "test2", "1.2.4.0/24"),
		"test3": mustLocalPool(t, "test3", "1000::4:0/120"),
	}
	alloc.state.Store(&allocatorState{pools: pools})
	st := alloc.Snapshot()

	tests := []struct {
		desc       string
		svc        string
		ip         string
		ports      []v1.ServicePort
		sharingKey string
		wantErr    bool
	}{
		{
			desc: "assign s1",
			svc:  "s1",
			ip:   "1.2.3.4",
		},
		{
			desc: "s1 idempotent reassign",
			svc:  "s1",
			ip:   "1.2.3.4",
		},
		{
			desc:    "s2 can't grab s1's IP",
			svc:     "s2",
			ip:      "1.2.3.4",
			wantErr: true,
		},
		{
			desc: "s2 can get the other IP",
			svc:  "s2",
			ip:   "1.2.3.5",
		},
		{
			desc:    "s1 now can't grab s2's IP",
			svc:     "s1",
			ip:      "1.2.3.5",
			wantErr: true,
		},
		{
			desc: "s1 frees its IP",
			svc:  "s1",
			ip:   "",
		},
		{
			desc: "s2 can grab s1's former IP",
			svc:  "s2",
			ip:   "1.2.3.4",
		},
		{
			desc: "s1 can now grab s2's former IP",
			svc:  "s1",
			ip:   "1.2.3.5",
		},
		{
			desc: "s3 can grab another IP in that pool",
			svc:  "s3",
			ip:   "1.2.4.254",
		},
		{
			desc:       "s4 takes an IP, with sharing",
			svc:        "s4",
			ip:         "1.2.4.3",
			ports:      ports("tcp/80"),
			sharingKey: "sharing",
		},
		{
			desc:       "s4 changes its sharing key in place",
			svc:        "s4",
			ip:         "1.2.4.3",
			ports:      ports("tcp/80"),
			sharingKey: "share",
		},
		{
			desc:       "s3 can't share with s4 (port conflict)",
			svc:        "s3",
			ip:         "1.2.4.3",
			ports:      ports("tcp/80"),
			sharingKey: "share",
			wantErr:    true,
		},
		{
			desc:       "s3 can't share with s4 (wrong sharing key)",
			svc:        "s3",
			ip:         "1.2.4.3",
			ports:      ports("tcp/443"),
			sharingKey: "othershare",
			wantErr:    true,
		},
		{
			desc:       "s3 takes the same IP as s4",
			svc:        "s3",
			ip:         "1.2.4.3",
			ports:      ports("tcp/443"),
			sharingKey: "share",
		},
		{
			desc:       "s3 can change its ports while keeping the same IP",
			svc:        "s3",
			ip:         "1.2.4.3",
			ports:      ports("udp/53"),
			sharingKey: "share",
		},
		{
			desc: "s4 takes s3's former IP",
			svc:  "s4",
			ip:   "1.2.4.254",
		},

		// IPv6 tests (same as ipv4 but with ipv6 addresses)
		{
			desc: "ipv6 assign s1",
			svc:  "s1",
			ip:   "1000::4",
		},
		{
			desc: "s1 idempotent reassign",
			svc:  "s1",
			ip:   "1000::4",
		},
		{
			desc:    "s2 can't grab s1's IP",
			svc:     "s2",
			ip:      "1000::4",
			wantErr: true,
		},
		{
			desc: "s2 can get the other IP",
			svc:  "s2",
			ip:   "1000::4:5",
		},
		{
			desc:    "s1 now can't grab s2's IP",
			svc:     "s1",
			ip:      "1000::4:5",
			wantErr: true,
		},
		{
			desc: "s1 frees its IP",
			svc:  "s1",
			ip:   "",
		},
		{
			desc: "s2 can grab s1's former IP",
			svc:  "s2",
			ip:   "1000::4",
		},
		{
			desc: "s1 can now grab s2's former IP",
			svc:  "s1",
			ip:   "1000::4:5",
		},
		{
			desc: "s3 can grab another IP in that pool",
			svc:  "s3",
			ip:   "1000::4:ff",
		},
		{
			desc:       "s4 takes an IP, with sharing",
			svc:        "s4",
			ip:         "1000::4:3",
			ports:      ports("tcp/80"),
			sharingKey: "sharing",
		},
		{
			desc:       "s4 changes its sharing key in place",
			svc:        "s4",
			ip:         "1000::4:3",
			ports:      ports("tcp/80"),
			sharingKey: "share",
		},
		{
			desc:       "s3 can't share with s4 (port conflict)",
			svc:        "s3",
			ip:         "1000::4:3",
			ports:      ports("tcp/80"),
			sharingKey: "share",
			wantErr:    true,
		},
		{
			desc:       "s3 can't share with s4 (wrong sharing key)",
			svc:        "s3",
			ip:         "1000::4:3",
			ports:      ports("tcp/443"),
			sharingKey: "othershare",
			wantErr:    true,
		},
		{
			desc:       "s3 takes the same IP as s4",
			svc:        "s3",
			ip:         "1000::4:3",
			ports:      ports("tcp/443"),
			sharingKey: "share",
		},
		{
			desc:       "s3 can change its ports while keeping the same IP",
			svc:        "s3",
			ip:         "1000::4:3",
			ports:      ports("udp/53"),
			sharingKey: "share",
		},
		{
			desc:       "s3 can't change its sharing key while keeping the same IP",
			svc:        "s3",
			ip:         "1000::4:3",
			ports:      ports("tcp/443"),
			sharingKey: "othershare",
			wantErr:    true,
		},
		{
			desc: "s4 takes s3's former IP",
			svc:  "s4",
			ip:   "1000::4:ff",
		},
	}

	for _, test := range tests {
		service := service(test.svc, test.ports, test.sharingKey)
		if test.ip == "" {
			alloc.Unassign(pools, namespacedName(&service), "")
			continue
		}
		ip := net.ParseIP(test.ip)
		assert.NotNil(t, ip, "invalid IP %q in test %q", test.ip, test.desc)
		service.Annotations[purelbv2.DesiredAddressAnnotation] = test.ip
		_, err := alloc.allocateSpecificIP(st, &service)
		if test.wantErr {
			assert.NotNil(t, err, "%q should have caused an error, but did not", test.desc)
		} else {
			assert.Nil(t, err, "%q: Assign(%q, %q)", test.desc, test.svc, test.ip)
		}
	}
}

func TestPoolAllocation(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	// This test only allocates from the "test" and "testV6" pools, so
	// it will run out of IPs quickly even though there are tons
	// available in other pools.
	pools := map[string]Pool{
		"not_this_one": mustLocalPool(t, "not_this_one", "192.168.0.0/16"),
		// Ranges inside larger subnets: a range that is its own subnet
		// loses the broadcast / subnet-router anycast address.
		"test":   mustLocalPoolIn(t, "test", "1.2.3.4/30", "1.2.3.0/24"),
		"testV6": mustLocalPoolIn(t, "testV6", "1000::4/126", "1000::/64"),
		"test2":  mustLocalPool(t, "test2", "10.20.30.0/24"),
	}
	alloc.state.Store(&allocatorState{pools: pools})
	_ = alloc.Snapshot()

	validIP4s := map[string]bool{
		"1.2.3.4": true,
		"1.2.3.5": true,
		"1.2.3.6": true,
		"1.2.3.7": true,
	}
	validIP6s := map[string]bool{
		"1000::4": true,
		"1000::5": true,
		"1000::6": true,
		"1000::7": true,
	}

	tests := []struct {
		desc       string
		svc        string
		ports      []v1.ServicePort
		sharingKey string
		unassign   bool
		wantErr    bool
		isIPv6     bool
	}{
		{
			desc: "s1 gets an IP",
			svc:  "s1",
		},
		{
			desc: "s2 gets an IP",
			svc:  "s2",
		},
		{
			desc: "s3 gets an IP",
			svc:  "s3",
		},
		{
			desc: "s4 gets an IP",
			svc:  "s4",
		},
		{
			desc:    "s5 can't get an IP",
			svc:     "s5",
			wantErr: true,
		},
		{
			desc:    "s6 can't get an IP",
			svc:     "s6",
			wantErr: true,
		},
		{
			desc:     "s1 releases its IP",
			svc:      "s1",
			unassign: true,
		},
		{
			desc: "s5 can now grab s1's former IP",
			svc:  "s5",
		},
		{
			desc:    "s6 still can't get an IP",
			svc:     "s6",
			wantErr: true,
		},
		{
			desc:     "s5 unassigns in prep for enabling IP sharing",
			svc:      "s5",
			unassign: true,
		},
		{
			desc:       "s5 enables IP sharing",
			svc:        "s5",
			ports:      ports("tcp/80"),
			sharingKey: "share",
		},
		{
			desc:       "s6 can get an IP now, with sharing",
			svc:        "s6",
			ports:      ports("tcp/443"),
			sharingKey: "share",
		},

		// Clear old ipv4 addresses
		{
			desc:     "s1 clear old ipv4 address",
			svc:      "s1",
			unassign: true,
		},
		{
			desc:     "s2 clear old ipv4 address",
			svc:      "s2",
			unassign: true,
		},
		{
			desc:     "s3 clear old ipv4 address",
			svc:      "s3",
			unassign: true,
		},
		{
			desc:     "s4 clear old ipv4 address",
			svc:      "s4",
			unassign: true,
		},
		{
			desc:     "s5 clear old ipv4 address",
			svc:      "s5",
			unassign: true,
		},
		{
			desc:     "s6 clear old ipv4 address",
			svc:      "s6",
			unassign: true,
		},

		// IPv6 tests.
		{
			desc:   "s1 gets an IP6",
			svc:    "s1",
			isIPv6: true,
		},
		{
			desc:   "s2 gets an IP6",
			svc:    "s2",
			isIPv6: true,
		},
		{
			desc:   "s3 gets an IP6",
			svc:    "s3",
			isIPv6: true,
		},
		{
			desc:   "s4 gets an IP6",
			svc:    "s4",
			isIPv6: true,
		},
		{
			desc:    "s5 can't get an IP6",
			svc:     "s5",
			isIPv6:  true,
			wantErr: true,
		},
		{
			desc:    "s6 can't get an IP6",
			svc:     "s6",
			isIPv6:  true,
			wantErr: true,
		},
		{
			desc:     "s1 releases its IP6",
			svc:      "s1",
			unassign: true,
		},
		{
			desc:   "s5 can now grab s1's former IP6",
			svc:    "s5",
			isIPv6: true,
		},
		{
			desc:    "s6 still can't get an IP6",
			svc:     "s6",
			isIPv6:  true,
			wantErr: true,
		},
		{
			desc:     "s5 unassigns in prep for enabling IP6 sharing",
			svc:      "s5",
			unassign: true,
		},
		{
			desc:       "s5 enables IP6 sharing",
			svc:        "s5",
			ports:      ports("tcp/80"),
			sharingKey: "share",
			isIPv6:     true,
		},
		{
			desc:       "s6 can get an IP6 now, with sharing",
			svc:        "s6",
			ports:      ports("tcp/443"),
			sharingKey: "share",
			isIPv6:     true,
		},

		// Test the "should-not-happen" case where an svc already has a IP from the wrong family
		{
			desc:     "s1 clear",
			svc:      "s1",
			unassign: true,
		},
		{
			desc: "s1 get an IPv4",
			svc:  "s1",
		},
		{
			desc:    "s1 get an IPv6",
			svc:     "s1",
			isIPv6:  true,
			wantErr: true,
		},
	}

	for _, test := range tests {
		service := service(test.svc, test.ports, test.sharingKey)
		if test.unassign {
			alloc.Unassign(pools, namespacedName(&service), "")
			continue
		}
		pool := "test"
		if test.isIPv6 {
			pool = "testV6"
		}
		err := alloc.allocateFromPool(pools, &service, pools[pool])
		if test.wantErr {
			assert.NotNil(t, err, "%s: should have caused an error, but did not", test.desc)
			continue
		}
		assert.Nil(t, err, "%s: AllocateFromPool(%q, \"test\")", test.desc, test.svc)
		validIPs := validIP4s
		if test.isIPv6 {
			validIPs = validIP6s
		}
		ip := service.Status.LoadBalancer.Ingress[0].IP
		assert.True(t, validIPs[ip], "%s: allocated unexpected IP %q", test.desc, ip)
	}
}

func TestAllocate(t *testing.T) {
	var svc v1.Service

	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	pools := map[string]Pool{
		// Start suite with no "default" pool
		"test1V6": mustLocalPool(t, "test1V6", "1000::4/127"),
	}
	alloc.state.Store(&allocatorState{pools: pools})
	st := alloc.Snapshot()

	// Allocate specific IP succeeds
	svc = service("t1", ports("tcp/80"), "")
	svc.Annotations[purelbv2.DesiredAddressAnnotation] = "1000::4"
	err := alloc.Allocate(st, &svc)
	assert.Nil(t, err, "specific IP allocation failed")
	assert.Equal(t, "test1V6", svc.Annotations[purelbv2.PoolAnnotation], "IP allocated from wrong pool")
	assert.Equal(t, "1000::4", svc.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")

	// Allocate specific IP fails if IP is already assigned
	svc = service("t2", ports("tcp/80"), "")
	svc.Annotations[purelbv2.DesiredAddressAnnotation] = "1000::4"
	err = alloc.Allocate(st, &svc)
	assert.Error(t, err, "specific IP allocation should have failed")

	// Allocate from specific pool succeeds
	svc = service("t3", ports("tcp/80"), "")
	svc.Annotations[purelbv2.DesiredGroupAnnotation] = "test1V6"
	err = alloc.Allocate(st, &svc)
	assert.Nil(t, err, "specific IP allocation failed")
	assert.Equal(t, "test1V6", svc.Annotations[purelbv2.PoolAnnotation], "IP allocated from wrong pool")
	assert.Equal(t, "1000::5", svc.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")

	// Pool is empty so allocation fails
	svc = service("t4", ports("tcp/80"), "")
	svc.Annotations[purelbv2.DesiredGroupAnnotation] = "test1V6"
	err = alloc.Allocate(st, &svc)
	assert.Error(t, err, "allocation from exhausted pool should have failed")

	// There's no "default" pool so allocation fails if the pool isn't
	// specified
	svc = service("t5", ports("tcp/80"), "")
	err = alloc.Allocate(st, &svc)
	assert.Error(t, err, "default pool IP allocation should have failed")

	// Add a "default" pool
	pools[defaultPoolName] = mustLocalPool(t, "default", "1.2.3.4/30")
	alloc.state.Store(&allocatorState{pools: pools})
	st = alloc.Snapshot()

	// Now that there's a "default" pool, allocation succeeds
	svc = service("t6", ports("tcp/80"), "")
	err = alloc.Allocate(st, &svc)
	assert.Nil(t, err, "default pool IP allocation failed")
	assert.Equal(t, defaultPoolName, svc.Annotations[purelbv2.PoolAnnotation], "IP allocated from wrong pool")
	assert.Equal(t, "1.2.3.4", svc.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")
}

func TestPoolMetrics(t *testing.T) {
	testSG := purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test",
		},
		Spec: purelbv2.ServiceGroupSpec{
			Local: &purelbv2.ServiceGroupLocalSpec{
				// Inside a larger subnet: a range that is its own subnet
				// loses the broadcast address, and capacity with it.
				V4Pool: &purelbv2.AddressPool{
					Pool:   "1.2.3.4/30",
					Subnet: "1.2.3.0/24",
				},
			},
		},
	}
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetPools([]*purelbv2.ServiceGroup{&testSG})
	st := alloc.Snapshot()
	pools := st.pools

	tests := []struct {
		desc       string
		svc        string
		ip         string
		ports      []v1.ServicePort
		sharingKey string
		ipsInUse   float64
	}{
		{
			desc:     "assign s1",
			svc:      "s1",
			ip:       "1.2.3.4",
			ipsInUse: 1,
		},
		{
			desc:     "assign s2",
			svc:      "s2",
			ip:       "1.2.3.5",
			ipsInUse: 2,
		},
		{
			desc:     "unassign s1",
			svc:      "s1",
			ipsInUse: 1,
		},
		{
			desc:     "unassign s2",
			svc:      "s2",
			ipsInUse: 0,
		},
		{
			desc:       "assign s1 shared",
			svc:        "s1",
			ip:         "1.2.3.4",
			sharingKey: "key",
			ports:      ports("tcp/80"),
			ipsInUse:   1,
		},
		{
			desc:       "assign s2 shared",
			svc:        "s2",
			ip:         "1.2.3.4",
			sharingKey: "key",
			ports:      ports("tcp/443"),
			ipsInUse:   1,
		},
		{
			desc:       "assign s3 shared",
			svc:        "s3",
			ip:         "1.2.3.4",
			sharingKey: "key",
			ports:      ports("tcp/23"),
			ipsInUse:   1,
		},
		{
			desc:     "unassign s1 shared",
			svc:      "s1",
			ports:    ports("tcp/80"),
			ipsInUse: 1,
		},
		{
			desc:     "unassign s2 shared",
			svc:      "s2",
			ports:    ports("tcp/443"),
			ipsInUse: 1,
		},
		{
			desc:     "unassign s3 shared",
			svc:      "s3",
			ports:    ports("tcp/23"),
			ipsInUse: 0,
		},
	}

	// The "test" pool contains one range: 1.2.3.4/30
	assert.Equal(t, 4.0, ptu.ToFloat64(poolCapacity.WithLabelValues("test", "ipv4")), "stats.poolCapacity invalid")

	for _, test := range tests {
		service := service(test.svc, test.ports, test.sharingKey)
		if test.ip == "" {
			alloc.Unassign(pools, namespacedName(&service), "")
			assert.Equal(t, test.ipsInUse, ptu.ToFloat64(poolActive.WithLabelValues(testSG.Name, "ipv4")), "incorrect pool active IP count after unassign")
			continue
		}

		service.Annotations[purelbv2.DesiredAddressAnnotation] = test.ip
		err := alloc.Allocate(st, &service)
		assert.Nil(t, err, "%q: Assign(%q, %q)", test.desc, test.svc, test.ip)
		assert.Equal(t, testSG.ObjectMeta.Name, service.Annotations[purelbv2.PoolAnnotation], "incorrect pool assigned")
		assert.Equal(t, test.ipsInUse, ptu.ToFloat64(poolActive.WithLabelValues(testSG.Name, "ipv4")), "incorrect pool active IP count after allocation")
	}
}

// TestSpecificAddress tests allocations when a specific address is
// requested
func TestSpecificAddress(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})

	groups := []*purelbv2.ServiceGroup{
		{ObjectMeta: metav1.ObjectMeta{Name: defaultPoolName},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pool: &purelbv2.AddressPool{
						Pool:   "1.2.3.0/31",
						Subnet: "1.2.3.0/31",
					},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "alternate"},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pool: &purelbv2.AddressPool{
						Pool:   "3.2.1.0/31",
						Subnet: "3.2.1.0/31",
					},
				},
			},
		},
	}

	if alloc.SetPools(groups) != nil {
		t.Fatal("SetConfig failed")
	}
	st := alloc.Snapshot()

	// Fail to allocate a specific address that's not in the default
	// pool
	svc1 := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				purelbv2.DesiredGroupAnnotation:   defaultPoolName,
				purelbv2.DesiredAddressAnnotation: "1.2.3.8",
			},
		},
	}
	err := alloc.Allocate(st, svc1)
	assert.Error(t, err, "address allocated but shouldn't be")

	// Allocate a specific address in the default pool
	svc1.Annotations[purelbv2.DesiredAddressAnnotation] = "1.2.3.0"
	err = alloc.Allocate(st, svc1)
	assert.Nil(t, err, "error allocating address")
	assert.Equal(t, defaultPoolName, svc1.Annotations[purelbv2.PoolAnnotation], "incorrect pool chosen")
	assert.Equal(t, svc1.Annotations[purelbv2.DesiredAddressAnnotation], svc1.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")

}

// TestSharingSimple tests address sharing with no address or pool
// specified. Addresses should come from the "default" pool.
func TestSharingSimple(t *testing.T) {
	const sharing = "sharing-is-caring"
	spec := v1.ServiceSpec{}

	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})

	groups := []*purelbv2.ServiceGroup{
		{ObjectMeta: metav1.ObjectMeta{Name: defaultPoolName},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pool: &purelbv2.AddressPool{
						Pool:   "1.2.3.0/31",
						Subnet: "1.2.3.0/31",
					},
				},
			},
		},
	}

	if alloc.SetPools(groups) != nil {
		t.Fatal("SetConfig failed")
	}
	st := alloc.Snapshot()

	svc1 := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc1",
			Annotations: map[string]string{
				purelbv2.DesiredGroupAnnotation: defaultPoolName,
				purelbv2.SharingAnnotation:      sharing,
			},
		},
		Spec: spec,
	}
	err := alloc.Allocate(st, svc1)
	assert.Nil(t, err, "error allocating address")
	assert.Equal(t, defaultPoolName, svc1.Annotations[purelbv2.PoolAnnotation], "incorrect pool chosen")
	assert.Equal(t, "1.2.3.0", svc1.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")

	// Mismatched SharingAnnotation so different address
	svc2 := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc2",
			Annotations: map[string]string{
				purelbv2.DesiredGroupAnnotation: defaultPoolName,
				purelbv2.SharingAnnotation:      "i-really-dont-care-do-u",
			},
		},
		Spec: spec,
	}
	err = alloc.Allocate(st, svc2)
	assert.Nil(t, err, "error allocating address")
	assert.Equal(t, defaultPoolName, svc2.Annotations[purelbv2.PoolAnnotation], "incorrect pool chosen")
	assert.Equal(t, "1.2.3.1", svc2.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")

	// Matching SharingAnnotation so same address as svc1
	svc3 := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc3",
			Annotations: map[string]string{
				purelbv2.DesiredGroupAnnotation: defaultPoolName,
				purelbv2.SharingAnnotation:      sharing,
			},
		},
		Spec: spec,
	}
	err = alloc.Allocate(st, svc3)
	assert.Nil(t, err, "error allocating address")
	assert.Equal(t, defaultPoolName, svc3.Annotations[purelbv2.PoolAnnotation], "incorrect pool chosen")
	assert.Equal(t, "1.2.3.0", svc3.Status.LoadBalancer.Ingress[0].IP, "IP wasn't assigned to service ingress")
}

func TestParseGroups(t *testing.T) {
	tests := []struct {
		desc string
		raw  []*purelbv2.ServiceGroup
		want map[string]Pool
	}{
		{desc: "empty config",
			raw:  []*purelbv2.ServiceGroup{},
			want: map[string]Pool{},
		},

		{desc: "config using all features",
			raw: []*purelbv2.ServiceGroup{
				localServiceGroup("pool1", "10.20.0.0/16"),
				localServiceGroup("pool2", "30.0.0.0/8"),
				localServiceGroup("pool3", "40.0.0.0/25"),
				localServiceGroup("pool4", "2001:db8::/126"),
			},
			want: map[string]Pool{
				"pool1": mustLocalPool(t, "pool1", "10.20.0.0/16"),
				"pool2": mustLocalPool(t, "pool2", "30.0.0.0/8"),
				"pool3": mustLocalPool(t, "pool3", "40.0.0.0/25"),
				"pool4": mustLocalPool(t, "pool4", "2001:db8::/126"),
			},
		},

		{desc: "invalid CIDR",
			raw: []*purelbv2.ServiceGroup{
				localServiceGroup("pool1", "100.200.300.400/24"),
			},
			want: map[string]Pool{},
		},

		{desc: "invalid CIDR prefix length",
			raw: []*purelbv2.ServiceGroup{
				localServiceGroup("pool1", "1.2.3.0/33"),
			},
			want: map[string]Pool{},
		},

		{desc: "duplicate group name",
			raw: []*purelbv2.ServiceGroup{
				localServiceGroup("pool1", "10.20.0.0/16"),
				localServiceGroup("pool1", "30.0.0.0/8"),
			},
			want: map[string]Pool{
				"pool1": mustLocalPool(t, "pool1", "10.20.0.0/16"),
			},
		},

		{desc: "duplicate CIDRs",
			raw: []*purelbv2.ServiceGroup{
				localServiceGroup("pool1", "10.0.0.0/8"),
				localServiceGroup("pool2", "10.0.0.0/8"),
			},
			want: map[string]Pool{
				"pool1": mustLocalPool(t, "pool1", "10.0.0.0/8"),
			},
		},

		{desc: "overlapping CIDRs",
			raw: []*purelbv2.ServiceGroup{
				localServiceGroup("pool1", "10.0.0.0/8"),
				localServiceGroup("pool2", "10.0.0.0/16"),
			},
			want: map[string]Pool{
				"pool1": mustLocalPool(t, "pool1", "10.0.0.0/8"),
			},
		},
	}

	k := &testK8S{t: t}
	alloc := New(log.NewNopLogger())
	alloc.client = k

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			got := alloc.parseGroups(test.raw)
			if diff := cmp.Diff(test.want, got, purelbv2.IPRangeComparer, cmp.AllowUnexported(LocalPool{})); diff != "" {
				t.Errorf("%q: parse returned wrong result (-want, +got)\n%s", test.desc, diff)
			}
		})
	}
}

func TestServiceAddresses(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.client = &testK8S{t: t}

	addr1 := "1000::4:1"
	addr2 := "1000::4:2"
	svc1 := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "svc1",
		},
		Spec: v1.ServiceSpec{},
	}

	// Test no address configured
	ips, err := alloc.serviceAddresses(svc1)
	assert.Nil(t, err)
	assert.Nil(t, ips)

	// Test deprecated LoadBalancerIP field
	svc1.Spec.LoadBalancerIP = addr1
	ips, err = alloc.serviceAddresses(svc1)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(ips))
	assert.Equal(t, ips[0].String(), addr1)

	// Test the preferred way to assign a specific address (i.e., our
	// annotation). This overrides LoadBalancerIP.
	svc1.ObjectMeta = metav1.ObjectMeta{
		Annotations: map[string]string{
			purelbv2.DesiredAddressAnnotation: addr2,
		},
	}
	ips, err = alloc.serviceAddresses(svc1)
	assert.Nil(t, err)
	assert.Equal(t, 1, len(ips))
	assert.Equal(t, ips[0].String(), addr2)

	// Test multiple addresses
	svc1.ObjectMeta = metav1.ObjectMeta{
		Annotations: map[string]string{
			purelbv2.DesiredAddressAnnotation: addr1 + "," + addr2,
		},
	}
	ips, err = alloc.serviceAddresses(svc1)
	assert.Nil(t, err)
	assert.Equal(t, 2, len(ips))
	assert.Equal(t, ips[0].String(), addr1)
	assert.Equal(t, ips[1].String(), addr2)
}

// Some helpers

func ports(ports ...string) []v1.ServicePort {
	var ret []v1.ServicePort
	for _, s := range ports {
		fs := strings.Split(s, "/")
		p, err := strconv.Atoi(fs[1])
		if err != nil {
			panic("bad port in test")
		}
		proto := v1.ProtocolTCP
		if fs[0] == "udp" {
			proto = v1.ProtocolUDP
		}
		ret = append(ret, v1.ServicePort{Protocol: proto, Port: int32(p)})
	}
	return ret
}

func localServiceGroup(name string, pool string) *purelbv2.ServiceGroup {
	// Detect IPv6 by looking for ':'
	spec := purelbv2.ServiceGroupLocalSpec{}
	if strings.Contains(pool, ":") {
		spec.V6Pool = &purelbv2.AddressPool{Pool: pool, Subnet: pool}
	} else {
		spec.V4Pool = &purelbv2.AddressPool{Pool: pool, Subnet: pool}
	}
	return serviceGroup(name, purelbv2.ServiceGroupSpec{
		Local: &spec,
	})
}

func serviceGroup(name string, spec purelbv2.ServiceGroupSpec) *purelbv2.ServiceGroup {
	return &purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: spec,
	}
}

func service(name string, ports []v1.ServicePort, sharingKey string) v1.Service {
	service := v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "unit",
			Name:        name,
			Annotations: map[string]string{},
		},
		Spec: v1.ServiceSpec{Ports: ports},
	}

	if sharingKey != "" {
		service.Annotations[purelbv2.SharingAnnotation] = sharingKey
	}

	return service
}

// ============================================================================
// Multi-pool allocator tests
// ============================================================================

// mockActiveSubnets returns a function that always returns the given subnets.
func mockActiveSubnets(subnets []string) ActiveSubnetsFunc {
	return func(namespace string) ([]string, error) {
		return subnets, nil
	}
}

func multiPoolServiceGroup(name string, pools []purelbv2.AddressPool) *purelbv2.ServiceGroup {
	return &purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: purelbv2.ServiceGroupSpec{
			Local: &purelbv2.ServiceGroupLocalSpec{
				V4Pools:   pools,
				MultiPool: true,
			},
		},
	}
}

func TestIsMultiPool(t *testing.T) {
	// Pool with multiPool enabled
	mp, _ := NewLocalPool("mp", allocatorTestLogger,
		&purelbv2.AddressPool{Pool: "10.0.0.0/31", Subnet: "10.0.0.0/24"},
		nil, nil, nil, purelbv2.PoolTypeLocal, false, true, false)

	// Pool without multiPool
	sp, _ := NewLocalPool("sp", allocatorTestLogger,
		&purelbv2.AddressPool{Pool: "10.0.1.0/31", Subnet: "10.0.1.0/24"},
		nil, nil, nil, purelbv2.PoolTypeLocal, false, false, false)

	// Annotation "true" overrides pool default false
	svc1 := service("svc1", ports("tcp/80"), "")
	svc1.Annotations[purelbv2.MultiPoolAnnotation] = "true"
	assert.True(t, isMultiPool(&svc1, sp), "annotation should override pool default")

	// Annotation "false" overrides pool default true
	svc2 := service("svc2", ports("tcp/80"), "")
	svc2.Annotations[purelbv2.MultiPoolAnnotation] = "false"
	assert.False(t, isMultiPool(&svc2, mp), "annotation should override pool default")

	// No annotation, pool default wins
	svc3 := service("svc3", ports("tcp/80"), "")
	assert.True(t, isMultiPool(&svc3, mp), "pool default should apply")
	assert.False(t, isMultiPool(&svc3, sp), "pool default should apply")
}

func TestAllocateMultiPool(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetActiveSubnets(mockActiveSubnets([]string{"192.168.1.0/24", "192.168.2.0/24"}), "purelb")

	groups := []*purelbv2.ServiceGroup{
		multiPoolServiceGroup(defaultPoolName, []purelbv2.AddressPool{
			{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"},
			{Pool: "192.168.2.0/31", Subnet: "192.168.2.0/24"},
		}),
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	// Multi-pool allocation via pool default
	svc := service("svc1", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	err := alloc.Allocate(st, &svc)
	assert.NoError(t, err, "multi-pool allocation should succeed")
	assert.Equal(t, 2, len(svc.Status.LoadBalancer.Ingress), "should get 2 IPs")
	assert.Equal(t, defaultPoolName, svc.Annotations[purelbv2.PoolAnnotation])
}

func TestAllocateMultiPoolAnnotationOverride(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetActiveSubnets(mockActiveSubnets([]string{"192.168.1.0/24", "192.168.2.0/24"}), "purelb")

	// Pool without multiPool
	groups := []*purelbv2.ServiceGroup{
		{
			ObjectMeta: metav1.ObjectMeta{Name: defaultPoolName},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pools: []purelbv2.AddressPool{
						{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"},
						{Pool: "192.168.2.0/31", Subnet: "192.168.2.0/24"},
					},
				},
			},
		},
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	// Annotation triggers multi-pool even though pool doesn't have it
	svc := service("svc1", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	svc.Annotations[purelbv2.MultiPoolAnnotation] = "true"
	err := alloc.Allocate(st, &svc)
	assert.NoError(t, err, "annotation-triggered multi-pool should succeed")
	assert.Equal(t, 2, len(svc.Status.LoadBalancer.Ingress), "should get 2 IPs via annotation override")
}

func TestMultiPoolRejectsSharingKey(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetActiveSubnets(mockActiveSubnets([]string{"192.168.1.0/24"}), "purelb")

	groups := []*purelbv2.ServiceGroup{
		multiPoolServiceGroup(defaultPoolName, []purelbv2.AddressPool{
			{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"},
		}),
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	// Multi-pool + sharing key should error
	svc := service("svc1", ports("tcp/80"), "share-me")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	err := alloc.Allocate(st, &svc)
	assert.Error(t, err, "multi-pool + sharing should be rejected")
	assert.Contains(t, err.Error(), "sharing")
}

func TestMultiPoolBackwardCompat(t *testing.T) {
	// Non-multi-pool service should still get exactly 1 IP
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})

	groups := []*purelbv2.ServiceGroup{
		{
			ObjectMeta: metav1.ObjectMeta{Name: defaultPoolName},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pools: []purelbv2.AddressPool{
						{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"},
						{Pool: "192.168.2.0/31", Subnet: "192.168.2.0/24"},
					},
				},
			},
		},
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	svc := service("svc1", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	err := alloc.Allocate(st, &svc)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(svc.Status.LoadBalancer.Ingress), "non-multi-pool should get exactly 1 IP")
}

// ============================================================================
// BalancePools allocation allocator tests
// ============================================================================

func TestBalancePoolsMultiPoolMutualExclusion(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetActiveSubnets(mockActiveSubnets([]string{"10.0.0.0/24", "10.0.1.0/24"}), "purelb")

	// ServiceGroup with both multiPool and balancePools set
	groups := []*purelbv2.ServiceGroup{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pools: []purelbv2.AddressPool{
						{Pool: "10.0.0.1-10.0.0.5", Subnet: "10.0.0.0/24"},
						{Pool: "10.0.1.1-10.0.1.5", Subnet: "10.0.1.0/24"},
					},
					MultiPool:    true,
					BalancePools: true,
				},
			},
		},
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	svc := service("svc1", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}

	err := alloc.Allocate(st, &svc)
	assert.Error(t, err, "multi-pool and balancePools should be mutually exclusive")
	assert.Contains(t, err.Error(), "mutually exclusive")
}

func TestSkipIPv6DADAnnotation(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})

	groups := []*purelbv2.ServiceGroup{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "dad-skip", Namespace: "purelb"},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pool:      &purelbv2.AddressPool{Pool: "10.0.0.1/32", Subnet: "10.0.0.1/32"},
					SkipIPv6DAD: true,
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "no-dad-skip", Namespace: "purelb"},
			Spec: purelbv2.ServiceGroupSpec{
				Local: &purelbv2.ServiceGroupLocalSpec{
					V4Pool: &purelbv2.AddressPool{Pool: "10.0.1.1/32", Subnet: "10.0.1.1/32"},
				},
			},
		},
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	// Allocate from pool with skipIPv6DAD=true — annotation should be set
	svc := service("svc-dad", ports("tcp/80"), "")
	svc.Annotations[purelbv2.DesiredGroupAnnotation] = "dad-skip"
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	err := alloc.Allocate(st, &svc)
	assert.NoError(t, err)
	assert.Equal(t, "true", svc.Annotations[purelbv2.SkipIPv6DADAnnotation],
		"skip-ipv6-dad annotation should be set when pool has skipIPv6DAD=true")

	// Allocate from pool with skipIPv6DAD=false — annotation should not be set
	svc2 := service("svc-no-dad", ports("tcp/80"), "")
	svc2.Annotations[purelbv2.DesiredGroupAnnotation] = "no-dad-skip"
	svc2.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	err = alloc.Allocate(st, &svc2)
	assert.NoError(t, err)
	_, hasAnnotation := svc2.Annotations[purelbv2.SkipIPv6DADAnnotation]
	assert.False(t, hasAnnotation,
		"skip-ipv6-dad annotation should not be present when pool has skipIPv6DAD=false")
}

func TestIncrementalMultiPool(t *testing.T) {
	// Start with 2 active subnets
	activeSubnets := []string{"192.168.1.0/24", "192.168.2.0/24"}
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetActiveSubnets(mockActiveSubnets(activeSubnets), "purelb")

	groups := []*purelbv2.ServiceGroup{
		multiPoolServiceGroup(defaultPoolName, []purelbv2.AddressPool{
			{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"},
			{Pool: "192.168.2.0/31", Subnet: "192.168.2.0/24"},
			{Pool: "192.168.3.0/31", Subnet: "192.168.3.0/24"}, // No active nodes yet
		}),
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	// Initial allocation — gets 2 IPs (subnets 1 and 2 active)
	svc := service("svc1", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	err := alloc.Allocate(st, &svc)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(svc.Status.LoadBalancer.Ingress), "initial: should get 2 IPs")

	// IncrementalMultiPool with same subnets — no-op
	added, err := alloc.IncrementalMultiPool(st, &svc)
	assert.NoError(t, err)
	assert.False(t, added, "no new subnets, should be no-op")
	assert.Equal(t, 2, len(svc.Status.LoadBalancer.Ingress), "still 2 IPs")

	// Now a 3rd subnet becomes active
	alloc.SetActiveSubnets(mockActiveSubnets([]string{"192.168.1.0/24", "192.168.2.0/24", "192.168.3.0/24"}), "purelb")

	// IncrementalMultiPool should add a 3rd IP
	added, err = alloc.IncrementalMultiPool(st, &svc)
	assert.NoError(t, err)
	assert.True(t, added, "new subnet available, should add IP")
	assert.Equal(t, 3, len(svc.Status.LoadBalancer.Ingress), "should now have 3 IPs")
}

func TestIncrementalMultiPoolNoOp(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetActiveSubnets(mockActiveSubnets([]string{"192.168.1.0/24"}), "purelb")

	groups := []*purelbv2.ServiceGroup{
		multiPoolServiceGroup(defaultPoolName, []purelbv2.AddressPool{
			{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"},
		}),
	}
	assert.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()

	// Allocate — gets 1 IP (only 1 range)
	svc := service("svc1", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	assert.NoError(t, alloc.Allocate(st, &svc))
	assert.Equal(t, 1, len(svc.Status.LoadBalancer.Ingress))

	// IncrementalMultiPool with all ranges covered — no-op
	added, err := alloc.IncrementalMultiPool(st, &svc)
	assert.NoError(t, err)
	assert.False(t, added, "all ranges covered, should be no-op")
	assert.Equal(t, 1, len(svc.Status.LoadBalancer.Ingress))
}

// =================================================================
// Part A: ServiceGroup display (.status subresource) tests
// =================================================================

// fakeStatusPool implements just enough of Pool for buildStatus tests.
// Each field is set per-case to exercise a specific buildStatus branch.
type fakeStatusPool struct {
	name             string
	poolType         string
	ipamSource       string
	displayAddresses []string
	inUseV4          int
	inUseV6          int
	sizeV4           uint64
	sizeV6           uint64
	hasKnownCapacity bool
}

func (f *fakeStatusPool) String() string                                    { return f.name }
func (f *fakeStatusPool) PoolType() string                                  { return f.poolType }
func (f *fakeStatusPool) IPAMSource() string                                { return f.ipamSource }
func (f *fakeStatusPool) DisplayAddresses() []string                        { return f.displayAddresses }
func (f *fakeStatusPool) InUseV4() int                                      { return f.inUseV4 }
func (f *fakeStatusPool) InUseV6() int                                      { return f.inUseV6 }
func (f *fakeStatusPool) SizeV4() uint64                                    { return f.sizeV4 }
func (f *fakeStatusPool) SizeV6() uint64                                    { return f.sizeV6 }
func (f *fakeStatusPool) HasKnownCapacity() bool                            { return f.hasKnownCapacity }
func (f *fakeStatusPool) InUse() int                                        { return f.inUseV4 + f.inUseV6 }
func (f *fakeStatusPool) Size() uint64                                      { return f.sizeV4 + f.sizeV6 }
func (f *fakeStatusPool) Notify(context.Context, *v1.Service) error         { return nil }
func (f *fakeStatusPool) Assign(context.Context, net.IP, *v1.Service) error { return nil }
func (f *fakeStatusPool) AssignNext(context.Context, *v1.Service) error     { return nil }
func (f *fakeStatusPool) Release(context.Context, string) error             { return nil }
func (f *fakeStatusPool) ReleaseIP(context.Context, string, net.IP) error   { return nil }
func (f *fakeStatusPool) AssignNextPerRange(context.Context, *v1.Service, []string) error {
	return nil
}
func (f *fakeStatusPool) Allocate(context.Context, AllocRequest) ([]net.IP, error) {
	return nil, nil
}
func (f *fakeStatusPool) Overlaps(Pool) bool   { return false }
func (f *fakeStatusPool) Contains(net.IP) bool { return false }
func (f *fakeStatusPool) SkipIPv6DAD() bool    { return false }
func (f *fakeStatusPool) MultiPool() bool      { return false }
func (f *fakeStatusPool) BalancePools() bool   { return false }

// ptrI64 returns a pointer to v. Used for inline expected-value
// construction in table-driven tests.
func ptrI64(v int64) *int64 { return &v }

func TestBuildStatus(t *testing.T) {
	cases := []struct {
		name string
		pool *fakeStatusPool
		want purelbv2.ServiceGroupStatus
	}{
		{
			name: "cluster-IPAM local pool, partial allocation",
			pool: &fakeStatusPool{
				poolType:         "local",
				ipamSource:       "Cluster",
				displayAddresses: []string{"192.168.1.0/24"},
				inUseV4:          3,
				sizeV4:           254,
				hasKnownCapacity: true,
			},
			want: purelbv2.ServiceGroupStatus{
				Announce:      "Local",
				IPAM:          "Cluster",
				Addresses:     []string{"192.168.1.0/24"},
				AllocatedIPv4: 3,
				AllocatedIPv6: 0,
				AvailableIPv4: ptrI64(251),
				AvailableIPv6: ptrI64(0),
			},
		},
		{
			name: "cluster-IPAM remote pool, dual-stack",
			pool: &fakeStatusPool{
				poolType:         "remote",
				ipamSource:       "Cluster",
				displayAddresses: []string{"172.16.0.0/24", "2001:db8::/120"},
				inUseV4:          5,
				inUseV6:          2,
				sizeV4:           254,
				sizeV6:           65535,
				hasKnownCapacity: true,
			},
			want: purelbv2.ServiceGroupStatus{
				Announce:      "Remote",
				IPAM:          "Cluster",
				Addresses:     []string{"172.16.0.0/24", "2001:db8::/120"},
				AllocatedIPv4: 5,
				AllocatedIPv6: 2,
				AvailableIPv4: ptrI64(249),
				AvailableIPv6: ptrI64(65533),
			},
		},
		{
			name: "external-IPAM (no known capacity): Available fields nil",
			pool: &fakeStatusPool{
				poolType:         "remote",
				ipamSource:       "external-ipam",
				displayAddresses: nil,
				inUseV4:          12,
				inUseV6:          0,
				hasKnownCapacity: false,
			},
			want: purelbv2.ServiceGroupStatus{
				Announce:      "Remote",
				IPAM:          "external-ipam",
				Addresses:     nil,
				AllocatedIPv4: 12,
				AllocatedIPv6: 0,
				// AvailableIPv4 + AvailableIPv6 left nil
			},
		},
		{
			name: "empty local pool: Allocated=0, Available=full capacity",
			pool: &fakeStatusPool{
				poolType:         "local",
				ipamSource:       "Cluster",
				displayAddresses: []string{"10.0.0.0/30"},
				sizeV4:           4,
				hasKnownCapacity: true,
			},
			want: purelbv2.ServiceGroupStatus{
				Announce:      "Local",
				IPAM:          "Cluster",
				Addresses:     []string{"10.0.0.0/30"},
				AllocatedIPv4: 0,
				AllocatedIPv6: 0,
				AvailableIPv4: ptrI64(4),
				AvailableIPv6: ptrI64(0),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildStatus(tc.pool)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("buildStatus mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestStatusEqual(t *testing.T) {
	base := purelbv2.ServiceGroupStatus{
		Announce: "Local", IPAM: "Cluster",
		Addresses:     []string{"192.168.1.0/24"},
		AllocatedIPv4: 3, AllocatedIPv6: 0,
		AvailableIPv4: ptrI64(251), AvailableIPv6: ptrI64(0),
	}

	cases := []struct {
		name string
		a, b purelbv2.ServiceGroupStatus
		want bool
	}{
		{name: "identical", a: base, b: base, want: true},
		{
			name: "Announce differs",
			a:    base,
			b:    func() purelbv2.ServiceGroupStatus { c := base; c.Announce = "Remote"; return c }(),
			want: false,
		},
		{
			name: "IPAM differs",
			a:    base,
			b:    func() purelbv2.ServiceGroupStatus { c := base; c.IPAM = "external-ipam"; return c }(),
			want: false,
		},
		{
			name: "AllocatedIPv4 differs",
			a:    base,
			b:    func() purelbv2.ServiceGroupStatus { c := base; c.AllocatedIPv4 = 4; return c }(),
			want: false,
		},
		{
			name: "Available* nil vs ptr-to-equal-value differ",
			a:    base,
			b:    func() purelbv2.ServiceGroupStatus { c := base; c.AvailableIPv4 = nil; return c }(),
			want: false,
		},
		{
			name: "Available* both nil match",
			a:    func() purelbv2.ServiceGroupStatus { c := base; c.AvailableIPv4 = nil; c.AvailableIPv6 = nil; return c }(),
			b:    func() purelbv2.ServiceGroupStatus { c := base; c.AvailableIPv4 = nil; c.AvailableIPv6 = nil; return c }(),
			want: true,
		},
		{
			name: "Available* separate-allocation-same-value match (this is the key cache-elision case)",
			a:    base,
			b: func() purelbv2.ServiceGroupStatus {
				c := base
				v4, v6 := int64(251), int64(0)
				c.AvailableIPv4 = &v4
				c.AvailableIPv6 = &v6
				return c
			}(),
			want: true,
		},
		{
			name: "Addresses length differs",
			a:    base,
			b: func() purelbv2.ServiceGroupStatus {
				c := base
				c.Addresses = []string{"192.168.1.0/24", "extra"}
				return c
			}(),
			want: false,
		},
		{
			name: "Addresses content differs",
			a:    base,
			b:    func() purelbv2.ServiceGroupStatus { c := base; c.Addresses = []string{"10.0.0.0/24"}; return c }(),
			want: false,
		},
		{
			name: "Addresses both empty match",
			a:    func() purelbv2.ServiceGroupStatus { c := base; c.Addresses = nil; return c }(),
			b:    func() purelbv2.ServiceGroupStatus { c := base; c.Addresses = nil; return c }(),
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := statusEqual(tc.a, tc.b)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestInt64PtrEqual(t *testing.T) {
	a, b := int64(5), int64(5)
	c := int64(7)
	assert.True(t, int64PtrEqual(nil, nil), "both nil should be equal")
	assert.False(t, int64PtrEqual(&a, nil), "ptr vs nil should differ")
	assert.False(t, int64PtrEqual(nil, &a), "nil vs ptr should differ")
	assert.True(t, int64PtrEqual(&a, &b), "separate alloc same value should be equal")
	assert.False(t, int64PtrEqual(&a, &c), "different values should differ")
	assert.True(t, int64PtrEqual(&a, &a), "same pointer should be equal")
}

func TestClassifyStatusErr(t *testing.T) {
	assert.Equal(t, "success", classifyStatusErr(nil))
	assert.Equal(t, "conflict", classifyStatusErr(apierrors.NewConflict(
		schema.GroupResource{Group: "purelb.io", Resource: "servicegroups"},
		"test", nil)))
	assert.Equal(t, "forbidden", classifyStatusErr(apierrors.NewForbidden(
		schema.GroupResource{Group: "purelb.io", Resource: "servicegroups/status"},
		"test", nil)))
	// Any error not matching IsConflict / IsForbidden → "other"
	assert.Equal(t, "other", classifyStatusErr(fmt.Errorf("some random error")))
}

func TestCapitalize(t *testing.T) {
	assert.Equal(t, "", capitalize(""))
	assert.Equal(t, "Local", capitalize("local"))
	assert.Equal(t, "Remote", capitalize("remote"))
	assert.Equal(t, "Already", capitalize("Already"), "already-capitalized should be unchanged")
	assert.Equal(t, "A", capitalize("a"))
}

// fakeStatusWriter captures ServiceGroupStatusWriter calls for tests of
// maybeUpdateSGStatus. The next write returns nextErr when non-nil;
// errForSG fails every write for the named ServiceGroups.
type fakeStatusWriter struct {
	updates       []*purelbv2.ServiceGroup
	nextErr       error
	errForSG      map[string]error
	apiCtxCalls   int
	shutdownCalls int
}

func (f *fakeStatusWriter) UpdateServiceGroupStatus(_ context.Context, sg *purelbv2.ServiceGroup) error {
	f.updates = append(f.updates, sg.DeepCopy())
	if err, ok := f.errForSG[sg.Name]; ok {
		return err
	}
	if f.nextErr != nil {
		err := f.nextErr
		f.nextErr = nil
		return err
	}
	return nil
}
func (f *fakeStatusWriter) APIContext() (context.Context, context.CancelFunc) {
	f.apiCtxCalls++
	return context.Background(), func() {}
}
func (f *fakeStatusWriter) IsShutdownError(err error) bool {
	f.shutdownCalls++
	return false
}

func TestMaybeUpdateSGStatus_NoopCacheElision(t *testing.T) {
	alloc := New(allocatorTestLogger)
	fakeWriter := &fakeStatusWriter{}
	alloc.SetServiceGroupStatusWriter(fakeWriter)

	sg := &purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "test-sg", Namespace: "purelb-system"},
	}
	pool := &fakeStatusPool{
		name:             "test-sg",
		poolType:         "local",
		ipamSource:       "Cluster",
		displayAddresses: []string{"192.168.1.0/24"},
		inUseV4:          3,
		sizeV4:           254,
		hasKnownCapacity: true,
	}
	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{"test-sg": pool},
		sgByName: map[string]*purelbv2.ServiceGroup{"test-sg": sg},
	})

	// First call: writes status.
	alloc.maybeUpdateSGStatus(pool)
	assert.Equal(t, 1, len(fakeWriter.updates), "first call should write")

	// Second call with unchanged pool state: cache-elision → no write.
	alloc.maybeUpdateSGStatus(pool)
	assert.Equal(t, 1, len(fakeWriter.updates), "no-op second call should NOT write")

	// State change → write fires again.
	pool.inUseV4 = 4
	alloc.maybeUpdateSGStatus(pool)
	assert.Equal(t, 2, len(fakeWriter.updates), "changed state should write")
}

func TestMaybeUpdateSGStatus_ErrorPath(t *testing.T) {
	alloc := New(allocatorTestLogger)
	fakeWriter := &fakeStatusWriter{
		nextErr: apierrors.NewConflict(
			schema.GroupResource{Group: "purelb.io", Resource: "servicegroups"},
			"test", nil),
	}
	alloc.SetServiceGroupStatusWriter(fakeWriter)

	sg := &purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "test-sg", Namespace: "purelb-system"},
	}
	pool := &fakeStatusPool{
		name: "test-sg", poolType: "local", ipamSource: "Cluster",
		inUseV4: 1, sizeV4: 4, hasKnownCapacity: true,
	}
	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{"test-sg": pool},
		sgByName: map[string]*purelbv2.ServiceGroup{"test-sg": sg},
	})

	// First call fails with conflict; should NOT update lastWritten cache.
	alloc.maybeUpdateSGStatus(pool)
	assert.Equal(t, 1, len(fakeWriter.updates), "first call attempts the write")
	// Second call (no state change) retries because cache wasn't updated.
	alloc.maybeUpdateSGStatus(pool)
	assert.Equal(t, 2, len(fakeWriter.updates), "after error, next call should retry (cache not updated)")
}

func TestMaybeUpdateSGStatus_NilClient(t *testing.T) {
	alloc := New(allocatorTestLogger)
	// sgStatusClient NOT set — should silently skip.
	pool := &fakeStatusPool{name: "test-sg", poolType: "local"}
	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{"test-sg": pool},
		sgByName: map[string]*purelbv2.ServiceGroup{"test-sg": {ObjectMeta: metav1.ObjectMeta{Name: "test-sg"}}},
	})
	// No-op; just verify no panic.
	alloc.maybeUpdateSGStatus(pool)
}

func TestMaybeUpdateSGStatus_UnknownPool(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetServiceGroupStatusWriter(&fakeStatusWriter{})
	// Pool whose name isn't in sgByName — should silently skip.
	pool := &fakeStatusPool{name: "unknown-sg", poolType: "local"}
	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{},
		sgByName: map[string]*purelbv2.ServiceGroup{},
	})
	// No-op; no panic.
	alloc.maybeUpdateSGStatus(pool)
}

// sgFor builds a minimal ServiceGroup object for status-writer tests.
func sgFor(name string) *purelbv2.ServiceGroup {
	return &purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "purelb-system"},
	}
}

// statusByName indexes a fakeStatusWriter's captured writes by
// ServiceGroup name. Map iteration in PublishAllSGStatus makes write
// order nondeterministic, so tests must never assert on it.
func statusByName(w *fakeStatusWriter) map[string]purelbv2.ServiceGroupStatus {
	out := map[string]purelbv2.ServiceGroupStatus{}
	for _, sg := range w.updates {
		out[sg.Name] = sg.Status
	}
	return out
}

// TestPublishAllSGStatus is the core of the "blank status" fix: pools
// that have never allocated an address must still publish their
// announce method, IPAM source, addresses and capacity. Covers IPv4,
// IPv6 and dual-stack so the v6 half can't silently regress.
func TestPublishAllSGStatus(t *testing.T) {
	alloc := New(allocatorTestLogger)
	writer := &fakeStatusWriter{}
	alloc.SetServiceGroupStatusWriter(writer)

	v4 := &fakeStatusPool{
		name: "v4-only", poolType: "local", ipamSource: "Cluster",
		displayAddresses: []string{"192.168.1.0/24"},
		sizeV4:           254, hasKnownCapacity: true,
	}
	v6 := &fakeStatusPool{
		name: "v6-only", poolType: "local", ipamSource: "Cluster",
		displayAddresses: []string{"fc00::/120"},
		sizeV6:           256, hasKnownCapacity: true,
	}
	dual := &fakeStatusPool{
		name: "dual", poolType: "remote", ipamSource: "Cluster",
		displayAddresses: []string{"10.0.0.0/24", "fc00:1::/120"},
		sizeV4:           254, sizeV6: 256, hasKnownCapacity: true,
	}

	alloc.state.Store(&allocatorState{
		pools: map[string]Pool{"v4-only": v4, "v6-only": v6, "dual": dual},
		sgByName: map[string]*purelbv2.ServiceGroup{
			"v4-only": sgFor("v4-only"), "v6-only": sgFor("v6-only"), "dual": sgFor("dual"),
		},
	})

	require.NoError(t, alloc.PublishAllSGStatus(context.Background()))
	assert.Equal(t, 3, len(writer.updates), "every pool should publish, allocations or not")

	got := statusByName(writer)
	assert.Equal(t, purelbv2.ServiceGroupStatus{
		Announce: "Local", IPAM: "Cluster",
		Addresses:     []string{"192.168.1.0/24"},
		AllocatedIPv4: 0, AllocatedIPv6: 0,
		AvailableIPv4: ptrI64(254), AvailableIPv6: ptrI64(0),
	}, got["v4-only"])
	assert.Equal(t, purelbv2.ServiceGroupStatus{
		Announce: "Local", IPAM: "Cluster",
		Addresses:     []string{"fc00::/120"},
		AllocatedIPv4: 0, AllocatedIPv6: 0,
		AvailableIPv4: ptrI64(0), AvailableIPv6: ptrI64(256),
	}, got["v6-only"])
	assert.Equal(t, purelbv2.ServiceGroupStatus{
		Announce: "Remote", IPAM: "Cluster",
		Addresses:     []string{"10.0.0.0/24", "fc00:1::/120"},
		AllocatedIPv4: 0, AllocatedIPv6: 0,
		AvailableIPv4: ptrI64(254), AvailableIPv6: ptrI64(256),
	}, got["dual"])

	// A second sweep with unchanged pools must not hit the API at all.
	require.NoError(t, alloc.PublishAllSGStatus(context.Background()))
	assert.Equal(t, 3, len(writer.updates), "unchanged sweep should write nothing")
}

// TestPublishAllSGStatus_BeforeSynced is the regression test for the
// startup ordering trap: a publish triggered by a config change can run
// before the work queue has processed any Service, and SetBalancer
// refuses to allocate until the controller is marked synced. Without
// populateFromExisting the sweep would report every pool empty and cache
// that as authoritative.
func TestPublishAllSGStatus_BeforeSynced(t *testing.T) {
	alloc := New(allocatorTestLogger)
	writer := &fakeStatusWriter{}
	alloc.SetServiceGroupStatusWriter(writer)

	pool, err := NewLocalPool("default", allocatorTestLogger,
		&purelbv2.AddressPool{Pool: "192.168.1.1-192.168.1.10", Subnet: "192.168.1.0/24", Aggregation: "default"},
		&purelbv2.AddressPool{Pool: "fc00::1-fc00::10", Subnet: "fc00::/120", Aggregation: "default"},
		nil, nil, purelbv2.PoolTypeLocal, false, false, false)
	require.NoError(t, err)

	// Two dual-stack Services already carry allocated addresses, exactly
	// as they would in the informer cache after an allocator restart.
	// Note SetBalancer has NOT run for them (controller not synced).
	alloc.SetListServices(func() []v1.Service {
		return []v1.Service{
			existingSvc("ns1", "svc1", "192.168.1.1", "fc00::1"),
			existingSvc("ns2", "svc2", "192.168.1.2", "fc00::2"),
		}
	})

	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{"default": &pool},
		sgByName: map[string]*purelbv2.ServiceGroup{"default": sgFor("default")},
	})

	require.NoError(t, alloc.PublishAllSGStatus(context.Background()))

	got := statusByName(writer)["default"]
	assert.Equal(t, int64(2), got.AllocatedIPv4, "must count IPs of pre-existing Services, not report an empty pool")
	assert.Equal(t, int64(2), got.AllocatedIPv6, "must count pre-existing IPv6 allocations too")
	assert.Equal(t, int64(8), *got.AvailableIPv4, "10-address v4 range less 2 allocated")
	// fc00::1-fc00::10 is hex: 16 addresses, less the 2 allocated.
	assert.Equal(t, int64(14), *got.AvailableIPv6)
}

// existingSvc builds a Service that looks like one PureLB already
// allocated for: branded, with LoadBalancer ingress addresses.
func existingSvc(ns, name string, ips ...string) v1.Service {
	svc := v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   ns,
			Name:        name,
			Annotations: map[string]string{purelbv2.BrandAnnotation: purelbv2.Brand},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	for _, ip := range ips {
		svc.Status.LoadBalancer.Ingress = append(svc.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{IP: ip})
	}
	return svc
}

// TestPublishAllSGStatus_SidecarRefreshOnlyWhenCold guards the hot path:
// a sweep runs on every config change and every Service deletion, so it
// must not fire a blocking gRPC per external-IPAM pool each time. Only a
// cold cache (restart, fresh config) justifies the RPC.
func TestPublishAllSGStatus_SidecarRefreshOnlyWhenCold(t *testing.T) {
	fake := &fakeIPAM{statsFunc: func(*ipamv1.StatsRequest) (*ipamv1.StatsResponse, error) {
		return &ipamv1.StatsResponse{
			InUseV4: 1, InUseV6: 2, SizeV4: 10, SizeV6: 20,
			HasKnownCapacity: true,
			DisplayAddresses: []string{"10.1.0.0/24", "fc00:2::/120"},
		}, nil
	}}
	conn := startFakeIPAM(t, fake)

	alloc := New(allocatorTestLogger)
	alloc.SetServiceGroupStatusWriter(&fakeStatusWriter{})

	pool := NewSidecarPool("ext", allocatorTestLogger,
		purelbv2.ServiceGroupExternalSpec{Provider: "test", Announce: "local"}, conn)
	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{"ext": pool},
		sgByName: map[string]*purelbv2.ServiceGroup{"ext": sgFor("ext")},
	})

	// Cold cache: one RPC, and the status reflects what the sidecar said.
	require.NoError(t, alloc.PublishAllSGStatus(context.Background()))
	assert.Equal(t, 1, fake.statsCalls, "cold cache should be filled by exactly one Stats RPC")

	// Warm cache: repeated sweeps must be free.
	require.NoError(t, alloc.PublishAllSGStatus(context.Background()))
	require.NoError(t, alloc.PublishAllSGStatus(context.Background()))
	assert.Equal(t, 1, fake.statsCalls, "warm cache must not fire further Stats RPCs")
}

// TestPublishAllSGStatus_ErrorsAreCollectedNotFatal: one broken
// ServiceGroup must not stop the others from publishing, and the failed
// one must stay uncached so the next sweep retries it.
func TestPublishAllSGStatus_ErrorsAreCollectedNotFatal(t *testing.T) {
	alloc := New(allocatorTestLogger)
	writer := &fakeStatusWriter{
		errForSG: map[string]error{
			"broken": apierrors.NewForbidden(
				schema.GroupResource{Group: "purelb.io", Resource: "servicegroups"}, "broken", nil),
		},
	}
	alloc.SetServiceGroupStatusWriter(writer)

	mk := func(name string) *fakeStatusPool {
		return &fakeStatusPool{
			name: name, poolType: "local", ipamSource: "Cluster",
			displayAddresses: []string{"192.168.1.0/24"},
			sizeV4:           254, hasKnownCapacity: true,
		}
	}
	alloc.state.Store(&allocatorState{
		pools: map[string]Pool{"ok1": mk("ok1"), "broken": mk("broken"), "ok2": mk("ok2")},
		sgByName: map[string]*purelbv2.ServiceGroup{
			"ok1": sgFor("ok1"), "broken": sgFor("broken"), "ok2": sgFor("ok2"),
		},
	})

	err := alloc.PublishAllSGStatus(context.Background())
	require.Error(t, err, "the aggregate error must surface the failure")
	assert.Contains(t, err.Error(), "broken")
	assert.Equal(t, 3, len(writer.updates), "a failing pool must not abort the sweep")

	// The two healthy pools are cached; only the broken one is retried.
	writer.updates = nil
	assert.Error(t, alloc.PublishAllSGStatus(context.Background()))
	assert.Equal(t, 1, len(writer.updates), "only the failed pool should be retried")
	assert.Equal(t, "broken", writer.updates[0].Name)
}

// TestPublishAllSGStatus_NoClient: the allocator must run happily with
// no status writer wired (unit tests, and any consumer that owns no
// pools).
func TestPublishAllSGStatus_NoClient(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{"p": &fakeStatusPool{name: "p", poolType: "local"}},
		sgByName: map[string]*purelbv2.ServiceGroup{"p": sgFor("p")},
	})
	assert.NoError(t, alloc.PublishAllSGStatus(context.Background()))
}

// TestPublishAllSGStatus_PoolWithoutServiceGroup: a pool whose
// ServiceGroup is missing from the snapshot is skipped, not panicked on.
func TestPublishAllSGStatus_PoolWithoutServiceGroup(t *testing.T) {
	alloc := New(allocatorTestLogger)
	writer := &fakeStatusWriter{}
	alloc.SetServiceGroupStatusWriter(writer)
	alloc.state.Store(&allocatorState{
		pools:    map[string]Pool{"orphan": &fakeStatusPool{name: "orphan", poolType: "local"}},
		sgByName: map[string]*purelbv2.ServiceGroup{},
	})
	assert.NoError(t, alloc.PublishAllSGStatus(context.Background()))
	assert.Empty(t, writer.updates)
}

// TestIncrementalMultiPoolIgnoresTamperedAnnotation: purelb.io/allocated-from
// lives on the Service, so its owner can point it at any pool in the cluster.
// The pool must be resolved from the addresses the Service actually holds.
func TestIncrementalMultiPoolIgnoresTamperedAnnotation(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})
	alloc.SetActiveSubnets(mockActiveSubnets([]string{"192.168.1.0/24", "192.168.2.0/24"}), "purelb")

	groups := []*purelbv2.ServiceGroup{
		{
			ObjectMeta: metav1.ObjectMeta{Name: defaultPoolName},
			Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
				V4Pools: []purelbv2.AddressPool{{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"}},
			}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "victim"},
			Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
				MultiPool: true,
				V4Pools: []purelbv2.AddressPool{
					{Pool: "192.168.2.0/31", Subnet: "192.168.2.0/24"},
					{Pool: "192.168.3.0/31", Subnet: "192.168.3.0/24"},
				},
			}},
		},
	}
	require.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()
	pools := st.pools

	// A Service legitimately holding an address from "default", with the
	// annotation tampered to name the victim pool.
	svc := service("tenant", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	require.NoError(t, alloc.Allocate(st, &svc))
	require.Equal(t, 1, len(svc.Status.LoadBalancer.Ingress))
	svc.Annotations[purelbv2.PoolAnnotation] = "victim"

	added, err := alloc.IncrementalMultiPool(st, &svc)
	assert.NoError(t, err, "resolving by containment lands on the pool actually held, which is a no-op")
	assert.False(t, added)
	assert.Equal(t, 1, len(svc.Status.LoadBalancer.Ingress), "must not gain victim addresses")
	assert.Equal(t, "192.168.1.0", svc.Status.LoadBalancer.Ingress[0].IP,
		"the address held must be unchanged")
	assert.Equal(t, defaultPoolName, svc.Annotations[purelbv2.PoolAnnotation],
		"the tampered annotation must be corrected to the pool actually held")
	assert.Equal(t, 0, pools["victim"].InUse(), "the victim pool must be untouched")
}

// TestAllocateFromPoolRollsBackPartialDualStack: AssignNext commits each
// family as it goes and returns on the first failure. Without a rollback the
// committed family stays in .status, gets persisted and announced, but is
// never branded -- so populateFromExisting skips it and it is re-allocatable
// after a restart. Family ORDER matters: [IPv4, IPv6] against a v4-only pool
// is the leaking direction; the reverse aborts before committing anything.
func TestAllocateFromPoolRollsBackPartialDualStack(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})

	groups := []*purelbv2.ServiceGroup{{
		ObjectMeta: metav1.ObjectMeta{Name: defaultPoolName},
		Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
			V4Pools: []purelbv2.AddressPool{{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"}},
		}},
	}}
	require.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()
	pools := st.pools
	pool := pools[defaultPoolName]

	svc := service("dual", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}

	err := alloc.Allocate(st, &svc)
	assert.Error(t, err, "v6 is unavailable in a v4-only pool")
	assert.Empty(t, svc.Status.LoadBalancer.Ingress,
		"the v4 committed before the v6 failed must be rolled back, not left announced and unbranded")
	assert.Equal(t, 0, pool.InUse(), "the rolled-back address must be free for reuse")
}

// TestAllocateFromPoolRollbackKeepsPreExisting: the rollback must undo only
// what this call added. A SingleStack->DualStack transition enters with an
// address already held, and that address must survive a failed top-up.
func TestAllocateFromPoolRollbackKeepsPreExisting(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetClient(&testK8S{t: t})

	groups := []*purelbv2.ServiceGroup{{
		ObjectMeta: metav1.ObjectMeta{Name: defaultPoolName},
		Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
			V4Pools: []purelbv2.AddressPool{{Pool: "192.168.1.0/31", Subnet: "192.168.1.0/24"}},
		}},
	}}
	require.NoError(t, alloc.SetPools(groups))
	st := alloc.Snapshot()
	pools := st.pools
	pool := pools[defaultPoolName]

	// Allocate v4 only, successfully.
	svc := service("grow", ports("tcp/80"), "")
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}
	require.NoError(t, alloc.Allocate(st, &svc))
	require.Equal(t, 1, len(svc.Status.LoadBalancer.Ingress))
	held := svc.Status.LoadBalancer.Ingress[0].IP

	// Now ask for dual-stack from the same v4-only pool.
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}
	err := alloc.Allocate(st, &svc)
	assert.Error(t, err)
	require.Equal(t, 1, len(svc.Status.LoadBalancer.Ingress), "pre-existing address must survive")
	assert.Equal(t, held, svc.Status.LoadBalancer.Ingress[0].IP)
	assert.Equal(t, 1, pool.InUse(), "pre-existing address must stay registered")
}

// capturingK8S records Warning event messages so a test can assert on their
// exact text, which testK8S only logs.
type capturingK8S struct{ warnings []string }

func (c *capturingK8S) Infof(_ runtime.Object, _, _ string, _ ...interface{}) {}
func (c *capturingK8S) Errorf(_ runtime.Object, _, msg string, args ...interface{}) {
	c.warnings = append(c.warnings, fmt.Sprintf(msg, args...))
}
func (c *capturingK8S) ForceSync() {}

// TestParseGroupsOverlapMessageIsStable: when a ServiceGroup overlaps more
// than one already-accepted pool, the rejection message must always name the
// same partner. parseGroups used to walk the pools map to find it, so with
// Go's randomised map iteration the text changed between reconciles -- the
// event recorder could not aggregate it and a fresh Event appeared on every
// resync, forever.
func TestParseGroupsOverlapMessageIsStable(t *testing.T) {
	groups := []*purelbv2.ServiceGroup{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "aaa"},
			Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
				V4Pools: []purelbv2.AddressPool{{Pool: "192.168.1.0-192.168.1.10", Subnet: "192.168.0.0/16"}},
			}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "bbb"},
			Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
				V4Pools: []purelbv2.AddressPool{{Pool: "192.168.2.0-192.168.2.10", Subnet: "192.168.0.0/16"}},
			}},
		},
		{
			// Overlaps BOTH aaa and bbb, so there are two candidate partners
			// and the map walk had something to be non-deterministic about.
			ObjectMeta: metav1.ObjectMeta{Name: "ccc"},
			Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
				V4Pools: []purelbv2.AddressPool{{Pool: "192.168.1.0-192.168.2.10", Subnet: "192.168.0.0/16"}},
			}},
		},
	}

	var seen []string
	for i := 0; i < 20; i++ {
		client := &capturingK8S{}
		alloc := New(allocatorTestLogger)
		alloc.SetClient(client)
		require.NoError(t, alloc.SetPools(groups))
		require.Len(t, client.warnings, 1, "exactly one group should be rejected")
		seen = append(seen, client.warnings[0])
	}
	for i, msg := range seen {
		assert.Equal(t, seen[0], msg, "overlap message differed on run %d", i)
	}
	assert.Contains(t, seen[0], `"aaa"`, "should name the lowest-sorting partner, not a random one")
}

// ---------------------------------------------------------------------
// Release path: poolFor / poolHoldingAll / ReleaseIPs
//
// Commit 3b1883ec added a namedPool fallback to BOTH Unassign and
// ReleaseIPs so an external pool -- whose Contains() is hardcoded false --
// can still be reached. Only Unassign's copy was covered
// (TestUnassignTargetsNamedExternalPool). These cover the ReleaseIPs half,
// which is the one that runs on a dual-stack -> single-stack transition.
// ---------------------------------------------------------------------

// releaseSvc builds a Service and puts ip into pool, returning the
// namespacedName key that ReleaseIP expects.
func releaseSvc(t *testing.T, pool Pool, name string, ips ...net.IP) string {
	t.Helper()
	svc := &v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
	for _, ip := range ips {
		require.NoError(t, pool.Assign(context.Background(), ip, svc))
	}
	return namespacedName(svc)
}

func TestPoolFor(t *testing.T) {
	v4 := mustLocalPool(t, "v4pool", "192.168.1.0/24")
	v6 := mustLocalPool(t, "v6pool", "2001:db8::/120")
	pools := map[string]Pool{"v4pool": v4, "v6pool": v6}

	assert.Equal(t, "v4pool", poolFor(pools, net.ParseIP("192.168.1.5")).String())
	assert.Equal(t, "v6pool", poolFor(pools, net.ParseIP("2001:db8::5")).String())
	assert.Nil(t, poolFor(pools, net.ParseIP("10.0.0.1")), "address in no pool")
	assert.Nil(t, poolFor(pools, net.ParseIP("2001:dead::1")), "v6 address in no pool")
	assert.Nil(t, poolFor(map[string]Pool{}, net.ParseIP("192.168.1.5")), "empty pool map")
}

// TestPoolHoldingAll pins the error strings as well as the happy path:
// IncrementalMultiPool surfaces them to operators, and the "spans more
// than one pool" case is the guard that stops a tampered
// purelb.io/allocated-from from drawing on a neighbour's pool.
func TestPoolHoldingAll(t *testing.T) {
	v4 := mustLocalPool(t, "v4pool", "192.168.1.0/24")
	v6 := mustLocalPool(t, "v6pool", "2001:db8::/120")
	other := mustLocalPool(t, "otherpool", "10.10.0.0/24")
	pools := map[string]Pool{"v4pool": v4, "v6pool": v6, "otherpool": other}

	svcWith := func(ips ...string) *v1.Service {
		svc := &v1.Service{}
		for _, ip := range ips {
			svc.Status.LoadBalancer.Ingress = append(
				svc.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{IP: ip})
		}
		return svc
	}

	t.Run("single address", func(t *testing.T) {
		p, err := poolHoldingAll(pools, svcWith("192.168.1.5"))
		require.NoError(t, err)
		assert.Equal(t, "v4pool", p.String())
	})

	t.Run("two addresses in the same pool", func(t *testing.T) {
		p, err := poolHoldingAll(pools, svcWith("192.168.1.5", "192.168.1.6"))
		require.NoError(t, err)
		assert.Equal(t, "v4pool", p.String())
	})

	t.Run("unparseable ingress", func(t *testing.T) {
		_, err := poolHoldingAll(pools, svcWith("not-an-ip"))
		assert.ErrorContains(t, err, `unparseable ingress address "not-an-ip"`)
	})

	t.Run("address in no pool", func(t *testing.T) {
		_, err := poolHoldingAll(pools, svcWith("172.16.0.1"))
		assert.ErrorContains(t, err, "address 172.16.0.1 does not belong to any pool")
	})

	t.Run("addresses span two pools", func(t *testing.T) {
		_, err := poolHoldingAll(pools, svcWith("192.168.1.5", "10.10.0.5"))
		require.Error(t, err)
		assert.ErrorContains(t, err, "addresses span more than one pool")
		// Both pools must be named -- the operator needs to know which.
		assert.ErrorContains(t, err, "v4pool")
		assert.ErrorContains(t, err, "otherpool")
	})

	t.Run("dual-stack spans v4 and v6 pools", func(t *testing.T) {
		// A dual-stack Service drawing from separate v4 and v6
		// ServiceGroups is NOT a single holding pool.
		_, err := poolHoldingAll(pools, svcWith("192.168.1.5", "2001:db8::5"))
		assert.ErrorContains(t, err, "addresses span more than one pool")
	})

	t.Run("no ingress at all", func(t *testing.T) {
		_, err := poolHoldingAll(pools, svcWith())
		assert.ErrorContains(t, err, "service has no ingress addresses")
	})
}

func TestReleaseIPs(t *testing.T) {
	alloc := New(allocatorTestLogger)
	v4 := mustLocalPool(t, "v4pool", "192.168.1.0/24")
	v6 := mustLocalPool(t, "v6pool", "2001:db8::/120")
	pools := map[string]Pool{"v4pool": v4, "v6pool": v6}

	ip4, ip6 := net.ParseIP("192.168.1.5"), net.ParseIP("2001:db8::5")
	svc := releaseSvc(t, v4, "svc1", ip4)
	require.NoError(t, v6.Assign(context.Background(),
		ip6, &v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "svc1"}}))
	require.Equal(t, 1, v4.InUse())
	require.Equal(t, 1, v6.InUse())

	// Each address is released from the pool that actually contains it,
	// not from whichever pool happens to be iterated first.
	require.NoError(t, alloc.ReleaseIPs(pools, svc, []string{ip4.String(), ip6.String()}, ""))
	assert.Equal(t, 0, v4.InUse(), "v4 released")
	assert.Equal(t, 0, v6.InUse(), "v6 released")
}

func TestReleaseIPsSkipsUnresolvable(t *testing.T) {
	alloc := New(allocatorTestLogger)
	v4 := mustLocalPool(t, "v4pool", "192.168.1.0/24")
	pools := map[string]Pool{"v4pool": v4}
	svc := releaseSvc(t, v4, "svc1", net.ParseIP("192.168.1.5"))

	// An unparseable string and an address in no pool are both skipped
	// without error, and neither disturbs the address that IS held.
	require.NoError(t, alloc.ReleaseIPs(pools, svc, []string{"not-an-ip", "172.16.0.1"}, ""))
	assert.Equal(t, 1, v4.InUse(), "the held address is untouched")
}

// TestReleaseIPsFallsBackToNamedExternalPool covers the 3b1883ec fallback:
// SidecarPool.Contains is hardcoded false, so poolFor can never resolve an
// external address. Without the fallback the release is silently dropped
// and the address leaks in an IPAM system PureLB does not own.
func TestReleaseIPsFallsBackToNamedExternalPool(t *testing.T) {
	alloc := New(allocatorTestLogger)
	var released []string
	ext := newSidecarPoolForTest(t, &fakeIPAM{
		releaseFunc: func(req *ipamv1.ReleaseRequest) (*ipamv1.ReleaseResponse, error) {
			released = append(released, req.GetIp())
			return &ipamv1.ReleaseResponse{}, nil
		},
	})
	pools := map[string]Pool{"ext": ext, "v4pool": mustLocalPool(t, "v4pool", "192.168.1.0/24")}

	require.NoError(t, alloc.ReleaseIPs(pools, "default/svc1", []string{"10.20.30.7"}, "ext"))
	assert.Equal(t, []string{"10.20.30.7"}, released,
		"external release must be issued via the named pool")
}

// TestReleaseIPsIgnoresNamedLocalPool is the other half of the same guard:
// purelb.io/allocated-from lives on the Service and is editable by whoever
// owns it, so the fallback must fire ONLY for external pools. poolFor stays
// authoritative for everything else.
func TestReleaseIPsIgnoresNamedLocalPool(t *testing.T) {
	alloc := New(allocatorTestLogger)
	holder := mustLocalPool(t, "holder", "192.168.1.0/24")
	decoy := mustLocalPool(t, "decoy", "10.10.0.0/24")
	pools := map[string]Pool{"holder": holder, "decoy": decoy}

	ip := net.ParseIP("192.168.1.5")
	svc := releaseSvc(t, holder, "svc1", ip)
	releaseSvc(t, decoy, "victim", net.ParseIP("10.10.0.5"))
	require.Equal(t, 1, decoy.InUse())

	// namedPool points at a local pool that does NOT hold the address.
	require.NoError(t, alloc.ReleaseIPs(pools, svc, []string{ip.String()}, "decoy"))
	assert.Equal(t, 0, holder.InUse(), "released from the pool that held it")
	assert.Equal(t, 1, decoy.InUse(), "the named local pool is untouched")

	// A namedPool that does not exist at all is equally harmless.
	svc2 := releaseSvc(t, holder, "svc2", ip)
	require.NoError(t, alloc.ReleaseIPs(pools, svc2, []string{ip.String()}, "nonexistent"))
	assert.Equal(t, 0, holder.InUse())
}

// TestReleaseIPsCollectsErrors: one pool failing must not abort the rest,
// and the failure must be RETURNED, not merely logged -- for an external
// pool a dropped error is a leaked address.
func TestReleaseIPsCollectsErrors(t *testing.T) {
	alloc := New(allocatorTestLogger)
	ext := newSidecarPoolForTest(t, &fakeIPAM{
		releaseFunc: func(_ *ipamv1.ReleaseRequest) (*ipamv1.ReleaseResponse, error) {
			return nil, fmt.Errorf("sidecar exploded")
		},
	})
	local := mustLocalPool(t, "v4pool", "192.168.1.0/24")
	pools := map[string]Pool{"ext": ext, "v4pool": local}

	ip := net.ParseIP("192.168.1.5")
	svc := releaseSvc(t, local, "svc1", ip)

	// 10.20.30.7 resolves only via the external namedPool and fails there;
	// 192.168.1.5 is local and must still be released.
	err := alloc.ReleaseIPs(pools, svc, []string{"10.20.30.7", ip.String()}, "ext")
	require.Error(t, err)
	assert.ErrorContains(t, err, "10.20.30.7")
	assert.ErrorContains(t, err, "sidecar exploded")
	assert.Equal(t, 0, local.InUse(), "the local release still happened")
}

// TestMultipoolMetrics verifies multipool metrics are incremented correctly.
// address_pool_multipool_allocations_total and _partial_total are wired in
// allocator.go and localpool.go; full multipool scenarios tested via e2e suite.
func TestMultipoolMetrics(t *testing.T) {
	before := ptu.ToFloat64(multipoolAllocations.WithLabelValues("test-pool"))
	multipoolAllocations.WithLabelValues("test-pool").Inc()
	assert.Greater(t, ptu.ToFloat64(multipoolAllocations.WithLabelValues("test-pool")), before,
		"multipool_allocations_total should increment")

	before = ptu.ToFloat64(multipoolPartial.WithLabelValues("test-pool"))
	multipoolPartial.WithLabelValues("test-pool").Inc()
	assert.Greater(t, ptu.ToFloat64(multipoolPartial.WithLabelValues("test-pool")), before,
		"multipool_partial_total should increment")
}

// fakeEgressHook is an egresshook.Allocator whose answers tests set.
type fakeEgressHook struct {
	egresshook.Noop
	notSynced bool
	replay    func(record func(pool, key string, ips []net.IP, reference bool) error)
	holds     map[string]bool // Service keys whose addresses egress releases
	asked     []string        // "pool key" per ReleaseService call
}

func (f *fakeEgressHook) Synced() bool { return !f.notSynced }
func (f *fakeEgressHook) Replay(record func(pool, key string, ips []net.IP, reference bool) error) {
	if f.replay != nil {
		f.replay(record)
	}
}
func (f *fakeEgressHook) ReleaseService(pool, key string, _ net.IP) bool {
	f.asked = append(f.asked, pool+" "+key)
	return !f.holds[key]
}

// After the Services, egress replays its allocations and holds into the
// pools; a held address survives its Service's release.
func TestEgressHookReplay(t *testing.T) {
	alloc := New(allocatorTestLogger)
	pool := mustLocalPool(t, "default", "192.168.1.0/29")
	pools := map[string]Pool{"default": pool}
	alloc.SetListServices(func() []v1.Service {
		return []v1.Service{existingSvc("ns1", "svc1", "192.168.1.1")}
	})
	alloc.egress = &fakeEgressHook{replay: func(record func(string, string, []net.IP, bool) error) {
		assert.NoError(t, record("default", "egress:Egress:ns1:e1", []net.IP{net.ParseIP("192.168.1.1")}, true))
		assert.NoError(t, record("default", "egress:Egress:ns1:e2", []net.IP{net.ParseIP("192.168.1.2")}, false))
		assert.Error(t, record("missing", "egress:Egress:ns1:e3", []net.IP{net.ParseIP("192.168.1.3")}, false))
	}}

	st := &allocatorState{pools: pools}
	alloc.populateFromExisting(st)
	assert.True(t, st.populated.Load())
	assert.Equal(t, 2, pool.InUse())

	require.NoError(t, alloc.Unassign(pools, "ns1/svc1", ""))
	assert.Equal(t, 2, pool.InUse(), "egress still holds the Service's address")
}

// rebuiltPools is an allocator just after a pool rebuild: an IPv4 and an
// IPv6 pool, each a ServiceGroup, nothing replayed into them yet, seven
// existing Services and one egress allocation in each, and the writer its
// status writes go to.
func rebuiltPools(t *testing.T) (*Allocator, *allocatorState, []v1.Service, *fakeStatusWriter) {
	alloc := New(allocatorTestLogger)
	writer := &fakeStatusWriter{}
	alloc.SetServiceGroupStatusWriter(writer)
	var svcs []v1.Service
	for i := 1; i <= 7; i++ {
		v4 := existingSvc("ns1", fmt.Sprintf("v4-%d", i), fmt.Sprintf("192.168.1.%d", i))
		v4.Spec.ClusterIP, v4.Spec.IPFamilies = fmt.Sprintf("10.96.0.%d", i), []v1.IPFamily{v1.IPv4Protocol}
		v6 := existingSvc("ns1", fmt.Sprintf("v6-%d", i), fmt.Sprintf("fc00::%d", i))
		v6.Spec.ClusterIP, v6.Spec.IPFamilies = fmt.Sprintf("fd96::%d", i), []v1.IPFamily{v1.IPv6Protocol}
		svcs = append(svcs, v4, v6)
	}
	alloc.SetListServices(func() []v1.Service { return svcs })
	alloc.egress = &fakeEgressHook{replay: func(record func(string, string, []net.IP, bool) error) {
		assert.NoError(t, record("v4", "egress:Egress:ns1:e1", []net.IP{net.ParseIP("192.168.1.20")}, false))
		assert.NoError(t, record("v6", "egress:Egress:ns1:e1", []net.IP{net.ParseIP("fc00::20")}, false))
	}}
	st := &allocatorState{
		pools:    map[string]Pool{"v4": mustLocalPool(t, "v4", "192.168.1.0/27"), "v6": mustLocalPool(t, "v6", "fc00::/120")},
		sgByName: map[string]*purelbv2.ServiceGroup{"v4": sgFor("v4"), "v6": sgFor("v6")},
	}
	alloc.state.Store(st)
	return alloc, st, svcs, writer
}

// A pool rebuild's replay writes each ServiceGroup's status once, with
// every replayed Service and egress address counted, not once per
// Service: both families.
func TestPopulateWritesStatusOncePerPool(t *testing.T) {
	alloc, st, _, writer := rebuiltPools(t)
	alloc.populateFromExisting(st)
	require.True(t, st.populated.Load())
	assert.Len(t, writer.updates, 2, "one status write per ServiceGroup")
	got := statusByName(writer)
	assert.EqualValues(t, 8, got["v4"].AllocatedIPv4)
	assert.EqualValues(t, 8, got["v6"].AllocatedIPv6)
}

// After a pool rebuild, the work queue's pass over existing Services
// replays them all at the first, so each ServiceGroup's status is written
// once, not counted up one Service at a time: both families.
func TestSetBalancerAfterRebuildWritesStatusOnce(t *testing.T) {
	alloc, st, svcs, writer := rebuiltPools(t)
	c := &controller{logger: allocatorTestLogger, ips: alloc, client: &testK8S{t: t}, synced: true}
	c.isDefault.Store(true)
	for i := range svcs {
		svc := svcs[i].DeepCopy()
		assert.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(svc, nil), svc.Name)
	}
	assert.Len(t, writer.updates, 2, "one status write per ServiceGroup")
	assert.True(t, st.populated.Load())
	got := statusByName(writer)
	assert.EqualValues(t, 8, got["v4"].AllocatedIPv4)
	assert.EqualValues(t, 8, got["v6"].AllocatedIPv6)
}

// Until egress has synced the allocator neither populates its pools nor
// allocates.
func TestEgressHookNotSynced(t *testing.T) {
	alloc := New(allocatorTestLogger)
	alloc.SetListServices(func() []v1.Service { return nil })
	hook := &fakeEgressHook{notSynced: true}
	alloc.egress = hook

	st := &allocatorState{pools: map[string]Pool{}}
	alloc.populateFromExisting(st)
	assert.False(t, st.populated.Load())
	c := &controller{logger: allocatorTestLogger, ips: alloc, client: &testK8S{t: t}, synced: true}
	svc := service("svc", ports("tcp/80"), "")
	assert.Equal(t, k8s.SyncStateError, c.SetBalancer(&svc, nil))

	hook.notSynced = false
	alloc.populateFromExisting(st)
	assert.True(t, st.populated.Load())
}

// The allocator skips releasing an address that egress says it holds.
func TestEgressHookReleaseService(t *testing.T) {
	ctx := context.Background()
	alloc := New(allocatorTestLogger)
	pool := mustLocalPool(t, "default", "192.168.1.0/29")
	pools := map[string]Pool{"default": pool}
	svc := service("svc", ports("tcp/80"), "")
	require.NoError(t, pool.AssignNext(ctx, &svc))
	hook := &fakeEgressHook{holds: map[string]bool{"unit/svc": true}}
	alloc.egress = hook

	require.NoError(t, alloc.Unassign(pools, "unit/svc", ""))
	require.NoError(t, alloc.ReleaseIPs(pools, "unit/svc", []string{svc.Status.LoadBalancer.Ingress[0].IP}, ""))
	assert.Equal(t, 1, pool.InUse())
	assert.Equal(t, []string{"default unit/svc", "default unit/svc"}, hook.asked)

	hook.holds = nil
	require.NoError(t, alloc.Unassign(pools, "unit/svc", ""))
	assert.Equal(t, 0, pool.InUse())
}
