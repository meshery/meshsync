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

	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/pipeline"
	"k8s.io/client-go/tools/cache"
)

func (h *Handler) loadPipelineConfigs() (map[string]config.PipelineConfigs, error) {
	pipelineConfigs := make(map[string]config.PipelineConfigs, 10)
	h.configMu.Lock()
	defer h.configMu.Unlock()
	if err := h.Config.GetObject(config.ResourcesKey, &pipelineConfigs); err != nil {
		return nil, err
	}
	return pipelineConfigs, nil
}

func (h *Handler) startDiscovery(pipelineCh chan struct{}) {
	pipelineConfigs, err := h.loadPipelineConfigs()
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
	pl := pipeline.New(h.Log, inf, h.emit, pipelineConfigs, pipelineCh, h.clusterID, h.outputFiltration)
	result := pl.Run()
	if result.Error != nil {
		h.Log.Error(ErrNewPipeline(result.Error))
		return
	}

	if result.Data == nil {
		// No informer was registered: the watch-list (or the output resource
		// filter) selects nothing. Replace the previous snapshot so stores of
		// kinds no longer watched are not served to informer-store requests.
		h.setStores(map[string]cache.Store{})
		return
	}
	data, ok := result.Data.(map[string]cache.Store)
	if !ok || data == nil {
		// handle error: type mismatch or nil
		h.Log.Error(ErrNewPipeline(fmt.Errorf("unexpected type or nil data for result.Data")))
		return
	}

	h.setStores(data)
}

func (h *Handler) setStores(data map[string]cache.Store) {
	h.storesMu.Lock()
	h.stores = data
	h.storesMu.Unlock()
}
