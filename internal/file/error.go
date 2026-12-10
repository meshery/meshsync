// Copyright Meshery Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package file

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrInvalidSnapshotFormatCode = "1024"
	ErrNilYAMLWriterCode         = "1025"
)

func ErrInvalidSnapshotFormat(format string) error {
	return errors.New(
		ErrInvalidSnapshotFormatCode, errors.Alert,
		[]string{"Invalid snapshot file format"},
		[]string{"Snapshot format must be a non-empty extension without path separators or whitespace, got: " + format},
		[]string{"An empty format, path separator, or whitespace was passed to GenerateUniqueFileNameForSnapshot"},
		[]string{"Provide a plain file extension such as yaml or json"},
	)
}

func ErrNilYAMLWriter() error {
	return errors.New(
		ErrNilYAMLWriterCode, errors.Alert,
		[]string{"YAML writer is nil or closed"},
		[]string{"Attempted to write to a nil, uninitialized, or closed YAMLWriter"},
		[]string{"YAMLWriter.Write was called on a nil receiver, a zero-value YAMLWriter, or after Close"},
		[]string{"Initialize YAMLWriter with NewYAMLWriter and do not call Write after Close"},
	)
}
