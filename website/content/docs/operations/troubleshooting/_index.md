---
title: "Troubleshooting"
description: "Diagnose common PureLB issues by symptom."
weight: 40
---

## Service Stuck in Pending

The Service has `type: LoadBalancer` but no external IP.

**Quick diagnosis:**
```sh
kubectl purelb inspect <namespace>/<service-name>
```

**Common causes:**

1. **No ServiceGroup exists.** Check `kubectl get servicegroups -n purelb-system`. PureLB needs at least one ServiceGroup.

2. **Pool exhausted.** Check `kubectl purelb pools`. If a pool shows 0 free addresses, allocate a larger range in the ServiceGroup.

3. **Allocator not running.** Check `kubectl get pods -n purelb-system`. The allocator pod must be Running.

4. **Wrong service-group annotation.** The `purelb.io/service-group` annotation must match an existing ServiceGroup name.

5. **Requested IP outside pool.** If using `purelb.io/addresses`, verify the address is within the ServiceGroup's pool range.

## Address Not Reachable (Local Pool)

The Service has an external IP but clients cannot reach it.

**Check which node is announcing:**
```sh
kubectl purelb services
```
This cross-checks node leases, so it shows the current announcer and flags a
stale one. Reading the `purelb.io/announcing-*` annotation directly with
`kubectl describe` can be misleading: the annotation is advisory and may retain
an entry for a node that has left the cluster (see the [annotations
reference]({{< relref "/docs/reference/annotations" >}})).

**Verify the address is on the node's interface:**
```sh
# SSH to the announcing node, or use the plugin:
kubectl purelb ip addr show <interface>
```

**Check GARP:**
```sh
# If GARP is enabled, verify packets are being sent:
kubectl purelb inspect <namespace>/<service>
```

**Common causes:**

1. **Switch ARP cache stale.** After failover, the switch may still send traffic to the old node. GARP should update this, but some switches are slow. Check `purelb_lbnodeagent_garp_sent_total` and `purelb_lbnodeagent_garp_errors_total` metrics.

2. **ARP settings not configured.** Without `arp_ignore=1` and `arp_announce=2`, other nodes may respond to ARP for the VIP. See [Prerequisites]({{< relref "/docs/getting-started/prerequisites#arp-behavior" >}}).

3. **No pods running.** Local pools use `externalTrafficPolicy: Cluster` so all nodes forward traffic. If traffic still doesn't reach pods, check that kube-proxy is healthy.

4. **The address guard is dropping the port.** With the [address guard]({{< relref "/docs/configuration/address-guard" >}}) enforcing, only the Service's own ports reach the address. `kubectl purelb inspect <namespace>/<service>` lists what it allows on each address; a client using any other port (or a NodePort on the VIP) is dropped by design. `purelb_address_guard_vip_packets_total{ip="<vip>"}` on the node's `:7472/metrics` shows the drops. Switch to `mode: monitor` to confirm: the traffic then flows and is counted as `would_drop`. A node can also have **stood down**: with the guard's default `failurePolicy: closed`, a node whose guard isn't working announces nothing. Conversely, if the guard seems to do nothing, it may be waiting for an agent restart: it is loaded only when the agent starts. `kubectl purelb guard` shows both, per node (`STANDING DOWN`, `RESTART REQUIRED`), along with where the guard is attached and whether another program runs before it; see [Checking it with kubectl purelb]({{< relref "/docs/configuration/address-guard#checking-it-with-kubectl-purelb" >}}). `kubectl purelb validate` says why a guard can't run, and the LBNodeAgent's Warning Events say what happened.

## Replies Leave by the Wrong NIC (Multi-NIC Nodes)

A local VIP on a NIC other than the default route's answers clients on its own subnet, but TCP connections to the Service from clients outside it time out. ping to the VIP may still work. The node routes the VIP's replies through the VIP's NIC itself; see [Multi-NIC Nodes: Reply Routing]({{< relref "/docs/configuration/lbnodeagent#multi-nic-nodes-reply-routing" >}}).

**From a console:**

```sh
# The announcing node's AnnouncingLocal event says "replies via <gateway> dev <nic>",
# or is a Warning when they aren't steered:
kubectl describe svc <service> -n <namespace>

# One line per node with unsteered VIPs, and why:
kubectl purelb status

# The gauge itself, from one node's agent:
kubectl get --raw "/api/v1/namespaces/purelb-system/pods/<lbnodeagent-pod>:7472/proxy/metrics" \
    | grep reply_unsteered

# What the agent did:
kubectl logs -n purelb-system <lbnodeagent-pod> | grep replyRoute
```

`reason="no_gateway"`: give the main table a default route out of the NIC, at any metric. `reason="mark_conflict"`: the agent's log names the rules that use the mark byte. Set the LBNodeAgent's `egress.markField` to a byte nothing else uses.

**On the node** (`kubectl purelb ip ...` runs `ip` on a node where k8gobgp runs; otherwise SSH or `kubectl debug node`):

```sh
ip rule show | grep -E '^(69|70|71):'      # local, main suppress_prefixlength 0, table 8000+n
ip -6 rule show | grep -E '^(69|70|71):'
ip route show table 8000                   # the NIC's default route
ip -6 route show table 8000
nft list table ip purelb_lb                # the VIPs and their marks
nft list table ip6 purelb_lb
sysctl net.ipv4.conf.<nic>.src_valid_mark  # 1 on a steered NIC
```

## Address Not Reachable (Remote Pool)

The Service has an external IP on kube-lb0 but clients cannot reach it.

**Check the address is on kube-lb0:**
```sh
kubectl purelb ip addr show kube-lb0
```

**Check BGP sessions:**
```sh
kubectl purelb bgp sessions --check
```

**Check route pipeline:**
```sh
kubectl purelb bgp dataplane --check
```

**Common causes:**

1. **BGP session not established.** Verify port 179 is open, ASN values are correct, and the upstream router is configured for peering.

2. **netlinkImport not configured.** Without `netlinkImport.enabled: true` and `interfaceList: ["kube-lb0"]` in the BGPConfiguration, k8gobgp won't advertise any routes.

3. **Upstream router not accepting routes.** Some routers reject `/32` routes by default. Check the router's BGP RIB.

4. **ECMP not enabled.** The upstream router must have ECMP enabled to use multiple next-hops.

5. **The address guard is dropping the port.** With the [address guard]({{< relref "/docs/configuration/address-guard" >}}) enforcing, only the Service's own ports reach the address. `kubectl purelb inspect <namespace>/<service>` lists what it allows on each address; a client using any other port (or a NodePort on the VIP) is dropped by design. `purelb_address_guard_vip_packets_total{ip="<vip>"}` on the node's `:7472/metrics` shows the drops. Switch to `mode: monitor` to confirm: the traffic then flows and is counted as `would_drop`. A node can also have **stood down**: with the guard's default `failurePolicy: closed`, a node whose guard isn't working announces nothing. Conversely, if the guard seems to do nothing, it may be waiting for an agent restart: it is loaded only when the agent starts. `kubectl purelb guard` shows both, per node (`STANDING DOWN`, `RESTART REQUIRED`), along with where the guard is attached and whether another program runs before it; see [Checking it with kubectl purelb]({{< relref "/docs/configuration/address-guard#checking-it-with-kubectl-purelb" >}}). `kubectl purelb validate` says why a guard can't run, and the LBNodeAgent's Warning Events say what happened.

## Election Issues

**Check election health:**
```sh
kubectl purelb election --check
```

**Check Leases directly:**
```sh
kubectl get leases -n purelb-system -l app=purelb
```

**Common causes:**

1. **Node not participating.** If a node's Lease is missing or expired, check the lbnodeagent pod logs on that node.

2. **Subnet not covered.** The address's subnet must be present in at least one node's Lease annotations. Add the interface to the LBNodeAgent's `interfaces` field if needed.

3. **Frequent winner changes.** Check `purelb_election_winner_changes_total`. Frequent changes may indicate Lease renewal failures (check `purelb_election_lease_renewal_failures_total`).

## BGP Sessions Not Establishing

```sh
kubectl purelb bgp sessions --check
```

**Common causes:**

1. **Port 179 blocked.** Ensure firewall allows TCP 179 between nodes and the upstream router.

2. **ASN mismatch.** The `peerAsn` in the BGPConfiguration must match the upstream router's configured ASN.

3. **Router ID conflict.** If multiple nodes auto-detect the same router ID, set it explicitly or use `${NODE_IP}`.

4. **No BGPConfiguration CR.** k8gobgp needs a `BGPConfiguration` CR named `default` in `purelb-system`.

## Configuration Validation

Run a comprehensive configuration check:

```sh
kubectl purelb validate --strict
```

This checks for:
- Overlapping address pools across ServiceGroups
- Subnets with no nodes (unreachable pools)
- Missing BGP configuration for remote pools
- LBNodeAgent configuration consistency

## Linux Networking Tools

PureLB uses standard Linux networking. You can observe its work with standard tools:

```sh
# Show addresses on all interfaces
ip addr show

# Show addresses on the dummy interface
ip addr show dev kube-lb0

# Show the routing table
ip route show

# Show the neighbor (ARP/NDP) table
ip neigh show
```

To run these inside a lbnodeagent pod:

```sh
kubectl purelb ip addr show
kubectl purelb ip route show
```

## Logging

PureLB uses two log levels:

- **Info** -- Normal operational messages (address allocation, election changes, BGP state transitions).
- **Debug** -- Code-level troubleshooting detail (netlink calls, election hash values, GARP packet traces).

To check logs:

```sh
kubectl logs -n purelb-system deployment/allocator
kubectl logs -n purelb-system daemonset/lbnodeagent -c lbnodeagent
kubectl logs -n purelb-system daemonset/lbnodeagent -c k8gobgp
```

## Egress

Start with `kubectl purelb status` and `kubectl get egress -A`: `Ready=False` names the condition and reason. Then:

- `kubectl purelb egress trace <ns/pod> --dst <address:port/protocol>`: which policy applies, the address and ports, who holds it and the route. `--live` adds what each node's datapath has.
- `kubectl purelb egress dump --node <node>`: the node's conditions, faults, addresses and slice owners, slots and packet counts by reason.
- `kubectl purelb validate --live`: kernel config, bpffs, forwarding, `arp_announce` and chain order on each node.

Pods slow to start on a node with egress (their CNI ADD waits): with the node's slices Active, an ADD waits only for the node to tag the pod's device. `purelb_egress_pods_tagged_total{by="pod"}` should rise with the pods; if `by="full"` rises instead, `purelb_egress_datapath_full_causes_total` says what made the node redo its whole datapath, and `purelb_egress_pod_pass_fallbacks_total` why it couldn't tag a pod on its own. The agent's Debug log has a line per pod pass (`op=egressPods`, `pod pass`) and per full apply (`op=egressDatapath`, `full apply`, with its causes).

Each alert in [Monitoring]({{< relref "/docs/operations/monitoring" >}}#egress-alerts) has a runbook.
