package pipeline

import (
	"strings"

	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

var Name = internalconfig.PipelineNameKey

// Option adjusts a Pipeline built by New.
type Option func(*options)

type options struct {
	snapshot  *Snapshot
	onStarted func(map[string]cache.Store)
}

// WithOnStarted makes the pipeline hand the informer stores to f once their
// informers are started, before it waits for the caches to sync.
func WithOnStarted(f func(map[string]cache.Store)) Option {
	return func(o *options) {
		o.onStarted = f
	}
}

// WithSnapshot makes the pipeline report to snapshot and wait on its deadline,
// for one-shot runs. A nil snapshot changes nothing.
func WithSnapshot(snapshot *Snapshot) Option {
	return func(o *options) {
		o.snapshot = snapshot
	}
}

func New(
	log logger.Handler,
	informer dynamicinformer.DynamicSharedInformerFactory,
	emit discovery.EmitFunc,
	plConfigs map[string]internalconfig.PipelineConfigs,
	stopChan chan struct{},
	clusterID string,
	outputFiltration internalconfig.OutputFiltrationContainer,
	opts ...Option,
) *Pipeline {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	// Stages are built fresh on every call. New runs once per discovery and again
	// on each resync, so stages/steps never retain shut-down informer factories
	// or closed stop channels across runs, and Run executes entirely per-instance
	// without shared global state.
	gdstage := newRegisterStage(internalconfig.GlobalResourceKey, log, informer, plConfigs[internalconfig.GlobalResourceKey], emit, clusterID, outputFiltration, o.snapshot, stopChan)
	ldstage := newRegisterStage(internalconfig.LocalResourceKey, log, informer, plConfigs[internalconfig.LocalResourceKey], emit, clusterID, outputFiltration, o.snapshot, stopChan)

	strtInfmrs := &Stage{
		Name:  "StartInformers",
		Steps: []Step{},
	}
	startStep := newStartInformersStep(stopChan, log, informer)
	startStep.snapshot = o.snapshot
	startStep.onStarted = o.onStarted
	strtInfmrs.AddStep(startStep)

	clusterPipeline := &Pipeline{Name: Name}
	if len(gdstage.Steps) > 0 {
		clusterPipeline.AddStage(gdstage)
	}
	if len(ldstage.Steps) > 0 {
		clusterPipeline.AddStage(ldstage)
	}
	clusterPipeline.AddStage(strtInfmrs)

	return clusterPipeline
}

func newRegisterStage(
	stageName string,
	log logger.Handler,
	informer dynamicinformer.DynamicSharedInformerFactory,
	configs internalconfig.PipelineConfigs,
	emit discovery.EmitFunc,
	clusterID string,
	outputFiltration internalconfig.OutputFiltrationContainer,
	snapshot *Snapshot,
	stopChan chan struct{},
) *Stage {
	stage := &Stage{
		Name:  stageName,
		Steps: []Step{},
	}
	for _, cfg := range configs {
		if shouldFilterOutByName(cfg.Name, outputFiltration.ResourceSet) {
			continue
		}
		step := newRegisterInformerStep(log, informer, cfg, emit, clusterID, outputFiltration)
		step.snapshot = snapshot
		step.stopChan = stopChan
		stage.AddStep(step)
	}
	return stage
}

func shouldFilterOutByName(name string, resourcesSet internalconfig.OutputResourceSet) bool {
	if len(resourcesSet) == 0 {
		// only filter out if there are resources restriction provided
		return false
	}

	parts := strings.Split(name, ".")

	return !resourcesSet.Contains(parts[0])
}
