#!/usr/bin/env bash
# Copyright 2026 Acnodal Inc.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Render the chart's address guard pieces and check them. Nothing else
# tests the Helm path (the e2e suite writes LBNodeAgents directly), so a
# values or template mistake here -- the guard switched on by an upgrade,
# an alert group that never renders -- would otherwise ship unnoticed.
#
# Usage: HELM="<helm command>" hack/check-helm-render.sh
set -euo pipefail

HELM=${HELM:-helm}
export KUBECONFIG=/dev/null  # helm template needs no cluster
CHART=build/helm/purelb
fail=0

# Without a cluster, helm template assumes Kubernetes 1.20, which the
# chart's kubeVersion (>= 1.31) refuses: render as the minimum.
render() { # template, extra helm args...
	local tpl=$1; shift
	$HELM template t "$CHART" --kube-version 1.31.0 --api-versions monitoring.coreos.com/v1 -s "templates/$tpl" "$@"
}
expect() { # description, pattern, rendered text
	if grep -qE -- "$2" <<<"$3"; then echo "ok   $1"; else echo "FAIL $1: no match for /$2/" >&2; fail=1; fi
}
refuse() { # description, pattern, rendered text
	if grep -qE -- "$2" <<<"$3"; then echo "FAIL $1: unexpected /$2/" >&2; fail=1; else echo "ok   $1"; fi
}

out=$(render lbnodeagent.yaml)
refuse "LBNodeAgent: no addressGuard by default (an upgrade must never turn it on)" "addressGuard" "$out"

out=$(render lbnodeagent.yaml --set lbnodeagent.addressGuard.mode=monitor --set 'lbnodeagent.addressGuard.allowedProtocols={47}')
expect "LBNodeAgent: addressGuard rendered when set" "^    addressGuard:" "$out"
expect "LBNodeAgent: its fields are carried" "mode: monitor" "$out"

out=$(render lbnodeagent.yaml --set-json 'lbnodeagent.addressGuard={}')
expect "LBNodeAgent: addressGuard: {} (all defaults) enables the guard" "^    addressGuard:" "$out"

out=$(render lbnodeagent.yaml --set-json 'lbnodeagent.addressGuard=null')
refuse "LBNodeAgent: addressGuard: null leaves it off" "addressGuard" "$out"

out=$(render daemonset.yaml)
expect "DaemonSet: lbnodeagent has the BPF capability" "^ *- BPF$" "$out"

rules=(--set Prometheus.lbnodeagent.prometheusRules.enabled=true)
out=$(render prometheusrules-lbnodeagent.yaml "${rules[@]}")
refuse "PrometheusRule: no guard alerts by default" "PurelbAddressGuard" "$out"

out=$(render prometheusrules-lbnodeagent.yaml "${rules[@]}" --set Prometheus.lbnodeagent.prometheusRules.addressGuardAlerts=true)
expect "PrometheusRule: guard alerts render with no user rules" "alert: PurelbAddressGuardUnguardedVIPs" "$out"
expect "PrometheusRule: attach-error alert" "alert: PurelbAddressGuardAttachErrors" "$out"
expect "PrometheusRule: stand-down alert" "alert: PurelbAddressGuardStandingDown" "$out"
expect "PrometheusRule: restart-required alert" "alert: PurelbAddressGuardRestartRequired" "$out"
expect "PrometheusRule: failed-VIPs alert" "alert: PurelbAddressGuardFailedVIPs" "$out"

# The chart's guard rules and the manifest install's must be the same rules:
# compare them as rendered into purelb-system, from the first guard alert on.
guard_rules() { sed -n '/- alert: PurelbAddressGuardUnguardedVIPs/,$p'; }
helm_rules=$(render prometheusrules-lbnodeagent.yaml "${rules[@]}" --namespace purelb-system \
	--set Prometheus.lbnodeagent.prometheusRules.addressGuardAlerts=true | guard_rules)
if diff <(echo "$helm_rules") <(guard_rules <monitoring/prometheusrules-address-guard.yaml) >/dev/null; then
	echo "ok   PrometheusRule: Helm and monitoring/prometheusrules-address-guard.yaml rules are identical"
else
	echo "FAIL PrometheusRule: Helm and monitoring/ guard rules differ:" >&2
	diff <(echo "$helm_rules") <(guard_rules <monitoring/prometheusrules-address-guard.yaml) >&2 || true
	fail=1
fi
expect "PrometheusRule: Prometheus templating survives Helm" '\{\{ \$labels.instance \}\}' "$out"

out=$(render prometheusrules-lbnodeagent.yaml "${rules[@]}" --set Prometheus.lbnodeagent.prometheusRules.addressGuardAlerts=true \
	--set 'Prometheus.lbnodeagent.prometheusRules.rules[0].alert=UserRule' --set 'Prometheus.lbnodeagent.prometheusRules.rules[0].expr=up==0')
expect "PrometheusRule: user rules kept alongside" "alert: UserRule" "$out"
expect "PrometheusRule: guard group alongside user rules" "name: purelb-address-guard" "$out"

refuse "PrometheusRule: no egress alerts by default" "PurelbEgress" "$out"
out=$(render prometheusrules-lbnodeagent.yaml "${rules[@]}" --namespace purelb-system --set Prometheus.lbnodeagent.prometheusRules.egressAlerts=true)
expect "PrometheusRule: egress alerts render with no user rules" "alert: PurelbEgressNoAnnouncer" "$out"
egress_rules() { sed -n '/- alert: PurelbEgressNoAnnouncer/,$p'; }
if diff <(echo "$out" | egress_rules) <(egress_rules <monitoring/prometheusrules-egress.yaml) >/dev/null; then
	echo "ok   PrometheusRule: Helm and monitoring/prometheusrules-egress.yaml rules are identical"
else
	echo "FAIL PrometheusRule: Helm and monitoring/ egress rules differ:" >&2
	diff <(echo "$out" | egress_rules) <(egress_rules <monitoring/prometheusrules-egress.yaml) >&2 || true
	fail=1
fi

refuse "PrometheusRule: no load-balancing alerts by default" "PurelbAllocatorDown" "$out"
out=$(render prometheusrules-lbnodeagent.yaml "${rules[@]}" --namespace purelb-system --set Prometheus.lbnodeagent.prometheusRules.loadBalancingAlerts=true)
expect "PrometheusRule: load-balancing alerts render with no user rules" "alert: PurelbAllocatorDown" "$out"
lb_rules() { sed -n '/- alert: PurelbAllocatorDown/,$p'; }
if diff <(echo "$out" | lb_rules) <(lb_rules <monitoring/prometheusrules-load-balancing.yaml) >/dev/null; then
	echo "ok   PrometheusRule: Helm and monitoring/prometheusrules-load-balancing.yaml rules are identical"
else
	echo "FAIL PrometheusRule: Helm and monitoring/ load-balancing rules differ:" >&2
	diff <(echo "$out" | lb_rules) <(lb_rules <monitoring/prometheusrules-load-balancing.yaml) >&2 || true
	fail=1
fi

# The shipped rules are valid Prometheus rules. CI installs promtool; a
# checkout without it only renders them.
if command -v promtool >/dev/null; then
	for f in monitoring/prometheusrules-address-guard.yaml monitoring/prometheusrules-egress.yaml monitoring/prometheusrules-load-balancing.yaml; do
		if sed -n '/^spec:/,$p' "$f" | sed '1d; s/^  //' | promtool check rules >/dev/null 2>&1; then
			echo "ok   promtool: $f"
		else
			echo "FAIL promtool: $f" >&2
			sed -n '/^spec:/,$p' "$f" | sed '1d; s/^  //' | promtool check rules >&2 || true
			fail=1
		fi
	done
	# The rules' unit tests, against the rules as shipped.
	for t in monitoring/*.test.yaml; do
		tmp=$(mktemp -d)
		rules="$(basename "${t%.test.yaml}").rules.yaml"
		sed -n '/^spec:/,$p' "${t%.test.yaml}.yaml" | sed '1d; s/^  //' >"$tmp/$rules"
		cp "$t" "$tmp/"
		if (cd "$tmp" && promtool test rules "$(basename "$t")" >/dev/null 2>&1); then
			echo "ok   promtool test: $t"
		else
			echo "FAIL promtool test: $t" >&2
			(cd "$tmp" && promtool test rules "$(basename "$t")") >&2 || true
			fail=1
		fi
		rm -- "$tmp/$rules" "$tmp/$(basename "$t")"
		rmdir -- "$tmp"
	done
else
	echo "skip promtool: not installed"
fi

# Health probes. The startupProbe must point at /healthz, never /readyz:
# kubelet RESTARTS the container when a startup probe fails, so a /readyz
# startup probe restarts on readiness conditions too -- which turned a
# legitimate address-guard stand-down into a crash loop on every agent.
# Parsed rather than grepped, so the comments in the templates (which
# mention both paths) cannot satisfy or break these checks.
probe_paths() { # stdin: rendered YAML -> "<container> <probe> <path> <port>" lines
	python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if not d or d.get("kind") not in ("DaemonSet", "Deployment"):
        continue
    for ct in d["spec"]["template"]["spec"]["containers"]:
        for k in ("startupProbe", "livenessProbe", "readinessProbe"):
            pr = ct.get(k)
            if pr:
                print(ct["name"], k, pr["httpGet"]["path"], pr["httpGet"]["port"])
'
}

# no-BGP install: PureLB's own probes are the only health signal there.
out=$(render daemonset.yaml --set gobgp.enabled=false | probe_paths)
expect "DaemonSet: lbnodeagent startupProbe is /healthz (a /readyz one crash-loops a stood-down guard)" "^lbnodeagent startupProbe /healthz 7472$" "$out"
expect "DaemonSet: lbnodeagent livenessProbe is /healthz" "^lbnodeagent livenessProbe /healthz 7472$" "$out"
expect "DaemonSet: lbnodeagent readinessProbe is /readyz" "^lbnodeagent readinessProbe /readyz 7472$" "$out"
refuse "DaemonSet: lbnodeagent startupProbe never /readyz" "^lbnodeagent startupProbe /readyz" "$out"

out=$(render daemonset.yaml | probe_paths)
expect "DaemonSet: k8gobgp keeps its own /readyz startup probe on 7474" "^k8gobgp startupProbe /readyz 7474$" "$out"
expect "DaemonSet: lbnodeagent probes survive alongside the sidecar" "^lbnodeagent startupProbe /healthz 7472$" "$out"

out=$(render deployment.yaml | probe_paths)
expect "Deployment: allocator startupProbe is /healthz" "^allocator startupProbe /healthz 7472$" "$out"
expect "Deployment: allocator readinessProbe is /readyz" "^allocator readinessProbe /readyz 7472$" "$out"
refuse "Deployment: allocator startupProbe never /readyz" "^allocator startupProbe /readyz" "$out"

# Egress: off by default (egress.enabled defaults to false), so a default
# install carries nothing of it; its RBAC renders when enabled. A
# whole-chart render, because `helm template -s` errors on a template that
# renders nothing.
kinds() { python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d:
        print(d["kind"] + "/" + d["metadata"]["name"])'; }
out=$($HELM template t "$CHART" --kube-version 1.31.0 | kinds)
refuse "egress: nothing egress by default" "egress" "$out"
refuse "egress: no purelb-cni by default" "purelb-cni" "$out"
out=$($HELM template t "$CHART" --kube-version 1.31.0 --set egress.enabled=true | kinds)
expect "egress: allocator ClusterRole when enabled" "^ClusterRole/.*:egress:allocator$" "$out"
expect "egress: lbnodeagent ClusterRole when enabled" "^ClusterRole/.*:egress:lbnodeagent$" "$out"
expect "egress: allocator binding when enabled" "^ClusterRoleBinding/.*:egress:allocator$" "$out"
expect "egress: node-label admission policy when enabled" "^ValidatingAdmissionPolicy/.*-egress-node-label$" "$out"
expect "egress: node-label admission policy bound" "^ValidatingAdmissionPolicyBinding/.*-egress-node-label$" "$out"
expect "egress: purelb-cni installer when enabled" "^DaemonSet/purelb-cni$" "$out"
expect "egress: uninstall hook Job when enabled" "^Job/.*-egress-uninstall$" "$out"
expect "egress: uninstall hook ServiceAccount" "^ServiceAccount/.*-egress-uninstall$" "$out"
expect "egress: uninstall hook ClusterRole" "^ClusterRole/.*-egress-uninstall$" "$out"
expect "egress: uninstall hook binding" "^ClusterRoleBinding/.*-egress-uninstall$" "$out"
out=$($HELM template t "$CHART" --kube-version 1.31.0 --set egress.enabled=false | kinds)
refuse "egress: nothing egress with egress.enabled=false" "egress" "$out"
refuse "egress: no purelb-cni with egress.enabled=false" "purelb-cni" "$out"

# purelb-cni (D34): no API credential, the host network, the CNI
# directories from values (k3s's own flannel's here), read-only desired
# state.
out=$(render egress-cni-daemonset.yaml --set egress.enabled=true --set egress.cni.confDir=/var/lib/rancher/k3s/agent/etc/cni/net.d \
	--set egress.cni.binDir=/var/lib/rancher/k3s/data/cni)
expect "purelb-cni: no service account token" "automountServiceAccountToken: false" "$out"
expect "purelb-cni: host network" "hostNetwork: true" "$out"
expect "purelb-cni: installer mode" "^ *- cni-install$" "$out"
expect "purelb-cni: conf dir from values" "path: /var/lib/rancher/k3s/agent/etc/cni/net.d$" "$out"
expect "purelb-cni: bin dir from values" "path: /var/lib/rancher/k3s/data/cni$" "$out"
ro=$(python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d:
        for c in d["spec"]["template"]["spec"]["containers"]:
            for m in c.get("volumeMounts") or []:
                print(m["mountPath"], bool(m.get("readOnly")))' <<<"$out")
expect "purelb-cni: desired state read-only" "^/var/lib/purelb True$" "$ro"
expect "purelb-cni: status writable" "^/run/purelb False$" "$ro"
out=$(render egress-cni-daemonset.yaml --set egress.enabled=true)
expect "purelb-cni: default conf dir" "path: /etc/cni/net.d$" "$out"
expect "purelb-cni: default bin dir" "path: /opt/cni/bin$" "$out"

# The egress pre-delete hook (D26): every object a pre-delete hook, gone
# once it succeeds; the Job runs the hook subcommand once, with the
# timeout from values, and its role only lists and patches.
out=$(render egress-uninstall-hook.yaml --set egress.enabled=true --set egress.uninstallHook.timeout=9m)
hooks=$(python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d:
        a = d["metadata"]["annotations"]
        print(d["kind"], a["helm.sh/hook"], a["helm.sh/hook-delete-policy"])' <<<"$out")
for k in ServiceAccount ClusterRole ClusterRoleBinding Job; do
	expect "uninstall hook: $k is pre-delete" "^$k pre-delete before-hook-creation,hook-succeeded$" "$hooks"
done
expect "uninstall hook: runs egress-uninstall" "^ *- egress-uninstall$" "$out"
expect "uninstall hook: timeout from values" "^ *- --timeout=9m$" "$out"
expect "uninstall hook: runs once" "backoffLimit: 0" "$out"
refuse "uninstall hook: no write beyond patch" "verbs:.*(create|update|delete)" "$out"

# Priority (user decision 2026-11-02): critical with egress unless
# priorityClassName says otherwise, unset without egress.
prio() { grep -E '^ *priorityClassName:' | sed 's/^ *//' || true; }
expect "priority: lbnodeagent system-node-critical with egress" "system-node-critical" "$(render daemonset.yaml --set egress.enabled=true | prio)"
expect "priority: allocator system-cluster-critical with egress" "system-cluster-critical" "$(render deployment.yaml --set egress.enabled=true | prio)"
expect "priority: purelb-cni system-node-critical" "system-node-critical" "$(render egress-cni-daemonset.yaml --set egress.enabled=true | prio)"
for tpl in daemonset.yaml deployment.yaml egress-cni-daemonset.yaml; do
	expect "priority: $tpl takes priorityClassName" "^priorityClassName: site-critical$" \
		"$(render $tpl --set egress.enabled=true --set priorityClassName=site-critical | prio)"
done
for tpl in daemonset.yaml deployment.yaml; do
	refuse "priority: $tpl unset without egress" "priorityClassName" "$(render $tpl --set egress.enabled=false | prio)"
	refuse "priority: $tpl unset by default" "priorityClassName" "$(render $tpl | prio)"
done

# Every container's root filesystem is read-only, as in the kustomize
# manifests; the two drifted apart once (lbnodeagent was writable in Helm).
out=$(render daemonset.yaml --set egress.enabled=true)$'\n'$(render deployment.yaml --set egress.enabled=true)$'\n'$(render egress-cni-daemonset.yaml --set egress.enabled=true)
rofs=$(python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d:
        for c in d["spec"]["template"]["spec"]["containers"]:
            print(c["name"], (c.get("securityContext") or {}).get("readOnlyRootFilesystem"))' <<<"$out")
expect "lbnodeagent root filesystem read-only" "^lbnodeagent True$" "$rofs"
expect "allocator root filesystem read-only" "^allocator True$" "$rofs"
expect "purelb-cni root filesystem read-only" "^install True$" "$rofs"
refuse "no container with a writable root filesystem" " (False|None)$" "$rofs"

# The pin directory (D12): the node's /sys/fs/bpf over the agent's, which
# exists whether or not bpffs is mounted (a hostPath of /sys/fs/bpf/purelb
# kept the agent from starting on a node without bpffs), seeing a bpffs
# mounted later; only with egress, and with or without gobgp.
pins() { python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d:
        s = d["spec"]["template"]["spec"]
        for v in s.get("volumes") or []:
            if "hostPath" in v:
                print("volume", v["name"], v["hostPath"]["path"])
                print("volume-type", v["name"], v["hostPath"].get("type", ""))
        for c in s["containers"]:
            for m in c.get("volumeMounts") or []:
                print("mount", c["name"], m["name"], m["mountPath"])
                if m.get("mountPropagation"):
                    print("propagation", c["name"], m["name"], m["mountPropagation"])'; }
for gobgp in true false; do
	out=$(render daemonset.yaml --set gobgp.enabled=$gobgp --set egress.enabled=true | pins)
	expect "egress (gobgp=$gobgp): pin directory hostPath" "^volume bpf-pins /sys/fs/bpf$" "$out"
	expect "egress (gobgp=$gobgp): pin hostPath must exist, never created" "^volume-type bpf-pins Directory$" "$out"
	expect "egress (gobgp=$gobgp): mounted over /sys/fs/bpf" "^mount lbnodeagent bpf-pins /sys/fs/bpf$" "$out"
	expect "egress (gobgp=$gobgp): a later bpffs mount is seen" "^propagation lbnodeagent bpf-pins HostToContainer$" "$out"
	expect "egress (gobgp=$gobgp): CNI socket hostPath" "^volume run-purelb /run/purelb$" "$out"
	expect "egress (gobgp=$gobgp): CNI socket mounted" "^mount lbnodeagent run-purelb /run/purelb$" "$out"
	expect "egress (gobgp=$gobgp): CNI snapshot hostPath" "^volume var-lib-purelb /var/lib/purelb$" "$out"
	expect "egress (gobgp=$gobgp): CNI snapshot mounted" "^mount lbnodeagent var-lib-purelb /var/lib/purelb$" "$out"
	expect "egress (gobgp=$gobgp): cgroup root hostPath" "^volume host-cgroup /sys/fs/cgroup$" "$out"
	expect "egress (gobgp=$gobgp): cgroup root mounted" "^mount lbnodeagent host-cgroup /host-cgroup$" "$out"
	out=$(render daemonset.yaml --set gobgp.enabled=$gobgp --set egress.enabled=false | pins)
	[ "$out" = "$(render daemonset.yaml --set gobgp.enabled=$gobgp | pins)" ] ||
		{ echo "FAIL default (gobgp=$gobgp): the DaemonSet differs from egress.enabled=false" >&2; fail=1; }
	refuse "no egress (gobgp=$gobgp): no pin directory" "bpf-pins" "$out"
	refuse "no egress (gobgp=$gobgp): no CNI socket directory" "run-purelb" "$out"
	refuse "no egress (gobgp=$gobgp): no CNI snapshot directory" "var-lib-purelb" "$out"
	refuse "no egress (gobgp=$gobgp): no cgroup root" "host-cgroup" "$out"
done

# The Lease FlowSchema is core: it renders whatever egress and gobgp say,
# and names the release namespace's lbnodeagent.
out=$(render flowschema-lbnodeagent-leases.yaml --namespace purelb-test --set egress.enabled=false --set gobgp.enabled=false)
expect "FlowSchema: Lease requests at leader-election" "name: leader-election" "$out"
expect "FlowSchema: matches the release's lbnodeagent" "namespace: purelb-test" "$out"

exit $fail
