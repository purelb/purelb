# Egress performance gate

This file records the egress performance gate: each budget, what it measures,
the last measured value on every kernel, and how to run it again. The gate is
item 4 of the egress definition of done. Its budgets come from the feasibility
prototype. Where a budget was raised later, or a result over budget was
accepted, the section [Budget changes and accepted results](#budget-changes-and-accepted-results)
says so.

## How the gate is run

| Part | Command | Where |
| --- | --- | --- |
| Per-packet BPF costs, netns throughput ratios, NAT fill, conntrack, map memory, restart convergence | `hack/bpf-vm/stage-perf.sh gate` | One VM per kernel, run one at a time (2 vCPU) |
| The same per-packet costs on each kind of host core | `GATE_CPUSETS="<cpus> <cpus>" hack/bpf-vm/stage-perf.sh cpu` | One VM per kernel, pinned to each CPU set in turn |
| Slab soak (10 minutes on each of three paths) | `hack/bpf-vm/stage-perf.sh soak` | One VM per kernel, run in parallel |
| API load at 500 nodes | `hack/egress-kwok/run.sh` | kwok (see `hack/egress-kwok/README.md`) |
| CNI ADD, relay fraction, restart convergence, agent memory | `tests/test_egress.py` (in `test/e2e/py`) | A real cluster |

### What a VM run needs

- **Memory.** The gate gives each VM 4 GiB (`BPF_VM_MEM`). The
  restart-convergence test's 4,096 pod namespaces need it.
- **Timeouts.** The script gives each VM 3600 s (`BPF_VM_TIMEOUT`). On a host
  shared with other work the soak's three paths can overrun that; 7200 s was
  enough.
- **Scaling against the address guard.** The script measures the address
  guard's own tcx cost in the same VM first. It scales every absolute BPF
  budget by that cost divided by the reference: 17 ns for IPv4, 23 ns for
  IPv6.
  - On a slower host the budgets grow with the host.
  - On a nested VM the guard's cost moves between boots by up to 2x. Absolute
    budgets can't be judged there, and the throughput ratios scatter as well.
    Run the gate on a VM that is not nested.

### Ratio budgets

The netns parts compare two configurations inside one test, for example the
egress path against plain routing. Their budgets are ratios, and the Go tests
assert them themselves.

## Results

Kernels:
- 6.6.159 mainline. It has the CVE-2025-40183 fix, which egress requires.
- Ubuntu 6.8.
- Debian 6.12.111.
- Ubuntu 6.17.
- Debian 6.18.12.

The guard measured exactly 17 / 23 ns on every kernel, so none of these
budgets needed scaling.

### Per-packet BPF cost (ns, agent capabilities, no CAP_PERFMON)

| Path | Budget | 6.6 | 6.8 | 6.12 | 6.17 | 6.18 |
| --- | --- | --- | --- | --- | --- | --- |
| `pl_announce` miss, IPv4 | 44.2 (2.6× guard) | 15 | 15 | 15 | 15 | 15 |
| `pl_announce` miss, IPv6 | 46 (2.0× guard) | 17 | 17 | 17 | 16 | 17 |
| to tunnel, IPv4 / IPv6 | 85 | 69 / 70 | 69 / 70 | 71 / 72 | 73 / 73 | 72 / 73 |
| owner local, IPv4 / IPv6 | 60 | 51 / 52 | 52 / 52 | 49 / 50 | 50 / 50 | 50 / 50 |
| first fragment, IPv4 / IPv6 | 175 | 133 / 154 | 133 / 153 | 129 / 151 | 123 / 142 | 124 / 146 |
| `pl_pod_tag` unmanaged / unselected / selected | 25.5 (1.5× guard) | 7 / 14 / 14 | 7 / 14 / 14 | 6 / 14 / 14 | 7 / 14 / 14 | 6 / 13 / 13 |
| eBPF stage, new flow | 600 | 424 | 370 | 393 | 346 | 387 |
| eBPF stage, 64-byte packet over plain forwarding, IPv4 / IPv6 | +550 | 260 / 290 | 287 / 335 | 278 / 302 | 166 / 300 | 261 / 266 |

The cost of one eBPF-stage new-flow reading varies by about 100 ns. Repeated
runs give these medians:

| Kernel | Median of 20 runs, measured twice |
| --- | --- |
| 6.6 | 387 / 407 ns |
| 6.8 | 370 / 406 ns |
| 6.12 | 340 / 337 ns |

The gap is helper inlining. 6.12 inlines the per-CPU map lookups in
`pl_pod_out`, while 6.6 and 6.8 call them as helpers. The objects and their
Spectre barriers are the same on every kernel.

#### Full maps and working sets

These are reported and have no budget. Every map is full, and the working set
is the number of distinct packets cycled through.

| Path | One packet | 4,000 distinct (16,000 for the stage) |
| --- | --- | --- |
| miss, IPv4 / IPv6 | 19-23 / 19-22 | 33-36 / 35-39 |
| to tunnel, IPv4 / IPv6 | 82-88 / 82-86 | 211-247 / 168-198 |
| owner local, IPv4 / IPv6 | 56-65 / 59-62 | 157-192 / 117-130 |
| eBPF stage established, IPv4 / IPv6 | 109-128 / 106-123 | 158-181 / 153-166 |

Values are ranges over the five kernels. A large working set costs cache
misses on the map lookups. That is what a node holding many addresses sees
under a spread of flows.

#### Processor

The `cpu` part ran the per-packet tests on a hybrid processor. It used two of
its performance cores, then two of its efficiency cores.

- **Guard.** It measured 17 / 23 ns on the performance cores and 31-34 /
  44-46 ns on the efficiency cores.
- **Egress paths.** Every one slowed by about the same factor, 1.7-2.1x. The
  stage under load slowed by 2.1-2.8x.
- **Effect on the gate.** Guard-scaled budgets give the same verdict on both
  kinds of core.
- **Why the cores differ.** The clock difference accounts for 1.28x. Core
  design accounts for the rest.

### Throughput ratios (TCP, against plain routing over the same four netns nodes)

| Path | Budget: rate ≥, CPU/Gbit ≤ | 6.6 | 6.8 | 6.12 | 6.17 | 6.18 |
| --- | --- | --- | --- | --- | --- | --- |
| Direct (netfilter stage) rate | 0.75 | 0.79-0.80 | 0.73-0.79 | 0.74-0.81 | 0.76-0.80 | 0.72-0.81 |
| Direct CPU/Gbit | 1.35 | 1.23-1.26 | 1.33-1.40 | 1.27-1.36 | 1.17-1.30 | 1.23-1.48 |
| Tunnel (netfilter stage) rate | 0.55 | 0.57-0.66 | 0.56-0.60 | 0.545-0.60 | 0.52-0.64 | 0.52-0.59 |
| Tunnel CPU/Gbit | 1.8 | 1.59-1.79 | 1.59-1.87 | 1.62-1.84 | 1.43-1.91 | 1.67-2.07 |
| Tunnel (eBPF stage) rate | 0.55 | 0.72-0.92 | 0.66-0.94 | 0.71-0.91 | 0.66-0.87 | 0.67-0.88 |
| Tunnel (eBPF stage) CPU/Gbit | 1.8 | 1.11-1.34 | 1.04-1.38 | 1.12-1.38 | 1.16-1.41 | 1.12-1.40 |
| eBPF stage direct rate | 0.75 | 0.90-1.07 | 0.83-1.06 | 0.85-1.15 | 0.84-1.01 | 0.86-0.96 |
| eBPF stage direct CPU/Gbit | 1.35 | 0.99-1.11 | 0.96-1.13 | 0.91-1.06 | 1.01-1.28 | 1.06-1.11 |

Each range covers both directions and both inner families. The tunnel rows
also cover L2 and L3 mode over IPv4 and IPv6 underlays.

### Established flows through nft, against a CNI's masquerade

| Measure | Budget | 6.6 | 6.8 | 6.12 | 6.17 | 6.18 |
| --- | --- | --- | --- | --- | --- | --- |
| 64-byte UDP rate, IPv4 and IPv6 | ≥ 0.70 | 0.60-0.61 | 0.67-0.69 | 0.61 | 0.61-0.63 | 0.61-0.62 |
| TCP rate, both directions and families | ≥ 0.80 | 0.82-0.86 | 0.84-0.86 | 0.795-0.85 | 0.82-0.88 | 0.791-0.81 |

### NAT capacity, conntrack, maps, restart

| Measure | Budget | 6.6 | 6.8 | 6.12 | 6.17 | 6.18 |
| --- | --- | --- | --- | --- | --- | --- |
| nft stage: first failed new flow, as a fraction of a 4,096-port slice | ≥ 0.85 | 0.92-0.96 | 0.89-0.95 | 0.91 | 0.91 | 0.90-0.94 |
| nft stage: refused flows counted by `purelb_egress_conntrack_insert_failed_total` | all | 4,096 | 4,096 | 4,096 | 4,096 | 4,096 |
| nft stage: new-flow rate against a CNI's SNAT | ≥ 0.5 | 0.70-0.73 | 1.10-1.15 | 0.63-0.78 | 0.66-1.13 | 0.76-1.18 |
| eBPF stage: first failed new flow, as a fraction of the slice | ≥ 0.85 | 0.93-0.95 | 0.93-0.94 | 0.89-0.94 | 0.92-0.94 | 0.94 |
| Conntrack slab per egress flow | ≤ 300 B | 257 | 257 | 257 | 256 | 256 |
| Mark-filtered conntrack dump per 1,000 entries | ≤ 0.3 ms | 0.26 | 0.25 | 0.26 | 0.26 | 0.25 |
| BPF map memory, empty / full | reported | 6.1 / 31.0 MiB | 6.1 / 31.0 | 6.1 / 31.0 | 6.1 / 30.1 | 6.1 / 30.1 |
| Restart convergence at maximum scale | ≤ 2 s | 1.20 s | 1.18 s | 0.92 s | 1.12 s | 0.87 s |

"Maximum scale" for restart convergence means all of these at once:
- 127 mark values in use;
- 4,096 pod network namespaces;
- 65,520 slice entries;
- 500 nodes.

The cold first apply at that scale took 28-82 s. That time is reported and has
no budget. An unchanged apply took 0.67-0.99 s.

### Slab soak (10 minutes per path, 5 kernels)

The soak ran three paths: direct, tunnel L3 over an IPv4 underlay, and tunnel
L2 over an IPv6 underlay.

**Every kernel passed.**

- **Slab growth.** It was at most +0.5 MB on every path except 6.18 direct,
  which grew +17 MB. The gate is 50 MB.
- **NAT counters.** `nat_midstream`, `nat_miss` and `nat_insert_failed` were 0
  everywhere.
- **Failed flows.** None on the direct and L3 paths.
  - On the L2 path, 50-137 of 68-72k flows failed on every kernel. That is
    0.07-0.19%, against a gate of 1%.
  - The failures came in minutes that overran on a nested-KVM host. All five
    kernels were in that path at the same wall-clock time.
  - In an earlier run the overrun fell on the other paths instead. The
    failures follow wall-clock time, not the path.

### API load (kwok, 500 nodes, 500 addresses, 5,000-pod rollout at 50/s)

Two alternating pairs of runs were made: the allocator from when the API
budget was set ("before") and the current one ("current").

| Measure | Budget | Before | Current |
| --- | --- | --- | --- |
| Egress writes, rollout average | ≤ 550/s | 356 / 369 | 349 / 352 |
| — allocator's own writes | ≤ 230/s | 112 / 117 | 105 / 111 |
| — agent status writes | ≤ 320/s | 243 / 253 | 245 / 241 |
| Claim latency, rollout p99 | ≤ 35 s | 25.4 / 23.2 s | 29.2 / 26.4 s |
| Claim latency, burst of 200 pods p99 | ≤ 5 s | 2.9 / 3.6 s | 2.4 / 3.1 s |
| Allocator | ≤ 2 cores, ≤ 200 MiB | 1.54-1.58 cores, 153-156 MiB | 1.56-1.59 cores, 160-161 MiB |
| 429s, APF rejections, late Lease renewals | 0 | 0 (max renewal gap 5.0-5.9 s) | 0 (max renewal gap 5.0-5.7 s) |
| Total watch traffic | reported | 3.44 / 3.49 MiB/s | 3.55 / 3.55 MiB/s |

The current allocator's rollout claims were 3-4 s slower than before in both
pairs. They are still within the budget.

The items measured against an egress-off baseline come from a second set of
runs on a quiet host: two alternating pairs, the baseline and the current
allocator.

| Measure | Budget | Baseline | Current | Added |
| --- | --- | --- | --- | --- |
| Watch traffic, rollout | ≤ 2.2 MiB/s added | 1.80 / 1.80 MiB/s | 3.64 / 3.60 MiB/s | +1.83 / +1.80 MiB/s |
| etcd put bytes, rollout | ≤ 1.3 MiB/s added | 0.30 / 0.30 MiB/s | 1.42 / 1.43 MiB/s | +1.12 / +1.14 MiB/s |
| Rollout settles | ≤ 2x the baseline | 103.7 / 103.8 s | 186.1 / 190.6 s | 1.79x / 1.84x |

The same egress runs gave 356 / 351 egress writes/s, rollout claims p99
26.5 / 30.8 s, burst p99 2.2 / 3.2 s, the allocator at 1.56-1.60 cores and
160-163 MiB, and no 429s, APF rejections or late renewals. When the budget
was set the three items measured +1.72-1.76 MiB/s, +1.09-1.10 MiB/s and
1.71-1.74x (`hack/egress-kwok/RESULTS.md`).

On nested VMs kwok runs in two modes about 2.4x apart. A run in the slow mode
reads claims p99 of 64-107 s for both versions of the allocator, so only
compare runs made on the same host in the same mode.

### On a cluster (`tests/test_egress.py`)

The cluster had five nodes on flannel, with kube-proxy in nftables mode.

| Measure | Budget | Measured |
| --- | --- | --- |
| CNI ADD on a node with an Active slice, 20 one after another | 99% within 0.1 s of the ADDs behind no full apply; those behind one (the 30 s reconcile's) reported, within 2.5 s | 5 runs (mean 28-31 ms): 20 of 20 within 0.1 s in 3; 19 of 20 in 2, the other (106 ms, 112 ms) arriving while the reconcile's full apply ran |
| CNI ADD, a burst of 50 | PureLB's ADD time ≤ 10% of the pods' sandbox time (containerd's journal); every ADD within 5 s. Reported: 90% within 1 s, every one within 2.5 s, the most ADDs in flight | 3.5% and 2.6% in 2 runs (ADD mean 456 / 309 ms, sandbox mean 13.1 / 12.0 s, 6 / 4 ADDs in flight); 42-45 of 50 within 1 s, 49-50 within 2.5 s; every pod tagged by a pod pass, no full apply. Calico eBPF: 0.23% (61 ms, 1 in flight) |
| CNI ADD, 25 selected and 25 unselected pods at once | The selected pods: PureLB's ADD time ≤ 10% of their sandbox time. Reported: 90% of the selected within 1 s, every one within 2.5 s | 1.0% (ADD mean 274 ms, sandbox mean 28.2 s, 2 ADDs in flight); 23 of 25 within 1 s, one ADD over 2.5 s. Calico eBPF: 0.12% |
| Relay fraction with 3 routed advertisers, IPv4 / IPv6 | Reported, no budget: chance alone is (k−1)/k = 0.667, and with 32 flows the router's ECMP hash spreads it by about 0.08 | 0.619 / 0.589 (other runs 0.59-0.82) |
| Restart convergence (synced caches to first full apply) | ≤ 2 s | 487 ms |
| Agent RSS + BPF maps under load | ≤ the egress-off idle RSS + 40 MiB, under the 100 Mi limit | 62.4-67.3 MiB (RSS 56.3-61.2 + maps 6.1) against 89-92; cgroup 48.1-56.8 of 100 MiB |

Notes on the cluster measurements:
- **Agent memory.** The baseline is each node's agent RSS on the
  PureLB + k8gobgp install, idle for 10 minutes (49.2-51.9 MiB).
- **Where CNI ADD time goes.** An ADD for a pod whose slice is already Active
  doesn't touch the API. It waits only for the agent's datapath to tag the
  pod's device. When nothing but the node's pods changed, a pod pass does
  that: it reads the device the ADD named (its pod-side addresses, one dump
  per family, which needs no RTNL on 6.12 and later), adds the pod's
  by-source elements to the table, writes its `pod_devs` entry, attaches
  `pl_pod_tag` (a tcx attach, which the kernel serializes at about 20 ms each)
  and answers the ADD. A full apply, which redoes the node's whole datapath
  and took up to 2.7-3.9 s during a burst of 50 pods on 4 vCPUs (mostly
  waiting in the kernel for RTNL), runs only when something else changed or
  a pod pass couldn't tag a pod; the reconcile's waits while ADDs do, and
  while pods are bound to the node without an address yet (a burst on its
  way: measured, a reconcile started then ran 1.6-1.8 s into the burst and
  its ADDs waited for it), at most one more period. The
  plugin names the pod's host-side device and MAC from the primary CNI's
  result when it lists them, else reads the device from the pod's namespace.
  `purelb_egress_datapath_full_causes_total` and
  `purelb_egress_pods_tagged_total` show which runs a node made.
- **Before and after the pod pass.** Five interleaved pairs on one node on
  one day, the version before the pod pass against the version with it:

  | Measure | Before | With the pod pass |
  | --- | --- | --- |
  | Selected ADDs one after another, mean | 86-89 ms | 27-30 ms |
  | Selected burst of 50, mean | 818-1,323 ms | 190-350 ms |
  | Selected burst, within 0.25 s | 0-2 of 50 | 19-37 of 50 |
  | Selected burst, within 2.5 s | 47-50 of 50 | 50 of 50 |
  | Agent CPU over the selected burst | 2.36-2.84 s | 1.58-1.95 s |
  | Unselected burst of 50, sandbox setup mean | 3,814-4,244 ms | 3,657-3,984 ms |
  | Agent CPU over the unselected burst | 3.46-3.75 s | 2.23-2.51 s |

  An unselected pod's ADD is answered at once in both versions; its sandbox
  time is the node's (the bridge plugin, network namespace creation), so the
  pod pass changes it little.
- **Pods that need a claim.** The time for a pod that must first claim a slice
  is the kwok claim latency above.

## Budget changes and accepted results

### Budgets raised

| Budget | Prototype budget | Now |
| --- | --- | --- |
| eBPF stage, new flow | 400 ns | 500 ns, then 600 ns once the per-address traffic counters were added. A later optimization pass brought it back to 346-424 ns; 6.6 and 6.8 sit at the 400 ns line. |
| eBPF stage, 64-byte packet | +150 ns | +500 ns, then +550 ns. It measures 166-335 ns: the stage's rewrite, FIB lookup and NAT refresh, on top of `pl_pod_tag`. |
| CNI ADD, one after another | 100 ms p99 | Raised to 250 ms p99 while each ADD waited for a full datapath apply (45-60 ms on the cluster, usually twice); back to 100 ms p99 with the pod pass (mean 27-32 ms), for ADDs that wait behind no full apply: one arriving while the reconcile's full apply runs waits for it (the datapath runs one thing at a time) and is reported, not judged. |
| CNI ADD, burst | every ADD within the bucket | raised to every ADD within the next bucket (5 s for 50 pods) while each ADD waited for a full apply; with the pod pass it is back to every ADD within the bucket (2.5 s), and 90% within 1 s. Replaced by PureLB's share of the pods' sandbox time (≤ 10%), with every ADD within 5 s: a burst's ADDs queue behind the primary CNI's, so their absolute times grade the CNI (Flannel ran up to 12 ADDs at once, mean 584 ms, share 5.1%; Calico eBPF one at a time, 49 ms, 0.2%). |
| eBPF NAT table | 131,072 entries (65,536 flows) | 65,536 entries (32,768 flows per node); full map memory down from 51.3 to 31.0 MiB |

### Accepted results over their budgets

| Measure | Budget | Measured |
| --- | --- | --- |
| Netfilter-stage tunnel rate | ≥ 0.55 | 0.516-0.66 |
| Netfilter-stage tunnel CPU/Gbit | ≤ 1.8 | 1.43-2.07 |
| Direct rate | ≥ 0.75 | 0.72-0.81 |
| Direct CPU/Gbit | ≤ 1.35 | 1.17-1.48 |
| 64-byte UDP through nft against a CNI's SNAT | ≥ 0.70 | 0.60-0.69 |
| TCP through nft | ≥ 0.80 | 0.795 on 6.12, 0.791 on 6.18 |

The tunnel and direct ratios move above and below their budgets from kernel to
kernel and run to run.

### Why the prototype's BPF budgets were missed at first

The agent loads its programs without CAP_PERFMON. Without it, the verifier
adds a speculation barrier after every pointer spill and after the first write
to each stack slot.

The prototype's budgets had been measured without that hardening. The first
build of the datapath ran at 1.6-2x those budgets. One optimization pass made
every per-packet function store nothing to the BPF stack.
`TestBPFStackStores` keeps it that way.

## Not measured by the gate

- **Absolute throughput.** The VMs give ratios against plain forwarding, not
  line rates.
- **CHECKSUM_COMPLETE on real NICs.** The VMs use virtio and veth.
- **Many nodes on the datapath.** API scale is measured in kwok. The datapath's
  node count enters only through map sizes (the `nodes` map holds 1,024) and
  the restart test's 500 nodes.
