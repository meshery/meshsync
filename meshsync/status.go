package meshsync

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/internal/pipeline"
	"k8s.io/client-go/tools/cache"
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

func (h *Handler) ensureEventStats() *pipeline.EventStats {
	if h == nil {
		return nil
	}
	h.statusMu.Lock()
	defer h.statusMu.Unlock()
	if h.eventStats == nil {
		h.eventStats = pipeline.NewEventStats()
	}
	return h.eventStats
}

// EventStatsSnapshot returns a point-in-time snapshot of informer boundary
// event counters for GET /metrics. It returns ok=false before discovery
// allocates a recorder so /metrics omits the series rather than emitting
// misleading zeros.
func (h *Handler) EventStatsSnapshot() (pipeline.EventStatsSnapshot, bool) {
	if h == nil {
		return pipeline.EventStatsSnapshot{}, false
	}
	h.statusMu.Lock()
	s := h.eventStats
	h.statusMu.Unlock()
	if s == nil {
		return pipeline.EventStatsSnapshot{}, false
	}
	return s.Snapshot(), true
}

func (h *Handler) ensureQueueMetrics() *output.AtomicQueueMetrics {
	if h == nil {
		return nil
	}
	h.statusMu.Lock()
	defer h.statusMu.Unlock()
	if h.queueMetrics == nil {
		h.queueMetrics = output.NewAtomicQueueMetrics()
	}
	return h.queueMetrics
}

// QueueMetricsSnapshot returns a point-in-time snapshot of the handler's
// monotonic queue telemetry for GET /metrics. It returns ok=false when no
// built-in recorder is active or when a caller supplied a custom QueueMetrics
// implementation that does not expose Snapshot(), so /metrics omits queue
// series rather than publishing misleading zeros.
func (h *Handler) QueueMetricsSnapshot() (output.QueueMetricsSnapshot, bool) {
	if h == nil {
		return output.QueueMetricsSnapshot{DropsByReason: map[string]int64{}}, false
	}
	h.lifecycleMu.Lock()
	custom := h.QueueConfig.Metrics
	h.lifecycleMu.Unlock()
	if custom != nil {
		if snapper, ok := custom.(interface {
			Snapshot() output.QueueMetricsSnapshot
		}); ok {
			return snapper.Snapshot(), true
		}
		return output.QueueMetricsSnapshot{DropsByReason: map[string]int64{}}, false
	}

	h.statusMu.Lock()
	m := h.queueMetrics
	h.statusMu.Unlock()
	if m == nil {
		return output.QueueMetricsSnapshot{DropsByReason: map[string]int64{}}, false
	}
	return m.Snapshot(), true
}

// InventorySummary is a read-only, in-memory count of cached objects per
// watched resource for GET /inventoryz and GET /metrics. It exposes GVR
// strings and integer counts only - no object names, namespaces, UIDs,
// labels, secrets, or payloads.
type InventorySummary struct {
	TotalObjects int            `json:"totalObjects"`
	Resources    map[string]int `json:"resources"`
}

// InventorySummary counts cached objects across both h.stores and
// h.tier3Stores without issuing any Kubernetes API calls. Tier-3 pipelines
// maintain separate store maps and are not guaranteed to share underlying
// cache.Store instances; duplicate resource keys are counted once using a
// deterministic first-wins precedence (h.stores first, then h.tier3Stores in
// sorted pipeline-name order) so totalObjects always matches the sum of
// resources.
func (h *Handler) InventorySummary() InventorySummary {
	resources := map[string]int{}
	if h == nil {
		return InventorySummary{Resources: resources}
	}

	h.storesMu.RLock()
	for gvr, store := range h.stores {
		resources[gvr] = storeObjectCount(store)
	}
	for _, pipelineName := range slices.Sorted(maps.Keys(h.tier3Stores)) {
		for gvr, store := range h.tier3Stores[pipelineName] {
			if _, exists := resources[gvr]; exists {
				continue
			}
			resources[gvr] = storeObjectCount(store)
		}
	}
	h.storesMu.RUnlock()

	total := 0
	for _, count := range resources {
		total += count
	}
	return InventorySummary{
		TotalObjects: total,
		Resources:    resources,
	}
}

func storeObjectCount(store cache.Store) int {
	if isNilStore(store) {
		return 0
	}
	return len(store.ListKeys())
}

func isNilStore(store cache.Store) bool {
	if store == nil {
		return true
	}
	rv := reflect.ValueOf(store)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
