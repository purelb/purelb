// Copyright 2020-2026 Acnodal Inc.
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

package k8s

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"

	"purelb.io/internal/egresshook"
)

func TestMetricsAddr(t *testing.T) {
	assert.Equal(t, ":7472", metricsAddr("", 7472), "empty host listens on every address")
	assert.Equal(t, "192.0.2.104:7472", metricsAddr("192.0.2.104", 7472))
	assert.Equal(t, "[2001:db8:250::104]:7472", metricsAddr("2001:db8:250::104", 7472),
		"an IPv6 host must be bracketed")
}

// TestMetricsAddrBindsIPv6 proves the address actually listens on an IPv6
// host; the unbracketed form failed with "too many colons in address".
func TestMetricsAddrBindsIPv6(t *testing.T) {
	// Probe IPv6 availability independently, so the skip can't swallow
	// the very "too many colons" failure this test exists to catch.
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback on this host: %v", err)
	}
	_ = probe.Close()

	ln, err := net.Listen("tcp", metricsAddr("::1", 0))
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	_ = conn.Close()
}

// TestLiveIdleIsAlwaysLive is the property that makes the wedge detector
// usable: a quiet cluster leaves the service-sync goroutine blocked in
// queue.Get() indefinitely, and that must never read as a wedge. A naive
// "time since last progress" stamp would fail this test.
func TestLiveIdleIsAlwaysLive(t *testing.T) {
	c := &Client{}
	assert.NoError(t, c.Live(), "no work item in flight is live")

	// Even with the clock arbitrarily far from any past activity.
	c.syncStartedAt.Store(0)
	assert.NoError(t, c.Live(), "an idle queue is live regardless of elapsed time")
}

func TestLiveDetectsStuckWorkItem(t *testing.T) {
	c := &Client{}

	c.syncStartedAt.Store(time.Now().UnixNano())
	assert.NoError(t, c.Live(), "a work item that just started is live")

	c.syncStartedAt.Store(time.Now().Add(-livenessStuckAfter + time.Second).UnixNano())
	assert.NoError(t, c.Live(), "just inside the threshold is still live")

	c.syncStartedAt.Store(time.Now().Add(-livenessStuckAfter - time.Second).UnixNano())
	err := c.Live()
	require.Error(t, err, "past the threshold the goroutine is wedged")
	assert.Contains(t, err.Error(), "stuck in one work item")
}

// stuckEgress is an egress hook whose datapath goroutine is wedged.
type stuckEgress struct{ egresshook.Noop }

func (stuckEgress) Live() error { return errors.New("egress datapath goroutine stuck") }

// Egress's own goroutine counts toward liveness too (§8.7).
func TestLiveIncludesEgress(t *testing.T) {
	c := &Client{egress: stuckEgress{}}
	err := c.Live()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "egress datapath")
}

func TestReady(t *testing.T) {
	c := &Client{}
	err := c.Ready()
	require.Error(t, err, "cold caches cannot serve")
	assert.Contains(t, err.Error(), "caches not synced")

	c.cachesSynced.Store(true)
	assert.NoError(t, c.Ready(), "synced caches is the whole condition")
}

// TestLivenessIsIndependentOfReadiness is the invariant the startupProbe
// depends on. That probe points at /healthz, and kubelet restarts the
// container when it fails -- so a process that is merely not ready yet,
// or not ready any more, must still report live. Pointing the startup
// probe at /readyz instead crash-looped every agent whose address guard
// had legitimately stood down.
func TestLivenessIsIndependentOfReadiness(t *testing.T) {
	c := &Client{}
	require.Error(t, c.Ready(), "not ready: caches are cold")
	assert.NoError(t, c.Live(), "but live, so the startup probe passes")

	c.cachesSynced.Store(true)
	assert.NoError(t, c.Ready())
	assert.NoError(t, c.Live())
}

// TestSyncTrackedBracketsTheStamp exercises the real work-queue path
// rather than the arithmetic: it proves the stamp is set while sync is
// executing and cleared when it returns. synced{} is the cheapest item
// that reaches a caller-supplied callback.
func TestSyncTrackedBracketsTheStamp(t *testing.T) {
	var insideStamp int64
	var liveWhenStuck error

	c := &Client{
		logger: log.NewNopLogger(),
		queue:  workqueue.NewTypedRateLimitingQueue[queueItem](workqueue.DefaultTypedControllerRateLimiter[queueItem]()),
	}
	c.synced = func() {
		insideStamp = c.syncStartedAt.Load()
		// Backdate the live stamp to prove /healthz would fail if this
		// callback never returned.
		c.syncStartedAt.Store(time.Now().Add(-livenessStuckAfter - time.Second).UnixNano())
		liveWhenStuck = c.Live()
	}

	assert.NoError(t, c.Live(), "live before any work item")
	require.Equal(t, SyncStateSuccess, c.syncTracked(synced("")))

	assert.NotZero(t, insideStamp, "the stamp is set while sync runs")
	require.Error(t, liveWhenStuck, "a sync that overruns the threshold fails liveness")
	assert.Zero(t, c.syncStartedAt.Load(), "the stamp is cleared when sync returns")
	assert.NoError(t, c.Live(), "and the process is live again")
}

func TestHealthHandler(t *testing.T) {
	logger := log.NewNopLogger()

	rec := httptest.NewRecorder()
	healthHandler(logger, "readyz", func() error { return nil }, false)(
		rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusOK, rec.Code)

	rec = httptest.NewRecorder()
	healthHandler(logger, "readyz", func() error { return errors.New("informer caches not synced") }, false)(
		rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code,
		"kubelet treats any non-2xx as a failure; 503 is the conventional one")
	// kubelet copies the body into the Unhealthy event, so the reason
	// has to travel in it.
	assert.Contains(t, rec.Body.String(), "informer caches not synced")
}

// TestServeMuxEndpoints drives the real routing over a real socket: the
// paths, the status codes and the metrics endpoint the probes share a
// port with. A path typo in serveMux is invisible to the handler tests.
func TestServeMuxEndpoints(t *testing.T) {
	c := &Client{}
	srv := httptest.NewServer(serveMux(log.NewNopLogger(), c))
	defer srv.Close()

	get := func(path string) (int, string) {
		resp, err := srv.Client().Get(srv.URL + path)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	// Before cache sync: live (nothing is wedged) but not ready. This is
	// the state the startupProbe sits in while informers prime.
	code, _ := get("/healthz")
	assert.Equal(t, http.StatusOK, code, "a starting process is not a wedged one")
	code, body := get("/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Contains(t, body, "caches not synced")

	c.cachesSynced.Store(true)
	code, _ = get("/readyz")
	assert.Equal(t, http.StatusOK, code, "ready once the caches are warm")

	// A wedged service-sync goroutine fails liveness, and readiness is
	// deliberately unaffected: the restart is what fixes it.
	c.syncStartedAt.Store(time.Now().Add(-livenessStuckAfter - time.Second).UnixNano())
	code, body = get("/healthz")
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Contains(t, body, "stuck in one work item")

	// Metrics still share the port.
	code, body = get("/metrics")
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "purelb_", "the PureLB metrics are on the same listener")

	// A collector that emits the same series twice costs that metric, not
	// the whole scrape.
	dup := dupCollector{prometheus.NewDesc("purelb_test_duplicate", "test", nil, nil)}
	require.NoError(t, prometheus.Register(dup))
	defer prometheus.Unregister(dup)
	code, body = get("/metrics")
	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "purelb_k8s_client_config_loaded", "the other metrics are still served")
}

// dupCollector emits its one series twice.
type dupCollector struct{ d *prometheus.Desc }

func (c dupCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.d }
func (c dupCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(c.d, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(c.d, prometheus.GaugeValue, 1)
}

// TestServeMuxOverIPv6 proves the probe endpoints answer over IPv6, not
// just IPv4. kubelet probes the pod IP, which on an IPv6-only or
// v6-primary dual-stack cluster is a v6 address.
func TestServeMuxOverIPv6(t *testing.T) {
	ln, err := net.Listen("tcp", metricsAddr("::1", 0))
	if err != nil {
		t.Skipf("no IPv6 loopback on this host: %v", err)
	}

	c := &Client{}
	c.cachesSynced.Store(true)
	srv := &httptest.Server{
		Listener: ln,
		Config:   &http.Server{Handler: serveMux(log.NewNopLogger(), c)},
	}
	srv.Start()
	defer srv.Close()

	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := srv.Client().Get(srv.URL + path)
		require.NoError(t, err, path)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
	}
}

// The node's addresses (fake) and the Node's InternalIPs, as runMetrics
// reads them; the test goroutine changes them while it runs.
type fakeNode struct {
	local atomic.Pointer[map[netip.Addr]bool]
	addrs atomic.Pointer[[]string]
}

func (f *fakeNode) set(local []string, internal ...string) {
	m := map[netip.Addr]bool{}
	for _, a := range local {
		m[netip.MustParseAddr(a)] = true
	}
	f.local.Store(&m)
	f.addrs.Store(&internal)
}

func (f *fakeNode) localAddrs() (map[netip.Addr]bool, error) { return *f.local.Load(), nil }
func (f *fakeNode) nodeAddrs() ([]string, error)             { return *f.addrs.Load(), nil }

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func answers(host string, port int) bool {
	c := http.Client{Timeout: time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
}

// A renumbered node: once the node no longer has the listener's address,
// the listener moves to the Node's InternalIP (127.0.0.1 -> 127.0.0.2,
// both always local on Linux), and leaves the old one.
func TestMetricsFollowsTheNodesAddress(t *testing.T) {
	port := freePort(t)
	f := &fakeNode{}
	f.set([]string{"127.0.0.1"}, "127.0.0.1")
	var lost atomic.Int32
	var readFirst atomic.Bool
	// The Node is read over the API connections: only after lost closed
	// the dead ones, or the read waits on them.
	nodeAddrs := func() ([]string, error) {
		if lost.Load() == 0 {
			readFirst.Store(true)
		}
		return f.nodeAddrs()
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		runMetrics(log.NewNopLogger(), "127.0.0.1", port, okHandler(), f.localAddrs, nodeAddrs,
			func() { lost.Add(1) }, 20*time.Millisecond, stop)
		close(done)
	}()
	require.Eventually(t, func() bool { return answers("127.0.0.1", port) }, 5*time.Second, 20*time.Millisecond)
	assert.Zero(t, lost.Load())

	// The address goes before the Node shows the new one: the API
	// connections are closed at once, once.
	f.set([]string{"127.0.0.2"}, "127.0.0.1")
	require.Eventually(t, func() bool { return lost.Load() == 1 }, 5*time.Second, 20*time.Millisecond, "lost")
	f.set([]string{"127.0.0.2"}, "127.0.0.2")
	require.Eventually(t, func() bool { return answers("127.0.0.2", port) }, 5*time.Second, 20*time.Millisecond,
		"the listener moved to the new address")
	assert.False(t, answers("127.0.0.1", port), "and left the old one")
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(1), lost.Load(), "once for the address's loss")
	assert.False(t, readFirst.Load(), "the Node was read before the connections were closed")
	close(stop)
	<-done
	assert.False(t, answers("127.0.0.2", port), "stopped")
}

// A listener that can't bind (here, the port is taken) is retried.
func TestMetricsRetriesItsListener(t *testing.T) {
	port := freePort(t)
	taken, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	f := &fakeNode{}
	f.set([]string{"127.0.0.1"}, "127.0.0.1")
	stop := make(chan struct{})
	defer close(stop)
	go runMetrics(log.NewNopLogger(), "127.0.0.1", port, okHandler(), f.localAddrs, f.nodeAddrs, nil, 20*time.Millisecond, stop)
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, taken.Close())
	require.Eventually(t, func() bool { return answers("127.0.0.1", port) }, 5*time.Second, 20*time.Millisecond)
}

// Where the listener moves, both families: the Node's InternalIP of the
// listener's family, only once the node no longer has the old address and
// does have the new one.
func TestMovedHost(t *testing.T) {
	f := &fakeNode{}
	type res struct {
		to   string
		gone bool
	}
	moved := func(host string) res {
		have, gone := hostGone(host, f.localAddrs)
		return res{movedHost(log.NewNopLogger(), host, have, gone, f.nodeAddrs), gone}
	}
	for _, c := range []struct{ old, new, other string }{
		{"198.51.100.100", "198.51.100.102", "2001:db8::2"},
		{"2001:db8::1", "2001:db8::2", "198.51.100.102"},
	} {
		f.set([]string{c.old, c.new}, c.other, c.new)
		assert.Equal(t, res{}, moved(c.old), "%s still on the node", c.old)
		f.set([]string{c.new, c.other}, c.other, c.new)
		assert.Equal(t, res{c.new, true}, moved(c.old), "%s gone: the InternalIP of its family", c.old)
		f.set([]string{c.other}, c.other, c.new)
		assert.Equal(t, res{"", true}, moved(c.old), "%s gone, but the node hasn't %s yet", c.old, c.new)
		f.set([]string{c.new}, c.other)
		assert.Equal(t, res{"", true}, moved(c.old), "the Node has no InternalIP of %s's family", c.old)
	}
	f.set(nil, "198.51.100.102")
	assert.Equal(t, res{}, moved(""), "every address (the allocator)")
	have, gone := hostGone("198.51.100.100", f.localAddrs)
	assert.Equal(t, res{"", true}, res{movedHost(log.NewNopLogger(), "198.51.100.100", have, gone, nil), gone},
		"gone, nothing to follow")
}

// CloseConnections drops the connections of every client built from the
// config, the election's (a copy) included: a request stuck on a dead
// connection comes back at once, retried by client-go on a new one.
func TestCloseConnections(t *testing.T) {
	var hung atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hung.Add(1) <= 2 { // the first request of each client
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfg := &rest.Config{Host: srv.URL}
	c := &Client{conns: rotatingDialer(cfg)}
	main, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	election, err := kubernetes.NewForConfig(rest.CopyConfig(cfg))
	require.NoError(t, err)

	errs := make(chan error, 2)
	for _, cs := range []kubernetes.Interface{main, election} {
		go func(cs kubernetes.Interface) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			errs <- cs.CoreV1().RESTClient().Get().AbsPath("/lease").Do(ctx).Error()
		}(cs)
	}
	require.Eventually(t, func() bool { return hung.Load() == 2 }, 5*time.Second, 10*time.Millisecond, "both requests stuck")
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, errs, "nothing returns while the connections are up")
	start := time.Now()
	c.CloseConnections()
	for i := 0; i < 2; i++ {
		assert.NoError(t, <-errs, "retried on a new connection")
	}
	assert.Less(t, time.Since(start), 5*time.Second, "at once, not at the 10 s deadline")
	assert.Equal(t, int32(4), hung.Load(), "each request dialled again")
}

// A named work queue reports through the metrics provider set in init, and
// build_info names the Go release.
func TestQueueAndBuildMetrics(t *testing.T) {
	q := workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[string](),
		workqueue.TypedRateLimitingQueueConfig[string]{Name: "test-queue"})
	defer q.ShutDown()
	q.Add("a")
	q.Add("b")
	assert.Equal(t, 2.0, testutil.ToFloat64(wqAdds.WithLabelValues("test-queue")))
	assert.Equal(t, 2.0, testutil.ToFloat64(wqDepth.WithLabelValues("test-queue")))
	item, _ := q.Get()
	q.AddRateLimited(item)
	q.Done(item)
	assert.Equal(t, 1.0, testutil.ToFloat64(wqRetries.WithLabelValues("test-queue")))

	assert.Equal(t, 1, testutil.CollectAndCount(buildInfo))
	assert.Equal(t, 1.0, testutil.ToFloat64(buildInfo.WithLabelValues("", "", runtime.Version())),
		"a test binary has no release or commit")
}
