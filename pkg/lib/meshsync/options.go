package meshsync

import (
	"context"
	"reflect"
	"time"

	"github.com/meshery/meshkit/broker"
	mcp "github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/pkg/model"
)

type Options struct {
	// Platform selects the discovery platform; one of AllowedPlatforms.
	Platform           string
	OutputMode         string
	StopAfterDuration  time.Duration
	KubeConfig         []byte
	OutputFileName     string
	OutputExtendedFile bool
	BrokerHandler      broker.Handler
	Context            context.Context
	OnlyK8sNamespaces  []string
	OnlyK8sResources   []string

	Version               string
	PingEndpoint          string
	MeshkitConfigProvider string

	// MeshsyncCRNamespace is the namespace of the MeshSync custom resource.
	// Run looks for the resource there first and then in "meshery", where it
	// has always looked. It goes on to "meshery" when the resource is not
	// there, and also when it is not allowed to read it there, which it logs
	// as a warning. A read that fails for another reason is retried.
	// Empty means "meshery" only.
	MeshsyncCRNamespace string

	// Set together by WithExitAfterSync.
	exitAfterSync bool
	syncTimeout   time.Duration
}

// DefaultOptions are the options Run starts from before applying the
// OptionsSetter arguments it is given.
var DefaultOptions = Options{
	Platform:           model.PlatformKubernetes,
	StopAfterDuration:  -1,    // -1 turns it off
	KubeConfig:         nil,   // if nil, tries to detect kube config by the means of github.com/meshery/meshkit/utils/kubernetes/client.go:DetectKubeConfig
	OutputExtendedFile: false, // if true, then extended output file is generated in addition to general one
	BrokerHandler:      nil,   // if nil, will instantiate broker connection itself
	Context:            context.Background(),

	Version:               "Not Set",
	PingEndpoint:          ":8222/connz",
	MeshkitConfigProvider: mcp.ViperKey,
}

// DefautOptions is the original, misspelled name of DefaultOptions. It
// starts with the same value. Callers that still assign to it keep working:
// when only DefautOptions has been changed, Run starts from it instead of
// DefaultOptions (see startingOptions).
//
// Deprecated: use DefaultOptions.
var DefautOptions = DefaultOptions

// initialDefaultOptions is the value DefaultOptions and DefautOptions both
// hold at package initialization. startingOptions compares against it to tell
// which of the two names a caller has changed.
var initialDefaultOptions = DefaultOptions

// startingOptions returns the options Run starts from. That is DefaultOptions,
// unless a caller changed only the deprecated DefautOptions, in which case it
// is DefautOptions, so code written against the old name behaves as before.
// If both were changed, DefaultOptions wins.
func startingOptions() Options {
	if reflect.DeepEqual(DefaultOptions, initialDefaultOptions) &&
		!reflect.DeepEqual(DefautOptions, initialDefaultOptions) {
		return DefautOptions
	}
	return DefaultOptions
}

// AllowedPlatforms lists the discovery platforms Run accepts.
var AllowedPlatforms = []string{
	model.PlatformKubernetes,
}

var AllowedOutputModes = []string{
	config.OutputModeBroker,
	config.OutputModeFile,
}

type OptionsSetter func(*Options)

// value is one of the AllowedPlatforms
func WithPlatform(value string) OptionsSetter {
	return func(o *Options) {
		o.Platform = value
	}
}

// value is one of the AllowedOutputModes
func WithOutputMode(value string) OptionsSetter {
	return func(o *Options) {
		o.OutputMode = value
	}
}

func WithStopAfterDuration(value time.Duration) OptionsSetter {
	return func(o *Options) {
		o.StopAfterDuration = value
	}
}

// WithExitAfterSync makes Run take one snapshot: it returns once every resource
// is loaded and written, or after syncTimeout at the latest. Run returns an
// *IncompleteSyncError when the snapshot is not complete.
//
// It needs the file output mode and a positive syncTimeout, and cannot be
// combined with WithStopAfterDuration.
func WithExitAfterSync(syncTimeout time.Duration) OptionsSetter {
	return func(o *Options) {
		o.exitAfterSync = true
		o.syncTimeout = syncTimeout
	}
}

// value here is all what is good to pass to github.com/meshery/meshkit/utils/kubernetes/client.go:DetectKubeConfig
func WithKubeConfig(value []byte) OptionsSetter {
	return func(o *Options) {
		o.KubeConfig = value
	}
}

func WithOutputFileName(value string) OptionsSetter {
	return func(o *Options) {
		o.OutputFileName = value
	}
}

func WithOutputExtendedFile(value bool) OptionsSetter {
	return func(o *Options) {
		o.OutputExtendedFile = value
	}
}

func WithBrokerHandler(value broker.Handler) OptionsSetter {
	return func(o *Options) {
		o.BrokerHandler = value
	}
}

// WithContext sets the cancellation context for Run. A nil value is treated as
// context.Background().
func WithContext(value context.Context) OptionsSetter {
	return func(o *Options) {
		o.Context = value
	}
}

func WithOnlyK8sNamespaces(value ...string) OptionsSetter {
	return func(o *Options) {
		o.OnlyK8sNamespaces = value
	}
}

func WithOnlyK8sResources(value []string) OptionsSetter {
	return func(o *Options) {
		o.OnlyK8sResources = value
	}
}

func WithVersion(value string) OptionsSetter {
	return func(o *Options) {
		o.Version = value
	}
}

func WithPingEndpoint(value string) OptionsSetter {
	return func(o *Options) {
		o.PingEndpoint = value
	}
}

func WithMeshkitConfigProvider(value string) OptionsSetter {
	return func(o *Options) {
		o.MeshkitConfigProvider = value
	}
}

// WithMeshsyncCRNamespace sets the namespace of the MeshSync custom resource;
// see Options.MeshsyncCRNamespace.
func WithMeshsyncCRNamespace(value string) OptionsSetter {
	return func(o *Options) {
		o.MeshsyncCRNamespace = value
	}
}
