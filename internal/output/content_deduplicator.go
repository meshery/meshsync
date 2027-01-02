package output

import (
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

const defaultMaxContentDedupEntries = 10000

type contentDedupKey struct {
	uid       string
	publishTo string
}

type contentHashEntry struct {
	key  contentDedupKey
	hash [sha256.Size]byte
	elem *list.Element
}

// DedupStats is a read-only snapshot of ContentDeduplicatorWriter counters
// and cache occupancy for exposition endpoints such as GET /metrics. It
// contains numeric telemetry only - no UIDs, subjects, hashes, or payloads.
// ForwardedTotal counts writes that succeeded on the underlying writer.
type DedupStats struct {
	ForwardedTotal  int64
	SuppressedTotal int64
	EvictionsTotal  int64
	ResetsTotal     int64
	HashErrorsTotal int64
	CacheEntries    int
	CacheMaxEntries int
}

// ContentDeduplicatorWriter is a streaming output wrapper that suppresses
// byte-identical republishes of the SAME resource on the broker path.
//
// It keys resources by KubernetesResourceMeta.UID and remembers a sha256 hash
// of the last payload published for that UID. On ADD/UPDATE, if the incoming
// payload hashes to the same value already recorded for the UID, the write is
// skipped; otherwise it is forwarded and the recorded hash is updated. This is
// a bandwidth/DB-write optimisation on top of the resourceVersion-based
// suppression already performed in the informer UpdateFunc: two distinct
// resourceVersions can still carry identical wire content (e.g. status churn
// that normalises away), and only a content hash catches those.
//
// The full object is always forwarded when it IS published: this wrapper never
// rewrites the wire format into a delta/patch, because Meshery Server consumes
// full objects from these subjects.
//
// Invariants that keep this safe:
//   - DELETE is ALWAYS forwarded and evicts the UID from the map. Eviction
//     bounds the map to the set of currently-live UIDs and guarantees that a
//     re-created object (same UID reused, or a new UID) republishes fresh.
//   - Resources with an empty/absent UID are never deduplicated; each is
//     forwarded as-is (mirrors InMemoryDeduplicatorStreamingWriter).
//   - Ordering and event semantics are preserved: this is a pass-through filter,
//     it never reorders, batches, or defers events.
//
// NOTE on informer resyncs: the broker writer (and therefore this wrapper)
// persists across informer resyncs - a resync recreates the informer factory
// but not the output writer. Because a resync is also a recovery path,
// Handler.restartDiscovery calls Reset() (via ResettableWriter) after the
// previous queue has drained and before the new discovery run starts, so
// unchanged objects republish fresh on resync while steady-state duplicates
// remain suppressed. Content deduplication remains opt-in
// (see config.EnvBrokerContentDedup) and OFF by default.
type ContentDeduplicatorWriter struct {
	realWriter Writer
	maxEntries int

	forwarded  atomic.Int64
	suppressed atomic.Int64
	evictions  atomic.Int64
	resets     atomic.Int64
	hashErrors atomic.Int64

	mu sync.Mutex
	// entries stores the sha256 of the last payload published per (UID, PublishTo)
	// key. Entries are added/updated on ADD/UPDATE, removed on DELETE, and LRU-bounded
	// by maxEntries so filtered DELETEs cannot grow the map without bound.
	entries  map[contentDedupKey]*contentHashEntry
	lru      *list.List
	inFlight map[contentDedupKey]chan struct{}
	epoch    uint64
}

// NewContentDeduplicatorWriter wraps realWriter with content-hash
// deduplication keyed by (resource UID, PublishTo subject).
func NewContentDeduplicatorWriter(realWriter Writer) *ContentDeduplicatorWriter {
	return newContentDeduplicatorWriterWithLimit(realWriter, defaultMaxContentDedupEntries)
}

func newContentDeduplicatorWriterWithLimit(realWriter Writer, maxEntries int) *ContentDeduplicatorWriter {
	if maxEntries <= 0 {
		maxEntries = defaultMaxContentDedupEntries
	}
	return &ContentDeduplicatorWriter{
		realWriter: realWriter,
		maxEntries: maxEntries,
		entries:    make(map[contentDedupKey]*contentHashEntry),
		lru:        list.New(),
		inFlight:   make(map[contentDedupKey]chan struct{}),
	}
}

var _ ResettableWriter = (*ContentDeduplicatorWriter)(nil)

// Reset clears cached hashes so subsequent writes republish fresh.
func (w *ContentDeduplicatorWriter) Reset() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.epoch++
	w.entries = make(map[contentDedupKey]*contentHashEntry)
	w.lru = list.New()
	w.mu.Unlock()
	w.resets.Add(1)
}

// Stats returns a point-in-time snapshot of deduplication counters and cache
// occupancy without exposing any resource identifiers, subjects, or hashes.
func (w *ContentDeduplicatorWriter) Stats() DedupStats {
	if w == nil {
		return DedupStats{}
	}
	w.mu.Lock()
	entries := len(w.entries)
	maxEntries := w.maxEntries
	w.mu.Unlock()
	if maxEntries <= 0 {
		maxEntries = defaultMaxContentDedupEntries
	}
	return DedupStats{
		ForwardedTotal:  w.forwarded.Load(),
		SuppressedTotal: w.suppressed.Load(),
		EvictionsTotal:  w.evictions.Load(),
		ResetsTotal:     w.resets.Load(),
		HashErrorsTotal: w.hashErrors.Load(),
		CacheEntries:    entries,
		CacheMaxEntries: maxEntries,
	}
}

func (w *ContentDeduplicatorWriter) ensureInitLocked() {
	if w.entries == nil {
		w.entries = make(map[contentDedupKey]*contentHashEntry)
	}
	if w.lru == nil {
		w.lru = list.New()
	}
	if w.inFlight == nil {
		w.inFlight = make(map[contentDedupKey]chan struct{})
	}
	if w.maxEntries <= 0 {
		w.maxEntries = defaultMaxContentDedupEntries
	}
}

func (w *ContentDeduplicatorWriter) acquireKey(key contentDedupKey) (chan struct{}, uint64) {
	for {
		w.mu.Lock()
		w.ensureInitLocked()
		if waitCh, busy := w.inFlight[key]; busy {
			w.mu.Unlock()
			<-waitCh
			continue
		}
		doneCh := make(chan struct{})
		w.inFlight[key] = doneCh
		epoch := w.epoch
		w.mu.Unlock()
		return doneCh, epoch
	}
}

func (w *ContentDeduplicatorWriter) releaseKey(key contentDedupKey, doneCh chan struct{}) {
	w.mu.Lock()
	delete(w.inFlight, key)
	close(doneCh)
	w.mu.Unlock()
}

func (w *ContentDeduplicatorWriter) deleteLocked(key contentDedupKey) {
	if existing, ok := w.entries[key]; ok {
		if existing.elem != nil && w.lru != nil {
			w.lru.Remove(existing.elem)
		}
		delete(w.entries, key)
	}
}

func (w *ContentDeduplicatorWriter) recordLocked(key contentDedupKey, hash [sha256.Size]byte) {
	w.ensureInitLocked()
	if existing, ok := w.entries[key]; ok {
		existing.hash = hash
		w.lru.MoveToFront(existing.elem)
		return
	}
	elem := w.lru.PushFront(key)
	w.entries[key] = &contentHashEntry{
		key:  key,
		hash: hash,
		elem: elem,
	}
	for w.lru.Len() > w.maxEntries {
		oldest := w.lru.Back()
		if oldest == nil {
			break
		}
		oldestKey, ok := oldest.Value.(contentDedupKey)
		w.lru.Remove(oldest)
		if ok {
			delete(w.entries, oldestKey)
			w.evictions.Add(1)
		}
	}
}

func (w *ContentDeduplicatorWriter) matchesCachedHash(key contentDedupKey, hash [sha256.Size]byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ensureInitLocked()
	existing, ok := w.entries[key]
	if !ok || existing.hash != hash {
		return false
	}
	if existing.elem != nil {
		w.lru.MoveToFront(existing.elem)
	}
	return true
}

func (w *ContentDeduplicatorWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	if w == nil || isNil(w.realWriter) {
		return ErrNilOutputWriter()
	}

	uid := ""
	if obj.KubernetesResourceMeta != nil {
		uid = obj.KubernetesResourceMeta.Uid
	}

	// No UID: cannot be tracked reliably, so always forward (never dedup).
	if uid == "" {
		if err := w.realWriter.Write(obj, evtype, cfg); err != nil {
			return err
		}
		w.forwarded.Add(1)
		return nil
	}

	key := contentDedupKey{uid: uid, publishTo: cfg.PublishTo}

	// Serialize concurrent operations per (UID, PublishTo) key so a DELETE
	// cannot race with an in-flight ADD/UPDATE and later writes cannot overwrite
	// newer payload hashes out of order.
	if evtype == broker.Delete {
		return w.writeAndEvict(key, obj, evtype, cfg)
	}

	// Hash outside any lock so JSON marshaling stays parallel across callers.
	hash, err := hashResource(obj)
	if err != nil {
		w.hashErrors.Add(1)
		return w.writeAndEvict(key, obj, evtype, cfg)
	}
	return w.writeHashed(key, hash, obj, evtype, cfg)
}

func (w *ContentDeduplicatorWriter) writeAndEvict(
	key contentDedupKey,
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	doneCh, _ := w.acquireKey(key)
	defer w.releaseKey(key, doneCh)

	w.mu.Lock()
	w.ensureInitLocked()
	w.deleteLocked(key)
	w.mu.Unlock()

	if err := w.realWriter.Write(obj, evtype, cfg); err != nil {
		return err
	}
	w.forwarded.Add(1)
	return nil
}

func (w *ContentDeduplicatorWriter) writeHashed(
	key contentDedupKey,
	hash [sha256.Size]byte,
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	doneCh, startEpoch := w.acquireKey(key)
	defer w.releaseKey(key, doneCh)

	if w.matchesCachedHash(key, hash) {
		w.suppressed.Add(1)
		return nil
	}

	// Publish first, then record the hash and increment ForwardedTotal only on
	// success so a failed write can be retried cleanly.
	if err := w.realWriter.Write(obj, evtype, cfg); err != nil {
		return err
	}
	w.forwarded.Add(1)

	w.mu.Lock()
	if w.epoch == startEpoch {
		w.recordLocked(key, hash)
	}
	w.mu.Unlock()
	return nil
}

// hashResource returns the sha256 of the JSON encoding of obj. json.Marshal is
// deterministic for a given value (struct fields in declaration order, map keys
// sorted), and the object is the same value that meshkit marshals onto the wire,
// so identical published payloads hash identically.
func hashResource(obj model.KubernetesResource) ([sha256.Size]byte, error) {
	data, err := json.Marshal(obj)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(data), nil
}
