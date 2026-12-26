package config

import (
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const (
	startupWhitelist = `[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"configmaps.v1.","Events":["ADDED"]}]`
	startupBadDepth  = `{"mode":"tiered","depth":{"configmaps.v1.":"deep"}}`
)

// startupConfig reads cr the way MeshSync does at startup and returns the
// config, the error, and the tier-config errors that were logged.
func startupConfig(t *testing.T, cr *unstructured.Unstructured) (*MeshsyncConfig, []error, error) {
	t.Helper()
	var reported []error
	prev := tierConfigErrorReporter
	tierConfigErrorReporter = func(err error) { reported = append(reported, err) }
	defer func() { tierConfigErrorReporter = prev }()

	cfg, err := GetMeshsyncCRDConfigs(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), cr))
	return cfg, reported, err
}

func withTierConfig(t *testing.T, cr *unstructured.Unstructured, tierConfig string) *unstructured.Unstructured {
	t.Helper()
	require.NoError(t, unstructured.SetNestedField(cr.Object, tierConfig, testSpecKey, testWatchListKey, testDataKey, TierConfigKey))
	return cr
}

// TestGetMeshsyncCRDConfigs_InvalidTierConfigKeepsWatchList covers startup,
// where there is no running config to keep: a rejected tier-config must not
// take the watch-list down with it, because MeshSync would then watch its
// default set, which includes kinds the operator left out.
func TestGetMeshsyncCRDConfigs_InvalidTierConfigKeepsWatchList(t *testing.T) {
	cases := []struct {
		name       string
		whitelist  string
		blacklist  string
		tierConfig string
	}{
		{name: "invalid depth value", whitelist: startupWhitelist, tierConfig: startupBadDepth},
		{name: "null depth", whitelist: startupWhitelist, tierConfig: `{"depth":null}`},
		{name: "depth in malformed json", whitelist: startupWhitelist, tierConfig: `{"depth":{"configmaps.v1.":"shallow"}`},
		{name: "unsupported mode without depth", whitelist: startupWhitelist, tierConfig: `{"mode":"bogus"}`},
		{name: "blacklist", blacklist: `["secrets.v1."]`, tierConfig: startupBadDepth},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, reported, err := startupConfig(t, meshsyncCR(tc.whitelist, tc.blacklist))
			require.NoError(t, err)
			require.Empty(t, reported)

			got, reported, err := startupConfig(t, withTierConfig(t, meshsyncCR(tc.whitelist, tc.blacklist), tc.tierConfig))
			require.NoError(t, err)
			assert.Equal(t, want, got, "startup must watch exactly what the watch-list selects")
			assert.False(t, pipelineNames(got)[testSecretsPipeline], "this watch-list does not select Secrets")
			require.Len(t, reported, 1, "the ignored tier-config must be reported once")
			assert.Equal(t, ErrInvalidTierConfigCode, meshkiterrors.GetCode(reported[0]))
		})
	}
}

// TestGetMeshsyncCRDConfigs_InvalidWatchListIsAnError verifies that an invalid
// whitelist is still an error at startup, with or without a tier-config error.
func TestGetMeshsyncCRDConfigs_InvalidWatchListIsAnError(t *testing.T) {
	for _, whitelist := range []string{`[]`, `{bad`} {
		cfg, _, err := startupConfig(t, withTierConfig(t, meshsyncCR(whitelist, ""), startupBadDepth))
		require.Error(t, err)
		assert.Nil(t, cfg)
		assert.Equal(t, ErrInitConfigCode, meshkiterrors.GetCode(err))
	}
}

func TestWithoutTierConfigLeavesTheResourceUnchanged(t *testing.T) {
	cr := withTierConfig(t, meshsyncCR(startupWhitelist, ""), startupBadDepth)
	before := cr.DeepCopy()
	assert.Equal(t, meshsyncCR(startupWhitelist, ""), withoutTierConfig(cr))
	assert.Equal(t, before, cr)
}
