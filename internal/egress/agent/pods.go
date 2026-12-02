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

package agent

import (
	"maps"
	"net/netip"
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"purelb.io/internal/egress"
	"purelb.io/internal/egress/cnisock"
	"purelb.io/internal/k8s"
	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
	"purelb.io/pkg/generated/informers/externalversions"
)

// podNodeInformers are the pod-node stage's informers, to start and wait
// for with the session's.
type podNodeInformers struct {
	start  []func(<-chan struct{})
	synced []cache.InformerSynced
}

// slimPod is the pod informer's transform. It keeps the static pods'
// config.mirror annotation, which sandboxUID matches CNI requests by.
var slimPod = k8s.SlimPod(purelbv2.EgressOptOutAnnotation, corev1.MirrorPodAnnotationKey)

// podNodeInformers sets up the pod-node stage's informers on s: this
// node's pods only (field selector, §11.3), and the policies, namespaces
// and Services its pods are selected by. Any change recomputes the
// pod-node state.
func (a *Agent) podNodeInformers(s *session, kf kubeinformers.SharedInformerFactory) (podNodeInformers, error) {
	kick := func() { a.add(keyPods, false) }
	handler := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(interface{}) { kick() },
		UpdateFunc: func(_, _ interface{}) { kick() },
		DeleteFunc: func(interface{}) { kick() },
	}
	pf := kubeinformers.NewSharedInformerFactoryWithOptions(a.kube, resync,
		kubeinformers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", a.node).String()
		}))
	pods := pf.Core().V1().Pods().Informer()
	if err := pods.SetTransform(slimPod); err != nil {
		return podNodeInformers{}, err
	}
	nss := kf.Core().V1().Namespaces().Informer()
	if err := nss.SetTransform(slimNamespace); err != nil {
		return podNodeInformers{}, err
	}
	svcs := kf.Core().V1().Services().Informer()
	if err := svcs.SetTransform(slimService); err != nil {
		return podNodeInformers{}, err
	}
	ef := externalversions.NewSharedInformerFactory(a.purelb, resync)
	egs := ef.Purelb().V2().Egresses()
	cegs := ef.Purelb().V2().ClusterEgresses()
	// Updates count only where they can change selection: Services and
	// namespaces update often for reasons selection never reads.
	changed := func(read func(interface{}) interface{}) cache.ResourceEventHandlerFuncs {
		h := handler
		h.UpdateFunc = func(o, n interface{}) {
			if !equality.Semantic.DeepEqual(read(o), read(n)) {
				kick()
			}
		}
		return h
	}
	_, _ = pods.AddEventHandler(changed(func(o interface{}) interface{} {
		p := o.(*corev1.Pod)
		return []interface{}{p.Labels, p.Annotations, p.Status.Phase, p.Status.PodIPs, p.DeletionTimestamp == nil}
	}))
	_, _ = nss.AddEventHandler(changed(func(o interface{}) interface{} { return o.(*corev1.Namespace).Labels }))
	_, _ = svcs.AddEventHandler(changed(func(o interface{}) interface{} { return o.(*corev1.Service).Spec.Selector }))
	// Policies: their spec, not their status, which the allocator rewrites
	// as pods come and go and which every agent would otherwise hold and
	// replan for. Only a new generation (a spec change) counts.
	for _, inf := range []cache.SharedIndexInformer{egs.Informer(), cegs.Informer()} {
		if err := inf.SetTransform(slimPolicy); err != nil {
			return podNodeInformers{}, err
		}
		h := handler
		h.UpdateFunc = func(o, n interface{}) {
			if policyChanged(o, n) {
				kick()
			}
		}
		_, _ = inf.AddEventHandler(h)
	}
	s.pods, s.namespaces, s.services = pods.GetIndexer(), nss.GetIndexer(), svcs.GetIndexer()
	s.egresses, s.clusterEgresses = egs.Lister(), cegs.Lister()
	inf := podNodeInformers{
		start:  []func(<-chan struct{}){pf.Start, ef.Start},
		synced: []cache.InformerSynced{pods.HasSynced, nss.HasSynced, svcs.HasSynced, egs.Informer().HasSynced, cegs.Informer().HasSynced},
	}

	// The cluster networks (design 6.3): the Service CIDRs, and the API
	// server's addresses, which may lie outside every cluster CIDR.
	kickDP := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(interface{}) { a.add(keyDatapath, false) },
		UpdateFunc: func(_, _ interface{}) { a.add(keyDatapath, false) },
		DeleteFunc: func(interface{}) { a.add(keyDatapath, false) },
	}
	af := kubeinformers.NewSharedInformerFactoryWithOptions(a.kube, resync, kubeinformers.WithNamespace(corev1.NamespaceDefault),
		kubeinformers.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.LabelSelector = discoveryv1.LabelServiceName + "=kubernetes"
		}))
	eps := af.Discovery().V1().EndpointSlices().Informer()
	_, _ = eps.AddEventHandler(kickDP)
	s.apiServer = eps.GetIndexer()
	inf.start = append(inf.start, af.Start)
	inf.synced = append(inf.synced, eps.HasSynced)
	if serviceCIDRsServed(a.kube) {
		cidrs := kf.Networking().V1().ServiceCIDRs().Informer()
		_, _ = cidrs.AddEventHandler(kickDP)
		s.serviceCIDRs = cidrs.GetIndexer()
		inf.synced = append(inf.synced, cidrs.HasSynced)
	} else {
		logging.Info(a.logger, "op", "egressStart", "node", a.node,
			"msg", "the API serves no ServiceCIDRs (networking.k8s.io/v1): list the Service CIDRs in the LBNodeAgent's excludedNetworks")
	}
	return inf, nil
}

// serviceCIDRsServed reports whether the API serves networking.k8s.io/v1
// ServiceCIDRs (Kubernetes 1.33 and later).
func serviceCIDRsServed(kube kubernetes.Interface) bool {
	res, err := kube.Discovery().ServerResourcesForGroupVersion(networkingv1.SchemeGroupVersion.String())
	if err != nil {
		return false
	}
	for _, r := range res.APIResources {
		if r.Name == "servicecidrs" {
			return true
		}
	}
	return false
}

// syncPods recomputes the pod-node state.
func (a *Agent) syncPods() {
	s := a.on
	if s == nil || !s.synced.Load() {
		return
	}
	a.settled()
	in := a.podNodeInput(s)
	a.trackStarting(s, in.pods)
	prev := a.podnode
	if prev == nil {
		// The session's first plan: keep the pod-set ids an earlier
		// agent left in the pinned maps, and the slot ids in its table
		// (D12), which conntrack carries.
		prev = seedPodSets(in, recoveredPodSets(a.dp.pinRoot))
		recovered, err := a.tableSlots()
		if err == nil && a.stage.Load() != nil && a.stage.Load().stage == cnisock.StageBypassed {
			recovered, err = a.pinnedSlots() // the flows' slots are in the NAT map
		}
		if err != nil {
			logging.Info(a.logger, "op", "egressPods", "node", a.node, "error", err,
				"msg", "reading the slots an earlier agent left; numbering them afresh")
		}
		seedSlots(prev, in, recovered)
	}
	pn := planPodNode(in, prev)
	if len(pn.short) > 0 && (a.podnode == nil || !slices.Equal(a.podnode.short, pn.short)) {
		logging.Info(a.logger, "op", "egressPods", "node", a.node, "used", pn.used(), "capacity", slotBudget,
			"short", pn.short, "msg", "slot budget exhausted: these get no slot")
	}
	a.podnode = pn
	s.snap.set(snapshotOf(pn, in.pods, s.spec))
	logging.Debug(a.logger, "op", "egressPods", "node", a.node, "slots", len(pn.slots), "podSets", len(pn.sets),
		"pods", len(pn.pods), "retired", len(pn.retired))
	a.add(keyNode, false) // capability.slots and SlotsExhausted
	r := a.stage.Load()
	pods, stage := dpPods(pn), stagePlan(pn, in, markShift(s.spec), r == nil || r.stage != cnisock.StageMark)
	a.flowView.Store(newFlowView(pn, pods))
	// A new spec generation is acked once installed, changed or not.
	if !slices.Equal(pods, a.podsWant) || a.podsWant == nil || !reflect.DeepEqual(stage, a.stageWant) ||
		prev.generation != pn.generation || !maps.Equal(prev.retired, pn.retired) {
		a.podsWant, a.stageWant = pods, stage
		a.add(keyDatapath, false)
	}
	a.add(keyCNI, false) // ADDs of pods that need nothing installed
}

// podNodeInput gathers planPodNode's input from the session's caches.
func (a *Agent) podNodeInput(s *session) pnInput {
	d := a.config.Load()
	in := pnInput{namespaces: map[string]*corev1.Namespace{}, owners: map[string]egress.PolicyRef{},
		reservedCluster: int(s.spec.ReservedClusterSlots), inUse: a.ctInUse}
	var groups []*purelbv2.ServiceGroup
	if d != nil {
		for _, g := range d.groups {
			groups = append(groups, g)
		}
	}
	in.bindings = purelbv2.BindNamespaces(groups)
	if ns, err := s.nodeStates.Get(a.node); err == nil {
		in.spec, in.generation = ns.Spec, ns.Generation
	}
	for _, o := range s.pods.List() {
		if pod := o.(*corev1.Pod); pod.Spec.NodeName == a.node {
			in.pods = append(in.pods, pod)
		}
	}
	in.ips, in.ended, in.devs = a.sandboxInput(in.pods)
	in.unstaged, in.netkit, in.probing = a.stage.Load() == nil, map[netip.Addr]bool{}, map[string]bool{}
	if tv := a.tags.Load(); tv != nil {
		for ip, dev := range tv.devs {
			in.netkit[ip] = dev.Kind == "netkit"
		}
	}
	a.waiters.Range(func(_, v any) bool {
		w := v.(*waiter)
		in.probing[w.namespace+"/"+w.name] = true
		return true
	})
	if t := a.prober.Load(); t != nil {
		in.probing[t.pod] = true
		if v, ok := a.sandboxes.Load(t.container); ok {
			sb := v.(*cniSandbox)
			in.probing[sb.namespace+"/"+sb.name] = true
		}
	}
	for _, o := range s.namespaces.List() {
		ns := o.(*corev1.Namespace)
		in.namespaces[ns.Name] = ns
	}

	// A policy is in force on this node while it holds an Active address;
	// each address names its policy and resolved group.
	eas, _ := s.addresses.List(labels.Everything())
	groupOf := map[egress.PolicyRef]string{}
	addrs := map[egress.PolicyRef][]netip.Addr{}
	for _, ea := range eas {
		ref := egress.PolicyRef{Kind: ea.Labels[egress.LabelKind], Namespace: ea.Labels[egress.LabelNamespace],
			Name: ea.Labels[egress.LabelName]}
		in.owners[ea.Name] = ref
		if ea.Spec.State == "Active" {
			groupOf[ref] = ea.Spec.ServiceGroup
			if addr, err := netip.ParseAddr(ea.Spec.Address); err == nil {
				addrs[ref] = append(addrs[ref], addr)
			}
		}
	}
	for ref, group := range groupOf {
		var sg *purelbv2.ServiceGroup
		if d != nil {
			sg = d.groups[group]
		}
		if p := a.pnPolicy(s, ref, group, sg); p != nil {
			p.addrs = addrs[ref]
			slices.SortFunc(p.addrs, netip.Addr.Compare)
			in.policies = append(in.policies, p)
		}
	}
	return in
}

// pnPolicy loads policy ref for a pod node, nil when it is gone or its
// selector can't be used.
func (a *Agent) pnPolicy(s *session, ref egress.PolicyRef, group string, sg *purelbv2.ServiceGroup) *pnPolicy {
	if ref.Kind == egress.KindClusterEgress {
		c, err := s.clusterEgresses.Get(ref.Name)
		if err != nil {
			return nil
		}
		pods, err1 := metav1.LabelSelectorAsSelector(&c.Spec.PodSelector)
		nss, err2 := metav1.LabelSelectorAsSelector(&c.Spec.NamespaceSelector)
		if err1 != nil || err2 != nil {
			return nil
		}
		prio, _ := egress.EffectivePriority(c.Spec.Priority, true, sg)
		return &pnPolicy{ref: ref, rank: egress.Rank{Priority: prio, Created: c.CreationTimestamp.Time, UID: string(c.UID)},
			spec: c.Spec.EgressPolicy, optOut: c.Spec.OptOut, pods: pods, namespaces: nss,
			admittedOnly: c.Spec.NamespaceScope == "AdmittedOnly", group: group, sg: sg}
	}
	e, err := s.egresses.Egresses(ref.Namespace).Get(ref.Name)
	if err != nil {
		return nil
	}
	var pods labels.Selector
	switch {
	case e.Spec.ServiceRef != nil:
		// As the allocator: a Service that is gone, isn't a LoadBalancer
		// or has no selector selects no pod (§5.8).
		obj, ok, _ := s.services.GetByKey(e.Namespace + "/" + e.Spec.ServiceRef.Name)
		if !ok || obj.(*corev1.Service).Spec.Type != corev1.ServiceTypeLoadBalancer ||
			len(obj.(*corev1.Service).Spec.Selector) == 0 {
			return nil
		}
		pods = labels.SelectorFromSet(obj.(*corev1.Service).Spec.Selector)
	case e.Spec.PodSelector != nil:
		if pods, err = metav1.LabelSelectorAsSelector(e.Spec.PodSelector); err != nil {
			return nil
		}
	default:
		return nil
	}
	prio, _ := egress.EffectivePriority(e.Spec.Priority, false, sg)
	return &pnPolicy{ref: ref, rank: egress.Rank{Priority: prio, Created: e.CreationTimestamp.Time, UID: string(e.UID)},
		spec: e.Spec.EgressPolicy, optOut: e.Spec.OptOut, pods: pods, group: group, sg: sg}
}

// slimNamespace is a Namespace informer transform keeping its name and
// labels.
func slimNamespace(obj interface{}) (interface{}, error) {
	ns, ok := obj.(*corev1.Namespace)
	if !ok {
		return obj, nil
	}
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns.Name, Labels: ns.Labels, ResourceVersion: ns.ResourceVersion}}, nil
}

// slimService is a Service informer transform keeping its name, type and
// selector.
func slimService(obj interface{}) (interface{}, error) {
	svc, ok := obj.(*corev1.Service)
	if !ok {
		return obj, nil
	}
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: svc.Name, Namespace: svc.Namespace, ResourceVersion: svc.ResourceVersion},
		Spec: corev1.ServiceSpec{Type: svc.Spec.Type, Selector: svc.Spec.Selector}}, nil
}

// policyChanged reports whether a policy update can change what the agent
// plans: a new generation (spec) or labels, never status alone.
func policyChanged(o, n interface{}) bool {
	om, ok1 := o.(metav1.Object)
	nm, ok2 := n.(metav1.Object)
	return !ok1 || !ok2 || om.GetGeneration() != nm.GetGeneration() || !equality.Semantic.DeepEqual(om.GetLabels(), nm.GetLabels())
}

// slimPolicy is an Egress or ClusterEgress as the agent keeps it: no
// status, no managed fields.
func slimPolicy(obj interface{}) (interface{}, error) {
	switch p := obj.(type) {
	case *purelbv2.Egress:
		p = p.DeepCopy()
		p.Status, p.ManagedFields = purelbv2.EgressStatus{}, nil
		return p, nil
	case *purelbv2.ClusterEgress:
		p = p.DeepCopy()
		p.Status, p.ManagedFields = purelbv2.EgressStatus{}, nil
		return p, nil
	}
	return obj, nil
}
