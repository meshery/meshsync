package output

import (
	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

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
