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

`destinations` decides which of the selected pods' connections leave from the egress address. A connection the policy takes leaves from its address. A connection it doesn't take is **not dropped**: it leaves exactly as it would without egress, through the CNI's normal path, which usually translates it to the node's address.

A connection is the policy's when its destination matches an `include` entry and no `exclude` entry. This policy takes everything except one network:

```yaml
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
    exclude:
    - cidrs: ["198.51.100.0/24", "2001:db8:100::/64"]
```

#### Writing an entry

`include` (required) and `exclude` are lists of entries:

Field | What it does
------|-------------
`cidrs` | The destination networks, at most 64. Prefixes only: one host is `/32` or `/128`, and a bare address is refused (`cidrs must be CIDRs`).
`ports` | Optional, at most 32. Without it, every protocol and port matches, ICMP included.
`ports[].protocol` | `TCP` (the default), `UDP` or `SCTP`.
`ports[].port`, `ports[].endPort` | A destination port, or the range `port` to `endPort`.

- **`protocol` defaults to `TCP`.** `{port: 53}` is TCP port 53 only; DNS over UDP needs its own `{protocol: UDP, port: 53}`.
- **An entry with `ports` matches only the protocols it lists.** ICMP never matches an entry that has `ports`.
- **Each family is listed on its own.** `0.0.0.0/0` covers no IPv6 traffic; add `::/0`.
- **Limits:** 1 to 32 `include` entries and up to 32 `exclude` entries.

Everything except your own DNS servers, over TCP and UDP:

```yaml
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
    exclude:
    - cidrs: ["198.51.100.53/32", "2001:db8:100::53/128"]
      ports:
      - protocol: UDP
        port: 53
      - protocol: TCP
        port: 53
```

Only a partner's media ports:

```yaml
  destinations:
    include:
    - cidrs: ["203.0.113.0/24"]
      ports:
      - protocol: UDP
        port: 10000
        endPort: 20000
```

#### What exclude means

`exclude` takes a destination out of **this policy**. It doesn't drop the traffic, and it doesn't keep other policies away from it:

- If another policy selecting the same pod covers the destination, that policy may take it. A pod's policies are tried in rank order (see [Overlapping policies](#overlapping-policies)), and the first that includes the destination and doesn't exclude it supplies the address.
- If no policy takes it, the connection leaves as it would without egress.

Here a policy takes everything except TCP port 8081 at the far end, `203.0.113.10`. A connection to port 8080 leaves from the egress address; one to port 8081 leaves from the node's address, `192.0.2.103`, after the CNI's translation:

```yaml
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
    exclude:
    - cidrs: ["203.0.113.10/32", "2001:db8:ffff::10/128"]
      ports:
      - port: 8081
```

```
$ kubectl purelb egress trace shop/egress-pod-797bdd445c-gxkw9 --dst 203.0.113.10:8080/tcp
Pod:          shop/egress-pod-797bdd445c-gxkw9 on node-3
Destination:  203.0.113.10:8080/TCP
Policy:       egress/shop/everything-but-8081, priority 0: covers this destination
Winner:       egress/shop/everything-but-8081 (failurePolicy FailClosed)
Address:      192.0.2.11 ports 4096-8191 (Active)
Stage:        Netfilter
Holders:      node-2
Route:        tunnel

$ kubectl purelb egress trace shop/egress-pod-797bdd445c-gxkw9 --dst 203.0.113.10:8081/tcp
Pod:          shop/egress-pod-797bdd445c-gxkw9 on node-3
Destination:  203.0.113.10:8081/TCP
Policy:       egress/shop/everything-but-8081, priority 0: doesn't cover this destination
Note:         no policy covers this flow: it takes the CNI's normal path
```

`kubectl purelb egress trace` answers this for any pod and destination: which policies cover it, which one wins, and the address and slice it leaves from.

With two policies, the lower-ranked one takes what the higher one excludes. Here `internet` (priority 10) excludes the far end, and `partner` (priority 0) includes only the far end:

```
$ kubectl purelb egress trace shop/egress-pod-797bdd445c-gxkw9 --dst 203.0.113.10:8080/tcp
Pod:          shop/egress-pod-797bdd445c-gxkw9 on node-3
Destination:  203.0.113.10:8080/TCP
Policy:       egress/shop/internet, priority 10: doesn't cover this destination
Policy:       egress/shop/partner, priority 0: covers this destination
Winner:       egress/shop/partner (failurePolicy FailClosed)
Address:      192.0.2.12 ports 4096-8191 (Active)
Stage:        Netfilter
Holders:      node-1
Route:        tunnel
```

`partner` reports `PolicyEffective=False PartiallyOutranked` here even though it takes the far end's traffic: the check behind that condition compares `include` networks only, and ignores excludes and ports.

#### What egress never takes

Whatever `include` says, these connections leave as they would without egress:

- **Connections into the pod.** Only connections the pod opens are classified. Replies to a LoadBalancer's clients, or to any other connection into the pod, keep their addresses.
- **Destinations inside the cluster:** every node's pod CIDRs, the Service CIDRs, every node's InternalIP and ExternalIP, the API server's addresses, the node's own addresses, and the pod routes the node has through other nodes. Also link-local, multicast and broadcast, and the LBNodeAgent's `excludedNetworks` and `podNetworks` (see [Node Settings]({{< relref "/docs/configuration/lbnodeagent#node-settings" >}})).
- **A family the policy has no address in.** A `SingleStack` policy that includes `::/0` doesn't take IPv6; nor does a policy whose address in a family isn't allocated (see [When egress isn't ready](#when-egress-isnt-ready)).

The nodes' subnets aren't cluster networks: only the nodes' own addresses are. Other hosts on those subnets, such as a router, a storage server or a DNS server, are egress destinations when an `include` covers them. Exclude them in the policy, or add them to the LBNodeAgent's `excludedNetworks` to keep them out of every policy on those nodes.

#### Protocols

A `Hash` address shares its ports between nodes, so it carries only TCP, UDP, SCTP and ICMP echo (ping). A connection in another protocol to a destination the policy takes is dropped under `FailClosed`, and leaves as it would without egress under `FailOpen`. A `PerPod` address carries every protocol. To keep such traffic working on a `Hash` policy, exclude its destinations.

#### Changing destinations

A change applies to new connections. A connection that was already open keeps the address it started with until it closes.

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

`failurePolicy` decides what happens to the connections a policy takes, in a family where it has an address, while this node's slice of that address isn't active yet:

- `FailClosed` (default) drops them until the slice is active.
- `FailOpen` lets them leave as they would without egress.

Either way, connections to destinations the policy doesn't take are never held.

A policy applies only in the families it has an address in. While it has none in a family, for example `Allocated=False` because a pinned address isn't in the group's pool, its pods' traffic in that family leaves as it would without egress, under `FailClosed` too. Check that a policy is `Ready` before relying on it.

When a selected pod starts, the CNI plugin waits up to 25 seconds for its slice before letting it start. A `FailClosed` pod doesn't start at all on a node that can't run egress, or while a node's first selected pods wait for its eBPF stage: the CNI plugin fails its ADD and kubelet retries.

### Overlapping policies

When policies select the same pod and destination, the one with the higher `priority` wins: 0 to 999 for an Egress (default 0), and 1000 or more for a ClusterEgress, which always ranks above every Egress. The losing policy reports `PolicyEffective=False`: `OutrankedBy` when it loses every pod, `PartiallyOutranked` when it loses some pods or destinations. A pod it loses appears in its excluded pods as `Outranked`.

### Conntrack helpers

`helpers` (FTP, SIP, H323) work on `PerPod` addresses, and the group must list them. Each needs the kernel's `nf_conntrack_<h>`, loaded on demand, and `nf_nat_<h>`, which nothing loads for you: add it to your node's module list. H.323 is IPv4 only. A helper that can't run reports `HelpersUnsupported`.

## ClusterEgress

A ClusterEgress is an egress policy that a cluster administrator writes for pods in several namespaces. Use one when the source address is the platform's decision rather than the application's: every pod of a team, say, leaves from the one address the team's firewall rules allow. Three things set it apart from an Egress:

- **It is cluster-scoped.** Creating one needs a ClusterRole bound cluster-wide; a RoleBinding in a namespace can't grant it, so a team that runs its own namespaces can't write or change one.
- **It outranks every Egress.** Its `priority` is 1000 or more, so where it and an Egress select the same pod and destination, the ClusterEgress wins. Between ClusterEgresses the higher priority wins, and on a tie the older policy.
- **Pods can't opt out** unless the policy sets `optOut: Allowed`. The `purelb.io/egress: "false"` annotation that leaves a pod out of an Egress is ignored by default.

Otherwise it works like an Egress: one address per family by default, shared by the pods of every namespace it selects, with each node given its own slice of source ports.

### Which namespaces it reaches

Four checks decide whose pods a ClusterEgress selects:

1. **`namespaceSelector` matches the namespace.**
2. **The scope is bounded.** The selector must name its namespaces through the `kubernetes.io/metadata.name` label, in `matchLabels` or with the `In` operator, or the ServiceGroup must list its `namespaces`. A policy that does neither reports `Contained=False ScopeUnbounded` and selects no pods.
3. **The ServiceGroup serves the namespace.** A group that lists no `namespaces` serves every namespace; one that lists them serves those. A namespace that another group's `enforceNamespaces` confines is out of reach as well (see [Restricting a ServiceGroup to Namespaces]({{< relref "/docs/configuration/service-groups#restricting-a-servicegroup-to-namespaces" >}})).
4. **With `namespaceScope: AdmittedOnly`**, the namespace also carries the label `purelb.io/cluster-egress-admitted: "true"`. The default, `Respect`, skips this check.

The bounded scope is there because of who can set labels. The API server sets `kubernetes.io/metadata.name` to the namespace's name, and nobody can change it. Any other label can be added by whoever may edit the namespace, so a selector on `team: a` alone would let a namespace's owner put their pods under the policy, and onto its address. `AdmittedOnly` turns the same fact around: the policy's author and whoever may label namespaces must both agree before a namespace's pods are selected.

The pods of a namespace that passes the first check and fails a later one are listed in the policy's status as `NamespaceNotInScope`, not selected. Their traffic leaves as it would without the policy.

### ClusterEgress fields

A ClusterEgress has every field of an Egress except `serviceRef`, so `Inherit` isn't available. These fields differ:

Field | Default | What it does
------|---------|-------------
`serviceGroup` | required | The ServiceGroup to allocate from.
`namespaceSelector` | required | The namespaces whose pods it selects, bounded as [described above](#which-namespaces-it-reaches).
`podSelector` | required | The pods in those namespaces. `{}` selects every pod.
`namespaceScope` | `Respect` | `Respect`: the namespaces the group serves. `AdmittedOnly`: those of them labelled `purelb.io/cluster-egress-admitted: "true"`.
`priority` | `1000` | 1000 or more.
`optOut` | `Denied` | `Allowed` lets pods leave with the `purelb.io/egress: "false"` annotation.

### Group and node limits

- **A ServiceGroup can refuse ClusterEgresses.** With `tenancy.allowClusterEgress: false` a ClusterEgress on the group reports `Contained=False ClusterEgressNotAllowed`.
- **The Egress-only limits don't apply.** A ServiceGroup's `priorityCeiling` and `maxEgressesPerNamespace` limit Egresses; a ClusterEgress is neither clamped nor counted.
- **Nodes can keep room for ClusterEgresses.** A node has 127 slots, one for each policy address with pods on the node. An LBNodeAgent's `reservedClusterSlots` keeps that many for ClusterEgresses, so Egresses can't fill a node before a platform policy reaches it ([Node Settings]({{< relref "/docs/configuration/lbnodeagent#node-settings" >}})).

### A team's namespaces, step by step

Team A runs `team-a-web` and `team-a-jobs`, and its partner allows one address per family. This policy names both namespaces, so its scope is bounded whatever the group lists:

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

A ClusterEgress has no namespace, so `kubectl` and the plugin take its name alone:

```
$ kubectl get clusteregress
NAME     GROUP    READY   PODS   IPV4         IPV6           AGE
team-a   egress   True    2      192.0.2.20   2001:db8::20   10s

$ kubectl purelb egress inspect team-a
Policy:         clusteregress/team-a
ServiceGroup:   egress
Priority:       1000
FailurePolicy:  FailClosed
Ready:          True
Selected pods:  2
...
Addresses:
  IPv6  2001:db8::20  pool 2001:db8::/64   SingleAnnouncer  announcers node-3  slices 2 active, 0 draining, 13 free of 15
  IPv4  192.0.2.20    pool 192.0.2.0/24    SingleAnnouncer  announcers node-2  slices 2 active, 0 draining, 13 free of 15

Slices:
  node-3  192.0.2.20    ports 4096-8191   Active
  node-5  192.0.2.20    ports 8192-12287  Active
  node-3  2001:db8::20  ports 4096-8191   Active
  node-5  2001:db8::20  ports 8192-12287  Active

Selected pods:
  node-3  team-a-web/egress-pod-797bdd445c-sfhk4
  node-5  team-a-jobs/egress-pod-797bdd445c-gl9cl
...
```

The selected pods carry their namespace. Each namespace here runs one pod of [egress-pod]({{< relref "/docs/reference/test-apps#egress-pod" >}}), and a host outside the cluster at `203.0.113.10` / `2001:db8:ffff::10` runs [echo-server]({{< relref "/docs/reference/test-apps#running-a-far-end" >}}), which prints the source address it sees. Both namespaces leave from the team's address, each from its own node's ports:

```
$ kubectl -n team-a-web exec deploy/egress-pod -- wget -qO- http://203.0.113.10:8080/ | grep -o 'tcp_peer_src *= [^ ]*'
tcp_peer_src         = 192.0.2.20:7824
$ kubectl -n team-a-web exec deploy/egress-pod -- wget -qO- 'http://[2001:db8:ffff::10]:8080/' | grep -o 'tcp_peer_src *= [^ ]*'
tcp_peer_src         = [2001:db8::20]:7473
$ kubectl -n team-a-jobs exec deploy/egress-pod -- wget -qO- http://203.0.113.10:8080/ | grep -o 'tcp_peer_src *= [^ ]*'
tcp_peer_src         = 192.0.2.20:9557
$ kubectl -n team-a-jobs exec deploy/egress-pod -- wget -qO- 'http://[2001:db8:ffff::10]:8080/' | grep -o 'tcp_peer_src *= [^ ]*'
tcp_peer_src         = [2001:db8::20]:11372
```

A ClusterEgress's events are in the `default` namespace:

```sh
kubectl get events -n default --field-selector involvedObject.kind=ClusterEgress
```

**Selecting by your own label instead.** With `matchLabels: {team: a}` in place of the name list, and a group that lists no `namespaces`, the policy doesn't run:

```
$ kubectl get clusteregress team-a
NAME     GROUP    READY   PODS   IPV4   IPV6   AGE
team-a   egress   False                        5s

$ kubectl get clusteregress team-a -o jsonpath='{.status.conditions[?(@.type=="Contained")].reason}: {.status.conditions[?(@.type=="Contained")].message}'
ScopeUnbounded: namespaceSelector must constrain kubernetes.io/metadata.name, or ServiceGroup egress must list its namespaces
```

**Requiring admission.** With `namespaceScope: AdmittedOnly`, only the namespaces labelled as admitted are selected. Admitting `team-a-web` alone leaves `team-a-jobs` out:

```
$ kubectl label namespace team-a-web purelb.io/cluster-egress-admitted=true
$ kubectl patch clusteregress team-a --type=merge -p '{"spec":{"namespaceScope":"AdmittedOnly"}}'
$ kubectl purelb egress inspect team-a
...
Slices:
  node-3  192.0.2.20    ports 4096-8191   Active
  node-5  192.0.2.20    ports 8192-12287  Draining
  node-3  2001:db8::20  ports 4096-8191   Active
  node-5  2001:db8::20  ports 8192-12287  Draining

Selected pods:
  node-3  team-a-web/egress-pod-797bdd445c-sfhk4

Excluded pods:
  team-a-jobs/egress-pod-797bdd445c-gl9cl  NamespaceNotInScope
...

$ kubectl -n team-a-jobs exec deploy/egress-pod -- wget -qO- http://203.0.113.10:8080/ | grep -o 'tcp_peer_src *= [^ ]*'
tcp_peer_src         = 198.51.100.15:27942
```

`node-5` no longer has a selected pod, so its slices drain. The `team-a-jobs` pod's traffic leaves as it would without the policy, here from its node's address.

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

A ClusterEgress across a team's namespaces is walked through, with its output, in [A team's namespaces, step by step](#a-teams-namespaces-step-by-step).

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
