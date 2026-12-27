package meshsync

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

const deletedBack = "DELETED back"

// eventRecorder records "<event> <name>" for every emitted resource.
type eventRecorder struct {
	mu     sync.Mutex
	events []string
	hook   func(event string)
	fail   func(event string) bool
}

func (r *eventRecorder) emit(res model.DiscoveredResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
	event := string(evtype) + " " + res.Name
	if r.fail != nil && r.fail(event) {
		return errors.New("publish failed")
	}
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
	if r.hook != nil {
		r.hook(event)
	}
	return nil
}

func (r *eventRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

func (r *eventRecorder) count(event string) int {
	n := 0
	for _, e := range r.all() {
		if e == event {
			n++
		}
	}
	return n
}

func (r *eventRecorder) waitFor(t *testing.T, event string, times int) {
	t.Helper()
	require.Eventually(t, func() bool { return r.count(event) >= times },
		8*time.Second, 5*time.Millisecond, "want %d x %q, got %v", times, event, r.all())
}

// runResync runs a Handler, calls whileDown between the shutdown of the old
// informers and the start of the new ones, and returns once "api" was listed
// again and discovery has settled.
func runResync(
	t *testing.T,
	client *dynamicfake.FakeDynamicClient,
	configure func(h *Handler),
	whileDown func(),
) *eventRecorder {
	t.Helper()
	rec := &eventRecorder{}
	h, stopCh, resyncCh := newQueueWiringTestHandler(t, client, rec.emit)
	if configure != nil {
		configure(h)
	}
	h.InformerUpdater = func() error {
		h.lifecycleMu.Lock()
		defer h.lifecycleMu.Unlock()
		h.informer.Shutdown()
		whileDown()
		h.informer = dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
		return nil
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		h.Run()
	}()

	rec.waitFor(t, "ADDED api", 1)
	require.Eventually(t, func() bool {
		h.storesMu.RLock()
		defer h.storesMu.RUnlock()
		return h.stores != nil
	}, 5*time.Second, 5*time.Millisecond)

	resyncCh <- struct{}{}
	rec.waitFor(t, "ADDED api", 2)

	// Let the new discovery run finish, because a stopped run publishes no
	// missed deletes. Stopping then drains the queue, so nothing is still on its
	// way when the events are checked.
	h.discoveryWg.Wait()
	close(stopCh)
	<-runDone
	return rec
}

func deleteConfigMap(t *testing.T, client *dynamicfake.FakeDynamicClient, name string) {
	t.Helper()
	require.NoError(t, client.Resource(queueTestGVR).Namespace(queueTestNamespace).
		Delete(context.Background(), name, metav1.DeleteOptions{}))
}

func TestResync_PublishesDeletesThatHappenedWhileInformersWereDown(t *testing.T) {
	defer goleak.VerifyNone(t)

	client := newQueueTestClient(newQueueTestResource("api", "1"), newQueueTestResource("gone", "1"))
	rec := runResync(t, client, nil, func() { deleteConfigMap(t, client, "gone") })

	assert.Equal(t, 1, rec.count("DELETED gone"), "events: %v", rec.all())
	assert.Zero(t, rec.count("DELETED api"), "events: %v", rec.all())
}

func TestResync_RecreatedResourceIsNotReportedAsDeleted(t *testing.T) {
	defer goleak.VerifyNone(t)

	client := newQueueTestClient(newQueueTestResource("api", "1"), newQueueTestResource("recreated", "1"))
	rec := runResync(t, client, nil, func() {
		deleteConfigMap(t, client, "recreated")
		_, err := client.Resource(queueTestGVR).Namespace(queueTestNamespace).
			Create(context.Background(), newQueueTestResource("recreated", "2"), metav1.CreateOptions{})
		require.NoError(t, err)
	})

	assert.Zero(t, rec.count("DELETED recreated"), "events: %v", rec.all())
}

func TestResync_MissedDeletesHonorEventAndNamespaceFilters(t *testing.T) {
	tests := map[string]func(h *Handler){
		"DELETED is not configured": func(h *Handler) {
			require.NoError(t, h.Config.SetObject(internalconfig.ResourcesKey, map[string]internalconfig.PipelineConfigs{
				internalconfig.LocalResourceKey: {{
					Name:      queueTestPipelineName,
					PublishTo: queueTestSubject,
					Events:    []string{string(broker.Add)},
				}},
			}))
		},
		"namespace is filtered out": func(h *Handler) {
			h.outputFiltration.NamespaceSet = internalconfig.NewOutputNamespaceSet(queueTestNamespace)
		},
	}
	for name, configure := range tests {
		t.Run(name, func(t *testing.T) {
			defer goleak.VerifyNone(t)

			gone := newQueueTestResource("gone", "1")
			if name == "namespace is filtered out" {
				gone.SetNamespace("other")
			}
			client := newQueueTestClient(newQueueTestResource("api", "1"), gone)
			rec := runResync(t, client, configure, func() {
				require.NoError(t, client.Resource(queueTestGVR).Namespace(gone.GetNamespace()).
					Delete(context.Background(), "gone", metav1.DeleteOptions{}))
			})

			assert.Zero(t, rec.count("DELETED gone"), "events: %v", rec.all())
		})
	}
}

func newMissedDeletesHandler(t *testing.T, rec *eventRecorder, names ...string) *Handler {
	t.Helper()
	h, _, _ := newQueueWiringTestHandler(t, newQueueTestClient(), rec.emit)
	previous := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for _, name := range names {
		require.NoError(t, previous.Add(newQueueTestResource(name, "1")))
	}
	h.stores = map[string]cache.Store{queueTestPipelineName: previous}
	return h
}

func queueTestPipelineConfigs() map[string]internalconfig.PipelineConfigs {
	return map[string]internalconfig.PipelineConfigs{
		internalconfig.LocalResourceKey: {{
			Name:      queueTestPipelineName,
			PublishTo: queueTestSubject,
			Events:    internalconfig.DefaultEvents,
		}},
	}
}

// A resource whose cache did not sync (or a run that was stopped) says nothing
// about what was deleted, so the comparison waits for a later run.
func TestPublishMissedDeletes_WaitsForASyncedRun(t *testing.T) {
	rec := &eventRecorder{}
	h := newMissedDeletesHandler(t, rec, "gone")
	h.rememberDiscovered()

	empty := cache.NewStore(cache.MetaNamespaceKeyFunc)
	stores := map[string]cache.Store{queueTestPipelineName: empty}
	synced := func(string) bool { return true }
	running := make(chan struct{})
	stopped := make(chan struct{})
	close(stopped)

	h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(), stores, func(string) bool { return false }, running)
	h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(), stores, synced, stopped)
	require.Empty(t, rec.all())

	// The unfinished run is replaced by another one before it was compared.
	h.stores = stores
	h.rememberDiscovered()
	h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(), stores, synced, running)
	h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(), stores, synced, running)
	assert.Equal(t, []string{"DELETED gone"}, rec.all())
}

func TestPublishMissedDeletes_ForgetsKindsNoLongerWatched(t *testing.T) {
	rec := &eventRecorder{}
	h := newMissedDeletesHandler(t, rec, "gone")
	h.rememberDiscovered()

	h.publishMissedDeletes(rec.emit, nil, map[string]cache.Store{}, func(string) bool { return true }, nil)
	assert.Empty(t, rec.all())
	assert.Empty(t, h.discovered)
}

// The resource comes back while its delete is being published. The informer may
// have published the new one first, so the last event must restore it.
func TestPublishMissedDeletes_RestoresResourceCreatedMeanwhile(t *testing.T) {
	rec := &eventRecorder{}
	h := newMissedDeletesHandler(t, rec, "back")
	h.rememberDiscovered()

	current := cache.NewStore(cache.MetaNamespaceKeyFunc)
	put := func(rv string) *unstructured.Unstructured {
		obj := newQueueTestResource("back", rv)
		require.NoError(t, current.Add(obj))
		return obj
	}
	var once sync.Once
	rec.hook = func(event string) {
		if event == deletedBack {
			put("2")
			return
		}
		once.Do(func() { put("3") })
	}

	h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(),
		map[string]cache.Store{queueTestPipelineName: current}, func(string) bool { return true }, nil)
	assert.Equal(t, []string{deletedBack, "ADDED back", "ADDED back"}, rec.all())
}

func TestPublishMissedDeletes_RetriesAfterAFailedPublish(t *testing.T) {
	rec := &eventRecorder{}
	failures := 1
	rec.fail = func(string) bool {
		failures--
		return failures >= 0
	}
	h := newMissedDeletesHandler(t, rec, "gone")
	h.rememberDiscovered()

	stores := map[string]cache.Store{queueTestPipelineName: cache.NewStore(cache.MetaNamespaceKeyFunc)}
	synced := func(string) bool { return true }

	h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(), stores, synced, nil)
	require.Empty(t, rec.all())

	h.stores = stores
	h.rememberDiscovered()
	h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(), stores, synced, nil)
	assert.Equal(t, []string{"DELETED gone"}, rec.all())
	assert.Empty(t, h.discovered)
}

// The resource changes on every event, so the cache never matches what was
// published last.
func TestPublishMissedDeletes_EndsForAResourceThatKeepsChanging(t *testing.T) {
	tests := map[string]struct {
		stopAfter int
		want      int
	}{
		"bounded":           {want: 1 + maxMissedDeleteRounds},
		"stopped meanwhile": {stopAfter: 2, want: 2},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			rec := &eventRecorder{}
			h := newMissedDeletesHandler(t, rec, "busy")
			h.rememberDiscovered()

			current := cache.NewStore(cache.MetaNamespaceKeyFunc)
			stopCh := make(chan struct{})
			rec.hook = func(string) {
				require.NoError(t, current.Add(newQueueTestResource("busy", "2")))
				if len(rec.all()) == tt.stopAfter {
					close(stopCh)
				}
			}

			h.publishMissedDeletes(rec.emit, queueTestPipelineConfigs(),
				map[string]cache.Store{queueTestPipelineName: current}, func(string) bool { return true }, stopCh)
			assert.Len(t, rec.all(), tt.want)
			assert.NotEmpty(t, h.discovered, "it is compared again after the next resync")
		})
	}
}

func TestPublishMissedDeletes_RestoresWithModifiedWhenAddedIsNotConfigured(t *testing.T) {
	rec := &eventRecorder{}
	h := newMissedDeletesHandler(t, rec, "back")
	h.rememberDiscovered()

	current := cache.NewStore(cache.MetaNamespaceKeyFunc)
	rec.hook = func(event string) {
		if event == deletedBack {
			require.NoError(t, current.Add(newQueueTestResource("back", "2")))
		}
	}
	configs := queueTestPipelineConfigs()
	configs[internalconfig.LocalResourceKey][0].Events = []string{string(broker.Update), string(broker.Delete)}

	h.publishMissedDeletes(rec.emit, configs,
		map[string]cache.Store{queueTestPipelineName: current}, func(string) bool { return true }, nil)
	assert.Equal(t, []string{deletedBack, "MODIFIED back"}, rec.all())
}
