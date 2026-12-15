# Copyright 2020-2026 Acnodal Inc.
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

"""Egress: the announcer side (Phase 4) and the pod-node stage (Phase 5).

One flow, which later phases extend inline. What Phase 4 shows without
any egress traffic:

* placement: a local pool's address on its holder's pool interface, as a
  Service address would be, IPv6 deprecated, and on no other node; a
  routed pool's on every egress node's dummy interface, so the router sees
  one equal-cost path per node (D7);
* a placed address removed by something else comes straight back;
* a takeover announces the address from the new holder on the wire;
* a blocked tunnel port is reported on the node, its peers and the
  policies (BPF peer probes);
* a duplicate address is reported and not fought: DAD fails, the kernel
  deletes the address, no announcement claims it, and it comes back once
  the duplicate goes;
* turning egress off removes everything it put on every node, and
  turning it on again rebuilds it.

What Phase 5 shows, with the pod's traffic to the router (the routed
policy, ranked higher, takes the router's own addresses; the local policy
everything else):

* the pod's flows leave from its policy's address, in its node's slice,
  in both families and on both paths, as the router sees them and as the
  flow log writes them;
* another rule using the mark byte moves an unset markField; set
  explicitly, it is reported MarkConflict instead (D18);
* a forward filter dropping the pod's flows is reported ForwardBlocked
  (D25);
* an agent restart repoints the node's slots through the tunnel first, so
  the pod's flows on a local and a routed address keep going (D7);
* a pod gone has its flows reset and its node's slice drained and freed;
* turning egress off resets egress's flows and src_valid_mark.

What Phase 6 shows, with the CNI plugin (D34, D35, design 8.1):

* purelb-cni chains the plugin on every egress node and installs its
  binary; each node says it is programmed, and keeps a snapshot;
* a FailClosed pod starting on a node with no slice of its address waits
  in its ADD, so from its first packet its traffic leaves from the
  address, never the node's; its sandbox is recorded;
* an agent start reports a sandbox with no record, and the next selected
  pod's ADD sends the stage probe, which never reaches the router;
* with no agent answering, the snapshot holds back a FailClosed pod and
  lets an unselected one start;
* the Helm pre-delete hook's subcommand disables egress and waits for
  every node; teardown takes the plugin out of the chain first;
* a node rebooted with a pod that talks from its first moment: the router
  never sees its traffic from the node's address.

What Phase 9 shows, with every usage mode:

* each pool type with each shape (egress only, a Service's separate
  address, PerPod, a Service's shared address), and every family with each
  of those: the router sees the address, in the node's slice where it has
  one; the address is held as its pool type says, counted and logged. An
  external pool announced remotely is on every node's kube-lb0 as a host
  route, a Service's address too, and the router has the route;
* an address an external IPAM gives out twice is reported on both policies,
  and clears once only one has it.

WHAT THIS DOES TO THE CLUSTER (Phase 6 also: moves an agent's socket
aside for a while, runs the uninstall hook's Job with its own
ServiceAccount, and reboots a worker node): egress on every node through the `default`
LBNodeAgent (already so under --egress), with GARP/NA configured so the
takeover can be seen on the wire; any other LBNodeAgent enabling egress
is set aside for the module and put back; two ServiceGroups (.221-.223 /
ee:: and the routed 10.252.0.0/24 / fd00:10:252::/64), a namespace with
one pod and two Egresses. All of it is put back afterwards. The
duplicate-address case puts a macvlan in a network namespace on another
node of the holder's subnet: a host on the same link that egress does not
manage. The Phase 5 cases add nft tables on a node (removed after) and
move the pod between nodes.
"""

from __future__ import annotations

import datetime
import ipaddress
import json
import os
import random
import re
import shlex
import subprocess
import threading
import time
from dataclasses import dataclass
from typing import Callable, Dict, List, Optional, Set, Tuple

import pytest
from kubernetes import client
from kubernetes.client.rest import ApiException
from kubernetes.stream import stream

from purelb_e2e import backend, egress, guard, metrics, nodes, power, topology
from purelb_e2e.cluster import Cluster, utcnow
from purelb_e2e.nodes import Router, ssh
from purelb_e2e.wait import wait_until
from test_ipam_external import IMAGE, PROVIDER, SOCKET, SOCKET_DIR, SOCKET_VOLUME, pool_cidrs, sidecar  # noqa: F401 (fixtures)

pytestmark = pytest.mark.requires("router", "multi-node", "ipv6", "egress", "kernel>=6.6")

NS = "egress-e2e"
LOCAL_SG = "egress-e2e"
ROUTED_SG = "egress-e2e-routed"
CRASH_SG = "egress-e2e-crash"  # a local pool on a subnet of workers (the crash cases)
ROUTED_V4 = ("10.252.0.10-10.252.0.12", "10.252.0.0/24")
ROUTED_V6 = ("fd00:10:252::10-fd00:10:252::12", "fd00:10:252::/64")
GROUP, VERSION = "purelb.io", "v2"
TUNNEL = "purelb-eg0"
NA_SENT = "purelb_lbnodeagent_na_sent_total"
# The GARP/NA sequence's default count (sendAnnouncements).
ANNOUNCEMENTS = 3


@dataclass
class Env:
    sub: topology.Subnet
    v4: str  # the local pool's addresses
    v6: str
    r4: str  # the routed pool's
    r6: str
    # Destinations: the router's own addresses take the routed policy, its
    # address on the local pool's subnet the local one.
    routed_dst4: str
    routed_dst6: str
    local_dst4: str
    local_dst6: str


# ---------------------------------------------------------------- helpers


def node_states(cluster: Cluster) -> Dict[str, dict]:
    objs = cluster.custom.list_cluster_custom_object(GROUP, VERSION, "egressnodestates")
    return {o["metadata"]["name"]: o for o in objs.get("items", [])}


def announcers(cluster: Cluster, address: str) -> List[str]:
    """The nodes listing `address` in status.announcing (D6 acks)."""
    out = []
    for name, ns in node_states(cluster).items():
        if any(a.get("address") == address for a in (ns.get("status") or {}).get("announcing") or []):
            out.append(name)
    return sorted(out)


def node_condition(cluster: Cluster, node: str, typ: str) -> Tuple[str, str, str]:
    st = (node_states(cluster).get(node) or {}).get("status") or {}
    for c in st.get("conditions") or []:
        if c["type"] == typ:
            return c["status"], c.get("reason", ""), c.get("message", "")
    return "", "", ""


def faults(cluster: Cluster, node: str) -> List[Tuple[str, str]]:
    st = (node_states(cluster).get(node) or {}).get("status") or {}
    return [(f["address"], f["reason"]) for f in st.get("addressFaults") or []]


def policy(cluster: Cluster, name: str) -> dict:
    return cluster.custom.get_namespaced_custom_object(GROUP, VERSION, NS, "egresses", name)


def policy_condition(cluster: Cluster, name: str, typ: str) -> Tuple[str, str]:
    for c in (policy(cluster, name).get("status") or {}).get("conditions") or []:
        if c["type"] == typ:
            return c["status"], c.get("reason", "")
    return "", ""


def policy_addresses(cluster: Cluster, name: str) -> Dict[str, str]:
    """family -> address, from the policy's status."""
    st = policy(cluster, name).get("status") or {}
    return {a["family"]: a["address"] for a in st.get("addresses") or []}


def agent_pod(cluster: Cluster, node: str) -> Optional[client.V1Pod]:
    return cluster.pod_on_node(cluster.purelb_namespace, "component=lbnodeagent", node)


def agent_log(cluster: Cluster, node: str, since=None) -> str:  # noqa: ANN001
    """The node's agent log, since `since` or the whole of it."""
    pod = agent_pod(cluster, node)
    if pod is None:
        return ""
    if since is None:
        return cluster.pod_log_text(cluster.purelb_namespace, pod.metadata.name, "lbnodeagent")
    return cluster.pod_logs(cluster.purelb_namespace, pod.metadata.name, since, "lbnodeagent")


def egress_pins(host: str) -> List[str]:
    out = ssh(host, "sudo ls /sys/fs/bpf/purelb 2>/dev/null || true", check=False).split()
    return [p for p in out if not p.startswith("addrguard")]


def apply_agent(cluster: Cluster, on: bool, mark_field: str = "", flow_log: bool = False,
                snapshot_max_age: str = "") -> None:
    """The `default` LBNodeAgent with egress on or off, GARP/NA configured
    and the session's address guard; markField, flowLog and snapshotMaxAge
    as given."""
    local = guard.local_spec({"localInterface": "default", "dummyInterface": "kube-lb0",
                              "garpConfig": {"enabled": True}})
    eg: dict = {"enabled": on}
    if mark_field:
        eg["markField"] = mark_field
    if flow_log:
        eg["flowLog"] = True
    if snapshot_max_age:
        eg["snapshotMaxAge"] = snapshot_max_age
    cluster.apply_cr({
        "apiVersion": "purelb.io/v2", "kind": "LBNodeAgent",
        "metadata": {"name": "default", "namespace": cluster.purelb_namespace},
        "spec": {"local": local, "egress": eg},
    })


def all_capable(cluster: Cluster, node_ips: Dict[str, str]) -> bool:
    caps = egress.capable_nodes(cluster)
    return all(caps.get(n) for n in node_ips)


def sg_body(name: str, spec: dict) -> dict:
    return {"apiVersion": "purelb.io/v2", "kind": "ServiceGroup",
            "metadata": {"name": name, "namespace": "purelb-system"},
            "spec": {**spec, "egress": {"allowed": True, "affinityModes": ["Hash"], "sliceSize": 4096}}}


def egress_body(name: str, group: str, cidrs: List[str], priority: int = 0) -> dict:
    return {"apiVersion": "purelb.io/v2", "kind": "Egress", "metadata": {"name": name, "namespace": NS},
            "spec": {"serviceGroup": group, "podSelector": {"matchLabels": {"app": "egress-e2e"}},
                     "priority": priority, "destinations": {"include": [{"cidrs": cidrs}]}}}


def router_addresses(router: Router, iface: Optional[str] = None) -> Tuple[str, str]:
    """The router's IPv4 and a global IPv6 address on `iface`, or on the
    interface holding its management address."""
    for line in ssh(router.host, "ip -br addr show").splitlines():
        parts = line.split()
        if len(parts) < 3:
            continue
        addrs = parts[2:]
        if (iface and parts[0].split("@")[0] != iface) or (not iface and f"{router.host}/" not in " ".join(addrs)):
            continue
        v4 = next(a.split("/")[0] for a in addrs if "." in a)
        v6 = sorted((a.split("/")[0] for a in addrs if ":" in a and a.endswith("/64") and not a.startswith("fe80")),
                    key=len)
        return v4, v6[0]
    raise AssertionError(f"no router addresses on {iface or router.host}")


def on_ebpf_stage(cluster: Cluster, node: str) -> bool:
    """The node runs the eBPF pod stage (design 6.1, 6.4)."""
    st = ((node_states(cluster).get(node) or {}).get("status") or {}).get("capability") or {}
    return st.get("podNodeStage") == "EBPF"


def client_pod(cluster: Cluster) -> client.V1Pod:
    """The test pod, once its Deployment's rollout is complete: the one
    pod, Running. A pod picked mid-rollout is the old one, about to go."""
    def ready():  # noqa: ANN202
        d = cluster.apps.read_namespaced_deployment("egress-e2e", NS)
        st = d.status
        if (st.observed_generation or 0) < d.metadata.generation or st.updated_replicas != 1 or \
                st.replicas != 1 or st.available_replicas != 1:
            return None
        pods = cluster.core.list_namespaced_pod(NS, label_selector="app=egress-e2e").items
        if len(pods) != 1:
            return None
        p = pods[0]
        if p.status.phase == "Running" and p.metadata.deletion_timestamp is None and p.status.pod_ip:
            return p
        return None
    return wait_until(ready, timeout=180, description="the egress-e2e rollout complete, its pod running")


def pod_exec(cluster: Cluster, pod: str, command: str, timeout: int = 60) -> str:
    """Run `command` (sh) in the test pod, returning its output. On an API
    client of its own: stream() swaps its client's request function while
    it runs, which breaks every other call made on that client meanwhile."""
    own = client.CoreV1Api(client.ApiClient(cluster.core.api_client.configuration))
    return stream(own.connect_get_namespaced_pod_exec, pod, NS, command=["sh", "-c", command],
                  stderr=True, stdin=False, stdout=True, tty=False, _request_timeout=timeout)


def in_background(fn: Callable[[], str], wait: float = 300) -> Callable[[], str]:
    """Run fn on a thread; the returned call waits up to `wait` seconds for
    its result ("" if there is none by then)."""
    out: List[str] = []
    t = threading.Thread(target=lambda: out.append(fn()), daemon=True)
    t.start()

    def result() -> str:
        t.join(timeout=wait)
        return out[0] if out else ""
    return result


# A TCP connection from the pod; its SYN is what the router captures.
CONNECT = ("python3 -c \"import socket,sys; a=sys.argv[1]; "
           "s=socket.socket(socket.AF_INET6 if ':' in a else socket.AF_INET); s.settimeout(3); "
           "s.connect((a, 22)); s.recv(8); s.close()\" {}")
# The same from source port {1}, so an untranslated SYN can be told apart.
CONNECT_PORT = ("python3 -c \"import socket,sys; a=sys.argv[1]; "
                "s=socket.socket(socket.AF_INET6 if ':' in a else socket.AF_INET); s.settimeout(3); "
                "s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(('', int(sys.argv[2]))); "
                "s.connect((a, 22)); s.recv(8); s.close()\" {0} {1}")
USAGE_PORT = 47100  # the usage-mode case's first source port


def ping_lost(output: str) -> int:
    """Packets a ping summary says were lost."""
    m = re.search(r"(\d+) packets transmitted, (\d+) (?:packets )?received", output)
    assert m, f"no ping summary in: {output[-300:]}"
    return int(m.group(1)) - int(m.group(2))


def ping_gaps(output: str) -> List[Tuple[int, int]]:
    """The runs of sequence numbers a ping got no reply to."""
    got = {int(x) for x in re.findall(r"seq=(\d+)", output)}
    sent = int(re.search(r"(\d+) packets transmitted", output).group(1))
    gaps: List[Tuple[int, int]] = []
    for i in range(sent):
        if i in got:
            continue
        if gaps and gaps[-1][1] == i - 1:
            gaps[-1] = (gaps[-1][0], i)
        else:
            gaps.append((i, i))
    return gaps


def router_syns(lines: List[str]) -> List[Tuple[str, int, str]]:
    """(source, port, destination) of each SYN to port 22 a router capture
    shows, IPv4 and IPv6."""
    out = []
    for ln in lines:
        # With -e the IP / IP6 keyword may not precede the addresses.
        m = re.search(r" (\S+)\.(\d+) > (\S+)\.22: Flags \[S\],", ln)
        if m:
            out.append((m.group(1), int(m.group(2)), m.group(3)))
    return out


def node_slice(cluster: Cluster, node: str, address: str) -> Optional[dict]:
    """The node's Active slice of `address`, from its EgressNodeState spec."""
    ns = node_states(cluster).get(node) or {}
    for sl in (ns.get("spec") or {}).get("slices") or []:
        if sl.get("address") == address and sl.get("state") == "Active":
            return sl
    return None


def follow_log(cluster: Cluster, node: str) -> Callable[[], str]:
    """Follow the node's agent log from now until its pod ends; the call
    returns what was read."""
    pod = agent_pod(cluster, node)

    def read() -> str:
        resp = cluster.core.read_namespaced_pod_log(pod.metadata.name, cluster.purelb_namespace, container="lbnodeagent",
                                                    follow=True, since_seconds=5, _preload_content=False)
        return b"".join(resp.stream()).decode(errors="replace")
    return in_background(read)


def flow_lines(log: str) -> List[dict]:
    """The flow log's lines in an agent log."""
    out = []
    for ln in log.splitlines():
        if '"op":"egressFlow"' in ln and '"egress flow"' in ln:
            out.append(json.loads(ln))
    return out


def pin_pod(cluster: Cluster, node: str = "", avoid: str = "") -> None:
    """Move the test pod onto `node`, or off `avoid`, or let it go anywhere."""
    expr = []
    if node:
        expr = [{"key": "kubernetes.io/hostname", "operator": "In", "values": [node]}]
    elif avoid:
        expr = [{"key": "kubernetes.io/hostname", "operator": "NotIn", "values": [avoid]}]
    affinity = {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {
        "nodeSelectorTerms": [{"matchExpressions": expr}]}}} if expr else None
    cluster.apps.patch_namespaced_deployment("egress-e2e", NS, {"spec": {"template": {"spec": {"affinity": affinity}}}})


CNI_CONF, CNI_BIN, PLUGIN = "/etc/cni/net.d", "/opt/cni/bin", "purelb-egress"
RECORDS = "/run/purelb/sandboxes"
UNRECORDED = "EgressSandboxUnrecorded"

# A pod that tries a TCP connection to argv[1] port 22 every 0.2 s from
# the moment it starts: its first packets are what the router sees.
TALK = ("import socket,sys,time\na=sys.argv[1]\nwhile True:\n"
        " s=socket.socket(socket.AF_INET6 if ':' in a else socket.AF_INET)\n s.settimeout(1)\n"
        " try: s.connect((a,22))\n except Exception: pass\n s.close()\n time.sleep(0.2)")


def cni_chain(host: str) -> Tuple[str, List[str]]:
    """The node's primary CNI configuration (libcni's: the lexically first
    .conf, .conflist or .json) and its chain's plugin types."""
    names = sorted(n for n in ssh(host, f"sudo ls {CNI_CONF}").split()
                   if n.endswith((".conf", ".conflist", ".json")))
    assert names, f"{host}: no CNI configuration"
    conf = json.loads(ssh(host, f"sudo cat {CNI_CONF}/{names[0]}"))
    return names[0], [p.get("type", "") for p in conf.get("plugins", [conf])]


def has_plugin_binary(host: str) -> bool:
    return ssh(host, f"sudo test -x {CNI_BIN}/{PLUGIN} && echo yes || true", check=False).strip() == "yes"


def cni_log(cluster: Cluster, node: str, since) -> str:  # noqa: ANN001
    """The node's purelb-cni log since `since`."""
    pod = cluster.pod_on_node(cluster.purelb_namespace, "component=purelb-cni", node)
    return cluster.pod_logs(cluster.purelb_namespace, pod.metadata.name, since, "install") if pod else ""


def cni_restarts(cluster: Cluster, node_ips: Dict[str, str]) -> Dict[str, int]:
    """purelb-cni's container restarts per node."""
    return {node: cluster.pod_on_node(cluster.purelb_namespace, "component=purelb-cni", node)
            .status.container_statuses[0].restart_count for node in node_ips}


def node_json(host: str, path: str) -> Optional[dict]:
    """A JSON file on the node, None when it isn't there."""
    out = ssh(host, f"sudo cat {path} 2>/dev/null || true", check=False).strip()
    return json.loads(out) if out else None


def records_of(host: str, pod: str) -> List[str]:
    """The plugin's sandbox records on the node naming `pod` (a DNS label,
    so safe unquoted; the directory is root's)."""
    return ssh(host, f"sudo sh -c 'grep -l -F {pod} {RECORDS}/* 2>/dev/null' || true", check=False).split()


def unrecorded_events(cluster: Cluster, namespace: str, pod: str) -> List[client.CoreV1Event]:
    return cluster.core.list_namespaced_event(
        namespace, field_selector=f"involvedObject.name={pod},reason={UNRECORDED}").items


def talker(cluster: Cluster, name: str, namespace: str, node: str, dst: str, labels: Dict[str, str],
           tolerate: str = "") -> None:
    """A pod on `node` connecting to dst from its first moment (TALK),
    tolerating the control plane's taint and `tolerate`'s, if given."""
    keys = ["node-role.kubernetes.io/control-plane"] + ([tolerate] if tolerate else [])
    cluster.core.create_namespaced_pod(namespace, {
        "apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "labels": labels},
        "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": node},
                 "tolerations": [{"key": k, "operator": "Exists", "effect": "NoSchedule"} for k in keys],
                 "containers": [{"name": "c", "image": backend.IMAGE, "command": ["python3", "-c", TALK, dst]}]}})


def running(cluster: Cluster, namespace: str, name: str) -> Optional[client.V1Pod]:
    try:
        p = cluster.core.read_namespaced_pod(name, namespace)
    except ApiException as exc:
        if exc.status == 404:
            return None
        raise
    return p if p.status.phase == "Running" and p.status.pod_ip else None


def delete_pod_now(cluster: Cluster, namespace: str, name: str) -> None:
    try:
        cluster.core.delete_namespaced_pod(name, namespace, grace_period_seconds=0)
    except ApiException as exc:
        if exc.status != 404:
            raise
    wait_until(lambda: running(cluster, namespace, name) is None and not any(
        p.metadata.name == name for p in cluster.core.list_namespaced_pod(namespace).items),
        timeout=120, description=f"pod {namespace}/{name} gone")


_GO_UNITS = {"h": 3600.0, "m": 60.0, "s": 1.0, "ms": 1e-3, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}


def go_seconds(d: str) -> float:
    """A Go time.Duration's String(), in seconds."""
    parts = re.findall(r"([0-9.]+)(h|ms|m|s|µs|us|ns)", d)
    assert parts, f"not a Go duration: {d!r}"
    return sum(float(v) * _GO_UNITS[u] for v, u in parts)


def utcparse(stamp: str) -> float:
    """A Go time.Time's JSON (RFC 3339, nanoseconds) as a Unix time."""
    import datetime as _dt
    return _dt.datetime.fromisoformat(stamp.replace("Z", "+00:00")).timestamp()


def my_address(host: str) -> str:
    """This host's source address toward `host` (the harness's own ssh)."""
    out = subprocess.run(["ip", "route", "get", host], capture_output=True, text=True, check=True).stdout  # noqa: S603,S607
    return re.search(r" src (\S+)", out).group(1)


def run_uninstall_hook(cluster: Cluster, image: str, timeout: str = "3m") -> str:
    """The Helm pre-delete hook as the chart has it (D26): its own
    ServiceAccount, a ClusterRole listing and patching only, and a Job
    running `lbnodeagent egress-uninstall`; returns the Job's log once it
    succeeds. Everything it creates is removed."""
    name, ns = "egress-e2e-uninstall", cluster.purelb_namespace
    rbac, batch = client.RbacAuthorizationV1Api(), client.BatchV1Api()
    cluster.core.create_namespaced_service_account(ns, {"metadata": {"name": name}})
    rbac.create_cluster_role({"metadata": {"name": name}, "rules": [
        {"apiGroups": ["purelb.io"], "resources": ["lbnodeagents"], "verbs": ["list", "patch"]},
        {"apiGroups": ["purelb.io"], "resources": ["egressnodestates"], "verbs": ["list"]}]})
    rbac.create_cluster_role_binding({"metadata": {"name": name},
                                      "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": name},
                                      "subjects": [{"kind": "ServiceAccount", "name": name, "namespace": ns}]})
    try:
        batch.create_namespaced_job(ns, {"metadata": {"name": name}, "spec": {"backoffLimit": 0, "template": {"spec": {
            "serviceAccountName": name, "restartPolicy": "Never",
            "containers": [{"name": "uninstall", "image": image, "imagePullPolicy": "Always",
                            "args": ["egress-uninstall", f"--timeout={timeout}"],
                            "securityContext": {"allowPrivilegeEscalation": False, "capabilities": {"drop": ["ALL"]},
                                                "readOnlyRootFilesystem": True, "runAsNonRoot": True, "runAsUser": 65534}}]}}}})

        def finished():  # noqa: ANN202
            st = batch.read_namespaced_job(name, ns).status
            if st.failed:
                raise AssertionError("the uninstall hook's Job failed")
            return st.succeeded
        wait_until(finished, timeout=300, interval=3, description="the uninstall hook's Job")
        pod = cluster.core.list_namespaced_pod(ns, label_selector=f"job-name={name}").items[0]
        return cluster.pod_log_text(ns, pod.metadata.name, "uninstall")
    finally:
        batch.delete_namespaced_job(name, ns, propagation_policy="Foreground")
        rbac.delete_cluster_role_binding(name)
        rbac.delete_cluster_role(name)
        cluster.core.delete_namespaced_service_account(name, ns)


# Faults (Phase 9 step 4): a load of long-lived flows, from the pod to an
# echo server on the router, measured on both ends of one clock (the pod's).
ECHO_PORT = 18090  # the first load's; each takes the next, so one left
# running by a failed case never answers another; each run starts at its own
# offset, as a failed run's server outlives it (secs + 30) and holds its port.
_ECHO_PORTS = iter(range(ECHO_PORT + random.randrange(0, 1000) * 10, ECHO_PORT + 11000))

# On the router: echoes UDP datagrams and TCP bytes on port argv[1], on each
# of its addresses argv[2:], until `timeout` stops it. Bound to each address,
# so a reply leaves from the address the probe went to: the router has
# several, and one bound to 0.0.0.0 would answer from the one its route
# picks, which the pod's connected socket (and its NAT) don't take.
ECHO = """
import socket, sys, threading
port, addrs = int(sys.argv[1]), sys.argv[2:]
def sock(fam, addr, typ):
    s = socket.socket(fam, typ)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind((addr, port))
    if typ == socket.SOCK_STREAM:
        s.listen(128)
    return s
def udp(s):
    while True:
        d, a = s.recvfrom(64)
        s.sendto(d, a)
def conn(c):
    with c:
        while True:
            d = c.recv(64)
            if not d:
                return
            c.sendall(d)
def tcp(s):
    while True:
        c, _ = s.accept()
        threading.Thread(target=conn, args=(c,), daemon=True).start()
fams = [(socket.AF_INET6 if ":" in a else socket.AF_INET, a) for a in addrs]
socks = [(f, sock(*fa, typ)) for f, typ in ((udp, socket.SOCK_DGRAM), (tcp, socket.SOCK_STREAM)) for fa in fams]
print("serving", flush=True)
ts = [threading.Thread(target=f, args=(s,), daemon=True) for f, s in socks]
[t.start() for t in ts]
[t.join() for t in ts]
"""

# In the pod: for each destination, `n` UDP flows (each its own source
# port, so the router's ECMP spreads their replies over the advertisers)
# sending a sequence number every 0.2 s, and 4 TCP connections sending a
# byte every 0.5 s, for `secs`. Prints one JSON line: per destination, the
# sequence numbers each UDP flow got back, and per TCP connection its error,
# longest silence and last echo (seconds from the start).
LOAD = """
import json, socket, sys, threading, time
secs, port, n = float(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3])
dsts = sys.argv[4:]
t0 = time.time()
end = t0 + secs
out = {"start": t0, "udp": {}, "tcp": {}}
def fam(a):
    return socket.AF_INET6 if ":" in a else socket.AF_INET
def udp(d, got):
    s = socket.socket(fam(d), socket.SOCK_DGRAM)
    s.connect((d, port))
    s.settimeout(0.5)
    def rx():
        while time.time() < end + 2:
            try:
                got.add(int(s.recv(64)))
            except (OSError, ValueError):
                pass
    threading.Thread(target=rx, daemon=True).start()
    seq = 0
    while t0 + seq * 0.2 < end:
        time.sleep(max(0.0, t0 + seq * 0.2 - time.time()))
        try:
            s.send(str(seq).encode())
        except OSError:
            pass
        seq += 1
    time.sleep(2)
def tcp(d, r):
    last, gap = time.time(), 0.0
    try:
        s = socket.create_connection((d, port), timeout=5)
        s.settimeout(None)
        def tx():
            while time.time() < end:
                try:
                    s.sendall(b"x")
                except OSError:
                    return
                time.sleep(0.5)
        threading.Thread(target=tx, daemon=True).start()
        s.settimeout(1)
        while time.time() < end:
            try:
                d_ = s.recv(64)
            except socket.timeout:
                continue
            if not d_:
                raise OSError("closed by the peer")
            now = time.time()
            gap, last = max(gap, now - last), now
        s.close()
    except OSError as e:
        r["err"] = repr(e)
    r["gap"], r["last"] = round(gap, 2), round(last - t0, 2)
threads = []
for d in dsts:
    out["udp"][d] = [set() for _ in range(n)]
    out["tcp"][d] = [{"err": None} for _ in range(4)]
    threads += [threading.Thread(target=udp, args=(d, g)) for g in out["udp"][d]]
    threads += [threading.Thread(target=tcp, args=(d, r)) for r in out["tcp"][d]]
[t.start() for t in threads]
[t.join() for t in threads]
out["sent"] = int(secs / 0.2)
out["udp"] = {d: [sorted(g) for g in v] for d, v in out["udp"].items()}
print("LOAD " + json.dumps(out))
"""


@dataclass
class Load:
    start: float
    sent: int
    udp: Dict[str, List[List[int]]]
    tcp: Dict[str, List[dict]]

    def runs(self, dst: str) -> List[List[float]]:
        """Per UDP flow to dst, its runs of lost probes in seconds."""
        out = []
        for got in self.udp[dst]:
            have, runs, run = set(got), [], 0
            for i in range(self.sent + 1):
                if i < self.sent and i not in have:
                    run += 1
                elif run:
                    runs.append(round(run * 0.2, 1))
                    run = 0
            out.append(runs)
        return out

    def gaps(self, dst: str) -> List[float]:
        """Per UDP flow to dst, its longest run of lost probes in seconds."""
        return [max(r, default=0.0) for r in self.runs(dst)]

    def assert_tcp_survived(self, dst: str, secs: float) -> None:
        for i, r in enumerate(self.tcp[dst]):
            assert r["err"] is None, f"{dst}: TCP connection {i} broke: {r}"
            assert r["last"] >= secs - 3, f"{dst}: TCP connection {i} stopped echoing at {r['last']} s of {secs}: {r}"


def talk_filter(router: Router, dst: str) -> str:
    """A capture filter for the TALK pods' SYNs to dst, leaving out the
    harness's own ssh to the router (dst is the router's address)."""
    return f"tcp dst port 22 and dst host {dst} and not src host {my_address(router.host)}"


def run_load(cluster: Cluster, router: Router, pod: str, dsts: List[str], secs: int, n: int = 8):
    """Start the echo server and the pod's load; the returned call waits for
    the load and returns it (a Load)."""
    port = next(_ECHO_PORTS)
    server = in_background(lambda: ssh(
        router.host, f"timeout {secs + 30} python3 - {port} {' '.join(dsts)} 2>&1 <<'PY'\n{ECHO}\nPY",
        timeout=secs + 60, check=False), wait=secs + 90)
    time.sleep(3)
    cmd = f"python3 -c {shlex.quote(LOAD)} {secs} {port} {n} {' '.join(dsts)}"
    load = in_background(lambda: pod_exec(cluster, pod, cmd, timeout=secs + 60), wait=secs + 90)

    def result() -> Load:
        out = load()
        served = server()
        assert served.startswith("serving") and "Traceback" not in served, f"the router's echo server: {served[-1000:]}"
        line = next((ln for ln in out.splitlines() if ln.startswith("LOAD ")), None)
        assert line, f"the load printed no result: {out[-2000:]}"
        o = json.loads(line[5:])
        return Load(start=o["start"], sent=o["sent"], udp=o["udp"], tcp=o["tcp"])
    result.port = port  # the echo port, for a capture of the load's packets
    return result


def leak_filter(port: int, addrs: List[str]) -> str:
    """A capture filter for packets to `port` that left from none of
    `addrs` (the pod's egress addresses): untranslated, or rewritten to
    the node's address by the CNI's masquerade."""
    src = " or ".join(f"src host {a}" for a in addrs)
    return f"(tcp or udp) and dst port {port} and not ({src})"


# A datagram every 5 ms to each of argv[3:] at port argv[2], for argv[1]
# seconds: dense enough that a window of a few tens of milliseconds in
# which the pod's packets leave untranslated always holds some.
FLOOD = ("import socket,sys,time\nend=time.time()+float(sys.argv[1])\nport=int(sys.argv[2])\n"
         "ss=[(socket.socket(socket.AF_INET6 if ':' in d else socket.AF_INET, socket.SOCK_DGRAM),d) for d in sys.argv[3:]]\n"
         "i=0\nwhile time.time()<end:\n for s,d in ss:\n  try: s.sendto(b'x',(d,port))\n  except OSError: pass\n"
         " i+=1\n time.sleep(0.005)\nprint('sent',i)")


def control_plane(cluster: Cluster) -> Set[str]:
    """The nodes that run the control plane (disruptive cases leave them alone)."""
    return {nd.metadata.name for nd in cluster.nodes()
            if "node-role.kubernetes.io/control-plane" in (nd.metadata.labels or {})}


def worker_subnet(topo: topology.Topology, cluster: Cluster) -> Optional[topology.Subnet]:
    """A subnet with IPv6 and at least two nodes that don't run the control
    plane: a holder there can be crashed and another can take over."""
    cp = control_plane(cluster)
    return next((s for s in topo.subnets if s.v6 and len([n for n in s.nodes if n not in cp]) >= 2), None)


def bgp_configs(cluster: Cluster) -> List[dict]:
    return cluster.custom.list_namespaced_custom_object("bgp.purelb.io", "v1", cluster.purelb_namespace,
                                                        "configs")["items"]


def router_bfd_up(router: Router) -> Dict[str, bool]:
    """The router's BFD peers: address -> up."""
    peers = router.vtysh_json("show bfd peers")
    return {p["peer"]: p.get("status") == "up" for p in (peers if isinstance(peers, list) else [])}


# ---------------------------------------------------------------- fixture


@pytest.fixture(scope="module")
def env(request: pytest.FixtureRequest, cluster: Cluster, topo: topology.Topology, node_ips: Dict[str, str],
        router: Router, lbnodeagent: str, kube_context: str):
    sub = next((s for s in topo.subnets if len(s.nodes) >= 2 and s.v6), None)
    if sub is None:
        pytest.skip("needs a subnet with two nodes and IPv6")
    # Another LBNodeAgent enabling egress would keep it on, and its own
    # settings, on its nodes: set aside for the module.
    aside = [a for a in cluster.list_crs("lbnodeagent")
             if a["metadata"]["name"] != "default" and ((a.get("spec") or {}).get("egress") or {}).get("enabled")]
    for a in aside:
        cluster.delete_cr("lbnodeagent", a["metadata"]["name"])

    def put_back() -> None:
        for a in aside:
            cluster.apply_cr({"apiVersion": a["apiVersion"], "kind": a["kind"],
                              "metadata": {"name": a["metadata"]["name"], "namespace": a["metadata"]["namespace"],
                                           "labels": a["metadata"].get("labels") or {}},
                              "spec": a["spec"]})
    request.addfinalizer(put_back)
    apply_agent(cluster, True)
    wait_until(lambda: all_capable(cluster, node_ips), timeout=180, description="egress up on every node")
    # purelb-cni answers within its poll, a few seconds after the session starts.
    wait_until(lambda: all(node_condition(cluster, n, "DatapathCompatible")[0] == "True" for n in node_ips), timeout=60,
               description="the plugin chained on every node")

    cluster.apply_cr(sg_body(LOCAL_SG, {"local": {
        "v4pool": {"name": "egress", "pool": sub.egress_pool, "subnet": sub.v4, "aggregation": "default"},
        "v6pool": {"name": "egress6", "pool": sub.egress_pool_v6, "subnet": sub.v6, "aggregation": "default"}}}))
    cluster.apply_cr(sg_body(ROUTED_SG, {"remote": {
        "v4pool": {"name": "routed4", "pool": ROUTED_V4[0], "subnet": ROUTED_V4[1], "aggregation": "/32"},
        "v6pool": {"name": "routed6", "pool": ROUTED_V6[0], "subnet": ROUTED_V6[1], "aggregation": "default"}}}))

    def terminating() -> bool:
        """An earlier run's namespace, still being deleted: nothing can be
        created in it until it is gone."""
        try:
            return cluster.core.read_namespace(NS).metadata.deletion_timestamp is not None
        except ApiException as exc:
            if exc.status == 404:
                return False
            raise
    wait_until(lambda: not terminating(), timeout=300, interval=2, description=f"namespace {NS} from an earlier run gone")
    try:
        cluster.core.create_namespace(client.V1Namespace(metadata=client.V1ObjectMeta(name=NS)))
    except ApiException as exc:
        if exc.status != 409:
            raise
    cluster.apps.create_namespaced_deployment(NS, {
        "apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "egress-e2e"},
        "spec": {"replicas": 1, "selector": {"matchLabels": {"app": "egress-e2e"}},
                 "template": {"metadata": {"labels": {"app": "egress-e2e"}},
                              "spec": {"terminationGracePeriodSeconds": 1, "containers": [{
                                  "name": "c", "image": backend.IMAGE, "command": ["sleep", "infinity"]}],
                                  # So a case can place it on any node, the
                                  # control plane's too.
                                  "tolerations": [{"key": "node-role.kubernetes.io/control-plane",
                                                   "operator": "Exists", "effect": "NoSchedule"}]}}}})
    routed_dst4, routed_dst6 = router_addresses(router)
    local_dst4, local_dst6 = router_addresses(router, router.interface_for_subnet(sub.v4.split("/")[0]))
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses",
                                                   egress_body("local", LOCAL_SG, ["0.0.0.0/0", "::/0"]))
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", egress_body(
        "routed", ROUTED_SG, [f"{routed_dst4}/32", f"{routed_dst6}/128"], priority=10))

    local = wait_until(lambda: (lambda a: a if len(a) == 2 else None)(policy_addresses(cluster, "local")),
                       timeout=120, description="the local policy's two addresses")
    routed = wait_until(lambda: (lambda a: a if len(a) == 2 else None)(policy_addresses(cluster, "routed")),
                        timeout=120, description="the routed policy's two addresses")
    e = Env(sub=sub, v4=local["IPv4"], v6=local["IPv6"], r4=routed["IPv4"], r6=routed["IPv6"],
            routed_dst4=routed_dst4, routed_dst6=routed_dst6, local_dst4=local_dst4, local_dst6=local_dst6)
    for a in (e.v4, e.v6):
        wait_until(lambda a=a: len(announcers(cluster, a)) == 1, timeout=120, description=f"one holder of {a}")
    for a in (e.r4, e.r6):
        wait_until(lambda a=a: len(announcers(cluster, a)) == len(node_ips), timeout=120,
                   description=f"every node advertising {a}")
    yield e

    # Every Egress in the namespace: the fault cases add their own.
    for name in [o["metadata"]["name"] for o in cluster.custom.list_namespaced_custom_object(
            GROUP, VERSION, NS, "egresses")["items"]]:
        try:
            cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", name)
        except ApiException as exc:
            if exc.status != 404:
                raise
    # The finalizer lets go once the policy's slices have drained, which
    # takes up to 5 minutes (design 5.6), and the pod's are Draining here.
    wait_until(lambda: not cluster.custom.list_namespaced_custom_object(GROUP, VERSION, NS, "egresses")["items"],
               timeout=420, interval=5, description="the Egresses gone (finalizers, after the drains)")
    # The two policies' addresses are quarantined now (the groups keep the
    # default releaseQuarantine, 1h): kubectl purelb egress
    # release-quarantine frees them at once, and the allocator says so.
    # A failure here is raised after the rest of the teardown has run.
    quarantine_error: Optional[BaseException] = None
    try:
        addrs = [e.v4, e.v6, e.r4, e.r6]

        def quarantined() -> Set[str]:
            return {ep["spec"]["address"] for ep in cluster.custom.list_namespaced_custom_object(
                GROUP, VERSION, cluster.purelb_namespace, "egressendpoints")["items"]
                if ep["spec"].get("state") == "Quarantined"}
        wait_until(lambda: set(addrs) <= quarantined(), timeout=60, interval=2,
                   description=f"{addrs} quarantined once their policies are gone")
        since = utcnow()
        out = guard.plugin_run(kube_context, "egress", "release-quarantine", *addrs, timeout=120)
        for a in addrs:
            assert f"  {a}: released at " in out, f"{a}:\n{out}"
        assert not set(addrs) & quarantined(), f"still quarantined: {set(addrs) & quarantined()}"
        logs = "".join(cluster.component_logs("allocator", since).values())
        for a in addrs:
            assert re.search(rf'"address":"{re.escape(a)}".*"msg":"quarantine ended; address released"', logs), \
                f"the allocator didn't log {a}'s release"
    except Exception as exc:  # noqa: BLE001 - raised below, after the teardown
        quarantine_error = exc
    cluster.core.delete_namespace(NS)
    cluster.delete_cr("servicegroup", LOCAL_SG)
    cluster.delete_cr("servicegroup", ROUTED_SG)
    if any(g["metadata"]["name"] == CRASH_SG for g in cluster.list_crs("servicegroup")):
        cluster.delete_cr("servicegroup", CRASH_SG)
    # The default agent as the session has it.
    local_spec = guard.local_spec({"localInterface": "default", "dummyInterface": "kube-lb0"})
    spec = {"local": local_spec, **({"egress": {"enabled": True}} if egress.enabled() else {})}
    with egress.suspended():
        cluster.apply_cr({"apiVersion": "purelb.io/v2", "kind": "LBNodeAgent",
                          "metadata": {"name": "default", "namespace": cluster.purelb_namespace}, "spec": spec})
    if quarantine_error is not None:
        raise quarantine_error


def conditions_summary(cluster: Cluster) -> str:
    """Every node's False conditions and faults, for a failure message."""
    out = []
    for name, ns in sorted(node_states(cluster).items()):
        st = ns.get("status") or {}
        bad = [f"{c['type']}={c.get('reason')}: {c.get('message', '')}" for c in st.get("conditions") or []
               if c["status"] != "True"]
        out.append(f"{name}: {bad} faults={st.get('addressFaults')}")
    return "\n  ".join(out)


def wait_nodes(cluster: Cluster, pred, timeout: float, description: str) -> None:  # noqa: ANN001
    """wait_until, failing with every node's conditions."""
    try:
        wait_until(pred, timeout=timeout, interval=2, description=description)
    except Exception as exc:
        raise AssertionError(f"{exc}\n  {conditions_summary(cluster)}") from None


def holder(cluster: Cluster, address: str) -> str:
    got = announcers(cluster, address)
    assert len(got) == 1, f"{address}: one holder, got {got}"
    return got[0]


# ---------------------------------------------------------------- tests


def test_local_addresses_placed_on_the_holder(cluster: Cluster, node_ips: Dict[str, str], env: Env, log_window) -> None:
    """A local pool's addresses are on their holder's pool interface as a
    Service address would be (finite lifetime, noprefixroute; IPv6
    deprecated, never a source) and on no other node; the holder's
    conditions are all True and it logged the placement."""
    for addr in (env.v4, env.v6):
        h = holder(cluster, addr)
        assert nodes.nodes_with_address(node_ips, addr) == [h], f"{addr} only on its holder"
        d = nodes.address_detail(node_ips[h], addr)
        assert d is not None and not d.permanent, f"{addr}: a renewed, finite lifetime"
        assert d.has_flag("noprefixroute")
        if ":" in addr:
            assert d.has_flag("deprecated"), "an IPv6 egress address is never a source"
        for typ in ("DatapathReady", "DatapathCompatible", "UnderlayEncrypted", "TunnelPeersReachable", "ForwardPath"):
            status, reason, msg = node_condition(cluster, h, typ)
            if typ == "DatapathReady" and reason == "ArpAnnounce":
                continue  # a host setting the agent reports, not one it makes (design 6.9)
            assert status == "True", f"{h} {typ}: {reason} {msg}"
    log = agent_log(cluster, holder(cluster, env.v4))
    assert f'"ip":"{env.v4}"' in log and '"op":"placeEgress"' in log, "the holder logged the placement"


def test_routed_addresses_one_path_per_node(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env) -> None:
    """Every egress node advertises a routed address (D7): host-route mode
    for IPv4 (/32), aggregate mode for IPv6 (the pool's /64), each on the
    dummy interface, and the router has one equal-cost path per node."""
    for n, ip in node_ips.items():
        d4, d6 = nodes.address_detail(ip, env.r4), nodes.address_detail(ip, env.r6)
        assert d4 is not None and d4.interface == "kube-lb0" and d4.cidr.endswith("/32"), n
        assert d6 is not None and d6.interface == "kube-lb0" and d6.cidr.endswith("/64"), n
        assert d6.has_flag("deprecated"), n
    wait_until(lambda: len(router.nexthops(f"{env.r4}/32")) == len(node_ips), timeout=90,
               description="one IPv4 path per node at the router")
    wait_until(lambda: len(router.nexthops(ROUTED_V6[1])) == len(node_ips), timeout=90,
               description="one IPv6 path per node at the router")


def test_cni_plugin_chained_on_every_node(cluster: Cluster, node_ips: Dict[str, str], env: Env, agent_metrics) -> None:
    """purelb-cni chains the plugin on every egress node (D34): its entry
    last in the primary conflist's chain and its binary installed, or,
    where the CNI's own configuration chains it, the entry there; the
    installer reports it Present, no node reports the chain missing; each
    node says what release programmed it and keeps a fresh snapshot for
    the plugin (D35)."""
    for n, ip in node_ips.items():
        wait_until(lambda ip=ip: PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), timeout=120,
                   description=f"{n}: the plugin chained and installed")
        name, chain = cni_chain(ip)
        st = node_json(ip, "/run/purelb/cni-status.json") or {}
        assert st.get("chain") == "Present" and st.get("conflist") == name, f"{n}: installer status {st}"
        if st.get("reason") != "CNIOwned":
            assert chain[-1] == PLUGIN, f"{n}: {name} chains {chain}: the plugin goes last"
        status, reason, msg = node_condition(cluster, n, "DatapathCompatible")
        assert reason not in ("ChainMissing", "CNIChainMissing"), f"{n}: {reason}: {msg}"
        assert (node_states(cluster)[n].get("status") or {}).get("programmed"), f"{n}: status.programmed"
        snap = node_json(ip, "/var/lib/purelb/egress-snapshot.json")
        assert snap and snap["version"] == 1 and snap["maxAgeSeconds"] == 3600, f"{n}: snapshot {snap}"
        age = agent_metrics(n).value("purelb_egress_cni_snapshot_age_seconds")
        assert 0 < age < 120, f"{n}: snapshot {age} s old"


def test_removed_address_comes_back(cluster: Cluster, node_ips: Dict[str, str], env: Env) -> None:
    """An egress address removed by something else is placed again at once
    (address watcher), and the agent says so."""
    h = holder(cluster, env.v4)
    d = nodes.address_detail(node_ips[h], env.v4)
    since = utcnow()
    start = time.monotonic()
    ssh(node_ips[h], f"sudo ip addr del {d.cidr} dev {d.interface}")
    wait_until(lambda: nodes.has_address(node_ips[h], env.v4), timeout=10, interval=0.2,
               description="the address back on its holder")
    assert time.monotonic() - start < 5, "back within seconds, not at the next periodic reconcile"
    assert "removed outside the agent" in agent_log(cluster, h, since)


def test_takeover_is_announced_on_the_wire(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                          env: Env) -> None:
    """When the holder can no longer hold the addresses -- here its group's
    announcerNodeSelector leaves it out, a move nothing reverses midway, as
    a restarting agent's would -- another node of the subnet takes over each
    address it held and announces it from its own MAC: a gratuitous ARP for
    IPv4, an unsolicited NA (after DAD) for IPv6; the old holder lets go."""
    old = holder(cluster, env.v4)
    moving = [a for a in (env.v4, env.v6) if holder(cluster, a) == old]
    iface = router.interface_for_subnet(env.v4)
    sg = cluster.get_cr("servicegroup", LOCAL_SG)
    sg["spec"]["egress"]["announcerNodeSelector"] = {"matchExpressions": [
        {"key": "kubernetes.io/hostname", "operator": "NotIn", "values": [old]}]}
    new: Dict[str, str] = {}
    try:
        with router.capture(iface, "arp or (icmp6 and ip6[40] == 136)", seconds=240) as cap:
            cluster.apply_cr(sg)
            for a in moving:
                new[a] = wait_until(lambda a=a: next((n for n in announcers(cluster, a) if n != old), None),
                                    timeout=120, description=f"another node holding {a}")
            if env.v6 in new:
                wait_until(lambda: (lambda d: d is not None and not d.has_flag("tentative"))(
                    nodes.address_detail(node_ips[new[env.v6]], env.v6)),
                    timeout=60, description="the IPv6 address past DAD on its new holder")
            time.sleep(5)  # the announcement sequence
        lines = [ln.lower() for ln in cap.lines]
        if env.v4 in new:
            mac = nodes.mac_for_address(node_ips[new[env.v4]], env.v4).lower()
            assert any(mac in ln and env.v4 in ln for ln in lines if " arp" in ln), \
                f"a GARP for {env.v4} from {new[env.v4]} ({mac})"
        if env.v6 in new:
            mac = nodes.mac_for_address(node_ips[new[env.v6]], env.v6).lower()
            assert any(mac in ln and f"tgt is {env.v6}" in ln for ln in lines), \
                f"an NA for {env.v6} from {new[env.v6]} ({mac})"
        for a in moving:
            assert not nodes.has_address(node_ips[old], a), f"{old} let go of {a}"
    finally:
        sg = cluster.get_cr("servicegroup", LOCAL_SG)
        sg["spec"]["egress"].pop("announcerNodeSelector", None)
        cluster.apply_cr(sg)
    for a in (env.v4, env.v6):
        wait_until(lambda a=a: len(announcers(cluster, a)) == 1, timeout=120, description=f"one holder of {a}")
    assert moving, "the holder held something to move"


def test_blocked_tunnel_port_is_reported(cluster: Cluster, node_ips: Dict[str, str], env: Env, agent_metrics) -> None:
    """A firewall dropping the tunnel port on one node: that node reports
    ForwardPath=False TunnelPortBlocked, its peers report it unreachable
    (purelb_egress_tunnel_peer_unreachable names it), and a policy it
    serves is not DatapathCompatible; all clear once the rule goes. Then
    one dropping only large ICMP echoes: its peers count path MTU probe
    failures and log them, and still report it reachable."""
    node = sorted(node_ips)[-1]
    peer = sorted(node_ips)[0]
    ip = node_ips[node]
    ssh(ip, "sudo nft add table inet purelb_e2e_block && "
            "sudo nft 'add chain inet purelb_e2e_block in { type filter hook input priority 0; policy accept; }' && "
            "sudo nft add rule inet purelb_e2e_block in udp dport 6082 drop")
    try:
        wait_nodes(cluster, lambda: node_condition(cluster, node, "ForwardPath")[1] == "TunnelPortBlocked", 150,
                   f"{node} reporting TunnelPortBlocked")
        wait_nodes(cluster, lambda: node in node_condition(cluster, peer, "TunnelPeersReachable")[2], 60,
                   f"{peer} reporting {node} unreachable")
        wait_until(lambda: policy_condition(cluster, "routed", "DatapathCompatible") == ("False", "TunnelPortBlocked"),
                   timeout=60, description="the routed policy not DatapathCompatible")
        m = agent_metrics(peer)
        assert m.counter("purelb_egress_tunnel_peer_unreachable", peer=node) >= 1, f"{peer} names {node} unreachable"
        assert m.value("purelb_egress_tunnel_peers_down") >= 1
    finally:
        ssh(ip, "sudo nft delete table inet purelb_e2e_block", check=False)
    wait_nodes(cluster, lambda: node_condition(cluster, node, "ForwardPath")[0] == "True" and
               node_condition(cluster, peer, "TunnelPeersReachable")[0] == "True", 150, "the conditions clear")
    wait_until(lambda: policy_condition(cluster, "routed", "DatapathCompatible")[0] == "True", timeout=60,
               description="the policy compatible again")
    wait_until(lambda: agent_metrics(peer).counter("purelb_egress_tunnel_peer_unreachable", peer=node) == 0, timeout=30,
               description=f"{peer}'s series for {node} gone")

    # The path MTU probe: small echoes pass, full-size ones don't.
    before = agent_metrics(peer).counter("purelb_egress_tunnel_mtu_probe_failures_total")
    since = utcnow()
    ssh(ip, "sudo nft add table inet purelb_e2e_mtu && "
            "sudo nft 'add chain inet purelb_e2e_mtu in { type filter hook input priority 0; policy accept; }' && "
            "sudo nft add rule inet purelb_e2e_mtu in icmp type echo-request meta length '>' 1000 drop && "
            "sudo nft add rule inet purelb_e2e_mtu in icmpv6 type echo-request meta length '>' 1000 drop")
    try:
        wait_until(lambda: agent_metrics(peer).counter("purelb_egress_tunnel_mtu_probe_failures_total") >= before + 2,
                   timeout=60, description=f"{peer} counting MTU probe failures to {node}")
        assert f'"peer":"{node}"' in [ln for ln in agent_log(cluster, peer, since).splitlines()
                                      if "not one as large as the route to it carries" in ln][0]
        assert node_condition(cluster, peer, "TunnelPeersReachable")[0] == "True", "never marked down"
    finally:
        ssh(ip, "sudo nft delete table inet purelb_e2e_mtu", check=False)
    wait_until(lambda: "answers full-size echoes again" in agent_log(cluster, peer, since), timeout=60,
               description=f"{peer} seeing full-size echoes answered")


def test_duplicate_address_is_reported_not_fought(cluster: Cluster, node_ips: Dict[str, str], topo: topology.Topology,
                                                  agent_metrics, env: Env) -> None:
    """Another host takes the holder's IPv6 address: DAD fails and the
    kernel deletes it; the holder reports DADFailed and does not re-add or
    announce it (backoff), the policy says AddressUnique=False; once the
    duplicate goes, it is placed again and announced after DAD passes."""
    h = holder(cluster, env.v6)
    other = next(n for n in env.sub.nodes if n != h)
    d = nodes.address_detail(node_ips[h], env.v6)
    dup_iface = topo.node_iface[other]
    na0 = agent_metrics(h).value(NA_SENT)
    ssh(node_ips[other], f"sudo ip netns add purelb-dad && "
        f"sudo ip link add purelb-dad0 link {dup_iface} type macvlan mode bridge && "
        f"sudo ip link set purelb-dad0 netns purelb-dad && sudo ip -n purelb-dad link set purelb-dad0 up && "
        f"sudo ip -n purelb-dad addr add {env.v6}/128 dev purelb-dad0 nodad")
    try:
        since = utcnow()
        ssh(node_ips[h], f"sudo ip -6 addr del {d.cidr} dev {d.interface}")
        wait_nodes(cluster, lambda: (env.v6, "DADFailed") in faults(cluster, h), 30, f"{h} reporting DADFailed")
        failed = time.monotonic()
        placed = agent_log(cluster, h, since).count(f'"ip":"{env.v6}","key"')
        # Inside the 30 s backoff nothing may happen: no placing again, no
        # announcement, no address.
        time.sleep(20)
        assert time.monotonic() - failed < 30, "still inside the backoff"
        again = agent_log(cluster, h, since).count(f'"ip":"{env.v6}","key"')
        assert again == placed, f"placed {again - placed} more times inside the backoff: fought"
        assert agent_metrics(h).value(NA_SENT) == na0, "no NA for an address another host has"
        assert not nodes.has_address(node_ips[h], env.v6)
        wait_until(lambda: policy_condition(cluster, "local", "AddressUnique") == ("False", "DADFailed"), timeout=60,
                   description="the policy's AddressUnique=False")
    finally:
        ssh(node_ips[other], "sudo ip netns del purelb-dad", check=False)
    wait_until(lambda: (env.v6, "DADFailed") not in faults(cluster, h), timeout=180,
               description="placed again once the duplicate went")
    detail = nodes.address_detail(node_ips[h], env.v6)
    assert detail is not None and not detail.has_flag("tentative")
    wait_until(lambda: agent_metrics(h).value(NA_SENT) >= na0 + ANNOUNCEMENTS, timeout=30,
               description="announced once DAD passed")
    wait_until(lambda: policy_condition(cluster, "local", "AddressUnique")[0] == "True", timeout=60,
               description="the policy's AddressUnique=True")


CT_DELETED = "purelb_egress_conntrack_deleted_total"


def test_pod_traffic_leaves_from_its_slice(cluster: Cluster, router: Router, env: Env, agent_metrics,
                                           kube_context: str) -> None:
    """The pod's flows leave from its policy's address and from its node's
    slice of it, both families, on the local and the routed path, as the
    router sees them; the node acks its spec; the flow log, turned on,
    writes each with the same translated source, its pod and policy."""
    pod = client_pod(cluster)
    node = pod.spec.node_name
    since = utcnow()
    apply_agent(cluster, True, flow_log=True)
    wait_until(lambda: '"flow log on"' in agent_log(cluster, node, since), timeout=60, description="flow log on")
    new0 = agent_metrics(node).counter("purelb_egress_flow_log_events_total", event="new")
    cases = [(env.local_dst4, env.v4, "local"), (env.local_dst6, env.v6, "local"),
             (env.routed_dst4, env.r4, "routed"), (env.routed_dst6, env.r6, "routed")]
    try:
        wait_until(lambda: all(node_slice(cluster, node, a) for _, a, _ in cases), timeout=120,
                   description=f"{node}'s Active slices of every address")
        wait_until(lambda: (lambda ns: ns["metadata"]["generation"] == (ns.get("status") or {}).get("observedGeneration"))(
            node_states(cluster)[node]), timeout=60, description=f"{node} acking its spec")
        # Only the egress addresses: the harness's own ssh to the router
        # is SYNs to port 22 too.
        sources = " or ".join(f"src host {a}" for _, a, _ in cases)
        with router.capture("any", f"tcp dst port 22 and ({sources})", seconds=90) as cap:
            for dst, _, _ in cases:
                out = pod_exec(cluster, pod.metadata.name, CONNECT.format(dst))
                assert "Traceback" not in out, f"connecting to {dst}: {out}"
            time.sleep(2)
        syns = router_syns(cap.lines)
        # The flow log is conntrack's, so netfilter-stage nodes' (design 12.2);
        # on the eBPF stage the flows are in its NAT table.
        ebpf = on_ebpf_stage(cluster, node)
        flows = flow_lines(agent_log(cluster, node, since))
        for dst, addr, pol in cases:
            got = [(src, port) for src, port, d in syns if d == dst]
            assert got, f"no SYN to {dst} at the router: {cap.lines}"
            src, port = got[-1]
            assert src == addr, f"to {dst}: from {src}, not the {pol} policy's {addr}"
            sl = node_slice(cluster, node, addr)
            size = sl.get("sliceSize") or 4096
            assert sl["index"] * size <= port <= (sl["index"] + 1) * size - 1, \
                f"{addr} port {port} outside {node}'s slice {sl['index']} ({size})"
            if ebpf:
                continue
            translated = f"[{src}]:{port}" if ":" in src else f"{src}:{port}"
            line = next((f for f in flows if f["event"] == "new" and f["egress"] == translated), None)
            assert line is not None, f"no flow-log line for {translated}: {flows}"
            assert line["pod"] == f"{NS}/{pod.metadata.name}" and line["policy"].endswith(f"{NS}/{pol}"), line
        if ebpf:
            # The gauge moves at each reconcile: a flow that stays open meets one.
            ping = in_background(lambda: pod_exec(cluster, pod.metadata.name, f"ping -i 0.5 -w 60 {env.local_dst4}", timeout=90))
            wait_until(lambda: agent_metrics(node).value("purelb_egress_nat_flows") >= 1, timeout=60,
                       description=f"{node}'s flow in the NAT table's metric")
            ping()
        else:
            assert agent_metrics(node).counter("purelb_egress_flow_log_events_total", event="new") >= new0 + len(cases)
        # Each address's traffic is counted on the pod's node, and kubectl
        # purelb says the same: read at the next reconcile.
        for dst, addr, pol in cases:
            wait_until(lambda addr=addr: agent_metrics(node).counter("purelb_egress_packets_total", ip=addr, direction="out",
                                                                     role="pod_node") >= 1,
                       timeout=60, description=f"{addr}'s packets counted on {node}")
            target = f"[{dst}]:22/tcp" if ":" in dst else f"{dst}:22/tcp"
            # The holders are the address's observed announcers, which its
            # status gains a moment after they report.
            trace = wait_until(lambda target=target: (lambda t: t if t.get("holders") else None)(guard.plugin_json(
                kube_context, "egress", "trace", f"{NS}/{pod.metadata.name}", "--dst", target, "--live")),
                timeout=60, interval=2, description=f"a trace of {target} naming {addr}'s holders")
            assert trace["address"] == addr and trace["winner"].endswith(f"{NS}/{pol}"), trace
            assert trace["route"] == ("direct" if node in trace["holders"] else "tunnel"), trace
            assert trace["live"][0]["traffic"]["outPod"]["packets"] >= 1, trace
            if node not in trace["holders"]:
                # Only the roles the node has: it doesn't announce addr.
                m = agent_metrics(node)
                assert all(m.get("purelb_egress_packets_total", direction=d, ip=addr, role="announcer") is None
                           for d in ("out", "return")), f"{node} has announcer series for {addr}, which it doesn't announce"
        dump = guard.plugin_json(kube_context, "egress", "dump", "--node", node)[0]
        assert dump["datapath"]["pinned"], dump
        assert {a for _, a, _ in cases} <= {a["address"] for a in dump["datapath"]["addresses"]}, dump
        assert dump["datapath"]["stage"] == ("EBPF" if ebpf else "Netfilter"), dump

        # kubectl purelb's views say the same: each address a row with
        # announcers and its policy's Ready (local is partly outranked by
        # routed, so not Ready), each policy selecting the pod on its node and
        # with a slice there, the node programmed on its stage, and the
        # pod's view naming both policies.
        rows = guard.plugin_json(kube_context, "egress", "list")
        for _, addr, pol in cases:
            row = next((r for r in rows if r["policy"] == f"egress/{NS}/{pol}" and r.get("address") == addr), None)
            assert row and row["ready"] == policy_condition(cluster, pol, "Ready")[0] and row.get("announcers"), \
                f"egress list: {pol} {addr}: {rows}"
        for pol in ("local", "routed"):
            ins = guard.plugin_json(kube_context, "egress", "inspect", f"{NS}/{pol}")
            assert {"node": node, "pod": f"{NS}/{pod.metadata.name}"} in ins.get("pods", []), ins
            assert {a for _, a, p in cases if p == pol} <= {s["address"] for s in ins.get("slices", []) if s["node"] == node}, ins
        nrow = next(r for r in guard.plugin_json(kube_context, "egress", "nodes") if r["node"] == node)
        assert (nrow["stage"], nrow["datapathReady"], nrow["lease"]) == ("EBPF" if ebpf else "Netfilter", "True", "live") \
            and nrow.get("programmed"), nrow
        view = guard.plugin_json(kube_context, "egress", "trace", f"{NS}/{pod.metadata.name}")
        assert {f"egress/{NS}/local", f"egress/{NS}/routed"} <= {p["policy"] for p in view.get("policies", [])}, view

        # Opted out (kubectl purelb egress opt-out), the pod leaves both
        # policies: their members drop it, inspect says why, and its flows
        # still get out but not from their addresses. Opted in, its flows
        # leave from them again.
        def syns_to_each_dst(seconds: int = 40) -> List[Tuple[str, int, str]]:
            dsts = " or ".join(f"dst host {d}" for d, _, _ in cases)
            with router.capture("any", f"tcp dst port 22 and ({dsts})", seconds=seconds) as c:
                for d, _, _ in cases:
                    o = pod_exec(cluster, pod.metadata.name, CONNECT.format(d))
                    assert "Traceback" not in o, f"connecting to {d}: {o}"
                time.sleep(2)
            return router_syns(c.lines)

        out = guard.plugin_run(kube_context, "egress", "opt-out", f"{NS}/{pod.metadata.name}", timeout=120)
        assert "annotation set, policies' members updated" in out, out
        for pol in ("local", "routed"):
            ins = guard.plugin_json(kube_context, "egress", "inspect", f"{NS}/{pol}")
            assert {"namespace": NS, "pod": pod.metadata.name, "reason": "OptedOut"} in ins.get("excludedPods", []), ins
        egress_addrs = {a for _, a, _ in cases}
        syns = syns_to_each_dst()
        for dst, _, _ in cases:
            assert any(d == dst for _, _, d in syns), f"opted out: no SYN to {dst} at the router: {syns}"
        assert not [s for s in syns if s[0] in egress_addrs], f"opted out, yet SYNs from egress addresses: {syns}"

        out = guard.plugin_run(kube_context, "egress", "opt-in", f"{NS}/{pod.metadata.name}", timeout=120)
        assert "annotation removed, policies' members updated" in out, out
        syns = wait_until(lambda: (lambda s: s if all((addr, dst) in {(x, d) for x, _, d in s} for dst, addr, _ in cases)
                                   else None)(syns_to_each_dst()),
                          timeout=180, interval=5, description="the pod's flows leaving from every egress address again")
    finally:
        if (cluster.core.read_namespaced_pod(pod.metadata.name, NS).metadata.annotations or {}).get("purelb.io/egress"):
            cluster.core.patch_namespaced_pod(pod.metadata.name, NS, {"metadata": {"annotations": {"purelb.io/egress": None}}})
        since = utcnow()
        apply_agent(cluster, True)
    wait_until(lambda: '"flow log off"' in agent_log(cluster, node, since), timeout=60, description="flow log off")


def test_a_new_pods_first_packets_leave_as_egress(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env,
                                                   agent_metrics) -> None:
    """A FailClosed pod starting on a node with no slice of its policy's
    address (design 8.1): its ADD waits for the node's slice and classifier
    (or ends held), so from its very first packet the router sees its
    traffic only from the policy's address, never from the node's; the
    agent answered the ADD, and the plugin recorded the sandbox, so the
    agent doesn't report it."""
    busy = client_pod(cluster).spec.node_name
    n = next((x for x in sorted(node_ips) if x != busy and not node_slice(cluster, x, env.r4)), None)
    if n is None:
        pytest.skip("every node has a slice of the routed address")
    me = my_address(router.host)
    adds0 = agent_metrics(n).counter("purelb_egress_cni_requests_total", op="ADD")
    since = utcnow()
    name = "egress-e2e-first"
    try:
        with router.capture("any", f"tcp dst port 22 and dst host {env.routed_dst4} and not src host {me}",
                            seconds=150) as cap:
            talker(cluster, name, NS, n, env.routed_dst4, {"app": "egress-e2e"})
            wait_until(lambda: running(cluster, NS, name), timeout=120, description=f"{name} running on {n}")
            time.sleep(5)
        syns = router_syns(cap.lines)
        assert any(src == env.r4 for src, _, _ in syns), f"no SYN from {env.r4}: {cap.lines[-20:]}"
        # Not classified, the pod's traffic leaves from its node's address
        # (the CNI's masquerade) or its own.
        leaks = set(node_ips.values()) | {running(cluster, NS, name).status.pod_ip}
        stray = sorted({src for src, _, _ in syns if src in leaks})
        assert not stray, f"the pod's SYNs left from {stray}, not only {env.r4}"
        assert agent_metrics(n).counter("purelb_egress_cni_requests_total", op="ADD") > adds0
        answers = sum(agent_metrics(n).counter("purelb_egress_cni_requests_total", op="ADD", result=r) for r in ("ready", "held"))
        assert answers > 0, f"{n}: no ADD answered ready or held"
        # What the plugin logged of it, to the runtime's journal.
        added = ssh(node_ips[n], f"sudo journalctl -u containerd --no-pager -n 400 | grep -F cniAdd | grep -F {NS}/{name} || true", check=False)
        assert re.search(r'"result":"(ready|held)"', added), f"{n}: the plugin's ADD: {added[-300:] or 'none'}"
        assert records_of(node_ips[n], name), f"{n}: no record of {name}'s sandbox"
        time.sleep(5)
        assert not unrecorded_events(cluster, NS, name), "reported as started without the plugin"
    finally:
        delete_pod_now(cluster, NS, name)
    # The pod can leave the API before kubelet tears its sandbox down.
    wait_until(lambda: not records_of(node_ips[n], name), timeout=60,
               description=f"{n}: {name}'s record removed at its DEL")


# The CNI ADD case: pods started one after another, then together.
SERIAL_ADDS, BURST_ADDS = 20, 50
# An ADD that overlaps no other: answered by the pod pass that tags its
# pod's device (mean 27-32 ms on a test cluster). A bucket of the agent's
# histogram (user 2026-11-23: back to 100 ms from the 250 ms set while every
# ADD waited for a full apply).
SERIAL_LE = "0.1"
# A burst's bound per pod: each new pod device costs a tcx attach, which
# the kernel runs one at a time (about 20 ms each, measured on 6.12).
BURST_PER_POD = 0.04
# The fast path's goal (fast-path design rev 3, goal 1; user 2026-11-23):
# a burst's ADDs answered at the 90th percentile within 1 s and every one
# within 2.5 s, by the agent's histogram's buckets; and so for the selected
# half of a burst of selected and unselected pods together.
BURST_P90_LE, BURST_ALL_LE = "1", "2.5"
MIXED_ADDS = 25
# The burst's gate (user 2026-12-03, replacing the 1 s and 2.5 s bounds,
# now reported): PureLB's share of its pods' start, the plugin's ADD time
# over the runtime's sandbox time, both from the node's containerd journal.
# A burst's ADDs queue behind the primary CNI's, so absolute times grade
# the CNI (M5: Calico eBPF 0.2%, Flannel 5.1%).
ADD_SHARE_MAX = 0.10
GO_UNITS = {"h": 3600.0, "m": 60.0, "s": 1.0, "ms": 1e-3, "us": 1e-6, "µs": 1e-6, "ns": 1e-9}


def go_duration(s: str) -> float:
    """A Go time.Duration's String() in seconds."""
    return sum(float(v) * GO_UNITS[u] for v, u in re.findall(r"([\d.]+)(h|ms|m|s|us|µs|ns)", s))


def add_share(journal: str, names: List[str]) -> Optional[Dict[str, float]]:
    """PureLB's share of the sandbox time of the pods `names`, from a
    containerd journal (journalctl -o short-iso-precise): the plugin's
    "pod admitted" durations over the RunPodSandbox times (start to
    returns), for the pods with both; and the most plugin ADDs in flight
    at once. None when no pod has both."""
    def at(s: str) -> datetime.datetime:
        return datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))
    want, start, sandbox, plugin = set(names), {}, {}, {}
    for ln in journal.splitlines():
        m = re.search(r'RunPodSandbox for &PodSandboxMetadata\{Name:([^,]+),', ln)
        if m and m.group(1) in want:
            t = at(re.search(r'time="([^"]+)"', ln).group(1))
            if "returns sandbox id" in ln and m.group(1) in start:
                sandbox[m.group(1)] = (t - start[m.group(1)]).total_seconds()
            elif " returns " not in ln and " failed" not in ln:
                start[m.group(1)] = t
            continue
        m = re.search(r'"duration":"([^"]+)".*"msg":"pod admitted".*"pod":"[^/"]+/([^"]+)"', ln)
        if m and m.group(2) in want:
            end = at(ln.split()[0])
            plugin[m.group(2)] = (end - datetime.timedelta(seconds=go_duration(m.group(1))), end)
    pods = sorted(set(sandbox) & set(plugin))
    if not pods:
        return None
    adds = sum((plugin[p][1] - plugin[p][0]).total_seconds() for p in pods)
    total = sum(sandbox[p] for p in pods)
    in_flight = peak = 0
    for _, step in sorted([(plugin[p][0], 1) for p in pods] + [(plugin[p][1], -1) for p in pods]):
        in_flight += step
        peak = max(peak, in_flight)
    return {"pods": len(pods), "share": adds / total, "add_mean": adds / len(pods), "sandbox_mean": total / len(pods),
            "in_flight": peak}


def test_cni_add_on_an_active_slice_is_quick(cluster: Cluster, node_ips: Dict[str, str], env: Env,
                                             agent_metrics) -> None:
    """The CNI ADD budget (Verification 4, as set by the user 2026-11-16 and
    2026-11-17): selected pods starting on a node that already has an
    Active slice of their policies' addresses wait for nothing they don't
    have, so an ADD that overlaps no other is answered within 100 ms (99%:
    every one of 20 pods started one after another), by the agent's
    cni_add_duration_seconds histogram; an ADD that arrives while a full
    apply runs (the 30 s reconcile's) waits for it, and is reported
    (cni_add_waited_full_total) and held only to the burst's bucket. Pods started together each need
    their device's tcx attach, which the kernel runs one at a time, so a
    burst of 50 is bounded per pod instead: 100 ms + 40 ms per pod started
    with it gives the histogram's next bucket up (2.5 s), reported; every
    ADD must be within the bucket above it (5 s): the burst converges, so
    the test waits for it (user 2026-11-21: one run had 4 of 50 over
    2.5 s, the longest 3.7 s, at the same mean as a passing run). None of the
    burst passes unclassified because its ADD beat the agent's pod watch.

    The fast path (fast-path design rev 3, user 2026-11-23): a burst's pods
    are tagged by pod passes, not full applies; a full apply after a pod
    pass repairs nothing of its pods. A burst's ADDs queue behind the
    primary CNI's, so its gate is PureLB's share of its pods' start (user
    2026-12-03): the plugin's ADD time at most 10% of the runtime's sandbox
    time, from the node's containerd journal, for the burst and the
    selected half of a mixed burst; the 90% within 1 s and every ADD within
    2.5 s it replaced are reported, with the most ADDs in flight at once. The 30 s reconcile waits while pods are bound to the node
    without an address (user 2026-11-24), so no mixed ADD waits behind a
    full apply. Reported: the pods each kind of run tagged, the full applies
    (the reconcile's apart), the ADDs that waited behind a full apply, the
    pod pass's fallbacks and the agent's CPU over the burst."""
    n = client_pod(cluster).spec.node_name
    wait_until(lambda: all(node_slice(cluster, n, a) for a in (env.v4, env.r4, env.r6)), timeout=120,
               description=f"{n}'s Active slices")
    hist = "purelb_egress_cni_add_duration_seconds"
    buckets = ("0.1", "0.25", "0.5", "1", "2.5", "5", "10")
    burst_le = next(b for b in buckets if float(b) >= float(SERIAL_LE) + BURST_PER_POD * BURST_ADDS)
    burst_max = buckets[buckets.index(burst_le) + 1]  # the bucket above: none of the burst past it

    def adds() -> Dict[str, float]:
        m = agent_metrics(n)
        out = {"count": m.counter(hist + "_count"), "sum": m.counter(hist + "_sum"),
               "ready": m.counter("purelb_egress_cni_requests_total", op="ADD", result="ready"),
               "pass": m.counter("purelb_egress_cni_requests_total", op="ADD", result="pass"),
               "by_pod": m.counter("purelb_egress_pods_tagged_total", by="pod"),
               "by_full": m.counter("purelb_egress_pods_tagged_total", by="full"),
               "full": m.counter("purelb_egress_datapath_run_duration_seconds_count", kind="full"),
               "reconcile": m.counter("purelb_egress_datapath_full_causes_total", cause="reconcile"),
               "waited_full": m.counter("purelb_egress_cni_add_waited_full_total"),
               "fallbacks": m.counter("purelb_egress_pod_pass_fallbacks_total"),
               "repairs": m.counter("purelb_egress_pod_repairs_total", what="entry") +
               m.counter("purelb_egress_pod_repairs_total", what="link"),
               "overtaken": m.counter("purelb_egress_pod_repairs_total", what="overtaken"),
               "cpu": m.counter("process_cpu_seconds_total")}
        for le in {SERIAL_LE, burst_le, burst_max, BURST_P90_LE, BURST_ALL_LE}:
            out[le] = m.counter(hist + "_bucket", le=le)
        return out

    def report(what: str, d: Dict[str, float]) -> None:
        print(f"GATE cni_fast_path_{what} on {n}: tagged by pod passes {d['by_pod']:.0f}, by full applies {d['by_full']:.0f}; "
              f"full applies {d['full'] - d['reconcile']:.0f} (+{d['reconcile']:.0f} reconcile); ADDs behind a full apply "
              f"{d['waited_full']:.0f}; fallbacks {d['fallbacks']:.0f}; repairs {d['repairs']:.0f}, overtaken "
              f"{d['overtaken']:.0f}; agent CPU {d['cpu']:.2f} s")

    def pod(name: str, app: str = "egress-e2e") -> dict:
        return {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "labels": {"app": app}},
                "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": n},
                         "tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists",
                                          "effect": "NoSchedule"}],
                         "containers": [{"name": "c", "image": backend.IMAGE, "command": ["sleep", "infinity"]}]}}

    def delta(a: Dict[str, float], b: Dict[str, float]) -> Dict[str, float]:
        return {k: b[k] - a[k] for k in a}

    runtime = cluster.core.read_node(n).status.node_info.container_runtime_version

    def node_now() -> str:
        """The node's clock, as journalctl --since reads it."""
        return ssh(node_ips[n], "date '+%Y-%m-%d %H:%M:%S'").strip()

    def share(what: str, since: str, names: List[str]) -> None:
        """The gate: PureLB's share of the pods' sandbox time."""
        if not runtime.startswith("containerd://"):
            print(f"GATE cni_add_share_{what} on {n}: skipped: the runtime is {runtime}; the share is read from containerd's journal")
            return
        journal = ssh(node_ips[n], f"sudo journalctl -u containerd --no-pager -o short-iso-precise --since {shlex.quote(since)}"
                      " | grep -E 'RunPodSandbox for|\"pod admitted\"' || true", check=False)
        s = add_share(journal, names)
        assert s, f"{n}: none of the {what}'s ADDs and sandboxes in containerd's journal since {since}"
        print(f"GATE cni_add_share_{what} {s['share']:.4f} of {s['pods']} pods' sandbox time on {n} in PureLB's ADD "
              f"(budget {ADD_SHARE_MAX}; ADD mean {s['add_mean'] * 1000:.0f} ms, sandbox mean {s['sandbox_mean']:.2f} s, "
              f"at most {s['in_flight']} ADDs in flight)")
        assert s["share"] <= ADD_SHARE_MAX, \
            f"{n}: PureLB's ADD took {s['share']:.1%} of the {what}'s sandbox time, over {ADD_SHARE_MAX:.1%}"

    def gone(names: List[str]) -> None:
        for name in names:
            try:
                cluster.core.delete_namespaced_pod(name, NS, grace_period_seconds=0)
            except ApiException as exc:
                if exc.status != 404:
                    raise
        wait_until(lambda: not [p for p in cluster.core.list_namespaced_pod(NS).items if p.metadata.name in names],
                   timeout=180, interval=3, description="the ADD pods gone")

    serial = [f"egress-e2e-add-s{i}" for i in range(SERIAL_ADDS)]
    burst = [f"egress-e2e-add-b{i}" for i in range(BURST_ADDS)]
    mixed = [f"egress-e2e-add-m{i}" for i in range(MIXED_ADDS)]
    free = [f"egress-e2e-add-f{i}" for i in range(MIXED_ADDS)]  # selected by no policy
    try:
        before = adds()
        for name in serial:
            cluster.core.create_namespaced_pod(NS, pod(name))
            wait_until(lambda: running(cluster, NS, name), timeout=120, interval=1, description=f"{name} running")
        d = delta(before, adds())
        # The budget is for ADDs that waited for no full apply (user
        # 2026-11-23): one arriving while the reconcile's runs waits for it
        # (the runner does one thing at a time), reported, not judged.
        slow, behind = d["count"] - d[SERIAL_LE], d["waited_full"]
        print(f"GATE cni_add_within_{SERIAL_LE}s_serial {d[SERIAL_LE] / max(d['count'], 1):.3f} of {d['count']:.0f} ADDs on {n} "
              f"(budget 0.99 of those behind no full apply; {behind:.0f} behind one; "
              f"mean {d['sum'] / max(d['count'], 1) * 1000:.0f} ms)")
        assert d["ready"] >= SERIAL_ADDS, f"{n}: {d['ready']:.0f} ADDs answered ready, want {SERIAL_ADDS}"
        assert d["count"] >= SERIAL_ADDS
        assert slow <= behind + 0.01 * (d["count"] - behind), \
            f"{n}: {slow:.0f} of {d['count']:.0f} ADDs over {SERIAL_LE} s, {behind:.0f} of them behind a full apply"
        assert d[burst_le] == d["count"], f"{n}: {d['count'] - d[burst_le]:.0f} serial ADDs took over {burst_le} s"

        before, since = adds(), node_now()
        for name in burst:
            cluster.core.create_namespaced_pod(NS, pod(name))
        wait_until(lambda: all(running(cluster, NS, x) for x in burst), timeout=300, interval=3,
                   description=f"{BURST_ADDS} pods running on {n}")
        d = delta(before, adds())
        print(f"GATE cni_add_burst_{BURST_ADDS} {d[burst_le] / max(d['count'], 1):.3f} of {d['count']:.0f} ADDs on {n} "
              f"within {burst_le} s, {d[SERIAL_LE]:.0f} within {SERIAL_LE} s (mean {d['sum'] / max(d['count'], 1) * 1000:.0f} ms)")
        assert d["ready"] >= BURST_ADDS, f"{n}: {d['ready']:.0f} ADDs answered ready, want {BURST_ADDS}"
        # A pod the agent's pod watch hadn't shown yet would pass
        # unclassified; the agent waits for it (cniUnseenWait).
        assert d["pass"] == 0, f"{n}: {d['pass']:.0f} burst ADDs passed unclassified"
        assert d["count"] >= BURST_ADDS
        assert d[burst_max] == d["count"], f"{n}: {d['count'] - d[burst_max]:.0f} burst ADDs took over {burst_max} s"
        report("burst", d)
        assert d["by_pod"] > 0, f"{n}: no pod pass tagged a pod of the burst"
        assert d["repairs"] == 0, f"{n}: a full apply repaired {d['repairs']:.0f} pod devices a pod pass had tagged"
        print(f"GATE cni_add_burst_{BURST_ADDS}_within_{BURST_P90_LE}s {d[BURST_P90_LE] / max(d['count'], 1):.3f} of "
              f"{d['count']:.0f} ADDs on {n} (reported; was 0.9), {d['count'] - d[BURST_ALL_LE]:.0f} over {BURST_ALL_LE} s "
              "(reported; was 0)")
        share("burst", since, burst)

        # Selected and unselected pods together: the selected ones' ADDs as
        # fast. The histogram doesn't tell them apart, but an unselected
        # pod's ADD needs no device read (answered in milliseconds, measured):
        # those within 1 s less the unselected pods are the selected ones'.
        gone(serial + burst)
        before, since = adds(), node_now()
        for a, b in zip(mixed, free):
            cluster.core.create_namespaced_pod(NS, pod(a))
            cluster.core.create_namespaced_pod(NS, pod(b, app="egress-e2e-free"))
        wait_until(lambda: all(running(cluster, NS, x) for x in mixed + free), timeout=300, interval=3,
                   description=f"{len(mixed + free)} pods running on {n}")
        d = delta(before, adds())
        selected_fast = d[BURST_P90_LE] - len(free)
        print(f"GATE cni_add_mixed_{len(mixed)}+{len(free)} {selected_fast / len(mixed):.3f} of the {len(mixed)} selected ADDs "
              f"on {n} within {BURST_P90_LE} s (reported; was 0.9), {d['count'] - d[BURST_ALL_LE]:.0f} over {BURST_ALL_LE} s "
              "(reported; was 0)")
        report("mixed", d)
        assert d["pass"] == 0, f"{n}: {d['pass']:.0f} ADDs passed unclassified"
        assert d["repairs"] == 0, f"{n}: a full apply repaired {d['repairs']:.0f} pod devices a pod pass had tagged"
        # The reconcile waits while pods are bound here without an address
        # (user 2026-11-24): none of the burst's ADDs waits behind it.
        assert d["waited_full"] == 0, \
            f"{n}: {d['waited_full']:.0f} ADDs waited behind a full apply ({d['reconcile']:.0f} reconcile) while pods started"
        share("mixed", since, mixed)
    finally:
        gone(serial + burst + mixed + free)


# The noegress install's idle agent RSS per node (the D-idle case writes it
# with PURELB_IDLE_BASELINE): the memory budget's baseline.
RSS_BASELINE = os.environ.get("PURELB_RSS_BASELINE", "")

# On the node: the agent's resident set, its BPF maps' memory, and its
# container's memory cgroup use and limit.
AGENT_MEMORY = r"""
pid=$1
cg=$(sed -n 's/^0:://p' /proc/$pid/cgroup)
echo rss $(awk '/^VmRSS:/ {print $2 * 1024}' /proc/$pid/status)
echo maps $(for f in /proc/$pid/fdinfo/*; do grep -q '^map_type' $f && sed -n 's/^memlock:[[:space:]]*//p' $f; done |
    awk '{s += $1} END {print s + 0}')
echo current $(cat /sys/fs/cgroup$cg/memory.current)
echo max $(cat /sys/fs/cgroup$cg/memory.max)
"""


def agent_memory(cluster: Cluster, node: str, host: str) -> Dict[str, int]:
    out = ssh(host, f"sudo sh -s {agent_container_pid(cluster, node, host)} <<'SH'\n{AGENT_MEMORY}\nSH")
    vals = dict(ln.split() for ln in out.splitlines() if ln.strip())
    return {k: (int(v) if v.isdigit() else -1) for k, v in vals.items()}


def test_agent_memory_with_egress_on(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env) -> None:
    """The memory budget (Verification 4): under a load of the pod's flows,
    every agent's resident set plus its BPF maps (which the resident set
    leaves out and its memory cgroup counts) is at most the noegress
    install's idle RSS plus 40 MiB, and the container stays under its
    memory limit."""
    if not RSS_BASELINE:
        pytest.skip("set PURELB_RSS_BASELINE to the noegress install's D-idle baseline file")
    with open(RSS_BASELINE) as f:
        base = json.load(f)["rss"]
    pod = client_pod(cluster)
    load = run_load(cluster, router, pod.metadata.name, [env.routed_dst4, env.routed_dst6, env.local_dst4], 40, n=16)
    time.sleep(20)
    mem = {n: agent_memory(cluster, n, ip) for n, ip in node_ips.items()}
    load()
    for n, m in sorted(mem.items()):
        used, limit = m["rss"] + m["maps"], m["max"]
        print(f"GATE agent_memory_{n} {used / 2**20:.1f} MiB (RSS {m['rss'] / 2**20:.1f} + maps {m['maps'] / 2**20:.1f}; "
              f"baseline {base[n] / 2**20:.1f} + 40; cgroup {m['current'] / 2**20:.1f} of "
              f"{limit / 2**20 if limit > 0 else 'max'} MiB)")
    for n, m in mem.items():
        assert m["rss"] + m["maps"] <= base[n] + 40 * 2**20, f"{n}: RSS and maps over the baseline + 40 MiB: {m}"
        assert m["max"] > 0 and m["current"] < m["max"], f"{n}: the agent's memory cgroup at its limit: {m}"


# A selected pod that serves: TCP echoes and UDP echoes, both families.
SERVE = """
import socket, threading
def only(s, fam):
    if fam == socket.AF_INET6:
        s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
def udp(fam, addr):
    s = socket.socket(fam, socket.SOCK_DGRAM)
    only(s, fam)
    s.bind((addr, 8081))
    while True:
        d, a = s.recvfrom(2048)
        s.sendto(d, a)
def tcp(fam, addr):
    s = socket.socket(fam, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    only(s, fam)
    s.bind((addr, 8080))
    s.listen(16)
    while True:
        c, _ = s.accept()
        c.sendall(c.recv(2048))
        c.close()
threads = [threading.Thread(target=f, args=(fam, addr), daemon=True) for f in (udp, tcp)
           for fam, addr in ((socket.AF_INET, "0.0.0.0"), (socket.AF_INET6, "::"))]
[t.start() for t in threads]
[t.join() for t in threads]
"""

# On the router: asks host:port over TCP and UDP. A connected UDP socket only
# hears the address it sent to, so a reply NATed to the egress address is lost.
ASK = """
import socket, sys
host, tp, up = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
fam = socket.AF_INET6 if ":" in host else socket.AF_INET
t = socket.socket(fam, socket.SOCK_STREAM); t.settimeout(5); t.connect((host, tp)); t.sendall(b"hi")
assert t.recv(16) == b"hi"
u = socket.socket(fam, socket.SOCK_DGRAM); u.settimeout(5); u.connect((host, up)); u.send(b"hi")
assert u.recv(16) == b"hi"
print("ok")
"""


def test_flows_into_a_selected_pod_keep_their_addresses(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                        env: Env) -> None:
    """A selected pod serving behind a NodePort: its replies aren't new egress
    flows on either stage: netfilter's conntrack knows them; the eBPF stage,
    which the CNI's traffic into the pod bypasses at every host-side hook,
    takes TCP past its SYN and a recorded UDP flow as replies (user decision
    2026-11-04). The client sees its answers from the address it asked, both
    protocols, and both families where the node has IPv6."""
    node = client_pod(cluster).spec.node_name
    name = "egress-e2e-serve"
    cluster.core.create_namespaced_pod(NS, {
        "apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "labels": {"app": "egress-e2e", "serve": name}},
        "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": node},
                 "tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists",
                                  "effect": "NoSchedule"}],
                 "containers": [{"name": "c", "image": backend.IMAGE, "command": ["python3", "-c", SERVE]}]}})
    svc = cluster.core.create_namespaced_service(NS, {
        "apiVersion": "v1", "kind": "Service", "metadata": {"name": name},
        "spec": {"type": "NodePort", "ipFamilyPolicy": "PreferDualStack", "selector": {"serve": name},
                 "ports": [{"name": "t", "port": 8080, "protocol": "TCP"}, {"name": "u", "port": 8081, "protocol": "UDP"}]}})
    try:
        wait_until(lambda: running(cluster, NS, name), timeout=180, description=f"{name} running")
        ports = {p.name: p.node_port for p in svc.spec.ports}
        hosts = [node_ips[node]]
        # The node's own: it may hold the egress addresses too. PureLB adds
        # its addresses deprecated, and the address guard drops a NodePort
        # on another Service's VIP or another policy's egress address.
        v6 = next((a for a in ssh(node_ips[node],
                                  "ip -6 -o addr show scope global -deprecated | awk '{print $4}' | cut -d/ -f1",
                                  check=False).split() if a not in (env.v6, env.r6)), "")
        if v6 and any(":" in ip for ip in (svc.spec.cluster_ips or [])):
            hosts.append(v6)
        for host in hosts:
            def ask(h: str = host) -> bool:
                nonlocal last
                last = ssh(router.host, f"python3 - {h} {ports['t']} {ports['u']} 2>&1 <<'PY'\n{ASK}\nPY", timeout=30, check=False)
                return "ok" in last
            last = ""
            try:
                wait_until(ask, timeout=60, interval=3, description=f"answers from {host}, TCP and UDP")
            except Exception as exc:
                raise AssertionError(f"{host}: {last[-400:]}") from exc
    finally:
        cluster.core.delete_namespaced_service(name, NS)
        delete_pod_now(cluster, NS, name)
    # The Deployment's selector is app=egress-e2e: it isn't this pod's owner, so
    # the rollout helper must not count it. Gone before the next case.
    wait_until(lambda: not running(cluster, NS, name), timeout=60, description=f"{name} gone")


@dataclass(frozen=True)
class Usage:
    name: str
    pool: str  # local, routed, external, external-remote
    shape: str  # only, separate, perpod, inherit
    families: Tuple[str, ...]


V4, V6, DUAL = ("IPv4",), ("IPv6",), ("IPv4", "IPv6")
# Every pool with every shape, and every family with each pool and each shape.
# External families come from the policy or the Service: its group has no pools.
# The external rows share one group: the sidecar keeps each group's addresses
# apart, so two groups over its one range would be handed the same address.
USAGES = [
    Usage("local-only", "local", "only", V4),
    Usage("local-separate", "local", "separate", V6),
    Usage("local-perpod", "local", "perpod", DUAL),
    Usage("local-inherit", "local", "inherit", V4),
    Usage("routed-only", "routed", "only", V6),
    Usage("routed-separate", "routed", "separate", V4),
    Usage("routed-perpod", "routed", "perpod", V6),
    Usage("routed-inherit", "routed", "inherit", DUAL),
    Usage("external-only", "external", "only", DUAL),
    Usage("external-separate", "external", "separate", DUAL),
    Usage("external-perpod", "external", "perpod", V4),
    Usage("external-inherit", "external", "inherit", V6),
    Usage("remote-only", "external-remote", "only", V4),
    Usage("remote-separate", "external-remote", "separate", DUAL),
    Usage("remote-perpod", "external-remote", "perpod", DUAL),
    Usage("remote-inherit", "external-remote", "inherit", V6),
]
# Off every node's subnet, or the node would announce it locally.
REMOTE_SOCKET = f"{SOCKET_DIR}/ipam-remote.sock"
REMOTE_POOLS = ("10.252.1.0/24", "fd00:10:252:1::/120")


def usage_group_name(u: Usage) -> str:
    return f"u-{u.pool}" if u.pool.startswith("external") else f"u-{u.name}"


def usage_routed(u: Usage) -> bool:
    return u.pool in ("routed", "external-remote")


def usage_dsts(u: Usage, env: Env) -> Dict[str, str]:
    return {"IPv4": env.routed_dst4, "IPv6": env.routed_dst6} if usage_routed(u) else \
        {"IPv4": env.local_dst4, "IPv6": env.local_dst6}


def usage_group(u: Usage, i: int, sub: topology.Subnet, helpers: bool = False) -> dict:
    """The row's ServiceGroup: two addresses of each of its families, enough
    for a Service and an Egress; no quarantine, so a rerun finds them free."""
    if u.pool == "external":
        spec: dict = {"external": {"provider": PROVIDER, "socket": SOCKET, "announce": "local"}}
    elif u.pool == "external-remote":
        spec = {"external": {"provider": PROVIDER, "socket": REMOTE_SOCKET, "announce": "remote"}}
    elif u.pool == "local":
        pools = {"v4pool": {"name": "u4", "pool": sub.band(231 + 2 * i, 232 + 2 * i), "subnet": sub.v4, "aggregation": "default"},
                 "v6pool": {"name": "u6", "pool": sub.v6_band("b", first=1 + 2 * i, last=2 + 2 * i), "subnet": sub.v6,
                            "aggregation": "default"}}
        spec = {"local": {k: v for k, v in pools.items() if {"v4pool": "IPv4", "v6pool": "IPv6"}[k] in u.families}}
    else:
        pools = {"v4pool": {"name": "u4", "pool": f"10.252.0.{20 + 2 * i}-10.252.0.{21 + 2 * i}", "subnet": ROUTED_V4[1],
                            "aggregation": "/32"},
                 "v6pool": {"name": "u6", "pool": f"fd00:10:252::{0x20 + 2 * i:x}-fd00:10:252::{0x21 + 2 * i:x}",
                            "subnet": ROUTED_V6[1], "aggregation": "default"}}
        spec = {"remote": {k: v for k, v in pools.items() if {"v4pool": "IPv4", "v6pool": "IPv6"}[k] in u.families}}
    spec["egress"] = {"allowed": True, "affinityModes": ["Hash", "PerPod", "Inherit"], "allowSharedServiceAddress": True,
                      "sliceSize": 4096, "releaseQuarantine": "0s"}
    if helpers:
        spec["egress"]["helpers"] = HELPERS
    return {"apiVersion": "purelb.io/v2", "kind": "ServiceGroup",
            "metadata": {"name": usage_group_name(u), "namespace": "purelb-system"}, "spec": spec}


def usage_policy(u: Usage, dsts: Dict[str, str], helpers: bool = False) -> dict:
    spec: dict = {"destinations": {"include": [{"cidrs": [f"{dsts[f]}/{32 if f == 'IPv4' else 128}" for f in u.families]}]}}
    if u.shape == "inherit":
        spec["serviceRef"] = {"name": f"u-{u.name}"}
    else:
        spec["serviceGroup"] = usage_group_name(u)
        spec["podSelector"] = {"matchLabels": {"usage": u.name}}
        # An external group has no pools to say which families it has.
        spec["ipFamilyPolicy"] = "SingleStack" if u.families == V4 else "PreferDualStack"
    if u.shape == "perpod":
        spec["affinity"] = {"mode": "PerPod", "identity": "StatefulSetOrdinal"}
        if helpers:
            spec["helpers"] = HELPERS
    return {"apiVersion": "purelb.io/v2", "kind": "Egress", "metadata": {"name": f"u-{u.name}", "namespace": NS}, "spec": spec}


def usage_service(u: Usage) -> dict:
    fam = {"ipFamilyPolicy": "RequireDualStack"} if u.families == DUAL else \
        {"ipFamilyPolicy": "SingleStack", "ipFamilies": list(u.families)}
    return {"apiVersion": "v1", "kind": "Service",
            "metadata": {"name": f"u-{u.name}", "annotations": {"purelb.io/service-group": usage_group_name(u)}},
            "spec": {"type": "LoadBalancer", "selector": {"usage": u.name}, "ports": [{"port": 80}], **fam}}


def usage_workload(cluster: Cluster, u: Usage) -> None:
    labels = {"usage": u.name}
    template = {"metadata": {"labels": labels},
                "spec": {"terminationGracePeriodSeconds": 1,
                         "containers": [{"name": "c", "image": backend.IMAGE, "command": ["sleep", "infinity"]}]}}
    spec = {"replicas": 1, "selector": {"matchLabels": labels}, "template": template}
    if u.shape == "perpod":
        cluster.apps.create_namespaced_stateful_set(NS, {"apiVersion": "apps/v1", "kind": "StatefulSet",
                                                         "metadata": {"name": f"u-{u.name}"},
                                                         "spec": {**spec, "serviceName": f"u-{u.name}"}})
    else:
        cluster.apps.create_namespaced_deployment(NS, {"apiVersion": "apps/v1", "kind": "Deployment",
                                                       "metadata": {"name": f"u-{u.name}"}, "spec": spec})


def usage_address_ready(cluster: Cluster, u: Usage) -> Optional[Dict[str, str]]:
    """The row's addresses, once it has exactly its families and a pod."""
    got = policy_addresses(cluster, f"u-{u.name}")
    if sorted(got) != sorted(u.families):
        return None
    pods = cluster.core.list_namespaced_pod(NS, label_selector=f"usage={u.name}").items
    return got if any(p.status.phase == "Running" for p in pods) else None


# The conntrack helpers the usage rows run where the nodes can (D23).
# H.323's is left out: nothing at hand speaks it.
HELPERS = ["FTP", "SIP"]
HELPER_RTP_PORT = 41000  # the pod's first RTP port; one per row and family

# On the router: an FTP server (active mode only) on port 21 and a SIP
# listener on UDP 5060, on each address in argv[3:], until argv[2] sessions
# are done or argv[1] seconds pass. One JSON line per session: the address
# the client came from and the one its payload named (rewritten by the
# helper), and whether the related flow (FTP's data connection, SIP's RTP)
# went; for SIP, where the pod's RTP answer came from. Each related flow
# leaves from the address the client reached, as the helper's expectation
# names it.
HELPER_PEER = r'''
import json, re, socket, sys, threading, time

secs, want, addrs = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3:]
lock, done, count = threading.Lock(), threading.Event(), [0]


def out(rec):
    with lock:
        print(json.dumps(rec), flush=True)
        count[0] += 1
        if count[0] >= want:
            done.set()


def fam(a):
    return socket.AF_INET6 if ":" in a else socket.AF_INET


def ftp(conn, local):
    rec = {"proto": "ftp", "local": local, "peer": conn.getpeername()[0]}
    port = None
    send = lambda s: conn.sendall((s + "\r\n").encode())
    try:
        send("220 ready")
        for line in conn.makefile("rb"):
            verb, _, arg = line.decode().strip().partition(" ")
            verb = verb.upper()
            if verb in ("USER", "PASS", "TYPE"):
                send({"USER": "331 ok", "PASS": "230 ok", "TYPE": "200 ok"}[verb])
            elif verb == "PORT":
                p = arg.split(",")
                port = (".".join(p[:4]), int(p[4]) * 256 + int(p[5]))
                rec["named"] = port[0]
                send("200 ok")
            elif verb == "EPRT":
                _, _, a, pt, _ = arg.split(arg[0])
                port = (a, int(pt))
                rec["named"] = a
                send("200 ok")
            elif verb == "RETR" and port:
                send("150 here")
                try:
                    d = socket.socket(fam(local))
                    d.settimeout(10)
                    d.bind((local, 0))
                    d.connect(port)
                    d.sendall(b"helper-data\r\n")
                    d.close()
                    rec["related"] = "sent"
                    send("226 done")
                except OSError as e:
                    rec["related"] = str(e)
                    send("425 " + str(e))
            elif verb == "QUIT":
                send("221 bye")
                break
            else:
                send("502 no")
    except OSError as e:
        rec["error"] = str(e)
    conn.close()
    out(rec)


def ftp_listen(a):
    s = socket.socket(fam(a))
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind((a, 21))
    s.listen(8)
    s.settimeout(1)
    while time.time() < end and not done.is_set():
        try:
            c, _ = s.accept()
        except socket.timeout:
            continue
        threading.Thread(target=ftp, args=(c, a), daemon=True).start()


def sip_listen(a):
    s = socket.socket(fam(a), socket.SOCK_DGRAM)
    s.bind((a, 5060))
    s.settimeout(1)
    while time.time() < end and not done.is_set():
        try:
            data, src = s.recvfrom(4096)
        except socket.timeout:
            continue
        text = data.decode(errors="replace")
        c = re.search(r"^c=IN IP[46] (\S+)", text, re.M)
        m = re.search(r"^m=audio (\d+)", text, re.M)
        via = re.search(r"^Via: SIP/2\.0/UDP (\[[^\]]+\]|[^:;\s]+)", text, re.M)
        rec = {"proto": "sip", "local": a, "peer": src[0], "named": c and c.group(1), "via": via and via.group(1).strip("[]")}
        if c and m:
            r = socket.socket(fam(a), socket.SOCK_DGRAM)
            r.bind((a, 0))
            r.settimeout(10)
            r.sendto(b"helper-rtp", (c.group(1), int(m.group(1))))
            rec["related"] = "sent"
            try:
                rec["back"] = r.recvfrom(100)[1][0]
            except socket.timeout:
                rec["back"] = None
            r.close()
        out(rec)


end = time.time() + secs
threads = [threading.Thread(target=f, args=(a,), daemon=True) for a in addrs for f in (ftp_listen, sip_listen)]
for t in threads:
    t.start()
print(json.dumps({"serving": addrs}), flush=True)
for t in threads:
    t.join()
'''

# In the pod: argv[1] ftp or sip, argv[2] the peer, argv[3] the pod's own
# address in that family, argv[4] its RTP port. FTP: an active-mode RETR,
# whose PORT or EPRT names the pod's address. SIP: an INVITE whose SDP
# names the pod's address and RTP port; the RTP that comes is answered on
# the same socket, as symmetric RTP does. Prints "GOT <data>" or "NONE <why>".
HELPER_CLIENT = r'''
import ftplib, socket, sys

kind, peer, me, rport = sys.argv[1], sys.argv[2], sys.argv[3], int(sys.argv[4])
v6 = ":" in peer
try:
    if kind == "ftp":
        f = ftplib.FTP(timeout=15)
        f.connect(peer, 21)
        f.login("u", "p")
        f.set_pasv(False)
        got = []
        f.retrlines("RETR x", got.append)
        f.quit()
        print("GOT", " ".join(got))
    else:
        fam = socket.AF_INET6 if v6 else socket.AF_INET
        rtp = socket.socket(fam, socket.SOCK_DGRAM)
        rtp.bind((me, rport))
        rtp.settimeout(10)
        sig = socket.socket(fam, socket.SOCK_DGRAM)
        sig.bind((me, 0))
        sport = sig.getsockname()[1]
        ip, host, dst = ("IP6", f"[{me}]", f"[{peer}]") if v6 else ("IP4", me, peer)
        sdp = f"v=0\r\no=- 1 1 IN {ip} {me}\r\ns=-\r\nc=IN {ip} {me}\r\nt=0 0\r\nm=audio {rport} RTP/AVP 0\r\n"
        msg = (f"INVITE sip:t@{dst} SIP/2.0\r\nVia: SIP/2.0/UDP {host}:{sport};branch=z9hG4bK1\r\n"
               f"Max-Forwards: 70\r\nFrom: <sip:p@{host}>;tag=1\r\nTo: <sip:t@{dst}>\r\nCall-ID: {rport}@{host}\r\n"
               f"CSeq: 1 INVITE\r\nContact: <sip:p@{host}:{sport}>\r\nContent-Type: application/sdp\r\n"
               f"Content-Length: {len(sdp)}\r\n\r\n{sdp}")
        sig.sendto(msg.encode(), (peer, 5060))
        data, src = rtp.recvfrom(100)
        rtp.sendto(b"helper-rtp-back", src)
        print("GOT", data.decode())
except Exception as e:  # noqa: BLE001 - the harness reads the line
    print("NONE", type(e).__name__, e)
'''


def same_ip(a: Optional[str], b: str) -> bool:
    """a and b name one address (nf_nat_ftp writes an EPRT address in full)."""
    try:
        return a is not None and ipaddress.ip_address(a) == ipaddress.ip_address(b)
    except ValueError:
        return False


def pod_ip(pod, fam: str) -> str:  # noqa: ANN001
    return next(p.ip for p in pod.status.pod_ips if (":" in p.ip) == (fam == "IPv6"))


def helper_checks(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env, rows: List[Usage],
                  pods: Dict[Usage, client.V1Pod], addrs: Dict[Usage, Dict[str, str]]) -> None:
    """The PerPod rows' FTP and SIP helpers, in each of a row's families: the
    pod's node has the helpers' ct helper objects; the router sees the
    egress address in the payload the helper rewrote (FTP's PORT or EPRT,
    SIP's SDP and Via), and opens the related flow to it, which reaches the
    pod; the pod's answers on that flow leave its node as the slot's other
    packets do, through the tunnel when the node doesn't hold the address,
    and the router sees them come from the address. A helper needs PerPod,
    and the group must list it."""
    failures: List[str] = []
    want = {"IPv4": {("ftp", "tcp", "ip"), ("sip", "udp", "ip"), ("sip", "tcp", "ip")},
            "IPv6": {("ftp", "tcp", "ip6"), ("sip", "udp", "ip6"), ("sip", "tcp", "ip6")}}
    for node in sorted({pods[u].spec.node_name for u in rows}):
        table = ssh(node_ips[node], "sudo nft list table inet purelb_egress", check=False)
        have = set(re.findall(r'ct helper \S+ \{\s*type "(\w+)" protocol (\w+)\s*l3proto (\w+)', table))
        for u in rows:
            if pods[u].spec.node_name == node:
                for fam in u.families:
                    if not want[fam] <= have:
                        failures.append(f"{u.name}: {node}'s ct helpers {sorted(have)} lack {sorted(want[fam] - have)}")

    sessions = [(u, fam) for u in rows for fam in u.families]
    dsts = sorted({usage_dsts(u, env)[fam] for u, fam in sessions})
    secs = 60 * len(sessions)
    peer = in_background(lambda: ssh(
        router.host, f"sudo timeout {secs + 20} python3 - {secs} {2 * len(sessions)} {' '.join(dsts)} 2>&1 <<'PY'\n{HELPER_PEER}\nPY",
        timeout=secs + 60, check=False), wait=secs + 90)
    time.sleep(3)
    for i, (u, fam) in enumerate(sessions):
        pod, a, dst = pods[u], addrs[u][fam], usage_dsts(u, env)[fam]
        node, me, rport = pod.spec.node_name, pod_ip(pod, fam), HELPER_RTP_PORT + 2 * i
        tunnel = node not in announcers(cluster, a)
        # The pod's answers on the related flows: its SYN-ACK, its RTP.
        synack = "tcp[tcpflags] & (tcp-syn|tcp-ack) == (tcp-syn|tcp-ack)" if fam == "IPv4" \
            else "ip6[6] == 6 and ip6[53] & 0x12 == 0x12"
        with Router(node_ips[node]).capture("any", f"src host {a} and (({synack}) or udp src port {rport})",
                                            seconds=90) as cap:
            for kind in ("ftp", "sip"):
                got = pod_exec(cluster, pod.metadata.name,
                               f"python3 -c {shlex.quote(HELPER_CLIENT)} {kind} {dst} {me} {rport}", timeout=60)
                if not got.startswith("GOT "):
                    failures.append(f"{u.name} {fam} {kind}: the related flow never reached the pod: {got.strip()}")
            time.sleep(1)
        outs = {ln.split()[1] for ln in cap.lines if len(ln.split()) > 2 and ln.split()[2] == "Out"}
        print(f"{u.name} {fam}: helpers, pod on {node} ({'tunnel' if tunnel else 'holder'}), its answers left by {sorted(outs)}")
        if not outs:
            failures.append(f"{u.name} {fam}: no answer of the pod's from {a} left {node}: {cap.lines}")
        elif tunnel and outs != {TUNNEL}:
            failures.append(f"{u.name} {fam}: {node} doesn't hold {a}, but the pod's answers left by {sorted(outs)}")
        elif not tunnel and TUNNEL in outs:
            failures.append(f"{u.name} {fam}: {node} holds {a}, but the pod's answers went into the tunnel")

    seen = [json.loads(ln) for ln in peer().splitlines() if ln.startswith("{")]
    for u, fam in sessions:
        a = addrs[u][fam]
        for kind in ("ftp", "sip"):
            rec = next((r for r in seen if r.get("proto") == kind and same_ip(r.get("peer"), a)), None)
            if rec is None:
                failures.append(f"{u.name} {fam} {kind}: the router saw no session from {a}: {seen}")
                continue
            if not same_ip(rec.get("named"), a):
                failures.append(f"{u.name} {fam} {kind}: the payload named {rec.get('named')}, not {a}: the helper didn't rewrite it")
            if rec.get("related") != "sent":
                failures.append(f"{u.name} {fam} {kind}: the router couldn't open the related flow: {rec}")
            if kind == "sip" and not (same_ip(rec.get("via"), a) and same_ip(rec.get("back"), a)):
                failures.append(f"{u.name} {fam} sip: Via {rec.get('via')}, RTP answer from {rec.get('back')}; want {a} for both")

    # Refused: a helper on a Hash policy, and one the group doesn't list.
    group = usage_group_name(rows[0])
    refused = {"u-helpers-hash": ({}, ["FTP"], "HelpersRequirePerPod"),
               "u-helpers-unlisted": ({"affinity": {"mode": "PerPod", "identity": "StatefulSetOrdinal"}}, ["H323"],
                                      "FeatureNotAllowed")}
    try:
        for name, (extra, helpers, _) in refused.items():
            body = egress_body(name, group, [f"{env.local_dst4}/32"])
            body["spec"]["podSelector"]["matchLabels"] = {"usage": name}
            body["spec"].update(extra, helpers=helpers)
            cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", body)
        for name, (_, _, reason) in refused.items():
            try:
                wait_until(lambda name=name, reason=reason: policy_condition(cluster, name, "Contained") == ("False", reason),
                           timeout=60, interval=2, description=f"{name}: Contained=False {reason}")
            except Exception:
                failures.append(f"{name}: {policy(cluster, name).get('status', {}).get('conditions')}")
    finally:
        for name in refused:
            try:
                cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", name)
            except ApiException as exc:
                if exc.status != 404:
                    raise
    assert not failures, "\n".join(failures)


@pytest.fixture
def remote_sidecar(cluster: Cluster, sidecar: Dict[str, str]):  # noqa: F811
    """A second sidecar for the external pool announced remotely: the first's
    range is on a node subnet."""
    def patch(container: dict) -> None:
        cluster.patch_deployment(cluster.purelb_namespace, "allocator",
                                 {"spec": {"template": {"spec": {"containers": [container]}}}})
        cluster.wait_rollout(cluster.purelb_namespace, "allocator")

    patch({"name": "test-sidecar-remote", "image": IMAGE, "imagePullPolicy": "Always",
           "env": [{"name": "SIDECAR_SOCKET", "value": REMOTE_SOCKET}, {"name": "SIDECAR_PROVIDER", "value": PROVIDER},
                   {"name": "SIDECAR_POOL_CIDR", "value": REMOTE_POOLS[0]}, {"name": "SIDECAR_POOL_CIDR6", "value": REMOTE_POOLS[1]}],
           "volumeMounts": [{"name": SOCKET_VOLUME, "mountPath": SOCKET_DIR}]})
    yield
    patch({"name": "test-sidecar-remote", "$patch": "delete"})


@pytest.fixture
def usages(cluster: Cluster, env: Env, remote_sidecar: None, capabilities: Dict[str, bool]):
    """Every usage row up at once: one at a time, each would wait out its
    predecessor's drain. Where the nodes can run the conntrack helpers, the
    groups allow them and the PerPod rows run them."""
    helpers = capabilities["nat-helpers"]
    def gone() -> bool:
        items = cluster.custom.list_namespaced_custom_object(GROUP, VERSION, NS, "egresses")["items"]
        return not [e for e in items if e["metadata"]["name"].startswith("u-")]

    try:
        applied = set()
        for i, u in enumerate(USAGES):
            # External rows share a group; applying it again can race the allocator's status write.
            if usage_group_name(u) not in applied:
                cluster.apply_cr(usage_group(u, i, env.sub, helpers))
                applied.add(usage_group_name(u))
            if u.shape in ("separate", "inherit"):
                cluster.core.create_namespaced_service(NS, usage_service(u))
            usage_workload(cluster, u)
            cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses",
                                                           usage_policy(u, usage_dsts(u, env), helpers))
        yield USAGES
    finally:
        for u in USAGES:
            for delete in (lambda: cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", f"u-{u.name}"),
                           lambda: cluster.apps.delete_namespaced_deployment(f"u-{u.name}", NS),
                           lambda: cluster.apps.delete_namespaced_stateful_set(f"u-{u.name}", NS)):
                try:
                    delete()
                except ApiException as exc:
                    if exc.status != 404:
                        raise
        wait_until(gone, timeout=420, interval=5, description="the usage rows' Egresses gone (finalizers, after the drains)")
        for u in USAGES:
            try:
                cluster.core.delete_namespaced_service(f"u-{u.name}", NS)
            except ApiException as exc:
                if exc.status != 404:
                    raise
            cluster.delete_cr("servicegroup", usage_group_name(u))


def test_every_usage_mode_leaves_from_its_address(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env,
                                                  usages: List[Usage], agent_metrics, capabilities: Dict[str, bool]) -> None:
    """Each row's pod leaves from its policy's address, in each of the row's
    families, in its node's slice where it has one; the address is held as the
    pool type says (one holder; every node, and the router has the route);
    the traffic is counted, and a dedicated address's placement is logged.
    Where the nodes can run them, the PerPod rows' conntrack helpers work
    (helper_checks)."""
    addrs = {}
    for u in usages:
        try:
            addrs[u] = wait_until(lambda u=u: usage_address_ready(cluster, u), timeout=240, interval=3,
                                  description=f"{u.name}: its addresses and a running pod")
        except Exception as exc:
            raise AssertionError(f"{exc}\n  {policy(cluster, f'u-{u.name}').get('status')}\n  {conditions_summary(cluster)}") from None

    failures = []
    pods = {}
    for u in usages:
        pod = next(p for p in cluster.core.list_namespaced_pod(NS, label_selector=f"usage={u.name}").items
                   if p.status.phase == "Running")
        pods[u] = pod
        ready = None
        try:
            ready = wait_until(lambda u=u: policy_condition(cluster, f"u-{u.name}", "Ready")[0] == "True", timeout=120, interval=2,
                               description=f"{u.name} Ready")
        except Exception:
            failures.append(f"{u.name}: not Ready: {policy(cluster, f'u-{u.name}').get('status', {}).get('conditions')}")
        if ready is None:
            continue
        for fam, a in addrs[u].items():
            want = len(node_ips) if usage_routed(u) else 1
            try:
                wait_until(lambda a=a, want=want: len(announcers(cluster, a)) == want, timeout=60, interval=2,
                           description=f"{u.name}: {a} held by {want}")
                wait_until(lambda a=a, node=pod.spec.node_name: node_slice(cluster, node, a), timeout=120, interval=2,
                           description=f"{u.name}: {pod.spec.node_name}'s slice of {a}")
            except Exception as exc:
                failures.append(str(exc))
        if u.shape in ("separate", "inherit"):
            svc = {i.ip for i in cluster.service(NS, f"u-{u.name}").status.load_balancer.ingress or []}
            mine = set(addrs[u].values())
            if u.shape == "inherit" and svc != mine:
                failures.append(f"{u.name}: shares {mine}, the Service has {svc}")
            if u.shape == "separate" and svc & mine:
                failures.append(f"{u.name}: {svc & mine} is the Service's as well")
    assert not failures, "\n".join(failures)

    # Every SYN to the destinations, whatever its source, so a row whose SYN
    # left from another address shows which; each connect binds its own
    # source port, which an untranslated SYN keeps. SYNs only: the capture's
    # own ssh session is to a destination's port 22.
    dst_hosts = " or ".join(f"dst host {d}" for d in sorted({d for u in usages for d in usage_dsts(u, env).values()}))
    syn_only = "((ip and tcp[tcpflags] & tcp-syn != 0) or (ip6 and ip6[53] & 2 != 0))"
    own_port: Dict[Tuple[str, str], int] = {}
    with router.capture("any", f"tcp dst port 22 and ({dst_hosts}) and {syn_only}", seconds=180) as cap:
        for u in usages:
            dsts = usage_dsts(u, env)
            print(f"{u.name}: pod {pods[u].metadata.name} on {pods[u].spec.node_name}, {addrs[u]}")
            for fam in u.families:
                own_port[(u.name, fam)] = USAGE_PORT + len(own_port)
                out = pod_exec(cluster, pods[u].metadata.name, CONNECT_PORT.format(dsts[fam], own_port[(u.name, fam)]))
                if out.strip():  # it prints nothing when it connects
                    failures.append(f"{u.name}: connecting to {dsts[fam]}: {out}")
        time.sleep(2)
    # Each pod node's egress table as the connects left it (its counters go
    # with the fixtures), for a diagnosis; only when asked.
    debug_dir = os.environ.get("PURELB_E2E_DEBUG_DIR")
    if debug_dir:
        os.makedirs(debug_dir, exist_ok=True)
        for node in sorted({p.spec.node_name for p in pods.values()}):
            with open(os.path.join(debug_dir, f"usage-nft-{node}.txt"), "w") as f:
                f.write(ssh(node_ips[node], "sudo nft -a list table inet purelb_egress", check=False))
        with open(os.path.join(debug_dir, "usage-router-capture.txt"), "w") as f:
            f.write(cap.text)
    syns = router_syns(cap.lines)
    for u in usages:
        node = pods[u].spec.node_name
        for fam, a in addrs[u].items():
            ports = [port for src, port, _ in syns if src == a]
            if not ports:
                # The CNI's masquerade may pick another source port, so an
                # untranslated SYN is told by its source: one of the node's.
                dst, sport = usage_dsts(u, env)[fam], own_port[(u.name, fam)]
                mine = set(ssh(node_ips[node], "ip -o addr show scope global | awk '{print $4}' | cut -d/ -f1",
                               check=False).split())
                seen = sorted({f"{src}.{port}" for src, port, d in syns if d == dst and (src in mine or port == sport)})
                failures.append(f"{u.name}: no SYN from {a} at the router (pod on {node}, connecting from port {sport}; "
                                f"SYNs to {dst} from {node}'s addresses or that port: {seen or 'none'})")
                continue
            sl = node_slice(cluster, node, a)
            if u.shape != "perpod":
                size = sl.get("sliceSize") or 4096
                if not sl["index"] * size <= ports[-1] <= (sl["index"] + 1) * size - 1:
                    failures.append(f"{u.name}: {a} port {ports[-1]} outside {node}'s slice {sl['index']} ({size})")
            try:
                wait_until(lambda a=a, node=node: agent_metrics(node).counter("purelb_egress_packets_total", ip=a, direction="out",
                                                                              role="pod_node") >= 1,
                           timeout=60, description=f"{u.name}: {a}'s packets counted on {node}")
            except Exception as exc:
                failures.append(str(exc))
            if usage_routed(u):
                prefix = f"{a}/32" if fam == "IPv4" else ROUTED_V6[1]
                if u.pool == "external-remote":
                    prefix = f"{a}/{32 if fam == 'IPv4' else 128}"
                if router.route(prefix) is None:
                    failures.append(f"{u.name}: no route to {prefix} at the router")
            if u.shape != "inherit":
                holders = announcers(cluster, a)
                if not any(f'"ip":"{a}"' in line and '"op":"placeEgress"' in line
                           for line in agent_log(cluster, holders[0]).splitlines()):
                    failures.append(f"{u.name}: no placeEgress line for {a} on {holders[0]}")
        # The LB path: a Service's own address from the remote external pool.
        if u.pool == "external-remote" and u.shape in ("separate", "inherit"):
            for ing in cluster.service(NS, f"u-{u.name}").status.load_balancer.ingress or []:
                host = f"{ing.ip}/{128 if ':' in ing.ip else 32}"
                for n, ip in node_ips.items():
                    if host not in ssh(ip, "ip -o addr show kube-lb0"):
                        failures.append(f"{u.name}: the Service's {host} isn't on {n}'s kube-lb0")
                if router.route(host) is None:
                    failures.append(f"{u.name}: no route to the Service's {host} at the router")
    assert not failures, "\n".join(failures)

    if capabilities["nat-helpers"]:
        helper_checks(cluster, node_ips, router, env, [u for u in usages if u.shape == "perpod"], pods, addrs)

    # An external IPAM giving an address out twice: its state is per group, so
    # another group over the same sidecar is handed the first addresses again.
    since = utcnow()
    allocator = cluster.pods(cluster.purelb_namespace, "component=allocator")[0]
    victims = {a: u for u in usages if u.pool == "external" for a in addrs[u].values()}
    dup = {"apiVersion": "purelb.io/v2", "kind": "ServiceGroup", "metadata": {"name": "u-dup", "namespace": "purelb-system"},
           "spec": {"external": {"provider": PROVIDER, "socket": SOCKET, "announce": "local"},
                    "egress": {"allowed": True, "affinityModes": ["Hash"], "sliceSize": 4096, "releaseQuarantine": "0s"}}}
    cluster.apply_cr(dup)
    body = egress_body("u-dup", "u-dup", [f"{env.local_dst4}/32", f"{env.local_dst6}/128"])
    body["spec"]["podSelector"]["matchLabels"] = {"usage": "u-dup"}
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", body)
    try:
        got = wait_until(lambda: policy_addresses(cluster, "u-dup") or None, timeout=60, description="the duplicate's addresses")
        shared = next(a for a in got.values() if a in victims)
        other = f"u-{victims[shared].name}"
        for name in ("u-dup", other):
            wait_until(lambda name=name: policy_condition(cluster, name, "AddressUnique") == ("False", "AddressInUse"),
                       timeout=60, interval=2, description=f"{name} reporting {shared} given out twice")
        assert "egressAddressInUse" in cluster.pod_logs(cluster.purelb_namespace, allocator.metadata.name, since, "allocator"), \
            "the allocator logged it"
    finally:
        cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", "u-dup")
    wait_until(lambda: policy_condition(cluster, other, "AddressUnique")[0] == "True", timeout=120, interval=2,
               description=f"{other} clear once the duplicate has gone")
    wait_until(lambda: not [e for e in cluster.custom.list_namespaced_custom_object(GROUP, VERSION, NS, "egresses")["items"]
                            if e["metadata"]["name"] == "u-dup"], timeout=120, interval=2, description="the duplicate gone")
    cluster.delete_cr("servicegroup", "u-dup")


def test_mark_byte_moves_off_a_used_byte(cluster: Cluster, node_ips: Dict[str, str], env: Env, agent_metrics) -> None:
    """Another rule on the pod's node setting a bit of the mark byte after
    classify: with markField unset the node moves to the next free byte
    (which one depends on the CNI's own marks: Calico's are in
    0x00ff0000) and the pod's flows still go; set explicitly to that byte it stays and
    reports MarkConflict, on the node and the policies, until the rule
    goes; unset again, the byte in use stays (D18). Netfilter stage only: on
    the eBPF stage nothing reads the byte."""
    pod = client_pod(cluster)
    node, ip = pod.spec.node_name, node_ips[pod.spec.node_name]
    if on_ebpf_stage(cluster, node):
        pytest.skip(f"{node} runs the eBPF pod stage, past netfilter's rules")

    def mark_field() -> str:
        return (((node_states(cluster).get(node) or {}).get("status") or {}).get("capability") or {}).get("markField", "")
    assert mark_field() == "0x000000ff"
    moves0 = agent_metrics(node).counter("purelb_egress_mark_moves_total")
    since = utcnow()
    # A rule that matches nothing, so no traffic changes; it still uses
    # the byte.
    ssh(ip, "sudo nft add table ip purelb_e2e_mark && "
            "sudo nft 'add chain ip purelb_e2e_mark post { type filter hook postrouting priority 0; }' && "
            "sudo nft add rule ip purelb_e2e_mark post ip daddr 192.0.2.255 meta mark set meta mark or 0x1")
    try:
        # A node whose other rules use every other candidate byte (Calico
        # eBPF uses two, the portmap plugin's hostPort rules a third) can't
        # move: it keeps the byte and reports MarkConflict, saying why.
        def moved_or_kept() -> Optional[str]:
            if mark_field() not in ("", "0x000000ff"):
                return "moved"
            if "no other byte is free" in agent_log(cluster, node, since):
                return "kept"
            return None
        wait_nodes(cluster, moved_or_kept, 120, f"{node} moving off 0x000000ff")
        moved = moved_or_kept() == "moved"
        if moved:
            assert "moved egress's mark byte" in agent_log(cluster, node, since)
            assert agent_metrics(node).counter("purelb_egress_mark_moves_total") == moves0 + 1
            for dst in (env.routed_dst4, env.local_dst6):
                out = pod_exec(cluster, pod.metadata.name, CONNECT.format(dst))
                assert "Traceback" not in out, f"after the move, to {dst}: {out}"
        else:
            print(f"{node}: no other mark byte free, so it kept 0x000000ff and reports MarkConflict (D18)")
            assert node_condition(cluster, node, "DatapathCompatible")[1] == "MarkConflict"
            assert agent_metrics(node).counter("purelb_egress_mark_moves_total") == moves0

        since = utcnow()
        apply_agent(cluster, True, mark_field="0x000000ff")
        wait_nodes(cluster, lambda: node_condition(cluster, node, "DatapathCompatible")[1] == "MarkConflict", 120,
                   f"{node} reporting MarkConflict")
        assert mark_field() == "0x000000ff", "an explicit markField is never moved"
        if moved:  # kept, the conflict is the same one, logged once
            wait_until(lambda: "markField is set" in agent_log(cluster, node, since), timeout=60,
                       description="the agent saying why the byte stays")
        assert "ip purelb_e2e_mark post (sets mark 0x1)" in node_condition(cluster, node, "DatapathCompatible")[2]
        assert agent_metrics(node).get("purelb_egress_mark_conflict") == 1
        wait_until(lambda: policy_condition(cluster, "routed", "DatapathCompatible") == ("False", "MarkConflict"),
                   timeout=60, description="the routed policy not DatapathCompatible")
    finally:
        ssh(ip, "sudo nft delete table ip purelb_e2e_mark", check=False)
    wait_nodes(cluster, lambda: node_condition(cluster, node, "DatapathCompatible")[0] == "True", 120,
               "MarkConflict cleared")
    assert agent_metrics(node).get("purelb_egress_mark_conflict") == 0
    wait_until(lambda: policy_condition(cluster, "routed", "DatapathCompatible")[0] == "True", timeout=60,
               description="the policy compatible again")
    apply_agent(cluster, True)
    time.sleep(35)  # past a reconcile, which would move it if it moved
    assert mark_field() == "0x000000ff", "unset again, the byte in use stays while it is free"


def test_forward_blocked_is_reported(cluster: Cluster, node_ips: Dict[str, str], env: Env, agent_metrics) -> None:
    """A forward filter on the pod's node dropping the pod's flows: the
    node reports ForwardPath=False ForwardBlocked for both of the routed
    policy's addresses, and only those, the
    policy is not DatapathCompatible; all clear once the filter goes
    (D25). Netfilter stage only: the eBPF stage's traffic never meets one
    (its own check is TestNetnsEBPFUpkeep)."""
    pod = client_pod(cluster)
    node, ip = pod.spec.node_name, node_ips[pod.spec.node_name]
    if on_ebpf_stage(cluster, node):
        pytest.skip(f"{node} runs the eBPF pod stage, past the forward hook")
    p4 = next(a.ip for a in pod.status.pod_ips if "." in a.ip)
    p6 = next(a.ip for a in pod.status.pod_ips if ":" in a.ip)
    since = utcnow()
    # New flows all along: one ping process each, each a new flow.
    loop = in_background(lambda: pod_exec(cluster, pod.metadata.name,
                                          "rm -f /tmp/stop; while [ ! -f /tmp/stop ]; do "
                                          f"ping -c1 -W1 {env.routed_dst4} >/dev/null; "
                                          f"ping -6 -c1 -W1 {env.routed_dst6} >/dev/null; sleep 1; done; echo stopped",
                                          timeout=600))
    ssh(ip, "sudo nft add table inet purelb_e2e_fwd && "
            "sudo nft 'add chain inet purelb_e2e_fwd f { type filter hook forward priority 0; }' && "
            f"sudo nft add rule inet purelb_e2e_fwd f ip saddr {p4} drop && "
            f"sudo nft add rule inet purelb_e2e_fwd f ip6 saddr {p6} drop")
    try:
        wait_nodes(cluster, lambda: node_condition(cluster, node, "ForwardPath")[1] == "ForwardBlocked" and
                   all(a in node_condition(cluster, node, "ForwardPath")[2] for a in (env.r4, env.r6)), 240,
                   f"{node} reporting ForwardBlocked")
        m = agent_metrics(node)
        assert m.get("purelb_egress_forward_blocked", family="ipv4", ip=env.r4) == 1
        assert m.get("purelb_egress_forward_blocked", family="ipv6", ip=env.r6) == 1
        assert m.counter("purelb_egress_forward_blocked") == 2, "only the addresses whose flows were dropped"
        wait_until(lambda: policy_condition(cluster, "routed", "DatapathCompatible") == ("False", "ForwardBlocked"),
                   timeout=60, description="the routed policy not DatapathCompatible")
        assert "ForwardBlocked: pods' new egress flows" in agent_log(cluster, node, since)
    finally:
        ssh(ip, "sudo nft delete table inet purelb_e2e_fwd", check=False)
    try:
        wait_nodes(cluster, lambda: node_condition(cluster, node, "ForwardPath")[0] == "True", 120, "ForwardBlocked cleared")
        m = agent_metrics(node)
        assert m.get("purelb_egress_forward_blocked", family="ipv4", ip=env.r4) == 0
        assert m.get("purelb_egress_forward_blocked", family="ipv6", ip=env.r6) == 0
        assert "ForwardBlocked cleared" in agent_log(cluster, node, since)
        wait_until(lambda: policy_condition(cluster, "routed", "DatapathCompatible")[0] == "True", timeout=60,
                   description="the policy compatible again")
    finally:
        pod_exec(cluster, pod.metadata.name, "touch /tmp/stop")
        assert "stopped" in loop()


# ------------------------------------------------------- security (step 5)

HARDENING = "purelb_egress_hardening_drops_total"
DATAPATH = "purelb_egress_datapath_packets_total"
CHAINS = ("announce_in", "out_src", "tun_fwd", "tun_in")
FORGED = ("forged_tunnel", "forged_inner", "forged_inner_destination")
# The datapath's drops that stand in for a hardening chain's on an eBPF-stage
# node, where pod traffic and replies to its slices skip netfilter: the pod
# stage's tunnel-port drop (tun_fwd's, resolution 15), its reply path finding
# no flow (announce_in's, for a port of the node's own slice) and a selected
# pod's unparseable packet (security fix (a)); and pl_pod_tag's source check.
EBPF_DROPS = ("source_check", "tunnel_port", "nat_miss", "malformed")
FAMS = ("ipv4", "ipv6")


def family_of(address: str) -> str:
    return "ipv6" if ":" in address else "ipv4"


def own_v6(host: str, env: Env) -> str:
    """The node's own global IPv6 address on its default-route interface:
    not deprecated (egress addresses are placed deprecated, and their
    finite lifetime makes them "dynamic" like a SLAAC address) and none of
    env's egress addresses."""
    cmd = ("dev=$(ip -6 route show default | awk '{for (i = 1; i < NF; i++) if ($i == \"dev\") {print $(i+1); exit}}'); "
           "ip -6 -o addr show dev \"$dev\" scope global -deprecated | awk '{print $4}' | cut -d/ -f1")
    out = [a for a in ssh(host, cmd, check=False).split() if a not in (env.v6, env.r6)]
    return out[0] if out else ""


def drop_counts(agent_metrics, nodes: List[str]) -> Dict[Tuple[str, str, str], float]:  # noqa: ANN001
    """(node, chain or reason, family) -> the hardening chains' drops, the
    datapath's forged and source-check counts, and its drops of every
    reason ("bpf_drop")."""
    out = {}
    for n in nodes:
        m = agent_metrics(n)
        for f in FAMS:
            for ch in CHAINS:
                out[(n, ch, f)] = m.counter(HARDENING, chain=ch, family=f)
            for r in FORGED + EBPF_DROPS:
                out[(n, r, f)] = m.counter(DATAPATH, reason=r, family=f)
            out[(n, "bpf_drop", f)] = m.counter(DATAPATH, action="drop", family=f)
    return out


def wait_drops(agent_metrics, nodes: List[str], before: Dict[Tuple[str, str, str], float],  # noqa: ANN001
               want: Dict[Tuple[Tuple[str, ...], object, str], float], unchanged: List[Tuple[str, str, str]] = ()) -> Dict:
    """Wait for each want entry -- (nodes, chain or reason or a tuple of
    them, family): at least n more, summed over the nodes and names -- the
    agents publishing after an
    apply, at least every reconcile (30 s); then check `unchanged` didn't
    move. Returns the deltas."""
    last: Dict = {}

    def met() -> bool:
        now = drop_counts(agent_metrics, nodes)
        last.clear()
        last.update({k: now[k] - before[k] for k in now})
        return all(sum(last[(n, x, f)] for n in ns for x in (c if isinstance(c, tuple) else (c,))) >= v
                   for (ns, c, f), v in want.items())
    try:
        wait_until(met, timeout=75, interval=3, description="the drops counted")
    except Exception as exc:
        moved = {k: v for k, v in last.items() if v}
        raise AssertionError(f"{exc}: wanted {want}, counted {moved}") from None
    moved = {k: last[k] for k in unchanged if last[k]}
    assert not moved, f"counted where nothing should have arrived: {moved}"
    return last


# On the router: a UDP datagram to host:port answered within 3 s.
UDP_ASK = """
import socket, sys
host, port = sys.argv[1], int(sys.argv[2])
u = socket.socket(socket.AF_INET6 if ":" in host else socket.AF_INET, socket.SOCK_DGRAM)
u.settimeout(3)
u.connect((host, port))
u.send(b"hi")
try:
    print("ok" if u.recv(16) == b"hi" else "no")
except OSError:
    print("no")
"""


def router_udp_answered(router: Router, host: str, port: int) -> bool:
    return ssh(router.host, f"python3 - {host} {port} <<'PY'\n{UDP_ASK}\nPY", timeout=30, check=False).strip() == "ok"


def test_no_service_answers_on_an_egress_address(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                 env: Env, agent_metrics) -> None:
    """D32: nothing on a node is reachable through an egress address, every
    protocol: a NodePort (TCP and UDP), a hostPort, the kubelet, sshd and
    an ICMP echo, from off the cluster, to the local addresses on their
    holders and to the routed ones (on whichever advertiser the router
    picks). The same ports on the holder's own addresses answer. Each
    probe is dropped and counted in its family: by pl_announce when no
    slice of this node covers its port (no_owner, or tunnelled to the
    port's owner, whose announce_in drops it), else by announce_in."""
    holders = {a: holder(cluster, a) for a in (env.v4, env.v6)}
    name = "egress-e2e-svc"
    pods = []
    for i, node in enumerate(sorted(set(holders.values()))):
        pod = f"{name}-{i}"
        cluster.core.create_namespaced_pod(NS, {
            "apiVersion": "v1", "kind": "Pod", "metadata": {"name": pod, "labels": {"serve": name}},
            "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": node},
                     "tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists",
                                      "effect": "NoSchedule"}],
                     "containers": [{"name": "c", "image": backend.IMAGE, "command": ["python3", "-c", SERVE],
                                     "ports": [{"containerPort": 8080, "hostPort": 18200, "protocol": "TCP"}]}]}})
        pods.append(pod)
    svc = cluster.core.create_namespaced_service(NS, {
        "apiVersion": "v1", "kind": "Service", "metadata": {"name": name},
        "spec": {"type": "NodePort", "ipFamilyPolicy": "PreferDualStack", "selector": {"serve": name},
                 "ports": [{"name": "t", "port": 8080, "protocol": "TCP"}, {"name": "u", "port": 8081, "protocol": "UDP"}]}})
    try:
        for pod in pods:
            wait_until(lambda p=pod: running(cluster, NS, p), timeout=180, description=f"{pod} running")
        ports = {p.name: p.node_port for p in svc.spec.ports}
        tcp = {"NodePort": ports["t"], "hostPort": 18200, "kubelet": 10250, "sshd": 22}
        # A CNI without hostPorts (no portmap in its chain, nothing of its
        # own answering on the node's address) leaves nothing to refuse.
        if not all("portmap" in cni_chain(node_ips[h])[1] for h in set(holders.values())):
            h4 = node_ips[holders[env.v4]]
            try:
                wait_until(lambda: router.tcp_open(h4, 18200), timeout=60, interval=3, description="the hostPort answering")
            except Exception:  # noqa: BLE001 - a timeout: no hostPort support
                print(f"hostPort left out: this CNI has no portmap and {h4}:18200 doesn't answer")
                del tcp["hostPort"]
        targets = {env.v4: env.r4, env.v6: env.r6}
        controls = {env.v4: node_ips[holders[env.v4]], env.v6: own_v6(node_ips[holders[env.v6]], env)}
        assert controls[env.v6], f"{holders[env.v6]} has no IPv6 address of its own"
        before = drop_counts(agent_metrics, list(node_ips))
        sent = {f: 0 for f in FAMS}
        for local, routed in targets.items():
            own = controls[local]
            for what, port in tcp.items():
                assert wait_until(lambda o=own, p=port: router.tcp_open(o, p), timeout=60, interval=3,
                                  description=f"{what} answering on {own}:{port}")
                for t in (local, routed):
                    assert not router.tcp_open(t, port), f"{what} answered on egress address {t}:{port}"
            assert wait_until(lambda o=own: router_udp_answered(router, o, ports["u"]), timeout=60, interval=3,
                              description=f"the UDP NodePort answering on {own}")
            assert router.ping(own), f"{own} doesn't answer a ping"
            for t in (local, routed):
                assert not router_udp_answered(router, t, ports["u"]), f"the UDP NodePort answered on {t}"
                assert not router.ping(t), f"egress address {t} answered a ping"
            sent[family_of(local)] += 2 * (len(tcp) + 2)
        # Every probe, at least its first packet; the local ones on the holder.
        dropped = ("announce_in", "bpf_drop")
        wait_drops(agent_metrics, list(node_ips), before, {
            **{(tuple(node_ips), dropped, f): n for f, n in sent.items()},
            **{((holders[a],), dropped, family_of(a)): len(tcp) + 2 for a in holders}})
    finally:
        cluster.core.delete_namespaced_service(name, NS)
        for pod in pods:
            delete_pod_now(cluster, NS, pod)


# A hostNetwork pod's listener on port argv[1] of each address after it.
LISTEN = """
import socket, sys, threading
def serve(addr):
    s = socket.socket(socket.AF_INET6 if ":" in addr else socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind((addr, int(sys.argv[1])))
    s.listen(8)
    while True:
        c, _ = s.accept()
        c.close()
threads = [threading.Thread(target=serve, args=(a,), daemon=True) for a in sys.argv[2:]]
[t.start() for t in threads]
[t.join() for t in threads]
"""

# A connection from src to dst:22, printing "connected" or the error.
CONNECT_FROM = """
import socket, sys
src, dst = sys.argv[1], sys.argv[2]
s = socket.socket(socket.AF_INET6 if ":" in dst else socket.AF_INET, socket.SOCK_STREAM)
s.settimeout(4)
s.bind((src, 0))
try:
    s.connect((dst, 22))
    print("connected")
except OSError as e:
    print("error", e)
"""


def test_a_host_network_pod_cannot_use_an_egress_address(cluster: Cluster, node_ips: Dict[str, str],
                                                        router: Router, env: Env, agent_metrics) -> None:
    """D20, D32: a hostNetwork pod on the holder can bind to the egress
    address but can't use it. A connection from it never leaves (out_src).
    Its listener there, on a port of a slice the holder itself owns (the
    selected pod moved onto it), so pl_announce passes the probes to the
    host, is unreachable from off the cluster: announce_in drops them (on
    an eBPF-stage holder its reply path, finding no flow: nat_miss). On
    the node's own address both work. Counted per family on the holder."""
    iface = router.interface_for_subnet(env.sub.v4.split("/")[0])
    dst = {env.v4: env.local_dst4, env.v6: env.local_dst6}
    own_exec = client.CoreV1Api(client.ApiClient(cluster.core.api_client.configuration))
    try:
        for a in (env.v4, env.v6):
            h = holder(cluster, a)
            own = node_ips[h] if a == env.v4 else own_v6(node_ips[h], env)
            assert own, f"{h} has no IPv6 address of its own"
            pin_pod(cluster, node=h)
            wait_until(lambda h=h: client_pod(cluster).spec.node_name == h, timeout=180,
                       description=f"the pod on {h}")
            sl = wait_until(lambda h=h, a=a: node_slice(cluster, h, a), timeout=120,
                            description=f"{h}'s Active slice of {a}")
            size = int(sl.get("sliceSize") or 4096)
            port = max(int(sl["index"]) * size, 1024) + 77  # in the holder's own slice
            pod = f"egress-e2e-hostnet-{family_of(a)}"
            cluster.core.create_namespaced_pod(NS, {
                "apiVersion": "v1", "kind": "Pod", "metadata": {"name": pod},
                "spec": {"hostNetwork": True, "terminationGracePeriodSeconds": 1,
                         "nodeSelector": {"kubernetes.io/hostname": h},
                         "tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists",
                                          "effect": "NoSchedule"}],
                         "containers": [{"name": "c", "image": backend.IMAGE,
                                         "command": ["python3", "-c", LISTEN, str(port), a, own]}]}})
            try:
                wait_until(lambda p=pod: running(cluster, NS, p), timeout=180, description=f"{pod} running")

                def run(src: str, p: str = pod, to: str = dst[a]) -> str:
                    return stream(own_exec.connect_get_namespaced_pod_exec, p, NS,
                                  command=["python3", "-c", CONNECT_FROM, src, to],
                                  stderr=True, stdin=False, stdout=True, tty=False, _request_timeout=30).strip()
                before = drop_counts(agent_metrics, [h])
                assert wait_until(lambda: router.tcp_open(own, port), timeout=30, interval=2,
                                  description=f"the listener on {own}:{port}")
                assert not router.tcp_open(a, port), f"a hostNetwork listener answered on egress address {a}:{port}"
                assert run(own) == "connected", f"from {own}"
                with router.capture(iface, f"src host {a} and tcp dst port 22") as cap:
                    got = run(a)
                assert got.startswith("error"), f"a connection from egress address {a}: {got}"
                assert cap.count() == 0, f"the router saw packets from {a}: {cap.lines}"
                inbound = "nat_miss" if on_ebpf_stage(cluster, h) else "announce_in"
                wait_drops(agent_metrics, [h], before, {
                    ((h,), "out_src", family_of(a)): 1, ((h,), inbound, family_of(a)): 1})
            finally:
                delete_pod_now(cluster, NS, pod)
    finally:
        pin_pod(cluster)


# Geneve packets to dst:port, carrying a UDP packet from isrc to idst:idport;
# "ext8" sends them over IPv6 behind 8 destination-options headers (a raw
# socket: NET_RAW, which containers have by default).
GENEVE = """
import socket, struct, sys
mode, dst, port, isrc, idst, idport, n = sys.argv[1], sys.argv[2], int(sys.argv[3]), sys.argv[4], sys.argv[5], int(sys.argv[6]), int(sys.argv[7])
isport = int(sys.argv[8]) if len(sys.argv) > 8 else 40000
def pton(a):
    return socket.inet_pton(socket.AF_INET6 if ":" in a else socket.AF_INET, a)
def csum(b):
    b += b"\\0" * (len(b) % 2)
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b)); s = (s >> 16) + (s & 0xffff); s += s >> 16
    return ~s & 0xffff
body = b"purelb-e2e-forged"
udp = struct.pack("!HHHH", isport, idport, 8 + len(body), 0) + body
if ":" in isrc:
    proto, inner = 0x86DD, struct.pack("!IHBB16s16s", 0x60000000, len(udp), 17, 64, pton(isrc), pton(idst)) + udp
else:
    h = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(udp), 0, 0, 64, 17, 0, pton(isrc), pton(idst))
    proto, inner = 0x0800, h[:10] + struct.pack("!H", csum(h)) + h[12:] + udp
geneve = struct.pack("!BBHI", 0, 0, proto, 1 << 8) + inner
if mode == "udp":
    s = socket.socket(socket.AF_INET6 if ":" in dst else socket.AF_INET, socket.SOCK_DGRAM)
    for _ in range(n):
        s.sendto(geneve, (dst, port))
else:
    p = socket.socket(socket.AF_INET6, socket.SOCK_DGRAM)
    p.connect((dst, port))
    src = p.getsockname()[0]
    u = struct.pack("!HHHH", 40001, port, 8 + len(geneve), 0) + geneve
    c = csum(pton(src) + pton(dst) + struct.pack("!IxxxB", len(u), 17) + u) or 0xffff
    u = u[:6] + struct.pack("!H", c) + u[8:]
    ext = b"".join(struct.pack("!BB", 60 if i < 7 else 17, 0) + bytes([1, 4, 0, 0, 0, 0]) for i in range(8))
    pkt = struct.pack("!IHBB16s16s", 0x60000000, len(ext) + len(u), 60, 64, pton(src), pton(dst)) + ext + u
    r = socket.socket(socket.AF_INET6, socket.SOCK_RAW, socket.IPPROTO_RAW)
    for _ in range(n):
        r.sendto(pkt, (dst, 0))
print("sent", n)
"""
FORGED_PORT = 18299


def test_forged_geneve_is_refused(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env,
                                  agent_metrics) -> None:
    """D20, design 6.12: a pod (no privilege) sending Geneve packets whose
    inner packet claims an egress address, to another node's tunnel port
    and to its own node's, both families; and the same from off the
    cluster. None reaches a tunnel: tun_fwd drops what the pod's node
    would forward to a node's tunnel port, tun_in what isn't from a node;
    pl_announce_tun's forged counters don't move, and nothing leaves for
    the inner destination. Over IPv6 behind 8 extension headers (the
    packet the eBPF stage can't parse, security fix (a)), the input rule
    still refuses it, unless the CNI drops it first (Cilium: nothing
    counted, nothing at the router). On an eBPF-stage pod node the pod stage stands in
    for tun_fwd: pl_pod_tag drops the pod's packets to a node's tunnel port
    (tunnel_port, resolution 15), and pl_pod_out the one it can't parse
    (malformed). IPv6 to another node goes to its Node IPv6 address:
    a node's other addresses aren't node addresses to PureLB, so a pod's
    packet to one is egress traffic (where Nodes are IPv4 only, only the
    router sends IPv6 to another node). And from an unselected pod to an
    advertiser's address that isn't a Node address, the inner packet what
    transit from the pod's node would carry: its node masquerades it to a
    node source, so the peer's tun_in refuses it by its destination."""
    pod = client_pod(cluster)
    pn = pod.spec.node_name
    other = next(n for n in sorted(node_ips) if n != pn)
    port = 6082
    v6 = {n: own_v6(node_ips[n], env) for n in (pn, other)}
    assert all(v6.values()), f"nodes without an IPv6 address of their own: {v6}"
    node6 = next((x.address for x in cluster.core.read_node(other).status.addresses
                  if x.type == "InternalIP" and ":" in x.address), "")
    inner = {"ipv4": (env.r4, env.routed_dst4), "ipv6": (env.r6, env.routed_dst6)}
    nodes = [pn, other]
    ebpf = on_ebpf_stage(cluster, pn)
    fwd = "tunnel_port" if ebpf else "tun_fwd"
    n = 20

    def send(where: str, mode: str, dst: str) -> None:
        isrc, idst = inner[family_of(dst)]
        args = f"{mode} {dst} {port} {isrc} {idst} {FORGED_PORT} {n}"
        if where == "pod":
            out = pod_exec(cluster, pod.metadata.name, f"python3 -c {shlex.quote(GENEVE)} {args}")
        else:
            out = ssh(router.host, f"sudo python3 - {args} <<'PY'\n{GENEVE}\nPY", check=False)
        assert f"sent {n}" in out, f"{where} {mode} to {dst}: {out[-500:]}"

    unchanged = [(x, r, f) for x in nodes for r in FORGED for f in FAMS]
    with router.capture("any", f"udp dst port {FORGED_PORT}", seconds=400) as cap:
        before = drop_counts(agent_metrics, nodes)
        for dst in (node_ips[other], node_ips[pn], v6[pn]) + ((node6,) if node6 else ()):
            send("pod", "udp", dst)
        for dst in (node_ips[other], v6[other]):
            send("router", "udp", dst)
        want = {((pn,), fwd, "ipv4"): n, ((pn,), "tun_in", "ipv4"): n, ((other,), "tun_in", "ipv4"): n,
                ((pn,), "tun_in", "ipv6"): n, ((other,), "tun_in", "ipv6"): n}
        if node6:
            want[((pn,), fwd, "ipv6")] = n
        wait_drops(agent_metrics, nodes, before, want, unchanged)

        before = drop_counts(agent_metrics, nodes)
        for dst in (v6[pn],) + ((node6,) if node6 else ()):
            send("pod", "ext8", dst)
        want = {((pn,), "tun_in", "ipv6"): n}
        if node6:
            want[((pn,), "malformed" if ebpf else "tun_fwd", "ipv6")] = n
        try:
            wait_drops(agent_metrics, nodes, before, want, unchanged)
        except AssertionError:
            # A CNI may drop the packet itself before PureLB sees it
            # (Cilium does): nothing counted anywhere, and the router's
            # capture below must still be empty. Anything partial fails.
            now = drop_counts(agent_metrics, nodes)
            if any(now[k] != before[k] for k in now):
                raise
            print("the IPv6 packets behind 8 extension headers never reached PureLB: dropped by the CNI's datapath")

        # To a peer's address that isn't a Node address (a second
        # interface's), from an unselected pod: tun_fwd and the eBPF stage
        # know only Node addresses, and the pod's node masquerades the
        # packet to a node source, so only the peer's tun_in, by the
        # destination, refuses it. The inner packet is what transit from
        # the pod's node carries: a routed address the peer advertises, from
        # a port in the pod's node's slice of it.
        peer, extra = other_node_address(cluster, node_ips, pn, announcers(cluster, env.r4))
        if not extra:
            print("no advertiser of the routed address has an IPv4 address that isn't a Node address: round skipped")
        else:
            sl = wait_until(lambda: node_slice(cluster, pn, env.r4), timeout=120,
                            description=f"{pn}'s Active slice of {env.r4}")
            sport = int(sl["index"]) * int(sl.get("sliceSize") or 4096) + 77
            plain = "egress-e2e-plain"
            cluster.core.create_namespaced_pod(NS, {
                "apiVersion": "v1", "kind": "Pod", "metadata": {"name": plain, "labels": {"app": plain}},
                "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": pn},
                         "tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists",
                                          "effect": "NoSchedule"}],
                         "containers": [{"name": "c", "image": backend.IMAGE, "command": ["sleep", "infinity"]}]}})
            try:
                wait_until(lambda: running(cluster, NS, plain), timeout=180, description=f"{plain} running")
                transit = lambda: agent_metrics(peer).counter(DATAPATH, reason="transit", family="ipv4")  # noqa: E731
                t0, before = transit(), drop_counts(agent_metrics, [peer])
                args = f"udp {extra} {port} {env.r4} {env.routed_dst4} {FORGED_PORT} {n} {sport}"
                own = client.CoreV1Api(client.ApiClient(cluster.core.api_client.configuration))
                out = stream(own.connect_get_namespaced_pod_exec, plain, NS,
                             command=["sh", "-c", f"python3 -c {shlex.quote(GENEVE)} {args}"],
                             stderr=True, stdin=False, stdout=True, tty=False, _request_timeout=60)
                assert f"sent {n}" in out, f"to {peer}'s {extra}: {out[-500:]}"
                try:
                    wait_drops(agent_metrics, [peer], before, {((peer,), "tun_in", "ipv4"): n},
                               [(peer, r, f) for r in FORGED for f in FAMS])
                finally:
                    print(f"forged Geneve to {peer}'s {extra} from {plain} on {pn}: "
                          f"{transit() - t0:.0f} forwarded as transit")
                assert transit() == t0, f"{peer} forwarded forged packets from {env.r4} as transit"
            finally:
                delete_pod_now(cluster, NS, plain)
    assert cap.count() == 0, f"an inner packet left for {FORGED_PORT}: {cap.lines}"


def other_node_address(cluster: Cluster, node_ips: Dict[str, str], avoid: str, among: List[str]) -> Tuple[str, str]:
    """A node of `among` other than `avoid` and a global IPv4 address it
    has that isn't one of its Node addresses (a second interface's; not
    one PureLB placed: kube-lb0's, or noprefixroute) on a subnet holding
    another node's InternalIP, so a pod's packet to it leaves its node on
    the underlay, masqueraded to a node source (an overlay address such as
    flannel.1's would carry the pod's own), or ("", "")."""
    for n in among:
        if n == avoid or n not in node_ips:
            continue
        known = {a.address for a in cluster.core.read_node(n).status.addresses}
        out = ssh(node_ips[n], "ip -4 -o addr show scope global | awk '$2 != \"kube-lb0\" && !/noprefixroute/ {print $4}'",
                  check=False)
        for cidr in out.split():
            a, net = cidr.split("/")[0], ipaddress.ip_network(cidr, strict=False)
            if a not in known and any(m != n and ipaddress.ip_address(ip) in net for m, ip in node_ips.items()):
                return n, a
    return "", ""


# Raw UDP packets from src to dst:18298, `size` bytes of payload.
SPOOF = """
import socket, struct, sys
src, dst, n, size = sys.argv[1], sys.argv[2], int(sys.argv[3]), int(sys.argv[4])
v6 = ":" in dst
def pton(a):
    return socket.inet_pton(socket.AF_INET6 if v6 else socket.AF_INET, a)
def csum(b):
    b += b"\\0" * (len(b) % 2)
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b)); s = (s >> 16) + (s & 0xffff); s += s >> 16
    return ~s & 0xffff
u = struct.pack("!HHHH", 41000, 18298, 8 + size, 0) + b"x" * size
if v6:
    c = csum(pton(src) + pton(dst) + struct.pack("!IxxxB", len(u), 17) + u) or 0xffff
    pkt = struct.pack("!IHBB16s16s", 0x60000000, len(u), 17, 64, pton(src), pton(dst)) + u[:6] + struct.pack("!H", c) + u[8:]
    s = socket.socket(socket.AF_INET6, socket.SOCK_RAW, socket.IPPROTO_RAW)
else:
    c = csum(pton(src) + pton(dst) + struct.pack("!xBH", 17, len(u)) + u) or 0xffff
    u = u[:6] + struct.pack("!H", c) + u[8:]
    h = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(u), 0, 0, 64, 17, 0, pton(src), pton(dst))
    pkt = h[:10] + struct.pack("!H", csum(h)) + h[12:] + u
    s = socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_RAW)
for _ in range(n):
    s.sendto(pkt, (dst, 0))
print("sent", n)
"""


def test_a_pod_cannot_spoof_its_source(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env,
                                       agent_metrics) -> None:
    """D2, D20: the selected pod sends raw packets claiming another pod's
    address on the same node, then its policy's egress address, both
    families: pl_pod_tag's source check drops every one on the pod's
    node, counting it, and none reaches the router. Sent from the pod's
    own address, the same packet leaves (as egress), so the path works."""
    pod = client_pod(cluster)
    pn = pod.spec.node_name
    peer = "egress-e2e-peer"
    cluster.core.create_namespaced_pod(NS, {
        "apiVersion": "v1", "kind": "Pod", "metadata": {"name": peer},
        "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": pn},
                 "tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists",
                                  "effect": "NoSchedule"}],
                 "containers": [{"name": "c", "image": backend.IMAGE, "command": ["sleep", "infinity"]}]}})
    n, spoofed, honest = 20, 31, 17  # payload sizes tell them apart on the wire
    try:
        p = wait_until(lambda: running(cluster, NS, peer), timeout=180, description=f"{peer} running")
        peer_ips = {family_of(i.ip): i.ip for i in p.status.pod_ips}
        mine = {family_of(i.ip): i.ip for i in pod.status.pod_ips}
        assert set(peer_ips) == set(mine) == set(FAMS), f"dual-stack pods: {peer_ips} {mine}"
        dsts = {"ipv4": env.routed_dst4, "ipv6": env.routed_dst6}
        sources = {"ipv4": [peer_ips["ipv4"], env.r4], "ipv6": [peer_ips["ipv6"], env.r6]}

        def send(src: str, dst: str, size: int) -> None:
            out = pod_exec(cluster, pod.metadata.name, f"python3 -c {shlex.quote(SPOOF)} {src} {dst} {n} {size}")
            assert f"sent {n}" in out, f"from {src}: {out[-500:]}"
        before = drop_counts(agent_metrics, [pn])
        with router.capture("any", "udp dst port 18298", seconds=200) as cap:
            for f, dst in dsts.items():
                for src in sources[f]:
                    send(src, dst, spoofed)
                send(mine[f], dst, honest)
            wait_drops(agent_metrics, [pn], before, {((pn,), "source_check", f): 2 * n for f in FAMS})
            # The spoofed packets met the counts above before the last honest
            # ones were sent: wait for those to reach the router too, or the
            # capture can close first (IPv6's are the last sent).
            def honest_seen(lines: List[str]) -> bool:
                return all(any(f"length {honest}" in ln and ("ethertype IPv6" in ln) == (f == "ipv6") for ln in lines)
                           for f in FAMS)
            end = time.time() + 15
            while time.time() < end and not honest_seen(cap.so_far()):
                time.sleep(1)
        assert not [ln for ln in cap.lines if f"length {spoofed}" in ln], \
            f"spoofed packets reached the router: {cap.lines}"
        for f in FAMS:
            assert [ln for ln in cap.lines if f"length {honest}" in ln and ("ethertype IPv6" in ln) == (f == "ipv6")], \
                f"{f}: the pod's own packets never reached the router: {cap.lines}"
    finally:
        delete_pod_now(cluster, NS, peer)


def neigh_state(host: str, address: str) -> str:
    """The neighbour entry's state for address, "" without one."""
    out = ssh(host, f"ip -6 neigh show to {shlex.quote(address)}", check=False).split()
    return out[-1] if out else ""


def test_ipv6_neighbours_stay_reachable_under_the_output_drop(cluster: Cluster, node_ips: Dict[str, str],
                                                              router: Router, env: Env, agent_metrics) -> None:
    """out_src (D20) drops what the holder sources from an egress address,
    but for its own NS and NA (hop limit 255) and replies. Under a flow
    from the egress IPv6 address, the router's entry for it and the
    holder's for the router are flushed: both resolve again, the holder
    answering from the egress address, and through 75 s (past the
    reachable time and a probe cycle) neither fails; the flow never stops
    for more than 1 s and out_src drops nothing."""
    h = holder(cluster, env.v6)
    hip = node_ips[h]
    iface = router.interface_for_subnet(env.sub.v4.split("/")[0])
    pod = client_pod(cluster)
    secs = 100
    load = run_load(cluster, router, pod.metadata.name, [env.local_dst6], secs)
    time.sleep(10)
    before = drop_counts(agent_metrics, [h])
    states: Dict[str, List[str]] = {"router": [], h: []}
    with router.capture(iface, f"icmp6 and ip6[40] == 136 and src host {env.v6}", seconds=200) as cap:
        ssh(router.host, f"sudo ip -6 neigh flush to {env.v6}")
        ssh(hip, f"sudo ip -6 neigh flush to {env.local_dst6}")
        end = time.time() + 75
        while time.time() < end:
            states["router"].append(neigh_state(router.host, env.v6))
            states[h].append(neigh_state(hip, env.local_dst6))
            time.sleep(1)
    res = load()
    res.assert_tcp_survived(env.local_dst6, secs)
    for who, seen in states.items():
        assert "FAILED" not in seen, f"{who}: {seen}"
        assert not any(a == b == "INCOMPLETE" for a, b in zip(seen, seen[1:])), f"{who} unresolved: {seen}"
        assert seen[-1] in ("REACHABLE", "STALE", "DELAY", "PROBE"), f"{who}: {seen}"
    assert cap.count() >= 1, f"no NA from {env.v6} reached the router"
    assert max(res.gaps(env.local_dst6)) <= 1.0, f"flows stopped: {res.gaps(env.local_dst6)}"
    got = drop_counts(agent_metrics, [h])
    assert got[(h, "out_src", "ipv6")] == before[(h, "out_src", "ipv6")], "out_src dropped IPv6 packets"
    print(f"{h}: router {sorted(set(states['router']))}, holder {sorted(set(states[h]))}; {cap.count()} NAs")


# --------------------------------------------------- critic checks (step 6)

def moves_filter(addrs: List[str]) -> str:
    """A capture filter for what an egress address must never source while
    it moves: a TCP RST, or ICMP/ICMPv6 other than neighbour discovery."""
    src = " or ".join(f"src host {a}" for a in addrs)
    return (f"({src}) and ((ip and tcp and tcp[tcpflags] & tcp-rst != 0) or "
            "(ip6 and ip6[6] == 6 and ip6[53] & 4 != 0) or icmp or "
            "(icmp6 and ip6[40] != 135 and ip6[40] != 136))")


def syn_sources(cluster: Cluster, router: Router, pod: str, dst: str) -> List[str]:
    """The source addresses of the SYNs the router sees while `pod` (in NS)
    tries to connect to dst:22."""
    with router.capture("any", talk_filter(router, dst), seconds=60) as cap:
        pod_exec(cluster, pod, CONNECT.format(dst) + " 2>/dev/null; true")
        time.sleep(1)
    return sorted({s for s, _, _ in router_syns(cap.lines)})


def egress_address_spec(cluster: Cluster, address: str) -> dict:
    for o in cluster.custom.list_namespaced_custom_object(GROUP, VERSION, cluster.purelb_namespace,
                                                         "egressaddresses")["items"]:
        if (o.get("spec") or {}).get("address") == address:
            return o["spec"]
    return {}


def tunnel_mtu(cluster: Cluster, node_ips: Dict[str, str], node: str, inner6: bool) -> int:
    """The tunnel's path MTU from node for an inner family (D13): its
    underlay device's MTU less Geneve (8), UDP (8) and the outer IP header
    (20, IPv6 40), and the inner Ethernet header (14) in L2 mode. The outer
    family is the one pl_steer picks (datapath.PathMTU): IPv4 for IPv4
    where both nodes have an IPv4 underlay, else IPv6 where both have IPv6.
    A collect-metadata device's own MTU (65465) says nothing about the
    path."""
    states = node_states(cluster)

    def cap(n: str) -> dict:
        return ((states.get(n) or {}).get("status") or {}).get("capability") or {}
    peer = next(n for n in sorted(node_ips) if n != node)
    mine, theirs = cap(node).get("underlay") or {}, cap(peer).get("underlay") or {}
    outer6 = not (not inner6 and mine.get("ipv4") and theirs.get("ipv4")) and bool(mine.get("ipv6") and theirs.get("ipv6"))
    dst = theirs.get("ipv6") if outer6 else (theirs.get("ipv4") or node_ips[peer])
    dev = ssh(node_ips[node], f"ip -o route get {dst} | sed -n 's/.* dev \\([^ ]*\\).*/\\1/p'").strip()
    mtu = int(ssh(node_ips[node], f"cat /sys/class/net/{dev}/mtu").strip())
    return mtu - 16 - (40 if outer6 else 20) - (14 if cap(node).get("tunnelEncapsulation") == "L2" else 0)


# A raw TCP SYN to dst:22 from the pod's address, advertising MSS argv[2]
# (three, from three source ports).
SYN = """
import socket, struct, sys
dst, mss = sys.argv[1], int(sys.argv[2])
v6 = ":" in dst
fam = socket.AF_INET6 if v6 else socket.AF_INET
p = socket.socket(fam, socket.SOCK_DGRAM)
p.connect((dst, 22))
src = p.getsockname()[0]
def pton(a):
    return socket.inet_pton(fam, a)
def csum(b):
    b += b"\\0" * (len(b) % 2)
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b)); s = (s >> 16) + (s & 0xffff); s += s >> 16
    return ~s & 0xffff
s = socket.socket(fam, socket.SOCK_RAW, socket.IPPROTO_RAW)
for sport in (43210, 43211, 43212):
    tcp = struct.pack("!HHIIBBHHH", sport, 22, 1, 0, 6 << 4, 0x02, 64240, 0, 0) + struct.pack("!BBH", 2, 4, mss)
    pseudo = pton(src) + pton(dst) + (struct.pack("!IxxxB", len(tcp), 6) if v6 else struct.pack("!xBH", 6, len(tcp)))
    tcp = tcp[:16] + struct.pack("!H", csum(pseudo + tcp)) + tcp[18:]
    if v6:
        pkt = struct.pack("!IHBB16s16s", 0x60000000, len(tcp), 6, 64, pton(src), pton(dst)) + tcp
    else:
        h = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(tcp), 0, 0, 64, 6, 0, pton(src), pton(dst))
        pkt = h[:10] + struct.pack("!H", csum(h)) + h[12:] + tcp
    s.sendto(pkt, (dst, 0))
print("sent")
"""


def test_syns_are_clamped_to_the_slots_path_mtu(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                env: Env) -> None:
    """D13: a SYN advertising a full-size MSS (1460, 1440 for IPv6, as on
    a 1500-byte link) leaves with its slot's: the path MTU, min(the
    tunnel's, the address's pool MTU), less 40 for IPv4 and 60 for IPv6.
    The pod on the local address's holder (direct path) and on another
    node (the tunnel), to a local and a routed address in each family."""
    h = holder(cluster, env.v4)
    other = next(n for n in sorted(node_ips) if n != h)
    me = my_address(router.host)
    try:
        for node in (h, other):
            pin_pod(cluster, node=node)
            pod = wait_until(lambda n=node: (lambda p: p if p.spec.node_name == n else None)(client_pod(cluster)),
                             timeout=180, description=f"the pod on {node}")
            eg0s = {False: tunnel_mtu(cluster, node_ips, node, False), True: tunnel_mtu(cluster, node_ips, node, True)}
            for addr, dst in ((env.v4, env.local_dst4), (env.v6, env.local_dst6),
                              (env.r4, env.routed_dst4), (env.r6, env.routed_dst6)):
                eg0 = eg0s[":" in addr]
                wait_until(lambda a=addr, n=node: node_slice(cluster, n, a), timeout=120,
                           description=f"{node}'s Active slice of {addr}")
                pool = int(egress_address_spec(cluster, addr).get("poolMTU") or 0)
                mtu = min(eg0, pool) if pool else eg0
                want = mtu - (60 if ":" in addr else 40)
                big = 1440 if ":" in addr else 1460
                with router.capture("any", f"tcp dst port 22 and src host {addr} and not src host {me}",
                                    seconds=60) as cap:
                    out = pod_exec(cluster, pod.metadata.name, f"python3 -c {shlex.quote(SYN)} {dst} {big}")
                    assert "sent" in out, out[-500:]
                    time.sleep(1)
                got = sorted({int(m) for m in re.findall(r"mss (\d+)", cap.text)})
                assert got == [want], f"{addr} from {node}: SYNs left with MSS {got}, want {want} " \
                                      f"(tunnel path {eg0}, pool {pool}): {cap.lines[:3]}"
    finally:
        pin_pod(cluster)


# From the pod: UDP to link and site multicast, the limited broadcast and
# the local subnet's directed broadcast (argv[1]), each 10 times.
MCAST = """
import socket, sys
bcast = sys.argv[1]
idx = socket.if_nametoindex("eth0")
for dst in ("224.0.0.251", "239.1.2.3", "255.255.255.255", bcast):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
    for _ in range(10):
        s.sendto(b"purelb-e2e", (dst, 5353))
for dst in ("ff02::fb", "ff05::2"):
    s = socket.socket(socket.AF_INET6, socket.SOCK_DGRAM)
    s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_MULTICAST_IF, idx)
    for _ in range(10):
        s.sendto(b"purelb-e2e", (dst, 5353, 0, idx))
print("sent")
"""


def test_multicast_and_broadcast_never_leave_as_egress(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                      env: Env) -> None:
    """Design 6.3: multicast, the limited broadcast and a directed broadcast
    from a selected pod (whose local policy takes every destination) are
    never translated: nothing sourced from an egress address reaches the
    router, on the local pool's subnet or anywhere. From a pod on the local
    address's holder (its traffic leaves directly), on another node of the
    local pool's subnet, and on a node of another subnet, to which that
    subnet's broadcast is an ordinary address (tunnelled to the holder,
    which drops it and counts it as `broadcast`)."""
    bcast = str(ipaddress.ip_network(env.sub.v4, strict=False).broadcast_address)
    addrs = [env.v4, env.v6, env.r4, env.r6]
    subnet = ipaddress.ip_network(env.sub.v4, strict=False)
    h = holder(cluster, env.v4)

    def attached(n: str) -> bool:  # any of its interfaces on the subnet (a node may be dual-homed)
        return any(ipaddress.ip_interface(a).ip in subnet for a in
                   ssh(node_ips[n], "ip -4 -o addr show | awk '{print $4}'").split())
    on = sorted(n for n in node_ips if n != h and attached(n))
    off = sorted(n for n in node_ips if not attached(n))
    if not on or not off:
        pytest.skip("needs another node on the local pool's subnet and a node on another")
    try:
        for node in (h, on[0], off[0]):
            pin_pod(cluster, node=node)
            pod = wait_until(lambda n=node: (lambda p: p if p.spec.node_name == n else None)(client_pod(cluster)),
                             timeout=180, description=f"the pod on {node}")
            # Its traffic is translated (else nothing could leak): the
            # node's slice is Active and a connection leaves from the address.
            wait_until(lambda n=node: node_slice(cluster, n, env.v4), timeout=120,
                       description=f"{node}'s Active slice of {env.v4}")
            wait_until(lambda: env.v4 in syn_sources(cluster, router, pod.metadata.name, env.local_dst4), timeout=120,
                       interval=3, description=f"from {node}: SYNs to {env.local_dst4} from {env.v4}")
            dropped = metrics.scrape_node(node_ips[h]).counter(DATAPATH, reason="broadcast", family="ipv4")
            # (ARP: the holder answering for its address is no leak.)
            with router.capture("any", "(" + " or ".join(f"src host {a}" for a in addrs) + ") and not tcp and not arp",
                                seconds=60) as cap:
                out = pod_exec(cluster, pod.metadata.name, f"python3 -c {shlex.quote(MCAST)} {bcast}")
                assert "sent" in out, out[-500:]
                time.sleep(3)
            assert cap.count() == 0, f"from {node}: multicast or broadcast left from an egress address: {cap.lines[:5]}"
            if node in off:
                # Its 10 directed broadcasts reached the holder as transit.
                wait_until(lambda: metrics.scrape_node(node_ips[h]).counter(DATAPATH, reason="broadcast", family="ipv4")
                           >= dropped + 10, timeout=60, interval=3,
                           description=f"{h} counting {node}'s directed broadcasts as dropped")
    finally:
        pin_pod(cluster)


def test_a_static_pod_leaves_from_its_address(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                              env: Env) -> None:
    """A static pod (a kubelet manifest; its mirror pod is what the API
    shows) selected by an Egress: its traffic leaves from the policy's
    address, its sandbox is recorded, and it isn't reported unrecorded."""
    cp = control_plane(cluster)
    node = sorted(n for n in node_ips if n not in cp)[-1]
    host = node_ips[node]
    manifest_dir = ssh(host, "sudo awk '/^staticPodPath:/ {print $2}' /var/lib/kubelet/config.yaml").strip()
    assert manifest_dir, f"{node}'s kubelet has no staticPodPath"
    path = f"{manifest_dir}/egress-e2e-static.yaml"
    mirror = f"egress-e2e-static-{node}"
    labels = {"app": "egress-e2e-static"}
    policy = {"apiVersion": "purelb.io/v2", "kind": "Egress", "metadata": {"name": "static", "namespace": NS},
              "spec": {"serviceGroup": ROUTED_SG, "podSelector": {"matchLabels": labels}, "priority": 20,
                       "destinations": {"include": [{"cidrs": [f"{env.routed_dst4}/32", f"{env.routed_dst6}/128"]}]}}}
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", policy)
    pod = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "egress-e2e-static", "namespace": NS, "labels": labels},
           "spec": {"terminationGracePeriodSeconds": 1,
                    "containers": [{"name": "c", "image": backend.IMAGE, "command": ["python3", "-c", TALK, env.routed_dst4]}]}}
    try:
        addrs = wait_until(lambda: (lambda a: a if len(a) == 2 else None)(policy_addresses(cluster, "static")),
                           timeout=120, description="the static policy's addresses")
        ssh(host, f"sudo tee {path} > /dev/null <<'EOF'\n{json.dumps(pod)}\nEOF")
        wait_until(lambda: running(cluster, NS, mirror), timeout=180, description=f"the mirror pod {mirror} running")
        wait_until(lambda: node_slice(cluster, node, addrs["IPv4"]), timeout=120,
                   description=f"{node}'s Active slice of {addrs['IPv4']}")

        def leaves() -> bool:
            with router.capture("any", talk_filter(router, env.routed_dst4), seconds=30) as cap:
                time.sleep(4)
            return addrs["IPv4"] in {s for s, _, _ in router_syns(cap.lines)}
        wait_until(leaves, timeout=90, interval=2, description=f"the static pod's SYNs from {addrs['IPv4']}")
        assert records_of(host, mirror), f"no sandbox record for {mirror} on {node}"
        assert not unrecorded_events(cluster, NS, mirror), f"{mirror} reported as unrecorded"
    finally:
        ssh(host, f"sudo rm -f {path}", check=False)
        wait_until(lambda: not any(p.metadata.name == mirror for p in cluster.core.list_namespaced_pod(NS).items),
                   timeout=120, description=f"{mirror} gone")
        cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", "static")


SREF = Usage("sref", "routed", "inherit", DUAL)
SREF_INDEX = 16  # past every USAGES row's ranges


@pytest.mark.parametrize("failure", ["FailClosed", "FailOpen"])
def test_a_service_ref_follows_its_service(cluster: Cluster, router: Router, env: Env, failure: str) -> None:
    """A serviceRef (Inherit) policy through each change to its Service
    (§5.8). It leaves from the Service's address while the Service is a
    LoadBalancer with a selector, following it to new addresses (back from
    ClusterIP, pinned elsewhere in its pool), through externalTrafficPolicy
    Local and a sharing key. With no selector, as a ClusterIP and deleted,
    the policy reports why (Contained=False) and nothing leaves from the
    address; the policy then selects no pod, so under either failure policy
    the pod's traffic leaves as unselected traffic does (from its node), not
    dropped: whoever can change the Service can relabel the pods out of any
    policy, so holding them would protect nothing."""
    u, name = SREF, f"u-{SREF.name}"
    group = usage_group(u, SREF_INDEX, env.sub)
    pools = {"IPv4": group["spec"]["remote"]["v4pool"]["pool"], "IPv6": group["spec"]["remote"]["v6pool"]["pool"]}
    cluster.apply_cr(group)
    cluster.core.create_namespaced_service(NS, usage_service(u))
    usage_workload(cluster, u)
    pol = usage_policy(u, usage_dsts(u, env))
    pol["spec"]["failurePolicy"] = failure
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", pol)
    dsts = usage_dsts(u, env)

    def pod() -> str:
        return wait_until(lambda: next((p.metadata.name for p in cluster.core.list_namespaced_pod(
            NS, label_selector=f"usage={u.name}").items if p.status.phase == "Running" and
            p.metadata.deletion_timestamp is None), None), timeout=180, description="the sref pod running")

    def svc_addrs() -> Dict[str, str]:
        try:
            s = cluster.core.read_namespaced_service(name, NS)
        except ApiException:
            return {}
        return {("IPv6" if ":" in i.ip else "IPv4"): i.ip for i in (s.status.load_balancer.ingress or [])}

    def follows(step: str) -> Dict[str, str]:
        got = wait_until(lambda: (lambda a: a if len(a) == 2 and policy_addresses(cluster, name) == a and
                                  policy_condition(cluster, name, "Contained")[0] == "True" else None)(svc_addrs()),
                         timeout=120, description=f"{step}: the policy on the Service's addresses")
        for f, a in got.items():
            wait_until(lambda f=f, a=a: a in syn_sources(cluster, router, pod(), dsts[f]), timeout=90, interval=3,
                       description=f"{step}: SYNs to {dsts[f]} from {a}")
        return got

    def lost(step: str, reason: str, old: Dict[str, str]) -> None:
        wait_until(lambda: policy_condition(cluster, name, "Contained") == ("False", reason), timeout=120,
                   description=f"{step}: Contained=False {reason}")
        for f in ("IPv4", "IPv6"):
            srcs = syn_sources(cluster, router, pod(), dsts[f])
            assert old[f] not in srcs, f"{step}: SYNs still from {old[f]}"
            assert srcs, f"{step}: {failure}, unselected, but the pod's SYNs didn't leave"

    def other(f: str, a: str) -> str:
        first, last = pools[f].split("-")
        return last if a == first else first
    try:
        a = follows("created")
        cluster.core.patch_namespaced_service(name, NS, {"spec": {"selector": None}})
        lost("no selector", "ServiceHasNoSelector", a)
        cluster.core.patch_namespaced_service(name, NS, {"spec": {"selector": {"usage": u.name}}})
        a = follows("selector back")

        cluster.core.patch_namespaced_service(name, NS, {"spec": {"type": "ClusterIP"}})
        lost("ClusterIP", "ServiceNotLoadBalancer", a)
        moved = {f: other(f, a[f]) for f in a}
        cluster.core.patch_namespaced_service(name, NS, {
            "metadata": {"annotations": {"purelb.io/addresses": f"{moved['IPv4']},{moved['IPv6']}"}},
            "spec": {"type": "LoadBalancer"}})
        a = follows("LoadBalancer again, pinned elsewhere")
        assert a == moved, f"the Service came back on {a}, pinned to {moved}"

        cluster.core.patch_namespaced_service(name, NS, {"spec": {"externalTrafficPolicy": "Local"}})
        follows("externalTrafficPolicy Local")
        cluster.core.patch_namespaced_service(name, NS, {"metadata": {"annotations": {"purelb.io/allow-shared-ip": "sref"}}})
        follows("a sharing key")

        cluster.core.delete_namespaced_service(name, NS)
        lost("deleted", "ServiceNotFound", a)
    finally:
        cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", name)
        cluster.apps.delete_namespaced_deployment(name, NS)
        try:
            cluster.core.delete_namespaced_service(name, NS)
        except ApiException as exc:
            if exc.status != 404:
                raise
        wait_until(lambda: not any(e["metadata"]["name"] == name for e in cluster.custom.list_namespaced_custom_object(
            GROUP, VERSION, NS, "egresses")["items"]), timeout=420, interval=5, description=f"{name} gone")
        cluster.delete_cr("servicegroup", usage_group_name(u))


def test_flows_survive_an_agent_restart(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                        env: Env) -> None:
    """The pod on the node holding the local IPv4 address, which also
    advertises the routed ones, its flows direct: restarting that node's
    agent repoints its slots through the tunnel to the holders that remain
    before withdrawing (D7); the pod's routed pings keep going, its local
    ones lose only the address's two takeovers (off the node with its
    Lease, back with the next agent); the next agent takes the node's
    addresses and direct paths back. Throughout, none of the pod's packets
    reaches the router from anything but its egress addresses: a datagram
    every 5 ms to each destination shows a window of even a few tens of
    milliseconds (found on netkit: the new agent's first apply, before
    the pods were planned, turned off the stage's lookup of pods by source
    address, and their packets left untranslated, rewritten by the CNI's
    masquerade to the node's address, until the pods were planned)."""
    h = holder(cluster, env.v4)
    pin_pod(cluster, node=h)
    try:
        pod = wait_until(lambda: (lambda p: p if p.spec.node_name == h else None)(client_pod(cluster)), timeout=180,
                         description=f"the pod on {h}")
        wait_until(lambda: all(node_slice(cluster, h, a) for a in (env.v4, env.r4, env.r6)), timeout=120,
                   description=f"{h}'s Active slices")
        port = next(_ECHO_PORTS)
        dsts = [env.local_dst4, env.routed_dst4, env.routed_dst6]
        mine = [env.v4, env.v6, env.r4, env.r6]
        with router.capture("any", leak_filter(port, mine), seconds=120) as leaks, \
                router.capture("any", f"udp dst port {port} and dst host {env.routed_dst4} and src host {env.r4}",
                               seconds=120) as sent:
            flood = in_background(lambda: pod_exec(
                cluster, pod.metadata.name, f"python3 -c {shlex.quote(FLOOD)} 40 {port} {' '.join(dsts)}",
                timeout=100), wait=120)
            log = follow_log(cluster, h)
            pings = {name: in_background(lambda cmd=cmd: pod_exec(cluster, pod.metadata.name, cmd, timeout=90))
                     for name, cmd in (("local IPv4", f"ping -i 0.2 -w 25 {env.local_dst4}"),
                                       ("routed IPv4", f"ping -i 0.2 -w 25 {env.routed_dst4}"),
                                       ("routed IPv6", f"ping -6 -i 0.2 -w 25 {env.routed_dst6}"))}
            time.sleep(5)
            old = agent_pod(cluster, h)
            cluster.core.delete_namespaced_pod(old.metadata.name, cluster.purelb_namespace)
            text = log()
            repointed = {}
            for ln in text.splitlines():
                if '"op":"egressRepoint"' in ln and '"slot"' in ln:
                    m = json.loads(ln)
                    repointed[m["address"]] = m["holders"]
            for a in (env.v4, env.r4, env.r6):
                assert a in repointed, f"{a}'s slot not repointed: {repointed}\n{text[-2000:]}"
                assert repointed[a] and h not in repointed[a], f"{a} repointed to {repointed[a]}"
            for name, result in pings.items():
                out = result()
                gaps = ping_gaps(out)
                if name.startswith("routed"):
                    # A routed address doesn't move: the repoint carries it.
                    assert ping_lost(out) <= 1, f"{name}: lost {gaps} (0.2 s apart; agent deleted at seq ~25)"
                else:
                    # A local address moves off the node with its Lease and back
                    # when the next agent rejoins: two takeovers, as an LB
                    # address's (user, 2026-11-02), each bounded.
                    assert len(gaps) <= 2 and all(b - a + 1 <= 15 for a, b in gaps), \
                        f"{name}: lost {gaps} (0.2 s apart): more than two takeovers of up to 3 s"
            flooded = flood()
        assert flooded.strip().startswith("sent"), f"the pod's sender: {flooded[-500:]}"
        # The capture saw the sender's traffic, so an empty leak capture means none leaked.
        assert sent.count() > 1000, f"the router saw {sent.count()} of the sender's datagrams to {env.routed_dst4}"
        assert leaks.count() == 0, \
            f"{leaks.count()} of the pod's packets left from no egress address across the restart: {leaks.lines[:5]}"
        print(f"{h}: agent restarted; {sent.count()} datagrams to {env.routed_dst4} from {env.r4}, none untranslated")
        wait_until(lambda: (lambda p: p is not None and p.metadata.name != old.metadata.name and
                            p.status.phase == "Running")(agent_pod(cluster, h)), timeout=120,
                   description=f"{h}'s new agent")
        wait_until(lambda: announcers(cluster, env.v4) == [h], timeout=120, description=f"{h} holding {env.v4} again")
        # Restart convergence (Verification 4): from the new agent's synced
        # caches to its first full apply, at most 2 s.
        conv = wait_until(lambda: next((json.loads(ln) for ln in agent_log(cluster, h).splitlines()
                                        if '"msg":"datapath converged since the caches synced"' in ln), None),
                          timeout=60, description=f"{h}'s new agent logging its convergence")
        synced = next((json.loads(ln) for ln in agent_log(cluster, h).splitlines()
                       if '"msg":"egress caches synced"' in ln), {})
        print(f"GATE restart_convergence_cluster {go_seconds(conv['converged']) * 1000:.1f} ms "
              f"(caches synced in {synced.get('sync')})")
        assert go_seconds(conv["converged"]) <= 2.0, f"{h}: converged {conv['converged']} after its caches synced"
    finally:
        pin_pod(cluster)


def node_back(cluster: Cluster, node: str, ip: str, boot: str, after: float) -> None:
    """Wait for a node that was down to have booted again (a new boot id),
    its agent's containers started since `after` and ready, and the node
    egress-capable. Its EgressNodeState and its pods' container statuses
    say capable and ready throughout: nothing rewrites a dead node's."""
    wait_until(lambda: (lambda b: b and b != boot)(
        ssh(ip, "cat /proc/sys/kernel/random/boot_id", timeout=10, check=False).strip()),
        timeout=600, interval=10, description=f"{node} booted again")
    def fresh(p) -> bool:  # noqa: ANN001
        return p is not None and bool(p.status.container_statuses) and all(
            c.ready and c.state.running and c.state.running.started_at.timestamp() > after
            for c in p.status.container_statuses)
    wait_until(lambda: fresh(agent_pod(cluster, node)), timeout=300, interval=5,
               description=f"{node}'s agent restarted and ready")
    wait_until(lambda: egress.capable_nodes(cluster).get(node), timeout=120, interval=5,
               description=f"{node} egress-capable")


@dataclass
class CrashPool:
    v4: str  # a local pool's addresses on a subnet of workers
    v6: str
    dst4: str  # the router's addresses on that subnet, which they serve
    dst6: str


@pytest.fixture(scope="module")
def crash_pool(cluster: Cluster, topo: topology.Topology, router: Router, env: Env) -> CrashPool:
    """A local pool whose holder can be crashed: env's when its subnet has
    two workers, else its own on a subnet that has (CRASH_SG), with an
    Egress taking the router's addresses there."""
    w = worker_subnet(topo, cluster)
    if w is None:
        pytest.skip("needs a subnet with IPv6 and two nodes that don't run the control plane")
    if w.v4 == env.sub.v4:
        return CrashPool(env.v4, env.v6, env.local_dst4, env.local_dst6)
    dst4, dst6 = router_addresses(router, router.interface_for_subnet(w.v4.split("/")[0]))
    cluster.apply_cr(sg_body(CRASH_SG, {"local": {
        "v4pool": {"name": "crash", "pool": w.egress_pool, "subnet": w.v4, "aggregation": "default"},
        "v6pool": {"name": "crash6", "pool": w.egress_pool_v6, "subnet": w.v6, "aggregation": "default"}}}))
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", egress_body(
        "crash", CRASH_SG, [f"{dst4}/32", f"{dst6}/128"], priority=20))
    got = wait_until(lambda: (lambda a: a if len(a) == 2 else None)(policy_addresses(cluster, "crash")),
                     timeout=120, description="the crash policy's two addresses")
    for a in got.values():
        wait_until(lambda a=a: len(announcers(cluster, a)) == 1, timeout=120, description=f"one holder of {a}")
    return CrashPool(got["IPv4"], got["IPv6"], dst4, dst6)


# The shipped lease (PURELB_LEASE_DURATION): a crashed holder's addresses
# move once its Lease has expired.
LEASE = 10


@pytest.mark.requires("power")
@pytest.mark.parametrize("bfd", [True, False], ids=["with-bfd", "without-bfd"])
def test_a_crashed_holder_and_advertiser(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env,
                                         crash_pool: CrashPool, agent_metrics, bfd: bool) -> None:
    """A node holding a local address, and advertising the routed ones,
    crashes (powers itself off: nothing withdrawn, no Lease deleted) under
    a load of long-lived flows from a pod on another node (D1, D7). Every
    TCP connection survives (the pod node keeps the flows' state). The
    local address moves once the node's Lease expires: its flows stop for
    at most the lease plus 3 s (IPv6 plus DAD). The routed flows whose
    replies the router sent through the node stop until the router drops
    its paths: with BFD within 3 s, without it at the BGP hold time. The
    new holder logs the placement and counts the replies it carries. A
    node whose Lease is gone isn't a tunnel peer, so isn't counted down.
    Powered on again, the node is egress-capable and, with BFD, its BFD
    session comes back."""
    # Never the control plane: crashing it takes the API down, and every
    # case after with it (found on a one-subnet cluster, where env's pool is
    # the crash pool and its holder may be the control plane). Either
    # address will do, the variant's family first.
    cp = control_plane(cluster)
    crashed = next((a for a in ((crash_pool.v4, crash_pool.v6) if bfd else (crash_pool.v6, crash_pool.v4))
                    if holder(cluster, a) not in cp), None)
    if crashed is None:
        pytest.skip(f"the control plane holds both crash pool addresses ({', '.join(sorted(cp))}): crashing it takes the API down")
    victim = holder(cluster, crashed)
    assert victim not in cp, f"{victim} runs the control plane"
    ip = node_ips[victim]
    held = {a for a in (crash_pool.v4, crash_pool.v6) if announcers(cluster, a) == [victim]}
    def global6(host: str) -> set:
        return {a.split("/")[0] for a in nodes.addresses_on(host) if ":" in a and not a.startswith("fe80")}
    mine = global6(ip)
    every6 = set().union(*(global6(h) for h in node_ips.values()))

    def bfd_up() -> Optional[bool]:
        return next((up for p, up in router_bfd_up(router).items() if p in mine), None)
    with_bfd = [(c["metadata"]["name"], i, nb["bfd"]) for c in bgp_configs(cluster)
                for i, nb in enumerate(c["spec"].get("neighbors") or []) if (nb.get("bfd") or {}).get("enabled")]
    if bfd and not (with_bfd and bfd_up()):
        pytest.skip(f"no BFD session between the router and {victim}: needs BFD on both")
    r4p, r6p = f"{env.r4}/32", ROUTED_V6[1]
    removed: List[Tuple[str, int, dict]] = []
    started = False
    try:
        if not bfd:
            for name, i, spec in with_bfd:
                cluster.custom.patch_namespaced_custom_object(
                    "bgp.purelb.io", "v1", cluster.purelb_namespace, "configs", name,
                    [{"op": "remove", "path": f"/spec/neighbors/{i}/bfd"}], _content_type="application/json-patch+json")
                removed.append((name, i, spec))
            # The router takes each node's BFD going away as BFD Down and
            # resets that node's BGP session: wait for every one of them to
            # be down and every BGP session back before measuring.
            # This cluster's peers only: the router may serve other clusters.
            ours = every6 | {a.split("/")[0] for h in node_ips.values() for a in nodes.addresses_on(h)
                             if not a.startswith("fe80")}
            wait_until(lambda: not any(up for p, up in router_bfd_up(router).items() if p in ours), timeout=120,
                       description="every node's BFD session off")
        wait_until(lambda: len(router.nexthops(r4p)) == len(node_ips) and
                   len(set(router.bgp_peers()) & every6) == len(node_ips), timeout=180,
                   description=f"every node's BGP session up and its path to {r4p} on the router")
        time.sleep(10)
        assert len(router.nexthops(r4p)) == len(node_ips), f"the router's paths to {r4p} still changing"
        hold = router.hold_time(next(iter(mine & set(router.bgp_peers())), ""))
        hops6 = len(router.nexthops(r6p))
        pin_pod(cluster, avoid=victim)
        pod = wait_until(lambda: (lambda p: p if p.spec.node_name != victim else None)(client_pod(cluster)),
                         timeout=180, description=f"the pod off {victim}")
        pn = pod.spec.node_name
        wait_until(lambda: all(node_slice(cluster, pn, a) for a in (crash_pool.v4, crash_pool.v6, env.r4, env.r6)),
                   timeout=120, description=f"{pn}'s Active slices")
        secs = 50 if bfd else 150
        routed, local = [env.routed_dst4, env.routed_dst6], {crash_pool.v4: crash_pool.dst4, crash_pool.v6: crash_pool.dst6}
        load = run_load(cluster, router, pod.metadata.name, routed + list(local.values()), secs, n=16)
        time.sleep(10)
        boot = ssh(ip, "cat /proc/sys/kernel/random/boot_id").strip()
        since = utcnow()
        # The node powers off within milliseconds of the command, and ssh to
        # it then hangs until its timeout: send it from a thread and time
        # from the send.
        def crash() -> None:
            try:
                ssh(ip, "sudo sh -c 'sync; echo o > /proc/sysrq-trigger'", timeout=10, check=False)
            except subprocess.TimeoutExpired:
                pass  # the node went before ssh returned
        # Until the move and the drop are timed, not the load's end: closing
        # its sockets may reset.
        moving = router.capture("any", moves_filter([crash_pool.v4, crash_pool.v6, env.r4, env.r6]), seconds=200)
        moves = moving.__enter__()
        crashed_at = time.time()
        threading.Thread(target=crash, daemon=True).start()
        # The move and the router's drop are timed independently: either may
        # come first.
        new, moved, dropped = None, None, None
        deadline = crashed_at + (60 if bfd else 150)
        while (new is None or dropped is None) and time.time() < deadline:
            if new is None:
                new = next((n for n in announcers(cluster, crashed) if n != victim), None)
                if new is not None:
                    moved = time.time() - crashed_at
            if dropped is None and ip not in router.nexthops(r4p) and len(router.nexthops(r6p)) < hops6:
                dropped = time.time() - crashed_at
            time.sleep(0.25)
        moving.__exit__(None, None, None)
        assert moves.count() == 0, f"an egress address sent a RST or ICMP while moving: {moves.lines[:5]}"
        wait_until(lambda: power.status(victim) == "stopped", timeout=60, interval=1, description=f"{victim} off")
        assert new is not None, f"no other node took {crashed} within {deadline - crashed_at:.0f} s"
        assert dropped is not None, f"the router kept {victim}'s paths for {deadline - crashed_at:.0f} s"
        res = load()
        # Read while it still holds the address: once the node is back the
        # address may move home, and an agent exports only what it holds.
        # As the announcer when it tunnels them to another pod node, as the
        # pod node when the pod is on it.
        snap = agent_metrics(new)
        returned = sum(snap.counter("purelb_egress_packets_total", ip=crashed, direction="return", role=r)
                       for r in ("announcer", "pod_node"))
    finally:
        if power.status(victim) == "stopped":
            power.start(victim)
            started = True
        for name, i, spec in removed:
            cluster.custom.patch_namespaced_custom_object(
                "bgp.purelb.io", "v1", cluster.purelb_namespace, "configs", name,
                [{"op": "add", "path": f"/spec/neighbors/{i}/bfd", "value": spec}], _content_type="application/json-patch+json")
        pin_pod(cluster)
        if started:
            node_back(cluster, victim, ip, boot, crashed_at)
    print(f"{victim} crashed (the pod on {pn}): {crashed} moved to {new} after {moved:.1f} s; the router dropped its paths after "
          f"{dropped:.1f} s ({'with' if bfd else 'without'} BFD)")
    for d in routed + list(local.values()):
        res.assert_tcp_survived(d, secs)
    gaps = {d: res.gaps(d) for d in routed + list(local.values())}
    for a, d in local.items():
        bound = (LEASE + 3 + (2 if ":" in a else 0)) if a in held else 1.0
        assert max(gaps[d]) <= bound, f"{a} (held by {victim}: {a in held}): flows stopped for {gaps[d]} s, bound {bound}"
    # Without BFD the router keeps the paths until the hold time it
    # negotiated with the node runs out.
    bound = 3.0 if bfd else hold + 3.0
    hit = [g for d in routed for g in gaps[d] if g >= 0.6]
    assert hit, f"no routed flow's replies went through {victim}, so the case tested nothing: {gaps}"
    for d in routed:
        assert max(gaps[d]) <= bound, f"routed flows to {d} stopped for {gaps[d]} s, bound {bound}"
    assert any(f'"ip":"{crashed}"' in ln and '"placeEgress"' in ln for ln in agent_log(cluster, new, since).splitlines()), \
        f"{new} didn't log placing {crashed}"
    assert returned > 0, f"{new} counted no replies to {crashed}"
    assert agent_metrics(pn).value("purelb_egress_tunnel_peers_down") == 0, \
        f"{pn} counts a tunnel peer down: a node whose Lease is gone isn't probed, and {victim} is back"
    for a in (crash_pool.v4, crash_pool.v6):
        wait_until(lambda a=a: len(announcers(cluster, a)) == 1, timeout=120, description=f"one holder of {a}")
    if bfd:
        wait_until(lambda: bfd_up(), timeout=180, description=f"{victim}'s BFD session up again")


@pytest.mark.requires("power")
def test_routed_advertisers_follow_their_selector(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                  env: Env, agent_metrics) -> None:
    """D7 (option C): a routed group's advertisers are its live
    announcerNodeSelector nodes. Narrowed to three, only they hold the
    routed addresses on kube-lb0 (IPv4 a host route, IPv6 the aggregate)
    and the router has three paths per family; every other node withdraws
    and logs it. A pod on a node outside the selector leaves from the
    addresses through the tunnel, steered among the three. Under a load of
    long-lived flows: one advertiser's agent restarting (it withdraws
    before its Lease goes, and its new agent's Lease is marked ready only
    once its routed addresses are placed, so no pod node steers to it
    sooner) stops routed flows for at most 1 s, or 5 s when it is the
    only advertiser on its router interface (a router with strict uRPF
    drops what it forwards until its BGP session is back); another
    advertiser crashing stops the flows whose replies or tunnel went
    through it until the router drops its paths (BFD) and the pod node
    stops steering to it once its Lease has lapsed (the lease plus 3 s),
    with no RST or ICMP from the addresses, while the other two keep
    advertising. With the selector gone every node advertises again."""
    cp = {nd.metadata.name for nd in cluster.nodes()
          if "node-role.kubernetes.io/control-plane" in (nd.metadata.labels or {})}
    workers = sorted(n for n in node_ips if n not in cp)
    if len(node_ips) < 4 or len(workers) < 3:
        pytest.skip("needs four nodes, three of them not running the control plane")
    pn = workers[-1]  # the pod's node, outside the selector
    two = workers[:2]  # advertisers to restart and to crash
    sel = sorted(two + [next(n for n in sorted(node_ips) if n not in two and n != pn)])
    alloc = {p.spec.node_name for p in cluster.core.list_namespaced_pod(
        cluster.purelb_namespace, label_selector="app=purelb,component=allocator").items}
    victim = next((n for n in two if n not in alloc), two[-1])
    restart = next(n for n in two if n != victim)
    ip = node_ips[victim]

    def global6(host: str) -> set:
        return {a.split("/")[0] for a in nodes.addresses_on(host) if ":" in a and not a.startswith("fe80")}
    mine = global6(ip)
    # Every IPv4 address of the victim: the router's path may name any
    # (it may be dual-homed).
    mine4 = {a.split("/")[0] for a in nodes.addresses_on(ip) if ":" not in a}

    def bfd_up() -> Optional[bool]:
        return next((up for p, up in router_bfd_up(router).items() if p in mine), None)
    if not bfd_up():
        pytest.skip(f"no BFD session between the router and {victim}: needs BFD on both")
    r4p, r6p = f"{env.r4}/32", ROUTED_V6[1]
    routed = [env.routed_dst4, env.routed_dst6]

    def advertising(want: List[str]) -> bool:
        return (len(router.nexthops(r4p)) == len(want) and len(router.nexthops(r6p)) == len(want) and
                all((nodes.address_detail(node_ips[n], env.r4) is not None) == (n in want) and
                    (nodes.address_detail(node_ips[n], env.r6) is not None) == (n in want) for n in node_ips))
    sg = cluster.get_cr("servicegroup", ROUTED_SG)
    sg["spec"]["egress"]["announcerNodeSelector"] = {"matchExpressions": [
        {"key": "kubernetes.io/hostname", "operator": "In", "values": sel}]}
    started, boot, crashed_at = False, "", 0.0
    try:
        since = utcnow()
        cluster.apply_cr(sg)
        wait_until(lambda: advertising(sel), timeout=180, interval=3,
                   description=f"only {sel} advertising {env.r4} and {env.r6}")
        paths4 = set(router.nexthops(r4p))
        assert paths4 & mine4, f"the router's paths to {r4p} {paths4} don't include {victim} ({mine4})"
        for n in node_ips:
            if n in sel:
                continue
            text = agent_log(cluster, n, since)
            for a in (env.r4, env.r6):
                assert any('"op":"withdrawEgress"' in ln and f'"ip":"{a}"' in ln for ln in text.splitlines()), \
                    f"{n} didn't log withdrawing {a}"

        # D7's relay fraction (Verification 4), reported only: the pod on an
        # advertiser, its flows leave direct and the router's ECMP returns
        # each reply through any of the three; a reply reaching another
        # advertiser comes back through the tunnel. Chance alone sends
        # (k-1)/k of them that way, but ECMP hashes whole flows, so with 32
        # flows the fraction's spread (about 0.08) is the router's hash of
        # the load's ports, not the datapath: a bound of (k-1)/k + 0.10
        # failed about one run in five with nothing wrong.
        third = next(n for n in sel if n not in two)
        pin_pod(cluster, node=third)
        pod = wait_until(lambda: (lambda p: p if p.spec.node_name == third else None)(client_pod(cluster)),
                         timeout=180, description=f"the pod on {third}")
        wait_until(lambda: all(node_slice(cluster, third, a) for a in (env.r4, env.r6)), timeout=120,
                   description=f"{third}'s Active slices")

        def returns() -> Dict[Tuple[str, str, str], float]:
            return {(n, r, f): agent_metrics(n).counter(DATAPATH, reason=r, family=f)
                    for n in sel for r in ("to_tunnel", "owner_local") for f in ("ipv4", "ipv6")}
        before = returns()
        run_load(cluster, router, pod.metadata.name, routed, 30, n=32)()
        after = returns()
        k = len(sel)
        for f in ("ipv4", "ipv6"):
            relayed = sum(after[n, "to_tunnel", f] - before[n, "to_tunnel", f] for n in sel if n != third)
            local = after[third, "owner_local", f] - before[third, "owner_local", f]
            assert relayed + local > 0, f"no {f} reply counted on the advertisers"
            frac = relayed / (relayed + local)
            print(f"GATE relay_fraction_{f} {frac:.3f} (k={k}: {relayed:.0f} of {relayed + local:.0f} replies "
                  f"through another advertiser; chance alone {(k - 1) / k:.3f}; reported, no budget)")
        pin_pod(cluster, node=pn)
        pod = wait_until(lambda: (lambda p: p if p.spec.node_name == pn else None)(client_pod(cluster)),
                         timeout=180, description=f"the pod on {pn}")
        wait_until(lambda: all(node_slice(cluster, pn, a) for a in (env.r4, env.r6)), timeout=120,
                   description=f"{pn}'s Active slices")
        steered = agent_metrics(pn).counter(DATAPATH, reason="steered", family="ipv4")

        # An advertiser's agent restarts: it withdraws, then its Lease goes.
        # Once its routed addresses are placed, pod nodes tunnel through it
        # again; a router with strict reverse-path filtering drops what it
        # forwards until its BGP session is back, unless another
        # advertiser's path reaches the router on the same interface.
        peers = set(router.bgp_peers())

        def router_dev(n: str) -> Set[str]:
            """The router interfaces of n's BGP sessions (where its paths point)."""
            have = {a.split("/")[0] for a in nodes.addresses_on(node_ips[n])}
            return {m.group(1) for a in have & peers
                    for m in [re.search(r"\bdev (\S+)", ssh(router.host, f"ip route get {a}", check=False))] if m}
        shared = router_dev(restart) & set().union(*(router_dev(n) for n in sel if n != restart))
        restart_bound, restart_why = (1.0, "another advertiser reaches the router on the same interface") if shared else \
            (5.0, "the only advertiser on its router interface: strict uRPF drops its traffic until its BGP session is back")
        print(f"{restart}'s restart bound {restart_bound} s: {restart_why}")
        secs = 60
        load = run_load(cluster, router, pod.metadata.name, routed, secs, n=16)
        time.sleep(10)
        old = agent_pod(cluster, restart)
        cluster.core.delete_namespaced_pod(old.metadata.name, cluster.purelb_namespace)
        wait_until(lambda: (lambda p: p is not None and p.metadata.name != old.metadata.name and
                            p.status.phase == "Running")(agent_pod(cluster, restart)), timeout=120,
                   description=f"{restart}'s new agent")
        res = load()
        for d in routed:
            res.assert_tcp_survived(d, secs)
            assert max(res.gaps(d)) <= restart_bound, \
                f"{restart}'s agent restarting: routed flows to {d} stopped for {res.gaps(d)} s ({restart_why})"
        # The new agent marked its Lease ready only after placing the
        # routed addresses: until then pod nodes didn't steer to it.
        lines = agent_log(cluster, restart).splitlines()
        marked = next((i for i, ln in enumerate(lines) if "marking the lease ready" in ln), None)
        assert marked is not None, f"{restart}'s new agent never marked its Lease ready"
        for a in (env.r4, env.r6):
            placed = next((i for i, ln in enumerate(lines) if f'"ip":"{a}"' in ln and '"op":"placeEgress"' in ln), None)
            assert placed is not None and placed < marked, f"{restart}: {a} not placed before the Lease was marked ready"
        lease = cluster.coordination.read_namespaced_lease(f"purelb-node-{restart}", cluster.purelb_namespace)
        assert (lease.metadata.annotations or {}).get("purelb.io/egress-ready") == "true", f"{restart}'s Lease isn't marked"
        wait_until(lambda: agent_metrics(pn).counter(DATAPATH, reason="steered", family="ipv4") > steered,
                   timeout=60, interval=3, description=f"{pn} steering its routed traffic into the tunnel")
        wait_until(lambda: advertising(sel), timeout=180, interval=3, description=f"{sel} advertising again")

        # Another advertiser crashes (powers off: nothing withdrawn, no
        # Lease deleted).
        secs = 50
        load = run_load(cluster, router, pod.metadata.name, routed, secs, n=16)
        time.sleep(10)
        boot = ssh(ip, "cat /proc/sys/kernel/random/boot_id").strip()

        def crash() -> None:
            try:
                ssh(ip, "sudo sh -c 'sync; echo o > /proc/sysrq-trigger'", timeout=10, check=False)
            except subprocess.TimeoutExpired:
                pass  # the node went before ssh returned
        moving = router.capture("any", moves_filter([env.r4, env.r6]), seconds=120)
        moves = moving.__enter__()
        crashed_at = time.time()
        threading.Thread(target=crash, daemon=True).start()
        dropped = None
        while dropped is None and time.time() < crashed_at + 60:
            if not set(router.nexthops(r4p)) & mine4 and len(router.nexthops(r6p)) < len(sel):
                dropped = time.time() - crashed_at
            time.sleep(0.25)
        rest = paths4 - mine4
        kept4, kept6 = set(router.nexthops(r4p)), len(router.nexthops(r6p))
        res = load()
        moving.__exit__(None, None, None)
        assert moves.count() == 0, f"a routed address sent a RST or ICMP: {moves.lines[:5]}"
        wait_until(lambda: power.status(victim) == "stopped", timeout=60, interval=1, description=f"{victim} off")
        assert dropped is not None, f"the router kept {victim}'s paths for 60 s"
        assert kept4 == rest and kept6 == len(rest), \
            f"the other advertisers' paths: IPv4 {kept4} (want {rest}), IPv6 {kept6}"
    finally:
        if power.status(victim) == "stopped":
            power.start(victim)
            started = True
        sg = cluster.get_cr("servicegroup", ROUTED_SG)
        sg["spec"]["egress"].pop("announcerNodeSelector", None)
        cluster.apply_cr(sg)
        pin_pod(cluster)
        if started:
            node_back(cluster, victim, ip, boot, crashed_at)
    gaps = {d: res.gaps(d) for d in routed}
    print(f"{victim} crashed (the pod on {pn}, advertisers {sel}): the router dropped its paths after {dropped:.1f} s; "
          f"routed gaps {gaps}")
    for d in routed:
        res.assert_tcp_survived(d, secs)
    hit = [g for d in routed for g in gaps[d] if g >= 0.6]
    assert hit, f"no routed flow went through {victim}, so the crash tested nothing: {gaps}"
    bound = LEASE + 3.0
    for d in routed:
        assert max(gaps[d]) <= bound, f"routed flows to {d} stopped for {gaps[d]} s, bound {bound}"
    wait_until(lambda: advertising(list(node_ips)), timeout=300, interval=5,
               description="every node advertising again with the selector gone")
    wait_until(lambda: bfd_up(), timeout=180, description=f"{victim}'s BFD session up again")


def agent_container_pid(cluster: Cluster, node: str, host: str) -> int:
    """The lbnodeagent container's main process on the node: the lowest
    PID in the container's cgroup, found by its ID from the API (nodes
    need no crictl)."""
    pod = cluster.pod_on_node(cluster.purelb_namespace, "component=lbnodeagent", node)
    cid = next(s.container_id for s in pod.status.container_statuses if s.name == "lbnodeagent").split("://")[-1]
    pids = ssh(host, f"sudo sh -c 'grep -l {cid} /proc/[0-9]*/cgroup'", check=False).split()
    found = sorted(int(p.split("/")[2]) for p in pids if p.startswith("/proc/"))
    assert found, f"no process in {node}'s lbnodeagent container {cid}"
    return found[0]


def test_an_agent_gone_past_its_addresses_lifetime(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                   env: Env, crash_pool: CrashPool) -> None:
    """The holder's agent stops without withdrawing anything (frozen, then
    its pod deleted while frozen, the node tainted so none replaces it)
    and stays away past its addresses' 300 s lifetime. The pod on another
    node moves to a new holder within the lease (+3 s, +2 s IPv6 DAD); the
    frozen node's own selected pod keeps leaving on its pinned datapath
    (routed: its BGP speaker still advertises); the kernel removes the old
    holder's copies at their lifetime's end. Back, the agent adopts its
    pins, and every address has one holder and no DAD failure."""
    victim = holder(cluster, crash_pool.v4)
    vip = node_ips[victim]
    pin_pod(cluster, avoid=victim)
    pod = wait_until(lambda: (lambda p: p if p.spec.node_name != victim else None)(client_pod(cluster)),
                     timeout=180, description=f"the pod off {victim}")
    frozen = "egress-e2e-frozen"
    labels = {"app": frozen}
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", {
        "apiVersion": "purelb.io/v2", "kind": "Egress", "metadata": {"name": "frozen", "namespace": NS},
        "spec": {"serviceGroup": ROUTED_SG, "podSelector": {"matchLabels": labels}, "priority": 20,
                 "destinations": {"include": [{"cidrs": [f"{env.routed_dst4}/32", f"{env.routed_dst6}/128"]}]}}})
    cluster.core.create_namespaced_pod(NS, {
        "apiVersion": "v1", "kind": "Pod", "metadata": {"name": frozen, "labels": labels},
        "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": victim},
                 "containers": [{"name": "c", "image": backend.IMAGE, "command": ["sleep", "infinity"]}]}})
    tainted = False
    try:
        wait_until(lambda: running(cluster, NS, frozen), timeout=180, description=f"{frozen} running")
        addrs = wait_until(lambda: (lambda a: a if len(a) == 2 else None)(policy_addresses(cluster, "frozen")),
                           timeout=120, description="the frozen policy's addresses")
        for n, a in ((pod.spec.node_name, crash_pool.v4), (pod.spec.node_name, crash_pool.v6),
                     (victim, addrs["IPv4"]), (victim, addrs["IPv6"])):
            wait_until(lambda n=n, a=a: node_slice(cluster, n, a), timeout=120, description=f"{n}'s slice of {a}")
        pins = sorted(p for p in egress_pins(vip) if not p.startswith("pl_pod_tag-"))
        secs = 420
        local = [crash_pool.dst4, crash_pool.dst6]
        routed = [env.routed_dst4, env.routed_dst6]
        moving = run_load(cluster, router, pod.metadata.name, local, secs)
        staying = run_load(cluster, router, frozen, routed, secs)
        time.sleep(10)
        pid = agent_container_pid(cluster, victim, vip)
        ssh(vip, f"sudo kill -STOP {pid}")
        stopped = time.time()
        cluster.core.patch_node(victim, {"spec": {"taints": (cluster.core.read_node(victim).spec.taints or []) +
                                                   [{"key": NO_AGENT, "effect": "NoSchedule"}]}})
        tainted = True
        cluster.core.delete_namespaced_pod(agent_pod(cluster, victim).metadata.name, cluster.purelb_namespace,
                                           grace_period_seconds=1)
        new = wait_until(lambda: next((n for n in announcers(cluster, crash_pool.v4) if n != victim), None),
                         timeout=60, interval=1, description=f"another node holding {crash_pool.v4}")
        # Past the lifetime: the kernel removes the frozen agent's copies.
        wait_until(lambda: not any(nodes.has_address(vip, a) for a in (crash_pool.v4, crash_pool.v6)),
                   timeout=stopped + 330 - time.time() + 30, interval=5,
                   description=f"{victim}'s copies of the local addresses expired")
        gone = time.time() - stopped
        while time.time() < stopped + 330:
            time.sleep(5)
        tainted = False
        cluster.core.patch_node(victim, {"spec": {"taints": [t for t in (cluster.core.read_node(victim).spec.taints or [])
                                                            if t.key != NO_AGENT] or None}})
        back = wait_until(lambda: (lambda p: p if p and p.status.phase == "Running" and all(
            c.ready for c in p.status.container_statuses or []) else None)(agent_pod(cluster, victim)),
            timeout=180, description=f"{victim}'s agent back")
        since = back.status.start_time
        wait_nodes(cluster, lambda: all_capable(cluster, node_ips), timeout=180, description="every node egress-capable")
        m, s = moving(), staying()
        for d in local + routed:
            (m if d in local else s).assert_tcp_survived(d, secs)
        for d in local:
            bound = LEASE + 3 + (2 if ":" in d else 0)
            assert max(m.gaps(d)) <= bound, f"flows to {d} stopped for {m.gaps(d)} s, bound {bound}"
        for d in routed:
            assert max(s.gaps(d)) <= 3.0, f"the frozen node's own flows to {d} stopped for {s.gaps(d)} s"
        for a in (crash_pool.v4, crash_pool.v6, addrs["IPv4"], addrs["IPv6"]):
            if a in (crash_pool.v4, crash_pool.v6):
                wait_until(lambda a=a: len(announcers(cluster, a)) == 1, timeout=60, description=f"one holder of {a}")
        assert sorted(p for p in egress_pins(vip) if not p.startswith("pl_pod_tag-")) == pins, \
            f"{victim}'s pins changed while its agent was away"
        assert "egress enabled on this node" in agent_log(cluster, victim, since)
        for n in node_ips:
            assert not [f for f in faults(cluster, n) if f[1] == "DADFailed"], f"{n}: {faults(cluster, n)}"
        print(f"{victim}'s agent frozen: {crash_pool.v4} moved to {new}; its copies expired after {gone:.0f} s")
    finally:
        if tainted:
            cluster.core.patch_node(victim, {"spec": {"taints": [t for t in (cluster.core.read_node(victim).spec.taints or [])
                                                                if t.key != NO_AGENT] or None}})
        delete_pod_now(cluster, NS, frozen)
        cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", "frozen")
        pin_pod(cluster)
        wait_nodes(cluster, lambda: all_capable(cluster, node_ips), timeout=300, description="every node egress-capable")


FLAP_LABEL = "purelb-e2e/flap"


def test_an_ipv6_holder_link_flap_moves_its_address(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                    topo: topology.Topology, env: Env, agent_metrics) -> None:
    """D7a with IPv6 DAD on: a dual-homed node (its InternalIP on another
    subnet, its second NIC on env's) holds a local pool's addresses on its
    second NIC (its pod prefers it). That link
    goes down for 20 s: past the 2 s hold-down its subnet leaves the
    Lease and the addresses move, the IPv6 one passing DAD on the new
    holder; back up, past the 10 s hold-down, they come home. Each change
    is counted; there's no DAD failure, one holder at the end, and the
    pod's flows stop at most twice, briefly."""
    sub = env.sub
    second = next((s for s in topo.secondaries if s.v4 == sub.v4 and s.v6
                   and topo.subnet_of(s.node).v4 != sub.v4 and s.node not in control_plane(cluster)), None)
    if second is None:
        pytest.skip(f"needs a node outside the control plane with a second NIC on {sub.v4} (IPv6 too)")
    flap_node, flap_iface = second.node, second.interface
    host = node_ips[flap_node]
    group = sg_body("egress-e2e-flap", {"local": {
        "v4pool": {"name": "flap4", "pool": sub.band(247, 247), "subnet": sub.v4, "aggregation": "default"},
        "v6pool": {"name": "flap6", "pool": sub.v6_band("b", first=47, last=47), "subnet": sub.v6, "aggregation": "default"}}})
    group["spec"]["egress"]["preferPodNodes"] = True
    cluster.label_node(flap_node, FLAP_LABEL, "yes")
    agent = {"apiVersion": "purelb.io/v2", "kind": "LBNodeAgent",
             "metadata": {"name": "egress-e2e-flap", "namespace": cluster.purelb_namespace},
             "spec": {"nodeSelector": {"matchLabels": {FLAP_LABEL: "yes"}},
                      "local": guard.local_spec({"localInterface": "default", "dummyInterface": "kube-lb0",
                                                 "interfaces": [topo.node_iface[flap_node], flap_iface], "garpConfig": {"enabled": True}}),
                      "egress": {"enabled": True}}}
    cluster.apply_cr(agent)
    cluster.apply_cr(group)
    cluster.custom.create_namespaced_custom_object(GROUP, VERSION, NS, "egresses", {
        "apiVersion": "purelb.io/v2", "kind": "Egress", "metadata": {"name": "flap", "namespace": NS},
        "spec": {"serviceGroup": "egress-e2e-flap", "podSelector": {"matchLabels": {"app": "egress-e2e"}}, "priority": 30,
                 "destinations": {"include": [{"cidrs": [f"{env.local_dst4}/32", f"{env.local_dst6}/128"]}]}}})
    up = True
    try:
        wait_until(lambda: sub.v4 in cluster.node_lease_subnets(flap_node), timeout=90,
                   description=f"{flap_node}'s Lease with {sub.v4}")
        pin_pod(cluster, node=flap_node)
        pod = wait_until(lambda: (lambda p: p if p.spec.node_name == flap_node else None)(client_pod(cluster)),
                         timeout=180, description=f"the pod on {flap_node}")
        addrs = wait_until(lambda: (lambda a: a if len(a) == 2 else None)(policy_addresses(cluster, "flap")),
                           timeout=120, description="the flap policy's addresses")
        for a in addrs.values():
            wait_until(lambda a=a: announcers(cluster, a) == [flap_node], timeout=120,
                       description=f"{flap_node} holding {a} (its pod prefers it)")
        secs = 120
        dsts = [env.local_dst4, env.local_dst6]
        load = run_load(cluster, router, pod.metadata.name, dsts, secs)
        time.sleep(10)
        before = agent_metrics(flap_node)
        ssh(host, f"sudo ip link set {flap_iface} down")
        up = False
        for a in addrs.values():
            wait_until(lambda a=a: (lambda h: h if h and flap_node not in h else None)(announcers(cluster, a)),
                       timeout=30, interval=0.5, description=f"{a} off {flap_node}")
        time.sleep(20)
        ssh(host, f"sudo ip link set {flap_iface} up")
        up = True
        for a in addrs.values():
            wait_until(lambda a=a: announcers(cluster, a) == [flap_node], timeout=60, interval=1,
                       description=f"{a} back on {flap_node}")
        res = load()
        after = agent_metrics(flap_node)
        for state in ("down", "up"):
            metrics.assert_increased(before, after, "purelb_election_link_changes_total", interface=flap_iface, state=state)
        for d in dsts:
            res.assert_tcp_survived(d, secs)
            bound = 8.0 if ":" in d else 6.0
            for runs in res.runs(d):
                outages = [r for r in runs if r > 0.2]
                assert len(outages) <= 2 and all(r <= bound for r in outages), \
                    f"flows to {d}: outages {outages} s, more than two moves of up to {bound} s"
        for n in node_ips:
            assert not [f for f in faults(cluster, n) if f[1] == "DADFailed"], f"{n}: {faults(cluster, n)}"
        for a in addrs.values():
            assert nodes.nodes_with_address(node_ips, a) == [flap_node], f"{a} on {nodes.nodes_with_address(node_ips, a)}"
    finally:
        if not up:
            ssh(host, f"sudo ip link set {flap_iface} up", check=False)
        pin_pod(cluster)
        cluster.custom.delete_namespaced_custom_object(GROUP, VERSION, NS, "egresses", "flap")
        wait_until(lambda: not any(e["metadata"]["name"] == "flap" for e in cluster.custom.list_namespaced_custom_object(
            GROUP, VERSION, NS, "egresses")["items"]), timeout=420, interval=5, description="the flap policy gone")
        cluster.delete_cr("servicegroup", "egress-e2e-flap")
        cluster.delete_cr("lbnodeagent", "egress-e2e-flap")
        cluster.label_node(flap_node, FLAP_LABEL, None)


PARTITION_TABLE = "purelb_e2e_partition"


def test_an_api_partition_withdraws_routed_advertising(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                       env: Env, crash_pool: CrashPool) -> None:
    """Resolution 17 and the lease-health decision: a worker that holds a
    local address and advertises the routed ones is cut off from the API
    server for 75 s. Once its lease is 3 lease durations unrenewed it
    withdraws its routed advertising and the router drops its paths, the
    pod's routed flows carrying on through the other advertisers; its
    local address isn't withdrawn (the LB path's partition rule: recorded,
    a separate LB question). Healed, it advertises again and each local
    address has one holder."""
    victim = holder(cluster, crash_pool.v4)
    vip = node_ips[victim]
    api = cluster.core.read_namespaced_endpoints("kubernetes", "default").subsets[0]
    api_ips = [a.ip for a in api.addresses]
    api_port = api.ports[0].port
    pin_pod(cluster, avoid=victim)
    pod = wait_until(lambda: (lambda p: p if p.spec.node_name != victim else None)(client_pod(cluster)),
                     timeout=180, description=f"the pod off {victim}")
    r4p = f"{env.r4}/32"
    wait_until(lambda: vip in router.nexthops(r4p), timeout=60, description=f"{victim}'s path to {r4p}")
    secs = 150
    routed = [env.routed_dst4, env.routed_dst6]
    load = run_load(cluster, router, pod.metadata.name, routed, secs)
    time.sleep(10)
    # Chain names that aren't nft keywords ("out", "fwd" are).
    rules = "; ".join(f"add rule inet {PARTITION_TABLE} {h} ip daddr {ip} tcp dport {api_port} drop"
                      for h in ("to_api", "fwd_api") for ip in api_ips)
    cut = (f"sudo nft 'add table inet {PARTITION_TABLE}; "
           f"add chain inet {PARTITION_TABLE} to_api {{ type filter hook output priority 0; }}; "
           f"add chain inet {PARTITION_TABLE} fwd_api {{ type filter hook forward priority 0; }}; {rules}'")
    healed = False
    try:
        ssh(vip, cut)
        start = time.time()
        wait_until(lambda: vip not in router.nexthops(r4p), timeout=90, interval=1,
                   description=f"the router dropping {victim}'s path to {r4p}")
        withdrawn = time.time() - start
        assert withdrawn >= 2 * LEASE, f"withdrawn after {withdrawn:.0f} s, before its lease could be 3 durations old"
        held = nodes.nodes_with_address(node_ips, crash_pool.v4)
        while time.time() < start + 75:
            time.sleep(2)
        ssh(vip, f"sudo nft delete table inet {PARTITION_TABLE}")
        healed = True
        wait_until(lambda: vip in router.nexthops(r4p), timeout=120, interval=2,
                   description=f"{victim} advertising {r4p} again")
        res = load()
        for d in routed:
            res.assert_tcp_survived(d, secs)
            assert max(res.gaps(d)) <= 3.0, f"routed flows to {d} stopped for {res.gaps(d)} s"
        for a in (crash_pool.v4, crash_pool.v6):
            wait_until(lambda a=a: len(nodes.nodes_with_address(node_ips, a)) == 1, timeout=120,
                       description=f"one node holding {a}")
        print(f"{victim} partitioned: routed withdrawn after {withdrawn:.0f} s; {crash_pool.v4} on {held} meanwhile")
    finally:
        if not healed:
            ssh(vip, f"sudo nft delete table inet {PARTITION_TABLE}", check=False)
        pin_pod(cluster)


SWAP_FILE = "/etc/netplan/90-purelb-e2e-swap.yaml"


def ssh6(node: Tuple[str, str], command: str, check: bool = True, timeout: float = 60) -> str:
    """ssh to a node by its IPv6 SLAAC address (node: (IPv4 it had, IPv6)),
    which a node IP swap leaves alone; its IPv4 names its host key."""
    alias, v6 = node
    proc = subprocess.run(["ssh", *nodes.SSH_OPTS, "-o", f"HostKeyAlias={alias}", v6, command],  # noqa: S603,S607
                          capture_output=True, text=True, timeout=timeout)
    if check and proc.returncode != 0:
        raise AssertionError(f"ssh {v6} {command!r} exited {proc.returncode}: {proc.stderr.strip()}")
    return proc.stdout


def internal_ip(cluster: Cluster, node: str) -> str:
    return next(a.address for a in cluster.core.read_node(node).status.addresses
                if a.type == "InternalIP" and ":" not in a.address)


def test_a_node_ip_swap(cluster: Cluster, node_ips: Dict[str, str], router: Router, topo: topology.Topology,
                        env: Env, crash_pool: CrashPool) -> None:
    """Two workers swap IPv4 addresses (as when DHCP renumbers them across
    a reboot; here static addresses, then back to DHCP). Egress follows
    the Node objects: once each node's InternalIP shows its new address
    each swapped node's agent moves its metrics and health listener to it
    without restarting, every agent tunnels to it, no peer is down, new
    connections leave from their egress addresses, the load's TCP
    connections survive and
    its flows run clean again, and nothing more is misdelivered (no_node,
    forged, not_announcer stop rising). Swapped back the same way.
    The two are the last single-homed workers of a subnet, reached over
    their own IPv6 addresses while their IPv4 ones move; their networking
    must be netplan's, with systemd-resolved."""
    cp = control_plane(cluster)
    dual = {s.node for s in topo.secondaries}
    SWAP = next((tuple(ws[-2:]) for ws in (sorted(n for n in s.nodes if n not in cp and n not in dual)
                                           for s in topo.subnets) if len(ws) >= 2), None)
    if SWAP is None:
        pytest.skip("needs two single-homed workers on one subnet")
    a, b = SWAP
    orig = {n: node_ips[n] for n in SWAP}
    v6 = {n: own_v6(node_ips[n], env) for n in SWAP}
    if not all(v6.values()):
        pytest.skip(f"needs {a} and {b} to have their own IPv6 addresses")
    via = {n: (orig[n], v6[n]) for n in SWAP}
    if not all(ssh6(via[n], "command -v netplan > /dev/null && test -r /run/systemd/resolve/resolv.conf && echo yes", check=False).strip()
               for n in SWAP):
        pytest.skip(f"needs netplan and systemd-resolved on {a} and {b}")
    nic = {n: topo.node_iface[n] for n in SWAP}
    mac = {n: ssh6(via[n], f"cat /sys/class/net/{nic[n]}/address").strip() for n in SWAP}
    plen = {n: ssh6(via[n], f"ip -4 -o addr show {nic[n]} | awk '{{print $4}}'").split("/")[1].strip() for n in SWAP}
    gw = ssh6(via[a], f"ip -4 route show default dev {nic[a]} | awk '{{print $3; exit}}'").strip()
    dns = ssh6(via[a], "awk '/^nameserver/ {print $2}' /run/systemd/resolve/resolv.conf").split()
    client_node = next(n for n in sorted(node_ips) if n not in SWAP and n not in cp)
    pin_pod(cluster, node=client_node)
    pod = wait_until(lambda: (lambda p: p if p.spec.node_name == client_node else None)(client_pod(cluster)),
                     timeout=180, description=f"the pod on {client_node}")
    dsts = {env.r4: env.routed_dst4, env.r6: env.routed_dst6, crash_pool.v4: crash_pool.dst4, crash_pool.v6: crash_pool.dst6}
    for addr in dsts:
        wait_until(lambda x=addr: node_slice(cluster, client_node, x), timeout=120,
                   description=f"{client_node}'s slice of {addr}")
    misdelivered = ("no_node", "forged_tunnel", "forged_inner", "forged_inner_destination", "not_announcer")

    def plan(n: str, address: str) -> str:
        return json.dumps({"network": {"version": 2, "ethernets": {nic[n]: {
            "match": {"macaddress": mac[n]}, "set-name": nic[n], "dhcp4": False, "dhcp6": True,
            "addresses": [f"{address}/{plen[n]}"], "routes": [{"to": "default", "via": gw}],
            "nameservers": {"addresses": dns}}}}})

    def apply_all() -> None:
        for n in SWAP:
            ssh6(via[n], "sudo sh -c 'nohup sh -c \"sleep 3; netplan apply\" > /dev/null 2>&1 &'")

    def agent_restarts(n: str) -> int:
        pod = agent_pod(cluster, n)
        return sum(c.restart_count for c in pod.status.container_statuses if c.name == "lbnodeagent")
    restarts = {n: agent_restarts(n) for n in SWAP}

    def converge(want: Dict[str, str], step: str) -> None:
        began = utcnow()
        for n in SWAP:
            wait_until(lambda n=n: ssh6(via[n], f"ip -4 -o addr show {nic[n]}", check=False).find(f" {want[n]}/") >= 0,
                       timeout=90, interval=3, description=f"{step}: {n} on {want[n]}")
            ssh6(via[n], f"sudo systemctl restart kubelet; ping -c 2 -W 1 {gw} > /dev/null; true")
        for n in SWAP:
            wait_until(lambda n=n: internal_ip(cluster, n) == want[n], timeout=120, interval=3,
                       description=f"{step}: {n}'s InternalIP {want[n]}")
        for n in SWAP:
            # The agent drops its API connections, from the old address, as
            # soon as the address goes, and its metrics and health listener
            # follows the node's address, rather than kubelet killing the
            # agent.
            wait_until(lambda n=n: (lambda log: "reconnecting to the API" in log and
                                    "moving the metrics and health listener" in log and
                                    f'"to":"{want[n]}"' in log)(agent_log(cluster, n, since=began)), timeout=60, interval=3,
                       description=f"{step}: {n}'s agent reconnected and listening on {want[n]}")
            assert agent_restarts(n) == restarts[n], f"{step}: {n}'s agent restarted"
        for n in SWAP:
            for p in cluster.core.list_namespaced_pod("kube-flannel", field_selector=f"spec.nodeName={n}").items:
                cluster.core.delete_namespaced_pod(p.metadata.name, "kube-flannel")
        wait_ds(cluster, "kube-flannel", "kube-flannel-ds")
        ips = {n: internal_ip(cluster, n) for n in node_ips}
        wait_nodes(cluster, lambda: all_capable(cluster, node_ips), timeout=180, description=f"{step}: every node egress-capable")
        wait_nodes(cluster, lambda: all(metrics.scrape_node(ip).counter("purelb_egress_tunnel_peers_down") == 0
                                        for ip in ips.values()), timeout=180,
                   description=f"{step}: every node reaching every tunnel peer")
        for addr, dst in dsts.items():
            wait_until(lambda x=addr, d=dst: x in syn_sources(cluster, router, pod.metadata.name, d), timeout=120,
                       interval=3, description=f"{step}: new connections to {dst} from {addr}")
        # Reconnected in time, no node's Lease lapsed: no agent saw a node
        # leave the election, so none took over a swapped node's addresses
        # (which left the router's neighbours on the taker). Changes that
        # keep every node (a Lease's subnets moving with its address) are
        # the election's ordinary work.
        for n in node_ips:
            left = [ln for ln in agent_log(cluster, n, since=began).splitlines()
                    if "membershipChanged" in ln and json.loads(ln).get("newNodes", len(node_ips)) < len(node_ips)]
            assert not left, f"{step}: {n} saw a node leave the election: {left[:2]}"
        first = {n: metrics.scrape_node(ip) for n, ip in ips.items()}
        time.sleep(30)
        for n, ip in ips.items():
            later = metrics.scrape_node(ip)
            for r in misdelivered:
                grew = later.counter(DATAPATH, reason=r) - first[n].counter(DATAPATH, reason=r)
                assert grew == 0, f"{step}: {n} still counting {r} (+{grew}) after converging"

    def run(step: str, change) -> None:  # noqa: ANN001
        secs = 420
        load = run_load(cluster, router, pod.metadata.name, list(dsts.values()), secs)
        time.sleep(10)
        change()
        res = load()
        for d in dsts.values():
            res.assert_tcp_survived(d, secs)
            for got in res.udp[d]:
                missing = [i for i in range(res.sent - 100, res.sent - 10) if i not in set(got)]
                assert not missing, f"{step}: flows to {d} still losing at the end: {len(missing)} of the last 90 probes"

    swapped = False

    def swap() -> None:
        nonlocal swapped
        ssh6(via[a], f"sudo sh -c 'umask 077; cat > {SWAP_FILE}' <<'EOF'\n{plan(a, orig[b])}\nEOF")
        ssh6(via[b], f"sudo sh -c 'umask 077; cat > {SWAP_FILE}' <<'EOF'\n{plan(b, orig[a])}\nEOF")
        swapped = True
        apply_all()
        converge({a: orig[b], b: orig[a]}, "swapped")

    def back() -> None:
        nonlocal swapped
        for n in SWAP:
            ssh6(via[n], f"sudo rm -f {SWAP_FILE}")
        swapped = False
        apply_all()
        converge(orig, "back on DHCP")
    try:
        run("swapped", swap)
        run("back on DHCP", back)
    finally:
        if swapped:
            for n in SWAP:
                ssh6(via[n], f"sudo rm {SWAP_FILE}; sudo netplan apply; sleep 5; sudo systemctl restart kubelet", check=False)
            for n in SWAP:
                wait_until(lambda n=n: internal_ip(cluster, n) == orig[n], timeout=180, interval=3,
                           description=f"cleanup: {n}'s InternalIP {orig[n]}")
                for p in cluster.core.list_namespaced_pod("kube-flannel", field_selector=f"spec.nodeName={n}").items:
                    cluster.core.delete_namespaced_pod(p.metadata.name, "kube-flannel")
            # flannel records each node's address: restarted on the old one,
            # it would misroute pod traffic between the nodes.
            for n in SWAP:
                wait_until(lambda n=n: cluster.core.read_node(n).metadata.annotations.get(
                    "flannel.alpha.coreos.com/public-ip") == orig[n], timeout=180, interval=3,
                    description=f"cleanup: flannel's address for {n} back to {orig[n]}")
        pin_pod(cluster)


def restart_ds(cluster: Cluster, namespace: str, name: str) -> None:
    """kubectl rollout restart: a new template annotation."""
    cluster.apps.patch_namespaced_daemon_set(name, namespace, {"spec": {"template": {"metadata": {"annotations": {
        "kubectl.kubernetes.io/restartedAt": utcnow().isoformat()}}}}})


def wait_ds(cluster: Cluster, namespace: str, name: str, timeout: float = 600) -> None:
    def done() -> bool:
        d = cluster.apps.read_namespaced_daemon_set(name, namespace)
        st = d.status
        return ((st.observed_generation or 0) >= d.metadata.generation and
                st.updated_number_scheduled == st.desired_number_scheduled and
                st.number_ready == st.desired_number_scheduled and not st.number_unavailable)
    wait_until(done, timeout=timeout, interval=3, description=f"DaemonSet {namespace}/{name} rolled out")


def test_flows_survive_a_rolling_update(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env) -> None:
    """The agents' DaemonSet restarted node by node (rollout restart) under
    a load from the pod: every TCP connection survives; routed flows stop
    for at most 1 s (each agent repoints before it withdraws, D7); a local
    address moves at most twice (off its holder with that agent's Lease,
    back with the next agent), each move at most 3 s (IPv6 5 s: DAD).
    No egress address sends a TCP RST or ICMP meanwhile. Every node is
    egress-capable afterwards with the pins it had, and each
    new agent logged enabling egress."""
    pod = client_pod(cluster)
    def node_pins(ip: str) -> List[str]:
        """The node's pins but its pods' devices' (a pod may be replaced meanwhile)."""
        return sorted(p for p in egress_pins(ip) if not p.startswith("pl_pod_tag-"))
    pins = {n: node_pins(ip) for n, ip in node_ips.items()}
    secs = 300
    routed, local = [env.routed_dst4, env.routed_dst6], [env.local_dst4, env.local_dst6]
    load = run_load(cluster, router, pod.metadata.name, routed + local, secs)
    time.sleep(10)
    since = utcnow()
    mine = [env.v4, env.v6, env.r4, env.r6]
    # Through the rollout, not the load's end: closing its sockets may reset.
    # The load's packets from no egress address too (untranslated, or the
    # CNI's masquerade to the node's): the load sends in bursts, so a short
    # window can fall between them; test_flows_survive_an_agent_restart's
    # sender is the dense check.
    with router.capture("any", moves_filter(mine), seconds=secs) as moves, \
            router.capture("any", leak_filter(load.port, mine), seconds=secs) as leaks:
        restart_ds(cluster, cluster.purelb_namespace, "lbnodeagent")
        wait_ds(cluster, cluster.purelb_namespace, "lbnodeagent")
    rolled = time.time()
    res = load()
    assert moves.count() == 0, f"an egress address sent a RST or ICMP during the update: {moves.lines[:5]}"
    assert leaks.count() == 0, f"the load's packets left from no egress address during the update: {leaks.lines[:5]}"
    assert rolled < res.start + secs - 5, f"the rollout took {rolled - res.start:.0f} s, outlasting the {secs} s load"
    for d in routed + local:
        res.assert_tcp_survived(d, secs)
    for d in routed:
        assert max(res.gaps(d)) <= 1.0, f"routed flows to {d} stopped for {res.gaps(d)} s"
    for d in local:
        bound = 5.0 if ":" in d else 3.0
        for runs in res.runs(d):
            moves = [r for r in runs if r > 0.2]
            assert len(moves) <= 2 and all(r <= bound for r in moves), \
                f"local flows to {d}: outages {moves} s, more than two moves of up to {bound} s"
    wait_nodes(cluster, lambda: all_capable(cluster, node_ips), timeout=120, description="every node egress-capable")
    for n, ip in node_ips.items():
        assert node_pins(ip) == pins[n], f"{n}: pins changed over the update: {pins[n]} -> {node_pins(ip)}"
        assert "egress enabled on this node" in agent_log(cluster, n, since), f"{n}'s new agent didn't enable egress"


def test_flows_and_holders_outlive_the_allocator(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                 env: Env, prometheus: metrics.Prometheus | None) -> None:
    """The allocator stopped (scaled to 0) under a load: the flows keep
    leaving from their slices and no address moves. A FailClosed pod on a
    node with no Active slice of its address starts held (its node's claim
    waits for the allocator, D17): none of its traffic reaches the router,
    and the agent logs the hold. Once the allocator is back its traffic
    leaves from the address. With the prometheus capability, Prometheus
    sees the allocator down (no up target, PurelbAllocatorDown pending or
    firing) while it is stopped, and up again, the alert gone, after."""
    pod = client_pod(cluster)
    target = next((n for n in sorted(node_ips) if n != pod.spec.node_name and not node_slice(cluster, n, env.r4)), None)
    assert target, f"every node has an Active slice of {env.r4}: {[node_slice(cluster, n, env.r4) for n in node_ips]}"
    addrs = (env.v4, env.v6, env.r4, env.r6)
    before = {a: announcers(cluster, a) for a in addrs}
    ns = cluster.purelb_namespace
    replicas = cluster.apps.read_namespaced_deployment("allocator", ns).spec.replicas
    name = "egress-e2e-noalloc"
    secs = 200
    dsts = [env.routed_dst4, env.routed_dst6, env.local_dst4, env.local_dst6]
    load = run_load(cluster, router, pod.metadata.name, dsts, secs)
    time.sleep(5)
    scaled = False
    try:
        cluster.apps.patch_namespaced_deployment_scale("allocator", ns, {"spec": {"replicas": 0}})
        scaled = True
        cluster.wait_rollout(ns, "allocator")
        added = utcnow()
        with router.capture("any", talk_filter(router, env.routed_dst4), seconds=400) as held:
            talker(cluster, name, NS, target, env.routed_dst4, {"app": "egress-e2e"})
            wait_until(lambda: running(cluster, NS, name), timeout=120, description=f"{name} running, held")
            settle = time.monotonic() + 30
            if prometheus:
                wait_until(lambda: allocator_seen_down(prometheus), timeout=180,
                           description="Prometheus seeing the allocator down, PurelbAllocatorDown pending")
            time.sleep(max(0.0, settle - time.monotonic()))
            assert not node_slice(cluster, target, env.r4), f"{target} got a slice of {env.r4} with no allocator"
            assert {a: announcers(cluster, a) for a in addrs} == before, "an address moved with the allocator down"
        hold = [ln for ln in agent_log(cluster, target, added).splitlines()
                if f"{NS}/{name}" in ln and "its traffic leaving the cluster is dropped until it is" in ln]
        assert hold, f"{target} didn't log holding {name}"
        assert not router_syns(held.lines), f"{name} was held, yet the router saw {router_syns(held.lines)[:5]}"
        back = utcnow()
        with router.capture("any", talk_filter(router, env.routed_dst4), seconds=400) as cap:
            cluster.apps.patch_namespaced_deployment_scale("allocator", ns, {"spec": {"replicas": replicas}})
            scaled = False
            cluster.wait_rollout(ns, "allocator")
            wait_until(lambda: node_slice(cluster, target, env.r4), timeout=120, description=f"{target}'s slice")
            p = running(cluster, NS, name)
            time.sleep(10)
        res = load()
        if prometheus:
            wait_until(lambda: allocator_seen_up(prometheus), timeout=240,
                       description="Prometheus seeing the allocator up, PurelbAllocatorDown gone")
    finally:
        if scaled:
            cluster.apps.patch_namespaced_deployment_scale("allocator", ns, {"spec": {"replicas": replicas}})
            cluster.wait_rollout(ns, "allocator")
        delete_pod_now(cluster, NS, name)
    for d in dsts:
        res.assert_tcp_survived(d, secs)
        assert max(res.gaps(d)) <= 1.0, f"flows to {d} stopped for {res.gaps(d)} s"
    srcs = {src for src, _, _ in router_syns(cap.lines)}
    assert env.r4 in srcs, f"{name}'s traffic didn't leave from {env.r4}: {srcs}"
    assert not srcs & {p.status.pod_ip, node_ips[target]}, f"{name}'s traffic left untranslated: {srcs}"
    alloc = cluster.pods(ns, "component=allocator")[0]
    assert "egress informers synced" in cluster.pod_logs(ns, alloc.metadata.name, back, "allocator"), \
        "the allocator didn't log egress starting again"


def allocator_seen_down(prom: metrics.Prometheus) -> bool:
    """No allocator target is up, and PurelbAllocatorDown is pending (its
    for: is longer than a flow) or firing."""
    alerts = prom.query('ALERTS{alertname="PurelbAllocatorDown"}')
    return not prom.query('up{container="allocator"} == 1') and \
        any(labels.get("alertstate") in ("pending", "firing") for labels, _ in alerts)


def allocator_seen_up(prom: metrics.Prometheus) -> bool:
    return bool(prom.query('up{container="allocator"} == 1')) and \
        not prom.query('ALERTS{alertname="PurelbAllocatorDown"}')


def test_a_cni_restart_keeps_flows_and_the_chain(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                env: Env) -> None:
    """flannel's DaemonSet restarted under a load: its init container writes
    its conflist again without the plugin, and purelb-cni chains it again
    on every node (D34); every flow keeps going; the next pod goes through
    the plugin (recorded, not reported) and leaves from the address."""
    ds = next((d for d in cluster.apps.list_daemon_set_for_all_namespaces().items
               if d.metadata.name == "kube-flannel-ds"), None)
    if ds is None:
        pytest.skip("needs flannel (kube-flannel-ds)")
    pod = client_pod(cluster)
    secs = 150
    dsts = [env.routed_dst4, env.routed_dst6, env.local_dst4, env.local_dst6]
    load = run_load(cluster, router, pod.metadata.name, dsts, secs)
    time.sleep(10)
    since = utcnow()
    restart_ds(cluster, ds.metadata.namespace, ds.metadata.name)
    wait_ds(cluster, ds.metadata.namespace, ds.metadata.name)
    for n, ip in node_ips.items():
        wait_until(lambda ip=ip: PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), timeout=60,
                   description=f"{n}: the plugin chained again")
    res = load()
    for d in dsts:
        res.assert_tcp_survived(d, secs)
        assert max(res.gaps(d)) <= 1.0, f"flows to {d} stopped for {res.gaps(d)} s"
    quiet = [n for n in node_ips if "the plugin is chained" not in cni_log(cluster, n, since)]
    assert not quiet, f"purelb-cni didn't log chaining the plugin again on {quiet}"
    name, n = "egress-e2e-after-cni", pod.spec.node_name
    try:
        with router.capture("any", talk_filter(router, env.routed_dst4), seconds=300) as cap:
            talker(cluster, name, NS, n, env.routed_dst4, {"app": "egress-e2e"})
            wait_until(lambda: running(cluster, NS, name), timeout=120, description=f"{name} running")
            time.sleep(5)
        assert records_of(node_ips[n], name), f"{n}: {name}'s sandbox not recorded"
        assert not unrecorded_events(cluster, NS, name), f"{name} reported as started without the plugin"
        srcs = {src for src, _, _ in router_syns(cap.lines)}
        assert srcs == {env.r4}, f"{name}'s traffic left from {srcs}, not only {env.r4}"
    finally:
        delete_pod_now(cluster, NS, name)


NO_AGENT = "purelb-e2e/no-agent"


def test_a_forgotten_uninstall_never_bricks_the_node(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                     env: Env) -> None:
    """D35: PureLB gone from a worker without the hook (its agent and
    purelb-cni kept off by a taint, the plugin left in the chain): once the
    snapshot is older than its bound (snapshotMaxAge 1m here) a FailClosed
    pod starts there, passed through without egress, recorded, and the
    plugin logs why. With the agent back, the pod's traffic leaves from the
    address."""
    pod = client_pod(cluster)
    held = set(announcers(cluster, env.v4) + announcers(cluster, env.v6))
    workers = [nd.metadata.name for nd in cluster.nodes()
               if "node-role.kubernetes.io/control-plane" not in (nd.metadata.labels or {})]
    n = next((w for w in sorted(workers) if w != pod.spec.node_name and w not in held), None)
    if n is None:
        pytest.skip(f"needs a worker apart from the pod's ({pod.spec.node_name}) and the holders ({sorted(held)})")
    ip, name, snap = node_ips[n], "egress-e2e-orphan", "/var/lib/purelb/egress-snapshot.json"
    ns = cluster.purelb_namespace
    apply_agent(cluster, True, snapshot_max_age="1m")
    tainted = False
    try:
        wait_until(lambda: (node_json(ip, snap) or {}).get("maxAgeSeconds") == 60, timeout=120,
                   description=f"{n}'s snapshot bound 1m")
        node = cluster.core.read_node(n)
        cluster.core.patch_node(n, {"spec": {"taints": (node.spec.taints and [t.to_dict() for t in node.spec.taints] or []) +
                                             [{"key": NO_AGENT, "value": "true", "effect": "NoSchedule"}]}})
        tainted = True
        for sel in ("component=lbnodeagent", "component=purelb-cni"):
            p = cluster.pod_on_node(ns, sel, n)
            if p is not None:
                cluster.core.delete_namespaced_pod(p.metadata.name, ns)
        wait_until(lambda: all(cluster.pod_on_node(ns, sel, n) is None
                               for sel in ("component=lbnodeagent", "component=purelb-cni")),
                   timeout=120, description=f"{n} with no agent and no purelb-cni")
        gone = time.time()

        def stale() -> bool:
            s = node_json(ip, snap) or {}
            written = s.get("written", "")
            return bool(written) and time.time() - utcparse(written) > s.get("maxAgeSeconds", 0) + 2
        wait_until(stale, timeout=150, interval=5, description=f"{n}'s snapshot past its bound")
        with router.capture("any", talk_filter(router, env.routed_dst4), seconds=300) as orphan:
            talker(cluster, name, NS, n, env.routed_dst4, {"app": "egress-e2e"}, tolerate=NO_AGENT)
            p = wait_until(lambda: running(cluster, NS, name), timeout=120, description=f"{name} running with no agent")
            time.sleep(5)
        assert records_of(ip, name), f"{n}: {name}'s sandbox not recorded"
        why = ssh(ip, f"sudo journalctl --since @{int(gone)} --no-pager -q | grep -F 'past its' || true", check=False)
        assert "the pod starts without egress" in why, f"{n}: the plugin didn't log passing {name}: {why[-500:]}"
        srcs = {src for src, _, _ in router_syns(orphan.lines)}
        assert srcs and env.r4 not in srcs, f"{name} passed without egress, yet left from {srcs}"
        node = cluster.core.read_node(n)
        cluster.core.patch_node(n, {"spec": {"taints": [t.to_dict() for t in node.spec.taints or [] if t.key != NO_AGENT]}})
        tainted = False
        wait_until(lambda: (lambda a: a is not None and a.status.container_statuses and
                            all(c.ready for c in a.status.container_statuses))(agent_pod(cluster, n)),
                   timeout=180, description=f"{n}'s agent back")
        wait_until(lambda: node_slice(cluster, n, env.r4), timeout=120, description=f"{n}'s slice of {env.r4}")
        with router.capture("any", talk_filter(router, env.routed_dst4), seconds=120) as adopted:
            time.sleep(15)
        srcs = {src for src, _, _ in router_syns(adopted.lines)}
        assert srcs == {env.r4}, f"with the agent back, {name}'s traffic left from {srcs}, not only {env.r4}"
    finally:
        if tainted:
            node = cluster.core.read_node(n)
            cluster.core.patch_node(n, {"spec": {"taints": [t.to_dict() for t in node.spec.taints or [] if t.key != NO_AGENT]}})
        delete_pod_now(cluster, NS, name)
        apply_agent(cluster, True)
        wait_until(lambda: all(cluster.pod_on_node(ns, sel, n) is not None
                               for sel in ("component=lbnodeagent", "component=purelb-cni")),
                   timeout=180, description=f"{n}'s agent and purelb-cni back")


CHART = "build/helm/purelb"


def test_a_downgrade_is_refused_while_a_node_is_programmed(cluster: Cluster, node_ips: Dict[str, str], env: Env,
                                                           tmp_path) -> None:
    """The chart's downgrade check (D26, design 8.10), rendered against the
    cluster: with a node's status.programmed naming a release newer than
    the chart, the render fails naming the node; older, or empty (what the
    disable case leaves), it passes. Only the check's template is rendered:
    every other object exists already, not owned by a Helm release."""
    import shutil
    helm = shutil.which("helm")
    if not helm:
        pytest.skip("needs helm")
    repo = subprocess.run(["git", "rev-parse", "--show-toplevel"], capture_output=True, text=True, check=True).stdout.strip()  # noqa: S603,S607
    chart = tmp_path / "purelb"
    (chart / "templates").mkdir(parents=True)
    for f in ("Chart.yaml", "values.yaml"):
        shutil.copy(f"{repo}/{CHART}/{f}", chart / f)
    shutil.copy(f"{repo}/{CHART}/templates/egress-downgrade-check.yaml", chart / "templates")
    text = (chart / "Chart.yaml").read_text()
    (chart / "Chart.yaml").write_text(re.sub(r"(?m)^appVersion: .*$", "appVersion: v0.17.0", text))
    n = sorted(node_ips)[-1]
    original = ((node_states(cluster).get(n) or {}).get("status") or {}).get("programmed", "")

    def render(programmed: str) -> subprocess.CompletedProcess:
        cluster.custom.patch_cluster_custom_object_status(GROUP, VERSION, "egressnodestates", n,
                                                          {"status": {"programmed": programmed}})
        return subprocess.run([helm, "template", "purelb", str(chart), "--kube-context", cluster.context,  # noqa: S603
                               "--namespace", cluster.purelb_namespace, "--dry-run=server"],
                              capture_output=True, text=True, timeout=120)
    try:
        # The agent rewrites status.programmed with its own release: try
        # again when it did so between the patch and the render.
        for _ in range(3):
            newer = render("v99.0.0")
            if newer.returncode:
                break
        assert newer.returncode, f"a node programmed by v99.0.0 didn't stop a v0.17.0 chart: {newer.stdout[-300:]}"
        assert n in newer.stderr and "v99.0.0" in newer.stderr, newer.stderr
        older = render("v0.16.6")
        assert older.returncode == 0, f"an older release's node stopped the chart: {older.stderr}"
        empty = render("")
        assert empty.returncode == 0, f"a node with nothing programmed stopped the chart: {empty.stderr}"
    finally:
        cluster.custom.patch_cluster_custom_object_status(GROUP, VERSION, "egressnodestates", n,
                                                          {"status": {"programmed": original}})


def test_agent_start_reports_and_probes(cluster: Cluster, node_ips: Dict[str, str], router: Router, env: Env,
                                        agent_metrics) -> None:
    """Design 8.1 and 6.1. The pod's sandbox record removed (as for one that
    started without the plugin) and its node's agent restarted: the new
    agent reports the pod, by a log line, a Warning event on it and a
    gauge. The next selected pod's ADD after the start sends the stage
    probe; the stage it finds is what the node reports and classifies by
    (flannel: Mark, classify by mark), and the probe never reaches the
    router."""
    pod = client_pod(cluster)
    n, ip = pod.spec.node_name, node_ips[pod.spec.node_name]
    removed = ssh(ip, f"sudo sh -c 'grep -l -F {pod.metadata.name} {RECORDS}/* | xargs -r rm -v' || true", check=False)
    assert removed.strip(), f"{n}: no record of {pod.metadata.name} to remove"
    restarted = utcnow()
    old = agent_pod(cluster, n)
    cluster.core.delete_namespaced_pod(old.metadata.name, cluster.purelb_namespace)
    wait_until(lambda: (lambda p: p is not None and p.metadata.name != old.metadata.name and
                        p.status.phase == "Running")(agent_pod(cluster, n)), timeout=120, description=f"{n}'s new agent")
    wait_until(lambda: unrecorded_events(cluster, NS, pod.metadata.name), timeout=120,
               description=f"{pod.metadata.name} reported as started without the plugin")
    assert agent_metrics(n).value("purelb_egress_cni_unrecorded_pods") >= 1
    assert "the CNI plugin has no record of the pod's sandbox" in agent_log(cluster, n)

    since = utcnow()
    try:
        with router.capture("any", f"udp dst port 9 and (dst host 198.51.100.254 or dst host 100::1)", seconds=150) as cap:
            pin_pod(cluster, node=n)
            wait_until(lambda: (lambda p: p if p.spec.node_name == n and p.metadata.name != pod.metadata.name else None)(
                client_pod(cluster)), timeout=180, description=f"a new pod on {n}")
            # A probe, or on the eBPF stage the earlier agent's stage kept: its
            # flows are in the pinned maps, and it may see no new pod.
            line = wait_until(lambda: next((ln for ln in agent_log(cluster, n, restarted).splitlines()
                                            if '"op":"egressStageProbe"' in ln and '"stage"' in ln), None),
                              timeout=60, description=f"{n}'s stage")
        assert not cap.lines, f"the probe reached the router: {cap.lines}"
    finally:
        pin_pod(cluster)
    stage = json.loads(line)["stage"]
    assert stage in ("Mark", "SourceIP", "Bypassed"), line
    if any(d.metadata.name == "kube-flannel-ds" for d in cluster.apps.list_daemon_set_for_all_namespaces().items):
        assert stage == "Mark", f"flannel: pl_pod_tag's mark reaches classify ({line})"
    want = "EBPF" if stage == "Bypassed" else "Netfilter"
    wait_until(lambda: ((node_states(cluster)[n].get("status") or {}).get("capability") or {}).get("podNodeStage") == want,
               timeout=60, description=f"{n} reporting podNodeStage {want}")
    status, reason, _ = node_condition(cluster, n, "DatapathCompatible")
    assert reason != "NetfilterBypassed", f"{n}: {status} {reason}: the eBPF stage serves these pods"
    if stage == "Bypassed":
        assert "pl_pod_out-" in " ".join(egress_pins(ip)), f"{n}: the stage's program isn't on an uplink: {egress_pins(ip)}"
        assert "classify" not in ssh(ip, "sudo nft list table inet purelb_egress", check=False), f"{n}: an nft pod stage too"
    else:
        rule = "vmap @podset" if stage == "Mark" else "vmap @pods4"
        wait_until(lambda: rule in ssh(ip, "sudo nft list chain inet purelb_egress classify", check=False), timeout=60,
                   description=f"{n} classifying with {rule}")


def test_the_snapshot_decides_while_no_agent_answers(cluster: Cluster, node_ips: Dict[str, str], env: Env) -> None:
    """D35: with no agent answering on a node (its socket moved aside), the
    plugin decides by the agent's snapshot. A pod a FailClosed policy
    selects doesn't start: its ADD fails, saying why, and kubelet retries
    until the agent answers again. A pod no policy selects starts, and
    its sandbox is recorded, so the agent doesn't report it."""
    n = sorted(node_ips)[-1]
    ip = node_ips[n]
    other = "egress-e2e-other"
    cluster.core.create_namespace(client.V1Namespace(metadata=client.V1ObjectMeta(name=other)))
    sock = "/run/purelb/egress.sock"
    ssh(ip, f"sudo mv {sock} {sock}.e2e")
    moved = True
    try:
        talker(cluster, "held", NS, n, env.routed_dst4, {"app": "egress-e2e"})
        talker(cluster, "free", other, n, env.routed_dst4, {"app": "free"})
        wait_until(lambda: running(cluster, other, "free"), timeout=120, description="the unselected pod running")
        assert records_of(ip, "free"), f"{n}: the unselected pod's sandbox not recorded"

        def refused() -> bool:
            evs = cluster.core.list_namespaced_event(NS, field_selector="involvedObject.name=held").items
            return any("the PureLB agent isn't running on this node" in (e.message or "") for e in evs)
        wait_until(refused, timeout=90, description="the FailClosed pod's ADD refused by the snapshot")
        assert running(cluster, NS, "held") is None, "a FailClosed pod started with no agent"
        ssh(ip, f"sudo mv {sock}.e2e {sock}")
        moved = False
        wait_until(lambda: running(cluster, NS, "held"), timeout=180, description="the FailClosed pod running")
        time.sleep(10)
        assert not unrecorded_events(cluster, other, "free"), "the snapshot-passed pod reported as unrecorded"
    finally:
        if moved:
            ssh(ip, f"sudo mv {sock}.e2e {sock}", check=False)
        delete_pod_now(cluster, NS, "held")
        cluster.core.delete_namespace(other)


def test_deleted_pods_flows_are_reset_and_drained(cluster: Cluster, env: Env, agent_metrics) -> None:
    """The pod moved off its node with a flow open: the node deletes the
    flow's conntrack entry and says so, its slice drains (no flow left) and
    is freed, long before the drain maximum."""
    pod = client_pod(cluster)
    n = pod.spec.node_name
    assert node_slice(cluster, n, env.v4)
    deleted0 = agent_metrics(n).counter(CT_DELETED, reason="podDeleted")
    since = utcnow()

    def ping() -> str:
        try:
            return pod_exec(cluster, pod.metadata.name, f"ping -i 0.5 -w 60 {env.local_dst4}", timeout=90)
        except Exception as exc:  # noqa: BLE001 - the pod goes under it
            return str(exc)
    in_background(ping)
    time.sleep(3)
    pin_pod(cluster, avoid=n)
    try:
        wait_until(lambda: (lambda p: p if p.spec.node_name != n else None)(client_pod(cluster)), timeout=180,
                   description=f"the pod off {n}")
        wait_until(lambda: agent_metrics(n).counter(CT_DELETED, reason="podDeleted") > deleted0, timeout=90,
                   description=f"{n} deleting the pod's flows")
        assert "deleted the flows of pods gone from this node" in agent_log(cluster, n, since)
        wait_until(lambda: not any(sl.get("address") == env.v4 for sl in
                                   ((node_states(cluster).get(n) or {}).get("spec") or {}).get("slices") or []),
                   timeout=150, interval=3, description=f"{n}'s slice of {env.v4} drained and freed")
    finally:
        pin_pod(cluster)


def test_disable_removes_everything_and_enable_rebuilds(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                         env: Env, agent_metrics, kube_context: str) -> None:
    """Egress off (D26): every node removes its tunnel, hardening table,
    pins and addresses, says so in its log, and reports egress off with no
    acks or conditions; the routed paths leave the router; the pod's open
    flow is reset and the holder's pool interface has src_valid_mark off
    again. Egress on again (kubectl purelb egress enable) rebuilds all of
    it, a node with no selected pod reporting its stage Unprobed, and the
    pod's next agent reporting it unrecorded, its record removed by off; three more rounds of kubectl purelb egress disable / enable each
    return only once every node has torn down / is programmed again."""
    cni_restarted = cni_restarts(cluster, node_ips)
    pod = client_pod(cluster)
    n = pod.spec.node_name
    # A pod just moved: its flows are egress's once its node's datapath
    # has it, which its traffic leaving from the address shows.
    def leaves_as_egress() -> bool:
        with router.capture("any", f"tcp dst port 22 and src host {env.v4}", seconds=30) as cap:
            pod_exec(cluster, pod.metadata.name, CONNECT.format(env.local_dst4))
            time.sleep(1)
        return any(src == env.v4 for src, _, _ in router_syns(cap.lines))
    wait_until(leaves_as_egress, timeout=120, interval=5, description=f"the pod on {n} leaving from {env.v4}")
    h = holder(cluster, env.v4)
    iface = nodes.address_detail(node_ips[h], env.v4).interface
    svm = f"cat /proc/sys/net/ipv4/conf/{iface}/src_valid_mark"
    assert ssh(node_ips[h], svm).strip() == "1", f"{h} {iface}: src_valid_mark on while it holds {env.v4}"
    torn0 = agent_metrics(n).counter(CT_DELETED, reason="teardown")
    pod4 = next(a.ip for a in pod.status.pod_ips if "." in a.ip)
    ping = in_background(lambda: pod_exec(cluster, pod.metadata.name, f"ping -i 0.5 -w 20 {env.local_dst4}",
                                          timeout=60))

    # The node's mark byte (an earlier case may have moved it, D18).
    field = int((((node_states(cluster).get(n) or {}).get("status") or {}).get("capability") or {})
                .get("markField", "0x000000ff"), 16)
    shift = (field & -field).bit_length() - 1

    def marked_flow() -> bool:
        """The ping's conntrack entry on n, carrying a slot (D18)."""
        out = ssh(node_ips[n], f"sudo grep 'icmp.*src={pod4} dst={env.local_dst4} ' /proc/net/nf_conntrack || true",
                  check=False)
        return any(0 < (int(m) >> shift) & 0xff < 0x80 for m in re.findall(r"mark=(\d+)", out))
    if on_ebpf_stage(cluster, n):
        time.sleep(3)  # in the NAT table, which nothing reads from outside (TestNetnsEBPFUpkeep)
    else:
        wait_until(marked_flow, timeout=15, interval=1, description=f"the pod's flow on {n}, marked with a slot")
    # The nodes running a pod any policy selects, this test's or another's,
    # read while egress is on: its EgressMembers are rebuilt a moment after
    # it comes back.
    member_nodes = {nd["node"] for m in cluster.custom.list_namespaced_custom_object(
        GROUP, VERSION, cluster.purelb_namespace, "egressmembers")["items"]
        for nd in (m.get("spec") or {}).get("nodes") or [] if nd.get("pods")}
    since = utcnow()
    # Off as the Helm pre-delete hook turns it off: it waits for every node.
    image = next(c.image for c in agent_pod(cluster, n).spec.containers if c.name == "lbnodeagent")
    hook = run_uninstall_hook(cluster, image)
    assert "every node has torn egress down" in hook, hook
    cni_owned = set()
    assert not any(egress.capable_nodes(cluster).values()), "egress off on every node once the hook is done"
    for node, ip in node_ips.items():
        st = (node_states(cluster).get(node) or {}).get("status") or {}
        assert not st.get("programmed"), f"{node}: still programmed"
        log = agent_log(cluster, node, since)
        # Known only once teardown tried: the CNI put the entry back.
        if (node_json(ip, "/run/purelb/cni-status.json") or {}).get("reason") == "CNIOwned":
            # The CNI's own configuration chains it: entry and binary stay.
            cni_owned.add(node)
            assert PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), node
            assert "the CNI's own configuration chains the plugin" in log, node
            continue
        assert PLUGIN not in cni_chain(ip)[1], f"{node}: still chained"
        assert not has_plugin_binary(ip), f"{node}: plugin binary left"
        for f in ("/var/lib/purelb/egress-snapshot.json", "/var/lib/purelb/cni-desired.json", RECORDS):
            assert ssh(ip, f"sudo test -e {f} && echo yes || true", check=False).strip() != "yes", f"{node}: {f} left"
        assert (node_json(ip, "/run/purelb/cni-status.json") or {}).get("chain") == "Off", node
        assert log.index("the plugin is out of the CNI chain") < log.index("egress datapath removed"), \
            f"{node}: the plugin out of the chain before the datapath goes (D26)"
    for node, ip in node_ips.items():
        wait_until(lambda ip=ip: "does not exist" in ssh(ip, f"ip link show {TUNNEL} 2>&1 || true", check=False),
                   timeout=60, description=f"{node}: the tunnel removed")
        assert "purelb_egress" not in ssh(ip, "sudo nft list tables", check=False), node
        assert egress_pins(ip) == [], f"{node}: egress pins left"
        assert not nodes.has_address(ip, env.r4), node
        st = (node_states(cluster).get(node) or {}).get("status") or {}
        assert not st.get("announcing") and not st.get("conditions"), f"{node}: status cleared"
        assert "egress datapath removed" in agent_log(cluster, node, since), node
    assert nodes.nodes_with_address(node_ips, env.v4) == [], "the local address withdrawn"
    wait_until(lambda: not router.nexthops(f"{env.r4}/32"), timeout=90, description="the routed paths gone")
    assert agent_metrics(n).counter(CT_DELETED, reason="teardown") > torn0, f"{n} reset the pod's flow: {ping()[-400:]}"
    assert "reset egress's flows" in agent_log(cluster, n, since)
    assert ssh(node_ips[h], svm).strip() == "0", f"{h} {iface}: src_valid_mark off again"
    # Nothing left over, and with no node announcing, the policy says so.
    wait_until(lambda: agent_metrics(n).value("purelb_egress_orphan_pins") == 0, timeout=30, description=f"{n}: no orphan pins")
    wait_until(lambda: policy_condition(cluster, "local", "Announced") == ("False", "NoAnnouncer"), timeout=60,
               description="the policy reporting NoAnnouncer")

    on = utcnow()
    # On again with kubectl purelb egress enable: it checks each node first,
    # and returns once every node is programmed and DatapathReady.
    out = guard.plugin_run(kube_context, "egress", "enable", "--lbnodeagent", "default")
    for node in node_ips:
        assert re.search(rf"^  {re.escape(node)}: egress programmed and DatapathReady at ", out, re.M), f"{node}:\n{out}"
    # Off cleared every node's stage and its pins: a node with no selected
    # pod has nothing to probe, so it reports Unprobed, in its status and in
    # kubectl purelb egress nodes.
    unprobed = sorted(set(node_ips) - member_nodes)
    assert unprobed, f"every node has a selected pod: {member_nodes}"
    rows = {r["node"]: r for r in guard.plugin_json(kube_context, "egress", "nodes")}
    for node in unprobed:
        assert rows[node]["stage"] == "Unprobed", f"{node}: {rows[node]}"
        assert ((node_states(cluster)[node].get("status") or {}).get("capability") or {}).get("podNodeStage") == "Unprobed", node
    wait_until(lambda: all_capable(cluster, node_ips), timeout=180, description="egress back on every node")
    for n, ip in node_ips.items():
        assert TUNNEL in ssh(ip, f"ip -br link show {TUNNEL}", check=False), n
        wait_until(lambda ip=ip: PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), timeout=60,
                   description=f"{n}: the plugin chained again")
        assert (node_states(cluster)[n].get("status") or {}).get("programmed"), n
    for a in (env.v4, env.v6):
        wait_until(lambda a=a: len(announcers(cluster, a)) == 1, timeout=120, description=f"one holder of {a}")
    wait_until(lambda: len(router.nexthops(f"{env.r4}/32")) == len(node_ips), timeout=120,
               description="the routed paths back")
    # The pod ran through it, so no ADD asks the plugin to probe: its node
    # probes as the running pod's (user decision 2026-11-21), reaches its
    # stage, and the pod's traffic leaves from the address again.
    pn = pod.spec.node_name

    def stage() -> str:
        """The stage pn's probe found; "" while it reports Unprobed."""
        s = (((node_states(cluster).get(pn) or {}).get("status") or {}).get("capability") or {}).get("podNodeStage", "")
        return "" if s == "Unprobed" else s
    if int(ssh(node_ips[pn], "ip -o link show type netkit | wc -l", check=False).strip() or 0):
        # netkit: the agent's frames would skip the peer's programs, so it
        # doesn't probe as a running pod; the node waits for a selected pod
        # to start, whose ADD probes (user decision 2026-11-21).
        time.sleep(15)
        assert not stage(), f"{pn}: a stage with no pod started, on netkit"
        assert "probing the pod stage as a running pod's" not in agent_log(cluster, pn, on), pn
        starter = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "egress-e2e-starter", "labels": {"app": "egress-e2e"}},
                   "spec": {"terminationGracePeriodSeconds": 1, "nodeSelector": {"kubernetes.io/hostname": pn},
                            "tolerations": [{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists",
                                             "effect": "NoSchedule"}],
                            "containers": [{"name": "c", "image": backend.IMAGE, "command": ["sleep", "infinity"]}]}}
        cluster.core.create_namespaced_pod(NS, starter)
        try:
            wait_until(stage, timeout=90, description=f"{pn}: its stage, once a selected pod started")
            assert "asking the plugin for the stage probe" in agent_log(cluster, pn, on), f"{pn}: the starting pod's ADD probed"
        finally:
            cluster.core.delete_namespaced_pod("egress-e2e-starter", NS, grace_period_seconds=0)
    else:
        wait_until(stage, timeout=90, description=f"{pn}: its stage, with no pod started")
        assert "probing the pod stage as a running pod's" in agent_log(cluster, pn, on), f"{pn}: probed as {pod.metadata.name}'s"
    assert '"msg":"stage probe"' in agent_log(cluster, pn, on), f"{pn}: the probe settled"
    wait_until(leaves_as_egress, timeout=120, interval=5, description=f"the pod on {pn} leaving from {env.v4} again")
    # Each node's settings check out.
    live = subprocess.run([str(guard.PLUGIN), "validate", "--live", "--context", kube_context, "-o", "json"],  # noqa: S603
                          capture_output=True, text=True, timeout=300)
    checks = json.loads(live.stdout)["checks"]
    assert any("bpffs is mounted" in c["message"] for c in checks), checks
    assert not [c for c in checks if c["status"] == "FAIL" and c["message"].startswith("Egress")], checks

    if pn not in cni_owned:
        # Off removed the plugin's sandbox records. The agent that saw the
        # pod's ADD still knows its sandbox; the next one doesn't, so it
        # reports the pod (design 8.1), by an event, a log line and the
        # gauge, naming the removal as a cause and not claiming the pod
        # started without the plugin, which it didn't.
        restarted = utcnow()
        old = agent_pod(cluster, pn)
        cluster.core.delete_namespaced_pod(old.metadata.name, cluster.purelb_namespace)
        wait_until(lambda: (lambda p: p is not None and p.metadata.name != old.metadata.name and
                            p.status.phase == "Running")(agent_pod(cluster, pn)), timeout=120,
                   description=f"{pn}'s new agent")

        def reported() -> List[client.CoreV1Event]:
            return [e for e in unrecorded_events(cluster, NS, pod.metadata.name)
                    if (e.last_timestamp or e.event_time) and
                    (e.last_timestamp or e.event_time) >= restarted.replace(microsecond=0)]
        wait_until(reported, timeout=120, description=f"{pod.metadata.name} reported by {pn}'s new agent")
        msg = reported()[0].message
        assert "or egress was disabled on this node since it started, which removes the records" in msg, msg
        assert "started without" not in msg, msg
        assert agent_metrics(pn).value("purelb_egress_cni_unrecorded_pods") >= 1
        assert "the CNI plugin has no record of the pod's sandbox" in agent_log(cluster, pn, restarted)
        wait_until(lambda: all_capable(cluster, node_ips), timeout=180, description=f"egress back on {pn}")

    # On again during the teardown: the files the plugin reads are the new
    # session's, and the old teardown ending leaves them, so the installer
    # keeps the chain and no node reports it missing.
    since = utcnow()
    apply_agent(cluster, False)
    wait_until(lambda: "removing the egress datapath" in agent_log(cluster, n, since), timeout=60, interval=0.2,
               description=f"{n}: tearing down")
    apply_agent(cluster, True)
    for node, ip in node_ips.items():
        wait_until(lambda node=node: "egress datapath removed" in agent_log(cluster, node, since), timeout=60,
                   description=f"{node}: the old teardown over")
        wait_until(lambda node=node: "asked purelb-cni to chain the CNI plugin" in agent_log(cluster, node, since), timeout=120,
                   description=f"{node}: the new session asked for the plugin")
    wait_until(lambda: all_capable(cluster, node_ips), timeout=180, description="egress back on every node")
    time.sleep(10)  # past the installer's and the agent's next looks at the file
    for node, ip in node_ips.items():
        assert ssh(ip, "sudo test -e /var/lib/purelb/cni-desired.json && echo yes || true", check=False).strip() == "yes", \
            f"{node}: the new session's desired state removed by the old teardown"
        assert (node_json(ip, "/run/purelb/cni-status.json") or {}).get("chain") == "Present", node
        assert PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), node
        wait_until(lambda node=node: agent_metrics(node).counter(
            "purelb_egress_node_conditions_false", condition="DatapathCompatible", reason="ChainMissing") == 0,
            timeout=30, description=f"{node}: not reporting ChainMissing")

    # Every enable copies the plugin binary, which is bigger than the
    # installer's memory limit.
    # Off and on with kubectl purelb egress disable / enable, each
    # returning once every node has removed egress / is programmed again.
    for _ in range(3):
        since = utcnow()
        out = guard.plugin_run(kube_context, "egress", "disable", "--lbnodeagent", "default")
        for node in node_ips:
            assert re.search(rf"^  {re.escape(node)}: egress removed at ", out, re.M), f"{node}:\n{out}"
            assert not ((node_states(cluster).get(node) or {}).get("status") or {}).get("programmed"), f"{node}: still programmed"
            assert "egress datapath removed" in agent_log(cluster, node, since), f"{node}: no teardown logged"
        wait_until(lambda: not any(egress.capable_nodes(cluster).values()), timeout=180, description="egress off on every node")
        since = utcnow()
        owned = {node for node, ip in node_ips.items()
                 if (node_json(ip, "/run/purelb/cni-status.json") or {}).get("reason") == "CNIOwned"}
        out = guard.plugin_run(kube_context, "egress", "enable", "--lbnodeagent", "default")
        for node in node_ips:
            assert re.search(rf"^  {re.escape(node)}: egress programmed and DatapathReady at ", out, re.M), f"{node}:\n{out}"
        wait_until(lambda: all_capable(cluster, node_ips), timeout=180, description="egress back on every node")
        for node, ip in node_ips.items():
            wait_until(lambda ip=ip: PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), timeout=120,
                       description=f"{node}: the plugin chained again")
            if node not in owned:
                wait_until(lambda node=node: "plugin binary installed" in cni_log(cluster, node, since), timeout=60,
                           description=f"{node}: the binary copied")

    # Break-glass: the node's agent is gone and egress is still programmed.
    # cleanup refuses while the LBNodeAgent enables egress, removes all of it
    # with --force, and the agent coming back rebuilds it.
    n = next(w.metadata.name for w in cluster.nodes()
             if "node-role.kubernetes.io/control-plane" not in (w.metadata.labels or {}) and w.metadata.name in node_ips)
    ip = node_ips[n]
    assert egress_pins(ip) and PLUGIN in cni_chain(ip)[1], f"{n}: programmed before cleanup"
    keep_off = {"spec": {"template": {"spec": {"affinity": {"nodeAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": {
        "nodeSelectorTerms": [{"matchExpressions": [{"key": "kubernetes.io/hostname", "operator": "NotIn", "values": [n]}]}]}}}}}}}
    cluster.apps.patch_namespaced_daemon_set("lbnodeagent", cluster.purelb_namespace, keep_off)
    try:
        wait_until(lambda: agent_pod(cluster, n) is None, timeout=240, interval=3, description=f"{n}'s agent gone")
        assert egress_pins(ip), f"{n}: a stopped agent leaves its state"
        refused = subprocess.run([str(guard.PLUGIN), "egress", "cleanup", "--node", n, "--context", kube_context],  # noqa: S603
                                 capture_output=True, text=True, timeout=60)
        assert refused.returncode != 0 and "enables egress" in refused.stderr, refused
        cleaned = subprocess.run([str(guard.PLUGIN), "egress", "cleanup", "--node", n, "--force", "--context", kube_context],  # noqa: S603
                                 capture_output=True, text=True, timeout=300)
        assert cleaned.returncode == 0 and "egress removed" in cleaned.stdout, cleaned
        assert egress_pins(ip) == [], f"{n}: egress pins left by cleanup"
        assert "does not exist" in ssh(ip, f"ip link show {TUNNEL} 2>&1 || true", check=False), f"{n}: tunnel left"
        assert "purelb_egress" not in ssh(ip, "sudo nft list tables", check=False), f"{n}: nft table left"
        if n in owned:
            # The CNI's own configuration chains the plugin (Cilium's
            # cni.configMap): entry and binary stay, said as a warning.
            assert "WARN" in cleaned.stdout and "CNI's own configuration" in cleaned.stdout, cleaned
            assert PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), f"{n}: the CNI-owned entry needs its binary"
        else:
            assert "WARN" not in cleaned.stdout, cleaned
            assert PLUGIN not in cni_chain(ip)[1] and not has_plugin_binary(ip), f"{n}: plugin left"
        for f in ("/var/lib/purelb/egress-snapshot.json", "/var/lib/purelb/cni-desired.json", RECORDS):
            assert ssh(ip, f"sudo test -e {f} && echo yes || true", check=False).strip() != "yes", f"{n}: {f} left"
    finally:
        restore = {"spec": {"template": {"spec": {"affinity": None}}}}
        cluster.apps.patch_namespaced_daemon_set("lbnodeagent", cluster.purelb_namespace, restore)
    wait_until(lambda: agent_pod(cluster, n) is not None and all_capable(cluster, node_ips) and egress_pins(ip),
               timeout=420, interval=5, description=f"{n} rebuilt by the agent coming back")
    wait_until(lambda: PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), timeout=120, description=f"{n}: chained again")
    for a in (env.v4, env.v6):
        wait_until(lambda a=a: len(announcers(cluster, a)) == 1, timeout=120, description=f"one holder of {a}")
    # All those copies stayed inside the installer's memory limit: a kill
    # would restart it and could leave a partial copy.
    assert cni_restarts(cluster, node_ips) == cni_restarted, "purelb-cni restarted during the test"
    for node, ip in node_ips.items():
        assert ssh(ip, f"sudo find {CNI_BIN} -maxdepth 1 -name '.purelb-egress-*'", check=False).strip() == "", \
            f"{node}: a partial copy of the plugin left"


def test_a_rebooted_nodes_pod_never_leaves_unclassified(cluster: Cluster, node_ips: Dict[str, str], router: Router,
                                                        env: Env) -> None:
    """A worker node rebooted with a FailClosed pod that talks from its
    first moment (design 8.1, D35, D12): through the boot window, while the
    CNI rewrites its configuration and before the agent runs, and after,
    the router never sees the pod's traffic from the node's address or the
    pod's own, only from the policy's; purelb-cni chains the plugin again;
    the pod's new sandbox went through the plugin (recorded, not reported);
    its traffic leaves from the address again. A sandbox started in the CNI
    boot window (its CNI rewrote its configuration list without the plugin;
    design 8.1) has no record: it is reported, and its traffic leaves
    unclassified only until the agent holds it."""
    workers = [nd.metadata.name for nd in cluster.nodes()
               if "node-role.kubernetes.io/control-plane" not in (nd.metadata.labels or {}) and nd.metadata.name in node_ips]
    if not workers:
        pytest.skip("no worker node to reboot")
    held = set(announcers(cluster, env.v4) + announcers(cluster, env.v6))
    n = next((w for w in sorted(workers) if w not in held), sorted(workers)[0])
    ip = node_ips[n]
    me = my_address(router.host)
    name = "egress-e2e-reboot"
    talker(cluster, name, NS, n, env.routed_dst4, {"app": "egress-e2e"})

    def probed() -> Optional[Dict[str, str]]:
        # The latest: an agent container can outlive a change of its CNI's
        # configuration (natOutgoing), and its first probe with it.
        return next((json.loads(ln) for ln in reversed(agent_log(cluster, n).splitlines())
                     if '"op":"egressStageProbe"' in ln and '"stage"' in ln), None)

    try:
        before = wait_until(lambda: running(cluster, NS, name), timeout=120, description=f"{name} running on {n}")
        restarts = before.status.container_statuses[0].restart_count

        def agent_status() -> Optional[client.V1ContainerStatus]:
            p = agent_pod(cluster, n)
            return next((c for c in (p.status.container_statuses or []) if c.name == "lbnodeagent"), None) if p else None

        agent_restarts = agent_status().restart_count
        stage = wait_until(probed, timeout=60, description=f"{n}'s stage")["stage"]
        with router.capture("any", f"tcp dst port 22 and dst host {env.routed_dst4} and not src host {me}",
                            seconds=900) as cap:
            boot = ssh(ip, "cat /proc/sys/kernel/random/boot_id").strip()
            ssh(ip, "sudo systemctl reboot", check=False)
            wait_until(lambda: (lambda b: b and b != boot)(
                ssh(ip, "cat /proc/sys/kernel/random/boot_id", timeout=10, check=False).strip()),
                timeout=600, interval=10, description=f"{n} rebooted")
            wait_until(lambda: (lambda p: p if p and p.status.container_statuses and
                                p.status.container_statuses[0].restart_count > restarts and
                                p.status.container_statuses[0].ready else None)(running(cluster, NS, name)),
                       timeout=600, interval=5, description=f"{name} running again after the reboot")
            # EgressNodeState keeps the capability written before the boot:
            # first the agent's own restart, ready (its caches synced).
            wait_until(lambda: (lambda c: c and c.restart_count > agent_restarts and c.ready)(agent_status()),
                       timeout=600, interval=5, description=f"{n}'s agent running again after the reboot")
            wait_until(lambda: egress.capable_nodes(cluster).get(n), timeout=300, interval=5,
                       description=f"{n} egress-capable again")
            time.sleep(20)
        after = running(cluster, NS, name)
        syns = router_syns(cap.lines)
        leaks = set(node_ips.values()) | {before.status.pod_ip, after.status.pod_ip}
        stray = sorted({src for src, _, _ in syns if src in leaks})
        # The CNI boot window (design 8.1; user decisions 2026-10-20 and
        # 2026-11-03): a CNI that rewrites its conflist at boot without the
        # plugin lets a sandbox start without it, until purelb-cni chains it
        # again (Antrea about 7 s, Calico's install-cni about 25 ms). /run is
        # emptied at boot and refused sandboxes leave no record, so no record
        # of the pod means its running sandbox bypassed the plugin. It must
        # then be reported, and its traffic leave unclassified only until
        # the agent holds it.
        boot_window = not records_of(ip, name)
        # The router's lines, with its timestamps: when, against the reboot.
        when = [ln for ln in cap.lines if any(f" {s}." in ln for s in stray)][:10]
        assert boot_window or not stray, f"through the reboot the pod's SYNs left from {stray}, not only {env.r4}: {when}"
        if stray:
            first = next(i for i, (src, _, _) in enumerate(syns) if src in leaks)
            back = next((i for i, (src, _, _) in enumerate(syns) if i > first and src == env.r4), len(syns))
            assert not any(src in leaks for src, _, _ in syns[back:]), \
                f"the pod's SYNs left unclassified again after it was held: {when}"
        assert any(src == env.r4 for src, _, _ in syns[-20:]), f"the pod's traffic not back on {env.r4}: {syns[-5:]}"
        assert PLUGIN in cni_chain(ip)[1] and has_plugin_binary(ip), f"{n}: the plugin not chained again"
        reported = [e for e in unrecorded_events(cluster, NS, name)
                    if e.last_timestamp is None or e.last_timestamp.timestamp() > time.time() - 900]
        if boot_window:
            assert reported, f"{n}: the pod's sandbox started without the plugin and wasn't reported"
        else:
            assert records_of(ip, name), f"{n}: the pod's new sandbox has no record: it bypassed the plugin"
            assert not reported, "reported as started without the plugin"
        # The table is rewritten many times during a boot: the probe still
        # counts every datagram it sent, and finds the same stage. In the
        # boot window the pod's sandbox started before the plugin, so it
        # sent no ADD and asked no probe: the node classifies by source
        # address until a selected pod's ADD probes.
        if boot_window:
            print(f"{n}: the pod's sandbox started before the plugin (the boot window): no probe from it")
            return
        probe = wait_until(probed, timeout=60, description=f"{n}'s stage after the reboot")
        if stage == "SourceIP" and probe["stage"] == "Mark":
            # The probe ran before the CNI's dataplane cleared pl_pod_tag's
            # mark (Calico eBPF, finishing its start after the boot): the
            # first FailClosed flow without the mark moves the node back to
            # source addresses, classified by them meanwhile (Backstop, user
            # decision 2026-11-20).
            wait_until(lambda: "classifying every pod by source address" in agent_log(cluster, n), timeout=120,
                       description=f"{n} back to classifying by source address")
        else:
            assert probe["stage"] == stage, f"{n}: {stage} before the reboot: {probe}"
        if stage != "Bypassed":
            counts = re.findall(r"IPv[46] (\d+)/(\d+)/(\d+)", probe["detail"])
            assert counts and all(c == ("3", "3", "3") or (stage == "SourceIP" and c[0] == c[2] == "3") for c in counts), \
                f"{n}: the probe lost count: {probe}"
    finally:
        delete_pod_now(cluster, NS, name)
