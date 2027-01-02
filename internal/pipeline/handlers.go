package pipeline

import (
	"fmt"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"golang.org/x/exp/slices"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

func asSupportedObject(obj interface{}) (metav1.Object, bool) {
	switch typed := obj.(type) {
	case *unstructured.Unstructured:
		return typed, typed != nil
	case *metav1.PartialObjectMetadata:
		return typed, typed != nil
	default:
		return nil, false
	}
}

func (ri *RegisterInformer) objectKind(obj metav1.Object) string {
	switch typed := obj.(type) {
	case *unstructured.Unstructured:
		return typed.GroupVersionKind().Kind
	case *metav1.PartialObjectMetadata:
		if ri.resolvedGVK.Kind != "" {
			return ri.resolvedGVK.Kind
		}
		return typed.Kind
	default:
		return ""
	}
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
		AddFunc: func(obj interface{}) {
			objCasted, ok := asSupportedObject(obj)
			if !ok {
				ri.eventStats.recordInvalidObject()
				ri.logErrorf("RegisterInformer::AddFunc: unexpected or nil object type %T in add event; skipping", obj)
				ri.snapshot.recordWriteFailure(ri.config.Name)
				return
			}
			ri.eventStats.recordAdded()
			err := ri.publishObject(objCasted, broker.Add, ri.config)
			if err != nil {
				ri.eventStats.recordPublishError()
				ri.logError(err)
			}
			ri.logDebugf("Received ADD event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), ri.objectKind(objCasted))
		},
		UpdateFunc: func(oldObj, obj interface{}) {
			objCasted, ok := asSupportedObject(obj)
			if !ok {
				ri.eventStats.recordInvalidObject()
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
			oldObjCasted, oldOK := asSupportedObject(oldObj)
			if !oldOK {
				ri.logDebugf("RegisterInformer::UpdateFunc: unexpected or nil old object type %T in update event; publishing new object", oldObj)
			}

			if !oldOK || oldObjCasted.GetResourceVersion() != newRV {
				// Counts both genuine resourceVersion changes and updates whose
				// prior object could not be cast (!oldOK) to compare versions.
				ri.eventStats.recordUpdated()
				err := ri.publishObject(objCasted, broker.Update, ri.config)

				if err != nil {
					ri.eventStats.recordPublishError()
					ri.logError(err)
				}
				ri.logDebugf("Received UPDATE event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), ri.objectKind(objCasted))
			} else {
				ri.eventStats.recordSuppressedUnchanged()
				ri.logDebug(fmt.Sprintf(
					"Skipping UPDATE event for: %s => [No changes detected]: resourceVersion %s",
					objCasted.GetName(),
					newRV,
				))
			}
		},
		DeleteFunc: func(obj interface{}) {
			// obj is expected to be *unstructured.Unstructured,
			// *metav1.PartialObjectMetadata, or cache.DeletedFinalStateUnknown.
			// The latter is a tombstone the informer delivers after a watch
			// gap/resync when it missed the final delete state, so its wrapped
			// object may be `stale`. Anything else is handled defensively below
			// rather than assumed away.

			// refer 'https://pkg.go.dev/k8s.io/client-go/tools/cache#ResourceEventHandler.OnDelete'

			// Unwrap the tombstone first (value or pointer form).
			obj = unwrapTombstone(obj)

			objCasted, ok := asSupportedObject(obj)
			if !ok {
				ri.eventStats.recordInvalidObject()
				ri.logErrorf("RegisterInformer::DeleteFunc: unexpected or nil object type %T in delete event; skipping", obj)
				return
			}

			ri.eventStats.recordDeleted()
			err := ri.publishObject(objCasted, broker.Delete, ri.config)
			if err != nil {
				ri.eventStats.recordPublishError()
				ri.logError(err)
			}
			ri.logDebugf("Received DELETE event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), ri.objectKind(objCasted))
		},
	}
}

func (ri *RegisterInformer) registerHandlers(s cache.SharedIndexInformer) {
	registration, err := s.AddEventHandler(ri.GetEventHandlers())
	ri.snapshot.track(ri.config.Name, registration, err)
}

func (ri *RegisterInformer) publishItem(obj *unstructured.Unstructured, evtype broker.EventType, config internalconfig.PipelineConfig) error {
	if obj == nil {
		ri.logDebug("RegisterInformer::publishItem: skipping nil resource for even type ", evtype)
		return nil
	}
	return ri.publishObject(obj, evtype, config)
}

func (ri *RegisterInformer) publishObject(obj metav1.Object, evtype broker.EventType, config internalconfig.PipelineConfig) error {
	if obj == nil {
		ri.logDebug("RegisterInformer::publishItem: skipping nil resource for even type ", evtype)
		return nil
	}

	// full is nil for a metadata-only object, which the service URL checks below
	// ignore. Services are always watched in full.
	full, _ := obj.(*unstructured.Unstructured)
	// Any newer event replaces the running check, also one that is not sent.
	if model.IsCoreService(full) {
		ri.urlRetries.stop(serviceKey(full))
	}

	// if the event is not supported skip
	if !slices.Contains(ri.config.Events, string(evtype)) {
		return nil
	}
	// Filter before converting: the skip check reads only the namespace off the
	// object, so a resource that will be dropped must not pay for full model
	// conversion.
	if ri.checkMustSkip(obj) {
		ri.logDebugf("RegisterInformer::publishItem: skipping resource: %s/%s of kind: %s", obj.GetName(), obj.GetNamespace(), ri.objectKind(obj))
		return nil
	}

	k8sResource, ok := ri.convertObject(obj, evtype)
	if !ok {
		return nil
	}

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
		ri.retryServiceURLs(full, sent)
	}
	return nil
}

func (ri *RegisterInformer) convertObject(obj metav1.Object, evtype broker.EventType) (model.KubernetesResource, bool) {
	switch typed := obj.(type) {
	case *unstructured.Unstructured:
		return model.ParseList(*typed, evtype, ri.clusterID), true
	case *metav1.PartialObjectMetadata:
		return model.ParsePartialObjectMetadata(typed, ri.resolvedGVK, evtype, ri.clusterID), true
	default:
		return model.KubernetesResource{}, false
	}
}

func (ri *RegisterInformer) checkMustSkip(obj metav1.Object) bool {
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
