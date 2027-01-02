package pipeline

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

func testPodObj(name, rv string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("Pod")
	obj.SetNamespace("default")
	obj.SetName(name)
	obj.SetResourceVersion(rv)
	return obj
}

func TestEventStats_Handlers(t *testing.T) {
	var nilStats *EventStats
	assert.Equal(t, EventStatsSnapshot{}, nilStats.Snapshot())
	nilStats.recordAdded()
	nilStats.recordUpdated()
	nilStats.recordDeleted()
	nilStats.recordSuppressedUnchanged()
	nilStats.recordInvalidObject()
	nilStats.recordPublishError()

	stats := NewEventStats()
	var publishErr error
	step := &RegisterInformer{
		config: internalconfig.PipelineConfig{
			Name:      "pods.v1.",
			Events:    []string{"ADDED", "MODIFIED", "DELETED"},
			PublishTo: "meshsync",
		},
		eventStats: stats,
		emit: func(_ model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
			return publishErr
		},
	}
	handlers := step.GetEventHandlers()

	// Invalid/nil objects across all 3 callbacks.
	handlers.AddFunc(nil)
	handlers.UpdateFunc(testPodObj("p1", "1"), "not-an-object")
	handlers.DeleteFunc(struct{}{})

	// Successful add, changed update, suppressed unchanged-RV update, update
	// with unreadable oldObj (!oldOK, still counted as updated), and delete.
	handlers.AddFunc(testPodObj("p1", "1"))
	handlers.UpdateFunc(testPodObj("p1", "1"), testPodObj("p1", "2"))
	handlers.UpdateFunc(testPodObj("p1", "2"), testPodObj("p1", "2"))
	handlers.UpdateFunc(nil, testPodObj("p1", "3"))
	handlers.DeleteFunc(cache.DeletedFinalStateUnknown{Obj: testPodObj("p1", "3")})

	// Publish errors on add, update, and delete.
	publishErr = errors.New("broker down")
	handlers.AddFunc(testPodObj("p2", "1"))
	handlers.UpdateFunc(testPodObj("p2", "1"), testPodObj("p2", "2"))
	handlers.DeleteFunc(testPodObj("p2", "2"))

	assert.Equal(t, EventStatsSnapshot{
		Added:               2,
		Updated:             3,
		Deleted:             2,
		SuppressedUnchanged: 1,
		InvalidObject:       3,
		PublishErrors:       3,
	}, stats.Snapshot())
}

func startEventStatsReader(t *testing.T, stats *EventStats, reads *atomic.Int64) func() {
	t.Helper()
	firstRead := make(chan struct{})
	var once sync.Once
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = stats.Snapshot()
				reads.Add(1)
				once.Do(func() { close(firstRead) })
			}
		}
	}()
	stop := func() {
		close(done)
		wg.Wait()
	}
	select {
	case <-firstRead:
		return stop
	case <-time.After(time.Second):
		stop()
		t.Fatal("timed out waiting for first EventStats.Snapshot() read")
		return func() {}
	}
}

func TestEventStats_ConcurrentRace(t *testing.T) {
	stats := NewEventStats()
	var reads atomic.Int64
	stop := startEventStatsReader(t, stats, &reads)

	before := reads.Load()
	deadline := time.Now().Add(time.Second)
	for i := 0; i < 50 || reads.Load() == before; i++ {
		if i >= 50 && time.Now().After(deadline) {
			stop()
			t.Fatal("timed out waiting for concurrent EventStats.Snapshot() read")
		}
		stats.recordAdded()
		stats.recordUpdated()
		stats.recordDeleted()
		stats.recordSuppressedUnchanged()
		stats.recordInvalidObject()
		stats.recordPublishError()
	}
	stop()
	assert.Greater(t, reads.Load(), before)
}
