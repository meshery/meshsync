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
	testTierWhitelist = `[{"Resource":"pods.v1.","Events":["ADDED"]}]`
	testInfraIstio    = "istio"
	testInfraLinkerd  = "linkerd"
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
