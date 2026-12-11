package meshsync

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/logger"
	"go.uber.org/goleak"
)

// TestBrokerHost verifies that the host part of a broker URL is extracted
// correctly regardless of scheme, credentials (userinfo) or port.
func TestBrokerHost(t *testing.T) {
	const expectedHost = "host"
	testCases := []struct {
		name      string
		input     string
		expected  string
		expectErr bool
	}{
		{
			name:     "host and port without scheme",
			input:    "host:4222",
			expected: expectedHost,
		},
		{
			name:     "scheme prefixed",
			input:    "nats://host:4222",
			expected: expectedHost,
		},
		{
			name:     "token as userinfo",
			input:    "nats://TOKEN@host:4222",
			expected: expectedHost,
		},
		{
			name:     "user and password with tls scheme",
			input:    "tls://user:pass@host:4222",
			expected: expectedHost,
		},
		{
			name:     "ipv6 literal",
			input:    "nats://[::1]:4222",
			expected: "::1",
		},
		{
			name:     "bare host",
			input:    "host",
			expected: expectedHost,
		},
		{
			name:      "empty string",
			input:     "",
			expectErr: true,
		},
		{
			name:      "scheme without host",
			input:     "nats://",
			expectErr: true,
		},
		{
			name:      "invalid character in host",
			input:     "nats://ho st:4222",
			expectErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			host, err := brokerHost(tc.input)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got host %q", tc.input, host)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for input %q: %v", tc.input, err)
			}
			if host != tc.expected {
				t.Errorf("expected host %q for input %q, got %q", tc.expected, tc.input, host)
			}
		})
	}
}

func newLibTestLogger(t *testing.T) logger.Handler {
	t.Helper()
	log, err := logger.New("lib-meshsync-test", logger.Options{})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	return log
}

func TestWaitForShutdownDoesNotLeakTimerOnEarlyCancel(t *testing.T) {
	log := newLibTestLogger(t)
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	ctx, cancel := context.WithCancel(context.Background())
	osCh := make(chan os.Signal, 1)

	done := make(chan struct{})
	go func() {
		defer close(done)
		waitForShutdown(ctx, osCh, time.Hour, log)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitForShutdown did not exit promptly after context cancel")
	}
}

func TestWaitForShutdownStopsAfterDuration(t *testing.T) {
	log := newLibTestLogger(t)
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	osCh := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitForShutdown(context.Background(), osCh, 15*time.Millisecond, log)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waitForShutdown did not exit after stopAfter elapsed")
	}
}

func TestConnectivityTestStopsOnContextCancel(t *testing.T) {
	log := newLibTestLogger(t)
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	firstPing := make(chan struct{})
	var firstPingOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		firstPingOnce.Do(func() { close(firstPing) })
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server url: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- connectivityTest(ctx, log, ":"+u.Port()+"/connz", u.Hostname()+":4222", 10*time.Second)
	}()

	select {
	case <-firstPing:
	case <-time.After(5 * time.Second):
		t.Fatal("connectivityTest did not attempt initial broker ping")
	}

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("connectivityTest did not exit promptly after context cancel")
	}
}

func TestPingBrokerNilContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	//nolint:staticcheck // intentionally verifies nil context does not panic
	if err := pingBroker(nil, srv.URL); err != nil {
		t.Fatalf("expected nil error on 200 OK with nil context, got %v", err)
	}
}
