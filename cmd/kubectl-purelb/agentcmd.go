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
	"os"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

// annotationInstance on a node's Lease is the UID of the agent pod that
// holds it.
const annotationInstance = "purelb.io/instance"

func newAgentCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Restart PureLB's components",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(newAgentRestartCmd(flags))
	return cmd
}

func newAgentRestartCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	opts := mutateOpts{errOut: os.Stderr}
	var node string
	var all, allocator bool
	cmd := &cobra.Command{
		Use:   "restart (--node <node> | --all | --allocator)",
		Short: "Restart node agents or the allocator, and wait until each is working again",
		Long: `Delete a node's lbnodeagent pod and wait until the DaemonSet's new pod is
Ready, holds the node's Lease, and has every BGP session it had established
again. --all restarts every node's agent, one node at a time, and stops at the
first that doesn't recover. --allocator deletes the allocator's pod and waits
for the new one to be Ready.

The agent's readiness only says its caches have synced, which is why this
waits for the Lease and BGP as well. The node's addresses move to other nodes
while it restarts, and back when the election returns them. --timeout applies
to each node.`,
		Example: `  kubectl purelb agent restart --node node-a
  kubectl purelb agent restart --all --yes
  kubectl purelb agent restart --allocator`,
		RunE: func(cmd *cobra.Command, args []string) error {
			n := 0
			for _, set := range []bool{node != "", all, allocator} {
				if set {
					n++
				}
			}
			if n != 1 {
				return fmt.Errorf("give exactly one of --node, --all or --allocator")
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			isTTY := term.IsTerminal(int(os.Stdin.Fd()))
			if allocator {
				return runAllocatorRestart(cmd.Context(), c, os.Stdout, opts)
			}
			return runAgentRestart(cmd.Context(), c, os.Stdin, os.Stdout, isTTY, node, opts)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Restart this node's agent")
	cmd.Flags().BoolVar(&all, "all", false, "Restart every node's agent, one at a time")
	cmd.Flags().BoolVar(&allocator, "allocator", false, "Restart the allocator")
	opts.addFlags(cmd, 3*time.Minute)
	return cmd
}

// runAgentRestart restarts node's agent, or every node's when node is "".
func runAgentRestart(ctx context.Context, c *clients, in io.Reader, out io.Writer, isTTY bool,
	node string, opts mutateOpts) error {
	pods, err := agentPods(ctx, c)
	if err != nil {
		return err
	}
	nodes := sortedKeys(pods)
	if node != "" {
		if pods[node] == nil {
			return fmt.Errorf("no running lbnodeagent on node %s", node)
		}
		nodes = []string{node}
	}
	fmt.Fprintf(out, "Restart the agent on %d node(s), one at a time:\n", len(nodes))
	for _, n := range nodes {
		fmt.Fprintf(out, "  %s  %s\n", n, pods[n].Name)
	}
	if opts.dryRun {
		fmt.Fprintln(out, "Dry run: nothing changed.")
		return nil
	}
	if err := opts.confirm(in, out, isTTY, len(nodes), "nodes' agents"); err != nil {
		return err
	}
	for _, n := range nodes {
		if err := restartNodeAgent(ctx, c, out, pods[n], opts); err != nil {
			return fmt.Errorf("%s: %w; stopped before the remaining nodes", n, err)
		}
	}
	return nil
}

func restartNodeAgent(ctx context.Context, c *clients, out io.Writer, old *v1.Pod, opts mutateOpts) error {
	node := old.Spec.NodeName
	// The sessions to wait for: those established before the restart.
	var peers []gobgpPeer
	if hasContainer(old, "k8gobgp") {
		all, err := gobgpPeers(ctx, c, old)
		if err != nil {
			// gobgp has no socket until a BGPConfiguration is applied:
			// then there is no session to wait for.
			opts.debugf("%s: BGP sessions not read, not waited for: %v", node, err)
		}
		for _, p := range all {
			if p.Established {
				peers = append(peers, p)
			}
		}
	}

	start := time.Now()
	opts.debugf("DELETE pods %s/%s", old.Namespace, old.Name)
	if err := c.core.CoreV1().Pods(old.Namespace).Delete(ctx, old.Name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("deleting %s: %w", old.Name, err)
	}

	var pod *v1.Pod
	if err := waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
		pods, err := agentPods(ctx, c)
		if err != nil {
			return false, err
		}
		pod = pods[node]
		return pod != nil && pod.UID != old.UID && podReady(pod), nil
	}); err != nil {
		return fmt.Errorf("new agent pod not Ready: %w", err)
	}
	ready := time.Since(start)

	if err := waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
		return leaseHeldBy(ctx, c, node, pod.UID)
	}); err != nil {
		return fmt.Errorf("%s doesn't hold the node's Lease: %w", pod.Name, err)
	}
	lease := time.Since(start)

	bgp := "no BGP sessions"
	if len(peers) > 0 {
		if err := waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
			now, err := gobgpPeers(ctx, c, pod)
			if err != nil {
				opts.debugf("%s: %v", node, err) // the new sidecar may not be serving yet
				return false, nil
			}
			for _, p := range peers {
				if q := findPeer(now, p.Address); q == nil || !q.Established {
					return false, nil
				}
			}
			return true, nil
		}); err != nil {
			return fmt.Errorf("BGP sessions not established again: %w", err)
		}
		bgp = fmt.Sprintf("%d BGP session(s) established at %s", len(peers), round(time.Since(start)))
	}
	fmt.Fprintf(out, "%s: %s -> %s: Ready at %s, Lease held at %s, %s\n",
		node, old.Name, pod.Name, round(ready), round(lease), bgp)
	return nil
}

// leaseHeldBy reports whether node's Lease names the pod with uid and has
// been renewed within its duration.
func leaseHeldBy(ctx context.Context, c *clients, node string, uid types.UID) (bool, error) {
	l, err := c.core.CoordinationV1().Leases(purelbNamespace).Get(ctx, leasePrefix+node, metav1.GetOptions{})
	if err != nil {
		return false, nil // gone while the old agent withdrew; the new one recreates it
	}
	if l.Annotations[annotationInstance] != string(uid) || l.Spec.RenewTime == nil || l.Spec.LeaseDurationSeconds == nil {
		return false, nil
	}
	return time.Since(l.Spec.RenewTime.Time) < time.Duration(*l.Spec.LeaseDurationSeconds)*time.Second, nil
}

func runAllocatorRestart(ctx context.Context, c *clients, out io.Writer, opts mutateOpts) error {
	pods, err := c.core.CoreV1().Pods(purelbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing pods in %s: %w", purelbNamespace, err)
	}
	old := categorizePureLBPods(pods).allocator
	if len(old) == 0 {
		return fmt.Errorf("no allocator pod in %s", purelbNamespace)
	}
	fmt.Fprintln(out, "Restart the allocator:")
	for _, p := range old {
		fmt.Fprintf(out, "  %s\n", p.Name)
	}
	if opts.dryRun {
		fmt.Fprintln(out, "Dry run: nothing changed.")
		return nil
	}
	start := time.Now()
	gone := map[types.UID]bool{}
	for _, p := range old {
		gone[p.UID] = true
		opts.debugf("DELETE pods %s/%s", p.Namespace, p.Name)
		if err := c.core.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{}); err != nil {
			return fmt.Errorf("deleting %s: %w", p.Name, err)
		}
	}
	var ready *v1.Pod
	if err := waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
		pods, err := c.core.CoreV1().Pods(purelbNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		for _, p := range categorizePureLBPods(pods).allocator {
			if !gone[p.UID] && p.DeletionTimestamp == nil && podReady(&p) {
				ready = &p
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("new allocator pod not Ready: %w", err)
	}
	fmt.Fprintf(out, "allocator: %s -> %s: Ready at %s\n", old[0].Name, ready.Name, round(time.Since(start)))
	return nil
}

func podReady(p *v1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == v1.PodReady {
			return c.Status == v1.ConditionTrue
		}
	}
	return false
}

func round(d time.Duration) time.Duration { return d.Round(100 * time.Millisecond) }
