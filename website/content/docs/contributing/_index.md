---
title: "Contributing"
description: "Build PureLB from source, contribute code, and get help."
weight: 95
---

## Source Code

PureLB is developed on GitHub: [github.com/purelb/purelb](https://github.com/purelb/purelb)

## Building from Source

PureLB is built with `make`, using [ko](https://ko.build/) for container images. Only Go (the version in `go.mod`) is needed: the Makefile runs ko, controller-gen, kustomize and Helm at pinned versions. See [BUILDING.md](https://github.com/purelb/purelb/blob/main/BUILDING.md) for detailed instructions, and `make help` for every target.

Key targets:

```sh
make check          # Regenerate client code, run go vet and go test -race -short, and the consistency checks
make generate       # Generate Kubernetes client code
make crd            # Generate CRD manifests
make image          # Build container images via ko
make plugin         # Build the kubectl-purelb binary
make helm           # Package the Helm chart
make scan           # Run govulncheck
```

`make check` also fails on:
- Go files that aren't gofmt-clean;
- k8gobgp version pins or bundled CRDs that don't match;
- Helm RBAC that differs from its kustomize source, or a chart that renders wrong;
- an install variant that doesn't contain what it should;
- a generated client whose resource name differs from its CRD;
- a core package that imports egress.

Install files:

```sh
make install-manifest             # deployments/install-<suffix>.yaml: with k8gobgp and egress
make install-manifest-noegress    # with k8gobgp, without egress
make install-manifest-nobgp       # without k8gobgp or egress
make install-crds                 # the matching CRD-only file; also install-crds-noegress, install-crds-nobgp
make manifest                     # the deployment bundle with samples, for development
```

eBPF (the address guard and egress):

```sh
make bpf            # Regenerate the eBPF objects after changing their C source (needs Docker)
make bpf-vm-test    # Run the eBPF and network-namespace tests on a kernel matrix in VMs (needs QEMU; slow without KVM)
```

## Submitting a Change

Open a pull request against `main`. Run `make check` first: it is what CI runs. On a pull request CI also:

- regenerates the eBPF objects and fails if they differ from the committed ones;
- runs the eBPF tests, and the kernel matrix in VMs.

The images, the plugin, the install files, the Helm chart and the vulnerability scan are built only for a release, so if you change one of them, build it locally (`make image`, `make plugin`, `make install-manifest`, `make helm`, `make scan`).

On a pull request, CI fails if the CRDs change incompatibly with the base branch: a field, version or CRD removed, a field newly required, an enum narrowed or a limit tightened. Check locally with `make check-crd-compat BASE=<base branch>`. Label the pull request `crd-breaking-ok` if the break is intended.

## Improving the Docs

This site lives in `website/` in the PureLB repository. To preview a change, fetch the theme and run Hugo (extended edition):

```sh
git submodule update --init website/themes/hugo-book
cd website
hugo server
```

then open http://localhost:1313/. [website/README.md](https://github.com/purelb/purelb/blob/main/website/README.md) describes the layout.

## Getting Help

- **Slack:** [#purelb-users](https://kubernetes.slack.com/messages/purelb-users) in the Kubernetes workspace
- **Issues:** [GitHub Issues](https://github.com/purelb/purelb/issues)

## Sponsor PureLB

If your organization uses PureLB, please consider sponsoring ongoing development via [GitHub Sponsors](https://github.com/sponsors/purelb).

## Credits

PureLB was forked from MetalLB in 2020. We believed a better solution was to use Linux networking functionality instead of working around it. We would like to acknowledge the original developer, [Dave Anderson](https://www.dave.tf/).
