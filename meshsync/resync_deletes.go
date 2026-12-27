package meshsync

import (
	"slices"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/pkg/model"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

// maxMissedDeleteRounds bounds how often publishMissedDelete follows a resource
// that keeps changing.
const maxMissedDeleteRounds = 5

// A resync replaces every informer. The new ones list what exists now and
// report it as ADDED, so a resource deleted after the old informers stopped
// would never be reported as DELETED, and Meshery would keep it for good. The
// functions here compare what the previous run knew with what the new run
// listed, and publish the deletes nobody saw.

// rememberDiscovered keeps the resources of the run that just ended for
// publishMissedDeletes. Resources of an earlier run that were not compared yet
// are kept too. It must be called after the old informers have stopped and
// before the next discovery run starts.
func (h *Handler) rememberDiscovered() {
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()

	if h.discovered == nil {
		h.discovered = make(map[string]map[string]*unstructured.Unstructured, len(h.stores))
	}
	for name, store := range h.stores {
		known := h.discovered[name]
		if known == nil {
			known = make(map[string]*unstructured.Unstructured)
			h.discovered[name] = known
		}
		for _, key := range store.ListKeys() {
			if obj := storedObject(store, key); obj != nil {
				known[key] = obj
			}
		}
	}
}

// publishMissedDeletes publishes a DELETED event for each remembered resource
// that is not in stores, the caches of the current run. A resource type whose
// cache has not synced is compared after a later resync, and one that is no
// longer watched is forgotten. A resource whose delete could not be published is
// compared again after a later resync. It returns early once stopCh closes.
func (h *Handler) publishMissedDeletes(
	emit discovery.EmitFunc,
	pipelineConfigs map[string]config.PipelineConfigs,
	stores map[string]cache.Store,
	synced func(name string) bool,
	stopCh <-chan struct{},
) {
	for name, known := range h.discovered {
		cfg, watched := findPipelineConfig(pipelineConfigs, name)
		store := stores[name]
		if !watched || store == nil {
			delete(h.discovered, name)
			continue
		}
		if !synced(name) {
			continue
		}
		for key, obj := range known {
			if stopChannelClosed(stopCh) {
				return
			}
			if h.publishMissedDelete(emit, cfg, store, key, obj, stopCh) {
				delete(known, key)
			}
		}
		if len(known) == 0 {
			delete(h.discovered, name)
		}
	}
}

// publishMissedDelete publishes the delete of obj if it is not in store. The
// informers are already running, so a resource created again under the same name
// can be published before that delete. The loop ends once the last event published here matches
// the cache; any change after that is published by the informer itself.
//
// It reports false when that did not happen, because an event could not be
// published, stopCh closed, or the resource kept changing.
func (h *Handler) publishMissedDelete(
	emit discovery.EmitFunc,
	cfg config.PipelineConfig,
	store cache.Store,
	key string,
	obj *unstructured.Unstructured,
	stopCh <-chan struct{},
) bool {
	if storedObject(store, key) != nil || !h.publishes(obj, broker.Delete, cfg) {
		return true
	}

	// A watch-list can leave out ADDED. MODIFIED restores a resource as well.
	restore := broker.Add
	if !h.publishes(obj, restore, cfg) {
		restore = broker.Update
	}

	h.logDebugf("Publishing the delete of %s %s, which was missed during a resync", cfg.Name, key)
	if !h.emitObject(emit, obj, broker.Delete, cfg) {
		return false
	}

	var published *unstructured.Unstructured
	for range maxMissedDeleteRounds {
		current := storedObject(store, key)
		if current == published {
			return true
		}
		if stopChannelClosed(stopCh) {
			return false
		}
		ok := false
		if current != nil {
			ok = h.emitObject(emit, current, restore, cfg)
		} else {
			ok = h.emitObject(emit, published, broker.Delete, cfg)
		}
		if !ok {
			return false
		}
		published = current
	}
	return storedObject(store, key) == published
}

func (h *Handler) publishes(obj *unstructured.Unstructured, evtype broker.EventType, cfg config.PipelineConfig) bool {
	return slices.Contains(cfg.Events, string(evtype)) && h.outputFiltration.NamespaceSet.Allows(obj.GetNamespace())
}

// emitObject publishes obj unless the filters leave it out. It reports false
// when publishing failed.
func (h *Handler) emitObject(
	emit discovery.EmitFunc,
	obj *unstructured.Unstructured,
	evtype broker.EventType,
	cfg config.PipelineConfig,
) bool {
	if emit == nil || !h.publishes(obj, evtype, cfg) {
		return true
	}
	resource := model.ParseList(*obj, evtype, h.clusterID)
	if err := emit(model.NewKubernetesDiscoveredResource(resource, h.clusterID), evtype, cfg); err != nil {
		h.logError(err)
		return false
	}
	return true
}

func storedObject(store cache.Store, key string) *unstructured.Unstructured {
	item, exists, err := store.GetByKey(key)
	if err != nil || !exists {
		return nil
	}
	obj, _ := item.(*unstructured.Unstructured)
	return obj
}

func findPipelineConfig(pipelineConfigs map[string]config.PipelineConfigs, name string) (config.PipelineConfig, bool) {
	for _, stage := range []string{config.GlobalResourceKey, config.LocalResourceKey} {
		for _, cfg := range pipelineConfigs[stage] {
			if cfg.Name == name {
				return cfg, true
			}
		}
	}
	return config.PipelineConfig{}, false
}

// cacheSynced reports whether the informer that inf runs for the named resource
// has listed everything.
func cacheSynced(inf dynamicinformer.DynamicSharedInformerFactory) func(name string) bool {
	return func(name string) bool {
		gvr, _ := schema.ParseResourceArg(name)
		return gvr != nil && inf.ForResource(*gvr).Informer().HasSynced()
	}
}
