package output

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrNilOutputWriterCode = "1032"
	ErrQueueClosedCode     = "1033"
	ErrQueueFullCode       = "meshsync-1047"
)

func ErrNilOutputWriter() error {
	return errors.New(
		ErrNilOutputWriterCode,
		errors.Alert,
		[]string{"Output writer is nil"},
		[]string{"QueuingWriter was invoked without a non-nil downstream output.Writer"},
		[]string{"QueuingWriter was constructed or called with a nil Writer"},
		[]string{"Construct QueuingWriter via NewQueuingWriter with a valid downstream output.Writer"},
	)
}

func ErrQueueClosed() error {
	return errors.New(
		ErrQueueClosedCode,
		errors.Alert,
		[]string{"Output work queue is shut down"},
		[]string{"Write was called on a QueuingWriter after Shutdown"},
		[]string{"Discovery event arrived while or after the output queue was shutting down"},
		[]string{"Ensure informers stop emitting before or concurrently with queue shutdown"},
	)
}

// ErrQueueFull reports that an Add or Update was dropped and will not be sent.
func ErrQueueFull() error {
	return errors.New(
		ErrQueueFullCode,
		errors.Alert,
		[]string{"Output work queue is full"},
		[]string{"The output queue dropped an Add or Update because it has no free slot"},
		[]string{"The broker is slow or unavailable", "Many resources changed at the same time"},
		[]string{"Check the connection to the broker", "Run a resync to send the dropped resources again"},
	)
}

// IsQueueFull reports whether err means that the queue dropped the event.
func IsQueueFull(err error) bool {
	return err != nil && errors.GetCode(err) == ErrQueueFullCode
}
