---
title: "Egress Policies"
description: "Configure egress: give selected pods a stable source address from a PureLB pool."
weight: 30
aliases: ["/docs/configuration/egress/"]
---

Egress gives selected pods a stable source address from a PureLB pool, so an external firewall, partner or API can allow one fixed address instead of every node's. It works on local and routed pools, and pools from an external IPAM, over IPv4 and IPv6.

Three resources configure it:

1. An **LBNodeAgent** turns egress on for its nodes ([Step 1](#step-1-enable-egress-on-nodes)).
2. A **ServiceGroup** lets its pools serve egress, and sets what policies using it may do ([Step 2](#step-2-allow-egress-on-a-servicegroup)).
3. An **Egress** policy, in an application's namespace, chooses pods, destinations and the address ([Step 3](#step-3-write-an-egress-policy)). A **ClusterEgress** does the same across namespaces, for an administrator ([ClusterEgress](#clusteregress)).

Once it is configured, [Using Egress]({{< relref "/docs/operations/egress" >}}) shows how to check a policy and its traffic.

> [!NOTE]
> **Egress is beta.** Its API and behaviour may still change. Check the [Platform Notes](#platform-notes) and [Known Limits](#known-limits) for your cluster before relying on it.

**How it works.** The address is allocated and placed like a LoadBalancer address. Each node with selected pods gets its own range of the address's source ports, a *slice*, and translates the pods' traffic to the address and a port in its slice. Traffic leaves directly when the node holds the address, and otherwise through a Geneve tunnel to a node that does. Replies come back to the right node by their port.

## Before You Start

### Install

The `install-<version>.yaml` manifest includes egress; the `-noegress` and `-nobgp` manifests leave it out. Helm installs it only with `--set egress.enabled=true`.

Installed, egress does nothing until an LBNodeAgent enables it: no tunnel, nft table, routing rules or BPF programs, and the node's CNI configuration isn't touched.

### Node requirements

- A Linux kernel with [CVE-2025-40183](https://nvd.nist.gov/vuln/detail/CVE-2025-40183) fixed: 6.6.113+, 6.12.54+, 6.17.4+, 6.18+, or a distribution backport. Older kernels leak memory on every tunnelled packet. A kernel older than 6.6 reports `DatapathCompatible=False KernelTooOld`.
- `net.ipv4.conf.all.forwarding=1`, and for IPv6 `net.ipv6.conf.all.forwarding=1`.
- `arp_announce=2` on the interfaces local pools use.
- The tunnel port (UDP 6082 by default) open between nodes.
- A CNI from the [tested list](#cnis). Cilium needs [one extra step](#cilium).

`kubectl purelb validate --live` checks these on each node.

## Step 1: Enable Egress on Nodes

Set `spec.egress.enabled` on the LBNodeAgent:

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: default
  namespace: purelb-system
spec:
  local:
    localInterface: default
  egress:
    enabled: true
```

or patch the one you have:

```sh
kubectl -n purelb-system patch lbnodeagent default --type merge -p '{"spec":{"egress":{"enabled":true}}}'
```

Each node applies it without a restart. Check that every node can run egress:

```sh
kubectl get egressnodestates
kubectl purelb validate --live
```

```
NAME     STAGE       READY   SLOTS   AGE
node-1   Unprobed    True    0       5m
node-2   Netfilter   True    3       5m
```

`READY` is the node's `DatapathReady` condition. `STAGE` is how the node translates its pods' traffic, which it learns from a probe when the first selected pod starts there:

Stage | Meaning
------|--------
`Unprobed` | No selected pod has started on the node since its agent started. Normal on a node without egress pods.
`Netfilter` | The pods' traffic reaches the host's netfilter, which translates it.
`EBPF` | The CNI sends pod traffic past netfilter, so PureLB translates it in eBPF on the NIC.

Nodes of one cluster can differ, when the CNI's configuration differs between them (see [CNIs](#cnis)).

To enable egress on only some nodes, add an LBNodeAgent that selects them and carries only `egress`. A node takes its `local` settings and its `egress` settings each from the first matching LBNodeAgent that has them, so these nodes keep the catch-all's `local` block:

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: egress-nodes
  namespace: purelb-system
spec:
  nodeSelector:
    matchLabels:
      egress: "true"
  egress:
    enabled: true
```

See [Node Selection]({{< relref "/docs/configuration/lbnodeagent#node-selection-nodeselector" >}}) for labelling nodes and for precedence.

### Node settings

All are optional; the defaults suit most clusters.

Field | Default | What it does
------|---------|-------------
`enabled` | `false` | Turns egress on. `false` leaves the node exactly as without egress.
`tunnelPort` | `6082` | The UDP port of the Geneve tunnel between nodes. It must differ from the CNI's own Geneve port.
`tunnelEncapsulation` | `Auto` | `L3` or `L2` tunnelling. `Auto` uses L3 where the kernel supports it, else L2. Every node must agree.
`podNetworks` | none | Pod ranges PureLB can't discover. It reads each Node's `podCIDRs` and the node's routes; add any others here. Traffic to cluster networks never uses egress.
`excludedNetworks` | none | Destinations egress always leaves alone, on top of the cluster's own networks.
`reservedClusterSlots` | `0` | Slots kept for ClusterEgress policies. A node has 127 slots, one for each policy address with pods on the node.
`markField` | unset | The byte of the packet and conntrack marks egress uses. Unset, each node starts at `0x000000ff` and moves to a free byte if its other rules use that one. Set, it never moves, and a node whose rules use it reports `MarkConflict`.
`flowLog` | `false` | Logs each flow's start and end at Info (`op=egressFlow`), on netfilter-stage nodes. See [Flow log](#flow-log).
`snapshotMaxAge` | `1h` | How long the CNI plugin trusts the agent's last snapshot while the agent is down, from `1m` to `720h`. Past it, new pods start without egress, so a node whose agent is gone for good still starts pods.

## Step 2: Allow Egress on a ServiceGroup

A policy draws its address from a ServiceGroup that allows egress. You can allow it on an existing group, or keep egress addresses in a group of their own:

```yaml
apiVersion: purelb.io/v2
kind: ServiceGroup
metadata:
  name: egress
  namespace: purelb-system
spec:
  local:
    v4pools:
    - subnet: 192.0.2.0/24
      pool: 192.0.2.10-192.0.2.19
      aggregation: default
    v6pools:
    - subnet: 2001:db8::/64
      pool: 2001:db8::10-2001:db8::1f
      aggregation: default
  egress:
    allowed: true
```

The group's name must be at most 63 characters, without dots, or egress on it never works.

Setting `allowed` back to `false` refuses new policies and withdraws the ones using the group.

### What policies may use

Field | Default | What it does
------|---------|-------------
`allowed` | `false` | Lets the group serve egress.
`affinityModes` | `[Hash, PerPod, Inherit]` | The [affinity modes](#how-pods-share-the-address) policies may use.
`allowSharedServiceAddress` | `false` | Lets a policy use a LoadBalancer Service's address (`serviceRef`).
`helpers` | none | The [conntrack helpers](#conntrack-helpers) policies may request: `SIP`, `FTP`, `H323`.

### Where the address is placed

Field | Default | What it does
------|---------|-------------
`announcerNodeSelector` | every egress node | The nodes that may hold (local pools) or advertise (routed pools) the group's egress addresses.
`preferPodNodes` | `false` | On local pools, prefer a node that has pods using the address.

On a **local** pool, one node holds the address, chosen by the same Lease election as a LoadBalancer address. Pods on other nodes reach it through the tunnel.

On a **routed** pool, every live node matching `announcerNodeSelector` advertises the address through BGP and serves its replies. With the pool's `aggregation` shorter than a host route, every one of them advertises the pool's aggregate and serves every address in it. Set `announcerNodeSelector` to the nodes that peer.

Pod nodes send routed traffic only to advertisers that are ready. A node marks its Lease `purelb.io/egress-ready: "true"` once its routed addresses are in place, so an agent that has just restarted gets no traffic until it can forward it. A node whose address guard stands down removes the mark while its routed addresses are withdrawn. A node cut off from the API server comes back unmarked, and is marked again once its addresses are placed.

The mark doesn't wait for BGP. If your router filters by reverse path in strict mode, traffic through a restarted advertiser is dropped from the time it is marked until its BGP session is back, typically a few seconds. This happens only when no other advertiser reaches the router on the same interface. Loose reverse-path filtering doesn't drop it, and neither does a second advertiser on each router interface.

Enable BFD on the BGP neighbors for faster failover on routed pools. Without it, a failed node's route is withdrawn when BGP notices, in about 8 to 9 seconds at the timers tested.

### Ports and address reuse

Field | Default | What it does
------|---------|-------------
`sliceSize` | `4096` | Source ports in each node's slice: 64 to 16,384, a power of two. A policy can override it.
`reserveSlices` | `4` | Unassigned slices each address keeps ready for nodes that gain pods, from 0 to 64.
`releaseQuarantine` | `1h` | How long a released egress address is held before it is reused, from `0s` to `720h`.

### Tenancy

`spec.egress.tenancy` limits what the namespaces using the group may do:

Field | Default | What it does
------|---------|-------------
`maxEgressesPerNamespace` | unlimited | The most Egress policies a namespace may have. It counts policies, not addresses: a `PerPod` policy takes one address per replica.
`priorityCeiling` | `999` | The highest priority an Egress may have. A higher one runs at the ceiling and reports `Contained=False PriorityClamped`.
`allowClusterEgress` | `true` | Lets ClusterEgress policies use the group.
`statusDetail` | `Full` | `Redacted` hides nodes and holders from a policy's status, sends events naming nodes to the PureLB namespace, and leaves the group's addresses out of per-address metrics.
`onRevocation` | `Withdraw` | What happens when a policy breaks the group's limits (a mode, helper or quota it doesn't allow): `Withdraw` stops its egress, `RetainUntilDelete` keeps it running until the policy is deleted. Setting `allowed: false`, or a namespace the group doesn't serve, always withdraws.

To limit which namespaces may use a group at all, use the group's `namespaces` ([Restricting a ServiceGroup to namespaces]({{< relref "/docs/configuration/service-groups#restricting-a-servicegroup-to-namespaces" >}})).

## Step 3: Write an Egress Policy

An Egress lives in the namespace of the pods it selects. This one sends the `client` pods' connections to a partner's SFTP server from the `egress` group's address:

```yaml
apiVersion: purelb.io/v2
kind: Egress
metadata:
  name: partner-sftp
  namespace: shop
spec:
  serviceGroup: egress
  podSelector:
    matchLabels:
      app: client
  destinations:
    include:
    - cidrs: ["203.0.113.10/32", "2001:db8:ffff::10/128"]
      ports:
      - protocol: TCP
        port: 22
```

Everything else takes its default: one address per family (`PreferDualStack`), shared by the pods through port slices (`Hash`), with `FailClosed` while egress isn't ready. The sections below cover each choice.

### Choosing pods

Field | What it does
------|-------------
`podSelector` | Selects pods in the policy's namespace. `{}` selects every pod.
`serviceRef.name` | Selects the pods a LoadBalancer Service in the namespace selects, and by default uses the Service's own address (see [Inherit](#how-pods-share-the-address)). The policy uses the Service's ServiceGroup, which must allow egress and set `allowSharedServiceAddress`; `serviceGroup` is ignored. `podSelector` is required unless `serviceRef` is set.
`optOut` | `Allowed` (default): a pod annotated `purelb.io/egress: "false"` is left out. `Denied`: the annotation is ignored.

A `serviceRef` policy follows its Service. When the Service loses its selector, stops being a LoadBalancer or is deleted, the policy reports why (`Contained=False` with `ServiceHasNoSelector`, `ServiceNotLoadBalancer` or `ServiceNotFound`) and selects no pods, so their traffic leaves as unselected traffic does, under `FailClosed` too. A Service whose address is shared with another namespace's Service can't be used (`Allocated=False ServiceAddressShared`), since its pods would send from the other namespace's address.

Pods on the host network are never selected. A policy lists the pods it matches but leaves out in its status, with the reason (see [Using Egress]({{< relref "/docs/operations/egress#checking-a-policy" >}})).

### Choosing traffic

`destinations` says which traffic leaves from the egress address. A destination matching an `include` entry and no `exclude` entry uses egress. Each entry has `cidrs` and, optionally, `ports` (a `protocol` of `TCP`, `UDP` or `SCTP`, a `port`, and an `endPort` for a range); without `ports`, every protocol and port matches.

```yaml
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
    exclude:
    - cidrs: ["198.51.100.0/24"]
      ports:
      - protocol: UDP
        port: 53
```

Destinations inside the cluster (pods, Services, nodes and the API server) never use egress. Traffic a policy doesn't cover takes the CNI's normal path, usually leaving from the node's own address.

### Choosing the address

Field | Default | What it does
------|---------|-------------
`serviceGroup` | the namespace's default group | The ServiceGroup to allocate from.
`pool` | the group's pool selection | A pool of the group, by its name or, when unnamed, its subnet.
`addresses` | allocated | Fixed addresses to use, at most one per family. Use this when a partner has already allowed a particular address.
`ipFamilyPolicy` | `PreferDualStack` | `SingleStack` (the cluster's primary family), `PreferDualStack` or `RequireDualStack`.
`skipIPv6DAD` | the pool's setting | Skips IPv6 duplicate address detection for the policy's own local-pool addresses.

### How pods share the address

`affinity.mode` | What pods share
---|---
`Hash` (default) | One address, with each node given its own slices of source ports. Protocols without ports aren't supported on it.
`PerPod` | One address per StatefulSet ordinal (`identity: StatefulSetOrdinal`), with every port and protocol. Conntrack helpers need this mode.
`Inherit` | The address of the Service in `serviceRef`, placed wherever the Service's is. The Service keeps owning the address, and its ports keep working. The default with `serviceRef`.

On a `Hash` address:

- `ports.sliceSize` overrides the group's slice size for this policy. An address has floor((65536 - 1024) / sliceSize) slices, less any reserved and Service ports, and less slices still draining (at most 5 minutes). With the default 4096, that is 15 slices: 15 nodes with pods using the address.
- `ports.reserved` keeps one pod's own source port on the address, for a protocol whose peer expects a fixed port. Each entry has a `protocol`, a `port` and a `podSelector` that must select exactly one pod.

### When egress isn't ready

`failurePolicy` decides what a selected pod's traffic does while its egress isn't ready:

- `FailClosed` (default) drops its traffic leaving the cluster.
- `FailOpen` lets it leave from the pod's own address.

When a selected pod starts, the CNI plugin waits up to 25 seconds for its slice before letting it start. A `FailClosed` pod doesn't start at all on a node that can't run egress, or while a node's first selected pods wait for its eBPF stage: the CNI plugin fails its ADD and kubelet retries.

### Overlapping policies

When policies select the same pod and destination, the one with the higher `priority` wins: 0 to 999 for an Egress (default 0), and 1000 or more for a ClusterEgress, which always ranks above every Egress. The losing policy reports `PolicyEffective=False`: `OutrankedBy` when it loses every pod, `PartiallyOutranked` when it loses some pods or destinations. A pod it loses appears in its excluded pods as `Outranked`.

### Conntrack helpers

`helpers` (FTP, SIP, H323) work on `PerPod` addresses, and the group must list them. Each needs the kernel's `nf_conntrack_<h>`, loaded on demand, and `nf_nat_<h>`, which nothing loads for you: add it to your node's module list. H.323 is IPv4 only. A helper that can't run reports `HelpersUnsupported`.

## ClusterEgress

A ClusterEgress is an administrator's policy across namespaces. It has every field of an Egress except `serviceRef`, and these differences:

Field | Default | What it does
------|---------|-------------
`serviceGroup` | required | The ServiceGroup to allocate from.
`namespaceSelector` | required | The namespaces whose pods it selects. The scope must be bounded: the selector constrains `kubernetes.io/metadata.name`, or the group lists its `namespaces`. Otherwise the policy reports `ScopeUnbounded`.
`podSelector` | required | The pods in those namespaces. `{}` selects every pod.
`namespaceScope` | `Respect` | `Respect` takes only the namespaces the group serves. `AdmittedOnly` also requires the namespace label `purelb.io/cluster-egress-admitted: "true"`.
`priority` | `1000` | 1000 or more: a ClusterEgress always ranks above every Egress.
`optOut` | `Denied` | As on an Egress, but pods can't opt out unless this is `Allowed`.

## Examples

### A fixed address for a partner's allow-list

The partner has allowed `192.0.2.15`. Pin it, and send only traffic to the partner from it:

```yaml
apiVersion: purelb.io/v2
kind: Egress
metadata:
  name: payments-gateway
  namespace: shop
spec:
  serviceGroup: egress
  podSelector:
    matchLabels:
      app: checkout
  addresses: ["192.0.2.15"]
  ipFamilyPolicy: SingleStack
  destinations:
    include:
    - cidrs: ["203.0.113.0/24"]
      ports:
      - protocol: TCP
        port: 443
```

### Every pod in a team's namespaces

```yaml
apiVersion: purelb.io/v2
kind: ClusterEgress
metadata:
  name: team-a
spec:
  serviceGroup: egress
  namespaceSelector:
    matchExpressions:
    - key: kubernetes.io/metadata.name
      operator: In
      values: ["team-a-web", "team-a-jobs"]
  podSelector: {}
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
```

### Pods sending from their own Service's address

Outbound calls from a SIP gateway leave from the address its clients already reach it on. The ServiceGroup the Service's address came from must allow egress and set `allowSharedServiceAddress: true`:

```yaml
apiVersion: purelb.io/v2
kind: Egress
metadata:
  name: sip-gateway
  namespace: voice
spec:
  serviceRef:
    name: sip-gateway
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
```

### One address per StatefulSet pod, with the SIP helper

Each replica gets its own address with every port, and SIP's conntrack helper. The group must list `SIP` in `helpers`:

```yaml
apiVersion: purelb.io/v2
kind: Egress
metadata:
  name: sip-trunks
  namespace: voice
spec:
  serviceGroup: egress
  podSelector:
    matchLabels:
      app: sip-trunk
  affinity:
    mode: PerPod
    identity: StatefulSetOrdinal
  helpers: [SIP]
  destinations:
    include:
    - cidrs: ["203.0.113.0/24"]
```

## Turning It Off

Set `spec.egress.enabled: false` on the LBNodeAgent. Each node removes the CNI chain entry, the plugin, its programs and pins, nft table, rules and tunnel, resetting egress's flows. The chart's pre-delete hook does this at uninstall, and waits for every node.

If a node can't finish, for instance because its agent is gone:

- `kubectl purelb egress cleanup --node <node>` removes egress from it, running a privileged pod there.
- `kubectl purelb egress release-finalizers <namespace/name>` frees a policy stuck deleting without the allocator. It skips quarantine and any external IPAM's release.

A forgotten uninstall doesn't brick a node: once the snapshot is older than `snapshotMaxAge` (1 h by default) and no agent answers, the plugin lets pods start.

Downgrading is refused by the chart while a node reports programmed egress. A manifest install, or a downgrade to 0.16.x, can't refuse: disable egress first.

## Platform Notes

### CNIs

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

#### Cilium

Cilium owns its CNI configuration and rewrites it, so `purelb-cni` can't add the plugin. Add it through Cilium's own configuration: a ConfigMap holding Cilium's conflist with PureLB's plugin appended, named by Cilium's Helm `cni.configMap`. It is coupled to Cilium's version. **Enable egress before `cni.configMap` names the plugin**, or no pod can start: the plugin fails ADD while there is no agent for it to ask.

#### Calico

- On the eBPF dataplane, the selected pods' pools on a node must share `natOutgoing`. A node that can't translate reports `NATOutgoingRequired`.
- On the eBPF dataplane Calico's own rules use two of the four mark bytes egress can take, and the `portmap` plugin's hostPort rules a third, so only the default `0x000000ff` may be free. If another rule then uses it, the node keeps it and reports `MarkConflict` (its log says no other byte is free).
- Calico's IPv6 node-address autodetection must not pick PureLB's addresses: see [Calico node addresses](../../getting-started/prerequisites/#calico-node-addresses).
- Calico's BGP and k8gobgp both want port 179. Either turn off Calico's BGP and use VXLAN, or don't use PureLB's BGP there (local pools only).

### What the eBPF stage doesn't do

- SCTP on a slice address: `ProtocolUnsupported`. PerPod addresses carry it.
- Conntrack helpers: `HelpersUnsupported`.
- Its flows aren't in `conntrack -L`, and `flowLog` is off there. `kubectl purelb egress dump` shows its NAT flow count.

### MTU

Tunnelled traffic carries 36 more bytes over an IPv4 underlay and 56 over IPv6, plus 14 in L2 mode. Prefer an underlay MTU that much larger than the pool interface's, so full-size packets fit. Where you can't, PureLB computes the path MTU, clamps TCP MSS on both paths, and answers oversize packets with an ICMP error.

A packet too big for the path that may not be fragmented (IPv6, or IPv4 with DF) is answered with an ICMP error. An IPv4 datagram without DF is fragmented by the netfilter stage, but the eBPF stage can't fragment: one longer than its pool interface's MTU is dropped and counted under reason `too_big` in `purelb_egress_datapath_packets_total`. Give pool interfaces the default route's MTU (`kubectl purelb validate --live` warns where one is smaller). Across an IPv6-only underlay, an IPv4 datagram without DF longer than the tunnel MTU can't be carried on either stage: a reply is dropped and counted `too_big`, and the kernel drops a pod's datagram on the eBPF stage, uncounted.

### Encryption

Egress's tunnel doesn't go through WireGuard or IPsec between nodes. A node that encrypts reports `UnderlayEncrypted=False UnderlayUnencrypted`, and egress keeps working. Keep this in mind if pod traffic must stay encrypted until it leaves the cluster.

### Flow log

`spec.egress.flowLog: true` on the LBNodeAgent logs each flow's start and end at Info (`op=egressFlow`). Byte and packet counts need `net.netfilter.nf_conntrack_acct=1`, and durations `nf_conntrack_timestamp=1`; the agent doesn't change either. With `nf_conntrack_events=2`, a flow created before the log started has no end event.

### What egress adds to a node

The node agent's capabilities stay `NET_ADMIN`, `NET_RAW` and `BPF`. Egress adds hostPaths for `/sys/fs/bpf`, `/sys/fs/cgroup`, `/var/lib/purelb` and `/run/purelb`. The agent pins its programs in `/sys/fs/bpf/purelb`, which it creates only where bpffs is mounted; on a node without bpffs it runs without pins, so a restarted agent detaches and attaches its programs again. Egress also adds a token-less `purelb-cni` DaemonSet, which owns the CNI directories. On RKE2 and k3s set its paths in the chart's values.

## What Egress Guarantees

Each of these is proven by the egress end-to-end suite on every tested CNI:

- A selected pod's traffic to its policy's destinations leaves from the policy's address, in every affinity mode, on local and routed pools, over IPv4 and IPv6. A new `FailClosed` pod's first packets leave from it too.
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
