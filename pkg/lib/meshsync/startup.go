package meshsync

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/meshery/meshkit/logger"
	mesherykube "github.com/meshery/meshkit/utils/kubernetes"
	"github.com/meshery/meshsync/internal/config"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	startupRetryBaseDelay = 500 * time.Millisecond
	startupRetryMaxDelay  = 30 * time.Second

	// The Kubernetes clients have no timeout of their own.
	startupReadMinTimeout = 5 * time.Second
	startupReadMaxTimeout = 30 * time.Second
)

// startupContexts returns the parent context of the startup reads and the
// context that ends the retries. -syncTimeout limits both. -stopAfter limits
// only the retries, so a short one never cancels a read that works. A run
// without a time limit retries until its context is done.
func startupContexts(options Options) (readCtx, retryCtx context.Context, cancel context.CancelFunc) {
	switch {
	case options.exitAfterSync:
		readCtx, cancel = context.WithTimeout(options.Context, options.syncTimeout)
		return readCtx, readCtx, cancel
	case options.StopAfterDuration > -1:
		retryCtx, cancel = context.WithTimeout(options.Context, options.StopAfterDuration)
		return options.Context, retryCtx, cancel
	default:
		return options.Context, options.Context, func() {}
	}
}

// startupError turns a failed startup read into the error Run returns. As
// later in the run, a caller that canceled a continuous run gets no error, and
// a one-shot run whose retry context ended returns IncompleteSyncError.
func startupError(options Options, retryCtx context.Context, err error) error {
	if options.exitAfterSync {
		if retryCtx != nil {
			if ctxErr := retryCtx.Err(); ctxErr != nil {
				return &IncompleteSyncError{cause: errors.Join(ctxErr, err)}
			}
		}
		return err
	}
	if options.Context.Err() != nil {
		return nil
	}
	return err
}

// startupReadTimeout limits one try, so a server that never answers cannot block
// startup. It is the time left for retries, but long enough for one read.
func startupReadTimeout(retryCtx context.Context) time.Duration {
	deadline, ok := retryCtx.Deadline()
	if !ok {
		return startupReadMaxTimeout
	}
	return min(max(time.Until(deadline), startupReadMinTimeout), startupReadMaxTimeout)
}

// retryStartupRead calls read until it succeeds, at least once. When retryCtx is
// done first, it returns the last error.
func retryStartupRead(readCtx, retryCtx context.Context, log logger.Handler, what string, read func(context.Context) error) error {
	backoff := wait.Backoff{
		Duration: startupRetryBaseDelay,
		Factor:   2,
		Jitter:   0.5,
		Steps:    math.MaxInt32,
		Cap:      startupRetryMaxDelay,
	}
	for {
		ctx, cancel := context.WithTimeout(readCtx, startupReadTimeout(retryCtx))
		err := read(ctx)
		cancel()
		if err == nil || retryCtx.Err() != nil {
			return err
		}
		delay := backoff.Step()
		logWarnf(log, "meshsync: could not read %s, retrying in %s: %v", what, delay.Round(time.Millisecond), err)
		select {
		case <-retryCtx.Done():
			return err
		case <-time.After(delay):
		}
	}
}

// readMeshsyncCR reads the MeshSync CR, or returns nil when the cluster has
// none. Any other error is retried: using the default watch-list instead would
// send resources the CR leaves out.
func readMeshsyncCR(readCtx, retryCtx context.Context, log logger.Handler, kubeClient *mesherykube.Client) (*unstructured.Unstructured, error) {
	if kubeClient == nil || kubeClient.DynamicKubeClient == nil {
		return nil, nil
	}
	var cr *unstructured.Unstructured
	err := retryStartupRead(readCtx, retryCtx, log, "the MeshSync custom resource", func(ctx context.Context) error {
		got, err := config.GetMeshsyncCRD(ctx, kubeClient.DynamicKubeClient)
		switch {
		case err == nil:
			cr = got
			return nil
		case apierrors.IsNotFound(err), apierrors.IsForbidden(err) && !servesMeshsyncCRD(ctx, kubeClient):
			return nil
		default:
			return config.ErrInitConfig(err)
		}
	})
	return cr, err
}

// servesMeshsyncCRD reports whether the MeshSync CRD may be installed. Without
// permission, the API server answers Forbidden even when it is not. Only
// NotFound - or a group discovery list that omits the MeshSync resource - means
// it is not installed. After any other error (or an unreadable response) the CR
// may exist, so startup keeps retrying instead of using the default watch-list.
func servesMeshsyncCRD(ctx context.Context, kubeClient *mesherykube.Client) bool {
	if kubeClient.KubeClient == nil {
		return true
	}
	// ServerResourcesForGroupVersion takes no context.
	body, err := kubeClient.KubeClient.Discovery().RESTClient().Get().
		AbsPath("/apis", config.MeshsyncCRGroupVersion()).DoRaw(ctx)
	if err != nil {
		return !apierrors.IsNotFound(err)
	}
	var list metav1.APIResourceList
	if err := json.Unmarshal(body, &list); err != nil {
		return true
	}
	target := config.MeshsyncCRResource()
	for _, res := range list.APIResources {
		if res.Name == target {
			return true
		}
	}
	return false
}

// waitForClusterID retries the cluster ID lookup, because every resource
// carries the ID. When the API server refuses the lookup, MeshSync runs without
// an ID.
func waitForClusterID(readCtx, retryCtx context.Context, log logger.Handler, kubeClient *mesherykube.Client) (string, error) {
	if kubeClient == nil || kubeClient.KubeClient == nil {
		return "", nil
	}
	var clusterID string
	err := retryStartupRead(readCtx, retryCtx, log, "the cluster ID", func(ctx context.Context) error {
		id, err := kubeClient.ClusterID(ctx)
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
			logWarnf(log, "meshsync: running without a cluster ID: %v", err)
			return nil
		}
		clusterID = id
		return err
	})
	return clusterID, err
}

// watchListFromCR returns the watch-list of cr, or the default one when the
// cluster has no CR.
func watchListFromCR(cr *unstructured.Unstructured) (*config.MeshsyncConfig, error) {
	if cr == nil {
		return config.GetMeshsyncCRDConfigsLocal()
	}
	return config.ParseMeshsyncCR(cr)
}
