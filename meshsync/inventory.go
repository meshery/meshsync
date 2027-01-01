package meshsync

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/pkg/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/cache"
)

const (
	inventoryPageSize = 500
	// inventoryChunkSize keeps a message under NATS's default limit of 1 MB: a
	// namespace and a name take at most 317 bytes together.
	inventoryChunkSize = 2000
)

// inventoryTimeout limits one round of inventories, for an API server that stops
// answering.
var inventoryTimeout = 2 * time.Minute

// sendInventories publishes the inventories of a discovery run's resources in
// the background, until they are sent or the run ends.
func (h *Handler) sendInventories(runCh <-chan struct{}, stores map[string]cache.Store) {
	h.trackSession(func() {
		ctx, cancel := h.sessionContext(runCh)
		defer cancel()
		h.publishInventories(ctx, slices.Sorted(maps.Keys(stores)))
	})
}

// newInventoryRound returns the context of a requested round of inventories. It
// ends the previous requested round, so slow rounds don't pile up. Nothing is
// lost: every consumer receives the new round, and it covers every resource.
func (h *Handler) newInventoryRound() (context.Context, context.CancelFunc) {
	ctx, cancel := h.stopContext()
	h.inventoryMu.Lock()
	defer h.inventoryMu.Unlock()
	if h.cancelInventory != nil {
		h.cancelInventory()
	}
	h.cancelInventory = cancel
	return ctx, cancel
}

// watchedResources names the resources that discovery has loaded, Tier-3 included.
func (h *Handler) watchedResources() []string {
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()

	names := slices.Collect(maps.Keys(h.stores))
	for _, stores := range h.tier3Stores {
		names = slices.AppendSeq(names, maps.Keys(stores))
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// publishInventories tells consumers which objects of each resource exist, so
// they can drop the ones deleted while they or MeshSync were not running.
//
// It lists the objects' metadata instead of reading the informer stores: a
// store can trail the events already published, and has no resource version that
// says how far it got. A resource that can't be listed gets no inventory, so
// consumers keep what they have.
func (h *Handler) publishInventories(ctx context.Context, resources []string) {
	if !h.canPublishInventories() {
		return
	}
	client, err := metadata.NewForConfig(&h.kubeClient.RestConfig)
	if err != nil {
		h.logWarnf("inventories not published: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, inventoryTimeout)
	defer cancel()
	lookup := lookupOnce(pipeline.NewResourceLookup(h.kubeClient.KubeClient.Discovery().RESTClient()))

	for _, resource := range resources {
		err := h.publishInventory(ctx, client, lookup, resource)
		if errors.Is(ctx.Err(), context.Canceled) {
			return // the handler stopped, or a newer run or request took over
		}
		if err != nil {
			h.logWarnf("inventory of %s not published: %v", resource, err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func (h *Handler) canPublishInventories() bool {
	return h.Broker != nil &&
		h.Snapshot == nil && // a one-shot run ends as soon as its objects are written
		h.clusterID != "" && // unknown cluster: a consumer could clean up another one
		h.kubeClient != nil && h.kubeClient.KubeClient != nil
}

// lookupOnce asks the API server once per group version.
func lookupOnce(lookup pipeline.ResourceLookup) pipeline.ResourceLookup {
	known := make(map[schema.GroupVersion]map[string]string)
	return func(ctx context.Context, gv schema.GroupVersion) (map[string]string, error) {
		if kinds, ok := known[gv]; ok {
			return kinds, nil
		}
		kinds, err := lookup(ctx, gv)
		if err == nil {
			known[gv] = kinds
		}
		return kinds, err
	}
}

func (h *Handler) publishInventory(ctx context.Context, client metadata.Interface, lookup pipeline.ResourceLookup, resource string) error {
	gvr, _ := schema.ParseResourceArg(resource)
	if gvr == nil {
		return nil
	}
	kinds, err := lookup(ctx, gvr.GroupVersion())
	if err != nil || kinds[gvr.Resource] == "" {
		return err
	}
	keys, resourceVersion, err := h.listInventoryKeys(ctx, client.Resource(*gvr))
	if err != nil {
		return err
	}

	inventory := model.Inventory{
		ClusterID:       h.clusterID,
		APIVersion:      gvr.GroupVersion().String(),
		Kind:            kinds[gvr.Resource],
		ResourceVersion: resourceVersion,
		Namespaces:      slices.Sorted(maps.Keys(h.outputFiltration.NamespaceSet)),
	}
	for {
		n := min(len(keys), inventoryChunkSize)
		inventory.Objects, keys = keys[:n], keys[n:]
		inventory.Through = ""
		if len(keys) > 0 {
			inventory.Through = inventory.Objects[n-1]
		}
		if err := h.Broker.Publish(model.InventorySubject, &broker.Message{ObjectType: model.InventoryObject, Object: inventory}); err != nil {
			return err
		}
		if len(keys) == 0 {
			return nil
		}
		inventory.After = inventory.Through
	}
}

// listInventoryKeys returns the sorted keys of a resource's objects, and the
// resource version they are complete at.
func (h *Handler) listInventoryKeys(ctx context.Context, client metadata.ResourceInterface) ([]string, string, error) {
	keys := []string{}
	options := metav1.ListOptions{Limit: inventoryPageSize}
	for {
		page, err := client.List(ctx, options)
		if err != nil {
			return nil, "", err
		}
		for i := range page.Items {
			if item := &page.Items[i]; h.outputFiltration.NamespaceSet.Allows(item.Namespace) {
				keys = append(keys, model.InventoryKey(item.Namespace, item.Name))
			}
		}
		if page.Continue == "" {
			slices.Sort(keys)
			return keys, page.ResourceVersion, nil // the same version on every page
		}
		options.Continue = page.Continue
	}
}
