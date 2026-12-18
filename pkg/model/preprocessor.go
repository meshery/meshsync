package model

import (
	"github.com/meshery/meshkit/broker"
)

type ProcessFunc interface {
	Process(obj []byte, k8sresource *KubernetesResource, evtype broker.EventType) error
}

func GetProcessorInstance(kind string) ProcessFunc {
	return GetProcessorInstanceForResource("", kind)
}

// GetProcessorInstanceForResource returns the processor for a Kubernetes
// resource identified by apiVersion and kind, preventing non-core CRDs with
// colliding Kind names (for example serving.knative.dev/v1 Service) from being
// processed as core v1 objects.
func GetProcessorInstanceForResource(apiVersion, kind string) ProcessFunc {
	switch kind {
	case "Service":
		if apiVersion == "" || apiVersion == "v1" {
			return &K8SService{}
		}
	}
	return nil
}
