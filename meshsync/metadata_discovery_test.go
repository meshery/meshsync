package meshsync

import (
	"encoding/base64"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/metadata"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

const testOwnerLabel = "meshery"

// TestUpdateInformer_MetadataClientFailureIsNotFatal verifies that a resync
// treats a metadata client failure the way New does: the resync goes ahead
// with a dynamic informer factory for full-depth kinds, and shallow kinds are
// left without a metadata informer factory, so they are skipped and reported.
func TestUpdateInformer_MetadataClientFailureIsNotFatal(t *testing.T) {
	original := newMetadataClient
	t.Cleanup(func() { newMetadataClient = original })
	newMetadataClient = func(*rest.Config) (metadata.Interface, error) {
		return nil, ErrNilClient()
	}

	previous := metadatainformer.NewSharedInformerFactory(metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme()), 0)
	h := &Handler{
		Log:              newTestLogger(t),
		kubeClient:       &mesherykube.Client{RestConfig: rest.Config{Host: "https://localhost:6443"}},
		metadataInformer: previous,
	}
	if err := h.UpdateInformer(); err != nil {
		t.Fatalf("UpdateInformer() error = %v, want nil so full-depth kinds are still discovered", err)
	}
	if h.informer == nil {
		t.Error("UpdateInformer() created no dynamic informer factory")
	}
	if h.metadataInformer != nil {
		t.Error("UpdateInformer() kept a metadata informer factory although the metadata client could not be created")
	}
}

func TestInformerStoreSnapshot_IncludesShallowPartialObjectMetadata(t *testing.T) {
	const clusterID = "cluster-store-1"

	h := &Handler{
		clusterID: clusterID,
		outputFiltration: config.NewOutputFiltrationContainer(
			config.NewOutputNamespaceSet(testLogNamespace),
			nil,
		),
		stores: map[string]cache.Store{
			testPodsPipeline: newSnapshotTestPodStore(),
			"configmaps.v1.": newSnapshotTestShallowCMStore(),
		},
	}

	got := h.listStoreObjects()
	if len(got) != 2 {
		t.Fatalf("listStoreObjects returned %d objects (%+v), want 2", len(got), got)
	}

	byKind := make(map[string]model.KubernetesResource, len(got))
	for _, r := range got {
		byKind[r.Kind] = r
	}
	assertSnapshotStoreResults(t, clusterID, byKind)
}

func newSnapshotTestPodStore() cache.Store {
	podStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	_ = podStore.Add(&unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       testPodKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:      "web-0",
				k8sKeyNamespace: testLogNamespace,
				"uid":           "uid-pod-1",
			},
			k8sKeySpec: map[string]interface{}{"nodeName": "node-a"},
		},
	})
	return podStore
}

func newSnapshotTestShallowCMStore() cache.Store {
	cmStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	_ = cmStore.Add(&metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadata"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "app-cm",
			Namespace: testLogNamespace,
			UID:       types.UID("uid-cm-1"),
			Annotations: map[string]string{
				model.LastAppliedConfigAnnotation: `{"data":{"secret":"leak"}}`,
				"owner":                           testOwnerLabel,
			},
		},
	})
	_ = cmStore.Add(&metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: queueTestKind},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ignored-ns-cm",
			Namespace: "kube-system",
			UID:       types.UID("uid-cm-ignored"),
		},
	})
	return cmStore
}

func assertSnapshotStoreResults(t *testing.T, clusterID string, byKind map[string]model.KubernetesResource) {
	t.Helper()
	gotPod, ok := byKind[testPodKind]
	if !ok || gotPod.Spec == nil {
		t.Fatalf("expected full Pod in store snapshot, got %+v", byKind)
	}
	gotCM, ok := byKind[queueTestKind]
	if !ok {
		t.Fatalf("expected ConfigMap in store snapshot, got %+v", byKind)
	}
	wantCMID := base64.StdEncoding.EncodeToString([]byte(clusterID + ".ConfigMap.v1.default.app-cm"))
	if gotCM.ID != wantCMID {
		t.Errorf("shallow ConfigMap snapshot ID = %q, want %q", gotCM.ID, wantCMID)
	}
	if gotCM.APIVersion != "v1" || gotCM.Spec != nil || gotCM.Data != "" {
		t.Errorf("shallow ConfigMap snapshot must have v1 and no Spec/Data, got %+v", gotCM)
	}
	assertOnlyAnnotation(t, gotCM, "owner")
}

func assertOnlyAnnotation(t *testing.T, res model.KubernetesResource, key string) {
	t.Helper()
	annotations := res.KubernetesResourceMeta.Annotations
	if annotations == nil || len(*annotations) != 1 || (*annotations)[0].Key != key {
		t.Errorf("%s annotations = %+v, want only %s", res.Kind, annotations, key)
	}
}

func makeReloadTestFactories() (dynamicinformer.DynamicSharedInformerFactory, metadatainformer.SharedInformerFactory) {
	fullCM := &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       queueTestKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:        "big-cm",
				k8sKeyNamespace:   testLogNamespace,
				"uid":             "uid-big-cm",
				"resourceVersion": "1",
			},
			k8sKeyData: map[string]interface{}{"config.yaml": "large-payload"},
		},
	}
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: queueTestResourceName}: "ConfigMapList",
		},
		fullCM,
	)
	dynFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dynClient, 0, metav1.NamespaceAll, nil)

	metaScheme := metadatafake.NewTestScheme()
	_ = metav1.AddMetaToScheme(metaScheme)
	metaClient := metadatafake.NewSimpleMetadataClient(metaScheme, &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: queueTestKind},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "big-cm",
			Namespace:       testLogNamespace,
			UID:             types.UID("uid-big-cm"),
			ResourceVersion: "1",
		},
	})
	metaFactory := metadatainformer.NewFilteredSharedInformerFactory(metaClient, 0, metav1.NamespaceAll, nil)
	return dynFactory, metaFactory
}

type observedRecorder struct {
	mu    sync.Mutex
	items []model.KubernetesResource
}

func (r *observedRecorder) record(res model.DiscoveredResource, _ broker.EventType, _ config.PipelineConfig) error {
	if res.Kubernetes != nil {
		r.mu.Lock()
		r.items = append(r.items, *res.Kubernetes)
		r.mu.Unlock()
	}
	return nil
}

func (r *observedRecorder) waitFor(t *testing.T, want int) model.KubernetesResource {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		if len(r.items) >= want {
			item := r.items[want-1]
			r.mu.Unlock()
			return item
		}
		r.mu.Unlock()
		time.Sleep(15 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Fatalf("timed out waiting for %d emitted items; got %d", want, len(r.items))
	return model.KubernetesResource{}
}

func startReloadTestHandler(t *testing.T, clusterID, wl string) (*Handler, *observedRecorder) {
	t.Helper()
	startupCR := meshsyncCRObjectWithTierConfig(wl, "", `{"mode":"whitelist-blacklist"}`)
	h := newWatchListTestHandler(t, parseCR(t, startupCR))
	h.clusterID = clusterID
	h.DisableQueue = true
	h.DebounceDuration = 20 * time.Millisecond

	dynFactory, metaFactory := makeReloadTestFactories()
	h.informer = dynFactory
	h.metadataInformer = metaFactory
	h.InformerUpdater = func() error {
		h.lifecycleMu.Lock()
		oldDyn, oldMeta := h.informer, h.metadataInformer
		newDyn, newMeta := makeReloadTestFactories()
		h.informer = newDyn
		h.metadataInformer = newMeta
		h.lifecycleMu.Unlock()
		if oldDyn != nil {
			oldDyn.Shutdown()
		}
		if oldMeta != nil {
			oldMeta.Shutdown()
		}
		return nil
	}

	rec := &observedRecorder{}
	h.SetEmitFunc(rec.record)

	extraStop := make(chan struct{})
	h.SetStopChannel(extraStop)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		h.Run()
	}()
	t.Cleanup(func() {
		close(extraStop)
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Errorf("Handler.Run did not exit cleanly")
		}
	})
	return h, rec
}

func sendReloadCR(t *testing.T, h *Handler, wl, tierConfig string) {
	t.Helper()
	cr := meshsyncCRObjectWithTierConfig(wl, "", tierConfig)
	if err := h.handleMeshsyncCREvent(watch.Event{Type: watch.Modified, Object: cr}); err != nil {
		t.Fatalf("handleMeshsyncCREvent(%s): %v", tierConfig, err)
	}
}

// TestHandler_LiveHotReloadFullToShallowAndBack runs Handler.Run end-to-end
// with fake dynamic and metadata informers and switches configmaps.v1. from
// full -> shallow -> full in place without restarting the handler.
func TestHandler_LiveHotReloadFullToShallowAndBack(t *testing.T) {
	const (
		clusterID = "cluster-reload-1"
		wl        = `[{"Resource":"configmaps.v1.","Events":["ADDED","MODIFIED","DELETED"]}]`
	)

	h, rec := startReloadTestHandler(t, clusterID, wl)

	first := rec.waitFor(t, 1)
	if first.Data == "" || first.Kind != queueTestKind {
		t.Fatalf("startup full ConfigMap expected non-empty Data, got %+v", first)
	}

	sendReloadCR(t, h, wl, `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow"}}`)
	second := rec.waitFor(t, 2)
	if second.ID != first.ID || second.Data != "" || second.Spec != nil || second.Status != nil {
		t.Fatalf("shallow reload mismatch: got %+v, want same ID %q with empty Data/Spec/Status", second, first.ID)
	}

	sendReloadCR(t, h, wl, `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"full"}}`)
	third := rec.waitFor(t, 3)
	if third.ID != first.ID || third.Data == "" {
		t.Fatalf("full reload mismatch: got %+v, want same ID %q with restored Data", third, first.ID)
	}
}
