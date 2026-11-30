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
	"testing"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"

	"purelb.io/internal/egress/datapath"
)

// TestSyncInsertFailed: the metric moves by conntrack's insert_failed only
// while the netfilter pod stage runs, from the first read it makes.
func TestSyncInsertFailed(t *testing.T) {
	kernel := uint64(40)
	old := readInsertFailed
	readInsertFailed = func() (uint64, error) { return kernel, nil }
	t.Cleanup(func() { readInsertFailed = old })
	a := &Agent{logger: log.NewNopLogger(), node: "n"}
	st := &dpState{}
	base := testutil.ToFloat64(ctInsertFailed)

	a.syncInsertFailed(st) // no pod stage: nothing read
	assert.False(t, st.ctInsertRead)
	st.table = &datapath.Table{Pods: &datapath.PodStage{}}
	a.syncInsertFailed(st) // the first read only takes the count
	assert.Equal(t, base, testutil.ToFloat64(ctInsertFailed))
	kernel = 45
	a.syncInsertFailed(st)
	assert.Equal(t, base+5, testutil.ToFloat64(ctInsertFailed))

	st.table = &datapath.Table{} // the stage went: failures meanwhile aren't egress's
	a.syncInsertFailed(st)
	kernel = 100
	st.table = &datapath.Table{Pods: &datapath.PodStage{}}
	a.syncInsertFailed(st)
	kernel = 101
	a.syncInsertFailed(st)
	assert.Equal(t, base+6, testutil.ToFloat64(ctInsertFailed))
}
