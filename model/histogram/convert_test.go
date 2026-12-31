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

package histogram

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
)

type sample struct {
	lset labels.Labels
	val  float64
}

func TestConvertNHCBToClassicHistogram(t *testing.T) {
	tests := []struct {
		name      string
		nhcb      any
		labels    labels.Labels
		expectErr bool
		// onlyBucketsErr means that only conversions emitting buckets fail,
		// because only those check the schema and validate the histogram.
		// expected then holds the count and sum that the other conversions
		// emit.
		onlyBucketsErr bool
		expected       []sample
	}{
		{
			name: "valid histogram",
			nhcb: &Histogram{
				CustomValues:    []float64{1, 2, 3},
				PositiveBuckets: []int64{10, 20, 30},
				PositiveSpans: []Span{
					{Offset: 0, Length: 3},
				},
				Count:  100,
				Sum:    100.0,
				Schema: CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "2.0"), val: 40},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "3.0"), val: 100},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 100},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 100},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 100},
			},
		},
		{
			name: "valid floatHistogram",
			nhcb: &FloatHistogram{
				CustomValues:    []float64{1, 2, 3},
				PositiveBuckets: []float64{20.0, 40.0, 60.0}, // 20 -> 60 ->120
				PositiveSpans: []Span{
					{Offset: 0, Length: 3},
				},
				Count:  120.0,
				Sum:    100.0,
				Schema: CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: 20},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "2.0"), val: 60},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "3.0"), val: 120},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 120},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 120},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 100},
			},
		},
		{
			name: "empty histogram",
			nhcb: &Histogram{
				CustomValues:    []float64{},
				PositiveBuckets: []int64{},
				PositiveSpans:   []Span{},
				Count:           0,
				Sum:             0.0,
				Schema:          CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 0},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 0},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 0},
			},
		},
		{
			name: "missing __name__ label",
			nhcb: &Histogram{
				CustomValues:    []float64{1, 2, 3},
				PositiveBuckets: []int64{10, 20, 30},
				Count:           100,
				Sum:             100.0,
				Schema:          CustomBucketsSchema,
			},
			labels:    labels.FromStrings("job", "test_job"),
			expectErr: true,
		},
		{
			name:      "unsupported histogram type",
			nhcb:      nil,
			labels:    labels.FromStrings("__name__", "test_metric"),
			expectErr: true,
		},
		{
			name: "histogram with zero bucket counts",
			nhcb: &Histogram{
				CustomValues:    []float64{1, 2, 3},
				PositiveBuckets: []int64{0, 10, 0},
				PositiveSpans: []Span{
					{Offset: 0, Length: 3},
				},
				Count:  20,
				Sum:    50.0,
				Schema: CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: 0},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "2.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "3.0"), val: 20},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 20},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 20},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 50},
			},
		},
		{
			name: "extra bucket counts than custom values",
			nhcb: &Histogram{
				CustomValues:    []float64{1, 2},
				PositiveBuckets: []int64{10, 20, 30},
				PositiveSpans:   []Span{{Offset: 0, Length: 3}},
				Count:           100,
				Sum:             100.0,
				Schema:          CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "2.0"), val: 40},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 100},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 100},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 100},
			},
		},
		{
			name: "mismatched bucket lengths with less filled bucket count",
			nhcb: &Histogram{
				CustomValues:    []float64{1, 2},
				PositiveBuckets: []int64{10},
				PositiveSpans:   []Span{{Offset: 0, Length: 2}},
				Count:           100,
				Sum:             100.0,
				Schema:          CustomBucketsSchema,
			},
			labels:         labels.FromStrings("__name__", "test_metric"),
			onlyBucketsErr: true,
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 100},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 100},
			},
		},
		{
			name: "single series Histogram",
			nhcb: &Histogram{
				CustomValues:    []float64{1},
				PositiveBuckets: []int64{10},
				PositiveSpans: []Span{
					{Offset: 0, Length: 1},
				},
				Count:  10,
				Sum:    20.0,
				Schema: CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 20},
			},
		},
		{
			name: "multiset label histogram",
			nhcb: &Histogram{
				CustomValues:    []float64{1},
				PositiveBuckets: []int64{10},
				PositiveSpans: []Span{
					{Offset: 0, Length: 1},
				},
				Count:  10,
				Sum:    20.0,
				Schema: CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric", "job", "test_job", "instance", "localhost:9090"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "job", "test_job", "instance", "localhost:9090", "le", "1.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "job", "test_job", "instance", "localhost:9090", "le", "+Inf"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_count", "job", "test_job", "instance", "localhost:9090"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_sum", "job", "test_job", "instance", "localhost:9090"), val: 20},
			},
		},
		{
			name: "exponential histogram",
			nhcb: &FloatHistogram{
				Schema:        1,
				ZeroThreshold: 0.01,
				ZeroCount:     5.5,
				Count:         3493.3,
				Sum:           2349209.324,
				PositiveSpans: []Span{
					{-2, 1},
					{2, 3},
				},
				PositiveBuckets: []float64{1, 3.3, 4.2, 0.1},
				NegativeSpans: []Span{
					{3, 2},
					{3, 2},
				},
				NegativeBuckets: []float64{3.1, 3, 1.234e5, 1000},
			},
			labels:         labels.FromStrings("__name__", "test_metric"),
			onlyBucketsErr: true,
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 3493.3},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 2349209.324},
			},
		},
		{
			name: "sparse histogram",
			nhcb: &Histogram{
				Schema:       CustomBucketsSchema,
				CustomValues: []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
				PositiveSpans: []Span{
					{0, 2},
					{4, 1},
					{1, 2},
				},
				PositiveBuckets: []int64{1, 2, 3, 4, 5}, // 1 -> 3 -> 0 -> 0 -> 0 -> 0 -> 6 -> 0 -> 10 -> 15
				Count:           35,                     // 1 -> 4 -> 4 -> 4 -> 4 -> 4 -> 10 -> 10 -> 20 -> 35
				Sum:             123,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: 1},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "2.0"), val: 4},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "3.0"), val: 4},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "4.0"), val: 4},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "5.0"), val: 4},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "6.0"), val: 4},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "7.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "8.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "9.0"), val: 20},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "10.0"), val: 35},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 35},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 35},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 123},
			},
		},
		{
			name: "sparse float histogram",
			nhcb: &FloatHistogram{
				Schema:       CustomBucketsSchema,
				CustomValues: []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
				PositiveSpans: []Span{
					{0, 2},
					{4, 1},
					{1, 2},
				},
				PositiveBuckets: []float64{1, 2, 3, 4, 5}, // 1 -> 2 -> 0 -> 0 -> 0 -> 0 -> 3 -> 0 -> 4 -> 5
				Count:           15,                       // 1 -> 3 -> 3 -> 3 -> 3 -> 3 -> 6 -> 6 -> 10 -> 15
				Sum:             123,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: 1},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "2.0"), val: 3},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "3.0"), val: 3},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "4.0"), val: 3},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "5.0"), val: 3},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "6.0"), val: 3},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "7.0"), val: 6},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "8.0"), val: 6},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "9.0"), val: 10},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "10.0"), val: 15},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: 15},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: 15},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: 123},
			},
		},
		{
			name: "stale histogram",
			nhcb: &Histogram{
				CustomValues:    []float64{1, 2},
				PositiveBuckets: []int64{2, 1, 1},
				PositiveSpans:   []Span{{Offset: 0, Length: 3}},
				Count:           9,
				Sum:             math.Float64frombits(value.StaleNaN),
				Schema:          CustomBucketsSchema,
			},
			labels: labels.FromStrings("__name__", "test_metric"),
			expected: []sample{
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "1.0"), val: math.Float64frombits(value.StaleNaN)},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "2.0"), val: math.Float64frombits(value.StaleNaN)},
				{lset: labels.FromStrings("__name__", "test_metric_bucket", "le", "+Inf"), val: math.Float64frombits(value.StaleNaN)},
				{lset: labels.FromStrings("__name__", "test_metric_count"), val: math.Float64frombits(value.StaleNaN)},
				{lset: labels.FromStrings("__name__", "test_metric_sum"), val: math.Float64frombits(value.StaleNaN)},
			},
		},
	}

	labelBuilder := labels.NewBuilder(labels.EmptyLabels())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var emittedSamples []sample
			err := ConvertNHCBToClassic(tt.nhcb, tt.labels, labelBuilder, "", nil, func(lbls labels.Labels, val float64) error {
				emittedSamples = append(emittedSamples, sample{lset: lbls, val: val})
				return nil
			})
			require.Equal(t, tt.expectErr || tt.onlyBucketsErr, err != nil, "unexpected error: %v", err)
			if err == nil {
				require.Len(t, emittedSamples, len(tt.expected))
				for i, expSample := range tt.expected {
					require.True(t, labels.Equal(expSample.lset, emittedSamples[i].lset), "labels mismatch at index %d: expected %v, got %v", i, expSample.lset, emittedSamples[i].lset)
					if value.IsStaleNaN(expSample.val) {
						require.True(t, value.IsStaleNaN(emittedSamples[i].val), "expected stale NaN at index %d", i)
					} else {
						require.Equal(t, expSample.val, emittedSamples[i].val, "value mismatch at index %d", i)
					}
				}

				// A reused buffer must not leak earlier values into skipped buckets.
				buckets, count, sum, err := ClassicBucketCounts(tt.nhcb, slices.Repeat([]float64{42}, 16))
				require.NoError(t, err)
				counts := append(buckets, count, sum)
				require.Len(t, counts, len(emittedSamples))
				for i, s := range emittedSamples {
					if value.IsStaleNaN(s.val) {
						require.True(t, value.IsStaleNaN(counts[i]), "expected stale NaN count at index %d", i)
					} else {
						require.Equal(t, s.val, counts[i], "count mismatch at index %d", i)
					}
				}
			}

			// Restricting the output to one suffix must emit exactly the
			// matching subset of the expected output.
			for _, suffix := range []string{ClassicSuffixBucket, ClassicSuffixCount, ClassicSuffixSum} {
				var got []sample
				err := ConvertNHCBToClassic(tt.nhcb, tt.labels, labelBuilder, suffix, nil, func(lbls labels.Labels, val float64) error {
					got = append(got, sample{lset: lbls, val: val})
					return nil
				})
				expectErr := tt.expectErr || (tt.onlyBucketsErr && suffix == ClassicSuffixBucket)
				require.Equal(t, expectErr, err != nil, "suffix %q: unexpected error: %v", suffix, err)
				if expectErr {
					continue
				}
				want := slices.DeleteFunc(slices.Clone(tt.expected), func(s sample) bool {
					return !strings.HasSuffix(s.lset.Get(model.MetricNameLabel), suffix)
				})
				require.Len(t, got, len(want), "suffix %q", suffix)
				for i := range want {
					require.True(t, labels.Equal(want[i].lset, got[i].lset), "suffix %q: labels mismatch at index %d: expected %v, got %v", suffix, i, want[i].lset, got[i].lset)
					require.Equal(t, math.Float64bits(want[i].val), math.Float64bits(got[i].val), "suffix %q: value mismatch at index %d", suffix, i)
				}
			}
		})
	}
}

// TestConvertNHCBToClassicHistogram_CacheMatchesNoCache verifies that a reused
// ClassicSeriesCache emits the exact same labels and values as the uncached
// path across repeated calls for the same series, across different suffixes,
// and when reused across series that share __name__ but differ in other labels.
func TestConvertNHCBToClassicHistogram_CacheMatchesNoCache(t *testing.T) {
	h := &Histogram{
		CustomValues:    []float64{1, 2, 3},
		PositiveBuckets: []int64{10, 20, 30},
		PositiveSpans:   []Span{{Offset: 0, Length: 3}},
		Count:           100,
		Sum:             100.0,
		Schema:          CustomBucketsSchema,
	}
	lsets := []labels.Labels{
		labels.FromStrings("__name__", "test_metric", "job", "job_a"),
		labels.FromStrings("__name__", "test_metric", "job", "job_a"), // cache hit
		labels.FromStrings("__name__", "test_metric", "job", "job_b"), // same __name__, different label
		labels.FromStrings("__name__", "other_metric", "job", "job_b"),
	}
	suffixes := []string{"", ClassicSuffixBucket, ClassicSuffixCount, ClassicSuffixSum}
	labelBuilder := labels.NewBuilder(labels.EmptyLabels())

	for _, suffix := range suffixes {
		cache := &ClassicSeriesCache{}
		for i, lset := range lsets {
			var without, with []sample
			require.NoError(t, ConvertNHCBToClassic(h, lset, labelBuilder, suffix, nil, func(lbls labels.Labels, val float64) error {
				without = append(without, sample{lset: lbls, val: val})
				return nil
			}))
			require.NoError(t, ConvertNHCBToClassic(h, lset, labelBuilder, suffix, cache, func(lbls labels.Labels, val float64) error {
				with = append(with, sample{lset: lbls, val: val})
				return nil
			}))
			require.Len(t, with, len(without))
			for j := range without {
				require.True(t, labels.Equal(without[j].lset, with[j].lset), "suffix %q step %d: labels mismatch at index %d: expected %v, got %v", suffix, i, j, without[j].lset, with[j].lset)
				require.Equal(t, without[j].val, with[j].val, "suffix %q step %d: value mismatch at index %d", suffix, i, j)
			}
		}
	}
}

// BenchmarkConvertNHCBToClassic simulates the real hot path: the same NHCB
// series converted once per scrape/timestamp over a query range. with_cache
// reuses one ClassicSeriesCache across iterations, as storage/native_histograms_as_classic.go
// does per raw NHCB series; no_cache rebuilds names, le strings and label
// sets from scratch every call, as the code did before caching.
func BenchmarkConvertNHCBToClassic(b *testing.B) {
	const numBuckets = 30
	customValues := make([]float64, numBuckets)
	positiveBuckets := make([]int64, numBuckets)
	wantCount := int64(0)
	for i := range customValues {
		customValues[i] = float64(i+1) * 0.5
		positiveBuckets[i] = 1 // delta per bucket; absolute count in bucket i is i+1.
		wantCount += int64(i + 1)
	}
	h := &Histogram{
		CustomValues:    customValues,
		PositiveBuckets: positiveBuckets,
		PositiveSpans:   []Span{{Offset: 0, Length: uint32(numBuckets)}},
		Count:           uint64(wantCount),
		Sum:             123.45,
		Schema:          CustomBucketsSchema,
	}
	lset := labels.FromStrings("__name__", "bench_request_duration_seconds", "job", "bench", "instance", "localhost:9090")
	noop := func(labels.Labels, float64) error { return nil }

	for _, s := range []struct{ name, suffix string }{
		{"all", ""},
		{"bucket", ClassicSuffixBucket},
		{"count", ClassicSuffixCount},
		{"sum", ClassicSuffixSum},
	} {
		b.Run("no_cache/"+s.name, func(b *testing.B) {
			lsetBuilder := labels.NewBuilder(labels.EmptyLabels())
			b.ReportAllocs()
			for b.Loop() {
				if err := ConvertNHCBToClassic(h, lset, lsetBuilder, s.suffix, nil, noop); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("with_cache/"+s.name, func(b *testing.B) {
			lsetBuilder := labels.NewBuilder(labels.EmptyLabels())
			cache := &ClassicSeriesCache{}
			b.ReportAllocs()
			for b.Loop() {
				if err := ConvertNHCBToClassic(h, lset, lsetBuilder, s.suffix, cache, noop); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestConvertNHCBToClassicIntFloatAgreement checks that an integer NHCB and its
// exact FloatHistogram representation convert to the same classic series, and
// that the +Inf bucket matches the count.
func TestConvertNHCBToClassicIntFloatAgreement(t *testing.T) {
	h := &Histogram{
		Schema:       CustomBucketsSchema,
		CustomValues: []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
		PositiveSpans: []Span{
			{Offset: 0, Length: 2},
			{Offset: 4, Length: 1},
			{Offset: 1, Length: 2},
		},
		PositiveBuckets: []int64{1, 2, 3, 4, 5},
		Count:           35,
		Sum:             123,
	}
	require.NoError(t, h.Validate())

	convert := func(nhcb any) []sample {
		var got []sample
		lb := labels.NewBuilder(labels.EmptyLabels())
		require.NoError(t, ConvertNHCBToClassic(nhcb, labels.FromStrings("__name__", "test_metric"), lb, "", nil,
			func(l labels.Labels, v float64) error {
				got = append(got, sample{lset: l, val: v})
				return nil
			}))
		return got
	}

	fromInt := convert(h)
	fromFloat := convert(h.ToFloat(nil))

	require.Len(t, fromInt, len(fromFloat))
	for i := range fromInt {
		require.True(t, labels.Equal(fromInt[i].lset, fromFloat[i].lset), "labels mismatch at index %d", i)
		require.Equal(t, fromFloat[i].val, fromInt[i].val, "value mismatch at index %d for %s", i, fromInt[i].lset)
	}

	// In a classic histogram the +Inf bucket holds every observation.
	var infBucket, count float64
	for _, s := range fromInt {
		switch s.lset.Get(model.MetricNameLabel) {
		case "test_metric_bucket":
			if s.lset.Get(model.BucketLabel) == "+Inf" {
				infBucket = s.val
			}
		case "test_metric_count":
			count = s.val
		}
	}
	require.Equal(t, count, infBucket)
}

func TestClassicBucketCountsIntegerPrecision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		counts []int64 // Absolute counts, including empty buckets and +Inf.
	}{
		{"empty", []int64{0, 0, 0}},
		{"small", []int64{0, 10, 0, 1, 0}},
		{"below_float_precision", []int64{1<<53 - 1, 1, 1, 1, 0}},
		{"at_float_precision", []int64{1 << 53, 1, 0, 1, 0}},
		{"above_float_precision", []int64{1<<53 + 1, 1, 1, 0}},
		{"max_int64_total", []int64{math.MaxInt64 - 2047, 1024, 1023, 0}},
		{"above_int64_total", []int64{math.MaxInt64 - 2047, 1024, 1024, 0}},
		{"below_uint64_limit", []int64{math.MaxInt64 - 2047, 0, 1024, 1023, math.MaxInt64, 0}},
		{"max_uint64_total", []int64{math.MaxInt64 - 2047, 0, 1024, 1024, math.MaxInt64, 0}},
	} {
		for _, layout := range []string{"dense", "sparse"} {
			t.Run(tc.name+"/"+layout, func(t *testing.T) {
				h := &Histogram{
					Schema:        CustomBucketsSchema,
					Sum:           123,
					PositiveSpans: []Span{{Length: uint32(len(tc.counts))}},
				}
				fh := &FloatHistogram{
					Schema:        CustomBucketsSchema,
					Sum:           h.Sum,
					PositiveSpans: []Span{{Length: uint32(len(tc.counts))}},
				}
				var prev int64
				var floatPrefix float64
				var wantInteger, wantFloat []float64
				for i, n := range tc.counts {
					h.PositiveBuckets = append(h.PositiveBuckets, n-prev)
					prev = n
					h.Count += uint64(n)
					fh.PositiveBuckets = append(fh.PositiveBuckets, float64(n))
					// Sum the original counts exactly, then round each prefix once.
					wantInteger = append(wantInteger, float64(h.Count))
					// Float histograms retain their floating-point summation order.
					floatPrefix += float64(n)
					wantFloat = append(wantFloat, floatPrefix)
					if i < len(tc.counts)-1 {
						h.CustomValues = append(h.CustomValues, float64(i+1))
					}
				}
				fh.Count = float64(h.Count)
				fh.CustomValues = h.CustomValues
				if layout == "sparse" {
					h.Compact(0)
					fh.Compact(0)
				}
				require.NoError(t, h.Validate())
				require.NoError(t, fh.Validate())

				for _, hist := range []struct {
					name string
					nhcb any
					want []float64
				}{
					{"integer", h, wantInteger},
					{"float", fh, wantFloat},
				} {
					t.Run(hist.name, func(t *testing.T) {
						buf := slices.Repeat([]float64{42}, len(tc.counts)+1)
						buckets, count, sum, err := ClassicBucketCounts(hist.nhcb, buf)
						require.NoError(t, err)
						require.Equal(t, hist.want, buckets, "cumulative bucket counts")
						require.Equal(t, float64(h.Count), count)
						require.Equal(t, h.Sum, sum)
					})
				}
			})
		}
	}
}
