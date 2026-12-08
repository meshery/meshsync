package output

import (
	"sync"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

// InMemoryDeduplicatorStreamingWriter writes each unique resource once immediately upon first seeing it
type InMemoryDeduplicatorStreamingWriter struct {
	realWriter Writer

	// deduplication storage
	mu       sync.Mutex
	seenUIDs map[string]struct{}
}

// NewInMemoryDeduplicatorStreamingWriter creates a deduplicator that writes immediately and filters repeats
func NewInMemoryDeduplicatorStreamingWriter(realWriter Writer) *InMemoryDeduplicatorStreamingWriter {
	return &InMemoryDeduplicatorStreamingWriter{
		realWriter: realWriter,
		seenUIDs:   make(map[string]struct{}),
	}
}

func (w *InMemoryDeduplicatorStreamingWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	uid := ""
	if obj.KubernetesResourceMeta != nil {
		uid = obj.KubernetesResourceMeta.UID
	}

	// Case 1: No UID — treat as unique and write without touching seenUIDs.
	if uid == "" {
		return w.realWriter.Write(obj, evtype, cfg)
	}

	// Case 2: UID is present — check under lock, perform downstream I/O outside
	// the lock, and record the UID only when Write succeeds so transient
	// failures do not permanently suppress retries.
	w.mu.Lock()
	_, seen := w.seenUIDs[uid]
	w.mu.Unlock()
	if seen {
		return nil // duplicate, skip
	}

	if err := w.realWriter.Write(obj, evtype, cfg); err != nil {
		return err
	}

	w.mu.Lock()
	w.seenUIDs[uid] = struct{}{}
	w.mu.Unlock()
	return nil
}
