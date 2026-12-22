package pipeline

import (
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/stretchr/testify/require"
)

func TestAddFuncDelegatesToPublishItem(t *testing.T) {
	log, err := logger.New("meshsync-test", logger.Options{})
	require.NoError(t, err)

	writer := &recordingWriter{}
	pipelineConfig := internalconfig.PipelineConfig{
		Name:   "pods.v1.",
		Events: []string{string(broker.Add)},
	}
	informer := &RegisterInformer{
		log:          log,
		outputWriter: writer,
		config:       pipelineConfig,
		clusterID:    "test-cluster",
	}

	informer.GetEventHandlers().AddFunc(newUnstructuredPod("pod", "default"))

	require.Len(t, writer.written, 1)
	require.Equal(t, []broker.EventType{broker.Add}, writer.events)
	require.Equal(t, []internalconfig.PipelineConfig{pipelineConfig}, writer.configs)
	require.Equal(t, "pod", writer.written[0].KubernetesResourceMeta.Name)
}
