// Copyright Meshery Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package meshsync

import (
	"github.com/meshery/meshkit/errors"
	"github.com/meshery/meshsync/internal/errutil"
)

var (
	ErrGetObjectCode         = "1004"
	ErrNewPipelineCode       = "1005"
	ErrNewInformerCode       = "1006"
	ErrKubeConfigCode        = "1007"
	ErrInitRequestCode       = "1008"
	ErrSubscribeRequestCode  = "1009"
	ErrLogStreamCode         = "1010"
	ErrCopyBufferCode        = "1011"
	ErrInvalidRequestCode    = "1012"
	ErrExecTerminalCode      = "1013"
	ErrNilClientCode         = "1016"
	ErrReloadWatchListCode   = "1021"
	ErrWatchMeshsyncCRCode   = "1022"
	ErrSetObjectCode         = "1023"
	ErrNilBrokerCode         = "1024"
	ErrNilConfigCode         = "1030"
	ErrNilPipelineResultCode = "1031"
	ErrWatchCRDsCode         = "1040"
	ErrNilEmitFuncCode       = "1041"

	ErrInvalidRequest = errors.New(ErrInvalidRequestCode, errors.Alert, []string{"Request is invalid"}, []string{}, []string{"Stale request on the broker"}, []string{"Make sure the request format is correctly configured"})
)

const ErrUnexpectedSPDYUpgraderTypeCode = "meshsync-1046"

const ErrListCRDsCode = "replace_me_list_crds"

func ErrGetObject(err error) error {
	return errors.New(ErrGetObjectCode, errors.Alert, []string{"Error getting config object"}, errutil.AppendError([]string{}, err), []string{"Config does not exist"}, []string{"Check that the application config is configured correctly, or restart the server"})
}

func ErrSetObject(err error) error {
	return errors.New(ErrSetObjectCode, errors.Alert, []string{"Error setting config object; the current discovery config stays in effect"}, errutil.AppendError([]string{}, err), []string{"The configuration provider rejected the write"}, []string{"Check the MeshSync logs for the configuration provider's error and restart MeshSync if it persists"})
}

func ErrNewPipeline(err error) error {
	return errors.New(ErrNewPipelineCode, errors.Alert, []string{"Error creating pipeline"}, errutil.AppendError([]string{}, err), []string{"Pipeline step failed"}, []string{"Investigate on the respective pipeline step that has failed to figure the cause"})
}

func ErrNewInformer(err error) error {
	return errors.New(ErrNewInformerCode, errors.Alert, []string{"Error initializing informer"}, errutil.AppendError([]string{}, err), []string{"Resource is invalid or does not exist"}, []string{"Make sure to input the existing valid resource"})
}

func ErrKubeConfig(err error) error {
	return errors.New(ErrKubeConfigCode, errors.Alert, []string{"Error creating kubernetes client"}, errutil.AppendError([]string{}, err), []string{"Kubernetes config is invalid or APi server is not reachable"}, []string{"Make sure to upload a valid kubernetes config", "Make sure kubernetes API server is reachable"})
}

func ErrInitRequest(err error) error {
	return errors.New(ErrInitRequestCode, errors.Alert, []string{"Error while initializing requests channel"}, errutil.AppendError([]string{}, err), []string{"Application resource deficit"}, []string{"Make sure meshsync has enough resources to create channels"})
}

func ErrSubscribeRequest(err error) error {
	return errors.New(ErrSubscribeRequestCode, errors.Alert, []string{"Error while subscribing to requests"}, errutil.AppendError([]string{}, err), []string{"Broker resource deficit"}, []string{"Make sure Broker has enough resources to create channels"})
}

func ErrLogStream(err error) error {
	return errors.New(ErrLogStreamCode, errors.Alert, []string{"Error while open log stream connection"}, errutil.AppendError([]string{}, err), []string{"requested Resource could be invalid"}, []string{"Make sure the requested resource is valid and existing"})
}

func ErrExecTerminal(err error) error {
	return errors.New(ErrExecTerminalCode, errors.Alert, []string{"Error while opening a terminal session"}, errutil.AppendError([]string{}, err), []string{"requested Resource could be invalid"}, []string{"Make sure the requested resource is valid and existing"})
}

func ErrUnexpectedSPDYUpgraderType(upgraderType string) error {
	return errors.New(
		ErrUnexpectedSPDYUpgraderTypeCode,
		errors.Alert,
		[]string{"Error while opening a terminal session"},
		[]string{"unexpected SPDY upgrader type " + upgraderType + "; cannot bind socket shutdown to the exec stream"},
		[]string{"The Kubernetes client returned an unsupported SPDY upgrader implementation"},
		[]string{"Check client-go transport compatibility with MeshSync"},
	)
}

func ErrCopyBuffer(err error) error {
	return errors.New(ErrCopyBufferCode, errors.Alert, []string{"Error while copying log buffer"}, errutil.AppendError([]string{}, err), []string{}, []string{})
}

func ErrReloadWatchList(err error) error {
	return errors.New(ErrReloadWatchListCode, errors.Alert, []string{"Error reloading the MeshSync watch-list; the current watch-list stays in effect"}, errutil.AppendError([]string{}, err), []string{"spec.watch-list in the MeshSync custom resource is invalid, for example malformed JSON or both whitelist and blacklist set"}, []string{"Fix spec.watch-list in the meshery-meshsync custom resource; MeshSync applies it as soon as it is valid"})
}

func ErrWatchMeshsyncCR(err error) error {
	return errors.New(ErrWatchMeshsyncCRCode, errors.Alert, []string{"Error watching the MeshSync custom resource"}, errutil.AppendError([]string{}, err), []string{"The watch expired or the Kubernetes API server returned an error"}, []string{"No action is usually needed: MeshSync re-establishes the watch and rereads the custom resource"})
}

func ErrWatchCRDs(err error) error {
	var details []string
	if err != nil {
		details = []string{err.Error()}
	}
	return errors.New(ErrWatchCRDsCode, errors.Alert, []string{"Error watching CustomResourceDefinitions"}, details, []string{"The watch expired or the Kubernetes API server returned an error"}, []string{"No action is usually needed: MeshSync re-establishes the CRD watch with backoff"})
}

func ErrListCRDs(err error) error {
	return errors.New(ErrListCRDsCode, errors.Alert, []string{"Error listing CustomResourceDefinitions; tiered discovery could not look for installed infrastructure"}, errutil.AppendError([]string{}, err), []string{"MeshSync is not allowed to list CustomResourceDefinitions, or the Kubernetes API server did not answer"}, []string{"Allow MeshSync's service account to list customresourcedefinitions in apiextensions.k8s.io; MeshSync tries again by itself, except in a one-shot run"})
}

func ErrNilClient() error {
	return errors.New(ErrNilClientCode, errors.Alert, []string{"Kubernetes client is nil"}, []string{"Handler has no active kubernetes client initialized"}, []string{"Handler was invoked with an uninitialized or nil Kubernetes client"}, []string{"Supply a valid Kubernetes client to meshsync.New"})
}

func ErrNilBroker() error {
	return errors.New(ErrNilBrokerCode, errors.Alert, []string{"Broker handler is nil"}, []string{"Handler has no active broker handler initialized"}, []string{"Handler was invoked with an uninitialized or nil Broker handler"}, []string{"Supply a valid broker.Handler to meshsync.New"})
}

func ErrNilConfig() error {
	return errors.New(ErrNilConfigCode, errors.Alert, []string{"Config handler is nil"}, []string{"Handler has no active config handler initialized"}, []string{"Handler was invoked with an uninitialized or nil Config handler"}, []string{"Supply a valid config.Handler to meshsync.New"})
}

func ErrNilPipelineResult() error {
	return errors.New(ErrNilPipelineResultCode, errors.Alert, []string{"Pipeline returned nil result"}, []string{"Discovery pipeline Run() returned a nil result"}, []string{"Discovery pipeline exited without producing a result"}, []string{"Check the discovery pipeline configuration and informer state"})
}

func ErrNilEmitFunc() error {
	return errors.New(ErrNilEmitFuncCode, errors.Alert, []string{"Emit function is nil"}, []string{"emitFuncWriter was invoked with a nil receiver or nil emit function"}, []string{"Discovery emit adapter was not initialized with a non-nil EmitFunc"}, []string{"Supply a non-nil discovery.EmitFunc before writing"})
}
