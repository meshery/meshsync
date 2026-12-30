package errutil

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAppendError(t *testing.T) {
	prefix := "prefix"
	require.Equal(t, []string{prefix}, AppendError([]string{prefix}, nil))
	require.Equal(t, []string{}, AppendError([]string{}, nil))
	require.Equal(t, []string{prefix, "boom"}, AppendError([]string{prefix}, errors.New("boom")))
}
