package model

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/orchestration"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	k8sKeyAPIVersion  = "apiVersion"
	k8sKeyKind        = "kind"
	k8sKeyMetadata    = "metadata"
	k8sKeyName        = "name"
	k8sKeyNamespace   = "namespace"
	k8sKeyUID         = "uid"
	k8sKeyLabels      = "labels"
	k8sKeyAnnotations = "annotations"
	k8sKeyType        = "type"
	k8sKeyData        = "data"
	k8sKeySpec        = "spec"
	k8sKeyStatus      = "status"
	k8sKeyStringData  = "stringData"
	k8sKeyBinaryData  = "binaryData"
	k8sKeyManager     = "manager"
	k8sKeyOperation   = "operation"
	k8sKeyApp         = "app"
	testKeyReason     = "reason"
	testKeyCount      = "count"
	testPodKind       = "Pod"

	testDefaultNamespace     = "default"
	testConfigMapKind        = "ConfigMap"
	testMetaAPIVersion       = "meta.k8s.io/v1"
	testAppsV1APIVersion     = "apps/v1"
	k8sKeyResourceVersion    = "resourceVersion"
	k8sKeyFinalizers         = "finalizers"
	k8sKeyImmutable          = "immutable"
	testWidgetAPIVersion     = "example.com/v1"
	testWidgetKind           = "Widget"
	testLogLevelKey          = "log_level"
	testLogLevelDebug        = "debug"
	testSecretName           = "db-creds"
	testSecretType           = "Opaque"
	testSecretKeyCert        = "cert"
	testSecretKeyPassword    = "password"
	testSecretKeyUsername    = "username"
	testSecretKeyToken       = "token"
	testSecretPasswordBase64 = "cGFzc3dvcmQ="
	testSecretUsernameBase64 = "YWRtaW4="
	testSecretPlaintextToken = "plaintext-token"
	testAppLabel             = "web"
)

// newUnstructured builds an *unstructured.Unstructured from a nested map, the
// same shape the informer delivers to ParseList.
func newUnstructured(obj map[string]interface{}) unstructured.Unstructured {
	return unstructured.Unstructured{Object: obj}
}

// TestParseList_ManagedFieldsNotCaptured is the regression test for the payload
// bloat fix: metadata.managedFields must never be captured into the published
// resource, even when the source object carries it.
func TestParseList_ManagedFieldsNotCaptured(t *testing.T) {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testConfigMapKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "cm",
			k8sKeyNamespace: testDefaultNamespace,
			"managedFields": []interface{}{
				map[string]interface{}{
					k8sKeyManager:   "kube-controller-manager",
					k8sKeyOperation: "Update",
					"fieldsV1": map[string]interface{}{
						"f:data": map[string]interface{}{},
					},
				},
			},
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.KubernetesResourceMeta == nil {
		t.Fatalf("expected metadata to be populated")
	}
	if result.KubernetesResourceMeta.ManagedFields != "" {
		t.Errorf("expected ManagedFields to be empty, got %q", result.KubernetesResourceMeta.ManagedFields)
	}
}

// TestParseList_LabelAndAnnotationValuesUnescaped asserts that label and
// annotation values are captured as decoded strings. Values that contain JSON
// escape sequences (quotes, newlines, backslashes), such as the
// kubectl.kubernetes.io/last-applied-configuration annotation, must not keep
// the escape sequences from the serialized object.
func TestParseList_LabelAndAnnotationValuesUnescaped(t *testing.T) {
	lastAppliedKey := "kubectl.kubernetes.io/last-applied-configuration"
	lastApplied := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"cm"}}` + "\n"
	description := "line one\nline \"two\" C:\\path é"

	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testConfigMapKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "cm",
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyLabels: map[string]interface{}{
				k8sKeyApp: testAppLabel,
			},
			"annotations": map[string]interface{}{
				lastAppliedKey: lastApplied,
				"description":  description,
			},
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.KubernetesResourceMeta == nil {
		t.Fatalf("expected metadata to be populated")
	}

	labels := map[string]string{}
	if result.KubernetesResourceMeta.Labels != nil {
		for _, l := range *result.KubernetesResourceMeta.Labels {
			labels[l.Key] = l.Value
		}
	}
	if labels[k8sKeyApp] != testAppLabel {
		t.Errorf("label app: got %q, want %q", labels[k8sKeyApp], testAppLabel)
	}

	annotations := map[string]string{}
	if result.KubernetesResourceMeta.Annotations != nil {
		for _, a := range *result.KubernetesResourceMeta.Annotations {
			annotations[a.Key] = a.Value
		}
	}
	want := map[string]string{
		lastAppliedKey: lastApplied,
		"description":  description,
	}
	for key, value := range want {
		if annotations[key] != value {
			t.Errorf("annotation %s: got %q, want %q", key, annotations[key], value)
		}
	}
}

// TestParseList_SecretRedactionDisabledByDefault asserts the default (env var
// unset) behavior is byte-for-byte unchanged: Secret data/stringData passes
// through exactly as it appears in the source object.
func TestParseList_SecretRedactionDisabledByDefault(t *testing.T) {
	// Ensure the env var is unset for this test regardless of ambient state.
	t.Setenv(redactSecretsEnvKey, "")

	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       "Secret",
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      testSecretName,
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeyType: testSecretType,
		k8sKeyData: map[string]interface{}{
			testSecretKeyPassword: testSecretPasswordBase64,
			testSecretKeyUsername: testSecretUsernameBase64,
		},
		k8sKeyStringData: map[string]interface{}{
			testSecretKeyToken: testSecretPlaintextToken,
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.Data == "" {
		t.Fatalf("expected Data to be populated")
	}
	assertJSONEqual(t, result.Data, map[string]string{
		testSecretKeyPassword: testSecretPasswordBase64,
		testSecretKeyUsername: testSecretUsernameBase64,
	})
	assertJSONEqual(t, result.StringData, map[string]string{
		testSecretKeyToken: testSecretPlaintextToken,
	})
}

// TestParseList_SecretRedactionEnabled asserts that when the opt-in env var is
// set, Secret data/stringData/binaryData VALUES are redacted while the KEYS are
// preserved.
func TestParseList_SecretRedactionEnabled(t *testing.T) {
	t.Setenv(redactSecretsEnvKey, "true")

	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       "Secret",
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      testSecretName,
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeyType: testSecretType,
		k8sKeyData: map[string]interface{}{
			testSecretKeyPassword: testSecretPasswordBase64,
			testSecretKeyUsername: testSecretUsernameBase64,
		},
		k8sKeyStringData: map[string]interface{}{
			testSecretKeyToken: testSecretPlaintextToken,
		},
		k8sKeyBinaryData: map[string]interface{}{
			testSecretKeyCert: "YmluYXJ5",
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	assertJSONEqual(t, result.Data, map[string]string{
		testSecretKeyPassword: redactedSecretPlaceholder,
		testSecretKeyUsername: redactedSecretPlaceholder,
	})
	assertJSONEqual(t, result.StringData, map[string]string{
		testSecretKeyToken: redactedSecretPlaceholder,
	})
	assertJSONEqual(t, result.BinaryData, map[string]string{
		testSecretKeyCert: redactedSecretPlaceholder,
	})
}

// TestParseList_RedactionEnabledLeavesConfigMapUntouched asserts that redaction
// is scoped to Secret resources only: a ConfigMap's data is passed through even
// when redaction is enabled.
func TestParseList_RedactionEnabledLeavesConfigMapUntouched(t *testing.T) {
	t.Setenv(redactSecretsEnvKey, "true")

	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testConfigMapKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "app-config",
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeyData: map[string]interface{}{
			testLogLevelKey: testLogLevelDebug,
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	assertJSONEqual(t, result.Data, map[string]string{
		testLogLevelKey: testLogLevelDebug,
	})
}

const testSecretLastApplied = `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"db-creds","namespace":"default"},` +
	`"type":"Opaque","data":{"password":"cGFzc3dvcmQ="},"stringData":{"token":"plaintext-token"},"binaryData":{"cert":"YmluYXJ5"}}`

// newSecretWithLastApplied returns a Secret as kubectl apply leaves it, with
// the applied manifest stored in the last-applied-configuration annotation.
func newSecretWithLastApplied(annotation string) unstructured.Unstructured {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       secretKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      testSecretName,
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeyType: testSecretType,
		k8sKeyData: map[string]interface{}{
			testSecretKeyPassword: testSecretPasswordBase64,
		},
	})
	obj.SetAnnotations(map[string]string{LastAppliedConfigAnnotation: annotation, "team": "payments"})
	return obj
}

func annotationValues(result KubernetesResource) map[string]string {
	values := map[string]string{}
	if result.KubernetesResourceMeta.Annotations != nil {
		for _, a := range *result.KubernetesResourceMeta.Annotations {
			values[a.Key] = a.Value
		}
	}
	return values
}

// TestParseList_SecretRedactionCoversLastAppliedConfiguration asserts that
// redaction also reaches the kubectl.kubernetes.io/last-applied-configuration
// annotation. kubectl apply stores the whole applied manifest there, so without
// this the Secret's data, and its stringData in plain text, would still be
// published in the annotation after the data fields themselves are redacted.
func TestParseList_SecretRedactionCoversLastAppliedConfiguration(t *testing.T) {
	t.Setenv(redactSecretsEnvKey, "true")

	annotations := annotationValues(ParseList(newSecretWithLastApplied(testSecretLastApplied), broker.Add, "cluster-1"))
	got := annotations[LastAppliedConfigAnnotation]

	for _, secret := range []string{testSecretPasswordBase64, testSecretPlaintextToken, "YmluYXJ5"} {
		if strings.Contains(got, secret) {
			t.Errorf("last-applied-configuration still contains Secret value %q: %s", secret, got)
		}
	}

	var manifest map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got), &manifest); err != nil {
		t.Fatalf("redacted annotation is not valid JSON: %v (%q)", err, got)
	}
	assertJSONEqual(t, string(manifest[k8sKeyData]), map[string]string{testSecretKeyPassword: redactedSecretPlaceholder})
	assertJSONEqual(t, string(manifest[k8sKeyStringData]), map[string]string{testSecretKeyToken: redactedSecretPlaceholder})
	assertJSONEqual(t, string(manifest[k8sKeyBinaryData]), map[string]string{testSecretKeyCert: redactedSecretPlaceholder})
	if string(manifest[k8sKeyKind]) != `"Secret"` || string(manifest[k8sKeyType]) != `"Opaque"` {
		t.Errorf("non-secret fields of the manifest should be kept, got %s", got)
	}
	if annotations["team"] != "payments" {
		t.Errorf("other annotations should be untouched, got %q", annotations["team"])
	}
}

func TestParseList_SecretRedactionReplacesUnparseableLastApplied(t *testing.T) {
	t.Setenv(redactSecretsEnvKey, "true")

	annotations := annotationValues(ParseList(newSecretWithLastApplied(`not json, password=hunter2`), broker.Add, "cluster-1"))
	if got := annotations[LastAppliedConfigAnnotation]; got != redactedSecretPlaceholder {
		t.Errorf("got %q, want %q", got, redactedSecretPlaceholder)
	}
}

func TestParseList_LastAppliedUnchangedWithoutRedaction(t *testing.T) {
	t.Setenv(redactSecretsEnvKey, "")

	annotations := annotationValues(ParseList(newSecretWithLastApplied(testSecretLastApplied), broker.Add, "cluster-1"))
	if got := annotations[LastAppliedConfigAnnotation]; got != testSecretLastApplied {
		t.Errorf("annotation should pass through unchanged, got %q", got)
	}
}

func TestParseList_RedactionLeavesConfigMapLastAppliedUntouched(t *testing.T) {
	t.Setenv(redactSecretsEnvKey, "true")

	const cmLastApplied = `{"apiVersion":"v1","kind":"ConfigMap","data":{"log_level":"debug"}}`
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testConfigMapKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "app-config",
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeyData: map[string]interface{}{testLogLevelKey: testLogLevelDebug},
	})
	obj.SetAnnotations(map[string]string{LastAppliedConfigAnnotation: cmLastApplied})

	annotations := annotationValues(ParseList(obj, broker.Add, "cluster-1"))
	if got := annotations[LastAppliedConfigAnnotation]; got != cmLastApplied {
		t.Errorf("ConfigMap annotation should pass through unchanged, got %q", got)
	}
}

func TestRedactSecretsEnabled(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{"", false},
		{"false", false},
		{"0", false},
		{"no", false},
		{"true", true},
		{"TRUE", true},
		{"True", true},
		{"1", true},
	}

	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv(redactSecretsEnvKey, tc.value)
			if got := redactSecretsEnabled(); got != tc.want {
				t.Errorf("redactSecretsEnabled() with %q = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestRedactSecretData(t *testing.T) {
	t.Run("redacts values preserving keys", func(t *testing.T) {
		out := redactSecretData([]byte(`{"password":"cGFzcw==","username":"YWRtaW4="}`))
		assertJSONEqual(t, out, map[string]string{
			testSecretKeyPassword: redactedSecretPlaceholder,
			testSecretKeyUsername: redactedSecretPlaceholder,
		})
	})

	t.Run("empty input is returned unchanged", func(t *testing.T) {
		if out := redactSecretData(nil); out != "" {
			t.Errorf("expected empty string, got %q", out)
		}
	})

	t.Run("malformed json is returned unchanged", func(t *testing.T) {
		in := []byte(`{not-json`)
		if out := redactSecretData(in); out != string(in) {
			t.Errorf("expected input returned unchanged, got %q", out)
		}
	})

	t.Run("empty object stays empty object", func(t *testing.T) {
		if out := redactSecretData([]byte(`{}`)); out != `{}` {
			t.Errorf("expected {}, got %q", out)
		}
	})
}

// TestParseList_NullSpecAndStatusDoesNotPanic verifies that resources carrying
// a JSON null spec or status do not cause a nil pointer panic in ParseList.
func TestParseList_NullSpecAndStatusDoesNotPanic(t *testing.T) {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: testWidgetAPIVersion,
		k8sKeyKind:       testWidgetKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "w",
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeySpec:   nil,
		k8sKeyStatus: nil,
	})

	var result KubernetesResource
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("ParseList panicked on null spec/status: %v", r)
			}
		}()
		result = ParseList(obj, broker.Add, "cluster-1")
	}()

	if result.Spec != nil {
		t.Errorf("expected Spec to stay nil for a null spec, got %+v", result.Spec)
	}
	if result.Status != nil {
		t.Errorf("expected Status to stay nil for a null status, got %+v", result.Status)
	}
}

// TestParseList_NullOrMissingMetadataDoesNotPanic verifies that resources with
// a JSON null or omitted metadata block do not cause a nil pointer panic in
// ParseList.
func TestParseList_NullOrMissingMetadataDoesNotPanic(t *testing.T) {
	cases := []struct {
		name string
		obj  map[string]interface{}
	}{
		{
			name: "null metadata",
			obj: map[string]interface{}{
				k8sKeyAPIVersion: testWidgetAPIVersion,
				k8sKeyKind:       testWidgetKind,
				k8sKeyMetadata:   nil,
			},
		},
		{
			name: "missing metadata",
			obj: map[string]interface{}{
				k8sKeyAPIVersion: testWidgetAPIVersion,
				k8sKeyKind:       testWidgetKind,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var result KubernetesResource
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("ParseList panicked on %s: %v", tc.name, r)
					}
				}()
				result = ParseList(newUnstructured(tc.obj), broker.Add, "cluster-1")
			}()

			if result.KubernetesResourceMeta != nil {
				t.Errorf("expected KubernetesResourceMeta to stay nil for %s, got %+v", tc.name, result.KubernetesResourceMeta)
			}
			if IsObject(result) {
				t.Errorf("expected IsObject(result) to be false for %s", tc.name)
			}
		})
	}
}

// TestParseList_NonNullSpecAndStatusStillPopulated asserts the nil guards do
// not change behavior for regular objects: an object-valued spec/status is
// still captured into the Spec/Status attributes.
func TestParseList_NonNullSpecAndStatusStillPopulated(t *testing.T) {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testPodKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "p",
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeySpec:   map[string]interface{}{"restartPolicy": "Always"},
		k8sKeyStatus: map[string]interface{}{"phase": "Running"},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.Spec == nil {
		t.Fatalf("expected Spec to be populated for an object-valued spec")
	}
	if !strings.Contains(result.Spec.Attribute, `"restartPolicy":"Always"`) {
		t.Errorf("unexpected Spec attribute: %q", result.Spec.Attribute)
	}
	if result.Status == nil {
		t.Fatalf("expected Status to be populated for an object-valued status")
	}
	if !strings.Contains(result.Status.Attribute, `"phase":"Running"`) {
		t.Errorf("unexpected Status attribute: %q", result.Status.Attribute)
	}
}

// TestParseList_UUIDLabelString asserts that a valid UUID string in the
// design.meshery.io/id label is correctly parsed into PatternResource.
func TestParseList_UUIDLabelString(t *testing.T) {
	uuidString := "550e8400-e29b-41d4-a716-446655440000"

	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: testWidgetAPIVersion,
		k8sKeyKind:       testWidgetKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "w",
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyLabels: map[string]interface{}{
				orchestration.ResourceSourceDesignIdLabelKey: uuidString,
			},
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.PatternResource == nil {
		t.Error("expected PatternResource to be non-nil when label has UUID string")
		return
	}

	expectedUUID, err := uuid.Parse(uuidString)
	if err != nil {
		t.Fatalf("failed to parse UUID string: %v", err)
	}

	if result.PatternResource.String() != expectedUUID.String() {
		t.Errorf("PatternResource = %s, expected %s", result.PatternResource.String(), expectedUUID.String())
	}
}

// TestParseList_InvalidUUIDLabelString asserts that a malformed UUID string in the
// design.meshery.io/id label leaves PatternResource as nil rather than silently
// assigning a zero UUID.
func TestParseList_InvalidUUIDLabelString(t *testing.T) {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: testWidgetAPIVersion,
		k8sKeyKind:       testWidgetKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "w",
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyLabels: map[string]interface{}{
				orchestration.ResourceSourceDesignIdLabelKey: "not-a-uuid",
			},
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.PatternResource != nil {
		t.Errorf("PatternResource = %s, expected nil for invalid UUID label", result.PatternResource.String())
	}
}

// TestParseList_PopulatesDeterministicIDs verifies that ParseList calls SetID
// so published resources carry a stable non-empty ID across sub-structs and
// produce byte-identical JSON across repeated conversions (preserving
// ContentDeduplicatorWriter stability).
func TestParseList_PopulatesDeterministicIDs(t *testing.T) {
	const (
		clusterID     = "cluster-1"
		resourceName  = "api"
		annotationKey = "note"
	)
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: testWidgetAPIVersion,
		k8sKeyKind:       testWidgetKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      resourceName,
			k8sKeyNamespace: testDefaultNamespace,
			k8sKeyLabels: map[string]interface{}{
				k8sKeyApp: testAppLabel,
			},
			k8sKeyAnnotations: map[string]interface{}{
				annotationKey: "note-value",
			},
		},
		k8sKeySpec:   map[string]interface{}{"enabled": true},
		k8sKeyStatus: map[string]interface{}{"ready": true},
	})

	wantID := base64.StdEncoding.EncodeToString([]byte(
		clusterID + "." + testWidgetKind + "." + testWidgetAPIVersion + "." + testDefaultNamespace + "." + resourceName,
	))

	first := ParseList(obj, broker.Add, clusterID)
	second := ParseList(obj, broker.Update, clusterID)

	assertResourceIDs(t, first, wantID)
	assertParseListJSONIdentical(t, first, second)
}

func assertResourceIDs(t *testing.T, res KubernetesResource, wantID string) {
	t.Helper()
	if res.ID != wantID || res.KubernetesResourceMeta.ID != wantID {
		t.Fatalf("got IDs (%q, %q), want %q", res.ID, res.KubernetesResourceMeta.ID, wantID)
	}
	if res.Spec.ID != wantID || res.Status.ID != wantID {
		t.Fatalf("got spec/status IDs (%q, %q), want %q", res.Spec.ID, res.Status.ID, wantID)
	}
	var labelSlice, annotationSlice []*KubernetesKeyValue
	if res.KubernetesResourceMeta.Labels != nil {
		labelSlice = *res.KubernetesResourceMeta.Labels
	}
	if res.KubernetesResourceMeta.Annotations != nil {
		annotationSlice = *res.KubernetesResourceMeta.Annotations
	}
	labelUID := assertSingleKeyValueID(t, "label", labelSlice, wantID)
	annotationUID := assertSingleKeyValueID(t, "annotation", annotationSlice, wantID)
	if labelUID == annotationUID {
		t.Fatal("label and annotation UniqueID must differ")
	}
}

func assertSingleKeyValueID(t *testing.T, kind string, kvs []*KubernetesKeyValue, wantID string) string {
	t.Helper()
	if len(kvs) != 1 {
		t.Fatalf("expected 1 %s entry, got %d", kind, len(kvs))
	}
	if kvs[0].ID != wantID || kvs[0].UniqueID == "" {
		t.Fatalf("unexpected %s IDs: %+v", kind, kvs[0])
	}
	return kvs[0].UniqueID
}

func assertParseListJSONIdentical(t *testing.T, first, second KubernetesResource) {
	t.Helper()
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal first: %v", err)
	}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal second: %v", err)
	}
	if string(firstJSON) != string(secondJSON) {
		t.Fatalf("repeated ParseList JSON differed:\nfirst:  %s\nsecond: %s", firstJSON, secondJSON)
	}
}

func TestParseList_MissingMetadataLeavesIDEmpty(t *testing.T) {
	result := ParseList(newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: testWidgetAPIVersion,
		k8sKeyKind:       testWidgetKind,
	}), broker.Add, "cluster-1")

	if result.ID != "" {
		t.Fatalf("result.ID = %q, want empty when metadata is missing", result.ID)
	}
}

func TestAssignKeyValueIDs_SkipsNilEntries(t *testing.T) {
	kv := &KubernetesKeyValue{Kind: KindLabel, Key: k8sKeyApp, Value: testAppLabel}
	assignKeyValueIDs("res-id", []*KubernetesKeyValue{nil, kv})

	if kv.ID != "res-id" || kv.UniqueID == "" {
		t.Fatalf("unexpected key/value after assignKeyValueIDs: %+v", kv)
	}
}

// TestParseList_KeyValueUniqueIDStableAcrossValueChange pins identity-of-key
// semantics: changing a label or annotation value keeps the same UniqueID,
// while the serialized JSON still changes so content-hash deduplication
// forwards the update.
func TestParseList_KeyValueUniqueIDStableAcrossValueChange(t *testing.T) {
	const (
		clusterID     = "cluster-1"
		resourceName  = "api"
		annotationKey = "note"
	)
	build := func(labelVal, annotationVal string) KubernetesResource {
		return ParseList(newUnstructured(map[string]interface{}{
			k8sKeyAPIVersion: testWidgetAPIVersion,
			k8sKeyKind:       testWidgetKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:        resourceName,
				k8sKeyNamespace:   testDefaultNamespace,
				k8sKeyLabels:      map[string]interface{}{k8sKeyApp: labelVal},
				k8sKeyAnnotations: map[string]interface{}{annotationKey: annotationVal},
			},
		}), broker.Update, clusterID)
	}

	before := build("v1", "old-note")
	after := build("v2", "new-note")

	if before.ID != after.ID {
		t.Fatalf("resource ID changed across value update: %q vs %q", before.ID, after.ID)
	}
	if (*before.KubernetesResourceMeta.Labels)[0].UniqueID != (*after.KubernetesResourceMeta.Labels)[0].UniqueID {
		t.Fatalf("label UniqueID changed across value update: %q vs %q",
			(*before.KubernetesResourceMeta.Labels)[0].UniqueID, (*after.KubernetesResourceMeta.Labels)[0].UniqueID)
	}
	if (*before.KubernetesResourceMeta.Annotations)[0].UniqueID != (*after.KubernetesResourceMeta.Annotations)[0].UniqueID {
		t.Fatalf("annotation UniqueID changed across value update: %q vs %q",
			(*before.KubernetesResourceMeta.Annotations)[0].UniqueID, (*after.KubernetesResourceMeta.Annotations)[0].UniqueID)
	}

	beforeJSON, err := json.Marshal(before)
	if err != nil {
		t.Fatalf("marshal before: %v", err)
	}
	afterJSON, err := json.Marshal(after)
	if err != nil {
		t.Fatalf("marshal after: %v", err)
	}
	if string(beforeJSON) == string(afterJSON) {
		t.Fatal("serialized JSON did not change after label/annotation value update")
	}
}

// assertJSONEqual compares a JSON string against an expected key/value map,
// tolerating key-ordering differences that json.Marshal does not guarantee.
func assertJSONEqual(t *testing.T, got string, want map[string]string) {
	t.Helper()

	var gotMap map[string]string
	if err := json.Unmarshal([]byte(got), &gotMap); err != nil {
		t.Fatalf("failed to unmarshal %q: %v", got, err)
	}
	if len(gotMap) != len(want) {
		t.Fatalf("map length mismatch: got %v, want %v", gotMap, want)
	}
	for k, v := range want {
		if gotMap[k] != v {
			t.Errorf("key %q: got %q, want %q", k, gotMap[k], v)
		}
	}
}

func BenchmarkParseList_Deployment(b *testing.B) {
	obj := unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: "apps/v1",
			k8sKeyKind:       "Deployment",
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:          "web-app",
				k8sKeyNamespace:     "production",
				k8sKeyUID:           "12345678-1234-1234-1234-1234567890ab",
				"resourceVersion":   "987654",
				"generation":        int64(3),
				"creationTimestamp": "2026-01-01T00:00:00Z",
				"labels": map[string]interface{}{
					k8sKeyApp: testAppLabel,
					"env":     "prod",
					"version": "v1.2.3",
				},
				"annotations": map[string]interface{}{
					"deployment.kubernetes.io/revision": "3",
				},
				"finalizers": []interface{}{"foregroundDeletion"},
				"managedFields": []interface{}{
					map[string]interface{}{k8sKeyManager: "kubectl", k8sKeyOperation: "Apply"},
					map[string]interface{}{k8sKeyManager: "kube-controller-manager", k8sKeyOperation: "Update"},
				},
			},
			"spec": map[string]interface{}{
				"replicas": int64(3),
				"selector": map[string]interface{}{
					"matchLabels": map[string]interface{}{k8sKeyApp: testAppLabel},
				},
			},
			"status": map[string]interface{}{
				"availableReplicas": int64(3),
				"readyReplicas":     int64(3),
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ParseList(obj, broker.Add, "cluster-1")
	}
}

const wantJSONNull = "null"

func TestParseList_PreservesMetadataLifecycleFields(t *testing.T) {
	obj := unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: testWidgetAPIVersion,
			k8sKeyKind:       testWidgetKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:                   "my-widget-abc",
				"generateName":               "my-widget-",
				k8sKeyNamespace:              "default",
				"selfLink":                   "/apis/example.com/v1/namespaces/default/widgets/my-widget-abc",
				"clusterName":                "prod-cluster",
				"deletionTimestamp":          "2026-12-10T12:00:00Z",
				"deletionGracePeriodSeconds": int64(30),
			},
		},
	}

	got := ParseList(obj, broker.Update, "cluster-1")
	if got.KubernetesResourceMeta == nil {
		t.Fatal("expected KubernetesResourceMeta to be populated")
	}
	m := got.KubernetesResourceMeta
	if m.GenerateName != "my-widget-" {
		t.Errorf("GenerateName = %q, want %q", m.GenerateName, "my-widget-")
	}
	if m.SelfLink != "/apis/example.com/v1/namespaces/default/widgets/my-widget-abc" {
		t.Errorf("SelfLink = %q", m.SelfLink)
	}
	if m.ClusterName != "prod-cluster" {
		t.Errorf("ClusterName = %q, want %q", m.ClusterName, "prod-cluster")
	}
	if m.DeletionTimestamp != "2026-12-10T12:00:00Z" {
		t.Errorf("DeletionTimestamp = %q", m.DeletionTimestamp)
	}
	if m.DeletionGracePeriodSeconds == nil || *m.DeletionGracePeriodSeconds != 30 {
		t.Errorf("DeletionGracePeriodSeconds = %v, want 30", m.DeletionGracePeriodSeconds)
	}
}

func TestParseList_OwnerReferences(t *testing.T) {
	const (
		ownerReferencesKey = "ownerReferences"
		noOwner            = `"ownerReferences":""`
		notKnown           = `"ownerReferences":null`
	)
	owners := func(s string) *string { return &s }
	tests := []struct {
		name     string
		metadata map[string]interface{}
		want     *string // nil tells Meshery that ownership is not known
		wantJSON string
	}{
		{"absent", map[string]interface{}{}, owners(""), noOwner},
		{"null", map[string]interface{}{ownerReferencesKey: nil}, owners(""), noOwner},
		{"empty list", map[string]interface{}{ownerReferencesKey: []interface{}{}}, owners(""), noOwner},
		{"malformed string", map[string]interface{}{ownerReferencesKey: "rs"}, nil, notKnown},
		{"malformed map", map[string]interface{}{ownerReferencesKey: map[string]interface{}{"uid": "rs-uid"}}, nil, notKnown},
		{
			"owned",
			map[string]interface{}{ownerReferencesKey: []interface{}{
				map[string]interface{}{k8sKeyKind: "ReplicaSet", "uid": "rs-uid", "controller": true},
			}},
			owners(`[{"controller":true,"kind":"ReplicaSet","uid":"rs-uid"}]`),
			`"ownerReferences":"[{\"controller\":true,\"kind\":\"ReplicaSet\",\"uid\":\"rs-uid\"}]"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.metadata[k8sKeyName] = "w"
			got := ParseList(unstructured.Unstructured{Object: map[string]interface{}{
				k8sKeyAPIVersion: testWidgetAPIVersion,
				k8sKeyKind:       testWidgetKind,
				k8sKeyMetadata:   tt.metadata,
			}}, broker.Add, "cluster-1")

			gotOwners := got.KubernetesResourceMeta.OwnerReferences
			switch {
			case (gotOwners == nil) != (tt.want == nil):
				t.Errorf("OwnerReferences is nil = %t, want %t", gotOwners == nil, tt.want == nil)
			case gotOwners != nil && *gotOwners != *tt.want:
				t.Errorf("OwnerReferences = %q, want %q", *gotOwners, *tt.want)
			}
			wire, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(wire), tt.wantJSON) {
				t.Errorf("message does not contain %s: %s", tt.wantJSON, wire)
			}
		})
	}
}

func TestParseList_PreservesNullAndTypedOpaqueFields(t *testing.T) {
	nullObj := unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: testWidgetAPIVersion,
			k8sKeyKind:       testWidgetKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:   "w-null",
				"finalizers": nil,
			},
			k8sKeyData:       nil,
			k8sKeyBinaryData: nil,
			k8sKeyStringData: nil,
			"immutable":      nil,
		},
	}

	gotNull := ParseList(nullObj, broker.Update, "cluster-1")
	if gotNull.KubernetesResourceMeta.Finalizers != wantJSONNull {
		t.Errorf("Finalizers = %q, want %q", gotNull.KubernetesResourceMeta.Finalizers, wantJSONNull)
	}
	for field, val := range map[string]string{
		k8sKeyData:       gotNull.Data,
		k8sKeyBinaryData: gotNull.BinaryData,
		k8sKeyStringData: gotNull.StringData,
		"immutable":      gotNull.Immutable,
	} {
		if val != wantJSONNull {
			t.Errorf("%s = %q, want %q", field, val, wantJSONNull)
		}
	}

	typedObj := unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: testWidgetAPIVersion,
			k8sKeyKind:       testWidgetKind,
			"data":           "hello",
			"type":           7,
		},
	}
	gotTyped := ParseList(typedObj, broker.Add, "cluster-1")
	if gotTyped.Data != "hello" {
		t.Errorf("Data = %q, want %q", gotTyped.Data, "hello")
	}
	if gotTyped.Type != "7" {
		t.Errorf("Type = %q, want %q", gotTyped.Type, "7")
	}
}

func assertEventSpec(t *testing.T, result KubernetesResource, wantReason, wantMsgKey, wantMsg, wantType, wantRefKey string) {
	t.Helper()
	if result.Spec == nil || result.Spec.Attribute == "" {
		t.Fatalf("expected Spec.Attribute to be populated for Event")
	}
	if result.Spec.ID != result.ID {
		t.Errorf("Spec.ID = %q, want %q", result.Spec.ID, result.ID)
	}
	var specMap map[string]interface{}
	if err := json.Unmarshal([]byte(result.Spec.Attribute), &specMap); err != nil {
		t.Fatalf("unmarshal Spec.Attribute: %v", err)
	}
	if specMap["reason"] != wantReason {
		t.Errorf("reason = %v, want %q", specMap["reason"], wantReason)
	}
	if specMap[wantMsgKey] != wantMsg {
		t.Errorf("%s = %v, want %q", wantMsgKey, specMap[wantMsgKey], wantMsg)
	}
	if specMap[k8sKeyType] != wantType {
		t.Errorf("type = %v, want %q", specMap[k8sKeyType], wantType)
	}
	if _, ok := specMap[wantRefKey].(map[string]interface{}); !ok {
		t.Errorf("expected %s object in Spec.Attribute, got %T", wantRefKey, specMap[wantRefKey])
	}
}

func assertEventStatus(t *testing.T, result KubernetesResource, wantCount float64) {
	t.Helper()
	if result.Status == nil || result.Status.Attribute == "" {
		t.Fatalf("expected Status.Attribute to carry Event count")
	}
	if result.Status.ID != result.ID {
		t.Errorf("Status.ID = %q, want %q", result.Status.ID, result.ID)
	}
	var statusMap map[string]interface{}
	if err := json.Unmarshal([]byte(result.Status.Attribute), &statusMap); err != nil {
		t.Fatalf("unmarshal Status.Attribute: %v", err)
	}
	if statusMap["count"] != wantCount {
		t.Errorf("Status count = %v, want %v", statusMap["count"], wantCount)
	}
}

func TestParseList_PreservesEventsV1Fields(t *testing.T) {
	const (
		testEventReason = "Scheduled"
		testEventNote   = "Successfully assigned default/web-0 to node-a"
		testEventType   = "Normal"
		testPodKind     = "Pod"
	)

	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "events.k8s.io/v1",
		k8sKeyKind:       eventKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "web-0.17a",
			k8sKeyNamespace: testDefaultNamespace,
		},
		testKeyReason:         testEventReason,
		"note":                testEventNote,
		k8sKeyType:            testEventType,
		"action":              "Binding",
		"reportingController": "default-scheduler",
		"regarding": map[string]interface{}{
			k8sKeyKind:      testPodKind,
			k8sKeyName:      "web-0",
			k8sKeyNamespace: testDefaultNamespace,
		},
		"series": map[string]interface{}{
			testKeyCount:       int64(3),
			"lastObservedTime": "2026-12-24T10:00:00Z",
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")
	assertEventSpec(t, result, testEventReason, "note", testEventNote, testEventType, "regarding")
	assertEventStatus(t, result, 3)
}

func TestParseList_PreservesCoreV1EventFields(t *testing.T) {
	const (
		testEventReason = "BackOff"
		testEventMsg    = "Back-off restarting failed container"
		testEventType   = "Warning"
		testPodKind     = "Pod"
	)

	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       eventKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "web-0.17b",
			k8sKeyNamespace: testDefaultNamespace,
		},
		testKeyReason: testEventReason,
		"message":     testEventMsg,
		k8sKeyType:    testEventType,
		"involvedObject": map[string]interface{}{
			k8sKeyKind:      testPodKind,
			k8sKeyName:      "web-0",
			k8sKeyNamespace: testDefaultNamespace,
		},
		testKeyCount: int64(5),
	})

	result := ParseList(obj, broker.Add, "cluster-1")
	assertEventSpec(t, result, testEventReason, "message", testEventMsg, testEventType, "involvedObject")
	assertEventStatus(t, result, 5)
}

func TestParseList_MinimalEventLeavesNilSpecAndStatus(t *testing.T) {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "events.k8s.io/v1",
		k8sKeyKind:       eventKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "empty-event",
			k8sKeyNamespace: testDefaultNamespace,
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")
	if result.Spec != nil {
		t.Errorf("expected nil Spec for minimal Event, got %+v", result.Spec)
	}
	if result.Status != nil {
		t.Errorf("expected nil Status for minimal Event, got %+v", result.Status)
	}
}

func TestParseList_CustomEventCRDNotTreatedAsK8sEvent(t *testing.T) {
	const testCustomEventType = "release"
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: testWidgetAPIVersion,
		k8sKeyKind:       eventKind,
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "custom-release-event",
			k8sKeyNamespace: testDefaultNamespace,
		},
		k8sKeyType:    testCustomEventType,
		testKeyReason: "promoted",
		testKeyCount:  int64(2),
	})

	result := ParseList(obj, broker.Add, "cluster-1")
	if result.Spec != nil {
		t.Errorf("expected nil Spec for custom CRD named Event, got %+v", result.Spec)
	}
	if result.Status != nil {
		t.Errorf("expected nil Status for custom CRD named Event, got %+v", result.Status)
	}
	if result.Type != testCustomEventType {
		t.Errorf("Type = %q, want %q", result.Type, testCustomEventType)
	}
}

func TestParsePartialObjectMetadata_SameIDAndMetadataParity(t *testing.T) {
	const (
		clusterID     = "cluster-meta-1"
		designID      = "11111111-2222-3333-4444-555555555555"
		createdRFC    = "2026-12-10T10:00:00Z"
		deletedRFC    = "2026-12-10T12:00:00Z"
		replicaSetGVK = "ReplicaSet"
	)

	createdAt := mustParseTestTime(t, createdRFC)
	deletedAt := mustParseTestTime(t, deletedRFC)
	grace := int64(30)

	cases := []struct {
		name string
		gvk  schema.GroupVersionKind
		full unstructured.Unstructured
		pom  *metav1.PartialObjectMetadata
	}{
		{
			name: testConfigMapKind,
			gvk:  schema.GroupVersionKind{Group: "", Version: "v1", Kind: testConfigMapKind},
			full: newUnstructured(map[string]interface{}{
				k8sKeyAPIVersion: "v1",
				k8sKeyKind:       testConfigMapKind,
				k8sKeyMetadata: map[string]interface{}{
					k8sKeyName:                   "app-cfg",
					"generateName":               "app-cfg-",
					k8sKeyNamespace:              testDefaultNamespace,
					"selfLink":                   "/api/v1/namespaces/default/configmaps/app-cfg",
					k8sKeyUID:                    "uid-cm-1",
					k8sKeyResourceVersion:        "42",
					"generation":                 int64(3),
					"creationTimestamp":          createdRFC,
					"deletionTimestamp":          deletedRFC,
					"deletionGracePeriodSeconds": grace,
					k8sKeyFinalizers:             []interface{}{"finalizer.example.io/cleanup"},
					"ownerReferences": []interface{}{
						map[string]interface{}{
							k8sKeyAPIVersion: testAppsV1APIVersion,
							k8sKeyKind:       discoveredResourceTestKind,
							k8sKeyName:       testAppLabel,
							k8sKeyUID:        "uid-deploy-1",
						},
					},
					k8sKeyLabels: map[string]interface{}{
						k8sKeyApp: testAppLabel,
						orchestration.ResourceSourceDesignIdLabelKey: designID,
					},
					k8sKeyAnnotations: map[string]interface{}{
						"custom.io/note": "keep-me",
					},
				},
				k8sKeyImmutable: true,
				k8sKeyData: map[string]interface{}{
					testLogLevelKey: testLogLevelDebug,
				},
				k8sKeyBinaryData: map[string]interface{}{
					"blob": "AQID",
				},
			}),
			pom: &metav1.PartialObjectMetadata{
				TypeMeta: metav1.TypeMeta{
					APIVersion: testMetaAPIVersion,
					Kind:       partialObjectMetadataKind,
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:                       "app-cfg",
					GenerateName:               "app-cfg-",
					Namespace:                  testDefaultNamespace,
					SelfLink:                   "/api/v1/namespaces/default/configmaps/app-cfg", //nolint:staticcheck // parity test for deprecated field
					UID:                        types.UID("uid-cm-1"),
					ResourceVersion:            "42",
					Generation:                 3,
					CreationTimestamp:          metav1.NewTime(createdAt),
					DeletionTimestamp:          &metav1.Time{Time: deletedAt},
					DeletionGracePeriodSeconds: &grace,
					Finalizers:                 []string{"finalizer.example.io/cleanup"},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: testAppsV1APIVersion,
							Kind:       discoveredResourceTestKind,
							Name:       testAppLabel,
							UID:        types.UID("uid-deploy-1"),
						},
					},
					Labels: map[string]string{
						k8sKeyApp: testAppLabel,
						orchestration.ResourceSourceDesignIdLabelKey: designID,
					},
					Annotations: map[string]string{
						"custom.io/note": "keep-me",
					},
					ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
				},
			},
		},
		{
			name: replicaSetGVK,
			gvk:  schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: replicaSetGVK},
			full: newUnstructured(map[string]interface{}{
				k8sKeyAPIVersion: testAppsV1APIVersion,
				k8sKeyKind:       replicaSetGVK,
				k8sKeyMetadata: map[string]interface{}{
					k8sKeyName:            "web-abc123",
					k8sKeyNamespace:       testDefaultNamespace,
					k8sKeyUID:             "uid-rs-1",
					k8sKeyResourceVersion: "99",
					k8sKeyLabels:          map[string]interface{}{k8sKeyApp: testAppLabel},
				},
				k8sKeySpec:   map[string]interface{}{"replicas": int64(3)},
				k8sKeyStatus: map[string]interface{}{"readyReplicas": int64(3)},
			}),
			pom: &metav1.PartialObjectMetadata{
				TypeMeta: metav1.TypeMeta{
					APIVersion: testMetaAPIVersion,
					Kind:       partialObjectMetadataKind,
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:            "web-abc123",
					Namespace:       testDefaultNamespace,
					UID:             types.UID("uid-rs-1"),
					ResourceVersion: "99",
					Labels:          map[string]string{k8sKeyApp: testAppLabel},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fullRes := ParseList(tc.full, broker.Add, clusterID)
			shallowRes := ParsePartialObjectMetadata(tc.pom, tc.gvk, broker.Add, clusterID)
			assertPartialParity(t, fullRes, shallowRes)
		})
	}
}

func mustParseTestTime(t *testing.T, raw string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("parse time %q: %v", raw, err)
	}
	return parsed
}

func assertPartialParity(t *testing.T, fullRes, shallowRes KubernetesResource) {
	t.Helper()
	if shallowRes.ID != fullRes.ID {
		t.Fatalf("ID mismatch: shallow=%q full=%q", shallowRes.ID, fullRes.ID)
	}
	if shallowRes.APIVersion != fullRes.APIVersion || shallowRes.Kind != fullRes.Kind {
		t.Fatalf("GVK mismatch: shallow=%s/%s full=%s/%s", shallowRes.APIVersion, shallowRes.Kind, fullRes.APIVersion, fullRes.Kind)
	}
	assertShallowFieldsEmpty(t, shallowRes)
	assertMetadataJSONEqual(t, fullRes.KubernetesResourceMeta, shallowRes.KubernetesResourceMeta)
	if (fullRes.PatternResource == nil) != (shallowRes.PatternResource == nil) ||
		(fullRes.PatternResource != nil && *fullRes.PatternResource != *shallowRes.PatternResource) {
		t.Errorf("PatternResource mismatch: shallow=%v full=%v", shallowRes.PatternResource, fullRes.PatternResource)
	}
}

func assertShallowFieldsEmpty(t *testing.T, shallowRes KubernetesResource) {
	t.Helper()
	if shallowRes.Spec != nil || shallowRes.Status != nil {
		t.Errorf("shallow resource must omit Spec and Status; got spec=%+v status=%+v", shallowRes.Spec, shallowRes.Status)
	}
	if shallowRes.Data != "" || shallowRes.BinaryData != "" || shallowRes.StringData != "" || shallowRes.Immutable != "" || shallowRes.Type != "" || shallowRes.AdditionalFields != "" {
		t.Errorf("shallow resource must omit data/opaque fields; got data=%q binary=%q string=%q immutable=%q type=%q additional=%q",
			shallowRes.Data, shallowRes.BinaryData, shallowRes.StringData, shallowRes.Immutable, shallowRes.Type, shallowRes.AdditionalFields)
	}
}

func assertMetadataJSONEqual(t *testing.T, fullMeta, shallowMeta *KubernetesResourceObjectMeta) {
	t.Helper()
	if shallowMeta == nil || fullMeta == nil {
		t.Fatalf("expected non-nil metadata on both resources")
	}
	if shallowMeta.ManagedFields != "" {
		t.Errorf("expected empty ManagedFields, got %q", shallowMeta.ManagedFields)
	}
	fullMetaJSON, err := json.Marshal(fullMeta)
	if err != nil {
		t.Fatalf("marshal full meta: %v", err)
	}
	shallowMetaJSON, err := json.Marshal(shallowMeta)
	if err != nil {
		t.Fatalf("marshal shallow meta: %v", err)
	}
	if string(shallowMetaJSON) != string(fullMetaJSON) {
		t.Errorf("metadata JSON mismatch:\nshallow: %s\nfull:    %s", shallowMetaJSON, fullMetaJSON)
	}
}

func TestParsePartialObjectMetadata_DropsLastAppliedConfigurationWithoutMutatingInput(t *testing.T) {
	grace := int64(15)
	secretManifest := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"db-creds"},"data":{"password":"` + testSecretPasswordBase64 + `"}}`
	pom := &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{
			APIVersion: testMetaAPIVersion,
			Kind:       partialObjectMetadataKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:                       testSecretName,
			Namespace:                  testDefaultNamespace,
			UID:                        types.UID("uid-sec-1"),
			DeletionGracePeriodSeconds: &grace,
			Annotations: map[string]string{
				LastAppliedConfigAnnotation: secretManifest,
				"app.kubernetes.io/part-of": testAppLabel,
			},
		},
	}

	got := ParsePartialObjectMetadata(pom, schema.GroupVersionKind{Version: "v1", Kind: secretKind}, broker.Add, "cluster-1")
	if got.KubernetesResourceMeta == nil {
		t.Fatal("expected non-nil metadata")
	}
	if got.KubernetesResourceMeta.Annotations == nil {
		t.Fatal("expected non-nil annotations")
	}
	annotations := *got.KubernetesResourceMeta.Annotations
	if len(annotations) != 1 {
		t.Fatalf("expected 1 annotation after dropping last-applied-configuration, got %+v", annotations)
	}
	if annotations[0].Key != "app.kubernetes.io/part-of" {
		t.Errorf("kept annotation key = %q, want app.kubernetes.io/part-of", annotations[0].Key)
	}
	if annotations[0].UniqueID == "" {
		t.Errorf("expected deterministic UniqueID on kept annotation")
	}

	// Input PartialObjectMetadata must never be mutated (informer caches share pointers).
	if _, ok := pom.Annotations[LastAppliedConfigAnnotation]; !ok {
		t.Error("input PartialObjectMetadata.Annotations was mutated")
	}
	*got.KubernetesResourceMeta.DeletionGracePeriodSeconds = 999
	if *pom.DeletionGracePeriodSeconds != 15 {
		t.Error("input PartialObjectMetadata.DeletionGracePeriodSeconds was aliased and mutated")
	}
}

func TestParsePartialObjectMetadata_PreStampedGVKAndNilSafety(t *testing.T) {
	if got := ParsePartialObjectMetadata(nil, schema.GroupVersionKind{Version: "v1", Kind: testConfigMapKind}, broker.Add, "cluster-1"); got.ID != "" || got.KubernetesResourceMeta != nil {
		t.Fatalf("expected empty KubernetesResource for nil input, got %+v", got)
	}

	stamped := &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       testConfigMapKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pre-stamped",
			Namespace: testDefaultNamespace,
		},
	}
	gotStamped := ParsePartialObjectMetadata(stamped, schema.GroupVersionKind{}, broker.Add, "cluster-1")
	if gotStamped.APIVersion != "v1" || gotStamped.Kind != testConfigMapKind {
		t.Fatalf("pre-stamped GVK = %s/%s, want v1/%s", gotStamped.APIVersion, gotStamped.Kind, testConfigMapKind)
	}
	wantID := base64.StdEncoding.EncodeToString([]byte("cluster-1.ConfigMap.v1.default.pre-stamped"))
	if gotStamped.ID != wantID {
		t.Errorf("pre-stamped ID = %q, want %q", gotStamped.ID, wantID)
	}

	unstamped := &metav1.PartialObjectMetadata{
		TypeMeta: metav1.TypeMeta{
			APIVersion: testMetaAPIVersion,
			Kind:       partialObjectMetadataKind,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-gvk",
			Namespace: testDefaultNamespace,
		},
	}
	gotUnstamped := ParsePartialObjectMetadata(unstamped, schema.GroupVersionKind{}, broker.Add, "cluster-1")
	if gotUnstamped.Kind == partialObjectMetadataKind || gotUnstamped.APIVersion == testMetaAPIVersion {
		t.Errorf("must not leak PartialObjectMetadata envelope into output: got %s/%s", gotUnstamped.APIVersion, gotUnstamped.Kind)
	}
}

func TestParseList_ClusterRolePreservesRulesAndAggregationRule(t *testing.T) {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "rbac.authorization.k8s.io/v1",
		k8sKeyKind:       "ClusterRole",
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName: "view-pods",
		},
		"rules": []interface{}{
			map[string]interface{}{
				"apiGroups": []interface{}{""},
				"resources": []interface{}{"pods"},
				"verbs":     []interface{}{"get", "list"},
			},
		},
		"aggregationRule": map[string]interface{}{
			"clusterRoleSelectors": []interface{}{
				map[string]interface{}{"matchLabels": map[string]interface{}{"rbac": "view"}},
			},
		},
	})

	got := unmarshalAdditionalFields(t, ParseList(obj, broker.Add, "cluster-1"))
	if _, ok := got["rules"]; !ok {
		t.Errorf("expected rules in AdditionalFields, got %v", got)
	}
	if _, ok := got["aggregationRule"]; !ok {
		t.Errorf("expected aggregationRule in AdditionalFields, got %v", got)
	}
}

func TestParseList_ClusterRoleBindingPreservesRoleRefAndSubjects(t *testing.T) {
	obj := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "rbac.authorization.k8s.io/v1",
		k8sKeyKind:       "ClusterRoleBinding",
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName: "bind-view",
		},
		"roleRef": map[string]interface{}{
			"apiGroup": "rbac.authorization.k8s.io",
			"kind":     "ClusterRole",
			"name":     "view-pods",
		},
		"subjects": []interface{}{
			map[string]interface{}{
				"kind":      "ServiceAccount",
				"name":      "meshsync",
				"namespace": "meshery",
			},
		},
	})

	got := unmarshalAdditionalFields(t, ParseList(obj, broker.Add, "cluster-1"))
	if _, ok := got["roleRef"]; !ok {
		t.Errorf("expected roleRef in AdditionalFields, got %v", got)
	}
	if _, ok := got["subjects"]; !ok {
		t.Errorf("expected subjects in AdditionalFields, got %v", got)
	}
}

func TestParseList_StorageClassAndServiceAccountPreserveTopLevelFields(t *testing.T) {
	sc := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "storage.k8s.io/v1",
		k8sKeyKind:       "StorageClass",
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName: "fast",
		},
		"provisioner":       "kubernetes.io/no-provisioner",
		"reclaimPolicy":     "Delete",
		"volumeBindingMode": "WaitForFirstConsumer",
	})
	scGot := unmarshalAdditionalFields(t, ParseList(sc, broker.Add, "cluster-1"))
	if scGot["provisioner"] != "kubernetes.io/no-provisioner" || scGot["reclaimPolicy"] != "Delete" {
		t.Errorf("unexpected StorageClass AdditionalFields: %v", scGot)
	}

	sa := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       "ServiceAccount",
		k8sKeyMetadata: map[string]interface{}{
			k8sKeyName:      "meshsync",
			k8sKeyNamespace: "meshery",
		},
		"automountServiceAccountToken": false,
	})
	saGot := unmarshalAdditionalFields(t, ParseList(sa, broker.Add, "cluster-1"))
	if val, ok := saGot["automountServiceAccountToken"]; !ok || val != false {
		t.Errorf("expected automountServiceAccountToken=false, got %v", saGot)
	}
}

func TestParseList_StandardResourcesLeaveAdditionalFieldsEmpty(t *testing.T) {
	cm := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       testConfigMapKind,
		k8sKeyMetadata:   map[string]interface{}{k8sKeyName: "cm", k8sKeyNamespace: testDefaultNamespace},
		k8sKeyData:       map[string]interface{}{"k": "v"},
	})
	if got := ParseList(cm, broker.Add, "cluster-1").AdditionalFields; got != "" {
		t.Errorf("expected empty AdditionalFields for ConfigMap, got %q", got)
	}

	ev := newUnstructured(map[string]interface{}{
		k8sKeyAPIVersion: "v1",
		k8sKeyKind:       eventKind,
		k8sKeyMetadata:   map[string]interface{}{k8sKeyName: "ev", k8sKeyNamespace: testDefaultNamespace},
		testKeyReason:    "Started",
		testKeyCount:     int64(1),
	})
	if got := ParseList(ev, broker.Add, "cluster-1").AdditionalFields; got != "" {
		t.Errorf("expected empty AdditionalFields for Event, got %q", got)
	}
}

func unmarshalAdditionalFields(t *testing.T, res KubernetesResource) map[string]interface{} {
	t.Helper()
	if res.AdditionalFields == "" {
		t.Fatalf("expected AdditionalFields to be populated for %s", res.Kind)
	}
	var got map[string]interface{}
	if err := json.Unmarshal([]byte(res.AdditionalFields), &got); err != nil {
		t.Fatalf("unmarshal AdditionalFields: %v", err)
	}
	return got
}
