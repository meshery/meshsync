package pipeline

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/meshery/meshkit/logger"
	internalconfig "github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
)

type RegisterInformer struct {
	log              logger.Handler
	informer         dynamicinformer.DynamicSharedInformerFactory
	config           internalconfig.PipelineConfig
	emit             discovery.EmitFunc
	clusterID        string
	outputFiltration internalconfig.OutputFiltrationContainer
	snapshot         *Snapshot // nil unless this is a one-shot run
	stopChan         chan struct{}
	urlRetries       serviceURLRetries
}

func newRegisterInformerStep(
	log logger.Handler,
	informer dynamicinformer.DynamicSharedInformerFactory,
	config internalconfig.PipelineConfig,
	emit discovery.EmitFunc,
	clusterID string,
	outputFiltration internalconfig.OutputFiltrationContainer,
) *RegisterInformer {
	return &RegisterInformer{
		log:              log,
		informer:         informer,
		config:           config,
		emit:             emit,
		clusterID:        clusterID,
		outputFiltration: outputFiltration,
	}
}

// TODO: Find a way to respond when an informer has stopped for some reason unknown
// Exec - step interface
func (ri *RegisterInformer) Exec(request *Request) *Result {
	if ri == nil {
		return &Result{
			Error: ErrNilInformerFactory(),
			Data:  nil,
		}
	}

	gvr, _ := schema.ParseResourceArg(ri.config.Name)
	if gvr == nil {
		return &Result{
			Error: internalconfig.ErrInitConfig(fmt.Errorf("error parsing resource arg, gvr not found")),
			Data:  nil,
		}
	}

	if ri.informer == nil {
		return &Result{
			Error: ErrNilInformerFactory(),
			Data:  nil,
		}
	}

	// add the instance of store to the Result
	data := make(map[string]cache.Store)
	if request != nil && request.Data != nil {
		existing, ok := request.Data.(map[string]cache.Store)
		if !ok {
			return &Result{
				Error: ErrInvalidRequestData(request.Data),
				Data:  nil,
			}
		}
		if existing != nil {
			data = existing
		}
	}

	iclient := ri.informer.ForResource(*gvr)

	ri.registerHandlers(iclient.Informer())
	data[ri.config.Name] = iclient.Informer().GetStore()
	return &Result{
		Error: nil,
		Data:  data,
	}
}

// Cancel - step interface
func (ri *RegisterInformer) Cancel() error {
	return nil
}

// StartInformers Step

// cacheSyncTimeout limits how long discovery waits for the informer caches. The
// cache of a resource that is served but can't be listed (no permission, a
// missing conversion webhook) never syncs, and must not hold back the others.
// The value is controller-runtime's default for the same wait.
const cacheSyncTimeout = 2 * time.Minute

// cacheWait is the wait for one informer cache.
type cacheWait struct {
	gvr      schema.GroupVersionResource
	informer cache.SharedIndexInformer
	unserved *atomic.Bool // the API server answered 404 to the informer; nil if not tracked
}

func (w cacheWait) isUnserved() bool {
	return w.unserved != nil && w.unserved.Load()
}

// over reports whether there is nothing left to wait for. A resource that isn't
// served (its CRD is not installed) has nothing to load. Its informer keeps
// trying, so the resource is picked up if the CRD is installed later.
func (w cacheWait) over() bool {
	return w.informer.HasSynced() || w.isUnserved()
}

type StartInformers struct {
	stopChan chan struct{}
	informer dynamicinformer.DynamicSharedInformerFactory
	log      logger.Handler
	timeout  time.Duration
	snapshot *Snapshot // nil unless this is a one-shot run
}

func newStartInformersStep(stopChan chan struct{}, log logger.Handler, informer dynamicinformer.DynamicSharedInformerFactory) *StartInformers {
	return &StartInformers{
		log:      log,
		informer: informer,
		stopChan: stopChan,
		timeout:  cacheSyncTimeout,
	}
}

// Exec starts the registered informers, then blocks until their caches have
// primed; otherwise discovery would proceed against unprimed caches and report an
// empty or partial cluster snapshot. The order is load-bearing: an informer that
// isn't started never syncs, so Start must run first. The wait ends once every
// resource of this pipeline has synced or turned out not to be served, early if
// stopChan is closed (shutdown or resync), or once the timeout is over.
//
// A one-shot run waits for the event handlers too, on the snapshot's deadline
// instead of this step's timeout.
func (si *StartInformers) Exec(request *Request) *Result {
	if si == nil || si.informer == nil {
		return &Result{
			Error: ErrNilInformerFactory(),
			Data:  nil,
		}
	}

	var data any
	if request != nil {
		data = request.Data
	}
	stores, ok := data.(map[string]cache.Store)
	if !ok && data != nil {
		return &Result{
			Error: ErrInvalidRequestData(data),
			Data:  nil,
		}
	}

	si.informer.Start(si.stopChan)

	if si.snapshot != nil {
		si.snapshot.waitForHandlers()
	} else {
		si.waitForCaches(si.cacheWaits(stores))
	}

	return &Result{
		Error: nil,
		Data:  data,
	}
}

// cacheWaits returns a wait for each resource the earlier stages registered, which
// are the keys of stores. Informers that another pipeline added to the shared
// factory are left out.
func (si *StartInformers) cacheWaits(stores map[string]cache.Store) []cacheWait {
	waits := make([]cacheWait, 0, len(stores))
	for _, name := range slices.Sorted(maps.Keys(stores)) {
		gvr, _ := schema.ParseResourceArg(name)
		if gvr == nil {
			si.warnf("not waiting for the informer cache of %q: not a resource name", name)
			continue
		}
		w := cacheWait{gvr: *gvr, informer: si.informer.ForResource(*gvr).Informer()}
		w.unserved = unservedFlag(si.informer, *gvr)
		if w.unserved == nil {
			si.warnf("404 answers are not tracked for %s: if it isn't served, discovery waits %s for it", gvr, si.timeout)
		}
		waits = append(waits, w)
	}
	return waits
}

func (si *StartInformers) warnf(format string, args ...any) {
	if si.log != nil {
		si.log.Warnf(format, args...)
	}
}

// unprimedCaches names the resources whose caches have not synced, those that
// aren't served apart from the others.
func unprimedCaches(waits []cacheWait) (unsynced, unserved []string) {
	for _, w := range waits {
		switch {
		case w.informer.HasSynced():
		case w.isUnserved():
			unserved = append(unserved, w.gvr.String())
		default:
			unsynced = append(unsynced, w.gvr.String())
		}
	}
	return unsynced, unserved
}

func (si *StartInformers) waitForCaches(waits []cacheWait) {
	ctx, cancel := context.WithTimeout(wait.ContextForChannel(si.stopChan), si.timeout)
	defer cancel()

	over := make([]cache.InformerSynced, 0, len(waits))
	for _, w := range waits {
		over = append(over, w.over)
	}
	cache.WaitForCacheSync(ctx.Done(), over...)

	unsynced, unserved := unprimedCaches(waits)
	if si.log != nil && len(unserved) > 0 {
		si.log.Infof("not waiting for resources the API server doesn't serve: %v", unserved)
	}
	switch {
	case si.log == nil:
	case len(unsynced) == 0:
		si.log.Debug("informer caches synced")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// These informers keep trying, so their caches still fill up should the
		// resources become listable.
		si.log.Warnf("informer caches not primed after %s, continuing without them: %v", si.timeout, unsynced)
	default:
		// stopChan closed before the caches primed - the discovery was stopped or
		// resynced mid-sync, which is expected teardown rather than a hard failure,
		// so it does not fail the pipeline step.
		si.log.Debugf("informer caches not primed before discovery stopped: %v", unsynced)
	}
}

// Cancel - step interface
func (si *StartInformers) Cancel() error {
	return nil
}
