package meshsync

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newTestSnapshot(resources ...string) *pipeline.Snapshot {
	return pipeline.NewSnapshot(5*time.Second, nil, func(context.Context, schema.GroupVersion) (map[string]string, error) {
		served := make(map[string]string)
		for _, resource := range resources {
			served[resource] = "Kind"
		}
		return served, nil
	}, nil)
}

type emitRecorder struct {
	mu    sync.Mutex
	kinds []string
}

func (r *emitRecorder) emit(res model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
	time.Sleep(20 * time.Millisecond)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kinds = append(r.kinds, res.Kind)
	return nil
}

func (r *emitRecorder) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.kinds)
}

func runInBackground(h *Handler) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Run()
	}()
	return done
}

func TestRunReturnsByItselfOnlyInOneShotMode(t *testing.T) {
	recorder := &emitRecorder{}
	h, _, _ := newQueueWiringTestHandler(t, newQueueTestClient(newQueueTestResource("cm", "1")), recorder.emit)
	h.DisableQueue = true
	h.Snapshot = newTestSnapshot(queueTestResourceName)
	waitClosed(t, runInBackground(h), 3*time.Second, "one-shot Run did not return")
	assert.True(t, h.Snapshot.Result().Complete)
	assert.Equal(t, []string{queueTestKind}, recorder.recorded())

	recorder = &emitRecorder{}
	h, stopCh, _ := newQueueWiringTestHandler(t, newQueueTestClient(newQueueTestResource("cm", "1")), recorder.emit)
	h.DisableQueue = true
	done := runInBackground(h)
	require.Eventually(t, func() bool { return len(recorder.recorded()) == 1 }, 3*time.Second, 5*time.Millisecond)
	select {
	case <-done:
		t.Fatal("continuous Run returned without a stop signal")
	case <-time.After(200 * time.Millisecond):
	}
	close(stopCh)
	waitClosed(t, done, 3*time.Second, "Run did not return after stop")
}

func TestOneShotRunWaitsForTier3(t *testing.T) {
	const (
		infraName    = "test-infra"
		widgetGroup  = "example.com"
		widgetPlural = "widgets"
		widgetKind   = "Widget"
		widgetsEntry = widgetPlural + ".v1." + widgetGroup
	)
	widget := newQueueTestResource("w", "1")
	widget.SetGroupVersionKind(schema.GroupVersionKind{Group: widgetGroup, Version: "v1", Kind: widgetKind})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			queueTestGVR: queueTestListKind,
			{Group: widgetGroup, Version: "v1", Resource: widgetPlural}: "WidgetList",
		},
		newQueueTestResource("cm", "1"), widget,
	)

	recorder := &emitRecorder{}
	h, _, _ := newQueueWiringTestHandler(t, client, recorder.emit)
	h.informer = dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
	h.DisableQueue = true
	h.Snapshot = newTestSnapshot(queueTestResourceName, widgetPlural)
	h.watchList = &internalconfig.MeshsyncConfig{
		Discovery: &internalconfig.DiscoveryConfig{Mode: internalconfig.DiscoveryModeTiered},
	}
	h.tier3Signatures = []infra.InfraSignature{{
		Name: infraName, IndicatorCRDs: []string{queueTestPipelineName}, Tier3ResourceKey: infraName,
	}}
	configs, err := h.loadPipelineConfigs()
	require.NoError(t, err)
	configs[infraName] = internalconfig.PipelineConfigs{{Name: widgetsEntry, Events: []string{string(broker.Add)}}}
	require.NoError(t, h.Config.SetObject(internalconfig.ResourcesKey, configs))

	waitClosed(t, runInBackground(h), 3*time.Second, "one-shot Run did not return")
	assert.Equal(t, pipeline.SnapshotResult{Complete: true, Loaded: 2}, h.Snapshot.Result())
	assert.ElementsMatch(t, []string{queueTestKind, widgetKind}, recorder.recorded())
}

// A resync restarts discovery, which would leave a half-finished snapshot.
func TestOneShotRunIgnoresResync(t *testing.T) {
	newHandler := func() (*Handler, chan struct{}, *atomic.Int32) {
		h, stopCh, resyncCh := newQueueWiringTestHandler(t, newQueueTestClient(), (&emitRecorder{}).emit)
		resyncCh <- struct{}{}
		h.DebounceDuration = time.Millisecond
		h.InformerUpdater = func() error { return nil }
		runs := &atomic.Int32{}
		h.DiscoveryStarter = func(chan struct{}) {
			runs.Add(1)
			time.Sleep(200 * time.Millisecond)
		}
		return h, stopCh, runs
	}

	h, _, runs := newHandler()
	h.Snapshot = newTestSnapshot()
	waitClosed(t, runInBackground(h), 3*time.Second, "one-shot Run did not return")
	assert.EqualValues(t, 1, runs.Load())

	h, stopCh, runs := newHandler()
	done := runInBackground(h)
	require.Eventually(t, func() bool { return runs.Load() == 2 }, 3*time.Second, 5*time.Millisecond,
		"continuous mode still restarts on a resync")
	close(stopCh)
	waitClosed(t, done, 3*time.Second, "Run did not return after stop")
}

func TestOneShotRunReportsTier3ConfigFailure(t *testing.T) {
	h, _, _ := newQueueWiringTestHandler(t, newQueueTestClient(), (&emitRecorder{}).emit)
	h.Config = nil
	h.Snapshot = newTestSnapshot()
	h.runInfraDetectionAndTier3(&internalconfig.DiscoveryConfig{Mode: internalconfig.DiscoveryModeTiered}, nil)
	h.Snapshot.Finish()
	require.Error(t, h.Snapshot.Result().Err)
}

func TestOneShotRunReportsDiscoveryFailure(t *testing.T) {
	h, _, _ := newQueueWiringTestHandler(t, newQueueTestClient(), (&emitRecorder{}).emit)
	h.Config = nil
	h.Snapshot = newTestSnapshot()
	waitClosed(t, runInBackground(h), 3*time.Second, "one-shot Run did not return")
	require.Error(t, h.Snapshot.Result().Err)
}

func TestOneShotRunMarksCanceledDiscoveryIncomplete(t *testing.T) {
	t.Run("canceled before start", func(t *testing.T) {
		h, _, _ := newQueueWiringTestHandler(t, newQueueTestClient(newQueueTestResource("cm", "1")), (&emitRecorder{}).emit)
		h.DisableQueue = true
		h.Snapshot = newTestSnapshot(queueTestResourceName)

		pipelineCh := make(chan struct{})
		close(pipelineCh)
		h.runDiscovery(pipelineCh)

		res := h.Snapshot.Result()
		assert.False(t, res.Complete)
		assert.ErrorIs(t, res.Err, context.Canceled)
	})

	t.Run("canceled during sync after primary admit", func(t *testing.T) {
		client := newQueueTestClient(newQueueTestResource("cm", "1"))
		pipelineCh := make(chan struct{})
		var closeOnce sync.Once
		client.PrependReactor("list", queueTestResourceName, func(_ k8stesting.Action) (bool, runtime.Object, error) {
			closeOnce.Do(func() { close(pipelineCh) })
			return false, nil, nil
		})

		h, _, _ := newQueueWiringTestHandler(t, client, (&emitRecorder{}).emit)
		h.DisableQueue = true
		h.Snapshot = newTestSnapshot(queueTestResourceName)
		h.Snapshot.Begin(pipelineCh)
		defer h.ShutdownInformer()

		h.runDiscovery(pipelineCh)

		res := h.Snapshot.Result()
		assert.False(t, res.Complete)
		assert.ErrorIs(t, res.Err, context.Canceled)
	})
}
