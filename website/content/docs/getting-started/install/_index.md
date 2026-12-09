---
title: "Install"
description: "Install PureLB with a manifest or with Helm, and check that it is running."
weight: 20
aliases: ["/docs/installation/helm/", "/docs/installation/manifest/"]
---

PureLB installs into the `purelb-system` namespace, from a manifest or a Helm chart. Check the [prerequisites]({{< relref "/docs/getting-started/prerequisites" >}}) first.

## What Each Install Includes

Every install runs the **allocator** (a Deployment) and a **node agent** on every node (the `lbnodeagent` DaemonSet), and creates a default **LBNodeAgent** resource that suits most clusters. Two parts are optional:

- **BGP**: the k8gobgp sidecar in each node agent pod, which advertises remote (routed) addresses. Needed only for remote pools.
- **Egress**: the egress RBAC, the node agent's egress host paths, and the `purelb-cni` DaemonSet. Installed, egress is idle: it does nothing until you [turn it on]({{< relref "/docs/getting-started/first-egress" >}}) in an LBNodeAgent.

Install | BGP | Egress
--------|-----|-------
`install-<version>.yaml` | Yes | Yes
`install-noegress-<version>.yaml` | Yes | No
`install-nobgp-<version>.yaml` | No | No
Helm chart, defaults | Yes | No
Helm, `--set egress.enabled=true` | Yes | Yes
Helm, `--set gobgp.enabled=false` | No | As `egress.enabled`

The manifest includes egress by default and the Helm chart doesn't. Either way, nothing changes on the nodes until an LBNodeAgent enables egress. Every install installs all the CRDs it needs; the Helm chart always installs the egress CRDs.

## Install

{{< tabs >}}

{{% tab "Manifest" %}}
Apply the CRDs first, then the install manifest. The manifest includes a default `LBNodeAgent`, which the API server accepts only once its CRD is registered.

```sh
VERSION=v0.17.0
kubectl apply -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-crds-${VERSION}.yaml
kubectl apply -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-${VERSION}.yaml
```

For the other variants, use the matching pair of files:

Variant | CRDs | Manifest
--------|------|---------
Without egress | `install-crds-noegress-${VERSION}.yaml` | `install-noegress-${VERSION}.yaml`
Without BGP (and without egress) | `install-crds-nobgp-${VERSION}.yaml` | `install-nobgp-${VERSION}.yaml`

Each release also publishes `SHA256SUMS` for its files.
{{% /tab %}}

{{% tab "Helm" %}}
From the chart repository:

```sh
VERSION=v0.17.0
helm repo add purelb https://purelb.io/charts
helm repo update
helm install --create-namespace --namespace=purelb-system purelb purelb/purelb --version ${VERSION}
```

or from the OCI registry, with no repository to add:

```sh
VERSION=v0.17.0
helm install --create-namespace --namespace=purelb-system purelb \
    oci://ghcr.io/purelb/purelb/charts/purelb --version ${VERSION}
```

Add these to either command as needed:

Option | Effect
-------|-------
`--set egress.enabled=true` | Installs egress, idle until an LBNodeAgent enables it
`--set gobgp.enabled=false` | Leaves out the k8gobgp sidecar
`--values my-values.yaml` | Any other [chart values]({{< relref "/docs/reference/helm-values" >}})

On k3s with its own flannel, egress's `purelb-cni` must find k3s's CNI directories:

```yaml
egress:
  enabled: true
  cni:
    confDir: /var/lib/rancher/k3s/agent/etc/cni/net.d
    binDir: /var/lib/rancher/k3s/data/cni
```

RKE2 uses the default paths.

A values file sets the rest the same way. For example, to let the allocator run on control-plane nodes and tune Gratuitous ARP:

```yaml
allocator:
  tolerations:
  - effect: NoSchedule
    key: node-role.kubernetes.io/control-plane
lbnodeagent:
  garpConfig:
    enabled: true
    count: 3
    interval: 500ms
```
{{% /tab %}}

{{< /tabs >}}

## Check That It's Running

```sh
kubectl get pods -n purelb-system -o wide
```

```plaintext
NAME                         READY   STATUS    RESTARTS   AGE   IP              NODE
allocator-79b8fdf567-9c4bt   1/1     Running   0          79s   10.244.2.20     node-3
lbnodeagent-8xkcs            2/2     Running   0          79s   192.0.2.103     node-3
lbnodeagent-cr5bs            2/2     Running   0          79s   192.0.2.101     node-1
lbnodeagent-q7dmb            2/2     Running   0          79s   192.0.2.102     node-2
purelb-cni-5tqh6             1/1     Running   0          79s   192.0.2.103     node-3
purelb-cni-9m2cd             1/1     Running   0          79s   192.0.2.102     node-2
purelb-cni-k45pw             1/1     Running   0          79s   192.0.2.101     node-1
```

There is one allocator, and one `lbnodeagent` pod per node: `2/2` with the k8gobgp sidecar, `1/1` without BGP. The `purelb-cni` pods are there only when egress is installed.

With the [kubectl-purelb plugin]({{< relref "/docs/operations/kubectl-plugin" >}}) installed, `kubectl purelb status` checks everything at once:

```plaintext
PureLB Cluster Status
=====================
Components:  Allocator 1/1 Running | LBNodeAgents 3/3 Running | k8gobgp 3/3 Running
Pools:       no pools exhausted
Election:    3/3 nodes healthy | 2 subnets covered
BGP:         not configured
Services:    0 services, 0 IPs | 0 problem(s)
Addr guard:  off

Overall: OK
```

PureLB has no address pool yet, so it can't give a Service an address. [Your first LoadBalancer Service]({{< relref "/docs/getting-started/first-service" >}}) creates one.

## What Gets Installed

Object | Name | Installed by
-------|------|-------------
Namespace | `purelb-system` | Manifests (Helm: `--create-namespace`)
CRDs, PureLB | `servicegroups.purelb.io`, `lbnodeagents.purelb.io` | Every install
CRDs, BGP | `configs.bgp.purelb.io`, `bgpnodestatuses.bgp.purelb.io` | With BGP, and always by Helm
CRDs, egress | `egresses`, `clusteregresses`, `egressendpoints`, `egressaddresses`, `egressmembers`, `egressnodestates` (all `.purelb.io`) | With egress, and always by Helm
Deployment | `allocator` | Every install
DaemonSet | `lbnodeagent` (with the `k8gobgp` sidecar when BGP is installed) | Every install
DaemonSet | `purelb-cni` | With egress
LBNodeAgent | `default` | Every install
FlowSchema | `purelb-lbnodeagent-leases`: gives the agents' Lease renewals the API server's leader-election priority ([Election]({{< relref "/docs/concepts/election#lease-traffic-priority" >}})) | Every install
ValidatingAdmissionPolicy | `purelb-egress-node-label`: limits the allocator's Node writes to the `purelb.io/egress-capable` label | With egress
RBAC | Service accounts, Roles and ClusterRoles for the allocator, the node agents, k8gobgp and egress | Every install, per part

No ServiceGroup is created: you define the address pools. The [security model]({{< relref "/docs/concepts/architecture#security" >}}) describes what each component may do.

## Install the kubectl Plugin

`kubectl-purelb` shows pools, Services, elections, BGP sessions and egress at a glance, and the walkthroughs use it. Download it for your platform from the [release]({{< relref "/docs/operations/kubectl-plugin#installation" >}}).

## Next

- [Your First LoadBalancer Service]({{< relref "/docs/getting-started/first-service" >}})
- [Your First Egress]({{< relref "/docs/getting-started/first-egress" >}})
- [Upgrading]({{< relref "/docs/migration/upgrading" >}}) an existing install
