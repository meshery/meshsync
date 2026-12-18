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
	"cmp"
	"slices"
	"strings"
	"sync"

	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/pipeline"
	"k8s.io/client-go/tools/cache"
)

type tier3Pipeline struct {
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
	entries  config.PipelineConfigs
}

func (p *tier3Pipeline) stop() {
	if p == nil || p.stopCh == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.stopCh)
	})
}

// loadDiscoveryConfig returns the active DiscoveryConfig if tier-config was
// provided in the MeshSync CR (or stored under config.DiscoveryKey), or nil
// when running in legacy whitelist/blacklist mode.
func (h *Handler) loadDiscoveryConfig() *config.DiscoveryConfig {
	h.configMu.Lock()
	var watchListCfg *config.DiscoveryConfig
	if h.watchList != nil {
		watchListCfg = h.watchList.Discovery
	}
	h.configMu.Unlock()
	if watchListCfg != nil {
		return watchListCfg
	}
	if h.Config == nil {
		return nil
	}
	var stored config.DiscoveryConfig
	if err := h.Config.GetObject(config.DiscoveryKey, &stored); err != nil {
		return nil
	}
	if stored.Mode == "" && len(stored.EnabledInfra) == 0 && len(stored.DisabledInfra) == 0 {
		return nil
	}
	return &stored
}

func (h *Handler) infraSignatures() []infra.InfraSignature {
	if len(h.tier3Signatures) > 0 {
		return h.tier3Signatures
	}
	return infra.DefaultSignatures()
}

// runInfraDetectionAndTier3 detects installed infrastructure from already-synced
// informer stores, starts scoped Tier-3 pipelines for newly detected and
// enabled infrastructure, and stops/removes pipelines for infrastructure that
// disappeared or was disabled. When discoveryCfg is nil or not in tiered mode,
// it tears down any active Tier-3 pipelines and acts as a no-op otherwise.
func (h *Handler) runInfraDetectionAndTier3(discoveryCfg *config.DiscoveryConfig, stores map[string]cache.Store) {
	if discoveryCfg == nil || discoveryCfg.Mode != config.DiscoveryModeTiered {
		h.ShutdownTier3Pipelines()
		return
	}

	detected := infra.Detect(stores, h.infraSignatures())
	desired := make(map[string]infra.DetectedInfra, len(detected))
	for _, d := range detected {
		if d.DelegateToAdapter || !discoveryCfg.IsInfraEnabled(d.Name) {
			continue
		}
		desired[d.Name] = d
	}

	pipelineConfigs, err := h.loadPipelineConfigs()
	if err != nil {
		h.logError(err)
		return
	}

	h.reconcileTier3Managers(desired, pipelineConfigs)
}

func (h *Handler) reconcileTier3Managers(desired map[string]infra.DetectedInfra, pipelineConfigs map[string]config.PipelineConfigs) {
	h.tier3Mu.Lock()
	if h.tier3Managers == nil {
		h.tier3Managers = make(map[string]*tier3Pipeline)
	}
	if h.tier3Active == nil {
		h.tier3Active = make(map[*tier3Pipeline]struct{})
	}

	for name, mgr := range h.tier3Managers {
		if _, keep := desired[name]; !keep {
			h.logDebugf("Stopping Tier-3 pipeline for %q (undetected or disabled)", name)
			mgr.stop()
			delete(h.tier3Managers, name)
		}
	}

	for name, d := range desired {
		scoped := scopedTier3Configs(d, pipelineConfigs)
		nextEntries := normalizeScopedEntries(scoped)
		if mgr, running := h.tier3Managers[name]; running {
			if equalPipelineConfigs(mgr.entries, nextEntries) {
				continue
			}
			// Scoped config changed (for example, a new indicator CRD was
			// installed or PublishTo/Events updated); recycle the manager.
			h.logDebugf("Restarting Tier-3 pipeline for %q (scoped config changed)", name)
			mgr.stop()
			delete(h.tier3Managers, name)
		}
		if len(scoped) == 0 {
			h.logDebugf("Skipping Tier-3 pipeline for %q: no scoped pipeline configs for key %q", name, d.Tier3ResourceKey)
			continue
		}
		mgr := &tier3Pipeline{
			stopCh:  make(chan struct{}),
			doneCh:  make(chan struct{}),
			entries: nextEntries,
		}
		h.tier3Managers[name] = mgr
		h.tier3Active[mgr] = struct{}{}
		go func(infraName string, cfgs map[string]config.PipelineConfigs, m *tier3Pipeline) {
			defer func() {
				h.tier3Mu.Lock()
				delete(h.tier3Active, m)
				h.tier3Mu.Unlock()
				close(m.doneCh)
			}()
			h.runTier3Pipeline(infraName, cfgs, m.stopCh)
		}(name, scoped, mgr)
	}
	h.tier3Mu.Unlock()
}

func normalizeScopedEntries(scoped map[string]config.PipelineConfigs) config.PipelineConfigs {
	entries := scoped[config.LocalResourceKey]
	if len(entries) == 0 {
		return nil
	}
	normalized := make(config.PipelineConfigs, len(entries))
	for i, entry := range entries {
		events := slices.Clone(entry.Events)
		slices.Sort(events)
		entry.Events = slices.Compact(events)
		normalized[i] = entry
	}
	slices.SortFunc(normalized, comparePipelineConfig)
	return slices.CompactFunc(normalized, equalPipelineConfig)
}

func comparePipelineConfig(a, b config.PipelineConfig) int {
	if c := cmp.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	if c := cmp.Compare(a.PublishTo, b.PublishTo); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Tier, b.Tier); c != 0 {
		return c
	}
	return cmp.Compare(strings.Join(a.Events, "\x00"), strings.Join(b.Events, "\x00"))
}

func equalPipelineConfig(a, b config.PipelineConfig) bool {
	return a.Name == b.Name &&
		a.PublishTo == b.PublishTo &&
		a.Tier == b.Tier &&
		slices.Equal(a.Events, b.Events)
}

func equalPipelineConfigs(a, b config.PipelineConfigs) bool {
	return slices.EqualFunc(a, b, equalPipelineConfig)
}

// scopedTier3Configs resolves the informer entries for a detected Tier-3
// infrastructure and maps them under config.LocalResourceKey, which is a stage
// key consumed by pipeline.New. It prefers explicit entries under
// d.Tier3ResourceKey when present and otherwise derives default Tier-3 entries
// from d.MatchedCRDs so standard startup and reload paths (which populate only
// "global" and "local") work out of the box. Any resource already registered in
// the primary global or local pipeline is skipped to avoid attaching duplicate
// event handlers to the same shared informer.
func scopedTier3Configs(d infra.DetectedInfra, all map[string]config.PipelineConfigs) map[string]config.PipelineConfigs {
	var raw config.PipelineConfigs
	if d.Tier3ResourceKey != "" && len(all) > 0 && len(all[d.Tier3ResourceKey]) > 0 {
		raw = slices.Clone(all[d.Tier3ResourceKey])
	} else if len(d.MatchedCRDs) > 0 {
		raw = make(config.PipelineConfigs, 0, len(d.MatchedCRDs))
		for _, crd := range d.MatchedCRDs {
			raw = append(raw, config.PipelineConfig{
				Name:      crd,
				PublishTo: config.DefaultPublishingSubject,
				Events:    config.DefaultEvents,
				Tier:      config.Tier3,
			})
		}
	}

	global := all[config.GlobalResourceKey]
	local := all[config.LocalResourceKey]
	entries := make(config.PipelineConfigs, 0, len(raw))
	for _, entry := range raw {
		if global.Contains(entry.Name) || local.Contains(entry.Name) {
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil
	}
	return map[string]config.PipelineConfigs{
		config.LocalResourceKey: entries,
	}
}

func (h *Handler) runTier3Pipeline(name string, pipelineConfigs map[string]config.PipelineConfigs, stopCh chan struct{}) {
	if h.tier3Starter != nil {
		h.tier3Starter(name, pipelineConfigs, stopCh)
		return
	}

	h.lifecycleMu.Lock()
	inf := h.informer
	h.lifecycleMu.Unlock()
	if inf == nil {
		h.logWarnf("Tier-3 pipeline for %q skipped: informer is nil", name)
		return
	}

	h.logDebugf("Starting Tier-3 pipeline for %q", name)
	pl := pipeline.New(h.Log, inf, h.emit, pipelineConfigs, stopCh, h.clusterID, h.outputFiltration)
	result := pl.Run()
	if result == nil {
		h.logError(ErrNewPipeline(ErrNilPipelineResult()))
		return
	}
	if result.Error != nil {
		h.logError(ErrNewPipeline(result.Error))
	}
}

// ShutdownTier3Pipelines stops every currently active Tier-3 pipeline, clears
// the manager registry, and waits for those snapshotted goroutines to exit.
// Shutdown is not terminal: later reconciliation (for example after a resync or
// mode switch) may start new Tier-3 pipelines, and a concurrent
// reconcileTier3Managers call may start one after the snapshot without
// ShutdownTier3Pipelines waiting on it. Safe to call multiple times.
func (h *Handler) ShutdownTier3Pipelines() {
	h.tier3Mu.Lock()
	for name, mgr := range h.tier3Managers {
		h.logDebugf("Shutting down Tier-3 pipeline for %q", name)
		mgr.stop()
		delete(h.tier3Managers, name)
	}
	active := make([]*tier3Pipeline, 0, len(h.tier3Active))
	for mgr := range h.tier3Active {
		mgr.stop()
		active = append(active, mgr)
	}
	h.tier3Mu.Unlock()

	for _, mgr := range active {
		<-mgr.doneCh
	}
}
