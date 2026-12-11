---
title: "Managing Services"
description: "Create and manage LoadBalancer Services with PureLB annotations."
weight: 10
---

## Creating a LoadBalancer Service

Set `type: LoadBalancer` in your Service spec. PureLB watches for these services and allocates addresses automatically.

### Basic IPv4 Service

```yaml
apiVersion: v1
kind: Service
metadata:
  name: my-app
spec:
  type: LoadBalancer
  selector:
    app: my-app
  ports:
  - port: 80
    targetPort: 8080
```

### Dual-Stack Service

```yaml
apiVersion: v1
kind: Service
metadata:
  name: my-app
  annotations:
    purelb.io/service-group: default
spec:
  type: LoadBalancer
  ipFamilyPolicy: PreferDualStack
  ipFamilies:
  - IPv4
  - IPv6
  selector:
    app: my-app
  ports:
  - port: 80
    targetPort: 8080
```

`PreferDualStack` works on both single-stack and dual-stack clusters.

## Annotations

### Selecting a ServiceGroup

```yaml
annotations:
  purelb.io/service-group: routed
```

If omitted, PureLB uses the ServiceGroup named `default`.

### Requesting a Specific Address

```yaml
annotations:
  purelb.io/addresses: "192.168.1.100"
```

For dual-stack, comma-separate the addresses:

```yaml
annotations:
  purelb.io/addresses: "192.168.1.100,fd00:1::100"
```

The requested address must be within the ServiceGroup's pool range.

### Sharing an IP Address

Multiple services can share a single IP if they use different ports. Set the same sharing key on each service:

```yaml
# Service A
annotations:
  purelb.io/allow-shared-ip: "my-shared-vip"
---
# Service B
annotations:
  purelb.io/allow-shared-ip: "my-shared-vip"
```

ExternalTrafficPolicy is forced to `Cluster` for shared addresses.

### ExternalTrafficPolicy Local

`externalTrafficPolicy: Local` is supported for **remote address pools only**. This enables Direct Server Return (DSR): traffic arrives at the node and is delivered directly to the pod without traversing the CNI or being rewritten by kube-proxy. The original client source IP and destination address are preserved end-to-end. PureLB only adds the address to nodes running target pods, so BGP only advertises routes from those nodes.

```yaml
apiVersion: v1
kind: Service
metadata:
  name: my-app
  annotations:
    purelb.io/service-group: routed
spec:
  type: LoadBalancer
  externalTrafficPolicy: Local
  selector:
    app: my-app
  ports:
  - port: 80
    targetPort: 8080
```

For local address pools, PureLB always uses `externalTrafficPolicy: Cluster`. If a service with a local pool is set to `Local`, PureLB resets it to `Cluster` automatically.

### Multi-Pool Override

Override the ServiceGroup's `multiPool` setting for a specific service:

```yaml
annotations:
  purelb.io/multi-pool: "true"
```

### Force Re-Evaluation

PureLB keeps a Service's addresses once they are allocated. Changing a ServiceGroup's pools, or which ServiceGroup a Service names, doesn't move addresses the Service already has. The `re-evaluate` annotation asks the allocator to check them against the ServiceGroup's current pools:

```yaml
annotations:
  purelb.io/re-evaluate: "true"
```

It is one-shot: the allocator removes the annotation once it has processed the Service.

**What re-evaluate changes:**
- An address that no pool of the Service's ServiceGroup contains any more is released, and a new address of that family is allocated from the group's current pools. That happens when the group's ranges changed, or when the Service's `purelb.io/service-group` now names another group. Each family is checked separately.
- A [multi-pool]({{< relref "/docs/configuration/service-groups#multi-pool-allocation" >}}) Service gets an address in each range on a subnet that now has a node, where it has none yet. This also happens without re-evaluate, the next time the Service is processed: after any ServiceGroup or LBNodeAgent change, and at least every 10 minutes. Re-evaluate does it now.

**What it leaves alone:**
- An address still inside the group's pools, even if another range would now be chosen. Re-evaluate never swaps an address that is still valid.
- A multi-pool address on a subnet with no nodes left, while the address is still in the pool.
- An address pinned with `purelb.io/addresses` or `spec.loadBalancerIP`: change the pin instead.
- An address from an external IPAM ServiceGroup, whose pools can't tell PureLB which addresses they hold.
- Every address, when the ServiceGroup the Service names doesn't exist: the allocator logs that there is nowhere to move them.
- Which node announces an address. Elections follow node changes on their own.
- Other Services sharing the address. It moves for the re-evaluated Service only, so re-evaluate all of them together.

The old address is released before the new one is allocated. If the group has no free address of that family, the Service is left without one, with an `AllocationFailed` event, and gets one when another Service is deleted or the pool grows. Anything that uses the old address, such as DNS records or firewall rules, needs the new one.

`kubectl purelb services reevaluate` sets the annotation, re-evaluates the services sharing an address together, skips the ones that never move, and waits for the result:

```sh
kubectl purelb services reevaluate shop/web
```

```
Re-evaluate 1 Service(s):
  shop/web  192.0.2.201, 2001:db8::2
SERVICE   FAMILY  BEFORE       AFTER          RESULT
shop/web  IPv4    192.0.2.201  198.51.100.1   moved
shop/web  IPv6    2001:db8::2  2001:db8:1::2  moved
```

Add `--dry-run` to see what would change first. See the [plugin reference]({{< relref "/docs/reference/kubectl-plugin-reference" >}}#services-reevaluate) for selecting by ServiceGroup.

**Use it when:**
- a ServiceGroup's pool or subnet changed, and existing Services hold addresses outside the new ranges;
- a Service's `purelb.io/service-group` annotation now names another group;
- a multi-pool ServiceGroup gained a subnet, and you want existing Services to get addresses there now rather than at their next processing.

## Kubernetes Service Fields

Field | Description
------|------------
`spec.type` | Must be `LoadBalancer`
`spec.externalTrafficPolicy` | `Cluster` (default) or `Local` (remote pools only)
`spec.allocateLoadBalancerNodePorts` | Set to `false` to skip NodePort allocation (recommended)
`spec.loadBalancerClass` | Set to `purelb.io/purelb` to explicitly target PureLB (useful with multiple LB controllers)
`spec.ipFamilyPolicy` | `SingleStack`, `PreferDualStack`, or `RequireDualStack`
`spec.ipFamilies` | `[IPv4]`, `[IPv6]`, or `[IPv4, IPv6]`

## Reading Service Status

PureLB adds informational annotations to allocated services:

```sh
kubectl describe svc my-app
```

```plaintext
Annotations:  purelb.io/allocated-by: PureLB
              purelb.io/allocated-from: default
              purelb.io/pool-type: local
              purelb.io/announcing-IPv4: node1,enp1s0,192.0.2.10
              purelb.io/service-group: default
```

Annotation | Description
-----------|------------
`purelb.io/allocated-by` | Set to `PureLB` on services PureLB manages
`purelb.io/allocated-from` | ServiceGroup that provided the address
`purelb.io/pool-type` | `local` or `remote`
`purelb.io/announcing-IPv4` | Space-separated `node,interface,ip` entries, one per announced IPv4 address (advisory; see the [annotations reference]({{< relref "/docs/reference/annotations" >}}))
`purelb.io/announcing-IPv6` | Space-separated `node,interface,ip` entries, one per announced IPv6 address

For detailed inspection, use the [kubectl plugin]({{< relref "/docs/operations/kubectl-plugin" >}}):

```sh
kubectl purelb inspect default/my-app
```

## Complete Annotation Reference

See [Annotations and Labels]({{< relref "/docs/reference/annotations" >}}) for the full list.
