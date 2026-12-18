package meshsync

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newFakeKubeAPI serves the kube-system namespace with the requested status
// and returns 404 Status for other requests, allowing discovery to run without a cluster.
func newFakeKubeAPI(t *testing.T, namespaceStatus int) []byte {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/namespaces/kube-system" {
			if namespaceStatus != http.StatusOK {
				w.WriteHeader(namespaceStatus)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`))
				return
			}
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"test-cluster-id"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	t.Cleanup(srv.Close)
	return fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user:
    token: fake
`, srv.URL)
}

// liveFakeNatsServer accepts one NATS client, keeps the connection open
// (answering PINGs) and closes clientGone when the client hangs up.
type liveFakeNatsServer struct {
	ln         net.Listener
	clientGone chan struct{}
	wg         sync.WaitGroup
	mu         sync.Mutex
	conn       net.Conn
}

func startLiveFakeNatsServer(t *testing.T) *liveFakeNatsServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &liveFakeNatsServer{ln: ln, clientGone: make(chan struct{})}
	s.wg.Add(1)
	go s.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		// Also drop the client connection, so serve's read unblocks even when
		// the code under test failed to close it.
		s.mu.Lock()
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

func (s *liveFakeNatsServer) serve() {
	defer s.wg.Done()
	conn, err := s.ln.Accept()
	if err != nil {
		return
	}
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	defer func() { _ = conn.Close() }()
	defer close(s.clientGone)
	if _, err := conn.Write([]byte(`INFO {"server_id":"fake","version":"2.10.0","max_payload":1048576}` + "\r\n")); err != nil {
		return
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return // client closed the connection
		}
		if strings.HasPrefix(line, "PING") {
			if _, err := conn.Write([]byte("PONG\r\n")); err != nil {
				return
			}
		}
	}
}

// recordingBroker is a caller-supplied broker that records CloseConnection.
type recordingBroker struct {
	broker.Handler
	closed atomic.Bool
}

func (b *recordingBroker) CloseConnection() {
	b.closed.Store(true)
	b.Handler.CloseConnection()
}

func runUntilCancelled(t *testing.T, namespaceStatus int, opts ...OptionsSetter) {
	t.Helper()
	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(log, append(opts,
			WithOutputMode(config.OutputModeBroker),
			WithKubeConfig(newFakeKubeAPI(t, namespaceStatus)),
			WithContext(ctx),
		)...)
	}()

	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after context cancellation")
	}
}

// TestRunClosesOwnedBrokerOnExit checks that the NATS connection Run creates
// itself is closed when Run returns, so its (infinite) reconnect loop does not
// outlive Run.
func TestRunClosesOwnedBrokerOnExit(t *testing.T) {
	nats, pingOpt := setupOwnedBroker(t)

	runUntilCancelled(t, http.StatusOK, pingOpt)

	requireClientGone(t, nats)
}

// TestRunClosesOwnedBrokerOnEarlyError checks that the owned NATS connection
// is also closed when Run fails after creating it: here registry.Build fails
// for a platform that passes the AllowedPlatforms check but has no factory.
func TestRunClosesOwnedBrokerOnEarlyError(t *testing.T) {
	const unregistered = "unregistered-test-platform"
	saved := AllowedPlatforms
	AllowedPlatforms = append(slices.Clone(saved), unregistered)
	t.Cleanup(func() { AllowedPlatforms = saved })

	nats, pingOpt := setupOwnedBroker(t)
	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	err = Run(log,
		pingOpt,
		WithPlatform(unregistered),
		WithOutputMode(config.OutputModeBroker),
		WithKubeConfig(newFakeKubeAPI(t, http.StatusOK)),
	)

	require.Error(t, err)
	assert.Equal(t, discovery.ErrUnknownPlatformCode, meshkiterrors.GetCode(err))
	requireClientGone(t, nats)
}

func TestRunContinuesWhenClusterIDLookupFails(t *testing.T) {
	br := channel.NewChannelBrokerHandler()
	t.Cleanup(br.CloseConnection)

	runUntilCancelled(t, http.StatusForbidden, WithBrokerHandler(br))
}

// setupOwnedBroker starts a fake NATS server and a fake monitoring endpoint,
// points BROKER_URL at the server, and returns the ping-endpoint option, so
// Run creates (and owns) a real NATS connection to the fake server.
func setupOwnedBroker(t *testing.T) (*liveFakeNatsServer, OptionsSetter) {
	t.Helper()
	nats := startLiveFakeNatsServer(t)
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ping.Close)
	_, pingPort, err := net.SplitHostPort(strings.TrimPrefix(ping.URL, "http://"))
	require.NoError(t, err)
	t.Setenv("BROKER_URL", "nats://"+nats.ln.Addr().String())
	return nats, WithPingEndpoint(":" + pingPort + "/connz")
}

func requireClientGone(t *testing.T, nats *liveFakeNatsServer) {
	t.Helper()
	select {
	case <-nats.clientGone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run returned but left its own NATS connection open")
	}
}

// TestRunLeavesSuppliedBrokerOpen checks that Run never closes a
// caller-supplied BrokerHandler: the caller owns its lifecycle.
func TestRunLeavesSuppliedBrokerOpen(t *testing.T) {
	br := &recordingBroker{Handler: channel.NewChannelBrokerHandler()}
	t.Cleanup(br.Handler.CloseConnection)

	runUntilCancelled(t, http.StatusOK, WithBrokerHandler(br))

	require.False(t, br.closed.Load(), "Run closed a caller-supplied BrokerHandler")
}

type blockingPublishBroker struct {
	broker.Handler
	publishOnce    sync.Once
	publishStarted chan struct{}
	releasePublish chan struct{}
}

func (b *blockingPublishBroker) Publish(topic string, message *broker.Message) error {
	b.publishOnce.Do(func() {
		close(b.publishStarted)
		<-b.releasePublish
	})
	return b.Handler.Publish(topic, message)
}

func newFakePodKubeAPI(t *testing.T) []byte {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/namespaces/kube-system":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"test-cluster-id"}}`))
		case "/api/v1/pods":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","metadata":{"resourceVersion":"1"},"items":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"test-pod","namespace":"default","uid":"pod-uid-1","resourceVersion":"1"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
		}
	}))
	t.Cleanup(srv.Close)
	return fmt.Appendf(nil, `apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: %s
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user:
    token: fake
`, srv.URL)
}

// TestRunWaitsForDiscovererWatchBeforeReturning verifies that Run does not
// return (and run its deferred resource cleanups) until discoverer.Watch and
// Handler.Run have finished draining after shutdown is triggered.
func TestRunWaitsForDiscovererWatchBeforeReturning(t *testing.T) {
	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	br := &blockingPublishBroker{
		Handler:        channel.NewChannelBrokerHandler(),
		publishStarted: make(chan struct{}),
		releasePublish: make(chan struct{}),
	}
	t.Cleanup(br.CloseConnection)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(log,
			WithOutputMode(config.OutputModeBroker),
			WithBrokerHandler(br),
			WithKubeConfig(newFakePodKubeAPI(t)),
			WithOnlyK8sResources([]string{"pods"}),
			WithContext(ctx),
		)
	}()

	select {
	case <-br.publishStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for discovery publish to start")
	}

	cancel()

	select {
	case err := <-runDone:
		close(br.releasePublish)
		t.Fatalf("Run returned (err=%v) while discoverer.Watch was still active", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(br.releasePublish)

	select {
	case err := <-runDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after discoverer.Watch finished")
	}
}
