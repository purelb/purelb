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
	"bytes"
	"net/netip"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// An echo makes an IP packet of the size asked, and its reply is matched
// by id: both families. An IPv4 one sums to zero with its checksum.
func TestEcho(t *testing.T) {
	e4, e6 := echo(false, 0x1234, 7, 1500), echo(true, 0x1234, 7, 1500)
	assert.Len(t, e4, 1480)
	assert.Len(t, e6, 1460)
	assert.Equal(t, uint16(0), checksum(e4), "IPv4 checksum")

	reply4 := append(make([]byte, 20), e4[:8]...)
	reply4[0], reply4[20] = 0x45, 0
	seq, ok := echoReply(false, 0x1234, reply4)
	assert.True(t, ok)
	assert.EqualValues(t, 7, seq)
	_, ok = echoReply(false, 0x4321, reply4)
	assert.False(t, ok, "another id")
	reply6 := append([]byte{}, e6[:8]...)
	reply6[0] = 129
	seq, ok = echoReply(true, 0x1234, reply6)
	assert.True(t, ok)
	assert.EqualValues(t, 7, seq)
	_, ok = echoReply(true, 0x1234, e6[:8])
	assert.False(t, ok, "a request isn't a reply")
}

// The probe across a veth to a peer namespace, both families: a peer whose
// link carries the route's MTU answers both echoes; one whose link carries
// less answers only the small one, counted once a round and logged once;
// one answering nothing isn't counted.
func TestNetnsMTUProbe(t *testing.T) {
	sandbox(t)
	_, peerNS := podNetnsAt(t, "pv0", "10.9.0.2/24", "fd09::2/64")
	pv0, err := netlink.LinkByName("pv0")
	require.NoError(t, err)
	for _, a := range []string{"10.9.0.1/24", "fd09::1/64"} {
		addr, err := netlink.ParseAddr(a)
		require.NoError(t, err)
		addr.Flags = unix.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(pv0, addr))
	}
	p4, p6 := netip.MustParseAddr("10.9.0.2"), netip.MustParseAddr("fd09::2")
	// Probe once the pair carries traffic both ways. The kernel starts a
	// device's transmit queue some time after it reports the link running,
	// and drops what the device sends before then: the peer's reply to the
	// first ARP request, which ARP repeats only after the probe's 1 s wait.
	// The queue is the device's, so one answered IPv4 echo readies IPv6 too.
	// Polled on this goroutine, whose thread is in the test's netns.
	for deadline := time.Now().Add(5 * time.Second); ; {
		res, err := probeMTU([]netip.Addr{p4}, mtuWait)
		require.NoError(t, err)
		if res[p4].small {
			break
		}
		require.True(t, time.Now().Before(deadline), "the veth pair never carried an echo")
	}
	// node-c answers nothing: the tunnel probes' to report, never an MTU
	// failure.
	targets := map[netip.Addr]probeTarget{p4: {node: "node-b"}, p6: {node: "node-b"},
		netip.MustParseAddr("10.9.0.99"): {node: "node-c"}, netip.MustParseAddr("fd09::99"): {node: "node-c"}}

	for _, to := range []netip.Addr{p4, p6} {
		res, err := probeMTU([]netip.Addr{to}, mtuWait)
		require.NoError(t, err)
		assert.Equal(t, mtuResult{small: true, large: true, size: 1500}, res[to], "%s carries 1500", to)
	}
	var logs bytes.Buffer
	a := New(log.NewJSONLogger(&logs), testNode, "purelb-system")
	before4, before6 := testutil.ToFloat64(mtuProbeFailures.WithLabelValues("ipv4")), testutil.ToFloat64(mtuProbeFailures.WithLabelValues("ipv6"))
	assert.Empty(t, a.mtuRound(targets, nil))

	h, err := netlink.NewHandleAt(peerNS, unix.NETLINK_ROUTE)
	require.NoError(t, err)
	defer h.Close()
	eth0, err := h.LinkByName("eth0")
	require.NoError(t, err)
	require.NoError(t, h.LinkSetMTU(eth0, 1400))
	for _, to := range []netip.Addr{p4, p6} {
		// The veth drops the large echo: IPv4 says nothing, IPv6's send
		// fails (ENOBUFS). Unanswered either way.
		res, _ := probeMTU([]netip.Addr{to}, mtuWait)
		assert.Equal(t, mtuResult{small: true, size: 1500}, res[to], "%s carries less", to)
	}
	failing := a.mtuRound(targets, nil)
	assert.Equal(t, map[netip.Addr]bool{p4: true, p6: true}, failing)
	failing = a.mtuRound(targets, failing)
	assert.Equal(t, before4+2, testutil.ToFloat64(mtuProbeFailures.WithLabelValues("ipv4")), "once a round")
	assert.Equal(t, before6+2, testutil.ToFloat64(mtuProbeFailures.WithLabelValues("ipv6")))
	assert.Equal(t, 2, bytes.Count(logs.Bytes(), []byte("not one as large as the route to it carries")), "logged once per peer address")
	assert.Contains(t, logs.String(), `"lost":1500`)

	require.NoError(t, h.LinkSetMTU(eth0, 1500))
	assert.Empty(t, a.mtuRound(targets, failing))
	assert.Equal(t, 2, bytes.Count(logs.Bytes(), []byte("answers full-size echoes again")))
	assert.Equal(t, before4+2, testutil.ToFloat64(mtuProbeFailures.WithLabelValues("ipv4")))
}
