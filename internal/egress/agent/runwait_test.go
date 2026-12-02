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
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// A refresh owed (a route event) while the gone pods' flows wait for their
// once-a-second timer runs as a full apply at once: the waiting flows
// aren't pod work, so no pod pass puts the refresh back and requeues.
func TestRefreshRunsWhileFlowsWait(t *testing.T) {
	a := New(log.NewNopLogger(), testNode, "purelb-system")
	var queued atomic.Int64
	enqueue := func(key string, _ bool) {
		if key == keyDatapath {
			queued.Add(1)
		}
	}
	a.enqueue.Store(&enqueue)
	full := 0
	a.apply = func(dpWant) (*purelbv2.EgressCapability, error) { full++; return &purelbv2.EgressCapability{}, nil }
	w := dpWant{session: 1, podsKnown: true}
	a.dp = &dpState{applied: &w, flowsOwed: true, flowsAt: time.Now(), flowsTimer: true}

	a.owed.Store(oweRoutes)
	for i := 0; i < 100 && full == 0; i++ {
		before := queued.Load()
		a.run(&session{}, w)
		if queued.Load() == before {
			break
		}
	}
	assert.Equal(t, 1, full, "the refresh owed ran as a full apply")
	assert.LessOrEqual(t, queued.Load(), int64(1), "requeued %d times without doing anything", queued.Load())
}
