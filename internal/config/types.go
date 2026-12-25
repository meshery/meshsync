package config

import (
	"strings"

	"golang.org/x/exp/slices"
)

const (
	ServerKey                   = "server-config"
	PipelineNameKey             = "meshsync-pipeline"
	ResourcesKey                = "resources"
	GlobalResourceKey           = "global"
	LocalResourceKey            = "local"
	ListenersKey                = "listeners"
	LogStreamsKey               = "log-streams"
	BrokerURL                   = "broker-url"
	DefaultInfraDetectedSubject = "meshery.meshsync.infra-detected"
	RequestStream               = "request-stream"
	LogStream                   = "log-stream"
	ExecShell                   = "exec-shell"
	InformerStore               = "informer-store"
	OutputModeBroker            = "broker"
	OutputModeFile              = "file"
	DiscoveryKey                = "discovery"
	TierConfigKey               = "tier-config"

	// EnvBrokerContentDedup, when truthy, enables in-memory content-hash
	// deduplication on the broker output path so that byte-identical
	// republishes of the same resource are suppressed. It is OFF by default:
	// the dedup cache persists across informer resyncs, and a resync is also a
	// recovery path, so republishing everything (the default) is the safe
	// behaviour. Accepted truthy values are parsed by strconv.ParseBool
	// ("1", "t", "true", etc.).
	EnvBrokerContentDedup = "MESHSYNC_BROKER_CONTENT_DEDUP"
)

type PipelineConfigs []PipelineConfig

func (p PipelineConfigs) Add(pc PipelineConfig) PipelineConfigs {
	p = append(p, pc)
	return p
}

// Contains reports whether a pipeline with the given name is already present.
func (p PipelineConfigs) Contains(name string) bool {
	return slices.ContainsFunc(p, func(pc PipelineConfig) bool {
		return pc.Name == name
	})
}

func (p PipelineConfigs) Delete(pc PipelineConfig) PipelineConfigs {
	for index, pipelineConfig := range p {
		if pipelineConfig.Name == pc.Name {
			p = slices.Delete[PipelineConfigs](p, index, index+1)
			break
		}
	}
	return p
}

type PipelineConfig struct {
	Name      string         `json:"name" yaml:"name"`
	PublishTo string         `json:"publish-to" yaml:"publish-to"`
	Events    []string       `json:"events" yaml:"events"`
	Tier      Tier           `json:"tier,omitempty" yaml:"tier,omitempty"`
	Depth     DiscoveryDepth `json:"depth,omitempty" yaml:"depth,omitempty"`
}

// DiscoveryDepth controls how much of each Kubernetes object MeshSync fetches
// and caches for a watched resource kind.
type DiscoveryDepth string

const (
	// DiscoveryDepthFull watches whole objects via dynamic informers (default).
	DiscoveryDepthFull DiscoveryDepth = "full"
	// DiscoveryDepthShallow watches metadata only via PartialObjectMetadata informers.
	DiscoveryDepthShallow DiscoveryDepth = "shallow"
)

// DiscoveryMode describes how discovery configuration was supplied.
type DiscoveryMode string

const (
	// DiscoveryModeWhitelistBlacklist is the legacy flat whitelist/blacklist mode.
	DiscoveryModeWhitelistBlacklist DiscoveryMode = "whitelist-blacklist"
	// DiscoveryModeTiered enables tiered discovery and conditional Tier-3 infra gating.
	DiscoveryModeTiered DiscoveryMode = "tiered"
)

// Tier identifies a resource's discovery tier (FD1). Zero means unspecified
// (legacy behavior).
type Tier int

const (
	TierUnspecified Tier = 0
	Tier1           Tier = 1
	Tier2           Tier = 2
	Tier3           Tier = 3
)

// DiscoveryConfig controls tiered discovery, conditional Tier-3
// infrastructure gating, and per-kind discovery depth. Presence of a non-nil
// DiscoveryConfig on MeshsyncConfig (parsed from the CR's tier-config key)
// gates Tier-3 behavior and per-kind depth; when nil, MeshSync falls through
// to the legacy full-object whitelist/blacklist path unchanged.
type DiscoveryConfig struct {
	Mode          DiscoveryMode             `json:"mode,omitempty" yaml:"mode,omitempty"`
	EnabledInfra  []string                  `json:"enabledInfra,omitempty" yaml:"enabledInfra,omitempty"`
	DisabledInfra []string                  `json:"disabledInfra,omitempty" yaml:"disabledInfra,omitempty"`
	Depth         map[string]DiscoveryDepth `json:"depth,omitempty" yaml:"depth,omitempty"`
}

// DepthFor returns the effective discovery depth for the named resource
// (for example, "configmaps.v1."). A nil receiver, omitted resource, or empty
// depth defaults to DiscoveryDepthFull.
func (c *DiscoveryConfig) DepthFor(name string) DiscoveryDepth {
	if c == nil || len(c.Depth) == 0 {
		return DiscoveryDepthFull
	}
	if depth, ok := c.Depth[strings.TrimSpace(name)]; ok && depth == DiscoveryDepthShallow {
		return DiscoveryDepthShallow
	}
	return DiscoveryDepthFull
}

// IsInfraEnabled reports whether Tier-3 discovery is enabled for the named
// infrastructure. A nil DiscoveryConfig or any non-tiered mode disables Tier-3
// by default. Explicit DisabledInfra entries always take precedence over
// EnabledInfra.
func (c *DiscoveryConfig) IsInfraEnabled(name string) bool {
	if c == nil || name == "" || c.Mode != DiscoveryModeTiered {
		return false
	}
	if slices.Contains(c.DisabledInfra, name) {
		return false
	}
	if len(c.EnabledInfra) > 0 {
		return slices.Contains(c.EnabledInfra, name)
	}
	return true
}

type ListenerConfigs []ListenerConfig

type ListenerConfig struct {
	Name           string   `json:"name" yaml:"name"`
	ConnectionName string   `json:"connection-name" yaml:"connection-name"`
	PublishTo      string   `json:"publish-to" yaml:"publish-to"`
	SubscribeTo    string   `json:"subscribe-to" yaml:"subscribe-to"`
	Events         []string `json:"events" yaml:"events"`
}

// Meshsync configuration controls the resources meshsync produces and consumes
type MeshsyncConfig struct {
	BlackList []string                   `json:"blacklist" yaml:"blacklist"`
	Pipelines map[string]PipelineConfigs `json:"pipeline-configs,omitempty" yaml:"pipeline-configs,omitempty"`
	Listeners map[string]ListenerConfig  `json:"listener-config,omitempty" yaml:"listener-config,omitempty"`
	WhiteList []ResourceConfig           `json:"resource-configs" yaml:"resource-configs"`
	Discovery *DiscoveryConfig           `json:"discovery,omitempty" yaml:"discovery,omitempty"`
}

// Watched Resource configuration
type ResourceConfig struct {
	Resource string
	Events   []string
}

type OutputNamespaceSet map[string]bool

func NewOutputNamespaceSet(namespaces ...string) OutputNamespaceSet {
	set := make(OutputNamespaceSet, len(namespaces))

	for _, namespace := range namespaces {
		set[namespace] = true
	}

	return set
}

func (s OutputNamespaceSet) Contains(value string) bool {
	return s[value]
}

func (s OutputNamespaceSet) Allows(namespace string) bool {
	return len(s) == 0 || s.Contains(namespace)
}

type OutputResourceSet map[string]bool

func (s OutputResourceSet) Contains(value string) bool {
	return s[value]
}

func NewOutputResourceSet(resources []string) OutputResourceSet {
	set := make(OutputResourceSet, len(resources))

	for _, resource := range resources {
		resourceToLower := strings.ToLower(resource)
		set[resourceToLower] = true
		set[pluralize(resourceToLower)] = true
	}

	return set
}

type OutputFiltrationContainer struct {
	NamespaceSet OutputNamespaceSet
	ResourceSet  OutputResourceSet
}

func NewOutputFiltrationContainer(
	namespaceSet OutputNamespaceSet,
	resourceSet OutputResourceSet,
) OutputFiltrationContainer {
	return OutputFiltrationContainer{
		NamespaceSet: namespaceSet,
		ResourceSet:  resourceSet,
	}
}
