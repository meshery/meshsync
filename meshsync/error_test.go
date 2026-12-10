package meshsync

import (
	"errors"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
	"github.com/stretchr/testify/require"
)

func TestMeshsyncErrorConstructorsHandleNilAndNonNil(t *testing.T) {
	constructors := []struct {
		name      string
		wantSDesc string
		fn        func(error) error
	}{
		{"ErrGetObject", "Error getting config object", ErrGetObject},
		{"ErrSetObject", "Error setting config object; the current discovery config stays in effect", ErrSetObject},
		{"ErrNewPipeline", "Error creating pipeline", ErrNewPipeline},
		{"ErrNewInformer", "Error initializing informer", ErrNewInformer},
		{"ErrKubeConfig", "Error creating kubernetes client", ErrKubeConfig},
		{"ErrInitRequest", "Error while initializing requests channel", ErrInitRequest},
		{"ErrSubscribeRequest", "Error while subscribing to requests", ErrSubscribeRequest},
		{"ErrLogStream", "Error while open log stream connection", ErrLogStream},
		{"ErrExecTerminal", "Error while opening a terminal session", ErrExecTerminal},
		{"ErrCopyBuffer", "Error while copying log buffer", ErrCopyBuffer},
		{"ErrReloadWatchList", "Error reloading the MeshSync watch-list; the current watch-list stays in effect", ErrReloadWatchList},
		{"ErrWatchMeshsyncCR", "Error watching the MeshSync custom resource", ErrWatchMeshsyncCR},
	}

	for _, tc := range constructors {
		t.Run(tc.name, func(t *testing.T) {
			nilErr := tc.fn(nil)
			require.Error(t, nilErr)
			require.Equal(t, tc.wantSDesc, meshkiterrors.GetSDescription(nilErr))
			require.Empty(t, meshkiterrors.GetLDescription(nilErr))

			err := tc.fn(errors.New("cause"))
			require.Error(t, err)
			require.Contains(t, err.Error(), "cause")
		})
	}
}
