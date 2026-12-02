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

package datapath

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A fragmented UDP datagram to a Service port of an egress address shared
// with that Service reaches the stack whole: the first fragment passes
// (service_port) and records that it did, so the later ones, which carry
// no port, follow it (before, they were dropped as frag_missing). Another
// datagram's later fragment with no first is still dropped.
func TestFragmentsToASharedServicePort(t *testing.T) {
	h := newHarness(t)
	f := families[0]
	require.NoError(t, h.o.SetServicePort(f.egress, protoUDP, 5060))
	require.NoError(t, h.o.SetAddress(f.egress, Address{Held: true, Counted: true, ServicePorts: true,
		SliceSize: 4096, Base: 1024, Table: 7900}))
	first := frame(0x0800, nil, ipv4(f.server, f.egress, protoUDP, v4opts{moreFrags: true, id: 21}, ports(40000, 5060)))
	later := frame(0x0800, nil, ipv4(f.server, f.egress, protoUDP, v4opts{fragOff: 185, id: 21}, make([]byte, 64)))
	h.expect(f, first, tcxNext, "service_port")
	h.expect(f, later, tcxNext, "service_port")
	orphan := frame(0x0800, nil, ipv4(f.server, f.egress, protoUDP, v4opts{fragOff: 185, id: 22}, make([]byte, 64)))
	h.expect(f, orphan, tcxDrop, "frag_missing")
}
