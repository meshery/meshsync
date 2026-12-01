package meshsync

import (
	"testing"

	"github.com/meshery/meshkit/errors"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewWithNilKubeClientReturnsErrNilClient(t *testing.T) {
	h, err := New(
		nil,
		nil,
		newTestLogger(t),
		nil,
		nil,
		nil,
		internalconfig.OutputFiltrationContainer{},
	)
	require.Nil(t, h)
	require.Error(t, err)
	assert.Equal(t, ErrNilClientCode, errors.GetCode(err))
}
