package config

import (
	"errors"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/require"
)

func TestErrInitConfigHandlesNilAndNonNil(t *testing.T) {
	nilErr := ErrInitConfig(nil)
	require.Error(t, nilErr)
	require.Equal(t, "Error while initializing MeshSync configuration", meshkiterrors.GetSDescription(nilErr))
	require.Empty(t, nilErr.(*meshkiterrors.Error).LongDescription)

	err := ErrInitConfig(errors.New("crd missing"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "crd missing")

	nilTierErr := ErrInvalidTierConfig(nil)
	require.Error(t, nilTierErr)
	require.Empty(t, nilTierErr.(*meshkiterrors.Error).LongDescription)

	tierErr := ErrInvalidTierConfig(errors.New("bad json"))
	require.Error(t, tierErr)
	require.Contains(t, tierErr.Error(), "bad json")
}
