package model

import (
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// A Service in an IPv6 (or dual-stack, IPv6-primary) cluster has an IPv6
// ClusterIP. The published URL must bracket the literal (RFC 3986): without the
// brackets the port cannot be told apart from the last address group, and
// url.ParseRequestURI rejects the URL, so the Service is published with no URL.
func TestParseListServiceIPv6ClusterIPURL(t *testing.T) {
	obj := unstructured.Unstructured{Object: map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testServiceKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      testAppLabel,
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyUID:       "svc-uid-2",
		},
		k8sKeySpec: map[string]interface{}{
			k8sKeyType:      k8sServiceTypeClusterIP,
			k8sKeyClusterIP: "fd00::10",
			k8sKeyPorts: []interface{}{
				map[string]interface{}{k8sKeyName: k8sPortNameHTTP, k8sKeyPort: int64(80), k8sKeyProtocol: k8sKeyProtocolTCP},
			},
		},
	}}

	kr := ParseList(obj, broker.Add, testClusterID)

	caps, ok := kr.ComponentMetadata["capabilities"].(map[string]interface{})
	if !ok {
		t.Fatalf("ComponentMetadata has no capabilities map: %#v", kr.ComponentMetadata)
	}
	urls, ok := caps["urls"].([]string)
	if !ok {
		t.Fatalf("capabilities.urls has type %T, want []string", caps["urls"])
	}
	want := "http://[fd00::10]:80"
	if len(urls) != 1 || urls[0] != want {
		t.Fatalf("capabilities.urls = %q, want [%q]", urls, want)
	}
}

func TestExternalURLsMissing(t *testing.T) {
	service := func(apiVersion, ip string) *unstructured.Unstructured {
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&v1.Service{
			TypeMeta: metav1.TypeMeta{APIVersion: apiVersion, Kind: "Service"},
			Spec:     v1.ServiceSpec{Ports: []v1.ServicePort{{Port: 80}, {Port: 53, Protocol: v1.ProtocolUDP}}},
			Status:   v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: ip}}}},
		})
		require.NoError(t, err)
		return &unstructured.Unstructured{Object: obj}
	}
	const external = "http://203.0.113.10:80"

	assert.True(t, ExternalURLsMissing(service("v1", "203.0.113.10"), nil))
	assert.False(t, ExternalURLsMissing(service("v1", "203.0.113.10"), []string{external}), "only TCP ports count")
	assert.False(t, ExternalURLsMissing(service("v1", ""), nil), "no address yet")
	assert.False(t, ExternalURLsMissing(service("serving.knative.dev/v1", "203.0.113.10"), nil), "not a core Service")
	assert.False(t, ExternalURLsMissing(nil, nil))
}
