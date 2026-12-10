---
title: "Egress Policies"
description: "Egress and ClusterEgress policies: which pods, which destinations, which address."
weight: 30
aliases: ["/docs/configuration/egress/"]
---

{{< badge style="info" title="Egress" value="beta" >}}

An egress policy gives the pods it selects a stable source address from a PureLB pool for the destinations it covers. An **Egress** lives in an application's namespace and selects pods there; a **ClusterEgress** is an administrator's policy across namespaces. [Egress]({{< relref "/docs/concepts/egress" >}}) explains how they work, and [Your First Egress]({{< relref "/docs/getting-started/first-egress" >}}) walks through one.

## Before You Start

A policy works once two things are in place:

1. **Egress is on** for the nodes, in their LBNodeAgent: [LBNodeAgent egress]({{< relref "/docs/configuration/lbnodeagent#egress" >}}).
2. **A ServiceGroup allows egress**, and sets what policies using it may do: [ServiceGroup egress]({{< relref "/docs/configuration/service-groups#egress" >}}).

Once a policy exists, [Using Egress]({{< relref "/docs/operations/egress" >}}) shows how to check it and its traffic.

## Writing an Egress Policy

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
