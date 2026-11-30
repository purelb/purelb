"""Every PureLB container's log for a whole test run, kept beside the report.

A failed test saves the logs from its own start on, but what led to the
failure often happened during an earlier test that passed, in an agent pod a
later test replaced. RunLogs follows each container of the PureLB namespace
from the run's start, and each new one (a replaced pod, a restarted
container) as it appears, into `<dir>/<pod>.<container>[.<restart>].log`.
"""

from __future__ import annotations

import os
import threading
import time
from typing import Set, Tuple

from kubernetes import client

from purelb_e2e.cluster import Cluster

POLL = 5.0  # seconds between looks for new containers


class RunLogs:
    def __init__(self, cluster: Cluster, out: str) -> None:
        self.ns = cluster.purelb_namespace
        # A client of its own: each follow holds a connection for the run.
        self.core = client.CoreV1Api(client.ApiClient(cluster.core.api_client.configuration))
        self.out = out
        self.start = time.time()
        self.following: Set[Tuple[str, str, int]] = set()
        os.makedirs(out, exist_ok=True)
        threading.Thread(target=self._poll, daemon=True, name="run-logs").start()

    def _poll(self) -> None:
        while True:
            try:
                for pod in self.core.list_namespaced_pod(self.ns).items:
                    for st in pod.status.container_statuses or []:
                        if not (st.state.running or st.state.terminated):
                            continue
                        key = (pod.metadata.uid, st.name, st.restart_count)
                        if key in self.following:
                            continue
                        self.following.add(key)
                        name = f"{pod.metadata.name}.{st.name}" + (f".{st.restart_count}" if st.restart_count else "")
                        threading.Thread(target=self._follow, args=(key, pod.metadata.name, st.name, name),
                                         daemon=True).start()
            except Exception:  # noqa: BLE001 - an API hiccup must not end the run's logs
                pass
            time.sleep(POLL)

    def _follow(self, key: Tuple[str, str, int], pod: str, container: str, name: str) -> None:
        last = self.start - 5  # a broken stream resumes from its last data, with a little overlap
        with open(os.path.join(self.out, name + ".log"), "ab") as f:
            while True:
                try:
                    resp = self.core.read_namespaced_pod_log(
                        pod, self.ns, container=container, follow=True, timestamps=True,
                        since_seconds=max(1, int(time.time() - last) + 2), _preload_content=False)
                    for chunk in resp.stream(4096):
                        f.write(chunk)
                        f.flush()
                        last = time.time()
                    return  # the container ended
                except Exception as e:  # noqa: BLE001
                    f.write(f"(log stream broke: {e}; resuming)\n".encode())
                    f.flush()
                    try:
                        self.core.read_namespaced_pod(pod, self.ns)
                    except Exception:  # noqa: BLE001 - the pod is gone: nothing left to read
                        return
                    time.sleep(POLL)
