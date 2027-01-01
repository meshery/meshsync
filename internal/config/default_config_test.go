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

package config

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var removedDefaultEntries = []string{
	// Group 2: non-listable, create-only endpoints
	"binding.v1.",
	"localsubjectaccessreview.v1.authorization.k8s.io",
	"selfsubjectaccessreview.v1.authorization.k8s.io",
	"selfsubjectreview.v1.authentication.k8s.io",
	"selfsubjectrulesreview.v1.authorization.k8s.io",
	"subjectaccessreview.v1.authorization.k8s.io",
	"tokenrequest.v1.authentication.k8s.io",
	"tokenreview.v1.authentication.k8s.io",
	// Group 3: non-Kubernetes entries (service.apis tracked separately in #732)
	"container.v1.core",
	"volume.v1.",
	// Group 4: duplicate entry superseded by nodes.v1.
	"node.v1.",
}

func TestDefaultPipelinesExcludeNonListableAndDuplicateEntries(t *testing.T) {
	for key, pipelines := range Pipelines {
		for _, entry := range removedDefaultEntries {
			assert.False(t, pipelines.Contains(entry), "default pipelines[%q] must not contain %q", key, entry)
		}
	}

	assert.True(t, Pipelines[GlobalResourceKey].Contains("nodes.v1."), "default global pipelines must retain nodes.v1.")
}

func TestPopulateConfigsFromMap_BlacklistRetainsNodesAndExcludesRemovedDefaults(t *testing.T) {
	cfg, err := PopulateConfigsFromMap(map[string]string{
		"blacklist": `["secrets.v1."]`,
	})
	require.NoError(t, err)
	assert.True(t, cfg.Pipelines[GlobalResourceKey].Contains("nodes.v1."))
	for key, pipelines := range cfg.Pipelines {
		for _, entry := range removedDefaultEntries {
			assert.False(t, pipelines.Contains(entry), "returned pipelines[%q] must not contain %q", key, entry)
		}
	}
}

var pluralizedDefaultEntries = []struct {
	singular string
	plural   string
}{
	{"ingressclass.v1.networking.k8s.io", "ingressclasses.v1.networking.k8s.io"},
	{"job.v1.batch", "jobs.v1.batch"},
	{"csidriver.v1.storage.k8s.io", "csidrivers.v1.storage.k8s.io"},
	{"csinode.v1.storage.k8s.io", "csinodes.v1.storage.k8s.io"},
	{"csistoragecapacity.v1.storage.k8s.io", "csistoragecapacities.v1.storage.k8s.io"},
	{"volumeattributesclass.v1alpha1.storage.k8s.io", "volumeattributesclasses.v1alpha1.storage.k8s.io"},
	{"clustertrustbundle.v1alpha1.certificates.k8s.io", "clustertrustbundles.v1alpha1.certificates.k8s.io"},
	{"controllerrevision.v1.apps", "controllerrevisions.v1.apps"},
	{"event.v1.events.k8s.io", "events.v1.events.k8s.io"},
	{"limitrange.v1.", "limitranges.v1."},
	{"horizontalpodautoscaler.v2.autoscaling", "horizontalpodautoscalers.v2.autoscaling"},
	{"mutatingwebhookconfiguration.v1.admissionregistration.k8s.io", "mutatingwebhookconfigurations.v1.admissionregistration.k8s.io"},
	{"podschedulingcontext.v1alpha2.resource.k8s.io", "podschedulingcontexts.v1alpha2.resource.k8s.io"},
	{"podtemplate.v1.", "podtemplates.v1."},
	{"poddisruptionbudget.v1.policy", "poddisruptionbudgets.v1.policy"},
	{"priorityclass.v1.scheduling.k8s.io", "priorityclasses.v1.scheduling.k8s.io"},
	{"resourceclaim.v1alpha2.resource.k8s.io", "resourceclaims.v1alpha2.resource.k8s.io"},
	{"resourceclaimtemplate.v1alpha2.resource.k8s.io", "resourceclaimtemplates.v1alpha2.resource.k8s.io"},
	{"resourceclass.v1alpha2.resource.k8s.io", "resourceclasses.v1alpha2.resource.k8s.io"},
	{"validatingwebhookconfiguration.v1.admissionregistration.k8s.io", "validatingwebhookconfigurations.v1.admissionregistration.k8s.io"},
	{"validatingadmissionpolicy.v1beta1.admissionregistration.k8s.io", "validatingadmissionpolicies.v1beta1.admissionregistration.k8s.io"},
	{"validatingadmissionpolicybinding.v1beta1.admissionregistration.k8s.io", "validatingadmissionpolicybindings.v1beta1.admissionregistration.k8s.io"},
	{"certificatesigningrequest.v1.certificates.k8s.io", "certificatesigningrequests.v1.certificates.k8s.io"},
	{"clusterrolebinding.v1.rbac.authorization.k8s.io", "clusterrolebindings.v1.rbac.authorization.k8s.io"},
	{"componentstatus.v1.", "componentstatuses.v1."},
	{"flowschema.v1.flowcontrol.apiserver.k8s.io", "flowschemas.v1.flowcontrol.apiserver.k8s.io"},
	{"ipaddress.v1alpha1.networking.k8s.io", "ipaddresses.v1alpha1.networking.k8s.io"},
	{"lease.v1.coordination.k8s.io", "leases.v1.coordination.k8s.io"},
	{"networkpolicy.v1.networking.k8s.io", "networkpolicies.v1.networking.k8s.io"},
	{"prioritylevelconfiguration.v1.flowcontrol.apiserver.k8s.io", "prioritylevelconfigurations.v1.flowcontrol.apiserver.k8s.io"},
	{"resourcequota.v1.", "resourcequotas.v1."},
	{"role.v1.rbac.authorization.k8s.io", "roles.v1.rbac.authorization.k8s.io"},
	{"rolebinding.v1.rbac.authorization.k8s.io", "rolebindings.v1.rbac.authorization.k8s.io"},
	{"runtimeclass.v1.node.k8s.io", "runtimeclasses.v1.node.k8s.io"},
	{"serviceaccount.v1.", "serviceaccounts.v1."},
	{"servicecidr.v1alpha1.networking.k8s.io", "servicecidrs.v1alpha1.networking.k8s.io"},
	{"storageversion.v1alpha1.internal.apiserver.k8s.io", "storageversions.v1alpha1.internal.apiserver.k8s.io"},
}

func TestDefaultPipelinesUsePluralResourceNames(t *testing.T) {
	local := Pipelines[LocalResourceKey]
	for _, tc := range pluralizedDefaultEntries {
		for key, pipelines := range Pipelines {
			assert.False(t, pipelines.Contains(tc.singular), "default pipelines[%q] must not contain singular entry %q", key, tc.singular)
		}
		assert.True(t, local.Contains(tc.plural), "default local pipelines must contain plural entry %q", tc.plural)

		gvr, _ := schema.ParseResourceArg(tc.plural)
		require.NotNil(t, gvr, "ParseResourceArg(%q) returned nil GVR", tc.plural)
		expectedResource := strings.SplitN(tc.plural, ".", 2)[0]
		assert.Equal(t, expectedResource, gvr.Resource)
	}
}

func TestPopulateConfigsFromMap_WhitelistMatchesPluralDefaults(t *testing.T) {
	cfg, err := PopulateConfigsFromMap(map[string]string{
		"whitelist": `[{"Resource":"jobs.v1.batch","Events":["ADDED"]},{"Resource":"events.v1.events.k8s.io","Events":["ADDED"]},{"Resource":"leases.v1.coordination.k8s.io","Events":["ADDED"]},{"Resource":"networkpolicies.v1.networking.k8s.io","Events":["ADDED"]}]`,
	})
	require.NoError(t, err)

	local := cfg.Pipelines[LocalResourceKey]
	for _, expected := range []string{
		"jobs.v1.batch",
		"events.v1.events.k8s.io",
		"leases.v1.coordination.k8s.io",
		"networkpolicies.v1.networking.k8s.io",
	} {
		assert.True(t, local.Contains(expected), "whitelist local pipelines must include %q", expected)
	}
}
