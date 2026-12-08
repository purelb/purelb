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

// Package replyroute steers a local VIP's traffic through the VIP's own
// interface when that isn't the node's default-route interface.
//
// A reply to a connection kube-proxy translated is routed while its source
// is still the backend's address, so source-based rules can't match it: it
// takes the main table's default and leaves by the other interface, where
// a reverse-path check drops it. Every packet of a connection whose
// original destination is a steered VIP gets a mark, 0xc1+k in the mark
// byte (egress's, or one chosen the same way), and three rules route it:
// local first, then main with its default routes suppressed (every route
// to a pod, a Service, a node or a connected subnet still wins), then
// table TableBase+k, which holds only main's default route out of the
// VIP's interface. With src_valid_mark the inbound packets' reverse-path
// check takes the same path, so strict rp_filter passes them.
package replyroute

import (
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// What steering owns in the kernel. Egress reads these: its own tables,
// marks and rules stay clear of them.
const (
	// TableBase is steered interface k's routing table: TableBase+k.
	TableBase = 8000
	// MaxInterfaces is how many interfaces can be steered: one mark value
	// each, 0xc1 to 0xfd.
	MaxInterfaces = 61
	// NftTable is steering's nftables tables, ip and ip6.
	NftTable = "purelb_lb"
	// ValueBase is interface 0's value in the mark byte. Egress uses 0x01
	// to 0xc0, 0xfe and 0xff.
	ValueBase = 0xc1
	// The rule preferences, both families: local, main without its default
	// routes, then the interface's table.
	PrefLocal = 69
	PrefMain  = 70
	PrefTable = 71
)

// OwnTable reports whether table is one of steering's.
func OwnTable(table int) bool {
	return table >= TableBase && table < TableBase+MaxInterfaces
}

// VIP is where a local VIP is on this node.
type VIP struct {
	Ifindex int
	Ifname  string
}

// Why a steered interface's VIPs aren't steered: the gauge's reasons.
const (
	ReasonNoGateway    = "no_gateway"
	ReasonMarkConflict = "mark_conflict"
	ReasonWriteError   = "write_error"
)

// Key is an interface and an address family.
type Key struct {
	Ifindex int
	V6      bool
}

// Status is what the last sync found for the VIPs of one interface and
// family.
type Status struct {
	Ifname string
	// Default: the family's default route goes out of the interface (or
	// the family has none), so there is nothing to steer.
	Default bool
	// Via is the gateway steered replies take, when they are steered.
	Via string
	// Reason is why they aren't steered, "" when they are or Default.
	Reason string
	// VIPs is how many VIPs are on the interface in the family.
	VIPs int
}

// Steered reports whether the VIPs are steered.
func (s Status) Steered() bool {
	return !s.Default && s.Reason == ""
}

// plan is what the main table's routes make of want: every interface's
// status, and the default route each steered one's table holds (Table
// unset).
func plan(want map[netip.Addr]VIP, main4, main6 []netlink.Route) (map[Key]Status, map[Key]netlink.Route) {
	status := map[Key]Status{}
	gws := map[Key]netlink.Route{}
	defaults := map[bool]map[int]bool{false: defaultIfaces(main4), true: defaultIfaces(main6)}
	routes := map[bool][]netlink.Route{false: main4, true: main6}
	for addr, v := range want {
		k := Key{Ifindex: v.Ifindex, V6: !addr.Is4()}
		s, seen := status[k]
		s.Ifname, s.VIPs = v.Ifname, s.VIPs+1
		if !seen {
			d := defaults[k.V6]
			switch gw, ok := gatewayRoute(routes[k.V6], v.Ifindex); {
			case len(d) == 0 || d[v.Ifindex]:
				s.Default = true
			case !ok:
				s.Reason = ReasonNoGateway
			default:
				gws[k] = gw
				s.Via = via(gw)
			}
		}
		status[k] = s
	}
	return status, gws
}

// isDefault reports whether r is a unicast default route.
func isDefault(r netlink.Route) bool {
	if r.Type != unix.RTN_UNICAST && r.Type != 0 {
		return false
	}
	if r.Dst == nil {
		return true
	}
	ones, _ := r.Dst.Mask.Size()
	return ones == 0
}

// hops are r's nexthops' interfaces.
func hops(r netlink.Route) []int {
	if len(r.MultiPath) == 0 {
		return []int{r.LinkIndex}
	}
	var out []int
	for _, h := range r.MultiPath {
		out = append(out, h.LinkIndex)
	}
	return out
}

// defaultIfaces are the interfaces the family's lowest-metric default
// route(s) go out of: every hop of a multipath one.
func defaultIfaces(main []netlink.Route) map[int]bool {
	best, out := -1, map[int]bool{}
	for _, r := range main {
		if !isDefault(r) {
			continue
		}
		switch {
		case best == -1 || r.Priority < best:
			best, out = r.Priority, map[int]bool{}
		case r.Priority > best:
			continue
		}
		for _, i := range hops(r) {
			out[i] = true
		}
	}
	return out
}

// gatewayRoute is the lowest-metric default route in main out of ifindex,
// with only its hops on ifindex, to copy into the interface's table.
func gatewayRoute(main []netlink.Route, ifindex int) (netlink.Route, bool) {
	var out netlink.Route
	found := false
	for _, r := range main {
		if !isDefault(r) || !slices.Contains(hops(r), ifindex) || (found && r.Priority >= out.Priority) {
			continue
		}
		c := netlink.Route{Family: r.Family, Dst: r.Dst, Priority: r.Priority, Type: unix.RTN_UNICAST}
		if len(r.MultiPath) == 0 {
			c.LinkIndex, c.Gw, c.Flags = r.LinkIndex, r.Gw, r.Flags&unix.RTNH_F_ONLINK
		} else {
			for _, h := range r.MultiPath {
				if h.LinkIndex == ifindex {
					c.MultiPath = append(c.MultiPath, &netlink.NexthopInfo{LinkIndex: h.LinkIndex, Gw: h.Gw, Flags: h.Flags & unix.RTNH_F_ONLINK, Hops: h.Hops})
				}
			}
			if len(c.MultiPath) == 1 {
				h := c.MultiPath[0]
				c.LinkIndex, c.Gw, c.Flags, c.MultiPath = h.LinkIndex, h.Gw, h.Flags, nil
			}
		}
		if c.Gw == nil && len(c.MultiPath) == 0 {
			continue // a device route: nothing to choose
		}
		out, found = c, true
	}
	return out, found
}

// via names gw's gateway(s).
func via(gw netlink.Route) string {
	if len(gw.MultiPath) == 0 {
		return gw.Gw.String()
	}
	var out []string
	for _, h := range gw.MultiPath {
		out = append(out, h.Gw.String())
	}
	return strings.Join(out, ",")
}

// tableRoute is gw as table holds it: a default route of its family.
func tableRoute(gw netlink.Route, v6 bool, table int) netlink.Route {
	r := gw
	r.Table, r.Priority, r.Protocol = table, 0, unix.RTPROT_STATIC
	r.Family = unix.AF_INET
	r.Dst = &net.IPNet{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)}
	if v6 {
		r.Family = unix.AF_INET6
		r.Dst = &net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}
	}
	return r
}

// number gives each steered interface a number, keeping the ones they
// have; an interface no longer steered frees its number. Interfaces past
// MaxInterfaces get none.
func number(cur map[int]int, steered []int) map[int]int {
	next, used := map[int]int{}, map[int]bool{}
	for _, i := range steered {
		if n, ok := cur[i]; ok {
			next[i], used[n] = n, true
		}
	}
	slices.Sort(steered)
	for _, i := range steered {
		if _, ok := next[i]; ok {
			continue
		}
		n := 0
		for n < MaxInterfaces && used[n] {
			n++
		}
		if n == MaxInterfaces {
			continue
		}
		next[i], used[n] = n, true
	}
	return next
}
