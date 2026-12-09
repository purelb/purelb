---
title: "Egress Guarantees and Limits"
description: "What egress guarantees, proven by its end-to-end suite, and its known limits."
weight: 60
---

{{< badge style="info" title="Egress" value="beta" >}}

Check these against your cluster before relying on egress. [Egress and Your CNI]({{< relref "/docs/configuration/egress-cnis" >}}) covers what differs by CNI.

## What Egress Guarantees

Each of these is proven by the egress end-to-end suite on every tested CNI:

- A selected pod's traffic to its policy's destinations leaves from the policy's address, in every affinity mode, on local and remote (routed) pools, over IPv4 and IPv6. A new `FailClosed` pod's first packets leave from it too.
- Connections into a selected pod keep their addresses. Nothing else can use an egress address: no Service answers on it, a hostNetwork pod can't send from it, a pod can't spoof its source, and forged tunnel traffic is refused.
- Established flows survive an agent restart, a rolling update, an allocator outage and a CNI restart. A failed holder or advertiser is replaced.
- A blocked tunnel port, a duplicate address and a blocked forward path are reported, not hidden.
- Turning egress off removes all of it, and with no node enabling it, LoadBalancer Services work as without it.

## Known Limits

### Scale

- A node holds at most 1,024 nodes' tunnel addresses, so egress supports clusters of up to 1,024 nodes, counting every Node with an InternalIP whether or not it runs egress. In a larger cluster egress runs on the first 1,024 Nodes by name; each node past them reports `DatapathCompatible=False` with reason `TooManyNodes` and isn't egress-capable, so its pods are not selected and it holds no egress address.
- The eBPF stage's NAT table holds 32,768 flows per node; a new flow past it is dropped and counted in `purelb_egress_nat_insert_failed_total`.
- A node holds at most 16,384 Service ports across the egress addresses shared with a Service.

### Traffic

- On the eBPF stage, once either side sends a FIN, a flow's translation ends after 10 seconds idle: a half-closed TCP connection quiet for longer breaks. The netfilter stage follows conntrack's timeouts.
- On the eBPF stage, when two CPUs start the same UDP flow at once, the flow can continue from a different source port.
- The first packet sent to a next hop whose neighbour entry (ARP or NDP) isn't resolved yet is lost; the packets after it pass. This hits the eBPF stage's direct path and the holder's relay of tunnelled traffic, once per next hop.
- While a slot's route changes, a few packets can leave by the main routing table with the egress address already applied.
- The L2 tunnel mode over an uplink without an Ethernet header is untested: its tunnel traffic may be dropped while `to_tunnel` still counts it.
- On netkit, if a pod's CNI DEL is missed and its address is given to a new pod within 30 seconds, the new pod can be translated under the old pod's policy until the next full apply.
- On an eBPF-stage node with IPv6 Node addresses, an IPv6 packet with more extension headers than PureLB reads, from a pod no policy selects, isn't checked against the tunnel port. A CNI that masquerades such a packet to the node's address would let a peer accept it as tunnel traffic. None of the tested CNIs does both; where yours might, block pods' UDP to the nodes' addresses on `tunnelPort` with a network policy.

### Pods and the CNI

- At boot a node's CNI can start pods before the plugin is chained: a CNI that rewrites its configuration list when it starts leaves the plugin out until `purelb-cni` adds it back. A FailClosed pod started in that window sends its traffic unclassified, from its own or the node's address, until the agent runs and holds it. Those pods are reported per pod (`EgressSandboxUnrecorded`, `purelb_egress_cni_unrecorded_pods`) and attached. On Antrea this window measured about 7 seconds; on Calico, whose installer rewrites the list at every `calico-node` start, about 25 milliseconds. Enabling egress, and every agent restart, reports each pod that already existed the same way, so the gauge alone can't be alerted on.
- A selected pod starts once its device is tagged. A new pod is tagged on its own, as soon as its CNI ADD names its device; a pod under a `PerPod` policy, one that starts a new combination of policies, or one with a reserved port changes the node's whole plan and waits for a full datapath apply. Every tag costs a tcx attach, which the kernel runs one pod at a time (about 20 ms each). On small nodes (a few vCPUs) a burst of pod starts slows every netlink operation on the node, PureLB's and the CNI's alike; `purelb_egress_datapath_run_duration_seconds` and `purelb_egress_cni_add_duration_seconds` show what a node's bursts cost. Every pod's ADD on an egress node, outside the system namespaces, waits for the agent's queue, which LoadBalancer work shares, even where no policy selects it.
- A pod no policy selects starts without waiting for PureLB's source-address check on its device. Until that is attached, only the CNI's and the node's own checks stop it sending from an address that isn't its own.
- One pod device that fails to attach holds up the node's whole datapath apply, including its acknowledgement of the addresses it holds, until the device attaches or goes. Retries back off from 250 ms to 30 seconds.
- After a failed datapath apply, a selected pod can be started before its steering is in place. Its traffic is dropped, not sent from its own address, until the retry.
- If the CNI rewrites its configuration list twice in quick succession, the plugin's installer can write back the CNI's older version, which stays until the CNI next rewrites it.

### Policies and addresses

- A ServiceGroup that serves egress needs a name of at most 63 characters, without dots. With a longer name, or with dots, egress on it never works and no condition says why.
- `PerPod` addresses are kept or released by StatefulSet ordinal as if ordinals start at 0, whatever `spec.ordinals.start` says.
- An EgressEndpoints left behind by a deleted policy is found at the 10-minute resync, so its address can stay held that long.
- On Calico eBPF, a failed read of Felix's configuration (for example an API server 429) counts as not eBPF, so the `natOutgoing` conditions can flip until the next poll, a minute later.

### Operations

- `purelb_egress_lagging_nodes` for a deleted Egress stays until the allocator restarts, so its alert keeps firing.
- The flow log stops after one read error on its conntrack socket, until the agent restarts.
- Uninstalling while `purelb-cni` is down clears `status.programmed` with the plugin still chained, so the uninstall hook passes. Remove the entry with `kubectl purelb egress cleanup --node <node>`.

See [Monitoring]({{< relref "/docs/operations/monitoring" >}}) for the alerts and their runbooks, and [`kubectl purelb egress`]({{< relref "/docs/reference/kubectl-plugin-reference" >}}#egress-trace) to trace a flow.
