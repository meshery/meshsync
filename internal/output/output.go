package output

import (
	"reflect"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

type Writer interface {
	Write(
		obj model.KubernetesResource,
		evtype broker.EventType,
		config config.PipelineConfig,
	) error
}

// ShutdownableWriter is an optional interface implemented by output writers
// that manage background goroutines or buffers (such as QueuingWriter) and need
// a graceful stop hook on discovery resync or process shutdown.
type ShutdownableWriter interface {
	Shutdown(drain bool)
}

// ResettableWriter is an optional interface implemented by output writers
// that cache state across writes (such as ContentDeduplicatorWriter) and need
// to clear that state on discovery resync so unchanged resources republish.
// Implementations should tolerate a nil receiver.
type ResettableWriter interface {
	Reset()
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}
