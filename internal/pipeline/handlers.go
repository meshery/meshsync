package pipeline

import (
	"fmt"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"golang.org/x/exp/slices"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

func asUnstructured(obj interface{}) (*unstructured.Unstructured, bool) {
	u, ok := obj.(*unstructured.Unstructured)
	return u, ok && u != nil
}

func unwrapTombstone(obj interface{}) interface{} {
	switch stale := obj.(type) {
	case cache.DeletedFinalStateUnknown:
		return stale.Obj
	case *cache.DeletedFinalStateUnknown:
		if stale == nil {
			return nil
		}
		return stale.Obj
	default:
		return obj
	}
}

func (ri *RegisterInformer) GetEventHandlers() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    ri.handleAdd,
		UpdateFunc: ri.handleUpdate,
		DeleteFunc: ri.handleDelete,
	}
}

func (ri *RegisterInformer) handleAdd(obj interface{}) {
	objCasted, ok := asUnstructured(obj)
	if !ok {
		ri.logErrorf("RegisterInformer::AddFunc: unexpected or nil object type %T in add event; skipping", obj)
		ri.snapshot.recordWriteFailure(ri.config.Name)
		return
	}
	err := ri.publishItem(objCasted, broker.Add, ri.config)
	if err != nil {
		ri.logError(err)
	}
	ri.logDebugf("Received ADD event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), objCasted.GroupVersionKind().Kind)
}

func (ri *RegisterInformer) handleUpdate(oldObj, obj interface{}) {
	objCasted, ok := asUnstructured(obj)
	if !ok {
		ri.logErrorf("RegisterInformer::UpdateFunc: unexpected or nil new object type %T in update event; skipping", obj)
		return
	}

	// resourceVersion is an opaque string per the Kubernetes API contract
	// and must not be parsed or ordered numerically. A pure resync delivers
	// an UPDATE with an unchanged resourceVersion, so equal versions mean no
	// change and the event is suppressed; any difference is a real update.
	// If oldObj is missing or unexpected, treat the prior version as unknown
	// so a valid new object is still published.
	newRV := objCasted.GetResourceVersion()
	oldObjCasted, oldOK := asUnstructured(oldObj)
	if !oldOK {
		ri.logDebugf("RegisterInformer::UpdateFunc: unexpected or nil old object type %T in update event; publishing new object", oldObj)
	}

	if !oldOK || oldObjCasted.GetResourceVersion() != newRV {
		err := ri.publishItem(objCasted, broker.Update, ri.config)
		if err != nil {
			ri.logError(err)
		}
		ri.logDebugf("Received UPDATE event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), objCasted.GroupVersionKind().Kind)
	} else {
		ri.logDebug(fmt.Sprintf(
			"Skipping UPDATE event for: %s => [No changes detected]: resourceVersion %s",
			objCasted.GetName(),
			newRV,
		))
	}
}

func (ri *RegisterInformer) handleDelete(obj interface{}) {
	// obj is expected to be one of two types: *unstructured.Unstructured or
	// cache.DeletedFinalStateUnknown. The latter is a tombstone the informer
	// delivers after a watch gap/resync when it missed the final delete state,
	// so its wrapped object may be `stale`. Anything else is handled
	// defensively below rather than assumed away.
	//
	// refer 'https://pkg.go.dev/k8s.io/client-go/tools/cache#ResourceEventHandler.OnDelete'
	//
	// Unwrap the tombstone first (value or pointer form). Asserting *unstructured.Unstructured directly
	// on a cache.DeletedFinalStateUnknown would panic and crash this goroutine.
	obj = unwrapTombstone(obj)

	objCasted, ok := asUnstructured(obj)
	if !ok {
		ri.logErrorf("RegisterInformer::DeleteFunc: unexpected or nil object type %T in delete event; skipping", obj)
		return
	}

	err := ri.publishItem(objCasted, broker.Delete, ri.config)
	if err != nil {
		ri.logError(err)
	}
	ri.logDebugf("Received DELETE event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), objCasted.GroupVersionKind().Kind)
}

func (ri *RegisterInformer) registerHandlers(s cache.SharedIndexInformer) {
	registration, err := s.AddEventHandler(ri.GetEventHandlers())
	ri.snapshot.track(ri.config.Name, registration, err)
}

func (ri *RegisterInformer) publishItem(obj *unstructured.Unstructured, evtype broker.EventType, config internalconfig.PipelineConfig) error {
	if obj == nil {
		// skip nik resource
		ri.logDebug("RegisterInformer::publishItem: skipping nil resource for even type ", evtype)
		return nil
	}

	// Any newer event replaces the running check, also one that is not sent.
	if model.IsCoreService(obj) {
		ri.urlRetries.stop(serviceKey(obj))
	}

	// if the event is not supported skip
	if !slices.Contains(ri.config.Events, string(evtype)) {
		return nil
	}
	// Filter before converting: the skip check reads only the namespace off the
	// unstructured object, so a resource that will be dropped must not pay for
	// the full model.ParseList conversion.
	if ri.checkMustSkip(obj) {
		ri.logDebugf("RegisterInformer::publishItem: skipping resource: %s/%s of kind: %s", obj.GetName(), obj.GetNamespace(), obj.GetKind())
		return nil
	}

	k8sResource := model.ParseList(*obj, evtype, ri.clusterID)

	err := ri.snapshot.write(config.Name, func() error {
		return ri.emit(model.NewKubernetesDiscoveredResource(k8sResource, ri.clusterID), evtype, config)
	})
	// The queue already counts and logs the events it drops.
	dropped := output.IsQueueFull(err)
	if err != nil && !dropped {
		ri.logError(ErrWriteOutput(config.Name, err))
		return err
	}

	if evtype != broker.Delete {
		var sent []string
		if !dropped {
			sent = model.ServiceURLs(k8sResource)
		}
		ri.retryServiceURLs(obj, sent)
	}
	return nil
}

func (ri *RegisterInformer) checkMustSkip(obj *unstructured.Unstructured) bool {
	return obj == nil || !ri.outputFiltration.NamespaceSet.Allows(obj.GetNamespace())
}

func (ri *RegisterInformer) logError(err error) {
	if ri.log != nil {
		ri.log.Error(err)
	}
}

func (ri *RegisterInformer) logErrorf(format string, args ...any) {
	if ri.log != nil {
		ri.log.Errorf(format, args...)
	}
}

func (ri *RegisterInformer) logDebug(args ...any) {
	if ri.log != nil {
		ri.log.Debug(args...)
	}
}

func (ri *RegisterInformer) logDebugf(format string, args ...any) {
	if ri.log != nil {
		ri.log.Debugf(format, args...)
	}
}
