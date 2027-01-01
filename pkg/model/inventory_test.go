package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInventoryMissing(t *testing.T) {
	const gone = "gone"
	whole := Inventory{ResourceVersion: "100", Objects: []string{"/node", "a/kept", "b/kept"}}
	middle := Inventory{ResourceVersion: "100", After: "a/m", Through: "b/m", Objects: []string{"b/kept", "b/m"}}
	filtered := Inventory{ResourceVersion: "100", Namespaces: []string{"a"}, Objects: []string{"a/kept"}}

	tests := []struct {
		name            string
		inventory       Inventory
		namespace       string
		object          string
		resourceVersion string
		want            bool
	}{
		{"listed", whole, "a", "kept", "50", false},
		{"listed, cluster-scoped", whole, "", "node", "50", false},
		{"deleted", whole, "a", gone, "50", true},
		{"deleted, cluster-scoped", whole, "", gone, "50", true},
		{"same name in another namespace", whole, "c", "kept", "50", true},
		{"last change is the list's version", whole, "a", gone, "100", true},
		{"created after the list", whole, "a", "new", "101", false},
		{"versions compare as numbers", whole, "a", gone, "99", true},
		{"no version", whole, "a", gone, "", false},
		{"list without a version", Inventory{}, "a", gone, "50", false},
		{"nothing left of the kind", Inventory{ResourceVersion: "100"}, "a", gone, "50", true},
		{"before the range", middle, "a", gone, "50", false},
		{"start of the range belongs to the previous part", middle, "a", "m", "50", false},
		{"in the range", middle, "b", gone, "50", true},
		{"after the range", middle, "b", "z", "50", false},
		{"in a namespace MeshSync reports", filtered, "a", gone, "50", true},
		{"in a namespace MeshSync does not report", filtered, "b", gone, "50", false},
		{"cluster-scoped with a namespace filter", filtered, "", gone, "50", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.inventory.Missing(tt.namespace, tt.object, tt.resourceVersion))
		})
	}
}

func TestInventoryWireFormat(t *testing.T) {
	data, err := json.Marshal(Inventory{
		ClusterID: "cluster", APIVersion: "v1", Kind: "Lease", ResourceVersion: "7",
		Namespaces: []string{"a"}, After: "a/a", Through: "a/b", Objects: []string{"a/b"},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"clusterId":"cluster","apiVersion":"v1","kind":"Lease","resourceVersion":"7",
		"namespaces":["a"],"after":"a/a","through":"a/b","objects":["a/b"]}`, string(data))
}
