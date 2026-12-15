package meshsync

import (
	"errors"
	"fmt"
	"testing"

	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

const teamNamespace = "team-a"

var meshsyncsGVR = schema.GroupVersionResource{Group: "meshery.io", Version: "v1alpha1", Resource: "meshsyncs"}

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

func fakeDynamicClientWith(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			meshsyncsGVR: "MeshSyncList",
		},
		objects...,
	)
}

func kubeClientWith(objects ...runtime.Object) *mesherykube.Client {
	return &mesherykube.Client{DynamicKubeClient: fakeDynamicClientWith(objects...)}
}

// warningRecorder is a logger that also keeps every warning it is given.
type warningRecorder struct {
	logger.Handler
	warnings []string
}

func (r *warningRecorder) Warnf(format string, args ...interface{}) {
	r.warnings = append(r.warnings, fmt.Sprintf(format, args...))
}

// TestDetermineUseCRDFlagLooksInTheGivenNamespaceFirst checks where MeshSync
// looks for its CR: in the namespace it is given, and then in "meshery".
func TestDetermineUseCRDFlagLooksInTheGivenNamespaceFirst(t *testing.T) {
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
		{
			name:          "spaces around the given namespace are ignored",
			given:         " " + teamNamespace + "\n",
			crNamespaces:  []string{config.DefaultMeshsyncCRNamespace, teamNamespace},
			wantFound:     true,
			wantNamespace: teamNamespace,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, len(tc.crNamespaces))
			for _, namespace := range tc.crNamespaces {
				objects = append(objects, meshsyncCRIn(namespace, "pods.v1."))
			}
			options := Options{OutputMode: config.OutputModeBroker, MeshsyncCRNamespace: tc.given}
			log := &warningRecorder{Handler: newLibTestLogger(t)}

			found, namespace := determineUseCRDFlag(options, log, kubeClientWith(objects...))

			assert.Equal(t, tc.wantFound, found)
			assert.Equal(t, tc.wantNamespace, namespace)
			assert.Empty(t, log.warnings, "a CR that is not there is not worth a warning")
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

// TestDetermineUseCRDFlagWarnsWhenTheCRCannotBeRead checks that an error other
// than NotFound in the given namespace, here a Forbidden from RBAC, is logged
// with the namespace and the error before the default namespace is tried, so
// it is not hidden behind the CR found there.
func TestDetermineUseCRDFlagWarnsWhenTheCRCannotBeRead(t *testing.T) {
	client := fakeDynamicClientWith(meshsyncCRIn(config.DefaultMeshsyncCRNamespace, "pods.v1."))
	forbidden := apierrors.NewForbidden(meshsyncsGVR.GroupResource(), "meshery-meshsync", errors.New("not allowed by the Role"))
	client.PrependReactor("get", "meshsyncs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == teamNamespace {
			return true, nil, forbidden
		}
		return false, nil, nil
	})
	log := &warningRecorder{Handler: newLibTestLogger(t)}
	options := Options{OutputMode: config.OutputModeBroker, MeshsyncCRNamespace: teamNamespace}

	found, namespace := determineUseCRDFlag(options, log, &mesherykube.Client{DynamicKubeClient: client})

	assert.True(t, found)
	assert.Equal(t, config.DefaultMeshsyncCRNamespace, namespace)
	require.Len(t, log.warnings, 1)
	assert.Contains(t, log.warnings[0], teamNamespace)
	assert.Contains(t, log.warnings[0], "not allowed by the Role")
}
