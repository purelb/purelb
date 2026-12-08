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
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

func restartPod(node, name string, containers ...string) *v1.Pod {
	p := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "purelb-system", Name: name, UID: types.UID("uid-" + name)},
		Spec:       v1.PodSpec{NodeName: node},
		Status: v1.PodStatus{Phase: v1.PodRunning,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}}},
	}
	for _, c := range containers {
		p.Spec.Containers = append(p.Spec.Containers, v1.Container{Name: c})
	}
	return p
}

func heldLease(node string, uid types.UID) *coordinationv1.Lease {
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "purelb-system", Name: leasePrefix + node,
			Annotations: map[string]string{annotationInstance: string(uid)}},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To(node), LeaseDurationSeconds: ptr.To(int32(10)),
			RenewTime: ptr.To(metav1.NewMicroTime(time.Now()))},
	}
}

// fakeGoBGP stands in for gobgp in every pod: one neighbor per node, which a
// reset takes down and brings back up with a later up-since time.
type fakeGoBGP struct {
	mu    sync.Mutex
	up    map[string]int64 // node -> up-since; 0: not established
	calls []string
}

func (f *fakeGoBGP) run(_ context.Context, _ *clients, pod *v1.Pod, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	node := pod.Spec.NodeName
	f.calls = append(f.calls, node+": "+strings.Join(args, " "))
	if len(args) == 3 && args[2] == "reset" {
		f.up[node] = 0
		return nil, nil
	}
	if len(args) == 3 && args[2] == "softreset" {
		return nil, nil
	}
	up, state := f.up[node], 6
	if up == 0 {
		state = 1
		f.up[node] = 2000 // established on the next read
	}
	return []byte(fmt.Sprintf(`[{"conf":{"neighbor_address":"2001:db8::1"},"state":{"session_state":%d},"timers":{"state":{"uptime":{"seconds":%d}}}}]`, state, up)), nil
}

func withFakeGoBGP(t *testing.T, up map[string]int64) *fakeGoBGP {
	f := &fakeGoBGP{up: up}
	prevRun, prevPoll := gobgpRun, waitPoll
	gobgpRun, waitPoll = f.run, 5*time.Millisecond
	t.Cleanup(func() { gobgpRun, waitPoll = prevRun, prevPoll })
	return f
}

// daemonSet stands in for the DaemonSet and the new agent: when a node's
// pod is deleted, it creates a Ready replacement that takes the Lease,
// unless the node is in broken.
func daemonSet(t *testing.T, c *clients, nodes []string, broken map[string]bool) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		replaced := map[string]bool{}
		for ctx.Err() == nil {
			for _, n := range nodes {
				if replaced[n] || broken[n] {
					continue
				}
				if _, err := c.core.CoreV1().Pods("purelb-system").Get(ctx, "agent-"+n, metav1.GetOptions{}); err == nil {
					continue
				}
				p := restartPod(n, "agent-"+n+"-new", "lbnodeagent", "k8gobgp")
				_, _ = c.core.CoreV1().Pods("purelb-system").Create(ctx, p, metav1.CreateOptions{})
				_, _ = c.core.CoordinationV1().Leases("purelb-system").Update(ctx, heldLease(n, p.UID), metav1.UpdateOptions{})
				replaced[n] = true
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func agentClients(nodes ...string) *clients {
	var objs []runtime.Object
	for _, n := range nodes {
		p := restartPod(n, "agent-"+n, "lbnodeagent", "k8gobgp")
		objs = append(objs, p, heldLease(n, p.UID))
	}
	objs = append(objs, restartPod("node-x", "allocator-1", "allocator"))
	return newFakeClients(objs)
}

func TestAgentRestart_WaitsForReadyLeaseAndBGP(t *testing.T) {
	f := withFakeGoBGP(t, map[string]int64{"node-a": 1000})
	c := agentClients("node-a", "node-b")
	daemonSet(t, c, []string{"node-a", "node-b"}, nil)
	var out bytes.Buffer
	require.NoError(t, runAgentRestart(context.Background(), c, nil, &out, false, "node-a", mutateOpts{timeout: 5 * time.Second}))
	assert.Regexp(t, `node-a: agent-node-a -> agent-node-a-new: Ready at .*, Lease held at .*, 1 BGP session\(s\) established at`, out.String())
	_, err := c.core.CoreV1().Pods("purelb-system").Get(context.Background(), "agent-node-b", metav1.GetOptions{})
	assert.NoError(t, err, "only node-a's agent is restarted")
	assert.Contains(t, f.calls, "node-a: neighbor -j")
}

func TestAgentRestart_AllStopsAtTheFirstThatDoesntRecover(t *testing.T) {
	withFakeGoBGP(t, map[string]int64{})
	c := agentClients("node-a", "node-b", "node-c")
	daemonSet(t, c, []string{"node-a", "node-b", "node-c"}, map[string]bool{"node-b": true})
	var out bytes.Buffer
	err := runAgentRestart(context.Background(), c, nil, &out, false, "", mutateOpts{yes: true, timeout: 100 * time.Millisecond})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "node-b: new agent pod not Ready")
	assert.Contains(t, out.String(), "node-a: agent-node-a -> agent-node-a-new")
	_, err = c.core.CoreV1().Pods("purelb-system").Get(context.Background(), "agent-node-c", metav1.GetOptions{})
	assert.NoError(t, err, "node-c is never restarted")
}

func TestAgentRestart_DryRunAndConfirmation(t *testing.T) {
	withFakeGoBGP(t, map[string]int64{})
	c := agentClients("node-a", "node-b")
	var out bytes.Buffer
	require.NoError(t, runAgentRestart(context.Background(), c, nil, &out, false, "", mutateOpts{dryRun: true}))
	assert.Contains(t, out.String(), "Dry run: nothing changed.")
	err := runAgentRestart(context.Background(), c, nil, &bytes.Buffer{}, false, "", mutateOpts{})
	assert.ErrorContains(t, err, "confirm with --yes")
	for _, n := range []string{"agent-node-a", "agent-node-b"} {
		_, err := c.core.CoreV1().Pods("purelb-system").Get(context.Background(), n, metav1.GetOptions{})
		assert.NoError(t, err, "%s must not be deleted", n)
	}
	assert.ErrorContains(t, runAgentRestart(context.Background(), c, nil, &out, false, "node-z", mutateOpts{}), "no running lbnodeagent")
}

func TestAllocatorRestart(t *testing.T) {
	c := agentClients()
	prev := waitPoll
	waitPoll = 5 * time.Millisecond
	t.Cleanup(func() { waitPoll = prev })
	go func() {
		for {
			if _, err := c.core.CoreV1().Pods("purelb-system").Get(context.Background(), "allocator-1", metav1.GetOptions{}); err != nil {
				_, _ = c.core.CoreV1().Pods("purelb-system").Create(context.Background(), restartPod("node-y", "allocator-2", "allocator"), metav1.CreateOptions{})
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	var out bytes.Buffer
	require.NoError(t, runAllocatorRestart(context.Background(), c, &out, mutateOpts{timeout: 5 * time.Second}))
	assert.Contains(t, out.String(), "allocator: allocator-1 -> allocator-2: Ready at")
}

func TestBGPReset_HardWaitsForANewSession(t *testing.T) {
	f := withFakeGoBGP(t, map[string]int64{"node-a": 1000})
	c := agentClients("node-a")
	var out bytes.Buffer
	require.NoError(t, runBGPReset(context.Background(), c, nil, &out, false, "node-a", "", false, mutateOpts{timeout: 5 * time.Second}))
	assert.Contains(t, f.calls, "node-a: neighbor 2001:db8::1 reset")
	assert.Regexp(t, `node-a\s+2001:db8::1\s+up since 1970-01-01T00:16:40Z\s+up since 1970-01-01T00:33:20Z\s+established again after`, out.String())
}

func TestBGPReset_SoftKeepsTheSession(t *testing.T) {
	f := withFakeGoBGP(t, map[string]int64{"node-a": 1000})
	c := agentClients("node-a")
	var out bytes.Buffer
	require.NoError(t, runBGPReset(context.Background(), c, nil, &out, false, "node-a", "2001:db8::1", true, mutateOpts{timeout: 5 * time.Second}))
	assert.Contains(t, f.calls, "node-a: neighbor 2001:db8::1 softreset")
	assert.Contains(t, out.String(), "refreshed, session kept")
}

func TestBGPReset_DryRunConfirmationAndUnknownNeighbor(t *testing.T) {
	f := withFakeGoBGP(t, map[string]int64{"node-a": 1000, "node-b": 1000})
	c := agentClients("node-a", "node-b")
	var out bytes.Buffer
	require.NoError(t, runBGPReset(context.Background(), c, nil, &out, false, "", "", false, mutateOpts{dryRun: true}))
	assert.Contains(t, out.String(), "Reset 2 session(s)")
	assert.ErrorContains(t, runBGPReset(context.Background(), c, nil, &bytes.Buffer{}, false, "", "", false, mutateOpts{}), "confirm with --yes")
	assert.ErrorContains(t, runBGPReset(context.Background(), c, nil, &bytes.Buffer{}, false, "node-a", "192.0.2.9", false, mutateOpts{}), "no node has neighbor")
	for _, call := range f.calls {
		assert.NotContains(t, call, "reset", "nothing may be reset")
	}
}
