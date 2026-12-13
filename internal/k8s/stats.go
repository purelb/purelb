// Copyright 2017 Google Inc.
// Copyright 2020-2026 Acnodal Inc.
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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"time"

	"github.com/go-kit/log"

	"purelb.io/internal/logging"

	purelbv2 "purelb.io/pkg/apis/purelb/v2"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const subsystem = "k8s_client"

var (
	updates = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "updates_total",
		Help:      "Number of k8s object updates that have been processed.",
	}, []string{"kind"})

	updateErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "update_errors_total",
		Help:      "Number of k8s object updates that failed for some reason.",
	}, []string{"kind"})

	// crdStale is 1 for an installed PureLB CRD whose release stamp
	// differs from this binary's release (see watchCRDVersions).
	crdStale = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Name:      "crd_stale",
		Help:      "1 if the installed CRD is from another release than this binary, else 0.",
	}, []string{"crd"})

	configLoaded = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Subsystem: subsystem,
		Name:      "config_loaded",
		Help:      "1 if the PureLB configuration was successfully loaded at least once.",
	})

	// buildInfo is always 1; its labels say what this binary is, so a
	// dashboard or alert can tell which nodes run which release.
	buildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: purelbv2.MetricsNamespace,
		Name:      "build_info",
		Help:      "Always 1. release is the image tag the binary was built as, commit its git commit, goversion the Go release that built it.",
	}, []string{"release", "commit", "goversion"})
)

func init() {
	prometheus.MustRegister(updates)
	prometheus.MustRegister(updateErrors)
	prometheus.MustRegister(configLoaded)
	prometheus.MustRegister(crdStale)
	prometheus.MustRegister(buildInfo)
	buildInfo.WithLabelValues(logging.Release(), logging.Commit(), runtime.Version()).Set(1)
}

// metricsAddr joins host and port into a listen address. An IPv6 host
// must be bracketed, or the listener fails with "too many colons".
func metricsAddr(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// RunMetrics runs the metrics and health server on host:port for the life
// of the process. An empty host listens on every address (the allocator).
//
// The node agent's host is its node's address (status.hostIP), and the
// listener follows it: kubelet probes the pod's address, which follows
// the Node's, so a listener left on an address the node no longer has
// (the node was renumbered) fails every probe until kubelet kills the
// container -- 300 s after a kubelet restart, the startup probe's bound.
// Every metricsCheck the node's own addresses are checked for host. Once
// it is gone, lost runs (the agent closes its API connections, which are
// from that address too), and nodeAddrs (the Node's InternalIPs, read
// from the API only then) names the address of the same family to move
// to. A listener that fails, at start or later, is retried on the next
// check: it used to be logged and never retried.
//
// Health shares the metrics listener rather than taking a port of its
// own. Both PureLB manifests already declare 7472, and the probe spec is
// then identical in the BGP and no-BGP variants -- the k8gobgp sidecar's
// 7474 does not exist in a no-BGP install.
func RunMetrics(logger log.Logger, host string, port int, health *Client, nodeAddrs func() ([]string, error), lost func()) {
	runMetrics(logger, host, port, serveMux(logger, health), localAddrs, nodeAddrs, lost, metricsCheck, nil)
}

// metricsCheck is how often the listener checks its address: well inside
// a Lease's 10 s, which lost has to beat. It reads the node's addresses,
// not the API.
const metricsCheck = 2 * time.Second

// runMetrics is RunMetrics, its node's addresses from local, until stop
// closes. Its goroutine alone owns the server.
func runMetrics(logger log.Logger, host string, port int, h http.Handler, local func() (map[netip.Addr]bool, error),
	nodeAddrs func() ([]string, error), lost func(), every time.Duration, stop <-chan struct{}) {
	var srv *http.Server
	wasGone := false
	failed := make(chan *http.Server, 1)
	listen := func() {
		addr := metricsAddr(host, port)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			logging.Info(logger, "op", "metrics", "action", "listen", "addr", addr, "error", err, "msg", "retrying")
			return
		}
		s := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		srv = s
		// "listen" is kept for failures: the e2e harness reads it as a listener down.
		logging.Info(logger, "op", "metrics", "action", "start", "addr", addr, "msg", "listening")
		go func() {
			if err := s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				logging.Info(logger, "op", "metrics", "action", "listen", "addr", addr, "error", err, "msg", "retrying")
				failed <- s
			}
		}()
	}
	listen()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			if srv != nil {
				_ = srv.Close()
			}
			return
		case s := <-failed:
			if s == srv {
				srv = nil
			}
		case <-tick.C:
			// The connections close before the Node is read: the read
			// would wait on the dead ones.
			have, gone := hostGone(host, local)
			if gone && !wasGone && lost != nil {
				logging.Info(logger, "op", "metrics", "action", "lost", "addr", host,
					"msg", "the node no longer has its address; reconnecting to the API")
				lost()
			}
			wasGone = gone
			if to := movedHost(logger, host, have, gone, nodeAddrs); to != "" {
				logging.Info(logger, "op", "metrics", "action", "move", "from", host, "to", to,
					"msg", "the node's address changed; moving the metrics and health listener")
				if srv != nil {
					_ = srv.Close()
					srv = nil
				}
				host, wasGone = to, false
			}
			if srv == nil {
				listen()
			}
		}
	}
}

// hostGone reports whether the node no longer has host, with the node's
// addresses; never for an empty host, or when they can't be read.
func hostGone(host string, local func() (map[netip.Addr]bool, error)) (map[netip.Addr]bool, bool) {
	h, err := netip.ParseAddr(host)
	if err != nil {
		return nil, false
	}
	have, err := local()
	if err != nil || have[h] {
		return have, false
	}
	return have, true
}

// movedHost is the address to move the listener to once host is gone:
// the Node's InternalIP of host's family, once the node (have) has it;
// "" otherwise.
func movedHost(logger log.Logger, host string, have map[netip.Addr]bool, gone bool,
	nodeAddrs func() ([]string, error)) string {
	if !gone || nodeAddrs == nil {
		return ""
	}
	addrs, err := nodeAddrs()
	if err != nil {
		logging.Debug(logger, "op", "metrics", "action", "move", "addr", host, "error", err,
			"msg", "the node no longer has the listener's address, and its Node can't be read")
		return ""
	}
	if to := sameFamily(netip.MustParseAddr(host), addrs); to.IsValid() && to.String() != host && have[to] {
		return to.String()
	}
	return ""
}

// sameFamily is the first of addrs in h's family.
func sameFamily(h netip.Addr, addrs []string) netip.Addr {
	for _, s := range addrs {
		if a, err := netip.ParseAddr(s); err == nil && a.Unmap().Is4() == h.Unmap().Is4() {
			return a.Unmap()
		}
	}
	return netip.Addr{}
}

// localAddrs are the addresses on this host's interfaces (the agent runs
// in the host network namespace).
func localAddrs() (map[netip.Addr]bool, error) {
	ifas, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	have := map[netip.Addr]bool{}
	for _, ifa := range ifas {
		if p, err := netip.ParsePrefix(ifa.String()); err == nil {
			have[p.Addr().Unmap()] = true
		}
	}
	return have, nil
}

// serveMux builds the handler RunMetrics serves.
//
// An explicit mux rather than http.DefaultServeMux: the default is
// process-global, so anything a dependency registers on it would be
// published on this port too, and a test cannot stand up the real
// routing twice in one process.
func serveMux(logger log.Logger, health *Client) *http.ServeMux {
	mux := http.NewServeMux()
	// ContinueOnError: a collector that fails, or a duplicate series,
	// drops what it affects instead of failing the whole scrape with a 500.
	mux.Handle("/metrics", promhttp.InstrumentMetricHandler(prometheus.DefaultRegisterer,
		promhttp.HandlerFor(prometheus.DefaultGatherer, promhttp.HandlerOpts{ErrorHandling: promhttp.ContinueOnError})))
	// Liveness failures are logged at Info: they are rare and a restart
	// follows, so the reason belongs in the log the operator reads after
	// it. Readiness can stay false for as long as the cause lasts, so it
	// logs at Debug rather than once per probe period forever.
	mux.HandleFunc("/healthz", healthHandler(logger, "healthz", health.Live, true))
	mux.HandleFunc("/readyz", healthHandler(logger, "readyz", health.Ready, false))
	return mux
}

// livenessStuckAfter bounds how long the service-sync goroutine may spend
// inside a single sync() before /healthz fails and kubelet restarts the
// container.
//
// Every operation that goroutine performs is already bounded: apiserver
// and sidecar-IPAM calls go through APIContext/poolContext, which cap a
// single call at 10s. This is an order of magnitude above that, so it
// fires for a genuine wedge -- a blocked syscall, an unbounded wait --
// and never for a slow-but-live reconcile.
const livenessStuckAfter = 120 * time.Second

// healthHandler serves one health endpoint: 200 when check returns nil,
// 503 with the reason otherwise.
//
// The reason goes in the response body because kubelet copies it into the
// Unhealthy event, which is the first place an operator looks.
func healthHandler(logger log.Logger, name string, check func() error, logFailure bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		err := check()
		if err == nil {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		if logFailure {
			logging.Info(logger, "op", name, "result", "fail", "error", err)
		} else {
			logging.Debug(logger, "op", name, "result", "fail", "error", err)
		}
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	}
}

// Live reports whether the service-sync goroutine is still turning over.
// It backs /healthz, and also the startupProbe -- see Ready for why that
// probe must not use /readyz.
//
// Being stuck inside one work item is deliberately the only liveness
// condition. Cache sync and apiserver reachability are readiness
// concerns, and lease health and guard stand-down are neither:
// restarting the container fixes none of them, it only adds churn on top
// of whatever is already wrong.
func (c *Client) Live() error {
	// No work item in flight (started 0) is live: the goroutine blocks
	// in queue.Get() for as long as the cluster is quiet, which on a
	// healthy cluster is indefinitely. Stamping a "last progress" time
	// instead would make a quiet cluster indistinguishable from a wedged
	// one.
	if started := c.syncStartedAt.Load(); started != 0 {
		if stuck := time.Since(time.Unix(0, started)); stuck > livenessStuckAfter {
			return fmt.Errorf("service-sync goroutine stuck in one work item for %s", stuck.Round(time.Second))
		}
	}
	// Egress's datapath goroutine is bracketed the same way.
	return c.egressHook().Live()
}

// Ready reports whether this process can act on Services. It backs
// /readyz. Cache sync is the whole condition.
//
// It is deliberately shallow. Readiness gates DaemonSet and Deployment
// rollouts, so every condition added here becomes a condition that can
// wedge an upgrade. Gating it on election lease health and address-guard
// stand-down was tried and reverted: with the guard unable to load
// cluster-wide -- which is its designed fail-closed state -- no agent
// ever reported Ready, so no rollout could complete, including the one
// that would fix it. The e2e suite caught it as two 900s rollout
// timeouts.
//
// Those conditions belong in alerts, where they already are:
// purelb_address_guard_standing_down and purelb_election_lease_healthy
// both have PrometheusRules. k8gobgp reached the same conclusion for BGP
// session state and says so in controllers/gobgpd_health.go.
//
// Also deliberately not "config loaded": a cluster with no ServiceGroups
// yet is a valid state, and gating readiness on config would leave a
// fresh install NotReady forever.
func (c *Client) Ready() error {
	if !c.cachesSynced.Load() {
		return errors.New("informer caches not synced")
	}
	return nil
}
