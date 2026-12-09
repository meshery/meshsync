package file

import (
	"bytes"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type trackingWriteCloser struct {
	buf      bytes.Buffer
	closed   bool
	inFlight atomic.Int32
	overlap  atomic.Bool
}

func (w *trackingWriteCloser) Write(p []byte) (int, error) {
	if w.inFlight.Add(1) > 1 {
		w.overlap.Store(true)
	}
	defer w.inFlight.Add(-1)

	// Split the write across two steps with a yield to surface unsynchronized
	// concurrent writes and document interleaving deterministically.
	mid := len(p) / 2
	n1, err := w.buf.Write(p[:mid])
	if err != nil {
		return n1, err
	}
	runtime.Gosched()
	n2, err := w.buf.Write(p[mid:])
	return n1 + n2, err
}

func (w *trackingWriteCloser) Close() error {
	w.closed = true
	return nil
}

func TestYAMLWriter_WriteAndClose(t *testing.T) {
	dest := &trackingWriteCloser{}
	w := &YAMLWriter{
		filename:    "snapshot.yaml",
		writeCloser: dest,
	}

	_, err := w.Write(map[string]string{"kind": "Pod", "name": "web-0"})
	require.NoError(t, err)
	_, err = w.Write(map[string]string{"kind": "Service", "name": "svc-0"})
	require.NoError(t, err)
	require.NoError(t, w.Close())

	assert.True(t, dest.closed)
	docs := strings.Split(strings.TrimSuffix(dest.buf.String(), "---\n"), "---\n")
	require.Len(t, docs, 2)
	assert.Contains(t, docs[0], "kind: Pod")
	assert.Contains(t, docs[1], "kind: Service")
}

func TestYAMLWriter_ConcurrentWritesSerialized(t *testing.T) {
	dest := &trackingWriteCloser{}
	w := &YAMLWriter{
		filename:    "concurrent.yaml",
		writeCloser: dest,
	}

	const goroutines = 16
	const writesPerGoroutine = 20

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(id int) {
			defer wg.Done()
			payload := map[string]int{"worker": id}
			for i := 0; i < writesPerGoroutine; i++ {
				_, err := w.Write(payload)
				assert.NoError(t, err)
			}
		}(g)
	}
	wg.Wait()

	assert.False(t, dest.overlap.Load(), "YAMLWriter.Write must serialize writes to the underlying io.WriteCloser")
	docs := strings.Split(strings.TrimSuffix(dest.buf.String(), "---\n"), "---\n")
	assert.Len(t, docs, goroutines*writesPerGoroutine)
}
