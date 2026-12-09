# PureLB: stable addresses for bare-metal Kubernetes, in and out

[![Tests](https://github.com/purelb/purelb/actions/workflows/ci.yml/badge.svg)](https://github.com/purelb/purelb/actions/workflows/ci.yml)
[![Releases](https://img.shields.io/github/release/purelb/purelb/all.svg?style=flat-square)](https://github.com/purelb/purelb/releases)
[![LICENSE](https://img.shields.io/github/license/purelb/purelb.svg?style=flat-square)](https://github.com/purelb/purelb/blob/main/LICENSE)
[![Sponsor](https://img.shields.io/badge/Sponsor-PureLB-ea4aaa?logo=github)](https://github.com/sponsors/purelb)

[PureLB](https://purelb.io) gives a [Kubernetes](https://kubernetes.io) cluster
stable addresses in both directions, using standard Linux networking:

* **Traffic in: LoadBalancer Services.** PureLB allocates an address from a
  pool, places it on a node's interface, and announces it: one elected node
  answers for addresses on the nodes' subnet, and every node advertises
  remote (routed) addresses to your routers by BGP, through the bundled
  [k8gobgp](https://github.com/purelb/k8gobgp) sidecar.
* **Traffic out: egress** (beta). Pods that an `Egress` policy selects leave the
  cluster from a stable address drawn from the same pools, so the far end
  sees one address it can allow-list.

It also filters traffic to LoadBalancer addresses down to their Service ports
with the [address guard](https://purelb.io/docs/configuration/address-guard/),
and can [restrict address pools to namespaces](https://purelb.io/docs/configuration/service-groups/#restricting-a-servicegroup-to-namespaces).
Everything is IPv4 and IPv6.

## Documentation

https://purelb.io/docs/. Start with
[Prerequisites](https://purelb.io/docs/getting-started/prerequisites/),
[Install](https://purelb.io/docs/getting-started/install/),
[Your First LoadBalancer Service](https://purelb.io/docs/getting-started/first-service/) and
[Your First Egress](https://purelb.io/docs/getting-started/first-egress/).

## Quick Start

The default install includes k8gobgp for BGP and egress, which stays idle
until an `LBNodeAgent` turns it on. The
[install page](https://purelb.io/docs/getting-started/install/#what-each-install-includes)
lists the variants without BGP or without egress.

### Manifest

Apply the CRDs first, then the install manifest:

```sh
VERSION=v0.17.0
kubectl apply -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-crds-${VERSION}.yaml
kubectl apply -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-${VERSION}.yaml
```

### Helm

```sh
helm repo add purelb https://purelb.io/charts
helm install --create-namespace --namespace=purelb-system purelb purelb/purelb
```

The chart leaves egress out unless you set `egress.enabled=true`. Or from the
OCI registry (`--version` required):

```sh
helm install --create-namespace --namespace=purelb-system purelb \
    oci://ghcr.io/purelb/purelb/charts/purelb --version v0.17.0
```

### A first address

PureLB allocates from a `ServiceGroup`. Replace the ranges with free addresses
on your nodes' subnets (leave out `v6pools` on an IPv4-only cluster):

```yaml
apiVersion: purelb.io/v2
kind: ServiceGroup
metadata:
  name: default
  namespace: purelb-system
spec:
  local:
    v4pools:
    - subnet: 192.0.2.0/24
      pool: 192.0.2.10-192.0.2.19
      aggregation: default
    v6pools:
    - subnet: 2001:db8:1::/64
      pool: 2001:db8:1::10-2001:db8:1::1f
      aggregation: default
```

Any `type: LoadBalancer` Service now gets an address from it.
[Your First LoadBalancer Service](https://purelb.io/docs/getting-started/first-service/)
walks through one with a test server, and
[Your First Egress](https://purelb.io/docs/getting-started/first-egress/) gives
a pod a stable source address.

### kubectl-purelb Plugin (optional)

The `kubectl-purelb` plugin provides operational visibility commands
for PureLB clusters: pool utilization, service status, election state,
BGP sessions, data plane health, and configuration validation.

Download the binary for your platform from the
[latest release](https://github.com/purelb/purelb/releases/latest)
and place it in your PATH:

**Linux (amd64):**
```shell
curl -LO https://github.com/purelb/purelb/releases/latest/download/kubectl-purelb-linux-amd64
chmod +x kubectl-purelb-linux-amd64
sudo mv kubectl-purelb-linux-amd64 /usr/local/bin/kubectl-purelb
```

**macOS (Apple Silicon):**
```shell
curl -LO https://github.com/purelb/purelb/releases/latest/download/kubectl-purelb-darwin-arm64
chmod +x kubectl-purelb-darwin-arm64
sudo mv kubectl-purelb-darwin-arm64 /usr/local/bin/kubectl-purelb
```

To build the plugin from source, see [BUILDING.md](BUILDING.md).

**Verify and use:**
```shell
kubectl purelb version
kubectl purelb status
kubectl purelb pools
kubectl purelb bgp sessions
```

## Building

PureLB is built with `make` (container images via [ko](https://ko.build/)
under the hood). See [BUILDING.md](BUILDING.md) for Makefile targets,
CI/CD, running PureLB locally against a test cluster, and building images
to your own registry or to a tarball.

## Credits

PureLB was forked from MetalLB in 2020.  We believed a better solution was to use Linux networking functionality instead of working around it but the maintainers at the time had no interest in making any changes.  We would like to acknowledge the original developer, [Dave Anderson](https://www.dave.tf/) we hope you would be pleased with our work!!

## Support PureLB

PureLB is open source. If your organization relies on it, please consider
sponsoring development: [github.com/sponsors/purelb](https://github.com/sponsors/purelb).
