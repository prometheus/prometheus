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
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrometheusConfigJSONSchema(t *testing.T) {
	content, err := os.ReadFile("../documentation/prometheus-schema.json")
	require.NoError(t, err)
	require.True(t, json.Valid(content))

	var schema struct {
		Schema               string                     `json:"$schema"`
		AdditionalProperties bool                       `json:"additionalProperties"`
		Properties           map[string]json.RawMessage `json:"properties"`
		Defs                 map[string]json.RawMessage `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(content, &schema))
	require.Equal(t, "https://json-schema.org/draft/2020-12/schema", schema.Schema)
	require.False(t, schema.AdditionalProperties)

	for _, name := range []string{
		"global",
		"rule_files",
		"scrape_configs",
		"alerting",
		"remote_write",
		"remote_read",
	} {
		require.Contains(t, schema.Properties, name)
	}

	for _, name := range []string{
		"global",
		"scrapeConfig",
		"relabelConfig",
		"alerting",
		"remoteWrite",
		"remoteRead",
	} {
		require.Contains(t, schema.Defs, name)
	}
}
