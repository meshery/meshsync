package meshsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	meshkiterrors "github.com/meshery/meshkit/errors"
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

	req := model.ExecRequest{ID: "req-resize", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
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
	if err := h.processExecRequest(model.ExecRequests{testStopRequestKey: stop}, config.ListenerConfig{}); err != nil {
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

// Regression: exec output is read in 1KB chunks, and a character spanning a
// read boundary was published as two invalid halves that JSON encoding turns
// into two U+FFFD replacement characters.
func TestStreamSessionKeepsUTF8CharactersWholeAcrossReads(t *testing.T) {
	output := strings.Repeat("a", 1*KB-1) + "é ✓ 😀 done\r\n"

	release := make(chan struct{})
	serverDone := make(chan struct{})
	h := newExecTestHarness(t, newExecSPDYHandler(t, output, release, serverDone))
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)

	req := model.ExecRequest{ID: "req-utf8", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := fmt.Sprintf("exec.%s.%s.%s.%s", req.Namespace, req.Name, req.Container, req.ID)

	msgCh := make(chan *broker.Message, 32)
	if err := h.Broker.SubscribeWithChannel(id, "", msgCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	t.Cleanup(func() { _ = h.Broker.Unsubscribe(id) })

	if err := h.processExecRequest(model.ExecRequests{"1": req}, config.ListenerConfig{}); err != nil {
		t.Fatalf("start session: %v", err)
	}

	if raw, wire := collectExecOutput(t, msgCh, len(output)); raw != output || wire != output {
		t.Fatalf("exec output differs from what the container wrote")
	}

	stop := req
	stop.Stop = true
	if err := h.processExecRequest(model.ExecRequests{testStopRequestKey: stop}, config.ListenerConfig{}); err != nil {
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

// collectExecOutput receives exec output messages until they carry wantBytes,
// checking that each is valid UTF-8. It returns the output as published and as
// a NATS consumer decodes it from JSON.
func collectExecOutput(t *testing.T, msgCh <-chan *broker.Message, wantBytes int) (raw, wire string) {
	t.Helper()
	var rawText, wireText strings.Builder
	deadline := time.After(3 * time.Second)
	for rawText.Len() < wantBytes {
		select {
		case msg := <-msgCh:
			out, ok := msg.Object.(string)
			if msg.ObjectType != broker.ExecOutputObject || !ok {
				t.Fatalf("unexpected message %v %#v", msg.ObjectType, msg.Object)
			}
			if !utf8.ValidString(out) {
				t.Fatalf("published invalid UTF-8 ending in % x", []byte(out[max(0, len(out)-3):]))
			}
			rawText.WriteString(out)
			wireText.WriteString(decodeWireText(t, msg))
		case <-deadline:
			t.Fatalf("timed out after %d of %d bytes", rawText.Len(), wantBytes)
		}
	}
	return rawText.String(), wireText.String()
}

// Regression: an incomplete UTF-8 sequence held back at the end of the output
// is published when the session is stopped, not discarded. The fake API server
// keeps the stream open until released (after the stop), so the stream cannot
// end on its own: the held byte can only come from the stop's teardown.
func TestStreamSessionPublishesHeldBytesOnStop(t *testing.T) {
	release := make(chan struct{})
	serverDone := make(chan struct{})
	h := newExecTestHarness(t, newExecSPDYHandler(t, "ok\xc3", release, serverDone))
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)

	req := model.ExecRequest{ID: "req-held", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := fmt.Sprintf("exec.%s.%s.%s.%s", req.Namespace, req.Name, req.Container, req.ID)

	msgCh := make(chan *broker.Message, 32)
	if err := h.Broker.SubscribeWithChannel(id, "", msgCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	t.Cleanup(func() { _ = h.Broker.Unsubscribe(id) })

	if err := h.processExecRequest(model.ExecRequests{"1": req}, config.ListenerConfig{}); err != nil {
		t.Fatalf("start session: %v", err)
	}

	if out := receiveExecOutput(t, msgCh); out != "ok" {
		t.Fatalf("first output = %q, want %q", out, "ok")
	}
	// While the session runs, the incomplete byte must stay held back.
	expectNoExecOutput(t, msgCh, 200*time.Millisecond)
	if _, ok := h.getSession(id); !ok {
		t.Fatal("session ended before the stop request")
	}

	stop := req
	stop.Stop = true
	if err := h.processExecRequest(model.ExecRequests{testStopRequestKey: stop}, config.ListenerConfig{}); err != nil {
		t.Fatalf("stop session: %v", err)
	}
	if out := receiveExecOutputSkippingErrors(t, msgCh); out != "\xc3" {
		t.Fatalf("output published on stop = %q, want %q", out, "\xc3")
	}
	waitForSessionAbsent(t, h, id)

	releaseServer()
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("exec server handler did not return")
	}
}

// receiveExecOutput returns the next exec output message's text.
func receiveExecOutput(t *testing.T, msgCh <-chan *broker.Message) string {
	t.Helper()
	select {
	case msg := <-msgCh:
		out, ok := msg.Object.(string)
		if msg.ObjectType != broker.ExecOutputObject || !ok {
			t.Fatalf("unexpected message %v %#v", msg.ObjectType, msg.Object)
		}
		return out
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for exec output")
		return ""
	}
}

// receiveExecOutputSkippingErrors returns the next exec output message's text,
// skipping ErrorObject messages: on stop the TTY goroutine publishes the
// cancelled stream's error ("context canceled") on the same subject, in no fixed
// order relative to the output flushed during teardown.
func receiveExecOutputSkippingErrors(t *testing.T, msgCh <-chan *broker.Message) string {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg := <-msgCh:
			if msg.ObjectType == broker.ErrorObject {
				continue
			}
			out, ok := msg.Object.(string)
			if msg.ObjectType != broker.ExecOutputObject || !ok {
				t.Fatalf("unexpected message %v %#v", msg.ObjectType, msg.Object)
			}
			return out
		case <-deadline:
			t.Fatal("timed out waiting for exec output")
			return ""
		}
	}
}

// expectNoExecOutput fails if a message arrives within d.
func expectNoExecOutput(t *testing.T, msgCh <-chan *broker.Message, d time.Duration) {
	t.Helper()
	select {
	case msg := <-msgCh:
		t.Fatalf("unexpected message before stop: %v %q", msg.ObjectType, msg.Object)
	case <-time.After(d):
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
	t.Cleanup(func() { stopCh.Stop() })

	return &Handler{
		Log:        newTestLogger(t),
		Broker:     channel.NewChannelBrokerHandler(),
		kubeClient: &mesherykube.Client{KubeClient: clientset, RestConfig: restConfig},
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
	}
}

type acceptedSPDYStream struct {
	stream    httpstream.Stream
	replySent <-chan struct{}
}

func newExecSPDYServerHandler(
	t *testing.T,
	release <-chan struct{},
	done chan<- struct{},
	onStreams func(streams map[string]acceptedSPDYStream),
) http.Handler {
	t.Helper()

	var doneOnce sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer doneOnce.Do(func() { close(done) })

		if _, err := httpstream.Handshake(r, w, []string{remotecommand.StreamProtocolV4Name}); err != nil {
			t.Errorf("Handshake: %v", err)
			return
		}

		streams := make(chan acceptedSPDYStream, 4)
		conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, replySent <-chan struct{}) error {
			streams <- acceptedSPDYStream{stream: s, replySent: replySent}
			return nil
		})
		if conn == nil {
			t.Error("SPDY upgrade failed")
			return
		}
		defer func() { _ = conn.Close() }()

		byType := make(map[string]acceptedSPDYStream, 4)
		for len(byType) < 4 {
			select {
			case s := <-streams:
				byType[s.stream.Headers().Get(corev1.StreamType)] = s
			case <-time.After(3 * time.Second):
				t.Errorf("timed out waiting for exec streams, got %d of 4", len(byType))
				return
			}
		}

		onStreams(byType)

		select {
		case <-release:
		case <-conn.CloseChan():
		}
	})
}

// newExecSPDYHandler stands in for the API server's pods/exec endpoint: it
// upgrades to SPDY, accepts the four streams of a TTY session (error, stdin,
// stdout, resize), writes output on stdout and holds the connection open until
// release is closed or the client hangs up.
func newExecSPDYHandler(t *testing.T, output string, release <-chan struct{}, done chan<- struct{}) http.Handler {
	t.Helper()
	return newExecSPDYServerHandler(t, release, done, func(byType map[string]acceptedSPDYStream) {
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

// failingBroker returns an error from Publish and Unsubscribe: it exercises the
// error-logging paths that used to dereference h.Log without a nil guard.
type failingBroker struct{ broker.Handler }

func (f *failingBroker) Publish(string, *broker.Message) error { return context.Canceled }
func (f *failingBroker) Unsubscribe(string) error              { return context.Canceled }

// TestExecHandlerNilLogUnsubscribeDoesNotPanic is the regression test for the
// nil-Log panic in exec.go (meshery/meshsync#711): unsubscribeSessionInput used
// to call h.Log.Error(ErrExecTerminal(err)) directly, so a Handler built with
// Log: nil panicked when Unsubscribe failed. The error must be swallowed by the
// nil-safe logError helper instead.
func TestExecHandlerNilLogUnsubscribeDoesNotPanic(t *testing.T) {
	h := &Handler{Log: nil, Broker: &failingBroker{}}
	// Must not panic even though Log is nil and Unsubscribe fails.
	h.unsubscribeSessionInput("input.exec.ns.pod.ctr.req-nil-log")
}

// TestExecHandlerNilLogPublishErrorDoesNotPanic is the regression test for the
// nil-Log panic on the publish-error paths in processExecRequest and
// streamSession: a Handler built with Log: nil and a broker that fails to
// publish must not panic on the now-nil-safe logDebugf/logError helpers.
func TestExecHandlerNilLogPublishErrorDoesNotPanic(t *testing.T) {
	h := &Handler{Log: nil, Broker: &failingBroker{}}
	// processExecRequest publishes active_sessions.exec right after starting a
	// session; with Log: nil and a failing broker the error is logged, not
	// returned, and nothing may panic.
	if err := h.processExecRequest(model.ExecRequests{
		"1": {ID: "req-publish-fail", Namespace: "ns", Name: testLogPod, Container: "ctr"},
	}, config.ListenerConfig{}); err != nil {
		t.Fatalf("processExecRequest: %v", err)
	}
	// Let the streamSession goroutine run (it returns immediately on a nil
	// kubeClient) so nothing is left dangling.
	time.Sleep(50 * time.Millisecond)
}

// signalingBroker counts publishes and closes firstPublish on the first one, so
// tests can wait deterministically for the streamChannelPool ticker to fire
// instead of sleeping for a fixed duration.
type signalingBroker struct {
	broker.Handler
	mu           sync.Mutex
	publishes    int
	firstPublish chan struct{}
	once         sync.Once
}

func (b *signalingBroker) Publish(string, *broker.Message) error {
	b.mu.Lock()
	b.publishes++
	b.mu.Unlock()
	b.once.Do(func() { close(b.firstPublish) })
	return nil
}

func (b *signalingBroker) publishCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.publishes
}

// TestExecHandlerNilLogStreamChannelPoolDoesNotPanic is the regression test for
// the nil-Log panic in streamChannelPool: it used to call h.Log.Debug(...) on
// exit, so a Handler built with Log: nil panicked when the pool stopped. The test
// waits for the ticker to actually publish before closing the stop channel, so it
// does not pass on a loaded CI runner having exercised only the stopping line.
func TestExecHandlerNilLogStreamChannelPoolDoesNotPanic(t *testing.T) {
	stopCh := make(chan struct{})
	br := &signalingBroker{firstPublish: make(chan struct{})}
	h := &Handler{
		Log:    nil,
		Broker: br,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: channels.StopChannel(stopCh),
		},
	}
	h.poolTickerInterval = 5 * time.Millisecond

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.streamChannelPool()
	}()

	// Wait for the first publish so the ticker path is deterministically covered.
	select {
	case <-br.firstPublish:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streamChannelPool to publish")
	}

	close(stopCh)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streamChannelPool to stop")
	}

	if got := br.publishCount(); got < 1 {
		t.Fatalf("expected at least one publish before stop, got %d", got)
	}
}

const testNilBrokerID = "nil-broker"

func TestStreamSessionNilBrokerDoesNotPanic(t *testing.T) {
	stopCh := channels.NewStopChannel()
	defer close(stopCh)

	h := &Handler{
		kubeClient:  &mesherykube.Client{KubeClient: &kubernetes.Clientset{}},
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	id := "exec.default.web-0.app.nil-broker"
	h.addSession(id)

	h.streamSession(id, model.ExecRequest{
		ID:        testNilBrokerID,
		Namespace: testLogNamespace,
		Name:      testLogPod,
		Container: testLogContainer,
	}, config.ListenerConfig{})

	if _, ok := h.getSession(id); ok {
		t.Fatalf("session %q should be deleted when Broker is nil", id)
	}
}

func TestUnsubscribeSessionInputNilBrokerDoesNotPanic(t *testing.T) {
	h := &Handler{}
	h.unsubscribeSessionInput("input.exec.default.web-0.app.nil-broker")
}

func TestProcessExecRequestNilBrokerReturnsErrorWithoutPanic(t *testing.T) {
	h := &Handler{}
	reqs := model.ExecRequests{
		"1": {
			ID:        testNilBrokerID,
			Namespace: testLogNamespace,
			Name:      testLogPod,
			Container: testLogContainer,
		},
	}

	err := h.processExecRequest(reqs, config.ListenerConfig{})
	if got := meshkiterrors.GetCode(err); got != ErrNilBrokerCode {
		t.Fatalf("expected error code %s, got %q (err=%v)", ErrNilBrokerCode, got, err)
	}
}

func TestProcessExecRequestNilBrokerStillProcessesStopInMixedBatch(t *testing.T) {
	h := &Handler{}
	stopID := "exec.default.web-0.app.stop-existing"
	stopCh, _ := h.addSession(stopID)

	reqs := model.ExecRequests{
		"start": {
			ID:        testNilBrokerID,
			Namespace: testLogNamespace,
			Name:      testLogPod,
			Container: testLogContainer,
		},
		"stop": {
			ID:        "stop-existing",
			Namespace: testLogNamespace,
			Name:      testLogPod,
			Container: testLogContainer,
			Stop:      true,
		},
	}

	err := h.processExecRequest(reqs, config.ListenerConfig{})
	if got := meshkiterrors.GetCode(err); got != ErrNilBrokerCode {
		t.Fatalf("expected error code %s, got %q (err=%v)", ErrNilBrokerCode, got, err)
	}

	select {
	case <-stopCh:
	default:
		t.Fatal("expected Stop request in mixed batch to still signal existing session")
	}
}

type countingErrorLogger struct {
	logger.Handler
	mu    sync.Mutex
	codes []string
}

func (l *countingErrorLogger) Error(err error) {
	l.mu.Lock()
	l.codes = append(l.codes, meshkiterrors.GetCode(err))
	l.mu.Unlock()
}

func (l *countingErrorLogger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.codes)
}

func TestStreamChannelPoolNilBrokerLogsOnceAndDoesNotPanic(t *testing.T) {
	stopCh := make(chan struct{})
	logSpy := &countingErrorLogger{Handler: newTestLogger(t)}
	h := &Handler{
		Log:    logSpy,
		Broker: nil,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: channels.StopChannel(stopCh),
		},
	}
	h.poolTickerInterval = 5 * time.Millisecond

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.streamChannelPool()
	}()

	// Wait deterministically for the first ErrNilBroker log so the test does not
	// depend on a fixed sleep on a loaded CI runner.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if logSpy.count() >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if logSpy.count() < 1 {
		t.Fatal("timed out waiting for streamChannelPool to log ErrNilBroker")
	}

	// Allow a few more ticks so the once-per-pool guard is exercised, then stop.
	time.Sleep(3 * h.poolTickerInterval)
	close(stopCh)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streamChannelPool to stop")
	}

	if got := logSpy.count(); got != 1 {
		t.Fatalf("expected ErrNilBroker to be logged once across ticks, got %d (codes=%v)", got, logSpy.codes)
	}
	if logSpy.codes[0] != ErrNilBrokerCode {
		t.Fatalf("expected logged error code %s, got %s", ErrNilBrokerCode, logSpy.codes[0])
	}
}

func activeChannelStrings(t *testing.T, msg *broker.Message) []string {
	t.Helper()
	if msg == nil {
		t.Fatal("received nil broker message")
	}
	if msg.ObjectType != broker.ActiveExecObject {
		t.Fatalf("ObjectType = %v, want %v", msg.ObjectType, broker.ActiveExecObject)
	}
	ptrs, ok := msg.Object.([]*string)
	if !ok {
		t.Fatalf("Object has type %T, want []*string", msg.Object)
	}
	out := make([]string, 0, len(ptrs))
	for _, p := range ptrs {
		if p != nil {
			out = append(out, *p)
		}
	}
	slices.Sort(out)
	return out
}

func TestGetActiveChannelsFiltersOutNonExecSessions(t *testing.T) {
	execID1 := execSessionID(model.ExecRequest{ID: "exec-1", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer})
	execID2 := execSessionID(model.ExecRequest{ID: "exec-2", Namespace: testLogNamespace, Name: "api-0", Container: testLogContainer})
	logID1 := logSessionID(model.LogRequest{ID: "log-1", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer})
	// Pod name containing "exec" exercises prefix matching rather than substring matching.
	logID2 := logSessionID(model.LogRequest{ID: "log-2", Namespace: testLogNamespace, Name: "exec-worker", Container: testLogContainer})

	cases := []struct {
		name      string
		sessionID []string
		want      []string
	}{
		{
			name:      "no sessions returns non-nil empty slice",
			sessionID: nil,
			want:      []string{},
		},
		{
			name:      "logs only returns non-nil empty slice",
			sessionID: []string{logID1, logID2},
			want:      []string{},
		},
		{
			name:      "mixed exec and log sessions returns only exec sessions",
			sessionID: []string{execID1, execID2, logID1, logID2},
			want:      []string{execID1, execID2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSessionsHandler()
			for _, id := range tc.sessionID {
				h.addSession(id)
			}

			gotPtrs := h.getActiveChannels()
			assertActiveChannelsJSON(t, gotPtrs, len(tc.want) == 0)

			got := make([]string, 0, len(gotPtrs))
			for _, p := range gotPtrs {
				if p != nil {
					got = append(got, *p)
				}
			}
			slices.Sort(got)

			want := slices.Clone(tc.want)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("getActiveChannels() = %v, want %v", got, want)
			}
			if all := h.activeSessionIDs(); len(all) != len(tc.sessionID) {
				t.Fatalf("activeSessionIDs() len = %d, want %d", len(all), len(tc.sessionID))
			}
		})
	}
}

// assertActiveChannelsJSON fails if got is nil, and, when wantEmpty is set, if it
// does not marshal to "[]" (a nil slice would marshal to "null").
func assertActiveChannelsJSON(t *testing.T, got []*string, wantEmpty bool) {
	t.Helper()
	if got == nil {
		t.Fatal("getActiveChannels() = nil, want non-nil slice")
	}
	if !wantEmpty {
		return
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(getActiveChannels()): %v", err)
	}
	if string(raw) != "[]" {
		t.Fatalf("json.Marshal(getActiveChannels()) = %s, want []", raw)
	}
}

func TestActiveExecChannelPublicationsExcludeLogSessions(t *testing.T) {
	t.Run("processExecRequest publishes only exec sessions", testProcessExecRequestPublishesOnlyExecSessions)
	t.Run("streamChannelPool publishes only exec sessions", testStreamChannelPoolPublishesOnlyExecSessions)
}

// waitForActiveExecChannels waits for the next active_sessions.exec message and
// fails unless it lists exactly wantID. who names the publisher in failures.
func waitForActiveExecChannels(t *testing.T, activeCh <-chan *broker.Message, wantID, who string) {
	t.Helper()
	select {
	case msg := <-activeCh:
		got := activeChannelStrings(t, msg)
		if !slices.Equal(got, []string{wantID}) {
			t.Fatalf("%s published active channels = %v, want [%s]", who, got, wantID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s to publish active_sessions.exec", who)
	}
}

func testProcessExecRequestPublishesOnlyExecSessions(t *testing.T) {
	const wantOutput = "exec-active-output"
	release := make(chan struct{})
	serverDone := make(chan struct{})
	h := newExecTestHarness(t, newExecSPDYHandler(t, wantOutput, release, serverDone))
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseServer)

	activeCh := make(chan *broker.Message, 8)
	if err := h.Broker.SubscribeWithChannel(activeExecSessionsSubject, "", activeCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	t.Cleanup(func() { _ = h.Broker.Unsubscribe(activeExecSessionsSubject) })

	logID := logSessionID(model.LogRequest{ID: "log-active", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer})
	h.addSession(logID)

	req := model.ExecRequest{ID: "exec-active", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	execID := execSessionID(req)

	outCh := make(chan *broker.Message, 8)
	if err := h.Broker.SubscribeWithChannel(execID, "", outCh); err != nil {
		t.Fatalf("SubscribeWithChannel(exec output): %v", err)
	}
	t.Cleanup(func() { _ = h.Broker.Unsubscribe(execID) })

	if err := h.processExecRequest(model.ExecRequests{"1": req}, config.ListenerConfig{}); err != nil {
		t.Fatalf("processExecRequest: %v", err)
	}

	waitForActiveExecChannels(t, activeCh, execID, "processExecRequest")

	if out := receiveExecOutput(t, outCh); out != wantOutput {
		t.Fatalf("exec output = %q, want %q", out, wantOutput)
	}

	stop := req
	stop.Stop = true
	if err := h.processExecRequest(model.ExecRequests{testStopRequestKey: stop}, config.ListenerConfig{}); err != nil {
		t.Fatalf("stop session: %v", err)
	}
	waitForSessionAbsent(t, h, execID)

	releaseServer()
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("exec server handler did not return")
	}
	h.sessionsWg.Wait()
}

func testStreamChannelPoolPublishesOnlyExecSessions(t *testing.T) {
	stopCh := make(chan struct{})
	br := channel.NewChannelBrokerHandler()
	t.Cleanup(br.CloseConnection)

	activeCh := make(chan *broker.Message, 8)
	if err := br.SubscribeWithChannel(activeExecSessionsSubject, "", activeCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	t.Cleanup(func() { _ = br.Unsubscribe(activeExecSessionsSubject) })

	h := &Handler{
		Log:    newTestLogger(t),
		Broker: br,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: channels.StopChannel(stopCh),
		},
		poolTickerInterval: 5 * time.Millisecond,
	}
	execID := execSessionID(model.ExecRequest{ID: "exec-pool", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer})
	logID := logSessionID(model.LogRequest{ID: "log-pool", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer})
	h.addSession(execID)
	h.addSession(logID)

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.streamChannelPool()
	}()

	waitForActiveExecChannels(t, activeCh, execID, "streamChannelPool")

	close(stopCh)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streamChannelPool to stop")
	}
}

// TestStreamSessionStopsWhenStdinPipeBlocks drives a real SPDY exec session
// whose container never reads from stdin, fills the SPDY stdin flow-control
// window so io.PipeWriter blocks, and verifies both explicit Stop and global
// shutdown still terminate the session promptly without leaking goroutines.
func assertExecSessionStopsPromptlyWhenStdinBlocks(t *testing.T, triggerStop func(h *Handler, stopCh channels.StopChannel, req model.ExecRequest)) {
	t.Helper()
	// Snapshot baseline goroutines before starting the harness/test server and
	// verify after t.Cleanup closes the server, stop channel, and broker so
	// goleak catches any leaked TTY, stdout, stdin-pump, or broker goroutine.
	ignoreCurrent := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		goleak.VerifyNone(t, ignoreCurrent)
	})

	const readyOutput = "ready"
	release := make(chan struct{})
	serverDone := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }

	h := newExecTestHarness(t, newExecSPDYHandler(t, readyOutput, release, serverDone))
	t.Cleanup(releaseServer)
	t.Cleanup(func() { h.Broker.CloseConnection() })

	req := model.ExecRequest{ID: "req-stdin-block", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := execSessionID(req)
	inputSubject := "input." + id

	outCh := make(chan *broker.Message, 16)
	if err := h.Broker.SubscribeWithChannel(id, "", outCh); err != nil {
		t.Fatalf("SubscribeWithChannel(exec output): %v", err)
	}
	t.Cleanup(func() { _ = h.Broker.Unsubscribe(id) })

	if err := h.processExecRequest(model.ExecRequests{"1": req}, config.ListenerConfig{}); err != nil {
		t.Fatalf("start session: %v", err)
	}

	if out := receiveExecOutput(t, outCh); out != readyOutput {
		t.Fatalf("first output = %q, want %q", out, readyOutput)
	}

	// Publish more than SPDY's stream flow-control window while the server
	// never reads stdin, causing putStdin.Write in pumpExecInput to block.
	largeInput := strings.Repeat("x", 128*KB)
	for range 4 {
		if err := h.Broker.Publish(inputSubject, &broker.Message{
			ObjectType: broker.ExecInputObject,
			Object:     largeInput,
		}); err != nil {
			t.Fatalf("Publish stdin: %v", err)
		}
	}
	// Best-effort wait for pumpExecInput to saturate SPDY's stream flow-control
	// window and block on putStdin; spdystream exposes no window-saturation
	// signal to poll on.
	time.Sleep(50 * time.Millisecond)

	stopCh := h.channelPool[channels.Stop].(channels.StopChannel)
	triggerStop(h, stopCh, req)

	waitForSessionAbsent(t, h, id)

	waited := make(chan struct{})
	go func() {
		h.sessionsWg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(3 * time.Second):
		t.Fatal("sessionsWg.Wait deadlocked while stdin pipe was blocked")
	}

	releaseServer()
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("exec server handler did not exit")
	}
}

func TestStreamSessionStopsWhenStdinPipeBlocks(t *testing.T) {
	t.Run("explicit stop request", func(t *testing.T) {
		assertExecSessionStopsPromptlyWhenStdinBlocks(t, func(h *Handler, _ channels.StopChannel, req model.ExecRequest) {
			stop := req
			stop.Stop = true
			if err := h.processExecRequest(model.ExecRequests{testStopRequestKey: stop}, config.ListenerConfig{}); err != nil {
				t.Fatalf("stop session: %v", err)
			}
		})
	})

	t.Run("global stop channel", func(t *testing.T) {
		assertExecSessionStopsPromptlyWhenStdinBlocks(t, func(_ *Handler, stopCh channels.StopChannel, _ model.ExecRequest) {
			stopCh.Stop()
		})
	})
}

// TestExecSessionStopCancelsStalledSPDYUpgrade verifies that an explicit
// per-session stop closes the request connection while client-go is waiting
// for the SPDY upgrade response. StreamWithContext cannot interrupt that read
// itself, so the connection must be closed when the session context ends.
func TestExecSessionStopCancelsStalledSPDYUpgrade(t *testing.T) {
	ignoreCurrent := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignoreCurrent) })

	upgradeStarted := make(chan struct{})
	upgradeCanceled := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	var upgradeStartedOnce sync.Once
	var upgradeCanceledOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }

	h := newExecTestHarness(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		upgradeStartedOnce.Do(func() { close(upgradeStarted) })
		select {
		case <-r.Context().Done():
			upgradeCanceledOnce.Do(func() { close(upgradeCanceled) })
		case <-release:
		}
	}))
	t.Cleanup(func() { waitForExecSessionDone(t, h, "exec session goroutines did not exit during cleanup") })
	t.Cleanup(func() { h.Broker.CloseConnection() })
	t.Cleanup(releaseServer)

	req := model.ExecRequest{ID: "req-stalled-upgrade", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := execSessionID(req)
	if err := h.processExecRequest(model.ExecRequests{"1": req}, config.ListenerConfig{}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	waitForExecSignal(t, upgradeStarted, "exec request did not reach the stalled SPDY upgrade handler")

	stop := req
	stop.Stop = true
	if err := h.processExecRequest(model.ExecRequests{testStopRequestKey: stop}, config.ListenerConfig{}); err != nil {
		t.Fatalf("stop session: %v", err)
	}

	waitForExecSignal(t, upgradeCanceled, "per-session stop did not close the pending SPDY upgrade connection")

	waitForSessionAbsent(t, h, id)
	waitForExecSessionDone(t, h, "exec session goroutines did not exit after the SPDY upgrade was canceled")
}

func waitForExecSignal(t *testing.T, signal <-chan struct{}, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatal(message)
	}
}

func waitForExecSessionDone(t *testing.T, h *Handler, message string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		h.sessionsWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error(message)
	}
}

func waitForBrokerEndpoint(t *testing.T, br broker.Handler, prefix string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, ep := range br.ConnectedEndpoints() {
			if strings.HasPrefix(ep, prefix) {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for subscription matching %q", prefix)
}

// TestStreamSessionForwardsStdinToContainer verifies normal stdin delivery
// through pumpExecInput over a live SPDY exec stream.
func TestStreamSessionForwardsStdinToContainer(t *testing.T) {
	ignoreCurrent := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		goleak.VerifyNone(t, ignoreCurrent)
	})

	release := make(chan struct{})
	serverDone := make(chan struct{})
	var releaseOnce sync.Once
	releaseServer := func() { releaseOnce.Do(func() { close(release) }) }

	echoHandler := newExecSPDYServerHandler(t, release, serverDone, func(byType map[string]acceptedSPDYStream) {
		stdinStream := byType[corev1.StreamTypeStdin]
		stdoutStream := byType[corev1.StreamTypeStdout]
		<-stdinStream.replySent
		<-stdoutStream.replySent

		buf := make([]byte, 64)
		n, err := stdinStream.stream.Read(buf)
		if err == nil && n > 0 {
			_, _ = stdoutStream.stream.Write(buf[:n])
		}
	})

	h := newExecTestHarness(t, echoHandler)
	t.Cleanup(releaseServer)
	t.Cleanup(func() { h.Broker.CloseConnection() })

	req := model.ExecRequest{ID: "req-stdin-echo", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := execSessionID(req)

	outCh := make(chan *broker.Message, 16)
	if err := h.Broker.SubscribeWithChannel(id, "", outCh); err != nil {
		t.Fatalf("SubscribeWithChannel(exec output): %v", err)
	}
	t.Cleanup(func() { _ = h.Broker.Unsubscribe(id) })

	if err := h.processExecRequest(model.ExecRequests{"1": req}, config.ListenerConfig{}); err != nil {
		t.Fatalf("start session: %v", err)
	}

	inputSubject := "input." + id
	waitForBrokerEndpoint(t, h.Broker, inputSubject+"::")

	if err := h.Broker.Publish(inputSubject, &broker.Message{
		ObjectType: broker.ExecInputObject,
		Object:     "hello-stdin",
	}); err != nil {
		t.Fatalf("Publish stdin: %v", err)
	}

	if got := receiveExecOutputSkippingErrors(t, outCh); got != "hello-stdin\n" {
		t.Fatalf("echoed stdout = %q, want %q", got, "hello-stdin\n")
	}

	stop := req
	stop.Stop = true
	if err := h.processExecRequest(model.ExecRequests{testStopRequestKey: stop}, config.ListenerConfig{}); err != nil {
		t.Fatalf("stop session: %v", err)
	}
	waitForSessionAbsent(t, h, id)
	h.sessionsWg.Wait()

	releaseServer()
	select {
	case <-serverDone:
	case <-time.After(3 * time.Second):
		t.Fatal("echo server handler did not exit")
	}
}

type errWriter struct{ err error }

func (w errWriter) Write([]byte) (int, error) { return 0, w.err }

type blockingStdinWriter struct {
	enteredOnce sync.Once
	entered     chan struct{}
	release     <-chan struct{}
}

func (w *blockingStdinWriter) Write(p []byte) (int, error) {
	w.enteredOnce.Do(func() { close(w.entered) })
	<-w.release
	return 0, io.ErrClosedPipe
}

func TestPumpExecInputWriteErrorDoesNotTerminateSession(t *testing.T) {
	logSpy := &countingErrorLogger{Handler: newTestLogger(t)}
	h := &Handler{Log: logSpy}

	subCh := make(chan *broker.Message, 2)
	done := make(chan struct{})
	calledTerminate := false
	terminate := func() {
		calledTerminate = true
		close(done)
	}

	var childWg sync.WaitGroup
	childWg.Add(1)
	go h.pumpExecInput("exec.ns.pod.ctr.req-write-err", subCh, errWriter{err: errors.New("broken stdin")}, done, terminate, &childWg)

	subCh <- &broker.Message{ObjectType: broker.ExecInputObject, Object: "ls"}

	waited := make(chan struct{})
	go func() {
		childWg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpExecInput did not return after write error")
	}

	if calledTerminate {
		t.Fatal("pumpExecInput must not terminate the whole session on a stdin write error")
	}
	if got := logSpy.count(); got != 1 {
		t.Fatalf("expected 1 logged error, got %d", got)
	}
}

func TestPumpExecInputClosedChannelTerminatesSession(t *testing.T) {
	h := &Handler{Log: newTestLogger(t)}
	subCh := make(chan *broker.Message)
	done := make(chan struct{})
	var terminateOnce sync.Once
	terminated := make(chan struct{})

	var childWg sync.WaitGroup
	childWg.Add(1)
	go h.pumpExecInput("exec.ns.pod.ctr.req-closed-ch", subCh, io.Discard, done, func() {
		terminateOnce.Do(func() {
			close(done)
			close(terminated)
		})
	}, &childWg)

	close(subCh)

	select {
	case <-terminated:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpExecInput did not terminate session when subCh closed")
	}
	childWg.Wait()
}

func TestPumpExecInputBlockedWriteUnblocksOnTeardown(t *testing.T) {
	h := &Handler{Log: newTestLogger(t)}
	subCh := make(chan *broker.Message, 1)
	done := make(chan struct{})
	release := make(chan struct{})
	writer := &blockingStdinWriter{
		entered: make(chan struct{}),
		release: release,
	}

	var childWg sync.WaitGroup
	childWg.Add(1)
	go h.pumpExecInput("exec.ns.pod.ctr.req-blocked", subCh, writer, done, func() {}, &childWg)

	subCh <- &broker.Message{ObjectType: broker.ExecInputObject, Object: "ls"}

	select {
	case <-writer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpExecInput never reached stdin Write")
	}

	// Simulate session teardown closing done and the stdin pipe while Write is blocked.
	close(done)
	close(release)

	waited := make(chan struct{})
	go func() {
		childWg.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(2 * time.Second):
		t.Fatal("pumpExecInput did not exit promptly after blocked Write unblocked")
	}
}

func TestSessionContextCancelsOnStopSession(t *testing.T) {
	stopCh := channels.NewStopChannel()
	defer stopCh.Stop()

	h := &Handler{
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	const id = "exec.ns.pod.ctr.req-ctx"
	sessionCh, created := h.addSession(id)
	if !created {
		t.Fatal("expected session to be created")
	}

	ctx, cancel := h.sessionContext(sessionCh)
	defer cancel()

	select {
	case <-ctx.Done():
		t.Fatal("session context canceled before execCleanup")
	default:
	}

	// Stopping the session via execCleanup must cancel the session context
	// without closing the global handler stop channel.
	execCleanup(h, id)

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected execCleanup to cancel sessionContext")
	}

	select {
	case <-stopCh:
		t.Fatal("global stopCh should remain open")
	default:
	}
}

type subscribeFailExecBroker struct {
	broker.Handler
	subscribeErr error
	mu           sync.Mutex
	published    []struct {
		subject string
		msg     *broker.Message
	}
	unsubscribed []string
}

func (b *subscribeFailExecBroker) SubscribeWithChannel(string, string, chan *broker.Message) error {
	return b.subscribeErr
}

func (b *subscribeFailExecBroker) Publish(subject string, msg *broker.Message) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.published = append(b.published, struct {
		subject string
		msg     *broker.Message
	}{subject: subject, msg: msg})
	return nil
}

func (b *subscribeFailExecBroker) Unsubscribe(subject string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unsubscribed = append(b.unsubscribed, subject)
	return nil
}

func TestStreamSessionAbortsWhenInputSubscribeFails(t *testing.T) {
	subErr := errors.New("input subscribe failed")
	brk := &subscribeFailExecBroker{subscribeErr: subErr}
	stopCh := channels.NewStopChannel()
	defer stopCh.Stop()

	var execHit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		execHit.Store(true)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig: %v", err)
	}

	h := &Handler{
		Broker:      brk,
		kubeClient:  &mesherykube.Client{KubeClient: clientset, RestConfig: rest.Config{Host: srv.URL}},
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	req := model.ExecRequest{ID: "req-sub-fail", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := fmt.Sprintf("exec.%s.%s.%s.%s", req.Namespace, req.Name, req.Container, req.ID)
	h.addSession(id)

	h.streamSession(id, req, config.ListenerConfig{})

	if _, ok := h.getSession(id); ok {
		t.Fatal("expected session to be deleted after subscribe failure")
	}
	if execHit.Load() {
		t.Fatal("expected SPDY exec not to be started when input subscribe fails")
	}

	brk.mu.Lock()
	defer brk.mu.Unlock()
	if len(brk.unsubscribed) != 0 {
		t.Fatalf("expected no Unsubscribe calls when SubscribeWithChannel failed, got %v", brk.unsubscribed)
	}
	if len(brk.published) != 1 || brk.published[0].subject != id {
		t.Fatalf("expected 1 error message published to %q, got %+v", id, brk.published)
	}
	if got := brk.published[0].msg; got == nil || got.ObjectType != broker.ErrorObject || !strings.Contains(fmt.Sprint(got.Object), subErr.Error()) {
		t.Fatalf("published message = %+v, want ErrorObject containing %q", got, subErr.Error())
	}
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

func waitForPoolStop(t *testing.T, h *Handler, stopCh channels.StopChannel) {
	t.Helper()
	stopCh.Stop()
	done := make(chan struct{})
	go func() {
		h.sessionsWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tracked streamChannelPool to stop")
	}
}

func TestProcessActiveExecRequestImmediatePublish(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	br := channel.NewChannelBrokerHandler()
	defer br.CloseConnection()
	activeCh := make(chan *broker.Message, 4)
	if err := br.SubscribeWithChannel(activeExecSessionsSubject, "", activeCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	defer func() { _ = br.Unsubscribe(activeExecSessionsSubject) }()

	stopCh := channels.NewStopChannel()
	h := &Handler{
		Log:    newTestLogger(t),
		Broker: br,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
		sessions:           make(map[string]channels.StopChannel),
		poolTickerInterval: 10 * time.Second,
	}
	defer waitForPoolStop(t, h, stopCh)

	execID := execSessionID(model.ExecRequest{ID: "imm-1", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer})
	h.addSession(execID)

	if err := h.processActiveExecRequest(); err != nil {
		t.Fatalf("processActiveExecRequest error: %v", err)
	}
	waitForActiveExecChannels(t, activeCh, execID, "processActiveExecRequest immediate publish")
}

func TestProcessActiveExecRequestStartsStreamOnPublishError(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	baseBr := channel.NewChannelBrokerHandler()
	defer baseBr.CloseConnection()
	br := &publishToggleBroker{Handler: baseBr}
	br.failPublish.Store(true)

	activeCh := make(chan *broker.Message, 4)
	if err := br.SubscribeWithChannel(activeExecSessionsSubject, "", activeCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	defer func() { _ = br.Unsubscribe(activeExecSessionsSubject) }()

	stopCh := channels.NewStopChannel()
	h := &Handler{
		Log:    newTestLogger(t),
		Broker: br,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
		sessions:           make(map[string]channels.StopChannel),
		poolTickerInterval: 5 * time.Millisecond,
	}
	defer waitForPoolStop(t, h, stopCh)

	execID := execSessionID(model.ExecRequest{ID: "retry-1", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer})
	h.addSession(execID)

	err := h.processActiveExecRequest()
	if got := meshkiterrors.GetCode(err); got != ErrGetObjectCode {
		t.Fatalf("expected error code %s, got %q (err=%v)", ErrGetObjectCode, got, err)
	}

	br.failPublish.Store(false)
	waitForActiveExecChannels(t, activeCh, execID, "streamChannelPool recovery tick")
}

func TestProcessActiveExecRequestNilBrokerReturnsErrorWithoutPanic(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	stopCh := channels.NewStopChannel()
	h := &Handler{
		Broker: nil,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
		poolTickerInterval: 10 * time.Second,
	}
	defer waitForPoolStop(t, h, stopCh)

	err := h.processActiveExecRequest()
	if got := meshkiterrors.GetCode(err); got != ErrNilBrokerCode {
		t.Fatalf("expected error code %s, got %q (err=%v)", ErrNilBrokerCode, got, err)
	}
}
