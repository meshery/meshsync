package config

import (
	"testing"

	"github.com/meshery/meshkit/broker"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	testWatchListKey       = "watch-list"
	testWhitelistKey       = "whitelist"
	testBlacklistKey       = "blacklist"
	testNamespacesPipeline = "namespaces.v1."
	testPodsPipeline       = "pods.v1."
)

// meshsyncCR builds a MeshSync custom resource whose spec.watch-list carries
// the given whitelist and blacklist JSON strings, as the operator stores them.
func meshsyncCR(whitelist, blacklist string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "meshery.io/v1alpha1",
		"kind":       "MeshSync",
		"metadata":   map[string]interface{}{"name": "meshery-meshsync", "namespace": "meshery"},
		"spec": map[string]interface{}{
			testWatchListKey: map[string]interface{}{
				"data": map[string]interface{}{
					testWhitelistKey: whitelist,
					testBlacklistKey: blacklist,
				},
			},
		},
	}}
}

func pipelineNames(cfg *MeshsyncConfig) map[string]bool {
	names := make(map[string]bool)
	for _, pipelines := range cfg.Pipelines {
		for _, p := range pipelines {
			names[p.Name] = true
		}
	}
	return names
}

func TestParseMeshsyncCR(t *testing.T) {
	tests := []struct {
		name      string
		cr        *unstructured.Unstructured
		wantErr   bool
		wantNames []string
	}{
		{
			name:      "whitelist",
			cr:        meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"namespaces.v1.","Events":["ADDED"]}]`, ""),
			wantNames: []string{testPodsPipeline, testNamespacesPipeline},
		},
		{
			name:    "malformed whitelist json",
			cr:      meshsyncCR(`[{"Resource":`, ""),
			wantErr: true,
		},
		{
			name:    "whitelist and blacklist both set",
			cr:      meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]}]`, `["secrets.v1."]`),
			wantErr: true,
		},
		{
			name:    "nil custom resource",
			cr:      nil,
			wantErr: true,
		},
		{
			name: "missing watch-list",
			cr: &unstructured.Unstructured{Object: map[string]interface{}{
				"spec": map[string]interface{}{},
			}},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseMeshsyncCR(tc.cr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseMeshsyncCR() error = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMeshsyncCR() error = %v", err)
			}
			names := pipelineNames(cfg)
			if len(names) != len(tc.wantNames) {
				t.Errorf("got pipelines %v, want %v", names, tc.wantNames)
			}
			for _, want := range tc.wantNames {
				if !names[want] {
					t.Errorf("pipeline %q missing from %v", want, names)
				}
			}
		})
	}
}

// TestParseMeshsyncCRWidensWhitelist checks the reload path's assumption that
// every parse filters from the full default pipeline template: after a narrow
// whitelist, a wider one must still get the kinds the first one left out.
func TestParseMeshsyncCRWidensWhitelist(t *testing.T) {
	narrow, err := ParseMeshsyncCR(meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]}]`, ""))
	if err != nil {
		t.Fatalf("narrow: %v", err)
	}
	if got := len(pipelineNames(narrow)); got != 1 {
		t.Fatalf("narrow whitelist gave %d pipelines, want 1", got)
	}

	wide, err := ParseMeshsyncCR(meshsyncCR(`[{"Resource":"pods.v1.","Events":["ADDED"]},{"Resource":"configmaps.v1.","Events":["ADDED"]}]`, ""))
	if err != nil {
		t.Fatalf("wide: %v", err)
	}
	if names := pipelineNames(wide); !names["configmaps.v1."] || !names[testPodsPipeline] {
		t.Errorf("wide whitelist gave %v, want pods.v1. and configmaps.v1.", names)
	}
}

func TestSameWatchList(t *testing.T) {
	const testSecretsPipeline = "secrets.v1."
	pods := []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Add)}}}
	podsModified := []ResourceConfig{{Resource: testPodsPipeline, Events: []string{string(broker.Update)}}}

	tests := []struct {
		name string
		a, b *MeshsyncConfig
		want bool
	}{
		{"both nil", nil, nil, true},
		{"one nil", &MeshsyncConfig{}, nil, false},
		{"same whitelist", &MeshsyncConfig{WhiteList: pods}, &MeshsyncConfig{WhiteList: pods}, true},
		{"whitelist events differ", &MeshsyncConfig{WhiteList: pods}, &MeshsyncConfig{WhiteList: podsModified}, false},
		{"same blacklist", &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, true},
		{"blacklist differs", &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, &MeshsyncConfig{BlackList: []string{testPodsPipeline}}, false},
		{"whitelist to blacklist", &MeshsyncConfig{WhiteList: pods}, &MeshsyncConfig{BlackList: []string{testSecretsPipeline}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameWatchList(tc.a, tc.b); got != tc.want {
				t.Errorf("SameWatchList() = %v, want %v", got, tc.want)
			}
		})
	}
}
