---
title: "PureLB"
type: docs
---

# PureLB

PureLB is a Kubernetes [Service LoadBalancer](https://kubernetes.io/docs/concepts/services-networking/service/#loadbalancer) for bare metal deployments. It allocates IP addresses from configured pools, uses standard Linux networking and optionally BGP to announce them, giving your services external reachability.

**[GitHub](https://github.com/purelb/purelb)** | **[#purelb-users on Kubernetes Slack](https://kubernetes.slack.com/messages/purelb-users)** | **[Sponsor on GitHub](https://github.com/sponsors/purelb)**

## Features

* **Local and Remote Addresses.**
[Local addresses]({{< relref "/docs/overview/address-types#local-addresses" >}}) are added to host interfaces for same-subnet access. [Remote addresses]({{< relref "/docs/overview/address-types#remote-addresses" >}}) are added to a dummy interface and advertised via BGP for routed topologies.

* **Multi-Subnet Local Addresses.**
[Multi-pool allocation]({{< relref "/docs/overview/address-types#multi-subnet-local-addresses" >}}) gives a single service local addresses on every subnet in your cluster, making it reachable from all network segments without routing.

* **Address Lifetime Control.**
[Non-permanent address lifetimes]({{< relref "/docs/configuration/lbnodeagent#address-lifetime" >}}) prevent conflicts with Flannel, DHCP, and other systems that inspect address flags to select a node's primary IP.

* **Integrated BGP Routing.**
Ships with [k8gobgp]({{< relref "/docs/configuration/bgp" >}}) as a sidecar, providing BGP route advertisement with no external routing software required.

* **Dual-Stack IPv4 and IPv6.**
Full support for IPv4, IPv6, and [dual-stack]({{< relref "/docs/configuration/service-groups#dual-stack" >}}) deployments.

* **Address Guard.**
The [address guard]({{< relref "/docs/configuration/address-guard" >}}) filters traffic to LoadBalancer addresses down to their Service ports, so host services such as sshd or the kubelet aren't reachable on them.

* **Egress (beta).**
[Egress]({{< relref "/docs/configuration/egress" >}}) gives selected pods a stable source address from a PureLB pool, on local, routed and external pools, IPv4 and IPv6, so an external firewall or partner can allow one fixed address.

* **Namespace-Scoped ServiceGroups.**
A ServiceGroup can [serve chosen namespaces]({{< relref "/docs/configuration/service-groups#restricting-a-servicegroup-to-namespaces" >}}), as a default or as an enforced boundary, so each tenant draws from its own pools.

* **CRD-Based Configuration.**
Configured using [Custom Resource Definitions]({{< relref "/docs/configuration" >}}) with schema validation.

* **External IPAM Integration.**
Delegates allocation to an external IPAM system (Netbox, Infoblox, or your own) through a [sidecar]({{< relref "/docs/configuration/external-ipam" >}}).

* **Prometheus Metrics.**
Built-in [metrics]({{< relref "/docs/operations/monitoring" >}}) for pool utilization, election health, and node agent activity.

* **kubectl Plugin.**
The [kubectl-purelb]({{< relref "/docs/operations/kubectl-plugin" >}}) plugin provides operational visibility: pool status, election state, BGP sessions, and troubleshooting.

* **Multiple LoadBalancer Controllers.**
Implements `LoadBalancerClass` so PureLB can coexist with other load balancer controllers.

* **GARP Support.**
Configurable [Gratuitous ARP]({{< relref "/docs/configuration/lbnodeagent#garp-configuration" >}}) for EVPN/VXLAN environments.

## Get Started

1. [Prerequisites]({{< relref "/docs/installation/prerequisites" >}})
2. [Install PureLB]({{< relref "/docs/installation/manifest" >}})
3. [Create your first LoadBalancer Service]({{< relref "/docs/installation/first-service" >}})
