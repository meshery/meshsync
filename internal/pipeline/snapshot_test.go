package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

const (
	gadgets     = "gadgets"
	widgetsName = "widgets.v1." + testPipelineGroup
	gadgetsName = gadgets + ".v1." + testPipelineGroup
	widgetArg   = "widget"
	unknownArg  = "doesnotexist"

	testKindWidget = "Widget"
	testKindGadget = "Gadget"
	otherGroup     = "other.example.com"
	othersName     = "others.v1." + otherGroup
)

// snapshotRun describes a one-shot pipeline run against fake clients.
type snapshotRun struct {
	configs   []string
	events    []string // defaults to ADDED
	noAdded   string   // config that is watched for MODIFIED only
	requested []string
	served    ResourceLookup // defaults to serving widgets and gadgets
	forbidden string         // resource the API server refuses to list
	objects   int            // number of widgets in the cluster
	timeout   time.Duration  // defaults to 5s
	emit      discovery.EmitFunc
	stopped   bool // stop was signaled before the run
	interrupt bool // discovery was stopped after this pipeline had loaded
}

func serve(resources ...string) ResourceLookup {
	return func(_ context.Context, gv schema.GroupVersion) (map[string]string, error) {
		served := make(map[string]string)
		if gv.Group == testPipelineGroup {
			for _, resource := range resources {
				served[resource] = "Kind"
			}
		}
		return served, nil
	}
}

func (r snapshotRun) client() *dynamicfake.FakeDynamicClient {
	objects := make([]runtime.Object, r.objects)
	for i := range objects {
		objects[i] = newWidget(fmt.Sprintf("w%d", i))
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			widgetGVR: testKindWidget + "List",
			widgetGVR.GroupVersion().WithResource(gadgets): testKindGadget + "List",
		},
		objects...,
	)
	if r.forbidden != "" {
		client.PrependReactor("list", r.forbidden, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: r.forbidden}, "", errors.New("not allowed"))
		})
	}
	return client
}

func (r *snapshotRun) setDefaults() {
	if r.events == nil {
		r.events = []string{string(broker.Add)}
	}
	if r.served == nil {
		r.served = serve("widgets", gadgets)
	}
	if r.timeout == 0 {
		r.timeout = 5 * time.Second
	}
	if r.emit == nil {
		r.emit = func(model.DiscoveredResource, broker.EventType, internalconfig.PipelineConfig) error { return nil }
	}
}

func (r snapshotRun) run(t *testing.T) SnapshotResult {
	t.Helper()
	r.setDefaults()
	configs := make(map[string]internalconfig.PipelineConfigs)
	for _, name := range r.configs {
		events := r.events
		if name == r.noAdded {
			events = []string{string(broker.Update)}
		}
		configs[internalconfig.LocalResourceKey] = append(configs[internalconfig.LocalResourceKey],
			internalconfig.PipelineConfig{Name: name, Events: events})
	}
	filtration := internalconfig.OutputFiltrationContainer{ResourceSet: internalconfig.NewOutputResourceSet(r.requested)}

	stopCh := make(chan struct{})
	if r.stopped {
		close(stopCh)
	} else {
		defer close(stopCh)
	}
	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(r.client(), 0, metav1.NamespaceAll, nil)
	snapshot := NewSnapshot(r.timeout, r.requested, r.served, nil)
	snapshot.Begin(stopCh)
	configs = snapshot.Admit(configs, filtration.ResourceSet)
	result := New(newTestLogger(t), factory, r.emit, configs, stopCh, "test-cluster", filtration, WithSnapshot(snapshot)).Run()
	require.NoError(t, result.Error)
	if r.interrupt {
		snapshot.Interrupt()
	}
	snapshot.Finish()
	return snapshot.Result()
}

// The cache syncs long before a slow writer is done, so this fails if the run
// only waits for the caches.
func TestSnapshot_WaitsUntilEveryInitialObjectIsWritten(t *testing.T) {
	const objects = 40
	var written atomic.Int32
	result := snapshotRun{
		configs: []string{widgetsName, gadgetsName},
		objects: objects,
		emit: func(model.DiscoveredResource, broker.EventType, internalconfig.PipelineConfig) error {
			time.Sleep(5 * time.Millisecond)
			written.Add(1)
			return nil
		},
	}.run(t)

	assert.EqualValues(t, objects, written.Load())
	assert.Equal(t, SnapshotResult{Complete: true, Loaded: 2}, result)
}

func TestSnapshot_Results(t *testing.T) {
	forbiddenLookup := func(ctx context.Context, gv schema.GroupVersion) (map[string]string, error) {
		if gv.Group == otherGroup {
			return nil, apierrors.NewServiceUnavailable("aggregated API is down")
		}
		return serve("widgets")(ctx, gv)
	}
	tests := []struct {
		name string
		run  snapshotRun
		want SnapshotResult
	}{
		{
			name: "built-in resource the cluster does not have is skipped",
			run:  snapshotRun{configs: []string{widgetsName, othersName}},
			want: SnapshotResult{Complete: true, Loaded: 1, Skipped: []string{othersName}},
		},
		{
			name: "built-in name that cannot be parsed is skipped",
			run:  snapshotRun{configs: []string{widgetsName, "service.apis"}},
			want: SnapshotResult{Complete: true, Loaded: 1, Skipped: []string{"service.apis"}},
		},
		{
			name: "requested resource the cluster does not have is missing",
			run:  snapshotRun{configs: []string{widgetsName, othersName}, requested: []string{widgetArg, "Other"}},
			want: SnapshotResult{Loaded: 1, Missing: []string{othersName}},
		},
		{
			name: "requested name that matches nothing is missing",
			run:  snapshotRun{configs: []string{widgetsName}, requested: []string{widgetArg, unknownArg}},
			want: SnapshotResult{Loaded: 1, Missing: []string{unknownArg}},
		},
		{
			name: "only an unmatched name",
			run:  snapshotRun{configs: []string{widgetsName}, requested: []string{unknownArg}},
			want: SnapshotResult{Missing: []string{unknownArg}},
		},
		{
			name: "one available match satisfies a requested name",
			run:  snapshotRun{configs: []string{widgetsName, "widget.v1."}, requested: []string{widgetArg}},
			want: SnapshotResult{Complete: true, Loaded: 1, Skipped: []string{"widget.v1."}},
		},
		{
			name: "failed lookup is missing, not skipped",
			run:  snapshotRun{configs: []string{widgetsName, othersName}, served: forbiddenLookup},
			want: SnapshotResult{Loaded: 1, Missing: []string{othersName}},
		},
		{
			name: "requested resource that never publishes initial objects is missing",
			run: snapshotRun{
				configs: []string{widgetsName}, requested: []string{widgetArg}, events: []string{string(broker.Update)},
			},
			want: SnapshotResult{Missing: []string{widgetsName}},
		},
		{
			name: "served resource without ADDED events is missing, not skipped",
			run:  snapshotRun{configs: []string{widgetsName, gadgetsName}, noAdded: gadgetsName},
			want: SnapshotResult{Loaded: 1, Missing: []string{gadgetsName}},
		},
		{
			name: "resource without ADDED events that the cluster does not have is skipped",
			run:  snapshotRun{configs: []string{widgetsName, othersName}, noAdded: othersName},
			want: SnapshotResult{Complete: true, Loaded: 1, Skipped: []string{othersName}},
		},
		{
			name: "nothing configured is not a complete snapshot",
			run:  snapshotRun{},
			want: SnapshotResult{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.run.run(t))
		})
	}
}

// The batch group exists and serves jobs, but not the singular "job" that
// default_config.go names, so job.v1.batch is not served.
func TestSnapshot_GroupIsServedButResourceIsNot(t *testing.T) {
	const jobName = "job.v1.batch"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resource := map[string]string{
			"/apis/batch/v1":                     "jobs",
			"/apis/" + testPipelineGroup + "/v1": "widgets",
		}[r.URL.Path]
		if resource == "" {
			t.Errorf("unexpected request to %s, want discovery requests only", r.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"kind":"APIResourceList","apiVersion":"v1","resources":[{"name":%q}]}`, resource)
	}))
	defer srv.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	lookup := NewResourceLookup(client.Discovery().RESTClient())
	configs := []string{widgetsName, jobName}

	t.Run("skipped as a default", func(t *testing.T) {
		result := snapshotRun{configs: configs, served: lookup}.run(t)
		assert.Equal(t, SnapshotResult{Complete: true, Loaded: 1, Skipped: []string{jobName}}, result)
	})
	t.Run("missing when requested", func(t *testing.T) {
		result := snapshotRun{configs: configs, served: lookup, requested: []string{widgetArg, "job"}}.run(t)
		assert.Equal(t, SnapshotResult{Loaded: 1, Missing: []string{jobName}}, result)
	})
}

func TestSnapshot_ForbiddenResourceTimesOut(t *testing.T) {
	const timeout = 300 * time.Millisecond
	start := time.Now()
	result := snapshotRun{
		configs: []string{widgetsName, gadgetsName}, forbidden: gadgets, objects: 1, timeout: timeout,
	}.run(t)

	assert.GreaterOrEqual(t, time.Since(start), timeout)
	assert.Less(t, time.Since(start), timeout+2*time.Second)
	assert.Equal(t, SnapshotResult{Loaded: 1, Missing: []string{gadgetsName}, Cause: context.DeadlineExceeded}, result)
}

// The lookup uses most of the time; the wait after it must only get the rest.
func TestSnapshot_LookupAndWaitShareOneDeadline(t *testing.T) {
	const timeout = time.Second
	start := time.Now()
	result := snapshotRun{
		configs: []string{gadgetsName}, forbidden: gadgets, timeout: timeout,
		served: func(ctx context.Context, gv schema.GroupVersion) (map[string]string, error) {
			time.Sleep(700 * time.Millisecond)
			return serve(gadgets)(ctx, gv)
		},
	}.run(t)

	assert.Less(t, time.Since(start), 1500*time.Millisecond)
	assert.Equal(t, []string{gadgetsName}, result.Missing)
}

func TestSnapshot_StuckLookupIsBoundByTheDeadline(t *testing.T) {
	result := snapshotRun{
		configs: []string{widgetsName}, timeout: 100 * time.Millisecond,
		served: func(ctx context.Context, _ schema.GroupVersion) (map[string]string, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}.run(t)
	assert.Equal(t, SnapshotResult{Missing: []string{widgetsName}, Cause: context.DeadlineExceeded}, result)
}

func TestSnapshot_WriteFailure(t *testing.T) {
	result := snapshotRun{
		configs: []string{widgetsName, gadgetsName}, objects: 3,
		emit: func(res model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
			if res.Name == "w1" {
				return errors.New("disk full")
			}
			return nil
		},
	}.run(t)
	assert.Equal(t, SnapshotResult{Loaded: 2, WriteFailed: []string{widgetsName}}, result)
}

func TestSnapshot_UnreadableObjectIsAWriteFailure(t *testing.T) {
	ri, _ := newTestRegisterInformer(t)
	ri.snapshot = NewSnapshot(time.Second, nil, serve(), nil)
	ri.GetEventHandlers().AddFunc("not an object")
	ri.snapshot.Finish()
	assert.Equal(t, []string{testPodsPipelineName}, ri.snapshot.Result().WriteFailed)
}

func newLoadedSnapshot(interrupt func()) *Snapshot {
	snapshot := NewSnapshot(50*time.Millisecond, nil, serve(), interrupt)
	snapshot.track(widgetsName, syncedRegistration{}, nil)
	return snapshot
}

type syncedRegistration struct {
	cache.ResourceEventHandlerRegistration
}

func (syncedRegistration) HasSynced() bool { return true }

func TestSnapshot_FinishTwice(t *testing.T) {
	snapshot := newLoadedSnapshot(nil)
	snapshot.Finish()
	snapshot.track(gadgetsName, nil, errors.New("late"))
	assert.NotPanics(t, snapshot.Finish)
	assert.Equal(t, SnapshotResult{Complete: true, Loaded: 1}, snapshot.Result())
}

// Informers keep writing until they are stopped, which is after Finish.
func TestSnapshot_WriteFailureAfterFinishCounts(t *testing.T) {
	snapshot := newLoadedSnapshot(nil)
	snapshot.Finish()
	require.True(t, snapshot.Result().Complete)
	require.Error(t, snapshot.write(widgetsName, func() error { return errors.New("disk full") }))
	assert.Equal(t, SnapshotResult{Loaded: 1, WriteFailed: []string{widgetsName}}, snapshot.Result())
}

func TestSnapshot_DeadlineInterruptsABlockedWrite(t *testing.T) {
	interrupted := make(chan struct{})
	snapshot := newLoadedSnapshot(func() { close(interrupted) })
	snapshot.Begin(nil)
	err := snapshot.write(widgetsName, func() error {
		assert.Equal(t, []string{widgetsName}, snapshot.Result().WriteFailed, "a write in progress is not done")
		select {
		case <-interrupted:
			return errors.New("interrupted")
		case <-time.After(3 * time.Second):
			return nil
		}
	})
	require.Error(t, err)
	snapshot.Finish()
	assert.Equal(t, SnapshotResult{Loaded: 1, WriteFailed: []string{widgetsName}}, snapshot.Result())
}

func TestSnapshot_StoppedBeforeCompletion(t *testing.T) {
	result := snapshotRun{configs: []string{gadgetsName}, forbidden: gadgets, stopped: true}.run(t)
	assert.Equal(t, SnapshotResult{Missing: []string{gadgetsName}, Cause: context.Canceled}, result)
}

func TestSnapshot_InterruptedRunIsNotComplete(t *testing.T) {
	result := snapshotRun{configs: []string{widgetsName}, objects: 1, interrupt: true}.run(t)
	assert.Equal(t, SnapshotResult{Loaded: 1, Cause: context.Canceled}, result)
}

func TestSnapshot_UnreachableAPIServerIsAnError(t *testing.T) {
	result := snapshotRun{
		configs: []string{widgetsName, othersName},
		served: func(context.Context, schema.GroupVersion) (map[string]string, error) {
			return nil, errors.New("connection refused")
		},
	}.run(t)
	require.ErrorContains(t, result.Err, "connection refused")
	assert.False(t, result.Complete)
}

func TestSnapshot_UnfinishedRunIsNotComplete(t *testing.T) {
	assert.False(t, NewSnapshot(time.Second, nil, serve(), nil).Result().Complete)
}

// Continuous mode passes a nil Snapshot everywhere and keeps its own timeout.
func TestSnapshot_NilChangesNothing(t *testing.T) {
	var snapshot *Snapshot
	configs := map[string]internalconfig.PipelineConfigs{"custom": {{Name: othersName}}}
	assert.Equal(t, configs, snapshot.Admit(configs, nil))
	assert.Nil(t, snapshot.Done())
	assert.NotPanics(t, func() {
		snapshot.Begin(nil)
		snapshot.track(widgetsName, nil, nil)
		snapshot.recordWriteFailure(widgetsName)
		snapshot.Fail(errors.New("ignored"))
		snapshot.Finish()
		assert.Equal(t, SnapshotResult{}, snapshot.Result())
		assert.NoError(t, snapshot.write(widgetsName, func() error { return nil }))
	})

	stages := New(nil, nil, nil, nil, nil, "", internalconfig.OutputFiltrationContainer{}).Stages
	step, ok := stages[len(stages)-1].Steps[0].(*StartInformers)
	require.True(t, ok)
	assert.Nil(t, step.snapshot)
	assert.Equal(t, 2*time.Minute, step.timeout)
}
