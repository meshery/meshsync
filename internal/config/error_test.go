package config

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestErrInitConfigHandlesNilAndNonNil(t *testing.T) {
	require.NotPanics(t, func() {
		err := ErrInitConfig(nil)
		require.Error(t, err)
	})

	err := ErrInitConfig(errors.New("crd missing"))
	require.Error(t, err)
	require.Contains(t, err.Error(), "crd missing")
}
