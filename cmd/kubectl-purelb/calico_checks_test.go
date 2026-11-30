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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func calicoNode(name, v4, v6 string) v1.Node {
	ann := map[string]string{}
	if v4 != "" {
		ann["projectcalico.org/IPv4Address"] = v4
	}
	if v6 != "" {
		ann["projectcalico.org/IPv6Address"] = v6
	}
	return v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: ann}}
}

// TestCalicoNodeAddressChecks: a Calico node address inside a PureLB pool, or
// equal to an address PureLB placed from no pool, fails; one outside passes;
// a cluster without Calico gets no line.
func TestCalicoNodeAddressChecks(t *testing.T) {
	v6pool, err := newIPRange("2001:db8:250:13::1-2001:db8:250:13::20")
	require.NoError(t, err)
	v4pool, err := newIPRange("192.0.2.40-192.0.2.49")
	require.NoError(t, err)
	owned := purelbAddresses{
		ranges: []namedRange{{"ServiceGroup default pool v6", v6pool}, {"ServiceGroup default pool v4", v4pool}},
		addrs:  map[string]string{},
	}
	addServiceAddresses(owned.addrs, []v1.Service{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "ext", Annotations: map[string]string{annotationAllocatedBy: brandPureLB}},
			Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "2001:db8:99::7"}}}}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "other"}, // another controller's
			Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "198.51.100.9"}}}}},
	})
	addEgressAddresses(owned.addrs, "Egress", []unstructured.Unstructured{{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"namespace": "e", "name": "web"},
		"status":   map[string]interface{}{"addresses": []interface{}{map[string]interface{}{"address": "198.51.100.20", "family": "IPv4"}}},
	}}})

	got := calicoNodeAddressChecks([]v1.Node{
		calicoNode("pool6", "192.0.2.10/24", "2001:db8:250:13::3/64"),
		calicoNode("pool4", "192.0.2.41/24", "2001:db8:250::10/64"),
		calicoNode("svc", "192.0.2.12/24", "2001:db8:99::7/64"),
		calicoNode("egress", "198.51.100.20/24", ""),
		calicoNode("other", "198.51.100.9/24", "2001:db8:250::11/64"),
	}, owned)
	var fails []string
	for _, c := range got {
		require.Equal(t, "FAIL", c.Status, c.Message)
		fails = append(fails, c.Message)
	}
	require.Len(t, fails, 4)
	assert.Contains(t, fails[0], `node "pool6" has PureLB address 2001:db8:250:13::3 (ServiceGroup default pool v6)`)
	assert.Contains(t, fails[1], `node "pool4" has PureLB address 192.0.2.41 (ServiceGroup default pool v4)`)
	assert.Contains(t, fails[2], `node "svc" has PureLB address 2001:db8:99::7 (Service a/ext)`)
	assert.Contains(t, fails[3], `node "egress" has PureLB address 198.51.100.20 (Egress e/web)`)

	assert.Equal(t, []checkResult{{"PASS", "Calico: no node address is a PureLB address"}},
		calicoNodeAddressChecks([]v1.Node{calicoNode("n", "192.0.2.10/24", "2001:db8:250::10/64")}, owned))
	assert.Empty(t, calicoNodeAddressChecks([]v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "n"}}}, owned),
		"no Calico annotation: no line")
}
