package pipeline

import (
	"fmt"
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

const (
	testPodsPipelineName = "pods.v1."
	k8sKeyAPIVersion     = "apiVersion"
	k8sKeyKind           = "kind"
	k8sKeyMetadata       = "metadata"
	k8sKeyName           = "name"
	testKindPod          = "Pod"
)

// recordingWriter is a test double for output.Writer that records every
// resource handed to it, so tests can assert what the delete handler published.
type recordingWriter struct {
	written []model.KubernetesResource
	events  []broker.EventType
}

func (w *recordingWriter) Write(obj model.KubernetesResource, evtype broker.EventType, _ internalconfig.PipelineConfig) error {
	w.written = append(w.written, obj)
	w.events = append(w.events, evtype)
	return nil
}

// newTestRegisterInformer builds a RegisterInformer wired to a recordingWriter
// with the DELETE event enabled - the minimum needed to drive DeleteFunc end to
// end. The logger uses zero-value Options, which defaults to logrus PanicLevel
// and therefore stays silent during the test.
func newTestRegisterInformer(t *testing.T) (*RegisterInformer, *recordingWriter) {
	t.Helper()

	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	writer := &recordingWriter{}
	ri := &RegisterInformer{
		log:  log,
		emit: discovery.WriterEmitFunc(writer),
		config: internalconfig.PipelineConfig{
			Name:   testPodsPipelineName,
			Events: []string{string(broker.Delete)},
		},
		clusterID: "test-cluster",
	}
	return ri, writer
}

func newUnstructuredPod(name, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       testKindPod,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:  name,
				"namespace": namespace,
			},
		},
	}
}

// newUpdateTestRegisterInformer mirrors newTestRegisterInformer but enables the
// UPDATE event so UpdateFunc actually reaches the writer.
func newUpdateTestRegisterInformer(t *testing.T) (*RegisterInformer, *recordingWriter) {
	t.Helper()

	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	writer := &recordingWriter{}
	ri := &RegisterInformer{
		log:  log,
		emit: discovery.WriterEmitFunc(writer),
		config: internalconfig.PipelineConfig{
			Name:   testPodsPipelineName,
			Events: []string{string(broker.Update)},
		},
		clusterID: "test-cluster",
	}
	return ri, writer
}

func newUnstructuredPodWithRV(name, namespace, resourceVersion string) *unstructured.Unstructured {
	pod := newUnstructuredPod(name, namespace)
	pod.SetResourceVersion(resourceVersion)
	return pod
}

// TestUpdateFunc_SuppressesEqualResourceVersion verifies that a resync-style
// UPDATE, where the resourceVersion is unchanged, is treated as a no-op and
// nothing is published.
func TestUpdateFunc_SuppressesEqualResourceVersion(t *testing.T) {
	ri, writer := newUpdateTestRegisterInformer(t)
	handlers := ri.GetEventHandlers()

	old := newUnstructuredPodWithRV("pod", metav1.NamespaceDefault, "12345")
	updated := newUnstructuredPodWithRV("pod", metav1.NamespaceDefault, "12345")

	handlers.UpdateFunc(old, updated)

	assert.Empty(t, writer.written, "an unchanged resourceVersion must not publish an UPDATE")
}

// TestUpdateFunc_PublishesChangedResourceVersion verifies that a real change,
// where the resourceVersion differs, is published.
func TestUpdateFunc_PublishesChangedResourceVersion(t *testing.T) {
	ri, writer := newUpdateTestRegisterInformer(t)
	handlers := ri.GetEventHandlers()

	old := newUnstructuredPodWithRV("pod", metav1.NamespaceDefault, "12345")
	updated := newUnstructuredPodWithRV("pod", metav1.NamespaceDefault, "12346")

	handlers.UpdateFunc(old, updated)

	require.Len(t, writer.written, 1, "a changed resourceVersion must publish exactly one UPDATE")
	assert.Equal(t, broker.Update, writer.events[0])
}

// TestUpdateFunc_OpaqueResourceVersion is the regression test for treating
// resourceVersion as an opaque string. A numeric parse would map both of these
// non-numeric versions to 0, wrongly suppressing a genuine change; comparing the
// raw strings publishes the update as it must.
func TestUpdateFunc_OpaqueResourceVersion(t *testing.T) {
	ri, writer := newUpdateTestRegisterInformer(t)
	handlers := ri.GetEventHandlers()

	old := newUnstructuredPodWithRV("pod", metav1.NamespaceDefault, "W/abc")
	updated := newUnstructuredPodWithRV("pod", metav1.NamespaceDefault, "W/def")

	handlers.UpdateFunc(old, updated)

	require.Len(t, writer.written, 1, "differing opaque resourceVersions must publish an UPDATE")
	assert.Equal(t, broker.Update, writer.events[0])
}

// TestDeleteFunc_Tombstone is the regression test for the panic that occurred
// when the informer delivered a cache.DeletedFinalStateUnknown tombstone - the
// exact stale-delete case that happens after a watch gap/resync. The handler
// must unwrap the tombstone and publish the wrapped object rather than panicking
// on an unchecked type assertion.
func TestDeleteFunc_Tombstone(t *testing.T) {
	ri, writer := newTestRegisterInformer(t)
	handlers := ri.GetEventHandlers()

	tombstone := cache.DeletedFinalStateUnknown{
		Key: "default/tombstoned-pod",
		Obj: newUnstructuredPod("tombstoned-pod", metav1.NamespaceDefault),
	}

	assert.NotPanics(t, func() {
		handlers.DeleteFunc(tombstone)
	}, "DeleteFunc must not panic on a cache.DeletedFinalStateUnknown tombstone")

	require.Len(t, writer.written, 1, "the wrapped object should be published exactly once")
	assert.Equal(t, broker.Delete, writer.events[0])
	assert.Equal(t, testKindPod, writer.written[0].Kind)
	assert.Equal(t, "test-cluster", writer.written[0].ClusterID)
	require.NotNil(t, writer.written[0].KubernetesResourceMeta)
	assert.Equal(t, "tombstoned-pod", writer.written[0].KubernetesResourceMeta.Name)
}

// TestDeleteFunc_Unstructured covers the ordinary path where the informer
// delivers the object directly as *unstructured.Unstructured.
func TestDeleteFunc_Unstructured(t *testing.T) {
	ri, writer := newTestRegisterInformer(t)
	handlers := ri.GetEventHandlers()

	assert.NotPanics(t, func() {
		handlers.DeleteFunc(newUnstructuredPod("live-pod", "kube-system"))
	})

	require.Len(t, writer.written, 1)
	assert.Equal(t, broker.Delete, writer.events[0])
	require.NotNil(t, writer.written[0].KubernetesResourceMeta)
	assert.Equal(t, "live-pod", writer.written[0].KubernetesResourceMeta.Name)
}

// TestDeleteFunc_UnexpectedType ensures the handler degrades gracefully - it
// must neither panic nor publish anything - when it receives neither an
// *unstructured.Unstructured nor a tombstone wrapping one.
func TestDeleteFunc_UnexpectedType(t *testing.T) {
	cases := []struct {
		name string
		obj  interface{}
	}{
		{name: "raw unexpected type", obj: "not-an-object"},
		{name: "tombstone wrapping unexpected type", obj: cache.DeletedFinalStateUnknown{Key: "x", Obj: "not-an-object"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ri, writer := newTestRegisterInformer(t)
			handlers := ri.GetEventHandlers()

			assert.NotPanics(t, func() {
				handlers.DeleteFunc(tc.obj)
			})
			assert.Empty(t, writer.written, "nothing should be published for an unhandled object type")
		})
	}
}

// TestPublishItemWritesUnchangedPayload guards the Discoverer refactor:
// publishItem now goes through an EmitFunc, and the writer must still receive
// exactly what model.ParseList produces, as it did when publishItem called the
// output writer directly.
func TestPublishItemWritesUnchangedPayload(t *testing.T) {
	ri, writer := newTestRegisterInformer(t)
	ri.config.Events = []string{string(broker.Add)}
	pod := newUnstructuredPod("web", metav1.NamespaceDefault)

	require.NoError(t, ri.publishItem(pod, broker.Add, ri.config))

	require.Len(t, writer.written, 1)
	assert.Equal(t, model.ParseList(*pod, broker.Add, "test-cluster"), writer.written[0])
	assert.Equal(t, []broker.EventType{broker.Add}, writer.events)
}

// TestPublishItem_NamespaceFilterBeforeConversion verifies that with output
// namespace filtering on, an object in an excluded namespace is dropped and
// never emitted, while an object in an allowed namespace is still converted and
// emitted exactly as model.ParseList produces it.
func TestPublishItem_NamespaceFilterBeforeConversion(t *testing.T) {
	ri, writer := newTestRegisterInformer(t)
	ri.config.Events = []string{string(broker.Add)}
	ri.outputFiltration = internalconfig.NewOutputFiltrationContainer(
		internalconfig.NewOutputNamespaceSet(metav1.NamespaceDefault),
		nil,
	)

	filtered := newRealisticUnstructuredPod("sys", "kube-system", 1)
	allowed := newRealisticUnstructuredPod("web", metav1.NamespaceDefault, 2)

	require.NoError(t, ri.publishItem(filtered, broker.Add, ri.config))
	assert.Empty(t, writer.written, "an object in a filtered-out namespace must not be emitted")

	require.NoError(t, ri.publishItem(allowed, broker.Add, ri.config))
	require.Len(t, writer.written, 1, "an object in an allowed namespace must be emitted once")
	assert.Equal(t, model.ParseList(*allowed, broker.Add, "test-cluster"), writer.written[0])
	assert.Equal(t, []broker.EventType{broker.Add}, writer.events)

	// A dropped object must not pay for conversion. model.ParseList allocates
	// hundreds of times for this Pod; the skip path allocates only for the
	// (disabled) debug log arguments, so a small bound catches a regression
	// where conversion runs before the namespace filter again.
	allocs := testing.AllocsPerRun(100, func() {
		_ = ri.publishItem(filtered, broker.Add, ri.config)
	})
	assert.LessOrEqual(t, allocs, float64(50), "filtered objects must be dropped before model.ParseList")
	assert.Len(t, writer.written, 1, "filtered objects must never reach the writer")
}

// TestEventHandlers_NamespaceFilterEdgeCases pins the end-to-end filtering
// behavior of the informer callbacks around the filter-before-conversion
// ordering in publishItem, so the reorder cannot silently change what is
// emitted for any event type or object shape.
func TestEventHandlers_NamespaceFilterEdgeCases(t *testing.T) {
	clusterScoped := &unstructured.Unstructured{Object: map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       "Node",
		k8sKeyMetadata:   map[string]interface{}{k8sKeyName: "node-1"},
	}}
	malformedMeta := &unstructured.Unstructured{Object: map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testKindPod,
		k8sKeyMetadata:   "not-a-map",
	}}
	nilObjectMap := &unstructured.Unstructured{}

	cases := []struct {
		name       string
		namespaces []string // nil: no -outputNamespaces filter configured
		fire       func(cache.ResourceEventHandlerFuncs)
		wantEvents []broker.EventType
	}{
		{
			name:       "no filter: namespaced object is emitted",
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(newUnstructuredPod("p", "kube-system")) },
			wantEvents: []broker.EventType{broker.Add},
		},
		{
			name:       "no filter: cluster-scoped object is emitted",
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(clusterScoped) },
			wantEvents: []broker.EventType{broker.Add},
		},
		{
			name:       "filter: ADD in allowed namespace is emitted",
			namespaces: []string{metav1.NamespaceDefault},
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(newUnstructuredPod("p", metav1.NamespaceDefault)) },
			wantEvents: []broker.EventType{broker.Add},
		},
		{
			name:       "filter: ADD in other namespace is dropped",
			namespaces: []string{metav1.NamespaceDefault},
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(newUnstructuredPod("p", "kube-system")) },
		},
		{
			name:       "filter: namespace match is exact (case-sensitive)",
			namespaces: []string{metav1.NamespaceDefault},
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(newUnstructuredPod("p", "Default")) },
		},
		{
			name:       "filter: UPDATE in other namespace is dropped",
			namespaces: []string{metav1.NamespaceDefault},
			fire: func(h cache.ResourceEventHandlerFuncs) {
				h.UpdateFunc(newUnstructuredPodWithRV("p", "kube-system", "1"), newUnstructuredPodWithRV("p", "kube-system", "2"))
			},
		},
		{
			name:       "filter: UPDATE in allowed namespace is emitted",
			namespaces: []string{metav1.NamespaceDefault},
			fire: func(h cache.ResourceEventHandlerFuncs) {
				h.UpdateFunc(newUnstructuredPodWithRV("p", metav1.NamespaceDefault, "1"), newUnstructuredPodWithRV("p", metav1.NamespaceDefault, "2"))
			},
			wantEvents: []broker.EventType{broker.Update},
		},
		{
			name:       "filter: DELETE in other namespace is dropped",
			namespaces: []string{metav1.NamespaceDefault},
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.DeleteFunc(newUnstructuredPod("p", "kube-system")) },
		},
		{
			name:       "filter: DELETE tombstone in other namespace is dropped",
			namespaces: []string{metav1.NamespaceDefault},
			fire: func(h cache.ResourceEventHandlerFuncs) {
				h.DeleteFunc(cache.DeletedFinalStateUnknown{Key: "kube-system/p", Obj: newUnstructuredPod("p", "kube-system")})
			},
		},
		{
			name:       "filter: DELETE tombstone in allowed namespace is emitted",
			namespaces: []string{metav1.NamespaceDefault},
			fire: func(h cache.ResourceEventHandlerFuncs) {
				h.DeleteFunc(cache.DeletedFinalStateUnknown{Key: "default/p", Obj: newUnstructuredPod("p", metav1.NamespaceDefault)})
			},
			wantEvents: []broker.EventType{broker.Delete},
		},
		{
			// Existing behavior, unchanged by the reorder: cluster-scoped objects
			// have an empty namespace, which a non-empty namespace filter rejects.
			name:       "filter: cluster-scoped object is dropped",
			namespaces: []string{metav1.NamespaceDefault},
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(clusterScoped) },
		},
		{
			name:       "filter: malformed metadata is dropped without panicking",
			namespaces: []string{metav1.NamespaceDefault},
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(malformedMeta) },
		},
		{
			name:       "filter: nil Object map is dropped without panicking",
			namespaces: []string{metav1.NamespaceDefault},
			fire:       func(h cache.ResourceEventHandlerFuncs) { h.AddFunc(nilObjectMap) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ri, writer := newTestRegisterInformer(t)
			ri.config.Events = []string{string(broker.Add), string(broker.Update), string(broker.Delete)}
			if tc.namespaces != nil {
				ri.outputFiltration = internalconfig.NewOutputFiltrationContainer(
					internalconfig.NewOutputNamespaceSet(tc.namespaces...),
					nil,
				)
			}

			assert.NotPanics(t, func() { tc.fire(ri.GetEventHandlers()) })
			assert.Equal(t, tc.wantEvents, writer.events)
		})
	}
}

// newRealisticUnstructuredPod builds a Pod shaped like what a live cluster
// returns: labels, annotations (including a kubectl last-applied-configuration),
// managedFields, spec and status. Benchmarks use it so the cost of conversion
// reflects real objects rather than a near-empty map.
func newRealisticUnstructuredPod(name, namespace string, idx int) *unstructured.Unstructured {
	const (
		k8sKeyStatus             = "status"
		k8sKeyType               = "type"
		k8sKeyLastTransitionTime = "lastTransitionTime"
		testWorkloadName         = "web"
		testPodCreatedAt         = "2026-01-01T00:00:00Z"
		testPodReadyAt           = "2026-01-01T00:00:05Z"
		testConditionTrue        = "True"
	)

	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "v1",
			k8sKeyKind:       testKindPod,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:          name,
				"namespace":         namespace,
				"uid":               fmt.Sprintf("00000000-0000-0000-0000-%012d", idx),
				"resourceVersion":   fmt.Sprintf("%d", 100000+idx),
				"creationTimestamp": testPodCreatedAt,
				"labels": map[string]interface{}{
					"app":                          testWorkloadName,
					"app.kubernetes.io/name":       testWorkloadName,
					"app.kubernetes.io/managed-by": "helm",
					"pod-template-hash":            "5d78c9869d",
				},
				"annotations": map[string]interface{}{
					"kubectl.kubernetes.io/last-applied-configuration": `{"apiVersion":"v1","kind":"Pod","metadata":{"labels":{"app":"web"},"name":"web","namespace":"default"},"spec":{"containers":[{"image":"nginx:1.27","name":"web","ports":[{"containerPort":80}]}]}}`,
					"prometheus.io/scrape":                             "true",
				},
				"ownerReferences": []interface{}{
					map[string]interface{}{
						k8sKeyAPIVersion: "apps/v1", k8sKeyKind: "ReplicaSet", k8sKeyName: "web-5d78c9869d",
						"uid": "11111111-1111-1111-1111-111111111111", "controller": true, "blockOwnerDeletion": true,
					},
				},
				"managedFields": []interface{}{
					map[string]interface{}{
						"manager": "kube-controller-manager", "operation": "Update", k8sKeyAPIVersion: "v1",
						"time": testPodCreatedAt, "fieldsType": "FieldsV1",
						"fieldsV1": map[string]interface{}{
							"f:metadata": map[string]interface{}{"f:labels": map[string]interface{}{".": map[string]interface{}{}, "f:app": map[string]interface{}{}}},
							"f:spec":     map[string]interface{}{"f:containers": map[string]interface{}{`k:{"name":"web"}`: map[string]interface{}{".": map[string]interface{}{}, "f:image": map[string]interface{}{}}}},
						},
					},
					map[string]interface{}{
						"manager": "kubelet", "operation": "Update", k8sKeyAPIVersion: "v1", "subresource": "status",
						"time": testPodReadyAt, "fieldsType": "FieldsV1",
						"fieldsV1": map[string]interface{}{
							"f:status": map[string]interface{}{"f:conditions": map[string]interface{}{}, "f:podIP": map[string]interface{}{}, "f:phase": map[string]interface{}{}},
						},
					},
				},
			},
			"spec": map[string]interface{}{
				"nodeName":           "node-1",
				"serviceAccountName": "default",
				"restartPolicy":      "Always",
				"containers": []interface{}{
					map[string]interface{}{
						k8sKeyName: testWorkloadName,
						"image":    "nginx:1.27",
						"ports":    []interface{}{map[string]interface{}{"containerPort": int64(80), "protocol": "TCP"}},
						"resources": map[string]interface{}{
							"limits":   map[string]interface{}{"cpu": "500m", "memory": "256Mi"},
							"requests": map[string]interface{}{"cpu": "100m", "memory": "128Mi"},
						},
						"env": []interface{}{
							map[string]interface{}{k8sKeyName: "ENV", "value": "production"},
							map[string]interface{}{k8sKeyName: "LOG_LEVEL", "value": "info"},
						},
					},
				},
			},
			k8sKeyStatus: map[string]interface{}{
				"phase":  "Running",
				"podIP":  "10.0.0.12",
				"hostIP": "192.168.1.10",
				"conditions": []interface{}{
					map[string]interface{}{k8sKeyType: "Ready", k8sKeyStatus: testConditionTrue, k8sKeyLastTransitionTime: testPodReadyAt},
					map[string]interface{}{k8sKeyType: "ContainersReady", k8sKeyStatus: testConditionTrue, k8sKeyLastTransitionTime: testPodReadyAt},
					map[string]interface{}{k8sKeyType: "PodScheduled", k8sKeyStatus: testConditionTrue, k8sKeyLastTransitionTime: testPodCreatedAt},
				},
				"containerStatuses": []interface{}{
					map[string]interface{}{k8sKeyName: testWorkloadName, "ready": true, "restartCount": int64(0), "image": "nginx:1.27", "containerID": "containerd://abc123"},
				},
			},
		},
	}
}

// benchmarkPublishItem drives publishItem with ADD events over a fixed pool of
// 1,000 realistic Pods in podNamespace, with output filtering restricted to the
// "default" namespace. emit is a no-op so only publishItem's own cost is measured.
func benchmarkPublishItem(b *testing.B, podNamespace string) {
	b.Helper()

	log, err := logger.New("meshsync-bench", logger.Options{})
	require.NoError(b, err)

	ri := &RegisterInformer{
		log: log,
		emit: func(model.DiscoveredResource, broker.EventType, internalconfig.PipelineConfig) error {
			return nil
		},
		config: internalconfig.PipelineConfig{
			Name:   testPodsPipelineName,
			Events: []string{string(broker.Add)},
		},
		clusterID: "bench-cluster",
		outputFiltration: internalconfig.NewOutputFiltrationContainer(
			internalconfig.NewOutputNamespaceSet(metav1.NamespaceDefault),
			nil,
		),
	}

	const poolSize = 1000
	pods := make([]*unstructured.Unstructured, poolSize)
	for i := range pods {
		pods[i] = newRealisticUnstructuredPod(fmt.Sprintf("web-%d", i), podNamespace, i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := ri.publishItem(pods[i%poolSize], broker.Add, ri.config); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPublishItem_FilteredNamespace measures an ADD event for an object
// whose namespace is excluded by -outputNamespaces, so it is dropped.
func BenchmarkPublishItem_FilteredNamespace(b *testing.B) {
	benchmarkPublishItem(b, "kube-system")
}

// BenchmarkPublishItem_AllowedNamespace is the control: the same object in an
// allowed namespace, which is converted and emitted.
func BenchmarkPublishItem_AllowedNamespace(b *testing.B) {
	benchmarkPublishItem(b, metav1.NamespaceDefault)
}

// TestPublishItemEmitsEnvelope checks the envelope publishItem hands to emit.
func TestPublishItemEmitsEnvelope(t *testing.T) {
	ri, _ := newTestRegisterInformer(t)
	ri.config.Events = []string{string(broker.Add)}
	var got []model.DiscoveredResource
	ri.emit = func(res model.DiscoveredResource, _ broker.EventType, _ internalconfig.PipelineConfig) error {
		got = append(got, res)
		return nil
	}

	require.NoError(t, ri.publishItem(newUnstructuredPod("web", metav1.NamespaceDefault), broker.Add, ri.config))

	require.Len(t, got, 1)
	assert.Equal(t, model.PlatformKubernetes, got[0].Platform)
	assert.Equal(t, "test-cluster", got[0].ScopeID)
	require.NotNil(t, got[0].Kubernetes)
	assert.Equal(t, "test-cluster", got[0].Kubernetes.ClusterID)
}

func TestGetEventHandlers_InvalidAndNilObjectsDoNotPanic(t *testing.T) {
	var typedNil *unstructured.Unstructured
	invalidInputs := []struct {
		name string
		obj  interface{}
	}{
		{name: "untyped nil", obj: nil},
		{name: "typed nil", obj: typedNil},
		{name: "unexpected type", obj: "not-an-unstructured"},
	}

	valid := newUnstructuredPodWithRV("web", metav1.NamespaceDefault, "1")
	const tombstoneKey = "default/web"

	for _, tc := range invalidInputs {
		t.Run("AddFunc/"+tc.name, func(t *testing.T) {
			ri, writer := newTestRegisterInformer(t)
			ri.config.Events = []string{string(broker.Add)}
			handlers := ri.GetEventHandlers()

			require.NotPanics(t, func() {
				handlers.AddFunc(tc.obj)
			})
			assert.Empty(t, writer.written)
		})

		t.Run("UpdateFunc/invalid old/"+tc.name, func(t *testing.T) {
			ri, writer := newUpdateTestRegisterInformer(t)
			handlers := ri.GetEventHandlers()

			require.NotPanics(t, func() {
				handlers.UpdateFunc(tc.obj, valid)
			})
			require.Len(t, writer.written, 1)
			assert.Equal(t, broker.Update, writer.events[0])
		})

		t.Run("UpdateFunc/invalid old and new/"+tc.name, func(t *testing.T) {
			ri, writer := newUpdateTestRegisterInformer(t)
			handlers := ri.GetEventHandlers()

			require.NotPanics(t, func() {
				handlers.UpdateFunc(tc.obj, tc.obj)
			})
			assert.Empty(t, writer.written)
		})

		t.Run("UpdateFunc/invalid new/"+tc.name, func(t *testing.T) {
			ri, writer := newUpdateTestRegisterInformer(t)
			handlers := ri.GetEventHandlers()

			require.NotPanics(t, func() {
				handlers.UpdateFunc(valid, tc.obj)
			})
			assert.Empty(t, writer.written)
		})

		t.Run("DeleteFunc/"+tc.name, func(t *testing.T) {
			ri, writer := newTestRegisterInformer(t)
			handlers := ri.GetEventHandlers()

			require.NotPanics(t, func() {
				handlers.DeleteFunc(tc.obj)
			})
			assert.Empty(t, writer.written)
		})
	}

	t.Run("DeleteFunc/tombstone wrapping typed nil", func(t *testing.T) {
		ri, writer := newTestRegisterInformer(t)
		handlers := ri.GetEventHandlers()

		require.NotPanics(t, func() {
			handlers.DeleteFunc(cache.DeletedFinalStateUnknown{
				Key: tombstoneKey,
				Obj: typedNil,
			})
		})
		assert.Empty(t, writer.written)
	})

	t.Run("DeleteFunc/tombstone wrapping nil", func(t *testing.T) {
		ri, writer := newTestRegisterInformer(t)
		handlers := ri.GetEventHandlers()

		require.NotPanics(t, func() {
			handlers.DeleteFunc(cache.DeletedFinalStateUnknown{
				Key: tombstoneKey,
				Obj: nil,
			})
		})
		assert.Empty(t, writer.written)
	})

	t.Run("DeleteFunc/typed nil tombstone pointer", func(t *testing.T) {
		ri, writer := newTestRegisterInformer(t)
		handlers := ri.GetEventHandlers()
		var nilTombstone *cache.DeletedFinalStateUnknown

		require.NotPanics(t, func() {
			handlers.DeleteFunc(nilTombstone)
		})
		assert.Empty(t, writer.written)
	})

	t.Run("DeleteFunc/pointer tombstone wrapping nil", func(t *testing.T) {
		ri, writer := newTestRegisterInformer(t)
		handlers := ri.GetEventHandlers()

		require.NotPanics(t, func() {
			handlers.DeleteFunc(&cache.DeletedFinalStateUnknown{
				Key: tombstoneKey,
				Obj: nil,
			})
		})
		assert.Empty(t, writer.written)
	})

	t.Run("DeleteFunc/pointer tombstone wrapping valid object", func(t *testing.T) {
		ri, writer := newTestRegisterInformer(t)
		handlers := ri.GetEventHandlers()

		require.NotPanics(t, func() {
			handlers.DeleteFunc(&cache.DeletedFinalStateUnknown{
				Key: tombstoneKey,
				Obj: valid,
			})
		})
		require.Len(t, writer.written, 1)
		assert.Equal(t, broker.Delete, writer.events[0])
	})
}

func TestFilteredDeleteSignalsCleanupWithoutPublishing(t *testing.T) {
	ri, writer := newTestRegisterInformer(t)
	ri.config.Events = []string{string(broker.Add)}
	pod := newUnstructuredPod("web", metav1.NamespaceDefault)
	var cleaned []*unstructured.Unstructured
	ri.onFilteredDelete = func(obj *unstructured.Unstructured) { cleaned = append(cleaned, obj) }
	ri.GetEventHandlers().DeleteFunc(cache.DeletedFinalStateUnknown{Key: "default/web", Obj: pod})
	require.Equal(t, []*unstructured.Unstructured{pod}, cleaned)
	require.Empty(t, writer.written)
}
