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

package datapath

import (
	"net"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/replyroute"
)

// FixedClusterNetworks are in every node's cluster networks: link-local,
// multicast and the limited broadcast never leave the cluster as egress.
var FixedClusterNetworks = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("255.255.255.255/32"),
	netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("ff00::/8"),
}

// ClusterRoutes are the pod ranges this node's routes show (design 6.3),
// both families; nodes are every Node's InternalIPs and ExternalIPs.
func ClusterRoutes(h *netlink.Handle, nodes map[netip.Addr]bool) ([]netip.Prefix, error) {
	var routes []netlink.Route
	for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		// Table unspecified with the table filter: every table.
		rs, err := Dump(func() ([]netlink.Route, error) {
			return h.RouteListFiltered(family, &netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
		})
		if err != nil {
			return nil, err
		}
		routes = append(routes, rs...)
	}
	links, err := Dump(h.LinkList)
	if err != nil {
		return nil, err
	}
	names := map[int]string{}
	for _, l := range links {
		names[l.Attrs().Index] = l.Attrs().Name
	}
	return clusterRoutes(routes, names, nodes), nil
}

// Broadcasts are this node's IPv4 directed broadcasts: the destinations of
// the local table's broadcast routes, which the kernel delivers here and
// never forwards.
func Broadcasts(h *netlink.Handle) ([]netip.Addr, error) {
	rs, err := Dump(func() ([]netlink.Route, error) {
		return h.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: unix.RT_TABLE_LOCAL, Type: unix.RTN_BROADCAST},
			netlink.RT_FILTER_TABLE|netlink.RT_FILTER_TYPE)
	})
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, r := range rs {
		if p, ok := prefixOf(r.Dst); ok && p.Addr().Is4() {
			out = append(out, p.Addr())
		}
	}
	return out, nil
}

// clusterRoutes applies the rule of design 6.3 to routes. A route's prefix
// counts when it is in any table but local (and egress's own), its type is
// unicast, blackhole, unreachable or prohibit, it is no default, link-local
// or multicast route, and either its type is one of the last three (on any
// device: Calico's IPv6 block blackhole is on lo), or a device it uses
// isn't an uplink, lo or kube-lb0, or a gateway it uses is a Node's
// address. An uplink is any device with a unicast default route in any
// table, either family.
func clusterRoutes(routes []netlink.Route, names map[int]string, nodes map[netip.Addr]bool) []netip.Prefix {
	uplinks := map[int]bool{}
	for _, r := range routes {
		if r.Type == unix.RTN_UNICAST && !ownTable(r.Table) && defaultDst(r) {
			for _, idx := range devices(r) {
				uplinks[idx] = true
			}
		}
	}
	seen := map[netip.Prefix]bool{}
	var out []netip.Prefix
	for _, r := range routes {
		if r.Table == unix.RT_TABLE_LOCAL || ownTable(r.Table) || defaultDst(r) {
			continue
		}
		p, ok := prefixOf(r.Dst)
		if !ok || p.Addr().IsLinkLocalUnicast() || p.Addr().IsMulticast() {
			continue
		}
		counts := false
		switch r.Type {
		case unix.RTN_BLACKHOLE, unix.RTN_UNREACHABLE, unix.RTN_PROHIBIT:
			counts = true
		case unix.RTN_UNICAST:
			for _, idx := range devices(r) {
				if name := names[idx]; !uplinks[idx] && name != "lo" && name != "kube-lb0" && name != TunnelName {
					counts = true
				}
			}
			for _, gw := range gateways(r) {
				counts = counts || nodes[gw]
			}
		}
		if counts && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	return withoutCovered(out)
}

// withoutCovered drops each prefix that lies inside another one of sorted
// (by address, then shorter first), which adds nothing to the set: Calico
// routes each pod (/32, /128) inside its node's block route, so without
// this every pod started changed the cluster networks. The prefixes kept
// don't overlap and stay sorted, so a prefix inside any kept one is inside
// the last one kept.
func withoutCovered(sorted []netip.Prefix) []netip.Prefix {
	out := sorted[:0]
	for _, p := range sorted {
		if n := len(out); n > 0 && out[n-1].Bits() <= p.Bits() && out[n-1].Contains(p.Addr()) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// WithoutCoveredBy drops each of routes inside (or equal to) a prefix of
// known: the cluster networks the API names (a Node's pod CIDR) already
// hold it. Without this, a CNI routing each pod (/32, /128) with no route
// covering them all (Canal) changed the cluster networks at every pod.
func WithoutCoveredBy(routes, known []netip.Prefix) []netip.Prefix {
	var out []netip.Prefix
	for _, r := range routes {
		if !slices.ContainsFunc(known, func(k netip.Prefix) bool { return k.Bits() <= r.Bits() && k.Contains(r.Addr()) }) {
			out = append(out, r)
		}
	}
	return out
}

// PrefixOf is n as a prefix (masked, IPv4 unmapped); false when it isn't one.
func PrefixOf(n *net.IPNet) (netip.Prefix, bool) {
	return prefixOf(n)
}

// ownTable reports whether a routing table is egress's own.
func ownTable(t int) bool {
	return t == TunnelTable || t == ProhibitTable || t == ReplyTable || (t >= PoolTableBase && t < PoolTableBase+MaxPoolInterfaces) ||
		replyroute.OwnTable(t)
}

// defaultDst reports whether a route is a default route; netlink gives some
// without a destination.
func defaultDst(r netlink.Route) bool {
	if r.Dst == nil {
		return true
	}
	ones, _ := r.Dst.Mask.Size()
	return ones == 0
}

func prefixOf(n *net.IPNet) (netip.Prefix, bool) {
	if n == nil {
		return netip.Prefix{}, false
	}
	a, ok := netip.AddrFromSlice(n.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	bits, _ := n.Mask.Size()
	return netip.PrefixFrom(a.Unmap(), bits).Masked(), true
}

// devices are the interfaces a route uses, its nexthops' included.
func devices(r netlink.Route) []int {
	var out []int
	if r.LinkIndex != 0 {
		out = append(out, r.LinkIndex)
	}
	for _, nh := range r.MultiPath {
		out = append(out, nh.LinkIndex)
	}
	return out
}

// gateways are a route's gateways, its nexthops' included.
func gateways(r netlink.Route) []netip.Addr {
	var out []netip.Addr
	add := func(ip net.IP) {
		if a, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, a.Unmap())
		}
	}
	add(r.Gw)
	if v, ok := r.Via.(*netlink.Via); ok {
		add(v.Addr)
	}
	for _, nh := range r.MultiPath {
		add(nh.Gw)
		if v, ok := nh.Via.(*netlink.Via); ok {
			add(v.Addr)
		}
	}
	return out
}
