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
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestRemoteWriteShardByLabels(t *testing.T) {
	for _, tc := range []struct {
		name      string
		config    string
		want      model.LabelNames
		errString string
	}{
		{
			name: "unset defaults to empty",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
`,
		},
		{
			name: "single label",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      shard_by_labels: [job]
`,
			want: model.LabelNames{"job"},
		},
		{
			name: "multiple labels preserve order on round-trip",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      shard_by_labels: [instance, job]
`,
			want: model.LabelNames{"instance", "job"},
		},
		{
			name: "utf8 label allowed under default validation",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      shard_by_labels: ["service.name", "job"]
`,
			want: model.LabelNames{"service.name", "job"},
		},
		{
			name: "utf8 label rejected under legacy validation",
			config: `
global:
  metric_name_validation_scheme: legacy
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      shard_by_labels: ["service.name"]
`,
			errString: `invalid label name "service.name" in remote write queue shard_by_labels`,
		},
		{
			name: "duplicate label rejected",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      shard_by_labels: [job, instance, job]
`,
			errString: `duplicate label name "job" in remote write queue shard_by_labels`,
		},
		{
			name: "empty label rejected",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      shard_by_labels: [""]
`,
			errString: `"" is not a valid label name`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(tc.config, promslog.NewNopLogger())
			if tc.errString != "" {
				require.ErrorContains(t, err, tc.errString)
				return
			}
			require.NoError(t, err)
			require.Len(t, cfg.RemoteWriteConfigs, 1)
			require.Equal(t, tc.want, cfg.RemoteWriteConfigs[0].QueueConfig.ShardByLabels)

			out, err := yaml.Marshal(cfg)
			require.NoError(t, err)
			roundTripped, err := Load(string(out), promslog.NewNopLogger())
			require.NoError(t, err)
			require.Equal(t, tc.want, roundTripped.RemoteWriteConfigs[0].QueueConfig.ShardByLabels)
		})
	}

	t.Run("direct QueueConfig.Validate catches empty label", func(t *testing.T) {
		qc := DefaultQueueConfig
		qc.ShardByLabels = model.LabelNames{""}
		require.ErrorContains(t, qc.Validate(), "shard_by_labels must not contain empty label names")
	})
}

func TestRemoteWriteUniqueSeriesPerSend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   bool
	}{
		{
			name: "unset defaults to false",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
`,
			want: false,
		},
		{
			name: "explicit false",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      unique_series_per_send: false
`,
			want: false,
		},
		{
			name: "explicit true",
			config: `
remote_write:
  - url: http://localhost:9090/api/v1/write
    queue_config:
      unique_series_per_send: true
`,
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(tc.config, promslog.NewNopLogger())
			require.NoError(t, err)
			require.Len(t, cfg.RemoteWriteConfigs, 1)
			require.Equal(t, tc.want, cfg.RemoteWriteConfigs[0].QueueConfig.UniqueSeriesPerSend)

			out, err := yaml.Marshal(cfg)
			require.NoError(t, err)
			roundTripped, err := Load(string(out), promslog.NewNopLogger())
			require.NoError(t, err)
			require.Equal(t, tc.want, roundTripped.RemoteWriteConfigs[0].QueueConfig.UniqueSeriesPerSend)
		})
	}
}
