package meshsync

import (
	"context"
	"reflect"
	"sync"
	"time"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/config"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/infra"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/internal/pipeline"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
)

// Handler contains all handlers, channels, clients, and other parameters for an adapter.
// Use type embedding in a specific adapter to extend it.
type Handler struct {
	Config config.Handler
	Log    logger.Handler
	Broker broker.Handler

	clusterID        string
	informer         dynamicinformer.DynamicSharedInformerFactory
	metadataInformer metadatainformer.SharedInformerFactory
	kindResolver     pipeline.KindResolver
	kubeClient       *mesherykube.Client
	// channelPool holds the fixed system channels (Stop/OS/ReSync) and is
	// read-only after construction. Dynamic exec/log-stream sessions live in
	// sessions (guarded by sessionsMu), not here, so the two never race.
	channelPool           map[string]channels.GenericChannel
	sessions              map[string]channels.StopChannel
	sessionsMu            sync.Mutex
	sessionsWg            sync.WaitGroup
	snapshotOnce          sync.Once
	snapshotSem           chan struct{}
	inventoryMu           sync.Mutex
	cancelInventory       context.CancelFunc // ends the last requested round of inventories
	streamChannelPoolOnce sync.Once
	poolTickerInterval    time.Duration
	stores                map[string]cache.Store
	storesMu              sync.RWMutex
	tier3Stores           map[string]map[string]cache.Store
	// emit receives every discovered resource. New sets it to the given
	// output.Writer (via discovery.WriterEmitFunc); the Kubernetes Discoverer
	// replaces it with its own EmitFunc before Run starts.
	emit             discovery.EmitFunc
	outputReset      func()
	outputFiltration internalconfig.OutputFiltrationContainer

	// BlackList is the watch-list blacklist; the CRD watch skips the CRDs it names.
	// Once Run starts, it is read and written only under configMu.
	BlackList []string

	// configMu serialises every read-modify-write of the ResourcesKey pipelines,
	// BlackList, knownCRDs and watchList, which the CRD watch and the MeshSync
	// CR watch both change.
	configMu sync.Mutex
	// knownCRDs holds the pipeline name of every CRD the CRD watch has seen,
	// including blacklisted ones.
	knownCRDs map[string]struct{}
	// watchList is the MeshSync CR watch-list in effect; nil when none was
	// read at startup.
	watchList *internalconfig.MeshsyncConfig

	// Debounce and discovery lifecycle fields
	DebounceDuration       time.Duration
	InformerUpdater        func() error
	DiscoveryStarter       func(pipelineCh chan struct{})
	QueueConfig            output.QueueConfig
	DisableQueue           bool
	queueMetrics           *output.AtomicQueueMetrics
	eventStats             *pipeline.EventStats
	lifecycleMu            sync.Mutex
	currentPipelineCh      chan struct{}
	currentQueue           *output.QueuingWriter
	currentQueueDeactivate func()
	currentEmit            discovery.EmitFunc
	discoveryWg            sync.WaitGroup
	urlRetryWg             sync.WaitGroup
	stopped                bool
	statusMu               sync.Mutex
	lastResyncAt           time.Time
	lastDiscoveryError     string

	// Snapshot makes Run a one-shot run that returns once discovery has loaded
	// and written everything; nil means continuous discovery.
	Snapshot *pipeline.Snapshot

	// Tier-3 conditional pipeline tracking (guarded by tier3Mu)
	tier3Mu                   sync.Mutex
	initialTier3Adds          map[string]struct{} // nil after the first discovery pass
	tier3Managers             map[string]*tier3Pipeline
	tier3Delegated            map[string]infra.DetectedInfra
	tier3DelegatedDesired     map[string]infra.DetectedInfra
	tier3DelegatedRetryCancel chan struct{}
	tier3DelegatedPublishMu   sync.Mutex
	tier3DelegatedRetryWg     sync.WaitGroup
	tier3Wg                   sync.WaitGroup
	tier3URLRetryWg           sync.WaitGroup
	// Optional test/extension hooks; nil uses defaults in tier3.go.
	tier3Signatures         []infra.InfraSignature
	tier3Starter            func(name string, pipelineConfigs map[string]internalconfig.PipelineConfigs, stopCh chan struct{})
	delegatedRetryBaseDelay time.Duration
	delegatedRetryMaxDelay  time.Duration

	// extraStop is the optional stop signal set by SetStopChannel; stopCh is
	// the resolved signal every loop selects on, built once by stopSignal.
	extraStop <-chan struct{}
	stopOnce  sync.Once
	stopCh    <-chan struct{}
}

func GetListOptionsFunc(config config.Handler) (func(*v1.ListOptions), error) {
	// Resource filtering is handled by the whitelist/blacklist watch-list in
	// internal/config/crd_config.go, which decides which informers get registered;
	// this returns a no-op so the shared informer factory builds without duplicating
	// (and previously mis-applying) that filtering here.
	return func(*v1.ListOptions) {}, nil
}

// New looks up the cluster ID and builds a Handler. A failed lookup is logged
// and leaves the ID empty.
func New(
	config config.Handler,
	kubeClient *mesherykube.Client,
	log logger.Handler,
	br broker.Handler,
	ow output.Writer,
	pool map[string]channels.GenericChannel,
	outputFiltration internalconfig.OutputFiltrationContainer,
) (*Handler, error) {
	clusterID := ""
	if kubeClient != nil && kubeClient.KubeClient != nil {
		var err error
		clusterID, err = kubeClient.ClusterID(context.TODO())
		if err != nil {
			if log != nil {
				log.Error(err)
			}
			clusterID = ""
		}
	}
	return NewWithClusterID(clusterID, config, kubeClient, log, br, ow, pool, outputFiltration)
}

// NewWithClusterID is New for a caller that already looked up the cluster ID.
// It sends no request. An empty clusterID means the ID is not known.
func NewWithClusterID(
	clusterID string,
	config config.Handler,
	kubeClient *mesherykube.Client,
	log logger.Handler,
	br broker.Handler,
	ow output.Writer,
	pool map[string]channels.GenericChannel,
	outputFiltration internalconfig.OutputFiltrationContainer,
) (*Handler, error) {
	listOptionsFunc, err := GetListOptionsFunc(config)
	if err != nil {
		return nil, err
	}

	var dynamicKubeClient dynamic.Interface
	var metadataInformer metadatainformer.SharedInformerFactory
	kindResolver := pipeline.DefaultKindResolver()
	if kubeClient != nil {
		dynamicKubeClient = kubeClient.DynamicKubeClient
		metadataInformer = startupMetadataInformer(config, kubeClient, log, listOptionsFunc)
		if kubeClient.KubeClient != nil {
			kindResolver = pipeline.NewDiscoveryKindResolver(kubeClient.KubeClient.Discovery().RESTClient())
		}
	}
	informer := GetDynamicInformer(config, dynamicKubeClient, listOptionsFunc)

	var outputReset func()
	if r, ok := ow.(output.ResettableWriter); ok && !isNilResettableWriter(r) {
		outputReset = r.Reset
	}

	return &Handler{
		Config:           config,
		Log:              log,
		Broker:           br,
		emit:             discovery.WriterEmitFunc(ow),
		outputReset:      outputReset,
		informer:         informer,
		metadataInformer: metadataInformer,
		kindResolver:     kindResolver,
		kubeClient:       kubeClient,
		clusterID:        clusterID,
		channelPool:      pool,
		sessions:         make(map[string]channels.StopChannel),
		initialTier3Adds: make(map[string]struct{}),
		tier3Managers:    make(map[string]*tier3Pipeline),
		tier3Delegated:   make(map[string]infra.DetectedInfra),
		outputFiltration: outputFiltration,
	}, nil
}

// ClusterID returns the identity of the cluster this Handler discovers, as
// derived by MeshKit's Kubernetes client when the Handler was built.
func (h *Handler) ClusterID() string {
	if h == nil {
		return ""
	}
	return h.clusterID
}

// SetEmitFunc replaces the function every discovered resource is handed to.
// It must be called before Run; a nil handler or nil emit is ignored.
func (h *Handler) SetEmitFunc(emit discovery.EmitFunc) {
	if h == nil || emit == nil {
		return
	}
	h.emit = emit
}

func isNilResettableWriter(r output.ResettableWriter) bool {
	if r == nil {
		return true
	}
	rv := reflect.ValueOf(r)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func GetDynamicInformer(config config.Handler, dynamicKubeClient dynamic.Interface, listOptionsFunc func(*v1.ListOptions)) dynamicinformer.DynamicSharedInformerFactory {
	return dynamicinformer.NewFilteredDynamicSharedInformerFactory(dynamicKubeClient, 0, v1.NamespaceAll, listOptionsFunc)
}

// startupMetadataInformer builds the metadata-only informer factory for New. A
// client failure is not fatal and returns nil: full-depth kinds still work, and
// shallow kinds are skipped until a resync recreates the informer factories.
func startupMetadataInformer(
	config config.Handler,
	kubeClient *mesherykube.Client,
	log logger.Handler,
	listOptionsFunc func(*v1.ListOptions),
) metadatainformer.SharedInformerFactory {
	metadataClient, err := newMetadataClient(&kubeClient.RestConfig)
	if err != nil {
		if log != nil {
			log.Warn(ErrNewInformer(err))
		}
		return nil
	}
	return GetMetadataInformer(config, metadataClient, listOptionsFunc)
}

// newMetadataClient creates the client behind the metadata-only informers of
// shallow kinds. Tests replace it to simulate a failure.
var newMetadataClient = metadata.NewForConfig

func GetMetadataInformer(config config.Handler, metadataClient metadata.Interface, listOptionsFunc func(*v1.ListOptions)) metadatainformer.SharedInformerFactory {
	if metadataClient == nil {
		return nil
	}
	return metadatainformer.NewFilteredSharedInformerFactory(metadataClient, 0, v1.NamespaceAll, listOptionsFunc)
}
