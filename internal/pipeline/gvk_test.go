package pipeline

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	internalconfig "github.com/meshery/meshsync/internal/config"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	fakerest "k8s.io/client-go/rest/fake"
)

const (
	testKindConfigMap      = "ConfigMap"
	testKindSecret         = "Secret"
	testKindReplicaSet     = "ReplicaSet"
	testKindService        = "Service"
	testConfigMapsPipeline = "configmaps.v1."
	testServicesPipeline   = "services.v1."
	testConfigMapsResource = "configmaps"
	testWidgetsResource    = "widgets"
	testBatchGroup         = "batch"
	testAppsGroup          = "apps"
	testStorageGroup       = "storage.k8s.io"
	testRBACGroup          = "rbac.authorization.k8s.io"
	testDefaultNamespace   = "default"
	testKeyNamespace       = "namespace"
	testKeyUID             = "uid"
	testKeyResourceVersion = "resourceVersion"
	testKeySpec            = "spec"
	testReplicaSetName     = "web-abc"
)

type gvrExpectation struct {
	pipelineName string
	want         schema.GroupVersionKind
}

func builtInGVRExpectations() []gvrExpectation {
	return []gvrExpectation{
		{testConfigMapsPipeline, schema.GroupVersionKind{Group: "", Version: "v1", Kind: testKindConfigMap}},
		{"secrets.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: testKindSecret}},
		{"namespaces.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"}},
		{"nodes.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Node"}},
		{testPodsPipelineName, schema.GroupVersionKind{Group: "", Version: "v1", Kind: testKindPod}},
		{testServicesPipeline, schema.GroupVersionKind{Group: "", Version: "v1", Kind: testKindService}},
		{"persistentvolumes.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "PersistentVolume"}},
		{"persistentvolumeclaims.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "PersistentVolumeClaim"}},
		{"endpoints.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Endpoints"}},
		{"replicationcontrollers.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ReplicationController"}},
		{"serviceaccounts.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ServiceAccount"}},
		{"limitranges.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "LimitRange"}},
		{"resourcequotas.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ResourceQuota"}},
		{"componentstatuses.v1.", schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ComponentStatus"}},
		{"replicasets.v1.apps", schema.GroupVersionKind{Group: testAppsGroup, Version: "v1", Kind: testKindReplicaSet}},
		{"deployments.v1.apps", schema.GroupVersionKind{Group: testAppsGroup, Version: "v1", Kind: "Deployment"}},
		{"statefulsets.v1.apps", schema.GroupVersionKind{Group: testAppsGroup, Version: "v1", Kind: "StatefulSet"}},
		{"daemonsets.v1.apps", schema.GroupVersionKind{Group: testAppsGroup, Version: "v1", Kind: "DaemonSet"}},
		{"controllerrevisions.v1.apps", schema.GroupVersionKind{Group: testAppsGroup, Version: "v1", Kind: "ControllerRevision"}},
		{"ingresses.v1.networking.k8s.io", schema.GroupVersionKind{Group: networkingAPIGroup, Version: "v1", Kind: "Ingress"}},
		{"ingressclass.v1.networking.k8s.io", schema.GroupVersionKind{Group: networkingAPIGroup, Version: "v1", Kind: "IngressClass"}},
		{"ingressclasses.v1.networking.k8s.io", schema.GroupVersionKind{Group: networkingAPIGroup, Version: "v1", Kind: "IngressClass"}},
		{"networkpolicies.v1.networking.k8s.io", schema.GroupVersionKind{Group: networkingAPIGroup, Version: "v1", Kind: "NetworkPolicy"}},
		{"endpointslices.v1.discovery.k8s.io", schema.GroupVersionKind{Group: "discovery.k8s.io", Version: "v1", Kind: "EndpointSlice"}},
		{"cronjobs.v1.batch", schema.GroupVersionKind{Group: testBatchGroup, Version: "v1", Kind: "CronJob"}},
		{"job.v1.batch", schema.GroupVersionKind{Group: testBatchGroup, Version: "v1", Kind: "Job"}},
		{"jobs.v1.batch", schema.GroupVersionKind{Group: testBatchGroup, Version: "v1", Kind: "Job"}},
		{"storageclasses.v1.storage.k8s.io", schema.GroupVersionKind{Group: testStorageGroup, Version: "v1", Kind: "StorageClass"}},
		{"volumeattachments.v1.storage.k8s.io", schema.GroupVersionKind{Group: testStorageGroup, Version: "v1", Kind: "VolumeAttachment"}},
		{"csistoragecapacities.v1.storage.k8s.io", schema.GroupVersionKind{Group: testStorageGroup, Version: "v1", Kind: "CSIStorageCapacity"}},
		{"clusterroles.v1.rbac.authorization.k8s.io", schema.GroupVersionKind{Group: testRBACGroup, Version: "v1", Kind: "ClusterRole"}},
		{"clusterrolebindings.v1.rbac.authorization.k8s.io", schema.GroupVersionKind{Group: testRBACGroup, Version: "v1", Kind: "ClusterRoleBinding"}},
		{"roles.v1.rbac.authorization.k8s.io", schema.GroupVersionKind{Group: testRBACGroup, Version: "v1", Kind: "Role"}},
		{"rolebindings.v1.rbac.authorization.k8s.io", schema.GroupVersionKind{Group: testRBACGroup, Version: "v1", Kind: "RoleBinding"}},
		{"event.v1.events.k8s.io", schema.GroupVersionKind{Group: "events.k8s.io", Version: "v1", Kind: "Event"}},
		{"events.v1.events.k8s.io", schema.GroupVersionKind{Group: "events.k8s.io", Version: "v1", Kind: "Event"}},
		{"horizontalpodautoscalers.v2.autoscaling", schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"}},
		{"poddisruptionbudgets.v1.policy", schema.GroupVersionKind{Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"}},
		{"priorityclasses.v1.scheduling.k8s.io", schema.GroupVersionKind{Group: "scheduling.k8s.io", Version: "v1", Kind: "PriorityClass"}},
		{"runtimeclasses.v1.node.k8s.io", schema.GroupVersionKind{Group: "node.k8s.io", Version: "v1", Kind: "RuntimeClass"}},
		{"leases.v1.coordination.k8s.io", schema.GroupVersionKind{Group: "coordination.k8s.io", Version: "v1", Kind: "Lease"}},
		{"apiservices.v1.apiregistration.k8s.io", schema.GroupVersionKind{Group: "apiregistration.k8s.io", Version: "v1", Kind: "APIService"}},
		{"customresourcedefinitions.v1.apiextensions.k8s.io", schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}},
	}
}

func TestDefaultKindResolver_BuiltInResources(t *testing.T) {
	resolve := DefaultKindResolver()

	for _, tc := range builtInGVRExpectations() {
		gvr, _ := schema.ParseResourceArg(tc.pipelineName)
		if gvr == nil {
			t.Fatalf("ParseResourceArg(%q) returned nil", tc.pipelineName)
		}
		got, ok := resolve(*gvr)
		if !ok || got != tc.want {
			t.Errorf("DefaultKindResolver(%s) = (%v, %v), want (%v, true)", tc.pipelineName, got, ok, tc.want)
		}
	}

	assertLocalMeshsyncBuiltInsResolve(t, resolve)

	if _, ok := resolve(schema.GroupVersionResource{Group: testPipelineGroup, Version: "v1", Resource: testWidgetsResource}); ok {
		t.Error("expected ok=false for unknown custom resource GVR")
	}
}

func assertLocalMeshsyncBuiltInsResolve(t *testing.T, resolve KindResolver) {
	t.Helper()
	localCfg, err := internalconfig.GetMeshsyncCRDConfigsLocal()
	if err != nil {
		t.Fatalf("GetMeshsyncCRDConfigsLocal: %v", err)
	}
	for _, pipelines := range localCfg.Pipelines {
		for _, p := range pipelines {
			if !internalconfig.Pipelines[internalconfig.GlobalResourceKey].Contains(p.Name) &&
				!internalconfig.Pipelines[internalconfig.LocalResourceKey].Contains(p.Name) {
				continue
			}
			gvr, _ := schema.ParseResourceArg(p.Name)
			if gvr == nil {
				t.Fatalf("ParseResourceArg(%q) returned nil", p.Name)
			}
			if _, ok := resolve(*gvr); !ok {
				t.Errorf("built-in LocalMeshsyncConfig resource %q did not resolve via DefaultKindResolver", p.Name)
			}
		}
	}
}

func newFakeDiscoveryRESTClient(hits *atomic.Int32, failNext *atomic.Bool) *fakerest.RESTClient {
	return &fakerest.RESTClient{
		NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
		Client: fakerest.CreateHTTPClient(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			header := http.Header{"Content-Type": []string{"application/json"}}
			if failNext.Load() {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     header,
					Body:       io.NopCloser(bytes.NewBufferString(`{"kind":"Status","apiVersion":"v1","status":"Failure","code":500}`)),
				}, nil
			}
			if req.URL.Path == "/apis/"+testPipelineGroup+"/v1" {
				payload, _ := json.Marshal(metav1.APIResourceList{
					TypeMeta:     metav1.TypeMeta{APIVersion: "v1", Kind: "APIResourceList"},
					GroupVersion: testPipelineGroup + "/v1",
					APIResources: []metav1.APIResource{
						{Name: testWidgetsResource, SingularName: "widget", Kind: testKindWidget},
						{Name: testWidgetsResource + "/status", Kind: testKindWidget},
					},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     header,
					Body:       io.NopCloser(bytes.NewReader(payload)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     header,
				Body:       io.NopCloser(bytes.NewBufferString(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)),
			}, nil
		}),
	}
}

func TestNewDiscoveryKindResolver_FallbackAndCaching(t *testing.T) {
	var hits atomic.Int32
	var failNext atomic.Bool
	resolve := NewDiscoveryKindResolver(newFakeDiscoveryRESTClient(&hits, &failNext))

	// Built-in ConfigMap resolves without touching the REST client.
	assertResolvedGVK(t, resolve, schema.GroupVersionResource{Version: "v1", Resource: testConfigMapsResource}, schema.GroupVersionKind{Version: "v1", Kind: testKindConfigMap})
	assertHitCount(t, &hits, 0)

	// Transient 500 must not poison the cache; retry succeeds and caches plural + singular.
	failNext.Store(true)
	widgetGVR := schema.GroupVersionResource{Group: testPipelineGroup, Version: "v1", Resource: testWidgetsResource}
	assertUnresolvedGVR(t, resolve, widgetGVR)
	failNext.Store(false)

	wantWidget := schema.GroupVersionKind{Group: testPipelineGroup, Version: "v1", Kind: testKindWidget}
	assertResolvedGVK(t, resolve, widgetGVR, wantWidget)
	assertResolvedGVK(t, resolve, schema.GroupVersionResource{Group: testPipelineGroup, Version: "v1", Resource: "widget"}, wantWidget)
	assertUnresolvedGVR(t, resolve, schema.GroupVersionResource{Group: testPipelineGroup, Version: "v1", Resource: testWidgetsResource + "/status"})
	assertHitCount(t, &hits, 2)

	// 404 NotFound is not cached: a GroupVersion that is not served yet must be
	// looked up again, so it resolves on a later resync once it is served.
	missingGVR := schema.GroupVersionResource{Group: "missing.io", Version: "v1", Resource: "things"}
	assertUnresolvedGVR(t, resolve, missingGVR)
	assertUnresolvedGVR(t, resolve, missingGVR)
	assertHitCount(t, &hits, 4)

	// Nil REST client falls back cleanly to DefaultKindResolver.
	assertResolvedGVK(t, NewDiscoveryKindResolver(nil), schema.GroupVersionResource{Version: "v1", Resource: "secrets"}, schema.GroupVersionKind{Version: "v1", Kind: testKindSecret})
}

func assertResolvedGVK(t *testing.T, resolve KindResolver, gvr schema.GroupVersionResource, want schema.GroupVersionKind) {
	t.Helper()
	got, ok := resolve(gvr)
	if !ok || got != want {
		t.Fatalf("resolve(%v) = (%v, %v), want (%v, true)", gvr, got, ok, want)
	}
}

func assertUnresolvedGVR(t *testing.T, resolve KindResolver, gvr schema.GroupVersionResource) {
	t.Helper()
	if got, ok := resolve(gvr); ok {
		t.Fatalf("resolve(%v) = (%v, true), want ok=false", gvr, got)
	}
}

func assertHitCount(t *testing.T, hits *atomic.Int32, want int32) {
	t.Helper()
	if got := hits.Load(); got != want {
		t.Fatalf("HTTP hit count = %d, want %d", got, want)
	}
}
