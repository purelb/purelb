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
	"net/netip"

	"github.com/google/nftables"
	"github.com/google/nftables/expr"
)

// sourceElems are the by-source elements a stage's addresses make: each
// address whose pod-set the stage has, to that pod-set's id.
func sourceElems(addrs map[netip.Addr]uint8, podSets map[uint8][]string) map[netip.Addr]uint8 {
	out := map[netip.Addr]uint8{}
	for addr, id := range addrs {
		if _, ok := podSets[id]; ok {
			out[addr] = id
		}
	}
	return out
}

// sourceElem is addr's element in a by-source verdict map: on to its
// pod-set's chain.
func sourceElem(addr netip.Addr, id uint8) nftables.SetElement {
	return nftables.SetElement{Key: addr.AsSlice(),
		VerdictData: &expr.Verdict{Kind: expr.VerdictGoto, Chain: fmt.Sprintf("ps_%d", id)}}
}

// SyncPodElements changes the pods' by-source elements of the egress table
// from those of stage old (as written) to those of next, in one
// transaction, and nothing else: on a source-address node every selected
// pod's addresses (pods4/6), otherwise the FailClosed pods' (backstop4/6,
// and the plain backstopped4/6 counted by). The two stages must differ in
// nothing else (the caller compares them). An element whose pod-set
// changed is deleted and added again in the transaction (adding an
// element already there with another verdict fails). It reports whether it
// changed anything.
func SyncPodElements(c *nftables.Conn, old, next PodStage) (bool, error) {
	if old.SourceIP != next.SourceIP {
		return false, fmt.Errorf("the stages classify differently")
	}
	name, plain, from, to := "backstop", "backstopped", old.Backstop, next.Backstop
	if next.SourceIP {
		name, plain, from, to = "pods", "", old.Pods, next.Pods
	}
	was, now := sourceElems(from, old.PodSets), sourceElems(to, next.PodSets)
	tbl := &nftables.Table{Family: nftables.TableFamilyINet, Name: NftTable}
	type change struct{ del, add, delKey, addKey []nftables.SetElement }
	changes := map[string]*change{}
	at := func(addr netip.Addr) *change {
		f := familyOf(addr)
		if changes[f.n] == nil {
			changes[f.n] = &change{}
		}
		return changes[f.n]
	}
	for addr, id := range was {
		if nid, ok := now[addr]; !ok || nid != id {
			ch := at(addr)
			ch.del = append(ch.del, nftables.SetElement{Key: addr.AsSlice()})
			if !ok {
				ch.delKey = append(ch.delKey, nftables.SetElement{Key: addr.AsSlice()})
			}
		}
	}
	for addr, id := range now {
		if oid, ok := was[addr]; !ok || oid != id {
			ch := at(addr)
			ch.add = append(ch.add, sourceElem(addr, id))
			if !ok {
				ch.addKey = append(ch.addKey, nftables.SetElement{Key: addr.AsSlice()})
			}
		}
	}
	if len(changes) == 0 {
		return false, nil
	}
	for _, f := range nftFamilies {
		ch := changes[f.n]
		if ch == nil {
			continue
		}
		m := &nftables.Set{Table: tbl, Name: name + f.n, IsMap: true, KeyType: addrType(f), DataType: nftables.TypeVerdict}
		k := &nftables.Set{Table: tbl, Name: plain + f.n, KeyType: addrType(f)}
		for _, op := range []struct {
			s     *nftables.Set
			elems []nftables.SetElement
			del   bool
		}{{m, ch.del, true}, {k, ch.delKey, true}, {m, ch.add, false}, {k, ch.addKey, false}} {
			if len(op.elems) == 0 || (op.s == k && plain == "") {
				continue
			}
			var err error
			if op.del {
				err = c.SetDeleteElements(op.s, op.elems)
			} else {
				err = c.SetAddElements(op.s, op.elems)
			}
			if err != nil {
				return false, fmt.Errorf("set %s: %w", op.s.Name, err)
			}
		}
	}
	if err := c.Flush(); err != nil {
		return false, fmt.Errorf("writing the pods' elements: %w", err)
	}
	return true, nil
}
