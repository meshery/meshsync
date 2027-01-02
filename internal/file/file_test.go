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
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestYAMLWriter(t *testing.T) {
	var nilWriter *YAMLWriter
	_, err := nilWriter.Write(map[string]string{"k": "v"})
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(err))
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(nilWriter.Close()))

	zeroWriter := &YAMLWriter{}
	_, err = zeroWriter.Write(map[string]string{"k": "v"})
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(err))
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(zeroWriter.Close()))

	path := filepath.Join(t.TempDir(), "snapshot.yaml")
	w, err := NewYAMLWriter(path)
	require.NoError(t, err)

	n, err := w.Write(map[string]string{"kind": "Pod"})
	require.NoError(t, err)
	require.Greater(t, n, 0)
	require.NoError(t, w.Close())
	require.Equal(t, ErrNilYAMLWriterCode, meshkiterrors.GetCode(w.Close()))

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

func TestRequireEmpty(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "snapshot.yaml")
	require.NoError(t, RequireEmpty(filename), "a missing file is fine")
	require.NoError(t, os.WriteFile(filename, nil, 0o600))
	require.NoError(t, RequireEmpty(filename), "an empty file is fine")
	require.NoError(t, os.WriteFile(filename, []byte("kind: Pod\n"), 0o600))
	assert.Equal(t, ErrOutputFileNotEmptyCode, meshkiterrors.GetCode(RequireEmpty(filename)))
}

// requireInterruptEndsWrite blocks a write on a full pipe and interrupts it.
func requireInterruptEndsWrite(t *testing.T, w *YAMLWriter) {
	t.Helper()
	written := make(chan error, 1)
	go func() {
		_, errWrite := w.Write(strings.Repeat("x", 1<<20))
		written <- errWrite
	}()
	select {
	case errWrite := <-written:
		t.Fatalf("the write must block, the pipe is full: %v", errWrite)
	case <-time.After(100 * time.Millisecond):
	}
	w.Interrupt()
	select {
	case errWrite := <-written:
		require.ErrorIs(t, errWrite, os.ErrDeadlineExceeded)
	case <-time.After(3 * time.Second):
		t.Fatal("Interrupt did not end the write")
	}
	require.NoError(t, w.Close())
}

func TestYAMLWriter_InterruptEndsABlockedWrite(t *testing.T) {
	// An anonymous pipe, not NewYAMLWriter on a named one: macOS has no write
	// deadlines for named pipes.
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	requireInterruptEndsWrite(t, &YAMLWriter{descriptor: writer, writeCloser: writer})
}

func TestYAMLWriter_InterruptEndsABlockedNamedPipeWrite(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "ios" {
		t.Skip("Go does not support write deadlines on named pipes here (golang/go#24164)")
	}
	fifo := filepath.Join(t.TempDir(), "pipe")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	reader, err := os.OpenFile(fifo, os.O_RDWR, 0)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	w, err := NewYAMLWriter(fifo)
	require.NoError(t, err)
	requireInterruptEndsWrite(t, w)
}

func TestYAMLWriter_InterruptWithoutFile(t *testing.T) {
	var w *YAMLWriter
	assert.NotPanics(t, func() {
		w.Interrupt()
		(&YAMLWriter{}).Interrupt()
	})
}
