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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/vishvananda/netlink"
)

// An interrupted dump is run again, up to dumpAttempts; any other result
// is returned as it is.
func TestDump(t *testing.T) {
	calls := 0
	interruptedTwice := func() ([]int, error) {
		calls++
		if calls <= 2 {
			return []int{calls}, netlink.ErrDumpInterrupted
		}
		return []int{1, 2, 3}, nil
	}
	v, err := Dump(interruptedTwice)
	assert.NoError(t, err)
	assert.Equal(t, []int{1, 2, 3}, v)
	assert.Equal(t, 3, calls)

	calls = 0
	_, err = Dump(func() ([]int, error) { calls++; return nil, netlink.ErrDumpInterrupted })
	assert.ErrorIs(t, err, netlink.ErrDumpInterrupted, "still interrupted after every attempt")
	assert.Equal(t, dumpAttempts, calls)

	calls = 0
	other := errors.New("no such device")
	_, err = Dump(func() ([]int, error) { calls++; return nil, other })
	assert.ErrorIs(t, err, other)
	assert.Equal(t, 1, calls, "any other error isn't retried")
}
