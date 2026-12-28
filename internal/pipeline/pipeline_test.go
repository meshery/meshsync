package pipeline

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

const (
	testPipelineGroup  = "meshsync.test"
	testWidgetResource = "widgets.v1.meshsync.test"
	testEventAdded     = "ADDED"
)

// TestNewDoesNotAccumulateSteps guards against the discovery stages being shared
// mutable state. New is called once per discovery, and again on every resync, so
// each call must produce an independent pipeline. If stage state persisted across
// calls, the stages would accumulate duplicate steps that hold stale informer
// factories and closed stop channels from prior runs.
func TestNewDoesNotAccumulateSteps(t *testing.T) {
	log := newTestLogger(t)
	// Empty configs mean no RegisterInformer steps, so a correct pipeline holds
	// exactly one step: the single StartInformers step.
	plConfigs := map[string]internalconfig.PipelineConfigs{}

	totalSteps := func() int {
		factory, _ := newSeededFactory(t)
		stopChan := make(chan struct{})
		pl := New(log, factory, nil, plConfigs, stopChan, "", internalconfig.OutputFiltrationContainer{})
		total := 0
		for _, st := range pl.Stages {
			total += len(st.Steps)
		}
		return total
	}

	if first := totalSteps(); first != 1 {
		t.Fatalf("first New() produced %d steps, want 1", first)
	}
	if second := totalSteps(); second != 1 {
		t.Fatalf("steps accumulated across New() calls: got %d on the second call, want 1", second)
	}
}

func TestShouldFilterOutByName(t *testing.T) {
	tests := []struct {
		name      string
		pipeline  string
		resources []string
		want      bool
	}{
		{"no restriction keeps everything", "services.v1.", nil, false},
		{"singular configmap keeps configmaps", "configmaps.v1.", []string{"configmap"}, false},
		{"singular networkpolicy keeps networkpolicies", "networkpolicies.v1.networking.k8s.io", []string{"networkpolicy"}, false},
		{"singular authorizationpolicy keeps authorizationpolicies", "authorizationpolicies.v1.security.istio.io", []string{"AuthorizationPolicy"}, false},
		{"singular gateway keeps gateways", "gateways.v1.gateway.networking.k8s.io", []string{"gateway"}, false},
		{"unlisted resource is filtered out", "deployments.v1.apps", []string{"pod"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := internalconfig.NewOutputResourceSet(tt.resources)
			if got := shouldFilterOutByName(tt.pipeline, set); got != tt.want {
				t.Errorf("shouldFilterOutByName(%q, %v) = %v, want %v", tt.pipeline, tt.resources, got, tt.want)
			}
		})
	}
}

func awaitPipelineResult(t *testing.T, done <-chan *Result, stopChan chan struct{}) *Result {
	t.Helper()
	select {
	case res := <-done:
		return res
	case <-time.After(2 * time.Second):
		close(stopChan)
		t.Fatal("Pipeline.Run stalled")
		return nil
	}
}

// TestPipelineRun_NoGoroutineLeaksOrDrainStall guarantees that Run returns
// promptly once caches sync or stopChan closes without spawning leaked
// background drain goroutines or stalling 5s on internal drain timers.
func TestPipelineRun_NoGoroutineLeaksOrDrainStall(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	log := newTestLogger(t)
	factory, _ := newSeededFactory(t, newWidget("w1"))
	stopChan := make(chan struct{})
	plConfigs := map[string]internalconfig.PipelineConfigs{
		internalconfig.LocalResourceKey: {{
			Name:   testWidgetResource,
			Events: []string{testEventAdded},
		}},
	}

	emittedCh := make(chan struct{}, 1)
	emit := func(_ model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
		select {
		case emittedCh <- struct{}{}:
		default:
		}
		return nil
	}

	pl := New(log, factory, emit, plConfigs, stopChan, "cluster-1", internalconfig.OutputFiltrationContainer{})

	done := make(chan *Result, 1)
	start := time.Now()
	go func() {
		done <- pl.Run()
	}()

	res := awaitPipelineResult(t, done, stopChan)
	elapsed := time.Since(start)
	defer close(stopChan)

	if res == nil || res.Error != nil {
		t.Fatalf("Run returned error: %#v", res)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Run took %s; expected immediate return without 5s drain stall", elapsed)
	}
	stores, ok := res.Data.(map[string]cache.Store)
	if !ok || stores[testWidgetResource] == nil {
		t.Fatalf("unexpected Run result data: %#v", res.Data)
	}
	select {
	case <-emittedCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for seeded widget emit")
	}
}

// TestPipelineRun_ConcurrentRunsIsolated verifies that launching multiple
// pipelines concurrently (as Tier-3 reconciliation does) executes without global
// state collisions and returns each run's own store map cleanly.
func TestPipelineRun_ConcurrentRunsIsolated(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	const workers = 6
	log := newTestLogger(t)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := range workers {
		wg.Go(func() {
			gvr := schema.GroupVersionResource{
				Group:    testPipelineGroup,
				Version:  "v1",
				Resource: fmt.Sprintf("items%d", i),
			}
			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
				runtime.NewScheme(),
				map[schema.GroupVersionResource]string{gvr: fmt.Sprintf("Items%dList", i)},
			)
			factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, "", nil)
			stopChan := make(chan struct{})
			defer close(stopChan)

			resourceKey := fmt.Sprintf("%s.v1.%s", gvr.Resource, testPipelineGroup)
			pl := New(log, factory, nil, map[string]internalconfig.PipelineConfigs{
				internalconfig.LocalResourceKey: {{Name: resourceKey, Events: []string{testEventAdded}}},
			}, stopChan, "", internalconfig.OutputFiltrationContainer{})

			res := pl.Run()
			if res == nil || res.Error != nil {
				errs <- fmt.Errorf("worker %d failed: %#v", i, res)
				return
			}
			stores, ok := res.Data.(map[string]cache.Store)
			if !ok || len(stores) != 1 || stores[resourceKey] == nil {
				errs <- fmt.Errorf("worker %d got unexpected stores: %#v", i, res.Data)
			}
		})
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}
}

func TestPipelineRun_EmptyAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name string
		pl   *Pipeline
	}{
		{"nil pipeline", nil},
		{"no stages", &Pipeline{}},
		{"only nil stages", &Pipeline{Stages: []*Stage{nil, nil}}},
		{"stage with no steps", &Pipeline{Stages: []*Stage{{Name: "empty"}}}},
		{"stage with only nil steps", &Pipeline{Stages: []*Stage{{Name: "nil-steps", Steps: []Step{nil, nil}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.pl.Run()
			if res == nil || res.Error == nil {
				t.Fatalf("expected error for %s, got %#v", tc.name, res)
			}
			if got := meshkiterrors.GetCode(res.Error); got != ErrEmptyPipelineCode {
				t.Fatalf("error code = %q, want %q", got, ErrEmptyPipelineCode)
			}
		})
	}

	if err := (&RegisterInformer{}).Cancel(); err != nil {
		t.Fatalf("RegisterInformer.Cancel() = %v, want nil", err)
	}
	if err := (&StartInformers{}).Cancel(); err != nil {
		t.Fatalf("StartInformers.Cancel() = %v, want nil", err)
	}
}

func watchEqualRVResync(t *testing.T, informer cache.SharedIndexInformer) <-chan struct{} {
	t.Helper()
	observed := make(chan struct{})
	var once sync.Once
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj any) {
			oldU, ok1 := oldObj.(*unstructured.Unstructured)
			newU, ok2 := newObj.(*unstructured.Unstructured)
			if ok1 && ok2 && oldU.GetResourceVersion() == newU.GetResourceVersion() {
				once.Do(func() { close(observed) })
			}
		},
	})
	require.NoError(t, err)
	return observed
}

// TestInformerResyncVsFreshDiscoveryRecovery proves the FD2 Open Question 5
// recovery contract directly against client-go's DynamicSharedInformerFactory:
//
//  1. A periodic client-go informer resync on the same factory fires UpdateFunc
//     with an unchanged resourceVersion (not AddFunc), which handlers.go
//     suppresses — so periodic informer resync does NOT recover an Add/Update
//     dropped under queue overflow (and production GetDynamicInformer passes
//     resyncPeriod=0 anyway).
//  2. A fresh DynamicSharedInformerFactory + pipeline.New (what
//     Handler.restartDiscovery builds on an explicit ReSync) lists from empty
//     caches and DOES re-fire AddFunc for every existing object, recovering
//     previously dropped items.
func TestInformerResyncVsFreshDiscoveryRecovery(t *testing.T) {
	log := newTestLogger(t)
	gadgetGVR := schema.GroupVersionResource{Group: "resync.test", Version: "v1", Resource: "gadgets"}
	g1 := &unstructured.Unstructured{}
	g1.SetGroupVersionKind(schema.GroupVersionKind{Group: "resync.test", Version: "v1", Kind: "Gadget"})
	g1.SetNamespace("default")
	g1.SetName("g1")
	g1.SetResourceVersion("100")

	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{gadgetGVR: "GadgetList"},
		g1,
	)

	plConfigs := map[string]internalconfig.PipelineConfigs{
		internalconfig.LocalResourceKey: {
			{
				Name:      "gadgets.v1.resync.test",
				PublishTo: "meshery.meshsync.core",
				Events:    []string{string(broker.Add), string(broker.Update), string(broker.Delete)},
			},
		},
	}

	// Subtest 1: Periodic informer resync (client-go minimumResyncPeriod is 1s) on the same factory
	// fires UpdateFunc with unchanged resourceVersion, which is suppressed and never re-fires AddFunc.
	t.Run("periodic informer resync does not re-fire AddFunc", func(t *testing.T) {
		var mu sync.Mutex
		var events []broker.EventType
		emit := func(_ model.DiscoveredResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
			mu.Lock()
			events = append(events, evtype)
			mu.Unlock()
			return nil
		}

		// client-go clamps non-zero resync periods to minimumResyncPeriod (1s).
		// Attach an independent listener to prove an equal-RV resync UpdateFunc actually fired
		// before asserting that the pipeline suppressed it and emitted only the initial Add.
		factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, time.Second, metav1.NamespaceAll, nil)
		resyncObserved := watchEqualRVResync(t, factory.ForResource(gadgetGVR).Informer())

		stopCh := make(chan struct{})
		defer func() {
			close(stopCh)
			factory.Shutdown()
		}()

		pl := New(log, factory, emit, plConfigs, stopCh, "test-cluster", internalconfig.OutputFiltrationContainer{})
		res := pl.Run()
		require.NotNil(t, res)
		require.NoError(t, res.Error)

		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(events) == 1
		}, time.Second, 5*time.Millisecond)

		select {
		case <-resyncObserved:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for client-go periodic informer resync to fire")
		}

		mu.Lock()
		got := append([]broker.EventType(nil), events...)
		mu.Unlock()
		assert.Equal(t, []broker.EventType{broker.Add}, got)
	})

	// Subtest 2: A fresh DynamicSharedInformerFactory + pipeline.New (explicit ReSync)
	// starts with empty caches and re-fires AddFunc for every existing object, recovering a prior drop.
	t.Run("fresh discovery factory re-fires AddFunc and recovers dropped object", func(t *testing.T) {
		var mu sync.Mutex
		dropFirstRun := true
		var recovered []string

		emit := func(res model.DiscoveredResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
			mu.Lock()
			defer mu.Unlock()
			if dropFirstRun {
				// Simulate an Add dropped at queue overflow during run 1.
				return nil
			}
			if evtype == broker.Add && res.Kubernetes != nil && res.Kubernetes.KubernetesResourceMeta != nil {
				recovered = append(recovered, res.Kubernetes.KubernetesResourceMeta.Name)
			}
			return nil
		}

		// Run 1: initial Add is dropped.
		factory1 := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
		stopCh1 := make(chan struct{})
		pl1 := New(log, factory1, emit, plConfigs, stopCh1, "test-cluster", internalconfig.OutputFiltrationContainer{})
		res1 := pl1.Run()
		require.NotNil(t, res1)
		require.NoError(t, res1.Error)
		close(stopCh1)
		factory1.Shutdown()

		mu.Lock()
		assert.Empty(t, recovered)
		dropFirstRun = false
		mu.Unlock()

		// Run 2 (explicit ReSync): fresh factory with empty caches re-fires AddFunc for w1.
		factory2 := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
		stopCh2 := make(chan struct{})
		defer func() {
			close(stopCh2)
			factory2.Shutdown()
		}()
		pl2 := New(log, factory2, emit, plConfigs, stopCh2, "test-cluster", internalconfig.OutputFiltrationContainer{})
		res2 := pl2.Run()
		require.NotNil(t, res2)
		require.NoError(t, res2.Error)

		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(recovered) == 1 && recovered[0] == "g1"
		}, time.Second, 5*time.Millisecond)
	})
}

type stubStep struct {
	fn func(*Request) *Result
}

func (s stubStep) Exec(req *Request) *Result { return s.fn(req) }
func (s stubStep) Cancel() error             { return nil }

func TestStageRun_NilRequestDoesNotPanic(t *testing.T) {
	st := &Stage{
		Name: "nil-request-stage",
		Steps: []Step{
			stubStep{fn: func(_ *Request) *Result {
				return &Result{Data: "ok"}
			}},
		},
	}

	res := st.run(nil)
	require.NotNil(t, res)
	require.NoError(t, res.Error)
	assert.Equal(t, "ok", res.Data)
}
