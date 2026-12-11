# Tier 2 egress test clusters

Four small kubeadm clusters, one per CNI family, used to validate the egress
datapath on CNIs other than flannel. They are built on
Proxmox VMs that you create; these playbooks do everything after that.

| Cluster (pool and context) | CNI | kube-proxy |
|---|---|---|
| `t2-calico` | Calico, iptables dataplane (switchable to nftables) | nftables |
| `t2-calico-ebpf` | Calico, eBPF dataplane | none (Calico replaces it) |
| `t2-cilium` | Cilium, legacy host routing (switchable to eBPF host routing and netkit) | iptables |
| `t2-misc` | Canal by default; kube-router or Antrea with `-e misc_cni=...` | iptables |

All clusters run Kubernetes 1.35.9, dual-stack, with 3 schedulable nodes
(the control plane is not tainted). Versions and per-cluster address ranges
are in `group_vars/`.

## Prerequisites

1. **VMs.** Three VMs per cluster, in Proxmox pools named exactly as above,
   on one bridge with a router that is their gateway and BGP peer. Debian 13
   with kernel 6.6 or newer, the QEMU guest agent installed and enabled
   (`agent: 1`), SSH for your user (or `ANSIBLE_REMOTE_USER`) with
   passwordless sudo. Addresses come from DHCP.
2. **Proxmox API token.** An API token that can only see the test-cluster
   pools; its role needs `VM.Audit VM.PowerMgmt VM.GuestAgent.Audit
   Pool.Audit` (plus `VM.Snapshot VM.Snapshot.Rollback` on the t2 pools if
   you want rollbacks).
   Put the credentials in `~/.config/purelb-tier2/proxmox.env` (mode 0600):

   ```
   PM_API_URL=https://<proxmox-host>:8006/api2/json
   PM_API_TOKEN_ID=<user>@pve!<token-name>
   PM_API_TOKEN_SECRET=<secret>
   PM_CA_CERT=/home/<you>/.config/purelb-tier2/pve-ca.pem
   # optional, comma-separated: pools the inventory refuses even if named,
   # and extra pools power.sh may start and stop
   TIER2_REFUSED_POOLS=<pool of a cluster these playbooks must never touch>
   TIER2_EXTRA_POOLS=
   ```

   and copy `/etc/pve/pve-root-ca.pem` from the Proxmox host to `PM_CA_CERT`.
3. **Your network's addresses.** `group_vars/` holds documentation addresses
   (192.0.2.0/24, 2001:db8::/32). Put the router's addresses in a vars file
   outside the repo and pass it on every run:

   ```yaml
   # ~/.config/purelb-tier2/vars.yml
   frr_v4: "<router IPv4>"
   frr_v6: "<router IPv6>"   # Calico's IPv6 canReach target
   ```

   The `local_pool_*`/`routed_pool_*` values are not read by the playbook;
   they record the PureLB ranges each cluster's tests use. Pick free
   addresses on the node subnet for the local pools.
4. **Workstation tools.** `ansible` (core 2.19+, with `community.general`),
   `helm`, `kubectl`.

## Use

```bash
cd hack/tier2
./power.sh start t2-calico t2-calico-ebpf t2-cilium t2-misc
ansible-inventory --graph            # hosts come from the guest agent
ansible-playbook site.yml -e @~/.config/purelb-tier2/vars.yml   # all clusters; or --limit t2_calico
export KUBECONFIG=~/.kube/tier2/t2-calico.yaml
kubectl get nodes -o wide
./power.sh shutdown t2-calico        # ACPI shutdown when idle
```

To switch `t2-misc` to another CNI, reset it and re-run. The same reset
rebuilds any cluster (change the group):

```bash
ansible t2_misc -b -m command -a 'kubeadm reset -f'
ansible t2_misc -b -m shell -a 'umount /run/calico/cgroup /run/cilium/cgroupv2 2>/dev/null; true'   # Calico, Canal and Cilium leave cgroup2 mounts there
ansible t2_misc -b -m shell -a 'rm -rf /etc/cni/net.d/* /root/purelb-tier2 /var/lib/cni /var/lib/calico /var/run/calico /var/run/cilium /var/lib/kube-router && { ! command -v nft >/dev/null || nft flush ruleset; }'   # the Cilium nodes have no nft
ansible t2_misc -b -m reboot    # clears the old CNI's tunnel devices, routes and veths
ansible-playbook site.yml -e @~/.config/purelb-tier2/vars.yml --limit t2_misc -e misc_cni=antrea   # or kube-router, canal
```

Build options for direct routing with pod addresses outside the Node
podCIDRs. Build in the mode you want instead of switching a running cluster:
turning on Calico BGP through the `Installation` deadlocks the rollout (the
first BIRD node fails its startup probe until its peers run BIRD), and Cilium
does not support changing IPAM mode in place.

```bash
ansible-playbook site.yml -e @~/.config/purelb-tier2/vars.yml --limit t2_calico -e calico_bgp=Enabled -e calico_encap=None   # BIRD mesh on 179; no k8gobgp here
ansible-playbook site.yml -e @~/.config/purelb-tier2/vars.yml --limit t2_cilium -e cilium_routing=native -e cilium_ipam=cluster-pool
```

To build Cilium in netkit mode (eBPF host routing, netkit pod devices,
Cilium's kube-proxy replacement), build without kube-proxy:

```bash
ansible-playbook site.yml -e @~/.config/purelb-tier2/vars.yml --limit t2_cilium -e cilium_profile=netkit -e kube_proxy_mode=none
```

The reboot matters: Canal leaves `flannel.1`/`flannel-v6.1` with routes to the
other nodes' pod subnets, which conflict with the next CNI's routes for the
same pod CIDR.

## What it guarantees

- **Only the four t2 pools are ever touched.** The dynamic inventory
  (`inventory/proxmox.py`) refuses the pools in `TIER2_REFUSED_POOLS`, and
  `power.sh` accepts the four t2 pools plus `TIER2_EXTRA_POOLS`.
- **Hostnames come from the pool and the VM's rank by VMID** (`t2-calico-1`,
  `-2`, `-3`), so a misnamed VM cannot produce duplicate node names.
- **Calico's and Canal's BGP stays off, and kube-router's BGP moves to port
  1790,** so k8gobgp keeps port 179 on every node.
- **Kubeconfigs go to `~/.kube/tier2/<cluster>.yaml`,** with the context
  named after the cluster. Your main kubeconfig is not modified.

## Networking facts these clusters rely on

- The router at `frr_v4`/`frr_v6` is the gateway (AS `frr_asn`, 64514) and
  accepts the nodes as AS `node_asn` (64515). These playbooks do not change
  the router.
- For the IPv4 strict-uRPF and reply-spreading tests, the router runs strict
  `rp_filter` on its node-facing interfaces and hashes ECMP on L4 ports
  (`net.ipv4`/`net.ipv6.fib_multipath_hash_policy=1`). Linux has no IPv6 `rp_filter`.
- Calico's IPv6 node address is autodetected with `canReach` toward
  `frr_v6`. `interface` and `firstFound` adopt PureLB's deprecated
  local-pool IPv6 addresses as the node's own (see the prerequisites page,
  "Calico Node Addresses").
- PureLB pool ranges per cluster are in `group_vars/`; keep them out of the
  DHCP range and any other cluster's ranges.
