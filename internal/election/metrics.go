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

package election

import (
	"github.com/prometheus/client_golang/prometheus"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

const subsystem = "election"

var (
	// leaseHealthy is 1 if this node's lease is healthy and being renewed,
	// 0 if renewals are failing or the node is shutting down.
	leaseHealthy = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "lease_healthy",
		Help:      "1 if this node's lease is healthy, 0 otherwise",
	})

	// leaseRenewals counts successful lease renewals.
	leaseRenewals = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "lease_renewals_total",
		Help:      "Total number of successful lease renewals",
	})

	// leaseRenewalFailures counts failed lease renewal attempts.
	leaseRenewalFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "lease_renewal_failures_total",
		Help:      "Total number of failed lease renewal attempts",
	})

	// winnerChanges counts handovers of an election key to this node. Only
	// the new winner records, so a cluster-wide sum counts each handover
	// once. Series are removed when the key is released (ForgetKey).
	// A Redacted group's egress addresses record none.
	winnerChanges = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "winner_changes_total",
		Help:      "Handovers of an address (ip) to this node",
	}, []string{"ip"})

	// memberCount tracks the current number of active members in the election.
	memberCount = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "member_count",
		Help:      "Current number of active members in the election",
	})

	// subnetCount tracks the number of unique subnets tracked across all members.
	subnetCount = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "subnet_count",
		Help:      "Number of unique subnets tracked across all members",
	})

	// localSubnetCount tracks the number of subnets on this node.
	localSubnetCount = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "local_subnet_count",
		Help:      "Number of subnets on this node",
	})

	// affinityFallbacks counts cases where a service had its
	// NodeAffinityAnnotation set but no preferred candidate was
	// eligible for the election (subnet mismatch, lease loss, etc.),
	// triggering silent fallback to standard hash election. Sustained
	// non-zero rate indicates a misconfiguration (pods on subnet-less
	// nodes, all preferred nodes down, etc.). Counted once each time an
	// address falls back, not on every evaluation, and only on the node
	// that won the fallback election.
	affinityFallbacks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "affinity_fallback_total",
		Help:      "Times an opted-in service's address (ip) fell back to standard hash election because no preferred candidate was eligible, counted on the fallback's winner.",
	}, []string{"ip"})
	// linkChanges counts link state changes that reached this node's
	// Lease after their hold-down: a down link's subnets leaving it, or
	// an up link's coming back.
	// Labels: interface, state ("up" or "down")
	linkChanges = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "link_changes_total",
		Help:      "Link state changes that reached this node's lease after their hold-down",
	}, []string{"interface", "state"})
	// linkTransitions counts every state change of a link the election
	// scans, as the link reports it: before the hold-down, so a flapping
	// link shows here even when none of its flaps reaches the Lease.
	// Labels: interface, state ("up" or "down")
	linkTransitions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "link_transitions_total",
		Help:      "State changes of a link the election uses, as the link reports them, before the hold-down. Many here and few in link_changes_total is a flapping link.",
	}, []string{"interface", "state"})
)

func init() {
	prometheus.MustRegister(leaseHealthy)
	prometheus.MustRegister(leaseRenewals)
	prometheus.MustRegister(leaseRenewalFailures)
	prometheus.MustRegister(winnerChanges)
	prometheus.MustRegister(memberCount)
	prometheus.MustRegister(subnetCount)
	prometheus.MustRegister(localSubnetCount)
	prometheus.MustRegister(affinityFallbacks)
	prometheus.MustRegister(linkChanges)
	prometheus.MustRegister(linkTransitions)
}

// RecordLeaseHealthy sets the lease health metric.
func RecordLeaseHealthy(healthy bool) {
	if healthy {
		leaseHealthy.Set(1)
	} else {
		leaseHealthy.Set(0)
	}
}

// RecordLeaseRenewal increments the successful renewal counter.
func RecordLeaseRenewal() {
	leaseRenewals.Inc()
}

// RecordLeaseRenewalFailure increments the failed renewal counter.
func RecordLeaseRenewalFailure() {
	leaseRenewalFailures.Inc()
}

// RecordWinnerChange increments the winner change counter for a service.
func RecordWinnerChange(key string) {
	winnerChanges.WithLabelValues(key).Inc()
}

// RecordMemberCount sets the current member count.
func RecordMemberCount(count int) {
	memberCount.Set(float64(count))
}

// RecordSubnetCount sets the total subnet count.
func RecordSubnetCount(count int) {
	subnetCount.Set(float64(count))
}

// RecordLocalSubnetCount sets the local subnet count.
func RecordLocalSubnetCount(count int) {
	localSubnetCount.Set(float64(count))
}

// forgetKeyMetrics removes key's series from the per-key counters.
func forgetKeyMetrics(key string) {
	winnerChanges.DeleteLabelValues(key)
	affinityFallbacks.DeleteLabelValues(key)
}

// RecordAffinityFallback increments the per-service affinity-fallback
// counter. Called by WinnerWithPreference when an opt-in service has
// no preferred candidate eligible (subnet mismatch, lease loss, etc.).
// key is the election key (typically the IP address string passed
// to WinnerWithPreference).
func RecordAffinityFallback(key string) {
	affinityFallbacks.WithLabelValues(key).Inc()
}
