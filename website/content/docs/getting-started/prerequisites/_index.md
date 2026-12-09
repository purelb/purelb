---
title: "Prerequisites"
description: "Cluster requirements and preparation before installing PureLB."
weight: 10
aliases: ["/docs/installation/prerequisites/"]
---

## Kubernetes Cluster

PureLB requires a Kubernetes cluster with:

- Kubernetes 1.31 or newer. PureLB's custom resources validate addresses and networks with the Kubernetes CEL IP and CIDR functions, which earlier versions reject.

- A working [Container Network Interface](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/network-plugins/) (CNI). The CNI must be operational before PureLB is installed.
- Linux nodes. PureLB uses the Linux netlink API to configure interfaces and routes.
- For the optional [egress](../../configuration/egress-policies/): a Linux kernel with CVE-2025-40183 fixed (6.6.113+, 6.12.54+, 6.17.4+ or 6.18+), and forwarding enabled.
- For the optional [address guard](../../configuration/address-guard/): Linux kernel 6.6 or newer, and a container runtime whose default seccomp profile allows `bpf()` for a container with the `BPF` capability (containerd 1.7 does). Without them the guard can't run: with its default `failurePolicy: closed` the affected nodes announce no addresses; with `open` they announce unfiltered.

## ARP Behavior

We recommend changing the Linux kernel's ARP behavior from its default. By default, Linux answers ARP requests for addresses on any interface, regardless of which interface received the request. This can cause problems when PureLB adds LoadBalancer addresses to interfaces.

Configure the kernel to only respond to ARP requests for addresses on the receiving interface:

```sh
cat <<EOF | sudo tee /etc/sysctl.d/k8s_arp.conf
net.ipv4.conf.all.arp_ignore=1
net.ipv4.conf.all.arp_announce=2
EOF
sudo sysctl --system
```

> [!WARNING]
> Without this change, all nodes may respond to locally allocated addresses, producing the same effect as duplicate IP addresses on the subnet.

## Calico Node Addresses

Calico records one address per family as each node's own. Its `interface` and `firstFound` autodetection methods can pick an address PureLB placed on the node's interface. PureLB places its local-pool IPv6 addresses deprecated, but those methods don't skip deprecated addresses. When the address then moves to another node, two nodes claim it. On Calico's eBPF dataplane Felix has been seen to restart for about a minute until it detects the node's address again, and no new pod gets networking meanwhile.

Set Calico's IPv6 autodetection to a method that skips PureLB's addresses. `canReach` uses the kernel's own source address toward a destination, which is never a deprecated address. Point it at the nodes' IPv6 gateway:

```yaml
apiVersion: operator.tigera.io/v1
kind: Installation
metadata:
  name: default
spec:
  calicoNetwork:
    nodeAddressAutodetectionV6:
      canReach: "<the nodes' IPv6 gateway>"
```

`cidrs` listing the node subnet's addresses outside PureLB's pools also works. `kubectl purelb validate` fails when a node's Calico address is a PureLB address.

## BGP Port Requirements

If you plan to use BGP routing (the default installation includes the k8gobgp sidecar):

- **Port 179 (TCP)** must be available on every node where lbnodeagent runs.
- Firewalls must allow TCP 179 between cluster nodes and the upstream BGP router.
- The upstream router must be configured for BGP peering with the cluster nodes.

If you do not need BGP, install PureLB with the `-nobgp` manifest variant or set `gobgp.enabled=false` in Helm.

## Ports Used on Each Node

lbnodeagent runs on the host network, so these ports are opened on every node:

Port | Protocol | Used by
-----|----------|--------
179 | TCP | BGP (k8gobgp sidecar)
7472 | TCP | lbnodeagent metrics
7473 | TCP | k8gobgp controller metrics
7474 | TCP | k8gobgp health (`/healthz`, `/readyz`)
7475 | TCP | gobgpd metrics (node's primary address only)
3784 | UDP | BFD, only when a neighbor enables BFD
`tunnelPort` | UDP | Egress's Geneve tunnel between nodes, only with egress enabled

## External IPAM Requirements

If you plan to use an [external IPAM system]({{< relref "/docs/configuration/external-ipam" >}}), you need a sidecar that implements PureLB's IPAM contract for it, running in the allocator pod. The sidecar's own requirements (network access to the IPAM API, credentials) are set by the sidecar.
