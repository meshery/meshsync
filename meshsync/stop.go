package meshsync

// SetStopChannel registers an additional stop signal for this Handler. Every
// Handler loop (Run, WatchCRDs, ListenToRequests and the exec/log-stream
// sessions) stops when either this channel or the channel pool's Stop channel
// closes, whichever happens first.
//
// The Handler never closes the pool's Stop channel itself: its owner still
// closes it exactly once, so there is no double-close risk. SetStopChannel must
// be called before Run, WatchCRDs or ListenToRequests; a nil stop, or the pool's
// own Stop channel, leaves the Handler stopping on the pool channel alone.
func (h *Handler) SetStopChannel(stop <-chan struct{}) {
	h.extraStop = stop
}

// stopSignal returns the channel every Handler loop selects on to stop.
//
// Without an additional stop channel it is the pool's Stop channel itself, so
// the default path starts no goroutine. With one, it is a channel closed (once)
// as soon as either the pool's Stop channel or the additional channel closes.
func (h *Handler) stopSignal() <-chan struct{} {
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
