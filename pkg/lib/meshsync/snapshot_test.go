package meshsync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/file"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	coreResources = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[{"name":"pods","kind":"Pod","namespaced":true,"verbs":["list","watch"]}]}`
	podsEntry     = "pods.v1."
	podArg        = "pod"
	podsPath      = "pods"
	testPodCount  = 3
)

// newSnapshotKubeAPI serves the core group with pods as its only resource.
// podsStatus is the status of a pod list request.
func newSnapshotKubeAPI(t *testing.T, podsStatus int) []byte {
	t.Helper()
	return serveKubeAPI(t, snapshotKubeAPIHandler(podsStatus))
}

func snapshotKubeAPIHandler(podsStatus int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch path.Base(r.URL.Path) {
		case "v1":
			if r.URL.Path == "/api/v1" {
				_, _ = w.Write([]byte(coreResources))
				return
			}
			writeStatus(w, http.StatusNotFound, "NotFound")
		case "kube-system":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"kube-system","uid":"test-cluster-id"}}`))
		case podsPath:
			servePods(w, r, podsStatus)
		default:
			writeStatus(w, http.StatusNotFound, "NotFound")
		}
	}
}

func servePods(w http.ResponseWriter, r *http.Request, status int) {
	query := r.URL.Query()
	switch {
	case status != http.StatusOK:
		writeStatus(w, status, "Forbidden")
	case query.Has("sendInitialEvents"):
		// Not supported: the reflector falls back to a plain list.
		writeStatus(w, http.StatusUnprocessableEntity, "Invalid")
	case query.Has("watch"):
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	default:
		_, _ = w.Write([]byte(podListJSON()))
	}
}

func writeStatus(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":%q,"code":%d}`, reason, code)
}

func serveKubeAPI(t *testing.T, handler http.HandlerFunc) []byte {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return fmt.Appendf(nil, `{"apiVersion":"v1","kind":"Config","current-context":"fake",
"clusters":[{"name":"fake","cluster":{"server":%q}}],
"contexts":[{"name":"fake","context":{"cluster":"fake","user":"fake"}}],
"users":[{"name":"fake","user":{"token":"fake"}}]}`, srv.URL)
}

func podListJSON() string {
	pods := make([]string, testPodCount)
	for i := range pods {
		pods[i] = fmt.Sprintf(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"pod-%d","namespace":"default","uid":"uid-%d","resourceVersion":"1"}}`, i, i)
	}
	return `{"apiVersion":"v1","kind":"PodList","metadata":{"resourceVersion":"1"},"items":[` + strings.Join(pods, ",") + `]}`
}

// runSnapshot runs one-shot mode into a temporary file and returns the number
// of written documents and Run's error.
func runSnapshot(t *testing.T, kubeConfig []byte, extraOpts ...OptionsSetter) (int, error) {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "snapshot.yaml")
	err := Run(newLibTestLogger(t), append([]OptionsSetter{
		WithKubeConfig(kubeConfig),
		WithOutputMode(config.OutputModeFile),
		WithOutputFileName(filename),
		WithExitAfterSync(5 * time.Second),
	}, extraOpts...)...)
	written, readErr := os.ReadFile(filename)
	require.NoError(t, readErr, "the output file must be kept")
	return strings.Count(string(written), "---\n"), err
}

func requireIncomplete(t *testing.T, err error, missing ...string) {
	t.Helper()
	var incomplete *IncompleteSyncError
	require.ErrorAs(t, err, &incomplete)
	assert.Equal(t, missing, incomplete.Missing)
}

func TestRunExitAfterSync(t *testing.T) {
	t.Run("writes everything and skips unavailable defaults", func(t *testing.T) {
		documents, err := runSnapshot(t, newSnapshotKubeAPI(t, http.StatusOK))
		require.NoError(t, err)
		assert.Equal(t, testPodCount, documents)
	})

	t.Run("requested resource", func(t *testing.T) {
		documents, err := runSnapshot(t, newSnapshotKubeAPI(t, http.StatusOK), WithOnlyK8sResources([]string{podArg}))
		require.NoError(t, err)
		assert.Equal(t, testPodCount, documents)
	})

	t.Run("requested resources the cluster does not have", func(t *testing.T) {
		documents, err := runSnapshot(t, newSnapshotKubeAPI(t, http.StatusOK),
			WithOnlyK8sResources([]string{podArg, "grafana", "doesnotexist"}))
		requireIncomplete(t, err, "doesnotexist", "grafanas.v1beta1.grafana.integreatly.org")
		assert.Equal(t, testPodCount, documents)
	})

	t.Run("no permission", func(t *testing.T) {
		start := time.Now()
		_, err := runSnapshot(t, newSnapshotKubeAPI(t, http.StatusForbidden), WithExitAfterSync(300*time.Millisecond))
		requireIncomplete(t, err, podsEntry)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 3*time.Second)
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := runSnapshot(t, newSnapshotKubeAPI(t, http.StatusForbidden), WithContext(ctx), WithExitAfterSync(time.Minute))
		requireIncomplete(t, err, podsEntry)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("signal", func(t *testing.T) {
		// Run registers its signal handler before discovery starts, so the first
		// pod request proves that the handler is in place.
		var once sync.Once
		kubeAPI := snapshotKubeAPIHandler(http.StatusForbidden)
		kubeConfig := serveKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if path.Base(r.URL.Path) == podsPath {
				once.Do(func() { assert.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM)) })
			}
			kubeAPI(w, r)
		})
		_, err := runSnapshot(t, kubeConfig, WithExitAfterSync(time.Minute))
		requireIncomplete(t, err, podsEntry)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestRunWithoutExitAfterSyncKeepsRunning(t *testing.T) {
	const stopAfter = 700 * time.Millisecond
	start := time.Now()
	err := Run(newLibTestLogger(t),
		WithKubeConfig(newSnapshotKubeAPI(t, http.StatusForbidden)),
		WithOutputMode(config.OutputModeFile),
		WithOutputFileName(filepath.Join(t.TempDir(), "snapshot.yaml")),
		WithOnlyK8sResources([]string{podArg, "doesnotexist"}),
		WithStopAfterDuration(stopAfter),
	)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), stopAfter)
}

// RBAC refuses a request for a type before the API server notices that the type
// does not exist. Availability comes from the discovery API, so a built-in type
// the cluster does not have is skipped even without permission to read it.
func TestRunExitAfterSyncSkipsUnavailableDefaultWithoutPermission(t *testing.T) {
	var customResourceRequests atomic.Int32
	kubeAPI := snapshotKubeAPIHandler(http.StatusOK)
	kubeConfig := serveKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch path.Base(r.URL.Path) {
		case "grafanas", "prometheuses":
			customResourceRequests.Add(1)
			writeStatus(w, http.StatusForbidden, "Forbidden")
		default:
			kubeAPI(w, r)
		}
	})

	documents, err := runSnapshot(t, kubeConfig)
	require.NoError(t, err)
	assert.Equal(t, testPodCount, documents)
	assert.Zero(t, customResourceRequests.Load(), "a type the cluster does not serve must not be requested")
}

// A second snapshot in the same file would keep objects that were deleted from
// the cluster since the first one.
func TestRunExitAfterSyncRefusesAFileWithContent(t *testing.T) {
	kubeConfig := newSnapshotKubeAPI(t, http.StatusOK)
	filename := filepath.Join(t.TempDir(), "snapshot.yaml")
	read := func() string {
		content, err := os.ReadFile(filename)
		require.NoError(t, err)
		return string(content)
	}

	run := func(opts ...OptionsSetter) error {
		return Run(newLibTestLogger(t), append([]OptionsSetter{
			WithKubeConfig(kubeConfig), WithOutputMode(config.OutputModeFile), WithOutputFileName(filename),
		}, opts...)...)
	}
	oneShot := WithExitAfterSync(5 * time.Second)

	require.NoError(t, run(oneShot))
	first := read()
	require.Equal(t, testPodCount, strings.Count(first, "---\n"))

	err := run(oneShot)
	require.Error(t, err)
	assert.Equal(t, file.ErrOutputFileNotEmptyCode, meshkiterrors.GetCode(err))
	assert.Equal(t, first, read(), "the refused run must not touch the file")

	require.NoError(t, run(WithStopAfterDuration(500*time.Millisecond)))
	assert.Equal(t, first+first, read(), "continuous mode still appends")
}

// The reader of the pipe never drains it, so the write blocks once the pipe is
// full. The deadline must end the run anyway.
func TestRunExitAfterSyncDeadlineEndsABlockedWrite(t *testing.T) {
	const timeout = 500 * time.Millisecond
	fifo := filepath.Join(t.TempDir(), "snapshot.yaml")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	reader, err := os.OpenFile(fifo, os.O_RDWR, 0)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()

	kubeAPI := snapshotKubeAPIHandler(http.StatusOK)
	kubeConfig := serveKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if path.Base(r.URL.Path) == podsPath && !query.Has("watch") && !query.Has("sendInitialEvents") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PodList","metadata":{"resourceVersion":"1"},"items":[
{"apiVersion":"v1","kind":"Pod","metadata":{"name":"big","namespace":"default","uid":"big","resourceVersion":"1","annotations":{"a":%q}}}]}`,
				strings.Repeat("x", 1<<20))
			return
		}
		kubeAPI(w, r)
	})

	start := time.Now()
	err = Run(newLibTestLogger(t),
		WithKubeConfig(kubeConfig),
		WithOutputMode(config.OutputModeFile),
		WithOutputFileName(fifo),
		WithExitAfterSync(timeout),
	)
	assert.Less(t, time.Since(start), timeout+3*time.Second)
	var incomplete *IncompleteSyncError
	require.ErrorAs(t, err, &incomplete)
	assert.Equal(t, []string{podsEntry}, incomplete.WriteFailed)
}

type stuckDiscoverer struct{ discovery.Discoverer }

func (stuckDiscoverer) Shutdown() {}

// Some writes, such as one to a hung network file system, cannot be interrupted.
func TestFinishSnapshotDoesNotWaitForStuckDiscovery(t *testing.T) {
	snapshot := pipeline.NewSnapshot(time.Millisecond, nil, nil, nil)
	stopCh := channels.NewChannelPool()[channels.Stop].(channels.StopChannel)
	start := time.Now()
	err := finishSnapshot(newLibTestLogger(t), Options{syncTimeout: time.Millisecond}, snapshot, &fileOutput{}, snapshotRun{
		watchDone: make(chan struct{}), stopCh: stopCh, discoverer: stuckDiscoverer{},
	})
	var incomplete *IncompleteSyncError
	require.ErrorAs(t, err, &incomplete)
	assert.Less(t, time.Since(start), 2*snapshotTeardownGrace+2*time.Second)
}

// The CRD watch can restart discovery halfway through a snapshot, so one-shot
// mode must not start it even when the cluster has a MeshSync custom resource.
func TestRunExitAfterSyncDoesNotWatchCRDs(t *testing.T) {
	var crdWatches atomic.Int32
	kubeAPI := snapshotKubeAPIHandler(http.StatusOK)
	kubeConfig := serveKubeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/meshsyncs/meshery-meshsync"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"apiVersion":"meshery.io/v1alpha1","kind":"MeshSync","metadata":{"name":"meshery-meshsync","namespace":"meshery"}}`))
			return
		case strings.HasSuffix(r.URL.Path, "/customresourcedefinitions"):
			crdWatches.Add(1)
		}
		kubeAPI(w, r)
	})

	documents, err := runSnapshot(t, kubeConfig)
	require.NoError(t, err)
	assert.Equal(t, testPodCount, documents)
	assert.Zero(t, crdWatches.Load())

	require.NoError(t, Run(newLibTestLogger(t),
		WithKubeConfig(kubeConfig),
		WithOutputMode(config.OutputModeFile),
		WithOutputFileName(filepath.Join(t.TempDir(), "snapshot.yaml")),
		WithStopAfterDuration(500*time.Millisecond),
	))
	assert.NotZero(t, crdWatches.Load(), "continuous mode still watches CRDs")
}

func TestRunRejectsInvalidExitAfterSyncOptions(t *testing.T) {
	fileMode := WithOutputMode(config.OutputModeFile)
	tests := map[string][]OptionsSetter{
		"broker mode":      {WithOutputMode(config.OutputModeBroker), WithExitAfterSync(time.Second)},
		"stop after":       {fileMode, WithExitAfterSync(time.Second), WithStopAfterDuration(time.Second)},
		"zero timeout":     {fileMode, WithExitAfterSync(0)},
		"negative timeout": {fileMode, WithExitAfterSync(-time.Second)},
	}
	for name, opts := range tests {
		t.Run(name, func(t *testing.T) {
			err := Run(newLibTestLogger(t), opts...)
			require.Error(t, err)
			assert.Equal(t, config.ErrInvalidExitAfterSyncCode, meshkiterrors.GetCode(err))
			assert.Contains(t, err.Error(), "Invalid one-shot snapshot options")
		})
	}
}

func TestIncompleteSyncError(t *testing.T) {
	err := snapshotError(nil, pipeline.SnapshotResult{
		Missing: []string{"secrets.v1."}, WriteFailed: []string{podsEntry}, Cause: context.DeadlineExceeded,
	})
	requireIncomplete(t, err, "secrets.v1.")
	var incomplete *IncompleteSyncError
	require.ErrorAs(t, err, &incomplete)
	assert.Equal(t, []string{podsEntry}, incomplete.WriteFailed)
	assert.Contains(t, err.Error(), "secrets.v1.")
	assert.Contains(t, err.Error(), podsEntry)
	var structured *meshkiterrors.Error
	require.ErrorAs(t, err, &structured)
	assert.Equal(t, pipeline.ErrIncompleteSnapshotCode, structured.Code)

	canceled := snapshotError(nil, pipeline.SnapshotResult{
		Err: context.Canceled, Missing: []string{podsEntry},
	})
	requireIncomplete(t, canceled, podsEntry)
	require.ErrorIs(t, canceled, context.Canceled)

	deadlineAndCanceled := snapshotError(nil, pipeline.SnapshotResult{
		Err: context.Canceled, Cause: context.DeadlineExceeded, Missing: []string{podsEntry},
	})
	requireIncomplete(t, deadlineAndCanceled, podsEntry)
	require.ErrorIs(t, deadlineAndCanceled, context.DeadlineExceeded)
	require.ErrorIs(t, deadlineAndCanceled, context.Canceled)

	unreachable := errors.New("unreachable")
	assert.Equal(t, unreachable, snapshotError(nil, pipeline.SnapshotResult{Err: unreachable}))
	assert.NoError(t, snapshotError(nil, pipeline.SnapshotResult{Complete: true}))
}
