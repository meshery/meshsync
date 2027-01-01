package meshsync

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"
)

const (
	testDeploymentsPipeline     = "deployments.v1.apps"
	testServiceMonitorsPipeline = "servicemonitors.v1.monitor"
	testIstioInfra              = "istio"
	testPodKey1                 = "ns/p1"
	testPodKey2                 = "ns/p2"
)

func TestHandlerStatusSnapshot_NilHandler(t *testing.T) {
	var h *Handler
	assert.Equal(t, StatusSnapshot{}, h.StatusSnapshot())
}

func TestHandlerStatusSnapshot_SteadyStateAndTier3(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	h.clusterID = "cluster-123"
	require.NoError(t, h.Config.SetObject(config.ServerKey, map[string]string{"version": "v1.2.3"}))
	require.NoError(t, h.Config.SetObject(config.DiscoveryKey, config.DiscoveryConfig{
		Mode: config.DiscoveryModeTiered,
	}))

	h.setStores(map[string]cache.Store{
		testPodsPipeline:        nil,
		testDeploymentsPipeline: nil,
	})
	h.storesMu.Lock()
	if h.tier3Stores == nil {
		h.tier3Stores = make(map[string]map[string]cache.Store)
	}
	h.tier3Stores["prometheus"] = map[string]cache.Store{
		testPodsPipeline:            nil,
		testServiceMonitorsPipeline: nil,
	}
	h.storesMu.Unlock()
	h.tier3Mu.Lock()
	if h.tier3Managers == nil {
		h.tier3Managers = make(map[string]*tier3Pipeline)
	}
	if h.tier3Delegated == nil {
		h.tier3Delegated = make(map[string]infra.DetectedInfra)
	}
	h.tier3Managers["prometheus"] = &tier3Pipeline{stopCh: make(chan struct{})}
	h.tier3Managers["cert-manager"] = &tier3Pipeline{stopCh: make(chan struct{})}
	h.tier3Delegated[testIstioInfra] = infra.DetectedInfra{Name: testIstioInfra}
	h.tier3Mu.Unlock()

	snap := h.StatusSnapshot()
	assert.Equal(t, "v1.2.3", snap.Version)
	assert.Equal(t, "cluster-123", snap.ClusterID)
	assert.Equal(t, string(config.DiscoveryModeTiered), snap.DiscoveryMode)
	assert.Equal(t, []string{testDeploymentsPipeline, testPodsPipeline, testServiceMonitorsPipeline}, snap.WatchedResources)
	assert.Equal(t, []string{"cert-manager", "prometheus"}, snap.Tier3Active)
	assert.Equal(t, []string{testIstioInfra}, snap.Tier3Delegated)
	assert.Empty(t, snap.LastResyncAt)
	assert.Empty(t, snap.LastDiscoveryError)
}

func TestHandlerStatusSnapshot_TracksResyncAndUpdateInformerError(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	h.InformerUpdater = func() error {
		return errors.New("open /etc/kubernetes/pki/apiserver.key: dial https://admin:s3cr3t@10.0.0.1:6443 failed")
	}
	h.DiscoveryStarter = func(_ chan struct{}) {}

	assert.False(t, h.restartDiscovery(nil))
	snap := h.StatusSnapshot()
	assert.Empty(t, snap.LastResyncAt, "failed resync should not advance lastResyncAt")
	assert.Equal(t, discoveryErrInformerUpdate, snap.LastDiscoveryError)
	assert.NotContains(t, snap.LastDiscoveryError, "apiserver.key")
	assert.NotContains(t, snap.LastDiscoveryError, "s3cr3t")
	assert.NotContains(t, snap.LastDiscoveryError, "10.0.0.1")

	// Recovery clears the recorded error and stamps lastResyncAt once discovery starts.
	h.InformerUpdater = func() error { return nil }
	assert.False(t, h.restartDiscovery(nil))
	h.discoveryWg.Wait()

	recovered := h.StatusSnapshot()
	assert.NotEmpty(t, recovered.LastResyncAt)
	_, err := time.Parse(time.RFC3339, recovered.LastResyncAt)
	assert.NoError(t, err)
	assert.Empty(t, recovered.LastDiscoveryError)
	assert.Equal(t, string(config.DiscoveryModeWhitelistBlacklist), recovered.DiscoveryMode)
}

func TestHandlerStatusSnapshot_StoppedHandlerDoesNotStampResync(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	h.lifecycleMu.Lock()
	h.stopped = true
	h.lifecycleMu.Unlock()

	assert.True(t, h.restartDiscovery(nil))
	assert.Empty(t, h.StatusSnapshot().LastResyncAt)
}

func TestHandlerStatusSnapshot_ConcurrentRestartRace(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	h.InformerUpdater = func() error { return nil }
	h.DiscoveryStarter = func(_ chan struct{}) {}

	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = h.StatusSnapshot()
			}
		}
	}()

	for i := range 10 {
		h.setStores(map[string]cache.Store{testPodsPipeline: nil})
		if i%2 == 0 {
			h.setLastDiscoveryError(discoveryErrPipelineFailed)
		} else {
			h.setLastDiscoveryError("")
		}
		h.restartDiscovery(nil)
	}
	h.discoveryWg.Wait()
	close(done)
	wg.Wait()
}

type bareCustomQueueMetrics struct{}

func (bareCustomQueueMetrics) SetDepth(int)                      {}
func (bareCustomQueueMetrics) IncAdds()                          {}
func (bareCustomQueueMetrics) ObserveLatency(time.Duration)      {}
func (bareCustomQueueMetrics) ObserveWorkDuration(time.Duration) {}
func (bareCustomQueueMetrics) IncRetries()                       {}
func (bareCustomQueueMetrics) IncDrops(string)                   {}

func TestHandlerQueueMetricsSnapshot_CustomAndUnavailable(t *testing.T) {
	var nilHandler *Handler
	_, ok := nilHandler.QueueMetricsSnapshot()
	assert.False(t, ok)

	h, _ := newTier3TestHandler(t)
	_, ok = h.QueueMetricsSnapshot()
	assert.False(t, ok, "should not allocate or report zeros before a queue starts")

	h.QueueConfig.Metrics = bareCustomQueueMetrics{}
	_, ok = h.QueueMetricsSnapshot()
	assert.False(t, ok, "custom recorder without Snapshot() must report unavailable")
	assert.Nil(t, h.queueMetrics, "reading snapshot must not allocate a built-in recorder")

	custom := output.NewAtomicQueueMetrics()
	custom.IncAdds()
	h.QueueConfig.Metrics = custom
	snap, ok := h.QueueMetricsSnapshot()
	assert.True(t, ok)
	assert.Equal(t, int64(1), snap.AddsTotal)
}

type staticKeysStore struct {
	cache.Store
	keys []string
}

func (s *staticKeysStore) ListKeys() []string { return s.keys }

func TestHandlerInventorySummary(t *testing.T) {
	var nilHandler *Handler
	assert.Equal(t, InventorySummary{Resources: map[string]int{}}, nilHandler.InventorySummary())

	h, _ := newTier3TestHandler(t)
	assert.Equal(t, InventorySummary{Resources: map[string]int{}}, h.InventorySummary())

	var typedNil *staticKeysStore
	h.setStores(map[string]cache.Store{
		testPodsPipeline:        &staticKeysStore{keys: []string{testPodKey1, testPodKey2}},
		testDeploymentsPipeline: typedNil,
		"services.v1.":          nil,
	})
	h.storesMu.Lock()
	h.tier3Stores = map[string]map[string]cache.Store{
		"beta": {
			testPodsPipeline:            &staticKeysStore{keys: []string{testPodKey1, testPodKey2, "ns/p3"}},
			testServiceMonitorsPipeline: &staticKeysStore{keys: []string{"ns/sm1", "ns/sm2", "ns/sm3"}},
		},
		"alpha": {
			testServiceMonitorsPipeline: &staticKeysStore{keys: []string{"ns/sm1"}},
		},
	}
	h.storesMu.Unlock()

	inv := h.InventorySummary()
	assert.Equal(t, 3, inv.TotalObjects)
	assert.Equal(t, map[string]int{
		testPodsPipeline:            2, // preferred from h.stores, not double-counted
		testDeploymentsPipeline:     0,
		"services.v1.":              0,
		testServiceMonitorsPipeline: 1, // first Tier-3 pipeline alphabetically ("alpha" before "beta")
	}, inv.Resources)
}

func TestHandlerInventorySummary_ConcurrentRace(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	var wg sync.WaitGroup
	started := make(chan struct{})
	done := make(chan struct{})
	var reads atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(started)
		for {
			select {
			case <-done:
				return
			default:
				_ = h.InventorySummary()
				reads.Add(1)
			}
		}
	}()

	<-started
	for i := range 20 {
		h.setStores(map[string]cache.Store{
			testPodsPipeline: &staticKeysStore{keys: []string{testPodKey1, testPodKey2}},
		})
		h.storesMu.Lock()
		h.tier3Stores = map[string]map[string]cache.Store{
			"prom": {testServiceMonitorsPipeline: &staticKeysStore{keys: []string{string(rune('a' + i%10))}}},
		}
		h.storesMu.Unlock()
		if i == 0 {
			for reads.Load() == 0 {
				time.Sleep(time.Microsecond)
			}
		}
	}
	close(done)
	wg.Wait()
	assert.Greater(t, reads.Load(), int64(0))
}
