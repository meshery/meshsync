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

// ResourceLookup returns the names of the resources the API server serves for
// gv. A group version it does not serve is an empty set, not an error.
type ResourceLookup func(ctx context.Context, gv schema.GroupVersion) (map[string]bool, error)

// NewResourceLookup returns a ResourceLookup backed by the API server's
// discovery endpoints. It uses the REST client directly because client-go's
// DiscoveryClient does not accept a context, so it could outlast the deadline.
func NewResourceLookup(client rest.Interface) ResourceLookup {
	return func(ctx context.Context, gv schema.GroupVersion) (map[string]bool, error) {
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
		served := make(map[string]bool, len(list.APIResources))
		for _, resource := range list.APIResources {
			served[resource.Name] = true
		}
		return served, nil
	}
}

// Snapshot tracks a one-shot discovery run: which configured resources the
// cluster serves, whether every initial object went through its event handler,
// and which writes failed. One Snapshot belongs to one run.
//
// The methods the pipeline and the Handler call accept a nil receiver and do
// nothing, so continuous discovery needs no separate code path.
type Snapshot struct {
	timeout   time.Duration
	requested []string
	lookup    ResourceLookup
	done      chan struct{}

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	groups  map[schema.GroupVersion]groupLookup
	entries map[string]*snapshotEntry
	err     error
	result  SnapshotResult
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
	// Cause is the context error when the run timed out or was stopped.
	Cause error
	// Err is set when discovery could not run at all.
	Err error
}

type groupLookup struct {
	served map[string]bool
	err    error
}

type snapshotEntry struct {
	unavailable   bool // not served, or configured in a way that loads nothing
	failed        bool // the lookup or the handler registration failed
	writeFailed   bool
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
func NewSnapshot(timeout time.Duration, requested []string, lookup ResourceLookup) *Snapshot {
	return &Snapshot{
		timeout:   timeout,
		requested: requested,
		lookup:    lookup,
		done:      make(chan struct{}),
		ctx:       context.Background(),
		cancel:    func() {},
		groups:    make(map[schema.GroupVersion]groupLookup),
		entries:   make(map[string]*snapshotEntry),
	}
}

// Begin starts the deadline shared by the availability check and every wait.
// Closing stopCh ends the run early.
func (s *Snapshot) Begin(stopCh <-chan struct{}) {
	if s == nil {
		return
	}
	s.ctx, s.cancel = context.WithTimeout(wait.ContextForChannel(stopCh), s.timeout)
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
	// Initial objects arrive as ADDED events, so a resource configured without
	// them would load and still write nothing.
	if gvr == nil || !slices.Contains(cfg.Events, string(broker.Add)) {
		entry.unavailable = true
		return false
	}
	group := s.groups[gvr.GroupVersion()]
	if group.err != nil {
		entry.failed = true
		return false
	}
	entry.unavailable = !group.served[gvr.Resource]
	return !entry.unavailable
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

// Finish computes the result and closes Done. Later events do not change the
// result. It must be called once, after the last wait.
func (s *Snapshot) Finish() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.result = s.resultLocked()
	s.cancel()
	close(s.done)
}

// Done is closed by Finish. It is nil, and so never ready, on a nil Snapshot.
func (s *Snapshot) Done() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.done
}

// Result returns the outcome. Before Finish it is the zero value, which is not
// Complete, so an unfinished run can never pass for a successful one.
func (s *Snapshot) Result() SnapshotResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result
}

func (s *Snapshot) resultLocked() SnapshotResult {
	result := SnapshotResult{Err: s.err, Missing: s.missingRequestsLocked()}
	s.sortEntriesLocked(&result)
	for _, names := range [][]string{result.Missing, result.WriteFailed, result.Skipped} {
		slices.Sort(names)
	}
	result.Complete = s.err == nil && result.Loaded > 0 &&
		len(result.Missing) == 0 && len(result.WriteFailed) == 0
	if !result.Complete {
		result.Cause = s.ctx.Err()
	}
	return result
}

// sortEntriesLocked files every resource under the outcome it had.
func (s *Snapshot) sortEntriesLocked(result *SnapshotResult) {
	for name, entry := range s.entries {
		if entry.writeFailed {
			result.WriteFailed = append(result.WriteFailed, name)
		}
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
