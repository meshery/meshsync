package config

// test for empty blacklist/whitelist
import (
	"reflect"
	"testing"

	"github.com/meshery/meshkit/broker"
	"golang.org/x/exp/slices"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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

// TestWhiteListIncludesCustomAndLocalCRDs verifies that custom CRDs absent from
// default_config.go (including LocalMeshsyncConfig's operator CRDs) are kept
// under GlobalResourceKey rather than silently dropped, deduplicated, and guarded
// against malformed resource names.
func TestWhiteListIncludesCustomAndLocalCRDs(t *testing.T) {
	const trimmedCRD = "certificates.v1.cert-manager.io"

	cfg, err := PopulateConfigsFromMap(map[string]string{
		testWhitelistKey: `[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"widgets.v1.example.com","Events":["ADDED"]},{"Resource":"widgets.v1.example.com","Events":["DELETED"]},{"Resource":" certificates.v1.cert-manager.io ","Events":["MODIFIED"]},{"Resource":"not-a-gvr"},{"Resource":"bad..group"},{"Resource":""}]`,
	})
	if err != nil {
		t.Fatalf("PopulateConfigsFromMap returned unexpected error: %v", err)
	}

	if got := len(cfg.Pipelines[LocalResourceKey]); got != 1 || cfg.Pipelines[LocalResourceKey][0].Name != testPodsPipeline {
		t.Fatalf("local pipelines = %+v, want single %s entry", cfg.Pipelines[LocalResourceKey], testPodsPipeline)
	}

	globals := cfg.Pipelines[GlobalResourceKey]
	if len(globals) != 2 {
		t.Fatalf("global pipelines = %+v, want 2 custom CRD entries", globals)
	}
	if got := countPipelinesNamed(globals, testCustomCRD); got != 1 {
		t.Fatalf("duplicate entries registered for %s: count=%d", testCustomCRD, got)
	}
	widget, ok := pipelineByName(globals, testCustomCRD)
	if !ok {
		t.Fatalf("custom CRD %s missing from global pipelines", testCustomCRD)
	}
	if widget.PublishTo != DefaultPublishingSubject || !reflect.DeepEqual(widget.Events, []string{string(broker.Add)}) {
		t.Fatalf("custom CRD pipeline = %+v, want PublishTo=%q Events=[ADDED]", widget, DefaultPublishingSubject)
	}
	if cert, ok := pipelineByName(globals, trimmedCRD); !ok || cert.PublishTo != DefaultPublishingSubject {
		t.Fatalf("trimmed CRD %s missing or invalid in global pipelines: %+v", trimmedCRD, globals)
	}

	localCfg, err := GetMeshsyncCRDConfigsLocal()
	if err != nil {
		t.Fatalf("GetMeshsyncCRDConfigsLocal returned unexpected error: %v", err)
	}
	for _, crd := range []string{
		"grafanas.v1beta1.grafana.integreatly.org",
		"prometheuses.v1.monitoring.coreos.com",
	} {
		p, found := pipelineByName(localCfg.Pipelines[GlobalResourceKey], crd)
		if !found {
			t.Errorf("GetMeshsyncCRDConfigsLocal dropped %s", crd)
			continue
		}
		if p.PublishTo != DefaultPublishingSubject || len(p.Events) == 0 {
			t.Errorf("local CRD %s has invalid pipeline config: %+v", crd, p)
		}
	}
}

// TestWhiteListEmptyEventsFallBackToDefaultEvents checks that whitelist entries
// omitting Events or providing an empty slice inherit DefaultEvents (like
// blacklist entries), while explicit non-empty Events remain untouched.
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
		p, ok := pipelineByName(cfg.Pipelines[tc.bucket], tc.name)
		if !ok {
			t.Fatalf("pipeline %s missing from bucket %s", tc.name, tc.bucket)
		}
		if !reflect.DeepEqual(p.Events, DefaultEvents) {
			t.Errorf("pipeline %s Events = %v, want DefaultEvents %v", tc.name, p.Events, DefaultEvents)
		}
	}

	svc, ok := pipelineByName(cfg.Pipelines[LocalResourceKey], servicesPipeline)
	if !ok {
		t.Fatalf("%s missing from local pipelines", servicesPipeline)
	}
	if !reflect.DeepEqual(svc.Events, []string{string(broker.Add)}) {
		t.Errorf("%s Events = %v, want [ADDED]", servicesPipeline, svc.Events)
	}
}
