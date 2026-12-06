package meshsync

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshsync/internal/channels"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

type noopBroker struct {
	broker.Handler
	publishes atomic.Int64
}

func (b *noopBroker) Publish(string, *broker.Message) error {
	b.publishes.Add(1)
	return nil
}

func newLifecycleTestHandler(t *testing.T) (*Handler, chan struct{}) {
	t.Helper()
	log, err := logger.New("test", logger.Options{Format: logger.SyslogLogFormat})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	stopCh := make(chan struct{})
	h := &Handler{
		Log:    log,
		Broker: &noopBroker{},
		channelPool: map[string]channels.GenericChannel{
			channels.Stop:   channels.StopChannel(stopCh),
			channels.ReSync: make(channels.ReSyncChannel),
		},
		sessions:         make(map[string]channels.StructChannel),
		outputFiltration: internalconfig.OutputFiltrationContainer{},
		InformerUpdater:  func() error { return nil },
		DiscoveryStarter: func(ch chan struct{}) { <-ch },
	}
	return h, stopCh
}

func TestStoresConcurrentReadWriteRace(t *testing.T) {
	h, _ := newLifecycleTestHandler(t)
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	obj := &unstructured.Unstructured{}
	obj.SetNamespace("default")
	obj.SetName("pod-1")
	if err := store.Add(obj); err != nil {
		t.Fatalf("store.Add: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				h.setStores(map[string]cache.Store{"pods": store})
			}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				_ = h.listStoreObjects()
			}
		}()
	}
	wg.Wait()
}

func TestProcessActiveExecRequestDeduplicatesPool(t *testing.T) {
	h, stopCh := newLifecycleTestHandler(t)
	h.poolTickerInterval = 10 * time.Millisecond
	br := h.Broker.(*noopBroker)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.processActiveExecRequest(); err != nil {
				t.Errorf("processActiveExecRequest: %v", err)
			}
		}()
	}
	wg.Wait()

	time.Sleep(55 * time.Millisecond)
	close(stopCh)

	done := make(chan struct{})
	go func() {
		h.sessionsWg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for streamChannelPool to stop")
	}

	got := br.publishes.Load()
	if got < 1 || got >= 15 {
		t.Fatalf("expected single pool to publish 1..14 times in 55ms, got %d", got)
	}
}

func TestRunWaitsForActiveSessionGoroutines(t *testing.T) {
	h, stopCh := newLifecycleTestHandler(t)

	var sessionFinished atomic.Bool
	releaseSession := make(chan struct{})
	h.sessionsWg.Add(1)
	go func() {
		defer h.sessionsWg.Done()
		<-releaseSession
		sessionFinished.Store(true)
	}()

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		h.Run()
	}()

	close(stopCh)

	select {
	case <-runDone:
		t.Fatal("Handler.Run returned before active session goroutine finished")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseSession)

	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Handler.Run to return")
	}

	if !sessionFinished.Load() {
		t.Fatal("expected session goroutine to finish before Handler.Run returned")
	}
}
