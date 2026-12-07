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

package allocator

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	coreallocator "purelb.io/internal/allocator"
	"purelb.io/internal/egress"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
	purelbfake "purelb.io/pkg/generated/clientset/versioned/fake"
)

const testNS = "purelb-system"

// nopEvents is a k8s.ServiceEvent that records nothing.
type nopEvents struct{}

func (nopEvents) Infof(runtime.Object, string, string, ...interface{})  {}
func (nopEvents) Errorf(runtime.Object, string, string, ...interface{}) {}
func (nopEvents) ForceSync()                                            {}

// recorder keeps every event with its object.
type recorder struct {
	mu     sync.Mutex
	events []recorded
}

type recorded struct {
	obj                  runtime.Object
	typ, reason, message string
}

func (r *recorder) Event(obj runtime.Object, typ, reason, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recorded{obj: obj, typ: typ, reason: reason, message: message})
}

func (r *recorder) Eventf(obj runtime.Object, typ, reason, format string, args ...interface{}) {
	r.Event(obj, typ, reason, fmt.Sprintf(format, args...))
}

func (r *recorder) AnnotatedEventf(obj runtime.Object, _ map[string]string, typ, reason, format string, args ...interface{}) {
	r.Eventf(obj, typ, reason, format, args...)
}

// take returns and clears the recorded events.
func (r *recorder) take() []recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.events
	r.events = nil
	return out
}

// queue records what the reconciler enqueues.
type queue struct {
	mu   sync.Mutex
	keys []string
}

func (q *queue) add(key string, _ bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.keys = append(q.keys, key)
}

func (q *queue) has(key string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, k := range q.keys {
		if k == key {
			return true
		}
	}
	return false
}

func (q *queue) reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.keys = nil
}

// resetKeepingWrites clears every key but finished writes' notifications,
// which settle needs while writes are in flight.
func (q *queue) resetKeepingWrites() {
	q.mu.Lock()
	defer q.mu.Unlock()
	var keep []string
	for _, k := range q.keys {
		if strings.HasPrefix(k, writePrefix) {
			keep = append(keep, k)
		}
	}
	q.keys = keep
}

// started returns a Reconciler started on fake clients, with the egress
// CRDs reported installed when crds is true.
func started(t *testing.T, crds bool, objs ...runtime.Object) (*Reconciler, *kubefake.Clientset, *purelbfake.Clientset, *queue) {
	t.Helper()
	var kubeObjs, purelbObjs []runtime.Object
	for _, o := range objs {
		switch o.(type) {
		case *purelbv2.Egress, *purelbv2.ClusterEgress, *purelbv2.EgressEndpoints, *purelbv2.EgressMembers, *purelbv2.EgressNodeState,
			*purelbv2.LBNodeAgent:
			purelbObjs = append(purelbObjs, o)
		default:
			kubeObjs = append(kubeObjs, o)
		}
	}
	kube := kubefake.NewSimpleClientset(kubeObjs...)
	if crds {
		kube.Resources = []*metav1.APIResourceList{{
			GroupVersion: purelbv2.SchemeGroupVersion.String(),
			APIResources: []metav1.APIResource{{Name: "egresses"}, {Name: "servicegroups"}},
		}}
	}
	purelb := purelbfake.NewSimpleClientset(purelbObjs...)
	q := &queue{}
	alloc := coreallocator.New(log.NewNopLogger())
	alloc.SetClient(nopEvents{})
	r := New(log.NewNopLogger(), alloc, testNS)
	r.recorder = &recorder{}
	alloc.SetEgress(r)
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	require.NoError(t, r.start(stop, kube, purelb, q.add))
	require.Eventually(t, r.Synced, 5*time.Second, 10*time.Millisecond)
	return r, kube, purelb, q
}

// Without the egress CRDs egress is off: synced at once, so the allocator
// isn't held, and it neither lists nor syncs anything.
func TestStartWithoutCRDs(t *testing.T) {
	r, _, _, q := started(t, false)
	assert.False(t, r.enabled.Load())
	assert.Nil(t, r.Keys())
	assert.NoError(t, r.Sync("egress/ns/e"))
	assert.Empty(t, q.keys)
}

// The egress CRDs without egress's RBAC (Helm installs the CRDs with
// every release, egress.enabled=false or not; a manifest without egress
// leaves an earlier install's): egress is off and synced at once, so
// allocation isn't held for informers that can never list. Any other
// error leaves egress on, for the informers to retry.
func TestStartWithoutEgressRBAC(t *testing.T) {
	for _, c := range []struct {
		name, resource string
		kube, passing  bool
	}{
		{name: "egresses refused", resource: "egresses"},
		{name: "pods refused", resource: "pods", kube: true},
		{name: "a passing fault", resource: "egresses", passing: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset()
			kube.Resources = []*metav1.APIResourceList{{GroupVersion: purelbv2.SchemeGroupVersion.String(),
				APIResources: []metav1.APIResource{{Name: "egresses"}}}}
			purelb := purelbfake.NewSimpleClientset()
			calls := 0
			fail := func(k8stesting.Action) (bool, runtime.Object, error) {
				if c.passing {
					if calls++; calls > 1 {
						return false, nil, nil
					}
					return true, nil, k8serrors.NewInternalError(fmt.Errorf("etcd timeout"))
				}
				return true, nil, k8serrors.NewForbidden(schema.GroupResource{Resource: c.resource}, "", fmt.Errorf("RBAC"))
			}
			if c.kube {
				kube.PrependReactor("list", c.resource, fail)
			} else {
				purelb.PrependReactor("list", c.resource, fail)
			}
			alloc := coreallocator.New(log.NewNopLogger())
			alloc.SetClient(nopEvents{})
			r := New(log.NewNopLogger(), alloc, testNS)
			r.recorder = &recorder{}
			alloc.SetEgress(r)
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			require.NoError(t, r.start(stop, kube, purelb, (&queue{}).add))
			if c.passing {
				assert.True(t, r.enabled.Load(), "a passing fault doesn't turn egress off")
				require.Eventually(t, r.Synced, 5*time.Second, 10*time.Millisecond, "the informers retry it")
				return
			}
			assert.True(t, r.Synced(), "synced at once: allocation isn't held")
			assert.False(t, r.enabled.Load())
			assert.Nil(t, r.Keys())
			assert.NoError(t, r.Sync("egress/ns/e"))
		})
	}
}

// With them, every existing policy is queued once the informers sync, and
// events map to the policies they affect.
func TestStartQueuesPolicies(t *testing.T) {
	eg := &purelbv2.Egress{ObjectMeta: metav1.ObjectMeta{Namespace: "voice", Name: "sip"}}
	ceg := &purelbv2.ClusterEgress{ObjectMeta: metav1.ObjectMeta{Name: "pci"}}
	r, kube, _, q := started(t, true, eg, ceg)
	assert.True(t, r.enabled.Load())
	require.Eventually(t, func() bool { return q.has("egress/voice/sip") && q.has("clusteregress/pci") }, 5*time.Second, 10*time.Millisecond)
	assert.ElementsMatch(t, []string{"egress/voice/sip", "clusteregress/pci"}, r.Keys())

	// A pod in voice touches voice's Egresses and every ClusterEgress; a
	// pod elsewhere only the ClusterEgresses.
	q.reset()
	ctx := context.Background()
	_, err := kube.CoreV1().Pods("other").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "p"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return q.has("clusteregress/pci") }, 5*time.Second, 10*time.Millisecond)
	assert.False(t, q.has("egress/voice/sip"))
	_, err = kube.CoreV1().Pods("voice").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "voice", Name: "p"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return q.has("egress/voice/sip") }, 5*time.Second, 10*time.Millisecond)
}

// A Lease renewal reconciles nothing; a change of a node's subnets
// reconciles every policy.
func TestLeaseEvents(t *testing.T) {
	holder := "n1"
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "purelb-node-n1",
			Annotations: map[string]string{purelbv2.SubnetsAnnotation: "10.0.0.0/24"}},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder},
	}
	eg := &purelbv2.Egress{ObjectMeta: metav1.ObjectMeta{Namespace: "voice", Name: "sip"}}
	_, kube, _, q := started(t, true, lease, eg)
	require.Eventually(t, func() bool { return q.has("egress/voice/sip") }, 5*time.Second, 10*time.Millisecond)

	ctx := context.Background()
	q.reset()
	now := metav1.NewMicroTime(time.Now())
	lease.Spec.RenewTime = &now
	_, err := kube.CoordinationV1().Leases(testNS).Update(ctx, lease, metav1.UpdateOptions{})
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	assert.False(t, q.has("egress/voice/sip"), "a renewal reconciles nothing")

	lease.Annotations[purelbv2.SubnetsAnnotation] = "10.0.0.0/24,10.0.1.0/24"
	_, err = kube.CoordinationV1().Leases(testNS).Update(ctx, lease, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return q.has("egress/voice/sip") }, 5*time.Second, 10*time.Millisecond)
}

func TestParsePolicyKey(t *testing.T) {
	for _, ref := range []egress.PolicyRef{
		{Kind: egress.KindEgress, Namespace: "ns", Name: "e"},
		{Kind: egress.KindClusterEgress, Name: "c"},
	} {
		got, err := parsePolicyKey(ref.String())
		require.NoError(t, err)
		assert.Equal(t, ref, got)
	}
	_, err := parsePolicyKey("bogus")
	assert.Error(t, err)
}

// A passing discovery error at start doesn't turn egress off: allocation
// waits while discovery is retried, then the egress addresses are replayed,
// so a Service is never given one an EgressEndpoints holds (a duplicate).
func TestDiscoveryErrorIsRetried(t *testing.T) {
	defer func(d time.Duration) { discoverFirst = d }(discoverFirst)
	discoverFirst = 50 * time.Millisecond
	for _, failFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("discovery fails first %t", failFirst), func(t *testing.T) {
			held := &purelbv2.EgressEndpoints{
				ObjectMeta: metav1.ObjectMeta{Name: "e-voice.sip", Namespace: testNS, Labels: map[string]string{
					egress.LabelKind: "Egress", egress.LabelNamespace: "voice", egress.LabelName: "sip"}},
				Spec: purelbv2.EgressEndpointsSpec{State: stateActive, Address: "192.168.10.10", ServiceGroup: "default"}}
			kube := kubefake.NewSimpleClientset()
			kube.Resources = []*metav1.APIResourceList{{GroupVersion: purelbv2.SchemeGroupVersion.String(),
				APIResources: []metav1.APIResource{{Name: "egresses"}}}}
			calls := 0
			kube.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
				if calls++; failFirst && calls == 1 {
					return true, nil, k8serrors.NewServiceUnavailable("the API server is starting")
				}
				return false, nil, nil
			})
			purelb := purelbfake.NewSimpleClientset(held)
			alloc := coreallocator.New(log.NewNopLogger())
			alloc.SetClient(nopEvents{})
			alloc.SetListServices(func() []corev1.Service { return nil })
			r := New(log.NewNopLogger(), alloc, testNS)
			r.recorder = &recorder{}
			alloc.SetEgress(r)
			require.NoError(t, alloc.SetPools([]*purelbv2.ServiceGroup{group("default")}))
			stop := make(chan struct{})
			t.Cleanup(func() { close(stop) })
			require.NoError(t, r.start(stop, kube, purelb, (&queue{}).add))
			if failFirst {
				assert.False(t, r.Synced(), "allocation waits while discovery is retried")
			}
			require.Eventually(t, r.Synced, 5*time.Second, 10*time.Millisecond)
			assert.True(t, r.enabled.Load())

			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "web", Name: "lb", UID: "uid-lb", Annotations: map[string]string{}},
				Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, IPFamilies: []corev1.IPFamily{corev1.IPv4Protocol}}}
			require.NoError(t, alloc.Allocate(alloc.Snapshot(), svc))
			require.NotEmpty(t, svc.Status.LoadBalancer.Ingress)
			assert.NotEqual(t, "192.168.10.10", svc.Status.LoadBalancer.Ingress[0].IP,
				"the Service was given the address an EgressEndpoints holds")
		})
	}
}

// A write the API refuses for good (a stale CRD's 422, a webhook) backs
// off: run as the work queue runs keys, the owner rewrites it a handful of
// times a second at first, not as fast as the API answers; once the
// refusal ends the write goes through.
func TestRefusedWriteBacksOff(t *testing.T) {
	f := newFixture(t, []*purelbv2.ServiceGroup{group("default")}, namespace("voice", nil), egressObj("voice", "sip", nil))
	var attempts atomic.Int64
	var refusing atomic.Bool
	refusing.Store(true)
	refuse := func(k8stesting.Action) (bool, runtime.Object, error) {
		if !refusing.Load() {
			return false, nil, nil
		}
		attempts.Add(1)
		return true, nil, k8serrors.NewInvalid(schema.GroupKind{Group: "purelb.io", Kind: "EgressEndpoints"}, "e", nil)
	}
	f.purelb.PrependReactor("create", "egressendpoints", refuse)
	f.purelb.PrependReactor("update", "egressendpoints", refuse)
	run := func(d time.Duration) {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if f.q.has("egress/voice/sip") {
				f.q.reset()
				f.reconcile(t, "egress/voice/sip")
			}
		}
	}
	f.reconcile(t, "egress/voice/sip")
	run(time.Second)
	assert.LessOrEqual(t, attempts.Load(), int64(4), "refused writes in a second")
	assert.GreaterOrEqual(t, attempts.Load(), int64(2), "and retried")

	refusing.Store(false)
	run(3 * time.Second)
	assert.Len(t, f.endpoints(t), 1, "written once the refusal ends")
	assert.Empty(t, f.r.failing, "and the backoff forgotten")
	assert.Equal(t, 1, countEvents(f.r.recorder.(*recorder).take(), "AddressAllocated"), "recorded once, when written")
}
