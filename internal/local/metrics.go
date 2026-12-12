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
	"github.com/prometheus/client_golang/prometheus"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

const subsystem = "lbnodeagent"

var (
	// garpSent counts the total number of GARP packets sent.
	garpSent = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "garp_sent_total",
		Help:      "Total number of GARP (Gratuitous ARP) packets sent",
	})

	// garpErrors counts GARP send failures.
	garpErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "garp_errors_total",
		Help:      "Total number of GARP send failures",
	})

	// addressRenewalCount counts successful address renewals.
	addressRenewalCount = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "address_renewals_total",
		Help:      "Total number of address lifetime renewals",
	})

	// addressRenewalErrors counts address renewal failures.
	addressRenewalErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "address_renewal_errors_total",
		Help:      "Total number of address renewal failures",
	})

	// addressAdditions counts addresses put on an interface. A sync of an
	// address already there isn't counted.
	addressAdditions = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "address_additions_total",
		Help:      "Total number of addresses put on an interface",
	})

	// addressWithdrawals counts addresses taken off an interface. A
	// withdrawal of an address the node doesn't hold isn't counted.
	addressWithdrawals = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "address_withdrawals_total",
		Help:      "Total number of addresses taken off an interface",
	})

	// naSent counts unsolicited IPv6 Neighbor Advertisements sent —
	// the IPv6 counterpart of garpSent.
	naSent = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "na_sent_total",
		Help:      "Total number of unsolicited IPv6 Neighbor Advertisements sent",
	})

	// naErrors counts unsolicited NA send failures.
	naErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "na_errors_total",
		Help:      "Total number of unsolicited IPv6 Neighbor Advertisement send errors",
	})

	// electionWins counts local addresses this node won and started
	// announcing; a sync of one it already announces isn't counted.
	electionWins = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "election_wins_total",
		Help:      "Local addresses this node won the election for and started announcing",
	})

	// electionLosses counts local addresses this node announced and lost to
	// another node; a sync of one another node holds isn't counted.
	electionLosses = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "election_losses_total",
		Help:      "Local addresses this node was announcing and lost the election for",
	})

	// announceSlotSteals counts how often this node took over an
	// announcing-* slot that named a different node (from). One at a
	// handover is normal: the old winner hadn't cleared its entry yet. A
	// sustained rate means two nodes both claim the same IP (split-brain),
	// which the IP-keyed annotation would otherwise hide.
	announceSlotSteals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "announce_slot_steal_total",
		Help:      "Times this node took an announcing-* slot from another node (from); one at a handover is normal, a sustained rate means two nodes claim the same address",
	}, []string{"from"})

	// dadFailures counts IPv6 addresses that failed duplicate address
	// detection: another host on the link has the address.
	dadFailures = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "address_dad_failures_total",
		Help:      "IPv6 addresses that failed duplicate address detection (another host on the link has the address)",
	})
)

func init() {
	prometheus.MustRegister(garpSent)
	prometheus.MustRegister(garpErrors)
	prometheus.MustRegister(naSent)
	prometheus.MustRegister(naErrors)
	prometheus.MustRegister(addressRenewalCount)
	prometheus.MustRegister(addressRenewalErrors)
	prometheus.MustRegister(addressAdditions)
	prometheus.MustRegister(addressWithdrawals)
	prometheus.MustRegister(electionWins)
	prometheus.MustRegister(electionLosses)
	prometheus.MustRegister(announceSlotSteals)
	prometheus.MustRegister(dadFailures)
}

// RecordGARPSent increments the GARP sent counter.
func RecordGARPSent() {
	garpSent.Inc()
}

// RecordGARPError increments the GARP error counter.
func RecordGARPError() {
	garpErrors.Inc()
}

// RecordNASent increments the unsolicited-NA sent counter.
func RecordNASent() {
	naSent.Inc()
}

// RecordNAError increments the unsolicited-NA error counter.
func RecordNAError() {
	naErrors.Inc()
}

// RecordAddressRenewal increments the address renewal counter.
func RecordAddressRenewal() {
	addressRenewalCount.Inc()
}

// RecordAddressRenewalError increments the address renewal error counter.
func RecordAddressRenewalError() {
	addressRenewalErrors.Inc()
}

// RecordAddressAddition increments the address addition counter.
func RecordAddressAddition() {
	addressAdditions.Inc()
}

// RecordAddressWithdrawal increments the address withdrawal counter.
func RecordAddressWithdrawal() {
	addressWithdrawals.Inc()
}

// RecordElectionWin increments the election win counter.
func RecordElectionWin() {
	electionWins.Inc()
}

// RecordElectionLoss increments the election loss counter.
func RecordElectionLoss() {
	electionLosses.Inc()
}

// RecordAnnounceSlotSteal records that this node took an announcing-* slot
// previously held by another node (from).
func RecordAnnounceSlotSteal(from string) {
	announceSlotSteals.WithLabelValues(from).Inc()
}
