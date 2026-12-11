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
	"net/netip"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"

	"purelb.io/internal/egress"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// PolicyEffective reasons (§4.8).
const (
	reasonOutrankedBy        = "OutrankedBy"
	reasonPartiallyOutranked = "PartiallyOutranked"
)

// idxMemberPod indexes EgressMembers by the "namespace/name" of each pod
// they list.
const idxMemberPod = "memberPod"

func memberPodIndex(obj interface{}) ([]string, error) {
	m, ok := obj.(*purelbv2.EgressMembers)
	if !ok {
		return nil, nil
	}
	var out []string
	for _, n := range m.Spec.Nodes {
		for _, p := range n.Pods {
			ns := p.Namespace
			if ns == "" {
				ns = m.Labels[egress.LabelNamespace]
			}
			out = append(out, ns+"/"+p.Name)
		}
	}
	return out, nil
}

// outranking is what the higher-ranked policies selecting a policy's pods
// take from it (D24): every policy selecting a pod contributes, and the
// first whose destinations match a flow supplies its slot.
type outranking struct {
	by      map[string]bool // policies that take every destination of some pod
	partial bool            // some pod shares destinations with a higher policy
	// takes caches each other policy's verdict for this run: it depends
	// on the two policies only, not on the pod.
	takes map[egress.PolicyRef]take
}

// take is how much of a policy's destinations another policy takes.
type take uint8

const (
	takesNone take = iota
	takesSome
	takesAll
)

// outranked reports whether a higher-ranked policy that selects pod takes
// every destination the policy has for it, so it never supplies the pod's
// slot. The other policies' selections are their EgressMembers, which
// record exactly the pods they selected.
func (r *Reconciler) outranked(run *run, pod *corev1.Pod) bool {
	objs, _ := r.membersIdx.ByIndex(idxMemberPod, pod.Namespace+"/"+pod.Name)
	if run.outrank.by == nil {
		run.outrank.by = map[string]bool{}
		run.outrank.takes = map[egress.PolicyRef]take{}
	}
	full := false
	for _, o := range objs {
		ref, ok := r.ownerRef(o.(*purelbv2.EgressMembers).Labels)
		if !ok || ref == run.p.ref {
			continue
		}
		t, done := run.outrank.takes[ref]
		if !done {
			t = r.takes(run.p, ref)
			run.outrank.takes[ref] = t
		}
		switch t {
		case takesAll:
			run.outrank.by[ref.String()] = true
			full = true
		case takesSome:
			run.outrank.partial = true
		}
	}
	return full
}

// takes reports how much of p's destinations the policy ref takes from a
// pod both select: none unless ref ranks higher and is still contained.
func (r *Reconciler) takes(p *policy, ref egress.PolicyRef) take {
	q, found, _ := r.load(ref)
	switch {
	case !found || !egress.Before(q.rank(), p.rank()) || !contained(q):
		return takesNone
	}
	hi := r.inForce(q)
	switch {
	case !destinationsOverlap(hi, p.spec.Destinations):
		return takesNone
	case destinationsCover(hi, p.spec.Destinations):
		return takesAll
	}
	return takesSome
}

// inForce is p's destinations in the families it holds an Active address
// in. Nodes stage a policy only in those, so in another family its flows
// fall through to the next policy.
func (r *Reconciler) inForce(p *policy) purelbv2.EgressDestinations {
	var v4, v6 bool
	for _, a := range r.heldAddresses(p) {
		v4, v6 = v4 || a.ip.Is4(), v6 || !a.ip.Is4()
	}
	keep := func(entries []purelbv2.EgressDestination) []purelbv2.EgressDestination {
		var out []purelbv2.EgressDestination
		for _, e := range entries {
			var cidrs []string
			for _, c := range e.CIDRs {
				if pf, err := netip.ParsePrefix(c); err == nil && (pf.Addr().Is4() && v4 || !pf.Addr().Is4() && v6) {
					cidrs = append(cidrs, c)
				}
			}
			if len(cidrs) > 0 {
				e.CIDRs = cidrs
				out = append(out, e)
			}
		}
		return out
	}
	d := p.spec.Destinations
	return purelbv2.EgressDestinations{Include: keep(d.Include), Exclude: keep(d.Exclude)}
}

// policyEffective reports the outranking: OutrankedBy when every pod the
// policy would select is taken, PartiallyOutranked when some pod or some
// destinations are.
func policyEffective(run *run) {
	o := run.outrank
	if len(o.by) == 0 && !o.partial {
		return
	}
	by := make([]string, 0, len(o.by))
	for k := range o.by {
		by = append(by, k)
	}
	sort.Strings(by)
	if run.sel.selected == 0 && len(by) > 0 {
		run.conds.fail(condPolicyEffective, reasonOutrankedBy, "every selected pod's destinations are taken by %s", strings.Join(by, ", "))
		return
	}
	run.conds.fail(condPolicyEffective, reasonPartiallyOutranked, "higher-ranked policies take some selected pods or destinations: %s",
		strings.Join(by, ", "))
}

func (r *Reconciler) ownerRef(l map[string]string) (egress.PolicyRef, bool) {
	ref := egress.PolicyRef{Kind: l[egress.LabelKind], Namespace: l[egress.LabelNamespace], Name: l[egress.LabelName]}
	return ref, ref.Name != ""
}

// contained reports whether q's last published status has Contained True
// or not yet reported; a revoked policy takes nothing.
func contained(q *policy) bool {
	c := apimeta.FindStatusCondition(q.status.Conditions, condContained)
	return c == nil || c.Status != "False"
}

// destinationsCover reports whether hi matches every flow lo matches:
// each flow in lo's includes is in hi's includes and not in hi's
// excludes, or lo excludes it.
func destinationsCover(hi, lo purelbv2.EgressDestinations) bool {
	loEx, hiEx := boxes(lo.Exclude), boxes(hi.Exclude)
	hiOrLoEx := append(boxes(hi.Include), loEx...)
	for _, l := range boxes(lo.Include) {
		if !covered(l, hiOrLoEx) {
			return false
		}
		for _, h := range hiEx {
			if b, ok := l.intersect(h); ok && !covered(b, loEx) {
				return false
			}
		}
	}
	return true
}

// destinationsOverlap reports whether some flow is matched by both a and
// b: it is in an include of each and in neither's excludes. A flow a
// policy excludes falls through to the next policy, so it isn't shared.
func destinationsOverlap(a, b purelbv2.EgressDestinations) bool {
	ex := append(boxes(a.Exclude), boxes(b.Exclude)...)
	for _, x := range boxes(a.Include) {
		for _, y := range boxes(b.Include) {
			if i, ok := x.intersect(y); ok && !covered(i, ex) {
				return true
			}
		}
	}
	return false
}

// A flow is a destination address and a point on a port axis: TCP, UDP
// and SCTP take 65536 points each, from tcpBase, udpBase and sctpBase,
// and every other protocol one point, otherProtocols. A box is the flows
// in a range of addresses and a range of the axis, both inclusive.
type box struct {
	first, last netip.Addr
	lo, hi      uint32
}

const (
	tcpBase        = 0
	udpBase        = 1 << 16
	sctpBase       = 2 << 16
	otherProtocols = 3 << 16
)

// boxes returns the flows entries match, as the pod stage matches them:
// an entry without ports matches every protocol and port, one with ports
// only those ports of the protocols it lists (TCP by default).
func boxes(entries []purelbv2.EgressDestination) []box {
	var out []box
	for _, e := range entries {
		for _, c := range e.CIDRs {
			p, err := netip.ParsePrefix(c)
			if err != nil {
				continue
			}
			p = p.Masked()
			first, last := p.Addr(), lastAddr(p)
			if len(e.Ports) == 0 {
				out = append(out, box{first, last, tcpBase, otherProtocols})
				continue
			}
			for _, r := range e.Ports {
				base := uint32(tcpBase)
				switch r.Protocol {
				case string(corev1.ProtocolUDP):
					base = udpBase
				case string(corev1.ProtocolSCTP):
					base = sctpBase
				}
				end := r.Port
				if r.EndPort != nil {
					end = *r.EndPort
				}
				out = append(out, box{first, last, base + uint32(r.Port), base + uint32(end)})
			}
		}
	}
	return out
}

// lastAddr returns the highest address in p.
func lastAddr(p netip.Prefix) netip.Addr {
	a, bits := p.Addr().As16(), p.Bits()
	if p.Addr().Is4() {
		bits += 96
	}
	for i := bits; i < 128; i++ {
		a[i/8] |= 0x80 >> (i % 8)
	}
	if p.Addr().Is4() {
		return netip.AddrFrom16(a).Unmap()
	}
	return netip.AddrFrom16(a)
}

// intersect returns the flows in both b and c. Addresses of different
// families never meet: netip orders every IPv4 address before IPv6.
func (b box) intersect(c box) (box, bool) {
	i := box{first: b.first, last: b.last, lo: max(b.lo, c.lo), hi: min(b.hi, c.hi)}
	if c.first.Compare(i.first) > 0 {
		i.first = c.first
	}
	if c.last.Compare(i.last) < 0 {
		i.last = c.last
	}
	return i, i.first.Compare(i.last) <= 0 && i.lo <= i.hi
}

// covered reports whether every flow in b is in one of cs. Between two
// consecutive address edges of the boxes in cs, each of them holds the
// whole address range or none of it, so the port axis is checked once at
// each edge.
func covered(b box, cs []box) bool {
	var in []box
	edges := []netip.Addr{b.first}
	for _, c := range cs {
		c, ok := b.intersect(c)
		if !ok {
			continue
		}
		in = append(in, c)
		edges = append(edges, c.first)
		if c.last.Compare(b.last) < 0 {
			edges = append(edges, c.last.Next())
		}
	}
	for _, a := range edges {
		var at []box
		for _, c := range in {
			if c.first.Compare(a) <= 0 && a.Compare(c.last) <= 0 {
				at = append(at, c)
			}
		}
		sort.Slice(at, func(i, j int) bool { return at[i].lo < at[j].lo })
		next := b.lo // the lowest point not yet covered
		for _, c := range at {
			if c.lo > next {
				break
			}
			next = max(next, c.hi+1)
		}
		if next <= b.hi {
			return false
		}
	}
	return true
}
