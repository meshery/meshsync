package meshsync

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	meshkiterrors "github.com/meshery/meshkit/errors"
	httpstreamspdy "k8s.io/apimachinery/pkg/util/httpstream/spdy"
)

func TestConfigureSessionAwareSPDYDialerPreservesDialerSettings(t *testing.T) {
	base := &net.Dialer{Timeout: 7 * time.Second, KeepAlive: 11 * time.Second}
	roundTripper := &httpstreamspdy.SpdyRoundTripper{Dialer: base}

	if err := configureSessionAwareSPDYDialer(context.Background(), roundTripper); err != nil {
		t.Fatalf("configure session-aware SPDY dialer: %v", err)
	}
	if roundTripper.Dialer == base {
		t.Fatal("session-aware SPDY dialer reused the original dialer")
	}
	if roundTripper.Dialer.Timeout != base.Timeout {
		t.Errorf("dial timeout = %s, want %s", roundTripper.Dialer.Timeout, base.Timeout)
	}
	if roundTripper.Dialer.KeepAlive != base.KeepAlive {
		t.Errorf("keep-alive = %s, want %s", roundTripper.Dialer.KeepAlive, base.KeepAlive)
	}
}

func TestConfigureSessionAwareSPDYDialerPreservesSOCKS5DefaultTimeout(t *testing.T) {
	roundTripper := &httpstreamspdy.SpdyRoundTripper{}

	if err := configureSessionAwareSPDYDialer(context.Background(), roundTripper); err != nil {
		t.Fatalf("configure session-aware SPDY dialer: %v", err)
	}
	if got, want := roundTripper.Dialer.Timeout, 30*time.Second; got != want {
		t.Errorf("default SOCKS5 dial timeout = %s, want %s", got, want)
	}
}

func TestConfigureSessionAwareSPDYDialerRejectsUnexpectedUpgrader(t *testing.T) {
	err := configureSessionAwareSPDYDialer(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "unexpected SPDY upgrader type") {
		t.Fatalf("configureSessionAwareSPDYDialer error = %v, want an unexpected upgrader type error", err)
	}
	if got, want := meshkiterrors.GetCode(err), ErrUnexpectedSPDYUpgraderTypeCode; got != want {
		t.Fatalf("configureSessionAwareSPDYDialer error code = %q, want %q", got, want)
	}
}

func TestSessionAwareDialerStaysOpenUntilStreamContextCancels(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on IPv4 localhost: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	assertSessionAwareDialerLifetime(t, listener, "tcp4", listener.Addr().String())
}

func TestSessionAwareDialerStaysOpenForDualStackLocalhost(t *testing.T) {
	requireDualStackLocalhost(t)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on IPv4 localhost: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	target := net.JoinHostPort("localhost", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	assertSessionAwareDialerLifetime(t, listener, "tcp", target)
}

func requireDualStackLocalhost(t *testing.T) {
	t.Helper()
	lookupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(lookupCtx, "ip", "localhost")
	if err != nil {
		t.Skipf("localhost lookup unavailable: %v", err)
	}

	var hasIPv4, hasIPv6 bool
	for _, ip := range ips {
		if ip.To4() != nil {
			hasIPv4 = true
		} else if ip.To16() != nil {
			hasIPv6 = true
		}
	}
	if !hasIPv4 || !hasIPv6 {
		t.Skip("localhost does not resolve to both IPv4 and IPv6 addresses")
	}
}

func assertSessionAwareDialerLifetime(t *testing.T, listener net.Listener, network, address string) {
	t.Helper()
	serverConnCh := acceptConnection(t, listener)

	streamCtx, cancelStream := context.WithCancel(context.Background())
	defer cancelStream()
	dialCtx, cancelDial := context.WithCancel(context.Background())
	defer cancelDial()
	clientConn, err := sessionAwareDialer(streamCtx, nil).DialContext(
		dialCtx,
		network,
		address,
	)
	if err != nil {
		t.Fatalf("dial localhost connection: %v", err)
	}
	t.Cleanup(func() { _ = clientConn.Close() })

	serverConn := receiveConnection(t, serverConnCh)
	t.Cleanup(func() { _ = serverConn.Close() })
	assertConnectionOpen(t, clientConn, serverConn)
	assertDialContextCancellationKeepsConnectionOpen(t, serverConn, cancelDial)
	assertStreamContextClosesConnection(t, serverConn, cancelStream)
}

func acceptConnection(t *testing.T, listener net.Listener) <-chan acceptResult {
	t.Helper()
	accepted := make(chan acceptResult, 1)
	go func() {
		conn, err := listener.Accept()
		accepted <- acceptResult{conn: conn, err: err}
	}()
	return accepted
}

type acceptResult struct {
	conn net.Conn
	err  error
}

func receiveConnection(t *testing.T, accepted <-chan acceptResult) net.Conn {
	t.Helper()
	select {
	case result := <-accepted:
		if result.err != nil {
			t.Fatalf("accept localhost connection: %v", result.err)
		}
		return result.conn
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the IPv4 connection")
		return nil
	}
}

func assertConnectionOpen(t *testing.T, clientConn, serverConn net.Conn) {
	t.Helper()
	if err := clientConn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set client deadline: %v", err)
	}
	if _, err := clientConn.Write([]byte("open")); err != nil {
		t.Fatalf("write on healthy dialed connection: %v", err)
	}
	buf := make([]byte, len("open"))
	if _, err := io.ReadFull(serverConn, buf); err != nil {
		t.Fatalf("read from healthy dialed connection: %v", err)
	}
	if got := string(buf); got != "open" {
		t.Fatalf("data on healthy dialed connection = %q, want %q", got, "open")
	}
}

func assertStreamContextClosesConnection(t *testing.T, serverConn net.Conn, cancelStream context.CancelFunc) {
	t.Helper()
	closed := make(chan error, 1)
	go func() {
		_, readErr := serverConn.Read(make([]byte, 1))
		closed <- readErr
	}()
	cancelStream()
	select {
	case err := <-closed:
		if err == nil {
			t.Fatal("server-side read succeeded after stream context cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream context cancellation did not close the dialed connection")
	}
}

func assertDialContextCancellationKeepsConnectionOpen(t *testing.T, serverConn net.Conn, cancelDial context.CancelFunc) {
	t.Helper()
	if err := serverConn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatalf("set server read deadline: %v", err)
	}
	cancelDial()
	if _, err := serverConn.Read(make([]byte, 1)); err == nil {
		t.Fatal("server-side read succeeded after dial context cancellation")
	} else if netErr, ok := err.(net.Error); !ok || !netErr.Timeout() {
		t.Fatalf("server-side read after dial context cancellation = %v, want timeout", err)
	}
	if err := serverConn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear server read deadline: %v", err)
	}
}
