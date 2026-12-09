---
title: "Concepts"
description: "How PureLB works: its components, address pools, the election, and egress."
weight: 20
aliases: ["/docs/overview/"]
---

PureLB gives a cluster stable addresses in both directions. A LoadBalancer Service's address brings traffic in; an egress address is where selected pods' traffic leaves from. Both are allocated from the same address pools and placed on nodes with standard Linux networking.

* [How PureLB Works](architecture) -- The allocator, the node agents and purelb-cni, and how traffic flows in and out.
* [Address Pools](address-types) -- Local, remote (routed) and external IPAM pools, and how each kind of address is placed.
* [Election](election) -- How the nodes agree, without a leader, which one holds each local address.
* [Egress](egress) -- How pods share an egress address, how their traffic reaches the node that holds it, and how PureLB fits around your CNI.
