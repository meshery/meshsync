package meshsync

import (
	"context"
	"math"
	"time"

	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	startupRetryBaseDelay = 500 * time.Millisecond
	startupRetryMaxDelay  = 30 * time.Second
)

// startupContext limits the startup reads to the time the run was given. A run
// without a time limit retries until ctx is done.
func startupContext(options Options) (context.Context, context.CancelFunc) {
	switch {
	case options.exitAfterSync:
		return context.WithTimeout(options.Context, options.syncTimeout)
	case options.StopAfterDuration > -1:
		return context.WithTimeout(options.Context, options.StopAfterDuration)
	default:
		return context.WithCancel(options.Context)
	}
}

// startupError turns a failed startup read into the error Run returns. As
// later in the run, a caller that canceled a continuous run gets no error.
func startupError(options Options, err error) error {
	ctxErr := options.Context.Err()
	switch {
	case ctxErr == nil:
		return err
	case options.exitAfterSync:
		return &IncompleteSyncError{cause: ctxErr}
	default:
		return nil
	}
}

// retryStartupRead calls read until it succeeds. When ctx is done first, it
// returns the last error.
func retryStartupRead(ctx context.Context, log logger.Handler, what string, read func() error) error {
	backoff := wait.Backoff{
		Duration: startupRetryBaseDelay,
		Factor:   2,
		Jitter:   0.5,
		Steps:    math.MaxInt32,
		Cap:      startupRetryMaxDelay,
	}
	for {
		err := read()
		if err == nil {
			return nil
		}
		delay := backoff.Step()
		logWarnf(log, "meshsync: could not read %s, retrying in %s: %v", what, delay.Round(time.Millisecond), err)
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
	}
}

// readMeshsyncCR reads the MeshSync CR, or returns nil when the cluster has
// none. Any other error is retried: using the default watch-list instead would
// send resources the CR leaves out.
func readMeshsyncCR(ctx context.Context, log logger.Handler, kubeClient *mesherykube.Client) (*unstructured.Unstructured, error) {
	if kubeClient == nil || kubeClient.DynamicKubeClient == nil {
		return nil, nil
	}
	var cr *unstructured.Unstructured
	err := retryStartupRead(ctx, log, "the MeshSync custom resource", func() error {
		got, err := config.GetMeshsyncCRD(ctx, kubeClient.DynamicKubeClient)
		switch {
		case err == nil:
			cr = got
			return nil
		case apierrors.IsNotFound(err), apierrors.IsForbidden(err) && !servesMeshsyncCRD(kubeClient):
			return nil
		default:
			return config.ErrInitConfig(err)
		}
	})
	return cr, err
}

// servesMeshsyncCRD reports whether the MeshSync CRD may be installed. Without
// permission, the API server answers Forbidden even when it is not.
func servesMeshsyncCRD(kubeClient *mesherykube.Client) bool {
	if kubeClient.KubeClient == nil {
		return true
	}
	_, err := kubeClient.KubeClient.Discovery().ServerResourcesForGroupVersion(config.MeshsyncCRGroupVersion())
	return !apierrors.IsNotFound(err)
}

// waitForClusterID retries the cluster ID lookup, because every resource
// carries the ID. The client caches it for meshsync.New. When the API server
// refuses the lookup, MeshSync runs without an ID.
func waitForClusterID(ctx context.Context, log logger.Handler, kubeClient *mesherykube.Client) error {
	if kubeClient == nil || kubeClient.KubeClient == nil {
		return nil
	}
	return retryStartupRead(ctx, log, "the cluster ID", func() error {
		_, err := kubeClient.ClusterID(ctx)
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}

// watchListFromCR returns the watch-list of cr, or the default one when the
// cluster has no CR.
func watchListFromCR(cr *unstructured.Unstructured) (*config.MeshsyncConfig, error) {
	if cr == nil {
		return config.GetMeshsyncCRDConfigsLocal()
	}
	return config.ParseMeshsyncCR(cr)
}
