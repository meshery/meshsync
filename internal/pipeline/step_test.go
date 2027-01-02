package pipeline

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

var widgetGVR = schema.GroupVersionResource{Group: testPipelineGroup, Version: "v1", Resource: "widgets"}

func newTestLogger(t *testing.T) logger.Handler {
	t.Helper()
	// Quiet level: the step logs cache-sync status at Debug, which we do not want
	// polluting test output.
	log, err := logger.New("meshsync-test", logger.Options{
		Format:   logger.JsonLogFormat,
		LogLevel: int(logrus.ErrorLevel),
	})
	if err != nil {
		t.Fatalf("failed to create logger: %v", err)
	}
	return log
}

// warnRecorder keeps the warnings a step logs.
type warnRecorder struct {
	logger.Handler
	warnings []string
}

func (r *warnRecorder) Warnf(format string, args ...any) {
	r.warnings = append(r.warnings, fmt.Sprintf(format, args...))
}

func newWidget(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: testPipelineGroup, Version: "v1", Kind: "Widget"})
	u.SetNamespace("default")
	u.SetName(name)
	return u
}

// newSeededFactory builds a factory over a fake dynamic client pre-loaded with
// objs and registers the informer for widgetGVR. Registration mirrors what
// RegisterInformer.Exec does in the earlier discovery stages, so the factory is
// in the same state StartInformers sees in production.
func newSeededFactory(t *testing.T, objs ...*unstructured.Unstructured) (dynamicinformer.DynamicSharedInformerFactory, cache.Store) {
	t.Helper()
	runtimeObjs := make([]runtime.Object, len(objs))
	for i, o := range objs {
		runtimeObjs[i] = o
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{widgetGVR: "WidgetList"},
		runtimeObjs...,
	)
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
	store := factory.ForResource(widgetGVR).Informer().GetStore()
	return factory, store
}

// TestStartInformersExec_PrimesCache is the regression guard for the ordering
// bug: WaitForCacheSync must run after Start. With the correct order the started
// informers' caches are guaranteed primed by the time Exec returns. (With the
// old Wait-before-Start order, WaitForCacheSync was a no-op and the store would
// still be empty here.)
func TestStartInformersExec_PrimesCache(t *testing.T) {
	factory, store := newSeededFactory(t, newWidget("w1"), newWidget("w2"))
	stopChan := make(chan struct{})
	defer close(stopChan)

	step := newStartInformersStep(stopChan, newTestLogger(t), factory)

	inData := map[string]cache.Store{widgetGVR.Resource: store}
	res := step.Exec(&Request{Data: inData})

	if res.Error != nil {
		t.Fatalf("Exec returned error: %v", res.Error)
	}
	if got := len(store.List()); got != 2 {
		t.Fatalf("cache not primed synchronously: store holds %d objects, want 2", got)
	}
	// StartInformers is the final stage; it must pass the accumulated store map
	// from earlier stages through untouched (discovery.go relies on this).
	outData, ok := res.Data.(map[string]cache.Store)
	if !ok || outData[widgetGVR.Resource] == nil {
		t.Fatalf("Exec dropped the accumulated store map: got %#v", res.Data)
	}
}

// TestStartInformersExec_UnlistableResource covers a resource the API server
// refuses to list. Its cache never syncs, which must not keep Exec from handing
// over the stores of the other resources.
func TestStartInformersExec_UnlistableResource(t *testing.T) {
	gadgetGVR := widgetGVR.GroupVersion().WithResource("gadgets")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{widgetGVR: "WidgetList", gadgetGVR: "GadgetList"},
		newWidget("w1"), newWidget("w2"),
	)
	forbidden := apierrors.NewForbidden(gadgetGVR.GroupResource(), "", errors.New("not allowed by the ClusterRole"))
	client.PrependReactor("list", gadgetGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})
	client.PrependWatchReactor(gadgetGVR.Resource, func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, nil, forbidden
	})

	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
	stores := map[string]cache.Store{
		widgetGVR.Resource: factory.ForResource(widgetGVR).Informer().GetStore(),
		gadgetGVR.Resource: factory.ForResource(gadgetGVR).Informer().GetStore(),
	}
	stopChan := make(chan struct{})
	defer close(stopChan)

	step := newStartInformersStep(stopChan, newTestLogger(t), factory)
	step.timeout = 2 * time.Second

	done := make(chan *Result, 1)
	go func() { done <- step.Exec(&Request{Data: stores}) }()

	select {
	case res := <-done:
		if res.Error != nil {
			t.Fatalf("Exec returned error: %v", res.Error)
		}
		outData, ok := res.Data.(map[string]cache.Store)
		if !ok {
			t.Fatalf("Exec dropped the accumulated store map: got %#v", res.Data)
		}
		if got := len(outData[widgetGVR.Resource].List()); got != 2 {
			t.Fatalf("widgets store holds %d objects, want 2", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Exec is still waiting for a cache that can't sync")
	}
}

// TestStartInformersExec_ClosedStopChan verifies the teardown path: when
// stopChan is already closed (shutdown or resync), WaitForCacheSync must unblock
// so Exec returns promptly instead of hanging, and it must not surface an error.
func TestStartInformersExec_ClosedStopChan(t *testing.T) {
	factory, _ := newSeededFactory(t, newWidget("w1"))
	stopChan := make(chan struct{})
	close(stopChan)

	step := newStartInformersStep(stopChan, newTestLogger(t), factory)

	done := make(chan *Result, 1)
	go func() { done <- step.Exec(&Request{}) }()

	select {
	case res := <-done:
		if res.Error != nil {
			t.Fatalf("Exec returned error on closed stopChan: %v", res.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Exec blocked on a closed stopChan; WaitForCacheSync must unblock on stop")
	}
}

// TestStartInformersExec_OnStartedData covers what Exec does with the data of
// the earlier stages when it has to hand over the stores: a type it can't use
// must leave a warning, and no data at all (no informer registered) must not.
func TestStartInformersExec_OnStartedData(t *testing.T) {
	stores := map[string]cache.Store{widgetGVR.Resource: cache.NewStore(cache.MetaNamespaceKeyFunc)}
	for _, tc := range []struct {
		name        string
		req         *Request
		wantCalls   int
		wantWarning string // empty when nothing must be logged
	}{
		{"store map is handed over", &Request{Data: stores}, 1, ""},
		{"unexpected type logs a warning", &Request{Data: []cache.Store{}}, 0, "[]cache.Store"},
		{"no data logs nothing", &Request{}, 0, ""},
		{"no request logs nothing", nil, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory, _ := newSeededFactory(t)
			stopChan := make(chan struct{})
			defer close(stopChan)

			log := &warnRecorder{Handler: newTestLogger(t)}
			calls := 0
			step := newStartInformersStep(stopChan, log, factory)
			step.onStarted = func(map[string]cache.Store) { calls++ }

			if res := step.Exec(tc.req); res.Error != nil {
				t.Fatalf("Exec returned error: %v", res.Error)
			}
			if calls != tc.wantCalls {
				t.Errorf("onStarted calls = %d, want %d", calls, tc.wantCalls)
			}
			if tc.wantWarning == "" {
				if len(log.warnings) != 0 {
					t.Errorf("unexpected warnings: %q", log.warnings)
				}
				return
			}
			if len(log.warnings) != 1 || !strings.Contains(log.warnings[0], tc.wantWarning) {
				t.Errorf("warnings = %q, want one that names the type %s", log.warnings, tc.wantWarning)
			}
		})
	}
}

func TestRegisterInformerExec_NilGuards(t *testing.T) {
	cfg := internalconfig.PipelineConfig{
		Name:   testWidgetResource,
		Events: []string{testEventAdded},
	}

	t.Run("nil informer returns ErrNilInformerFactory", func(t *testing.T) {
		step := newRegisterInformerStep(nil, nil, cfg, nil, "", internalconfig.OutputFiltrationContainer{})
		res := step.Exec(&Request{})
		if res == nil || res.Error == nil {
			t.Fatalf("expected non-nil result error for nil informer, got %#v", res)
		}
		if got := meshkiterrors.GetCode(res.Error); got != ErrNilInformerFactoryCode {
			t.Fatalf("error code = %q, want %q", got, ErrNilInformerFactoryCode)
		}
	})

	t.Run("unexpected request data type returns ErrInvalidRequestData", func(t *testing.T) {
		factory, _ := newSeededFactory(t)
		step := newRegisterInformerStep(nil, factory, cfg, nil, "cluster-1", internalconfig.OutputFiltrationContainer{})
		res := step.Exec(&Request{Data: "not-a-store-map"})
		if res == nil || res.Error == nil {
			t.Fatalf("expected error for unexpected request data, got %#v", res)
		}
		if got := meshkiterrors.GetCode(res.Error); got != ErrInvalidRequestDataCode {
			t.Fatalf("error code = %q, want %q", got, ErrInvalidRequestDataCode)
		}
	})
}

func TestRegisterInformerExec_NilRequest(t *testing.T) {
	cfg := internalconfig.PipelineConfig{
		Name:   testWidgetResource,
		Events: []string{testEventAdded},
	}

	factory, _ := newSeededFactory(t)
	step := newRegisterInformerStep(nil, factory, cfg, nil, "cluster-1", internalconfig.OutputFiltrationContainer{})

	for _, tc := range []struct {
		name string
		req  *Request
	}{
		{"nil request", nil},
		{"nil request data", &Request{Data: nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := step.Exec(tc.req)
			if res == nil || res.Error != nil {
				t.Fatalf("Exec returned unexpected result: %#v", res)
			}
			stores, ok := res.Data.(map[string]cache.Store)
			if !ok || stores[cfg.Name] == nil {
				t.Fatalf("expected store map with %q, got %#v", cfg.Name, res.Data)
			}
		})
	}
}

func TestStartInformersExec_NilGuards(t *testing.T) {
	t.Run("nil informer returns ErrNilInformerFactory", func(t *testing.T) {
		stopChan := make(chan struct{})
		close(stopChan)
		step := newStartInformersStep(stopChan, nil, nil)
		res := step.Exec(&Request{})
		if res == nil || res.Error == nil {
			t.Fatalf("expected non-nil result error for nil informer, got %#v", res)
		}
		if got := meshkiterrors.GetCode(res.Error); got != ErrNilInformerFactoryCode {
			t.Fatalf("error code = %q, want %q", got, ErrNilInformerFactoryCode)
		}
	})

	t.Run("nil request does not panic", func(t *testing.T) {
		factory, _ := newSeededFactory(t, newWidget("w1"))
		stopChan := make(chan struct{})
		close(stopChan)
		step := newStartInformersStep(stopChan, nil, factory)
		res := step.Exec(nil)
		if res == nil || res.Error != nil {
			t.Fatalf("Exec(nil) returned unexpected result: %#v", res)
		}
		if res.Data != nil {
			t.Fatalf("Exec(nil) data = %#v, want nil", res.Data)
		}
	})
}

func TestStepExec_NilReceiverDoesNotPanic(t *testing.T) {
	t.Run("nil RegisterInformer", func(t *testing.T) {
		var step *RegisterInformer
		res := step.Exec(&Request{})
		if res == nil || res.Error == nil {
			t.Fatalf("expected non-nil result error for nil RegisterInformer, got %#v", res)
		}
		if got := meshkiterrors.GetCode(res.Error); got != ErrNilInformerFactoryCode {
			t.Fatalf("error code = %q, want %q", got, ErrNilInformerFactoryCode)
		}
	})

	t.Run("nil StartInformers", func(t *testing.T) {
		var step *StartInformers
		res := step.Exec(&Request{})
		if res == nil || res.Error == nil {
			t.Fatalf("expected non-nil result error for nil StartInformers, got %#v", res)
		}
		if got := meshkiterrors.GetCode(res.Error); got != ErrNilInformerFactoryCode {
			t.Fatalf("error code = %q, want %q", got, ErrNilInformerFactoryCode)
		}
	})
}
