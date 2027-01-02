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

package config

import (
	"bytes"
	"testing"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestOTLPResourceConstantLabels(t *testing.T) {
	for _, tc := range []struct {
		name     string
		input    string
		want     *OTLPResourceConstantLabels
		wantErrs []string
	}{
		{
			name:  "omitted defaults to nil",
			input: "otlp:\n",
			want:  nil,
		},
		{
			name:  "explicit empty object",
			input: "otlp:\n  resource_constant_labels: {}\n",
			want:  &OTLPResourceConstantLabels{},
		},
		{
			name: "explicit empty lists normalize to nil",
			input: `otlp:
  resource_constant_labels:
    included: []
    excluded: []
`,
			want: &OTLPResourceConstantLabels{},
		},
		{
			name: "included with wildcards preserves whitespace",
			input: `otlp:
  resource_constant_labels:
    included:
      - k8s.cluster.name
      - " k8s.namespace.* "
      - service.?
`,
			want: &OTLPResourceConstantLabels{
				Included: []string{"k8s.cluster.name", " k8s.namespace.* ", "service.?"},
			},
		},
		{
			name: "excluded only preserves whitespace",
			input: `otlp:
  resource_constant_labels:
    excluded:
      - k8s.pod.uid
      - " *.secret.* "
`,
			want: &OTLPResourceConstantLabels{
				Excluded: []string{"k8s.pod.uid", " *.secret.* "},
			},
		},
		{
			name: "included and excluded with overlap allowed",
			input: `otlp:
  resource_constant_labels:
    included:
      - "k8s.*"
      - k8s.pod.uid
    excluded:
      - k8s.pod.uid
      - "k8s.pod.*"
`,
			want: &OTLPResourceConstantLabels{
				Included: []string{"k8s.*", "k8s.pod.uid"},
				Excluded: []string{"k8s.pod.uid", "k8s.pod.*"},
			},
		},
		{
			name: "empty existing promotion fields alongside resource_constant_labels",
			input: `otlp:
  promote_all_resource_attributes: false
  promote_resource_attributes: []
  ignore_resource_attributes: []
  resource_constant_labels:
    included: ["k8s.*"]
`,
			want: &OTLPResourceConstantLabels{
				Included: []string{"k8s.*"},
			},
		},
		{
			name: "invalid empty and duplicate included patterns",
			input: `otlp:
  resource_constant_labels:
    included: ["k8s.*", "k8s.*", ""]
`,
			wantErrs: []string{
				`invalid 'resource_constant_labels.included'`,
				`duplicated included OTel resource attribute pattern "k8s.*"`,
				`empty included OTel resource attribute pattern`,
			},
		},
		{
			name: "invalid empty and duplicate excluded patterns",
			input: `otlp:
  resource_constant_labels:
    excluded: ["k8s.pod.uid", "k8s.pod.uid", ""]
`,
			wantErrs: []string{
				`invalid 'resource_constant_labels.excluded'`,
				`duplicated excluded OTel resource attribute pattern "k8s.pod.uid"`,
				`empty excluded OTel resource attribute pattern`,
			},
		},
		{
			name: "errors in both included and excluded are reported together",
			input: `otlp:
  resource_constant_labels:
    included: [""]
    excluded: ["a", "a"]
`,
			wantErrs: []string{
				`invalid 'resource_constant_labels.included'`,
				`invalid 'resource_constant_labels.excluded'`,
			},
		},
		{
			name: "conflict with promote_resource_attributes",
			input: `otlp:
  promote_resource_attributes: ["k8s.cluster.name"]
  resource_constant_labels:
    included: ["k8s.*"]
`,
			wantErrs: []string{`'resource_constant_labels' cannot be configured simultaneously with 'promote_resource_attributes', 'promote_all_resource_attributes', or 'ignore_resource_attributes'`},
		},
		{
			name: "conflict between empty resource_constant_labels and promote_resource_attributes",
			input: `otlp:
  promote_resource_attributes: ["k8s.cluster.name"]
  resource_constant_labels: {}
`,
			wantErrs: []string{`'resource_constant_labels' cannot be configured simultaneously with 'promote_resource_attributes', 'promote_all_resource_attributes', or 'ignore_resource_attributes'`},
		},
		{
			name: "conflict with promote_all_resource_attributes",
			input: `otlp:
  promote_all_resource_attributes: true
  resource_constant_labels:
    included: ["*"]
`,
			wantErrs: []string{`'resource_constant_labels' cannot be configured simultaneously with 'promote_resource_attributes', 'promote_all_resource_attributes', or 'ignore_resource_attributes'`},
		},
		{
			name: "conflict with ignore_resource_attributes",
			input: `otlp:
  ignore_resource_attributes: ["k8s.pod.uid"]
  resource_constant_labels:
    included: ["*"]
`,
			wantErrs: []string{`'resource_constant_labels' cannot be configured simultaneously with 'promote_resource_attributes', 'promote_all_resource_attributes', or 'ignore_resource_attributes'`},
		},
		{
			name: "invalid UTF-8 binary scalar in exact and wildcard patterns",
			input: `otlp:
  resource_constant_labels:
    included: [!!binary gA==, !!binary gCo=]
    excluded: [!!binary gD8=]
`,
			wantErrs: []string{
				`invalid 'resource_constant_labels.included'`,
				`invalid UTF-8 in included OTel resource attribute pattern "\x80"`,
				`invalid UTF-8 in included OTel resource attribute pattern "\x80*"`,
				`invalid 'resource_constant_labels.excluded'`,
				`invalid UTF-8 in excluded OTel resource attribute pattern "\x80?"`,
			},
		},
		{
			name: "unknown field in resource_constant_labels",
			input: `otlp:
  resource_constant_labels:
    unknown: ["a"]
`,
			wantErrs: []string{"field unknown not found"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := Load(tc.input, promslog.NewNopLogger())
			if len(tc.wantErrs) > 0 {
				require.Error(t, err)
				for _, wantErr := range tc.wantErrs {
					require.ErrorContains(t, err, wantErr)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, want.OTLPConfig.ResourceConstantLabels)

			out, err := yaml.Marshal(want)
			require.NoError(t, err)
			var got Config
			require.NoError(t, yaml.UnmarshalStrict(out, &got))
			require.Equal(t, tc.want, got.OTLPConfig.ResourceConstantLabels)
		})
	}
}

func TestOTLPResourceConstantLabelsExcludedOnlyWarning(t *testing.T) {
	for _, tc := range []struct {
		name     string
		input    string
		wantWarn bool
	}{
		{
			name:     "omitted does not warn",
			input:    "otlp:\n",
			wantWarn: false,
		},
		{
			name:     "empty block does not warn",
			input:    "otlp:\n  resource_constant_labels: {}\n",
			wantWarn: false,
		},
		{
			name: "included and excluded does not warn",
			input: `otlp:
  resource_constant_labels:
    included: ["*"]
    excluded: ["k8s.pod.uid"]
`,
			wantWarn: false,
		},
		{
			name: "excluded only warns",
			input: `otlp:
  resource_constant_labels:
    excluded: ["k8s.pod.uid"]
`,
			wantWarn: true,
		},
		{
			name: "excluded only with star does not warn",
			input: `otlp:
  resource_constant_labels:
    excluded: ["k8s.pod.uid", "*"]
`,
			wantWarn: false,
		},
		{
			name: "excluded only with multi-star does not warn",
			input: `otlp:
  resource_constant_labels:
    excluded: ["**"]
`,
			wantWarn: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := promslog.New(&promslog.Config{Writer: &logs})
			_, err := Load(tc.input, logger)
			require.NoError(t, err)
			if tc.wantWarn {
				require.Contains(t, logs.String(), "otlp.resource_constant_labels configures 'excluded' without 'included'")
			} else {
				require.Empty(t, logs.String())
			}
		})
	}
}
