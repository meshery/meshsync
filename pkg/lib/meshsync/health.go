package meshsync

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/internal/pipeline"
	meshsyncpkg "github.com/meshery/meshsync/meshsync"
	"github.com/sirupsen/logrus"
	gormlogger "gorm.io/gorm/logger"
)

type noopLogger struct{}

func (noopLogger) Info(...interface{})                  {}
func (noopLogger) Infof(string, ...interface{})         {}
func (noopLogger) Debug(...interface{})                 {}
func (noopLogger) Debugf(string, ...interface{})        {}
func (noopLogger) Warn(error)                           {}
func (noopLogger) Warnf(string, ...interface{})         {}
func (noopLogger) Error(error)                          {}
func (noopLogger) Errorf(string, ...interface{})        {}
func (noopLogger) Fatal(error)                          {}
func (noopLogger) Fatalf(string, ...interface{})        {}
func (noopLogger) SetLevel(logrus.Level)                {}
func (noopLogger) GetLevel() logrus.Level               { return logrus.PanicLevel }
func (noopLogger) UpdateLogOutput(io.Writer)            {}
func (noopLogger) UpdateErrorLogOutput(io.Writer)       {}
func (noopLogger) ControllerLogger() logr.Logger        { return logr.Discard() }
func (noopLogger) DatabaseLogger() gormlogger.Interface { return gormlogger.Discard }

func normalizeLogger(log logger.Handler) logger.Handler {
	if log != nil {
		return log
	}
	return noopLogger{}
}

func logInfo(log logger.Handler, args ...any) {
	if log != nil {
		log.Info(args...)
	}
}

func logInfof(log logger.Handler, format string, args ...any) {
	if log != nil {
		log.Infof(format, args...)
	}
}

func logWarnf(log logger.Handler, format string, args ...any) {
	if log != nil {
		log.Warnf(format, args...)
	}
}

func logDebug(log logger.Handler, args ...any) {
	if log != nil {
		log.Debug(args...)
	}
}

func logDebugf(log logger.Handler, format string, args ...any) {
	if log != nil {
		log.Debugf(format, args...)
	}
}

func logError(log logger.Handler, err error) {
	if log != nil {
		log.Error(err)
	}
}

// StatusSnapshot re-exports meshsync.StatusSnapshot for callers of the
// library package.
type StatusSnapshot = meshsyncpkg.StatusSnapshot

// QueueMetricsSnapshot re-exports output.QueueMetricsSnapshot for callers of
// the library package.
type QueueMetricsSnapshot = output.QueueMetricsSnapshot

// InventorySummary re-exports meshsync.InventorySummary for callers of the
// library package.
type InventorySummary = meshsyncpkg.InventorySummary

// DedupStats re-exports output.DedupStats for callers of the library package.
type DedupStats = output.DedupStats

// EventStatsSnapshot re-exports pipeline.EventStatsSnapshot for callers of the
// library package.
type EventStatsSnapshot = pipeline.EventStatsSnapshot

// healthServer exposes minimal liveness, readiness, discovery status,
// inventory counts, and Prometheus metrics endpoints:
//
//   - GET /healthz always returns 200 and only signals that the process
//     is alive.
//   - GET /readyz returns 503 until markReady has been called (i.e. the
//     broker handler has been created successfully). After that it returns
//     200, unless markReady was given a check function that currently
//     reports false (e.g. the broker connection is down), in which case it
//     returns 503 again until the check recovers.
//   - GET /statusz returns a read-only JSON snapshot of live discovery state
//     (503 until setStatusProvider is registered).
//   - GET /inventoryz returns read-only JSON cached object counts per resource
//     (503 until setInventoryProvider is registered).
//   - GET /metrics exposes lightweight Prometheus text-format metrics backed
//     by QueueMetrics and the existing health/status/inventory callbacks.
type healthServer struct {
	ready atomic.Bool
	// check is optional; nil means "ready as soon as markReady is called".
	check        atomic.Pointer[func() bool]
	statusFn     atomic.Pointer[func() StatusSnapshot]
	metricsFn    atomic.Pointer[func() (QueueMetricsSnapshot, bool)]
	inventoryFn  atomic.Pointer[func() InventorySummary]
	dedupFn      atomic.Pointer[func() DedupStats]
	eventStatsFn atomic.Pointer[func() (EventStatsSnapshot, bool)]
}

func newHealthServer() *healthServer {
	return &healthServer{}
}

// setStatusProvider registers the callback used by GET /statusz. Passing nil
// clears any previously registered provider.
func (h *healthServer) setStatusProvider(fn func() StatusSnapshot) {
	if fn != nil {
		h.statusFn.Store(&fn)
	} else {
		h.statusFn.Store(nil)
	}
}

// setMetricsProvider registers the callback used by GET /metrics. Returning
// ok=false omits the queue metric series instead of publishing zeros. Passing
// nil clears any previously registered provider.
func (h *healthServer) setMetricsProvider(fn func() (QueueMetricsSnapshot, bool)) {
	if fn != nil {
		h.metricsFn.Store(&fn)
	} else {
		h.metricsFn.Store(nil)
	}
}

// setInventoryProvider registers the callback used by GET /inventoryz and the
// cached-object gauges on GET /metrics. Passing nil clears any previously
// registered provider.
func (h *healthServer) setInventoryProvider(fn func() InventorySummary) {
	if fn != nil {
		h.inventoryFn.Store(&fn)
	} else {
		h.inventoryFn.Store(nil)
	}
}

// setDedupProvider registers the callback used to emit meshsync_dedup_*
// series on GET /metrics. Passing nil clears any previously registered
// provider so the series are omitted when content deduplication is disabled.
func (h *healthServer) setDedupProvider(fn func() DedupStats) {
	if fn != nil {
		h.dedupFn.Store(&fn)
	} else {
		h.dedupFn.Store(nil)
	}
}

// setEventStatsProvider registers the callback used to emit
// meshsync_informer_events_total on GET /metrics. Returning ok=false omits the
// series instead of publishing misleading zeros before discovery initializes
// a recorder. Passing nil clears any previously registered provider.
func (h *healthServer) setEventStatsProvider(fn func() (EventStatsSnapshot, bool)) {
	if fn != nil {
		h.eventStatsFn.Store(&fn)
	} else {
		h.eventStatsFn.Store(nil)
	}
}

// markReady flips the readiness flag so that /readyz starts returning 200.
// isConnected, if non-nil, is consulted on every /readyz request afterwards;
// a nil isConnected clears any previously stored check.
// It is stored before the flag flips so a reader that sees ready also sees it.
func (h *healthServer) markReady(isConnected func() bool) {
	if isConnected != nil {
		h.check.Store(&isConnected)
	} else {
		h.check.Store(nil)
	}
	h.ready.Store(true)
}

// handler returns the http.Handler serving the health endpoints.
func (h *healthServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !h.ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
			return
		}
		if check := h.check.Load(); check != nil && !(*check)() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("broker disconnected"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/statusz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fn := h.statusFn.Load()
		if fn == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "starting"})
			return
		}
		snap := (*fn)()
		if check := h.check.Load(); check != nil {
			snap.BrokerConnected = (*check)()
		} else {
			snap.BrokerConnected = h.ready.Load()
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(snap)
	})
	mux.HandleFunc("GET /inventoryz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fn := h.inventoryFn.Load()
		if fn == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "starting"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode((*fn)())
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, h.formatPrometheusMetrics())
	})
	return mux
}

func (h *healthServer) brokerConnectedValue() int {
	connected := h.ready.Load()
	if check := h.check.Load(); check != nil {
		connected = (*check)()
	}
	if connected {
		return 1
	}
	return 0
}

func (h *healthServer) formatPrometheusMetrics() string {
	var b strings.Builder
	writeGauge(&b, "meshsync_broker_connected", "Whether MeshSync is connected to its broker (1 = connected, 0 = disconnected).", float64(h.brokerConnectedValue()))

	if fn := h.statusFn.Load(); fn != nil {
		snap := (*fn)()
		writeGauge(&b, "meshsync_watched_resources", "Number of resources currently tracked by MeshSync informers.", float64(len(snap.WatchedResources)))
		writeGauge(&b, "meshsync_tier3_active", "Number of active Tier-3 discovery pipelines.", float64(len(snap.Tier3Active)))
		writeGauge(&b, "meshsync_tier3_delegated", "Number of delegated Tier-3 infrastructure entries.", float64(len(snap.Tier3Delegated)))
	}

	if fn := h.metricsFn.Load(); fn != nil {
		if snap, ok := (*fn)(); ok {
			writeQueueMetrics(&b, snap)
		}
	}

	if fn := h.inventoryFn.Load(); fn != nil {
		writeInventoryMetrics(&b, (*fn)())
	}

	if fn := h.dedupFn.Load(); fn != nil {
		writeDedupMetrics(&b, (*fn)())
	}

	if fn := h.eventStatsFn.Load(); fn != nil {
		if snap, ok := (*fn)(); ok {
			writeEventStatsMetrics(&b, snap)
		}
	}
	return b.String()
}

func writeEventStatsMetrics(b *strings.Builder, s EventStatsSnapshot) {
	fmt.Fprintf(b, "# HELP meshsync_informer_events_total Total number of Kubernetes informer boundary events observed by MeshSync.\n")
	fmt.Fprintf(b, "# TYPE meshsync_informer_events_total counter\n")
	fmt.Fprintf(b, "meshsync_informer_events_total{event=\"added\"} %d\n", s.Added)
	fmt.Fprintf(b, "meshsync_informer_events_total{event=\"deleted\"} %d\n", s.Deleted)
	fmt.Fprintf(b, "meshsync_informer_events_total{event=\"invalid_object\"} %d\n", s.InvalidObject)
	fmt.Fprintf(b, "meshsync_informer_events_total{event=\"publish_errors\"} %d\n", s.PublishErrors)
	fmt.Fprintf(b, "meshsync_informer_events_total{event=\"suppressed_unchanged_rv\"} %d\n", s.SuppressedUnchanged)
	fmt.Fprintf(b, "meshsync_informer_events_total{event=\"updated\"} %d\n", s.Updated)
}

func writeDedupMetrics(b *strings.Builder, s DedupStats) {
	writeCounter(b, "meshsync_dedup_forwarded_total", "Total number of writes successfully forwarded by ContentDeduplicatorWriter.", s.ForwardedTotal)
	writeCounter(b, "meshsync_dedup_suppressed_total", "Total number of ADD/UPDATE writes suppressed as byte-identical by ContentDeduplicatorWriter.", s.SuppressedTotal)
	writeCounter(b, "meshsync_dedup_evictions_total", "Total number of LRU entries evicted by ContentDeduplicatorWriter.", s.EvictionsTotal)
	writeCounter(b, "meshsync_dedup_resets_total", "Total number of times ContentDeduplicatorWriter cleared its cache on Reset.", s.ResetsTotal)
	writeCounter(b, "meshsync_dedup_hash_errors_total", "Total number of resource hash errors that fell back to forwarding.", s.HashErrorsTotal)
	writeGauge(b, "meshsync_dedup_cache_entries", "Current number of entries cached in ContentDeduplicatorWriter.", float64(s.CacheEntries))
	writeGauge(b, "meshsync_dedup_cache_max_entries", "Maximum number of entries allowed in ContentDeduplicatorWriter.", float64(s.CacheMaxEntries))
}

func writeInventoryMetrics(b *strings.Builder, inv InventorySummary) {
	writeGauge(b, "meshsync_cached_objects_total", "Total number of objects currently cached in MeshSync informer stores.", float64(inv.TotalObjects))
	fmt.Fprintf(b, "# HELP meshsync_cached_objects Number of objects currently cached per watched resource.\n")
	fmt.Fprintf(b, "# TYPE meshsync_cached_objects gauge\n")
	for _, resource := range slices.Sorted(maps.Keys(inv.Resources)) {
		fmt.Fprintf(b, "meshsync_cached_objects{resource=\"%s\"} %d\n", escapePromLabel(resource), inv.Resources[resource])
	}
}

func writeQueueMetrics(b *strings.Builder, m QueueMetricsSnapshot) {
	writeGauge(b, "meshsync_queue_depth", "Current depth of MeshSync's output workqueue.", float64(m.Depth))
	writeCounter(b, "meshsync_queue_adds_total", "Total number of items added to MeshSync's output workqueue.", m.AddsTotal)
	writeCounter(b, "meshsync_queue_retries_total", "Total number of item retries in MeshSync's output workqueue.", m.RetriesTotal)

	drops := map[string]int64{
		output.DropReasonQueueFull: 0,
		output.DropReasonTooLarge:  0,
	}
	maps.Copy(drops, m.DropsByReason)
	fmt.Fprintf(b, "# HELP meshsync_queue_drops_total Total number of items dropped by MeshSync's output queue.\n")
	fmt.Fprintf(b, "# TYPE meshsync_queue_drops_total counter\n")
	for _, reason := range slices.Sorted(maps.Keys(drops)) {
		fmt.Fprintf(b, "meshsync_queue_drops_total{reason=\"%s\"} %d\n", escapePromLabel(reason), drops[reason])
	}

	fmt.Fprintf(b, "# HELP meshsync_queue_latency_seconds Time items spent waiting in MeshSync's output queue.\n")
	fmt.Fprintf(b, "# TYPE meshsync_queue_latency_seconds summary\n")
	fmt.Fprintf(b, "meshsync_queue_latency_seconds_sum %g\n", m.LatencySecondsSum)
	fmt.Fprintf(b, "meshsync_queue_latency_seconds_count %d\n", m.LatencyCount)

	fmt.Fprintf(b, "# HELP meshsync_queue_work_duration_seconds Time spent processing items from MeshSync's output queue.\n")
	fmt.Fprintf(b, "# TYPE meshsync_queue_work_duration_seconds summary\n")
	fmt.Fprintf(b, "meshsync_queue_work_duration_seconds_sum %g\n", m.WorkDurationSeconds)
	fmt.Fprintf(b, "meshsync_queue_work_duration_seconds_count %d\n", m.WorkDurationCount)
}

func writeGauge(b *strings.Builder, name, help string, value float64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", name, help, name, name, value)
}

func writeCounter(b *strings.Builder, name, help string, value int64) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, value)
}

func escapePromLabel(v string) string {
	r := strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
	return r.Replace(v)
}

// start binds addr synchronously, serves the health endpoints in a background
// goroutine, and returns an idempotent stop function that closes the listener
// and waits for the serving goroutine to exit. A bind or serve failure is
// logged and otherwise ignored: health reporting must never take the process
// down.
func (h *healthServer) start(log logger.Handler, addr string) func() {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logWarnf(log, "meshsync: health endpoints server on %s failed to listen: %v", addr, err)
		return func() {}
	}
	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           h.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	logInfof(log, "meshsync: health endpoints /healthz, /readyz, and /statusz listening on %s", ln.Addr().String())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logWarnf(log, "meshsync: health endpoints server on %s stopped: %v", ln.Addr().String(), serveErr)
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			if closeErr := srv.Close(); closeErr != nil {
				logWarnf(log, "meshsync: health endpoints server close failed: %v", closeErr)
			}
			<-done
		})
	}
}
