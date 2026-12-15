package meshsync

import (
	"testing"

	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

const teamNamespace = "team-a"

// meshsyncCRIn returns the MeshSync CR in namespace, with a watch-list that
// allows only resource.
func meshsyncCRIn(namespace, resource string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "meshery.io/v1alpha1",
		"kind":       "MeshSync",
		"metadata":   map[string]interface{}{"name": "meshery-meshsync", "namespace": namespace},
		"spec": map[string]interface{}{
			"watch-list": map[string]interface{}{
				"data": map[string]interface{}{
					"whitelist": `[{"Resource":"` + resource + `","Events":["ADDED","MODIFIED","DELETED"]}]`,
				},
			},
		},
	}}
}

func kubeClientWith(objects ...runtime.Object) *mesherykube.Client {
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			{Group: "meshery.io", Version: "v1alpha1", Resource: "meshsyncs"}: "MeshSyncList",
		},
		objects...,
	)
	return &mesherykube.Client{DynamicKubeClient: client}
}

// TestDetermineUseCRDFlagLooksInTheGivenNamespaceFirst checks where MeshSync
// looks for its CR: in the namespace it is given, and then in "meshery".
func TestDetermineUseCRDFlagLooksInTheGivenNamespaceFirst(t *testing.T) {
	log := newLibTestLogger(t)
	testCases := []struct {
		name          string
		given         string
		crNamespaces  []string
		wantFound     bool
		wantNamespace string
	}{
		{
			name:          "CR in the given namespace",
			given:         teamNamespace,
			crNamespaces:  []string{teamNamespace},
			wantFound:     true,
			wantNamespace: teamNamespace,
		},
		{
			name:          "the given namespace wins over the default",
			given:         teamNamespace,
			crNamespaces:  []string{config.DefaultMeshsyncCRNamespace, teamNamespace},
			wantFound:     true,
			wantNamespace: teamNamespace,
		},
		{
			name:          "CR only in the default namespace",
			given:         teamNamespace,
			crNamespaces:  []string{config.DefaultMeshsyncCRNamespace},
			wantFound:     true,
			wantNamespace: config.DefaultMeshsyncCRNamespace,
		},
		{
			name:          "no namespace given: the default namespace, as before",
			crNamespaces:  []string{config.DefaultMeshsyncCRNamespace},
			wantFound:     true,
			wantNamespace: config.DefaultMeshsyncCRNamespace,
		},
		{
			name:         "no namespace given: other namespaces are not searched",
			crNamespaces: []string{teamNamespace},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, len(tc.crNamespaces))
			for _, namespace := range tc.crNamespaces {
				objects = append(objects, meshsyncCRIn(namespace, "pods.v1."))
			}
			options := Options{OutputMode: config.OutputModeBroker, MeshsyncCRNamespace: tc.given}

			found, namespace := determineUseCRDFlag(options, log, kubeClientWith(objects...))

			assert.Equal(t, tc.wantFound, found)
			assert.Equal(t, tc.wantNamespace, namespace)
		})
	}
}

// TestGetMeshsyncCRDConfigsReadsTheCRInItsNamespace checks that the watch-list
// comes from the CR in the namespace it was found in, not from the one in
// "meshery".
func TestGetMeshsyncCRDConfigsReadsTheCRInItsNamespace(t *testing.T) {
	kubeClient := kubeClientWith(
		meshsyncCRIn(teamNamespace, "pods.v1."),
		meshsyncCRIn(config.DefaultMeshsyncCRNamespace, "namespaces.v1."),
	)

	cfg, err := getMeshsyncCRDConfigs(true, kubeClient, teamNamespace)

	require.NoError(t, err)
	require.Len(t, cfg.WhiteList, 1)
	assert.Equal(t, "pods.v1.", cfg.WhiteList[0].Resource)
}
