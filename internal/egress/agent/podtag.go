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
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cilium/ebpf"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"purelb.io/internal/bpfpin"
	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/logging"
)

// podTagPrefix names pl_pod_tag's links, pinned as pl_pod_tag-<device>.
const podTagPrefix = "pl_pod_tag-"

// dpPod is one pod as pl_pod_tag treats it; failClosed: a FailClosed
// policy selects it (holdFirst).
type dpPod struct {
	name       string // namespace/name, for logs
	v4, v6     netip.Addr
	podSet     uint8
	hold       bool
	failClosed bool
	// dev is the host-side device its CNI ADD named, 0 for none; mac the
	// pod interface's MAC the ADD gave, zero for none.
	dev int
	mac [6]byte
}

// dpPods is the pod-node state's pods for the datapath, sorted by name.
func dpPods(pn *podNode) []dpPod {
	out := make([]dpPod, 0, len(pn.pods))
	for _, name := range slices.Sorted(maps.Keys(pn.pods)) {
		st := pn.pods[name]
		p := dpPod{name: name, podSet: st.podSet, hold: st.hold, failClosed: st.failClosed, dev: st.dev, mac: st.mac}
		for _, ip := range st.ips {
			if ip.Is4() && !p.v4.IsValid() {
				p.v4 = ip
			} else if ip.Is6() && !p.v6.IsValid() {
				p.v6 = ip
			}
		}
		if p.v4.IsValid() || p.v6.IsValid() {
			out = append(out, p)
		}
	}
	return out
}

// seedPodSets is the plan a restarted agent starts from: the pod-set ids
// the pinned pod_devs map gives this node's pods, so a pod keeps its id
// across the restart (D12). A conflicting recovery (two pod-sets claiming
// one id) is left out.
func seedPodSets(in pnInput, recovered map[netip.Addr]uint8) *podNode {
	first := planPodNode(in, nil)
	prev := &podNode{setIDs: map[string]uint8{}, sets: map[uint8]podSet{}}
	for _, st := range first.pods {
		if st.podSet == 0 {
			continue
		}
		set := first.sets[st.podSet]
		for _, ip := range st.ips {
			id, ok := recovered[ip]
			if !ok || id == 0 {
				continue
			}
			if have, ok := prev.setIDs[set.key]; ok && have != id {
				continue
			}
			if other, ok := prev.sets[id]; ok && other.key != set.key {
				continue
			}
			prev.setIDs[set.key], prev.sets[id] = id, set
		}
	}
	return prev
}

// recoveredPodSets reads the pinned pod_devs map an earlier agent left:
// each pod address's pod-set id.
func recoveredPodSets(pinDir string) map[netip.Addr]uint8 {
	out := map[netip.Addr]uint8{}
	if !bpfpin.Usable(pinDir) {
		return out
	}
	devs, err := datapath.PinnedPodDevs(pinDir)
	if err != nil {
		return out
	}
	for _, d := range devs {
		for _, ip := range []netip.Addr{d.V4, d.V6} {
			if ip.IsValid() && d.PodSet != 0 {
				out[ip] = d.PodSet
			}
		}
	}
	return out
}

// clusterAPI is the cluster networks the API shows (design 6.3): every
// Node's podCIDRs and addresses, the Service CIDRs, the API server's
// addresses, and the agent's excludedNetworks and podNetworks; with the
// fixed link-local, multicast and broadcast networks. The datapath adds the
// pod ranges this node's routes show.
func (a *Agent) clusterAPI(s *session) []netip.Prefix {
	set := map[netip.Prefix]bool{}
	add := func(cidr string) {
		if p, err := netip.ParsePrefix(cidr); err == nil {
			set[p.Masked()] = true
		} else if ip, err := netip.ParseAddr(cidr); err == nil {
			set[netip.PrefixFrom(ip, ip.BitLen())] = true
		}
	}
	for _, p := range datapath.FixedClusterNetworks {
		set[p] = true
	}
	for _, obj := range s.nodes.List() {
		n := obj.(*corev1.Node)
		for _, c := range n.Spec.PodCIDRs {
			add(c)
		}
		for _, addr := range n.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP || addr.Type == corev1.NodeExternalIP {
				add(addr.Address)
			}
		}
	}
	if s.serviceCIDRs != nil {
		for _, obj := range s.serviceCIDRs.List() {
			for _, c := range obj.(*networkingv1.ServiceCIDR).Spec.CIDRs {
				add(c)
			}
		}
	}
	for _, obj := range s.apiServer.List() {
		for _, ep := range obj.(*discoveryv1.EndpointSlice).Endpoints {
			for _, addr := range ep.Addresses {
				add(addr)
			}
		}
	}
	for _, c := range s.spec.ExcludedNetworks {
		add(c)
	}
	for _, c := range s.spec.PodNetworks {
		add(c)
	}
	out := slices.Collect(maps.Keys(set))
	slices.SortFunc(out, func(x, y netip.Prefix) int {
		if c := x.Addr().Compare(y.Addr()); c != 0 {
			return c
		}
		return x.Bits() - y.Bits()
	})
	return out
}

// nodeAddrs are every Node's InternalIPs and ExternalIPs: a route through
// one reaches a cluster network (design 6.3).
func nodeAddrs(s *session) map[netip.Addr]bool {
	out := map[netip.Addr]bool{}
	for _, obj := range s.nodes.List() {
		for _, addr := range obj.(*corev1.Node).Status.Addresses {
			if addr.Type != corev1.NodeInternalIP && addr.Type != corev1.NodeExternalIP {
				continue
			}
			if ip, err := netip.ParseAddr(addr.Address); err == nil {
				out[ip] = true
			}
		}
	}
	return out
}

// holdFirst is an agent start's first step for its pods (design 8.1): the
// pods a FailClosed policy selects that no earlier agent programmed (no
// pinned entry has their address: started in the CNI boot window, or
// while no agent ran, after a reboot) get pl_pod_tag's hold before
// anything classifies; syncPodDevs lifts it, after the table, where the
// pod's slot is ready. Datapath goroutine only.
func (a *Agent) holdFirst(st *dpState, w dpWant) error {
	have, err := st.objs.RecoverPodDevs()
	if err != nil {
		return fmt.Errorf("reading the pod devices: %w", err)
	}
	programmed := map[netip.Addr]bool{}
	for _, d := range have {
		for _, ip := range []netip.Addr{d.V4, d.V6} {
			if ip.IsValid() {
				programmed[ip] = true
			}
		}
	}
	var held []string
	pods := slices.Clone(w.pods)
	for i, p := range pods {
		if p.failClosed && !p.hold && !programmed[p.v4] && !programmed[p.v6] {
			pods[i].hold = true
			held = append(held, p.name)
		}
	}
	if len(held) == 0 {
		return nil
	}
	logging.Info(a.logger, "op", "egressPods", "node", a.node, "pods", held,
		"msg", "holding FailClosed pods no earlier agent programmed until their classifier is in place")
	w.pods = pods
	return a.syncPodDevs(st, w)
}

// syncPodDevs programs pl_pod_tag (D2): the cluster networks, then each
// local pod's device entry, then the program on each pod's host-side
// device, the devices found from the pods' addresses
// (datapath.PodDevices). A device no pod is known on yet is left alone.
// Until the pod-node state is planned (an agent restart), what the kernel
// holds is kept (D12). Datapath goroutine only.
func (a *Agent) syncPodDevs(st *dpState, w dpWant) error {
	routes, err := datapath.ClusterRoutes(st.nl, w.nodeAddrs)
	if err != nil {
		return fmt.Errorf("reading the routes: %w", err)
	}
	routes = datapath.WithoutCoveredBy(routes, w.cluster)
	cluster := append(slices.Clone(w.cluster), routes...)
	if err := st.objs.SyncCluster(cluster); err != nil {
		return fmt.Errorf("writing the cluster networks: %w", err)
	}
	if !w.podsKnown {
		return nil
	}
	full := a.rescanDevs.Swap(false)
	if st.linkAt == nil {
		st.linkAt = map[string]time.Time{}
	}
	// The devices pods' CNI ADDs named are read until they have the pod's
	// address; other new devices wait for a search (user decision
	// 2026-11-22: during a burst of new pods, reading every new device
	// still without its address on every apply took seconds).
	named := map[int][]netip.Addr{}
	for _, p := range w.pods {
		if p.dev > 0 {
			for _, ip := range []netip.Addr{p.v4, p.v6} {
				if ip.IsValid() {
					named[p.dev] = append(named[p.dev], ip)
				}
			}
		}
	}
	// A pod an ADD waits for is read again on its device (the one its ADD
	// named, else the one it is tagged on) when the device's last read
	// began before the ADD: its tag must rest on a later read
	// (tagView.ready), and the cache skips a named device that already
	// holds the pod's address, which left such an ADD to the reconcile.
	again := map[int]bool{}
	if waiting := a.waitingSeqs(); len(waiting) > 0 {
		for _, p := range w.pods {
			for _, ip := range []netip.Addr{p.v4, p.v6} {
				s, ok := waiting[ip]
				if !ok {
					continue
				}
				dev := p.dev
				if dev <= 0 {
					dev = st.tagDevs[ip].Ifindex
				}
				if dev > 0 && st.podDevs.SeqOf(dev) <= s {
					again[dev] = true
				}
			}
		}
	}
	devs, read, err := st.podDevs.Refresh(st.nl, datapath.PodDevRead{Full: full, Named: named, Again: again})
	search := false
	if err == nil {
		// A planned pod with no device: no ADD named it (a pod older than
		// the plugin), or the device named wasn't its. Search new devices
		// and those without an address, and read again those whose
		// addresses no planned pod has: read before they had the pod's
		// address (a CNI can give the families one at a time).
		matched := map[int]bool{}
		for _, p := range w.pods {
			found := false
			for _, ip := range []netip.Addr{p.v4, p.v6} {
				if d, ok := devs[ip]; ok {
					matched[d.Ifindex], found = true, true
				}
			}
			search = search || (!found && (p.v4.IsValid() || p.v6.IsValid()))
		}
		if search {
			again := map[int]bool{}
			for _, d := range devs {
				if !matched[d.Ifindex] {
					again[d.Ifindex] = true
				}
			}
			var more int
			devs, more, err = st.podDevs.Refresh(st.nl, datapath.PodDevRead{Named: named, Search: true, Again: again})
			read += more
		}
	}
	if err != nil {
		a.rescanDevs.Store(true) // the retry reads them all
		return fmt.Errorf("finding the pod devices: %w", err)
	}
	logging.Debug(a.logger, "op", "egressPods", "node", a.node, "full", full, "search", search, "named", len(named),
		"read", read, "msg", "pod devices read")
	type entry struct {
		dev datapath.PodDevice
		pd  datapath.PodDev
	}
	want := map[int]entry{}
	disproved := map[int]bool{}
	for _, p := range w.pods {
		dev, ok := devs[p.v4]
		if !ok {
			dev, ok = devs[p.v6]
		}
		// The device the pod's ADD named, when it holds the pod's address
		// (two devices can, while an earlier pod's is torn down); one that
		// doesn't is noted, and the device found by address is used.
		if p.dev > 0 {
			if named, has := st.podDevs.Device(p.dev); has && (st.podDevs.Holds(p.dev, p.v4) || st.podDevs.Holds(p.dev, p.v6)) {
				dev, ok = named, true
			} else if has {
				disproved[p.dev] = true
			}
		}
		if !ok {
			continue // not wired yet: the next apply follows
		}
		want[dev.Ifindex] = entry{dev: dev, pd: datapath.PodDev{V4: p.v4, V6: p.v6, PodSet: p.podSet, Hold: p.hold, MAC: dev.MAC}}
	}
	var errs []error
	have, err := st.objs.RecoverPodDevs()
	if err != nil {
		return fmt.Errorf("reading the pod devices: %w", err)
	}
	set := map[int]bool{}
	for ifindex, e := range want {
		if have[ifindex] != e.pd {
			// A repair is an entry no longer as written; one the plan
			// changes is not.
			if written, ok := st.byPass[ifindex]; ok && st.repairing && have[ifindex] != written {
				podRepairs.WithLabelValues("entry").Inc()
				st.repairs = append(st.repairs, e.dev.Name)
			}
			if err := st.objs.SetPodDev(ifindex, e.pd); err != nil {
				errs = append(errs, err)
				continue
			}
			if _, ok := st.byPass[ifindex]; ok {
				st.byPass[ifindex] = e.pd
			}
		}
		set[ifindex] = true
	}
	for ifindex := range have {
		if _, ok := want[ifindex]; !ok {
			errs = append(errs, st.objs.DeletePodDev(ifindex))
		}
	}
	keep := map[netip.Addr]int{}
	for ifindex, e := range want {
		for _, ip := range []netip.Addr{e.pd.V4, e.pd.V6} {
			if ip.IsValid() {
				keep[ip] = ifindex
			}
		}
	}
	if n, err := st.objs.SweepPodSrc(keep); err != nil {
		errs = append(errs, err)
	} else if n > 0 && st.repairing {
		podRepairs.WithLabelValues("pod_src").Add(float64(n))
	}

	wantLinks := map[string]datapath.PodDevice{}
	st.podBySrc = false
	for _, e := range want {
		wantLinks[podTagPrefix+e.dev.Name] = e.dev
		if e.dev.Kind == "netkit" {
			st.podBySrc = true // no ingress device at the NIC (measured)
		}
	}
	for name, l := range st.links {
		if !strings.HasPrefix(name, podTagPrefix) {
			continue
		}
		// Its place in the chain is checked when a check is due (headCheckAt:
		// a CNI attaches its own programs as it sets the pod up, after the
		// device appears) and at each full pass; each check is a query the
		// kernel serializes.
		if d, ok := wantLinks[name]; ok && st.linkIfs[name] == d.Ifindex {
			if !full && !a.headDue(st, name) {
				continue
			}
			if podTagAtHead(st, d) {
				a.headChecked(st, name)
				continue
			}
			a.reattaching(name, d.Ifindex)
		}
		if err := detach(l); err != nil && !errors.Is(err, ebpf.ErrNotSupported) {
			// The device is gone with its link: nothing to detach.
			logging.Debug(a.logger, "op", "egressPods", "node", a.node, "link", name, "error", err)
		}
		delete(st.links, name)
		delete(st.linkIfs, name)
		delete(st.linkAt, name)
		delete(st.linkChecks, name)
	}
	for _, name := range slices.Sorted(maps.Keys(wantLinks)) {
		if _, ok := st.links[name]; ok {
			continue
		}
		d := wantLinks[name]
		if _, ok := st.byPass[d.Ifindex]; ok && st.repairing {
			podRepairs.WithLabelValues("link").Inc()
			st.repairs = append(st.repairs, d.Name)
		}
		l, err := attachPodTag(st, name, d)
		if err != nil {
			errs = append(errs, fmt.Errorf("attaching %s: %w", name, err))
			continue
		}
		st.links[name], st.linkIfs[name], st.linkAt[name] = l, d.Ifindex, a.now()
		delete(st.linkChecks, name)
	}
	a.armChecks(st)
	if st.pinDir != "" {
		if _, err := bpfpin.Sweep(st.pinDir, podTagPrefix, func(path string) bool {
			_, ok := st.links[filepath.Base(path)]
			return ok
		}); err != nil {
			errs = append(errs, err)
		}
	}
	// What a CNI ADD may count on: the device's entry and its program.
	prev := st.tagged
	maps.DeleteFunc(st.byPass, func(ifindex int, _ datapath.PodDev) bool { _, ok := want[ifindex]; return !ok })
	st.tagged, st.tagDevs, st.tagSeq = map[netip.Addr]datapath.PodDev{}, map[netip.Addr]datapath.PodDevice{}, map[netip.Addr]uint64{}
	st.disproved = disproved
	for ifindex, e := range want {
		if _, ok := st.links[podTagPrefix+e.dev.Name]; ok && set[ifindex] {
			if _, was4 := prev[e.pd.V4]; !was4 {
				if _, was6 := prev[e.pd.V6]; !was6 {
					podsTagged.WithLabelValues(runFull.String()).Inc() // a pod newly tagged
				}
			}
			for _, ip := range []netip.Addr{e.pd.V4, e.pd.V6} {
				if ip.IsValid() {
					st.tagged[ip], st.tagDevs[ip], st.tagSeq[ip] = e.pd, e.dev, st.podDevs.SeqOf(ifindex)
				}
			}
		}
	}
	logging.Debug(a.logger, "op", "egressPods", "node", a.node, "devices", len(want), "tagged", len(wantLinks),
		"cluster", len(cluster), "msg", "pod devices programmed")
	return errors.Join(errs...)
}
