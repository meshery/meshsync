package output

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInMemoryDeduplicatorStreamingWriter(t *testing.T) {
	mock := &mockWriter{}
	writer := NewInMemoryDeduplicatorStreamingWriter(mock)

	cfg := config.PipelineConfig{}

	resource1 := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid: "abc-123",
		},
	}

	resource2 := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid: "abc-123", // same UID, should be skipped
		},
	}

	resource3 := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid: "def-456",
		},
	}

	resourceNoUID1 := model.KubernetesResource{
		KubernetesResourceMeta: nil, // no UID
	}

	resourceNoUID2 := model.KubernetesResource{
		KubernetesResourceMeta: nil, // also no UID, treated as unique
	}

	// Write all resources
	assert.NoError(t, writer.Write(resource1, broker.Add, cfg))
	assert.NoError(t, writer.Write(resource2, broker.Add, cfg)) // duplicate UID
	assert.NoError(t, writer.Write(resource3, broker.Add, cfg)) // new UID
	assert.NoError(t, writer.Write(resourceNoUID1, broker.Add, cfg))
	assert.NoError(t, writer.Write(resourceNoUID2, broker.Add, cfg))

	// Expect 4 writes: resource1, resource3, and both no-UID resources
	assert.Len(t, mock.written, 4)

	// Verify ordering and UID correctness
	assert.Equal(t, "abc-123", mock.written[0].KubernetesResourceMeta.Uid)
	assert.Equal(t, "def-456", mock.written[1].KubernetesResourceMeta.Uid)
	assert.Nil(t, mock.written[2].KubernetesResourceMeta)
	assert.Nil(t, mock.written[3].KubernetesResourceMeta)
}

func TestInMemoryDeduplicatorStreamingWriter_FailedWriteNotRecorded(t *testing.T) {
	inner := &failableWriter{failNext: true}
	writer := NewInMemoryDeduplicatorStreamingWriter(inner)
	cfg := config.PipelineConfig{}
	res := resourceWithUID("uid-retry-1", "100")

	// First write fails downstream: error propagates and UID must not be recorded.
	require.Error(t, writer.Write(res, broker.Add, cfg))
	writer.mu.Lock()
	_, present := writer.seenUIDs["uid-retry-1"]
	writer.mu.Unlock()
	assert.False(t, present, "a failed write must not mark the UID as seen")

	// Retry with the same UID must reach the downstream writer.
	require.NoError(t, writer.Write(res, broker.Add, cfg))
	assert.Equal(t, 2, inner.calls, "retry after a failed write should reach the downstream writer")

	// Subsequent duplicate after a successful write must be suppressed.
	require.NoError(t, writer.Write(res, broker.Add, cfg))
	assert.Equal(t, 2, inner.calls, "duplicate write after a successful write should be suppressed")
}

type blockingUIDWriter struct {
	blockUID string
	started  chan struct{}
	release  chan struct{}
}

func (w *blockingUIDWriter) Write(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	if obj.KubernetesResourceMeta != nil && obj.KubernetesResourceMeta.Uid == w.blockUID {
		close(w.started)
		<-w.release
	}
	return nil
}

func TestInMemoryDeduplicatorStreamingWriter_DoesNotHoldLockDuringWrite(t *testing.T) {
	inner := &blockingUIDWriter{
		blockUID: "uid-slow",
		started:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	writer := NewInMemoryDeduplicatorStreamingWriter(inner)
	cfg := config.PipelineConfig{}

	slowDone := make(chan error, 1)
	go func() {
		slowDone <- writer.Write(resourceWithUID("uid-slow", "1"), broker.Add, cfg)
	}()

	select {
	case <-inner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow write to start")
	}

	fastDone := make(chan error, 1)
	go func() {
		fastDone <- writer.Write(resourceWithUID("uid-fast", "1"), broker.Add, cfg)
	}()

	select {
	case err := <-fastDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		close(inner.release)
		t.Fatal("concurrent write for a different UID blocked while another write was in I/O")
	}

	close(inner.release)
	select {
	case err := <-slowDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("slow write did not finish after release")
	}
}

func TestInMemoryDeduplicatorStreamingWriter_ConcurrentWrites(t *testing.T) {
	mock := &lockingMockWriter{}
	writer := NewInMemoryDeduplicatorStreamingWriter(mock)
	cfg := config.PipelineConfig{}

	const goroutines = 16
	const perGoroutine = 50

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			res := resourceWithUID(string(rune('a'+id))+"-concurrent", "100")
			for i := 0; i < perGoroutine; i++ {
				assert.NoError(t, writer.Write(res, broker.Add, cfg))
			}
		}(g)
	}
	wg.Wait()

	assert.Equal(t, goroutines, mock.count())
}

type coordinatedMockWriter struct {
	calls     atomic.Int32
	started   chan struct{}
	release   chan struct{}
	failFirst bool
}

func (w *coordinatedMockWriter) Write(_ model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	call := w.calls.Add(1)
	if call == 1 {
		close(w.started)
		<-w.release
		if w.failFirst {
			return fmt.Errorf("first write failed")
		}
	}
	return nil
}

func TestInMemoryDeduplicatorStreamingWriter_ConcurrentSameUIDDeduplicates(t *testing.T) {
	inner := &coordinatedMockWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	writer := NewInMemoryDeduplicatorStreamingWriter(inner)
	cfg := config.PipelineConfig{}
	res := resourceWithUID("uid-same", "100")

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- writer.Write(res, broker.Add, cfg)
	}()

	select {
	case <-inner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first write to start")
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- writer.Write(res, broker.Add, cfg)
	}()

	select {
	case err := <-secondDone:
		close(inner.release)
		t.Fatalf("second concurrent write for same UID returned early (err=%v) before first finished", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(inner.release)

	require.NoError(t, <-firstDone)
	require.NoError(t, <-secondDone)
	assert.Equal(t, int32(1), inner.calls.Load(), "concurrent first writes for the same UID must write only once")
}

func TestInMemoryDeduplicatorStreamingWriter_ConcurrentSameUIDRetriesAfterFailure(t *testing.T) {
	inner := &coordinatedMockWriter{
		started:   make(chan struct{}),
		release:   make(chan struct{}),
		failFirst: true,
	}
	writer := NewInMemoryDeduplicatorStreamingWriter(inner)
	cfg := config.PipelineConfig{}
	res := resourceWithUID("uid-same-fail", "100")

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- writer.Write(res, broker.Add, cfg)
	}()

	select {
	case <-inner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first write to start")
	}

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- writer.Write(res, broker.Add, cfg)
	}()

	select {
	case err := <-secondDone:
		close(inner.release)
		t.Fatalf("second concurrent write for same UID returned early (err=%v) before first finished", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(inner.release)

	require.Error(t, <-firstDone)
	require.NoError(t, <-secondDone)
	assert.Equal(t, int32(2), inner.calls.Load(), "waiting caller must retry after the in-flight write fails")
}

func TestInMemoryDeduplicatorStreamingWriter_NilAndTypedNilGuards(t *testing.T) {
	cfg := config.PipelineConfig{}
	var nilWriter *InMemoryDeduplicatorStreamingWriter
	var typedNil *stubWriter

	invalidWriters := []*InMemoryDeduplicatorStreamingWriter{
		nilWriter,
		{},
		NewInMemoryDeduplicatorStreamingWriter(typedNil),
	}
	inputs := []model.KubernetesResource{
		resourceWithUID("uid-nil-guard", "1"),
		{},
	}

	for _, w := range invalidWriters {
		for _, res := range inputs {
			err := w.Write(res, broker.Add, cfg)
			require.Error(t, err)
			assert.Equal(t, ErrNilOutputWriterCode, meshkiterrors.GetCode(err))
		}
	}

	mock := &mockWriter{}
	zeroWriter := &InMemoryDeduplicatorStreamingWriter{realWriter: mock}
	res := resourceWithUID("uid-zero-streaming", "1")
	require.NoError(t, zeroWriter.Write(res, broker.Add, cfg))
	require.NoError(t, zeroWriter.Write(res, broker.Update, cfg))
	require.Len(t, mock.written, 1)
}

type panicOnceWriter struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (w *panicOnceWriter) Write(_ model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	if w.calls.Add(1) == 1 {
		close(w.started)
		<-w.release
		panic("simulated downstream panic")
	}
	return nil
}

func TestInMemoryDeduplicatorStreamingWriter_PanicReleasesInFlightWaiters(t *testing.T) {
	inner := &panicOnceWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	writer := NewInMemoryDeduplicatorStreamingWriter(inner)
	cfg := config.PipelineConfig{}
	res := resourceWithUID("uid-panic-1", "100")

	panicked := make(chan any, 1)
	go func() {
		defer func() {
			panicked <- recover()
		}()
		_ = writer.Write(res, broker.Add, cfg)
	}()

	awaitSignal(t, inner.started, "timed out waiting for first Write to start")

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- writer.Write(res, broker.Add, cfg)
	}()

	select {
	case err := <-secondDone:
		close(inner.release)
		t.Fatalf("second concurrent write for same UID returned early (err=%v) before first finished", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(inner.release)

	select {
	case recovered := <-panicked:
		require.Equal(t, "simulated downstream panic", recovered)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first Write panic")
	}

	select {
	case err := <-secondDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent waiter deadlocked after in-flight panic")
	}

	assert.Equal(t, int32(2), inner.calls.Load(), "waiter must retry after an in-flight panic")
}
