package output

import (
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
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
			UID: "abc-123",
		},
	}

	resource2 := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			UID: "abc-123", // same UID, should be skipped
		},
	}

	resource3 := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			UID: "def-456",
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
	assert.Equal(t, "abc-123", mock.written[0].KubernetesResourceMeta.UID)
	assert.Equal(t, "def-456", mock.written[1].KubernetesResourceMeta.UID)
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
	if obj.KubernetesResourceMeta != nil && obj.KubernetesResourceMeta.UID == w.blockUID {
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
