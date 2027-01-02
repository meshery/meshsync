package output

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkitnats "github.com/meshery/meshkit/broker/nats"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	natsgo "github.com/nats-io/nats.go"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"k8s.io/client-go/util/workqueue"
)

type recordedWrite struct {
	obj    model.KubernetesResource
	evtype broker.EventType
	cfg    config.PipelineConfig
}

type fakeQueueDownstream struct {
	mu      sync.Mutex
	writes  []recordedWrite
	writeFn func(obj model.KubernetesResource, evtype broker.EventType, cfg config.PipelineConfig) error
}

func (f *fakeQueueDownstream) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	if f.writeFn != nil {
		if err := f.writeFn(obj, evtype, cfg); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.writes = append(f.writes, recordedWrite{obj: obj, evtype: evtype, cfg: cfg})
	f.mu.Unlock()
	return nil
}

func (f *fakeQueueDownstream) snapshot() []recordedWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedWrite, len(f.writes))
	copy(out, f.writes)
	return out
}

type recordingQueueMetrics struct {
	mu           sync.Mutex
	depths       []int
	adds         atomic.Int64
	retries      atomic.Int64
	dropsByCause map[string]int
}

func newRecordingQueueMetrics() *recordingQueueMetrics {
	return &recordingQueueMetrics{
		dropsByCause: make(map[string]int),
	}
}

func (m *recordingQueueMetrics) SetDepth(depth int) {
	m.mu.Lock()
	m.depths = append(m.depths, depth)
	m.mu.Unlock()
}

const (
	testQueueKindPod = "Pod"
	testQueueSubject = "meshery.meshsync.core"
)

func testQueuePipelineConfig() config.PipelineConfig {
	return config.PipelineConfig{Name: "pods.v1.", PublishTo: testQueueSubject}
}

func (m *recordingQueueMetrics) IncAdds()                          { m.adds.Add(1) }
func (m *recordingQueueMetrics) ObserveLatency(time.Duration)      {}
func (m *recordingQueueMetrics) ObserveWorkDuration(time.Duration) {}
func (m *recordingQueueMetrics) IncRetries()                       { m.retries.Add(1) }

func (m *recordingQueueMetrics) IncDrops(reason string) {
	m.mu.Lock()
	m.dropsByCause[reason]++
	m.mu.Unlock()
}

func (m *recordingQueueMetrics) dropCount(reason string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dropsByCause[reason]
}

func queueTestResource(apiVersion, kind, ns, name, rv string) model.KubernetesResource {
	return model.KubernetesResource{
		APIVersion: apiVersion,
		Kind:       kind,
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Namespace:       ns,
			Name:            name,
			ResourceVersion: rv,
		},
	}
}

func fastRateLimiter() workqueue.TypedRateLimiter[queuedKey] {
	return workqueue.NewTypedItemExponentialFailureRateLimiter[queuedKey](time.Millisecond, 5*time.Millisecond)
}

func TestQueuedKeyFor(t *testing.T) {
	// Namespaced resource produces a stable key including apiVersion, kind, namespace, and name.
	pod := queueTestResource("v1", testQueueKindPod, "default", "web-0", "1")
	assert.Equal(t, queuedKey{apiVersion: "v1", kind: testQueueKindPod, namespace: "default", name: "web-0"}, queuedKeyFor(pod))
	assert.Equal(t, queuedKeyFor(pod), queuedKeyFor(queueTestResource("v1", testQueueKindPod, "default", "web-0", "2")))

	// Cluster-scoped resource leaves namespace empty and does not collide with namespaced resources.
	node := queueTestResource("v1", "Node", "", "node-1", "1")
	assert.Equal(t, queuedKey{apiVersion: "v1", kind: "Node", namespace: "", name: "node-1"}, queuedKeyFor(node))

	// Resources with identical Kind/namespace/name in different API groups produce distinct keys.
	crA := queueTestResource("a.example.io/v1", "Widget", "ns", "w1", "1")
	crB := queueTestResource("b.example.io/v1", "Widget", "ns", "w1", "1")
	assert.NotEqual(t, queuedKeyFor(crA), queuedKeyFor(crB))

	// Nil metadata does not panic and preserves apiVersion and kind.
	bare := model.KubernetesResource{APIVersion: "v1", Kind: testQueueKindPod}
	assert.Equal(t, queuedKey{apiVersion: "v1", kind: testQueueKindPod}, queuedKeyFor(bare))
}

func TestQueuingWriter_NilAndClosedErrors(t *testing.T) {
	cfg := testQueuePipelineConfig()
	res := queueTestResource("v1", testQueueKindPod, "default", "p1", "1")

	// Nil receiver returns structured ErrNilOutputWriter.
	var nilQW *QueuingWriter
	err := nilQW.Write(res, broker.Add, cfg)
	require.Error(t, err)
	assert.Equal(t, ErrNilOutputWriterCode, meshkiterrors.GetCode(err))

	// Untyped nil and typed-nil downstream writers return ErrNilOutputWriter.
	qwNil := newQueuingWriter(nil, nil, QueueConfig{}, false)
	defer qwNil.Shutdown(false)
	err = qwNil.Write(res, broker.Add, cfg)
	require.Error(t, err)
	assert.Equal(t, ErrNilOutputWriterCode, meshkiterrors.GetCode(err))

	var typedNil *BrokerWriter
	qwTypedNil := newQueuingWriter(typedNil, nil, QueueConfig{}, false)
	defer qwTypedNil.Shutdown(false)
	err = qwTypedNil.Write(res, broker.Add, cfg)
	require.Error(t, err)
	assert.Equal(t, ErrNilOutputWriterCode, meshkiterrors.GetCode(err))

	// Writing after Shutdown returns ErrQueueClosed.
	downstream := &fakeQueueDownstream{}
	qw := NewQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1})
	qw.Shutdown(true)
	err = qw.Write(res, broker.Add, cfg)
	require.Error(t, err)
	assert.Equal(t, ErrQueueClosedCode, meshkiterrors.GetCode(err))
}

func TestQueuingWriter_CoalescesRapidUpdates(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, false)
	cfg := testQueuePipelineConfig()

	// Enqueue Add + Update + Update before workers start; only the latest payload must publish.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "1"), broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "2"), broker.Update, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "3"), broker.Update, cfg))

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Add, writes[0].evtype)
	assert.Equal(t, "3", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_SendsUpdateOnceAddIsSent(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, true)
	cfg := testQueuePipelineConfig()

	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "1"), broker.Add, cfg))
	require.Eventually(t, func() bool { return len(downstream.snapshot()) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "2"), broker.Update, cfg))
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, broker.Add, writes[0].evtype)
	assert.Equal(t, broker.Update, writes[1].evtype)
}

func TestQueuingWriter_RecreatedThenUpdatedIsSentAsAdd(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, false)
	cfg := testQueuePipelineConfig()

	// A StatefulSet pod comes back with the same name.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "1"), broker.Delete, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "2"), broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "3"), broker.Update, cfg))

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, broker.Add, writes[1].evtype)
	assert.Equal(t, "3", writes[1].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_FailedAddThenUpdateIsSentAsAdd(t *testing.T) {
	defer goleak.VerifyNone(t)

	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	downstream := &fakeQueueDownstream{
		writeFn: func(model.KubernetesResource, broker.EventType, config.PipelineConfig) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				return errors.New("broker is down")
			}
			return nil
		},
	}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, true)
	cfg := testQueuePipelineConfig()

	// The update arrives while the add is being sent, and then the add fails.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "1"), broker.Add, cfg))
	<-started
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "2"), broker.Update, cfg))
	close(release)
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Add, writes[0].evtype)
	assert.Equal(t, "2", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_MergedAddIsStillAddAfterFailure(t *testing.T) {
	defer goleak.VerifyNone(t)

	var tried []broker.EventType
	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, evtype broker.EventType, _ config.PipelineConfig) error {
			tried = append(tried, evtype)
			if len(tried) == 1 {
				return errors.New("broker is down")
			}
			return nil
		},
	}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10, RateLimiter: fastRateLimiter()}, false)
	cfg := testQueuePipelineConfig()

	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "1"), broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "2"), broker.Update, cfg))
	qw.startWorkers()
	qw.Shutdown(true)

	assert.Equal(t, []broker.EventType{broker.Add, broker.Add}, tried)
	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, "2", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_DeleteAfterAddPublishesBothInOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, false)
	cfg := testQueuePipelineConfig()

	// Add followed by Delete before drain publishes Add first and then Delete with its pre-delete payload.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "ephemeral", "10"), broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "ephemeral", "11"), broker.Delete, cfg))

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, broker.Add, writes[0].evtype)
	assert.Equal(t, "10", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
	assert.Equal(t, broker.Delete, writes[1].evtype)
	assert.Equal(t, "11", writes[1].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_FastRecreatePreservesDeleteOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, false)
	cfg := testQueuePipelineConfig()

	// Delete followed immediately by Add for the same namespace/name publishes Delete before Add.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "recreated", "20"), broker.Delete, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "recreated", "21"), broker.Add, cfg))

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, "20", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
	assert.Equal(t, broker.Add, writes[1].evtype)
	assert.Equal(t, "21", writes[1].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_OverflowDropsAddButPreservesDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	metrics := newRecordingQueueMetrics()
	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:        1,
		QueueSize:          2,
		DeleteBlockTimeout: 30 * time.Millisecond,
		Metrics:            metrics,
	}, false)
	cfg := testQueuePipelineConfig()

	// Fill QueueSize with two distinct Add keys.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p1", "1"), broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p2", "1"), broker.Add, cfg))

	// A 3rd distinct key at capacity must be dropped, reported and counted in metrics.
	assert.True(t, IsQueueFull(qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p3-dropped", "1"), broker.Add, cfg)))
	assert.True(t, IsQueueFull(qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p3-dropped", "2"), broker.Update, cfg)))
	assert.Equal(t, 2, metrics.dropCount(DropReasonQueueFull))

	// An Update to an already-queued key must still coalesce (not dropped).
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p1", "2"), broker.Update, cfg))
	assert.Equal(t, 2, metrics.dropCount(DropReasonQueueFull))

	// A Delete for a new key at capacity must NOT be dropped even when waiting times out.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p4-deleted", "9"), broker.Delete, cfg))
	assert.Equal(t, 2, metrics.dropCount(DropReasonQueueFull))

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 3)

	seen := make(map[string]recordedWrite, len(writes))
	for _, w := range writes {
		seen[w.obj.KubernetesResourceMeta.Name] = w
	}
	assert.NotContains(t, seen, "p3-dropped")
	assert.Equal(t, "2", seen["p1"].obj.KubernetesResourceMeta.ResourceVersion)
	assert.Equal(t, broker.Add, seen["p2"].evtype)
	assert.Equal(t, broker.Delete, seen["p4-deleted"].evtype)
}

func TestQueuingWriter_UpdateAfterCapacityDroppedAddIsSentAsAdd(t *testing.T) {
	defer goleak.VerifyNone(t)

	metrics := newRecordingQueueMetrics()
	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount: 1,
		QueueSize:   2,
		Metrics:     metrics,
	}, false)
	cfg := testQueuePipelineConfig()

	first := queueTestResource("v1", testQueueKindPod, "default", "p1", "1")
	require.NoError(t, qw.Write(first, broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p2", "1"), broker.Add, cfg))

	// A new key's Add at capacity is dropped, so Meshery never receives it.
	require.True(t, IsQueueFull(qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p3", "1"), broker.Add, cfg)))
	require.Equal(t, 1, metrics.dropCount(DropReasonQueueFull))

	// Free a slot as a worker would, then update the dropped key.
	key := queuedKeyFor(first)
	ev, isDelete, stopped := qw.popNextEvent(key)
	require.False(t, stopped)
	require.False(t, isDelete)
	require.NotNil(t, ev)
	require.False(t, qw.finishSucceededEvent(key))

	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p3", "2"), broker.Update, cfg))
	qw.startWorkers()
	require.Eventually(t, func() bool {
		qw.mu.Lock()
		defer qw.mu.Unlock()
		return len(downstream.snapshot()) == 2 && len(qw.capacityDrops) == 0
	}, 2*time.Second, time.Millisecond)

	// Once the promoted Add is sent, later updates stay updates.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p3", "3"), broker.Update, cfg))
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 3)
	var p3 []recordedWrite
	for _, wr := range writes {
		if wr.obj.KubernetesResourceMeta.Name == "p3" {
			p3 = append(p3, wr)
		}
	}
	require.Len(t, p3, 2)
	assert.Equal(t, broker.Add, p3[0].evtype)
	assert.Equal(t, "2", p3[0].obj.KubernetesResourceMeta.ResourceVersion)
	assert.Equal(t, broker.Update, p3[1].evtype)
	assert.Equal(t, "3", p3[1].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_InFlightDeletePreservesNewerDroppedAdd(t *testing.T) {
	defer goleak.VerifyNone(t)
	metrics := newRecordingQueueMetrics()
	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount: 1,
		QueueSize:   1,
		Metrics:     metrics,
	}, false)
	defer qw.Shutdown(false)
	cfg := testQueuePipelineConfig()
	pod := queueTestResource("v1", testQueueKindPod, "default", "web-0", "1")
	other := queueTestResource("v1", testQueueKindPod, "default", "other", "1")

	// Recreate the pod while the previous incarnation's Delete is being sent.
	downstream.writeFn = func(_ model.KubernetesResource, event broker.EventType, _ config.PipelineConfig) error {
		if event == broker.Delete {
			require.NoError(t, qw.Write(other, broker.Add, cfg))
			require.True(t, IsQueueFull(qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "2"), broker.Add, cfg)))
		}
		return nil
	}
	require.NoError(t, qw.Write(pod, broker.Delete, cfg))
	require.True(t, qw.processNextItem())
	require.Equal(t, 1, metrics.dropCount(DropReasonQueueFull))
	require.True(t, qw.processNextItem()) // Free the slot occupied by other.

	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "web-0", "3"), broker.Update, cfg))
	require.True(t, qw.processNextItem())
	writes := downstream.snapshot()
	require.Len(t, writes, 3)
	assert.Equal(t, broker.Add, writes[2].evtype)
	assert.Equal(t, "3", writes[2].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_DeleteAfterCapacityDroppedAddStaysDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	metrics := newRecordingQueueMetrics()
	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount: 1,
		QueueSize:   2,
		Metrics:     metrics,
	}, false)
	cfg := testQueuePipelineConfig()

	first := queueTestResource("v1", testQueueKindPod, "default", "p1", "1")
	require.NoError(t, qw.Write(first, broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p2", "1"), broker.Add, cfg))
	require.True(t, IsQueueFull(qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p3", "1"), broker.Add, cfg)))
	require.Equal(t, 1, metrics.dropCount(DropReasonQueueFull))

	key := queuedKeyFor(first)
	ev, isDelete, stopped := qw.popNextEvent(key)
	require.False(t, stopped)
	require.False(t, isDelete)
	require.NotNil(t, ev)
	require.False(t, qw.finishSucceededEvent(key))

	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "p3", "2"), broker.Delete, cfg))
	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	var p3 *recordedWrite
	for i := range writes {
		if writes[i].obj.KubernetesResourceMeta.Name == "p3" {
			p3 = &writes[i]
		}
	}
	require.NotNil(t, p3)
	assert.Equal(t, broker.Delete, p3.evtype)
	assert.Equal(t, "2", p3.obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_RetryPreservesPayloadOnFailure(t *testing.T) {
	defer goleak.VerifyNone(t)

	metrics := newRecordingQueueMetrics()
	var attempts atomic.Int32
	delivered := make(chan struct{})

	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if attempts.Add(1) == 1 {
				return errors.New("broker unavailable")
			}
			close(delivered)
			return nil
		},
	}

	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount: 1,
		QueueSize:   10,
		Metrics:     metrics,
		RateLimiter: fastRateLimiter(),
	})
	defer qw.Shutdown(true)

	cfg := testQueuePipelineConfig()
	// First Write fails downstream; worker must restore the payload and retry until it succeeds.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "retry-pod", "42"), broker.Add, cfg))

	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retried write to succeed")
	}
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, "42", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
	assert.Equal(t, int32(2), attempts.Load())
	assert.GreaterOrEqual(t, metrics.retries.Load(), int64(1))
}

func TestQueuingWriter_RetryDoesNotOverwriteNewerEvent(t *testing.T) {
	defer goleak.VerifyNone(t)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	delivered := make(chan struct{})
	var attempts atomic.Int32

	downstream := &fakeQueueDownstream{
		writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			n := attempts.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
				return errors.New("transient broker error")
			}
			if obj.KubernetesResourceMeta.ResourceVersion == "2" {
				close(delivered)
			}
			return nil
		},
	}

	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount: 1,
		QueueSize:   10,
		RateLimiter: fastRateLimiter(),
	})

	cfg := testQueuePipelineConfig()
	// Send v1, wait until it is in-flight, enqueue v2, then fail v1: v2 must win over stale v1.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "race-pod", "1"), broker.Update, cfg))
	<-firstStarted
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "race-pod", "2"), broker.Update, cfg))
	close(releaseFirst)

	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for newer payload to be delivered")
	}
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, "2", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_ShutdownDrainRespectsHardTimeout(t *testing.T) {
	started := make(chan struct{})
	unblock := make(chan struct{})
	defer close(unblock)

	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			close(started)
			<-unblock
			return nil
		},
	}

	drainTimeout := 60 * time.Millisecond
	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: drainTimeout,
	})

	cfg := testQueuePipelineConfig()
	// Block the worker inside real.Write and verify Shutdown(true) returns shortly after DrainTimeout.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "stuck", "1"), broker.Add, cfg))
	<-started

	start := time.Now()
	qw.Shutdown(true)
	elapsed := time.Since(start)

	assert.GreaterOrEqual(t, elapsed, drainTimeout-10*time.Millisecond)
	assert.Less(t, elapsed, time.Second)
}

func TestQueuingWriter_ConcurrentStress(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:        4,
		QueueSize:          32,
		DeleteBlockTimeout: 200 * time.Millisecond,
		RateLimiter:        fastRateLimiter(),
	})

	cfg := testQueuePipelineConfig()
	const numKeys = 25

	// Hammer overlapping keys concurrently with Adds, Updates, and a final Delete per key under -race.
	var wg sync.WaitGroup
	for i := range numKeys {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			name := fmt.Sprintf("pod-%d", idx)
			_ = qw.Write(queueTestResource("v1", testQueueKindPod, "default", name, "1"), broker.Add, cfg)
			for rv := 2; rv <= 10; rv++ {
				_ = qw.Write(queueTestResource("v1", testQueueKindPod, "default", name, fmt.Sprintf("%d", rv)), broker.Update, cfg)
			}
			_ = qw.Write(queueTestResource("v1", testQueueKindPod, "default", name, "99"), broker.Delete, cfg)
		}(i)
	}
	wg.Wait()
	qw.Shutdown(true)

	// Every key's Delete must have been published (never dropped under concurrent load).
	deleted := make(map[string]bool)
	for _, w := range downstream.snapshot() {
		if w.evtype == broker.Delete {
			deleted[w.obj.KubernetesResourceMeta.Name] = true
		}
	}
	assert.Len(t, deleted, numKeys)
}

func TestQueuingWriter_PreservesMultipleDeletesInSequenceOrder(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Delete(old UID), Add(new UID), and Delete(new UID) for the same key must all be delivered in order.
	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, false)
	cfg := testQueuePipelineConfig()

	oldDel := queueTestResource("v1", testQueueKindPod, "default", "churn", "1")
	oldDel.KubernetesResourceMeta.Uid = "uid-old"
	newAdd := queueTestResource("v1", testQueueKindPod, "default", "churn", "2")
	newAdd.KubernetesResourceMeta.Uid = "uid-new"
	newDel := queueTestResource("v1", testQueueKindPod, "default", "churn", "3")
	newDel.KubernetesResourceMeta.Uid = "uid-new"

	require.NoError(t, qw.Write(oldDel, broker.Delete, cfg))
	require.NoError(t, qw.Write(newAdd, broker.Add, cfg))
	require.NoError(t, qw.Write(newDel, broker.Delete, cfg))

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 3)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, "uid-old", writes[0].obj.KubernetesResourceMeta.Uid)
	assert.Equal(t, broker.Add, writes[1].evtype)
	assert.Equal(t, "uid-new", writes[1].obj.KubernetesResourceMeta.Uid)
	assert.Equal(t, broker.Delete, writes[2].evtype)
	assert.Equal(t, "uid-new", writes[2].obj.KubernetesResourceMeta.Uid)

	// A failed earlier Delete must be restored ahead of a newer Delete queued while it was in flight.
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstFailed atomic.Bool
	downstream2 := &fakeQueueDownstream{
		writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if obj.KubernetesResourceMeta.Uid == "uid-old" && firstFailed.CompareAndSwap(false, true) {
				close(firstStarted)
				<-releaseFirst
				return errors.New("transient error")
			}
			return nil
		},
	}
	qw2 := NewQueuingWriter(downstream2, nil, QueueConfig{
		WorkerCount: 1,
		QueueSize:   10,
		RateLimiter: fastRateLimiter(),
	})

	require.NoError(t, qw2.Write(oldDel, broker.Delete, cfg))
	<-firstStarted
	require.NoError(t, qw2.Write(newDel, broker.Delete, cfg))
	close(releaseFirst)
	qw2.Shutdown(true)

	writes2 := downstream2.snapshot()
	require.Len(t, writes2, 2)
	assert.Equal(t, "uid-old", writes2[0].obj.KubernetesResourceMeta.Uid)
	assert.Equal(t, "uid-new", writes2[1].obj.KubernetesResourceMeta.Uid)
}

func TestQueuingWriter_DrainRetriesFailedEventDuringShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var failedOnce atomic.Bool

	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, evtype broker.EventType, _ config.PipelineConfig) error {
			if evtype == broker.Delete && failedOnce.CompareAndSwap(false, true) {
				close(firstStarted)
				<-releaseFirst
				return errors.New("transient error during drain")
			}
			return nil
		},
	}

	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: time.Second,
		RateLimiter:  fastRateLimiter(),
	}, false)
	cfg := testQueuePipelineConfig()

	// Enqueue Delete + recreate Add, begin Shutdown(true) while Delete is in-flight and fails once; both must finish.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "drain-retry", "1"), broker.Delete, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "drain-retry", "2"), broker.Add, cfg))

	qw.startWorkers()
	<-firstStarted

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		qw.Shutdown(true)
	}()

	// Wait until Shutdown(true) has closed admission, then verify new writes are rejected before letting Delete fail.
	require.Eventually(t, func() bool {
		qw.mu.Lock()
		closed := qw.closed
		qw.mu.Unlock()
		return closed
	}, time.Second, time.Millisecond)

	err := qw.Write(queueTestResource("v1", testQueueKindPod, "default", "rejected", "1"), broker.Add, cfg)
	require.Error(t, err)
	assert.Equal(t, ErrQueueClosedCode, meshkiterrors.GetCode(err))

	close(releaseFirst)
	select {
	case <-shutdownDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Shutdown(true) to finish")
	}

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, broker.Add, writes[1].evtype)
}

func TestQueuingWriter_DrainWaitsForDelayedRetry(t *testing.T) {
	defer goleak.VerifyNone(t)

	failedOnce := make(chan struct{})
	var attempts atomic.Int32
	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if attempts.Add(1) == 1 {
				close(failedOnce)
				return errors.New("broker temporarily down")
			}
			return nil
		},
	}

	// Use a 40ms retry delay and a 1s drain timeout: Shutdown(true) must wait for the delayed retry.
	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: time.Second,
		RateLimiter:  workqueue.NewTypedItemExponentialFailureRateLimiter[queuedKey](40*time.Millisecond, 40*time.Millisecond),
	})
	cfg := testQueuePipelineConfig()

	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "delayed-del", "5"), broker.Delete, cfg))
	<-failedOnce

	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, "delayed-del", writes[0].obj.KubernetesResourceMeta.Name)
}

func TestQueuingWriter_ForcedStopDoesNotDispatchQueuedWorkAfterDeadline(t *testing.T) {
	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	var releasedA sync.Once

	downstream := &fakeQueueDownstream{
		writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if obj.KubernetesResourceMeta.Name == "pod-a" {
				close(startedA)
				<-releaseA
			}
			return nil
		},
	}

	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: 50 * time.Millisecond,
	})
	cfg := testQueuePipelineConfig()

	// Block the worker on pod-a, queue pod-b behind it, let DrainTimeout expire, then release pod-a.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "pod-a", "1"), broker.Add, cfg))
	<-startedA
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "pod-b", "1"), broker.Add, cfg))

	qw.Shutdown(true)
	releasedA.Do(func() { close(releaseA) })
	qw.workersWg.Wait()

	// Only pod-a (already in-flight before the deadline) may finish; pod-b must not be dispatched.
	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, "pod-a", writes[0].obj.KubernetesResourceMeta.Name)
}

func TestQueuingWriter_FailedAddDoesNotBlockDeleteAcceptedInFlight(t *testing.T) {
	defer goleak.VerifyNone(t)

	addStarted := make(chan struct{})
	releaseAdd := make(chan struct{})
	var addStartOnce sync.Once

	// Downstream permanently rejects Add for this pod but accepts Delete.
	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, evtype broker.EventType, _ config.PipelineConfig) error {
			if evtype == broker.Add {
				addStartOnce.Do(func() { close(addStarted) })
				<-releaseAdd
				return errors.New("permanent add rejection")
			}
			return nil
		},
	}

	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: time.Second,
		RateLimiter:  fastRateLimiter(),
	})
	cfg := testQueuePipelineConfig()

	// Dispatch failing Add, enqueue Delete while Add is in flight, then let Add fail: Delete must deliver.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "doomed-pod", "1"), broker.Add, cfg))
	<-addStarted
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "doomed-pod", "2"), broker.Delete, cfg))
	close(releaseAdd)

	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, "doomed-pod", writes[0].obj.KubernetesResourceMeta.Name)
	assert.Equal(t, "2", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_RetryBackoffRespectedWhenSecondDeleteArrivesInFlight(t *testing.T) {
	defer goleak.VerifyNone(t)

	const backoff = 60 * time.Millisecond

	d1Started := make(chan struct{})
	releaseD1 := make(chan struct{})
	var mu sync.Mutex
	var d1FailTime time.Time
	var d1RetryTime time.Time
	var d1Attempts int

	downstream := &fakeQueueDownstream{
		writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if obj.KubernetesResourceMeta.Uid == "uid-backoff-1" {
				mu.Lock()
				d1Attempts++
				attempt := d1Attempts
				mu.Unlock()
				if attempt == 1 {
					close(d1Started)
					<-releaseD1
					mu.Lock()
					d1FailTime = time.Now()
					mu.Unlock()
					return errors.New("transient broker failure")
				}
				mu.Lock()
				d1RetryTime = time.Now()
				mu.Unlock()
			}
			return nil
		},
	}

	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: time.Second,
		RateLimiter:  workqueue.NewTypedItemExponentialFailureRateLimiter[queuedKey](backoff, backoff),
	})
	cfg := testQueuePipelineConfig()

	d1 := queueTestResource("v1", testQueueKindPod, "default", "backoff-pod", "1")
	d1.KubernetesResourceMeta.Uid = "uid-backoff-1"
	d2 := queueTestResource("v1", testQueueKindPod, "default", "backoff-pod", "2")
	d2.KubernetesResourceMeta.Uid = "uid-backoff-2"

	// Enqueue D2 while D1 is in flight (marking the key dirty), then fail D1: retry must still honor backoff.
	require.NoError(t, qw.Write(d1, broker.Delete, cfg))
	<-d1Started
	require.NoError(t, qw.Write(d2, broker.Delete, cfg))
	close(releaseD1)

	qw.Shutdown(true)

	mu.Lock()
	waited := d1RetryTime.Sub(d1FailTime)
	mu.Unlock()

	assert.GreaterOrEqual(t, waited, backoff-10*time.Millisecond, "D1 retried before rate-limiter backoff elapsed")

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, "uid-backoff-1", writes[0].obj.KubernetesResourceMeta.Uid)
	assert.Equal(t, "uid-backoff-2", writes[1].obj.KubernetesResourceMeta.Uid)
}

func TestQueuingWriter_SecondDeleteWaiterWakesWhenFirstCreatesKey(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:        1,
		QueueSize:          1,
		DeleteBlockTimeout: time.Minute,
	}, false)

	// Controlled timers: waiter 1's timer fires on demand; waiter 2's timer never fires,
	// so waiter 2 can only finish when waiter 1 creates the key and broadcasts stateChanged.
	timer1Ch := make(chan time.Time, 1)
	timer2Ch := make(chan time.Time)
	waiter1Registered := make(chan struct{})
	waiter2Registered := make(chan struct{})
	var waiterCount atomic.Int32
	qw.newDeleteWaitTimer = func(_ time.Duration) (<-chan time.Time, func()) {
		if waiterCount.Add(1) == 1 {
			close(waiter1Registered)
			return timer1Ch, func() {}
		}
		close(waiter2Registered)
		return timer2Ch, func() {}
	}

	cfg := testQueuePipelineConfig()

	// Fill QueueSize=1 with an unrelated key while workers are paused.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "blocker", "1"), broker.Add, cfg))

	d1 := queueTestResource("v1", testQueueKindPod, "default", "shared-del", "1")
	d1.KubernetesResourceMeta.Uid = "uid-shared-1"
	d2 := queueTestResource("v1", testQueueKindPod, "default", "shared-del", "2")
	d2.KubernetesResourceMeta.Uid = "uid-shared-2"

	// Register waiter 1, then waiter 2, then trigger ONLY waiter 1's timeout.
	errCh1 := make(chan error, 1)
	go func() {
		errCh1 <- qw.Write(d1, broker.Delete, cfg)
	}()
	<-waiter1Registered

	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- qw.Write(d2, broker.Delete, cfg)
	}()
	<-waiter2Registered

	// Let waiter 2 release w.mu and enter its select before firing waiter 1's timer.
	timer1Ch <- time.Now()

	select {
	case err := <-errCh1:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first Delete waiter")
	}

	select {
	case err := <-errCh2:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("second Delete waiter was not woken when first created the key")
	}

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 3)
}

func TestQueuingWriter_PopNextEventHonorsDrainDeadlineBeforeForcedStop(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10}, false)
	defer qw.Shutdown(false)
	cfg := testQueuePipelineConfig()

	res := queueTestResource("v1", testQueueKindPod, "default", "late-pod", "1")
	require.NoError(t, qw.Write(res, broker.Add, cfg))

	// Simulate the window where DrainTimeout has passed before Shutdown sets forcedStop.
	qw.mu.Lock()
	qw.drainDeadline = time.Now().Add(-time.Millisecond)
	qw.mu.Unlock()

	ev, _, stopped := qw.popNextEvent(queuedKeyFor(res))
	assert.True(t, stopped)
	assert.Nil(t, ev)
}

func TestQueuingWriter_FailedAddDoesNotBlockDeleteAcceptedDuringBackoff(t *testing.T) {
	defer goleak.VerifyNone(t)

	firstFailed := make(chan struct{})
	var addAttempts atomic.Int32

	// Downstream permanently rejects Add but accepts Delete.
	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, evtype broker.EventType, _ config.PipelineConfig) error {
			if evtype == broker.Add {
				if addAttempts.Add(1) == 1 {
					close(firstFailed)
				}
				return errors.New("permanent add rejection")
			}
			return nil
		},
	}

	// Use a long backoff so the retry gate stays held until the test explicitly releases it
	// after confirming Delete was accepted inside the backoff window.
	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: time.Second,
		RateLimiter:  workqueue.NewTypedItemExponentialFailureRateLimiter[queuedKey](10*time.Second, 10*time.Second),
	})
	cfg := testQueuePipelineConfig()

	addRes := queueTestResource("v1", testQueueKindPod, "default", "backoff-doomed", "1")
	require.NoError(t, qw.Write(addRes, broker.Add, cfg))
	<-firstFailed

	// Wait until the failed Add is restored behind the active retryAfter gate.
	key := queuedKeyFor(addRes)
	require.Eventually(t, func() bool {
		qw.mu.Lock()
		st := qw.pending[key]
		inBackoff := st != nil && !st.retryAfter.IsZero() && qw.inFlight == 0
		qw.mu.Unlock()
		return inBackoff
	}, time.Second, time.Millisecond)

	// Enqueue Delete while the retry wake is still held; the superseded Add
	// must be dropped and Delete must drain promptly without waiting for the
	// 10s backoff window (or triggering a second Add attempt).
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "backoff-doomed", "2"), broker.Delete, cfg))

	qw.Shutdown(true)

	assert.Equal(t, int32(1), addAttempts.Load(), "superseded Add must not be retried after Delete arrives")
	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, "backoff-doomed", writes[0].obj.KubernetesResourceMeta.Name)
	assert.Equal(t, "2", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_DeleteDuringBackoffDoesNotResurrectOnRecovery(t *testing.T) {
	defer goleak.VerifyNone(t)

	firstFailed := make(chan struct{})
	var addAttempts atomic.Int32

	// First Add fails; once recovered, downstream accepts both Add and Delete.
	downstream := &fakeQueueDownstream{
		writeFn: func(_ model.KubernetesResource, evtype broker.EventType, _ config.PipelineConfig) error {
			if evtype == broker.Add && addAttempts.Add(1) == 1 {
				close(firstFailed)
				return errors.New("transient add failure")
			}
			return nil
		},
	}

	qw := NewQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:  1,
		QueueSize:    10,
		DrainTimeout: time.Second,
		RateLimiter:  workqueue.NewTypedItemExponentialFailureRateLimiter[queuedKey](30*time.Second, 30*time.Second),
	})
	cfg := testQueuePipelineConfig()

	addRes := queueTestResource("v1", testQueueKindPod, "default", "gone-pod", "1")
	require.NoError(t, qw.Write(addRes, broker.Add, cfg))
	<-firstFailed

	key := queuedKeyFor(addRes)
	require.Eventually(t, func() bool {
		qw.mu.Lock()
		st := qw.pending[key]
		inBackoff := st != nil && !st.retryAfter.IsZero() && qw.inFlight == 0
		qw.mu.Unlock()
		return inBackoff
	}, time.Second, time.Millisecond)

	start := time.Now()
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "gone-pod", "2"), broker.Delete, cfg))
	qw.Shutdown(true)

	assert.Less(t, time.Since(start), 5*time.Second, "Delete must wake immediately instead of waiting for backoff")
	assert.Equal(t, int32(1), addAttempts.Load(), "recovered broker must not receive superseded Add")
	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, "2", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_ParkedDeleteIsNotOvertakenByLaterAdd(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:        1,
		QueueSize:          1,
		DeleteBlockTimeout: time.Minute,
	}, false)

	timerCh := make(chan time.Time, 1)
	waiterRegistered := make(chan struct{})
	qw.newDeleteWaitTimer = func(_ time.Duration) (<-chan time.Time, func()) {
		close(waiterRegistered)
		return timerCh, func() {}
	}

	cfg := testQueuePipelineConfig()
	blocker := queueTestResource("v1", testQueueKindPod, "default", "blocker", "1")
	require.NoError(t, qw.Write(blocker, broker.Add, cfg))

	const (
		uidOld = "uid-parked-old"
		uidNew = "uid-parked-new"
	)
	oldDel := queueTestResource("v1", testQueueKindPod, "default", "recreated", "1")
	oldDel.KubernetesResourceMeta.Uid = uidOld
	newAdd := queueTestResource("v1", testQueueKindPod, "default", "recreated", "2")
	newAdd.KubernetesResourceMeta.Uid = uidNew

	// Park Delete(uid-old) while QueueSize=1 is full.
	delErrCh := make(chan error, 1)
	go func() {
		delErrCh <- qw.Write(oldDel, broker.Delete, cfg)
	}()
	<-waiterRegistered

	// Perform blocker removal, Add enqueue, and barrier verification inside a
	// single mutex critical section so the parked Delete cannot wake and clear
	// its reservation before the assertion runs.
	recreatedKey := queuedKeyFor(newAdd)
	qw.mu.Lock()
	blockerEv, _, stopped := qw.popNextEventLocked(queuedKeyFor(blocker))
	require.False(t, stopped)
	require.NotNil(t, blockerEv)
	qw.inFlight--

	qw.seq++
	qw.storeAndAddLocked(recreatedKey, newAdd, broker.Add, cfg, qw.seq)

	require.Len(t, qw.waitingDeletes[recreatedKey], 1)
	ev, _, isStopped := qw.popNextEventLocked(recreatedKey)
	require.False(t, isStopped)
	assert.Nil(t, ev, "Add(uid-new) must not dispatch while earlier Delete(uid-old) is parked")
	qw.mu.Unlock()

	timerCh <- time.Now()
	require.NoError(t, <-delErrCh)

	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 2)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, uidOld, writes[0].obj.KubernetesResourceMeta.Uid)
	assert.Equal(t, broker.Add, writes[1].evtype)
	assert.Equal(t, uidNew, writes[1].obj.KubernetesResourceMeta.Uid)
}

func TestQueuingWriter_ShutdownWakesUpsertBlockedBehindWaitingDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:        1,
		QueueSize:          1,
		DeleteBlockTimeout: time.Minute,
	}, false)

	timerCh := make(chan time.Time, 1)
	waiterRegistered := make(chan struct{})
	qw.newDeleteWaitTimer = func(_ time.Duration) (<-chan time.Time, func()) {
		close(waiterRegistered)
		return timerCh, func() {}
	}

	cfg := testQueuePipelineConfig()
	blocker := queueTestResource("v1", testQueueKindPod, "default", "blocker", "1")
	require.NoError(t, qw.Write(blocker, broker.Add, cfg))

	wakeAdd := queueTestResource("v1", testQueueKindPod, "default", "wake-pod", "2")
	wakeDel := queueTestResource("v1", testQueueKindPod, "default", "wake-pod", "1")
	wakeKey := queuedKeyFor(wakeAdd)

	// Park a real Delete reservation for wake-pod while QueueSize=1 is full.
	delErrCh := make(chan error, 1)
	go func() {
		delErrCh <- qw.Write(wakeDel, broker.Delete, cfg)
	}()
	<-waiterRegistered

	// Swap blocker for wakeAdd without closing stateChanged so the Delete
	// stays parked inside waitForDeleteSlotLocked until Shutdown closes it.
	qw.mu.Lock()
	delete(qw.pending, queuedKeyFor(blocker))
	qw.seq++
	qw.pending[wakeKey] = &keyState{
		latestUpsert: &queuedEvent{obj: wakeAdd, evtype: broker.Add, config: cfg, seq: qw.seq},
	}
	qw.queue.Add(wakeKey)
	qw.mu.Unlock()

	// Consume both queued ready items while the reservation is held so wakeKey
	// stays pending in qw.pending but is no longer ready in qw.queue.
	require.True(t, qw.processNextItem())
	require.True(t, qw.processNextItem())
	assert.Equal(t, 0, qw.queue.Len())

	// Shutdown sets closed=true and broadcasts stateChanged, waking the parked
	// Delete to hit its closed branch and re-add wakeKey for draining.
	qw.startWorkers()
	qw.Shutdown(true)

	err := <-delErrCh
	assert.Equal(t, ErrQueueClosedCode, meshkiterrors.GetCode(err))

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Add, writes[0].evtype)
	assert.Equal(t, "wake-pod", writes[0].obj.KubernetesResourceMeta.Name)
}

func TestQueuingWriter_UpdateAfterAddDroppedBehindParkedDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount:        1,
		QueueSize:          1,
		DeleteBlockTimeout: time.Minute,
	}, false)
	timerCh := make(chan time.Time, 1)
	parked := make(chan struct{})
	qw.newDeleteWaitTimer = func(time.Duration) (<-chan time.Time, func()) {
		close(parked)
		return timerCh, func() {}
	}
	cfg := testQueuePipelineConfig()
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "blocker", "1"), broker.Add, cfg))

	done := make(chan error, 1)
	go func() {
		done <- qw.Write(queueTestResource("v1", testQueueKindPod, "default", "recreated", "1"), broker.Delete, cfg)
	}()
	<-parked
	// The queue is full, so the recreated object's Add is dropped.
	require.True(t, IsQueueFull(qw.Write(queueTestResource("v1", testQueueKindPod, "default", "recreated", "2"), broker.Add, cfg)))
	timerCh <- time.Now()
	require.NoError(t, <-done)

	require.True(t, qw.processNextItem())
	require.True(t, qw.processNextItem())
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "recreated", "3"), broker.Update, cfg))
	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 3)
	assert.Equal(t, broker.Delete, writes[1].evtype)
	assert.Equal(t, broker.Add, writes[2].evtype)
	assert.Equal(t, "3", writes[2].obj.KubernetesResourceMeta.ResourceVersion)
}

func TestQueuingWriter_DropsTooLargeUpsert(t *testing.T) {
	defer goleak.VerifyNone(t)

	var tries atomic.Int64
	downstream := &fakeQueueDownstream{
		writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if obj.KubernetesResourceMeta.ResourceVersion == "1" {
				tries.Add(1)
				return meshkitnats.ErrPublish(natsgo.ErrMaxPayload)
			}
			return nil
		},
	}
	var logs bytes.Buffer
	log, err := logger.New("test", logger.Options{Output: &logs})
	require.NoError(t, err)
	log.SetLevel(logrus.WarnLevel)
	metrics := newRecordingQueueMetrics()
	qw := newQueuingWriter(downstream, log, QueueConfig{
		WorkerCount: 1, Metrics: metrics, RateLimiter: fastRateLimiter(), DrainTimeout: 200 * time.Millisecond,
	}, false)
	cfg := testQueuePipelineConfig()

	// The big Add is dropped, and the Delete behind it still goes out.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "big", "1"), broker.Add, cfg))
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "big", "2"), broker.Delete, cfg))
	// Nothing is queued behind this one, so only the drop itself can end the retries.
	require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "", "big-alone", "1"), broker.Update, cfg))

	qw.startWorkers()
	qw.Shutdown(true)

	assert.Equal(t, int64(2), tries.Load(), "each big message is tried once")
	assert.Equal(t, 2, metrics.dropCount(DropReasonTooLarge))
	assert.Empty(t, qw.pending)
	assert.Equal(t, 1, strings.Count(logs.String(), "for default/big (Pod) is over"))
	assert.Equal(t, 1, strings.Count(logs.String(), "for big-alone (Pod) is over"))
	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Delete, writes[0].evtype)
}

func TestQueuingWriter_UpdateAfterTooLargeAddIsSentAsAdd(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inFlight bool
	}{
		{name: "update arrives while the add is being sent", inFlight: true},
		{name: "update arrives after the add was dropped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t)

			started, release := make(chan struct{}), make(chan struct{})
			downstream := &fakeQueueDownstream{
				writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
					if obj.KubernetesResourceMeta.ResourceVersion == "1" {
						close(started)
						<-release
						return meshkitnats.ErrPublish(natsgo.ErrMaxPayload)
					}
					return nil
				},
			}
			metrics := newRecordingQueueMetrics()
			qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, QueueSize: 10, Metrics: metrics}, true)
			cfg := testQueuePipelineConfig()
			write := func(rv string, evtype broker.EventType) {
				require.NoError(t, qw.Write(queueTestResource("v1", testQueueKindPod, "default", "big", rv), evtype, cfg))
			}
			waitUntil := func(done func() bool) {
				require.Eventually(t, func() bool {
					qw.mu.Lock()
					defer qw.mu.Unlock()
					return qw.inFlight == 0 && done()
				}, 2*time.Second, time.Millisecond)
			}

			write("1", broker.Add)
			<-started
			if tc.inFlight {
				write("2", broker.Update)
				close(release)
			} else {
				close(release)
				waitUntil(func() bool { return len(qw.bigDrops) == 1 })
				write("2", broker.Update)
			}
			waitUntil(func() bool { return len(downstream.snapshot()) == 1 })

			// Meshery has it now, so the next one is a normal update.
			write("3", broker.Update)
			qw.Shutdown(true)

			writes := downstream.snapshot()
			require.Len(t, writes, 2)
			assert.Equal(t, broker.Add, writes[0].evtype)
			assert.Equal(t, "2", writes[0].obj.KubernetesResourceMeta.ResourceVersion)
			assert.Equal(t, broker.Update, writes[1].evtype)
			assert.Equal(t, 1, metrics.dropCount(DropReasonTooLarge))
		})
	}
}

// A too large delete is sent again with only the fields that identify the resource.
func TestQueuingWriter_ShrinksTooLargeDelete(t *testing.T) {
	defer goleak.VerifyNone(t)

	small := queueTestResource("v1", "ConfigMap", "default", "dashboard", "7")
	small.ID = "id"
	small.ClusterID = "cluster-id"
	small.KubernetesResourceMeta.ID = small.ID
	small.KubernetesResourceMeta.Uid = "uid"
	small.KubernetesResourceMeta.ClusterID = small.ClusterID

	const filler = "filler"
	big := small
	meta := *small.KubernetesResourceMeta
	big.KubernetesResourceMeta = &meta
	big.Data = filler
	big.AdditionalFields = filler
	big.Spec = &model.KubernetesResourceSpec{Attribute: filler}
	big.Status = &model.KubernetesResourceStatus{Attribute: filler}
	meta.ManagedFields = filler
	labels := []*model.KubernetesKeyValue{{Key: "app", Value: filler}}
	annotations := []*model.KubernetesKeyValue{{Key: "note", Value: filler}}
	meta.Labels = &labels
	meta.Annotations = &annotations

	// The first small send fails too, to check that the retry stays small.
	var bigTries, smallTries atomic.Int64
	downstream := &fakeQueueDownstream{
		writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if obj.Data != "" {
				bigTries.Add(1)
				return meshkitnats.ErrPublish(natsgo.ErrMaxPayload)
			}
			if smallTries.Add(1) == 1 {
				return meshkitnats.ErrPublish(natsgo.ErrConnectionClosed)
			}
			return nil
		},
	}
	metrics := newRecordingQueueMetrics()
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount: 1, Metrics: metrics, RateLimiter: fastRateLimiter(), DrainTimeout: time.Second,
	}, false)

	require.NoError(t, qw.Write(big, broker.Delete, testQueuePipelineConfig()))
	qw.startWorkers()
	qw.Shutdown(true)

	assert.Equal(t, int64(1), bigTries.Load(), "the big delete is tried once")
	assert.Equal(t, int64(2), smallTries.Load())
	assert.Zero(t, metrics.dropCount(DropReasonTooLarge))
	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, broker.Delete, writes[0].evtype)
	assert.Equal(t, small, writes[0].obj)
	assert.Equal(t, filler, meta.ManagedFields, "the caller's object is not changed")
}

// A too large delete is not sent again when shutdown ran out of time during the first send.
func TestQueuingWriter_DoesNotShrinkDeleteAfterStop(t *testing.T) {
	defer goleak.VerifyNone(t)

	var tries atomic.Int64
	started := make(chan struct{})
	release := make(chan struct{})
	downstream := &fakeQueueDownstream{
		writeFn: func(model.KubernetesResource, broker.EventType, config.PipelineConfig) error {
			if tries.Add(1) == 1 {
				close(started)
				<-release
			}
			return meshkitnats.ErrPublish(natsgo.ErrMaxPayload)
		},
	}
	qw := newQueuingWriter(downstream, nil, QueueConfig{
		WorkerCount: 1, RateLimiter: fastRateLimiter(), DrainTimeout: 20 * time.Millisecond,
	}, false)

	require.NoError(t, qw.Write(
		queueTestResource("v1", "ConfigMap", "default", "big", "1"), broker.Delete, testQueuePipelineConfig()))
	qw.startWorkers()
	<-started
	qw.Shutdown(true)
	close(release)
	qw.waitForWorkers(time.Now().Add(5 * time.Second))

	assert.Equal(t, int64(1), tries.Load())
}

// Deletes that fit, or fail for another reason, are sent in full.
func TestQueuingWriter_KeepsNormalDeleteAsIs(t *testing.T) {
	defer goleak.VerifyNone(t)

	var tries atomic.Int64
	downstream := &fakeQueueDownstream{
		writeFn: func(model.KubernetesResource, broker.EventType, config.PipelineConfig) error {
			if tries.Add(1) == 1 {
				return meshkitnats.ErrPublish(natsgo.ErrConnectionClosed)
			}
			return nil
		},
	}
	qw := newQueuingWriter(downstream, nil, QueueConfig{WorkerCount: 1, RateLimiter: fastRateLimiter()}, false)

	obj := queueTestResource("v1", "ConfigMap", "default", "normal", "1")
	obj.Data = "data"
	require.NoError(t, qw.Write(obj, broker.Delete, testQueuePipelineConfig()))
	qw.startWorkers()
	qw.Shutdown(true)

	writes := downstream.snapshot()
	require.Len(t, writes, 1)
	assert.Equal(t, obj, writes[0].obj)
}

func TestIsTooLarge(t *testing.T) {
	assert.True(t, isTooLarge(meshkitnats.ErrPublish(natsgo.ErrMaxPayload)), "MeshKit error, text only")
	assert.True(t, isTooLarge(reworded{natsgo.ErrMaxPayload}), "wrapped, different text")
	assert.False(t, isTooLarge(meshkitnats.ErrPublish(natsgo.ErrConnectionClosed)))
	assert.False(t, isTooLarge(nil))
}

// reworded wraps an error without showing its text.
type reworded struct{ err error }

func (reworded) Error() string   { return "publish failed" }
func (r reworded) Unwrap() error { return r.err }

func TestQueuingWriter_ThrottlesTooLargeLogPerResource(t *testing.T) {
	defer goleak.VerifyNone(t)

	downstream := &fakeQueueDownstream{
		writeFn: func(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
			if obj.KubernetesResourceMeta.ResourceVersion == "big" {
				return natsgo.ErrMaxPayload
			}
			return nil
		},
	}
	var logs bytes.Buffer
	log, err := logger.New("test", logger.Options{Output: &logs})
	require.NoError(t, err)
	log.SetLevel(logrus.WarnLevel)
	metrics := newRecordingQueueMetrics()
	qw := newQueuingWriter(downstream, log, QueueConfig{Metrics: metrics}, false)
	defer qw.Shutdown(false)

	// No workers are running, so each event is handled here, one at a time.
	send := func(name, version string) {
		require.NoError(t, qw.Write(
			queueTestResource("v1", testQueueKindPod, "default", name, version), broker.Update, testQueuePipelineConfig()))
		require.True(t, qw.processNextItem())
	}
	warnings := func(name string) int { return strings.Count(logs.String(), "for default/"+name+" (Pod)") }

	for range defaultDropLogInterval - 1 {
		send("a", "big")
	}
	assert.Equal(t, 1, warnings("a"), "only the first drop is logged")
	send("b", "big")
	assert.Equal(t, 1, warnings("b"), "another resource is still logged")
	send("a", "big")
	assert.Equal(t, 2, warnings("a"), "the 100th drop is logged")
	assert.Equal(t, defaultDropLogInterval+1, metrics.dropCount(DropReasonTooLarge), "every drop is counted")

	send("a", "small")
	send("a", "big")
	assert.Equal(t, 3, warnings("a"), "a successful send starts the count again")
}
