package discovery

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestErrBuildDiscovererHandlesNilAndNonNil(t *testing.T) {
	require.NotPanics(t, func() {
		err := ErrBuildDiscoverer("kubernetes", nil)
		require.Error(t, err)
	})

	err := ErrBuildDiscoverer("kubernetes", errors.New("dial failed"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "dial failed")
}
