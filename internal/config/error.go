package config

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrInitConfigCode            = "1000"
	ErrNilMeshsyncCRCode         = "1025"
	ErrInvalidMeshsyncSpecCode   = "1026"
	ErrEmptyWatchListCode        = "1027"
	ErrConflictingWatchListCode  = "1028"
	ErrInvalidTierConfigCode     = "1029"
	ErrNilDynamicClientCode      = "1039"
	ErrInvalidExitAfterSyncCode  = "meshsync-1042"
	ErrInvalidDiscoveryDepthCode = "1046"
)

func ErrInitConfig(err error) error {
	return errors.New(
		ErrInitConfigCode,
		errors.Alert,
		[]string{"Error while initializing MeshSync configuration"},
		[]string{err.Error()},
		[]string{"MeshSync custom resource is missing, uses an outdated schema, or has an invalid watch-list"},
		[]string{"Confirm that the meshsyncs.meshery.io CRD and meshery-meshsync custom resource are up to date and have a valid spec.watch-list"},
	)
}

func ErrNilMeshsyncCR() error {
	return errors.New(
		ErrNilMeshsyncCRCode,
		errors.Alert,
		[]string{"MeshSync custom resource is nil"},
		[]string{"Received a nil MeshSync custom resource when parsing watch-list configuration"},
		[]string{"The MeshSync custom resource could not be retrieved or decoded"},
		[]string{"Confirm that the meshsyncs.meshery.io CRD and meshery-meshsync custom resource are present in the cluster"},
	)
}

func ErrInvalidMeshsyncSpec() error {
	return errors.New(
		ErrInvalidMeshsyncSpecCode,
		errors.Alert,
		[]string{"Invalid MeshSync custom resource spec"},
		[]string{"Unable to convert MeshSync custom resource spec to map"},
		[]string{"The MeshSync custom resource spec has an unexpected type or schema"},
		[]string{"Confirm that the meshsyncs.meshery.io CRD and meshery-meshsync custom resource match the expected schema"},
	)
}

func ErrEmptyWatchList() error {
	return errors.New(
		ErrEmptyWatchListCode,
		errors.Alert,
		[]string{"Empty MeshSync watch-list configuration"},
		[]string{"Both whitelisted and blacklisted resources are empty in the MeshSync watch-list"},
		[]string{"Neither whitelist nor blacklist contains any entries in the watch-list configuration"},
		[]string{"Specify either a non-empty whitelist or a non-empty blacklist in spec.watch-list"},
	)
}

func ErrConflictingWatchList() error {
	return errors.New(
		ErrConflictingWatchListCode,
		errors.Alert,
		[]string{"Conflicting MeshSync watch-list configuration"},
		[]string{"Both whitelisted and blacklisted resources are set simultaneously, which is not supported"},
		[]string{"Both whitelist and blacklist are populated in spec.watch-list"},
		[]string{"Specify either whitelist or blacklist in spec.watch-list, not both"},
	)
}

func ErrInvalidTierConfig(err error) error {
	return errors.New(
		ErrInvalidTierConfigCode,
		errors.Alert,
		[]string{"Invalid MeshSync tier-config; ignoring it and falling back to legacy whitelist/blacklist mode"},
		[]string{err.Error()},
		[]string{"The tier-config key in spec.watch-list contains malformed JSON or unsupported values"},
		[]string{"Fix tier-config in the meshery-meshsync custom resource or remove it to use legacy whitelist/blacklist mode"},
	)
}

func ErrNilDynamicClient() error {
	return errors.New(
		ErrNilDynamicClientCode,
		errors.Alert,
		[]string{"Dynamic Kubernetes client is nil"},
		[]string{"MeshSync config was invoked with a nil dynamic.Interface client"},
		[]string{"The dynamic Kubernetes client was not initialized before reading or watching the MeshSync custom resource"},
		[]string{"Initialize a non-nil dynamic.Interface client before calling GetMeshsyncCRD or WatchMeshsyncCR"},
	)
}

func ErrInvalidExitAfterSync(reason string) error {
	return errors.New(
		ErrInvalidExitAfterSyncCode,
		errors.Alert,
		[]string{"Invalid one-shot snapshot options"},
		[]string{reason},
		[]string{"Exit-after-sync was combined with an option it does not support"},
		[]string{"Use exit-after-sync in file output mode, with a positive sync timeout and without a stop-after duration"},
	)
}

func ErrInvalidDiscoveryDepth(reason string) error {
	return errors.New(
		ErrInvalidDiscoveryDepthCode,
		errors.Alert,
		[]string{"Invalid discovery depth in MeshSync watch-list configuration"},
		[]string{reason},
		[]string{"An unsupported or missing depth value, a null or repeated depth object, a malformed or duplicate resource key, or a disallowed shallow kind (pods.v1., services.v1., customresourcedefinitions.v1.apiextensions.k8s.io, or a custom resource) was provided in tier-config depth, or a tier-config that sets depth has another error"},
		[]string{"Use full or shallow for MeshSync's built-in resource kinds only; pods.v1., services.v1., customresourcedefinitions.v1.apiextensions.k8s.io and custom resources must stay full. A tier-config that sets depth must set it once and be valid as a whole"},
	)
}
