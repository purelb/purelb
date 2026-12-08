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

package main

import (
	"slices"

	"purelb.io/internal/addrguard"
	"purelb.io/internal/egresshook"
	"purelb.io/internal/election"
	"purelb.io/internal/k8s"
	"purelb.io/internal/lbnodeagent"
	"purelb.io/internal/local"
	"purelb.io/internal/logging"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"

	"github.com/go-kit/log"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
)

type controller struct {
	client     k8s.ServiceEvent
	logger     log.Logger
	myNode     string
	announcers []lbnodeagent.Announcer
	// guard is also announcers[0], kept typed for the node agent's
	// fail-closed wiring (StandingDown, SetStandDownHook). nil in tests.
	guard *addrguard.Guard
	// placer is announcers[1], the local announcer, which places egress's
	// addresses (D31).
	placer egresshook.Placer
}

// NewController configures a new controller. If error is non-nil then
// the controller object shouldn't be used. guardEnabled is whether the
// address guard is configured for this node at startup: its program is
// loaded only then.
func NewController(l log.Logger, myNode string, guardEnabled bool, egress egresshook.Agent, replies local.Replies) (*controller, error) {
	guard := addrguard.NewAnnouncer(l, myNode, guardEnabled)
	announcer := local.NewAnnouncer(l, myNode, guard.StandingDown, guard.Withheld, egress, replies)
	con := &controller{
		logger: l,
		myNode: myNode,
		// The address guard comes first: SetBalancer runs the announcers
		// in order, so a VIP's guard rules exist before the local announcer
		// adds the address. DeleteBalancer and Shutdown run them in
		// reverse, so the rules outlive the address. The local announcer
		// asks the guard whether this node must stand down (fail-closed).
		announcers: []lbnodeagent.Announcer{
			guard,
			announcer,
		},
		guard:  guard,
		placer: announcer.(egresshook.Placer),
	}

	return con, nil
}

// SetClient configures this controller and its announcers to use the
// provided client.
func (c *controller) SetClient(client *k8s.Client) {
	c.client = client
	for _, announcer := range c.announcers {
		announcer.SetClient(client)
	}
}

func (c *controller) ServiceChanged(svc *v1.Service, epSlices []*discoveryv1.EndpointSlice) k8s.SyncState {
	nsName := svc.Namespace + "/" + svc.Name

	// If the service isn't a LoadBalancer Type then we might need to
	// clean up. It might have been a load balancer before and the user
	// might have changed it (for example, to NodePort) to tell us to
	// release the address.
	if svc.Spec.Type != "LoadBalancer" && svc.Annotations[purelbv2.BrandAnnotation] == purelbv2.Brand {

		// Remove our annotations in case the user wants the service to be
		// managed by something else
		delete(svc.Annotations, purelbv2.BrandAnnotation)
		delete(svc.Annotations, purelbv2.AnnounceAnnotation)
		delete(svc.Annotations, purelbv2.AnnounceAnnotation+"-IPv4")
		delete(svc.Annotations, purelbv2.AnnounceAnnotation+"-IPv6")
		delete(svc.Annotations, purelbv2.AnnounceAnnotation+"-unknown")

		logging.Info(c.logger, "op", "withdraw", "reason", "notLoadBalancerType", "node", c.myNode, "service", nsName)
		c.DeleteBalancer(nsName, "")

		// This is a "best-effort" operation. If it fails there's not much
		// point in retrying because it's unlikely that anything will
		// change to allow the retry to succeed. We'll just end up
		// spamming the logs.
		return k8s.SyncStateSuccess
	}

	// If the service has no addresses assigned then there's nothing
	// that we can do.
	if len(svc.Status.LoadBalancer.Ingress) < 1 {
		logging.Debug(c.logger, "msg", "noAddressAllocated", "node", c.myNode, "service", nsName)
		return k8s.SyncStateSuccess
	}

	// If we didn't allocate the address then we shouldn't announce it. A
	// Service with no annotations at all was not allocated by us either
	// (indexing a nil map is safe and yields "").
	if svc.Annotations[purelbv2.BrandAnnotation] != purelbv2.Brand {
		logging.Debug(c.logger, "msg", "notAllocatedByPureLB", "node", c.myNode, "service", nsName)
		return k8s.SyncStateSuccess
	}

	// give each announcer a chance to announce
	announceError := k8s.SyncStateSuccess
	for _, announcer := range c.announcers {
		if err := announcer.SetBalancer(svc, epSlices); err != nil {
			logging.Info(c.logger, "op", "setBalancer", "error", err, "msg", "failed to announce service")
			announceError = k8s.SyncStateError
		}
	}

	return announceError
}

// DeleteBalancer deletes any changes that we have made on behalf of
// nsName. nsName must be a namespaced name string, e.g.,
// "purelb/example".
// DeleteBalancer withdraws a deleted Service's addresses. The pool the
// address came from is irrelevant here -- the node agent keys everything on
// the Service name and the addresses it recorded -- so it is accepted to
// satisfy the shared client interface and ignored.
func (c *controller) DeleteBalancer(nsName string, _ string) k8s.SyncState {
	retval := k8s.SyncStateSuccess

	logging.Debug(c.logger, "op", "deleteBalancer", "name", nsName)

	for _, announcer := range slices.Backward(c.announcers) {
		if err := announcer.DeleteBalancer(nsName, "cluster event", nil); err != nil {
			logging.Info(c.logger, "op", "deleteBalancer", "error", err, "msg", "failed to clear balancer state")
			retval = k8s.SyncStateError
		}
	}

	return retval
}

func (c *controller) SetConfig(cfg *purelbv2.Config) k8s.SyncState {
	retval := k8s.SyncStateReprocessAll

	for _, announcer := range c.announcers {
		if err := announcer.SetConfig(cfg); err != nil {
			logging.Info(c.logger, "op", "setConfig", "error", err)
			retval = k8s.SyncStateError
		}
	}

	return retval
}

func (c *controller) SetElection(election *election.Election) {
	for _, announcer := range c.announcers {
		announcer.SetElection(election)
	}
}

func (c *controller) Shutdown() {
	for _, announcer := range slices.Backward(c.announcers) {
		announcer.Shutdown()
	}
}

// withdrawer is an announcer that can withdraw every address it holds
// without shutting down. The guard is not one: its rules outlive the
// addresses until the process exits.
type withdrawer interface {
	WithdrawAll()
}

// WithdrawAll withdraws every announced address, in reverse announcer
// order as Shutdown does, before the lease is deleted at shutdown. Only
// call it once the service sync goroutine has stopped.
func (c *controller) WithdrawAll() {
	for _, announcer := range slices.Backward(c.announcers) {
		if w, ok := announcer.(withdrawer); ok {
			w.WithdrawAll()
		}
	}
}
