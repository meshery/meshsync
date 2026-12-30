package model

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	gofrsuuid "github.com/gofrs/uuid"
	"github.com/google/uuid"
	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/orchestration"
	krmodel "github.com/meshery/schemas/models/v1beta3/kubernetes_resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// redactSecretsEnvKey is the environment variable that opts MeshSync into
// redacting Kubernetes Secret contents before they are published over the
// broker. It is OFF by default to preserve the existing cross-repo contract:
// Meshery Server may consume Secret data (data/stringData/binaryData) that is
// shipped over the broker, so changing the default could break downstream
// behavior. When set to a truthy value ("true"/"1"), Secret values are replaced
// with redactedSecretPlaceholder while the keys are preserved, so operators can
// still see which Secret keys exist without the plaintext/base64 payloads
// leaving the cluster.
const redactSecretsEnvKey = "MESHSYNC_REDACT_SECRETS"

// redactedSecretPlaceholder replaces Secret values when redaction is enabled.
const redactedSecretPlaceholder = "[REDACTED]"

// secretKind is the Kubernetes Kind for which Secret redaction applies.
const secretKind = "Secret"

// eventKind is the Kubernetes Kind for both core v1 and events.k8s.io/v1 Events.
const eventKind = "Event"

var eventSpecKeys = []string{
	"reason",
	"note",
	"message",
	"type",
	"regarding",
	"involvedObject",
	"series",
	"action",
	"eventTime",
	"reportingController",
	"reportingComponent",
	"reportingInstance",
	"source",
	"firstTimestamp",
	"lastTimestamp",
	"deprecatedSource",
	"deprecatedFirstTimestamp",
	"deprecatedLastTimestamp",
}

// LastAppliedConfigAnnotation is the annotation kubectl apply writes with the
// full manifest it applied. For a Secret that manifest includes data,
// stringData and binaryData, so it has to be redacted in full mode and dropped
// in shallow metadata-only mode.
const LastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// partialObjectMetadataKind is the wrapper Kind the Kubernetes API server puts
// on metadata-only responses (meta.k8s.io/v1 PartialObjectMetadata).
const partialObjectMetadataKind = "PartialObjectMetadata"

// redactSecretsEnabled reports whether Secret redaction has been opted into via
// the MESHSYNC_REDACT_SECRETS environment variable. It mirrors the truthy
// parsing used elsewhere in MeshSync (see DEBUG handling in main.go).
func redactSecretsEnabled() bool {
	v := os.Getenv(redactSecretsEnvKey)
	return strings.ToLower(v) == "true" || v == "1"
}

// redactSecretData takes the raw JSON object captured from a Secret's
// data/stringData/binaryData field (e.g. {"password":"cGFzcw=="}) and returns
// an equivalent JSON object with every value replaced by
// redactedSecretPlaceholder while preserving the keys. If the input is not a
// JSON object (empty, malformed, or unexpected shape), it is returned
// unchanged so redaction never corrupts or drops data it does not understand.
func redactSecretData(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}

	var kv map[string]json.RawMessage
	if err := json.Unmarshal(raw, &kv); err != nil {
		return string(raw)
	}

	redacted := make(map[string]string, len(kv))
	for key := range kv {
		redacted[key] = redactedSecretPlaceholder
	}

	out, err := json.Marshal(redacted)
	if err != nil {
		return string(raw)
	}
	return string(out)
}

func marshalField(v interface{}) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func marshalOpaqueField(v interface{}, redact bool) string {
	if s, ok := v.(string); ok {
		if redact {
			return redactSecretData([]byte(s))
		}
		return s
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	if redact {
		return redactSecretData(raw)
	}
	return string(raw)
}

func appendKeyValue(kvs []*KubernetesKeyValue, kind, k, val string, patternResource *gofrsuuid.UUID) ([]*KubernetesKeyValue, *gofrsuuid.UUID) {
	kvs = append(kvs, &KubernetesKeyValue{
		Kind:  kind,
		Key:   k,
		Value: val,
	})
	if kind == KindLabel && k == orchestration.ResourceSourceDesignIdLabelKey {
		if id, err := gofrsuuid.FromString(val); err == nil {
			patternResource = &id
		}
	}
	return kvs, patternResource
}

func extractKeyValues(raw interface{}, kind string) ([]*KubernetesKeyValue, *gofrsuuid.UUID) {
	var patternResource *gofrsuuid.UUID
	switch m := raw.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		kvs := make([]*KubernetesKeyValue, 0, len(m))
		for _, k := range keys {
			v := m[k]
			val := ""
			if v != nil {
				val = fmt.Sprint(v)
			}
			kvs, patternResource = appendKeyValue(kvs, kind, k, val, patternResource)
		}
		return kvs, patternResource
	case map[string]string:
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		kvs := make([]*KubernetesKeyValue, 0, len(m))
		for _, k := range keys {
			kvs, patternResource = appendKeyValue(kvs, kind, k, m[k], patternResource)
		}
		return kvs, patternResource
	default:
		return []*KubernetesKeyValue{}, nil
	}
}

func int64FromMap(m map[string]interface{}, key string) *int64 {
	switch v := m[key].(type) {
	case int64:
		return &v
	case int:
		val := int64(v)
		return &val
	case float64:
		val := int64(v)
		return &val
	default:
		return nil
	}
}

// redactLastAppliedConfiguration redacts the Secret values inside a stored
// last-applied-configuration manifest with redactSecretData, keeping the keys
// and the rest of the manifest. A value that is not a JSON object cannot be
// checked, so it is replaced whole with redactedSecretPlaceholder.
func redactLastAppliedConfiguration(value string) string {
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &manifest); err != nil || manifest == nil {
		return redactedSecretPlaceholder
	}
	for _, field := range []string{"data", "stringData", "binaryData"} {
		raw, ok := manifest[field]
		if !ok {
			continue
		}
		var kv map[string]json.RawMessage
		if err := json.Unmarshal(raw, &kv); err != nil || kv == nil {
			manifest[field] = json.RawMessage(`"` + redactedSecretPlaceholder + `"`)
			continue
		}
		manifest[field] = json.RawMessage(redactSecretData(raw))
	}
	out, err := json.Marshal(manifest)
	if err != nil {
		return redactedSecretPlaceholder
	}
	return string(out)
}

// TODO fix cyclop error
// Error: pkg/model/model_converter.go:16:1: calculated cyclomatic complexity for function ParseList is 13, max is 10 (cyclop)
//
//nolint:cyclop
func ParseList(
	object unstructured.Unstructured,
	eventType broker.EventType,
	clusterID string,
) KubernetesResource {
	result := KubernetesResource{
		KubernetesResource: krmodel.KubernetesResource{
			APIVersion: object.GetAPIVersion(),
			Kind:       object.GetKind(),
		},
	}

	processorInstance := GetProcessorInstanceForResource(result.APIVersion, result.Kind)
	redactSecrets := result.Kind == secretKind && redactSecretsEnabled()
	if metaMap, ok := object.Object["metadata"].(map[string]interface{}); ok && metaMap != nil {
		creationTS, _ := metaMap["creationTimestamp"].(string)
		deletionTS, _ := metaMap["deletionTimestamp"].(string)
		generateName, _ := metaMap["generateName"].(string)
		selfLink, _ := metaMap["selfLink"].(string)
		clusterName, _ := metaMap["clusterName"].(string)
		labels, patternResource := extractKeyValues(metaMap["labels"], KindLabel)
		annotations, _ := extractKeyValues(metaMap["annotations"], KindAnnotation)
		if redactSecrets {
			// kubectl stores a copy of the applied manifest in this annotation.
			for _, annotation := range annotations {
				if annotation.Key == LastAppliedConfigAnnotation {
					annotation.Value = redactLastAppliedConfiguration(annotation.Value)
					break
				}
			}
		}

		meta := &KubernetesResourceObjectMeta{
			Name:                       object.GetName(),
			GenerateName:               generateName,
			Namespace:                  object.GetNamespace(),
			SelfLink:                   selfLink,
			Uid:                        string(object.GetUID()),
			ResourceVersion:            object.GetResourceVersion(),
			Generation:                 object.GetGeneration(),
			CreationTimestamp:          creationTS,
			DeletionTimestamp:          deletionTS,
			DeletionGracePeriodSeconds: int64FromMap(metaMap, "deletionGracePeriodSeconds"),
			ClusterName:                clusterName,
			Labels:                     &labels,
			Annotations:                &annotations,
		}
		if finalizers, ok := metaMap["finalizers"]; ok {
			meta.Finalizers = marshalField(finalizers)
		}
		// metadata.managedFields is intentionally NOT captured (see contract note).
		// An empty string means no owner. A malformed value stays nil: ownership is not known.
		rawOwners := metaMap["ownerReferences"]
		if refs, ok := rawOwners.([]interface{}); ok || rawOwners == nil {
			owners := ""
			if len(refs) > 0 {
				owners = marshalField(refs)
			}
			meta.OwnerReferences = &owners
		}
		result.KubernetesResourceMeta = meta
		result.PatternResource = patternResource
	}

	if spec, ok := object.Object["spec"]; ok && spec != nil {
		result.Spec = &KubernetesResourceSpec{Attribute: marshalField(spec)}
	}
	if status, ok := object.Object["status"]; ok && status != nil {
		result.Status = &KubernetesResourceStatus{Attribute: marshalField(status)}
	}
	populateEventAttributes(&result, object.Object)
	if immutable, ok := object.Object["immutable"]; ok {
		result.Immutable = marshalField(immutable)
	}

	if objData, ok := object.Object["data"]; ok {
		result.Data = marshalOpaqueField(objData, redactSecrets)
	}
	if binaryData, ok := object.Object["binaryData"]; ok {
		result.BinaryData = marshalOpaqueField(binaryData, redactSecrets)
	}
	if stringData, ok := object.Object["stringData"]; ok {
		result.StringData = marshalOpaqueField(stringData, redactSecrets)
	}
	if objType, ok := object.Object["type"]; ok {
		result.Type = marshalField(objType)
	}
	if additional := extractAdditionalFields(object.Object, isKubernetesEvent(result.APIVersion, result.Kind)); len(additional) > 0 {
		result.AdditionalFields = marshalField(additional)
	}

	result.ClusterID = clusterID
	if processorInstance != nil {
		data, _ := object.MarshalJSON()
		_ = processorInstance.Process(data, &result, eventType)
	}
	SetID(&result)

	return result
}

// ParsePartialObjectMetadata converts a metadata-only Kubernetes object
// (*metav1.PartialObjectMetadata) into a KubernetesResource without spec,
// status, or opaque data fields. The real APIVersion and Kind are restored
// from gvk (or preserved from obj when already stamped by a cache transform)
// so SetID produces the exact same deterministic ID as ParseList.
//
// kubectl.kubernetes.io/last-applied-configuration is always dropped because
// it embeds a full copy of the applied manifest (including Secret values), and
// the input object is never mutated.
func ParsePartialObjectMetadata(
	obj *metav1.PartialObjectMetadata,
	gvk schema.GroupVersionKind,
	_ broker.EventType,
	clusterID string,
) KubernetesResource {
	if obj == nil {
		return KubernetesResource{}
	}

	apiVersion, kind := resolvePartialGVK(obj, gvk)
	meta, patternResource := buildPartialObjectMeta(obj)

	result := KubernetesResource{
		KubernetesResource: krmodel.KubernetesResource{
			APIVersion:             apiVersion,
			Kind:                   kind,
			KubernetesResourceMeta: meta,
			ClusterID:              clusterID,
			PatternResource:        patternResource,
		},
	}
	SetID(&result)
	return result
}

func resolvePartialGVK(obj *metav1.PartialObjectMetadata, gvk schema.GroupVersionKind) (apiVersion, kind string) {
	if gvk.Kind != "" {
		return gvk.GroupVersion().String(), gvk.Kind
	}
	if obj != nil && obj.Kind != "" && obj.Kind != partialObjectMetadataKind {
		return obj.APIVersion, obj.Kind
	}
	if gvk.Version != "" {
		return gvk.GroupVersion().String(), ""
	}
	return "", ""
}

func buildPartialObjectMeta(obj *metav1.PartialObjectMetadata) (*KubernetesResourceObjectMeta, *gofrsuuid.UUID) {
	labels, patternResource := extractKeyValues(obj.Labels, KindLabel)
	annotations := extractMetadataAnnotations(obj.Annotations)

	meta := &KubernetesResourceObjectMeta{
		Name:                       obj.Name,
		GenerateName:               obj.GenerateName,
		Namespace:                  obj.Namespace,
		SelfLink:                   obj.SelfLink, //nolint:staticcheck // preserved for parity with ParseList
		Uid:                        string(obj.UID),
		ResourceVersion:            obj.ResourceVersion,
		Generation:                 obj.Generation,
		CreationTimestamp:          formatMetaTime(obj.CreationTimestamp),
		DeletionTimestamp:          formatMetaTimePtr(obj.DeletionTimestamp),
		DeletionGracePeriodSeconds: cloneInt64Ptr(obj.DeletionGracePeriodSeconds),
		Labels:                     &labels,
		Annotations:                &annotations,
	}
	if len(obj.Finalizers) > 0 {
		meta.Finalizers = marshalField(obj.Finalizers)
	}
	// metadata.managedFields is intentionally NOT captured (see contract note).
	// An empty string means no owner, as in ParseList.
	owners := ""
	if len(obj.OwnerReferences) > 0 {
		owners = marshalField(obj.OwnerReferences)
	}
	meta.OwnerReferences = &owners
	return meta, patternResource
}

func extractMetadataAnnotations(raw map[string]string) []*KubernetesKeyValue {
	if len(raw) == 0 {
		return []*KubernetesKeyValue{}
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		if k == LastAppliedConfigAnnotation {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	kvs := make([]*KubernetesKeyValue, 0, len(keys))
	for _, k := range keys {
		kvs = append(kvs, &KubernetesKeyValue{
			Kind:  KindAnnotation,
			Key:   k,
			Value: raw[k],
		})
	}
	return kvs
}

func formatMetaTime(t metav1.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func formatMetaTimePtr(t *metav1.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

func isKubernetesEvent(apiVersion, kind string) bool {
	if kind != eventKind {
		return false
	}
	return apiVersion == "v1" || strings.HasPrefix(apiVersion, "events.k8s.io/")
}

func populateEventAttributes(result *KubernetesResource, obj map[string]interface{}) {
	if result == nil || !isKubernetesEvent(result.APIVersion, result.Kind) || obj == nil {
		return
	}
	if result.Spec == nil {
		if specMap := extractEventSpecMap(obj); len(specMap) > 0 {
			result.Spec = &KubernetesResourceSpec{Attribute: marshalField(specMap)}
		}
	}
	if result.Status == nil {
		if statusMap := extractEventStatusMap(obj); len(statusMap) > 0 {
			result.Status = &KubernetesResourceStatus{Attribute: marshalField(statusMap)}
		}
	}
}

func extractEventSpecMap(obj map[string]interface{}) map[string]interface{} {
	specMap := make(map[string]interface{})
	for _, key := range eventSpecKeys {
		if val, ok := obj[key]; ok && val != nil {
			specMap[key] = val
		}
	}
	return specMap
}

func extractEventStatusMap(obj map[string]interface{}) map[string]interface{} {
	statusMap := make(map[string]interface{})
	if count, ok := obj["count"]; ok && count != nil {
		statusMap["count"] = count
		return statusMap
	}
	if depCount, ok := obj["deprecatedCount"]; ok && depCount != nil {
		statusMap["count"] = depCount
		return statusMap
	}
	if series, ok := obj["series"].(map[string]interface{}); ok {
		if sc, ok := series["count"]; ok && sc != nil {
			statusMap["count"] = sc
		}
	}
	return statusMap
}

// knownTopLevelKeys lists top-level Kubernetes object keys already mapped to
// dedicated fields on KubernetesResource.
var knownTopLevelKeys = map[string]struct{}{
	"apiVersion": {},
	"kind":       {},
	"metadata":   {},
	"spec":       {},
	"status":     {},
	"immutable":  {},
	"data":       {},
	"binaryData": {},
	"stringData": {},
	"type":       {},
}

func extractAdditionalFields(obj map[string]interface{}, isEvent bool) map[string]interface{} {
	if obj == nil {
		return nil
	}
	var additional map[string]interface{}
	for key, val := range obj {
		if val == nil {
			continue
		}
		if _, known := knownTopLevelKeys[key]; known {
			continue
		}
		if isEvent && isEventTopLevelKey(key) {
			continue
		}
		if additional == nil {
			additional = make(map[string]interface{})
		}
		additional[key] = val
	}
	return additional
}

func isEventTopLevelKey(key string) bool {
	if key == "count" || key == "deprecatedCount" {
		return true
	}
	for _, k := range eventSpecKeys {
		if k == key {
			return true
		}
	}
	return false
}

func IsObject(obj KubernetesResource) bool {
	return obj.KubernetesResourceMeta != nil
}

func assignKeyValueIDs(id string, kvs []*KubernetesKeyValue) {
	for _, kv := range kvs {
		if kv == nil {
			continue
		}
		kv.ID = id
		// Use a deterministic UUIDv5 keyed by (id, kind, key) so repeated
		// ParseList calls stay byte-identical for content-hash deduplication
		// and a key keeps a stable identity when its value changes. Content
		// dedup hashes the full JSON (including Value), so value updates still
		// publish.
		kv.UniqueID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(id+"\x00"+kv.Kind+"\x00"+kv.Key)).String()
	}
}

func SetID(obj *KubernetesResource) {
	if obj != nil && IsObject(*obj) {
		id := base64.StdEncoding.EncodeToString([]byte(
			fmt.Sprintf("%s.%s.%s.%s.%s", obj.ClusterID, obj.Kind, obj.APIVersion, obj.KubernetesResourceMeta.Namespace, obj.KubernetesResourceMeta.Name),
		))
		obj.ID = id
		obj.KubernetesResourceMeta.ID = id

		if obj.KubernetesResourceMeta.Labels != nil {
			assignKeyValueIDs(id, *obj.KubernetesResourceMeta.Labels)
		}
		if obj.KubernetesResourceMeta.Annotations != nil {
			assignKeyValueIDs(id, *obj.KubernetesResourceMeta.Annotations)
		}

		if obj.Spec != nil {
			obj.Spec.ID = id
		}

		if obj.Status != nil {
			obj.Status.ID = id
		}
	}
}
