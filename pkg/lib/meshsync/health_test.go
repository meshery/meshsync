package meshsync

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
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
	h := newHealthServer()
	stop := h.start(nil, "127.0.0.1:0")
	stop()

	errStop := h.start(nil, "127.0.0.1:-1")
	time.Sleep(20 * time.Millisecond)
	errStop()
}

func TestLibMeshsyncNilLoggerHelpersDoNotPanic(t *testing.T) {
	osCh := make(chan os.Signal)
	waitForShutdown(context.Background(), osCh, 5*time.Millisecond, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waitForShutdown(ctx, osCh, -1, nil)

	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	if useCRD := determineUseCRDFlag(startingOptions(), nil, &mesherykube.Client{DynamicKubeClient: client}); useCRD {
		t.Fatal("expected determineUseCRDFlag to return false when no MeshSync CR exists")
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
