package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/pkg/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
)

type RegisterInformer struct {
	log              logger.Handler
	informer         dynamicinformer.DynamicSharedInformerFactory
	metadataInformer metadatainformer.SharedInformerFactory
	kindResolver     KindResolver
	resolvedGVK      schema.GroupVersionKind
	config           internalconfig.PipelineConfig
	emit             discovery.EmitFunc
	clusterID        string
	outputFiltration internalconfig.OutputFiltrationContainer
	snapshot         *Snapshot   // nil unless this is a one-shot run
	eventStats       *EventStats // nil when informer event metrics are not collected
	stopChan         chan struct{}
	urlRetries       serviceURLRetries
}

func newRegisterInformerStep(
	log logger.Handler,
	informer dynamicinformer.DynamicSharedInformerFactory,
	config internalconfig.PipelineConfig,
	emit discovery.EmitFunc,
	clusterID string,
	outputFiltration internalconfig.OutputFiltrationContainer,
) *RegisterInformer {
	return &RegisterInformer{
		log:              log,
		informer:         informer,
		config:           config,
		emit:             emit,
		clusterID:        clusterID,
		outputFiltration: outputFiltration,
	}
}

// TODO: Find a way to respond when an informer has stopped for some reason unknown
// Exec - step interface
func (ri *RegisterInformer) Exec(request *Request) *Result {
	if ri == nil {
		return &Result{
			Error: ErrNilInformerFactory(),
			Data:  nil,
		}
	}

	gvr, _ := schema.ParseResourceArg(ri.config.Name)
	if gvr == nil {
		return &Result{
			Error: internalconfig.ErrInitConfig(fmt.Errorf("error parsing resource arg, gvr not found")),
			Data:  nil,
		}
	}

	// add the instance of store to the Result
	data := make(map[string]cache.Store)
	if request != nil && request.Data != nil {
		existing, ok := request.Data.(map[string]cache.Store)
		if !ok {
			return &Result{
				Error: ErrInvalidRequestData(request.Data),
				Data:  nil,
			}
		}
		if existing != nil {
			data = existing
		}
	}

	if ri.config.Depth == internalconfig.DiscoveryDepthShallow {
		store, err := ri.registerMetadataInformer(*gvr)
		if err != nil {
			// Skip only this kind. The runner stops at the first step error, so
			// returning err would leave every other kind undiscovered too.
			// Falling back to a full informer is not an option either: it would
			// cache whole objects, Secret values included, against the
			// configured depth. A one-shot snapshot reports the kind as missing.
			ri.logError(err)
			ri.snapshot.track(ri.config.Name, nil, err)
			return &Result{Error: nil, Data: data}
		}
		data[ri.config.Name] = store
		return &Result{Error: nil, Data: data}
	}

	if ri.informer == nil {
		return &Result{
			Error: ErrNilInformerFactory(),
			Data:  nil,
		}
	}

	iclient := ri.informer.ForResource(*gvr)

	ri.registerHandlers(iclient.Informer())
	data[ri.config.Name] = iclient.Informer().GetStore()
	return &Result{
		Error: nil,
		Data:  data,
	}
}

func (ri *RegisterInformer) registerMetadataInformer(gvr schema.GroupVersionResource) (cache.Store, error) {
	if ri.metadataInformer == nil {
		return nil, ErrNilMetadataInformerFactory()
	}
	resolver := ri.kindResolver
	if resolver == nil {
		resolver = DefaultKindResolver()
	}
	gvk, ok := resolver(gvr)
	if !ok {
		return nil, ErrResolveResourceKind(ri.config.Name)
	}

	iclient := ri.metadataInformer.ForResource(gvr)
	informer := iclient.Informer()
	if err := informer.SetTransform(metadataTransformFunc(gvk)); err != nil {
		// Without the transform the cache would keep last-applied-configuration
		// and managedFields, which can hold whole Secret manifests, so the kind
		// is skipped like any other shallow registration failure.
		return nil, ErrSetMetadataTransform(ri.config.Name, err)
	}
	ri.resolvedGVK = gvk
	ri.registerHandlers(informer)
	return informer.GetStore(), nil
}

// metadataTransformFunc runs inside client-go's Reflector before objects enter
// DeltaFIFO and cache.Store. Stripping last-applied-configuration and
// ManagedFields here keeps Secret/ConfigMap manifest copies out of RAM, while
// stamping real APIVersion and Kind ensures informer-store snapshots also see
// the resource's true GVK. It is idempotent as required by cache.TransformFunc.
func metadataTransformFunc(gvk schema.GroupVersionKind) cache.TransformFunc {
	apiVersion := gvk.GroupVersion().String()
	return func(obj interface{}) (interface{}, error) {
		pom, ok := obj.(*metav1.PartialObjectMetadata)
		if !ok || pom == nil {
			return obj, nil
		}
		pom.APIVersion = apiVersion
		pom.Kind = gvk.Kind
		pom.ManagedFields = nil
		if len(pom.Annotations) > 0 {
			delete(pom.Annotations, model.LastAppliedConfigAnnotation)
			if len(pom.Annotations) == 0 {
				pom.Annotations = nil
			}
		}
		return pom, nil
	}
}

// Cancel - step interface
func (ri *RegisterInformer) Cancel() error {
	return nil
}

// StartInformers Step

// cacheSyncTimeout limits how long discovery waits for the informer caches. The
// cache of a resource that can't be listed (no permission, a version that isn't
// served, a missing conversion webhook) never syncs, and must not hold back the
// others. The value is controller-runtime's default for the same wait.
const cacheSyncTimeout = 2 * time.Minute

type StartInformers struct {
	stopChan         chan struct{}
	informer         dynamicinformer.DynamicSharedInformerFactory
	metadataInformer metadatainformer.SharedInformerFactory
	log              logger.Handler
	timeout          time.Duration
	snapshot         *Snapshot // nil unless this is a one-shot run
}

func newStartInformersStep(stopChan chan struct{}, log logger.Handler, informer dynamicinformer.DynamicSharedInformerFactory) *StartInformers {
	return &StartInformers{
		log:      log,
		informer: informer,
		stopChan: stopChan,
		timeout:  cacheSyncTimeout,
	}
}

// Exec starts the registered informers, then blocks until their caches have
// primed. The order is load-bearing: DynamicSharedInformerFactory.WaitForCacheSync
// only waits on informers that have already been started, so Start must run
// first. Calling WaitForCacheSync before Start makes it a no-op, so discovery
// proceeds against unprimed caches and reports an empty or partial cluster
// snapshot. WaitForCacheSync unblocks once every started informer has synced,
// early if stopChan is closed (shutdown or resync), or once the timeout is over.
//
// A one-shot run waits for the event handlers too, on the snapshot's deadline
// instead of this step's timeout.
func (si *StartInformers) Exec(request *Request) *Result {
	if si == nil || (si.informer == nil && si.metadataInformer == nil) {
		return &Result{
			Error: ErrNilInformerFactory(),
			Data:  nil,
		}
	}

	if si.informer != nil {
		si.informer.Start(si.stopChan)
	}
	if si.metadataInformer != nil {
		si.metadataInformer.Start(si.stopChan)
	}

	if si.snapshot != nil {
		si.snapshot.waitForHandlers()
	} else {
		si.waitForCaches()
	}

	var data any
	if request != nil {
		data = request.Data
	}

	return &Result{
		Error: nil,
		Data:  data,
	}
}

func (si *StartInformers) waitForCaches() {
	if si == nil || (si.informer == nil && si.metadataInformer == nil) {
		return
	}
	ctx, cancel := context.WithTimeout(wait.ContextForChannel(si.stopChan), si.timeout)
	defer cancel()

	var unsynced []string
	if si.informer != nil {
		unsynced = appendUnsyncedGVRs(unsynced, si.informer.WaitForCacheSync(ctx.Done()))
	}
	if si.metadataInformer != nil {
		unsynced = appendUnsyncedGVRs(unsynced, si.metadataInformer.WaitForCacheSync(ctx.Done()))
	}
	switch {
	case si.log == nil:
	case len(unsynced) == 0:
		si.log.Debug("informer caches synced")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// These informers keep trying, so their caches still fill up should the
		// resources become listable.
		si.log.Warnf("informer caches not primed after %s, continuing without them: %v", si.timeout, unsynced)
	default:
		// stopChan closed before the caches primed - the discovery was stopped or
		// resynced mid-sync, which is expected teardown rather than a hard failure,
		// so it does not fail the pipeline step.
		si.log.Debugf("informer caches not primed before discovery stopped: %v", unsynced)
	}
}

func appendUnsyncedGVRs(unsynced []string, synced map[schema.GroupVersionResource]bool) []string {
	for gvr, ok := range synced {
		if !ok {
			unsynced = append(unsynced, gvr.String())
		}
	}
	return unsynced
}

// Cancel - step interface
func (si *StartInformers) Cancel() error {
	return nil
}
