package file

import (
	"errors"
	"io"
	"os"
	"sync"

	"sigs.k8s.io/yaml"
)

var errNilYAMLWriter = errors.New("yaml writer is nil")

type YAMLWriter struct {
	filename    string
	mu          sync.Mutex
	writeCloser io.WriteCloser
}

func NewYAMLWriter(filename string) (*YAMLWriter, error) {
	descriptor, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}
	return &YAMLWriter{
		filename:    filename,
		writeCloser: io.WriteCloser(descriptor),
	}, nil
}

var delimiter = []byte{'-', '-', '-', '\n'}

func (w *YAMLWriter) Write(data any) (int, error) {
	if w == nil {
		return 0, errNilYAMLWriter
	}
	bytes, err := yaml.Marshal(data)
	if err != nil {
		return 0, err
	}

	bytes = append(bytes, delimiter...)

	// Serialize writes to the underlying io.WriteCloser so concurrent informer
	// callbacks cannot interleave partial YAML documents, while keeping
	// yaml.Marshal outside the lock.
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.writeCloser == nil {
		return 0, errNilYAMLWriter
	}
	return w.writeCloser.Write(bytes)
}

func (w *YAMLWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.writeCloser == nil {
		return nil
	}
	err := w.writeCloser.Close()
	w.writeCloser = nil
	return err
}
