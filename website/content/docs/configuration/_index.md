---
title: "Configuration"
description: "Configure PureLB's address pools, node agents, egress policies, BGP, the address guard and external IPAM."
weight: 30
---

PureLB is configured with custom resources. ServiceGroups, LBNodeAgents and BGPConfigurations live in PureLB's namespace (`purelb-system`); Egress policies live in your applications' namespaces.

* [ServiceGroups](service-groups) -- Address pools: local, remote or external IPAM, and whether they may serve egress.
* [LBNodeAgent](lbnodeagent) -- What each node does: interface selection, GARP, address lifetimes, reply routing, and turning egress on.
* [Egress Policies](egress-policies) -- Egress and ClusterEgress: which pods, which destinations, which address.
* [Egress and Your CNI](egress-cnis) -- Which CNIs egress is tested on, and what each needs.
* [BGP Routing](bgp) -- k8gobgp peering, to advertise remote addresses.
* [Address Guard](address-guard) -- Let only Service ports reach LoadBalancer addresses.
* [External IPAM](external-ipam) -- Take addresses from an external IPAM system through a sidecar.
