package meshsync

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	meshkitconfig "github.com/meshery/meshkit/config"
	configprovider "github.com/meshery/meshkit/config/provider"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

const (
	podsWhitelist         = `[{"Resource":"pods.v1.","Events":["ADDED","MODIFIED","DELETED"]}]`
	podsAndNamespacesList = `[{"Resource":"pods.v1.","Events":["ADDED","MODIFIED","DELETED"]},{"Resource":"namespaces.v1.","Events":["ADDED","MODIFIED","DELETED"]}]`
	testIssuerPipeline    = "issuers.v1.cert-manager.io"
	testPodsPipeline      = "pods.v1."
	testCiliumInfra       = "cilium"
	k8sKeySpec            = "spec"
	k8sKeyData            = "data"
)

var meshsyncGVR = schema.GroupVersionResource{Group: "meshery.io", Version: "v1alpha1", Resource: "meshsyncs"}

// meshsyncCRObject builds the MeshSync custom resource with the given
// watch-list JSON strings. A non-empty status mimics the operator's status
// writes, which never touch spec.
func meshsyncCRObject(whitelist, blacklist, status string) *unstructured.Unstructured {
	obj := map[string]interface{}{
		k8sKeyAPIVersion: "meshery.io/v1alpha1",
		k8sKeyKind:       "MeshSync",
		k8sKeyMetadata:   map[string]interface{}{k8sKeyName: "meshery-meshsync", k8sKeyNamespace: "meshery"},
		"spec": map[string]interface{}{
			"watch-list": map[string]interface{}{
				k8sKeyData: map[string]interface{}{
					"whitelist": whitelist,
					"blacklist": blacklist,
				},
			},
		},
	}
	if status != "" {
		obj["status"] = map[string]interface{}{"publishing-to": status}
	}
	return &unstructured.Unstructured{Object: obj}
}

func parseCR(t *testing.T, cr *unstructured.Unstructured) *config.MeshsyncConfig {
	t.Helper()
	cfg, err := config.ParseMeshsyncCR(cr)
	if err != nil {
		t.Fatalf("ParseMeshsyncCR: %v", err)
	}
	return cfg
}

func defaultLocalPipelineNames(t *testing.T) []string {
	t.Helper()
	cfg, err := config.GetMeshsyncCRDConfigsLocal()
	if err != nil {
		t.Fatalf("GetMeshsyncCRDConfigsLocal: %v", err)
	}
	var names []string
	for _, pipelines := range cfg.Pipelines {
		for _, p := range pipelines {
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return names
}

// newWatchListTestHandler returns a Handler whose ResourcesKey and watch-list
// are what Run would have seeded from the given startup CR config.
func newWatchListTestHandler(t *testing.T, startup *config.MeshsyncConfig) *Handler {
	t.Helper()
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("failed to create in-mem config: %v", err)
	}
	seed := config.Pipelines
	if startup != nil {
		seed = startup.Pipelines
	}
	if err := cfg.SetObject(config.ResourcesKey, seed); err != nil {
		t.Fatalf("failed to seed resources: %v", err)
	}
	stopCh := channels.NewStopChannel()
	t.Cleanup(func() { close(stopCh) })
	h := &Handler{
		Config: cfg,
		Log:    testLogger(t),
		channelPool: map[string]channels.GenericChannel{
			channels.ReSync: channels.NewReSyncChannel(),
			channels.Stop:   stopCh,
		},
	}
	if startup != nil {
		h.BlackList = startup.BlackList
	}
	h.SetWatchList(startup)
	return h
}

func allPipelineNames(t *testing.T, h *Handler) []string {
	t.Helper()
	existing := make(map[string]config.PipelineConfigs)
	if err := h.Config.GetObject(config.ResourcesKey, &existing); err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	names := make([]string, 0)
	for _, pipelines := range existing {
		for _, p := range pipelines {
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return names
}

// assertWatched checks that every pipeline in watched is configured and none in
// unwatched is.
func assertWatched(t *testing.T, h *Handler, when string, watched, unwatched []string) {
	t.Helper()
	names := allPipelineNames(t, h)
	for _, name := range watched {
		if !slices.Contains(names, name) {
			t.Errorf("%s: %s is not watched; pipelines = %v", when, name, names)
		}
	}
	for _, name := range unwatched {
		if slices.Contains(names, name) {
			t.Errorf("%s: %s is watched but should not be", when, name)
		}
	}
}

// crResyncSignaled runs handleMeshsyncCREvent and reports whether it requested
// an informer resync, plus the error it returned.
func crResyncSignaled(t *testing.T, h *Handler, event watch.Event) (bool, error) {
	t.Helper()
	err := h.handleMeshsyncCREvent(event)
	resyncCh := h.channelPool[channels.ReSync].(channels.ReSyncChannel)
	select {
	case <-resyncCh:
		return true, err
	default:
		return false, err
	}
}

// TestHandleMeshsyncCREvent checks that only a real watch-list change rewrites
// the discovery config and resyncs; replays, status writes, invalid
// watch-lists and a deleted CR all leave the running config alone.
func TestHandleMeshsyncCREvent(t *testing.T) {
	pods := meshsyncCRObject(podsWhitelist, "", "")
	podsNames := []string{testPodsPipeline}

	tests := []struct {
		name       string
		startup    *unstructured.Unstructured
		event      watch.Event
		wantResync bool
		wantNames  []string
	}{
		{
			name:       "added replay of the same watch-list",
			startup:    pods,
			event:      watch.Event{Type: watch.Added, Object: meshsyncCRObject(podsWhitelist, "", "")},
			wantResync: false,
			wantNames:  podsNames,
		},
		{
			name:       "status-only update",
			startup:    pods,
			event:      watch.Event{Type: watch.Modified, Object: meshsyncCRObject(podsWhitelist, "", "meshery-broker")},
			wantResync: false,
			wantNames:  podsNames,
		},
		{
			name:       "whitelist change",
			startup:    pods,
			event:      watch.Event{Type: watch.Modified, Object: meshsyncCRObject(podsAndNamespacesList, "", "")},
			wantResync: true,
			wantNames:  []string{"namespaces.v1.", testPodsPipeline},
		},
		{
			name:       "malformed watch-list keeps the running config",
			startup:    pods,
			event:      watch.Event{Type: watch.Modified, Object: meshsyncCRObject(`[{"Resource":`, "", "")},
			wantResync: false,
			wantNames:  podsNames,
		},
		{
			name:       "whitelist and blacklist both set keeps the running config",
			startup:    pods,
			event:      watch.Event{Type: watch.Modified, Object: meshsyncCRObject(podsAndNamespacesList, `["secrets.v1."]`, "")},
			wantResync: false,
			wantNames:  podsNames,
		},
		{
			name:       "deleted cr keeps the running config",
			startup:    pods,
			event:      watch.Event{Type: watch.Deleted, Object: meshsyncCRObject(podsAndNamespacesList, "", "")},
			wantResync: false,
			wantNames:  podsNames,
		},
		{
			name:       "first valid watch-list applies when none was read at startup",
			startup:    nil,
			event:      watch.Event{Type: watch.Added, Object: meshsyncCRObject(podsWhitelist, "", "")},
			wantResync: true,
			wantNames:  podsNames,
		},
		{
			name:    "added replay of minimal CR without watch-list keeps default config without resync",
			startup: &unstructured.Unstructured{Object: map[string]interface{}{k8sKeySpec: map[string]interface{}{}}},
			event: watch.Event{
				Type:   watch.Added,
				Object: &unstructured.Unstructured{Object: map[string]interface{}{k8sKeySpec: map[string]interface{}{}}},
			},
			wantResync: false,
			wantNames:  defaultLocalPipelineNames(t),
		},
		{
			name:       "minimal CR without watch-list upgrades cleanly when watch-list is later added",
			startup:    &unstructured.Unstructured{Object: map[string]interface{}{k8sKeySpec: map[string]interface{}{}}},
			event:      watch.Event{Type: watch.Modified, Object: meshsyncCRObject(podsWhitelist, "", "")},
			wantResync: true,
			wantNames:  podsNames,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var startup *config.MeshsyncConfig
			if tc.startup != nil {
				startup = parseCR(t, tc.startup)
			}
			h := newWatchListTestHandler(t, startup)

			resynced, err := crResyncSignaled(t, h, tc.event)
			if err != nil {
				t.Fatalf("handleMeshsyncCREvent() error = %v", err)
			}
			if resynced != tc.wantResync {
				t.Errorf("resync signaled = %v, want %v", resynced, tc.wantResync)
			}
			if got := allPipelineNames(t, h); !slices.Equal(got, tc.wantNames) {
				t.Errorf("pipelines = %v, want %v", got, tc.wantNames)
			}
		})
	}
}

// TestHandleMeshsyncCREventWatchError checks that a watch ERROR event, such as
// 410 Gone, ends the iteration so the watch is re-established.
func TestHandleMeshsyncCREventWatchError(t *testing.T) {
	h := newWatchListTestHandler(t, nil)
	gone := apierrors.NewResourceExpired("too old resource version")
	status := gone.Status()

	err := h.handleMeshsyncCREvent(watch.Event{Type: watch.Error, Object: &status})
	if err == nil {
		t.Fatal("handleMeshsyncCREvent() error = nil, want an error")
	}
	if got := meshkiterrors.GetCode(err); got != ErrWatchMeshsyncCRCode {
		t.Errorf("error code = %q, want %q", got, ErrWatchMeshsyncCRCode)
	}
}

// TestApplyWatchListKeepsRuntimeCRDs checks that a reload keeps the CRDs the
// CRD watch registered at runtime, drops the ones the new blacklist names, and
// registers ones the new blacklist no longer names.
func TestApplyWatchListKeepsRuntimeCRDs(t *testing.T) {
	startup := parseCR(t, meshsyncCRObject("", fmt.Sprintf(`[%q]`, testIssuerPipeline), ""))
	h := newWatchListTestHandler(t, startup)

	issuerGVR := &schema.GroupVersionResource{Group: testCRDGroup, Version: testCRDVersion, Resource: "issuers"}
	for _, gvr := range []*schema.GroupVersionResource{testCRDGVR(), issuerGVR} {
		if _, err := h.updatePipelineConfig(watch.Added, gvr); err != nil {
			t.Fatalf("updatePipelineConfig: %v", err)
		}
	}
	assertWatched(t, h, "before reload", []string{testCRDPipeline}, []string{testIssuerPipeline})

	// Blacklist certificates instead of issuers.
	changed, err := h.applyWatchList(parseCR(t, meshsyncCRObject("", fmt.Sprintf(`[%q]`, testCRDPipeline), "")))
	if err != nil || !changed {
		t.Fatalf("applyWatchList() = %v, %v; want true, nil", changed, err)
	}
	assertWatched(t, h, "after reload", []string{testIssuerPipeline, testPodsPipeline}, []string{testCRDPipeline})
	if !slices.Equal(h.BlackList, []string{testCRDPipeline}) {
		t.Errorf("BlackList = %v, want [%s]", h.BlackList, testCRDPipeline)
	}
}

// TestConcurrentCRDEventsAndWatchListReloads runs CRD registrations and
// watch-list reloads at the same time. Every CRD must survive: without
// configMu a reload's write could overwrite a registration made between its
// read and its write. Run with -race.
func TestConcurrentCRDEventsAndWatchListReloads(t *testing.T) {
	const crds = 50
	h := newWatchListTestHandler(t, parseCR(t, meshsyncCRObject(podsWhitelist, "", "")))
	lists := []*config.MeshsyncConfig{
		parseCR(t, meshsyncCRObject(podsAndNamespacesList, "", "")),
		parseCR(t, meshsyncCRObject(podsWhitelist, "", "")),
	}

	var wg sync.WaitGroup
	for i := range crds {
		wg.Go(func() {
			gvr := &schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: fmt.Sprintf("widgets%d", i)}
			if _, err := h.updatePipelineConfig(watch.Added, gvr); err != nil {
				t.Errorf("updatePipelineConfig: %v", err)
			}
		})
	}
	wg.Go(func() {
		for i := range crds {
			if _, err := h.applyWatchList(lists[i%2]); err != nil {
				t.Errorf("applyWatchList: %v", err)
			}
		}
	})
	wg.Wait()

	names := allPipelineNames(t, h)
	for i := range crds {
		if want := fmt.Sprintf("widgets%d.v1.example.com", i); !slices.Contains(names, want) {
			t.Errorf("CRD pipeline %s was lost", want)
		}
	}
}

// TestWatchMeshsyncCR drives the watch loop end to end through a fake dynamic
// client: it watches only the MeshSync CR, resyncs on a watch-list change and
// stops on the stop signal.
func TestWatchMeshsyncCR(t *testing.T) {
	cr := meshsyncCRObject(podsWhitelist, "", "")
	h := newWatchListTestHandler(t, parseCR(t, cr))
	// Replace the fixture's Stop channel (closed at cleanup) with one this test
	// closes itself to end the watch loop.
	stopCh := channels.NewStopChannel()
	h.channelPool[channels.Stop] = stopCh

	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{meshsyncGVR: "MeshSyncList"},
	)
	fakeWatch := watch.NewFake()
	watched := make(chan k8stesting.WatchActionImpl, 1)
	client.PrependWatchReactor("meshsyncs", func(action k8stesting.Action) (bool, watch.Interface, error) {
		watched <- action.(k8stesting.WatchActionImpl)
		return true, fakeWatch, nil
	})
	h.kubeClient = &mesherykube.Client{DynamicKubeClient: client}

	done := make(chan struct{})
	go func() {
		h.WatchMeshsyncCR()
		close(done)
	}()

	action := <-watched
	if ns := action.GetNamespace(); ns != "meshery" {
		t.Errorf("watch namespace = %q, want meshery", ns)
	}
	if sel := action.GetWatchRestrictions().Fields.String(); sel != "metadata.name=meshery-meshsync" {
		t.Errorf("watch field selector = %q, want metadata.name=meshery-meshsync", sel)
	}

	// The replay on connect changes nothing; the edit after it must resync.
	fakeWatch.Add(cr)
	fakeWatch.Modify(meshsyncCRObject(podsAndNamespacesList, "", ""))

	resyncCh := h.channelPool[channels.ReSync].(channels.ReSyncChannel)
	select {
	case <-resyncCh:
	case <-time.After(2 * time.Second):
		t.Fatal("no resync after a watch-list change")
	}
	if got := allPipelineNames(t, h); !slices.Equal(got, []string{"namespaces.v1.", testPodsPipeline}) {
		t.Errorf("pipelines = %v, want [namespaces.v1. pods.v1.]", got)
	}

	close(stopCh)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchMeshsyncCR did not stop")
	}
}

// TestStartDiscoveryClearsStoresWhenNothingIsWatched checks that a discovery
// run with no informers (a reload that selects no kinds) replaces the previous
// store snapshot instead of keeping stores for kinds no longer watched.
func TestStartDiscoveryClearsStoresWhenNothingIsWatched(t *testing.T) {
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{})
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), nil)
	h.informer = GetDynamicInformer(h.Config, client, func(*metav1.ListOptions) {})
	h.setStores(map[string]cache.Store{testPodsPipeline: cache.NewStore(cache.MetaNamespaceKeyFunc)})

	pipelineCh := make(chan struct{})
	defer close(pipelineCh)
	h.startDiscovery(pipelineCh)

	h.storesMu.RLock()
	defer h.storesMu.RUnlock()
	if len(h.stores) != 0 {
		t.Errorf("stores = %v, want none after a discovery run with no informers", h.stores)
	}
}

func assertGlobalPipelineEvents(t *testing.T, got config.PipelineConfigs, want map[string][]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("global pipelines = %+v, want %d entries", got, len(want))
	}
	for _, p := range got {
		wantEvents, ok := want[p.Name]
		if !ok {
			t.Fatalf("unexpected pipeline %q in %+v", p.Name, got)
		}
		if !slices.Equal(p.Events, wantEvents) {
			t.Errorf("pipeline %s Events = %v, want %v", p.Name, p.Events, wantEvents)
		}
	}
}

// TestUpdatePipelineConfigPreservesWhitelistEvents checks that when a
// whitelisted CRD is deleted and recreated at runtime, WatchCRDs restores its
// explicit whitelist Events rather than falling back to DefaultEvents, while
// omitted-Events and unlisted CRDs still use DefaultEvents.
func TestUpdatePipelineConfigPreservesWhitelistEvents(t *testing.T) {
	issuerGVR := &schema.GroupVersionResource{Group: testCRDGroup, Version: testCRDVersion, Resource: "issuers"}
	widgetGVR := &schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}

	h := newWatchListTestHandler(t, parseCR(t, meshsyncCRObject(
		fmt.Sprintf(`[{"Resource":" %s ","Events":["MODIFIED"]},{"Resource":%q}]`, testCRDPipeline, testIssuerPipeline),
		"",
		"",
	)))

	for _, gvr := range []*schema.GroupVersionResource{testCRDGVR(), issuerGVR} {
		if changed, err := h.updatePipelineConfig(watch.Deleted, gvr); err != nil || !changed {
			t.Fatalf("Deleted %s: changed=%v err=%v, want true, nil", gvr.Resource, changed, err)
		}
	}

	for _, gvr := range []*schema.GroupVersionResource{testCRDGVR(), issuerGVR, widgetGVR} {
		if _, err := h.updatePipelineConfig(watch.Added, gvr); err != nil {
			t.Fatalf("Added %s: %v", gvr.Resource, err)
		}
	}

	assertGlobalPipelineEvents(t, globalPipelines(t, h), map[string][]string{
		testCRDPipeline:          {string(broker.Update)},
		testIssuerPipeline:       config.DefaultEvents,
		"widgets.v1.example.com": config.DefaultEvents,
	})
}

func TestWatchCRDsAndApplyWatchList_RespectTier3GatingAndTrimmedBlacklist(t *testing.T) {
	const (
		vsPipeline     = "virtualservices.v1beta1.networking.istio.io"
		customGroup    = "example.test"
		customPlural   = "customitems"
		customPipeline = customPlural + ".v1." + customGroup
	)
	vsGVR := &schema.GroupVersionResource{Group: testIstioGroup, Version: "v1beta1", Resource: testIstioVSPlural}
	customGVR := &schema.GroupVersionResource{Group: customGroup, Version: "v1", Resource: customPlural}

	h := newWatchListTestHandler(t, &config.MeshsyncConfig{
		BlackList: []string{"  " + customPipeline + "  "},
		Discovery: &config.DiscoveryConfig{
			Mode:          config.DiscoveryModeTiered,
			DisabledInfra: []string{"istio"},
		},
		Pipelines: map[string]config.PipelineConfigs{
			config.LocalResourceKey: {{Name: testPodsPipeline, Events: config.DefaultEvents}},
		},
	})

	// Both a Tier-3-managed CRD and a whitespace-padded blacklisted CRD must
	// be remembered in knownCRDs without being promoted to Tier-1 global.
	for _, gvr := range []*schema.GroupVersionResource{vsGVR, customGVR} {
		changed, err := h.updatePipelineConfig(watch.Added, gvr)
		if err != nil {
			t.Fatalf("updatePipelineConfig(Added, %s) error = %v", gvr.Resource, err)
		}
		if changed {
			t.Fatalf("expected %s to be skipped from Tier-1 global pipelines", gvr.Resource)
		}
	}
	if got := globalPipelines(t, h); len(got) != 0 {
		t.Fatalf("global pipelines = %+v, want empty", got)
	}

	// Reloading to whitelist-blacklist mode with an untrimmed blacklist cleared
	// must promote the remembered CRDs back into Tier-1 global.
	reloaded := &config.MeshsyncConfig{
		Discovery: &config.DiscoveryConfig{Mode: config.DiscoveryModeWhitelistBlacklist},
		Pipelines: map[string]config.PipelineConfigs{
			config.LocalResourceKey: {{Name: testPodsPipeline, Events: config.DefaultEvents}},
		},
	}
	changed, err := h.applyWatchList(reloaded)
	if err != nil || !changed {
		t.Fatalf("applyWatchList(whitelist-blacklist): changed=%v err=%v, want true, nil", changed, err)
	}
	assertGlobalPipelineEvents(t, globalPipelines(t, h), map[string][]string{
		vsPipeline:     config.DefaultEvents,
		customPipeline: config.DefaultEvents,
	})

	// Reloading back to tiered mode with padded blacklist must keep both out of global.
	tieredAgain := &config.MeshsyncConfig{
		BlackList: []string{" " + customPipeline + " "},
		Discovery: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered},
		Pipelines: map[string]config.PipelineConfigs{
			config.LocalResourceKey: {{Name: testPodsPipeline, Events: config.DefaultEvents}},
		},
	}
	changed, err = h.applyWatchList(tieredAgain)
	if err != nil || !changed {
		t.Fatalf("applyWatchList(tiered): changed=%v err=%v, want true, nil", changed, err)
	}
	if got := globalPipelines(t, h); len(got) != 0 {
		t.Fatalf("global pipelines after tiered reload = %+v, want empty", got)
	}
}

func meshsyncCRObjectWithTierConfig(whitelist, blacklist, tierConfig string) *unstructured.Unstructured {
	cr := meshsyncCRObject(whitelist, blacklist, "")
	spec := cr.Object[k8sKeySpec].(map[string]interface{})
	wl := spec["watch-list"].(map[string]interface{})
	data := wl[k8sKeyData].(map[string]interface{})
	data[config.TierConfigKey] = tierConfig
	return cr
}

func pipelineDepth(t *testing.T, h *Handler, name string) config.DiscoveryDepth {
	t.Helper()
	existing := make(map[string]config.PipelineConfigs)
	if err := h.Config.GetObject(config.ResourcesKey, &existing); err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	for _, pipelines := range existing {
		for _, p := range pipelines {
			if p.Name == name {
				return p.Depth
			}
		}
	}
	t.Fatalf("pipeline %q not found in %+v", name, existing)
	return ""
}

func assertDepthCREvent(
	t *testing.T,
	h *Handler,
	wl, tierConfig string,
	wantResync bool,
	pipelineName string,
	wantDepth config.DiscoveryDepth,
) {
	t.Helper()
	cr := meshsyncCRObjectWithTierConfig(wl, "", tierConfig)
	signaled, err := crResyncSignaled(t, h, watch.Event{Type: watch.Modified, Object: cr})
	if err != nil {
		t.Fatalf("handleMeshsyncCREvent(%s): %v", tierConfig, err)
	}
	if signaled != wantResync {
		t.Fatalf("tierConfig %s: signaled=%v, want %v", tierConfig, signaled, wantResync)
	}
	if got := pipelineDepth(t, h, pipelineName); got != wantDepth {
		t.Fatalf("tierConfig %s: pipeline %s depth = %q, want %q", tierConfig, pipelineName, got, wantDepth)
	}
}

// TestHandleMeshsyncCREvent_DepthOnlyChangeReloadsInPlace verifies that
// changing only DiscoveryConfig.Depth triggers an in-process informer resync
// without a pod restart, equivalent full/omitted depths do not resync, and an
// invalid depth fails safe while keeping the active shallow configuration.
func TestHandleMeshsyncCREvent_DepthOnlyChangeReloadsInPlace(t *testing.T) {
	const (
		cmPipeline = "configmaps.v1."
		wl         = `[{"Resource":"pods.v1.","Events":["ADDED","MODIFIED","DELETED"]},{"Resource":"configmaps.v1.","Events":["ADDED","MODIFIED","DELETED"]},{"Resource":"secrets.v1.","Events":["ADDED","MODIFIED","DELETED"]}]`
	)

	startupCR := meshsyncCRObjectWithTierConfig(wl, "", `{"mode":"whitelist-blacklist"}`)
	h := newWatchListTestHandler(t, parseCR(t, startupCR))
	if got := pipelineDepth(t, h, cmPipeline); got != "" {
		t.Fatalf("startup configmaps depth = %q, want empty (full)", got)
	}

	assertDepthCREvent(t, h, wl, `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow"}}`, true, cmPipeline, config.DiscoveryDepthShallow)
	if got := pipelineDepth(t, h, testPodsPipeline); got != "" {
		t.Fatalf("pods depth after shallow reload = %q, want empty (full)", got)
	}

	assertDepthCREvent(t, h, wl, `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow","secrets.v1.":"full"}}`, false, cmPipeline, config.DiscoveryDepthShallow)
	assertDepthCREvent(t, h, wl, `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"bogus"}}`, false, cmPipeline, config.DiscoveryDepthShallow)
	assertDepthCREvent(t, h, wl, `{"mode":"whitelist-blacklist","depth":{"pods.v1.":"shallow"}}`, false, cmPipeline, config.DiscoveryDepthShallow)
	for _, rejected := range []string{
		`{"mode":"whitelist-blacklist","depth":null}`,
		`{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"deep"},"Depth":null}`,
		`{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow"},"depth":{}}`,
		`{"mode":"whitelist-blacklist,"depth":{"configmaps.v1.":"shallow"}}`, // missing quote
	} {
		assertDepthCREvent(t, h, wl, rejected, false, cmPipeline, config.DiscoveryDepthShallow)
	}
	assertDepthCREvent(t, h, wl, `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"full"}}`, true, cmPipeline, "")
}

func TestApplyWatchListUpdatesDiscoveryKey(t *testing.T) {
	initialDiscovery := config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{testCiliumInfra},
	}
	startup := &config.MeshsyncConfig{
		Discovery: &initialDiscovery,
		Pipelines: map[string]config.PipelineConfigs{
			config.LocalResourceKey: {{Name: testPodsPipeline, Events: config.DefaultEvents}},
		},
	}
	h := newWatchListTestHandler(t, startup)
	if err := h.Config.SetObject(config.DiscoveryKey, initialDiscovery); err != nil {
		t.Fatalf("seed DiscoveryKey: %v", err)
	}

	updatedDiscovery := config.DiscoveryConfig{
		Mode:          config.DiscoveryModeTiered,
		DisabledInfra: []string{"linkerd"},
	}
	changed, err := h.applyWatchList(&config.MeshsyncConfig{
		Discovery: &updatedDiscovery,
		Pipelines: startup.Pipelines,
	})
	if err != nil || !changed {
		t.Fatalf("applyWatchList(updated discovery): changed=%v err=%v, want true, nil", changed, err)
	}
	var stored config.DiscoveryConfig
	if err := h.Config.GetObject(config.DiscoveryKey, &stored); err != nil {
		t.Fatalf("GetObject(DiscoveryKey): %v", err)
	}
	if stored.Mode != config.DiscoveryModeTiered || len(stored.EnabledInfra) != 0 || !slices.Equal(stored.DisabledInfra, []string{"linkerd"}) {
		t.Fatalf("DiscoveryKey after update = %+v, want %+v", stored, updatedDiscovery)
	}
}

func TestApplyWatchListClearsDiscoveryKeyWhenRemoved(t *testing.T) {
	initialDiscovery := config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{testCiliumInfra},
	}
	startup := &config.MeshsyncConfig{
		Discovery: &initialDiscovery,
		Pipelines: map[string]config.PipelineConfigs{
			config.LocalResourceKey: {{Name: testPodsPipeline, Events: config.DefaultEvents}},
		},
	}
	h := newWatchListTestHandler(t, startup)
	if err := h.Config.SetObject(config.DiscoveryKey, initialDiscovery); err != nil {
		t.Fatalf("seed DiscoveryKey: %v", err)
	}

	changed, err := h.applyWatchList(&config.MeshsyncConfig{
		Discovery: nil,
		Pipelines: startup.Pipelines,
	})
	if err != nil || !changed {
		t.Fatalf("applyWatchList(nil discovery): changed=%v err=%v, want true, nil", changed, err)
	}
	if got := h.loadDiscoveryConfig(); got != nil {
		t.Fatalf("loadDiscoveryConfig() after clearing Discovery = %+v, want nil", got)
	}
}

type failResourcesSetConfig struct {
	meshkitconfig.Handler
	failKey string
	err     error
}

func (f *failResourcesSetConfig) SetObject(key string, value interface{}) error {
	if key == f.failKey {
		return f.err
	}
	return f.Handler.SetObject(key, value)
}

func TestApplyWatchListPreservesStoredDiscoveryOnResourcesError(t *testing.T) {
	storedDiscovery := config.DiscoveryConfig{
		Mode:         config.DiscoveryModeTiered,
		EnabledInfra: []string{testCiliumInfra},
	}
	h := newWatchListTestHandler(t, nil)
	if err := h.Config.SetObject(config.DiscoveryKey, storedDiscovery); err != nil {
		t.Fatalf("seed DiscoveryKey: %v", err)
	}
	h.watchList = nil
	h.Config = &failResourcesSetConfig{
		Handler: h.Config,
		failKey: config.ResourcesKey,
		err:     fmt.Errorf("resources write failed"),
	}

	changed, err := h.applyWatchList(&config.MeshsyncConfig{
		Discovery: nil,
		Pipelines: map[string]config.PipelineConfigs{
			config.LocalResourceKey: {{Name: testPodsPipeline, Events: config.DefaultEvents}},
		},
	})
	if err == nil || changed {
		t.Fatalf("applyWatchList with ResourcesKey failure: changed=%v err=%v, want false, non-nil", changed, err)
	}
	got := h.loadDiscoveryConfig()
	if got == nil || got.Mode != config.DiscoveryModeTiered || !slices.Equal(got.EnabledInfra, []string{testCiliumInfra}) {
		t.Fatalf("loadDiscoveryConfig() after rollback = %+v, want %+v", got, storedDiscovery)
	}
}

// A CRD is registered under the first version it lists. disabledInfra has to
// hold for that name too, not only for the version named in the signature.
func TestTier3Gating_CRDWithAnotherFirstVersion(t *testing.T) {
	const istioV1 = "virtualservices.v1.networking.istio.io"
	vs := &schema.GroupVersionResource{Group: testIstioGroup, Version: "v1", Resource: testIstioVSPlural}
	profiles := &schema.GroupVersionResource{Group: "linkerd.io", Version: "v1alpha1", Resource: "serviceprofiles"}
	otherGroup := &schema.GroupVersionResource{Group: "example.test", Version: "v1", Resource: testIstioVSPlural}
	sidecars := &schema.GroupVersionResource{Group: testIstioGroup, Version: "v1", Resource: "sidecars"}
	istioOff := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered, DisabledInfra: []string{infra.InfraIstio}}

	tests := []struct {
		name       string
		disc       *config.DiscoveryConfig
		gvr        *schema.GroupVersionResource
		registered bool
	}{
		{name: "istio disabled", disc: istioOff, gvr: vs},
		{name: "linkerd disabled", disc: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered, DisabledInfra: []string{infra.InfraLinkerd}}, gvr: profiles},
		{name: "istio not in enabledInfra", disc: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered, EnabledInfra: []string{infra.InfraLinkerd}}, gvr: vs},
		{name: "istio enabled", disc: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, gvr: vs, registered: true},
		{name: "another infra disabled", disc: istioOff, gvr: profiles, registered: true},
		{name: "same plural in another group", disc: istioOff, gvr: otherGroup, registered: true},
		{name: "resource outside the signature", disc: istioOff, gvr: sidecars, registered: true},
		{name: "not tiered", disc: &config.DiscoveryConfig{Mode: config.DiscoveryModeWhitelistBlacklist, DisabledInfra: []string{infra.InfraIstio}}, gvr: vs, registered: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newWatchListTestHandler(t, &config.MeshsyncConfig{Discovery: tt.disc, Pipelines: map[string]config.PipelineConfigs{}})
			changed, err := h.updatePipelineConfig(watch.Added, tt.gvr)
			if err != nil {
				t.Fatalf("updatePipelineConfig() error = %v", err)
			}
			if changed != tt.registered {
				t.Fatalf("registered in Tier-1 = %v, want %v", changed, tt.registered)
			}
		})
	}

	// The same holds when the watch-list is reloaded while MeshSync runs.
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{
		Discovery: &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered},
		Pipelines: map[string]config.PipelineConfigs{},
	})
	if _, err := h.updatePipelineConfig(watch.Added, vs); err != nil {
		t.Fatalf("updatePipelineConfig() error = %v", err)
	}
	if !globalPipelines(t, h).Contains(istioV1) {
		t.Fatalf("%s is not registered while istio is enabled", istioV1)
	}
	if _, err := h.applyWatchList(&config.MeshsyncConfig{Discovery: istioOff}); err != nil {
		t.Fatalf("applyWatchList() error = %v", err)
	}
	if globalPipelines(t, h).Contains(istioV1) {
		t.Fatalf("%s is still registered after istio was disabled", istioV1)
	}
}

func TestReloadWatchList_MalformedTierConfigPreservesActiveDiscovery(t *testing.T) {
	makeTierCR := func(tierConfig string) *unstructured.Unstructured {
		cr := meshsyncCRObject(fmt.Sprintf(`[{"Resource":" %s "}]`, testPodsPipeline), "", "")
		specMap := cr.Object["spec"].(map[string]interface{})
		wlMap := specMap["watch-list"].(map[string]interface{})
		dataMap := wlMap["data"].(map[string]interface{})
		dataMap[config.TierConfigKey] = tierConfig
		return cr
	}

	startup := parseCR(t, makeTierCR(`{"mode":"tiered","enabledInfra":["istio"]}`))
	h := newWatchListTestHandler(t, startup)
	if err := h.Config.SetObject(config.DiscoveryKey, *startup.Discovery); err != nil {
		t.Fatalf("seed DiscoveryKey: %v", err)
	}

	for _, bad := range []string{`{"mode":`, `{"mode":"tierd"}`, `{"enabledInfra":["istio","istio"]}`, `{"mode":"tiered"} trailing`} {
		if changed := h.reloadWatchList(makeTierCR(bad)); changed {
			t.Fatalf("reloadWatchList(%q) = true, want false", bad)
		}
		got := h.loadDiscoveryConfig()
		if got == nil || got.Mode != config.DiscoveryModeTiered || !slices.Equal(got.EnabledInfra, []string{"istio"}) {
			t.Fatalf("after %q: loadDiscoveryConfig() = %+v, want active tiered config", bad, got)
		}
	}

	// Legitimately blanking tier-config still clears DiscoveryKey and triggers resync.
	if changed := h.reloadWatchList(makeTierCR("   ")); !changed {
		t.Fatal("reloadWatchList(blank tier-config) = false, want true")
	}
	if got := h.loadDiscoveryConfig(); got != nil {
		t.Fatalf("loadDiscoveryConfig() after blanking tier-config = %+v, want nil", got)
	}
}

func TestReloadWatchList_WarnsAboutUnknownEventOnce(t *testing.T) {
	var out bytes.Buffer
	log, err := logger.New("meshsync-test", logger.Options{Format: logger.SyslogLogFormat, LogLevel: logInfoLevel, Output: &out})
	if err != nil {
		t.Fatalf("failed to create logger: %v", err)
	}
	h := newWatchListTestHandler(t, nil)
	h.Log = log
	cr := meshsyncCRObject(fmt.Sprintf(`[{"Resource":"%s","Events":["ADD"]}]`, testPodsPipeline), "", "")

	h.reloadWatchList(cr)
	h.reloadWatchList(cr)

	if got := strings.Count(out.String(), "unknown event"); got != 1 {
		t.Fatalf("unknown event warnings = %d, want 1:\n%s", got, out.String())
	}
}

func newTieredWatchTestHandler(t *testing.T, disc *config.DiscoveryConfig, global config.PipelineConfigs) *Handler {
	t.Helper()
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{
		Discovery: disc,
		Pipelines: map[string]config.PipelineConfigs{
			config.GlobalResourceKey: global,
			config.LocalResourceKey:  {{Name: testPodsPipeline, Events: config.DefaultEvents}},
		},
	})
	h.tier3Managers = make(map[string]*tier3Pipeline)
	h.tier3Delegated = make(map[string]infra.DetectedInfra)
	return h
}

func assertCRDResync(t *testing.T, h *Handler, event watch.Event, want bool, desc string) {
	t.Helper()
	if got := resyncSignaled(t, h, event); got != want {
		t.Fatalf("%s: resync signaled = %v, want %v", desc, got, want)
	}
}

func TestHandleCRDEvent_Tier3AddDeleteLifecycle(t *testing.T) {
	const (
		spGroup   = "linkerd.io"
		spPlural  = "serviceprofiles"
		spVersion = "v1alpha2"
	)
	h := newTieredWatchTestHandler(t, &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, nil)

	assertCRDResync(t, h, crdEvent(watch.Added, spGroup, spPlural, spVersion), true, "first Added for enabled Tier-3 CRD")
	if got := globalPipelines(t, h); len(got) != 0 {
		t.Fatalf("global pipelines = %+v, want empty", got)
	}
	assertCRDResync(t, h, crdEvent(watch.Added, spGroup, spPlural, spVersion), false, "re-listed Added on reconnect")
	assertCRDResync(t, h, crdEvent(watch.Modified, spGroup, spPlural, spVersion), false, "Modified for Tier-3 CRD")
	assertCRDResync(t, h, crdEvent(watch.Deleted, spGroup, spPlural, spVersion), true, "Deleted for known enabled Tier-3 CRD")
	assertCRDResync(t, h, crdEvent(watch.Added, spGroup, spPlural, spVersion), true, "reinstalled Added after delete")
}

func TestHandleCRDEvent_Tier3ActiveAndSiblingCRDs(t *testing.T) {
	h := newTieredWatchTestHandler(t, &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, nil)
	h.tier3Managers[infra.InfraIstio] = &tier3Pipeline{
		entries: config.PipelineConfigs{{Name: testIstioVSName}},
	}

	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioVSPlural, testIstioVSVersion), false, "startup Added for already-active Tier-3 CRD")
	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioGWPlural, testIstioVSVersion), true, "Added for uncovered sibling Tier-3 CRD")
	if got := globalPipelines(t, h); len(got) != 0 {
		t.Fatalf("global pipelines = %+v, want empty", got)
	}
	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioGWPlural, testIstioVSVersion), false, "re-listed Added for sibling CRD")
	assertCRDResync(t, h, crdEvent(watch.Deleted, testIstioGroup, testIstioVSPlural, testIstioVSVersion), true, "Deleted for active Tier-3 CRD")
}

func TestHandleCRDEvent_Tier3EdgeCases(t *testing.T) {
	// Unknown inactive Tier-3 CRD delete is a no-op.
	h := newTieredWatchTestHandler(t, &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, nil)
	assertCRDResync(t, h, crdEvent(watch.Deleted, "linkerd.io", "serviceprofiles", "v1alpha2"), false, "Deleted for unknown inactive Tier-3 CRD")

	// Disabled Tier-3 infra must not resync on add or delete.
	disabled := newTieredWatchTestHandler(t, &config.DiscoveryConfig{
		Mode:          config.DiscoveryModeTiered,
		DisabledInfra: []string{infra.InfraIstio},
	}, nil)
	assertCRDResync(t, disabled, crdEvent(watch.Added, testIstioGroup, testIstioVSPlural, testIstioVSVersion), false, "Added for disabled Tier-3 infra")
	assertCRDResync(t, disabled, crdEvent(watch.Deleted, testIstioGroup, testIstioVSPlural, testIstioVSVersion), false, "Deleted for disabled Tier-3 infra")

	// Blacklisted Tier-3 CRD must not resync on add or inactive delete.
	blacklisted := newTieredWatchTestHandler(t, &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, nil)
	blacklisted.BlackList = []string{" " + testIstioVSName + " "}
	assertCRDResync(t, blacklisted, crdEvent(watch.Added, testIstioGroup, testIstioVSPlural, testIstioVSVersion), false, "Added for blacklisted Tier-3 CRD")
	assertCRDResync(t, blacklisted, crdEvent(watch.Deleted, testIstioGroup, testIstioVSPlural, testIstioVSVersion), false, "Deleted for inactive blacklisted Tier-3 CRD")

	// Tier-3 CRD already watched in Tier-1 global does not trigger redundant resync.
	inTier1 := newTieredWatchTestHandler(t, &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, config.PipelineConfigs{
		{Name: "prometheuses.v1.monitoring.coreos.com", Events: config.DefaultEvents},
	})
	assertCRDResync(t, inTier1, crdEvent(watch.Added, testPromGroup, testPromPlural, testPromVersion), false, "Added for Tier-3 CRD already in Tier-1 global")
}

func TestHandleCRDEvent_Tier3DelegatedInfra(t *testing.T) {
	h := newTieredWatchTestHandler(t, &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}, nil)
	h.tier3Signatures = []infra.InfraSignature{{
		Name:              infra.InfraIstio,
		IndicatorCRDs:     []string{testIstioVSName, testIstioGWName},
		DelegateToAdapter: true,
	}}
	h.tier3Delegated[infra.InfraIstio] = infra.DetectedInfra{
		Name:              infra.InfraIstio,
		MatchedCRDs:       []string{testIstioVSName},
		DelegateToAdapter: true,
	}

	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioVSPlural, testIstioVSVersion), false, "Added for already-delegated CRD")
	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioGWPlural, testIstioVSVersion), true, "Added for new delegated indicator CRD")
	assertCRDResync(t, h, crdEvent(watch.Deleted, testIstioGroup, testIstioVSPlural, testIstioVSVersion), true, "Deleted for active delegated indicator CRD")
}

func TestTier3AddsDuringInitialDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		inSnapshot    bool
		delegated     bool
		skipDetection bool
		stopPass      bool
	}{
		{name: "startup replay", inSnapshot: true},
		{name: "delegated replay", inSnapshot: true, delegated: true},
		{name: "installed after the initial list"},
		{name: "initial discovery ended before detection", skipDetection: true},
		{name: "stopped initial discovery", skipDetection: true, stopPass: true},
		{name: "detection sees stopped pass", inSnapshot: true, stopPass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disc := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}
			seed := newTieredWatchTestHandler(t, disc, nil)
			br := &mockTier3Broker{}
			h, err := NewWithClusterID("", seed.Config, nil, seed.Log, br, nil, seed.channelPool, config.OutputFiltrationContainer{})
			require.NoError(t, err)
			h.SetWatchList(&config.MeshsyncConfig{Discovery: disc})
			h.tier3Signatures = []infra.InfraSignature{{
				Name:              infra.InfraIstio,
				IndicatorCRDs:     []string{testIstioVSName, testIstioGWName},
				DelegateToAdapter: tc.delegated,
			}}
			rec := newTier3TestRecorder()
			h.tier3Starter = rec.start
			t.Cleanup(h.ShutdownTier3Pipelines)

			add := crdEvent(watch.Added, testIstioGroup, testIstioVSPlural, testIstioVSVersion)
			assertCRDResync(t, h, add, false, "Added before initial detection")
			stores := map[string]cache.Store{}
			if tc.inSnapshot {
				stores[infra.CRDDefinitionsStoreKey] = newTestCRDStore(t, struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion})
			}
			h.DiscoveryStarter = func(ch chan struct{}) {
				if tc.stopPass {
					close(ch)
				}
				if !tc.skipDetection {
					h.runInfraDetectionAndTier3WithStop(ch, disc, stores)
				}
			}
			h.runDiscovery(make(chan struct{}))
			if tc.delegated {
				msgs := br.snapshot()
				require.Len(t, msgs, 1)
				require.Equal(t, broker.InfraDetected, msgs[0].msg.ObjectType)
			} else if tc.inSnapshot && !tc.stopPass {
				rec.waitStarted(t, infra.InfraIstio)
			}

			_, resync := h.getSystemChannels()
			if tc.inSnapshot || tc.stopPass {
				require.Empty(t, resync, "no extra resync when initial discovery covered the indicator or was stopped")
			} else {
				require.Len(t, resync, 1, "missing resync for indicator absent from initial discovery")
				<-resync
			}
			assertCRDResync(t, h, add, false, "reconnect")
			assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioGWPlural, testIstioVSVersion), true, "runtime install")
		})
	}
}

func TestTier3StoppedStartDiscoverySkipsExtraResync(t *testing.T) {
	disc := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}
	seed := newTieredWatchTestHandler(t, disc, nil)
	h, err := NewWithClusterID("", seed.Config, nil, seed.Log, nil, nil, seed.channelPool, config.OutputFiltrationContainer{})
	require.NoError(t, err)
	h.SetWatchList(&config.MeshsyncConfig{Discovery: disc})
	h.tier3Signatures = []infra.InfraSignature{{
		Name:          infra.InfraIstio,
		IndicatorCRDs: []string{testIstioVSName, testIstioGWName},
	}}
	prevStore := map[string]cache.Store{"keep": cache.NewStore(cache.MetaNamespaceKeyFunc)}
	h.setStores(prevStore)

	pipelineCh := make(chan struct{})
	var stopOnce sync.Once
	stopPipeline := func() {
		stopOnce.Do(func() { close(pipelineCh) })
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		stopPipeline()
		<-done
		h.ShutdownInformer()
		h.ShutdownTier3Pipelines()
	})

	podsGVR, _ := schema.ParseResourceArg(testPodsPipeline)
	require.NotNil(t, podsGVR)
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{*podsGVR: "PodList"},
	)
	listStarted := make(chan struct{})
	var listOnce sync.Once
	client.PrependReactor("list", podsGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		listOnce.Do(func() { close(listStarted) })
		<-pipelineCh
		return true, &unstructured.UnstructuredList{}, nil
	})
	h.informer = GetDynamicInformer(h.Config, client, func(*metav1.ListOptions) {})

	go func() {
		defer close(done)
		h.runDiscovery(pipelineCh)
	}()

	awaitSignal(t, listStarted, "timed out waiting for initial discovery informer list")

	// Simulate an indicator CRD arriving before the first pass was interrupted.
	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioVSPlural, testIstioVSVersion), false, "Added while initial discovery is running")

	stopPipeline()
	awaitSignal(t, done, "timed out waiting for stopped discovery pass to exit")

	_, resync := h.getSystemChannels()
	require.Empty(t, resync, "stopped initial discovery must not queue an extra resync")

	h.storesMu.RLock()
	_, kept := h.stores["keep"]
	h.storesMu.RUnlock()
	require.True(t, kept, "stopped initial discovery must not overwrite stores with an aborted pass")

	h.tier3Mu.Lock()
	mgrCount := len(h.tier3Managers)
	h.tier3Mu.Unlock()
	require.Zero(t, mgrCount)

	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioGWPlural, testIstioVSVersion), true, "runtime install after stopped initial pass")
}

func TestApplyWatchListDoesNotDuplicateLocalCRD(t *testing.T) {
	h := newWatchListTestHandler(t, &config.MeshsyncConfig{})
	h.knownCRDs = map[string]struct{}{
		testCRDPipeline: {},
	}
	reloaded := &config.MeshsyncConfig{
		WhiteList: []config.ResourceConfig{
			{Resource: testCRDPipeline, Events: []string{string(broker.Add)}},
		},
		Pipelines: map[string]config.PipelineConfigs{
			config.GlobalResourceKey: {},
			config.LocalResourceKey: {
				{
					Name:      testCRDPipeline,
					PublishTo: config.DefaultPublishingSubject,
					Events:    []string{string(broker.Add)},
				},
			},
		},
	}

	changed, err := h.applyWatchList(reloaded)
	require.NoError(t, err)
	require.True(t, changed)

	var stored map[string]config.PipelineConfigs
	require.NoError(t, h.Config.GetObject(config.ResourcesKey, &stored))
	require.False(t, stored[config.GlobalResourceKey].Contains(testCRDPipeline), "local CRD must not be duplicated into global")
	require.Len(t, stored[config.LocalResourceKey], 1)
	require.Equal(t, []string{string(broker.Add)}, stored[config.LocalResourceKey][0].Events)
}

func TestRunTier3DoesNotRestartTwiceWhenInitialPassIsInterrupted(t *testing.T) {
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	require.NoError(t, err)
	require.NoError(t, cfg.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.LocalResourceKey: {{Name: testPodsPipeline, Events: config.DefaultEvents}},
	}))

	stopCh := channels.NewStopChannel()
	var stopOnce sync.Once
	stopRun := func() {
		stopOnce.Do(func() { close(stopCh) })
	}
	runDone := make(chan struct{})
	t.Cleanup(func() {
		stopRun()
		<-runDone
	})

	resyncCh := channels.NewReSyncChannel()
	disc := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}
	h, err := NewWithClusterID("", cfg, nil, testLogger(t), nil, nil, map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}, config.OutputFiltrationContainer{})
	require.NoError(t, err)
	h.SetWatchList(&config.MeshsyncConfig{Discovery: disc})
	h.DebounceDuration = 10 * time.Millisecond
	h.InformerUpdater = func() error { return nil }
	h.tier3Signatures = []infra.InfraSignature{{
		Name:          infra.InfraIstio,
		IndicatorCRDs: []string{testIstioVSName, testIstioGWName},
	}}
	rec := newTier3TestRecorder()
	h.tier3Starter = rec.start
	t.Cleanup(h.ShutdownTier3Pipelines)

	pass2Stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t, struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion}),
	}
	var starts atomic.Int32
	pass1Started := make(chan struct{})
	pass2Done := make(chan struct{})
	pass3Done := make(chan struct{})
	h.DiscoveryStarter = func(ch chan struct{}) {
		switch starts.Add(1) {
		case 1:
			close(pass1Started)
			<-ch
		case 2:
			h.runInfraDetectionAndTier3WithStop(ch, disc, pass2Stores)
			close(pass2Done)
		case 3:
			h.runInfraDetectionAndTier3WithStop(ch, disc, pass2Stores)
			close(pass3Done)
		}
	}

	go func() {
		defer close(runDone)
		h.Run()
	}()

	awaitSignal(t, pass1Started, "timed out waiting for pass 1")

	// Replayed indicator CRD during pass 1 is deferred, then an unrelated
	// Tier-1 CRD event triggers one restart that stops pass 1.
	h.handleCRDEvent(crdEvent(watch.Added, testIstioGroup, testIstioVSPlural, testIstioVSVersion))
	h.tier3Mu.Lock()
	_, recorded := h.initialTier3Adds[testIstioVSName]
	h.tier3Mu.Unlock()
	require.True(t, recorded, "indicator CRD should be recorded in initialTier3Adds during pass 1")

	h.handleCRDEvent(crdEvent(watch.Added, "meshery.io", "meshsyncs", "v1alpha1"))
	awaitSignal(t, pass2Done, "timed out waiting for pass 2 after restart")
	rec.waitStarted(t, infra.InfraIstio)

	// Poll past multiple debounce intervals so any spurious second restart fails promptly.
	require.Never(t, func() bool {
		return starts.Load() != 2
	}, 8*h.DebounceDuration, 5*time.Millisecond, "expected no second restart after initial pass was stopped")

	// Runtime indicator adds after pass 2 still trigger reconciliation.
	h.handleCRDEvent(crdEvent(watch.Added, testIstioGroup, testIstioGWPlural, testIstioVSVersion))
	awaitSignal(t, pass3Done, "timed out waiting for runtime indicator resync after pass 2")

	stopRun()
	awaitSignal(t, runDone, "timed out waiting for Handler.Run to exit")
}

type tier3StoppingHookLogger struct {
	logger.Handler
	onStopping func()
}

func (l *tier3StoppingHookLogger) Debugf(format string, args ...any) {
	if strings.HasPrefix(format, "Stopping Tier-3 pipeline for") && l.onStopping != nil {
		l.onStopping()
	}
	if l.Handler != nil {
		l.Handler.Debugf(format, args...)
	}
}

func TestTier3StopDuringReconcileShutsDownPipelines(t *testing.T) {
	disc := &config.DiscoveryConfig{Mode: config.DiscoveryModeTiered}
	seed := newTieredWatchTestHandler(t, disc, nil)
	h, err := NewWithClusterID("", seed.Config, nil, seed.Log, nil, nil, seed.channelPool, config.OutputFiltrationContainer{})
	require.NoError(t, err)
	h.SetWatchList(&config.MeshsyncConfig{Discovery: disc})
	h.Snapshot = newTestSnapshot()
	h.tier3Signatures = []infra.InfraSignature{{
		Name:          infra.InfraIstio,
		IndicatorCRDs: []string{testIstioVSName, testIstioGWName},
	}}
	rec := newTier3TestRecorder()
	h.tier3Starter = rec.start
	t.Cleanup(h.ShutdownTier3Pipelines)

	// Seed a stale manager so reconcileTier3Managers removes it after the
	// pre-reconcile stopChannelClosed check has passed, giving a deterministic
	// window to close pipelineCh before InfraIstio starts.
	h.tier3Mu.Lock()
	h.tier3Managers["stale"] = &tier3Pipeline{stopCh: make(chan struct{})}
	h.tier3Mu.Unlock()

	assertCRDResync(t, h, crdEvent(watch.Added, testIstioGroup, testIstioGWPlural, testIstioVSVersion), false, "Added before initial detection")

	stores := map[string]cache.Store{
		infra.CRDDefinitionsStoreKey: newTestCRDStore(t, struct{ group, plural, version string }{testIstioGroup, testIstioVSPlural, testIstioVSVersion}),
	}
	pipelineCh := make(chan struct{})
	var stopOnce sync.Once
	stopPipeline := func() {
		stopOnce.Do(func() { close(pipelineCh) })
	}
	h.Log = &tier3StoppingHookLogger{Handler: seed.Log, onStopping: stopPipeline}
	h.DiscoveryStarter = func(ch chan struct{}) {
		h.runInfraDetectionAndTier3WithStop(ch, disc, stores)
		h.waitForSnapshotTier3()
	}

	done := make(chan struct{})
	t.Cleanup(func() {
		stopPipeline()
		h.ShutdownTier3Pipelines()
		<-done
	})
	go func() {
		defer close(done)
		h.runDiscovery(pipelineCh)
	}()

	awaitSignal(t, done, "timed out waiting for discovery pass stopped during reconcile")
	rec.waitStopped(t, infra.InfraIstio)

	h.tier3Mu.Lock()
	mgrCount := len(h.tier3Managers)
	pendingAdds := h.initialTier3Adds
	h.tier3Mu.Unlock()
	require.Zero(t, mgrCount)
	require.Nil(t, pendingAdds)

	_, resync := h.getSystemChannels()
	require.Empty(t, resync, "stopped pass must not queue an extra resync")

	// Subsequent teardown (as in Run's defer and restartDiscovery) remains safe.
	h.ShutdownTier3Pipelines()
}
