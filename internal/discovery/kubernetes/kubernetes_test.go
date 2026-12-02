package kubernetes

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	configprovider "github.com/meshery/meshkit/config/provider"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

var podsGVR = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

func newPod(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":            name,
				"namespace":       "default",
				"uid":             name + "-uid",
				"resourceVersion": "1",
				"labels":          map[string]interface{}{"app": name},
			},
		},
	}
}

// recordingEmit collects every DiscoveredResource handed to it.
type recordingEmit struct {
	mu        sync.Mutex
	resources []model.DiscoveredResource
	events    []broker.EventType
}

func (r *recordingEmit) emit(res model.DiscoveredResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resources = append(r.resources, res)
	r.events = append(r.events, evtype)
	return nil
}

func (r *recordingEmit) snapshot() ([]model.DiscoveredResource, []broker.EventType) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]model.DiscoveredResource(nil), r.resources...), append([]broker.EventType(nil), r.events...)
}

func newTestDiscoverer(t *testing.T, objects ...runtime.Object) (*Discoverer, channels.StopChannel) {
	t.Helper()

	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	require.NoError(t, err)
	require.NoError(t, cfg.SetObject(internalconfig.ResourcesKey, map[string]internalconfig.PipelineConfigs{
		internalconfig.GlobalResourceKey: {{
			Name:      "pods.v1.",
			PublishTo: "meshery.meshsync.core",
			Events:    []string{string(broker.Add), string(broker.Update), string(broker.Delete)},
		}},
	}))

	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podsGVR: "PodList"},
		objects...,
	)

	stopCh := channels.NewStopChannel()
	d, err := New(Options{
		Config:     cfg,
		KubeClient: &mesherykube.Client{DynamicKubeClient: dynamicClient},
		Log:        log,
		ChannelPool: map[string]channels.GenericChannel{
			channels.Stop:   stopCh,
			channels.ReSync: channels.NewReSyncChannel(),
		},
	})
	require.NoError(t, err)
	return d, stopCh
}

func TestDiscovererIdentity(t *testing.T) {
	d, _ := newTestDiscoverer(t)

	assert.Equal(t, model.PlatformKubernetes, d.Platform())

	// No typed Kubernetes client: the legacy cluster ID remains empty.
	scopeID, err := d.ScopeID(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "", scopeID)
}

func TestDiscoverIsNotSupported(t *testing.T) {
	d, _ := newTestDiscoverer(t)

	err := d.Discover(context.Background(), func(model.DiscoveredResource, broker.EventType, internalconfig.PipelineConfig) error {
		t.Fatal("Discover must not emit")
		return nil
	})

	require.Error(t, err)
	assert.Equal(t, discovery.ErrDiscoverNotSupportedCode, meshkiterrors.GetCode(err))
}

// TestWatchEmitsUnchangedKubernetesPayload is the Phase 0 regression guard: the
// Kubernetes Discoverer must emit, for every informer event, exactly the
// KubernetesResource that model.ParseList produced before the Discoverer
// existed, wrapped in an envelope whose ScopeID matches its cluster_id.
func TestWatchEmitsUnchangedKubernetesPayload(t *testing.T) {
	pod := newPod("web")
	d, stopCh := newTestDiscoverer(t, pod)
	rec := &recordingEmit{}

	watchDone := make(chan error, 1)
	go func() { watchDone <- d.Watch(context.Background(), stopCh, rec.emit) }()

	require.Eventually(t, func() bool {
		res, _ := rec.snapshot()
		return len(res) == 1
	}, 5*time.Second, 10*time.Millisecond, "initial list must emit the existing pod")

	resources, events := rec.snapshot()
	assert.Equal(t, broker.Add, events[0])

	got := resources[0]
	assert.Equal(t, model.PlatformKubernetes, got.Platform)
	assert.Equal(t, "Pod", got.Kind)
	assert.Equal(t, "web", got.Name)
	assert.Equal(t, map[string]string{"app": "web"}, got.Labels)
	require.NotNil(t, got.Kubernetes)
	assert.Equal(t, got.ScopeID, got.Kubernetes.ClusterID)

	want := model.ParseList(*pod, broker.Add, "")
	assert.Equal(t, want, *got.Kubernetes, "Kubernetes payload must match the pre-refactor ParseList output")

	// Against the fake dynamic client, Handler.Run's existing teardown completes
	// about 5s after discovery starts (the same on master without the
	// Discoverer), so allow well beyond that before calling it a hang.
	close(stopCh)
	select {
	case err := <-watchDone:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("Watch did not return after the Stop channel closed")
	}

	// Shutdown after Watch has returned must be safe, and safe to repeat.
	d.Shutdown()
	d.Shutdown()
}

// TestWatchHonoursDistinctStopChannel pins the Discoverer.Watch contract: Watch
// stops when the stopCh it was given closes, even when that is not the channel
// pool's Stop channel, and it never closes the pool channel itself (its owner
// still closes it, so a double close would panic).
func TestWatchHonoursDistinctStopChannel(t *testing.T) {
	d, poolStop := newTestDiscoverer(t, newPod("web"))
	rec := &recordingEmit{}
	callerStop := make(chan struct{})

	watchDone := make(chan error, 1)
	go func() { watchDone <- d.Watch(context.Background(), callerStop, rec.emit) }()

	require.Eventually(t, func() bool {
		res, _ := rec.snapshot()
		return len(res) == 1
	}, 5*time.Second, 10*time.Millisecond, "initial list must emit the existing pod")

	close(callerStop)
	select {
	case err := <-watchDone:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("Watch did not return after its own stop channel closed")
	}

	select {
	case <-poolStop:
		t.Fatal("Watch closed the channel pool's Stop channel")
	default:
	}
	// The pool channel's owner can still close it exactly once.
	close(poolStop)
	d.Shutdown()
}

type blockingUnsubscribeBroker struct {
	broker.Handler
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (b *blockingUnsubscribeBroker) Unsubscribe(subject string) error {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return b.Handler.Unsubscribe(subject)
}

func TestWatchWaitsForRequestListenerUnsubscribeBeforeReturning(t *testing.T) {
	chBroker := channel.NewChannelBrokerHandler()
	gate := &blockingUnsubscribeBroker{
		Handler: chBroker,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}

	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	require.NoError(t, err)
	require.NoError(t, cfg.SetObject(internalconfig.ResourcesKey, map[string]internalconfig.PipelineConfigs{
		internalconfig.GlobalResourceKey: {{
			Name:      "pods.v1.",
			PublishTo: "meshery.meshsync.core",
			Events:    []string{string(broker.Add)},
		}},
	}))
	require.NoError(t, cfg.SetObject(internalconfig.ListenersKey, map[string]internalconfig.ListenerConfig{
		internalconfig.RequestStream: {
			ConnectionName: "meshsync-request-test",
			SubscribeTo:    "meshery.meshsync.request.watch-test",
		},
	}))

	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podsGVR: "PodList"},
		newPod("web"),
	)

	stopCh := channels.NewStopChannel()
	d, err := New(Options{
		Config:           cfg,
		KubeClient:       &mesherykube.Client{DynamicKubeClient: dynamicClient},
		Log:              log,
		Broker:           gate,
		ListenToRequests: true,
		ChannelPool: map[string]channels.GenericChannel{
			channels.Stop:   stopCh,
			channels.ReSync: channels.NewReSyncChannel(),
		},
	})
	require.NoError(t, err)

	rec := &recordingEmit{}
	watchDone := make(chan error, 1)
	go func() { watchDone <- d.Watch(context.Background(), stopCh, rec.emit) }()

	require.Eventually(t, func() bool {
		return !chBroker.IsEmpty()
	}, 5*time.Second, 10*time.Millisecond, "ListenToRequests must subscribe on broker")

	close(stopCh)

	select {
	case <-gate.started:
	case <-time.After(20 * time.Second):
		t.Fatal("ListenToRequests did not invoke Unsubscribe after stopCh closed")
	}

	shutdownDone := make(chan struct{})
	go func() {
		d.Shutdown()
		close(shutdownDone)
	}()

	// Both Shutdown and Watch must stay blocked until ListenToRequests finishes
	// Unsubscribe so a subsequent Run cannot subscribe on a shared broker before
	// the old listener cleans up.
	select {
	case <-shutdownDone:
		t.Fatal("Shutdown returned before ListenToRequests finished Unsubscribe")
	case err := <-watchDone:
		t.Fatalf("Watch returned (err=%v) before ListenToRequests finished Unsubscribe", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(gate.release)

	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return after Unsubscribe completed")
	}

	assert.True(t, chBroker.IsEmpty(), "broker must have no active subscriptions once Shutdown returns")

	select {
	case err := <-watchDone:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("Watch did not return after Unsubscribe completed")
	}
}

type blockingStopWatch struct {
	watch.Interface
	stopOnce    sync.Once
	stopStarted chan struct{}
	release     chan struct{}
}

func (w *blockingStopWatch) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopStarted)
		<-w.release
	})
	w.Interface.Stop()
}

func awaitSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatal(msg)
	}
}

func TestWatchWaitsForWatchCRDsBeforeReturning(t *testing.T) {
	defer goleak.VerifyNone(
		t,
		goleak.IgnoreCurrent(),
		goleak.IgnoreTopFunction("github.com/myntra/pipeline.(*buffer).drainBuffer"),
	)

	log, err := logger.New("test", logger.Options{Format: logger.SyslogLogFormat})
	require.NoError(t, err)
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	require.NoError(t, err)
	require.NoError(t, cfg.SetObject(internalconfig.ResourcesKey, map[string]internalconfig.PipelineConfig{}))

	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	watchStarted := make(chan struct{})
	var watchStartedOnce sync.Once
	crdWatch := &blockingStopWatch{
		Interface:   watch.NewFake(),
		stopStarted: make(chan struct{}),
		release:     make(chan struct{}),
	}
	dynamicClient.PrependWatchReactor("customresourcedefinitions", func(_ k8stesting.Action) (bool, watch.Interface, error) {
		watchStartedOnce.Do(func() { close(watchStarted) })
		return true, crdWatch, nil
	})

	chBroker := channel.NewChannelBrokerHandler()
	stopCh := channels.NewStopChannel()

	d, err := New(Options{
		Config:     cfg,
		KubeClient: &mesherykube.Client{DynamicKubeClient: dynamicClient},
		Log:        log,
		Broker:     chBroker,
		WatchCRDs:  true,
		ChannelPool: map[string]channels.GenericChannel{
			channels.Stop:   stopCh,
			channels.ReSync: channels.NewReSyncChannel(),
		},
	})
	require.NoError(t, err)

	rec := &recordingEmit{}
	watchDone := make(chan error, 1)
	go func() { watchDone <- d.Watch(context.Background(), stopCh, rec.emit) }()

	awaitSignal(t, watchStarted, 5*time.Second, "WatchCRDs did not start watching customresourcedefinitions")

	close(stopCh)

	awaitSignal(t, crdWatch.stopStarted, 20*time.Second, "WatchCRDs did not stop watcher after stopCh closed")

	shutdownDone := make(chan struct{})
	go func() {
		d.Shutdown()
		close(shutdownDone)
	}()

	select {
	case <-shutdownDone:
		t.Fatal("Shutdown returned before WatchCRDs exited")
	case err := <-watchDone:
		t.Fatalf("Watch returned (err=%v) before WatchCRDs exited", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(crdWatch.release)

	awaitSignal(t, shutdownDone, 5*time.Second, "Shutdown did not return after WatchCRDs exited")

	// Shutdown is documented as safe to call repeatedly.
	secondShutdownDone := make(chan struct{})
	go func() {
		d.Shutdown()
		close(secondShutdownDone)
	}()
	awaitSignal(t, secondShutdownDone, 5*time.Second, "second Shutdown call blocked")

	select {
	case err := <-watchDone:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("Watch did not return after WatchCRDs exited")
	}
}
