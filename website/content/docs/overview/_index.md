---
title: "Overview"
description: "How PureLB works: architecture, address types, and election system."
weight: 10
---

PureLB is a load-balancer orchestrator for Kubernetes clusters. It allocates IP addresses from configured pools and configures Linux networking to announce them, making your LoadBalancer Services reachable from outside the cluster. It can also filter traffic to those addresses down to their Service ports ([address guard]({{< relref "/docs/configuration/address-guard" >}})), and give selected pods a stable source address from the same pools ([egress]({{< relref "/docs/configuration/egress" >}})).

This section explains how PureLB works:

* [Architecture](architecture) -- The Allocator, LBNodeAgent and purelb-cni components, how they interact with the Kubernetes API, the role of kube-proxy, and how egress flows.
* [Address Types](address-types) -- Local addresses (same subnet), remote addresses (routed via BGP), external IPAM, and egress addresses.
* [Election System](election) -- How PureLB uses Kubernetes Leases to elect which node announces each local address, LoadBalancer or egress.
