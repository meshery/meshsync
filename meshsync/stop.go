package meshsync

import "context"

// closedStopCh is a shared, read-only closed channel returned by stopSignal
// for a nil *Handler. Callers must only receive from it; a nil Handler is
// treated as already stopped so stop helpers return closed/canceled values.
var closedStopCh = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// SetStopChannel registers an additional stop signal for this Handler. Every
// Handler loop (Run, WatchCRDs, ListenToRequests and the exec/log-stream
// sessions) stops when either this channel or the channel pool's Stop channel
// closes, whichever happens first.
//
// The Handler never closes the pool's Stop channel itself: its owner still
// closes it exactly once, so there is no double-close risk. SetStopChannel must
// be called before Run, WatchCRDs or ListenToRequests; a nil stop, or the pool's
// own Stop channel, leaves the Handler stopping on the pool channel alone.
// On a nil *Handler, SetStopChannel is a no-op and drops the registration
// (matching the nil-Handler contract that nil means already stopped).
func (h *Handler) SetStopChannel(stop <-chan struct{}) {
	if h == nil {
		return
	}
	h.extraStop = stop
}

// stopSignal returns the channel every Handler loop selects on to stop.
//
// Without an additional stop channel it is the pool's Stop channel itself, so
// the default path starts no goroutine. With one, it is a channel closed (once)
// as soon as either the pool's Stop channel or the additional channel closes.
func (h *Handler) stopSignal() <-chan struct{} {
	if h == nil {
		return closedStopCh
	}
	h.stopOnce.Do(func() {
		poolStop, _ := h.getSystemChannels()
		var pool <-chan struct{}
		if poolStop != nil {
			pool = poolStop
		}

		extra := h.extraStop
		if extra == nil || extra == pool {
			h.stopCh = pool
			return
		}

		done := make(chan struct{})
		h.stopCh = done
		go func() {
			select {
			case <-pool:
			case <-extra:
			}
			close(done)
		}()
	})
	return h.stopCh
}

// stopContext returns a context that is canceled when the handler's stop
// signal closes or when the returned cancel function is called.
func (h *Handler) stopContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if h == nil {
		cancel()
		return ctx, cancel
	}
	stopCh := h.stopSignal()
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// sessionContext returns a context that is canceled when the handler's stop
// signal closes, when sessionCh closes, or when the returned cancel function
// is called. If sessionCh is nil, it behaves like stopContext.
func (h *Handler) sessionContext(sessionCh <-chan struct{}) (context.Context, context.CancelFunc) {
	if h == nil || sessionCh == nil {
		return h.stopContext()
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopCh := h.stopSignal()
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-sessionCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// trackSession runs fn in a goroutine tracked by sessionsWg unless the handler
// has already stopped.
func (h *Handler) trackSession(fn func()) bool {
	if h == nil {
		return false
	}
	h.lifecycleMu.Lock()
	if h.stopped {
		h.lifecycleMu.Unlock()
		return false
	}
	h.sessionsWg.Add(1)
	h.lifecycleMu.Unlock()

	go func() {
		defer h.sessionsWg.Done()
		fn()
	}()
	return true
}
