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

package k8s

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

// ServiceWritten is called only once the Service's status write succeeded:
// a change the API server refused never reached it.
func TestSync_ServiceWrittenOnlyAfterTheWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   int
	}{
		{"written", http.StatusOK, 1},
		{"refused", http.StatusConflict, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.Path != "/api/v1/namespaces/ns/services/svc/status" {
					http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
					return
				}
				writes++
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusFailure,
						Reason: metav1.StatusReasonConflict, Code: int32(tc.status)})
					return
				}
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL,
				ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
			require.NoError(t, err)

			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			require.NoError(t, indexer.Add(&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "svc"}}))
			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[queueItem]())
			defer queue.ShutDown()
			queue.Add(svcKey("ns/svc"))

			var written []*corev1.Service
			c := &Client{
				logger:     log.NewNopLogger(),
				queue:      queue,
				client:     cs,
				svcIndexer: indexer,
				serviceChanged: func(s *corev1.Service, _ []*discoveryv1.EndpointSlice) SyncState {
					s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
					return SyncStateSuccess
				},
				serviceWritten: func(was, is *corev1.Service) {
					assert.Empty(t, was.Status.LoadBalancer.Ingress, "was is the Service before the change")
					written = append(written, is)
				},
			}
			state := c.sync(svcKey("ns/svc"))
			assert.Equal(t, 1, writes, "one status write")
			require.Len(t, written, tc.want)
			if tc.want == 1 {
				assert.Equal(t, SyncStateSuccess, state)
				assert.Equal(t, "192.0.2.1", written[0].Status.LoadBalancer.Ingress[0].IP)
			} else {
				assert.Equal(t, SyncStateError, state)
			}
		})
	}
}
