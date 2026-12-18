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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

const (
	testIstioVSGVR   = "virtualservices.v1beta1.networking.istio.io"
	testIstioGWGVR   = "gateways.v1beta1.networking.istio.io"
	testPromGVR      = "prometheuses.v1.monitoring.coreos.com"
	testGrafanaGVR   = "grafanas.v1beta1.grafana.integreatly.org"
	testIstioLabelK  = "istio-injection"
	testIstioLabelV  = "enabled"
	testNamespaceKey = "istio-system"
	testKeyName      = "name"
	testKeyServed    = "served"
)

func newStoreWithObjects(t *testing.T, objs ...any) cache.Store {
	t.Helper()
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for _, obj := range objs {
		require.NoError(t, store.Add(obj))
	}
	return store
}

func newUnstructured(apiVersion, kind, namespace, name string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata": map[string]any{
				testKeyName: name,
				"namespace": namespace,
			},
		},
	}
	if len(labels) > 0 {
		u.SetLabels(labels)
	}
	return u
}

func TestDefaultSignatures(t *testing.T) {
	sigs := DefaultSignatures()
	require.Len(t, sigs, 4)

	names := make([]string, 0, len(sigs))
	for _, s := range sigs {
		names = append(names, s.Name)
		assert.NotEmpty(t, s.IndicatorCRDs, "signature %q must define indicator CRDs", s.Name)
		assert.Equal(t, s.Name, s.Tier3ResourceKey)
	}
	assert.Equal(t, []string{
		InfraIstio,
		InfraLinkerd,
		InfraPrometheusOperator,
		InfraGrafanaOperator,
	}, names)

	// Mutating the returned slice must not affect subsequent calls.
	sigs[0].Name = "mutated"
	assert.Equal(t, InfraIstio, DefaultSignatures()[0].Name)
}

func TestDetect_EmptyAndNilInputs(t *testing.T) {
	sigs := DefaultSignatures()

	assert.Nil(t, Detect(nil, sigs))
	assert.Nil(t, Detect(map[string]cache.Store{}, sigs))
	assert.Nil(t, Detect(map[string]cache.Store{testPromGVR: newStoreWithObjects(t)}, nil))
	assert.Nil(t, Detect(map[string]cache.Store{testPromGVR: newStoreWithObjects(t)}, []InfraSignature{}))

	// Nil store entry and empty store (0 keys) must not match or panic.
	stores := map[string]cache.Store{
		testIstioVSGVR: nil,
		testPromGVR:    cache.NewStore(cache.MetaNamespaceKeyFunc),
	}
	assert.Empty(t, Detect(stores, sigs))

	// Blank signature name is safely ignored.
	assert.Empty(t, Detect(map[string]cache.Store{
		testPromGVR: newStoreWithObjects(t, newUnstructured("monitoring.coreos.com/v1", "Prometheus", "monitoring", "k8s", nil)),
	}, []InfraSignature{{Name: "   ", IndicatorCRDs: []string{testPromGVR}}}))
}

func TestDetect_InfraPresentAndAbsent(t *testing.T) {
	stores := map[string]cache.Store{
		testPromGVR: newStoreWithObjects(t,
			newUnstructured("monitoring.coreos.com/v1", "Prometheus", "monitoring", "main", nil),
		),
		testIstioVSGVR: newStoreWithObjects(t,
			newUnstructured("networking.istio.io/v1beta1", "VirtualService", "default", "reviews", nil),
		),
		testIstioGWGVR: newStoreWithObjects(t,
			newUnstructured("networking.istio.io/v1beta1", "Gateway", "default", "ingress", nil),
		),
		testGrafanaGVR: cache.NewStore(cache.MetaNamespaceKeyFunc),
	}

	got := Detect(stores, DefaultSignatures())
	require.Len(t, got, 2)

	// Output must be sorted by Name regardless of input order.
	assert.Equal(t, InfraIstio, got[0].Name)
	assert.Equal(t, []string{testIstioGWGVR, testIstioVSGVR}, got[0].MatchedCRDs)
	assert.Equal(t, InfraIstio, got[0].Tier3ResourceKey)
	assert.False(t, got[0].DelegateToAdapter)

	assert.Equal(t, InfraPrometheusOperator, got[1].Name)
	assert.Equal(t, []string{testPromGVR}, got[1].MatchedCRDs)
	assert.Equal(t, InfraPrometheusOperator, got[1].Tier3ResourceKey)
}

func TestDetect_PartialCRDMatch(t *testing.T) {
	stores := map[string]cache.Store{
		testIstioVSGVR: newStoreWithObjects(t,
			newUnstructured("networking.istio.io/v1beta1", "VirtualService", "default", "bookinfo", nil),
		),
	}

	sigs := []InfraSignature{
		{
			Name:              InfraIstio,
			IndicatorCRDs:     []string{" " + testIstioVSGVR + " ", testIstioVSGVR, testIstioGWGVR, "   "},
			Tier3ResourceKey:  InfraIstio,
			DelegateToAdapter: true,
		},
	}

	got := Detect(stores, sigs)
	require.Len(t, got, 1)
	assert.Equal(t, InfraIstio, got[0].Name)
	assert.Equal(t, []string{testIstioVSGVR}, got[0].MatchedCRDs)
	assert.True(t, got[0].DelegateToAdapter)
}

func TestDetect_NamespaceLabels(t *testing.T) {
	// Include a non-Unstructured object to verify safe comma-ok skipping.
	nsStore := cache.NewStore(func(obj any) (string, error) {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			return u.GetName(), nil
		}
		return "non-unstructured", nil
	})
	require.NoError(t, nsStore.Add("unexpected"))
	require.NoError(t, nsStore.Add(newUnstructured("v1", "Namespace", "", testNamespaceKey, map[string]string{
		testIstioLabelK: testIstioLabelV,
	})))

	stores := map[string]cache.Store{NamespacesStoreKey: nsStore}

	matchSig := InfraSignature{
		Name:            InfraIstio,
		IndicatorLabels: map[string]string{testIstioLabelK: testIstioLabelV},
	}
	mismatchSig := InfraSignature{
		Name:            InfraLinkerd,
		IndicatorLabels: map[string]string{testIstioLabelK: testIstioLabelV, "linkerd.io/inject": "enabled"},
	}

	got := Detect(stores, []InfraSignature{mismatchSig, matchSig})
	require.Len(t, got, 1)
	assert.Equal(t, InfraIstio, got[0].Name)
	assert.True(t, got[0].MatchedLabels)
	assert.Empty(t, got[0].MatchedCRDs)
}

func newCRDDefinition(group, plural string, versions ...map[string]any) *unstructured.Unstructured {
	rawVersions := make([]any, 0, len(versions))
	for _, v := range versions {
		rawVersions = append(rawVersions, v)
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1",
			"kind":       "CustomResourceDefinition",
			"metadata": map[string]any{
				testKeyName: plural + "." + group,
			},
			"spec": map[string]any{
				"group": group,
				"names": map[string]any{
					"plural": plural,
				},
				"versions": rawVersions,
			},
		},
	}
}

func TestDetect_CRDDefinitionsWithoutInstances(t *testing.T) {
	// Include a non-Unstructured object to verify safe comma-ok skipping.
	crdStore := cache.NewStore(func(obj any) (string, error) {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			return u.GetName(), nil
		}
		return "non-unstructured", nil
	})
	require.NoError(t, crdStore.Add("unexpected"))
	// Istio VirtualService CRD installed with served v1beta1 and unserved v1alpha3, zero instances.
	require.NoError(t, crdStore.Add(newCRDDefinition(
		"networking.istio.io",
		"virtualservices",
		map[string]any{testKeyName: "v1beta1", testKeyServed: true},
		map[string]any{testKeyName: "v1alpha3", testKeyServed: false},
	)))
	// Linkerd ServiceProfile CRD installed with only served: false must not match.
	require.NoError(t, crdStore.Add(newCRDDefinition(
		"linkerd.io",
		"serviceprofiles",
		map[string]any{testKeyName: "v1alpha2", testKeyServed: false},
	)))

	stores := map[string]cache.Store{
		CRDDefinitionsStoreKey: crdStore,
	}

	got := Detect(stores, DefaultSignatures())
	require.Len(t, got, 1)
	assert.Equal(t, InfraIstio, got[0].Name)
	assert.Equal(t, []string{testIstioVSGVR}, got[0].MatchedCRDs)
	assert.Equal(t, InfraIstio, got[0].Tier3ResourceKey)

	// Also match when the store uses the singular key from internal/config/default_config.go.
	legacyGot := Detect(map[string]cache.Store{LegacyCRDDefinitionsStoreKey: crdStore}, DefaultSignatures())
	require.Len(t, legacyGot, 1)
	assert.Equal(t, InfraIstio, legacyGot[0].Name)
	assert.Equal(t, []string{testIstioVSGVR}, legacyGot[0].MatchedCRDs)
}

type fakeTypedNilStore struct{ cache.Store }

func TestDetect_SkipsTypedNilObjectsAndStores(t *testing.T) {
	var typedNilUnstructured *unstructured.Unstructured
	var typedNilStore *fakeTypedNilStore

	crdStore := cache.NewStore(func(obj any) (string, error) {
		if u, ok := obj.(*unstructured.Unstructured); ok && u != nil {
			return u.GetName(), nil
		}
		return "typed-nil", nil
	})
	require.NoError(t, crdStore.Add(typedNilUnstructured))
	require.NoError(t, crdStore.Add(newCRDDefinition(
		"networking.istio.io",
		"virtualservices",
		map[string]any{testKeyName: "v1beta1", testKeyServed: true},
	)))

	nsStore := cache.NewStore(func(obj any) (string, error) {
		if u, ok := obj.(*unstructured.Unstructured); ok && u != nil {
			return u.GetName(), nil
		}
		return "typed-nil", nil
	})
	require.NoError(t, nsStore.Add(typedNilUnstructured))
	ns := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]any{
				"name":   testNamespaceKey,
				"labels": map[string]any{testIstioLabelK: testIstioLabelV},
			},
		},
	}
	require.NoError(t, nsStore.Add(ns))

	stores := map[string]cache.Store{
		CRDDefinitionsStoreKey: crdStore,
		NamespacesStoreKey:     nsStore,
		testPromGVR:            typedNilStore,
	}

	sigs := []InfraSignature{
		{
			Name:            InfraIstio,
			IndicatorCRDs:   []string{testIstioVSGVR, testPromGVR},
			IndicatorLabels: map[string]string{testIstioLabelK: testIstioLabelV},
		},
	}

	require.NotPanics(t, func() {
		got := Detect(stores, sigs)
		require.Len(t, got, 1)
		assert.Equal(t, InfraIstio, got[0].Name)
		assert.Equal(t, []string{testIstioVSGVR}, got[0].MatchedCRDs)
		assert.True(t, got[0].MatchedLabels)
	})

	// Typed-nil CRD and Namespace stores must not panic either.
	assert.NotPanics(t, func() {
		got := Detect(map[string]cache.Store{
			CRDDefinitionsStoreKey: typedNilStore,
			NamespacesStoreKey:     typedNilStore,
		}, DefaultSignatures())
		assert.Empty(t, got)
	})
}
