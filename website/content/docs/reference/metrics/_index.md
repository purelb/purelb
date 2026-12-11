---
title: "Metrics"
description: "Complete reference for all PureLB Prometheus metrics."
weight: 30
---

This reference covers metrics in the `purelb` namespace, exposed on port 7472 at `/metrics` on both the Allocator and LBNodeAgent pods.

The k8gobgp sidecar serves two more endpoints: the k8gobgp controller's `k8gobgp_*` metrics on port 7473, and gobgpd's own `bgp_*` metrics (per-peer sessions and routes) on port 7475. See [Metrics & Health Checks]({{< relref "/docs/configuration/bgp#metrics--health-checks" >}}) in the BGP configuration guide.

## Labeling Conventions

- `kind`: Object type (allocator-only metrics) — values: `service` (Service updates), `cache_sync` (informer sync), `pool_status` (pool status republish), `config` (ServiceGroup/LBNodeAgent config)
- `pool`: AddressPool name
- `key`: Election key (typically IP address string for allocation keys)
- `socket`: Sidecar IPC socket path
- `method`: RPC method name (Allocate, Release, Stats)
- `code`: RPC outcome code
- `ip`: An egress address
- `family`: `ipv4` or `ipv6`

## K8s Client Metrics (shared by Allocator and LBNodeAgent)

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_k8s_client_updates_total` | Counter | `kind` | Total K8s API updates processed. `kind` discriminates the trigger: Service/LBNodeAgent events (`service`), informer sync events (`cache_sync`), ServiceGroup status republishes (`pool_status`), or config delivery (`config`)
`purelb_k8s_client_update_errors_total` | Counter | `kind` | Failed K8s API update attempts. Only `config` errors are retried with backoff; others are logged
`purelb_crd_stale` | Gauge | `crd` | 1 if the installed CRD is from another release than this binary (its `purelb.io/crd-version` annotation), else 0. CRDs that aren't installed have no series. Apply the release's `install-crds-<ver>.yaml` to clear it
`purelb_k8s_client_config_loaded_bool` | Gauge | | 1 if PureLB configuration was successfully loaded at least once, 0 otherwise (stale during config errors)

## Allocator Metrics

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_address_pool_size` | Gauge | `pool` | Total number of addresses in the pool
`purelb_address_pool_addresses_in_use` | Gauge | `pool` | Number of addresses currently allocated
`purelb_address_pool_allocation_rejected_total` | Counter | `pool`, `reason` | Allocation requests rejected. `reason` is `exhausted`, `port_conflict`, `sharing_key_conflict`, `multipool_refused` (multi-pool asked of a pool that cannot serve it) or `multipool_pool_mismatch` (`purelb.io/allocated-from` disagreed with the addresses held; `pool` is `<unknown>`)
`purelb_servicegroups_out_of_scope` | Gauge | `namespace`, `name`, `type` | ServiceGroups ignored because they are not in the PureLB install namespace. `type` is `local`, `remote`, or `external` — a `remote` group being ignored withdraws its addresses from every node, a `local` one only makes its pool unallocatable
`purelb_address_pool_multipool_allocations_total` | Counter | `pool` | Multi-pool allocations performed
`purelb_address_pool_multipool_partial_total` | Counter | `pool` | Multi-pool allocations where some ranges were exhausted or had no active nodes
`purelb_address_pool_balance_pools_allocations_total` | Counter | `pool` | Balanced allocation (balancePools) allocations performed
`purelb_allocator_sg_status_writes_total` | Counter | `outcome` | ServiceGroup status writes. `outcome` is `success` or `error`
`purelb_allocator_sidecar_rpc_total` | Counter | `socket`, `method`, `code` | External IPAM sidecar RPC calls
`purelb_allocator_sidecar_rpc_duration_seconds` | Histogram | `socket`, `method` | External IPAM sidecar RPC latency

## Election Metrics (LBNodeAgent only)

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_election_lease_healthy` | Gauge | | 1 if this node's Lease is healthy and being renewed, 0 otherwise
`purelb_election_lease_renewals_total` | Counter | | Total successful Lease renewals
`purelb_election_lease_renewal_failures_total` | Counter | | Total failed Lease renewal attempts
`purelb_election_winner_changes_total` | Counter | `key` | **Breaking change (v0.17.0):** label renamed from `service` to `key`. Handovers of a VIP **to this node**: only the new winner records, so `sum` across nodes counts each handover exactly once. A key's series is removed when the address is released. Enables diagnosis of election flapping — compare against stable baseline for your deployment
`purelb_election_member_count` | Gauge | | Current number of healthy nodes in the election
`purelb_election_subnet_count` | Gauge | | Number of unique subnets tracked across all members
`purelb_election_local_subnet_count` | Gauge | | Number of subnets on this node
`purelb_election_link_changes_total` | Counter | `interface`, `state` | Link state changes that reached this node's Lease after their hold-down: `down` when a down link's subnets left the Lease, `up` when they came back. A steadily rising count means a flapping link
`purelb_election_affinity_fallback_total` | Counter | `key` | **Breaking change (v0.17.0):** label renamed from `service` to `key`. Times a node-affinity-opted-in service had no preferred candidate eligible and fell back to standard hash election, recorded on the node that won the fallback. A key's series is removed when the address is released

## LBNodeAgent Local Pool Metrics

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_lbnodeagent_garp_sent_total` | Counter | | Total GARP packets sent (IPv4)
`purelb_lbnodeagent_garp_errors_total` | Counter | | Total GARP send failures
`purelb_lbnodeagent_address_renewals_total` | Counter | | Total address lifetime renewals (for non-permanent addresses)
`purelb_lbnodeagent_address_renewal_errors_total` | Counter | | Total address renewal failures
`purelb_lbnodeagent_address_additions_total` | Counter | | Total addresses added to interfaces
`purelb_lbnodeagent_address_withdrawals_total` | Counter | | Addresses taken off an interface (a withdrawal of an address the node doesn't hold isn't counted)
`purelb_lbnodeagent_na_sent_total` | Counter | | Total Neighbor Advertisement packets sent (IPv6)
`purelb_lbnodeagent_na_errors_total` | Counter | | Total Neighbor Advertisement send failures
`purelb_lbnodeagent_address_dad_failures_total` | Counter | | IPv6 addresses that failed duplicate address detection: another host on the link has the address. The node withdraws it, raises a `DADFailed` Warning event on the Service and tries again after 1 s, doubling to 5 min (most failures are an election move, where the old holder lets go within a second)
`purelb_lbnodeagent_announce_slot_steal_total` | Counter | `from`, `to` | Announcements stolen during preference-driven election flips (tracked for observability, not a warning condition)
`purelb_lbnodeagent_announced` | Gauge | `service`, `node`, `ip` | Currently announced addresses (1 = announced, 0 = withdrawn). Faceted per VIP, winning node, and IP family
`purelb_lbnodeagent_reply_unsteered` | Gauge | `family`, `interface`, `reason` | Local VIPs on a NIC other than the default route's whose replies aren't steered back out of it (see [Multi-NIC Nodes: Reply Routing]({{< relref "/docs/configuration/lbnodeagent#multi-nic-nodes-reply-routing" >}})). `reason`: `no_gateway` (the main table has no default route out of the NIC), `mark_conflict` (another program's rules use the mark byte), `write_error` (the kernel refused the steering). Healthy is no series; `kubectl purelb status` shows it per node
`purelb_lbnodeagent_selector_state` | Gauge | `state` | Interface selector state, 1 for the active one: `default`, `configured`, `deselected` (no LBNodeAgent selects the node), `invalid` (the configuration was rejected), `guardUnavailable` (the address guard is fail-closed and isn't working). In every state but `default` and `configured` the node announces nothing. Supplements config_loaded_bool, which stays 1 during an invalid-config outage

## Address Guard Metrics (LBNodeAgent only)

See [Address Guard]({{< relref "/docs/configuration/address-guard" >}}).

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_address_guard_packets_total` | Counter | `action`, `reason`, `family` | Packets addressed to a guarded VIP. `action`: `pass`, `drop`, or `would_drop` (monitor mode). `reason`: `port_allowed`, `proto_allowed`, `icmp`, `fragment`, `port_denied`, `proto_denied`, `icmp_denied`, `malformed`. `family`: `ipv4`, `ipv6`
`purelb_address_guard_vip_packets_total` | Counter | `ip`, `action` | Dropped (`drop`) or would-be-dropped (`would_drop`) packets per guarded address. A series appears once it is non-zero
`purelb_address_guard_unread_packets_total` | Counter | `reason`, `action` | Frames the guard couldn't read, so dropped (`drop`, or `would_drop` in monitor mode) whatever their destination. `reason`: `truncated` (shorter than the VLAN tag or IP header it claims), `vlan_depth` (more than two VLAN tags)
`purelb_address_guard_attached` | Gauge | `interface`, `hook` | 1 for each interface the guard is attached to; `hook` is `tcx` or `xdp`
`purelb_address_guard_chain_position` | Gauge | `interface` | Where the guard runs in the interface's tcx ingress chain: 1 is first; above 1, other programs run before it. tcx only
`purelb_address_guard_unattached_interfaces` | Gauge | `interface` | 1 for each interface the guard should be attached to and isn't, because attaching failed: VIP traffic arriving there is not filtered
`purelb_address_guard_attach_errors_total` | Counter | `interface` | Attach attempts that left an interface with no hook. An XDP-to-tcx fallback is not an error
`purelb_address_guard_reconcile_deferred_total` | Counter | `dump` | Reconciles deferred to the next 30-second check because a netlink dump (`links` or `routes`) stayed interrupted; nothing is detached or unguarded meanwhile, and the node doesn't stand down
`purelb_address_guard_failed_vips` | Gauge | `effect` | Under `failurePolicy: closed`, VIPs whose rules couldn't be written to the guard's maps: `withheld` (not announced from this node) and `incomplete` (filtered by rules that don't match their Services yet). Retried on every Service sync
`purelb_address_guard_standing_down` | Gauge | | 1 if the node announces no addresses because the guard is fail-closed (`failurePolicy: closed`) and isn't working
`purelb_address_guard_unguarded_vips` | Gauge | `reason` | VIPs the configured guard is not filtering on this node: `not_loaded` (program not running) and `map_write_failed` (rules could not be written; retried) under `failurePolicy: open` only, always 0 under `closed`; `restart_pending` (enabled after the agent started, waiting for a restart) under either policy
`purelb_address_guard_loaded` | Gauge | | 1 if the guard program is loaded. It is loaded only when the agent starts with the guard configured
`purelb_address_guard_restart_required` | Gauge | | 1 if the guard was enabled or disabled after the agent started; restart `lbnodeagent` to apply it fully

## Egress Metrics (LBNodeAgent)

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_egress_packets_total` | Counter | `ip`, `direction`, `role` | Packets of an address on this node. `direction`: `out` or `return`. `role`: `pod_node` or `announcer`. Addresses of `Redacted` groups are left out. Read from the kernel every reconcile, so up to about 30 s old
`purelb_egress_bytes_total` | Counter | `ip`, `direction`, `role` | The same, in bytes
`purelb_egress_datapath_packets_total` | Counter | `reason`, `action`, `family` | Packets the egress programs handled. `action`: `pass` or `drop`
`purelb_egress_hardening_drops_total` | Counter | `chain`, `family` | Packets the host hardening chains dropped. `chain`: `announce_in` (a new connection to an egress address, or from the tunnel), `out_src` (the host sourcing an egress address), `tun_fwd` (a forwarded packet to a node's tunnel port), `tun_out` (a host process or hostNetwork pod sending to a node's tunnel port), `tun_in` (a non-node, or an address other than this node's underlay address, at this node's tunnel port)
`purelb_egress_tunnel_peers_down` | Gauge | | Tunnel peers not answering this node's probes
`purelb_egress_orphan_pins` | Gauge | | Objects still pinned after egress was turned off and removed
`purelb_egress_nat_insert_failed_total` | Counter | `family` | eBPF stage: new flows dropped with no free port or a full table
`purelb_egress_conntrack_insert_failed_total` | Counter | | Netfilter stage, while the pod stage runs: new connections conntrack refused (the kernel's `insert_failed`), as when a slice has no free port. Node-wide, not only egress
`purelb_egress_nat_flows` | Gauge | | eBPF stage: NAT flows
`purelb_egress_nat_gc_skipped_total` | Counter | | eBPF stage: idle flows the NAT cleanup kept because a packet used them after its scan (the same source port opened again)
`purelb_egress_chain_reattached_total` | Counter | | eBPF stage: attached again at a chain's head after another program went ahead of it
`purelb_egress_forward_blocked` | Gauge | `family` | 1 while new flows are marked but none reaches its SNAT (the netfilter pod stage)
`purelb_egress_pod_stage_bypassed` | Gauge | `family` | 1 while selected pods' new flows leave their devices but none reaches the eBPF pod stage (their traffic leaves untranslated)
`purelb_egress_mark_conflict` | Gauge | | 1 while another rule uses the mark byte and egress can't move
`purelb_egress_mark_moves_total` | Counter | | Moves of the mark byte
`purelb_egress_repointed_slots_total` | Counter | | Slots repointed to the tunnel at a graceful shutdown
`purelb_egress_conntrack_deleted_total` | Counter | `reason` | Conntrack entries deleted: `slotRetired`, `podDeleted`, `markMoved`, `teardown`
`purelb_egress_cni_requests_total` | Counter | `op`, `result` | CNI plugin requests answered
`purelb_egress_cni_add_duration_seconds` | Histogram | | How long a CNI ADD waited
`purelb_egress_cni_add_waited_full_total` | Counter | | Selected pods' CNI ADDs that arrived while a full datapath apply ran, and waited for it
`purelb_egress_datapath_run_duration_seconds` | Histogram | `kind` | How long each datapath run took. `kind`: `full` (a full apply) or `pod` (a pod pass: only what new or gone pods need)
`purelb_egress_datapath_full_causes_total` | Counter | `cause` | Why full applies ran, each cause counted once per run: `start`, `spec` (the plan changed beyond its pods), `tunnel`, `rules`, `nft`, `addrs`, `links`, `search` (a pod whose device only a search finds), `fallback` (a pod pass fell short), `routes`, `marks`, `reconcile`, `retry`
`purelb_egress_pods_tagged_total` | Counter | `by` | Pod devices tagged, by the kind of run: `pod` or `full`
`purelb_egress_pod_pass_fallbacks_total` | Counter | `reason` | Pods a pod pass left to a full apply: `device` (the device the ADD named doesn't hold the pod's address, or is gone), `families` (not every address there yet), `error`
`purelb_egress_pod_repairs_total` | Counter | `what` | What a full apply changed for a pod a pod pass had tagged: `entry`, `link` (both should stay 0); `pod_src`: stale source-address entries it removed; and `overtaken`: a program another went ahead of, attached again (a CNI attaching late)
`purelb_egress_cni_snapshot_age_seconds` | Gauge | | Time since this agent wrote the CNI snapshot
`purelb_egress_cni_unrecorded_pods` | Gauge | | Pods with no plugin record
`purelb_egress_flow_log_events_total` | Counter | `event` | Flow log events
`purelb_egress_flow_log_overflows_total` | Counter | | Flow log events lost to a full socket buffer

## Egress Metrics (Allocator)

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_egress_policy_conditions_false` | Gauge | `condition`, `reason` | Policies with a condition False
`purelb_egress_agents_down` | Gauge | | Allocator: nodes egress is programmed on whose agent's Lease has lapsed
`purelb_egress_node_conditions_false` | Gauge | `condition`, `reason` | Nodes with an EgressNodeState condition False
`purelb_egress_node_address_faults` | Gauge | `reason` | Faults nodes report on addresses
`purelb_egress_slices` | Gauge | `ip`, `state` | An address's slices by state. Not reported for `Redacted` groups
`purelb_egress_slice_utilization_ratio` | Gauge | `ip` | Share of its usable slices in use, draining included. Not reported for `Redacted` groups
`purelb_egress_lagging_nodes` | Gauge | `egress` | Nodes evicted from a policy's gating for ack lag
`purelb_egress_policy_condition_false` | Gauge | `egress`, `condition`, `reason` | 1 for each False condition of each policy (`egress/<namespace>/<name>` or `clusteregress/<name>`). For dashboards; alert on `purelb_egress_policy_conditions_false`
`purelb_egress_node_condition_false` | Gauge | `node`, `condition`, `reason` | 1 for each False EgressNodeState condition of each node. For dashboards; alert on `purelb_egress_node_conditions_false`
`purelb_egress_address_announcers` | Gauge | `egress`, `ip`, `family`, `pool`, `placement`, `announcer` | Each address in a policy's status, valued by its number of announcers. `announcer` names the node when there is exactly one. 0 when no node announces it, or under a `Redacted` group (status leaves announcers empty)

## LBNodeAgent Election Results

Metric | Type | Labels | Description
-------|------|--------|------------
`purelb_lbnodeagent_election_wins_total` | Counter | | Total election wins on this node (this node won at least one address)
`purelb_lbnodeagent_election_losses_total` | Counter | | Total election losses on this node (this node lost an address it previously announced)
