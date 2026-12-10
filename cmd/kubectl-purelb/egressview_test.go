// Copyright 2026 Acnodal Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"purelb.io/internal/egress"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

var (
	viewV4    = netip.MustParseAddr("192.0.2.10")
	viewV6    = netip.MustParseAddr("2001:db8::10")
	viewV4All = netip.MustParseAddr("192.0.2.20")
	viewSFTP  = egress.PolicyRef{Kind: egress.KindEgress, Namespace: "shop", Name: "sftp"}
	viewAll   = egress.PolicyRef{Kind: egress.KindClusterEgress, Name: "all"}
)

func seedView(t *testing.T, c *clients, gvr schema.GroupVersionResource, ns string, obj any) {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: m}
	if ns != "" {
		_, err = c.dynamic.Resource(gvr).Namespace(ns).Create(t.Context(), u, metav1.CreateOptions{})
	} else {
		_, err = c.dynamic.Resource(gvr).Create(t.Context(), u, metav1.CreateOptions{})
	}
	require.NoError(t, err)
}

// viewClients is a cluster with a dual-stack Hash Egress shop/sftp on two
// nodes, with shop/opted opted out, and a ClusterEgress "all" in a Redacted
// group: announcers left out, no slices yet, not Ready.
func viewClients(t *testing.T) *clients {
	tm := func(k string) metav1.TypeMeta { return metav1.TypeMeta{APIVersion: "purelb.io/v2", Kind: k} }
	pod := func(name, uid, node string) *v1.Pod {
		return &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, UID: types.UID("uid-x" + uid)}, Spec: v1.PodSpec{NodeName: node}}
	}
	lease := func(node string, renewed time.Time) *coordinationv1.Lease {
		return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: purelbNamespace, Name: leasePrefix + node},
			Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: ptr.To(int32(10)), RenewTime: ptr.To(metav1.NewMicroTime(renewed))}}
	}
	event := func(ns, name, kind, obj, reason string, at int64) *v1.Event {
		return &v1.Event{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			InvolvedObject: v1.ObjectReference{Kind: kind, Name: obj}, Type: "Normal", Reason: reason,
			LastTimestamp: metav1.NewTime(time.Unix(at, 0))}
	}
	c := newFakeClients([]runtime.Object{
		&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{purelbv2.EgressCapableLabel: "true"}}},
		&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2", Labels: map[string]string{purelbv2.EgressCapableLabel: "true"}}},
		&v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n3"}},
		pod("a", "a", "n1"), pod("b", "b", "n2"), pod("opted", "opted", "n3"), pod("plain", "plain", "n3"),
		&v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "host"}, Spec: v1.PodSpec{NodeName: "n1", HostNetwork: true}},
		lease("n1", time.Now()), lease("n2", time.Now().Add(-time.Minute)),
		event("shop", "e1", "Egress", "sftp", "AddressAssigned", 100),
		event(metav1.NamespaceDefault, "e2", "ClusterEgress", "all", "Pending", 200),
		event(purelbNamespace, "e3", "EgressEndpoints", egress.EndpointsName(viewAll, viewV4All), "Announced", 300),
	})

	ready := func(s metav1.ConditionStatus, reason string) []metav1.Condition {
		return []metav1.Condition{{Type: "Ready", Status: s, Reason: reason, Message: "msg " + reason}}
	}
	capacity := &purelbv2.EgressCapacity{SlicesTotal: 16, Active: 2, Free: 14}
	seedView(t, c, gvrEgresses, "shop", &purelbv2.Egress{TypeMeta: tm("Egress"),
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "sftp", CreationTimestamp: metav1.NewTime(time.Unix(100, 0))},
		Spec: purelbv2.EgressSpec{ServiceGroup: "default", Priority: 10, EgressPolicy: purelbv2.EgressPolicy{FailurePolicy: "FailClosed",
			Destinations: purelbv2.EgressDestinations{
				Include: []purelbv2.EgressDestination{{CIDRs: []string{"203.0.113.0/24", "2001:db8:1::/48"},
					Ports: []purelbv2.EgressPortRange{{Protocol: "TCP", Port: 22}, {Protocol: "UDP", Port: 53, EndPort: ptr.To(int32(54))}}}},
				Exclude: []purelbv2.EgressDestination{{CIDRs: []string{"203.0.113.7/32"}}}}}},
		Status: purelbv2.EgressStatus{SelectedPods: 2, Conditions: ready(metav1.ConditionTrue, "Ready"),
			ExcludedPods: []purelbv2.EgressExcludedPod{{Pod: "opted", Reason: "OptedOut"}},
			Addresses: []purelbv2.EgressAddressStatus{
				{Address: viewV4.String(), Family: "IPv4", Pool: "v4", Placement: "Hash", Announcers: []string{"n1"}, Capacity: capacity},
				{Address: viewV6.String(), Family: "IPv6", Pool: "v6", Placement: "Hash", Announcers: []string{"n2"}, Capacity: capacity}}}})
	seedView(t, c, gvrClusterEgresses, "", &purelbv2.ClusterEgress{TypeMeta: tm("ClusterEgress"),
		ObjectMeta: metav1.ObjectMeta{Name: "all", CreationTimestamp: metav1.NewTime(time.Unix(200, 0))},
		Spec: purelbv2.ClusterEgressSpec{ServiceGroup: "redacted", Priority: 1, EgressPolicy: purelbv2.EgressPolicy{
			Helpers:      []purelbv2.EgressHelper{"FTP", "SIP"},
			Destinations: purelbv2.EgressDestinations{Include: []purelbv2.EgressDestination{{CIDRs: []string{"0.0.0.0/0"}}}}}},
		Status: purelbv2.EgressStatus{SelectedPods: 1, Conditions: ready(metav1.ConditionFalse, "NoCapacity"),
			Addresses: []purelbv2.EgressAddressStatus{{Address: viewV4All.String(), Family: "IPv4"}}}})

	members := func(r egress.PolicyRef, ns string, nodes ...purelbv2.EgressMemberNode) *purelbv2.EgressMembers {
		return &purelbv2.EgressMembers{TypeMeta: tm("EgressMembers"),
			ObjectMeta: metav1.ObjectMeta{Namespace: purelbNamespace, Name: egress.MembersName(r, 0)},
			Spec:       purelbv2.EgressMembersSpec{Nodes: nodes}}
	}
	seedView(t, c, gvrEgressMembers, purelbNamespace, members(viewSFTP, "",
		purelbv2.EgressMemberNode{Node: "n1", Pods: []purelbv2.EgressMemberPod{{Name: "a", UID: "uid-xa"}}},
		purelbv2.EgressMemberNode{Node: "n2", Pods: []purelbv2.EgressMemberPod{{Name: "b", UID: "uid-xb"}}}))
	seedView(t, c, gvrEgressMembers, purelbNamespace, members(viewAll, "shop",
		purelbv2.EgressMemberNode{Node: "n1", Pods: []purelbv2.EgressMemberPod{{Namespace: "shop", Name: "a", UID: "uid-xa"}}}))

	v4ep, v6ep := egress.EndpointsName(viewSFTP, viewV4), egress.EndpointsName(viewSFTP, viewV6)
	seedView(t, c, gvrEgressNodeStates, "", &purelbv2.EgressNodeState{TypeMeta: tm("EgressNodeState"), ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Spec: purelbv2.EgressNodeStateSpec{Slices: []purelbv2.EgressNodeSlice{
			{Endpoints: v4ep, Address: viewV4.String(), Index: 1, State: "Active", SliceSize: 4096},
			{Endpoints: v6ep, Address: viewV6.String(), Index: 1, State: "Active", SliceSize: 4096}}},
		Status: purelbv2.EgressNodeStateStatus{Programmed: "v0.17.0",
			Capability: &purelbv2.EgressCapability{EgressCapable: true, PodNodeStage: "Netfilter", Slots: &purelbv2.EgressSlots{Used: 2}},
			Conditions: []metav1.Condition{{Type: "DatapathReady", Status: metav1.ConditionTrue, Reason: "Programmed"}}}})
	seedView(t, c, gvrEgressNodeStates, "", &purelbv2.EgressNodeState{TypeMeta: tm("EgressNodeState"), ObjectMeta: metav1.ObjectMeta{Name: "n2"},
		Spec: purelbv2.EgressNodeStateSpec{Slices: []purelbv2.EgressNodeSlice{
			{Endpoints: v6ep, Address: viewV6.String(), Index: 2, State: "Draining", SliceSize: 4096}}},
		Status: purelbv2.EgressNodeStateStatus{
			Capability: &purelbv2.EgressCapability{EgressCapable: true},
			Conditions: []metav1.Condition{{Type: "DatapathReady", Status: metav1.ConditionFalse, Reason: "ProgramFailed"}},
			AddressFaults: []purelbv2.EgressAddressFault{{Address: viewV6.String(), Reason: "DuplicateAddress"},
				{Address: viewV4All.String(), Reason: "HelpersUnsupported", Message: "nf_nat_sip is not loaded"}}}})
	return c
}

func TestEgressList_RowPerAddressBothFamilies(t *testing.T) {
	rows, err := runEgressList(t.Context(), viewClients(t))
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, egressListRow{Policy: viewAll.String(), Ready: "False", Pods: 1, Family: "IPv4", Address: viewV4All.String(),
		Problems: []string{"Ready=False NoCapacity"}}, rows[0], "redacted: no announcers")
	assert.Equal(t, egressListRow{Policy: viewSFTP.String(), Ready: "True", Pods: 2, Family: "IPv4", Address: viewV4.String(),
		Announcers: []string{"n1"}, Active: 2, Free: 14}, rows[1])
	assert.Equal(t, "IPv6", rows[2].Family)
	assert.Equal(t, viewV6.String(), rows[2].Address)
	assert.Equal(t, []string{"n2"}, rows[2].Announcers)

	var out bytes.Buffer
	renderEgressList(&out, rows)
	assert.Regexp(t, `clusteregress/all\s+False\s+1\s+IPv4\s+192\.0\.2\.20\s+-\s+0/0\s+Ready=False NoCapacity`, out.String())
	assert.Regexp(t, `egress/shop/sftp\s+True\s+2\s+IPv6\s+2001:db8::10\s+n2\s+2/14\s+-`, out.String())

	out.Reset()
	renderEgressList(&out, nil)
	assert.Equal(t, "No Egress or ClusterEgress policies.\n", out.String())
}

func TestEgressInspect_Egress(t *testing.T) {
	r, err := runEgressInspect(t.Context(), viewClients(t), "shop/sftp")
	require.NoError(t, err)
	assert.Equal(t, "default", r.Group)
	assert.Equal(t, "True", r.Ready)
	assert.Len(t, r.Addresses, 2)
	assert.Equal(t, []inspectSlice{
		{Node: "n1", Address: viewV4.String(), Ports: "4096-8191", State: "Active"},
		{Node: "n1", Address: viewV6.String(), Ports: "4096-8191", State: "Active"},
		{Node: "n2", Address: viewV6.String(), Ports: "8192-12287", State: "Draining"},
	}, r.Slices)
	assert.Equal(t, []inspectPod{{Node: "n1", Pod: "shop/a"}, {Node: "n2", Pod: "shop/b"}}, r.Pods)
	assert.Equal(t, []purelbv2.EgressExcludedPod{{Pod: "opted", Namespace: "shop", Reason: "OptedOut"}}, r.Excluded)
	require.NotEmpty(t, r.Events)

	var out bytes.Buffer
	renderEgressInspect(&out, r)
	for _, want := range []string{
		`Policy:\s+egress/shop/sftp`, `ServiceGroup:\s+default`, `FailurePolicy:\s+FailClosed`, `Helpers:\s+-\n`,
		`Ready\s+True\s+Ready\s+msg Ready`,
		`IPv6\s+2001:db8::10\s+pool v6\s+Hash\s+announcers n2\s+slices 2 active, 0 draining, 14 free of 16`,
		`n2\s+2001:db8::10\s+ports 8192-12287\s+Draining`,
		`Excluded pods:\n\s+shop/opted\s+OptedOut`, `AddressAssigned`,
	} {
		assert.Regexp(t, want, out.String())
	}
}

func TestEgressInspect_RedactedClusterEgress(t *testing.T) {
	r, err := runEgressInspect(t.Context(), viewClients(t), "all")
	require.NoError(t, err)
	assert.Equal(t, "redacted", r.Group)
	assert.Equal(t, "False", r.Ready)
	assert.Empty(t, r.Slices)
	assert.Empty(t, r.Addresses[0].Announcers)
	assert.Equal(t, []inspectPod{{Node: "n1", Pod: "shop/a"}}, r.Pods)
	var reasons []string
	for _, e := range r.Events {
		reasons = append(reasons, e.Reason)
	}
	assert.Subset(t, reasons, []string{"Pending", "Announced"}, "default's events and the EgressEndpoints' events")

	var out bytes.Buffer
	renderEgressInspect(&out, r)
	assert.Regexp(t, `IPv4\s+192\.0\.2\.20\s+pool -\s+-\s+announcers -\s+slices -`, out.String())
	assert.Equal(t, []purelbv2.EgressHelper{"FTP", "SIP"}, r.Helpers)
	assert.Regexp(t, `Helpers:\s+FTP,SIP\n`, out.String())

	_, err = runEgressInspect(t.Context(), viewClients(t), "shop/none")
	assert.ErrorContains(t, err, "no egress/shop/none")
}

func TestEgressNodes(t *testing.T) {
	rows, err := runEgressNodes(t.Context(), viewClients(t))
	require.NoError(t, err)
	assert.Equal(t, []egressNodeRow{
		{Node: "n1", Capable: "true", Stage: "Netfilter", Ready: "True", Slots: 2, Programmed: "v0.17.0", Lease: "live"},
		{Node: "n2", Capable: "true", Stage: "Unprobed", Ready: "False", Lease: "lapsed",
			Problems: []string{"DatapathReady=False ProgramFailed", "2001:db8::10 DuplicateAddress", "192.0.2.20 HelpersUnsupported"},
			Faults: []purelbv2.EgressAddressFault{{Address: viewV6.String(), Reason: "DuplicateAddress"},
				{Address: viewV4All.String(), Reason: "HelpersUnsupported", Message: "nf_nat_sip is not loaded"}}},
		{Node: "n3", Capable: "-", Stage: "-", Ready: "-", Lease: "lapsed"},
	}, rows)
	var out bytes.Buffer
	renderEgressNodes(&out, rows)
	assert.Regexp(t, `n1\s+true\s+Netfilter\s+True\s+2\s+v0\.17\.0\s+live\s+-`, out.String())
	assert.Regexp(t, `n3\s+-\s+-\s+-\s+0\s+-\s+lapsed\s+-`, out.String())
	assert.Regexp(t, `Address faults:\n\s+n2\s+2001:db8::10\s+DuplicateAddress\s+-\n\s+n2\s+192\.0\.2\.20\s+HelpersUnsupported\s+nf_nat_sip is not loaded\n`, out.String())
	out.Reset()
	renderEgressNodes(&out, rows[:1])
	assert.NotContains(t, out.String(), "Address faults", "none: no section")
}

func TestPodView(t *testing.T) {
	c := viewClients(t)
	r, err := runPodView(t.Context(), c, "shop", "a")
	require.NoError(t, err)
	assert.Equal(t, "n1", r.Node)
	require.Len(t, r.Policies, 2)
	assert.Equal(t, viewSFTP.String(), r.Policies[0].Policy, "priority 10 ranks above 1")
	assert.Equal(t, []string{"203.0.113.0/24,2001:db8:1::/48 ports TCP/22,UDP/53-54"}, r.Policies[0].Include)
	assert.Equal(t, []string{"203.0.113.7/32"}, r.Policies[0].Exclude)
	assert.Equal(t, []podViewAddress{
		{Address: viewV4.String(), Ports: "4096-8191", State: "Active"},
		{Address: viewV6.String(), Ports: "4096-8191", State: "Active"},
	}, r.Policies[0].Addresses)
	assert.Equal(t, []podViewAddress{{Address: viewV4All.String()}}, r.Policies[1].Addresses, "no slice on n1")
	var out bytes.Buffer
	renderPodView(&out, r)
	assert.Contains(t, out.String(), "address 2001:db8::10: ports 4096-8191 on n1 (Active)")
	assert.Contains(t, out.String(), "address 192.0.2.20: no slice on n1")

	r, err = runPodView(t.Context(), c, "shop", "opted")
	require.NoError(t, err)
	assert.Empty(t, r.Policies)
	assert.Equal(t, []podViewExcluded{{Policy: viewSFTP.String(), Reason: "OptedOut"}}, r.Excluded)
	assert.Empty(t, r.Notes)

	r, err = runPodView(t.Context(), c, "shop", "plain")
	require.NoError(t, err)
	assert.Equal(t, []string{"no policy selects this pod: its traffic takes the CNI's normal path"}, r.Notes)

	r, err = runPodView(t.Context(), c, "shop", "host")
	require.NoError(t, err)
	assert.Equal(t, []string{"a host-network pod: egress doesn't apply"}, r.Notes)

	_, err = runPodView(t.Context(), c, "shop", "missing")
	assert.ErrorContains(t, err, "getting the pod")
}

// TestServicesEgressColumn: each Service IP names the Egress leaving through
// it, per family; a quarantined address's policy is gone, and other Services
// show none.
func TestServicesEgressColumn(t *testing.T) {
	web := makePureLBService("shop", "web", viewV4.String(), "default", "local")
	web.Status.LoadBalancer.Ingress = append(web.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{IP: viewV6.String()})
	other := makePureLBService("shop", "other", viewV4All.String(), "default", "local")
	c := newFakeClients([]runtime.Object{web, other})
	shared := func(addr netip.Addr, state string) *purelbv2.EgressEndpoints {
		return &purelbv2.EgressEndpoints{
			TypeMeta: metav1.TypeMeta{APIVersion: "purelb.io/v2", Kind: "EgressEndpoints"},
			ObjectMeta: metav1.ObjectMeta{Namespace: purelbNamespace, Name: egress.EndpointsName(viewSFTP, addr), Labels: map[string]string{
				egress.LabelKind: viewSFTP.Kind, egress.LabelNamespace: viewSFTP.Namespace, egress.LabelName: viewSFTP.Name}},
			Spec: purelbv2.EgressEndpointsSpec{State: state, Address: addr.String(), SharedWith: &purelbv2.EgressServiceRef{Name: "web"}}}
	}
	seedView(t, c, gvrEgressEndpoints, purelbNamespace, shared(viewV6, "Active"))
	seedView(t, c, gvrEgressEndpoints, purelbNamespace, shared(viewV4, "Quarantined"))

	snap, err := fetchSnapshot(t.Context(), c)
	require.NoError(t, err)
	out, err := captureOutput(t, func() error { return renderServices(snap, outputJSON, "", "", "", false) })
	require.NoError(t, err)
	var got servicesSummary
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	egressOf := map[string]string{}
	for _, r := range got.Services {
		egressOf[r.Name+" "+r.IP] = r.Egress
	}
	assert.Equal(t, map[string]string{
		"web " + viewV6.String():      "sftp",
		"web " + viewV4.String():      "",
		"other " + viewV4All.String(): "",
	}, egressOf)

	out, err = captureOutput(t, func() error { return renderServices(snap, outputTable, "", "", "", false) })
	require.NoError(t, err)
	assert.Contains(t, out, "SHARING  EGRESS  STATUS")
	assert.Regexp(t, `web +`+regexp.QuoteMeta(viewV6.String())+` .* sftp +`, out)
}
