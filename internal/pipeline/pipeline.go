package pipeline

import (
	"strings"
	"sync"

	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/metadata/metadatainformer"
)

var Name = internalconfig.PipelineNameKey

// Option adjusts a Pipeline built by New.
type Option func(*options)

type options struct {
	snapshot         *Snapshot
	eventStats       *EventStats
	metadataInformer metadatainformer.SharedInformerFactory
	kindResolver     KindResolver
	retryWG          *sync.WaitGroup
}

// WithEventStats attaches a caller-owned informer event counter recorder that
// persists across pipeline rebuilds on resync. A nil recorder is a no-op.
func WithEventStats(stats *EventStats) Option {
	return func(o *options) {
		o.eventStats = stats
	}
}

// WithSnapshot makes the pipeline report to snapshot and wait on its deadline,
// for one-shot runs. A nil snapshot changes nothing.
func WithSnapshot(snapshot *Snapshot) Option {
	return func(o *options) {
		o.snapshot = snapshot
	}
}

// WithMetadataInformer supplies the metadata-only informer factory used for
// pipelines configured with shallow discovery depth.
func WithMetadataInformer(informer metadatainformer.SharedInformerFactory) Option {
	return func(o *options) {
		o.metadataInformer = informer
	}
}

// WithKindResolver overrides the GVR-to-GVK resolver used to restore real Kind
// and APIVersion on PartialObjectMetadata objects. When unset, DefaultKindResolver
// is used.
func WithKindResolver(resolver KindResolver) Option {
	return func(o *options) {
		o.kindResolver = resolver
	}
}

// WithServiceURLRetryWaitGroup tracks background LoadBalancer Service URL
// retry goroutines in wg so callers can wait for them before draining or
// shutting down the output queue.
func WithServiceURLRetryWaitGroup(wg *sync.WaitGroup) Option {
	return func(o *options) {
		o.retryWG = wg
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
	gdstage := newRegisterStage(internalconfig.GlobalResourceKey, log, informer, plConfigs[internalconfig.GlobalResourceKey], emit, clusterID, outputFiltration, o, stopChan)
	ldstage := newRegisterStage(internalconfig.LocalResourceKey, log, informer, plConfigs[internalconfig.LocalResourceKey], emit, clusterID, outputFiltration, o, stopChan)

	strtInfmrs := &Stage{
		Name:  "StartInformers",
		Steps: []Step{},
	}
	startStep := newStartInformersStep(stopChan, log, informer)
	startStep.metadataInformer = o.metadataInformer
	startStep.snapshot = o.snapshot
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
	opts options,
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
		step.metadataInformer = opts.metadataInformer
		step.kindResolver = opts.kindResolver
		step.snapshot = opts.snapshot
		step.eventStats = opts.eventStats
		step.stopChan = stopChan
		step.urlRetries.wg = opts.retryWG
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
