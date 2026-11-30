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
	"errors"

	"github.com/vishvananda/netlink"
)

// dumpAttempts bounds Dump. The kernel interrupts a dump when what it lists
// changes underneath it (pod veths come and go during a burst of new
// pods), which says nothing about the node: the dump is run again.
const dumpAttempts = 5

// Dump runs f until its netlink dump isn't interrupted, dumpAttempts at
// most.
func Dump[T any](f func() (T, error)) (T, error) {
	var v T
	var err error
	for range dumpAttempts {
		if v, err = f(); !errors.Is(err, netlink.ErrDumpInterrupted) {
			return v, err
		}
	}
	return v, err
}
