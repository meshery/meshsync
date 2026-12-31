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
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/meshery/meshsync/internal/config"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

// SetWatchList records the MeshSync CR watch-list MeshSync started with, so
// the MeshSync CR watch can tell a real change from a replay of the same
// object. It must be called before WatchMeshsyncCR starts; nil means no
// watch-list was read at startup, and the first valid one seen is applied.
func (h *Handler) SetWatchList(cfg *config.MeshsyncConfig) {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	h.watchList = cfg
}

// SetMeshsyncCRNamespace sets the namespace WatchMeshsyncCR watches the
// MeshSync custom resource in; empty means the default namespace. It must be
// called before WatchMeshsyncCR starts.
func (h *Handler) SetMeshsyncCRNamespace(namespace string) {
	h.meshsyncCRNamespace = namespace
}

// WatchMeshsyncCR watches the MeshSync custom resource and hot-reloads its
// watch-list: a changed whitelist or blacklist is written to the discovery
// config and followed by a resync, so the change applies without a pod
// restart. It runs until the stop signal fires, re-establishing the watch with
// the same backoff as WatchCRDs.
func (h *Handler) WatchMeshsyncCR() {
	h.runWatchLoop("WatchMeshsyncCR", h.watchMeshsyncCRIteration)
}

func (h *Handler) watchMeshsyncCRIteration() error {
	ctx, cancel := h.stopContext()
	defer cancel()

	if h.kubeClient == nil || h.kubeClient.DynamicKubeClient == nil {
		return ErrNilClient()
	}
	crWatcher, err := config.WatchMeshsyncCR(ctx, h.kubeClient.DynamicKubeClient, h.meshsyncCRNamespace)
	if err != nil {
		return err
	}
	defer crWatcher.Stop()

	for {
		select {
		case <-h.stopSignal():
			return nil
		case event, ok := <-crWatcher.ResultChan():
			if !ok {
				h.Log.Debug("meshsync::Handler::watchMeshsyncCRIteration crWatcher.ResultChan() was closed")
				return nil
			}
			if err := h.handleMeshsyncCREvent(event); err != nil {
				return err
			}
		}
	}
}

// handleMeshsyncCREvent applies one MeshSync CR watch event. It returns an
// error only for a watch ERROR event (for example 410 Gone), which ends the
// iteration so the watch is re-established from the current object.
func (h *Handler) handleMeshsyncCREvent(event watch.Event) error {
	switch event.Type {
	case watch.Added, watch.Modified:
	case watch.Deleted:
		// Fail safe: losing the CR is not a request to change what is watched.
		h.Log.Warnf("MeshSync custom resource was deleted; keeping the current watch-list")
		return nil
	case watch.Error:
		return ErrWatchMeshsyncCR(apierrors.FromObject(event.Object))
	default:
		// BOOKMARK carries no object state.
		return nil
	}

	cr, ok := event.Object.(*unstructured.Unstructured)
	if !ok {
		h.Log.Debugf("Handler::WatchMeshsyncCR: unexpected object type %T, skipping", event.Object)
		return nil
	}
	if !h.reloadWatchList(cr) {
		return nil
	}

	h.Log.Info("MeshSync watch-list changed; resyncing informers")
	// Sent after applyWatchList has released configMu: the send blocks until
	// Run receives it, and must never wait while holding the lock.
	_, resyncCh := h.getSystemChannels()
	if resyncCh != nil {
		if !resyncCh.ReSyncInformerWithStop(h.stopSignal()) {
			h.Log.Debug("Dropping watch-list resync: stop signal received")
		}
	}
	return nil
}

// reloadWatchList parses the watch-list from cr and applies it. It reports
// whether the discovery config changed, i.e. whether a resync is needed.
func (h *Handler) reloadWatchList(cr *unstructured.Unstructured) bool {
	newCfg, err := config.ParseMeshsyncCRStrict(cr)
	if err != nil {
		// Fail safe: an invalid watch-list never replaces the one in effect.
		h.Log.Error(ErrReloadWatchList(err))
		return false
	}

	changed, err := h.applyWatchList(newCfg)
	if err != nil {
		// The watch-list is valid; storing the new discovery config failed.
		h.Log.Error(ErrSetObject(err))
		return false
	}
	if !changed {
		// Status-only updates and the ADDED replay on every (re)connect leave
		// the watch-list as it was; a resync would rebuild every informer for
		// nothing.
		h.Log.Debug("MeshSync CR event did not change the watch-list; skipping informer resync")
		return false
	}
	// Warn here, not in the parser, so replays do not repeat the warning.
	for _, warning := range config.UnknownEventWarnings(newCfg) {
		h.Log.Warnf("%s", warning)
	}
	return true
}

// applyWatchList makes newCfg the watch-list in effect. It rebuilds the
// ResourcesKey pipelines the way a fresh start would: the pipelines newCfg
// selects, plus a pipeline for every CRD seen at runtime that newCfg does not
// blacklist. It reports changed=false, and writes nothing, when newCfg carries
// the same watch-list as the one in effect.
func (h *Handler) applyWatchList(newCfg *config.MeshsyncConfig) (changed bool, err error) {
	h.configMu.Lock()
	defer h.configMu.Unlock()

	if h.watchList != nil && config.SameWatchList(h.watchList, newCfg) {
		return false, nil
	}

	resources := make(map[string]config.PipelineConfigs, len(newCfg.Pipelines))
	for key, pipelines := range newCfg.Pipelines {
		resources[key] = slices.Clone(pipelines)
	}
	global := resources[config.GlobalResourceKey]
	for _, name := range slices.Sorted(maps.Keys(h.knownCRDs)) {
		if global.Contains(name) || isBlacklisted(newCfg.BlackList, name) || h.isTier3ManagedCRD(newCfg.Discovery, name) {
			continue
		}
		global = global.Add(crdPipelineConfigFor(newCfg, name))
	}
	if len(global) > 0 {
		resources[config.GlobalResourceKey] = global
	}

	if err := h.persistWatchListLocked(resources, newCfg); err != nil {
		return false, err
	}
	h.BlackList = newCfg.BlackList
	h.watchList = newCfg
	return true, nil
}

// persistWatchListLocked writes DiscoveryKey before ResourcesKey and restores
// the previous effective discovery config (including any stored fallback when
// h.watchList is nil) if writing ResourcesKey fails.
func (h *Handler) persistWatchListLocked(resources map[string]config.PipelineConfigs, newCfg *config.MeshsyncConfig) error {
	prevDiscovery := config.DiscoveryConfig{}
	if prev := h.loadDiscoveryConfigLocked(); prev != nil {
		prevDiscovery = *prev
	}
	discovery := discoveryConfigValue(newCfg)
	if err := h.Config.SetObject(config.DiscoveryKey, discovery); err != nil {
		return err
	}
	if err := h.Config.SetObject(config.ResourcesKey, resources); err != nil {
		if rbErr := h.Config.SetObject(config.DiscoveryKey, prevDiscovery); rbErr != nil {
			return errors.Join(err, fmt.Errorf("rollback %s: %w", config.DiscoveryKey, rbErr))
		}
		return err
	}
	return nil
}

func discoveryConfigValue(cfg *config.MeshsyncConfig) config.DiscoveryConfig {
	if cfg == nil || cfg.Discovery == nil {
		return config.DiscoveryConfig{}
	}
	return *cfg.Discovery
}

// rememberCRDLocked records a CRD pipeline name seen by the CRD watch. The
// caller must hold configMu.
func (h *Handler) rememberCRDLocked(name string) {
	if h.knownCRDs == nil {
		h.knownCRDs = make(map[string]struct{})
	}
	h.knownCRDs[name] = struct{}{}
}

// crdPipelineConfigFor is the pipeline registered for a CRD discovered at
// runtime, preserving explicit whitelist Events from watchList when present
// and falling back to config.DefaultEvents otherwise.
func crdPipelineConfigFor(watchList *config.MeshsyncConfig, name string) config.PipelineConfig {
	return config.PipelineConfig{
		Name:      name,
		PublishTo: config.DefaultPublishingSubject,
		Events:    watchList.PipelineEventsFor(name),
	}
}
