package output

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestAtomicQueueMetrics(t *testing.T) {
	m := NewAtomicQueueMetrics()
	m.SetDepth(4)
	m.IncAdds()
	m.IncAdds()
	m.IncRetries()
	m.IncDrops(DropReasonQueueFull)
	m.IncDrops(DropReasonQueueFull)
	m.IncDrops("other")
	m.ObserveLatency(25 * time.Millisecond)
	m.ObserveWorkDuration(150 * time.Millisecond)

	snap := m.Snapshot()
	assert.Equal(t, int64(4), snap.Depth)
	assert.Equal(t, int64(2), snap.AddsTotal)
	assert.Equal(t, int64(1), snap.RetriesTotal)
	assert.Equal(t, map[string]int64{DropReasonQueueFull: 2, "other": 1}, snap.DropsByReason)
	assert.Equal(t, int64(1), snap.LatencyCount)
	assert.InDelta(t, 0.025, snap.LatencySecondsSum, 1e-6)
	assert.Equal(t, int64(1), snap.WorkDurationCount)
	assert.InDelta(t, 0.15, snap.WorkDurationSeconds, 1e-6)

	// Mutating the snapshot map must not affect internal state.
	snap.DropsByReason[DropReasonQueueFull] = 999
	assert.Equal(t, int64(2), m.Snapshot().DropsByReason[DropReasonQueueFull])
}

func TestAtomicQueueMetrics_ConcurrentRace(t *testing.T) {
	m := NewAtomicQueueMetrics()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := range 50 {
				m.SetDepth(id + j)
				m.IncAdds()
				m.IncRetries()
				m.IncDrops(DropReasonQueueFull)
				m.ObserveLatency(time.Millisecond)
				m.ObserveWorkDuration(2 * time.Millisecond)
				_ = m.Snapshot()
			}
		}(i)
	}
	wg.Wait()

	snap := m.Snapshot()
	assert.Equal(t, int64(400), snap.AddsTotal)
	assert.Equal(t, int64(400), snap.RetriesTotal)
	assert.Equal(t, int64(400), snap.DropsByReason[DropReasonQueueFull])
	assert.Equal(t, int64(400), snap.LatencyCount)
	assert.Equal(t, int64(400), snap.WorkDurationCount)
}

func TestAtomicQueueMetrics_ScopedDepthDeactivation(t *testing.T) {
	base := NewAtomicQueueMetrics()
	oldScope, deactivateOld := base.ScopedQueueMetrics()
	oldScope.SetDepth(7)
	oldScope.IncAdds()
	assert.Equal(t, int64(7), base.Snapshot().Depth)

	// Simulate resync replacement: deactivate old queue, reset depth, attach new queue.
	deactivateOld()
	base.SetDepth(0)
	newScope, deactivateNew := base.ScopedQueueMetrics()
	defer deactivateNew()
	newScope.SetDepth(2)

	// A late depth update from the retired queue must be ignored, while counters stay monotonic.
	oldScope.SetDepth(99)
	oldScope.IncAdds()

	snap := base.Snapshot()
	assert.Equal(t, int64(2), snap.Depth)
	assert.Equal(t, int64(2), snap.AddsTotal)
}
