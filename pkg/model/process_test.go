package model

import (
	"fmt"
	"net"
	"reflect"
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/utils"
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
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]interface{}{
			"name":      "web",
			"namespace": "default",
			"uid":       "svc-uid-1",
		},
		"spec": map[string]interface{}{
			"type":      "LoadBalancer",
			"clusterIP": "10.96.0.10",
			"ports": []interface{}{
				map[string]interface{}{"name": "http", "port": port, "nodePort": int64(30080), "protocol": "TCP"},
			},
		},
		"status": map[string]interface{}{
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

func TestExtractServiceURLs(t *testing.T) {
	svc := &K8SService{}
	cases := []struct {
		name             string
		endpoint         *utils.Endpoint
		externalVerified bool
		want             []string
	}{
		{
			name:             "nil endpoint returns empty slice",
			endpoint:         nil,
			externalVerified: true,
			want:             []string{},
		},
		{
			name: "externalVerified false drops external and keeps internal",
			endpoint: &utils.Endpoint{
				External: &utils.HostPort{Address: "203.0.113.1", Port: 80},
				Internal: &utils.HostPort{Address: "10.96.0.10", Port: 8080},
			},
			externalVerified: false,
			want:             []string{"http://10.96.0.10:8080"},
		},
		{
			name: "externalVerified true keeps both external and internal",
			endpoint: &utils.Endpoint{
				External: &utils.HostPort{Address: "203.0.113.1", Port: 443},
				Internal: &utils.HostPort{Address: "10.96.0.10", Port: 8080},
			},
			externalVerified: true,
			want:             []string{"https://203.0.113.1:443", "http://10.96.0.10:8080"},
		},
		{
			name: "invalid address or none is skipped",
			endpoint: &utils.Endpoint{
				External: &utils.HostPort{Address: "bad host", Port: 80},
				Internal: &utils.HostPort{Address: "None", Port: 8080},
			},
			externalVerified: true,
			want:             []string{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := svc.extractServiceURLs(tc.endpoint, tc.externalVerified)
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractServiceURLs() = %#v, want %#v", got, tc.want)
			}
		})
	}
}
