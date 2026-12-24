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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultPipelinesExcludeNonListableAndDuplicateEntries(t *testing.T) {
	removed := []string{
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

	for key, pipelines := range Pipelines {
		for _, entry := range removed {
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
	assert.False(t, cfg.Pipelines[GlobalResourceKey].Contains("node.v1."))
	assert.False(t, cfg.Pipelines[LocalResourceKey].Contains("container.v1.core"))
	assert.False(t, cfg.Pipelines[GlobalResourceKey].Contains("tokenreview.v1.authentication.k8s.io"))
}
