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

package main

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	v1 "k8s.io/api/core/v1"
)

// replyUnsteeredMetric is the agent's count of local VIPs, on an interface
// other than the default route's, whose replies aren't steered back out of
// it; per family, interface and reason.
const replyUnsteeredMetric = "purelb_lbnodeagent_reply_unsteered"

// replyNodeState is one node's unsteered local VIPs, or why its agent
// couldn't be read.
type replyNodeState struct {
	Node string `json:"node"`
	// Unsteered is "<interface> <family> <reason>: <VIPs>", one per series.
	Unsteered []string `json:"unsteered,omitempty"`
	VIPs      int      `json:"vips"`
	Error     string   `json:"error,omitempty"`
}

// replySummary is the reply steering line of status: the nodes with
// unsteered VIPs or an unreadable agent.
type replySummary struct {
	Summary string           `json:"summary"`
	Nodes   []replyNodeState `json:"nodes,omitempty"`
}

// hasLocalVIPs is whether some Service has an address from a local pool:
// only those are steered.
func hasLocalVIPs(svcs *v1.ServiceList) bool {
	if svcs == nil {
		return false
	}
	for _, svc := range svcs.Items {
		if svc.Annotations[annotationAllocatedBy] == brandPureLB && svc.Annotations[annotationPoolType] == poolTypeLocal &&
			len(svc.Status.LoadBalancer.Ingress) > 0 {
			return true
		}
	}
	return false
}

// replyStates is each node's reply steering from its agent's metrics.
func replyStates(reads []agentRead) []replyNodeState {
	states := make([]replyNodeState, len(reads))
	for i, r := range reads {
		states[i] = replyStateFrom(r.pod.Spec.NodeName, r.body, r.err)
	}
	return states
}

// replyStateFrom turns one agent's metrics into its reply steering state.
// The gauge has a series only for unsteered VIPs: none means none.
func replyStateFrom(node string, body []byte, fetchErr error) replyNodeState {
	s := replyNodeState{Node: node}
	if fetchErr != nil {
		s.Error = fetchErr.Error()
		return s
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	fams, err := parser.TextToMetricFamilies(bytes.NewReader(body))
	if err != nil {
		s.Error = fmt.Sprintf("parsing agent metrics: %v", err)
		return s
	}
	for _, m := range guardMetrics(fams, replyUnsteeredMetric) {
		n := int(m.GetGauge().GetValue())
		if n == 0 {
			continue
		}
		s.VIPs += n
		s.Unsteered = append(s.Unsteered, fmt.Sprintf("%s %s %s: %d",
			metricLabel(m, "interface"), metricLabel(m, "family"), metricLabel(m, "reason"), n))
	}
	sort.Strings(s.Unsteered)
	return s
}

// replyStatus is the status line and its warnings; nil when the agents
// weren't read for it.
func replyStatus(states []replyNodeState) (*replySummary, []string) {
	if states == nil {
		return nil, nil
	}
	sum := &replySummary{}
	vips, nodes, unread := 0, 0, 0
	for _, s := range states {
		switch {
		case s.Error != "":
			unread++
		case s.VIPs > 0:
			vips += s.VIPs
			nodes++
		default:
			continue
		}
		sum.Nodes = append(sum.Nodes, s)
	}
	var warnings []string
	var parts []string
	if vips > 0 {
		parts = append(parts, fmt.Sprintf("%d local VIP(s) unsteered on %d node(s)", vips, nodes))
		warnings = append(warnings, fmt.Sprintf("%d local VIP(s) with unsteered replies", vips))
	} else {
		parts = append(parts, fmt.Sprintf("no unsteered local VIPs on %d node(s) read", len(states)-unread))
	}
	if unread > 0 {
		parts = append(parts, fmt.Sprintf("%d node(s) unreadable", unread))
		warnings = append(warnings, fmt.Sprintf("reply steering unknown on %d node(s)", unread))
	}
	sum.Summary = strings.Join(parts, " | ")
	return sum, warnings
}

// printReplyStatus prints the reply steering line, one indented line per
// node it names.
func printReplyStatus(sum *replySummary) {
	if sum == nil {
		return
	}
	fmt.Printf("Replies:     %s\n", sum.Summary)
	for _, n := range sum.Nodes {
		detail := strings.Join(n.Unsteered, ", ")
		if n.Error != "" {
			detail = "unreadable: " + n.Error
		}
		fmt.Printf("               %s: %s\n", n.Node, detail)
	}
}
