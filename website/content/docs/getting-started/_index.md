---
title: "Getting Started"
description: "Install PureLB, expose your first LoadBalancer Service, and give your first pods a fixed source address."
weight: 10
aliases: ["/docs/installation/"]
---

From an empty cluster to an address in each direction:

* [Prerequisites](prerequisites) -- Kubernetes, kernel and network requirements, for load balancing and for egress.
* [Install](install) -- Install PureLB with a manifest or with Helm, and check it is running.
* [Your First LoadBalancer Service](first-service) -- Create an address pool and reach a test server through its LoadBalancer address.
* [Your First Egress](first-egress) -- Give a test server's pods a fixed source address and see it from outside the cluster.
* [Uninstall](uninstall) -- Remove PureLB, and what it leaves on each node.

Upgrading an existing install? See [Upgrade & Migration]({{< relref "/docs/migration" >}}).
