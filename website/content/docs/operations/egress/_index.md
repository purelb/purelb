---
title: "Using Egress"
description: "Give an application a fixed source address, check its policy and traffic, and remove it."
weight: 15
---

This page follows one egress policy from creation to removal. It assumes an administrator has enabled egress on the nodes and allowed it on a ServiceGroup ([Configuring Egress]({{< relref "/docs/configuration/egress-policies" >}})).

The examples use a namespace `shop` whose `client` pods connect to a partner's SFTP server at `203.0.113.10` and `2001:db8:ffff::10`. The output is from a five-node cluster, with names and addresses changed to documentation values.

## Giving an Application a Fixed Source Address

Find a ServiceGroup that allows egress:

```sh
kubectl get servicegroups -n purelb-system -o custom-columns='NAME:.metadata.name,EGRESS:.spec.egress.allowed'
```

```
NAME      EGRESS
default   <none>
egress    true
```

Create an Egress in the application's namespace, naming the group, the pods and the destinations:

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

```sh
kubectl apply -f partner-sftp.yaml
```

The policy works on pods that are already running as well as new ones; nothing needs restarting. (On Cilium's netkit mode, see [Egress and Your CNI]({{< relref "/docs/configuration/egress-cnis#cilium" >}}).) Every field is described in [Writing an Egress Policy]({{< relref "/docs/configuration/egress-policies#writing-an-egress-policy" >}}).

## Checking a Policy

```sh
kubectl get egress -n shop
```

```
NAME           GROUP    SERVICE   READY   PODS   IPV4   IPV6           AGE
partner-sftp   egress             True    2             2001:db8::10   3m3s
```

`READY` is `True` when every part of the policy works, and `PODS` counts the pods it selects. `IPV4` and `IPV6` show the policy's address in each family, empty for a family it has no address in. The status has the details of each address:

```sh
kubectl get egress partner-sftp -n shop -o yaml
```

```yaml
status:
  addresses:
  - address: 2001:db8::10
    announcers:
    - node-1
    capacity:
      active: 2
      draining: 0
      free: 13
      slicesTotal: 15
    family: IPv6
    placement: SingleAnnouncer
    pool: 2001:db8::/64
  - address: 192.0.2.10
    announcers:
    - node-1
    capacity:
      active: 2
      draining: 0
      free: 13
      slicesTotal: 15
    family: IPv4
    placement: SingleAnnouncer
    pool: 192.0.2.0/24
```

For each address:

- `announcers` are the nodes holding it (a local pool, `SingleAnnouncer`) or advertising it (a remote pool, `MultiAnnouncer`).
- `capacity` counts its port slices: `active` slices are in use by nodes with selected pods, `draining` ones are being given up, and `free` ones are left for more nodes.

### Conditions

`READY` is `True` only when each of these is `True`. A `False` one carries a reason and a message saying what to fix.

Condition | `True` means | Common reasons when `False`
----------|--------------|----------------------------
`Allocated` | The policy has its addresses | `PoolExhausted`, `PoolNotFound`, `FamilyUnavailable`, `PinUnavailable` (a fixed address is taken), `ServiceAddressShared`
`Contained` | The ServiceGroup allows everything the policy asks for | `EgressNotAllowed`, `FeatureNotAllowed`, `NamespaceNotServed`, `QuotaExceeded`, `PriorityClamped`, `ScopeUnbounded`, `ServiceNotFound`, `ServiceNotLoadBalancer`, `ServiceHasNoSelector`
`Announced` | Each address is held or advertised | `NoAnnouncer`, `SplitBrain`, `DADFailed`
`DatapathReady` | Every node with selected pods has programmed them | `NodesLagging`, `SlotsExhausted`
`DatapathCompatible` | Those nodes can run egress | `KernelTooOld`, `TooManyNodes`, `NATOutgoingRequired`
`Guarded` | The address guard protects the addresses on their holders | `GuardMapFull`, `GuardStandingDown`
`PortCapacity` | Every node has a slice | `SliceExhausted`, `ReservedPortAmbiguous`, `ReservedPortConflict`
`PolicyEffective` | No higher-priority policy takes its pods | `OutrankedBy`, `PartiallyOutranked`
`AddressUnique` | Nothing else uses the addresses | `AddressInUse`, `DADFailed`

Two more are warnings and don't affect `READY`: `UnderlayEncrypted=False` (the tunnel bypasses the cluster's WireGuard or IPsec) and `CNIEgressPolicy=False` (the CNI's own egress gateway could select the same pods).

### Excluded pods

A pod the selector matches but egress leaves out is listed with the reason:

```yaml
status:
  excludedPods:
  - namespace: shop
    pod: client-76dc6674cc-d92zb
    reason: OptedOut
```

Reason | Why
-------|----
`OptedOut` | The pod is annotated `purelb.io/egress: "false"` ([Opting a pod out](#opting-a-pod-out))
`HostNetwork` | The pod uses the host network
`NotStatefulSet` | A `PerPod` policy selected a pod that isn't part of a StatefulSet
`NodeUnsupported` | The pod's node can't run egress (it isn't labelled `purelb.io/egress-capable`)
`NamespaceNotInScope` | A ClusterEgress selected a namespace outside its scope: one its group doesn't serve, or, under `AdmittedOnly`, one without the admitted label
`Outranked` | A higher-priority policy takes the pod

### Events

```sh
kubectl get events -n shop --field-selector involvedObject.kind=Egress
```

```
TYPE     REASON             MESSAGE
Normal   AddressAllocated   192.0.2.10 allocated from ServiceGroup egress
Normal   AddressAllocated   2001:db8::10 allocated from ServiceGroup egress
Normal   SliceActivated     192.0.2.10 slice 1 active on node-4
Normal   SliceActivated     192.0.2.10 slice 2 active on node-5
Normal   SliceActivated     2001:db8::10 slice 1 active on node-4
Normal   SliceActivated     2001:db8::10 slice 2 active on node-5
Normal   AnnouncerJoined    2001:db8::10 announced by node-1
Normal   AnnouncerJoined    192.0.2.10 announced by node-1
```

The two client pods run on `node-4` and `node-5`, so each of those nodes has a slice of each address; `node-1` holds the addresses.

## Checking the Traffic

`kubectl purelb egress trace` says what happens to one flow from one pod:

```sh
kubectl purelb egress trace shop/client-76dc6674cc-6xtn5 --dst 203.0.113.10:22/tcp
```

```
Pod:          shop/client-76dc6674cc-6xtn5 on node-5
Destination:  203.0.113.10:22/TCP
Policy:       egress/shop/partner-sftp, priority 0: covers this destination
Winner:       egress/shop/partner-sftp (failurePolicy FailClosed)
Address:      192.0.2.10 ports 8192-12287 (Active)
Stage:        Netfilter
Holders:      node-1
Route:        tunnel
```

The flow leaves from `192.0.2.10`, with a source port in `node-5`'s slice, 8192 to 12287. `node-5` doesn't hold the address, so it sends the flow through the tunnel to `node-1`. Add `--live` to read the node's programmed state as well.

A destination the policy doesn't cover takes the CNI's normal path:

```sh
kubectl purelb egress trace shop/client-76dc6674cc-6xtn5 --dst 203.0.113.10:80/tcp
```

```
Pod:          shop/client-76dc6674cc-6xtn5 on node-5
Destination:  203.0.113.10:80/TCP
Policy:       egress/shop/partner-sftp, priority 0: doesn't cover this destination
Note:         no policy covers this flow: it takes the CNI's normal path
```

To see it from outside, capture at the destination. With each client pod connecting once over IPv4 and once over IPv6, the partner's server sees only the egress addresses, each pod's connection from its own node's slice:

```
IP 192.0.2.10.9179 > 203.0.113.10.22: Flags [S], ...
IP 192.0.2.10.7847 > 203.0.113.10.22: Flags [S], ...
IP6 2001:db8::10.11279 > 2001:db8:ffff::10.22: Flags [S], ...
IP6 2001:db8::10.6450 > 2001:db8:ffff::10.22: Flags [S], ...
```

## Where the Address Is

`kubectl purelb egress dump` shows one node's egress state. On a node with selected pods:

```sh
kubectl purelb egress dump --node node-5
```

```
Node node-5
  stage Netfilter, 0 NAT flows, 2 pod devices
  ADDRESS       HELD   SLICES     OUT POD  RETURN POD  OUT ANNOUNCER  RETURN ANNOUNCER
  192.0.2.10    false  2:node-5   14       10          0              0
  2001:db8::10  false  2:node-5   7        5           0              0
  slot 2: 192.0.2.10 ports 8192-12287
  slot 3: 2001:db8::10 ports 8192-12287
```

On the node holding the address:

```sh
kubectl purelb egress dump --node node-1
```

```
Node node-1
  DatapathReady=False ArpAnnounce: pool interfaces whose arp_announce isn't 2: eth1=0
  stage Unprobed, 0 NAT flows, 1 pod devices
  ADDRESS       HELD  SLICES                                     OUT POD  RETURN POD  OUT ANNOUNCER  RETURN ANNOUNCER
  192.0.2.10    true  1:0x8143915e9d32963c 2:0x8143925e9d3297ef  0        0           28             20
  2001:db8::10  true  1:0x8143915e9d32963c 2:0x8143925e9d3297ef  0        0           14             10
```

- `stage` is the node's pod stage: `Netfilter` or `EBPF` once a selected pod has started on the node, `Unprobed` before (see [LBNodeAgent: Egress]({{< relref "/docs/configuration/lbnodeagent#turning-it-on" >}})). The holder here has no pods of its own using the address, so it is `Unprobed`.
- `HELD` is whether this node holds the address.
- `OUT POD` and `RETURN POD` count packets from and back to this node's own pods. `OUT ANNOUNCER` and `RETURN ANNOUNCER` count packets this node relays as the address's holder, for pods on other nodes.
- A `slot` line is one of this node's slices, with its port range.
- A node fault is printed first. Here the holder's pool interface has `arp_announce=0`, which egress needs to be 2 ([Egress Node Settings]({{< relref "/docs/getting-started/prerequisites#egress-node-settings" >}})); `kubectl purelb status` reports it as a warning.

## Opting a Pod Out

A pod annotated `purelb.io/egress: "false"` is left out of every Egress that has `optOut: Allowed` (the default), and of a ClusterEgress only if it sets `optOut: Allowed`:

```sh
kubectl annotate pod -n shop client-76dc6674cc-d92zb purelb.io/egress=false
```

The policy now selects one pod and lists the other under `excludedPods` as `OptedOut`. The opted-out pod's traffic takes the CNI's normal path: the partner sees its node's own address, `198.51.100.14`. Its node no longer needs a slice, and gives it up:

```
Normal   SliceDraining      2001:db8::10 slice 1 draining on node-4
Normal   SliceDraining      192.0.2.10 slice 1 draining on node-4
```

Remove the annotation to select the pod again:

```sh
kubectl annotate pod -n shop client-76dc6674cc-d92zb purelb.io/egress-
```

## Changing and Removing a Policy

A change to a policy applies to running pods. A node that gains selected pods gets a slice; a node that loses its last one drains its slice, letting existing flows finish for at most 5 minutes.

Deleting a policy withdraws its addresses from the nodes, but keeps them allocated for the group's `releaseQuarantine` (1 hour by default) before they can go to another policy:

```
Normal   AddressQuarantined   2001:db8::10 quarantined until 2026-12-04T21:49:21Z
Normal   AddressQuarantined   192.0.2.10 quarantined until 2026-12-04T21:49:21Z
```

```sh
kubectl get egressaddresses -n purelb-system
```

```
NAME                                     ADDRESS        STATE         GROUP    TYPE    AGE
e-shop.partner-sftp-843ecbb0             192.0.2.10     Quarantined   egress   Local   6m22s
e-shop.partner-sftp-aca419f1             2001:db8::10   Quarantined   egress   Local   6m22s
```

## When Something Is Wrong

- `kubectl purelb status` summarizes egress across the cluster: policies not ready, nodes, and node faults.
- `kubectl purelb validate --live` checks each node's requirements.
- [Troubleshooting]({{< relref "/docs/operations/troubleshooting#egress" >}}) covers egress problems by symptom, and each [egress alert]({{< relref "/docs/operations/monitoring#egress-alerts" >}}) has a runbook. For Grafana, see [Egress dashboards]({{< relref "/docs/operations/monitoring#egress-dashboards" >}}).
