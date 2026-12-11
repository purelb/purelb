---
title: "Egress and Your CNI"
description: "Which CNIs egress is tested on, the datapath stage each uses, and what each needs."
weight: 35
---

{{< badge style="info" title="Egress" value="beta" >}}

Egress works alongside your CNI: it doesn't replace it, and it touches only the traffic its policies select. How it translates that traffic depends on how the CNI sends pod traffic out of the node, so PureLB probes each node and picks a stage ([The Datapath]({{< relref "/docs/concepts/egress#the-datapath-two-stages" >}})). This page lists the CNIs egress is tested on, and what some of them need.

## Tested CNIs

PureLB finds out how each node's traffic flows with a probe, and runs one of two stages. The CNI plugin sends the probe from the first selected pod to start after the agent does. Where the selected pods were already running when a policy selected them, the agent sends it on a running pod's behalf, so creating an `Egress` for an existing workload works the same way. On netkit devices (Cilium's netkit mode) the agent can't, so a running pod a `FailClosed` policy selects is held until a selected pod starts on that node and probes.

- The **netfilter stage** tags pods in eBPF and translates in nft, where the pod's traffic reaches the host's forward path.
- The **eBPF stage** translates in eBPF on the NIC with PureLB's own NAT table, where the CNI redirects pod traffic past netfilter.

Tested means the egress suite passed on a cluster running that CNI in that mode. Any other CNI, or mode, is untested.

CNI | Stage | Status
---|---|---
Flannel | Netfilter | Tested
Calico, iptables or nftables dataplane | Netfilter | Tested
Calico eBPF, `natOutgoing` on | Netfilter, by source address | Tested
Calico eBPF, `natOutgoing` off | eBPF | Tested
Cilium, legacy host routing | Netfilter, by source address | Tested
Cilium, eBPF host routing, veth | eBPF | Tested
Cilium, eBPF host routing, netkit | eBPF | Tested
Antrea | Netfilter | Tested
Canal | Netfilter | Tested
kube-router | Netfilter | Tested

### Cilium

Cilium owns its CNI configuration and rewrites it, so `purelb-cni` can't add the plugin. Add it through Cilium's own configuration: a ConfigMap holding Cilium's conflist with PureLB's plugin appended, named by Cilium's Helm `cni.configMap`.

> [!WARNING]
> **Enable egress before `cni.configMap` names the plugin**, or no pod can start: the plugin fails ADD while there is no agent for it to ask. Turning egress off, do it the other way round.

{{% steps %}}

1. ## Turn egress on

   [Enable egress]({{< relref "/docs/configuration/lbnodeagent#turning-it-on" >}}) on the nodes, and wait until every node reports `READY` `True`:

   ```sh
   kubectl -n purelb-system patch lbnodeagent default --type merge -p '{"spec":{"egress":{"enabled":true}}}'
   kubectl get egressnodestates
   ```

2. ## Give Cilium a conflist with the plugin

   Copy the conflist Cilium writes (`/etc/cni/net.d/05-cilium.conflist` on a node) and append `{"type":"purelb-egress"}` to its `plugins`. For Cilium 1.20's default conflist:

   ```sh
   kubectl -n kube-system create configmap purelb-cilium-cni --from-literal=cni-config='{"cniVersion":"1.0.0","name":"cilium","plugins":[{"type":"cilium-cni","enable-debug":false,"log-file":"/var/run/cilium/cilium-cni.log"},{"type":"purelb-egress"}]}'
   ```

   The copy is tied to your Cilium version and settings: compare it with Cilium's own conflist whenever you upgrade or reconfigure Cilium.

3. ## Point Cilium at it

   ```sh
   helm upgrade cilium cilium --repo https://helm.cilium.io -n kube-system --version <your Cilium version> \
     --reuse-values --set cni.configMap=purelb-cilium-cni
   kubectl -n kube-system rollout status ds/cilium
   ```

   The upgrade restarts Cilium's agents, which write the new conflist on each node.

4. ## Check it

   Every node's conflist now ends with the plugin, and `validate --live` passes:

   ```console
   $ cat /etc/cni/net.d/05-cilium.conflist
   {"cniVersion":"1.0.0","name":"cilium","plugins":[{"type":"cilium-cni","enable-debug":false,"log-file":"/var/run/cilium/cilium-cni.log"},{"type":"purelb-egress"}]}
   $ kubectl purelb validate --live
   ...
   PASS  Egress: purelb-cni is ready on 3 nodes, using /etc/cni/net.d and /opt/cni/bin
   ...
   Result: 0 FAIL, 0 WARN, 9 PASS
   ```

{{% /steps %}}

To turn egress off, first remove `cni.configMap` from Cilium's values and wait for the rollout, then disable egress on the LBNodeAgent. Disabling egress removes the plugin from the nodes, and a conflist that still names it stops pods from starting.

### Calico

- On the eBPF dataplane, the selected pods' pools on a node must share `natOutgoing`. A node that can't translate reports `NATOutgoingRequired`.
- On the eBPF dataplane Calico's own rules use two of the four mark bytes egress can take, and the `portmap` plugin's hostPort rules a third, so only the default `0x000000ff` may be free. If another rule then uses it, the node keeps it and reports `MarkConflict` (its log says no other byte is free).
- Calico's IPv6 node-address autodetection must not pick PureLB's addresses: see [Calico node addresses](../../getting-started/prerequisites/#calico-node-addresses).
- Calico's BGP and k8gobgp both want port 179. Either turn off Calico's BGP and use VXLAN, or install PureLB without BGP and let Calico's BGP advertise remote addresses ([Advertising with Calico's BGP]({{< relref "/docs/configuration/bgp#advertising-with-calicos-bgp" >}})).

## What the eBPF stage doesn't do

- SCTP on a slice address: `ProtocolUnsupported`. PerPod addresses carry it.
- Conntrack helpers: `HelpersUnsupported`.
- Its flows aren't in `conntrack -L`, and `flowLog` is off there. `kubectl purelb egress dump` shows its NAT flow count.

## MTU

Tunnelled traffic carries 36 more bytes over an IPv4 underlay and 56 over IPv6, plus 14 in L2 mode. Prefer an underlay MTU that much larger than the pool interface's, so full-size packets fit. Where you can't, PureLB computes the path MTU, clamps TCP MSS on both paths, and answers oversize packets with an ICMP error.

A packet too big for the path that may not be fragmented (IPv6, or IPv4 with DF) is answered with an ICMP error. An IPv4 datagram without DF is fragmented by the netfilter stage, but the eBPF stage can't fragment: one longer than its pool interface's MTU is dropped and counted under reason `too_big` in `purelb_egress_datapath_packets_total`. Give pool interfaces the default route's MTU (`kubectl purelb validate --live` warns where one is smaller). Across an IPv6-only underlay, an IPv4 datagram without DF longer than the tunnel MTU can't be carried on either stage: a reply is dropped and counted `too_big`, and the kernel drops a pod's datagram on the eBPF stage, uncounted.

## Encryption

Egress's tunnel doesn't go through WireGuard or IPsec between nodes. A node that encrypts reports `UnderlayEncrypted=False UnderlayUnencrypted`, and egress keeps working. Keep this in mind if pod traffic must stay encrypted until it leaves the cluster.

## What Egress Adds to a Node

The node agent's capabilities stay `NET_ADMIN`, `NET_RAW` and `BPF`. Egress adds hostPaths for `/sys/fs/bpf`, `/sys/fs/cgroup`, `/var/lib/purelb` and `/run/purelb`. The agent pins its programs in `/sys/fs/bpf/purelb`, which it creates only where bpffs is mounted; on a node without bpffs it runs without pins, so a restarted agent detaches and attaches its programs again. Egress also adds a token-less `purelb-cni` DaemonSet, which owns the CNI directories. On k3s with its own flannel, set its CNI paths in the chart's values ([Install]({{< relref "/docs/getting-started/install" >}})); RKE2 uses the default paths.
