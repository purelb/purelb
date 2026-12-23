---
title: "Monitoring"
description: "Monitor PureLB with Prometheus metrics, ServiceMonitors, and Grafana."
weight: 30
---

PureLB exposes Prometheus metrics from both the Allocator and LBNodeAgent on port 7472 at `/metrics`.

## Metrics

All metrics are documented in the [Metrics Reference]({{< relref "/docs/reference/metrics" >}}). Key metrics to watch:

- **Pool exhaustion:** `purelb_address_pool_addresses_in_use` vs `purelb_address_pool_size`
- **Election health:** `purelb_election_lease_healthy`, `purelb_election_member_count`
- **Egress:** `purelb_egress_policy_conditions_false`, `purelb_egress_node_conditions_false`, `purelb_egress_slice_utilization_ratio`, `purelb_egress_datapath_packets_total{action="drop"}`
- **Node agent activity:** `purelb_lbnodeagent_garp_errors_total`, `purelb_lbnodeagent_address_additions_total`

## Setting Up Prometheus

The allocator and every lbnodeagent always serve their metrics on port 7472 at `/metrics`. With BGP, the k8gobgp sidecar in each lbnodeagent pod also serves 7473 (`k8gobgp_*`) and 7475 (gobgpd's `bgp_*`). Nothing has to be switched on in PureLB itself: setting up Prometheus means creating Services for those ports and ServiceMonitors that tell the Prometheus Operator to scrape them. The steps below use the Prometheus Operator, for example as installed by kube-prometheus-stack.

### Before you start

1. Check that the Prometheus Operator's CRDs are installed:

   ```sh
   kubectl get crd servicemonitors.monitoring.coreos.com
   ```

   The Helm chart creates its ServiceMonitors only when the cluster serves `monitoring.coreos.com/v1`. Without it, `helm upgrade` succeeds and creates none, with no warning.

2. Find which ServiceMonitors your Prometheus picks up:

   ```sh
   kubectl get prometheus -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}: {.spec.serviceMonitorSelector}{"\n"}{end}'
   ```

   The text after the colon is the selector:

   - `{"matchLabels":{"release":"kube-prometheus-stack"}}` (kube-prometheus-stack's default, with its own Helm release name): Prometheus ignores every ServiceMonitor without that label. Give PureLB's ServiceMonitors the same label, as shown below.
   - `{}`: an empty selector, which takes every ServiceMonitor. No label is needed; leave `extraLabels` out.
   - Nothing: no selector, which takes no ServiceMonitors at all. Set one in your Prometheus configuration first.

   If `serviceMonitorNamespaceSelector` is set, it must also match `purelb-system`.

3. Set `VERSION` to the PureLB release you run; the commands below use it. If you installed with Helm, take the chart version from the release (`helm get metadata` needs Helm 3.13 or later):

   ```sh
   VERSION=$(helm -n purelb-system get metadata purelb | awk '/^VERSION:/{print $2}')
   ```

   If you installed from the manifests, take the allocator's image tag:

   ```sh
   VERSION=$(kubectl -n purelb-system get deployment allocator \
       -o jsonpath='{.spec.template.spec.containers[?(@.name=="allocator")].image}' | sed 's/@.*//; s/.*://')
   ```

   `echo $VERSION` should print a release such as `v0.17.0`.

### With Helm

Two settings per component: `Metrics.enabled` creates the metrics Service, and `serviceMonitor.enabled` creates the ServiceMonitor that scrapes it. A ServiceMonitor without its Service finds nothing. Put the selector label from step 2 in `extraLabels`, or leave `extraLabels` out if your selector is `{}`. Save this as `purelb-monitoring.yaml`, with your own label:

```yaml
Prometheus:
  allocator:
    Metrics:
      enabled: true
    serviceMonitor:
      enabled: true
      extraLabels:
        release: kube-prometheus-stack
  lbnodeagent:
    Metrics:
      enabled: true
    serviceMonitor:
      enabled: true
      extraLabels:
        release: kube-prometheus-stack
  # The k8gobgp sidecar; only with BGP (gobgp.enabled, the default).
  gobgp:
    serviceMonitor:
      enabled: true
      extraLabels:
        release: kube-prometheus-stack
```

Apply it to your release, keeping its other settings:

```sh
helm upgrade --namespace=purelb-system purelb purelb/purelb --version ${VERSION} \
    --reuse-values -f purelb-monitoring.yaml
```

For a new install, add `-f purelb-monitoring.yaml` to the `helm install` command in [Installation]({{< relref "/docs/getting-started/install" >}}).

### With manifests

`monitoring/service-monitors.yaml` holds the metrics Services and ServiceMonitors for the allocator, the lbnodeagents and k8gobgp, all in `purelb-system`:

```sh
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/monitoring/service-monitors.yaml
```

Its ServiceMonitors carry the label `prometheus: default`. If your selector from step 2 wants another, add it:

```sh
kubectl -n purelb-system label servicemonitor purelb-allocator purelb-lbnodeagent purelb-k8gobgp \
    release=kube-prometheus-stack
```

Without BGP (the `install-nobgp` manifest), nothing listens on the k8gobgp ports, so remove its Service and ServiceMonitor:

```sh
kubectl -n purelb-system delete servicemonitor purelb-k8gobgp
kubectl -n purelb-system delete service k8gobgp-metrics
```

### Check the targets

After a scrape interval, query Prometheus (or open **Status > Targets**):

```promql
count by (container) (up{namespace="purelb-system"} == 1)
```

Expect `allocator` 1, `lbnodeagent` one per node, and with BGP `k8gobgp` two per node (ports 7473 and 7475). A component missing from the result means its ServiceMonitor wasn't picked up: compare its labels with the selector from step 2.

### Labels

The lbnodeagent and k8gobgp ServiceMonitors label every series with the `node` its pod runs on. The [Grafana dashboards](#grafana-dashboards) group by that label. The lbnodeagent and allocator ServiceMonitors set `honorLabels`, so a metric's own `node`, `service` or `namespace` label is kept rather than renamed `exported_node` and so on. The allocator's series describe Services, pools and Egresses, not the node the allocator runs on, so it gets no `node` label. If you write your own scrape configuration, copy these:

```yaml
# lbnodeagent
honorLabels: true
relabelings:
- sourceLabels: [__meta_kubernetes_pod_node_name]
  targetLabel: node
# allocator
honorLabels: true
# k8gobgp (both ports)
relabelings:
- sourceLabels: [__meta_kubernetes_pod_node_name]
  targetLabel: node
```

## Alerts

PureLB ships three alert sets as PrometheusRules:

Set | Alerts | Turn it on when
----|--------|----------------
Load balancing | 26 | Always: components down, pools, Leases, BGP and BFD, k8gobgp, GARP/NA errors, duplicate or unannounced addresses, stale CRDs.
Address guard | 6 | You run the [address guard]({{< relref "/docs/configuration/address-guard" >}}).
Egress | 25 | You use egress.

A set for a feature you don't use never fires: its metrics don't exist. Leave it off to keep the rule list short.

The alerts work on the metrics [set up above](#setting-up-prometheus): the allocator's, the agents' and k8gobgp's, each agent series labelled with its node. `PurelbDaemonSetUnavailable` also needs kube-state-metrics, which kube-prometheus-stack installs. The Grafana dashboards don't need the alerts, except their **Firing alerts** panel, which stays empty without them.

### Before you start

Rules have their own selector, separate from the ServiceMonitor one. Check it:

```sh
kubectl get prometheus -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}: {.spec.ruleSelector}{"\n"}{end}'
```

Read it as in [step 2 above](#before-you-start): `{"matchLabels":{"release":"kube-prometheus-stack"}}` means PureLB's rules need that label, `{}` takes every rule, and nothing takes none. If `ruleNamespaceSelector` is set, it must also match `purelb-system`.

### With Helm

Add `prometheusRules` to the `lbnodeagent` section of `purelb-monitoring.yaml`, next to what is already there, so the section reads:

```yaml
  lbnodeagent:
    Metrics:
      enabled: true
    serviceMonitor:
      enabled: true
      extraLabels:
        release: kube-prometheus-stack
    prometheusRules:
      enabled: true
      loadBalancingAlerts: true
      addressGuardAlerts: true
      egressAlerts: true
      extraLabels:
        release: kube-prometheus-stack
```

Set a set you don't need to `false`. Put the rule selector's label in `prometheusRules.extraLabels`, or leave `extraLabels` out if the selector is `{}`. Then run the same `helm upgrade` as [above](#with-helm):

```sh
helm upgrade --namespace=purelb-system purelb purelb/purelb --version ${VERSION} \
    --reuse-values -f purelb-monitoring.yaml
```

The chart creates one PrometheusRule, `purelb-lbnodeagent`, with a group for each set.

### With manifests

Apply the sets you want, one file each:

```sh
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/monitoring/prometheusrules-load-balancing.yaml
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/monitoring/prometheusrules-address-guard.yaml
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/monitoring/prometheusrules-egress.yaml
```

They create the PrometheusRules `purelb-load-balancing`, `purelb-address-guard` and `purelb-egress` in `purelb-system`, labelled `app: purelb`. If your rule selector wants a label, add it to the ones you applied:

```sh
kubectl -n purelb-system label prometheusrule purelb-load-balancing purelb-address-guard purelb-egress \
    release=kube-prometheus-stack
```

### Check the rules

After the operator has reloaded Prometheus (a minute or two), count the rules Prometheus loaded in each PureLB group:

```promql
sum by (group) (label_replace(prometheus_rule_group_rules{rule_group=~".*;purelb.*"}, "group", "$1", "rule_group", ".*;(.*)"))
```

Expect `purelb-load-balancing` 26, `purelb-address-guard` 6 and `purelb-egress` 25, for the sets you turned on, and `purelb` for your own rules. A group missing from the result means its PrometheusRule wasn't picked up: compare its labels with the rule selector. Prometheus's **Alerts** page lists the same groups.

### Your own rules

Your own rules go under `rules`, in a group named `purelb`. Under `allocator` they get a PrometheusRule of their own, `purelb-allocator`, so give it the same `extraLabels` if your rule selector needs them:

```yaml
Prometheus:
  allocator:
    prometheusRules:
      enabled: true
      extraLabels:
        release: kube-prometheus-stack
      rules:
      - alert: PureLBPoolNearlyExhausted
        expr: purelb_address_pool_addresses_in_use / purelb_address_pool_size > 0.9
        for: 5m
        labels:
          severity: warning
        annotations:
          summary: "Pool {{ $labels.pool }} is over 90% utilized"
```

### Runbooks

Each alert carries a `runbook_url` to its runbook below and a `query` annotation: the PromQL that shows the detail behind it, such as which policy or node a count is made of. Every alert has a promtool unit test in `monitoring/*.test.yaml`.

Each runbook has the same form: what the alert means, **Verify** (the query to run), **Inspect** (the `kubectl purelb` command that shows the cause), **Fix**.

### Load-balancing alerts

#### PurelbAllocatorDown

Severity: critical. No allocator is up to be scraped for 5 minutes. New LoadBalancer Services get no address and released addresses don't go back to their pools; addresses already given out keep working.

- **Verify:** `up{container="allocator"}`
- **Inspect:** `kubectl purelb status`, then `kubectl -n purelb-system get pods -l app.kubernetes.io/component=allocator` and its log (`--previous` after a crash).
- **Fix:** Fix what stops the pod (image pull, scheduling, crash). If the pod runs, check the scrape: the allocator's ServiceMonitor or PodMonitor and its port 7472.

#### PurelbLBNodeAgentDown

Severity: warning. One node's lbnodeagent can't be scraped for 5 minutes. When its Lease lapses the other nodes take over its local addresses; its k8gobgp stops advertising with it.

- **Verify:** `up{container="lbnodeagent"}`
- **Inspect:** `kubectl purelb election` shows whether the node's Lease is still renewed; `kubectl -n purelb-system get pods -o wide` and the pod's log.
- **Fix:** Restart a wedged agent with `kubectl purelb agent restart --node <node>`. If the agent runs and the Lease is healthy, the scrape is what fails: port 7472 on the node (host firewall, NetworkPolicy).

#### PurelbLBNodeAgentsAbsent

Severity: critical. No lbnodeagent is up to be scraped for 5 minutes. Local addresses lose their announcers once the Leases lapse.

- **Verify:** `up{container="lbnodeagent"}`
- **Inspect:** `kubectl purelb status`; `kubectl -n purelb-system get ds lbnodeagent`.
- **Fix:** As for `PurelbLBNodeAgentDown`, on every node. A DaemonSet with no pods points at its node selector or a failed upgrade.

#### PurelbDaemonSetUnavailable

Severity: warning. Nodes that should run `lbnodeagent` or `purelb-cni` have had no available pod of it for 10 minutes: pending, crash-looping or failing probes. A pod that never started has no metrics, so this alert, from kube-state-metrics, is the only one that sees it.

- **Verify:** `kube_daemonset_status_number_unavailable{daemonset=~"lbnodeagent|purelb-cni"}`
- **Inspect:** `kubectl -n purelb-system get pods -o wide`, then `kubectl -n purelb-system describe pod <pod>` for the pod's events.
- **Fix:** Fix what the events name: image pull, scheduling, resources, a crash.

#### PurelbK8gobgpDown

Severity: warning. A node's k8gobgp container can't be scraped for 5 minutes. If gobgpd is down, the node advertises no routes.

- **Verify:** `up{container="k8gobgp"}`
- **Inspect:** `kubectl purelb bgp sessions --node <node>`; the pod's `k8gobgp` container log.
- **Fix:** Restart the node's agent pod: `kubectl purelb agent restart --node <node>`.

#### PurelbPoolExhausted

Severity: warning. Every address of one family in a pool has been in use for 5 minutes. The next Service asking the pool for that family gets none. Families are counted apart, so a full IPv4 range shows even beside a large IPv6 one.

- **Verify:** `purelb_address_pool_addresses_in_use / purelb_address_pool_size`
- **Inspect:** `kubectl purelb pools --show-services`.
- **Fix:** Add a range of that family to the ServiceGroup, or free addresses by deleting Services you no longer need.

#### PurelbAllocationRejected

Severity: warning. The allocator refused a Service an address in the last 10 minutes, for the alert's `reason`: `exhausted`, `port_conflict`, `sharing_key_conflict`, `multipool_refused`, `unknown_pool` and others (see [Allocator Metrics]({{< relref "/docs/reference/metrics" >}})). The Service waits with no address.

- **Verify:** `increase(purelb_address_pool_allocation_rejected_total[1h])`
- **Inspect:** `kubectl purelb services --problems`; `kubectl get events -A --field-selector reason=AllocationFailed`.
- **Fix:** `exhausted`: see `PurelbPoolExhausted`. `port_conflict` or `sharing_key_conflict`: Services sharing an address need the same `purelb.io/allow-shared-ip` key and distinct ports. `unknown_pool`: the Service names a ServiceGroup that doesn't exist.

#### PurelbLeaseUnhealthy

Severity: warning. A node hasn't renewed its election Lease for 2 minutes, so the other nodes take over its local addresses.

- **Verify:** `purelb_election_lease_healthy`
- **Inspect:** `kubectl purelb election --node <node>`.
- **Fix:** The agent can't write its Lease: its log has the error. Its addresses move to other nodes meanwhile.

#### PurelbNoHealthyLease

Severity: critical. Every agent has reported its Lease unhealthy for 2 minutes, so no node wins an election and local addresses go unannounced.

- **Verify:** `purelb_election_lease_healthy`
- **Inspect:** `kubectl purelb election`; `kubectl get lease -n purelb-system`.
- **Fix:** The agents can't write their Leases: their logs have the error, usually the API server unreachable.

#### PurelbBGPSessionDown

Severity: warning. A node's BGP session to a peer has been out of Established for 2 minutes while not shut down on purpose. That peer gets no routes from the node.

- **Verify:** `bgp_peer_state`
- **Inspect:** `kubectl purelb bgp sessions --node <node>`.
- **Fix:** Check the peer's side (its configuration, the session's state there), the network between them, and BGPConfig's neighbor settings. `kubectl purelb bgp reset --node <node> --neighbor <peer>` restarts the session once the cause is fixed.

#### PurelbBGPAllSessionsDown

Severity: critical. No BGP session on any node has been Established for 2 minutes, so no remote-pool address is advertised.

- **Verify:** `bgp_peer_state`
- **Inspect:** `kubectl purelb bgp sessions`.
- **Fix:** Something common to all nodes: the router, the BGPConfig, or the network to the router. `kubectl purelb validate` checks the BGPConfig against the pools.

#### PurelbBFDSessionDown

Severity: warning. BFD, enabled for a peer, has been down for a minute on a node. BGP drops the session with it.

- **Verify:** `bgp_peer_bfd_state`
- **Inspect:** `kubectl purelb bgp sessions --node <node>`.
- **Fix:** Check the peer's BFD settings match (timers, multihop), and that BFD's UDP port (3784, or 4784 multihop) passes between them.

#### PurelbK8gobgpNotConfigured

Severity: warning. k8gobgp on a node hasn't applied its BGPConfig for 10 minutes, so gobgpd runs without it.

- **Verify:** `k8gobgp_configuration_ready`
- **Inspect:** `kubectl purelb validate`; the `k8gobgp` container's log on the node.
- **Fix:** Fix the BGPConfig error the log names.

#### PurelbK8gobgpDisconnected

Severity: warning. k8gobgp on a node has lost its connection to gobgpd for 2 minutes, so configuration changes don't reach BGP.

- **Verify:** `k8gobgp_gobgpd_connection_status`
- **Inspect:** The `k8gobgp` container's log on the node.
- **Fix:** Restart the node's agent pod: `kubectl purelb agent restart --node <node>`.

#### PurelbK8gobgpApplyErrors

Severity: warning. In the last 10 minutes gobgpd refused a peer or peer group k8gobgp gave it (`key`, `op`). A refused peer has no session and no `bgp_peer_state` series, so `PurelbBGPSessionDown` can't see it.

- **Verify:** `increase(k8gobgp_peer_apply_errors_total[1h])`
- **Inspect:** `kubectl purelb bgp sessions --node <node>` shows the peer missing; the `k8gobgp` container's log has gobgpd's error.
- **Fix:** Correct the neighbor in the BGPConfig.

#### PurelbK8gobgpRestartRequired

Severity: warning. A BGPConfig global setting (`field`) has differed from what gobgpd runs for 15 minutes. gobgpd takes it only at startup.

- **Verify:** `k8gobgp_global_restart_required`
- **Inspect:** `kubectl purelb bgp sessions`.
- **Fix:** Restart the agents, one node at a time: `kubectl purelb agent restart --node <node>`.

#### PurelbGARPErrors

Severity: warning. A node failed to send gratuitous ARP in the last 10 minutes. Neighbours keep a moved IPv4 address's old MAC until their ARP cache times out.

- **Verify:** `increase(purelb_lbnodeagent_garp_errors_total[1h])`
- **Inspect:** The agent's log has the error; `ip link` on the node shows the interface.
- **Fix:** Usually an interface that went down or away. Check the LBNodeAgent's interface settings.

#### PurelbNAErrors

Severity: warning. A node failed to send unsolicited neighbor advertisements in the last 10 minutes. Neighbours keep a moved IPv6 address's old MAC until their neighbor cache times out.

- **Verify:** `increase(purelb_lbnodeagent_na_errors_total[1h])`
- **Inspect:** The agent's log has the error; `ip link` on the node shows the interface.
- **Fix:** As for `PurelbGARPErrors`.

#### PurelbAddressDADFailed

Severity: critical. An IPv6 address failed duplicate address detection on a node: another host on the link has it. The node withdraws the address and raises a `DADFailed` event on the Service; it retries with backoff.

- **Verify:** `increase(purelb_lbnodeagent_address_dad_failures_total[1h])`
- **Inspect:** `kubectl purelb inspect <namespace/service>`; `ip -6 neigh` on the node to find the other host.
- **Fix:** Remove the address from the other host, or take it out of the pool.

#### PurelbAddressConflict

Severity: critical. Another host answered a node's ARP probe for an IPv4 address it had just added, and still did 5 s later: two hosts have it. The node keeps announcing it.

- **Verify:** `increase(purelb_lbnodeagent_address_conflicts_total[1h])`
- **Inspect:** `kubectl purelb inspect <namespace/service>`; `ip -4 neigh` on the node to find the other host's MAC.
- **Fix:** Remove the address from the other host, or take it out of the pool.

#### PurelbSelectorInvalid

Severity: warning. A node's LBNodeAgent configuration has been `invalid` (rejected) or `guardUnavailable` (it asks for the address guard, which can't run there) for 5 minutes.

- **Verify:** `purelb_lbnodeagent_selector_state == 1`
- **Inspect:** `kubectl purelb validate`; `kubectl purelb guard --node <node>` for `guardUnavailable`.
- **Fix:** Fix the LBNodeAgent the node's events and the agent's log name.

#### PurelbNodeDeselected

Severity: info. Severity info: no LBNodeAgent has selected a node for 15 minutes, so it announces nothing. Expected for nodes left out on purpose.

- **Verify:** `purelb_lbnodeagent_selector_state == 1`
- **Inspect:** `kubectl get lbnodeagents -A -o yaml` for the node selectors.
- **Fix:** None if it is meant. Otherwise widen a selector.

#### PurelbCRDStale

Severity: warning. An installed CRD has been from another PureLB release for 30 minutes, so fields this release uses may be dropped by the API server.

- **Verify:** `purelb_crd_stale == 1`
- **Inspect:** `kubectl get crd -o custom-columns=NAME:.metadata.name,RELEASE:.metadata.annotations.purelb\.io/crd-version | grep purelb`.
- **Fix:** Apply the release's `install-crds-<version>.yaml`.

#### PurelbAddressSplitBrain

Severity: critical. Two or more nodes have announced one local address for a minute. Clients reach whichever node their ARP or neighbor cache names, and connections break when it changes.

- **Verify:** `purelb_lbnodeagent_announced`
- **Inspect:** `kubectl purelb services --ip <address>`; `kubectl purelb election`.
- **Fix:** Usually nodes that see different Leases: a partitioned node keeps its address until it sees the others. Fix the partition, or restart the stale node's agent.

#### PurelbAddressNotAnnounced

Severity: critical. A Service has had a local-pool address for 5 minutes that no node announces, so the Service is unreachable on it.

- **Verify:** `purelb_allocator_address_info{pool_type="local"} unless on(ip) purelb_lbnodeagent_announced`
- **Inspect:** `kubectl purelb inspect <namespace/service>` shows the election's candidates; `kubectl purelb election`.
- **Fix:** No node is a candidate: no healthy node has the address's subnet on a selected interface, or every candidate has stood down. Check the LBNodeAgents' interfaces and `PurelbAddressGuardStandingDown`.

#### PurelbAddressReadded

Severity: warning. Something other than PureLB deleted addresses a node announces in the last 10 minutes; PureLB added them back at once. Connections to them break each time.

- **Verify:** `increase(purelb_lbnodeagent_address_readded_total[1h])`
- **Inspect:** The agent logs each address it re-adds.
- **Fix:** Find what deletes addresses on the node: a network manager (NetworkManager, systemd-networkd), cloud-init, or a script. Tell it to leave PureLB's addresses alone.

### Address guard alerts

#### PurelbAddressGuardStandingDown

Severity: warning. The guard on a node is configured `failurePolicy: closed` and hasn't worked for 2 minutes, so the node has stood down: other nodes carry its addresses.

- **Verify:** `purelb_address_guard_standing_down`
- **Inspect:** `kubectl purelb guard --node <node>`; the node's Warning events and the agent's `guardStandingDown` log.
- **Fix:** Fix what the guard reports: a kernel older than 6.6, the BPF capability missing, an attach failure.

#### PurelbAddressGuardAllStandingDown

Severity: critical. Every node running the guard has stood down for 2 minutes, so no node announces local addresses.

- **Verify:** `purelb_address_guard_standing_down`
- **Inspect:** `kubectl purelb guard`.
- **Fix:** Usually a cluster-wide cause: a kernel or capability change. To restore service at once, set the LBNodeAgent's `failurePolicy: open` and fix the guard after.

#### PurelbAddressGuardUnguardedVIPs

Severity: warning. Under `failurePolicy: open`, VIPs on a node have not been filtered for 5 minutes: `not_loaded` (the program isn't running) or `map_write_failed` (rules couldn't be written). Host services are reachable on them. A guard enabled after the agent started is `PurelbAddressGuardRestartRequired` instead.

- **Verify:** `purelb_address_guard_unguarded_vips`
- **Inspect:** `kubectl purelb guard --node <node>`.
- **Fix:** `not_loaded`: a kernel older than 6.6 or the BPF capability missing. `map_write_failed`: see `PurelbAddressGuardFailedVIPs`.

#### PurelbAddressGuardAttachErrors

Severity: warning. The guard hasn't been attached to an interface it should be on for 5 minutes. Under `open`, VIP traffic on it is unfiltered; under `closed`, the node stands down.

- **Verify:** `purelb_address_guard_unattached_interfaces`
- **Inspect:** `kubectl purelb guard --node <node>`; the agent's `guardAttachFailed` log.
- **Fix:** Fix the error the log names.

#### PurelbAddressGuardFailedVIPs

Severity: warning. Under `failurePolicy: closed`, VIP rules couldn't be written for 5 minutes. `withheld`: not announced from this node; `incomplete`: filtered by rules that don't match their Services yet, so a port may be dropped.

- **Verify:** `purelb_address_guard_failed_vips`
- **Inspect:** `kubectl purelb guard --node <node>`; the `guardMapWriteFailed` log names the VIPs.
- **Fix:** A map is full or the node is out of memory: the log says which.

#### PurelbAddressGuardRestartRequired

Severity: warning. The guard was enabled or disabled after the agents started, and they haven't been restarted for 15 minutes. The program loads only at startup: an enabled guard filters nothing until then.

- **Verify:** `purelb_address_guard_restart_required`
- **Inspect:** `kubectl purelb guard`.
- **Fix:** `kubectl purelb agent restart --all`, or `kubectl -n purelb-system rollout restart daemonset/lbnodeagent` on a manifest install.

### Egress alerts

#### PurelbEgressNoAnnouncer

Severity: critical. A policy's address has no node with a live Lease announcing it, so traffic through it doesn't reach the network.

- **Verify:** `purelb_egress_policy_condition_false{condition="Announced"}`
- **Inspect:** `kubectl get egress -A` shows `Announced=False NoAnnouncer`; `kubectl purelb egress inspect <policy>`.
- **Fix:** Check that `announcerNodeSelector` selects egress-capable nodes with live Leases (`kubectl purelb election`), and for a remote pool that those nodes peer.

#### PurelbEgressSplitBrain

Severity: critical. Two nodes report announcing a SingleAnnouncer address, for at least two lease durations, so replies may reach the wrong node.

- **Verify:** `purelb_egress_policy_condition_false{condition="Announced"}`
- **Inspect:** `kubectl purelb egress inspect <policy>`; `kubectl purelb election`.
- **Fix:** A partitioned node keeps its address until it sees the Lease. Fix the partition, or stop the agent on the stale node.

#### PurelbEgressNATInsertFailed

Severity: critical. On the eBPF stage, new flows from selected pods are dropped because their slice has no free port or the NAT table (65,536 entries, 32,768 flows) is full. An answered UDP flow holds its port for 120 s, so a 4,096-port slice fills above about 30 new flows a second.

- **Verify:** `rate(purelb_egress_nat_insert_failed_total[5m])`
- **Inspect:** `kubectl purelb egress inspect <policy>` for the slices; `kubectl purelb egress dump --node <node>`.
- **Fix:** Raise `ports.sliceSize`, or use more addresses.

#### PurelbEgressConntrackInsertFailed

Severity: warning. On the netfilter stage, conntrack refused new connections, which is how a slice with no free port fails there. The counter is the kernel's, for the whole node, so another conntrack user can move it too; the agent logs `egressConntrack` each time it rises.

- **Verify:** `rate(purelb_egress_conntrack_insert_failed_total[5m])`
- **Inspect:** The agent's `egressConntrack` log lines; `kubectl purelb egress inspect <policy>`.
- **Fix:** As for `PurelbEgressNATInsertFailed` when the log blames egress; otherwise raise `nf_conntrack_max`.

#### PurelbEgressSliceExhaustion

Severity: warning, critical. An address has 80% (warning) or 95% (critical) of its usable slices active or draining. Once none are free, new pod nodes can't get one.

- **Verify:** `purelb_egress_slice_utilization_ratio`
- **Inspect:** `kubectl purelb egress inspect <policy>` shows the capacity.
- **Fix:** Use a smaller `sliceSize`, add an address, or wait for draining slices (5 minutes at most).

#### PurelbEgressChainMissing

Severity: critical. The egress CNI plugin isn't in a node's CNI chain, so new pods there start without egress's check.

- **Verify:** `purelb_egress_node_condition_false{condition="DatapathCompatible"}`
- **Inspect:** `kubectl purelb egress nodes` gives the cause.
- **Fix:** `ChainMissing`: is `purelb-cni` running there? `CNIChainMissing`: the CNI owns its config (Cilium: add the plugin through `cni.configMap`, see [Egress]({{< relref "/docs/configuration/egress-policies" >}})), or its primary file is a single-plugin `.conf`.

#### PurelbEgressCNIAddFailing

Severity: critical. Pods can't start on a node because the plugin's ADD fails. kubelet retries.

- **Verify:** `rate(purelb_egress_cni_requests_total{op="ADD"}[5m])`
- **Inspect:** The agent logs each error (`op=egressCNI`); `kubectl purelb egress nodes`.
- **Fix:** A FailClosed pod's ADD fails on purpose until its stage and slot are in place, so look for a node whose agent is down or `DatapathReady=False`.

#### PurelbEgressCNIAddSlow

Severity: critical. The p99 wait for a selected pod's slice and classifier is above the 25 s hold. Pods then start without their slice, or fail, as their `failurePolicy` says.

- **Verify:** `histogram_quantile(0.99, sum by (le, instance) (rate(purelb_egress_cni_add_duration_seconds_bucket[5m])))`
- **Inspect:** `kubectl purelb egress inspect <policy>`; the allocator's log and `purelb_egress_lagging_nodes`.
- **Fix:** Usually the allocator or API server is overloaded by a large rollout. When the slices are Active and the wait is on the node, see how the node tags its pods. A new pod is tagged by a pod pass (`purelb_egress_pods_tagged_total{by="pod"}`) unless something owes a full apply first:
  - `purelb_egress_cni_add_waited_full_total` rising: ADDs are waiting behind full applies. `purelb_egress_datapath_full_causes_total` says why they ran (`routes` or `links` rising with each pod points at the node's route or link events; `fallback` or `search` at pods the pod pass couldn't tag), and `purelb_egress_datapath_run_duration_seconds{kind="full"}` how long they take.
  - `purelb_egress_pod_pass_fallbacks_total{reason="device"}` rising: the CNI result or the pod's namespace names a device without the pod's address, and each such pod waits for a full apply's search.
  - `purelb_egress_pod_repairs_total{what="entry"}` or `{what="link"}` above 0: a full apply found a pod pass's work undone or wrong; the agent logs the devices at Info (`op=egressPods`, `a full apply repaired pod devices a pod pass had tagged`).

#### PurelbEgressDatapathFailed

Severity: critical. A node couldn't load or program the egress datapath, and keeps retrying.

- **Verify:** `purelb_egress_node_condition_false{condition="DatapathReady"}`
- **Inspect:** `kubectl purelb egress nodes` shows the condition message; the agent's log (`op=egressDatapath`) has the error.
- **Fix:** Check the kernel with `kubectl purelb validate --live`.

#### PurelbEgressForgedDrops

Severity: warning. A node is dropping packets as `forged_*`, `not_announcer` or `tunnel_port`.

- **Verify:** `rate(purelb_egress_datapath_packets_total{action="drop"}[5m]) > 0`
- **Inspect:** `kubectl purelb egress dump --node <node>`.
- **Fix:** `forged_tunnel` or `tunnel_port`: something other than a node sends to the tunnel port. `forged_inner`: a node sends outside its slice. `not_announcer`: the network routes replies to a node that doesn't hold the address, so check your routes and, for a local pool, ARP or NDP caches.

#### PurelbEgressSourceCheckDrops

Severity: warning. The eBPF pod stage drops packets from a selected pod whose source isn't the pod's own address: spoofed, or from a second address the pod gave itself.

- **Verify:** `rate(purelb_egress_datapath_packets_total{reason="source_check"}[5m]) > 0`
- **Inspect:** `kubectl purelb egress trace <namespace/pod>` for each pod on the node.
- **Fix:** Find the pod and why it sends from another address. The drop is egress enforcing the pod's own address.

#### PurelbEgressHardeningDrops

Severity: warning. A node's host hardening chains drop packets: `out_src` (the host sends from an egress address), `tun_out` (a host process or hostNetwork pod sends to a node's tunnel port), `tun_in` (something other than a node's underlay address reaches this node's tunnel port).

- **Verify:** `rate(purelb_egress_hardening_drops_total[5m]) > 0`
- **Inspect:** `kubectl purelb egress dump --node <node>`.
- **Fix:** Find the sender. `tun_in` from outside the cluster is a probe or an attack on the tunnel port: block it upstream.

#### PurelbEgressGenerationLag

Severity: warning. Nodes were evicted from a policy's gating because they didn't ack its slice table. They can serve a stale one until they catch up.

- **Verify:** `purelb_egress_lagging_nodes`
- **Inspect:** `kubectl purelb egress inspect <policy>`; `kubectl purelb egress nodes`.
- **Fix:** Look for an overloaded or partitioned agent. It rejoins by itself once it reports the address again.

#### PurelbEgressDADFailed

Severity: warning. Another host on the link has an egress address, so it isn't announced from that node. The node retries with backoff.

- **Verify:** `purelb_egress_node_address_faults`
- **Inspect:** `kubectl purelb egress nodes`; `ip -6 neigh` on the node.
- **Fix:** Take the address out of the pool, or remove it from that host.

#### PurelbEgressForwardBlocked

Severity: warning. Selected pods' new flows to an address are marked but none reaches its SNAT: a forward filter (Docker, firewalld), `rp_filter`, or a NetworkPolicy denying every selected pod.

- **Verify:** `purelb_egress_forward_blocked == 1`
- **Inspect:** `kubectl purelb egress nodes` shows `ForwardPath=False ForwardBlocked` and the addresses.
- **Fix:** PureLB never edits other firewalls. Allow forwarded traffic from pods, or fix the policy.

#### PurelbEgressAgentDown

Severity: critical. A node has egress programmed (its EgressNodeState's `status.programmed`) but its agent's Lease has lapsed for 2 minutes: the agent is down, or the node is. The allocator reports this, since the node's own metrics are gone with its agent. The node's datapath keeps running as it was left, but nothing updates it, and pods a FailClosed policy selects can't start there.

- **Verify:** `purelb_egress_agents_down`
- **Inspect:** `kubectl -n purelb-system get pods -o wide`; the agent's log (`kubectl -n purelb-system logs <pod> -c lbnodeagent --previous`).
- **Fix:** Bring the agent or the node back. `kubectl purelb egress cleanup --node <node>` removes egress from a node whose agent won't return.

#### PurelbEgressPodStageBypassed

Severity: critical. On a node running the eBPF pod stage, selected pods' new flows leave their devices but none reaches the stage, so their traffic leaves from the pods' own addresses, under `FailClosed` policies too. The node reports `ForwardPath=False PodStageBypassed`.

- **Verify:** `purelb_egress_pod_stage_bypassed`
- **Inspect:** `kubectl purelb egress dump --node <node>` shows the stage and its links; `kubectl purelb validate --live` checks the chain order.
- **Fix:** The CNI sends the pods' traffic out by a path the stage isn't on: a device it doesn't attach to, or a CNI that translated the traffic first (Calico eBPF with `natOutgoing`). Change that CNI setting.

#### PurelbEgressTunnelPeerDown

Severity: warning. A tunnel peer hasn't answered a node's probes in one family for 5 minutes, so egress traffic between them is lost.

- **Verify:** `purelb_egress_tunnel_peer_unreachable`
- **Inspect:** `kubectl purelb egress nodes` names the peers under `PeersReachable`.
- **Fix:** Open the tunnel port (`tunnelPort`, UDP) between the nodes. If no peer answers, the node also reports `ForwardPath=False TunnelPortBlocked`.

#### PurelbEgressMTUProbeFailing

Severity: warning. Probe after probe, a node's tunnel peers answer a small echo and not a full-size one: the path between the nodes carries less than the tunnel's packets need, so large egress packets are lost. A single failed round can be a lost packet, so the alert needs more than ten failures in 5 minutes, held 10 minutes.

- **Verify:** `increase(purelb_egress_tunnel_mtu_probe_failures_total[5m])`
- **Inspect:** The agent logs each peer once at Info when it starts failing, and again when it answers.
- **Fix:** Make the path between the nodes carry the nodes' interface MTU, or lower that MTU to what the path carries.

#### PurelbEgressUnderlayUnencrypted

Severity: warning. The node encrypts node-to-node traffic (WireGuard, IPsec), but the egress tunnel doesn't pass through it, so tunnelled pod traffic crosses the underlay unencrypted.

- **Verify:** `purelb_egress_node_condition_false{condition="UnderlayEncrypted"}`
- **Inspect:** `kubectl purelb egress nodes`.
- **Fix:** Accept it knowingly, or keep selected pods on nodes holding their address so their traffic goes direct.

#### PurelbEgressPolicyNotReady

Severity: warning. An Egress or ClusterEgress has had a condition False for 10 minutes that no other alert covers, for example `Contained=False ServiceGroupNotFound` when it names a ServiceGroup that doesn't exist. It doesn't work as written.

- **Verify:** `purelb_egress_policy_condition_false{condition!="Ready"}`
- **Inspect:** `kubectl purelb egress inspect <policy>` gives the condition's message.
- **Fix:** Fix what the message names.

#### PurelbEgressNodeNotReady

Severity: warning. A node's EgressNodeState has had a condition False for 10 minutes that no other alert covers, for example `ForwardPath=False TunnelPortBlocked`.

- **Verify:** `purelb_egress_node_condition_false`
- **Inspect:** `kubectl purelb egress nodes` gives the condition's message.
- **Fix:** Fix what the message names.

#### PurelbEgressCNISnapshotOld

Severity: warning. A node's agent hasn't written the CNI snapshot for over 30 minutes. At its age bound (1 h by default) the plugin passes pods through unchecked.

- **Verify:** `purelb_egress_cni_snapshot_age_seconds`
- **Inspect:** `kubectl -n purelb-system get pods -o wide` and the agent's log.
- **Fix:** The agent is down or can't write `/var/lib/purelb`.

#### PurelbEgressOrphanPins

Severity: warning. Objects are still pinned after egress was turned off and removed from a node.

- **Verify:** `purelb_egress_orphan_pins`
- **Inspect:** `kubectl purelb egress dump --node <node>`.
- **Fix:** `kubectl purelb egress cleanup --node <node>` removes them.

## Useful PromQL Queries

**Pool utilization percentage:**
```
purelb_address_pool_addresses_in_use / purelb_address_pool_size * 100
```

**Unhealthy nodes:**
```
purelb_election_lease_healthy == 0
```

**GARP error rate:**
```
rate(purelb_lbnodeagent_garp_errors_total[5m])
```

**Address churn rate:**
```
rate(purelb_lbnodeagent_address_additions_total[5m]) + rate(purelb_lbnodeagent_address_withdrawals_total[5m])
```

## Grafana Dashboards

PureLB has two Grafana dashboards. Both pick the Prometheus data source from a dropdown, filter by node, and need the `node` label that the [ServiceMonitors](#labels) add.

- **PureLB: Load Balancing** (`monitoring/dashboard.json`): PureLB's firing alerts, whether the allocator and every agent are up, pool use and rejected allocations, which node announces each Service address and the addresses no node or more than one announces, GARP and Neighbor Advertisements, elections and link changes, BGP sessions and routes, the address guard, and agent errors, work queues and running versions. Filter by pool as well.
- **PureLB: Egress** (`monitoring/egress-dashboard.json`): PureLB's firing alerts, every egress address with its policy, pool, announcer, slices and traffic; the policies and nodes with a condition False; datapath faults, unreachable tunnel peers and MTU probe failures; slices, datapath drops and run times, NAT and conntrack, and the CNI plugin. Filter by egress address as well.

A status panel that reads **No data**, in grey, has none of its series in Prometheus: the component that reports it isn't running or isn't scraped (or, for BGP and the address guard, isn't configured). **Agents reporting** takes its expected count from kube-state-metrics, which the Prometheus Operator's kube-prometheus-stack installs.

Each dashboard links to the other. Bars that count events show how many happened since the previous bar, so zooming out adds them up rather than averaging them.

### Egress addresses table

The Egress dashboard's first table has one row per egress address of each policy (a dual-stack policy has two):

Column | Meaning
-------|--------
Policy | The Egress (`<namespace>/<name>`) or ClusterEgress (`clusteregress/<name>`) that owns the address
Address | The source address the policy's pods' traffic leaves the cluster with
Pool | The ServiceGroup pool the address came from: the pool's name, or its subnet when it has none. Blank for an external IPAM pool
Placement | `Single`: a local pool, one node holds the address on its interface. `Multi`: a remote pool, every node advertises it over BGP
Announcer | The node holding the address, when exactly one does; `-` otherwise
Announcers | How many nodes hold or advertise the address. 0 means none (the policy is `Announced=False`), or the ServiceGroup's `statusDetail` is `Redacted`, which leaves announcers out
Active | Port slices given to nodes. A slice is a range of the address's source ports, 4096 by default; each node with selected pods gets its own, so a reply's port says which node it belongs to
Free | Slices left for more nodes. At the default size 15 slices fit in ports 1024-65535, fewer when a slice would hold a reserved or Service port
Used | (active + draining) / usable slices. At 100% a new node with selected pods gets no slice, and the policy is `DatapathReady=False` with `SlotsExhausted`
Out | Bits per second the policy's pods send on the address, counted on the pods' nodes
Return | Bits per second of replies coming back to the address, counted on the pods' nodes

Draining slices (being given up, waiting for their flows to end) are counted in Used and drawn in **Slices by state**. Slice counts are not reported for `Redacted` groups.

The **Egress throughput** and **Egress packets** graphs count each flow once, on the pod's node (`role="pod_node"`). **Tunnel transit** shows what the node holding an address carries through the tunnel for pods on other nodes (`role="announcer"`), per node: nothing when the pod's own node holds or advertises the address and sends directly, as every node of a Multi placement does. Whether traffic can leave on an address is in the table's **Announcers** column and the policy's conditions.

### Installing with Helm

The chart can install both dashboards as ConfigMaps for a Grafana dashboard sidecar, such as kube-prometheus-stack's:

```yaml
Prometheus:
  grafanaDashboards:
    enabled: true
```

Each ConfigMap carries the label `grafana_dashboard: "1"`, which kube-prometheus-stack's sidecar looks for in every namespace by default. If your sidecar uses another label, or only watches its own namespace, set `Prometheus.grafanaDashboards.labels` or `Prometheus.grafanaDashboards.namespace`. Use `Prometheus.grafanaDashboards.annotations` for a sidecar folder annotation.

### Importing

Without a sidecar, import the JSON files from the repository's `monitoring/` directory (**Dashboards > New > Import**) and choose your Prometheus data source.

### Load Balancing dashboard panels

Each panel's ⓘ tooltip shows the same text.

**Status**

- **Allocator up**: Whether Prometheus can scrape the allocator. **Down**: it isn't running or its metrics endpoint doesn't answer, so no Service gets an address; **No data**: Prometheus has no allocator target at all.
- **Agents reporting**: **reporting**: lbnodeagents Prometheus scrapes successfully. **expected**: the lbnodeagent DaemonSet's scheduled pods (from kube-state-metrics). Fewer reporting than expected means an agent is down or isn't scraped.
- **Unhealthy leases**: Nodes whose election Lease is not valid. A node without a valid Lease is out of every election, so it announces no local-pool address. **No data**: no agent reports its Lease.
- **BGP sessions down**: BGP peers, per node, whose session is not Established and that aren't shut down on purpose. **No data** when BGP isn't used, or k8gobgp isn't scraped.
- **Guard standing down**: Nodes announcing nothing because the address guard is configured fail-closed and isn't working there. **Guard per node** names them. **No data** when no node runs the guard.
- **Stale CRDs**: PureLB CRDs whose `purelb.io/crd-version` stamp differs from the running release. Helm never upgrades CRDs, and an old CRD rejects or drops fields the new binaries write. Any build with another release tag, such as a test image, reports every CRD stale.
- **Fullest pool**: The highest addresses in use / size of any pool's IPv4 or IPv6 range. Orange at 80%, red at 90%; at 100% new Services of that family get no address from it.
- **Firing alerts**: PureLB's alerts firing now (the PrometheusRules in `monitoring/`, or the Helm chart's). **About**: the labels that say what an alert is about (pool, family, reason, address, peer, CRD, policy, condition, interface). Each alert's runbook is in the PureLB monitoring docs under its name.

**Pools**

- **Pools**: Each allocator pool (ServiceGroup), per family: size, addresses in use, free, and the share used.
- **Addresses in use**: Addresses allocated from each pool over time, per family.
- **Rejected allocations**: Allocations the allocator refused, by pool and reason: `exhausted`, `port_conflict` or `sharing_key_conflict` (a shared address), `namespace_denied`, `unknown_pool`, `no_usable_pool`, `ambiguous_namespace_default`, `other`, or a multi-pool reason. A Service that names no pool is counted under `<none>`, one that names a pool that doesn't exist under `<unknown>`.
- **Multi-pool allocations**: Allocations for Services that take an address from each range of a multi-pool ServiceGroup. **Partial**: some ranges gave no address, because they were exhausted or had no active nodes.
- **Sidecar IPAM errors**: Calls to an external IPAM sidecar that didn't succeed, by method and gRPC status code. Drawn only when non-zero. Services using that pool get no address while it fails.
- **Out-of-scope ServiceGroups**: ServiceGroups the allocator ignores because they aren't in PureLB's install namespace. An ignored `remote` group's addresses are withdrawn from every node; a `local` one's pool can't allocate.

**Announcements**

- **Announced addresses**: Which node announces each local-pool Service address: the one node that won its election. Remote-pool addresses are on every node; see **Remote addresses per node**.
- **Addresses announced per node**: Local-pool addresses each node announces, by family, stacked. They spread across the nodes on their subnet.
- **Remote addresses per node**: Remote-pool addresses each node has on its dummy interface for its routing (BGP) to advertise, by family. Every node has every remote address, so the lines should be equal.
- **Election winner changes**: A local-pool address (shown) moving to a node from another one, counted on the node it moved to. Bursts follow a node leaving or joining; a steady stream means elections are flapping.
- **GARP and NA sent**: Gratuitous ARP (IPv4) and unsolicited Neighbor Advertisements (IPv6) per second, sent when a node takes an address so the network learns where it moved.
- **Announcement errors**: Drawn only when non-zero. Failed GARP and NA sends; IPv6 addresses that failed duplicate address detection and IPv4 addresses another host answered an ARP probe for (either way, another host on the link has the address); addresses something other than PureLB deleted, which PureLB added again (**re-added**); and failed address lifetime renewals.
- **Addresses added, withdrawn and renewed**: **Added**: addresses put on an interface (a node winning an address). **Withdrawn**: addresses taken off an interface (a node losing one, or a Service going away). **Renewed**: lifetime renewals of addresses already on an interface.
- **Announce slot steals**: A node took a Service's `announcing-*` annotation from another node (`from` → the node). One after a failover is normal; a sustained rate means two nodes are announcing the same address.
- **Local addresses not announced**: Local-pool addresses the allocator gave a Service that no node announces. Normal for a few seconds after an allocation; one that stays has no reachable announcer (no healthy node on its subnet, or the node's interface selection excludes it).
- **Addresses announced by more than one node**: Local-pool addresses more than one node announces at once: they should have one election winner. Brief during a handover; one that stays means nodes disagree on the election (for example, they see different Leases).
- **Unsteered replies**: Per node and NIC, local VIPs on a NIC other than the default route's whose replies aren't steered back out of it: `no_gateway` (no default route out of that NIC in the main table), `mark_conflict` (another program's rules use the mark byte), `write_error` (the kernel refused the steering).

**Elections**

- **Lease health**: Whether each node's election Lease is valid over time. A gap is a period the node announced no local-pool address.
- **Election members and subnets**: Each node's view of the election: healthy members, subnets across all members, and subnets on the node itself. Nodes that disagree on members don't see the same Leases.
- **Lease renewals**: Lease renewals per second, every half lease duration (5 s at the default). Failures should stay 0: repeated failures let the Lease expire.
- **Affinity fallbacks**: Addresses of Services opted into node affinity that lost every preferred node, so they were elected by hash instead. Counted once when an address falls back, on the winner.
- **Link changes**: State changes of links the election uses: as each link reports them, and (**after hold-down**) those that reached the Lease. Many raw changes with few after the hold-down is a link flapping faster than the hold-down.

**BGP**

- **BGP sessions**: BGP peers on each node (k8gobgp sidecar): session and admin state, time since the session was established, and flaps.
- **Routes advertised**: Routes each node advertises to its peers, by address family.
- **Routes received and accepted**: Routes each node received from its peers and accepted into its table, by address family.
- **BFD sessions**: BFD sessions per node by state, when BFD is configured. BFD detects a dead peer in under a second instead of the BGP hold time.
- **k8gobgp health**: The BGP sidecar on each node: **OK** when its BGPConfiguration is applied and it reaches gobgpd. Otherwise **Config not applied** (the configuration was rejected or failed to apply), **gobgpd disconnected** (gobgpd isn't answering), or **Both down**.
- **k8gobgp errors**: Drawn only when non-zero. **Reconcile failed**: applying the BGPConfiguration failed (`failed`, `validation_failed`, `connection_failed`). **Status write failed**: the sidecar couldn't write its BGPNodeStatus, usually because the API server or etcd was slow; BGP isn't affected and the next write retries. **Peer apply failed**: gobgpd refused a peer or peer group (named, with the operation), so that peer isn't configured.

**Address guard**

- **Guard per node**: The address guard on each node: program loaded (1), interfaces attached, position in the tcx chain (1 = runs first; higher, other programs see VIP traffic first), standing down (1), restart required (enabled or disabled after the agent started), and VIPs it isn't filtering or couldn't write.
- **Guard packets**: Packets to announced addresses the guard checked, by verdict and family: `pass`, `drop`, or `would_drop` in monitor mode.
- **Guard drops by reason**: Packets the guard dropped, or would drop in monitor mode, by reason: `port_denied`, `proto_denied`, `icmp_denied`, `malformed`. Drawn only when non-zero.
- **Guard faults**: Drawn only when non-zero. **Unguarded**: VIPs the guard isn't filtering (`not_loaded`, `map_write_failed`, `restart_pending`). **Failed**: under fail-closed, VIPs whose rules couldn't be written: `withheld` ones aren't announced from the node, `incomplete` ones may drop a Service port. **Detached by another program**: something other than PureLB took the guard off an interface; it attached again at once.
- **Unread packets**: Frames the guard couldn't read, so dropped (or would drop in monitor mode) whatever their destination: `truncated`, or `vlan_depth` (more than two VLAN tags).

**Agent health**

- **Kubernetes update errors**: Syncs of Kubernetes objects that failed and are retried, in the allocator and agents, by kind: `service`, `config`, `egress`, `pool_status`, `cache_sync`. Drawn only when non-zero.
- **Interface selector state**: Which interface selector each node uses: `default` (no LBNodeAgent), `configured`, `deselected` (no LBNodeAgent selects the node: it announces nothing), `invalid` (bad configuration: it announces nothing), or `guardUnavailable` (the fail-closed guard isn't working).
- **Stale CRDs**: Each stale CRD and the components that report it (the allocator and every agent check). Apply the running release's CRDs (install-crds manifest).
- **ServiceGroup status writes**: The allocator's writes of ServiceGroup status (pool usage), by outcome: `success`, `conflict`, `forbidden` (RBAC missing), `other`. Anything but success means `kubectl get sg` shows stale usage.
- **Work queue depth**: Items waiting in the allocator's and agents' work queues: `Services` (Service, LBNodeAgent and egress syncs), `Priority` (egress's priority lane), `ServiceGroups` (status writes). A queue that keeps growing means syncs can't keep up.
- **Work queue wait (p99)**: How long items waited in each work queue before being processed (99th percentile). Seconds or more delays address allocation and announcement.
- **Running versions**: The release (image tag) and git commit each allocator and agent runs. Mixed rows during an upgrade are expected; after it, every row should match.

### Egress dashboard panels

Each panel's ⓘ tooltip shows the same text.

**Status**

- **Policy conditions False**: Egress and ClusterEgress conditions that are False now. **Policies with conditions False** names the policy.
- **Node conditions False**: EgressNodeState (per-node egress state) conditions that are False now. **Nodes with conditions False** names the node.
- **Agents down**: Nodes egress is programmed on whose agent has stopped renewing its Lease. Reported by the allocator, because a dead agent can't report itself.
- **Lagging nodes**: Nodes a policy has stopped waiting for because they were too slow to confirm their datapath changes.
- **Tunnel peers down**: Tunnel peers not answering this node's probes, one per peer address: traffic that must reach the node holding an address through the tunnel can't. **Datapath faults** names them.
- **Forward blocked**: Node/address pairs where the node's pods' new flows to an egress address are marked but none reaches SNAT: something on the node blocks forwarding. **Datapath faults** names them.
- **Pod stage bypassed**: Node/family pairs where selected pods' new flows skip the eBPF pod stage, so their traffic leaves untranslated.
- **Mark conflict**: Nodes where another netfilter rule uses egress's mark byte.
- **Firing alerts**: PureLB's alerts firing now, load balancing and egress alike (the PrometheusRules in `monitoring/`, or the Helm chart's). **About**: the labels that say what an alert is about (pool, family, reason, address, peer, CRD, policy, condition, interface). Each alert's runbook is in the PureLB monitoring docs under its name.

**Addresses**

- **Egress addresses**: one row per egress address of each policy; see [Egress addresses table](#egress-addresses-table).

**Conditions**

- **Policies with conditions False**: Each False condition of each Egress (`namespace/name`) and ClusterEgress (`clusteregress/name`). `kubectl purelb egress inspect` shows the message.
- **Nodes with conditions False**: Each False EgressNodeState condition of each node.
- **Address faults**: Faults nodes report on egress addresses (EgressNodeState status.addressFaults), counted by reason.
- **Datapath faults**: History of the node faults in Status, with what each is about: forward blocked (per address), pod stage bypassed (per family), each unreachable tunnel peer (per family), mark conflict. Shows when each started and stopped; empty while all is well.

**Traffic**

- **Egress throughput**: Bits/s per egress address: out = pods to their destinations, return = replies. Counted on the pods' nodes, so each flow once (`role="pod_node"`).
- **Egress packets**: Packets/s per egress address and direction, counted as in **Egress throughput**.
- **Tunnel transit**: Bits/s of egress traffic the node holding an address carries through the tunnel for pods on other nodes (`role="announcer"`), by node: out = sent on to the destination, return = replies sent back to the pod's node. 0 when the pod's own node holds or advertises the address and sends directly. A change of node here is the address moving.

**Slices**

- **Slice utilization**: Each address's share of port slices in use (active + draining) over time. A rising line warns before `SlotsExhausted`, when a new node with selected pods gets no slice.
- **Slices by state**: Active, draining and free slices per address. Draining slices are being given up and wait for their flows to end.
- **Slot and mark changes**: **Slots repointed**: a node shutting down gracefully sent its addresses' slots through the tunnel to the nodes that remain. **Mark moves**: an unset mark field moved to another byte, away from one the node's other rules use.
- **Pods tagged**: Pods given their egress tag, by a per-pod update (`pod`) or a full datapath apply (`full`). Mostly per-pod is normal; many full runs mean expensive reruns.

**Datapath**

- **Drops by reason**: Packets the egress programs dropped, by reason and family; drawn only when something drops. `fail_closed`: selected pods whose traffic couldn't be translated were blocked, not leaked.
- **Passes by reason (top 10)**: What the egress programs mostly do with traffic: translate new flows, replies, probes. A check that traffic takes the expected path.
- **Hardening drops**: Packets the host hardening chains dropped, by chain: `announce_in` (a new connection to an egress address, or from the tunnel), `out_src` (the host sourcing an egress address), `tun_fwd` (a forwarded packet to a node's tunnel port), `tun_out` (a host process or hostNetwork pod sending to a node's tunnel port), `tun_in` (a non-node, or an address other than its underlay address, at the tunnel port).
- **Full datapath runs by cause**: Why full datapath applies ran: the session's start, a changed plan (`spec`), or a watcher, the reconcile or a retry. A steady stream points at something churning.
- **Datapath run duration**: p50 and p99 time of datapath runs, by kind: a full apply or a per-pod update.
- **Pod repairs and pass fallbacks**: **Repairs**: what a full apply had to fix after a per-pod update; 0 except `overtaken`, which a CNI attaching late causes. **Fallbacks**: pods a per-pod update left to a full apply (`device` gone or wrong, `families` not all there yet, `error`).
- **Tunnel MTU probe failures**: Tunnel probes whose small echo was answered but whose full-size echo (don't-fragment set) wasn't, by node and family, every 10 s. Failing probe after probe, the path to a peer drops packets as large as the route carries: an MTU black hole, which stalls large transfers through the tunnel. Drawn only when non-zero.

**NAT and conntrack**

- **NAT flows**: Flows in the eBPF pod stage's NAT table, per node, as of the agent's last NAT sync (each full datapath apply, or after a per-pod update). Only nodes whose pod stage is `EBPF` report it: on `Netfilter` and `Unprobed` nodes it is always 0, because their translation is in the kernel's conntrack.
- **Conntrack and flow log problems**: Drawn only when non-zero. **Conntrack insert failed**: new connections conntrack couldn't confirm (netfilter-stage nodes while the pod stage runs). **NAT GC skipped**: idle flows kept because a packet reused them after the scan. **Flow log overflows**: the flow log's event socket overflowed and lost events.

**CNI**

- **CNI ADD latency**: p50 and p99 time purelb-cni's ADD waits for the new pod's egress state, by result (`ready`, `held`, `pass`, `error`): egress's cost to pod start.
- **CNI requests**: Requests the agent answered for purelb-cni, by operation (`ADD`, `DEL`, `CHECK`, `other`) and result (`ready`, `held`, `pass`, `error`).
- **CNI waits and chain reattaches**: **ADDs that waited for a full apply**: selected pods' ADDs that arrived while one ran. **Chain reattached**: the stage's programs attached again because another program went ahead of them (a CNI restart).
- **CNI unrecorded pods**: Pods purelb-cni has no record of: started before it was chained or in the CNI boot window, or running when egress was disabled on the node, which removes the records. Their traffic before they were reported may not have been held or classified. Enabling egress reports every pod already running, so this isn't 0 then.
- **CNI snapshot age**: Age of the snapshot of pod egress state the agent last wrote for purelb-cni. A sawtooth; a line that keeps climbing means the agent stopped refreshing it.

## Terminal Monitoring

For quick monitoring without Prometheus:

```sh
kubectl purelb dashboard
```

This shows a live terminal view of pool status, election health, and BGP sessions.
