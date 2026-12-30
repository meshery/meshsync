package model

import (
	krmodel "github.com/meshery/schemas/models/v1beta3/kubernetes_resource"
	"gorm.io/gorm"
)

const (
	KindLabel      string = "label"
	KindAnnotation string = "annotation"
)

// KubernetesResource embeds the canonical schema-generated KubernetesResource
// so MeshSync keeps its GORM lifecycle hooks while consuming the shared
// camelCase wire contract and snake_case DB column mappings.
type KubernetesResource struct {
	krmodel.KubernetesResource `gorm:"embedded"`
}

type KubernetesKeyValue = krmodel.KubernetesKeyValue

type KubernetesResourceObjectMeta = krmodel.KubernetesResourceObjectMeta

type KubernetesResourceSpec = krmodel.KubernetesResourceSpec

type KubernetesResourceStatus = krmodel.KubernetesResourceStatus

func (obj *KubernetesResource) BeforeCreate(tx *gorm.DB) (err error) {
	SetID(obj)
	return nil
}

func (obj *KubernetesResource) BeforeSave(tx *gorm.DB) (err error) {
	SetID(obj)
	return nil
}

func (obj *KubernetesResource) BeforeDelete(tx *gorm.DB) (err error) {
	SetID(obj)
	return nil
}
