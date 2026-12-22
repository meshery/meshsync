package file

import (
	"fmt"

	"github.com/meshery/meshkit/errors"
)

const (
	ErrNilYAMLWriterCode      = "1036"
	ErrOutputFileNotEmptyCode = "meshsync-1043"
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

func ErrOutputFileNotEmpty(filename string) error {
	return errors.New(
		ErrOutputFileNotEmptyCode,
		errors.Alert,
		[]string{"Output file already has content"},
		[]string{fmt.Sprintf("%q is not empty", filename)},
		[]string{"The file holds an earlier snapshot, whose objects may no longer exist in the cluster"},
		[]string{"Remove the file or choose another output file"},
	)
}
