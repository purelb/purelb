# Egress — release material (raw notes)

Scratch list of what the egress work (`feat/egress`) changes, for the release
notes and docs of the release that ships it. Not user-facing prose.

## Requirements

- **Kubernetes 1.31 or newer, for every install.** The CRDs validate addresses
  and networks with the CEL IP and CIDR functions (`isIP`, `isCIDR`, `ip()`).
  The API server rejects them before 1.31: measured on 1.29 and 1.30, which
  refuse the CRDs, and 1.31 to 1.33, which accept them. This includes the core
  LBNodeAgent CRD (`spec.egress.excludedNetworks`, `podNetworks`), so it
  applies to load-balancer-only installs too. Stated in the prerequisites page
  and the chart's `kubeVersion`.
- **kube-apiserver memory with egress in use.** The API server's watch cache
  keeps at least 75 s of events per resource as decoded objects, and egress
  writes EgressNodeState and EgressEndpoints often. Measured on kwok at 500
  nodes, 500 addresses and a 5,000-pod rollout at 50/s: about +4.6 GiB at the
  rollout's peak (5.4 GiB against 0.9 GiB) and +1.1 GiB in steady state, with
  no throttling or late Lease renewals. It scales with how fast pods start
  and stop on nodes. Size the control plane for it; disabling the watch cache
  for these resources is not recommended (it moves the reads to etcd).
  Evidence: `hack/egress-kwok/RESULTS.md`.
- **Calico: IPv6 node-address autodetection must skip PureLB's addresses**
  (load balancing too, not only egress). Calico's `interface`/`firstFound`
  methods adopt PureLB's deprecated local-pool IPv6 addresses as the node's
  own; when one moves, two nodes claim it and Calico eBPF's Felix restarted
  for about a minute in testing, wiring no new pod. Use `canReach` (the
  kernel's source toward the gateway, never deprecated) or `cidrs`. Stated in
  the prerequisites page; `kubectl purelb validate` fails when a node's
  Calico address is a PureLB address (pool, Service or egress address).

## Load-balancer-visible changes

- **A FlowSchema in every install method.** `purelb-lbnodeagent-leases` puts the
  node agents' Lease `get`/`create`/`update`/`delete` in the built-in
  `leader-election` priority level (before: `workload-low` via the
  `service-accounts` schema), so a busy API server can't delay renewals behind
  other workloads. Verified against a real API server: the agent service
  account's Lease requests dispatch under this schema at `leader-election`.
  Uses `flowcontrol.apiserver.k8s.io/v1` (Kubernetes 1.29+; the 1.31 minimum
  covers it).

- **Helm: the lbnodeagent container's root filesystem is read-only**, as it
  has long been in the kustomize manifests (`lbnodeagent.containerSecurityContext.readOnlyRootFilesystem`
  was `false` in the chart only). A values override that set it explicitly is
  unaffected.

- **CRDs carry their release, and a stale CRD is reported.** Packaging stamps
  every PureLB CRD with `purelb.io/crd-version: <release>`.
  - The allocator and agents compare it with their own release at startup and
    every 10 minutes: `purelb_crd_stale{crd}`, an info log and a Warning event
    when a CRD turns stale. They keep running. New RBAC: `get` on
    `customresourcedefinitions`, limited by `resourceNames` to PureLB's seven.
  - Helm: `helm install`/`upgrade` fails before changing anything when an
    installed PureLB CRD is from another release (Helm never upgrades
    `crds/`). `skipCRDVersionCheck=true` skips it.
  - Helm users always apply `install-crds-<ver>.yaml` (the chart installs every
    CRD); the Helm docs no longer point `gobgp.enabled=false` users at the
    nobgp CRDs, which would leave the egress CRDs stale.
  - CRDs applied by an earlier release have no stamp, so the first upgrade to
    this release reports them stale until its CRDs are applied, which the
    upgrade procedure already requires.

- **Release images are signed and carry build provenance.** The release job
  signs the allocator and lbnodeagent images keyless with cosign (GitHub OIDC,
  recorded in Rekor) and pushes GitHub build-provenance attestations. Verify:
  `cosign verify --certificate-identity-regexp 'https://github.com/purelb/purelb/'
  --certificate-oidc-issuer https://token.actions.githubusercontent.com <image>`
  or `gh attestation verify oci://<image> -R purelb/purelb`. **First run is the
  first release tag after this merges** (the job runs only on tags).
- **Base images pinned by digest** (`.ko.yaml`): distroless static `nonroot`
  and `latest` multi-arch indexes; the comment there gives the refresh command.

- **The node agent follows a renumbered node.** When a node's address
  changed (DHCP renumbering):
  - its API connections, from the old address, stayed up dead until
    client-go's health check gave up (about 40 s, measured), longer than the
    10 s Lease, so other nodes took over its local addresses while it still
    held them, and the router's ARP/NDP entries were left on the taker after
    the Lease came back (traffic to those addresses dropped until they
    expired);
  - its metrics and health listener, bound to the node's address
    (`PURELB_HOST`, the pod's `status.hostIP`), stayed on the old one, every
    probe failed and kubelet killed the agent only after the startup probe's
    300 s (a kubelet restart re-runs it).

  The agent now checks every 2 s that the node still has the address (a
  local read, not the API). Once it hasn't, it closes all its API
  connections at once (they reconnect from the new address and the Lease
  is renewed in time), and when the Node shows the new InternalIP of that
  family it moves the listener there (one Node read, only then; no new
  RBAC); both logged at Info. A listener that fails to bind is retried every
  2 s; it used to stay down.

## New API

- Kinds: `Egress`, `ClusterEgress` (cluster-scoped), `EgressEndpoints`,
  `EgressMembers`, `EgressNodeState` (cluster-scoped).
- Lease annotation `purelb.io/egress-ready: "true"`: an egress node sets it
  on its own Lease once its routed egress addresses are placed; pod nodes
  steer routed egress only to advertisers carrying it. Never set with egress
  off, and the LB election doesn't read it.
- `ServiceGroup.spec.egress` and `LBNodeAgent.spec.egress`. Absent, egress is
  refused / disabled.

## Metrics, alerts and tooling

- **Node agent metrics:** `purelb_egress_datapath_packets_total{reason,action,family}`,
  `purelb_egress_hardening_drops_total{chain,family}`,
  `purelb_egress_packets_total{ip,direction,role}`, `purelb_egress_bytes_total`
  (same labels; `ip` is left out for Redacted groups),
  `purelb_egress_tunnel_peers_down`, `purelb_egress_orphan_pins`,
  `purelb_egress_conntrack_insert_failed_total` (netfilter stage; the kernel's
  node-wide count, no labels; alert `PurelbEgressConntrackInsertFailed`).
- **Allocator metrics:** `purelb_egress_node_conditions_false{condition,reason}`,
  `purelb_egress_node_address_faults{reason}`,
  `purelb_egress_policy_conditions_false{condition,reason}`. None names a node.
- **Label change:** `purelb_egress_forward_blocked` uses lowercase `family`
  values (`ipv4`, `ipv6`), like every other egress metric.
- **New condition reason:** `Announced=False NoAnnouncer` when an address has no
  live announcer.
- **16 `PurelbEgress*` alerts** in `monitoring/prometheusrules-egress.yaml` and
  the chart (`egressAlerts`), with a runbook per alert in the monitoring page.
- **`kubectl purelb egress trace|dump|cleanup|release-finalizers`**, egress
  lines in `status`, `inspect` and `guard`, and egress checks in `validate`
  (`--live` adds the per-node ones). `lbnodeagent diag` and `egress-cleanup`
  are new subcommands of the agent binary.

## Install methods

Egress ships like k8gobgp: a kustomize component (`deployments/components/egress`)
and a Helm value, `egress.enabled` (default false: a default Helm install
carries nothing of egress). Once installed it is idle until an LBNodeAgent
sets `spec.egress.enabled`.

| Install | Manifest | CRDs only |
| --- | --- | --- |
| Everything: PureLB + k8gobgp + egress (default) | `install-<ver>.yaml` | `install-crds-<ver>.yaml` |
| PureLB + k8gobgp | `install-noegress-<ver>.yaml` (new) | `install-crds-noegress-<ver>.yaml` (new) |
| PureLB only | `install-nobgp-<ver>.yaml` | `install-crds-nobgp-<ver>.yaml` |

- **`install-<ver>.yaml` now includes egress.** Users who want today's
  PureLB + k8gobgp install without egress switch to `install-noegress-<ver>.yaml`.
- **`install-nobgp-<ver>.yaml` now also means "without egress".**
- Helm always installs the egress CRDs (Helm can't template `crds/`);
  `egress.enabled` (default false) adds the egress RBAC, the agent's egress
  hostPaths and `purelb-cni`.
