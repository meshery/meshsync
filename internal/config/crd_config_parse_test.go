package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/meshery/meshkit/broker"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	testWatchListKey       = "watch-list"
	testWhitelistKey       = "whitelist"
	testBlacklistKey       = "blacklist"
	testSpecKey            = "spec"
	testTierConfigField    = "tierConfig"
	testDataKey            = "data"
	testNamespacesPipeline = "namespaces.v1."
	testPodsPipeline       = "pods.v1."
)

// meshsyncCR builds a MeshSync custom resource whose spec.watch-list carries
// the given whitelist and blacklist JSON strings, as the operator stores them.
func meshsyncCR(whitelist, blacklist string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "meshery.io/v1alpha1",
		"kind":       "MeshSync",
		"metadata":   map[string]interface{}{"name": "meshery-meshsync", "namespace": "meshery"},
		"spec": map[string]interface{}{
			testWatchListKey: map[string]interface{}{
				testDataKey: map[string]interface{}{
					testWhitelistKey: whitelist,
					testBlacklistKey: blacklist,
				},
			},
		},
	}}
}

func pipelineNames(cfg *MeshsyncConfig) map[string]bool {
	names := make(map[string]bool)
	for _, pipelines := range cfg.Pipelines {
		for _, p := range pipelines {
			names[p.Name] = true
		}
	}
	return names
}

func TestParseMeshsyncCR(t *testing.T) {
	tests := []struct {
		name      string
		cr        *unstructured.Unstructured
		wantErr   bool
		wantNames []string
	}{
		{
			name:      "whitelist",
			cr:        meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"namespaces.v1.","Events":["ADDED"]}]`, ""),
			wantNames: []string{testPodsPipeline, testNamespacesPipeline},
		},
		{
			name:      "whitelist with whitespace-only blacklist",
			cr:        meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]}]`, "   "),
			wantNames: []string{testPodsPipeline},
		},
		{
			name:    "malformed whitelist json",
			cr:      meshsyncCR(`[{"Resource":`, ""),
			wantErr: true,
		},
		{
			name:    "whitelist and blacklist both set",
			cr:      meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]}]`, `["secrets.v1."]`),
			wantErr: true,
		},
		{
			name:    "nil custom resource",
			cr:      nil,
			wantErr: true,
		},
		{
			name: "non-map spec returns error",
			cr: &unstructured.Unstructured{Object: map[string]interface{}{
				testSpecKey: "invalid-spec",
			}},
			wantErr: true,
		},
		{
			name:    "explicit empty whitelist json returns error",
			cr:      meshsyncCR(`[]`, ""),
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseMeshsyncCR(tc.cr)
			if tc.wantErr {
				require.Error(t, err)
				assert.Equal(t, ErrInitConfigCode, meshkiterrors.GetCode(err))
				return
			}
			require.NoError(t, err)
			names := pipelineNames(cfg)
			if len(names) != len(tc.wantNames) {
				t.Errorf("got pipelines %v, want %v", names, tc.wantNames)
			}
			for _, want := range tc.wantNames {
				if !names[want] {
					t.Errorf("pipeline %q missing from %v", want, names)
				}
			}
		})
	}
}

// TestParseMeshsyncCR_DefaultFallbackWhenWatchListAbsentOrEmpty verifies that
// older or minimal MeshSync CRs without a populated spec.watch-list fall back
// cleanly to GetMeshsyncCRDConfigsLocal instead of returning an error.
func TestParseMeshsyncCR_DefaultFallbackWhenWatchListAbsentOrEmpty(t *testing.T) {
	localCfg, err := GetMeshsyncCRDConfigsLocal()
	require.NoError(t, err)
	wantNames := make([]string, 0, len(pipelineNames(localCfg)))
	for n := range pipelineNames(localCfg) {
		wantNames = append(wantNames, n)
	}
	slices.Sort(wantNames)

	cases := []struct {
		name string
		cr   *unstructured.Unstructured
	}{
		{
			name: "missing spec",
			cr:   &unstructured.Unstructured{Object: map[string]interface{}{}},
		},
		{
			name: "missing watch-list",
			cr: &unstructured.Unstructured{Object: map[string]interface{}{
				testSpecKey: map[string]interface{}{},
			}},
		},
		{
			name: "nil watch-list",
			cr: &unstructured.Unstructured{Object: map[string]interface{}{
				testSpecKey: map[string]interface{}{testWatchListKey: nil},
			}},
		},
		{
			name: "empty watch-list data",
			cr:   meshsyncCR("", ""),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, parseErr := ParseMeshsyncCR(tc.cr)
			require.NoError(t, parseErr)
			gotNames := make([]string, 0, len(pipelineNames(cfg)))
			for n := range pipelineNames(cfg) {
				gotNames = append(gotNames, n)
			}
			slices.Sort(gotNames)
			assert.Equal(t, wantNames, gotNames)
		})
	}
}

// TestParseMeshsyncCR_PreservesTierConfigWithBlankLists verifies that a
// MeshSync CR carrying only tier-config (with blank/omitted whitelist and
// blacklist) falls back to LocalMeshsyncConfig for pipelines without discarding
// Discovery.
func TestParseMeshsyncCR_PreservesTierConfigWithBlankLists(t *testing.T) {
	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "meshery.io/v1alpha1",
		"kind":       "MeshSync",
		"metadata":   map[string]interface{}{"name": "meshery-meshsync", "namespace": "meshery"},
		testSpecKey: map[string]interface{}{
			testWatchListKey: map[string]interface{}{
				testDataKey: map[string]interface{}{
					TierConfigKey: `{"mode":"tiered","disabledInfra":["istio"]}`,
				},
			},
		},
	}}

	cfg, err := ParseMeshsyncCR(cr)
	require.NoError(t, err)
	require.NotNil(t, cfg.Discovery)
	assert.Equal(t, DiscoveryModeTiered, cfg.Discovery.Mode)
	assert.Equal(t, []string{"istio"}, cfg.Discovery.DisabledInfra)
	assert.NotEmpty(t, cfg.Pipelines)
}

func TestParseMeshsyncCR_MalformedTierConfigWithBlankListsIsNonFatal(t *testing.T) {
	var reported []error
	prev := tierConfigErrorReporter
	tierConfigErrorReporter = func(err error) { reported = append(reported, err) }
	t.Cleanup(func() { tierConfigErrorReporter = prev })

	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		testSpecKey: map[string]interface{}{
			testWatchListKey: map[string]interface{}{
				testDataKey: map[string]interface{}{
					TierConfigKey: `{"mode":"bogus"}`,
				},
			},
		},
	}}

	cfg, err := ParseMeshsyncCR(cr)
	require.NoError(t, err)
	assert.Nil(t, cfg.Discovery)
	assert.NotEmpty(t, cfg.Pipelines)
	require.Len(t, reported, 1)
	assert.Equal(t, ErrInvalidTierConfigCode, meshkiterrors.GetCode(reported[0]))
}

// TestParseMeshsyncCR_TypedTierConfig verifies that spec.tierConfig, the typed
// field of the MeshSync CRD, sets Discovery with the same rules as the
// tier-config key of spec.watch-list.data, and wins over that key.
func TestParseMeshsyncCR_TypedTierConfig(t *testing.T) {
	watchList := func(data map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{testDataKey: data}
	}
	typedTierConfig := map[string]interface{}{
		"mode":          "tiered",
		"enabledInfra":  []interface{}{testInfraIstio, " prometheus-operator "},
		"disabledInfra": []interface{}{testInfraLinkerd},
	}
	wantTyped := &DiscoveryConfig{
		Mode:          DiscoveryModeTiered,
		EnabledInfra:  []string{testInfraIstio, "prometheus-operator"},
		DisabledInfra: []string{testInfraLinkerd},
	}

	tests := []struct {
		name          string
		spec          map[string]interface{}
		wantDiscovery *DiscoveryConfig
		wantReported  int
	}{
		{
			name:          "without watch-list",
			spec:          map[string]interface{}{testTierConfigField: typedTierConfig},
			wantDiscovery: wantTyped,
		},
		{
			name: "watch-list without data",
			spec: map[string]interface{}{
				testWatchListKey:    map[string]interface{}{},
				testTierConfigField: typedTierConfig,
			},
			wantDiscovery: wantTyped,
		},
		{
			name: "with a whitelist",
			spec: map[string]interface{}{
				testWatchListKey:    watchList(map[string]interface{}{testWhitelistKey: testTierWhitelist}),
				testTierConfigField: typedTierConfig,
			},
			wantDiscovery: wantTyped,
		},
		{
			name: "wins over the tier-config key",
			spec: map[string]interface{}{
				testWatchListKey: watchList(map[string]interface{}{
					testWhitelistKey: testTierWhitelist,
					TierConfigKey:    `{"mode":"whitelist-blacklist"}`,
				}),
				testTierConfigField: typedTierConfig,
			},
			wantDiscovery: wantTyped,
		},
		{
			name:          "empty object defaults to tiered",
			spec:          map[string]interface{}{testTierConfigField: map[string]interface{}{}},
			wantDiscovery: &DiscoveryConfig{Mode: DiscoveryModeTiered},
		},
		{
			name: "null keeps the tier-config key",
			spec: map[string]interface{}{
				testWatchListKey:    watchList(map[string]interface{}{TierConfigKey: `{"disabledInfra":["istio"]}`}),
				testTierConfigField: nil,
			},
			wantDiscovery: &DiscoveryConfig{Mode: DiscoveryModeTiered, DisabledInfra: []string{testInfraIstio}},
		},
		{
			name: "unsupported mode is reported and does not use the tier-config key",
			spec: map[string]interface{}{
				testWatchListKey:    watchList(map[string]interface{}{TierConfigKey: `{"mode":"tiered"}`}),
				testTierConfigField: map[string]interface{}{"mode": "bogus"},
			},
			wantReported: 1,
		},
		{
			name:         "non-object value is reported",
			spec:         map[string]interface{}{testTierConfigField: "tiered"},
			wantReported: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var reported []error
			prev := tierConfigErrorReporter
			tierConfigErrorReporter = func(err error) { reported = append(reported, err) }
			t.Cleanup(func() { tierConfigErrorReporter = prev })

			cfg, err := ParseMeshsyncCR(&unstructured.Unstructured{Object: map[string]interface{}{testSpecKey: tt.spec}})
			require.NoError(t, err)
			assert.Equal(t, tt.wantDiscovery, cfg.Discovery)
			assert.NotEmpty(t, cfg.Pipelines)
			require.Len(t, reported, tt.wantReported)
			for _, reportedErr := range reported {
				assert.Equal(t, ErrInvalidTierConfigCode, meshkiterrors.GetCode(reportedErr))
			}
		})
	}
}

// TestParseMeshsyncCR_ErrorDetailsAndNoDoubleWrap verifies that malformed or
// conflicting watch-list configs surface the underlying cause in
// LongDescription under ErrInitConfigCode without double-wrapping.
func TestParseMeshsyncCR_ErrorDetailsAndNoDoubleWrap(t *testing.T) {
	cases := []struct {
		name         string
		cr           *unstructured.Unstructured
		wantLongPart string
	}{
		{
			name:         "malformed json reports parse error in long description",
			cr:           meshsyncCR(`[{"Resource":`, ""),
			wantLongPart: "unexpected end of JSON input",
		},
		{
			name:         "conflicting lists report conflict details",
			cr:           meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]}]`, `["secrets.v1."]`),
			wantLongPart: "Conflicting MeshSync watch-list configuration",
		},
		{
			name:         "explicit empty whitelist reports empty watch-list details",
			cr:           meshsyncCR(`[]`, ""),
			wantLongPart: "Empty MeshSync watch-list configuration",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseMeshsyncCR(tc.cr)
			require.Error(t, err)
			assert.Equal(t, ErrInitConfigCode, meshkiterrors.GetCode(err))

			var mErr *meshkiterrors.Error
			require.ErrorAs(t, err, &mErr)
			assert.Equal(t, []string{"Error while initializing MeshSync configuration"}, mErr.ShortDescription)
			assert.Equal(t, 1, strings.Count(err.Error(), "Error while initializing MeshSync configuration"), "ErrInitConfig must not be double-wrapped")
			assert.Contains(t, strings.Join(mErr.LongDescription, " "), tc.wantLongPart)
		})
	}
}

// TestParseMeshsyncCRWidensWhitelist checks the reload path's assumption that
// every parse filters from the full default pipeline template: after a narrow
// whitelist, a wider one must still get the kinds the first one left out.
func TestParseMeshsyncCRWidensWhitelist(t *testing.T) {
	narrow, err := ParseMeshsyncCR(meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]}]`, ""))
	if err != nil {
		t.Fatalf("narrow: %v", err)
	}
	if got := len(pipelineNames(narrow)); got != 1 {
		t.Fatalf("narrow whitelist gave %d pipelines, want 1", got)
	}

	wide, err := ParseMeshsyncCR(meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"configmaps.v1.","Events":["ADDED"]}]`, ""))
	if err != nil {
		t.Fatalf("wide: %v", err)
	}
	if names := pipelineNames(wide); !names["configmaps.v1."] || !names[testPodsPipeline] {
		t.Errorf("wide whitelist gave %v, want pods.v1. and configmaps.v1.", names)
	}
}

func TestSameWatchList(t *testing.T) {
	const testSecretsPipeline = "secrets.v1."
	pods := []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Add)}}}
	podsModified := []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Update)}}}

	tests := []struct {
		name string
		a, b *MeshsyncConfig
		want bool
	}{
		{"both nil", nil, nil, true},
		{"one nil", &MeshsyncConfig{}, nil, false},
		{"same whitelist", &MeshsyncConfig{WhiteList: pods}, &MeshsyncConfig{WhiteList: pods}, true},
		{"whitelist events differ", &MeshsyncConfig{WhiteList: pods}, &MeshsyncConfig{WhiteList: podsModified}, false},
		{"same blacklist", &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, true},
		{"blacklist order and whitespace ignored", &MeshsyncConfig{BlackList: []string{testSecretsPipeline, testPodsPipeline}}, &MeshsyncConfig{BlackList: []string{" " + testPodsPipeline + " ", testSecretsPipeline}}, true},
		{"blacklist duplicates ignored", &MeshsyncConfig{BlackList: []string{testSecretsPipeline, testSecretsPipeline}}, &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, true},
		{"whitelist order and events order ignored", &MeshsyncConfig{
			WhiteList: []ResourceConfig{
				{Resource: testPodsPipeline, Events: []string{string(broker.Add), string(broker.Update)}},
				{Resource: testSecretsPipeline, Events: []string{string(broker.Delete)}},
			},
		}, &MeshsyncConfig{
			WhiteList: []ResourceConfig{
				{Resource: " " + testSecretsPipeline + " ", Events: []string{string(broker.Delete)}},
				{Resource: testPodsPipeline, Events: []string{string(broker.Update), string(broker.Add)}},
			},
		}, true},
		{"whitelist first duplicate wins", &MeshsyncConfig{
			WhiteList: []ResourceConfig{
				{Resource: testPodsPipeline, Events: []string{string(broker.Add)}},
				{Resource: testPodsPipeline, Events: []string{string(broker.Delete)}},
			},
		}, &MeshsyncConfig{
			WhiteList: []ResourceConfig{
				{Resource: testPodsPipeline, Events: []string{string(broker.Add)}},
			},
		}, true},
		{"whitelist events still exact without trim", &MeshsyncConfig{
			WhiteList: []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Add)}}},
		}, &MeshsyncConfig{
			WhiteList: []ResourceConfig{{Resource: testPodsPipeline, Events: []string{" " + string(broker.Add) + " "}}},
		}, false},
		{"blacklist differs", &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, &MeshsyncConfig{BlackList: []string{testPodsPipeline}}, false},
		{"whitelist to blacklist", &MeshsyncConfig{WhiteList: pods}, &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameWatchList(tc.a, tc.b); got != tc.want {
				t.Errorf("SameWatchList() = %v, want %v", got, tc.want)
			}
		})
	}
}
