package meshsync

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"go.uber.org/goleak"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/kubectl/pkg/util/term"
)

// recordingBroker wraps a real broker.Handler, recording the subjects passed to
// Unsubscribe (and optionally forcing it to fail) while delegating every other
// method - including the actual teardown - to the embedded handler.
type recordingBroker struct {
	broker.Handler
	mu           sync.Mutex
	unsubscribed []string
	failWith     error
}

// Compile-time proof that the fake satisfies the (extended) broker.Handler
// interface; if a new method is added to the interface this fails to build.
var _ broker.Handler = (*recordingBroker)(nil)

func (r *recordingBroker) Unsubscribe(subject string) error {
	r.mu.Lock()
	r.unsubscribed = append(r.unsubscribed, subject)
	r.mu.Unlock()
	if r.failWith != nil {
		return r.failWith
	}
	return r.Handler.Unsubscribe(subject)
}

func (r *recordingBroker) subjects() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.unsubscribed...)
}

func newTestLogger(t *testing.T) logger.Handler {
	t.Helper()
	log, err := logger.New("meshsync-test", logger.Options{})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	return log
}

// TestUnsubscribeSessionInputTearsDownSubscription is the regression test for
// the exec input-subscription/goroutine leak (meshery/meshsync#585): before
// broker.Handler exposed Unsubscribe, streamSession could not tear down its
// input.<id> subscription and parked a drain goroutine that never exited,
// leaking a subscription and a goroutine per exec session. Teardown must now
// unsubscribe the per-session subject, which releases the broker's delivery
// goroutine.
func TestUnsubscribeSessionInputTearsDownSubscription(t *testing.T) {
	rec := &recordingBroker{Handler: channel.NewChannelBrokerHandler()}
	h := &Handler{Broker: rec, Log: newTestLogger(t)}

	// Snapshot the goroutines already running (broker/logger infra) now; the
	// forwarding goroutine SubscribeWithChannel starts below is NOT in this set,
	// so goleak fails if it is still alive after teardown. goleak retries with
	// backoff, so it is robust to normal runtime scheduling (unlike a raw
	// NumGoroutine comparison).
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	const id = "exec.ns.pod.ctr.req-1"
	subject := "input." + id
	// Mirror streamSession: a buffered channel subscribed to input.<id>.
	subCh := make(chan *broker.Message, execInputChannelBuffer)

	if err := rec.SubscribeWithChannel(subject, generateID(), subCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}

	// Sanity: a published input message reaches the session channel while the
	// subscription is live.
	if err := rec.Publish(subject, &broker.Message{ObjectType: broker.ExecInputObject, Object: "hi"}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	select {
	case msg := <-subCh:
		if got, _ := msg.Object.(string); got != "hi" {
			t.Fatalf("delivered %q, want %q", got, "hi")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("input message was not delivered before Unsubscribe")
	}

	// Behavior under test: session teardown unsubscribes the per-session subject.
	h.unsubscribeSessionInput(subject)

	if got := rec.subjects(); len(got) != 1 || got[0] != subject {
		t.Fatalf("Unsubscribe called with %v, want [%s]", got, subject)
	}

	// The real broker actually tore the subscription down: nothing is left
	// registered on the subject.
	for _, ep := range rec.ConnectedEndpoints() {
		if strings.HasPrefix(ep, subject+"::") {
			t.Fatalf("subject %s still registered after Unsubscribe: %v", subject, rec.ConnectedEndpoints())
		}
	}
	// ...and the delivery goroutine it started has exited (verified by the
	// deferred goleak check), so nothing leaks.
}

// TestUnsubscribeSessionInputLogsErrorWithoutPanic covers the teardown error
// path: unsubscribeSessionInput runs during session cleanup, so an Unsubscribe
// error must be logged rather than propagated or panicked on.
func TestUnsubscribeSessionInputLogsErrorWithoutPanic(t *testing.T) {
	rec := &recordingBroker{
		Handler:  channel.NewChannelBrokerHandler(),
		failWith: context.Canceled, // stand-in broker failure
	}
	h := &Handler{Broker: rec, Log: newTestLogger(t)}

	// Must not panic even though Unsubscribe fails.
	h.unsubscribeSessionInput("input.exec.ns.pod.ctr.req-err")

	if got := rec.subjects(); len(got) != 1 {
		t.Fatalf("expected exactly one Unsubscribe call, got %v", got)
	}
}

// TestStreamSessionSurvivesTerminalResizeQueue drives a real exec session
// against an in-process SPDY server so that client-go's own resize goroutine
// calls TerminalSizeQueue.Next(). The session's stdout is an io.PipeWriter, not
// a terminal, so there is no size to monitor; that must not panic, and output
// must still reach the broker. A panic on the resize goroutine cannot be
// recovered by the test, so a regression here aborts the whole test binary.
func TestStreamSessionSurvivesTerminalResizeQueue(t *testing.T) {
	const output = "exec-output"

	release := make(chan struct{})
	serverDone := make(chan struct{})
	h := newExecTestHarness(t, newExecSPDYHandler(t, output, release, serverDone))
	// Release the handler even if the test fails early. Registered after the
	// harness so that, cleanups being LIFO, it runs before the server is closed.
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)

	req := model.ExecRequest{ID: "req-resize", Namespace: "default", Name: "web-0", Container: "app"}
	id := fmt.Sprintf("exec.%s.%s.%s.%s", req.Namespace, req.Name, req.Container, req.ID)

	msgCh := make(chan *broker.Message, 32)
	if err := h.Broker.SubscribeWithChannel(id, "", msgCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	t.Cleanup(func() { _ = h.Broker.Unsubscribe(id) })

	if err := h.processExecRequest(model.ExecRequests{"1": req}, config.ListenerConfig{}); err != nil {
		t.Fatalf("start session: %v", err)
	}

	select {
	case msg := <-msgCh:
		if msg.ObjectType != broker.ExecOutputObject || msg.Object != output {
			t.Fatalf("got message %v %q, want %v %q", msg.ObjectType, msg.Object, broker.ExecOutputObject, output)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for exec output")
	}

	stop := req
	stop.Stop = true
	if err := h.processExecRequest(model.ExecRequests{"stop": stop}, config.ListenerConfig{}); err != nil {
		t.Fatalf("stop session: %v", err)
	}
	waitForSessionAbsent(t, h, id)

	releaseServer()
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("exec server handler did not return")
	}
}

// newExecTestHarness returns a Handler whose Kubernetes client talks to an
// in-process server running apiServer.
func newExecTestHarness(t *testing.T, apiServer http.Handler) *Handler {
	t.Helper()

	srv := httptest.NewServer(apiServer)
	t.Cleanup(srv.Close)

	restConfig := rest.Config{Host: srv.URL}
	clientset, err := kubernetes.NewForConfig(&restConfig)
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig: %v", err)
	}

	stopCh := channels.NewStopChannel()
	t.Cleanup(func() { close(stopCh) })

	return &Handler{
		Log:        newTestLogger(t),
		Broker:     channel.NewChannelBrokerHandler(),
		kubeClient: &mesherykube.Client{KubeClient: clientset, RestConfig: restConfig},
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
	}
}

// newExecSPDYHandler stands in for the API server's pods/exec endpoint: it
// upgrades to SPDY, accepts the four streams of a TTY session (error, stdin,
// stdout, resize), writes output on stdout and holds the connection open until
// release is closed or the client hangs up.
func newExecSPDYHandler(t *testing.T, output string, release <-chan struct{}, done chan<- struct{}) http.Handler {
	t.Helper()

	type accepted struct {
		stream    httpstream.Stream
		replySent <-chan struct{}
	}

	var doneOnce sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer doneOnce.Do(func() { close(done) })

		if _, err := httpstream.Handshake(r, w, []string{remotecommand.StreamProtocolV4Name}); err != nil {
			t.Errorf("Handshake: %v", err)
			return
		}

		streams := make(chan accepted, 4)
		conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, replySent <-chan struct{}) error {
			streams <- accepted{stream: s, replySent: replySent}
			return nil
		})
		if conn == nil {
			t.Error("SPDY upgrade failed")
			return
		}
		defer func() { _ = conn.Close() }()

		byType := make(map[string]accepted, 4)
		for len(byType) < 4 {
			select {
			case s := <-streams:
				byType[s.stream.Headers().Get(corev1.StreamType)] = s
			case <-time.After(3 * time.Second):
				t.Errorf("timed out waiting for exec streams, got %d of 4", len(byType))
				return
			}
		}

		stdout, ok := byType[corev1.StreamTypeStdout]
		if !ok {
			t.Error("client did not open a stdout stream")
			return
		}
		<-stdout.replySent
		if _, err := stdout.stream.Write([]byte(output)); err != nil {
			// The client may already be gone; the test body reports that.
			return
		}

		select {
		case <-release:
		case <-conn.CloseChan():
		}
	})
}

// stubTerminalSizeQueue yields its sizes in order, then nil.
type stubTerminalSizeQueue struct {
	sizes []term.TerminalSize
}

func (q *stubTerminalSizeQueue) Next() *term.TerminalSize {
	if len(q.sizes) == 0 {
		return nil
	}
	size := q.sizes[0]
	q.sizes = q.sizes[1:]
	return &size
}

func TestTerminalSizeQueueAdapter(t *testing.T) {
	t.Run("nil queue yields a nil interface", func(t *testing.T) {
		// Compare the interface itself: a typed nil pointer would get past
		// client-go's nil check.
		if got := newTerminalSizeQueueAdapter(nil); got != nil {
			t.Fatalf("newTerminalSizeQueueAdapter(nil) = %#v, want nil", got)
		}
	})

	t.Run("adapts sizes from the queue", func(t *testing.T) {
		adapter := newTerminalSizeQueueAdapter(&stubTerminalSizeQueue{
			sizes: []term.TerminalSize{{Width: 80, Height: 24}},
		})
		if adapter == nil {
			t.Fatal("newTerminalSizeQueueAdapter returned nil for a non-nil queue")
		}
		got := adapter.Next()
		if got == nil || got.Width != 80 || got.Height != 24 {
			t.Fatalf("Next() = %+v, want width 80 height 24", got)
		}
		if got := adapter.Next(); got != nil {
			t.Fatalf("Next() on a drained queue = %+v, want nil", got)
		}
	})

	t.Run("adapter without a queue returns nil", func(t *testing.T) {
		if got := (&terminalSizeQueueAdapter{}).Next(); got != nil {
			t.Fatalf("Next() = %+v, want nil", got)
		}
	})
}

type publishToggleBroker struct {
	broker.Handler
	failPublish atomic.Bool
}

var _ broker.Handler = (*publishToggleBroker)(nil)

func (b *publishToggleBroker) Publish(subject string, message *broker.Message) error {
	if b.failPublish.Load() {
		return context.Canceled
	}
	return b.Handler.Publish(subject, message)
}

type activeExecHarness struct {
	handler     *Handler
	broker      *publishToggleBroker
	msgCh       chan *broker.Message
	tickCh      chan time.Time
	started     chan struct{}
	tickerCalls atomic.Int32
}

func newActiveExecHarness(t *testing.T) (*activeExecHarness, func()) {
	t.Helper()

	br := &publishToggleBroker{Handler: channel.NewChannelBrokerHandler()}
	msgCh := make(chan *broker.Message, 10)
	if err := br.SubscribeWithChannel("active_sessions.exec", "", msgCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}

	stopCh := channels.NewStopChannel()
	ah := &activeExecHarness{
		broker:  br,
		msgCh:   msgCh,
		tickCh:  make(chan time.Time),
		started: make(chan struct{}, 1),
	}
	ah.handler = &Handler{
		Log:    newTestLogger(t),
		Broker: br,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
		streamPoolTicker: func() (<-chan time.Time, func()) {
			ah.tickerCalls.Add(1)
			select {
			case ah.started <- struct{}{}:
			default:
			}
			return ah.tickCh, func() {}
		},
	}

	return ah, func() {
		close(stopCh)
		_ = br.Unsubscribe("active_sessions.exec")
	}
}

func awaitActiveExecMessage(t *testing.T, msgCh <-chan *broker.Message, desc string) {
	t.Helper()
	select {
	case msg := <-msgCh:
		if msg.ObjectType != broker.ActiveExecObject {
			t.Errorf("%s: expected ObjectType %s, got %s", desc, broker.ActiveExecObject, msg.ObjectType)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func awaitSignal(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func sendTick(t *testing.T, tickCh chan<- time.Time) {
	t.Helper()
	select {
	case tickCh <- time.Now():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out delivering periodic tick")
	}
}

func TestProcessActiveExecRequest_ImmediatePublishAndDeduplicatedStream(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ah, cleanup := newActiveExecHarness(t)
	defer cleanup()

	if err := ah.handler.processActiveExecRequest(); err != nil {
		t.Fatalf("processActiveExecRequest error: %v", err)
	}
	awaitActiveExecMessage(t, ah.msgCh, "immediate publication")
	awaitSignal(t, ah.started, "streamChannelPool start")

	for i := 0; i < 5; i++ {
		if err := ah.handler.processActiveExecRequest(); err != nil {
			t.Fatalf("repeat processActiveExecRequest[%d] error: %v", i, err)
		}
		awaitActiveExecMessage(t, ah.msgCh, "repeat immediate publication")
	}

	if got := ah.tickerCalls.Load(); got != 1 {
		t.Fatalf("expected streamChannelPool ticker to be created once, got %d", got)
	}

	sendTick(t, ah.tickCh)
	awaitActiveExecMessage(t, ah.msgCh, "periodic publication after tick")

	select {
	case extra := <-ah.msgCh:
		t.Fatalf("unexpected duplicate periodic publication: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestProcessActiveExecRequest_StartsPeriodicStreamOnPublishError(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ah, cleanup := newActiveExecHarness(t)
	defer cleanup()

	ah.broker.failPublish.Store(true)
	if err := ah.handler.processActiveExecRequest(); err == nil {
		t.Fatal("expected immediate publish error, got nil")
	}

	awaitSignal(t, ah.started, "periodic stream start after failed publish")
	if got := ah.tickerCalls.Load(); got != 1 {
		t.Fatalf("expected 1 periodic stream loop, got %d", got)
	}

	ah.broker.failPublish.Store(false)
	sendTick(t, ah.tickCh)
	awaitActiveExecMessage(t, ah.msgCh, "recovered periodic publication")
}
