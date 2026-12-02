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

package cniplugin

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"purelb.io/internal/egress/cnisock"
)

// TestNetnsProbe sends the stage probe as an ADD asked: from each pod
// address, inside the pod's namespace, then reports what it sent. The
// probe destinations are local in the test namespace, so the datagrams
// can be read. It needs CAP_SYS_ADMIN; PURELB_NETNS_TESTS=required turns
// a skip into a failure.
func TestNetnsProbe(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	require.NoError(t, err)
	defer orig.Close()
	name := fmt.Sprintf("purelb-probe-test-%d", os.Getpid())
	pod, err := netns.NewNamed(name)
	if err != nil {
		if os.Getenv("PURELB_NETNS_TESTS") == "required" {
			t.Fatalf("creating a network namespace: %v", err)
		}
		t.Skipf("creating a network namespace: %v", err)
	}
	defer func() { _ = netns.DeleteNamed(name) }()
	defer pod.Close()

	// In the pod's namespace: its addresses and the probe destinations on
	// lo, and a listener per family.
	lo, err := netlink.LinkByName("lo")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetUp(lo))
	for _, a := range []string{"10.244.2.9/32", "fd00:244:2::9/128", cnisock.ProbeV4.String() + "/32", cnisock.ProbeV6.String() + "/128"} {
		addr, err := netlink.ParseAddr(a)
		require.NoError(t, err)
		addr.Flags = unix.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(lo, addr))
	}
	var listeners []*net.UDPConn
	for _, to := range []net.IP{cnisock.ProbeV4.AsSlice(), cnisock.ProbeV6.AsSlice()} {
		l, err := net.ListenUDP("udp", &net.UDPAddr{IP: to, Port: cnisock.ProbePort})
		require.NoError(t, err)
		defer l.Close()
		listeners = append(listeners, l)
	}
	require.NoError(t, netns.Set(orig))

	sock, reqs := agent(t, cnisock.Response{Result: cnisock.ResultReady, Probe: true})
	var out, log bytes.Buffer
	// A third address the namespace doesn't have: not sent, not reported.
	prev := `{"cniVersion":"1.0.0","ips":[{"address":"10.244.2.9/24"},{"address":"fd00:244:2::9/64"},{"address":"10.244.2.10/24"}]}`
	err = plugin{out: &out, log: &log, now: time.Now}.add(&skel.CmdArgs{ContainerID: "c1", Netns: "/var/run/netns/" + name,
		IfName: "eth0", Args: podArgsStr, StdinData: conf(t, "1.0.0", sock, prev)})
	require.NoError(t, err)
	assert.Contains(t, log.String(), "from 10.244.2.10")

	here, err := netns.Get()
	require.NoError(t, err)
	defer here.Close()
	assert.True(t, here.Equal(orig), "back in its own namespace")
	for i, from := range []string{"10.244.2.9", "fd00:244:2::9"} {
		require.NoError(t, listeners[i].SetReadDeadline(time.Now().Add(2*time.Second)))
		buf := make([]byte, 64)
		n, src, err := listeners[i].ReadFromUDP(buf)
		require.NoError(t, err, from)
		assert.Equal(t, from, src.IP.String())
		assert.Equal(t, string(cnisock.ProbePayload), string(buf[:n]))
	}
	r := reqs.take()
	require.Len(t, r, 2)
	assert.Equal(t, cnisock.OpProbe, r[1].Op)
	assert.Equal(t, []string{"10.244.2.9", "fd00:244:2::9"}, r[1].IPs)
	assert.Contains(t, log.String(), `"ips":"10.244.2.9,fd00:244:2::9","level":"info","msg":"stage probe sent"`)
}

// TestNetnsHostDevice: an ADD names the pod interface's host-side device
// (its veth's peer); an interface that isn't a veth or netkit, or isn't
// there, names none.
func TestNetnsHostDevice(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	require.NoError(t, err)
	defer orig.Close()
	name := fmt.Sprintf("purelb-hostdev-test-%d", os.Getpid())
	pod, err := netns.NewNamed(name)
	if err != nil {
		if os.Getenv("PURELB_NETNS_TESTS") == "required" {
			t.Fatalf("creating a network namespace: %v", err)
		}
		t.Skipf("creating a network namespace: %v", err)
	}
	defer func() { _ = netns.DeleteNamed(name) }()
	defer pod.Close()
	require.NoError(t, netns.Set(orig))

	// Two host-side devices, so the one named can't be right by chance.
	for _, n := range []string{"plhd-other", "plhd-host"} {
		peer := n + "p"
		require.NoError(t, netlink.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: n}, PeerName: peer}))
		defer func() { _ = netlink.LinkDel(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: n}}) }()
	}
	p, err := netlink.LinkByName("plhd-hostp")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetNsFd(p, int(pod)))
	require.NoError(t, netns.Set(pod))
	p, err = netlink.LinkByName("plhd-hostp")
	require.NoError(t, err)
	require.NoError(t, netlink.LinkSetName(p, "eth0"))
	require.NoError(t, netns.Set(orig))
	host, err := netlink.LinkByName("plhd-host")
	require.NoError(t, err)

	path := "/var/run/netns/" + name
	assert.Equal(t, host.Attrs().Index, hostDevice(path, "eth0"))
	assert.Zero(t, hostDevice(path, "lo"), "not a veth")
	assert.Zero(t, hostDevice(path, "eth1"), "not there")
	assert.Zero(t, hostDevice("/var/run/netns/purelb-no-such-netns", "eth0"), "no namespace")

	// The pod's addresses, for a primary whose result gives none (#25):
	// global ones only.
	require.NoError(t, netns.Set(pod))
	eth0, err := netlink.LinkByName("eth0")
	require.NoError(t, err)
	for _, a := range []string{"10.88.0.5/24", "fd88::5/64", "fe80::5/64"} {
		ad, err := netlink.ParseAddr(a)
		require.NoError(t, err)
		ad.Flags = unix.IFA_F_NODAD
		require.NoError(t, netlink.AddrAdd(eth0, ad))
	}
	require.NoError(t, netns.Set(orig))
	assert.ElementsMatch(t, []string{"10.88.0.5", "fd88::5"}, netnsAddrs(path, "eth0"))
	assert.Empty(t, netnsAddrs(path, "lo"), "no global address")
	assert.Empty(t, netnsAddrs(path, "eth1"), "not there")
	assert.Empty(t, netnsAddrs("/var/run/netns/purelb-no-such-netns", "eth0"), "no namespace")

	sock, reqs := agent(t, cnisock.Response{Result: cnisock.ResultReady})
	var out, log bytes.Buffer
	err = plugin{out: &out, log: &log, now: time.Now}.add(&skel.CmdArgs{ContainerID: "c1", Netns: path,
		IfName: "eth0", Args: podArgsStr, StdinData: conf(t, "1.0.0", sock, prev100)})
	require.NoError(t, err)
	r := reqs.take()
	require.Len(t, r, 1)
	assert.Equal(t, host.Attrs().Index, r[0].HostIfindex)
	assert.Equal(t, []string{"10.244.2.9", "fd00:244:2::9"}, r[0].IPs, "the result's, not the interface's")

	// A primary whose result gives the pod no address: the interface's.
	out.Reset()
	err = plugin{out: &out, log: &log, now: time.Now}.add(&skel.CmdArgs{ContainerID: "c2", Netns: path,
		IfName: "eth0", Args: podArgsStr, StdinData: conf(t, "1.0.0", sock, `{"cniVersion":"1.0.0"}`)})
	require.NoError(t, err)
	r = reqs.take()
	require.Len(t, r, 1)
	assert.ElementsMatch(t, []string{"10.88.0.5", "fd88::5"}, r[0].IPs)
}

// TestFromResult picks the host-side device and the pod's MAC from the
// primary's result, without netlink: a sandbox-less entry whose sysfs
// iflink differs from its ifindex (a veth's peer; not a bridge), and the
// pod interface's own MAC (never the host veth's).
func TestFromResult(t *testing.T) {
	defer func(d string) { sysNet = d }(sysNet)
	sysNet = t.TempDir()
	dev := func(name string, ifindex, iflink int) {
		require.NoError(t, os.MkdirAll(filepath.Join(sysNet, name), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sysNet, name, "ifindex"), []byte(fmt.Sprintf("%d\n", ifindex)), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(sysNet, name, "iflink"), []byte(fmt.Sprintf("%d\n", iflink)), 0o644))
	}
	dev("cni0", 4, 4)     // the bridge: links to itself
	dev("veth1234", 9, 2) // the pod's veth: its peer is eth0 (2) in the pod
	result := func(s string) types.Result {
		r, err := version.NewResult("1.0.0", []byte(s))
		require.NoError(t, err)
		return r
	}
	bridge := result(`{"cniVersion":"1.0.0","interfaces":[{"name":"cni0","mac":"aa:bb:cc:dd:ee:00"},
		{"name":"veth1234","mac":"aa:bb:cc:dd:ee:01"},{"name":"eth0","mac":"0a:58:0a:f4:01:07","sandbox":"/var/run/netns/cni-1"}],
		"ips":[{"interface":2,"address":"10.244.1.7/24"}]}`)
	host, mac := fromResult(bridge, "eth0")
	assert.Equal(t, 9, host, "the veth, not the bridge")
	assert.Equal(t, [6]byte{0x0a, 0x58, 0x0a, 0xf4, 0x01, 0x07}, mac, "the pod's own interface's")

	podOnly := result(`{"cniVersion":"1.0.0","interfaces":[{"name":"eth0","mac":"0a:58:0a:f4:01:08","sandbox":"/var/run/netns/cni-2"}],
		"ips":[{"interface":0,"address":"10.244.1.8/24"}]}`)
	host, mac = fromResult(podOnly, "eth0")
	assert.Zero(t, host, "no host side listed: read from the pod's namespace")
	assert.Equal(t, [6]byte{0x0a, 0x58, 0x0a, 0xf4, 0x01, 0x08}, mac)

	unknown := result(`{"cniVersion":"1.0.0","interfaces":[{"name":"lxc-gone"},{"name":"eth0","sandbox":"/var/run/netns/cni-3"}]}`)
	host, mac = fromResult(unknown, "eth0")
	assert.Zero(t, host, "a device sysfs doesn't have")
	assert.Zero(t, mac, "no MAC given: the agent reads it")
}
