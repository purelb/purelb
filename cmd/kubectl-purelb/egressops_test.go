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
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"purelb.io/internal/egress"
	"purelb.io/internal/egress/diagreport"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

func fastPoll(t *testing.T) {
	prev := waitPoll
	waitPoll = 5 * time.Millisecond
	t.Cleanup(func() { waitPoll = prev })
}

// background runs f every few milliseconds until it reports true or the
// test ends: a stand-in for the allocator or an agent.
func background(t *testing.T, f func(ctx context.Context) bool) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil && !f(ctx) {
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func podAnnotation(ctx context.Context, c *clients, name string) (string, bool) {
	p, err := c.core.CoreV1().Pods("shop").Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", false
	}
	v, ok := p.Annotations[purelbv2.EgressOptOutAnnotation]
	return v, ok
}

func TestEgressOptOut_WaitsForHonouringPolicies(t *testing.T) {
	fastPoll(t)
	c := viewClients(t)
	// The allocator: once shop/a opts out, sftp's members drop it.
	background(t, func(ctx context.Context) bool {
		if v, _ := podAnnotation(ctx, c, "a"); v != "false" {
			return false
		}
		_ = c.dynamic.Resource(gvrEgressMembers).Namespace(purelbNamespace).Delete(ctx, egress.MembersName(viewSFTP, 0), metav1.DeleteOptions{})
		return true
	})
	pods, err := optPods(t.Context(), c, []string{"shop/a"}, "")
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, runEgressOpt(t.Context(), c, nil, &out, false, pods, true, mutateOpts{timeout: 5 * time.Second}))
	assert.Contains(t, out.String(), "egress/shop/sftp: stops selecting it")
	assert.Contains(t, out.String(), "clusteregress/all: optOut Denied, keeps selecting it")
	assert.Contains(t, out.String(), "annotation set, policies' members updated")
	v, _ := podAnnotation(t.Context(), c, "a")
	assert.Equal(t, "false", v)
}

func TestEgressOptOut_RefusalsDryRunAndTimeout(t *testing.T) {
	fastPoll(t)
	c := viewClients(t)
	one := func(name string) []*v1.Pod {
		pods, err := optPods(t.Context(), c, []string{"shop/" + name}, "")
		require.NoError(t, err)
		return pods
	}
	err := runEgressOpt(t.Context(), c, nil, &bytes.Buffer{}, false, one("plain"), true, mutateOpts{})
	assert.ErrorContains(t, err, "no policy selects it")

	// Dry run and the multi-pod confirmation change nothing.
	_, err = optPods(t.Context(), c, []string{"shop"}, "")
	assert.ErrorContains(t, err, "give the pod as namespace/name")
	pods := append(one("a"), one("b")...)
	var out bytes.Buffer
	require.NoError(t, runEgressOpt(t.Context(), c, nil, &out, false, pods, true, mutateOpts{dryRun: true}))
	assert.Contains(t, out.String(), "Dry run: nothing changed.")
	assert.ErrorContains(t, runEgressOpt(t.Context(), c, nil, &bytes.Buffer{}, false, pods, true, mutateOpts{}), "confirm with --yes")
	for _, n := range []string{"a", "b"} {
		_, set := podAnnotation(t.Context(), c, n)
		assert.False(t, set, "%s must not be annotated", n)
	}

	// No allocator: the wait names what it waited on.
	err = runEgressOpt(t.Context(), c, nil, &bytes.Buffer{}, false, one("b"), true, mutateOpts{timeout: 50 * time.Millisecond})
	assert.ErrorContains(t, err, "waiting on: shop/b in egress/shop/sftp")

	// Only an optOut: Denied policy left selecting a: refused.
	require.NoError(t, c.dynamic.Resource(gvrEgressMembers).Namespace(purelbNamespace).Delete(t.Context(), egress.MembersName(viewSFTP, 0), metav1.DeleteOptions{}))
	err = runEgressOpt(t.Context(), c, nil, &bytes.Buffer{}, false, one("a"), true, mutateOpts{})
	assert.ErrorContains(t, err, "every policy selecting it has optOut Denied")
	_, set := podAnnotation(t.Context(), c, "a")
	assert.False(t, set)
}

func TestEgressOptIn(t *testing.T) {
	fastPoll(t)
	c := viewClients(t)
	_, err := c.core.CoreV1().Pods("shop").Patch(t.Context(), "opted", types.MergePatchType,
		[]byte(`{"metadata":{"annotations":{"purelb.io/egress":"false"}}}`), metav1.PatchOptions{})
	require.NoError(t, err)
	// The allocator: once opted opts in, sftp selects it.
	background(t, func(ctx context.Context) bool {
		if _, set := podAnnotation(ctx, c, "opted"); set {
			return false
		}
		u, err := c.dynamic.Resource(gvrEgressMembers).Namespace(purelbNamespace).Get(ctx, egress.MembersName(viewSFTP, 0), metav1.GetOptions{})
		if err != nil {
			return false
		}
		nodes, _, _ := unstructured.NestedSlice(u.Object, "spec", "nodes")
		nodes = append(nodes, map[string]any{"node": "n3", "pods": []any{map[string]any{"name": "opted", "uid": "uid-xopted"}}})
		_ = unstructured.SetNestedSlice(u.Object, nodes, "spec", "nodes")
		_, _ = c.dynamic.Resource(gvrEgressMembers).Namespace(purelbNamespace).Update(ctx, u, metav1.UpdateOptions{})
		return true
	})
	pods, err := optPods(t.Context(), c, []string{"shop/opted", "shop/b"}, "")
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, runEgressOpt(t.Context(), c, nil, &out, false, pods, false, mutateOpts{timeout: 5 * time.Second}))
	assert.Contains(t, out.String(), "shop/b: already opted in")
	assert.Contains(t, out.String(), "egress/shop/sftp: selects it again")
	assert.Contains(t, out.String(), "annotation removed")
	_, set := podAnnotation(t.Context(), c, "opted")
	assert.False(t, set)
}

// agentsClients adds a catch-all LBNodeAgent with egress on, and a
// specific one without egress for n2, plus an agent pod per node.
func agentsClients(t *testing.T) *clients {
	c := viewClients(t)
	tm := metav1.TypeMeta{APIVersion: "purelb.io/v2", Kind: "LBNodeAgent"}
	seedView(t, c, gvrLBNodeAgents, purelbNamespace, &purelbv2.LBNodeAgent{TypeMeta: tm,
		ObjectMeta: metav1.ObjectMeta{Namespace: purelbNamespace, Name: "default"},
		Spec:       purelbv2.LBNodeAgentSpec{Local: &purelbv2.LBNodeAgentLocalSpec{}, Egress: &purelbv2.LBNodeAgentEgressSpec{Enabled: true}}})
	seedView(t, c, gvrLBNodeAgents, purelbNamespace, &purelbv2.LBNodeAgent{TypeMeta: tm,
		ObjectMeta: metav1.ObjectMeta{Namespace: purelbNamespace, Name: "second"},
		Spec:       purelbv2.LBNodeAgentSpec{NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"second": "true"}}}})
	n2, err := c.core.CoreV1().Nodes().Get(t.Context(), "n2", metav1.GetOptions{})
	require.NoError(t, err)
	n2.Labels["second"] = "true"
	_, err = c.core.CoreV1().Nodes().Update(t.Context(), n2, metav1.UpdateOptions{})
	require.NoError(t, err)
	for _, n := range []string{"n1", "n2", "n3"} {
		_, err := c.core.CoreV1().Pods(purelbNamespace).Create(t.Context(), restartPod(n, "agent-"+n, "lbnodeagent"), metav1.CreateOptions{})
		require.NoError(t, err)
	}
	// n2 is programmed and ready.
	st, err := c.dynamic.Resource(gvrEgressNodeStates).Get(t.Context(), "n2", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(st.Object, "v0.17.0", "status", "programmed"))
	require.NoError(t, unstructured.SetNestedSlice(st.Object, []any{map[string]any{"type": "DatapathReady", "status": "True",
		"reason": "Programmed", "lastTransitionTime": "2026-01-01T00:00:00Z", "message": ""}}, "status", "conditions"))
	_, err = c.dynamic.Resource(gvrEgressNodeStates).Update(t.Context(), st, metav1.UpdateOptions{})
	require.NoError(t, err)
	return c
}

func agentEgress(ctx context.Context, c *clients, name string) (map[string]any, bool) {
	u, err := c.dynamic.Resource(gvrLBNodeAgents).Namespace(purelbNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, false
	}
	e, ok, _ := unstructured.NestedMap(u.Object, "spec", "egress")
	return e, ok
}

func setProgrammed(ctx context.Context, c *clients, node, value string) {
	st, err := c.dynamic.Resource(gvrEgressNodeStates).Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return
	}
	_ = unstructured.SetNestedField(st.Object, value, "status", "programmed")
	_, _ = c.dynamic.Resource(gvrEgressNodeStates).Update(ctx, st, metav1.UpdateOptions{})
}

func TestEgressNodesOf(t *testing.T) {
	agents := []*purelbv2.LBNodeAgent{
		{ObjectMeta: metav1.ObjectMeta{Name: "default"}, Spec: purelbv2.LBNodeAgentSpec{Egress: &purelbv2.LBNodeAgentEgressSpec{Enabled: true}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "second"}, Spec: purelbv2.LBNodeAgentSpec{NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"second": "true"}}}},
	}
	nodes := []v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}, {ObjectMeta: metav1.ObjectMeta{Name: "n2", Labels: map[string]string{"second": "true"}}}}
	assert.Equal(t, []string{"n1", "n2"}, egressNodesOf(agents, "default", nodes), "second has no egress: n2 takes default's")
	assert.Equal(t, []string{"n2"}, egressNodesOf(agents, "second", nodes))
	agents[1].Spec.Egress = &purelbv2.LBNodeAgentEgressSpec{}
	assert.Equal(t, []string{"n1"}, egressNodesOf(agents, "default", nodes), "second's egress block wins on n2")
}

func TestEgressDisable_WaitsForProgrammedToClear(t *testing.T) {
	fastPoll(t)
	c := agentsClients(t)
	// n2's agent: egress turned off by "second" clears programmed.
	background(t, func(ctx context.Context) bool {
		if e, ok := agentEgress(ctx, c, "second"); !ok || e["enabled"] != false {
			return false
		}
		setProgrammed(ctx, c, "n2", "")
		return true
	})
	var out bytes.Buffer
	require.NoError(t, runEgressEnable(t.Context(), c, nil, &out, false, "second", false, mutateOpts{timeout: 5 * time.Second}))
	assert.Contains(t, out.String(), "Turn egress off on 1 node(s), from LBNodeAgent second: n2")
	assert.Regexp(t, `n2: egress removed at`, out.String())
}

func TestEgressDisable_TimeoutPointsToCleanup(t *testing.T) {
	fastPoll(t)
	c := agentsClients(t)
	err := runEgressEnable(t.Context(), c, nil, &bytes.Buffer{}, false, "second", false, mutateOpts{timeout: 50 * time.Millisecond})
	assert.ErrorContains(t, err, "egress not removed on n2: kubectl purelb egress cleanup")
	assert.ErrorContains(t, runEgressEnable(t.Context(), c, nil, &bytes.Buffer{}, false, "none", false, mutateOpts{}), "no LBNodeAgent none")
}

func withNodeChecks(t *testing.T, nc diagreport.NodeChecks) *[]string {
	var read []string
	prev := readNodeChecks
	readNodeChecks = func(_ context.Context, _ *clients, pod *v1.Pod) (diagreport.NodeChecks, error) {
		read = append(read, pod.Spec.NodeName)
		return nc, nil
	}
	t.Cleanup(func() { readNodeChecks = prev })
	return &read
}

func TestEgressEnable_ChecksThenWaitsForReady(t *testing.T) {
	fastPoll(t)
	c := agentsClients(t)
	read := withNodeChecks(t, diagreport.NodeChecks{Kernel: "6.12", BPFFS: true, Forwarding4: "1", Forwarding6: "1"})
	setProgrammed(t.Context(), c, "n2", "")
	background(t, func(ctx context.Context) bool {
		if e, ok := agentEgress(ctx, c, "second"); !ok || e["enabled"] != true {
			return false
		}
		setProgrammed(ctx, c, "n2", "v0.17.0")
		return true
	})
	var out bytes.Buffer
	require.NoError(t, runEgressEnable(t.Context(), c, nil, &out, false, "second", true, mutateOpts{timeout: 5 * time.Second}))
	assert.Equal(t, []string{"n2"}, *read, "only the nodes it governs are checked")
	assert.Contains(t, out.String(), "PASS  Egress on n2: bpffs is mounted")
	assert.Regexp(t, `n2: egress programmed and DatapathReady at`, out.String())
}

func TestEgressEnable_RefusesOnAFailedCheckAndDryRun(t *testing.T) {
	fastPoll(t)
	c := agentsClients(t)
	withNodeChecks(t, diagreport.NodeChecks{Kernel: "6.12", BPFFS: true, Forwarding4: "0", Forwarding6: "1"})
	err := runEgressEnable(t.Context(), c, nil, &bytes.Buffer{}, false, "second", true, mutateOpts{})
	assert.ErrorContains(t, err, "refused, nothing changed: Egress on n2: net.ipv4.conf.all.forwarding is 0")
	_, ok := agentEgress(t.Context(), c, "second")
	assert.False(t, ok, "second is unchanged")

	withNodeChecks(t, diagreport.NodeChecks{Kernel: "6.12", BPFFS: true, Forwarding4: "1", Forwarding6: "1"})
	var out bytes.Buffer
	require.NoError(t, runEgressEnable(t.Context(), c, nil, &out, false, "second", true, mutateOpts{dryRun: true}))
	assert.Contains(t, out.String(), "Dry run: nothing changed.")
	_, ok = agentEgress(t.Context(), c, "second")
	assert.False(t, ok)
	// Two nodes take default's egress: off needs --yes.
	assert.ErrorContains(t, runEgressEnable(t.Context(), c, nil, &bytes.Buffer{}, false, "default", false, mutateOpts{}), "confirm with --yes")
}

func quarantined(t *testing.T, c *clients, ref egress.PolicyRef, addr string, family string) string {
	a := egress.EndpointsName(ref, netip.MustParseAddr(addr))
	seedView(t, c, gvrEgressEndpoints, purelbNamespace, &purelbv2.EgressEndpoints{
		TypeMeta: metav1.TypeMeta{APIVersion: "purelb.io/v2", Kind: "EgressEndpoints"},
		ObjectMeta: metav1.ObjectMeta{Namespace: purelbNamespace, Name: a, Labels: map[string]string{
			egress.LabelKind: ref.Kind, egress.LabelNamespace: ref.Namespace, egress.LabelName: ref.Name}},
		Spec: purelbv2.EgressEndpointsSpec{State: "Quarantined", Until: ptr.To(metav1.NewTime(time.Now().Add(time.Hour))),
			Address: addr, Family: family, ServiceGroup: "default"}})
	return a
}

func TestEgressReleaseQuarantine(t *testing.T) {
	fastPoll(t)
	c := viewClients(t)
	gone := egress.PolicyRef{Kind: egress.KindEgress, Namespace: "shop", Name: "gone"}
	v4 := quarantined(t, c, gone, "192.0.2.30", "IPv4")
	v6 := quarantined(t, c, gone, "2001:db8::30", "IPv6")
	// The allocator: a tombstone whose until has passed is released and deleted.
	background(t, func(ctx context.Context) bool {
		left := 0
		for _, n := range []string{v4, v6} {
			u, err := c.dynamic.Resource(gvrEgressEndpoints).Namespace(purelbNamespace).Get(ctx, n, metav1.GetOptions{})
			if err != nil {
				continue
			}
			left++
			until, _, _ := unstructured.NestedString(u.Object, "spec", "until")
			if ts, err := time.Parse(time.RFC3339, until); err == nil && !time.Now().Before(ts) {
				_ = c.dynamic.Resource(gvrEgressEndpoints).Namespace(purelbNamespace).Delete(ctx, n, metav1.DeleteOptions{})
			}
		}
		return left == 0
	})

	// One address still needs confirming.
	err := runReleaseQuarantine(t.Context(), c, nil, &bytes.Buffer{}, false, []string{"192.0.2.30"}, mutateOpts{})
	assert.ErrorContains(t, err, "confirm with --yes")
	assert.ErrorContains(t, runReleaseQuarantine(t.Context(), c, nil, &bytes.Buffer{}, false, []string{"192.0.2.10"}, mutateOpts{}),
		"192.0.2.10: no quarantined EgressEndpoints holds it")
	assert.ErrorContains(t, runReleaseQuarantine(t.Context(), c, nil, &bytes.Buffer{}, false, []string{"web"}, mutateOpts{}), "isn't an IP address")
	var out bytes.Buffer
	require.NoError(t, runReleaseQuarantine(t.Context(), c, nil, &out, false, []string{"192.0.2.30"}, mutateOpts{dryRun: true}))
	assert.Regexp(t, `192\.0\.2\.30\s+egress/shop/gone\s+default\s+\S+\s+`+v4, out.String())

	out.Reset()
	require.NoError(t, runReleaseQuarantine(t.Context(), c, nil, &out, false, []string{"192.0.2.30", "2001:db8:0::30"},
		mutateOpts{yes: true, timeout: 5 * time.Second}))
	assert.Regexp(t, `192\.0\.2\.30: released at`, out.String())
	assert.Regexp(t, `2001:db8::30: released at`, out.String())
}
