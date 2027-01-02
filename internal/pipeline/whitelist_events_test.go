package pipeline

import (
	"fmt"
	"slices"
	"testing"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestWhitelistEventsOnlyControlChanges checks that a whitelisted resource is
// always announced and removed, whatever its Events list says. Meshery Server
// ignores a MODIFIED for a resource it has not been sent, and would keep a
// deleted one forever.
func TestWhitelistEventsOnlyControlChanges(t *testing.T) {
	withChanges := []broker.EventType{broker.Add, broker.Update, broker.Delete}
	withoutChanges := []broker.EventType{broker.Add, broker.Delete}

	for _, tc := range []struct {
		events string
		want   []broker.EventType
	}{
		{events: `["MODIFIED"]`, want: withChanges},
		{events: `["ADDED","MODIFIED"]`, want: withChanges},
		{events: `["MODIFIED","DELETED"]`, want: withChanges},
		{events: `[]`, want: withChanges},
		{events: `["ADDED"]`, want: withoutChanges},
		{events: `["DELETED"]`, want: withoutChanges},
		// Names that match no event are reported by config.UnknownEventWarnings.
		// The resource is still announced, so a typo does not hide it.
		{events: `["deleted"]`, want: withoutChanges},
		{events: `[""]`, want: withoutChanges},
	} {
		t.Run(tc.events, func(t *testing.T) {
			cfg, err := config.PopulateConfigsFromMap(map[string]string{
				"whitelist": fmt.Sprintf(`[{"Resource":"pods.v1.","Events":%s}]`, tc.events),
			})
			if err != nil {
				t.Fatal(err)
			}

			var sent []broker.EventType
			ri := &RegisterInformer{
				config: cfg.Pipelines[config.LocalResourceKey][0],
				emit: func(_ model.DiscoveredResource, evtype broker.EventType, _ config.PipelineConfig) error {
					sent = append(sent, evtype)
					return nil
				},
			}
			pod := func(resourceVersion string) *unstructured.Unstructured {
				return &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "v1",
					"kind":       "Pod",
					"metadata": map[string]interface{}{
						"name": "web", "namespace": "default", "uid": "u1", "resourceVersion": resourceVersion,
					},
				}}
			}

			handlers := ri.GetEventHandlers()
			handlers.AddFunc(pod("1"))
			handlers.UpdateFunc(pod("1"), pod("2"))
			handlers.DeleteFunc(pod("2"))

			if !slices.Equal(sent, tc.want) {
				t.Errorf("events sent = %v, want %v", sent, tc.want)
			}
		})
	}
}
