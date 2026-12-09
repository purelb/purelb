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
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	"purelb.io/internal/egress"
	"purelb.io/internal/egress/diagreport"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// --- egress opt-out / opt-in ---

func newEgressOptCmd(flags *genericclioptions.ConfigFlags, out bool) *cobra.Command {
	opts := mutateOpts{errOut: os.Stderr}
	var selector string
	use, short, long := "opt-in", "Put pods opted out of egress back in",
		`Remove purelb.io/egress from pods, and wait until each policy that left them
out for it selects them again.`
	if out {
		use, short, long = "opt-out", "Take pods out of egress",
			`Annotate pods purelb.io/egress: "false", and wait until each policy that
honours it (optOut: Allowed, an Egress's default) no longer selects them. A
policy with optOut: Denied, a ClusterEgress's default, ignores the annotation
and keeps selecting the pod; a pod that only such policies select is refused.

The annotation is on the pod: a replacement its controller creates doesn't
carry it. To keep a workload out, put it in the pod template.`
	}
	cmd := &cobra.Command{
		Use:   use + " (<namespace/pod>... | <namespace> -l <selector>)",
		Short: short,
		Long:  long,
		Example: fmt.Sprintf(`  kubectl purelb egress %[1]s shop/client-0
  kubectl purelb egress %[1]s shop -l app=batch --yes`, use),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || (selector != "" && len(args) != 1) {
				return fmt.Errorf("give pods as namespace/name, or one namespace and -l")
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			pods, err := optPods(cmd.Context(), c, args, selector)
			if err != nil {
				return err
			}
			return runEgressOpt(cmd.Context(), c, os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())), pods, out, opts)
		},
	}
	cmd.Flags().StringVarP(&selector, "selector", "l", "", "Label selector for pods in the namespace")
	opts.addFlags(cmd, 60*time.Second)
	return cmd
}

// optPods resolves the pods named, or the namespace and selector.
func optPods(ctx context.Context, c *clients, args []string, selector string) ([]*v1.Pod, error) {
	if selector != "" {
		if strings.Contains(args[0], "/") {
			return nil, fmt.Errorf("with -l, give the namespace alone")
		}
		list, err := c.core.CoreV1().Pods(args[0]).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return nil, fmt.Errorf("listing pods: %w", err)
		}
		if len(list.Items) == 0 {
			return nil, fmt.Errorf("no pods in %s match %s", args[0], selector)
		}
		var pods []*v1.Pod
		for i := range list.Items {
			pods = append(pods, &list.Items[i])
		}
		return pods, nil
	}
	var pods []*v1.Pod
	for _, a := range args {
		ns, name, ok := strings.Cut(a, "/")
		if !ok {
			return nil, fmt.Errorf("%q: give the pod as namespace/name", a)
		}
		p, err := c.core.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("getting %s: %w", a, err)
		}
		pods = append(pods, p)
	}
	return pods, nil
}

// honoursOptOut is whether a policy leaves out pods that opt out: an
// Egress's optOut defaults to Allowed, a ClusterEgress's to Denied.
func honoursOptOut(p *policyOf) bool {
	if p.optOut == "" {
		return p.ref.Kind == egress.KindEgress
	}
	return p.optOut == "Allowed"
}

// optedOutOf reports whether the policy lists the pod as excluded for
// opting out.
func optedOutOf(p *policyOf, pod *v1.Pod) bool {
	for _, e := range p.status.ExcludedPods {
		ns := e.Namespace
		if ns == "" {
			ns = p.ref.Namespace
		}
		if ns == pod.Namespace && e.Pod == pod.Name && e.Reason == egress.ExcludedOptedOut {
			return true
		}
	}
	return false
}

// optChange is one pod's change: the policies it waits on.
type optChange struct {
	pod   *v1.Pod
	waits []policyOf
}

func runEgressOpt(ctx context.Context, c *clients, in io.Reader, out io.Writer, isTTY bool,
	pods []*v1.Pod, optOut bool, opts mutateOpts) error {
	policies, err := allPolicies(ctx, c)
	if err != nil {
		return err
	}
	members, err := membersByName(ctx, c)
	if err != nil {
		return err
	}
	var changes []optChange
	for _, pod := range pods {
		key := pod.Namespace + "/" + pod.Name
		opted := pod.Annotations[purelbv2.EgressOptOutAnnotation] == "false"
		if optOut == opted {
			fmt.Fprintf(out, "%s: already opted %s\n", key, map[bool]string{true: "out", false: "in"}[optOut])
			continue
		}
		ch := optChange{pod: pod}
		var lines []string
		truncated := false
		for i := range policies {
			p := &policies[i]
			selected := selectsPod(members, *p, pod)
			switch {
			case optOut && selected && honoursOptOut(p):
				lines = append(lines, p.ref.String()+": stops selecting it")
				ch.waits = append(ch.waits, *p)
			case optOut && selected:
				lines = append(lines, p.ref.String()+": optOut Denied, keeps selecting it")
			case !optOut && optedOutOf(p, pod):
				lines = append(lines, p.ref.String()+": selects it again")
				ch.waits = append(ch.waits, *p)
			case !optOut && p.status.ExcludedPodsTruncated > 0:
				truncated = true
			}
		}
		if optOut && len(ch.waits) == 0 {
			if len(lines) == 0 {
				return fmt.Errorf("%s: no policy selects it: nothing to opt out of", key)
			}
			return fmt.Errorf("%s: every policy selecting it has optOut Denied, which ignores the annotation: %s",
				key, strings.Join(lines, "; "))
		}
		fmt.Fprintf(out, "%s on %s:\n", key, orDash(pod.Spec.NodeName))
		for _, l := range lines {
			fmt.Fprintf(out, "  %s\n", l)
		}
		if !optOut && len(ch.waits) == 0 {
			if truncated {
				fmt.Fprintln(out, "  a policy's excluded pods are truncated: its selection is not waited for")
			} else {
				fmt.Fprintln(out, "  no policy lists it as opted out")
			}
		}
		if optOut && len(pod.OwnerReferences) > 0 {
			fmt.Fprintf(out, "  owned by %s %s: a replacement pod won't carry the annotation\n",
				pod.OwnerReferences[0].Kind, pod.OwnerReferences[0].Name)
		}
		changes = append(changes, ch)
	}
	if len(changes) == 0 {
		return nil
	}
	if opts.dryRun {
		fmt.Fprintln(out, "Dry run: nothing changed.")
		return nil
	}
	if err := opts.confirm(in, out, isTTY, len(changes), "pods"); err != nil {
		return err
	}

	var value any // null removes the annotation
	if optOut {
		value = "false"
	}
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{purelbv2.EgressOptOutAnnotation: value}}})
	start := time.Now()
	for _, ch := range changes {
		opts.debugf("PATCH pods %s/%s %s", ch.pod.Namespace, ch.pod.Name, patch)
		if _, err := c.core.CoreV1().Pods(ch.pod.Namespace).Patch(ctx, ch.pod.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("annotating %s/%s: %w", ch.pod.Namespace, ch.pod.Name, err)
		}
	}
	// Wait until the members say so; the pod's UID is unchanged.
	pending := func(m map[string]*purelbv2.EgressMembers) []string {
		var left []string
		for _, ch := range changes {
			for _, p := range ch.waits {
				if selectsPod(m, p, ch.pod) == optOut {
					left = append(left, ch.pod.Namespace+"/"+ch.pod.Name+" in "+p.ref.String())
				}
			}
		}
		return left
	}
	var left []string
	err = waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
		m, err := membersByName(ctx, c)
		if err != nil {
			return false, err
		}
		left = pending(m)
		return len(left) == 0, nil
	})
	if err != nil {
		return fmt.Errorf("%w; waiting on: %s", err, strings.Join(left, ", "))
	}
	fmt.Fprintf(out, "Done in %s: annotation %s, policies' members updated.\n", round(time.Since(start)),
		map[bool]string{true: "set", false: "removed"}[optOut])
	return nil
}

func membersByName(ctx context.Context, c *clients) (map[string]*purelbv2.EgressMembers, error) {
	list, err := listTyped[purelbv2.EgressMembers](ctx, c, gvrEgressMembers, purelbNamespace)
	if err != nil {
		return nil, err
	}
	m := map[string]*purelbv2.EgressMembers{}
	for i := range list {
		m[list[i].Name] = &list[i]
	}
	return m, nil
}

// --- egress enable / disable ---

// readNodeChecks reads one node's checks through its agent; replaced in
// tests.
var readNodeChecks = func(ctx context.Context, c *clients, pod *v1.Pod) (diagreport.NodeChecks, error) {
	rep, err := runDiag(ctx, c, pod)
	if err != nil {
		return diagreport.NodeChecks{}, err
	}
	return rep.Checks, nil
}

func newEgressEnableCmd(flags *genericclioptions.ConfigFlags, enable bool) *cobra.Command {
	opts := mutateOpts{errOut: os.Stderr}
	var agent string
	use, short, long := "disable", "Turn egress off on the nodes that take it from an LBNodeAgent",
		`Set spec.egress.enabled: false on the LBNodeAgent, and wait until each node that
takes its egress settings from it reports its egress removed (status.programmed
empty). A node that doesn't finish is listed: kubectl purelb egress cleanup
--node removes egress from it without its agent. An LBNodeAgent without an
egress block gets one, which turns egress off on the nodes it selects.`
	if enable {
		use, short, long = "enable", "Turn egress on on the nodes that take it from an LBNodeAgent",
			`Run the node checks validate --live runs, through each agent, on the nodes
that would take their egress settings from the LBNodeAgent, and refuse if any
fails. Then set spec.egress.enabled: true and wait until each of those nodes
reports egress programmed and DatapathReady. An LBNodeAgent without an egress
block gets one, with the defaults. Needs create on pods/exec for the checks.`
	}
	cmd := &cobra.Command{
		Use:     use + " --lbnodeagent <name>",
		Short:   short,
		Long:    long,
		Example: fmt.Sprintf(`  kubectl purelb egress %s --lbnodeagent default --dry-run`, use),
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if agent == "" {
				return fmt.Errorf("give --lbnodeagent")
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			return runEgressEnable(cmd.Context(), c, os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())), agent, enable, opts)
		},
	}
	cmd.Flags().StringVar(&agent, "lbnodeagent", "", "The LBNodeAgent, in the PureLB namespace")
	opts.addFlags(cmd, 5*time.Minute)
	return cmd
}

// egressNodesOf are the nodes that take their egress settings from the
// agent named, once it has an egress block.
func egressNodesOf(agents []*purelbv2.LBNodeAgent, name string, nodes []v1.Node) []string {
	var out []string
	for _, n := range nodes {
		for _, a := range purelbv2.AgentsForNode(agents, n.Labels) {
			if a.Name == name {
				out = append(out, n.Name)
			}
			if a.Name == name || a.Spec.Egress != nil {
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

func runEgressEnable(ctx context.Context, c *clients, in io.Reader, out io.Writer, isTTY bool,
	name string, enable bool, opts mutateOpts) error {
	list, err := c.dynamic.Resource(gvrLBNodeAgents).Namespace(purelbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing LBNodeAgents: %w", err)
	}
	agents := decodeLBNodeAgents(list)
	var target *purelbv2.LBNodeAgent
	for _, a := range agents {
		if a.Name == name {
			target = a
		}
	}
	if target == nil {
		return fmt.Errorf("no LBNodeAgent %s in %s", name, purelbNamespace)
	}
	nodeList, err := c.core.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing nodes: %w", err)
	}
	nodes := egressNodesOf(agents, name, nodeList.Items)
	if len(nodes) == 0 {
		return fmt.Errorf("no node takes its egress settings from LBNodeAgent %s", name)
	}
	state := map[bool]string{true: "on", false: "off"}[enable]
	fmt.Fprintf(out, "Turn egress %s on %d node(s), from LBNodeAgent %s: %s\n", state, len(nodes), name, strings.Join(nodes, ", "))
	if target.Spec.Egress != nil && target.Spec.Egress.Enabled == enable {
		fmt.Fprintf(out, "LBNodeAgent %s already has egress %s: nothing to change; waiting for the nodes.\n", name, state)
	} else {
		if enable {
			if err := enableChecks(ctx, c, out, nodes); err != nil {
				return err
			}
		}
		if opts.dryRun {
			fmt.Fprintln(out, "Dry run: nothing changed.")
			return nil
		}
		if err := opts.confirm(in, out, isTTY, len(nodes), "nodes' egress"); err != nil {
			return err
		}
		patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"egress": map[string]any{"enabled": enable}}})
		opts.debugf("PATCH lbnodeagents %s/%s %s", purelbNamespace, name, patch)
		if _, err := c.dynamic.Resource(gvrLBNodeAgents).Namespace(purelbNamespace).Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("patching LBNodeAgent %s: %w", name, err)
		}
	}

	start := time.Now()
	done := map[string]time.Duration{}
	err = waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
		states, err := listTyped[purelbv2.EgressNodeState](ctx, c, gvrEgressNodeStates, "")
		if err != nil {
			return false, err
		}
		byNode := map[string]*purelbv2.EgressNodeState{}
		for i := range states {
			byNode[states[i].Name] = &states[i]
		}
		for _, n := range nodes {
			if _, ok := done[n]; ok {
				continue
			}
			st := byNode[n]
			if enable && st != nil && st.Status.Programmed != "" && apimeta.IsStatusConditionTrue(st.Status.Conditions, "DatapathReady") ||
				!enable && (st == nil || st.Status.Programmed == "") {
				done[n] = time.Since(start)
				fmt.Fprintf(out, "  %s: egress %s at %s\n", n, map[bool]string{true: "programmed and DatapathReady", false: "removed"}[enable], round(done[n]))
			}
		}
		return len(done) == len(nodes), nil
	})
	if err != nil {
		var left []string
		for _, n := range nodes {
			if _, ok := done[n]; !ok {
				left = append(left, n)
			}
		}
		if !enable {
			return fmt.Errorf("%w: egress not removed on %s: kubectl purelb egress cleanup --node <node> removes it without the agent",
				err, strings.Join(left, ", "))
		}
		return fmt.Errorf("%w: egress not ready on %s: see kubectl purelb egress nodes", err, strings.Join(left, ", "))
	}
	return nil
}

// enableChecks runs the node checks on the nodes' agents, and refuses on a
// FAIL or a node it can't read.
func enableChecks(ctx context.Context, c *clients, out io.Writer, nodes []string) error {
	pods, err := listAndCategorizePureLBPods(ctx, c)
	if err != nil {
		return err
	}
	byNode := map[string]v1.Pod{}
	for _, p := range agentPerNode(pods.lbnodeagent) {
		byNode[p.Spec.NodeName] = p
	}
	states, err := listTyped[purelbv2.EgressNodeState](ctx, c, gvrEgressNodeStates, "")
	if err != nil {
		return err
	}
	probed := map[string]bool{}
	for i := range states {
		probed[states[i].Name] = apimeta.IsStatusConditionTrue(states[i].Status.Conditions, "DatapathCompatible")
	}
	var failed []string
	for _, n := range nodes {
		p, ok := byNode[n]
		if !ok {
			failed = append(failed, n+": no agent pod")
			continue
		}
		nc, err := readNodeChecks(ctx, c, &p)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: can't read the node: %v", n, err))
			continue
		}
		for _, r := range nodeChecks(n, nc, probed[n]) {
			fmt.Fprintf(out, "  %s  %s\n", r.Status, r.Message)
			if r.Status == "FAIL" {
				failed = append(failed, r.Message)
			}
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("refused, nothing changed: %s", strings.Join(failed, "; "))
	}
	return nil
}

// --- egress release-quarantine ---

func newEgressReleaseQuarantineCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	opts := mutateOpts{errOut: os.Stderr}
	cmd := &cobra.Command{
		Use:   "release-quarantine <address>...",
		Short: "Free quarantined egress addresses before their quarantine ends",
		Long: `End the quarantine of addresses a deleted policy held, so the allocator
releases them to their pool now: it sets the quarantined EgressEndpoints'
spec.until to now, and waits until the allocator has released each address
and deleted its EgressEndpoints.

Quarantine keeps an address off other policies for the group's
releaseQuarantine, so that a partner who allow-listed it doesn't see another
workload's traffic from it too soon. This always asks first, or takes --yes.`,
		Example: `  kubectl purelb egress release-quarantine 192.0.2.10 2001:db8::10`,
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			return runReleaseQuarantine(cmd.Context(), c, os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())), args, opts)
		},
	}
	opts.addFlags(cmd, 60*time.Second)
	return cmd
}

func runReleaseQuarantine(ctx context.Context, c *clients, in io.Reader, out io.Writer, isTTY bool,
	addrs []string, opts mutateOpts) error {
	eps, err := listTyped[purelbv2.EgressEndpoints](ctx, c, gvrEgressEndpoints, purelbNamespace)
	if err != nil {
		return err
	}
	var targets []purelbv2.EgressEndpoints
	for _, a := range addrs {
		want, err := netip.ParseAddr(a)
		if err != nil {
			return fmt.Errorf("%q isn't an IP address", a)
		}
		found := false
		for _, ep := range eps {
			got, err := netip.ParseAddr(ep.Spec.Address)
			if err == nil && got == want && ep.Spec.State == "Quarantined" {
				targets = append(targets, ep)
				found = true
			}
		}
		if !found {
			return fmt.Errorf("%s: no quarantined EgressEndpoints holds it", a)
		}
	}
	w := tableWriter(out)
	fmt.Fprintln(w, "ADDRESS\tPOLICY\tGROUP\tQUARANTINED UNTIL\tENDPOINTS")
	for _, ep := range targets {
		ref := egress.PolicyRef{Kind: ep.Labels[egress.LabelKind], Namespace: ep.Labels[egress.LabelNamespace], Name: ep.Labels[egress.LabelName]}
		until := "-"
		if ep.Spec.Until != nil {
			until = ep.Spec.Until.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", ep.Spec.Address, ref, ep.Spec.ServiceGroup, until, ep.Name)
	}
	_ = w.Flush()
	if opts.dryRun {
		fmt.Fprintln(out, "Dry run: nothing changed.")
		return nil
	}
	if err := opts.confirmAny(in, out, isTTY, len(targets), "quarantined addresses: they can go to another policy at once"); err != nil {
		return err
	}
	start := time.Now()
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"until": start.UTC().Format(time.RFC3339)}})
	res := c.dynamic.Resource(gvrEgressEndpoints).Namespace(purelbNamespace)
	for _, ep := range targets {
		opts.debugf("PATCH egressendpoints %s/%s %s", purelbNamespace, ep.Name, patch)
		if _, err := res.Patch(ctx, ep.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("patching %s: %w", ep.Name, err)
		}
	}
	released := map[string]bool{}
	err = waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
		for _, ep := range targets {
			if released[ep.Name] {
				continue
			}
			_, err := res.Get(ctx, ep.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				released[ep.Name] = true
				fmt.Fprintf(out, "  %s: released at %s\n", ep.Spec.Address, round(time.Since(start)))
			} else if err != nil {
				return false, err
			}
		}
		return len(released) == len(targets), nil
	})
	if err != nil {
		return fmt.Errorf("%w: the allocator hasn't released them all: see its log (op egressRelease)", err)
	}
	return nil
}
