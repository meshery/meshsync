package meshsync

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

type reconciliationLifecycleListClient struct {
	dynamic.Interface
	list func(
		context.Context,
		schema.GroupVersionResource,
		metav1.ListOptions,
		func() (*unstructured.UnstructuredList, error),
	) (*unstructured.UnstructuredList, error)
}

func (client *reconciliationLifecycleListClient) IsWatchListSemanticsUnSupported() bool {
	return true
}

func (client *reconciliationLifecycleListClient) Resource(
	gvr schema.GroupVersionResource,
) dynamic.NamespaceableResourceInterface {
	return &reconciliationLifecycleListResource{
		NamespaceableResourceInterface: client.Interface.Resource(gvr),
		client:                         client,
		gvr:                            gvr,
	}
}

type reconciliationLifecycleListResource struct {
	dynamic.NamespaceableResourceInterface
	client *reconciliationLifecycleListClient
	gvr    schema.GroupVersionResource
}

func (resource *reconciliationLifecycleListResource) List(
	ctx context.Context,
	options metav1.ListOptions,
) (*unstructured.UnstructuredList, error) {
	delegate := func() (*unstructured.UnstructuredList, error) {
		return resource.NamespaceableResourceInterface.List(ctx, options)
	}
	return resource.client.list(ctx, resource.gvr, options, delegate)
}

func (resource *reconciliationLifecycleListResource) Namespace(
	namespace string,
) dynamic.ResourceInterface {
	return &reconciliationLifecycleNamespacedResource{
		ResourceInterface: resource.NamespaceableResourceInterface.Namespace(namespace),
		client:            resource.client,
		gvr:               resource.gvr,
	}
}

type reconciliationLifecycleNamespacedResource struct {
	dynamic.ResourceInterface
	client *reconciliationLifecycleListClient
	gvr    schema.GroupVersionResource
}

func (resource *reconciliationLifecycleNamespacedResource) List(
	ctx context.Context,
	options metav1.ListOptions,
) (*unstructured.UnstructuredList, error) {
	delegate := func() (*unstructured.UnstructuredList, error) {
		return resource.ResourceInterface.List(ctx, options)
	}
	return resource.client.list(ctx, resource.gvr, options, delegate)
}

func newLifecycleInformer(
	client dynamic.Interface,
	gvr schema.GroupVersionResource,
) dynamicinformer.DynamicSharedInformerFactory {
	return dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		client,
		0,
		metav1.NamespaceAll,
		nil,
	)
}

func newLifecycleTestDynamicClient(
	gvr schema.GroupVersionResource,
) *dynamicfake.FakeDynamicClient {
	return newReconciliationCycleClient(
		map[schema.GroupVersionResource]string{gvr: "WidgetList"},
	)
}

func configureLifecycleTestHandler(
	t *testing.T,
	resourceName string,
	gvr schema.GroupVersionResource,
	client dynamic.Interface,
	writer *reconciliationCycleWriter,
) *Handler {
	t.Helper()
	h := newConfigTestHandler(t, config.PipelineConfigs{{
		Name:      resourceName,
		PublishTo: config.DefaultPublishingSubject,
		Events: []string{
			string(broker.Add), string(broker.Update), string(broker.Delete),
		},
	}})
	h.Log = testLogger(t)
	h.kubeClient = &mesherykube.Client{DynamicKubeClient: client}
	h.informer = newLifecycleInformer(client, gvr)
	h.outputWriter = writer
	h.clusterID = "test-cluster"
	return h
}

func waitForLifecycleSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestDiscoveryWaitsForInformerCacheBeforeReconciliation(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	resourceName := "widgets.v1.reconcile.test"
	baseClient := newLifecycleTestDynamicClient(gvr)
	initialListStarted := make(chan struct{})
	releaseInitialList := make(chan struct{})
	var initialListOnce sync.Once
	var releaseInitialOnce sync.Once
	client := &reconciliationLifecycleListClient{
		Interface: baseClient,
		list: func(
			ctx context.Context,
			_ schema.GroupVersionResource,
			options metav1.ListOptions,
			delegate func() (*unstructured.UnstructuredList, error),
		) (*unstructured.UnstructuredList, error) {
			isInitialList := false
			initialListOnce.Do(func() {
				isInitialList = true
				close(initialListStarted)
			})
			if isInitialList {
				select {
				case <-releaseInitialList:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return delegate()
		},
	}
	writer := &reconciliationCycleWriter{}
	h := configureLifecycleTestHandler(t, resourceName, gvr, client, writer)
	h.Log = testLogger(t)
	h.ReconcileInterval = time.Nanosecond
	ctx, cancel := context.WithCancel(context.Background())
	var pipelineCloseOnce sync.Once
	pipelineCh := make(chan struct{})
	closePipeline := func() { pipelineCloseOnce.Do(func() { close(pipelineCh) }) }
	cycleObservedState := make(chan bool, 1)
	h.reconciliationCycle = func(context.Context) {
		h.storesMu.RLock()
		installed := h.stores[resourceName] != nil &&
			len(h.reconcileTargets) == 1 &&
			h.reconcileTargets[0].Store == h.stores[resourceName]
		h.storesMu.RUnlock()
		cycleObservedState <- installed
		cancel()
	}
	h.lifecycleMu.Lock()
	h.currentPipelineCh = pipelineCh
	h.lifecycleMu.Unlock()

	discoveryDone := make(chan struct{})
	go func() {
		h.startDiscovery(pipelineCh, ctx)
		close(discoveryDone)
	}()
	t.Cleanup(func() {
		releaseInitialOnce.Do(func() { close(releaseInitialList) })
		cancel()
		closePipeline()
		select {
		case <-discoveryDone:
		case <-time.After(10 * time.Second):
			t.Error("discovery did not exit during cleanup")
		}
	})

	waitForLifecycleSignal(t, initialListStarted, "the initial informer LIST")
	select {
	case <-cycleObservedState:
		t.Fatal("reconciliation cycle started while informer cache synchronization was blocked")
	default:
	}

	releaseInitialOnce.Do(func() { close(releaseInitialList) })
	select {
	case installed := <-cycleObservedState:
		if !installed {
			t.Fatal("first reconciliation cycle did not observe installed Stores and targets")
		}
	case <-discoveryDone:
		t.Fatal("discovery exited before the first reconciliation cycle")
	// Pipeline.Run may spend five seconds draining its status buffer before
	// discovery installs state and starts the reconciliation loop.
	case <-time.After(10 * time.Second):
		h.storesMu.RLock()
		storeCount, targetCount := len(h.stores), len(h.reconcileTargets)
		h.storesMu.RUnlock()
		t.Fatalf(
			"timed out waiting for reconciliation after cache synchronization; stores=%d targets=%d",
			storeCount,
			targetCount,
		)
	}
	closePipeline()
	waitForLifecycleSignal(t, discoveryDone, "discovery to exit after the first cycle")
}

func TestRun_ReconciliationRestartCancelsBlockedListAndStartsFreshGeneration(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	resourceName := "widgets.v1.reconcile.test"
	generationAListStarted := make(chan struct{})
	generationACancelled := make(chan struct{})
	releaseGenerationAList := make(chan struct{})
	var generationAStartedOnce sync.Once
	var generationACancelledOnce sync.Once
	var generationACallCount atomic.Int32
	clientA := &reconciliationLifecycleListClient{
		Interface: newLifecycleTestDynamicClient(gvr),
		list: func(
			ctx context.Context,
			_ schema.GroupVersionResource,
			options metav1.ListOptions,
			delegate func() (*unstructured.UnstructuredList, error),
		) (*unstructured.UnstructuredList, error) {
			if generationACallCount.Add(1) == 1 {
				return delegate()
			}
			generationAStartedOnce.Do(func() { close(generationAListStarted) })
			<-ctx.Done()
			generationACancelledOnce.Do(func() { close(generationACancelled) })
			<-releaseGenerationAList
			return newReconciliationCycleList(
				newReconciliationCycleObject(gvr, "from-a", "ns", "a", "rv-a"),
			), nil
		},
	}
	generationBInitialListStarted := make(chan struct{})
	generationBListStarted := make(chan struct{})
	var generationBInitialOnce sync.Once
	var generationBListOnce sync.Once
	var generationBListCount atomic.Int32
	var generationBCallCount atomic.Int32
	generationBObject := newReconciliationCycleObject(gvr, "from-b", "ns", "b", "rv-b")
	clientB := &reconciliationLifecycleListClient{
		Interface: newLifecycleTestDynamicClient(gvr),
		list: func(
			ctx context.Context,
			_ schema.GroupVersionResource,
			options metav1.ListOptions,
			delegate func() (*unstructured.UnstructuredList, error),
		) (*unstructured.UnstructuredList, error) {
			if generationBCallCount.Add(1) == 1 {
				generationBInitialOnce.Do(func() { close(generationBInitialListStarted) })
				return delegate()
			}
			generationBListOnce.Do(func() { close(generationBListStarted) })
			if generationBListCount.Add(1) == 1 {
				return newReconciliationCycleList(generationBObject), nil
			}
			return newReconciliationCycleList(), nil
		},
	}
	writer := &reconciliationCycleWriter{}
	publishedByB := make(chan struct{}, 1)
	writer.onWrite = func(int) { publishedByB <- struct{}{} }
	h := configureLifecycleTestHandler(t, resourceName, gvr, clientA, writer)
	h.ReconcileInterval = time.Nanosecond
	h.reconciliationCycle = h.runReconciliationCycle
	factoryB := newLifecycleInformer(clientB, gvr)
	h.DebounceDuration = time.Nanosecond
	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}
	h.InformerUpdater = func() error {
		h.ShutdownInformer()
		h.lifecycleMu.Lock()
		h.informer = factoryB
		h.kubeClient.DynamicKubeClient = clientB
		h.lifecycleMu.Unlock()
		return nil
	}

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()
	var stopOnce sync.Once
	var releaseOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopCh) }) }
	releaseA := func() { releaseOnce.Do(func() { close(releaseGenerationAList) }) }
	t.Cleanup(func() {
		stop()
		releaseA()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("Run did not exit during cleanup")
		}
	})

	waitForLifecycleSignal(t, generationAListStarted, "generation A reconciliation LIST")
	h.lifecycleMu.Lock()
	generationACtx := h.currentDiscoveryCtx
	h.lifecycleMu.Unlock()
	select {
	case <-resyncCh:
		t.Fatal("unexpected resync signal before restart request")
	default:
	}
	resyncCh <- struct{}{}
	waitForLifecycleSignal(t, generationACancelled, "generation A cancellation")

	select {
	case <-generationBInitialListStarted:
		t.Fatal("generation B began before generation A exited")
	default:
	}
	releaseA()
	waitForLifecycleSignal(t, generationBInitialListStarted, "generation B cache synchronization")
	select {
	case <-generationACtx.Done():
	default:
		t.Fatal("generation A context was not cancelled")
	}
	waitForLifecycleSignal(t, generationBListStarted, "generation B reconciliation LIST")
	waitForLifecycleSignal(t, publishedByB, "generation B publication")
	stop()
	waitForLifecycleSignal(t, runDone, "Run shutdown")

	if len(writer.writes) != 1 {
		t.Fatalf("publication count = %d, want only generation B's publication", len(writer.writes))
	}
	if got := writer.writes[0].object.KubernetesResourceMeta.Name; got != "from-b" {
		t.Fatalf("published object = %q, want generation B object", got)
	}
}

func TestRun_ReconciliationShutdownWaitsForActiveWorker(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"}
	resourceName := "widgets.v1.reconcile.test"
	client := newLifecycleTestDynamicClient(gvr)
	writer := &reconciliationCycleWriter{}
	h := configureLifecycleTestHandler(t, resourceName, gvr, client, writer)
	h.ReconcileInterval = time.Nanosecond
	h.DebounceDuration = time.Nanosecond
	cycleStarted := make(chan struct{})
	cycleCancelled := make(chan struct{})
	releaseCycle := make(chan struct{})
	h.reconciliationCycle = func(ctx context.Context) {
		close(cycleStarted)
		<-ctx.Done()
		close(cycleCancelled)
		<-releaseCycle
	}
	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()
	var stopOnce, releaseOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopCh) }) }
	release := func() { releaseOnce.Do(func() { close(releaseCycle) }) }
	t.Cleanup(func() {
		stop()
		release()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("Run did not exit during cleanup")
		}
	})

	waitForLifecycleSignal(t, cycleStarted, "an active reconciliation cycle")
	stop()
	waitForLifecycleSignal(t, cycleCancelled, "reconciliation cycle cancellation")
	select {
	case <-runDone:
		t.Fatal("Handler.Run returned before the active reconciliation worker exited")
	default:
	}

	release()
	waitForLifecycleSignal(t, runDone, "Run to finish after the cycle was released")
}

func TestRun_ReconciliationRepeatedRestartsSingleWorker(t *testing.T) {
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	h.Log = testLogger(t)
	h.DebounceDuration = time.Nanosecond
	initialStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	initialTargets := []reconcileTarget{{
		GVR: schema.GroupVersionResource{Version: "v1", Resource: "original"},
	}}
	h.storesMu.Lock()
	h.stores = map[string]cache.Store{"original": initialStore}
	h.reconcileTargets = initialTargets
	h.storesMu.Unlock()

	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}
	started := make(chan int, 8)
	finished := make(chan struct {
		generation int
		installed  bool
	}, 8)
	var nextGeneration atomic.Int32
	var activeWorkers atomic.Int32
	var maximumActive atomic.Int32
	h.DiscoveryStarter = func(pipelineCh chan struct{}) {
		generation := int(nextGeneration.Add(1))
		active := activeWorkers.Add(1)
		for maximum := maximumActive.Load(); active > maximum; maximum = maximumActive.Load() {
			if maximumActive.CompareAndSwap(maximum, active) {
				break
			}
		}
		h.lifecycleMu.Lock()
		ctx := h.currentDiscoveryCtx
		h.lifecycleMu.Unlock()
		started <- generation
		<-pipelineCh
		<-ctx.Done()
		installed := h.installDiscoveryState(
			pipelineCh,
			map[string]cache.Store{"stale": cache.NewStore(cache.MetaNamespaceKeyFunc)},
			[]reconcileTarget{{GVR: schema.GroupVersionResource{Version: "v1", Resource: "stale"}}},
		)
		activeWorkers.Add(-1)
		finished <- struct {
			generation int
			installed  bool
		}{generation: generation, installed: installed}
	}
	h.InformerUpdater = func() error { return nil }

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopCh) }) }
	t.Cleanup(func() {
		stop()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("Run did not exit during cleanup")
		}
	})

	const restartCount = 4
	firstGeneration := <-started
	if firstGeneration != 1 {
		t.Fatalf("initial generation = %d, want 1", firstGeneration)
	}
	finishedGenerations := 0
	for expectedGeneration := 2; expectedGeneration <= restartCount+1; expectedGeneration++ {
		resyncCh <- struct{}{}
		select {
		case generation := <-started:
			if generation != expectedGeneration {
				t.Fatalf("started generation = %d, want %d", generation, expectedGeneration)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for generation %d", expectedGeneration)
		}

		select {
		case result := <-finished:
			finishedGenerations++
			if result.generation != expectedGeneration-1 {
				t.Fatalf("finished generation = %d, want %d", result.generation, expectedGeneration-1)
			}
			if result.installed {
				t.Fatalf("stopped generation %d installed stale discovery state", result.generation)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for generation %d to finish", expectedGeneration-1)
		}
	}

	stop()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after shutdown")
	}
	select {
	case result := <-finished:
		finishedGenerations++
		if result.generation != restartCount+1 {
			t.Fatalf("final generation = %d, want %d", result.generation, restartCount+1)
		}
		if result.installed {
			t.Fatalf("shutdown generation %d installed stale state", result.generation)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("final discovery generation did not finish")
	}

	if got := nextGeneration.Load(); got != restartCount+1 {
		t.Fatalf("started generations = %d, want %d", got, restartCount+1)
	}
	if finishedGenerations != restartCount+1 {
		t.Fatalf("finished generations = %d, want %d", finishedGenerations, restartCount+1)
	}
	if got := maximumActive.Load(); got != 1 {
		t.Fatalf("maximum active discovery workers = %d, want 1", got)
	}
	if got := activeWorkers.Load(); got != 0 {
		t.Fatalf("active discovery workers after shutdown = %d, want 0", got)
	}
	h.storesMu.RLock()
	storesUnchanged := h.stores["original"] == initialStore && h.stores["stale"] == nil
	targetsUnchanged := len(h.reconcileTargets) == 1 &&
		h.reconcileTargets[0].GVR == initialTargets[0].GVR
	h.storesMu.RUnlock()
	if !storesUnchanged || !targetsUnchanged {
		t.Fatal("a stopped generation changed the installed discovery state")
	}
}

func TestDisabledReconciliationIntervalInstallsStateWithoutCycle(t *testing.T) {
	h := &Handler{Log: testLogger(t)}
	var cycles atomic.Int32
	h.reconciliationCycle = func(context.Context) { cycles.Add(1) }
	pipelineCh := make(chan struct{})
	h.lifecycleMu.Lock()
	h.currentPipelineCh = pipelineCh
	h.lifecycleMu.Unlock()
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	stores := map[string]cache.Store{"widgets": store}
	targets := []reconcileTarget{{
		GVR:   schema.GroupVersionResource{Group: "reconcile.test", Version: "v1", Resource: "widgets"},
		Store: store,
	}}

	h.runReconciliationAfterInstall(pipelineCh, context.Background(), stores, targets)

	h.storesMu.RLock()
	installed := h.stores["widgets"] == store &&
		len(h.reconcileTargets) == 1 &&
		h.reconcileTargets[0].Store == store
	h.storesMu.RUnlock()
	if !installed {
		t.Fatal("discovery state was not installed with reconciliation disabled")
	}
	if got := cycles.Load(); got != 0 {
		t.Fatalf("disabled reconciliation ran %d cycles, want 0", got)
	}
	close(pipelineCh)
}
