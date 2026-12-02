package meshsync

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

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
	testLogNamespace = "default"
	testLogPod       = "web-0"
	testLogContainer = "app"
	testLogSubject   = "logs.test"
	testViewer1ID    = "viewer-1"
	testViewer2ID    = "viewer-2"
	testFirstLine    = "line-1\n"
	testSecondLine   = "line-2\n"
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
	if err := h.processLogRequest(model.LogRequests{"stop": stop}, cfg); err != nil {
		t.Fatalf("stop viewer: %v", err)
	}
	waitForSessionAbsent(t, h, logSessionID(viewer))
}

func newLogStreamTestHarness(t *testing.T, releaseSecondLine <-chan struct{}) (*Handler, chan *broker.Message, *atomic.Int32, <-chan struct{}) {
	t.Helper()

	var streamCount atomic.Int32
	streamReqs := make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	return h, msgCh, &streamCount, streamReqs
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
