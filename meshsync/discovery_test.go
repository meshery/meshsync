package meshsync

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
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
		map[schema.GroupVersionResource]string{podsGVR: "PodList"},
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

	existing := cache.NewStore(cache.MetaNamespaceKeyFunc)
	h.setStores(map[string]cache.Store{testPodsPipeline: existing})
	h.tier3Delegated = map[string]infra.DetectedInfra{
		infra.InfraIstio: {Name: infra.InfraIstio},
	}

	pipelineCh := make(chan struct{})
	close(pipelineCh)
	h.startDiscovery(pipelineCh)

	assertCanceledDiscoverySideEffectsUnchanged(t, h, existing, &tier3Started)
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
		map[schema.GroupVersionResource]string{podsGVR: "PodList"},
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
	var tier3Started atomic.Bool
	h.tier3Starter = func(string, map[string]config.PipelineConfigs, chan struct{}) {
		tier3Started.Store(true)
	}

	existing := cache.NewStore(cache.MetaNamespaceKeyFunc)
	h.setStores(map[string]cache.Store{testPodsPipeline: existing})
	h.tier3Delegated = map[string]infra.DetectedInfra{
		infra.InfraIstio: {Name: infra.InfraIstio},
	}

	h.startDiscovery(pipelineCh)

	if !queueCreated.Load() {
		t.Fatal("expected prepareRunEmit to create currentQueue before sync cancellation")
	}
	h.lifecycleMu.Lock()
	remainingQueue := h.currentQueue
	h.lifecycleMu.Unlock()
	if remainingQueue != nil {
		t.Fatal("expected currentQueue to be drained and cleared after canceled discovery")
	}
	assertCanceledDiscoverySideEffectsUnchanged(t, h, existing, &tier3Started)
}
