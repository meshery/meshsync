package channels

import (
	"os"
	"sync"
)

var (
	OS     = "os"
	Stop   = "stop"
	ReSync = "resync"

	stopChannelCloseMu sync.Mutex
)

func NewStopChannel() StopChannel {
	return make(chan struct{})
}

type StopChannel chan struct{}

func (ch StopChannel) Stop() {
	if ch == nil {
		return
	}
	stopChannelCloseMu.Lock()
	defer stopChannelCloseMu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func NewOSChannel() OSChannel {
	return make(chan os.Signal, 1)
}

type OSChannel chan os.Signal

func (ch OSChannel) Stop() {
	drainStructOrSignal(ch)
}

func NewReSyncChannel() ReSyncChannel {
	return make(chan struct{}, 1)
}

type ReSyncChannel chan struct{}

func (ch ReSyncChannel) Stop() {
	drainStructOrSignal(ch)
}

func (ch ReSyncChannel) ReSyncInformer() {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func isStopSignaled(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

func (ch ReSyncChannel) ReSyncInformerWithStop(stop <-chan struct{}) bool {
	if ch == nil || isStopSignaled(stop) {
		return false
	}
	select {
	case ch <- struct{}{}:
		return true
	default:
		// Buffered ReSync channels coalesce concurrent triggers onto one
		// pending token so callers never block during discovery restarts or drop
		// signals when stop is nil.
		if cap(ch) > 0 {
			return true
		}
		if stop == nil {
			return false
		}
		select {
		case ch <- struct{}{}:
			return true
		case <-stop:
			return false
		}
	}
}

func drainStructOrSignal[T any](ch chan T) {
	if ch == nil {
		return
	}
	for range max(cap(ch), 1) {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		default:
			return
		}
	}
}
