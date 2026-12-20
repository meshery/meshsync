package file

import (
	"io"
	"os"
	"reflect"
	"sync"

	"sigs.k8s.io/yaml"
)

func isNilWriteCloser(wc io.WriteCloser) bool {
	if wc == nil {
		return true
	}
	rv := reflect.ValueOf(wc)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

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
		return 0, ErrNilYAMLWriter()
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
	if isNilWriteCloser(w.writeCloser) {
		return 0, ErrNilYAMLWriter()
	}
	return w.writeCloser.Write(bytes)
}

func (w *YAMLWriter) Close() error {
	if w == nil {
		return ErrNilYAMLWriter()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if isNilWriteCloser(w.writeCloser) {
		return ErrNilYAMLWriter()
	}
	wc := w.writeCloser
	w.writeCloser = nil
	return wc.Close()
}
