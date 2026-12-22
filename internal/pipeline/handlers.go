package pipeline

import (
	"fmt"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"golang.org/x/exp/slices"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

func (ri *RegisterInformer) GetEventHandlers() cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			objCasted := obj.(*unstructured.Unstructured)
			err := ri.publishItem(objCasted, broker.Add, ri.config)
			if err != nil {
				ri.log.Error(err)
			}
			ri.log.Debugf("Received ADD event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), objCasted.GroupVersionKind().Kind)
		},
		UpdateFunc: func(oldObj, obj interface{}) {
			oldObjCasted := oldObj.(*unstructured.Unstructured)
			objCasted := obj.(*unstructured.Unstructured)

			// resourceVersion is an opaque string per the Kubernetes API contract
			// and must not be parsed or ordered numerically. A pure resync delivers
			// an UPDATE with an unchanged resourceVersion, so equal versions mean no
			// change and the event is suppressed; any difference is a real update.
			oldRV := oldObjCasted.GetResourceVersion()
			newRV := objCasted.GetResourceVersion()

			if oldRV != newRV {
				err := ri.publishItem(objCasted, broker.Update, ri.config)

				if err != nil {
					ri.log.Error(err)
				}
				ri.log.Debugf("Received UPDATE event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), objCasted.GroupVersionKind().Kind)
			} else {
				ri.log.Debug(fmt.Sprintf(
					"Skipping UPDATE event for: %s => [No changes detected]: resourceVersion %s",
					objCasted.GetName(),
					newRV,
				))
			}
		},
		DeleteFunc: func(obj interface{}) {
			// obj is expected to be one of two types: *unstructured.Unstructured or
			// cache.DeletedFinalStateUnknown. The latter is a tombstone the informer
			// delivers after a watch gap/resync when it missed the final delete state,
			// so its wrapped object may be `stale`. Anything else is handled
			// defensively below rather than assumed away.

			// refer 'https://pkg.go.dev/k8s.io/client-go/tools/cache#ResourceEventHandler.OnDelete'

			// Unwrap the tombstone first. Asserting *unstructured.Unstructured directly
			// on a cache.DeletedFinalStateUnknown would panic and crash this goroutine.
			if staleObj, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = staleObj.Obj
			}

			objCasted, ok := obj.(*unstructured.Unstructured)
			if !ok {
				ri.log.Errorf("RegisterInformer::DeleteFunc: unexpected object type %T in delete event; skipping", obj)
				return
			}

			err := ri.publishItem(objCasted, broker.Delete, ri.config)
			if err != nil {
				ri.log.Error(err)
			}
			ri.log.Debugf("Received DELETE event for: %s/%s of kind: %s", objCasted.GetName(), objCasted.GetNamespace(), objCasted.GroupVersionKind().Kind)
		},
	}
}

func (ri *RegisterInformer) registerHandlers(s cache.SharedIndexInformer) {
	s.AddEventHandler(ri.GetEventHandlers()) // nolint
}

func (ri *RegisterInformer) publishItem(obj *unstructured.Unstructured, evtype broker.EventType, config internalconfig.PipelineConfig) error {
	return PublishItem(
		ri.log,
		ri.outputWriter,
		ri.clusterID,
		ri.outputFiltration,
		config,
		obj,
		evtype,
	)
}

// PublishItem converts and writes an object when its event and namespace are enabled.
func PublishItem(
	log logger.Handler,
	outputWriter output.Writer,
	clusterID string,
	outputFiltration internalconfig.OutputFiltrationContainer,
	config internalconfig.PipelineConfig,
	obj *unstructured.Unstructured,
	evtype broker.EventType,
) error {
	if obj == nil {
		// skip nik resource
		log.Debug("RegisterInformer::publishItem: skipping nil resource for even type ", evtype)
		return nil
	}

	// if the event is not supported skip
	if !slices.Contains(config.Events, string(evtype)) {
		return nil
	}
	k8sResource := model.ParseList(*obj, evtype, clusterID)

	if len(outputFiltration.NamespaceSet) > 0 &&
		!outputFiltration.NamespaceSet.Contains(obj.GetNamespace()) {
		// skip this resource
		log.Debugf("RegisterInformer::publishItem: skipping resource: %s/%s of kind: %s", obj.GetName(), obj.GetNamespace(), k8sResource.Kind)
		return nil
	}

	if err := outputWriter.Write(
		k8sResource,
		evtype,
		config,
	); err != nil {
		log.Error(ErrWriteOutput(config.Name, err))
		return err
	}

	return nil
}
