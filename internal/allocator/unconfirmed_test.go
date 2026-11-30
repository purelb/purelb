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

package allocator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"

	"purelb.io/internal/k8s"
)

// A ServiceGroup change rebuilds every pool and replays the Services from
// the informer cache, which can lag the allocator's own status write. An
// address just given to a Service isn't given again: the allocator replays
// its own record of it until the cache shows it, or the Service goes.
func TestRebuildKeepsAddressesTheCacheHasntSeen(t *testing.T) {
	v4, v6 := v1.IPv4Protocol, v1.IPv6Protocol
	group := reEvalGroup(defaultPoolName, "192.168.1.0/30", "2001:db8:1::/126")
	c := reEvalController(t, group)
	var cache []v1.Service
	c.ips.SetListServices(func() []v1.Service { return cache })

	s1 := reEvalSvc("s1", defaultPoolName, v4, v6)
	require.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(s1, nil))
	require.Len(t, ingressIPs(s1), 2)
	// Before the cache has s1's addresses, another group is created.
	reEvalConfig(t, c, group, reEvalGroup("other", "192.168.2.0/30", ""))
	s2 := reEvalSvc("s2", defaultPoolName, v4, v6)
	require.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(s2, nil))
	require.Len(t, ingressIPs(s2), 2)
	for _, ip := range ingressIPs(s2) {
		assert.NotContains(t, ingressIPs(s1), ip, "an address given to two Services")
	}

	// The cache catches up: its syncs drop the records, and change nothing.
	cache = []v1.Service{*s1.DeepCopy(), *s2.DeepCopy()}
	for _, s := range cache {
		require.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(s.DeepCopy(), nil))
	}
	assert.Empty(t, c.ips.unconfirmed)

	// A deleted Service's record goes with it.
	s3 := reEvalSvc("s3", defaultPoolName, v4)
	require.Equal(t, k8s.SyncStateSuccess, c.SetBalancer(s3, nil))
	assert.Contains(t, c.ips.unconfirmed, "test/s3")
	require.Equal(t, k8s.SyncStateReprocessAll, c.DeleteBalancer("test/s3", defaultPoolName))
	assert.NotContains(t, c.ips.unconfirmed, "test/s3")
}
