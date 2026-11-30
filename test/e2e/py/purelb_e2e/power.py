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

"""Power for the cluster's nodes, so a test can crash a node and bring it back.

A crash is the node powering itself off at once (sysrq `o`: no service
stops, nothing is withdrawn, no Lease is deleted); bringing it back needs
whatever runs the node: a hypervisor, a BMC, a power switch.
`--power-command` names a command for it, run with two arguments:

    <command> status <node>   prints "running" or "stopped"
    <command> start <node>    powers the node on

where <node> is the Kubernetes node name. Without it the `power`
capability is absent.
"""

from __future__ import annotations

import shlex
import subprocess
from typing import Iterable, List, Optional

_CMD: List[str] = []


def configure(command: Optional[str]) -> None:
    _CMD[:] = shlex.split(command) if command else []


def _run(verb: str, node: str) -> str:
    proc = subprocess.run([*_CMD, verb, node], capture_output=True, text=True, timeout=120)  # noqa: S603
    if proc.returncode != 0:
        raise AssertionError(f"power {verb} {node} exited {proc.returncode}: {proc.stderr.strip()}")
    return proc.stdout.strip()


def available(nodes: Iterable[str]) -> bool:
    """A command is configured and reports every node's power state."""
    if not _CMD:
        return False
    try:
        return all(status(n) in ("running", "stopped") for n in nodes)
    except Exception:  # noqa: BLE001 - a command that fails means no power control
        return False


def status(node: str) -> str:
    """The node's power state: "running" or "stopped"."""
    return _run("status", node)


def start(node: str) -> None:
    _run("start", node)
