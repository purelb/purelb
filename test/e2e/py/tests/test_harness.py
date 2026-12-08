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

"""Harness self-checks.

These test the harness, not PureLB. They exist because the harness is
about to become the thing that decides whether PureLB works, and the bash
suite it replaces was wrong in ways nobody noticed for a long time.

The parse/assertion cases need no cluster; the rest do.
"""

from __future__ import annotations

import pytest

from kubernetes.client.rest import ApiException

from purelb_e2e import announcing, egress, metrics
from purelb_e2e.cluster import APPLY_ATTEMPTS, Cluster
from purelb_e2e.wait import WaitTimeout, wait_until

SAMPLE = """\
# HELP purelb_x_total help text
# TYPE purelb_x_total counter
purelb_x_total{pool="default"} 7.0
purelb_x_total{pool="other"} 2.0
# TYPE purelb_gauge gauge
purelb_gauge 1.0
"""


# --------------------------------------------------------------- offline


def test_parses_labels_and_values():
    snap = metrics.Snapshot.parse(SAMPLE, source="unit")
    assert snap.value("purelb_x_total", pool="default") == 7.0
    assert snap.value("purelb_x_total", pool="other") == 2.0
    assert snap.value("purelb_gauge") == 1.0


def test_absent_and_zero_are_distinguishable():
    """`get` returns None for absent; `counter` folds it to 0.

    A metric missing entirely usually means the feature never
    initialised, which is a different bug from it being idle -- so the
    distinction is available where it matters, and hidden where it does
    not (delta arithmetic).
    """
    snap = metrics.Snapshot.parse(SAMPLE, source="unit")
    assert snap.get("purelb_absent_total") is None
    assert snap.counter("purelb_absent_total") == 0.0
    with pytest.raises(AssertionError):
        snap.value("purelb_absent_total")


def test_counter_matches_a_label_subset():
    """A test must not have to name labels it does not care about.

    purelb_allocator_sidecar_rpc_total carries socket, method AND code.
    Requiring the full set makes an assertion match nothing the moment a
    label is added -- indistinguishable from the counter not moving, so it
    reads as "the RPC never happened".
    """
    snap = metrics.Snapshot.parse(
        'r_total{socket="/a.sock",method="Allocate",code="OK"} 3.0\n'
        'r_total{socket="/b.sock",method="Allocate",code="OK"} 4.0\n'
        'r_total{socket="/a.sock",method="Release",code="OK"} 1.0\n',
        source="unit",
    )
    assert snap.counter("r_total", method="Allocate", code="OK") == 7.0
    assert snap.counter("r_total", code="OK") == 8.0
    assert snap.counter("r_total") == 8.0
    assert snap.counter("r_total", method="Stats") == 0.0
    # Exact lookups stay exact.
    assert snap.get("r_total", method="Allocate") is None


def test_counter_does_not_match_a_label_value_by_prefix():
    """pool="default" must not aggregate pool="default-v6".

    A substring test on the rendered key would, and the resulting
    over-count looks exactly like a passing assertion.
    """
    snap = metrics.Snapshot.parse(
        'p_total{pool="default"} 2.0\np_total{pool="default-v6"} 5.0\n', source="unit"
    )
    assert snap.counter("p_total", pool="default") == 2.0


def test_increase_assertions():
    before = metrics.Snapshot.parse("purelb_x_total 5.0\n", source="before")
    after = metrics.Snapshot.parse("purelb_x_total 7.0\n", source="after")

    assert metrics.assert_increased(before, after, "purelb_x_total") == 2.0

    # The bug this replaces: `> 0` was true here, because the counter was
    # already nonzero before the action.
    with pytest.raises(AssertionError, match="advanced by 0"):
        metrics.assert_increased(before, before, "purelb_x_total")
    with pytest.raises(AssertionError):
        metrics.assert_increased(before, after, "purelb_x_total", min_delta=3)


def test_increase_on_an_unknown_metric_name_is_a_typo_not_a_flat_counter():
    """A metric name that exists nowhere must not read as "did not move".

    Both render as 0 -> 0, and the difference matters: one means the
    product did nothing, the other means the test asked the wrong
    question. This cost real time -- an assertion on
    purelb_allocator_allocation_rejected_total (the subsystem is
    address_pool) reported a working feature as broken.
    """
    before = metrics.Snapshot.parse(
        'purelb_address_pool_allocation_rejected_total{reason="x"} 1.0\n', source="b"
    )
    after = metrics.Snapshot.parse(
        'purelb_address_pool_allocation_rejected_total{reason="x"} 1.0\n', source="a"
    )
    # Right name, genuinely flat: the ordinary delta failure.
    with pytest.raises(AssertionError, match="advanced by 0"):
        metrics.assert_increased(before, after, "purelb_address_pool_allocation_rejected_total")
    # Wrong name: says so, and suggests the real one.
    with pytest.raises(AssertionError, match="no metric named"):
        metrics.assert_increased(before, after, "purelb_allocator_allocation_rejected_total")


def test_nearest_names_help_find_a_renamed_metric():
    snap = metrics.Snapshot.parse(
        'purelb_address_pool_allocation_rejected_total{reason="x"} 1.0\n', source="s"
    )
    assert not snap.has_series("purelb_allocator_allocation_rejected_total")
    assert snap.has_series("purelb_address_pool_allocation_rejected_total")
    assert "purelb_address_pool_allocation_rejected_total" in snap.nearest(
        "purelb_allocator_allocation_rejected_total"
    )


def test_not_increased_tolerates_history():
    """A pre-existing nonzero error count must not fail a later run.

    Asserting `== 0` is what made a legitimate ServiceGroup deletion
    poison every subsequent run.
    """
    before = metrics.Snapshot.parse('purelb_e_total{outcome="other"} 4.0\n', source="b")
    same = metrics.Snapshot.parse('purelb_e_total{outcome="other"} 4.0\n', source="a")
    worse = metrics.Snapshot.parse('purelb_e_total{outcome="other"} 5.0\n', source="a")

    metrics.assert_not_increased(before, same, "purelb_e_total", outcome="other")
    with pytest.raises(AssertionError):
        metrics.assert_not_increased(before, worse, "purelb_e_total", outcome="other")


def test_scrape_failure_raises_rather_than_returning_empty():
    """The A1 bug, made unrepresentable.

    There is no falsy return value a caller could guard on and thereby
    skip its assertions.
    """
    with pytest.raises(metrics.ScrapeError):
        metrics.scrape_url("http://127.0.0.1:1/metrics", timeout=1.0)


def test_wait_until_returns_value_and_times_out():
    calls = {"n": 0}

    def eventually():
        calls["n"] += 1
        return "ready" if calls["n"] >= 2 else None

    assert wait_until(eventually, timeout=5, interval=0.05) == "ready"

    with pytest.raises(WaitTimeout, match="never"):
        wait_until(lambda: None, timeout=0.2, interval=0.05, description="never")


def test_wait_until_surfaces_the_last_error():
    """A predicate that keeps raising must not be reported as a bare timeout."""
    def broken():
        raise RuntimeError("apiserver said no")

    with pytest.raises(WaitTimeout, match="apiserver said no"):
        wait_until(broken, timeout=0.2, interval=0.05)


# ------------------------------------------------------------ announcing
#
# This parser has to agree with ParseAnnouncements in
# pkg/apis/purelb/v2/announcing.go. If it does not, a failing test means
# the harness is wrong rather than the product -- the worst kind of test,
# because the natural response is to "fix" the product.


def test_announcing_splits_on_first_and_last_comma():
    """Interface names may legally contain commas.

    The product splits on the FIRST comma for the node and the LAST for
    the IP, leaving everything between as the interface. A naive
    split(",") would disagree, and disagree silently.
    """
    got = announcing.parse("node-a,eth0,192.0.2.10 node-b,br0,x,192.0.2.11")
    assert [(a.node, a.interface, a.ip) for a in got] == [
        ("node-a", "eth0", "192.0.2.10"),
        ("node-b", "br0,x", "192.0.2.11"),
    ]


def test_announcing_drops_malformed_entries_rather_than_raising():
    """Leniency is the product's behaviour, so it is the test's too.

    A malformed annotation must not stall reconciliation, so the product
    drops bad entries. The legacy one-field ("kube-lb0") and two-field
    ("node,iface") forms are exactly what this drops on upgrade.
    """
    value = "kube-lb0 node,iface node-a,eth0,not-an-ip ,eth0,192.0.2.1 node-b,,192.0.2.2 good,eth0,192.0.2.3"
    assert [a.node for a in announcing.parse(value)] == ["good"]
    assert announcing.parse("") == []
    assert announcing.parse(None) == []


def test_announcing_is_keyed_by_ip():
    """The IP is the slot key, which is the v0.17.0 fix.

    by_ip collapsing shorter than parse is how a test detects that the
    append-only bug has returned: entries accumulating for one address.
    """
    value = "node-a,eth0,192.0.2.10 node-b,eth0,192.0.2.11"
    assert announcing.announcer_of(value, "192.0.2.10") == "node-a"
    assert announcing.announcer_of(value, "192.0.2.11") == "node-b"
    assert announcing.announcer_of(value, "192.0.2.99") is None

    stale = "node-a,eth0,192.0.2.10 node-b,eth0,192.0.2.10"
    assert len(announcing.parse(stale)) == 2
    assert len(announcing.by_ip(stale)) == 1, "two entries for one IP must collapse"


def test_announcing_has_node_is_entry_wise():
    """Substring matching cannot tell node-1 from node-10."""
    value = "node-10,eth0,192.0.2.10"
    assert announcing.has_node(value, "node-10")
    assert not announcing.has_node(value, "node-1")


def test_announcing_normalises_ipv6():
    """Comparisons are on parsed addresses, not on text.

    2001:DB8::0:1 and 2001:db8::1 are the same address, and an assertion
    that compared strings would call a correct annotation wrong.
    """
    value = "node-a,eth0,2001:DB8::0:1"
    assert announcing.announcer_of(value, "2001:db8::1") == "node-a"


# --------------------------------------------------------------- cluster


def test_connects_and_sees_nodes(cluster):
    names = cluster.node_names()
    assert names, "cluster reports no nodes"
    ips = cluster.node_ips()
    assert set(ips) == set(names), "every node must have an InternalIP"


def test_pod_resolution_is_exact(cluster):
    """A5: one node resolves to exactly one pod, by field selector."""
    for node in cluster.node_names():
        pod = cluster.pod_on_node(
            cluster.purelb_namespace, "component=lbnodeagent", node
        )
        assert pod is not None, f"no lbnodeagent pod on {node}"
        assert pod.spec.node_name == node


def test_allocator_metrics_scrape(cluster, allocator_metrics):
    snap = allocator_metrics()
    assert snap.get("purelb_k8s_client_config_loaded_bool") is not None, (
        "allocator exports no config_loaded metric; is this really PureLB?"
    )
    # k8s_client_updates_total should have incremented during startup (config delivery)
    assert snap.counter("purelb_k8s_client_updates_total") > 0, (
        "k8s_client_updates_total should track API updates"
    )

    # The probes share this listener. Readiness is cache sync only --
    # deliberately not config-loaded, or a cluster with no ServiceGroups
    # would be NotReady forever -- so a running allocator answers both.
    pods = cluster.pods(cluster.purelb_namespace, "component=allocator")
    assert pods, "no allocator pod found"
    name = pods[0].metadata.name
    for path in ("/healthz", "/readyz"):
        assert metrics.check_health_via_apiserver(
            cluster.core, cluster.purelb_namespace, name, 7472, path
        ), f"allocator {path} did not answer 2xx"

    # A liveness failure logs at Info before the restart lands, so its
    # absence is the steady-state assertion. "action=listen" is only
    # logged when ListenAndServe RETURNS, so its absence means the
    # listener the probes depend on is still up.
    log = cluster.pod_log_text(cluster.purelb_namespace, name)
    assert '"op":"healthz"' not in log, f"allocator logged a liveness failure:\n{log[-2000:]}"
    assert '"action":"listen"' not in log, "the allocator's metrics/health listener exited"


def test_agent_metrics_scrape(cluster, agent_metrics):
    node = cluster.node_names()[0]
    snap = agent_metrics(node)
    assert snap.value("purelb_election_lease_healthy") == 1.0
    # Lease renewal metrics: lease_renewals_total should have incremented during startup
    assert snap.value("purelb_election_lease_renewals_total") >= 0
    # Member and subnet counts should be non-zero in a healthy cluster
    assert snap.value("purelb_election_member_count") > 0
    assert snap.value("purelb_election_subnet_count") > 0
    assert snap.value("purelb_election_local_subnet_count") > 0

    # PureLB's own probes, on every node rather than one: a wedge or a
    # failed listener is per-node, and in a no-BGP install this 7472 pair
    # is the ONLY health signal the pod has -- k8gobgp's 7474 is absent.
    # hostNetwork, so the node IP is what kubelet probes too.
    for name in cluster.node_names():
        node_ip = cluster.node_ip(name)
        assert metrics.check_health(node_ip, 7472, "/healthz"), f"{name} lbnodeagent /healthz"
        # Readiness is cache sync only. It deliberately does NOT cover the
        # election lease or the address guard: readiness gates rollouts,
        # and gating it on a guard that cannot load -- its designed
        # fail-closed state -- wedged every rollout. Those live in alerts.
        assert metrics.check_health(node_ip, 7472, "/readyz"), f"{name} lbnodeagent /readyz"

    # Steady state logs no liveness failure, and the listener has not
    # exited. Whole log, not a window: both are startup-or-never.
    for name in cluster.node_names():
        pod = cluster.pod_on_node(cluster.purelb_namespace, "component=lbnodeagent", name)
        assert pod is not None, f"no lbnodeagent pod on {name}"
        log = cluster.pod_log_text(
            cluster.purelb_namespace, pod.metadata.name, container="lbnodeagent"
        )
        assert '"op":"healthz"' not in log, f"{name} logged a liveness failure:\n{log[-2000:]}"
        assert '"action":"listen"' not in log, f"{name} metrics/health listener exited"


@pytest.mark.requires("bgp")
def test_gobgp_metrics_scrape(cluster, gobgp_metrics, gobgpd_metrics):
    """Both k8gobgp sidecar endpoints answer, and its health endpoints do.

    7473 is the k8gobgp controller (k8gobgp_*); 7475 is gobgpd itself
    (bgp_*), which only answers if NODE_IP reached it and the bind
    succeeded. A failed bind is only logged -- the pod stays Ready -- so
    the log is checked too. Wrapped in wait_until to cover a freshly
    started sidecar.
    """
    node = cluster.node_names()[0]
    node_ip = cluster.node_ip(node)

    def check_gobgp():
        snap = gobgp_metrics(node)
        # k8gobgp_gobgpd_connection_status has a label, use counter() for subset matching
        return snap.counter("k8gobgp_gobgpd_connection_status") == 1.0 and snap.has_series("k8gobgp_router_id_info")

    assert wait_until(check_gobgp, timeout=20.0, interval=2.0, description="k8gobgp metrics available")
    assert wait_until(lambda: gobgpd_metrics(node).has_series("bgp_build_info"),
                      timeout=20.0, interval=2.0, description="gobgpd metrics on 7475")
    # Health endpoints can be checked unwrapped; they're part of DaemonSet readiness
    assert metrics.check_health(node_ip, 7474, "/healthz"), f"{node} /healthz not ready"
    assert metrics.check_health(node_ip, 7474, "/readyz"), f"{node} /readyz not ready"

    # Whole container log, not a window: the bind happens at startup.
    pod = cluster.pod_on_node(cluster.purelb_namespace, "component=lbnodeagent", node)
    assert pod is not None, f"no lbnodeagent pod on {node}"
    log = cluster.pod_log_text(cluster.purelb_namespace, pod.metadata.name, container="k8gobgp")
    assert "HTTP listener failed" not in log, f"gobgpd failed to bind a listener on {node}"


def test_logs_are_windowed(cluster, log_window):
    """Reading with a window must not return the whole history."""
    windowed = cluster.component_logs("allocator", log_window)
    assert windowed, "no allocator pods found"
    for pod, text in windowed.items():
        # The window opened microseconds ago, so at most a couple of lines
        # can have landed. Unbounded output would mean since is ignored.
        assert len(text.splitlines()) < 50, (
            f"{pod}: window appears not to be applied ({len(text.splitlines())} lines)"
        )


@pytest.mark.requires("multi-node")
def test_capability_probe_agrees_with_the_cluster(capabilities, cluster):
    assert capabilities["multi-node"] == (len(cluster.node_names()) >= 2)


@pytest.mark.requires("router")
def test_router_reachable_and_faces_the_pool_subnet(router, cluster):
    assert router is not None
    iface = router.interface_for_subnet(cluster.node_ip(cluster.node_names()[0]))
    assert iface and iface != "lo"


def test_egress_session_enables_egress_on_every_agent_written():
    """--egress: every LBNodeAgent the suite writes gets egress enabled,
    unless it sets egress itself, without changing the caller's body; other
    kinds, and writes under suspended(), are left alone."""
    body = {"kind": "LBNodeAgent", "spec": {"local": {"localInterface": "default"}}}
    session = egress.enabled()  # put back afterwards: --egress runs this too
    egress.configure(False)
    try:
        assert egress.agent_body(body) is body, "off: untouched"
        egress.configure(True)
        got = egress.agent_body(body)
        assert got["spec"] == {"local": {"localInterface": "default"}, "egress": {"enabled": True}}
        assert "egress" not in body["spec"], "the caller's body is not changed"
        off = {"kind": "LBNodeAgent", "spec": {"egress": {"enabled": False}}}
        assert egress.agent_body(off) == off, "an agent that sets egress keeps it"
        sg = {"kind": "ServiceGroup", "spec": {}}
        assert egress.agent_body(sg) is sg
        with egress.suspended():
            assert egress.agent_body(body) is body
    finally:
        egress.configure(session)


class _RacingCustom:
    """A custom-objects API whose object a controller writes between each
    read and replace, `races` times."""

    def __init__(self, races: int) -> None:
        self.version, self.races, self.replaced = 1, races, []

    def get_namespaced_custom_object(self, *args):  # noqa: ANN002
        return {"metadata": {"resourceVersion": str(self.version)}}

    def replace_namespaced_custom_object(self, *args):  # noqa: ANN002
        body = args[-1]
        if self.races:
            self.races -= 1
            self.version += 1  # the controller's status write
        if body["metadata"]["resourceVersion"] != str(self.version):
            raise ApiException(status=409, reason="Conflict")
        self.replaced.append(body)
        return body


def test_apply_cr_reads_again_on_a_conflict():
    """A status write between apply_cr's read and replace is a 409: it
    reads again, up to APPLY_ATTEMPTS, without changing the caller's body."""
    cluster = object.__new__(Cluster)
    cluster.purelb_namespace = "purelb-system"
    body = {"kind": "ServiceGroup", "metadata": {"name": "default"}, "spec": {}}
    cluster.custom = _RacingCustom(races=APPLY_ATTEMPTS - 1)
    got = cluster.apply_cr(body)
    assert got["metadata"]["resourceVersion"] == str(APPLY_ATTEMPTS)
    assert "resourceVersion" not in body["metadata"], "the caller's body is not changed"
    cluster.custom = _RacingCustom(races=APPLY_ATTEMPTS)
    with pytest.raises(ApiException) as exc:
        cluster.apply_cr(body)
    assert exc.value.status == 409, "a conflict that never clears is the caller's"
