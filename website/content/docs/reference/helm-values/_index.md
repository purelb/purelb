---
title: "Helm Values"
description: "Complete reference for all PureLB Helm chart configuration values."
weight: 40
---

## Image

Value | Type | Default | Description
------|------|---------|------------
`image.repository` | string | (set by chart) | Container image repository
`image.pullPolicy` | string | `IfNotPresent` | Image pull policy
`image.tag` | string | (chart appVersion) | Image tag override

## General

Value | Type | Default | Description
------|------|---------|------------
`nameOverride` | string | `""` | Override chart name
`fullnameOverride` | string | `""` | Override full release name
`defaultAnnouncer` | string | `"PureLB"` | When `"PureLB"`, handle services without `loadBalancerClass`. Set to anything else to require explicit `loadBalancerClass: purelb.io/purelb`.
`priorityClassName` | string | `""` | PriorityClass for allocator and lbnodeagent pods
`memberlistSecretKey` | string | (deprecated) | **Deprecated.** No longer used. Kept for backward compatibility.

## Lease Configuration

Value | Type | Default | Description
------|------|---------|------------
`leaseConfig.leaseDuration` | string | `"10s"` | How long a Lease is valid before expiry. Each LBNodeAgent renews its Lease every half of this
`leaseConfig.renewDeadline` | string | `"7s"` | Accepted but not used: changing it has no effect
`leaseConfig.retryPeriod` | string | `"2s"` | Accepted but not used: changing it has no effect

## ServiceGroup

Value | Type | Default | Description
------|------|---------|------------
`serviceGroup.name` | string | `"default"` | Name of the ServiceGroup to create
`serviceGroup.create` | bool | `false` | Create a default ServiceGroup during install
`serviceGroup.spec` | object | `{}` | ServiceGroup spec (e.g., `local.v4pool.subnet`, `local.v4pool.pool`, `local.v4pool.aggregation`)

## LBNodeAgent

Value | Type | Default | Description
------|------|---------|------------
`lbnodeagent.minReadySeconds` | int | `30` | Seconds a new lbnodeagent pod must stay Ready before the rollout moves to the next node; gives BGP sessions time to re-establish. Readiness does not track BGP sessions, so this is what paces a rollout
`lbnodeagent.updateStrategy` | object | `RollingUpdate`, `maxUnavailable: 1` | DaemonSet update strategy. Set `type: OnDelete` to roll one node at a time by hand (canary)
`lbnodeagent.localInterface` | string | `"default"` | Interface for local address announcement
`lbnodeagent.dummyInterface` | string | `"kube-lb0"` | Dummy interface for remote addresses
`lbnodeagent.garpConfig` | object | (not set) | GARP configuration: `enabled`, `count`, `interval`, `initialDelay`
`lbnodeagent.addressGuard` | object | (not set) | [Address guard](/docs/configuration/address-guard/): `mode`, `hook`, `failurePolicy`, `allowedProtocols`, `extraInterfaces`, `excludeInterfaces`. Not set means off
`lbnodeagent.containerSecurityContext` | object | (see below) | Container security context
`lbnodeagent.tolerations` | []object | `[]` | Pod tolerations
`lbnodeagent.nodeSelector` | object | | Node selector labels

Default lbnodeagent security context: `runAsUser: 0`, `capabilities: [NET_ADMIN, NET_RAW, BPF]`, `readOnlyRootFilesystem: false`. `BPF` is for the address guard: if you override `containerSecurityContext`, keep it, or a configured guard can't load and VIPs are not filtered.

## Allocator

Value | Type | Default | Description
------|------|---------|------------
`allocator.containerSecurityContext` | object | (see below) | Container security context
`allocator.tolerations` | []object | `[]` | Pod tolerations
`allocator.securityContext` | object | (see below) | Pod security context

Default allocator security context: `runAsNonRoot: true`, `runAsUser: 65534`, `readOnlyRootFilesystem: true`, `capabilities: drop all`.

## Egress

[Egress]({{< relref "/docs/concepts/egress" >}}) is off by default in the chart. The egress CRDs are always installed, because Helm can't template `crds/`.

Value | Type | Default | Description
------|------|---------|------------
`egress.enabled` | bool | `false` | Install egress's RBAC, host paths and the purelb-cni DaemonSet. Egress then stays idle until an LBNodeAgent sets [`spec.egress.enabled`]({{< relref "/docs/configuration/lbnodeagent#egress" >}})
`egress.cni.confDir` | string | `"/etc/cni/net.d"` | The node's CNI configuration directory, as the container runtime reads it. k3s with its own flannel: `/var/lib/rancher/k3s/agent/etc/cni/net.d`. RKE2 uses the default
`egress.cni.binDir` | string | `"/opt/cni/bin"` | The node's CNI plugin directory. k3s with its own flannel: `/var/lib/rancher/k3s/data/cni`. RKE2 uses the default
`egress.cni.resources` | object | requests `cpu: 5m`, `memory: 40Mi`; limits `memory: 64Mi` | purelb-cni container resources
`egress.uninstallHook.timeout` | string | `"4m"` | How long the pre-delete hook waits for each node to tear egress down. A node that doesn't fails the uninstall, naming it. Keep it under `helm uninstall --timeout` (5m by default)

## Safety Checks

The chart refuses some installs and upgrades that would leave the cluster broken. Each check can be skipped, for emergencies only.

Value | Type | Default | Description
------|------|---------|------------
`skipCRDVersionCheck` | bool | `false` | Skip the check that the cluster's PureLB CRDs are from this release. Helm never upgrades `crds/`: apply `install-crds-<version>.yaml` first (see [Upgrading]({{< relref "/docs/migration/upgrading" >}}))
`skipEgressDowngradeCheck` | bool | `false` | Skip refusing a downgrade to a release older than the one that programmed egress on a node. Disable egress first instead
`skipEgressOffCheck` | bool | `false` | Skip refusing `egress.enabled: false` while a node has egress programmed. Without egress's RBAC and purelb-cni, the agents can't tear it down. Disable egress in every LBNodeAgent first instead

## k8gobgp Sidecar

Value | Type | Default | Description
------|------|---------|------------
`gobgp.enabled` | bool | `true` | Enable k8gobgp BGP sidecar in the lbnodeagent DaemonSet
`gobgp.image.repository` | string | `ghcr.io/purelb/k8gobgp` | k8gobgp container image
`gobgp.image.tag` | string | `"0.2.9"` | k8gobgp image tag
`gobgp.image.pullPolicy` | string | `IfNotPresent` | Image pull policy
`gobgp.containerSecurityContext` | object | (see below) | Container security context
`gobgp.resources.requests.cpu` | string | `250m` | CPU request
`gobgp.resources.requests.memory` | string | `128Mi` | Memory request
`gobgp.resources.limits.cpu` | string | `1000m` | CPU limit
`gobgp.resources.limits.memory` | string | `512Mi` | Memory limit

Default k8gobgp security context: `capabilities: [NET_ADMIN, NET_BIND_SERVICE, NET_RAW]`, `readOnlyRootFilesystem: true`.

## Prometheus Monitoring

Value | Type | Default | Description
------|------|---------|------------
`Prometheus.allocator.Metrics.enabled` | bool | `false` | Create metrics Service for allocator
`Prometheus.allocator.serviceMonitor.enabled` | bool | `false` | Create ServiceMonitor for allocator
`Prometheus.allocator.serviceMonitor.extraLabels` | object | `{}` | Additional labels on ServiceMonitor
`Prometheus.allocator.serviceMonitor.endpoints` | []object | port `metrics`, `honorLabels` | Endpoints to scrape; `honorLabels` keeps the metrics' own `node`, `service` and `namespace` labels. Setting it replaces the default
`Prometheus.allocator.prometheusRules.enabled` | bool | `false` | Create PrometheusRules for allocator
`Prometheus.allocator.prometheusRules.namespace` | string | `""` | Namespace for PrometheusRules
`Prometheus.allocator.prometheusRules.rules` | []object | `[]` | Alert rules
`Prometheus.lbnodeagent.Metrics.enabled` | bool | `false` | Create metrics Service for lbnodeagent
`Prometheus.lbnodeagent.serviceMonitor.enabled` | bool | `false` | Create ServiceMonitor for lbnodeagent
`Prometheus.lbnodeagent.serviceMonitor.extraLabels` | object | `{}` | Additional labels on ServiceMonitor
`Prometheus.lbnodeagent.serviceMonitor.endpoints` | []object | port `metrics`, `honorLabels`, `node` relabel | Endpoints to scrape; the default labels each series with its pod's `node`, which the Grafana dashboards group by, and `honorLabels` keeps the metrics' own `service` and `node` labels. Setting it replaces the default
`Prometheus.lbnodeagent.prometheusRules.enabled` | bool | `false` | Create PrometheusRules for lbnodeagent
`Prometheus.lbnodeagent.prometheusRules.rules` | []object | `[]` | Alert rules
`Prometheus.lbnodeagent.prometheusRules.addressGuardAlerts` | bool | `false` | Add the address guard alerts (`PurelbAddressGuard*`) to the lbnodeagent PrometheusRules. Needs `prometheusRules.enabled` too. See [Monitoring]({{< relref "/docs/operations/monitoring" >}}#address-guard-alerts).
`Prometheus.lbnodeagent.prometheusRules.loadBalancingAlerts` | bool | `false` | Add the load-balancing alerts: components down, pools, Leases, BGP, BFD, k8gobgp, GARP/NA, duplicate addresses, LBNodeAgent selection, stale CRDs, addresses announced by two nodes or none. Needs the allocator's and k8gobgp's metrics scraped too, and kube-state-metrics for `PurelbDaemonSetUnavailable`. See [Monitoring]({{< relref "/docs/operations/monitoring" >}}#load-balancing-alerts).
`Prometheus.lbnodeagent.prometheusRules.egressAlerts` | bool | `false` | Add the egress alerts (`PurelbEgress*`). Needs the allocator's metrics scraped too. See [Monitoring]({{< relref "/docs/operations/monitoring" >}}#egress-alerts).
`Prometheus.gobgp.serviceMonitor.enabled` | bool | `false` | Create a ServiceMonitor for the k8gobgp sidecar: port 7473 (`k8gobgp_*`) and 7475 (gobgpd's `bgp_*`). Also creates the headless k8gobgp metrics Service. Requires `gobgp.enabled`
`Prometheus.gobgp.serviceMonitor.extraLabels` | object | `{}` | Additional labels on the ServiceMonitor
`Prometheus.gobgp.serviceMonitor.interval` | string | `30s` | Scrape interval for both endpoints. gobgpd caches its collector for 15s, so faster scraping only replays the cache
`Prometheus.gobgp.serviceMonitor.gobgpdMetricRelabelings` | []object | upstream keep-list | `metricRelabelings` for 7475 only. The default is k8gobgp's keep-list (about 14 series per peer instead of 35). Set `[]` to keep everything
`Prometheus.grafanaDashboards.enabled` | bool | `false` | Create a ConfigMap for each Grafana dashboard (Load Balancing, Egress) for a Grafana dashboard sidecar. See [Monitoring]({{< relref "/docs/operations/monitoring" >}}#grafana-dashboards)
`Prometheus.grafanaDashboards.namespace` | string | `""` | Namespace for the dashboard ConfigMaps; empty means the release namespace
`Prometheus.grafanaDashboards.labels` | object | `grafana_dashboard: "1"` | Labels the sidecar selects dashboards by
`Prometheus.grafanaDashboards.annotations` | object | `{}` | Annotations on the dashboard ConfigMaps, such as a sidecar folder annotation

## Extra Objects

Value | Type | Default | Description
------|------|---------|------------
`extraObjects` | []string | `[]` | List of arbitrary Kubernetes manifests to create (templated)
