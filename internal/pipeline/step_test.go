package pipeline

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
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

	inData := map[string]cache.Store{widgetsName: store}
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
	if !ok || outData[widgetsName] == nil {
		t.Fatalf("Exec dropped the accumulated store map: got %#v", res.Data)
	}
}

// newGadgetsFactory builds a factory over one widget and one gadget. Each request
// to list the gadgets fails with the error that listErr returns, if any.
func newGadgetsFactory(listErr func() *apierrors.StatusError) (dynamicinformer.DynamicSharedInformerFactory, map[string]cache.Store) {
	gadgetGVR := widgetGVR.GroupVersion().WithResource(gadgets)
	gadget := newWidget("g1")
	gadget.SetKind("Gadget")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{widgetGVR: "WidgetList", gadgetGVR: "GadgetList"},
		newWidget("w1"), gadget,
	)
	client.PrependReactor("list", gadgets, func(k8stesting.Action) (bool, runtime.Object, error) {
		if err := listErr(); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
	factory := NewInformerFactory(client, metav1.NamespaceAll, nil)
	return factory, map[string]cache.Store{
		widgetsName: factory.ForResource(widgetGVR).Informer().GetStore(),
		gadgetsName: factory.ForResource(gadgetGVR).Informer().GetStore(),
	}
}

// execWithin runs step on stores and fails the test if it takes longer than limit.
func execWithin(t *testing.T, step *StartInformers, stores map[string]cache.Store, limit time.Duration) {
	t.Helper()
	done := make(chan *Result, 1)
	go func() { done <- step.Exec(&Request{Data: stores}) }()
	select {
	case res := <-done:
		if res.Error != nil {
			t.Fatalf("Exec returned error: %v", res.Error)
		}
	case <-time.After(limit):
		t.Fatalf("Exec is still waiting after %s", limit)
	}
}

// TestStartInformersExec_UnlistableResource covers a resource the API server
// refuses to list. It is served, so Exec waits for it, but only until the
// timeout: the stores of the other resources must still be handed over.
func TestStartInformersExec_UnlistableResource(t *testing.T) {
	var listErr atomic.Pointer[apierrors.StatusError]
	listErr.Store(apierrors.NewForbidden(widgetGVR.GroupVersion().WithResource(gadgets).GroupResource(), "", errors.New("not allowed by the ClusterRole")))
	factory, stores := newGadgetsFactory(listErr.Load)
	stopChan := make(chan struct{})
	defer close(stopChan)

	step := newStartInformersStep(stopChan, newTestLogger(t), factory)
	step.timeout = 2 * time.Second
	start := time.Now()
	execWithin(t, step, stores, 10*time.Second)
	if waited := time.Since(start); waited < step.timeout {
		t.Fatalf("Exec stopped waiting after %s, want the full timeout of %s", waited, step.timeout)
	}
	if got := len(stores[widgetsName].List()); got != 1 {
		t.Fatalf("widgets store holds %d objects, want 1", got)
	}
}

func notServedError() *apierrors.StatusError {
	return apierrors.NewGenericServerResponse(http.StatusNotFound, "list", schema.GroupResource{Group: testPipelineGroup, Resource: gadgets}, "", "404 page not found", 0, true)
}

// TestStartInformersExec_UnservedResource covers a resource whose CRD is not
// installed. Exec must not wait for it, and must still load it once the CRD is.
func TestStartInformersExec_UnservedResource(t *testing.T) {
	var listErr atomic.Pointer[apierrors.StatusError]
	listErr.Store(notServedError())
	factory, stores := newGadgetsFactory(listErr.Load)
	stopChan := make(chan struct{})
	defer close(stopChan)

	execWithin(t, newStartInformersStep(stopChan, newTestLogger(t), factory), stores, 10*time.Second)
	if got := len(stores[widgetsName].List()); got != 1 {
		t.Fatalf("widgets store holds %d objects, want 1", got)
	}

	listErr.Store(nil)
	deadline := time.Now().Add(10 * time.Second)
	for len(stores[gadgetsName].List()) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the gadgets were never loaded after their CRD was installed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestStartInformersExec_WaitsOutAnAPIError checks that only the 404 of a
// resource that isn't served ends the wait for it, not any failed list. The first
// list always fails, so the gadgets can only come from the informer's retry.
func TestStartInformersExec_WaitsOutAnAPIError(t *testing.T) {
	var lists atomic.Int32
	factory, stores := newGadgetsFactory(func() *apierrors.StatusError {
		if lists.Add(1) == 1 {
			return apierrors.NewServiceUnavailable("etcd leader changed")
		}
		return nil
	})
	stopChan := make(chan struct{})
	defer close(stopChan)

	execWithin(t, newStartInformersStep(stopChan, newTestLogger(t), factory), stores, 10*time.Second)
	if got := len(stores[gadgetsName].List()); got != 1 {
		t.Fatalf("Exec returned with %d gadgets loaded after %d lists, want 1", got, lists.Load())
	}
}

// TestStartInformersExec_SharedFactory covers a Tier-3 pipeline, which runs on
// the factory of the main one. It must wait for its own resources only.
func TestStartInformersExec_SharedFactory(t *testing.T) {
	var listErr atomic.Pointer[apierrors.StatusError]
	listErr.Store(notServedError())
	factory, stores := newGadgetsFactory(listErr.Load)
	stopChan := make(chan struct{})
	defer close(stopChan)
	factory.Start(stopChan)

	own := map[string]cache.Store{widgetsName: stores[widgetsName]}
	execWithin(t, newStartInformersStep(stopChan, newTestLogger(t), factory), own, 10*time.Second)
	if got := len(own[widgetsName].List()); got != 1 {
		t.Fatalf("widgets store holds %d objects, want 1", got)
	}
}

// TestStartInformersExec_RunningInformer covers pipelines whose informers were
// started by another pipeline on the same factory. None of them may wait for a
// resource that isn't served.
func TestStartInformersExec_RunningInformer(t *testing.T) {
	var listErr atomic.Pointer[apierrors.StatusError]
	listErr.Store(notServedError())
	factory, stores := newGadgetsFactory(listErr.Load)
	stopChan := make(chan struct{})
	defer close(stopChan)
	factory.Start(stopChan)

	for range 2 {
		execWithin(t, newStartInformersStep(stopChan, newTestLogger(t), factory), stores, 10*time.Second)
	}
}

// TestStartInformersExec_ReportsWhatItCannotWaitFor checks that neither an
// informer without 404 tracking nor a skipped name goes unnoticed.
func TestStartInformersExec_ReportsWhatItCannotWaitFor(t *testing.T) {
	var logs bytes.Buffer
	log, err := logger.New("meshsync-test", logger.Options{LogLevel: int(logrus.WarnLevel), Output: &logs})
	if err != nil {
		t.Fatalf("failed to create logger: %v", err)
	}
	stopChan := make(chan struct{})
	defer close(stopChan)
	// Start the informer without the wrapper noticing, so that it accepts no handler.
	inner, store := newSeededFactory(t, newWidget("w1"))
	inner.Start(stopChan)
	inner.WaitForCacheSync(stopChan)
	factory := &informerFactory{DynamicSharedInformerFactory: inner, unserved: make(map[schema.GroupVersionResource]*atomic.Bool)}

	stores := map[string]cache.Store{widgetsName: store, gadgets: nil}
	execWithin(t, newStartInformersStep(stopChan, log, factory), stores, 10*time.Second)
	for _, want := range []string{"404 answers are not tracked for " + widgetGVR.String(), `\"gadgets\": not a resource name`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs do not contain %q:\n%s", want, logs.String())
		}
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

	t.Run("wrong data type returns ErrInvalidRequestData", func(t *testing.T) {
		factory, _ := newSeededFactory(t, newWidget("w1"))
		stopChan := make(chan struct{})
		close(stopChan)
		res := newStartInformersStep(stopChan, nil, factory).Exec(&Request{Data: []string{widgetsName}})
		if got := meshkiterrors.GetCode(res.Error); got != ErrInvalidRequestDataCode {
			t.Fatalf("error code = %q, want %q", got, ErrInvalidRequestDataCode)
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
