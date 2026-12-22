package meshsync

import (
	"reflect"
	"sync"
	"testing"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
)

func newReconcileTestObject(name, namespace, uid, resourceVersion string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetName(name)
	object.SetNamespace(namespace)
	object.SetUID(types.UID(uid))
	object.SetResourceVersion(resourceVersion)
	return object
}

func newReconcileTestStore(t *testing.T, objects ...*unstructured.Unstructured) cache.Store {
	t.Helper()
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for _, object := range objects {
		if err := store.Add(object); err != nil {
			t.Fatalf("adding object to informer Store: %v", err)
		}
	}
	return store
}

func TestBuildReconcileTargetsPreservesOrderedConfigurations(t *testing.T) {
	widgetsStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	podsStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	widgetsName := "widgets.v1.example.io"
	podsName := "pods.v1."
	excludedName := "excluded.v1.example.io"

	globalWidgetConfigOne := internalconfig.PipelineConfig{
		Name:      widgetsName,
		PublishTo: "global-widget-one",
		Events:    []string{string(broker.Add)},
	}
	globalWidgetConfigTwo := internalconfig.PipelineConfig{
		Name:      widgetsName,
		PublishTo: "global-widget-two",
		Events:    []string{string(broker.Update)},
	}
	localWidgetConfig := internalconfig.PipelineConfig{
		Name:      widgetsName,
		PublishTo: "local-widget",
		Events:    []string{string(broker.Delete)},
	}
	podsConfig := internalconfig.PipelineConfig{
		Name:      podsName,
		PublishTo: "pods",
		Events:    []string{string(broker.Add), string(broker.Update)},
	}
	pipelineConfigs := map[string]internalconfig.PipelineConfigs{
		internalconfig.GlobalResourceKey: {
			globalWidgetConfigOne,
			podsConfig,
			globalWidgetConfigTwo,
			{Name: excludedName, PublishTo: "excluded"},
		},
		internalconfig.LocalResourceKey: {
			localWidgetConfig,
		},
	}
	stores := map[string]cache.Store{
		widgetsName: widgetsStore,
		podsName:    podsStore,
	}

	targets, err := buildReconcileTargets(pipelineConfigs, stores)
	if err != nil {
		t.Fatalf("buildReconcileTargets returned error: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("target count = %d, want 2: %#v", len(targets), targets)
	}

	wantWidgetGVR := schema.GroupVersionResource{
		Group: "example.io", Version: "v1", Resource: "widgets",
	}
	if targets[0].GVR != wantWidgetGVR {
		t.Errorf("first target GVR = %#v, want %#v", targets[0].GVR, wantWidgetGVR)
	}
	if targets[0].Store != widgetsStore {
		t.Error("widgets target has the wrong informer Store")
	}
	if len(targets[0].Configs) != 3 {
		t.Fatalf("widgets config count = %d, want 3", len(targets[0].Configs))
	}
	wantWidgetConfigs := []internalconfig.PipelineConfig{
		globalWidgetConfigOne,
		globalWidgetConfigTwo,
		localWidgetConfig,
	}
	for i, want := range wantWidgetConfigs {
		if got := targets[0].Configs[i]; got.Name != want.Name || !reflect.DeepEqual(got.Config, want) {
			t.Errorf("widgets config[%d] = %#v, want name %q config %#v", i, got, want.Name, want)
		}
	}

	wantPodsGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	if targets[1].GVR != wantPodsGVR {
		t.Errorf("second target GVR = %#v, want %#v", targets[1].GVR, wantPodsGVR)
	}
	if targets[1].Store != podsStore {
		t.Error("pods target has the wrong informer Store")
	}
	if len(targets[1].Configs) != 1 || !reflect.DeepEqual(targets[1].Configs[0].Config, podsConfig) {
		t.Errorf("pods target configs = %#v, want [%#v]", targets[1].Configs, podsConfig)
	}
	for _, target := range targets {
		for _, targetConfig := range target.Configs {
			if targetConfig.Name == excludedName {
				t.Fatal("resource without a registered Store became a reconciliation target")
			}
		}
	}

	repeatedTargets, err := buildReconcileTargets(pipelineConfigs, stores)
	if err != nil {
		t.Fatalf("second buildReconcileTargets returned error: %v", err)
	}
	if len(repeatedTargets) != len(targets) {
		t.Fatalf("second target count = %d, want %d", len(repeatedTargets), len(targets))
	}
	for i := range targets {
		if repeatedTargets[i].GVR != targets[i].GVR {
			t.Errorf("target order changed at index %d: got %#v, want %#v",
				i, repeatedTargets[i].GVR, targets[i].GVR)
		}
	}
}

func TestReconciliationTargetsSnapshotCopiesConfiguration(t *testing.T) {
	h := &Handler{
		reconcileTargets: []reconcileTarget{{
			GVR:   schema.GroupVersionResource{Version: "v1", Resource: "pods"},
			Store: cache.NewStore(cache.MetaNamespaceKeyFunc),
			Configs: []reconcileTargetConfig{{
				Name: "pods.v1.",
				Config: internalconfig.PipelineConfig{
					Name:   "pods.v1.",
					Events: []string{string(broker.Add)},
				},
			}},
		}},
	}

	snapshot := h.reconciliationTargetsSnapshot()
	snapshot[0].Configs[0].Config.Events[0] = string(broker.Delete)
	if got := h.reconcileTargets[0].Configs[0].Config.Events[0]; got != string(broker.Add) {
		t.Fatalf("mutating target snapshot changed stored config event to %q", got)
	}
}

func TestStoreAndTargetSnapshotsCanBeReadDuringDiscoverySwap(t *testing.T) {
	h := &Handler{}
	stores := map[string]cache.Store{
		"pods.v1.": cache.NewStore(cache.MetaNamespaceKeyFunc),
	}
	targets := []reconcileTarget{{
		GVR:   schema.GroupVersionResource{Version: "v1", Resource: "pods"},
		Store: stores["pods.v1."],
		Configs: []reconcileTargetConfig{{
			Name: "pods.v1.",
			Config: internalconfig.PipelineConfig{
				Name:   "pods.v1.",
				Events: []string{string(broker.Add)},
			},
		}},
	}}

	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		for i := 0; i < 1000; i++ {
			h.storesMu.Lock()
			h.stores = stores
			h.reconcileTargets = targets
			h.storesMu.Unlock()
		}
	}()

	for i := 0; i < 3; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for j := 0; j < 1000; j++ {
				h.listStoreObjects()
				h.reconciliationTargetsSnapshot()
			}
		}()
	}
	wait.Wait()
}

func TestStoppedDiscoveryGenerationCannotInstallState(t *testing.T) {
	stoppedPipeline := make(chan struct{})
	close(stoppedPipeline)
	oldStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	newStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	oldTargets := []reconcileTarget{{
		GVR: schema.GroupVersionResource{Version: "v1", Resource: "old"},
	}}
	newTargets := []reconcileTarget{{
		GVR: schema.GroupVersionResource{Version: "v1", Resource: "new"},
	}}
	h := &Handler{
		currentPipelineCh: stoppedPipeline,
		stores:            map[string]cache.Store{"old": oldStore},
		reconcileTargets:  oldTargets,
	}

	if h.installDiscoveryState(
		stoppedPipeline,
		map[string]cache.Store{"new": newStore},
		newTargets,
	) {
		t.Fatal("stopped discovery generation installed its state")
	}
	if h.stores["old"] != oldStore || h.stores["new"] != nil {
		t.Fatalf("stopped generation changed Stores: %#v", h.stores)
	}
	if len(h.reconcileTargets) != 1 || h.reconcileTargets[0].GVR != oldTargets[0].GVR {
		t.Fatalf("stopped generation changed reconciliation targets: %#v", h.reconcileTargets)
	}
}

type reconcileListOverrideStore struct {
	cache.Store
	objects []interface{}
}

func (store *reconcileListOverrideStore) List() []interface{} {
	return store.objects
}

func findReconcileCandidate(t *testing.T, diff reconcileDiff, key string) reconcileCandidate {
	t.Helper()
	for _, candidate := range diff.Candidates {
		if candidate.Key == key {
			return candidate
		}
	}
	t.Fatalf("no reconciliation candidate for key %q", key)
	return reconcileCandidate{}
}

func TestDiffStoreAndListCandidates(t *testing.T) {
	storedSharedNamespaceOne := newReconcileTestObject("shared", "namespace-one", "uid-one", "opaque-z")
	storedSharedNamespaceTwo := newReconcileTestObject("shared", "namespace-two", "uid-two", "rv-unchanged")
	storedClusterObject := newReconcileTestObject("cluster-old", "", "uid-delete", "rv-delete")
	storedReplacement := newReconcileTestObject("replacement", "namespace-one", "uid-before", "same-rv")
	store := newReconcileTestStore(
		t,
		storedSharedNamespaceOne,
		storedSharedNamespaceTwo,
		storedClusterObject,
		storedReplacement,
	)
	storeBefore := []*unstructured.Unstructured{
		storedSharedNamespaceOne.DeepCopy(),
		storedSharedNamespaceTwo.DeepCopy(),
		storedClusterObject.DeepCopy(),
		storedReplacement.DeepCopy(),
	}

	freshSharedNamespaceOne := newReconcileTestObject("shared", "namespace-one", "uid-one", "opaque-a")
	freshSharedNamespaceTwo := newReconcileTestObject("shared", "namespace-two", "uid-two", "rv-unchanged")
	freshReplacement := newReconcileTestObject("replacement", "namespace-one", "uid-after", "same-rv")
	freshNamespacedAdd := newReconcileTestObject("new-namespaced", "namespace-one", "uid-add", "rv-add")
	freshClusterAdd := newReconcileTestObject("cluster-new", "", "uid-cluster-add", "rv-cluster-add")
	listed := []*unstructured.Unstructured{
		freshSharedNamespaceOne,
		freshSharedNamespaceTwo,
		freshReplacement,
		freshNamespacedAdd,
		freshClusterAdd,
	}

	diff, err := diffStoreAndList(store, listed)
	if err != nil {
		t.Fatalf("diffStoreAndList returned error: %v", err)
	}
	if len(diff.Candidates) != 5 {
		t.Fatalf("candidate count = %d, want 5: %#v", len(diff.Candidates), diff.Candidates)
	}

	updateRV := findReconcileCandidate(t, diff, "namespace-one/shared")
	if updateRV.Event != broker.Update {
		t.Errorf("resourceVersion inequality event = %q, want Update", updateRV.Event)
	}
	if updateRV.Snapshot.GetResourceVersion() != "opaque-z" {
		t.Errorf("Update snapshot resourceVersion = %q, want opaque-z", updateRV.Snapshot.GetResourceVersion())
	}
	if updateRV.Object != freshSharedNamespaceOne {
		t.Error("Update candidate payload is not the fresh LIST object")
	}

	unchangedKey, err := cache.MetaNamespaceKeyFunc(freshSharedNamespaceTwo)
	if err != nil {
		t.Fatalf("getting unchanged object key: %v", err)
	}
	for _, candidate := range diff.Candidates {
		if candidate.Key == unchangedKey {
			t.Errorf("unchanged object unexpectedly produced a candidate: %#v", candidate)
		}
	}

	uidReplacement := findReconcileCandidate(t, diff, "namespace-one/replacement")
	if uidReplacement.Event != broker.Update {
		t.Errorf("UID replacement event = %q, want Update", uidReplacement.Event)
	}
	if uidReplacement.Snapshot.GetUID() != types.UID("uid-before") ||
		uidReplacement.Snapshot.GetResourceVersion() != "same-rv" {
		t.Errorf("UID replacement snapshot = UID %q RV %q, want uid-before/same-rv",
			uidReplacement.Snapshot.GetUID(), uidReplacement.Snapshot.GetResourceVersion())
	}
	if uidReplacement.Object != freshReplacement {
		t.Error("UID replacement payload is not the fresh LIST object")
	}

	namespacedAdd := findReconcileCandidate(t, diff, "namespace-one/new-namespaced")
	if namespacedAdd.Event != broker.Add || namespacedAdd.Snapshot != nil {
		t.Errorf("namespaced Add candidate = %#v", namespacedAdd)
	}
	if namespacedAdd.Object != freshNamespacedAdd {
		t.Error("Add candidate payload is not the fresh LIST object")
	}

	clusterAdd := findReconcileCandidate(t, diff, "cluster-new")
	if clusterAdd.Event != broker.Add {
		t.Errorf("cluster-scoped Add event = %q, want Add", clusterAdd.Event)
	}

	clusterDelete := findReconcileCandidate(t, diff, "cluster-old")
	if clusterDelete.Event != broker.Delete {
		t.Errorf("cluster-scoped Delete event = %q, want Delete", clusterDelete.Event)
	}
	if clusterDelete.Snapshot.GetUID() != storedClusterObject.GetUID() ||
		clusterDelete.Object.GetResourceVersion() != storedClusterObject.GetResourceVersion() {
		t.Errorf("Delete payload does not contain the old Store object: %#v", clusterDelete.Object)
	}
	if clusterDelete.Object == storedClusterObject || clusterDelete.Snapshot == storedClusterObject {
		t.Error("Delete candidate retained an informer Store object instead of a copy")
	}

	for i, original := range []*unstructured.Unstructured{
		storedSharedNamespaceOne,
		storedSharedNamespaceTwo,
		storedClusterObject,
		storedReplacement,
	} {
		key, err := cache.MetaNamespaceKeyFunc(original)
		if err != nil {
			t.Fatalf("getting Store object key: %v", err)
		}
		current, exists, err := store.GetByKey(key)
		if err != nil || !exists {
			t.Fatalf("getting Store object %q: exists=%v err=%v", key, exists, err)
		}
		if !reflect.DeepEqual(current, storeBefore[i]) {
			t.Errorf("informer Store object %q changed during diff", key)
		}
	}
}

func TestDiffStoreAndListRejectsInvalidObjects(t *testing.T) {
	tests := []struct {
		name  string
		store cache.Store
		list  []*unstructured.Unstructured
	}{
		{
			name:  "nil list object",
			store: newReconcileTestStore(t),
			list:  []*unstructured.Unstructured{nil},
		},
		{
			name:  "list object without a name",
			store: newReconcileTestStore(t),
			list:  []*unstructured.Unstructured{newReconcileTestObject("", "namespace", "uid", "rv")},
		},
		{
			name: "nil Store object",
			store: &reconcileListOverrideStore{
				Store:   cache.NewStore(cache.MetaNamespaceKeyFunc),
				objects: []interface{}{nil},
			},
		},
		{
			name: "Store object without a name",
			store: &reconcileListOverrideStore{
				Store: cache.NewStore(cache.MetaNamespaceKeyFunc),
				objects: []interface{}{
					newReconcileTestObject("", "namespace", "uid", "rv"),
				},
			},
		},
		{
			name:  "Store object without resourceVersion",
			store: newReconcileTestStore(t, newReconcileTestObject("stored", "namespace", "uid", "")),
		},
		{
			name:  "LIST object without resourceVersion",
			store: newReconcileTestStore(t),
			list:  []*unstructured.Unstructured{newReconcileTestObject("listed", "namespace", "uid", "")},
		},
		{
			name: "nil Store",
			list: []*unstructured.Unstructured{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := diffStoreAndList(test.store, test.list)
			if err == nil {
				t.Fatal("diffStoreAndList returned no error")
			}
		})
	}
}

func TestDiffStoreAndListRejectsDuplicateListKeys(t *testing.T) {
	store := newReconcileTestStore(t)
	listed := []*unstructured.Unstructured{
		newReconcileTestObject("duplicate", "namespace", "uid-one", "rv-one"),
		newReconcileTestObject("duplicate", "namespace", "uid-two", "rv-two"),
	}

	diff, err := diffStoreAndList(store, listed)
	if err == nil {
		t.Fatal("diffStoreAndList returned no error")
	}
	if len(diff.Candidates) != 0 {
		t.Fatalf("returned candidates after duplicate LIST keys: %#v", diff.Candidates)
	}
}

func TestCandidateStillValidAdd(t *testing.T) {
	listedObject := newReconcileTestObject("added", "namespace", "uid-add", "rv-add")
	store := newReconcileTestStore(t)
	diff, err := diffStoreAndList(store, []*unstructured.Unstructured{listedObject})
	if err != nil {
		t.Fatalf("diffStoreAndList returned error: %v", err)
	}
	candidate := findReconcileCandidate(t, diff, "namespace/added")

	valid, err := candidateStillValid(store, diff, candidate)
	if err != nil || !valid {
		t.Fatalf("absent Add candidate validity = %v, error = %v; want true, nil", valid, err)
	}

	if err := store.Add(listedObject.DeepCopy()); err != nil {
		t.Fatalf("adding object during reconciliation: %v", err)
	}
	valid, err = candidateStillValid(store, diff, candidate)
	if err != nil {
		t.Fatalf("candidateStillValid returned error: %v", err)
	}
	if valid {
		t.Fatal("Add candidate remained valid after its key appeared in the Store")
	}
}

func TestCandidateStillValidUpdate(t *testing.T) {
	oldObject := newReconcileTestObject("updated", "namespace", "uid-stable", "rv-old")
	freshObject := newReconcileTestObject("updated", "namespace", "uid-stable", "rv-new")
	store := newReconcileTestStore(t, oldObject)
	diff, err := diffStoreAndList(store, []*unstructured.Unstructured{freshObject})
	if err != nil {
		t.Fatalf("diffStoreAndList returned error: %v", err)
	}
	candidate := findReconcileCandidate(t, diff, "namespace/updated")
	if candidate.Object != freshObject {
		t.Fatal("Update candidate does not retain the fresh LIST object as its payload")
	}

	valid, err := candidateStillValid(store, diff, candidate)
	if err != nil || !valid {
		t.Fatalf("unchanged Store snapshot validity = %v, error = %v; want true, nil", valid, err)
	}

	if err := store.Update(newReconcileTestObject("updated", "namespace", "uid-replaced", "rv-old")); err != nil {
		t.Fatalf("replacing Store object during reconciliation: %v", err)
	}
	valid, err = candidateStillValid(store, diff, candidate)
	if err != nil {
		t.Fatalf("candidateStillValid returned error after UID replacement: %v", err)
	}
	if valid {
		t.Fatal("Update candidate remained valid after its Store UID changed")
	}

	if err := store.Update(newReconcileTestObject("updated", "namespace", "uid-stable", "rv-later")); err != nil {
		t.Fatalf("updating Store object during reconciliation: %v", err)
	}
	valid, err = candidateStillValid(store, diff, candidate)
	if err != nil {
		t.Fatalf("candidateStillValid returned error: %v", err)
	}
	if valid {
		t.Fatal("Update candidate remained valid after its Store snapshot changed")
	}
}

func TestCandidateStillValidDelete(t *testing.T) {
	oldObject := newReconcileTestObject("deleted", "namespace", "uid-old", "rv-old")
	store := newReconcileTestStore(t, oldObject)
	diff, err := diffStoreAndList(store, nil)
	if err != nil {
		t.Fatalf("diffStoreAndList returned error: %v", err)
	}
	candidate := findReconcileCandidate(t, diff, "namespace/deleted")
	if candidate.Object.GetUID() != oldObject.GetUID() ||
		candidate.Object.GetResourceVersion() != oldObject.GetResourceVersion() {
		t.Fatalf("Delete payload = %#v, want the old Store snapshot", candidate.Object)
	}

	valid, err := candidateStillValid(store, diff, candidate)
	if err != nil || !valid {
		t.Fatalf("unchanged Delete snapshot validity = %v, error = %v; want true, nil", valid, err)
	}

	diff.listedKeys[candidate.Key] = struct{}{}
	valid, err = candidateStillValid(store, diff, candidate)
	if err != nil {
		t.Fatalf("candidateStillValid returned error for key present in LIST: %v", err)
	}
	if valid {
		t.Fatal("Delete candidate remained valid after its key appeared in the completed LIST")
	}
	delete(diff.listedKeys, candidate.Key)

	if err := store.Update(newReconcileTestObject("deleted", "namespace", "uid-new", "rv-new")); err != nil {
		t.Fatalf("updating Store object during reconciliation: %v", err)
	}
	valid, err = candidateStillValid(store, diff, candidate)
	if err != nil {
		t.Fatalf("candidateStillValid returned error after Store change: %v", err)
	}
	if valid {
		t.Fatal("Delete candidate remained valid after its Store entry changed")
	}

	if err := store.Delete(newReconcileTestObject("deleted", "namespace", "uid-new", "rv-new")); err != nil {
		t.Fatalf("deleting Store object during reconciliation: %v", err)
	}
	valid, err = candidateStillValid(store, diff, candidate)
	if err != nil {
		t.Fatalf("candidateStillValid returned error after Store deletion: %v", err)
	}
	if valid {
		t.Fatal("Delete candidate remained valid after its Store entry disappeared")
	}
}
