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
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/cache"
)

const (
	testWaitTimeout    = 2 * time.Second
	testIstioGroup     = "networking.istio.io"
	testIstioVSPlural  = "virtualservices"
	testIstioGWPlural  = "gateways"
	testIstioVSVersion = "v1beta1"
	testPromGroup      = "monitoring.coreos.com"
	testPromPlural     = "prometheuses"
	testPromVersion    = "v1"
	testIstioVSName    = "virtualservices.v1beta1.networking.istio.io"
	testIstioGWName    = "gateways.v1beta1.networking.istio.io"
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
	localEntries := rec.configs[infra.InfraIstio][config.LocalResourceKey]
	require.Len(t, localEntries, 1)
	assert.Equal(t, testIstioVSName, localEntries[0].Name)
	assert.NotContains(t, rec.configs[infra.InfraIstio], infra.InfraIstio)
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

	// Delegated signature and label-only signature with no scoped pipeline config are skipped.
	h.tier3Signatures = []infra.InfraSignature{
		{Name: infra.InfraIstio, IndicatorCRDs: []string{testIstioVSName}, Tier3ResourceKey: infra.InfraIstio, DelegateToAdapter: true},
		{Name: infra.InfraLinkerd, IndicatorLabels: map[string]string{"linkerd.io/inject": "enabled"}, Tier3ResourceKey: infra.InfraLinkerd},
	}
	nsStore := cache.NewStore(func(obj any) (string, error) {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			return u.GetName(), nil
		}
		return "", nil
	})
	ns := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			k8sKeyMetadata: map[string]any{
				k8sKeyName: "linkerd-ns",
				"labels":   map[string]any{"linkerd.io/inject": "enabled"},
			},
		},
	}
	require.NoError(t, nsStore.Add(ns))
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
		infra.NamespacesStoreKey: nsStore,
	}
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, stores)

	h.tier3Mu.Lock()
	assert.Empty(t, h.tier3Managers)
	h.tier3Mu.Unlock()
	assert.Empty(t, rec.events)
}

func TestTier3_DerivesEntriesWhenOnlyGlobalLocalConfigured(t *testing.T) {
	cfgHandler, err := provider.NewInMem(provider.Options{})
	require.NoError(t, err)
	// Standard startup/reload configs only contain "global" and "local" keys.
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {},
		config.LocalResourceKey:  {},
	}))

	rec := newTier3TestRecorder()
	h := &Handler{
		Config:        cfgHandler,
		tier3Managers: make(map[string]*tier3Pipeline),
		tier3Starter:  rec.start,
	}
	t.Cleanup(h.ShutdownTier3Pipelines)

	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}, stores)
	rec.waitStarted(t, infra.InfraIstio)

	rec.mu.Lock()
	entries := rec.configs[infra.InfraIstio][config.LocalResourceKey]
	rec.mu.Unlock()
	require.Len(t, entries, 1)
	assert.Equal(t, testIstioVSName, entries[0].Name)
	assert.Equal(t, config.Tier3, entries[0].Tier)

	// When the primary global pipeline already watches the same CRD, skip it to
	// avoid registering duplicate event handlers on the shared informer.
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {{Name: testIstioVSName, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents}},
		config.LocalResourceKey:  {},
	}))
	assert.Nil(t, scopedTier3Configs(infra.DetectedInfra{
		Name:             infra.InfraIstio,
		MatchedCRDs:      []string{testIstioVSName},
		Tier3ResourceKey: infra.InfraIstio,
	}, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {{Name: testIstioVSName, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents}},
	}, nil))
}

func TestTier3_RealPipelineRegistersScopedInformer(t *testing.T) {
	vsGVR := schema.GroupVersionResource{
		Group:    testIstioGroup,
		Version:  testIstioVSVersion,
		Resource: testIstioVSPlural,
	}
	scheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		vsGVR: "VirtualServiceList",
	})
	inf := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dynClient, 0, "", nil)

	h := &Handler{
		informer:      inf,
		tier3Managers: make(map[string]*tier3Pipeline),
	}

	// Production-shaped config map only contains "global" and "local" keys.
	prodConfigs := map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {},
		config.LocalResourceKey:  {},
	}
	scoped := scopedTier3Configs(infra.DetectedInfra{
		Name:             infra.InfraIstio,
		MatchedCRDs:      []string{testIstioVSName},
		Tier3ResourceKey: infra.InfraIstio,
	}, prodConfigs, nil)
	require.Contains(t, scoped, config.LocalResourceKey)

	stopCh := make(chan struct{})
	pl := pipeline.New(h.Log, inf, h.emit, scoped, stopCh, h.clusterID, h.outputFiltration)
	type pipeOutcome struct {
		err    error
		stores map[string]cache.Store
		hasMap bool
	}
	resCh := make(chan pipeOutcome, 1)
	go func() {
		result := pl.Run()
		if result == nil {
			resCh <- pipeOutcome{}
			return
		}
		stores, ok := result.Data.(map[string]cache.Store)
		resCh <- pipeOutcome{err: result.Error, stores: stores, hasMap: ok}
	}()

	close(stopCh)
	// myntra/pipeline waits up to 5s during internal stage drain before returning.
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case out := <-resCh:
		assert.NoError(t, out.err)
		require.True(t, out.hasMap, "expected map[string]cache.Store from real pipeline.New")
		assert.Contains(t, out.stores, testIstioVSName, "expected scoped informer to be registered")
	case <-timer.C:
		t.Fatal("timed out waiting for real Tier-3 pipeline to exit")
	}
}

func TestTier3_RestartManagerWhenMatchedCRDsChange(t *testing.T) {
	cfgHandler, err := provider.NewInMem(provider.Options{})
	require.NoError(t, err)
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {},
		config.LocalResourceKey:  {},
	}))

	rec := newTier3TestRecorder()
	h := &Handler{
		Config:        cfgHandler,
		tier3Managers: make(map[string]*tier3Pipeline),
		tier3Starter:  rec.start,
	}
	t.Cleanup(h.ShutdownTier3Pipelines)

	discoveryCfg := &config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}

	// Start with only VirtualService CRD.
	initialStores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	h.runInfraDetectionAndTier3(discoveryCfg, initialStores)
	rec.waitStarted(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	firstMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()
	require.NotNil(t, firstMgr)

	// Re-running with identical CRD set keeps the same manager.
	h.runInfraDetectionAndTier3(discoveryCfg, initialStores)
	h.tier3Mu.Lock()
	assert.Same(t, firstMgr, h.tier3Managers[infra.InfraIstio])
	h.tier3Mu.Unlock()

	// Add Gateway CRD; the manager must be stopped and replaced with both CRDs.
	expandedStores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testIstioGroup, "gateways", testIstioVSVersion},
		),
	}
	h.runInfraDetectionAndTier3(discoveryCfg, expandedStores)
	rec.waitStarted(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	secondMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()
	require.NotNil(t, secondMgr)
	assert.NotSame(t, firstMgr, secondMgr)
	gotNames := make([]string, 0, len(secondMgr.entries))
	for _, entry := range secondMgr.entries {
		gotNames = append(gotNames, entry.Name)
	}
	assert.Equal(t, []string{
		"gateways.v1beta1.networking.istio.io",
		testIstioVSName,
	}, gotNames)

	select {
	case <-firstMgr.stopCh:
	default:
		t.Fatal("expected previous Tier-3 manager stopCh to be closed after resource change")
	}
}

func TestTier3_RestartManagerOnSameNamesConfigChange(t *testing.T) {
	cfgHandler, err := provider.NewInMem(provider.Options{})
	require.NoError(t, err)
	rec := newTier3TestRecorder()
	h := &Handler{
		Config:        cfgHandler,
		tier3Managers: make(map[string]*tier3Pipeline),
		tier3Starter:  rec.start,
	}
	t.Cleanup(h.ShutdownTier3Pipelines)

	discoveryCfg := &config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}

	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		infra.InfraIstio: {
			{Name: testIstioVSName, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents, Tier: config.Tier3},
		},
	}))
	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	rec.waitStarted(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	firstMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()
	require.NotNil(t, firstMgr)

	// Duplicate entry with identical fields must NOT trigger a spurious restart.
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		infra.InfraIstio: {
			{Name: testIstioVSName, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents, Tier: config.Tier3},
			{Name: testIstioVSName, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents, Tier: config.Tier3},
		},
	}))
	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	h.tier3Mu.Lock()
	assert.Same(t, firstMgr, h.tier3Managers[infra.InfraIstio])
	h.tier3Mu.Unlock()

	// Same resource name with a changed PublishTo MUST restart the manager.
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		infra.InfraIstio: {
			{Name: testIstioVSName, PublishTo: "meshery.meshsync.custom", Events: config.DefaultEvents, Tier: config.Tier3},
		},
	}))
	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	rec.waitStarted(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	secondMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()
	require.NotNil(t, secondMgr)
	assert.NotSame(t, firstMgr, secondMgr)
	require.Len(t, secondMgr.entries, 1)
	assert.Equal(t, "meshery.meshsync.custom", secondMgr.entries[0].PublishTo)

	select {
	case <-firstMgr.stopCh:
	default:
		t.Fatal("expected previous Tier-3 manager stopCh to be closed after PublishTo change")
	}
}

func TestTier3_ResyncShutsDownTier3BeforeInformerUpdate(t *testing.T) {
	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)
	h, rec := newTier3TestHandler(t)
	h.Log = log
	h.DiscoveryStarter = func(chan struct{}) {}
	t.Cleanup(h.discoveryWg.Wait)

	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, stores)
	rec.waitStarted(t, infra.InfraIstio)

	var updaterSawEmptyManagers bool
	var updaterSawStopped bool
	h.tier3Mu.Lock()
	activeMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()
	require.NotNil(t, activeMgr)

	h.InformerUpdater = func() error {
		h.tier3Mu.Lock()
		updaterSawEmptyManagers = len(h.tier3Managers) == 0
		h.tier3Mu.Unlock()
		select {
		case <-activeMgr.stopCh:
			updaterSawStopped = true
		default:
		}
		return nil
	}

	assert.False(t, h.restartDiscovery(nil))
	assert.True(t, updaterSawStopped, "expected Tier-3 stopCh to close before UpdateInformer")
	assert.True(t, updaterSawEmptyManagers, "expected tier3Managers to be cleared before UpdateInformer")
}

func TestTier3_RespectsBlackListAtStartup(t *testing.T) {
	cfgHandler, err := provider.NewInMem(provider.Options{})
	require.NoError(t, err)
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {},
		config.LocalResourceKey:  {},
	}))

	discoveryCfg := &config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testIstioGroup, testIstioGWPlural, testIstioVSVersion},
		),
	}

	t.Run("all CRDs blacklisted before first run", func(t *testing.T) {
		rec := newTier3TestRecorder()
		h := &Handler{
			Config:        cfgHandler,
			BlackList:     []string{testIstioVSName, testIstioGWName},
			tier3Managers: make(map[string]*tier3Pipeline),
			tier3Starter:  rec.start,
		}
		t.Cleanup(h.ShutdownTier3Pipelines)

		h.runInfraDetectionAndTier3(discoveryCfg, stores)

		h.tier3Mu.Lock()
		assert.Empty(t, h.tier3Managers)
		h.tier3Mu.Unlock()
		assert.Empty(t, rec.events)
	})

	t.Run("partial blacklist before first run", func(t *testing.T) {
		rec := newTier3TestRecorder()
		h := &Handler{
			Config:        cfgHandler,
			BlackList:     []string{testIstioVSName},
			tier3Managers: make(map[string]*tier3Pipeline),
			tier3Starter:  rec.start,
		}
		t.Cleanup(h.ShutdownTier3Pipelines)

		h.runInfraDetectionAndTier3(discoveryCfg, stores)
		rec.waitStarted(t, infra.InfraIstio)

		rec.mu.Lock()
		entries := rec.configs[infra.InfraIstio][config.LocalResourceKey]
		rec.mu.Unlock()
		require.Len(t, entries, 1)
		assert.Equal(t, testIstioGWName, entries[0].Name)
	})
}

func TestTier3_RespectsBlackList(t *testing.T) {
	// Explicit Tier-3 entries respect the blacklist as well as derived CRD entries.
	explicitScoped := scopedTier3Configs(infra.DetectedInfra{
		Name:             infra.InfraIstio,
		MatchedCRDs:      []string{testIstioVSName, testIstioGWName},
		Tier3ResourceKey: infra.InfraIstio,
	}, map[string]config.PipelineConfigs{
		infra.InfraIstio: {
			{Name: testIstioVSName, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents, Tier: config.Tier3},
			{Name: testIstioGWName, PublishTo: config.DefaultPublishingSubject, Events: config.DefaultEvents, Tier: config.Tier3},
		},
	}, []string{testIstioVSName})
	require.Len(t, explicitScoped[config.LocalResourceKey], 1)
	assert.Equal(t, testIstioGWName, explicitScoped[config.LocalResourceKey][0].Name)

	assert.Nil(t, scopedTier3Configs(infra.DetectedInfra{
		Name:             infra.InfraIstio,
		MatchedCRDs:      []string{testIstioVSName},
		Tier3ResourceKey: infra.InfraIstio,
	}, map[string]config.PipelineConfigs{}, []string{testIstioVSName}))

	cfgHandler, err := provider.NewInMem(provider.Options{})
	require.NoError(t, err)
	require.NoError(t, cfgHandler.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {},
		config.LocalResourceKey:  {},
	}))

	rec := newTier3TestRecorder()
	h := &Handler{
		Config:        cfgHandler,
		tier3Managers: make(map[string]*tier3Pipeline),
		tier3Starter:  rec.start,
	}
	t.Cleanup(h.ShutdownTier3Pipelines)

	discoveryCfg := &config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testIstioGroup, testIstioGWPlural, testIstioVSVersion},
		),
	}

	// Start with both Istio CRDs active.
	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	rec.waitStarted(t, infra.InfraIstio)

	rec.mu.Lock()
	unfilteredEntries := rec.configs[infra.InfraIstio][config.LocalResourceKey]
	rec.mu.Unlock()
	require.Len(t, unfilteredEntries, 2)

	h.tier3Mu.Lock()
	firstMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()
	require.NotNil(t, firstMgr)

	// Blacklisting one CRD restarts the manager scoped to the remaining CRD only.
	h.configMu.Lock()
	h.BlackList = []string{testIstioVSName}
	h.configMu.Unlock()

	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	rec.waitStarted(t, infra.InfraIstio)

	select {
	case <-firstMgr.stopCh:
	default:
		t.Fatal("expected previous Tier-3 manager stopCh to close after partial blacklist update")
	}

	h.tier3Mu.Lock()
	secondMgr := h.tier3Managers[infra.InfraIstio]
	h.tier3Mu.Unlock()
	require.NotNil(t, secondMgr)
	assert.NotSame(t, firstMgr, secondMgr)

	rec.mu.Lock()
	partialEntries := rec.configs[infra.InfraIstio][config.LocalResourceKey]
	rec.mu.Unlock()
	require.Len(t, partialEntries, 1)
	assert.Equal(t, testIstioGWName, partialEntries[0].Name)

	// Adding the remaining CRD to BlackList stops the running Tier-3 pipeline
	// without starting a replacement.
	h.configMu.Lock()
	h.BlackList = []string{testIstioVSName, testIstioGWName}
	h.configMu.Unlock()

	h.runInfraDetectionAndTier3(discoveryCfg, stores)
	rec.waitStopped(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	assert.Empty(t, h.tier3Managers)
	h.tier3Mu.Unlock()
}
