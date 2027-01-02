// Copyright Meshery Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package meshsync

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/pipeline"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
)

const (
	// crdPageSize is small because a CRD carries its schema and can be 1 MB.
	crdPageSize = 50
	// crdListTimeout is for an API server that stops answering.
	crdListTimeout = 2 * time.Minute
	// crdRetryDelay is the first wait after a failed list; it doubles up to crdRetryMaxDelay.
	crdRetryDelay    = 5 * time.Second
	crdRetryMaxDelay = 5 * time.Minute
)

type tier3Pipeline struct {
	stopCh   chan struct{}
	stopOnce sync.Once
	entries  config.PipelineConfigs
}

func (p *tier3Pipeline) stop() {
	if p == nil || p.stopCh == nil {
		return
	}
	p.stopOnce.Do(func() {
		close(p.stopCh)
	})
}

// setTier3Stores saves synced Tier-3 informer stores for infraName under storesMu (keep lock order tier3Mu --> storesMu)
func (h *Handler) setTier3Stores(infraName string, stores map[string]cache.Store) {
	h.storesMu.Lock()
	defer h.storesMu.Unlock()
	if h.tier3Stores == nil {
		h.tier3Stores = make(map[string]map[string]cache.Store)
	}
	h.tier3Stores[infraName] = stores
}

// deleteTier3Stores removes Tier-3 informer stores for infraName under storesMu (keep lock order tier3Mu --> storesMu)
func (h *Handler) deleteTier3Stores(infraName string) {
	h.storesMu.Lock()
	defer h.storesMu.Unlock()
	delete(h.tier3Stores, infraName)
}

// clearTier3Stores removes Tier-3 informer stores under storesMu during teardown (keep lock order tier3Mu --> storesMu)
func (h *Handler) clearTier3Stores() {
	h.storesMu.Lock()
	defer h.storesMu.Unlock()
	h.tier3Stores = nil
}

// loadDiscoveryConfig returns the active DiscoveryConfig if tier-config was
// provided in the MeshSync CR (or stored under config.DiscoveryKey), or nil
// when running in legacy whitelist/blacklist mode.
func (h *Handler) loadDiscoveryConfig() *config.DiscoveryConfig {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	return h.loadDiscoveryConfigLocked()
}

func (h *Handler) loadDiscoveryConfigLocked() *config.DiscoveryConfig {
	if h.watchList != nil && h.watchList.Discovery != nil {
		return h.watchList.Discovery
	}
	if h.Config == nil {
		return nil
	}
	var stored config.DiscoveryConfig
	if err := h.Config.GetObject(config.DiscoveryKey, &stored); err != nil {
		return nil
	}
	if stored.Mode == "" && len(stored.EnabledInfra) == 0 && len(stored.DisabledInfra) == 0 && len(stored.Depth) == 0 {
		return nil
	}
	return &stored
}

// currentBlackList returns a copy of the watch-list blacklist.
func (h *Handler) currentBlackList() []string {
	h.configMu.Lock()
	defer h.configMu.Unlock()
	return slices.Clone(h.BlackList)
}

func isBlacklisted(blackList []string, name string) bool {
	return slices.ContainsFunc(blackList, func(entry string) bool {
		return strings.TrimSpace(entry) == name
	})
}

// isTier3ManagedCRD reports whether name is left to Tier-3 while
// DiscoveryModeTiered is active, so WatchCRDs and applyWatchList keep it out of
// Tier-1 global pipelines. That is the case for a signature's IndicatorCRDs, and
// for every other version of them while their infrastructure is not enabled: a
// CRD is registered under the first version it lists, which can differ from the
// version the signature names. Another version of an enabled infrastructure stays
// in Tier-1, because Tier-3 only watches the version in the signature. Whitelist
// entries that name a CRD do not pass through here.
func (h *Handler) isTier3ManagedCRD(discoveryCfg *config.DiscoveryConfig, name string) bool {
	if discoveryCfg == nil || discoveryCfg.Mode != config.DiscoveryModeTiered {
		return false
	}
	for _, sig := range h.infraSignatures() {
		enabled := discoveryCfg.IsInfraEnabled(strings.TrimSpace(sig.Name))
		if slices.ContainsFunc(sig.IndicatorCRDs, func(crd string) bool {
			crd = strings.TrimSpace(crd)
			return crd == name || (!enabled && sameResourceAnyVersion(crd, name))
		}) {
			return true
		}
	}
	return false
}

// sameResourceAnyVersion reports whether two "resource.version.group" names
// differ at most in their version.
func sameResourceAnyVersion(a, b string) bool {
	aParts, bParts := strings.SplitN(a, ".", 3), strings.SplitN(b, ".", 3)
	return len(aParts) == 3 && len(bParts) == 3 &&
		aParts[0] == bParts[0] && aParts[2] == bParts[2]
}

// matchingTier3Signatures returns every infrastructure signature whose
// IndicatorCRDs include name when DiscoveryModeTiered is active.
func (h *Handler) matchingTier3Signatures(discoveryCfg *config.DiscoveryConfig, name string) []infra.InfraSignature {
	if discoveryCfg == nil || discoveryCfg.Mode != config.DiscoveryModeTiered {
		return nil
	}
	var matched []infra.InfraSignature
	for _, sig := range h.infraSignatures() {
		if strings.TrimSpace(sig.Name) == "" {
			continue
		}
		if slices.ContainsFunc(sig.IndicatorCRDs, func(crd string) bool {
			return strings.TrimSpace(crd) == name
		}) {
			matched = append(matched, sig)
		}
	}
	return matched
}

// shouldResyncForTier3CRD reports whether a CRD watch event for name needs an
// informer resync so runInfraDetectionAndTier3 can reconcile Tier-3 pipelines
// or delegated-infra state. Callers must not hold configMu so configMu and
// tier3Mu are never nested.
func (h *Handler) shouldResyncForTier3CRD(
	eventType watch.EventType,
	discoveryCfg *config.DiscoveryConfig,
	name string,
	wasKnown bool,
	alreadyInTier1 bool,
	blacklisted bool,
) bool {
	matched := h.matchingTier3Signatures(discoveryCfg, name)
	if len(matched) == 0 {
		return false
	}

	switch eventType {
	case watch.Added:
		if wasKnown || blacklisted {
			return false
		}
		return h.shouldResyncAddedTier3CRD(discoveryCfg, matched, name, alreadyInTier1)
	case watch.Deleted:
		return h.shouldResyncDeletedTier3CRD(discoveryCfg, matched, name, wasKnown, blacklisted)
	default:
		return false
	}
}

func (h *Handler) shouldResyncAddedTier3CRD(
	discoveryCfg *config.DiscoveryConfig,
	matched []infra.InfraSignature,
	name string,
	alreadyInTier1 bool,
) bool {
	h.tier3Mu.Lock()
	defer h.tier3Mu.Unlock()
	for _, sig := range matched {
		sigName := strings.TrimSpace(sig.Name)
		if !discoveryCfg.IsInfraEnabled(sigName) {
			continue
		}
		if !h.tier3CoversCRDLocked(sig, sigName, name, alreadyInTier1) {
			if h.initialTier3Adds != nil {
				h.initialTier3Adds[name] = struct{}{}
				return false
			}
			return true
		}
	}
	return false
}

func (h *Handler) tier3CoversCRDLocked(sig infra.InfraSignature, sigName, name string, alreadyInTier1 bool) bool {
	if sig.DelegateToAdapter {
		d, ok := h.tier3Delegated[sigName]
		return ok && slices.Contains(d.MatchedCRDs, name)
	}
	if alreadyInTier1 {
		return true
	}
	mgr, ok := h.tier3Managers[sigName]
	return ok && mgr.entries.Contains(name)
}

func (h *Handler) shouldResyncDeletedTier3CRD(
	discoveryCfg *config.DiscoveryConfig,
	matched []infra.InfraSignature,
	name string,
	wasKnown bool,
	blacklisted bool,
) bool {
	h.tier3Mu.Lock()
	defer h.tier3Mu.Unlock()
	delete(h.initialTier3Adds, name)
	for _, sig := range matched {
		sigName := strings.TrimSpace(sig.Name)
		// Always reconcile if the infra is still active (even if disabled or
		// blacklisted after activation) so it tears down cleanly.
		if h.isTier3InfraActiveLocked(sig, sigName) {
			return true
		}
		if !blacklisted && wasKnown && discoveryCfg.IsInfraEnabled(sigName) {
			return true
		}
	}
	return false
}

func (h *Handler) isTier3InfraActiveLocked(sig infra.InfraSignature, sigName string) bool {
	if sig.DelegateToAdapter {
		_, active := h.tier3Delegated[sigName]
		return active
	}
	_, active := h.tier3Managers[sigName]
	return active
}

func (h *Handler) infraSignatures() []infra.InfraSignature {
	if len(h.tier3Signatures) > 0 {
		return h.tier3Signatures
	}
	return infra.DefaultSignatures()
}

// infraDetectionStores returns the stores to detect infrastructure in: those of
// the discovery run, and the installed CRDs if the run does not watch them. The
// watch-list decides what MeshSync publishes, and tiered mode has to find the
// infrastructure either way, so these CRDs are read for detection only.
//
// A failed read is tried again until the run ends, because a resync has stopped the
// Tier-3 pipelines by then and nothing else would start them again. A one-shot run
// fails instead: it has a deadline, and its caller sees the error.
//
// It returns false if the CRDs could not be read. Then nothing is known about
// the infrastructure, and what was detected before must stay as it is.
func (h *Handler) infraDetectionStores(runCh <-chan struct{}, discoveryCfg *config.DiscoveryConfig, stores map[string]cache.Store) (map[string]cache.Store, bool) {
	if discoveryCfg.Mode != config.DiscoveryModeTiered || watchesCRDs(stores) {
		return stores, true
	}
	if h.kubeClient == nil || h.kubeClient.DynamicKubeClient == nil {
		h.failDiscovery(ErrNilClient())
		return nil, false
	}

	ctx, cancel := h.sessionContext(runCh)
	defer cancel()
	delay := cmp.Or(h.crdRetryDelay, crdRetryDelay)
	for {
		crds, err := h.listCRDs(ctx)
		if err == nil {
			h.setLastDiscoveryError("") // of a read that failed before this one
			detectionStores := map[string]cache.Store{infra.CRDDefinitionsStoreKey: crds}
			maps.Copy(detectionStores, stores)
			return detectionStores, true
		}
		if ctx.Err() == nil {
			h.failDiscovery(ErrListCRDs(err))
			if h.Snapshot != nil {
				return nil, false
			}
		}
		if !sleepContext(ctx, delay) {
			// The run ended, or the handler stopped. That is no failure of the list, but
			// a one-shot run has not looked for the infrastructure then.
			h.Snapshot.Interrupt()
			return nil, false
		}
		delay = min(2*delay, crdRetryMaxDelay)
	}
}

// watchesCRDs reports whether the discovery run keeps the installed CRDs in a store.
func watchesCRDs(stores map[string]cache.Store) bool {
	return stores[infra.CRDDefinitionsStoreKey] != nil || stores[infra.LegacyCRDDefinitionsStoreKey] != nil
}

// sleepContext waits for delay. It returns false if ctx ends first.
func sleepContext(ctx context.Context, delay time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

// listCRDs reads all CRDs, a page at a time. The API server forgets where a list
// was after some minutes; the list starts from the beginning then, once.
func (h *Handler) listCRDs(ctx context.Context) (cache.Store, error) {
	ctx, cancel := context.WithTimeout(ctx, crdListTimeout)
	defer cancel()
	crds, err := h.listCRDPages(ctx)
	if apierrors.IsGone(err) || apierrors.IsResourceExpired(err) {
		return h.listCRDPages(ctx)
	}
	return crds, err
}

func (h *Handler) listCRDPages(ctx context.Context) (cache.Store, error) {
	crds := cache.NewStore(cache.MetaNamespaceKeyFunc)
	options := metav1.ListOptions{Limit: crdPageSize}
	for {
		page, err := h.kubeClient.DynamicKubeClient.Resource(crdResource).List(ctx, options)
		if err != nil {
			return nil, err
		}
		for i := range page.Items {
			if err := crds.Add(&page.Items[i]); err != nil {
				return nil, err
			}
		}
		if options.Continue = page.GetContinue(); options.Continue == "" {
			return crds, nil
		}
	}
}

// runInfraDetectionAndTier3 detects installed infrastructure from already-synced
// informer stores, starts scoped Tier-3 pipelines for newly detected and
// enabled infrastructure, and stops/removes pipelines for infrastructure that
// disappeared or was disabled. When discoveryCfg is nil or not in tiered mode,
// it tears down any active Tier-3 pipelines and acts as a no-op otherwise.
func (h *Handler) runInfraDetectionAndTier3(discoveryCfg *config.DiscoveryConfig, stores map[string]cache.Store) {
	h.runInfraDetectionAndTier3WithStop(nil, discoveryCfg, stores)
}

func (h *Handler) runInfraDetectionAndTier3WithStop(
	pipelineCh <-chan struct{},
	discoveryCfg *config.DiscoveryConfig,
	stores map[string]cache.Store,
) {
	if stopChannelClosed(pipelineCh) {
		h.finishInitialTier3Adds(pipelineCh, nil)
		return
	}
	if discoveryCfg == nil || discoveryCfg.Mode != config.DiscoveryModeTiered {
		h.reconcileDelegatedInfra(nil)
		h.ShutdownTier3Pipelines()
		return
	}

	detected := infra.Detect(stores, h.infraSignatures())
	desired, delegated := classifyDetectedInfra(discoveryCfg, detected)

	if stopChannelClosed(pipelineCh) {
		h.finishInitialTier3Adds(pipelineCh, nil)
		return
	}
	h.reconcileDelegatedInfra(delegated)

	pipelineConfigs, err := h.loadPipelineConfigs()
	if err != nil {
		h.failDiscovery(err)
		return
	}
	if stopChannelClosed(pipelineCh) {
		h.finishInitialTier3Adds(pipelineCh, nil)
		return
	}

	h.reconcileTier3Managers(desired, pipelineConfigs, h.currentBlackList())
	if stopChannelClosed(pipelineCh) {
		// Re-check after reconciling so managers started while pipelineCh
		// closed are stopped before waitForSnapshotTier3 waits on tier3Wg (and
		// for direct callers). Continuous Run's defer and restartDiscovery also
		// call ShutdownTier3Pipelines after discoveryWg.Wait().
		h.ShutdownTier3Pipelines()
	}
	h.finishInitialTier3Adds(pipelineCh, detected)
}

func classifyDetectedInfra(
	discoveryCfg *config.DiscoveryConfig,
	detected []infra.DetectedInfra,
) (desired, delegated map[string]infra.DetectedInfra) {
	desired = make(map[string]infra.DetectedInfra, len(detected))
	delegated = make(map[string]infra.DetectedInfra)
	for _, d := range detected {
		if !discoveryCfg.IsInfraEnabled(d.Name) {
			continue
		}
		if d.DelegateToAdapter {
			delegated[d.Name] = d
			continue
		}
		desired[d.Name] = d
	}
	return desired, delegated
}

// The CRD watch and initial discovery run concurrently. An ADDED event
// already in the first snapshot needs no restart. An installation that
// raced the snapshot still needs a resync, even though knownCRDs now
// suppresses replays of that event. When pipelineCh is already closed
// (restart or shutdown), pending adds are cleared without queueing an extra
// resync because discovery is already stopping or starting a fresh pass.
func (h *Handler) finishInitialTier3Adds(pipelineCh <-chan struct{}, detected []infra.DetectedInfra) {
	stopped := stopChannelClosed(pipelineCh)
	h.tier3Mu.Lock()
	pending := h.initialTier3Adds
	h.initialTier3Adds = nil
	h.tier3Mu.Unlock()

	if stopped || len(pending) == 0 {
		return
	}
	for _, d := range detected {
		for _, name := range d.MatchedCRDs {
			delete(pending, name)
		}
	}
	if len(pending) > 0 {
		_, resync := h.getSystemChannels()
		resync.ReSyncInformerWithStop(h.stopSignal())
	}
}

type delegatedBrokerEvent struct {
	eventType broker.EventType
	infra     infra.DetectedInfra
	hasPrev   bool
	prev      infra.DetectedInfra
}

const (
	defaultDelegatedRetryBaseDelay = 500 * time.Millisecond
	defaultDelegatedRetryMaxDelay  = 30 * time.Second
)

func (h *Handler) delegatedRetryDelays() (time.Duration, time.Duration) {
	base := h.delegatedRetryBaseDelay
	if base <= 0 {
		base = defaultDelegatedRetryBaseDelay
	}
	maxDelay := h.delegatedRetryMaxDelay
	if maxDelay <= 0 {
		maxDelay = defaultDelegatedRetryMaxDelay
	}
	if maxDelay < base {
		maxDelay = base
	}
	return base, maxDelay
}

// reconcileDelegatedInfra publishes InfraDetected Add/Update/Delete events for
// adapter-delegated Tier-3 infrastructure. Reconciliation and publishing are
// serialized under tier3DelegatedPublishMu (never holding tier3Mu across
// Broker.Publish) so concurrent transitions cannot reorder events. Failed
// publishes are rolled back and retried in a single coalescing background
// goroutine until they converge or the handler stops.
func (h *Handler) reconcileDelegatedInfra(delegated map[string]infra.DetectedInfra) {
	if h.Broker == nil {
		if len(delegated) > 0 {
			h.logDebugf("Tier-3 delegated infra publish skipped: broker is nil")
		}
		return
	}

	h.tier3DelegatedPublishMu.Lock()
	defer h.tier3DelegatedPublishMu.Unlock()

	if h.reconcileDelegatedInfraLocked(delegated) {
		h.scheduleDelegatedRetryLocked()
	}
}

// reconcileDelegatedInfraLocked must be called with tier3DelegatedPublishMu held.
// It returns true if at least one Broker.Publish call failed.
func (h *Handler) reconcileDelegatedInfraLocked(delegated map[string]infra.DetectedInfra) bool {
	events := h.computeDelegatedEvents(delegated)
	failed := false
	for _, ev := range events {
		if err := h.publishDelegatedInfra(ev.eventType, ev.infra); err != nil {
			h.rollbackDelegatedInfra(ev)
			failed = true
		}
	}
	return failed
}

func (h *Handler) scheduleDelegatedRetryLocked() {
	stopCh := h.stopSignal()
	if stopChannelClosed(stopCh) {
		return
	}

	h.tier3Mu.Lock()
	if h.tier3DelegatedRetryCancel != nil {
		h.tier3Mu.Unlock()
		return
	}
	cancelCh := make(chan struct{})
	h.tier3DelegatedRetryCancel = cancelCh
	h.tier3DelegatedRetryWg.Add(1)
	h.tier3Mu.Unlock()

	go func() {
		defer h.tier3DelegatedRetryWg.Done()
		h.runDelegatedRetryLoop(stopCh, cancelCh)
	}()
}

func (h *Handler) runDelegatedRetryLoop(stopCh <-chan struct{}, cancelCh chan struct{}) {
	defer h.clearDelegatedRetry(cancelCh)

	delay, maxDelay := h.delegatedRetryDelays()
	for {
		timer := time.NewTimer(delay)
		select {
		case <-stopCh:
			timer.Stop()
			return
		case <-cancelCh:
			timer.Stop()
			return
		case <-timer.C:
		}

		if h.Broker == nil {
			return
		}

		h.tier3DelegatedPublishMu.Lock()
		if stopChannelClosed(stopCh) || stopChannelClosed(cancelCh) {
			h.clearDelegatedRetry(cancelCh)
			h.tier3DelegatedPublishMu.Unlock()
			return
		}
		desired := h.snapshotDelegatedDesired()
		failed := h.reconcileDelegatedInfraLocked(desired)
		if !failed {
			// Clear retry ownership while holding tier3DelegatedPublishMu so a
			// concurrent reconcile that fails right after acquiring this mutex
			// always schedules a fresh retry instead of seeing this exiting handle.
			h.clearDelegatedRetry(cancelCh)
			h.tier3DelegatedPublishMu.Unlock()
			return
		}
		h.tier3DelegatedPublishMu.Unlock()

		delay = min(delay*2, maxDelay)
	}
}

// stopDelegatedRetry cancels any active delegated-infra retry goroutine and
// waits for it to exit. It is called on handler shutdown (not in
// ShutdownTier3Pipelines) so pending Delete retries survive mode transitions
// and informer-factory restarts.
func (h *Handler) stopDelegatedRetry() {
	h.tier3Mu.Lock()
	if h.tier3DelegatedRetryCancel != nil {
		close(h.tier3DelegatedRetryCancel)
		h.tier3DelegatedRetryCancel = nil
	}
	h.tier3Mu.Unlock()

	h.tier3DelegatedRetryWg.Wait()
}

func (h *Handler) clearDelegatedRetry(cancelCh chan struct{}) {
	h.tier3Mu.Lock()
	if h.tier3DelegatedRetryCancel == cancelCh {
		h.tier3DelegatedRetryCancel = nil
	}
	h.tier3Mu.Unlock()
}

func (h *Handler) snapshotDelegatedDesired() map[string]infra.DetectedInfra {
	h.tier3Mu.Lock()
	defer h.tier3Mu.Unlock()
	return cloneDetectedInfraMap(h.tier3DelegatedDesired)
}

func cloneDetectedInfraMap(src map[string]infra.DetectedInfra) map[string]infra.DetectedInfra {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]infra.DetectedInfra, len(src))
	for name, d := range src {
		dst[name] = cloneDetectedInfra(d)
	}
	return dst
}

func (h *Handler) computeDelegatedEvents(delegated map[string]infra.DetectedInfra) []delegatedBrokerEvent {
	h.tier3Mu.Lock()
	defer h.tier3Mu.Unlock()
	if h.tier3Delegated == nil {
		h.tier3Delegated = make(map[string]infra.DetectedInfra)
	}
	h.tier3DelegatedDesired = cloneDetectedInfraMap(delegated)
	var events []delegatedBrokerEvent
	for name, prev := range h.tier3Delegated {
		if _, keep := delegated[name]; !keep {
			delete(h.tier3Delegated, name)
			events = append(events, delegatedBrokerEvent{
				eventType: broker.Delete,
				infra:     prev,
				hasPrev:   true,
				prev:      prev,
			})
		}
	}
	for name, cur := range delegated {
		prev, exists := h.tier3Delegated[name]
		if exists && equalDetectedInfra(prev, cur) {
			continue
		}
		h.tier3Delegated[name] = cloneDetectedInfra(cur)
		evType := broker.Add
		if exists {
			evType = broker.Update
		}
		events = append(events, delegatedBrokerEvent{
			eventType: evType,
			infra:     cur,
			hasPrev:   exists,
			prev:      prev,
		})
	}
	return events
}

func (h *Handler) rollbackDelegatedInfra(ev delegatedBrokerEvent) {
	h.tier3Mu.Lock()
	defer h.tier3Mu.Unlock()
	if h.tier3Delegated == nil {
		return
	}
	name := ev.infra.Name
	cur, exists := h.tier3Delegated[name]
	if ev.eventType == broker.Delete {
		if !exists {
			h.tier3Delegated[name] = cloneDetectedInfra(ev.prev)
		}
		return
	}
	if !exists || !equalDetectedInfra(cur, ev.infra) {
		return
	}
	if ev.hasPrev {
		h.tier3Delegated[name] = cloneDetectedInfra(ev.prev)
	} else {
		delete(h.tier3Delegated, name)
	}
}

func (h *Handler) publishDelegatedInfra(eventType broker.EventType, d infra.DetectedInfra) error {
	if h.Broker == nil {
		h.logDebugf("Tier-3 delegated infra publish skipped for %q (%s): broker is nil", d.Name, eventType)
		return nil
	}
	msg := &broker.Message{
		ObjectType: broker.InfraDetected,
		EventType:  eventType,
		Object: &broker.DetectedInfraPayload{
			Name:          d.Name,
			MatchedCRDs:   slices.Clone(d.MatchedCRDs),
			MatchedLabels: slices.Clone(d.MatchedLabelPairs),
			ClusterID:     h.clusterID,
		},
	}
	if err := h.Broker.Publish(config.DefaultInfraDetectedSubject, msg); err != nil {
		h.logWarnf("Tier-3 delegated infra publish failed for %q (%s): %v", d.Name, eventType, err)
		return err
	}
	return nil
}

func cloneDetectedInfra(d infra.DetectedInfra) infra.DetectedInfra {
	d.MatchedCRDs = slices.Clone(d.MatchedCRDs)
	d.MatchedLabelPairs = slices.Clone(d.MatchedLabelPairs)
	return d
}

func equalDetectedInfra(a, b infra.DetectedInfra) bool {
	return a.Name == b.Name &&
		a.MatchedLabels == b.MatchedLabels &&
		a.Tier3ResourceKey == b.Tier3ResourceKey &&
		a.DelegateToAdapter == b.DelegateToAdapter &&
		slices.Equal(a.MatchedCRDs, b.MatchedCRDs) &&
		slices.Equal(a.MatchedLabelPairs, b.MatchedLabelPairs)
}

func (h *Handler) reconcileTier3Managers(desired map[string]infra.DetectedInfra, pipelineConfigs map[string]config.PipelineConfigs, blackList []string) {
	h.tier3Mu.Lock()
	if h.tier3Managers == nil {
		h.tier3Managers = make(map[string]*tier3Pipeline)
	}

	for name, mgr := range h.tier3Managers {
		if _, keep := desired[name]; !keep {
			h.logDebugf("Stopping Tier-3 pipeline for %q (undetected or disabled)", name)
			mgr.stop()
			delete(h.tier3Managers, name)
			h.deleteTier3Stores(name)
		}
	}

	for name, d := range desired {
		scoped := scopedTier3Configs(d, pipelineConfigs, blackList)
		nextEntries := normalizeScopedEntries(scoped)
		if mgr, running := h.tier3Managers[name]; running {
			if equalPipelineConfigs(mgr.entries, nextEntries) {
				continue
			}
			// Scoped config changed (for example, a new indicator CRD was
			// installed or PublishTo/Events updated); recycle the manager.
			h.logDebugf("Restarting Tier-3 pipeline for %q (scoped config changed)", name)
			mgr.stop()
			delete(h.tier3Managers, name)
			h.deleteTier3Stores(name)
		}
		if len(scoped) == 0 {
			h.logDebugf("Skipping Tier-3 pipeline for %q: no scoped pipeline configs for key %q", name, d.Tier3ResourceKey)
			continue
		}
		mgr := &tier3Pipeline{stopCh: make(chan struct{}), entries: nextEntries}
		h.tier3Managers[name] = mgr
		h.tier3Wg.Add(1)
		go func(infraName string, cfgs map[string]config.PipelineConfigs, ch chan struct{}) {
			defer h.tier3Wg.Done()
			h.runTier3Pipeline(infraName, cfgs, ch)
		}(name, scoped, mgr.stopCh)
	}
	h.tier3Mu.Unlock()
}

func normalizeScopedEntries(scoped map[string]config.PipelineConfigs) config.PipelineConfigs {
	entries := scoped[config.LocalResourceKey]
	if len(entries) == 0 {
		return nil
	}
	normalized := make(config.PipelineConfigs, len(entries))
	for i, entry := range entries {
		events := slices.Clone(entry.Events)
		slices.Sort(events)
		entry.Events = slices.Compact(events)
		normalized[i] = entry
	}
	slices.SortFunc(normalized, comparePipelineConfig)
	return slices.CompactFunc(normalized, equalPipelineConfig)
}

func comparePipelineConfig(a, b config.PipelineConfig) int {
	if c := cmp.Compare(a.Name, b.Name); c != 0 {
		return c
	}
	if c := cmp.Compare(a.PublishTo, b.PublishTo); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Tier, b.Tier); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Depth, b.Depth); c != 0 {
		return c
	}
	return cmp.Compare(strings.Join(a.Events, "\x00"), strings.Join(b.Events, "\x00"))
}

func equalPipelineConfig(a, b config.PipelineConfig) bool {
	return a.Name == b.Name &&
		a.PublishTo == b.PublishTo &&
		a.Tier == b.Tier &&
		a.Depth == b.Depth &&
		slices.Equal(a.Events, b.Events)
}

func equalPipelineConfigs(a, b config.PipelineConfigs) bool {
	return slices.EqualFunc(a, b, equalPipelineConfig)
}

// scopedTier3Configs resolves the informer entries for a detected Tier-3
// infrastructure and maps them under config.LocalResourceKey, which is a stage
// key consumed by pipeline.New. It prefers explicit entries under
// d.Tier3ResourceKey when present and otherwise derives default Tier-3 entries
// from d.MatchedCRDs so standard startup and reload paths (which populate only
// "global" and "local") work out of the box. Any resource already registered in
// the primary global or local pipeline is skipped to avoid attaching duplicate
// event handlers to the same shared informer. A derived entry that the watch-list
// blacklists is skipped too; the infrastructure's other entries stay.
func scopedTier3Configs(d infra.DetectedInfra, all map[string]config.PipelineConfigs, blackList []string) map[string]config.PipelineConfigs {
	raw := tier3Entries(d, all, blackList)
	global := all[config.GlobalResourceKey]
	local := all[config.LocalResourceKey]
	entries := make(config.PipelineConfigs, 0, len(raw))
	for _, entry := range raw {
		if global.Contains(entry.Name) || local.Contains(entry.Name) {
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil
	}
	return map[string]config.PipelineConfigs{
		config.LocalResourceKey: entries,
	}
}

// tier3Entries returns the configured entries of a detected infrastructure or, if
// there are none, entries derived from its CRDs without the blacklisted ones.
func tier3Entries(d infra.DetectedInfra, all map[string]config.PipelineConfigs, blackList []string) config.PipelineConfigs {
	if d.Tier3ResourceKey != "" && len(all[d.Tier3ResourceKey]) > 0 {
		return slices.Clone(all[d.Tier3ResourceKey])
	}
	entries := make(config.PipelineConfigs, 0, len(d.MatchedCRDs))
	for _, crd := range d.MatchedCRDs {
		if isBlacklisted(blackList, crd) {
			continue
		}
		entries = append(entries, config.PipelineConfig{
			Name:      crd,
			PublishTo: config.DefaultPublishingSubject,
			Events:    config.DefaultEvents,
			Tier:      config.Tier3,
		})
	}
	return entries
}

func (h *Handler) runTier3Pipeline(name string, pipelineConfigs map[string]config.PipelineConfigs, stopCh chan struct{}) {
	if h.tier3Starter != nil {
		h.tier3Starter(name, pipelineConfigs, stopCh)
		return
	}

	h.lifecycleMu.Lock()
	inf := h.informer
	h.lifecycleMu.Unlock()
	if inf == nil {
		h.logWarnf("Tier-3 pipeline for %q skipped: informer is nil", name)
		return
	}

	h.logDebugf("Starting Tier-3 pipeline for %q", name)
	pipelineConfigs = h.Snapshot.Admit(pipelineConfigs, h.outputFiltration.ResourceSet)
	pl := pipeline.New(
		h.Log, inf, h.activeEmit(), pipelineConfigs, stopCh, h.clusterID, h.outputFiltration,
		pipeline.WithSnapshot(h.Snapshot),
		pipeline.WithServiceURLRetryWaitGroup(&h.tier3URLRetryWg),
	)
	result := pl.Run()
	if result == nil {
		h.failDiscovery(ErrNewPipeline(ErrNilPipelineResult()))
		return
	}
	if result.Error != nil {
		h.failDiscovery(ErrNewPipeline(result.Error))
		return
	}

	h.registerTier3Stores(name, result, stopCh)
}

// waitForSnapshotTier3 waits for the Tier-3 pipelines of a one-shot run. They
// share the snapshot's deadline, so this never outlasts it.
func (h *Handler) waitForSnapshotTier3() {
	if h.Snapshot != nil {
		h.tier3Wg.Wait()
	}
}

func (h *Handler) registerTier3Stores(name string, result *pipeline.Result, stopCh chan struct{}) {
	stores, ok := result.Data.(map[string]cache.Store)
	if !ok {
		h.logWarnf("Tier-3 pipeline for %q returned unexpected result data type %T (expected map[string]cache.Store); snapshot stores not registered", name, result.Data)
		return
	}
	if len(stores) == 0 {
		h.logWarnf("Tier-3 pipeline for %q returned empty store map; snapshot stores not registered", name)
		return
	}

	h.tier3Mu.Lock()
	defer h.tier3Mu.Unlock()

	select {
	case <-stopCh:
		return
	default:
	}

	activeMgr, ok := h.tier3Managers[name]
	if !ok || activeMgr == nil || activeMgr.stopCh != stopCh {
		return
	}

	h.setTier3Stores(name, stores)
	h.sendInventories(stopCh, stores)
}

// ShutdownTier3Pipelines stops every running Tier-3 pipeline, clears the active
// manager registry, and waits for all Tier-3 goroutines to exit. Delegated
// infra history (tier3Delegated) is preserved across informer-factory restarts
// so steady-state resyncs do not emit duplicate Add events. It is safe to call
// multiple times.
func (h *Handler) ShutdownTier3Pipelines() {
	h.tier3Mu.Lock()
	for name, mgr := range h.tier3Managers {
		h.logDebugf("Shutting down Tier-3 pipeline for %q", name)
		mgr.stop()
		delete(h.tier3Managers, name)
	}
	h.clearTier3Stores()
	h.tier3Mu.Unlock()

	h.tier3Wg.Wait()
	// Every Tier-3 manager's stopCh is closed above, so start(key, stopCh)
	// refuses new retries before this wait completes.
	h.tier3URLRetryWg.Wait()
}
