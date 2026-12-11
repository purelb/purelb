---
title: "Egress"
description: "How pods share an egress address, how their traffic reaches the node that holds it, and how PureLB fits around your CNI."
weight: 40
---

{{< badge style="info" title="Egress" value="beta" >}}

Without egress, a pod's traffic leaves the cluster from its node's address, so it arrives from whichever node the pod happens to run on. Egress gives the pods a policy selects a **stable source address from a PureLB pool**, so an external firewall, partner or API can allow one fixed address, IPv4 and IPv6, on local, remote (routed) and external IPAM pools. Egress is beta: its API and behaviour may still change.

## The Parts

- **A policy** chooses the pods and the destinations. An `Egress` lives in the pods' namespace; a `ClusterEgress` is an administrator's policy across namespaces, which outranks every Egress and reaches only the namespaces it names ([ClusterEgress]({{< relref "/docs/configuration/egress-policies#clusteregress" >}})). Traffic to destinations the policy doesn't cover, and traffic inside the cluster, takes the CNI's normal path.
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

## The Tunnel

Pod nodes and the nodes holding an egress address reach each other through a Geneve tunnel. It carries egress traffic between nodes only; traffic inside the cluster and traffic no policy covers never enter it.

### How It Is Made

When egress starts on a node, the node agent creates one Geneve device, `purelb-eg0`. It is a *collect-metadata* device: it has no fixed remote end, so one device serves every other node, and PureLB's eBPF programs set each packet's destination node as it is sent.

- **Endpoints.** A node's tunnel addresses are its Node's first InternalIP of each family, which it publishes in its EgressNodeState. The outer packet uses the inner packet's family when both nodes have it, otherwise the family they share: between nodes with IPv4 InternalIPs only, IPv6 egress traffic crosses the tunnel inside IPv4.
- **Port.** UDP 6082 by default (`spec.egress.tunnelPort` on the LBNodeAgent). It must differ from your CNI's own Geneve or VXLAN port.
- **Encapsulation.** `spec.egress.tunnelEncapsulation`: `Auto` (the default) makes an L3 device, which carries IP packets without an inner Ethernet header, where the kernel supports it, and an L2 device otherwise. Every node must agree. In L2 mode each node has a fixed MAC address derived from its node ID, so the device needs no ARP.
- **Restarts.** A restarted agent keeps a `purelb-eg0` that already matches, with its programs attached, and replaces one that doesn't.

```sh
kubectl get egressnodestates -o custom-columns=NODE:.metadata.name,TUNNEL:.status.capability.tunnelEncapsulation,IPV4:.status.capability.underlay.ipv4,IPV6:.status.capability.underlay.ipv6
```
```
NODE     TUNNEL   IPV4            IPV6
node-1   L3       198.51.100.11   <none>
node-2   L3       198.51.100.12   <none>
node-3   L3       198.51.100.13   <none>
node-4   L3       198.51.100.14   <none>
node-5   L3       198.51.100.15   <none>
```
```sh
ip -d link show purelb-eg0     # on a node
```
```
14: purelb-eg0: <POINTOPOINT,NOARP,UP,LOWER_UP> mtu 65465 qdisc noqueue state UNKNOWN mode DEFAULT group default
    link/none  promiscuity 0 allmulti 0 minmtu 68 maxmtu 65465
    geneve external id 0 ttl auto dstport 6082 udp6zerocsumrx innerprotoinherit ...
```

`external` is the collect-metadata mode, and `innerprotoinherit` is L3.

### Into the Tunnel: the Pod Node

1. The stage translates the pod's packet to the egress address and a port in the node's slice, and marks it with its *slot*: one (policy, address) pair on this node.
2. Each slot has a routing rule (preference 90) that chooses where its packets go:
   - this node holds the address: the address's pool interface table, or `main` for a remote pool. The packet leaves directly;
   - other nodes hold it: table 7700, whose default route is `purelb-eg0`;
   - no other holder is available: table 7799, which refuses the packet.

   Table 7700 sends the cluster's networks and every node's tunnel address back to `main`, so only traffic leaving the cluster enters the tunnel.
3. On its way out of `purelb-eg0`, an eBPF program (`pl_steer`) picks one of the address's holders by the flow's hash, so every packet of a flow, fragments included, goes to the same node. It sets the tunnel's destination to that node's tunnel address, and the kernel encapsulates the packet and sends it from this node's own.

```sh
ip rule        # on a pod node
```
```
80:	from all fwmark 0x80/0xff lookup 7800
90:	from all fwmark 0x1/0xff lookup 7700
90:	from all fwmark 0x2/0xff lookup 7700
90:	from all fwmark 0x3/0xff lookup main
90:	from all fwmark 0x5/0xff lookup main
```
```sh
ip route show table 7700
```
```
default dev purelb-eg0 mtu 1464
throw 169.254.0.0/16
throw 10.244.0.0/24
throw 10.244.1.0/24
throw 10.244.2.0/24
throw 10.244.3.0/24
throw 10.244.5.0/24
throw 10.96.0.0/16
throw 198.51.100.11
throw 198.51.100.12
throw 198.51.100.13
throw 198.51.100.14
throw 198.51.100.15
throw 224.0.0.0/4
throw 255.255.255.255
```

Here slots 1 and 2 are tunnelled to other nodes, and slots 3 and 5 belong to remote-pool addresses this node advertises itself. The IPv6 rules and table are the same, and the tunnel route carries the path MTU.

### Out of the Tunnel: the Holder

1. `purelb-eg0` takes the Geneve header off. An eBPF program (`pl_announce`) on the device checks the inner packet: its source must be an egress address this node holds, and its port must lie in the sending node's slice. It then sends the packet out of the address's pool interface. Anything else is dropped as forged.
2. The reply comes back to a holder: for a remote pool, to whichever advertiser the router picks. `pl_announce`, which also runs on the node's uplinks behind the address guard, reads the destination port, finds the node whose slice the port is in, and sends the reply back through `purelb-eg0` to it, or up the local stack when the pod is on this node.
3. On the pod's node, `pl_announce` on `purelb-eg0` passes the reply up with the reply mark (`0x80`). Its rule (preference 80, table 7800) keeps the kernel's reverse-path check pointing back into the tunnel, and the stage reverses the translation and delivers the reply to the pod.

### What Guards It

- The tunnel port accepts packets only from the nodes, and only at their tunnel addresses. Host processes and hostNetwork pods can't send to it; only the datapath can. Tunnel packets bypass conntrack.
- A holder forwards only inner packets whose port is in the sending node's slice, so one node can't send as another.
- Every 10 seconds each node probes every other egress-capable node through the tunnel, in each family they share. A node that hasn't answered for 3 intervals is unreachable: for a remote-pool address, pod nodes stop sending to an advertiser that can't be reached while another one remains.

The tunnel adds 36 bytes over an IPv4 underlay and 56 over IPv6, plus 14 in L2 mode. PureLB clamps TCP MSS and answers oversize packets so the path MTU works ([MTU]({{< relref "/docs/configuration/egress-cnis#mtu" >}})). The tunnel isn't encrypted, even where the CNI encrypts traffic between nodes ([Encryption]({{< relref "/docs/configuration/egress-cnis#encryption" >}})).

## The Datapath: Two Stages

CNIs send pod traffic out in different ways, so each node runs one of two stages, chosen by a probe when the first selected pod starts on it:

- **The netfilter stage**, where the CNI hands pod traffic to the host's forward path: PureLB tags the selected pods' devices in eBPF and translates the traffic in nftables, with conntrack.
- **The eBPF stage**, where the CNI sends pod traffic past netfilter (Cilium with eBPF host routing, Calico eBPF without `natOutgoing`): PureLB translates it in eBPF on the NIC, with its own NAT table.

Nodes of one cluster can run different stages when their CNI configuration differs. `kubectl get egressnodestates` shows each node's stage; `Unprobed` means no selected pod has started there yet. [Egress and Your CNI]({{< relref "/docs/configuration/egress-cnis" >}}) lists which stage each tested CNI uses.

## Starting Pods: the CNI Plugin

A selected pod must not send anything before its egress is ready, or its first packets would leave from the wrong address. PureLB chains a small CNI plugin, `purelb-egress`, after your CNI. When the container runtime starts a pod, the plugin asks the node agent whether a policy selects it, and if so holds the pod until its slice and classifier are in place, up to 25 seconds.

The policy's `failurePolicy` decides what happens while egress isn't ready:

- `FailClosed` (the default) drops the pod's connections to the destinations its policy takes. Its other traffic is never held. A pod doesn't start on a node that can't run egress.
- `FailOpen` lets those connections leave as they would without egress.

[When egress isn't ready]({{< relref "/docs/configuration/egress-policies#when-egress-isnt-ready" >}}) has the details, including a policy with no address in a family.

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
