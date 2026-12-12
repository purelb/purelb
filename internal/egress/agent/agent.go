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

// Package agent is the node agent's side of egress. Its control work runs
// on the agent's work queue (D-conc); kernel work runs on one datapath
// goroutine fed by the queue goroutine. The agent reaches it only through
// egresshook.
package agent

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"

	"purelb.io/internal/bpfpin"
	"purelb.io/internal/egress/cnisock"
	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/egresshook"
	"purelb.io/internal/logging"
	"purelb.io/internal/replyroute"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
	"purelb.io/pkg/generated/clientset/versioned"
	"purelb.io/pkg/generated/informers/externalversions"
	listers "purelb.io/pkg/generated/listers/purelb/v2"
)

// resync is the informers' resync period.
const resync = 10 * time.Minute

// Queue keys.
const (
	// keyConfig turns egress on or off after a config delivery.
	keyConfig = "agent:config"
	// keyNode recomputes this node's EgressNodeState status.
	keyNode = "agent:node"
	// keyPods recomputes the pod-node state: slots, pod-sets and this
	// node's pods.
	keyPods = "agent:pods"
)

// Agent is the node agent's egress controller. Its state belongs to the
// agent's queue goroutine, which calls Start and Sync; Configure runs on
// the CR-controller goroutine and the informers' handlers only enqueue,
// so what they share is atomic.
type Agent struct {
	logger    log.Logger
	node      string
	namespace string // PureLB's

	// config is the latest delivery's egress spec for this node, nil
	// until the first delivery. Written by Configure.
	config atomic.Pointer[delivery]
	// enqueue adds a key to the work queue; nil until Start.
	enqueue atomic.Pointer[func(string, bool)]

	// crds is whether egress is installed: its CRDs served and its
	// EgressNodeState readable. Set once discovery has answered.
	crds   atomic.Bool
	kube   kubernetes.Interface
	purelb versioned.Interface

	// on is the running egress session, nil while egress is off on this
	// node. Queue goroutine only.
	on *session
	// configured is whether a config delivery has been acted on. Queue
	// goroutine only.
	configured bool

	// elect is the node's Lease election, set before Start.
	elect Elector

	status *statusWriter
	runner *runner
	// dp is the datapath goroutine's state; apply brings it in line with
	// a desired state (tests replace it).
	dp    *dpState
	apply func(dpWant) (*purelbv2.EgressCapability, error)
	// tear removes the datapath (D26; tests replace it).
	tear func() error
	// capability is the datapath's last probe, nil before the first.
	// Written by the datapath goroutine, read by the queue goroutine.
	capability atomic.Pointer[purelbv2.EgressCapability]
	// pools are the pool interfaces' ifindexes, for the route watcher.
	// Written by the datapath goroutine.
	pools atomic.Pointer[map[int]bool]
	// acks are the EgressEndpoints generations the datapath last
	// installed, for status.announcing (D6). Written by the datapath
	// goroutine.
	acks atomic.Pointer[[]purelbv2.EgressAnnouncing]
	// specAck is the EgressNodeState spec generation the datapath last
	// installed whole (status.observedGeneration, D6); drained the
	// Draining slices it found no flows of; ctFlushed the retired mark
	// values whose flows it deleted, free to be used again (D18). Written
	// by the datapath goroutine.
	specAck   atomic.Int64
	drained   atomic.Pointer[[]purelbv2.EgressDrained]
	ctFlushed atomic.Pointer[map[uint8]bool]
	// tableSlots reads the slots an earlier agent left in the nft table
	// (tests replace it).
	tableSlots func() (map[uint8]datapath.SlotNAT, error)

	// guard is the node's address guard, nil without one; guarded the
	// addresses egress has put in it. Queue goroutine only.
	guard   Guard
	guarded map[netip.Addr]bool
	// services are the Service addresses this node announces, with the
	// Services announcing each (Inherit); placements how the LB path
	// places every Service address, by Service, for steering to a shared
	// address's holders. Queue goroutine only.
	services   map[netip.Addr]map[string]bool
	placements map[netip.Addr]map[string]egresshook.ServicePlacement
	// elected are the local addresses asked of the election, forgotten
	// there once they are gone. Queue goroutine only.
	elected map[string]bool

	// placer places dedicated addresses (the announcer). placed are the
	// ones placed, shared the held shared ones (placed by their Service),
	// dadFailed the placed ones logged as failing DAD; partitionTimer
	// syncs when the lease would count as partitioned. Queue goroutine
	// only.
	placer         egresshook.Placer
	placed         map[netip.Addr]placement
	shared         map[netip.Addr]bool
	dadFailed      map[netip.Addr]*dadBackoff
	partitionTimer *time.Timer
	// installed are the addresses the datapath last installed held.
	// Written by the datapath goroutine.
	installed atomic.Pointer[map[netip.Addr]bool]
	// placedSet is placed's addresses, for the address watcher. Written
	// by the queue goroutine.
	placedSet atomic.Pointer[map[netip.Addr]bool]
	// dadLost are placed addresses the kernel deleted while tentative:
	// DAD failed. Stored by the address watcher.
	dadLost sync.Map // netip.Addr: true
	// addrFlags lists the node's addresses and their IFA flags.
	addrFlags func() (map[netip.Addr]int, error)

	// podnode is the pod-node state last planned, and podsWant its pods
	// and stageWant its nft program as the datapath last got them. Queue
	// goroutine only.
	podnode   *podNode
	podsWant  []dpPod
	stageWant *datapath.PodStage

	// flows is the running flow log (queue goroutine only); it names
	// flows by flowView (from the queue goroutine) and the mark byte in
	// use (from the datapath goroutine).
	flows    *flowLog
	flowView atomic.Pointer[flowView]
	markByte atomic.Uint32
	// replies is the LB's reply steering, nil without it: it shares the
	// mark byte (told by the datapath goroutine) and src_valid_mark.
	replies atomic.Pointer[replyroute.Owner]
	// checkTable asks the next apply to read the egress table back from
	// the kernel (datapath.TableIntact): set by the nftables watch when the
	// table loses something and by the periodic reconcile (for element
	// deletions, which no event names), taken by the datapath goroutine.
	// Reading the whole table back on every apply was most of its cost.
	checkTable atomic.Bool
	// metricsDue: the metrics tick asked for a publish the datapath
	// goroutine hasn't made yet (publishDue).
	metricsDue atomic.Bool
	// rescanDevs asks the next apply to read every pod device's peer and
	// check every pl_pod_tag link's place in its chain: set by the periodic
	// reconcile and when the link watch (re)subscribes, for what no event
	// names; taken by the datapath goroutine. Between them an apply reads
	// only new or changed devices (datapath.PodDevCache).
	rescanDevs atomic.Bool
	// nftPort is the netlink port ID of the datapath goroutine's nftables
	// connection while it is open, 0 otherwise: written by that goroutine
	// (openNft, dropNft), read by the nftables watch, which ignores the
	// deletions its own table rewrites make. Each rewrite deletes and
	// re-adds the table's objects, and kicking on those was half of a pod
	// burst's datapath applies (measured).
	nftPort atomic.Uint32
	// devFacts are the pod devices' link events' facts, by ifindex
	// (datapath.LinkFacts), for a pod pass to read a device without
	// reading it; goneDevs the pod devices deleted since the datapath last
	// looked. Written by the link watch, read by the datapath goroutine.
	devFacts sync.Map
	goneDevs sync.Map
	// clusterNets are the cluster networks the datapath last applied, for
	// the route watch (watchRoutes). Written by the datapath goroutine.
	clusterNets atomic.Pointer[[]netip.Prefix]
	// fullRunning is set while the datapath goroutine runs a full apply:
	// an ADD arriving then waits for it (addWaitedFull).
	fullRunning atomic.Bool
	// startingUntil is until when (Unix nanoseconds) this node has a pod
	// starting (trackStarting), 0 for none: the reconcile's full apply
	// waits while it does. Written by the queue goroutine, read by the
	// datapath goroutine (holdReconcile).
	startingUntil atomic.Int64
	// owed are the causes a full apply is owed for (runkind.go): set by
	// the watchers, the reconcile and retries, taken by the datapath
	// goroutine at each run's start.
	owed atomic.Uint32
	// foreignMarks are the other netfilter rules' mark uses as last read
	// (refreshMarks): written by watchMarks and by a session's first
	// apply, read by the datapath goroutine; nil at a session's start.
	foreignMarks atomic.Pointer[markRead]

	// faults are this node's address problems, conds its conditions and
	// claimed its claims, as last reported. Queue goroutine only.
	faults  map[netip.Addr]purelbv2.EgressAddressFault
	conds   []metav1.Condition
	claimed []string
	// health is what the datapath last found. Written by the datapath
	// goroutine.
	health atomic.Pointer[dpHealth]
	// probing are the tunnel peers being probed (runProbes); sendProbe
	// sends one probe (tests replace it).
	probing   atomic.Pointer[map[netip.Addr]probeTarget]
	sendProbe func(from, to netip.Addr, port int, pkt []byte) error

	// sockPath is the CNI plugin's socket, snapPath its snapshot (D35),
	// recordDir its sandbox records (design 8.1), desiredPath and
	// statusPath the files the agent and the purelb-cni installer tell
	// each other by (D34), cniHold ADD's longest wait, cniUnseen its wait
	// for a pod not seen yet (cniUnseenWait), and unchainWait
	// teardown's for the installer (tests use their own);
	// sandboxes are the pod sandboxes the plugin reported, over the socket
	// or in its records, by container id, and waiters its ADDs waiting for
	// their pods (§8.1). Stored by the socket's goroutines and, from the
	// records, the queue goroutine, which reads and prunes them.
	sockPath    string
	snapPath    string
	recordDir   string
	desiredPath string
	statusPath  string
	cniHold     time.Duration
	cniUnseen   time.Duration
	unchainWait time.Duration
	sandboxes   sync.Map // string: *cniSandbox
	waiters     sync.Map // string: *waiter
	// tags are the pods the datapath last tagged (tagView), published
	// whole by the datapath goroutine.
	tags atomic.Pointer[tagView]
	// readSeq numbers the datapath's pod device reads (PodDevCache.Seq):
	// an ADD notes it on arrival, and is answered only from a read
	// numbered after.
	readSeq atomic.Uint64
	// installer is the purelb-cni installer's last status. Written by its
	// poller.
	installer atomic.Pointer[cnisock.InstallerStatus]
	// stage is what this session's stage probe found (nil: not yet),
	// prober the sandbox asked to probe; probeCounts reads the probe's
	// counters (tests use their own). Written by the queue and socket
	// goroutines.
	stage atomic.Pointer[stageResult]
	// ebpfApplied: the datapath last applied the planned state with the
	// eBPF stage installed: what a FailClosed pod waits for (user 2026-11-03).
	ebpfApplied atomic.Bool
	prober      atomic.Pointer[probeTicket]
	probeCounts func() (map[string]datapath.ProbeCount, error)
	// injectProbe sends the probe as a running pod's (datapath.InjectProbe);
	// injectAfter is when the next may be (queue goroutine only).
	injectProbe func(datapath.PodDevice, []netip.Addr) error
	injectAfter time.Time

	// events records events on pods; nil until Start.
	events record.EventRecorder

	now func() time.Time
	// statusInterval is the status writer's interval, installerPoll how
	// often the installer's status is read; tests shorten them.
	statusInterval, installerPoll time.Duration
}

// delivery is what egress takes from one config delivery: this node's
// egress spec, nil when no LBNodeAgent for this node has one, and the
// ServiceGroups by name. Read-only once stored.
type delivery struct {
	spec   *purelbv2.LBNodeAgentEgressSpec
	groups map[string]*purelbv2.ServiceGroup
}

// session is what runs while egress is enabled on this node.
type session struct {
	// seq numbers the session (sessionSeq).
	seq    uint64
	stop   chan struct{}
	spec   purelbv2.LBNodeAgentEgressSpec
	synced atomic.Bool
	// started is when the session started; syncedAt when its caches
	// synced (written before synced is set, read after it is seen set);
	// converged is set by the datapath goroutine at its first full apply
	// (the restart convergence, Verification 4).
	started, syncedAt time.Time
	converged         atomic.Bool
	// egressReady is that this node's lease says its routed egress
	// addresses are in place (markEgressReady). Queue goroutine only.
	egressReady bool
	nodeStates  listers.EgressNodeStateLister
	nodes       cache.Indexer
	// addresses are every egress address (EgressAddress); watches the
	// scoped EgressEndpoints watches (D6). Queue goroutine only.
	addresses listers.EgressAddressNamespaceLister
	watches   map[string]*eeWatch
	// snap writes the CNI plugin's snapshot from the pod-node plan;
	// reported are the pods reported as started without the plugin
	// (syncRecords). Queue goroutine only.
	snap     *snapshotWriter
	reported map[types.UID]bool
	// firstSeen is when each pod still starting was first seen without
	// an address (trackStarting). Queue goroutine only.
	firstSeen map[types.UID]time.Time
	// For the pod-node stage: this node's pods, the policies, namespaces
	// and Services (serviceRef selectors).
	pods            cache.Indexer
	egresses        listers.EgressLister
	clusterEgresses listers.ClusterEgressLister
	namespaces      cache.Indexer
	services        cache.Indexer
	// For the cluster networks: the Service CIDRs (nil where the API
	// doesn't serve them) and the API server's EndpointSlices.
	serviceCIDRs cache.Indexer
	apiServer    cache.Indexer
}

var (
	_ egresshook.Agent      = (*Agent)(nil)
	_ egresshook.Controller = (*Agent)(nil)
)

// New returns the agent's egress controller for node; Start brings it up.
func New(logger log.Logger, node, namespace string) *Agent {
	a := &Agent{logger: logger, node: node, namespace: namespace, runner: newRunner(), now: time.Now,
		statusInterval: statusInterval, installerPoll: installerPoll, dp: &dpState{pinRoot: bpfpin.Dir},
		guarded: map[netip.Addr]bool{}, services: map[netip.Addr]map[string]bool{},
		placements: map[netip.Addr]map[string]egresshook.ServicePlacement{},
		placed:     map[netip.Addr]placement{}, dadFailed: map[netip.Addr]*dadBackoff{}, addrFlags: listAddrFlags,
		tableSlots: tableSlots, sockPath: cnisock.DefaultPath, snapPath: cnisock.SnapshotPath,
		recordDir: cnisock.RecordDir, desiredPath: cnisock.DesiredPath, statusPath: cnisock.StatusPath, probeCounts: readProbeCounts,
		injectProbe: datapath.InjectProbe,
		cniHold:     cniHold, cniUnseen: cniUnseenWait, unchainWait: unchainWait}
	a.apply, a.tear, a.sendProbe = a.applyDatapath, a.teardown, a.sendUDPProbe
	a.runner.idle = a.runIdle
	return a
}

// Configure takes a config delivery, its agents already filtered to this
// node in precedence order: the egress spec of the first LBNodeAgent that
// has one (the rule the allocator's slot budget uses), and the
// ServiceGroups. It runs on the CR-controller goroutine.
func (a *Agent) Configure(cfg *purelbv2.Config) {
	d := &delivery{groups: map[string]*purelbv2.ServiceGroup{}, spec: purelbv2.EgressSpecFor(cfg.Agents).DeepCopy()}
	for _, g := range cfg.Groups {
		d.groups[g.Name] = g
	}
	a.config.Store(d)
	a.add(keyConfig, false)
	a.add(keyPods, false) // groups: scope and priority ceilings
}

// add enqueues key once Start has run; Start enqueues keyConfig itself.
func (a *Agent) add(key string, priority bool) {
	if f := a.enqueue.Load(); f != nil {
		(*f)(key, priority)
	}
}

// Start discovers the egress CRDs. Without them egress stays off on this
// node whatever its LBNodeAgent says.
func (a *Agent) Start(stop <-chan struct{}, cfg *rest.Config, enqueue func(string, bool)) error {
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	purelb, err := versioned.NewForConfig(cfg)
	if err != nil {
		return err
	}
	return a.start(stop, kube, purelb, enqueue)
}

// start is Start with the clients built.
func (a *Agent) start(stop <-chan struct{}, kube kubernetes.Interface, purelb versioned.Interface, enqueue func(string, bool)) error {
	a.kube, a.purelb = kube, purelb
	installed, err := crdsInstalled(kube)
	if err != nil {
		// Unknown: egress stays off here while discovery is retried, not
		// until the agent restarts.
		logging.Info(a.logger, "op", "egressStart", "error", err,
			"msg", "could not discover the egress CRDs; egress waits while discovery is retried")
		go a.rediscover(stop, kube, purelb, enqueue)
		return nil
	}
	a.begin(stop, kube, purelb, enqueue, installed)
	return nil
}

// rediscover retries a discovery that failed at start, backing off to
// discoverMax, then starts egress as start would have.
func (a *Agent) rediscover(stop <-chan struct{}, kube kubernetes.Interface, purelb versioned.Interface, enqueue func(string, bool)) {
	for delay := discoverFirst; ; delay = min(2*delay, discoverMax) {
		select {
		case <-stop:
			return
		case <-time.After(delay):
		}
		installed, err := crdsInstalled(kube)
		if err != nil {
			logging.Debug(a.logger, "op", "egressStart", "error", err, "msg", "discovering the egress CRDs")
			continue
		}
		logging.Info(a.logger, "op", "egressStart", "installed", installed, "msg", "egress CRDs discovered")
		a.begin(stop, kube, purelb, enqueue, installed)
		return
	}
}

// The discovery retry's backoff.
var discoverFirst, discoverMax = time.Second, 30 * time.Second

// begin starts egress once discovery has answered: off without the CRDs
// or the RBAC to read this node's EgressNodeState.
func (a *Agent) begin(stop <-chan struct{}, kube kubernetes.Interface, purelb versioned.Interface, enqueue func(string, bool), installed bool) {
	if !installed {
		logging.Info(a.logger, "op", "egressStart", "msg", "egress CRDs not installed; egress is off")
		return
	}
	// Helm installs the egress CRDs with every release, and a manifest
	// install without egress leaves an earlier install's; egress's RBAC
	// comes only with egress. Without it every status write is refused
	// and retried for good.
	ctx, cancel := apiContext()
	_, err := purelb.PurelbV2().EgressNodeStates().Get(ctx, a.node, metav1.GetOptions{})
	cancel()
	if k8serrors.IsForbidden(err) {
		logging.Info(a.logger, "op", "egressStart", "msg",
			"the egress CRDs are installed but this agent may not read its EgressNodeState: egress isn't installed "+
				"(Helm egress.enabled=false, or a manifest without egress); egress is off")
		return
	}
	a.crds.Store(true)
	b := record.NewBroadcaster()
	b.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: kube.CoreV1().Events("")})
	a.events = b.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "purelb-egress"})
	a.status = newStatusWriter(a.logger, a.node, kube, purelb)
	a.status.interval = a.statusInterval
	go a.status.run(stop)
	go a.runner.run(stop)
	a.enqueue.Store(&enqueue)
	enqueue(keyConfig, false)
}

// crdsInstalled reports whether the API server serves EgressNodeState; a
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
		if r.Name == "egressnodestates" {
			return true, nil
		}
	}
	return false, nil
}

// Sync processes one egress key on the agent's queue goroutine.
func (a *Agent) Sync(key string) error {
	if !a.crds.Load() {
		return nil
	}
	switch key {
	case keyConfig:
		a.syncConfig()
	case keyNode:
		a.syncNode()
	case keyPods:
		a.syncPods()
	case keyDatapath:
		a.syncDatapath()
	case keyTeardown:
		a.syncTeardown()
	case keyCNI:
		a.syncCNI()
	}
	return nil
}

// Keys returns the agent's keys, for ForceSync. It runs on the caller's
// goroutine, so it reads no queue-goroutine state. ForceSync follows Lease
// membership, which the pod-node state doesn't read: its own informers
// and Configure queue keyPods.
func (a *Agent) Keys() []string {
	return []string{keyConfig, keyNode, keyDatapath}
}

// Live fails once one datapath item has run for longer than
// livenessStuckAfter.
func (a *Agent) Live() error {
	return a.runner.live(a.now())
}

// syncConfig turns egress on or off to match the latest delivery (D-idle:
// with egress off nothing egress runs, not even an informer).
func (a *Agent) syncConfig() {
	d := a.config.Load()
	if d == nil {
		return // no delivery yet
	}
	want := d.spec != nil && d.spec.Enabled
	first := !a.configured
	a.configured = true
	switch {
	case want && a.on == nil:
		a.startSession(*d.spec)
	case want && !equality.Semantic.DeepEqual(a.on.spec, *d.spec):
		a.on.spec = *d.spec
		a.syncDatapath()
	case !want && a.on != nil:
		done := a.on.snap.done
		a.stopSession()
		a.endDatapath(done)
	case !want && first:
		// Egress may have been on before this agent started: remove
		// what an earlier agent left (D26), if anything.
		a.endDatapath(nil)
	}
	a.syncFlowLog()
}

// startSession starts egress's informers and its first capability probe.
func (a *Agent) startSession(spec purelbv2.LBNodeAgentEgressSpec) {
	s := &session{seq: sessionSeq.Add(1), stop: make(chan struct{}), spec: spec, watches: map[string]*eeWatch{}, reported: map[types.UID]bool{},
		firstSeen: map[types.UID]time.Time{}, started: time.Now(),
		snap: newSnapshotWriter(a.logger, a.node, a.snapPath, a.desiredPath,
			cnisock.PluginEntry(a.namespace, logging.GetLevel().String()))}
	a.restoreStage()
	own := externalversions.NewSharedInformerFactoryWithOptions(a.purelb, resync,
		externalversions.WithTweakListOptions(func(o *metav1.ListOptions) {
			o.FieldSelector = fields.OneTermEqualSelector("metadata.name", a.node).String()
		}))
	kf := kubeinformers.NewSharedInformerFactory(a.kube, resync)
	ens := own.Purelb().V2().EgressNodeStates()
	nodes := kf.Core().V1().Nodes().Informer()
	if err := nodes.SetTransform(slimNode); err != nil {
		logging.Info(a.logger, "op", "egressStart", "error", err)
		return
	}
	s.nodeStates, s.nodes = ens.Lister(), nodes.GetIndexer()
	// Every egress address, on every egress node (§6.10, D6).
	pf := externalversions.NewSharedInformerFactoryWithOptions(a.purelb, resync, externalversions.WithNamespace(a.namespace))
	eas := pf.Purelb().V2().EgressAddresses()
	s.addresses = eas.Lister().EgressAddresses(a.namespace)
	kickDP := func(interface{}) {
		a.add(keyDatapath, false)
		a.add(keyPods, false) // which policies are in force
	}
	_, _ = eas.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: kickDP, DeleteFunc: kickDP,
		UpdateFunc: func(_, o interface{}) { kickDP(o) }})

	// The status is recomputed when this node's own objects change; the
	// datapath when any node's underlay addresses (nodes map) or labels
	// (eligibility) do.
	mine := func(obj interface{}) {
		if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = t.Obj
		}
		if m, ok := obj.(metav1.Object); ok && m.GetName() == a.node {
			a.add(keyNode, false)
		}
	}
	// The spec (this node's slices) feeds the pod-node state; the status
	// is the agent's own writes.
	minePods := func(obj interface{}) {
		mine(obj)
		a.add(keyPods, false)
	}
	_, _ = ens.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: minePods, DeleteFunc: minePods,
		UpdateFunc: func(o, n interface{}) {
			if !equality.Semantic.DeepEqual(o.(*purelbv2.EgressNodeState).Spec, n.(*purelbv2.EgressNodeState).Spec) {
				minePods(n)
				return
			}
			mine(n)
		}})
	nodeChanged := func(obj interface{}) {
		mine(obj)
		a.add(keyDatapath, false)
	}
	// A node's labels decide its eligibility (the D29 label and
	// announcerNodeSelector, §5.5), so a label change re-runs the holder
	// decision as an address change does.
	_, _ = nodes.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: nodeChanged, DeleteFunc: nodeChanged,
		UpdateFunc: func(o, n interface{}) {
			on, nn := o.(*corev1.Node), n.(*corev1.Node)
			if !equality.Semantic.DeepEqual(on.Status.Addresses, nn.Status.Addresses) ||
				!equality.Semantic.DeepEqual(on.Labels, nn.Labels) ||
				!equality.Semantic.DeepEqual(on.Spec.PodCIDRs, nn.Spec.PodCIDRs) {
				nodeChanged(n)
			}
		}})

	podInformers, err := a.podNodeInformers(s, kf)
	if err != nil {
		logging.Info(a.logger, "op", "egressStart", "error", err)
		return
	}

	own.Start(s.stop)
	kf.Start(s.stop)
	pf.Start(s.stop)
	for _, start := range podInformers.start {
		start(s.stop)
	}
	// Each watcher's events, and its resubscriptions (for what it missed),
	// owe a full apply for its cause (runkind.go); pod devices' events
	// owe none (podDevEvent).
	// The table is checked against the kernel only when something may
	// have changed it: a deletion the nftables watch sees (or a
	// resubscription, for what it missed), and each periodic reconcile.
	nftKick := a.owe(oweNft)
	a.foreignMarks.Store(nil) // the session's first apply reads them
	go a.watchMarks(s.stop, a.owe(oweMarks))
	go watchRoutes(a.logger, s.stop, a.poolSet, func() []netip.Prefix {
		if p := a.clusterNets.Load(); p != nil {
			return *p
		}
		return nil
	}, a.owe(oweRoutes))
	linksKick := a.owe(oweLinks)
	go watchTunnel(a.logger, s.stop, a.owe(oweTunnel), a.podDevEvent, func() {
		a.devFacts.Clear() // what was missed is read again
		a.rescanDevs.Store(true)
		linksKick()
	})
	go watchNft(a.logger, s.stop, func(p uint32) bool { return p != 0 && p == a.nftPort.Load() }, func() {
		a.checkTable.Store(true)
		nftKick()
	})
	go watchRules(a.logger, s.stop, a.owe(oweRules))
	go watchAddrs(a.logger, s.stop, a.placedAddrs, func(addr netip.Addr) { a.dadLost.Store(addr, true) }, a.owe(oweAddrs))
	go a.runProbes(s)
	go a.runMTUProbes(s)
	go a.serveCNI(s)
	snapshots.Store(s.snap)
	go s.snap.run(s.stop)
	go a.pollInstaller(s.stop)
	go func() {
		t := time.NewTicker(metricsInterval)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				a.metricsDue.Store(true)
				a.runner.poke()
			}
		}
	}()
	reconcile := a.owe(oweReconcile)
	go func() {
		t := time.NewTicker(reconcileInterval)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				reconcile() // the full apply that runs it reads every device and the table (run)
			}
		}
	}()
	go func() {
		synced := append([]cache.InformerSynced{ens.Informer().HasSynced, nodes.HasSynced, eas.Informer().HasSynced},
			podInformers.synced...)
		if !cache.WaitForCacheSync(s.stop, synced...) {
			return
		}
		s.syncedAt = time.Now()
		logging.Info(a.logger, "op", "egressStart", "node", a.node, "sync", s.syncedAt.Sub(s.started).String(),
			"msg", "egress caches synced")
		s.synced.Store(true)
		a.add(keyDatapath, false)
		a.add(keyPods, false)
	}()
	a.on = s
	egressIdle.Store(false)
	logging.Info(a.logger, "op", "egressEnable", "node", a.node, "msg", "egress enabled on this node")
}

// restoreStage keeps the eBPF stage an earlier agent ran: its flows are in the
// pinned maps, and with no new pod this agent would never probe (a reboot loses
// the pins, and the next selected pod's ADD probes).
func (a *Agent) restoreStage() {
	if bpfpin.Usable(a.dp.pinRoot) && datapath.PinnedEBPFStage(a.dp.pinRoot) {
		a.stage.Store(&stageResult{stage: cnisock.StageBypassed, detail: "as an earlier agent's stage probe found"})
		logging.Info(a.logger, "op", "egressStageProbe", "node", a.node, "stage", cnisock.StageBypassed,
			"msg", "keeping the eBPF pod stage an earlier agent ran")
	}
}

// placedAddrs is the addresses egress last placed.
func (a *Agent) placedAddrs() map[netip.Addr]bool {
	if p := a.placedSet.Load(); p != nil {
		return *p
	}
	return nil
}

// SetReplyRoute hands egress the LB's reply steering.
func (a *Agent) SetReplyRoute(r *replyroute.Owner) {
	a.replies.Store(r)
}

// PoolInterface reports whether ifindex is one of the pool interfaces the
// datapath last mirrored.
func (a *Agent) PoolInterface(ifindex int) bool {
	return a.poolSet()[ifindex]
}

// poolSet is the pool interfaces the datapath last mirrored.
func (a *Agent) poolSet() map[int]bool {
	if p := a.pools.Load(); p != nil {
		return *p
	}
	return nil
}

// stopSession stops egress's informers and takes its addresses out of the
// guard.
func (a *Agent) stopSession() {
	for _, w := range a.on.watches {
		close(w.stop)
	}
	close(a.on.stop)
	snapshots.CompareAndSwap(a.on.snap, nil)
	if a.on.egressReady {
		a.elect.SetEgressReady(false)
	}
	a.on = nil
	a.startingUntil.Store(0)
	a.syncFlowLog()
	a.flowView.Store(nil)
	if a.guard != nil {
		for addr := range a.guarded {
			if err := a.guard.UpdateEgress(addr, false, nil, nil); err != nil {
				logging.Info(a.logger, "op", "egressDisable", "node", a.node, "address", addr, "error", err)
			}
		}
	}
	a.guarded = map[netip.Addr]bool{}
	a.withdrawPlaced("egress disabled")
	a.shared, a.faults, a.conds, a.podnode, a.podsWant, a.stageWant, a.claimed = nil, nil, nil, nil, nil, nil, nil
	a.installed.Store(nil)
	a.tags.Store(nil)
	a.installer.Store(nil)
	a.stage.Store(nil)
	a.ebpfApplied.Store(false)
	a.prober.Store(nil)
	a.injectAfter = time.Time{}
	a.probing.Store(nil)
	cniUnrecorded.Set(0)
	a.acks.Store(nil)
	a.specAck.Store(0)
	a.drained.Store(nil)
	a.ctFlushed.Store(nil)
	logging.Info(a.logger, "op", "egressDisable", "node", a.node, "msg", "egress disabled on this node")
}

// syncNode hands this node's EgressNodeState status to the status writer.
func (a *Agent) syncNode() {
	s := a.on
	if s == nil || !s.synced.Load() {
		return
	}
	c := a.capability.Load()
	if c == nil {
		return // first probe still running
	}
	c = c.DeepCopy()
	c.Underlay = underlay(s.nodes, a.node)
	c.Slots = &purelbv2.EgressSlots{Capacity: slotBudget}
	c.PodNodeStage = "Unprobed"
	if r := a.stage.Load(); r != nil {
		c.PodNodeStage = "Netfilter"
		if r.stage == cnisock.StageBypassed {
			c.PodNodeStage = "EBPF"
		}
	}
	var claims []string
	if pn := a.podnode; pn != nil {
		c.Slots.Used, c.Slots.PodSets = int32(pn.used()), int32(len(pn.sets))
		claims = pn.claims
	}
	h := a.health.Load()
	st := &purelbv2.EgressNodeStateStatus{Capability: c, AddressFaults: a.faultList(h),
		Conditions: a.nodeConditions(c, h, a.podnode), ObservedGeneration: a.specAck.Load(), Programmed: programmed()}
	for _, ee := range claims {
		st.Claims = append(st.Claims, purelbv2.EgressClaim{Endpoints: ee})
	}
	if d := a.drained.Load(); d != nil {
		// Only slices Draining now: a report the datapath made before the
		// slice changed is stale.
		draining := map[purelbv2.EgressDrained]bool{}
		if ns, err := s.nodeStates.Get(a.node); err == nil {
			for _, sl := range ns.Spec.Slices {
				if sl.State == "Draining" {
					draining[purelbv2.EgressDrained{Endpoints: sl.Endpoints, Index: sl.Index}] = true
				}
			}
		}
		for _, x := range *d {
			if draining[x] {
				st.Drained = append(st.Drained, x)
			}
		}
	}
	if acks := a.acks.Load(); acks != nil {
		// Only what this node announces now: an address it holds but
		// couldn't place isn't announced, and gates nothing (D6).
		for _, ack := range *acks {
			addr, err := netip.ParseAddr(ack.Address)
			if _, placed := a.placed[addr]; err == nil && (placed || a.shared[addr]) {
				st.Announcing = append(st.Announcing, ack)
			}
		}
	}
	// A new claim is written at once (D6), acks at most once a second.
	if slices.ContainsFunc(claims, func(ee string) bool { return !slices.Contains(a.claimed, ee) }) {
		a.status.setNow(st)
	} else {
		a.status.set(st)
	}
	a.claimed = claims
}

// underlay is the node's InternalIPs, one per family (D3).
func underlay(nodes cache.Indexer, name string) *purelbv2.EgressUnderlay {
	obj, ok, _ := nodes.GetByKey(name)
	if !ok {
		return nil
	}
	u := &purelbv2.EgressUnderlay{}
	for _, a := range obj.(*corev1.Node).Status.Addresses {
		ip := net.ParseIP(a.Address)
		if a.Type != corev1.NodeInternalIP || ip == nil {
			continue
		}
		if ip.To4() != nil && u.IPv4 == "" {
			u.IPv4 = a.Address
		} else if ip.To4() == nil && u.IPv6 == "" {
			u.IPv6 = a.Address
		}
	}
	if *u == (purelbv2.EgressUnderlay{}) {
		return nil
	}
	return u
}

// slimNode is a Node informer transform keeping what egress reads: name,
// UID, labels, podCIDRs and addresses.
func slimNode(obj interface{}) (interface{}, error) {
	n, ok := obj.(*corev1.Node)
	if !ok {
		return obj, nil
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: n.Name, UID: n.UID, Labels: n.Labels, ResourceVersion: n.ResourceVersion},
		Spec:       corev1.NodeSpec{PodCIDRs: n.Spec.PodCIDRs},
		Status:     corev1.NodeStatus{Addresses: n.Status.Addresses},
	}, nil
}

// PrepareShutdown runs at the start of a graceful shutdown, after the
// work-queue goroutine has stopped, while the lease still stands: egress
// repoints this node's pods' slots off the addresses it holds (D7), then
// withdraws the addresses it placed (design 5.5).
func (a *Agent) PrepareShutdown() {
	if a.on == nil {
		return
	}
	a.repoint()
	a.withdrawPlaced("shutdown")
}

// apiContext bounds one API call, as internal/k8s does.
func apiContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}
