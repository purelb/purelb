// Copyright 2026 Acnodal Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/spf13/cobra"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

type statusOverview struct {
	Components componentStatus `json:"components"`
	Pools      poolStatus      `json:"pools"`
	Election   electionStatus  `json:"election"`
	BGP        bgpStatus       `json:"bgp"`
	Services   svcStatus       `json:"services"`
	// AddressGuard counts nodes per address guard mode.
	AddressGuard string `json:"addressGuard"`
	// Replies is nil where no Service has a local pool address.
	Replies *replySummary `json:"replies,omitempty"`
	// Egress is nil where it isn't installed.
	Egress   *egressSummary `json:"egress,omitempty"`
	Overall  string         `json:"overall"`
	Warnings []string       `json:"warnings,omitempty"`
}

type componentStatus struct {
	AllocatorReady string `json:"allocator"`
	NodeAgentReady string `json:"lbnodeagent"`
	K8GoBGPReady   string `json:"k8gobgp,omitempty"`
}

type poolStatus struct {
	Summary string `json:"summary"`
}

type electionStatus struct {
	Summary string `json:"summary"`
}

type bgpStatus struct {
	Summary string `json:"summary"`
}

type svcStatus struct {
	Summary string `json:"summary"`
}

func newStatusCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Single-pane cluster health overview",
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := parseOutputFormat(output)
			if err != nil {
				return err
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			return runStatus(cmd.Context(), c, format)
		},
	}

	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format: table, json, yaml")

	return cmd
}

func runStatus(ctx context.Context, c *clients, format outputFormat) error {
	pods, _ := c.core.CoreV1().Pods(purelbNamespace).List(ctx, metav1.ListOptions{ResourceVersion: "0"})
	sgList, _ := c.dynamic.Resource(gvrServiceGroups).Namespace(purelbNamespace).List(ctx, metav1.ListOptions{ResourceVersion: "0"})
	svcList, _ := c.core.CoreV1().Services("").List(ctx, metav1.ListOptions{ResourceVersion: "0", FieldSelector: svcFieldSelector})
	leaseList, _ := c.core.CoordinationV1().Leases(purelbNamespace).List(ctx, metav1.ListOptions{ResourceVersion: "0"})
	bgpnsList, _ := c.dynamic.Resource(gvrBGPNodeStatuses).List(ctx, metav1.ListOptions{ResourceVersion: "0"})
	lbnaList, _ := c.dynamic.Resource(gvrLBNodeAgents).Namespace(purelbNamespace).List(ctx, metav1.ListOptions{ResourceVersion: "0"})
	nodeList, _ := c.core.CoreV1().Nodes().List(ctx, metav1.ListOptions{ResourceVersion: "0"})

	snap := &clusterSnapshot{
		pods:            pods,
		services:        svcList,
		serviceGroups:   sgList,
		leases:          leaseList,
		bgpNodeStatuses: bgpnsList,
		lbNodeAgents:    lbnaList,
		nodes:           nodeList,
	}
	snap.egress = readEgressSummary(ctx, c)
	// The address guard's configured mode comes from the API; whether it is
	// actually running, or waiting for a restart, only from the agents --
	// one read per agent, so only when one might have something to say.
	// The same read gives the reply steering, wanted where local pool
	// addresses are.
	if pods != nil {
		agentPods := categorizePureLBPods(pods).lbnodeagent
		agents := decodeLBNodeAgents(lbnaList)
		var events *v1.EventList
		if !guardConfigured(agents) {
			events, _ = c.core.CoreV1().Events(purelbNamespace).List(ctx, metav1.ListOptions{
				ResourceVersion: "0", FieldSelector: "reason=AddressGuardRestartRequired"})
		}
		guard, replies := guardReadNeeded(agents, lbnaList, events, agentPods), hasLocalVIPs(svcList)
		if guard || replies {
			reads := readAgents(ctx, proxyMetricsFetcher(c), agentPods)
			if guard {
				snap.guard = guardStates(reads, nodeList, agents)
			}
			if replies {
				snap.replies = replyStates(reads)
			}
		}
	}
	return renderStatus(snap, format)
}

// guardReadNeeded decides whether status reads the agents' guard state:
// when some LBNodeAgent configures the guard, or when it may have been
// removed since an agent started -- the program stays loaded until that
// agent restarts, and only the agent can say so. Removed since an agent
// started shows as an LBNodeAgent changed after the oldest agent pod
// started (an edit), or an AddressGuardRestartRequired Event after it (an
// edit or a deletion, while the API server keeps Events: an hour by
// default).
func guardReadNeeded(agents []*purelbv2.LBNodeAgent, lbnaList *unstructured.UnstructuredList,
	events *v1.EventList, agentPods []v1.Pod) bool {
	if guardConfigured(agents) {
		return true
	}
	var oldest time.Time
	for _, p := range agentPods {
		if p.Status.StartTime != nil && (oldest.IsZero() || p.Status.StartTime.Time.Before(oldest)) {
			oldest = p.Status.StartTime.Time
		}
	}
	if oldest.IsZero() {
		return false
	}
	if lbnaList != nil {
		for _, a := range lbnaList.Items {
			changed := a.GetCreationTimestamp().Time
			for _, mf := range a.GetManagedFields() {
				if mf.Time != nil && mf.Time.After(changed) {
					changed = mf.Time.Time
				}
			}
			if changed.After(oldest) {
				return true
			}
		}
	}
	if events != nil {
		for _, e := range events.Items {
			at := e.LastTimestamp.Time
			if at.IsZero() {
				at = e.EventTime.Time
			}
			if at.IsZero() {
				at = e.CreationTimestamp.Time
			}
			if at.After(oldest) {
				return true
			}
		}
	}
	return false
}

// renderStatus produces the status output from pre-fetched data.
// It never takes *clients — all data comes from the snapshot.
func renderStatus(snap *clusterSnapshot, format outputFormat) error {
	var warnings []string

	// === Components ===
	// Identify pods by container composition (install-method-agnostic) instead
	// of by the historical "component=*" label, which the Helm chart doesn't set.
	pods := categorizePureLBPods(snap.pods)

	allocatorTotal := len(pods.allocator)
	allocatorReady := 0
	for _, p := range pods.allocator {
		if p.Status.Phase == v1.PodRunning {
			allocatorReady++
		}
	}

	nodeagentTotal := len(pods.lbnodeagent)
	nodeagentReady := 0
	for _, p := range pods.lbnodeagent {
		if isPodContainerRunning(p, "lbnodeagent") {
			nodeagentReady++
		}
	}

	gobgpTotal := len(pods.withK8GoBGP)
	gobgpReady := 0
	for _, p := range pods.withK8GoBGP {
		if isPodContainerRunning(p, "k8gobgp") {
			gobgpReady++
		}
	}

	comp := componentStatus{
		AllocatorReady: fmt.Sprintf("%d/%d Running", allocatorReady, allocatorTotal),
		NodeAgentReady: fmt.Sprintf("%d/%d Running", nodeagentReady, nodeagentTotal),
	}
	if gobgpTotal > 0 {
		comp.K8GoBGPReady = fmt.Sprintf("%d/%d Running", gobgpReady, gobgpTotal)
	}
	if allocatorReady < allocatorTotal {
		warnings = append(warnings, "Allocator not fully ready")
	}
	if nodeagentReady < nodeagentTotal {
		warnings = append(warnings, "LBNodeAgent not fully ready")
	}

	// === Pools ===
	var totalV4, totalV6 uint64
	var usedV4, usedV6 int
	exhausted := 0

	if snap.serviceGroups != nil && snap.services != nil {
		poolSvcs := map[string][]svcIP{}
		for _, svc := range snap.services.Items {
			ann := svc.Annotations
			if ann == nil || ann[annotationAllocatedBy] != brandPureLB {
				continue
			}
			pool := ann[annotationAllocatedFrom]
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				ip := net.ParseIP(ingress.IP)
				if ip != nil {
					poolSvcs[pool] = append(poolSvcs[pool], svcIP{name: svc.Namespace + "/" + svc.Name, ip: ip})
				}
			}
		}

		for _, sg := range snap.serviceGroups.Items {
			spec, _, _ := unstructured.NestedMap(sg.Object, "spec")
			if spec == nil {
				continue
			}
			for _, key := range []string{"local", "remote"} {
				if poolSpec, ok := spec[key]; ok {
					ranges := parsePoolSpec(sg.GetName(), key, poolSpec, poolSvcs[sg.GetName()])
					for _, r := range ranges {
						if r.Family == "IPv4" {
							totalV4 += r.Size
							usedV4 += r.Used
						} else {
							totalV6 += r.Size
							usedV6 += r.Used
						}
						if r.Size > 0 && uint64(r.Used) >= r.Size {
							exhausted++
						}
					}
				}
			}
		}
	}

	poolParts := []string{}
	if totalV4 > 0 {
		poolParts = append(poolParts, fmt.Sprintf("%d/%d IPv4 (%.0f%%)", usedV4, totalV4, float64(usedV4)/float64(totalV4)*100))
	}
	if totalV6 > 0 {
		poolParts = append(poolParts, fmt.Sprintf("%d/%d IPv6 (%.0f%%)", usedV6, totalV6, float64(usedV6)/float64(totalV6)*100))
	}
	exhaustedStr := "no pools exhausted"
	if exhausted > 0 {
		exhaustedStr = fmt.Sprintf("%d pool(s) EXHAUSTED", exhausted)
		warnings = append(warnings, exhaustedStr)
	}
	poolParts = append(poolParts, exhaustedStr)

	// === Election ===
	now := time.Now()
	healthyCount, totalNodes := 0, 0
	subnetSet := map[string]bool{}

	if snap.leases != nil {
		for _, lease := range snap.leases.Items {
			if !strings.HasPrefix(lease.Name, leasePrefix) {
				continue
			}
			totalNodes++
			if isLeaseHealthy(&lease, now) {
				healthyCount++
			}
			for _, s := range parseSubnetsAnnotation(lease.GetAnnotations()[subnetsAnnotation]) {
				subnetSet[s] = true
			}
		}
	}
	if healthyCount < totalNodes {
		warnings = append(warnings, fmt.Sprintf("%d node(s) unhealthy", totalNodes-healthyCount))
	}

	// A node can hold a perfectly healthy lease and still announce nothing,
	// because no LBNodeAgent nodeSelector selects it or because its
	// localInterface regex is invalid. Counting only lease health would
	// report such a cluster as fully operational.
	agents := decodeLBNodeAgents(snap.lbNodeAgents)
	deselected, invalidCfg := 0, 0
	var guardModes []string
	if snap.nodes != nil {
		for i := range snap.nodes.Items {
			nc := resolveNodeConfig(agents, snap.nodes.Items[i].Labels)
			guardModes = append(guardModes, nc.Guard)
			switch nc.State {
			case configStateDeselected:
				deselected++
			case configStateInvalid:
				invalidCfg++
			}
		}
	}
	if deselected > 0 {
		warnings = append(warnings, fmt.Sprintf("%d node(s) selected by no LBNodeAgent", deselected))
	}
	if invalidCfg > 0 {
		warnings = append(warnings, fmt.Sprintf("%d node(s) with invalid localInterface", invalidCfg))
	}
	electionSummaryStr := fmt.Sprintf("%d/%d nodes healthy | %d subnets covered", healthyCount, totalNodes, len(subnetSet))
	if deselected > 0 || invalidCfg > 0 {
		electionSummaryStr += fmt.Sprintf(" | %d node(s) announcing nothing", deselected+invalidCfg)
	}

	// === BGP ===
	bgp := detectBGPState(snap.bgpNodeStatuses, pods)
	bgpSummary := bgp.statusSummary()
	if bgp.state == bgpStateActive {
		if bgp.importFailures > 0 {
			warnings = append(warnings, fmt.Sprintf("%d netlinkImport failure(s)", bgp.importFailures))
		}
		if bgp.peersEstablished < bgp.peersTotal {
			warnings = append(warnings, fmt.Sprintf("%d BGP peer(s) down", bgp.peersTotal-bgp.peersEstablished))
		}
	}

	// === Services ===
	// Two distinct problems are counted here: services awaiting allocation,
	// and allocated addresses that nothing is announcing. The second used to
	// be invisible, so a cluster where every VIP had lost its announcer still
	// reported "Overall: OK" while `services` reported the same addresses as
	// NO ANNOUNCER. announceState is now the shared verdict for both views.
	totalSvcs := 0
	totalIPs := 0
	pendingSvcs := 0
	unannouncedIPs := 0

	var healthyNodes map[string]bool
	if snap.leases != nil {
		healthyNodes = buildHealthyNodeSet(snap.leases.Items)
	} else {
		healthyNodes = map[string]bool{}
	}

	if snap.services != nil {
		for _, svc := range snap.services.Items {
			ann := svc.Annotations
			if ann == nil || ann[annotationAllocatedBy] != brandPureLB {
				if svc.Spec.Type == v1.ServiceTypeLoadBalancer && ann != nil && ann[annotationServiceGroup] != "" {
					pendingSvcs++
				}
				continue
			}
			totalSvcs++
			totalIPs += len(svc.Status.LoadBalancer.Ingress)

			announcers := serviceAnnouncers(ann)
			poolType := ann[annotationPoolType]
			for _, ingress := range svc.Status.LoadBalancer.Ingress {
				if ingress.IP == "" {
					continue
				}
				if announceState(announcers, ingress.IP, poolType, healthyNodes) != svcStatusOK {
					unannouncedIPs++
				}
			}
		}
	}
	svcProblems := pendingSvcs + unannouncedIPs
	if pendingSvcs > 0 {
		warnings = append(warnings, fmt.Sprintf("%d service(s) pending", pendingSvcs))
	}
	if unannouncedIPs > 0 {
		warnings = append(warnings, fmt.Sprintf("%d IP(s) not announced", unannouncedIPs))
	}

	// === Address guard ===
	guardNote, guardWarnings := guardLiveSummary(snap.guard)
	warnings = append(warnings, guardWarnings...)

	// === Reply steering ===
	replySum, replyWarnings := replyStatus(snap.replies)
	warnings = append(warnings, replyWarnings...)

	// === Egress ===
	egressLine := ""
	if snap.egress != nil {
		egressLine = snap.egress.String()
		if snap.egress.NotReady > 0 {
			warnings = append(warnings, fmt.Sprintf("%d egress policies not ready", snap.egress.NotReady))
		}
		if snap.egress.Faults > 0 {
			warnings = append(warnings, fmt.Sprintf("%d egress node fault(s): kubectl purelb egress dump", snap.egress.Faults))
		}
	}

	// === Overall ===
	overall := "OK"
	if len(warnings) > 0 {
		overall = "WARNING"
	}

	overview := statusOverview{
		Components:   comp,
		Pools:        poolStatus{Summary: strings.Join(poolParts, " | ")},
		Election:     electionStatus{Summary: electionSummaryStr},
		BGP:          bgpStatus{Summary: bgpSummary},
		Services:     svcStatus{Summary: fmt.Sprintf("%d services, %d IPs | %d problem(s)", totalSvcs, totalIPs, svcProblems)},
		AddressGuard: guardSummary(guardModes) + guardNote,
		Replies:      replySum,
		Egress:       snap.egress,
		Overall:      overall,
		Warnings:     warnings,
	}

	if format != outputTable {
		return printStructured(format, overview)
	}

	fmt.Println("PureLB Cluster Status")
	fmt.Println("=====================")
	compParts := []string{
		"Allocator " + comp.AllocatorReady,
		"LBNodeAgents " + comp.NodeAgentReady,
	}
	if comp.K8GoBGPReady != "" {
		compParts = append(compParts, "k8gobgp "+comp.K8GoBGPReady)
	}
	fmt.Printf("Components:  %s\n", strings.Join(compParts, " | "))
	fmt.Printf("Pools:       %s\n", overview.Pools.Summary)
	fmt.Printf("Election:    %s\n", overview.Election.Summary)
	fmt.Printf("BGP:         %s\n", overview.BGP.Summary)
	fmt.Printf("Services:    %s\n", overview.Services.Summary)
	if egressLine != "" {
		fmt.Printf("Egress:      %s\n", egressLine)
	}
	fmt.Printf("Addr guard:  %s\n", overview.AddressGuard)
	printReplyStatus(replySum)
	fmt.Println()

	if overall == "OK" {
		fmt.Println("Overall: OK")
	} else {
		fmt.Printf("Overall: WARNING (%s)\n", strings.Join(warnings, "; "))
	}

	return nil
}
