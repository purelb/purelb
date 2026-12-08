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

"""SSH to cluster nodes and to the upstream router.

This is the ~6% of the bash suite that Python does not improve on: we are
still shelling out to ssh. It is kept small and in one place so the rest
of the harness never constructs a command line.
"""

from __future__ import annotations

import contextlib
import re
import json
import ipaddress
import shlex
import subprocess
import time
from dataclasses import dataclass
from typing import Dict, Iterator, List, Optional, Tuple

from purelb_e2e import backend

SSH_OPTS = [
    "-o", "BatchMode=yes",
    "-o", "ConnectTimeout=10",
    "-o", "StrictHostKeyChecking=accept-new",
]


class SSHError(AssertionError):
    pass


def ssh(host: str, command: str, timeout: float = 60.0, check: bool = True) -> str:
    proc = subprocess.run(  # noqa: S603
        ["ssh", *SSH_OPTS, host, command],
        capture_output=True, text=True, timeout=timeout,
    )
    if check and proc.returncode != 0:
        raise SSHError(
            f"ssh {host} {command!r} exited {proc.returncode}: {proc.stderr.strip()}"
        )
    return proc.stdout


def addresses_on(host: str) -> List[str]:
    """Every address configured on the host, as 'addr/prefix' strings."""
    out = ssh(host, "ip -br addr show")
    found: List[str] = []
    for line in out.splitlines():
        found.extend(tok for tok in line.split() if "/" in tok)
    return found


def has_address(host: str, address: str) -> bool:
    """Whether `address` is configured on `host`, prefix-length agnostic."""
    want = ipaddress.ip_address(address)
    for tok in addresses_on(host):
        try:
            if ipaddress.ip_interface(tok).ip == want:
                return True
        except ValueError:
            continue
    return False


def default_route_interfaces(host: str) -> Dict[str, object]:
    """Which interface owns the default route, per family, and is it certain.

    Returns {"v4": iface|None, "v6": iface|None, "v4_tied": bool,
    "v6_tied": bool}. `tied` means two interfaces share the lowest metric,
    so which one wins is decided per boot rather than by configuration.

    This is the shape of a real outage rather than a theoretical one. A
    dual-homed node took DHCP defaults on both NICs at equal v4 metric
    while IPv6 preferred the other NIC; flannel requires both families on
    one interface, refused to start, and every pod-network pod on that
    node was stuck. lbnodeagent kept reporting healthy throughout because
    it is hostNetwork and needs no CNI, so nothing in the suite noticed --
    the tests merely took ninety minutes to fail with unrelated messages.
    """
    out: Dict[str, object] = {"v4": None, "v6": None, "v4_tied": False, "v6_tied": False}
    for fam, flag in (("v4", "-4"), ("v6", "-6")):
        try:
            text = ssh(host, f"ip {flag} route show default", timeout=20, check=False)
        except Exception:  # noqa: BLE001 - unreachable node is the caller's problem
            continue
        best: Dict[str, int] = {}
        for line in text.splitlines():
            dev = re.search(r"\bdev\s+(\S+)", line)
            if not dev:
                continue
            met = re.search(r"\bmetric\s+(\d+)", line)
            metric = int(met.group(1)) if met else 0
            iface = dev.group(1)
            if iface not in best or metric < best[iface]:
                best[iface] = metric
        if not best:
            continue
        low = min(best.values())
        winners = sorted(i for i, m in best.items() if m == low)
        out[fam] = winners[0]
        out[f"{fam}_tied"] = len(winners) > 1
    return out


def nftables_has_service(host: str, address: str, port: int = 80) -> bool:
    """Whether kube-proxy has programmed `address:port` on `host`.

    The other half of "the VIP works": PureLB puts the address on an
    interface, and kube-proxy has to program the rules that actually
    forward it. A VIP on a NIC with no rule behind it answers nothing,
    and every other assertion in the suite would still pass.

    Reads the kube-proxy service-ips map, which in nftables mode holds
    ClusterIP, ExternalIP and LoadBalancer addresses as

        192.0.2.200 . tcp . 80 : goto external-DS7QVQMK-test/svc/tcp/

    The v4 and v6 tables are separate (`ip` and `ip6`), so the family is
    chosen from the address. Requires nftables mode -- the caller should
    treat "map missing" as "cannot tell" rather than "not programmed",
    which is why a missing table yields False here and the callers gate
    on the probe succeeding at all.
    """
    table = "ip6" if ipaddress.ip_address(address).version == 6 else "ip"
    out = ssh(
        host,
        f"sudo nft list map {table} kube-proxy service-ips 2>/dev/null || true",
        timeout=30,
        check=False,
    )
    return f"{address} . tcp . {port}" in out


def kube_proxy_uses_nftables(host: str) -> bool:
    """Whether the kube-proxy nftables tables exist at all on `host`."""
    out = ssh(host, "sudo nft list tables 2>/dev/null || true", timeout=30, check=False)
    return "kube-proxy" in out


def interface_for_address(host: str, address: str) -> Optional[str]:
    want = ipaddress.ip_address(address)
    for line in ssh(host, "ip -br addr show").splitlines():
        parts = line.split()
        if not parts:
            continue
        for tok in parts[2:]:
            try:
                if ipaddress.ip_interface(tok).ip == want:
                    return parts[0].split("@")[0]
            except ValueError:
                continue
    return None


def mac_for_address(host: str, address: str) -> Optional[str]:
    """The MAC of the interface holding `address`.

    Gratuitous announcements carry the announcing node's MAC -- that is
    their entire payload, the "this address now lives behind me" claim.
    Checking it is what distinguishes a real announcement from the frame
    count merely being non-zero because some other node on the segment
    was talking about the same address.
    """
    iface = interface_for_address(host, address)
    if iface is None:
        return None
    for line in ssh(host, "ip -br link show").splitlines():
        parts = line.split()
        if parts and parts[0].split("@")[0] == iface and len(parts) >= 3:
            return parts[2].lower()
    return None


@dataclass(frozen=True)
class AddressDetail:
    """One configured address as `ip -o addr show` describes it.

    The flags and lifetimes are the whole point of the address-lifetime
    tests: PureLB gives a local VIP a FINITE lifetime so that an orphaned
    address expires by itself if the agent dies without withdrawing it,
    and `noprefixroute` so the kernel does not install a subnet route that
    would blackhole the rest of the subnet.
    """

    interface: str
    cidr: str
    flags: Tuple[str, ...]
    valid_lft: Optional[int]      # seconds; None means "forever"
    preferred_lft: Optional[int]

    @property
    def permanent(self) -> bool:
        return self.valid_lft is None

    def has_flag(self, flag: str) -> bool:
        return flag in self.flags


def address_detail(host: str, address: str) -> Optional[AddressDetail]:
    """Find `address` on `host` and describe it.

    Parses `ip -o addr show`, whose one-line-per-address form keeps the
    lifetimes on the same line as the address -- the multi-line form makes
    them a separate record that shell parsers routinely mis-associate with
    a neighbouring address.
    """
    want = ipaddress.ip_address(address)
    out = ssh(host, "ip -o addr show")
    for line in out.splitlines():
        parts = line.split()
        if len(parts) < 4:
            continue
        iface = parts[1].split("@")[0]
        try:
            cidr = ipaddress.ip_interface(parts[3])
        except ValueError:
            continue
        if cidr.ip != want:
            continue

        rest = parts[4:]
        flags: List[str] = []
        valid = preferred = None
        i = 0
        while i < len(rest):
            token = rest[i]
            # Key/value attributes, whose VALUE must not be mistaken for a
            # flag. Real output carries "metric 100 brd 192.0.2.255",
            # and treating those values as flags makes has_flag("100")
            # true and the flag set meaningless.
            if token in _ADDR_ATTRS:
                if token == "valid_lft":
                    valid = _lifetime(rest[i + 1]) if i + 1 < len(rest) else None
                elif token == "preferred_lft":
                    preferred = _lifetime(rest[i + 1]) if i + 1 < len(rest) else None
                i += 2
                continue
            # ip(8) repeats the interface name at the end of the line,
            # sometimes with the line-continuation backslash attached.
            if token.rstrip("\\") in (iface, ""):
                i += 1
                continue
            flags.append(token)
            i += 1
        return AddressDetail(
            interface=iface, cidr=parts[3], flags=tuple(flags),
            valid_lft=valid, preferred_lft=preferred,
        )
    return None


# Attributes that take a value. Their value is not a flag.
_ADDR_ATTRS = frozenset({
    "valid_lft", "preferred_lft", "metric", "brd", "broadcast",
    "scope", "proto", "label", "peer", "link-netnsid",
})


def _lifetime(token: str) -> Optional[int]:
    """"60sec" -> 60; "forever" -> None."""
    if token == "forever":
        return None
    return int(token.removesuffix("sec"))


def curl_via_node(node_ips: Dict[str, str], address: str, path: str = "/",
                  timeout: float = 30.0,
                  headers: Optional[Dict[str, str]] = None) -> str:
    """HTTP GET a VIP from a cluster node, returning the body.

    From a node rather than from the workstation. The bash suite curled
    from the workstation, which silently exercises nothing when the
    workstation has no route to the VIP subnet -- and then reports the
    empty result as a connectivity failure, or worse, skips the check.

    IPv6 literals are bracketed, which the bash suite's IPv4-shaped URL
    construction did not do.
    """
    host = ipaddress.ip_address(address)
    url = f"http://[{address}]{path}" if host.version == 6 else f"http://{address}{path}"
    node = sorted(node_ips)[0]
    hdr = "".join(f" -H {shlex.quote(f'{k}: {v}')}" for k, v in (headers or {}).items())
    return ssh(node_ips[node], f"curl -s --max-time 5{hdr} {url}", timeout=timeout)


def echo_json(node_ips: Dict[str, str], address: str, path: str = "/",
              timeout: float = 30.0) -> dict:
    """GET a VIP from a node and parse the echo backend's JSON.

    The backend answers text by default -- that form is annotated and is
    what you want when curling by hand -- so the harness asks for JSON
    explicitly. Parsing prose in an assertion is how a test ends up
    matching on a substring and passing against the wrong thing.

    Raises rather than returning a sentinel when the body is not the
    backend's: "the VIP served something" and "the VIP served OUR pod"
    are different claims, and a test asserting the second must not be
    satisfiable by the first.
    """
    body = curl_via_node(node_ips, address, path=path, timeout=timeout,
                         headers={"Accept": "application/json"})
    try:
        parsed = json.loads(body)
    except json.JSONDecodeError as exc:
        raise AssertionError(
            f"{address} did not return the echo backend's JSON. Got "
            f"{body[:200]!r}. Something answered, but not our pod."
        ) from exc
    if "pod" not in parsed:
        raise AssertionError(f"{address} returned JSON without a pod field: {parsed}")
    _assert_current_code(parsed, address)
    return parsed


def _assert_current_code(parsed: dict, address: str) -> None:
    """Refuse a response from a backend running code that is not in the tree.

    The server is mounted from a ConfigMap, so there is no image tag to
    pin it and a running interpreter never re-reads its source. The pod
    template carries a checksum, but that only proves the TEMPLATE
    changed. Edit server.py, run pytest without re-running
    reset-test-cluster.sh, and the pods serve the old code while the
    tree, the mount and the annotation all agree -- so the suite reports
    on a server that is not the one under review.

    Checked on every response rather than once at session start, because
    the backend can be rolled mid-run and the cost is a dict lookup.
    """
    expected = backend.server_checksum()
    actual = parsed.get("server_checksum")
    if actual == expected:
        return
    raise AssertionError(
        f"{address} was served by a backend running server.py "
        f"{actual or '<older than this check>'}, but the tree has {expected}. "
        f"The pod did not pick up the current code -- re-run "
        f"scripts/reset-test-cluster.sh. Any result from this run is about "
        f"code that is not in the tree."
    )


def announcing_node(node_ips: Dict[str, str], address: str) -> Optional[Tuple[str, str]]:
    """The (node, interface) announcing `address`, or None.

    Asks every node rather than trusting the announcing annotation, which
    is what makes this an independent check: the annotation is PureLB
    reporting on itself, the interface is the thing that actually carries
    traffic. A node we cannot reach is skipped rather than fatal, so a
    single unreachable node degrades the search instead of failing it --
    but see the caller, which must not read None as "correctly withdrawn"
    when a node was skipped.
    """
    for name, ip in node_ips.items():
        try:
            iface = interface_for_address(ip, address)
        except (SSHError, subprocess.SubprocessError, OSError):
            continue
        if iface:
            return name, iface
    return None


def nodes_with_address(node_ips: Dict[str, str], address: str) -> List[str]:
    """Every node carrying `address`. Unreachable nodes RAISE.

    Withdrawal assertions need this rather than announcing_node: proving
    an address is gone by asking nodes that did not answer proves nothing,
    so an unreachable node has to be an error, not an empty result.
    """
    found: List[str] = []
    for name, ip in sorted(node_ips.items()):
        if has_address(ip, address):
            found.append(name)
    return found


@dataclass
class Router:
    """The upstream router, for on-the-wire verification.

    A metric proves PureLB called its send path; a capture here proves the
    frame actually reached the gateway, which is what GARP exists to do.
    """

    host: str

    def available(self) -> bool:
        try:
            ssh(self.host, "command -v tcpdump", timeout=15)
            return True
        except (SSHError, subprocess.SubprocessError, OSError):
            return False

    # ------------------------------------------------------------ FRR

    def vtysh(self, command: str) -> str:
        """Run a vtysh command, preferring sudo only if needed."""
        try:
            return ssh(self.host, f"vtysh -c {shlex.quote(command)}", timeout=30)
        except SSHError:
            return ssh(self.host, f"sudo vtysh -c {shlex.quote(command)}", timeout=30)

    def vtysh_json(self, command: str) -> dict:
        """Run a vtysh command with `json` appended and parse the result.

        FRR speaks JSON for every show command that matters here, which
        replaces the bash suite's `grep -oP '\\*\\s+\\K[0-9.]+'`
        next-hop scraping. That regex depends on vtysh's column layout
        and on which next-hop FRR marks with an asterisk; both are
        presentation details that change between FRR releases and would
        silently start matching nothing.
        """
        raw = self.vtysh(f"{command} json").strip()
        if not raw:
            return {}
        try:
            return json.loads(raw)
        except json.JSONDecodeError as exc:
            raise AssertionError(
                f"vtysh {command!r} did not return JSON: {raw[:200]!r}"
            ) from exc

    def route(self, prefix: str) -> Optional[dict]:
        """The RIB entry for `prefix`, or None if the router has no route.

        `prefix` must carry its length ("10.255.0.100/32"). FRR keys the
        response by prefix, and asking for a bare address returns the
        covering route -- which would make a /24 aggregate look like a
        successfully advertised host route.
        """
        family = "ipv6" if ":" in prefix else "ip"
        got = self.vtysh_json(f"show {family} route {prefix}")
        if not got:
            return None
        entries = got.get(prefix) or next(iter(got.values()), None)
        if not entries:
            return None
        return entries[0] if isinstance(entries, list) else entries

    def nexthops(self, prefix: str) -> List[str]:
        """Active next-hop addresses for `prefix`.

        Only next-hops FRR reports as fib/active count: a route can list
        next-hops it has not installed, and those forward nothing.
        """
        entry = self.route(prefix)
        if not entry:
            return []
        out: List[str] = []
        for hop in entry.get("nexthops", []):
            if hop.get("active") or hop.get("fib"):
                address = hop.get("ip") or hop.get("ipv6")
                if address:
                    out.append(address)
        return sorted(set(out))

    def bgp_peers(self) -> Dict[str, dict]:
        """Established BGP peers, keyed by peer address."""
        out: Dict[str, dict] = {}
        for family in ("ipv4Unicast", "ipv6Unicast"):
            summary = self.vtysh_json("show bgp summary").get(family, {})
            for addr, peer in (summary.get("peers") or {}).items():
                if peer.get("state") == "Established" or peer.get("peerState") == "Established":
                    out[addr] = peer
        return out

    def hold_time(self, peer: str) -> float:
        """The BGP hold time, in seconds, negotiated with `peer`."""
        n = self.vtysh_json(f"show bgp neighbors {peer}").get(peer) or {}
        return n.get("bgpTimerHoldTimeMsecs", 0) / 1000

    def interface_for_subnet(self, address: str) -> str:
        """Which router interface faces the subnet containing `address`."""
        want = ipaddress.ip_address(address)
        for line in ssh(self.host, "ip -br addr show").splitlines():
            parts = line.split()
            if not parts or parts[0] == "lo":
                continue
            for tok in parts[2:]:
                try:
                    iface = ipaddress.ip_interface(tok)
                except ValueError:
                    continue
                if iface.version == want.version and want in iface.network:
                    return parts[0].split("@")[0]
        raise AssertionError(f"no router interface faces {address}")

    @contextlib.contextmanager
    def capture(self, iface: str, bpf: str, settle: float = 1.0,
                seconds: int = 120) -> Iterator["Capture"]:
        """Run tcpdump for the duration of the block.

        Waits `settle` seconds after starting so the trigger inside the
        block cannot race the sniffer coming up -- the single most likely
        way for a wire assertion to be flaky.

        `seconds` caps how long tcpdump lives, so a crashed test cannot
        leave a sniffer running on the router. It MUST exceed everything
        the block waits for: a block that waits 180s for a failover under
        a 120s capture stops recording partway through and reports an
        empty capture, which reads as "the product announced nothing"
        rather than "the sniffer had already exited".
        """
        path = f"/tmp/purelb-capture-{int(time.time() * 1000)}.txt"
        # -e prints the ethernet header. Gratuitous announcements are only
        # meaningful with their source MAC: it is what proves the frame came
        # from the node that won the election rather than from the previous
        # holder still shouting about an address it has given up.
        #
        # The PID goes to a file so teardown can kill exactly this tcpdump.
        # `pkill -f <pattern>` cannot be used: the ssh command line carrying
        # the pattern matches the pattern, so pkill kills its own shell.
        cmd = (
            f"sudo sh -c {shlex.quote(f'nohup timeout {seconds} tcpdump -l -n -e -i {shlex.quote(iface)} {shlex.quote(bpf)} > {path} 2>/dev/null & echo $! > {path}.pid')}"
        )
        ssh(self.host, cmd)
        time.sleep(settle)
        cap = Capture(router=self, path=path)
        try:
            yield cap
        finally:
            # timeout(1) forwards the signal to tcpdump, and tcpdump flushes
            # on exit -- so read the file only after it has gone.
            ssh(self.host,
                f"sudo sh -c 'kill $(cat {path}.pid) 2>/dev/null; sleep 1' || true",
                check=False)
            cap.text = ssh(self.host, f"cat {path} 2>/dev/null || true", check=False)
            ssh(self.host, f"sudo rm -f {path} {path}.pid", check=False)


    # ------------------------------------------------------------ probes
    #
    # Address guard assertions must come from off the cluster: a node
    # reaching a VIP takes a local path that never crosses the uplink the
    # guard sits on.

    def tcp_open(self, address: str, port: int, timeout: int = 3) -> bool:
        """Whether a TCP connection to address:port completes from the router.

        A port the guard drops times out and a closed one is refused; both
        are False. Tell them apart with the guard's drop counters.
        """
        out = ssh(self.host,
                  f"nc -z -w {timeout} {shlex.quote(address)} {int(port)} >/dev/null 2>&1 "
                  f"&& echo OPEN || echo closed", check=False)
        return out.strip() == "OPEN"

    def http_status(self, address: str, path: str = "/", timeout: int = 10,
                    netns: Optional[str] = None, port: int = 80,
                    source: Optional[str] = None) -> Tuple[int, int]:
        """(HTTP status, bytes received) for a GET from the router, or from
        a network namespace on it, from source if given. Status 0 means no
        response."""
        host = f"[{address}]:{int(port)}" if ":" in address else f"{address}:{int(port)}"
        prefix = f"sudo ip netns exec {shlex.quote(netns)} " if netns else ""
        bind = f"--interface {shlex.quote(source)} " if source else ""
        out = ssh(self.host,
                  f"{prefix}curl -s -o /dev/null -m {int(timeout)} {bind}"
                  f"-w '%{{http_code}} %{{size_download}}' http://{host}{path} || true",
                  timeout=timeout + 30, check=False).split()
        try:
            return int(out[0]), int(out[1])
        except (IndexError, ValueError):
            return 0, 0

    def ping(self, address: str) -> bool:
        flag = "-6" if ":" in address else "-4"
        out = ssh(self.host, f"ping {flag} -c 1 -W 2 {shlex.quote(address)} >/dev/null 2>&1 "
                             f"&& echo ok || echo fail", check=False)
        return out.strip() == "ok"

    def send_icmp(self, address: str, icmp_type: int, count: int = 1, payload: int = 16,
                  quote_src: Optional[str] = None) -> None:
        """Send `count` raw ICMP (IPv4) or ICMPv6 messages of `icmp_type`,
        code 0, with `payload` bytes after the header, to address. For types
        `ping` cannot send. For an error type, `quote_src` makes the payload
        start with the packet the error is about, as a router's would: an IP
        header from quote_src (to this router) and 8 bytes of UDP."""
        script = f"""
import socket, struct
v6 = {":" in address!r}
quote_src = {quote_src!r}
def csum(b):
    b += b"\\0" * (len(b) % 2)
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b)); s = (s >> 16) + (s & 0xffff); s += s >> 16
    return ~s & 0xffff
body = bytes({int(payload)})
if quote_src:
    udp = struct.pack("!HHHH", 80, 40000, 8, 0)
    if v6:
        q = struct.pack("!IHBB16s16s", 0x60000000, 8, 17, 64, socket.inet_pton(socket.AF_INET6, quote_src),
                        socket.inet_pton(socket.AF_INET6, "2001:db8::1")) + udp
    else:
        q = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 28, 0, 0, 64, 17, 0, socket.inet_aton(quote_src),
                        socket.inet_aton("192.0.2.1")) + udp
    body = (q + body)[:max(len(body), len(q))]
m = struct.pack("!BBHI", {int(icmp_type)}, 0, 0, 0) + body
if v6:
    s = socket.socket(socket.AF_INET6, socket.SOCK_RAW, socket.IPPROTO_ICMPV6)
else:
    m = m[:2] + struct.pack("!H", csum(m)) + m[4:]
    s = socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_ICMP)
for _ in range({int(count)}):
    s.sendto(m, ({address!r}, 0))
"""
        ssh(self.host, f"sudo python3 -c {shlex.quote(script)}")

    def send_udp(self, address: str, port: int, count: int = 1) -> None:
        """Send `count` small UDP datagrams to address:port, each from a
        different source port (so ECMP spreads them across nodes)."""
        script = f"""
import socket
fam = socket.AF_INET6 if {":" in address!r} else socket.AF_INET
for i in range({int(count)}):
    s = socket.socket(fam, socket.SOCK_DGRAM)
    s.sendto(b"purelb-e2e", ({address!r}, {int(port)}))
    s.close()
"""
        ssh(self.host, f"python3 -c {shlex.quote(script)}")

    def send_malformed(self, iface: str, dst_mac: str, address: str, count: int = 5) -> int:
        """Send `count` of each malformed-frame variant for `address`'s
        family to `dst_mac` out `iface`, as raw L2 frames. Returns how many
        were sent in all.

        The guard's malformed verdict -- a bad IP version or ihl, an IPv6
        extension-header chain that runs past the frame -- is the one path
        no port or ICMP probe reaches: those carry a valid header by
        construction. The kernel will not source an IP packet with a bad
        version, and a router will not forward one, so the frame is built
        whole, Ethernet header included, and put on the wire with AF_PACKET
        addressed to the announcing node's uplink MAC -- the only way the
        malformation arrives at the guard's ingress intact. AF_PACKET is
        why this, unlike send_icmp/send_udp, cannot let the kernel build the
        header.

        v4: version=5, then ihl=4 (<5). v6: version=5, then a hop-by-hop
        header whose length points past the frame end.
        """
        v6 = ipaddress.ip_address(address).version == 6
        script = f"""
import socket, struct, fcntl
iface = {iface!r}
dst = bytes(int(b, 16) for b in {dst_mac!r}.split(":"))
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
s.bind((iface, 0))
src = fcntl.ioctl(s.fileno(), 0x8927, struct.pack("256s", iface.encode()[:15]))[18:24]
def eth(etype): return dst + src + struct.pack("!H", etype)
frames = []
"""
        if v6:
            script += f"""
vip = socket.inet_pton(socket.AF_INET6, {address!r})
def ip6(first, nexthdr, payload=b""):
    h = struct.pack("!BBHHBB", first, 0, 0, len(payload), nexthdr, 64)
    return h + socket.inet_pton(socket.AF_INET6, "::") + vip + payload
frames.append(eth(0x86DD) + ip6(0x50, 59))                             # version 5
frames.append(eth(0x86DD) + ip6(0x60, 0, struct.pack("!BB", 0, 0xff)))  # hop-by-hop len past end
"""
        else:
            script += f"""
vip = socket.inet_aton({address!r})
def ip4(first):
    return struct.pack("!BBHHHBBH4s4s", first, 0, 20, 0x1234, 0, 64, 6, 0,
                       socket.inet_aton("0.0.0.0"), vip)
frames.append(eth(0x0800) + ip4(0x55))  # version 5
frames.append(eth(0x0800) + ip4(0x44))  # ihl 4 (<5)
"""
        script += f"""
for f in frames:
    for _ in range({int(count)}):
        s.send(f)
s.close()
print(len(frames) * {int(count)})
"""
        out = ssh(self.host, f"sudo python3 -c {shlex.quote(script)}")
        return int(out.strip())

    @contextlib.contextmanager
    def pmtu_client(self, mtu: int = 1280) -> Iterator[str]:
        """A client network namespace on the router, reached through a route
        locked to `mtu`, so a VIP's full-size replies make the router send
        it "fragmentation needed" / "packet too big".

        The client's own MTU stays 1500, so it advertises a 1460 MSS and the
        server really does send packets too big for the path. The nodes'
        default route is the router, so replies reach the namespace without
        NAT. Torn down before and after, so a crashed run leaves nothing.
        """
        ns, veth = "purelb-pmtu", "purelb-pmtu0"
        v4net, v6net = "10.199.9", "fd99:9:"

        def teardown() -> None:
            ssh(self.host, f"sudo ip netns del {ns} 2>/dev/null; sudo ip link del {veth} 2>/dev/null; true",
                check=False)

        teardown()
        ssh(self.host, " && ".join([
            f"sudo ip netns add {ns}",
            f"sudo ip link add {veth} type veth peer name eth0 netns {ns}",
            f"sudo ip link set {veth} up",
            f"sudo ip -n {ns} link set lo up",
            f"sudo ip -n {ns} link set eth0 up",
            f"sudo ip addr add {v4net}.1/24 dev {veth}",
            f"sudo ip -6 addr add {v6net}:1/64 dev {veth} nodad",
            f"sudo ip -n {ns} addr add {v4net}.2/24 dev eth0",
            f"sudo ip -n {ns} -6 addr add {v6net}:2/64 dev eth0 nodad",
            f"sudo ip -n {ns} route add default via {v4net}.1",
            f"sudo ip -n {ns} -6 route add default via {v6net}:1",
            f"sudo ip route replace {v4net}.0/24 dev {veth} mtu lock {int(mtu)}",
            # IPv6 needs the kernel's own (metric 256) connected route
            # replaced; a second route at another metric is never used.
            f"sudo ip -6 route replace {v6net}:/64 dev {veth} metric 256 mtu lock {int(mtu)}",
        ]))
        try:
            yield ns
        finally:
            teardown()

@dataclass
class Capture:
    router: Router
    path: str
    text: str = ""

    @property
    def lines(self) -> List[str]:
        return [ln for ln in self.text.splitlines() if ln.strip()]

    def count(self) -> int:
        return len(self.lines)

    def so_far(self) -> List[str]:
        """The lines tcpdump has written while the capture still runs (-l)."""
        text = ssh(self.router.host, f"cat {self.path} 2>/dev/null || true", check=False)
        return [ln for ln in text.splitlines() if ln.strip()]
