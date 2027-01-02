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
	"context"
	"fmt"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/infra"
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

// abortIfPipelineCanceledLocked reports whether pipelineCh is closed while
// h.lifecycleMu is held. It marks any active one-shot snapshot failed with
// context.Canceled so Finish() does not report Complete=true after skipping
// store updates and Tier-3 discovery. It leaves currentQueue open so lifecycle
// callers (Run and restartDiscovery) drain it only after shutting down the
// informer, preventing an in-flight informer callback (such as DELETE) from
// losing its event.
func (h *Handler) abortIfPipelineCanceledLocked(pipelineCh <-chan struct{}) bool {
	if !stopChannelClosed(pipelineCh) {
		return false
	}
	h.Snapshot.Fail(context.Canceled)
	h.logDebugf("startDiscovery: pipeline canceled before completing sync, keeping previous stores")
	return true
}

func (h *Handler) abortIfPipelineCanceled(pipelineCh <-chan struct{}) bool {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	return h.abortIfPipelineCanceledLocked(pipelineCh)
}

func (h *Handler) startDiscovery(pipelineCh chan struct{}) {
	pipelineConfigs, err := h.loadPipelineConfigs()
	if err != nil {
		h.failDiscovery(err)
		return
	}

	h.lifecycleMu.Lock()
	inf := h.informer
	h.lifecycleMu.Unlock()
	if inf == nil {
		h.logWarnf("startDiscovery: informer is nil, skipping discovery pipeline creation")
		return
	}

	if h.abortIfPipelineCanceled(pipelineCh) {
		return
	}

	emit := h.prepareRunEmit()
	h.logDebugf("Pipeline started")
	pipelineConfigs = h.Snapshot.Admit(pipelineConfigs, h.outputFiltration.ResourceSet)
	pl := pipeline.New(h.Log, inf, emit, pipelineConfigs, pipelineCh, h.clusterID, h.outputFiltration, pipeline.WithSnapshot(h.Snapshot))
	result := pl.Run()
	h.applyDiscoveryResult(pipelineCh, result)
}

func (h *Handler) applyDiscoveryResult(pipelineCh chan struct{}, result *pipeline.Result) {
	if result == nil {
		if h.abortIfPipelineCanceled(pipelineCh) {
			return
		}
		h.drainCurrentQueue()
		h.failDiscovery(ErrNewPipeline(ErrNilPipelineResult()))
		return
	}
	if result.Error != nil {
		if h.abortIfPipelineCanceled(pipelineCh) {
			return
		}
		h.drainCurrentQueue()
		h.failDiscovery(ErrNewPipeline(result.Error))
		return
	}
	if result.Data == nil {
		h.applyEmptyDiscoveryResult(pipelineCh)
		return
	}

	data, ok := result.Data.(map[string]cache.Store)
	if !ok || data == nil {
		if h.abortIfPipelineCanceled(pipelineCh) {
			return
		}
		// handle error: type mismatch or nil
		h.drainCurrentQueue()
		h.failDiscovery(ErrNewPipeline(fmt.Errorf("unexpected type or nil data for result.Data")))
		return
	}
	h.applyDiscoveryStores(pipelineCh, data)
}

func (h *Handler) applyEmptyDiscoveryResult(pipelineCh chan struct{}) {
	h.lifecycleMu.Lock()
	if h.abortIfPipelineCanceledLocked(pipelineCh) {
		h.lifecycleMu.Unlock()
		h.finishInitialTier3Adds(pipelineCh, nil)
		return
	}
	// No informer was registered: the watch-list (or the output resource
	// filter) selects nothing. Replace the previous snapshot so stores of
	// kinds no longer watched are not served to informer-store requests.
	h.setStores(map[string]cache.Store{})
	h.reconcileDelegatedInfra(nil)
	h.lifecycleMu.Unlock()

	h.ShutdownTier3Pipelines()
	h.drainCurrentQueue()
}

func (h *Handler) applyDiscoveryStores(pipelineCh chan struct{}, data map[string]cache.Store) {
	discoveryCfg := h.loadDiscoveryConfig()
	tiered := discoveryCfg != nil && discoveryCfg.Mode == config.DiscoveryModeTiered
	var (
		detected        []infra.DetectedInfra
		desired         map[string]infra.DetectedInfra
		delegated       map[string]infra.DetectedInfra
		pipelineConfigs map[string]config.PipelineConfigs
		cfgErr          error
	)
	if tiered {
		detected = infra.Detect(data, h.infraSignatures())
		desired, delegated = classifyDetectedInfra(discoveryCfg, detected)
		pipelineConfigs, cfgErr = h.loadPipelineConfigs()
	}

	h.lifecycleMu.Lock()
	if h.abortIfPipelineCanceledLocked(pipelineCh) {
		h.lifecycleMu.Unlock()
		h.finishInitialTier3Adds(pipelineCh, nil)
		return
	}
	h.setStores(data)
	h.setLastDiscoveryError("")
	if !tiered {
		h.reconcileDelegatedInfra(nil)
	} else {
		h.reconcileDelegatedInfra(delegated)
		if cfgErr == nil {
			h.reconcileTier3Managers(desired, pipelineConfigs)
			h.finishInitialTier3Adds(pipelineCh, detected)
		}
	}
	h.lifecycleMu.Unlock()

	h.sendInventories(pipelineCh, data)
	if !tiered {
		h.ShutdownTier3Pipelines()
		return
	}
	if cfgErr != nil {
		h.failDiscovery(cfgErr)
		return
	}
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
