package model

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/orchestration"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

	testDefaultNamespace     = "default"
	testConfigMapKind        = "ConfigMap"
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
	for _, l := range result.KubernetesResourceMeta.Labels {
		labels[l.Key] = l.Value
	}
	if labels[k8sKeyApp] != testAppLabel {
		t.Errorf("label app: got %q, want %q", labels[k8sKeyApp], testAppLabel)
	}

	annotations := map[string]string{}
	for _, a := range result.KubernetesResourceMeta.Annotations {
		annotations[a.Key] = a.Value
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
	obj.SetAnnotations(map[string]string{lastAppliedConfigAnnotation: annotation, "team": "payments"})
	return obj
}

func annotationValues(result KubernetesResource) map[string]string {
	values := map[string]string{}
	for _, a := range result.KubernetesResourceMeta.Annotations {
		values[a.Key] = a.Value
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
	got := annotations[lastAppliedConfigAnnotation]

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
	if got := annotations[lastAppliedConfigAnnotation]; got != redactedSecretPlaceholder {
		t.Errorf("got %q, want %q", got, redactedSecretPlaceholder)
	}
}

func TestParseList_LastAppliedUnchangedWithoutRedaction(t *testing.T) {
	t.Setenv(redactSecretsEnvKey, "")

	annotations := annotationValues(ParseList(newSecretWithLastApplied(testSecretLastApplied), broker.Add, "cluster-1"))
	if got := annotations[lastAppliedConfigAnnotation]; got != testSecretLastApplied {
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
	obj.SetAnnotations(map[string]string{lastAppliedConfigAnnotation: cmLastApplied})

	annotations := annotationValues(ParseList(obj, broker.Add, "cluster-1"))
	if got := annotations[lastAppliedConfigAnnotation]; got != cmLastApplied {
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
		k8sKeyKind:       "Pod",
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
	labelUID := assertSingleKeyValueID(t, "label", res.KubernetesResourceMeta.Labels, wantID)
	annotationUID := assertSingleKeyValueID(t, "annotation", res.KubernetesResourceMeta.Annotations, wantID)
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
	if before.KubernetesResourceMeta.Labels[0].UniqueID != after.KubernetesResourceMeta.Labels[0].UniqueID {
		t.Fatalf("label UniqueID changed across value update: %q vs %q",
			before.KubernetesResourceMeta.Labels[0].UniqueID, after.KubernetesResourceMeta.Labels[0].UniqueID)
	}
	if before.KubernetesResourceMeta.Annotations[0].UniqueID != after.KubernetesResourceMeta.Annotations[0].UniqueID {
		t.Fatalf("annotation UniqueID changed across value update: %q vs %q",
			before.KubernetesResourceMeta.Annotations[0].UniqueID, after.KubernetesResourceMeta.Annotations[0].UniqueID)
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

func TestParseList_PreservesNullAndTypedOpaqueFields(t *testing.T) {
	nullObj := unstructured.Unstructured{
		Object: map[string]interface{}{
			k8sKeyAPIVersion: testWidgetAPIVersion,
			k8sKeyKind:       testWidgetKind,
			k8sKeyMetadata: map[string]interface{}{
				k8sKeyName:        "w-null",
				"finalizers":      nil,
				"ownerReferences": nil,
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
	if gotNull.KubernetesResourceMeta.OwnerReferences != wantJSONNull {
		t.Errorf("OwnerReferences = %q, want %q", gotNull.KubernetesResourceMeta.OwnerReferences, wantJSONNull)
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

func TestParseList_PreservesEventsV1Fields(t *testing.T) {
	const (
		testEventReason = "Scheduled"
		testEventNote   = "Successfully assigned default/web-0 to node-a"
		testEventType   = "Normal"
		testKeyReason   = "reason"
		testKeyCount    = "count"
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
			k8sKeyKind:      "Pod",
			k8sKeyName:      "web-0",
			k8sKeyNamespace: testDefaultNamespace,
		},
		"series": map[string]interface{}{
			testKeyCount:       int64(3),
			"lastObservedTime": "2026-12-24T10:00:00Z",
		},
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.Spec == nil || result.Spec.Attribute == "" {
		t.Fatalf("expected Spec.Attribute to be populated for events.k8s.io/v1 Event")
	}
	if result.Spec.ID != result.ID {
		t.Errorf("Spec.ID = %q, want %q", result.Spec.ID, result.ID)
	}

	var specMap map[string]interface{}
	if err := json.Unmarshal([]byte(result.Spec.Attribute), &specMap); err != nil {
		t.Fatalf("unmarshal Spec.Attribute: %v", err)
	}
	if specMap[testKeyReason] != testEventReason {
		t.Errorf("reason = %v, want %q", specMap[testKeyReason], testEventReason)
	}
	if specMap["note"] != testEventNote {
		t.Errorf("note = %v, want %q", specMap["note"], testEventNote)
	}
	if specMap[k8sKeyType] != testEventType {
		t.Errorf("type = %v, want %q", specMap[k8sKeyType], testEventType)
	}
	if _, ok := specMap["regarding"].(map[string]interface{}); !ok {
		t.Errorf("expected regarding object in Spec.Attribute, got %T", specMap["regarding"])
	}
	if _, ok := specMap["series"].(map[string]interface{}); !ok {
		t.Errorf("expected series object in Spec.Attribute, got %T", specMap["series"])
	}

	if result.Status == nil || result.Status.Attribute == "" {
		t.Fatalf("expected Status.Attribute to carry count from series.count")
	}
	if result.Status.ID != result.ID {
		t.Errorf("Status.ID = %q, want %q", result.Status.ID, result.ID)
	}
	var statusMap map[string]interface{}
	if err := json.Unmarshal([]byte(result.Status.Attribute), &statusMap); err != nil {
		t.Fatalf("unmarshal Status.Attribute: %v", err)
	}
	if statusMap[testKeyCount] != float64(3) {
		t.Errorf("Status count = %v, want 3", statusMap[testKeyCount])
	}
}

func TestParseList_PreservesCoreV1EventFields(t *testing.T) {
	const (
		testEventReason = "BackOff"
		testEventMsg    = "Back-off restarting failed container"
		testEventType   = "Warning"
		testKeyReason   = "reason"
		testKeyCount    = "count"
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
			k8sKeyKind:      "Pod",
			k8sKeyName:      "web-0",
			k8sKeyNamespace: testDefaultNamespace,
		},
		testKeyCount: int64(5),
	})

	result := ParseList(obj, broker.Add, "cluster-1")

	if result.Spec == nil || result.Spec.Attribute == "" {
		t.Fatalf("expected Spec.Attribute to be populated for core v1 Event")
	}
	var specMap map[string]interface{}
	if err := json.Unmarshal([]byte(result.Spec.Attribute), &specMap); err != nil {
		t.Fatalf("unmarshal Spec.Attribute: %v", err)
	}
	if specMap[testKeyReason] != testEventReason {
		t.Errorf("reason = %v, want %q", specMap[testKeyReason], testEventReason)
	}
	if specMap["message"] != testEventMsg {
		t.Errorf("message = %v, want %q", specMap["message"], testEventMsg)
	}
	if specMap[k8sKeyType] != testEventType {
		t.Errorf("type = %v, want %q", specMap[k8sKeyType], testEventType)
	}
	if _, ok := specMap["involvedObject"].(map[string]interface{}); !ok {
		t.Errorf("expected involvedObject in Spec.Attribute, got %T", specMap["involvedObject"])
	}

	if result.Status == nil || result.Status.Attribute == "" {
		t.Fatalf("expected Status.Attribute to carry core v1 Event count")
	}
	var statusMap map[string]interface{}
	if err := json.Unmarshal([]byte(result.Status.Attribute), &statusMap); err != nil {
		t.Fatalf("unmarshal Status.Attribute: %v", err)
	}
	if statusMap[testKeyCount] != float64(5) {
		t.Errorf("Status count = %v, want 5", statusMap[testKeyCount])
	}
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
