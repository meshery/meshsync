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

package infra

const (
	// Seed infrastructure identifiers for the FD1 Tier-3 MVP registry.
	InfraIstio              = "istio"
	InfraLinkerd            = "linkerd"
	InfraPrometheusOperator = "prometheus-operator"
	InfraGrafanaOperator    = "grafana-operator"
)

// InfraSignature defines how MeshSync identifies an installed infrastructure
// component from already-synced informer stores (FD1 §3.4).
type InfraSignature struct {
	Name              string            `json:"name" yaml:"name"`
	IndicatorCRDs     []string          `json:"indicatorCRDs,omitempty" yaml:"indicatorCRDs,omitempty"`
	IndicatorLabels   map[string]string `json:"indicatorLabels,omitempty" yaml:"indicatorLabels,omitempty"`
	Tier3ResourceKey  string            `json:"tier3ResourceKey,omitempty" yaml:"tier3ResourceKey,omitempty"`
	DelegateToAdapter bool              `json:"delegateToAdapter,omitempty" yaml:"delegateToAdapter,omitempty"`
}

// DefaultSignatures returns a copy of the MVP seed registry covering the four
// initial infrastructure signatures: istio, linkerd, prometheus-operator, and
// grafana-operator. Returning a fresh copy prevents callers from mutating the
// built-in seed definitions.
func DefaultSignatures() []InfraSignature {
	seeds := []InfraSignature{
		{
			Name: InfraIstio,
			IndicatorCRDs: []string{
				"virtualservices.v1beta1.networking.istio.io",
				"gateways.v1beta1.networking.istio.io",
				"destinationrules.v1beta1.networking.istio.io",
			},
			Tier3ResourceKey: InfraIstio,
		},
		{
			Name: InfraLinkerd,
			IndicatorCRDs: []string{
				"serviceprofiles.v1alpha2.linkerd.io",
				"serverauthorizations.v1beta1.policy.linkerd.io",
			},
			Tier3ResourceKey: InfraLinkerd,
		},
		{
			Name: InfraPrometheusOperator,
			IndicatorCRDs: []string{
				"prometheuses.v1.monitoring.coreos.com",
				"servicemonitors.v1.monitoring.coreos.com",
				"podmonitors.v1.monitoring.coreos.com",
			},
			Tier3ResourceKey: InfraPrometheusOperator,
		},
		{
			Name: InfraGrafanaOperator,
			IndicatorCRDs: []string{
				"grafanas.v1beta1.grafana.integreatly.org",
				"grafanadashboards.v1beta1.grafana.integreatly.org",
			},
			Tier3ResourceKey: InfraGrafanaOperator,
		},
	}
	return seeds
}
