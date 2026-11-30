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
	"encoding/binary"
	"fmt"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// ctGetStatsCPU is IPCTNL_MSG_CT_GET_STATS_CPU, which the library names
// in a comment only (linux/netfilter/nfnetlink_conntrack.h).
const ctGetStatsCPU = 4

// ctStatNames are enum ctattr_stats_cpu's counters still in use, by
// attribute type.
var ctStatNames = map[uint16]string{
	2: "found", 4: "invalid", 8: "insert", 9: "insert_failed", 10: "drop", 11: "early_drop",
	12: "error", 13: "search_restart", 14: "clash_resolve", 15: "chain_toolong",
}

// ConntrackStats returns the caller's network namespace's conntrack
// statistics, summed over CPUs, by ctnetlink: /proc/net/stat/nf_conntrack
// holds the same counters but only on kernels built with the obsolete
// CONFIG_NF_CONNTRACK_PROCFS (Ubuntu's and mainline's are not).
func ConntrackStats() (map[string]uint64, error) {
	req := ctRequest(ctGetStatsCPU, unix.NLM_F_DUMP, unix.AF_UNSPEC)
	msgs, err := req.Execute(unix.NETLINK_NETFILTER, 0)
	if err != nil {
		return nil, fmt.Errorf("reading conntrack's statistics: %w", err)
	}
	return ctStatsSum(msgs)
}

// ConntrackInsertFailed returns the node's conntrack insert_failed: new
// connections the kernel couldn't confirm, which is how a netfilter SNAT
// that found no free port in its range fails (the clashing tuple is
// dropped at confirm). It counts every conntrack user of the namespace,
// not only egress, and has no family split.
func ConntrackInsertFailed() (uint64, error) {
	s, err := ConntrackStats()
	return s["insert_failed"], err
}

// ctStatsSum sums the per-CPU messages of a GET_STATS_CPU dump: each an
// nfgenmsg, then big-endian u32 counters.
func ctStatsSum(msgs [][]byte) (map[string]uint64, error) {
	out := map[string]uint64{}
	for _, m := range msgs {
		if len(m) < 4 {
			return nil, fmt.Errorf("conntrack statistics message of %d bytes", len(m))
		}
		attrs, err := nl.ParseRouteAttr(m[4:])
		if err != nil {
			return nil, fmt.Errorf("conntrack statistics: %w", err)
		}
		for _, a := range attrs {
			if name, ok := ctStatNames[a.Attr.Type&nl.NLA_TYPE_MASK]; ok && len(a.Value) == 4 {
				out[name] += uint64(binary.BigEndian.Uint32(a.Value))
			}
		}
	}
	return out, nil
}
