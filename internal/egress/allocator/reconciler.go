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

// Package allocator is the allocator's side of egress: it reconciles each
// Egress and ClusterEgress into addresses, slices and EgressEndpoints, on
// the allocator's work queue (D-conc). The allocator reaches it only
// through egresshook.
package allocator

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	coreallocator "purelb.io/internal/allocator"
	"purelb.io/internal/egress"
	"purelb.io/internal/egresshook"
	"purelb.io/internal/k8s"
	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
	"purelb.io/pkg/generated/clientset/versioned"
	purelbscheme "purelb.io/pkg/generated/clientset/versioned/scheme"
	"purelb.io/pkg/generated/informers/externalversions"
	listers "purelb.io/pkg/generated/listers/purelb/v2"
)

// resync is the informers' resync period: a floor under every
// level-triggered reconcile.
const resync = 10 * time.Minute

// writers is how many API writes may be in flight (D-conc).
const writers = 4

// Queue keys. Policies are "egress/<ns>/<name>" and
// "clusteregress/<name>" (egress.PolicyRef.String); a finished write is
// "write:<object key>".
const writePrefix = "write:"

// Reconciler is the allocator's egress controller. Its state belongs to
// the allocator's queue goroutine, which calls every hook; only the
// informers' handlers (which just enqueue) and the writer's workers (which
// just write, and record the events of the writes that succeed: onWrite)
// run elsewhere.
type Reconciler struct {
	logger    log.Logger
	alloc     *coreallocator.Allocator
	namespace string // PureLB's

	// synced is set once egress can replay: its informers synced, or its
	// CRDs aren't installed. Read by the allocator's populate gate.
	synced atomic.Bool
	// enabled is whether egress is installed: its CRDs served and
	// readable. Set before synced, once discovery has answered.
	enabled atomic.Bool

	kube    kubernetes.Interface
	purelb  versioned.Interface
	enqueue func(key string, priority bool)
	writer  *writer
	// writeOwner maps an object key with a write in progress to the
	// queue key that owns it, which a failed write requeues on the write's
	// lane. Queue goroutine only.
	writeOwner map[string]writeOwner

	// Queue goroutine only: when each lagging gating node fell behind,
	// per EgressEndpoints; when each Draining slice was first seen, per
	// EgressEndpoints; each requeueAfter key's pending deadline.
	behind     map[string]map[string]time.Time
	drainSince map[string]map[int32]time.Time
	timers     map[string]time.Time
	now        func() time.Time
	// Queue goroutine only: when each SingleAnnouncer address first had
	// two announcers, and whether its SplitBrain event was recorded.
	split         map[string]time.Time
	splitReported map[string]bool
	// lastStatus is the status last submitted per write key (queue
	// goroutine only).
	lastStatus map[string]interface{}
	// failing is each object whose writes are being refused (writeDone).
	// Queue goroutine only.
	failing map[string]failure
	// statusAt is when each policy's status was last submitted
	// (statusDebounce). Queue goroutine only.
	statusAt map[string]time.Time
	// deferred are EgressEndpoints write keys a reconcile left alone
	// because a write to them was in flight, with the queue key to rerun
	// when it finishes. Queue goroutine only.
	deferred map[string]writeOwner
	// written holds each EgressEndpoints the allocator's own last write
	// returned, until the informer has it (latestEndpoints). Writer
	// workers store, the queue goroutine loads and deletes.
	written sync.Map
	// creating are the EgressEndpoints whose create is with the writer,
	// until it finishes (writeDone): with written, what Replay records
	// that the informer hasn't shown yet. Queue goroutine only.
	creating map[string]*purelbv2.EgressEndpoints

	recorder record.EventRecorder
	// cniEgress are the CNI egress-gateway kinds the cluster serves
	// (watchCNIEgress).
	cniEgress atomic.Pointer[[]string]
	// calico is Calico eBPF's IP pools, nil elsewhere (resolution 20).
	calico  atomic.Pointer[calicoState]
	dynamic dynamic.Interface

	egresses        listers.EgressLister
	clusterEgresses listers.ClusterEgressLister
	endpoints       listers.EgressEndpointsLister
	addresses       listers.EgressAddressLister
	members         listers.EgressMembersLister
	nodeStates      listers.EgressNodeStateLister
	agents          listers.LBNodeAgentLister
	nodeStateIdx    cache.Indexer
	endpointsIdx    cache.Indexer
	membersIdx      cache.Indexer
	pods            cache.Indexer
	namespaces      cache.Indexer
	nodes           cache.Indexer
	services        cache.Indexer
	statefulSets    cache.Indexer
	leases          cache.Indexer
}

var (
	_ egresshook.Allocator  = (*Reconciler)(nil)
	_ egresshook.Controller = (*Reconciler)(nil)
)

// New returns a Reconciler for alloc; Start brings it up.
func New(logger log.Logger, alloc *coreallocator.Allocator, namespace string) *Reconciler {
	return &Reconciler{logger: logger, alloc: alloc, namespace: namespace, writeOwner: map[string]writeOwner{},
		behind: map[string]map[string]time.Time{}, drainSince: map[string]map[int32]time.Time{},
		timers: map[string]time.Time{}, now: time.Now, split: map[string]time.Time{}, splitReported: map[string]bool{},
		lastStatus: map[string]interface{}{}, deferred: map[string]writeOwner{}, failing: map[string]failure{},
		statusAt: map[string]time.Time{},
		creating: map[string]*purelbv2.EgressEndpoints{}}
}

// Start discovers the egress CRDs and, when they exist, starts the
// informers and the writer, and waits for the caches. Without the CRDs
// egress stays off, and synced is set at once so allocation proceeds.
func (r *Reconciler) Start(stop <-chan struct{}, cfg *rest.Config, enqueue func(string, bool)) error {
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	purelb, err := versioned.NewForConfig(cfg)
	if err != nil {
		return err
	}
	if r.dynamic, err = dynamic.NewForConfig(cfg); err != nil {
		return err
	}
	return r.start(stop, kube, purelb, enqueue)
}

// start is Start with the clients built.
func (r *Reconciler) start(stop <-chan struct{}, kube kubernetes.Interface, purelb versioned.Interface, enqueue func(string, bool)) error {
	r.enqueue = enqueue
	r.kube, r.purelb = kube, purelb

	installed, err := crdsInstalled(kube)
	if err != nil {
		// Unknown: egress may hold addresses, so allocation waits (as for
		// the informers) while discovery is retried. Turning egress off
		// would let a Service be given an egress address.
		logging.Info(r.logger, "op", "egressStart", "error", err,
			"msg", "could not discover the egress CRDs; allocation waits while discovery is retried")
		go r.rediscover(stop, kube, purelb)
		return nil
	}
	return r.begin(stop, kube, purelb, installed)
}

// rediscover retries a discovery that failed at start, backing off to
// discoverMax, then starts egress as start would have.
func (r *Reconciler) rediscover(stop <-chan struct{}, kube kubernetes.Interface, purelb versioned.Interface) {
	for delay := discoverFirst; ; delay = min(2*delay, discoverMax) {
		select {
		case <-stop:
			return
		case <-time.After(delay):
		}
		installed, err := crdsInstalled(kube)
		if err != nil {
			logging.Debug(r.logger, "op", "egressStart", "error", err, "msg", "discovering the egress CRDs")
			continue
		}
		logging.Info(r.logger, "op", "egressStart", "installed", installed, "msg", "egress CRDs discovered")
		if err := r.begin(stop, kube, purelb, installed); err != nil {
			logging.Info(r.logger, "op", "egressStart", "error", err, "msg", "starting egress")
		}
		return
	}
}

// The discovery retry's backoff.
var discoverFirst, discoverMax = time.Second, 30 * time.Second

// begin starts egress once discovery has answered: off (synced at once)
// without the CRDs or the RBAC to read them, else the informers and the
// writer.
func (r *Reconciler) begin(stop <-chan struct{}, kube kubernetes.Interface, purelb versioned.Interface, installed bool) error {
	if !installed {
		logging.Info(r.logger, "op", "egressStart", "msg", "egress CRDs not installed; egress is off")
		r.synced.Store(true)
		return nil
	}
	if kind := unreadable(kube, purelb, r.namespace); kind != "" {
		logging.Info(r.logger, "op", "egressStart", "kind", kind,
			"msg", "the egress CRDs are installed but this allocator may not list "+kind+
				": egress isn't installed (Helm egress.enabled=false, or a manifest without egress); egress is off")
		r.synced.Store(true)
		return nil
	}
	r.enabled.Store(true)

	if r.recorder == nil {
		sch := runtime.NewScheme()
		if err := clientgoscheme.AddToScheme(sch); err != nil {
			return err
		}
		if err := purelbscheme.AddToScheme(sch); err != nil {
			return err
		}
		b := record.NewBroadcaster()
		b.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kube.CoreV1().Events("")})
		r.recorder = b.NewRecorder(sch, corev1.EventSource{Component: "purelb-egress"})
	}

	r.writer = newWriter(writers, func(key string, priority bool) { r.enqueue(writePrefix+key, priority) })
	r.writer.run(stop)

	pf := externalversions.NewSharedInformerFactory(purelb, resync)
	pns := externalversions.NewSharedInformerFactoryWithOptions(purelb, resync, externalversions.WithNamespace(r.namespace))
	kf := kubeinformers.NewSharedInformerFactory(kube, resync)
	kns := kubeinformers.NewSharedInformerFactoryWithOptions(kube, resync, kubeinformers.WithNamespace(r.namespace))

	eg := pf.Purelb().V2().Egresses()
	ceg := pf.Purelb().V2().ClusterEgresses()
	ens := pf.Purelb().V2().EgressNodeStates()
	lbna := pf.Purelb().V2().LBNodeAgents()
	ee := pns.Purelb().V2().EgressEndpointses()
	if err := ens.Informer().AddIndexers(cache.Indexers{idxAnnouncing: announcingIndex, idxClaims: claimsIndex,
		idxFault: faultIndex}); err != nil {
		return err
	}
	if err := ee.Informer().AddIndexers(cache.Indexers{idxSliceNode: sliceNodeIndex, idxOwner: ownerIndex,
		idxAddress: addressIndex}); err != nil {
		return err
	}
	ea := pns.Purelb().V2().EgressAddresses()
	em := pns.Purelb().V2().EgressMemberses()
	if err := em.Informer().AddIndexers(cache.Indexers{idxMemberPod: memberPodIndex, idxOwner: ownerIndex}); err != nil {
		return err
	}
	pods := kf.Core().V1().Pods().Informer()
	if err := pods.SetTransform(k8s.SlimPod(purelbv2.EgressOptOutAnnotation)); err != nil {
		return err
	}
	if err := pods.AddIndexers(cache.Indexers{idxPodLabel: podLabelIndex}); err != nil {
		return err
	}
	nss := kf.Core().V1().Namespaces().Informer()
	nodes := kf.Core().V1().Nodes().Informer()
	svcs := kf.Core().V1().Services().Informer()
	stss := kf.Apps().V1().StatefulSets().Informer()
	if err := stss.SetTransform(slimStatefulSet); err != nil {
		return err
	}
	leases := kns.Coordination().V1().Leases().Informer()

	r.egresses, r.clusterEgresses, r.nodeStates, r.agents = eg.Lister(), ceg.Lister(), ens.Lister(), lbna.Lister()
	r.endpoints, r.members, r.addresses = ee.Lister(), em.Lister(), ea.Lister()
	r.nodeStateIdx, r.endpointsIdx, r.membersIdx = ens.Informer().GetIndexer(), ee.Informer().GetIndexer(), em.Informer().GetIndexer()
	r.pods, r.namespaces, r.nodes = pods.GetIndexer(), nss.GetIndexer(), nodes.GetIndexer()
	r.services, r.leases, r.statefulSets = svcs.GetIndexer(), leases.GetIndexer(), stss.GetIndexer()

	r.handle(eg.Informer(), r.policyOf)
	r.handle(ceg.Informer(), r.policyOf)
	r.handleEndpoints(ee.Informer())
	r.handle(em.Informer(), r.membersPolicies)
	r.handle(ea.Informer(), func(obj interface{}) []string {
		if a, ok := obj.(*purelbv2.EgressAddress); ok {
			return []string{addressPrefix + a.Name}
		}
		return nil
	})
	r.handleNodeStates(ens.Informer())
	r.handle(lbna.Informer(), func(interface{}) []string { return r.allPolicies() })
	r.handle(pods, r.podPolicies)
	r.handle(nss, func(interface{}) []string { return r.clusterPolicies() })
	r.handle(nodes, func(obj interface{}) []string {
		keys := r.allPolicies()
		if n, ok := obj.(*corev1.Node); ok {
			keys = append(keys, nodePrefix+n.Name)
		}
		return keys
	})
	r.handle(svcs, r.servicePolicies)
	r.handle(stss, r.statefulSetPolicies)
	r.handleLeases(leases)

	go r.watchCNIEgress(stop, kube.Discovery())
	if r.dynamic != nil {
		go r.watchCalico(stop, kube.Discovery(), r.dynamic)
	}
	pf.Start(stop)
	pns.Start(stop)
	kf.Start(stop)
	kns.Start(stop)
	go func() {
		if !cache.WaitForCacheSync(stop, eg.Informer().HasSynced, ceg.Informer().HasSynced, ens.Informer().HasSynced, lbna.Informer().HasSynced,
			ee.Informer().HasSynced, em.Informer().HasSynced, ea.Informer().HasSynced, pods.HasSynced, nss.HasSynced, nodes.HasSynced,
			svcs.HasSynced, leases.HasSynced, stss.HasSynced) {
			return
		}
		r.synced.Store(true)
		currentStatus.Store(&statusListers{egresses: r.egresses, clusterEgresses: r.clusterEgresses, nodeStates: r.nodeStates,
			leases: r.leases, namespace: r.namespace})
		logging.Info(r.logger, "op", "egressStart", "msg", "egress informers synced")
		for _, k := range r.Keys() {
			r.enqueue(k, false)
		}
	}()
	return nil
}

// unreadable returns the first kind egress watches that this allocator
// may not list, "" when it may list them all. Helm installs the egress
// CRDs with every release (crds/ can't be templated) and a manifest
// install without egress leaves an earlier install's, but egress's RBAC
// comes only with egress: without it the informers would retry for good,
// and allocation waits for them. Any other error is left to the
// informers, which retry it: a passing API fault mustn't turn egress off.
func unreadable(kube kubernetes.Interface, purelb versioned.Interface, ns string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	opts := metav1.ListOptions{Limit: 1}
	v2 := purelb.PurelbV2()
	for _, l := range []struct {
		kind string
		list func() error
	}{
		{"egresses", func() error { _, err := v2.Egresses("").List(ctx, opts); return err }},
		{"clusteregresses", func() error { _, err := v2.ClusterEgresses().List(ctx, opts); return err }},
		{"egressnodestates", func() error { _, err := v2.EgressNodeStates().List(ctx, opts); return err }},
		{"lbnodeagents", func() error { _, err := v2.LBNodeAgents("").List(ctx, opts); return err }},
		{"egressendpoints", func() error { _, err := v2.EgressEndpointses(ns).List(ctx, opts); return err }},
		{"egressmembers", func() error { _, err := v2.EgressMemberses(ns).List(ctx, opts); return err }},
		{"egressaddresses", func() error { _, err := v2.EgressAddresses(ns).List(ctx, opts); return err }},
		{"pods", func() error { _, err := kube.CoreV1().Pods("").List(ctx, opts); return err }},
		{"namespaces", func() error { _, err := kube.CoreV1().Namespaces().List(ctx, opts); return err }},
		{"nodes", func() error { _, err := kube.CoreV1().Nodes().List(ctx, opts); return err }},
		{"services", func() error { _, err := kube.CoreV1().Services("").List(ctx, opts); return err }},
		{"leases", func() error { _, err := kube.CoordinationV1().Leases(ns).List(ctx, opts); return err }},
		{"statefulsets", func() error { _, err := kube.AppsV1().StatefulSets("").List(ctx, opts); return err }},
	} {
		if k8serrors.IsForbidden(l.list()) {
			return l.kind
		}
	}
	return ""
}

// crdsInstalled reports whether the API server serves the Egress kind; a
// group it doesn't serve at all (404) is "not installed", any other error
// is unknown.
func crdsInstalled(kube kubernetes.Interface) (bool, error) {
	res, err := kube.Discovery().ServerResourcesForGroupVersion(purelbv2.SchemeGroupVersion.String())
	if k8serrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, r := range res.APIResources {
		if r.Name == "egresses" {
			return true, nil
		}
	}
	return false, nil
}

// handle enqueues the policy keys keys returns for every event on inf.
func (r *Reconciler) handle(inf cache.SharedIndexInformer, keys func(obj interface{}) []string) {
	add := func(obj interface{}) {
		if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = t.Obj
		}
		for _, k := range keys(obj) {
			r.enqueue(k, false)
		}
	}
	_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    add,
		UpdateFunc: func(_, obj interface{}) { add(obj) },
		DeleteFunc: add,
	})
}

// handleLeases reconciles every policy when the election's membership or
// a node's subnets change, ignoring the renewals that make up nearly all
// Lease updates.
func (r *Reconciler) handleLeases(inf cache.SharedIndexInformer) {
	all := func(interface{}) {
		for _, k := range r.allPolicies() {
			r.enqueue(k, false)
		}
	}
	_, _ = inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: all,
		UpdateFunc: func(oldObj, newObj interface{}) {
			o, ok1 := oldObj.(*coordinationv1.Lease)
			n, ok2 := newObj.(*coordinationv1.Lease)
			if ok1 && ok2 && o.Annotations[purelbv2.SubnetsAnnotation] == n.Annotations[purelbv2.SubnetsAnnotation] &&
				ptrEqual(o.Spec.HolderIdentity, n.Spec.HolderIdentity) {
				return
			}
			all(newObj)
		},
		DeleteFunc: all,
	})
}

func ptrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// policyOf is the key of an Egress or ClusterEgress.
func (r *Reconciler) policyOf(obj interface{}) []string {
	switch o := obj.(type) {
	case *purelbv2.Egress:
		return []string{egress.PolicyRef{Kind: egress.KindEgress, Namespace: o.Namespace, Name: o.Name}.String()}
	case *purelbv2.ClusterEgress:
		return []string{egress.PolicyRef{Kind: egress.KindClusterEgress, Name: o.Name}.String()}
	}
	return nil
}

// ownerOf is the key of the policy that owns an EgressEndpoints or
// EgressMembers, from its labels.
func (r *Reconciler) ownerOf(obj interface{}) []string {
	var l map[string]string
	switch o := obj.(type) {
	case *purelbv2.EgressEndpoints:
		l = o.Labels
	case *purelbv2.EgressMembers:
		l = o.Labels
	}
	if l[egress.LabelName] == "" {
		return nil
	}
	return []string{egress.PolicyRef{Kind: l[egress.LabelKind], Namespace: l[egress.LabelNamespace], Name: l[egress.LabelName]}.String()}
}

// endpointsOwners are the keys to reconcile for an EgressEndpoints' change:
// its owner, and the other policies with the same address (AddressUnique).
func (r *Reconciler) endpointsOwners(obj interface{}) []string {
	keys := r.ownerOf(obj)
	if ep, ok := obj.(*purelbv2.EgressEndpoints); ok {
		keys = append(keys, r.addressOwners(ep.Spec.Address)...)
	}
	return keys
}

// podPolicies are the policies a pod's change can affect: the Egresses in
// its namespace and every ClusterEgress.
func (r *Reconciler) podPolicies(obj interface{}) []string {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	keys := r.clusterPolicies()
	egs, _ := r.egresses.Egresses(pod.Namespace).List(labels.Everything())
	for _, e := range egs {
		keys = append(keys, r.policyOf(e)...)
	}
	return keys
}

// membersPolicies are the policies an EgressMembers change can affect:
// its owner, and the lower-ranked policies its pods may now outrank, in
// its namespace (every policy for a ClusterEgress's).
func (r *Reconciler) membersPolicies(obj interface{}) []string {
	m, ok := obj.(*purelbv2.EgressMembers)
	if !ok {
		return nil
	}
	return r.outrankable(m.Labels)
}

// outrankable are the policies the policy owning an object with labels l
// can outrank: those in its namespace (every policy for a ClusterEgress).
func (r *Reconciler) outrankable(l map[string]string) []string {
	if l[egress.LabelKind] == egress.KindClusterEgress {
		return r.allPolicies()
	}
	keys := r.clusterPolicies()
	egs, _ := r.egresses.Egresses(l[egress.LabelNamespace]).List(labels.Everything())
	for _, e := range egs {
		keys = append(keys, r.policyOf(e)...)
	}
	return keys
}

// statefulSetPolicies are the policies a StatefulSet's scale can affect:
// the Egresses in its namespace and every ClusterEgress.
func (r *Reconciler) statefulSetPolicies(obj interface{}) []string {
	sts, ok := obj.(*appsv1.StatefulSet)
	if !ok {
		return nil
	}
	keys := r.clusterPolicies()
	egs, _ := r.egresses.Egresses(sts.Namespace).List(labels.Everything())
	for _, e := range egs {
		keys = append(keys, r.policyOf(e)...)
	}
	return keys
}

// servicePolicies are the Egresses in a Service's namespace that refer to
// it.
func (r *Reconciler) servicePolicies(obj interface{}) []string {
	svc, ok := obj.(*corev1.Service)
	if !ok {
		return nil
	}
	var keys []string
	egs, _ := r.egresses.Egresses(svc.Namespace).List(labels.Everything())
	for _, e := range egs {
		if e.Spec.ServiceRef != nil && e.Spec.ServiceRef.Name == svc.Name {
			keys = append(keys, r.policyOf(e)...)
		}
	}
	for _, ing := range svc.Status.LoadBalancer.Ingress {
		keys = append(keys, r.addressOwners(ing.IP)...)
	}
	return keys
}

func (r *Reconciler) clusterPolicies() []string {
	var keys []string
	cegs, _ := r.clusterEgresses.List(labels.Everything())
	for _, c := range cegs {
		keys = append(keys, r.policyOf(c)...)
	}
	return keys
}

func (r *Reconciler) allPolicies() []string {
	keys := r.clusterPolicies()
	egs, _ := r.egresses.List(labels.Everything())
	for _, e := range egs {
		keys = append(keys, r.policyOf(e)...)
	}
	return keys
}

// Keys returns every policy key, for ForceSync.
func (r *Reconciler) Keys() []string {
	if !r.synced.Load() || !r.enabled.Load() {
		return nil
	}
	return append(append(append(r.allPolicies(), r.nodeKeys()...), r.tombstoneKeys()...), r.addressKeys()...)
}

// Live is always nil: the allocator's egress work runs on the work queue,
// whose liveness internal/k8s already tracks.
func (r *Reconciler) Live() error { return nil }

// Synced reports whether egress has replayed its state, or has none.
func (r *Reconciler) Synced() bool {
	return r.synced.Load()
}

// Sync processes one queue key on the allocator's queue goroutine.
func (r *Reconciler) Sync(key string) error {
	if !r.synced.Load() || !r.enabled.Load() {
		return nil
	}
	if obj, ok := strings.CutPrefix(key, writePrefix); ok {
		return r.writeDone(obj)
	}
	if node, ok := strings.CutPrefix(key, nodePrefix); ok {
		return r.syncNodeState(node)
	}
	if name, ok := strings.CutPrefix(key, tombstonePrefix); ok {
		return r.expireTombstone(name)
	}
	if name, ok := strings.CutPrefix(key, addressPrefix); ok {
		return r.syncAddress(name)
	}
	ref, err := parsePolicyKey(key)
	if err != nil {
		logging.Info(r.logger, "op", "egressSync", "key", key, "error", err)
		return nil
	}
	return r.reconcile(ref)
}

// parsePolicyKey parses egress.PolicyRef.String.
func parsePolicyKey(key string) (egress.PolicyRef, error) {
	parts := strings.Split(key, "/")
	switch {
	case len(parts) == 3 && parts[0] == "egress":
		return egress.PolicyRef{Kind: egress.KindEgress, Namespace: parts[1], Name: parts[2]}, nil
	case len(parts) == 2 && parts[0] == "clusteregress":
		return egress.PolicyRef{Kind: egress.KindClusterEgress, Name: parts[1]}, nil
	}
	return egress.PolicyRef{}, fmt.Errorf("not an egress policy key")
}

// writeOwner is the queue key a write belongs to, and its lane.
type writeOwner struct {
	key      string
	priority bool
}

// write submits a write of the object key, owned by the queue key owner.
// An object whose last writes were refused waits out its backoff: its
// owner is reconciled again when the backoff ends (writeDone).
func (r *Reconciler) write(owner, key string, priority bool, w func(context.Context) error) {
	if f, ok := r.failing[key]; ok && time.Now().Before(f.until) {
		// Not written: what statusWritten recorded for it isn't so, and
		// an EgressEndpoints isn't being created.
		delete(r.lastStatus, key)
		delete(r.creating, strings.TrimPrefix(key, "EgressEndpoints/"))
		return
	}
	r.writeOwner[key] = writeOwner{key: owner, priority: priority}
	r.writer.submit(key, priority, w)
}

// failure is an object's run of refused writes: how many, and until when
// the next waits.
type failure struct {
	n     int
	until time.Time
}

// The backoff of an object whose writes are refused: a lasting refusal (a
// stale CRD's validation, a webhook) is retried at most every
// writeBackoffMax, not as fast as the API answers.
var writeBackoffFirst, writeBackoffMax = 250 * time.Millisecond, 5 * time.Minute

// writeDone collects a finished write's outcome. A failed write requeues
// its owner, which recomputes and rewrites it from fresh informer state.
func (r *Reconciler) writeDone(obj string) error {
	err, ok := r.writer.done(obj)
	if !ok {
		return nil
	}
	owner := r.writeOwner[obj]
	if !r.writer.inProgress(obj) {
		delete(r.writeOwner, obj)
		delete(r.creating, strings.TrimPrefix(obj, "EgressEndpoints/"))
	}
	if d, ok := r.deferred[obj]; ok && !r.writer.inProgress(obj) {
		delete(r.deferred, obj)
		r.enqueue(d.key, d.priority || owner.priority)
	}
	if err != nil {
		delete(r.lastStatus, obj)
		f := r.failing[obj]
		f.n++
		d := writeBackoffMax
		if f.n < 32 {
			d = min(writeBackoffFirst<<(f.n-1), writeBackoffMax)
		}
		f.until = time.Now().Add(d) // the API's time, not the gating clock (r.now)
		r.failing[obj] = f
		if f.n == 1 {
			logging.Info(r.logger, "op", "egressWrite", "object", obj, "error", err, "msg", "write refused; retrying with backoff")
		} else {
			logging.Debug(r.logger, "op", "egressWrite", "object", obj, "error", err, "failures", f.n, "retryIn", d.String())
		}
		if owner.key != "" {
			time.AfterFunc(d, func() { r.enqueue(owner.key, owner.priority) })
		}
		return nil
	}
	if f, ok := r.failing[obj]; ok {
		delete(r.failing, obj)
		logging.Info(r.logger, "op", "egressWrite", "object", obj, "failures", f.n, "msg", "written after refusals")
	}
	return nil
}

// reconcile brings one policy's selection, addresses, slices and status in
// line with its spec and the cluster (§5.1). Each stage writes only what
// changed.
func (r *Reconciler) reconcile(ref egress.PolicyRef) error {
	p, found, err := r.load(ref)
	if err != nil {
		return err
	}
	if !found {
		r.retireOrphans(ref)
		laggingNodes.DeleteLabelValues(ref.String()) // its alert stops with it
		redactedPolicies.Delete(ref.String())
		return nil
	}
	run := &run{p: p, conds: conditions{}}
	r.scope(run)
	deleting := p.meta.DeletionTimestamp != nil
	if deleting {
		run.revoked, run.retained = true, false
	}
	if !run.revoked && !run.retained {
		r.selectPods(run)
		policyEffective(run)
	}
	r.syncMembers(run)
	var addrs []address
	var eps map[string]*purelbv2.EgressEndpoints
	if !run.revoked && !run.retained {
		addrs = r.allocate(run)
		eps = r.syncEndpoints(run, addrs)
		// The addresses carry the policy's skipIPv6DAD, which no
		// EgressEndpoints change announces.
		for name := range eps {
			if a, err := r.addresses.EgressAddresses(r.namespace).Get(name); err == nil &&
				!apiequality.Semantic.DeepEqual(a.Spec.SkipIPv6DAD, p.spec.SkipIPv6DAD) && a.Spec.SharedWith == nil {
				r.enqueue(addressPrefix+name, false)
			}
		}
		r.nodeConditions(run, eps)
	}
	if !run.retained {
		r.syncFinalizer(run, r.retire(run, addrs), deleting || run.disallowed)
	}
	r.syncStatus(run, addrs, eps)
	logging.Debug(r.logger, "op", "egressReconcile", "policy", ref.String(),
		"selected", run.sel.selected, "revoked", run.revoked, "retained", run.retained)
	return nil
}
