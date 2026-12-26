package meshsync

import (
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	k8sKeyMetadata  = "metadata"
	k8sKeyNamespace = "namespace"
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
	podsGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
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

// TestStartDiscoveryServesStoresWhileACacheCannotSync covers a watched resource
// the API server doesn't list. Informer-store requests must be answered from the
// other stores while discovery still waits for that cache.
func TestStartDiscoveryServesStoresWhileACacheCannotSync(t *testing.T) {
	const promPipeline = testPromPlural + "." + testPromVersion + "." + testPromGroup
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{
		Pipelines: map[string]config.PipelineConfigs{
			config.GlobalResourceKey: {
				{Name: testPodsPipeline, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents},
				{Name: promPipeline, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents},
			},
		},
	})
	h.SetEmitFunc(func(model.DiscoveredResource, broker.EventType, config.PipelineConfig) error { return nil })

	pod := &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       testPodKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:      "listed-pod",
				k8sKeyNamespace: testLogNamespace,
			},
		},
	}
	podsGVR, _ := schema.ParseResourceArg(testPodsPipeline)
	promGVR, _ := schema.ParseResourceArg(promPipeline)
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{*podsGVR: "PodList", *promGVR: "PrometheusList"},
		pod,
	)
	client.PrependReactor("list", promGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(promGVR.GroupResource(), "")
	})
	h.informer = GetDynamicInformer(h.Config, client, func(*metav1.ListOptions) {})

	pipelineCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.startDiscovery(pipelineCh)
	}()
	defer func() {
		close(pipelineCh)
		<-done
		h.ShutdownInformer()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for len(h.listStoreObjects()) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("informer-store objects = %d, want the listed Pod while the prometheuses cache can't sync", len(h.listStoreObjects()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("startDiscovery returned: the prometheuses cache was expected to hold it")
	default:
	}
}
