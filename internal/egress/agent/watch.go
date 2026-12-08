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
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/go-kit/log"
	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/datapath"
	"purelb.io/internal/logging"
	"purelb.io/internal/replyroute"
)

// The datapath's kernel objects can change under the agent: the main
// table's routes, which the pool-interface tables mirror (design 6.9),
// and anything else removing what the agent made (another firewall
// flushing the ruleset, networkd deleting routes). Watchers re-run the
// apply at once; reconcileInterval re-runs it regardless, for whatever no
// watcher sees. The apply is idempotent and writes nothing when the
// kernel already matches, so the events of its own writes settle after
// one more pass.
const (
	reconcileInterval = 30 * time.Second
	// resubscribe is how long a watcher waits to subscribe again after
	// its socket failed (an overrun, for one).
	resubscribe = 5 * time.Second
)

// watch runs subscriptions until stop closes, passing each one's events
// to handle, and calling kick once per subscription for whatever changed
// while it wasn't subscribed. subscribe's channel must close once done
// closes or the subscription fails; it is drained to the end, since a
// subscription blocks on a full channel.
func watch[T any](logger log.Logger, what string, stop <-chan struct{},
	subscribe func(done <-chan struct{}) (<-chan T, error), handle func(T), kick func()) {
	for {
		done := make(chan struct{})
		ch, err := subscribe(done)
		if err != nil {
			close(done)
			logging.Info(logger, "op", "egressWatch", "watch", what, "error", err, "msg", "cannot watch; retrying")
		} else {
			kick()
			ended := make(chan struct{})
			go func() {
				select {
				case <-stop:
				case <-ended:
				}
				close(done)
			}()
			for e := range ch {
				handle(e)
			}
			close(ended)
		}
		select {
		case <-stop:
			return
		case <-time.After(resubscribe):
		}
	}
}

// watchRoutes kicks when a main-table route out of a pool interface or a
// default route (any table but the local and our own) changes, a route in
// one of the agent's own tables is deleted, a broadcast route comes or
// goes, or a route the cluster networks may count changes: not one to a
// link-local or multicast destination (a host veth's fe80::/64), nor one
// strictly inside a cluster network applied (a CNI's per-pod routes inside
// its block, or a Node's pod CIDR); one equal to an applied network does
// (a block released, a node gone). A route sent again unchanged (a CNI
// replacing its routes as it resyncs them: Cilium sends one of its pod
// ranges every half minute) changes nothing and doesn't kick: the watcher
// keeps what it last saw of each route, read once subscribed and before
// the subscription's kick. pools and applied are read on this goroutine;
// the datapath goroutine publishes them.
func watchRoutes(logger log.Logger, stop <-chan struct{}, pools func() map[int]bool, applied func() []netip.Prefix, kick func()) {
	var seen map[routeKey]string // this goroutine's
	watch(logger, "routes", stop, func(done <-chan struct{}) (<-chan netlink.RouteUpdate, error) {
		ch := make(chan netlink.RouteUpdate, 256)
		err := netlink.RouteSubscribeWithOptions(ch, done, netlink.RouteSubscribeOptions{
			ErrorCallback: func(err error) {
				logging.Info(logger, "op", "egressWatch", "watch", "routes", "error", err, "msg", "watch failed; resubscribing")
				kick() // what it missed is owed now, not at the resubscription
			}})
		if err == nil {
			// Read after subscribing: a change in between is in the read
			// (and the subscription's kick follows it) or comes as an event.
			seen = map[routeKey]string{}
			for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
				rs, err := datapath.Dump(func() ([]netlink.Route, error) {
					return netlink.RouteListFiltered(family, &netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
				})
				if err != nil {
					// Nothing known: each route's first event kicks.
					logging.Info(logger, "op", "egressWatch", "watch", "routes", "error", err, "msg", "cannot read the routes; every route event counts")
					clear(seen)
					break
				}
				for _, r := range rs {
					seen[keyOf(r)] = factsOf(r)
				}
			}
		}
		return ch, err
	}, func(u netlink.RouteUpdate) {
		r := u.Route
		k, f := keyOf(r), factsOf(r)
		if u.Type == unix.RTM_NEWROUTE {
			if old, ok := seen[k]; ok && old == f {
				logging.Debug(logger, "op", "egressWatch", "watch", "routes", "dst", r.Dst, "table", r.Table,
					"link", r.LinkIndex, "msg", "a route sent again unchanged")
				return
			}
			seen[k] = f
		} else {
			delete(seen, k)
		}
		if poolRoute(r, pools()) || (u.Type == unix.RTM_DELROUTE && ownTable(r.Table)) || broadcastRoute(r) ||
			(defaultRoute(r) && clusterRoute(r)) || (clusterRoute(r) && !coveredRoute(r, applied())) {
			logging.Debug(logger, "op", "egressWatch", "watch", "routes", "event", u.Type, "dst", u.Route.Dst,
				"table", u.Route.Table, "type", u.Route.Type, "link", u.Route.LinkIndex, "protocol", int(u.Route.Protocol),
				"scope", int(u.Route.Scope), "msg", "a route changed: a full apply is owed")
			kick()
		}
	}, kick)
}

// routeKey is what the kernel tells routes apart by: two routes with the
// same key are the same route, the later replacing the earlier.
type routeKey struct {
	family, table, priority, tos int
	dst                          string
}

// keyOf is r's key.
func keyOf(r netlink.Route) routeKey {
	k := routeKey{family: r.Family, table: r.Table, priority: r.Priority, tos: r.Tos}
	if r.Dst != nil {
		k.dst = r.Dst.String()
	}
	return k
}

// factsOf is what r says beyond its key, as one comparable value.
func factsOf(r netlink.Route) string {
	return fmt.Sprintf("type=%d link=%d gw=%v via=%v src=%v proto=%d scope=%d flags=%d mtu=%d multipath=%v",
		r.Type, r.LinkIndex, r.Gw, r.Via, r.Src, r.Protocol, r.Scope, r.Flags, r.MTU, r.MultiPath)
}

// clusterRoute reports whether a route change can change the cluster
// networks (design 6.3): any route outside the local table and egress's
// own.
func clusterRoute(r netlink.Route) bool {
	return r.Table != unix.RT_TABLE_LOCAL && !ownTable(r.Table)
}

// coveredRoute reports whether r can't change the cluster networks
// applied: to a link-local or multicast destination, or strictly inside
// one of them.
func coveredRoute(r netlink.Route, applied []netip.Prefix) bool {
	if r.Dst == nil {
		return false
	}
	dst, ok := datapath.PrefixOf(r.Dst)
	if !ok {
		return false
	}
	if a := dst.Addr(); a.IsLinkLocalUnicast() || a.IsMulticast() || a.IsLinkLocalMulticast() {
		return true
	}
	return slices.ContainsFunc(applied, func(p netip.Prefix) bool { return p.Bits() < dst.Bits() && p.Contains(dst.Addr()) })
}

// broadcastRoute reports whether a route is one of the kernel's broadcast
// routes, which make this node's directed broadcasts.
func broadcastRoute(r netlink.Route) bool {
	return r.Table == unix.RT_TABLE_LOCAL && r.Type == unix.RTN_BROADCAST
}

// watchTunnel kicks when the tunnel device is deleted or set down, and
// passes podEvent each event of a pod device (a veth or netkit with a peer
// namespace, or one deleted); resync once per subscription, for what
// changed while it wasn't subscribed.
func watchTunnel(logger log.Logger, stop <-chan struct{}, kick func(), podEvent func(netlink.LinkUpdate), resync func()) {
	watch(logger, "links", stop, func(done <-chan struct{}) (<-chan netlink.LinkUpdate, error) {
		ch := make(chan netlink.LinkUpdate, 64)
		return ch, netlink.LinkSubscribeWithOptions(ch, done, netlink.LinkSubscribeOptions{
			ErrorCallback: func(err error) {
				logging.Info(logger, "op", "egressWatch", "watch", "links", "error", err, "msg", "watch failed; resubscribing")
				resync() // what it missed is owed now, not at the resubscription
			}})
	}, func(u netlink.LinkUpdate) {
		if u.Link.Attrs().Name == datapath.TunnelName && (u.Header.Type == unix.RTM_DELLINK || u.IfInfomsg.Flags&unix.IFF_UP == 0) {
			kick()
		}
		// A deletion carries no peer namespace: the peer went with it.
		if t := u.Link.Type(); (t == "veth" || t == "netkit") && (u.Link.Attrs().NetNsID >= 0 || u.Header.Type == unix.RTM_DELLINK) {
			podEvent(u)
		}
	}, resync)
}

// watchAddrs kicks when an address egress placed is deleted, as an IPv6
// address is when its interface goes down (D31: placed again at once), or
// when the kernel deletes one that failed DAD, which it tells by lost.
// Only the kernel's own DAD deletion carries IFA_F_DADFAILED
// (addrconf_dad_stop sets it before ipv6_del_addr); a tentative address
// another program removes (netplan apply, ip addr flush) is merely
// removed, and is placed again at once rather than backed off.
// placed is read on this goroutine; the queue goroutine publishes it.
func watchAddrs(logger log.Logger, stop <-chan struct{}, placed func() map[netip.Addr]bool,
	lost func(netip.Addr), kick func()) {
	watch(logger, "addresses", stop, func(done <-chan struct{}) (<-chan netlink.AddrUpdate, error) {
		ch := make(chan netlink.AddrUpdate, 256)
		return ch, netlink.AddrSubscribeWithOptions(ch, done, netlink.AddrSubscribeOptions{
			ErrorCallback: func(err error) {
				logging.Info(logger, "op", "egressWatch", "watch", "addresses", "error", err, "msg", "watch failed; resubscribing")
			}})
	}, func(u netlink.AddrUpdate) {
		if addr, ok := netip.AddrFromSlice(u.LinkAddress.IP); ok && !u.NewAddr && placed()[addr.Unmap()] {
			if u.Flags&unix.IFA_F_DADFAILED != 0 {
				lost(addr.Unmap()) // the kernel deleted it: DAD failed
			}
			kick()
		}
	}, kick)
}

// watchRules kicks when an RPDB rule is deleted, either family: it may be
// one of egress's slot or reply rules (design 6.11). The netlink library
// has no rule subscription, so this one is raw.
func watchRules(logger log.Logger, stop <-chan struct{}, kick func()) {
	watch(logger, "rules", stop, func(done <-chan struct{}) (<-chan uint16, error) {
		s, err := nl.Subscribe(unix.NETLINK_ROUTE, unix.RTNLGRP_IPV4_RULE, unix.RTNLGRP_IPV6_RULE)
		if err != nil {
			return nil, err
		}
		go func() {
			<-done
			s.Close()
		}()
		ch := make(chan uint16, 64)
		go func() {
			defer close(ch)
			for {
				msgs, _, err := s.Receive()
				if err != nil {
					select {
					case <-done:
					default:
						logging.Info(logger, "op", "egressWatch", "watch", "rules", "error", err, "msg", "watch failed; resubscribing")
					}
					return
				}
				for _, m := range msgs {
					ch <- m.Header.Type
				}
			}
		}()
		return ch, nil
	}, func(t uint16) {
		if t == unix.RTM_DELRULE {
			kick()
		}
	}, kick)
}

// watchNft kicks when anything in the hardening table is deleted, except
// by own: the agent's own table writes (by the netlink port ID the kernel
// puts on the event), which delete what they replace.
func watchNft(logger log.Logger, stop <-chan struct{}, own func(port uint32) bool, kick func()) {
	watch(logger, "nftables", stop, func(done <-chan struct{}) (<-chan *nftables.MonitorEvent, error) {
		c, err := nftables.New()
		if err != nil {
			return nil, err
		}
		// Every action: in google/nftables v0.3.0 the delete-only filter
		// drops every message ("flags&1<<type" is "(flags&1)<<type"), the
		// generation messages that release each batch included.
		m := nftables.NewMonitor(nftables.WithMonitorAction(nftables.MonitorActionAny),
			nftables.WithMonitorObject(nftables.MonitorObjectAny))
		ch, err := c.AddMonitor(m)
		if err != nil {
			return nil, err
		}
		go func() {
			<-done
			_ = m.Close()
		}()
		return ch, nil
	}, func(e *nftables.MonitorEvent) {
		if nftDeletion(e.Type) && nftTableOf(e) == datapath.NftTable && !own(e.Header.PID) {
			kick()
		}
	}, kick)
}

// nftDeletion reports whether an event type deletes a table, chain, rule
// or set.
func nftDeletion(t nftables.MonitorEventType) bool {
	switch t {
	case nftables.MonitorEventTypeDelTable, nftables.MonitorEventTypeDelChain,
		nftables.MonitorEventTypeDelRule, nftables.MonitorEventTypeDelSet:
		return true
	}
	return false
}

// nftTableOf is the table an nftables event is about; "" when the event
// doesn't say. The library leaves the table off set events, so a deleted
// set counts as ours (kube-proxy's nftables mode changes elements, not
// sets). Element events never name it either, and kube-proxy makes many,
// so the periodic reconcile, not this watch, restores a deleted element.
func nftTableOf(e *nftables.MonitorEvent) string {
	switch d := e.Data.(type) {
	case *nftables.Table:
		if d != nil {
			return d.Name
		}
	case *nftables.Chain:
		if d != nil && d.Table != nil {
			return d.Table.Name
		}
	case *nftables.Rule:
		if d != nil && d.Table != nil {
			return d.Table.Name
		}
	case *nftables.Set:
		return datapath.NftTable
	}
	return ""
}

// poolRoute reports whether r is a main-table route out of one of pools,
// or a main-table default route (what pl_announce's uplinks follow without
// the guard).
func poolRoute(r netlink.Route, pools map[int]bool) bool {
	if r.Table != unix.RT_TABLE_MAIN {
		return false
	}
	if pools[r.LinkIndex] || defaultRoute(r) {
		return true
	}
	for _, nh := range r.MultiPath {
		if pools[nh.LinkIndex] {
			return true
		}
	}
	return false
}

// ownTable reports whether table is one the agent fills: the tunnel,
// prohibit and reply targets, or a pool interface's.
func ownTable(table int) bool {
	return table == datapath.TunnelTable || table == datapath.ProhibitTable || table == datapath.ReplyTable ||
		(table >= datapath.PoolTableBase && table < datapath.PoolTableBase+datapath.MaxPoolInterfaces) ||
		replyroute.OwnTable(table)
}

// defaultRoute reports whether r is a default route, either family.
func defaultRoute(r netlink.Route) bool {
	if r.Dst == nil {
		return true
	}
	ones, _ := r.Dst.Mask.Size()
	return ones == 0
}
