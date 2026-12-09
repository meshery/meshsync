package model

import (
	"fmt"
	"net"
	"testing"

	"github.com/meshery/meshkit/broker"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func serviceURLs(t *testing.T, kr KubernetesResource) []string {
	t.Helper()
	if kr.ComponentMetadata == nil {
		t.Fatalf("ComponentMetadata is nil: Service capabilities were not published")
	}
	caps, ok := kr.ComponentMetadata["capabilities"].(map[string]interface{})
	if !ok {
		t.Fatalf("ComponentMetadata has no capabilities map: %#v", kr.ComponentMetadata)
	}
	if caps["connection"] != true {
		t.Fatalf("capabilities.connection = %#v, want true", caps["connection"])
	}
	urls, ok := caps["urls"].([]string)
	if !ok {
		t.Fatalf("capabilities.urls has type %T, want []string", caps["urls"])
	}
	return urls
}

// closedLocalPort returns a loopback TCP port with nothing listening on it, so
// a dial is refused immediately rather than timing out.
func closedLocalPort(t *testing.T) int64 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return int64(port)
}

// A LoadBalancer Service whose external address is not reachable from the
// MeshSync pod must still be published with its connection capability and its
// in-cluster URL.
func TestParseListServiceUnreachableLoadBalancerKeepsCapabilities(t *testing.T) {
	port := closedLocalPort(t)
	obj := unstructured.Unstructured{Object: map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       "Service",
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "web",
			k8sKeyNamespace: testDefaultNamespace,
			"uid":           "svc-uid-1",
		},
		k8sKeySpec: map[string]interface{}{
			k8sKeyType:  "LoadBalancer",
			"clusterIP": "10.96.0.10",
			"ports": []interface{}{
				map[string]interface{}{k8sKeyName: "http", "port": port, "nodePort": int64(30080), "protocol": "TCP"},
			},
		},
		k8sKeyStatus: map[string]interface{}{
			"loadBalancer": map[string]interface{}{
				"ingress": []interface{}{
					map[string]interface{}{"ip": "127.0.0.1"},
				},
			},
		},
	}}

	kr := ParseList(obj, broker.Add, "cluster-1")

	urls := serviceURLs(t, kr)
	want := fmt.Sprintf("http://10.96.0.10:%d", port)
	wantExternal := fmt.Sprintf("http://127.0.0.1:%d", port)
	found := false
	for _, u := range urls {
		if u == wantExternal {
			t.Fatalf("capabilities.urls = %v, want it to exclude unverified external %q", urls, wantExternal)
		}
		if u == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("capabilities.urls = %v, want it to contain %q", urls, want)
	}
}
