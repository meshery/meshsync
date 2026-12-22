package output

import (
	"sync/atomic"
	"time"

	"k8s.io/client-go/util/workqueue"
)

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
