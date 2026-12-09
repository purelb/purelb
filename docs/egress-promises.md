# What egress promises, and the tests that prove them

The user documentation (website/content/docs/configuration/egress) states
these promises without test names. Each is proven by a test in the egress
end-to-end suite (`test/e2e/py/tests/test_egress.py` unless named), run on
each Tested CNI.

Promise | Test
---|---
A selected pod's traffic leaving the cluster comes from its policy's address, in every affinity mode, on local and routed pools, IPv4 and IPv6. | `test_every_usage_mode_leaves_from_its_address`, `test_pod_traffic_leaves_from_its_slice`
A new `FailClosed` pod's first packets leave from the egress address, never from its own. | `test_a_new_pods_first_packets_leave_as_egress`
Connections into a selected pod, and their replies, keep their addresses. | `test_flows_into_a_selected_pod_keep_their_addresses`
One node holds a local address, and a new holder announces it (GARP, unsolicited NA), including after an IPv6 link flap. | `test_local_addresses_placed_on_the_holder`, `test_takeover_is_announced_on_the_wire`, `test_an_ipv6_holder_link_flap_moves_its_address`
Every ready advertiser matching `announcerNodeSelector` advertises a routed address, one path per node. | `test_routed_addresses_one_path_per_node`, `test_routed_advertisers_follow_their_selector`
Nothing else uses an egress address: no Service answers on it, a hostNetwork pod can't send from it, a pod can't spoof its source, and forged Geneve is refused. | `test_no_service_answers_on_an_egress_address`, `test_a_host_network_pod_cannot_use_an_egress_address`, `test_a_pod_cannot_spoof_its_source`, `test_forged_geneve_is_refused`
Established flows survive an agent restart, a rolling update, an allocator outage and a CNI restart. | `test_flows_survive_an_agent_restart`, `test_flows_survive_a_rolling_update`, `test_flows_and_holders_outlive_the_allocator`, `test_a_cni_restart_keeps_flows_and_the_chain`
A crashed holder or advertiser is replaced, a node cut off from the API withdraws its routes, an agent gone past its addresses' lifetime gives them up, and a node IP swap is followed. | `test_a_crashed_holder_and_advertiser`, `test_an_api_partition_withdraws_routed_advertising`, `test_an_agent_gone_past_its_addresses_lifetime`, `test_a_node_ip_swap`
TCP SYNs are clamped to the path MTU, and multicast and broadcast never leave as egress. | `test_syns_are_clamped_to_the_slots_path_mtu`, `test_multicast_and_broadcast_never_leave_as_egress`
A `serviceRef` policy follows its Service, and static pods are selected like any pod. | `test_a_service_ref_follows_its_service`, `test_a_static_pod_leaves_from_its_address`
A deleted pod's flows are reset, and a rebooted node's pods leave unclassified only if they start in the CNI boot window (see Known limits). | `test_deleted_pods_flows_are_reset_and_drained`, `test_a_rebooted_nodes_pod_never_leaves_unclassified`
A blocked tunnel port, a duplicate address and a blocked forward path are reported, and a mark byte another rule uses is given up. | `test_blocked_tunnel_port_is_reported`, `test_duplicate_address_is_reported_not_fought`, `test_forward_blocked_is_reported`, `test_mark_byte_moves_off_a_used_byte`
The plugin is chained on every node, and an address removed by hand comes back. | `test_cni_plugin_chained_on_every_node`, `test_removed_address_comes_back`
Turning egress off removes all of it, turning it on rebuilds it, and the break-glass cleanup removes it from a node. | `test_disable_removes_everything_and_enable_rebuilds`
A forgotten uninstall never stops pods starting, the snapshot decides while no agent answers, and a downgrade is refused while a node is programmed. | `test_a_forgotten_uninstall_never_bricks_the_node`, `test_the_snapshot_decides_while_no_agent_answers`, `test_a_downgrade_is_refused_while_a_node_is_programmed`
With no node enabling egress, LoadBalancer Services work as without it. | `test_egress_leaves_no_trace_while_no_node_enables_it` (`test_local_remaining.py`) and the LoadBalancer suite run with egress installed

