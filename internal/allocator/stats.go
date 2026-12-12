// Copyright 2017 Google Inc.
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

package allocator

import (
	purelbv2 "purelb.io/pkg/apis/purelb/v2"

	"github.com/prometheus/client_golang/prometheus"
)

const subsystem = "address_pool"

var (
	labelNames = []string{"pool"}

	// poolCapacity and poolActive are per family: summed, a dual-stack
	// pool's large IPv6 ranges hid a full IPv4 range.
	poolCapacity = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "size",
		Help:      "Number of addresses of a family (ipv4, ipv6) in the pool",
	}, []string{"pool", "family"})

	poolActive = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "addresses_in_use",
		Help:      "Number of addresses of a family (ipv4, ipv6) allocated from the pool",
	}, []string{"pool", "family"})

	// serviceGroupsOutOfScope reports ServiceGroups that exist but are
	// ignored because they live outside the install namespace. Labelled by
	// name and type as well as namespace: without the name an alert says a
	// namespace has one but not which, and without the type you cannot tell
	// "pool unavailable" from "addresses actively withdrawn", which is the
	// difference between a local and a remote group.
	serviceGroupsOutOfScope = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: "servicegroups",
		Name:      "out_of_scope",
		Help:      "ServiceGroups ignored because they are not in the PureLB install namespace",
	}, []string{"namespace", "name", "type"})

	allocationRejected = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "allocation_rejected_total",
		Help:      "Number of allocation requests rejected, by pool and reason",
	}, []string{"pool", "reason"})

	// poolRejections are the reasons a pool rejects an allocation itself;
	// selectRejections those of choosing a pool for a Service.
	poolRejections   = []string{"exhausted", "port_conflict", "sharing_key_conflict", "multipool_refused"}
	selectRejections = []string{"namespace_denied", "ambiguous_namespace_default", "no_usable_pool", "other"}

	multipoolAllocations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "multipool_allocations_total",
		Help:      "Total multi-pool allocations performed",
	}, labelNames)

	multipoolPartial = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "multipool_partial_total",
		Help:      "Multi-pool allocations where some ranges were exhausted or had no active nodes",
	}, labelNames)

	balancePoolsAllocations = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "balance_pools_allocations_total",
		Help:      "Total balancePools allocations performed",
	}, labelNames)

	// sgStatusWritesTotal tracks ServiceGroup .status subresource write
	// outcomes. Defends against the v0.16.4-class silent-RBAC-failure
	// pattern: if servicegroups/status RBAC isn't granted, the
	// "forbidden" series will tick non-zero and operators can alert on
	// it via `rate(sg_status_writes_total{outcome!="success"}[5m]) > 0`.
	sgStatusWritesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: "allocator",
		Name:      "sg_status_writes_total",
		Help:      "ServiceGroup status subresource write outcomes (success|conflict|forbidden|other).",
	}, []string{"outcome"})

	// sidecarRPCTotal counts external-IPAM sidecar RPCs by socket,
	// method, and gRPC status code. The connectivity signal for sidecar
	// pools: alert on `code!="OK"` rate (no separate connected gauge).
	sidecarRPCTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: "allocator",
		Name:      "sidecar_rpc_total",
		Help:      "External-IPAM sidecar RPCs by socket, method, and gRPC status code.",
	}, []string{"socket", "method", "code"})

	// sidecarRPCDuration is the latency histogram for sidecar RPCs.
	sidecarRPCDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: "allocator",
		Name:      "sidecar_rpc_duration_seconds",
		Help:      "External-IPAM sidecar RPC latency by socket and method.",
	}, []string{"socket", "method"})

	// addressInfo is 1 for each address a Service has from PureLB, so an
	// alert can join it with the node agents' announced and see an
	// address announced twice, or by no node.
	addressInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: "allocator",
		Name:      "address_info",
		Help:      "1 for each address (ip) a Service (service) has from PureLB, with its pool and pool_type (local, remote). pool is <unknown> when no configured pool has the address.",
	}, []string{"ip", "service", "pool", "pool_type"})
)

func init() {
	prometheus.MustRegister(poolCapacity)
	prometheus.MustRegister(poolActive)
	prometheus.MustRegister(serviceGroupsOutOfScope)
	prometheus.MustRegister(allocationRejected)
	prometheus.MustRegister(multipoolAllocations)
	prometheus.MustRegister(multipoolPartial)
	prometheus.MustRegister(balancePoolsAllocations)
	prometheus.MustRegister(sgStatusWritesTotal)
	prometheus.MustRegister(sidecarRPCTotal)
	prometheus.MustRegister(sidecarRPCDuration)
	prometheus.MustRegister(addressInfo)
}

// sizes are a pool's address counts per family label.
func sizes(p Pool) map[string]uint64 {
	return map[string]uint64{"ipv4": p.SizeV4(), "ipv6": p.SizeV6()}
}

// setPoolSize publishes p's size per family. A family with no addresses
// gets no series. Size is static, so this is safe from any goroutine.
func setPoolSize(p Pool) {
	for fam, size := range sizes(p) {
		if size == 0 {
			poolCapacity.DeleteLabelValues(p.String(), fam)
			continue
		}
		poolCapacity.WithLabelValues(p.String(), fam).Set(float64(size))
	}
}

// setPoolStats publishes p's size and addresses in use per family. A family
// the pool has no addresses of, and none in use, gets no series. It reads
// the in-use counts, so only the allocation goroutine calls it.
func setPoolStats(p Pool) {
	setPoolSize(p)
	used := map[string]int{"ipv4": p.InUseV4(), "ipv6": p.InUseV6()}
	for fam, size := range sizes(p) {
		if size == 0 && used[fam] == 0 {
			poolActive.DeleteLabelValues(p.String(), fam)
			continue
		}
		poolActive.WithLabelValues(p.String(), fam).Set(float64(used[fam]))
	}
}

// initPoolCounters creates name's rejection counters at 0, so the first
// rejection is an increase that rate() and the dashboards can see.
func initPoolCounters(name string) {
	for _, r := range append(poolRejections, selectRejections...) {
		allocationRejected.WithLabelValues(name, r)
	}
}

// forgetPool removes every series of a pool that no longer exists.
func forgetPool(name string) {
	l := prometheus.Labels{"pool": name}
	for _, v := range []interface{ DeletePartialMatch(prometheus.Labels) int }{
		poolCapacity, poolActive, allocationRejected, multipoolAllocations, multipoolPartial, balancePoolsAllocations} {
		v.DeletePartialMatch(l)
	}
}

func init() {
	// Rejections not tied to one pool.
	for _, r := range selectRejections {
		allocationRejected.WithLabelValues("<none>", r)
	}
	allocationRejected.WithLabelValues("<unknown>", "unknown_pool")
	allocationRejected.WithLabelValues("<unknown>", "multipool_pool_mismatch")
}
