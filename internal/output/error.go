package output

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrNilOutputWriterCode = "1032"
	ErrQueueClosedCode     = "1033"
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
