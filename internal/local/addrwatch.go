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

package local

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/mdlayher/arp"
	"github.com/mdlayher/ethernet"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/logging"
)

// egressPlaced is the value announced holds for an address egress placed
// (PlaceEgress), so the address watcher can tell it from a Service's: egress
// watches its own addresses.
type egressPlaced struct{}

// addrResubscribeDelay is how long watchAddresses waits before subscribing
// again after a subscription fails or ends.
const addrResubscribeDelay = 5 * time.Second

// watchAddresses adds back, at once, a Service address this node announces
// that something else deleted: ip addr del, a network manager rewriting the
// interface, an IPv6 address going with its link. It counts each one and
// syncs every Service, which adds the address again; the periodic resync
// would otherwise leave it missing for minutes. A deletion the kernel's DAD
// made (IFA_F_DADFAILED) is watchDAD's. It returns when stop closes.
func (a *announcer) watchAddresses(stop <-chan struct{}) {
	for first := true; ; first = false {
		ch := make(chan netlink.AddrUpdate, 256)
		done := make(chan struct{})
		err := netlink.AddrSubscribeWithOptions(ch, done, netlink.AddrSubscribeOptions{
			ErrorCallback: func(err error) {
				logging.Debug(a.logger, "op", "addressWatch", "error", err)
			},
		})
		if err != nil {
			logging.Info(a.logger, "op", "addressWatch", "error", err,
				"msg", "a deleted address is added again only at the next sync until the retry succeeds")
		} else {
			if !first {
				a.forceSync() // for what was deleted while it wasn't subscribed
			}
			a.followDeletes(stop, ch)
			close(done)
			// netlink's receive goroutine sends without watching done, so
			// drain until it closes the channel.
			for range ch {
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(addrResubscribeDelay):
		}
	}
}

// followDeletes handles address updates until stop closes or netlink ends
// the subscription.
func (a *announcer) followDeletes(stop <-chan struct{}, ch <-chan netlink.AddrUpdate) {
	for {
		select {
		case <-stop:
			return
		case u, ok := <-ch:
			if !ok {
				return
			}
			if u.NewAddr || u.Flags&unix.IFA_F_DADFAILED != 0 {
				continue
			}
			a.deleted(u.LinkAddress.IP)
		}
	}
}

// deleted handles the deletion of ip from an interface: if a Service on this
// node announces it and it is on no interface now, it is counted and added
// again. Our own withdrawals take the address out of announced first, and
// an address withdrawn and added again meanwhile is present, so neither
// counts.
func (a *announcer) deleted(ip net.IP) {
	svc, ok := a.serviceAnnouncing(ip)
	if !ok || addressPresent(ip) {
		return
	}
	addressReadded.Inc()
	logging.Info(a.logger, "op", "addressWatch", "ip", ip, "service", svc,
		"msg", "something else deleted an address this node announces; adding it again")
	a.forceSync()
}

// serviceAnnouncing returns a Service that announces ip from this node, if
// one does. Egress placements don't count.
func (a *announcer) serviceAnnouncing(ip net.IP) (string, bool) {
	want := ip.String()
	svc := ""
	a.announced.Range(func(k, v any) bool {
		key, _ := k.(string)
		if _, egress := v.(egressPlaced); egress {
			return true
		}
		if i := strings.Index(key, ":"); i >= 0 && key[i+1:] == want {
			svc = key[:i]
			return false
		}
		return true
	})
	return svc, svc != ""
}

// addressPresent reports whether ip is on any interface. A failed lookup
// reports it present: nothing is counted or added on a guess.
func addressPresent(ip net.IP) bool {
	family := netlink.FAMILY_V6
	if ip.To4() != nil {
		family = netlink.FAMILY_V4
	}
	addrs, err := netlink.AddrList(nil, family)
	if err != nil {
		return true
	}
	for _, addr := range addrs {
		if addr.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// conflictWaits is when the IPv4 conflict probes go, each after the one
// before: the first waits for an election move's previous winner to
// withdraw; a conflict counts only if the second finds it too.
var conflictWaits = []time.Duration{2 * time.Second, 5 * time.Second}

const (
	conflictProbes   = 3
	conflictInterval = 250 * time.Millisecond
	conflictListen   = time.Second
)

// watchConflict checks, on a goroutine of its own, whether another host on
// the link has ip, an IPv4 address this node has just added to ifName:
// IPv4 has no DAD, so the kernel never says. It sends ARP probes (RFC 5227:
// sender 0.0.0.0) at each of conflictWaits; another host answering for
// ip every time is a conflict, counted and reported. Nothing is withdrawn:
// which host should have the address is the operator's call. Stops early if
// the node stops announcing key.
func (a *announcer) watchConflict(ifName string, ip net.IP, key string, report func(net.HardwareAddr)) {
	if _, busy := a.probing.LoadOrStore(ip.String(), struct{}{}); busy {
		return
	}
	probe, waits := a.probe, a.conflictWaits
	if probe == nil {
		probe = probeConflict
	}
	if waits == nil {
		waits = conflictWaits
	}
	go func() {
		defer a.probing.Delete(ip.String())
		var mac net.HardwareAddr
		for i, wait := range waits {
			time.Sleep(wait)
			if _, ours := a.announced.Load(key); !ours {
				return
			}
			got, err := probe(ifName, ip)
			if err != nil {
				logging.Info(a.logger, "op", "conflictProbe", "ip", ip, "interface", ifName, "error", err,
					"msg", "could not check whether another host has this address")
				return
			}
			if got == nil {
				if i > 0 {
					logging.Debug(a.logger, "op", "conflictProbe", "ip", ip, "was", mac, "msg", "the other host let the address go")
				}
				return
			}
			mac = got
		}
		addressConflicts.WithLabelValues(ip.String()).Inc()
		logging.Info(a.logger, "op", "conflictProbe", "ip", ip, "interface", ifName, "otherHost", mac,
			"msg", "another host on the link has this address too")
		report(mac)
	}()
}

// probeConflict sends ARP probes for ip from ifName and returns the hardware
// address of another host that claims ip within conflictListen, or nil.
// Only a packet whose sender address is ip counts: another host's own probe
// for it (sender 0.0.0.0) doesn't.
func probeConflict(ifName string, ip net.IP) (net.HardwareAddr, error) {
	ifi, err := net.InterfaceByName(ifName)
	if err != nil {
		return nil, err
	}
	c, err := arp.Dial(ifi)
	if err != nil {
		return nil, fmt.Errorf("opening an ARP socket on %s: %w", ifName, err)
	}
	defer func() { _ = c.Close() }()
	probe, err := arp.NewPacket(arp.OperationRequest, ifi.HardwareAddr, net.IPv4zero, ethernet.Broadcast, ip)
	if err != nil {
		return nil, err
	}
	probe.TargetHardwareAddr = make(net.HardwareAddr, len(ifi.HardwareAddr)) // RFC 5227: zero

	answers := make(chan net.HardwareAddr, 1)
	go func() {
		defer close(answers)
		for {
			p, _, err := c.Read()
			if err != nil {
				return // the deadline, or the socket closed
			}
			if p.SenderIP.Equal(ip) && !bytes.Equal(p.SenderHardwareAddr, ifi.HardwareAddr) {
				answers <- p.SenderHardwareAddr
				return
			}
		}
	}()
	if err := c.SetReadDeadline(time.Now().Add(conflictListen)); err != nil {
		return nil, err
	}
	for i := 0; i < conflictProbes; i++ {
		if err := c.WriteTo(probe, ethernet.Broadcast); err != nil {
			return nil, fmt.Errorf("sending an ARP probe for %s: %w", ip, err)
		}
		select {
		case mac, ok := <-answers:
			if ok {
				return mac, nil
			}
			return nil, nil
		case <-time.After(conflictInterval):
		}
	}
	mac := <-answers // nil once the deadline passes
	return mac, nil
}
