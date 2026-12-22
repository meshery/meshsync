package meshsync

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

type reconciliationCycleWrite struct {
	object model.KubernetesResource
	event  broker.EventType
	config internalconfig.PipelineConfig
}

type reconciliationCycleWriter struct {
	writes  []reconciliationCycleWrite
	failAt  map[int]error
	onWrite func(int)
}

func (writer *reconciliationCycleWriter) Write(
	object model.KubernetesResource,
	event broker.EventType,
	pipelineConfig internalconfig.PipelineConfig,
) error {
	writer.writes = append(writer.writes, reconciliationCycleWrite{
		object: object,
		event:  event,
		config: clonePipelineConfig(pipelineConfig),
	})
	writeNumber := len(writer.writes)
	if writer.onWrite != nil {
		writer.onWrite(writeNumber)
	}
	return writer.failAt[writeNumber]
}

func newReconciliationCycleObject(
	gvr schema.GroupVersionResource,
	name, namespace, uid, resourceVersion string,
) *unstructured.Unstructured {
	object := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": schema.GroupVersion{Group: gvr.Group, Version: gvr.Version}.String(),
		"kind":       "Widget",
		"metadata":   map[string]interface{}{},
	}}
	object.SetGroupVersionKind(schema.GroupVersionKind{
		Group: gvr.Group, Version: gvr.Version, Kind: "Widget",
	})
	object.SetName(name)
	object.SetNamespace(namespace)
	object.SetUID(types.UID(uid))
	object.SetResourceVersion(resourceVersion)
	return object
}

func newReconciliationCycleList(objects ...*unstructured.Unstructured) *unstructured.UnstructuredList {
	list := &unstructured.UnstructuredList{}
	for _, object := range objects {
		list.Items = append(list.Items, *object.DeepCopy())
	}
	return list
}

func newReconciliationCycleClient(
	listKinds map[schema.GroupVersionResource]string,
	objects ...runtime.Object,
) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		listKinds,
		objects...,
	)
}

func newReconciliationCycleHandler(
	t *testing.T,
	client dynamic.Interface,
	writer *reconciliationCycleWriter,
	targets []reconcileTarget,
) *Handler {
	t.Helper()
	log, err := logger.New("meshsync-reconciliation-cycle-test", logger.Options{})
	if err != nil {
		t.Fatalf("creating test logger: %v", err)
	}
	return &Handler{
		Log:              log,
		kubeClient:       &mesherykube.Client{DynamicKubeClient: client},
		outputWriter:     writer,
		clusterID:        "test-cluster",
		reconcileTargets: targets,
	}
}

func reconciliationTargetFor(
	gvr schema.GroupVersionResource,
	store cache.Store,
	configs ...internalconfig.PipelineConfig,
) reconcileTarget {
	target := reconcileTarget{GVR: gvr, Store: store}
	for _, pipelineConfig := range configs {
		target.Configs = append(target.Configs, reconcileTargetConfig{
			Name: pipelineConfig.Name, Config: clonePipelineConfig(pipelineConfig),
		})
	}
	return target
}

func reconciliationStoreContents(store cache.Store) map[string]*unstructured.Unstructured {
	contents := make(map[string]*unstructured.Unstructured)
	for _, item := range store.List() {
		object := item.(*unstructured.Unstructured)
		key, _ := cache.MetaNamespaceKeyFunc(object)
		contents[key] = object.DeepCopy()
	}
	return contents
}

func TestReconciliationCyclePublishesDiffThroughOrderedConfigurations(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	resourceName := "widgets.v1.reconcile.test"
	addConfig := internalconfig.PipelineConfig{
		Name: resourceName, PublishTo: "add-destination", Events: []string{string(broker.Add)},
	}
	updateConfig := internalconfig.PipelineConfig{
		Name: resourceName, PublishTo: "update-destination", Events: []string{string(broker.Update)},
	}
	deleteConfig := internalconfig.PipelineConfig{
		Name: resourceName, PublishTo: "delete-destination", Events: []string{string(broker.Delete)},
	}
	store := newReconcileTestStore(
		t,
		newReconciliationCycleObject(gvr, "updated", "ns", "update-uid", "rv-old"),
		newReconciliationCycleObject(gvr, "deleted", "ns", "delete-uid", "rv-delete"),
	)
	listedAdd := newReconciliationCycleObject(gvr, "added", "ns", "add-uid", "rv-add")
	listedUpdate := newReconciliationCycleObject(gvr, "updated", "ns", "update-uid", "rv-new")
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
		listedAdd,
		listedUpdate,
	)
	listCalls := 0
	client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		listCalls++
		return false, nil, nil
	})

	targets, err := buildReconcileTargets(
		map[string]internalconfig.PipelineConfigs{
			internalconfig.GlobalResourceKey: {addConfig, updateConfig},
			internalconfig.LocalResourceKey:  {deleteConfig, addConfig},
		},
		map[string]cache.Store{resourceName: store},
	)
	if err != nil {
		t.Fatalf("buildReconcileTargets returned error: %v", err)
	}
	if len(targets) != 1 || len(targets[0].Configs) != 4 {
		t.Fatalf("reconciliation targets = %#v; want one target with four configuration entries", targets)
	}

	writer := &reconciliationCycleWriter{}
	handler := newReconciliationCycleHandler(t, client, writer, targets)
	handler.runReconciliationCycle(context.Background())

	if listCalls != 1 {
		t.Fatalf("LIST calls = %d, want one for the shared GVR", listCalls)
	}
	wantEvents := []broker.EventType{broker.Add, broker.Add, broker.Update, broker.Delete}
	wantNames := []string{"added", "added", "updated", "deleted"}
	wantDestinations := []string{
		"add-destination", "add-destination", "update-destination", "delete-destination",
	}
	if len(writer.writes) != len(wantEvents) {
		t.Fatalf("publication count = %d, want %d: %#v", len(writer.writes), len(wantEvents), writer.writes)
	}
	for i, wantEvent := range wantEvents {
		write := writer.writes[i]
		if write.event != wantEvent {
			t.Errorf("publication %d event = %q, want %q", i, write.event, wantEvent)
		}
		if write.object.KubernetesResourceMeta == nil ||
			write.object.KubernetesResourceMeta.Name != wantNames[i] {
			t.Errorf("publication %d object metadata = %#v, want name %q",
				i, write.object.KubernetesResourceMeta, wantNames[i])
		}
		if write.config.PublishTo != wantDestinations[i] {
			t.Errorf("publication %d destination = %q, want %q",
				i, write.config.PublishTo, wantDestinations[i])
		}
	}
}

func TestReconciliationCycleWaitsForEveryListPage(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
	)
	writer := &reconciliationCycleWriter{}
	page := 0
	client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		switch page {
		case 0:
			page++
			first := newReconciliationCycleObject(gvr, "first-page", "ns", "first", "rv-first")
			list := newReconciliationCycleList(first)
			list.SetContinue("next")
			return true, list, nil
		case 1:
			if len(writer.writes) != 0 {
				t.Fatal("published objects before the final LIST page completed")
			}
			second := newReconciliationCycleObject(gvr, "second-page", "ns", "second", "rv-second")
			return true, newReconciliationCycleList(second), nil
		default:
			t.Fatal("unexpected additional LIST request")
			return true, nil, nil
		}
	})
	handler := newReconciliationCycleHandler(
		t,
		client,
		writer,
		[]reconcileTarget{reconciliationTargetFor(
			gvr,
			newReconcileTestStore(t),
			internalconfig.PipelineConfig{
				Name: "widgets.v1.reconcile.test", Events: []string{string(broker.Add)},
			},
		)},
	)

	handler.runReconciliationCycle(context.Background())
	if len(writer.writes) != 2 {
		t.Fatalf("publications from complete paginated LIST = %d, want 2", len(writer.writes))
	}
	if writer.writes[0].object.KubernetesResourceMeta.Name != "first-page" ||
		writer.writes[1].object.KubernetesResourceMeta.Name != "second-page" {
		t.Fatalf("paginated LIST publication order = %#v", writer.writes)
	}
}

func TestReconciliationCycleFailedOrIncompleteListPublishesNothing(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	resourceName := "widgets.v1.reconcile.test"
	config := internalconfig.PipelineConfig{
		Name: resourceName,
		Events: []string{
			string(broker.Add), string(broker.Update), string(broker.Delete),
		},
	}
	tests := []struct {
		name    string
		reactor func(*dynamicfake.FakeDynamicClient)
	}{
		{
			name: "first page failure",
			reactor: func(client *dynamicfake.FakeDynamicClient) {
				client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("first page failed")
				})
			},
		},
		{
			name: "later page failure discards partial page",
			reactor: func(client *dynamicfake.FakeDynamicClient) {
				page := 0
				client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
					if page == 0 {
						page++
						partial := newReconciliationCycleObject(gvr, "partial-add", "ns", "partial", "rv")
						list := newReconciliationCycleList(partial)
						list.SetContinue("next-page")
						return true, list, nil
					}
					return true, nil, errors.New("later page failed")
				})
			},
		},
		{
			name: "repeated continuation token is incomplete",
			reactor: func(client *dynamicfake.FakeDynamicClient) {
				client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
					page := newReconciliationCycleList()
					page.SetContinue("same-token")
					return true, page, nil
				})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := newReconcileTestStore(
				t, newReconciliationCycleObject(gvr, "would-delete", "ns", "old", "rv-old"),
			)
			client := newReconciliationCycleClient(
				map[schema.GroupVersionResource]string{gvr: "WidgetList"},
			)
			test.reactor(client)
			writer := &reconciliationCycleWriter{}
			handler := newReconciliationCycleHandler(
				t,
				client,
				writer,
				[]reconcileTarget{reconciliationTargetFor(gvr, store, config)},
			)

			handler.runReconciliationCycle(context.Background())
			if len(writer.writes) != 0 {
				t.Fatalf("published %d objects from a failed/incomplete LIST: %#v", len(writer.writes), writer.writes)
			}
		})
	}
}

func TestReconciliationCycleContinuesAfterTargetFailure(t *testing.T) {
	failedGVR := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "failed"}
	healthyGVR := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "healthy"}
	failedName := "failed.v1.reconcile.test"
	healthyName := "healthy.v1.reconcile.test"
	healthyObject := newReconciliationCycleObject(healthyGVR, "healthy-add", "ns", "healthy", "rv")
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{
			failedGVR:  "FailedList",
			healthyGVR: "HealthyList",
		},
		healthyObject,
	)
	client.PrependReactor("list", "failed", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("target LIST failed")
	})
	client.PrependReactor("list", "healthy", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, newReconciliationCycleList(healthyObject), nil
	})
	writer := &reconciliationCycleWriter{}
	handler := newReconciliationCycleHandler(t, client, writer, []reconcileTarget{
		reconciliationTargetFor(failedGVR, newReconcileTestStore(t),
			internalconfig.PipelineConfig{Name: failedName, Events: []string{string(broker.Add)}}),
		reconciliationTargetFor(healthyGVR, newReconcileTestStore(t),
			internalconfig.PipelineConfig{Name: healthyName, Events: []string{string(broker.Add)}}),
	})

	handler.runReconciliationCycle(context.Background())
	if len(writer.writes) != 1 || writer.writes[0].object.KubernetesResourceMeta.Name != "healthy-add" {
		t.Fatalf("publications after target failure = %#v, want the healthy target only", writer.writes)
	}
}

func TestReconciliationCycleSkipsCandidateMadeStaleDuringList(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	oldObject := newReconciliationCycleObject(gvr, "updated", "ns", "uid", "rv-snapshot")
	store := newReconcileTestStore(t, oldObject)
	listedObject := newReconciliationCycleObject(gvr, "updated", "ns", "uid", "rv-list")
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
		listedObject,
	)
	client.PrependReactor("list", "widgets", func(clienttesting.Action) (bool, runtime.Object, error) {
		changedSinceSnapshot := newReconciliationCycleObject(gvr, "updated", "ns", "uid", "rv-watch")
		if err := store.Update(changedSinceSnapshot); err != nil {
			t.Fatalf("simulating informer update during LIST: %v", err)
		}
		return false, nil, nil
	})
	writer := &reconciliationCycleWriter{}
	handler := newReconciliationCycleHandler(
		t,
		client,
		writer,
		[]reconcileTarget{reconciliationTargetFor(
			gvr,
			store,
			internalconfig.PipelineConfig{Name: "widgets.v1.reconcile.test", Events: []string{string(broker.Update)}},
		)},
	)

	handler.runReconciliationCycle(context.Background())
	if len(writer.writes) != 0 {
		t.Fatalf("published stale candidate: %#v", writer.writes)
	}
}

func TestReconciliationCycleRevalidatesBeforeEachConfigurationPublication(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	store := newReconcileTestStore(
		t, newReconciliationCycleObject(gvr, "updated", "ns", "uid", "rv-snapshot"),
	)
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
		newReconciliationCycleObject(gvr, "updated", "ns", "uid", "rv-list"),
	)
	writer := &reconciliationCycleWriter{}
	writer.onWrite = func(writeNumber int) {
		if writeNumber == 1 {
			changedAfterFirstPublication := newReconciliationCycleObject(
				gvr, "updated", "ns", "uid", "rv-watch",
			)
			if err := store.Update(changedAfterFirstPublication); err != nil {
				t.Fatalf("simulating informer update between configuration publications: %v", err)
			}
		}
	}
	handler := newReconciliationCycleHandler(
		t,
		client,
		writer,
		[]reconcileTarget{reconciliationTargetFor(
			gvr,
			store,
			internalconfig.PipelineConfig{
				Name: "widgets.v1.reconcile.test", PublishTo: "first",
				Events: []string{string(broker.Update)},
			},
			internalconfig.PipelineConfig{
				Name: "widgets.v1.reconcile.test", PublishTo: "second",
				Events: []string{string(broker.Update)},
			},
		)},
	)

	handler.runReconciliationCycle(context.Background())
	if len(writer.writes) != 1 || writer.writes[0].config.PublishTo != "first" {
		t.Fatalf("publications after candidate became stale = %#v, want only first config", writer.writes)
	}
}

func TestReconciliationCycleStopsPublicationsWhenCancelled(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
		newReconciliationCycleObject(gvr, "first", "ns", "first", "rv-first"),
		newReconciliationCycleObject(gvr, "second", "ns", "second", "rv-second"),
	)
	store := newReconcileTestStore(t)
	writer := &reconciliationCycleWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	writer.onWrite = func(int) { cancel() }
	handler := newReconciliationCycleHandler(t, client, writer, []reconcileTarget{
		reconciliationTargetFor(
			gvr,
			store,
			internalconfig.PipelineConfig{Name: "widgets.v1.reconcile.test", Events: []string{string(broker.Add)}},
			internalconfig.PipelineConfig{Name: "widgets.v1.reconcile.test", Events: []string{string(broker.Add)}},
		),
	})

	handler.runReconciliationCycle(ctx)
	if len(writer.writes) != 1 {
		t.Fatalf("publications after cancellation = %d, want 1", len(writer.writes))
	}
}

func TestReconciliationCycleDoesNotStartNextTargetListAfterCancellation(t *testing.T) {
	firstGVR := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "first"}
	secondGVR := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "second"}
	client := newReconciliationCycleClient(map[schema.GroupVersionResource]string{
		firstGVR: "FirstList", secondGVR: "SecondList",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	secondListCalls := 0
	client.PrependReactor("list", "first", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return true, newReconciliationCycleList(
			newReconciliationCycleObject(firstGVR, "first", "ns", "first", "rv"),
		), nil
	})
	client.PrependReactor("list", "second", func(clienttesting.Action) (bool, runtime.Object, error) {
		secondListCalls++
		return true, newReconciliationCycleList(), nil
	})
	writer := &reconciliationCycleWriter{}
	handler := newReconciliationCycleHandler(t, client, writer, []reconcileTarget{
		reconciliationTargetFor(
			firstGVR,
			newReconcileTestStore(t),
			internalconfig.PipelineConfig{Name: "first.v1.reconcile.test", Events: []string{string(broker.Add)}},
		),
		reconciliationTargetFor(
			secondGVR,
			newReconcileTestStore(t),
			internalconfig.PipelineConfig{Name: "second.v1.reconcile.test", Events: []string{string(broker.Add)}},
		),
	})

	handler.runReconciliationCycle(ctx)
	if secondListCalls != 0 {
		t.Fatalf("started %d LIST requests for the next target after cancellation", secondListCalls)
	}
	if len(writer.writes) != 0 {
		t.Fatalf("published after LIST cancelled the cycle: %#v", writer.writes)
	}
}

func TestReconciliationCycleContinuesAfterPublicationFailure(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
		newReconciliationCycleObject(gvr, "added", "ns", "uid", "rv"),
	)
	firstConfig := internalconfig.PipelineConfig{
		Name: "widgets.v1.reconcile.test", PublishTo: "first", Events: []string{string(broker.Add)},
	}
	secondConfig := internalconfig.PipelineConfig{
		Name: "widgets.v1.reconcile.test", PublishTo: "second", Events: []string{string(broker.Add)},
	}
	writer := &reconciliationCycleWriter{failAt: map[int]error{1: errors.New("writer failed")}}
	handler := newReconciliationCycleHandler(
		t,
		client,
		writer,
		[]reconcileTarget{reconciliationTargetFor(gvr, newReconcileTestStore(t), firstConfig, secondConfig)},
	)

	handler.runReconciliationCycle(context.Background())
	if len(writer.writes) != 2 {
		t.Fatalf("publication attempts after first writer failure = %d, want 2", len(writer.writes))
	}
	if writer.writes[1].config.PublishTo != "second" {
		t.Fatalf("second publication destination = %q, want second", writer.writes[1].config.PublishTo)
	}
}

func TestReconciliationCycleUsesPublishItemFiltersAndPreservesStore(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	included := newReconciliationCycleObject(gvr, "included", "allowed", "included", "rv-included")
	excluded := newReconciliationCycleObject(gvr, "excluded", "blocked", "excluded", "rv-excluded")
	store := newReconcileTestStore(
		t,
		newReconciliationCycleObject(gvr, "unchanged", "allowed", "same", "rv-same"),
		newReconciliationCycleObject(gvr, "event-filtered", "allowed", "filtered", "rv-old"),
	)
	before := reconciliationStoreContents(store)
	client := newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
		included,
		excluded,
		newReconciliationCycleObject(gvr, "event-filtered", "allowed", "filtered", "rv-new"),
		newReconciliationCycleObject(gvr, "unchanged", "allowed", "same", "rv-same"),
	)
	writer := &reconciliationCycleWriter{}
	handler := newReconciliationCycleHandler(t, client, writer, []reconcileTarget{
		reconciliationTargetFor(
			gvr,
			store,
			internalconfig.PipelineConfig{
				Name: "widgets.v1.reconcile.test", PublishTo: "allowed",
				Events: []string{string(broker.Add)},
			},
			internalconfig.PipelineConfig{
				Name: "widgets.v1.reconcile.test", PublishTo: "event-filtered",
				Events: []string{string(broker.Delete)},
			},
		),
	})
	handler.outputFiltration = internalconfig.NewOutputFiltrationContainer(
		internalconfig.NewOutputNamespaceSet("allowed"),
		nil,
	)

	handler.runReconciliationCycle(context.Background())
	if len(writer.writes) != 1 {
		t.Fatalf("publications after event and namespace filters = %d, want 1: %#v",
			len(writer.writes), writer.writes)
	}
	if writer.writes[0].object.KubernetesResourceMeta.Name != "included" ||
		writer.writes[0].config.PublishTo != "allowed" {
		t.Fatalf("filtered publication = %#v, want included object on allowed destination", writer.writes[0])
	}
	if !reflect.DeepEqual(reconciliationStoreContents(store), before) {
		t.Fatal("reconciliation mutated informer Store contents")
	}
}
