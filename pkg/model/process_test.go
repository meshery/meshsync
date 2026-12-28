package model

import (
	"context"
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	testServiceKind         = "Service"
	testClusterID           = "cluster-1"
	testClusterIP           = "10.96.0.10"
	k8sKeyClusterIP         = "clusterIP"
	k8sKeyPorts             = "ports"
	k8sKeyPort              = "port"
	k8sKeyProtocol          = "protocol"
	k8sKeyProtocolTCP       = "TCP"
	k8sPortNameHTTP         = "http"
	k8sServiceTypeClusterIP = "ClusterIP"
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
		k8sKeyKind:       testServiceKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      testAppLabel,
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyUID:       "svc-uid-1",
		},
		k8sKeySpec: map[string]interface{}{
			k8sKeyType:      "LoadBalancer",
			k8sKeyClusterIP: testClusterIP,
			k8sKeyPorts: []interface{}{
				map[string]interface{}{k8sKeyName: k8sPortNameHTTP, k8sKeyPort: port, "nodePort": int64(30080), k8sKeyProtocol: k8sKeyProtocolTCP},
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

	kr := ParseList(obj, broker.Add, testClusterID)

	urls := serviceURLs(t, kr)
	want := fmt.Sprintf("http://%s:%d", testClusterIP, port)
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
		{
			name:    "empty host is rejected",
			address: "",
			port:    80,
			wantErr: true,
		},
		{
			name:    "whitespace host is rejected",
			address: "   ",
			port:    80,
			wantErr: true,
		},
		{
			name:    "zero port is rejected",
			address: testClusterIP,
			port:    0,
			wantErr: true,
		},
		{
			name:    "negative port is rejected",
			address: testClusterIP,
			port:    -1,
			wantErr: true,
		},
		{
			name:    "port above 65535 is rejected",
			address: testClusterIP,
			port:    65536,
			wantErr: true,
		},
		{
			name:    "padded host is trimmed",
			address: " " + testClusterIP + " ",
			port:    8080,
			wantURL: "http://" + testClusterIP + ":8080",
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

func TestParseListNonCoreServiceCRDIsNotProcessedAsCoreService(t *testing.T) {
	obj := unstructured.Unstructured{Object: map[string]interface{}{
		k8sKeyAPIVersion: "serving.knative.dev/v1",
		k8sKeyKind:       testServiceKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "hello-knative",
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyUID:       "ksvc-uid-1",
		},
		k8sKeySpec: map[string]interface{}{
			"template": map[string]interface{}{},
		},
	}}

	kr := ParseList(obj, broker.Add, testClusterID)
	if kr.ComponentMetadata != nil {
		t.Fatalf("ComponentMetadata = %#v, want nil for non-core Service CRD", kr.ComponentMetadata)
	}
}

func TestParseListServiceEdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		spec     map[string]interface{}
		wantURLs []string
	}{
		{
			name: "NodePort does not synthesize localhost external URL",
			spec: map[string]interface{}{
				k8sKeyType:      "NodePort",
				k8sKeyClusterIP: "10.96.0.20",
				k8sKeyPorts: []interface{}{
					map[string]interface{}{k8sKeyName: k8sPortNameHTTP, k8sKeyPort: int64(80), "nodePort": int64(30080), k8sKeyProtocol: k8sKeyProtocolTCP},
				},
			},
			wantURLs: []string{"http://10.96.0.20:80"},
		},
		{
			name: "portless ClusterIP service emits empty urls",
			spec: map[string]interface{}{
				k8sKeyType:      k8sServiceTypeClusterIP,
				k8sKeyClusterIP: "10.96.0.30",
			},
			wantURLs: []string{},
		},
		{
			name: "portless ExternalName service emits empty urls",
			spec: map[string]interface{}{
				k8sKeyType:     "ExternalName",
				"externalName": "db.example.com",
			},
			wantURLs: []string{},
		},
		{
			name: "ExternalName service with port emits externalName URL",
			spec: map[string]interface{}{
				k8sKeyType:     "ExternalName",
				"externalName": "db.example.com",
				k8sKeyPorts: []interface{}{
					map[string]interface{}{k8sKeyName: "pg", k8sKeyPort: int64(5432), k8sKeyProtocol: k8sKeyProtocolTCP},
				},
			},
			wantURLs: []string{"http://db.example.com:5432"},
		},
		{
			name: "multi-port service selects last positive port matching GetEndpoint",
			spec: map[string]interface{}{
				k8sKeyType:      k8sServiceTypeClusterIP,
				k8sKeyClusterIP: testClusterIP,
				k8sKeyPorts: []interface{}{
					map[string]interface{}{k8sKeyName: k8sPortNameHTTP, k8sKeyPort: int64(80), k8sKeyProtocol: k8sKeyProtocolTCP},
					map[string]interface{}{k8sKeyName: "alt", k8sKeyPort: int64(8080), k8sKeyProtocol: k8sKeyProtocolTCP},
				},
			},
			wantURLs: []string{"http://" + testClusterIP + ":8080"},
		},
		{
			name: "multi-port service skips trailing non-positive port",
			spec: map[string]interface{}{
				k8sKeyType:      k8sServiceTypeClusterIP,
				k8sKeyClusterIP: testClusterIP,
				k8sKeyPorts: []interface{}{
					map[string]interface{}{k8sKeyName: k8sPortNameHTTP, k8sKeyPort: int64(80), k8sKeyProtocol: k8sKeyProtocolTCP},
					map[string]interface{}{k8sKeyName: "zero", k8sKeyPort: int64(0), k8sKeyProtocol: k8sKeyProtocolTCP},
				},
			},
			wantURLs: []string{"http://" + testClusterIP + ":80"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			obj := unstructured.Unstructured{Object: map[string]interface{}{
				k8sKeyAPIVersion: "v1",
				k8sKeyKind:       testServiceKind,
				k8sKeyMetadata: map[string]interface{}{
					k8sKeyName:      testAppLabel,
					k8sKeyNamespace: testDefaultNamespace,
					k8sKeyUID:       "svc-edge-uid",
				},
				k8sKeySpec: tc.spec,
			}}

			kr := ParseList(obj, broker.Add, testClusterID)
			urls := serviceURLs(t, kr)
			if !slices.Equal(urls, tc.wantURLs) {
				t.Fatalf("capabilities.urls = %v, want %v", urls, tc.wantURLs)
			}
		})
	}
}

func TestParseListReachableLoadBalancerIncludesExternalAndInternalURLs(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	port := int64(ln.Addr().(*net.TCPAddr).Port)
	obj := unstructured.Unstructured{Object: map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testServiceKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      testAppLabel,
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyUID:       "svc-lb-reachable",
		},
		k8sKeySpec: map[string]interface{}{
			k8sKeyType:      "LoadBalancer",
			k8sKeyClusterIP: testClusterIP,
			k8sKeyPorts: []interface{}{
				map[string]interface{}{k8sKeyName: k8sPortNameHTTP, k8sKeyPort: port, k8sKeyProtocol: k8sKeyProtocolTCP},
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

	kr := ParseList(obj, broker.Add, testClusterID)
	urls := serviceURLs(t, kr)
	want := []string{
		fmt.Sprintf("http://127.0.0.1:%d", port),
		fmt.Sprintf("http://%s:%d", testClusterIP, port),
	}
	if !slices.Equal(urls, want) {
		t.Fatalf("capabilities.urls = %v, want %v", urls, want)
	}
}

func TestK8SServiceProcessSlowLoadBalancerProbeIsBounded(t *testing.T) {
	svc := &K8SService{
		probeTimeout: 60 * time.Millisecond,
		dialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	payload := []byte(`{
		"apiVersion":"v1",
		"kind":"Service",
		"metadata":{"name":"web","namespace":"default"},
		"spec":{"type":"LoadBalancer","clusterIP":"10.96.0.10","ports":[{"port":80}]},
		"status":{"loadBalancer":{"ingress":[{"ip":"203.0.113.10"}]}}
	}`)

	var kr KubernetesResource
	start := time.Now()
	if err := svc.Process(payload, &kr, broker.Add); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Process took %s, expected bounded probe timeout", elapsed)
	}

	urls := serviceURLs(t, kr)
	want := []string{"http://10.96.0.10:80"}
	if !slices.Equal(urls, want) {
		t.Fatalf("capabilities.urls = %v, want %v", urls, want)
	}
}

func TestLoadBalancerHostRejectsPendingSentinels(t *testing.T) {
	tests := []struct {
		name    string
		ingress v1.LoadBalancerIngress
		wantOK  bool
		want    string
	}{
		{name: "pending IP", ingress: v1.LoadBalancerIngress{IP: pendingIngressSentinel}, wantOK: false},
		{name: "pending Hostname", ingress: v1.LoadBalancerIngress{Hostname: pendingIngressSentinel}, wantOK: false},
		{name: "pending Hostname mixed case", ingress: v1.LoadBalancerIngress{Hostname: "<Pending>"}, wantOK: false},
		{name: "clusterIP echoed as ingress IP", ingress: v1.LoadBalancerIngress{IP: testClusterIP}, wantOK: false},
		{name: "valid hostname", ingress: v1.LoadBalancerIngress{Hostname: "lb.example.com"}, wantOK: true, want: "lb.example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &v1.Service{
				Spec: v1.ServiceSpec{ClusterIP: testClusterIP},
				Status: v1.ServiceStatus{
					LoadBalancer: v1.LoadBalancerStatus{
						Ingress: []v1.LoadBalancerIngress{tc.ingress},
					},
				},
			}
			got, ok := loadBalancerHost(svc)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("loadBalancerHost(%+v) = (%q, %v), want (%q, %v)", tc.ingress, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestK8SServiceNilReceiverDoesNotPanic(t *testing.T) {
	var s *K8SService
	var kr KubernetesResource
	if err := s.Process([]byte(`{}`), &kr, broker.Add); err == nil {
		t.Fatal("nil K8SService.Process returned nil, want error")
	}
	if urls := s.extractServiceURLs(context.Background(), &v1.Service{}); len(urls) != 0 {
		t.Fatalf("nil K8SService.extractServiceURLs = %v, want empty", urls)
	}
	if s.isEndpointReachable(context.Background(), "127.0.0.1", 80) {
		t.Fatal("nil K8SService.isEndpointReachable = true, want false")
	}
	const wantURL = "http://10.96.0.20:8080"
	if urls := s.appendValidatedURL(nil, "10.96.0.20", 8080); !slices.Equal(urls, []string{wantURL}) {
		t.Fatalf("nil K8SService.appendValidatedURL = %v, want [%s]", urls, wantURL)
	}
	if u, err := s.validateURL("10.96.0.20", 8080); err != nil || u != wantURL {
		t.Fatalf("nil K8SService.validateURL = (%q, %v), want (%q, nil)", u, err, wantURL)
	}
}

func TestK8SServiceNilServiceDoesNotPanic(t *testing.T) {
	s := &K8SService{}
	if urls := s.extractServiceURLs(context.Background(), nil); len(urls) != 0 {
		t.Fatalf("extractServiceURLs(nil) = %v, want empty", urls)
	}
	if host, ok := loadBalancerHost(nil); ok || host != "" {
		t.Fatalf("loadBalancerHost(nil) = (%q, %v), want (\"\", false)", host, ok)
	}
	if host := internalServiceHost(nil); host != "" {
		t.Fatalf("internalServiceHost(nil) = %q, want \"\"", host)
	}
}

func TestK8SServiceNilContextDoesNotPanic(t *testing.T) {
	called := false
	s := &K8SService{
		probeTimeout: 50 * time.Millisecond,
		dialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			called = true
			if ctx == nil {
				t.Fatal("expected non-nil derived context")
			}
			return nil, context.DeadlineExceeded
		},
	}
	//nolint:staticcheck // SA1012: intentionally verifying nil context fallback.
	if s.isEndpointReachable(nil, "127.0.0.1", 80) {
		t.Fatal("isEndpointReachable(nil, ...) = true, want false")
	}
	if !called {
		t.Fatal("expected dialContext to be called")
	}
}
