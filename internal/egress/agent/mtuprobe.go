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
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// Tunnel path MTU probe (user decision 2026-12-12: ICMP echo with DF):
// every probeInterval each tunnel peer being probed is sent two ICMP
// echoes with DF set, a small one and one as large as the route to it
// carries, the size the tunnel takes the path to carry (PathMTU, D13). The
// small one answered and the large not, round after round: the path
// between the nodes carries less, so full-size tunnel packets are lost
// while the tunnel probes, which are small, pass. A single round can be a
// lost packet, so each is only counted and logged (the alert wants them
// to go on); it never marks a peer down.
const (
	mtuSmall = 64 // the small echo's IP packet, bytes
	mtuWait  = time.Second
)

var mtuProbeFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: purelbv2.MetricsNamespace, Subsystem: "egress", Name: "tunnel_mtu_probe_failures_total",
	Help: "Probes of a tunnel peer, by family, whose small ICMP echo was answered but whose echo as large as the route to the peer carries (DF set) was not. Failing probe after probe, the path between the nodes carries less than the tunnel's packets need; a single one can be a lost packet. Never marks the peer down.",
}, []string{"family"})

func init() {
	prometheus.MustRegister(mtuProbeFailures)
	for _, fam := range []string{"ipv4", "ipv6"} {
		mtuProbeFailures.WithLabelValues(fam)
	}
}

// mtuResult is one peer's answers in a round: to the small echo, to the
// large one, and the large one's size (0: not sent).
type mtuResult struct {
	small, large bool
	size         int
}

// runMTUProbes probes the path MTU to the tunnel peers runProbes probes,
// until s stops. Its own goroutine: an echo's wait never holds up the
// tunnel probes.
func (a *Agent) runMTUProbes(s *session) {
	t := time.NewTicker(probeInterval)
	defer t.Stop()
	failing := map[netip.Addr]bool{}
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
		}
		if p := a.probing.Load(); p != nil {
			failing = a.mtuRound(*p, failing)
		}
	}
}

// mtuRound probes the targets once, failing being the peer addresses that
// failed the last round, and returns those failing this one. A failure is
// the small echo answered and the large one not; a peer answering neither
// is the tunnel probes' to report. runMTUProbes only.
func (a *Agent) mtuRound(targets map[netip.Addr]probeTarget, failing map[netip.Addr]bool) map[netip.Addr]bool {
	next := map[netip.Addr]bool{}
	for _, v6 := range []bool{false, true} {
		var fam []netip.Addr
		for addr := range targets {
			if addr.Is6() == v6 {
				fam = append(fam, addr)
			}
		}
		if len(fam) == 0 {
			continue
		}
		res, err := probeMTU(fam, mtuWait)
		if err != nil {
			logging.Debug(a.logger, "op", "egressMTUProbe", "node", a.node, "error", err, "msg", "probing the path MTU to the tunnel peers")
		}
		for addr, r := range res {
			if !r.small || r.large || r.size == 0 {
				continue
			}
			mtuProbeFailures.WithLabelValues(fwdFamily(addr)).Inc()
			next[addr] = true
			if !failing[addr] {
				logging.Info(a.logger, "op", "egressMTUProbe", "node", a.node, "peer", targets[addr].node, "address", addr,
					"answered", mtuSmall, "lost", r.size,
					"msg", "a tunnel peer answers a small echo but not one as large as the route to it carries; if this goes on, the path between the nodes carries less, and full-size tunnel packets are lost")
			}
		}
	}
	for addr := range failing {
		if !next[addr] {
			logging.Info(a.logger, "op", "egressMTUProbe", "node", a.node, "address", addr,
				"msg", "a tunnel peer answers full-size echoes again, or is no longer probed")
		}
	}
	return next
}

// probeMTU sends each target, all of one family, a small and a large ICMP
// echo with DF, and waits up to wait for the replies. From the calling
// thread's network namespace. The large echoes carry the next id: with the
// small one's, a peer's conntrack sees both echoes as one flow, and when
// they arrive in one receive batch it drops the second, unanswered.
func probeMTU(targets []netip.Addr, wait time.Duration) (map[netip.Addr]mtuResult, error) {
	v6 := targets[0].Is6()
	conn, err := icmpConn(v6)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	id := uint16(rand.N(1 << 16))
	out := map[netip.Addr]mtuResult{}
	var errs []error
	for i, to := range targets {
		dst := &net.IPAddr{IP: to.AsSlice()}
		if _, err := conn.WriteTo(echo(v6, id, uint16(i), mtuSmall), dst); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", to, err))
			continue
		}
		r := mtuResult{}
		if mtu, err := routeMTU(to); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", to, err))
		} else {
			// A large echo the kernel couldn't send (a device dropping
			// it at once, as a veth to a smaller MTU does) is unanswered
			// too.
			r.size = mtu
			if _, err := conn.WriteTo(echo(v6, id+1, uint16(i), mtu), dst); err != nil {
				errs = append(errs, fmt.Errorf("%s, %d bytes: %w", to, mtu, err))
			}
		}
		out[to] = r
	}
	if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
		return nil, err
	}
	buf := make([]byte, 1<<16)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			}
			return nil, err
		}
		i, large, ok := echoReply(v6, id, buf[:n])
		if !ok || i >= len(targets) {
			continue
		}
		to := targets[i]
		ip, _ := netip.AddrFromSlice(from.(*net.IPAddr).IP)
		r, sent := out[to]
		if !sent || ip.Unmap() != to {
			continue
		}
		if large {
			r.large = true
		} else {
			r.small = true
		}
		out[to] = r
	}
	return out, errors.Join(errs...)
}

// icmpConn is a raw ICMP (ICMPv6) socket that sets DF on what it sends,
// at any size up to the device's MTU: IP_PMTUDISC_PROBE ignores the path
// MTU the kernel has learned, which the probe is testing.
func icmpConn(v6 bool) (net.PacketConn, error) {
	family, proto := unix.AF_INET, unix.IPPROTO_ICMP
	if v6 {
		family, proto = unix.AF_INET6, unix.IPPROTO_ICMPV6
	}
	fd, err := unix.Socket(family, unix.SOCK_RAW|unix.SOCK_CLOEXEC, proto)
	if err != nil {
		return nil, fmt.Errorf("opening an ICMP socket: %w", err)
	}
	if v6 {
		err = errors.Join(unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_MTU_DISCOVER, unix.IPV6_PMTUDISC_PROBE),
			unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_DONTFRAG, 1))
	} else {
		err = unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_PROBE)
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("setting DF on the ICMP socket: %w", err)
	}
	f := os.NewFile(uintptr(fd), "icmp")
	defer func() { _ = f.Close() }()
	return net.FilePacketConn(f)
}

// routeMTU is the MTU the tunnel takes the path to dst to carry, as
// PathMTU reads it: the route's, else its link's.
func routeMTU(dst netip.Addr) (int, error) {
	routes, err := netlink.RouteGet(dst.AsSlice())
	if err != nil {
		return 0, err
	}
	if len(routes) == 0 {
		return 0, fmt.Errorf("no route")
	}
	if routes[0].MTU > 0 {
		return routes[0].MTU, nil
	}
	l, err := netlink.LinkByIndex(routes[0].LinkIndex)
	if err != nil {
		return 0, err
	}
	return l.Attrs().MTU, nil
}

// echo is an ICMP (ICMPv6) echo request making an IP packet of size bytes.
// The kernel sums an ICMPv6 one.
func echo(v6 bool, id, seq uint16, size int) []byte {
	b := make([]byte, size-ipHeader(v6))
	b[0] = 8 // echo request
	if v6 {
		b[0] = 128
	}
	binary.BigEndian.PutUint16(b[4:], id)
	binary.BigEndian.PutUint16(b[6:], seq)
	if !v6 {
		binary.BigEndian.PutUint16(b[2:], checksum(b))
	}
	return b
}

// echoReply reads an echo reply to probeMTU's echoes with id, from a raw
// socket (an IPv4 one's packets start with their IP header): its sequence
// number, the index of the target it answers, and whether it answers the
// large echo, which carries id+1.
func echoReply(v6 bool, id uint16, b []byte) (int, bool, bool) {
	reply := byte(0)
	if v6 {
		reply = 129
	} else {
		if len(b) < 20 {
			return 0, false, false
		}
		b = b[int(b[0]&0x0f)*4:]
	}
	if len(b) < 8 || b[0] != reply {
		return 0, false, false
	}
	seq := int(binary.BigEndian.Uint16(b[6:]))
	switch binary.BigEndian.Uint16(b[4:]) {
	case id:
		return seq, false, true
	case id + 1:
		return seq, true, true
	}
	return 0, false, false
}

func ipHeader(v6 bool) int {
	if v6 {
		return 40
	}
	return 20
}

// checksum is the Internet checksum of b (RFC 1071).
func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
