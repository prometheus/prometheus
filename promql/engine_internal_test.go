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
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/parser/posrange"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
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

func TestFloatWindowCompactionAndGrowth(t *testing.T) {
	for _, withST := range []bool{false, true} {
		name := "st=false"
		if withST {
			name = "st=true"
		}
		t.Run(name, func(t *testing.T) {
			var empty floatWindow
			require.Nil(t, empty.activeSlice())

			var sts *StartTimestamps
			if withST {
				sts = &StartTimestamps{}
			}

			// Compact in place at the exact off >= n/4 threshold (off=4, n=12, n/4=3).
			w := floatWindow{buf: make([]FPoint, 0, 16)}
			if withST {
				w.stBuf = make([]int64, 0, 16)
			}
			for i := range 16 {
				w.append(FPoint{T: int64(i * 1000), F: float64(i)}, int64(i*100), sts)
			}
			w.drop(4, sts)
			require.Equal(t, 4, w.off)
			require.Equal(t, 4, w.startSeq)
			w.append(FPoint{T: 16_000, F: 16}, 1600, sts)
			require.Zero(t, w.off)
			require.Equal(t, 16, cap(w.buf))
			require.Len(t, w.activeSlice(), 13)
			require.Equal(t, int64(4000), w.activeSlice()[0].T)
			require.Equal(t, int64(16_000), w.activeSlice()[12].T)
			if withST {
				require.Equal(t, 16, cap(w.stBuf))
				require.Len(t, sts.Floats, 13)
				require.Equal(t, int64(400), sts.Floats[0])
				require.Equal(t, int64(1600), sts.Floats[12])
			}

			// Grow when 0 < off < n/4 (off=2, n=14, n/4=3 -> newCap = 14 + max(7, 16) = 30).
			wGrow := floatWindow{buf: make([]FPoint, 0, 16)}
			if withST {
				wGrow.stBuf = make([]int64, 0, 16)
			}
			for i := range 16 {
				wGrow.append(FPoint{T: int64(i * 1000), F: float64(i)}, int64(i*100), sts)
			}
			wGrow.drop(2, sts)
			wGrow.append(FPoint{T: 16_000, F: 16}, 1600, sts)
			require.Zero(t, wGrow.off)
			require.Equal(t, 30, cap(wGrow.buf))
			require.Len(t, wGrow.activeSlice(), 15)
			require.Equal(t, int64(2000), wGrow.activeSlice()[0].T)
			if withST {
				require.Equal(t, 30, cap(wGrow.stBuf))
				require.Len(t, sts.Floats, 15)
				require.Equal(t, int64(200), sts.Floats[0])
				require.Equal(t, int64(1600), sts.Floats[14])
			}

			// Growth when off == 0 lets append grow normally without compacting.
			wZeroOff := floatWindow{buf: make([]FPoint, 0, 16)}
			if withST {
				wZeroOff.stBuf = make([]int64, 0, 16)
			}
			for i := range 17 {
				wZeroOff.append(FPoint{T: int64(i * 1000), F: float64(i)}, int64(i*100), sts)
			}
			require.Zero(t, wZeroOff.off)
			require.Greater(t, cap(wZeroOff.buf), 16)
			require.Len(t, wZeroOff.activeSlice(), 17)
			if withST {
				require.Len(t, sts.Floats, 17)
			}
		})
	}

	t.Run("large pooled buf bounds stBuf capacity", func(t *testing.T) {
		sts := &StartTimestamps{}
		w := floatWindow{buf: make([]FPoint, 0, 5000)}
		for i := range 10 {
			w.append(FPoint{T: int64(i * 1000), F: float64(i)}, int64(i*10), sts)
		}
		for step := 10; step < 210; step++ {
			w.drop(1, sts)
			w.append(FPoint{T: int64(step * 1000), F: float64(step)}, int64(step*10), sts)
			require.Len(t, w.activeSlice(), 10)
			require.Len(t, sts.Floats, 10)
			require.Equal(t, int64((step-9)*1000), w.activeSlice()[0].T)
			require.Equal(t, int64((step-9)*10), sts.Floats[0])
			require.Equal(t, int64(step*10), sts.Floats[9])
		}
		require.Equal(t, 5000, cap(w.buf), "large pooled w.buf should compact in place without reallocating")
		require.LessOrEqual(t, cap(w.stBuf), 32, "w.stBuf capacity should stay bounded by active window size")
	})

	t.Run("inconsistent startTimestamps panics between resets", func(t *testing.T) {
		sts := &StartTimestamps{}

		var wNilToNonNil floatWindow
		t.Cleanup(func() { putFPointSlice(wNilToNonNil.buf) })
		wNilToNonNil.append(FPoint{T: 1000, F: 1}, 0, nil)
		require.Panics(t, func() {
			wNilToNonNil.append(FPoint{T: 2000, F: 2}, 500, sts)
		})
		require.Panics(t, func() {
			wNilToNonNil.drop(1, sts)
		})

		var wNonNilToNil floatWindow
		t.Cleanup(func() { putFPointSlice(wNonNilToNil.buf) })
		wNonNilToNil.append(FPoint{T: 1000, F: 1}, 500, sts)
		require.Panics(t, func() {
			wNonNilToNil.append(FPoint{T: 2000, F: 2}, 0, nil)
		})
		require.Panics(t, func() {
			wNonNilToNil.drop(1, nil)
		})

		// Switching nil-ness across reset is safe because both backing slices are cleared.
		wNilToNonNil.reset(sts)
		wNilToNonNil.append(FPoint{T: 3000, F: 3}, 1000, sts)
		wNilToNonNil.append(FPoint{T: 4000, F: 4}, 1000, sts)
		wNilToNonNil.drop(1, sts)
		require.Equal(t, []FPoint{{T: 4000, F: 4}}, wNilToNonNil.activeSlice())
		require.Equal(t, []int64{1000}, sts.Floats)

		wNilToNonNil.reset(nil)
		wNilToNonNil.append(FPoint{T: 5000, F: 5}, 0, nil)
		wNilToNonNil.drop(1, nil)
		require.Empty(t, wNilToNonNil.activeSlice())
	})
}

func TestFloatWinScanAppendEvent(t *testing.T) {
	t.Run("compacts in place when eventOff >= n/4", func(t *testing.T) {
		s := &floatWinScan{eventSeqs: make([]int, 0, 16)}
		for i := range 16 {
			s.appendEvent(i)
		}
		s.eventOff = 4 // n = 12, n/4 = 3 -> compact in place.
		s.appendEvent(16)
		require.Zero(t, s.eventOff)
		require.Equal(t, 16, cap(s.eventSeqs))
		require.Equal(t, []int{4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, s.eventSeqs)
	})

	t.Run("grows to 1.5x when 0 < eventOff < n/4", func(t *testing.T) {
		s := &floatWinScan{eventSeqs: make([]int, 0, 16)}
		for i := range 16 {
			s.appendEvent(i)
		}
		s.eventOff = 2 // n = 14, n/4 = 3 -> grow to 14 + max(7, 16) = 30.
		s.appendEvent(16)
		require.Zero(t, s.eventOff)
		require.Equal(t, 30, cap(s.eventSeqs))
		require.Equal(t, []int{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, s.eventSeqs)
	})

	t.Run("compacts when all prior events evicted (n == 0)", func(t *testing.T) {
		s := &floatWinScan{eventSeqs: make([]int, 0, 16)}
		for i := range 16 {
			s.appendEvent(i)
		}
		s.eventOff = 16
		s.appendEvent(100)
		require.Zero(t, s.eventOff)
		require.Equal(t, 16, cap(s.eventSeqs))
		require.Equal(t, []int{100}, s.eventSeqs)
	})

	t.Run("putWinEventSeqs drops oversized slices", func(t *testing.T) {
		putWinEventSeqs(make([]int, 0, maxWinEventSeqsPoolCap+1))
		got := getWinEventSeqs(16)
		require.LessOrEqual(t, cap(got), maxWinEventSeqsPoolCap)
	})
}

type poolTestSeriesSet struct {
	series   storage.Series
	consumed bool
}

func (s *poolTestSeriesSet) Next() bool {
	if s.consumed {
		return false
	}
	s.consumed = true
	return true
}

func (s *poolTestSeriesSet) At() storage.Series              { return s.series }
func (*poolTestSeriesSet) Err() error                        { return nil }
func (*poolTestSeriesSet) Warnings() annotations.Annotations { return nil }

type poolTestSamples []chunks.Sample

func (s poolTestSamples) Get(i int) chunks.Sample { return s[i] }
func (s poolTestSamples) Len() int                { return len(s) }

type poolTestSample struct {
	t  int64
	f  float64
	fh *histogram.FloatHistogram
}

func (s poolTestSample) T() int64                      { return s.t }
func (poolTestSample) ST() int64                       { return 0 }
func (s poolTestSample) F() float64                    { return s.f }
func (poolTestSample) H() *histogram.Histogram         { return nil }
func (s poolTestSample) FH() *histogram.FloatHistogram { return s.fh }
func (s poolTestSample) Copy() chunks.Sample           { return s }
func (s poolTestSample) Type() chunkenc.ValueType {
	if s.fh != nil {
		return chunkenc.ValFloatHistogram
	}
	return chunkenc.ValFloat
}

func TestPointSlicePools(t *testing.T) {
	// Pin to one OS thread and pause GC so sync.Pool behavior is repeatable;
	// loops account for random pool drops enabled by the race detector.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	const attempts = 64

	drainFPool := func() {
		for fPointPool.Get() != nil {
		}
	}
	drainHPool := func() {
		for hPointPool.Get() != nil {
		}
	}
	drainMatrixHPool := func() {
		for matrixSelectorHPool.Get() != nil {
		}
	}

	t.Run("putFPointSlice drops zero-capacity slices", func(t *testing.T) {
		drainFPool()
		for range attempts {
			putFPointSlice(make([]FPoint, 0))
			got := getFPointSlice(16)
			require.Equal(t, 16, cap(got))
		}
	})

	t.Run("putFPointSlice drops oversized slices", func(t *testing.T) {
		drainFPool()
		for range attempts {
			putFPointSlice(make([]FPoint, 0, maxPointsSlicePoolCap+1))
			got := getFPointSlice(16)
			require.LessOrEqual(t, cap(got), maxPointsSlicePoolCap)
		}
	})

	t.Run("putFPointSlice reuses slices at maxPointsSlicePoolCap", func(t *testing.T) {
		drainFPool()
		reused := false
		for range attempts {
			putFPointSlice(make([]FPoint, 0, maxPointsSlicePoolCap))
			if got := getFPointSlice(16); cap(got) == maxPointsSlicePoolCap {
				reused = true
				break
			}
		}
		require.True(t, reused)
	})

	t.Run("putHPointSlice drops zero-capacity slices", func(t *testing.T) {
		drainHPool()
		for range attempts {
			putHPointSlice(make([]HPoint, 0))
			got := getHPointSlice(16)
			require.Equal(t, 16, cap(got))
		}
	})

	t.Run("putHPointSlice drops oversized slices", func(t *testing.T) {
		drainHPool()
		for range attempts {
			s := make([]HPoint, 1, maxPointsSlicePoolCap+1)
			s[0] = HPoint{T: 1000, H: &histogram.FloatHistogram{Count: 1}}
			putHPointSlice(s)
			require.NotNil(t, s[0].H)
			got := getHPointSlice(16)
			require.LessOrEqual(t, cap(got), maxPointsSlicePoolCap)
		}
	})

	t.Run("putHPointSlice clears histogram pointers on reuse", func(t *testing.T) {
		drainHPool()
		reused := false
		for range attempts {
			s := make([]HPoint, 1, maxPointsSlicePoolCap)
			s[0] = HPoint{T: 1000, H: &histogram.FloatHistogram{Count: 1}}
			putHPointSlice(s)
			if got := getHPointSlice(16); cap(got) == maxPointsSlicePoolCap {
				require.Nil(t, got[:cap(got)][0].H)
				reused = true
				break
			}
		}
		require.True(t, reused)
	})

	t.Run("putHPointSlice clears tail pointers when resliced to zero", func(t *testing.T) {
		drainHPool()
		reused := false
		for range attempts {
			s := make([]HPoint, 4, maxPointsSlicePoolCap)
			for i := range s {
				s[i] = HPoint{T: int64(i+1) * 1000, H: &histogram.FloatHistogram{Count: float64(i + 1)}}
			}
			putHPointSlice(s[:0])
			if got := getHPointSlice(16); cap(got) == maxPointsSlicePoolCap {
				for i, hp := range got[:cap(got)] {
					require.Nil(t, hp.H, "index %d retained histogram pointer", i)
				}
				reused = true
				break
			}
		}
		require.True(t, reused)
	})

	t.Run("putHPointSlice clears tail pointers when resliced to one", func(t *testing.T) {
		drainHPool()
		reused := false
		for range attempts {
			s := make([]HPoint, 4, maxPointsSlicePoolCap)
			for i := range s {
				s[i] = HPoint{T: int64(i+1) * 1000, H: &histogram.FloatHistogram{Count: float64(i + 1)}}
			}
			putHPointSlice(s[:1])
			if got := getHPointSlice(16); cap(got) == maxPointsSlicePoolCap {
				for i, hp := range got[:cap(got)] {
					require.Nil(t, hp.H, "index %d retained histogram pointer", i)
				}
				reused = true
				break
			}
		}
		require.True(t, reused)
	})

	t.Run("putMatrixSelectorHPointSlice drops zero-capacity slices", func(t *testing.T) {
		drainMatrixHPool()
		for range attempts {
			putMatrixSelectorHPointSlice(make([]HPoint, 0))
			got := getMatrixSelectorHPoints()
			require.Equal(t, matrixSelectorSliceSize, cap(got))
		}
	})

	t.Run("putMatrixSelectorHPointSlice drops oversized slices", func(t *testing.T) {
		drainMatrixHPool()
		for range attempts {
			putMatrixSelectorHPointSlice(make([]HPoint, 0, maxPointsSliceSize+1))
			got := getMatrixSelectorHPoints()
			require.LessOrEqual(t, cap(got), maxPointsSliceSize)
		}
	})

	t.Run("putMatrixSelectorHPointSlice preserves reusable histograms within limit", func(t *testing.T) {
		drainMatrixHPool()
		reused := false
		for range attempts {
			h := &histogram.FloatHistogram{Count: 3}
			s := make([]HPoint, 1, maxPointsSliceSize)
			s[0] = HPoint{T: 1000, H: h}
			putMatrixSelectorHPointSlice(s)
			if got := getMatrixSelectorHPoints(); cap(got) == maxPointsSliceSize {
				require.Same(t, h, got[:cap(got)][0].H)
				reused = true
				break
			}
		}
		require.True(t, reused)
	})

	const (
		numPoints     = maxPointsSlicePoolCap + 1000
		numHistWindow = maxPointsSliceSize + 2000
	)
	newQueryable := func(samples []chunks.Sample) storage.Queryable {
		lset := labels.FromStrings("__name__", "metric")
		return &storage.MockQueryable{
			MockQuerier: &storage.MockQuerier{
				SelectMockFunction: func(bool, *storage.SelectHints, ...*labels.Matcher) storage.SeriesSet {
					// Use a copying iterator so matrixSelectorHPool reuses its own
					// FloatHistogram buffers instead of mutating test fixtures.
					return &poolTestSeriesSet{
						series: &storage.SeriesEntry{
							Lset: lset,
							SampleIteratorFn: func(chunkenc.Iterator) chunkenc.Iterator {
								return storage.NewListSeriesIteratorWithCopy(poolTestSamples(samples))
							},
						},
					}
				},
			},
		}
	}
	ng := NewEngine(EngineOpts{
		MaxSamples: 50_000_000,
		Timeout:    time.Minute,
	})
	floatSamples := make([]chunks.Sample, numPoints+1)
	histSamples := make([]chunks.Sample, numPoints+1)
	for i := range numPoints + 1 {
		ts := int64(i) * 1000
		floatSamples[i] = poolTestSample{t: ts, f: float64(i)}
		histSamples[i] = poolTestSample{t: ts, fh: &histogram.FloatHistogram{Count: 1, Sum: float64(i)}}
	}
	start := time.Unix(0, 0)
	end := time.Unix(numPoints, 0)

	t.Run("large subquery does not pollute fPointPool", func(t *testing.T) {
		drainFPool()
		q := newQueryable(floatSamples)
		for range 8 {
			qry, err := ng.NewInstantQuery(t.Context(), q, nil, "count_over_time(metric[5h:1s])", end)
			require.NoError(t, err)
			res := qry.Exec(t.Context())
			require.NoError(t, res.Err)
			vec, err := res.Vector()
			require.NoError(t, err)
			require.Len(t, vec, 1)
			require.Equal(t, float64(numPoints+1), vec[0].F)
			qry.Close()

			for p := fPointPool.Get(); p != nil; p = fPointPool.Get() {
				require.LessOrEqual(t, cap(p), maxPointsSlicePoolCap)
			}
		}
	})

	t.Run("large histogram range query does not pollute hPointPool", func(t *testing.T) {
		drainHPool()
		q := newQueryable(histSamples)
		for range 8 {
			qry, err := ng.NewRangeQuery(t.Context(), q, nil, "metric", start, end, time.Second)
			require.NoError(t, err)
			res := qry.Exec(t.Context())
			require.NoError(t, res.Err)
			mat, err := res.Matrix()
			require.NoError(t, err)
			require.Len(t, mat, 1)
			require.Len(t, mat[0].Histograms, numPoints+1)
			qry.Close()

			for p := hPointPool.Get(); p != nil; p = hPointPool.Get() {
				require.LessOrEqual(t, cap(p), maxPointsSlicePoolCap)
			}
		}
	})

	t.Run("large histogram window does not pollute matrixSelectorHPool", func(t *testing.T) {
		drainMatrixHPool()
		q := newQueryable(histSamples[:numHistWindow+1])
		histEnd := time.Unix(numHistWindow, 0)
		for range 8 {
			qry, err := ng.NewInstantQuery(t.Context(), q, nil, "count_over_time(metric[2h])", histEnd)
			require.NoError(t, err)
			res := qry.Exec(t.Context())
			require.NoError(t, res.Err)
			vec, err := res.Vector()
			require.NoError(t, err)
			require.Len(t, vec, 1)
			require.Equal(t, float64(numHistWindow+1), vec[0].F)
			qry.Close()

			for p := matrixSelectorHPool.Get(); p != nil; p = matrixSelectorHPool.Get() {
				require.LessOrEqual(t, cap(p), maxPointsSliceSize)
			}
		}
	})

	warmSamples := make([]chunks.Sample, 10)
	for i := range warmSamples {
		warmSamples[i] = poolTestSample{
			t:  int64(i+1) * 5000,
			fh: &histogram.FloatHistogram{Count: 1, Sum: float64(i + 1)},
		}
	}
	oneHistSample := []chunks.Sample{
		poolTestSample{t: 60_000, fh: &histogram.FloatHistogram{Count: 1, Sum: 42}},
	}
	staleHistSample := []chunks.Sample{
		poolTestSample{t: 30_000, fh: &histogram.FloatHistogram{Sum: math.Float64frombits(value.StaleNaN)}},
	}
	qWarm := newQueryable(warmSamples)
	qOne := newQueryable(oneHistSample)
	qStale := newQueryable(staleHistSample)
	histQueryEnd := time.Unix(60, 0)

	t.Run("matrixSelector 1-sample Close clears tail pointers in hPointPool", func(t *testing.T) {
		drainMatrixHPool()
		drainHPool()
		sawPooled := false
		for range attempts {
			// Populate matrixSelectorHPool with 10 live FloatHistogram pointers.
			qry1, err := ng.NewInstantQuery(t.Context(), qWarm, nil, "count_over_time(metric[1m])", histQueryEnd)
			require.NoError(t, err)
			res1 := qry1.Exec(t.Context())
			require.NoError(t, res1.Err)
			vec, err := res1.Vector()
			require.NoError(t, err)
			require.Len(t, vec, 1)
			require.Equal(t, float64(10), vec[0].F)
			qry1.Close()

			drainHPool()

			qry2, err := ng.NewInstantQuery(t.Context(), qOne, nil, "metric[1m]", histQueryEnd)
			require.NoError(t, err)
			res2 := qry2.Exec(t.Context())
			require.NoError(t, res2.Err)
			mat, err := res2.Matrix()
			require.NoError(t, err)
			require.Len(t, mat, 1)
			require.Len(t, mat[0].Histograms, 1)
			qry2.Close()

			for p := hPointPool.Get(); p != nil; p = hPointPool.Get() {
				if cap(p) == matrixSelectorSliceSize {
					sawPooled = true
				}
				for i, hp := range p[:cap(p)] {
					require.Nil(t, hp.H, "index %d retained histogram pointer in hPointPool", i)
				}
			}
		}
		require.True(t, sawPooled)
	})

	t.Run("matrixSelector stale histogram clears pointers in hPointPool", func(t *testing.T) {
		drainMatrixHPool()
		drainHPool()
		sawPooled := false
		for range attempts {
			// Populate matrixSelectorHPool with 10 live FloatHistogram pointers.
			qry1, err := ng.NewInstantQuery(t.Context(), qWarm, nil, "count_over_time(metric[1m])", histQueryEnd)
			require.NoError(t, err)
			res1 := qry1.Exec(t.Context())
			require.NoError(t, res1.Err)
			vec, err := res1.Vector()
			require.NoError(t, err)
			require.Len(t, vec, 1)
			require.Equal(t, float64(10), vec[0].F)
			qry1.Close()

			drainHPool()

			qry2, err := ng.NewInstantQuery(t.Context(), qStale, nil, "metric[1m]", histQueryEnd)
			require.NoError(t, err)
			res2 := qry2.Exec(t.Context())
			require.NoError(t, res2.Err)
			mat, err := res2.Matrix()
			require.NoError(t, err)
			require.Empty(t, mat)
			qry2.Close()

			for p := hPointPool.Get(); p != nil; p = hPointPool.Get() {
				if cap(p) == matrixSelectorSliceSize {
					sawPooled = true
				}
				for i, hp := range p[:cap(p)] {
					require.Nil(t, hp.H, "index %d retained histogram pointer in hPointPool", i)
				}
			}
		}
		require.True(t, sawPooled)
	})
}

func BenchmarkLargeSubqueryPoolRetention(b *testing.B) {
	// Size the subquery well past maxPointsSlicePoolCap so unfixed pools hand
	// an oversized backing slice to the next small query.
	const numPoints = maxPointsSlicePoolCap*2 + 1000
	lset := labels.FromStrings("__name__", "metric")
	samples := make([]chunks.Sample, numPoints+1)
	for i := range numPoints + 1 {
		samples[i] = poolTestSample{t: int64(i) * 1000, f: float64(i)}
	}
	q := &storage.MockQueryable{
		MockQuerier: &storage.MockQuerier{
			SelectMockFunction: func(bool, *storage.SelectHints, ...*labels.Matcher) storage.SeriesSet {
				return &poolTestSeriesSet{series: storage.NewListSeries(lset, samples)}
			},
		},
	}
	ng := NewEngine(EngineOpts{
		MaxSamples: 50_000_000,
		Timeout:    time.Minute,
	})
	end := time.Unix(numPoints, 0)

	var maxRetainedCap int
	b.ReportAllocs()
	for b.Loop() {
		for fPointPool.Get() != nil {
		}
		qry, err := ng.NewInstantQuery(b.Context(), q, nil, "count_over_time(metric[10h:1s])", end)
		require.NoError(b, err)
		res := qry.Exec(b.Context())
		require.NoError(b, res.Err)
		qry.Close()

		for p := fPointPool.Get(); p != nil; p = fPointPool.Get() {
			if cap(p) > maxRetainedCap {
				maxRetainedCap = cap(p)
			}
		}
	}
	b.ReportMetric(float64(maxRetainedCap), "max-retained-fpoint-cap")
}
