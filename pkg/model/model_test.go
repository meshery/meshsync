package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid"
	krmodel "github.com/meshery/schemas/models/v1beta3/kubernetes_resource"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func softDeletedResource(t *testing.T) (*gorm.DB, KubernetesResource) {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := db.AutoMigrate(&KubernetesResource{}); err != nil {
		t.Fatalf("migrate KubernetesResource: %v", err)
	}

	resource := KubernetesResource{
		KubernetesResource: krmodel.KubernetesResource{
			ID:         "resource-1",
			APIVersion: "v1",
			Kind:       testPodKind,
			ClusterID:  "cluster-1",
		},
	}
	if err := db.Create(&resource).Error; err != nil {
		t.Fatalf("create KubernetesResource: %v", err)
	}
	if err := db.Delete(&resource).Error; err != nil {
		t.Fatalf("soft-delete KubernetesResource: %v", err)
	}
	if !resource.DeletedAt.Valid {
		t.Fatal("expected Delete to set the tombstone timestamp")
	}
	return db, resource
}

func TestKubernetesResourceSoftDeleteExcludesFromNormalQueries(t *testing.T) {
	db, resource := softDeletedResource(t)

	var got KubernetesResource
	err := db.First(&got, "id = ?", resource.ID).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("expected gorm.ErrRecordNotFound, got %v", err)
	}
}

func TestKubernetesResourceSoftDeleteRetainsForUnscopedQueries(t *testing.T) {
	db, resource := softDeletedResource(t)

	var got KubernetesResource
	if err := db.Unscoped().First(&got, "id = ?", resource.ID).Error; err != nil {
		t.Fatalf("find tombstoned KubernetesResource: %v", err)
	}
	if !got.DeletedAt.Valid {
		t.Fatal("expected DeletedAt to contain the tombstone timestamp")
	}
}

func TestKubernetesResourceSoftDeleteOmitsFromWireRepresentation(t *testing.T) {
	_, resource := softDeletedResource(t)

	encoded, err := json.Marshal(resource)
	if err != nil {
		t.Fatalf("marshal KubernetesResource: %v", err)
	}
	if strings.Contains(string(encoded), "DeletedAt") || strings.Contains(string(encoded), "deletedAt") {
		t.Fatalf("DeletedAt leaked into JSON: %s", encoded)
	}
}

func decodeWireJSONMap(t *testing.T, v any) (map[string]interface{}, []byte) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal KubernetesResource: %v", err)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal JSON map: %v", err)
	}
	return decoded, raw
}

func TestKubernetesResourceWireContract_CamelCase(t *testing.T) {
	const wireKeyMetadata = "metadata"
	patternID := uuid.Must(uuid.FromString("11111111-1111-1111-1111-111111111111"))
	labels := []*KubernetesKeyValue{{Key: "app", Value: "web"}}
	res := KubernetesResource{
		KubernetesResource: krmodel.KubernetesResource{
			ID:                "id-1",
			APIVersion:        "v1",
			Kind:              testPodKind,
			ClusterID:         "cluster-1",
			PatternResource:   &patternID,
			ComponentMetadata: map[string]interface{}{"type": testPodKind},
			KubernetesResourceMeta: &KubernetesResourceObjectMeta{
				Uid:    "uid-1",
				Name:   "pod-a",
				Labels: &labels,
			},
			DeletedAt: gorm.DeletedAt{Time: time.Now(), Valid: true},
		},
	}

	decoded, raw := decodeWireJSONMap(t, res)
	for _, camelKey := range []string{"clusterId", "patternResource", "componentMetadata", wireKeyMetadata} {
		if _, ok := decoded[camelKey]; !ok {
			t.Fatalf("expected camelCase key %q in wire JSON: %s", camelKey, raw)
		}
	}
	for _, legacyKey := range []string{"cluster_id", "pattern_resource", "component_metadata", "deletedAt", "DeletedAt"} {
		if _, ok := decoded[legacyKey]; ok {
			t.Fatalf("unexpected legacy/internal key %q in wire JSON: %s", legacyKey, raw)
		}
	}

	meta, ok := decoded[wireKeyMetadata].(map[string]interface{})
	if !ok {
		t.Fatalf("expected metadata object in wire JSON: %s", raw)
	}
	if meta["uid"] != "uid-1" {
		t.Fatalf("expected metadata.uid == %q, got %v", "uid-1", meta["uid"])
	}

	// Nil optional fields with omitempty must be omitted on the wire.
	minimal := KubernetesResource{
		KubernetesResource: krmodel.KubernetesResource{
			ID:   "id-2",
			Kind: "Namespace",
		},
	}
	minMap, minRaw := decodeWireJSONMap(t, minimal)
	for _, omittedKey := range []string{wireKeyMetadata, "componentMetadata"} {
		if _, exists := minMap[omittedKey]; exists {
			t.Fatalf("expected nil field %q to be omitted: %s", omittedKey, minRaw)
		}
	}
}

func TestKubernetesResourceBeforeCreateSetsID(t *testing.T) {
	res := &KubernetesResource{
		KubernetesResource: krmodel.KubernetesResource{
			Kind: testPodKind,
			KubernetesResourceMeta: &KubernetesResourceObjectMeta{
				Name:      "pod-a",
				Namespace: "default",
				Uid:       "uid-hook-1",
			},
		},
	}
	if err := res.BeforeCreate(nil); err != nil {
		t.Fatalf("BeforeCreate() error = %v", err)
	}
	if res.ID == "" {
		t.Fatal("expected BeforeCreate() to populate ID")
	}
}
