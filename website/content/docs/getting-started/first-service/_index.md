---
title: "Your First LoadBalancer Service"
description: "Create an address pool, deploy PureLB's echo test server, and reach it through its LoadBalancer address over IPv4 and IPv6."
weight: 30
aliases: ["/docs/installation/first-service/"]
---

This walkthrough gives PureLB an address pool, deploys a small test server behind a LoadBalancer Service, and reaches it from outside the cluster. It uses `echo-server`, a test server from the PureLB repository that tells you which pod and node answered and what address your request came from. It runs on the stock `python:3.12-alpine` image: there is nothing to build.

You need PureLB [installed]({{< relref "/docs/getting-started/install" >}}), a free range of addresses on your nodes' subnet, and a host outside the cluster on that network. The examples use the subnets `192.0.2.0/24` and `2001:db8:1::/64` and a three-node cluster; on an IPv4-only cluster, leave out the IPv6 parts.

{{% steps %}}

1. ## Create an Address Pool

   A ServiceGroup tells PureLB which addresses it may hand out. This one is a **local** pool: its addresses are on the same subnet as the nodes, so a node answers for each one directly, with no routing. Edit `subnet` and `pool` to a free range on your network:

   ```yaml
   apiVersion: purelb.io/v2
   kind: ServiceGroup
   metadata:
     name: default
     namespace: purelb-system
   spec:
     local:
       v4pools:
       - subnet: 192.0.2.0/24                  # your nodes' subnet
         pool: 192.0.2.10-192.0.2.19           # free addresses in it
         aggregation: default
       v6pools:                                # omit on IPv4-only clusters
       - subnet: 2001:db8:1::/64
         pool: 2001:db8:1::10-2001:db8:1::1f
         aggregation: default
   ```

   ```sh
   kubectl apply -f servicegroup.yaml
   kubectl get servicegroups -n purelb-system
   ```

   ```plaintext
   NAME      ANNOUNCE   IPAM      ALLOCATED-V4   ALLOCATED-V6   AGE
   default   Local      Cluster   0              0              2s
   ```

   PureLB doesn't check that the addresses are free: make sure no other host uses them. A Service without a `purelb.io/service-group` annotation gets its addresses from the ServiceGroup named `default`.

2. ## Deploy the Test Server

   ```sh
   VERSION=v0.17.0
   kubectl create namespace echo-test
   curl -LO https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/echo-server/server.py
   kubectl create configmap echo-server -n echo-test --from-file=server.py
   kubectl apply -f https://raw.githubusercontent.com/purelb/purelb/${VERSION}/test/echo-server/deploy.yaml
   ```

   `deploy.yaml` creates a one-pod Deployment and this Service:

   ```yaml
   apiVersion: v1
   kind: Service
   metadata:
     name: echo
     namespace: echo-test
     annotations:
       purelb.io/service-group: default
       purelb.io/node-affinity: service-endpoints
   spec:
     type: LoadBalancer
     externalTrafficPolicy: Cluster
     ipFamilyPolicy: RequireDualStack
     ipFamilies: [ IPv4, IPv6 ]
     selector: { app: echo }
     ports:
     - { name: http, port: 80, targetPort: 8080 }
   ```

   `purelb.io/node-affinity: service-endpoints` asks PureLB to announce the address from a node running the pod, so you can see the address follow it. On a single-stack cluster, download `deploy.yaml` and set `ipFamilyPolicy: SingleStack` with your one family in `ipFamilies` before applying it.

3. ## Get Its Addresses

   ```sh
   kubectl get svc echo -n echo-test
   ```

   ```plaintext
   NAME   TYPE           CLUSTER-IP    EXTERNAL-IP                PORT(S)        AGE
   echo   LoadBalancer   10.96.98.35   192.0.2.10,2001:db8:1::10  80:30383/TCP   10s
   ```

   The allocator gave the Service the first free address of each family. If `EXTERNAL-IP` stays `<pending>`, see [Service stuck in Pending]({{< relref "/docs/operations/troubleshooting#service-stuck-in-pending" >}}).

4. ## Reach It from Outside the Cluster

   From a host on your network:

   ```sh
   curl http://192.0.2.10/
   curl -g "http://[2001:db8:1::10]/"
   ```

   ```plaintext
   # source: Kubernetes downward API (pod env)
   pod                  = echo-849f5f8c4-974gr         [env POD_NAME  <- fieldRef metadata.name]
   node                 = node-3                       [env NODE_NAME <- fieldRef spec.nodeName]
   node_ip              = 192.0.2.103                  [env HOST_IP   <- fieldRef status.hostIP]
   pod_ip               = 10.244.2.196                 [env POD_IP    <- fieldRef status.podIP]

   # source: TCP socket (kernel) -- this is where the 'client' value comes from
   tcp_peer_src         = 192.0.2.103:24130            [socket.getpeername() = packet SOURCE IP; ETP Cluster SNATs it to the node]
   tcp_local_dst        = 10.244.2.196:8080            [socket.getsockname() = local addr; kube-proxy DNAT'd the VIP -> pod_ip]

   # source: HTTP request headers (what the client wrote at L7)
   http_host            = 192.0.2.10                   [Host header = the VIP:port the client dialed]
   ```

   (Output shortened.) The request reached the address PureLB announced, `192.0.2.10`, and kube-proxy forwarded it to the pod on `node-3`. With `externalTrafficPolicy: Cluster`, kube-proxy replaces the client's address with the node's, so the pod sees `192.0.2.103` as its peer. The IPv6 request answers the same way.

5. ## See What PureLB Did

   With the [kubectl-purelb plugin]({{< relref "/docs/operations/kubectl-plugin" >}}):

   ```sh
   kubectl purelb services
   ```

   ```plaintext
   NAMESPACE  SERVICE  IPS            POOL     TYPE   IPAM     ANNOUNCING   SHARING  EGRESS  STATUS
   echo-test  echo     192.0.2.10     default  local  cluster  node-3/eth0  -        -       OK
   echo-test  echo     2001:db8:1::10 default  local  cluster  node-3/eth0  -        -       OK

   1 service(s), 2 IP(s), 0 problem(s)
   ```

   ```sh
   kubectl purelb inspect echo-test/echo
   ```

   ```plaintext
   Service: echo-test/echo (LoadBalancer, IPv4, IPv6 (RequireDualStack), ETP=Cluster)

   Allocation:
     IPv4: 192.0.2.10 from default (local, range 192.0.2.10-192.0.2.19, subnet 192.0.2.0/24)
     IPv6: 2001:db8:1::10 from default (local, range 2001:db8:1::10-2001:db8:1::1f, subnet 2001:db8:1::/64)
     Sharing: none

   Election (192.0.2.10):
     Candidates: node-1, node-2, node-3 (subnet 192.0.2.0/24)
     Affinity prefers: node-3 (nodes with Ready/Serving endpoints)
     Winner: node-3 (SHA256 hash, affinity-biased to endpoint nodes)  [MATCHES ANNOUNCER]
   ...
   Announcement:
     IPv4: node-3 / eth0  (lease healthy, renewed 1s ago)
     IPv6: node-3 / eth0  (lease healthy, renewed 1s ago)
   ```

   Every node on the subnet was a candidate; the [election]({{< relref "/docs/concepts/election" >}}) picked `node-3`, where the pod runs, and `node-3` added both addresses to `eth0`. If `node-3` fails, another candidate takes them over within seconds.

6. ## Clean Up

   ```sh
   kubectl delete namespace echo-test
   ```

   The addresses go back to the pool. Keep the ServiceGroup for the next walkthrough.

{{% /steps %}}

## What Happened

The allocator saw a new LoadBalancer Service, took an address of each family from the `default` ServiceGroup, and wrote them to the Service's status. Each node agent saw the addresses; the election chose one node on the subnet for each, and that node added them to its interface and announced them with Gratuitous ARP and unsolicited Neighbor Advertisements. kube-proxy, independently, forwarded the traffic arriving at the addresses to the pod. [How PureLB Works]({{< relref "/docs/concepts/architecture" >}}) follows this in more detail.

## Next

- [Your First Egress]({{< relref "/docs/getting-started/first-egress" >}}) gives pods a fixed source address from the same pool.
- [Managing Services]({{< relref "/docs/operations/services" >}}) covers choosing a pool, requesting an address, and sharing one.
- [ServiceGroups]({{< relref "/docs/configuration/service-groups" >}}) covers remote (routed) pools for BGP, and pools on several subnets.
- [Test Applications]({{< relref "/docs/reference/test-apps" >}}) describes echo-server's endpoints and the repository's other test apps.
