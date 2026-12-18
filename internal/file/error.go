package file

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrNilYAMLWriterCode = "1036"
)

func ErrNilYAMLWriter() error {
	return errors.New(
		ErrNilYAMLWriterCode,
		errors.Alert,
		[]string{"YAML writer is nil"},
		[]string{"YAMLWriter was invoked with a nil receiver, nil writeCloser, or after Close"},
		[]string{"YAMLWriter was not initialized via NewYAMLWriter or was already closed"},
		[]string{"Construct YAMLWriter via NewYAMLWriter and avoid calling Write or Close after Close"},
	)
}
