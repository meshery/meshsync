package output

import (
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/client-go/util/workqueue"
)

// QueueMetricsSnapshot is a point-in-time, read-only snapshot of queue
// telemetry for exposition endpoints such as GET /metrics.
type QueueMetricsSnapshot struct {
	Depth               int64
	AddsTotal           int64
	RetriesTotal        int64
	DropsByReason       map[string]int64
	LatencyCount        int64
	LatencySecondsSum   float64
	WorkDurationCount   int64
	WorkDurationSeconds float64
}

// AtomicQueueMetrics is a lightweight, zero-dependency QueueMetrics
// implementation backed by atomics and a small mutex-protected drop-reason map.
// Counters stay monotonic when reused across QueuingWriter resyncs while Depth
// reflects the latest queue depth reported by workqueue.
type AtomicQueueMetrics struct {
	depth             atomic.Int64
	adds              atomic.Int64
	retries           atomic.Int64
	latencyCount      atomic.Int64
	latencyNanos      atomic.Int64
	workDurationCount atomic.Int64
	workDurationNanos atomic.Int64

	dropsMu sync.Mutex
	drops   map[string]int64
}

// NewAtomicQueueMetrics returns a ready-to-use AtomicQueueMetrics recorder.
func NewAtomicQueueMetrics() *AtomicQueueMetrics {
	return &AtomicQueueMetrics{drops: make(map[string]int64)}
}

func (m *AtomicQueueMetrics) SetDepth(depth int) {
	if m == nil {
		return
	}
	m.depth.Store(int64(depth))
}

func (m *AtomicQueueMetrics) IncAdds() {
	if m == nil {
		return
	}
	m.adds.Add(1)
}

func (m *AtomicQueueMetrics) ObserveLatency(d time.Duration) {
	if m == nil {
		return
	}
	m.latencyCount.Add(1)
	m.latencyNanos.Add(d.Nanoseconds())
}

func (m *AtomicQueueMetrics) ObserveWorkDuration(d time.Duration) {
	if m == nil {
		return
	}
	m.workDurationCount.Add(1)
	m.workDurationNanos.Add(d.Nanoseconds())
}

func (m *AtomicQueueMetrics) IncRetries() {
	if m == nil {
		return
	}
	m.retries.Add(1)
}

func (m *AtomicQueueMetrics) IncDrops(reason string) {
	if m == nil {
		return
	}
	m.dropsMu.Lock()
	if m.drops == nil {
		m.drops = make(map[string]int64)
	}
	m.drops[reason]++
	m.dropsMu.Unlock()
}

// Snapshot returns a copy of the recorded queue counters and gauges.
func (m *AtomicQueueMetrics) Snapshot() QueueMetricsSnapshot {
	if m == nil {
		return QueueMetricsSnapshot{DropsByReason: map[string]int64{}}
	}
	m.dropsMu.Lock()
	drops := make(map[string]int64, len(m.drops))
	maps.Copy(drops, m.drops)
	m.dropsMu.Unlock()

	return QueueMetricsSnapshot{
		Depth:               m.depth.Load(),
		AddsTotal:           m.adds.Load(),
		RetriesTotal:        m.retries.Load(),
		DropsByReason:       drops,
		LatencyCount:        m.latencyCount.Load(),
		LatencySecondsSum:   time.Duration(m.latencyNanos.Load()).Seconds(),
		WorkDurationCount:   m.workDurationCount.Load(),
		WorkDurationSeconds: time.Duration(m.workDurationNanos.Load()).Seconds(),
	}
}

// ScopedQueueMetrics returns a QueueMetrics view that forwards cumulative
// counters and observations to m while scoping SetDepth updates to the returned
// handle. Calling deactivate stops further SetDepth writes from this handle so
// a retired queue whose drain timed out cannot overwrite a replacement queue's
// depth gauge.
func (m *AtomicQueueMetrics) ScopedQueueMetrics() (QueueMetrics, func()) {
	s := &scopedDepthMetrics{base: m}
	s.active.Store(true)
	return s, func() { s.active.Store(false) }
}

type scopedDepthMetrics struct {
	base   *AtomicQueueMetrics
	active atomic.Bool
}

func (s *scopedDepthMetrics) SetDepth(depth int) {
	if s.active.Load() {
		s.base.SetDepth(depth)
	}
}

func (s *scopedDepthMetrics) IncAdds()                            { s.base.IncAdds() }
func (s *scopedDepthMetrics) ObserveLatency(d time.Duration)      { s.base.ObserveLatency(d) }
func (s *scopedDepthMetrics) ObserveWorkDuration(d time.Duration) { s.base.ObserveWorkDuration(d) }
func (s *scopedDepthMetrics) IncRetries()                         { s.base.IncRetries() }
func (s *scopedDepthMetrics) IncDrops(reason string)              { s.base.IncDrops(reason) }

// QueueMetrics receives operational signals from QueuingWriter without coupling
// MeshSync's output layer to a specific metrics backend (such as Prometheus).
// A future /metrics server can supply a concrete implementation while tests and
// default builds use a lightweight or no-op implementation.
type QueueMetrics interface {
	SetDepth(depth int)
	IncAdds()
	ObserveLatency(d time.Duration)
	ObserveWorkDuration(d time.Duration)
	IncRetries()
	IncDrops(reason string)
}

type noopQueueMetrics struct{}

func (noopQueueMetrics) SetDepth(int)                      {}
func (noopQueueMetrics) IncAdds()                          {}
func (noopQueueMetrics) ObserveLatency(time.Duration)      {}
func (noopQueueMetrics) ObserveWorkDuration(time.Duration) {}
func (noopQueueMetrics) IncRetries()                       {}
func (noopQueueMetrics) IncDrops(string)                   {}

// workqueueMetricsAdapter bridges QueueMetrics to client-go's
// workqueue.MetricsProvider so workqueue internal depth, add, latency,
// work-duration, and retry events flow into QueueMetrics.
type workqueueMetricsAdapter struct {
	metrics QueueMetrics
}

func newWorkqueueMetricsAdapter(m QueueMetrics) workqueue.MetricsProvider {
	return workqueueMetricsAdapter{metrics: m}
}

func (a workqueueMetricsAdapter) NewDepthMetric(_ string) workqueue.GaugeMetric {
	return &depthGaugeMetric{metrics: a.metrics}
}

func (a workqueueMetricsAdapter) NewAddsMetric(_ string) workqueue.CounterMetric {
	return counterFunc(a.metrics.IncAdds)
}

func (a workqueueMetricsAdapter) NewLatencyMetric(_ string) workqueue.HistogramMetric {
	return histogramFunc(func(v float64) {
		a.metrics.ObserveLatency(time.Duration(v * float64(time.Second)))
	})
}

func (a workqueueMetricsAdapter) NewWorkDurationMetric(_ string) workqueue.HistogramMetric {
	return histogramFunc(func(v float64) {
		a.metrics.ObserveWorkDuration(time.Duration(v * float64(time.Second)))
	})
}

func (a workqueueMetricsAdapter) NewUnfinishedWorkSecondsMetric(_ string) workqueue.SettableGaugeMetric {
	return noopSettableGauge{}
}

func (a workqueueMetricsAdapter) NewLongestRunningProcessorSecondsMetric(_ string) workqueue.SettableGaugeMetric {
	return noopSettableGauge{}
}

func (a workqueueMetricsAdapter) NewRetriesMetric(_ string) workqueue.CounterMetric {
	return counterFunc(a.metrics.IncRetries)
}

type depthGaugeMetric struct {
	current atomic.Int64
	metrics QueueMetrics
}

func (g *depthGaugeMetric) Inc() {
	g.metrics.SetDepth(int(g.current.Add(1)))
}

func (g *depthGaugeMetric) Dec() {
	g.metrics.SetDepth(int(g.current.Add(-1)))
}

type counterFunc func()

func (f counterFunc) Inc() { f() }

type histogramFunc func(float64)

func (f histogramFunc) Observe(v float64) { f(v) }

type noopSettableGauge struct{}

func (noopSettableGauge) Set(float64) {}
