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
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On the eBPF stage a selected pod's datagram to a destination its policy
// doesn't cover (outside the cluster networks) leaves untranslated, whole:
// its first fragment leaves a record with no slot, which its later
// fragments follow (before, only a translated first fragment was recorded,
// and the rest were dropped as frag_untracked).
func TestNetnsEBPFStageUntranslatedFragments(t *testing.T) {
	netnsOrSkip(t)
	for _, v6 := range []bool{false, true} {
		t.Run(map[bool]string{false: "IPv4", true: "IPv6"}[v6], func(t *testing.T) {
			s := newStageTopo(t, v6, 0, 1000)
			all := []Destination{{Prefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}}}
			not := []Destination{{Prefixes: []netip.Prefix{netip.PrefixFrom(s.server, s.server.BitLen())}}}
			eg4, eg6 := netip.MustParseAddr("172.30.10.110"), netip.MustParseAddr("fdaa::110")
			require.NoError(t, s.o.SyncEBPFStage(PodStage{
				PodSets: map[uint8][]string{stagePodSet: {"p"}},
				Policies: map[string]Policy{"p": {
					V4: &PolicyFamily{Include: all, Exclude: not, Slot: stageSlot, Address: eg4},
					V6: &PolicyFamily{Include: all, Exclude: not, Slot: stageSlot + 1, Address: eg6}}},
				Slots: map[uint8]Slot{
					stageSlot:     {Addr: eg4, First: stageFirst, Last: stageLast, MSS: 1000},
					stageSlot + 1: {Addr: eg6, First: stageFirst, Last: stageLast, MSS: 1000}},
			}, map[uint8]SlotRoute{
				stageSlot:     {Target: TargetDirect, Table: 254},
				stageSlot + 1: {Target: TargetDirect, Table: 254}}))
			hp := net.JoinHostPort(s.server.String(), "8054")
			udpEcho(t, s.srv, hp)
			fam := map[bool]int{false: 0, true: 1}[v6]
			require.NoError(t, s.pod.in(func() error {
				c, err := net.DialTimeout("udp", hp, time.Second)
				if err != nil {
					return err
				}
				defer c.Close()
				// A new topology's first exchange can wait out IPv6 DAD and
				// neighbour discovery: answered once before the checks.
				buf := make([]byte, 65536)
				for end := time.Now().Add(5 * time.Second); ; {
					_ = c.SetDeadline(time.Now().Add(300 * time.Millisecond))
					if _, err := c.Write([]byte("warm")); err != nil {
						return err
					}
					if _, err := c.Read(buf); err == nil {
						break
					}
					if time.Now().After(end) {
						return fmt.Errorf("no answer to a small datagram; %v", nonzero(s.counts()))
					}
				}
				for _, size := range []int{100, 4000} {
					if _, err := c.Write(make([]byte, size)); err != nil {
						return err
					}
					// Its own reply, by its size: a late one to the warm-up
					// may come first.
					got := false
					for end := time.Now().Add(3 * time.Second); !got && time.Now().Before(end); {
						_ = c.SetDeadline(end)
						n, err := c.Read(buf)
						if err != nil {
							break
						}
						line, _, _ := strings.Cut(string(buf[:n]), "\n")
						if n-len(line)-1 != size {
							continue
						}
						got = true
						assert.Contains(t, line, s.podAddr.String(), "untranslated: the destination is excluded")
					}
					assert.True(t, got, "%d bytes arrived whole and were answered; frag_untracked %d; counts %v", size,
						s.counts()["frag_untracked"][fam], nonzero(s.counts()))
				}
				return nil
			}))
			assert.Zero(t, s.counts()["frag_untracked"][fam], "every later fragment followed its first")
		})
	}
}
