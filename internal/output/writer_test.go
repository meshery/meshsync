package output

import (
	"errors"
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/require"
)

type stubWriter struct {
	calls int
	err   error
	last  model.KubernetesResource
}

func (s *stubWriter) Write(obj model.KubernetesResource, _ broker.EventType, _ config.PipelineConfig) error {
	s.calls++
	s.last = obj
	return s.err
}

type stubFileWriter struct {
	calls int
	err   error
	last  any
}

func (s *stubFileWriter) Write(data any) (int, error) {
	s.calls++
	s.last = data
	return 1, s.err
}

type stubBrokerHandler struct {
	broker.Handler
	subject string
	msg     *broker.Message
	err     error
}

func (s *stubBrokerHandler) Publish(subject string, message *broker.Message) error {
	s.subject = subject
	s.msg = message
	return s.err
}

const testPipelinePods = "pods"

func TestProcessorWrite(t *testing.T) {
	obj := model.KubernetesResource{Kind: "Pod"}
	cfg := config.PipelineConfig{Name: testPipelinePods}

	var nilProc *Processor
	nilProc.SetOutput(&stubWriter{})
	require.ErrorIs(t, nilProc.Write(obj, broker.Add, cfg), errNilOutputWriter)

	proc := NewProcessor()
	require.ErrorIs(t, proc.Write(obj, broker.Add, cfg), errNilOutputWriter)

	var typedNilCW *CompositeWriter
	proc.SetOutput(typedNilCW)
	require.ErrorIs(t, proc.Write(obj, broker.Add, cfg), errNilOutputWriter)

	wantErr := errors.New("write failed")
	stub := &stubWriter{err: wantErr}
	proc.SetOutput(stub)
	require.ErrorIs(t, proc.Write(obj, broker.Update, cfg), wantErr)
	require.Equal(t, 1, stub.calls)
	require.Equal(t, obj, stub.last)
}

func TestFileWriterWrite(t *testing.T) {
	obj := model.KubernetesResource{Kind: "Service"}
	cfg := config.PipelineConfig{Name: "services"}

	var nilWriter *FileWriter
	require.ErrorIs(t, nilWriter.Write(obj, broker.Add, cfg), errNilFileWriter)
	require.ErrorIs(t, NewFileWriter(nil).Write(obj, broker.Add, cfg), errNilFileWriter)
	var typedNilFW *stubFileWriter
	require.ErrorIs(t, NewFileWriter(typedNilFW).Write(obj, broker.Add, cfg), errNilFileWriter)

	fw := &stubFileWriter{}
	require.NoError(t, NewFileWriter(fw).Write(obj, broker.Add, cfg))
	require.Equal(t, 1, fw.calls)
	require.Equal(t, obj, fw.last)

	wantErr := errors.New("disk full")
	fwErr := &stubFileWriter{err: wantErr}
	require.ErrorIs(t, NewFileWriter(fwErr).Write(obj, broker.Add, cfg), wantErr)
}

func TestBrokerWriterWrite(t *testing.T) {
	obj := model.KubernetesResource{Kind: "Deployment"}
	cfg := config.PipelineConfig{Name: "deployments", PublishTo: "meshery.meshsync.core"}

	var nilWriter *BrokerWriter
	require.ErrorIs(t, nilWriter.Write(obj, broker.Add, cfg), errNilBrokerHandler)
	require.ErrorIs(t, NewBrokerWriter(nil).Write(obj, broker.Add, cfg), errNilBrokerHandler)
	var typedNilBH *stubBrokerHandler
	require.ErrorIs(t, NewBrokerWriter(typedNilBH).Write(obj, broker.Add, cfg), errNilBrokerHandler)

	bh := &stubBrokerHandler{}
	require.NoError(t, NewBrokerWriter(bh).Write(obj, broker.Delete, cfg))
	require.Equal(t, cfg.PublishTo, bh.subject)
	require.NotNil(t, bh.msg)
	require.Equal(t, broker.MeshSync, bh.msg.ObjectType)
	require.Equal(t, broker.Delete, bh.msg.EventType)
	require.Equal(t, obj, bh.msg.Object)

	wantErr := errors.New("broker down")
	bhErr := &stubBrokerHandler{err: wantErr}
	require.ErrorIs(t, NewBrokerWriter(bhErr).Write(obj, broker.Add, cfg), wantErr)
}

func TestCompositeWriterWrite(t *testing.T) {
	obj := model.KubernetesResource{Kind: "ConfigMap"}
	cfg := config.PipelineConfig{Name: "configmaps"}

	var nilComposite *CompositeWriter
	require.NoError(t, nilComposite.Write(obj, broker.Add, cfg))

	errA := errors.New("writer A failed")
	errB := errors.New("writer B failed")
	wA := &stubWriter{err: errA}
	wOK := &stubWriter{}
	wB := &stubWriter{err: errB}

	var typedNilDedup *ContentDeduplicatorWriter
	cw := NewCompositeWriter(nil, typedNilDedup, wA, wOK, wB)
	err := cw.Write(obj, broker.Update, cfg)
	require.ErrorIs(t, err, errA)
	require.ErrorIs(t, err, errB)
	require.Equal(t, 1, wA.calls)
	require.Equal(t, 1, wOK.calls)
	require.Equal(t, 1, wB.calls)
}

func TestContentDeduplicatorWriterWrite(t *testing.T) {
	obj := resourceWithUID("uid-dedup", "1")
	cfg := config.PipelineConfig{Name: testPipelinePods}

	var nilWriter *ContentDeduplicatorWriter
	require.ErrorIs(t, nilWriter.Write(obj, broker.Add, cfg), errNilOutputWriter)
	require.ErrorIs(t, NewContentDeduplicatorWriter(nil).Write(obj, broker.Add, cfg), errNilOutputWriter)
	var typedNil *stubWriter
	require.ErrorIs(t, NewContentDeduplicatorWriter(typedNil).Write(obj, broker.Add, cfg), errNilOutputWriter)

	stub := &stubWriter{}
	zeroVal := &ContentDeduplicatorWriter{realWriter: stub}
	require.NoError(t, zeroVal.Write(obj, broker.Add, cfg))
	require.NoError(t, zeroVal.Write(obj, broker.Update, cfg))
	require.Equal(t, 1, stub.calls)
}

func TestInMemoryDeduplicatorStreamingWriterWrite(t *testing.T) {
	obj := resourceWithUID("uid-stream", "1")
	cfg := config.PipelineConfig{Name: testPipelinePods}

	var nilWriter *InMemoryDeduplicatorStreamingWriter
	require.ErrorIs(t, nilWriter.Write(obj, broker.Add, cfg), errNilOutputWriter)
	require.ErrorIs(t, NewInMemoryDeduplicatorStreamingWriter(nil).Write(obj, broker.Add, cfg), errNilOutputWriter)
	var typedNil *stubWriter
	require.ErrorIs(t, NewInMemoryDeduplicatorStreamingWriter(typedNil).Write(obj, broker.Add, cfg), errNilOutputWriter)

	stub := &stubWriter{}
	zeroVal := &InMemoryDeduplicatorStreamingWriter{realWriter: stub}
	require.NoError(t, zeroVal.Write(obj, broker.Add, cfg))
	require.NoError(t, zeroVal.Write(obj, broker.Update, cfg))
	require.Equal(t, 1, stub.calls)
}

func TestInMemoryDeduplicatorWriterNilAndZeroValue(t *testing.T) {
	obj := resourceWithUID("uid-batch", "1")
	cfg := config.PipelineConfig{Name: testPipelinePods}

	var nilWriter *InMemoryDeduplicatorWriter
	require.ErrorIs(t, nilWriter.Write(obj, broker.Add, cfg), errNilOutputWriter)
	require.ErrorIs(t, nilWriter.Flush(), errNilOutputWriter)

	var typedNil *stubWriter
	typedNilDedup := NewInMemoryDeduplicatorWriter(typedNil)
	require.NoError(t, typedNilDedup.Write(obj, broker.Add, cfg))
	require.ErrorIs(t, typedNilDedup.Flush(), errNilOutputWriter)

	stub := &stubWriter{}
	zeroVal := &InMemoryDeduplicatorWriter{realWritter: stub}
	require.NoError(t, zeroVal.Write(obj, broker.Add, cfg))
	require.NoError(t, zeroVal.Flush())
	require.Equal(t, 1, stub.calls)
}
