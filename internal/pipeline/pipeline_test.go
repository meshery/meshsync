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
	"go.uber.org/goleak"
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
