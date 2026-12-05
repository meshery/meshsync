package meshsync

import (
	"testing"
	"time"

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
	assert.Equal(t, DefaultOptions, DefautOptions)
}

// restoreDefaultOptions puts both default option variables back to their
// package-initialization value when the test ends.
func restoreDefaultOptions(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		DefaultOptions = initialDefaultOptions
		DefautOptions = initialDefaultOptions
	})
}

func TestStartingOptionsUsesDefaultOptionsByDefault(t *testing.T) {
	restoreDefaultOptions(t)

	assert.Equal(t, DefaultOptions, startingOptions())
}

// TestStartingOptionsHonorsChangesToDeprecatedName pins the behaviour callers
// had before the rename: assigning to DefautOptions configures Run.
func TestStartingOptionsHonorsChangesToDeprecatedName(t *testing.T) {
	restoreDefaultOptions(t)
	DefautOptions.OutputMode = config.OutputModeFile
	DefautOptions.StopAfterDuration = 5 * time.Second

	opts := startingOptions()

	assert.Equal(t, config.OutputModeFile, opts.OutputMode)
	assert.Equal(t, 5*time.Second, opts.StopAfterDuration)
}

func TestStartingOptionsHonorsChangesToDefaultOptions(t *testing.T) {
	restoreDefaultOptions(t)
	DefaultOptions.OutputMode = config.OutputModeBroker

	assert.Equal(t, config.OutputModeBroker, startingOptions().OutputMode)
}

// TestStartingOptionsPrefersDefaultOptionsWhenBothChanged documents the
// tie-break: the current name wins over the deprecated one.
func TestStartingOptionsPrefersDefaultOptionsWhenBothChanged(t *testing.T) {
	restoreDefaultOptions(t)
	DefaultOptions.OutputMode = config.OutputModeBroker
	DefautOptions.OutputMode = config.OutputModeFile

	assert.Equal(t, config.OutputModeBroker, startingOptions().OutputMode)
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
