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

	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/pipeline"
	"k8s.io/client-go/tools/cache"
)

func (h *Handler) startDiscovery(pipelineCh chan struct{}, ctx context.Context) {
	pipelineConfigs := make(map[string]config.PipelineConfigs, 10)
	err := h.Config.GetObject(config.ResourcesKey, &pipelineConfigs)
	if err != nil {
		h.Log.Error(ErrGetObject(err))
		return
	}

	h.lifecycleMu.Lock()
	inf := h.informer
	h.lifecycleMu.Unlock()
	if inf == nil {
		h.Log.Warnf("startDiscovery: informer is nil, skipping discovery pipeline creation")
		return
	}

	h.Log.Debug("Pipeline started")
	pl := pipeline.New(h.Log, inf, h.outputWriter, pipelineConfigs, pipelineCh, h.clusterID, h.outputFiltration)
	result := pl.Run()
	if result.Error != nil {
		if pipeline.IsExpectedCacheSyncInterruption(result) {
			return
		}
		h.Log.Error(ErrNewPipeline(result.Error))
		return
	}

	data, ok := result.Data.(map[string]cache.Store)
	if !ok || data == nil {
		// handle error: type mismatch or nil
		h.Log.Error(ErrNewPipeline(fmt.Errorf("unexpected type or nil data for result.Data")))
		return
	}

	targets, err := buildReconcileTargets(pipelineConfigs, data)
	if err != nil {
		h.Log.Error(err)
		return
	}

	h.runReconciliationAfterInstall(pipelineCh, ctx, data, targets)
}

func (h *Handler) runReconciliationAfterInstall(
	pipelineCh chan struct{},
	ctx context.Context,
	stores map[string]cache.Store,
	targets []reconcileTarget,
) {
	if !h.installDiscoveryState(pipelineCh, stores, targets) {
		return
	}

	cycle := h.reconciliationCycle
	if cycle == nil {
		cycle = func(context.Context) {}
	}
	runReconciliationLoop(ctx, h.ReconcileInterval, cycle)
}

// installDiscoveryState commits discovery results only while their generation
// is still current and active. Lock order is lifecycleMu, then storesMu.
func (h *Handler) installDiscoveryState(
	pipelineCh chan struct{},
	stores map[string]cache.Store,
	targets []reconcileTarget,
) bool {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()

	if h.stopped || pipelineCh == nil || h.currentPipelineCh != pipelineCh {
		return false
	}
	select {
	case <-pipelineCh:
		return false
	default:
	}

	h.storesMu.Lock()
	h.stores = stores
	h.reconcileTargets = targets
	h.storesMu.Unlock()
	return true
}
