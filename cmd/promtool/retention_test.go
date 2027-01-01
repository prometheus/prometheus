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
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/chunks"
)

func TestApplyRetention(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name   string
		config string
		// expSeries is the expected number of series in the old and new block.
		expSeries []uint64
		expErr    string
	}{
		{
			name: "expired series are dropped",
			config: `
overrides:
  - selector: '{__name__=~"debug_.*"}'
    time: 2d
  - selector: http_requests
    time: 1w
`,
			expSeries: []uint64{1, 2},
		},
		{
			name: "missing selector",
			config: `
overrides:
  - time: 2d
`,
			expErr: `invalid selector ""`,
		},
		{
			name: "invalid selector",
			config: `
overrides:
  - selector: '{job="api"'
    time: 2d
`,
			expErr: `invalid selector "{job=\"api\""`,
		},
		{
			name: "selector matching everything",
			config: `
overrides:
  - selector: '{__name__=~".*"}'
    time: 2d
`,
			expErr: "must contain at least one non-empty matcher",
		},
		{
			name: "empty selector",
			config: `
overrides:
  - selector: '{}'
    time: 2d
`,
			expErr: "must contain at least one non-empty matcher",
		},
		{
			name: "missing time",
			config: `
overrides:
  - selector: '{job="api"}'
`,
			expErr: `retention time for selector "{job=\"api\"}" must be greater than 0`,
		},
		{
			name: "unknown field",
			config: `
overrides:
  - selector: '{job="api"}'
    period: 2d
`,
			expErr: "field period not found",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dbDir := t.TempDir()
			for _, start := range []time.Duration{0, 3 * 24 * time.Hour} {
				var series []storage.Series
				for _, name := range []string{"debug_requests", "http_requests"} {
					series = append(series, storage.NewListSeries(
						labels.FromStrings(labels.MetricName, name),
						chunks.GenerateSamples(int(start.Milliseconds()), 10),
					))
				}
				_, err := tsdb.CreateBlock(series, dbDir, 0, promslog.NewNopLogger())
				require.NoError(t, err)
			}
			configFile := filepath.Join(t.TempDir(), "retention.yml")
			require.NoError(t, os.WriteFile(configFile, []byte(tc.config), 0o666))

			err := applyRetention(context.Background(), dbDir, configFile, math.MinInt64, math.MaxInt64, parser.NewParser(parser.Options{}))
			if tc.expErr != "" {
				require.ErrorContains(t, err, tc.expErr)
				return
			}
			require.NoError(t, err)

			db, err := tsdb.OpenDBReadOnly(dbDir, t.TempDir(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			blocks, err := db.Blocks()
			require.NoError(t, err)
			var numSeries []uint64
			for _, b := range blocks {
				numSeries = append(numSeries, b.Meta().Stats.NumSeries)
			}
			require.Equal(t, tc.expSeries, numSeries)
		})
	}
}
