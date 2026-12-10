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
	"os"
	"path/filepath"
	"strings"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/require"
)

func TestYAMLWriter(t *testing.T) {
	var nilWriter *YAMLWriter
	_, err := nilWriter.Write(map[string]string{"k": "v"})
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(err))
	require.NoError(t, nilWriter.Close())

	zeroWriter := &YAMLWriter{}
	_, err = zeroWriter.Write(map[string]string{"k": "v"})
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(err))
	require.NoError(t, zeroWriter.Close())

	path := filepath.Join(t.TempDir(), "snapshot.yaml")
	w, err := NewYAMLWriter(path)
	require.NoError(t, err)

	n, err := w.Write(map[string]string{"kind": "Pod"})
	require.NoError(t, err)
	require.Greater(t, n, 0)
	require.NoError(t, w.Close())
	require.NoError(t, w.Close())

	_, err = w.Write(map[string]string{"kind": "Service"})
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(err))

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(content), "kind: Pod\n---\n")
}

func TestGenerateUniqueFileNameForSnapshot(t *testing.T) {
	for _, invalid := range []string{"", ".", "...", "yaml/../../tmp/x", `yaml\x`, "ya ml"} {
		_, err := GenerateUniqueFileNameForSnapshot(invalid)
		require.Error(t, err, "expected error for format %q", invalid)
		require.Equal(t, ErrInvalidSnapshotFormatCode, meshkiterrors.GetCode(err))
	}

	dir := t.TempDir()
	t.Chdir(dir)

	first, err := GenerateUniqueFileNameForSnapshot("yaml")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(first, "-00.yaml"))

	require.NoError(t, os.WriteFile(first, []byte("x"), 0o600))

	second, err := GenerateUniqueFileNameForSnapshot("..yaml")
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(second, "-01.yaml"))
	require.False(t, strings.Contains(second, "..yaml"))

	_, err = GenerateUniqueFileNameForSnapshot("yaml\x00")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "no unique name available")
}
