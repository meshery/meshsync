package pipeline

import (
	"context"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

// KindResolver maps a Kubernetes GroupVersionResource (for example
// configmaps.v1. -> {Group:"", Version:"v1", Resource:"configmaps"}) to its
// canonical GroupVersionKind ({Group:"", Version:"v1", Kind:"ConfigMap"}).
// Metadata-only informers use it to restore the true Kind and APIVersion on
// PartialObjectMetadata responses so MeshSync computes identical resource IDs.
type KindResolver func(gvr schema.GroupVersionResource) (schema.GroupVersionKind, bool)

const (
	discoveryKindTimeout = 10 * time.Second
	networkingAPIGroup   = "networking.k8s.io"
)

var (
	defaultGVRMapOnce sync.Once
	defaultGVRToGVK   map[schema.GroupVersionResource]schema.GroupVersionKind
)

// DefaultKindResolver returns a zero-network KindResolver populated from
// Kubernetes' compiled-in client-go scheme plus well-known non-core built-in
// APIs (apiextensions, apiregistration).
func DefaultKindResolver() KindResolver {
	defaultGVRMapOnce.Do(func() {
		defaultGVRToGVK = buildDefaultGVRToGVKMap()
	})
	return func(gvr schema.GroupVersionResource) (schema.GroupVersionKind, bool) {
		gvk, ok := defaultGVRToGVK[gvr]
		return gvk, ok
	}
}

func buildDefaultGVRToGVKMap() map[schema.GroupVersionResource]schema.GroupVersionKind {
	table := make(map[schema.GroupVersionResource]schema.GroupVersionKind)
	for gvk := range scheme.Scheme.AllKnownTypes() {
		if skipSchemeGVK(gvk) {
			continue
		}
		plural, singular := meta.UnsafeGuessKindToResource(gvk)
		table[plural] = gvk
		table[singular] = gvk
	}
	registerExplicitBuiltInGVRs(table)
	return table
}

func skipSchemeGVK(gvk schema.GroupVersionKind) bool {
	if gvk.Version == runtime.APIVersionInternal || gvk.Kind == "" {
		return true
	}
	if strings.HasSuffix(gvk.Kind, "List") || strings.HasSuffix(gvk.Kind, "Options") {
		return true
	}
	return gvk.Kind == "Status" || gvk.Kind == "WatchEvent"
}

func registerExplicitBuiltInGVRs(table map[schema.GroupVersionResource]schema.GroupVersionKind) {
	entries := []struct {
		gvk      schema.GroupVersionKind
		plural   string
		singular string
	}{
		{
			gvk:      schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"},
			plural:   "customresourcedefinitions",
			singular: "customresourcedefinition",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "apiregistration.k8s.io", Version: "v1", Kind: "APIService"},
			plural:   "apiservices",
			singular: "apiservice",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Endpoints"},
			plural:   "endpoints",
			singular: "endpoints",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ComponentStatus"},
			plural:   "componentstatuses",
			singular: "componentstatus",
		},
		{
			gvk:      schema.GroupVersionKind{Group: networkingAPIGroup, Version: "v1", Kind: "Ingress"},
			plural:   "ingresses",
			singular: "ingress",
		},
		{
			gvk:      schema.GroupVersionKind{Group: networkingAPIGroup, Version: "v1", Kind: "IngressClass"},
			plural:   "ingressclasses",
			singular: "ingressclass",
		},
		{
			gvk:      schema.GroupVersionKind{Group: networkingAPIGroup, Version: "v1", Kind: "NetworkPolicy"},
			plural:   "networkpolicies",
			singular: "networkpolicy",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "StorageClass"},
			plural:   "storageclasses",
			singular: "storageclass",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "storage.k8s.io", Version: "v1", Kind: "CSIStorageCapacity"},
			plural:   "csistoragecapacities",
			singular: "csistoragecapacity",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "scheduling.k8s.io", Version: "v1", Kind: "PriorityClass"},
			plural:   "priorityclasses",
			singular: "priorityclass",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "node.k8s.io", Version: "v1", Kind: "RuntimeClass"},
			plural:   "runtimeclasses",
			singular: "runtimeclass",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1beta1", Kind: "ValidatingAdmissionPolicy"},
			plural:   "validatingadmissionpolicies",
			singular: "validatingadmissionpolicy",
		},
		{
			gvk:      schema.GroupVersionKind{Group: "admissionregistration.k8s.io", Version: "v1beta1", Kind: "ValidatingAdmissionPolicyBinding"},
			plural:   "validatingadmissionpolicybindings",
			singular: "validatingadmissionpolicybinding",
		},
	}

	for _, e := range entries {
		gv := e.gvk.GroupVersion()
		table[gv.WithResource(e.plural)] = e.gvk
		if e.singular != "" {
			table[gv.WithResource(e.singular)] = e.gvk
		}
	}
}

// NewDiscoveryKindResolver returns a KindResolver that checks the compiled-in
// DefaultKindResolver first (zero network calls for built-in types) and falls
// back to querying the Kubernetes API server's group-version discovery endpoint
// when needed, caching successful per-GroupVersion results in memory. Failed
// lookups, NotFound included, are retried on the next call.
func NewDiscoveryKindResolver(client rest.Interface) KindResolver {
	fallback := DefaultKindResolver()
	if client == nil {
		return fallback
	}

	var (
		mu     sync.RWMutex
		cached = make(map[schema.GroupVersion]map[string]schema.GroupVersionKind)
	)

	return func(gvr schema.GroupVersionResource) (schema.GroupVersionKind, bool) {
		if gvk, ok := fallback(gvr); ok {
			return gvk, true
		}
		gv := gvr.GroupVersion()
		mu.RLock()
		resources, hit := cached[gv]
		mu.RUnlock()
		if hit {
			gvk, ok := resources[gvr.Resource]
			return gvk, ok
		}

		fetched, cacheable := fetchGroupVersionKinds(client, gv)
		if !cacheable {
			return schema.GroupVersionKind{}, false
		}
		mu.Lock()
		cached[gv] = fetched
		mu.Unlock()

		gvk, ok := fetched[gvr.Resource]
		return gvk, ok
	}
}

func fetchGroupVersionKinds(client rest.Interface, gv schema.GroupVersion) (map[string]schema.GroupVersionKind, bool) {
	path := []string{"/apis", gv.Group, gv.Version}
	if gv.Group == "" {
		path = []string{"/api", gv.Version}
	}

	ctx, cancel := context.WithTimeout(context.Background(), discoveryKindTimeout)
	defer cancel()

	list := &metav1.APIResourceList{}
	err := client.Get().AbsPath(path...).Do(ctx).Into(list)
	if err != nil {
		// Failures are not cached, NotFound included: the resolver lives as long
		// as the process, and a GroupVersion that is not served yet (an alpha API
		// behind a feature gate) must resolve on a later resync once it is.
		return nil, false
	}

	return indexAPIResources(gv, list.APIResources), true
}

func indexAPIResources(gv schema.GroupVersion, resources []metav1.APIResource) map[string]schema.GroupVersionKind {
	indexed := make(map[string]schema.GroupVersionKind, len(resources))
	for _, r := range resources {
		if r.Name == "" || r.Kind == "" || strings.Contains(r.Name, "/") {
			continue
		}
		group := r.Group
		if group == "" {
			group = gv.Group
		}
		version := r.Version
		if version == "" {
			version = gv.Version
		}
		gvk := schema.GroupVersionKind{Group: group, Version: version, Kind: r.Kind}
		indexed[r.Name] = gvk
		if r.SingularName != "" {
			indexed[r.SingularName] = gvk
		}
	}
	return indexed
}
