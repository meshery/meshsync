package meshsync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

const (
	testInventoryCluster = "cluster-1"
	testSecretsName      = "secrets.v1."
)

// inventoryAPI serves discovery and paged LISTs for ConfigMaps ("namespace/name"
// keys). There are no Secrets, and Leases may not be listed.
type inventoryAPI struct {
	mu         sync.Mutex
	configMaps [][2]string
	lists      int
}

func (a *inventoryAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	list := func(continueToken string, items []any) {
		reply(map[string]any{
			k8sKeyKind: "PartialObjectMetadataList", k8sKeyAPIVersion: "meta.k8s.io/v1",
			k8sKeyMetadata: map[string]any{"resourceVersion": "500", "continue": continueToken}, "items": items,
		})
	}
	switch r.URL.Path {
	case "/api/v1":
		reply(map[string]any{k8sKeyKind: "APIResourceList", "groupVersion": "v1", "resources": []any{
			map[string]any{k8sKeyName: "configmaps", k8sKeyKind: queueTestKind},
			map[string]any{k8sKeyName: "secrets", k8sKeyKind: "Secret"},
			map[string]any{k8sKeyName: "leases", k8sKeyKind: "Lease"},
		}})
	case "/api/v1/configmaps":
		a.lists++
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		from, _ := strconv.Atoi(r.URL.Query().Get("continue"))
		to := min(from+limit, len(a.configMaps))
		items := make([]any, 0, to-from)
		for _, key := range a.configMaps[from:to] {
			items = append(items, map[string]any{k8sKeyMetadata: map[string]any{k8sKeyNamespace: key[0], k8sKeyName: key[1]}})
		}
		next := ""
		if to < len(a.configMaps) {
			next = strconv.Itoa(to)
		}
		list(next, items)
	case "/api/v1/secrets":
		list("", []any{})
	default:
		w.WriteHeader(http.StatusForbidden)
		reply(map[string]any{k8sKeyKind: "Status", k8sKeyAPIVersion: "v1", "status": "Failure", "reason": "Forbidden", "code": 403})
	}
}

// inventoryBroker records the messages published on every subject.
type inventoryBroker struct {
	broker.Handler
	mu       sync.Mutex
	subjects []string
	received []model.Inventory
}

func (b *inventoryBroker) Publish(subject string, message *broker.Message) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subjects = append(b.subjects, subject)
	if inventory, ok := message.Object.(model.Inventory); ok && message.ObjectType == model.InventoryObject {
		b.received = append(b.received, inventory)
	}
	return nil
}

func (b *inventoryBroker) inventories() []model.Inventory {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.received)
}

func newInventoryTestHandler(t *testing.T, api *inventoryAPI) (*Handler, *inventoryBroker) {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	restConfig := rest.Config{Host: server.URL}
	clientset, err := kubernetes.NewForConfig(&restConfig)
	require.NoError(t, err)

	br := &inventoryBroker{}
	stopCh := channels.NewStopChannel()
	return &Handler{
		Log:         newTestLogger(t),
		Broker:      br,
		clusterID:   testInventoryCluster,
		kubeClient:  &mesherykube.Client{RestConfig: restConfig, KubeClient: clientset},
		channelPool: map[string]channels.GenericChannel{channels.Stop: stopCh},
	}, br
}

func emptyStores(names ...string) map[string]cache.Store {
	stores := make(map[string]cache.Store, len(names))
	for _, name := range names {
		stores[name] = cache.NewStore(cache.MetaNamespaceKeyFunc)
	}
	return stores
}

func TestPublishInventories(t *testing.T) {
	h, br := newInventoryTestHandler(t, &inventoryAPI{configMaps: [][2]string{{"b", "one"}, {"a", "two"}}})

	// Leases can't be listed: they get no inventory, and don't hold back the rest.
	h.publishInventories(t.Context(), []string{"leases.v1.", queueTestPipelineName, testSecretsName, "widgets.v1.example.com"})

	base := model.Inventory{ClusterID: testInventoryCluster, APIVersion: "v1", ResourceVersion: "500"}
	configMaps, secrets := base, base
	configMaps.Kind, configMaps.Objects = queueTestKind, []string{"a/two", "b/one"}
	secrets.Kind, secrets.Objects = "Secret", []string{}
	assert.Equal(t, []model.Inventory{configMaps, secrets}, br.inventories())
	assert.Equal(t, []string{model.InventorySubject, model.InventorySubject}, br.subjects)
}

func TestPublishInventoriesSplitsLargeKinds(t *testing.T) {
	const total = 2*inventoryChunkSize + 1
	api := &inventoryAPI{}
	for i := range total {
		api.configMaps = append(api.configMaps, [2]string{"default", fmt.Sprintf("cm-%05d", i)})
	}
	h, br := newInventoryTestHandler(t, api)

	h.publishInventories(t.Context(), []string{queueTestPipelineName})

	parts := br.inventories()
	require.Len(t, parts, 3)
	assert.Greater(t, api.lists, 1, "a large kind must be listed in pages")
	assert.Empty(t, parts[0].After)
	assert.Equal(t, parts[0].Through, parts[1].After)
	assert.Equal(t, parts[1].Through, parts[2].After)
	assert.Empty(t, parts[2].Through)

	// Exactly one part may answer for any given object.
	for _, name := range []string{"aaa", "cm-01000x", "cm-01999x", "cm-02500x", "cm-04000x", "zzz"} {
		answers := 0
		for _, part := range parts {
			if part.Missing("default", name, "1") {
				answers++
			}
		}
		assert.Equal(t, 1, answers, name)
	}
	for _, key := range api.configMaps {
		for _, part := range parts {
			require.False(t, part.Missing(key[0], key[1], "1"), key[1])
		}
	}
}

func TestPublishInventoriesHonorsNamespaceFilter(t *testing.T) {
	h, br := newInventoryTestHandler(t, &inventoryAPI{configMaps: [][2]string{{"a", "one"}, {"hidden", "two"}}})
	h.outputFiltration.NamespaceSet = config.NewOutputNamespaceSet("b", "a")

	h.publishInventories(t.Context(), []string{queueTestPipelineName})

	require.Len(t, br.inventories(), 1)
	assert.Equal(t, []string{"a/one"}, br.inventories()[0].Objects)
	assert.Equal(t, []string{"a", "b"}, br.inventories()[0].Namespaces)
}

func TestInformerStoreRequestAlsoSendsInventories(t *testing.T) {
	h, br := newInventoryTestHandler(t, &inventoryAPI{})
	h.setStores(emptyStores(queueTestPipelineName))
	h.setTier3Stores("infra", emptyStores(testSecretsName, queueTestPipelineName))

	h.handleInformerStoreRequest(newInformerStoreMessage())

	require.Eventually(t, func() bool { return len(br.inventories()) == 2 }, testWaitTimeout, 5*time.Millisecond)
	assert.Equal(t, queueTestKind, br.inventories()[0].Kind)
	assert.Equal(t, "Secret", br.inventories()[1].Kind)
}

func TestSlowInventoryDoesNotHoldUpSnapshots(t *testing.T) {
	api := &inventoryAPI{}
	h, br := newInventoryTestHandler(t, api)
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	require.NoError(t, store.Add(newQueueTestResource("cm", "1")))
	h.setStores(map[string]cache.Store{queueTestPipelineName: store})
	snapshots := func() int {
		br.mu.Lock()
		defer br.mu.Unlock()
		return len(br.subjects) - len(br.received)
	}

	api.mu.Lock() // every inventory request blocks
	unblock := sync.OnceFunc(api.mu.Unlock)
	t.Cleanup(unblock) // a failed test must not leave the server hanging
	for i := range 3 {
		h.handleInformerStoreRequest(newInformerStoreMessage())
		require.Eventually(t, func() bool { return snapshots() == i+1 && len(h.snapshotSem) == 0 },
			testWaitTimeout, 5*time.Millisecond, "request %d got no snapshot", i+1)
	}
	unblock()

	// The last request's round replaced the earlier ones.
	h.sessionsWg.Wait()
	assert.Len(t, br.inventories(), 1)
}

func TestNoInventoryWithoutAClusterID(t *testing.T) {
	h, br := newInventoryTestHandler(t, &inventoryAPI{})
	h.clusterID = ""
	h.publishInventories(t.Context(), []string{queueTestPipelineName})
	assert.Empty(t, br.inventories())
}

func TestInformerStoreRequestBeforeDiscoverySendsNoInventory(t *testing.T) {
	h, br := newInventoryTestHandler(t, &inventoryAPI{})
	h.handleInformerStoreRequest(newInformerStoreMessage())
	h.sessionsWg.Wait()
	assert.Empty(t, br.inventories())
}

func TestDiscoverySendsInventories(t *testing.T) {
	api, br := newInventoryTestHandler(t, &inventoryAPI{})
	h, _, _ := newQueueWiringTestHandler(t, newQueueTestClient(), (&emitRecorder{}).emit)
	h.Broker, h.kubeClient = br, api.kubeClient

	run := make(chan struct{})
	defer close(run)
	h.startDiscovery(run)
	require.Eventually(t, func() bool { return len(br.inventories()) == 1 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, queueTestKind, br.inventories()[0].Kind)
	h.drainCurrentQueue()
}

func TestTier3DiscoverySendsInventories(t *testing.T) {
	h, br := newInventoryTestHandler(t, &inventoryAPI{})
	stopCh := make(chan struct{})
	h.tier3Managers = map[string]*tier3Pipeline{"infra": {stopCh: stopCh}}

	h.registerTier3Stores("infra", &pipeline.Result{Data: emptyStores(testSecretsName)}, stopCh)
	h.sessionsWg.Wait()
	require.Len(t, br.inventories(), 1)
	assert.Equal(t, "Secret", br.inventories()[0].Kind)
}

func TestPublishInventoriesGivesUpOnAHungAPIServer(t *testing.T) {
	inventoryTimeout = 50 * time.Millisecond
	t.Cleanup(func() { inventoryTimeout = 2 * time.Minute })
	api := &inventoryAPI{}
	h, br := newInventoryTestHandler(t, api)

	api.mu.Lock() // every request blocks
	h.publishInventories(t.Context(), []string{queueTestPipelineName, testSecretsName})
	api.mu.Unlock()
	assert.Empty(t, br.inventories())
}

func TestSendInventoriesEndsWithItsRun(t *testing.T) {
	h, br := newInventoryTestHandler(t, &inventoryAPI{})
	run := make(chan struct{})
	close(run)
	h.sendInventories(run, emptyStores(queueTestPipelineName))
	h.sessionsWg.Wait()
	_ = br.inventories() // a canceled run may send nothing; it must not hang

	h.Broker = nil // file output
	h.sendInventories(make(chan struct{}), emptyStores(queueTestPipelineName))
	h.sessionsWg.Wait()
}
