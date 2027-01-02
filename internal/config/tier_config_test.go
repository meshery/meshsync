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

package config

import (
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	testTierWhitelist         = `[{"Resource":"pods.v1.","Events":["ADDED"]}]`
	testDepthWhitelist        = `[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"services.v1.","Events":["ADDED"]},{"Resource":"configmaps.v1.","Events":["ADDED"]},{"Resource":"secrets.v1.","Events":["ADDED"]},{"Resource":"replicasets.v1.apps","Events":["ADDED"]},{"Resource":"widgets.v1.example.com","Events":["ADDED"]}]`
	testShallowConfigMapsTier = `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow"}}`
	testConfigMapsPipeline    = "configmaps.v1."
	testSecretsPipeline       = "secrets.v1."
	testReplicaSetPipeline    = "replicasets.v1.apps"
	testServicesPipeline      = "services.v1."
	testCustomCRDPipeline     = "widgets.v1.example.com"
	testInfraIstio            = "istio"
	testInfraLinkerd          = "linkerd"
)

// TestPopulateConfigsFromMap_TierConfig verifies parsing of the optional
// tier-config key alongside whitelist/blacklist configs, including default mode
// and legacy fallback when tier-config is absent or blank.
func TestPopulateConfigsFromMap_TierConfig(t *testing.T) {
	cases := []struct {
		name          string
		tierConfig    string
		wantDiscovery *DiscoveryConfig
	}{
		{
			name:          "absent tier-config leaves Discovery nil",
			tierConfig:    "",
			wantDiscovery: nil,
		},
		{
			name:          "blank tier-config leaves Discovery nil",
			tierConfig:    "   ",
			wantDiscovery: nil,
		},
		{
			name:       "explicit tiered mode with enabled and disabled infra",
			tierConfig: `{"mode":"tiered","enabledInfra":["istio","linkerd"],"disabledInfra":["linkerd"]}`,
			wantDiscovery: &DiscoveryConfig{
				Mode:          DiscoveryModeTiered,
				EnabledInfra:  []string{testInfraIstio, testInfraLinkerd},
				DisabledInfra: []string{testInfraLinkerd},
			},
		},
		{
			name:       "omitted mode defaults to tiered",
			tierConfig: `{"enabledInfra":["istio"]}`,
			wantDiscovery: &DiscoveryConfig{
				Mode:         DiscoveryModeTiered,
				EnabledInfra: []string{testInfraIstio},
			},
		},
		{
			name:       "empty object defaults to tiered",
			tierConfig: `{}`,
			wantDiscovery: &DiscoveryConfig{
				Mode: DiscoveryModeTiered,
			},
		},
		{
			name:       "explicit whitelist-blacklist mode",
			tierConfig: `{"mode":"whitelist-blacklist"}`,
			wantDiscovery: &DiscoveryConfig{
				Mode: DiscoveryModeWhitelistBlacklist,
			},
		},
		{
			name:       "padded infra names are trimmed during parsing",
			tierConfig: `{"mode":"tiered","enabledInfra":[" istio "," linkerd "],"disabledInfra":[" linkerd "]}`,
			wantDiscovery: &DiscoveryConfig{
				Mode:          DiscoveryModeTiered,
				EnabledInfra:  []string{testInfraIstio, testInfraLinkerd},
				DisabledInfra: []string{testInfraLinkerd},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]string{
				testWhitelistKey: testTierWhitelist,
			}
			if tc.tierConfig != "" {
				data[TierConfigKey] = tc.tierConfig
			}

			cfg, err := PopulateConfigsFromMap(data)
			require.NoError(t, err)
			assert.Equal(t, tc.wantDiscovery, cfg.Discovery)
			assert.Len(t, cfg.Pipelines[LocalResourceKey], 1)
		})
	}
}

// TestPopulateConfigsFromMap_MalformedTierConfigIsNonFatal verifies that a
// malformed tier-config is reported loudly with ErrInvalidTierConfigCode while
// never breaking the existing whitelist/blacklist discovery path.
func TestPopulateConfigsFromMap_MalformedTierConfigIsNonFatal(t *testing.T) {
	cases := []struct {
		name       string
		tierConfig string
	}{
		{name: "invalid json", tierConfig: `{"mode":`},
		{name: "unknown field", tierConfig: `{"disabledInfa":["istio"]}`},
		{name: "trailing data after json object", tierConfig: `{"mode":"tiered"} garbage`},
		{name: "unsupported mode", tierConfig: `{"mode":"unknown"}`},
		{name: "blank enabledInfra entry", tierConfig: `{"enabledInfra":["istio","   "]}`},
		{name: "blank disabledInfra entry", tierConfig: `{"disabledInfra":[""]}`},
		{name: "duplicate enabledInfra entry", tierConfig: `{"enabledInfra":["istio"," istio "]}`},
		{name: "duplicate disabledInfra entry", tierConfig: `{"disabledInfra":["linkerd","linkerd"]}`},
		{name: "null JSON root", tierConfig: "null"},
		{name: "padded null JSON root", tierConfig: "  null  "},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reported []error
			prev := tierConfigErrorReporter
			tierConfigErrorReporter = func(err error) {
				reported = append(reported, err)
			}
			t.Cleanup(func() { tierConfigErrorReporter = prev })

			cfg, err := PopulateConfigsFromMap(map[string]string{
				testWhitelistKey: testTierWhitelist,
				TierConfigKey:    tc.tierConfig,
			})
			require.NoError(t, err, "malformed tier-config must not fail PopulateConfigsFromMap")
			assert.Nil(t, cfg.Discovery, "malformed tier-config must leave Discovery nil")
			assert.Len(t, cfg.Pipelines[LocalResourceKey], 1, "legacy whitelist pipelines must remain intact")
			require.Len(t, reported, 1, "malformed tier-config must be logged loudly")
			assert.Equal(t, ErrInvalidTierConfigCode, meshkiterrors.GetCode(reported[0]))
		})
	}
}

// TestParseMeshsyncCRStrict_RejectsMalformedTierConfig verifies that hot-reload
// parsing rejects malformed tier-config with ErrInvalidTierConfigCode while
// absent/blank tier-config remains valid and clears Discovery.
func TestParseMeshsyncCRStrict_RejectsMalformedTierConfig(t *testing.T) {
	makeCR := func(tierConfig string) *unstructured.Unstructured {
		return &unstructured.Unstructured{
			Object: map[string]any{
				"spec": map[string]any{
					"watch-list": map[string]any{
						"data": map[string]any{
							testWhitelistKey: testTierWhitelist,
							TierConfigKey:    tierConfig,
						},
					},
				},
			},
		}
	}

	cases := []struct {
		name       string
		tierConfig string
	}{
		{name: "invalid json", tierConfig: `{"mode":`},
		{name: "unknown mode", tierConfig: `{"mode":"tierd"}`},
		{name: "duplicate infra name", tierConfig: `{"enabledInfra":["istio"," istio "]}`},
		{name: "trailing data", tierConfig: `{"mode":"tiered"} extra`},
		{name: "null JSON root", tierConfig: "null"},
		{name: "padded null JSON root", tierConfig: "  null  "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseMeshsyncCRStrict(makeCR(tc.tierConfig))
			require.Error(t, err)
			assert.Nil(t, cfg)
			assert.Equal(t, ErrInvalidTierConfigCode, meshkiterrors.GetCode(err))
			assert.NotContains(t, err.Error(), "falling back to legacy")

			// Non-fatal startup path remains unchanged.
			startupCfg, startupErr := ParseMeshsyncCR(makeCR(tc.tierConfig))
			require.NoError(t, startupErr)
			assert.Nil(t, startupCfg.Discovery)
		})
	}

	// Blank tier-config stays valid and resolves to nil Discovery.
	blankCfg, err := ParseMeshsyncCRStrict(makeCR("   "))
	require.NoError(t, err)
	assert.Nil(t, blankCfg.Discovery)
}

// TestDiscoveryConfigIsInfraEnabled covers nil receivers, precedence of
// DisabledInfra over EnabledInfra, explicit allowlists, and mode defaults.
func TestDiscoveryConfigIsInfraEnabled(t *testing.T) {
	cases := []struct {
		name  string
		cfg   *DiscoveryConfig
		infra string
		want  bool
	}{
		{name: "nil config disables Tier-3", cfg: nil, infra: testInfraIstio, want: false},
		{name: "empty infra name returns false", cfg: &DiscoveryConfig{Mode: DiscoveryModeTiered}, infra: "", want: false},
		{name: "tiered mode enables by default", cfg: &DiscoveryConfig{Mode: DiscoveryModeTiered}, infra: testInfraIstio, want: true},
		{name: "whitelist-blacklist mode disables by default", cfg: &DiscoveryConfig{Mode: DiscoveryModeWhitelistBlacklist}, infra: testInfraIstio, want: false},
		{name: "whitelist-blacklist mode ignores enabledInfra", cfg: &DiscoveryConfig{Mode: DiscoveryModeWhitelistBlacklist, EnabledInfra: []string{testInfraIstio}}, infra: testInfraIstio, want: false},
		{name: "enabledInfra acts as allowlist", cfg: &DiscoveryConfig{Mode: DiscoveryModeTiered, EnabledInfra: []string{testInfraIstio}}, infra: testInfraLinkerd, want: false},
		{name: "disabledInfra overrides enabledInfra", cfg: &DiscoveryConfig{Mode: DiscoveryModeTiered, EnabledInfra: []string{testInfraIstio}, DisabledInfra: []string{testInfraIstio}}, infra: testInfraIstio, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.cfg.IsInfraEnabled(tc.infra))
		})
	}
}

// TestSameWatchListComparesDiscoveryConfig verifies that WatchMeshsyncCR
// change detection catches updates to DiscoveryConfig.
func TestSameWatchListComparesDiscoveryConfig(t *testing.T) {
	base := &MeshsyncConfig{BlackList: []string{testPodsPipeline}}
	withTiered := &MeshsyncConfig{
		BlackList: []string{testPodsPipeline},
		Discovery: &DiscoveryConfig{Mode: DiscoveryModeTiered, EnabledInfra: []string{testInfraIstio}},
	}
	withDifferentInfra := &MeshsyncConfig{
		BlackList: []string{testPodsPipeline},
		Discovery: &DiscoveryConfig{Mode: DiscoveryModeTiered, EnabledInfra: []string{testInfraLinkerd}},
	}

	assert.True(t, SameWatchList(withTiered, &MeshsyncConfig{
		BlackList: []string{testPodsPipeline},
		Discovery: &DiscoveryConfig{Mode: DiscoveryModeTiered, EnabledInfra: []string{testInfraIstio}},
	}))
	assert.True(t, SameWatchList(&MeshsyncConfig{
		BlackList: []string{testPodsPipeline},
		Discovery: &DiscoveryConfig{
			Mode:          DiscoveryModeTiered,
			EnabledInfra:  []string{testInfraIstio, testInfraLinkerd},
			DisabledInfra: []string{testInfraLinkerd, testInfraIstio},
		},
	}, &MeshsyncConfig{
		BlackList: []string{testPodsPipeline},
		Discovery: &DiscoveryConfig{
			Mode:          DiscoveryModeTiered,
			EnabledInfra:  []string{" " + testInfraLinkerd + " ", testInfraIstio},
			DisabledInfra: []string{testInfraIstio, testInfraLinkerd},
		},
	}))
	assert.False(t, SameWatchList(base, withTiered))
	assert.False(t, SameWatchList(withTiered, withDifferentInfra))
}

// TestDefaultPipelinesCarryTier1 verifies that init() tags every default
// pipeline entry explicitly as Tier1.
func TestDefaultPipelinesCarryTier1(t *testing.T) {
	for key, pipelines := range Pipelines {
		for _, p := range pipelines {
			assert.Equal(t, Tier1, p.Tier, "default pipeline %q in %q must be tagged Tier1", p.Name, key)
		}
	}
}

// TestDefaultPipelinesUsePluralCRDResource verifies that default_config.go uses
// the plural customresourcedefinitions resource name exposed by Kubernetes API.
func TestDefaultPipelinesUsePluralCRDResource(t *testing.T) {
	const pluralCRD = "customresourcedefinitions.v1.apiextensions.k8s.io"
	const singularCRD = "customresourcedefinition.v1.apiextensions.k8s.io"
	var foundPlural bool
	for key, pipelines := range Pipelines {
		if pipelines.Contains(pluralCRD) {
			foundPlural = true
		}
		assert.False(t, pipelines.Contains(singularCRD), "default pipelines in %q must not contain singular %s", key, singularCRD)
	}
	assert.True(t, foundPlural, "default pipelines must contain %s", pluralCRD)
}

func pipelineDepthByName(cfg *MeshsyncConfig, name string) (DiscoveryDepth, bool) {
	for _, pipelines := range cfg.Pipelines {
		for _, p := range pipelines {
			if p.Name == name {
				return p.Depth, true
			}
		}
	}
	return "", false
}

// TestPopulateConfigsFromMap_DiscoveryDepth verifies valid depth maps across
// whitelist-blacklist and tiered modes, pipeline propagation on built-in kinds,
// and full-depth retention for custom CRDs and blacklists.
func TestPopulateConfigsFromMap_DiscoveryDepth(t *testing.T) {
	t.Run("built-in whitelisted kinds receive shallow depth while custom CRDs and pods/services stay full", func(t *testing.T) {
		ignored := captureIgnoredDepth(t)
		cfg, err := PopulateConfigsFromMap(map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    `{"mode":"whitelist-blacklist","depth":{" configmaps.v1. ":"shallow","secrets.v1.":"shallow","replicasets.v1.apps":"full","pods.v1.":"full","widgets.v1.example.com":"full"}}`,
		})
		require.NoError(t, err)
		require.NotNil(t, cfg.Discovery)
		assert.Empty(t, *ignored, "every shallow entry applies to a whitelisted kind")
		assert.Equal(t, DiscoveryModeWhitelistBlacklist, cfg.Discovery.Mode)
		assert.Equal(t, map[string]DiscoveryDepth{
			testConfigMapsPipeline: DiscoveryDepthShallow,
			testSecretsPipeline:    DiscoveryDepthShallow,
			testReplicaSetPipeline: DiscoveryDepthFull,
			testPodsPipeline:       DiscoveryDepthFull,
			testCustomCRDPipeline:  DiscoveryDepthFull,
		}, cfg.Discovery.Depth)

		cmDepth, ok := pipelineDepthByName(cfg, testConfigMapsPipeline)
		require.True(t, ok)
		assert.Equal(t, DiscoveryDepthShallow, cmDepth)

		secretDepth, ok := pipelineDepthByName(cfg, testSecretsPipeline)
		require.True(t, ok)
		assert.Equal(t, DiscoveryDepthShallow, secretDepth)

		rsDepth, ok := pipelineDepthByName(cfg, testReplicaSetPipeline)
		require.True(t, ok)
		assert.Empty(t, rsDepth)

		podDepth, ok := pipelineDepthByName(cfg, testPodsPipeline)
		require.True(t, ok)
		assert.Empty(t, podDepth)

		svcDepth, ok := pipelineDepthByName(cfg, testServicesPipeline)
		require.True(t, ok)
		assert.Empty(t, svcDepth)

		crdDepth, ok := pipelineDepthByName(cfg, testCustomCRDPipeline)
		require.True(t, ok)
		assert.Empty(t, crdDepth, "custom resources must stay at full depth")
	})

	t.Run("tiered mode applies depth alongside enabledInfra", func(t *testing.T) {
		cfg, err := PopulateConfigsFromMap(map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    `{"mode":"tiered","enabledInfra":["istio"],"depth":{"configmaps.v1.":"shallow"}}`,
		})
		require.NoError(t, err)
		require.NotNil(t, cfg.Discovery)
		assert.Equal(t, DiscoveryModeTiered, cfg.Discovery.Mode)
		cmDepth, ok := pipelineDepthByName(cfg, testConfigMapsPipeline)
		require.True(t, ok)
		assert.Equal(t, DiscoveryDepthShallow, cmDepth)
	})

	t.Run("empty depth map normalizes to nil", func(t *testing.T) {
		cfg, err := PopulateConfigsFromMap(map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    `{"mode":"whitelist-blacklist","depth":{}}`,
		})
		require.NoError(t, err)
		require.NotNil(t, cfg.Discovery)
		assert.Nil(t, cfg.Discovery.Depth)
	})

	t.Run("blacklist mode keeps all pipelines at full depth and reports the ignored entry", func(t *testing.T) {
		ignored := captureIgnoredDepth(t)
		cfg, err := PopulateConfigsFromMap(map[string]string{
			testBlacklistKey: `["events.v1."]`,
			TierConfigKey:    testShallowConfigMapsTier,
		})
		require.NoError(t, err)
		cmDepth, ok := pipelineDepthByName(cfg, testConfigMapsPipeline)
		require.True(t, ok)
		assert.Empty(t, cmDepth, "blacklist pipelines must stay at full depth")
		assert.Equal(t, []string{testConfigMapsPipeline}, *ignored)
		require.NotNil(t, cfg.Discovery)
		assert.Nil(t, cfg.Discovery.Depth, "an ignored shallow entry must not stay in the compared depth map")
	})

	t.Run("shallow entry for a kind missing from the whitelist is reported and dropped", func(t *testing.T) {
		ignored := captureIgnoredDepth(t)
		cfg, err := PopulateConfigsFromMap(map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow","deployments.v1.apps":"shallow"}}`,
		})
		require.NoError(t, err)
		require.NotNil(t, cfg.Discovery)
		assert.Equal(t, []string{"deployments.v1.apps"}, *ignored)
		assert.Equal(t, map[string]DiscoveryDepth{testConfigMapsPipeline: DiscoveryDepthShallow}, cfg.Discovery.Depth)
		_, ok := pipelineDepthByName(cfg, "deployments.v1.apps")
		assert.False(t, ok, "a non-whitelisted kind must not gain a pipeline")
	})

	t.Run("ignored entries do not change the compared watch-list", func(t *testing.T) {
		captureIgnoredDepth(t)
		base, err := PopulateConfigsFromMap(map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    testShallowConfigMapsTier,
		})
		require.NoError(t, err)
		withIgnored, err := PopulateConfigsFromMap(map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow","deployments.v1.apps":"shallow"}}`,
		})
		require.NoError(t, err)
		assert.True(t, SameWatchList(base, withIgnored), "a shallow entry that changes no pipeline must not trigger a resync")
	})
}

// captureIgnoredDepth replaces ignoredDepthReporter for the test and returns
// the names it reports.
func captureIgnoredDepth(t *testing.T) *[]string {
	t.Helper()
	var names []string
	prev := ignoredDepthReporter
	ignoredDepthReporter = func(name, _ string) { names = append(names, name) }
	t.Cleanup(func() { ignoredDepthReporter = prev })
	return &names
}

// TestPopulateConfigsFromMap_InvalidDiscoveryDepthRejectedWhenStrict verifies that any
// invalid depth configuration, and any error in a tier-config that declares
// depth, is rejected via ErrInitConfig like an invalid watch-list rather than
// silently falling back to full discovery.
func TestPopulateConfigsFromMap_InvalidDiscoveryDepthRejectedWhenStrict(t *testing.T) {
	cases := []struct {
		name       string
		tierConfig string
	}{
		{name: "unsupported depth value", tierConfig: `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"deep"}}`},
		{name: "uppercase depth value", tierConfig: `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"SHALLOW"}}`},
		{name: "padded depth value", tierConfig: `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":" shallow "}}`},
		{name: "blank resource key", tierConfig: `{"mode":"whitelist-blacklist","depth":{"":"shallow"}}`},
		{name: "whitespace resource key", tierConfig: `{"mode":"whitelist-blacklist","depth":{"   ":"shallow"}}`},
		{name: "malformed resource key", tierConfig: `{"mode":"whitelist-blacklist","depth":{"configmaps":"shallow"}}`},
		{name: "duplicate trimmed resource key", tierConfig: `{"mode":"whitelist-blacklist","depth":{"configmaps.v1.":"shallow"," configmaps.v1. ":"full"}}`},
		{name: "pods cannot be shallow", tierConfig: `{"mode":"whitelist-blacklist","depth":{"pods.v1.":"shallow"}}`},
		{name: "services cannot be shallow", tierConfig: `{"mode":"whitelist-blacklist","depth":{"services.v1.":"shallow"}}`},
		{name: "CRD definitions cannot be shallow", tierConfig: `{"mode":"tiered","depth":{"customresourcedefinitions.v1.apiextensions.k8s.io":"shallow"}}`},
		{name: "non-object depth field", tierConfig: `{"mode":"whitelist-blacklist","depth":"shallow"}`},
		{name: "non-string depth value", tierConfig: `{"mode":"tiered","enabledInfra":["istio"],"depth":{"configmaps.v1.":5}}`},
		{name: "non-string depth value under mixed-case key", tierConfig: `{"mode":"whitelist-blacklist","Depth":{"configmaps.v1.":true}}`},
		{name: "custom resource cannot be shallow", tierConfig: `{"mode":"whitelist-blacklist","depth":{"widgets.v1.example.com":"shallow"}}`},
		{name: "empty depth value", tierConfig: `{"mode":"tiered","depth":{"configmaps.v1.":""}}`},
		{name: "null depth value", tierConfig: `{"mode":"tiered","depth":{"configmaps.v1.":null}}`},
		{name: "duplicate identical resource key", tierConfig: `{"mode":"tiered","depth":{"configmaps.v1.":"shallow","configmaps.v1.":"full"}}`},
		{name: "resource key repeated across depth objects", tierConfig: `{"mode":"tiered","depth":{"configmaps.v1.":"shallow"},"Depth":{"configmaps.v1.":"full"}}`},
		// Decoding and validation stop at the first error, so depth errors
		// behind a mode or infra error must not be skipped, and a valid depth
		// must not be dropped along with the rest of an invalid tier-config.
		{name: "invalid depth behind unsupported mode", tierConfig: `{"mode":"bogus","depth":{"configmaps.v1.":"deep"}}`},
		{name: "depth type error behind mode type error", tierConfig: `{"mode":5,"depth":{"configmaps.v1.":false}}`},
		{name: "valid depth with duplicate enabledInfra entry", tierConfig: `{"mode":"tiered","enabledInfra":["istio","istio"],"depth":{"configmaps.v1.":"shallow"}}`},
		{name: "valid depth in malformed json", tierConfig: `{"mode":"tiered","depth":{"configmaps.v1.":"shallow"}`},
		// JSON escapes in a key decode before matching, so "d\u0065pth" is depth.
		{name: "escaped depth key behind unsupported mode", tierConfig: `{"mode":"bogus","d\u0065pth":{"configmaps.v1.":"deep"}}`},
		{name: "escaped mixed-case depth key behind mode type error", tierConfig: `{"mode":5,"D\u0045PTH":{"configmaps.v1.":"shallow"}}`},
		{name: "escaped depth key with duplicate enabledInfra entry", tierConfig: `{"mode":"tiered","enabledInfra":["istio","istio"],"\u0064epth":{"configmaps.v1.":"shallow"}}`},
		{name: "escaped depth key after a syntax error", tierConfig: `{"mode":"tiered",,"d\u0065pth":{"configmaps.v1.":"shallow"}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := populateConfigsFromMap(map[string]string{
				testWhitelistKey: testDepthWhitelist,
				TierConfigKey:    tc.tierConfig,
			}, true)
			require.Error(t, err)
			assert.Contains(t, []string{ErrInvalidDiscoveryDepthCode, ErrInvalidTierConfigCode}, meshkiterrors.GetCode(err))
		})
	}
}

func TestDiscoveryConfigDepthFor(t *testing.T) {
	var nilCfg *DiscoveryConfig
	assert.Equal(t, DiscoveryDepthFull, nilCfg.DepthFor(testConfigMapsPipeline))

	cfg := &DiscoveryConfig{
		Mode: DiscoveryModeWhitelistBlacklist,
		Depth: map[string]DiscoveryDepth{
			testConfigMapsPipeline: DiscoveryDepthShallow,
			testSecretsPipeline:    DiscoveryDepthFull,
		},
	}
	assert.Equal(t, DiscoveryDepthShallow, cfg.DepthFor(testConfigMapsPipeline))
	assert.Equal(t, DiscoveryDepthShallow, cfg.DepthFor(" "+testConfigMapsPipeline+" "))
	assert.Equal(t, DiscoveryDepthFull, cfg.DepthFor(testSecretsPipeline))
	assert.Equal(t, DiscoveryDepthFull, cfg.DepthFor(testReplicaSetPipeline))
}

func TestSameWatchListComparesDiscoveryDepth(t *testing.T) {
	baseWL := []ResourceConfig{{Resource: testConfigMapsPipeline}}

	fullImplicit := &MeshsyncConfig{
		WhiteList: baseWL,
		Discovery: &DiscoveryConfig{Mode: DiscoveryModeWhitelistBlacklist},
	}
	fullExplicit := &MeshsyncConfig{
		WhiteList: baseWL,
		Discovery: &DiscoveryConfig{
			Mode:  DiscoveryModeWhitelistBlacklist,
			Depth: map[string]DiscoveryDepth{testConfigMapsPipeline: DiscoveryDepthFull},
		},
	}
	fullEmptyStr := &MeshsyncConfig{
		WhiteList: baseWL,
		Discovery: &DiscoveryConfig{
			Mode:  DiscoveryModeWhitelistBlacklist,
			Depth: map[string]DiscoveryDepth{testConfigMapsPipeline: ""},
		},
	}
	shallowCM := &MeshsyncConfig{
		WhiteList: baseWL,
		Discovery: &DiscoveryConfig{
			Mode:  DiscoveryModeWhitelistBlacklist,
			Depth: map[string]DiscoveryDepth{testConfigMapsPipeline: DiscoveryDepthShallow},
		},
	}
	shallowCMPadded := &MeshsyncConfig{
		WhiteList: baseWL,
		Discovery: &DiscoveryConfig{
			Mode:  DiscoveryModeWhitelistBlacklist,
			Depth: map[string]DiscoveryDepth{" " + testConfigMapsPipeline + " ": DiscoveryDepthShallow},
		},
	}
	shallowSecrets := &MeshsyncConfig{
		WhiteList: baseWL,
		Discovery: &DiscoveryConfig{
			Mode:  DiscoveryModeWhitelistBlacklist,
			Depth: map[string]DiscoveryDepth{testSecretsPipeline: DiscoveryDepthShallow},
		},
	}

	assert.True(t, SameWatchList(fullImplicit, fullExplicit), "omitted and explicit full depth must match")
	assert.True(t, SameWatchList(fullExplicit, fullEmptyStr), "empty and explicit full depth must match")
	assert.True(t, SameWatchList(shallowCM, shallowCMPadded), "padded depth keys must match")
	assert.False(t, SameWatchList(fullImplicit, shallowCM), "changing omitted to shallow must differ")
	assert.False(t, SameWatchList(fullExplicit, shallowCM), "changing full to shallow must differ")
	assert.False(t, SameWatchList(shallowCM, shallowSecrets), "changing which resource is shallow must differ")
}
