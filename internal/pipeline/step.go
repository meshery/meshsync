package pipeline

import (
	"context"
	"errors"
	"fmt"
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
// cache of a resource that can't be listed (no permission, a version that isn't
// served, a missing conversion webhook) never syncs, and must not hold back the
// others. The value is controller-runtime's default for the same wait.
const cacheSyncTimeout = 2 * time.Minute

type StartInformers struct {
	stopChan  chan struct{}
	informer  dynamicinformer.DynamicSharedInformerFactory
	log       logger.Handler
	timeout   time.Duration
	snapshot  *Snapshot // nil unless this is a one-shot run
	onStarted func(map[string]cache.Store)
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
// primed. The order is load-bearing: DynamicSharedInformerFactory.WaitForCacheSync
// only waits on informers that have already been started, so Start must run
// first. Calling WaitForCacheSync before Start makes it a no-op, so discovery
// proceeds against unprimed caches and reports an empty or partial cluster
// snapshot. WaitForCacheSync unblocks once every started informer has synced,
// early if stopChan is closed (shutdown or resync), or once the timeout is over.
// onStarted gets the stores before that wait, so one cache that can't sync does
// not hold back the others.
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

	si.informer.Start(si.stopChan)
	// No data means that no informer was registered, so there is nothing to hand over.
	if si.onStarted != nil && request != nil && request.Data != nil {
		if stores, ok := request.Data.(map[string]cache.Store); ok {
			si.onStarted(stores)
		} else if si.log != nil {
			si.log.Warnf("unexpected pipeline request data type %T (expected map[string]cache.Store); informer stores not handed over before the cache sync", request.Data)
		}
	}

	if si.snapshot != nil {
		si.snapshot.waitForHandlers()
	} else {
		si.waitForCaches()
	}

	var data any
	if request != nil {
		data = request.Data
	}

	return &Result{
		Error: nil,
		Data:  data,
	}
}

func (si *StartInformers) waitForCaches() {
	if si == nil || si.informer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(wait.ContextForChannel(si.stopChan), si.timeout)
	defer cancel()

	var unsynced []string
	for gvr, ok := range si.informer.WaitForCacheSync(ctx.Done()) {
		if !ok {
			unsynced = append(unsynced, gvr.String())
		}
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
