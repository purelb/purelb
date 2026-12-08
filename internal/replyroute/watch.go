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
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"purelb.io/internal/logging"
)

// watchRoutes kicks the owner when a default route in main changes (a
// gateway, a metric, a link going down) or a route in one of steering's
// tables goes, until stop closes. A failed subscription is made again,
// with a kick for what it may have missed.
func (o *Owner) watchRoutes(stop <-chan struct{}) {
	for {
		done := make(chan struct{})
		ch := make(chan netlink.RouteUpdate, 64)
		err := netlink.RouteSubscribeWithOptions(ch, done, netlink.RouteSubscribeOptions{
			ErrorCallback: func(err error) {
				logging.Info(o.logger, "op", "replyRouteWatch", "error", err, "msg", "route watch failed; resubscribing")
			}})
		if err != nil {
			logging.Info(o.logger, "op", "replyRouteWatch", "error", err, "msg", "cannot watch the routes; retrying")
		} else {
			o.poke()
			o.drain(ch, stop)
		}
		close(done)
		select {
		case <-stop:
			return
		case <-time.After(time.Second):
		}
	}
}

// drain kicks for each relevant update until ch closes or stop does.
func (o *Owner) drain(ch <-chan netlink.RouteUpdate, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case u, ok := <-ch:
			if !ok {
				return
			}
			r := u.Route
			if (r.Table == unix.RT_TABLE_MAIN && isDefault(r)) || (u.Type == unix.RTM_DELROUTE && OwnTable(r.Table)) {
				logging.Debug(o.logger, "op", "replyRouteWatch", "event", u.Type, "table", r.Table, "link", r.LinkIndex,
					"msg", "a default route changed: syncing reply steering")
				o.poke()
			}
		}
	}
}
