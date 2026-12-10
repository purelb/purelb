---
title: "kubectl Plugin Commands"
description: "Complete reference for all kubectl-purelb subcommands and flags."
weight: 50
---

All commands support these global flags:

Flag | Description
-----|------------
`--kubeconfig` | Path to kubeconfig file
`--context` | Kubernetes context to use
`--namespace` / `-n` | Namespace (default: `purelb-system` for most commands)
`--output` / `-o` | Output format: `json`, `yaml`, or default table

## status

Cluster-wide health overview.

```sh
kubectl purelb status
```

Shows: component health (allocator, lbnodeagent pods), pool utilization summary, election health, BGP session summary, managed service count, the [address guard]({{< relref "/docs/configuration/address-guard" >}}) mode across nodes (for example `enforce 4 | monitor 1`, or `off`) with any nodes that need an `lbnodeagent` restart or have stood down (read live from the agents, as `guard` does), where Services have local pool addresses the nodes whose [reply steering]({{< relref "/docs/configuration/lbnodeagent#multi-nic-nodes-reply-routing" >}}) leaves VIPs unsteered or whose agent couldn't be read (the same read), and overall status with warnings.

## pools

ServiceGroup pool utilization.

```sh
kubectl purelb pools [flags]
```

Flag | Description
-----|------------
`--service-group` | Filter to a specific ServiceGroup
`--show-services` | Show which services are using each pool

## services

All PureLB-managed services.

```sh
kubectl purelb services [flags]
```

One row per address. The EGRESS column names the Egress whose pods also leave through the address (its `serviceRef`), separately for each family; `-` where none does, or where egress isn't installed or the role can't read EgressEndpoints.

Flag | Description
-----|------------
`--all-namespaces` / `-A` | Show services from all namespaces
`--pool` | Filter by ServiceGroup name
`--node` | Filter by announcing node
`--ip` | Filter by allocated IP
`--problems` | Show only services with detected issues

## services reevaluate

Sets `purelb.io/re-evaluate` on Services and waits for the allocator to process them, then shows each address before and after, by family. An address that no pool of the Service's ServiceGroup contains any more is allocated again; the others are kept (see [Force Re-Evaluation]({{< relref "/docs/operations/services" >}}#force-re-evaluation)).

```sh
kubectl purelb services reevaluate <namespace/name>... [flags]
kubectl purelb services reevaluate --service-group <name> [flags]
```

Services sharing an address with a selected one are added, since a shared address moves for each Service separately. Pinned Services (`purelb.io/addresses` or `spec.loadBalancerIP`) and Services of an external IPAM ServiceGroup are listed as skipped. `--service-group` selects every LoadBalancer Service, in any namespace, that names the group or has addresses from it.

More than one Service needs confirmation: a prompt, or `--yes` without a terminal. The command exits non-zero when a Service isn't processed in time or is left without an address of one of its families.

Flag | Description
-----|------------
`--service-group` | Every Service that names this ServiceGroup or has addresses from it
`--dry-run` | Print what would change, and change nothing
`--yes` | Don't ask before changing more than one Service
`--timeout` | How long to wait for the allocator (default `60s`)
`--debug` | Print each API call and decision

It needs `patch` on Services: see the `purelb:plugin-operator` role in `cmd/kubectl-purelb/rbac-sample.yaml`.

## election

Node Lease status and subnet coverage.

```sh
kubectl purelb election [flags]
```

Flag | Description
-----|------------
`--check` | Run health checks and report problems
`--node` | Show details for a specific node
`--simulate-drain` | Show what would happen if a node were drained

## bgp sessions

BGP neighbor state per node.

```sh
kubectl purelb bgp sessions [flags]
```

Flag | Description
-----|------------
`--check` | Run health checks and report problems
`--node` | Filter to a specific node

## bgp dataplane

Route pipeline health: netlinkImport -> RIB -> advertise -> netlinkExport.

```sh
kubectl purelb bgp dataplane [flags]
```

Flag | Description
-----|------------
`--check` | Run health checks and report problems
`--import-only` | Show only import pipeline
`--export-only` | Show only export pipeline

## bgp reset

Resets a node's BGP sessions with gobgp, in its k8gobgp sidecar, and waits until each is established again. Session state is read live from gobgp, not from BGPNodeStatus, which k8gobgp writes only on its heartbeat.

```sh
kubectl purelb bgp reset (--node <node> | --all) [--neighbor <address>] [--soft] [flags]
```

```
NODE    NEIGHBOR      BEFORE                         AFTER                          RESULT
node-1  2001:db8::1   up since 2026-12-08T14:42:30Z  up since 2026-12-08T15:31:27Z  established again after 32.9s
```

A reset drops the session; how soon it comes back depends on the peers' timers. `--soft` sends a route refresh and keeps the session. More than one session needs confirmation: a prompt, or `--yes` without a terminal.

Flag | Description
-----|------------
`--node` | Only this node
`--all` | Every node
`--neighbor` | Only this neighbor address
`--soft` | Route refresh, without dropping the session
`--dry-run` | Print what would change, and change nothing
`--yes` | Don't ask before changing more than one session
`--timeout` | How long to wait for each session (default `3m`)
`--debug` | Print each gobgp call and decision

It needs `create` on pods/exec in the PureLB namespace: see the `purelb:plugin-operator-agents` role in `cmd/kubectl-purelb/rbac-sample.yaml`.

## agent restart

Restarts PureLB's components and waits until each works again.

```sh
kubectl purelb agent restart (--node <node> | --all | --allocator) [flags]
```

For a node, it deletes the node's lbnodeagent pod, then waits until the DaemonSet's new pod is Ready, holds the node's Lease (the Lease's `purelb.io/instance` is the new pod's UID, renewed within its duration), and has every BGP session the old pod had established again. An agent's readiness only says its caches have synced, which is why it waits for the Lease and BGP as well. `--all` restarts every node's agent, one at a time, and stops at the first node that doesn't recover. `--allocator` deletes the allocator pod and waits for the new one to be Ready.

```
node-1: lbnodeagent-5nxgl -> lbnodeagent-9v9lw: Ready at 12.2s, Lease held at 12.2s, 1 BGP session(s) established at 12.4s
```

While a node's agent restarts, the addresses it holds move to other nodes, and back when the election returns them. With `imagePullPolicy: Always`, the new pod runs whatever image its tag names now.

Flag | Description
-----|------------
`--node` | Restart this node's agent
`--all` | Restart every node's agent, one at a time
`--allocator` | Restart the allocator
`--dry-run` | Print what would change, and change nothing
`--yes` | Don't ask before restarting more than one agent
`--timeout` | How long to wait, for each node (default `3m`)
`--debug` | Print each API call and decision

It needs `delete` on pods, `create` on pods/exec and `get` on leases in the PureLB namespace: see the `purelb:plugin-operator-agents` role.

## inspect

Deep-dive diagnosis of a single service.

```sh
kubectl purelb inspect <namespace>/<service>
```

Shows: allocation source, pool type, announcing node/interface, election state, endpoint health, what the address guard lets through to each address (the Service ports, combined across Services sharing it, plus allowed ICMP) and its mode where the address is filtered, and any detected problems. The announcing node is cross-checked against node leases, so an entry left behind by a departed node is flagged as unhealthy rather than reported as the current announcer.

## guard

The address guard on each node, read live from the node agents.

```sh
kubectl purelb guard [flags]
```

Flag | Description
-----|------------
`--node` | Only this node
`-o`, `--output` | `json` or `yaml`

For each node: the configured mode (from the LBNodeAgent), the state, whether the program is loaded, the interfaces and hooks it is attached to, where it runs in each tcx chain (CHAIN: one number per attached interface, in the ATTACHED order; `1` means it runs first, `2` that one program runs before it; `-` for an XDP link, which has no chain; `?` when the agent doesn't report it), packets dropped (and, in monitor mode, would-be drops), and the VIP with the most, counting both. Packet counts are cumulative since that agent started. Below the table: interfaces the guard should be on and isn't, VIPs not filtered and why, and VIPs whose rules couldn't be written. One row per node: during a rollout the running agent pod is read, not the terminating one.

Agents are read 32 at a time, each with its own 10-second timeout. The command exits non-zero only when no node's state could be read.

State | Meaning
------|--------
`enforcing`, `monitoring` | Loaded and attached
`off` | Not configured, nothing loaded
`RESTART REQUIRED` | Enabled or disabled after the agent started; restart `lbnodeagent` to apply it
`STANDING DOWN` | Configured with `failurePolicy: closed` and not working: the node announces nothing
`NOT LOADED` | Configured, but the program couldn't load (kernel or `BPF` capability)
`NOT ATTACHED` | Loaded, but attached to no interface
`UNKNOWN` | The agent's metrics couldn't be read; the reason is printed below the table

This state exists only in the agents' metrics, which the plugin reads through the API server's pod proxy: it needs `get` on `pods/proxy` in the PureLB namespace, which `cmd/kubectl-purelb/rbac-sample.yaml` grants with a separate namespaced Role (`purelb:plugin-metrics`). That permission is wider than reading metrics: it lets its holder send an HTTP GET to any port of any pod in the namespace, and because lbnodeagent runs with `hostNetwork`, that means any HTTP service on a node's address the API server can reach. Bind it only to users who should have that. Without it, the command says so and shows the state as unknown. `status` reads the same state to flag nodes that need a restart or have stood down: while some LBNodeAgent configures the guard, and after a change that may have removed it (an LBNodeAgent edited, or an `AddressGuardRestartRequired` Event, since the oldest agent started).

## egress list

Every Egress and ClusterEgress, one row per address.

```sh
kubectl purelb egress list [-o json|yaml]
```

Each policy's `Ready` condition, the pods it selects, and for each address its family, the nodes announcing it, its slices active and free, and the policy's False conditions. A policy without addresses has one row. Under a ServiceGroup's `statusDetail: Redacted` the announcers are left out.

## egress inspect

Everything about one policy: `namespace/name` for an Egress, `name` for a ClusterEgress.

```sh
kubectl purelb egress inspect (<namespace/name> | <name>) [-o json|yaml]
```

Its ServiceGroup (or, with `serviceRef`, its Service), priority, `failurePolicy` and `helpers`; its conditions with their messages; its addresses with pool, placement, announcers and capacity; each node's slice of each address, with its ports and state; the pods it selects, by node; the pods it excludes and why; and its last 20 events. A ClusterEgress's events are in the `default` namespace; under `Redacted` the events that name nodes are on the address's EgressEndpoints, and are shown too.

## egress nodes

Each node's egress state, from its EgressNodeState.

```sh
kubectl purelb egress nodes [-o json|yaml]
```

Column | Meaning
-------|--------
`CAPABLE` | The node's `purelb.io/egress-capable` label
`STAGE` | The pod stage its agent reports: `Netfilter`, `EBPF`, or `Unprobed` until a selected pod starts there
`READY` | Its `DatapathReady` condition
`SLOTS` | Pod-set slots in use
`PROGRAMMED` | The release of the agent that programmed it
`LEASE` | Whether the node's election Lease is `live` or `lapsed`
`PROBLEMS` | Its False conditions and address faults

When a node has address faults, an `Address faults` section under the table lists each with its reason and message.

Read from the API, without exec. A node without an EgressNodeState shows `-`. `egress dump` reads the nodes themselves.

## egress trace

What egress does with a pod, or with one of its flows.

```sh
kubectl purelb egress trace <namespace/pod> [--dst <address[:port][/protocol]>] [flags]
```

Flag | Description
-----|------------
`--dst` | Destination. IPv6 with a port: `[2001:db8::1]:53/udp`. The protocol defaults to TCP
`--live` | Also read the pod's node's and the holders' datapaths. Needs `--dst`
`-o`, `--output` | `json` or `yaml`

Without `--dst`: the policies selecting the pod, highest rank first, with their destinations, and the address and ports the pod's node has for each; the policies that exclude it, and why; or that no policy selects it.

With `--dst`: the policies selecting the pod, by rank, and which cover the destination; the winner and its `failurePolicy`; the address and ports the pod's node has; the pod stage; the nodes holding the address, and whether the flow goes `direct` or through the `tunnel`. It's computed from API objects, without knowing the cluster's networks, so a destination inside the cluster reads as covered and doesn't use egress.

`--live` needs `create` on `pods/exec` in the PureLB namespace: the `purelb:plugin-egress-live` Role in `rbac-sample.yaml`. That runs commands as the agent, with its capabilities.

## egress dump

Each node's egress conditions and datapath.

```sh
kubectl purelb egress dump [flags]
```

Flag | Description
-----|------------
`--node` | Only this node
`-o`, `--output` | `json` or `yaml`

The node's conditions that are False and its faults, its pod stage as its agent reports it (`Unprobed` until a selected pod starts there), then what the kernel has: NAT flow count, pod devices, each address with its slice owners and traffic, the connection-tracking helpers (`FTP`, `SIP`) its table runs and for which slots, slots (a slot that runs helpers lists them and its expected flows: connections a helper opened for it), and with `-o json` packet counts by reason. Needs the same `pods/exec` access as `trace --live`.

## egress opt-out / opt-in

Take pods out of egress, or put them back.

```sh
kubectl purelb egress opt-out (<namespace/pod>... | <namespace> -l <selector>) [flags]
kubectl purelb egress opt-in  (<namespace/pod>... | <namespace> -l <selector>) [flags]
```

Flag | Description
-----|------------
`-l`, `--selector` | Label selector for pods in the namespace given
`--dry-run` | Show what would change, and change nothing
`--yes` | Don't ask before changing more than one pod
`--timeout` | How long to wait (default `60s`)
`--debug` | Print each API call

`opt-out` annotates the pods `purelb.io/egress: "false"` and waits until each policy that honours it (`optOut: Allowed`, an Egress's default) no longer selects them. It lists the policies with `optOut: Denied` (a ClusterEgress's default) that keep selecting the pod, and refuses a pod that only such policies select, or that no policy selects. The annotation is on the pod: a replacement its controller creates doesn't carry it, so to keep a workload out put it in the pod template. `opt-in` removes the annotation and waits until each policy that listed the pod as `OptedOut` selects it again. Needs the `purelb:plugin-operator` ClusterRole in `rbac-sample.yaml`.

## egress enable / disable

Turn egress on or off on the nodes that take it from an LBNodeAgent.

```sh
kubectl purelb egress enable  --lbnodeagent <name> [flags]
kubectl purelb egress disable --lbnodeagent <name> [flags]
```

Flag | Description
-----|------------
`--lbnodeagent` | The LBNodeAgent, in the PureLB namespace
`--dry-run` | Show the nodes, and with `enable` run the checks, and change nothing
`--yes` | Don't ask before changing more than one node
`--timeout` | How long to wait (default `5m`)
`--debug` | Print each API call

The nodes are those that take their egress settings from that LBNodeAgent: a node takes them from the first matching LBNodeAgent that has an `egress` block. One without the block gets one, which for `disable` turns egress off on the nodes it selects even when another LBNodeAgent enables it there.

`enable` first runs the node checks `validate --live` runs, through each of those nodes' agents, and refuses if any fails or a node can't be read. It then sets `spec.egress.enabled: true` and waits until each node reports egress programmed and `DatapathReady`. `disable` sets `enabled: false` and waits until each node reports its egress removed (`status.programmed` empty); a node that doesn't finish is listed, and `egress cleanup --node` removes egress from it without its agent. While a node's egress is off, a `serviceRef` Egress whose Service that node announces has no announcer for that address. Needs the `purelb:plugin-operator-agents` Role in `rbac-sample.yaml`.

## egress release-quarantine

Free quarantined egress addresses before their quarantine ends.

```sh
kubectl purelb egress release-quarantine <address>... [flags]
```

Flag | Description
-----|------------
`--dry-run` | Show the quarantined addresses, and change nothing
`--yes` | Don't ask
`--timeout` | How long to wait (default `60s`)
`--debug` | Print each API call

When a policy is deleted, its addresses stay allocated for the ServiceGroup's `releaseQuarantine`, so that a partner who allow-listed one doesn't see another workload's traffic from it too soon. This shows each address's policy and quarantine end, always asks first (or takes `--yes`), sets the quarantined EgressEndpoints' `spec.until` to now, and waits until the allocator has released each address to its pool and deleted its EgressEndpoints. Needs the `purelb:plugin-egress-admin` Role in `rbac-sample.yaml`.

## egress cleanup

Break-glass: remove egress from nodes whose agent can't.

```sh
kubectl purelb egress cleanup (--node <node> | --all) [--force]
```

Runs a privileged pod on each node that removes the CNI chain entry and plugin, programs, pins, nft table, routing rules and tunnel, and the plugin's files, and the node agent's reply steering. It resets egress's flows. It refuses while an LBNodeAgent enables egress, since the agent would put it all back, unless given `--force`. Needs the `purelb:plugin-egress-admin` Role in `rbac-sample.yaml`.

## egress release-finalizers

Break-glass: free policies stuck deleting because the allocator is gone.

```sh
kubectl purelb egress release-finalizers (<namespace/name> | <name> | --all)
```

Removes `purelb.io/egress` from an Egress (`<namespace/name>`) or ClusterEgress (`<name>`) and its EgressEndpoints. Quarantine and any external IPAM's release are skipped. Needs the `purelb:plugin-egress-admin` roles in `rbac-sample.yaml`.

## validate

Configuration consistency checks.

```sh
kubectl purelb validate [flags]
```

Flag | Description
-----|------------
`--strict` | Fail on warnings (for CI/CD)
`--live` | Also check each node's egress settings: kernel config, bpffs, forwarding, `arp_announce`, chain order. Runs `lbnodeagent diag` through `kubectl exec`

Checks: overlapping pools, unreachable subnets, missing BGP configuration for remote pools, LBNodeAgent consistency, a Calico node address that is a PureLB address (pool, Service or egress address; see [Calico node addresses](../../getting-started/prerequisites/#calico-node-addresses)), and for the address guard: an installed LBNodeAgent CRD that would silently drop `addressGuard`, nodes whose kernel is too old to run it, an lbnodeagent container without the `BPF` capability, and excluded interfaces.

The capability and CRD checks read the lbnodeagent DaemonSet and the LBNodeAgent CRD. The sample ClusterRole in `cmd/kubectl-purelb/rbac-sample.yaml` grants that read access; without it these checks report "unable to check" instead of failing.

## gobgp

Proxy the gobgp CLI into the k8gobgp sidecar.

```sh
kubectl purelb gobgp <gobgp-args>
```

Examples:
```sh
kubectl purelb gobgp neighbor
kubectl purelb gobgp global rib -a ipv4
kubectl purelb gobgp global rib -a ipv6
```

## ip

Proxy the `ip` command into a lbnodeagent pod.

```sh
kubectl purelb ip <ip-args>
```

Examples:
```sh
kubectl purelb ip addr show
kubectl purelb ip addr show dev kube-lb0
kubectl purelb ip route show
```

## dashboard

Live terminal monitoring view.

```sh
kubectl purelb dashboard
```

Shows a consolidated live view of pool status, election health, and BGP sessions.

## collect

Write a support bundle for a bug report.

```sh
kubectl purelb collect [-o <file.tgz>]
```

Flag | Description
-----|------------
`-o`, `--output` | Bundle file. Default `purelb-collect-<UTC time>.tgz` in the current directory

The bundle is a gzipped tar file, readable only by you:

Path | Contents
-----|---------
`index.txt` | When and where it was collected, and each part with `ok`, `skip` or `FAIL` and its error
`resources/<resource>.<group>.yaml` | Every object of every resource in `purelb.io` and `bgp.purelb.io`
`services.yaml` | LoadBalancer Services, and Services with a `purelb.io/` annotation, in every namespace
`leases.yaml` | The Leases in PureLB's namespace
`logs/<pod>/<container>.log` | Every container of the agent and allocator pods; `<container>.previous.log` too when it has restarted
`metrics/<pod>/<port>.txt` | Each pod's metrics ports: `monitoring` (7472), and k8gobgp's `metrics` (7473) and `gobgp-metrics` (7475)
`commands/<command>.txt` | The output of `status`, `validate --live`, `election`, `bgp sessions`, `bgp dataplane`, `guard` and `egress dump`

Secrets are never read. Every `authPassword` value (the BGP configuration's inline password) is replaced with `REDACTED`, and objects lose their `kubectl.kubernetes.io/last-applied-configuration` annotation, which repeats the password, and their `managedFields`. Check the bundle before you share it: logs and metrics carry your addresses and node names.

A part it can't read, for example without access, is listed in `index.txt` and the rest is still collected. It never overwrites a file. Logs need get on `pods/log` (the `purelb:plugin-collect` Role in `rbac-sample.yaml`), metrics get on `pods/proxy`, and `validate --live` and `egress dump` create on `pods/exec`.

## version

Show plugin and component versions.

```sh
kubectl purelb version
```
