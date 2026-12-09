---
title: "How PureLB Works"
description: "PureLB's components, and how traffic flows in to LoadBalancer Services and out from egress policies."
weight: 10
aliases: ["/docs/overview/architecture/"]
---

PureLB manages addresses from pools you define, in two directions:

- **Traffic in.** A LoadBalancer Service gets an address that clients outside the cluster connect to.
- **Traffic out.** An [egress]({{< relref "/docs/concepts/egress" >}}) policy gives the pods it selects an address their traffic leaves the cluster from.

Both are allocated from the same pools and placed on nodes with standard Linux networking: on a node's own interface for addresses on the nodes' subnet, or on a dummy interface and advertised by BGP for routed addresses.

{{< mermaid >}}
graph LR
    Client["Client"] -->|"to 192.0.2.10"| NodeA["Node holding<br/>192.0.2.10"]
    NodeA -->|"kube-proxy"| Pod1["Service's pods"]
    Pod2["Selected pods"] -->|"from their node,<br/>tunnelled if needed"| NodeB["Node holding<br/>192.0.2.11"]
    NodeB -->|"from 192.0.2.11"| Partner["External<br/>destination"]
{{< /mermaid >}}

## Components

PureLB has three components, all in the `purelb-system` namespace:

* **Allocator.** A single-replica Deployment. It watches LoadBalancer Services and egress policies, allocates their addresses from the [ServiceGroups]({{< relref "/docs/configuration/service-groups" >}})' pools, and for egress gives each node its share of an address's source ports.

* **LBNodeAgent.** A DaemonSet: one node agent on every node. It places addresses on the node's interfaces, and the agents agree among themselves, through an [election]({{< relref "/docs/concepts/election" >}}), which node holds each local address. With BGP installed, each pod also runs **k8gobgp**, which advertises routed addresses to your routers. With the [address guard]({{< relref "/docs/configuration/address-guard" >}}) on, the agent filters traffic to LoadBalancer addresses down to their Service ports. With egress on, it programs the node's egress datapath.

* **purelb-cni.** A DaemonSet installed with egress. It keeps PureLB's CNI plugin chained into each node's CNI configuration, so that a pod an egress policy selects starts only once its egress is ready. It does nothing until an LBNodeAgent turns egress on. [Egress]({{< relref "/docs/concepts/egress#purelb-cni-and-the-node-agent" >}}) explains why it is separate from the node agent.

[kube-proxy](https://kubernetes.io/docs/reference/command-line-tools-reference/kube-proxy/), or a CNI that replaces it, isn't part of PureLB but plays an important role: once PureLB attracts traffic to a node, kube-proxy forwards it to the Service's pods.

> [!NOTE]
> _Think of PureLB as **attracting packets** to addresses. kube-proxy forwards incoming packets to pods; PureLB's egress datapath sends outgoing ones from the right address._

## Traffic In: LoadBalancer Services

{{< mermaid >}}
graph LR
    User["User creates<br/>LoadBalancer Service"] --> API["Kubernetes<br/>API Server"]
    API --> Alloc["Allocator<br/>(watches Services)"]
    Alloc -->|"Allocates IP<br/>from ServiceGroup"| API
    API --> LBN["LBNodeAgent<br/>(watches Services)"]
    LBN -->|"Configures<br/>Linux networking"| Node["Node interfaces<br/>(eth0 / kube-lb0)"]
    API --> KP["kube-proxy<br/>(watches Services)"]
    KP -->|"Configures<br/>nftables rules"| NFT["Packet forwarding<br/>to pods"]
{{< /mermaid >}}

1. A user creates a Service with `type: LoadBalancer`.
2. The **allocator** sees the new Service, selects a [ServiceGroup]({{< relref "/docs/configuration/service-groups" >}}) pool, and allocates an address of each family the Service asks for. It writes them to the Service's `.status.loadBalancer.ingress` and sets the `purelb.io/allocated-by` annotation.
3. The **node agents** see the updated Service. For a [local address]({{< relref "/docs/concepts/address-types#local-addresses" >}}), the [election]({{< relref "/docs/concepts/election" >}}) picks one node on the address's subnet; for a [remote address]({{< relref "/docs/concepts/address-types#remote-addresses" >}}), every node takes part.
4. The chosen nodes add the address with netlink: to the node's interface for a local address, announced with Gratuitous ARP or unsolicited Neighbor Advertisements; to the dummy interface `kube-lb0` for a remote address, which k8gobgp advertises by BGP.
5. **kube-proxy** independently sees the Service and forwards traffic arriving at the address to the Service's pods.

[Your first LoadBalancer Service]({{< relref "/docs/getting-started/first-service" >}}) shows each step on a cluster.

## Traffic Out: Egress

1. An administrator turns egress on in an [LBNodeAgent]({{< relref "/docs/configuration/lbnodeagent#egress" >}}) and allows it on a [ServiceGroup]({{< relref "/docs/configuration/service-groups#egress" >}}).
2. A user creates an [Egress]({{< relref "/docs/configuration/egress-policies" >}}) in their namespace, or an administrator a cluster-wide ClusterEgress, selecting pods and destinations.
3. The **allocator** allocates the policy's addresses from the group's pool, like LoadBalancer addresses, and gives each node with selected pods its own *slice* of each address's source ports.
4. The **node agents** place the address as they would a LoadBalancer address, and on each node with selected pods program the datapath: the pods' traffic to the policy's destinations is translated to the address and a port in the node's slice, and tunnelled to the node holding the address when that is another node.
5. When a selected pod starts, PureLB's **CNI plugin** holds it until its egress is ready.

[Egress]({{< relref "/docs/concepts/egress" >}}) explains each part; [Your first Egress]({{< relref "/docs/getting-started/first-egress" >}}) shows them on a cluster.

## Custom Resources

PureLB is configured with these resources:

Resource | API group | Scope | Purpose
---------|-----------|-------|--------
ServiceGroup | `purelb.io/v2` | Namespaced | Address pools (local, remote or external IPAM), and whether they may serve egress
LBNodeAgent | `purelb.io/v2` | Namespaced | What the node agents do: interfaces, GARP, address lifetimes, address guard, egress
BGPConfiguration | `bgp.purelb.io/v1` | Namespaced | k8gobgp's BGP peering (with BGP installed). Its resource name is `configs.bgp.purelb.io`
Egress | `purelb.io/v2` | Namespaced | An egress policy: which pods, which destinations, which ServiceGroup
ClusterEgress | `purelb.io/v2` | Cluster | An administrator's egress policy: also selects namespaces, and ranks above every Egress

PureLB writes these itself. Read them to see what it is doing; don't edit them:

Resource | API group | Scope | What it holds
---------|-----------|-------|--------------
BGPNodeStatus | `bgp.purelb.io/v1` | Cluster | Each node's BGP sessions, written by k8gobgp
EgressNodeState | `purelb.io/v2` | Cluster | One per node: the allocator writes the node's slices in `spec`, the node's agent its egress state in `status`
EgressAddress | `purelb.io/v2` | Namespaced | One egress address and its state, such as `Quarantined`, without its slices
EgressEndpoints | `purelb.io/v2` | Namespaced | One policy address and its slices, read by the nodes announcing the address
EgressMembers | `purelb.io/v2` | Namespaced | One policy's selected pods per node, for the allocator

## Namespace

All PureLB components run in the `purelb-system` namespace.

ServiceGroups and LBNodeAgents are namespaced resources. **As of v0.17.0, PureLB reads ServiceGroups only from its own install namespace**: one created elsewhere is ignored. LBNodeAgents are still read from every namespace.

`Egress` policies live in the namespaces of the pods they select; `ClusterEgress` and `EgressNodeState` are cluster-scoped. PureLB writes `EgressEndpoints`, `EgressAddress` and `EgressMembers` in its own namespace. A ServiceGroup's `spec.egress.tenancy` bounds what the namespaces using it may do with egress.

Restrict `create` and `patch` on `servicegroups.purelb.io` to cluster administrators: a ServiceGroup defines cluster-wide address ranges and which namespaces may draw from them, so the ability to write one is the real tenancy boundary.

## Security

Component | Runs As | Capabilities | Network
----------|---------|-------------|--------
Allocator | Non-root (UID 65534), read-only filesystem | None | Cluster-internal only
LBNodeAgent | Root (required for netlink) | `NET_ADMIN`, `NET_RAW`, `BPF` (for the [address guard]({{< relref "/docs/configuration/address-guard" >}}) and egress) | Host network
k8gobgp | Root (required for BGP port 179) | `NET_ADMIN`, `NET_BIND_SERVICE`, `NET_RAW` | Host network
purelb-cni | Root (UID 0), read-only filesystem, no privilege escalation, no service account token | None (all dropped) | Host network

With egress installed, the LBNodeAgent also mounts `/sys/fs/bpf`, `/sys/fs/cgroup`, `/var/lib/purelb` and `/run/purelb` from the host. purelb-cni mounts the node's CNI directories (`/etc/cni/net.d`, `/opt/cni/bin`) to install and chain its plugin, plus `/var/lib/purelb` and `/run/purelb`. It has no Kubernetes API credentials.

With egress installed, the allocator may patch Nodes, to set the `purelb.io/egress-capable` label. A ValidatingAdmissionPolicy, `purelb-egress-node-label`, limits it to that: it rejects any change the allocator makes to a Node other than setting that label to `"true"` or removing it.
