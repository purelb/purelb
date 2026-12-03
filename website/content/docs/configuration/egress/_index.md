---
title: "Egress"
description: "Give pods a stable source address from a PureLB pool, on local, routed and external pools, IPv4 and IPv6."
weight: 55
---

Egress gives selected pods a stable source address from a PureLB pool. An external firewall, partner or API can then allow a fixed address instead of every node's.

The address is allocated and placed like a LoadBalancer address. The pod's node translates selected traffic to it, using a range of source ports (a *slice*) of its own. Traffic leaves directly when that node holds the address, and otherwise through a Geneve tunnel to a node that does. Replies come back by slice, with no per-flow state on the holder.

Egress is idle until an LBNodeAgent enables it. With it off on a node, nothing changes there: no tunnel, nft table, routing rules, pins or egress informers, and the CNI configuration isn't touched.

> [!WARNING]
> **Egress is beta.** Its API and behaviour may still change. It makes the promises in [What egress promises](#what-egress-promises), on the CNIs marked Tested in [CNIs](#cnis), within its [Known limits](#known-limits).

## What egress promises

Each promise is proven by a test in the egress end-to-end suite (`test/e2e/py/tests/test_egress.py` unless named), run on each Tested CNI.

Promise | Test
---|---
A selected pod's traffic leaving the cluster comes from its policy's address, in every affinity mode, on local and routed pools, IPv4 and IPv6. | `test_every_usage_mode_leaves_from_its_address`, `test_pod_traffic_leaves_from_its_slice`
A new `FailClosed` pod's first packets leave from the egress address, never from its own. | `test_a_new_pods_first_packets_leave_as_egress`
Connections into a selected pod, and their replies, keep their addresses. | `test_flows_into_a_selected_pod_keep_their_addresses`
One node holds a local address, and a new holder announces it (GARP, unsolicited NA), including after an IPv6 link flap. | `test_local_addresses_placed_on_the_holder`, `test_takeover_is_announced_on_the_wire`, `test_an_ipv6_holder_link_flap_moves_its_address`
Every ready advertiser matching `announcerNodeSelector` advertises a routed address, one path per node. | `test_routed_addresses_one_path_per_node`, `test_routed_advertisers_follow_their_selector`
Nothing else uses an egress address: no Service answers on it, a hostNetwork pod can't send from it, a pod can't spoof its source, and forged Geneve is refused. | `test_no_service_answers_on_an_egress_address`, `test_a_host_network_pod_cannot_use_an_egress_address`, `test_a_pod_cannot_spoof_its_source`, `test_forged_geneve_is_refused`
Established flows survive an agent restart, a rolling update, an allocator outage and a CNI restart. | `test_flows_survive_an_agent_restart`, `test_flows_survive_a_rolling_update`, `test_flows_and_holders_outlive_the_allocator`, `test_a_cni_restart_keeps_flows_and_the_chain`
A crashed holder or advertiser is replaced, a node cut off from the API withdraws its routes, an agent gone past its addresses' lifetime gives them up, and a node IP swap is followed. | `test_a_crashed_holder_and_advertiser`, `test_an_api_partition_withdraws_routed_advertising`, `test_an_agent_gone_past_its_addresses_lifetime`, `test_a_node_ip_swap`
TCP SYNs are clamped to the path MTU, and multicast and broadcast never leave as egress. | `test_syns_are_clamped_to_the_slots_path_mtu`, `test_multicast_and_broadcast_never_leave_as_egress`
A `serviceRef` policy follows its Service, and static pods are selected like any pod. | `test_a_service_ref_follows_its_service`, `test_a_static_pod_leaves_from_its_address`
A deleted pod's flows are reset, and a rebooted node's pods leave unclassified only if they start in the CNI boot window (see Known limits). | `test_deleted_pods_flows_are_reset_and_drained`, `test_a_rebooted_nodes_pod_never_leaves_unclassified`
A blocked tunnel port, a duplicate address and a blocked forward path are reported, and a mark byte another rule uses is given up. | `test_blocked_tunnel_port_is_reported`, `test_duplicate_address_is_reported_not_fought`, `test_forward_blocked_is_reported`, `test_mark_byte_moves_off_a_used_byte`
The plugin is chained on every node, and an address removed by hand comes back. | `test_cni_plugin_chained_on_every_node`, `test_removed_address_comes_back`
Turning egress off removes all of it, turning it on rebuilds it, and the break-glass cleanup removes it from a node. | `test_disable_removes_everything_and_enable_rebuilds`
A forgotten uninstall never stops pods starting, the snapshot decides while no agent answers, and a downgrade is refused while a node is programmed. | `test_a_forgotten_uninstall_never_bricks_the_node`, `test_the_snapshot_decides_while_no_agent_answers`, `test_a_downgrade_is_refused_while_a_node_is_programmed`
With no node enabling egress, LoadBalancer Services work as without it. | `test_egress_leaves_no_trace_while_no_node_enables_it` (`test_local_remaining.py`) and the LoadBalancer suite run with egress installed

## Requirements

- Kubernetes 1.31 or newer, for every PureLB install.
- A Linux kernel with [CVE-2025-40183](https://nvd.nist.gov/vuln/detail/CVE-2025-40183) fixed: 6.6.113+, 6.12.54+, 6.17.4+, 6.18+, or a distribution backport. Older kernels leak memory on every tunnelled packet. A kernel older than 6.6 reports `DatapathCompatible=False KernelTooOld`.
- The tunnel port (`tunnelPort`, UDP) open between nodes. It must differ from the CNI's own Geneve port.
- `net.ipv4.conf.all.forwarding=1`, and for IPv6 `net.ipv6.conf.all.forwarding=1`. `arp_announce=2` on the interfaces local pools use.
- The node agent's capabilities stay `NET_ADMIN`, `NET_RAW` and `BPF`. Egress adds hostPaths for `/sys/fs/bpf`, `/var/lib/purelb` and `/run/purelb`. The agent pins its programs in `/sys/fs/bpf/purelb`, which it creates only where bpffs is mounted; on a node without bpffs it runs without pins, so a restarted agent detaches and attaches its programs again. Egress also adds a token-less `purelb-cni` DaemonSet, which owns the CNI directories. On RKE2 and k3s set its paths in the chart's values.

`kubectl purelb validate --live` checks these on each node.

### MTU

Tunnelled traffic carries 36 more bytes over an IPv4 underlay and 56 over IPv6, plus 14 in L2 mode. Prefer an underlay MTU that much larger than the pool interface's, so full-size packets fit. Where you can't, PureLB computes the path MTU, clamps TCP MSS on both paths, and answers oversize packets with an ICMP error.

A packet too big for the path that may not be fragmented (IPv6, or IPv4 with DF) is answered with an ICMP error. An IPv4 datagram without DF is fragmented by the netfilter stage, but the eBPF stage can't fragment: one longer than its pool interface's MTU is dropped and counted under reason `too_big` in `purelb_egress_datapath_packets_total`. Give pool interfaces the default route's MTU (`kubectl purelb validate --live` warns where one is smaller). Across an IPv6-only underlay, an IPv4 datagram without DF longer than the tunnel MTU can't be carried on either stage: a reply is dropped and counted `too_big`, and the kernel drops a pod's datagram on the eBPF stage, uncounted.

## Enabling it

Install egress: Helm installs it only with `--set egress.enabled=true` (off by default); the `install-<version>.yaml` manifest includes it. Then enable it on the nodes, allow it on a ServiceGroup, and create a policy:

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: default
  namespace: purelb-system
spec:
  egress:
    enabled: true
---
apiVersion: purelb.io/v2
kind: ServiceGroup
metadata:
  name: default
  namespace: purelb-system
spec:
  egress:
    allowed: true
  # ... your pools
---
apiVersion: purelb.io/v2
kind: Egress
metadata:
  name: sip
  namespace: voice
spec:
  serviceGroup: default
  podSelector:
    matchLabels:
      app: sip
  ipFamilyPolicy: PreferDualStack
  failurePolicy: FailClosed
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
```

Destinations inside the cluster's own networks (pods, Services, nodes and the API server) never use egress. PureLB finds these from each Node's `podCIDRs` and the node's routes. Add ranges it can't see to `spec.egress.podNetworks` on the LBNodeAgent, and destinations to leave alone to `excludedNetworks`.

A `ClusterEgress` is the same policy, cluster-scoped, for an administrator. It selects namespaces as well as pods and ranks above every `Egress`.

### Failure policy

While a selected pod's egress isn't ready, `FailClosed` drops its traffic leaving the cluster and `FailOpen` lets it leave from the pod's own address. The plugin waits up to 25 seconds for the pod's slice before letting it start. A `FailClosed` pod doesn't start at all on a node that can't run egress, or while a node's first selected pods wait for its eBPF stage: the CNI plugin fails its ADD and kubelet retries.

A `serviceRef` policy selects the pods its Service's selector selects. When the Service loses its selector, stops being a LoadBalancer or is deleted, the policy reports why (`Contained=False` with `ServiceHasNoSelector`, `ServiceNotLoadBalancer` or `ServiceNotFound`) and selects no pods, so their traffic leaves as unselected traffic does, under `FailClosed` too. A failure policy covers pods a policy selects; whoever can change the Service can change which pods it selects. A Service sharing key isn't scoped to a namespace, so a Service can share another namespace's Service address; a `serviceRef` to such a Service is refused (`Allocated=False ServiceAddressShared`), since its pods would send from the other namespace's address.

### Addresses and ports

`affinity.mode` | What pods share
---|---
`Hash` (default) | One address, with each node given its own slices of source ports. Protocols without ports aren't supported on it.
`PerPod` | One address per StatefulSet ordinal (`identity: StatefulSetOrdinal`), with every port and protocol. Conntrack helpers need this mode.
`Inherit` | The address of the Service in `serviceRef`, placed wherever the Service's is. The Service keeps owning the address, and its ports keep working. The group must set `allowSharedServiceAddress`.

`ports.sliceSize` sets the ports per slice: 64 to 16,384, a power of two. An address has floor((65536 - 1024) / sliceSize) slices, less any reserved and Service ports, and less slices still draining (at most 5 minutes). `ports.reserved` keeps a pod's own source port on the address.

## Local and routed pools

On a **local** pool, one node holds the address, chosen by the same Lease election as a LoadBalancer address. Set `preferPodNodes` to prefer nodes with pods using it.

On a **routed** pool, every live node matching `announcerNodeSelector` advertises the address through BGP and serves its replies. With the pool's `aggregation` shorter than a host route, every one of them advertises the pool's aggregate and serves every address in it. Set `announcerNodeSelector` to the nodes that peer.

Pod nodes send routed traffic only to advertisers that are ready. A node marks its Lease `purelb.io/egress-ready: "true"` once its routed addresses are in place, so an agent that has just restarted gets no traffic until it can forward it. A node whose address guard stands down removes the mark while its routed addresses are withdrawn. A node cut off from the API server comes back unmarked, and is marked again once its addresses are placed.

The mark doesn't wait for BGP. If your router filters by reverse path in strict mode, traffic through a restarted advertiser is dropped from the time it is marked until its BGP session is back, typically a few seconds. This happens only when no other advertiser reaches the router on the same interface. Loose reverse-path filtering doesn't drop it, and neither does a second advertiser on each router interface.

Enable BFD on the BGP neighbors for faster failover on routed pools. Without it, a failed node's route is withdrawn when BGP notices, in about 8 to 9 seconds at the timers tested.

## CNIs

PureLB finds out how each node's traffic flows with a probe, and runs one of two stages. The CNI plugin sends the probe from the first selected pod to start after the agent does. Where the selected pods were already running when a policy selected them, the agent sends it on a running pod's behalf, so creating an `Egress` for an existing workload works the same way. On netkit devices (Cilium's netkit mode) the agent can't, so a running pod a `FailClosed` policy selects is held until a selected pod starts on that node and probes.

- The **netfilter stage** tags pods in eBPF and translates in nft, where the pod's traffic reaches the host's forward path.
- The **eBPF stage** translates in eBPF on the NIC with PureLB's own NAT table, where the CNI redirects pod traffic past netfilter.

Tested means the egress suite passed on a cluster running that CNI in that mode. Any other CNI, or mode, is untested.

CNI | Stage | Status
---|---|---
Flannel | Netfilter | Tested
Calico, iptables or nftables dataplane | Netfilter | Tested
Calico eBPF, `natOutgoing` on | Netfilter, by source address | Tested
Calico eBPF, `natOutgoing` off | eBPF | Tested
Cilium, legacy host routing | Netfilter, by source address | Tested
Cilium, eBPF host routing, veth | eBPF | Tested
Cilium, eBPF host routing, netkit | eBPF | Tested
Antrea | Netfilter | Tested
Canal | Netfilter | Tested
kube-router | Netfilter | Tested

### Cilium

Cilium owns its CNI configuration and rewrites it, so `purelb-cni` can't add the plugin. Add it through Cilium's own configuration: a ConfigMap holding Cilium's conflist with PureLB's plugin appended, named by Cilium's Helm `cni.configMap`. It is coupled to Cilium's version. **Enable egress before `cni.configMap` names the plugin**, or no pod can start: the plugin fails ADD while there is no agent for it to ask.

### Calico

- On the eBPF dataplane, the selected pods' pools on a node must share `natOutgoing`. A node that can't translate reports `NATOutgoingRequired`.
- On the eBPF dataplane Calico's own rules use two of the four mark bytes egress can take, and the `portmap` plugin's hostPort rules a third, so only the default `0x000000ff` may be free. If another rule then uses it, the node keeps it and reports `MarkConflict` (its log says no other byte is free).
- Calico's IPv6 node-address autodetection must not pick PureLB's addresses: see [Calico node addresses](../../installation/prerequisites/#calico-node-addresses).
- Calico's BGP and k8gobgp both want port 179. Either turn off Calico's BGP and use VXLAN, or don't use PureLB's BGP there (local pools only).

## What the eBPF stage doesn't do

- SCTP on a slice address: `ProtocolUnsupported`. PerPod addresses carry it.
- Conntrack helpers: `HelpersUnsupported`.
- Its flows aren't in `conntrack -L`, and `flowLog` is off there. `kubectl purelb egress dump` shows its NAT flow count.

## Conntrack helpers

`helpers` (FTP, SIP, H323) work on PerPod addresses. Each needs the kernel's `nf_conntrack_<h>`, loaded on demand, and `nf_nat_<h>`, which nothing loads for you: add it to your node's module list. H.323 is IPv4 only. A helper that can't run reports `HelpersUnsupported`.

## Flow log

`spec.egress.flowLog: true` on the LBNodeAgent logs each flow's start and end at Info (`op=egressFlow`). Byte and packet counts need `net.netfilter.nf_conntrack_acct=1`, and durations `nf_conntrack_timestamp=1`; the agent doesn't change either. With `nf_conntrack_events=2`, a flow created before the log started has no end event.

## Tenancy

`spec.egress.tenancy` on a ServiceGroup limits what namespaces can do: `maxEgressesPerNamespace`, `priorityCeiling` and `allowClusterEgress`. `statusDetail: Redacted` hides nodes and holders from a policy's status (no policy's status lists each node's slices: they're in the address's EgressEndpoints), sends events naming nodes to the PureLB namespace, and leaves the group's addresses out of per-address metrics. `onRevocation` says what happens when a policy stops being allowed. `maxEgressesPerNamespace` counts policies, not addresses: a `PerPod` policy takes one address per replica.

## Encryption

Egress's tunnel doesn't go through WireGuard or IPsec between nodes. A node that encrypts reports `UnderlayEncrypted=False UnderlayUnencrypted`, and egress keeps working. Keep this in mind if pod traffic must stay encrypted until it leaves the cluster.

## Turning it off

Set `spec.egress.enabled: false` on the LBNodeAgent. Each node removes the CNI chain entry, the plugin, its programs and pins, nft table, rules and tunnel, resetting egress's flows. The chart's pre-delete hook does this at uninstall, and waits for every node.

If a node can't finish, for instance because its agent is gone:

- `kubectl purelb egress cleanup --node <node>` removes egress from it, running a privileged pod there.
- `kubectl purelb egress release-finalizers <namespace/name>` frees a policy stuck deleting without the allocator. It skips quarantine and any external IPAM's release.

A forgotten uninstall doesn't brick a node: once the snapshot is older than `snapshotMaxAge` (1 h by default) and no agent answers, the plugin lets pods start.

Downgrading is refused by the chart while a node reports programmed egress. A manifest install, or a downgrade to 0.16.x, can't refuse: disable egress first.

## Known limits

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
