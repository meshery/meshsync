package meshsync

import (
	"context"
	"errors"
	"fmt"
	"math"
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

// TestReadMeshsyncCRLooksInTheGivenNamespaceFirst checks where MeshSync
// looks for its CR: in the namespace it is given, and then in "meshery".
func TestReadMeshsyncCRLooksInTheGivenNamespaceFirst(t *testing.T) {
	testCases := []struct {
		name          string
		given         string
		crNamespaces  []string
		wantNamespace string
	}{
		{
			name:          "CR in the given namespace",
			given:         teamNamespace,
			crNamespaces:  []string{teamNamespace},
			wantNamespace: teamNamespace,
		},
		{
			name:          "the given namespace wins over the default",
			given:         teamNamespace,
			crNamespaces:  []string{config.DefaultMeshsyncCRNamespace, teamNamespace},
			wantNamespace: teamNamespace,
		},
		{
			name:          "CR only in the default namespace",
			given:         teamNamespace,
			crNamespaces:  []string{config.DefaultMeshsyncCRNamespace},
			wantNamespace: config.DefaultMeshsyncCRNamespace,
		},
		{
			name:          "no namespace given: the default namespace, as before",
			crNamespaces:  []string{config.DefaultMeshsyncCRNamespace},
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
			wantNamespace: teamNamespace,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, len(tc.crNamespaces))
			for _, namespace := range tc.crNamespaces {
				objects = append(objects, meshsyncCRIn(namespace, "pods.v1."))
			}
			log := &warningRecorder{Handler: newLibTestLogger(t)}

			cr, err := readMeshsyncCR(context.Background(), context.Background(), log, kubeClientWith(objects...), tc.given)

			require.NoError(t, err)
			if tc.wantNamespace == "" {
				assert.Nil(t, cr)
			} else {
				require.NotNil(t, cr)
				assert.Equal(t, tc.wantNamespace, cr.GetNamespace())
			}
			assert.Empty(t, log.warnings, "a CR that is not there is not worth a warning")
		})
	}
}

// failGivenNamespace makes the first reads of the CR in teamNamespace fail with err.
func failGivenNamespace(client *dynamicfake.FakeDynamicClient, err error, reads int) {
	client.PrependReactor("get", "meshsyncs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == teamNamespace && reads > 0 {
			reads--
			return true, nil, err
		}
		return false, nil, nil
	})
}

// TestReadMeshsyncCRWarnsWhenTheCRIsForbidden checks that a Forbidden from RBAC
// in the given namespace is logged with the namespace and the error when the CR
// in the default namespace is used instead, so it is not hidden behind that CR.
func TestReadMeshsyncCRWarnsWhenTheCRIsForbidden(t *testing.T) {
	client := fakeDynamicClientWith(meshsyncCRIn(config.DefaultMeshsyncCRNamespace, "pods.v1."))
	forbidden := apierrors.NewForbidden(meshsyncsGVR.GroupResource(), "meshery-meshsync", errors.New("not allowed by the Role"))
	failGivenNamespace(client, forbidden, math.MaxInt)
	log := &warningRecorder{Handler: newLibTestLogger(t)}

	cr, err := readMeshsyncCR(context.Background(), context.Background(), log,
		&mesherykube.Client{DynamicKubeClient: client}, teamNamespace)

	require.NoError(t, err)
	require.NotNil(t, cr)
	assert.Equal(t, config.DefaultMeshsyncCRNamespace, cr.GetNamespace())
	require.Len(t, log.warnings, 1)
	assert.Contains(t, log.warnings[0], teamNamespace)
	assert.Contains(t, log.warnings[0], "not allowed by the Role")
}

// TestReadMeshsyncCRRetriesTheGivenNamespace checks that an outage while the
// given namespace is read is retried, and does not select the CR of another
// install in the default namespace.
func TestReadMeshsyncCRRetriesTheGivenNamespace(t *testing.T) {
	client := fakeDynamicClientWith(
		meshsyncCRIn(teamNamespace, "pods.v1."),
		meshsyncCRIn(config.DefaultMeshsyncCRNamespace, "namespaces.v1."),
	)
	failGivenNamespace(client, apierrors.NewServiceUnavailable("API server is starting"), 1)

	cr, err := readMeshsyncCR(context.Background(), context.Background(), newLibTestLogger(t),
		&mesherykube.Client{DynamicKubeClient: client}, teamNamespace)

	require.NoError(t, err)
	require.NotNil(t, cr)
	assert.Equal(t, teamNamespace, cr.GetNamespace())
	cfg, err := watchListFromCR(cr)
	require.NoError(t, err)
	require.Len(t, cfg.WhiteList, 1)
	assert.Equal(t, "pods.v1.", cfg.WhiteList[0].Resource)
}

// TestReadMeshsyncCRRetriesAForbiddenReadWithoutAnotherCR checks that a
// Forbidden read is retried when the default namespace has no CR either. The
// given namespace may have one, so the default watch-list is not used.
func TestReadMeshsyncCRRetriesAForbiddenReadWithoutAnotherCR(t *testing.T) {
	client := fakeDynamicClientWith(meshsyncCRIn(teamNamespace, "pods.v1."))
	forbidden := apierrors.NewForbidden(meshsyncsGVR.GroupResource(), "meshery-meshsync", errors.New("not allowed by the Role"))
	failGivenNamespace(client, forbidden, 1)

	cr, err := readMeshsyncCR(context.Background(), context.Background(), newLibTestLogger(t),
		&mesherykube.Client{DynamicKubeClient: client}, teamNamespace)

	require.NoError(t, err)
	require.NotNil(t, cr)
	assert.Equal(t, teamNamespace, cr.GetNamespace())
}
