package output

import (
	"errors"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

var errNilOutputWriter = errors.New("output writer is nil")

var _ ResettableWriter = (*Processor)(nil)

type Processor struct {
	output Writer
}

func NewProcessor() *Processor {
	return &Processor{}
}

func (p *Processor) SetOutput(output Writer) {
	if p == nil {
		return
	}
	p.output = output
}

func (p *Processor) Reset() {
	if p == nil || isNil(p.output) {
		return
	}
	if r, ok := p.output.(ResettableWriter); ok && !isNil(r) {
		r.Reset()
	}
}

func (p *Processor) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	config config.PipelineConfig,
) error {
	if p == nil || isNil(p.output) {
		return errNilOutputWriter
	}
	return p.output.Write(obj, evtype, config)
}
