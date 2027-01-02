package meshsync

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/pkg/model"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
)

func (h *Handler) getSystemChannels() (channels.StopChannel, channels.ReSyncChannel) {
	var stopCh channels.StopChannel
	if rawStop, ok := h.channelPool[channels.Stop]; ok && rawStop != nil {
		var asserted bool
		stopCh, asserted = rawStop.(channels.StopChannel)
		if !asserted {
			h.logWarnf("channelPool[%q] has unexpected type %T, expected channels.StopChannel", channels.Stop, rawStop)
		}
	}
	var resyncCh channels.ReSyncChannel
	if rawResync, ok := h.channelPool[channels.ReSync]; ok && rawResync != nil {
		var asserted bool
		resyncCh, asserted = rawResync.(channels.ReSyncChannel)
		if !asserted {
			h.logWarnf("channelPool[%q] has unexpected type %T, expected channels.ReSyncChannel", channels.ReSync, rawResync)
		}
	}
	return stopCh, resyncCh
}

func (h *Handler) startAndTrackDiscoveryLocked() {
	if h.stopped {
		return
	}
	pipelineCh := make(chan struct{})
	h.currentPipelineCh = pipelineCh
	h.discoveryWg.Add(1)
	go func(ch chan struct{}) {
		defer h.discoveryWg.Done()
		h.logDebugf("h.startDiscovery starting with channel %p", ch)
		h.runDiscovery(ch)
		h.logDebugf("h.startDiscovery completed for channel %p", ch)
	}(pipelineCh)
}

func (h *Handler) runDiscovery(pipelineCh chan struct{}) {
	defer h.Snapshot.Finish()
	// If discovery exits before Tier-3 detection, release any pending adds
	// so a failed or empty initial run cannot suppress future installs; skip
	// requesting another resync when this pass was already stopped.
	defer h.finishInitialTier3Adds(pipelineCh, nil)
	if h.DiscoveryStarter != nil {
		h.DiscoveryStarter(pipelineCh)
		return
	}
	h.startDiscovery(pipelineCh)
}

// Only the Run goroutine invokes stopCurrentDiscoveryLocked, ensuring single-owner
// channel closure. Pipeline channels are only closed and never sent on, so the
// select-default probe safely detects closures without misinterpreting sent data.
func (h *Handler) stopCurrentDiscoveryLocked() {
	if h.currentPipelineCh != nil {
		select {
		case <-h.currentPipelineCh:
			// already closed
		default:
			h.logDebugf("Closing previous pipelineCh (%p) to stop existing discovery.", h.currentPipelineCh)
			close(h.currentPipelineCh)
		}
	}
}

// resyncRequests returns the channel Run takes resync requests from. A one-shot
// run ignores them: a restart would leave a half-finished snapshot.
func (h *Handler) resyncRequests() <-chan struct{} {
	if h.Snapshot != nil {
		return nil
	}
	_, resyncCh := h.getSystemChannels()
	return resyncCh
}

func (h *Handler) updateInformer() error {
	if h.InformerUpdater != nil {
		return h.InformerUpdater()
	}
	return h.UpdateInformer()
}

// Run drives the discovery lifecycle for this Handler until Stop is closed. It
// must not be invoked concurrently on the same Handler: debounce and discovery
// lifecycle state live on the struct.
func (h *Handler) Run() {
	resyncCh := h.resyncRequests()
	stopCh := h.stopSignal()

	debounceDur := h.DebounceDuration
	if debounceDur <= 0 {
		debounceDur = 5 * time.Second
	}

	h.lifecycleMu.Lock()
	h.stopped = false
	h.startAndTrackDiscoveryLocked()
	h.lifecycleMu.Unlock()

	defer func() {
		h.logDebugf("Run: defer function executing.")
		h.lifecycleMu.Lock()
		h.stopped = true
		h.stopCurrentDiscoveryLocked()
		h.lifecycleMu.Unlock()

		h.logDebugf("Run: Waiting for final discovery goroutine to complete...")
		h.discoveryWg.Wait()
		h.logDebugf("Run: Final discovery goroutine completed.")

		h.logDebugf("Run: Shutting down Tier-3 pipelines...")
		h.ShutdownTier3Pipelines()
		h.stopDelegatedRetry()
		h.logDebugf("Run: Tier-3 pipelines shut down.")

		h.ShutdownInformer()

		// Drain any remaining output queue items after informers and tracked
		// Service URL retries have finished exiting (ShutdownInformer normally
		// does this already; keeping it here covers mock/nil informer paths).
		h.drainCurrentQueue()

		h.logDebugf("Run: Waiting for active session goroutines to complete...")
		h.sessionsWg.Wait()
		h.logDebugf("Run: Active session goroutines completed.")
	}()

	var debounceTimer *time.Timer
	var debounceCh <-chan time.Time
	defer func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
		}
	}()

loop:
	for {
		select {
		case <-stopCh:
			h.logDebugf("Run: Received stop signal. Breaking loop.")
			break loop

		// Never ready in continuous mode, where Snapshot is nil.
		case <-h.Snapshot.Done():
			h.logDebugf("Run: One-shot discovery finished. Breaking loop.")
			break loop

		case <-resyncCh:
			h.logDebugf("Run: Received ReSync signal.")
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			debounceTimer = time.NewTimer(debounceDur)
			debounceCh = debounceTimer.C

		// The debounce tick is handled here on the Run goroutine rather than in a
		// time.AfterFunc callback, so restarts and shutdown share one goroutine
		// and discoveryWg.Add and Wait can never race.
		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			if h.restartDiscovery(stopCh) {
				break loop
			}
		}
	}
	h.logDebugf("Stopping Run function.")
}

// restartDiscovery drains the previous discovery pipeline and starts a fresh
// one. It reports true when Stop was observed, telling the caller to break its
// loop.
func (h *Handler) restartDiscovery(stopCh <-chan struct{}) bool {
	// Signal previous discovery pipeline to stop
	h.lifecycleMu.Lock()
	if h.stopped {
		h.lifecycleMu.Unlock()
		return true
	}
	h.stopCurrentDiscoveryLocked()
	h.lifecycleMu.Unlock()

	// Wait for existing discovery goroutine to finish
	h.logDebugf("Waiting for existing discovery goroutine to complete...")
	h.discoveryWg.Wait()
	h.logDebugf("Existing discovery goroutine completed.")

	// Stop active Tier-3 pipelines before UpdateInformer shuts down the shared
	// informer factory, otherwise Tier-3-only informers can block shutdown and
	// leave stale managers registered across factory replacement.
	h.logDebugf("Shutting down Tier-3 pipelines before informer update...")
	h.ShutdownTier3Pipelines()
	h.logDebugf("Tier-3 pipelines shut down.")

	// Stop may have arrived while the previous pipeline was draining; honor it
	// before starting anything new.
	if stopCh != nil {
		select {
		case <-stopCh:
			h.logDebugf("Run: Received stop signal while waiting for discovery. Breaking loop.")
			return true
		default:
		}
	}

	// Update informer before starting new discovery. If replacement fails, the
	// previous informer factory may already be stopped, so wait for exiting
	// Service URL retries, drain the queue, and leave discovery paused rather
	// than restarting on a dead factory.
	if err := h.updateInformer(); err != nil {
		h.setLastDiscoveryError(discoveryErrInformerUpdate)
		h.logError(ErrNewInformer(err))
		h.urlRetryWg.Wait()
		h.drainCurrentQueue()
		return false
	}
	h.setLastDiscoveryError("")
	// Wait for the previous run's Service URL retries and drain its output
	// queue now that its informers have been shut down, then clear any
	// resettable output cache (such as ContentDeduplicatorWriter) before
	// starting a fresh discovery run so a resync republishes unchanged resources.
	h.urlRetryWg.Wait()
	h.drainCurrentQueue()
	if h.outputReset != nil {
		h.outputReset()
	}

	h.lifecycleMu.Lock()
	if h.stopped {
		h.lifecycleMu.Unlock()
		return true
	}
	h.logDebugf("Starting new discovery process...")
	// Record lastResyncAt only when a resync actually starts (after stop checks
	// and UpdateInformer succeed). Initial startup discovery intentionally does
	// not stamp lastResyncAt.
	h.recordResyncStart()
	h.startAndTrackDiscoveryLocked()
	h.lifecycleMu.Unlock()
	return false
}

func (h *Handler) UpdateInformer() error {
	if h.kubeClient == nil {
		return ErrNilClient()
	}
	dynamicClient, err := dynamic.NewForConfig(&h.kubeClient.RestConfig)
	if err != nil {
		return ErrNewInformer(err)
	}
	metadataClient, metaErr := newMetadataClient(&h.kubeClient.RestConfig)
	if metaErr != nil {
		// Not fatal, as in New: full-depth kinds keep working, and shallow kinds
		// are skipped and reported until a later resync creates the client.
		h.logWarn(ErrNewInformer(metaErr))
		metadataClient = nil
	}
	listOptionsFunc, err := GetListOptionsFunc(h.Config)
	if err != nil {
		return ErrNewInformer(err)
	}
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	if h.informer != nil {
		h.logDebugf("Shutting down existing informer before update.")
		h.informer.Shutdown()
	}
	if h.metadataInformer != nil {
		h.logDebugf("Shutting down existing metadata informer before update.")
		h.metadataInformer.Shutdown()
	}
	h.logDebugf("Creating new dynamic and metadata shared informer factories.")
	h.informer = GetDynamicInformer(h.Config, dynamicClient, listOptionsFunc)
	h.metadataInformer = GetMetadataInformer(h.Config, metadataClient, listOptionsFunc)
	return nil
}

func (h *Handler) ShutdownInformer() {
	h.lifecycleMu.Lock()
	inf := h.informer
	metaInf := h.metadataInformer
	// Informers are nulled before shutdown so that the deferred ShutdownInformer call
	// in pkg/lib/meshsync/meshsync.go remains an idempotent safe no-op.
	h.informer = nil
	h.metadataInformer = nil
	h.lifecycleMu.Unlock()

	if inf != nil {
		h.logDebugf("Shutting down informer...")
		inf.Shutdown()
		h.logDebugf("Shutting down informer done.")
	}
	if metaInf != nil {
		h.logDebugf("Shutting down metadata informer...")
		metaInf.Shutdown()
		h.logDebugf("Shutting down metadata informer done.")
	}
	// Wait for tracked Tier-1 Service URL retries while the output queue is
	// still open so an emit that passed its stop-channel check does not hit
	// ErrQueueClosed.
	h.urlRetryWg.Wait()
	h.drainCurrentQueue()
}

// requestChannelBuffer bounds how many broker requests can queue on reqChan so
// a delivery already in flight at shutdown lands in the buffer instead of
// blocking the broker's forwarding goroutine on an unread channel before
// Unsubscribe takes effect (matching execInputChannelBuffer in exec.go).
const requestChannelBuffer = 256

var (
	requestSubscribeBaseBackoff = 500 * time.Millisecond
	requestSubscribeMaxBackoff  = 30 * time.Second
	onRequestBackoffWait        func()
)

func (h *Handler) ListenToRequests() {
	stopCh := h.stopSignal()
	delay := requestSubscribeBaseBackoff

	for {
		reqChan, subject, listenerConfigs, ok := h.subscribeRequestLoop()
		if !ok {
			break
		}

		start := time.Now()
		closed := h.serveRequestChannel(stopCh, reqChan, listenerConfigs)
		lasted := time.Since(start)
		h.unsubscribeRequestListener(subject)

		if !closed || stopChannelClosed(stopCh) {
			break
		}

		if lasted >= requestSubscribeBaseBackoff {
			delay = requestSubscribeBaseBackoff
		}
		h.logInfo("Request channel closed; re-subscribing ListenToRequests")
		if !waitRequestBackoff(stopCh, jitteredDelay(delay)) {
			break
		}
		delay = min(delay*2, requestSubscribeMaxBackoff)
	}
	h.logDebugf("Stopping ListenToRequests")
}

// serveRequestChannel reads requests until stopCh closes (returning false) or
// reqChan closes (returning true).
func (h *Handler) serveRequestChannel(
	stopCh <-chan struct{},
	reqChan <-chan *broker.Message,
	listenerConfigs map[string]config.ListenerConfig,
) bool {
	for {
		select {
		case <-stopCh:
			return false
		case request, ok := <-reqChan:
			if !ok {
				return true
			}
			h.handleRequest(request, listenerConfigs)
		}
	}
}

// subscribeRequestLoop retries loading listener config and subscribing to the
// request subject with bounded exponential backoff so a transient failure
// never silently black-holes control requests until restart. Repeated identical
// errors are downgraded to debug after the first error log to avoid flooding
// logs on permanent failures.
func (h *Handler) subscribeRequestLoop() (chan *broker.Message, string, map[string]config.ListenerConfig, bool) {
	stopCh := h.stopSignal()
	if h.Broker == nil {
		// No broker will appear later; log once and wait for stop without retry churn.
		if _, err := h.loadListenerConfigs(); err != nil {
			h.logError(err)
		}
		h.logError(ErrSubscribeRequest(ErrNilBroker()))
		<-stopCh
		return nil, "", nil, false
	}

	delay := requestSubscribeBaseBackoff
	lastErr := ""
	for {
		reqChan, subject, listenerConfigs, err := h.attemptRequestSubscribe()
		if err == nil {
			return reqChan, subject, listenerConfigs, true
		}
		if msg := err.Error(); msg != lastErr {
			h.logError(err)
			lastErr = msg
		} else {
			h.logDebugf("Retrying request-stream subscribe after error: %s", msg)
		}
		if !waitRequestBackoff(stopCh, jitteredDelay(delay)) {
			return nil, "", nil, false
		}
		delay = min(delay*2, requestSubscribeMaxBackoff)
	}
}

func (h *Handler) attemptRequestSubscribe() (chan *broker.Message, string, map[string]config.ListenerConfig, error) {
	listenerConfigs, err := h.loadListenerConfigs()
	if err != nil {
		return nil, "", nil, err
	}
	if strings.TrimSpace(listenerConfigs[config.RequestStream].SubscribeTo) == "" {
		return nil, "", nil, ErrSubscribeRequest(ErrInvalidRequest)
	}
	reqChan, subject, subErr := h.initRequestListener(listenerConfigs)
	if subErr != nil {
		return nil, "", nil, ErrSubscribeRequest(subErr)
	}
	return reqChan, subject, listenerConfigs, nil
}

func jitteredDelay(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func waitRequestBackoff(stopCh <-chan struct{}, d time.Duration) bool {
	if stopChannelClosed(stopCh) {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	if onRequestBackoffWait != nil {
		onRequestBackoffWait()
	}
	select {
	case <-stopCh:
		return false
	case <-timer.C:
		return true
	}
}

// loadListenerConfigs reads the broker listener configuration. ListenersKey is
// written once during startup in pkg/lib/meshsync.Run before ListenToRequests
// starts and is not mutated by updatePipelineConfig or applyWatchList, so it
// does not need configMu.
func (h *Handler) loadListenerConfigs() (map[string]config.ListenerConfig, error) {
	if h.Config == nil {
		return nil, ErrGetObject(ErrNilConfig())
	}
	listenerConfigs := make(map[string]config.ListenerConfig, 10)
	if err := h.Config.GetObject(config.ListenersKey, &listenerConfigs); err != nil {
		return nil, ErrGetObject(err)
	}
	return listenerConfigs, nil
}

func (h *Handler) initRequestListener(
	listenerConfigs map[string]config.ListenerConfig,
) (chan *broker.Message, string, error) {
	reqChan := make(chan *broker.Message, requestChannelBuffer)
	cfg := listenerConfigs[config.RequestStream]
	if h.Broker == nil {
		return reqChan, "", ErrNilBroker()
	}

	h.logDebugf("Listening for requests in: %s", cfg.SubscribeTo)
	return reqChan, cfg.SubscribeTo, h.Broker.SubscribeWithChannel(
		cfg.SubscribeTo,
		cfg.ConnectionName,
		reqChan,
	)
}

// unsubscribeRequestListener tears down the request-stream subscription on
// shutdown so the broker stops delivering to reqChan and releases its
// forwarding goroutine. Without this, repeated restarts on a shared broker
// (such as embedded MeshSync in Meshery Server) leak subscriptions and
// goroutines.
func (h *Handler) unsubscribeRequestListener(subject string) {
	if h.Broker == nil {
		return
	}
	if err := h.Broker.Unsubscribe(subject); err != nil {
		h.logError(ErrSubscribeRequest(err))
	}
}

func (h *Handler) handleRequest(
	request *broker.Message,
	listenerConfigs map[string]config.ListenerConfig,
) {
	if request == nil || request.Request == nil {
		h.logError(ErrInvalidRequest)
		return
	}

	switch request.Request.Entity {
	case broker.LogRequestEntity:
		h.handleLogRequest(request, listenerConfigs)

	case "informer-store":
		h.handleInformerStoreRequest(request)

	case broker.ReSyncDiscoveryEntity:
		h.handleResyncRequest()

	case broker.ExecRequestEntity:
		h.handleExecRequest(request, listenerConfigs)

	case broker.ActiveExecEntity:
		h.handleActiveExecRequest()

	case "meshsync-meta":
		h.publishMeshSyncMeta()
	}
}

func (h *Handler) handleLogRequest(
	request *broker.Message,
	listenerConfigs map[string]config.ListenerConfig,
) {
	h.logDebugf("Starting log session")
	if err := h.processLogRequest(
		request.Request.Payload,
		listenerConfigs[config.LogStream],
	); err != nil {
		h.logError(err)
		return
	}
}

// stopChannelClosed reports whether stopCh has already been closed.
func stopChannelClosed(stopCh <-chan struct{}) bool {
	if stopCh == nil {
		return false
	}
	select {
	case <-stopCh:
		return true
	default:
		return false
	}
}

// tryAcquireSnapshotSlot enforces at most one in-flight informer-store
// snapshot without queueing extra goroutines behind a busy publish.
func (h *Handler) tryAcquireSnapshotSlot() (func(), bool) {
	h.snapshotOnce.Do(func() {
		h.snapshotSem = make(chan struct{}, 1)
	})
	select {
	case h.snapshotSem <- struct{}{}:
		return func() { <-h.snapshotSem }, true
	default:
		return nil, false
	}
}

// TODO: Add this to the broker pkg
func (h *Handler) handleInformerStoreRequest(request *broker.Message) {
	if h.Broker == nil {
		h.logError(ErrNilBroker())
		return
	}

	// TODO: Update broker pkg in Meshkit to include Reply types
	var payload struct{ Reply string }

	data, err := json.Marshal(request.Request.Payload)
	if err != nil {
		h.logError(err)
		return
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		h.logError(err)
		return
	}

	stopCh := h.stopSignal()
	if stopChannelClosed(stopCh) {
		h.logDebugf("Dropping informer-store request: stop signal received")
		return
	}

	release, ok := h.tryAcquireSnapshotSlot()
	if !ok {
		h.logWarnf("Dropping informer-store request for %q: snapshot already in flight", payload.Reply)
		return
	}

	if !h.trackSession(func() {
		h.publishInformerStore(payload.Reply, stopCh)
		ctx, cancel := h.newInventoryRound()
		defer cancel()
		// A slow API server must not hold up the next snapshot.
		release()
		h.publishInventories(ctx, h.watchedResources())
	}) {
		release()
		h.logDebugf("Dropping informer-store request: handler already stopped")
	}
}

func (h *Handler) publishInformerStore(reply string, stopCh <-chan struct{}) {
	parsedObjects, ok := h.listStoreObjectsWithStop(stopCh)
	if !ok {
		h.logDebugf("Aborting informer-store snapshot publish: stop signal received")
		return
	}

	h.logDebugf("Publishing the data from informer stores to the subject: %s", reply)

	for len(parsedObjects) > 0 {
		if stopChannelClosed(stopCh) {
			h.logDebugf("Aborting informer-store snapshot publish: stop signal received")
			return
		}
		n := nextBatchLen(parsedObjects)
		batch := parsedObjects[:n:n]
		parsedObjects = parsedObjects[n:]
		// broker.Handler.Publish takes no context: MeshKit's NATS Publish writes
		// into the client outbound buffer without waiting for the server, and
		// ChannelBrokerHandler.Publish bounds waits via PublishToChannelDelay.
		// A custom blocking Publish cannot be interrupted mid-call by stopCh.
		if err := h.Broker.Publish(reply, &broker.Message{Object: batch}); err != nil {
			h.logError(err)
			h.logWarnf("Snapshot is missing: %s", resourceNames(batch))
		}
	}
}

func (h *Handler) handleResyncRequest() {
	h.logDebugf("Resyncing")
	_, resyncCh := h.getSystemChannels()
	if resyncCh != nil {
		if !resyncCh.ReSyncInformerWithStop(h.stopSignal()) {
			h.logDebugf("Dropping resync request: stop signal received")
		}
	}
}

func (h *Handler) handleExecRequest(
	request *broker.Message,
	listenerConfigs map[string]config.ListenerConfig,
) {
	h.logDebugf("Starting interactive session")
	if err := h.processExecRequest(
		request.Request.Payload,
		listenerConfigs[config.ExecShell],
	); err != nil {
		h.logError(err)
		return
	}
}

func (h *Handler) handleActiveExecRequest() {
	h.logDebugf("Connecting to channel pool")
	if err := h.processActiveExecRequest(); err != nil {
		h.logError(err)
		return
	}
}

func (h *Handler) serverVersion() string {
	if h.Config != nil {
		serverCfg := make(map[string]string)
		if err := h.Config.GetObject(config.ServerKey, &serverCfg); err != nil {
			if h.Log != nil {
				h.Log.Debugf("falling back to default server version: %v", err)
			}
		} else if serverCfg["version"] != "" {
			return serverCfg["version"]
		}
	}
	return config.Server["version"]
}

func (h *Handler) publishMeshSyncMeta() {
	h.logDebugf("Publishing MeshSync metadata to the subject")
	if h.Broker == nil {
		h.logError(ErrNilBroker())
		return
	}
	err := h.Broker.Publish("meshsync-meta", &broker.Message{
		Object: h.serverVersion(),
	})
	if err != nil {
		h.logError(err)
		return
	}
}

type namedStore struct {
	name  string
	store cache.Store
}

func appendUniqueStore(stores []namedStore, seen map[cache.Store]struct{}, name string, store cache.Store) []namedStore {
	if store == nil {
		return stores
	}
	if reflect.TypeOf(store).Comparable() {
		if _, exists := seen[store]; exists {
			return stores
		}
		seen[store] = struct{}{}
	}
	return append(stores, namedStore{name: name, store: store})
}

func (h *Handler) collectSnapshotStores() []namedStore {
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()

	stores := make([]namedStore, 0, len(h.stores))
	seenStores := make(map[cache.Store]struct{}, len(h.stores))
	for name, v := range h.stores {
		stores = appendUniqueStore(stores, seenStores, name, v)
	}
	for _, infraStores := range h.tier3Stores {
		for name, v := range infraStores {
			stores = appendUniqueStore(stores, seenStores, name, v)
		}
	}
	return stores
}

func (h *Handler) listStoreObjects() []model.KubernetesResource {
	parsedObjects, _ := h.listStoreObjectsWithStop(nil)
	return parsedObjects
}

func (h *Handler) listStoreObjectsWithStop(stopCh <-chan struct{}) ([]model.KubernetesResource, bool) {
	parsedObjects := make([]model.KubernetesResource, 0)
	seenUIDs := make(map[string]struct{})
	for _, ns := range h.collectSnapshotStores() {
		if stopChannelClosed(stopCh) {
			return nil, false
		}
		for _, obj := range ns.store.List() {
			if stopChannelClosed(stopCh) {
				return nil, false
			}
			if parsed, ok := h.convertStoreObject(ns.name, obj, seenUIDs); ok {
				parsedObjects = append(parsedObjects, parsed)
			}
		}
	}
	return parsedObjects, true
}

func (h *Handler) convertStoreObject(
	pipelineName string,
	obj interface{},
	seenUIDs map[string]struct{},
) (model.KubernetesResource, bool) {
	switch resource := obj.(type) {
	case *unstructured.Unstructured:
		if resource == nil || !h.allowSnapshotMeta(resource, seenUIDs) {
			return model.KubernetesResource{}, false
		}
		return model.ParseList(*resource, broker.Add, h.clusterID), true
	case *metav1.PartialObjectMetadata:
		if resource == nil || !h.allowSnapshotMeta(resource, seenUIDs) {
			return model.KubernetesResource{}, false
		}
		var gvk schema.GroupVersionKind
		if resource.Kind == "" || resource.Kind == "PartialObjectMetadata" {
			gvk = h.resolveKindForPipeline(pipelineName)
		}
		return model.ParsePartialObjectMetadata(resource, gvk, broker.Add, h.clusterID), true
	default:
		return model.KubernetesResource{}, false
	}
}

func (h *Handler) allowSnapshotMeta(meta metav1.Object, seenUIDs map[string]struct{}) bool {
	if !h.outputFiltration.NamespaceSet.Allows(meta.GetNamespace()) {
		return false
	}
	if uid := string(meta.GetUID()); uid != "" {
		if _, exists := seenUIDs[uid]; exists {
			return false
		}
		seenUIDs[uid] = struct{}{}
	}
	return true
}

func (h *Handler) resolveKindForPipeline(pipelineName string) schema.GroupVersionKind {
	gvr, _ := schema.ParseResourceArg(pipelineName)
	if gvr == nil {
		return schema.GroupVersionKind{}
	}
	h.lifecycleMu.Lock()
	resolver := h.kindResolver
	h.lifecycleMu.Unlock()
	if resolver == nil {
		resolver = pipeline.DefaultKindResolver()
	}
	gvk, ok := resolver(*gvr)
	if !ok {
		return schema.GroupVersionKind{}
	}
	return gvk
}

const (
	// watchBaseDelay is the pause between watch iterations under normal
	// conditions - the API server routinely closes long-lived watches and we
	// simply re-establish them.
	watchBaseDelay = 2 * time.Second
	// watchMaxDelay caps the exponential backoff applied to failing or
	// immediately-collapsing watches so a persistently unreachable API server is
	// retried at a steady, bounded rate instead of in a tight loop.
	watchMaxDelay = 2 * time.Minute
)

func (h *Handler) WatchCRDs() {
	h.runWatchLoop("WatchCRDs", h.watchCRDsIteration)
}

// runWatchLoop runs iteration until the stop signal fires, re-establishing the
// watch after each iteration. iteration returns nil when the stop channel is
// closed or the API server closes a healthy watch, and an error when the watch
// could not be established or reported an error.
func (h *Handler) runWatchLoop(name string, iteration func() error) {
	h.logDebugf("meshsync::Handler::%s: starting %s", name, name)

	backoff := watchBaseDelay
loop:
	for {
		start := time.Now()
		err := iteration()
		lasted := time.Since(start)

		var delay time.Duration
		// Treat an iteration as healthy only if it ran without error for at least
		// the base delay. A watch that errors, or that collapses almost
		// immediately (e.g. RBAC denial, API server churn), is backed off
		// exponentially with jitter; a watch that stayed up and cycled normally
		// resets the backoff so routine re-establishment is not penalised.
		if err == nil && lasted >= watchBaseDelay {
			backoff = watchBaseDelay
			delay = watchBaseDelay
		} else {
			if err != nil {
				h.logWarnf("meshsync::Handler::%s: watch iteration failed, backing off %s: %v", name, backoff, err)
			} else {
				h.logDebugf("meshsync::Handler::%s: watch collapsed after %s, backing off %s", name, lasted, backoff)
			}
			delay = jitter(backoff)
			backoff = min(backoff*2, watchMaxDelay)
		}

		// Wait before the next iteration, but wake immediately on a stop signal
		// to ensure a fast shutdown.
		select {
		case <-h.stopSignal():
			break loop
		case <-time.After(delay):
		}
	}
	h.logDebugf("meshsync::Handler::%s: stopping %s", name, name)
}

// jitter returns a duration in [d/2, d] to spread out watch re-establishment
// retries and avoid many MeshSync instances retrying in lockstep against the
// API server.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func (h *Handler) watchCRDsIteration() error {
	ctx, cancel := h.stopContext()
	defer cancel()

	crdWatcher, err := h.createCRDWatcher(ctx)
	if err != nil {
		return err
	}
	// Stop the watcher explicitly rather than relying on ctx cancellation alone,
	// so the streaming connection and its goroutine are released immediately when
	// this iteration returns (stop signal, closed channel, or re-establishment).
	defer crdWatcher.Stop()

	for {
		select {
		case <-h.stopSignal():
			return nil
		case event, ok := <-crdWatcher.ResultChan():
			if !ok {
				h.logDebugf("meshsync::Handler::watchCRDsIteration crdWatcher.ResultChan() was closed")
				return nil
			}
			switch {
			case isCRDMutationEvent(event.Type):
				h.handleCRDEvent(event)
			case event.Type == watch.Error:
				return ErrWatchCRDs(apierrors.FromObject(event.Object))
			default:
				// BOOKMARK carries no CRD spec state.
			}
		}
	}
}

var crdResource = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

func (h *Handler) createCRDWatcher(
	ctx context.Context,
) (watch.Interface, error) {
	if h.kubeClient == nil || h.kubeClient.DynamicKubeClient == nil {
		return nil, ErrNilClient()
	}
	return h.kubeClient.DynamicKubeClient.Resource(crdResource).Watch(ctx, metav1.ListOptions{})
}

func isCRDMutationEvent(t watch.EventType) bool {
	return t == watch.Added || t == watch.Modified || t == watch.Deleted
}

func (h *Handler) handleCRDEvent(event watch.Event) {
	if !isCRDMutationEvent(event.Type) {
		return
	}
	if event.Object == nil {
		h.logDebugf("Handler::WatchCRDs::processEvent event.Object is nil, skipping")
		return
	}

	crd, data, err := parseCRDEvent(event)
	if err != nil {
		h.logError(err)
		return
	}

	if len(crd.Spec.Versions) == 0 {
		h.logDebugf(
			"Handler::WatchCRDs::processEvent: event.Object has empty spec.Versions [%s]",
			string(data),
		)
	}

	gvr := tmpGetGVRForCustomResources(crd)
	if gvr == nil {
		return
	}

	changed, err := h.updatePipelineConfig(event.Type, gvr)
	if err != nil {
		h.logError(err)
		h.logDebugf("skipping informer resync")
		return
	}

	if !changed {
		// The set of watched resources is unchanged (e.g. a MODIFIED event), so a
		// resync would tear down and rebuild every informer - re-listing all
		// watched resource types cluster-wide - for no benefit. Skip it.
		h.logDebugf("crd %s event for %s did not change discovery config; skipping informer resync", event.Type, gvr.String())
		return
	}

	h.logDebugf("Resyncing informer from watch crd")
	_, resyncCh := h.getSystemChannels()
	if resyncCh != nil {
		if !resyncCh.ReSyncInformerWithStop(h.stopSignal()) {
			h.logDebugf("Dropping CRD resync: stop signal received")
		}
	}
}

func parseCRDEvent(event watch.Event) (*kubernetes.CRDItem, []byte, error) {
	data, err := json.Marshal(event.Object)
	if err != nil {
		return nil, nil, err
	}

	crd := &kubernetes.CRDItem{}
	if err := json.Unmarshal(data, crd); err != nil {
		return nil, nil, err
	}

	return crd, data, nil
}

// updatePipelineConfig reflects a CRD watch event in the discovery pipeline
// config and reports whether an informer resync is needed. It returns
// changed=true when Tier-1 watched resources were mutated (a resource
// registered or removed), or when a Tier-3 indicator CRD in tiered mode was
// added or deleted in a way that requires Tier-3 reconciliation. Callers can
// skip the expensive informer resync for events that leave discovery untouched
// - notably MODIFIED events, which controllers such as cert-manager's
// cainjector emit continuously as they rewrite unrelated CRD fields (e.g. the
// conversion webhook caBundle). The GVR is derived solely from
// group/version/plural, none of which a MODIFIED event alters, so such events
// never change what we watch.
func (h *Handler) updatePipelineConfig(
	eventType watch.EventType,
	gvr *schema.GroupVersionResource,
) (changed bool, err error) {
	if gvr == nil {
		return false, nil
	}
	if h.Config == nil {
		return false, ErrGetObject(ErrNilConfig())
	}
	name := fmt.Sprintf("%s.%s.%s", gvr.Resource, gvr.Version, gvr.Group)

	// The MeshSync CR watch rewrites the same config (see applyWatchList), so
	// the whole read-modify-write runs under configMu; otherwise one writer
	// could overwrite the other's change.
	h.configMu.Lock()
	existing := make(map[string]config.PipelineConfigs)
	if err := h.Config.GetObject(config.ResourcesKey, &existing); err != nil {
		h.configMu.Unlock()
		return false, err
	}

	pipelines := existing[config.GlobalResourceKey]
	local := existing[config.LocalResourceKey]
	discoveryCfg := h.loadDiscoveryConfigLocked()
	blacklisted := isBlacklisted(h.BlackList, name)
	_, wasKnown := h.knownCRDs[name]
	alreadyInTier1 := pipelines.Contains(name) || local.Contains(name)

	pipelines, changed = h.applyCRDToPipelinesLocked(eventType, name, pipelines, local)
	if changed {
		existing[config.GlobalResourceKey] = pipelines
		if err := h.Config.SetObject(config.ResourcesKey, existing); err != nil {
			h.configMu.Unlock()
			return false, err
		}
		h.configMu.Unlock()
		return true, nil
	}
	h.configMu.Unlock()

	return h.shouldResyncForTier3CRD(eventType, discoveryCfg, name, wasKnown, alreadyInTier1, blacklisted), nil
}

func (h *Handler) applyCRDToPipelinesLocked(
	eventType watch.EventType,
	name string,
	pipelines config.PipelineConfigs,
	local config.PipelineConfigs,
) (config.PipelineConfigs, bool) {
	switch eventType {
	case watch.Added:
		// Remember every CRD, blacklisted or not, so a watch-list reload can
		// register CRDs the new watch-list no longer blacklists.
		h.rememberCRDLocked(name)
		// Adding is idempotent. A freshly (re)established CRD watch re-lists every
		// existing CRD as ADDED, so registering unconditionally would accumulate
		// duplicate pipeline configs - which in turn register duplicate informer
		// event handlers and double-publish every resource. Only register (and
		// resync for) resources we are not already watching in global or local.
		// A CRD named in the watch-list blacklist or managed by Tier-3 in tiered
		// mode is not registered in Tier-1 global pipelines.
		if pipelines.Contains(name) || local.Contains(name) || isBlacklisted(h.BlackList, name) || h.isTier3ManagedCRD(h.loadDiscoveryConfigLocked(), name) {
			return pipelines, false
		}
		return pipelines.Add(crdPipelineConfigFor(h.watchList, name)), true
	case watch.Deleted:
		delete(h.knownCRDs, name)
		// Leave local entries intact: they may carry user-configured PublishTo
		// or Events that would be lost and replaced with global defaults if the
		// CRD is reinstalled later.
		if !pipelines.Contains(name) {
			return pipelines, false
		}
		return pipelines.Delete(config.PipelineConfig{Name: name}), true
	default:
		// MODIFIED, BOOKMARK, ERROR: the watched-resource set is unchanged, so
		// there is nothing to persist and no reason to resync.
		return pipelines, false
	}
}

const (
	snapshotBatchItems = 5
	// NATS allows 1048576 bytes by default. The gap is room for the envelope.
	snapshotBatchBytes = 1_000_000
)

// nextBatchLen returns how many leading objects fit in one message. It is at
// least 1, so an object that is too big is sent alone and cannot sink others.
// An object that fails to marshal is also sent alone, so Publish reports the error.
func nextBatchLen(objects []model.KubernetesResource) int {
	limit := min(len(objects), snapshotBatchItems)
	total := 0
	for i := range limit {
		// Measure the JSON, since escaping can make it much bigger.
		data, err := json.Marshal(objects[i])
		total += len(data) + 1 // comma
		if err != nil || total > snapshotBatchBytes {
			return max(i, 1)
		}
	}
	return limit
}

func resourceNames(objects []model.KubernetesResource) string {
	names := make([]string, 0, len(objects))
	for _, obj := range objects {
		name := obj.Kind
		if meta := obj.KubernetesResourceMeta; meta != nil {
			if meta.Namespace == "" {
				name = fmt.Sprintf("%s %s", obj.Kind, meta.Name)
			} else {
				name = fmt.Sprintf("%s %s/%s", obj.Kind, meta.Namespace, meta.Name)
			}
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

// TODO: this is temp fix, original is here
// https://github.com/meshery/meshkit/blob/master/utils/kubernetes/crd.go#L49C6-L49C30
// it is panics if crd.Spec.Versions is empty
func tmpGetGVRForCustomResources(crd *kubernetes.CRDItem) *schema.GroupVersionResource {
	if crd == nil {
		return nil
	}

	if len(crd.Spec.Versions) > 0 {
		return kubernetes.GetGVRForCustomResources(crd)
	}

	return &schema.GroupVersionResource{
		Group:    crd.Spec.Group,
		Version:  "",
		Resource: crd.Spec.Names.ResourceName,
	}
}
