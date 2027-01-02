// Copyright Meshery Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package meshsync

import (
	"fmt"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/pkg/model"
	"k8s.io/client-go/tools/cache"
)

// emitFuncWriter adapts a discovery.EmitFunc back to output.Writer so each
// discovery run can wrap h.emit behind output.QueuingWriter without changing
// the discovery.EmitFunc seam used by pipeline.New.
type emitFuncWriter struct {
	emit      discovery.EmitFunc
	clusterID string
}

func (w *emitFuncWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	if w == nil || w.emit == nil {
		return ErrNilEmitFunc()
	}
	return w.emit(model.NewKubernetesDiscoveredResource(obj, w.clusterID), evtype, cfg)
}

func (h *Handler) prepareRunEmit() discovery.EmitFunc {
	h.lifecycleMu.Lock()
	baseEmit := h.emit
	disableQueue := h.DisableQueue
	queueCfg := h.QueueConfig
	clusterID := h.clusterID
	h.lifecycleMu.Unlock()

	var nextQueue *output.QueuingWriter
	var deactivateDepth func()
	nextEmit := baseEmit
	if baseEmit != nil && !disableQueue {
		if queueCfg.Metrics == nil {
			base := h.ensureQueueMetrics()
			base.SetDepth(0)
			queueCfg.Metrics, deactivateDepth = base.ScopedQueueMetrics()
		}
		nextQueue = output.NewQueuingWriter(
			&emitFuncWriter{emit: baseEmit, clusterID: clusterID},
			h.Log,
			queueCfg,
		)
		nextEmit = discovery.WriterEmitFunc(nextQueue)
	}

	h.lifecycleMu.Lock()
	prev := h.currentQueue
	prevDeactivate := h.currentQueueDeactivate
	h.currentQueue = nextQueue
	h.currentQueueDeactivate = deactivateDepth
	h.currentEmit = nextEmit
	h.lifecycleMu.Unlock()

	if prevDeactivate != nil {
		prevDeactivate()
	}
	if prev != nil {
		prev.Shutdown(true)
	}
	return nextEmit
}

func (h *Handler) activeEmit() discovery.EmitFunc {
	h.lifecycleMu.Lock()
	emit := h.currentEmit
	if emit == nil {
		emit = h.emit
	}
	h.lifecycleMu.Unlock()
	return emit
}

func (h *Handler) drainCurrentQueue() {
	h.lifecycleMu.Lock()
	qw := h.currentQueue
	h.currentQueue = nil
	h.currentEmit = nil
	h.lifecycleMu.Unlock()

	if qw != nil {
		qw.Shutdown(true)
	}
}

func (h *Handler) loadPipelineConfigs() (map[string]config.PipelineConfigs, error) {
	if h.Config == nil {
		return nil, ErrGetObject(ErrNilConfig())
	}
	pipelineConfigs := make(map[string]config.PipelineConfigs, 10)
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if err := h.Config.GetObject(config.ResourcesKey, &pipelineConfigs); err != nil {
		return nil, ErrGetObject(err)
	}
	return pipelineConfigs, nil
}

// runPipeline runs the discovery pipeline with the current informer factories.
// It returns false if there are none, so that no pipeline was started.
func (h *Handler) runPipeline(pipelineConfigs map[string]config.PipelineConfigs, pipelineCh chan struct{}) (*pipeline.Result, bool) {
	h.lifecycleMu.Lock()
	inf := h.informer
	metaInf := h.metadataInformer
	kindResolver := h.kindResolver
	h.lifecycleMu.Unlock()
	if inf == nil && metaInf == nil {
		h.logWarnf("startDiscovery: informer is nil, skipping discovery pipeline creation")
		return nil, false
	}

	emit := h.prepareRunEmit()
	h.logDebugf("Pipeline started")
	pipelineConfigs = h.Snapshot.Admit(pipelineConfigs, h.outputFiltration.ResourceSet)
	pl := pipeline.New(
		h.Log,
		inf,
		emit,
		pipelineConfigs,
		pipelineCh,
		h.clusterID,
		h.outputFiltration,
		pipeline.WithSnapshot(h.Snapshot),
		pipeline.WithMetadataInformer(metaInf),
		pipeline.WithKindResolver(kindResolver),
		pipeline.WithServiceURLRetryWaitGroup(&h.urlRetryWg),
	)
	return pl.Run(), true
}

func (h *Handler) startDiscovery(pipelineCh chan struct{}) {
	pipelineConfigs, err := h.loadPipelineConfigs()
	if err != nil {
		h.failDiscovery(err)
		return
	}

	result, started := h.runPipeline(pipelineConfigs, pipelineCh)
	if !started {
		return
	}
	if result == nil {
		h.drainCurrentQueue()
		h.failDiscovery(ErrNewPipeline(ErrNilPipelineResult()))
		return
	}
	if result.Error != nil {
		h.drainCurrentQueue()
		h.failDiscovery(ErrNewPipeline(result.Error))
		return
	}

	if stopChannelClosed(pipelineCh) {
		return
	}

	if result.Data == nil {
		// No informer was registered: the watch-list (or the output resource
		// filter) selects nothing. Replace the previous snapshot so stores of
		// kinds no longer watched are not served to informer-store requests.
		h.setStores(map[string]cache.Store{})
		h.reconcileDelegatedInfra(nil)
		h.ShutdownTier3Pipelines()
		h.drainCurrentQueue()
		return
	}
	data, ok := result.Data.(map[string]cache.Store)
	if !ok || data == nil {
		// handle error: type mismatch or nil
		h.drainCurrentQueue()
		h.failDiscovery(ErrNewPipeline(fmt.Errorf("unexpected type or nil data for result.Data")))
		return
	}

	h.setStores(data)
	h.setLastDiscoveryError("")
	h.sendInventories(pipelineCh, data)
	if discoveryCfg := h.loadDiscoveryConfig(); discoveryCfg != nil {
		h.detectInfra(pipelineCh, discoveryCfg, data)
		return
	}
	h.reconcileDelegatedInfra(nil)
	h.ShutdownTier3Pipelines()
}

// detectInfra runs infrastructure detection on the stores of a finished pass,
// and starts the Tier-3 pipelines that follow from it.
func (h *Handler) detectInfra(pipelineCh chan struct{}, discoveryCfg *config.DiscoveryConfig, data map[string]cache.Store) {
	detectionStores, ok := h.infraDetectionStores(pipelineCh, discoveryCfg, data)
	if !ok {
		return
	}
	h.runInfraDetectionAndTier3WithStop(pipelineCh, discoveryCfg, detectionStores)
	h.waitForSnapshotTier3()
}

// failDiscovery logs an error that ended a discovery run and reports it to the
// one-shot run, if there is one.
func (h *Handler) failDiscovery(err error) {
	h.setLastDiscoveryError(discoveryErrPipelineFailed)
	h.logError(err)
	h.Snapshot.Fail(err)
}

func (h *Handler) setStores(data map[string]cache.Store) {
	h.storesMu.Lock()
	h.stores = data
	h.storesMu.Unlock()
}
