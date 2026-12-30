package file

import (
	"io"
	"os"
	"reflect"
	"sync"
	"time"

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
	descriptor  *os.File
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
		descriptor:  descriptor,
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

// Interrupt makes a blocked Write and every later one fail, and keeps what was
// written. It works for pipes and similar files, except named pipes on macOS;
// writes to those and to a regular file cannot be interrupted. It does not take
// the lock, which a blocked Write holds.
func (w *YAMLWriter) Interrupt() {
	if w == nil || w.descriptor == nil {
		return
	}
	_ = w.descriptor.SetWriteDeadline(time.Now())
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
