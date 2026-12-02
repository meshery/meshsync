package config

import (
	"testing"

	configprovider "github.com/meshery/meshkit/config/provider"
	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewUnsupportedProviderReturnsError(t *testing.T) {
	handler, err := New("unknown-provider")
	require.Error(t, err)
	assert.Nil(t, handler)
	assert.Equal(t, ErrUnsupportedConfigProviderCode, meshkiterrors.GetCode(err))
	assert.Contains(t, meshkiterrors.GetLDescription(err), "unknown-provider")
	assert.Contains(t, err.Error(), "unknown-provider")
}

func TestNewInMemProvider(t *testing.T) {
	handler, err := New(configprovider.InMemKey)
	require.NoError(t, err)
	assert.NotNil(t, handler)
}
