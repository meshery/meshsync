package meshsync

import (
	"context"
	"slices"
	"sync"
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
)

func newTestSnapshot(resources ...string) *pipeline.Snapshot {
	return pipeline.NewSnapshot(5*time.Second, nil, func(context.Context, schema.GroupVersion) (map[string]bool, error) {
		served := make(map[string]bool)
		for _, resource := range resources {
			served[resource] = true
		}
		return served, nil
	})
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

func TestOneShotRunReportsDiscoveryFailure(t *testing.T) {
	h, _, _ := newQueueWiringTestHandler(t, newQueueTestClient(), (&emitRecorder{}).emit)
	h.Config = nil
	h.Snapshot = newTestSnapshot()
	waitClosed(t, runInBackground(h), 3*time.Second, "one-shot Run did not return")
	require.Error(t, h.Snapshot.Result().Err)
}
