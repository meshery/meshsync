package meshsync

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMeshsyncErrorConstructorsHandleNilAndNonNil(t *testing.T) {
	constructors := []struct {
		name string
		fn   func(error) error
	}{
		{"ErrGetObject", ErrGetObject},
		{"ErrSetObject", ErrSetObject},
		{"ErrNewPipeline", ErrNewPipeline},
		{"ErrNewInformer", ErrNewInformer},
		{"ErrKubeConfig", ErrKubeConfig},
		{"ErrInitRequest", ErrInitRequest},
		{"ErrSubscribeRequest", ErrSubscribeRequest},
		{"ErrLogStream", ErrLogStream},
		{"ErrExecTerminal", ErrExecTerminal},
		{"ErrCopyBuffer", ErrCopyBuffer},
		{"ErrReloadWatchList", ErrReloadWatchList},
		{"ErrWatchMeshsyncCR", ErrWatchMeshsyncCR},
	}

	for _, tc := range constructors {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				require.Error(t, tc.fn(nil))
			})
			err := tc.fn(errors.New("cause"))
			require.Error(t, err)
			require.Contains(t, err.Error(), "cause")
		})
	}
}
