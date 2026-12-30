package config

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	stdlog "log"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshkit/utils"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
)

const (
	podsResourceName     = "pods.v1."
	servicesResourceName = "services.v1."
)

var (
	namespace = "meshery"          // Namespace for the Custom Resource
	crName    = "meshery-meshsync" // Name of the custom resource
	version   = "v1alpha1"         // Version of the Custom Resource
	group     = "meshery.io"       // Group for the Custom Resource
	resource  = "meshsyncs"        // Name of the Resource
)

func GetMeshsyncCRDConfigs(dyClient dynamic.Interface) (*MeshsyncConfig, error) {
	// make a call to get the custom resource
	crd, err := GetMeshsyncCRD(dyClient)

	if err != nil {
		return nil, ErrInitConfig(err)
	}

	cfg, err := ParseMeshsyncCR(crd)
	if err == nil {
		return cfg, nil
	}
	// A reload that fails to parse keeps the running config, but at startup
	// there is none: an error here makes MeshSync watch its default set, which
	// includes kinds the watch-list left out. If only the tier-config is
	// invalid, keep the watch-list and ignore the tier-config instead.
	withoutTier, withoutTierErr := ParseMeshsyncCR(withoutTierConfig(crd))
	if withoutTierErr != nil {
		return nil, err
	}
	tierConfigErrorReporter(ErrInvalidTierConfig(err))
	return withoutTier, nil
}

// withoutTierConfig returns a copy of crd whose watch-list has no tier-config.
func withoutTierConfig(crd *unstructured.Unstructured) *unstructured.Unstructured {
	stripped := crd.DeepCopy()
	unstructured.RemoveNestedField(stripped.Object, "spec", "watch-list", "data", TierConfigKey)
	return stripped
}

// ParseMeshsyncCR turns a MeshSync custom resource into a MeshsyncConfig. It is
// shared by the one-off read at startup and the MeshSync CR watch, so both
// apply exactly the same parsing and whitelist/blacklist validation.
//
// An older or minimal MeshSync CR that omits spec.watch-list (or leaves both
// whitelist and blacklist keys empty in watch-list.data) falls back cleanly to
// GetMeshsyncCRDConfigsLocal instead of surfacing an error.
func ParseMeshsyncCR(crd *unstructured.Unstructured) (*MeshsyncConfig, error) {
	return parseMeshsyncCR(crd, false)
}

// ParseMeshsyncCRStrict behaves like ParseMeshsyncCR except that a malformed
// tier-config returns an error instead of falling back to nil Discovery. Use it
// on hot-reload so a typo in tier-config fails safe without wiping the active
// tiered discovery config.
func ParseMeshsyncCRStrict(crd *unstructured.Unstructured) (*MeshsyncConfig, error) {
	return parseMeshsyncCR(crd, true)
}

func parseMeshsyncCR(crd *unstructured.Unstructured, strictTierConfig bool) (*MeshsyncConfig, error) {
	if crd == nil {
		return nil, ErrInitConfig(ErrNilMeshsyncCR())
	}

	configMap, useLocalDefault, err := extractWatchListConfigMap(crd)
	if err != nil {
		return nil, err
	}
	if useLocalDefault {
		cfg, err := GetMeshsyncCRDConfigsLocal()
		if err != nil {
			return nil, err
		}
		if err := applyTierConfig(cfg, configMap.Data, strictTierConfig); err != nil {
			return nil, err
		}
		return cfg, nil
	}

	// populateConfigsFromMap already returns ErrInitConfig-wrapped errors, so
	// return it directly without double-wrapping.
	return populateConfigsFromMap(configMap.Data, strictTierConfig)
}

func extractWatchListConfigMap(crd *unstructured.Unstructured) (corev1.ConfigMap, bool, error) {
	spec, hasSpec := crd.Object["spec"]
	if !hasSpec || spec == nil {
		return corev1.ConfigMap{}, true, nil
	}
	specMap, ok := spec.(map[string]interface{})
	if !ok {
		return corev1.ConfigMap{}, false, ErrInitConfig(ErrInvalidMeshsyncSpec())
	}
	configObj, hasWatchList := specMap["watch-list"]
	if !hasWatchList || configObj == nil {
		return corev1.ConfigMap{}, true, nil
	}
	configStr, err := utils.Marshal(configObj)
	if err != nil {
		return corev1.ConfigMap{}, false, ErrInitConfig(err)
	}

	var configMap corev1.ConfigMap
	if err = json.Unmarshal([]byte(configStr), &configMap); err != nil {
		return corev1.ConfigMap{}, false, ErrInitConfig(err)
	}
	if isEmptyWatchListData(configMap.Data) {
		return configMap, true, nil
	}
	return configMap, false, nil
}

func isEmptyWatchListData(data map[string]string) bool {
	return strings.TrimSpace(data["whitelist"]) == "" && strings.TrimSpace(data["blacklist"]) == ""
}

func isNilDynamicClient(dyClient dynamic.Interface) bool {
	if dyClient == nil {
		return true
	}
	v := reflect.ValueOf(dyClient)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func GetMeshsyncCRD(dyClient dynamic.Interface) (*unstructured.Unstructured, error) {
	if isNilDynamicClient(dyClient) {
		return nil, ErrNilDynamicClient()
	}
	// initialize the group version resource to access the custom resource
	gvr := schema.GroupVersionResource{Version: version, Group: group, Resource: resource}
	return dyClient.Resource(gvr).Namespace(namespace).Get(context.TODO(), crName, metav1.GetOptions{})
}

// WatchMeshsyncCR opens a watch on the MeshSync custom resource alone. With no
// resourceVersion set, the API server first replays the current object as an
// ADDED event, so a fresh watch never starts from a stale (410 Gone) version.
func WatchMeshsyncCR(ctx context.Context, dyClient dynamic.Interface) (watch.Interface, error) {
	if isNilDynamicClient(dyClient) {
		return nil, ErrNilDynamicClient()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	gvr := schema.GroupVersionResource{Version: version, Group: group, Resource: resource}
	return dyClient.Resource(gvr).Namespace(namespace).Watch(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", crName).String(),
	})
}

// SameWatchList reports whether two configs carry the same watch-list, i.e. the
// same whitelist, blacklist, and discovery tier-config regardless of entry
// order. Pipelines and listeners are derived from or unrelated to the
// watch-list, so they are not compared.
func SameWatchList(a, b *MeshsyncConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	return sameStringSet(a.BlackList, b.BlackList, true) &&
		sameWhiteList(a.WhiteList, b.WhiteList) &&
		sameDiscoveryConfig(a.Discovery, b.Discovery)
}

func sameDiscoveryConfig(a, b *DiscoveryConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Mode == b.Mode &&
		sameStringSet(a.EnabledInfra, b.EnabledInfra, true) &&
		sameStringSet(a.DisabledInfra, b.DisabledInfra, true) &&
		sameDepthMap(a.Depth, b.Depth)
}

func sameDepthMap(a, b map[string]DiscoveryDepth) bool {
	return maps.Equal(effectiveDepthMap(a), effectiveDepthMap(b))
}

func effectiveDepthMap(depths map[string]DiscoveryDepth) map[string]DiscoveryDepth {
	effective := make(map[string]DiscoveryDepth)
	for rawKey, rawDepth := range depths {
		depth := normalizedDepth(rawDepth)
		if depth == DiscoveryDepthFull {
			continue
		}
		effective[strings.TrimSpace(rawKey)] = depth
	}
	return effective
}

func normalizedDepth(d DiscoveryDepth) DiscoveryDepth {
	if d == "" {
		return DiscoveryDepthFull
	}
	return d
}

func sameWhiteList(a, b []ResourceConfig) bool {
	ma := whiteListMap(a)
	mb := whiteListMap(b)
	if len(ma) != len(mb) {
		return false
	}
	for name, eventsA := range ma {
		eventsB, ok := mb[name]
		if !ok || !sameStringMaps(eventsA, eventsB) {
			return false
		}
	}
	return true
}

// whiteListMap indexes whitelist entries by trimmed resource name using
// first-entry-wins semantics to match findWhitelistEntry.
func whiteListMap(list []ResourceConfig) map[string]map[string]struct{} {
	indexed := make(map[string]map[string]struct{}, len(list))
	for _, entry := range list {
		name := strings.TrimSpace(entry.Resource)
		if _, exists := indexed[name]; exists {
			continue
		}
		// Normalize omitted/empty Events to DefaultEvents to match
		// filterWhitelistedPipelines and appendCustomWhitelistedPipelines.
		indexed[name] = stringSet(resolvePipelineEvents(entry.Events), false)
	}
	return indexed
}

func stringSet(values []string, trim bool) map[string]struct{} {
	set := make(map[string]struct{}, len(values))
	for _, v := range values {
		if trim {
			v = strings.TrimSpace(v)
		}
		set[v] = struct{}{}
	}
	return set
}

func sameStringMaps(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func sameStringSet(a, b []string, trim bool) bool {
	return sameStringMaps(stringSet(a, trim), stringSet(b, trim))
}

// tierConfigErrorReporter logs malformed tier-config errors loudly while
// keeping PopulateConfigsFromMap non-fatal so legacy whitelist/blacklist
// discovery continues unaffected.
var (
	tierConfigErrorReporter  = defaultReportTierConfigError
	invalidWhitelistReporter = defaultReportInvalidWhitelistEntry
	ignoredDepthReporter     = defaultReportIgnoredDepthEntry
)

func newConfigLogger() (logger.Handler, error) {
	return logger.New("meshsync-config", logger.Options{
		Format: logger.SyslogLogFormat,
		// The zero level is logrus.PanicLevel, which drops warnings and errors.
		LogLevel: int(logrus.InfoLevel),
	})
}

func defaultReportTierConfigError(err error) {
	log, logErr := newConfigLogger()
	if logErr == nil {
		log.Error(err)
		return
	}
	stdlog.Printf("ERROR: meshsync-config logger unavailable (%v); tier-config error: %v", logErr, err)
}

func defaultReportInvalidWhitelistEntry(raw string) {
	log, logErr := newConfigLogger()
	if logErr == nil {
		log.Warnf("ignoring malformed whitelist resource %q (expected resource.version.group)", raw)
		return
	}
	stdlog.Printf("WARN: meshsync-config logger unavailable (%v); ignoring malformed whitelist resource %q", logErr, raw)
}

func defaultReportIgnoredDepthEntry(name, reason string) {
	log, logErr := newConfigLogger()
	if logErr == nil {
		log.Warnf("ignoring shallow discovery depth for %q: %s", name, reason)
		return
	}
	stdlog.Printf("WARN: meshsync-config logger unavailable (%v); ignoring shallow discovery depth for %q: %s", logErr, name, reason)
}

// UnknownEventWarnings returns a message for each whitelist event name that no
// broker event will match. Callers log them when a watch-list takes effect.
func UnknownEventWarnings(cfg *MeshsyncConfig) []string {
	if cfg == nil {
		return nil
	}
	var warnings []string
	for _, entry := range cfg.WhiteList {
		for _, event := range entry.Events {
			if !slices.Contains(DefaultEvents, strings.TrimSpace(event)) {
				warnings = append(warnings, fmt.Sprintf("whitelist resource %q lists unknown event %q, which never matches (expected one of %s)", entry.Resource, event, strings.Join(DefaultEvents, ", ")))
			}
		}
	}
	return warnings
}

// populateTierConfig parses the optional tier-config JSON key from the CR's
// watch-list ConfigMap data. When absent or blank it returns (nil, nil),
// leaving MeshSync on the legacy whitelist/blacklist path unchanged.
func populateTierConfig(data map[string]string) (*DiscoveryConfig, error) {
	raw, ok := data[TierConfigKey]
	if !ok {
		return nil, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	cfg, err := decodeTierConfig(trimmed)
	if err != nil {
		return nil, err
	}

	mode, err := validateDiscoveryMode(cfg.Mode)
	if err != nil {
		return nil, err
	}
	cfg.Mode = mode
	enabled, err := normalizeInfraList(cfg.EnabledInfra)
	if err != nil {
		return nil, err
	}
	disabled, err := normalizeInfraList(cfg.DisabledInfra)
	if err != nil {
		return nil, err
	}
	depths, err := normalizeDepthMap(cfg.Depth)
	if err != nil {
		return nil, err
	}
	cfg.EnabledInfra = enabled
	cfg.DisabledInfra = disabled
	cfg.Depth = depths
	return &cfg, nil
}

func validateDiscoveryMode(mode DiscoveryMode) (DiscoveryMode, error) {
	if mode == "" {
		return DiscoveryModeTiered, nil
	}
	if mode != DiscoveryModeTiered && mode != DiscoveryModeWhitelistBlacklist {
		return "", ErrInvalidTierConfig(errors.New(
			ErrInvalidTierConfigCode,
			errors.Alert,
			[]string{"Unsupported discovery mode in tier-config"},
			[]string{"Supported modes are tiered and whitelist-blacklist"},
			[]string{"An unrecognized mode value was provided in tier-config"},
			[]string{"Set mode to tiered or whitelist-blacklist, or omit it to default to tiered"},
		))
	}
	return mode, nil
}

// isFullOnlyResource reports whether name must stay at full discovery depth
// because its spec is read downstream: Meshery Server reads Pod specs,
// MeshSync builds connection URLs from Service specs, and Tier-3 infra
// detection finds installed infrastructure from CustomResourceDefinition specs.
func isFullOnlyResource(name string) bool {
	switch name {
	case podsResourceName, servicesResourceName, infra.CRDDefinitionsStoreKey, infra.LegacyCRDDefinitionsStoreKey:
		return true
	default:
		return false
	}
}

func isBuiltInPipeline(name string) bool {
	return Pipelines[GlobalResourceKey].Contains(name) || Pipelines[LocalResourceKey].Contains(name)
}

func normalizeDepthMap(raw map[string]DiscoveryDepth) (map[string]DiscoveryDepth, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	normalized := make(map[string]DiscoveryDepth, len(raw))
	for rawKey, rawDepth := range raw {
		name, depth, err := validateDepthEntry(rawKey, rawDepth)
		if err != nil {
			return nil, err
		}
		if _, exists := normalized[name]; exists {
			return nil, ErrInvalidDiscoveryDepth(fmt.Sprintf("duplicate resource key %q in depth config", name))
		}
		normalized[name] = depth
	}
	return normalized, nil
}

func validateDepthEntry(rawKey string, rawDepth DiscoveryDepth) (string, DiscoveryDepth, error) {
	name := strings.TrimSpace(rawKey)
	if name == "" || !isValidResourceArg(name) {
		return "", "", ErrInvalidDiscoveryDepth(fmt.Sprintf("invalid resource key %q in depth config (expected resource.version.group)", rawKey))
	}
	switch rawDepth {
	case "":
		// JSON null decodes to "" too, so neither may stand in for full: a
		// cleared value must not silently undo a shallow setting.
		return "", "", ErrInvalidDiscoveryDepth(fmt.Sprintf("missing discovery depth for %q (expected full or shallow; an empty string or null is not accepted)", name))
	case DiscoveryDepthFull:
		return name, DiscoveryDepthFull, nil
	case DiscoveryDepthShallow:
		if isFullOnlyResource(name) {
			return "", "", ErrInvalidDiscoveryDepth(fmt.Sprintf("resource %q must stay at full discovery depth", name))
		}
		if !isBuiltInPipeline(name) {
			return "", "", ErrInvalidDiscoveryDepth(fmt.Sprintf("shallow discovery depth is supported only for MeshSync's built-in resource kinds, and %q is not one (custom resources stay at full depth)", name))
		}
		return name, DiscoveryDepthShallow, nil
	default:
		return "", "", ErrInvalidDiscoveryDepth(fmt.Sprintf("unsupported discovery depth %q for %q (expected full or shallow)", rawDepth, name))
	}
}

// isDepthField reports whether the path of a JSON type error points at the
// depth map ("depth") or at one of its values ("depth.<resource>"). JSON keys
// match struct fields case-insensitively, so the path is compared the same way.
func isDepthField(field string) bool {
	field = strings.ToLower(field)
	return field == "depth" || strings.HasPrefix(field, "depth.")
}

func decodeTierConfig(trimmed string) (DiscoveryConfig, error) {
	var cfg DiscoveryConfig
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		var typeErr *json.UnmarshalTypeError
		if stderrors.As(err, &typeErr) && isDepthField(typeErr.Field) {
			return cfg, ErrInvalidDiscoveryDepth(err.Error())
		}
		return cfg, ErrInvalidTierConfig(err)
	}
	if err := decoder.Decode(&struct{}{}); !stderrors.Is(err, io.EOF) {
		if err == nil {
			return cfg, ErrInvalidTierConfig(errors.New(
				ErrInvalidTierConfigCode,
				errors.Alert,
				[]string{"Unexpected trailing data after tier-config JSON object"},
				[]string{"tier-config must contain exactly one JSON object"},
				[]string{"Additional tokens were found after the closing brace of tier-config"},
				[]string{"Remove any trailing data after the JSON object in spec.watch-list"},
			))
		}
		return cfg, ErrInvalidTierConfig(err)
	}
	if err := validateDepthMembers(depthMembers(trimmed)); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// depthMembers returns the raw value of every top-level depth member in the
// tier-config, in order. It must be given valid JSON. Names are matched the way
// encoding/json matches them to DiscoveryConfig.Depth: with escapes decoded and
// case ignored.
func depthMembers(validJSON string) []json.RawMessage {
	decoder := json.NewDecoder(strings.NewReader(validJSON))
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var members []json.RawMessage
	for decoder.More() {
		field, err := decoder.Token()
		if err != nil {
			return members
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return members
		}
		if name, _ := field.(string); strings.EqualFold(name, "depth") {
			members = append(members, value)
		}
	}
	return members
}

// validateDepthMembers rejects what decoding into DiscoveryConfig hides:
// encoding/json merges repeated depth objects, keeps only the last value of a
// repeated key, and lets null clear everything before it, so an earlier depth
// could be dropped without a message.
func validateDepthMembers(members []json.RawMessage) error {
	if len(members) == 0 {
		return nil
	}
	if len(members) > 1 {
		return ErrInvalidDiscoveryDepth("depth is set more than once in tier-config (names are case-insensitive)")
	}
	if string(members[0]) == "null" {
		return ErrInvalidDiscoveryDepth("depth is null in tier-config (expected an object; omit depth to keep every kind at full)")
	}
	if key, repeated := firstRepeatedKey(members[0]); repeated {
		return ErrInvalidDiscoveryDepth(fmt.Sprintf("duplicate resource key %q in depth config", key))
	}
	return nil
}

// firstRepeatedKey returns the first key that appears twice in the JSON object
// raw.
func firstRepeatedKey(raw json.RawMessage) (string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('{') {
		return "", false
	}
	seen := make(map[string]struct{})
	for decoder.More() {
		tok, err := decoder.Token()
		if err != nil {
			return "", false
		}
		key, _ := tok.(string)
		if _, repeated := seen[key]; repeated {
			return key, true
		}
		seen[key] = struct{}{}
		if err := decoder.Decode(&json.RawMessage{}); err != nil {
			return "", false
		}
	}
	return "", false
}

func normalizeInfraList(names []string) ([]string, error) {
	if len(names) == 0 {
		return names, nil
	}
	seen := make(map[string]struct{}, len(names))
	normalized := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, ErrInvalidTierConfig(errors.New(
				ErrInvalidTierConfigCode,
				errors.Alert,
				[]string{"Blank infrastructure name in tier-config"},
				[]string{"enabledInfra and disabledInfra entries must be non-empty strings"},
				[]string{"A blank or whitespace-only entry was provided in tier-config"},
				[]string{"Remove blank entries from enabledInfra and disabledInfra in spec.watch-list"},
			))
		}
		if _, exists := seen[name]; exists {
			return nil, ErrInvalidTierConfig(errors.New(
				ErrInvalidTierConfigCode,
				errors.Alert,
				[]string{"Duplicate infrastructure name in tier-config"},
				[]string{"enabledInfra and disabledInfra entries must be unique after trimming whitespace"},
				[]string{"The same infrastructure name appeared more than once in tier-config"},
				[]string{"Remove duplicate entries from enabledInfra and disabledInfra in spec.watch-list"},
			))
		}
		seen[name] = struct{}{}
		normalized = append(normalized, name)
	}
	return normalized, nil
}

func GetMeshsyncCRDConfigsLocal() (*MeshsyncConfig, error) {
	// populate the required configs
	meshsyncConfig, err := PopulateConfigsFromMap(LocalMeshsyncConfig)

	if err != nil {
		// // this hides actual error message
		// return nil, ErrInitConfig(err)
		return nil, err
	}
	return meshsyncConfig, nil
}

// PopulateConfigs compares the default configs and the whitelist and blacklist
func PopulateConfigs(configMap corev1.ConfigMap) (*MeshsyncConfig, error) {
	return PopulateConfigsFromMap(configMap.Data)
}

func PopulateConfigsFromMap(data map[string]string) (*MeshsyncConfig, error) {
	return populateConfigsFromMap(data, false)
}

func populateConfigsFromMap(data map[string]string, strictTierConfig bool) (*MeshsyncConfig, error) {
	meshsyncConfig := &MeshsyncConfig{}

	// Populate whitelist and blacklist from input data
	if err := populateList(data, "blacklist", &meshsyncConfig.BlackList); err != nil {
		return nil, ErrInitConfig(err)
	}
	if err := populateList(data, "whitelist", &meshsyncConfig.WhiteList); err != nil {
		return nil, ErrInitConfig(err)
	}

	// Validate whitelist/blacklist
	if err := validateLists(meshsyncConfig); err != nil {
		return nil, ErrInitConfig(err)
	}

	// Populate pipelines based on whitelist/blacklist
	if len(meshsyncConfig.WhiteList) != 0 {
		populatePipelinesFromWhiteList(meshsyncConfig)
	} else {
		populatePipelinesFromBlackList(meshsyncConfig)
	}

	if err := applyTierConfig(meshsyncConfig, data, strictTierConfig); err != nil {
		return nil, err
	}

	return meshsyncConfig, nil
}

// applyTierConfig parses the optional tier-config key onto cfg. When strict is
// true (hot-reload), any error is returned so callers keep the active config.
//
// When strict is false (startup), malformed tier-config (mode/infra/JSON) is
// reported loudly and stays non-fatal so it never takes down legacy discovery.
// An invalid depth specification, or any error in a tier-config that declares
// depth, is returned via ErrInitConfig like any other invalid watch-list
// instead: dropping that tier-config would silently revert its shallow kinds to
// full. Startup has no active config to keep; see GetMeshsyncCRDConfigs.
func applyTierConfig(cfg *MeshsyncConfig, data map[string]string, strict bool) error {
	if cfg == nil {
		return nil
	}
	tierCfg, tierErr := populateTierConfig(data)
	if tierErr != nil {
		if strict {
			return tierErr
		}
		if errors.GetCode(tierErr) == ErrInvalidDiscoveryDepthCode {
			return ErrInitConfig(tierErr)
		}
		if declaresDepth(data[TierConfigKey]) {
			return ErrInitConfig(ErrInvalidDiscoveryDepth(fmt.Sprintf(
				"tier-config sets depth but has another error, and ignoring it would revert shallow kinds to full: %s",
				errors.GetLDescription(tierErr),
			)))
		}
		tierConfigErrorReporter(tierErr)
		return nil
	}
	cfg.Discovery = tierCfg
	applyDepthToPipelines(cfg)
	return nil
}

// declaresDepth reports whether an invalid tier-config sets depth. Valid JSON
// is checked member by member, so depth as a value or a nested name does not
// count.
//
// Text that is not valid JSON has no dependable names: one missing quote shifts
// every string after it. There, any mention of depth counts, and so does any
// Unicode escape, which could spell it. Guessing wrong only rejects a
// tier-config that is unusable anyway.
func declaresDepth(raw string) bool {
	if json.Valid([]byte(raw)) {
		return len(depthMembers(raw)) > 0
	}
	return strings.Contains(strings.ToLower(raw), "depth") || strings.Contains(raw, `\u`)
}

// applyDepthToPipelines propagates configured shallow depths onto built-in
// whitelisted pipelines. Blacklist-configured pipelines and full-only kinds
// (see isFullOnlyResource) always remain at full depth.
//
// A shallow entry that changes no pipeline (its kind is not whitelisted, or a
// blacklist is in use) is reported and removed from cfg.Discovery.Depth, so
// sameDiscoveryConfig compares only depths that take effect and editing such
// an entry never triggers a resync that changes nothing.
func applyDepthToPipelines(cfg *MeshsyncConfig) {
	if cfg == nil || cfg.Discovery == nil || len(cfg.Discovery.Depth) == 0 {
		return
	}
	var applied map[string]struct{}
	if len(cfg.BlackList) == 0 {
		applied = markShallowPipelines(cfg)
	}
	pruneIgnoredShallowDepths(cfg, applied)
}

// markShallowPipelines sets DiscoveryDepthShallow on every built-in pipeline
// that cfg.Discovery.Depth makes shallow and returns the names it changed.
func markShallowPipelines(cfg *MeshsyncConfig) map[string]struct{} {
	applied := make(map[string]struct{})
	for key, pipelines := range cfg.Pipelines {
		for i := range pipelines {
			name := pipelines[i].Name
			if !isBuiltInPipeline(name) || isFullOnlyResource(name) {
				continue
			}
			if cfg.Discovery.DepthFor(name) == DiscoveryDepthShallow {
				pipelines[i].Depth = DiscoveryDepthShallow
				applied[name] = struct{}{}
			}
		}
		cfg.Pipelines[key] = pipelines
	}
	return applied
}

// pruneIgnoredShallowDepths reports and removes each shallow entry of
// cfg.Discovery.Depth that is not in applied, leaving Depth nil when nothing
// remains.
func pruneIgnoredShallowDepths(cfg *MeshsyncConfig, applied map[string]struct{}) {
	for _, name := range slices.Sorted(maps.Keys(cfg.Discovery.Depth)) {
		if cfg.Discovery.Depth[name] != DiscoveryDepthShallow {
			continue
		}
		if _, ok := applied[name]; ok {
			continue
		}
		reason := "it is not in the whitelist"
		if len(cfg.BlackList) > 0 {
			reason = "shallow depth applies only to whitelisted kinds and this watch-list uses a blacklist"
		}
		ignoredDepthReporter(name, reason)
		delete(cfg.Discovery.Depth, name)
	}
	if len(cfg.Discovery.Depth) == 0 {
		cfg.Discovery.Depth = nil
	}
}

// Populate either whitelist or blacklist from map
func populateList(data map[string]string, key string, target any) error {
	if val, ok := data[key]; ok {
		trimmed := strings.TrimSpace(val)
		if len(trimmed) > 0 {
			if err := json.Unmarshal([]byte(trimmed), target); err != nil {
				return err
			}
		}
	}
	return nil
}

// Validate that exactly one of whitelist or blacklist is set
func validateLists(cfg *MeshsyncConfig) error {
	if len(cfg.BlackList) == 0 && len(cfg.WhiteList) == 0 {
		return ErrEmptyWatchList()
	}
	if len(cfg.BlackList) != 0 && len(cfg.WhiteList) != 0 {
		return ErrConflictingWatchList()
	}
	return nil
}

// Populate pipelines for whitelist case
func populatePipelinesFromWhiteList(cfg *MeshsyncConfig) {
	globalPipelines := filterWhitelistedPipelines(Pipelines[GlobalResourceKey], cfg.WhiteList)
	localPipelines := filterWhitelistedPipelines(Pipelines[LocalResourceKey], cfg.WhiteList)
	globalPipelines = appendCustomWhitelistedPipelines(globalPipelines, localPipelines, cfg.WhiteList)

	assignFilteredPipelines(cfg, globalPipelines, localPipelines)
}

// appendCustomWhitelistedPipelines registers valid whitelist entries absent from
// default Global/Local templates under GlobalResourceKey so custom CRDs (and
// LocalMeshsyncConfig CRDs) are neither dropped nor overwritten with default
// events by WatchCRDs.
func appendCustomWhitelistedPipelines(
	globalPipelines, localPipelines PipelineConfigs,
	whiteList []ResourceConfig,
) PipelineConfigs {
	seen := make(map[string]struct{}, len(whiteList))
	for _, entry := range whiteList {
		name := strings.TrimSpace(entry.Resource)
		if name == "" || !isValidResourceArg(name) {
			invalidWhitelistReporter(entry.Resource)
			continue
		}
		if globalPipelines.Contains(name) || localPipelines.Contains(name) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		globalPipelines = globalPipelines.Add(PipelineConfig{
			Name:      name,
			PublishTo: DefaultPublishingSubject,
			Events:    resolvePipelineEvents(entry.Events),
		})
	}
	return globalPipelines
}

func isValidResourceArg(name string) bool {
	gvr, _ := schema.ParseResourceArg(name)
	return gvr != nil && gvr.Resource != "" && gvr.Version != ""
}

// PipelineEventsFor returns a copy of the Events configured for name in c's
// whitelist, falling back to a copy of DefaultEvents when c is nil, name has no
// whitelist entry, or the matching entry leaves Events empty.
func (c *MeshsyncConfig) PipelineEventsFor(name string) []string {
	if c != nil {
		if entry, ok := findWhitelistEntry(c.WhiteList, name); ok {
			return resolvePipelineEvents(entry.Events)
		}
	}
	return resolvePipelineEvents(nil)
}

func findWhitelistEntry(whiteList []ResourceConfig, name string) (ResourceConfig, bool) {
	idx := slices.IndexFunc(whiteList, func(c ResourceConfig) bool {
		return strings.TrimSpace(c.Resource) == name
	})
	if idx == -1 {
		return ResourceConfig{}, false
	}
	return whiteList[idx], true
}

// resolvePipelineEvents preserves explicit non-empty event filters and falls back
// to DefaultEvents when Events is omitted or empty so publishItem does not
// silently drop all broker deliveries. Returned slices are always cloned so
// caller mutations cannot corrupt DefaultEvents or shared whitelist configs.
func resolvePipelineEvents(events []string) []string {
	if len(events) == 0 {
		return slices.Clone(DefaultEvents)
	}
	trimmed := make([]string, len(events))
	for i, event := range events {
		trimmed[i] = strings.TrimSpace(event)
	}
	return trimmed
}

func assignFilteredPipelines(cfg *MeshsyncConfig, globalPipelines, localPipelines PipelineConfigs) {
	if len(globalPipelines) > 0 || len(localPipelines) > 0 {
		cfg.Pipelines = make(map[string]PipelineConfigs)
	}
	if len(globalPipelines) > 0 {
		cfg.Pipelines[GlobalResourceKey] = globalPipelines
	}
	if len(localPipelines) > 0 {
		cfg.Pipelines[LocalResourceKey] = localPipelines
	}
}

// Filter pipelines based on whitelist
func filterWhitelistedPipelines(pipelines PipelineConfigs, whiteList []ResourceConfig) PipelineConfigs {
	result := make(PipelineConfigs, 0)
	for _, v := range pipelines {
		if config, ok := findWhitelistEntry(whiteList, v.Name); ok {
			v.Events = resolvePipelineEvents(config.Events)
			result = append(result, v)
		}
	}
	return result
}

// Populate pipelines for blacklist case
func populatePipelinesFromBlackList(cfg *MeshsyncConfig) {
	globalPipelines := filterBlacklistedPipelines(Pipelines[GlobalResourceKey], cfg.BlackList)
	localPipelines := filterBlacklistedPipelines(Pipelines[LocalResourceKey], cfg.BlackList)

	assignFilteredPipelines(cfg, globalPipelines, localPipelines)
}

// Filter pipelines based on blacklist
func filterBlacklistedPipelines(pipelines PipelineConfigs, blackList []string) PipelineConfigs {
	result := make(PipelineConfigs, 0)
	for _, v := range pipelines {
		if idx := slices.IndexFunc(blackList, func(c string) bool {
			return strings.TrimSpace(c) == v.Name
		}); idx == -1 {
			v.Events = resolvePipelineEvents(nil)
			result = append(result, v)
		}
	}
	return result
}
