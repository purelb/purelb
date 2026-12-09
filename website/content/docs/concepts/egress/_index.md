---
title: "Egress"
description: "How pods share an egress address, how their traffic reaches the node that holds it, and how PureLB fits around your CNI."
weight: 40
---

{{< badge style="info" title="Egress" value="beta" >}}

Without egress, a pod's traffic leaves the cluster from its node's address, so it arrives from whichever node the pod happens to run on. Egress gives the pods a policy selects a **stable source address from a PureLB pool**, so an external firewall, partner or API can allow one fixed address, IPv4 and IPv6, on local, remote (routed) and external IPAM pools. Egress is beta: its API and behaviour may still change.

## The Parts

- **A policy** chooses the pods and the destinations. An `Egress` lives in the pods' namespace; a `ClusterEgress` is an administrator's policy across namespaces. Traffic to destinations the policy doesn't cover, and traffic inside the cluster, takes the CNI's normal path.
- **An address** of each family, allocated from a ServiceGroup that allows egress, exactly as a LoadBalancer address is. A policy can also use a LoadBalancer Service's own address, or take one address per StatefulSet pod.
- **A holder.** One node holds a local-pool address, chosen by the same [election]({{< relref "/docs/concepts/election" >}}) as a LoadBalancer address. A remote-pool address is advertised by BGP from every node the ServiceGroup's `announcerNodeSelector` allows.
- **Slices.** Pods on many nodes share one address. Each node with selected pods gets its own *slice*: a range of the address's source ports, 4096 ports by default. A node translates its pods' traffic to the address and a port in its slice, so a reply's port says which node it belongs to.

## How a Packet Leaves

On a **local pool**, one node holds the address. Pods on other nodes reach it through a Geneve tunnel between the nodes:

{{< mermaid >}}
graph LR
    subgraph N3["node-3"]
      Pod["Pod<br/>10.244.2.34"] --> T3["Translate to<br/>192.0.2.11, port in<br/>node-3's slice"]
    end
    T3 -->|"Geneve tunnel"| N1
    subgraph N1G["node-1"]
      N1["Holds 192.0.2.11"]
    end
    N1 --> Dest["Destination<br/>203.0.113.10"]
    Dest -.->|"reply to 192.0.2.11:port"| N1
    N1 -.->|"port is in node-3's slice:<br/>tunnel back"| T3
{{< /mermaid >}}

1. The pod sends to a destination the policy covers.
2. Its node translates the packet's source to the egress address and a port in the node's slice.
3. If the node holds the address, the packet leaves directly. Otherwise it goes through the tunnel to the node that does, which sends it on.
4. The reply arrives at the holder. The holder finds the node whose slice the port is in and tunnels the reply there, where it is translated back to the pod.

On a **remote (routed) pool**, every allowed node advertises the address, and your router sends each reply to one of them. Each advertiser relays replies by port the same way, and pod nodes send to advertisers that are ready to forward:

{{< mermaid >}}
graph LR
    Pod["Pod on node-3"] -->|"translated,<br/>tunnelled"| A1["node-1<br/>advertises 10.241.1.5"]
    A1 --> R["Router<br/>(BGP, ECMP)"]
    R --> Dest["Destination"]
    Dest -.-> R
    R -.->|"reply, to any<br/>advertiser"| A2["node-2<br/>advertises 10.241.1.5"]
    A2 -.->|"by port, to node-3"| Pod
{{< /mermaid >}}

The tunnel uses UDP port 6082 by default and carries traffic between nodes only. It adds 36 bytes over an IPv4 underlay and 56 over IPv6; PureLB clamps TCP MSS and answers oversize packets so the path MTU works ([MTU]({{< relref "/docs/configuration/egress-cnis#mtu" >}})).

## The Datapath: Two Stages

CNIs send pod traffic out in different ways, so each node runs one of two stages, chosen by a probe when the first selected pod starts on it:

- **The netfilter stage**, where the CNI hands pod traffic to the host's forward path: PureLB tags the selected pods' devices in eBPF and translates the traffic in nftables, with conntrack.
- **The eBPF stage**, where the CNI sends pod traffic past netfilter (Cilium with eBPF host routing, Calico eBPF without `natOutgoing`): PureLB translates it in eBPF on the NIC, with its own NAT table.

Nodes of one cluster can run different stages when their CNI configuration differs. `kubectl get egressnodestates` shows each node's stage; `Unprobed` means no selected pod has started there yet. [Egress and Your CNI]({{< relref "/docs/configuration/egress-cnis" >}}) lists which stage each tested CNI uses.

## Starting Pods: the CNI Plugin

A selected pod must not send anything before its egress is ready, or its first packets would leave from the wrong address. PureLB chains a small CNI plugin, `purelb-egress`, after your CNI. When the container runtime starts a pod, the plugin asks the node agent whether a policy selects it, and if so holds the pod until its slice and classifier are in place, up to 25 seconds.

The policy's `failurePolicy` decides what happens while egress isn't ready:

- `FailClosed` (the default) drops the pod's traffic leaving the cluster. A pod doesn't start on a node that can't run egress.
- `FailOpen` lets it leave from the pod's own address.

A policy created for pods that are already running applies to them too; nothing needs restarting. (On Cilium's netkit mode the agent can't probe for a running pod, so a running pod a `FailClosed` policy selects is held until a selected pod starts on that node: see [CNIs]({{< relref "/docs/configuration/egress-cnis" >}}).)

### purelb-cni and the Node Agent

`purelb-cni` runs the same image as the node agent: one binary that takes a role from how it is started.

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

Cilium rewrites its own configuration, so on Cilium the plugin is added through Cilium's configuration instead ([Cilium]({{< relref "/docs/configuration/egress-cnis#cilium" >}})).

## Overlapping Policies

When policies select the same pod and destination, the one with the higher `priority` wins: 0 to 999 for an Egress, and 1000 or more for a ClusterEgress, which always ranks above every Egress. The losing policy reports that it was outranked, and lists the pods it lost.

## Status

The allocator reports each policy's state in its conditions (`Allocated`, `Contained`, `Announced`, `DatapathReady` and more), all summed up in `Ready`. Each node's agent reports its own state in its `EgressNodeState`: its stage, its slots and any faults. [Using Egress]({{< relref "/docs/operations/egress" >}}) reads them.

## Next

- [Your First Egress]({{< relref "/docs/getting-started/first-egress" >}}) shows all of this on a cluster.
- [Egress Policies]({{< relref "/docs/configuration/egress-policies" >}}) covers every policy field.
- [Egress Guarantees and Limits]({{< relref "/docs/reference/egress-limits" >}}) lists what egress promises, and its known limits.
- [Monitoring]({{< relref "/docs/operations/monitoring#egress-alerts" >}}) lists the egress alerts and their runbooks, and the [egress dashboards]({{< relref "/docs/operations/monitoring#egress-dashboards" >}}).
