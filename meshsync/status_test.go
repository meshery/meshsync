package meshsync

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/cache"
)

const (
	testDeploymentsPipeline = "deployments.v1.apps"
	testIstioInfra          = "istio"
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
	assert.Equal(t, []string{testDeploymentsPipeline, testPodsPipeline}, snap.WatchedResources)
	assert.Equal(t, []string{"cert-manager", "prometheus"}, snap.Tier3Active)
	assert.Equal(t, []string{testIstioInfra}, snap.Tier3Delegated)
	assert.Empty(t, snap.LastResyncAt)
	assert.Empty(t, snap.LastDiscoveryError)
}

func TestHandlerStatusSnapshot_TracksResyncAndUpdateInformerError(t *testing.T) {
	h, _ := newTier3TestHandler(t)
	h.InformerUpdater = func() error { return errors.New("informer boom") }
	h.DiscoveryStarter = func(_ chan struct{}) {}

	assert.False(t, h.restartDiscovery(nil))
	snap := h.StatusSnapshot()
	assert.NotEmpty(t, snap.LastResyncAt)
	_, err := time.Parse(time.RFC3339, snap.LastResyncAt)
	assert.NoError(t, err)
	assert.Equal(t, "informer boom", snap.LastDiscoveryError)

	// Recovery clears the recorded error while preserving lastResyncAt.
	h.InformerUpdater = func() error { return nil }
	assert.False(t, h.restartDiscovery(nil))
	h.discoveryWg.Wait()

	recovered := h.StatusSnapshot()
	assert.NotEmpty(t, recovered.LastResyncAt)
	assert.Empty(t, recovered.LastDiscoveryError)
	assert.Equal(t, string(config.DiscoveryModeWhitelistBlacklist), recovered.DiscoveryMode)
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
			h.setLastDiscoveryError(errors.New("transient"))
		} else {
			h.setLastDiscoveryError(nil)
		}
		h.restartDiscovery(nil)
	}
	h.discoveryWg.Wait()
	close(done)
	wg.Wait()
}
