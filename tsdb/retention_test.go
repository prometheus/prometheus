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

package tsdb

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
)

func TestApplyRetentionOverrides(t *testing.T) {
	t.Parallel()
	const blockRange = 500
	var (
		debugSeries = labels.FromStrings(labels.MetricName, "debug_requests", "job", "api")
		keepSeries  = labels.FromStrings(labels.MetricName, "http_requests", "job", "api")
		noisySeries = labels.FromStrings(labels.MetricName, "http_requests", "job", "noisy")

		debugMatcher = labels.MustNewMatcher(labels.MatchRegexp, labels.MetricName, "debug_.*")
		noisyMatcher = labels.MustNewMatcher(labels.MatchEqual, "job", "noisy")
		allMatcher   = labels.MustNewMatcher(labels.MatchRegexp, "job", ".+")
	)

	// createBlocks creates 4 blocks, whose ages relative to the newest one are
	// 1500, 1000, 500 and 0. It returns their directories from oldest to newest.
	createBlocks := func(t *testing.T, dir string) []string {
		var blocks []string
		for mint := int64(0); mint < 4*blockRange; mint += blockRange {
			var series []storage.Series
			for _, lset := range []labels.Labels{debugSeries, keepSeries, noisySeries} {
				var samples []chunks.Sample
				// The last sample is at the end of the block, so that MaxTime is mint+blockRange.
				for _, ts := range []int64{mint, mint + blockRange/2, mint + blockRange - 1} {
					samples = append(samples, sample{t: ts, f: float64(ts)})
				}
				series = append(series, storage.NewListSeries(lset, samples))
			}
			blocks = append(blocks, createBlock(t, dir, series))
		}
		return blocks
	}
	// seriesMinTimes returns the oldest sample timestamp of each series in dir.
	// It fails if a series has duplicate data.
	seriesMinTimes := func(t *testing.T, dir string) map[string]int64 {
		db, err := OpenDBReadOnly(dir, t.TempDir(), nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		blocks, err := db.Blocks()
		require.NoError(t, err)

		minTimes := map[string]int64{}
		seen := map[string]map[int64]struct{}{}
		for _, b := range blocks {
			q, err := NewBlockQuerier(b, math.MinInt64, math.MaxInt64)
			require.NoError(t, err)
			for lset, samples := range query(t, q, allMatcher) {
				if _, ok := minTimes[lset]; !ok {
					minTimes[lset] = samples[0].T()
					seen[lset] = map[int64]struct{}{}
				}
				for _, s := range samples {
					require.NotContains(t, seen[lset], s.T())
					seen[lset][s.T()] = struct{}{}
				}
			}
		}
		return minTimes
	}
	countUnchanged := func(t *testing.T, blocks []string) int {
		unchanged := 0
		for _, b := range blocks {
			if _, err := os.Stat(b); err == nil {
				unchanged++
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		}
		return unchanged
	}

	testCases := []struct {
		name       string
		overrides  []RetentionOverride
		mint, maxt int64
		// expMinTimes is the oldest sample timestamp expected to remain per series.
		expMinTimes  map[string]int64
		expUnchanged int
		expBlocks    int
	}{
		{
			name:      "matching series are dropped from expired blocks",
			overrides: []RetentionOverride{{Matchers: []*labels.Matcher{debugMatcher}, Duration: 1000}},
			mint:      math.MinInt64,
			maxt:      math.MaxInt64,
			expMinTimes: map[string]int64{
				debugSeries.String(): 1000,
				keepSeries.String():  0,
				noisySeries.String(): 0,
			},
			expUnchanged: 2,
			expBlocks:    4,
		},
		{
			name: "shortest matching override wins",
			overrides: []RetentionOverride{
				{Matchers: []*labels.Matcher{noisyMatcher}, Duration: 1500},
				{Matchers: []*labels.Matcher{allMatcher, debugMatcher}, Duration: 500},
				{Matchers: []*labels.Matcher{debugMatcher}, Duration: 1500},
			},
			mint: math.MinInt64,
			maxt: math.MaxInt64,
			expMinTimes: map[string]int64{
				debugSeries.String(): 1500,
				keepSeries.String():  0,
				noisySeries.String(): 500,
			},
			expUnchanged: 1,
			expBlocks:    4,
		},
		{
			name:      "blocks without matching series are not rewritten",
			overrides: []RetentionOverride{{Matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "missing")}, Duration: 500}},
			mint:      math.MinInt64,
			maxt:      math.MaxInt64,
			expMinTimes: map[string]int64{
				debugSeries.String(): 0,
				keepSeries.String():  0,
				noisySeries.String(): 0,
			},
			expUnchanged: 4,
			expBlocks:    4,
		},
		{
			name:      "blocks with no series left are deleted",
			overrides: []RetentionOverride{{Matchers: []*labels.Matcher{allMatcher}, Duration: 1000}},
			mint:      math.MinInt64,
			maxt:      math.MaxInt64,
			expMinTimes: map[string]int64{
				debugSeries.String(): 1000,
				keepSeries.String():  1000,
				noisySeries.String(): 1000,
			},
			expUnchanged: 2,
			expBlocks:    2,
		},
		{
			name:      "blocks not entirely within the time range are not rewritten",
			overrides: []RetentionOverride{{Matchers: []*labels.Matcher{debugMatcher}, Duration: 500}},
			mint:      0,
			maxt:      999,
			expMinTimes: map[string]int64{
				debugSeries.String(): 500,
				keepSeries.String():  0,
				noisySeries.String(): 0,
			},
			expUnchanged: 3,
			expBlocks:    4,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			blocks := createBlocks(t, dir)

			// Applying the overrides again must not change anything.
			var prev []string
			for range 2 {
				require.NoError(t, ApplyRetentionOverrides(context.Background(), nil, dir, tc.mint, tc.maxt, tc.overrides))
				require.Equal(t, tc.expMinTimes, seriesMinTimes(t, dir))
				require.Equal(t, tc.expUnchanged, countUnchanged(t, blocks))

				cur, err := blockDirs(dir)
				require.NoError(t, err)
				require.Len(t, cur, tc.expBlocks)
				if prev != nil {
					require.Equal(t, prev, cur)
				}
				prev = cur
			}
		})
	}

	t.Run("obsolete block left behind by a crash is deleted", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		blocks := createBlocks(t, dir)
		debugOverride := RetentionOverride{Matchers: []*labels.Matcher{debugMatcher}, Duration: 1500}

		// Simulate a crash before the replaced block was deleted.
		backup := filepath.Join(t.TempDir(), filepath.Base(blocks[0]))
		require.NoError(t, os.CopyFS(backup, os.DirFS(blocks[0])))
		require.NoError(t, ApplyRetentionOverrides(context.Background(), nil, dir, math.MinInt64, math.MaxInt64, []RetentionOverride{debugOverride}))
		require.NoDirExists(t, blocks[0])
		require.NoError(t, os.CopyFS(blocks[0], os.DirFS(backup)))

		// Rewriting the replacement must not bring the data of the obsolete block back.
		require.NoError(t, ApplyRetentionOverrides(context.Background(), nil, dir, math.MinInt64, math.MaxInt64, []RetentionOverride{
			debugOverride,
			{Matchers: []*labels.Matcher{noisyMatcher}, Duration: 1500},
		}))
		require.NoDirExists(t, blocks[0])
		require.Equal(t, map[string]int64{
			debugSeries.String(): 500,
			keepSeries.String():  0,
			noisySeries.String(): 500,
		}, seriesMinTimes(t, dir))
	})

	t.Run("missing database is not created", func(t *testing.T) {
		t.Parallel()
		dir := filepath.Join(t.TempDir(), "missing")
		require.ErrorIs(t, ApplyRetentionOverrides(context.Background(), nil, dir, math.MinInt64, math.MaxInt64, nil), os.ErrNotExist)
		require.NoDirExists(t, dir)
	})

	t.Run("locked database is not modified", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		blocks := createBlocks(t, dir)
		locker, err := tsdbutil.NewDirLocker(dir, "tsdb", promslog.NewNopLogger(), nil)
		require.NoError(t, err)
		require.NoError(t, locker.Lock())
		defer func() { require.NoError(t, locker.Release()) }()

		err = ApplyRetentionOverrides(context.Background(), nil, dir, math.MinInt64, math.MaxInt64, []RetentionOverride{
			{Matchers: []*labels.Matcher{allMatcher}, Duration: 500},
		})
		require.ErrorContains(t, err, "lock DB directory")
		require.Equal(t, len(blocks), countUnchanged(t, blocks))
	})
}
