package meshsync

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	testLogNamespace   = "default"
	testLogPod         = "web-0"
	testLogContainer   = "app"
	testLogSubject     = "logs.test"
	testViewer1ID      = "viewer-1"
	testViewer2ID      = "viewer-2"
	testFirstLine      = "line-1\n"
	testSecondLine     = "line-2\n"
	testStopRequestKey = "stop"
)

func TestPodLogOptionsTailLines(t *testing.T) {
	cases := []struct {
		name      string
		tailLines int64
		want      *int64
	}{
		{name: "unset returns the whole log", tailLines: 0, want: nil},
		{name: "negative is treated as unset", tailLines: -1, want: nil},
		{name: "positive limits the history", tailLines: 100, want: int64Ptr(100)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := podLogOptions(model.LogRequest{Container: testLogContainer, Follow: true, TailLines: tc.tailLines})
			if (opts.TailLines == nil) != (tc.want == nil) || (opts.TailLines != nil && *opts.TailLines != *tc.want) {
				t.Fatalf("TailLines = %v, want %v", deref(opts.TailLines), deref(tc.want))
			}
			if opts.Container != testLogContainer || !opts.Follow || !opts.Timestamps {
				t.Fatalf("unexpected options: %+v", opts)
			}
		})
	}
}

func TestPodLogOptionsDoesNotAliasRequest(t *testing.T) {
	req := model.LogRequest{TailLines: 10}
	opts := podLogOptions(req)
	req.TailLines = 20
	if *opts.TailLines != 10 {
		t.Fatalf("TailLines = %d, want 10", *opts.TailLines)
	}
}

func TestLogSessionIDIncludesRequestID(t *testing.T) {
	reqA := model.LogRequest{ID: "req-a", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	reqB := model.LogRequest{ID: "req-b", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}

	idA := logSessionID(reqA)
	idB := logSessionID(reqB)
	if idA == idB {
		t.Fatalf("distinct request IDs produced identical session key %q", idA)
	}
	if want := "logs.default.web-0.app.req-a"; idA != want {
		t.Fatalf("logSessionID(reqA) = %q, want %q", idA, want)
	}
}

func TestProcessLogRequestConcurrentViewersAndIsolatedStop(t *testing.T) {
	releaseSecondLine := make(chan struct{})
	h, msgCh, _, _ := newLogStreamTestHarness(t, releaseSecondLine)
	cfg := config.ListenerConfig{PublishTo: testLogSubject}

	viewer1 := model.LogRequest{ID: testViewer1ID, Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer, Follow: true}
	viewer2 := model.LogRequest{ID: testViewer2ID, Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer, Follow: true}

	if err := h.processLogRequest(model.LogRequests{"1": viewer1}, cfg); err != nil {
		t.Fatalf("start viewer1: %v", err)
	}
	if err := h.processLogRequest(model.LogRequests{"2": viewer2}, cfg); err != nil {
		t.Fatalf("start viewer2: %v", err)
	}

	waitForLogIDs(t, msgCh, map[string]string{
		testViewer1ID: testFirstLine,
		testViewer2ID: testFirstLine,
	})

	// Stopping viewer-1 must close only viewer-1 and leave viewer-2 streaming.
	stop1 := viewer1
	stop1.Stop = true
	if err := h.processLogRequest(model.LogRequests{"stop1": stop1}, cfg); err != nil {
		t.Fatalf("stop viewer1: %v", err)
	}
	waitForSessionAbsent(t, h, logSessionID(viewer1))
	if _, ok := h.getSession(logSessionID(viewer2)); !ok {
		t.Fatalf("stopping viewer-1 unexpectedly removed viewer-2's session")
	}

	close(releaseSecondLine)
	waitForLogIDs(t, msgCh, map[string]string{
		testViewer2ID: testSecondLine,
	})

	stop2 := viewer2
	stop2.Stop = true
	if err := h.processLogRequest(model.LogRequests{"stop2": stop2}, cfg); err != nil {
		t.Fatalf("stop viewer2: %v", err)
	}
	waitForSessionAbsent(t, h, logSessionID(viewer2))
}

func TestProcessLogRequestDeduplicatesSameRequestID(t *testing.T) {
	releaseSecondLine := make(chan struct{})
	h, msgCh, streamCount, streamReqs := newLogStreamTestHarness(t, releaseSecondLine)
	cfg := config.ListenerConfig{PublishTo: testLogSubject}

	viewer := model.LogRequest{ID: "same-viewer", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer, Follow: true}
	if err := h.processLogRequest(model.LogRequests{"1": viewer}, cfg); err != nil {
		t.Fatalf("first start: %v", err)
	}
	select {
	case <-streamReqs:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial log stream request")
	}
	waitForLogIDs(t, msgCh, map[string]string{"same-viewer": testFirstLine})

	// A duplicate start with the same req.ID must not open a second stream.
	if err := h.processLogRequest(model.LogRequests{"dup": viewer}, cfg); err != nil {
		t.Fatalf("duplicate start: %v", err)
	}
	select {
	case <-streamReqs:
		t.Fatal("duplicate start unexpectedly opened a second log stream")
	case <-time.After(150 * time.Millisecond):
	}
	if got := streamCount.Load(); got != 1 {
		t.Fatalf("stream requests = %d, want 1", got)
	}

	stop := viewer
	stop.Stop = true
	if err := h.processLogRequest(model.LogRequests{testStopRequestKey: stop}, cfg); err != nil {
		t.Fatalf("stop viewer: %v", err)
	}
	waitForSessionAbsent(t, h, logSessionID(viewer))
}

func newLogStreamTestHarness(t *testing.T, releaseSecondLine <-chan struct{}) (*Handler, chan *broker.Message, *atomic.Int32, <-chan struct{}) {
	t.Helper()

	var streamCount atomic.Int32
	streamReqs := make(chan struct{}, 8)
	h, msgCh := newLogStreamServerHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		streamCount.Add(1)
		select {
		case streamReqs <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "text/plain")
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, testFirstLine)
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-releaseSecondLine:
			_, _ = fmt.Fprint(w, testSecondLine)
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		case <-r.Context().Done():
		}
	}))
	return h, msgCh, &streamCount, streamReqs
}

// newLogStreamServerHarness returns a Handler whose Kubernetes client reads pod
// logs from apiServer, and a channel receiving everything published on
// testLogSubject.
func newLogStreamServerHarness(t *testing.T, apiServer http.Handler) (*Handler, chan *broker.Message) {
	t.Helper()

	srv := httptest.NewServer(apiServer)
	t.Cleanup(srv.Close)

	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("kubernetes.NewForConfig: %v", err)
	}

	br := channel.NewChannelBrokerHandler()
	msgCh := make(chan *broker.Message, 32)
	if err := br.SubscribeWithChannel(testLogSubject, "", msgCh); err != nil {
		t.Fatalf("SubscribeWithChannel: %v", err)
	}
	t.Cleanup(func() { _ = br.Unsubscribe(testLogSubject) })

	stopCh := channels.NewStopChannel()
	t.Cleanup(func() { close(stopCh) })

	h := &Handler{
		Log:        newTestLogger(t),
		Broker:     br,
		kubeClient: &mesherykube.Client{KubeClient: clientset},
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
	}
	return h, msgCh
}

// runLogRequestToEnd serves body as a complete (non-follow) pod log, runs one
// log request to the end of the stream, and returns the published messages.
// With flush set the body is sent chunked and the end of the response arrives
// later, so the client reads the data and io.EOF separately; without it the
// body has a Content-Length and its last bytes can arrive together with io.EOF.
func runLogRequestToEnd(t *testing.T, body string, flush bool) []*broker.Message {
	t.Helper()
	h, msgCh := newLogStreamServerHarness(t, completeLogServer(body, flush))
	req := model.LogRequest{ID: "req-eof", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	if err := h.processLogRequest(model.LogRequests{"1": req}, config.ListenerConfig{PublishTo: testLogSubject}); err != nil {
		t.Fatalf("processLogRequest: %v", err)
	}
	h.sessionsWg.Wait()

	msgs := collectLogMessages(t, msgCh, len(body))
	for _, msg := range msgs {
		obj, ok := msg.Object.(*model.LogObject)
		if !ok || msg.ObjectType != broker.LogStreamObject || msg.EventType != broker.Add ||
			obj.ID != req.ID || obj.Primary != req.Name || obj.Secondary != req.Container {
			t.Fatalf("message fields changed: %+v (object %+v)", msg, msg.Object)
		}
	}
	return msgs
}

// completeLogServer serves body as a whole pod log and ends the response. With
// flush set it sends the body first and ends the response 50ms later.
func completeLogServer(body string, flush bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprint(w, body)
		if flush {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// collectLogMessages receives log messages until they carry wantBytes of data,
// then waits briefly to catch any unexpected extra message. The broker forwards
// asynchronously, so the stream having ended is not enough to stop receiving.
func collectLogMessages(t *testing.T, msgCh <-chan *broker.Message, wantBytes int) []*broker.Message {
	t.Helper()
	var msgs []*broker.Message
	received := 0
	deadline := time.After(3 * time.Second)
	for received < wantBytes {
		select {
		case msg := <-msgCh:
			msgs = append(msgs, msg)
			if obj, ok := msg.Object.(*model.LogObject); ok {
				received += len(obj.Data)
			}
		case <-deadline:
			t.Fatalf("timed out after %d of %d bytes in %d message(s)", received, wantBytes, len(msgs))
		}
	}
	select {
	case msg := <-msgCh:
		t.Fatalf("unexpected extra message: %+v", msg)
	case <-time.After(100 * time.Millisecond):
	}
	return msgs
}

// Regression: a complete short log, whose bytes arrive together with io.EOF,
// used to publish nothing.
func TestStreamLogsPublishesFinalBytesReturnedWithEOF(t *testing.T) {
	msgs := runLogRequestToEnd(t, "only-line\n", false)
	if len(msgs) != 1 || msgs[0].Object.(*model.LogObject).Data != "only-line\n" {
		t.Fatalf("published %d message(s), want one with %q", len(msgs), "only-line\n")
	}
}

// Regression: a character spanning the 2000-byte read boundary used to be split
// into two invalid halves that reached the consumer as two U+FFFD characters, and with
// a Content-Length body the tail after the first read was lost entirely.
func TestStreamLogsKeepsUTF8CharactersWholeAcrossReads(t *testing.T) {
	body := strings.Repeat("a", logStreamReadSize-1) + "é line-end\nsecond line ✓ 😀\n"
	for _, flush := range []bool{false, true} {
		t.Run(fmt.Sprintf("flush=%v", flush), func(t *testing.T) {
			msgs := runLogRequestToEnd(t, body, flush)
			var raw, wire strings.Builder
			for _, msg := range msgs {
				data := msg.Object.(*model.LogObject).Data
				if !utf8.ValidString(data) {
					t.Fatalf("published invalid UTF-8 ending in % x", []byte(data[max(0, len(data)-3):]))
				}
				raw.WriteString(data)
				wire.WriteString(decodeWireText(t, msg))
			}
			if raw.String() != body {
				t.Fatalf("published text differs from the pod log")
			}
			if wire.String() != body {
				t.Fatalf("text after JSON encoding differs from the pod log: %q", wire.String()[logStreamReadSize-5:])
			}
		})
	}
}

func waitForLogIDs(t *testing.T, msgCh <-chan *broker.Message, want map[string]string) {
	t.Helper()
	remaining := make(map[string]string, len(want))
	for k, v := range want {
		remaining[k] = v
	}
	deadline := time.After(3 * time.Second)
	for len(remaining) > 0 {
		select {
		case msg := <-msgCh:
			obj, ok := msg.Object.(*model.LogObject)
			if !ok {
				continue
			}
			if expected, needed := remaining[obj.ID]; needed && obj.Data == expected {
				delete(remaining, obj.ID)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for log messages: missing %v", remaining)
		}
	}
}

func waitForSessionAbsent(t *testing.T, h *Handler, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := h.getSession(id); !ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %q still present after timeout", id)
}

func int64Ptr(v int64) *int64 { return &v }

func deref(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

type trackingReadCloser struct {
	closed atomic.Bool
}

func (r *trackingReadCloser) Read(_ []byte) (int, error) {
	return 0, io.EOF
}

func (r *trackingReadCloser) Close() error {
	r.closed.Store(true)
	return nil
}

func TestStreamLogsNilLogAndStreamErrorDoesNotPanic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "log stream unavailable", http.StatusInternalServerError)
	}))
	defer srv.Close()

	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatalf("new clientset: %v", err)
	}

	stopCh := channels.NewStopChannel()
	defer close(stopCh)

	h := &Handler{
		kubeClient:  &mesherykube.Client{KubeClient: clientset},
		Broker:      channel.NewChannelBrokerHandler(),
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	req := model.LogRequest{ID: "nil-log-err", Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := logSessionID(req)
	h.addSession(id)

	h.streamLogs(id, req, config.ListenerConfig{PublishTo: testLogSubject})

	if _, ok := h.getSession(id); ok {
		t.Fatalf("session %q should be deleted after stream error", id)
	}
}

func TestStreamLogsNilBrokerDoesNotPanic(t *testing.T) {
	stopCh := channels.NewStopChannel()
	defer close(stopCh)

	h := &Handler{
		kubeClient:  &mesherykube.Client{KubeClient: &kubernetes.Clientset{}},
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	req := model.LogRequest{ID: testNilBrokerID, Namespace: testLogNamespace, Name: testLogPod, Container: testLogContainer}
	id := logSessionID(req)
	h.addSession(id)

	h.streamLogs(id, req, config.ListenerConfig{PublishTo: testLogSubject})

	if _, ok := h.getSession(id); ok {
		t.Fatalf("session %q should be deleted when Broker is nil", id)
	}
}

func TestAwaitLogStreamStopNilLogDoesNotPanic(t *testing.T) {
	t.Run("session stop", func(t *testing.T) {
		stopCh := channels.NewStopChannel()
		defer close(stopCh)

		h := &Handler{
			channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
		}
		id := "logs.default.web-0.app.stop-session"
		h.addSession(id)
		h.stopSession(id)

		rc := &trackingReadCloser{}
		h.awaitLogStreamStop(id, rc, make(chan struct{}))

		if !rc.closed.Load() {
			t.Fatal("expected resp to be closed on session stop")
		}
	})

	t.Run("global stop", func(t *testing.T) {
		stopCh := channels.NewStopChannel()
		close(stopCh)

		h := &Handler{
			channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
		}
		id := "logs.default.web-0.app.stop-global"
		h.addSession(id)

		rc := &trackingReadCloser{}
		h.awaitLogStreamStop(id, rc, make(chan struct{}))

		if !rc.closed.Load() {
			t.Fatal("expected resp to be closed on global stop")
		}
	})
}

func TestLogStreamStopCancelsInFlightStreamContext(t *testing.T) {
	inFlight := make(chan struct{})
	ctxCanceled := make(chan struct{})
	var inFlightOnce atomic.Bool

	h, _ := newLogStreamServerHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if inFlightOnce.CompareAndSwap(false, true) {
			close(inFlight)
		}
		<-r.Context().Done()
		close(ctxCanceled)
	}))

	req := model.LogRequest{
		ID:        "req-inflight-stop",
		Namespace: testLogNamespace,
		Name:      testLogPod,
		Container: testLogContainer,
		Follow:    true,
	}
	id := logSessionID(req)

	if err := h.processLogRequest(model.LogRequests{"1": req}, config.ListenerConfig{PublishTo: testLogSubject}); err != nil {
		t.Fatalf("processLogRequest start: %v", err)
	}

	select {
	case <-inFlight:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight pod log Stream(ctx) request")
	}

	stop := req
	stop.Stop = true
	if err := h.processLogRequest(model.LogRequests{testStopRequestKey: stop}, config.ListenerConfig{PublishTo: testLogSubject}); err != nil {
		t.Fatalf("processLogRequest stop: %v", err)
	}

	select {
	case <-ctxCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected Stop: true to cancel in-flight GetLogs().Stream(ctx) context")
	}

	waitForSessionAbsent(t, h, id)
	h.sessionsWg.Wait()
}
