package tests

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/broker/nats"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/pkg/model"
	"gotest.tools/v3/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Needs only NATS with its default 1 MB message limit, not the cluster.
func TestOversizedDeleteIntegration(t *testing.T) {
	if !runIntegrationTest {
		t.Skip("skipping integration test")
	}

	br, err := nats.New(nats.Options{
		URLS:           []string{testMeshsyncNatsURL},
		ConnectionName: "oversized-delete",
		ReconnectWait:  time.Second,
		MaxReconnect:   2,
	})
	assert.NilError(t, err)
	defer br.CloseConnection()

	// Own subject, so messages from the other tests don't show up here.
	const subject = "meshsync.test.oversized-delete"
	received := make(chan *broker.Message, 10)
	assert.NilError(t, br.SubscribeWithChannel(subject, "", received))

	obj := model.ParseList(unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "dashboard", "namespace": "default", "uid": "uid-1"},
		"data":       map[string]any{"dashboard.json": strings.Repeat("a", 2<<20)},
	}}, broker.Delete, "cluster")

	qw := output.NewQueuingWriter(output.NewBrokerWriter(br), nil, output.QueueConfig{})
	defer qw.Shutdown(false)
	assert.NilError(t, qw.Write(obj, broker.Delete, config.PipelineConfig{PublishTo: subject}))

	select {
	case msg := <-received:
		assert.Equal(t, msg.EventType, broker.Delete)
		data, err := json.Marshal(msg.Object)
		assert.NilError(t, err)
		var got model.KubernetesResource
		assert.NilError(t, json.Unmarshal(data, &got))
		assert.Equal(t, got.ID, obj.ID)
		assert.Equal(t, got.KubernetesResourceMeta.UID, "uid-1")
		assert.Equal(t, got.Data, "")
	case <-time.After(5 * time.Second):
		t.Fatal("the delete never arrived")
	}
}
