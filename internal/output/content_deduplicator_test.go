package output

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
)

// resourceWithUID builds a resource carrying the given UID. resourceVersion is
// folded into the payload so callers can produce two values with the same UID
// but different serialized content.
func resourceWithUID(uid, resourceVersion string) model.KubernetesResource {
	return model.KubernetesResource{
		Kind: "Pod",
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid:             uid,
			ResourceVersion: resourceVersion,
		},
	}
}

func TestContentDeduplicatorWriter_SkipsByteIdentical(t *testing.T) {
	mock := &mockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	cfg := config.PipelineConfig{}

	res := resourceWithUID("uid-1", "100")

	// First ADD publishes; second identical UPDATE is byte-identical and skipped.
	assert.NoError(t, writer.Write(res, broker.Add, cfg))
	assert.NoError(t, writer.Write(res, broker.Update, cfg))
	assert.NoError(t, writer.Write(res, broker.Update, cfg))

	assert.Len(t, mock.written, 1)
	assert.Equal(t, broker.Add, mock.events[0])
}

func TestContentDeduplicatorWriter_RepublishesOnChange(t *testing.T) {
	mock := &mockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	cfg := config.PipelineConfig{}

	// Same UID, changing content each time: every write must be forwarded.
	assert.NoError(t, writer.Write(resourceWithUID("uid-1", "100"), broker.Add, cfg))
	assert.NoError(t, writer.Write(resourceWithUID("uid-1", "101"), broker.Update, cfg))
	assert.NoError(t, writer.Write(resourceWithUID("uid-1", "102"), broker.Update, cfg))

	assert.Len(t, mock.written, 3)

	// A repeat of the last content is then suppressed, proving the stored hash
	// tracks the most recent payload.
	assert.NoError(t, writer.Write(resourceWithUID("uid-1", "102"), broker.Update, cfg))
	assert.Len(t, mock.written, 3)
}

func TestContentDeduplicatorWriter_AlwaysEmitsDeleteAndEvicts(t *testing.T) {
	mock := &mockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	cfg := config.PipelineConfig{}

	res := resourceWithUID("uid-1", "100")

	assert.NoError(t, writer.Write(res, broker.Add, cfg))    // published
	assert.NoError(t, writer.Write(res, broker.Delete, cfg)) // always published
	// A DELETE with content identical to a prior publish must still go out.
	assert.NoError(t, writer.Write(res, broker.Delete, cfg))

	assert.Len(t, mock.written, 3)
	assert.Equal(t, broker.Add, mock.events[0])
	assert.Equal(t, broker.Delete, mock.events[1])
	assert.Equal(t, broker.Delete, mock.events[2])

	// Eviction check: after DELETE, re-adding the same UID with the SAME content
	// as the original ADD must republish (the hash was evicted, not retained).
	mock2 := &mockWriter{}
	writer2 := NewContentDeduplicatorWriter(mock2)
	assert.NoError(t, writer2.Write(res, broker.Add, cfg))
	assert.NoError(t, writer2.Write(res, broker.Delete, cfg))
	assert.NoError(t, writer2.Write(res, broker.Add, cfg)) // re-created UID, fresh publish
	assert.Len(t, mock2.written, 3)
	assert.Equal(t, broker.Add, mock2.events[2])

	// After re-add following DELETE, the UID should be present again in the map.
	assert.True(t, hasCachedEntry(writer2, "uid-1", ""), "re-add after delete should have re-populated the UID")
}

func hasCachedEntry(w *ContentDeduplicatorWriter, uid, publishTo string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, present := w.entries[contentDedupKey{uid: uid, publishTo: publishTo}]
	return present
}

func cachedEntryCount(w *ContentDeduplicatorWriter) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.entries)
}

func TestContentDeduplicatorWriter_MapBoundedByDelete(t *testing.T) {
	mock := &mockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	cfg := config.PipelineConfig{}

	res := resourceWithUID("uid-1", "100")
	assert.NoError(t, writer.Write(res, broker.Add, cfg))

	assert.True(t, hasCachedEntry(writer, "uid-1", ""))

	assert.NoError(t, writer.Write(res, broker.Delete, cfg))

	assert.False(t, hasCachedEntry(writer, "uid-1", ""), "DELETE must evict the UID from the map")
	assert.Equal(t, 0, cachedEntryCount(writer))
}

func TestContentDeduplicatorWriter_NeverDedupsEmptyUID(t *testing.T) {
	mock := &mockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	cfg := config.PipelineConfig{}

	// Nil metadata and empty-string UID are both treated as "no UID" and must
	// always be forwarded, even for byte-identical repeats.
	noMeta := model.KubernetesResource{KubernetesResourceMeta: nil}
	emptyUID := model.KubernetesResource{
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{Uid: ""},
	}

	assert.NoError(t, writer.Write(noMeta, broker.Add, cfg))
	assert.NoError(t, writer.Write(noMeta, broker.Add, cfg))
	assert.NoError(t, writer.Write(emptyUID, broker.Update, cfg))
	assert.NoError(t, writer.Write(emptyUID, broker.Update, cfg))

	assert.Len(t, mock.written, 4)

	// Empty-UID resources must never populate the dedup map.
	assert.Equal(t, 0, cachedEntryCount(writer))
}

func TestContentDeduplicatorWriter_DistinctUIDsIndependent(t *testing.T) {
	mock := &mockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	cfg := config.PipelineConfig{}

	// Identical content on two different UIDs must both publish: dedup is
	// per-UID, not global content dedup.
	a := resourceWithUID("uid-a", "100")
	b := resourceWithUID("uid-b", "100")

	assert.NoError(t, writer.Write(a, broker.Add, cfg))
	assert.NoError(t, writer.Write(b, broker.Add, cfg))
	// Repeats of each are then suppressed.
	assert.NoError(t, writer.Write(a, broker.Update, cfg))
	assert.NoError(t, writer.Write(b, broker.Update, cfg))

	assert.Len(t, mock.written, 2)
}

// TestContentDeduplicatorWriter_ConcurrentWrites exercises the mutex under the
// race detector. Each goroutine owns a distinct UID and writes the same content
// repeatedly; exactly one publish per UID must survive dedup.
func TestContentDeduplicatorWriter_ConcurrentWrites(t *testing.T) {
	mock := &lockingMockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	cfg := config.PipelineConfig{}

	const goroutines = 16
	const perGoroutine = 50

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			res := resourceWithUID(fmt.Sprintf("uid-%d", id), "100")
			for i := 0; i < perGoroutine; i++ {
				assert.NoError(t, writer.Write(res, broker.Update, cfg))
			}
		}(g)
	}
	wg.Wait()

	assert.Equal(t, goroutines, mock.count())
}

// lockingMockWriter is a minimal thread-safe Writer for the concurrency test;
// the package-shared mockWriter is not safe for concurrent use.
type lockingMockWriter struct {
	mu      sync.Mutex
	written int
}

func (m *lockingMockWriter) Write(_ model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	m.mu.Lock()
	m.written++
	m.mu.Unlock()
	return nil
}

func (m *lockingMockWriter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.written
}

// failableWriter fails its next Write once when failNext is set, then succeeds.
type failableWriter struct {
	failNext bool
	calls    int
}

func (w *failableWriter) Write(_ model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	w.calls++
	if w.failNext {
		w.failNext = false
		return fmt.Errorf("downstream write failed")
	}
	return nil
}

// A failed downstream publish must not record the hash, or a retry of the same
// payload would be wrongly suppressed as a duplicate that never actually shipped.
func TestContentDeduplicatorWriter_FailedWriteNotRecorded(t *testing.T) {
	inner := &failableWriter{failNext: true}
	writer := NewContentDeduplicatorWriter(inner)
	cfg := config.PipelineConfig{}
	res := resourceWithUID("uid-1", "100")

	// First publish fails downstream: the error propagates and the hash is not recorded.
	assert.Error(t, writer.Write(res, broker.Add, cfg))
	assert.False(t, hasCachedEntry(writer, "uid-1", ""), "a failed publish must not record the hash")

	// Retry with the identical payload must reach the downstream writer (not be suppressed).
	assert.NoError(t, writer.Write(res, broker.Update, cfg))
	assert.Equal(t, 2, inner.calls, "retry after a failed publish should re-reach the downstream writer")

	// After the successful publish the hash is recorded, so an identical write is skipped.
	assert.NoError(t, writer.Write(res, broker.Update, cfg))
	assert.Equal(t, 2, inner.calls, "byte-identical write after a successful publish should be suppressed")
}

type blockingSameUIDWriter struct {
	startOnce  sync.Once
	addStarted chan struct{}
	releaseAdd chan struct{}

	mu     sync.Mutex
	events []broker.EventType
	rvs    []string
}

func (b *blockingSameUIDWriter) Write(obj model.KubernetesResource, evtype broker.EventType, _ config.PipelineConfig) error {
	if evtype == broker.Add && b.addStarted != nil && b.releaseAdd != nil {
		b.startOnce.Do(func() {
			close(b.addStarted)
			<-b.releaseAdd
		})
	}
	b.mu.Lock()
	b.events = append(b.events, evtype)
	if obj.KubernetesResourceMeta != nil {
		b.rvs = append(b.rvs, obj.KubernetesResourceMeta.ResourceVersion)
	}
	b.mu.Unlock()
	return nil
}

func (b *blockingSameUIDWriter) recordedEvents() []broker.EventType {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]broker.EventType(nil), b.events...)
}

func (b *blockingSameUIDWriter) recordedRVs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.rvs...)
}

// TestContentDeduplicatorWriter_DeleteDuringInFlightAddNotResurrected verifies
// that a DELETE arriving while an ADD for the same UID is in flight is serialized
// rather than allowing the completing ADD to resurrect the deleted UID hash.
func TestContentDeduplicatorWriter_DeleteDuringInFlightAddNotResurrected(t *testing.T) {
	const revInitial = "v1"
	inner := &blockingSameUIDWriter{
		addStarted: make(chan struct{}),
		releaseAdd: make(chan struct{}),
	}
	writer := NewContentDeduplicatorWriter(inner)
	cfg := config.PipelineConfig{}
	res := resourceWithUID("uid-race", revInitial)

	addErr := make(chan error, 1)
	go func() {
		addErr <- writer.Write(res, broker.Add, cfg)
	}()

	<-inner.addStarted

	delDone := make(chan error, 1)
	go func() {
		delDone <- writer.Write(res, broker.Delete, cfg)
	}()

	close(inner.releaseAdd)
	assert.NoError(t, <-addErr)
	assert.NoError(t, <-delDone)

	assert.False(t, hasCachedEntry(writer, "uid-race", ""), "completed ADD must not resurrect deleted UID cache entry")

	assert.NoError(t, writer.Write(res, broker.Add, cfg))
	assert.Equal(t, []broker.EventType{broker.Add, broker.Delete, broker.Add}, inner.recordedEvents())
}

// TestContentDeduplicatorWriter_ConcurrentSameUIDSerializesUpdates ensures two
// concurrent updates for the same UID do not record an older version's hash
// after a newer version has already written downstream.
func TestContentDeduplicatorWriter_ConcurrentSameUIDSerializesUpdates(t *testing.T) {
	const (
		revFirst  = "rv1"
		revSecond = "rv2"
	)
	inner := &blockingSameUIDWriter{
		addStarted: make(chan struct{}),
		releaseAdd: make(chan struct{}),
	}
	writer := NewContentDeduplicatorWriter(inner)
	cfg := config.PipelineConfig{}
	v1 := resourceWithUID("uid-ver", revFirst)
	v2 := resourceWithUID("uid-ver", revSecond)

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- writer.Write(v1, broker.Add, cfg)
	}()
	<-inner.addStarted

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- writer.Write(v2, broker.Update, cfg)
	}()

	close(inner.releaseAdd)
	assert.NoError(t, <-firstDone)
	assert.NoError(t, <-secondDone)

	// Cached hash must match v2 (last executed), so repeating v2 skips while
	// reverting to v1 must publish.
	assert.NoError(t, writer.Write(v2, broker.Update, cfg))
	assert.NoError(t, writer.Write(v1, broker.Update, cfg))
	assert.Equal(t, []string{revFirst, revSecond, revFirst}, inner.recordedRVs())
}

func TestContentDeduplicatorWriter_DistinctPublishSubjectsIndependent(t *testing.T) {
	mock := &mockWriter{}
	writer := NewContentDeduplicatorWriter(mock)
	res := resourceWithUID("uid-1", "100")

	const subjectA = "meshery.subject.a"
	const subjectB = "meshery.subject.b"

	assert.NoError(t, writer.Write(res, broker.Add, config.PipelineConfig{PublishTo: subjectA}))
	assert.NoError(t, writer.Write(res, broker.Add, config.PipelineConfig{PublishTo: subjectB}))
	assert.NoError(t, writer.Write(res, broker.Update, config.PipelineConfig{PublishTo: subjectA}))

	assert.Len(t, mock.written, 2, "identical UID on distinct PublishTo subjects must not suppress each other")
}

func TestContentDeduplicatorWriter_LRUBoundAndReset(t *testing.T) {
	const lruRev = "lru-1"
	mock := &mockWriter{}
	writer := newContentDeduplicatorWriterWithLimit(mock, 2)
	cfg := config.PipelineConfig{}

	a := resourceWithUID("uid-lru-a", lruRev)
	b := resourceWithUID("uid-lru-b", lruRev)
	c := resourceWithUID("uid-lru-c", lruRev)

	assert.NoError(t, writer.Write(a, broker.Add, cfg))
	assert.NoError(t, writer.Write(b, broker.Add, cfg))
	// Refresh uid-lru-a so uid-lru-b becomes the LRU entry.
	assert.NoError(t, writer.Write(a, broker.Update, cfg))
	assert.NoError(t, writer.Write(c, broker.Add, cfg))

	assert.Equal(t, 2, cachedEntryCount(writer))
	assert.False(t, hasCachedEntry(writer, "uid-lru-b", ""), "least recently used entry should be evicted")

	writer.Reset()
	assert.Equal(t, 0, cachedEntryCount(writer))
	assert.NoError(t, writer.Write(a, broker.Add, cfg))
	assert.Len(t, mock.written, 4, "Reset must allow previously cached UIDs to publish fresh")
}

func TestContentDeduplicatorWriter_NilSafety(t *testing.T) {
	var nilWriter *ContentDeduplicatorWriter
	nilWriter.Reset()
	assert.Error(t, nilWriter.Write(resourceWithUID("uid-1", "100"), broker.Add, config.PipelineConfig{}))

	zeroWriter := &ContentDeduplicatorWriter{}
	assert.Error(t, zeroWriter.Write(resourceWithUID("uid-1", "100"), broker.Add, config.PipelineConfig{}))
}

func TestResetForwardsThroughProcessorAndCompositeWriter(t *testing.T) {
	mockA := &mockWriter{}
	mockB := &mockWriter{}
	dedupA := NewContentDeduplicatorWriter(mockA)
	dedupB := NewContentDeduplicatorWriter(mockB)
	composite := NewCompositeWriter(dedupA, dedupB)
	processor := NewProcessor()
	processor.SetOutput(composite)

	cfg := config.PipelineConfig{PublishTo: "meshery.meshsync.core"}
	res := resourceWithUID("uid-forward-1", "rv-1")

	assert.NoError(t, processor.Write(res, broker.Add, cfg))
	assert.NoError(t, processor.Write(res, broker.Update, cfg))
	assert.Len(t, mockA.written, 1, "steady-state duplicate should be suppressed on child A")
	assert.Len(t, mockB.written, 1, "steady-state duplicate should be suppressed on child B")

	processor.Reset()

	assert.NoError(t, processor.Write(res, broker.Add, cfg))
	assert.Len(t, mockA.written, 2, "Reset must forward through Processor and CompositeWriter to child A")
	assert.Len(t, mockB.written, 2, "Reset must forward through Processor and CompositeWriter to child B")

	assert.NoError(t, processor.Write(res, broker.Update, cfg))
	assert.Len(t, mockA.written, 2, "duplicate after reset must be suppressed again on child A")
	assert.Len(t, mockB.written, 2, "duplicate after reset must be suppressed again on child B")

	var nilProcessor *Processor
	nilProcessor.Reset()
	var nilComposite *CompositeWriter
	nilComposite.Reset()
	NewProcessor().Reset()
}

func TestContentDeduplicatorStats(t *testing.T) {
	var nilWriter *ContentDeduplicatorWriter
	assert.Equal(t, DedupStats{}, nilWriter.Stats())

	mock := &mockWriter{}
	w := newContentDeduplicatorWriterWithLimit(mock, 2)
	cfg := config.PipelineConfig{PublishTo: "subject"}

	// Initial Add forwarded, identical Update suppressed.
	assert.NoError(t, w.Write(resourceWithUID("u1", "1"), broker.Add, cfg))
	assert.NoError(t, w.Write(resourceWithUID("u1", "1"), broker.Update, cfg))
	// No-UID write always forwarded.
	assert.NoError(t, w.Write(model.KubernetesResource{Kind: testQueueKindPod}, broker.Add, cfg))
	// Fill cache and trigger one LRU eviction.
	assert.NoError(t, w.Write(resourceWithUID("u2", "1"), broker.Add, cfg))
	assert.NoError(t, w.Write(resourceWithUID("u3", "1"), broker.Add, cfg))
	// Delete always forwarded.
	assert.NoError(t, w.Write(resourceWithUID("u3", "1"), broker.Delete, cfg))

	stats := w.Stats()
	assert.Equal(t, int64(5), stats.ForwardedTotal)
	assert.Equal(t, int64(1), stats.SuppressedTotal)
	assert.Equal(t, int64(1), stats.EvictionsTotal)
	assert.Equal(t, int64(0), stats.ResetsTotal)
	assert.Equal(t, 1, stats.CacheEntries)
	assert.Equal(t, 2, stats.CacheMaxEntries)

	w.Reset()
	afterReset := w.Stats()
	assert.Equal(t, int64(1), afterReset.ResetsTotal)
	assert.Equal(t, 0, afterReset.CacheEntries)

	// Failed writes must not increment ForwardedTotal on any path.
	failing := newContentDeduplicatorWriterWithLimit(failingDedupWriter{err: fmt.Errorf("broker down")}, 2)
	assert.Error(t, failing.Write(resourceWithUID("u1", "1"), broker.Add, cfg))
	assert.Error(t, failing.Write(model.KubernetesResource{Kind: testQueueKindPod}, broker.Add, cfg))
	assert.Error(t, failing.Write(resourceWithUID("u1", "1"), broker.Delete, cfg))
	assert.Equal(t, int64(0), failing.Stats().ForwardedTotal)
}

type failingDedupWriter struct{ err error }

func (w failingDedupWriter) Write(model.KubernetesResource, broker.EventType, config.PipelineConfig) error {
	return w.err
}

func startStatsReader(t *testing.T, w *ContentDeduplicatorWriter, reads *atomic.Int64) func() {
	t.Helper()
	firstRead := make(chan struct{})
	var signalOnce sync.Once
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = w.Stats()
				reads.Add(1)
				signalOnce.Do(func() { close(firstRead) })
			}
		}
	}()
	stop := func() {
		close(done)
		wg.Wait()
	}
	select {
	case <-firstRead:
		return stop
	case <-time.After(time.Second):
		stop()
		t.Fatal("timed out waiting for first Stats() read")
		return func() {}
	}
}

func TestContentDeduplicatorStats_ConcurrentRace(t *testing.T) {
	mock := &mockWriter{}
	w := newContentDeduplicatorWriterWithLimit(mock, 4)
	cfg := config.PipelineConfig{PublishTo: "subject"}

	var reads atomic.Int64
	stop := startStatsReader(t, w, &reads)

	readsBeforeMutations := reads.Load()
	deadline := time.Now().Add(time.Second)
	for i := 0; i < 20 || reads.Load() == readsBeforeMutations; i++ {
		if i >= 20 && time.Now().After(deadline) {
			stop()
			t.Fatal("timed out waiting for concurrent Stats() read during mutations")
		}
		uid := fmt.Sprintf("u%d", i%6)
		assert.NoError(t, w.Write(resourceWithUID(uid, "1"), broker.Add, cfg))
		if i%5 == 0 {
			w.Reset()
		}
	}
	stop()
	assert.Greater(t, reads.Load(), readsBeforeMutations)
}
