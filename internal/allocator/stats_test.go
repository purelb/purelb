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

package allocator

import (
	"testing"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	ptu "github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"purelb.io/internal/k8s"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// newGroupsController is a controller serving groups.
func newGroupsController(t *testing.T, groups ...*purelbv2.ServiceGroup) *controller {
	t.Helper()
	l := log.NewNopLogger()
	k := &testK8S{t: t}
	a := New(l)
	a.client = k
	c := &controller{logger: l, ips: a, client: k}
	c.isDefault.Store(true)
	require.Equal(t, k8s.SyncStateReprocessAll, c.SetConfig(&purelbv2.Config{DefaultAnnouncer: true, Groups: groups}))
	c.MarkSynced()
	return c
}

func localGroup(name, v4, v6 string) *purelbv2.ServiceGroup {
	return &purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: purelbv2.ServiceGroupSpec{Local: &purelbv2.ServiceGroupLocalSpec{
			V4Pool: &purelbv2.AddressPool{Pool: v4, Subnet: "192.168.7.0/24"},
			V6Pool: &purelbv2.AddressPool{Pool: v6, Subnet: "fd00:7::/64"},
		}},
	}
}

func groupSvc(name, group string, fam v1.IPFamily) *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: name,
			Annotations: map[string]string{purelbv2.DesiredGroupAnnotation: group}},
		Spec: v1.ServiceSpec{Type: "LoadBalancer", ClusterIP: "10.96.0.1", IPFamilies: []v1.IPFamily{fam}},
	}
}

// series returns every series of v, as label maps with their values.
func series(t *testing.T, v prometheus.Collector) []map[string]string {
	t.Helper()
	ch := make(chan prometheus.Metric, 1000)
	v.Collect(ch)
	close(ch)
	var out []map[string]string
	for m := range ch {
		var d dto.Metric
		require.NoError(t, m.Write(&d))
		l := map[string]string{}
		for _, p := range d.Label {
			l[p.GetName()] = p.GetValue()
		}
		out = append(out, l)
	}
	return out
}

func rejectedTotal(t *testing.T) (sum float64) {
	t.Helper()
	ch := make(chan prometheus.Metric, 1000)
	allocationRejected.Collect(ch)
	close(ch)
	for m := range ch {
		var d dto.Metric
		require.NoError(t, m.Write(&d))
		sum += d.Counter.GetValue()
	}
	return
}

// A full IPv4 range shows as full even when the pool's IPv6 range has room,
// and the rejection that follows is counted once, as exhausted.
func TestPoolStatsPerFamily(t *testing.T) {
	c := newGroupsController(t, localGroup("fam", "192.168.7.10/31", "fd00:7::10/126"))

	for _, n := range []string{"a", "b"} {
		svc := groupSvc(n, "fam", v1.IPv4Protocol)
		require.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(svc, nil))
		require.Len(t, svc.Status.LoadBalancer.Ingress, 1)
	}
	assert.Equal(t, 2.0, ptu.ToFloat64(poolCapacity.WithLabelValues("fam", "ipv4")))
	assert.Equal(t, 2.0, ptu.ToFloat64(poolActive.WithLabelValues("fam", "ipv4")))
	assert.Equal(t, 4.0, ptu.ToFloat64(poolCapacity.WithLabelValues("fam", "ipv6")))
	assert.Equal(t, 0.0, ptu.ToFloat64(poolActive.WithLabelValues("fam", "ipv6")))

	before, exhausted := rejectedTotal(t), ptu.ToFloat64(allocationRejected.WithLabelValues("fam", "exhausted"))
	svc := groupSvc("c", "fam", v1.IPv4Protocol)
	c.SetBalancer(svc, nil)
	require.Empty(t, svc.Status.LoadBalancer.Ingress)
	assert.Equal(t, exhausted+1, ptu.ToFloat64(allocationRejected.WithLabelValues("fam", "exhausted")))
	assert.Equal(t, before+1, rejectedTotal(t), "one rejection, counted once")

	// The pool's series go with the pool.
	require.NoError(t, c.ips.SetPools([]*purelbv2.ServiceGroup{localGroup("other", "192.168.7.20/31", "fd00:7::20/126")}))
	for _, v := range []prometheus.Collector{poolCapacity, poolActive, allocationRejected} {
		for _, l := range series(t, v) {
			assert.NotEqual(t, "fam", l["pool"], "series of a removed pool: %v", l)
		}
	}
}

// A Service naming a ServiceGroup that doesn't exist is counted under
// <unknown>: the annotation is the Service author's, so it never becomes a
// label value.
func TestRejectedUnknownPool(t *testing.T) {
	c := newGroupsController(t, localGroup("known", "192.168.7.30/31", "fd00:7::30/126"))
	before := ptu.ToFloat64(allocationRejected.WithLabelValues("<unknown>", "unknown_pool"))

	for _, fam := range []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol} {
		svc := groupSvc("u"+string(fam), "made-up-group-"+string(fam), fam)
		c.SetBalancer(svc, nil)
		require.Empty(t, svc.Status.LoadBalancer.Ingress)
	}
	assert.Equal(t, before+2, ptu.ToFloat64(allocationRejected.WithLabelValues("<unknown>", "unknown_pool")))
	for _, l := range series(t, allocationRejected) {
		assert.NotContains(t, l["pool"], "made-up-group", "the annotation became a label value")
	}
	// A known pool's counters exist before its first rejection.
	assert.Contains(t, series(t, allocationRejected), map[string]string{"pool": "known", "reason": "exhausted"})
}

// address_info has a series per address a Service has from PureLB, both
// families, from the Service as the informer has it, and none once the
// Service goes. An address no pool has is <unknown>; a Service PureLB
// didn't allocate has none.
func TestAddressInfo(t *testing.T) {
	c := newGroupsController(t, localGroup("info", "192.168.7.30/31", "fd00:7::30/127"))
	infoOf := func(svc string) []map[string]string {
		var got []map[string]string
		for _, l := range series(t, addressInfo) {
			if l["service"] == svc {
				got = append(got, l)
			}
		}
		return got
	}
	for _, tc := range []struct {
		name string
		fam  v1.IPFamily
		ip   string
	}{{"info4", v1.IPv4Protocol, "192.168.7.30"}, {"info6", v1.IPv6Protocol, "fd00:7::30"}} {
		svc := groupSvc(tc.name, "info", tc.fam)
		require.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(svc, nil))
		assert.Empty(t, infoOf("test/"+tc.name), "not until the informer has the address")
		require.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(svc, nil)) // the update comes back
		assert.Equal(t, []map[string]string{{"ip": tc.ip, "service": "test/" + tc.name, "pool": "info", "pool_type": "local"}},
			infoOf("test/"+tc.name))
		require.Equal(t, k8s.SyncStateReprocessAll, c.DeleteBalancer("test/"+tc.name, "info"))
		assert.Empty(t, infoOf("test/"+tc.name), "gone with the Service")
	}

	stray := groupSvc("stray", "info", v1.IPv4Protocol)
	stray.Annotations[purelbv2.BrandAnnotation] = purelbv2.Brand
	stray.Annotations[purelbv2.PoolTypeAnnotation] = "remote"
	stray.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "198.51.100.40"}}
	c.publishAddresses("test/stray", stray)
	assert.Equal(t, []map[string]string{{"ip": "198.51.100.40", "service": "test/stray", "pool": "<unknown>", "pool_type": "remote"}},
		infoOf("test/stray"))
	delete(stray.Annotations, purelbv2.BrandAnnotation)
	c.publishAddresses("test/stray", stray)
	assert.Empty(t, infoOf("test/stray"), "not PureLB's")
}
