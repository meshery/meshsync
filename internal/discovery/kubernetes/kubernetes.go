// Package kubernetes is the Kubernetes discovery.Discoverer. It wraps the
// existing meshsync.Handler and internal/pipeline machinery without changing
// how Kubernetes discovery works: informers, resync, CRD watching and the
// broker request listeners all run exactly as before.
package kubernetes

import (
	"context"
	"errors"
	"sync"

	"github.com/meshery/meshkit/broker"
	"github.com/meshery/meshkit/config"
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/output"
	"github.com/meshery/meshsync/internal/pipeline"
	"github.com/meshery/meshsync/meshsync"
	"github.com/meshery/meshsync/pkg/model"
)

// Options holds what the Kubernetes Discoverer needs. The first group mirrors
// the arguments of meshsync.NewWithClusterID.
type Options struct {
	ClusterID        string
	Config           config.Handler
	KubeClient       *mesherykube.Client
	Log              logger.Handler
	Broker           broker.Handler
	OutputWriter     output.Writer
	ChannelPool      map[string]channels.GenericChannel
	OutputFiltration internalconfig.OutputFiltrationContainer

	// BlackList is the watch-list blacklist the CRD watch honours.
	BlackList []string
	// WatchCRDs starts the CRD watch and the MeshSync CR watch alongside
	// discovery (the MeshSync CR was read at startup).
	WatchCRDs bool
	// WatchList is the MeshSync CR watch-list in effect at startup, the
	// baseline the MeshSync CR watch compares changes against; nil when none
	// was read.
	WatchList *internalconfig.MeshsyncConfig
	// ListenToRequests starts the broker request listeners (broker output
	// mode only).
	ListenToRequests bool
	// DisableQueue bypasses output.QueuingWriter so discovery writes directly
	// to the downstream writer. Used for file-mode snapshots, which have no
	// broker ReSync recovery path and must remain lossless.
	DisableQueue bool
	// Snapshot makes Watch a one-shot run that returns once discovery has
	// loaded and written everything; nil means continuous discovery.
	Snapshot *pipeline.Snapshot
}

// Discoverer discovers a Kubernetes cluster through meshsync.Handler.
type Discoverer struct {
	handler          *meshsync.Handler
	watchCRDs        bool
	listenToRequests bool

	listenerMu     sync.Mutex
	listenerDone   chan struct{}
	shutdownCalled bool
}

var _ discovery.Discoverer = (*Discoverer)(nil)

// New builds a Kubernetes Discoverer. It constructs the meshsync.Handler the
// same way pkg/lib/meshsync.Run did before the Discoverer existed.
func New(opts Options) (*Discoverer, error) {
	h, err := meshsync.NewWithClusterID(
		opts.ClusterID,
		opts.Config,
		opts.KubeClient,
		opts.Log,
		opts.Broker,
		opts.OutputWriter,
		opts.ChannelPool,
		opts.OutputFiltration,
	)
	if err != nil {
		return nil, err
	}
	h.BlackList = opts.BlackList
	h.DisableQueue = opts.DisableQueue
	h.Snapshot = opts.Snapshot
	h.SetWatchList(opts.WatchList)

	return &Discoverer{
		handler:          h,
		watchCRDs:        opts.WatchCRDs,
		listenToRequests: opts.ListenToRequests,
	}, nil
}

// Platform returns model.PlatformKubernetes.
func (d *Discoverer) Platform() string {
	return model.PlatformKubernetes
}

// ScopeID returns the cluster ID (the kube-system namespace UID) from
// Options.ClusterID. It is empty when the ID is not known.
func (d *Discoverer) ScopeID(_ context.Context) (string, error) {
	if d == nil || d.handler == nil {
		return "", nil
	}
	return d.handler.ClusterID(), nil
}

// StatusSnapshot returns the live, in-memory discovery status snapshot from
// the underlying meshsync.Handler for the /statusz endpoint.
func (d *Discoverer) StatusSnapshot() meshsync.StatusSnapshot {
	if d == nil || d.handler == nil {
		return meshsync.StatusSnapshot{}
	}
	return d.handler.StatusSnapshot()
}

// QueueMetricsSnapshot returns the live queue telemetry snapshot from the
// underlying meshsync.Handler for the /metrics endpoint. The boolean is false
// when queue metrics are unavailable (for example, a custom recorder without
// Snapshot support).
func (d *Discoverer) QueueMetricsSnapshot() (output.QueueMetricsSnapshot, bool) {
	if d == nil || d.handler == nil {
		return output.QueueMetricsSnapshot{DropsByReason: map[string]int64{}}, false
	}
	return d.handler.QueueMetricsSnapshot()
}

// InventorySummary returns the live, in-memory cached object counts per
// resource from the underlying meshsync.Handler for /inventoryz and /metrics.
func (d *Discoverer) InventorySummary() meshsync.InventorySummary {
	if d == nil || d.handler == nil {
		return meshsync.InventorySummary{Resources: map[string]int{}}
	}
	return d.handler.InventorySummary()
}

// EventStatsSnapshot returns the live informer boundary event counters from
// the underlying meshsync.Handler for /metrics. The boolean is false before
// discovery initializes a recorder.
func (d *Discoverer) EventStatsSnapshot() (pipeline.EventStatsSnapshot, bool) {
	if d == nil || d.handler == nil {
		return pipeline.EventStatsSnapshot{}, false
	}
	return d.handler.EventStatsSnapshot()
}

// Discover is not supported on its own: Kubernetes informers list every
// resource before they start watching, so the initial inventory is emitted by
// Watch as ADD events.
func (d *Discoverer) Discover(_ context.Context, _ discovery.EmitFunc) error {
	return discovery.ErrDiscoverNotSupported(d.Platform())
}

// Watch runs Kubernetes discovery and blocks until it stops. A one-shot run
// (Options.Snapshot) also stops by itself; its outcome is in the Snapshot.
//
// It starts the CRD and MeshSync CR watches and the broker request listeners
// when enabled, then runs meshsync.Handler.Run. Discovery, both watches, the
// request listeners and any exec/log-stream sessions all stop when stopCh
// closes or when the channel pool's Stop channel closes, whichever comes
// first. Watch never closes the pool's Stop channel, so its owner can still
// close it without a double close. ctx is not used.
func (d *Discoverer) Watch(_ context.Context, stopCh <-chan struct{}, emit discovery.EmitFunc) error {
	if d == nil || d.handler == nil {
		return discovery.ErrBuildDiscoverer(model.PlatformKubernetes, errors.New("kubernetes discoverer handler is nil"))
	}
	d.handler.SetEmitFunc(emit)
	// Register stopCh before any Handler goroutine starts, so every loop sees
	// the combined stop signal.
	d.handler.SetStopChannel(stopCh)
	d.handler.Snapshot.Begin(stopCh)

	if d.watchCRDs {
		go d.handler.WatchCRDs()
		go d.handler.WatchMeshsyncCR()
	}
	var listenerDone chan struct{}
	if d.listenToRequests {
		// The listeners serve exec, log and informer-store requests over the
		// broker, so they only run when the output mode is broker. Guard startup
		// against Shutdown so a canceled Run cannot start a late listener, and
		// track listenerDone so both Watch and Shutdown wait for its deferred
		// Unsubscribe before returning.
		d.listenerMu.Lock()
		if !d.shutdownCalled {
			listenerDone = make(chan struct{})
			d.listenerDone = listenerDone
			go func() {
				defer close(listenerDone)
				d.handler.ListenToRequests()
			}()
		}
		d.listenerMu.Unlock()
	}

	d.handler.Run()
	if listenerDone != nil {
		<-listenerDone
	}
	return nil
}

// Shutdown waits for ListenToRequests (if started) to run its deferred
// Unsubscribe and exit, and prevents a late Watch from starting a new listener.
// Informer teardown remains driven by closing stopCh in Handler.Run so Shutdown
// never contends on the Handler's lifecycle lock. Safe to call repeatedly.
func (d *Discoverer) Shutdown() {
	if d == nil {
		return
	}
	d.listenerMu.Lock()
	d.shutdownCalled = true
	done := d.listenerDone
	d.listenerMu.Unlock()
	if done != nil {
		<-done
	}
}
