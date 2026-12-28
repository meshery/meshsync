package file

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequireEmpty(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "snapshot.yaml")
	require.NoError(t, RequireEmpty(filename), "a missing file is fine")
	require.NoError(t, os.WriteFile(filename, nil, 0o600))
	require.NoError(t, RequireEmpty(filename), "an empty file is fine")
	require.NoError(t, os.WriteFile(filename, []byte("kind: Pod\n"), 0o600))
	assert.Equal(t, ErrOutputFileNotEmptyCode, errors.GetCode(RequireEmpty(filename)))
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
