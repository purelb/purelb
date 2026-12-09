---
title: "LBNodeAgent"
description: "Configure the node agents: interfaces, node selection, GARP, address lifetimes, reply routing, the address guard and egress."
weight: 20
---

The LBNodeAgent CRD configures how node agents announce addresses. A single LBNodeAgent resource named `default` in `purelb-system` is created during installation and works for most environments.

```sh
kubectl get lbnodeagent -n purelb-system
NAME      AGE
default   5m
```

## Interface Selection

### Local Interface

The `localInterface` field determines which network interfaces PureLB uses to announce [local addresses]({{< relref "/docs/concepts/address-types#local-addresses" >}}). It governs **both** sides of announcement: which interface the address is added to, **and** which subnets the node advertises in the [election]({{< relref "/docs/concepts/election" >}}) — a node only becomes a candidate for an address whose subnet its selected interfaces carry.

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: default
  namespace: purelb-system
spec:
  local:
    localInterface: default
```

Value | Behavior
------|--------
`default` | Use the interface of the lowest-metric default route in the **main** routing table (recommended)
Regex pattern | Match interface names (e.g., `^eth[12]$`)

`default` reads only the main table: a default route in another table, such as one added for source-based policy routing, is ignored. With a regex, the node advertises the subnets of every matching interface, and each address goes on one of them: the first, in name order, whose subnet contains it.

> [!WARNING]
> Regex matching is **unanchored**: the pattern `eth` matches `veth1a2b3c` and every other name containing "eth". Always anchor your pattern (`^eth1$`, `^(eth1|eth2)$`) — an under-anchored regex on a busy node pulls pod and bridge interfaces into subnet detection, and the selected interface list is logged at info level when it changes so this is visible in the agent logs.

> [!WARNING]
> An **invalid regex** makes the node announce nothing: the agent emits a Warning Event on the LBNodeAgent resource, sets `purelb_lbnodeagent_selector_state{state="invalid"}` to 1, empties its lease subnets within a few seconds, and withdraws its addresses so they migrate to healthy nodes. A typo in a cluster-wide (catch-all) resource therefore affects **every node at once** — treat edits to it as change-window operations.

### Dummy Interface

The `dummyInterface` field names the interface for [remote addresses]({{< relref "/docs/concepts/address-types#remote-addresses" >}}). PureLB creates it automatically if it doesn't exist.

```yaml
spec:
  local:
    dummyInterface: kube-lb0
```

Default: `kube-lb0`. Change this only if you have a naming conflict.

### Additional Interfaces

The `interfaces` field adds extra interfaces by exact name, on top of whatever `localInterface` selects. Each listed interface participates in **both** subnet detection for the [election]({{< relref "/docs/concepts/election" >}}) and address announcement: when the primary selection (default route or regex) doesn't resolve an address, the listed interfaces are tried **in the order written** and the first one whose subnet contains the address wins. Interfaces that don't exist on a given node are skipped silently, so one cluster-wide resource works across heterogeneous nodes.

```yaml
spec:
  local:
    localInterface: default
    interfaces:
    - eth1
    - bond0
```

On a multi-NIC node with policy routing, name the interfaces in a `localInterface` regex instead, such as `^(eth1|eth2)$`. With `default`, which NIC counts as the default depends on the main table's route metrics: if they change, `interfaces` can end up naming the default interface again and the other NIC's subnet drops out of the election, with no warning.

## Node Selection (nodeSelector)

By default an LBNodeAgent resource applies to every node. The optional `nodeSelector` (a standard Kubernetes label selector) scopes it to matching nodes, enabling per-node-group configuration — the natural pattern for clusters with heterogeneous NIC naming or a few special multi-NIC nodes: one catch-all `default` resource plus a scoped override.

```yaml
# Catch-all for the cluster
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: default
  namespace: purelb-system
spec:
  local:
    localInterface: default
    addressGuard:
      mode: enforce
---
# Override for the dual-homed node(s)
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: dual-homed
  namespace: purelb-system
spec:
  nodeSelector:
    matchLabels:
      dual-homed: "true"
  local:
    localInterface: '^(eth1|eth2)$'
    addressGuard:          # repeated: nothing is inherited from the catch-all
      mode: enforce
```

On the nodes it selects, an override's `local` block replaces the catch-all's whole `local` block: nothing in it is merged. Repeat every `local` setting those nodes need, such as `addressGuard`, `garpConfig` or `addressConfig`; without the `addressGuard` above, the guard would be off on the dual-homed nodes. `spec.egress` is chosen separately, so an override without it keeps the catch-all's egress.

### Labelling nodes

A `nodeSelector` matches labels on Node objects. Set the label with `kubectl label`:

```sh
kubectl label node node-3 dual-homed=true
```

List which nodes carry it:

```sh
kubectl get nodes -l dual-homed=true
```

Remove it with a trailing `-`:

```sh
kubectl label node node-3 dual-homed-
```

The agent applies a label change at its next re-sync (see **Label evaluation** below). To apply it now, restart the agent on that node:

```sh
kubectl -n purelb-system delete pod -l component=lbnodeagent --field-selector spec.nodeName=node-3
```

To see which LBNodeAgent each node uses:

```sh
kubectl purelb election -o json | jq -r '.nodes[] | "\(.name)\t\(.config.agent)"'
```

**Precedence** when multiple resources match a node: a resource with a specific selector beats a catch-all (`nodeSelector` absent **or** empty `{}` — both match all nodes); remaining ties are broken by namespace/name sort order, first wins. Ignored matches are logged and receive a Warning Event, visible in `kubectl describe lbnodeagent`.

**Label evaluation** follows the Kubernetes scheduling convention: labels are read when configuration is delivered, not watched continuously. A label-only change takes effect on the next LBNodeAgent/ServiceGroup change, on the periodic re-sync (within about 10 minutes), or on agent restart. If no resource matches a node, that node announces nothing and advertises no subnets (`selector_state{state="deselected"}`).

> [!NOTE]
> With the `NodeRestriction` admission plugin, kubelets can still set most labels on their own Node object. For selector keys that must not be node-settable, use the `node-restriction.kubernetes.io/` prefix.

**Upgrade and rollback ordering** matters once scoped resources exist:

- Upgrade the CRD and **all** agents before creating any resource that uses `nodeSelector`. Older CRDs silently prune the field (turning a scoped resource into a second catch-all), and older agent binaries ignore it and adopt the first Local resource in arbitrary order — a one-node override could be applied cluster-wide.
- Delete scoped resources **before** rolling the agent binary back, for the same reason.

## GARP Configuration

Gratuitous ARP (GARP) notifies network equipment (switches, routers) that an IP-to-MAC binding has changed. This enables faster failover when a local address moves between nodes. For IPv6 addresses the same configuration sends **unsolicited Neighbor Advertisements** — the NDP counterpart of GARP — with identical delay/count/interval/verify semantics; without them a moved IPv6 VIP converges only via neighbor-cache timeouts (typically 5–30 seconds).

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: default
  namespace: purelb-system
spec:
  local:
    localInterface: default
    garpConfig:
      enabled: true
      initialDelay: 100ms
      count: 3
      interval: 500ms
      verifyBeforeSend: true
```

Field | Type | Default | Description
------|------|---------|------------
`enabled` | bool | `true` | Send GARP packets when addresses are added
`initialDelay` | duration | `100ms` | Wait time before first GARP (allows address to be fully configured)
`count` | int (1-10) | `3` | Number of GARP packets to send
`interval` | duration | `500ms` | Time between GARP packets
`verifyBeforeSend` | bool | `true` | Verify the node still owns the address before each GARP

> [!NOTE]
> GARP is recommended for EVPN/VXLAN environments and any L2 network with ARP suppression. In most environments the defaults work well.

## Address Lifetime

LoadBalancer VIP addresses can conflict with CNI plugins (Flannel), DHCP clients, and other systems that inspect address flags to find a node's primary IP. PureLB solves this by giving local addresses a non-permanent lifetime, which clears the `IFA_F_PERMANENT` kernel flag and prevents these systems from selecting VIPs as node addresses.

The `addressConfig` section controls this behavior per interface type.

```yaml
spec:
  local:
    localInterface: default
    addressConfig:
      localInterface:
        validLifetime: 300
        noPrefixRoute: true
      dummyInterface:
        validLifetime: 0
        noPrefixRoute: false
```

### Local Interface Defaults

Field | Default | Description
------|---------|------------
`validLifetime` | `300` | Address validity in seconds. Non-zero values prevent the `IFA_F_PERMANENT` flag.
`preferredLifetime` | Same as `validLifetime` | Preferred lifetime in seconds. Must be <= `validLifetime`.
`noPrefixRoute` | `true` | Prevent kernel from creating a prefix route for the address.

### Dummy Interface Defaults

Field | Default | Description
------|---------|------------
`validLifetime` | `0` (permanent) | Addresses on kube-lb0 are permanent by default.
`preferredLifetime` | `0` (permanent) | Same as `validLifetime`.
`noPrefixRoute` | `false` | Allow kernel to create prefix routes (used for BGP redistribution).

### Why This Matters: Flannel, DHCP, and Address Selection

Many systems inspect the `IFA_F_PERMANENT` flag to identify a node's primary address:

- **Flannel** uses it to find the node IP for VXLAN tunnels. If a VIP has `IFA_F_PERMANENT`, Flannel may select it as the node address, breaking the overlay network.
- **DHCP clients** may avoid renewing an address if they see another permanent address on the interface, leading to lease expiry.
- **Cloud-init and node registration** tools may report the wrong IP to the Kubernetes API server.

PureLB's default of `validLifetime: 300` for local interfaces prevents these issues. The address is auto-renewed well before expiry, so it remains on the interface indefinitely, but without the permanent flag that confuses other software.

## Multi-NIC Nodes: Reply Routing

A local VIP can be announced on a NIC that doesn't hold the node's default route, such as a second NIC on another subnet. Left alone, that VIP's traffic is routed asymmetrically: replies to clients outside the VIP's subnet leave by the default route's NIC. With strict reverse-path filtering (`rp_filter=1`, the RHEL-family default) on the node or on the client's router, those connections fail.

The node agent steers this traffic back through the VIP's own NIC, in IPv4 and IPv6. For each NIC that holds a local VIP and isn't the default route's:

- It marks the VIPs' connections, in both directions, in the nftables tables `ip purelb_lb` and `ip6 purelb_lb`.
- Three routing rules route the marked traffic, at preferences 69, 70 and 71:
  - local addresses first;
  - then any specific route in the main table (pods, Services, other nodes, connected subnets);
  - then the NIC's own default route, copied into table `8000`+n.
- It turns on IPv4 `src_valid_mark` on the NIC, so a strict `rp_filter` checks the client's packets with the mark and accepts them there. An IPv6 reverse-path filter that matches on the mark, as firewalld's does, accepts them the same way.

The `AnnouncingLocal` event on the Service says where the replies go: `Node node-3 announcing 192.0.2.10 on interface eth2, replies via 192.0.2.1 dev eth2`.

**The main table needs a default route out of each VIP's NIC**, at any metric. Without one, the VIP's replies aren't steered: the `AnnouncingLocal` event is a Warning, and [`purelb_lbnodeagent_reply_unsteered`]({{< relref "/docs/reference/metrics#lbnodeagent-local-pool-metrics" >}}) counts the VIP with `reason="no_gateway"`. DHCP with a higher route metric gives the NIC one. In this netplan example, the second NIC `eth2` is on `192.0.2.0/24`; its default route is demoted so `eth1` stays primary:

```yaml
network:
  version: 2
  ethernets:
    eth2:
      dhcp4: true
      dhcp4-overrides: {route-metric: 200, use-dns: false}
```

Source-based policy rules (`from <subnet> table N`) don't route a VIP's replies: the main table routes them while their source is still the pod's address, before conntrack restores the VIP. Those rules only route what the node sends from its own address on the NIC. The VIPs don't need them, and they don't get in the way: the steering rules come first.

The mark is one byte of the packet mark, values `0xc1` to `0xfd`. With [egress](#egress) on, steering uses egress's byte, whose values never overlap. Otherwise it uses the LBNodeAgent's `egress.markField` if set, else the first byte no other nftables or iptables rule uses. If another program's rules use that byte, the VIPs aren't steered: the gauge counts them with `reason="mark_conflict"`, and the agent's log names the rules.

Steering covers kube-proxy in iptables and nftables mode. kube-proxy in IPVS mode hasn't been tested. It doesn't cover:

- eBPF service dataplanes (Cilium's kube-proxy replacement, Calico eBPF, Antrea `proxyAll`), which translate Service traffic outside nftables and conntrack;
- a NodePort or hostPort on the node's own address;
- a VIP on the default route's NIC whose client is on another NIC's subnet;
- a client the main table has a specific route to through another NIC: that route wins, by design.

## Address Guard

`addressGuard` lets only Service ports reach the LoadBalancer addresses on the nodes an LBNodeAgent selects, so host services such as sshd and the kubelet are not exposed on them. It is off unless configured. See [Address Guard]({{< relref "/docs/configuration/address-guard" >}}).

## Egress

`spec.egress` turns [egress]({{< relref "/docs/concepts/egress" >}}) on for the nodes an LBNodeAgent selects, and sets how those nodes run it. Egress must also be [installed]({{< relref "/docs/getting-started/install#what-each-install-includes" >}}), and the nodes must meet its [prerequisites]({{< relref "/docs/getting-started/prerequisites" >}}).

### Turning It On

Set `spec.egress.enabled` on the LBNodeAgent:

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: default
  namespace: purelb-system
spec:
  local:
    localInterface: default
  egress:
    enabled: true
```

or patch the one you have:

```sh
kubectl -n purelb-system patch lbnodeagent default --type merge -p '{"spec":{"egress":{"enabled":true}}}'
```

Each node applies it without a restart. Check that every node can run egress:

```sh
kubectl get egressnodestates
kubectl purelb validate --live
```

```
NAME     STAGE       READY   SLOTS   AGE
node-1   Unprobed    True    0       5m
node-2   Netfilter   True    3       5m
```

`READY` is the node's `DatapathReady` condition. `STAGE` is how the node translates its pods' traffic, which it learns from a probe when the first selected pod starts there:

Stage | Meaning
------|--------
`Unprobed` | No selected pod has started on the node since its agent started. Normal on a node without egress pods.
`Netfilter` | The pods' traffic reaches the host's netfilter, which translates it.
`EBPF` | The CNI sends pod traffic past netfilter, so PureLB translates it in eBPF on the NIC.

Nodes of one cluster can differ, when the CNI's configuration differs between them (see [Egress and Your CNI]({{< relref "/docs/configuration/egress-cnis" >}})).

To enable egress on only some nodes, add an LBNodeAgent that selects them and carries only `egress`. A node takes its `local` settings and its `egress` settings each from the first matching LBNodeAgent that has them, so these nodes keep the catch-all's `local` block:

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: egress-nodes
  namespace: purelb-system
spec:
  nodeSelector:
    matchLabels:
      egress: "true"
  egress:
    enabled: true
```

See [Node Selection](#node-selection-nodeselector) for labelling nodes and for precedence.

### Node Settings

All are optional; the defaults suit most clusters.

Field | Default | What it does
------|---------|-------------
`enabled` | `false` | Turns egress on. `false` leaves the node exactly as without egress.
`tunnelPort` | `6082` | The UDP port of the Geneve tunnel between nodes. It must differ from the CNI's own Geneve port.
`tunnelEncapsulation` | `Auto` | `L3` or `L2` tunnelling. `Auto` uses L3 where the kernel supports it, else L2. Every node must agree.
`podNetworks` | none | Pod ranges PureLB can't discover. It reads each Node's `podCIDRs` and the node's routes; add any others here. Traffic to cluster networks never uses egress.
`excludedNetworks` | none | Destinations egress always leaves alone, on top of the cluster's own networks.
`reservedClusterSlots` | `0` | Slots kept for ClusterEgress policies. A node has 127 slots, one for each policy address with pods on the node.
`markField` | unset | The byte of the packet and conntrack marks egress uses. Unset, each node starts at `0x000000ff` and moves to a free byte if its other rules use that one. Set, it never moves, and a node whose rules use it reports `MarkConflict`.
`flowLog` | `false` | Logs each flow's start and end at Info (`op=egressFlow`), on netfilter-stage nodes. See [Flow Log](#flow-log).
`snapshotMaxAge` | `1h` | How long the CNI plugin trusts the agent's last snapshot while the agent is down, from `1m` to `720h`. Past it, new pods start without egress, so a node whose agent is gone for good still starts pods.

### Flow Log

`spec.egress.flowLog: true` on the LBNodeAgent logs each flow's start and end at Info (`op=egressFlow`). Byte and packet counts need `net.netfilter.nf_conntrack_acct=1`, and durations `nf_conntrack_timestamp=1`; the agent doesn't change either. With `nf_conntrack_events=2`, a flow created before the log started has no end event.

### Turning It Off

On Cilium, first take the plugin out of Cilium's configuration ([Cilium]({{< relref "/docs/configuration/egress-cnis#cilium" >}})). Then set `spec.egress.enabled: false` on the LBNodeAgent. Each node removes the CNI chain entry, the plugin, its programs and pins, nft table, rules and tunnel, resetting egress's flows. The chart's pre-delete hook does this at uninstall, and waits for every node.

If a node can't finish, for instance because its agent is gone:

- `kubectl purelb egress cleanup --node <node>` removes egress from it, running a privileged pod there.
- `kubectl purelb egress release-finalizers <namespace/name>` frees a policy stuck deleting without the allocator. It skips quarantine and any external IPAM's release.

A forgotten uninstall doesn't brick a node: once the snapshot is older than `snapshotMaxAge` (1 h by default) and no agent answers, the plugin lets pods start.

Downgrading is refused by the chart while a node reports programmed egress. A manifest install, or a downgrade to 0.16.x, can't refuse: disable egress first.

## Election Tuning

Election timing is controlled via Helm's `leaseConfig`. See [Election Configuration]({{< relref "/docs/concepts/election#configuration" >}}) for the variables and defaults.

## Complete Example

```yaml
apiVersion: purelb.io/v2
kind: LBNodeAgent
metadata:
  name: default
  namespace: purelb-system
spec:
  local:
    localInterface: default
    dummyInterface: kube-lb0
    interfaces:
    - eth1
    garpConfig:
      enabled: true
      initialDelay: 100ms
      count: 3
      interval: 500ms
      verifyBeforeSend: true
    addressConfig:
      localInterface:
        validLifetime: 300
        noPrefixRoute: true
      dummyInterface:
        validLifetime: 0
        noPrefixRoute: false
```

## Known Limitations

- **DHCPv6-managed NICs**: DHCPv6 (IA_NA) assigns `/128` addresses, so subnet detection yields a subnet containing only the node itself — the NIC can never become an election candidate for pool addresses. Use SLAAC or a static address with the real prefix length; the agent logs at debug level when a v6 address collapses to `/128`.
- **`validLifetime: 0` is unsupported for local announcements**: it makes IPv6 VIPs permanent, defeating the deprecated-address marking that both CNI plugins (Flannel) and the election's self-interference filtering rely on.
- **Primary-address loss**: if a NIC loses its real (e.g. DHCP) address while a VIP remains, Linux `promote_secondaries` promotes the VIP and the node can keep advertising that subnet from its own VIP until the VIP's lifetime expires. This window is narrow (address loss without link loss) and bounded by the address lifetime (default 300s).
- **Startup transient**: for the first seconds after an agent starts, before configuration arrives, the node advertises its default-interface subnets. A node that is deliberately deselected by every `nodeSelector` may therefore briefly win an election it won't serve; this self-corrects at the first configuration delivery.

## Complete Field Reference

See the [CRD Reference]({{< relref "/docs/reference/crd-reference#lbnodeagent" >}}) for the complete field-by-field specification.
