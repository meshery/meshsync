package meshsync

import (
	"maps"
	"slices"
	"time"

	"github.com/meshery/meshsync/internal/config"
)

// StatusSnapshot is a read-only, in-memory summary of MeshSync's live
// discovery state for the /statusz endpoint. It exposes metadata only — no
// kubeconfig, tokens, secrets, or resource payloads.
type StatusSnapshot struct {
	Version            string   `json:"version"`
	ClusterID          string   `json:"clusterID"`
	DiscoveryMode      string   `json:"discoveryMode"`
	BrokerConnected    bool     `json:"brokerConnected"`
	WatchedResources   []string `json:"watchedResources"`
	Tier3Active        []string `json:"tier3Active"`
	Tier3Delegated     []string `json:"tier3Delegated"`
	LastResyncAt       string   `json:"lastResyncAt,omitempty"`
	LastDiscoveryError string   `json:"lastDiscoveryError,omitempty"`
}

// StatusSnapshot captures the Handler's current discovery state from memory
// without issuing any Kubernetes API calls. Locks are acquired one at a time
// to preserve existing lock ordering and avoid contention.
func (h *Handler) StatusSnapshot() StatusSnapshot {
	if h == nil {
		return StatusSnapshot{}
	}

	discoveryMode := config.DiscoveryModeWhitelistBlacklist
	if discoveryCfg := h.loadDiscoveryConfig(); discoveryCfg != nil && discoveryCfg.Mode == config.DiscoveryModeTiered {
		discoveryMode = config.DiscoveryModeTiered
	}

	h.storesMu.RLock()
	watched := slices.Sorted(maps.Keys(h.stores))
	h.storesMu.RUnlock()

	h.tier3Mu.Lock()
	tier3Active := slices.Sorted(maps.Keys(h.tier3Managers))
	tier3Delegated := slices.Sorted(maps.Keys(h.tier3Delegated))
	h.tier3Mu.Unlock()

	h.lifecycleMu.Lock()
	lastResync := h.lastResyncAt
	lastErr := h.lastDiscoveryError
	h.lifecycleMu.Unlock()

	lastResyncAt := ""
	if !lastResync.IsZero() {
		lastResyncAt = lastResync.UTC().Format(time.RFC3339)
	}

	return StatusSnapshot{
		Version:            h.serverVersion(),
		ClusterID:          h.clusterID,
		DiscoveryMode:      string(discoveryMode),
		WatchedResources:   nonNilSlice(watched),
		Tier3Active:        nonNilSlice(tier3Active),
		Tier3Delegated:     nonNilSlice(tier3Delegated),
		LastResyncAt:       lastResyncAt,
		LastDiscoveryError: lastErr,
	}
}

func (h *Handler) recordResyncStart() {
	if h == nil {
		return
	}
	h.lifecycleMu.Lock()
	h.lastResyncAt = time.Now().UTC()
	h.lifecycleMu.Unlock()
}

func (h *Handler) setLastDiscoveryError(err error) {
	if h == nil {
		return
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	h.lifecycleMu.Lock()
	h.lastDiscoveryError = msg
	h.lifecycleMu.Unlock()
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
