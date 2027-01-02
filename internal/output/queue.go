package output

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/nats-io/nats.go"
	"k8s.io/client-go/util/workqueue"
)

const (
	// DefaultQueueName is the workqueue name registered with MetricsProvider.
	// client-go skips metrics registration when the name is empty.
	DefaultQueueName = "meshsync_output"

	// DefaultQueueWorkerCount is the default number of concurrent worker
	// goroutines draining queued discovery events.
	DefaultQueueWorkerCount = 4

	// DefaultQueueSize is the default soft cap on distinct pending keys used to
	// bound Add/Update admission under backpressure. Because Delete events are
	// never dropped, retained Deletes (across keys or repeated UID lifetimes of
	// the same key during a sustained outage) can exceed QueueSize.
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

	// DropReasonTooLarge is used when an Add/Update is over the NATS size limit.
	DropReasonTooLarge = "too_large"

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
// alongside a single latest Add/Update slot and an optional retryAfter gate.
// Rapid updates coalesce (latest wins), every accepted Delete stays deliverable
// across UID lifetimes, and retryAfter prevents same-key dirty wakeups from
// defeating rate-limiter backoff.
type keyState struct {
	pendingDeletes []*queuedEvent
	latestUpsert   *queuedEvent
	retryAfter     time.Time
}

func (s *keyState) empty() bool {
	return len(s.pendingDeletes) == 0 && s.latestUpsert == nil
}

func (s *keyState) hasDeleteAfter(seq uint64) bool {
	for _, d := range s.pendingDeletes {
		if d.seq > seq {
			return true
		}
	}
	return false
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

	mu             sync.Mutex
	pending        map[queuedKey]*keyState
	waitingDeletes map[queuedKey][]uint64
	inFlight       int
	seq            uint64
	dropCount      uint64
	closed         bool      // admission closed: Write returns ErrQueueClosed
	forcedStop     bool      // hard stop: workers stop dispatching further writes and retries
	drainDeadline  time.Time // single absolute deadline shared by drain, workers, and cleanup
	stateChanged   chan struct{}

	// Too large drops per resource, cleared once it is sent. Guarded by mu.
	bigDrops map[queuedKey]uint64

	// Sequence of the last capacity-dropped Add for each key. Guarded by mu.
	capacityDrops map[queuedKey]uint64

	workersWg    sync.WaitGroup
	shutdownOnce sync.Once

	// Optional test hook replacing time.NewTimer in waitForDeleteSlotLocked.
	newDeleteWaitTimer func(d time.Duration) (<-chan time.Time, func())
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
		real:           real,
		log:            log,
		cfg:            normalized,
		metrics:        normalized.Metrics,
		queue:          q,
		pending:        make(map[queuedKey]*keyState),
		waitingDeletes: make(map[queuedKey][]uint64),
		bigDrops:       make(map[queuedKey]uint64),
		capacityDrops:  make(map[queuedKey]uint64),
		stateChanged:   make(chan struct{}),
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
//     goroutines never stall under broker outage or rollout bursts. Write then
//     returns ErrQueueFull, so the caller can send the event again.
//   - DELETE events are NEVER dropped: a lost delete causes permanent state
//     divergence in Meshery Server. At capacity, a new DELETE waits up to
//     DeleteBlockTimeout for a slot to open and is accepted anyway if the
//     timeout expires. Consequently, QueueSize bounds Add/Update memory only;
//     retained Delete payloads are intentionally unbounded during a sustained
//     outage rather than dropped.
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

	// Assign sequence number before releasing w.mu in waitForDeleteSlotLocked so
	// a concurrent Add/Update arriving while a Delete waits cannot overtake it.
	w.seq++
	seq := w.seq

	if err, dropped := w.enforceCapacityLocked(key, evtype, seq); err != nil || dropped {
		w.mu.Unlock()
		if dropped {
			w.metrics.IncDrops(DropReasonQueueFull)
			return ErrQueueFull()
		}
		return err
	}

	w.storeAndAddLocked(key, obj, evtype, cfg, seq)
	w.mu.Unlock()
	return nil
}

// enforceCapacityLocked checks the QueueSize bound while w.mu is held. It
// returns (nil, true) when an Add/Update was dropped, (ErrQueueClosed, false)
// if Shutdown occurred while a Delete was waiting, or (nil, false) when the
// caller should proceed to enqueue.
func (w *QueuingWriter) enforceCapacityLocked(key queuedKey, evtype broker.EventType, seq uint64) (error, bool) {
	if _, exists := w.pending[key]; exists || len(w.pending) < w.cfg.QueueSize {
		return nil, false
	}

	if evtype != broker.Delete {
		if evtype == broker.Add {
			w.capacityDrops[key] = seq
		}
		w.dropCount++
		if w.dropCount == 1 || w.dropCount%defaultDropLogInterval == 0 {
			w.logWarnf(
				"meshsync: output work queue full (%d/%d); dropping %s event for %s/%s (%s) (total drops: %d)",
				len(w.pending), w.cfg.QueueSize, evtype, key.namespace, key.name, key.kind, w.dropCount,
			)
		}
		return nil, true
	}

	return w.waitForDeleteSlotLocked(key, seq), false
}

func (w *QueuingWriter) addWaitingDeleteLocked(key queuedKey, seq uint64) {
	w.waitingDeletes[key] = append(w.waitingDeletes[key], seq)
}

func (w *QueuingWriter) removeWaitingDeleteLocked(key queuedKey, seq uint64, wakePending bool) {
	seqs := w.waitingDeletes[key]
	for i, s := range seqs {
		if s == seq {
			seqs = slices.Delete(seqs, i, i+1)
			break
		}
	}
	if len(seqs) == 0 {
		delete(w.waitingDeletes, key)
	} else {
		w.waitingDeletes[key] = seqs
	}
	if wakePending {
		if st := w.pending[key]; st != nil && (st.retryAfter.IsZero() || !time.Now().Before(st.retryAfter)) {
			w.queue.Add(key)
		}
	}
}

func (w *QueuingWriter) minWaitingDeleteSeqLocked(key queuedKey) (uint64, bool) {
	seqs := w.waitingDeletes[key]
	if len(seqs) == 0 {
		return 0, false
	}
	return slices.Min(seqs), true
}

func (w *QueuingWriter) startDeleteWaitTimer(d time.Duration) (<-chan time.Time, func()) {
	if w.newDeleteWaitTimer != nil {
		return w.newDeleteWaitTimer(d)
	}
	timer := time.NewTimer(d)
	return timer.C, func() { timer.Stop() }
}

// waitForDeleteSlotLocked waits up to DeleteBlockTimeout for queue capacity to
// open while w.mu is released across the select. Its pre-assigned seq is held
// in w.waitingDeletes so later upserts for the same key cannot dispatch before
// this Delete is enqueued. On timeout it rechecks whether the key became
// pending before logging a warning and returning nil so the Delete is still
// enqueued rather than dropped.
func (w *QueuingWriter) waitForDeleteSlotLocked(key queuedKey, seq uint64) error {
	w.addWaitingDeleteLocked(key, seq)
	timerC, stopTimer := w.startDeleteWaitTimer(w.cfg.DeleteBlockTimeout)
	defer stopTimer()

	for !w.closed && len(w.pending) >= w.cfg.QueueSize {
		if _, exists := w.pending[key]; exists {
			w.removeWaitingDeleteLocked(key, seq, false)
			return nil
		}
		ch := w.stateChanged
		w.mu.Unlock()

		select {
		case <-ch:
			w.mu.Lock()
		case <-timerC:
			w.mu.Lock()
			if w.closed {
				w.removeWaitingDeleteLocked(key, seq, true)
				return ErrQueueClosed()
			}
			if _, exists := w.pending[key]; exists || len(w.pending) < w.cfg.QueueSize {
				w.removeWaitingDeleteLocked(key, seq, false)
				return nil
			}
			w.logWarnf(
				"meshsync: output work queue still full after %s while waiting to enqueue DELETE for %s/%s (%s); accepting delete anyway",
				w.cfg.DeleteBlockTimeout, key.namespace, key.name, key.kind,
			)
			w.removeWaitingDeleteLocked(key, seq, false)
			return nil
		}
	}

	if w.closed {
		w.removeWaitingDeleteLocked(key, seq, true)
		return ErrQueueClosed()
	}
	w.removeWaitingDeleteLocked(key, seq, false)
	return nil
}

func (w *QueuingWriter) storeAndAddLocked(
	key queuedKey,
	obj model.KubernetesResource,
	evtype broker.EventType,
	cfg config.PipelineConfig,
	seq uint64,
) {
	ev := &queuedEvent{
		obj:    obj,
		evtype: evtype,
		config: cfg,
		seq:    seq,
	}

	st := w.pending[key]
	created := false
	if st == nil {
		st = &keyState{}
		w.pending[key] = st
		created = true
	}

	if evtype == broker.Delete {
		// Insert in ascending seq order because a parked Delete can finish
		// waiting after a newer same-key Delete was already enqueued.
		insertDeleteBySeq(st, ev)
		w.supersedeBackedOffUpsertLocked(key, st, seq)
	} else {
		// Meshery ignores an Update for a resource it doesn't have, so an unsent Add stays an Add.
		if st.latestUpsert != nil && st.latestUpsert.evtype == broker.Add {
			ev.evtype = broker.Add
		}
		st.latestUpsert = ev
	}

	if created {
		// Wake other Delete waiters for this same key now that it exists in pending.
		w.notifyStateChangedLocked()
	}

	// Only mark the key ready immediately when it is not currently backing off;
	// an active retryAfter already has a delayed wakeup scheduled in workqueue.
	if st.retryAfter.IsZero() || !time.Now().Before(st.retryAfter) {
		w.queue.Add(key)
	}
}

// supersedeBackedOffUpsertLocked drops a superseded Add/Update that is
// currently stalled in retryAfter backoff so an incoming Delete does not wait
// up to the max backoff delay (or resurrect the object on recovery). Upserts
// that are not backing off keep normal Add-then-Delete ordering.
func (w *QueuingWriter) supersedeBackedOffUpsertLocked(key queuedKey, st *keyState, deleteSeq uint64) {
	if st.retryAfter.IsZero() || !time.Now().Before(st.retryAfter) {
		return
	}
	if st.latestUpsert == nil || st.latestUpsert.seq >= deleteSeq {
		return
	}
	if len(st.pendingDeletes) == 0 || st.pendingDeletes[0].seq != deleteSeq {
		return
	}
	if minWaitSeq, hasWait := w.minWaitingDeleteSeqLocked(key); hasWait && minWaitSeq < deleteSeq {
		return
	}
	st.latestUpsert = nil
	st.retryAfter = time.Time{}
	w.queue.Forget(key)
	w.queue.Add(key)
}

func (w *QueuingWriter) notifyStateChangedLocked() {
	close(w.stateChanged)
	w.stateChanged = make(chan struct{})
}

func (w *QueuingWriter) isStoppedLocked() bool {
	return w.forcedStop || (!w.drainDeadline.IsZero() && !time.Now().Before(w.drainDeadline))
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

		err := w.send(ev)
		switch {
		case err == nil:
			w.clearDropMarkers(key, ev.seq)
		case !isDelete && isTooLarge(err):
			// It will never fit, so drop it and move on to the next event.
			w.recordBigDrop(key, ev.evtype)
		default:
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

// send writes ev. A delete that is too large is sent again with only what identifies
// the resource, and ev keeps that small copy for any later retry. Nothing is sent again
// once the queue has stopped.
func (w *QueuingWriter) send(ev *queuedEvent) error {
	err := w.real.Write(ev.obj, ev.evtype, ev.config)
	if ev.evtype != broker.Delete || !isTooLarge(err) {
		return err
	}

	w.mu.Lock()
	stopped := w.isStoppedLocked()
	w.mu.Unlock()
	if stopped {
		return err
	}

	ev.obj = identityOnly(ev.obj)
	return w.real.Write(ev.obj, ev.evtype, ev.config)
}

// isTooLarge also matches on text because MeshKit does not wrap the NATS error.
func isTooLarge(err error) bool {
	return err != nil && (errors.Is(err, nats.ErrMaxPayload) || strings.Contains(err.Error(), nats.ErrMaxPayload.Error()))
}

// identityOnly returns a copy with just the fields Meshery needs to delete the resource.
func identityOnly(obj model.KubernetesResource) model.KubernetesResource {
	var small model.KubernetesResource
	small.ID = obj.ID
	small.APIVersion = obj.APIVersion
	small.Kind = obj.Kind
	small.Model = obj.Model
	small.ClusterID = obj.ClusterID
	if meta := obj.KubernetesResourceMeta; meta != nil {
		small.KubernetesResourceMeta = &model.KubernetesResourceObjectMeta{
			ID:              meta.ID,
			Name:            meta.Name,
			Namespace:       meta.Namespace,
			Uid:             meta.Uid,
			ResourceVersion: meta.ResourceVersion,
			ClusterID:       meta.ClusterID,
		}
	}
	return small
}

// recordBigDrop logs the first drop for each resource and then every 100th.
func (w *QueuingWriter) recordBigDrop(key queuedKey, evtype broker.EventType) {
	w.metrics.IncDrops(DropReasonTooLarge)

	w.mu.Lock()
	w.bigDrops[key]++
	drops := w.bigDrops[key]
	w.mu.Unlock()

	if drops == 1 || drops%defaultDropLogInterval == 0 {
		w.logWarnf(
			"meshsync: %s for %s (%s) is over the NATS message size limit, dropping it (drops: %d); "+
				"it will not be updated in Meshery until it gets smaller, or the NATS limit is raised and a resync is run",
			evtype, strings.TrimPrefix(key.namespace+"/"+key.name, "/"), key.kind, drops,
		)
	}
}

func (w *QueuingWriter) hasEarlierCapacityDropLocked(key queuedKey, seq uint64) bool {
	droppedAt, ok := w.capacityDrops[key]
	return ok && droppedAt < seq
}

func (w *QueuingWriter) clearDropMarkers(key queuedKey, sentSeq uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.bigDrops, key)
	// A new Add may have been dropped while an older send was in flight.
	if w.hasEarlierCapacityDropLocked(key, sentSeq) {
		delete(w.capacityDrops, key)
	}
}

// popNextEvent removes and returns the chronologically earliest pending event
// for key while incrementing inFlight under the same lock so Shutdown(true)
// never observes an empty pending map while an event is actively being written.
// If the key is still within its retryAfter backoff window, popNextEvent leaves
// all pending events untouched so an early dirty wakeup cannot bypass backoff.
func (w *QueuingWriter) popNextEvent(key queuedKey) (*queuedEvent, bool, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.popNextEventLocked(key)
}

func (w *QueuingWriter) popNextEventLocked(key queuedKey) (*queuedEvent, bool, bool) {
	if w.isStoppedLocked() {
		return nil, false, true
	}

	st := w.pending[key]
	if st == nil {
		return nil, false, false
	}

	if !st.retryAfter.IsZero() {
		if remaining := time.Until(st.retryAfter); remaining > 0 {
			w.queue.AddAfter(key, remaining)
			return nil, false, false
		}
		st.retryAfter = time.Time{}
	}

	minWaitSeq, hasWait := w.minWaitingDeleteSeqLocked(key)
	ev, isDelete := takeEarliestEvent(st, minWaitSeq, hasWait)
	if st.empty() {
		delete(w.pending, key)
		w.notifyStateChangedLocked()
	}

	if ev != nil {
		w.inFlight++
		// A too-large or capacity-dropped Add means Meshery may not have this resource yet.
		if !isDelete {
			if w.hasEarlierCapacityDropLocked(key, ev.seq) || w.bigDrops[key] > 0 {
				ev.evtype = broker.Add
			}
		}
	}

	return ev, isDelete, false
}

func takeEarliestEvent(st *keyState, minWaitSeq uint64, hasWait bool) (*queuedEvent, bool) {
	if len(st.pendingDeletes) > 0 && (st.latestUpsert == nil || st.pendingDeletes[0].seq < st.latestUpsert.seq) {
		if hasWait && minWaitSeq < st.pendingDeletes[0].seq {
			return nil, false
		}
		ev := st.pendingDeletes[0]
		st.pendingDeletes = st.pendingDeletes[1:]
		return ev, true
	}
	if st.latestUpsert != nil {
		if hasWait && minWaitSeq < st.latestUpsert.seq {
			return nil, false
		}
		ev := st.latestUpsert
		st.latestUpsert = nil
		return ev, false
	}
	return nil, false
}

// finishFailedEvent restores a failed event and schedules a rate-limited retry
// unless forcedStop or drainDeadline has been reached.
//
// Two load-bearing rules:
//   - A failed Add/Update is dropped if any pending Delete for the same key has
//     seq > ev.seq (whether that Delete arrived while queued, in flight, or
//     during retry backoff), so a persistently failing upsert can never block a
//     subsequent Delete. A Delete with seq < ev.seq belongs to an earlier UID
//     lifetime and does not supersede the upsert.
//   - Retries record st.retryAfter before calling queue.AddAfter(key, delay) so
//     an early dirty wakeup from a concurrent same-key Write cannot bypass the
//     rate limiter's backoff delay.
func (w *QueuingWriter) finishFailedEvent(key queuedKey, ev *queuedEvent, isDelete bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.inFlight--
	if w.isStoppedLocked() {
		w.notifyStateChangedLocked()
		return
	}

	st := w.pending[key]
	if !isDelete && st != nil && st.hasDeleteAfter(ev.seq) {
		// Superseded by a newer Delete for this key: drop the failed upsert,
		// reset backoff, and ensure the pending Delete runs.
		st.retryAfter = time.Time{}
		w.queue.Forget(key)
		w.queue.Add(key)
		w.notifyStateChangedLocked()
		return
	}

	if st == nil {
		st = &keyState{}
		w.pending[key] = st
	}

	switch {
	case isDelete:
		insertDeleteBySeq(st, ev)
	case st.latestUpsert == nil:
		st.latestUpsert = ev
	case ev.evtype == broker.Add:
		// The Add never got out, so the newer event has to be the Add.
		st.latestUpsert.evtype = broker.Add
	}

	delay := w.cfg.RateLimiter.When(key)
	st.retryAfter = time.Now().Add(delay)
	w.queue.AddAfter(key, delay)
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

// finishSucceededEvent marks the in-flight write complete (sent, or dropped as
// too large) and returns true if another event for key should be drained
// immediately before releasing the key.
func (w *QueuingWriter) finishSucceededEvent(key queuedKey) bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.inFlight--
	w.notifyStateChangedLocked()

	if w.isStoppedLocked() {
		return false
	}
	return w.pending[key] != nil
}

// Shutdown stops accepting new writes and shuts down the worker pool.
//
// When drain is true, Shutdown records a single absolute deadline
// (now + cfg.DrainTimeout) shared across draining, worker event claiming, and
// worker exit cleanup. While before the deadline, already-accepted items and
// delayed retries continue draining. Once everything drains — or the deadline
// expires — forcedStop is set and ShutDown() closes client-go's delaying loop
// and heartbeat ticker cleanly.
func (w *QueuingWriter) Shutdown(drain bool) {
	if w == nil {
		return
	}

	w.shutdownOnce.Do(func() {
		deadline := time.Now().Add(w.cfg.DrainTimeout)

		w.mu.Lock()
		w.closed = true
		if drain {
			w.drainDeadline = deadline
		} else {
			w.forcedStop = true
		}
		w.notifyStateChangedLocked()
		w.mu.Unlock()

		timedOut := false
		if drain {
			timedOut = !w.waitForDrain(deadline)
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

		w.waitForWorkers(deadline)
	})
}

func (w *QueuingWriter) waitForDrain(deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		w.mu.Lock()
		drained := len(w.pending) == 0 && w.inFlight == 0
		w.mu.Unlock()
		return drained
	}

	timer := time.NewTimer(remaining)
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

func (w *QueuingWriter) waitForWorkers(deadline time.Time) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.workersWg.Wait()
	}()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		select {
		case <-done:
		default:
			w.logWarnf("meshsync: timed out waiting for output workers to exit within %s", w.cfg.DrainTimeout)
		}
		return
	}

	timer := time.NewTimer(remaining)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		w.logWarnf("meshsync: timed out waiting for output workers to exit within %s", w.cfg.DrainTimeout)
	}
}

func (w *QueuingWriter) logWarnf(format string, args ...any) {
	if isNil(w.log) {
		return
	}
	w.log.Warnf(format, args...)
}
