package meshsync

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
