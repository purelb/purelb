// Copyright 2020-2026 Acnodal Inc.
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
	"net"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/logging"
)

// IPv6 duplicate address detection (DAD) for local addresses. A new IPv6
// address is tentative until DAD passes. Announcing it (unsolicited
// Neighbor Advertisements) before then would claim an address another
// host may own, so the NAs wait for DAD. A failed address is withdrawn
// and tried again later: the kernel deletes a finite-lifetime address
// that fails DAD (only a permanent one stays, with IFA_F_DADFAILED), and
// re-adding it at once, as the renewal timer did, repeats DAD and its NAs
// for as long as the other host keeps the address.

// dadState is an address's DAD state on a link.
type dadState int

const (
	dadGone dadState = iota // not on the link
	dadTentative
	dadFailedState // IFA_F_DADFAILED: a permanent address that failed
	dadPassed
)

const (
	// dadWait bounds the wait for DAD: it takes dad_transmits retransmit
	// intervals (1 s each by default) after a random delay of up to a
	// second.
	dadWait = 10 * time.Second
	dadPoll = 100 * time.Millisecond
	// dadDeleteWait bounds the wait, once the address is gone, for its
	// RTM_DELADDR, which says who removed it.
	dadDeleteWait = 500 * time.Millisecond
	// A failed address is tried again after dadRetryMin, doubling up to
	// dadRetryMax while it keeps failing; passing resets it. The first
	// retry is soon because most failures are an election move: the new
	// winner adds the address while the old one, reacting to the same
	// Lease change, still holds it for a few hundred milliseconds. A
	// retry only repeats DAD, whose probes claim nothing, so retrying
	// soon costs a real conflict nothing.
	dadRetryMin = time.Second
	dadRetryMax = 5 * time.Minute
)

// dadRetry is a failed address's backoff.
type dadRetry struct {
	backoff time.Duration
	until   time.Time
}

// addrDADState reads ip's DAD state on link.
func addrDADState(link netlink.Link, ip net.IP) dadState {
	list, err := netlink.AddrList(link, netlink.FAMILY_V6)
	if err != nil {
		return dadTentative // unknown: keep waiting
	}
	for _, a := range list {
		if !a.IP.Equal(ip) {
			continue
		}
		switch {
		case a.Flags&unix.IFA_F_DADFAILED != 0:
			return dadFailedState
		case a.Flags&unix.IFA_F_TENTATIVE != 0:
			return dadTentative
		}
		return dadPassed
	}
	return dadGone
}

// lookDAD is addrDADState, or the test's replacement.
func (a *announcer) lookDAD(link netlink.Link, ip net.IP) dadState {
	if a.dadState != nil {
		return a.dadState(link, ip)
	}
	return addrDADState(link, ip)
}

// inDADBackoff reports whether ip failed DAD and is waiting to be tried
// again, and for how long. Service sync goroutine.
func (a *announcer) inDADBackoff(ip net.IP) (bool, time.Duration) {
	v, ok := a.dadFailed.Load(ip.String())
	if !ok {
		return false, 0
	}
	left := time.Until(v.(dadRetry).until)
	return left > 0, left
}

// addrDeletes follows ip's deletions from link until done. Each value
// says whether the kernel's DAD removed it: only that deletion carries
// IFA_F_DADFAILED (addrconf_dad_stop sets it before ipv6_del_addr). A
// tentative address another program removes (netplan apply, a network
// manager reconfiguring the link, ip addr del) carries no such flag. nil
// when there is no link to follow or the subscription fails.
func addrDeletes(link netlink.Link, ip net.IP, done <-chan struct{}) <-chan bool {
	if link == nil {
		return nil
	}
	index := link.Attrs().Index
	updates := make(chan netlink.AddrUpdate, 64)
	// Closing the socket doesn't wake a blocked read, so the read times
	// out (ending the subscription) once the watch can't need it.
	timeout := unix.NsecToTimeval((dadWait + dadDeleteWait + time.Second).Nanoseconds())
	if err := netlink.AddrSubscribeWithOptions(updates, done, netlink.AddrSubscribeOptions{ReceiveTimeout: &timeout}); err != nil {
		return nil
	}
	out := make(chan bool, 4)
	go func() {
		for u := range updates {
			if u.NewAddr || u.LinkIndex != index || !u.LinkAddress.IP.Equal(ip) {
				continue
			}
			select {
			case out <- u.Flags&unix.IFA_F_DADFAILED != 0:
			default:
			}
		}
	}()
	return out
}

// deletes is addrDeletes, or the test's replacement.
func (a *announcer) deletes(link netlink.Link, ip net.IP, done <-chan struct{}) <-chan bool {
	if a.dadDeletes != nil {
		return a.dadDeletes(link, ip, done)
	}
	return addrDeletes(link, ip, done)
}

// watchDAD follows ip through DAD on a goroutine of its own, one per
// address. Passed: the backoff is reset and announce, if any, runs.
// Failed, or deleted by the kernel's DAD while key still announces it:
// the failure is recorded and every Service is synced again, which
// withdraws it (announceLocal sees the backoff). Removed while tentative
// by another program: not a DAD failure; every Service is synced again,
// which adds it back at once. Gone with no deletion seen (the
// subscription failed, or the address went before it began): counted as
// DAD's, as the safe reading. Still tentative after dadWait: nothing is
// announced; the next sync looks again.
func (a *announcer) watchDAD(link netlink.Link, ip net.IP, key string, announce func()) {
	if _, busy := a.dadWatching.LoadOrStore(ip.String(), struct{}{}); busy {
		return
	}
	done := make(chan struct{})
	deletes := a.deletes(link, ip, done)
	go func() {
		defer a.dadWatching.Delete(ip.String())
		defer close(done)
		for deadline := time.Now().Add(dadWait); ; time.Sleep(dadPoll) {
			switch a.lookDAD(link, ip) {
			case dadPassed:
				a.dadFailed.Delete(ip.String())
				if announce != nil {
					announce()
				}
				return
			case dadGone:
				if _, ours := a.announced.Load(key); !ours {
					return // withdrawn here, not by DAD
				}
				if !a.removedByDAD(deletes, ip) {
					logging.Info(a.logger, "op", "dad", "ip", ip,
						"msg", "removed while tentative by something other than DAD; adding it again")
					a.forceSync()
					return
				}
				a.failDAD(ip)
				return
			case dadFailedState:
				a.failDAD(ip)
				return
			}
			if time.Now().After(deadline) {
				logging.Info(a.logger, "op", "dad", "ip", ip, "msg", "still tentative: not announced", "waited", dadWait)
				return
			}
		}
	}()
}

// removedByDAD reads, from deletes, whether the kernel's DAD removed ip,
// which is already gone: true when the deletion says so, or when none is
// seen within dadDeleteWait.
func (a *announcer) removedByDAD(deletes <-chan bool, ip net.IP) bool {
	if deletes == nil {
		return true
	}
	select {
	case byDAD := <-deletes:
		return byDAD
	case <-time.After(dadDeleteWait):
		logging.Debug(a.logger, "op", "dad", "ip", ip, "msg", "gone with no deletion seen: counted as a DAD failure")
		return true
	}
}

// failDAD records that ip failed DAD and schedules the retry. The sync
// that follows withdraws it on every Service that announces it.
func (a *announcer) failDAD(ip net.IP) {
	b := dadRetryMin
	if v, ok := a.dadFailed.Load(ip.String()); ok {
		b = min(v.(dadRetry).backoff*2, dadRetryMax)
	}
	a.dadFailed.Store(ip.String(), dadRetry{backoff: b, until: time.Now().Add(b)})
	dadFailures.WithLabelValues(ip.String()).Inc()
	logging.Info(a.logger, "op", "dad", "ip", ip, "retry", b,
		"msg", "duplicate address detection failed: another host on the link has this address")
	a.forceSync()
	time.AfterFunc(b, a.forceSync)
}

// forceSync syncs every Service again; nothing before a client is set.
func (a *announcer) forceSync() {
	if a.client != nil {
		a.client.ForceSync()
	}
}
