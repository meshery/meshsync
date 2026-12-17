package pipeline

import (
	"strings"

	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"k8s.io/client-go/dynamic/dynamicinformer"
)

var Name = internalconfig.PipelineNameKey

func New(
	log logger.Handler,
	informer dynamicinformer.DynamicSharedInformerFactory,
	emit discovery.EmitFunc,
	plConfigs map[string]internalconfig.PipelineConfigs,
	stopChan chan struct{},
	clusterID string,
	outputFiltration internalconfig.OutputFiltrationContainer,
) *Pipeline {
	// Stages are built fresh on every call. New runs once per discovery and again
	// on each resync, so stages/steps never retain shut-down informer factories
	// or closed stop channels across runs, and Run executes entirely per-instance
	// without shared global state.
	gdstage := newRegisterStage(internalconfig.GlobalResourceKey, log, informer, plConfigs[internalconfig.GlobalResourceKey], emit, clusterID, outputFiltration)
	ldstage := newRegisterStage(internalconfig.LocalResourceKey, log, informer, plConfigs[internalconfig.LocalResourceKey], emit, clusterID, outputFiltration)

	strtInfmrs := &Stage{
		Name:       "StartInformers",
		Concurrent: false,
		Steps:      []Step{},
	}
	strtInfmrs.AddStep(newStartInformersStep(stopChan, log, informer))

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
) *Stage {
	stage := &Stage{
		Name:       stageName,
		Concurrent: false,
		Steps:      []Step{},
	}
	for _, cfg := range configs {
		if shouldFilterOutByName(cfg.Name, outputFiltration.ResourceSet) {
			continue
		}
		stage.AddStep(newRegisterInformerStep(log, informer, cfg, emit, clusterID, outputFiltration))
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
