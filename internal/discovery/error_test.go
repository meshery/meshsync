package discovery

import (
	"errors"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/require"
)

func TestErrBuildDiscovererHandlesNilAndNonNil(t *testing.T) {
	nilErr := ErrBuildDiscoverer("kubernetes", nil)
	require.Error(t, nilErr)
	require.Equal(t, "Building the discoverer for platform kubernetes failed", meshkiterrors.GetLDescription(nilErr))

	err := ErrBuildDiscoverer("kubernetes", errors.New("dial failed"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "dial failed")
}
