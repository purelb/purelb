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
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// PodDev is what pl_pod_tag knows of one pod's host-side device.
type PodDev struct {
	// V4 and V6 are the pod's addresses, the only sources it may use
	// (D20); invalid when it has none in that family.
	V4, V6 netip.Addr
	// PodSet is its pod-set id, 0 when no policy selects it.
	PodSet uint8
	// Hold drops its traffic leaving the cluster (FailClosed).
	Hold bool
	// MAC is the pod's own interface's, for an error sent back to it (the
	// eBPF stage, design 6.13); zero when not known.
	MAC [6]byte
}

// SetPodDev programs the pod device ifindex.
func (o *Objects) SetPodDev(ifindex int, d PodDev) error {
	v := egressPodDev{PodSet: d.PodSet, Hold: b2u(d.Hold), Mac: d.MAC}
	if d.V4.IsValid() {
		w, _ := words(d.V4)
		v.V4, v.HasV4 = w[0], 1
	}
	if d.V6.IsValid() {
		v.V6, _ = words(d.V6)
		v.HasV6 = 1
	}
	if err := o.PodDevs.Put(uint32(ifindex), &v); err != nil {
		return err
	}
	// Each address finds its device, for what comes to the pod, and on netkit
	// for what leaves it (design 6.4).
	var errs []error
	for _, ip := range []netip.Addr{d.V4, d.V6} {
		if ip.IsValid() {
			k := addrKey(ip)
			errs = append(errs, o.PodSrc.Put(&k, uint32(ifindex)))
		}
	}
	return errors.Join(errs...)
}

// SweepPodSrc removes each pod_src entry that doesn't map an address to
// the device keep has for it (an entry left by a device gone or set
// another way), and reports how many it removed. Without its entry a
// netkit pod's traffic isn't found by source (design 6.4).
func (o *Objects) SweepPodSrc(keep map[netip.Addr]int) (int, error) {
	var k egressAddrKey
	var v uint32
	var stale []egressAddrKey
	it := o.PodSrc.Iterate()
	for it.Next(&k, &v) {
		if keep[unwords(k.Addr, k.Family == familyV6)] != int(v) {
			stale = append(stale, k)
		}
	}
	if err := it.Err(); err != nil {
		return 0, err
	}
	var errs []error
	for i := range stale {
		errs = append(errs, ignoreNotExist(o.PodSrc.Delete(&stale[i])))
	}
	return len(stale), errors.Join(errs...)
}

// DeletePodDev removes the pod device ifindex.
func (o *Objects) DeletePodDev(ifindex int) error {
	var errs []error
	var v egressPodDev
	if err := o.PodDevs.Lookup(uint32(ifindex), &v); err == nil {
		// An address a newer pod took keeps its entry: that pod's device.
		del := func(a netip.Addr) {
			k := addrKey(a)
			var cur uint32
			if err := o.PodSrc.Lookup(&k, &cur); err == nil && cur == uint32(ifindex) {
				errs = append(errs, ignoreNotExist(o.PodSrc.Delete(&k)))
			}
		}
		if v.HasV4 != 0 {
			del(unwords([4]uint32{v.V4}, false))
		}
		if v.HasV6 != 0 {
			del(unwords(v.V6, true))
		}
	}
	errs = append(errs, ignoreNotExist(o.PodDevs.Delete(uint32(ifindex))))
	return errors.Join(errs...)
}

// RecoverPodDevs reads the pod devices back from the maps (D12).
func (o *Objects) RecoverPodDevs() (map[int]PodDev, error) {
	out := map[int]PodDev{}
	var k uint32
	var v egressPodDev
	it := o.PodDevs.Iterate()
	for it.Next(&k, &v) {
		d := PodDev{PodSet: v.PodSet, Hold: v.Hold != 0, MAC: v.Mac}
		if v.HasV4 != 0 {
			d.V4 = unwords([4]uint32{v.V4}, false)
		}
		if v.HasV6 != 0 {
			d.V6 = unwords(v.V6, true)
		}
		out[int(k)] = d
	}
	return out, it.Err()
}

// SyncCluster makes the cluster-network maps hold exactly prefixes.
func (o *Objects) SyncCluster(prefixes []netip.Prefix) error {
	want4, want6 := map[egressLpm4]bool{}, map[egressLpm6]bool{}
	for _, p := range prefixes {
		p = p.Masked()
		w, _ := words(p.Addr())
		if p.Addr().Is4() {
			want4[egressLpm4{Prefixlen: uint32(p.Bits()), Addr: w[0]}] = true
		} else {
			want6[egressLpm6{Prefixlen: uint32(p.Bits()), Addr: w}] = true
		}
	}
	var errs []error
	one := uint8(1)
	var k4 egressLpm4
	var v uint8
	var stale4 []egressLpm4
	it := o.Cluster4.Iterate()
	for it.Next(&k4, &v) {
		if !want4[k4] {
			stale4 = append(stale4, k4)
		}
		delete(want4, k4)
	}
	errs = append(errs, it.Err())
	for _, k := range stale4 {
		errs = append(errs, ignoreNotExist(o.Cluster4.Delete(&k)))
	}
	for k := range want4 {
		errs = append(errs, o.Cluster4.Put(&k, &one))
	}
	var k6 egressLpm6
	var stale6 []egressLpm6
	it = o.Cluster6.Iterate()
	for it.Next(&k6, &v) {
		if !want6[k6] {
			stale6 = append(stale6, k6)
		}
		delete(want6, k6)
	}
	errs = append(errs, it.Err())
	for _, k := range stale6 {
		errs = append(errs, ignoreNotExist(o.Cluster6.Delete(&k)))
	}
	for k := range want6 {
		errs = append(errs, o.Cluster6.Put(&k, &one))
	}
	return errors.Join(errs...)
}

// SyncBroadcasts makes the directed-broadcast map hold exactly addrs (IPv4;
// others are ignored).
func (o *Objects) SyncBroadcasts(addrs []netip.Addr) error {
	want := map[uint32]bool{}
	for _, a := range addrs {
		if a.Is4() {
			w, _ := words(a)
			want[w[0]] = true
		}
	}
	var errs []error
	var k uint32
	var v uint8
	var stale []uint32
	it := o.Bcast4.Iterate()
	for it.Next(&k, &v) {
		if !want[k] {
			stale = append(stale, k)
		}
		delete(want, k)
	}
	errs = append(errs, it.Err())
	for _, k := range stale {
		errs = append(errs, ignoreNotExist(o.Bcast4.Delete(&k)))
	}
	one := uint8(1)
	for k := range want {
		errs = append(errs, o.Bcast4.Put(&k, &one))
	}
	return errors.Join(errs...)
}

// PodDevice is a pod network namespace's host-side device.
type PodDevice struct {
	Ifindex int
	Name    string
	// Kind is the link type: "veth" or "netkit".
	Kind string
	// MAC is the pod's own interface's MAC.
	MAC [6]byte
}

// PodDevices maps every address in a pod network namespace to that
// namespace's host-side device. Each veth or netkit in this namespace names
// its peer's namespace by id (link-netnsid); one address dump per such
// namespace, by id (IFA_TARGET_NETNSID), lists the peer's addresses
// without entering it, so no capability beyond CAP_NET_ADMIN is needed, no
// traffic is sent, and bridge and routed CNIs are found the same way.
func PodDevices(h *netlink.Handle) (map[netip.Addr]PodDevice, error) {
	var c PodDevCache
	devs, _, err := c.Refresh(h, PodDevRead{Full: true})
	return devs, err
}

// PodDevCache keeps what was read of each pod device's peer, so that an
// apply reads a peer namespace only for a device that is new, changed or
// not done yet (user decision 2026-11-21): reading every pod's namespace
// on every apply took seconds while a CNI created endpoints (measured on
// Cilium: 6 ms for 21 devices before a burst of pods, up to 2.2 s for 72
// during it). Its zero value is empty. One goroutine only.
type PodDevCache struct {
	devs map[int]cachedPodDev
	// Seq numbers the peer reads, taken before each read begins, so a
	// read numbered after a moment began after it (the agent's CNI ADDs
	// count on that); nil: the cache's own.
	Seq *atomic.Uint64
	own atomic.Uint64
	// PerFamily reads a peer's addresses one family at a time: on kernels
	// where those dumps need no RTNL (6.12 and later), unlike one dump of
	// every family.
	PerFamily bool
}

type cachedPodDev struct {
	PodDevice
	nsid, peer int
	addrs      []netip.Addr // the peer's, link-local left out
	seq        uint64       // the read's number
}

// ErrPodDeviceGone is a pod device, or its peer's namespace, that no
// longer exists.
var ErrPodDeviceGone = errors.New("the pod device is gone")

// next numbers a read.
func (c *PodDevCache) next() uint64 {
	if c.Seq != nil {
		return c.Seq.Add(1)
	}
	return c.own.Add(1)
}

// Holds reports whether the cache has device ifindex's peer holding ip.
func (c *PodDevCache) Holds(ifindex int, ip netip.Addr) bool {
	d, ok := c.devs[ifindex]
	return ok && slices.Contains(d.addrs, ip)
}

// Device is device ifindex as the cache has it.
func (c *PodDevCache) Device(ifindex int) (PodDevice, bool) {
	d, ok := c.devs[ifindex]
	return d.PodDevice, ok
}

// SeqOf is the number of the read the cache has device ifindex from, 0
// when it has none.
func (c *PodDevCache) SeqOf(ifindex int) uint64 {
	return c.devs[ifindex].seq
}

// LinkFacts are what a link event tells of a pod device: enough to read
// its peer without reading the device.
type LinkFacts struct {
	Name, Kind string
	NsID, Peer int
}

// factsOf are a link's facts.
func factsOf(l netlink.Link) LinkFacts {
	a := l.Attrs()
	return LinkFacts{Name: a.Name, Kind: l.Type(), NsID: a.NetNsID, Peer: a.ParentIndex}
}

// read reads device ifindex's peer, as f has it: its addresses
// (link-local left out) and, unless mac is given, its MAC.
func (c *PodDevCache) read(ifindex int, f LinkFacts, mac [6]byte) (cachedPodDev, error) {
	d := cachedPodDev{PodDevice: PodDevice{Ifindex: ifindex, Name: f.Name, Kind: f.Kind}, nsid: f.NsID,
		peer: f.Peer, seq: c.next()}
	families := []int{unix.AF_UNSPEC}
	if c.PerFamily {
		families = []int{unix.AF_INET, unix.AF_INET6}
	}
	for _, family := range families {
		addrs, err := addrsInNetns(f.NsID, f.Peer, family)
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENODEV) {
			return d, ErrPodDeviceGone // the namespace or the peer went
		}
		if err != nil {
			return d, fmt.Errorf("addresses of %s's peer: %w", f.Name, err)
		}
		for _, ip := range addrs[f.Peer] {
			if !ip.IsLinkLocalUnicast() {
				d.addrs = append(d.addrs, ip)
			}
		}
	}
	if mac != ([6]byte{}) {
		d.MAC = mac
	} else if m, err := peerMAC(f.NsID, f.Peer); err == nil {
		d.MAC = m
	}
	return d, nil
}

// ReadOne reads pod device ifindex and its peer, and keeps them: the
// device from facts, a link event's, when given (whole), else one link
// read; not a dump of every device. mac, when not zero, is the peer's
// (the pod's CNI ADD gave it), not read. It returns the device, the peer's
// addresses and the read's number; ErrPodDeviceGone when the device or its
// peer's namespace no longer exists, or the device isn't a pod's.
func (c *PodDevCache) ReadOne(h *netlink.Handle, ifindex int, facts *LinkFacts, mac [6]byte) (PodDevice, []netip.Addr, uint64, error) {
	var f LinkFacts
	if facts != nil && facts.Name != "" && facts.NsID >= 0 && facts.Peer > 0 && (facts.Kind == "veth" || facts.Kind == "netkit") {
		f = *facts
	} else {
		l, err := h.LinkByIndex(ifindex)
		if err != nil {
			var nf netlink.LinkNotFoundError
			if errors.As(err, &nf) || errors.Is(err, syscall.ENODEV) {
				return PodDevice{}, nil, 0, ErrPodDeviceGone
			}
			return PodDevice{}, nil, 0, err
		}
		if a := l.Attrs(); a.NetNsID < 0 || (l.Type() != "veth" && l.Type() != "netkit") {
			return PodDevice{}, nil, 0, ErrPodDeviceGone
		}
		f = factsOf(l)
	}
	d, err := c.read(ifindex, f, mac)
	if err != nil {
		return PodDevice{}, nil, 0, err
	}
	if c.devs == nil {
		c.devs = map[int]cachedPodDev{}
	}
	c.devs[ifindex] = d
	return d.PodDevice, slices.Clone(d.addrs), d.seq, nil
}

// PodDevRead says which devices' peers a Refresh reads; one it doesn't
// read keeps what the cache has, if it has the device unchanged.
type PodDevRead struct {
	// Full reads every device.
	Full bool
	// Named are the devices CNI ADDs named for these pod addresses (user
	// decision 2026-11-22): each is read until it has one of them, and a
	// new device no ADD named is left for a Search, so a burst of new pods
	// costs one read each, not one per device without its address yet on
	// every apply.
	Named map[int][]netip.Addr
	// Search also reads a device that is new, changed (name, kind,
	// namespace or peer), or without an address yet (a CNI moves the
	// device before it gives the address): for pods no ADD named.
	Search bool
	// Again are devices to read whatever the cache has.
	Again map[int]bool
}

// Refresh lists the pod devices, by address, from one link dump, as
// PodDevices does, reading the peers r says. A device gone is dropped. It
// reports how many peers it read; on an error the cache is as it was.
func (c *PodDevCache) Refresh(h *netlink.Handle, r PodDevRead) (map[netip.Addr]PodDevice, int, error) {
	links, err := Dump(h.LinkList)
	if err != nil {
		return nil, 0, err
	}
	next, read := map[int]cachedPodDev{}, 0
	for _, l := range links {
		a := l.Attrs()
		if a.NetNsID < 0 || (l.Type() != "veth" && l.Type() != "netkit") {
			continue
		}
		old, ok := c.devs[a.Index]
		same := ok && old.Name == a.Name && old.Kind == l.Type() && old.nsid == a.NetNsID && old.peer == a.ParentIndex
		named, isNamed := r.Named[a.Index]
		need := r.Full || r.Again[a.Index] ||
			(isNamed && !(same && slices.ContainsFunc(named, func(ip netip.Addr) bool { return slices.Contains(old.addrs, ip) }))) ||
			(r.Search && (!same || len(old.addrs) == 0))
		if !need {
			if same {
				next[a.Index] = old
			}
			continue
		}
		d, err := c.read(a.Index, factsOf(l), [6]byte{})
		if errors.Is(err, ErrPodDeviceGone) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		read++
		next[a.Index] = d
	}
	c.devs = next
	out := map[netip.Addr]PodDevice{}
	for _, d := range next {
		for _, ip := range d.addrs {
			out[ip] = d.PodDevice
		}
	}
	return out, read, nil
}

// peerMAC is the MAC of interface ifindex in the network namespace with id
// nsid, asked for by id (IFLA_TARGET_NETNSID), without entering it.
func peerMAC(nsid, ifindex int) ([6]byte, error) {
	var mac [6]byte
	s, err := nl.Subscribe(unix.NETLINK_ROUTE)
	if err != nil {
		return mac, err
	}
	defer s.Close()
	req := nl.NewNetlinkRequest(unix.RTM_GETLINK, 0)
	msg := nl.NewIfInfomsg(unix.AF_UNSPEC)
	msg.Index = int32(ifindex)
	req.AddData(msg)
	id := make([]byte, 4)
	binary.NativeEndian.PutUint32(id, uint32(nsid))
	req.AddData(nl.NewRtAttr(unix.IFLA_IF_NETNSID, id))
	if err := s.Send(req); err != nil {
		return mac, err
	}
	msgs, _, err := s.Receive()
	if err != nil {
		return mac, err
	}
	for _, m := range msgs {
		if m.Header.Type == unix.NLMSG_ERROR {
			return mac, syscall.Errno(-int32(binary.NativeEndian.Uint32(m.Data[:4])))
		}
		if m.Header.Type != unix.RTM_NEWLINK {
			continue
		}
		attrs, err := nl.ParseRouteAttr(m.Data[unix.SizeofIfInfomsg:])
		if err != nil {
			return mac, err
		}
		for _, at := range attrs {
			if at.Attr.Type == unix.IFLA_ADDRESS && len(at.Value) == 6 {
				copy(mac[:], at.Value)
				return mac, nil
			}
		}
	}
	return mac, fmt.Errorf("interface %d in namespace %d has no MAC", ifindex, nsid)
}

// addrsInNetns dumps the addresses of family (AF_UNSPEC: every family) of
// interface ifindex (0: every interface) in the network namespace with id
// nsid, by interface index. A dump filtered by interface can't be
// interrupted; an unfiltered one that was is an error.
func addrsInNetns(nsid, ifindex, family int) (map[int][]netip.Addr, error) {
	s, err := nl.Subscribe(unix.NETLINK_ROUTE)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	// The kernel reads IFA_TARGET_NETNSID from a dump request only under
	// strict checking.
	if err := unix.SetsockoptInt(s.GetFd(), unix.SOL_NETLINK, unix.NETLINK_GET_STRICT_CHK, 1); err != nil {
		return nil, err
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETADDR, unix.NLM_F_DUMP)
	msg := nl.NewIfAddrmsg(family)
	msg.Index = uint32(ifindex)
	req.AddData(msg)
	id := make([]byte, 4)
	binary.NativeEndian.PutUint32(id, uint32(nsid))
	req.AddData(nl.NewRtAttr(unix.IFA_TARGET_NETNSID, id))
	if err := s.Send(req); err != nil {
		return nil, err
	}
	out := map[int][]netip.Addr{}
	for {
		msgs, _, err := s.Receive()
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			if m.Header.Flags&unix.NLM_F_DUMP_INTR != 0 {
				return nil, netlink.ErrDumpInterrupted
			}
			switch m.Header.Type {
			case unix.NLMSG_DONE:
				return out, nil
			case unix.NLMSG_ERROR:
				if errno := -int32(binary.NativeEndian.Uint32(m.Data[:4])); errno != 0 {
					return nil, syscall.Errno(errno)
				}
				return out, nil
			case unix.RTM_NEWADDR:
			default:
				continue
			}
			ifa := nl.DeserializeIfAddrmsg(m.Data)
			attrs, err := nl.ParseRouteAttr(m.Data[unix.SizeofIfAddrmsg:])
			if err != nil {
				return nil, err
			}
			for _, at := range attrs {
				if at.Attr.Type != unix.IFA_ADDRESS {
					continue
				}
				if ip, ok := netip.AddrFromSlice(at.Value); ok {
					out[int(ifa.Index)] = append(out[int(ifa.Index)], ip.Unmap())
				}
			}
		}
	}
}

// PinnedPodDevs reads the pod devices from the map pinned in pinDir, as an
// earlier agent left it; none when there is no such map.
func PinnedPodDevs(pinDir string) (map[int]PodDev, error) {
	m, err := ebpf.LoadPinnedMap(filepath.Join(pinDir, "pod_devs"), &ebpf.LoadPinOptions{ReadOnly: true})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer m.Close()
	o := &Objects{}
	o.PodDevs = m
	return o.RecoverPodDevs()
}

// ClusterNetworks reads the cluster-network maps back, sorted.
func (o *Objects) ClusterNetworks() ([]netip.Prefix, error) {
	var out []netip.Prefix
	var k4 egressLpm4
	var k6 egressLpm6
	var v uint8
	it := o.Cluster4.Iterate()
	for it.Next(&k4, &v) {
		out = append(out, netip.PrefixFrom(unwords([4]uint32{k4.Addr}, false), int(k4.Prefixlen)))
	}
	if err := it.Err(); err != nil {
		return nil, err
	}
	it = o.Cluster6.Iterate()
	for it.Next(&k6, &v) {
		out = append(out, netip.PrefixFrom(unwords(k6.Addr, true), int(k6.Prefixlen)))
	}
	slices.SortFunc(out, func(x, y netip.Prefix) int {
		if c := x.Addr().Compare(y.Addr()); c != 0 {
			return c
		}
		return x.Bits() - y.Bits()
	})
	return out, it.Err()
}
