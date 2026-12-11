---
title: "Your First Egress"
description: "Turn egress on, give a test server's pods a fixed source address from a PureLB pool, and see it from outside the cluster."
weight: 40
---

{{< badge style="info" title="Egress" value="beta" >}}

Pods normally leave the cluster from their node's address, so their traffic arrives from whichever node they happen to run on. Egress gives selected pods a fixed source address from a PureLB pool instead, so a partner's firewall or an external API can allow one address. This walkthrough turns egress on, deploys `egress-pod`, a two-pod test server from the PureLB repository, and shows its traffic arriving at a server outside the cluster from the egress address.

You need:

- PureLB [installed with egress]({{< relref "/docs/getting-started/install#what-each-install-includes" >}}): the default manifest includes it; with Helm, install with `--set egress.enabled=true`.
- Nodes that meet egress's [prerequisites]({{< relref "/docs/getting-started/prerequisites" >}}), on a [tested CNI]({{< relref "/docs/configuration/egress-cnis" >}}). On Cilium, do its [extra step]({{< relref "/docs/configuration/egress-cnis#cilium" >}}) once egress is on.
- The `default` ServiceGroup from [Your First LoadBalancer Service]({{< relref "/docs/getting-started/first-service" >}}).
- A host outside the cluster with Python 3, to see where the traffic comes from. The examples use `203.0.113.10` and `2001:db8:ffff::10`.
- The [kubectl-purelb plugin]({{< relref "/docs/operations/kubectl-plugin" >}}).

{{% steps %}}

1. ## Turn Egress On

   Egress is installed idle. Turn it on in the LBNodeAgent that configures your nodes:

   ```sh
   kubectl purelb egress enable --lbnodeagent default --yes
   ```

   ```plaintext
   Turn egress on on 3 node(s), from LBNodeAgent default: node-1, node-2, node-3
     PASS  Egress on node-1: bpffs is mounted
     PASS  Egress on node-2: bpffs is mounted
     PASS  Egress on node-3: bpffs is mounted
     node-1: egress programmed and DatapathReady at 1s
     node-2: egress programmed and DatapathReady at 1s
     node-3: egress programmed and DatapathReady at 1s
   ```

   This sets `spec.egress.enabled: true` on the LBNodeAgent and waits for each node (`--yes` skips the question it asks before changing more than one node). `kubectl patch lbnodeagent default -n purelb-system --type merge -p '{"spec":{"egress":{"enabled":true}}}'` does the same without waiting.

   Then check every node's egress requirements:

   ```sh
   kubectl purelb validate --live
   ```

   ```plaintext
   PASS  Egress: purelb-cni is ready on 3 nodes, using /etc/cni/net.d and /opt/cni/bin
   PASS  Egress on Calico: natOutgoing is true on all 2 IP pools
   PASS  Egress on node-3: kernel 6.12.118 passed the agent's datapath probe
   PASS  Egress on node-3: bpffs is mounted
   ...
   Result: 0 FAIL, 0 WARN, 11 PASS
   ```

   For the first seconds after egress is turned on, each node can report `ChainMissing` while `purelb-cni` adds PureLB's plugin to the node's CNI configuration. Run it again after half a minute; anything that still fails says what to fix.

2. ## Allow Egress on the Address Pool

   A ServiceGroup serves egress only when it allows it:

   ```sh
   kubectl patch servicegroup default -n purelb-system --type=merge -p '{"spec":{"egress":{"allowed":true}}}'
   ```

   Egress addresses come from the same pool as LoadBalancer addresses. To keep them apart, create a ServiceGroup of their own and name it in the policy ([Egress Policies]({{< relref "/docs/configuration/egress-policies" >}})).

3. ## Start a Server Outside the Cluster

   On the outside host, run the PureLB `echo-server`. It answers on port 8080 over IPv4 and IPv6, and reports the source address of each connection:

   ```sh
   VERSION=v0.17.0
   curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/echo-server/server.py
   python3 server.py
   ```

   If port 8080 is taken on that host, set another: `PORT=18080 python3 server.py`.

4. ## Deploy the Test Pods and Their Egress

   ```sh
   VERSION=v0.17.0
   kubectl create namespace egress-pod-test
   curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-lb/server.py
   kubectl create configmap egress-pod -n egress-pod-test --from-file=server.py
   kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/egress-pod/deploy.yaml
   ```

   `deploy.yaml` creates a two-replica Deployment, `egress-pod`, and this Egress policy in the same namespace:

   ```yaml
   apiVersion: purelb.io/v2
   kind: Egress
   metadata:
     name: egress-pod
     namespace: egress-pod-test
   spec:
     serviceGroup: default
     podSelector:
       matchLabels: { app: egress-pod }
     ipFamilyPolicy: RequireDualStack
     destinations:
       include:
       - cidrs: ["0.0.0.0/0", "::/0"]
   ```

   It selects the pods labelled `app: egress-pod`, takes an address of each family from `default`, and covers every destination outside the cluster. On a single-stack cluster, download `deploy.yaml` and set `ipFamilyPolicy: SingleStack`.

   ```sh
   kubectl get egress -n egress-pod-test
   kubectl purelb egress list
   ```

   ```plaintext
   NAME         GROUP     SERVICE   READY   PODS   AGE
   egress-pod   default             True    2      10s

   POLICY                             READY  PODS  FAMILY  ADDRESS         ANNOUNCERS  SLICES ACTIVE/FREE  PROBLEMS
   egress/egress-pod-test/egress-pod  True   2     IPv4    192.0.2.11      node-1      2/13                -
   egress/egress-pod-test/egress-pod  True   2     IPv6    2001:db8:1::11  node-2      2/13                -
   ```

   The policy is ready and selects both pods. Its IPv4 address is held by `node-1` and its IPv6 address by `node-2`, chosen by the same election as LoadBalancer addresses.

5. ## See the Egress Address from Outside

   `egress-pod` runs a small web server whose `/fetch` page fetches a URL from inside the pod. Forward a local port to it, and have it fetch the outside server over each family:

   ```sh
   kubectl get pods -n egress-pod-test -o wide
   kubectl port-forward -n egress-pod-test pod/<pod> 8080 &
   curl -s "localhost:8080/fetch?family=4&url=http://203.0.113.10:8080/" | grep -E 'connected_to|pod_local|tcp_peer_src'
   curl -s "localhost:8080/fetch?family=6&url=http://[2001:db8:ffff::10]:8080/" | grep -E 'connected_to|pod_local|tcp_peer_src'
   ```

   ```plaintext
   connected_to         = 203.0.113.10:8080  (IPv4)
   pod_local_socket     = 10.244.2.234:42252  [pod side, before egress translation]
   tcp_peer_src         = 192.0.2.11:4510              [socket.getpeername() = packet SOURCE IP; ...]
   connected_to         = [2001:db8:ffff::10]:8080  (IPv6)
   pod_local_socket     = [fd00:10:244:2::fdea]:42788  [pod side, before egress translation]
   tcp_peer_src         = [2001:db8:1::11]:11210       [socket.getpeername() = packet SOURCE IP; ...]
   ```

   `pod_local_socket` is the connection as the pod made it, from its own address. `tcp_peer_src` is what the outside server saw: the egress addresses, `192.0.2.11` and `2001:db8:1::11`. The other pod, on `node-1`, shows the same addresses with source ports from another range (here `10602` and `4330`): each node with selected pods gets its own *slice* of the address's source ports, so replies find their way back to the right node.

   The pod on `node-3` left from addresses that `node-1` and `node-2` hold. `egress trace` shows how:

   ```sh
   kubectl purelb egress trace egress-pod-test/<pod> --dst 203.0.113.10:8080/tcp
   ```

   ```plaintext
   Pod:          egress-pod-test/egress-pod-77586fc4f6-fd4mh on node-3
   Destination:  203.0.113.10:8080/TCP
   Policy:       egress/egress-pod-test/egress-pod, priority 0: covers this destination
   Winner:       egress/egress-pod-test/egress-pod (failurePolicy FailClosed)
   Address:      192.0.2.11 ports 4096-8191 (Active)
   Stage:        Netfilter
   Holders:      node-1
   Route:        tunnel
   ```

   `node-3` translated the flow to `192.0.2.11` and a port in its slice, 4096 to 8191, and sent it through PureLB's tunnel to `node-1`, which holds the address and sends it on. `kubectl purelb egress inspect egress-pod-test/egress-pod` shows the whole policy: its conditions, addresses, every node's slices, and its events.

6. ## Clean Up

   ```sh
   kubectl delete namespace egress-pod-test
   kubectl get egressaddresses -n purelb-system
   ```

   ```plaintext
   NAME                                    ADDRESS          STATE         GROUP     TYPE    AGE
   e-egress-pod-test.egress-pod-a8584c35   192.0.2.11       Quarantined   default   Local   46s
   e-egress-pod-test.egress-pod-b41282e6   2001:db8:1::11   Quarantined   default   Local   46s
   ```

   A deleted policy's addresses are held for an hour before they go to another policy, so a partner that allowed one doesn't receive someone else's traffic from it too soon. Release them now, since nobody allowed them:

   ```sh
   kubectl purelb egress release-quarantine 192.0.2.11 2001:db8:1::11 --yes
   ```

   ```plaintext
   ADDRESS         POLICY                             GROUP    QUARANTINED UNTIL     ENDPOINTS
   192.0.2.11      egress/egress-pod-test/egress-pod  default  2026-12-09T19:18:16Z  e-egress-pod-test.egress-pod-a8584c35
   2001:db8:1::11  egress/egress-pod-test/egress-pod  default  2026-12-09T19:18:16Z  e-egress-pod-test.egress-pod-b41282e6
     192.0.2.11: released at 1.1s
     2001:db8:1::11: released at 1.1s
   ```

   Stop the server on the outside host. To turn egress off again: `kubectl purelb egress disable --lbnodeagent default --yes`.

{{% /steps %}}

## What Happened

The allocator allocated the policy's addresses from the pool and gave each node with selected pods a slice of their source ports. One node per address holds it, as for a LoadBalancer address. On each node with selected pods, the node agent translates the pods' traffic to the destinations the policy covers, from the pod's address to the egress address and a port in the node's slice, and tunnels it to the address's holder when it is another node. Replies come back to the holder, which sends each one to the node whose slice its port is in. [Egress concepts]({{< relref "/docs/concepts/egress" >}}) explains this in more detail.

## Next

- [Egress Policies]({{< relref "/docs/configuration/egress-policies" >}}): choosing pods, destinations and addresses, sharing a LoadBalancer Service's address, and cluster-wide policies.
- [Using Egress]({{< relref "/docs/operations/egress" >}}): checking a policy and its traffic day to day.
- [Test Applications]({{< relref "/docs/reference/test-apps" >}}) describes this one's endpoints and the repository's other test apps: `egress-lb` sends a LoadBalancer Service's pods out from the Service's own address, and `egress-iperf` measures throughput through egress.
