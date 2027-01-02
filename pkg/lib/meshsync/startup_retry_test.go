package meshsync

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	crPath         = "/apis/meshery.io/v1alpha1/namespaces/meshery/meshsyncs/meshery-meshsync"
	crGroupPath    = "/apis/meshery.io/v1alpha1"
	kubeSystemPath = "/api/v1/namespaces/kube-system"
	testClusterID  = "test-cluster-id"
	podKind        = "Pod"
	secretKind     = "Secret"
	// podsOnlyCR whitelists pods, so any Secret that is sent came from the default list.
	podsOnlyCR = `{"apiVersion":"meshery.io/v1alpha1","kind":"MeshSync","metadata":{"name":"meshery-meshsync","namespace":"meshery"},
"spec":{"watch-list":{"data":{"whitelist":"[{\"Resource\":\"pods.v1.\",\"Events\":[\"ADDED\"]}]"}}}}`
)

var statusReasons = map[int]metav1.StatusReason{
	http.StatusNotFound:           metav1.StatusReasonNotFound,
	http.StatusForbidden:          metav1.StatusReasonForbidden,
	http.StatusServiceUnavailable: metav1.StatusReasonServiceUnavailable,
}

// failedReads answers the requests from first to last for path with status. A
// zero status leaves them without an answer.
type failedReads struct {
	path        string
	first, last int
	status      int
}

// startupKubeAPI serves one Pod, one Secret and the MeshSync CR, except for
// the requests in fails.
func startupKubeAPI(t *testing.T, fails ...failedReads) []byte {
	t.Helper()
	var mu sync.Mutex
	hits := map[string]int{}
	return serveKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		hits[r.URL.Path]++
		n := hits[r.URL.Path]
		mu.Unlock()
		for _, f := range fails {
			if f.path == r.URL.Path && n >= f.first && n <= f.last {
				if f.status == 0 {
					<-r.Context().Done()
					return
				}
				writeStatus(w, f.status, string(statusReasons[f.status]))
				return
			}
		}
		if body, ok := startupObjects[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		serveOneObject(w, r)
	})
}

// startupObjects holds the responses that do not depend on the query.
var startupObjects = map[string]string{
	crPath:         podsOnlyCR,
	crGroupPath:    `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"meshery.io/v1alpha1","resources":[{"name":"meshsyncs","namespaced":true,"kind":"MeshSync","verbs":["get"]}]}`,
	kubeSystemPath: `{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"` + testClusterID + `"}}`,
}

// serveOneObject lists and watches one Pod and one Secret.
func serveOneObject(w http.ResponseWriter, r *http.Request) {
	kind, ok := map[string]string{"/api/v1/pods": podKind, "/api/v1/secrets": secretKind}[r.URL.Path]
	query := r.URL.Query()
	switch {
	case !ok:
		writeStatus(w, http.StatusNotFound, "NotFound")
	case query.Has("sendInitialEvents"):
		writeStatus(w, http.StatusUnprocessableEntity, "Invalid")
	case query.Has("watch"):
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	default:
		_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"%[1]sList","metadata":{"resourceVersion":"1"},"items":[{"apiVersion":"v1","kind":%[1]q,"metadata":{"name":"one","namespace":"default","uid":"uid","resourceVersion":"1"}}]}`, kind)
	}
}

// sentResources records the kind and cluster ID of every resource published.
type sentResources struct {
	broker.Handler
	mu   sync.Mutex
	sent map[string]string
}

func (b *sentResources) Publish(_ string, message *broker.Message) error {
	if res, ok := message.Object.(model.KubernetesResource); ok {
		b.mu.Lock()
		b.sent[res.Kind] = res.ClusterID
		b.mu.Unlock()
	}
	return nil
}

func (b *sentResources) snapshot() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]string, len(b.sent))
	for k, v := range b.sent {
		out[k] = v
	}
	return out
}

// runForResources runs MeshSync until a Pod is sent, waits a little for other
// kinds, and returns what was sent.
func runForResources(t *testing.T, kubeConfig []byte) map[string]string {
	t.Helper()
	inner := channel.NewChannelBrokerHandler()
	t.Cleanup(inner.CloseConnection)
	br := &sentResources{Handler: inner, sent: map[string]string{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(newLibTestLogger(t),
			WithOutputMode(config.OutputModeBroker), WithBrokerHandler(br),
			WithKubeConfig(kubeConfig), WithContext(ctx))
	}()
	require.Eventually(t, func() bool { return len(br.snapshot()) > 0 }, 15*time.Second, 20*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	return br.snapshot()
}

func TestRunRetriesStartupReads(t *testing.T) {
	podsOnly := map[string]string{podKind: testClusterID}
	everything := map[string]string{podKind: testClusterID, secretKind: testClusterID}
	const always = math.MaxInt

	tests := []struct {
		name  string
		fails []failedReads
		want  map[string]string
	}{
		{
			name: "API server down at first",
			fails: []failedReads{
				{crPath, 1, 2, http.StatusServiceUnavailable},
				{kubeSystemPath, 1, 2, http.StatusServiceUnavailable},
			},
			want: podsOnly,
		},
		{
			name:  "only a second read of the CR fails",
			fails: []failedReads{{crPath, 2, 2, http.StatusServiceUnavailable}},
			want:  podsOnly,
		},
		{
			name:  "only the cluster ID lookup fails",
			fails: []failedReads{{kubeSystemPath, 1, 1, http.StatusServiceUnavailable}},
			want:  podsOnly,
		},
		{
			name:  "no permission at first and the CRD is installed",
			fails: []failedReads{{crPath, 1, 1, http.StatusForbidden}},
			want:  podsOnly,
		},
		{
			name: "no permission at first and the CRD check fails",
			fails: []failedReads{
				{crPath, 1, 1, http.StatusForbidden},
				{crGroupPath, 1, 1, http.StatusServiceUnavailable},
			},
			want: podsOnly,
		},
		{
			name: "no permission and the CRD is not installed",
			fails: []failedReads{
				{crPath, 1, always, http.StatusForbidden},
				{crGroupPath, 1, always, http.StatusNotFound},
			},
			want: everything,
		},
		{
			name:  "no CR",
			fails: []failedReads{{crPath, 1, always, http.StatusNotFound}},
			want:  everything,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, runForResources(t, startupKubeAPI(t, tt.fails...)))
		})
	}
}

// crWithWatchList returns a MeshSync CR with the given watch-list data, as JSON.
func crWithWatchList(data string) string {
	return `{"apiVersion":"meshery.io/v1alpha1","kind":"MeshSync","metadata":{"name":"meshery-meshsync","namespace":"meshery"},"spec":{"watch-list":{"data":` + data + `}}}`
}

// kubeAPIWithFirstCR answers the first reads CR requests with firstCR, and the
// later ones with podsOnlyCR.
func kubeAPIWithFirstCR(t *testing.T, firstCR string, reads int32) []byte {
	t.Helper()
	var hits atomic.Int32
	return serveKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, ok := startupObjects[r.URL.Path]
		if r.URL.Path == crPath && hits.Add(1) <= reads {
			body = firstCR
		}
		if ok {
			_, _ = w.Write([]byte(body))
			return
		}
		serveOneObject(w, r)
	})
}

func TestRunWaitsForAValidWatchList(t *testing.T) {
	podsOnly := map[string]string{podKind: testClusterID}
	everything := map[string]string{podKind: testClusterID, secretKind: testClusterID}

	tests := []struct {
		name      string
		watchList string
		want      map[string]string
	}{
		{"broken JSON", `{"whitelist":"[{\"Resource\":\"pods.v1.\"}"}`, podsOnly},
		{"both lists set", `{"whitelist":"[{\"Resource\":\"pods.v1.\"}]","blacklist":"[\"secrets.v1.\"]"}`, podsOnly},
		// The Helm chart accepts [], so it must not block startup.
		{"empty list", `{"whitelist":"[]"}`, everything},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, runForResources(t, kubeAPIWithFirstCR(t, crWithWatchList(tt.watchList), 2)))
		})
	}
}

// TestRunReturnsTheWatchListError checks that a run with a time limit ends with
// the parse error and sends nothing.
func TestRunReturnsTheWatchListError(t *testing.T) {
	inner := channel.NewChannelBrokerHandler()
	t.Cleanup(inner.CloseConnection)
	br := &sentResources{Handler: inner, sent: map[string]string{}}
	kubeConfig := kubeAPIWithFirstCR(t, crWithWatchList(`{"whitelist":"[{"}`), math.MaxInt32)

	err := Run(newLibTestLogger(t),
		WithOutputMode(config.OutputModeBroker), WithBrokerHandler(br),
		WithKubeConfig(kubeConfig), WithStopAfterDuration(time.Second))
	require.ErrorContains(t, err, "unexpected end of JSON input")
	assert.Empty(t, br.snapshot())
}

func TestRunStopsWhileRetrying(t *testing.T) {
	var reads atomic.Int32
	kubeConfig := serveKubeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable")
	})
	run := func(ctx context.Context, opts ...OptionsSetter) error {
		done := make(chan error, 1)
		go func() {
			done <- Run(newLibTestLogger(t), append([]OptionsSetter{
				WithKubeConfig(kubeConfig), WithContext(ctx),
				WithOutputMode(config.OutputModeFile),
				WithOutputFileName(filepath.Join(t.TempDir(), "out.yaml")),
			}, opts...)...)
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("Run kept retrying")
			return nil
		}
	}

	t.Run("context canceled", func(t *testing.T) {
		reads.Store(0)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for reads.Load() == 0 {
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
		}()
		require.NoError(t, run(ctx))
	})
	t.Run("one-shot run canceled", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		var incomplete *IncompleteSyncError
		require.ErrorAs(t, run(ctx, WithExitAfterSync(time.Minute)), &incomplete)
	})
	t.Run("sync timeout", func(t *testing.T) {
		require.Error(t, run(context.Background(), WithExitAfterSync(300*time.Millisecond)))
	})
	t.Run("stop after", func(t *testing.T) {
		require.Error(t, run(context.Background(), WithStopAfterDuration(300*time.Millisecond)))
	})
}

// -stopAfter limits the retries, not the first read of each value.
func TestRunShortStopAfterStillStarts(t *testing.T) {
	run := func(fails ...failedReads) error {
		return Run(newLibTestLogger(t),
			WithKubeConfig(startupKubeAPI(t, fails...)),
			WithOutputMode(config.OutputModeFile),
			WithOutputFileName(filepath.Join(t.TempDir(), "out.yaml")),
			WithStopAfterDuration(0))
	}
	require.NoError(t, run())
	require.Error(t, run(failedReads{crPath, 1, math.MaxInt, http.StatusServiceUnavailable}))
}

// A server that accepts a request and never answers must not keep Run waiting.
func TestRunStopsWhenAStartupReadHangs(t *testing.T) {
	run := func(t *testing.T, path string, limit OptionsSetter, fails ...failedReads) {
		t.Helper()
		t.Parallel()
		kubeConfig := startupKubeAPI(t, append(fails, failedReads{path, 1, math.MaxInt, 0})...)
		done := make(chan error, 1)
		go func() {
			done <- Run(newLibTestLogger(t),
				WithKubeConfig(kubeConfig), WithContext(t.Context()),
				WithOutputMode(config.OutputModeFile),
				WithOutputFileName(filepath.Join(t.TempDir(), "out.yaml")),
				limit)
		}()
		select {
		case err := <-done:
			require.Error(t, err)
		case <-time.After(startupReadMinTimeout + 5*time.Second):
			t.Fatal("Run kept waiting for the read")
		}
	}
	noPermission := failedReads{crPath, 1, math.MaxInt, http.StatusForbidden}

	t.Run("CR", func(t *testing.T) { run(t, crPath, WithStopAfterDuration(0)) })
	t.Run("CRD check", func(t *testing.T) { run(t, crGroupPath, WithStopAfterDuration(0), noPermission) })
	t.Run("cluster ID", func(t *testing.T) { run(t, kubeSystemPath, WithStopAfterDuration(0)) })
	t.Run("sync timeout", func(t *testing.T) { run(t, crPath, WithExitAfterSync(300*time.Millisecond)) })
}

// When the API server refuses the cluster ID lookup, Run must not ask again: a
// second request would have no time limit.
func TestRunReadsARefusedClusterIDOnce(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			kubeConfig := startupKubeAPI(t,
				failedReads{kubeSystemPath, 1, 1, status},
				failedReads{kubeSystemPath, 2, math.MaxInt, 0})
			assert.Equal(t, map[string]string{podKind: ""}, runForResources(t, kubeConfig))
		})
	}
	t.Run("short stop after", func(t *testing.T) {
		done := make(chan error, 1)
		kubeConfig := startupKubeAPI(t,
			failedReads{kubeSystemPath, 1, 1, http.StatusForbidden},
			failedReads{kubeSystemPath, 2, math.MaxInt, 0})
		go func() {
			done <- Run(newLibTestLogger(t),
				WithKubeConfig(kubeConfig),
				WithOutputMode(config.OutputModeFile),
				WithOutputFileName(filepath.Join(t.TempDir(), "out.yaml")),
				WithStopAfterDuration(300*time.Millisecond))
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(startupReadMinTimeout):
			t.Fatal("Run asked for the cluster ID again")
		}
	})
}

func TestStartupReadTimeout(t *testing.T) {
	assert.Equal(t, startupReadMaxTimeout, startupReadTimeout(context.Background()))
	for left, want := range map[time.Duration]time.Duration{
		time.Hour:        startupReadMaxTimeout,
		10 * time.Second: 10 * time.Second,
		time.Second:      startupReadMinTimeout,
		-time.Second:     startupReadMinTimeout,
	} {
		ctx, cancel := context.WithTimeout(context.Background(), left)
		assert.InDelta(t, want, startupReadTimeout(ctx), float64(time.Second), "%s left", left)
		cancel()
	}
}
