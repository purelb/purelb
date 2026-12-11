# Combined LoadBalancer + Egress test server.
#
# Reached through its own LoadBalancer VIP; makes outbound HTTP requests and
# pings on request. With an Egress whose serviceRef names this pod's Service,
# that outbound traffic leaves from the Service's VIP. Binds [::]:8080
# dual-stack. Requires no build -- it runs on a stock python image and is fed
# in via a ConfigMap (see README.md).
#
#   /                 who served the request (pod, node, inbound peer)
#   /fetch?url=...    GET a URL from this pod   [&family=4|6]
#   /ping?host=...    ping from this pod        [&family=4|6] [&count=1..10]
#   /iperf?host=...   iperf3 client from this pod, where the image has iperf3
#                     [&family=4|6] [&port=5201] [&time=1..3600] [&parallel=1..16]
#                     [&reverse=1] [&udp=1] [&bitrate=100M]
#                     [&all=1: every pod behind $IPERF_PEERS at once, pod i on port+i]
#   /healthz          readiness probe
#
# The pod cannot see its egress address: translation happens after the packet
# leaves the pod, so the local socket here is the pod IP. The far side (or
# `kubectl purelb egress trace`) is where the egress address shows.

import http.server, http.client, socket, ssl, os, signal, subprocess
import ipaddress, urllib.parse, re, shutil, threading

# Exit immediately on SIGTERM so a deleted pod terminates fast.
signal.signal(signal.SIGTERM, lambda *_: os._exit(0))

POD    = os.environ.get("POD_NAME", "<unset>")   # fieldRef: metadata.name
NODE   = os.environ.get("NODE_NAME", "<unset>")  # fieldRef: spec.nodeName
PODIPS = os.environ.get("POD_IPS", "<unset>")    # fieldRef: status.podIPs
PEERS  = os.environ.get("IPERF_PEERS", "")       # headless Service naming every pod, for all=1

TIMEOUT = 10        # seconds, for each connect and read
BODY_MAX = 2048     # bytes of the response body shown
FAMILIES = {"": socket.AF_UNSPEC, "4": socket.AF_INET, "6": socket.AF_INET6}


def hostport(sa):
    """host:port, bracketing IPv6 and unmapping v4-mapped addresses."""
    a = ipaddress.ip_address(sa[0].split("%")[0])
    if a.version == 6 and a.ipv4_mapped:
        a = a.ipv4_mapped
    return ("[{}]:{}" if a.version == 6 else "{}:{}").format(a, sa[1])


def fetch(url, family):
    """GET url from this pod. Returns (ok, report lines)."""
    u = urllib.parse.urlsplit(url)
    if u.scheme not in ("http", "https") or not u.hostname:
        raise ValueError("url must be http:// or https:// with a host")
    https = u.scheme == "https"
    port = u.port or (443 if https else 80)
    out = ["url                  = " + url]

    infos = socket.getaddrinfo(u.hostname, port, FAMILIES[family], socket.SOCK_STREAM)
    out.append("resolved             = " + ", ".join(dict.fromkeys(hostport(i[4]) for i in infos)))

    # Connect address by address, so the report names the one actually used.
    sock = None
    for af, st, proto, _, sa in infos:
        s = socket.socket(af, st, proto)
        s.settimeout(TIMEOUT)
        try:
            s.connect(sa)
            sock = s
            break
        except OSError as e:
            out.append("connect_failed       = {} ({})".format(hostport(sa), e))
            s.close()
    if sock is None:
        return False, out
    out.append("connected_to         = {}  (IPv{})".format(
        hostport(sock.getpeername()), 4 if sock.family == socket.AF_INET else 6))
    out.append("pod_local_socket     = {}  [pod side, before egress translation]".format(
        hostport(sock.getsockname())))

    try:
        if https:
            sock = ssl.create_default_context().wrap_socket(sock, server_hostname=u.hostname)
        cls = http.client.HTTPSConnection if https else http.client.HTTPConnection
        conn = cls(u.hostname, port, timeout=TIMEOUT)
        conn.sock = sock          # preset socket: http.client won't connect again
        path = (u.path or "/") + ("?" + u.query if u.query else "")
        conn.request("GET", path, headers={"User-Agent": "purelb-egress-lb-test"})
        r = conn.getresponse()
        body = r.read(BODY_MAX + 1)
    except (OSError, http.client.HTTPException) as e:
        out.append("error                = {}: {}".format(type(e).__name__, e))
        sock.close()
        return False, out
    sock.close()

    out.append("status               = {} {}".format(r.status, r.reason))
    out.append("")
    out.append("# response headers")
    out += ["{}: {}".format(k, v) for k, v in r.getheaders()]
    out.append("")
    out.append("# body (first {} bytes{})".format(BODY_MAX, ", truncated" if len(body) > BODY_MAX else ""))
    out.append(body[:BODY_MAX].decode("utf-8", "replace"))
    return True, out


def ping(host, family, count):
    """busybox ping from this pod. Returns (ok, report lines)."""
    if not host or host.startswith("-"):
        raise ValueError("host is required and must not start with '-'")
    cmd = ["ping", "-c", str(count), "-W", "2"] + (["-" + family] if family else []) + [host]
    out = ["command              = " + " ".join(cmd)]
    try:
        p = subprocess.run(cmd, capture_output=True, text=True, timeout=count * 3 + 5)
    except subprocess.TimeoutExpired:
        out.append("error                = timed out")
        return False, out
    out.append("exit_code            = {}".format(p.returncode))
    out.append("")
    out.append((p.stdout + p.stderr).rstrip())
    return p.returncode == 0, out


def bounded(q, name, default, lo, hi):
    v = int(q.get(name, default))
    if not lo <= v <= hi:
        raise ValueError("{} must be {}..{}".format(name, lo, hi))
    return v


# One iperf3 at a time per pod: a second run would share the slice and the
# CPU, and skew both results. acquire(blocking=False) is the busy test.
iperf_busy = threading.Lock()


def iperf(q, family):
    """iperf3 client from this pod. Returns (ok, report lines)."""
    host = q.get("host", "")
    if not host or host.startswith("-"):
        raise ValueError("host is required and must not start with '-'")
    port = bounded(q, "port", 5201, 1, 65535)
    secs = bounded(q, "time", 10, 1, 3600)
    cmd = ["iperf3", "-c", host, "-p", str(port), "-t", str(secs),
           "-P", str(bounded(q, "parallel", 1, 1, 16)), "--connect-timeout", "5000"]
    if family:
        cmd.append("-" + family)
    if q.get("reverse") == "1":
        cmd.append("-R")
    if q.get("udp") == "1":
        cmd.append("-u")
    if q.get("bitrate"):
        if not re.fullmatch(r"\d+(\.\d+)?[KMG]?", q["bitrate"]):
            raise ValueError("bitrate must be a number with an optional K, M or G")
        cmd += ["-b", q["bitrate"]]
    if not shutil.which("iperf3"):
        return False, ["error                = iperf3 is not installed in this image"]
    if not iperf_busy.acquire(blocking=False):
        return False, ["error                = busy: this pod is already running iperf3"]
    out = ["command              = " + " ".join(cmd)]
    try:
        p = subprocess.run(cmd, capture_output=True, text=True, timeout=secs + 20)
    except subprocess.TimeoutExpired:
        out.append("error                = timed out")
        return False, out
    finally:
        iperf_busy.release()
    out.append("exit_code            = {}".format(p.returncode))
    out.append("")
    out.append((p.stdout + p.stderr).rstrip())
    return p.returncode == 0, out


def iperf_all(q):
    """/iperf on every pod behind PEERS at once, pod i on port+i. Returns (ok, report lines)."""
    if not PEERS:
        raise ValueError("all=1 needs IPERF_PEERS, a headless Service naming every pod")
    ips = sorted({i[4][0] for i in socket.getaddrinfo(PEERS, 8080, socket.AF_UNSPEC, socket.SOCK_STREAM)},
                 key=ipaddress.ip_address)
    port = bounded(q, "port", 5201, 1, 65535)
    secs = bounded(q, "time", 10, 1, 3600)
    results = [None] * len(ips)

    def run(i, ip):
        sub = dict(q, port=str(port + i))
        sub.pop("all", None)
        try:
            conn = http.client.HTTPConnection(ip, 8080, timeout=secs + 40)
            conn.request("GET", "/iperf?" + urllib.parse.urlencode(sub))
            r = conn.getresponse()
            results[i] = (r.status == 200, r.read().decode("utf-8", "replace").rstrip())
        except (OSError, http.client.HTTPException) as e:
            results[i] = (False, "error                = {}: {}".format(type(e).__name__, e))

    threads = [threading.Thread(target=run, args=(i, ip)) for i, ip in enumerate(ips)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    out = ["peers                = {} pods behind {}".format(len(ips), PEERS)]
    for i, ip in enumerate(ips):
        out += ["", "### {}  port {}".format(ip, port + i), results[i][1]]
    return all(ok for ok, _ in results), out


class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def reply(self, code, lines):
        body = ("\n".join(lines) + "\n").encode()
        self.send_response(code)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        u = urllib.parse.urlsplit(self.path)
        q = {k: v[0] for k, v in urllib.parse.parse_qs(u.query).items()}
        head = [
            "pod                  = " + POD,
            "node                 = " + NODE,
            "pod_ips              = " + PODIPS,
            "inbound_peer         = {}  [ETP Cluster SNATs it to a node]".format(
                hostport(self.connection.getpeername())),
            "inbound_host         = {}  [Host header: the VIP the client dialed]".format(
                self.headers.get("Host") or "<none>"),
            "",
        ]
        try:
            if u.path == "/healthz":
                return self.reply(200, ["ok"])
            if u.path == "/":
                return self.reply(200, head)
            family = q.get("family", "")
            if family not in FAMILIES:
                raise ValueError("family must be 4 or 6")
            if u.path == "/fetch":
                ok, out = fetch(q.get("url", ""), family)
            elif u.path == "/ping":
                count = int(q.get("count", "3"))
                if not 1 <= count <= 10:
                    raise ValueError("count must be 1..10")
                ok, out = ping(q.get("host", ""), family, count)
            elif u.path == "/iperf":
                ok, out = iperf_all(q) if q.get("all") == "1" else iperf(q, family)
            else:
                return self.reply(404, ["paths: / /fetch?url= /ping?host= /iperf?host= /healthz"])
        except ValueError as e:
            return self.reply(400, head + ["error                = " + str(e)])
        except OSError as e:      # name resolution
            return self.reply(502, head + ["error                = {}: {}".format(type(e).__name__, e)])
        self.reply(200 if ok else 502, head + out)

    def log_message(self, *a):
        pass


class Server(http.server.ThreadingHTTPServer):
    address_family = socket.AF_INET6           # dual-stack socket
    def server_bind(self):
        self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
        super().server_bind()


print("egress-lb listening on [::]:8080 (dual-stack)", flush=True)
Server(("::", 8080), H).serve_forever()
