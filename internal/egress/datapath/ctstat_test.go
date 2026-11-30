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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// One GET_STATS_CPU message as the kernel sends it: an nfgenmsg (its
// res_id the CPU), then the counters.
func ctStatMsg(cpu uint16, attrs map[uint16]uint32) []byte {
	m := (&nl.Nfgenmsg{NfgenFamily: unix.AF_UNSPEC, Version: nl.NFNETLINK_V0, ResId: cpu}).Serialize()
	for typ, v := range attrs {
		m = append(m, nl.NewRtAttr(int(typ), nl.BEUint32Attr(v)).Serialize()...)
	}
	return m
}

func TestCtStatsSum(t *testing.T) {
	got, err := ctStatsSum([][]byte{
		ctStatMsg(0, map[uint16]uint32{9: 0x800, 10: 0x800, 8: 5}),
		ctStatMsg(1, map[uint16]uint32{9: 10, 1: 99}), // 1: no longer used
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]uint64{"insert_failed": 0x80a, "drop": 0x800, "insert": 5}, got)
	_, err = ctStatsSum([][]byte{{1, 2}})
	assert.Error(t, err)
}

// TestNetnsConntrackStats reads the kernel's, in this test's namespace.
func TestNetnsConntrackStats(t *testing.T) {
	netnsOrSkip(t)
	h := newHost(t, "ct")
	var got map[string]uint64
	require.NoError(t, h.in(func() (err error) { got, err = ConntrackStats(); return err }))
	assert.Contains(t, got, "insert_failed")
}
