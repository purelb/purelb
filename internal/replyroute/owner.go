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

package replyroute

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-kit/log"
	"github.com/google/nftables"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// Deps are what steering needs from outside the core packages, which may
// not depend on egress: the binary fills them in. A nil one is skipped.
type Deps struct {
	// MarkUses reads the node's other netfilter rules once and returns,
	// for a mark byte, the ones that use it where steering marks or
	// routes.
	MarkUses func() (func(shift uint8) []string, error)
	// EnsureSrcValidMark and ResetSrcValidMark turn IPv4 src_valid_mark
	// on and off on an interface, reporting whether they changed it.
	EnsureSrcValidMark func(ifindex int, name string) (bool, error)
	ResetSrcValidMark  func(ifindex int, name string) (bool, error)
	// EgressPool reports whether egress uses ifindex as a pool interface
	// (its src_valid_mark is egress's then).
	EgressPool func(ifindex int) bool
	// Changed is called when an interface's Status changes: the Services
	// sync again, so their events say so.
	Changed func()
}

// byteState is the mark byte egress uses, when it is active.
type byteState struct {
	shift  uint8
	active bool
}

// Owner owns steering's kernel state. Every write is on its goroutine
// (Run); the others hand it what they want through atomics and a kick.
//
// Concurrency, without locks (see CLAUDE.md):
//   - want is written by the service-sync goroutine (Want), egressByte by
//     egress's datapath goroutine (MarkByte), markField by the config
//     delivery (SetMarkField); Run reads them.
//   - held and status are written by Run, read by egress (Holds) and the
//     service-sync goroutine (Status).
//   - Everything below kick is Run's alone.
type Owner struct {
	logger     log.Logger
	deps       Deps
	want       atomic.Pointer[map[netip.Addr]VIP]
	egressByte atomic.Pointer[byteState]
	markField  atomic.Pointer[string]
	held       atomic.Pointer[map[int]bool]
	status     atomic.Pointer[map[Key]Status]
	kick       chan struct{}
	quit       chan struct{}
	done       chan struct{}

	nl      *netlink.Handle
	nft     *nftables.Conn
	numbers map[int]int // ifindex: n
	shift   uint8
	written *string // the nft program last written, nil before the first
	svm     map[int]string
}

// resync is how often the owner syncs with nothing kicking it: it
// restores what something else removed.
const resync = time.Minute

// retryAfter is how soon a sync that failed runs again.
const retryAfter = 5 * time.Second

// New returns an owner; Run starts it.
func New(logger log.Logger, deps Deps) *Owner {
	return &Owner{logger: logger, deps: deps, kick: make(chan struct{}, 1), quit: make(chan struct{}),
		done: make(chan struct{}), numbers: map[int]int{}, svm: map[int]string{}}
}

func (o *Owner) poke() {
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

// Want hands the owner the node's local VIPs and their interfaces (the
// caller's map isn't kept).
func (o *Owner) Want(vips map[netip.Addr]VIP) {
	m := maps.Clone(vips)
	o.want.Store(&m)
	o.poke()
}

// MarkByte is egress's mark byte: active while egress's datapath uses it.
func (o *Owner) MarkByte(shift uint8, active bool) {
	next := byteState{shift: shift, active: active}
	if cur := o.egressByte.Load(); cur != nil && *cur == next {
		return
	}
	o.egressByte.Store(&next)
	o.poke()
}

// SetMarkField is the LBNodeAgent's egress markField, the byte steering
// uses while egress isn't active ("" chooses one).
func (o *Owner) SetMarkField(field string) {
	if cur := o.markField.Load(); cur != nil && *cur == field {
		return
	}
	o.markField.Store(&field)
	o.poke()
}

// Holds reports whether steering uses ifindex.
func (o *Owner) Holds(ifindex int) bool {
	h := o.held.Load()
	return h != nil && (*h)[ifindex]
}

// Status is what the last sync found for an interface's VIPs in a
// family; false before a sync has seen them.
func (o *Owner) Status(ifindex int, v6 bool) (Status, bool) {
	s := o.status.Load()
	if s == nil {
		return Status{}, false
	}
	st, ok := (*s)[Key{Ifindex: ifindex, V6: v6}]
	return st, ok
}

// Run syncs on every kick, route change and resync until Close, then
// removes what it wrote.
func (o *Owner) Run() {
	defer close(o.done)
	stop := make(chan struct{})
	defer close(stop)
	go o.watchRoutes(stop)
	tick := time.NewTicker(resync)
	defer tick.Stop()
	var retry <-chan time.Time
	for {
		if err := o.sync(o.wanted()); err != nil {
			retry = time.After(retryAfter)
		} else {
			retry = nil
		}
		select {
		case <-o.quit:
			if err := o.sync(nil); err != nil {
				logging.Info(o.logger, "op", "replyRoute", "error", err, "msg", "removing reply steering at shutdown")
			}
			if o.nl != nil {
				o.nl.Close()
			}
			return
		case <-o.kick:
		case <-tick.C:
		case <-retry:
		}
	}
}

// Close stops Run, waiting up to timeout for it to remove what it wrote.
func (o *Owner) Close(timeout time.Duration) {
	close(o.quit)
	select {
	case <-o.done:
	case <-time.After(timeout):
		logging.Info(o.logger, "op", "replyRoute", "msg", "reply steering didn't stop in time")
	}
}

func (o *Owner) wanted() map[netip.Addr]VIP {
	if w := o.want.Load(); w != nil {
		return *w
	}
	return nil
}

// sync brings the kernel in line with want: the additions first (tables,
// src_valid_mark, rules, then the marks that use them), the removals
// after (marks, rules, tables, src_valid_mark), so a marked packet always
// finds its rules and table. A byte move is an addition and a removal.
func (o *Owner) sync(want map[netip.Addr]VIP) error {
	if o.nl == nil {
		h, err := netlink.NewHandle()
		if err != nil {
			return fmt.Errorf("opening a netlink socket: %w", err)
		}
		o.nl = h
	}
	main := map[bool][]netlink.Route{}
	for _, v6 := range []bool{false, true} {
		fam := unix.AF_INET
		if v6 {
			fam = unix.AF_INET6
		}
		rs, err := o.nl.RouteListFiltered(fam, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
		if err != nil && !errors.Is(err, netlink.ErrDumpInterrupted) {
			return o.failed(want, fmt.Errorf("listing the main table: %w", err))
		}
		main[v6] = rs
	}
	status, gws := plan(want, main[false], main[true])

	// The byte, only once something is to be steered.
	shift := o.shift
	if len(gws) > 0 {
		var conflicts []string
		shift, conflicts = o.chooseByte()
		if len(conflicts) > 0 {
			logging.Info(o.logger, "op", "replyRoute", "markByte", fmt.Sprintf("%#08x", uint32(0xff)<<shift),
				"conflicts", fmt.Sprint(conflicts), "msg", "other rules use the mark byte: VIP replies aren't steered")
			for k := range gws {
				s := status[k]
				s.Reason, s.Via = ReasonMarkConflict, ""
				status[k] = s
			}
			gws = map[Key]netlink.Route{}
		}
	}
	if shift != o.shift && len(gws) > 0 {
		logging.Info(o.logger, "op", "replyRoute", "from", fmt.Sprintf("%#08x", uint32(0xff)<<o.shift),
			"to", fmt.Sprintf("%#08x", uint32(0xff)<<shift), "msg", "reply steering moved to another mark byte")
	}
	var steered []int
	for k := range gws {
		steered = append(steered, k.Ifindex)
	}
	numbers := number(o.numbers, steered)

	p := program{shift: shift, vips: map[int]map[bool][]netip.Addr{}}
	if eb := o.egressByte.Load(); eb == nil || !eb.active {
		p.clear = true
	}
	tables := map[int]map[bool]netlink.Route{}
	var wantRules []rule
	held := map[int]bool{}
	for k, gw := range gws {
		n, ok := numbers[k.Ifindex]
		if !ok {
			s := status[k]
			s.Reason, s.Via = ReasonWriteError, ""
			status[k] = s
			logging.Info(o.logger, "op", "replyRoute", "interface", s.Ifname,
				"msg", fmt.Sprintf("more than %d interfaces to steer: this one's VIPs aren't steered", MaxInterfaces))
			continue
		}
		if tables[TableBase+n] == nil {
			tables[TableBase+n] = map[bool]netlink.Route{}
		}
		tables[TableBase+n][k.V6] = tableRoute(gw, k.V6, TableBase+n)
		wantRules = append(wantRules, rules(n, k.V6, shift)...)
		held[k.Ifindex] = true
		if p.vips[n] == nil {
			p.vips[n] = map[bool][]netip.Addr{}
		}
	}
	for addr, v := range want {
		k := Key{Ifindex: v.Ifindex, V6: !addr.Is4()}
		if n, ok := numbers[v.Ifindex]; ok && status[k].Steered() {
			p.vips[n][k.V6] = append(p.vips[n][k.V6], addr)
		}
	}
	for _, fams := range p.vips {
		for v6 := range fams {
			slices.SortFunc(fams[v6], func(a, b netip.Addr) int { return a.Compare(b) })
		}
	}

	// Additions.
	haveRoutes, err := ownedRoutes(o.nl)
	if err != nil {
		return o.failed(want, err)
	}
	if o.written == nil {
		// The first sync: what a crashed agent steered had its
		// src_valid_mark set by steering.
		for _, r := range haveRoutes {
			if l, err := o.nl.LinkByIndex(r.LinkIndex); err == nil && r.Family == unix.AF_INET {
				o.svm[r.LinkIndex] = l.Attrs().Name
			}
		}
	}
	haveRules, err := ownedRules(o.nl)
	if err != nil {
		return o.failed(want, err)
	}
	var errs []error
	errs = append(errs, writeRoutes(o.nl, haveRoutes, tables))
	for k := range gws {
		if !k.V6 && held[k.Ifindex] && o.deps.EnsureSrcValidMark != nil {
			name := status[k].Ifname
			if set, err := o.deps.EnsureSrcValidMark(k.Ifindex, name); err != nil {
				errs = append(errs, err)
			} else if set {
				logging.Info(o.logger, "op", "replyRoute", "interface", name, "msg", "set src_valid_mark: reverse-path checks use the steering mark")
			}
			o.svm[k.Ifindex] = name
		}
	}
	errs = append(errs, addRules(o.nl, haveRules, wantRules))
	if err := errors.Join(errs...); err != nil {
		// Marks without their routes would misroute: the table keeps what
		// it had until a sync gets this far.
		return o.failed(want, err)
	}
	if o.nft == nil {
		c, err := nftables.New()
		if err != nil {
			return o.failed(want, fmt.Errorf("opening an nftables connection: %w", err))
		}
		o.nft = c
	}
	key := p.key()
	if o.written != nil && *o.written == key && !p.empty() {
		// Another program may have deleted them (nft flush ruleset): they
		// are written again.
		if err := tablesGone(o.nft); err != nil {
			logging.Info(o.logger, "op", "replyRoute", "error", err, "msg", "nftables tables gone: writing them again")
			o.written = nil
		}
	}
	if o.written == nil || *o.written != key {
		if err := writeTable(o.nft, p); err != nil {
			o.nft = nil
			return o.failed(want, fmt.Errorf("writing nftables tables %s: %w", NftTable, err))
		}
		o.written = &key
		logging.Debug(o.logger, "op", "replyRoute", "program", key, "msg", "nftables table written")
	}

	// Removals.
	errs = append(errs, deleteRules(o.nl, haveRules, wantRules), clearRoutes(o.nl, haveRoutes, tables))
	for ifindex, name := range o.svm {
		if held[ifindex] {
			continue
		}
		if o.deps.EgressPool == nil || !o.deps.EgressPool(ifindex) {
			if o.deps.ResetSrcValidMark != nil {
				if reset, err := o.deps.ResetSrcValidMark(ifindex, name); err != nil {
					errs = append(errs, err)
					continue
				} else if reset {
					logging.Info(o.logger, "op", "replyRoute", "interface", name, "msg", "reset src_valid_mark: no VIP on it is steered")
				}
			}
		}
		delete(o.svm, ifindex)
	}
	o.numbers, o.shift = numbers, shift
	o.publish(status, held)
	if err := errors.Join(errs...); err != nil {
		logging.Info(o.logger, "op", "replyRoute", "error", err, "msg", "removing reply steering that is no longer used; retrying")
		return err
	}
	return nil
}

// failed publishes want's steered VIPs as write errors and returns err.
func (o *Owner) failed(want map[netip.Addr]VIP, err error) error {
	logging.Info(o.logger, "op", "replyRoute", "error", err, "msg", "writing reply steering; retrying")
	status := map[Key]Status{}
	if cur := o.status.Load(); cur != nil {
		status = maps.Clone(*cur)
	}
	for addr, v := range want {
		k := Key{Ifindex: v.Ifindex, V6: !addr.Is4()}
		if s, ok := status[k]; ok && s.Steered() {
			s.Reason, s.Via = ReasonWriteError, ""
			status[k] = s
		}
	}
	held := map[int]bool{}
	if h := o.held.Load(); h != nil {
		held = *h
	}
	o.publish(status, held)
	return err
}

// chooseByte is the mark byte steering uses and the rules conflicting
// with it: egress's while egress is active; else the markField, else the
// byte in use while it's free, else the first free one (0x000000ff,
// 0x00ff0000, 0xff000000, 0x0000ff00, egress's order).
func (o *Owner) chooseByte() (uint8, []string) {
	eb := o.egressByte.Load()
	check := func(uint8) []string { return nil }
	if o.deps.MarkUses != nil {
		c, err := o.deps.MarkUses()
		if err != nil {
			logging.Info(o.logger, "op", "replyRoute", "error", err, "msg", "reading the netfilter rules' marks; keeping the mark byte")
		} else {
			check = c
		}
	}
	if eb != nil && eb.active {
		return eb.shift, check(eb.shift)
	}
	if f := o.markField.Load(); f != nil && *f != "" {
		s := fieldShift(*f)
		return s, check(s)
	}
	if c := check(o.shift); len(c) == 0 {
		return o.shift, nil
	}
	for _, s := range []uint8{0, 16, 24, 8} {
		if len(check(s)) == 0 {
			return s, nil
		}
	}
	return o.shift, check(o.shift)
}

// fieldShift is a markField's byte.
func fieldShift(field string) uint8 {
	switch field {
	case "0x0000ff00":
		return 8
	case "0x00ff0000":
		return 16
	case "0xff000000":
		return 24
	}
	return 0
}

// publish stores what the sync found, logging each interface's change and
// telling the Services when any changed.
func (o *Owner) publish(status map[Key]Status, held map[int]bool) {
	prev := map[Key]Status{}
	if p := o.status.Load(); p != nil {
		prev = *p
	}
	changed := false
	for k, s := range status {
		if p, ok := prev[k]; ok && p.Default == s.Default && p.Via == s.Via && p.Reason == s.Reason {
			continue
		}
		changed = true
		fam := family(k.V6)
		switch {
		case s.Default:
			logging.Debug(o.logger, "op", "replyRoute", "interface", s.Ifname, "family", fam, "msg", "VIPs on the default-route interface: nothing to steer")
		case s.Reason == "":
			logging.Info(o.logger, "op", "replyRoute", "interface", s.Ifname, "family", fam, "via", s.Via,
				"msg", "steering VIP traffic through its own interface")
		default:
			logging.Info(o.logger, "op", "replyRoute", "interface", s.Ifname, "family", fam, "reason", s.Reason,
				"msg", "VIPs on this interface aren't steered: their replies follow the main table")
		}
	}
	for k, p := range prev {
		if _, ok := status[k]; !ok {
			changed = true
			if p.Steered() {
				logging.Info(o.logger, "op", "replyRoute", "interface", p.Ifname, "family", family(k.V6), "msg", "no longer steering: no VIP on it")
			}
		}
	}
	o.status.Store(&status)
	o.held.Store(&held)
	// Set what is, then delete only what no longer is: a Reset first left a
	// moment in which a scrape saw no series at all.
	want := map[[3]string]float64{}
	for k, s := range status {
		if s.Reason != "" {
			want[[3]string{strings.ToLower(family(k.V6)), s.Ifname, s.Reason}] += float64(s.VIPs)
		}
	}
	for l, n := range want {
		unsteered.WithLabelValues(l[0], l[1], l[2]).Set(n)
	}
	for k, p := range prev {
		if l := [3]string{strings.ToLower(family(k.V6)), p.Ifname, p.Reason}; p.Reason != "" && want[l] == 0 {
			unsteered.DeleteLabelValues(l[0], l[1], l[2])
		}
	}
	if changed && o.deps.Changed != nil {
		o.deps.Changed()
	}
}

func family(v6 bool) string {
	if v6 {
		return "IPv6"
	}
	return "IPv4"
}

// unsteered counts the VIPs on a non-default interface whose traffic isn't
// steered, by why.
var unsteered = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: purelbv2.MetricsNamespace,
	Subsystem: "lbnodeagent",
	Name:      "reply_unsteered",
	Help:      "VIPs on an interface other than the default route's whose replies aren't steered back out of it, by family (ipv4, ipv6) and reason (no_gateway, mark_conflict, write_error).",
}, []string{"family", "interface", "reason"})

func init() {
	prometheus.MustRegister(unsteered)
}
