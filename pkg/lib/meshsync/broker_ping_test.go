package meshsync

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestBrokerPingURL verifies that the monitoring URL is valid for every kind of
// broker host, including IPv6 literals, which need brackets in a URL.
func TestBrokerPingURL(t *testing.T) {
	testCases := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "host name", input: "nats://meshery-nats.meshery:4222", expected: "http://meshery-nats.meshery:8222/connz"},
		{name: "ipv4 address", input: "nats://10.96.0.12:4222", expected: "http://10.96.0.12:8222/connz"},
		{name: "ipv6 address", input: "nats://[fd00:10:96::c]:4222", expected: "http://[fd00:10:96::c]:8222/connz"},
		{name: "ipv6 address with a token", input: "nats://TOKEN@[fd00:10:96::c]:4222", expected: "http://[fd00:10:96::c]:8222/connz"},
		{name: "ipv6 loopback without scheme", input: "[::1]:4222", expected: "http://[::1]:8222/connz"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := brokerPingURL(tc.input, ":8222/connz")
			if err != nil {
				t.Fatalf("brokerPingURL(%q): %v", tc.input, err)
			}
			if got != tc.expected {
				t.Errorf("brokerPingURL(%q) = %q, want %q", tc.input, got, tc.expected)
			}
		})
	}
	if _, err := brokerPingURL("nats://", ":8222/connz"); err == nil {
		t.Error("brokerPingURL accepted a URL without a host")
	}
}

// TestConnectivityTestReachesAnIPv6Broker runs the connectivity test against a
// monitoring endpoint that listens on the IPv6 loopback address.
func TestConnectivityTestReachesAnIPv6Broker(t *testing.T) {
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback not available: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()

	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	if err := connectivityTest(newLibTestLogger(t), ":"+port+"/connz", "nats://[::1]:4222", 2*time.Second); err != nil {
		t.Fatalf("connectivityTest with an IPv6 broker: %v", err)
	}
}

func TestBrokerPingURLsMultiServerSeedList(t *testing.T) {
	got, err := brokerPingURLs("nats://nats-0:4222, nats-1:4222 , tls://user:pass@nats-2:4222", ":8222/connz")
	if err != nil {
		t.Fatalf("brokerPingURLs unexpected error: %v", err)
	}
	want := []string{
		"http://nats-0:8222/connz",
		"http://nats-1:8222/connz",
		"http://nats-2:8222/connz",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("brokerPingURLs = %v, want %v", got, want)
	}

	for _, bad := range []string{"", "nats://a:4222,", "nats://a:4222,nats://"} {
		if urls, err := brokerPingURLs(bad, ":8222/connz"); err == nil {
			t.Fatalf("brokerPingURLs(%q) = %v, nil; want error", bad, urls)
		}
	}
}

func TestConnectivityTestMultiServerSeedList(t *testing.T) {
	unhealthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthySrv.Close()

	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"num_connections":1}`))
	}))
	defer healthySrv.Close()

	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()

	// First endpoint returns 503, second returns 200: probeAnyBrokerPingURL must succeed.
	if failedURL, err := probeAnyBrokerPingURL(client, []string{unhealthySrv.URL, healthySrv.URL}); err != nil {
		t.Fatalf("probeAnyBrokerPingURL failed at %s: %v", failedURL, err)
	}

	healthyHostPort := healthySrv.Listener.Addr().String()
	_, healthyPort, err := net.SplitHostPort(healthyHostPort)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", healthyHostPort, err)
	}

	// healthySrv binds 127.0.0.1 only, so the first seed, on the IPv6 loopback,
	// fails at once while the second succeeds. Another 127.x address would hang
	// on macOS, which configures only 127.0.0.1.
	seedList := "nats://[::1]:" + healthyPort + ", nats://" + healthyHostPort
	if err := connectivityTest(newLibTestLogger(t), ":"+healthyPort+"/connz", seedList, 2*time.Second); err != nil {
		t.Fatalf("connectivityTest with one healthy seed in multi-server list failed: %v", err)
	}

	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed probe port: %v", err)
	}
	_, closedPort, err := net.SplitHostPort(closedLn.Addr().String())
	_ = closedLn.Close()
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	if err := connectivityTest(newLibTestLogger(t), ":"+closedPort+"/connz", seedList, 0); err == nil {
		t.Fatal("expected connectivityTest to fail when all seed endpoints are unreachable")
	}
}

func testRecoveringBroker(t *testing.T, healthyAt int32, timeout time.Duration, wantHits int32) (string, error) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) < healthyAt {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	port := strconv.Itoa(server.Listener.Addr().(*net.TCPAddr).Port)
	err := connectivityTest(nil, ":"+port+"/connz", "nats://127.0.0.1:4222", timeout)
	if got := hits.Load(); got != wantHits {
		t.Errorf("broker requests = %d, want %d", got, wantHits)
	}
	return server.URL + "/connz", err
}

func TestConnectivityTestDoesNotAcceptLateRecovery(t *testing.T) {
	url, err := testRecoveringBroker(t, 2, 100*time.Millisecond, 1)
	if err == nil || !strings.Contains(err.Error(), "did not succeed within 100ms: "+url) {
		t.Fatalf("expected broker timeout, got %v", err)
	}
	if cause := errors.Unwrap(err); cause == nil || !strings.Contains(cause.Error(), "503") {
		t.Errorf("expected wrapped HTTP 503, got %v", cause)
	}
}

func TestConnectivityTestRecoveryWithinTimeout(t *testing.T) {
	if _, err := testRecoveringBroker(t, 2, 3*time.Second, 2); err != nil {
		t.Fatalf("expected successful retry, got %v", err)
	}
}

func TestConnectivityTestZeroTimeout(t *testing.T) {
	if _, err := testRecoveringBroker(t, 1, 0, 1); err != nil {
		t.Fatalf("expected successful initial probe, got %v", err)
	}
	if _, err := testRecoveringBroker(t, 2, 0, 1); err == nil {
		t.Fatal("expected initial probe failure")
	}
}

func TestProbeAnyBrokerPingURLUntilStopsAtDeadline(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer slowSrv.Close()

	var secondHits atomic.Int32
	secondSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer secondSrv.Close()

	client := &http.Client{Timeout: brokerPingTimeout}
	defer client.CloseIdleConnections()

	start := time.Now()
	failedURL, err := probeAnyBrokerPingURLUntil(client, []string{slowSrv.URL, secondSrv.URL}, time.Now().Add(120*time.Millisecond), "", nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected probeAnyBrokerPingURLUntil to fail when deadline expires on first slow seed")
	}
	if failedURL != slowSrv.URL {
		t.Fatalf("failedURL = %q, want %q", failedURL, slowSrv.URL)
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("probeAnyBrokerPingURLUntil took %s, expected it to stop at deadline", elapsed)
	}
	if got := secondHits.Load(); got != 0 {
		t.Fatalf("expected second seed not to be probed after deadline, got %d hits", got)
	}
}

func TestCreateNatsBrokerHandlerNilLoggerDoesNotPanic(t *testing.T) {
	natsSrv := startLiveFakeNatsServer(t)
	pingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer pingSrv.Close()

	_, pingPort, err := net.SplitHostPort(pingSrv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	br, err := createNatsBrokerHandler(nil, ":"+pingPort+"/connz", "nats://"+natsSrv.ln.Addr().String())
	if err != nil {
		t.Fatalf("createNatsBrokerHandler(nil): %v", err)
	}
	defer br.CloseConnection()
}
