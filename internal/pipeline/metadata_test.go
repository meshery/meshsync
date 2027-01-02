package pipeline

import (
	"bytes"
	"context"
	"encoding/base64"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metadatafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
)

func newTestMetadataFactory(objs ...runtime.Object) metadatainformer.SharedInformerFactory {
	scheme := metadatafake.NewTestScheme()
	_ = metav1.AddMetaToScheme(scheme)
	client := metadatafake.NewSimpleMetadataClient(scheme, objs...)
	return metadatainformer.NewFilteredSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
}

func newMixedDynamicTestFactory() dynamicinformer.DynamicSharedInformerFactory {
	pod := &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       testKindPod,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:             "web-0",
				testKeyNamespace:       testDefaultNamespace,
				testKeyUID:             "uid-pod-1",
				testKeyResourceVersion: "10",
			},
			testKeySpec: map[string]interface{}{"nodeName": "worker-1"},
		},
	}
	svc := &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       testKindService,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:             "api",
				testKeyNamespace:       testDefaultNamespace,
				testKeyUID:             "uid-svc-1",
				testKeyResourceVersion: "11",
			},
			testKeySpec: map[string]interface{}{
				"clusterIP": "10.96.0.10",
				"ports":     []interface{}{map[string]interface{}{"port": int64(8080)}},
			},
		},
	}
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Version: "v1", Resource: "pods"}:     "PodList",
			{Version: "v1", Resource: "services"}: "ServiceList",
		},
		pod,
		svc,
	)
	return dynamicinformer.NewFilteredDynamicSharedInformerFactory(dynClient, 0, metav1.NamespaceAll, nil)
}

func newMixedMetadataTestFactory() metadatainformer.SharedInformerFactory {
	cmPOM := &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: testKindConfigMap},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "app-config",
			Namespace:       testDefaultNamespace,
			UID:             types.UID("uid-cm-1"),
			ResourceVersion: "20",
			Labels:          map[string]string{"app": "web"},
			Annotations: map[string]string{
				model.LastAppliedConfigAnnotation: `{"apiVersion":"v1","kind":"ConfigMap","data":{"big":"payload"}}`,
				"team":                            "platform",
			},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
		},
	}
	secretPOM := &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: testKindSecret},
		ObjectMeta: metav1.ObjectMeta{
			Name:            "db-secret",
			Namespace:       testDefaultNamespace,
			UID:             types.UID("uid-sec-1"),
			ResourceVersion: "21",
			Annotations: map[string]string{
				model.LastAppliedConfigAnnotation: `{"apiVersion":"v1","kind":"Secret","data":{"password":"c2VjcmV0"}}`,
			},
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
		},
	}
	return newTestMetadataFactory(cmPOM, secretPOM)
}

func waitForEmittedMap(t *testing.T, mu *sync.Mutex, emitted map[string]model.KubernetesResource, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		count := len(emitted)
		mu.Unlock()
		if count == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("emitted %d resources (%v), want %d", len(emitted), emitted, want)
}

func TestPipeline_MixedFullAndShallowInformers(t *testing.T) {
	const clusterID = "cluster-mixed-1"

	dynFactory := newMixedDynamicTestFactory()
	metaFactory := newMixedMetadataTestFactory()

	var (
		mu      sync.Mutex
		emitted = make(map[string]model.KubernetesResource)
	)
	emit := func(res model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
		if res.Kubernetes == nil {
			return nil
		}
		mu.Lock()
		emitted[res.Kubernetes.Kind+"/"+res.Kubernetes.KubernetesResourceMeta.Name] = *res.Kubernetes
		mu.Unlock()
		return nil
	}

	plConfigs := map[string]internalconfig.PipelineConfigs{
		internalconfig.GlobalResourceKey: {
			{Name: testConfigMapsPipeline, PublishTo: internalconfig.DefaultPublishingSubject, Events: internalconfig.DefaultEvents, Depth: internalconfig.DiscoveryDepthShallow},
			{Name: "secrets.v1.", PublishTo: internalconfig.DefaultPublishingSubject, Events: internalconfig.DefaultEvents, Depth: internalconfig.DiscoveryDepthShallow},
		},
		internalconfig.LocalResourceKey: {
			{Name: testPodsPipelineName, PublishTo: internalconfig.DefaultPublishingSubject, Events: internalconfig.DefaultEvents},
			{Name: testServicesPipeline, PublishTo: internalconfig.DefaultPublishingSubject, Events: internalconfig.DefaultEvents},
		},
	}

	stopCh := make(chan struct{})
	t.Cleanup(func() {
		close(stopCh)
		dynFactory.Shutdown()
		metaFactory.Shutdown()
	})

	pl := New(nil, dynFactory, emit, plConfigs, stopCh, clusterID, internalconfig.OutputFiltrationContainer{}, WithMetadataInformer(metaFactory))
	result := pl.Run()
	if result == nil || result.Error != nil {
		t.Fatalf("pipeline Run failed: %+v", result)
	}

	waitForEmittedMap(t, &mu, emitted, 4)

	mu.Lock()
	defer mu.Unlock()
	assertMixedFullResources(t, emitted)
	assertMixedShallowResources(t, clusterID, emitted)
	assertCachedSecretTransformed(t, result.Data)
}

func assertMixedFullResources(t *testing.T, emitted map[string]model.KubernetesResource) {
	t.Helper()
	gotPod := emitted["Pod/web-0"]
	if gotPod.Spec == nil || gotPod.Spec.Attribute == "" {
		t.Errorf("expected full Pod spec, got %+v", gotPod.Spec)
	}
	gotSvc := emitted["Service/api"]
	if gotSvc.Spec == nil || gotSvc.ComponentMetadata == nil {
		t.Errorf("expected full Service spec and ComponentMetadata, got spec=%+v meta=%+v", gotSvc.Spec, gotSvc.ComponentMetadata)
	}
}

func assertShallowResource(t *testing.T, res model.KubernetesResource, wantID string) {
	t.Helper()
	if res.ID != wantID {
		t.Errorf("%s ID = %q, want %q", res.Kind, res.ID, wantID)
	}
	if res.Spec != nil || res.Status != nil || res.Data != "" {
		t.Errorf("shallow %s must omit Spec/Status/Data, got %+v", res.Kind, res)
	}
}

func assertMixedShallowResources(t *testing.T, clusterID string, emitted map[string]model.KubernetesResource) {
	t.Helper()
	gotCM := emitted["ConfigMap/app-config"]
	assertShallowResource(t, gotCM, base64.StdEncoding.EncodeToString([]byte(clusterID+".ConfigMap.v1.default.app-config")))
	if annotations := gotCM.KubernetesResourceMeta.Annotations; annotations == nil || len(*annotations) != 1 || (*annotations)[0].Key != "team" {
		t.Errorf("shallow ConfigMap annotations = %+v, want only team", annotations)
	}

	gotSecret := emitted["Secret/db-secret"]
	assertShallowResource(t, gotSecret, base64.StdEncoding.EncodeToString([]byte(clusterID+".Secret.v1.default.db-secret")))
	if annotations := gotSecret.KubernetesResourceMeta.Annotations; annotations != nil && len(*annotations) != 0 {
		t.Errorf("shallow Secret must drop last-applied-configuration, got %+v", *annotations)
	}
}

func assertCachedSecretTransformed(t *testing.T, resultData any) {
	t.Helper()
	stores, ok := resultData.(map[string]cache.Store)
	if !ok {
		t.Fatalf("expected map[string]cache.Store, got %T", resultData)
	}
	secretObjs := stores["secrets.v1."].List()
	if len(secretObjs) != 1 {
		t.Fatalf("expected 1 cached secret, got %d", len(secretObjs))
	}
	cachedSecret, ok := secretObjs[0].(*metav1.PartialObjectMetadata)
	if !ok {
		t.Fatalf("expected *metav1.PartialObjectMetadata in store, got %T", secretObjs[0])
	}
	if cachedSecret.Kind != testKindSecret || cachedSecret.APIVersion != "v1" {
		t.Errorf("cached secret GVK = %s/%s, want v1/Secret", cachedSecret.APIVersion, cachedSecret.Kind)
	}
	if cachedSecret.Annotations != nil || cachedSecret.ManagedFields != nil {
		t.Errorf("expected nil cached secret annotations/ManagedFields after SetTransform, got annotations=%v managedFields=%v",
			cachedSecret.Annotations, cachedSecret.ManagedFields)
	}
}

func TestRegisterInformer_MetadataUpdateDedupAndTombstoneDelete(t *testing.T) {
	type emittedEvent struct {
		ev  broker.EventType
		res model.KubernetesResource
	}
	var events []emittedEvent

	ri := &RegisterInformer{
		resolvedGVK: schema.GroupVersionKind{Group: testAppsGroup, Version: "v1", Kind: testKindReplicaSet},
		config: internalconfig.PipelineConfig{
			Name:      "replicasets.v1.apps",
			PublishTo: internalconfig.DefaultPublishingSubject,
			Events:    internalconfig.DefaultEvents,
			Depth:     internalconfig.DiscoveryDepthShallow,
		},
		clusterID: "cluster-1",
		emit: func(res model.DiscoveredResource, ev broker.EventType, _ internalconfig.PipelineConfig) error {
			if res.Kubernetes != nil {
				events = append(events, emittedEvent{ev: ev, res: *res.Kubernetes})
			}
			return nil
		},
	}

	handlers := ri.GetEventHandlers()
	rsV1 := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{Name: testReplicaSetName, Namespace: testDefaultNamespace, ResourceVersion: "1"},
	}
	rsV1Same := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{Name: testReplicaSetName, Namespace: testDefaultNamespace, ResourceVersion: "1"},
	}
	rsV2 := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{Name: testReplicaSetName, Namespace: testDefaultNamespace, ResourceVersion: "2"},
	}

	// Same resourceVersion must be suppressed; changed resourceVersion must emit Update.
	handlers.UpdateFunc(rsV1, rsV1Same)
	handlers.UpdateFunc(rsV1, rsV2)

	// Tombstone Delete must unwrap and emit Delete with restored GVK.
	handlers.DeleteFunc(cache.DeletedFinalStateUnknown{Key: "default/" + testReplicaSetName, Obj: rsV2})

	if len(events) != 2 {
		t.Fatalf("emitted %d events, want 2 (1 Update + 1 Delete)", len(events))
	}
	if events[0].ev != broker.Update || events[0].res.Kind != testKindReplicaSet || events[0].res.APIVersion != "apps/v1" {
		t.Errorf("first event = %+v, want Update apps/v1 ReplicaSet", events[0])
	}
	if events[1].ev != broker.Delete || events[1].res.ID != events[0].res.ID {
		t.Errorf("second event = %+v, want Delete with matching ID %q", events[1], events[0].res.ID)
	}
}

// newCapturingLogger returns a logger whose error output goes to the returned
// buffer, so a test can check which MeshKit error codes were logged.
func newCapturingLogger(t *testing.T) (logger.Handler, *syncBuffer) {
	t.Helper()
	log := newTestLogger(t)
	buf := &syncBuffer{}
	log.UpdateErrorLogOutput(buf)
	return log, buf
}

// syncBuffer is a bytes.Buffer that is safe for the concurrent writes of
// informer goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newFallbackProbeFactory returns a dynamic informer factory whose fake client
// can list both test resources, so a fallback informer would start cleanly and
// show up in WaitForCacheSync instead of panicking.
func newFallbackProbeFactory(t *testing.T) dynamicinformer.DynamicSharedInformerFactory {
	t.Helper()
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: testConfigMapsResource}: "ConfigMapList",
		widgetGVR: testWidgetListKind,
	})
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
	t.Cleanup(factory.Shutdown)
	return factory
}

// assertNoFullInformer fails the test if factory has any informer registered,
// which would mean a shallow kind fell back to full-object discovery and could
// cache whole objects, Secret values included.
func assertNoFullInformer(t *testing.T, factory dynamicinformer.DynamicSharedInformerFactory) {
	t.Helper()
	stopCh := make(chan struct{})
	defer close(stopCh)
	factory.Start(stopCh)
	if started := factory.WaitForCacheSync(stopCh); len(started) != 0 {
		t.Errorf("shallow kind fell back to full dynamic informers: %v", started)
	}
}

// startMetadataInformer starts factory's informer for gvr and waits for it to
// sync. client-go then refuses to change the informer's cache transform.
func startMetadataInformer(t *testing.T, factory metadatainformer.SharedInformerFactory, gvr schema.GroupVersionResource) {
	t.Helper()
	factory.ForResource(gvr).Informer()
	stopCh := make(chan struct{})
	// Registered after the caller's factory.Shutdown cleanup, so it runs first
	// and Shutdown does not wait on a running informer.
	t.Cleanup(func() { close(stopCh) })
	factory.Start(stopCh)
	for started, synced := range factory.WaitForCacheSync(stopCh) {
		if !synced {
			t.Fatalf("metadata informer for %v did not sync", started)
		}
	}
}

// TestRegisterInformer_ShallowRegistrationFailureSkipsKind verifies that a
// shallow kind that cannot be registered is logged and skipped instead of
// returning an error, because the runner stops at the first step error and
// would leave every other kind undiscovered. The skipped kind registers no
// store and is never watched in full.
func TestRegisterInformer_ShallowRegistrationFailureSkipsKind(t *testing.T) {
	cases := []struct {
		name        string
		resource    string
		withMeta    bool
		startedMeta bool
		wantCode    string
	}{
		{name: "nil metadata informer factory", resource: testConfigMapsPipeline, wantCode: ErrNilMetadataInformerFactoryCode},
		{name: "unresolvable shallow GVR", resource: testWidgetsResource + ".v1." + testPipelineGroup, withMeta: true, wantCode: ErrResolveResourceKindCode},
		{name: "cache transform rejected by started informer", resource: testConfigMapsPipeline, withMeta: true, startedMeta: true, wantCode: ErrSetMetadataTransformCode},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log, logged := newCapturingLogger(t)
			dynFactory := newFallbackProbeFactory(t)
			ri := &RegisterInformer{
				log:      log,
				informer: dynFactory,
				config: internalconfig.PipelineConfig{
					Name:   tc.resource,
					Events: internalconfig.DefaultEvents,
					Depth:  internalconfig.DiscoveryDepthShallow,
				},
			}
			if tc.withMeta {
				metaFactory := newTestMetadataFactory()
				t.Cleanup(metaFactory.Shutdown)
				if tc.startedMeta {
					startMetadataInformer(t, metaFactory, schema.GroupVersionResource{Version: "v1", Resource: testConfigMapsResource})
				}
				ri.metadataInformer = metaFactory
			}

			res := ri.Exec(&Request{})
			if res == nil || res.Error != nil {
				t.Fatalf("Exec result = %+v, want no error so other kinds still register", res)
			}
			stores, _ := res.Data.(map[string]cache.Store)
			if _, ok := stores[tc.resource]; ok {
				t.Errorf("skipped shallow kind %s registered a store", tc.resource)
			}
			if !strings.Contains(logged.String(), tc.wantCode) {
				t.Errorf("error log %q does not contain code %s", logged.String(), tc.wantCode)
			}
			assertNoFullInformer(t, dynFactory)
		})
	}
}

func runSnapshotPipelineTest(
	t *testing.T,
	clusterID string,
	cmName string,
	plConfigs map[string]internalconfig.PipelineConfigs,
	lookup ResourceLookup,
) (SnapshotResult, []model.KubernetesResource) {
	t.Helper()
	cmPOM := &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: testKindConfigMap},
		ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: testDefaultNamespace, UID: types.UID("uid-" + cmName)},
	}
	metaFactory := newTestMetadataFactory(cmPOM)
	dynFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), 0, metav1.NamespaceAll, nil)
	stopCh := make(chan struct{})
	t.Cleanup(func() {
		close(stopCh)
		dynFactory.Shutdown()
		metaFactory.Shutdown()
	})

	snap := NewSnapshot(5*time.Second, nil, lookup, nil)
	var (
		mu  sync.Mutex
		got []model.KubernetesResource
	)
	emit := func(res model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
		if res.Kubernetes != nil {
			mu.Lock()
			got = append(got, *res.Kubernetes)
			mu.Unlock()
		}
		return nil
	}

	admitted := snap.Admit(plConfigs, nil)
	log, _ := newCapturingLogger(t)
	pl := New(log, dynFactory, emit, admitted, stopCh, clusterID, internalconfig.OutputFiltrationContainer{}, WithSnapshot(snap), WithMetadataInformer(metaFactory))
	res := pl.Run()
	if res == nil || res.Error != nil {
		t.Fatalf("pipeline Run = %+v, want success", res)
	}
	snap.Finish()

	mu.Lock()
	defer mu.Unlock()
	return snap.Result(), got
}

// TestPipeline_UnregistrableShallowKindDoesNotStopOtherKinds verifies that a
// shallow kind that cannot be registered is skipped while the rest of the
// pipeline still runs, and that a one-shot snapshot reports it as missing
// rather than complete.
func TestPipeline_UnregistrableShallowKindDoesNotStopOtherKinds(t *testing.T) {
	const widgets = testWidgetsResource + ".v1." + testPipelineGroup
	lookup := func(_ context.Context, gv schema.GroupVersion) (map[string]string, error) {
		switch gv {
		case schema.GroupVersion{Version: "v1"}:
			return map[string]string{testConfigMapsResource: "ConfigMap"}, nil
		case schema.GroupVersion{Group: testPipelineGroup, Version: "v1"}:
			return map[string]string{testWidgetsResource: "Widget"}, nil
		}
		return nil, nil
	}
	plConfigs := map[string]internalconfig.PipelineConfigs{
		internalconfig.GlobalResourceKey: {
			{Name: widgets, PublishTo: internalconfig.DefaultPublishingSubject, Events: internalconfig.DefaultEvents, Depth: internalconfig.DiscoveryDepthShallow},
			{Name: testConfigMapsPipeline, PublishTo: internalconfig.DefaultPublishingSubject, Events: internalconfig.DefaultEvents, Depth: internalconfig.DiscoveryDepthShallow},
		},
	}

	outcome, got := runSnapshotPipelineTest(t, "cluster-skip", "kept-cm", plConfigs, lookup)
	if outcome.Complete || outcome.Loaded != 1 || !slices.Contains(outcome.Missing, widgets) {
		t.Fatalf("snapshot outcome = %+v, want Complete=false Loaded=1 and %s missing", outcome, widgets)
	}
	if len(got) != 1 || got[0].Kind != testKindConfigMap {
		t.Fatalf("emitted = %+v, want the one ConfigMap", got)
	}
}

func TestPipeline_OneShotSnapshotWithShallowInformer(t *testing.T) {
	lookup := func(_ context.Context, gv schema.GroupVersion) (map[string]string, error) {
		if gv.Group == "" && gv.Version == "v1" {
			return map[string]string{testConfigMapsResource: "ConfigMap"}, nil
		}
		return nil, nil
	}
	plConfigs := map[string]internalconfig.PipelineConfigs{
		internalconfig.GlobalResourceKey: {
			{Name: testConfigMapsPipeline, PublishTo: internalconfig.DefaultPublishingSubject, Events: internalconfig.DefaultEvents, Depth: internalconfig.DiscoveryDepthShallow},
		},
	}

	outcome, got := runSnapshotPipelineTest(t, "cluster-snap", "snap-cm", plConfigs, lookup)
	if !outcome.Complete || outcome.Loaded != 1 {
		t.Fatalf("snapshot outcome = %+v, want Complete=true Loaded=1", outcome)
	}
	if len(got) != 1 || got[0].Kind != testKindConfigMap || got[0].Spec != nil {
		t.Fatalf("emitted snapshot objects = %+v, want 1 shallow ConfigMap", got)
	}
}
