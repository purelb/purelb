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
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/google/nftables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// hostGeneveRefused runs at the end of tunnelCase's plain case (L3, IPv4
// inside and out), with A's hardening table in place: the pod's traffic
// still crosses the tunnel (pl_steer marks it the datapath's), and a
// process on A, as a hostNetwork pod's could, sending a hand-built Geneve
// datagram to B's tunnel port, its inner packet from the egress address in
// A's own slice, is dropped by tun_out: B couldn't tell it from A's kernel
// tunnel traffic.
func hostGeneveRefused(t *testing.T, a, pod, srv *host, egress4, server string) {
	t.Helper()
	nft, err := nftables.New(nftables.WithNetNSFd(int(a.ns)))
	require.NoError(t, err)
	require.NoError(t, SyncTable(nft, Table{Hardening: Hardening{TunnelPort: 6082, MarkShift: 0,
		Nodes:  []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2")},
		Self:   []netip.Addr{netip.MustParseAddr("10.0.0.1")},
		Egress: []netip.Addr{netip.MustParseAddr(egress4)}}}))
	require.NoError(t, pod.in(func() error {
		d := net.Dialer{Timeout: 5 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(egress4), Port: slicePort + 1}}
		conn, err := d.Dial("tcp", net.JoinHostPort(server, "8080"))
		if err != nil {
			return err
		}
		return conn.Close()
	}), "the pod's traffic crosses the tunnel with A's hardening in place")
	heard := listenUDPNet(t, srv, "udp", 5355)
	src, dst := netip.MustParseAddr(egress4).As4(), netip.MustParseAddr(server).As4()
	body := []byte("from A's host")
	udp := binary.BigEndian.AppendUint16(nil, slicePort)
	udp = binary.BigEndian.AppendUint16(udp, 5355)
	udp = binary.BigEndian.AppendUint16(udp, uint16(8+len(body)))
	udp = append(udp, 0, 0) // no checksum (IPv4)
	udp = append(udp, body...)
	ip := []byte{0x45, 0, 0, 0, 0, 0, 0, 0, 64, unix.IPPROTO_UDP, 0, 0}
	binary.BigEndian.PutUint16(ip[2:], uint16(20+len(udp)))
	ip = append(append(ip, src[:]...), dst[:]...)
	var sum uint32
	for i := 0; i < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(ip[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(ip[10:], ^uint16(sum))
	gen := append([]byte{0, 0, 0x08, 0x00, 0, 0, 1, 0}, append(ip, udp...)...) // VNI 1, inner IPv4
	require.NoError(t, a.in(func() error {
		c, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.ParseIP("10.0.0.1")}, &net.UDPAddr{IP: net.ParseIP("10.0.0.2"), Port: 6082})
		if err != nil {
			return err
		}
		defer c.Close()
		for range 3 {
			// Dropped on output: the sender is told.
			assert.ErrorIs(t, func() error { _, err := c.Write(gen); return err }(), unix.EPERM)
		}
		return nil
	}))
	time.Sleep(500 * time.Millisecond)
	assert.Zero(t, heard(), "the server heard %d datagrams a process on A sent as transit from %s", heard(), egress4)
	drops, err := HardeningDrops(nft)
	require.NoError(t, err)
	assert.Equal(t, uint64(3), drops["tun_out"][0], "tun_out dropped them")
}
