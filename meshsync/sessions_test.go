package meshsync

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/meshery/meshsync/internal/channels"
)

func newSessionsHandler() *Handler {
	return &Handler{sessions: make(map[string]channels.StopChannel)}
}

func TestAddSessionIsIdempotent(t *testing.T) {
	h := newSessionsHandler()

	ch1, created1 := h.addSession("a")
	if !created1 {
		t.Fatal("first addSession should report created=true")
	}
	ch2, created2 := h.addSession("a")
	if created2 {
		t.Fatal("second addSession for the same id should report created=false")
	}
	if ch1 != ch2 {
		t.Fatal("addSession should return the same channel for an existing id")
	}
	if _, ok := h.getSession("a"); !ok {
		t.Fatal("getSession should find the added session")
	}
	if got := h.activeSessionIDs(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("activeSessionIDs = %v, want [a]", got)
	}

	h.deleteSession("a")
	if _, ok := h.getSession("a"); ok {
		t.Fatal("getSession should not find a deleted session")
	}
	if got := h.activeSessionIDs(); len(got) != 0 {
		t.Fatalf("activeSessionIDs after delete = %v, want []", got)
	}
	// deleteSession on a missing id must be a no-op, not a panic.
	h.deleteSession("missing")
}

// TestSessionsConcurrentAccess must pass under -race: many goroutines add, read,
// enumerate, and delete overlapping session ids simultaneously. Before sessions
// were split out of channelPool, this shape of access was a concurrent map
// read/write.
func TestSessionsConcurrentAccess(t *testing.T) {
	h := newSessionsHandler()

	const workers = 16
	const iterations = 500
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			id := fmt.Sprintf("session-%d", w%4) // deliberate overlap across workers
			for i := 0; i < iterations; i++ {
				h.addSession(id)
				h.getSession(id)
				h.activeSessionIDs()
				h.deleteSession(id)
			}
		}(w)
	}
	wg.Wait()
}

func TestStopSessionBroadcastsAndIsIdempotent(t *testing.T) {
	h := newSessionsHandler()
	ch, created := h.addSession("s")
	if !created {
		t.Fatal("expected the session to be created")
	}

	// Closing via stopSession must broadcast to multiple observers and never
	// panic when called repeatedly or for a missing session id.
	h.stopSession("s")
	h.stopSession("s")
	h.stopSession("missing")

	for i := 0; i < 3; i++ {
		select {
		case <-ch:
		default:
			t.Fatalf("observer %d did not see closed session channel", i)
		}
	}
}

func TestAddSessionInitializesNilMap(t *testing.T) {
	// A Handler constructed outside New has a nil sessions map; addSession must
	// initialize it rather than panic on the write.
	h := &Handler{}
	ch, created := h.addSession("s")
	if !created || ch == nil {
		t.Fatal("addSession should lazily initialize the map and create the session")
	}
	if _, ok := h.getSession("s"); !ok {
		t.Fatal("session should be retrievable after lazy initialization")
	}
}

func TestNilHandlerSessionHelpersDoNotPanic(t *testing.T) {
	var h *Handler

	if ch, created := h.addSession("s"); created || ch != nil {
		t.Fatalf("nil Handler.addSession = (%v, %v), want (nil, false)", ch, created)
	}
	if ch, ok := h.getSession("s"); ok || ch != nil {
		t.Fatalf("nil Handler.getSession = (%v, %v), want (nil, false)", ch, ok)
	}
	h.stopSession("s")
	h.deleteSession("s")
	if ids := h.activeSessionIDs(); ids != nil {
		t.Fatalf("nil Handler.activeSessionIDs = %v, want nil", ids)
	}
}

func TestNilHandlerStopHelpersDoNotPanic(t *testing.T) {
	var h *Handler

	h.SetStopChannel(make(chan struct{}))
	select {
	case <-h.stopSignal():
	default:
		t.Fatal("nil Handler.stopSignal should return a closed channel")
	}

	ctx, cancel := h.stopContext()
	defer cancel()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("nil Handler.stopContext err = %v, want context.Canceled", ctx.Err())
	}

	sctx, scancel := h.sessionContext(make(chan struct{}))
	defer scancel()
	if !errors.Is(sctx.Err(), context.Canceled) {
		t.Fatalf("nil Handler.sessionContext err = %v, want context.Canceled", sctx.Err())
	}

	ran := false
	if h.trackSession(func() { ran = true }) {
		t.Fatal("nil Handler.trackSession = true, want false")
	}
	if ran {
		t.Fatal("nil Handler.trackSession should not execute callback")
	}
}
