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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const lastApplied = "kubectl.kubernetes.io/last-applied-configuration"

var collectAt = time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)

// collectClients holds an allocator, an agent whose k8gobgp has restarted,
// three Services (one neither LoadBalancer nor annotated), Leases in and
// out of PureLB's namespace, a ServiceGroup and a BGP Config with inline
// passwords.
func collectClients(t *testing.T, groups ...string) *clients {
	port := func(name string, n int32) v1.ContainerPort { return v1.ContainerPort{Name: name, ContainerPort: n} }
	agent := restartPod("n1", "agent-n1", "lbnodeagent", "k8gobgp")
	agent.Spec.Containers[0].Ports = []v1.ContainerPort{port("monitoring", 7472)}
	agent.Spec.Containers[1].Ports = []v1.ContainerPort{port("", 179), port("metrics", 7473), port("gobgp-metrics", 7475), port("health", 7474)}
	agent.Status.ContainerStatuses = []v1.ContainerStatus{{Name: "lbnodeagent"}, {Name: "k8gobgp", RestartCount: 1}}
	alloc := restartPod("", "allocator-x", "allocator")
	alloc.Spec.Containers[0].Ports = []v1.ContainerPort{port("monitoring", 7472)}

	svc := func(name string, typ v1.ServiceType, ann map[string]string) *v1.Service {
		return &v1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, Annotations: ann,
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}}}, Spec: v1.ServiceSpec{Type: typ}}
	}
	c := newFakeClients([]runtime.Object{agent, alloc,
		svc("lb", v1.ServiceTypeLoadBalancer, map[string]string{lastApplied: `{"spec":{}}`}),
		svc("annotated", v1.ServiceTypeClusterIP, map[string]string{"purelb.io/service-group": "default"}),
		svc("plain", v1.ServiceTypeClusterIP, nil),
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "purelb-system", Name: leasePrefix + "n1"}},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "other"}},
	},
		makeSG("default", "local", "192.0.2.0/24", "192.0.2.0/24"),
	)
	// Created through its resource: the fake would file it under the
	// resource its kind suggests (bgpconfigurations), not configs.
	_, err := c.dynamic.Resource(gvrBGPConfigurations).Namespace("purelb-system").Create(t.Context(),
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "bgp.purelb.io/v1", "kind": "BGPConfiguration",
			"metadata": map[string]any{"namespace": "purelb-system", "name": "default",
				"annotations": map[string]any{lastApplied: `{"spec":{"neighbors":[{"authPassword":"s3cret"}]}}`}},
			"spec": map[string]any{
				"neighbors":  []any{map[string]any{"address": "2001:db8::1", "authPassword": "s3cret"}, map[string]any{"address": "192.0.2.1", "authPassword": ""}},
				"peerGroups": []any{map[string]any{"name": "pg", "authPassword": "pg-secret"}},
			}}}, metav1.CreateOptions{})
	require.NoError(t, err)
	res := map[string]*metav1.APIResourceList{
		"purelb.io": {GroupVersion: "purelb.io/v2", APIResources: []metav1.APIResource{
			{Name: "servicegroups", Verbs: []string{"get", "list"}},
			{Name: "servicegroups/status", Verbs: []string{"get", "list"}},
			{Name: "lbnodeagents", Verbs: []string{"get", "list"}},
		}},
		"bgp.purelb.io": {GroupVersion: "bgp.purelb.io/v1", APIResources: []metav1.APIResource{
			{Name: "configs", Verbs: []string{"get", "list"}},
			{Name: "bgpnodestatuses", Verbs: []string{"get", "list"}},
		}},
	}
	disc := c.core.Discovery().(*fakediscovery.FakeDiscovery)
	for _, g := range groups {
		disc.Resources = append(disc.Resources, res[g])
	}
	return c
}

// untar reads a bundle into name -> content, without its top directory.
func untar(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		dir, name, _ := strings.Cut(hdr.Name, "/")
		assert.Equal(t, "purelb-collect-20261208T170000Z", dir)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		files[name] = string(body)
	}
	return files
}

type fakeRuns struct{ args [][]string }

func (r *fakeRuns) run(_ context.Context, args []string) ([]byte, error) {
	r.args = append(r.args, args)
	if args[0] == "guard" {
		return []byte("guard broke\n"), errors.New("exit status 1")
	}
	return []byte("output of " + strings.Join(args, " ") + "\n"), nil
}

func fakeFetch(_ context.Context, p v1.Pod, port string) ([]byte, error) {
	if p.Name == "allocator-x" {
		return nil, errors.New("connection refused")
	}
	return []byte("metrics " + p.Name + ":" + port + "\n"), nil
}

func collectInto(t *testing.T, c *clients, runs *fakeRuns) (string, string, error) {
	path := filepath.Join(t.TempDir(), "bundle.tgz")
	var out, progress bytes.Buffer
	err := runCollect(t.Context(), c, collectEnv{path: path, at: collectAt, context: "ctx-a", run: runs.run, fetch: fakeFetch}, &out, &progress)
	return path, out.String() + progress.String(), err
}

func TestCollect_Bundle(t *testing.T) {
	c := collectClients(t, "purelb.io", "bgp.purelb.io")
	c.core.(*fake.Clientset).PrependReactor("list", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, "", errors.New("no"))
	})
	runs := &fakeRuns{}
	path, out, err := collectInto(t, c, runs)
	require.NoError(t, err)
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), "logs are private")

	files := untar(t, path)
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	assert.Equal(t, []string{
		"commands/bgp-dataplane.txt", "commands/bgp-sessions.txt", "commands/egress-dump.txt", "commands/election.txt",
		"commands/guard.txt", "commands/status.txt", "commands/validate.txt",
		"index.txt",
		"logs/agent-n1/k8gobgp.log", "logs/agent-n1/k8gobgp.previous.log", "logs/agent-n1/lbnodeagent.log",
		"logs/allocator-x/allocator.log",
		"metrics/agent-n1/gobgp-metrics.txt", "metrics/agent-n1/metrics.txt", "metrics/agent-n1/monitoring.txt",
		"resources/bgpnodestatuses.bgp.purelb.io.yaml", "resources/configs.bgp.purelb.io.yaml",
		"resources/lbnodeagents.purelb.io.yaml", "resources/servicegroups.purelb.io.yaml",
		"services.yaml",
	}, names, "no status subresource, no leases (forbidden), no allocator metrics (refused)")

	cfg := files["resources/configs.bgp.purelb.io.yaml"]
	assert.NotContains(t, cfg, "s3cret")
	assert.NotContains(t, cfg, "pg-secret")
	assert.NotContains(t, cfg, lastApplied)
	assert.Equal(t, 2, strings.Count(cfg, "authPassword: REDACTED"), "the empty opt-out stays empty")
	assert.Contains(t, cfg, `authPassword: ""`)
	assert.Contains(t, files["resources/servicegroups.purelb.io.yaml"], "192.0.2.0/24")

	svcs := files["services.yaml"]
	assert.Contains(t, svcs, "name: lb")
	assert.Contains(t, svcs, "name: annotated")
	assert.NotContains(t, svcs, "name: plain")
	assert.NotContains(t, svcs, "managedFields")
	assert.NotContains(t, svcs, lastApplied)
	assert.Contains(t, svcs, "kind: Service\n")

	assert.Equal(t, "fake logs", files["logs/agent-n1/k8gobgp.previous.log"])
	assert.Equal(t, "metrics agent-n1:7475\n", files["metrics/agent-n1/gobgp-metrics.txt"])
	assert.Equal(t, "output of bgp sessions\n", files["commands/bgp-sessions.txt"])
	assert.Equal(t, "guard broke\n", files["commands/guard.txt"], "a failed command's output is kept")
	assert.Equal(t, []string{"validate", "--live"}, runs.args[1])

	index := files["index.txt"]
	assert.Contains(t, index, "context: ctx-a\nnamespace: purelb-system\n")
	assert.Contains(t, index, "ok    resources/configs.bgp.purelb.io.yaml\n")
	assert.Contains(t, index, "FAIL  leases.yaml: leases.coordination.k8s.io is forbidden")
	assert.Contains(t, index, "FAIL  metrics/allocator-x/monitoring.txt: connection refused\n")
	assert.Contains(t, index, "FAIL  commands/guard.txt: exit status 1\n")
	assert.Contains(t, out, "Wrote "+path+": 21 items, 3 failed (see index.txt)")
}

func TestCollect_MissingGroupIsSkipped(t *testing.T) {
	path, _, err := collectInto(t, collectClients(t, "purelb.io"), &fakeRuns{})
	require.NoError(t, err)
	index := untar(t, path)["index.txt"]
	assert.Contains(t, index, "skip  resources/*.bgp.purelb.io: not installed\n")
	assert.Contains(t, index, ", 2 failed\n", "allocator metrics and guard")
}

func TestCollect_NeverOverwrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bundle.tgz")
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0o644))
	err := runCollect(t.Context(), collectClients(t, "purelb.io"),
		collectEnv{path: path, at: collectAt, run: (&fakeRuns{}).run, fetch: fakeFetch}, io.Discard, io.Discard)
	require.EqualError(t, err, path+" exists: collect never overwrites a file")
	body, _ := os.ReadFile(path)
	assert.Equal(t, "keep", string(body))
}

func TestGlobalArgs(t *testing.T) {
	fs := pflag.NewFlagSet("root", pflag.ContinueOnError)
	genericclioptions.NewConfigFlags(true).AddFlags(fs)
	require.NoError(t, fs.Parse([]string{"--context", "lab", "-n", "lb-system", "--as-group", "a", "--as-group", "b", "--kubeconfig=/k"}))
	assert.ElementsMatch(t, []string{"--context=lab", "--namespace=lb-system", "--as-group=a", "--as-group=b", "--kubeconfig=/k"}, globalArgs(fs))
}
