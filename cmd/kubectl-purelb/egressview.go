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
	"io"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"purelb.io/internal/egress"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// conditionStatus is the status of the condition of type t, or "-".
func conditionStatus(conds []metav1.Condition, t string) string {
	for _, c := range conds {
		if c.Type == t {
			return string(c.Status)
		}
	}
	return "-"
}

// falseConditions are the conditions that are False, as "Type=False Reason".
func falseConditions(conds []metav1.Condition) []string {
	var out []string
	for _, c := range conds {
		if c.Status == metav1.ConditionFalse {
			out = append(out, c.Type+"=False "+c.Reason)
		}
	}
	sort.Strings(out)
	return out
}

func dashIfEmpty(s []string) string {
	if len(s) == 0 {
		return "-"
	}
	return strings.Join(s, ",")
}

// slicePorts is a node slice's port range: a whole address (PerPod) has
// every port.
func slicePorts(s purelbv2.EgressNodeSlice) string {
	if s.Identity != "" || s.SliceSize == 0 {
		return "1-65535"
	}
	return fmt.Sprintf("%d-%d", s.Index*s.SliceSize, (s.Index+1)*s.SliceSize-1)
}

// policyEndpoints are the EgressEndpoints names of a policy's addresses.
func policyEndpoints(p *policyOf) map[string]string {
	out := map[string]string{}
	for _, a := range p.status.Addresses {
		if addr, err := netip.ParseAddr(a.Address); err == nil {
			out[egress.EndpointsName(p.ref, addr)] = a.Address
		}
	}
	return out
}

// --- egress list ---

// egressListRow is one address of one policy, or a policy without addresses.
type egressListRow struct {
	Policy     string   `json:"policy"`
	Ready      string   `json:"ready"`
	Pods       int32    `json:"selectedPods"`
	Family     string   `json:"family,omitempty"`
	Address    string   `json:"address,omitempty"`
	Announcers []string `json:"announcers,omitempty"`
	Active     int32    `json:"slicesActive"`
	Free       int32    `json:"slicesFree"`
	Problems   []string `json:"problems,omitempty"`
}

func newEgressListCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Every Egress and ClusterEgress, one row per address",
		Long: `List every Egress and ClusterEgress with each of its addresses: the nodes
announcing it, its slices active and free, and the policy's False conditions.
Under a ServiceGroup's statusDetail Redacted the announcers are left out.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := parseOutputFormat(output)
			if err != nil {
				return err
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			rows, err := runEgressList(cmd.Context(), c)
			if err != nil {
				return err
			}
			if format != outputTable {
				return printStructured(format, rows)
			}
			renderEgressList(os.Stdout, rows)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format: table, json, yaml")
	return cmd
}

func runEgressList(ctx context.Context, c *clients) ([]egressListRow, error) {
	policies, err := allPolicies(ctx, c)
	if err != nil {
		return nil, err
	}
	sort.Slice(policies, func(i, j int) bool { return policies[i].ref.String() < policies[j].ref.String() })
	rows := []egressListRow{}
	for _, p := range policies {
		base := egressListRow{Policy: p.ref.String(), Ready: conditionStatus(p.status.Conditions, "Ready"),
			Pods: p.status.SelectedPods, Problems: falseConditions(p.status.Conditions)}
		if len(p.status.Addresses) == 0 {
			rows = append(rows, base)
			continue
		}
		for _, a := range p.status.Addresses {
			r := base
			r.Family, r.Address, r.Announcers = a.Family, a.Address, a.Announcers
			if a.Capacity != nil {
				r.Active, r.Free = a.Capacity.Active, a.Capacity.Free
			}
			rows = append(rows, r)
		}
	}
	return rows, nil
}

func renderEgressList(out io.Writer, rows []egressListRow) {
	if len(rows) == 0 {
		fmt.Fprintln(out, "No Egress or ClusterEgress policies.")
		return
	}
	w := tableWriter(out)
	fmt.Fprintln(w, "POLICY\tREADY\tPODS\tFAMILY\tADDRESS\tANNOUNCERS\tSLICES ACTIVE/FREE\tPROBLEMS")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%d/%d\t%s\n", r.Policy, r.Ready, r.Pods, orDash(r.Family),
			orDash(r.Address), dashIfEmpty(r.Announcers), r.Active, r.Free, dashIfEmpty(r.Problems))
	}
	_ = w.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// --- egress inspect ---

type inspectSlice struct {
	Node    string `json:"node"`
	Address string `json:"address"`
	Ports   string `json:"ports"`
	State   string `json:"state"`
}

type inspectPod struct {
	Node string `json:"node"`
	Pod  string `json:"pod"`
}

type inspectEvent struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
}

type egressInspect struct {
	Policy            string                         `json:"policy"`
	Group             string                         `json:"serviceGroup,omitempty"`
	Service           string                         `json:"service,omitempty"`
	Priority          int32                          `json:"priority"`
	FailurePolicy     string                         `json:"failurePolicy,omitempty"`
	Helpers           []purelbv2.EgressHelper        `json:"helpers,omitempty"`
	Ready             string                         `json:"ready"`
	SelectedPods      int32                          `json:"selectedPods"`
	Conditions        []metav1.Condition             `json:"conditions,omitempty"`
	Addresses         []purelbv2.EgressAddressStatus `json:"addresses,omitempty"`
	Slices            []inspectSlice                 `json:"slices,omitempty"`
	Pods              []inspectPod                   `json:"pods,omitempty"`
	Excluded          []purelbv2.EgressExcludedPod   `json:"excludedPods,omitempty"`
	ExcludedTruncated int32                          `json:"excludedPodsTruncated,omitempty"`
	Events            []inspectEvent                 `json:"events,omitempty"`
}

func newEgressInspectCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "inspect (<namespace/name> | <name>)",
		Short: "Everything about one Egress (namespace/name) or ClusterEgress (name)",
		Long: `Show one policy: its conditions with their messages, its addresses with
their announcers and capacity, each node's slice of each address, the pods it
selects by node, the pods it excludes and why, and its recent events.`,
		Example: `  kubectl purelb egress inspect shop/partner-sftp
  kubectl purelb egress inspect all-teams -o yaml`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := parseOutputFormat(output)
			if err != nil {
				return err
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			r, err := runEgressInspect(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if format != outputTable {
				return printStructured(format, r)
			}
			renderEgressInspect(os.Stdout, r)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format: table, json, yaml")
	return cmd
}

func runEgressInspect(ctx context.Context, c *clients, target string) (*egressInspect, error) {
	ref := egress.PolicyRef{Kind: egress.KindClusterEgress, Name: target}
	if ns, name, ok := strings.Cut(target, "/"); ok {
		ref = egress.PolicyRef{Kind: egress.KindEgress, Namespace: ns, Name: name}
	}
	policies, err := allPolicies(ctx, c)
	if err != nil {
		return nil, err
	}
	var p *policyOf
	for i := range policies {
		if policies[i].ref == ref {
			p = &policies[i]
		}
	}
	if p == nil {
		return nil, fmt.Errorf("no %s", ref)
	}
	r := &egressInspect{Policy: ref.String(), Group: p.group, Priority: p.priority,
		FailurePolicy: p.spec.FailurePolicy, Helpers: p.spec.Helpers, Ready: conditionStatus(p.status.Conditions, "Ready"),
		SelectedPods: p.status.SelectedPods, Conditions: p.status.Conditions, Addresses: p.status.Addresses,
		Excluded: p.status.ExcludedPods, ExcludedTruncated: p.status.ExcludedPodsTruncated}
	if p.service != "" {
		r.Service, r.Group = p.service, ""
	}
	// An Egress's excluded pods leave out its own namespace.
	r.Excluded = slices.Clone(r.Excluded)
	for i := range r.Excluded {
		if r.Excluded[i].Namespace == "" {
			r.Excluded[i].Namespace = ref.Namespace
		}
	}

	eps := policyEndpoints(p)
	states, err := listTyped[purelbv2.EgressNodeState](ctx, c, gvrEgressNodeStates, "")
	if err != nil {
		return nil, err
	}
	for _, st := range states {
		for _, s := range st.Spec.Slices {
			if _, ok := eps[s.Endpoints]; ok {
				r.Slices = append(r.Slices, inspectSlice{Node: st.Name, Address: s.Address, Ports: slicePorts(s), State: s.State})
			}
		}
	}
	sort.Slice(r.Slices, func(i, j int) bool {
		if r.Slices[i].Address != r.Slices[j].Address {
			return r.Slices[i].Address < r.Slices[j].Address
		}
		return r.Slices[i].Node < r.Slices[j].Node
	})

	members, err := listTyped[purelbv2.EgressMembers](ctx, c, gvrEgressMembers, purelbNamespace)
	if err != nil {
		return nil, err
	}
	byName := map[string]*purelbv2.EgressMembers{}
	for i := range members {
		byName[members[i].Name] = &members[i]
	}
	for i := 0; byName[egress.MembersName(ref, i)] != nil; i++ {
		for _, n := range byName[egress.MembersName(ref, i)].Spec.Nodes {
			for _, mp := range n.Pods {
				ns := mp.Namespace
				if ns == "" {
					ns = ref.Namespace
				}
				r.Pods = append(r.Pods, inspectPod{Node: n.Node, Pod: ns + "/" + mp.Name})
			}
		}
	}
	sort.Slice(r.Pods, func(i, j int) bool {
		if r.Pods[i].Node != r.Pods[j].Node {
			return r.Pods[i].Node < r.Pods[j].Node
		}
		return r.Pods[i].Pod < r.Pods[j].Pod
	})

	// The policy's events: an Egress's in its namespace, a ClusterEgress's
	// in default (client-go's namespace for cluster-scoped objects); and,
	// for a Redacted group, the node-bearing ones on its EgressEndpoints.
	evNS := ref.Namespace
	if ref.Kind == egress.KindClusterEgress {
		evNS = metav1.NamespaceDefault
	}
	evs := policyEvents(ctx, c, evNS, ref.Kind, ref.Name)
	for name := range eps {
		evs = append(evs, policyEvents(ctx, c, purelbNamespace, "EgressEndpoints", name)...)
	}
	sort.Slice(evs, func(i, j int) bool { return evs[i].Time.Before(evs[j].Time) })
	if len(evs) > 20 {
		evs = evs[len(evs)-20:]
	}
	r.Events = evs
	return r, nil
}

// policyEvents are the events about one object; none when they can't be read.
func policyEvents(ctx context.Context, c *clients, ns, kind, name string) []inspectEvent {
	list, err := c.core.CoreV1().Events(ns).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.kind=" + kind + ",involvedObject.name=" + name})
	if err != nil {
		return nil
	}
	var out []inspectEvent
	for _, e := range list.Items {
		t := e.LastTimestamp.Time
		if t.IsZero() {
			t = e.EventTime.Time
		}
		out = append(out, inspectEvent{Time: t, Type: e.Type, Reason: e.Reason, Message: e.Message})
	}
	return out
}

func renderEgressInspect(out io.Writer, r *egressInspect) {
	w := tableWriter(out)
	fmt.Fprintf(w, "Policy:\t%s\n", r.Policy)
	if r.Service != "" {
		fmt.Fprintf(w, "Service:\t%s (its ServiceGroup and address)\n", r.Service)
	} else {
		fmt.Fprintf(w, "ServiceGroup:\t%s\n", orDash(r.Group))
	}
	fmt.Fprintf(w, "Priority:\t%d\n", r.Priority)
	fmt.Fprintf(w, "FailurePolicy:\t%s\n", orDash(r.FailurePolicy))
	helpers := make([]string, len(r.Helpers))
	for i, h := range r.Helpers {
		helpers[i] = string(h)
	}
	fmt.Fprintf(w, "Helpers:\t%s\n", dashIfEmpty(helpers))
	fmt.Fprintf(w, "Ready:\t%s\n", r.Ready)
	fmt.Fprintf(w, "Selected pods:\t%d\n", r.SelectedPods)
	_ = w.Flush()

	fmt.Fprintln(out, "\nConditions:")
	w = tableWriter(out)
	for _, c := range r.Conditions {
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", c.Type, c.Status, c.Reason, c.Message)
	}
	_ = w.Flush()

	fmt.Fprintln(out, "\nAddresses:")
	w = tableWriter(out)
	for _, a := range r.Addresses {
		capacity := "-"
		if a.Capacity != nil {
			capacity = fmt.Sprintf("%d active, %d draining, %d free of %d", a.Capacity.Active, a.Capacity.Draining,
				a.Capacity.Free, a.Capacity.SlicesTotal)
		}
		fmt.Fprintf(w, "  %s\t%s\tpool %s\t%s\tannouncers %s\tslices %s\n", a.Family, a.Address, orDash(a.Pool),
			orDash(a.Placement), dashIfEmpty(a.Announcers), capacity)
	}
	_ = w.Flush()

	fmt.Fprintln(out, "\nSlices:")
	w = tableWriter(out)
	for _, s := range r.Slices {
		fmt.Fprintf(w, "  %s\t%s\tports %s\t%s\n", s.Node, s.Address, s.Ports, s.State)
	}
	_ = w.Flush()

	fmt.Fprintln(out, "\nSelected pods:")
	w = tableWriter(out)
	for _, p := range r.Pods {
		fmt.Fprintf(w, "  %s\t%s\n", p.Node, p.Pod)
	}
	_ = w.Flush()

	if len(r.Excluded) > 0 {
		fmt.Fprintln(out, "\nExcluded pods:")
		w = tableWriter(out)
		for _, e := range r.Excluded {
			fmt.Fprintf(w, "  %s/%s\t%s\n", e.Namespace, e.Pod, e.Reason)
		}
		if r.ExcludedTruncated > 0 {
			fmt.Fprintf(w, "  and %d more\t\n", r.ExcludedTruncated)
		}
		_ = w.Flush()
	}

	fmt.Fprintln(out, "\nEvents:")
	w = tableWriter(out)
	for _, e := range r.Events {
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", e.Time.UTC().Format(time.RFC3339), e.Type, e.Reason, e.Message)
	}
	_ = w.Flush()
}

// --- egress nodes ---

type egressNodeRow struct {
	Node       string   `json:"node"`
	Capable    string   `json:"egressCapable"`
	Stage      string   `json:"stage"`
	Ready      string   `json:"datapathReady"`
	Slots      int32    `json:"slotsUsed"`
	Programmed string   `json:"programmed,omitempty"`
	Lease      string   `json:"lease"`
	Problems   []string `json:"problems,omitempty"`
	// Faults are the node's address faults whole: Problems has their
	// reasons, these their messages too (which helper module is missing,
	// for one).
	Faults []purelbv2.EgressAddressFault `json:"addressFaults,omitempty"`
}

func newEgressNodesCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "nodes",
		Short: "Each node's egress state, from its EgressNodeState",
		Long: `Show each node's egress state as its agent reports it in its
EgressNodeState: the purelb.io/egress-capable label, the pod stage, DatapathReady,
the slots in use, the release that programmed it, whether the agent's Lease is
live, and its False conditions and address faults. Read from the API, without
exec; egress dump reads the nodes themselves.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			format, err := parseOutputFormat(output)
			if err != nil {
				return err
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			rows, err := runEgressNodes(cmd.Context(), c)
			if err != nil {
				return err
			}
			if format != outputTable {
				return printStructured(format, rows)
			}
			renderEgressNodes(os.Stdout, rows)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format: table, json, yaml")
	return cmd
}

func runEgressNodes(ctx context.Context, c *clients) ([]egressNodeRow, error) {
	nodes, err := c.core.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	states, err := listTyped[purelbv2.EgressNodeState](ctx, c, gvrEgressNodeStates, "")
	if err != nil {
		return nil, err
	}
	byNode := map[string]*purelbv2.EgressNodeState{}
	for i := range states {
		byNode[states[i].Name] = &states[i]
	}
	leases, err := c.core.CoordinationV1().Leases(purelbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing leases: %w", err)
	}
	live := buildHealthyNodeSet(leases.Items)

	rows := []egressNodeRow{}
	for _, n := range nodes.Items {
		r := egressNodeRow{Node: n.Name, Capable: orDash(n.Labels[purelbv2.EgressCapableLabel]), Stage: "-",
			Ready: "-", Lease: "lapsed"}
		if live[n.Name] {
			r.Lease = "live"
		}
		if st := byNode[n.Name]; st != nil {
			r.Stage, r.Ready, r.Programmed = podStage(st), conditionStatus(st.Status.Conditions, "DatapathReady"), st.Status.Programmed
			if st.Status.Capability != nil && st.Status.Capability.Slots != nil {
				r.Slots = st.Status.Capability.Slots.Used
			}
			r.Problems = falseConditions(st.Status.Conditions)
			for _, f := range st.Status.AddressFaults {
				r.Problems = append(r.Problems, f.Address+" "+f.Reason)
			}
			r.Faults = st.Status.AddressFaults
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Node < rows[j].Node })
	return rows, nil
}

func renderEgressNodes(out io.Writer, rows []egressNodeRow) {
	w := tableWriter(out)
	fmt.Fprintln(w, "NODE\tCAPABLE\tSTAGE\tREADY\tSLOTS\tPROGRAMMED\tLEASE\tPROBLEMS")
	for _, r := range rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", r.Node, r.Capable, r.Stage, r.Ready, r.Slots,
			orDash(r.Programmed), r.Lease, dashIfEmpty(r.Problems))
	}
	_ = w.Flush()
	var faulted []egressNodeRow
	for _, r := range rows {
		if len(r.Faults) > 0 {
			faulted = append(faulted, r)
		}
	}
	if len(faulted) == 0 {
		return
	}
	fmt.Fprintln(out, "\nAddress faults:")
	w = tableWriter(out)
	for _, r := range faulted {
		for _, f := range r.Faults {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", r.Node, f.Address, f.Reason, orDash(f.Message))
		}
	}
	_ = w.Flush()
}

// --- egress trace without --dst: the pod's view ---

type podViewAddress struct {
	Address string `json:"address"`
	Ports   string `json:"ports,omitempty"`
	State   string `json:"state,omitempty"`
}

type podViewPolicy struct {
	Policy        string           `json:"policy"`
	Priority      int32            `json:"priority"`
	FailurePolicy string           `json:"failurePolicy,omitempty"`
	Include       []string         `json:"include"`
	Exclude       []string         `json:"exclude,omitempty"`
	Addresses     []podViewAddress `json:"addresses,omitempty"`
}

type podViewExcluded struct {
	Policy string `json:"policy"`
	Reason string `json:"reason"`
}

type podView struct {
	Pod      string            `json:"pod"`
	Node     string            `json:"node"`
	Policies []podViewPolicy   `json:"policies,omitempty"`
	Excluded []podViewExcluded `json:"excludedBy,omitempty"`
	Notes    []string          `json:"notes,omitempty"`
}

// destinationStrings renders destination entries: "cidr,cidr" or
// "cidr ports TCP/22,UDP/53-54".
func destinationStrings(rules []purelbv2.EgressDestination) []string {
	var out []string
	for _, r := range rules {
		s := strings.Join(r.CIDRs, ",")
		var ports []string
		for _, p := range r.Ports {
			pp := fmt.Sprintf("%s/%d", orDash(p.Protocol), p.Port)
			if p.EndPort != nil {
				pp += fmt.Sprintf("-%d", *p.EndPort)
			}
			ports = append(ports, pp)
		}
		if len(ports) > 0 {
			s += " ports " + strings.Join(ports, ",")
		}
		out = append(out, s)
	}
	return out
}

func runPodView(ctx context.Context, c *clients, namespace, name string) (*podView, error) {
	pod, err := c.core.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("getting the pod: %w", err)
	}
	r := &podView{Pod: namespace + "/" + name, Node: pod.Spec.NodeName}
	if pod.Spec.HostNetwork {
		r.Notes = append(r.Notes, "a host-network pod: egress doesn't apply")
		return r, nil
	}
	policies, err := allPolicies(ctx, c)
	if err != nil {
		return nil, err
	}
	memberList, err := listTyped[purelbv2.EgressMembers](ctx, c, gvrEgressMembers, purelbNamespace)
	if err != nil {
		return nil, err
	}
	members := map[string]*purelbv2.EgressMembers{}
	for i := range memberList {
		members[memberList[i].Name] = &memberList[i]
	}
	states, err := listTyped[purelbv2.EgressNodeState](ctx, c, gvrEgressNodeStates, "")
	if err != nil {
		return nil, err
	}
	var nodeSlices []purelbv2.EgressNodeSlice
	for _, st := range states {
		if st.Name == pod.Spec.NodeName {
			nodeSlices = st.Spec.Slices
		}
	}

	var selecting []policyOf
	for _, p := range policies {
		if selectsPod(members, p, pod) {
			selecting = append(selecting, p)
		}
		for _, e := range p.status.ExcludedPods {
			ns := e.Namespace
			if ns == "" {
				ns = p.ref.Namespace
			}
			if ns == pod.Namespace && e.Pod == pod.Name {
				r.Excluded = append(r.Excluded, podViewExcluded{Policy: p.ref.String(), Reason: e.Reason})
			}
		}
	}
	slices.SortFunc(selecting, func(a, b policyOf) int {
		if egress.Before(egress.Rank{Priority: a.priority, Created: a.created, UID: a.uid},
			egress.Rank{Priority: b.priority, Created: b.created, UID: b.uid}) {
			return -1
		}
		return 1
	})
	for i := range selecting {
		p := &selecting[i]
		v := podViewPolicy{Policy: p.ref.String(), Priority: p.priority, FailurePolicy: p.spec.FailurePolicy,
			Include: destinationStrings(p.spec.Destinations.Include), Exclude: destinationStrings(p.spec.Destinations.Exclude)}
		for ep, addr := range policyEndpoints(p) {
			a := podViewAddress{Address: addr}
			for _, s := range nodeSlices {
				if s.Endpoints == ep {
					a.Ports, a.State = slicePorts(s), s.State
				}
			}
			v.Addresses = append(v.Addresses, a)
		}
		sort.Slice(v.Addresses, func(i, j int) bool { return v.Addresses[i].Address < v.Addresses[j].Address })
		r.Policies = append(r.Policies, v)
	}
	if len(r.Policies) == 0 && len(r.Excluded) == 0 {
		r.Notes = append(r.Notes, "no policy selects this pod: its traffic takes the CNI's normal path")
	}
	return r, nil
}

func renderPodView(out io.Writer, r *podView) {
	w := tableWriter(out)
	fmt.Fprintf(w, "Pod:\t%s on %s\n", r.Pod, r.Node)
	_ = w.Flush()
	if len(r.Policies) > 0 {
		fmt.Fprintln(out, "Policies selecting it, highest rank first (for each destination, the first that covers it wins):")
	}
	for _, p := range r.Policies {
		fmt.Fprintf(out, "  %s  priority %d, failurePolicy %s\n", p.Policy, p.Priority, orDash(p.FailurePolicy))
		fmt.Fprintf(out, "    include: %s\n", strings.Join(p.Include, "; "))
		if len(p.Exclude) > 0 {
			fmt.Fprintf(out, "    exclude: %s\n", strings.Join(p.Exclude, "; "))
		}
		for _, a := range p.Addresses {
			if a.Ports == "" {
				fmt.Fprintf(out, "    address %s: no slice on %s\n", a.Address, r.Node)
				continue
			}
			fmt.Fprintf(out, "    address %s: ports %s on %s (%s)\n", a.Address, a.Ports, r.Node, a.State)
		}
	}
	for _, e := range r.Excluded {
		fmt.Fprintf(out, "Excluded by %s: %s\n", e.Policy, e.Reason)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(out, "Note: %s\n", n)
	}
}
