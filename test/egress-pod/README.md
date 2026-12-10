# egress-pod — Egress test app without a LoadBalancer

Two pods chosen by an Egress `podSelector`. Their outbound traffic leaves
from egress addresses the Egress allocates from a ServiceGroup's pool. There
is no Service: you reach the pods with `kubectl port-forward` or
`kubectl exec`, which connect inside the pod and never pass through egress.
They keep working while the Egress isn't ready and FailClosed blocks the
pods' own traffic.

It runs the same [`server.py`](../egress-lb/server.py) as
[egress-lb](../egress-lb/README.md), on a stock `python:3.12-alpine` image,
mounted from a ConfigMap. No image to build.

Path | What it does
-----|-------------
`/` | Which pod and node served the request
`/fetch?url=<http(s)://host[:port]/path>` | GETs the URL from the pod. Optional `family=4` or `6`.
`/ping?host=<name or address>` | Runs `ping` from the pod. Optional `family=4` or `6`, and `count=1..10` (default 3).
`/healthz` | Readiness probe

`server.py` is written for egress-lb's LoadBalancer path. Here, through
port-forward, the inbound peer is `127.0.0.1` and the Host header is
`localhost:8080`: ignore the notes about ETP and the VIP.

## Prerequisites

The ServiceGroup must allow egress:

```sh
kubectl patch servicegroup -n purelb-system default --type=merge \
  -p '{"spec":{"egress":{"allowed":true}}}'
```

The manifests name the group with `serviceGroup: default`. Change that if
yours has a different name. Egress must be enabled on the nodes
(`spec.egress.enabled` on their LBNodeAgent).

## Deploy

```sh
kubectl create namespace egress-pod-test
kubectl create configmap egress-pod -n egress-pod-test --from-file=../egress-lb/server.py
kubectl apply -f deploy.yaml
```

`deploy.yaml` creates a two-replica Deployment and this Egress:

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

Check that the policy is ready and has an address in each family:

```sh
kubectl get egress -n egress-pod-test
kubectl purelb egress list
```

```
POLICY                             READY  PODS  FAMILY  ADDRESS      ANNOUNCERS  SLICES ACTIVE/FREE  PROBLEMS
egress/egress-pod-test/egress-pod  True   2     IPv4    192.0.2.201  node-2      2/13                -
egress/egress-pod-test/egress-pod  True   2     IPv6    2001:db8::2  node-2      2/13                -
```

## Use it

Forward a local port to one of the pods, in the background:

```sh
kubectl port-forward -n egress-pod-test deploy/egress-pod 8080 &
curl localhost:8080/
curl "localhost:8080/fetch?url=https://example.com/&family=6"
curl "localhost:8080/ping?host=example.com&family=4"
```

`deploy/egress-pod` forwards to whichever pod kubectl picks; `/` tells you
which pod and node it is. To choose one, forward to it by name:

```sh
kubectl get pods -n egress-pod-test -o wide
kubectl port-forward -n egress-pod-test pod/<name> 8080
```

Without a port-forward, run the request inside a pod (busybox `wget` needs
the `http://`):

```sh
kubectl exec -n egress-pod-test deploy/egress-pod -- \
  wget -qO- "http://localhost:8080/fetch?family=4&url=http://203.0.113.10:8080/"
```

Inside `url=`, percent-encode `&` (`%26`), `+` (`%2B`) and `#` (`%23`).

## See the egress address

The pod can't see its egress address: translation happens after the packet
leaves the pod. Look from the far side with the
[echo-server](../echo-server/README.md), started on a host outside the
cluster (here `203.0.113.10` and `2001:db8:ffff::10`):

```sh
python3 ../echo-server/server.py        # on the outside host, listens on :8080 (PORT=<n> to change)
```

Fetch it once per family from each pod:

```sh
curl -s "localhost:8080/fetch?family=4&url=http://203.0.113.10:8080/" | grep -E '^pod |connected_to|pod_local|tcp_peer_src'
curl -s "localhost:8080/fetch?family=6&url=http://[2001:db8:ffff::10]:8080/" | grep -E '^pod |connected_to|pod_local|tcp_peer_src'
```

```
pod                  = egress-pod-797bdd445c-pdvg8
connected_to         = 203.0.113.10:8080  (IPv4)
pod_local_socket     = 10.244.1.141:34188  [pod side, before egress translation]
tcp_peer_src         = 192.0.2.201:8552               [socket.getpeername() = packet SOURCE IP; ...]
connected_to         = [2001:db8:ffff::10]:8080  (IPv6)
pod_local_socket     = [fd00:10:244:1::c68]:49662  [pod side, before egress translation]
tcp_peer_src         = [2001:db8::2]:8331              [socket.getpeername() = packet SOURCE IP; ...]
```

Both pods leave from the same two addresses: the policy's affinity is
`Hash`, the default. Each node with a selected pod gets its own slice of the
source ports. The pod on another node shows the same addresses with ports
from a different slice (here 6705 and 4752, against 8552 and 8331).
`kubectl purelb egress trace` shows a pod's slice and the node holding the
address:

```sh
kubectl purelb egress trace egress-pod-test/<pod> --dst 203.0.113.10:8080/tcp
```

```
Pod:          egress-pod-test/egress-pod-797bdd445c-wc5rz on node-2
Destination:  203.0.113.10:8080/TCP
Policy:       egress/egress-pod-test/egress-pod, priority 0: covers this destination
Winner:       egress/egress-pod-test/egress-pod (failurePolicy FailClosed)
Address:      192.0.2.201 ports 4096-8191 (Active)
Stage:        Netfilter
Holders:      node-2
Route:        direct
```

For ping, capture on the outside host; the echo ids fall in the pod's slice:

```sh
sudo tcpdump -ni any 'icmp[icmptype]==icmp-echo or (icmp6 and ip6[40]==128)'
```

```
IP 192.0.2.201 > 203.0.113.10: ICMP echo request, id 7078, seq 0, length 64
IP6 2001:db8::2 > 2001:db8:ffff::10: ICMP6, echo request, id 6035, seq 0, length 64
```

## PerPod: an address per pod

With `affinity.mode: PerPod` each pod gets its own addresses, one per
family, with every port and protocol. PerPod keys the addresses by
StatefulSet ordinal (`identity: StatefulSetOrdinal`), so it needs a
StatefulSet, not a Deployment. [`perpod.yaml`](perpod.yaml) adds a
two-replica StatefulSet and its own Egress, next to the Hash one (the labels
differ, so the two policies never select the same pod):

```yaml
spec:
  serviceGroup: default
  podSelector:
    matchLabels: { app: egress-pod-perpod }
  affinity:
    mode: PerPod
    identity: StatefulSetOrdinal
  ipFamilyPolicy: RequireDualStack
```

```sh
kubectl apply -f perpod.yaml
kubectl purelb egress inspect egress-pod-test/egress-pod-perpod
```

```
Addresses:
  IPv4  192.0.2.203  pool 192.0.2.0/24    SingleAnnouncer  announcers node-3  slices -
  IPv6  2001:db8::4  pool 2001:db8::/64   SingleAnnouncer  announcers node-3  slices -
  IPv4  192.0.2.204  pool 192.0.2.0/24    SingleAnnouncer  announcers node-3  slices -
  IPv6  2001:db8::5  pool 2001:db8::/64   SingleAnnouncer  announcers node-3  slices -

Slices:
  node-4  192.0.2.203  ports 1-65535  Active
  node-3  192.0.2.204  ports 1-65535  Active
  node-4  2001:db8::4  ports 1-65535  Active
  node-3  2001:db8::5  ports 1-65535  Active
```

Fetch from each ordinal (a second local port keeps any Hash forward running):

```sh
kubectl port-forward -n egress-pod-test pod/egress-pod-perpod-0 8081:8080 &
curl -s "localhost:8081/fetch?family=4&url=http://203.0.113.10:8080/" | grep -E 'pod_local|tcp_peer_src'
```

```
pod_local_socket     = 10.244.3.194:51040  [pod side, before egress translation]
tcp_peer_src         = 192.0.2.203:51040              [socket.getpeername() = packet SOURCE IP; ...]
```

Each ordinal has its own address, and the source port is the pod's own: a
PerPod address isn't sliced. `egress-pod-perpod-1` shows `192.0.2.204` and
`2001:db8::5`. An ordinal keeps its addresses when its pod is replaced:

```sh
kubectl delete pod -n egress-pod-test egress-pod-perpod-0
```

After the new pod is ready, forward to it again: it still leaves from
`192.0.2.203` and `2001:db8::4`.

## Update the code

`server.py` is shared with egress-lb. After editing it, refresh the
ConfigMap and restart the pods:

```sh
kubectl create configmap egress-pod -n egress-pod-test --from-file=../egress-lb/server.py \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n egress-pod-test rollout restart deployment/egress-pod statefulset/egress-pod-perpod
```

## Clean up

```sh
kubectl delete namespace egress-pod-test
```

A deleted policy's addresses are quarantined for the ServiceGroup's
`egress.releaseQuarantine` (default 1h) before other policies can have them.
To free them now:

```sh
kubectl purelb egress release-quarantine $(kubectl get egressendpoints -n purelb-system \
  -l purelb.io/egress-namespace=egress-pod-test -o jsonpath='{.items[*].spec.address}')
```
