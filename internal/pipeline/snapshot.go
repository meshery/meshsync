package pipeline

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/meshery/meshkit/broker"
	internalconfig "github.com/meshery/meshsync/internal/config"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

// ResourceLookup returns the resources the API server serves for gv, as a map
// from resource name to kind. A group version it does not serve is an empty map,
// not an error.
type ResourceLookup func(ctx context.Context, gv schema.GroupVersion) (map[string]string, error)

// NewResourceLookup returns a ResourceLookup backed by the API server's
// discovery endpoints. It uses the REST client directly because client-go's
// DiscoveryClient does not accept a context, so it could outlast the deadline.
func NewResourceLookup(client rest.Interface) ResourceLookup {
	return func(ctx context.Context, gv schema.GroupVersion) (map[string]string, error) {
		path := []string{"/apis", gv.Group, gv.Version}
		if gv.Group == "" {
			path = []string{"/api", gv.Version}
		}
		list := &metav1.APIResourceList{}
		err := client.Get().AbsPath(path...).Do(ctx).Into(list)
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		served := make(map[string]string, len(list.APIResources))
		for _, resource := range list.APIResources {
			served[resource.Name] = resource.Kind
		}
		return served, nil
	}
}

// Snapshot tracks a one-shot discovery run: which configured resources the
// cluster serves, whether every initial object went through its event handler,
// and which writes failed. One Snapshot belongs to one run.
//
// Every method the pipeline, the Handler and Run call accepts a nil receiver, so continuous discovery needs no separate code path.
type Snapshot struct {
	timeout   time.Duration
	requested []string
	lookup    ResourceLookup
	interrupt func()
	done      chan struct{}
	ctx       context.Context

	mu       sync.Mutex
	groups   map[schema.GroupVersion]groupLookup
	entries  map[string]*snapshotEntry
	err      error
	stopped  bool
	finished bool
	result   SnapshotResult
}

// SnapshotResult is the outcome of a one-shot run. All names are sorted.
type SnapshotResult struct {
	// Complete is true when every available resource was loaded and written.
	Complete bool
	// Loaded counts the resources that were loaded.
	Loaded int
	// Missing names the resources that did not load, and the requested names
	// that match no configured resource.
	Missing []string
	// WriteFailed names the resources with at least one failed write.
	WriteFailed []string
	// Skipped names the built-in defaults that are not available.
	Skipped []string
	// Cause is the context error when loading timed out or was stopped.
	Cause error
	// Err is set when discovery could not run at all.
	Err error
}

type groupLookup struct {
	served map[string]string
	err    error
}

type snapshotEntry struct {
	unavailable   bool // the cluster does not serve it
	failed        bool // it is or may be served, but cannot be loaded
	writeFailed   bool
	writing       int // writes in progress
	registrations []cache.ResourceEventHandlerRegistration
}

func (e *snapshotEntry) loaded() bool {
	if e.unavailable || e.failed || len(e.registrations) == 0 {
		return false
	}
	for _, registration := range e.registrations {
		if !registration.HasSynced() {
			return false
		}
	}
	return true
}

// NewSnapshot returns the tracker of one one-shot run. requested holds the
// resource names the user asked for; it is empty when the run is unrestricted.
// interrupt, if not nil, is called once the run is out of time or stopped; it
// must release writes that are still blocked.
func NewSnapshot(timeout time.Duration, requested []string, lookup ResourceLookup, interrupt func()) *Snapshot {
	if interrupt == nil {
		interrupt = func() {}
	}
	return &Snapshot{
		timeout:   timeout,
		requested: requested,
		lookup:    lookup,
		interrupt: interrupt,
		done:      make(chan struct{}),
		ctx:       context.Background(),
		groups:    make(map[schema.GroupVersion]groupLookup),
		entries:   make(map[string]*snapshotEntry),
	}
}

// Begin starts the deadline shared by the availability check, every wait and
// the writes. Closing stopCh ends the run early.
func (s *Snapshot) Begin(stopCh <-chan struct{}) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(wait.ContextForChannel(stopCh), s.timeout)
	s.ctx = ctx
	context.AfterFunc(ctx, func() {
		cancel()
		s.interrupt()
	})
}

// Admit returns the configs of the pipeline stages reduced to the resources
// worth watching: those selected by resourceSet that the API server serves. It
// records why each other selected resource is left out.
func (s *Snapshot) Admit(
	configs map[string]internalconfig.PipelineConfigs,
	resourceSet internalconfig.OutputResourceSet,
) map[string]internalconfig.PipelineConfigs {
	if s == nil {
		return configs
	}

	selected := make(map[string]internalconfig.PipelineConfigs, 2)
	for _, stage := range []string{internalconfig.GlobalResourceKey, internalconfig.LocalResourceKey} {
		for _, cfg := range configs[stage] {
			if !shouldFilterOutByName(cfg.Name, resourceSet) {
				selected[stage] = append(selected[stage], cfg)
			}
		}
	}
	s.lookupGroups(selected)

	s.mu.Lock()
	defer s.mu.Unlock()
	admitted := make(map[string]internalconfig.PipelineConfigs, len(selected))
	for stage, stageConfigs := range selected {
		for _, cfg := range stageConfigs {
			if s.admitLocked(cfg) {
				admitted[stage] = append(admitted[stage], cfg)
			}
		}
	}
	return admitted
}

func (s *Snapshot) admitLocked(cfg internalconfig.PipelineConfig) bool {
	entry := s.entryLocked(cfg.Name)
	gvr, _ := schema.ParseResourceArg(cfg.Name)
	if gvr == nil {
		entry.unavailable = true
		return false
	}
	group := s.groups[gvr.GroupVersion()]
	if group.err != nil {
		entry.failed = true
		return false
	}
	if _, ok := group.served[gvr.Resource]; !ok {
		entry.unavailable = true
		return false
	}
	// Initial objects arrive as ADDED events. A served resource configured
	// without them would load and write nothing, so it cannot be snapshotted.
	entry.failed = !slices.Contains(cfg.Events, string(broker.Add))
	return !entry.failed
}

func (s *Snapshot) entryLocked(name string) *snapshotEntry {
	entry, ok := s.entries[name]
	if !ok {
		entry = &snapshotEntry{}
		s.entries[name] = entry
	}
	return entry
}

// lookupGroups asks the API server, concurrently, about each group version it
// was not asked about yet.
func (s *Snapshot) lookupGroups(selected map[string]internalconfig.PipelineConfigs) {
	found := make(map[schema.GroupVersion]*groupLookup)
	var wg sync.WaitGroup
	for _, gv := range s.unknownGroups(selected) {
		result := &groupLookup{}
		found[gv] = result
		wg.Go(func() {
			result.served, result.err = s.lookup(s.ctx, gv)
		})
	}
	wg.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	for gv, result := range found {
		s.groups[gv] = *result
	}
	s.checkConnectionLocked()
}

func (s *Snapshot) unknownGroups(selected map[string]internalconfig.PipelineConfigs) []schema.GroupVersion {
	s.mu.Lock()
	defer s.mu.Unlock()
	var groups []schema.GroupVersion
	for _, configs := range selected {
		for _, cfg := range configs {
			gvr, _ := schema.ParseResourceArg(cfg.Name)
			if gvr == nil {
				continue
			}
			gv := gvr.GroupVersion()
			if _, known := s.groups[gv]; !known && !slices.Contains(groups, gv) {
				groups = append(groups, gv)
			}
		}
	}
	return groups
}

// checkConnectionLocked records a connection error when the API server answered
// none of the lookups. Running out of time is an incomplete run instead.
func (s *Snapshot) checkConnectionLocked() {
	if len(s.groups) == 0 || s.ctx.Err() != nil {
		return
	}
	var lookupErr error
	for _, group := range s.groups {
		var status apierrors.APIStatus
		if group.err == nil || errors.As(group.err, &status) {
			return
		}
		lookupErr = group.err
	}
	s.err = ErrReachAPIServer(lookupErr)
}

// track records the handler registration of a resource; err is what
// AddEventHandler returned.
func (s *Snapshot) track(name string, registration cache.ResourceEventHandlerRegistration, err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entryLocked(name)
	if err != nil {
		entry.failed = true
		return
	}
	entry.registrations = append(entry.registrations, registration)
}

// write runs one write of an object of the named resource and records whether
// it failed. A write that never returns counts as failed too.
func (s *Snapshot) write(name string, do func() error) error {
	if s == nil {
		return do()
	}
	s.addWriting(name, 1)
	defer s.addWriting(name, -1)
	err := do()
	if err != nil {
		s.recordWriteFailure(name)
	}
	return err
}

func (s *Snapshot) addWriting(name string, delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entryLocked(name).writing += delta
}

// recordWriteFailure marks a resource as having an object that was not written.
func (s *Snapshot) recordWriteFailure(name string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entryLocked(name).writeFailed = true
}

// waitForHandlers blocks until the event handler of every tracked resource has
// returned for each initial object, or the run's deadline or stop ends it. A
// registration's HasSynced implies the informer's own, so this covers both.
func (s *Snapshot) waitForHandlers() {
	s.mu.Lock()
	var synced []cache.InformerSynced
	for _, entry := range s.entries {
		for _, registration := range entry.registrations {
			synced = append(synced, registration.HasSynced)
		}
	}
	s.mu.Unlock()
	cache.WaitForCacheSync(s.ctx.Done(), synced...)
}

// Fail records an error that kept discovery from running.
func (s *Snapshot) Fail(err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// Interrupt records that the run was stopped before discovery was done, although
// every resource watched so far may be loaded. The run is not complete then.
func (s *Snapshot) Interrupt() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
}

// Finish records what was loaded and closes Done, which tells the Handler to
// shut down. Call it after the last wait; further calls do nothing.
func (s *Snapshot) Finish() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return
	}
	s.finished = true
	s.result = s.loadResultLocked()
	close(s.done)
}

// Done is closed by Finish. It is nil, and so never ready, on a nil Snapshot.
func (s *Snapshot) Done() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.done
}

// Result returns the outcome. Read it once the informers have stopped: objects
// that arrive between Finish and that moment are written too, and a failure
// there still counts. A run that did not reach Finish is never Complete.
func (s *Snapshot) Result() SnapshotResult {
	if s == nil {
		return SnapshotResult{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result := s.result
	for name, entry := range s.entries {
		if entry.writeFailed || entry.writing > 0 {
			result.WriteFailed = append(result.WriteFailed, name)
		}
	}
	slices.Sort(result.WriteFailed)
	result.Complete = result.Complete && len(result.WriteFailed) == 0
	return result
}

// loadResultLocked returns the result without the write failures, which can
// still happen until the informers have stopped.
func (s *Snapshot) loadResultLocked() SnapshotResult {
	result := SnapshotResult{Err: s.err, Missing: s.missingRequestsLocked()}
	s.sortEntriesLocked(&result)
	slices.Sort(result.Missing)
	slices.Sort(result.Skipped)
	result.Complete = s.err == nil && !s.stopped && result.Loaded > 0 && len(result.Missing) == 0
	if !result.Complete {
		result.Cause = s.ctx.Err()
		if result.Cause == nil && s.stopped {
			result.Cause = context.Canceled
		}
	}
	return result
}

// sortEntriesLocked files every resource under the outcome it had.
func (s *Snapshot) sortEntriesLocked(result *SnapshotResult) {
	for name, entry := range s.entries {
		switch {
		case entry.loaded():
			result.Loaded++
		case !entry.unavailable:
			result.Missing = append(result.Missing, name)
		case !slices.Contains(result.Missing, name):
			result.Skipped = append(result.Skipped, name)
		}
	}
}

// missingRequestsLocked returns what the user asked for and the cluster cannot
// provide: a requested name that matches no configured resource, or the matches
// of a name when none of them is available. One available match is enough, so
// "node" is satisfied by nodes.v1. even next to an unusable node.v1. entry.
func (s *Snapshot) missingRequestsLocked() []string {
	var missing []string
	for _, request := range s.requested {
		resourceSet := internalconfig.NewOutputResourceSet([]string{request})
		var unavailable []string
		available := false
		for name, entry := range s.entries {
			if shouldFilterOutByName(name, resourceSet) {
				continue
			}
			if entry.unavailable {
				unavailable = append(unavailable, name)
			} else {
				available = true
			}
		}
		switch {
		case available:
		case len(unavailable) == 0:
			missing = append(missing, request)
		default:
			missing = append(missing, unavailable...)
		}
	}
	slices.Sort(missing)
	return slices.Compact(missing)
}
