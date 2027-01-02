package meshsync

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/pkg/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestLoadPipelineConfigsNilConfigReturnsErrorWithoutPanic(t *testing.T) {
	h := &Handler{}

	_, err := h.loadPipelineConfigs()
	if got := meshkiterrors.GetCode(err); got != ErrGetObjectCode {
		t.Fatalf("expected error code %s when Config is nil, got %q (err=%v)", ErrGetObjectCode, got, err)
	}

	pipelineCh := make(chan struct{})
	defer close(pipelineCh)
	h.startDiscovery(pipelineCh)
}

func TestStartDiscoveryNilLogAndNilInformerDoesNotPanic(t *testing.T) {
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{})
	h.Log = nil
	h.informer = nil

	pipelineCh := make(chan struct{})
	defer close(pipelineCh)
	h.startDiscovery(pipelineCh)
}

func TestStartDiscoveryNilLogWithEmptyPipelinesDoesNotPanic(t *testing.T) {
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{})
	h.Log = nil
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), nil)
	h.informer = GetDynamicInformer(h.Config, client, func(*metav1.ListOptions) {})
	h.setStores(map[string]cache.Store{testPodsPipeline: cache.NewStore(cache.MetaNamespaceKeyFunc)})

	pipelineCh := make(chan struct{})
	defer close(pipelineCh)
	h.startDiscovery(pipelineCh)

	h.storesMu.RLock()
	defer h.storesMu.RUnlock()
	if len(h.stores) != 0 {
		t.Errorf("stores = %v, want none after empty discovery with nil Log", h.stores)
	}
}

const (
	k8sKeyMetadata   = "metadata"
	k8sKeyNamespace  = "namespace"
	testPodsResource = "pods"
	testPodListKind  = "PodList"
)

func TestStartDiscoveryNilLogWithNonEmptyPipelineAndPodEventDoesNotPanic(t *testing.T) {
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{
		Pipelines: map[string]config.PipelineConfigs{
			config.GlobalResourceKey: {
				{
					Name:      testPodsPipeline,
					PublishTo: config.DefaultPublishingSubject,
					Events:    []string{"ADDED", "MODIFIED", "DELETED"},
				},
			},
		},
	})
	h.Log = nil

	pod := &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       "Pod",
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:      "nil-log-pod",
				k8sKeyNamespace: testLogNamespace,
			},
		},
	}
	podsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: testPodsResource}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podsGVR: testPodListKind},
		pod,
	)
	h.informer = GetDynamicInformer(h.Config, client, func(*metav1.ListOptions) {})

	emitted := make(chan string, 1)
	h.SetEmitFunc(func(res model.DiscoveredResource, _ broker.EventType, _ config.PipelineConfig) error {
		emitted <- res.Name
		return nil
	})

	pipelineCh := make(chan struct{})
	defer func() {
		close(pipelineCh)
		h.ShutdownInformer()
	}()
	h.startDiscovery(pipelineCh)

	select {
	case name := <-emitted:
		if name != "nil-log-pod" {
			t.Fatalf("emitted pod name = %q, want %q", name, "nil-log-pod")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Pod ADD event with nil Log")
	}
}

func assertCanceledDiscoverySideEffectsUnchanged(
	t *testing.T,
	h *Handler,
	existing cache.Store,
	tier3Started *atomic.Bool,
	br *mockTier3Broker,
) {
	t.Helper()
	h.storesMu.RLock()
	gotStore := h.stores[testPodsPipeline]
	h.storesMu.RUnlock()
	if gotStore != existing {
		t.Fatalf("existing store was replaced on canceled pipeline: got %v, want %v", gotStore, existing)
	}
	if tier3Started.Load() {
		t.Fatal("tier3Starter must not run for a canceled discovery pipeline")
	}
	if br != nil && br.attemptCount() != 0 {
		t.Fatalf("broker publish attempts = %d, want 0 on canceled discovery pipeline", br.attemptCount())
	}
	h.tier3Mu.Lock()
	managersCount := len(h.tier3Managers)
	delegatedCount := len(h.tier3Delegated)
	h.tier3Mu.Unlock()
	if managersCount != 0 {
		t.Fatalf("tier3Managers len = %d, want 0", managersCount)
	}
	if delegatedCount != 1 {
		t.Fatalf("tier3Delegated len = %d, want 1 (unchanged)", delegatedCount)
	}
}

func TestStartDiscovery_ClosedPipelineChPreservesStoresAndSkipsTier3(t *testing.T) {
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{
		Pipelines: map[string]config.PipelineConfigs{
			config.GlobalResourceKey: {
				{
					Name:      testPodsPipeline,
					PublishTo: config.DefaultPublishingSubject,
					Events:    config.DefaultEvents,
				},
			},
		},
		Discovery: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered},
	})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), nil)
	h.informer = GetDynamicInformer(h.Config, client, func(*metav1.ListOptions) {})
	var tier3Started atomic.Bool
	h.tier3Starter = func(string, map[string]config.PipelineConfigs, chan struct{}) {
		tier3Started.Store(true)
	}

	br := &mockTier3Broker{}
	h.Broker = br
	existing := cache.NewStore(cache.MetaNamespaceKeyFunc)
	h.setStores(map[string]cache.Store{testPodsPipeline: existing})
	h.tier3Delegated = map[string]infra.DetectedInfra{
		infra.InfraIstio: {Name: infra.InfraIstio},
	}

	pipelineCh := make(chan struct{})
	close(pipelineCh)
	h.startDiscovery(pipelineCh)

	assertCanceledDiscoverySideEffectsUnchanged(t, h, existing, &tier3Started, br)
}

func TestStartDiscovery_CanceledDuringSyncPreservesStores(t *testing.T) {
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{
		Pipelines: map[string]config.PipelineConfigs{
			config.GlobalResourceKey: {
				{
					Name:      testPodsPipeline,
					PublishTo: config.DefaultPublishingSubject,
					Events:    config.DefaultEvents,
				},
			},
		},
		Discovery: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered},
	})
	podsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: testPodsResource}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podsGVR: testPodListKind},
	)

	h.SetEmitFunc(func(model.DiscoveredResource, broker.EventType, config.PipelineConfig) error {
		return nil
	})
	pipelineCh := make(chan struct{})
	var closeOnce sync.Once
	var queueCreated atomic.Bool
	client.PrependReactor("list", testPodsResource, func(_ k8stesting.Action) (bool, runtime.Object, error) {
		closeOnce.Do(func() {
			h.lifecycleMu.Lock()
			queueCreated.Store(h.currentQueue != nil)
			h.lifecycleMu.Unlock()
			close(pipelineCh)
		})
		return false, nil, nil
	})
	h.informer = GetDynamicInformer(h.Config, client, func(*metav1.ListOptions) {})
	defer func() {
		h.ShutdownInformer()
		h.drainCurrentQueue()
	}()
	var tier3Started atomic.Bool
	h.tier3Starter = func(string, map[string]config.PipelineConfigs, chan struct{}) {
		tier3Started.Store(true)
	}

	br := &mockTier3Broker{}
	h.Broker = br
	existing := cache.NewStore(cache.MetaNamespaceKeyFunc)
	h.setStores(map[string]cache.Store{testPodsPipeline: existing})
	h.tier3Delegated = map[string]infra.DetectedInfra{
		infra.InfraIstio: {Name: infra.InfraIstio},
	}

	h.startDiscovery(pipelineCh)

	if !queueCreated.Load() {
		t.Fatal("expected prepareRunEmit to create currentQueue before sync cancellation")
	}
	// Queue must remain open until the lifecycle caller shuts down the informer
	// so in-flight callbacks (e.g. DELETE) do not lose events.
	h.lifecycleMu.Lock()
	remainingQueue := h.currentQueue
	h.lifecycleMu.Unlock()
	if remainingQueue == nil {
		t.Fatal("expected currentQueue to remain open until informer shutdown")
	}
	assertCanceledDiscoverySideEffectsUnchanged(t, h, existing, &tier3Started, br)

	h.ShutdownInformer()
	h.drainCurrentQueue()
	h.lifecycleMu.Lock()
	drainedQueue := h.currentQueue
	h.lifecycleMu.Unlock()
	if drainedQueue != nil {
		t.Fatal("expected currentQueue to be nil after informer shutdown and drain")
	}
}

func TestApplyDiscoveryResult_CancelUnderLifecycleMuSkipsStoresAndTier3(t *testing.T) {
	t.Run("non-empty stores", func(t *testing.T) {
		h := newWatchListTestHandler(t, &config.MeshsyncConfig{
			Pipelines: map[string]config.PipelineConfigs{
				config.GlobalResourceKey: {
					{
						Name:      testPodsPipeline,
						PublishTo: config.DefaultPublishingSubject,
						Events:    config.DefaultEvents,
					},
				},
			},
			Discovery: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered},
		})
		var tier3Started atomic.Bool
		h.tier3Starter = func(string, map[string]config.PipelineConfigs, chan struct{}) {
			tier3Started.Store(true)
		}
		br := &mockTier3Broker{}
		h.Broker = br
		existing := cache.NewStore(cache.MetaNamespaceKeyFunc)
		replacement := cache.NewStore(cache.MetaNamespaceKeyFunc)
		h.setStores(map[string]cache.Store{testPodsPipeline: existing})
		h.tier3Delegated = map[string]infra.DetectedInfra{
			infra.InfraIstio: {Name: infra.InfraIstio},
		}

		pipelineCh := make(chan struct{})
		h.lifecycleMu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.applyDiscoveryResult(pipelineCh, &pipeline.Result{
				Data: map[string]cache.Store{testPodsPipeline: replacement},
			})
		}()

		select {
		case <-done:
			h.lifecycleMu.Unlock()
			t.Fatal("applyDiscoveryResult must wait for lifecycleMu before checking cancellation and applying stores")
		case <-time.After(50 * time.Millisecond):
		}

		// Close pipelineCh while still holding lifecycleMu, mirroring restartDiscovery.
		close(pipelineCh)
		h.lifecycleMu.Unlock()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for applyDiscoveryResult to return")
		}

		assertCanceledDiscoverySideEffectsUnchanged(t, h, existing, &tier3Started, br)
	})

	t.Run("empty result", func(t *testing.T) {
		h := newWatchListTestHandler(t, &config.MeshsyncConfig{})
		var tier3Started atomic.Bool
		h.tier3Starter = func(string, map[string]config.PipelineConfigs, chan struct{}) {
			tier3Started.Store(true)
		}
		br := &mockTier3Broker{}
		h.Broker = br
		existing := cache.NewStore(cache.MetaNamespaceKeyFunc)
		h.setStores(map[string]cache.Store{testPodsPipeline: existing})
		h.tier3Delegated = map[string]infra.DetectedInfra{
			infra.InfraIstio: {Name: infra.InfraIstio},
		}

		pipelineCh := make(chan struct{})
		close(pipelineCh)
		h.applyDiscoveryResult(pipelineCh, &pipeline.Result{Data: nil})

		assertCanceledDiscoverySideEffectsUnchanged(t, h, existing, &tier3Started, br)
	})
}

func TestEmitFuncWriterNilGuards(t *testing.T) {
	var nilWriter *emitFuncWriter
	if got := meshkiterrors.GetCode(nilWriter.Write(model.KubernetesResource{}, broker.Add, config.PipelineConfig{})); got != ErrNilEmitFuncCode {
		t.Fatalf("nil receiver error code = %q, want %q", got, ErrNilEmitFuncCode)
	}

	emptyWriter := &emitFuncWriter{}
	if got := meshkiterrors.GetCode(emptyWriter.Write(model.KubernetesResource{}, broker.Add, config.PipelineConfig{})); got != ErrNilEmitFuncCode {
		t.Fatalf("nil emit error code = %q, want %q", got, ErrNilEmitFuncCode)
	}
}

func TestHandlerClusterIDAndSetEmitFuncNilSafe(t *testing.T) {
	var nilHandler *Handler
	if got := nilHandler.ClusterID(); got != "" {
		t.Fatalf("nil Handler.ClusterID() = %q, want empty", got)
	}
	nilHandler.SetEmitFunc(func(model.DiscoveredResource, broker.EventType, config.PipelineConfig) error {
		return nil
	})
}

func TestRunDrainsAndClearsCurrentQueueOnShutdown(t *testing.T) {
	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()

	var (
		mu      sync.Mutex
		emitted []string
	)
	started := make(chan struct{})
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce sync.Once

	h := &Handler{
		channelPool: map[string]channels.GenericChannel{
			channels.Stop:   stopCh,
			channels.ReSync: resyncCh,
		},
	}

	h.SetEmitFunc(func(res model.DiscoveredResource, _ broker.EventType, _ config.PipelineConfig) error {
		firstOnce.Do(func() {
			close(firstEntered)
			<-releaseFirst
		})
		mu.Lock()
		emitted = append(emitted, res.ID)
		mu.Unlock()
		return nil
	})
	h.DiscoveryStarter = func(ch chan struct{}) {
		emit := h.prepareRunEmit()
		_ = emit(model.NewKubernetesDiscoveredResource(model.KubernetesResource{
			ID:        "id-1",
			Kind:      "Pod",
			ClusterID: "cluster-1",
		}, "cluster-1"), broker.Add, config.PipelineConfig{PublishTo: "meshery.meshsync.core"})
		_ = emit(model.NewKubernetesDiscoveredResource(model.KubernetesResource{
			ID:        "id-2",
			Kind:      "Service",
			ClusterID: "cluster-1",
		}, "cluster-1"), broker.Add, config.PipelineConfig{PublishTo: "meshery.meshsync.core"})
		close(started)
		<-ch
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		h.Run()
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(releaseFirst)
		stopCh.Stop()
		t.Fatal("timed out waiting for DiscoveryStarter")
	}
	select {
	case <-firstEntered:
	case <-time.After(3 * time.Second):
		close(releaseFirst)
		stopCh.Stop()
		t.Fatal("timed out waiting for QueuingWriter worker to start")
	}

	// Trigger shutdown while pod-1 is still blocked in the worker so Run() must
	// drain pod-1 and pod-2 before returning.
	stopCh.Stop()
	close(releaseFirst)

	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Handler.Run did not drain queue and exit in time")
	}

	h.lifecycleMu.Lock()
	q := h.currentQueue
	e := h.currentEmit
	h.lifecycleMu.Unlock()
	if q != nil || e != nil {
		t.Fatalf("expected currentQueue and currentEmit to be nil after Run exit, got queue=%v emit=%v", q, e)
	}

	mu.Lock()
	gotCount := len(emitted)
	mu.Unlock()
	if gotCount != 2 {
		t.Fatalf("emitted count = %d, want 2 (%v)", gotCount, emitted)
	}
}
