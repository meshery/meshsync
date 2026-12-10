package pipeline

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPipelineErrorConstructorsHandleNilAndNonNil(t *testing.T) {
	constructors := []struct {
		name string
		fn   func(string, error) error
	}{
		{"ErrDynamicClient", ErrDynamicClient},
		{"ErrList", ErrList},
		{"ErrPublish", ErrPublish},
		{"ErrCacheSync", ErrCacheSync},
		{"ErrWriteOutput", ErrWriteOutput},
	}

	for _, tc := range constructors {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				require.Error(t, tc.fn("pods", nil))
			})
			err := tc.fn("pods", errors.New("boom"))
			require.Error(t, err)
			require.Contains(t, err.Error(), "boom")
		})
	}
}
