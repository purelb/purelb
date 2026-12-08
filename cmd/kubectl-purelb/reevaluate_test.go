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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func reevalSvc(ns, name string, ann map[string]string, ips ...string) *v1.Service {
	s := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Annotations: ann},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
	}
	for _, ip := range ips {
		s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{IP: ip})
		if strings.Contains(ip, ":") {
			s.Spec.IPFamilies = append(s.Spec.IPFamilies, v1.IPv6Protocol)
		} else {
			s.Spec.IPFamilies = append(s.Spec.IPFamilies, v1.IPv4Protocol)
		}
	}
	return s
}

// patchedServices are the Services the command patched.
func patchedServices(c *clients) []string {
	var out []string
	for _, a := range c.core.(*fake.Clientset).Actions() {
		if a.GetVerb() == "patch" && a.GetResource().Resource == "services" {
			out = append(out, a.GetNamespace()+"/"+a.(interface{ GetName() string }).GetName())
		}
	}
	return out
}

func reevalClients(svcs ...*v1.Service) *clients {
	objs := make([]runtime.Object, len(svcs))
	for i, s := range svcs {
		objs[i] = s
	}
	ext := makeSG("ext", "local", "192.0.2.0/24", "192.0.2.0/24")
	ext.Object["spec"].(map[string]interface{})["external"] = map[string]interface{}{"endpoint": "x"}
	return newFakeClients(objs, makeSG("default", "local", "192.0.2.0/24", "192.0.2.0/24"), ext)
}

func TestReevaluate_PlanExpandsSharesAndSkips(t *testing.T) {
	c := reevalClients(
		reevalSvc("a", "web", map[string]string{annotationSharing: "k"}, "192.0.2.1", "2001:db8::1"),
		reevalSvc("b", "dns", map[string]string{annotationSharing: "k"}, "192.0.2.1"),
		reevalSvc("b", "other", map[string]string{annotationSharing: "k"}, "192.0.2.9"),
		reevalSvc("c", "pinned", map[string]string{annotationServiceGroup: "default", annotationAddresses: "192.0.2.5"}, "192.0.2.5"),
		reevalSvc("d", "sidecar", map[string]string{annotationAllocatedFrom: "ext"}, "192.0.2.6"),
	)
	var out bytes.Buffer
	err := runReevaluate(context.Background(), c, nil, &out, false,
		[]string{"a/web", "c/pinned", "d/sidecar"}, "", mutateOpts{dryRun: true})
	require.NoError(t, err)
	s := out.String()
	assert.Contains(t, s, "Re-evaluate 2 Service(s)")
	assert.Contains(t, s, "b/dns  192.0.2.1  (shares 192.0.2.1 with a/web)")
	assert.NotContains(t, s, "b/other", "same key, different address: not a share")
	assert.Contains(t, s, "c/pinned: pinned")
	assert.Contains(t, s, "d/sidecar: ServiceGroup ext is an external IPAM")
	assert.Contains(t, s, "Dry run: nothing changed.")
	assert.Empty(t, patchedServices(c), "dry run must not write")
}

func TestReevaluate_MoreThanOneNeedsYesWithoutATerminal(t *testing.T) {
	c := reevalClients(
		reevalSvc("a", "one", map[string]string{annotationAllocatedFrom: "default"}, "192.0.2.1"),
		reevalSvc("a", "two", map[string]string{annotationAllocatedFrom: "other, default"}, "192.0.2.2"),
	)
	var out bytes.Buffer
	err := runReevaluate(context.Background(), c, nil, &out, false, nil, "default", mutateOpts{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "confirm with --yes")
	assert.Contains(t, out.String(), "a/two", "multi-valued allocated-from is matched")
	assert.Empty(t, patchedServices(c))
}

func TestReevaluate_PromptDeclined(t *testing.T) {
	c := reevalClients(
		reevalSvc("a", "one", map[string]string{annotationAllocatedFrom: "default"}, "192.0.2.1"),
		reevalSvc("a", "two", map[string]string{annotationAllocatedFrom: "default"}, "192.0.2.2"),
	)
	var out bytes.Buffer
	err := runReevaluate(context.Background(), c, strings.NewReader("n\n"), &out, true, nil, "default", mutateOpts{})
	require.Error(t, err)
	assert.Contains(t, out.String(), "Change 2 Services? [y/N]")
	assert.Empty(t, patchedServices(c))
}

func TestReevaluate_ReportsTheAllocatorsResult(t *testing.T) {
	defer func(p time.Duration) { reevaluatePoll = p }(reevaluatePoll)
	reevaluatePoll = 10 * time.Millisecond
	c := reevalClients(reevalSvc("a", "web", map[string]string{annotationServiceGroup: "routed"}, "192.0.2.1", "2001:db8::1"))

	// Stand in for the allocator: once the annotation is set, move the IPv4
	// address, keep the IPv6 one, and remove the annotation.
	done := make(chan struct{})
	go func() {
		defer close(done)
		svcs := c.core.CoreV1().Services("a")
		for range 200 {
			s, err := svcs.Get(context.Background(), "web", metav1.GetOptions{})
			if err == nil && s.Annotations[annotationReEvaluate] == "true" {
				delete(s.Annotations, annotationReEvaluate)
				s.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "198.51.100.1"}, {IP: "2001:db8::1"}}
				_, _ = svcs.Update(context.Background(), s, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	var out bytes.Buffer
	err := runReevaluate(context.Background(), c, nil, &out, false, []string{"a/web"}, "", mutateOpts{timeout: 5 * time.Second})
	<-done
	require.NoError(t, err)
	assert.Equal(t, []string{"a/web"}, patchedServices(c))
	assert.Regexp(t, `a/web\s+IPv4\s+192.0.2.1\s+198.51.100.1\s+moved`, out.String())
	assert.Regexp(t, `a/web\s+IPv6\s+2001:db8::1\s+2001:db8::1\s+kept`, out.String())
}

func TestReevaluate_NotProcessedIsAnError(t *testing.T) {
	defer func(p time.Duration) { reevaluatePoll = p }(reevaluatePoll)
	reevaluatePoll = 10 * time.Millisecond
	c := reevalClients(reevalSvc("a", "web", nil, "192.0.2.1"))
	var out bytes.Buffer
	err := runReevaluate(context.Background(), c, nil, &out, false, []string{"a/web"}, "", mutateOpts{timeout: 50 * time.Millisecond})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "didn't process it")
	assert.Contains(t, out.String(), "not processed")
}

func TestReevaluate_Arguments(t *testing.T) {
	c := reevalClients(reevalSvc("a", "web", nil, "192.0.2.1"))
	err := runReevaluate(context.Background(), c, nil, &bytes.Buffer{}, false, []string{"web"}, "", mutateOpts{})
	assert.ErrorContains(t, err, "namespace/name")
	err = runReevaluate(context.Background(), c, nil, &bytes.Buffer{}, false, []string{"a/nope"}, "", mutateOpts{})
	assert.ErrorContains(t, err, "no LoadBalancer Service")
	var out bytes.Buffer
	require.NoError(t, runReevaluate(context.Background(), c, nil, &out, false, nil, "unused", mutateOpts{}))
	assert.Contains(t, out.String(), "nothing to do")
}
