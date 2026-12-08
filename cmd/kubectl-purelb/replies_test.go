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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const unsteeredText = `# TYPE purelb_lbnodeagent_reply_unsteered gauge
purelb_lbnodeagent_reply_unsteered{family="IPv4",interface="eth0",reason="no_gateway"} 2
purelb_lbnodeagent_reply_unsteered{family="IPv6",interface="eth0",reason="mark_conflict"} 1
`

// One read per node feeds the reply steering: a node with unsteered VIPs
// names them, one with no series has none, an unreadable one says why.
func TestReplyStates(t *testing.T) {
	bodies := map[string]string{
		"a": unsteeredText,
		"b": "# TYPE purelb_lbnodeagent_up gauge\npurelb_lbnodeagent_up 1\n",
	}
	fetch := func(_ context.Context, pod v1.Pod) ([]byte, error) {
		if b, ok := bodies[pod.Name]; ok {
			return []byte(b), nil
		}
		return nil, errors.New("forbidden")
	}
	pods := []v1.Pod{agentPod("c", "node-c"), agentPod("a", "node-a"), agentPod("b", "node-b")}
	states := replyStates(readAgents(context.Background(), fetch, pods))
	require.Len(t, states, 3)
	assert.Equal(t, replyNodeState{Node: "node-a", VIPs: 3,
		Unsteered: []string{"eth0 IPv4 no_gateway: 2", "eth0 IPv6 mark_conflict: 1"}}, states[0])
	assert.Equal(t, replyNodeState{Node: "node-b"}, states[1])
	assert.Equal(t, replyNodeState{Node: "node-c", Error: "forbidden"}, states[2])

	sum, warnings := replyStatus(states)
	assert.Equal(t, "3 local VIP(s) unsteered on 1 node(s) | 1 node(s) unreadable", sum.Summary)
	assert.Equal(t, []string{"3 local VIP(s) with unsteered replies", "reply steering unknown on 1 node(s)"}, warnings)
	require.Len(t, sum.Nodes, 2, "node-b has nothing to say")

	sum, warnings = replyStatus(states[1:2])
	assert.Equal(t, "no unsteered local VIPs on 1 node(s) read", sum.Summary)
	assert.Empty(t, warnings)
	sum, _ = replyStatus(nil)
	assert.Nil(t, sum, "not read: no line")
}

func TestHasLocalVIPs(t *testing.T) {
	local := makePureLBService("default", "web", "10.0.0.1", "pool", "local")
	remote := makePureLBService("default", "api", "10.0.1.1", "pool", poolTypeRemote)
	assert.True(t, hasLocalVIPs(&v1.ServiceList{Items: []v1.Service{*remote, *local}}))
	assert.False(t, hasLocalVIPs(&v1.ServiceList{Items: []v1.Service{*remote}}))
	assert.False(t, hasLocalVIPs(nil))
}

// status shows the reply steering line, with one line per node it names,
// and warns.
func TestRenderStatus_ReplySteering(t *testing.T) {
	svc := makePureLBService("default", "web", "10.0.0.1", "pool", "local")
	svc.Annotations[annotationAnnouncing+"-IPv4"] = "node-a,eth0,10.0.0.1"
	c := newFakeClients([]runtime.Object{svc, makeLease("node-a", "10.0.0.0/24", 2)})
	snap, err := fetchSnapshot(context.Background(), c)
	require.NoError(t, err)
	snap.replies = []replyNodeState{replyStateFrom("node-a", []byte(unsteeredText), nil)}

	out, err := captureOutput(t, func() error { return renderStatus(snap, outputTable) })
	require.NoError(t, err)
	assert.Contains(t, out, "Replies:     3 local VIP(s) unsteered on 1 node(s)\n")
	assert.Contains(t, out, "               node-a: eth0 IPv4 no_gateway: 2, eth0 IPv6 mark_conflict: 1\n")
	assert.Contains(t, out, "3 local VIP(s) with unsteered replies")

	out, err = captureOutput(t, func() error { return renderStatus(snap, outputJSON) })
	require.NoError(t, err)
	assert.Contains(t, out, `"replies"`)

	snap.replies = nil
	out, err = captureOutput(t, func() error { return renderStatus(snap, outputTable) })
	require.NoError(t, err)
	assert.NotContains(t, out, "Replies:")
}
