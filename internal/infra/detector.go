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
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

// NamespacesStoreKey is the informer store key used by MeshSync's pipeline for
// core v1 Namespaces.
const NamespacesStoreKey = "namespaces.v1."

// DetectedInfra describes an infrastructure signature matched against
// already-synced informer stores.
type DetectedInfra struct {
	Name              string   `json:"name" yaml:"name"`
	MatchedCRDs       []string `json:"matchedCRDs,omitempty" yaml:"matchedCRDs,omitempty"`
	MatchedLabels     bool     `json:"matchedLabels,omitempty" yaml:"matchedLabels,omitempty"`
	Tier3ResourceKey  string   `json:"tier3ResourceKey,omitempty" yaml:"tier3ResourceKey,omitempty"`
	DelegateToAdapter bool     `json:"delegateToAdapter,omitempty" yaml:"delegateToAdapter,omitempty"`
}

// Detect inspects already-synced informer stores and returns all matching
// signatures sorted by Name. It performs pure in-memory store lookups with no
// Kubernetes API calls and matches a signature when any IndicatorCRD store is
// non-empty or when any Namespace matches all IndicatorLabels.
func Detect(stores map[string]cache.Store, signatures []InfraSignature) []DetectedInfra {
	if len(stores) == 0 || len(signatures) == 0 {
		return nil
	}

	var detected []DetectedInfra
	for _, sig := range signatures {
		name := strings.TrimSpace(sig.Name)
		if name == "" {
			continue
		}
		matchedCRDs := findMatchedCRDs(stores, sig.IndicatorCRDs)
		matchedLabels := hasMatchingNamespaceLabel(stores[NamespacesStoreKey], sig.IndicatorLabels)
		if len(matchedCRDs) == 0 && !matchedLabels {
			continue
		}
		detected = append(detected, DetectedInfra{
			Name:              name,
			MatchedCRDs:       matchedCRDs,
			MatchedLabels:     matchedLabels,
			Tier3ResourceKey:  sig.Tier3ResourceKey,
			DelegateToAdapter: sig.DelegateToAdapter,
		})
	}

	sort.Slice(detected, func(i, j int) bool {
		return detected[i].Name < detected[j].Name
	})
	return detected
}

func findMatchedCRDs(stores map[string]cache.Store, indicatorCRDs []string) []string {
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
		store := stores[crd]
		if store == nil || len(store.ListKeys()) == 0 {
			continue
		}
		seen[crd] = struct{}{}
		matched = append(matched, crd)
	}
	sort.Strings(matched)
	return matched
}

func hasMatchingNamespaceLabel(nsStore cache.Store, selector map[string]string) bool {
	if nsStore == nil || len(selector) == 0 {
		return false
	}
	for _, obj := range nsStore.List() {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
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
