package output

import (
	"slices"
	"sync"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"k8s.io/client-go/util/workqueue"
)

const (
	// DefaultQueueName is the workqueue name registered with MetricsProvider.
	// client-go skips metrics registration when the name is empty.
	DefaultQueueName = "meshsync_output"

	// DefaultQueueWorkerCount is the default number of concurrent worker
	// goroutines draining queued discovery events.
	DefaultQueueWorkerCount = 4

	// DefaultQueueSize is the default maximum number of distinct pending keys
	// buffered before Add/Update events are dropped under backpressure.
	DefaultQueueSize = 2000

	// DefaultQueueDrainTimeout bounds Shutdown(true) so a wedged downstream
	// writer cannot hang discovery resync or process shutdown indefinitely.
	DefaultQueueDrainTimeout = 5 * time.Second

	// DefaultQueueDeleteBlockTimeout bounds how long a Delete waits for a free
	// slot when the queue is at capacity before being accepted anyway.
	DefaultQueueDeleteBlockTimeout = 5 * time.Second

	// DropReasonQueueFull is the reason passed to QueueMetrics.IncDrops when an
	// Add/Update event is dropped because the queue reached QueueSize.
	DropReasonQueueFull = "queue_full"

	defaultDropLogInterval = 100
)

// QueueConfig tunes QueuingWriter's concurrency, capacity, and shutdown bounds.
// Zero or negative values fall back to the package defaults.
type QueueConfig struct {
	Name               string
	WorkerCount        int
	QueueSize          int
	DrainTimeout       time.Duration
	DeleteBlockTimeout time.Duration
	Metrics            QueueMetrics
	RateLimiter        workqueue.TypedRateLimiter[queuedKey]
}

func normalizeQueueConfig(cfg QueueConfig) QueueConfig {
	if cfg.Name == "" {
		cfg.Name = DefaultQueueName
	}
	if cfg.WorkerCount <= 0 {
		cfg.WorkerCount = DefaultQueueWorkerCount
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultQueueSize
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = DefaultQueueDrainTimeout
	}
	if cfg.DeleteBlockTimeout <= 0 {
		cfg.DeleteBlockTimeout = DefaultQueueDeleteBlockTimeout
	}
	if isNil(cfg.Metrics) {
		cfg.Metrics = noopQueueMetrics{}
	}
	if isNil(cfg.RateLimiter) {
		cfg.RateLimiter = workqueue.DefaultTypedControllerRateLimiter[queuedKey]()
	}
	return cfg
}

// queuedKey uniquely identifies a Kubernetes resource across kinds and
// namespaces. It is comparable so it can be used directly as a map key and a
// client-go TypedRateLimitingInterface item.
type queuedKey struct {
	apiVersion string
	kind       string
	namespace  string
	name       string
}

func queuedKeyFor(obj model.KubernetesResource) queuedKey {
	key := queuedKey{
		apiVersion: obj.APIVersion,
		kind:       obj.Kind,
	}
	if obj.KubernetesResourceMeta != nil {
		key.namespace = obj.KubernetesResourceMeta.Namespace
		key.name = obj.KubernetesResourceMeta.Name
	}
	return key
}

type queuedEvent struct {
	obj    model.KubernetesResource
	evtype broker.EventType
	config config.PipelineConfig
	seq    uint64
}

// keyState retains every accepted Delete for a key in ascending sequence order
// alongside a single latest Add/Update slot. This lets rapid updates coalesce
// (latest wins) while ensuring no accepted Delete — including across multiple
// UID lifetimes of the same namespace/name — is overwritten or dropped.
type keyState struct {
	pendingDeletes []*queuedEvent
	latestUpsert   *queuedEvent
}

func (s *keyState) empty() bool {
	return len(s.pendingDeletes) == 0 && s.latestUpsert == nil
}

// QueuingWriter wraps an output.Writer behind a bounded, rate-limited
// client-go workqueue and a fixed worker pool so a slow or unavailable broker
// cannot stall informer event-processing goroutines.
type QueuingWriter struct {
	real    Writer
	log     logger.Handler
	cfg     QueueConfig
	metrics QueueMetrics
	queue   workqueue.TypedRateLimitingInterface[queuedKey]

	mu           sync.Mutex
	pending      map[queuedKey]*keyState
	inFlight     int
	seq          uint64
	dropCount    uint64
	closed       bool // admission closed: Write returns ErrQueueClosed
	forcedStop   bool // hard stop: workers stop dispatching further writes and retries
	stateChanged chan struct{}

	workersWg    sync.WaitGroup
	shutdownOnce sync.Once
}

var (
	_ Writer             = (*QueuingWriter)(nil)
	_ ShutdownableWriter = (*QueuingWriter)(nil)
)

// NewQueuingWriter constructs a QueuingWriter wrapping real and immediately
// starts cfg.WorkerCount worker goroutines draining the queue.
func NewQueuingWriter(real Writer, log logger.Handler, cfg QueueConfig) *QueuingWriter {
	return newQueuingWriter(real, log, cfg, true)
}

func newQueuingWriter(real Writer, log logger.Handler, cfg QueueConfig, startWorkers bool) *QueuingWriter {
	normalized := normalizeQueueConfig(cfg)
	q := workqueue.NewTypedRateLimitingQueueWithConfig(
		normalized.RateLimiter,
		workqueue.TypedRateLimitingQueueConfig[queuedKey]{
			Name:            normalized.Name,
			MetricsProvider: newWorkqueueMetricsAdapter(normalized.Metrics),
		},
	)

	w := &QueuingWriter{
		real:         real,
		log:          log,
		cfg:          normalized,
		metrics:      normalized.Metrics,
		queue:        q,
		pending:      make(map[queuedKey]*keyState),
		stateChanged: make(chan struct{}),
	}

	if startWorkers {
		w.startWorkers()
	}

	return w
}

func (w *QueuingWriter) startWorkers() {
	for range w.cfg.WorkerCount {
		w.workersWg.Add(1)
		go func() {
			defer w.workersWg.Done()
			w.runWorker()
		}()
	}
}

// Write enqueues a discovery event for asynchronous delivery to the downstream
// writer.
//
// Asymmetric overflow policy (load-bearing — do not collapse into one uniform
// rule):
//   - Existing keys already in w.pending always succeed (coalescing adds no
//     new map entry).
//   - New ADD/UPDATE keys when len(w.pending) >= QueueSize are dropped
//     immediately with a metric increment and rate-limited warning so informer
//     goroutines never stall under broker outage or rollout bursts.
//   - DELETE events are NEVER dropped: a lost delete causes permanent state
//     divergence in Meshery Server. At capacity, a new DELETE waits up to
//     DeleteBlockTimeout for a slot to open and is accepted anyway if the
//     timeout expires.
func (w *QueuingWriter) Write(
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) error {
	if w == nil || isNil(w.real) {
		return ErrNilOutputWriter()
	}

	key := queuedKeyFor(obj)

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return ErrQueueClosed()
	}

	if err, dropped := w.enforceCapacityLocked(key, evtype); err != nil || dropped {
		w.mu.Unlock()
		if dropped {
			w.metrics.IncDrops(DropReasonQueueFull)
		}
		return err
	}

	w.storeAndAddLocked(key, obj, evtype, cfg)
	w.mu.Unlock()
	return nil
}

// enforceCapacityLocked checks the QueueSize bound while w.mu is held. It
// returns (nil, true) when an Add/Update was dropped, (ErrQueueClosed, false)
// if Shutdown occurred while a Delete was waiting, or (nil, false) when the
// caller should proceed to enqueue.
func (w *QueuingWriter) enforceCapacityLocked(key queuedKey, evtype broker.EventType) (error, bool) {
	if _, exists := w.pending[key]; exists || len(w.pending) < w.cfg.QueueSize {
		return nil, false
	}

	if evtype != broker.Delete {
		w.dropCount++
		if w.dropCount == 1 || w.dropCount%defaultDropLogInterval == 0 {
			w.logWarnf(
				"meshsync: output work queue full (%d/%d); dropping %s event for %s/%s (%s) (total drops: %d)",
				len(w.pending), w.cfg.QueueSize, evtype, key.namespace, key.name, key.kind, w.dropCount,
			)
		}
		return nil, true
	}

	return w.waitForDeleteSlotLocked(key), false
}

// waitForDeleteSlotLocked waits up to DeleteBlockTimeout for queue capacity to
// open while w.mu is released across the select. On timeout it logs a warning
// and returns nil so the Delete is still enqueued rather than dropped.
func (w *QueuingWriter) waitForDeleteSlotLocked(key queuedKey) error {
	timer := time.NewTimer(w.cfg.DeleteBlockTimeout)
	defer timer.Stop()

	for !w.closed && len(w.pending) >= w.cfg.QueueSize {
		if _, exists := w.pending[key]; exists {
			return nil
		}
		ch := w.stateChanged
		w.mu.Unlock()

		select {
		case <-ch:
			w.mu.Lock()
		case <-timer.C:
			w.mu.Lock()
			if w.closed {
				return ErrQueueClosed()
			}
			w.logWarnf(
				"meshsync: output work queue still full after %s while waiting to enqueue DELETE for %s/%s (%s); accepting delete anyway",
				w.cfg.DeleteBlockTimeout, key.namespace, key.name, key.kind,
			)
			return nil
		}
	}

	if w.closed {
		return ErrQueueClosed()
	}
	return nil
}

func (w *QueuingWriter) storeAndAddLocked(
	key queuedKey,
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) {
	w.seq++
	ev := &queuedEvent{
		obj:    obj,
		evtype: evtype,
		config: cfg,
		seq:    w.seq,
	}

	st := w.pending[key]
	if st == nil {
		st = &keyState{}
		w.pending[key] = st
	}

	if evtype == broker.Delete {
		st.pendingDeletes = append(st.pendingDeletes, ev)
	} else {
		st.latestUpsert = ev
	}

	w.queue.Add(key)
}

func (w *QueuingWriter) notifyStateChangedLocked() {
	close(w.stateChanged)
	w.stateChanged = make(chan struct{})
}

func (w *QueuingWriter) runWorker() {
	for w.processNextItem() {
	}
}

func (w *QueuingWriter) processNextItem() bool {
	key, shutdown := w.queue.Get()
	if shutdown {
		return false
	}
	defer w.queue.Done(key)

	for {
		ev, isDelete, stopped := w.popNextEvent(key)
		if stopped {
			return false
		}
		if ev == nil {
			return true
		}

		if err := w.real.Write(ev.obj, ev.evtype, ev.config); err != nil {
			w.logWarnf(
				"meshsync: queued write failed for %s/%s (%s, %s), will retry: %v",
				key.namespace, key.name, key.kind, ev.evtype, err,
			)
			w.finishFailedEvent(key, ev, isDelete)
			return true
		}

		w.queue.Forget(key)
		if !w.finishSucceededEvent(key) {
			return true
		}
	}
}

// popNextEvent removes and returns the chronologically earliest pending event
// for key while incrementing inFlight under the same lock so Shutdown(true)
// never observes an empty pending map while an event is actively being written.
func (w *QueuingWriter) popNextEvent(key queuedKey) (*queuedEvent, bool, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.forcedStop {
		return nil, false, true
	}

	st := w.pending[key]
	if st == nil {
		return nil, false, false
	}

	var ev *queuedEvent
	var isDelete bool

	if len(st.pendingDeletes) > 0 && (st.latestUpsert == nil || st.pendingDeletes[0].seq < st.latestUpsert.seq) {
		ev = st.pendingDeletes[0]
		st.pendingDeletes = st.pendingDeletes[1:]
		isDelete = true
	} else if st.latestUpsert != nil {
		ev = st.latestUpsert
		st.latestUpsert = nil
	}

	if st.empty() {
		delete(w.pending, key)
		w.notifyStateChangedLocked()
	}

	if ev != nil {
		w.inFlight++
	}

	return ev, isDelete, false
}

// finishFailedEvent restores a failed event and schedules a rate-limited retry
// unless forcedStop has already been triggered (admission closure alone keeps
// accepted events retryable during Shutdown(true)). Delete events are restored
// in their original sequence position so no accepted Delete is ever discarded.
func (w *QueuingWriter) finishFailedEvent(key queuedKey, ev *queuedEvent, isDelete bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.inFlight--
	if w.forcedStop {
		w.notifyStateChangedLocked()
		return
	}

	st := w.pending[key]
	if st == nil {
		st = &keyState{}
		w.pending[key] = st
	}

	if isDelete {
		insertDeleteBySeq(st, ev)
	} else if st.latestUpsert == nil {
		st.latestUpsert = ev
	}

	w.queue.AddRateLimited(key)
	w.notifyStateChangedLocked()
}

func insertDeleteBySeq(st *keyState, ev *queuedEvent) {
	idx, _ := slices.BinarySearchFunc(st.pendingDeletes, ev.seq, func(item *queuedEvent, target uint64) int {
		if item.seq < target {
			return -1
		}
		if item.seq > target {
			return 1
		}
		return 0
	})
	st.pendingDeletes = slices.Insert(st.pendingDeletes, idx, ev)
}

// finishSucceededEvent marks the in-flight write complete and returns true if
// another event for key should be drained immediately before releasing the key.
func (w *QueuingWriter) finishSucceededEvent(key queuedKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.inFlight--
	w.notifyStateChangedLocked()

	if w.forcedStop {
		return false
	}
	return w.pending[key] != nil
}

// Shutdown stops accepting new writes and shuts down the worker pool.
//
// When drain is true, Shutdown keeps the underlying workqueue open up to
// cfg.DrainTimeout so both already-queued items and delayed retries can finish.
// Once all accepted work finishes — or if DrainTimeout expires — forcedStop is
// set so no further queued work is dispatched and ShutDown() closes client-go's
// internal delaying loop and heartbeat ticker cleanly.
func (w *QueuingWriter) Shutdown(drain bool) {
	if w == nil {
		return
	}

	w.shutdownOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		if !drain {
			w.forcedStop = true
		}
		w.notifyStateChangedLocked()
		w.mu.Unlock()

		timedOut := false
		if drain {
			timedOut = !w.waitForDrain()
		}

		w.mu.Lock()
		w.forcedStop = true
		w.notifyStateChangedLocked()
		w.mu.Unlock()

		// Always call ShutDown() so client-go's delayingType closes its
		// waitingLoop goroutine and heartbeat ticker without leaking.
		w.queue.ShutDown()

		if timedOut {
			w.logWarnf("meshsync: output work queue shutdown timed out after %s; forcing stop", w.cfg.DrainTimeout)
			return
		}

		w.waitForWorkers()
	})
}

func (w *QueuingWriter) waitForDrain() bool {
	timer := time.NewTimer(w.cfg.DrainTimeout)
	defer timer.Stop()

	w.mu.Lock()
	for len(w.pending) > 0 || w.inFlight > 0 {
		ch := w.stateChanged
		w.mu.Unlock()

		select {
		case <-ch:
			w.mu.Lock()
		case <-timer.C:
			return false
		}
	}
	w.mu.Unlock()
	return true
}

func (w *QueuingWriter) waitForWorkers() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.workersWg.Wait()
	}()

	timer := time.NewTimer(w.cfg.DrainTimeout)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		w.logWarnf("meshsync: timed out waiting for output workers to exit after %s", w.cfg.DrainTimeout)
	}
}

func (w *QueuingWriter) logWarnf(format string, args ...any) {
	if isNil(w.log) {
		return
	}
	w.log.Warnf(format, args...)
}
