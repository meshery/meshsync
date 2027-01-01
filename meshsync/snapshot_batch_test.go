package meshsync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/pkg/model"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"
)

// natsMaxPayload is the default NATS message limit.
const natsMaxPayload = 1 << 20

// limitedBroker rejects messages over the NATS limit, like the real client.
type limitedBroker struct {
	broker.Handler
	batches [][]string
}

func (b *limitedBroker) Publish(_ string, msg *broker.Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(data) > natsMaxPayload {
		return errors.New("nats: maximum payload exceeded")
	}
	var names []string
	for _, obj := range msg.Object.([]model.KubernetesResource) {
		names = append(names, obj.KubernetesResourceMeta.Name)
	}
	b.batches = append(b.batches, names)
	return nil
}

func (b *limitedBroker) received() []string {
	var names []string
	for _, batch := range b.batches {
		names = append(names, batch...)
	}
	return names
}

// snapshotStore holds one ConfigMap per size, named cm-0, cm-1 and so on.
func snapshotStore(t *testing.T, sizes ...int) map[string]cache.Store {
	t.Helper()
	const line = "  \"title\": \"CPU\",\n"
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for i, size := range sizes {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"data":       map[string]any{"dashboard.json": strings.Repeat(line, size/len(line))},
		}}
		obj.SetName(fmt.Sprintf("cm-%d", i))
		obj.SetNamespace("default")
		require.NoError(t, store.Add(obj))
	}
	return map[string]cache.Store{"configmaps.v1.": store}
}

func TestPublishInformerStoreBatchSize(t *testing.T) {
	const kb = 1000
	tests := []struct {
		name  string
		sizes []int
		want  int
		lost  string
	}{
		{"5 tiny", []int{80, 80, 80, 80, 80}, 5, ""},
		{"5 of 150 KB", []int{150 * kb, 150 * kb, 150 * kb, 150 * kb, 150 * kb}, 5, ""},
		{"1 of 700 KB and 4 tiny", []int{700 * kb, 80, 80, 80, 80}, 4, "Snapshot is missing: ConfigMap default/cm-0\""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			log := newTestLogger(t)
			log.SetLevel(logrus.WarnLevel)
			log.UpdateLogOutput(&logs)
			log.UpdateErrorLogOutput(&logs)
			b := &limitedBroker{}
			h := &Handler{Log: log, Broker: b, stores: snapshotStore(t, tc.sizes...)}

			h.publishInformerStore("reply", nil)

			assert.Len(t, b.received(), tc.want)
			if tc.lost == "" {
				assert.Empty(t, logs.String())
			} else {
				assert.Contains(t, logs.String(), tc.lost)
			}
		})
	}
}

func TestPublishInformerStoreKeepsCountLimit(t *testing.T) {
	b := &limitedBroker{}
	h := &Handler{Broker: b, stores: snapshotStore(t, make([]int, 12)...)}

	h.publishInformerStore("reply", nil)

	require.Len(t, b.batches, 3)
	assert.Len(t, b.batches[0], 5)
	assert.Len(t, b.batches[1], 5)
	assert.Len(t, b.batches[2], 2)
}

func TestNextBatchLenIsolatesUnmarshalableObject(t *testing.T) {
	good := model.KubernetesResource{Kind: queueTestKind}
	bad := model.KubernetesResource{ComponentMetadata: map[string]any{"bad": make(chan int)}}
	objects := []model.KubernetesResource{good, good, bad, good, good}

	var got []int
	for len(objects) > 0 {
		n := nextBatchLen(objects)
		got = append(got, n)
		objects = objects[n:]
	}

	assert.Equal(t, []int{2, 1, 2}, got)
}

func TestResourceNames(t *testing.T) {
	objects := []model.KubernetesResource{
		{Kind: "Node", KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{Name: "node-1"}},
		{Kind: testPodKind, KubernetesResourceMeta: &model.KubernetesResourceObjectMeta{Namespace: "default", Name: "web"}},
		{Kind: "Unknown"},
	}

	assert.Equal(t, "Node node-1, Pod default/web, Unknown", resourceNames(objects))
}
