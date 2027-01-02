package file

import (
	"fmt"

	"github.com/meshery/meshkit/errors"
)

const (
	ErrNilYAMLWriterCode         = "1036"
	ErrOutputFileNotEmptyCode    = "meshsync-1043"
	ErrInvalidSnapshotFormatCode = "meshsync-1046"
)

func ErrInvalidSnapshotFormat(format string) error {
	return errors.New(
		ErrInvalidSnapshotFormatCode, errors.Alert,
		[]string{"Invalid snapshot file format"},
		[]string{fmt.Sprintf("Snapshot format %q must be non-empty and cannot contain path separators or whitespace", format)},
		[]string{"GenerateUniqueFileNameForSnapshot received an empty, separator-containing, or whitespace-containing format"},
		[]string{"Pass a valid file format extension such as yaml or json"},
	)
}

func ErrNilYAMLWriter() error {
	return errors.New(
		ErrNilYAMLWriterCode,
		errors.Alert,
		[]string{"YAML writer is nil"},
		[]string{"YAMLWriter was invoked with a nil receiver or nil underlying writeCloser"},
		[]string{"The YAMLWriter was not initialized with NewYAMLWriter or was already closed"},
		[]string{"Create a YAMLWriter via NewYAMLWriter before calling Write or Close"},
	)
}

// ErrOutputFileNotEmpty reports that filename already has content.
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
