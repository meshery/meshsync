package config

import (
	"fmt"

	configprovider "github.com/meshery/meshkit/config/provider"
	"github.com/meshery/meshkit/errors"
)

const (
	ErrInitConfigCode                = "1000"
	ErrUnsupportedConfigProviderCode = "1021"
)

func ErrInitConfig(err error) error {
	return errors.New(ErrInitConfigCode, errors.Alert, []string{"Error while initializing MeshSync configuration. ", err.Error()}, []string{"Missing or outdated CRD. "}, []string{"Missing or outdated CRD."}, []string{"Confirm that meshsyncs custom resource is present in the cluster."})
}

func ErrUnsupportedConfigProvider(provider string) error {
	return errors.New(
		ErrUnsupportedConfigProviderCode,
		errors.Alert,
		[]string{"Unsupported MeshSync configuration provider"},
		[]string{"Unknown configuration provider: ", provider},
		[]string{fmt.Sprintf("Provided config provider is not one of the supported providers (%s, %s)", configprovider.ViperKey, configprovider.InMemKey)},
		[]string{fmt.Sprintf("Use a supported MeshKit config provider key (%s or %s)", configprovider.ViperKey, configprovider.InMemKey)},
	)
}
