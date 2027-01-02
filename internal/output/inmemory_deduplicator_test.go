package output

import (
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testUID1 = "uid-1"

// mockWriter is a mock implementation of Writer that records written objects
type mockWriter struct {
	written []model.KubernetesResource
	events  []broker.EventType
	configs []config.PipelineConfig
}

func (m *mockWriter) Write(obj model.KubernetesResource, evtype broker.EventType, cfg config.PipelineConfig) error {
	m.written = append(m.written, obj)
	m.events = append(m.events, evtype)
	m.configs = append(m.configs, cfg)
	return nil
}

func TestInMemoryDeduplicatorWriter(t *testing.T) {
	mock := &mockWriter{}
	writer := NewInMemoryDeduplicatorWriter(mock)

	cfg := config.PipelineConfig{}

	// UID-based resources
	resource1 := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid: testUID1,
		},
	}
	resource1Update := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid: testUID1,
		},
	}

	resource2 := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid: "uid-2",
		},
	}

	// Resources without UID
	resourceNoUID1 := model.KubernetesResource{
		KubernetesResourceMeta: nil,
	}
	resourceNoUID2 := model.KubernetesResource{
		KubernetesResourceMeta: nil,
	}

	// Simulate writes
	assert.NoError(t, writer.Write(resource1, broker.Add, cfg))
	assert.NoError(t, writer.Write(resource1Update, broker.Update, cfg)) // should overwrite resource1
	assert.NoError(t, writer.Write(resource2, broker.Add, cfg))
	assert.NoError(t, writer.Write(resourceNoUID1, broker.Add, cfg))
	assert.NoError(t, writer.Write(resourceNoUID2, broker.Add, cfg))

	// Flush and verify results
	err := writer.Flush()
	assert.NoError(t, err)

	// Expect: 2 unique UID-based writes (resource1Update & resource2)
	//         2 separate no-UID writes
	assert.Len(t, mock.written, 4)

	// Check UID of the written resources
	uidMap := map[string]bool{}
	noUIDCount := 0

	for _, r := range mock.written {
		if r.KubernetesResourceMeta == nil {
			noUIDCount++
		} else {
			uidMap[r.KubernetesResourceMeta.Uid] = true
		}
	}

	assert.Equal(t, 2, len(uidMap))
	assert.Contains(t, uidMap, testUID1)
	assert.Contains(t, uidMap, "uid-2")
	assert.Equal(t, 2, noUIDCount)
}

func TestInMemoryDeduplicatorWriter_NilUnderlyingWriter(t *testing.T) {
	writer := NewInMemoryDeduplicatorWriter(nil)
	assert.NoError(t, writer.Write(model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{Uid: testUID1},
	}, broker.Add, config.PipelineConfig{}))

	err := writer.Flush()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "nil underlying writer")
}

type selectiveFailWriter struct {
	mu      sync.Mutex
	failUID map[string]bool
	failNil bool
	written []model.KubernetesResource
}

func (w *selectiveFailWriter) Write(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if obj.KubernetesResourceMeta == nil {
		if w.failNil {
			return meshkiterrors.New("test-transient-err", meshkiterrors.Alert, []string{"transient nil-uid write error"}, []string{"simulated failure"}, nil, nil)
		}
		w.written = append(w.written, obj)
		return nil
	}
	if w.failUID[obj.KubernetesResourceMeta.Uid] {
		return meshkiterrors.New("test-transient-err", meshkiterrors.Alert, []string{"transient write error"}, []string{obj.KubernetesResourceMeta.Uid}, nil, nil)
	}
	w.written = append(w.written, obj)
	return nil
}

func TestInMemoryDeduplicatorWriter_FlushRetainsFailedItems(t *testing.T) {
	inner := &selectiveFailWriter{
		failUID: map[string]bool{"uid-fail-1": true},
		failNil: true,
	}
	writer := NewInMemoryDeduplicatorWriter(inner)
	cfg := config.PipelineConfig{}

	require.NoError(t, writer.Write(resourceWithUID("uid-fail-1", "1"), broker.Add, cfg))
	require.NoError(t, writer.Write(resourceWithUID("uid-ok-2", "1"), broker.Add, cfg))
	require.NoError(t, writer.Write(model.KubernetesResource{KubernetesResourceMeta: nil}, broker.Add, cfg))

	err := writer.Flush()
	require.Error(t, err)
	require.Len(t, inner.written, 1, "only uid-ok-2 should have succeeded on first flush")

	// Clear transient errors and retry Flush: failed items must be retried,
	// while uid-ok-2 (already written) must not be duplicated.
	inner.mu.Lock()
	inner.failUID["uid-fail-1"] = false
	inner.failNil = false
	inner.mu.Unlock()

	require.NoError(t, writer.Flush())
	require.Len(t, inner.written, 3, "failed UID and no-UID items must be flushed on retry without duplicating succeeded items")
}

type blockingFailWriter struct {
	startOnce sync.Once
	started   chan struct{}
	release   chan struct{}
	fail      bool
	mu        sync.Mutex
	written   []model.KubernetesResource
}

func (w *blockingFailWriter) Write(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	if w.started != nil {
		w.startOnce.Do(func() {
			close(w.started)
			<-w.release
		})
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fail {
		w.fail = false
		return meshkiterrors.New("test-transient-err", meshkiterrors.Alert, []string{"transient failure"}, []string{"simulated failure"}, nil, nil)
	}
	w.written = append(w.written, obj)
	return nil
}

func TestInMemoryDeduplicatorWriter_FlushRetryDoesNotOverwriteNewerWrite(t *testing.T) {
	inner := &blockingFailWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
		fail:    true,
	}
	writer := NewInMemoryDeduplicatorWriter(inner)
	cfg := config.PipelineConfig{}

	require.NoError(t, writer.Write(resourceWithUID("uid-race-1", "v1"), broker.Add, cfg))

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- writer.Flush()
	}()

	select {
	case <-inner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Flush to enter Write")
	}

	// A newer version arrives while v1 is being flushed.
	require.NoError(t, writer.Write(resourceWithUID("uid-race-1", "v2"), broker.Update, cfg))
	close(inner.release)

	select {
	case err := <-flushDone:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Flush to return")
	}

	require.NoError(t, writer.Flush())
	require.Len(t, inner.written, 1)
	assert.Equal(t, "v2", inner.written[0].KubernetesResourceMeta.ResourceVersion)
}

func awaitSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
	}
}

func TestInMemoryDeduplicatorWriter_ConcurrentFlushDoesNotRedeliverStaleVersion(t *testing.T) {
	inner := &blockingFailWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
		fail:    true,
	}
	writer := NewInMemoryDeduplicatorWriter(inner)
	cfg := config.PipelineConfig{}

	require.NoError(t, writer.Write(resourceWithUID("uid-conc-1", "v1"), broker.Add, cfg))

	flush1Done := make(chan error, 1)
	go func() {
		flush1Done <- writer.Flush()
	}()

	awaitSignal(t, inner.started, "timed out waiting for first Flush to enter Write")

	// Newer version arrives while first Flush is blocked, then a second Flush starts concurrently.
	require.NoError(t, writer.Write(resourceWithUID("uid-conc-1", "v2"), broker.Update, cfg))

	flush2Done := make(chan error, 1)
	go func() {
		flush2Done <- writer.Flush()
	}()

	// Release first Flush; flushMu ensures second Flush waits for first Flush to requeue v1
	// (which preserves v2) and then flushes only v2 without redelivering stale v1.
	close(inner.release)

	require.Error(t, <-flush1Done)
	require.NoError(t, <-flush2Done)
	require.NoError(t, writer.Flush())

	require.Len(t, inner.written, 1)
	assert.Equal(t, "v2", inner.written[0].KubernetesResourceMeta.ResourceVersion)
}

func TestInMemoryDeduplicatorWriter_FlushRetryPreservesNoUIDOrder(t *testing.T) {
	inner := &blockingFailWriter{
		started: make(chan struct{}),
		release: make(chan struct{}),
		fail:    true,
	}
	writer := NewInMemoryDeduplicatorWriter(inner)
	cfg := config.PipelineConfig{}

	first := model.KubernetesResource{Kind: "ConfigMap", KubernetesResourceMeta: nil}
	second := model.KubernetesResource{Kind: "Secret", KubernetesResourceMeta: nil}

	require.NoError(t, writer.Write(first, broker.Add, cfg))

	flushDone := make(chan error, 1)
	go func() {
		flushDone <- writer.Flush()
	}()

	awaitSignal(t, inner.started, "timed out waiting for Flush to enter Write for no-UID item")

	// Second no-UID item arrives while the first is blocked in Flush.
	require.NoError(t, writer.Write(second, broker.Add, cfg))
	close(inner.release)

	require.Error(t, <-flushDone)

	// Retry Flush must deliver the failed first item ahead of the second item.
	require.NoError(t, writer.Flush())
	require.Len(t, inner.written, 2)
	assert.Equal(t, "ConfigMap", inner.written[0].Kind)
	assert.Equal(t, "Secret", inner.written[1].Kind)
}

func TestInMemoryDeduplicatorWriter_NilAndZeroValueGuards(t *testing.T) {
	cfg := config.PipelineConfig{}

	var nilWriter *InMemoryDeduplicatorWriter
	writeErr := nilWriter.Write(resourceWithUID(testUID1, "1"), broker.Add, cfg)
	require.Error(t, writeErr)
	assert.Equal(t, ErrNilOutputWriterCode, meshkiterrors.GetCode(writeErr))

	flushErr := nilWriter.Flush()
	require.Error(t, flushErr)
	assert.Equal(t, ErrNilOutputWriterCode, meshkiterrors.GetCode(flushErr))

	mock := &mockWriter{}
	zeroWriter := &InMemoryDeduplicatorWriter{realWritter: mock}
	require.NoError(t, zeroWriter.Write(resourceWithUID("uid-zero", "1"), broker.Add, cfg))
	require.NoError(t, zeroWriter.Flush())
	require.Len(t, mock.written, 1)

	var typedNil *stubWriter
	typedNilWrapper := NewInMemoryDeduplicatorWriter(typedNil)
	require.NoError(t, typedNilWrapper.Write(resourceWithUID("uid-typed-nil", "1"), broker.Add, cfg))
	err := typedNilWrapper.Flush()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nil underlying writer")
	assert.Contains(t, typedNilWrapper.storage, "uid-typed-nil")
}
