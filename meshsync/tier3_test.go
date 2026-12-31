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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/config/provider"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/pkg/model"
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
				k8sKeyAPIVersion: "apiextensions.k8s.io/v1",
				k8sKeyKind:       "CustomResourceDefinition",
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
	// Stage execution stops immediately once WaitForCacheSync unblocks on stopCh.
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
			struct{ group, plural, version string }{testIstioGroup, testIstioGWPlural, testIstioVSVersion},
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
		testIstioGWName,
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
			BlackList:     []string{" " + testIstioVSName + " "},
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

type publishedBrokerMsg struct {
	subject string
	msg     *broker.Message
}

type mockTier3Broker struct {
	broker.Handler
	mu       sync.Mutex
	msgs     []publishedBrokerMsg
	attempts int
	nextErr  error
}

func (m *mockTier3Broker) Publish(subject string, msg *broker.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempts++
	if m.nextErr != nil {
		return m.nextErr
	}
	m.msgs = append(m.msgs, publishedBrokerMsg{subject: subject, msg: msg})
	return nil
}

func (m *mockTier3Broker) attemptCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attempts
}

func (m *mockTier3Broker) setNextErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextErr = err
}

func (m *mockTier3Broker) snapshot() []publishedBrokerMsg {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]publishedBrokerMsg, len(m.msgs))
	copy(out, m.msgs)
	return out
}

func TestTier3_DelegatedInfraPublishesOnceAndTracksTransitions(t *testing.T) {
	h, rec := newTier3TestHandler(t)
	br := &mockTier3Broker{}
	h.Broker = br
	h.clusterID = "cluster-abc"
	h.tier3Signatures = []infra.InfraSignature{
		{
			Name:              infra.InfraIstio,
			IndicatorCRDs:     []string{testIstioVSName, testIstioGWName},
			Tier3ResourceKey:  infra.InfraIstio,
			DelegateToAdapter: true,
		},
	}

	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	cfg := &config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}

	// Initial detection publishes Add once and starts no in-process pipeline.
	h.runInfraDetectionAndTier3(cfg, stores)
	msgs := br.snapshot()
	require.Len(t, msgs, 1)
	assert.Equal(t, config.DefaultInfraDetectedSubject, msgs[0].subject)
	assert.Equal(t, broker.InfraDetected, msgs[0].msg.ObjectType)
	assert.Equal(t, broker.Add, msgs[0].msg.EventType)
	payload, ok := msgs[0].msg.Object.(*broker.DetectedInfraPayload)
	require.True(t, ok)
	assert.Equal(t, infra.InfraIstio, payload.Name)
	assert.Equal(t, []string{testIstioVSName}, payload.MatchedCRDs)
	assert.Equal(t, "cluster-abc", payload.ClusterID)
	assert.Empty(t, rec.events)

	// Steady-state resync with unchanged detection must not republish.
	h.runInfraDetectionAndTier3(cfg, stores)
	assert.Len(t, br.snapshot(), 1)

	// Adding another indicator CRD emits Update once with both CRDs.
	expandedStores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testIstioGroup, testIstioGWPlural, testIstioVSVersion},
		),
	}
	h.runInfraDetectionAndTier3(cfg, expandedStores)
	msgs = br.snapshot()
	require.Len(t, msgs, 2)
	assert.Equal(t, broker.Update, msgs[1].msg.EventType)
	updPayload, ok := msgs[1].msg.Object.(*broker.DetectedInfraPayload)
	require.True(t, ok)
	assert.Equal(t, []string{testIstioGWName, testIstioVSName}, updPayload.MatchedCRDs)

	// Preserving delegated history across ShutdownTier3Pipelines (as called by
	// restartDiscovery) must not re-emit Add on steady-state resync.
	h.ShutdownTier3Pipelines()
	h.runInfraDetectionAndTier3(cfg, expandedStores)
	assert.Len(t, br.snapshot(), 2)

	// Disabling or undetecting publishes Delete once.
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{
		Mode:          config.DiscoveryModeTiered,
		DisabledInfra: []string{infra.InfraIstio},
	}, expandedStores)
	msgs = br.snapshot()
	require.Len(t, msgs, 3)
	assert.Equal(t, broker.Delete, msgs[2].msg.EventType)
	delPayload, ok := msgs[2].msg.Object.(*broker.DetectedInfraPayload)
	require.True(t, ok)
	assert.Equal(t, infra.InfraIstio, delPayload.Name)

	// Subsequent steady-state while disabled must not republish Delete.
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{
		Mode:          config.DiscoveryModeTiered,
		DisabledInfra: []string{infra.InfraIstio},
	}, expandedStores)
	assert.Len(t, br.snapshot(), 3)
}

func TestTier3_DelegatedInfraNilBrokerOrPublishErrorIsNonFatal(t *testing.T) {
	sig := []infra.InfraSignature{
		{
			Name:              infra.InfraIstio,
			IndicatorCRDs:     []string{testIstioVSName},
			Tier3ResourceKey:  infra.InfraIstio,
			DelegateToAdapter: true,
		},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	cfg := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}

	// Nil broker must log, not panic, and not record state so a broker wired up
	// later receives the Add transition on the next resync.
	nilHandler, _ := newTier3TestHandler(t)
	nilHandler.tier3Signatures = sig
	nilHandler.runInfraDetectionAndTier3(cfg, stores)
	lateBr := &mockTier3Broker{}
	nilHandler.Broker = lateBr
	nilHandler.runInfraDetectionAndTier3(cfg, stores)
	require.Len(t, lateBr.snapshot(), 1)
	assert.Equal(t, broker.Add, lateBr.snapshot()[0].msg.EventType)

	// Failing Publish must actually reach Broker.Publish, log without blocking,
	// and roll back pending state so a later resync retries and succeeds.
	errHandler, _ := newTier3TestHandler(t)
	errHandler.tier3Signatures = sig
	br := &mockTier3Broker{
		nextErr: meshkiterrors.New("TEST", meshkiterrors.Alert, []string{"publish failed"}, nil, nil, nil),
	}
	errHandler.Broker = br
	errHandler.runInfraDetectionAndTier3(cfg, stores)
	assert.Equal(t, 1, br.attemptCount(), "expected Broker.Publish to be attempted")
	assert.Empty(t, br.snapshot())

	// Clear error and resync: rolled-back Add must be retried and succeed.
	br.setNextErr(nil)
	errHandler.runInfraDetectionAndTier3(cfg, stores)
	assert.Equal(t, 2, br.attemptCount())
	msgs := br.snapshot()
	require.Len(t, msgs, 1)
	assert.Equal(t, broker.Add, msgs[0].msg.EventType)
}

func TestTier3_DelegatedInfraRetriesAddUpdateDeleteWithoutResync(t *testing.T) {
	sig := []infra.InfraSignature{
		{
			Name:              infra.InfraIstio,
			IndicatorCRDs:     []string{testIstioVSName, testIstioGWName},
			Tier3ResourceKey:  infra.InfraIstio,
			DelegateToAdapter: true,
		},
	}
	baseStores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	expandedStores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
			struct{ group, plural, version string }{testIstioGroup, testIstioGWPlural, testIstioVSVersion},
		),
	}
	cfg := &config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{infra.InfraIstio},
	}
	transientErr := meshkiterrors.New("TEST", meshkiterrors.Alert, []string{"transient broker error"}, nil, nil, nil)

	h, _ := newTier3TestHandler(t)
	h.tier3Signatures = sig
	h.delegatedRetryBaseDelay = 10 * time.Millisecond
	h.delegatedRetryMaxDelay = 30 * time.Millisecond
	t.Cleanup(func() {
		h.ShutdownTier3Pipelines()
		h.stopDelegatedRetry()
	})

	br := &mockTier3Broker{nextErr: transientErr}
	h.Broker = br

	// Add fails once, then auto-retries without another resync.
	h.runInfraDetectionAndTier3(cfg, baseStores)
	require.GreaterOrEqual(t, br.attemptCount(), 1)
	br.setNextErr(nil)
	require.Eventually(t, func() bool {
		msgs := br.snapshot()
		return len(msgs) == 1 && msgs[0].msg.EventType == broker.Add
	}, testWaitTimeout, 5*time.Millisecond)

	// Update fails once, then auto-retries without another resync.
	br.setNextErr(transientErr)
	h.runInfraDetectionAndTier3(cfg, expandedStores)
	br.setNextErr(nil)
	require.Eventually(t, func() bool {
		msgs := br.snapshot()
		return len(msgs) == 2 && msgs[1].msg.EventType == broker.Update
	}, testWaitTimeout, 5*time.Millisecond)

	// Delete fails once, then auto-retries without another resync.
	br.setNextErr(transientErr)
	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{
		Mode:          config.DiscoveryModeTiered,
		DisabledInfra: []string{infra.InfraIstio},
	}, expandedStores)
	br.setNextErr(nil)
	require.Eventually(t, func() bool {
		msgs := br.snapshot()
		return len(msgs) == 3 && msgs[2].msg.EventType == broker.Delete
	}, testWaitTimeout, 5*time.Millisecond)
}

func TestTier3_DelegatedInfraDeleteRetrySurvivesLeavingTieredMode(t *testing.T) {
	sig := []infra.InfraSignature{
		{
			Name:              infra.InfraIstio,
			IndicatorCRDs:     []string{testIstioVSName},
			Tier3ResourceKey:  infra.InfraIstio,
			DelegateToAdapter: true,
		},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	tieredCfg := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}
	transientErr := meshkiterrors.New("TEST", meshkiterrors.Alert, []string{"transient delete error"}, nil, nil, nil)

	h, _ := newTier3TestHandler(t)
	h.tier3Signatures = sig
	h.delegatedRetryBaseDelay = 10 * time.Millisecond
	h.delegatedRetryMaxDelay = 30 * time.Millisecond
	t.Cleanup(func() {
		h.ShutdownTier3Pipelines()
		h.stopDelegatedRetry()
	})

	br := &mockTier3Broker{}
	h.Broker = br

	h.runInfraDetectionAndTier3(tieredCfg, stores)
	require.Len(t, br.snapshot(), 1)
	assert.Equal(t, broker.Add, br.snapshot()[0].msg.EventType)

	// Leaving tiered mode calls reconcileDelegatedInfra(nil) followed immediately
	// by ShutdownTier3Pipelines(). The failed Delete retry must stay alive.
	br.setNextErr(transientErr)
	h.runInfraDetectionAndTier3(nil, stores)
	br.setNextErr(nil)

	require.Eventually(t, func() bool {
		msgs := br.snapshot()
		return len(msgs) == 2 && msgs[1].msg.EventType == broker.Delete
	}, testWaitTimeout, 5*time.Millisecond)
}

func TestTier3_DelegatedInfraFailureDuringSuccessfulRetryExitReschedules(t *testing.T) {
	sig := []infra.InfraSignature{
		{
			Name:              infra.InfraIstio,
			IndicatorCRDs:     []string{testIstioVSName},
			Tier3ResourceKey:  infra.InfraIstio,
			DelegateToAdapter: true,
		},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	cfg := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}
	transientErr := meshkiterrors.New("TEST", meshkiterrors.Alert, []string{"transient error"}, nil, nil, nil)

	h, _ := newTier3TestHandler(t)
	h.tier3Signatures = sig
	h.delegatedRetryBaseDelay = 10 * time.Millisecond
	h.delegatedRetryMaxDelay = 30 * time.Millisecond
	t.Cleanup(func() {
		h.ShutdownTier3Pipelines()
		h.stopDelegatedRetry()
	})

	// Hold the publish mutex across a successful retry's completion check:
	// the retry must have already cleared tier3DelegatedRetryCancel before
	// releasing tier3DelegatedPublishMu so an immediately following failed
	// reconcile schedules a new retry.
	br := &mockTier3Broker{nextErr: transientErr}
	h.Broker = br

	h.runInfraDetectionAndTier3(cfg, stores)
	br.setNextErr(nil)
	require.Eventually(t, func() bool {
		msgs := br.snapshot()
		return len(msgs) == 1 && msgs[0].msg.EventType == broker.Add
	}, testWaitTimeout, 5*time.Millisecond)

	// Acquire the publish mutex right after the retry succeeded: retry ownership
	// must already be cleared before the mutex was released.
	h.tier3DelegatedPublishMu.Lock()
	h.tier3Mu.Lock()
	retryHandle := h.tier3DelegatedRetryCancel
	h.tier3Mu.Unlock()
	h.tier3DelegatedPublishMu.Unlock()
	assert.Nil(t, retryHandle, "successful retry must clear tier3DelegatedRetryCancel before releasing tier3DelegatedPublishMu")

	// A failing transition right after must schedule a fresh retry and converge.
	br.setNextErr(transientErr)
	h.reconcileDelegatedInfra(nil)
	br.setNextErr(nil)
	require.Eventually(t, func() bool {
		msgs := br.snapshot()
		return len(msgs) == 2 && msgs[1].msg.EventType == broker.Delete
	}, testWaitTimeout, 5*time.Millisecond)
}

func TestTier3_DelegatedInfraRetryStopsOnStopSignal(t *testing.T) {
	sig := []infra.InfraSignature{
		{
			Name:              infra.InfraIstio,
			IndicatorCRDs:     []string{testIstioVSName},
			Tier3ResourceKey:  infra.InfraIstio,
			DelegateToAdapter: true,
		},
	}
	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	cfg := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}

	stopCh := make(chan struct{})
	h, _ := newTier3TestHandler(t)
	h.SetStopChannel(stopCh)
	h.tier3Signatures = sig
	h.delegatedRetryBaseDelay = 200 * time.Millisecond
	h.delegatedRetryMaxDelay = 200 * time.Millisecond

	br := &mockTier3Broker{
		nextErr: meshkiterrors.New("TEST", meshkiterrors.Alert, []string{"broker down"}, nil, nil, nil),
	}
	h.Broker = br

	h.runInfraDetectionAndTier3(cfg, stores)
	require.GreaterOrEqual(t, br.attemptCount(), 1)

	h.tier3DelegatedPublishMu.Lock()
	attemptsAtClose := br.attemptCount()
	close(stopCh)
	h.tier3DelegatedPublishMu.Unlock()

	done := make(chan struct{})
	go func() {
		h.tier3DelegatedRetryWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(testWaitTimeout):
		t.Fatal("delegated infra retry goroutine did not exit after stopCh closed")
	}
	assert.Equal(t, attemptsAtClose, br.attemptCount(), "expected no retry publish after stopCh closed")
}

type serializingMockBroker struct {
	broker.Handler
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	mu          sync.Mutex
	events      []broker.EventType
}

func (b *serializingMockBroker) Publish(_ string, msg *broker.Message) error {
	cur := b.inFlight.Add(1)
	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	time.Sleep(2 * time.Millisecond)
	b.mu.Lock()
	b.events = append(b.events, msg.EventType)
	b.mu.Unlock()
	b.inFlight.Add(-1)
	return nil
}

func TestTier3_DelegatedInfraReconcileIsSerialized(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	br := &serializingMockBroker{}
	h.Broker = br
	t.Cleanup(h.ShutdownTier3Pipelines)

	present := map[string]infra.DetectedInfra{
		infra.InfraIstio: {
			Name:              infra.InfraIstio,
			MatchedCRDs:       []string{testIstioVSName},
			Tier3ResourceKey:  infra.InfraIstio,
			DelegateToAdapter: true,
		},
	}

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				h.reconcileDelegatedInfra(present)
			} else {
				h.reconcileDelegatedInfra(nil)
			}
		}(i)
	}
	wg.Wait()

	assert.Equal(t, int32(1), br.maxInFlight.Load(), "Broker.Publish must not overlap across concurrent reconciles")
	br.mu.Lock()
	events := append([]broker.EventType(nil), br.events...)
	br.mu.Unlock()
	// Every Add must be followed by Delete before the next Add.
	for i := 1; i < len(events); i++ {
		assert.NotEqual(t, events[i-1], events[i], "unexpected consecutive %s events: %v", events[i], events)
	}
}

func newTier3SnapshotTestHandler(t *testing.T, objects ...runtime.Object) (*Handler, map[string]cache.Store) {
	t.Helper()

	log, err := logger.New("meshsync-tier3-snapshot-test", logger.Options{})
	require.NoError(t, err)

	vsGVR := schema.GroupVersionResource{
		Group:    testIstioGroup,
		Version:  testIstioVSVersion,
		Resource: testIstioVSPlural,
	}
	scheme := runtime.NewScheme()
	dynClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		vsGVR: "VirtualServiceList",
	}, objects...)
	inf := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dynClient, 0, "", nil)

	h, _ := newTier3TestHandler(t)
	h.Log = log
	h.informer = inf
	h.tier3Starter = nil
	h.SetEmitFunc(discovery.EmitFunc(func(_ model.DiscoveredResource, _ broker.EventType, _ config.PipelineConfig) error {
		return nil
	}))
	h.setStores(map[string]cache.Store{})

	crdStores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t,
			struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion},
		),
	}
	return h, crdStores
}

const testReviewsVSName = "reviews-vs"

func newTestVirtualService(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			k8sKeyAPIVersion: "networking.istio.io/v1beta1",
			k8sKeyKind:       "VirtualService",
			k8sKeyMetadata: map[string]any{
				k8sKeyName:      name,
				k8sKeyNamespace: namespace,
			},
		},
	}
}

func snapshotNames(objs []model.KubernetesResource) []string {
	names := make([]string, 0, len(objs))
	for _, obj := range objs {
		if obj.KubernetesResourceMeta != nil {
			names = append(names, obj.KubernetesResourceMeta.Name)
		}
	}
	return names
}

func TestTier3_SnapshotIncludesTier3AndHonorsNamespaceFilter(t *testing.T) {
	h, crdStores := newTier3SnapshotTestHandler(
		t,
		newTestVirtualService(testReviewsVSName, "default"),
		newTestVirtualService("hidden-vs", "ignored-ns"),
	)
	h.outputFiltration = config.OutputFiltrationContainer{
		NamespaceSet: config.NewOutputNamespaceSet("default"),
	}

	h.runInfraDetectionAndTier3(&config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, crdStores)

	require.Eventually(t, func() bool {
		return len(h.listStoreObjects()) == 1
	}, testWaitTimeout, 20*time.Millisecond)
	assert.Equal(t, []string{testReviewsVSName}, snapshotNames(h.listStoreObjects()))

	// Primary store replacement must not wipe active Tier-3 stores.
	h.setStores(map[string]cache.Store{})
	assert.Equal(t, []string{testReviewsVSName}, snapshotNames(h.listStoreObjects()))

	// Duplicate keys across primary and Tier-3 stores must not double-count objects.
	h.tier3Mu.Lock()
	h.storesMu.RLock()
	istioStore := h.tier3Stores[infra.InfraIstio][testIstioVSName]
	h.storesMu.RUnlock()
	h.tier3Mu.Unlock()
	require.NotNil(t, istioStore)

	h.setStores(map[string]cache.Store{testIstioVSName: istioStore})
	assert.Equal(t, []string{testReviewsVSName}, snapshotNames(h.listStoreObjects()))
}

func TestTier3_SnapshotPrunesOnDisableShutdownAndIgnoresStaleGoroutines(t *testing.T) {
	h, crdStores := newTier3SnapshotTestHandler(t, newTestVirtualService(testReviewsVSName, "default"))
	cfg := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}

	h.runInfraDetectionAndTier3(cfg, crdStores)
	require.Eventually(t, func() bool {
		return len(h.listStoreObjects()) == 1
	}, testWaitTimeout, 20*time.Millisecond)

	// Disabling/removing infra must immediately drop its snapshot stores.
	h.runInfraDetectionAndTier3(cfg, map[string]cache.Store{})
	assert.Empty(t, h.listStoreObjects())

	// Re-enabling restores Tier-3 snapshot coverage; ShutdownTier3Pipelines clears it.
	h.runInfraDetectionAndTier3(cfg, crdStores)
	require.Eventually(t, func() bool {
		return len(h.listStoreObjects()) == 1
	}, testWaitTimeout, 20*time.Millisecond)

	h.ShutdownTier3Pipelines()
	assert.Empty(t, h.listStoreObjects())

	// A pipeline completing with an already-closed stopCh must not re-insert stale stores.
	closedCh := make(chan struct{})
	close(closedCh)
	scoped := map[string]config.PipelineConfigs{
		config.LocalResourceKey: {
			{Name: testIstioVSName, Events: config.DefaultEvents, Tier: config.Tier3},
		},
	}
	h.runTier3Pipeline(infra.InfraIstio, scoped, closedCh)
	assert.Empty(t, h.listStoreObjects())
}

func TestTier3_SnapshotConcurrentReconcileAndShutdownNoRace(t *testing.T) {
	h, crdStores := newTier3SnapshotTestHandler(t, newTestVirtualService(testReviewsVSName, "default"))
	cfg := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}

	var wg sync.WaitGroup
	// Concurrent snapshot readers racing against primary store swaps and Tier-3 lifecycle updates.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = h.listStoreObjects()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 10; j++ {
			h.setStores(map[string]cache.Store{})
		}
	}()
	// Serialize lifecycle reconcile/shutdown calls to avoid WaitGroup Add/Wait reuse while pipeline goroutines still drain.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 5; j++ {
			h.runInfraDetectionAndTier3(cfg, crdStores)
			h.runInfraDetectionAndTier3(cfg, map[string]cache.Store{})
			h.runInfraDetectionAndTier3(cfg, crdStores)
			h.ShutdownTier3Pipelines()
		}
	}()
	wg.Wait()

	h.ShutdownTier3Pipelines()
	assert.Empty(t, h.listStoreObjects())
}

type warnCaptureLogger struct {
	logger.Handler
	mu       sync.Mutex
	warnings []string
}

func (l *warnCaptureLogger) Warnf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warnings = append(l.warnings, fmt.Sprintf(format, args...))
}

func (l *warnCaptureLogger) snapshotWarnings() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.warnings))
	copy(out, l.warnings)
	return out
}

func newFakeResourceStore(t *testing.T, objs ...*unstructured.Unstructured) cache.Store {
	t.Helper()
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for _, obj := range objs {
		require.NoError(t, store.Add(obj))
	}
	return store
}

func TestTier3_SnapshotSharedKeyAcrossInfrasUsesStoreAndObjectIdentity(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	const sharedKey = "shared-resource"

	// Distinct stores under the same key across two Tier-3 infras must both appear deterministically.
	storeAlpha := newFakeResourceStore(t, newTestVirtualService("alpha-vs", "default"))
	storeBeta := newFakeResourceStore(t, newTestVirtualService("beta-vs", "default"))
	h.setTier3Stores("infra-alpha", map[string]cache.Store{sharedKey: storeAlpha})
	h.setTier3Stores("infra-beta", map[string]cache.Store{sharedKey: storeBeta})

	for i := 0; i < 10; i++ {
		assert.ElementsMatch(t, []string{"alpha-vs", "beta-vs"}, snapshotNames(h.listStoreObjects()))
	}

	// Identical store shared under the same key must only be listed once.
	h.setTier3Stores("infra-beta", map[string]cache.Store{sharedKey: storeAlpha})
	assert.Equal(t, []string{"alpha-vs"}, snapshotNames(h.listStoreObjects()))

	// Distinct stores containing the same Kubernetes object UID must deduplicate by UID.
	uidObj1 := newTestVirtualService("shared-uid-vs", "default")
	uidObj1.SetUID("uid-shared-1")
	uidObj2 := newTestVirtualService("shared-uid-vs", "default")
	uidObj2.SetUID("uid-shared-1")
	h.setTier3Stores("infra-alpha", map[string]cache.Store{sharedKey: newFakeResourceStore(t, uidObj1)})
	h.setTier3Stores("infra-beta", map[string]cache.Store{sharedKey: newFakeResourceStore(t, uidObj2)})
	assert.Equal(t, []string{"shared-uid-vs"}, snapshotNames(h.listStoreObjects()))
}

func TestTier3_RegisterStoresWarnsOnInvalidOrEmptyResultData(t *testing.T) {
	baseLog, err := logger.New("meshsync-tier3-warn-test", logger.Options{})
	require.NoError(t, err)
	captureLog := &warnCaptureLogger{Handler: baseLog}

	h, _ := newTier3TestHandler(t)
	h.Log = captureLog

	stopCh := make(chan struct{})
	h.tier3Mu.Lock()
	h.tier3Managers["custom-infra"] = &tier3Pipeline{stopCh: stopCh}
	h.tier3Mu.Unlock()

	h.registerTier3Stores("custom-infra", &pipeline.Result{Data: "unexpected-string"}, stopCh)
	h.registerTier3Stores("custom-infra", &pipeline.Result{Data: map[string]cache.Store{}}, stopCh)

	warnings := captureLog.snapshotWarnings()
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0], "custom-infra")
	assert.Contains(t, warnings[0], "unexpected result data type")
	assert.Contains(t, warnings[1], "custom-infra")
	assert.Contains(t, warnings[1], "empty store map")
	assert.Empty(t, h.listStoreObjects())
}
