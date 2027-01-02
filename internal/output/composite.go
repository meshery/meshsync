package output

import (
	"errors"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

// a wrapper which allows to have multiple writers under one entity
type CompositeWriter struct {
	writersPool []Writer
}

var _ ResettableWriter = (*CompositeWriter)(nil)

func (w *CompositeWriter) Reset() {
	if w == nil {
		return
	}
	for _, writer := range w.writersPool {
		if r, ok := writer.(ResettableWriter); ok && !isNil(r) {
			r.Reset()
		}
	}
}

func NewCompositeWriter(writer ...Writer) *CompositeWriter {
	filtered := make([]Writer, 0, len(writer))
	for _, w := range writer {
		if !isNil(w) {
			filtered = append(filtered, w)
		}
	}
	return &CompositeWriter{
		writersPool: filtered,
	}
}

func (w *CompositeWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	config config.PipelineConfig,
) error {
	if w == nil {
		return nil
	}

	errs := make([]error, 0, len(w.writersPool))

	for _, writer := range w.writersPool {
		if isNil(writer) {
			continue
		}
		if err := writer.Write(obj, evtype, config); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}
