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
			k8sKeyName:      testAppLabel,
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

func TestValidateURLNoneSentinelVsHostnameSubstring(t *testing.T) {
	svc := &K8SService{}

	tests := []struct {
		name    string
		address string
		port    int32
		wantURL string
		wantErr bool
	}{
		{
			name:    "headless ClusterIP None is rejected",
			address: "None",
			port:    80,
			wantErr: true,
		},
		{
			name:    "lowercase none with whitespace is rejected",
			address: " none ",
			port:    443,
			wantErr: true,
		},
		{
			name:    "hostname starting with none is accepted",
			address: "none.example.com",
			port:    80,
			wantURL: "http://none.example.com:80",
		},
		{
			name:    "hostname containing none substring is accepted",
			address: "nonessential.internal",
			port:    443,
			wantURL: "https://nonessential.internal:443",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := svc.validateURL(tc.address, tc.port)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("validateURL(%q, %d) = %q, nil; want error", tc.address, tc.port, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateURL(%q, %d) unexpected error: %v", tc.address, tc.port, err)
			}
			if got != tc.wantURL {
				t.Fatalf("validateURL(%q, %d) = %q, want %q", tc.address, tc.port, got, tc.wantURL)
			}
		})
	}
}
