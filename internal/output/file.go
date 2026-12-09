package output

import (
	"errors"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/file"
	"github.com/meshery/meshsync/pkg/model"
)

var errNilFileWriter = errors.New("file writer is nil")

type FileWriter struct {
	fw file.Writer
}

func NewFileWriter(fw file.Writer) *FileWriter {
	return &FileWriter{
		fw: fw,
	}
}

func (s *FileWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	config config.PipelineConfig,
) error {
	if s == nil || s.fw == nil {
		return errNilFileWriter
	}
	_, err := s.fw.Write(obj)
	if err != nil {
		return err
	}
	return nil
}
