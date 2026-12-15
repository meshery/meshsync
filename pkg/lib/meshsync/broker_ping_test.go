package meshsync

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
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
