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
	require.Equal(t, "Error while initializing MeshSync configuration.", meshkiterrors.GetSDescription(nilErr))

	err := ErrInitConfig(errors.New("crd missing"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "crd missing")
}
