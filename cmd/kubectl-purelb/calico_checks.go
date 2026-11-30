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
	"fmt"
	"net"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Calico records the address it autodetected for each node on the Node.
var calicoNodeAddressAnnotations = []string{"projectcalico.org/IPv4Address", "projectcalico.org/IPv6Address"}

// purelbAddresses is what validate knows to be PureLB's: its pools' ranges,
// and addresses PureLB placed that may come from no pool (external IPAM).
type purelbAddresses struct {
	ranges []namedRange
	addrs  map[string]string // address -> what holds it
}

type namedRange struct {
	name string
	r    ipRange
}

func (p purelbAddresses) owner(ip net.IP) (string, bool) {
	if o, ok := p.addrs[ip.String()]; ok {
		return o, true
	}
	for _, nr := range p.ranges {
		if nr.r.contains(ip) {
			return nr.name, true
		}
	}
	return "", false
}

// calicoNodeAddressChecks fail when Calico took a PureLB address as a node's
// own. Calico's address autodetection (the interface and first-found methods)
// can pick an address PureLB placed on the node's interface; when that
// address moves to another node, two nodes claim it, and Calico's eBPF
// dataplane has been seen to restart Felix until it re-detects (no new pod is
// wired meanwhile). Nothing to report on a cluster without Calico.
func calicoNodeAddressChecks(nodes []v1.Node, p purelbAddresses) []checkResult {
	var checks []checkResult
	seen := false
	for i := range nodes {
		n := &nodes[i]
		for _, key := range calicoNodeAddressAnnotations {
			raw, ok := n.Annotations[key]
			if !ok || raw == "" {
				continue
			}
			seen = true
			ip, _, err := net.ParseCIDR(raw)
			if err != nil {
				ip = net.ParseIP(raw)
			}
			if ip == nil {
				continue
			}
			if o, ok := p.owner(ip); ok {
				checks = append(checks, checkResult{"FAIL", fmt.Sprintf(
					"Calico: node %q has PureLB address %s (%s) as its own (%s). When the address moves, Calico follows it; set Calico's address autodetection for that family to a method that skips it, e.g. canReach to the node's gateway or cidrs excluding PureLB's pools",
					n.Name, ip, o, key)})
			}
		}
	}
	if seen && len(checks) == 0 {
		checks = append(checks, checkResult{"PASS", "Calico: no node address is a PureLB address"})
	}
	return checks
}

// addServiceAddresses records the ingress addresses PureLB allocated.
func addServiceAddresses(m map[string]string, svcs []v1.Service) {
	for i := range svcs {
		s := &svcs[i]
		if s.Annotations[annotationAllocatedBy] != brandPureLB {
			continue
		}
		for _, ing := range s.Status.LoadBalancer.Ingress {
			if ip := net.ParseIP(ing.IP); ip != nil {
				addOwner(m, ip, "Service "+s.Namespace+"/"+s.Name)
			}
		}
	}
}

// addEgressAddresses records the addresses in Egress and ClusterEgress
// status (status.addresses[].address).
func addEgressAddresses(m map[string]string, kind string, items []unstructured.Unstructured) {
	for i := range items {
		e := &items[i]
		addrs, _, _ := unstructured.NestedSlice(e.Object, "status", "addresses")
		for _, a := range addrs {
			am, ok := a.(map[string]interface{})
			if !ok {
				continue
			}
			raw, _ := am["address"].(string)
			if ip := net.ParseIP(raw); ip != nil {
				name := e.GetName()
				if e.GetNamespace() != "" {
					name = e.GetNamespace() + "/" + name
				}
				addOwner(m, ip, kind+" "+name)
			}
		}
	}
}

// addOwner keeps messages stable when one address has several owners.
func addOwner(m map[string]string, ip net.IP, owner string) {
	k := ip.String()
	if old, ok := m[k]; ok && old != owner {
		o := strings.Split(old, ", ")
		if !slices.Contains(o, owner) {
			o = append(o, owner)
			slices.Sort(o)
		}
		m[k] = strings.Join(o, ", ")
		return
	}
	m[k] = owner
}
