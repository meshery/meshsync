package meshsync

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/channel"
	configprovider "github.com/meshery/meshkit/config/provider"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"go.uber.org/goleak"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

const (
	k8sKeyAPIVersion = "apiVersion"
	k8sKeyKind       = "kind"
	k8sKeyName       = "name"
)

func newConfigTestHandler(t *testing.T, seed config.PipelineConfigs) *Handler {
	t.Helper()
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("failed to create in-mem config: %v", err)
	}
	if err := cfg.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: seed,
	}); err != nil {
		t.Fatalf("failed to seed resources: %v", err)
	}
	return &Handler{Config: cfg}
}

func globalPipelines(t *testing.T, h *Handler) config.PipelineConfigs {
	t.Helper()
	existing := make(map[string]config.PipelineConfigs)
	if err := h.Config.GetObject(config.ResourcesKey, &existing); err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	return existing[config.GlobalResourceKey]
}

// Shared fixtures for the CRD-watch tests. The values mirror a cert-manager CRD -
// the controller whose continuous MODIFIED events motivated the resync fix.
const (
	testCRDGroup    = "cert-manager.io"
	testCRDVersion  = "v1"
	testCRDPlural   = "certificates"
	testCRDPipeline = "certificates.v1.cert-manager.io" // resource.version.group
)

// crdPipelineEvents mirrors the broker event set updatePipelineConfig registers
// for a discovered CRD (broker.Add/Update/Delete), pinned as literals so the
// tests fail if that wire contract ever drifts.
var crdPipelineEvents = []string{"ADDED", "MODIFIED", "DELETED"}

func testCRDGVR() *schema.GroupVersionResource {
	return &schema.GroupVersionResource{Group: testCRDGroup, Version: testCRDVersion, Resource: testCRDPlural}
}

// TestUpdatePipelineConfig verifies that a CRD watch event is only reported as a
// config change (and therefore only triggers an informer resync) when it
// actually mutates the set of watched resources. In particular MODIFIED events -
// which controllers like cert-manager's cainjector emit continuously - must be
// no-ops.
func TestUpdatePipelineConfig(t *testing.T) {
	gvr := testCRDGVR()
	existingSeed := func() config.PipelineConfigs {
		return config.PipelineConfigs{{
			Name:      testCRDPipeline,
			PublishTo: config.DefaultPublishingSubject,
			Events:    crdPipelineEvents,
		}}
	}

	tests := []struct {
		name        string
		seed        config.PipelineConfigs
		eventType   watch.EventType
		wantChanged bool
		wantLen     int
	}{
		{"added new resource registers it", config.PipelineConfigs{}, watch.Added, true, 1},
		{"added already-watched resource is a no-op", existingSeed(), watch.Added, false, 1},
		{"deleted watched resource removes it", existingSeed(), watch.Deleted, true, 0},
		{"deleted unwatched resource is a no-op", config.PipelineConfigs{}, watch.Deleted, false, 0},
		{"modified watched resource never resyncs", existingSeed(), watch.Modified, false, 1},
		{"modified unwatched resource never registers", config.PipelineConfigs{}, watch.Modified, false, 0},
		{"bookmark never changes config", existingSeed(), watch.Bookmark, false, 1},
		{"error never changes config", existingSeed(), watch.Error, false, 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newConfigTestHandler(t, tc.seed)
			changed, err := h.updatePipelineConfig(tc.eventType, gvr)
			if err != nil {
				t.Fatalf("updatePipelineConfig returned error: %v", err)
			}
			if changed != tc.wantChanged {
				t.Errorf("changed = %v, want %v", changed, tc.wantChanged)
			}
			if got := globalPipelines(t, h); len(got) != tc.wantLen {
				t.Errorf("global pipelines len = %d, want %d (%v)", len(got), tc.wantLen, got)
			}
		})
	}
}

// TestUpdatePipelineConfigIdempotentAdd guards against duplicate pipeline
// configs: a re-established CRD watch re-lists every existing CRD as ADDED, and
// registering unconditionally would both double-publish resources and force a
// needless resync each time.
func TestUpdatePipelineConfigIdempotentAdd(t *testing.T) {
	gvr := testCRDGVR()
	h := newConfigTestHandler(t, config.PipelineConfigs{})

	changed, err := h.updatePipelineConfig(watch.Added, gvr)
	if err != nil || !changed {
		t.Fatalf("first Added: changed=%v err=%v, want changed=true, err=nil", changed, err)
	}

	changed, err = h.updatePipelineConfig(watch.Added, gvr)
	if err != nil {
		t.Fatalf("second Added returned error: %v", err)
	}
	if changed {
		t.Error("second Added reported changed=true; a re-listed CRD must be a no-op")
	}
	if got := globalPipelines(t, h); len(got) != 1 {
		t.Errorf("expected exactly 1 pipeline config after duplicate ADD, got %d: %v", len(got), got)
	}
}

// TestUpdatePipelineConfigRegistersBrokerEvents locks the wire contract: a newly
// discovered CRD must be registered with exactly the broker event strings the
// pipeline filters on, so publishing is not silently dropped if the broker
// EventType values ever drift.
func TestUpdatePipelineConfigRegistersBrokerEvents(t *testing.T) {
	gvr := testCRDGVR()
	h := newConfigTestHandler(t, config.PipelineConfigs{})

	if _, err := h.updatePipelineConfig(watch.Added, gvr); err != nil {
		t.Fatalf("updatePipelineConfig: %v", err)
	}
	got := globalPipelines(t, h)
	if len(got) != 1 {
		t.Fatalf("expected 1 registered pipeline, got %d: %v", len(got), got)
	}
	if !reflect.DeepEqual(got[0].Events, crdPipelineEvents) {
		t.Errorf("registered events = %v, want %v", got[0].Events, crdPipelineEvents)
	}
}

// TestUpdatePipelineConfigBlacklist checks that the CRD watch honours the
// watch-list blacklist: a blacklisted CRD gets no pipeline and no resync, while
// a CRD outside the blacklist is still registered.
func TestUpdatePipelineConfigBlacklist(t *testing.T) {
	tests := []struct {
		name          string
		blackList     []string
		wantChanged   bool
		wantPipelines []string
	}{
		{"blacklisted CRD is skipped", []string{testCRDPipeline}, false, nil},
		{"other CRD is registered", []string{"issuers.v1.cert-manager.io"}, true, []string{testCRDPipeline}},
		{"no blacklist registers the CRD", nil, true, []string{testCRDPipeline}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newConfigTestHandler(t, config.PipelineConfigs{})
			h.BlackList = tc.blackList

			changed, err := h.updatePipelineConfig(watch.Added, testCRDGVR())
			if err != nil {
				t.Fatalf("updatePipelineConfig: %v", err)
			}
			if changed != tc.wantChanged {
				t.Errorf("changed = %v, want %v", changed, tc.wantChanged)
			}
			var names []string
			for _, p := range globalPipelines(t, h) {
				names = append(names, p.Name)
			}
			if !reflect.DeepEqual(names, tc.wantPipelines) {
				t.Errorf("registered pipelines = %v, want %v", names, tc.wantPipelines)
			}
		})
	}
}

func assertLocalPipelinePreserved(t *testing.T, h *Handler, step, subject string, events []string) {
	t.Helper()
	var stored map[string]config.PipelineConfigs
	if err := h.Config.GetObject(config.ResourcesKey, &stored); err != nil {
		t.Fatalf("%s: GetObject: %v", step, err)
	}
	if len(stored[config.GlobalResourceKey]) != 0 {
		t.Fatalf("%s: global pipelines = %v, want empty", step, stored[config.GlobalResourceKey])
	}
	local := stored[config.LocalResourceKey]
	if len(local) != 1 || local[0].Name != testCRDPipeline || local[0].PublishTo != subject || !reflect.DeepEqual(local[0].Events, events) {
		t.Fatalf("%s: local pipelines = %+v, want single %s with PublishTo=%q Events=%v", step, local, testCRDPipeline, subject, events)
	}
}

func TestUpdatePipelineConfigRespectsLocalPipelines(t *testing.T) {
	const customSubject = "meshery.meshsync.custom"
	customEvents := []string{string(broker.Add)}
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	if err := h.Config.SetObject(config.ResourcesKey, map[string]config.PipelineConfigs{
		config.GlobalResourceKey: {},
		config.LocalResourceKey: {
			{
				Name:      testCRDPipeline,
				PublishTo: customSubject,
				Events:    customEvents,
			},
		},
	}); err != nil {
		t.Fatalf("SetObject: %v", err)
	}

	for _, tc := range []struct {
		step  string
		event watch.EventType
	}{
		{"initial Added", watch.Added},
		{"Deleted preserves local entry", watch.Deleted},
		{"re-Added after delete keeps local config", watch.Added},
	} {
		changed, err := h.updatePipelineConfig(tc.event, testCRDGVR())
		if err != nil {
			t.Fatalf("%s: updatePipelineConfig(%s): %v", tc.step, tc.event, err)
		}
		if changed {
			t.Fatalf("%s: changed = true, want false", tc.step)
		}
		assertLocalPipelinePreserved(t, h, tc.step, customSubject, customEvents)
	}
}

// logInfoLevel is MeshKit's info log level. logger.Options.LogLevel is a plain
// int mirroring logrus severity levels (info == 4); it is spelled out here so
// the tests depend only on MeshKit for logging, not on logrus directly.
const logInfoLevel = 4

func testLogger(t *testing.T) logger.Handler {
	t.Helper()
	log, err := logger.New("meshsync-test", logger.Options{
		Format:   logger.SyslogLogFormat,
		LogLevel: logInfoLevel,
	})
	if err != nil {
		t.Fatalf("failed to create logger: %v", err)
	}
	return log
}

// crdEvent builds a CustomResourceDefinition watch event equivalent to what the
// API server streams, so it exercises the real parseCRDEvent/GVR-extraction path.
func crdEvent(eventType watch.EventType, group, plural, version string) watch.Event {
	return watch.Event{
		Type: eventType,
		Object: &unstructured.Unstructured{Object: map[string]interface{}{
			k8sKeyAPIVersion: "apiextensions.k8s.io/v1",
			k8sKeyKind:       "CustomResourceDefinition",
			k8sKeyMetadata:   map[string]interface{}{k8sKeyName: plural + "." + group},
			"spec": map[string]interface{}{
				"group":    group,
				"names":    map[string]interface{}{"plural": plural},
				"versions": []interface{}{map[string]interface{}{k8sKeyName: version}},
			},
		}},
	}
}

// resyncSignaled runs handleCRDEvent and reports whether it requested an informer
// resync on the buffered ReSync channel without blocking.
func resyncSignaled(t *testing.T, h *Handler, event watch.Event) bool {
	t.Helper()
	h.handleCRDEvent(event)

	resyncCh := h.channelPool[channels.ReSync].(channels.ReSyncChannel)
	select {
	case <-resyncCh:
		return true
	default:
		return false
	}
}

// TestHandleCRDEventResync is an end-to-end check of the resync trigger. It is
// the regression guard for the cert-manager re-list storm: a MODIFIED CRD event
// must not tear down and rebuild every informer, while a genuinely new CRD still
// must.
func TestHandleCRDEventResync(t *testing.T) {
	watched := config.PipelineConfigs{{
		Name:      testCRDPipeline,
		PublishTo: config.DefaultPublishingSubject,
		Events:    crdPipelineEvents,
	}}

	tests := []struct {
		name       string
		seed       config.PipelineConfigs
		event      watch.Event
		wantResync bool
	}{
		{
			name:       "modified watched crd does not resync",
			seed:       watched,
			event:      crdEvent(watch.Modified, testCRDGroup, testCRDPlural, testCRDVersion),
			wantResync: false,
		},
		{
			name:       "re-listed added crd does not resync",
			seed:       watched,
			event:      crdEvent(watch.Added, testCRDGroup, testCRDPlural, testCRDVersion),
			wantResync: false,
		},
		{
			name:       "newly added crd resyncs",
			seed:       config.PipelineConfigs{},
			event:      crdEvent(watch.Added, testCRDGroup, testCRDPlural, testCRDVersion),
			wantResync: true,
		},
		{
			name:       "deleted watched crd resyncs",
			seed:       watched,
			event:      crdEvent(watch.Deleted, testCRDGroup, testCRDPlural, testCRDVersion),
			wantResync: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newConfigTestHandler(t, tc.seed)
			h.Log = testLogger(t)
			h.channelPool = map[string]channels.GenericChannel{
				channels.ReSync: channels.NewReSyncChannel(),
			}
			if got := resyncSignaled(t, h, tc.event); got != tc.wantResync {
				t.Errorf("resync signaled = %v, want %v", got, tc.wantResync)
			}
		})
	}
}

// TestJitterBounds checks the backoff jitter stays within [d/2, d] so retries
// are neither instantaneous nor longer than the intended backoff.
func TestJitterBounds(t *testing.T) {
	for _, d := range []time.Duration{2 * time.Second, 30 * time.Second, 2 * time.Minute} {
		for i := 0; i < 1000; i++ {
			j := jitter(d)
			if j < d/2 || j > d {
				t.Fatalf("jitter(%s) = %s, want within [%s, %s]", d, j, d/2, d)
			}
		}
	}
	if j := jitter(0); j != 0 {
		t.Errorf("jitter(0) = %s, want 0", j)
	}
	if j := jitter(-time.Second); j != 0 {
		t.Errorf("jitter(negative) = %s, want 0", j)
	}
}

// waitForCount polls c until it equals want or a deadline expires.
func waitForCount(t *testing.T, c *atomic.Int32, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for c.Load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for count %d, got %d", want, c.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRun_DebounceCoalescesBurst verifies that rapid bursts of ReSync signals within
// the debounce window coalesce into a single restart.
func TestRun_DebounceCoalescesBurst(t *testing.T) {
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	h.Log = testLogger(t)
	h.DebounceDuration = 150 * time.Millisecond

	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}

	var discoveryStarts atomic.Int32
	var informerUpdates atomic.Int32

	h.DiscoveryStarter = func(pipelineCh chan struct{}) {
		discoveryStarts.Add(1)
		<-pipelineCh
	}
	h.InformerUpdater = func() error {
		informerUpdates.Add(1)
		return nil
	}

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()

	// Wait for initial discovery to start
	waitForCount(t, &discoveryStarts, 1)

	// Send burst of 4 ReSync signals 10ms apart (total 30ms span, 5x margin
	// against the 150ms debounce window for slow CI runners)
	for i := 0; i < 4; i++ {
		resyncCh <- struct{}{}
		time.Sleep(10 * time.Millisecond)
	}

	// Wait for the debounced restart and its informer update
	waitForCount(t, &discoveryStarts, 2)
	waitForCount(t, &informerUpdates, 1)
	time.Sleep(50 * time.Millisecond)

	// Exactly 1 restart should have occurred (total discoveryStarts == 2)
	if got := discoveryStarts.Load(); got != 2 {
		t.Errorf("expected 2 total discoveries (1 initial + 1 debounced restart), got %d", got)
	}
	if got := informerUpdates.Load(); got != 1 {
		t.Errorf("expected 1 informer update, got %d", got)
	}

	// Clean shutdown
	close(stopCh)
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not exit after Stop was closed")
	}
}

// TestRun_StopCancelsPendingDebounce verifies that if channels.Stop is closed while
// a debounce timer is pending, the timer is aborted immediately and no late
// discovery or informer update occurs after Run() returns.
func TestRun_StopCancelsPendingDebounce(t *testing.T) {
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	h.Log = testLogger(t)
	h.DebounceDuration = 100 * time.Millisecond

	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}

	var discoveryStarts atomic.Int32
	var informerUpdates atomic.Int32

	h.DiscoveryStarter = func(pipelineCh chan struct{}) {
		discoveryStarts.Add(1)
		<-pipelineCh
	}
	h.InformerUpdater = func() error {
		informerUpdates.Add(1)
		return nil
	}

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()

	// Wait for initial discovery to start
	waitForCount(t, &discoveryStarts, 1)

	// Trigger a resync, scheduling a restart in 100ms
	resyncCh <- struct{}{}

	// Stop 25ms later, well before the 100ms debounce fires
	time.Sleep(25 * time.Millisecond)
	close(stopCh)

	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not exit after Stop was closed")
	}

	// Snapshot counts right at shutdown
	shutdownDiscoveries := discoveryStarts.Load()
	shutdownInformerUpdates := informerUpdates.Load()

	// Wait past the original 100ms debounce window
	time.Sleep(150 * time.Millisecond)

	// Ensure no late timer fired after shutdown
	if got := discoveryStarts.Load(); got != shutdownDiscoveries {
		t.Errorf("zombie discovery started post-shutdown: expected %d, got %d", shutdownDiscoveries, got)
	}
	if got := informerUpdates.Load(); got != shutdownInformerUpdates {
		t.Errorf("zombie informer update post-shutdown: expected %d, got %d", shutdownInformerUpdates, got)
	}
}

// TestRun_MultipleHandlersIndependent verifies that two independent Handler instances
// do not share or overwrite debounce timers or mutexes (confirming removal of package globals).
func TestRun_MultipleHandlersIndependent(t *testing.T) {
	h1 := newConfigTestHandler(t, config.PipelineConfigs{})
	h1.Log = testLogger(t)
	h1.DebounceDuration = 30 * time.Millisecond

	stopCh1 := channels.NewStopChannel()
	resyncCh1 := channels.NewReSyncChannel()
	h1.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh1,
		channels.ReSync: resyncCh1,
	}

	h2 := newConfigTestHandler(t, config.PipelineConfigs{})
	h2.Log = testLogger(t)
	h2.DebounceDuration = 30 * time.Millisecond

	stopCh2 := channels.NewStopChannel()
	resyncCh2 := channels.NewReSyncChannel()
	h2.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh2,
		channels.ReSync: resyncCh2,
	}

	var d1Starts, d2Starts atomic.Int32

	h1.DiscoveryStarter = func(pipelineCh chan struct{}) {
		d1Starts.Add(1)
		<-pipelineCh
	}
	h1.InformerUpdater = func() error {
		return nil
	}
	h2.DiscoveryStarter = func(pipelineCh chan struct{}) {
		d2Starts.Add(1)
		<-pipelineCh
	}
	h2.InformerUpdater = func() error {
		return nil
	}

	runDone1 := make(chan struct{})
	go func() {
		h1.Run()
		close(runDone1)
	}()

	runDone2 := make(chan struct{})
	go func() {
		h2.Run()
		close(runDone2)
	}()

	// Wait for both to initialize initial discovery
	waitForCount(t, &d1Starts, 1)
	waitForCount(t, &d2Starts, 1)

	// Trigger resync ONLY on h1
	resyncCh1 <- struct{}{}

	// Wait for h1 to debounce and restart
	waitForCount(t, &d1Starts, 2)
	time.Sleep(50 * time.Millisecond)

	if got := d1Starts.Load(); got != 2 {
		t.Errorf("expected h1 to have restarted (2 starts), got %d", got)
	}
	if got := d2Starts.Load(); got != 1 {
		t.Errorf("expected h2 to remain untouched (1 start), got %d", got)
	}

	close(stopCh1)
	close(stopCh2)

	select {
	case <-runDone1:
	case <-time.After(2 * time.Second):
		t.Fatal("h1.Run() did not exit after Stop was closed")
	}

	select {
	case <-runDone2:
	case <-time.After(2 * time.Second):
		t.Fatal("h2.Run() did not exit after Stop was closed")
	}
}

// TestRun_ReSyncSendDoesNotBlockOnStoppedHandler verifies that handleResyncRequest
// and handleCRDEvent do not block if Stop has already been signaled.
func TestRun_ReSyncSendDoesNotBlockOnStoppedHandler(t *testing.T) {
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	h.Log = testLogger(t)

	stopCh := channels.NewStopChannel()
	close(stopCh) // already stopped

	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}

	// handleResyncRequest must return without blocking
	done := make(chan struct{})
	go func() {
		h.handleResyncRequest()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("handleResyncRequest blocked on stopped handler")
	}

	// handleCRDEvent with resync-triggering event must also return without blocking
	crdDone := make(chan struct{})
	go func() {
		h.handleCRDEvent(crdEvent(watch.Added, testCRDGroup, testCRDPlural, testCRDVersion))
		close(crdDone)
	}()

	select {
	case <-crdDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("handleCRDEvent blocked on stopped handler")
	}
}

// TestRun_ConcurrentReSyncRace verifies that rapid concurrent ReSync calls under -race
// do not cause data races or WaitGroup panics.
func TestRun_ConcurrentReSyncRace(t *testing.T) {
	h := newConfigTestHandler(t, config.PipelineConfigs{})
	h.Log = testLogger(t)
	h.DebounceDuration = 20 * time.Millisecond

	stopCh := channels.NewStopChannel()
	resyncCh := channels.NewReSyncChannel()
	h.channelPool = map[string]channels.GenericChannel{
		channels.Stop:   stopCh,
		channels.ReSync: resyncCh,
	}

	h.DiscoveryStarter = func(pipelineCh chan struct{}) {
		<-pipelineCh
	}
	h.InformerUpdater = func() error {
		return nil
	}

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()

	time.Sleep(10 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 3; j++ {
				h.handleResyncRequest()
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}

	wg.Wait()
	time.Sleep(60 * time.Millisecond)

	close(stopCh)
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not exit after Stop was closed")
	}
}

func TestListStoreObjectsFiltersOutputNamespaces(t *testing.T) {
	const allowedNamespace = "allowed"

	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for _, namespace := range []string{allowedNamespace, "excluded"} {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       "ConfigMap",
		}}
		obj.SetName("settings")
		obj.SetNamespace(namespace)
		if err := store.Add(obj); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.Add(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "typed", Namespace: allowedNamespace},
	}); err != nil {
		t.Fatal(err)
	}

	h := &Handler{
		stores: map[string]cache.Store{"configmaps": store},
		outputFiltration: config.OutputFiltrationContainer{
			NamespaceSet: config.NewOutputNamespaceSet(allowedNamespace),
		},
	}
	var namespaces []string
	for _, obj := range h.listStoreObjects() {
		namespaces = append(namespaces, obj.KubernetesResourceMeta.Namespace)
	}
	if !reflect.DeepEqual(namespaces, []string{allowedNamespace}) {
		t.Fatalf("snapshot namespaces = %v, want [allowed]", namespaces)
	}
}

const testRequestSubject = "meshery.meshsync.request.test"

func newRequestListenerTestHandler(t *testing.T, br broker.Handler) (*Handler, channels.StopChannel) {
	t.Helper()
	cfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem: %v", err)
	}
	if err := cfg.SetObject(config.ListenersKey, map[string]config.ListenerConfig{
		config.RequestStream: {
			ConnectionName: "meshsync-request-test",
			SubscribeTo:    testRequestSubject,
		},
	}); err != nil {
		t.Fatalf("SetObject listeners: %v", err)
	}
	stopCh := channels.NewStopChannel()
	return &Handler{
		Config: cfg,
		Log:    newTestLogger(t),
		Broker: br,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
	}, stopCh
}

func waitForSubscription(t *testing.T, chBroker *channel.ChannelBrokerHandler) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !chBroker.IsEmpty() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for ListenToRequests to subscribe")
}

func waitForDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ListenToRequests to exit")
	}
}

func TestListenToRequestsUnsubscribesOnStop(t *testing.T) {
	chBroker := channel.NewChannelBrokerHandler()
	rec := &recordingBroker{Handler: chBroker}
	h, stopCh := newRequestListenerTestHandler(t, rec)

	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ListenToRequests()
	}()

	waitForSubscription(t, chBroker)

	close(stopCh)
	waitForDone(t, done)

	if !slices.Contains(rec.subjects(), testRequestSubject) {
		t.Fatalf("unsubscribed subjects = %v, want %q", rec.subjects(), testRequestSubject)
	}
	if !chBroker.IsEmpty() {
		t.Fatalf("broker still holds subscriptions after ListenToRequests exit: %v", chBroker.ConnectedEndpoints())
	}
}

func TestListenToRequestsRepeatedRestartsOnSharedBroker(t *testing.T) {
	chBroker := channel.NewChannelBrokerHandler()
	rec := &recordingBroker{Handler: chBroker}

	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	for cycle := range 3 {
		h, stopCh := newRequestListenerTestHandler(t, rec)
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ListenToRequests()
		}()

		waitForSubscription(t, chBroker)

		// Publish an in-flight message right as shutdown fires to verify the
		// buffered reqChan prevents the broker's forwarding goroutine from
		// blocking before Unsubscribe takes effect.
		_ = chBroker.Publish(testRequestSubject, &broker.Message{})
		close(stopCh)
		waitForDone(t, done)

		if !chBroker.IsEmpty() {
			t.Fatalf("cycle %d: broker still holds subscriptions: %v", cycle, chBroker.ConnectedEndpoints())
		}
	}

	if got := len(rec.subjects()); got != 3 {
		t.Fatalf("Unsubscribe called %d times across 3 cycles, want 3", got)
	}
}

func TestListenToRequestsUnsubscribeErrorLogsAndExits(t *testing.T) {
	chBroker := channel.NewChannelBrokerHandler()
	rec := &recordingBroker{
		Handler:  chBroker,
		failWith: errors.New("broker unavailable"),
	}
	h, stopCh := newRequestListenerTestHandler(t, rec)

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ListenToRequests()
	}()

	waitForSubscription(t, chBroker)

	close(stopCh)
	waitForDone(t, done)

	// Clean up the underlying channel broker subscription since failWith
	// prevented recordingBroker from delegating Unsubscribe.
	_ = chBroker.Unsubscribe(testRequestSubject)

	if !slices.Contains(rec.subjects(), testRequestSubject) {
		t.Fatalf("Unsubscribe was not attempted for %q: got %v", testRequestSubject, rec.subjects())
	}
}

func TestNewWithNilKubeClientDoesNotPanic(t *testing.T) {
	log, err := logger.New("meshsync-test", logger.Options{})
	if err != nil {
		t.Fatalf("failed to create logger: %v", err)
	}
	h, err := New(nil, nil, log, nil, nil, nil, config.OutputFiltrationContainer{})
	if err != nil {
		t.Fatalf("New(nil kubeClient) returned unexpected error: %v", err)
	}
	if h == nil {
		t.Fatal("expected non-nil Handler")
	}
	if got := h.ClusterID(); got != "" {
		t.Fatalf("ClusterID() = %q, want empty string", got)
	}
}

func TestNilKubeClientGuards(t *testing.T) {
	cases := []struct {
		name       string
		kubeClient *mesherykube.Client
	}{
		{name: "nil kubeClient", kubeClient: nil},
		{name: "nil inner clients", kubeClient: &mesherykube.Client{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{kubeClient: tc.kubeClient}

			watcher, err := h.createCRDWatcher(context.Background())
			if watcher != nil {
				t.Fatalf("createCRDWatcher() watcher = %#v, want nil", watcher)
			}
			if err == nil {
				t.Fatal("createCRDWatcher() expected error, got nil")
			}
			if code := meshkiterrors.GetCode(err); code != ErrNilClientCode {
				t.Fatalf("createCRDWatcher() error code = %q, want %q (err: %v)", code, ErrNilClientCode, err)
			}

			logSessionID := "logs.default.pod.c.1"
			h.addSession(logSessionID)
			h.streamLogs(logSessionID, model.LogRequest{Namespace: testLogNamespace, Name: testLogPod, Container: "c", ID: "1"}, config.ListenerConfig{})
			if _, ok := h.getSession(logSessionID); ok {
				t.Fatalf("streamLogs did not clean up session %q", logSessionID)
			}

			execSessionID := "exec.default.pod.c.1"
			h.addSession(execSessionID)
			h.streamSession(execSessionID, model.ExecRequest{Namespace: testLogNamespace, Name: testLogPod, Container: "c", ID: "1"}, config.ListenerConfig{})
			if _, ok := h.getSession(execSessionID); ok {
				t.Fatalf("streamSession did not clean up session %q", execSessionID)
			}
		})
	}
}

func TestWatchCRDsNilLogAndNilConfigDoNotPanic(t *testing.T) {
	stopCh := make(channels.StopChannel)
	h := &Handler{
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: stopCh,
		},
	}

	if changed, err := h.updatePipelineConfig(watch.Added, nil); err != nil || changed {
		t.Fatalf("updatePipelineConfig(nil gvr) = (%v, %v), want (false, nil)", changed, err)
	}

	gvr := &schema.GroupVersionResource{Group: "example.io", Version: "v1", Resource: "widgets"}
	if _, err := h.updatePipelineConfig(watch.Added, gvr); meshkiterrors.GetCode(err) != ErrGetObjectCode {
		t.Fatalf("updatePipelineConfig with nil Config error code = %q, want %q (err=%v)", meshkiterrors.GetCode(err), ErrGetObjectCode, err)
	}

	h.handleCRDEvent(watch.Event{Type: watch.Added, Object: nil})
	emptyVersionsEv := crdEvent(watch.Added, "example.io", "widgets", "v1")
	emptyVersionsSpec := emptyVersionsEv.Object.(*unstructured.Unstructured).Object[k8sKeySpec].(map[string]interface{})
	emptyVersionsSpec["versions"] = []interface{}{}
	h.handleCRDEvent(emptyVersionsEv)
	h.handleCRDEvent(crdEvent(watch.Added, "example.io", "widgets", "v1"))

	calls := 0
	done := make(chan struct{})
	go func() {
		h.runWatchLoop("TestWatchCRDs", func() error {
			calls++
			if calls == 1 {
				return ErrNilClient()
			}
			close(stopCh)
			return nil
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runWatchLoop did not exit after stop signal")
	}
}

func assertRunResyncAndStop(t *testing.T, h *Handler, stopCh channels.StopChannel, resyncCh channels.ReSyncChannel, restarted <-chan struct{}) {
	t.Helper()

	runDone := make(chan struct{})
	go func() {
		h.Run()
		close(runDone)
	}()

	select {
	case resyncCh <- struct{}{}:
	case <-runDone:
		t.Fatal("Run() exited before receiving resync")
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not receive resync")
	}

	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		close(stopCh)
		<-runDone
		t.Fatal("Run() did not trigger restartDiscovery after resync")
	}

	close(stopCh)
	select {
	case <-runDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Run() did not exit after stop signal")
	}
}

func TestRunLifecycleAndChannelsNilLogDoNotPanic(t *testing.T) {
	badPoolHandler := &Handler{
		channelPool: map[string]channels.GenericChannel{
			channels.Stop:   make(channels.ReSyncChannel),
			channels.ReSync: make(channels.StopChannel),
		},
	}
	if stopCh, resyncCh := badPoolHandler.getSystemChannels(); stopCh != nil || resyncCh != nil {
		t.Fatalf("getSystemChannels() = (%v, %v), want (nil, nil)", stopCh, resyncCh)
	}

	stopCh := make(channels.StopChannel)
	resyncCh := make(channels.ReSyncChannel)
	restarted := make(chan struct{}, 1)
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), nil)

	h := &Handler{
		kubeClient:       &mesherykube.Client{RestConfig: rest.Config{Host: "https://localhost:6443"}},
		informer:         GetDynamicInformer(nil, client, func(*metav1.ListOptions) {}),
		DebounceDuration: 10 * time.Millisecond,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop:   stopCh,
			channels.ReSync: resyncCh,
		},
		DiscoveryStarter: func(ch chan struct{}) {
			<-ch
		},
		InformerUpdater: func() error {
			select {
			case restarted <- struct{}{}:
			default:
			}
			return ErrNilClient()
		},
	}

	if err := h.UpdateInformer(); err != nil {
		t.Fatalf("UpdateInformer() error = %v", err)
	}

	assertRunResyncAndStop(t, h, stopCh, resyncCh, restarted)
}

func TestRestartDiscovery_AbortsWhenUpdateInformerFails(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	var starts atomic.Int32
	started := make(chan struct{}, 2)
	updateErr := ErrNilClient()
	h := &Handler{
		Log: newTestLogger(t),
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: channels.NewStopChannel(),
		},
		InformerUpdater: func() error {
			return updateErr
		},
		DiscoveryStarter: func(ch chan struct{}) {
			starts.Add(1)
			started <- struct{}{}
			<-ch
		},
	}
	defer func() {
		h.lifecycleMu.Lock()
		h.stopped = true
		h.stopCurrentDiscoveryLocked()
		h.lifecycleMu.Unlock()
		h.discoveryWg.Wait()
	}()

	// Simulate an active discovery run that restartDiscovery drains first.
	h.lifecycleMu.Lock()
	h.startAndTrackDiscoveryLocked()
	h.lifecycleMu.Unlock()
	<-started

	if stopped := h.restartDiscovery(nil); stopped {
		t.Fatal("restartDiscovery() returned stopped=true on updateInformer error")
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("DiscoveryStarter called %d times after failed UpdateInformer, want 1", got)
	}

	// A later resync where UpdateInformer succeeds must resume discovery.
	updateErr = nil
	if stopped := h.restartDiscovery(nil); stopped {
		t.Fatal("restartDiscovery() returned stopped=true after UpdateInformer recovered")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("DiscoveryStarter did not resume after UpdateInformer recovered")
	}
	if got := starts.Load(); got != 2 {
		t.Fatalf("DiscoveryStarter called %d times after recovery, want 2", got)
	}
}

type recordingOutputWriter struct {
	mu      sync.Mutex
	written int
}

func (w *recordingOutputWriter) Write(
	_ model.KubernetesResource,
	_ broker.EventType,
	_ config.PipelineConfig,
) error {
	w.mu.Lock()
	w.written++
	w.mu.Unlock()
	return nil
}

func (w *recordingOutputWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written
}

func mustWriteResource(t *testing.T, w output.Writer, res model.KubernetesResource, ev broker.EventType, cfg config.PipelineConfig) {
	t.Helper()
	if err := w.Write(res, ev, cfg); err != nil {
		t.Fatalf("Write(%s) error = %v", ev, err)
	}
}

func TestRestartDiscovery_ResetsContentDeduplicatorWriter(t *testing.T) {
	sink := &recordingOutputWriter{}
	dedup := output.NewContentDeduplicatorWriter(sink)
	processor := output.NewProcessor()
	processor.SetOutput(dedup)

	h, err := New(nil, nil, testLogger(t), nil, processor, nil, config.OutputFiltrationContainer{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	res := model.KubernetesResource{
		Kind:       testPodKind,
		APIVersion: "v1",
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid:             "uid-resync-1",
			Name:            "pod-a",
			Namespace:       testLogNamespace,
			ResourceVersion: "1",
		},
	}
	cfg := config.PipelineConfig{PublishTo: config.DefaultPublishingSubject}

	mustWriteResource(t, processor, res, broker.Add, cfg)
	mustWriteResource(t, processor, res, broker.Update, cfg)
	if got := sink.count(); got != 1 {
		t.Fatalf("sink count before resync = %d, want 1", got)
	}

	h.InformerUpdater = func() error { return nil }
	restarted := make(chan struct{}, 1)
	h.DiscoveryStarter = func(_ chan struct{}) {
		defer func() { restarted <- struct{}{} }()
		if err := processor.Write(res, broker.Add, cfg); err != nil {
			t.Errorf("post-resync Write(Add) error = %v", err)
		}
		if err := processor.Write(res, broker.Update, cfg); err != nil {
			t.Errorf("post-resync Write(Update) error = %v", err)
		}
	}

	if stopped := h.restartDiscovery(nil); stopped {
		t.Fatal("restartDiscovery() returned stopped=true")
	}
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("DiscoveryStarter did not run after restartDiscovery")
	}
	h.discoveryWg.Wait()

	if got := sink.count(); got != 2 {
		t.Fatalf("sink count after resync = %d, want 2 (republished once, duplicate suppressed)", got)
	}
}

func TestNew_SkipsTypedNilResettableWriter(t *testing.T) {
	var typedNil *output.Processor
	h, err := New(nil, nil, testLogger(t), nil, typedNil, nil, config.OutputFiltrationContainer{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if h.outputReset != nil {
		t.Fatal("expected outputReset to be nil for typed-nil *output.Processor")
	}
}

func TestRestartDiscovery_ResetsContentDeduplicatorBehindQueuingWriter(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	// Mirror the production chain:
	// QueuingWriter -> emitFuncWriter -> output.Processor -> ContentDeduplicatorWriter -> sink
	sink := &recordingOutputWriter{}
	dedup := output.NewContentDeduplicatorWriter(sink)
	processor := output.NewProcessor()
	processor.SetOutput(dedup)

	h, err := New(nil, nil, testLogger(t), nil, processor, nil, config.OutputFiltrationContainer{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	res := model.KubernetesResource{
		Kind:       testPodKind,
		APIVersion: "v1",
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid:             "uid-prod-chain-1",
			Name:            "pod-chain",
			Namespace:       testLogNamespace,
			ResourceVersion: "1",
		},
	}
	cfg := config.PipelineConfig{PublishTo: config.DefaultPublishingSubject}

	emit := h.prepareRunEmit()
	if err := emit(model.NewKubernetesDiscoveredResource(res, ""), broker.Add, cfg); err != nil {
		t.Fatalf("initial emit error = %v", err)
	}
	h.drainCurrentQueue()
	if got := sink.count(); got != 1 {
		t.Fatalf("sink count before resync = %d, want 1", got)
	}

	h.InformerUpdater = func() error { return nil }
	restarted := make(chan struct{}, 1)
	h.DiscoveryStarter = func(_ chan struct{}) {
		defer func() { restarted <- struct{}{} }()
		nextEmit := h.prepareRunEmit()
		if err := nextEmit(model.NewKubernetesDiscoveredResource(res, ""), broker.Add, cfg); err != nil {
			t.Errorf("post-resync emit error = %v", err)
		}
		h.drainCurrentQueue()
	}

	if stopped := h.restartDiscovery(nil); stopped {
		t.Fatal("restartDiscovery() returned stopped=true")
	}
	awaitSignal(t, restarted, "DiscoveryStarter did not run after restartDiscovery")
	h.discoveryWg.Wait()

	if got := sink.count(); got != 2 {
		t.Fatalf("sink count after resync through QueuingWriter chain = %d, want 2", got)
	}
}

type blockingOutputWriter struct {
	started  chan struct{}
	release  chan struct{}
	finished atomic.Bool
	onFinish func()
	once     sync.Once
}

func (w *blockingOutputWriter) Write(
	_ model.KubernetesResource,
	_ broker.EventType,
	_ config.PipelineConfig,
) error {
	w.once.Do(func() { close(w.started) })
	<-w.release
	if w.onFinish != nil {
		w.onFinish()
	}
	w.finished.Store(true)
	return nil
}

func awaitSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
	}
}

func TestRestartDiscovery_ResetsAfterDrainingQueue(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	var (
		mu                   sync.Mutex
		order                []string
		writeFinishedAtReset bool
	)
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	sink := &blockingOutputWriter{
		started:  make(chan struct{}),
		release:  make(chan struct{}),
		onFinish: func() { record("write_finished") },
	}
	qw := output.NewQueuingWriter(sink, testLogger(t), output.QueueConfig{})

	res := model.KubernetesResource{
		Kind:       testPodKind,
		APIVersion: "v1",
		KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{
			Uid:             "uid-drain-order-1",
			Name:            "pod-drain",
			Namespace:       testLogNamespace,
			ResourceVersion: "1",
		},
	}
	cfg := config.PipelineConfig{PublishTo: config.DefaultPublishingSubject}
	mustWriteResource(t, qw, res, broker.Add, cfg)
	awaitSignal(t, sink.started, "timed out waiting for blocked queue write to start")

	enteringDrain := make(chan struct{})
	started := make(chan struct{}, 1)

	h := &Handler{
		Log:          testLogger(t),
		currentQueue: qw,
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: channels.NewStopChannel(),
		},
		InformerUpdater: func() error {
			close(enteringDrain)
			return nil
		},
		outputReset: func() {
			writeFinishedAtReset = sink.finished.Load()
			record("reset")
		},
		DiscoveryStarter: func(_ chan struct{}) {
			record("start")
			started <- struct{}{}
		},
	}

	restartDone := make(chan bool, 1)
	go func() {
		restartDone <- h.restartDiscovery(nil)
	}()

	awaitSignal(t, enteringDrain, "restartDiscovery did not reach InformerUpdater/drain")
	close(sink.release)

	if stopped := <-restartDone; stopped {
		t.Fatal("restartDiscovery() returned stopped=true")
	}
	awaitSignal(t, started, "DiscoveryStarter did not run after restartDiscovery")
	h.discoveryWg.Wait()

	if !writeFinishedAtReset {
		t.Fatal("outputReset observed unfinished write; want drainCurrentQueue() before outputReset()")
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if !slices.Equal(gotOrder, []string{"write_finished", "reset", "start"}) {
		t.Fatalf("call order = %v, want [write_finished reset start]", gotOrder)
	}
}

func TestWatchIteration_StopsWhenStopChannelCloses(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	runCase := func(t *testing.T, name string, iterFn func(*Handler) error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			stopCh := channels.NewStopChannel()
			fakeWatcher := watch.NewFake()
			watchStarted := make(chan struct{}, 1)

			dyClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			dyClient.PrependWatchReactor("*", func(_ k8stesting.Action) (bool, watch.Interface, error) {
				select {
				case watchStarted <- struct{}{}:
				default:
				}
				return true, fakeWatcher, nil
			})

			h := &Handler{
				Log: testLogger(t),
				kubeClient: &mesherykube.Client{
					DynamicKubeClient: dyClient,
				},
				channelPool: map[string]channels.GenericChannel{
					channels.Stop: stopCh,
				},
			}

			done := make(chan error, 1)
			go func() {
				done <- iterFn(h)
			}()

			select {
			case <-watchStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("watch did not start in time")
			}

			stopCh.Stop()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("watch iteration returned error = %v, want nil", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("watch iteration did not exit after stop signal")
			}

			if !fakeWatcher.IsStopped() {
				t.Fatal("expected watcher to be stopped when iteration exits")
			}
		})
	}

	runCase(t, "watchCRDsIteration", func(h *Handler) error { return h.watchCRDsIteration() })
	runCase(t, "watchMeshsyncCRIteration", func(h *Handler) error { return h.watchMeshsyncCRIteration() })
}

func TestWatchCRDsIterationHandlesErrorAndBookmark(t *testing.T) {
	t.Run("watch.Error returns ErrWatchCRDsCode and stops watcher", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			obj  *metav1.Status
		}{
			{
				name: "status error",
				obj: &metav1.Status{
					Status:  metav1.StatusFailure,
					Reason:  metav1.StatusReasonExpired,
					Message: "too old resource version",
					Code:    410,
				},
			},
			{
				name: "nil object",
				obj:  nil,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fakeWatcher := watch.NewFake()
				client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
				client.PrependWatchReactor("customresourcedefinitions", func(k8stesting.Action) (bool, watch.Interface, error) {
					return true, fakeWatcher, nil
				})

				stopCh := channels.NewStopChannel()
				defer stopCh.Stop()

				h := &Handler{
					kubeClient:  &mesherykube.Client{DynamicKubeClient: client},
					channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
				}

				done := make(chan error, 1)
				go func() {
					done <- h.watchCRDsIteration()
				}()

				if tc.obj != nil {
					fakeWatcher.Error(tc.obj)
				} else {
					fakeWatcher.Action(watch.Error, nil)
				}

				select {
				case err := <-done:
					if got := meshkiterrors.GetCode(err); got != ErrWatchCRDsCode {
						t.Fatalf("error code = %q, want %q (err=%v)", got, ErrWatchCRDsCode, err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("watchCRDsIteration did not return on watch.Error")
				}

				if !fakeWatcher.IsStopped() {
					t.Fatal("expected watcher to be stopped on watch.Error")
				}
			})
		}
	})

	t.Run("watch.Bookmark is ignored without parsing or error", func(t *testing.T) {
		fakeWatcher := watch.NewFake()
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		client.PrependWatchReactor("customresourcedefinitions", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, fakeWatcher, nil
		})

		stopCh := channels.NewStopChannel()
		h := &Handler{
			kubeClient:  &mesherykube.Client{DynamicKubeClient: client},
			channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
		}

		done := make(chan error, 1)
		go func() {
			done <- h.watchCRDsIteration()
		}()

		fakeWatcher.Action(watch.Bookmark, &unstructured.Unstructured{})
		stopCh.Stop()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("watchCRDsIteration returned error = %v, want nil", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("watchCRDsIteration did not exit after stop signal")
		}
	})
}

func TestRunWatchLoopBacksOffAfterErrWatchCRDs(t *testing.T) {
	stopCh := channels.NewStopChannel()
	h := &Handler{
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}

	attempts := make(chan time.Time, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.runWatchLoop("TestWatchCRDsBackoff", func() error {
			attempts <- time.Now()
			return ErrWatchCRDs(nil)
		})
	}()

	var first time.Time
	select {
	case first = <-attempts:
	case <-time.After(2 * time.Second):
		stopCh.Stop()
		t.Fatal("timed out waiting for first watch attempt")
	}

	var second time.Time
	select {
	case second = <-attempts:
	case <-time.After(watchBaseDelay + time.Second):
		stopCh.Stop()
		t.Fatal("timed out waiting for backed-off retry after ErrWatchCRDs")
	}
	if delta := second.Sub(first); delta < watchBaseDelay/2 {
		stopCh.Stop()
		t.Fatalf("retry delay = %s, want >= %s", delta, watchBaseDelay/2)
	}

	stopCh.Stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runWatchLoop did not stop after stop signal")
	}
}

func TestListStoreObjectsWithStopSkipsTypedNil(t *testing.T) {
	valid := &unstructured.Unstructured{}
	valid.SetNamespace("default")
	valid.SetName("pod-1")
	valid.SetUID("uid-1")

	var typedNil *unstructured.Unstructured
	typedNilStore := &staticListStore{items: []interface{}{typedNil, valid}}

	h := &Handler{
		stores: map[string]cache.Store{"pods.v1.": typedNilStore},
	}

	got, ok := h.listStoreObjectsWithStop(nil)
	if !ok {
		t.Fatal("expected listStoreObjectsWithStop to succeed")
	}
	if len(got) != 1 {
		t.Fatalf("got %d objects, want 1", len(got))
	}
}

type staticListStore struct {
	cache.Store
	items []interface{}
}

func (s *staticListStore) List() []interface{} {
	return s.items
}

type metaCaptureBroker struct {
	noopBroker
	mu       sync.Mutex
	subject  string
	messages []*broker.Message
}

func (b *metaCaptureBroker) Publish(subject string, msg *broker.Message) error {
	b.mu.Lock()
	b.subject = subject
	b.messages = append(b.messages, msg)
	b.mu.Unlock()
	return b.noopBroker.Publish(subject, msg)
}

func TestPublishMeshSyncMetaUsesConfigServerVersion(t *testing.T) {
	log, err := logger.New("test", logger.Options{Format: logger.SyslogLogFormat})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}

	makeHandler := func(seededVersion string, rawServerJSON string) (*Handler, *metaCaptureBroker) {
		cfg, err := configprovider.NewInMem(configprovider.Options{})
		if err != nil {
			t.Fatalf("NewInMem: %v", err)
		}
		if rawServerJSON != "" {
			cfg.SetKey(config.ServerKey, rawServerJSON)
		} else if seededVersion != "" {
			if err := cfg.SetObject(config.ServerKey, map[string]string{"version": seededVersion}); err != nil {
				t.Fatalf("SetObject: %v", err)
			}
		}
		br := &metaCaptureBroker{}
		return &Handler{
			Config: cfg,
			Log:    log,
			Broker: br,
		}, br
	}

	h1, br1 := makeHandler("v1.2.3", "")
	h2, br2 := makeHandler("v9.9.9", "")
	hFallback, brFallback := makeHandler("", "")
	hMalformed, brMalformed := makeHandler("", "{invalid")

	h1.publishMeshSyncMeta()
	h2.publishMeshSyncMeta()
	hFallback.publishMeshSyncMeta()
	hMalformed.publishMeshSyncMeta()

	for name, tc := range map[string]struct {
		br   *metaCaptureBroker
		want string
	}{
		"first run config version":  {br: br1, want: "v1.2.3"},
		"second run config version": {br: br2, want: "v9.9.9"},
		"default fallback version":  {br: brFallback, want: config.Server["version"]},
		"malformed config fallback": {br: brMalformed, want: config.Server["version"]},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.br.subject != "meshsync-meta" {
				t.Fatalf("subject = %q, want %q", tc.br.subject, "meshsync-meta")
			}
			if len(tc.br.messages) != 1 || tc.br.messages[0].Object != tc.want {
				t.Fatalf("published = %#v, want version %q", tc.br.messages, tc.want)
			}
		})
	}
}

func TestShutdownInformerWaitsForURLRetriesBeforeDrainingQueue(t *testing.T) {
	h := &Handler{}
	h.SetEmitFunc(func(model.DiscoveredResource, broker.EventType, config.PipelineConfig) error {
		return nil
	})
	_ = h.prepareRunEmit()

	h.urlRetryWg.Add(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ShutdownInformer()
	}()

	select {
	case <-done:
		h.urlRetryWg.Done()
		t.Fatal("ShutdownInformer returned before urlRetryWg finished")
	case <-time.After(50 * time.Millisecond):
	}

	h.lifecycleMu.Lock()
	queueWhileWaiting := h.currentQueue
	h.lifecycleMu.Unlock()
	if queueWhileWaiting == nil {
		h.urlRetryWg.Done()
		<-done
		t.Fatal("expected currentQueue to remain open until urlRetryWg finished")
	}

	h.urlRetryWg.Done()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ShutdownInformer to finish after urlRetryWg.Done")
	}

	h.lifecycleMu.Lock()
	drainedQueue := h.currentQueue
	h.lifecycleMu.Unlock()
	if drainedQueue != nil {
		t.Fatal("expected currentQueue to be nil after ShutdownInformer drained it")
	}
}
