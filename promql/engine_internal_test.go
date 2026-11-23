// Copyright The Prometheus Authors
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

package promql

import (
	"bytes"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/stats"
)

var testParser = parser.NewParser(parser.Options{})

func TestRecoverEvaluatorRuntime(t *testing.T) {
	var output bytes.Buffer
	logger := promslog.New(&promslog.Config{Writer: &output})
	ev := &evaluator{logger: logger}

	expr, _ := testParser.ParseExpr("sum(up)")

	var err error

	defer func() {
		require.EqualError(t, err, "unexpected error: runtime error: index out of range [123] with length 0")
		require.Contains(t, output.String(), "sum(up)")
	}()
	defer ev.recover(expr, nil, &err)
	// Cause a runtime panic.
	var a []int
	a[123] = 1 //nolint:govet // This is intended to cause a runtime panic.
}

func TestRecoverEvaluatorError(t *testing.T) {
	ev := &evaluator{logger: promslog.NewNopLogger()}
	var err error

	e := errors.New("custom error")

	defer func() {
		require.EqualError(t, err, e.Error())
	}()
	defer ev.recover(nil, nil, &err)

	panic(e)
}

func TestRecoverEvaluatorErrorWithWarnings(t *testing.T) {
	ev := &evaluator{logger: promslog.NewNopLogger()}
	var err error
	var ws annotations.Annotations

	warnings := annotations.New().Add(errors.New("custom warning"))
	e := errWithWarnings{
		err:      errors.New("custom error"),
		warnings: warnings,
	}

	defer func() {
		require.EqualError(t, err, e.Error())
		require.Equal(t, warnings, ws, "wrong warning message")
	}()
	defer ev.recover(nil, &ws, &err)

	panic(e)
}

func TestSubqueryTimeRange(t *testing.T) {
	// noStepInterval returns the interval the engine uses for a subquery without
	// an explicit step ([range:]). This is the configured global evaluation
	// interval (default 1 minute) and does not depend on the subquery range, so
	// the argument is ignored, matching NoStepSubqueryIntervalFn in production.
	const noStepEvalInterval = time.Minute
	noStepInterval := func(int64) int64 { return durationMilliseconds(noStepEvalInterval) }

	const second = 1000

	for _, tc := range []struct {
		name string
		// Parent evaluator (the outer range/instant query) time range.
		parentStart, parentEnd, parentInterval int64
		query                                  string

		wantStart, wantEnd, wantInterval int64
	}{
		{
			// Instant query: a single evaluation step, no end alignment needed.
			// Subquery steps span (1000s-60s, 1000s] on the 5s grid: 945s..1000s.
			name:        "instant query",
			parentStart: 1000 * second, parentEnd: 1000 * second, parentInterval: 0,
			query:     "metric[60s:5s]",
			wantStart: 945 * second, wantEnd: 1000 * second, wantInterval: 5 * second,
		},
		{
			// Range query whose end is already on the 5s step grid
			// (steps at 201s, 206s, 211s, 216s): subquery ends at the parent end.
			name:        "range query, end already step-aligned",
			parentStart: 201 * second, parentEnd: 216 * second, parentInterval: 5 * second,
			query:     "metric[60s:5s]",
			wantStart: 145 * second, wantEnd: 216 * second, wantInterval: 5 * second,
		},
		{
			// Same query but end=220s is 4s past the last aligned step (216s).
			// The subquery must still stop at 216s, matching the aligned case.
			name:        "range query, end past last step is aligned down",
			parentStart: 201 * second, parentEnd: 220 * second, parentInterval: 5 * second,
			query:     "metric[60s:5s]",
			wantStart: 145 * second, wantEnd: 216 * second, wantInterval: 5 * second,
		},
		{
			// Offset shifts both the subquery start and end back by the offset.
			name:        "range query with offset, end aligned down",
			parentStart: 201 * second, parentEnd: 220 * second, parentInterval: 5 * second,
			query:     "metric[60s:5s] offset 30s",
			wantStart: 115 * second, wantEnd: 186 * second, wantInterval: 5 * second,
		},
		{
			// Subquery without an explicit step uses noStepSubqueryIntervalFn,
			// here the 60s default. First aligned start after 201s-100s=101s is
			// 120s; end is aligned down to 216s as above.
			name:        "range query, subquery without explicit step",
			parentStart: 201 * second, parentEnd: 220 * second, parentInterval: 5 * second,
			query:     "metric[100s:]",
			wantStart: 120 * second, wantEnd: 216 * second, wantInterval: 60 * second,
		},
		{
			// For a non-negative boundary the truncated-down multiple always
			// lands on or below the boundary, so the +interval guard fires here
			// (140s -> 145s) as in every case above. The only way to skip the
			// guard is a negative boundary, exercised in the next case.
			name:        "range query with offset, start bumped onto the grid",
			parentStart: 201 * second, parentEnd: 216 * second, parentInterval: 5 * second,
			query:     "metric[60s:5s] offset 1s",
			wantStart: 145 * second, wantEnd: 215 * second, wantInterval: 5 * second,
		},
		{
			// offset+range exceeds the parent start, so the boundary
			// (30s-61s=-31s) is negative. Integer division truncates toward
			// zero, yielding -30s, which is already strictly past -31s, so the
			// +interval guard is NOT taken. Guards the negative-timestamp path.
			name:        "instant query, negative boundary skips the start bump",
			parentStart: 30 * second, parentEnd: 30 * second, parentInterval: 0,
			query:     "metric[61s:5s]",
			wantStart: -30 * second, wantEnd: 30 * second, wantInterval: 5 * second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expr, err := testParser.ParseExpr(tc.query)
			require.NoError(t, err)
			// Mirror the engine's query setup: PreprocessExpr resolves
			// duration expressions, then setOffsetForAtModifier resolves
			// OriginalOffset into the Offset the evaluator uses.
			step := time.Duration(tc.parentInterval) * time.Millisecond
			expr, err = PreprocessExpr(expr, timestamp.Time(tc.parentStart), timestamp.Time(tc.parentEnd), step)
			require.NoError(t, err)
			setOffsetForAtModifier(tc.parentStart, expr)
			sq, ok := expr.(*parser.SubqueryExpr)
			require.True(t, ok, "query must parse to a subquery expression")

			ev := &evaluator{
				startTimestamp:           tc.parentStart,
				endTimestamp:             tc.parentEnd,
				interval:                 tc.parentInterval,
				samplesStats:             stats.NewQuerySamples(false),
				noStepSubqueryIntervalFn: noStepInterval,
			}

			start, end, interval := ev.subqueryTimeRange(sq)

			require.Equal(t, tc.wantStart, start, "subquery start timestamp")
			require.Equal(t, tc.wantEnd, end, "subquery end timestamp")
			require.Equal(t, tc.wantInterval, interval, "subquery interval")
		})
	}
}

func TestVectorElemBinop_Histograms(t *testing.T) {
	testCases := []struct {
		name       string
		op         parser.ItemType
		hlhs, hrhs *histogram.FloatHistogram
		want       *histogram.FloatHistogram
		wantErr    error
		wantInfo   error
	}{
		{
			name: "ADD with unknown counter reset hints",
			op:   parser.ADD,
			hlhs: &histogram.FloatHistogram{},
			hrhs: &histogram.FloatHistogram{},
			want: &histogram.FloatHistogram{},
		},
		{
			name: "ADD with mixed counter reset hints",
			op:   parser.ADD,
			hlhs: &histogram.FloatHistogram{
				CounterResetHint: histogram.CounterReset,
			},
			hrhs: &histogram.FloatHistogram{
				CounterResetHint: histogram.NotCounterReset,
			},
			want:    &histogram.FloatHistogram{},
			wantErr: annotations.HistogramCounterResetCollisionWarning,
		},
		{
			name: "SUB with unknown counter reset hints",
			op:   parser.SUB,
			hlhs: &histogram.FloatHistogram{},
			hrhs: &histogram.FloatHistogram{},
			want: &histogram.FloatHistogram{
				CounterResetHint: histogram.GaugeType,
			},
		},
		{
			name: "SUB with mixed counter reset hints",
			op:   parser.SUB,
			hlhs: &histogram.FloatHistogram{
				CounterResetHint: histogram.CounterReset,
			},
			hrhs: &histogram.FloatHistogram{
				CounterResetHint: histogram.NotCounterReset,
			},
			want:    &histogram.FloatHistogram{},
			wantErr: annotations.HistogramCounterResetCollisionWarning,
		},
		{
			name:     "ADD with mismatched NHCB bounds",
			op:       parser.ADD,
			hlhs:     &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, PositiveBuckets: []float64{}, CustomValues: []float64{1}},
			hrhs:     &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, PositiveBuckets: []float64{}, CustomValues: []float64{2}},
			want:     &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, PositiveBuckets: []float64{}},
			wantInfo: annotations.MismatchedCustomBucketsHistogramsInfo,
		},
		{
			name:     "SUB with mismatched NHCB bounds",
			op:       parser.SUB,
			hlhs:     &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, PositiveBuckets: []float64{}, CustomValues: []float64{1}},
			hrhs:     &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, PositiveBuckets: []float64{}, CustomValues: []float64{2}},
			want:     &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, PositiveBuckets: []float64{}, CounterResetHint: histogram.GaugeType},
			wantInfo: annotations.MismatchedCustomBucketsHistogramsInfo,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, got, _, info, err := vectorElemBinop(tc.op, 0, 0, tc.hlhs, tc.hrhs, posrange.PositionRange{})

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			if tc.wantInfo != nil {
				require.ErrorIs(t, info, tc.wantInfo)
			} else {
				require.NoError(t, info)
			}

			require.Equal(t, tc.want, got)
		})
	}
}

func TestCostFallbackSampleWindow(t *testing.T) {
	for _, tc := range []struct {
		name      string
		end       int64
		interval  time.Duration
		wantStart int64
	}{
		{name: "default", end: 0, wantStart: -300000},
		{name: "negative interval", end: 0, interval: -time.Second, wantStart: -300000},
		{name: "minimum duration", end: 0, interval: time.Duration(math.MinInt64), wantStart: -300000},
		{name: "eight intervals", end: 0, interval: time.Minute, wantStart: -480000},
		{name: "maximum duration", end: 0, interval: time.Duration(math.MaxInt64), wantStart: -1800000},
		{name: "timestamp underflow", end: math.MinInt64 + 1, interval: time.Minute, wantStart: math.MinInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start, end := fallbackSampleWindow(tc.end, tc.interval)
			require.Equal(t, tc.wantStart, start)
			require.Equal(t, tc.end, end)
		})
	}
}

func TestHistogramStatsSafeFunctionsExist(t *testing.T) {
	// A misspelled or renamed function would silently lose the
	// optimization, as unknown functions are treated as needing buckets.
	for name := range histogramStatsSafeFunctions {
		_, ok := parser.Functions[name]
		require.True(t, ok, "unknown function %q", name)
	}
}

func TestFloatWinScanAdvanceResync(t *testing.T) {
	newScanWithPoints := func(n int) *floatWinScan {
		s := &floatWinScan{}
		t.Cleanup(func() {
			putFPointSlice(s.win.buf)
			putWinEventSeqs(s.eventSeqs)
		})
		s.win.reset(nil)
		for i := range n {
			s.win.append(FPoint{T: int64((i + 1) * 1000), F: float64(i)}, 0, nil)
		}
		return s
	}

	t.Run("seriesID mismatch resets state", func(t *testing.T) {
		s := newScanWithPoints(4)
		from, to, ok := s.advance(s.win.activeSlice())
		require.True(t, ok)
		require.Equal(t, 0, from)
		require.Equal(t, 3, to)
		s.appendEvent(1)
		s.lastOverlapCurrSeq = 2

		s.win.reset(nil)
		s.win.append(FPoint{T: 10_000, F: 1}, 0, nil)
		s.win.append(FPoint{T: 11_000, F: 2}, 0, nil)
		from, to, ok = s.advance(s.win.activeSlice())
		require.True(t, ok)
		require.Equal(t, 0, from)
		require.Equal(t, 1, to)
		require.Empty(t, s.eventSeqs)
		require.Zero(t, s.eventOff)
		require.Zero(t, s.lastOverlapCurrSeq)
	})

	t.Run("nextPairSeq behind startSeq resyncs", func(t *testing.T) {
		s := newScanWithPoints(3)
		_, _, ok := s.advance(s.win.activeSlice())
		require.True(t, ok)
		s.appendEvent(0)
		s.lastOverlapCurrSeq = 1
		require.Equal(t, 2, s.nextPairSeq)

		// Advance the window past nextPairSeq without calling advance on intermediate steps
		// (as happens while mixed float+histogram windows bypass the fast path).
		s.win.append(FPoint{T: 4000, F: 4}, 0, nil)
		s.win.append(FPoint{T: 5000, F: 5}, 0, nil)
		s.win.drop(3, nil)
		from, to, ok := s.advance(s.win.activeSlice())
		require.True(t, ok)
		require.Equal(t, 3, from)
		require.Equal(t, 4, to)
		require.Empty(t, s.eventSeqs)
		require.Zero(t, s.lastOverlapCurrSeq)
	})

	t.Run("nextPairSeq past endSeq resyncs", func(t *testing.T) {
		s := newScanWithPoints(3)
		_, _, ok := s.advance(s.win.activeSlice())
		require.True(t, ok)
		s.appendEvent(1)
		s.nextPairSeq = s.win.endSeq + 1

		from, to, ok := s.advance(s.win.activeSlice())
		require.True(t, ok)
		require.Equal(t, 0, from)
		require.Equal(t, 2, to)
		require.Empty(t, s.eventSeqs)
		require.Zero(t, s.eventOff)
	})

	t.Run("drained events reset slice offset", func(t *testing.T) {
		s := newScanWithPoints(4)
		_, _, ok := s.advance(s.win.activeSlice())
		require.True(t, ok)
		s.appendEvent(0)
		s.appendEvent(1)

		s.win.drop(2, nil)
		s.win.append(FPoint{T: 5000, F: 5}, 0, nil)
		from, to, ok := s.advance(s.win.activeSlice())
		require.True(t, ok)
		require.Equal(t, 3, from)
		require.Equal(t, 4, to)
		require.Empty(t, s.eventSeqs)
		require.Zero(t, s.eventOff)
	})

	t.Run("misaligned floats returns false", func(t *testing.T) {
		s := newScanWithPoints(3)
		_, _, ok := s.advance([]FPoint{{T: 1000, F: 0}, {T: 2000, F: 1}})
		require.False(t, ok)

		// Same length but different backing array must also fall back.
		copied := append([]FPoint(nil), s.win.activeSlice()...)
		_, _, ok = s.advance(copied)
		require.False(t, ok)
	})
}
