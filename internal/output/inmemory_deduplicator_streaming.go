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
	inFlight map[string]chan struct{}
}

// NewInMemoryDeduplicatorStreamingWriter creates a deduplicator that writes immediately and filters repeats
func NewInMemoryDeduplicatorStreamingWriter(realWriter Writer) *InMemoryDeduplicatorStreamingWriter {
	return &InMemoryDeduplicatorStreamingWriter{
		realWriter: realWriter,
		seenUIDs:   make(map[string]struct{}),
		inFlight:   make(map[string]chan struct{}),
	}
}

func (w *InMemoryDeduplicatorStreamingWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	if w == nil || isNil(w.realWriter) {
		return errNilOutputWriter
	}

	uid := resourceUID(obj)

	// Case 1: No UID — treat as unique and write without touching seenUIDs.
	if uid == "" {
		return w.realWriter.Write(obj, evtype, cfg)
	}

	// Case 2: UID is present — coordinate concurrent writes per UID so at most
	// one in-flight write runs per UID at a time while unrelated UIDs proceed
	// without waiting. Only record the UID after Write succeeds.
	for {
		w.mu.Lock()
		if _, seen := w.seenUIDs[uid]; seen {
			w.mu.Unlock()
			return nil // duplicate, skip
		}
		if waitCh, busy := w.inFlight[uid]; busy {
			w.mu.Unlock()
			<-waitCh
			continue
		}
		w.ensureMapsLocked()
		doneCh := make(chan struct{})
		w.inFlight[uid] = doneCh
		w.mu.Unlock()

		err := w.realWriter.Write(obj, evtype, cfg)

		w.mu.Lock()
		if err == nil {
			w.seenUIDs[uid] = struct{}{}
		}
		delete(w.inFlight, uid)
		close(doneCh)
		w.mu.Unlock()

		return err
	}
}

func (w *InMemoryDeduplicatorStreamingWriter) ensureMapsLocked() {
	if w.seenUIDs == nil {
		w.seenUIDs = make(map[string]struct{})
	}
	if w.inFlight == nil {
		w.inFlight = make(map[string]chan struct{})
	}
}
