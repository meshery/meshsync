package config

import (
	"github.com/meshery/meshkit/errors"
)

const (
	ErrInitConfigCode = "1000"
)

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func ErrInitConfig(err error) error {
	return errors.New(ErrInitConfigCode, errors.Alert, []string{"Error while initializing MeshSync configuration. ", errorString(err)}, []string{"Missing or outdated CRD. "}, []string{"Missing or outdated CRD."}, []string{"Confirm that meshsyncs custom resource is present in the cluster."})
}
