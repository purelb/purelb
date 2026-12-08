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
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// program is the nft table's content: each steered interface's VIPs by
// number and family, the mark byte, and whether stray steering values are
// cleared (egress isn't using the byte).
type program struct {
	shift uint8
	clear bool
	vips  map[int]map[bool][]netip.Addr // number: v6: addresses
}

// empty reports whether p steers nothing.
func (p program) empty() bool {
	return len(p.vips) == 0
}

// key is p as a comparable string: the table is written only when it
// changes.
func (p program) key() string {
	if p.empty() {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d %t", p.shift, p.clear)
	for _, n := range sortedKeys(p.vips) {
		for _, v6 := range []bool{false, true} {
			fmt.Fprintf(&b, " %d/%t:", n, v6)
			for _, a := range p.vips[n][v6] {
				b.WriteString(a.String() + ",")
			}
		}
	}
	return b.String()
}

func sortedKeys[V any](m map[int]V) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ne32 is v as nft compares a 32-bit mark: in host order.
func ne32(v uint32) []byte {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, v)
	return b
}

func value(n int) uint32 {
	return uint32(ValueBase + n)
}

// nftFamilies are steering's tables, one per family, both named NftTable:
// in an ip or ip6 table ct original daddr loads the family's address, as
// long as the sets' keys. (In an inet table it loads 16 bytes for both
// families; the kernel compares the key's length, but the nft tool can't
// read such a rule back, and its listings fail.)
var nftFamilies = []struct {
	family nftables.TableFamily
	v6     bool
}{{nftables.TableFamilyIPv4, false}, {nftables.TableFamilyIPv6, true}}

// writeTable makes steering's nft tables p in one transaction, deleting
// them when p is empty. The chains are kept when a table exists, so a
// packet passing during the write is marked once.
//
//	pre  prerouting -85, after egress's classify (-90)
//	out  output -150, a route chain: a changed mark routes again
//
// Each chain clears a stray steering value (when egress isn't using the
// byte), then marks every packet of a connection whose original
// destination is one of interface n's VIPs with ValueBase+n, one rule per
// VIP.
func writeTable(c *nftables.Conn, p program) error {
	type found struct {
		exists bool
		sets   []*nftables.Set
	}
	have := make([]found, len(nftFamilies))
	for i, f := range nftFamilies {
		tables, err := c.ListTablesOfFamily(f.family)
		if err != nil {
			return fmt.Errorf("listing the nftables tables: %w", err)
		}
		have[i].exists = slices.ContainsFunc(tables, func(t *nftables.Table) bool { return t.Name == NftTable })
		if have[i].exists && !p.empty() {
			if have[i].sets, err = c.GetSets(&nftables.Table{Family: f.family, Name: NftTable}); err != nil {
				return fmt.Errorf("reading the table's sets: %w", err)
			}
		}
	}
	queued := false
	for i, f := range nftFamilies {
		tbl := &nftables.Table{Family: f.family, Name: NftTable}
		switch {
		case p.empty() && have[i].exists:
			c.DelTable(tbl)
			queued = true
		case !p.empty():
			if err := addTable(c, tbl, have[i].exists, have[i].sets, p, f.v6); err != nil {
				return err
			}
			queued = true
		}
	}
	if !queued {
		return nil
	}
	return c.Flush()
}

// addTable queues one family's table of p, replacing what it had.
func addTable(c *nftables.Conn, tbl *nftables.Table, exists bool, sets []*nftables.Set, p program, v6 bool) error {
	if exists {
		c.FlushTable(tbl)
		for _, s := range sets {
			if !s.Anonymous {
				s.Table = tbl
				c.DelSet(s)
			}
		}
	} else {
		c.AddTable(tbl)
	}
	accept := nftables.ChainPolicyAccept
	pre := c.AddChain(&nftables.Chain{Name: "pre", Table: tbl, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRef(-85), Policy: &accept})
	out := c.AddChain(&nftables.Chain{Name: "out", Table: tbl, Type: nftables.ChainTypeRoute,
		Hooknum: nftables.ChainHookOutput, Priority: nftables.ChainPriorityMangle, Policy: &accept})
	mask := uint32(0xff) << p.shift
	set := func(n int) []expr.Any {
		return []expr.Any{
			&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: ne32(^mask), Xor: ne32(value(n) << p.shift)},
			&expr.Meta{Key: expr.MetaKeyMARK, SourceRegister: true, Register: 1},
		}
	}
	var strays *nftables.Set
	if p.clear {
		strays = &nftables.Set{Name: "strays", Table: tbl, KeyType: nftables.TypeMark}
		var elems []nftables.SetElement
		for n := range MaxInterfaces {
			elems = append(elems, nftables.SetElement{Key: ne32(value(n) << p.shift)})
		}
		if err := c.AddSet(strays, elems); err != nil {
			return fmt.Errorf("adding the stray values: %w", err)
		}
	}
	for _, ch := range []*nftables.Chain{pre, out} {
		if strays != nil {
			c.AddRule(&nftables.Rule{Table: tbl, Chain: ch, Exprs: slices.Concat([]expr.Any{
				&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: ne32(mask), Xor: ne32(0)},
				&expr.Lookup{SourceRegister: 1, SetName: strays.Name, SetID: strays.ID},
				&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
				&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: ne32(^mask), Xor: ne32(0)},
				&expr.Meta{Key: expr.MetaKeyMARK, SourceRegister: true, Register: 1},
			})})
		}
		// One rule per VIP: ct original daddr, the family's address. A set
		// lookup needs nft's typed key (ct original ip daddr), which the
		// nftables library can't write; nft can't read this key back in a
		// lookup, only in a comparison.
		for _, n := range sortedKeys(p.vips) {
			for _, a := range p.vips[n][v6] {
				c.AddRule(&nftables.Rule{Table: tbl, Chain: ch, Exprs: slices.Concat([]expr.Any{
					&expr.Ct{Register: 1, Key: expr.CtKeyDST, Direction: 0},
					&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: a.AsSlice()},
				}, set(n))})
			}
		}
	}
	return nil
}

// tablesGone is why one of steering's tables isn't there (another program
// deleted it: nft flush ruleset), nil when both are.
func tablesGone(c *nftables.Conn) error {
	for _, f := range nftFamilies {
		if _, err := c.ListTableOfFamily(NftTable, f.family); err != nil {
			return err
		}
	}
	return nil
}

// rule is one of steering's routing rules.
type rule struct {
	v6         bool
	pref       int
	mark, mask uint32
	table      int
}

func (r rule) netlink() *netlink.Rule {
	n := netlink.NewRule()
	n.Family = unix.AF_INET
	if r.v6 {
		n.Family = unix.AF_INET6
	}
	n.Priority, n.Mark, n.Table = r.pref, r.mark, r.table
	m := r.mask
	n.Mask = &m
	if r.pref == PrefMain {
		n.SuppressPrefixlen = 0
	}
	return n
}

// rules are the three rules of interface n in a family at the byte shift.
func rules(n int, v6 bool, shift uint8) []rule {
	mark, mask := value(n)<<shift, uint32(0xff)<<shift
	return []rule{
		{v6, PrefLocal, mark, mask, unix.RT_TABLE_LOCAL},
		{v6, PrefMain, mark, mask, unix.RT_TABLE_MAIN},
		{v6, PrefTable, mark, mask, TableBase + n},
	}
}

// owned reads r back as one of steering's rules: one of its preferences,
// a byte mask holding one of its values, and the table that preference
// looks up.
func owned(r netlink.Rule, v6 bool) (rule, bool) {
	if r.Mask == nil || r.Priority < PrefLocal || r.Priority > PrefTable {
		return rule{}, false
	}
	shift := -1
	for _, s := range []uint8{0, 8, 16, 24} {
		if *r.Mask == uint32(0xff)<<s {
			shift = int(s)
		}
	}
	if shift < 0 {
		return rule{}, false
	}
	v := r.Mark >> shift
	if r.Mark&^*r.Mask != 0 || v < ValueBase || v >= ValueBase+MaxInterfaces {
		return rule{}, false
	}
	switch {
	case r.Priority == PrefLocal && r.Table == unix.RT_TABLE_LOCAL,
		r.Priority == PrefMain && r.Table == unix.RT_TABLE_MAIN && r.SuppressPrefixlen == 0,
		r.Priority == PrefTable && OwnTable(r.Table):
		return rule{v6, r.Priority, r.Mark, *r.Mask, r.Table}, true
	}
	return rule{}, false
}

// ownedRules are steering's rules in the kernel, both families.
func ownedRules(h *netlink.Handle) ([]rule, error) {
	var out []rule
	for _, fam := range []int{unix.AF_INET, unix.AF_INET6} {
		rs, err := h.RuleList(fam)
		if err != nil && !errors.Is(err, netlink.ErrDumpInterrupted) {
			return nil, fmt.Errorf("listing the rules: %w", err)
		}
		for _, r := range rs {
			if o, ok := owned(r, fam == unix.AF_INET6); ok {
				out = append(out, o)
			}
		}
	}
	return out, nil
}

// addRules adds the rules of want the kernel lacks.
func addRules(h *netlink.Handle, have, want []rule) error {
	var errs []error
	for _, r := range want {
		if !slices.Contains(have, r) {
			if err := h.RuleAdd(r.netlink()); err != nil && !errors.Is(err, unix.EEXIST) {
				errs = append(errs, fmt.Errorf("adding rule %d fwmark %#x/%#x lookup %d: %w", r.pref, r.mark, r.mask, r.table, err))
			}
		}
	}
	return errors.Join(errs...)
}

// deleteRules deletes the rules of have want lacks.
func deleteRules(h *netlink.Handle, have, want []rule) error {
	var errs []error
	for _, r := range have {
		if !slices.Contains(want, r) {
			if err := h.RuleDel(r.netlink()); err != nil && !errors.Is(err, unix.ENOENT) {
				errs = append(errs, fmt.Errorf("deleting rule %d fwmark %#x/%#x lookup %d: %w", r.pref, r.mark, r.mask, r.table, err))
			}
		}
	}
	return errors.Join(errs...)
}

// ownedRoutes are the routes in steering's tables, both families.
func ownedRoutes(h *netlink.Handle) ([]netlink.Route, error) {
	var out []netlink.Route
	for _, fam := range []int{unix.AF_INET, unix.AF_INET6} {
		rs, err := h.RouteListFiltered(fam, &netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
		if err != nil && !errors.Is(err, netlink.ErrDumpInterrupted) {
			return nil, fmt.Errorf("listing the routes: %w", err)
		}
		for _, r := range rs {
			if OwnTable(r.Table) {
				r.Family = fam
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// sameRoute reports whether a route in a table is want.
func sameRoute(have, want netlink.Route) bool {
	if have.Table != want.Table || have.Family != want.Family || !have.Gw.Equal(want.Gw) ||
		have.LinkIndex != want.LinkIndex || have.Flags&unix.RTNH_F_ONLINK != want.Flags&unix.RTNH_F_ONLINK ||
		len(have.MultiPath) != len(want.MultiPath) {
		return false
	}
	for i, h := range have.MultiPath {
		w := want.MultiPath[i]
		if h.LinkIndex != w.LinkIndex || !h.Gw.Equal(w.Gw) {
			return false
		}
	}
	return true
}

// writeRoutes makes each table in want hold exactly its route.
func writeRoutes(h *netlink.Handle, have []netlink.Route, want map[int]map[bool]netlink.Route) error {
	var errs []error
	for table, fams := range want {
		for v6, w := range fams {
			ok := false
			for _, r := range have {
				if r.Table == table && (r.Family == unix.AF_INET6) == v6 {
					if sameRoute(r, w) && !ok {
						ok = true
						continue
					}
					if err := h.RouteDel(&r); err != nil && !errors.Is(err, unix.ESRCH) {
						errs = append(errs, fmt.Errorf("deleting a route from table %d: %w", table, err))
					}
				}
			}
			if !ok {
				if err := h.RouteReplace(&w); err != nil {
					errs = append(errs, fmt.Errorf("writing table %d's default route: %w", table, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// clearRoutes deletes the routes in tables want lacks, or in a family it
// lacks.
func clearRoutes(h *netlink.Handle, have []netlink.Route, want map[int]map[bool]netlink.Route) error {
	var errs []error
	for _, r := range have {
		if _, ok := want[r.Table][r.Family == unix.AF_INET6]; ok {
			continue
		}
		if err := h.RouteDel(&r); err != nil && !errors.Is(err, unix.ESRCH) {
			errs = append(errs, fmt.Errorf("deleting a route from table %d: %w", r.Table, err))
		}
	}
	return errors.Join(errs...)
}
