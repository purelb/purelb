# Building PureLB

This document covers building PureLB from source, the CI/CD pipeline, and
local development workflows. For installation and usage, see the
[README](README.md).

## Building

All build operations are driven by `make`. Container images are built with
[ko](https://ko.build/) under the hood, pinned to a known version in the
Makefile — you don't need to install ko yourself. Run `make help` for the
full target list; the most useful are:

| Target | When to use it |
|---|---|
| `make check` | Run `go vet`, race tests and the consistency checks (gofmt, k8gobgp pins, Helm RBAC and render, install variants, client plurals, egress imports); also regenerates client stubs |
| `make generate` | Regenerate client stubs after editing `pkg/apis/` |
| `make crd` | Regenerate CRD manifests after changing API types |
| `make image` | Build allocator + lbnodeagent container images |
| `make manifest` | Build the development bundle with samples via kustomize (the release install files are `make install-manifest*` and `make install-crds*`) |
| `make helm` | Package the Helm chart |
| `make scan` | Run `govulncheck` against all packages |
| `make plugin` | Build the `kubectl-purelb` plugin binary |

### First build in a fresh worktree

`pkg/generated/` is gitignored, so a new checkout has no client code. Run
`make generate` once before your first `make image` or direct `ko build`, or
you will see:

```
no required module provides package purelb.io/pkg/generated/clientset/versioned
```

`make check` and `make image` both depend on `generate` as a prerequisite, so
those entry points handle it for you.

## CI/CD

This project uses GitHub Actions for CI/CD:

- **Tests** run on all branches and pull requests
- **Container images** are built and pushed to `ghcr.io/purelb/purelb` on main branch and tags
- **Releases** are created automatically when a version tag (e.g., `v0.16.6`) is pushed

## Local Development

### Running locally against a cluster

For fast inner-loop iteration, run either component directly on your host
against a test cluster — no image build, no rollout. Point your kubeconfig at
the target cluster, then:

```shell
make run-allocator
PURELB_NODE_NAME=<node-name> make run-lbnodeagent
```

The node agent needs `PURELB_NODE_NAME` to know which node's election state
it owns. This is the fastest way to test allocator or announcer logic
changes without waiting on a container build.

### Building images to your own registry

Pushing to `ghcr.io/purelb/purelb` is restricted to project maintainers —
for local development, use a registry you control. Set `REGISTRY_IMAGE` to
your registry path and `SUFFIX` to a tag of your choice:

```shell
export REGISTRY_IMAGE=<your-registry>/<your-org>/purelb
export SUFFIX=dev
make image
```

Then generate a deployment manifest that references the images you just
pushed and apply it:

```shell
make install-manifest-nobgp
kubectl apply -f deployments/install-nobgp-dev.yaml
```

`make install-manifest-nobgp` substitutes `REGISTRY_IMAGE` and `SUFFIX` into
the manifest via kustomize, so the generated YAML pulls exactly the tag you
just built. Use `install-manifest` (without the `-nobgp` suffix) if you want
k8gobgp bundled in.

### Building images without a registry

If you have no registry at all, ko can write multi-arch tarballs you load
directly into each node's containerd:

```shell
export REGISTRY_IMAGE=<your-registry>/<your-org>/purelb
export SUFFIX=test-local

go run github.com/google/ko@v0.17.1 build --base-import-paths \
    --tags=$SUFFIX --push=false --tarball=/tmp/allocator.tar \
    ./cmd/allocator

go run github.com/google/ko@v0.17.1 build --base-import-paths \
    --tags=$SUFFIX --push=false --tarball=/tmp/lbnodeagent.tar \
    ./cmd/lbnodeagent

# Copy tarballs to your node(s) and import into containerd
scp /tmp/allocator.tar /tmp/lbnodeagent.tar your-node:/tmp/
ssh your-node "sudo ctr -n k8s.io images import /tmp/allocator.tar /tmp/lbnodeagent.tar"

# Generate a matching manifest and apply it
make install-manifest-nobgp
kubectl apply -f deployments/install-nobgp-test-local.yaml
```

`REGISTRY_IMAGE` still matters here even though nothing is pushed — ko uses
it to name the image inside the tarball, and `make install-manifest-nobgp`
uses the same value to write the matching image reference into the manifest.
Set them to the same thing and the imported image name will match what the
manifest asks Kubernetes to pull.

Repeat the `ctr import` on every node. The default multi-arch tarballs
(`linux/amd64` + `linux/arm64`) let the same tarball work on mixed-architecture
clusters without rebuilding.

### Building the kubectl-purelb plugin from source

The plugin is a standalone Go binary with no container build:

```shell
make plugin
sudo mv kubectl-purelb /usr/local/bin/
```

See the [README](README.md#kubectl-purelb-plugin-optional) for the
pre-built binary download instructions.

## Testing

### Unit tests

```shell
make check           # go vet + race tests (also regenerates client stubs)
make test-coverage   # coverage profile plus a per-package summary
```

### Address guard eBPF tests

The tests that load the real eBPF program and run packets through it need
`CAP_BPF` and `CAP_NET_ADMIN`, so they skip under `make check`. Run them with
exactly the agent's capabilities, as CI's `bpf-test` job does:

```shell
go test -c -o addrguard.test ./internal/addrguard/
sudo env ADDRGUARD_BPF_TESTS=required ADDRGUARD_BPF_BUDGET=enforce \
  setpriv --inh-caps=-all --bounding-set=-all,+bpf,+net_admin -- \
  ./addrguard.test -test.v -test.skip TestAttacherInNetns
# The attacher test also needs CAP_SYS_ADMIN, to create a network namespace,
# and CAP_NET_RAW, to send its frames:
sudo env ADDRGUARD_BPF_TESTS=required ADDRGUARD_NETNS_TESTS=required \
  setpriv --inh-caps=-all --bounding-set=-all,+bpf,+net_admin,+sys_admin,+net_raw -- \
  ./addrguard.test -test.v -test.run TestAttacherInNetns
```

`ADDRGUARD_BPF_TESTS=required` turns a skip into a failure.
`ADDRGUARD_BPF_BUDGET=enforce` makes `TestBPFNonVIPBudget` assert the 50 ns
per-packet budget on the path non-VIP traffic takes; without it the test only
logs the cost. Enforce it on hardware you know. CI doesn't: a shared runner
measured the same program on the same kernel 4–6× slower.

#### On other kernels

Those runs test your own kernel, and the verifier differs between kernels:
Linux 6.17, 6.18 before 6.18.14 and 6.19 before 6.19.4 reject programs the
others load. Before pushing a change to the BPF program or the attacher, run
both test sets on a matrix of distribution kernels, each booted in a throwaway
QEMU VM with the agent's capabilities:

```shell
make bpf-vm-test
BPF_VM_KERNELS=ubuntu-6.17.0-1022-azure make bpf-vm-test   # one kernel
```

The kernels, listed in `hack/bpf-vm/kernels.sh`, are Debian 13's 6.12 and its
6.18 backport, and Ubuntu 24.04's 6.8 and 6.17 (CI's runner kernel). It needs
`qemu-system-x86_64`, `cpio`, `curl` and `dpkg-deb`, and read-write access to
`/dev/kvm`; without KVM, QEMU emulates and a run takes far longer. The first
run downloads about 370 MB of kernel packages, pinned by checksum, and keeps
what the tests need (about 55 MB) in `~/.cache/purelb-bpf-vm`. With the
kernels cached, a run takes under half a minute. A failing kernel's last
console lines are printed, along with the path of its full log. CI's
`bpf-vm-test` job runs the same matrix.

`make bpf` regenerates the program from `internal/addrguard/bpf/addrguard.c`
in a pinned builder image (needs Docker). The output is reproducible, and
CI's `bpf-generate` job fails if the committed object differs.

`hack/bpf-builder.ref` names that image, by tag and digest. The tag is the git
hash of `hack/bpf-builder/`, so any change there needs a new image:

1. Push the change to a branch of this repository and open a PR. To try the
   image first, `docker build -t <name> hack/bpf-builder`, then
   `make bpf BPF_BUILDER=<name>`.
2. The `BPF builder image` workflow builds, publishes and signs the image.
   `bpf-generate` fails until the next step, naming what to do.
3. Run `make bpf-builder-pin` and commit `hack/bpf-builder.ref`.

Nobody pushes this image by hand, and it must stay on GHCR: an old commit needs
its own image to reproduce its objects. `bpf-generate` also fails if `go.mod`'s
Go version isn't the one in the Dockerfile, so change the two together.

Each week `BPF builder update` looks for a newer clang in Debian trixie or a
newer Go, and opens a PR with the new pins and regenerated objects. Close and
reopen that PR to start CI and publish its image (GitHub starts nothing for a
PR opened by its own token), then pin as in step 3.

`make bpf` also regenerates egress's programs from
`internal/egress/datapath/bpf/`. After changing them, or `pkg/apis/purelb/v2/`,
run the egress suites as root as well, on a kernel with the fix for
CVE-2025-40183:

```shell
sudo env PATH=$PATH PURELB_NETNS_TESTS=required go test ./internal/egress/...
```

`hack/bpf-vm/stage-perf.sh load|soak` measures the eBPF stage's cost and memory
across the kernel matrix. Run it on a machine you can spare: it boots VMs and
drives load.

`monitoring/prometheusrules-egress.yaml` and the chart's rules must stay
identical, and `make check-helm-render` compares them. It also runs `promtool`
when it's on your path; CI always does.

### End-to-end tests

The e2e suite is pytest, in [test/e2e/py/](test/e2e/py/). It runs against a
real cluster — it allocates addresses, taints nodes, restarts agents and
captures packets, so point it at a test cluster, never a production one.

```shell
cd test/e2e/py
python3 -m venv .venv && .venv/bin/pip install -e .

# Start from a known baseline. The suite asserts on deltas, so leftover
# Services and ServiceGroups from a previous run skew them.
../../../scripts/reset-test-cluster.sh --context <ctx> --yes

.venv/bin/pytest --context <ctx> [--router-host <frr-host>]
```

Tests declare what they need with `@pytest.mark.requires(...)` — `multi-node`,
`multi-subnet`, `ipv6`, `dual-homed`, `router` — and skip when the cluster
lacks it. Skips are counted and printed in the summary, so "green" and "green
having tested everything" stay distinguishable. Use `--require ipv6,router` to
turn a skip of those capabilities into a failure, which is what CI should do.

A few need more than a cluster:

| Capability | What it needs |
|---|---|
| `router` | SSH to an FRR host with passwordless `sudo` and `tcpdump`. Without it the BGP and on-the-wire announcement tests skip. |
| `ipv6` | Nodes with global IPv6 addresses. Every module covers both families; without this half of each is skipped. |
| upgrade tests | `PURELB_TEST_UPGRADE=1`. They temporarily remove the ServiceGroup CRD's status subresource, which degrades status reporting cluster-wide while they run, so they are opt-in. |

See [test/e2e/README.md](test/e2e/README.md) and
[test/e2e/py/README.md](test/e2e/py/README.md) for the options and how the
harness is put together.
