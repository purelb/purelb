---
title: "Monitoring"
description: "Monitor PureLB with Prometheus metrics, ServiceMonitors, and Grafana."
weight: 30
---

PureLB exposes Prometheus metrics from both the Allocator and LBNodeAgent on port 7472 at `/metrics`.

## Metrics

All metrics are documented in the [Metrics Reference]({{< relref "/docs/reference/metrics" >}}). Key metrics to watch:

- **Pool exhaustion:** `purelb_address_pool_addresses_in_use` vs `purelb_address_pool_size`
- **Election health:** `purelb_election_lease_healthy`, `purelb_election_member_count`
- **Egress:** `purelb_egress_policy_conditions_false`, `purelb_egress_node_conditions_false`, `purelb_egress_slice_utilization_ratio`, `purelb_egress_datapath_packets_total{action="drop"}`
- **Node agent activity:** `purelb_lbnodeagent_garp_errors_total`, `purelb_lbnodeagent_address_additions_total`

## Setting Up Prometheus

### ServiceMonitor (Prometheus Operator)

If using the Prometheus Operator, enable ServiceMonitors via Helm:

```yaml
Prometheus:
  allocator:
    Metrics:
      enabled: true
    serviceMonitor:
      enabled: true
  lbnodeagent:
    Metrics:
      enabled: true
    serviceMonitor:
      enabled: true
  gobgp:
    serviceMonitor:
      enabled: true
```

The `gobgp` ServiceMonitor scrapes the BGP sidecar (`k8gobgp_*` and `bgp_*` metrics), when BGP is enabled.

Or apply the ServiceMonitor manifests directly from the repository's `monitoring/service-monitors.yaml`.

The lbnodeagent ServiceMonitor labels every series with the `node` its pod runs on. The [Grafana dashboards](#grafana-dashboards) group by that label. Both ServiceMonitors set `honorLabels`, so a metric's own `node`, `service` or `namespace` label is kept rather than renamed `exported_node` and so on. The allocator's series describe Services, pools and Egresses, not the node the allocator runs on, so it gets no `node` label. If you write your own scrape configuration, copy both:

```yaml
# lbnodeagent
honorLabels: true
relabelings:
- sourceLabels: [__meta_kubernetes_pod_node_name]
  targetLabel: node
# allocator
honorLabels: true
```

### PrometheusRules

Example alert for pool exhaustion:

```yaml
Prometheus:
  allocator:
    prometheusRules:
      enabled: true
      rules:
      - alert: PureLBPoolNearlyExhausted
        expr: purelb_address_pool_addresses_in_use / purelb_address_pool_size > 0.9
        for: 5m
        labels:
          severity: warning
        annotations:
          summary: "Pool {{ $labels.pool }} is over 90% utilized"
```

The address guard ships its own alerts:

* `PurelbAddressGuardStandingDown`: a fail-closed node's guard isn't working, so the node announces no addresses (2 minutes).
* `PurelbAddressGuardUnguardedVIPs`: under `failurePolicy: open`, some VIPs on a node are not being filtered because the program isn't running or their rules couldn't be written (5 minutes). A guard enabled after `lbnodeagent` started is `PurelbAddressGuardRestartRequired` instead.
* `PurelbAddressGuardAttachErrors`: the guard isn't attached to an interface it should be on (5 minutes).
* `PurelbAddressGuardFailedVIPs`: under `failurePolicy: closed`, some VIPs' rules couldn't be written, so they aren't announced from that node or a Service port is blocked (5 minutes).
* `PurelbAddressGuardRestartRequired`: the guard was enabled or disabled after `lbnodeagent` started, and the agents haven't been restarted for 15 minutes: an enabled guard filters nothing until they are.

Turn them on alongside your own rules:

```yaml
Prometheus:
  lbnodeagent:
    prometheusRules:
      enabled: true
      addressGuardAlerts: true
```

Without Helm, apply `monitoring/prometheusrules-address-guard.yaml` from the repository.

## Egress Alerts

Turn on PureLB's egress alerts alongside your own rules. They need both the allocator's and the agents' metrics scraped:

```yaml
Prometheus:
  lbnodeagent:
    prometheusRules:
      enabled: true
      egressAlerts: true
```

Without Helm, apply `monitoring/prometheusrules-egress.yaml` from the repository. Each alert links to its runbook here.

### PurelbEgressNoAnnouncer

Severity: critical. A policy's address has no node with a live Lease announcing it, so traffic through it doesn't reach the network.

`kubectl get egress -A` shows `Announced=False NoAnnouncer`. Check that `announcerNodeSelector` selects egress-capable nodes with live Leases (`kubectl purelb election`), and for a remote pool that those nodes peer. `kubectl purelb egress dump` shows each node's conditions.

### PurelbEgressSplitBrain

Severity: critical. Two nodes report announcing a SingleAnnouncer address, for at least two lease durations, so replies may reach the wrong node.

Look at each announcer's Lease and connectivity: `kubectl purelb election`. A partitioned node keeps its address until it sees the Lease. Fix the partition, or stop the agent on the stale node.

### PurelbEgressNATInsertFailed

Severity: critical. On the eBPF stage, new flows from selected pods are dropped because their slice has no free port or the NAT table (65,536 entries, 32,768 flows) is full. On the netfilter stage, `PurelbEgressConntrackInsertFailed` fires instead: conntrack refused new connections, which is how a slice with no free port fails there. That counter is the kernel's, for the whole node, so another conntrack user can move it too; the agent logs `egressConntrack` each time it rises.

An answered UDP flow holds its port for 120 s, so a 4,096-port slice fills above about 30 new flows a second. Raise `ports.sliceSize`, or use more addresses.

### PurelbEgressSliceExhaustion

Severity: critical. An address has 80% or more of its usable slices active or draining. Once none are free, new pod nodes can't get one.

Check `kubectl get egress -A -o yaml` for `capacity`. Use a smaller `sliceSize`, add an address, or wait for draining slices (5 minutes at most).

### PurelbEgressChainMissing

Severity: critical. The egress CNI plugin isn't in a node's CNI chain, so new pods there start without egress's check.

`kubectl purelb egress dump` gives the cause. `ChainMissing`: is `purelb-cni` running there? `CNIChainMissing`: the CNI owns its config (Cilium: add the plugin through `cni.configMap`, see [Egress]({{< relref "/docs/configuration/egress-policies" >}})), or its primary file is a single-plugin `.conf`.

### PurelbEgressCNIAddFailing

Severity: critical. Pods can't start on a node because the plugin's ADD fails. kubelet retries.

The agent logs each error (`op=egressCNI`). A FailClosed pod's ADD fails on purpose until its stage and slot are in place, so look for a node whose agent is down or `DatapathReady=False`.

### PurelbEgressCNIAddSlow

Severity: critical. The p99 wait for a selected pod's slice and classifier is above the 25 s hold. Pods then start without their slice, or fail, as their `failurePolicy` says.

Usually the allocator or API server is overloaded by a large rollout. Check the allocator's logs and `purelb_egress_lagging_nodes`.

When the slices are Active and the wait is on the node, see how the node tags its pods. A new pod is tagged by a pod pass (`purelb_egress_pods_tagged_total{by="pod"}`) unless something owes a full apply first:
- `purelb_egress_cni_add_waited_full_total` rising: ADDs are waiting behind full applies. `purelb_egress_datapath_full_causes_total` says why they ran (`routes` or `links` rising with each pod points at the node's route or link events; `fallback` or `search` at pods the pod pass couldn't tag), and `purelb_egress_datapath_run_duration_seconds{kind="full"}` how long they take.
- `purelb_egress_pod_pass_fallbacks_total{reason="device"}` rising: the CNI result or the pod's namespace names a device without the pod's address, and each such pod waits for a full apply's search.
- `purelb_egress_pod_repairs_total{what="entry"}` or `{what="link"}` above 0: a full apply found a pod pass's work undone or wrong; the agent logs the devices at Info (`op=egressPods`, `a full apply repaired pod devices a pod pass had tagged`).

### PurelbEgressDatapathFailed

Severity: critical. A node couldn't load or program the egress datapath, and keeps retrying.

`kubectl purelb egress dump --node <node>` shows the condition message; the agent's log (`op=egressDatapath`) has the error. Check the kernel with `kubectl purelb validate --live`.

### PurelbEgressForgedDrops

Severity: warning. A node is dropping packets as `forged_*` or `not_announcer`.

`forged_tunnel`: something other than a node sends to the tunnel port. `forged_inner`: a node sends outside its slice. `not_announcer`: the network routes replies to a node that doesn't hold the address, so check your routes and, for a local pool, ARP or NDP caches.

### PurelbEgressGenerationLag

Severity: warning. Nodes were evicted from a policy's gating because they didn't ack its slice table. They can serve a stale one until they catch up.

Look for an overloaded or partitioned agent. It rejoins by itself once it reports the address again.

### PurelbEgressDADFailed

Severity: warning. Another host on the link has an egress address, so it isn't announced from that node. The node retries with backoff.

Find the other host: `ip -6 neigh` on the link. Take the address out of the pool, or remove it from that host.

### PurelbEgressForwardBlocked

Severity: warning. Selected pods' new flows are marked but none reaches its SNAT: a forward filter (Docker, firewalld), `rp_filter`, or a NetworkPolicy denying every selected pod.

PureLB never edits other firewalls. Allow forwarded traffic from pods, or fix the policy.

### PurelbEgressAgentDown

Severity: critical. A node has egress programmed (its EgressNodeState's `status.programmed`) but its agent's Lease has lapsed for 2 minutes: the agent is down, or the node is. The allocator reports this, since the node's own metrics are gone with its agent. The node's datapath keeps running as it was left, but nothing updates it, and pods a FailClosed policy selects can't start there.

`kubectl -n purelb-system get pods -o wide` shows the agent on that node. Check its restarts and logs (`kubectl -n purelb-system logs <pod> -c lbnodeagent --previous`), and the node's own state.

### PurelbEgressPodStageBypassed

Severity: critical. On a node running the eBPF pod stage, selected pods' new flows leave their devices but none reaches the stage, so their traffic leaves from the pods' own addresses, under `FailClosed` policies too. The node reports `ForwardPath=False PodStageBypassed`.

The CNI sends the pods' traffic out by a path the stage isn't on: a device it doesn't attach to, or a CNI that translated the traffic first (Calico eBPF with `natOutgoing`). `kubectl purelb egress dump --node <node>` shows the stage and its links; `kubectl purelb validate --live` checks the chain order.

### PurelbEgressTunnelPeerDown

Severity: warning. Tunnel peers aren't answering a node's probes.

`kubectl purelb egress dump --node <node>` names them in `TunnelPeersReachable`. Open the tunnel port (`tunnelPort`, UDP) between nodes. If no peer answers, the condition is `ForwardPath=False TunnelPortBlocked`.

### PurelbEgressUnderlayUnencrypted

Severity: warning. The node encrypts node-to-node traffic (WireGuard, IPsec), but the egress tunnel doesn't pass through it, so tunnelled pod traffic crosses the underlay unencrypted.

Accept it knowingly, or keep selected pods on nodes holding their address so their traffic goes direct.

### PurelbEgressCNISnapshotOld

Severity: warning. A node's agent hasn't written the CNI snapshot for over 30 minutes. At its age bound (1 h by default) the plugin passes pods through unchecked.

The agent is down or can't write `/var/lib/purelb`. Check the agent's pod and log.

### PurelbEgressOrphanPins

Severity: warning. Objects are still pinned after egress was turned off and removed from a node.

`kubectl purelb egress cleanup --node <node>` removes them.

## Useful PromQL Queries

**Pool utilization percentage:**
```
purelb_address_pool_addresses_in_use / purelb_address_pool_size * 100
```

**Unhealthy nodes:**
```
purelb_election_lease_healthy == 0
```

**GARP error rate:**
```
rate(purelb_lbnodeagent_garp_errors_total[5m])
```

**Address churn rate:**
```
rate(purelb_lbnodeagent_address_additions_total[5m]) + rate(purelb_lbnodeagent_address_withdrawals_total[5m])
```

## Grafana Dashboards

PureLB has two Grafana dashboards. Both pick the Prometheus data source from a dropdown, filter by node, and need the `node` label that the [ServiceMonitors](#servicemonitor-prometheus-operator) add.

- **PureLB: Load Balancing** (`monitoring/dashboard.json`): pool use and rejected allocations, which node announces each Service address, GARP and Neighbor Advertisements, elections, BGP sessions and routes, the address guard, and agent errors. Filter by pool as well.
- **PureLB: Egress** (`monitoring/egress-dashboard.json`): every egress address with its policy, pool, announcer, slices and traffic; the policies and nodes with a condition False; slices, datapath drops and run times, NAT and conntrack, and the CNI plugin. Filter by egress address as well.

Each dashboard links to the other. Bars that count events show how many happened since the previous bar, so zooming out adds them up rather than averaging them.

### Egress addresses table

The Egress dashboard's first table has one row per egress address of each policy (a dual-stack policy has two):

Column | Meaning
-------|--------
Policy | The Egress (`<namespace>/<name>`) or ClusterEgress (`clusteregress/<name>`) that owns the address
Address | The source address the policy's pods' traffic leaves the cluster with
Pool | The ServiceGroup pool the address came from: the pool's name, or its subnet when it has none. Blank for an external IPAM pool
Placement | `Single`: a local pool, one node holds the address on its interface. `Multi`: a remote pool, every node advertises it over BGP
Announcer | The node holding the address, when exactly one does; `-` otherwise
Announcers | How many nodes hold or advertise the address. 0 means none (the policy is `Announced=False`), or the ServiceGroup's `statusDetail` is `Redacted`, which leaves announcers out
Active | Port slices given to nodes. A slice is a range of the address's source ports, 4096 by default; each node with selected pods gets its own, so a reply's port says which node it belongs to
Free | Slices left for more nodes. At the default size 15 slices fit in ports 1024-65535, fewer when a slice would hold a reserved or Service port
Used | (active + draining) / usable slices. At 100% a new node with selected pods gets no slice, and the policy is `DatapathReady=False` with `SlotsExhausted`
Out | Bits per second the policy's pods send on the address, counted at the announcer
Return | Bits per second of replies coming back to the address, counted at the announcer

Draining slices (being given up, waiting for their flows to end) are counted in Used and drawn in **Slices by state**. Slice counts are not reported for `Redacted` groups.

The **Egress throughput** and **Egress packets** graphs count each flow twice, once by role: `pod_node` on the pod's node and `announcer` on the node holding the address. Traffic with `pod_node` but no `announcer` means the pods are sending but nothing leaves on the address.

### Installing with Helm

The chart can install both dashboards as ConfigMaps for a Grafana dashboard sidecar, such as kube-prometheus-stack's:

```yaml
Prometheus:
  grafanaDashboards:
    enabled: true
```

Each ConfigMap carries the label `grafana_dashboard: "1"`, which kube-prometheus-stack's sidecar looks for in every namespace by default. If your sidecar uses another label, or only watches its own namespace, set `Prometheus.grafanaDashboards.labels` or `Prometheus.grafanaDashboards.namespace`. Use `Prometheus.grafanaDashboards.annotations` for a sidecar folder annotation.

### Importing

Without a sidecar, import the JSON files from the repository's `monitoring/` directory (**Dashboards > New > Import**) and choose your Prometheus data source.

### Load Balancing dashboard panels

Each panel's ⓘ tooltip shows the same text.

**Status**

- **Agents reporting**: lbnodeagents Prometheus has metrics from, one per node. Fewer than your nodes means an agent is down or isn't scraped.
- **Unhealthy leases**: Nodes whose election Lease is not valid. A node without a valid Lease is out of every election, so it announces no local-pool address.
- **BGP sessions down**: BGP peers, per node, whose session is not Established. 0 when BGP isn't used.
- **Guard standing down**: Nodes announcing nothing because the address guard is configured fail-closed and isn't working there. **Guard per node** names them.
- **Stale CRDs**: PureLB CRDs whose `purelb.io/crd-version` stamp differs from the running release. Helm never upgrades CRDs, and an old CRD rejects or drops fields the new binaries write. Any build with another release tag, such as a test image, reports every CRD stale.
- **Fullest pool**: The highest addresses in use / size of any pool. Orange at 80%, red at 90%; at 100% new Services get no address from it.

**Pools**

- **Pools**: Each allocator pool (ServiceGroup): size, addresses in use, free, and the share used. Size counts both families.
- **Addresses in use**: Addresses allocated from each pool over time.
- **Rejected allocations**: Allocations the allocator refused, by pool and reason: `exhausted`, `port_conflict` or `sharing_key_conflict` (a shared address), `namespace_denied`, `unknown_pool`, `no_usable_pool`, `ambiguous_namespace_default`, or a multi-pool reason. A Service that names no pool is counted under `<none>`.
- **Multi-pool allocations**: Allocations for Services that take an address from each range of a multi-pool ServiceGroup. **Partial**: some ranges gave no address, because they were exhausted or had no active nodes.

**Announcements**

- **Announced addresses**: Which node announces each Service address. A local pool has one winner per address; a remote pool is announced by every node (over BGP).
- **Addresses announced per node**: Addresses each node announces, by family, stacked. A local pool's addresses spread across the nodes on their subnet.
- **Election winner changes**: A local-pool address moving to a node from another one, counted on the node it moved to. Bursts follow a node leaving or joining; a steady stream means elections are flapping.
- **GARP and NA sent**: Gratuitous ARP (IPv4) and unsolicited Neighbor Advertisements (IPv6) per second, sent when a node takes an address so the network learns where it moved.
- **Announcement errors**: Drawn only when non-zero. Failed GARP and NA sends, IPv6 addresses that failed duplicate address detection (another host on the link has the address), and failed address lifetime renewals.
- **Addresses added, withdrawn and renewed**: **Added**: addresses put on an interface (a node winning an address). **Withdrawn**: addresses taken off an interface (a node losing one, or a Service going away). **Renewed**: lifetime renewals of addresses already on an interface.
- **Announce slot steals**: A node took a Service's `announcing-*` annotation from another node (`from` → `to`). One after a failover is normal; a sustained rate means two nodes are announcing the same address.

**Elections**

- **Lease health**: Whether each node's election Lease is valid over time. A gap is a period the node announced no local-pool address.
- **Election members and subnets**: Each node's view of the election: healthy members, subnets across all members, and subnets on the node itself. Nodes that disagree on members don't see the same Leases.
- **Lease renewals**: Lease renewals per second, every half lease duration (5 s at the default). Failures should stay 0: repeated failures let the Lease expire.
- **Affinity fallbacks**: Addresses of Services opted into node affinity with no preferred node eligible, so they were elected by hash instead. Counted on the winner.

**BGP**

- **BGP sessions**: BGP peers on each node (k8gobgp sidecar): session and admin state, time since the session was established, and flaps.
- **Routes advertised**: Routes each node advertises to its peers, by address family.
- **Routes received and accepted**: Routes each node received from its peers and accepted into its table, by address family.
- **BFD sessions**: BFD sessions per node by state, when BFD is configured. BFD detects a dead peer in under a second instead of the BGP hold time.
- **k8gobgp health**: The BGP sidecar on each node: **OK** when its BGPConfiguration is applied and it reaches gobgpd. Otherwise **Config not applied** (the configuration was rejected or failed to apply), **gobgpd disconnected** (gobgpd isn't answering), or **Both down**.
- **k8gobgp errors**: Drawn only when non-zero. **Reconcile failed**: applying the BGPConfiguration failed (`failed`, `validation_failed`, `connection_failed`). **Status write failed**: the sidecar couldn't write its BGPNodeStatus, usually because the API server or etcd was slow; BGP isn't affected and the next write retries.

**Address guard**

- **Guard per node**: The address guard on each node: program loaded (1), interfaces attached, position in the tcx chain (1 = runs first; higher, other programs see VIP traffic first), standing down (1), restart required (enabled or disabled after the agent started), and VIPs it isn't filtering or couldn't write.
- **Guard packets**: Packets to announced addresses the guard checked, by verdict and family: `pass`, `drop`, or `would_drop` in monitor mode.
- **Guard drops by reason**: Packets the guard dropped, or would drop in monitor mode, by reason: `port_denied`, `proto_denied`, `icmp_denied`, `malformed`, `egress_slice`. Drawn only when non-zero.
- **Unguarded and failed VIPs**: Drawn only when non-zero. **Unguarded**: VIPs the guard isn't filtering (`not_loaded`, `map_write_failed`, `restart_pending`). **Failed**: under fail-closed, VIPs whose rules couldn't be written: `withheld` ones aren't announced from the node, `incomplete` ones may drop a Service port.
- **Unread packets**: Frames the guard couldn't read, so dropped (or would drop in monitor mode) whatever their destination: `truncated`, or `vlan_depth` (more than two VLAN tags).

**Agent health**

- **Kubernetes update errors**: Syncs of Kubernetes objects that failed and are retried, in the allocator and agents, by kind: `service`, `config`, `egress`, `pool_status`, `cache_sync`. Drawn only when non-zero.
- **Interface selector state**: Which interface selector each node uses: `default` (no LBNodeAgent), `configured`, `deselected` (no LBNodeAgent selects the node: it announces nothing), `invalid` (bad configuration: it announces nothing), or `guardUnavailable` (the fail-closed guard isn't working).
- **Stale CRDs**: Each stale CRD and the components that report it (the allocator and every agent check). Apply the running release's CRDs (install-crds manifest).
- **ServiceGroup status writes**: The allocator's writes of ServiceGroup status (pool usage), by outcome: `success`, `conflict`, `forbidden` (RBAC missing), `other`. Anything but success means `kubectl get sg` shows stale usage.

### Egress dashboard panels

Each panel's ⓘ tooltip shows the same text.

**Status**

- **Policy conditions False**: Egress and ClusterEgress conditions that are False now. **Policies with conditions False** names the policy.
- **Node conditions False**: EgressNodeState (per-node egress state) conditions that are False now. **Nodes with conditions False** names the node.
- **Agents down**: Nodes egress is programmed on whose agent has stopped renewing its Lease. Reported by the allocator, because a dead agent can't report itself.
- **Lagging nodes**: Nodes a policy has stopped waiting for because they were too slow to confirm their datapath changes.
- **Tunnel peers down**: Tunnel peers not answering this node's probes: traffic that must reach the node holding an address through the tunnel can't. `kubectl purelb egress dump` names them.
- **Forward blocked**: Node/family pairs where pods' new egress flows are marked but none reaches SNAT: something on the node blocks forwarding.
- **Pod stage bypassed**: Node/family pairs where selected pods' new flows skip the eBPF pod stage, so their traffic leaves untranslated.
- **Mark conflict**: Nodes where another netfilter rule uses egress's mark byte.

**Addresses**

- **Egress addresses**: one row per egress address of each policy; see [Egress addresses table](#egress-addresses-table).

**Conditions**

- **Policies with conditions False**: Each False condition of each Egress (`namespace/name`) and ClusterEgress (`clusteregress/name`). `kubectl purelb egress inspect` shows the message.
- **Nodes with conditions False**: Each False EgressNodeState condition of each node.
- **Address faults**: Faults nodes report on egress addresses (EgressNodeState status.addressFaults), counted by reason.
- **Datapath faults**: History of the node faults in Status: forward blocked, pod stage bypassed, tunnel peers down, mark conflict. Shows when each started and stopped; empty while all is well.

**Traffic**

- **Egress throughput**: Bits/s per egress address: out = pods to their destinations, return = replies. Each flow is counted twice, by role: `pod_node` on the pod's node and `announcer` on the node holding the address. `pod_node` with no `announcer` means pods are sending but nothing leaves on the address.
- **Egress packets**: Packets/s per egress address, by direction and role, as in **Egress throughput**.

**Slices**

- **Slice utilization**: Each address's share of port slices in use (active + draining) over time. A rising line warns before `SlotsExhausted`, when a new node with selected pods gets no slice.
- **Slices by state**: Active, draining and free slices per address. Draining slices are being given up and wait for their flows to end.
- **Slot and mark changes**: **Slots repointed**: a node shutting down gracefully sent its addresses' slots through the tunnel to the nodes that remain. **Mark moves**: an unset mark field moved to another byte, away from one the node's other rules use.
- **Pods tagged**: Pods given their egress tag, by a per-pod update (`pod`) or a full datapath apply (`full`). Mostly per-pod is normal; many full runs mean expensive reruns.

**Datapath**

- **Drops by reason**: Packets the egress programs dropped, by reason and family; drawn only when something drops. `fail_closed`: selected pods whose traffic couldn't be translated were blocked, not leaked.
- **Passes by reason (top 10)**: What the egress programs mostly do with traffic: translate new flows, replies, probes. A check that traffic takes the expected path.
- **Hardening drops**: Packets the host hardening chains dropped, by chain: `announce_in` (a new connection to an egress address, or from the tunnel), `out_src` (the host sourcing an egress address), `tun_fwd` (a forwarded packet to a node's tunnel port), `tun_in` (a non-node to the tunnel port).
- **Full datapath runs by cause**: Why full datapath applies ran: the session's start, a changed plan (`spec`), or a watcher, the reconcile or a retry. A steady stream points at something churning.
- **Datapath run duration**: p50 and p99 time of datapath runs, by kind: a full apply or a per-pod update.
- **Pod repairs and pass fallbacks**: **Repairs**: what a full apply had to fix after a per-pod update; 0 except `overtaken`, which a CNI attaching late causes. **Fallbacks**: pods a per-pod update left to a full apply (`device` gone or wrong, `families` not all there yet, `error`).

**NAT and conntrack**

- **NAT flows**: Flows in the eBPF pod stage's NAT table, per node, as of the agent's last NAT sync (each full datapath apply, or after a per-pod update). Only nodes whose pod stage is `EBPF` report it: on `Netfilter` and `Unprobed` nodes it is always 0, because their translation is in the kernel's conntrack.
- **Conntrack and flow log problems**: Drawn only when non-zero. **Conntrack insert failed**: new connections conntrack couldn't confirm (netfilter-stage nodes while the pod stage runs). **NAT GC skipped**: idle flows kept because a packet reused them after the scan. **Flow log overflows**: the flow log's event socket overflowed and lost events.

**CNI**

- **CNI ADD latency**: p50 and p99 time purelb-cni's ADD waits for the new pod's egress state: egress's cost to pod start.
- **CNI requests**: Requests the agent answered for purelb-cni, by operation (ADD, DEL, PROBE) and result (`ready`, `held`, `pass`, `error`).
- **CNI waits and chain reattaches**: **ADDs that waited for a full apply**: selected pods' ADDs that arrived while one ran. **Chain reattached**: the stage's programs attached again because another program went ahead of them (a CNI restart).
- **CNI unrecorded pods**: Pods whose sandbox started without purelb-cni (before it was chained, or in the CNI boot window): their first packets weren't held or classified. Should stay 0.
- **CNI snapshot age**: Age of the snapshot of pod egress state the agent last wrote for purelb-cni. A sawtooth; a line that keeps climbing means the agent stopped refreshing it.

## Terminal Monitoring

For quick monitoring without Prometheus:

```sh
kubectl purelb dashboard
```

This shows a live terminal view of pool status, election health, and BGP sessions.
