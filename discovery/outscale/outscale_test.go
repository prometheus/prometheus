// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package outscale

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestSDConfigUnmarshalYAMLFilters(t *testing.T) {
	t.Parallel()

	const credentials = `
region: eu-west-2
access_key: A1B2C3D4E5F6G7H8I9J0
secret_key: secret
`

	t.Run("valid", func(t *testing.T) {
		var cfg SDConfig
		require.NoError(t, yaml.UnmarshalStrict([]byte(credentials+`
filters:
  - name: Tags
    values: [env=prod, team=sre]
  - name: VmStateNames
    values: [running]
`), &cfg))
		require.Equal(t, []Filter{
			{Name: "Tags", Values: []string{"env=prod", "team=sre"}},
			{Name: "VmStateNames", Values: []string{"running"}},
		}, cfg.Filters)
	})

	t.Run("omitted", func(t *testing.T) {
		var cfg SDConfig
		require.NoError(t, yaml.UnmarshalStrict([]byte(credentials), &cfg))
		require.Empty(t, cfg.Filters)

		out, err := yaml.Marshal(cfg)
		require.NoError(t, err)
		require.NotContains(t, string(out), "filters")
	})

	for _, tc := range []struct {
		name   string
		yaml   string
		errMsg string
	}{
		{
			name: "unknown_filter",
			yaml: `
filters:
  - name: VmStates
    values: [running]
`,
			errMsg: `outscale SD configuration has unknown filter "VmStates"`,
		},
		{
			name: "malformed_tag",
			yaml: `
filters:
  - name: Tags
    values: [env]
`,
			errMsg: `outscale SD configuration filter "Tags" requires values formatted as "key=value", got "env"`,
		},
		{
			name: "no_values",
			yaml: `
filters:
  - name: Tags
`,
			errMsg: `outscale SD configuration filter "Tags" requires at least one value`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg SDConfig
			require.EqualError(t, yaml.UnmarshalStrict([]byte(credentials+tc.yaml), &cfg), tc.errMsg)
		})
	}
}
