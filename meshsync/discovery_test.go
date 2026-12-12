package meshsync

import (
	"testing"

	"github.com/meshery/meshsync/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

func TestLoadPipelineConfigsNilConfigReturnsErrorWithoutPanic(t *testing.T) {
	h := &Handler{}

	if _, err := h.loadPipelineConfigs(); err == nil {
		t.Fatal("expected error when Config is nil, got nil")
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
