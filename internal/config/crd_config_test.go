package config

// test for empty blacklist/whitelist
import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"golang.org/x/exp/slices"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

var (
	Kind       string = "MeshSync"
	APIVersion string = "meshery.io/v1alpha1"
	URL        string = "https://meshery.io"
)

func TestWhiteListResources(t *testing.T) {

	// Create an instance of the custom resource.
	watchList := corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1apha1",
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      testWatchListKey,
			Namespace: metav1.NamespaceDefault,
		},
		Data: map[string]string{
			testBlacklistKey: "",
			testWhitelistKey: "[{\"Resource\":\"namespaces.v1.\",\"Events\":[\"ADDED\",\"DELETE\"]},{\"Resource\":\"replicasets.v1.apps\",\"Events\":[\"ADDED\",\"DELETE\"]},{\"Resource\":\"pods.v1.\",\"Events\":[\"MODIFIED\"]}]",
		},
	}

	meshsyncConfig, err := PopulateConfigs(watchList)

	if err != nil {
		t.Errorf("Meshsync config not well deserialized got %s", err.Error())
	}

	if len(meshsyncConfig.WhiteList) == 0 {
		t.Errorf("WhiteListed resources not correctly deserialized")
	}
	// The watch-list wire format uses "DELETE", not broker.Delete ("DELETED"),
	// so this expectation cannot use the broker constant like Add/Update above.
	const testWhiteListDeleteEvent = "DELETE"
	expectedWhiteList := []ResourceConfig{
		{Resource: testNamespacesPipeline, Events: []string{string(broker.Add), testWhiteListDeleteEvent}},
		{Resource: "replicasets.v1.apps", Events: []string{string(broker.Add), testWhiteListDeleteEvent}},
		{Resource: testPodsPipeline, Events: []string{string(broker.Update)}},
	}

	if !reflect.DeepEqual(meshsyncConfig.WhiteList, expectedWhiteList) {
		t.Error("WhiteListed resources not equal")
	}

	// now we assertain the global and local pipelines have been correctly configured
	// global pipelines: namespaces
	// local pipelines: pods, replicasets

	if len(meshsyncConfig.Pipelines["global"]) != 1 {
		t.Error("global pipelines not well configured expected 1")
	}

	if len(meshsyncConfig.Pipelines["local"]) != 2 {
		t.Error("global pipelines not well configured expected 2")
	}
}

func TestBlackListResources(t *testing.T) {

	// Create an instance of the custom resource.
	watchList := corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1apha1",
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      testWatchListKey,
			Namespace: metav1.NamespaceDefault,
		},
		Data: map[string]string{
			testBlacklistKey: "[\"namespaces.v1.\",\"replicasets.v1.apps\",\"pods.v1.\"]",
			testWhitelistKey: "",
		},
	}

	meshsyncConfig, err := PopulateConfigs(watchList)

	if err != nil {
		t.Errorf("Meshsync config not well deserialized got %s", err.Error())
	}

	if len(meshsyncConfig.BlackList) == 0 {
		t.Errorf("Blacklisted resources not correctly deserialized")
	}

	expectedBlackList := []string{testNamespacesPipeline, "replicasets.v1.apps", testPodsPipeline}
	if !reflect.DeepEqual(meshsyncConfig.BlackList, expectedBlackList) {
		t.Error("BlackListed resources not equal")
	}

	// now we assertain the global and local pipelines have been correctly configured
	// exempted global pipelines: namespaces
	// exempted local pipelines: pods, replicasets

	// counting expected pipelines after blacklist
	expectedGlobalCount := len(Pipelines[GlobalResourceKey]) - 1 // excluding namespaces
	expectedLocalCount := len(Pipelines[LocalResourceKey]) - 2   // excluding pods, replicasets

	if len(meshsyncConfig.Pipelines["global"]) != expectedGlobalCount {
		t.Errorf("global pipelines not well configured expected %d", expectedGlobalCount)
	}

	if len(meshsyncConfig.Pipelines["local"]) != expectedLocalCount {
		t.Errorf("local pipelines not well configured expected %d", expectedLocalCount)
	}
}

// TestDefaultEventsMatchBrokerWireTypes pins DefaultEvents to the broker's wire
// event types. publishItem gates every event on
// slices.Contains(config.Events, string(evtype)) where evtype is one of
// broker.Add/Update/Delete, so any drift here silently drops events for every
// pipeline that inherits DefaultEvents (the blacklist path and the default
// pipelines).
func TestDefaultEventsMatchBrokerWireTypes(t *testing.T) {
	want := []string{string(broker.Add), string(broker.Update), string(broker.Delete)}
	if !reflect.DeepEqual(DefaultEvents, want) {
		t.Fatalf("DefaultEvents = %v, want broker wire types %v", DefaultEvents, want)
	}

	// Assert the concrete wire values too, so a rename of the broker constants
	// that changed their string values would fail loudly here rather than
	// silently breaking discovery.
	if !reflect.DeepEqual(DefaultEvents, []string{"ADDED", "MODIFIED", "DELETED"}) {
		t.Fatalf("DefaultEvents = %v, want [ADDED MODIFIED DELETED]", DefaultEvents)
	}
}

func TestSameWatchListNormalizesWhitelistEvents(t *testing.T) {
	defaultEvents := []string{string(broker.Add), string(broker.Update), string(broker.Delete)}

	tests := []struct {
		name string
		a, b []ResourceConfig
		want bool
	}{
		{
			name: "omitted events match explicit defaults",
			a:    []ResourceConfig{{Resource: testPodsPipeline}},
			b:    []ResourceConfig{{Resource: testPodsPipeline, Events: defaultEvents}},
			want: true,
		},
		{
			name: "empty events match explicit defaults",
			a:    []ResourceConfig{{Resource: testPodsPipeline, Events: []string{}}},
			b:    []ResourceConfig{{Resource: testPodsPipeline, Events: defaultEvents}},
			want: true,
		},
		{
			name: "event order is ignored after normalization",
			a:    []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Delete), string(broker.Add), string(broker.Update)}}},
			b:    []ResourceConfig{{Resource: testPodsPipeline, Events: defaultEvents}},
			want: true,
		},
		{
			name: "restricted events differ from defaults",
			a:    []ResourceConfig{{Resource: testPodsPipeline}},
			b:    []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Add)}}},
			want: false,
		},
		{
			name: "leaving out ADDED and DELETED changes nothing",
			a:    []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Update)}}},
			b:    []ResourceConfig{{Resource: testPodsPipeline, Events: defaultEvents}},
			want: true,
		},
		{
			name: "duplicate entries use first entry and trim resource",
			a: []ResourceConfig{
				{Resource: " " + testPodsPipeline + " "},
				{Resource: testPodsPipeline, Events: []string{string(broker.Add)}},
			},
			b:    []ResourceConfig{{Resource: testPodsPipeline, Events: defaultEvents}},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameWatchList(&MeshsyncConfig{WhiteList: tc.a}, &MeshsyncConfig{WhiteList: tc.b}); got != tc.want {
				t.Errorf("SameWatchList() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBlackListResourcesUseBrokerEvents is the regression test for the
// blacklist silent-drop bug: filterBlacklistedPipelines stamps DefaultEvents
// onto every blacklist-derived pipeline, and those events must be the broker
// wire types or publishItem drops the resource entirely.
func TestBlackListResourcesUseBrokerEvents(t *testing.T) {
	watchList := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: testWatchListKey, Namespace: metav1.NamespaceDefault},
		Data: map[string]string{
			testBlacklistKey: `["namespaces.v1."]`,
			testWhitelistKey: "",
		},
	}

	meshsyncConfig, err := PopulateConfigs(watchList)
	if err != nil {
		t.Fatalf("PopulateConfigs returned error: %v", err)
	}

	wantEvents := []string{string(broker.Add), string(broker.Update), string(broker.Delete)}
	sawPipeline := false
	for key, pipelines := range meshsyncConfig.Pipelines {
		for _, p := range pipelines {
			sawPipeline = true
			if !reflect.DeepEqual(p.Events, wantEvents) {
				t.Errorf("blacklist pipeline %q in %q has Events %v, want %v", p.Name, key, p.Events, wantEvents)
			}
			// Guard against a regression to the old, never-matching literals.
			for _, bad := range []string{"ADD", "UPDATE", "DELETE"} {
				if slices.Contains(p.Events, bad) {
					t.Errorf("blacklist pipeline %q uses non-broker event %q: %v", p.Name, bad, p.Events)
				}
			}
		}
	}
	if !sawPipeline {
		t.Fatal("expected blacklist config to produce pipelines, got none")
	}
}

// TestDefaultPipelinesCarryDefaultEvents verifies the init() backfill: the
// default pipeline templates are seeded directly as runtime config when no CRD
// config is available (e.g. a CRD read error), so every template must carry a
// non-empty, broker-matching event set or discovery would silently drop
// everything on that fallback path.
func TestDefaultPipelinesCarryDefaultEvents(t *testing.T) {
	sawPipeline := false
	for key, pipelines := range Pipelines {
		for _, p := range pipelines {
			sawPipeline = true
			if len(p.Events) == 0 {
				t.Errorf("default pipeline %q in %q has empty Events", p.Name, key)
				continue
			}
			if !reflect.DeepEqual(p.Events, DefaultEvents) {
				t.Errorf("default pipeline %q in %q has Events %v, want %v", p.Name, key, p.Events, DefaultEvents)
			}
		}
	}
	if !sawPipeline {
		t.Fatal("expected default Pipelines to be non-empty")
	}
}

const testCustomCRD = "widgets.v1.example.com"

func pipelineByName(pipelines PipelineConfigs, name string) (PipelineConfig, bool) {
	for _, p := range pipelines {
		if p.Name == name {
			return p, true
		}
	}
	return PipelineConfig{}, false
}

func countPipelinesNamed(pipelines PipelineConfigs, name string) int {
	n := 0
	for _, p := range pipelines {
		if p.Name == name {
			n++
		}
	}
	return n
}

func assertPipelineMatches(t *testing.T, pipelines PipelineConfigs, name string, wantEvents []string) {
	t.Helper()
	p, ok := pipelineByName(pipelines, name)
	if !ok {
		t.Fatalf("pipeline %s missing from %+v", name, pipelines)
	}
	if p.PublishTo != DefaultPublishingSubject {
		t.Fatalf("pipeline %s PublishTo = %q, want %q", name, p.PublishTo, DefaultPublishingSubject)
	}
	if !reflect.DeepEqual(p.Events, wantEvents) {
		t.Fatalf("pipeline %s Events = %v, want %v", name, p.Events, wantEvents)
	}
}

// TestWhiteListIncludesCustomCRDs verifies that custom CRDs absent from
// default_config.go are kept under GlobalResourceKey, trimmed, deduplicated, and
// guarded against malformed resource names.
func TestWhiteListIncludesCustomCRDs(t *testing.T) {
	const trimmedCRD = "certificates.v1.cert-manager.io"

	var invalidEntries []string
	prevReporter := invalidWhitelistReporter
	invalidWhitelistReporter = func(raw string) {
		invalidEntries = append(invalidEntries, raw)
	}
	t.Cleanup(func() { invalidWhitelistReporter = prevReporter })

	cfg, err := PopulateConfigsFromMap(map[string]string{
		testWhitelistKey: `[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"widgets.v1.example.com","Events":["ADDED"]},{"Resource":"widgets.v1.example.com","Events":["DELETED"]},{"Resource":" certificates.v1.cert-manager.io ","Events":["MODIFIED"]},{"Resource":"not-a-gvr"},{"Resource":"bad..group"},{"Resource":""}]`,
	})
	if err != nil {
		t.Fatalf("PopulateConfigsFromMap returned unexpected error: %v", err)
	}

	if len(cfg.Pipelines[LocalResourceKey]) != 1 {
		t.Fatalf("local pipelines = %+v, want 1 entry", cfg.Pipelines[LocalResourceKey])
	}
	assertPipelineMatches(t, cfg.Pipelines[LocalResourceKey], testPodsPipeline, []string{string(broker.Add), string(broker.Delete)})

	globals := cfg.Pipelines[GlobalResourceKey]
	if len(globals) != 2 || countPipelinesNamed(globals, testCustomCRD) != 1 {
		t.Fatalf("global pipelines = %+v, want 2 deduplicated custom CRD entries", globals)
	}
	assertPipelineMatches(t, globals, testCustomCRD, []string{string(broker.Add), string(broker.Delete)})
	assertPipelineMatches(t, globals, trimmedCRD, []string{string(broker.Update), string(broker.Add), string(broker.Delete)})

	if !reflect.DeepEqual(invalidEntries, []string{"not-a-gvr", "bad..group", ""}) {
		t.Fatalf("reported invalid whitelist entries = %v, want [not-a-gvr bad..group ]", invalidEntries)
	}
}

// TestWhiteListUnknownEvents verifies that mistyped and empty event names are
// reported, and that spaces around a valid name are ignored.
func TestWhiteListUnknownEvents(t *testing.T) {
	cfg, err := PopulateConfigsFromMap(map[string]string{
		testWhitelistKey: `[{"Resource":"pods.v1.","Events":["ADD"," MODIFIED ","deleted",""]},{"Resource":"widgets.v1.example.com","Events":[" ADDED "]},{"Resource":"services.v1."}]`,
	})
	if err != nil {
		t.Fatalf("PopulateConfigsFromMap returned unexpected error: %v", err)
	}

	warnings := UnknownEventWarnings(cfg)
	want := []string{`event "ADD"`, `event "deleted"`, `event ""`}
	if len(warnings) != len(want) {
		t.Fatalf("warnings = %v, want %d", warnings, len(want))
	}
	for i, fragment := range want {
		if !strings.Contains(warnings[i], fragment) {
			t.Fatalf("warnings[%d] = %q, want it to contain %q", i, warnings[i], fragment)
		}
	}
	assertPipelineMatches(t, cfg.Pipelines[LocalResourceKey], testPodsPipeline, []string{"ADD", "MODIFIED", "deleted", "", string(broker.Add), string(broker.Delete)})
	assertPipelineMatches(t, cfg.Pipelines[GlobalResourceKey], testCustomCRD, []string{string(broker.Add), string(broker.Delete)})
}

// TestLocalMeshsyncConfigIncludesOperatorCRDs verifies GetMeshsyncCRDConfigsLocal
// retains the Grafana and Prometheus CRDs listed in LocalMeshsyncConfig.
func TestLocalMeshsyncConfigIncludesOperatorCRDs(t *testing.T) {
	localCfg, err := GetMeshsyncCRDConfigsLocal()
	if err != nil {
		t.Fatalf("GetMeshsyncCRDConfigsLocal returned unexpected error: %v", err)
	}
	for _, crd := range []string{
		"grafanas.v1beta1.grafana.integreatly.org",
		"prometheuses.v1.monitoring.coreos.com",
	} {
		assertPipelineMatches(t, localCfg.Pipelines[GlobalResourceKey], crd, DefaultEvents)
	}
}

// TestWhiteListEmptyEventsFallBackToDefaultEvents checks that whitelist entries
// omitting Events or providing an empty slice inherit DefaultEvents (like
// blacklist entries), while an explicit list without MODIFIED
// still leaves changes out.
func TestWhiteListEmptyEventsFallBackToDefaultEvents(t *testing.T) {
	const servicesPipeline = "services.v1."

	cfg, err := PopulateConfigsFromMap(map[string]string{
		testWhitelistKey: `[{"Resource":"pods.v1."},{"Resource":"namespaces.v1.","Events":[]},{"Resource":"widgets.v1.example.com"},{"Resource":"services.v1.","Events":["ADDED"]}]`,
	})
	if err != nil {
		t.Fatalf("PopulateConfigsFromMap returned unexpected error: %v", err)
	}

	expectedDefaults := []struct {
		bucket string
		name   string
	}{
		{bucket: LocalResourceKey, name: testPodsPipeline},
		{bucket: GlobalResourceKey, name: testNamespacesPipeline},
		{bucket: GlobalResourceKey, name: testCustomCRD},
	}
	for _, tc := range expectedDefaults {
		assertPipelineMatches(t, cfg.Pipelines[tc.bucket], tc.name, DefaultEvents)
	}

	assertPipelineMatches(t, cfg.Pipelines[LocalResourceKey], servicesPipeline, []string{string(broker.Add), string(broker.Delete)})

	var nilCfg *MeshsyncConfig
	if got := nilCfg.PipelineEventsFor(testCustomCRD); !reflect.DeepEqual(got, DefaultEvents) {
		t.Fatalf("nilCfg.PipelineEventsFor = %v, want %v", got, DefaultEvents)
	}
}

// TestWhiteListEventsDoNotAliasBackingSlices ensures modifying or appending to
// Events on resolved pipeline configs cannot mutate DefaultEvents or the source
// MeshsyncConfig whitelist slice.
func TestWhiteListEventsDoNotAliasBackingSlices(t *testing.T) {
	const mutated = "MUTATED"
	const extra = "EXTRA"
	defaultSnapshot := slices.Clone(DefaultEvents)

	explicit := make([]string, 1, 4)
	explicit[0] = string(broker.Add)
	cfg := &MeshsyncConfig{
		WhiteList: []ResourceConfig{
			{Resource: testCustomCRD},
			{Resource: testPodsPipeline, Events: explicit},
		},
	}
	populatePipelinesFromWhiteList(cfg)

	fallbackEvents := cfg.PipelineEventsFor(testCustomCRD)
	fallbackEvents[0] = mutated
	fallbackEvents = append(fallbackEvents, extra)
	cfg.Pipelines[GlobalResourceKey][0].Events[0] = mutated

	var nilCfg *MeshsyncConfig
	nilCfgEvents := nilCfg.PipelineEventsFor("missing.v1.example.com")
	nilCfgEvents[0] = mutated

	if fallbackEvents[len(DefaultEvents)] != extra || !reflect.DeepEqual(DefaultEvents, defaultSnapshot) {
		t.Fatalf("DefaultEvents mutated to %v (fallback=%v), want %v", DefaultEvents, fallbackEvents, defaultSnapshot)
	}

	podEvents := cfg.PipelineEventsFor(testPodsPipeline)
	podEvents[0] = mutated
	podEvents = append(podEvents, extra)
	cfg.Pipelines[LocalResourceKey][0].Events[0] = mutated

	if got := explicit[:2]; podEvents[len(podEvents)-1] != extra || got[0] != string(broker.Add) || got[1] != "" {
		t.Fatalf("source whitelist Events backing array mutated: got=%v podEvents=%v", got, podEvents)
	}
}

// TestDefaultPipelinesNameResources verifies that every default entry is a
// <plural>.<version>.<group> name. An entry that doesn't parse ends the
// discovery pipeline before any informer starts, so nothing is discovered when
// a blacklist is set or the watch-list can't be used. An entry without a
// resource or a version parses, but can never be listed.
func TestDefaultPipelinesNameResources(t *testing.T) {
	for key, pipelines := range Pipelines {
		for _, p := range pipelines {
			if gvr, _ := schema.ParseResourceArg(p.Name); gvr == nil || gvr.Resource == "" || gvr.Version == "" {
				t.Errorf("default pipeline %q in %q is not a <plural>.<version>.<group> name", p.Name, key)
			}
		}
	}
}

// TestBlackListTrimsEntriesAndClonesDefaultEvents verifies that blacklist
// matching ignores surrounding whitespace (matching whitelist handling) and
// that each resolved pipeline config gets its own clone of DefaultEvents.
func TestBlackListTrimsEntriesAndClonesDefaultEvents(t *testing.T) {
	defaultSnapshot := slices.Clone(DefaultEvents)

	cfg, err := PopulateConfigsFromMap(map[string]string{
		testBlacklistKey: `[" namespaces.v1. ", "  pods.v1.  "]`,
	})
	if err != nil {
		t.Fatalf("PopulateConfigsFromMap returned unexpected error: %v", err)
	}

	if _, found := pipelineByName(cfg.Pipelines[GlobalResourceKey], testNamespacesPipeline); found {
		t.Fatalf("trimmed blacklist entry failed to exclude %s", testNamespacesPipeline)
	}
	if _, found := pipelineByName(cfg.Pipelines[LocalResourceKey], testPodsPipeline); found {
		t.Fatalf("trimmed blacklist entry failed to exclude %s", testPodsPipeline)
	}

	if len(cfg.Pipelines[LocalResourceKey]) < 2 {
		t.Fatal("expected at least two remaining local pipelines after blacklist filtering")
	}
	cfg.Pipelines[LocalResourceKey][0].Events[0] = "MUTATED"
	if !reflect.DeepEqual(DefaultEvents, defaultSnapshot) {
		t.Fatalf("DefaultEvents mutated to %v, want %v", DefaultEvents, defaultSnapshot)
	}
	if !reflect.DeepEqual(cfg.Pipelines[LocalResourceKey][1].Events, defaultSnapshot) {
		t.Fatalf("second pipeline Events mutated to %v, want %v", cfg.Pipelines[LocalResourceKey][1].Events, defaultSnapshot)
	}
}

func TestGetMeshsyncCRDNilClient(t *testing.T) {
	var typedNil *dynamicfake.FakeDynamicClient
	for _, tc := range []struct {
		name    string
		client  *dynamicfake.FakeDynamicClient
		untyped bool
	}{
		{name: "untyped nil", untyped: true},
		{name: "typed nil", client: typedNil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			var crd interface{}
			if tc.untyped {
				crd, err = GetMeshsyncCRD(context.Background(), nil)
			} else {
				crd, err = GetMeshsyncCRD(context.Background(), tc.client)
			}
			if crd != (*unstructured.Unstructured)(nil) {
				t.Fatalf("expected nil CRD, got %v", crd)
			}
			if got := meshkiterrors.GetCode(err); got != ErrNilDynamicClientCode {
				t.Fatalf("error code = %q, want %q (err=%v)", got, ErrNilDynamicClientCode, err)
			}
		})
	}
}

func TestWatchMeshsyncCRNilClientAndContext(t *testing.T) {
	var typedNil *dynamicfake.FakeDynamicClient
	for _, tc := range []struct {
		name    string
		client  *dynamicfake.FakeDynamicClient
		untyped bool
	}{
		{name: "untyped nil", untyped: true},
		{name: "typed nil", client: typedNil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			var w interface{}
			if tc.untyped {
				w, err = WatchMeshsyncCR(context.Background(), nil)
			} else {
				w, err = WatchMeshsyncCR(context.Background(), tc.client)
			}
			if w != nil {
				t.Fatalf("expected nil watcher, got %v", w)
			}
			if got := meshkiterrors.GetCode(err); got != ErrNilDynamicClientCode {
				t.Fatalf("error code = %q, want %q (err=%v)", got, ErrNilDynamicClientCode, err)
			}
		})
	}

	t.Run("nil context falls back to background", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		w, err := WatchMeshsyncCR(nil, client) //nolint:staticcheck // intentionally testing nil ctx guard
		if err != nil {
			t.Fatalf("unexpected error with nil ctx and valid client: %v", err)
		}
		if w == nil {
			t.Fatal("expected non-nil watcher")
		}
		w.Stop()
	})
}
