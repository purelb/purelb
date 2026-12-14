// Copyright 2017 Google Inc.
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

package allocator

import (
	"fmt"
	"net"

	"github.com/go-kit/log"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"

	"purelb.io/internal/k8s"
	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// ipFamilyFromIP returns the IP family (IPv4 or IPv6) for a given IP address.
func ipFamilyFromIP(ip net.IP) v1.IPFamily {
	if ip.To4() != nil {
		return v1.IPv4Protocol
	}
	return v1.IPv6Protocol
}

// analyzeIPFamilyTransition compares the requested IP families with the
// current ingress addresses to determine what needs to be allocated or released.
// Returns:
//   - missingFamilies: families that need new addresses allocated
//   - excessIPs: ingress IPs that should be released (family no longer requested)
//   - keepIPs: ingress IPs that should be kept
func analyzeIPFamilyTransition(svc *v1.Service) (missingFamilies []v1.IPFamily, excessIPs []string, keepIPs []string) {
	// Build set of requested families
	requestedFamilies := make(map[v1.IPFamily]bool)
	for _, family := range svc.Spec.IPFamilies {
		requestedFamilies[family] = true
	}
	// Default to IPv4 if no families specified
	if len(requestedFamilies) == 0 {
		requestedFamilies[v1.IPv4Protocol] = true
	}

	// Track which families we already have addresses for
	haveFamilies := make(map[v1.IPFamily]bool)

	// Categorize current ingress IPs
	for _, ingress := range svc.Status.LoadBalancer.Ingress {
		ip := net.ParseIP(ingress.IP)
		if ip == nil {
			continue
		}
		family := ipFamilyFromIP(ip)

		if requestedFamilies[family] {
			// This IP's family is still requested - keep it
			keepIPs = append(keepIPs, ingress.IP)
			haveFamilies[family] = true
		} else {
			// This IP's family is no longer requested - mark for release
			excessIPs = append(excessIPs, ingress.IP)
		}
	}

	// Determine which requested families don't have addresses yet
	for family := range requestedFamilies {
		if !haveFamilies[family] {
			missingFamilies = append(missingFamilies, family)
		}
	}

	return missingFamilies, excessIPs, keepIPs
}

// isMultiPoolService determines if a service should use multi-pool allocation
// by checking the service annotation first, then the pool's default.
func (c *controller) isMultiPoolService(st *allocatorState, svc *v1.Service) bool {
	// Check the annotation first - it overrides everything
	if ann, ok := svc.Annotations[purelbv2.MultiPoolAnnotation]; ok {
		return ann == "true"
	}

	// Resolve the pool the same way Allocate will, so the two cannot
	// disagree about which ServiceGroup this Service belongs to. A denial
	// here is not reported: Allocate reaches the same conclusion and owns
	// the event.
	pool, _, err := st.resolve(svc)
	if err != nil {
		return false
	}
	return pool.MultiPool()
}

// SetBalancer is the main entry point that handles LoadBalancer
// create/change events. It takes a Service and decides what to do
// based on that Service's configuration. It returns a k8s.SyncState
// value - SyncStateSuccess or SyncStateError.
// Note: The allocator ignores EndpointSlices - they are only used by lbnodeagent.
//
// svc comes from the informer cache. Once it shows the addresses this
// allocator last left the Service with, the allocator's own record of them
// goes (ServiceWritten makes the record).
func (c *controller) SetBalancer(svc *v1.Service, eps []*discoveryv1.EndpointSlice) k8s.SyncState {
	c.ips.confirm(svc.Namespace+"/"+svc.Name, ingressAddresses(svc))
	// Before setBalancer changes svc: the series follow what the API
	// server has, and a change this sync writes comes back as an update.
	c.publishAddresses(svc.Namespace+"/"+svc.Name, svc)
	return c.setBalancer(svc, eps)
}

// ServiceWritten records a Service whose addresses SetBalancer changed once
// the change is written to the API server: the record holds them until the
// informer cache shows them (Allocator.unconfirmed), so a pool rebuild
// meanwhile doesn't give them out again. A change that was never written
// isn't recorded, so it can't outlive a later sync that leaves the cache's
// addresses unchanged. G1 only.
func (c *controller) ServiceWritten(was, is *v1.Service) {
	c.ips.changed(is.Namespace+"/"+is.Name, ingressAddresses(was), is)
}

func (c *controller) setBalancer(svc *v1.Service, _ []*discoveryv1.EndpointSlice) k8s.SyncState {
	nsName := svc.Namespace + "/" + svc.Name
	l := log.With(c.logger, "svc", nsName)

	if !c.synced {
		logging.Info(l, "op", "allocateIP", "error", "controller not synced")
		return k8s.SyncStateError
	}
	if !c.ips.egress.Synced() {
		logging.Info(l, "op", "allocateIP", "error", "egress not synced")
		return k8s.SyncStateError
	}

	// If the user has specified an LB class and it's not ours then we
	// ignore the LB.
	if svc.Spec.LoadBalancerClass != nil && *svc.Spec.LoadBalancerClass != purelbv2.ServiceLBClass {
		logging.Debug(l, "op", "setBalancer", "msg", "ignoring, user specified another class", "class", *svc.Spec.LoadBalancerClass)
		return k8s.SyncStateSuccess
	}

	// If we are not configured to be the default announcer then we
	// ignore services with no explicit LoadBalancerClass.
	if !c.isDefault.Load() && svc.Spec.LoadBalancerClass == nil {
		logging.Debug(l, "op", "setBalancer", "msg", "ignoring, no LBClass and not default announcer")
		return k8s.SyncStateSuccess
	}

	// Ensure that the Service has an annotation map (so we can assume
	// it has one later).
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}

	// Clean up re-evaluate annotation if present. The annotation change
	// is what triggers the informer to reprocess this service; we just
	// delete it so it doesn't retrigger on the next sync.
	reEvaluate := svc.Annotations[purelbv2.ReEvaluateAnnotation] == "true"
	if reEvaluate {
		delete(svc.Annotations, purelbv2.ReEvaluateAnnotation)
		logging.Info(l, "op", "setBalancer", "msg", "re-evaluate annotation detected, reprocessing")
	}

	// Load pool snapshot once for this entire processing cycle.
	// All allocator methods use this same snapshot, ensuring a
	// consistent view even if G2 swaps pools mid-cycle.
	st := c.ips.Snapshot()
	pools := st.pools

	if reEvaluate && svc.Spec.Type == v1.ServiceTypeLoadBalancer {
		c.releaseOrphaned(st, svc, l)
	}

	// If the service isn't a LoadBalancer then we might need to clean
	// up. It might have been a load balancer before and the user might
	// have changed it to tell us to release the address
	if svc.Spec.Type != "LoadBalancer" {

		// If it's ours then we need to clean up
		if _, hasAnnotation := svc.Annotations[purelbv2.PoolAnnotation]; hasAnnotation {

			// If it has an address then release it
			if len(svc.Status.LoadBalancer.Ingress) > 0 {
				logging.Info(l, "op", "unassign", "reason", "type is not LoadBalancer", "ingress", svc.Status.LoadBalancer.Ingress)
				c.client.Infof(svc, "AddressReleased", fmt.Sprintf("Service is Type %s, not LoadBalancer", svc.Spec.Type))
				if err := c.ips.Unassign(pools, nsName, svc.Annotations[purelbv2.PoolAnnotation]); err != nil {
					logging.Info(l, "op", "unassign", "error", err)
					return k8s.SyncStateError
				}
				svc.Status.LoadBalancer.Ingress = nil
			}
		}

		// "Un-own" the service. Remove PureLB's Pool annotation so
		// we'll re-allocate if the user flips this service back to a
		// LoadBalancer
		delete(svc.Annotations, purelbv2.PoolAnnotation)

		// It's not a LoadBalancer so there's nothing more for us to do
		return k8s.SyncStateSuccess
	}

	// If the ClusterIP is malformed or not set we can't determine the
	// ipFamily to use.
	clusterIP := net.ParseIP(svc.Spec.ClusterIP)
	if clusterIP == nil {
		logging.Debug(l, "op", "setBalancer", "msg", "no ClusterIP, skipping")
		return k8s.SyncStateSuccess
	}

	// Determine if this is a multi-pool service. We need the pool to check,
	// so look it up from the annotation or default.
	multiPool := c.isMultiPoolService(st, svc)

	// Multi-pool services: if already allocated by us, notify existing IPs
	// and try incremental allocation from any newly available ranges.
	// AssignNextPerRange skips ranges where the service already has an IP,
	// so this is a cheap no-op in steady state.
	if multiPool {
		if len(svc.Status.LoadBalancer.Ingress) > 0 && svc.Annotations[purelbv2.BrandAnnotation] == purelbv2.Brand {
			// Populate first, as Allocate does: after a pool rebuild the
			// new pools know only what has been replayed into them, and an
			// address another Service or an egress holds would look free.
			c.ips.populateFromExisting(st)
			if err := c.ips.NotifyExisting(pools, svc); err != nil {
				logging.Info(l, "op", "notifyExisting", "error", err, "ingress", svc.Status.LoadBalancer.Ingress)
			}
			added, err := c.ips.IncrementalMultiPool(st, svc)
			if err != nil {
				// Surface the refusal. This path used to log only, which
				// made a rejected multi-pool request indistinguishable from
				// a steady-state no-op in both events and metrics.
				logging.Info(l, "op", "incrementalMultiPool", "error", err)
				c.client.Errorf(svc, "AllocationFailed", "Incremental multi-pool allocation refused for %q: %s", nsName, err)
			}
			if added {
				logging.Info(l, "op", "incrementalMultiPool", "msg", "allocated from new ranges")
			}
			return k8s.SyncStateSuccess
		}
		// New multi-pool service — fall through to Allocate
	} else {
		// Non-multi-pool: analyze IP family transitions as before
		missingFamilies, excessIPs, keepIPs := analyzeIPFamilyTransition(svc)

		// Check if the service already has addresses
		if len(svc.Status.LoadBalancer.Ingress) > 0 {
			logging.Debug(l, "op", "setBalancer", "msg", "hasIngress", "ingress", svc.Status.LoadBalancer.Ingress,
				"missingFamilies", missingFamilies, "excessIPs", excessIPs)

			// If it's one of ours, notify the allocator about existing IPs
			// (for database warmup at startup or after config changes)
			if svc.Annotations[purelbv2.BrandAnnotation] == purelbv2.Brand {
				// Populate first, as the multi-pool branch does: after a pool
				// rebuild, notified one Service at a time, the new pools
				// counted up by one per Service, each count a ServiceGroup
				// status write.
				c.ips.populateFromExisting(st)
				if err := c.ips.NotifyExisting(pools, svc); err != nil {
					logging.Info(l, "op", "notifyExisting", "error", err, "ingress", svc.Status.LoadBalancer.Ingress)
				}
			}

			// Handle DualStack → SingleStack transition: release excess IPs
			if len(excessIPs) > 0 {
				logging.Info(l, "op", "ipFamilyTransition", "action", "releaseExcess", "excessIPs", excessIPs)

				// Release the excess IPs from the pool. The pool named by the
				// Service is passed as a fallback for external pools, whose
				// addresses cannot be found by address (SidecarPool.Contains
				// is false) -- without it the address would be dropped from
				// .status while the external IPAM still held it.
				if err := c.ips.ReleaseIPs(pools, nsName, excessIPs, svc.Annotations[purelbv2.PoolAnnotation]); err != nil {
					logging.Info(l, "op", "releaseExcess", "error", err)
					c.client.Errorf(svc, "ReleaseFailed",
						"Failed to release addresses after IP family transition: %s", err)
					// Continue anyway - we'll update the ingress to remove them
				}

				// Update ingress to only keep the IPs that match requested families
				ipModeVIP := v1.LoadBalancerIPModeVIP
				svc.Status.LoadBalancer.Ingress = nil
				for _, ipStr := range keepIPs {
					svc.Status.LoadBalancer.Ingress = append(svc.Status.LoadBalancer.Ingress,
						v1.LoadBalancerIngress{IP: ipStr, IPMode: &ipModeVIP})
				}
				c.client.Infof(svc, "AddressReleased", "Released addresses no longer needed after IP family transition: %v", excessIPs)
			}

			// If no families are missing, we're done
			if len(missingFamilies) == 0 {
				return k8s.SyncStateSuccess
			}

			// Handle SingleStack → DualStack transition: allocate missing families
			logging.Info(l, "op", "ipFamilyTransition", "action", "allocateMissing", "missingFamilies", missingFamilies)
		}
	}

	if err := c.ips.Allocate(st, svc); err != nil {
		logging.Info(l, "op", "allocateIP", "error", err, "msg", "IP allocation failed")
		c.client.Errorf(svc, "AllocationFailed", "Failed to allocate IP for %q: %s", nsName, err)
		recordAllocationFailure(st, svc, err)

		// Requeue only what retrying can fix. A pool that is exhausted, a
		// namespace boundary, a sharing conflict or a malformed address will
		// fail identically forever, and requeuing those spins the goroutine
		// that allocates every address in the cluster. A sidecar that is
		// down or timing out is the opposite: the Service is correct and
		// only the moment was wrong, and without a requeue it stays pending
		// until some unrelated event happens to re-enqueue it. The work
		// queue's rate limiter caps the backoff, and Forget resets it on the
		// next success, so even a permanently dead sidecar settles into
		// occasional retries rather than a spin.
		if isRetryableAllocationErr(err) {
			return k8s.SyncStateError
		}
		return k8s.SyncStateSuccess
	}

	// Mark the service as ours only after successful allocation.
	// Setting this before Allocate would persist a "half-owned" service
	// (branded but no IP) on allocation failure, causing duplicate IP
	// assignments after allocator restart.
	svc.Annotations[purelbv2.BrandAnnotation] = purelbv2.Brand

	return k8s.SyncStateSuccess
}

// releaseOrphaned is re-evaluate's move to the Service's current pools:
// every address in .status that no pool of the Service's ServiceGroup
// contains (the group's ranges changed, or the Service names another
// group) is released and dropped from .status, so the rest of SetBalancer
// allocates its family again. Left out: an address the Service pins
// (DesiredAddressAnnotation or spec.loadBalancerIP), which is the
// user's to change; and a group of an external IPAM, whose pools can't
// say which addresses they hold. An address shared with other Services
// moves for this Service only.
func (c *controller) releaseOrphaned(st *allocatorState, svc *v1.Service, l log.Logger) {
	if len(svc.Status.LoadBalancer.Ingress) == 0 || svc.Annotations[purelbv2.BrandAnnotation] != purelbv2.Brand {
		return
	}
	if _, pinned := svc.Annotations[purelbv2.DesiredAddressAnnotation]; pinned || svc.Spec.LoadBalancerIP != "" {
		return
	}
	pool, _, err := st.resolve(svc)
	if err != nil {
		logging.Info(l, "op", "reEvaluate", "error", err, "msg", "no ServiceGroup to move to; addresses kept")
		return
	}
	if _, external := pool.(*SidecarPool); external {
		logging.Debug(l, "op", "reEvaluate", "pool", pool.String(), "msg", "external IPAM pool: addresses kept")
		return
	}
	// Replay existing Services first, as Allocate would: a replay after
	// the release would record the cached, unchanged copy of this Service
	// in the pool it is leaving, and its old address would stay taken.
	c.ips.populateFromExisting(st)
	var orphaned []string
	kept := svc.Status.LoadBalancer.Ingress[:0:0]
	for _, in := range svc.Status.LoadBalancer.Ingress {
		if ip := net.ParseIP(in.IP); ip != nil && !pool.Contains(ip) {
			orphaned = append(orphaned, in.IP)
			continue
		}
		kept = append(kept, in)
	}
	if len(orphaned) == 0 {
		return
	}
	nsName := svc.Namespace + "/" + svc.Name
	logging.Info(l, "op", "reEvaluate", "released", orphaned, "pool", pool.String(), "msg", "addresses outside the Service's pools released")
	if err := c.ips.ReleaseIPs(st.pools, nsName, orphaned, svc.Annotations[purelbv2.PoolAnnotation]); err != nil {
		logging.Info(l, "op", "reEvaluate", "error", err)
		c.client.Errorf(svc, "ReleaseFailed", "Failed to release addresses outside pool %s: %s", pool, err)
	}
	svc.Status.LoadBalancer.Ingress = kept
	c.client.Infof(svc, "AddressReleased", "Re-evaluate: released %v, outside pool %s; allocating again", orphaned, pool)
}
