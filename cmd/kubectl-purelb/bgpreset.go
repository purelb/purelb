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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

// waitPoll is how often the agent and BGP commands check for their result.
var waitPoll = time.Second

// gobgpEstablished is gobgp's SessionState for an established session.
const gobgpEstablished = 6

// gobgpPeer is one BGP neighbor as gobgp reports it, read live: k8gobgp
// writes BGPNodeStatus only on its heartbeat (60 s by default), too late
// to see a session come back.
type gobgpPeer struct {
	Address     string
	Established bool
	UpSince     int64 // Unix seconds the session came up
}

// gobgpRun runs gobgp in a pod's k8gobgp container. A variable, so tests
// can stand in for exec.
var gobgpRun = func(ctx context.Context, c *clients, pod *v1.Pod, args ...string) ([]byte, error) {
	var out, errOut bytes.Buffer
	cmd := append([]string{"gobgp", "--target", "unix:///var/run/gobgp/gobgp.sock"}, args...)
	if err := execContainer(ctx, c, pod, "k8gobgp", cmd, &out, &errOut); err != nil {
		return nil, fmt.Errorf("gobgp %s on %s: %w %s", strings.Join(args, " "), pod.Spec.NodeName, err,
			strings.TrimSpace(errOut.String()))
	}
	return out.Bytes(), nil
}

func gobgpPeers(ctx context.Context, c *clients, pod *v1.Pod) ([]gobgpPeer, error) {
	out, err := gobgpRun(ctx, c, pod, "neighbor", "-j")
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Conf struct {
			NeighborAddress string `json:"neighbor_address"`
		} `json:"conf"`
		State struct {
			SessionState int `json:"session_state"`
		} `json:"state"`
		Timers struct {
			State struct {
				Uptime struct {
					Seconds int64 `json:"seconds"`
				} `json:"uptime"`
			} `json:"state"`
		} `json:"timers"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("reading gobgp's neighbors on %s: %w", pod.Spec.NodeName, err)
	}
	peers := make([]gobgpPeer, 0, len(raw))
	for _, r := range raw {
		peers = append(peers, gobgpPeer{
			Address:     r.Conf.NeighborAddress,
			Established: r.State.SessionState == gobgpEstablished,
			UpSince:     r.Timers.State.Uptime.Seconds,
		})
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].Address < peers[j].Address })
	return peers, nil
}

func findPeer(peers []gobgpPeer, addr string) *gobgpPeer {
	for i := range peers {
		if peers[i].Address == addr {
			return &peers[i]
		}
	}
	return nil
}

// agentPods are the running lbnodeagent pods by node, read fresh (not from
// the API server's cache), without pods being deleted.
func agentPods(ctx context.Context, c *clients) (map[string]*v1.Pod, error) {
	pods, err := c.core.CoreV1().Pods(purelbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing pods in %s: %w", purelbNamespace, err)
	}
	out := map[string]*v1.Pod{}
	for _, p := range categorizePureLBPods(pods).lbnodeagent {
		if p.DeletionTimestamp == nil && p.Status.Phase == v1.PodRunning {
			out[p.Spec.NodeName] = &p
		}
	}
	return out, nil
}

func hasContainer(pod *v1.Pod, name string) bool {
	for _, c := range pod.Spec.Containers {
		if c.Name == name {
			return true
		}
	}
	return false
}

func newBGPResetCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	opts := mutateOpts{errOut: os.Stderr}
	var node, neighbor string
	var all, soft bool
	cmd := &cobra.Command{
		Use:   "reset (--node <node> | --all) [--neighbor <address>] [--soft]",
		Short: "Reset BGP sessions and wait until they're established again",
		Long: `Reset a node's BGP sessions with gobgp, in its k8gobgp sidecar: every
neighbor, or only --neighbor. A reset drops the session and waits until it is
established again. --soft asks the peer to resend its routes and sends ours
again (a route refresh) without dropping the session.

Session state is read live from gobgp, so it needs create on pods/exec in the
PureLB namespace.`,
		Example: `  kubectl purelb bgp reset --node node-a
  kubectl purelb bgp reset --all --neighbor 192.0.2.1 --soft`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if (node == "") == !all {
				return fmt.Errorf("give exactly one of --node or --all")
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			return runBGPReset(cmd.Context(), c, os.Stdin, os.Stdout, term.IsTerminal(int(os.Stdin.Fd())),
				node, neighbor, soft, opts)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Only this node")
	cmd.Flags().BoolVar(&all, "all", false, "Every node")
	cmd.Flags().StringVar(&neighbor, "neighbor", "", "Only this neighbor address")
	cmd.Flags().BoolVar(&soft, "soft", false, "Route refresh, without dropping the session")
	opts.addFlags(cmd, 3*time.Minute)
	return cmd
}

type bgpResetTarget struct {
	pod    *v1.Pod
	before gobgpPeer
}

func runBGPReset(ctx context.Context, c *clients, in io.Reader, out io.Writer, isTTY bool,
	node, neighbor string, soft bool, opts mutateOpts) error {
	pods, err := agentPods(ctx, c)
	if err != nil {
		return err
	}
	var nodes []string
	if node != "" {
		if pods[node] == nil {
			return fmt.Errorf("no running lbnodeagent on node %s", node)
		}
		nodes = []string{node}
	} else {
		nodes = sortedKeys(pods)
	}

	var targets []bgpResetTarget
	for _, n := range nodes {
		pod := pods[n]
		if !hasContainer(pod, "k8gobgp") {
			fmt.Fprintf(out, "%s: no k8gobgp sidecar, skipped\n", n)
			continue
		}
		peers, err := gobgpPeers(ctx, c, pod)
		if err != nil {
			return err
		}
		opts.debugf("%s: neighbors %+v", n, peers)
		for _, p := range peers {
			if neighbor == "" || p.Address == neighbor {
				targets = append(targets, bgpResetTarget{pod: pod, before: p})
			}
		}
	}
	if len(targets) == 0 {
		if neighbor != "" {
			return fmt.Errorf("no node has neighbor %s", neighbor)
		}
		fmt.Fprintln(out, "No BGP neighbors: nothing to do")
		return nil
	}

	what := "Reset"
	if soft {
		what = "Soft reset"
	}
	fmt.Fprintf(out, "%s %d session(s):\n", what, len(targets))
	for _, t := range targets {
		fmt.Fprintf(out, "  %s  %s  %s\n", t.pod.Spec.NodeName, t.before.Address, sessionState(t.before))
	}
	if opts.dryRun {
		fmt.Fprintln(out, "Dry run: nothing changed.")
		return nil
	}
	if err := opts.confirm(in, out, isTTY, len(targets), "BGP sessions"); err != nil {
		return err
	}

	w := tableWriter(out)
	fmt.Fprintln(w, "NODE\tNEIGHBOR\tBEFORE\tAFTER\tRESULT")
	var failed []string
	for _, t := range targets {
		n, addr := t.pod.Spec.NodeName, t.before.Address
		verb := "reset"
		if soft {
			verb = "softreset"
		}
		opts.debugf("%s: gobgp neighbor %s %s", n, addr, verb)
		start := time.Now()
		if _, err := gobgpRun(ctx, c, t.pod, "neighbor", addr, verb); err != nil {
			fmt.Fprintf(w, "%s\t%s\t%s\t\tfailed\n", n, addr, sessionState(t.before))
			failed = append(failed, err.Error())
			continue
		}
		// A reset drops the session: wait for one that came up after it.
		// A soft reset keeps it: check it is still up.
		var now *gobgpPeer
		err := waitFor(ctx, opts.timeout, waitPoll, func() (bool, error) {
			peers, err := gobgpPeers(ctx, c, t.pod)
			if err != nil {
				return false, err
			}
			now = findPeer(peers, addr)
			return now != nil && now.Established && (soft || now.UpSince != t.before.UpSince), nil
		})
		after := "gone"
		if now != nil {
			after = sessionState(*now)
		}
		if err != nil {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\tnot established %s\n", n, addr, sessionState(t.before), after, err)
			failed = append(failed, fmt.Sprintf("%s %s: not established: %v", n, addr, err))
			continue
		}
		result := "established again after " + time.Since(start).Round(100*time.Millisecond).String()
		if soft {
			result = "refreshed, session kept"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", n, addr, sessionState(t.before), after, result)
	}
	w.Flush()
	if len(failed) > 0 {
		return fmt.Errorf("%s", strings.Join(failed, "; "))
	}
	return nil
}

func sessionState(p gobgpPeer) string {
	if !p.Established {
		return "not established"
	}
	return "up since " + time.Unix(p.UpSince, 0).UTC().Format(time.RFC3339)
}
