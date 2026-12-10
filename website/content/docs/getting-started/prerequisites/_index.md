---
title: "Prerequisites"
description: "Kubernetes, kernel and network requirements, for load balancing and for egress."
weight: 10
aliases: ["/docs/installation/prerequisites/"]
---

PureLB has a few requirements for every cluster, and a few more for the features you turn on. Check them before you install. Once PureLB is installed, `kubectl purelb validate --live` checks most of them on every node.

## At a Glance

Requirement | LoadBalancer Services | Egress | Address guard
------------|-----------------------|--------|--------------
[Kubernetes 1.31 or newer](#kubernetes) | Yes | Yes | Yes
[Linux nodes and a working CNI](#nodes) | Yes | A [tested CNI]({{< relref "/docs/configuration/egress-cnis" >}}) | Yes
[The `dummy` kernel module](#kernel-modules) | Yes | Yes | Yes
[ARP settings](#arp-settings) | Local pools | Local pools | --
[Kernel 6.6 or newer](#kernel) | -- | With the CVE-2025-40183 fix | Yes
[Forwarding on](#egress-node-settings) | -- | Yes | --
[kube-proxy in iptables or nftables mode](#kube-proxy) | -- | Yes | --
[Calico's IPv6 node address](#calico-node-addresses) | On Calico | On Calico | --
[BGP port 179](#bgp) | Remote (routed) pools | Remote (routed) pools | --
[Control-plane memory](#control-plane-sizing-for-egress) | -- | Yes | --

## Kubernetes

Kubernetes 1.31 or newer, for every install. PureLB's custom resources validate addresses and networks with the Kubernetes CEL IP and CIDR functions, which earlier API servers reject: on 1.30 and older the CRDs don't install. The Helm chart refuses older clusters.

## Nodes

- **Linux.** PureLB places addresses with the Linux netlink API.
- **A working [CNI](https://kubernetes.io/docs/concepts/extend-kubernetes/compute-storage-net/network-plugins/)**, running before PureLB is installed. Load balancing works with any CNI. Egress is tested on Flannel, Calico, Cilium, Antrea, Canal and kube-router: see [Egress and Your CNI]({{< relref "/docs/configuration/egress-cnis" >}}) for each one's needs. Cilium needs one extra step.

### Kernel

Load balancing has no kernel version requirement of its own. Two features do:

- **Egress:** Linux 6.6 or newer, with [CVE-2025-40183](https://nvd.nist.gov/vuln/detail/CVE-2025-40183) fixed: 6.6.113+, 6.12.54+, 6.17.4+, 6.18+, or a distribution backport. Older 6.6+ kernels leak memory on every tunnelled packet. On a kernel older than 6.6, the node reports `DatapathCompatible=False` with reason `KernelTooOld` and runs no egress.
- **Address guard:** Linux 6.6 or newer, and a container runtime whose default seccomp profile allows `bpf()` for a container with the `BPF` capability (containerd 1.7 does). Without them the guard can't run: with its default `failurePolicy: closed`, those nodes announce no addresses; with `open`, they announce them unfiltered.

### Kernel Modules

Every node agent creates a dummy interface, `kube-lb0`, for remote addresses, so the `dummy` kernel module must be loaded. The agent can't load it itself. Most distributions load it on demand; some, such as Rocky Linux 9 (and so RKE2 on it), don't, and the agent then fails with `failed adding dummy int kube-lb0: operation not supported` and announces nothing. Load it now and at every boot:

```sh
sudo modprobe dummy
echo dummy | sudo tee /etc/modules-load.d/purelb-dummy.conf
```

Egress's conntrack helpers (FTP, SIP, H.323) also need their `nf_nat_<helper>` module loaded at boot: see [Conntrack helpers]({{< relref "/docs/configuration/egress-policies#conntrack-helpers" >}}).

## ARP Settings

By default Linux answers ARP requests for any of its addresses on any interface, whichever interface received the request. Once PureLB adds a local address to a node, other interfaces can answer for it too, which looks like a duplicate address on the network. Make the kernel answer only for addresses on the receiving interface, and announce from them:

```sh
cat <<EOF | sudo tee /etc/sysctl.d/k8s_arp.conf
net.ipv4.conf.all.arp_ignore=1
net.ipv4.conf.all.arp_announce=2
EOF
sudo sysctl --system
```

Egress needs `arp_announce=2` on the interfaces local pools use: the setting above covers them.

> [!WARNING]
> Without this change, every node may answer for a local address, with the same effect as a duplicate IP address on the subnet.

## Egress Node Settings

Egress routes pod traffic through the node, so forwarding must be on, for each family you use:

```sh
cat <<EOF | sudo tee /etc/sysctl.d/purelb-egress.conf
net.ipv4.conf.all.forwarding=1
net.ipv6.conf.all.forwarding=1
EOF
sudo sysctl --system
```

With IPv6 forwarding on, Linux ignores router advertisements on an interface whose `accept_ra` is `1`: if a node's IPv6 default route comes from router advertisements, set `accept_ra=2` on that interface, or the route expires.

Egress also tunnels traffic between nodes over UDP port 6082 by default (the LBNodeAgent's `egress.tunnelPort`): allow it between nodes.

## kube-proxy

Egress works with kube-proxy in iptables or nftables mode, and with CNIs that replace kube-proxy. kube-proxy in IPVS mode isn't supported: `kubectl purelb validate` fails on it.

Load balancing works with every kube-proxy mode. Reply routing for local addresses on a second NIC is tested with iptables and nftables only ([Multi-NIC Nodes]({{< relref "/docs/configuration/lbnodeagent#multi-nic-nodes-reply-routing" >}})).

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

## BGP

Remote (routed) pools are advertised by the k8gobgp sidecar, which the default install includes:

- TCP port 179 must be free on every node, and open between the nodes and your BGP routers.
- Your routers must be configured to peer with the nodes. See [BGP Routing]({{< relref "/docs/configuration/bgp" >}}).

Calico's own BGP also wants port 179: turn it off (and use VXLAN) or install PureLB without BGP ([Install]({{< relref "/docs/getting-started/install#what-each-install-includes" >}})). Without BGP, local pools need nothing more, and Calico's BGP can advertise remote pools: see [Advertising with Calico's BGP]({{< relref "/docs/configuration/bgp#advertising-with-calicos-bgp" >}}).

## Control-Plane Sizing for Egress

Egress writes its per-node state (`EgressNodeState`, `EgressEndpoints`) often, and the kube-apiserver's watch cache keeps recent events of each resource in memory. Measured at 500 nodes, 500 egress addresses and a 5,000-pod rollout at 50 pods a second, the API server used about 4.6 GiB more memory at the rollout's peak and 1.1 GiB more in steady state, with no throttling or late Lease renewals. The cost grows with how fast pods start and stop on egress nodes. Size the control plane for it; turning the watch cache off for these resources isn't recommended, since it moves the reads to etcd.

## Ports Used on Each Node

The node agent runs on the host network, so these ports are in use on every node:

Port | Protocol | Used by
-----|----------|--------
179 | TCP | BGP (k8gobgp sidecar)
7472 | TCP | Node agent metrics
7473 | TCP | k8gobgp controller metrics
7474 | TCP | k8gobgp health (`/healthz`, `/readyz`)
7475 | TCP | gobgpd metrics (node's primary address only)
3784 | UDP | BFD, only when a neighbor enables BFD
6082 (`tunnelPort`) | UDP | Egress's Geneve tunnel between nodes, only with egress enabled

## External IPAM

To take addresses from an [external IPAM system]({{< relref "/docs/configuration/external-ipam" >}}), you need a sidecar that implements PureLB's IPAM contract for it, running in the allocator pod. The sidecar sets its own requirements, such as network access to the IPAM API and credentials.
