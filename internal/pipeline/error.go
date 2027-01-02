package pipeline

import (
	"fmt"

	"github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/errutil"
)

const (
	ErrListCode                       = "1001"
	ErrPublishCode                    = "1002"
	ErrDynamicClientCode              = "1003"
	ErrCacheSyncCode                  = "1014"
	ErrWriteOutputCode                = "1015"
	ErrNilInformerFactoryCode         = "1034"
	ErrInvalidRequestDataCode         = "1035"
	ErrEmptyPipelineCode              = "meshsync-1037"
	ErrIncompleteSnapshotCode         = "meshsync-1044"
	ErrReachAPIServerCode             = "meshsync-1045"
	ErrNilMetadataInformerFactoryCode = "replace_me_nil_metadata_informer_factory"
	ErrResolveResourceKindCode        = "replace_me_resolve_resource_kind"
	ErrSetMetadataTransformCode       = "replace_me_set_metadata_transform"
)

func ErrDynamicClient(name string, err error) error {
	return errors.New(ErrDynamicClientCode, errors.Alert, errutil.AppendError([]string{"Error creating dynamic client for: " + name}, err), []string{}, []string{}, []string{})
}

func ErrList(name string, err error) error {
	return errors.New(ErrListCode, errors.Alert, errutil.AppendError([]string{"Error while listing: " + name}, err), []string{}, []string{}, []string{})
}

func ErrPublish(name string, err error) error {
	return errors.New(ErrPublishCode, errors.Alert, errutil.AppendError([]string{"Error while publishing for: " + name}, err), []string{}, []string{}, []string{})
}

func ErrCacheSync(name string, err error) error {
	return errors.New(ErrCacheSyncCode, errors.Alert, errutil.AppendError([]string{"Error while syncing the informer store for: " + name}, err), []string{}, []string{}, []string{})
}

func ErrWriteOutput(name string, err error) error {
	return errors.New(ErrWriteOutputCode, errors.Alert, errutil.AppendError([]string{"Error while writing output for: " + name}, err), []string{}, []string{}, []string{})
}

func ErrNilInformerFactory() error {
	return errors.New(
		ErrNilInformerFactoryCode,
		errors.Alert,
		[]string{"Informer factory is nil"},
		[]string{"Dynamic shared informer factory is nil when executing pipeline step"},
		[]string{"Pipeline step was invoked with a nil informer factory"},
		[]string{"Ensure a non-nil DynamicSharedInformerFactory is provided before running the discovery pipeline"},
	)
}

func ErrInvalidRequestData(data any) error {
	return errors.New(
		ErrInvalidRequestDataCode,
		errors.Alert,
		[]string{"Invalid pipeline request data"},
		[]string{fmt.Sprintf("Expected map[string]cache.Store in pipeline request data, got %T", data)},
		[]string{"Previous pipeline stage produced an unexpected data type"},
		[]string{"Ensure upstream pipeline steps pass a map[string]cache.Store in Request.Data"},
	)
}

func ErrEmptyPipeline(reason string) error {
	return errors.New(
		ErrEmptyPipelineCode,
		errors.Alert,
		[]string{"Empty pipeline configuration"},
		[]string{reason},
		[]string{"Pipeline execution was invoked with zero stages or a stage containing zero steps"},
		[]string{"Populate at least one stage and step before calling Pipeline.Run"},
	)
}

// ErrIncompleteSnapshot reports a one-shot run that did not load or write
// everything. Both lists are empty when there was nothing to load. cause may be
// nil.
func ErrIncompleteSnapshot(missing, writeFailed []string, cause error) error {
	reason := "none"
	if cause != nil {
		reason = cause.Error()
	}
	return errors.New(
		ErrIncompleteSnapshotCode,
		errors.Alert,
		[]string{"Cluster snapshot is incomplete"},
		[]string{fmt.Sprintf("Resources that did not load: %q. Resources with failed writes: %q. Cause: %s", missing, writeFailed, reason)},
		[]string{"The cluster does not have a requested resource, MeshSync is not allowed to list it, the sync timeout is too short, the watch-list excludes ADDED events for a resource, no resource is available to load, or the output file is not writable"},
		[]string{"Check the resource names, the permissions of the kubeconfig user and the free disk space, or raise the sync timeout"},
	)
}

func ErrReachAPIServer(err error) error {
	return errors.New(
		ErrReachAPIServerCode,
		errors.Alert,
		[]string{"Unable to reach the Kubernetes API server"},
		[]string{err.Error()},
		[]string{"The API server is down, or the kubeconfig points to the wrong address"},
		[]string{"Check that kubectl can reach the cluster with the same kubeconfig"},
	)
}

func ErrNilMetadataInformerFactory() error {
	return errors.New(
		ErrNilMetadataInformerFactoryCode,
		errors.Alert,
		[]string{"Metadata informer factory is nil"},
		[]string{"Metadata shared informer factory is nil when registering a shallow discovery pipeline"},
		[]string{"A resource was configured with shallow discovery depth without an initialized metadata informer factory"},
		[]string{"Ensure a non-nil metadatainformer.SharedInformerFactory is provided via pipeline.WithMetadataInformer"},
	)
}

func ErrResolveResourceKind(name string) error {
	return errors.New(
		ErrResolveResourceKindCode,
		errors.Alert,
		[]string{"Unable to resolve Kubernetes Kind for shallow resource"},
		[]string{fmt.Sprintf("Could not map resource %q to a Kubernetes GroupVersionKind", name)},
		[]string{"The resource GVR is unknown to both the built-in Kubernetes scheme and the cluster discovery API"},
		[]string{"Verify the resource name in tier-config depth or watch it at full depth"},
	)
}

func ErrSetMetadataTransform(name string, err error) error {
	return errors.New(
		ErrSetMetadataTransformCode,
		errors.Alert,
		[]string{"Unable to set the cache transform for shallow resource"},
		[]string{fmt.Sprintf("Could not set the metadata cache transform for %q, so the resource was skipped: %v", name, err)},
		[]string{"The metadata informer for this resource had already started, and client-go accepts a cache transform only before an informer starts"},
		[]string{"Trigger a MeshSync resync so the resource gets a new metadata informer, or watch it at full depth"},
	)
}
