// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
// Copyright 2026 Acnodal Inc.
//
// The announcer stage of PureLB egress (design 6.5).
//
// pl_announce runs at tcx ingress, behind the address guard, on two kinds of
// device:
//
//   an uplink (pl_announce_eth for Ethernet links, pl_announce_l3 for links
//   without a link-layer header): a reply to an egress address goes to the
//   node owning its port slice, through the tunnel, or, when that is this
//   node, on to the stack with the direct-path mark for its pool interface;
//
//   purelb-eg0 (pl_announce_tun): transit from a pod node goes out the
//   address's pool interface, and a reply for a pod on this node goes on to
//   the stack with the reply flag; anything else is forged and dropped.
//
// pl_pod_tag runs at tcx ingress of every pod's host-side device on a pod
// node (D2, design 6.2): it drops packets a pod sources from an address
// that isn't its own (D20), drops a held pod's traffic leaving the cluster
// (FailClosed, design 8.1), and writes a selected pod's pod-set id into the
// mark field for the nft stage.
//
// pl_steer runs at tcx egress of purelb-eg0 on a pod node (design 6.8): a
// packet whose mark carries a slot gets the tunnel key of one of the slot's
// holders, and the mark field is cleared so the outer route lookup can't
// match the slot rule again (ELOOP).
//
// Packets not addressed to an egress address take the fast path on an
// uplink: one header read and one map lookup, uncounted. Transit is
// redirected, never punted to the stack.
//
// Verifier rules (design 6.6): every program loads with CAP_BPF and
// CAP_NET_ADMIN only. Without CAP_PERFMON the verifier refuses variable-offset
// packet access, partial writes to stack slots that held a pointer,
// path-dependent pointer arithmetic, and (Linux 6.17, 6.18 < 6.18.14,
// 6.19 < 6.19.4) a helper writing stack bytes on a speculative path. So
// headers are copied with bpf_skb_load_bytes into the per-CPU scratch map,
// parse state lives there too, values are chosen rather than pointers, and
// loops run in bpf_loop.
//
// Without CAP_PERFMON the verifier also puts a speculation barrier (lfence on
// x86) after every store to the BPF stack that spills a register or first
// writes a slot (Spectre v4), about 5 ns each. So the per-packet paths keep
// nothing on the stack: lookup keys are in scratch (or zero_key), a value
// needed after a helper call is kept in scratch rather than a local, at most
// skb and scratch stay in registers, and rare work is in __noinline
// subprograms, whose frames only their callers pay for.
// TestBPFStackStores holds each program's count of stack stores.

#include <linux/bpf.h>
#include <linux/pkt_cls.h>
#include <linux/if_ether.h>
#include <linux/if_packet.h>
#include <linux/in.h>
#include <linux/ip.h>
#include <linux/ipv6.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

#define AF_INET_  2
#define AF_INET6_ 10

#define ETH_P_8021Q_BE  bpf_htons(0x8100)
#define ETH_P_8021AD_BE bpf_htons(0x88A8)
#define ETH_P_IP_BE     bpf_htons(ETH_P_IP)
#define ETH_P_IPV6_BE   bpf_htons(ETH_P_IPV6)
#define MAX_VLAN_TAGS   2

#define IPPROTO_HOPOPTS_  0
#define IPPROTO_ROUTING_  43
#define IPPROTO_FRAGMENT_ 44
#define IPPROTO_AH_       51
#define IPPROTO_ICMPV6_   58
#define IPPROTO_DSTOPTS_  60
#define IPV6_MAX_EXT      8

// The mark field is one byte of skb->mark (config mark_shift picks which,
// D18). Slots are 1..127; the top bit is the reply flag: 0x80 for a reply
// that arrived through the tunnel, 0x81 + n for one that arrived directly on
// pool interface n (routing table 7900 + n).
#define REPLY_FLAG 0x80u
// The mark field on tunnel traffic the datapath sends (TunnelField):
// tun_out drops tunnel-port UDP to a node without it.
#define TUNNEL_FIELD 0xfeu
#define DIRECT_MAX 63

#define GENEVE_VNI  1
#define MAX_HOLDERS 32
#define FRAG_MISS  0xffffffffffffffffull // owner_of: a later fragment with no frags entry
#define FRAG_SERVICE 0xfffffffffffffffeull // frags: the first fragment went to a Service port

#define PTB6_QUOTE  1232 // 1280 - 40 - 8: an ICMPv6 error fits the IPv6 minimum MTU
#define PTB4_QUOTE  548  // 576 - 20 - 8 (RFC 1812 4.3.2.3)
#define PTB_MIN_MTU 1280
#define PTB_GAP_NS  10000000ull // 10 ms: 100 errors a second per CPU
#define PTB_BURST   10

// Tunnel peer probes (design 6.8): a UDP datagram from a node's underlay
// address to a peer's, through the tunnel, to PROBE_PORT, carrying
// "PLPB" and a type. The peer reflects a request; a reply records when
// the peer answered.
#define PROBE_PORT  65534
#define PROBE_REQ   1
#define PROBE_REPLY 2

// Counters: reason * 2 + family (0 IPv4, 1 IPv6).
enum reason {
	R_TO_TUNNEL = 0,    // uplink: a reply sent to its owner through the tunnel
	R_OWNER_LOCAL,      // uplink: a reply for a pod on this node
	R_SERVICE_PORT,     // uplink: a Service port of a shared address, to kube-proxy
	R_NOT_ANNOUNCER,    // uplink: an egress address this node doesn't hold
	R_NO_OWNER,         // a port no slice, reserved port or PerPod owner covers
	R_FRAG_MISSING,     // a later fragment whose first never came
	R_PTB_SENT,         // an oversize reply answered with PTB / frag-needed
	R_PTB_FAILED,       // a helper failed building one (dropped)
	R_NO_NODE,          // the owner isn't in nodes
	R_MALFORMED,        // addressed to an egress address but unparseable
	R_TRANSIT,          // tunnel: transit sent out the pool interface
	R_REPLY_LOCAL,      // tunnel: a reply for a pod on this node
	R_FORGED_TUNNEL,    // tunnel: the outer source isn't a node
	R_FORGED_INNER,     // tunnel: transit outside the sender's slice
	R_FORGED_INNER_DST, // tunnel: neither transit nor a reply this node owns
	R_TTL_EXPIRED,      // tunnel: transit whose TTL or hop limit would expire
	R_NO_ROUTE,         // tunnel: no route in the pool interface's table
	R_STEERED,          // steering: a slot's packet keyed to a holder
	R_NO_HOLDER,        // steering: a slot with no holder (dropped)
	R_PROBE_REFLECTED,  // tunnel: a peer's probe sent back to it
	R_PROBE_REPLY,      // tunnel: a peer answered this node's probe
	R_SOURCE_CHECK,     // pod: sourced from an address that isn't the pod's
	R_FAIL_CLOSED,      // pod: held, and not to a cluster network
	R_NAT_OUT,          // eBPF stage: a pod's packet translated
	R_NAT_NEW,          // eBPF stage: a new flow given a port
	R_NAT_REPLY,        // eBPF stage: a reply translated back, into its pod
	R_NAT_ICMP_ERROR,   // eBPF stage: an ICMP error translated back, with its quote
	R_NAT_MISS,         // eBPF stage: to this node's slice, no flow (dropped)
	R_NAT_INSERT_FAILED, // eBPF stage: no free port, or a full table (dropped)
	R_NAT_MIDSTREAM,    // eBPF stage: TCP, not a SYN, no flow: passed untranslated
	R_NAT_NO_SLOT,      // eBPF stage: a flow whose slot is gone (dropped)
	R_FRAG_UNTRACKED,   // eBPF stage: a later fragment with no first (dropped)
	R_POD_SYN,          // eBPF stage: pl_pod_tag saw a selected pod's SYN leave the cluster
	R_POD_OUT_SYN,      // eBPF stage: pl_pod_out saw one
	R_TUNNEL_PORT,      // eBPF stage: a pod's UDP to the tunnel port of a node (dropped)
	R_POD_GONE,         // eBPF stage: a reply whose pod has no device (dropped)
	R_PTB_LIMITED,      // an error not sent, over the rate limit (the packet is dropped)
	R_INBOUND_RECORDED, // eBPF stage: a flow into a selected pod recorded
	R_INBOUND_REPLY,    // eBPF stage: a reply to one, passed untranslated
	R_BROADCAST,        // tunnel: transit to a directed broadcast of this node (dropped)
	R_TOO_BIG,          // too big for the way out and not to be fragmented here (dropped): BPF can't fragment
	R_MAX,
};

// An address: IPv4 in addr[0], the rest zero; family keeps the two families
// from aliasing.
struct addr_key {
	__u32 addr[4];
	__u8 family;
	__u8 pad[3];
};

// Traffic of one egress address, per CPU, by direction and role.
enum traffic_kind {
	T_OUT_POD = 0,  // a pod's packet leaving through it, on the pod's node
	T_RETURN_POD,   // a reply to it, for a pod on this node
	T_OUT_ANNOUNCER, // tunnel transit sent out the pool interface
	T_RETURN_ANNOUNCER, // a reply sent to its owner through the tunnel
	T_MAX,
};

struct traffic {
	__u64 packets[T_MAX];
	__u64 bytes[T_MAX];
};

// What a node knows of one egress address.
struct addr_entry {
	__u64 whole_owner; // PerPod: the node that owns every port and protocol; 0: sliced
	__u32 table;       // the pool interface's routing table, for transit
	__u16 base;        // first slice port
	__u8 shift;        // log2(slice size); slices align on absolute ports
	__u8 flags;        // AF_*
};

// addr_entry flags. AF_SERVICE_PORTS and AF_RESERVED say the address has
// entries in svc_ports or reserved: the agent sets them before it adds the
// first and clears them after it removes the last, so an address without
// any skips those lookups.
#define AF_HELD          0x01 // this node announces or advertises the address
#define AF_SERVICE_PORTS 0x02
#define AF_RESERVED      0x04

struct slice_key {
	__u32 addr[4];
	__u8 family;
	__u8 pad;
	__u16 index; // port >> shift
};

// A Service port of a shared address (svc_ports) or a reserved port
// (reserved).
struct port_key {
	__u32 addr[4];
	__u16 port;
	__u8 proto;
	__u8 family;
};

// What every fragment of one datagram shares.
struct frag_key {
	__u32 src[4];
	__u32 dst[4];
	__u32 id; // IPv4: the 16-bit IP ID; IPv6: the 32-bit Fragment Header ID
	__u8 family;
	__u8 proto;
	__u8 pad[2];
};

// A node's underlay addresses (network order) and tunnel MAC (L2 mode).
struct node {
	__u32 v4;
	__u32 v6[4];
	__u8 mac[6];
	__u8 has_v4;
	__u8 has_v6;
};

// An underlay address, to find the node a tunnel packet came from.
struct underlay_key {
	__u32 addr[4];
	__u8 v6;
	__u8 pad[3];
};

// A slot's holders (steer): the elected owner of a local address, or a
// routed address's live advertisers (D1, D7).
struct holders {
	__u32 n;
	__u32 pad;
	__u64 holders[MAX_HOLDERS];
};

struct pool_if {
	__u32 n; // routing table 7900 + n; the direct-path mark is 0x81 + n
};

// A pod's host-side device (pod_devs, keyed by its ifindex): its addresses,
// for the source check, its pod-set id (0: unselected) and whether it is
// held.
struct pod_dev {
	__u32 v4;
	__u32 v6[4];
	__u8 has_v4;
	__u8 has_v6;
	__u8 pod_set;
	__u8 hold;
	__u8 mac[6]; // the pod's own interface, for an error sent back to it
	__u8 pad[2];
};

// Cluster networks (cluster4, cluster6): where a held pod may still send.
struct lpm4 {
	__u32 prefixlen;
	__u32 addr;
};

struct lpm6 {
	__u32 prefixlen;
	__u32 addr[4];
};

struct egress_config {
	__u64 self;        // this node's id
	__u32 tun_ifindex; // purelb-eg0
	__u32 tun_mtu;     // largest inner packet the tunnel carries; 0: no PTB
	__u8 tun_mac[6];   // purelb-eg0's MAC (L2 mode)
	__u8 l2;           // 1: L2 Geneve (no innerprotoinherit)
	__u8 mark_shift;   // 0, 8, 16 or 24: the mark byte (D18)
	__u8 has_v4;       // this node's underlay families
	__u8 has_v6;
	__be16 tun_port;   // the tunnel's UDP port
	__u8 ebpf_stage;   // this node runs the eBPF pod stage (design 6.4)
	__u8 pod_by_src;   // netkit: a pod's packet at the NIC has no ingress device
	__u8 pad[2];
	// This node's underlay addresses (network order), the tunnel's outer
	// source: a node whose route to a peer leaves another interface would
	// otherwise send from an address that isn't its InternalIP, which the
	// peer drops as forged (forged_tunnel).
	__u32 self_v4;
	__u32 self_v6[4];
};

// ICMP and ICMPv6 echo share this layout.
struct icmp_echo {
	__u8 type;
	__u8 code;
	__be16 csum;
	__be16 id;
	__be16 seq;
};

struct flow {
	struct addr_key src;
	struct addr_key dst;
	__u16 sport; // source port, echo id, or an ICMP error's quoted destination port
	__u16 dport; // destination port, echo id, or an ICMP error's quoted source port
	__u8 proto;  // the upper-layer protocol (IPv6: after the extension headers)
	__u8 ported; // sport/dport are meaningful
	__u8 frag;   // 0: not a fragment, 1: first fragment, 2: later fragment
	__u8 fproto; // frags key protocol: IPv4 protocol, IPv6 Fragment Header next header
	__u32 frag_id;
	__u32 l4;    // offset of the upper-layer header
	__u8 rproto; // the packet's own upper-layer protocol: proto is an ICMP error's quoted one
	__u8 err;    // an ICMP error
	__u8 df;     // IPv4: Don't Fragment is set
	__u8 fpad;
};

// ---- eBPF pod stage (design 6.4) --------------------------------------------

enum { NAT_OUT = 1, NAT_IN = 2 };
enum { NS_NEW = 1, NS_EST, NS_FIN, NS_CLOSED };
enum { TARGET_PROHIBIT = 0, TARGET_TUNNEL = 1, TARGET_DIRECT = 2 };

// One flow is two entries of one map. NAT_IN is keyed by the translated
// tuple (the remote, the egress address, the translated port) and holds the
// pod's address and port and the flow's state; NAT_OUT by the original tuple,
// holding the egress address and translated port. Ports are host order; an
// ICMP echo has rport 0 and its identifier as lport; a protocol without
// ports (PerPod) both 0.
struct nat_key {
	__u32 raddr[4];
	__u32 laddr[4];
	__u16 rport;
	__u16 lport;
	__u8 proto;
	__u8 family;
	__u8 dir;
	__u8 pad;
};

struct nat_val {
	__u32 addr[4];
	__u64 ts;     // bpf_ktime_get_coarse_ns of the last packet (GC): CLOCK_MONOTONIC, a tick behind at most
	__u16 port;
	__u8 state;   // NS_*
	__u8 slot;
	__u8 pad[4];
};

// A slot this node's pods leave by (pod_slots, by slot id): its address and
// slice, and how its traffic leaves.
struct pod_slot {
	__u32 addr[4];
	__u32 table;  // TARGET_DIRECT: the routing table
	__u16 first;  // the slice's first port
	__u16 size;   // its size, a power of two; 0: the whole address (PerPod)
	__u16 mss;    // TCP MSS clamp; 0: none
	__u16 mtu;    // path MTU; 0: unchecked
	__u8 target;  // TARGET_*
	__u8 family;
	__u8 pad[2];
};

// A pod-set's policies in rank order, per family (pod_set_policies).
struct pod_set_key {
	__u8 pod_set;
	__u8 family;
	__u8 index;
	__u8 pad;
};

// One policy in one family (pod_policies, by id).
struct pod_policy {
	__u8 slot;      // 0: no slot Active
	__u8 whole;     // the slot is a whole address: any protocol (D4)
	__u8 fail_open; // no slot, or a protocol it can't carry: the CNI's path
	__u8 pad;
};

// A policy's destinations: id is the policy's id * 2, + 1 for its excludes.
// The value is the port set the longest prefix allows, 0: every port.
struct dest4_key {
	__u32 prefixlen;
	__u32 id;
	__u32 addr;
};

struct dest6_key {
	__u32 prefixlen;
	__u32 id;
	__u32 addr[4];
};

struct dest_port_key {
	__u32 prefixlen;
	__u32 set;
	__u8 proto;
	__u8 pad;
	__be16 port;
};

// A fragment of a translated datagram: the address its later fragments take
// (nat_frags). slot 0: the first went untranslated, and so do they.
struct nat_frag {
	__u32 addr[4];
	__u8 slot;
	__u8 pad[7];
};

struct ptb_budget {
	__u64 next_ns;
};

// Everything a program builds field by field, per CPU (see the top).
struct scratch {
	struct bpf_tunnel_key key;
	struct bpf_fib_lookup fib;
	struct bpf_redir_neigh nh;
	struct flow f;
	struct slice_key sk;
	struct port_key pk;
	struct frag_key fk;
	struct underlay_key uk;
	__u64 fval;
	__u64 owner;
	struct addr_entry ac; // the packet's addr_cfg entry, copied
	struct node nd;       // the owner's nodes entry, copied
	__u32 l3;             // where the network header starts
	__u32 ck;             // egress_reasons' key (count)
	__be16 proto;         // the network protocol, past in-band VLAN tags
	__u16 rport, lport;   // the eBPF stage: the flow's remote and local port
	__u16 op_port;        // owner_of: the port whose owner is sought (address in ak)
	__u8 hop;             // dec_hop: the new TTL or hop limit
	__u8 qproto;           // parse_quote: the quoted protocol
	__u64 fragv;          // owner_of: a first fragment's owner, for frags
	__u64 now;            // the eBPF stage: bpf_ktime_get_coarse_ns of this packet
	__s64 rw_diff;        // nat_rewrite: the address checksum difference
	__u32 rw_aoff, rw_csoff, rw_poff; // nat_rewrite: address, L4 checksum, port offsets
	__u16 rw_oport, rw_nport;         // nat_rewrite: the port before and after
	__u8 rw_v6, rw_l4, rw_udp, rw_icmp4;
	struct pod_policy pp; // the eBPF stage: the policy a new flow matched
	__u32 ifindex; // a pool_ifs key
	__u8 hdr[40];  // the IPv4 or IPv6 header
	__u8 l4b[8];   // ports, or the ICMP header
	__u8 qh[40];   // an ICMP error's quoted IP header
	__u8 qp[8];    // its quoted ports or echo header
	__u8 eh[8];    // the IPv6 extension header being walked
	__u32 w_off;   // extension header walk, across bpf_loop iterations
	__u8 w_nh;
	__u8 w_done;
	__u8 w_pad[2];
	struct nat_key nk;    // the original tuple
	struct nat_key nxk;   // the translated tuple
	struct nat_val nv;
	struct nat_frag nf;
	struct addr_key ak;
	struct pod_set_key psk;
	struct dest4_key dk4;
	struct dest6_key dk6;
	struct dest_port_key dpk;
	__u32 o[4];    // bpf_csum_diff buffers: old and new address
	__u32 n[4];
	__u32 ow, nw;  // old and new port, as a word
	__u32 co, cn;  // old and new quoted checksums, as a word
	__u32 ph, pmask;
	__u32 pol;     // policy resolution: the id that matched
	__u32 kslot;   // a pod_slots or pod_portless key
	__u32 ptb_mtu; // the MTU a PTB reports
	__u32 ptb_if;  // the device it leaves by
	__u32 o_off;   // TCP option walk
	__u32 o_end;
	__u16 pstart, xport;
	__u16 np;
	__u16 ics, nics, nipcs;
	__u16 mss, omss;
	__u8 pod_set;
	__u8 found;
	__u8 tcpfl;
	__u8 slot;
	__u8 have_pd;
	__u8 st_pad[3];
	struct pod_dev pd;
	struct pod_slot sl;
	struct addr_key tk; // egress_traffic's key
	__u8 eth[16];  // PTB: the arriving frame's Ethernet header
	__u8 ip[40];   // PTB: the new IP header
	__u8 icmp[8];  // PTB: the new ICMP header
	__u8 ps[40];   // PTB: the ICMPv6 pseudo header
	__u8 q[PTB6_QUOTE];
};

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 8192);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct addr_key);
	__type(value, struct addr_entry);
} addr_cfg SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 65536);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct slice_key);
	__type(value, __u64);
} slices SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 16384);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct port_key);
	__type(value, __u64);
} reserved SEC(".maps");

// The Service ports of addresses shared with a Service: 16,384 per node.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 16384);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct port_key);
	__type(value, __u8);
} svc_ports SEC(".maps");

// The owner of an in-flight fragmented datagram, from its first fragment.
// The only LRU map: entries are short-lived and never deleted; eviction
// under pressure only costs later fragments of old datagrams.
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 4096);
	__type(key, struct frag_key);
	__type(value, __u64);
} frags SEC(".maps");

// Every node of the cluster: egress supports at most 1,024 nodes (twice the
// 500-node target); node_by_underlay and peer_seen hold two addresses each.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 1024);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, __u64);
	__type(value, struct node);
} nodes SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 2048);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct underlay_key);
	__type(value, __u64);
} node_by_underlay SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 64);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, __u32);
	__type(value, struct pool_if);
} pool_ifs SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 256);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, __u32);
	__type(value, struct holders);
} steer SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct egress_config);
} egress_cfg SEC(".maps");

// When each peer last answered a probe, by the underlay address it
// answered from (bpf_ktime_get_ns); the agent reads it.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 2048);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct underlay_key);
	__type(value, __u64);
} peer_seen SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, __u32);
	__type(value, struct pod_dev);
} pod_devs SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__uint(max_entries, 4096);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct lpm4);
	__type(value, __u8);
} cluster4 SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__uint(max_entries, 4096);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct lpm6);
	__type(value, __u8);
} cluster6 SEC(".maps");

// This node's IPv4 directed broadcasts: the kernel local table's
// broadcast routes. forward()'s lookup names one table, so it never sees
// them and would send one out as a broadcast frame; the kernel delivers
// such a packet locally and never forwards it (bc_forwarding off). IPv6
// has no broadcast.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 1024);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, __be32);
	__type(value, __u8);
} bcast4 SEC(".maps");

// Sized, not typed: bpf2go can't express bpf_fib_lookup's anonymous
// unions, and only the programs read it.
struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__uint(value_size, sizeof(struct scratch));
} egress_scratch SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, R_MAX * 2);
	__type(key, __u32);
	__type(value, __u64);
} egress_reasons SEC(".maps");

// The agent adds an address's entry with its addr_cfg entry and removes it
// with it, so these programs only look entries up and never allocate.
struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_HASH);
	__uint(max_entries, 8192);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct addr_key);
	__type(value, struct traffic);
} egress_traffic SEC(".maps");

// The eBPF stage's NAT: two entries a flow, so 32,768 flows per node.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 65536);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct nat_key);
	__type(value, struct nat_val);
} nat SEC(".maps");

// Every pod's addresses: its host-side device.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 8192);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct addr_key);
	__type(value, __u32);
} pod_src SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 256);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, __u32);
	__type(value, struct pod_slot);
} pod_slots SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 8192);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct pod_set_key);
	__type(value, __u32);
} pod_set_policies SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 8192);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, __u32);
	__type(value, struct pod_policy);
} pod_policies SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__uint(max_entries, 16384);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct dest4_key);
	__type(value, __u32);
} pod_dest4 SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__uint(max_entries, 16384);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct dest6_key);
	__type(value, __u32);
} pod_dest6 SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LPM_TRIE);
	__uint(max_entries, 16384);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct dest_port_key);
	__type(value, __u8);
} pod_dest_ports SEC(".maps");

// A pod's reserved source ports (D19): its address, protocol and port: the
// slot they leave by.
struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 4096);
	__uint(map_flags, BPF_F_NO_PREALLOC);
	__type(key, struct port_key);
	__type(value, __u8);
} pod_reserved SEC(".maps");

// Port-less flows a slice can't carry, per slot (D4).
struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 256);
	__type(key, __u32);
	__type(value, __u64);
} pod_portless SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 4096);
	__type(key, struct frag_key);
	__type(value, struct nat_frag);
} nat_frags SEC(".maps");

// Flows into selected pods, other than TCP's (design 6.4): the pod's replies
// aren't new flows. Keyed like NAT_OUT; the value is the last packet's time.
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 16384);
	__type(key, struct nat_key);
	__type(value, __u64);
} pod_inbound SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct ptb_budget);
} ptb_budgets SEC(".maps");

// The key of the one-entry maps, in .rodata: a key on the stack costs a
// speculation barrier.
static const __u32 zero_key = 0;

static __always_inline struct egress_config *config(void)
{
	return bpf_map_lookup_elem(&egress_cfg, &zero_key);
}

static __always_inline struct scratch *scr(void)
{
	return bpf_map_lookup_elem(&egress_scratch, &zero_key);
}

// count adds one to reason's counter in family; k is the caller's scratch
// slot for the key (count() names s->ck).
static __always_inline void count_at(__u32 *k, __u32 reason, __u8 family)
{
	__u64 *v;

	*k = reason * 2 + (family == AF_INET6_ ? 1 : 0);
	v = bpf_map_lookup_elem(&egress_reasons, k);
	if (v)
		*v += 1; // per-CPU: no atomics needed
}

#define count(reason, family) count_at(sp(ck), (reason), (family))

// sp is &s->field through an opaque copy of s, for a helper's pointer
// argument: clang otherwise keeps a pointer it passes more than once in a
// register for the whole function, and runs out of registers.
#define sp(field)                                    \
	({                                           \
		__typeof__(s) __p = s;               \
		asm volatile("" : "+r"(__p));        \
		(void *)&__p->field;                 \
	})

// V is a verdict materialized where it is returned: clang otherwise keeps
// the constant most returns share in a register from the start of the
// function.
#define V(verdict)                                              \
	({                                                      \
		int __v;                                        \
		asm volatile("%0 = %1" : "=r"(__v) : "i"(verdict)); \
		__v;                                            \
	})

// copy_val copies a map value of n bytes (a multiple of 4) into scratch a
// word at a time, each load next to its store: copied as one block, clang
// loads everything first and runs out of registers, and a spill to the stack
// costs a speculation barrier.
#define copy_val(dst, src, n)                                                     \
	do {                                                                      \
		_Static_assert((n) % 4 == 0, "copy_val copies whole words");      \
		__u64 *__d = (__u64 *)(dst);                                       \
		const __u64 *__s = (const __u64 *)(src);                           \
		__u64 __v;                                                        \
		_Pragma("unroll") for (int __i = 0; __i < (n) / 8; __i++) {        \
			__v = __s[__i];                                            \
			asm volatile("" : "+r"(__v)::"memory");                    \
			__d[__i] = __v;                                            \
		}                                                                 \
		if ((n) % 8)                                                      \
			*((__u32 *)(dst) + (n) / 4 - 1) = *((const __u32 *)(src) + (n) / 4 - 1); \
	} while (0)

// Count a packet of an egress address. k must not be on the stack
// (ag_scratch: helpers' stack writes need PERFMON on some kernels).
static __always_inline void traffic(const struct addr_key *k, __u32 kind, struct __sk_buff *skb)
{
	struct traffic *t = bpf_map_lookup_elem(&egress_traffic, k);

	if (t) {
		t->packets[kind & (T_MAX - 1)] += 1;
		t->bytes[kind & (T_MAX - 1)] += skb->len; // read after the lookup: nothing held across it
	}
}

// Write field into the mark byte, the whole 32 bits at once: without the
// barrier clang narrows the masked update into a 1-byte store, and the
// verifier only accepts 4-byte writes to __sk_buff->mark.
static __always_inline void set_mark(struct __sk_buff *skb, struct egress_config *c, __u32 field)
{
	__u32 shift = c->mark_shift & 24;
	__u32 m = (skb->mark & ~(0xffu << shift)) | ((field & 0xffu) << shift);

	asm volatile("" : "+r"(m));
	skb->mark = m;
}

// ---- parsing ---------------------------------------------------------------

static __always_inline int ipv6_ext(__u8 nh)
{
	return nh == IPPROTO_HOPOPTS_ || nh == IPPROTO_ROUTING_ || nh == IPPROTO_FRAGMENT_ ||
	       nh == IPPROTO_AH_ || nh == IPPROTO_DSTOPTS_;
}

static __always_inline int icmp_error(__u8 proto, __u8 type)
{
	if (proto == IPPROTO_ICMP)
		return type == 3 || type == 11 || type == 12;
	return type >= 1 && type <= 4;
}

struct walk_ctx {
	struct __sk_buff *skb;
};

// One IPv6 extension header per call, state in scratch. A bpf_loop callback
// is verified once however many headers it walks.
static long ext_step(__u32 i, void *ctx)
{
	struct walk_ctx *wc = ctx;
	struct scratch *s = scr();
	struct flow *f;
	__u8 *b, nh;
	__u32 fo;

	if (!s)
		return 1;
	f = &s->f;
	b = s->eh;
	nh = s->w_nh;
	if (!ipv6_ext(nh)) {
		s->w_done = 1;
		return 1;
	}
	if (bpf_skb_load_bytes(wc->skb, s->w_off, b, 8) < 0)
		return 1; // w_done stays 0: not parsed
	s->w_nh = b[0];
	if (nh == IPPROTO_FRAGMENT_) {
		fo = (__u32)b[2] << 8 | b[3];
		if (fo & 0xfff8)
			f->frag = 2;
		else if (fo & 1)
			f->frag = 1;
		// Offset 0 without M is an atomic fragment: a whole datagram.
		f->frag_id = (__u32)b[4] << 24 | (__u32)b[5] << 16 | (__u32)b[6] << 8 | b[7];
		f->fproto = b[0];
		s->w_off += 8;
		if (f->frag == 2) {
			s->w_done = 1; // a later fragment has no further headers
			return 1;
		}
		return 0;
	}
	if (nh == IPPROTO_AH_)
		s->w_off += ((__u32)b[1] + 2) * 4;
	else
		s->w_off += ((__u32)b[1] + 1) * 8;
	return 0;
}

// The walk's own frame: bpf_loop takes the skb through a stack context,
// which, inlined, shared a stack slot with a later 4-byte key ("attempt to
// corrupt spilled pointer on stack").
static __noinline int walk_ext(struct __sk_buff *skb)
{
	struct walk_ctx wc = { .skb = skb };
	struct scratch *s = scr();

	if (!s)
		return 0;
	bpf_loop(IPV6_MAX_EXT, ext_step, &wc, 0);
	return s->w_done;
}

// The IP header at s->l3 (protocol s->proto), into s->hdr and s->f's
// addresses and protocol. Returns -1 when it isn't a readable IPv4 or IPv6
// header. Everything is read back from scratch after the load, so the
// caller's registers are all it keeps across it.
static __always_inline int parse_ip(struct __sk_buff *skb, struct scratch *s)
{
	__builtin_memset(&s->f, 0, sizeof(s->f));
	if (s->proto == ETH_P_IP_BE) {
		if (bpf_skb_load_bytes(skb, s->l3, sp(hdr), 20) < 0)
			return -1;
		if ((s->hdr[0] >> 4) != 4 || (s->hdr[0] & 0xf) < 5)
			return -1;
		if (((s->hdr[6] & 0x1f) | s->hdr[7]) != 0)
			s->f.frag = 2;
		else if (s->hdr[6] & 0x20)
			s->f.frag = 1;
		s->f.df = (s->hdr[6] & 0x40) != 0;
		s->f.frag_id = (__u32)s->hdr[4] << 8 | s->hdr[5];
		s->f.src.family = s->f.dst.family = AF_INET_;
		s->f.src.addr[0] = *(__u32 *)(s->hdr + 12);
		s->f.dst.addr[0] = *(__u32 *)(s->hdr + 16);
		s->f.proto = s->f.fproto = s->hdr[9];
		s->f.l4 = s->l3 + (s->hdr[0] & 0xf) * 4;
		return 0;
	}
	if (s->proto == ETH_P_IPV6_BE) {
		if (bpf_skb_load_bytes(skb, s->l3, sp(hdr), 40) < 0)
			return -1;
		if ((s->hdr[0] >> 4) != 6)
			return -1;
		s->f.src.family = s->f.dst.family = AF_INET6_;
		// Word by word: a memcpy's pointer is kept in a register for the
		// whole function.
#pragma unroll
		for (int i = 0; i < 4; i++) {
			s->f.src.addr[i] = *(__u32 *)(s->hdr + 8 + 4 * i);
			s->f.dst.addr[i] = *(__u32 *)(s->hdr + 24 + 4 * i);
		}
		s->f.proto = s->hdr[6];
		s->f.l4 = s->l3 + 40;
		return 0;
	}
	return -1;
}

// An ICMP error quotes the packet that caused it: one of this address's
// own, so the quoted source port is the slice's (a reply direction error),
// or a reply to it, so the quoted destination port is (a transit direction
// error). The quoted header's options or extension headers aren't walked:
// such an error finds no owner. The quoted ports at qoff into s->qp and
// s->f. Rare: its own frame, one per family (merged, the two loads' offsets
// become a path-dependent add, which the verifier refuses without
// CAP_PERFMON).
static __always_inline int quote_ports(struct __sk_buff *skb, struct scratch *s, __u32 qoff)
{
	if (bpf_skb_load_bytes(skb, qoff, s->qp, 8) < 0)
		return -1;
	if (s->qproto == IPPROTO_TCP || s->qproto == IPPROTO_UDP || s->qproto == IPPROTO_SCTP) {
		s->f.dport = (__u16)s->qp[0] << 8 | s->qp[1]; // quoted source: ours
		s->f.sport = (__u16)s->qp[2] << 8 | s->qp[3]; // quoted destination: ours, for transit
		s->f.ported = 1;
		s->f.proto = s->qproto;                       // the slice lookup is by port
	} else if (s->qproto == IPPROTO_ICMP || s->qproto == IPPROTO_ICMPV6_) {
		s->f.sport = s->f.dport = (__u16)s->qp[4] << 8 | s->qp[5];
		s->f.ported = 1;
	}
	return 0;
}

static __noinline int parse_quote4(struct __sk_buff *skb, struct scratch *s)
{

	if (bpf_skb_load_bytes(skb, s->f.l4 + 8, s->qh, 20) < 0)
		return -1;
	s->qproto = s->qh[9];
	return quote_ports(skb, s, s->f.l4 + 8 + (s->qh[0] & 0xf) * 4);
}

static __noinline int parse_quote6(struct __sk_buff *skb, struct scratch *s)
{

	if (bpf_skb_load_bytes(skb, s->f.l4 + 8, s->qh, 40) < 0)
		return -1;
	s->qproto = s->qh[6];
	return quote_ports(skb, s, s->f.l4 + 8 + 40);
}

// The rest after parse_ip: extension headers, then the ports (TCP, UDP,
// SCTP: the same first four bytes), an echo identifier, or an ICMP error's
// quoted ports. Returns -1 when the packet can't be read that far. A later
// fragment carries none: frag 2, ported 0.
static __always_inline int parse_l4(struct __sk_buff *skb, struct scratch *s)
{
	if (s->f.dst.family == AF_INET6_ && ipv6_ext(s->f.proto)) {
		s->w_off = s->f.l4;
		s->w_nh = s->f.proto;
		s->w_done = 0;
		if (!walk_ext(skb))
			return -1;
		s->f.proto = s->w_nh;
		s->f.l4 = s->w_off;
	}
	s->f.rproto = s->f.proto;
	if (s->f.frag == 2)
		return 0;
	if (s->f.proto != IPPROTO_TCP && s->f.proto != IPPROTO_UDP && s->f.proto != IPPROTO_SCTP &&
	    s->f.proto != IPPROTO_ICMP && s->f.proto != IPPROTO_ICMPV6_)
		return 0; // another protocol: only a PerPod address covers it
	// One 8-byte load for every protocol: loads of different lengths were
	// merged into one call with a path-dependent destination.
	if (bpf_skb_load_bytes(skb, s->f.l4, sp(l4b), 8) < 0)
		return -1;
	if (s->f.proto == IPPROTO_TCP || s->f.proto == IPPROTO_UDP || s->f.proto == IPPROTO_SCTP) {
		s->f.sport = (__u16)s->l4b[0] << 8 | s->l4b[1];
		s->f.dport = (__u16)s->l4b[2] << 8 | s->l4b[3];
		s->f.ported = 1;
		return 0;
	}
	if ((s->f.proto == IPPROTO_ICMP && (s->l4b[0] == 0 || s->l4b[0] == 8)) ||
	    (s->f.proto == IPPROTO_ICMPV6_ && (s->l4b[0] == 128 || s->l4b[0] == 129))) {
		// The echo identifier, which the NAT confined to the slice, is the
		// slice key both ways.
		s->f.sport = s->f.dport = (__u16)s->l4b[4] << 8 | s->l4b[5];
		s->f.ported = 1;
		return 0;
	}
	if (!icmp_error(s->f.proto, s->l4b[0]))
		return 0;
	s->f.err = 1;
	if (s->f.dst.family == AF_INET_)
		return parse_quote4(skb, s);
	return parse_quote6(skb, s);
}

// ---- owners ----------------------------------------------------------------

// The owner of port s->op_port on address s->ak (its entry in s->ac), in
// reserved then slices; 0 when none.
static __always_inline __u64 port_owner(struct scratch *s, __u8 proto)
{
	__u64 *o;

	__builtin_memset(&s->pk, 0, sizeof(s->pk));
	__builtin_memcpy(s->pk.addr, s->ak.addr, 16);
	s->pk.family = s->ak.family;
	s->pk.proto = proto;
	s->pk.port = s->op_port;
	if (s->ac.flags & AF_RESERVED) {
		o = bpf_map_lookup_elem(&reserved, sp(pk));
		if (o)
			return *o;
	}
	if (s->op_port < s->ac.base)
		return 0;
	__builtin_memset(&s->sk, 0, sizeof(s->sk));
	__builtin_memcpy(s->sk.addr, s->ak.addr, 16);
	s->sk.family = s->ak.family;
	s->sk.index = s->op_port >> (s->ac.shift & 15);
	o = bpf_map_lookup_elem(&slices, sp(sk));
	return o ? *o : 0;
}

// The owner of the packet on address s->ak (entry s->ac) by port s->op_port
// (the destination port for a reply, the source port for transit), as a
// value, never a pointer into one of two maps. A PerPod address has one
// owner for everything. A first fragment records its owner in frags (never
// the sender, so a forged first fragment authorises nothing); a later one
// takes it, or FRAG_MISS. Uses s->pk, s->sk, s->fk and s->fragv. Its own
// frame: it keeps its callers' registers free.
static __noinline __u64 owner_of(struct scratch *s)
{
	__u64 owner = 0, *o;

	if (s->ac.whole_owner)
		return s->ac.whole_owner;
	if (s->f.frag != 2) {
		if (s->f.ported)
			owner = port_owner(s, s->f.proto);
		if (s->f.frag == 0 || owner == 0)
			return owner;
	}
	__builtin_memset(&s->fk, 0, sizeof(s->fk));
	__builtin_memcpy(s->fk.src, s->f.src.addr, 16);
	__builtin_memcpy(s->fk.dst, s->f.dst.addr, 16);
	s->fk.id = s->f.frag_id;
	s->fk.family = s->f.dst.family;
	s->fk.proto = s->f.fproto;
	if (s->f.frag == 1) {
		s->fragv = owner;
		bpf_map_update_elem(&frags, sp(fk), sp(fragv), BPF_ANY);
		return s->fragv;
	}
	o = bpf_map_lookup_elem(&frags, sp(fk));
	return o ? *o : FRAG_MISS;
}

// A first fragment to a Service port of a shared address passes to the
// stack with no owner: recorded, so its later fragments, which carry no
// port, follow it (owner_of returns FRAG_SERVICE) instead of dropping as
// missing their first. Same key as owner_of.
static __noinline int record_service_frag(struct scratch *s)
{
	__builtin_memset(&s->fk, 0, sizeof(s->fk));
	__builtin_memcpy(s->fk.src, s->f.src.addr, 16);
	__builtin_memcpy(s->fk.dst, s->f.dst.addr, 16);
	s->fk.id = s->f.frag_id;
	s->fk.family = s->f.dst.family;
	s->fk.proto = s->f.fproto;
	s->fragv = FRAG_SERVICE;
	bpf_map_update_elem(&frags, sp(fk), sp(fragv), BPF_ANY);
	return 0;
}

// ---- tunnel key ------------------------------------------------------------

// Whether the tunnel key toward n is IPv6: the inner family when both
// ends have it, else the one they share.
static __always_inline __u32 key_v6(struct egress_config *c, struct scratch *s, const struct node *n)
{
	return !(s->f.dst.family == AF_INET_ && c->has_v4 && n->has_v4) && c->has_v6 && n->has_v6;
}

// The key's outer source: this node's underlay address of the family mask
// selects (all ones: IPv6), stored as the remote is. 0 leaves it to the
// route lookup.
static __always_inline void set_local(struct bpf_tunnel_key *k, const struct egress_config *c, __u32 mask)
{
	k->local_ipv6[0] = (c->self_v6[0] & mask) | (bpf_ntohl(c->self_v4) & ~mask);
	k->local_ipv6[1] = c->self_v6[1] & mask;
	k->local_ipv6[2] = c->self_v6[2] & mask;
	k->local_ipv6[3] = c->self_v6[3] & mask;
}

// Fill and set the tunnel key toward node n. The outer family is the inner
// family when both ends have it, else the one they share (D3).
// remote_ipv4 and remote_ipv6[0] share one word. Without CAP_PERFMON a
// family branch around the stores was merged by clang into a pointer whose
// offset depended on the path, which the verifier refuses; so every word
// is stored unconditionally, masked by the family (the mask behind a
// barrier, so clang can't rebuild the branch), and the family goes in as
// a scalar flag.
static __always_inline int set_key(struct __sk_buff *skb, struct egress_config *c,
				   struct scratch *s, const struct node *n)
{
	struct bpf_tunnel_key *k = &s->key;
	__u32 v6 = key_v6(c, s, n), mask, w1, w2, w3, w0;

	if (!v6 && !(c->has_v4 && n->has_v4))
		return -1; // no underlay family in common
	mask = 0 - v6;
	asm volatile("" : "+r"(mask));
	w0 = (n->v6[0] & mask) | (bpf_ntohl(n->v4) & ~mask); // IPv4 in host order
	w1 = n->v6[1] & mask;
	w2 = n->v6[2] & mask;
	w3 = n->v6[3] & mask;
	__builtin_memset(k, 0, sizeof(*k));
	k->tunnel_id = GENEVE_VNI;
	k->tunnel_ttl = 64;
	k->remote_ipv6[0] = w0;
	k->remote_ipv6[1] = w1;
	k->remote_ipv6[2] = w2;
	k->remote_ipv6[3] = w3;
	set_local(k, c, mask);
	return bpf_skb_set_tunnel_key(skb, k, sizeof(*k), (__u64)(v6 & 1) * BPF_F_TUNINFO_IPV6);
}

// ---- Packet Too Big (design 6.13) ------------------------------------------

static __always_inline __u16 csum_fold_(__s64 c)
{
	__u32 x = (__u32)c;

	x = (x & 0xffff) + (x >> 16);
	x = (x & 0xffff) + (x >> 16);
	return (__u16)~x;
}

// Rewrite the oversize IPv6 reply in skb into an ICMPv6 Packet Too Big from
// the egress address to its sender, quoting PTB6_QUOTE bytes, and send it
// back out the device it arrived on. Every size is a constant: the packet
// is larger than tun_mtu >= 1280.
static __always_inline int ptb6(struct __sk_buff *skb, struct egress_config *c, struct scratch *s)
{
	struct flow *f = &s->f;
	__u8 *ip = s->ip, *ic = s->icmp, *ps = s->ps;
	__u32 mtu = s->ptb_mtu, plen = 8 + PTB6_QUOTE;
	__s64 sum;
	__u16 cs;

	__builtin_memset(ip, 0, 40);
	ip[0] = 0x60;
	ip[4] = plen >> 8;
	ip[5] = plen & 0xff;
	ip[6] = IPPROTO_ICMPV6_;
	ip[7] = 64;
	__builtin_memcpy(ip + 8, f->dst.addr, 16);
	__builtin_memcpy(ip + 24, f->src.addr, 16);
	__builtin_memset(ps, 0, 40);
	__builtin_memcpy(ps, ip + 8, 32);
	ps[34] = plen >> 8;
	ps[35] = plen & 0xff;
	ps[39] = IPPROTO_ICMPV6_;
	ic[0] = 2; // Packet Too Big
	ic[1] = 0;
	ic[2] = 0;
	ic[3] = 0;
	ic[4] = mtu >> 24;
	ic[5] = mtu >> 16;
	ic[6] = mtu >> 8;
	ic[7] = mtu;
	sum = bpf_csum_diff(0, 0, (__be32 *)s->q, 512, 0);
	if (sum >= 0)
		sum = bpf_csum_diff(0, 0, (__be32 *)(s->q + 512), 512, sum);
	if (sum >= 0)
		sum = bpf_csum_diff(0, 0, (__be32 *)(s->q + 1024), PTB6_QUOTE - 1024, sum);
	if (sum >= 0)
		sum = bpf_csum_diff(0, 0, (__be32 *)ps, 40, sum);
	if (sum >= 0)
		sum = bpf_csum_diff(0, 0, (__be32 *)ic, 8, sum);
	if (sum < 0)
		goto fail;
	cs = csum_fold_(sum);
	__builtin_memcpy(ic + 2, &cs, 2);
	// Keep the Ethernet header and the quote, then make room in front for
	// the new headers: [eth][ip6][icmp6][quote].
	if (bpf_skb_change_tail(skb, ETH_HLEN + PTB6_QUOTE, 0) < 0 ||
	    bpf_skb_change_head(skb, 48, 0) < 0)
		goto fail;
	if (bpf_skb_store_bytes(skb, 0, s->eth, ETH_HLEN, 0) < 0 ||
	    bpf_skb_store_bytes(skb, ETH_HLEN, ip, 40, 0) < 0 ||
	    bpf_skb_store_bytes(skb, ETH_HLEN + 40, ic, 8, 0) < 0)
		goto fail;
	count(R_PTB_SENT, AF_INET6_);
	return bpf_redirect(s->ptb_if, 0);
fail:
	count(R_PTB_FAILED, AF_INET6_);
	return V(TCX_DROP);
}

// The IPv4 counterpart: destination unreachable, fragmentation needed, with
// the next-hop MTU, quoting PTB4_QUOTE bytes (RFC 1812 4.3.2.3).
static __always_inline int ptb4(struct __sk_buff *skb, struct egress_config *c, struct scratch *s)
{
	struct flow *f = &s->f;
	__u8 *ip = s->ip, *ic = s->icmp;
	__u32 mtu = s->ptb_mtu, tot = 20 + 8 + PTB4_QUOTE;
	__s64 sum;
	__u16 cs;

	__builtin_memset(ip, 0, 20);
	ip[0] = 0x45;
	ip[2] = tot >> 8;
	ip[3] = tot & 0xff;
	ip[8] = 64;
	ip[9] = IPPROTO_ICMP;
	__builtin_memcpy(ip + 12, &f->dst.addr[0], 4);
	__builtin_memcpy(ip + 16, &f->src.addr[0], 4);
	sum = bpf_csum_diff(0, 0, (__be32 *)ip, 20, 0);
	if (sum < 0)
		goto fail;
	cs = csum_fold_(sum);
	__builtin_memcpy(ip + 10, &cs, 2);
	ic[0] = 3; // destination unreachable
	ic[1] = 4; // fragmentation needed
	ic[2] = 0;
	ic[3] = 0;
	ic[4] = 0;
	ic[5] = 0;
	ic[6] = mtu >> 8;
	ic[7] = mtu;
	sum = bpf_csum_diff(0, 0, (__be32 *)s->q, 512, 0);
	if (sum >= 0)
		sum = bpf_csum_diff(0, 0, (__be32 *)(s->q + 512), PTB4_QUOTE - 512, sum);
	if (sum >= 0)
		sum = bpf_csum_diff(0, 0, (__be32 *)ic, 8, sum);
	if (sum < 0)
		goto fail;
	cs = csum_fold_(sum);
	__builtin_memcpy(ic + 2, &cs, 2);
	if (bpf_skb_change_tail(skb, ETH_HLEN + PTB4_QUOTE, 0) < 0 ||
	    bpf_skb_change_head(skb, 28, 0) < 0)
		goto fail;
	if (bpf_skb_store_bytes(skb, 0, s->eth, ETH_HLEN, 0) < 0 ||
	    bpf_skb_store_bytes(skb, ETH_HLEN, ip, 20, 0) < 0 ||
	    bpf_skb_store_bytes(skb, ETH_HLEN + 20, ic, 8, 0) < 0)
		goto fail;
	count(R_PTB_SENT, AF_INET_);
	return bpf_redirect(s->ptb_if, 0);
fail:
	count(R_PTB_FAILED, AF_INET_);
	return V(TCX_DROP);
}

// Errors are rate-limited (RFC 4443 2.4(f), RFC 1812 4.3.2.8), on each CPU:
// PTB_GAP_NS apart on average, with a burst of PTB_BURST, so one flow's
// retransmits can't starve another's first error. The packets refused are
// dropped; their senders retransmit.
static __always_inline int ptb_allowed(void)
{
	__u32 z = 0;
	struct ptb_budget *b = bpf_map_lookup_elem(&ptb_budgets, &z);
	__u64 now = bpf_ktime_get_ns(), next;

	if (!b)
		return 0;
	next = b->next_ns;
	if (next < now)
		next = now;
	if (next - now >= PTB_BURST * PTB_GAP_NS)
		return 0;
	b->next_ns = next + PTB_GAP_NS;
	return 1;
}

// The PTB is built on an Ethernet uplink's frame: its Ethernet header goes
// back with the MAC addresses swapped. On an IPv4 underlay the outer packet
// is fragmented instead (outer IPv4 leaves without DF), so only an IPv6
// outer is too big. GSO packets are segmented to gso_size later.
static __always_inline int send_ptb(struct __sk_buff *skb, struct egress_config *c, struct scratch *s)
{
	__u8 *e = s->eth, t;
	int i;

	if (!ptb_allowed()) {
		count(R_PTB_LIMITED, s->f.dst.family);
		return V(TCX_DROP);
	}
	s->ptb_mtu = c->tun_mtu;
	s->ptb_if = skb->ifindex;
	if (bpf_skb_load_bytes(skb, 0, s->eth, ETH_HLEN) < 0 ||
	    bpf_skb_load_bytes(skb, ETH_HLEN, s->q, PTB6_QUOTE) < 0) {
		count(R_PTB_FAILED, s->f.dst.family);
		return V(TCX_DROP);
	}
	for (i = 0; i < 6; i++) {
		t = e[i];
		e[i] = e[6 + i];
		e[6 + i] = t;
	}
	if (s->f.dst.family == AF_INET6_)
		return ptb6(skb, c, s);
	return ptb4(skb, c, s);
}

// to_cluster reports whether a cluster network holds f's destination. The
// lookup key is built in scratch, in buffers pl_pod_tag leaves unused (eth,
// ip).
static __always_inline int to_cluster(struct scratch *s)
{
	struct flow *f = &s->f;

	if (f->dst.family == AF_INET_) {
		struct lpm4 *k = (struct lpm4 *)s->eth;

		k->prefixlen = 32;
		k->addr = f->dst.addr[0];
		return bpf_map_lookup_elem(&cluster4, k) != 0;
	}
	struct lpm6 *k = (struct lpm6 *)s->ip;

	k->prefixlen = 128;
	__builtin_memcpy(k->addr, f->dst.addr, 16);
	return bpf_map_lookup_elem(&cluster6, k) != 0;
}

// to_broadcast reports whether f's destination is one of this node's IPv4
// directed broadcasts, which transit must not be sent to. (A pod's own
// packet to one never reaches pl_pod_out: the kernel delivers it locally.)
static __always_inline int to_broadcast(struct scratch *s)
{
	return s->f.dst.family == AF_INET_ && bpf_map_lookup_elem(&bcast4, &s->f.dst.addr[0]) != 0;
}

static __always_inline int forward(struct __sk_buff *skb, struct scratch *s, __u32 table)
{
	struct bpf_fib_lookup *fib = &s->fib;
	struct bpf_redir_neigh *nh = &s->nh;
	struct flow *f = &s->f;
	long r;

	__builtin_memset(fib, 0, sizeof(*fib));
	__builtin_memset(nh, 0, sizeof(*nh));
	fib->ifindex = skb->ifindex;
	fib->tbid = table;
	fib->family = f->dst.family;
	fib->l4_protocol = f->proto;
	if (f->dst.family == AF_INET_) {
		fib->ipv4_src = f->src.addr[0];
		fib->ipv4_dst = f->dst.addr[0];
	} else {
		__builtin_memcpy(fib->ipv6_src, f->src.addr, 16);
		__builtin_memcpy(fib->ipv6_dst, f->dst.addr, 16);
	}
	r = bpf_fib_lookup(skb, fib, sizeof(*fib),
			   BPF_FIB_LOOKUP_DIRECT | BPF_FIB_LOOKUP_TBID | BPF_FIB_LOOKUP_SKIP_NEIGH);
	if (r != BPF_FIB_LKUP_RET_SUCCESS) {
		// Too big for the device the route leaves (an IPv4 packet without
		// DF: one with DF was answered with an error before): the kernel
		// would fragment it, BPF can't.
		count(r == BPF_FIB_LKUP_RET_FRAG_NEEDED ? R_TOO_BIG : R_NO_ROUTE, f->dst.family);
		return V(TCX_DROP);
	}
	// The lookup leaves the gateway, or the destination itself on-link, in
	// the destination field.
	nh->nh_family = fib->family;
	if (fib->family == AF_INET_)
		nh->ipv4_nh = fib->ipv4_dst;
	else
		__builtin_memcpy(nh->ipv6_nh, fib->ipv6_dst, 16);
	return bpf_redirect_neigh(fib->ifindex, nh, sizeof(*nh), 0);
}

#include "podstage.h"

// ---- uplink ----------------------------------------------------------------

// In-band VLAN tags ([TCI][encapsulated ethertype] each; the outer tag may
// be in skb metadata): s->l3 and s->proto move past them. -1 when there are
// more than MAX_VLAN_TAGS or they can't be read: the guard decides what it
// can't read. Rare, so off the fast path.
static __noinline int skip_vlan(struct __sk_buff *skb, struct scratch *s)
{
	__u32 tags = skb->vlan_present ? 1 : 0;

#pragma unroll
	for (int i = 0; i < MAX_VLAN_TAGS; i++) {
		if (s->proto != ETH_P_8021Q_BE && s->proto != ETH_P_8021AD_BE)
			break;
		if (tags >= MAX_VLAN_TAGS || bpf_skb_load_bytes(skb, s->l3, s->l4b, 4) < 0)
			return -1;
		s->proto = (__be16)((__u16)s->l4b[3] << 8 | s->l4b[2]);
		s->l3 += 4;
		tags++;
	}
	return 0;
}

// An oversize reply the tunnel can't carry: answered with PTB (design
// 6.13). Rare and rate limited, so off the fast path.
static __noinline int uplink_ptb(struct __sk_buff *skb, struct scratch *s)
{
	struct egress_config *c = config();

	if (!c)
		return V(TCX_DROP);
	return send_ptb(skb, c, s);
}

// A packet to an egress address this node holds (s->f parsed, s->ac its
// entry): to the node owning its port slice, through the tunnel, or on to
// the stack with the direct-path mark when that is this node.
static __noinline int uplink_held(struct __sk_buff *skb, struct scratch *s)
{
	struct egress_config *c;
	struct pool_if *pif;
	struct node *n;

	if (parse_l4(skb, s) < 0) {
		count(R_MALFORMED, s->f.dst.family);
		return V(TCX_DROP);
	}
	// Neighbour discovery behind extension headers: only the walk finds it. An
	// address this node doesn't hold has nothing to answer, so that drop stands.
	if (s->f.dst.family == AF_INET6_ && s->f.rproto == IPPROTO_ICMPV6_ && s->f.frag != 2 &&
	    s->l4b[0] >= 133 && s->l4b[0] <= 137)
		return V(TCX_NEXT);
	if ((s->ac.flags & AF_SERVICE_PORTS) && s->f.ported && s->f.frag != 2 && !s->ac.whole_owner &&
	    (s->f.proto == IPPROTO_TCP || s->f.proto == IPPROTO_UDP || s->f.proto == IPPROTO_SCTP)) {
		struct port_key *pk = &s->pk;

		__builtin_memset(pk, 0, sizeof(*pk));
		__builtin_memcpy(pk->addr, s->f.dst.addr, 16);
		pk->family = s->f.dst.family;
		pk->proto = s->f.proto;
		pk->port = s->f.dport;
		if (bpf_map_lookup_elem(&svc_ports, pk)) {
			if (s->f.frag == 1)
				record_service_frag(s);
			count(R_SERVICE_PORT, s->f.dst.family);
			return V(TCX_NEXT);
		}
	}
	__builtin_memcpy(&s->ak, &s->f.dst, sizeof(s->ak));
	s->op_port = s->f.dport;
	s->owner = owner_of(s);
	if (s->owner == FRAG_MISS) {
		count(R_FRAG_MISSING, s->f.dst.family);
		return V(TCX_DROP);
	}
	if (s->owner == FRAG_SERVICE) {
		// A later fragment of a datagram to a Service port: after its
		// first, to the stack.
		count(R_SERVICE_PORT, s->f.dst.family);
		return V(TCX_NEXT);
	}
	if (s->owner == 0) {
		count(R_NO_OWNER, s->f.dst.family);
		return V(TCX_DROP);
	}
	c = config();
	if (!c)
		return V(TCX_DROP);
	if (s->owner == c->self) {
		if (c->ebpf_stage)
			return pod_reply(skb, s);
		// The D32 chain admits only established and related packets. The
		// direct-path mark routes the reverse path check through the pool
		// interface's table under strict rp_filter.
		s->ifindex = skb->ifindex;
		pif = bpf_map_lookup_elem(&pool_ifs, &s->ifindex);
		if (pif && pif->n <= DIRECT_MAX) {
			s->fval = REPLY_FLAG + 1 + pif->n;
			c = config();
			if (c)
				set_mark(skb, c, (__u32)s->fval);
		}
		count(R_OWNER_LOCAL, s->f.dst.family);
		traffic(sp(f.dst), T_RETURN_POD, skb);
		return V(TCX_NEXT);
	}
	n = bpf_map_lookup_elem(&nodes, sp(owner));
	if (!n) {
		count(R_NO_NODE, s->f.dst.family);
		return V(TCX_DROP);
	}
	copy_val(&s->nd, n, sizeof(s->nd));
	c = config();
	if (!c)
		return V(TCX_DROP);
	// The PTB is built on an untagged Ethernet frame (an in-band tag would
	// move the quote).
	if (s->l3 == ETH_HLEN && key_v6(c, s, &s->nd) && c->tun_mtu >= PTB_MIN_MTU &&
	    !skb->gso_size && skb->len > s->l3 + c->tun_mtu) {
		// An IPv4 reply without DF: its sender didn't ask to learn the
		// path MTU and won't act on frag-needed, and it can't cross the
		// IPv6 underlay whole.
		if (s->f.dst.family == AF_INET_ && !s->f.df) {
			count(R_TOO_BIG, AF_INET_);
			return V(TCX_DROP);
		}
		return uplink_ptb(skb, s);
	}
	// Out through the tunnel without the VLAN tags: on L3 Geneve the
	// redirect strips only the Ethernet header.
#pragma unroll
	for (int i = 0; i < MAX_VLAN_TAGS; i++) {
		if (!skb->vlan_present && skb->protocol != ETH_P_8021Q_BE && skb->protocol != ETH_P_8021AD_BE)
			break;
		if (bpf_skb_vlan_pop(skb) < 0) {
			count(R_MALFORMED, s->f.dst.family);
			return V(TCX_DROP);
		}
	}
	c = config();
	if (!c || set_key(skb, c, s, &s->nd) < 0) {
		count(R_NO_NODE, s->f.dst.family);
		return V(TCX_DROP);
	}
	c = config();
	if (!c)
		return V(TCX_DROP);
	if (s->l3 && c->l2 && bpf_skb_store_bytes(skb, 0, s->nd.mac, 6, 0) < 0) {
		count(R_MALFORMED, s->f.dst.family);
		return V(TCX_DROP);
	}
	count(R_TO_TUNNEL, s->f.dst.family);
	traffic(sp(f.dst), T_RETURN_ANNOUNCER, skb);
	c = config();
	if (!c)
		return V(TCX_DROP);
	return bpf_redirect(c->tun_ifindex, 0);
}

// pl_announce on an uplink. l3 is where the network header starts: ETH_HLEN
// on Ethernet links (the outer VLAN tag is already in skb metadata; an
// inner one is in-band), 0 on links without a link-layer header. Every
// packet on the uplink comes here; only those to an egress address go on.
static __always_inline int uplink(struct __sk_buff *skb, __u32 l3)
{
	struct scratch *s = scr();
	struct addr_entry *ac;

	if (!s)
		return V(TCX_NEXT);
	s->l3 = l3;
	s->proto = skb->protocol;
	if (l3 && (s->proto == ETH_P_8021Q_BE || s->proto == ETH_P_8021AD_BE) && skip_vlan(skb, s) < 0)
		return V(TCX_NEXT);
	if (parse_ip(skb, s) < 0)
		return V(TCX_NEXT);
	// Neighbour discovery (RS, RA, NS, NA, Redirect) is never ours.
	if (s->f.dst.family == AF_INET6_ && s->f.proto == IPPROTO_ICMPV6_) {
		if (bpf_skb_load_bytes(skb, s->f.l4, sp(l4b), 1) < 0)
			return V(TCX_NEXT);
		if (s->l4b[0] >= 133 && s->l4b[0] <= 137)
			return V(TCX_NEXT);
	}
	ac = bpf_map_lookup_elem(&addr_cfg, sp(f.dst));
	if (!ac)
		return V(TCX_NEXT); // the fast path: not an egress address
	copy_val(&s->ac, ac, sizeof(s->ac));
	if (!(s->ac.flags & AF_HELD)) {
		count(R_NOT_ANNOUNCER, s->f.dst.family);
		return V(TCX_DROP);
	}
	return uplink_held(skb, s);
}

SEC("tcx/ingress")
int pl_announce_eth(struct __sk_buff *skb)
{
	return uplink(skb, ETH_HLEN);
}

SEC("tcx/ingress")
int pl_announce_l3(struct __sk_buff *skb)
{
	return uplink(skb, 0);
}

// ---- purelb-eg0 ------------------------------------------------------------

// Decrement the IPv4 TTL or IPv6 hop limit of transit (a forwarding hop),
// through helpers. Returns -1 when it would expire.
static __always_inline int dec_hop(struct __sk_buff *skb, struct scratch *s)
{
	if (s->f.dst.family == AF_INET_) {
		if (s->hdr[8] <= 1)
			return -1;
		s->hop = s->hdr[8] - 1;
		if (bpf_l3_csum_replace(skb, s->l3 + 10, bpf_htons((__u16)s->hdr[8] << 8 | s->hdr[9]),
					bpf_htons((__u16)s->hop << 8 | s->hdr[9]), 2) < 0)
			return -1;
		return bpf_skb_store_bytes(skb, s->l3 + 8, &s->hop, 1, 0) < 0 ? -1 : 0;
	}
	if (s->hdr[7] <= 1)
		return -1;
	s->hop = s->hdr[7] - 1;
	return bpf_skb_store_bytes(skb, s->l3 + 7, &s->hop, 1, 0) < 0 ? -1 : 0;
}

// Send transit out the address's pool interface: a FIB lookup in its table,
// then bpf_redirect_neigh to the next hop it found.
// is_probe reports whether the inner packet is a peer probe: UDP to
// PROBE_PORT from the address the tunnel packet came from. Transit and
// replies never qualify: one end of theirs is always an egress address.
static __always_inline int is_probe(const struct scratch *s)
{
	const struct flow *f = &s->f;

	return f->proto == IPPROTO_UDP && f->ported && !f->frag && f->dport == PROBE_PORT &&
	       f->src.family == (s->uk.v6 ? AF_INET6_ : AF_INET_) &&
	       f->src.addr[0] == s->uk.addr[0] && f->src.addr[1] == s->uk.addr[1] &&
	       f->src.addr[2] == s->uk.addr[2] && f->src.addr[3] == s->uk.addr[3];
}

// probe answers a peer probe: a request goes back to its sender through
// the tunnel, its addresses swapped and its type now reply; a reply
// records when the peer answered.
static __always_inline int probe(struct __sk_buff *skb, struct egress_config *c, struct scratch *s, __u32 l3)
{
	struct bpf_tunnel_key *k = &s->key;
	struct underlay_key *uk = &s->uk;
	__u32 off = s->f.l4 + 8, v6 = uk->v6, mask;

	if (bpf_skb_load_bytes(skb, off, s->l4b, 8) < 0 || s->l4b[0] != 'P' || s->l4b[1] != 'L' ||
	    s->l4b[2] != 'P' || s->l4b[3] != 'B') {
		count(R_MALFORMED, s->f.dst.family);
		return V(TCX_DROP);
	}
	if (s->l4b[4] == PROBE_REPLY) {
		// In the scratch map, not on the stack (design 6.6, rule 2).
		s->owner = bpf_ktime_get_ns();
		bpf_map_update_elem(&peer_seen, uk, &s->owner, BPF_ANY);
		count(R_PROBE_REPLY, s->f.dst.family);
		return V(TCX_DROP);
	}
	if (s->l4b[4] != PROBE_REQ) {
		count(R_MALFORMED, s->f.dst.family);
		return V(TCX_DROP);
	}
	// The type byte leads its 16-bit word: fix the UDP checksum (left 0
	// when the IPv4 sender sent none).
	if (bpf_l4_csum_replace(skb, s->f.l4 + 6, bpf_htons(PROBE_REQ << 8), bpf_htons(PROBE_REPLY << 8),
				2 | BPF_F_MARK_MANGLED_0) < 0)
		return V(TCX_DROP);
	s->l4b[4] = PROBE_REPLY;
	if (bpf_skb_store_bytes(skb, off + 4, &s->l4b[4], 1, 0) < 0)
		return V(TCX_DROP);
	// L2: from this node's tunnel MAC; the sender's geneve drops a frame
	// carrying its own as the source.
	if (c->l2 && bpf_skb_store_bytes(skb, 6, c->tun_mac, 6, 0) < 0)
		return V(TCX_DROP);
	// From the peer to the sender, as is_probe wants at the sender. A swap
	// leaves the IPv4 header and UDP pseudo header sums as they were.
	if (s->f.dst.family == AF_INET_) {
		if (bpf_skb_store_bytes(skb, l3 + 12, &s->f.dst.addr[0], 4, 0) < 0 ||
		    bpf_skb_store_bytes(skb, l3 + 16, &s->f.src.addr[0], 4, 0) < 0)
			return V(TCX_DROP);
	} else if (bpf_skb_store_bytes(skb, l3 + 8, sp(f.dst.addr), 16, 0) < 0 ||
		   bpf_skb_store_bytes(skb, l3 + 24, sp(f.src.addr), 16, 0) < 0) {
		return V(TCX_DROP);
	}
	// Back the way it came: the sender's underlay address, both families
	// stored unconditionally (see set_key).
	mask = 0 - v6;
	asm volatile("" : "+r"(mask));
	__builtin_memset(k, 0, sizeof(*k));
	k->tunnel_id = GENEVE_VNI;
	k->tunnel_ttl = 64;
	k->remote_ipv6[0] = (uk->addr[0] & mask) | (bpf_ntohl(uk->addr[0]) & ~mask);
	k->remote_ipv6[1] = uk->addr[1] & mask;
	k->remote_ipv6[2] = uk->addr[2] & mask;
	k->remote_ipv6[3] = uk->addr[3] & mask;
	set_local(k, c, mask);
	if (bpf_skb_set_tunnel_key(skb, k, sizeof(*k), (__u64)(v6 & 1) * BPF_F_TUNINFO_IPV6) < 0)
		return V(TCX_DROP);
	count(R_PROBE_REFLECTED, s->f.dst.family);
	return bpf_redirect(c->tun_ifindex, 0);
}

// Transit from s->fval (the sending node) whose inner source is an egress
// address this node holds (s->ac): its port must lie in the sender's slice
// or reserved port; then out the address's pool interface.
static __noinline int tun_transit(struct __sk_buff *skb, struct scratch *s)
{
	struct egress_config *c;

	__builtin_memcpy(&s->ak, &s->f.src, sizeof(s->ak));
	s->op_port = s->f.sport;
	s->owner = owner_of(s);
	if (s->owner == FRAG_MISS) {
		count(R_FRAG_MISSING, s->f.dst.family);
		return V(TCX_DROP);
	}
	if (s->owner == 0 || s->owner != s->fval) {
		count(R_FORGED_INNER, s->f.dst.family);
		return V(TCX_DROP);
	}
	if (dec_hop(skb, s) < 0) {
		count(R_TTL_EXPIRED, s->f.dst.family);
		return V(TCX_DROP);
	}
	if (to_broadcast(s)) {
		count(R_BROADCAST, s->f.dst.family);
		return V(TCX_DROP);
	}
	c = config();
	if (!c)
		return V(TCX_DROP);
	if (!c->l2) {
		// bpf_redirect_neigh drops an skb without an Ethernet header.
		if (bpf_skb_change_head(skb, ETH_HLEN, 0) < 0)
			return V(TCX_DROP);
		__builtin_memset(s->eth, 0, ETH_HLEN);
		s->eth[12] = (__u8)(s->proto & 0xff);
		s->eth[13] = (__u8)(s->proto >> 8);
		if (bpf_skb_store_bytes(skb, 0, s->eth, ETH_HLEN, 0) < 0)
			return V(TCX_DROP);
	}
	count(R_TRANSIT, s->f.dst.family);
	traffic(sp(f.src), T_OUT_ANNOUNCER, skb);
	return forward(skb, s, s->ac.table);
}

// The probe's own frame: rare.
static __noinline int tun_probe(struct __sk_buff *skb, struct scratch *s)
{
	struct egress_config *c = config();

	if (!c)
		return V(TCX_DROP);
	return probe(skb, c, s, s->l3);
}

// The node a tunnel packet came from, by its outer source, into s->fval
// (held across the map lookups after it); -1 when it isn't a node: only
// nodes may send tunnel traffic. The underlay family can differ from the
// inner one; the helper refuses the wrong family.
static __noinline int tun_sender(struct __sk_buff *skb, struct scratch *s)
{
	__u64 *sender;

	// Zeroed word by word (it is a hash key: v6's padding too).
	s->uk.addr[0] = 0;
	s->uk.addr[1] = 0;
	s->uk.addr[2] = 0;
	s->uk.addr[3] = 0;
	*(__u32 *)&s->uk.v6 = 0;
	if (bpf_skb_get_tunnel_key(skb, sp(key), sizeof(s->key), 0) == 0 && s->key.remote_ipv4) {
		s->uk.addr[0] = bpf_htonl(s->key.remote_ipv4);
	} else if (bpf_skb_get_tunnel_key(skb, sp(key), sizeof(s->key), BPF_F_TUNINFO_IPV6) == 0) {
		s->uk.addr[0] = s->key.remote_ipv6[0];
		s->uk.addr[1] = s->key.remote_ipv6[1];
		s->uk.addr[2] = s->key.remote_ipv6[2];
		s->uk.addr[3] = s->key.remote_ipv6[3];
		s->uk.v6 = 1;
	}
	sender = bpf_map_lookup_elem(&node_by_underlay, sp(uk));
	if (!sender)
		return -1;
	s->fval = *sender;
	return 0;
}

SEC("tcx/ingress")
int pl_announce_tun(struct __sk_buff *skb)
{
	struct egress_config *c;
	struct scratch *s;
	struct addr_entry *ac;

	s = scr();
	if (!s)
		return V(TCX_DROP);
	if (tun_sender(skb, s) < 0) {
		count(R_FORGED_TUNNEL, s->uk.v6 ? AF_INET6_ : AF_INET_);
		return V(TCX_DROP);
	}
	s->proto = skb->protocol;
	s->l3 = 0;
	c = config();
	if (!c)
		return V(TCX_DROP);
	if (c->l2) {
		// The relayed frame carries the uplink's MAC: as PACKET_OTHERHOST
		// the stack would drop it.
		if (bpf_skb_load_bytes(skb, 12, s->l4b, 2) < 0)
			return V(TCX_DROP);
		c = config();
		if (!c || bpf_skb_store_bytes(skb, 0, c->tun_mac, 6, 0) < 0)
			return V(TCX_DROP);
		bpf_skb_change_type(skb, PACKET_HOST);
		s->proto = (__be16)((__u16)s->l4b[1] << 8 | s->l4b[0]);
		s->l3 = ETH_HLEN;
	}
	if (parse_ip(skb, s) < 0 || parse_l4(skb, s) < 0) {
		count(R_FORGED_INNER_DST, s->f.dst.family);
		return V(TCX_DROP);
	}
	if (is_probe(s))
		return tun_probe(skb, s);

	// Transit: the inner source is an egress address this node holds.
	ac = bpf_map_lookup_elem(&addr_cfg, sp(f.src));
	if (ac && (ac->flags & AF_HELD)) {
		copy_val(&s->ac, ac, sizeof(s->ac));
		return tun_transit(skb, s);
	}

	// A reply for a pod on this node: the slice must be ours.
	ac = bpf_map_lookup_elem(&addr_cfg, sp(f.dst));
	if (ac) {
		copy_val(&s->ac, ac, sizeof(s->ac));
		__builtin_memcpy(&s->ak, &s->f.dst, sizeof(s->ak));
		s->op_port = s->f.dport;
		s->owner = owner_of(s);
		if (s->owner == FRAG_MISS) {
			count(R_FRAG_MISSING, s->f.dst.family);
			return V(TCX_DROP);
		}
		c = config();
		if (!c)
			return V(TCX_DROP);
		if (s->owner == c->self) {
			if (c->ebpf_stage)
				return pod_reply(skb, s);
			set_mark(skb, c, REPLY_FLAG);
			count(R_REPLY_LOCAL, s->f.dst.family);
			traffic(sp(f.dst), T_RETURN_POD, skb);
			return V(TCX_NEXT);
		}
	}
	count(R_FORGED_INNER_DST, s->f.dst.family);
	return V(TCX_DROP);
}

// ---- pod devices -------------------------------------------------------------

// An IPv6 source a pod may use without owning it: link-local or
// unspecified, for neighbour discovery and multicast listener reports
// (ICMPv6 130-137 and 143) only. Those never leave the link: passed,
// neither held nor tagged. Anything else from another source is dropped.
static __noinline int pod_tag_nd(struct __sk_buff *skb, struct scratch *s)
{
	__u32 a0;

	a0 = bpf_ntohl(s->f.src.addr[0]);
	if (((a0 & 0xffc00000) == 0xfe800000 ||
	     (s->f.src.addr[0] | s->f.src.addr[1] | s->f.src.addr[2] | s->f.src.addr[3]) == 0) &&
	    parse_l4(skb, s) == 0 && s->f.proto == IPPROTO_ICMPV6_ && s->f.frag != 2 &&
	    ((s->l4b[0] >= 130 && s->l4b[0] <= 137) || s->l4b[0] == 143))
		return V(TCX_NEXT);
	count(R_SOURCE_CHECK, AF_INET6_);
	return V(TCX_DROP);
}

SEC("tcx/ingress")
int pl_pod_tag(struct __sk_buff *skb)
{
	struct egress_config *c;
	struct scratch *s;
	struct pod_dev *pd;

	if (skb->protocol != ETH_P_IP_BE && skb->protocol != ETH_P_IPV6_BE)
		return V(TCX_NEXT); // ARP and the rest: no address to check
	s = scr();
	if (!s)
		return V(TCX_NEXT);
	s->ifindex = skb->ifindex; // the key in scratch, as in uplink()
	pd = bpf_map_lookup_elem(&pod_devs, sp(ifindex));
	if (!pd)
		return V(TCX_NEXT); // not (yet) a known pod
	copy_val(&s->pd, pd, sizeof(s->pd));
	s->l3 = ETH_HLEN;
	s->proto = skb->protocol;
	if (parse_ip(skb, s) < 0)
		return V(TCX_NEXT); // the stack drops what it can't parse
	if (s->f.src.family == AF_INET_) {
		if (!s->pd.has_v4 || s->f.src.addr[0] != s->pd.v4) {
			count(R_SOURCE_CHECK, AF_INET_);
			return V(TCX_DROP);
		}
	} else if (!s->pd.has_v6 || s->f.src.addr[0] != s->pd.v6[0] || s->f.src.addr[1] != s->pd.v6[1] ||
		   s->f.src.addr[2] != s->pd.v6[2] || s->f.src.addr[3] != s->pd.v6[3]) {
		return pod_tag_nd(skb, s);
	}
	if (s->pd.hold && !to_cluster(s)) {
		count(R_FAIL_CLOSED, s->f.src.family);
		return V(TCX_DROP);
	}
	c = config();
	if (!c)
		return V(TCX_NEXT);
	// The eBPF stage classifies on its own: the mark would only reach the CNI.
	if (c->ebpf_stage)
		return tag_stage(skb, s);
	if (s->pd.pod_set)
		set_mark(skb, c, s->pd.pod_set);
	return V(TCX_NEXT);
}

// ---- steering ----------------------------------------------------------------

SEC("tcx/egress")
int pl_steer(struct __sk_buff *skb)
{
	struct egress_config *c;
	struct scratch *s;
	struct holders *st;
	struct node *n;
	__u32 idx;

	s = scr();
	c = config();
	if (!s || !c)
		return V(TCX_NEXT);
	s->f.dst.family = skb->protocol == ETH_P_IPV6_BE ? AF_INET6_ : AF_INET_; // set_key picks the outer family from it
	s->ifindex = (skb->mark >> (c->mark_shift & 24)) & 0xff; // the key in scratch, as in uplink()
	// No slot (or a reply pl_announce already keyed, or a reflected probe):
	// never overwrite a key, but mark it the datapath's (tun_out).
	if (s->ifindex == 0 || (s->ifindex & REPLY_FLAG)) {
		set_mark(skb, c, TUNNEL_FIELD);
		return V(TCX_NEXT);
	}
	// bpf_get_hash_recalc is the flow hash ip_fragment copies to every
	// fragment, so a datagram's fragments reach the same holder.
	s->fval = bpf_get_hash_recalc(skb);
	st = bpf_map_lookup_elem(&steer, &s->ifindex);
	if (!st || st->n == 0 || st->n > MAX_HOLDERS) {
		count(R_NO_HOLDER, s->f.dst.family);
		return V(TCX_DROP);
	}
	idx = (__u32)s->fval % st->n;
	// Opaque, or clang drops the bound the verifier needs (idx < n <= 32).
	asm volatile("" : "+r"(idx));
	if (idx >= MAX_HOLDERS)
		return V(TCX_DROP);
	s->owner = st->holders[idx];
	n = bpf_map_lookup_elem(&nodes, sp(owner));
	if (!n) {
		count(R_NO_NODE, s->f.dst.family);
		return V(TCX_DROP);
	}
	copy_val(&s->nd, n, sizeof(s->nd));
	c = config();
	if (!c || set_key(skb, c, s, &s->nd) < 0) {
		count(R_NO_NODE, s->f.dst.family);
		return V(TCX_DROP);
	}
	// The outer route lookup uses skb->mark: TUNNEL_FIELD, which no rule
	// matches, it can't match the slot rule (the underlay throw routes are
	// the backstop); and tun_out knows it for the datapath's.
	c = config();
	if (c)
		set_mark(skb, c, TUNNEL_FIELD);
	count(R_STEERED, s->f.dst.family);
	return V(TCX_NEXT);
}

char LICENSE[] SEC("license") = "Dual BSD/GPL";
