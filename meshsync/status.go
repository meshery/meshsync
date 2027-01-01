package meshsync

import (
	"maps"
	"slices"
	"time"

	"github.com/meshery/meshsync/internal/config"
)

const (
	discoveryErrInformerUpdate = "informer_update_failed"
	discoveryErrPipelineFailed = "discovery_failed"
)

// StatusSnapshot is a read-only, in-memory summary of MeshSync's live
// discovery state for the /statusz endpoint. It exposes metadata only - no
// kubeconfig, tokens, secrets, resource payloads, or raw error strings.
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
// to preserve existing lock ordering and avoid blocking on lifecycleMu during
// informer shutdowns.
func (h *Handler) StatusSnapshot() StatusSnapshot {
	if h == nil {
		return StatusSnapshot{}
	}

	discoveryMode := config.DiscoveryModeWhitelistBlacklist
	if discoveryCfg := h.loadDiscoveryConfig(); discoveryCfg != nil && discoveryCfg.Mode == config.DiscoveryModeTiered {
		discoveryMode = config.DiscoveryModeTiered
	}

	watched := h.watchedResources()

	h.tier3Mu.Lock()
	tier3Active := slices.Sorted(maps.Keys(h.tier3Managers))
	tier3Delegated := slices.Sorted(maps.Keys(h.tier3Delegated))
	h.tier3Mu.Unlock()

	h.statusMu.Lock()
	lastResync := h.lastResyncAt
	lastErr := h.lastDiscoveryError
	h.statusMu.Unlock()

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
	h.statusMu.Lock()
	h.lastResyncAt = time.Now().UTC()
	h.statusMu.Unlock()
}

// setLastDiscoveryError stores a fixed, safe error code for /statusz so raw
// file paths, URLs, credentials, or host:port details never leave the logs.
func (h *Handler) setLastDiscoveryError(code string) {
	if h == nil {
		return
	}
	h.statusMu.Lock()
	h.lastDiscoveryError = code
	h.statusMu.Unlock()
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
