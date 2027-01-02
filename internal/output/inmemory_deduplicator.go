package output

import (
	"errors"
	"sync"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

var (
	errNilDeduplicatorWriter = errors.New("in-memory deduplicator writer: nil writer")
	errNilUnderlyingWriter   = errors.New("in-memory deduplicator writer: nil underlying writer")
)

// instead of direct write to output destination
// InMemoryDeduplicatorWriter collects data in memory identifying entity by metadata.uid
// and write to output only on program exit
type InMemoryDeduplicatorWriter struct {
	realWritter Writer

	mu      sync.Mutex
	flushMu sync.Mutex

	// for this entities for which model.KubernetesResource.KubernetesResourceMeta != nil
	storage map[string]*inMemoryDeduplicatorContainer
	// as model.KubernetesResource.KubernetesResourceMeta could be nil
	// treat such entities as unique
	// and just put them in this slice
	storageIfNoMetaUID []*inMemoryDeduplicatorContainer
}

func NewInMemoryDeduplicatorWriter(realWritter Writer) *InMemoryDeduplicatorWriter {
	return &InMemoryDeduplicatorWriter{
		realWritter:        realWritter,
		storage:            make(map[string]*inMemoryDeduplicatorContainer),
		storageIfNoMetaUID: make([]*inMemoryDeduplicatorContainer, 0, 128),
	}
}

func (w *InMemoryDeduplicatorWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	config config.PipelineConfig,
) error {
	if w == nil {
		return errNilDeduplicatorWriter
	}

	uid := ""
	if obj.KubernetesResourceMeta != nil {
		uid = obj.KubernetesResourceMeta.Uid
	}

	entity := &inMemoryDeduplicatorContainer{
		obj:    obj,
		evtype: evtype,
		config: config,
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if uid != "" {
		if w.storage == nil {
			w.storage = make(map[string]*inMemoryDeduplicatorContainer)
		}
		w.storage[uid] = entity
	} else {
		w.storageIfNoMetaUID = append(w.storageIfNoMetaUID, entity)
	}

	return nil
}

func (w *InMemoryDeduplicatorWriter) Flush() error {
	if w == nil {
		return errNilDeduplicatorWriter
	}
	if isNil(w.realWritter) {
		return errNilUnderlyingWriter
	}

	// Serialize concurrent Flush calls without holding w.mu across I/O so Write
	// never blocks on Flush, while preventing a second Flush from flushing a
	// newer version (v2) before an earlier failed Flush requeues stale (v1).
	w.flushMu.Lock()
	defer w.flushMu.Unlock()

	w.mu.Lock()
	// Quickly copy the data and reset the maps under lock.
	storageToFlush := w.storage
	storageIfNoMetaUIDToFlush := w.storageIfNoMetaUID
	w.storage = make(map[string]*inMemoryDeduplicatorContainer)
	w.storageIfNoMetaUID = make([]*inMemoryDeduplicatorContainer, 0, cap(w.storageIfNoMetaUID))
	w.mu.Unlock()

	errs := make([]error, 0, len(storageToFlush)+len(storageIfNoMetaUIDToFlush))
	failedStorage := make(map[string]*inMemoryDeduplicatorContainer)
	var failedNoUID []*inMemoryDeduplicatorContainer

	// Perform slow I/O operations on the copied data without holding the lock.
	for uid, v := range storageToFlush {
		if err := w.realWritter.Write(v.obj, v.evtype, v.config); err != nil {
			errs = append(errs, err)
			failedStorage[uid] = v
		}
	}

	for _, v := range storageIfNoMetaUIDToFlush {
		if err := w.realWritter.Write(v.obj, v.evtype, v.config); err != nil {
			errs = append(errs, err)
			failedNoUID = append(failedNoUID, v)
		}
	}

	w.requeueFailed(failedStorage, failedNoUID)

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

// requeueFailed restores items whose downstream write failed so a subsequent
// Flush retries them. Retention is deliberately unbounded to avoid silent data
// loss during transient outages (UID-keyed entries stay bounded by distinct
// UIDs, while no-UID entries accumulate across failures); callers are expected
// to bound Flush retry frequency.
func (w *InMemoryDeduplicatorWriter) requeueFailed(
	failedStorage map[string]*inMemoryDeduplicatorContainer,
	failedNoUID []*inMemoryDeduplicatorContainer,
) {
	if len(failedStorage) == 0 && len(failedNoUID) == 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(failedStorage) > 0 && w.storage == nil {
		w.storage = make(map[string]*inMemoryDeduplicatorContainer)
	}
	for uid, v := range failedStorage {
		// Preserve any newer Write for this UID that arrived while Flush was in flight.
		if _, newerExists := w.storage[uid]; !newerExists {
			w.storage[uid] = v
		}
	}
	if len(failedNoUID) > 0 {
		// Prepend failed no-UID items ahead of anything written while Flush was
		// in flight so retry preserves original arrival order.
		w.storageIfNoMetaUID = append(failedNoUID, w.storageIfNoMetaUID...)
	}
}

type inMemoryDeduplicatorContainer struct {
	obj    model.KubernetesResource
	evtype broker.EventType
	config config.PipelineConfig
}
