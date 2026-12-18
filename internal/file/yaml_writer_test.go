package file

import (
	"bytes"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testYAMLKindKey       = "kind"
	testYAMLKindConfigMap = "ConfigMap"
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

	_, err := w.Write(map[string]string{testYAMLKindKey: "Pod", "name": "web-0"})
	require.NoError(t, err)
	_, err = w.Write(map[string]string{testYAMLKindKey: "Service", "name": "svc-0"})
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

type blockingCloseWriteCloser struct {
	writeStarted chan struct{}
	releaseWrite chan struct{}
	inWrite      atomic.Bool
	closeOverlap atomic.Bool
	closed       atomic.Bool
}

func (b *blockingCloseWriteCloser) Write(p []byte) (int, error) {
	b.inWrite.Store(true)
	defer b.inWrite.Store(false)
	close(b.writeStarted)
	<-b.releaseWrite
	return len(p), nil
}

func (b *blockingCloseWriteCloser) Close() error {
	if b.inWrite.Load() {
		b.closeOverlap.Store(true)
	}
	b.closed.Store(true)
	return nil
}

func TestYAMLWriter_CloseWaitsForInFlightWrite(t *testing.T) {
	dest := &blockingCloseWriteCloser{
		writeStarted: make(chan struct{}),
		releaseWrite: make(chan struct{}),
	}
	w := &YAMLWriter{
		filename:    "close-race.yaml",
		writeCloser: dest,
	}

	writeDone := make(chan error, 1)
	go func() {
		_, err := w.Write(map[string]string{testYAMLKindKey: "Pod"})
		writeDone <- err
	}()

	<-dest.writeStarted

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- w.Close()
	}()

	assert.False(t, dest.closed.Load(), "Close must not reach the underlying writer while Write holds the lock")

	close(dest.releaseWrite)

	require.NoError(t, <-writeDone)
	require.NoError(t, <-closeDone)
	assert.True(t, dest.closed.Load())
	assert.False(t, dest.closeOverlap.Load(), "YAMLWriter.Close must not overlap an in-flight Write")
}

func TestYAMLWriter_NilGuards(t *testing.T) {
	t.Run("nil receiver", func(t *testing.T) {
		var w *YAMLWriter
		n, err := w.Write(map[string]string{testYAMLKindKey: testYAMLKindConfigMap})
		assert.Equal(t, 0, n)
		require.Error(t, err)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(err))

		closeErr := w.Close()
		require.Error(t, closeErr)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(closeErr))
	})

	t.Run("nil writeCloser", func(t *testing.T) {
		w := &YAMLWriter{}
		n, err := w.Write(map[string]string{testYAMLKindKey: testYAMLKindConfigMap})
		assert.Equal(t, 0, n)
		require.Error(t, err)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(err))

		closeErr := w.Close()
		require.Error(t, closeErr)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(closeErr))
	})

	t.Run("typed-nil writeCloser", func(t *testing.T) {
		var dest *trackingWriteCloser
		w := &YAMLWriter{writeCloser: dest}
		n, err := w.Write(map[string]string{testYAMLKindKey: testYAMLKindConfigMap})
		assert.Equal(t, 0, n)
		require.Error(t, err)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(err))

		closeErr := w.Close()
		require.Error(t, closeErr)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(closeErr))
	})

	t.Run("double-close and write-after-close", func(t *testing.T) {
		dest := &trackingWriteCloser{}
		w := &YAMLWriter{
			filename:    "closed.yaml",
			writeCloser: dest,
		}
		require.NoError(t, w.Close())
		assert.True(t, dest.closed)

		secondCloseErr := w.Close()
		require.Error(t, secondCloseErr)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(secondCloseErr))

		n, writeErr := w.Write(map[string]string{testYAMLKindKey: testYAMLKindConfigMap})
		assert.Equal(t, 0, n)
		require.Error(t, writeErr)
		assert.Equal(t, ErrNilYAMLWriterCode, errors.GetCode(writeErr))
	})
}
