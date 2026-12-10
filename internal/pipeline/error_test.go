package pipeline

import (
	"errors"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/require"
)

func TestPipelineErrorConstructorsHandleNilAndNonNil(t *testing.T) {
	constructors := []struct {
		name      string
		wantSDesc string
		fn        func(string, error) error
	}{
		{"ErrDynamicClient", "Error creating dynamic client for: pods", ErrDynamicClient},
		{"ErrList", "Error while listing: pods", ErrList},
		{"ErrPublish", "Error while publishing for: pods", ErrPublish},
		{"ErrCacheSync", "Error while syncing the informer store for: pods", ErrCacheSync},
		{"ErrWriteOutput", "Error while writing output for: pods", ErrWriteOutput},
	}

	for _, tc := range constructors {
		t.Run(tc.name, func(t *testing.T) {
			nilErr := tc.fn("pods", nil)
			require.Error(t, nilErr)
			require.Equal(t, tc.wantSDesc, meshkiterrors.GetSDescription(nilErr))

			err := tc.fn("pods", errors.New("boom"))
			require.Error(t, err)
			require.Contains(t, err.Error(), "boom")
		})
	}
}
