---
title: "PureLB"
type: docs
---

# PureLB

**Stable addresses for bare-metal Kubernetes, in both directions.** PureLB gives LoadBalancer Services addresses that clients outside the cluster reach, and gives selected pods a fixed source address when they reach out. Both come from the same address pools, are placed with standard Linux networking, and are announced on the local network or by BGP.

**[GitHub](https://github.com/purelb/purelb)** | **[#purelb-users on Kubernetes Slack](https://kubernetes.slack.com/messages/purelb-users)** | **[Sponsor on GitHub](https://github.com/sponsors/purelb)**

{{% columns %}}
- ### Traffic in: LoadBalancer Services
  Create a Service with `type: LoadBalancer` and PureLB allocates it an address from a pool, adds it to a node, and announces it. On the nodes' own subnet a single elected node answers for it; on a remote (routed) pool every node advertises it to your routers by BGP, which spread the traffic across them.

  [Your first LoadBalancer Service →]({{< relref "/docs/getting-started/first-service" >}})

- ### Traffic out: Egress {{< badge style="info" value="beta" >}}
  Write an Egress policy and the pods it selects leave the cluster from an address of the pool, not from whichever node they run on, so a partner's firewall or an external API can allow one fixed address. Any node's pods can use it: their traffic is tunnelled to the node that holds it.

  [Your first Egress →]({{< relref "/docs/getting-started/first-egress" >}})
{{% /columns %}}

## Features

**Addresses**

* [Local and remote pools]({{< relref "/docs/concepts/address-types" >}}): local addresses go on a node's own interface for same-subnet access; remote (routed) addresses go on a dummy interface on every node and are advertised by BGP.
* [Multi-subnet local addresses]({{< relref "/docs/concepts/address-types#multi-subnet-local-addresses" >}}): one Service gets a local address on every subnet of the cluster, with no routing.
* [IPv4, IPv6 and dual-stack]({{< relref "/docs/configuration/service-groups#dual-stack" >}}) everywhere: LoadBalancer Services and egress alike.
* [External IPAM]({{< relref "/docs/configuration/external-ipam" >}}): take addresses from your IPAM system (Infoblox, Netbox or your own) through a sidecar.
* [Namespace-scoped pools]({{< relref "/docs/configuration/service-groups#restricting-a-servicegroup-to-namespaces" >}}): each tenant draws from its own pools, as a default or an enforced boundary.

**Traffic in**

* [Integrated BGP]({{< relref "/docs/configuration/bgp" >}}): ships k8gobgp as a sidecar, with BFD, so no external routing software is needed.
* [Address guard]({{< relref "/docs/configuration/address-guard" >}}): only a Service's ports reach its address, so host services such as sshd and the kubelet don't answer on it.
* [Fast failover]({{< relref "/docs/concepts/election" >}}): a Lease-based election moves a local address in seconds, announced with Gratuitous ARP and unsolicited Neighbor Advertisements.
* `LoadBalancerClass` support, so PureLB can run alongside other load-balancer controllers.

**Traffic out**

* [Egress policies]({{< relref "/docs/configuration/egress-policies" >}}) per namespace, and cluster-wide `ClusterEgress` policies for administrators.
* [One shared address, one address per pod, or the Service's own address]({{< relref "/docs/configuration/egress-policies#how-pods-share-the-address" >}}).
* Works with [the common CNIs]({{< relref "/docs/configuration/egress-cnis" >}}): Flannel, Calico, Cilium, Antrea, Canal and kube-router.

**Operations**

* [kubectl-purelb]({{< relref "/docs/operations/kubectl-plugin" >}}): pools, services, election, BGP, egress tracing, and a support bundle for bug reports.
* [Prometheus metrics and alerts]({{< relref "/docs/operations/monitoring" >}}) for pools, elections, BGP, the address guard and egress, and [Grafana dashboards]({{< relref "/docs/operations/monitoring#grafana-dashboards" >}}) for [load balancing]({{< relref "/docs/operations/monitoring#load-balancing-dashboard" >}}) and [egress]({{< relref "/docs/operations/monitoring#egress-dashboards" >}}).
* [CRD-based configuration]({{< relref "/docs/reference/crd-reference" >}}), validated by the API server.

## Get Started

{{% steps %}}
1. ## Check the prerequisites
   [Prerequisites]({{< relref "/docs/getting-started/prerequisites" >}}): Kubernetes, kernel and network requirements, for load balancing and for egress.

2. ## Install PureLB
   [Install]({{< relref "/docs/getting-started/install" >}}) with a manifest or with Helm.

3. ## Expose a Service
   [Your first LoadBalancer Service]({{< relref "/docs/getting-started/first-service" >}}).

4. ## Give pods a fixed source address
   [Your first Egress]({{< relref "/docs/getting-started/first-egress" >}}).
{{% /steps %}}

New to PureLB? [How PureLB Works]({{< relref "/docs/concepts/architecture" >}}) explains the parts and how traffic flows, in and out.
