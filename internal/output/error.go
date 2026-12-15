package output

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrNilOutputWriterCode = "replace_me"
)

var errNilOutputWriter = ErrNilOutputWriter()

// ErrNilOutputWriter constructs the structured MeshKit error returned when an output writer or its underlying writer is nil.
func ErrNilOutputWriter() error {
	return errors.New(
		ErrNilOutputWriterCode,
		errors.Alert,
		[]string{"Output writer is nil"},
		[]string{"Cannot write or flush output: nil underlying writer"},
		[]string{"The output writer receiver or its underlying writer dependency is nil"},
		[]string{"Construct the output writer with a non-nil underlying writer before writing or flushing"},
	)
}
