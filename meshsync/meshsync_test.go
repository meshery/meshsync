package meshsync

import (
	"testing"

	"github.com/meshery/meshkit/errors"
	internalconfig "github.com/meshery/meshsync/internal/config"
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
	if h != nil {
		t.Fatalf("New() handler = %v, want nil", h)
	}
	if err == nil {
		t.Fatal("New() error = nil, want ErrNilClient")
	}
	if code := errors.GetCode(err); code != ErrNilClientCode {
		t.Fatalf("New() error code = %q, want %q", code, ErrNilClientCode)
	}
}
