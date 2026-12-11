# egress-iperf — iperf3 clients behind a LoadBalancer, through egress

Two pods you reach through their LoadBalancer address. On request, they run
an iperf3 client to a server outside the cluster. Their Egress names the
Service (`serviceRef`), as in [egress-lb](../egress-lb/README.md), so the
iperf3 traffic leaves from the **Service's own addresses**.

It runs egress-lb's [`server.py`](../egress-lb/server.py) on a stock
`python:3.12-alpine` image, mounted from a ConfigMap. No image to build:
each pod installs iperf3 from the Alpine mirror when it starts, through its
own egress, and retries until the Egress is ready to carry it. The pods
need to reach the Alpine mirror. Until then they don't start serving: see
`kubectl logs`.

Path | What it does
-----|-------------
`/` | Which pod and node served the request, the inbound peer and the Host header
`/iperf?host=<name or address>` | Runs an iperf3 client from the pod
`/healthz` | Readiness probe

(`/fetch` and `/ping` work too, as in egress-lb.)

`/iperf` options, each mapped to an iperf3 flag:

Option | iperf3 | Default
-------|--------|--------
`family=4` or `6` | `-4` / `-6` | either
`port=` | `-p` | 5201
`time=1..3600` | `-t` | 10
`parallel=1..16` | `-P` | 1
`reverse=1` | `-R`: the server sends |
`udp=1` | `-u` |
`bitrate=` | `-b`, e.g. `200M` | iperf3's (1M with UDP)
`all=1` | every pod at once, see below |

The response starts with the inbound lines from `/`, then the iperf3
command, its exit code and its output. Each pod runs one iperf3 at a time: a
request to a busy pod gets `busy: this pod is already running iperf3`.

**`/iperf` sends traffic, at a rate the caller picks, to any host from a
LoadBalancer address.** Don't leave it running where untrusted clients can
reach it.

## The iperf3 server

Run it on a host outside the cluster (here `203.0.113.10` and
`2001:db8:ffff::10`). One iperf3 server runs one test at a time, so start one
per pod you'll run at once:

```sh
iperf3 -s -p 5201 &
iperf3 -s -p 5202 &
```

These answer both families. For **UDP** on a host with more than one
address, bind each server to the address the clients use, one per family:

```sh
iperf3 -s -p 5203 -B 203.0.113.10 &
iperf3 -s -p 5204 -B 2001:db8:ffff::10 &
```

An unbound UDP server replies from whichever address its route to the
client picks. When that isn't the address the client sent to, the reply
doesn't match the client's flow, and the run times out. TCP replies always
come from the address the client connected to.

## Prerequisites

As for egress-lb: the ServiceGroup must allow egress and sharing of the
Service's address, and egress must be enabled on the nodes.

```sh
kubectl patch servicegroup -n purelb-system default --type=merge \
  -p '{"spec":{"egress":{"allowed":true,"allowSharedServiceAddress":true}}}'
```

## Deploy

```sh
kubectl create namespace egress-iperf-test
kubectl create configmap egress-iperf -n egress-iperf-test --from-file=../egress-lb/server.py
kubectl apply -f deploy.yaml
```

`deploy.yaml` creates:

- a two-replica Deployment, preferring one pod per node
- the `RequireDualStack` LoadBalancer Service `egress-iperf`
- the headless Service `egress-iperf-peers`, which `all=1` uses to find the
  pods
- the Egress, with `serviceRef: {name: egress-iperf}` and destinations
  `0.0.0.0/0` and `::/0`

```sh
kubectl get egress -n egress-iperf-test
V4=$(kubectl get svc egress-iperf -n egress-iperf-test -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
V6=$(kubectl get svc egress-iperf -n egress-iperf-test -o jsonpath='{.status.loadBalancer.ingress[1].ip}')
```

## Use it

```sh
curl "http://$V4/iperf?host=203.0.113.10&family=4&time=5"
curl -g "http://[$V6]/iperf?host=2001:db8:ffff::10&family=6&time=5&parallel=2&reverse=1"
curl "http://$V4/iperf?host=203.0.113.10&family=4&udp=1&bitrate=50M&port=5203"
```

```
pod                  = egress-iperf-744f8ccbb6-7bv52
node                 = node-4
...
command              = iperf3 -c 203.0.113.10 -p 5201 -t 5 -P 1 --connect-timeout 5000 -4
exit_code            = 0
...
[  5]   0.00-5.00   sec   971 MBytes  1.63 Gbits/sec  110            sender
[  5]   0.00-5.01   sec   968 MBytes  1.62 Gbits/sec                  receiver
```

The LoadBalancer picks the pod: `pod` and `node` say which one ran it. To
run on a particular pod, port-forward to it:

```sh
kubectl port-forward -n egress-iperf-test pod/<name> 8080 &
curl "localhost:8080/iperf?host=203.0.113.10&time=5"
```

### Every pod at once

`all=1` runs the same test on every pod at the same time, pod *i* (in
address order) on `port` + *i*, and returns each pod's result:

```sh
curl "http://$V4/iperf?host=203.0.113.10&family=4&time=5&all=1"
```

```
peers                = 2 pods behind egress-iperf-peers

### 10.244.2.209  port 5201
pod                  = egress-iperf-744f8ccbb6-9vznb
node                 = node-3
...
[  5]   0.00-5.00   sec  2.00 GBytes  3.43 Gbits/sec  321            sender

### 10.244.3.197  port 5202
pod                  = egress-iperf-744f8ccbb6-7bv52
node                 = node-4
...
[  5]   0.00-5.00   sec   712 MBytes  1.19 Gbits/sec  161            sender
```

Start a server on each port first. A UDP `all=1` run needs a server per pod
and per family bound as above, on consecutive ports.

## See the egress address

The iperf3 server's log names each client: the Service's address, with a
source port from the pod node's slice.

```
Accepted connection from 192.0.2.203, port 9400
[  6] local 203.0.113.10 port 5201 connected to 192.0.2.203 port 10773
[  6] local 2001:db8:ffff::10 port 5201 connected to 2001:db8::4 port 8384
```

`kubectl purelb egress trace` shows each pod's slice, and the node holding
the address:

```sh
kubectl purelb egress trace egress-iperf-test/<pod> --dst 203.0.113.10:5201/tcp
```

```
Pod:          egress-iperf-test/egress-iperf-744f8ccbb6-7bv52 on node-4
Address:      192.0.2.203 ports 8192-12287 (Active)
Holders:      node-3
Route:        tunnel
```

A pod on a node that doesn't hold the address (`Route: tunnel`) sends its
traffic through a tunnel to the holder, and its throughput includes that
hop: in the `all=1` run above, the pod on the holder (`direct`) ran at 3.43
Gbits/sec against 1.19 for the tunneled one.

## Watch the tunnel

Every node has one Geneve device, `purelb-eg0`, not one per peer: it is
flow-based (`external`), and eBPF picks the holder for each packet. SSH to the
nodes to watch it. Without the plugin, find the holder and the pod nodes with:

```sh
kubectl get egress -n egress-iperf-test egress-iperf \
  -o jsonpath='{range .status.addresses[*]}{.address} {.announcers}{"\n"}{end}'
kubectl get pods -n egress-iperf-test -o wide
```

On any node:

```sh
ip -d link show purelb-eg0   # geneve external ... dstport 6082 (innerprotoinherit = L3 mode)
ip -s link show purelb-eg0   # counters: TX grows on pod nodes, RX on the holder
ip rule | grep 7700          # marked pod traffic goes to table 7700
ip route show table 7700     # default dev purelb-eg0, with throws for cluster networks
```

The port is the LBNodeAgent's `spec.egress.tunnelPort` (6082 unless set).
Send some traffic from a pod on node-4, for example
`kubectl exec -n egress-iperf-test <pod> -- ping -c3 203.0.113.10`, and capture
at each point. On node-4, the underlay carries the encapsulated packets to and
from node-3:

```
$ sudo tcpdump -ni <underlay> udp port 6082
IP 198.51.100.4.10294 > 198.51.100.3.6082: UDP, length 92
IP 198.51.100.3.24895 > 198.51.100.4.6082: UDP, length 92
```

On node-3, `purelb-eg0` carries the inner packets. They already come from the
egress address: node-4 rewrote the source before encapsulating them.

```
$ sudo tcpdump -ni purelb-eg0 icmp
IP 192.0.2.203 > 203.0.113.10: ICMP echo request, id 12773, seq 0, length 64
IP 203.0.113.10 > 192.0.2.203: ICMP echo reply, id 12773, seq 0, length 64
```

and `-i any` on node-3 shows both legs, in from the tunnel and out the uplink:

```
$ sudo tcpdump -ni any "icmp and host 203.0.113.10"
purelb-eg0 In  IP 192.0.2.203 > 203.0.113.10: ICMP echo request
<uplink>   Out IP 192.0.2.203 > 203.0.113.10: ICMP echo request
<uplink>   In  IP 203.0.113.10 > 192.0.2.203: ICMP echo reply
purelb-eg0 Out IP 203.0.113.10 > 192.0.2.203: ICMP echo reply
```

A pod on the holder itself (`Route: direct`) doesn't use the tunnel: capture
on the uplink alone. In L3 mode the tunnel adds 36 bytes over IPv4 (56 over
IPv6), which is why table 7700's route carries a lower MTU (1464 on a 1500
underlay).

## Update the code

`server.py` is shared with egress-lb and egress-pod. After editing it,
refresh the ConfigMap and restart the pods (each restart installs iperf3
again):

```sh
kubectl create configmap egress-iperf -n egress-iperf-test --from-file=../egress-lb/server.py \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n egress-iperf-test rollout restart deployment/egress-iperf
```

## Clean up

```sh
kubectl delete namespace egress-iperf-test
```

The Service's addresses, which egress used, are quarantined for the
ServiceGroup's `egress.releaseQuarantine` (default 1h) before anything else
can have them. To free them now:

```sh
kubectl purelb egress release-quarantine $(kubectl get egressendpoints -n purelb-system \
  -l purelb.io/egress-namespace=egress-iperf-test -o jsonpath='{.items[*].spec.address}')
```

Stop the iperf3 servers on the outside host.
