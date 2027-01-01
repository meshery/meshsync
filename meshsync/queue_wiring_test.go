package meshsync

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	configprovider "github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/channels"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const (
	queueTestResourceName = "configmaps"
	queueTestPipelineName = "configmaps.v1."
	queueTestKind         = "ConfigMap"
	queueTestListKind     = "ConfigMapList"
	queueTestNamespace    = "default"
	queueTestSubject      = "meshery.meshsync.core"
)

var queueTestGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: queueTestResourceName}

func newQueueTestResource(name, rv string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "", Version: "v1", Kind: queueTestKind})
	u.SetNamespace(queueTestNamespace)
	u.SetName(name)
	u.SetResourceVersion(rv)
	return u
}

func newQueueTestClient(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{queueTestGVR: queueTestListKind},
		objs...,
	)
}

func newQueueWiringTestHandler(
	t *testing.T,
	client *dynamicfake.FakeDynamicClient,
	emit func(model.DiscoveredResource, broker.EventType, internalconfig.PipelineConfig) error,
) (*Handler, chan struct{}, channels.ReSyncChannel) {
	t.Helper()

	log, err := logger.New("meshsync-queue-test", logger.Options{
		Format:   logger.JsonLogFormat,
		LogLevel: int(logrus.ErrorLevel),
	})
	require.NoError(t, err)

	cfg, err := configprovider.NewInMem(configprovider.Options{})
	require.NoError(t, err)
	err = cfg.SetObject(internalconfig.ResourcesKey, map[string]internalconfig.PipelineConfigs{
		internalconfig.LocalResourceKey: {
			{
				Name:      queueTestPipelineName,
				PublishTo: queueTestSubject,
				Events:    []string{string(broker.Add), string(broker.Update), string(broker.Delete)},
			},
		},
	})
	require.NoError(t, err)

	stopCh := make(chan struct{})
	resyncCh := make(channels.ReSyncChannel, 1)
	inf := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)

	h := &Handler{
		Config:           cfg,
		Log:              log,
		Broker:           &noopBroker{},
		emit:             emit,
		informer:         inf,
		clusterID:        "test-cluster",
		DebounceDuration: 10 * time.Millisecond,
		QueueConfig: output.QueueConfig{
			WorkerCount:  2,
			QueueSize:    64,
			DrainTimeout: time.Second,
		},
		channelPool: map[string]channels.GenericChannel{
			channels.Stop:   channels.StopChannel(stopCh),
			channels.ReSync: resyncCh,
		},
		sessions:      make(map[string]channels.StopChannel),
		tier3Managers: make(map[string]*tier3Pipeline),
	}
	return h, stopCh, resyncCh
}

func TestStartDiscovery_WiresQueuingWriterAndDecouplesSlowDownstream(t *testing.T) {
	defer goleak.VerifyNone(t)

	client := newQueueTestClient(newQueueTestResource("web-0", "1"))

	firstBlocked := make(chan struct{})
	releaseDownstream := make(chan struct{})
	var blockOnce sync.Once

	var mu sync.Mutex
	var delivered []string

	emit := func(res model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
		blockOnce.Do(func() {
			close(firstBlocked)
			<-releaseDownstream
		})
		if res.Kubernetes != nil && res.Kubernetes.KubernetesResourceMeta != nil {
			mu.Lock()
			delivered = append(delivered, res.Kubernetes.KubernetesResourceMeta.ResourceVersion)
			mu.Unlock()
		}
		return nil
	}

	h, stopCh, _ := newQueueWiringTestHandler(t, client, emit)
	h.QueueConfig.WorkerCount = 1

	// Start discovery with a blocked downstream writer: startDiscovery must finish
	// cache sync without stalling on downstream I/O, and activeEmit must return the queued EmitFunc.
	h.startDiscovery(stopCh)

	h.lifecycleMu.Lock()
	qw := h.currentQueue
	h.lifecycleMu.Unlock()
	require.NotNil(t, qw, "startDiscovery must wrap h.emit in a QueuingWriter")
	active, _ := h.activeEmit()
	assert.NotNil(t, active)

	select {
	case <-firstBlocked:
	case <-time.After(time.Second):
		t.Fatal("expected initial Add to reach downstream worker")
	}

	// Drive rapid updates while the worker is blocked on the initial Add.
	for _, rv := range []string{"2", "3", "4"} {
		_, err := client.Resource(queueTestGVR).Namespace(queueTestNamespace).Update(
			context.Background(),
			newQueueTestResource("web-0", rv),
			metav1.UpdateOptions{},
		)
		require.NoError(t, err)
	}

	close(releaseDownstream)

	// Wait until rv="4" has actually flowed through QueuingWriter to the downstream writer
	// before stopping informers (checking only the informer store races listener distribution).
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(delivered) > 0 && delivered[len(delivered)-1] == "4"
	}, 2*time.Second, 5*time.Millisecond)

	// Closing stopCh + ShutdownInformer must stop informers and synchronously drain queued writes.
	close(stopCh)
	h.ShutdownInformer()

	h.lifecycleMu.Lock()
	assert.Nil(t, h.currentQueue)
	h.lifecycleMu.Unlock()

	mu.Lock()
	got := append([]string(nil), delivered...)
	mu.Unlock()
	require.NotEmpty(t, got)
	assert.Equal(t, "4", got[len(got)-1], "final drained event must carry the latest resourceVersion")
}

func TestRestartDiscovery_RotatesAndDrainsQueuePerRun(t *testing.T) {
	defer goleak.VerifyNone(t)

	client := newQueueTestClient(newQueueTestResource("api-0", "10"))

	var addCount atomic.Int32
	emit := func(_ model.DiscoveredResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
		if evtype == broker.Add {
			addCount.Add(1)
		}
		return nil
	}

	h, stopCh, resyncCh := newQueueWiringTestHandler(t, client, emit)
	h.InformerUpdater = func() error {
		h.lifecycleMu.Lock()
		defer h.lifecycleMu.Unlock()
		if h.informer != nil {
			h.informer.Shutdown()
		}
		h.informer = dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
		return nil
	}

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		h.Run()
	}()

	var stopOnce sync.Once
	stopRun := func() {
		stopOnce.Do(func() { close(stopCh) })
	}
	defer func() {
		stopRun()
		<-runDone
	}()

	// Wait for Run 1 to start its queue and publish the initial Add.
	require.Eventually(t, func() bool {
		return addCount.Load() >= 1
	}, 5*time.Second, 10*time.Millisecond)

	h.lifecycleMu.Lock()
	q1 := h.currentQueue
	h.lifecycleMu.Unlock()
	require.NotNil(t, q1)

	// Trigger an explicit ReSync: Run 1's queue must drain and Run 2 must create a fresh queue
	// that re-fires Add for api-0 from the newly built informer factory.
	resyncCh <- struct{}{}

	require.Eventually(t, func() bool {
		h.lifecycleMu.Lock()
		q2 := h.currentQueue
		h.lifecycleMu.Unlock()
		return q2 != nil && q2 != q1 && addCount.Load() >= 2
	}, 8*time.Second, 20*time.Millisecond)

	// Closing stopCh must drain Run 2's queue synchronously before Run returns (verified by goleak).
	// Allow headroom for myntra/pipeline's 5s internal DrainTimeout on Run 2.
	stopRun()
	select {
	case <-runDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Handler.Run did not exit promptly after stopCh closed")
	}

	h.lifecycleMu.Lock()
	assert.Nil(t, h.currentQueue)
	h.lifecycleMu.Unlock()
}

func TestStartDiscovery_DisableQueueBypassesQueuingWriter(t *testing.T) {
	defer goleak.VerifyNone(t)

	client := newQueueTestClient(newQueueTestResource("direct-0", "1"))

	var seen atomic.Int32
	emit := func(_ model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
		seen.Add(1)
		return nil
	}

	h, stopCh, _ := newQueueWiringTestHandler(t, client, emit)
	h.DisableQueue = true

	// With DisableQueue=true, startDiscovery must bypass QueuingWriter and leave currentQueue nil.
	h.startDiscovery(stopCh)
	defer func() {
		close(stopCh)
		h.ShutdownInformer()
	}()

	h.lifecycleMu.Lock()
	assert.Nil(t, h.currentQueue)
	h.lifecycleMu.Unlock()

	require.Eventually(t, func() bool {
		return seen.Load() == 1
	}, time.Second, 5*time.Millisecond)
}

func waitClosed(t *testing.T, ch <-chan struct{}, timeout time.Duration, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatal(msg)
	}
}

func newDiscoveredTestResource(clusterID, name string) model.DiscoveredResource {
	return model.NewKubernetesDiscoveredResource(model.KubernetesResource{
		APIVersion:             "v1",
		Kind:                   queueTestKind,
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{Namespace: queueTestNamespace, Name: name},
	}, clusterID)
}

func TestPrepareRunEmit_ActiveEmitUsesNewQueueWhilePreviousDrains(t *testing.T) {
	defer goleak.VerifyNone(t)

	q1Blocked := make(chan struct{})
	releaseQ1 := make(chan struct{})
	q2Started := make(chan struct{})
	releaseQ2 := make(chan struct{})
	q2Delivered := make(chan struct{})

	emit := func(res model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
		if res.Kubernetes == nil || res.Kubernetes.KubernetesResourceMeta == nil {
			return nil
		}
		switch res.Kubernetes.KubernetesResourceMeta.Name {
		case "first-run":
			close(q1Blocked)
			<-releaseQ1
		case "second-run":
			close(q2Started)
			<-releaseQ2
			close(q2Delivered)
		}
		return nil
	}

	client := newQueueTestClient()
	h, _, _ := newQueueWiringTestHandler(t, client, emit)
	h.QueueConfig = output.QueueConfig{
		WorkerCount:  1,
		QueueSize:    16,
		DrainTimeout: 2 * time.Second,
	}
	defer h.drainCurrentQueue()

	cfg := internalconfig.PipelineConfig{Name: queueTestPipelineName, PublishTo: queueTestSubject}

	// Start Run 1's queue and block its worker inside downstream emit so Q1.Shutdown(true) stalls.
	emit1, _ := h.prepareRunEmit()
	h.lifecycleMu.Lock()
	q1 := h.currentQueue
	h.lifecycleMu.Unlock()
	require.NotNil(t, q1)

	require.NoError(t, emit1(newDiscoveredTestResource(h.clusterID, "first-run"), broker.Add, cfg))
	<-q1Blocked

	// Rotate to Run 2 in the background: prepareRunEmit must install Q2 BEFORE draining Q1.
	rotateDone := make(chan struct{})
	go func() {
		defer close(rotateDone)
		h.prepareRunEmit()
	}()

	require.Eventually(t, func() bool {
		h.lifecycleMu.Lock()
		cur := h.currentQueue
		h.lifecycleMu.Unlock()
		return cur != nil && cur != q1
	}, time.Second, time.Millisecond)

	// While Q1 is still blocked draining, activeEmit() must return Q2's queued EmitFunc (non-blocking)
	// rather than falling back to the raw synchronous h.emit (which would block on releaseQ2).
	active, _ := h.activeEmit()
	require.NoError(t, active(newDiscoveredTestResource(h.clusterID, "second-run"), broker.Add, cfg))
	waitClosed(t, q2Started, time.Second, "expected Q2 worker to pick up event emitted via activeEmit() during Q1 drain")

	// Confirm prepareRunEmit is still waiting on Q1's drain, then release both queues cleanly.
	select {
	case <-rotateDone:
		t.Fatal("prepareRunEmit returned before previous queue finished draining")
	default:
	}

	close(releaseQ1)
	waitClosed(t, rotateDone, 2*time.Second, "prepareRunEmit did not finish after Q1 unblocked")

	close(releaseQ2)
	waitClosed(t, q2Delivered, time.Second, "timed out waiting for Q2 event delivery")
}

type wiringDropMetrics struct{ drops atomic.Int32 }

func (*wiringDropMetrics) SetDepth(int)                      {}
func (*wiringDropMetrics) IncAdds()                          {}
func (*wiringDropMetrics) ObserveLatency(time.Duration)      {}
func (*wiringDropMetrics) ObserveWorkDuration(time.Duration) {}
func (*wiringDropMetrics) IncRetries()                       {}
func (m *wiringDropMetrics) IncDrops(reason string) {
	if reason == output.DropReasonQueueFull {
		m.drops.Add(1)
	}
}

func TestFilteredDeleteThroughDiscovery(t *testing.T) {
	for _, path := range []string{"standard", "tier3"} {
		t.Run(path, func(t *testing.T) {
			client := newQueueTestClient(newQueueTestResource("blocker", "1"))
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			freed := make(chan struct{})
			var delivered atomic.Value
			var deletes atomic.Int32
			h, stop, _ := newQueueWiringTestHandler(t, client, func(res model.DiscoveredResource, event broker.EventType, _ internalconfig.PipelineConfig) error {
				if event == broker.Delete {
					deletes.Add(1)
				}
				switch res.Kubernetes.KubernetesResourceMeta.Name {
				case "blocker":
					close(started)
					<-release
				case "filler":
					close(freed)
				case "target":
					delivered.Store(event)
				}
				return nil
			})
			defer func() { unblock(); close(stop); h.ShutdownInformer() }()
			metrics := &wiringDropMetrics{}
			h.QueueConfig = output.QueueConfig{WorkerCount: 1, QueueSize: 1, Metrics: metrics}
			configs, err := h.loadPipelineConfigs()
			require.NoError(t, err)
			cfg := &configs[internalconfig.LocalResourceKey][0]
			cfg.Events = []string{string(broker.Add), string(broker.Update)}
			if path == "standard" {
				require.NoError(t, h.Config.SetObject(internalconfig.ResourcesKey, configs))
				h.startDiscovery(stop)
			} else {
				h.prepareRunEmit()
				h.runTier3Pipeline("test", configs, stop)
			}
			waitClosed(t, started, 2*time.Second, "worker did not start")
			resources := client.Resource(queueTestGVR).Namespace(queueTestNamespace)
			target := newQueueTestResource("target", "1")
			target.SetUID("target-uid")
			ctx := context.Background()
			_, err = resources.Create(ctx, newQueueTestResource("filler", "1"), metav1.CreateOptions{})
			require.NoError(t, err)
			_, err = resources.Create(ctx, target, metav1.CreateOptions{})
			require.NoError(t, err)
			require.Eventually(t, func() bool { return metrics.drops.Load() == 1 }, 2*time.Second, time.Millisecond)
			require.NoError(t, resources.Delete(ctx, "target", metav1.DeleteOptions{}))
			// The same informer delivers this Add after processing the filtered Delete.
			_, err = resources.Create(ctx, newQueueTestResource("barrier", "1"), metav1.CreateOptions{})
			require.NoError(t, err)
			require.Eventually(t, func() bool { return metrics.drops.Load() == 2 }, 2*time.Second, time.Millisecond)
			unblock()
			waitClosed(t, freed, 2*time.Second, "pending slot did not clear")
			// A stale marker would promote this Update to Add.
			emit, _ := h.activeEmit()
			probe := model.NewKubernetesDiscoveredResource(model.ParseList(*target, broker.Update, h.clusterID), h.clusterID)
			require.NoError(t, emit(probe, broker.Update, *cfg))
			require.Eventually(t, func() bool { return delivered.Load() != nil }, 2*time.Second, time.Millisecond)
			require.Equal(t, broker.Update, delivered.Load())
			require.Zero(t, deletes.Load())
		})
	}
}
