---
title: "Annotations and Labels"
description: "Every annotation and label PureLB reads or sets."
weight: 20
---

## User-Settable Annotations

These annotations are set by users on Service resources to control PureLB behavior.

Annotation | Value | Description
-----------|-------|------------
`purelb.io/service-group` | ServiceGroup name | Select which ServiceGroup to allocate from. If not set, PureLB uses whichever ServiceGroup serves this Service's namespace, falling back to the one named `default`. Refused if the named ServiceGroup does not serve this namespace and enforcement is on — see [namespace restriction]({{< relref "/docs/configuration/service-groups#restricting-a-servicegroup-to-namespaces" >}}).
`purelb.io/addresses` | IP address(es) | Request a specific IP. For dual-stack, comma-separate: `"192.168.1.100,fd00:1::100"`. Must be within a ServiceGroup's pool, and subject to the same namespace restriction as `purelb.io/service-group` — pinning an address is a way of naming its ServiceGroup. Not supported for `external` (sidecar IPAM) pools.
`purelb.io/allow-shared-ip` | sharing key (string) | Enable IP sharing between services with the same key. Services must use different ports. Forces `externalTrafficPolicy: Cluster`.
`purelb.io/allow-local` | `"true"` | Override: allow `externalTrafficPolicy: Local` on local address pools. Not recommended -- local addresses are announced by a single node, so `Local` policy drops traffic when target pods aren't on that node.
`purelb.io/multi-pool` | `"true"` or `"false"` | Override the ServiceGroup's `multiPool` setting for this service.
`purelb.io/re-evaluate` | `"true"` | One-shot: the allocator checks the Service's addresses against its ServiceGroup's current pools and removes the annotation. Each address no pool contains any more is released and allocated again; addresses still in the pools, pinned addresses and external IPAM addresses are kept. See [Force Re-Evaluation]({{< relref "/docs/operations/services#force-re-evaluation" >}}).
`purelb.io/node-affinity` | `"service-endpoints"` | On a Service from a local pool, prefer a node with one of its Ready or Serving endpoints when electing the node that announces the address. Ignored for remote pools and for Services sharing an address (`purelb.io/allow-shared-ip`). If no such node is eligible, the election falls back to the usual choice and counts `purelb_election_affinity_fallback_total`.

## Egress Annotations and Labels

These apply to pods, namespaces and nodes rather than Services. See [Egress Policies]({{< relref "/docs/configuration/egress-policies" >}}).

Key | On | Set by | Description
----|----|--------|------------
`purelb.io/egress: "false"` | Pod (annotation) | User | Leaves the pod out of every Egress and ClusterEgress whose `optOut` is `Allowed`. The policy lists it under excluded pods with reason `OptedOut`.
`purelb.io/cluster-egress-admitted: "true"` | Namespace (label) | User | Admits the namespace to ClusterEgress policies with `namespaceScope: AdmittedOnly`.
`purelb.io/egress-capable: "true"` | Node (label) | Allocator | The node's datapath can run egress. Only these nodes have pods selected, or hold or advertise egress addresses. Don't set it by hand: the allocator sets and removes it from each node's EgressNodeState.
`purelb.io/egress-ready: "true"` | Lease `purelb-node-<node>` (annotation) | Node agent | The node's remote-pool egress addresses are in place, so pod nodes may send it traffic ([Where the Address Is Placed]({{< relref "/docs/configuration/service-groups#where-the-address-is-placed" >}})).

## PureLB-Set Annotations

These annotations are set by PureLB on Service resources. They are informational and should not be modified by users.

Annotation | Value | Description
-----------|-------|------------
`purelb.io/allocated-by` | `"PureLB"` | Marks services managed by PureLB.
`purelb.io/allocated-from` | ServiceGroup name | The ServiceGroup from which addresses were allocated.
`purelb.io/pool-type` | `"local"` or `"remote"` | The type of pool the address came from.
`purelb.io/announcing-IPv4` | `"node,interface,ip"` (see below) | Which node and interface is announcing each IPv4 address.
`purelb.io/announcing-IPv6` | `"node,interface,ip"` (see below) | Which node and interface is announcing each IPv6 address.
`purelb.io/skip-ipv6-dad` | `"true"` | Set when the ServiceGroup has `skipIPv6DAD` enabled.

The `purelb.io/announcing-*` value is a space-separated list of
`node,interface,ip` entries, one per announced address of that family (a
dual-stack or multi-pool Service has several):

```plaintext
purelb.io/announcing-IPv4: node1,enp1s0,192.0.2.10 node2,enp1s0,192.0.2.11
```

Each IP's entry is owned by the node that currently announces it. The
annotation is advisory and eventually consistent: it is set by the announcing
node and, if a node leaves the cluster abruptly, its entry can persist until
another node takes the address or the Service is recreated. For the
authoritative view of who is announcing an address, use `kubectl-purelb
services` (which cross-checks node leases) or the
`purelb_lbnodeagent_announced` metric, rather than reading the annotation
directly. Remote-pool Services carry no announcing annotation; all nodes
announce those addresses on the dummy interface.
