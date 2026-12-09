---
title: "How PureLB Works"
description: "PureLB components, data flow, and how they integrate with Kubernetes."
weight: 10
aliases: ["/docs/overview/architecture/"]
---

PureLB consists of three components that work together with the Kubernetes API server:

* **Allocator.** A single-replica Deployment that watches for LoadBalancer Services and allocates IP addresses from configured pools. It also allocates [egress](#egress) addresses and their port slices.

* **LBNodeAgent.** A DaemonSet running on every node that configures Linux networking to announce allocated addresses. When BGP is enabled, each LBNodeAgent pod includes a **k8gobgp** sidecar that advertises routes to upstream routers. With the [address guard]({{< relref "/docs/configuration/address-guard" >}}) configured, the agent also filters traffic to LoadBalancer addresses down to their Service ports. With egress enabled, it programs the egress datapath.

* **purelb-cni.** A DaemonSet, installed with egress (the `install-<version>.yaml` manifest includes it; the `-noegress` manifest doesn't, and Helm adds it only with `egress.enabled=true`), that keeps PureLB's CNI plugin chained into each node's CNI configuration. The plugin holds a pod an egress policy selects until its egress is ready. It does nothing until an LBNodeAgent enables egress.

[Kubernetes `kube-proxy`](https://kubernetes.io/docs/reference/command-line-tools-reference/kube-proxy/) is not part of PureLB but plays an important role: once PureLB attracts external traffic to a node, kube-proxy's nftables rules forward it to the correct pods within the cluster.

> [!NOTE]
> _Think of PureLB as **attracting packets** to allocated addresses, with kube-proxy forwarding those packets within the cluster via the pod network._

## Data Flow: LoadBalancer Services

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

### Step by Step

1. A user creates a Service with `type: LoadBalancer`.
2. The **Allocator** sees the new Service, selects a [ServiceGroup]({{< relref "/docs/configuration/service-groups" >}}) pool, and allocates an IP address. It writes the address to the Service's `.status.loadBalancer.ingress` and sets the `purelb.io/allocated-by` annotation.
3. The **LBNodeAgents** see the updated Service. For [local addresses]({{< relref "/docs/concepts/address-types#local-addresses" >}}), the [election system]({{< relref "/docs/concepts/election" >}}) picks a single winner node; for [remote addresses]({{< relref "/docs/concepts/address-types#remote-addresses" >}}), all nodes participate.
4. The winning node(s) configure Linux networking using netlink: adding the IP to the physical interface (local) or dummy interface (remote), and optionally sending Gratuitous ARP.
5. **kube-proxy** independently sees the Service and configures nftables rules to forward traffic arriving at the LoadBalancer address to the correct backend pods.

## Egress

[Egress]({{< relref "/docs/configuration/egress-policies" >}}) gives selected pods a stable source address from a PureLB pool. It runs on the same allocator and agents, plus purelb-cni, and is idle until an LBNodeAgent enables it.

{{< mermaid >}}
graph LR
    User["User creates<br/>Egress / ClusterEgress"] --> API["Kubernetes<br/>API Server"]
    API --> Alloc["Allocator"]
    Alloc -->|"Allocates address<br/>and port slices"| API
    API --> LBN["LBNodeAgents"]
    LBN -->|"Programs the datapath,<br/>places the address"| Node["Nodes"]
    CNI["purelb-cni plugin"] -->|"Holds a selected pod<br/>until it is ready"| Node
    Node -->|"Direct, or Geneve tunnel<br/>to the address's holder"| Out["External<br/>destination"]
{{< /mermaid >}}

### Step by Step

1. An administrator enables egress on an [LBNodeAgent]({{< relref "/docs/configuration/lbnodeagent" >}}) (`spec.egress.enabled`) and allows it on a [ServiceGroup]({{< relref "/docs/configuration/service-groups" >}}) (`spec.egress.allowed`). A user creates an `Egress` in their namespace, or an administrator a cluster-scoped `ClusterEgress`.
2. The **Allocator** checks the policy against what its ServiceGroup allows, allocates its addresses like LoadBalancer addresses, and gives each node with selected pods its own *slices*: ranges of the address's source ports. It records these in `EgressEndpoints`, `EgressAddress` and each node's `EgressNodeState`, and reports the policy's conditions in its status.
3. The **LBNodeAgents** place the address. On a local pool, one node holds it, chosen by the same [election]({{< relref "/docs/concepts/election" >}}) as a LoadBalancer address. On a routed pool, every live node matching the group's `announcerNodeSelector` advertises it through BGP.
4. On each node with selected pods, the agent programs a datapath stage, chosen per node by a probe: the **netfilter stage** (tags pods in eBPF, translates in nft) or the **eBPF stage** (translates in eBPF on the NIC). Selected traffic is translated to the address and the node's slice. It leaves directly when the node holds the address, and otherwise through a Geneve tunnel to a node that does. Replies come back by slice.
5. When a selected pod starts, the **purelb-cni** plugin holds it until its slice and classifier are ready, up to 25 seconds. Until then the policy's `failurePolicy` decides: `FailClosed` drops the pod's traffic leaving the cluster, `FailOpen` lets it leave from the pod's own address.
6. Each agent reports its node's acknowledgements, claims and capability in its `EgressNodeState` status.

### purelb-cni and the Node Agent

`purelb-cni` runs the same image as the LBNodeAgent: one binary that takes a role from how it is started.

Started as | Role | Runs in
-----------|------|--------
`lbnodeagent` | The node agent | The `lbnodeagent` DaemonSet
`lbnodeagent cni-install` | The installer | The `purelb-cni` DaemonSet
`purelb-egress` | The CNI plugin | Copied into the node's CNI bin directory by the installer; the container runtime runs it at every pod start

One image keeps the plugin on each node at the agent's version.

The work is split between two DaemonSets to separate privileges. Whatever writes the CNI directories places code the runtime runs as root at every pod start, so the pod that does it has no Kubernetes API credentials. The agent, which has them, can't write the CNI directories.

DaemonSet | Kubernetes API token | Writes the CNI directories
----------|----------------------|---------------------------
`lbnodeagent` | Yes | No
`purelb-cni` | No | Yes

They share only files on the node. The agent writes `/var/lib/purelb/cni-desired.json` to ask for the plugin. The installer installs it, keeps it in the CNI's configuration list, adding it back when the CNI rewrites the list, and reports what it finds in `/run/purelb/cni-status.json`. If the CNI keeps undoing its change, the installer stops and reports it rather than fight. At each pod start the plugin asks the agent, over `/run/purelb/egress.sock`, whether to hold the pod.

Cilium rewrites its own configuration, so on Cilium the plugin is added through Cilium's configuration instead ([Cilium]({{< relref "/docs/configuration/egress-policies#cilium" >}})). For the window at boot before the plugin is chained, see [Pods and the CNI]({{< relref "/docs/configuration/egress-policies#pods-and-the-cni" >}}).

## Custom Resource Definitions

PureLB uses CRDs for all configuration:

CRD | API Group | Scope | Purpose
----|-----------|-------|--------
ServiceGroup | `purelb.io/v2` | Namespaced | Defines IP address pools (local, remote, or external IPAM), and whether they may serve egress
LBNodeAgent | `purelb.io/v2` | Namespaced | Configures node agent behavior (interfaces, GARP, address lifetime, address guard, egress)
BGPConfiguration | `bgp.purelb.io/v1` | Namespaced | Configures k8gobgp BGP peering (when BGP is enabled)
BGPNodeStatus | `bgp.purelb.io/v1` | Cluster | Per-node BGP status (written by k8gobgp, read-only)
Egress | `purelb.io/v2` | Namespaced | An egress policy: which pods, which destinations, which ServiceGroup
ClusterEgress | `purelb.io/v2` | Cluster | An administrator's egress policy: also selects namespaces, and ranks above every Egress
EgressEndpoints | `purelb.io/v2` | Namespaced | One policy address and its slices. Written by the allocator; read by the nodes announcing the address
EgressAddress | `purelb.io/v2` | Namespaced | One egress address, without its slices, for every egress node. Written by the allocator
EgressMembers | `purelb.io/v2` | Namespaced | One policy's selected pods per node. Written and read by the allocator
EgressNodeState | `purelb.io/v2` | Cluster | One per node: the allocator writes the node's slices in `spec`, the node's agent its state in `status`

`EgressEndpoints`, `EgressAddress`, `EgressMembers` and `EgressNodeState` are PureLB's own. Don't edit them.

## Namespace

All PureLB components run in the `purelb-system` namespace.

ServiceGroups and LBNodeAgents are namespaced resources. **As of v0.17.0, PureLB reads ServiceGroups only from its own install namespace** — one created elsewhere is ignored entirely. LBNodeAgents are still read from every namespace.

`Egress` policies live in the namespaces of the pods they select; `ClusterEgress` and `EgressNodeState` are cluster-scoped. PureLB writes `EgressEndpoints`, `EgressAddress` and `EgressMembers` in its own namespace. A ServiceGroup's `spec.egress.tenancy` bounds what the namespaces using it may do with egress.

Restrict `create` and `patch` on `servicegroups.purelb.io` to cluster administrators: a ServiceGroup defines cluster-wide address ranges and which namespaces may draw from them, so the ability to write one is the real tenancy boundary.

## Security

Component | Runs As | Capabilities | Network
----------|---------|-------------|--------
Allocator | Non-root (UID 65534), read-only filesystem | None | Cluster-internal only
LBNodeAgent | Root (required for netlink) | `NET_ADMIN`, `NET_RAW`, `BPF` (for the [address guard](../../configuration/address-guard/) and egress) | Host network
k8gobgp | Root (required for BGP port 179) | `NET_ADMIN`, `NET_BIND_SERVICE`, `NET_RAW` | Host network
purelb-cni | Root (UID 0), read-only filesystem, no privilege escalation, no service account token | None (all dropped) | Host network

With egress installed, the LBNodeAgent also mounts `/sys/fs/bpf`, `/sys/fs/cgroup`, `/var/lib/purelb` and `/run/purelb` from the host. purelb-cni mounts the node's CNI directories (`/etc/cni/net.d`, `/opt/cni/bin`) to install and chain its plugin, plus `/var/lib/purelb` and `/run/purelb`. It has no Kubernetes API credentials.

With egress installed, the allocator may patch Nodes, to set the `purelb.io/egress-capable` label. A ValidatingAdmissionPolicy, `purelb-egress-node-label`, limits it to that: it rejects any change the allocator makes to a Node other than setting that label to `"true"` or removing it.
