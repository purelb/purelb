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

	"github.com/go-kit/log"
	"github.com/google/nftables"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/logging"
)

// Cleanup removes steering's kernel state with no agent running: its nft
// table, rules and tables, and src_valid_mark on the interfaces its tables
// routed out of (reset, when not nil, turns it off).
func Cleanup(logger log.Logger, reset func(ifindex int, name string) (bool, error)) error {
	h, err := netlink.NewHandle()
	if err != nil {
		return fmt.Errorf("opening a netlink socket: %w", err)
	}
	defer h.Close()
	c, err := nftables.New()
	if err != nil {
		return fmt.Errorf("opening an nftables connection: %w", err)
	}
	var errs []error
	errs = append(errs, writeTable(c, program{}))
	routes, err := ownedRoutes(h)
	errs = append(errs, err)
	rs, err := ownedRules(h)
	errs = append(errs, err)
	errs = append(errs, deleteRules(h, rs, nil), clearRoutes(h, routes, nil))
	if reset != nil {
		done := map[int]bool{}
		for _, r := range routes {
			if r.Family != unix.AF_INET || done[r.LinkIndex] {
				continue
			}
			done[r.LinkIndex] = true
			if l, err := h.LinkByIndex(r.LinkIndex); err == nil {
				_, err := reset(r.LinkIndex, l.Attrs().Name)
				errs = append(errs, err)
			}
		}
	}
	logging.Info(logger, "op", "replyRouteCleanup", "rules", len(rs), "routes", len(routes), "msg", "reply steering removed")
	return errors.Join(errs...)
}
