package meshsync

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/channels"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/discovery"
	"github.com/meshery/meshsync/internal/pipeline"
)

// snapshotTeardownGrace is how long a one-shot run waits for discovery to shut
// down after its deadline or after it was told to stop.
const snapshotTeardownGrace = time.Second

// IncompleteSyncError is returned by Run when WithExitAfterSync is set and the
// snapshot is not complete. The partial output file is kept. Both lists are
// empty when the cluster had nothing to load.
//
// It matches context.DeadlineExceeded with errors.Is after a timeout, and
// context.Canceled when the run was interrupted.
type IncompleteSyncError struct {
	// Missing names the resources that did not load, for example "secrets.v1.",
	// and the requested names that match no resource.
	Missing []string
	// WriteFailed names the resources with at least one failed write.
	WriteFailed []string

	cause error
}

func (e *IncompleteSyncError) Error() string {
	return pipeline.ErrIncompleteSnapshot(e.Missing, e.WriteFailed, e.cause).Error()
}

// Unwrap exposes the MeshKit error and, if any, the cause.
func (e *IncompleteSyncError) Unwrap() []error {
	errs := []error{pipeline.ErrIncompleteSnapshot(e.Missing, e.WriteFailed, e.cause)}
	if e.cause != nil {
		errs = append(errs, e.cause)
	}
	return errs
}

func (o *Options) validateExitAfterSync() error {
	switch {
	case !o.exitAfterSync:
		return nil
	case o.OutputMode != config.OutputModeFile:
		return config.ErrInvalidExitAfterSync("Exit-after-sync is only available in file output mode")
	case o.StopAfterDuration > -1:
		return config.ErrInvalidExitAfterSync("Exit-after-sync cannot be combined with a stop-after duration")
	case o.syncTimeout <= 0:
		return config.ErrInvalidExitAfterSync("The sync timeout must be greater than zero")
	}
	return nil
}

// newSnapshot returns the tracker of a one-shot run, or nil in continuous mode.
// interrupt releases blocked writes when the run is out of time or stopped.
func newSnapshot(options Options, kubeClient *mesherykube.Client, interrupt func()) *pipeline.Snapshot {
	if !options.exitAfterSync {
		return nil
	}
	return pipeline.NewSnapshot(
		options.syncTimeout,
		options.OnlyK8sResources,
		pipeline.NewResourceLookup(kubeClient.KubeClient.Discovery().RESTClient()),
		interrupt,
	)
}

// snapshotRun is what Run hands over once discovery has started.
type snapshotRun struct {
	osCh       <-chan os.Signal
	watchDone  <-chan struct{}
	stopCh     channels.StopChannel
	discoverer discovery.Discoverer
	watchErr   *error // set before watchDone closes
}

// finishSnapshot waits for a one-shot run and returns the error Run returns.
//
// Discovery normally shuts down by itself, at the deadline at the latest. A
// write that cannot be interrupted, such as one to a hung network file system,
// would block that forever, so both waits here are bounded. The blocked
// goroutine is then left behind and its resource is reported.
func finishSnapshot(
	log logger.Handler,
	options Options,
	snapshot *pipeline.Snapshot,
	files *fileOutput,
	run snapshotRun,
) error {
	waitForShutdown(options.Context, run.osCh, run.watchDone, options.syncTimeout+snapshotTeardownGrace, log)
	run.stopCh.Stop()
	run.discoverer.Shutdown()

	select {
	case <-run.watchDone:
	case <-time.After(snapshotTeardownGrace):
		logWarnf(log, "meshsync: discovery did not shut down within %s, a write may be blocked", snapshotTeardownGrace)
		files.abandon()
		return snapshotError(log, snapshot.Result())
	}
	logInfo(log, "meshsync: shutting down")

	if *run.watchErr != nil {
		return *run.watchErr
	}
	errClose := files.close()
	if err := snapshotError(log, snapshot.Result()); err != nil {
		return err
	}
	if errClose != nil {
		return &IncompleteSyncError{cause: errClose}
	}
	return nil
}

// snapshotError logs the outcome of a one-shot run and turns it into the error
// Run returns.
func snapshotError(log logger.Handler, result pipeline.SnapshotResult) error {
	if len(result.Skipped) > 0 {
		logInfof(log, "meshsync: skipped, not available in this cluster: %q", result.Skipped)
	}
	switch {
	case result.Err != nil && !errors.Is(result.Err, context.Canceled):
		return result.Err
	case !result.Complete:
		cause := result.Cause
		if errors.Is(result.Err, context.Canceled) && !errors.Is(cause, context.Canceled) {
			cause = errors.Join(cause, result.Err)
		}
		return &IncompleteSyncError{
			Missing:     result.Missing,
			WriteFailed: result.WriteFailed,
			cause:       cause,
		}
	}
	logInfof(log, "meshsync: snapshot complete, %d resource types loaded", result.Loaded)
	return nil
}
