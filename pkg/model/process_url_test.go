package model

import (
	"testing"

	"github.com/meshery/meshkit/broker"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A Service in an IPv6 (or dual-stack, IPv6-primary) cluster has an IPv6
// ClusterIP. The published URL must bracket the literal (RFC 3986): without the
// brackets the port cannot be told apart from the last address group, and
// url.ParseRequestURI rejects the URL, so the Service is published with no URL.
func TestParseListServiceIPv6ClusterIPURL(t *testing.T) {
	obj := unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]interface{}{
			"name":          "web",
			k8sKeyNamespace: "default",
			k8sKeyUID:       "svc-uid-2",
		},
		"spec": map[string]interface{}{
			"type":      "ClusterIP",
			"clusterIP": "fd00::10",
			"ports": []interface{}{
				map[string]interface{}{"name": "http", "port": int64(80), "protocol": "TCP"},
			},
		},
	}}

	kr := ParseList(obj, broker.Add, "cluster-1")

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
