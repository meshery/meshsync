package meshsync

import (
	"context"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/pipeline"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
)

type reconcileTargetConfig struct {
	Name   string
	Config internalconfig.PipelineConfig
}

type reconcileTarget struct {
	GVR     schema.GroupVersionResource
	Store   cache.Store
	Configs []reconcileTargetConfig
}

type reconcileCandidate struct {
	Key      string
	Event    broker.EventType
	Snapshot *unstructured.Unstructured
	Object   *unstructured.Unstructured
}

type reconcileDiff struct {
	Candidates []reconcileCandidate
	listedKeys map[string]struct{}
}

func buildReconcileTargets(
	pipelineConfigs map[string]internalconfig.PipelineConfigs,
	stores map[string]cache.Store,
) ([]reconcileTarget, error) {
	var targets []reconcileTarget
	targetByGVR := make(map[schema.GroupVersionResource]int)
	for _, scope := range []string{internalconfig.GlobalResourceKey, internalconfig.LocalResourceKey} {
		for _, pipelineConfig := range pipelineConfigs[scope] {
			store, exists := stores[pipelineConfig.Name]
			if !exists {
				// Pipeline construction omits configs excluded by output resource
				// filtering, so only configs with a registered Store are targets.
				continue
			}
			if store == nil {
				return nil, ErrNewPipeline(ErrListObjects(
					"pipeline configuration has a nil informer Store: " + pipelineConfig.Name,
				))
			}

			gvr, _ := schema.ParseResourceArg(pipelineConfig.Name)
			if gvr == nil {
				return nil, ErrNewPipeline(ErrListObjects(
					"pipeline configuration has an invalid resource name: " + pipelineConfig.Name,
				))
			}

			targetIndex, exists := targetByGVR[*gvr]
			if !exists {
				targetIndex = len(targets)
				targetByGVR[*gvr] = targetIndex
				targets = append(targets, reconcileTarget{
					GVR:   *gvr,
					Store: store,
				})
			}
			targets[targetIndex].Configs = append(targets[targetIndex].Configs, reconcileTargetConfig{
				Name:   pipelineConfig.Name,
				Config: clonePipelineConfig(pipelineConfig),
			})
		}
	}

	return targets, nil
}

func clonePipelineConfig(config internalconfig.PipelineConfig) internalconfig.PipelineConfig {
	config.Events = append([]string(nil), config.Events...)
	return config
}

func cloneReconcileTargets(targets []reconcileTarget) []reconcileTarget {
	cloned := make([]reconcileTarget, len(targets))
	for i, target := range targets {
		cloned[i] = target
		cloned[i].Configs = make([]reconcileTargetConfig, len(target.Configs))
		for j, pipelineConfig := range target.Configs {
			cloned[i].Configs[j] = pipelineConfig
			cloned[i].Configs[j].Config = clonePipelineConfig(pipelineConfig.Config)
		}
	}
	return cloned
}

func (h *Handler) reconciliationTargetsSnapshot() []reconcileTarget {
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()
	return cloneReconcileTargets(h.reconcileTargets)
}

func snapshotReconcileStore(ctx context.Context, store cache.Store) (cache.Store, error) {
	if store == nil {
		return nil, ErrListObjects("informer Store is nil")
	}

	snapshot := cache.NewStore(cache.MetaNamespaceKeyFunc)
	seenKeys := make(map[string]struct{})
	for _, item := range store.List() {
		if err := ctx.Err(); err != nil {
			return nil, ErrListObjects(err.Error())
		}
		object, ok := item.(*unstructured.Unstructured)
		if !ok || object == nil {
			return nil, ErrListObjects("informer Store contains a nil or invalid object")
		}
		key, err := reconcileObjectKey(object, "informer Store")
		if err != nil {
			return nil, err
		}
		if _, exists := seenKeys[key]; exists {
			return nil, ErrListObjects("informer Store contains duplicate object keys")
		}
		seenKeys[key] = struct{}{}
		if err := snapshot.Add(object.DeepCopy()); err != nil {
			return nil, ErrListObjects(err.Error())
		}
	}

	return snapshot, nil
}

func (h *Handler) runReconciliationCycle(ctx context.Context) {
	if ctx == nil {
		h.Log.Error(ErrListObjects("reconciliation context is nil"))
		return
	}

	targets := h.reconciliationTargetsSnapshot()
	if len(targets) == 0 {
		return
	}

	var client dynamic.Interface
	if h.kubeClient != nil {
		client = h.kubeClient.DynamicKubeClient
	}

	for _, target := range targets {
		if ctx.Err() != nil {
			return
		}
		if client == nil {
			h.logReconciliationFailure(target.GVR, ErrNilClient())
			continue
		}

		snapshot, err := snapshotReconcileStore(ctx, target.Store)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.logReconciliationFailure(target.GVR, err)
			continue
		}

		listed, err := listAllObjects(ctx, client, target.GVR)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.logReconciliationFailure(target.GVR, err)
			continue
		}

		diff, err := diffStoreAndList(snapshot, listed)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.logReconciliationFailure(target.GVR, err)
			continue
		}

	candidateLoop:
		for _, candidate := range diff.Candidates {
			if ctx.Err() != nil {
				return
			}
			for _, targetConfig := range target.Configs {
				if ctx.Err() != nil {
					return
				}

				valid, err := candidateStillValid(target.Store, diff, candidate)
				if err != nil {
					h.logReconciliationCandidateFailure(
						target.GVR,
						candidate,
						targetConfig.Name,
						err,
					)
					continue candidateLoop
				}
				if !valid {
					continue candidateLoop
				}
				if ctx.Err() != nil {
					return
				}

				if err := pipeline.PublishItem(
					h.Log,
					h.outputWriter,
					h.clusterID,
					h.outputFiltration,
					targetConfig.Config,
					candidate.Object,
					candidate.Event,
				); err != nil {
					h.logReconciliationCandidateFailure(
						target.GVR,
						candidate,
						targetConfig.Name,
						err,
					)
				}
			}
		}
	}
}

func (h *Handler) logReconciliationFailure(
	gvr schema.GroupVersionResource,
	err error,
) {
	h.Log.Errorf(
		"periodic reconciliation failed for GVR %s: %v",
		gvr.String(),
		err,
	)
}

func (h *Handler) logReconciliationCandidateFailure(
	gvr schema.GroupVersionResource,
	candidate reconcileCandidate,
	configName string,
	err error,
) {
	h.Log.Errorf(
		"periodic reconciliation failed for GVR %s event %s key %s config %s: %v",
		gvr.String(),
		candidate.Event,
		candidate.Key,
		configName,
		err,
	)
}

func diffStoreAndList(
	store cache.Store,
	listed []*unstructured.Unstructured,
) (reconcileDiff, error) {
	if store == nil {
		return reconcileDiff{}, ErrListObjects("informer Store is nil")
	}

	storeObjects := make(map[string]*unstructured.Unstructured)
	storeKeys := make([]string, 0)
	for _, item := range store.List() {
		object, ok := item.(*unstructured.Unstructured)
		if !ok || object == nil {
			return reconcileDiff{}, ErrListObjects("informer Store contains a nil or invalid object")
		}

		key, err := reconcileObjectKey(object, "informer Store")
		if err != nil {
			return reconcileDiff{}, err
		}
		if object.GetResourceVersion() == "" {
			return reconcileDiff{}, ErrListObjects("informer Store object has no resourceVersion")
		}
		if _, exists := storeObjects[key]; exists {
			return reconcileDiff{}, ErrListObjects("informer Store contains duplicate object keys")
		}

		storeObjects[key] = object.DeepCopy()
		storeKeys = append(storeKeys, key)
	}

	listedObjects := make(map[string]*unstructured.Unstructured, len(listed))
	listedKeysInOrder := make([]string, 0, len(listed))
	listedKeys := make(map[string]struct{}, len(listed))
	for _, object := range listed {
		if object == nil {
			return reconcileDiff{}, ErrListObjects("Kubernetes LIST contains a nil object")
		}

		key, err := reconcileObjectKey(object, "Kubernetes LIST")
		if err != nil {
			return reconcileDiff{}, err
		}
		if object.GetResourceVersion() == "" {
			return reconcileDiff{}, ErrListObjects("Kubernetes LIST object has no resourceVersion")
		}
		if _, exists := listedObjects[key]; exists {
			return reconcileDiff{}, ErrListObjects("Kubernetes LIST contains duplicate object keys")
		}

		listedObjects[key] = object
		listedKeys[key] = struct{}{}
		listedKeysInOrder = append(listedKeysInOrder, key)
	}

	diff := reconcileDiff{listedKeys: listedKeys}
	for _, key := range listedKeysInOrder {
		listedObject := listedObjects[key]
		snapshot, exists := storeObjects[key]
		if !exists {
			diff.Candidates = append(diff.Candidates, reconcileCandidate{
				Key:    key,
				Event:  broker.Add,
				Object: listedObject,
			})
			continue
		}
		if snapshot.GetUID() != listedObject.GetUID() ||
			snapshot.GetResourceVersion() != listedObject.GetResourceVersion() {
			diff.Candidates = append(diff.Candidates, reconcileCandidate{
				Key:      key,
				Event:    broker.Update,
				Snapshot: snapshot,
				Object:   listedObject,
			})
		}
	}

	for _, key := range storeKeys {
		if _, exists := listedObjects[key]; exists {
			continue
		}
		snapshot := storeObjects[key]
		diff.Candidates = append(diff.Candidates, reconcileCandidate{
			Key:      key,
			Event:    broker.Delete,
			Snapshot: snapshot,
			Object:   snapshot.DeepCopy(),
		})
	}

	return diff, nil
}

func candidateStillValid(
	store cache.Store,
	diff reconcileDiff,
	candidate reconcileCandidate,
) (bool, error) {
	if store == nil {
		return false, ErrListObjects("informer Store is nil")
	}
	if candidate.Key == "" {
		return false, ErrListObjects("reconciliation candidate has an empty object key")
	}

	_, presentInList := diff.listedKeys[candidate.Key]
	switch candidate.Event {
	case broker.Add:
		if !presentInList || candidate.Object == nil {
			return false, ErrListObjects("invalid Add reconciliation candidate")
		}
		if err := validateCandidateObject(candidate.Key, candidate.Object, "Add candidate"); err != nil {
			return false, err
		}
		_, exists, err := store.GetByKey(candidate.Key)
		if err != nil {
			return false, ErrListObjects(err.Error())
		}
		return !exists, nil

	case broker.Update, broker.Delete:
		if candidate.Snapshot == nil || candidate.Object == nil {
			return false, ErrListObjects("reconciliation candidate is missing its snapshot or payload")
		}
		if err := validateCandidateObject(candidate.Key, candidate.Snapshot, "candidate snapshot"); err != nil {
			return false, err
		}
		if err := validateCandidateObject(candidate.Key, candidate.Object, "candidate payload"); err != nil {
			return false, err
		}
		if candidate.Event == broker.Update && !presentInList {
			return false, ErrListObjects("Update candidate key is absent from the completed LIST")
		}
		if candidate.Event == broker.Delete && presentInList {
			return false, nil
		}

		item, exists, err := store.GetByKey(candidate.Key)
		if err != nil {
			return false, ErrListObjects(err.Error())
		}
		if !exists {
			return false, nil
		}
		current, ok := item.(*unstructured.Unstructured)
		if !ok || current == nil {
			return false, ErrListObjects("informer Store contains a nil or invalid object")
		}
		if err := validateCandidateObject(candidate.Key, current, "current Store object"); err != nil {
			return false, err
		}

		return current.GetUID() == candidate.Snapshot.GetUID() &&
			current.GetResourceVersion() == candidate.Snapshot.GetResourceVersion(), nil

	default:
		return false, ErrListObjects("reconciliation candidate has an unsupported event type")
	}
}

func validateCandidateObject(
	expectedKey string,
	object *unstructured.Unstructured,
	source string,
) error {
	key, err := reconcileObjectKey(object, source)
	if err != nil {
		return err
	}
	if key != expectedKey {
		return ErrListObjects(source + " key does not match the candidate key")
	}
	if object.GetResourceVersion() == "" {
		return ErrListObjects(source + " has no resourceVersion")
	}
	return nil
}

func reconcileObjectKey(object *unstructured.Unstructured, source string) (string, error) {
	if object == nil {
		return "", ErrListObjects(source + " contains a nil object")
	}
	if object.GetName() == "" {
		return "", ErrListObjects(source + " object has no name")
	}
	key, err := cache.MetaNamespaceKeyFunc(object)
	if err != nil {
		return "", ErrListObjects(err.Error())
	}
	if key == "" {
		return "", ErrListObjects(source + " object has an empty key")
	}
	return key, nil
}
