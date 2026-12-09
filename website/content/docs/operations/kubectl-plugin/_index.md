---
title: "kubectl Plugin"
description: "Install and use kubectl-purelb for operational visibility into PureLB."
weight: 20
---

The `kubectl-purelb` plugin provides consolidated operational views of PureLB: pool utilization, service announcements, election state, BGP sessions, and configuration validation.

## Installation

Download the binary for your platform from the [latest release](https://github.com/purelb/purelb/releases/latest) and place it in your PATH.

**Linux (amd64):**
```sh
curl -LO https://github.com/purelb/purelb/releases/latest/download/kubectl-purelb-linux-amd64
chmod +x kubectl-purelb-linux-amd64
sudo mv kubectl-purelb-linux-amd64 /usr/local/bin/kubectl-purelb
```

**macOS (Apple Silicon):**
```sh
curl -LO https://github.com/purelb/purelb/releases/latest/download/kubectl-purelb-darwin-arm64
chmod +x kubectl-purelb-darwin-arm64
sudo mv kubectl-purelb-darwin-arm64 /usr/local/bin/kubectl-purelb
```

Verify:
```sh
kubectl purelb version
```

## Commands

Command | Description
--------|------------
`kubectl purelb status` | Cluster-wide health overview: components, pools, election, BGP, services, address guard
`kubectl purelb pools` | ServiceGroup pool utilization (total, used, free per range)
`kubectl purelb services` | All PureLB-managed services with announcer info, and the Egress using each address
`kubectl purelb services reevaluate` | Have the allocator re-evaluate Services' addresses, and show each before and after
`kubectl purelb election` | Node Lease status, subnet coverage, health
`kubectl purelb bgp sessions` | BGP neighbor state per node
`kubectl purelb bgp dataplane` | Route pipeline: netlinkImport -> RIB -> advertise -> netlinkExport
`kubectl purelb bgp reset` | Reset BGP sessions, hard or soft, and wait until each is established again
`kubectl purelb agent restart` | Restart node agents or the allocator, and wait until each is working again
`kubectl purelb inspect <ns/svc>` | Deep-dive single service diagnosis, including what the address guard allows on each address
`kubectl purelb guard` | Address guard state per node, live from the agents: loaded, attached, restart pending, drops
`kubectl purelb validate` | Configuration consistency checks; `--live` also checks each node's egress settings
`kubectl purelb egress list` | Every Egress and ClusterEgress, one row per address: announcers, slices, problems
`kubectl purelb egress inspect <ns/name>` | One policy: conditions, addresses, slices by node, selected and excluded pods, events
`kubectl purelb egress nodes` | Each node's egress state from its EgressNodeState: stage, ready, slots, Lease
`kubectl purelb egress trace <ns/pod> [--dst <dst>]` | What egress does with a pod, or with one flow: policy, address, ports, holders, route
`kubectl purelb egress dump` | Each node's egress conditions and datapath, read live
`kubectl purelb egress opt-out` / `opt-in` | Take pods out of egress, or put them back, and wait until the policies follow
`kubectl purelb egress enable` / `disable` | Turn egress on or off on an LBNodeAgent's nodes, with checks first and waiting after
`kubectl purelb egress release-quarantine <address>` | Free a deleted policy's quarantined address now
`kubectl purelb egress cleanup` | Break-glass: remove egress from a node whose agent can't
`kubectl purelb egress release-finalizers` | Break-glass: free policies stuck without the allocator
`kubectl purelb gobgp <args>` | Proxy the gobgp CLI into the k8gobgp sidecar
`kubectl purelb ip <args>` | Proxy the `ip` command into a lbnodeagent pod
`kubectl purelb dashboard` | Live monitoring view in the terminal
`kubectl purelb version` | Show plugin and component versions
`kubectl purelb collect` | Write a support bundle for a bug report: resources, logs, metrics and command output, with passwords redacted

All commands support `--namespace`, `--context`, and `--kubeconfig` flags. Most support `--output json` or `--output yaml` for scripting.

See the [kubectl Plugin Reference]({{< relref "/docs/reference/kubectl-plugin-reference" >}}) for complete flag documentation and examples per command.
