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
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"

	"purelb.io/internal/egress"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
	listers "purelb.io/pkg/generated/listers/purelb/v2"
)

// The alerts' inputs (user decision 2026-11-05): counts by reason, so a
// series never names a node or a policy; EgressNodeState and the policies'
// status say which.
var (
	nodeConditionsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "node_conditions_false"),
		"Nodes with an EgressNodeState condition False, by condition and reason.",
		[]string{"condition", "reason"}, nil)
	addressFaultsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "node_address_faults"),
		"Faults nodes report on egress addresses (EgressNodeState status.addressFaults), by reason.",
		[]string{"reason"}, nil)
	policyConditionsDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "policy_conditions_false"),
		"Egress and ClusterEgress policies with a condition False, by condition and reason.",
		[]string{"condition", "reason"}, nil)
	// The dashboards' inputs (user decision 2026-12-11): which policy or
	// node, for the Grafana tables. Alerts stay on the counts above.
	nodeConditionFalseDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "node_condition_false"),
		"An EgressNodeState condition that is False: one series per node and condition.",
		[]string{"node", "condition", "reason"}, nil)
	policyConditionFalseDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "policy_condition_false"),
		"An Egress or ClusterEgress condition that is False: one series per policy and condition.",
		[]string{"egress", "condition", "reason"}, nil)
	// One series per address, whatever the cluster's size: a
	// MultiAnnouncer address lists every node, so the names stay out.
	addressAnnouncersDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "address_announcers"),
		"Announcers of a policy's egress address (status.addresses); announcer names the node when there is exactly one.",
		[]string{"egress", "ip", "family", "pool", "placement", "announcer"}, nil)
	// agentsDownDesc counts nodes egress is programmed on whose agent has
	// stopped renewing its Lease: the node's own metrics are gone with it,
	// so no node-side alert can fire.
	agentsDownDesc = prometheus.NewDesc(
		prometheus.BuildFQName(purelbv2.MetricsNamespace, "egress", "agents_down"),
		"Nodes egress is programmed on (EgressNodeState status.programmed) whose agent's Lease has lapsed.",
		nil, nil)
)

// conditionKey is one series of a conditions gauge.
type conditionKey struct{ condition, reason string }

// statusListers read the objects the gauges count. Set once they're synced;
// listers are safe from the HTTP goroutine.
type statusListers struct {
	egresses        listers.EgressLister
	clusterEgresses listers.ClusterEgressLister
	nodeStates      listers.EgressNodeStateLister
	// leases are the PureLB namespace's Leases, keyed namespace/name.
	leases    cache.Indexer
	namespace string
}

var currentStatus atomic.Pointer[statusListers]

func init() {
	prometheus.MustRegister(statusCollector{})
}

type statusCollector struct{}

func (statusCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- nodeConditionsDesc
	ch <- addressFaultsDesc
	ch <- policyConditionsDesc
	ch <- agentsDownDesc
	ch <- nodeConditionFalseDesc
	ch <- policyConditionFalseDesc
	ch <- addressAnnouncersDesc
}

func (statusCollector) Collect(ch chan<- prometheus.Metric) {
	l := currentStatus.Load()
	if l == nil {
		return // egress's CRDs aren't installed, or aren't synced
	}
	nodes, faults, policies := map[conditionKey]int{}, map[string]int{}, map[conditionKey]int{}
	down := 0
	if nss, err := l.nodeStates.List(labels.Everything()); err == nil {
		for _, ns := range nss {
			countFalse(nodes, ns.Status.Conditions)
			eachFalse(ns.Status.Conditions, func(c metav1.Condition) {
				ch <- prometheus.MustNewConstMetric(nodeConditionFalseDesc, prometheus.GaugeValue, 1, ns.Name, c.Type, c.Reason)
			})
			for _, f := range ns.Status.AddressFaults {
				faults[f.Reason]++
			}
			if ns.Status.Programmed != "" && !l.leaseLive(ns.Name) {
				down++
			}
		}
	}
	if es, err := l.egresses.List(labels.Everything()); err == nil {
		for _, e := range es {
			countFalse(policies, e.Status.Conditions)
			policySeries(ch, egress.PolicyRef{Kind: egress.KindEgress, Namespace: e.Namespace, Name: e.Name}, &e.Status)
		}
	}
	if cs, err := l.clusterEgresses.List(labels.Everything()); err == nil {
		for _, c := range cs {
			countFalse(policies, c.Status.Conditions)
			policySeries(ch, egress.PolicyRef{Kind: egress.KindClusterEgress, Name: c.Name}, &c.Status)
		}
	}
	for k, n := range nodes {
		ch <- prometheus.MustNewConstMetric(nodeConditionsDesc, prometheus.GaugeValue, float64(n), k.condition, k.reason)
	}
	for r, n := range faults {
		ch <- prometheus.MustNewConstMetric(addressFaultsDesc, prometheus.GaugeValue, float64(n), r)
	}
	for k, n := range policies {
		ch <- prometheus.MustNewConstMetric(policyConditionsDesc, prometheus.GaugeValue, float64(n), k.condition, k.reason)
	}
	ch <- prometheus.MustNewConstMetric(agentsDownDesc, prometheus.GaugeValue, float64(down))
}

// leaseLive reports whether node's Lease is unexpired now.
func (l *statusListers) leaseLive(node string) bool {
	if l.leases == nil {
		return true
	}
	obj, ok, _ := l.leases.GetByKey(l.namespace + "/" + purelbv2.LeasePrefix + node)
	if !ok {
		return false
	}
	lease := obj.(*coordinationv1.Lease)
	return lease.Spec.RenewTime != nil && time.Now().Before(lease.Spec.RenewTime.Add(leaseDuration(lease)))
}

func countFalse(into map[conditionKey]int, conds []metav1.Condition) {
	eachFalse(conds, func(c metav1.Condition) { into[conditionKey{c.Type, c.Reason}]++ })
}

func eachFalse(conds []metav1.Condition, f func(metav1.Condition)) {
	for _, c := range conds {
		if c.Status == metav1.ConditionFalse {
			f(c)
		}
	}
}

// policySeries sends a policy's False conditions and its addresses.
func policySeries(ch chan<- prometheus.Metric, ref egress.PolicyRef, st *purelbv2.EgressStatus) {
	p := ref.String()
	eachFalse(st.Conditions, func(c metav1.Condition) {
		ch <- prometheus.MustNewConstMetric(policyConditionFalseDesc, prometheus.GaugeValue, 1, p, c.Type, c.Reason)
	})
	if _, hide := redactedPolicies.Load(p); hide {
		return // a Redacted group's addresses are in no per-address metric
	}
	for _, a := range st.Addresses {
		one := ""
		if len(a.Announcers) == 1 {
			one = a.Announcers[0]
		}
		ch <- prometheus.MustNewConstMetric(addressAnnouncersDesc, prometheus.GaugeValue, float64(len(a.Announcers)),
			p, a.Address, strings.ToLower(a.Family), a.Pool, a.Placement, one)
	}
}
