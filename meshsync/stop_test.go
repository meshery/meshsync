package meshsync

import (
	"testing"
	"time"

	"github.com/meshery/meshsync/internal/channels"
	"go.uber.org/goleak"
)

func newStopTestHandler(t *testing.T, poolStop channels.StopChannel) *Handler {
	t.Helper()
	return &Handler{
		Log: newTestLogger(t),
		channelPool: map[string]channels.GenericChannel{
			channels.Stop: poolStop,
		},
	}
}

func assertClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not close", what)
	}
}

func assertOpen(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s closed, want it open", what)
	default:
	}
}

// Without an additional stop channel the Handler stops on the pool channel
// itself and starts no bridging goroutine, so the legacy path is unchanged.
func TestStopSignalDefaultsToPoolChannel(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	poolStop := channels.NewStopChannel()
	h := newStopTestHandler(t, poolStop)

	if got, want := h.stopSignal(), (<-chan struct{})(poolStop); got != want {
		t.Fatalf("stopSignal() = %v, want the pool Stop channel %v", got, want)
	}
}

// Registering the pool's own Stop channel (today's only caller) is the same as
// registering nothing.
func TestStopSignalWithPoolChannelRegistered(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	poolStop := channels.NewStopChannel()
	h := newStopTestHandler(t, poolStop)
	h.SetStopChannel(poolStop)

	if got, want := h.stopSignal(), (<-chan struct{})(poolStop); got != want {
		t.Fatalf("stopSignal() = %v, want the pool Stop channel %v", got, want)
	}
}

// Closing a stop channel distinct from the pool channel stops the Handler and
// leaves the pool channel open for its owner to close exactly once.
func TestStopSignalClosesOnDistinctStopChannel(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	poolStop := channels.NewStopChannel()
	h := newStopTestHandler(t, poolStop)
	callerStop := make(chan struct{})
	h.SetStopChannel(callerStop)

	signal := h.stopSignal()
	assertOpen(t, signal, "stop signal before any close")

	close(callerStop)
	assertClosed(t, signal, "stop signal after the caller's stop channel closed")
	assertOpen(t, poolStop, "pool Stop channel")

	// The owner can still close the pool channel without a double close.
	close(poolStop)
}

// The pool channel still stops the Handler when a distinct stop channel is
// registered but never closed.
func TestStopSignalClosesOnPoolChannel(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	poolStop := channels.NewStopChannel()
	h := newStopTestHandler(t, poolStop)
	h.SetStopChannel(make(chan struct{}))

	signal := h.stopSignal()
	close(poolStop)
	assertClosed(t, signal, "stop signal after the pool Stop channel closed")
}
