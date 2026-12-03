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

package promql_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
)

// statsQueryable returns fixed CostStatsQueryable measurements and records the
// sampling requests. It also implements CostSamplingQueryable to check that the
// measurements take precedence over local sampling.
type statsQueryable struct {
	storage.SampleAndChunkQueryable
	stats    storage.CostSamplingStats
	warnings annotations.Annotations
	err      error

	calls            []statsCall
	localSamplerUsed bool
}

type statsCall struct {
	mint, maxt           int64
	skipHistogramBuckets bool
	matchers             []*labels.Matcher
}

func (q *statsQueryable) SampleQueryCost(_ context.Context, mint, maxt int64, skipHistogramBuckets bool, matchers ...*labels.Matcher) (storage.CostSamplingStats, annotations.Annotations, error) {
	q.calls = append(q.calls, statsCall{mint: mint, maxt: maxt, skipHistogramBuckets: skipHistogramBuckets, matchers: matchers})
	return q.stats, q.warnings, q.err
}

func (q *statsQueryable) CostSamplingQueryable() (storage.SampleAndChunkQueryable, bool) {
	q.localSamplerUsed = true
	return q.SampleAndChunkQueryable.(storage.CostSamplingQueryable).CostSamplingQueryable()
}

const costSamplingFallbackWarning = "bounded storage sampling is unavailable"

func hasCostSamplingFallbackWarning(annos annotations.Annotations) bool {
	for _, err := range annos.AsErrors() {
		if strings.Contains(err.Error(), costSamplingFallbackWarning) {
			return true
		}
	}
	return false
}

func TestEstimateCostUsesCostStatsQueryable(t *testing.T) {
	store := promqltest.LoadedStorage(t, `
load 10s
  metric{a="1"} 0+1x100
  metric{a="2"} 0+1x100
`)
	t.Cleanup(func() { store.Close() })
	ts := time.Unix(600, 0)
	const expr = `rate(metric[5m])`

	// Without any sampling, the estimator uses the supplied scrape interval and
	// float-sized points. Measurements of a 30s interval and a point cost of 2
	// must produce the same samples per series as a 30s scrape interval, doubled.
	baseline, _, err := promql.EstimateCost(t.Context(), queryableOnly{store}, estimateTestParser, expr, ts, ts, 0, 5*time.Minute, time.Minute, 30*time.Second)
	require.NoError(t, err)
	require.Equal(t, int64(2), baseline.SeriesTouched)

	var warnings annotations.Annotations
	warnings.Add(errors.New("backend warning"))
	q := &statsQueryable{
		SampleAndChunkQueryable: store,
		stats:                   storage.CostSamplingStats{IntervalMilliseconds: 30000, AveragePointCost: 2},
		warnings:                warnings,
	}
	est, annos, err := promql.EstimateCost(t.Context(), q, estimateTestParser, expr, ts, ts, 0, 5*time.Minute, time.Minute, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, promql.CostEstimate{SeriesTouched: 2, SamplesRead: 2 * baseline.SamplesRead}, est)
	require.False(t, hasCostSamplingFallbackWarning(annos))
	require.Contains(t, annos, "backend warning")
	require.False(t, q.localSamplerUsed, "CostStatsQueryable must take precedence over CostSamplingQueryable")

	require.Len(t, q.calls, 1)
	require.Equal(t, int64(300001), q.calls[0].mint, "range selectors are left-open")
	require.Equal(t, int64(600000), q.calls[0].maxt)
	require.False(t, q.calls[0].skipHistogramBuckets)
	require.Len(t, q.calls[0].matchers, 1)
	require.Equal(t, `__name__="metric"`, q.calls[0].matchers[0].String())
}

func TestEstimateCostCostStatsQueryableSkipsHistogramBuckets(t *testing.T) {
	store := promqltest.LoadedStorage(t, `
load 10s
  nh {{schema:0 sum:5 count:4 buckets:[1 2 1]}}x10
`)
	t.Cleanup(func() { store.Close() })
	ts := time.Unix(100, 0)
	q := &statsQueryable{SampleAndChunkQueryable: store, stats: storage.CostSamplingStats{AveragePointCost: 1}}
	_, _, err := promql.EstimateCost(t.Context(), q, estimateTestParser, `histogram_count(rate(nh[1m]))`, ts, ts, 0, 5*time.Minute, time.Minute, 10*time.Second)
	require.NoError(t, err)
	require.Len(t, q.calls, 1)
	require.True(t, q.calls[0].skipHistogramBuckets)
}

func TestEstimateCostCostStatsQueryableFallback(t *testing.T) {
	store := promqltest.LoadedStorage(t, `
load 10s
  metric{a="1"} 0+1x100
  metric{a="2"} 0+1x100
`)
	t.Cleanup(func() { store.Close() })
	ts := time.Unix(600, 0)
	const expr = `rate(metric[5m])`
	baseline, _, err := promql.EstimateCost(t.Context(), queryableOnly{store}, estimateTestParser, expr, ts, ts, 0, 5*time.Minute, time.Minute, 10*time.Second)
	require.NoError(t, err)

	for _, tc := range []struct {
		name         string
		stats        storage.CostSamplingStats
		err          error
		wantFallback bool
	}{
		{name: "unsupported", err: storage.ErrCostSamplingUnsupported, wantFallback: true},
		{name: "wrapped unsupported", err: fmt.Errorf("store-gateway: %w", storage.ErrCostSamplingUnsupported), wantFallback: true},
		{name: "nothing measured", wantFallback: true},
		{name: "unsupported ignores measurements", stats: storage.CostSamplingStats{IntervalMilliseconds: 1000, AveragePointCost: 5}, err: storage.ErrCostSamplingUnsupported, wantFallback: true},
		{name: "interval missing", stats: storage.CostSamplingStats{AveragePointCost: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &statsQueryable{SampleAndChunkQueryable: store, stats: tc.stats, err: tc.err}
			est, annos, err := promql.EstimateCost(t.Context(), q, estimateTestParser, expr, ts, ts, 0, 5*time.Minute, time.Minute, 10*time.Second)
			require.NoError(t, err)
			require.Equal(t, baseline, est)
			require.Equal(t, tc.wantFallback, hasCostSamplingFallbackWarning(annos))
		})
	}
}

func TestEstimateCostCostStatsQueryableErrors(t *testing.T) {
	store := promqltest.LoadedStorage(t, "load 10s\n  metric 1+1x10\n")
	t.Cleanup(func() { store.Close() })
	ts := time.Unix(100, 0)

	backendErr := errors.New("store-gateway unavailable")
	for _, tc := range []struct {
		name    string
		stats   storage.CostSamplingStats
		err     error
		wantErr error
		wantMsg string
	}{
		{name: "backend error", err: backendErr, wantErr: backendErr},
		{name: "canceled", err: context.Canceled, wantErr: context.Canceled},
		{name: "canceled while unsupported", err: errors.Join(storage.ErrCostSamplingUnsupported, context.Canceled), wantErr: context.Canceled},
		{name: "NaN point cost", stats: storage.CostSamplingStats{AveragePointCost: math.NaN()}, wantMsg: "invalid query cost sampling average point cost NaN"},
		{name: "infinite point cost", stats: storage.CostSamplingStats{AveragePointCost: math.Inf(1)}, wantMsg: "invalid query cost sampling average point cost +Inf"},
		{name: "negative point cost", stats: storage.CostSamplingStats{AveragePointCost: -1}, wantMsg: "invalid query cost sampling average point cost -1"},
		{name: "fractional point cost", stats: storage.CostSamplingStats{AveragePointCost: 0.5}, wantMsg: "invalid query cost sampling average point cost 0.5"},
		{name: "NaN interval", stats: storage.CostSamplingStats{IntervalMilliseconds: math.NaN(), AveragePointCost: 1}, wantMsg: "invalid query cost sampling interval NaNms"},
		{name: "negative interval", stats: storage.CostSamplingStats{IntervalMilliseconds: -1, AveragePointCost: 1}, wantMsg: "invalid query cost sampling interval -1ms"},
		{name: "infinite interval", stats: storage.CostSamplingStats{IntervalMilliseconds: math.Inf(1), AveragePointCost: 1}, wantMsg: "invalid query cost sampling interval +Infms"},
		{name: "overflowing interval", stats: storage.CostSamplingStats{IntervalMilliseconds: 1e300, AveragePointCost: 1}, wantMsg: "invalid query cost sampling interval 1e+300ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &statsQueryable{SampleAndChunkQueryable: store, stats: tc.stats, err: tc.err}
			est, _, err := promql.EstimateCost(t.Context(), q, estimateTestParser, "metric", ts, ts, 0, 5*time.Minute, time.Minute, 10*time.Second)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.EqualError(t, err, tc.wantMsg)
			}
			require.Equal(t, promql.CostEstimate{}, est)
		})
	}
}

func TestEstimateCostCostStatsQueryableSkipsEmptySelectors(t *testing.T) {
	store := promqltest.LoadedStorage(t, "load 10s\n  metric 1+1x10\n")
	t.Cleanup(func() { store.Close() })
	ts := time.Unix(100, 0)
	q := &statsQueryable{SampleAndChunkQueryable: store, err: errors.New("must not be called")}
	est, annos, err := promql.EstimateCost(t.Context(), q, estimateTestParser, "missing", ts, ts, 0, 5*time.Minute, time.Minute, 10*time.Second)
	require.NoError(t, err)
	require.Equal(t, promql.CostEstimate{}, est)
	require.Empty(t, annos)
	require.Empty(t, q.calls)
}
