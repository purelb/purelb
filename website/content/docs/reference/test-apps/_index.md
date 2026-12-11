---
title: "Test Applications"
description: "The test apps in the PureLB repository: what each one checks, how to run it, and its endpoints."
weight: 70
---

The PureLB repository's `test/` directory has four small apps for checking a cluster by hand. [Your First LoadBalancer Service]({{< relref "/docs/getting-started/first-service" >}}) and [Your First Egress]({{< relref "/docs/getting-started/first-egress" >}}) use two of them. None needs an image built: each runs a Python server, `server.py`, mounted from a ConfigMap on the stock `python:3.12-alpine` image.

App | What it checks | You reach it through
----|----------------|---------------------
[echo-server](#echo-server) | A LoadBalancer address: which pod and node answered, and the source address it saw. Also the far end for egress tests. | Its LoadBalancer address
[egress-pod](#egress-pod) | Egress by `podSelector`: pods sharing one address (`Hash`), or an address each (`PerPod`) | `kubectl exec` or `kubectl port-forward`
[egress-lb](#egress-lb) | Egress by `serviceRef`: a Service's pods sending from the Service's own address | Its LoadBalancer address
[egress-iperf](#egress-iperf) | Throughput through egress, from one pod or every pod at once | Its LoadBalancer address

> [!WARNING]
> These are test tools. `egress-lb` and `egress-iperf` fetch any URL, and send iperf3 traffic to any host, on request from anyone who can reach their LoadBalancer address. Delete them when you're done.

## Before You Start

- **The files come from the release.** Each section starts with `VERSION=v0.17.0`, the PureLB release whose `test/` files it uses.
- **The ServiceGroup is called `default`.** The manifests name it in `purelb.io/service-group: default` (the Services) and `serviceGroup: default` (egress-pod's Egress). If yours has another name, download the manifest and change it before applying.
- **What each app needs from the group:**

  App | ServiceGroup | Nodes
  ----|--------------|------
  echo-server | A pool on your nodes' subnet | -
  egress-pod | `egress.allowed: true` | [Egress turned on]({{< relref "/docs/configuration/lbnodeagent#egress" >}})
  egress-lb, egress-iperf | `egress.allowed: true` and `egress.allowSharedServiceAddress: true` | Egress turned on

  For example:

  ```sh
  kubectl patch servicegroup -n purelb-system default --type=merge \
    -p '{"spec":{"egress":{"allowed":true,"allowSharedServiceAddress":true}}}'
  ```

- **Egress tests need a far end:** a host outside the cluster that shows the source address traffic arrives with. Any host with Python 3 can run echo-server's `server.py` for this; egress-iperf also needs an iperf3 server. See [Running a Far End](#running-a-far-end).

The examples use the subnets `192.0.2.0/24` and `2001:db8:1::/64`, nodes `node-1` to `node-5` at `192.0.2.101` to `192.0.2.105`, and a far end at `203.0.113.10` and `2001:db8:ffff::10`.

## echo-server

A dual-stack HTTP server behind a `RequireDualStack` LoadBalancer Service, `echo`, in the namespace `echo-test`. Every reply says which pod and node served it, and where each value comes from. The Service has `purelb.io/node-affinity: service-endpoints`, so its address follows the pod.

```sh
VERSION=v0.17.0
kubectl create namespace echo-test
curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/echo-server/server.py
kubectl create configmap echo-server -n echo-test --from-file=server.py
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/echo-server/deploy.yaml
kubectl get svc echo -n echo-test
```

Query it from a host that can reach the address:

```
$ curl http://192.0.2.10/
# source: this pod process (in-memory, resets on pod restart/reschedule)
request_count        = 1                            [# requests served by THIS pod instance]
server_checksum      = 5324936c34c63047             [sha256 of the server.py THIS process loaded; also at /version]

# source: Kubernetes downward API (pod env)
pod                  = echo-6669dfc6c8-2z4tv        [env POD_NAME  <- fieldRef metadata.name]
node                 = node-3                       [env NODE_NAME <- fieldRef spec.nodeName]
node_ip              = 192.0.2.103                  [env HOST_IP   <- fieldRef status.hostIP]
pod_ip               = 10.244.2.138                 [env POD_IP    <- fieldRef status.podIP]

# source: TCP socket (kernel) -- this is where the 'client' value comes from
tcp_peer_src         = 10.244.5.0:61641             [socket.getpeername() = packet SOURCE IP; ETP Cluster SNATs it to the node]
tcp_local_dst        = 10.244.2.138:8080            [socket.getsockname() = local addr; kube-proxy DNAT'd the VIP -> pod_ip]
socket_family        = IPv4 (v4-mapped on a v6 socket) [address family of the accepted connection]

# source: HTTP request headers (what the client wrote at L7)
http_host            = 192.0.2.10                   [Host header = the VIP:port the client dialed]
http_x_forwarded_for = <none>                       [only present if an L7 proxy added it]
http_x_real_ip       = <none>                       [only present if an L7 proxy added it]
http_path            = /                            [request line]

$ curl -s -g "http://[2001:db8:1::10]/" | grep -E 'tcp_peer_src|socket_family|http_host'
tcp_peer_src         = [fd00:10:244:2::1]:24873     [socket.getpeername() = packet SOURCE IP; ETP Cluster SNATs it to the node]
socket_family        = IPv6                         [address family of the accepted connection]
http_host            = [2001:db8:1::10]             [Host header = the VIP:port the client dialed]
```

With `externalTrafficPolicy: Cluster`, kube-proxy translates both ends: `tcp_local_dst` is the pod's address, not the LoadBalancer address (that is in `http_host`), and `tcp_peer_src` is an address of the cluster's, not the client's.

Path | What it returns | Counted
-----|-----------------|--------
`/` | The report above. JSON with `?format=json` or `Accept: application/json`: the same values, with `tcp_peer_src` and `tcp_local_dst` as `{ip, port}`, `socket_family` as `IPv4` or `IPv6` plus `ipv4_mapped`, and absent headers as `null`. | Yes
`/version` | The first 16 hex digits of the SHA-256 of the `server.py` the process loaded | No
`/bytes?n=<count>` | A body of `n` bytes, at most 1 MiB, for testing paths that need large segments | No
`/healthz` | `ok`: the readiness probe | No

`request_count` counts this pod's requests since it started, so a VIP that moves to a new pod shows a count starting again at 1. The repository's [echo-server README](https://github.com/purelb/purelb/blob/main/test/echo-server/README.md) walks through moving a pod between nodes and watching its address follow.

The server logs one line per request (`kubectl logs`), without `/healthz`: the time, the source and local address and port, the family, the request, the status and the Host header.

## egress-pod

Two pods of the Deployment `egress-pod`, in `egress-pod-test`, selected by an Egress with `podSelector`. They have no Service: their outbound traffic is what is being tested.

```sh
VERSION=v0.17.0
kubectl create namespace egress-pod-test
curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-lb/server.py
kubectl create configmap egress-pod -n egress-pod-test --from-file=server.py
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-pod/deploy.yaml
kubectl get egress -n egress-pod-test
```

The Egress gives the pods one `RequireDualStack` address per family, shared by port slices (`Hash`), for every destination:

```yaml
spec:
  serviceGroup: default
  podSelector:
    matchLabels: { app: egress-pod }
  ipFamilyPolicy: RequireDualStack
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
```

Ask a pod to fetch from the far end. `kubectl exec` reaches the pod without passing through egress, so it works while the Egress isn't ready and its traffic is held:

```
$ kubectl exec -n egress-pod-test deploy/egress-pod -- \
    wget -qO- "http://localhost:8080/fetch?family=4&url=http://203.0.113.10:8080/"
pod                  = egress-pod-797bdd445c-drpb2
node                 = node-4
...
url                  = http://203.0.113.10:8080/
resolved             = 203.0.113.10:8080
connected_to         = 203.0.113.10:8080  (IPv4)
pod_local_socket     = 10.244.3.150:51758  [pod side, before egress translation]
status               = 200 OK
...
tcp_peer_src         = 192.0.2.11:4790              [socket.getpeername() = packet SOURCE IP; ETP Cluster SNATs it to the node]
...
```

The first part is the pod's report; the far end's reply follows the response headers. The pod's own socket shows its pod address; the far end's `tcp_peer_src` shows the egress address, `192.0.2.11`, with a port in `node-4`'s slice. Over IPv6 (`family=6&url=http://[2001:db8:ffff::10]:8080/`) the far end sees `[2001:db8:1::11]:5422`.

`kubectl port-forward -n egress-pod-test deploy/egress-pod 8080` reaches a pod from your own machine instead. `perpod.yaml`, applied the same way, adds a two-replica StatefulSet with a `PerPod` Egress: each pod gets its own address per family, kept when the pod is replaced. The [egress-pod README](https://github.com/purelb/purelb/blob/main/test/egress-pod/README.md) walks through it.

## egress-lb

A Deployment `egress-lb` behind a `RequireDualStack` LoadBalancer Service of the same name, in `egress-lb-test`. Its Egress names the Service (`serviceRef`), so the pods' outbound traffic leaves from the Service's own address.

```sh
VERSION=v0.17.0
kubectl create namespace egress-lb-test
curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-lb/server.py
kubectl create configmap egress-lb -n egress-lb-test --from-file=server.py
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-lb/deploy.yaml
kubectl get svc,egress -n egress-lb-test
```

The Egress's addresses are the Service's. Ask the pod, through the Service, to fetch from the far end:

```
$ curl http://192.0.2.12/
pod                  = egress-lb-c4987bf54-rbnzk
node                 = node-2
pod_ips              = 10.244.5.12,fd00:10:244:5::344b
inbound_peer         = 192.0.2.101:31465  [ETP Cluster SNATs it to a node]
inbound_host         = 192.0.2.12  [Host header: the VIP the client dialed]

$ curl -s "http://192.0.2.12/fetch?family=4&url=http://203.0.113.10:8080/" | grep -E '^(connected_to|tcp_peer_src) '
connected_to         = 203.0.113.10:8080  (IPv4)
tcp_peer_src         = 192.0.2.12:6891              [socket.getpeername() = packet SOURCE IP; ETP Cluster SNATs it to the node]

$ curl -s "http://192.0.2.12/fetch?family=6&url=http://[2001:db8:ffff::10]:8080/" | grep -E '^(connected_to|tcp_peer_src) '
connected_to         = [2001:db8:ffff::10]:8080  (IPv6)
tcp_peer_src         = [2001:db8:1::12]:4780        [socket.getpeername() = packet SOURCE IP; ETP Cluster SNATs it to the node]
```

The far end sees the Service's address in each family. The family a request arrives on doesn't limit the one it fetches over: a request to the IPv4 address can fetch over IPv6, as above.

## egress-iperf

Two pods behind the LoadBalancer Service `egress-iperf`, in `egress-iperf-test`, preferring one per node, with an Egress that names the Service as egress-lb's does. A second, headless Service, `egress-iperf-peers`, lets one request reach every pod. Each pod installs iperf3 from the Alpine package mirror when it starts, through its own egress, and isn't ready until it has: the pods need to reach the mirror.

```sh
VERSION=v0.17.0
kubectl create namespace egress-iperf-test
curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-lb/server.py
kubectl create configmap egress-iperf -n egress-iperf-test --from-file=server.py
kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-iperf/deploy.yaml
kubectl get svc,egress -n egress-iperf-test
```

Run iperf3 from whichever pod the Service picks, here to an iperf3 server on the far end:

```
$ curl -s "http://192.0.2.13/iperf?host=203.0.113.10&family=4&time=3" | grep -E '^(pod|node|command|exit_code) |sender|receiver'
pod                  = egress-iperf-744f8ccbb6-lsjwx
node                 = node-3
command              = iperf3 -c 203.0.113.10 -p 5201 -t 3 -P 1 --connect-timeout 5000 -4
exit_code            = 0
[  4]   0.00-3.00   sec   382 MBytes  1.07 Gbits/sec   65            sender
[  4]   0.00-3.01   sec   380 MBytes  1.06 Gbits/sec                  receiver

$ curl -s -g "http://[2001:db8:1::13]/iperf?host=2001:db8:ffff::10&family=6&time=3&parallel=2&reverse=1" | grep -E '^command |SUM'
command              = iperf3 -c 2001:db8:ffff::10 -p 5201 -t 3 -P 2 --connect-timeout 5000 -6 -R
[SUM]   0.00-3.01   sec   340 MBytes   947 Mbits/sec  195             sender
[SUM]   0.00-3.00   sec   334 MBytes   933 Mbits/sec                  receiver
```

`all=1` runs the same test on every pod at once, pod *i* (in address order) to `port` + *i*, so the far end needs an iperf3 server on each of those ports:

```
$ curl -s "http://192.0.2.13/iperf?host=203.0.113.10&family=4&time=3&all=1" | grep -E '^(peers|###|exit_code) |sender'
peers                = 2 pods behind egress-iperf-peers
### 10.244.2.139  port 5201
exit_code            = 0
[  4]   0.00-3.00   sec   262 MBytes   733 Mbits/sec   87            sender
### 10.244.3.151  port 5202
exit_code            = 0
[  4]   0.00-3.00   sec   168 MBytes   470 Mbits/sec   94            sender
```

Each pod runs one iperf3 at a time; a request to a busy pod gets `busy: this pod is already running iperf3`. To pick the pod, `kubectl port-forward` to it by name. The [egress-iperf README](https://github.com/purelb/purelb/blob/main/test/egress-iperf/README.md) also shows how to watch the traffic cross PureLB's tunnel.

## Endpoint Reference

egress-pod, egress-lb and egress-iperf run the same `server.py`, from `test/egress-lb`. Every reply to a request for `/fetch`, `/ping` or `/iperf` starts with the lines `/` returns.

Path | What it does | Parameters
-----|--------------|-----------
`/` | Reports the pod (`pod`, `node`, `pod_ips`), the address the request came from (`inbound_peer`) and the Host header (`inbound_host`) |
`/fetch?url=<url>` | GETs an `http://` or `https://` URL from the pod. Reports the addresses the name resolved to, the one it connected to, the pod's own socket, the status line, the response headers and the first 2 KiB of the body. Doesn't follow redirects; checks HTTPS certificates against the URL's host name. Each connect and read times out after 10 seconds. | `family=4` or `6`
`/ping?host=<name or address>` | Runs `ping` from the pod and returns its output | `family=4` or `6`; `count=1..10` (default 3)
`/iperf?host=<name or address>` | Runs an iperf3 client from the pod, where the image has iperf3 (egress-iperf's pods install it) | See below
`/healthz` | `ok`: the readiness probe |

`/iperf` parameters, each mapped to an iperf3 flag:

Parameter | iperf3 | Default
----------|--------|--------
`family=4` or `6` | `-4` / `-6` | either
`port=1..65535` | `-p` | `5201`
`time=1..3600` | `-t`, seconds | `10`
`parallel=1..16` | `-P` | `1`
`reverse=1` | `-R`: the server sends |
`udp=1` | `-u` |
`bitrate=<n>[K\|M\|G]` | `-b` | iperf3's
`all=1` | Every pod behind `IPERF_PEERS` (`egress-iperf-peers`) at once |

Inside `url=`, percent-encode `&` (`%26`), `+` (`%2B`) and `#` (`%23`). A reply's status says how the request went:

Status | Meaning
-------|--------
`200` | The fetch, ping or iperf3 run succeeded
`400` | A parameter is wrong, for example `error = family must be 4 or 6` or `error = time must be 1..3600`
`502` | The fetch, ping or iperf3 run failed, or the name didn't resolve; the reply says why
`404` | Unknown path; the reply lists the paths

## Running a Far End

The far end runs outside the cluster, where the source address of egress traffic is visible. echo-server's `server.py` needs only Python 3, and listens on port 8080 of every address, IPv4 and IPv6:

```sh
VERSION=v0.17.0
curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/echo-server/server.py
python3 server.py                # PORT=<port> python3 server.py to use another port
```

Its `tcp_peer_src` is the source address the cluster's traffic arrived with, and its log has one line for each request. Outside the cluster the `pod` and `node` lines show `<unset>`.

For egress-iperf, run one iperf3 server per pod you'll test at once, as one server runs one test at a time:

```sh
iperf3 -s -p 5201 &
iperf3 -s -p 5202 &
```

These answer TCP on both families. For UDP on a host with more than one address, bind a server to the address the clients use, one per family (`iperf3 -s -p 5203 -B 203.0.113.10`): an unbound UDP server can reply from another address, and the client's run then times out.

## Updating and Removing Them

A running pod never re-reads `server.py`. After changing the ConfigMap, restart the pods:

```sh
kubectl create configmap echo-server -n echo-test --from-file=server.py \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n echo-test rollout restart deployment/echo
```

For echo-server, `curl http://<address>/version` and `sha256sum server.py | cut -c1-16` match when the pod runs the file you have.

To remove an app, delete its namespace, for example `kubectl delete namespace egress-pod-test`. The addresses an egress app's Egress held, the Service's own included, are quarantined for the group's `releaseQuarantine` (1 hour by default) before they can be allocated again; to free them sooner, use [`kubectl purelb egress release-quarantine`]({{< relref "/docs/reference/kubectl-plugin-reference#egress-release-quarantine" >}}).
