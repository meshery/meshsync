package config

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	stdlog "log"
	"reflect"
	"strings"

	"github.com/meshery/meshkit/errors"
	"github.com/meshery/meshkit/logger"
	"github.com/meshery/meshkit/utils"
	"golang.org/x/exp/slices"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
)

var (
	namespace = "meshery"          // Namespace for the Custom Resource
	crName    = "meshery-meshsync" // Name of the custom resource
	version   = "v1alpha1"         // Version of the Custom Resource
	group     = "meshery.io"       // Group for the Custom Resource
	resource  = "meshsyncs"        // Name of the Resource
)

// tierConfigField is the typed counterpart of TierConfigKey in the CR's spec.
const tierConfigField = "tierConfig"
// ParseMeshsyncCR turns a MeshSync custom resource into a MeshsyncConfig. It is
// shared by the one-off read at startup and the MeshSync CR watch, so both
// apply exactly the same parsing and whitelist/blacklist validation.
//
// An older or minimal MeshSync CR that omits spec.watch-list (or leaves both
// whitelist and blacklist keys empty in watch-list.data) falls back cleanly to
// GetMeshsyncCRDConfigsLocal instead of surfacing an error.
//
// The typed spec.tierConfig field, when set, replaces the tier-config key of
// watch-list.data.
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
	if err := setTypedTierConfig(crd, &configMap); err != nil {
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

// setTypedTierConfig stores spec.tierConfig as the tier-config key of configMap,
// so the typed field is parsed and validated exactly like that key. An absent or
// null field leaves configMap unchanged.
func setTypedTierConfig(crd *unstructured.Unstructured, configMap *corev1.ConfigMap) error {
	tierConfig, found, err := unstructured.NestedFieldNoCopy(crd.Object, "spec", tierConfigField)
	if err != nil {
		return ErrInitConfig(err)
	}
	if !found || tierConfig == nil {
		return nil
	}
	raw, err := json.Marshal(tierConfig)
	if err != nil {
		return ErrInitConfig(err)
	}
	if configMap.Data == nil {
		configMap.Data = make(map[string]string, 1)
	}
	configMap.Data[TierConfigKey] = string(raw)
	return nil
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

// MeshsyncCRGroupVersion returns the API group and version of the MeshSync CR.
func MeshsyncCRGroupVersion() string {
	return schema.GroupVersion{Group: group, Version: version}.String()
}

func GetMeshsyncCRD(ctx context.Context, dyClient dynamic.Interface) (*unstructured.Unstructured, error) {
	if isNilDynamicClient(dyClient) {
		return nil, ErrNilDynamicClient()
	}
	// initialize the group version resource to access the custom resource
	gvr := schema.GroupVersionResource{Version: version, Group: group, Resource: resource}
	return dyClient.Resource(gvr).Namespace(namespace).Get(ctx, crName, metav1.GetOptions{})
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
		sameStringSet(a.DisabledInfra, b.DisabledInfra, true)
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
)

func newConfigLogger() (logger.Handler, error) {
	return logger.New("meshsync-config", logger.Options{Format: logger.SyslogLogFormat})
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
// watch-list ConfigMap data, where ParseMeshsyncCR also puts the typed
// spec.tierConfig field. When absent or blank it returns (nil, nil),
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

	if cfg.Mode == "" {
		cfg.Mode = DiscoveryModeTiered
	}
	if cfg.Mode != DiscoveryModeTiered && cfg.Mode != DiscoveryModeWhitelistBlacklist {
		return nil, ErrInvalidTierConfig(errors.New(
			ErrInvalidTierConfigCode,
			errors.Alert,
			[]string{"Unsupported discovery mode in tier-config"},
			[]string{"Supported modes are tiered and whitelist-blacklist"},
			[]string{"An unrecognized mode value was provided in tier-config"},
			[]string{"Set mode to tiered or whitelist-blacklist, or omit it to default to tiered"},
		))
	}
	enabled, err := normalizeInfraList(cfg.EnabledInfra)
	if err != nil {
		return nil, err
	}
	disabled, err := normalizeInfraList(cfg.DisabledInfra)
	if err != nil {
		return nil, err
	}
	cfg.EnabledInfra = enabled
	cfg.DisabledInfra = disabled
	return &cfg, nil
}

func decodeTierConfig(trimmed string) (DiscoveryConfig, error) {
	var cfg DiscoveryConfig
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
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
	return cfg, nil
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
// false (startup), a malformed tier-config is reported loudly and left non-fatal
// so it never takes down legacy whitelist/blacklist discovery. When strict is
// true (hot-reload), the error is returned so callers fail safe.
func applyTierConfig(cfg *MeshsyncConfig, data map[string]string, strict bool) error {
	if cfg == nil {
		return nil
	}
	tierCfg, tierErr := populateTierConfig(data)
	if tierErr != nil {
		if strict {
			return tierErr
		}
		tierConfigErrorReporter(tierErr)
		return nil
	}
	cfg.Discovery = tierCfg
	return nil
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
