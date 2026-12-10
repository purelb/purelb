---
title: "Uninstall"
description: "Remove PureLB from a cluster, and the few things it leaves on each node."
weight: 50
aliases: ["/docs/installation/uninstall/"]
---

LoadBalancer Services keep their addresses in their status after PureLB is removed, but no node announces them any more. Delete them, or move them to another load balancer, first.

## Before you uninstall

Do these in order, whichever way PureLB was installed.

1. **Egress.** If any LBNodeAgent enables [egress]({{< relref "/docs/configuration/egress-policies" >}}), delete your Egress and ClusterEgress policies, then set `spec.egress.enabled: false` on every LBNodeAgent (`kubectl purelb egress disable --lbnodeagent <name>` does it and waits). Wait until no node reports egress programmed (the `PROGRAMMED` column is empty on every row):

   ```sh
   kubectl get egressnodestates -o custom-columns=NODE:.metadata.name,PROGRAMMED:.status.programmed
   ```

   The Helm chart's pre-delete hook does the disabling and the waiting for you, but not the policy deletion.

2. **BGP.** Delete your BGPConfigurations while k8gobgp is still running:

   ```sh
   kubectl delete configs.bgp.purelb.io --all -A
   ```

   Use the full resource name: on a Calico cluster the short name `bgpconfig` means Calico's own BGPConfiguration, and `kubectl delete bgpconfig` would delete that instead.

   k8gobgp holds a finalizer on each one and removes it when the object is deleted. If k8gobgp is gone first, the object, its CRD and the `purelb-system` namespace stay `Terminating` until the finalizer is removed by hand.

## Manifest install

Delete the manifest you installed. It contains the CRDs, so they go too, and with them every ServiceGroup and LBNodeAgent:

```sh
VERSION=v0.17.0   # the release you installed
kubectl delete --ignore-not-found \
    -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-${VERSION}.yaml
```

Use the `-noegress` or `-nobgp` file if that is what you installed. `--ignore-not-found` is needed because the manifest deletes the CRDs before the default LBNodeAgent, which goes with its CRD.

## Helm install

```sh
helm uninstall purelb --namespace purelb-system --wait
```

Helm never deletes the CRDs it installed, and leaves the namespace. Remove them:

```sh
VERSION=v0.17.0   # the chart's release
kubectl delete --ignore-not-found \
    -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-crds-${VERSION}.yaml
kubectl delete namespace purelb-system
```

## What stays on each node

Kubernetes never removes host directories that pods mounted. After an uninstall each node keeps:

| Left on the node | From |
|---|---|
| `/run/purelb/cni-status.json` and `/run/purelb` | egress's `purelb-cni` |
| `/var/lib/purelb`, empty | egress |
| `/sys/fs/bpf/purelb`, empty, on nodes that ran egress with bpffs mounted | egress |

The node agent removes its dummy interface (`kube-lb0`, or the LBNodeAgent's `dummyInterface`) when it stops; it stays only on a node whose agent was killed instead.

None of them affects the node. `/run` and the BPF filesystem are cleared at reboot. To remove them now, run on each node:

```sh
sudo ip link delete kube-lb0     # only if it is still there
sudo rm -f /run/purelb/cni-status.json
sudo rmdir /run/purelb /var/lib/purelb /sys/fs/bpf/purelb
```

The node agent removes its [reply steering]({{< relref "/docs/configuration/lbnodeagent#multi-nic-nodes-reply-routing" >}}) when it stops. An agent that was killed instead, and never restarted, leaves the nftables tables `ip purelb_lb` and `ip6 purelb_lb`, routing rules at preferences 69 to 71 (`fwmark` rules, IPv4 and IPv6), routes in tables 8000 to 8060, and `src_valid_mark` on the NICs those routes use. `kubectl purelb egress cleanup --node <node>` removes them too; by hand:

```sh
sudo nft delete table ip purelb_lb
sudo nft delete table ip6 purelb_lb
ip rule show; ip -6 rule show       # delete each fwmark rule at 69, 70 and 71:
sudo ip rule del pref 70 fwmark <mark>/<mask>
sudo ip route flush table <8000-8060, as the pref 71 rules name>
sudo sysctl net.ipv4.conf.<nic>.src_valid_mark=0
```

`rmdir` removes only empty directories. If it reports one isn't empty, egress wasn't turned off on that node before the uninstall, and the node may still have egress's programs, CNI chain entry and plugin. `kubectl purelb egress cleanup --node <node>` removes them, but it runs the installed agent's image, so it needs PureLB installed: reinstall the same release, run it, then uninstall again.
