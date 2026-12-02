package meshsync

import (
	"bufio"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsio "github.com/nats-io/nats.go"
)

// fakeNatsServer speaks just enough of the NATS protocol to accept one client
// handshake, then drops it. Every later connection is closed before INFO is
// sent, so the client counts it as a failed reconnect attempt.
type fakeNatsServer struct {
	ln             net.Listener
	failedAttempts atomic.Int32
	wg             sync.WaitGroup
}

func startFakeNatsServer(t *testing.T) *fakeNatsServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeNatsServer{ln: ln}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		s.wg.Wait()
	})
	return s
}

func (s *fakeNatsServer) url() string {
	return "nats://" + s.ln.Addr().String()
}

func (s *fakeNatsServer) serve() {
	defer s.wg.Done()
	first := true
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		if first {
			first = false
			s.handshakeThenDrop(conn)
			continue
		}
		s.failedAttempts.Add(1)
		_ = conn.Close()
	}
}

func (s *fakeNatsServer) handshakeThenDrop(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte(`INFO {"server_id":"fake","version":"2.10.0","max_payload":1048576}` + "\r\n")); err != nil {
		return
	}
	r := bufio.NewReader(conn)
	// The client sends CONNECT followed by PING and waits for PONG.
	for range 2 {
		if _, err := r.ReadString('\n'); err != nil {
			return
		}
	}
	_, _ = conn.Write([]byte("PONG\r\n"))
}

// TestNatsBrokerOptionsSurviveLongOutage guards against the "zombie" state in
// which the NATS client gives up after a bounded number of reconnect attempts
// (60 x 2s, about 2 minutes) and MeshSync keeps running without a broker. Only
// the reconnect timing is shortened so the test runs in milliseconds; the
// reconnect budget comes from natsBrokerOptions.
func TestNatsBrokerOptionsSurviveLongOutage(t *testing.T) {
	const wantAttempts = 70 // more than the old budget of 60

	srv := startFakeNatsServer(t)
	o := natsBrokerOptions(srv.url())

	if o.MaxReconnect != -1 {
		t.Errorf("MaxReconnect = %d, want -1 (infinite) so a long broker outage does not close the connection permanently", o.MaxReconnect)
	}
	if o.RetryOnFailedConnect {
		t.Errorf("RetryOnFailedConnect must stay false so a broken initial connect fails Run visibly")
	}

	nc, err := natsio.Connect(o.URLS[0],
		natsio.Name(o.ConnectionName),
		natsio.MaxReconnects(o.MaxReconnect),
		natsio.RetryOnFailedConnect(o.RetryOnFailedConnect),
		natsio.ReconnectWait(time.Millisecond),
		natsio.ReconnectJitter(0, 0),
	)
	if err != nil {
		t.Fatalf("initial connect to fake server: %v", err)
	}
	t.Cleanup(nc.Close)

	deadline := time.Now().Add(1500 * time.Millisecond)
	for {
		got := srv.failedAttempts.Load()
		if got >= wantAttempts {
			return
		}
		if nc.IsClosed() {
			t.Fatalf("connection closed permanently after %d reconnect attempts (MaxReconnect=%d); want it to keep reconnecting", got, o.MaxReconnect)
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d reconnect attempts observed before deadline; want >= %d", got, wantAttempts)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
