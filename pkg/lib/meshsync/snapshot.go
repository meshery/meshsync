package meshsync

import (
	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	"github.com/meshery/meshsync/internal/pipeline"
)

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
	return pipeline.ErrIncompleteSnapshot(e.Missing, e.WriteFailed).Error()
}

// Unwrap exposes the MeshKit error and, if any, the context error.
func (e *IncompleteSyncError) Unwrap() []error {
	errs := []error{pipeline.ErrIncompleteSnapshot(e.Missing, e.WriteFailed)}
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
func newSnapshot(options Options, kubeClient *mesherykube.Client) *pipeline.Snapshot {
	if !options.exitAfterSync {
		return nil
	}
	return pipeline.NewSnapshot(
		options.syncTimeout,
		options.OnlyK8sResources,
		pipeline.NewResourceLookup(kubeClient.KubeClient.Discovery().RESTClient()),
	)
}

// snapshotError logs the outcome of a one-shot run and turns it into the error
// Run returns.
func snapshotError(log logger.Handler, result pipeline.SnapshotResult) error {
	if len(result.Skipped) > 0 {
		logInfof(log, "meshsync: skipped, not available in this cluster: %q", result.Skipped)
	}
	switch {
	case result.Err != nil:
		return result.Err
	case !result.Complete:
		return &IncompleteSyncError{
			Missing:     result.Missing,
			WriteFailed: result.WriteFailed,
			cause:       result.Cause,
		}
	}
	logInfof(log, "meshsync: snapshot complete, %d resource types loaded", result.Loaded)
	return nil
}
