---
title: "Upgrading"
description: "Upgrade PureLB between purelb.io/v2 releases, with a manifest or with Helm."
weight: 5
---

These steps upgrade PureLB from one `purelb.io/v2` release to another. Some releases need more: read the [migration guide]({{< relref "/docs/migration" >}}) for the version you run first. From v0.16.x to v0.17.0, follow [that guide]({{< relref "/docs/migration/v0-17-0" >}}); from a `purelb.io/v1` release (v0.13 or older), follow [v1 to v2]({{< relref "/docs/migration/v1-to-v2" >}}) instead.

LoadBalancer Services keep their addresses through an upgrade.

## Upgrade

Always apply the new release's CRDs first. Each PureLB CRD carries the release it belongs to (the annotation `purelb.io/crd-version`), and the allocator and the node agents compare it with their own release, at startup and every 10 minutes: a mismatch is reported in `purelb_crd_stale` and a Warning event. With an old CRD, the API server silently drops fields the new release relies on.

{{< tabs >}}

{{% tab "Manifest" %}}
Apply the new CRDs, then the new manifest, using the same variant you installed:

```sh
VERSION=v0.17.0   # the release you are upgrading to
kubectl apply -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-crds-${VERSION}.yaml
kubectl apply -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-${VERSION}.yaml
```
{{% /tab %}}

{{% tab "Helm" %}}
Helm installs a chart's CRDs on first install but **never upgrades them**. Apply the new release's CRD file, then upgrade the chart:

```sh
VERSION=v0.17.0   # the release you are upgrading to
kubectl apply --server-side --force-conflicts \
    -f https://github.com/purelb/purelb/releases/download/${VERSION}/install-crds-${VERSION}.yaml
helm repo update
helm upgrade --namespace=purelb-system purelb purelb/purelb --version ${VERSION}
```

Apply `install-crds-${VERSION}.yaml` whatever the chart's values: the chart installs every PureLB CRD, including the k8gobgp and egress ones, and that is the file that updates them all.

The chart checks the CRDs' release stamp: if any installed PureLB CRD is from another release, `helm upgrade` (and `helm install`) stops before changing anything and tells you to apply the CRDs first. `--set skipCRDVersionCheck=true` skips the check, for emergencies only.
{{% /tab %}}

{{< /tabs >}}

The node agents roll out one node at a time. With Helm, `lbnodeagent.minReadySeconds` (30 by default) paces the rollout, so each node's BGP sessions are back before the next node restarts.

## Adding or Removing Egress

**To add egress** to an install that doesn't have it, switch to `install-${VERSION}.yaml` (and its CRD file), or upgrade the chart with `--set egress.enabled=true`. The allocator and the agents decide at startup whether egress is installed: changing the chart value restarts the allocator, unless `priorityClassName` is set, in which case restart it yourself. Egress then stays idle until an LBNodeAgent [enables it]({{< relref "/docs/getting-started/first-egress" >}}).

**To remove egress**, turn it off on the nodes first. Without egress's RBAC and `purelb-cni` the agents can't tear it down:

1. Delete your Egress and ClusterEgress policies.
2. Set `spec.egress.enabled: false` on every LBNodeAgent (`kubectl purelb egress disable --lbnodeagent <name>` does this and waits).
3. Wait until no node reports egress programmed:

   ```sh
   kubectl get egressnodestates -o custom-columns=NODE:.metadata.name,PROGRAMMED:.status.programmed
   ```

4. Switch to `install-noegress-${VERSION}.yaml`, or upgrade the chart with `--set egress.enabled=false`.

The chart refuses `egress.enabled=false` while any node still has egress programmed (`skipEgressOffCheck=true` overrides it, for emergencies only). A manifest can't refuse, so follow the steps.

## Downgrading

The chart refuses to downgrade to an older release while any node has egress programmed (`skipEgressDowngradeCheck=true` overrides it, for emergencies only). Turn egress off on every node first, as above. A manifest install, or a downgrade to v0.16.x, can't refuse. For a rollback from v0.17.0 to v0.16.x, follow [Rolling back]({{< relref "/docs/migration/v0-17-0#rolling-back-to-v016x" >}}).
