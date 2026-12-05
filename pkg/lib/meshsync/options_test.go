package meshsync

import (
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultPlatformIsKubernetes(t *testing.T) {
	assert.Equal(t, model.PlatformKubernetes, DefaultOptions.Platform)
	assert.Contains(t, AllowedPlatforms, DefaultOptions.Platform)
}

// TestDeprecatedDefautOptionsMatchesDefaultOptions keeps the deprecated,
// misspelled name usable by existing callers with the same defaults.
func TestDeprecatedDefautOptionsMatchesDefaultOptions(t *testing.T) {
	assert.Equal(t, DefaultOptions.Platform, DefautOptions.Platform)
	assert.Equal(t, DefaultOptions.StopAfterDuration, DefautOptions.StopAfterDuration)
	assert.Equal(t, DefaultOptions.Version, DefautOptions.Version)
	assert.Equal(t, DefaultOptions.PingEndpoint, DefautOptions.PingEndpoint)
	assert.Equal(t, DefaultOptions.MeshkitConfigProvider, DefautOptions.MeshkitConfigProvider)
}

func TestWithPlatform(t *testing.T) {
	opts := DefaultOptions
	WithPlatform("docker")(&opts)

	assert.Equal(t, "docker", opts.Platform)
}

// TestRunRejectsUnknownPlatform checks that Run fails fast, before it touches
// a cluster or a broker, when asked for a platform it does not support.
func TestRunRejectsUnknownPlatform(t *testing.T) {
	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	err = Run(log, WithOutputMode(config.OutputModeFile), WithPlatform("docker"))

	require.Error(t, err)
	assert.Equal(t, discovery.ErrUnknownPlatformCode, meshkiterrors.GetCode(err))
}
