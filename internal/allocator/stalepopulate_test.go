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
	nl "github.com/vishvananda/netlink"
	v1 "k8s.io/api/core/v1"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// SetPools runs on the CR goroutine and can swap in new pools while the
// queue goroutine allocates from the snapshot it took before. Populating
// that stale snapshot mustn't count as populating the new pools: they are
// populated in their turn, so an address given out meanwhile isn't given
// again (found on a cluster: a Service and an Egress both given one).
func TestPopulatingAStaleSnapshotLeavesTheNewPoolsToPopulate(t *testing.T) {
	g := reEvalGroup("g", "", "2001:db8:1::3-2001:db8:1::4")
	g.Spec.Local.V6Pool.Subnet = "2001:db8:1::/64"
	c := reEvalController(t, g)
	var cache []v1.Service
	c.ips.SetListServices(func() []v1.Service { return cache })

	stale := c.ips.Snapshot()
	reEvalConfig(t, c, g, reEvalGroup("other", "192.168.2.0/30", "")) // another group: new pools
	s := reEvalSvc("s", "g", v1.IPv6Protocol)
	require.NoError(t, c.ips.Allocate(stale, s))
	require.Len(t, ingressIPs(s), 1)
	// The cache has it by now, as SetBalancer leaves it.
	s.Annotations[purelbv2.BrandAnnotation] = purelbv2.Brand
	cache = []v1.Service{*s.DeepCopy()}

	ips, err := c.ips.AllocateEgress("g", AllocRequest{Key: "egress:Egress:ns:e", Families: []int{nl.FAMILY_V6}})
	require.NoError(t, err)
	require.Len(t, ips, 1)
	assert.NotEqual(t, ingressIPs(s)[0], ips[0].String(), "an address given to a Service and an Egress")
}
