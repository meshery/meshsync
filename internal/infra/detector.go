// Copyright Meshery Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package infra

import (
	"reflect"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

const (
	// NamespacesStoreKey is the informer store key used by MeshSync's pipeline for
	// core v1 Namespaces.
	NamespacesStoreKey = "namespaces.v1."
	// CRDDefinitionsStoreKey is the informer store key used by MeshSync's pipeline
	// for apiextensions.k8s.io v1 CustomResourceDefinitions.
	CRDDefinitionsStoreKey = "customresourcedefinitions.v1.apiextensions.k8s.io"
	// LegacyCRDDefinitionsStoreKey matches the singular pipeline name currently
	// configured in internal/config/default_config.go.
	LegacyCRDDefinitionsStoreKey = "customresourcedefinition.v1.apiextensions.k8s.io"
)

// DetectedInfra describes an infrastructure signature matched against
// already-synced informer stores.
type DetectedInfra struct {
	Name              string   `json:"name" yaml:"name"`
	MatchedCRDs       []string `json:"matchedCRDs,omitempty" yaml:"matchedCRDs,omitempty"`
	MatchedLabels     bool     `json:"matchedLabels,omitempty" yaml:"matchedLabels,omitempty"`
	MatchedLabelPairs []string `json:"matchedLabelPairs,omitempty" yaml:"matchedLabelPairs,omitempty"`
	Tier3ResourceKey  string   `json:"tier3ResourceKey,omitempty" yaml:"tier3ResourceKey,omitempty"`
	DelegateToAdapter bool     `json:"delegateToAdapter,omitempty" yaml:"delegateToAdapter,omitempty"`
}

// Detect inspects already-synced informer stores and returns all matching
// signatures sorted by Name. It performs pure in-memory store lookups with no
// Kubernetes API calls and matches a signature when any IndicatorCRD is
// present as an installed CustomResourceDefinition (in CRDDefinitionsStoreKey,
// even when zero resource instances exist) or has a non-empty instance store,
// or when any Namespace matches all IndicatorLabels.
func Detect(stores map[string]cache.Store, signatures []InfraSignature) []DetectedInfra {
	if len(stores) == 0 || len(signatures) == 0 {
		return nil
	}

	installedCRDs := collectInstalledCRDGVRs(stores[CRDDefinitionsStoreKey], stores[LegacyCRDDefinitionsStoreKey])

	var detected []DetectedInfra
	for _, sig := range signatures {
		name := strings.TrimSpace(sig.Name)
		if name == "" {
			continue
		}
		matchedCRDs := findMatchedCRDs(stores, installedCRDs, sig.IndicatorCRDs)
		matchedLabels := hasMatchingNamespaceLabel(stores[NamespacesStoreKey], sig.IndicatorLabels)
		if len(matchedCRDs) == 0 && !matchedLabels {
			continue
		}
		var matchedLabelPairs []string
		if matchedLabels {
			matchedLabelPairs = sortedLabelPairs(sig.IndicatorLabels)
		}
		detected = append(detected, DetectedInfra{
			Name:              name,
			MatchedCRDs:       matchedCRDs,
			MatchedLabels:     matchedLabels,
			MatchedLabelPairs: matchedLabelPairs,
			Tier3ResourceKey:  sig.Tier3ResourceKey,
			DelegateToAdapter: sig.DelegateToAdapter,
		})
	}

	sort.Slice(detected, func(i, j int) bool {
		return detected[i].Name < detected[j].Name
	})
	return detected
}

func isNilStore(store cache.Store) bool {
	if store == nil {
		return true
	}
	v := reflect.ValueOf(store)
	switch v.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

func collectInstalledCRDGVRs(crdStores ...cache.Store) map[string]struct{} {
	gvrs := make(map[string]struct{})
	for _, crdStore := range crdStores {
		if isNilStore(crdStore) {
			continue
		}
		for _, obj := range crdStore.List() {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok || u == nil {
				continue
			}
			for _, gvr := range crdObjectGVRs(u.Object) {
				gvrs[gvr] = struct{}{}
			}
		}
	}
	if len(gvrs) == 0 {
		return nil
	}
	return gvrs
}

func crdObjectGVRs(obj map[string]any) []string {
	group, _, err := unstructured.NestedString(obj, "spec", "group")
	if err != nil {
		return nil
	}
	plural, _, err := unstructured.NestedString(obj, "spec", "names", "plural")
	if err != nil || plural == "" {
		return nil
	}
	versions, _, err := unstructured.NestedSlice(obj, "spec", "versions")
	if err != nil || len(versions) == 0 {
		return nil
	}

	gvrs := make([]string, 0, len(versions))
	for _, raw := range versions {
		version, ok := servedCRDVersion(raw)
		if !ok {
			continue
		}
		gvrs = append(gvrs, plural+"."+version+"."+group)
	}
	return gvrs
}

func servedCRDVersion(raw any) (string, bool) {
	vMap, ok := raw.(map[string]any)
	if !ok {
		return "", false
	}
	if served, found, err := unstructured.NestedBool(vMap, "served"); err == nil && found && !served {
		return "", false
	}
	version, _, err := unstructured.NestedString(vMap, "name")
	if err != nil || version == "" {
		return "", false
	}
	return version, true
}

func findMatchedCRDs(stores map[string]cache.Store, installedCRDs map[string]struct{}, indicatorCRDs []string) []string {
	if len(indicatorCRDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(indicatorCRDs))
	var matched []string
	for _, raw := range indicatorCRDs {
		crd := strings.TrimSpace(raw)
		if crd == "" {
			continue
		}
		if _, dup := seen[crd]; dup {
			continue
		}
		_, installed := installedCRDs[crd]
		store := stores[crd]
		if !installed && (isNilStore(store) || len(store.ListKeys()) == 0) {
			continue
		}
		seen[crd] = struct{}{}
		matched = append(matched, crd)
	}
	sort.Strings(matched)
	return matched
}

func hasMatchingNamespaceLabel(nsStore cache.Store, selector map[string]string) bool {
	if isNilStore(nsStore) || len(selector) == 0 {
		return false
	}
	for _, obj := range nsStore.List() {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok || u == nil {
			continue
		}
		if labelsMatch(u.GetLabels(), selector) {
			return true
		}
	}
	return false
}

func labelsMatch(labels, selector map[string]string) bool {
	for k, want := range selector {
		if got, ok := labels[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func sortedLabelPairs(selector map[string]string) []string {
	if len(selector) == 0 {
		return nil
	}
	pairs := make([]string, 0, len(selector))
	for k, v := range selector {
		pairs = append(pairs, k+"="+v)
	}
	sort.Strings(pairs)
	return pairs
}
