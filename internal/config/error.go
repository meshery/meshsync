package config

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrInitConfigCode        = "1000"
	ErrReconcileIntervalCode = "1017"
)

func ErrInitConfig(err error) error {
	return errors.New(ErrInitConfigCode, errors.Alert, []string{"Error while initializing MeshSync configuration. ", err.Error()}, []string{"Missing or outdated CRD. "}, []string{"Missing or outdated CRD."}, []string{"Confirm that meshsyncs custom resource is present in the cluster."})
}

func ErrReconcileInterval(value string) error {
	return errors.New(
		ErrReconcileIntervalCode,
		errors.Alert,
		[]string{"Invalid MeshSync reconciliation interval: " + value},
		[]string{"Expected zero or a duration of at least 5m."},
		[]string{"The configured interval is malformed, negative, or below the supported minimum."},
		[]string{"Set the interval to 0 to disable reconciliation, or use a duration of at least 5m."},
	)
}
