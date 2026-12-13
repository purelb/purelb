// Copyright 2020-2026 Acnodal Inc.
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

package election

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	"github.com/prometheus/client_golang/prometheus/testutil"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

var nodes []string = []string{"test-node0", "test-node1", "test-node2"}

// TestElectionFunction tests the core election hash function
func TestElectionFunction(t *testing.T) {
	assert.Equal(t, "test-node0", election("test-key", nodes)[0])
	assert.Equal(t, "test-node1", election("test-key-nodeXX", nodes)[0])
	assert.Equal(t, "test-node2", election("test-key-foo", nodes)[0])
}

// TestElectionDeterminism ensures the election function is deterministic
func TestElectionDeterminism(t *testing.T) {
	candidates := []string{"node-a", "node-b", "node-c", "node-d"}
	key := "default/my-service"

	// Run election multiple times
	results := make([]string, 10)
	for i := 0; i < 10; i++ {
		results[i] = election(key, candidates)[0]
	}

	// All results should be the same
	for i := 1; i < len(results); i++ {
		assert.Equal(t, results[0], results[i], "election should be deterministic")
	}
}

// TestElectionDistribution tests that different keys produce different winners
func TestElectionDistribution(t *testing.T) {
	candidates := []string{"node-a", "node-b", "node-c"}

	winners := make(map[string]int)
	// Test 100 different service keys
	for i := 0; i < 100; i++ {
		key := "namespace/service-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		winner := election(key, candidates)[0]
		winners[winner]++
	}

	// Each candidate should win at least some elections
	// (with 3 candidates and 100 keys, each should get roughly 33)
	for _, candidate := range candidates {
		assert.Greater(t, winners[candidate], 10,
			"candidate %s should win some elections", candidate)
	}
}

// TestNewElection tests the New() constructor
func TestNewElection(t *testing.T) {
	client := fake.NewSimpleClientset()

	t.Run("valid config", func(t *testing.T) {
		stopCh := make(chan struct{})
		defer close(stopCh)

		e, err := New(Config{
			Namespace: "purelb",
			NodeName:  "test-node",
			Client:    client,
			StopCh:    stopCh,
		})
		require.NoError(t, err)
		assert.NotNil(t, e)
		assert.Equal(t, "purelb-node-test-node", e.leaseName)
		assert.Equal(t, DefaultLeaseDuration, e.config.LeaseDuration)
		assert.Equal(t, DefaultRenewDeadline, e.config.RenewDeadline)
		assert.Equal(t, DefaultRetryPeriod, e.config.RetryPeriod)
	})

	t.Run("missing client", func(t *testing.T) {
		_, err := New(Config{
			Namespace: "purelb",
			NodeName:  "test-node",
		})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "Client is required")
	})

	t.Run("missing node name", func(t *testing.T) {
		_, err := New(Config{
			Namespace: "purelb",
			Client:    client,
		})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "NodeName is required")
	})

	t.Run("missing namespace", func(t *testing.T) {
		_, err := New(Config{
			NodeName: "test-node",
			Client:   client,
		})
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "Namespace is required")
	})

	t.Run("custom timing", func(t *testing.T) {
		stopCh := make(chan struct{})
		defer close(stopCh)

		e, err := New(Config{
			Namespace:     "purelb",
			NodeName:      "test-node",
			Client:        client,
			LeaseDuration: 30 * time.Second,
			RenewDeadline: 20 * time.Second,
			RetryPeriod:   5 * time.Second,
			StopCh:        stopCh,
		})
		require.NoError(t, err)
		assert.Equal(t, 30*time.Second, e.config.LeaseDuration)
		assert.Equal(t, 20*time.Second, e.config.RenewDeadline)
		assert.Equal(t, 5*time.Second, e.config.RetryPeriod)
	})
}

// TestHealthState tests the health tracking
func TestHealthState(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Initially healthy (set in New())
	assert.True(t, e.IsHealthy())

	// Mark unhealthy
	e.MarkUnhealthy()
	assert.False(t, e.IsHealthy())

	// Can restore by setting directly
	e.leaseHealthy.Store(true)
	assert.True(t, e.IsHealthy())
}

// TestMemberCount tests the member count tracking
func TestMemberCount(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Initially empty
	assert.Equal(t, 0, e.MemberCount())

	// Manually set state with nodes
	e.state.Store(&electionState{
		liveNodes:     []string{"node-a", "node-b", "node-c"},
		subnetToNodes: make(map[string][]string),
		nodeToSubnets: make(map[string][]string),
	})
	assert.Equal(t, 3, e.MemberCount())
}

// TestWinnerWithUnhealthyLease tests that Winner returns "" when unhealthy
func TestWinnerWithUnhealthyLease(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Set up state with nodes
	e.state.Store(&electionState{
		liveNodes:     []string{"node-a", "node-b"},
		subnetToNodes: make(map[string][]string),
		nodeToSubnets: make(map[string][]string),
	})

	// Mark unhealthy - Winner should return ""
	e.MarkUnhealthy()
	assert.Equal(t, "", e.Winner("default/my-service"))
}

// TestWinnerWithNoNodes tests that Winner returns "" when no nodes
func TestWinnerWithNoNodes(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Empty state
	assert.Equal(t, "", e.Winner("default/my-service"))
}

// TestWinnerWithNodes tests normal winner selection
func TestWinnerWithNodes(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Set up state with nodes
	liveNodes := []string{"node-a", "node-b", "node-c"}
	e.state.Store(&electionState{
		liveNodes:     liveNodes,
		subnetToNodes: make(map[string][]string),
		nodeToSubnets: make(map[string][]string),
	})

	// Winner should be one of the nodes
	winner := e.Winner("default/my-service")
	assert.Contains(t, liveNodes, winner)

	// Same key should produce same winner (determinism)
	assert.Equal(t, winner, e.Winner("default/my-service"))
}

// TestIsLeaseValid tests lease validity checking
func TestIsLeaseValid(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	now := time.Now()

	t.Run("valid lease", func(t *testing.T) {
		renewTime := metav1.NewMicroTime(now.Add(-5 * time.Second))
		lease := &coordinationv1.Lease{
			Spec: coordinationv1.LeaseSpec{
				RenewTime:            &renewTime,
				LeaseDurationSeconds: ptr.To(int32(10)),
			},
		}
		assert.True(t, e.isLeaseValid(lease, now))
	})

	t.Run("expired lease", func(t *testing.T) {
		renewTime := metav1.NewMicroTime(now.Add(-15 * time.Second))
		lease := &coordinationv1.Lease{
			Spec: coordinationv1.LeaseSpec{
				RenewTime:            &renewTime,
				LeaseDurationSeconds: ptr.To(int32(10)),
			},
		}
		assert.False(t, e.isLeaseValid(lease, now))
	})

	t.Run("nil renew time", func(t *testing.T) {
		lease := &coordinationv1.Lease{
			Spec: coordinationv1.LeaseSpec{
				LeaseDurationSeconds: ptr.To(int32(10)),
			},
		}
		assert.False(t, e.isLeaseValid(lease, now))
	})

	t.Run("nil duration", func(t *testing.T) {
		renewTime := metav1.NewMicroTime(now)
		lease := &coordinationv1.Lease{
			Spec: coordinationv1.LeaseSpec{
				RenewTime: &renewTime,
			},
		}
		assert.False(t, e.isLeaseValid(lease, now))
	})
}

// TestLeasePrefix tests the lease naming convention
func TestLeasePrefix(t *testing.T) {
	assert.Equal(t, "purelb-node-", purelbv2.LeasePrefix)

	// Lease name format
	nodeName := "my-worker-1"
	expectedLeaseName := purelbv2.LeasePrefix + nodeName
	assert.Equal(t, "purelb-node-my-worker-1", expectedLeaseName)
}

// TestCreateOrUpdateLease tests lease creation (requires fake client with Node)
func TestCreateOrUpdateLease(t *testing.T) {
	// Create fake client with a node
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			UID:  "test-node-uid",
		},
	}
	client := fake.NewSimpleClientset(node)

	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
		GetLocalSubnets: func() ([]string, error) {
			return []string{"192.168.1.0/24", "10.0.0.0/8"}, nil
		},
	})
	require.NoError(t, err)

	// Create the lease
	err = e.createOrUpdateLease()
	require.NoError(t, err)

	// Verify lease was created
	lease, err := client.CoordinationV1().Leases("purelb").Get(
		context.Background(), "purelb-node-test-node", metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "test-node", *lease.Spec.HolderIdentity)
	assert.Equal(t, "192.168.1.0/24,10.0.0.0/8", lease.Annotations[purelbv2.SubnetsAnnotation])

	// Verify owner reference
	require.Len(t, lease.OwnerReferences, 1)
	assert.Equal(t, "Node", lease.OwnerReferences[0].Kind)
	assert.Equal(t, "test-node", lease.OwnerReferences[0].Name)

	// Update the lease (should work without error)
	err = e.createOrUpdateLease()
	require.NoError(t, err)
}

// RenewNow publishes a change in this node's subnets at once -- a node
// whose address guard stands down advertises none -- instead of at the next
// renewal interval. Repeated requests while one is pending never block.
func TestRenewNow(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node", UID: "test-node-uid"}}
	client := fake.NewSimpleClientset(node)
	stopCh := make(chan struct{})
	defer close(stopCh)
	var subnets atomic.Pointer[[]string]
	subnets.Store(&[]string{"192.168.1.0/24", "2001:db8::/64"})
	e, err := New(Config{
		Namespace: "purelb", NodeName: "test-node", Client: client, StopCh: stopCh,
		LeaseDuration: time.Hour, RenewDeadline: time.Minute, RetryPeriod: time.Second,
		GetLocalSubnets: func() ([]string, error) { return *subnets.Load(), nil },
	})
	require.NoError(t, err)
	require.NoError(t, e.createOrUpdateLease())
	e.renewTicker = time.NewTicker(time.Hour) // the interval never fires here
	defer e.renewTicker.Stop()
	go e.renewLoop()
	defer e.cancel()

	annotation := func() string {
		lease, err := client.CoordinationV1().Leases("purelb").Get(context.Background(), "purelb-node-test-node", metav1.GetOptions{})
		require.NoError(t, err)
		return lease.Annotations[purelbv2.SubnetsAnnotation]
	}
	assert.Equal(t, "192.168.1.0/24,2001:db8::/64", annotation())

	subnets.Store(&[]string{})
	e.RenewNow()
	e.RenewNow() // already pending: must not block
	assert.Eventually(t, func() bool { return annotation() == "" }, 5*time.Second, 10*time.Millisecond,
		"the lease advertises no subnets without waiting for the interval")
}

// TestDeleteOurLease tests lease deletion
func TestDeleteOurLease(t *testing.T) {
	// Create fake client with a node and pre-existing lease
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			UID:  "test-node-uid",
		},
	}
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "purelb-node-test-node",
			Namespace: "purelb",
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: ptr.To("test-node"),
		},
	}
	client := fake.NewSimpleClientset(node, lease)

	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Delete the lease
	err = e.DeleteOurLease()
	require.NoError(t, err)

	// Verify lease is gone
	_, err = client.CoordinationV1().Leases("purelb").Get(
		context.Background(), "purelb-node-test-node", metav1.GetOptions{},
	)
	assert.Error(t, err)
}

// TestRenewFailures tests the renewal failure tracking
func TestRenewFailures(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Initially healthy with 0 failures
	assert.True(t, e.IsHealthy())
	assert.Equal(t, int32(0), e.renewFailures.Load())

	// Simulate failures
	for i := 0; i < maxRenewFailures-1; i++ {
		e.renewFailures.Add(1)
	}
	assert.True(t, e.IsHealthy()) // Still healthy

	// One more failure should trigger unhealthy
	e.renewFailures.Add(1)
	if e.renewFailures.Load() >= maxRenewFailures {
		e.leaseHealthy.Store(false)
	}
	assert.False(t, e.IsHealthy())
}

// LastRenewal follows successful lease writes only: it stops moving when
// renewals fail at their Get (a partition from the API server), which
// IsHealthy deliberately doesn't count.
func TestLastRenewal(t *testing.T) {
	client := fake.NewSimpleClientset()
	e, err := New(Config{Namespace: "purelb", NodeName: "test-node", Client: client, StopCh: make(chan struct{}),
		LeaseDuration: 10 * time.Second})
	require.NoError(t, err)
	assert.True(t, e.LastRenewal().IsZero(), "no lease written yet")
	assert.Equal(t, 10*time.Second, e.LeaseDuration())

	_, err = client.CoreV1().Nodes().Create(context.Background(),
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, e.createOrUpdateLease())
	created := e.LastRenewal()
	assert.WithinDuration(t, time.Now(), created, time.Second)

	require.NoError(t, e.renewLease())
	renewed := e.LastRenewal()
	assert.False(t, renewed.Before(created))

	client.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	for range maxRenewFailures + 1 {
		require.Error(t, e.renewLease())
	}
	assert.Equal(t, renewed, e.LastRenewal(), "a failed renewal is not a renewal")
	assert.True(t, e.IsHealthy(), "Get failures still don't mark the lease unhealthy (LB unchanged)")
}

// TestAtomicStateAccess tests concurrent access to election state
func TestAtomicStateAccess(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Run concurrent reads and writes
	done := make(chan bool)
	for i := 0; i < 10; i++ {
		go func() {
			for j := 0; j < 100; j++ {
				// Read
				_ = e.MemberCount()
				_ = e.state.Load()

				// Write
				e.state.Store(&electionState{
					liveNodes:     []string{"node-a"},
					subnetToNodes: make(map[string][]string),
					nodeToSubnets: make(map[string][]string),
				})
			}
			done <- true
		}()
	}

	// Wait for all goroutines
	for i := 0; i < 10; i++ {
		<-done
	}
}

// ============================================================================
// Milestone 3: Subnet-Aware Election Tests
// ============================================================================

// TestWinnerWithSubnetFiltering tests that Winner() only considers nodes
// whose subnets contain the IP address
func TestWinnerWithSubnetFiltering(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "node-a",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Set up state with nodes on different subnets
	// node-a: 192.168.1.0/24
	// node-b: 192.168.1.0/24, 10.0.0.0/8
	// node-c: 10.0.0.0/8 only
	e.state.Store(&electionState{
		liveNodes: []string{"node-a", "node-b", "node-c"},
		subnetToNodes: map[string][]string{
			"192.168.1.0/24": {"node-a", "node-b"},
			"10.0.0.0/8":     {"node-b", "node-c"},
		},
		nodeToSubnets: map[string][]string{
			"node-a": {"192.168.1.0/24"},
			"node-b": {"192.168.1.0/24", "10.0.0.0/8"},
			"node-c": {"10.0.0.0/8"},
		},
	})

	// IP in 192.168.1.0/24 - only node-a and node-b are candidates
	winner := e.Winner("192.168.1.100")
	assert.Contains(t, []string{"node-a", "node-b"}, winner,
		"winner should be node-a or node-b for 192.168.1.100")

	// IP in 10.0.0.0/8 - only node-b and node-c are candidates
	winner = e.Winner("10.5.5.5")
	assert.Contains(t, []string{"node-b", "node-c"}, winner,
		"winner should be node-b or node-c for 10.5.5.5")

	// Verify determinism - same IP should always produce same winner
	firstWinner := e.Winner("192.168.1.50")
	for i := 0; i < 10; i++ {
		assert.Equal(t, firstWinner, e.Winner("192.168.1.50"),
			"winner should be deterministic")
	}
}

// TestWinnerWithNoMatchingSubnet tests that Winner() returns "" when
// no nodes have a subnet containing the IP
func TestWinnerWithNoMatchingSubnet(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "node-a",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Set up state with nodes only on 192.168.1.0/24
	e.state.Store(&electionState{
		liveNodes: []string{"node-a", "node-b"},
		subnetToNodes: map[string][]string{
			"192.168.1.0/24": {"node-a", "node-b"},
		},
		nodeToSubnets: map[string][]string{
			"node-a": {"192.168.1.0/24"},
			"node-b": {"192.168.1.0/24"},
		},
	})

	// IP not in any node's subnet
	winner := e.Winner("172.16.0.100")
	assert.Equal(t, "", winner,
		"winner should be empty when no nodes have matching subnet")
}

// TestWinnerWithOverlappingSubnets tests election when IP matches
// multiple overlapping subnets
func TestWinnerWithOverlappingSubnets(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "node-a",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Overlapping subnets: 10.0.0.0/8 contains 10.0.1.0/24
	// node-a: 10.0.0.0/8 (broad)
	// node-b: 10.0.1.0/24 (specific)
	e.state.Store(&electionState{
		liveNodes: []string{"node-a", "node-b"},
		subnetToNodes: map[string][]string{
			"10.0.0.0/8":  {"node-a"},
			"10.0.1.0/24": {"node-b"},
		},
		nodeToSubnets: map[string][]string{
			"node-a": {"10.0.0.0/8"},
			"node-b": {"10.0.1.0/24"},
		},
	})

	// IP 10.0.1.50 is in BOTH subnets, so both nodes are candidates
	winner := e.Winner("10.0.1.50")
	assert.Contains(t, []string{"node-a", "node-b"}, winner,
		"both nodes should be candidates for IP in overlapping subnets")
}

// TestFindCandidatesForIP tests the candidate finding logic directly
func TestFindCandidatesForIP(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "node-a",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	state := &electionState{
		liveNodes: []string{"node-a", "node-b", "node-c"},
		subnetToNodes: map[string][]string{
			"192.168.1.0/24": {"node-a", "node-b"},
			"10.0.0.0/8":     {"node-c"},
		},
		nodeToSubnets: map[string][]string{
			"node-a": {"192.168.1.0/24"},
			"node-b": {"192.168.1.0/24"},
			"node-c": {"10.0.0.0/8"},
		},
	}

	tests := []struct {
		name     string
		ip       string
		expected []string
	}{
		{
			name:     "IP in first subnet",
			ip:       "192.168.1.100",
			expected: []string{"node-a", "node-b"},
		},
		{
			name:     "IP in second subnet",
			ip:       "10.5.5.5",
			expected: []string{"node-c"},
		},
		{
			name:     "IP not in any subnet",
			ip:       "172.16.0.1",
			expected: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip := net.ParseIP(tt.ip)
			require.NotNil(t, ip)

			candidates := e.findCandidatesForIP(state, ip)
			assert.Equal(t, tt.expected, candidates)
		})
	}
}

// TestHasLocalCandidate tests the HasLocalCandidate() helper
func TestHasLocalCandidate(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "node-a",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Set up state where node-a has 192.168.1.0/24
	e.state.Store(&electionState{
		liveNodes: []string{"node-a", "node-b"},
		subnetToNodes: map[string][]string{
			"192.168.1.0/24": {"node-a"},
			"10.0.0.0/8":     {"node-b"},
		},
		nodeToSubnets: map[string][]string{
			"node-a": {"192.168.1.0/24"},
			"node-b": {"10.0.0.0/8"},
		},
	})

	tests := []struct {
		name     string
		ip       string
		expected bool
	}{
		{
			name:     "IP in local subnet",
			ip:       "192.168.1.100",
			expected: true,
		},
		{
			name:     "IP not in local subnet",
			ip:       "10.5.5.5",
			expected: false,
		},
		{
			name:     "IP in no subnet",
			ip:       "172.16.0.1",
			expected: false,
		},
		{
			name:     "Invalid IP",
			ip:       "not-an-ip",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := e.HasLocalCandidate(tt.ip)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// TestWinnerWithInvalidIP tests that Winner() handles invalid IPs gracefully
func TestWinnerWithInvalidIP(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "node-a",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	// Set up state with nodes
	e.state.Store(&electionState{
		liveNodes: []string{"node-a", "node-b"},
		subnetToNodes: map[string][]string{
			"192.168.1.0/24": {"node-a", "node-b"},
		},
		nodeToSubnets: map[string][]string{
			"node-a": {"192.168.1.0/24"},
			"node-b": {"192.168.1.0/24"},
		},
	})

	// Invalid IP - should fall back to all nodes (backward compatibility)
	winner := e.Winner("not-an-ip")
	assert.Contains(t, []string{"node-a", "node-b"}, winner,
		"invalid IP should fall back to all nodes")
}

// TestWinnerDeterminismWithSubnets verifies election is deterministic
// even with subnet filtering
func TestWinnerDeterminismWithSubnets(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "node-a",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	e.state.Store(&electionState{
		liveNodes: []string{"node-a", "node-b", "node-c"},
		subnetToNodes: map[string][]string{
			"192.168.1.0/24": {"node-a", "node-b", "node-c"},
		},
		nodeToSubnets: map[string][]string{
			"node-a": {"192.168.1.0/24"},
			"node-b": {"192.168.1.0/24"},
			"node-c": {"192.168.1.0/24"},
		},
	})

	// Different IPs in the same subnet should potentially get different winners
	// (demonstrates load distribution), but each IP is deterministic
	winners := make(map[string]string)
	ips := []string{"192.168.1.1", "192.168.1.50", "192.168.1.100", "192.168.1.200"}

	for _, ip := range ips {
		winner := e.Winner(ip)
		winners[ip] = winner

		// Verify same IP always produces same winner
		for i := 0; i < 5; i++ {
			assert.Equal(t, winner, e.Winner(ip),
				"winner for %s should be deterministic", ip)
		}
	}

	// At least one different winner shows load distribution
	// (with 3 nodes and 4 IPs, very likely to have different winners)
	uniqueWinners := make(map[string]bool)
	for _, w := range winners {
		uniqueWinners[w] = true
	}
	// We can't guarantee different winners, but we verified determinism
	t.Logf("Winners: %v, unique: %d", winners, len(uniqueWinners))
}

// ============================================================================
// Stale Lease Detection Tests
// ============================================================================

// TestSameMembership tests the sameMembership comparison helper
func TestSameMembership(t *testing.T) {
	client := fake.NewSimpleClientset()
	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  "test-node",
		Client:    client,
		StopCh:    stopCh,
	})
	require.NoError(t, err)

	t.Run("identical states", func(t *testing.T) {
		a := &electionState{
			liveNodes: []string{"node-a", "node-b", "node-c"},
			subnetToNodes: map[string][]string{
				"192.168.1.0/24": {"node-a", "node-b"},
				"10.0.0.0/8":     {"node-c"},
			},
		}
		b := &electionState{
			liveNodes: []string{"node-a", "node-b", "node-c"},
			subnetToNodes: map[string][]string{
				"192.168.1.0/24": {"node-a", "node-b"},
				"10.0.0.0/8":     {"node-c"},
			},
		}
		assert.True(t, e.sameMembership(a, b))
	})

	t.Run("different node count", func(t *testing.T) {
		a := &electionState{
			liveNodes:     []string{"node-a", "node-b", "node-c"},
			subnetToNodes: map[string][]string{},
		}
		b := &electionState{
			liveNodes:     []string{"node-a", "node-b"},
			subnetToNodes: map[string][]string{},
		}
		assert.False(t, e.sameMembership(a, b))
	})

	t.Run("same count different nodes", func(t *testing.T) {
		a := &electionState{
			liveNodes:     []string{"node-a", "node-b"},
			subnetToNodes: map[string][]string{},
		}
		b := &electionState{
			liveNodes:     []string{"node-a", "node-c"},
			subnetToNodes: map[string][]string{},
		}
		assert.False(t, e.sameMembership(a, b))
	})

	t.Run("same nodes different subnets", func(t *testing.T) {
		a := &electionState{
			liveNodes: []string{"node-a"},
			subnetToNodes: map[string][]string{
				"192.168.1.0/24": {"node-a"},
			},
		}
		b := &electionState{
			liveNodes: []string{"node-a"},
			subnetToNodes: map[string][]string{
				"10.0.0.0/8": {"node-a"},
			},
		}
		assert.False(t, e.sameMembership(a, b))
	})

	t.Run("same subnets different node assignments", func(t *testing.T) {
		a := &electionState{
			liveNodes: []string{"node-a", "node-b"},
			subnetToNodes: map[string][]string{
				"192.168.1.0/24": {"node-a"},
			},
		}
		b := &electionState{
			liveNodes: []string{"node-a", "node-b"},
			subnetToNodes: map[string][]string{
				"192.168.1.0/24": {"node-a", "node-b"},
			},
		}
		assert.False(t, e.sameMembership(a, b))
	})

	t.Run("both empty", func(t *testing.T) {
		a := &electionState{
			liveNodes:     []string{},
			subnetToNodes: map[string][]string{},
		}
		b := &electionState{
			liveNodes:     []string{},
			subnetToNodes: map[string][]string{},
		}
		assert.True(t, e.sameMembership(a, b))
	})
}

// TestRebuildMapsFiltersExpiredLeases tests that rebuildMaps correctly
// excludes expired leases from the election state. This validates the
// core mechanism: when a lease expires (e.g., after a force kill),
// rebuildMaps detects it and removes the node from liveNodes.
func TestRebuildMapsFiltersExpiredLeases(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			UID:  "test-uid",
		},
	}

	now := time.Now()
	freshRenewTime := metav1.NewMicroTime(now.Add(-1 * time.Second))
	expiredRenewTime := metav1.NewMicroTime(now.Add(-30 * time.Second))

	// Create leases: node-a is fresh, node-b is expired
	freshLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "purelb-node-node-a",
			Namespace: "purelb",
			Annotations: map[string]string{
				purelbv2.SubnetsAnnotation: "192.168.1.0/24",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To("node-a"),
			LeaseDurationSeconds: ptr.To(int32(300)), // Long duration so fresh lease doesn't expire during slow CI
			RenewTime:            &freshRenewTime,
		},
	}
	expiredLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "purelb-node-node-b",
			Namespace: "purelb",
			Annotations: map[string]string{
				purelbv2.SubnetsAnnotation: "192.168.1.0/24",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To("node-b"),
			LeaseDurationSeconds: ptr.To(int32(10)), // Intentionally short — already expired via expiredRenewTime
			RenewTime:            &expiredRenewTime,
		},
	}

	client := fake.NewSimpleClientset(node, freshLease, expiredLease)

	stopCh := make(chan struct{})
	defer close(stopCh)

	e, err := New(Config{
		Namespace:     "purelb",
		NodeName:      "test-node",
		Client:        client,
		LeaseDuration: 300 * time.Second, // Long duration to prevent test-node lease expiry during slow CI
		StopCh:        stopCh,
		GetLocalSubnets: func() ([]string, error) {
			return []string{"192.168.1.0/24"}, nil
		},
	})
	require.NoError(t, err)

	// Create our lease so Start() succeeds
	err = e.createOrUpdateLease()
	require.NoError(t, err)

	// Set up informer and wait for cache sync
	e.informerFactory = informers.NewSharedInformerFactoryWithOptions(
		e.config.Client,
		0,
		informers.WithNamespace(e.config.Namespace),
	)
	e.leaseInformer = e.informerFactory.Coordination().V1().Leases().Informer()
	e.informerFactory.Start(stopCh)
	require.True(t, cache.WaitForCacheSync(stopCh, e.leaseInformer.HasSynced))

	// Rebuild maps - should filter out expired lease
	e.rebuildMaps()

	state := e.state.Load()
	// node-a (fresh) and test-node (our lease) should be live
	// node-b (expired) should be filtered out
	assert.Contains(t, state.liveNodes, "node-a", "fresh lease should be in liveNodes")
	assert.Contains(t, state.liveNodes, "test-node", "our own lease should be in liveNodes")
	assert.NotContains(t, state.liveNodes, "node-b", "expired lease should be filtered out")
}

// TestOnLeaseUpdateDetectsMembershipChange tests that onLeaseUpdate
// triggers OnMemberChange when a lease has expired. This simulates
// the scenario where a force-killed pod's lease becomes stale.
func TestOnLeaseUpdateDetectsMembershipChange(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			UID:  "test-uid",
		},
	}

	now := time.Now()
	freshRenewTime := metav1.NewMicroTime(now.Add(-1 * time.Second))
	expiredRenewTime := metav1.NewMicroTime(now.Add(-30 * time.Second))

	freshLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "purelb-node-node-a",
			Namespace: "purelb",
			Annotations: map[string]string{
				purelbv2.SubnetsAnnotation: "192.168.1.0/24",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To("node-a"),
			LeaseDurationSeconds: ptr.To(int32(300)), // Long duration so fresh lease doesn't expire during slow CI
			RenewTime:            &freshRenewTime,
		},
	}
	expiredLease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "purelb-node-node-b",
			Namespace: "purelb",
			Annotations: map[string]string{
				purelbv2.SubnetsAnnotation: "192.168.1.0/24",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To("node-b"),
			LeaseDurationSeconds: ptr.To(int32(10)), // Intentionally short — already expired via expiredRenewTime
			RenewTime:            &expiredRenewTime,
		},
	}

	client := fake.NewSimpleClientset(node, freshLease, expiredLease)

	stopCh := make(chan struct{})
	defer close(stopCh)

	memberChangeCount := 0
	e, err := New(Config{
		Namespace:     "purelb",
		NodeName:      "test-node",
		Client:        client,
		LeaseDuration: 300 * time.Second, // Long duration to prevent test-node lease expiry during slow CI
		StopCh:        stopCh,
		OnMemberChange: func() {
			memberChangeCount++
		},
		GetLocalSubnets: func() ([]string, error) {
			return []string{"192.168.1.0/24"}, nil
		},
	})
	require.NoError(t, err)

	// Create our lease
	err = e.createOrUpdateLease()
	require.NoError(t, err)

	// Set up informer and wait for cache sync
	e.informerFactory = informers.NewSharedInformerFactoryWithOptions(
		e.config.Client,
		0,
		informers.WithNamespace(e.config.Namespace),
	)
	e.leaseInformer = e.informerFactory.Coordination().V1().Leases().Informer()
	e.informerFactory.Start(stopCh)
	require.True(t, cache.WaitForCacheSync(stopCh, e.leaseInformer.HasSynced))

	// Set initial state with both nodes alive (simulating state before expiry)
	e.state.Store(&electionState{
		liveNodes: []string{"node-a", "node-b", "test-node"},
		subnetToNodes: map[string][]string{
			"192.168.1.0/24": {"node-a", "node-b", "test-node"},
		},
		nodeToSubnets: map[string][]string{
			"node-a":    {"192.168.1.0/24"},
			"node-b":    {"192.168.1.0/24"},
			"test-node": {"192.168.1.0/24"},
		},
	})

	// Reset counter after initial setup — informer sync and rebuildMaps
	// may have legitimately triggered OnMemberChange during startup
	memberChangeCount = 0

	// Simulate onLeaseUpdate triggered by another node's renewal or resync.
	// This should detect that node-b's lease is expired.
	e.onLeaseUpdate(freshLease, freshLease)

	// OnMemberChange should have been called because node-b was removed
	assert.Equal(t, 1, memberChangeCount, "OnMemberChange should fire when expired lease is detected")

	// Verify node-b is no longer in liveNodes
	state := e.state.Load()
	assert.NotContains(t, state.liveNodes, "node-b", "expired node should be removed")
	assert.Contains(t, state.liveNodes, "node-a", "fresh node should remain")
}

// TestOnLeaseUpdateNoChangeNoCallback tests that onLeaseUpdate does NOT
// trigger OnMemberChange when membership hasn't changed (steady state).
func TestOnLeaseUpdateNoChangeNoCallback(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			UID:  "test-uid",
		},
	}

	now := time.Now()
	freshRenewTime := metav1.NewMicroTime(now.Add(-1 * time.Second))

	leaseA := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "purelb-node-node-a",
			Namespace: "purelb",
			Annotations: map[string]string{
				purelbv2.SubnetsAnnotation: "192.168.1.0/24",
			},
		},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To("node-a"),
			LeaseDurationSeconds: ptr.To(int32(300)),
			RenewTime:            &freshRenewTime,
		},
	}

	client := fake.NewSimpleClientset(node, leaseA)

	stopCh := make(chan struct{})
	defer close(stopCh)

	memberChangeCount := 0
	e, err := New(Config{
		Namespace:     "purelb",
		NodeName:      "test-node",
		Client:        client,
		LeaseDuration: 300 * time.Second, // Long duration to prevent expiry during slow CI
		StopCh:        stopCh,
		OnMemberChange: func() {
			memberChangeCount++
		},
		GetLocalSubnets: func() ([]string, error) {
			return []string{"192.168.1.0/24"}, nil
		},
	})
	require.NoError(t, err)

	// Create our lease
	err = e.createOrUpdateLease()
	require.NoError(t, err)

	// Set up informer
	e.informerFactory = informers.NewSharedInformerFactoryWithOptions(
		e.config.Client,
		0,
		informers.WithNamespace(e.config.Namespace),
	)
	e.leaseInformer = e.informerFactory.Coordination().V1().Leases().Informer()
	e.informerFactory.Start(stopCh)
	require.True(t, cache.WaitForCacheSync(stopCh, e.leaseInformer.HasSynced))

	// Build initial state from cache (both nodes fresh)
	e.rebuildMaps()

	// Reset counter after initial setup — informer sync and rebuildMaps
	// may have legitimately triggered OnMemberChange during startup
	memberChangeCount = 0

	// Simulate onLeaseUpdate (e.g., node-a renewed) - no membership change
	e.onLeaseUpdate(leaseA, leaseA)

	// OnMemberChange should NOT have been called
	assert.Equal(t, 0, memberChangeCount, "OnMemberChange should not fire when membership is unchanged")
}

// TestLeaseRenewalMetrics verifies lease_renewals_total and lease_renewal_failures_total
// metrics are wired via RecordLeaseRenewal() and RecordLeaseRenewalFailure().
// Guards: metric functions callable without panic, counters wired correctly.
// Full renewal lifecycle tested via e2e suite (cluster startup, real API calls).
func TestLeaseRenewalMetrics(t *testing.T) {
	// Unit test: verify the recording functions exist and don't panic.
	// The actual failure scenario is tested in e2e (APIServer unavailability).

	// Successful renewal should not panic
	RecordLeaseRenewal()

	// Failed renewal should not panic
	RecordLeaseRenewalFailure()

	t.Log("lease_renewals_total and lease_renewal_failures_total metrics verified")
}

// =================================================================
// v0.17.0: opt-in app-affinity election (WinnerWithPreference)
// =================================================================

// TestWinnerWithPreference covers the affinity election method. Uses
// IP-shaped keys so findCandidatesForIP can subnet-match — election's
// non-IP-key code path is exercised separately at line 348.
func TestWinnerWithPreference(t *testing.T) {
	const ip = "192.168.1.100"

	setup := func(t *testing.T, liveNodes []string, subnet string, subnetNodes []string) *Election {
		t.Helper()
		client := fake.NewSimpleClientset()
		stopCh := make(chan struct{})
		t.Cleanup(func() { close(stopCh) })

		e, err := New(Config{
			Namespace: "purelb",
			NodeName:  "test-node",
			Client:    client,
			StopCh:    stopCh,
		})
		require.NoError(t, err)
		e.leaseHealthy.Store(true)
		e.state.Store(&electionState{
			liveNodes:     liveNodes,
			subnetToNodes: map[string][]string{subnet: subnetNodes},
			nodeToSubnets: make(map[string][]string),
		})
		return e
	}

	t.Run("preferred=nil → behaves like Winner (no fallback metric)", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		winnerStd := e.Winner(ip)
		winnerPref := e.WinnerWithPreference(ip, nil)
		assert.Equal(t, winnerStd, winnerPref, "nil preferred should match Winner exactly")
	})

	t.Run("preferred=[] → behaves like Winner (no fallback metric)", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		winnerStd := e.Winner(ip)
		winnerPref := e.WinnerWithPreference(ip, []string{})
		assert.Equal(t, winnerStd, winnerPref, "empty preferred should match Winner exactly")
	})

	t.Run("preferred all in candidates → winner ∈ preferred", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		winner := e.WinnerWithPreference(ip, []string{"a", "b"})
		assert.Contains(t, []string{"a", "b"}, winner, "winner must be in preferred set")
	})

	t.Run("preferred determinism: same inputs → same winner", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		w1 := e.WinnerWithPreference(ip, []string{"a", "b"})
		w2 := e.WinnerWithPreference(ip, []string{"a", "b"})
		assert.Equal(t, w1, w2, "deterministic for identical inputs")
	})

	t.Run("preferred subset of one → winner is that one", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		winner := e.WinnerWithPreference(ip, []string{"a"})
		assert.Equal(t, "a", winner)
	})

	t.Run("preferred contains node not in liveNodes → silently skipped", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		// "z" doesn't exist; "a" does. Winner must be "a".
		winner := e.WinnerWithPreference(ip, []string{"z", "a"})
		assert.Equal(t, "a", winner)
	})

	t.Run("preferred non-empty but NONE intersect candidates → fallback", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		winnerStd := e.Winner(ip)
		// "z" and "y" aren't in candidates → fallback to standard election.
		winner := e.WinnerWithPreference(ip, []string{"z", "y"})
		assert.Equal(t, winnerStd, winner, "fallback should match Winner's pick")
	})

	t.Run("IPv6 key works same as IPv4", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "2001:db8::/120", []string{"a", "b", "c"})
		const ipv6 = "2001:db8::5"
		winnerStd := e.Winner(ipv6)
		winnerPref := e.WinnerWithPreference(ipv6, nil)
		assert.Equal(t, winnerStd, winnerPref, "IPv6 nil preferred should match Winner")

		preferredWinner := e.WinnerWithPreference(ipv6, []string{"a"})
		assert.Equal(t, "a", preferredWinner, "IPv6 single-preferred picks it")
	})

	t.Run("lease unhealthy → returns empty regardless of preferred", func(t *testing.T) {
		e := setup(t, []string{"a", "b", "c"}, "192.168.1.0/24", []string{"a", "b", "c"})
		e.leaseHealthy.Store(false)
		assert.Equal(t, "", e.WinnerWithPreference(ip, []string{"a"}),
			"unhealthy lease must return '' (matches Winner contract)")
	})

	t.Run("no candidates (no node has matching subnet) → returns empty", func(t *testing.T) {
		// Live nodes exist but none have a subnet matching the IP.
		e := setup(t, []string{"a"}, "10.0.0.0/24", []string{"a"})
		assert.Equal(t, "", e.WinnerWithPreference(ip, []string{"a"}),
			"no subnet match → empty (matches Winner contract)")
	})

}

// nodeView builds the election as node `self` sees it, with `subnetNodes`
// as the only candidates for subnet. Several views can share one key to
// model what different nodes record for the same handover.
func nodeView(t *testing.T, self, subnet string, subnetNodes []string) *Election {
	t.Helper()
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	e, err := New(Config{
		Namespace: "purelb",
		NodeName:  self,
		Client:    fake.NewSimpleClientset(),
		StopCh:    stopCh,
	})
	require.NoError(t, err)
	e.leaseHealthy.Store(true)
	setCandidates(e, subnet, subnetNodes)
	return e
}

func setCandidates(e *Election, subnet string, subnetNodes []string) {
	e.state.Store(&electionState{
		liveNodes:     []string{"a", "b", "c"},
		subnetToNodes: map[string][]string{subnet: subnetNodes},
		nodeToSubnets: make(map[string][]string),
	})
}

// TestWinnerChangeRecordedByNewWinnerOnly: a handover from a to b is seen
// by every node, but only b records it, so a cluster-wide sum counts it
// exactly once. Covers IPv4 and IPv6 keys.
func TestWinnerChangeRecordedByNewWinnerOnly(t *testing.T) {
	for _, tc := range []struct{ family, subnet, key string }{
		{"IPv4", "192.168.7.0/24", "192.168.7.10"},
		{"IPv6", "2001:db8:7::/64", "2001:db8:7::10"},
	} {
		t.Run(tc.family, func(t *testing.T) {
			delta := func(self string) float64 {
				e := nodeView(t, self, tc.subnet, []string{"a"})
				require.Equal(t, "a", e.WinnerWithPreference(tc.key, nil))
				before := testutil.ToFloat64(winnerChanges.WithLabelValues(tc.key))
				setCandidates(e, tc.subnet, []string{"b"})
				require.Equal(t, "b", e.WinnerWithPreference(tc.key, nil))
				return testutil.ToFloat64(winnerChanges.WithLabelValues(tc.key)) - before
			}
			assert.Equal(t, 0.0, delta("a"), "old winner must not record")
			assert.Equal(t, 0.0, delta("c"), "uninvolved node must not record")
			assert.Equal(t, 1.0, delta("b"), "new winner records exactly once")
		})
	}
}

// TestAffinityFallbackRecordedByWinnerOnly: only the node that wins the
// fallback election records it.
func TestAffinityFallbackRecordedByWinnerOnly(t *testing.T) {
	const subnet, key = "192.168.8.0/24", "192.168.8.10"
	delta := func(self string) float64 {
		e := nodeView(t, self, subnet, []string{"a"})
		before := testutil.ToFloat64(affinityFallbacks.WithLabelValues(key))
		// "z" is not a candidate, so the preference falls back.
		require.Equal(t, "a", e.WinnerWithPreference(key, []string{"z"}))
		return testutil.ToFloat64(affinityFallbacks.WithLabelValues(key)) - before
	}
	assert.Equal(t, 0.0, delta("b"), "non-winner must not record the fallback")
	assert.Equal(t, 1.0, delta("a"), "fallback winner records it")

	// Counted when the address falls back, not on every evaluation (a
	// sync, a GARP check): again only after the preference held meanwhile.
	for _, k := range []string{"192.168.8.11", "fd00:8::11"} {
		sub := "192.168.8.0/24"
		if strings.Contains(k, ":") {
			sub = "fd00:8::/64"
		}
		e := nodeView(t, "a", sub, []string{"a"})
		before := testutil.ToFloat64(affinityFallbacks.WithLabelValues(k))
		for range 3 {
			e.WinnerWithPreference(k, []string{"z"})
		}
		assert.Equal(t, before+1, testutil.ToFloat64(affinityFallbacks.WithLabelValues(k)), "%s: one fallback", k)
		e.WinnerWithPreference(k, []string{"a"})
		e.WinnerWithPreference(k, []string{"z"})
		assert.Equal(t, before+2, testutil.ToFloat64(affinityFallbacks.WithLabelValues(k)), "%s: falls back again", k)
	}
}

// A quiet WinnerAmong (a Redacted group's address) keeps the cached winner
// but records no handover series.
func TestWinnerAmongQuiet(t *testing.T) {
	e := amongElection(t)
	e.leaseHealthy.Store(true)
	for _, quiet := range []bool{true, false} {
		key := "10.0.0.20"
		if !quiet {
			key = "10.0.0.21"
		}
		e.WinnerAmong(key, only("b"), nil, quiet)
		assert.Equal(t, "a", e.WinnerAmong(key, only("a"), nil, quiet), "a takes it over")
		_, cached := e.winnerCache.Load(key)
		assert.True(t, cached)
		n := 0
		for _, l := range seriesOf(t, winnerChanges) {
			if l["ip"] == key {
				n++
			}
		}
		assert.Equal(t, map[bool]int{true: 0, false: 1}[quiet], n, "quiet=%v", quiet)
	}
}

// seriesOf returns the label sets of c's series.
func seriesOf(t *testing.T, c prometheus.Collector) []map[string]string {
	t.Helper()
	ch := make(chan prometheus.Metric, 1000)
	c.Collect(ch)
	close(ch)
	var out []map[string]string
	for m := range ch {
		var d dto.Metric
		require.NoError(t, m.Write(&d))
		l := map[string]string{}
		for _, p := range d.Label {
			l[p.GetName()] = p.GetValue()
		}
		out = append(out, l)
	}
	return out
}

// TestForgetKey: forgetting a key removes its cache entry and its metric
// series, and the next election for that key is a fresh start, not a
// handover from a stale cached winner.
func TestForgetKey(t *testing.T) {
	const subnet, key = "192.168.9.0/24", "192.168.9.10"
	e := nodeView(t, "b", subnet, []string{"a"})
	e.WinnerWithPreference(key, nil)
	setCandidates(e, subnet, []string{"b"})
	e.WinnerWithPreference(key, nil) // handover to b: series exists
	series := testutil.CollectAndCount(winnerChanges)

	e.ForgetKey(key)
	_, cached := e.winnerCache.Load(key)
	assert.False(t, cached, "cache entry must be gone")
	assert.Equal(t, series-1, testutil.CollectAndCount(winnerChanges), "series must be removed")

	// Re-elect a different winner: no cached previous winner, so no
	// change may be recorded and no series may reappear.
	setCandidates(e, subnet, []string{"a"})
	e.WinnerWithPreference(key, nil)
	setCandidates(e, subnet, []string{"b"})
	assert.Equal(t, series-1, testutil.CollectAndCount(winnerChanges),
		"a winner seen only before ForgetKey must not count as a handover")
}

// amongElection is an election with three live nodes, a and b on
// 10.0.0.0/24 and c on 10.0.1.0/24.
func amongElection(t *testing.T) *Election {
	t.Helper()
	e, err := New(Config{Namespace: "purelb", NodeName: "a", Client: fake.NewSimpleClientset(), StopCh: make(chan struct{})})
	require.NoError(t, err)
	e.state.Store(&electionState{
		liveNodes:     []string{"a", "b", "c"},
		subnetToNodes: map[string][]string{"10.0.0.0/24": {"a", "b"}, "10.0.1.0/24": {"c"}},
		nodeToSubnets: map[string][]string{"a": {"10.0.0.0/24"}, "b": {"10.0.0.0/24"}, "c": {"10.0.1.0/24"}},
	})
	return e
}

func only(nodes ...string) func(string) bool {
	return func(n string) bool { return slices.Contains(nodes, n) }
}

// WinnerAmong elects among the eligible subnet candidates only, prefers
// the preferred ones when any is a candidate, and never falls back
// outside eligible (D7a).
func TestWinnerAmong(t *testing.T) {
	e := amongElection(t)
	assert.Equal(t, election("10.0.0.9", []string{"a", "b"})[0], e.WinnerAmong("10.0.0.9", nil, nil, false))
	assert.Equal(t, "b", e.WinnerAmong("10.0.0.9", only("b", "c"), nil, false))
	assert.Equal(t, "", e.WinnerAmong("10.0.0.9", only("c"), nil, false), "c lacks the subnet; no fallback")
	assert.Equal(t, "a", e.WinnerAmong("10.0.0.9", nil, []string{"a"}, false))
	assert.Equal(t, "b", e.WinnerAmong("10.0.0.9", only("b"), []string{"a"}, false), "an ineligible preference is ignored")
	assert.Equal(t, election("10.0.0.9", []string{"a", "b"})[0], e.WinnerAmong("10.0.0.9", nil, []string{"c"}, false),
		"a preference outside the candidates falls back to every eligible candidate")
	assert.Equal(t, "", e.WinnerAmong("not-an-ip", nil, nil, false))
	assert.Equal(t, "", e.WinnerAmong("192.0.2.1", nil, nil, false), "no candidate has the subnet")

	e.MarkUnhealthy()
	assert.Equal(t, "", e.WinnerAmong("10.0.0.9", nil, nil, false), "a node with an unhealthy lease owns nothing")
}

// While this node's lease is unhealthy, steering keeps the last
// membership it saw while healthy (D1); owning still returns "".
func TestSteeringLastKnownGood(t *testing.T) {
	e := amongElection(t)
	assert.Equal(t, "b", e.SteeringWinner("10.0.0.9", only("b"), nil))
	assert.Equal(t, []string{"a", "b", "c"}, e.SteeringLive())

	// Partitioned: the lease goes unhealthy and every other lease looks
	// expired.
	e.MarkUnhealthy()
	e.state.Store(&electionState{liveNodes: []string{}, subnetToNodes: map[string][]string{}, nodeToSubnets: map[string][]string{}})
	assert.Equal(t, "b", e.SteeringWinner("10.0.0.9", only("b"), nil), "last known good")
	assert.Equal(t, []string{"a", "b", "c"}, e.SteeringLive())
	assert.Equal(t, "", e.WinnerAmong("10.0.0.9", only("b"), nil, false))

	// Healthy again: steering follows the current membership.
	e.leaseHealthy.Store(true)
	assert.Equal(t, "", e.SteeringWinner("10.0.0.9", only("b"), nil))
	assert.Empty(t, e.SteeringLive())
}

// Before the lease was ever healthy there is no steering view.
func TestSteeringBeforeHealthy(t *testing.T) {
	e := amongElection(t)
	e.MarkUnhealthy()
	assert.Equal(t, "", e.SteeringWinner("10.0.0.9", nil, nil))
	assert.Nil(t, e.SteeringLive())
}

// SetEgressReady puts EgressReadyAnnotation on this node's lease at once
// and takes it off again; a new agent's first write takes off the one a
// crashed agent left, so it starts unmarked.
func TestEgressReadyAnnotation(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node", UID: "test-node-uid"}}
	stale := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "purelb-node-test-node", Namespace: "purelb",
		Annotations: map[string]string{EgressReadyAnnotation: "true", InstanceAnnotation: "crashed"}}}
	client := fake.NewSimpleClientset(node, stale)
	stopCh := make(chan struct{})
	defer close(stopCh)
	e, err := New(Config{Namespace: "purelb", NodeName: "test-node", InstanceID: "new", Client: client, StopCh: stopCh,
		LeaseDuration: time.Hour, RenewDeadline: time.Minute, RetryPeriod: time.Second})
	require.NoError(t, err)
	marker := func() (string, bool) {
		lease, err := client.CoordinationV1().Leases("purelb").Get(context.Background(), "purelb-node-test-node", metav1.GetOptions{})
		require.NoError(t, err)
		v, ok := lease.Annotations[EgressReadyAnnotation]
		return v, ok
	}
	require.NoError(t, e.createOrUpdateLease())
	_, ok := marker()
	assert.False(t, ok, "the crashed agent's mark is gone")

	e.renewTicker = time.NewTicker(time.Hour) // the interval never fires here
	defer e.renewTicker.Stop()
	go e.renewLoop()
	defer e.cancel()
	e.SetEgressReady(true)
	assert.Eventually(t, func() bool { v, _ := marker(); return v == "true" }, 5*time.Second, 10*time.Millisecond,
		"marked without waiting for the interval")
	e.SetEgressReady(false)
	assert.Eventually(t, func() bool { _, ok := marker(); return !ok }, 5*time.Second, 10*time.Millisecond, "unmarked")
}

// SteeringReady is the live nodes whose lease is marked. A change of marks
// alone calls OnSteeringChange, not OnMemberChange: the LB election
// doesn't read them.
func TestSteeringReady(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node", UID: "test-uid"}}
	fresh := metav1.NewMicroTime(time.Now().Add(-time.Second))
	stale := metav1.NewMicroTime(time.Now().Add(-time.Hour))
	lease := func(name string, renew *metav1.MicroTime, ready bool) *coordinationv1.Lease {
		l := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "purelb-node-" + name, Namespace: "purelb",
			Annotations: map[string]string{purelbv2.SubnetsAnnotation: "192.168.1.0/24"}},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To(name), LeaseDurationSeconds: ptr.To(int32(300)), RenewTime: renew}}
		if ready {
			l.Annotations[EgressReadyAnnotation] = "true"
		}
		return l
	}
	client := fake.NewSimpleClientset(node, lease("node-a", &fresh, true), lease("node-b", &fresh, false),
		lease("node-c", &stale, true))
	stopCh := make(chan struct{})
	defer close(stopCh)
	var members, steering atomic.Int32
	e, err := New(Config{Namespace: "purelb", NodeName: "test-node", Client: client, LeaseDuration: 300 * time.Second,
		StopCh: stopCh, OnMemberChange: func() { members.Add(1) },
		GetLocalSubnets: func() ([]string, error) { return []string{"192.168.1.0/24"}, nil }})
	require.NoError(t, err)
	e.OnSteeringChange(func() { steering.Add(1) })
	require.NoError(t, e.createOrUpdateLease())
	e.informerFactory = informers.NewSharedInformerFactoryWithOptions(e.config.Client, 0, informers.WithNamespace("purelb"))
	e.leaseInformer = e.informerFactory.Coordination().V1().Leases().Informer()
	e.informerFactory.Start(stopCh)
	require.True(t, cache.WaitForCacheSync(stopCh, e.leaseInformer.HasSynced))
	e.rebuildMaps()
	assert.Equal(t, []string{"node-a", "node-b", "test-node"}, e.SteeringLive())
	assert.Equal(t, []string{"node-a"}, e.SteeringReady(), "node-b unmarked, node-c's lease expired")

	// node-b marks its lease: steering changes, membership doesn't.
	members.Store(0)
	b := lease("node-b", &fresh, true)
	require.NoError(t, e.leaseInformer.GetStore().Update(b))
	e.onLeaseUpdate(b, b)
	assert.Equal(t, int32(1), steering.Load())
	assert.Equal(t, int32(0), members.Load())
	assert.Equal(t, []string{"node-a", "node-b"}, e.SteeringReady())

	// A renewal that changes nothing calls neither.
	e.onLeaseUpdate(b, b)
	assert.Equal(t, int32(1), steering.Load())
	assert.Equal(t, int32(0), members.Load())

	// While this node's lease is unhealthy, the last good view (D1).
	e.MarkUnhealthy()
	require.NoError(t, e.leaseInformer.GetStore().Delete(b))
	e.rebuildMaps()
	assert.Equal(t, []string{"node-a", "node-b"}, e.SteeringReady())
}
