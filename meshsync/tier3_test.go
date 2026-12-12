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
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

const (
	testWaitTimeout    = 2 * time.Second
	testIstioGroup     = "networking.istio.io"
	testIstioVSPlural  = "virtualservices"
	testIstioVSVersion = "v1beta1"
	testPromGroup      = "monitoring.coreos.com"
	testPromPlural     = "prometheuses"
	testPromVersion    = "v1"
)

func newTestCRDStore(t *testing.T, crds ...struct {
	group   string
	plural  string
	version string
}) cache.Store {
	t.Helper()
	store := cache.NewStore(func(obj any) (string, error) {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			return u.GetName(), nil
		}
		return "", nil
	})
	for _, c := range crds {
		u := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apiextensions.k8s.io/v1",
				"kind":       "CustomResourceDefinition",
				k8sKeyMetadata: map[string]any{
					k8sKeyName: c.plural + "." + c.group,
				},
				k8sKeySpec: map[string]any{
					"group": c.group,
					"names": map[string]any{
						"plural": c.plural,
					},
					"versions": []any{
						map[string]any{k8sKeyName: c.version, "served": true},
					},
				},
			},
		}
		require.NoError(t, store.Add(u))
	}
	return store
}

type tier3TestRecorder struct {
	mu      sync.Mutex
	events  chan string
	stopped map[string]chan struct{}
	configs map[string]map[string]config.PipelineConfigs
}

func newTier3TestRecorder() *tier3TestRecorder {
	return &tier3TestRecorder{
		events:  make(chan string, 16),
		stopped: make(map[string]chan struct{}),
		configs: make(map[string]map[string]config.PipelineConfigs),
	}
}

func (r *tier3TestRecorder) start(name string, cfgs map[string]config.PipelineConfigs, stopCh chan struct{}) {
	stoppedCh := make(chan struct{})
	r.mu.Lock()
	r.stopped[name] = stoppedCh
	r.configs[name] = cfgs
	r.mu.Unlock()

	r.events <- name
	<-stopCh
	close(stoppedCh)
}

func (r *tier3TestRecorder) waitStarted(t *testing.T, expected ...string) {
	t.Helper()
	remaining := make(map[string]struct{}, len(expected))
	for _, name := range expected {
		remaining[name] = struct{}{}
	}
	timer := time.NewTimer(testWaitTimeout)
	defer timer.Stop()
	for len(remaining) > 0 {
		select {
		case name := <-r.events:
			delete(remaining, name)
		case <-timer.C:
			t.Fatalf("timed out waiting for Tier-3 pipelines to start: %v", remaining)
		}
	}
}

func (r *tier3TestRecorder) waitStopped(t *testing.T, name string) {
	t.Helper()
	r.mu.Lock()
	ch, ok := r.stopped[name]
	r.mu.Unlock()
	require.True(t, ok, "Tier-3 pipeline %q was never started", name)
	timer := time.NewTimer(testWaitTimeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for Tier-3 pipeline %q to stop", name)
	}
}

func newTier3TestHandler(t *testing.T) (*Handler, *tier3TestRecorder) {
	t.Helper()
	cfgHandler, err := provider.NewInMem(provider.Options{})
	require.NoError(t, err)

	resources := map[string]config.PipelineConfigs{
		infra.InfraIstio: {
			{Name: "virtualservices.v1beta1.networking.istio.io", PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents, Tier: config.Tier3},
		},
		infra.InfraPrometheusOperator: {
			{Name: "prometheuses.v1.monitoring.coreos.com", PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents, Tier: config.Tier3},
		},
	}
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, resources))

	rec := newTier3TestRecorder()
	h := &Handler{
		Config:        cfgHandler,
		tier3Managers: make(map[string]*tier3Pipeline),
		tier3Starter:  rec.start,
	}
	t.Cleanup(h.ShutdownTier3Pipelines)
	return h, rec
}

func TestTier3_NoOpWhenTierConfigAbsent(t *testing.T) {
	h, rec := newTier3TestHandler(t)
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}

	assert.Nil(t, h.loadDiscoveryConfig())
	h.runInfraDetectionAndTier3(nil, stores)

	h.tier3Mu.Lock()
	assert.Empty(t, h.tier3Managers)
	h.tier3Mu.Unlock()

	assert.Empty(t, rec.events)
}

func TestTier3_DetectAndStartOnlyEnabledInfra(t *testing.T) {
	h, rec := newTier3TestHandler(t)
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testPromGroup, testPromPlural, testPromVersion},
		),
	}

	discoveryCfg := &config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}
	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	rec.waitStarted(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	assert.Contains(t, h.tier3Managers, infra.InfraIstio)
	assert.NotContains(t, h.tier3Managers, infra.InfraPrometheusOperator)
	istioMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()

	rec.mu.Lock()
	assert.Contains(t, rec.configs[infra.InfraIstio], infra.InfraIstio)
	assert.NotContains(t, rec.configs[infra.InfraIstio], infra.InfraPrometheusOperator)
	rec.mu.Unlock()

	// Re-running with identical state must keep the existing manager running.
	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	h.tier3Mu.Lock()
	assert.Same(t, istioMgr, h.tier3Managers[infra.InfraIstio])
	h.tier3Mu.Unlock()
}

func TestTier3_DisableAndUndetectStopPipelines(t *testing.T) {
	h, rec := newTier3TestHandler(t)
	bothStores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testPromGroup, testPromPlural, testPromVersion},
		),
	}

	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, bothStores)
	rec.waitStarted(t, infra.InfraIstio, infra.InfraPrometheusOperator)

	// Disable istio while keeping prometheus-operator enabled and detected.
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{
		Mode:          config.DiscoveryModeTiered,
		DisabledInfra: []string{infra.InfraIstio},
	}, bothStores)
	rec.waitStopped(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	assert.NotContains(t, h.tier3Managers, infra.InfraIstio)
	assert.Contains(t, h.tier3Managers, infra.InfraPrometheusOperator)
	h.tier3Mu.Unlock()

	// Remove prometheus-operator CRD so it becomes undetected.
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{
		Mode:          config.DiscoveryModeTiered,
		DisabledInfra: []string{infra.InfraIstio},
	}, map[string]cache.Store{})
	rec.waitStopped(t, infra.InfraPrometheusOperator)

	h.tier3Mu.Lock()
	assert.Empty(t, h.tier3Managers)
	h.tier3Mu.Unlock()
}

func TestTier3_ModeSwitchToWhitelistBlacklistStopsAll(t *testing.T) {
	h, rec := newTier3TestHandler(t)
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}

	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, stores)
	rec.waitStarted(t, infra.InfraIstio)

	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeWhitelistBlacklist}, stores)
	rec.waitStopped(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	assert.Empty(t, h.tier3Managers)
	h.tier3Mu.Unlock()
}

func TestTier3_ShutdownCleanup(t *testing.T) {
	h, rec := newTier3TestHandler(t)
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testPromGroup, testPromPlural, testPromVersion},
		),
	}

	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, stores)
	rec.waitStarted(t, infra.InfraIstio, infra.InfraPrometheusOperator)

	h.ShutdownTier3Pipelines()
	rec.waitStopped(t, infra.InfraIstio)
	rec.waitStopped(t, infra.InfraPrometheusOperator)

	h.tier3Mu.Lock()
	assert.Empty(t, h.tier3Managers)
	h.tier3Mu.Unlock()

	// ShutdownTier3Pipelines must be safe to invoke repeatedly.
	h.ShutdownTier3Pipelines()
}

func TestTier3_LoadDiscoveryConfigAndSkipsDelegatedOrMissingScope(t *testing.T) {
	h, rec := newTier3TestHandler(t)

	// Load from config.DiscoveryKey when watchList is nil.
	require.NoError(t, h.Config.SetObject(config.DiscoveryKey, config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}))
	loaded := h.loadDiscoveryConfig()
	require.NotNil(t, loaded)
	assert.Equal(t, config.DiscoveryModeTiered, loaded.Mode)

	// WatchList takes precedence over config.DiscoveryKey.
	h.watchList = &config.MeshsyncConfig{
		Discovery: &config.DiscoveryConfig{Mode: config.DiscoveryModeWhitelistBlacklist},
	}
	loaded = h.loadDiscoveryConfig()
	require.NotNil(t, loaded)
	assert.Equal(t, config.DiscoveryModeWhitelistBlacklist, loaded.Mode)

	// Delegated signature and signature with no scoped pipeline config are skipped.
	h.tier3Signatures = []infra.InfraSignature{
		{Name: infra.InfraIstio, IndicatorCRDs: []string{"virtualservices.v1beta1.networking.istio.io"}, Tier3ResourceKey: infra.InfraIstio, DelegateToAdapter: true},
		{Name: infra.InfraLinkerd, IndicatorCRDs: []string{"serviceprofiles.v1alpha2.linkerd.io"}, Tier3ResourceKey: infra.InfraLinkerd},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{"networking.istio.io", "virtualservices", "v1beta1"},
			struct{ group, plural, version string }{"linkerd.io", "serviceprofiles", "v1alpha2"},
		),
	}
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, stores)

	h.tier3Mu.Lock()
	assert.Empty(t, h.tier3Managers)
	h.tier3Mu.Unlock()
	assert.Empty(t, rec.events)
}
