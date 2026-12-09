# egress-lb — combined LoadBalancer + Egress test app

A small dual-stack HTTP server you reach through its own LoadBalancer
address. On request, it makes an outbound HTTP request or ping. Its Egress
policy names the Service (`serviceRef`), so that outbound traffic leaves
from the **Service's own address**, the same address clients use to reach it.

No image to build: it runs [`server.py`](server.py) on a stock
`python:3.12-alpine` image, mounted from a ConfigMap.

For egress without a LoadBalancer, from addresses allocated to the pods
themselves (`podSelector`, Hash and PerPod), see
[egress-pod](../egress-pod/README.md). It runs this same `server.py`.

Path | What it does
-----|-------------
`/` | Which pod and node served the request, the inbound peer and the Host header
`/fetch?url=<http(s)://host[:port]/path>` | GETs the URL from the pod. Optional `family=4` or `6`.
`/ping?host=<name or address>` | Runs `ping` from the pod. Optional `family=4` or `6`, and `count=1..10` (default 3).
`/healthz` | Readiness probe

`/fetch` reports the addresses the name resolved to, the address it
connected to, the pod-side socket, the status line, the response headers and
the first 2 KiB of the body. It doesn't follow redirects: a 3xx is reported
with its `Location`. HTTPS certificates are checked against the URL's host
name. Each response starts with the inbound lines from `/`.

**`/fetch` is an open HTTP proxy on a LoadBalancer address.** Don't leave it
running where untrusted clients can reach it.

## Prerequisites

The ServiceGroup that allocates the Service's address must allow egress and
sharing of the Service's address:

```yaml
spec:
  egress:
    allowed: true
    allowSharedServiceAddress: true
```

For example, on a local group called `default`:

```sh
kubectl patch servicegroup -n purelb-system default --type=merge \
  -p '{"spec":{"egress":{"allowed":true,"allowSharedServiceAddress":true}}}'
```

`deploy.yaml` names the group with `purelb.io/service-group: default`. Change
that if yours has a different name. Egress must be enabled on the nodes
(`spec.egress.enabled` on their LBNodeAgent).

## Deploy

```sh
kubectl create namespace egress-lb-test
kubectl create configmap egress-lb -n egress-lb-test --from-file=server.py
kubectl apply -f deploy.yaml
```

`deploy.yaml` creates the Deployment, a `RequireDualStack` LoadBalancer
Service, and this Egress:

```yaml
spec:
  serviceRef:
    name: egress-lb
  destinations:
    include:
    - cidrs: ["0.0.0.0/0", "::/0"]
```

Check that the policy is ready and has both families' addresses:

```sh
kubectl get egress -n egress-lb-test
kubectl get egress egress-lb -n egress-lb-test -o jsonpath='{.status.addresses[*].address}{"\n"}'
V4=$(kubectl get svc egress-lb -n egress-lb-test -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
V6=$(kubectl get svc egress-lb -n egress-lb-test -o jsonpath='{.status.loadBalancer.ingress[1].ip}')
```

The egress addresses are the Service's addresses.

## Use it

```sh
curl http://$V4/
curl -g "http://[$V6]/"
curl "http://$V4/fetch?url=https://example.com/&family=6"
curl "http://$V4/ping?host=example.com&family=4"
```

Inside `url=`, percent-encode `&` (`%26`), `+` (`%2B`) and `#` (`%23`):
`url=http://host/?a=1%26b=2` fetches `http://host/?a=1&b=2`.

The inbound family and the outbound family are independent: a request that
came in over IPv4 can fetch over IPv6.

## See the egress address

The pod can't see its egress address. Translation happens after the
packet leaves the pod, so `pod_local_socket` is the pod's own address. Look
from the far side instead.

The [echo-server](../echo-server/README.md) reports the source address it
receives, and runs anywhere Python 3 does. Start it on a host outside the
cluster (here `203.0.113.10` and `2001:db8:ffff::10`):

```sh
python3 ../echo-server/server.py        # on the outside host, listens on :8080 (PORT=<n> to change)
```

Then fetch it through the app, once per family:

```sh
curl -s "http://$V4/fetch?family=4&url=http://203.0.113.10:8080/" | grep -E 'connected_to|pod_local|tcp_peer_src'
curl -sg "http://$V4/fetch?family=6&url=http://[2001:db8:ffff::10]:8080/" | grep -E 'connected_to|pod_local|tcp_peer_src'
```

```
connected_to         = 203.0.113.10:8080  (IPv4)
pod_local_socket     = 10.244.1.202:45298  [pod side, before egress translation]
tcp_peer_src         = 192.0.2.201:7044               [socket.getpeername() = packet SOURCE IP; ...]
connected_to         = [2001:db8:ffff::10]:8080  (IPv6)
pod_local_socket     = [fd00:10:244:1::ba8]:36782  [pod side, before egress translation]
tcp_peer_src         = [2001:db8::2]:6639              [socket.getpeername() = packet SOURCE IP; ...]
```

`tcp_peer_src` is the echo-server's view: the Service's address in each
family. The echo-server also prints each request it receives on the
outside host's terminal:

```
2026-12-07T20:29:25Z 192.0.2.201:4864 -> 203.0.113.10:8080 IPv4 GET / 200 host=203.0.113.10:8080
2026-12-07T20:29:26Z [2001:db8::2]:6748 -> [2001:db8:ffff::10]:8080 IPv6 GET / 200 host=[2001:db8:ffff::10]:8080
```

For ping, capture on the outside host:

```sh
sudo tcpdump -ni any 'icmp[icmptype]==icmp-echo or (icmp6 and ip6[40]==128)'
```

```
IP 192.0.2.201 > 203.0.113.10: ICMP echo request, id 7000, seq 0, length 64
IP6 2001:db8::2 > 2001:db8:ffff::10: ICMP6, echo request, id 4238, seq 0, length 64
```

The source ports (7044, 6639) and echo ids (7000, 4238) fall in the pod
node's slice of the address. `kubectl purelb egress trace` shows that
slice, and the node holding the address:

```sh
kubectl purelb egress trace egress-lb-test/<pod> --dst 203.0.113.10:8080/tcp
```

```
Pod:          egress-lb-test/egress-lb-c4987bf54-wjqwv on node-5
Destination:  203.0.113.10:8080/TCP
Policy:       egress/egress-lb-test/egress-lb, priority 0: covers this destination
Winner:       egress/egress-lb-test/egress-lb (failurePolicy FailClosed)
Address:      192.0.2.201 ports 4096-8191 (Active)
Stage:        Netfilter
Holders:      node-2
Route:        tunnel
```

## Update the code

After editing `server.py`, refresh the ConfigMap and restart the pod. A
running interpreter never re-reads its source:

```sh
kubectl create configmap egress-lb -n egress-lb-test --from-file=server.py \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n egress-lb-test rollout restart deployment/egress-lb
```

## Clean up

```sh
kubectl delete namespace egress-lb-test
```
