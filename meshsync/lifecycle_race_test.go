package meshsync

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/config"
	configprovider "github.com/meshery/meshkit/config/provider"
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
		sessions:         make(map[string]channels.StopChannel),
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
	afterImmediate := br.publishes.Load()
	if afterImmediate < 10 {
		t.Fatalf("expected immediate publishes from 10 requests, got %d", afterImmediate)
	}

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

	got := br.publishes.Load() - afterImmediate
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

type raceDetectingConfigHandler struct {
	config.Handler
	inSet      atomic.Bool
	overlap    atomic.Bool
	getCount   atomic.Int32
	setOnce    sync.Once
	setStarted chan struct{}
	releaseSet chan struct{}
}

func (c *raceDetectingConfigHandler) SetObject(key string, value interface{}) error {
	c.inSet.Store(true)
	defer c.inSet.Store(false)
	c.setOnce.Do(func() {
		close(c.setStarted)
	})
	<-c.releaseSet
	return c.Handler.SetObject(key, value)
}

func (c *raceDetectingConfigHandler) GetObject(key string, result interface{}) error {
	if key == internalconfig.ResourcesKey {
		c.getCount.Add(1)
	}
	if c.inSet.Load() {
		c.overlap.Store(true)
	}
	return c.Handler.GetObject(key, result)
}

func awaitDone(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal(msg)
	}
}

func TestStartDiscoveryConfigReadWriteRace(t *testing.T) {
	baseCfg, err := configprovider.NewInMem(configprovider.Options{})
	if err != nil {
		t.Fatalf("NewInMem: %v", err)
	}
	if err := baseCfg.SetObject(internalconfig.ResourcesKey, map[string]internalconfig.PipelineConfigs{}); err != nil {
		t.Fatalf("SetObject: %v", err)
	}

	cfg := &raceDetectingConfigHandler{
		Handler:    baseCfg,
		setStarted: make(chan struct{}),
		releaseSet: make(chan struct{}),
	}

	h, _ := newLifecycleTestHandler(t)
	h.Config = cfg
	h.DiscoveryStarter = nil

	applyDone := make(chan error, 1)
	go func() {
		_, applyErr := h.applyWatchList(&internalconfig.MeshsyncConfig{
			BlackList: []string{"deployments.v1.apps"},
		})
		applyDone <- applyErr
	}()

	awaitDone(t, cfg.setStarted, "timed out waiting for applyWatchList to enter Config.SetObject")

	discoveryStarted := make(chan struct{})
	discoveryDone := make(chan struct{})
	go func() {
		defer close(discoveryDone)
		close(discoveryStarted)
		h.startDiscovery(make(chan struct{}))
	}()

	awaitDone(t, discoveryStarted, "timed out waiting for startDiscovery goroutine to be scheduled")

	// Negative assertion: configMu is an unexported sync.Mutex so we cannot
	// probe directly that startDiscovery is blocked on it. Waiting on
	// discoveryStarted above ensures the goroutine is scheduled before this
	// window begins, and getCount == 1 below confirms GetObject ran after release.
	select {
	case <-discoveryDone:
		close(cfg.releaseSet)
		t.Fatal("startDiscovery completed GetObject while applyWatchList was inside SetObject")
	case <-time.After(100 * time.Millisecond):
	}

	close(cfg.releaseSet)

	select {
	case err := <-applyDone:
		if err != nil {
			t.Fatalf("applyWatchList: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for applyWatchList")
	}

	awaitDone(t, discoveryDone, "timed out waiting for startDiscovery")

	if cfg.getCount.Load() != 1 {
		t.Fatalf("expected startDiscovery to call GetObject once, got %d", cfg.getCount.Load())
	}
	if cfg.overlap.Load() {
		t.Fatal("startDiscovery read h.Config concurrently with applyWatchList SetObject")
	}
}
