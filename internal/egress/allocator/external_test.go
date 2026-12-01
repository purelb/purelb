// Copyright 2026 Acnodal Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package allocator

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ipamv1 "purelb.io/api/ipam/v1"
	purelbv2 "purelb.io/pkg/apis/purelb/v2"
)

// pinIPAM is an IPAM sidecar that grants the addresses it is asked for.
type pinIPAM struct {
	ipamv1.UnimplementedIPAMServer
	asked [][]string
}

func (p *pinIPAM) Allocate(_ context.Context, req *ipamv1.AllocateRequest) (*ipamv1.AllocateResponse, error) {
	ips := req.GetExplicit().GetIps()
	p.asked = append(p.asked, ips)
	out := &ipamv1.AllocateResponse{}
	for _, ip := range ips {
		out.Ips = append(out.Ips, &ipamv1.AllocatedIP{Ip: ip})
	}
	return out, nil
}

// externalGroup is an external (sidecar) ServiceGroup that allows egress,
// served by srv on a Unix socket.
func externalGroup(t *testing.T, name string, srv ipamv1.IPAMServer) *purelbv2.ServiceGroup {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "ipam.sock")
	lis, err := net.Listen("unix", sock)
	require.NoError(t, err)
	s := grpc.NewServer()
	ipamv1.RegisterIPAMServer(s, srv)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return &purelbv2.ServiceGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS},
		Spec: purelbv2.ServiceGroupSpec{
			External: &purelbv2.ServiceGroupExternalSpec{Provider: "test", Socket: sock, Announce: purelbv2.PoolTypeRemote},
			Egress:   &purelbv2.ServiceGroupEgressSpec{Allowed: true, AffinityModes: []string{"Hash", "PerPod", "Inherit"}},
		},
	}
}

// A pin on an external group that names a pool entry goes to the sidecar,
// which decides both: the allocator has no entries to check it against.
func TestAllocatePinsExternalWithPool(t *testing.T) {
	srv := &pinIPAM{}
	f := newFixture(t, []*purelbv2.ServiceGroup{externalGroup(t, "ext", srv)}, namespace("voice", nil),
		egressObj("voice", "pinned", func(s *purelbv2.EgressSpec) {
			s.ServiceGroup = "ext"
			s.Pool = "blue"
			s.Addresses = []string{"10.20.30.5"}
		}))
	conds := allocated(t, f, "egress/voice/pinned")
	assert.NotEqual(t, reasonPinUnavailable, conds[condAllocated].reason, conds[condAllocated].message)
	assert.Equal(t, [][]string{{"10.20.30.5"}}, srv.asked, "the pin reaches the sidecar")
}
