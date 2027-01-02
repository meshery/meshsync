package model

import (
	"slices"

	"github.com/meshery/meshkit/broker"
	"k8s.io/apimachinery/pkg/util/resourceversion"
)

const (
	// InventorySubject is the broker subject that carries Inventory messages.
	InventorySubject = "meshery.meshsync.inventory"
	// InventoryObject is the ObjectType of a broker.Message with an Inventory.
	InventoryObject broker.ObjectType = "inventory"
)

// Inventory names the objects of one kind that a cluster holds as of
// ResourceVersion. A consumer uses it to drop the objects that were deleted
// while it or MeshSync was not running, for which no Delete event exists.
//
// A large kind takes several messages, each covering the keys after After, up
// to and including Through. Every message stands on its own: losing one delays
// the cleanup of its range and nothing else.
type Inventory struct {
	ClusterID       string `json:"clusterId"`
	APIVersion      string `json:"apiVersion"`
	Kind            string `json:"kind"`
	ResourceVersion string `json:"resourceVersion"`
	// Namespaces are the only ones covered. Empty means all of them, and
	// cluster-scoped objects.
	Namespaces []string `json:"namespaces,omitempty"`
	After      string   `json:"after,omitempty"`
	// Through is empty in the last message of a kind.
	Through string `json:"through,omitempty"`
	// Objects holds the InventoryKey of every object, sorted.
	Objects []string `json:"objects"`
}

// InventoryKey identifies an object within its kind.
func InventoryKey(namespace, name string) string {
	return namespace + "/" + name
}

// Missing reports whether the inventory proves that an object, last seen at
// resourceVersion, no longer exists. An object that changed after the inventory
// was taken, or whose version can't be compared, is not missing.
func (i *Inventory) Missing(namespace, name, resourceVersion string) bool {
	key := InventoryKey(namespace, name)
	if key <= i.After || (i.Through != "" && key > i.Through) {
		return false
	}
	if len(i.Namespaces) > 0 && !slices.Contains(i.Namespaces, namespace) {
		return false
	}
	if _, listed := slices.BinarySearch(i.Objects, key); listed {
		return false
	}
	order, err := resourceversion.CompareResourceVersion(resourceVersion, i.ResourceVersion)
	return err == nil && order <= 0
}
