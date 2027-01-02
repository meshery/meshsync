package pipeline

import "sync/atomic"

// EventStatsSnapshot is a read-only snapshot of Kubernetes informer event
// counters for exposition endpoints such as GET /metrics. It contains numeric
// counters only - no resource names, namespaces, UIDs, or raw errors.
type EventStatsSnapshot struct {
	Added               int64
	Updated             int64
	Deleted             int64
	SuppressedUnchanged int64
	InvalidObject       int64
	PublishErrors       int64
}

// EventStats tracks informer boundary events using lock-free atomic counters.
// All methods are safe on a nil receiver so existing callers and tests without
// metrics remain no-ops. One instance should be owned per discovery Handler and
// shared across pipeline rebuilds on resync (never as package-level state).
type EventStats struct {
	added               atomic.Int64
	updated             atomic.Int64
	deleted             atomic.Int64
	suppressedUnchanged atomic.Int64
	invalidObject       atomic.Int64
	publishErrors       atomic.Int64
}

// NewEventStats returns a ready-to-use EventStats recorder.
func NewEventStats() *EventStats {
	return &EventStats{}
}

func (s *EventStats) recordAdded() {
	if s != nil {
		s.added.Add(1)
	}
}

func (s *EventStats) recordUpdated() {
	if s != nil {
		s.updated.Add(1)
	}
}

func (s *EventStats) recordDeleted() {
	if s != nil {
		s.deleted.Add(1)
	}
}

func (s *EventStats) recordSuppressedUnchanged() {
	if s != nil {
		s.suppressedUnchanged.Add(1)
	}
}

func (s *EventStats) recordInvalidObject() {
	if s != nil {
		s.invalidObject.Add(1)
	}
}

func (s *EventStats) recordPublishError() {
	if s != nil {
		s.publishErrors.Add(1)
	}
}

// Snapshot returns a point-in-time copy of all informer event counters.
func (s *EventStats) Snapshot() EventStatsSnapshot {
	if s == nil {
		return EventStatsSnapshot{}
	}
	return EventStatsSnapshot{
		Added:               s.added.Load(),
		Updated:             s.updated.Load(),
		Deleted:             s.deleted.Load(),
		SuppressedUnchanged: s.suppressedUnchanged.Load(),
		InvalidObject:       s.invalidObject.Load(),
		PublishErrors:       s.publishErrors.Load(),
	}
}
