package meshsync

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"go.uber.org/goleak"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func newAssertStatus(t *testing.T, baseURL string) func(path string, expected int) {
	return func(path string, expected int) {
		t.Helper()
		resp, err := http.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() {
			_ = resp.Body.Close()
		}()
		if resp.StatusCode != expected {
			t.Errorf("GET %s: expected status %d, got %d", path, expected, resp.StatusCode)
		}
	}
}

// TestHealthServerReadiness verifies that /healthz always reports OK and
// that /readyz flips from 503 to 200 once markReady is called without a check.
func TestHealthServerReadiness(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()
	assertStatus := newAssertStatus(t, srv.URL)

	assertStatus("/healthz", http.StatusOK)
	assertStatus("/readyz", http.StatusServiceUnavailable)

	h.markReady(nil)

	assertStatus("/healthz", http.StatusOK)
	assertStatus("/readyz", http.StatusOK)
}

// TestHealthServerReadinessFollowsConnectionCheck verifies that once marked
// ready, /readyz tracks the connection check while /healthz stays OK.
func TestHealthServerReadinessFollowsConnectionCheck(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()
	assertStatus := newAssertStatus(t, srv.URL)

	var connected atomic.Bool
	connected.Store(true)
	h.markReady(connected.Load)
	assertStatus("/readyz", http.StatusOK)

	connected.Store(false)
	assertStatus("/readyz", http.StatusServiceUnavailable)
	assertStatus("/healthz", http.StatusOK)

	connected.Store(true)
	assertStatus("/readyz", http.StatusOK)
}

// TestHealthServerMarkReadyNilClearsCheck verifies that markReady(nil) drops a
// previously stored connection check, so /readyz no longer consults it.
func TestHealthServerMarkReadyNilClearsCheck(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()
	assertStatus := newAssertStatus(t, srv.URL)

	h.markReady(func() bool { return false })
	assertStatus("/readyz", http.StatusServiceUnavailable)

	h.markReady(nil)
	assertStatus("/readyz", http.StatusOK)
}

func TestHealthServerStartNilLogDoesNotPanic(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	h := newHealthServer()
	stop := h.start(nil, "127.0.0.1:0")
	stop()
	// Calling stop a second time must be a safe no-op.
	stop()

	errStop := h.start(nil, "127.0.0.1:-1")
	errStop()
}

const testContentTypeJSON = "application/json"

func assertStatuszUnavailable(t *testing.T, url string) {
	t.Helper()
	resp, err := http.Get(url + "/statusz")
	if err != nil {
		t.Fatalf("GET /statusz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /statusz status = %d, want 503", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != testContentTypeJSON {
		t.Fatalf("Content-Type = %q, want %s", ct, testContentTypeJSON)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode 503 /statusz JSON: %v", err)
	}
	if body["status"] != "starting" {
		t.Fatalf("503 /statusz status = %q, want starting", body["status"])
	}
}

func fetchStatusz(t *testing.T, url string) StatusSnapshot {
	t.Helper()
	resp, err := http.Get(url + "/statusz")
	if err != nil {
		t.Fatalf("GET /statusz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /statusz status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != testContentTypeJSON {
		t.Fatalf("Content-Type = %q, want %s", ct, testContentTypeJSON)
	}
	var snap StatusSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode /statusz JSON: %v", err)
	}
	return snap
}

func TestHealthServerStatusz(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()

	// Before a status provider is registered, /statusz returns 503 JSON.
	assertStatuszUnavailable(t, srv.URL)

	want := StatusSnapshot{
		Version:          "v1.0.99",
		ClusterID:        "cluster-xyz",
		DiscoveryMode:    "tiered",
		WatchedResources: []string{podsEntry},
		Tier3Active:      []string{"prometheus"},
		Tier3Delegated:   []string{"istio"},
	}
	var connected atomic.Bool
	connected.Store(true)
	h.markReady(connected.Load)
	h.setStatusProvider(func() StatusSnapshot { return want })

	snap := fetchStatusz(t, srv.URL)
	want.BrokerConnected = true
	if !reflect.DeepEqual(snap, want) {
		t.Fatalf("unexpected /statusz snapshot:\n got: %+v\nwant: %+v", snap, want)
	}

	connected.Store(false)
	if snap := fetchStatusz(t, srv.URL); snap.BrokerConnected {
		t.Fatalf("expected brokerConnected=false when check reports disconnected, got %+v", snap)
	}

	// Clearing the provider returns /statusz to 503.
	h.setStatusProvider(nil)
	assertStatuszUnavailable(t, srv.URL)
}

func fetchMetrics(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want Prometheus text/plain", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics body: %v", err)
	}
	return string(body)
}

func TestHealthServerMetrics(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()

	// Without providers, /metrics still reports broker connectivity cleanly.
	initial := fetchMetrics(t, srv.URL)
	if !strings.Contains(initial, "meshsync_broker_connected 0\n") {
		t.Fatalf("expected meshsync_broker_connected 0, got:\n%s", initial)
	}

	var connected atomic.Bool
	connected.Store(true)
	h.markReady(connected.Load)
	h.setStatusProvider(func() StatusSnapshot {
		return StatusSnapshot{
			WatchedResources: []string{"deployments.v1.apps", podsEntry},
			Tier3Active:      []string{"prometheus"},
			Tier3Delegated:   []string{"istio"},
		}
	})
	h.setMetricsProvider(func() (QueueMetricsSnapshot, bool) {
		return QueueMetricsSnapshot{
			Depth:               3,
			AddsTotal:           12,
			RetriesTotal:        2,
			DropsByReason:       map[string]int64{"queue_full": 5, "a\"b\\c\nd": 1},
			LatencyCount:        10,
			LatencySecondsSum:   0.25,
			WorkDurationCount:   8,
			WorkDurationSeconds: 1.5,
		}, true
	})

	body := fetchMetrics(t, srv.URL)
	for _, want := range []string{
		"meshsync_broker_connected 1\n",
		"meshsync_watched_resources 2\n",
		"meshsync_tier3_active 1\n",
		"meshsync_tier3_delegated 1\n",
		"meshsync_queue_depth 3\n",
		"meshsync_queue_adds_total 12\n",
		"meshsync_queue_retries_total 2\n",
		"# HELP meshsync_queue_drops_total ",
		"# TYPE meshsync_queue_drops_total counter\n",
		`meshsync_queue_drops_total{reason="a\"b\\c\nd"} 1` + "\n",
		`meshsync_queue_drops_total{reason="queue_full"} 5` + "\n",
		`meshsync_queue_drops_total{reason="too_large"} 0` + "\n",
		"meshsync_queue_latency_seconds_sum 0.25\n",
		"meshsync_queue_latency_seconds_count 10\n",
		"meshsync_queue_work_duration_seconds_sum 1.5\n",
		"meshsync_queue_work_duration_seconds_count 8\n",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in /metrics output:\n%s", want, body)
		}
	}

	// Zero drops still emit HELP/TYPE and zero series for known drop reasons.
	h.setMetricsProvider(func() (QueueMetricsSnapshot, bool) {
		return QueueMetricsSnapshot{}, true
	})
	noDrops := fetchMetrics(t, srv.URL)
	for _, want := range []string{
		"# HELP meshsync_queue_drops_total ",
		"# TYPE meshsync_queue_drops_total counter\n",
		`meshsync_queue_drops_total{reason="queue_full"} 0` + "\n",
		`meshsync_queue_drops_total{reason="too_large"} 0` + "\n",
	} {
		if !strings.Contains(noDrops, want) {
			t.Fatalf("missing %q in no-drops /metrics output:\n%s", want, noDrops)
		}
	}

	// Returning ok=false omits queue series entirely instead of reporting zeros.
	h.setMetricsProvider(func() (QueueMetricsSnapshot, bool) {
		return QueueMetricsSnapshot{}, false
	})
	unavailable := fetchMetrics(t, srv.URL)
	if strings.Contains(unavailable, "meshsync_queue_depth") {
		t.Fatalf("expected queue series to be omitted when ok=false, got:\n%s", unavailable)
	}

	connected.Store(false)
	h.setMetricsProvider(nil)
	after := fetchMetrics(t, srv.URL)
	if !strings.Contains(after, "meshsync_broker_connected 0\n") || strings.Contains(after, "meshsync_queue_depth") {
		t.Fatalf("unexpected /metrics after disconnect and clear:\n%s", after)
	}
}

func assertInventoryzUnavailable(t *testing.T, url string) {
	t.Helper()
	resp, err := http.Get(url + "/inventoryz")
	if err != nil {
		t.Fatalf("GET /inventoryz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /inventoryz status = %d, want 503", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != testContentTypeJSON {
		t.Fatalf("Content-Type = %q, want %s", ct, testContentTypeJSON)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode 503 /inventoryz JSON: %v", err)
	}
	if body["status"] != "starting" {
		t.Fatalf("503 /inventoryz status = %q, want starting", body["status"])
	}
}

func TestHealthServerInventoryz(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()

	assertInventoryzUnavailable(t, srv.URL)

	want := InventorySummary{
		TotalObjects: 7,
		Resources: map[string]int{
			"deployments.v1.apps": 2,
			podsEntry:             4,
			`weird"gvr\name`:      1,
		},
	}
	h.setInventoryProvider(func() InventorySummary { return want })

	resp, err := http.Get(srv.URL + "/inventoryz")
	if err != nil {
		t.Fatalf("GET /inventoryz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /inventoryz status = %d, want 200", resp.StatusCode)
	}
	var got InventorySummary
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode /inventoryz JSON: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected /inventoryz payload:\n got: %+v\nwant: %+v", got, want)
	}

	postResp, err := http.Post(srv.URL+"/inventoryz", testContentTypeJSON, nil)
	if err != nil {
		t.Fatalf("POST /inventoryz: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /inventoryz status = %d, want 405", postResp.StatusCode)
	}

	metrics := fetchMetrics(t, srv.URL)
	for _, m := range []string{
		"meshsync_cached_objects_total 7\n",
		"# HELP meshsync_cached_objects ",
		"# TYPE meshsync_cached_objects gauge\n",
		`meshsync_cached_objects{resource="deployments.v1.apps"} 2` + "\n",
		`meshsync_cached_objects{resource="pods.v1."} 4` + "\n",
		`meshsync_cached_objects{resource="weird\"gvr\\name"} 1` + "\n",
	} {
		if !strings.Contains(metrics, m) {
			t.Fatalf("missing %q in /metrics output:\n%s", m, metrics)
		}
	}

	h.setInventoryProvider(nil)
	assertInventoryzUnavailable(t, srv.URL)
	if strings.Contains(fetchMetrics(t, srv.URL), "meshsync_cached_objects") {
		t.Fatalf("expected meshsync_cached_objects to be omitted after clearing provider")
	}
}

func TestHealthServerDedupMetrics(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()

	// When content deduplication is disabled, no dedup series are emitted.
	if strings.Contains(fetchMetrics(t, srv.URL), "meshsync_dedup_") {
		t.Fatalf("expected meshsync_dedup_* to be omitted when provider is unset")
	}

	h.setDedupProvider(func() DedupStats {
		return DedupStats{
			ForwardedTotal:  15,
			SuppressedTotal: 42,
			EvictionsTotal:  3,
			ResetsTotal:     1,
			HashErrorsTotal: 2,
			CacheEntries:    100,
			CacheMaxEntries: 10000,
		}
	})

	metrics := fetchMetrics(t, srv.URL)
	for _, want := range []string{
		"meshsync_dedup_forwarded_total 15\n",
		"meshsync_dedup_suppressed_total 42\n",
		"meshsync_dedup_evictions_total 3\n",
		"meshsync_dedup_resets_total 1\n",
		"meshsync_dedup_hash_errors_total 2\n",
		"meshsync_dedup_cache_entries 100\n",
		"meshsync_dedup_cache_max_entries 10000\n",
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("missing %q in /metrics output:\n%s", want, metrics)
		}
	}

	h.setDedupProvider(nil)
	if strings.Contains(fetchMetrics(t, srv.URL), "meshsync_dedup_") {
		t.Fatalf("expected meshsync_dedup_* to be omitted after clearing provider")
	}
}

func TestHealthServerEventStatsMetrics(t *testing.T) {
	h := newHealthServer()
	srv := httptest.NewServer(h.handler())
	defer srv.Close()

	if strings.Contains(fetchMetrics(t, srv.URL), "meshsync_informer_events_total") {
		t.Fatalf("expected meshsync_informer_events_total to be omitted when provider is unset")
	}

	h.setEventStatsProvider(func() (EventStatsSnapshot, bool) {
		return EventStatsSnapshot{}, false
	})
	if strings.Contains(fetchMetrics(t, srv.URL), "meshsync_informer_events_total") {
		t.Fatalf("expected meshsync_informer_events_total to be omitted when ok=false")
	}

	h.setEventStatsProvider(func() (EventStatsSnapshot, bool) {
		return EventStatsSnapshot{
			Added:               10,
			Updated:             4,
			Deleted:             2,
			SuppressedUnchanged: 15,
			InvalidObject:       1,
			PublishErrors:       3,
		}, true
	})

	metrics := fetchMetrics(t, srv.URL)
	for _, want := range []string{
		"# HELP meshsync_informer_events_total ",
		"# TYPE meshsync_informer_events_total counter\n",
		`meshsync_informer_events_total{event="added"} 10` + "\n",
		`meshsync_informer_events_total{event="deleted"} 2` + "\n",
		`meshsync_informer_events_total{event="invalid_object"} 1` + "\n",
		`meshsync_informer_events_total{event="publish_errors"} 3` + "\n",
		`meshsync_informer_events_total{event="suppressed_unchanged_rv"} 15` + "\n",
		`meshsync_informer_events_total{event="updated"} 4` + "\n",
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("missing %q in /metrics output:\n%s", want, metrics)
		}
	}

	h.setEventStatsProvider(nil)
	if strings.Contains(fetchMetrics(t, srv.URL), "meshsync_informer_events_total") {
		t.Fatalf("expected meshsync_informer_events_total to be omitted after clearing provider")
	}
}

func TestHealthServerStartRapidSequentialBindDoesNotLeak(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	log := newLibTestLogger(t)

	// Reserve and release an ephemeral port, then reuse that exact addr across
	// rapid start/stop cycles; if stop() returned before Serve exited, a
	// subsequent bind would fail with address-already-in-use.
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := probeLn.Addr().String()
	_ = probeLn.Close()

	h := newHealthServer()
	for range 5 {
		stop := h.start(log, addr)
		stop()
	}
}

func TestLibMeshsyncNilLoggerHelpersDoNotPanic(t *testing.T) {
	osCh := make(chan os.Signal)
	waitForShutdown(context.Background(), osCh, nil, 5*time.Millisecond, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waitForShutdown(ctx, osCh, nil, -1, nil)

	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	cr, err := readMeshsyncCR(context.Background(), context.Background(), nil, &mesherykube.Client{DynamicKubeClient: client})
	if err != nil || cr != nil {
		t.Fatalf("readMeshsyncCR = %v, %v, want no CR and no error", cr, err)
	}

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", srv.URL, err)
	}
	if err := connectivityTest(nil, ":"+u.Port(), srv.URL, 0); err == nil {
		t.Fatal("expected connectivityTest to return an error on 503 response")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("expected 1 ping request before timeout, got %d", got)
	}

	normalized := normalizeLogger(nil)
	if normalized == nil {
		t.Fatal("expected normalizeLogger(nil) to return a non-nil logger")
	}
	normalized.Warnf("warning with normalized nil logger")
	existing, err := logger.New("meshsync-test", logger.Options{Format: logger.JsonLogFormat})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	if got := normalizeLogger(existing); got != existing {
		t.Fatal("expected normalizeLogger to preserve non-nil logger")
	}
}
