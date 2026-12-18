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

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRelabelUnitTest(t *testing.T) {
	require.Equal(t, successExitCode, RelabelUnitTest("testdata/relabel.yml"))

	tests := []struct {
		name       string
		content    string
		errorCount int
	}{
		{
			name: "unexpected labels",
			content: `
relabel_configs:
  - target_label: environment
    replacement: production
tests:
  - input_labels:
      job: prometheus
    expected_labels:
      environment: staging
      job: prometheus
`,
			errorCount: 1,
		},
		{
			name: "unexpected drop",
			content: `
relabel_configs:
  - source_labels: [job]
    regex: prometheus
    action: drop
tests:
  - input_labels:
      job: prometheus
    expected_labels:
      job: prometheus
`,
			errorCount: 1,
		},
		{
			name: "invalid relabel config",
			content: `
relabel_configs:
  - action: hashmod
    source_labels: [instance]
    target_label: shard
tests:
  - input_labels:
      instance: localhost:9090
    expected_labels: {}
`,
			errorCount: 1,
		},
		{
			name: "strict YAML",
			content: `
relabel_configs:
  - action: keep
    source_labels: [job]
    regex: prometheus
tests:
  - input_labels:
      job: prometheus
    expected_labels:
      job: prometheus
    unknown: true
`,
			errorCount: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			filename := filepath.Join(t.TempDir(), "relabel.yml")
			require.NoError(t, os.WriteFile(filename, []byte(test.content), 0o644))
			require.Len(t, relabelUnitTest(filename), test.errorCount)
		})
	}
}
