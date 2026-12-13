---
title: "v0.16.x to v0.17.0"
description: "Upgrade an existing purelb.io/v2 install to v0.17.0: removed API fields, ServiceGroup namespace scoping, and manifest changes."
weight: 10
---

This page covers upgrading an install that is **already on `purelb.io/v2`**
(v0.16.x) to v0.17.0.

If you are coming from v0.13 or any other pre-`v2` release, follow the
[v1 to v2 migration guide]({{< ref "/docs/migration/v1-to-v2" >}}) instead — it
supersedes this page and installs v0.17.0 directly.

## Read this first

**Kubernetes 1.31 or newer is required, egress or not.** The v0.17.0 CRDs,
including the LBNodeAgent CRD every install uses, validate addresses and
networks with the CEL IP and CIDR functions, which earlier API servers reject.
Upgrade Kubernetes first. **On Calico**, set IPv6 node-address autodetection to
`canReach` or `cidrs` before upgrading: `interface` and `firstFound` can adopt
PureLB's IPv6 addresses as a node's own (see [Calico node
addresses]({{< relref "/docs/getting-started/prerequisites#calico-node-addresses" >}})).

This release adds [egress]({{< relref "/docs/configuration/egress-policies" >}}), idle until an LBNodeAgent enables it. Apply the CRDs before upgrading the agents. Enabling it needs its hostPaths and DaemonSet, which `install-<version>.yaml` and the chart's `egress.enabled` (off by default) add; use `install-noegress-<version>.yaml` to leave them out. A local pool's down-link subnets now leave the node's Lease, with hold-downs, so an address moves off a link that's down.

**v0.17.0 changes the `v2` API in place.** There is no version bump and no
conversion webhook: `v2` remains the served and stored version, and fields
have been removed from it.

The practical consequence is that the *order* of the upgrade matters. Objects
that use a removed field are rejected by the new CRDs, so find them before you
apply anything.

## Pre-upgrade check

Run both queries. Empty output from each means nothing on this page needs
action from you.

```bash
# ServiceGroups still using the removed in-tree Netbox IPAM
kubectl get servicegroups.purelb.io -A -o json |
  jq -r '.items[] | select(.spec.netbox != null)
         | "netbox: \(.metadata.namespace)/\(.metadata.name)"'

# ServiceGroups outside the install namespace — these stop being read.
# Change purelb-system if you installed PureLB somewhere else.
kubectl get servicegroups.purelb.io -A -o json |
  jq -r '.items[] | select(.metadata.namespace != "purelb-system")
         | "out-of-scope: \(.metadata.namespace)/\(.metadata.name)"'
```

Take a backup regardless — you will want it if you roll back:

```bash
kubectl get servicegroups.purelb.io -A -o yaml > servicegroups-pre-0.17.yaml
kubectl get lbnodeagents.purelb.io -A -o yaml > lbnodeagents-pre-0.17.yaml
```

## Removed fields

| Removed | Replacement |
|---|---|
| `spec.netbox` | `spec.external` — an IPAM sidecar speaking the gRPC IPAM contract |
| `status.allocatedCount` | `status.allocatedIPv4` / `status.allocatedIPv6`, plus `availableIPv4` / `availableIPv6` |

`spec.netbox` is not merely ignored. The new CRD requires exactly one of
`local`, `remote` or `external`, so a ServiceGroup that still sets `netbox` is
**rejected on its next write**, and the field is pruned when the object is read
back. Convert those groups to a sidecar — see
[External IPAM]({{< ref "/docs/configuration/external-ipam" >}}) — or delete
them. Either way they allocate nothing once v0.17.0 is running.

`status.allocatedCount` is gone rather than renamed, so anything reading it —
dashboards, scripts, alert rules — gets nothing rather than a wrong number.
Move those to the per-family fields.

## ServiceGroups are read only from the install namespace

Earlier releases read ServiceGroups from every namespace. That provided no
isolation — a group in `tenant-a` fed the same cluster-wide pool table — while
allowing two groups in different namespaces to collide over one pool name,
including `default`.

A ServiceGroup outside the install namespace is now ignored. Its pool is not
allocatable and, **if it is a `remote` group, its addresses are withdrawn from
every node.**

The fix is to move the object into the install namespace. Addresses return on
the next reconcile, and the two copies may coexist while you move it.

PureLB reports ignored groups three ways: a log line, a Warning event on the
group itself, and the metric
`purelb_servicegroups_out_of_scope{namespace,name,type}`.

This scoping depends on the allocator knowing its own namespace. It reads
`--namespace` / `PURELB_NAMESPACE`, which the chart and the kustomize
manifests supply via the downward API. If it cannot be determined, PureLB does
**not** filter at all rather than risk discarding every ServiceGroup, and says
so in its log.

## Manifest and chart changes

- The allocator Deployment is pinned to `replicas: 1` with
  `strategy: Recreate`. Under the previous `RollingUpdate`, `maxSurge` rounds
  up to 1, so every upgrade briefly ran two allocators handing out addresses
  from the same pools. A short gap in allocation is the safer trade.
- `PURELB_NAMESPACE` is added to the allocator via the downward API.
- `NETBOX_USER_TOKEN` and its `netbox-client` Secret reference are removed
  from the allocator Deployment. The Secret itself is not deleted for you.
- The allocator ClusterRole gains `servicegroups/status` (`update`, `patch`).
- Both ClusterRoles drop an unused `namespaces` (`get`, `list`) grant.

**If you maintain your own RBAC** rather than using the shipped ClusterRoles,
add `servicegroups/status` before upgrading. Without it every status write is
refused: allocation and announcement keep working, but ServiceGroup `.status`
stays empty and
`purelb_allocator_sg_status_writes_total{outcome="forbidden"}` climbs.

## Announcing annotation format

`purelb.io/announcing-<family>` is now keyed by IP address. Each entry is
`node,interface,ip`, and entries are space-separated:

```yaml
purelb.io/announcing-IPv4: "node-a,eth0,192.0.2.10 node-b,eth0,192.0.2.11"
```

Keying by IP is what lets a dual-stack or multi-pool Service record a
different announcing node per address. The earlier one-field (`kube-lb0`) and
two-field (`node,iface`) forms are dropped on read and do not survive the
first write.

No action is required — the node agents rewrite the annotation as they
reconcile — but anything parsing it needs updating.

## BGP: k8gobgp v0.2.9

v0.17.0 ships k8gobgp v0.2.9 (from v0.2.4). It moves to gobgp-netlink v1.3.10
and changes metrics, validation and some behaviour. Remote pools without BGP are
unaffected.

When peering over IPv6, the IPv6 next hop a node advertises is now its own
session address. With v0.2.4 it was the first global IPv6 address on the
peer-facing interface, which can be a PureLB local VIP: the router then sends
remote-VIP traffic to that VIP's address, which breaks when the VIP moves.

### Check your BGPConfiguration before upgrading

v0.2.9's CRD validates more strictly, and some fields that v0.2.4 accepted and
**ignored** now take effect. Run this before applying the new CRDs:

```bash
kubectl get configs.bgp.purelb.io -A --sort-by=.metadata.creationTimestamp
kubectl get configs.bgp.purelb.io -A -o json | jq -r -f bgp-preflight.jq
```

with `bgp-preflight.jq`:

```jq
def gf: ["ipv4-unicast","ipv6-unicast","ipv4-labeled","ipv6-labeled","ipv4-vpn","ipv6-vpn","l2vpn-vpls","l2vpn-evpn"];
def nf: gf + ["ipv4-flowspec","ipv6-flowspec","rtc"];
.items[] | (.metadata.namespace + "/" + .metadata.name) as $cr | .spec as $s |
(
  (($s.global.families // [])[] | select(. as $f | gf | index($f) | not)
    | "REJECTED  global.families has \(.) (lowercase, supported values only)"),
  (([$s.neighbors[]?, $s.peerGroups[]?] | .[] | .afiSafis[]?.family) | select(. as $f | nf | index($f) | not)
    | "REJECTED  afiSafis family \(.) (lowercase, supported values only)"),
  ($s | .. | objects | select(has("restartTime")) | select(.restartTime > 4095)
    | "REJECTED  gracefulRestart.restartTime \(.restartTime) > 4095"),
  (($s.global.listenAddresses // [])[] | select(test("^[0-9a-fA-F:.]+(%[0-9a-zA-Z._-]+)?$") | not)
    | "REJECTED  global.listenAddresses \(.) is not an IP address"),
  ($s.global | select(.useMultiplePaths == true and ((.ebgpMaximumPaths // 0) == 0) and ((.ibgpMaximumPaths // 0) == 0))
    | "NO BGP    global.useMultiplePaths needs ebgpMaximumPaths or ibgpMaximumPaths, or BGP will not start"),
  ($s.global | ("applyPolicy","gracefulRestart","bindToDevice","routeSelectionOptions","confederation") as $k
    | select(has($k)) | "NOW APPLIED global.\($k) was ignored before v0.2.5 and now takes effect"),
  ($s | .. | objects | select(has("prefixLimit") or has("addPaths"))
    | "NOW APPLIED afiSafis \(.family) prefixLimit/addPaths were ignored before and now take effect"),
  ($s | .. | objects | select(.match? == "all" or .match? == "invert")
    | "NOW APPLIED a policy condition with match: \(.match) (was treated as any)"),
  ($s | .. | objects | select(.type? == "remove" or .type? == "replace")
    | "NOW APPLIED a community/MED action of type \(.type) (was ignored)"),
  ($s.neighbors[]? | select(.config.peerGroup? and (.config | has("localAsn") or has("authPassword") or has("description")))
    | "SESSIONS  grouped neighbor \(.config.neighborAddress) sets its own \([.config | keys[] | select(. == "localAsn" or . == "authPassword" or . == "description")] | join(", ")), which now overrides the peer group (authPassword: \"\" removes the group password)")
) | "\($cr): \(.)"
```

- `REJECTED`: the object breaks a new validation rule. Fix it **before**
  applying the new CRDs; on API servers older than 1.30 an invalid object can
  no longer be updated, which also blocks its finalizer and its deletion.
- `NO BGP`: k8gobgp refuses the configuration and the node runs no BGP at all.
- `NOW APPLIED`: the setting was silently ignored and starts working, which can
  change what is advertised or filtered. Check it is what you want.
- `SESSIONS`: a grouped neighbor's own `localAsn`, `authPassword` or
  `description` now overrides its peer group, which can drop the session.
  An explicit `authPassword: ""` now means "no password", not "inherit".

Only one BGPConfiguration is honoured: the oldest. Others report
`Ready=False` (`MultipleConfigurations`) and their neighbors are not
configured. If the first command lists more than one, merge them first.

### Behaviour changes

- Changing a neighbor's `timers.config.holdTime` or `keepaliveInterval`, or its
  BFD settings, resets the session. On a peer group it resets every member at
  once; enable graceful restart first.
- Global settings only apply when the pod starts. An edit afterwards is
  reported by `k8gobgp_global_restart_required` until the lbnodeagent pod is
  restarted.
- A neighbor's `nodeSelector` reacts to node label changes immediately, adding
  or dropping the session.
- Some fields are accepted but inert and log an `InertSettings` warning event:
  `global.defaultRouteDistance`, `routeSelectionOptions.advertiseInactiveRoutes`,
  `enableAigp`, `ignoreNextHopIgpMetric`, `timers.config.minimumAdvertisementInterval`,
  `routeFlapDamping`.
- The k8gobgp readiness probe now asks gobgpd whether it is answering. It does
  not check BGP sessions: Ready does not mean sessions are up, and NotReady does
  not affect local (non-BGP) announcements.
- The lbnodeagent DaemonSet now sets `minReadySeconds: 30`, so a rollout waits
  30 seconds per node for BGP sessions to re-establish. For a hand-paced canary,
  set `updateStrategy.type: OnDelete`, delete one pod, check
  `kubectl purelb bgp sessions`, then continue.

### Metrics

gobgpd now serves its own metrics on a new port, **7475** (`bgp_*`), and the
k8gobgp controller (7473) drops the per-peer metrics it used to copy from it:

v0.2.4 (port 7473) | v0.17.0
---|---
`k8gobgp_neighbors_established_total` | `count(bgp_peer_state{session_state="SESSION_STATE_ESTABLISHED"})` (7475)
`k8gobgp_neighbors_established{name,namespace}` | removed (it was always 0); use the line above
`k8gobgp_neighbors_total`, `_active`, `_idle` | `count(bgp_peer_state)`, by `session_state` (7475)
`k8gobgp_neighbors_configured`, `k8gobgp_peer_groups_configured`, `k8gobgp_dynamic_neighbors_configured`, `k8gobgp_vrfs_configured`, `k8gobgp_policies_configured`, `k8gobgp_defined_sets_configured` | `k8gobgp_configured_objects{kind="neighbor"\|"peer_group"\|"dynamic_neighbor"\|"vrf"\|"policy"\|"defined_set"}`
`k8gobgp_rib_route_count{family}` | `bgp_rib_paths{route_family}` (7475, `route_family="ipv4-unicast"`)
`k8gobgp_routes_received_total`, `_accepted_total`, `_advertised_total` | `sum(bgp_routes_received)`, `sum(bgp_routes_accepted)`, `sum(bgp_routes_advertised)` (7475, labelled `peer`, `route_family`)
`k8gobgp_neighbor_routes_*{neighbor,family}` | `bgp_routes_*{peer,route_family}` (7475)
`k8gobgp_router_id_source{source}` | `count by (source) (k8gobgp_router_id_info)`
`k8gobgp_nodestatus_last_successful_write_timestamp` | `k8gobgp_nodestatus_last_successful_write_timestamp_seconds`
`k8gobgp_metrics_collection_skipped_total`, `k8gobgp_metrics_cardinality_limit_hit_total` | removed
`k8gobgp_metrics_collection_errors_total`, `k8gobgp_metrics_collection_duration_seconds` | removed: there is no polling loop any more. A RIB family gobgpd can't read is counted in `promhttp_metric_handler_errors_total{cause="gathering"}` (7475)

Family labels on 7475 are spelled with hyphens: `route_family="ipv4-unicast"`
(v0.2.4 used `family="ipv4_unicast"`). `k8gobgp_router_id_info` gained `name`
and `namespace` labels. New on 7473: `k8gobgp_peer_apply_errors_total` (a peer
gobgpd refused) and `k8gobgp_global_restart_required`.

All RIB and per-peer counts now come from gobgpd on 7475 and are at most 15s
old (gobgpd caches its collector for 15s). The k8gobgp controller no longer
polls gobgpd, so its `--metrics-poll-interval` flag is gone: if you added it to
the sidecar's arguments by hand, remove it, or the container exits at startup.

**Port names changed** to match upstream k8gobgp: 7473 is now `metrics` (was
`gobgp-metrics`), 7474 is `health` (was `gobgp-health`), and the new 7475 is
`gobgp-metrics`. A PodMonitor or ServiceMonitor that selected port
`gobgp-metrics` keeps scraping without error but now gets gobgpd's `bgp_*`
metrics instead of `k8gobgp_*`, so `k8gobgp_*` alerts go quiet. Find them with:

```bash
kubectl get podmonitors,servicemonitors -A -o yaml | grep -nE 'gobgp-(metrics|health)'
```

### Upgrade order

Apply the CRDs, then the workloads. On Helm, apply the CRDs by hand: Helm never
upgrades them (see [Upgrading]({{< relref "/docs/migration/upgrading" >}})).
While the rollout is in progress, an old v0.2.4 pod cannot write an unhealthy
node's BGPNodeStatus against the new CRD (`healthy` is now required); this
clears as each pod is replaced.

## Egress, and changes that apply without it

[Egress]({{< relref "/docs/configuration/egress-policies" >}}) is beta in v0.17.0 and
does nothing until an LBNodeAgent sets `spec.egress.enabled`. What changes
for an upgrade:

- **Install files.** `install-<version>.yaml` now includes egress's RBAC,
  hostPaths and the `purelb-cni` DaemonSet. For PureLB and k8gobgp without
  it, switch to `install-noegress-<version>.yaml` (CRDs:
  `install-crds-noegress-<version>.yaml`). The `-nobgp` files leave egress
  out as well.
- **Helm.** `egress.enabled` defaults to `false`, so a chart upgrade adds
  nothing of egress but its CRDs (Helm always installs `crds/`, and never
  upgrades them: apply `install-crds-<version>.yaml` yourself).
- **The chart checks the CRDs.** Every PureLB CRD now carries its release
  (`purelb.io/crd-version`); `helm upgrade` stops before changing anything if
  an installed CRD is from another release. CRDs from v0.16.x have no stamp,
  so apply the v0.17.0 CRDs before `helm upgrade`. The allocator and agents
  report a stale CRD in `purelb_crd_stale` and a Warning event, and keep
  running; their ClusterRoles gain `get` on PureLB's own
  `customresourcedefinitions` (by `resourceNames`).
- **From a v0.17.0 release candidate**, apply the v0.17.0 CRDs before the
  agents too: the API server rejects every EgressNodeState status write from
  an agent newer than its CRD, so the node's egress status stops updating.
- **Lease traffic gets its own priority.** A FlowSchema,
  `purelb-lbnodeagent-leases`, puts the agents' Lease requests in the
  built-in `leader-election` priority level, and the election uses its own
  client and rate limiter, so a busy API server can't delay renewals behind
  other requests.
- **A link that goes down takes its subnets out of the node's Lease** after
  2 s, and back in after it has been up 10 s (`PURELB_LINK_DOWN_HOLDDOWN`,
  `PURELB_LINK_UP_HOLDDOWN`), so a local address moves off a dead link
  instead of staying until the Lease expires. This applies to every local
  pool.
- **Helm: the lbnodeagent container's root filesystem is read-only**, as it
  already was in the manifests. A values override that sets it explicitly is
  unaffected.

## Address guard, and changes that apply without it

v0.17.0 adds the [address guard]({{< relref "/docs/configuration/address-guard" >}}):
an opt-in eBPF filter that lets only a Service's ports reach its
LoadBalancer addresses, so host services such as sshd and the kubelet no
longer answer on them. It is **off** until you add `addressGuard` to an
LBNodeAgent and restart `lbnodeagent`: its program is loaded only when the
agent starts with the guard configured, so nodes that don't use it load no
guard code at all. Its default `failurePolicy` is `closed`: a node on which the
guard can't run (Linux older than 6.6, or no `BPF` capability) announces no
addresses until it can. Set `failurePolicy: open` to keep such nodes
announcing, unfiltered. Some changes that ship with it apply whether or not you turn it
on:

- **The lbnodeagent container gains the `BPF` capability** in the manifests
  and the Helm chart. If you override the chart's
  `lbnodeagent.containerSecurityContext`, or an admission policy restricts
  capabilities, allow `BPF`; without it a configured guard can't load, and
  the node stands down (`failurePolicy: closed`) or announces unfiltered
  (`open`), and says so. A node without the guard configured needs nothing.
- **A LoadBalancer Service with no annotations at all is no longer
  announced.** The node agent skipped Services another controller had
  allocated, but only when they carried *some* annotations; one with none,
  such as a k3s ServiceLB Service, had its addresses announced by PureLB.
- **IPv6 LoadBalancer addresses are now always added deprecated**
  (`preferred_lft 0`), including local addresses with `validLifetime: 0` and
  every address on `kube-lb0`. The node never chooses one as the source of its
  own connections. They still receive traffic, and k8gobgp still advertises
  them.
- **The allocator no longer hands out a prefix's IPv4 broadcast or IPv6
  subnet-router anycast address** (the last address of a /30-or-shorter IPv4
  prefix, the first of a /126-or-shorter IPv6 one; the prefix is the pool's
  `subnet`, or a remote pool's `aggregation`). Neither works as a unicast
  address. A Service that already holds one keeps it; a new one, or one
  requested with `purelb.io/addresses`, isn't given it. A pool that is exactly
  its own subnet, such as `pool: 10.0.0.0/30` in `subnet: 10.0.0.0/30`, has one
  address fewer to hand out (see [Address Pool
  Fields]({{< relref "/docs/configuration/service-groups#address-pool-fields" >}})).

The LBNodeAgent CRD gains `spec.local.addressGuard`. **Helm does not upgrade
CRDs**: apply the v0.17.0 CRDs before configuring the guard, or the API server
silently drops the field. `kubectl purelb validate` warns when the installed
CRD is too old.

Turning the guard on in `enforce` mode changes what reaches your addresses:
anything that relied on a non-Service port of a VIP stops working. In
particular, with kube-proxy in iptables mode, NodePorts and `hostPort`s are no
longer reachable *through a VIP* (they still are on node addresses). Use
`mode: monitor` first to see what would be dropped. The guard needs Linux 6.6
or newer on the nodes.

Rolling back needs nothing for the guard: it detaches when the v0.17.0 agent
exits, and an older agent ignores the field.

## Metric changes

Update dashboards and alerts that use these PureLB metrics:

Metric | v0.16.x | v0.17.0
-------|---------|--------
`purelb_election_winner_changes_total` | label `service`; every node counted every handover | label `ip`; counted only on the node the address moves to, so `sum` counts each handover once
`purelb_election_affinity_fallback_total` | label `service`; counted on every evaluation | label `ip`; counted once when an address falls back
`purelb_address_pool_size`, `purelb_address_pool_addresses_in_use` | label `pool` | labels `pool`, `family` (`ipv4`, `ipv6`); `sum by (pool)` gives the old value
`purelb_k8s_client_config_loaded_bool` | | renamed `purelb_k8s_client_config_loaded`
`purelb_lbnodeagent_election_wins_total`, `_election_losses_total`, `_address_additions_total` | counted on every sync | counted when the node gains or loses an address, so their rates drop
`purelb_address_pool_allocation_rejected_total` | an exhausted pool also counted as `other`; `pool` was the Service's annotation | each rejection counted once; `pool` is `<unknown>` for a ServiceGroup that doesn't exist
`purelb_lbnodeagent_announced` | a series per address on every node, remote pools included | local pools only; remote-pool addresses are counted per node in `purelb_lbnodeagent_remote_addresses{family}`

The chart's ServiceMonitors now set `honorLabels: true`, so a metric's own `service` and `node` labels are no longer renamed `exported_service` and `exported_node`, and the allocator's series carry no `node` label.

## Rolling back to v0.16.x

**If any LBNodeAgent enables egress, turn it off first** and wait until no
node reports it programmed ([Turning it
off]({{< relref "/docs/configuration/lbnodeagent#turning-it-off" >}})). v0.16.x
can't remove egress's programs and CNI chain entry, and a manifest install
can't refuse the downgrade.

Reinstall the v0.16.x CRDs and workloads.

Because `v2` changed in place, a ServiceGroup created against v0.17.0 that
uses `spec.external` fails validation on the older CRD. Delete those objects
before rolling back, or restore the backup you took above:

```bash
kubectl apply -f servicegroups-pre-0.17.yaml
kubectl apply -f lbnodeagents-pre-0.17.yaml
```

**Roll back the BGP CRDs together with the workloads.** The v0.16.x manifests
carry k8gobgp v0.2.4's CRDs; re-apply them along with the v0.16.x workloads.
A v0.2.4 sidecar running against v0.2.9's CRDs cannot write an unhealthy
node's BGPNodeStatus (`healthy` is now required), so `kubectl get
bgpnodestatus` would keep showing the last healthy state. Fields added in
v0.2.5 and later (for example `ebgpMaximumPaths`) are dropped by the older CRD.
