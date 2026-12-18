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
// Provenance-includes-location: https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/247a9f996e09a83cdc25addf70c05e42b8b30186/pkg/translator/prometheusremotewrite/histograms_test.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: Copyright The OpenTelemetry Authors.

package prometheusremotewrite

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/otlptranslator"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/teststorage"
)

type expectedBucketLayout struct {
	wantSpans  []histogram.Span
	wantDeltas []int64
}

func TestConvertBucketsLayout(t *testing.T) {
	tests := []struct {
		name       string
		buckets    func() pmetric.ExponentialHistogramDataPointBuckets
		wantLayout map[int32]expectedBucketLayout
	}{
		{
			name: "zero offset",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(0)
				b.BucketCounts().FromRaw([]uint64{4, 3, 2, 1})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 4,
						},
					},
					wantDeltas: []int64{4, -1, -1, -1},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 2,
						},
					},
					// 4+3, 2+1 = 7, 3 =delta= 7, -4
					wantDeltas: []int64{7, -4},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 1,
						},
					},
					// 4+3+2+1 = 10 =delta= 10
					wantDeltas: []int64{10},
				},
			},
		},
		{
			name: "offset 1",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(1)
				b.BucketCounts().FromRaw([]uint64{4, 3, 2, 1})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: 2,
							Length: 4,
						},
					},
					wantDeltas: []int64{4, -1, -1, -1},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 3,
						},
					},
					wantDeltas: []int64{4, 1, -4}, // 0+4, 3+2, 1+0 = 4, 5, 1
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 2,
						},
					},
					wantDeltas: []int64{9, -8}, // 0+4+3+2, 1+0+0+0 = 9, 1
				},
			},
		},
		{
			name: "positive offset",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(4)
				b.BucketCounts().FromRaw([]uint64{4, 2, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: 5,
							Length: 4,
						},
						{
							Offset: 12,
							Length: 1,
						},
					},
					wantDeltas: []int64{4, -2, -2, 2, -1},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 3,
							Length: 2,
						},
						{
							Offset: 6,
							Length: 1,
						},
					},
					// Downscale:
					// 4+2, 0+2, 0+0, 0+0, 0+0, 0+0, 0+0, 0+0, 1+0 = 6, 2, 0, 0, 0, 0, 0, 0, 1
					wantDeltas: []int64{6, -4, -1},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 2,
							Length: 1,
						},
						{
							Offset: 3,
							Length: 1,
						},
					},
					// Downscale:
					// 4+2+0+2, 0+0+0+0, 0+0+0+0, 0+0+0+0, 1+0+0+0 = 8, 0, 0, 0, 1
					// Check from scaling from previous: 6+2, 0+0, 0+0, 0+0, 1+0 = 8, 0, 0, 0, 1
					wantDeltas: []int64{8, -7},
				},
			},
		},
		{
			name: "scaledown merges spans",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(4)
				b.BucketCounts().FromRaw([]uint64{4, 2, 0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 1})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: 5,
							Length: 4,
						},
						{
							Offset: 8,
							Length: 1,
						},
					},
					wantDeltas: []int64{4, -2, -2, 2, -1},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 3,
							Length: 2,
						},
						{
							Offset: 4,
							Length: 1,
						},
					},
					// Downscale:
					// 4+2, 0+2, 0+0, 0+0, 0+0, 0+0, 1+0 = 6, 2, 0, 0, 0, 0, 1
					wantDeltas: []int64{6, -4, -1},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 2,
							Length: 4,
						},
					},
					// Downscale:
					// 4+2+0+2, 0+0+0+0, 0+0+0+0, 1+0+0+0 = 8, 0, 0, 1
					// Check from scaling from previous: 6+2, 0+0, 0+0, 1+0 = 8, 0, 0, 1
					wantDeltas: []int64{8, -8, 0, 1},
				},
			},
		},
		{
			name: "negative offset",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(-2)
				b.BucketCounts().FromRaw([]uint64{3, 1, 0, 0, 0, 1})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: -1,
							Length: 2,
						},
						{
							Offset: 3,
							Length: 1,
						},
					},
					wantDeltas: []int64{3, -2, 0},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 0,
							Length: 3,
						},
					},
					// Downscale:
					// 3+1, 0+0, 0+1 = 4, 0, 1
					wantDeltas: []int64{4, -4, 1},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 0,
							Length: 2,
						},
					},
					// Downscale:
					// 0+0+3+1, 0+0+0+0 = 4, 1
					wantDeltas: []int64{4, -3},
				},
			},
		},
		{
			name: "buckets with gaps of size 1",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(-2)
				b.BucketCounts().FromRaw([]uint64{3, 1, 0, 1, 0, 1})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: -1,
							Length: 6,
						},
					},
					wantDeltas: []int64{3, -2, -1, 1, -1, 1},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 0,
							Length: 3,
						},
					},
					// Downscale:
					// 3+1, 0+1, 0+1 = 4, 1, 1
					wantDeltas: []int64{4, -3, 0},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 0,
							Length: 2,
						},
					},
					// Downscale:
					// 0+0+3+1, 0+1+0+1 = 4, 2
					wantDeltas: []int64{4, -2},
				},
			},
		},
		{
			name: "buckets with gaps of size 2",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(-2)
				b.BucketCounts().FromRaw([]uint64{3, 0, 0, 1, 0, 0, 1})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: -1,
							Length: 7,
						},
					},
					wantDeltas: []int64{3, -3, 0, 1, -1, 0, 1},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 0,
							Length: 4,
						},
					},
					// Downscale:
					// 3+0, 0+1, 0+0, 0+1 = 3, 1, 0, 1
					wantDeltas: []int64{3, -2, -1, 1},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 0,
							Length: 3,
						},
					},
					// Downscale:
					// 0+0+3+0, 0+1+0+0, 1+0+0+0 = 3, 1, 1
					wantDeltas: []int64{3, -2, 0},
				},
			},
		},
		{
			name: "empty bucket before merged buckets",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(0)
				b.BucketCounts().FromRaw([]uint64{0, 0, 5, 3})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 4,
						},
					},
					wantDeltas: []int64{0, 0, 5, -2},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 2,
						},
					},
					// Downscale:
					// 0+0, 5+3 = 0, 8
					wantDeltas: []int64{0, 8},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 1,
						},
					},
					// Downscale:
					// 0+0+5+3 = 8
					wantDeltas: []int64{8},
				},
			},
		},
		{
			name: "empty bucket between merged buckets",
			buckets: func() pmetric.ExponentialHistogramDataPointBuckets {
				b := pmetric.NewExponentialHistogramDataPointBuckets()
				b.SetOffset(0)
				b.BucketCounts().FromRaw([]uint64{1, 0, 0, 0, 5, 3})
				return b
			},
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 1,
						},
						{
							Offset: 3,
							Length: 2,
						},
					},
					wantDeltas: []int64{1, 4, -2},
				},
				1: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 3,
						},
					},
					// Downscale:
					// 1+0, 0+0, 5+3 = 1, 0, 8
					wantDeltas: []int64{1, -1, 8},
				},
				2: {
					wantSpans: []histogram.Span{
						{
							Offset: 1,
							Length: 2,
						},
					},
					// Downscale:
					// 1+0+0+0, 5+3+0+0 = 1, 8
					wantDeltas: []int64{1, 7},
				},
			},
		},
		{
			name:    "zero buckets",
			buckets: pmetric.NewExponentialHistogramDataPointBuckets,
			wantLayout: map[int32]expectedBucketLayout{
				0: {
					wantSpans:  nil,
					wantDeltas: nil,
				},
				1: {
					wantSpans:  nil,
					wantDeltas: nil,
				},
				2: {
					wantSpans:  nil,
					wantDeltas: nil,
				},
			},
		},
	}
	for _, tt := range tests {
		for scaleDown, wantLayout := range tt.wantLayout {
			t.Run(fmt.Sprintf("%s-scaleby-%d", tt.name, scaleDown), func(t *testing.T) {
				gotSpans, gotDeltas := convertBucketsLayout(tt.buckets().BucketCounts().AsRaw(), tt.buckets().Offset(), scaleDown, true)
				require.Equal(t, wantLayout.wantSpans, gotSpans)
				require.Equal(t, wantLayout.wantDeltas, gotDeltas)
			})
		}
	}
}

func BenchmarkConvertBucketLayout(b *testing.B) {
	scenarios := []struct {
		gap int
	}{
		{gap: 0},
		{gap: 1},
		{gap: 2},
		{gap: 3},
	}

	for _, scenario := range scenarios {
		buckets := pmetric.NewExponentialHistogramDataPointBuckets()
		buckets.SetOffset(0)
		for i := range 1000 {
			if i%(scenario.gap+1) == 0 {
				buckets.BucketCounts().Append(10)
			} else {
				buckets.BucketCounts().Append(0)
			}
		}
		b.Run(fmt.Sprintf("gap %d", scenario.gap), func(b *testing.B) {
			for b.Loop() {
				convertBucketsLayout(buckets.BucketCounts().AsRaw(), buckets.Offset(), 0, true)
			}
		})
	}
}

func TestExponentialToNativeHistogram(t *testing.T) {
	tests := []struct {
		name            string
		exponentialHist func() pmetric.ExponentialHistogramDataPoint
		wantNativeHist  func() *histogram.Histogram
		wantErrMessage  string
	}{
		{
			name: "convert exp. to native histogram",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(4)
				pt.SetSum(10.1)
				pt.SetScale(1)
				pt.SetZeroCount(1)

				pt.Positive().BucketCounts().FromRaw([]uint64{1, 1})
				pt.Positive().SetOffset(1)

				pt.Negative().BucketCounts().FromRaw([]uint64{1, 1})
				pt.Negative().SetOffset(1)

				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           4,
					Sum:             10.1,
					Schema:          1,
					ZeroThreshold:   0,
					ZeroCount:       1,
					NegativeSpans:   []histogram.Span{{Offset: 2, Length: 2}},
					NegativeBuckets: []int64{1, 0},
					PositiveSpans:   []histogram.Span{{Offset: 2, Length: 2}},
					PositiveBuckets: []int64{1, 0},
				}
			},
		},
		{
			name: "convert exp. to native histogram with buckets below 1e-128 and unset zero_threshold",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(2)
				pt.SetSum(0)
				pt.SetScale(0)

				// Bucket (2^-430, 2^-429] is entirely below 1e-128.
				pt.Positive().BucketCounts().FromRaw([]uint64{1})
				pt.Positive().SetOffset(-430)

				pt.Negative().BucketCounts().FromRaw([]uint64{1})
				pt.Negative().SetOffset(-430)

				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           2,
					Sum:             0,
					Schema:          0,
					ZeroThreshold:   0,
					ZeroCount:       0,
					NegativeSpans:   []histogram.Span{{Offset: -429, Length: 1}},
					NegativeBuckets: []int64{1},
					PositiveSpans:   []histogram.Span{{Offset: -429, Length: 1}},
					PositiveBuckets: []int64{1},
				}
			},
		},
		{
			name: "convert exp. to native histogram with zero_threshold set",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(2)
				pt.SetSum(3)
				pt.SetScale(0)
				pt.SetZeroThreshold(0.5)

				pt.Positive().BucketCounts().FromRaw([]uint64{2})
				pt.Positive().SetOffset(0)

				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           2,
					Sum:             3,
					Schema:          0,
					ZeroThreshold:   0.5,
					ZeroCount:       0,
					PositiveSpans:   []histogram.Span{{Offset: 1, Length: 1}},
					PositiveBuckets: []int64{2},
				}
			},
		},
		{
			name: "convert exp. to native histogram with no sum",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))

				pt.SetCount(4)
				pt.SetScale(1)
				pt.SetZeroCount(1)

				pt.Positive().BucketCounts().FromRaw([]uint64{1, 1})
				pt.Positive().SetOffset(1)

				pt.Negative().BucketCounts().FromRaw([]uint64{1, 1})
				pt.Negative().SetOffset(1)

				return pt
			},
			wantErrMessage: "cannot convert exponential to native histogram: sum is not set",
		},
		{
			name: "convert exp. to native histogram with NoRecordedValue keeps no buckets",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetScale(1)
				pt.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				pt.Positive().BucketCounts().FromRaw([]uint64{1, 2})
				pt.Positive().SetOffset(1)
				pt.Negative().BucketCounts().FromRaw([]uint64{3})
				pt.Negative().SetOffset(1)
				pt.SetZeroCount(4)
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:  0,
					Sum:    math.Float64frombits(value.StaleNaN),
					Schema: 1,
				}
			},
		},
		{
			name: "convert exp. to native histogram with no sum and NoRecordedValue",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetScale(1)
				pt.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:  0,
					Sum:    math.Float64frombits(value.StaleNaN),
					Schema: 1,
				}
			},
		},
		{
			name: "invalid negative scale",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetScale(-10)
				return pt
			},
			wantErrMessage: "cannot convert exponential to native histogram." +
				" Scale must be >= -4, was -10",
		},
		{
			name: "no downscaling at scale 8",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(6)
				pt.SetSum(10.1)
				pt.SetScale(8)
				pt.SetZeroCount(1)

				pt.Positive().BucketCounts().FromRaw([]uint64{1, 1, 1})
				pt.Positive().SetOffset(1)

				pt.Negative().BucketCounts().FromRaw([]uint64{1, 1, 1})
				pt.Negative().SetOffset(2)
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           6,
					Sum:             10.1,
					Schema:          8,
					ZeroThreshold:   0,
					ZeroCount:       1,
					PositiveSpans:   []histogram.Span{{Offset: 2, Length: 3}},
					PositiveBuckets: []int64{1, 0, 0}, // 1, 1, 1
					NegativeSpans:   []histogram.Span{{Offset: 3, Length: 3}},
					NegativeBuckets: []int64{1, 0, 0}, // 1, 1, 1
				}
			},
		},
		{
			name: "downsample if scale is more than 8",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(6)
				pt.SetSum(10.1)
				pt.SetScale(9)
				pt.SetZeroCount(1)

				pt.Positive().BucketCounts().FromRaw([]uint64{1, 1, 1})
				pt.Positive().SetOffset(1)

				pt.Negative().BucketCounts().FromRaw([]uint64{1, 1, 1})
				pt.Negative().SetOffset(2)
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           6,
					Sum:             10.1,
					Schema:          8,
					ZeroThreshold:   0,
					ZeroCount:       1,
					PositiveSpans:   []histogram.Span{{Offset: 1, Length: 2}},
					PositiveBuckets: []int64{1, 1}, // 0+1, 1+1 = 1, 2
					NegativeSpans:   []histogram.Span{{Offset: 2, Length: 2}},
					NegativeBuckets: []int64{2, -1}, // 1+1, 1+0 = 2, 1
				}
			},
		},
		{
			name: "downsample with empty buckets before merged buckets",
			exponentialHist: func() pmetric.ExponentialHistogramDataPoint {
				pt := pmetric.NewExponentialHistogramDataPoint()
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(17)
				pt.SetSum(10.1)
				pt.SetScale(9)
				pt.SetZeroCount(1)

				pt.Positive().BucketCounts().FromRaw([]uint64{0, 0, 5, 3})
				pt.Positive().SetOffset(0)

				pt.Negative().BucketCounts().FromRaw([]uint64{1, 0, 0, 0, 5, 3})
				pt.Negative().SetOffset(0)
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           17,
					Sum:             10.1,
					Schema:          8,
					ZeroThreshold:   0,
					ZeroCount:       1,
					PositiveSpans:   []histogram.Span{{Offset: 1, Length: 2}},
					PositiveBuckets: []int64{0, 8}, // 0+0, 5+3 = 0, 8
					NegativeSpans:   []histogram.Span{{Offset: 1, Length: 3}},
					NegativeBuckets: []int64{1, -1, 8}, // 1+0, 0+0, 5+3 = 1, 0, 8
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pt := tt.exponentialHist()
			if !pt.Flags().NoRecordedValue() {
				validateExponentialHistogramCount(t, pt) // Sanity check.
			}
			got, annots, err := exponentialToNativeHistogram(pt, pmetric.AggregationTemporalityCumulative)
			if tt.wantErrMessage != "" {
				require.ErrorContains(t, err, tt.wantErrMessage)
				require.Nil(t, got)
				require.Empty(t, annots)
				return
			}

			require.NoError(t, err)
			require.Empty(t, annots)
			want := tt.wantNativeHist()
			if pt.Flags().NoRecordedValue() {
				require.True(t, value.IsStaleNaN(got.Sum))
				require.True(t, want.Equals(got))
				require.Equal(t, want.CounterResetHint, got.CounterResetHint)
				return
			}
			require.Equal(t, want, got)
			validateNativeHistogramCount(t, got)
			validateNoZeroBucketOverlap(t, got)
		})
	}
}

func validateHistogramCount(t *testing.T, h pmetric.HistogramDataPoint) {
	actualCount := uint64(0)
	for _, bucket := range h.BucketCounts().AsRaw() {
		actualCount += bucket
	}
	require.Equal(t, h.Count(), actualCount, "histogram count mismatch")
}

func validateExponentialHistogramCount(t *testing.T, h pmetric.ExponentialHistogramDataPoint) {
	actualCount := uint64(0)
	for _, bucket := range h.Positive().BucketCounts().AsRaw() {
		actualCount += bucket
	}
	for _, bucket := range h.Negative().BucketCounts().AsRaw() {
		actualCount += bucket
	}
	require.Equal(t, h.Count(), actualCount, "exponential histogram count mismatch")
}

func validateNativeHistogramCount(t *testing.T, h *histogram.Histogram) {
	want := h.Count
	var (
		actualCount uint64
		prevBucket  int64
	)
	for _, delta := range h.PositiveBuckets {
		prevBucket += delta
		actualCount += uint64(prevBucket)
	}
	prevBucket = 0
	for _, delta := range h.NegativeBuckets {
		prevBucket += delta
		actualCount += uint64(prevBucket)
	}
	require.Equal(t, want, actualCount, "native histogram count mismatch")
}

// validateNoZeroBucketOverlap checks that no populated bucket overlaps the zero bucket.
func validateNoZeroBucketOverlap(t *testing.T, h *histogram.Histogram) {
	for it := h.PositiveBucketIterator(); it.Next(); {
		b := it.At()
		require.GreaterOrEqualf(t, b.Lower, h.ZeroThreshold, "positive bucket %s overlaps the zero bucket with threshold %g", b.String(), h.ZeroThreshold)
	}
	for it := h.NegativeBucketIterator(); it.Next(); {
		b := it.At()
		require.LessOrEqualf(t, b.Upper, -h.ZeroThreshold, "negative bucket %s overlaps the zero bucket with threshold %g", b.String(), h.ZeroThreshold)
	}
}

func TestPrometheusConverter_addExponentialHistogramDataPoints(t *testing.T) {
	scopeAttrs := pcommon.NewMap()
	scopeAttrs.FromRaw(map[string]any{
		"attr1": "value1",
		"attr2": "value2",
	})
	defaultScope := scope{
		name:       "test-scope",
		version:    "1.0.0",
		schemaURL:  "https://schema.com",
		attributes: scopeAttrs,
	}
	tests := []struct {
		name               string
		metric             func() pmetric.Metric
		scope              scope
		promoteScope       bool
		wantSeries         func() []sample
		wantWarnings       []string
		wantWarningCatCnts map[WarningCategory]int
	}{
		{
			name: "histogram data points with same labels and without scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.ExponentialHistogram().DataPoints().AppendEmpty()
				pt.SetCount(7)
				pt.SetSum(0)
				pt.SetScale(1)
				pt.Positive().SetOffset(-1)
				pt.Positive().BucketCounts().FromRaw([]uint64{4, 2})
				pt.Exemplars().AppendEmpty().SetDoubleValue(1)
				pt.Attributes().PutStr("attr", "test_attr")

				pt = metric.ExponentialHistogram().DataPoints().AppendEmpty()
				pt.SetCount(4)
				pt.SetSum(0)
				pt.SetScale(1)
				pt.Positive().SetOffset(-1)
				pt.Positive().BucketCounts().FromRaw([]uint64{4, 2, 1})
				pt.Exemplars().AppendEmpty().SetDoubleValue(2)
				pt.Attributes().PutStr("attr", "test_attr")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist",
					"attr", "test_attr",
				)
				return []sample{
					{
						MF: "test_hist",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           7,
							Schema:          1,
							ZeroThreshold:   0,
							ZeroCount:       0,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
							PositiveBuckets: []int64{4, -2},
						},
						ES: []exemplar.Exemplar{{Value: 1}},
					},
					{
						MF: "test_hist",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           4,
							Schema:          1,
							ZeroThreshold:   0,
							ZeroCount:       0,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{4, -2, -1},
						},
						ES: []exemplar.Exemplar{{Value: 2}},
					},
				}
			},
		},
		{
			name: "histogram data point with exemplars out of timestamp order",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.ExponentialHistogram().DataPoints().AppendEmpty()
				pt.SetCount(7)
				pt.SetSum(0)
				pt.SetScale(1)
				pt.Positive().SetOffset(-1)
				pt.Positive().BucketCounts().FromRaw([]uint64{4, 2})
				newer := pt.Exemplars().AppendEmpty()
				newer.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(2000)))
				newer.SetDoubleValue(1)
				older := pt.Exemplars().AppendEmpty()
				older.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(1000)))
				older.SetDoubleValue(2)
				pt.Attributes().PutStr("attr", "test_attr")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist",
					"attr", "test_attr",
				)
				return []sample{
					{
						MF: "test_hist",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           7,
							Schema:          1,
							ZeroThreshold:   0,
							ZeroCount:       0,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
							PositiveBuckets: []int64{4, -2},
						},
						ES: []exemplar.Exemplar{
							{Value: 2, Ts: 1000, HasTs: true},
							{Value: 1, Ts: 2000, HasTs: true},
						},
					},
				}
			},
		},
		{
			name: "histogram data points with same labels",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.ExponentialHistogram().DataPoints().AppendEmpty()
				pt.SetCount(7)
				pt.SetSum(0)
				pt.SetScale(1)
				pt.Positive().SetOffset(-1)
				pt.Positive().BucketCounts().FromRaw([]uint64{4, 2})
				pt.Exemplars().AppendEmpty().SetDoubleValue(1)
				pt.Attributes().PutStr("attr", "test_attr")

				pt = metric.ExponentialHistogram().DataPoints().AppendEmpty()
				pt.SetCount(4)
				pt.SetSum(0)
				pt.SetScale(1)
				pt.Positive().SetOffset(-1)
				pt.Positive().BucketCounts().FromRaw([]uint64{4, 2, 1})
				pt.Exemplars().AppendEmpty().SetDoubleValue(2)
				pt.Attributes().PutStr("attr", "test_attr")

				return metric
			},
			scope:        defaultScope,
			promoteScope: true,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist",
					"attr", "test_attr",
					"otel_scope_name", defaultScope.name,
					"otel_scope_schema_url", defaultScope.schemaURL,
					"otel_scope_version", defaultScope.version,
					"otel_scope_attr1", "value1",
					"otel_scope_attr2", "value2",
				)
				return []sample{
					{
						MF: "test_hist",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           7,
							Schema:          1,
							ZeroThreshold:   0,
							ZeroCount:       0,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
							PositiveBuckets: []int64{4, -2},
						},
						ES: []exemplar.Exemplar{{Value: 1}},
					},
					{
						MF: "test_hist",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           4,
							Schema:          1,
							ZeroThreshold:   0,
							ZeroCount:       0,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{4, -2, -1},
						},
						ES: []exemplar.Exemplar{{Value: 2}},
					},
				}
			},
		},
		{
			name: "histogram data points with different labels and without scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.ExponentialHistogram().DataPoints().AppendEmpty()
				pt.SetCount(7)
				pt.SetSum(0)
				pt.SetScale(1)
				pt.Positive().SetOffset(-1)
				pt.Positive().BucketCounts().FromRaw([]uint64{4, 2})
				pt.Exemplars().AppendEmpty().SetDoubleValue(1)
				pt.Attributes().PutStr("attr", "test_attr")

				pt = metric.ExponentialHistogram().DataPoints().AppendEmpty()
				pt.SetCount(4)
				pt.SetSum(0)
				pt.SetScale(1)
				pt.Negative().SetOffset(-1)
				pt.Negative().BucketCounts().FromRaw([]uint64{4, 2, 1})
				pt.Exemplars().AppendEmpty().SetDoubleValue(2)
				pt.Attributes().PutStr("attr", "test_attr_two")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist",
					"attr", "test_attr",
				)
				labelsAnother := labels.FromStrings(
					model.MetricNameLabel, "test_hist",
					"attr", "test_attr_two",
				)

				return []sample{
					{
						MF: "test_hist",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           7,
							Schema:          1,
							ZeroThreshold:   0,
							ZeroCount:       0,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
							PositiveBuckets: []int64{4, -2},
						},
						ES: []exemplar.Exemplar{{Value: 1}},
					},
					{
						MF: "test_hist",
						L:  labelsAnother,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           4,
							Schema:          1,
							ZeroThreshold:   0,
							ZeroCount:       0,
							NegativeSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							NegativeBuckets: []int64{4, -2, -1},
						},
						ES: []exemplar.Exemplar{{Value: 2}},
					},
				}
			},
		},
		{
			name: "drops data point without sum while keeping valid and stale points",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				dropped := metric.ExponentialHistogram().DataPoints().AppendEmpty()
				dropped.SetCount(6)
				dropped.SetScale(1)
				dropped.Positive().SetOffset(-1)
				dropped.Positive().BucketCounts().FromRaw([]uint64{4, 2})
				dropped.Attributes().PutStr("attr", "missing_sum")

				valid := metric.ExponentialHistogram().DataPoints().AppendEmpty()
				valid.SetCount(4)
				valid.SetSum(3.5)
				valid.SetScale(1)
				valid.Positive().SetOffset(-1)
				valid.Positive().BucketCounts().FromRaw([]uint64{4})
				valid.Attributes().PutStr("attr", "with_sum")

				stale := metric.ExponentialHistogram().DataPoints().AppendEmpty()
				stale.SetScale(1)
				stale.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				stale.Attributes().PutStr("attr", "stale_no_sum")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				return []sample{
					{
						MF: "test_hist",
						L:  labels.FromStrings(model.MetricNameLabel, "test_hist", "attr", "with_sum"),
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           4,
							Sum:             3.5,
							Schema:          1,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
							PositiveBuckets: []int64{4},
						},
					},
					{
						MF: "test_hist",
						L:  labels.FromStrings(model.MetricNameLabel, "test_hist", "attr", "stale_no_sum"),
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:  0,
							Sum:    math.Float64frombits(value.StaleNaN),
							Schema: 1,
						},
					},
				}
			},
			wantWarnings: []string{
				`exponential histogram data point for metric "test_hist" has no sum set and is dropped`,
			},
			wantWarningCatCnts: map[WarningCategory]int{
				WarningCategoryHistogramMissingSum: 1,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metric := tt.metric()

			appTest := teststorage.NewAppendable()
			app := appTest.AppenderV2(t.Context())
			converter := NewPrometheusConverter(app)
			namer := otlptranslator.MetricNamer{
				WithMetricSuffixes: true,
			}
			name, err := namer.Build(TranslatorMetricFromOtelMetric(metric))
			require.NoError(t, err)
			settings := Settings{
				PromoteScopeMetadata: tt.promoteScope,
			}
			resource := pcommon.NewResource()

			// Initialize resource and scope context as FromMetrics would.
			require.NoError(t, converter.setResourceContext(resource, settings))
			require.NoError(t, converter.setScopeContext(tt.scope, settings))

			annots, err := converter.addExponentialHistogramDataPoints(
				context.Background(),
				metric.ExponentialHistogram().DataPoints(),
				settings,
				pmetric.AggregationTemporalityCumulative,
				storage.AOptions{
					MetricFamilyName: name,
				},
			)
			require.NoError(t, err)
			ws, _ := annots.AsStrings("", 0, 0)
			require.ElementsMatch(t, tt.wantWarnings, ws)
			require.Equal(t, tt.wantWarningCatCnts, CountWarningsByCategory(annots))

			require.NoError(t, app.Commit())
			teststorage.RequireEqual(t, tt.wantSeries(), appTest.ResultSamples())
		})
	}
}

func TestConvertExplicitHistogramBucketsToNHCBLayout(t *testing.T) {
	tests := []struct {
		name       string
		buckets    []uint64
		wantLayout expectedBucketLayout
	}{
		{
			name:    "zero offset",
			buckets: []uint64{4, 3, 2, 1},
			wantLayout: expectedBucketLayout{
				wantSpans: []histogram.Span{
					{
						Offset: 0,
						Length: 4,
					},
				},
				wantDeltas: []int64{4, -1, -1, -1},
			},
		},
		{
			name:    "leading empty buckets",
			buckets: []uint64{0, 0, 1, 1, 2, 3},
			wantLayout: expectedBucketLayout{
				wantSpans: []histogram.Span{
					{
						Offset: 2,
						Length: 4,
					},
				},
				wantDeltas: []int64{1, 0, 1, 1},
			},
		},
		{
			name:    "trailing empty buckets",
			buckets: []uint64{0, 0, 1, 1, 2, 3, 0, 0}, // TODO: add tests for 3 trailing buckets
			wantLayout: expectedBucketLayout{
				wantSpans: []histogram.Span{
					{
						Offset: 2,
						Length: 6,
					},
				},
				wantDeltas: []int64{1, 0, 1, 1, -3, 0},
			},
		},
		{
			name:    "bucket gap of 2",
			buckets: []uint64{1, 2, 0, 0, 2},
			wantLayout: expectedBucketLayout{
				wantSpans: []histogram.Span{
					{
						Offset: 0,
						Length: 5,
					},
				},
				wantDeltas: []int64{1, 1, -2, 0, 2},
			},
		},
		{
			name:    "bucket gap > 2",
			buckets: []uint64{1, 2, 0, 0, 0, 2, 4, 4},
			wantLayout: expectedBucketLayout{
				wantSpans: []histogram.Span{
					{
						Offset: 0,
						Length: 2,
					},
					{
						Offset: 3,
						Length: 3,
					},
				},
				wantDeltas: []int64{1, 1, 0, 2, 0},
			},
		},
		{
			name:    "multiple bucket gaps",
			buckets: []uint64{0, 0, 1, 2, 0, 0, 0, 2, 4, 4, 0, 0},
			wantLayout: expectedBucketLayout{
				wantSpans: []histogram.Span{
					{
						Offset: 2,
						Length: 2,
					},
					{
						Offset: 3,
						Length: 5,
					},
				},
				wantDeltas: []int64{1, 1, 0, 2, 0, -4, 0},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buckets := tt.buckets
			offset := getBucketOffset(buckets)
			bucketCounts := buckets[offset:]

			gotSpans, gotDeltas := convertBucketsLayout(bucketCounts, int32(offset), 0, false)
			require.Equal(t, tt.wantLayout.wantSpans, gotSpans)
			require.Equal(t, tt.wantLayout.wantDeltas, gotDeltas)
		})
	}
}

func BenchmarkConvertHistogramBucketsToNHCBLayout(b *testing.B) {
	scenarios := []struct {
		gap int
	}{
		{gap: 0},
		{gap: 1},
		{gap: 2},
		{gap: 3},
	}

	for _, scenario := range scenarios {
		var buckets []uint64
		for i := range 1000 {
			if i%(scenario.gap+1) == 0 {
				buckets = append(buckets, uint64(10))
			} else {
				buckets = append(buckets, uint64(0))
			}
		}
		b.Run(fmt.Sprintf("gap %d", scenario.gap), func(b *testing.B) {
			for b.Loop() {
				offset := getBucketOffset(buckets)
				convertBucketsLayout(buckets, int32(offset), 0, false)
			}
		})
	}
}

func TestHistogramToCustomBucketsHistogram(t *testing.T) {
	tests := []struct {
		name           string
		hist           func() pmetric.HistogramDataPoint
		wantNativeHist func() *histogram.Histogram
		wantErrMessage string
	}{
		{
			name: "convert hist to custom buckets hist",
			hist: func() pmetric.HistogramDataPoint {
				pt := pmetric.NewHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(2)
				pt.SetSum(10.1)

				pt.BucketCounts().FromRaw([]uint64{1, 1})
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           2,
					Sum:             10.1,
					Schema:          -53,
					PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
					PositiveBuckets: []int64{1, 0},
					CustomValues:    []float64{0, 1},
				}
			},
		},
		{
			name: "convert hist to custom buckets hist with zero sum",
			hist: func() pmetric.HistogramDataPoint {
				pt := pmetric.NewHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(4)
				pt.SetSum(0)

				pt.BucketCounts().FromRaw([]uint64{2, 2, 0})
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:           4,
					Sum:             0,
					Schema:          -53,
					PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
					PositiveBuckets: []int64{2, 0, -2},
					CustomValues:    []float64{0, 1},
				}
			},
		},
		{
			name: "convert hist to custom buckets hist with no sum",
			hist: func() pmetric.HistogramDataPoint {
				pt := pmetric.NewHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetCount(4)

				pt.BucketCounts().FromRaw([]uint64{2, 2})
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				return pt
			},
			wantErrMessage: "cannot convert explicit histogram to native histogram with custom buckets: sum is not set",
		},
		{
			name: "convert hist to custom buckets hist with no sum and NoRecordedValue",
			hist: func() pmetric.HistogramDataPoint {
				pt := pmetric.NewHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:  0,
					Sum:    math.Float64frombits(value.StaleNaN),
					Schema: -53,
				}
			},
		},
		{
			name: "convert hist to custom buckets hist with NoRecordedValue and invalid bounds",
			hist: func() pmetric.HistogramDataPoint {
				pt := pmetric.NewHistogramDataPoint()
				pt.SetStartTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(100)))
				pt.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(500)))
				pt.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				// Unrecorded points can carry bounds that are not increasing, which
				// Histogram.Validate() rejects as long as CustomValues is set.
				pt.ExplicitBounds().FromRaw([]float64{1, 0})
				return pt
			},
			wantNativeHist: func() *histogram.Histogram {
				return &histogram.Histogram{
					Count:  0,
					Sum:    math.Float64frombits(value.StaleNaN),
					Schema: -53,
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pt := tt.hist()
			if !pt.Flags().NoRecordedValue() {
				validateHistogramCount(t, pt)
			}
			got, annots, err := explicitHistogramToCustomBucketsHistogram(pt, pmetric.AggregationTemporalityCumulative)
			if tt.wantErrMessage != "" {
				require.ErrorContains(t, err, tt.wantErrMessage)
				require.Nil(t, got)
				require.Empty(t, annots)
				return
			}

			require.NoError(t, err)
			require.Empty(t, annots)
			want := tt.wantNativeHist()
			if pt.Flags().NoRecordedValue() {
				// A stale marker still goes through Histogram.Validate() on ingest.
				require.NoError(t, got.Validate())
				require.True(t, value.IsStaleNaN(got.Sum))
				require.True(t, want.Equals(got))
				require.Equal(t, want.CounterResetHint, got.CounterResetHint)
				return
			}
			require.Equal(t, want, got)
			validateNativeHistogramCount(t, got)
		})
	}
}

func TestPrometheusConverter_addCustomBucketsHistogramDataPoints(t *testing.T) {
	scopeAttrs := pcommon.NewMap()
	scopeAttrs.FromRaw(map[string]any{
		"attr1": "value1",
		"attr2": "value2",
	})
	defaultScope := scope{
		name:       "test-scope",
		version:    "1.0.0",
		schemaURL:  "https://schema.com",
		attributes: scopeAttrs,
	}
	tests := []struct {
		name               string
		metric             func() pmetric.Metric
		scope              scope
		promoteScope       bool
		wantSeries         func() []sample
		wantWarnings       []string
		wantWarningCatCnts map[WarningCategory]int
	}{
		{
			name: "histogram data points with same labels and without scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist_to_nhcb")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetCount(3)
				pt.SetSum(3)
				pt.BucketCounts().FromRaw([]uint64{2, 0, 1})
				pt.ExplicitBounds().FromRaw([]float64{5, 10})
				pt.Exemplars().AppendEmpty().SetDoubleValue(1)
				pt.Attributes().PutStr("attr", "test_attr")

				pt = metric.Histogram().DataPoints().AppendEmpty()
				pt.SetCount(11)
				pt.SetSum(5)
				pt.BucketCounts().FromRaw([]uint64{3, 8, 0})
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				pt.Exemplars().AppendEmpty().SetDoubleValue(2)
				pt.Attributes().PutStr("attr", "test_attr")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist_to_nhcb",
					"attr", "test_attr",
				)
				return []sample{
					{
						MF: "test_hist_to_nhcb",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           3,
							Sum:             3,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{2, -2, 1},
							CustomValues:    []float64{5, 10},
						},
						ES: []exemplar.Exemplar{{Value: 1}},
					},
					{
						MF: "test_hist_to_nhcb",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           11,
							Sum:             5,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{3, 5, -8},
							CustomValues:    []float64{0, 1},
						},
						ES: []exemplar.Exemplar{{Value: 2}},
					},
				}
			},
		},
		{
			name: "histogram data point with exemplars out of timestamp order",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist_to_nhcb")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetCount(3)
				pt.SetSum(3)
				pt.BucketCounts().FromRaw([]uint64{2, 0, 1})
				pt.ExplicitBounds().FromRaw([]float64{5, 10})
				newer := pt.Exemplars().AppendEmpty()
				newer.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(2000)))
				newer.SetDoubleValue(1)
				older := pt.Exemplars().AppendEmpty()
				older.SetTimestamp(pcommon.NewTimestampFromTime(time.UnixMilli(1000)))
				older.SetDoubleValue(12)
				pt.Attributes().PutStr("attr", "test_attr")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist_to_nhcb",
					"attr", "test_attr",
				)
				return []sample{
					{
						MF: "test_hist_to_nhcb",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           3,
							Sum:             3,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{2, -2, 1},
							CustomValues:    []float64{5, 10},
						},
						ES: []exemplar.Exemplar{
							{Value: 12, Ts: 1000, HasTs: true},
							{Value: 1, Ts: 2000, HasTs: true},
						},
					},
				}
			},
		},
		{
			name: "histogram data points with same labels",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist_to_nhcb")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetCount(3)
				pt.SetSum(3)
				pt.BucketCounts().FromRaw([]uint64{2, 0, 1})
				pt.ExplicitBounds().FromRaw([]float64{5, 10})
				pt.Exemplars().AppendEmpty().SetDoubleValue(1)
				pt.Attributes().PutStr("attr", "test_attr")

				pt = metric.Histogram().DataPoints().AppendEmpty()
				pt.SetCount(11)
				pt.SetSum(5)
				pt.BucketCounts().FromRaw([]uint64{3, 8, 0})
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				pt.Exemplars().AppendEmpty().SetDoubleValue(2)
				pt.Attributes().PutStr("attr", "test_attr")

				return metric
			},
			scope:        defaultScope,
			promoteScope: true,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist_to_nhcb",
					"attr", "test_attr",
					"otel_scope_name", defaultScope.name,
					"otel_scope_schema_url", defaultScope.schemaURL,
					"otel_scope_version", defaultScope.version,
					"otel_scope_attr1", "value1",
					"otel_scope_attr2", "value2",
				)
				return []sample{
					{
						MF: "test_hist_to_nhcb",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           3,
							Sum:             3,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{2, -2, 1},
							CustomValues:    []float64{5, 10},
						},
						ES: []exemplar.Exemplar{{Value: 1}},
					},
					{
						MF: "test_hist_to_nhcb",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           11,
							Sum:             5,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{3, 5, -8},
							CustomValues:    []float64{0, 1},
						},
						ES: []exemplar.Exemplar{{Value: 2}},
					},
				}
			},
		},
		{
			name: "histogram data points with different labels and without scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist_to_nhcb")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetCount(6)
				pt.SetSum(3)
				pt.BucketCounts().FromRaw([]uint64{4, 2})
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				pt.Exemplars().AppendEmpty().SetDoubleValue(1)
				pt.Attributes().PutStr("attr", "test_attr")

				pt = metric.Histogram().DataPoints().AppendEmpty()
				pt.SetCount(11)
				pt.SetSum(5)
				pt.BucketCounts().FromRaw([]uint64{3, 8})
				pt.ExplicitBounds().FromRaw([]float64{0, 1})
				pt.Exemplars().AppendEmpty().SetDoubleValue(2)
				pt.Attributes().PutStr("attr", "test_attr_two")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				lbls := labels.FromStrings(
					model.MetricNameLabel, "test_hist_to_nhcb",
					"attr", "test_attr",
				)
				labelsAnother := labels.FromStrings(
					model.MetricNameLabel, "test_hist_to_nhcb",
					"attr", "test_attr_two",
				)

				return []sample{
					{
						MF: "test_hist_to_nhcb",
						L:  lbls,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           6,
							Sum:             3,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
							PositiveBuckets: []int64{4, -2},
							CustomValues:    []float64{0, 1},
						},
						ES: []exemplar.Exemplar{{Value: 1}},
					},
					{
						MF: "test_hist_to_nhcb",
						L:  labelsAnother,
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           11,
							Sum:             5,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
							PositiveBuckets: []int64{3, 5},
							CustomValues:    []float64{0, 1},
						},
						ES: []exemplar.Exemplar{{Value: 2}},
					},
				}
			},
		},
		{
			name: "drops data point without sum while keeping valid and stale points",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist_to_nhcb")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				dropped := metric.Histogram().DataPoints().AppendEmpty()
				dropped.SetCount(3)
				dropped.BucketCounts().FromRaw([]uint64{2, 0, 1})
				dropped.ExplicitBounds().FromRaw([]float64{5, 10})
				dropped.Attributes().PutStr("attr", "missing_sum")

				valid := metric.Histogram().DataPoints().AppendEmpty()
				valid.SetCount(6)
				valid.SetSum(0)
				valid.BucketCounts().FromRaw([]uint64{4, 2, 0})
				valid.ExplicitBounds().FromRaw([]float64{0, 1})
				valid.Attributes().PutStr("attr", "with_sum")

				stale := metric.Histogram().DataPoints().AppendEmpty()
				stale.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				stale.ExplicitBounds().FromRaw([]float64{0, 1})
				stale.Attributes().PutStr("attr", "stale_no_sum")

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			wantSeries: func() []sample {
				return []sample{
					{
						MF: "test_hist_to_nhcb",
						L:  labels.FromStrings(model.MetricNameLabel, "test_hist_to_nhcb", "attr", "with_sum"),
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:           6,
							Sum:             0,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{4, -2, -2},
							CustomValues:    []float64{0, 1},
						},
					},
					{
						MF: "test_hist_to_nhcb",
						L:  labels.FromStrings(model.MetricNameLabel, "test_hist_to_nhcb", "attr", "stale_no_sum"),
						M:  metadata.Metadata{},
						T:  0,
						ST: 0,
						H: &histogram.Histogram{
							Count:  0,
							Sum:    math.Float64frombits(value.StaleNaN),
							Schema: -53,
						},
					},
				}
			},
			wantWarnings: []string{
				`histogram data point for metric "test_hist_to_nhcb" has no sum set and is dropped`,
			},
			wantWarningCatCnts: map[WarningCategory]int{
				WarningCategoryHistogramMissingSum: 1,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metric := tt.metric()

			appTest := teststorage.NewAppendable()
			app := appTest.AppenderV2(t.Context())
			converter := NewPrometheusConverter(app)
			namer := otlptranslator.MetricNamer{
				WithMetricSuffixes: true,
			}
			name, err := namer.Build(TranslatorMetricFromOtelMetric(metric))
			require.NoError(t, err)
			settings := Settings{
				ConvertHistogramsToNHCB: true,
				PromoteScopeMetadata:    tt.promoteScope,
			}
			resource := pcommon.NewResource()

			// Initialize resource and scope context as FromMetrics would.
			require.NoError(t, converter.setResourceContext(resource, settings))
			require.NoError(t, converter.setScopeContext(tt.scope, settings))

			annots, err := converter.addCustomBucketsHistogramDataPoints(
				context.Background(),
				metric.Histogram().DataPoints(),
				settings,
				pmetric.AggregationTemporalityCumulative,
				storage.AOptions{
					MetricFamilyName: name,
				},
			)

			require.NoError(t, err)
			ws, _ := annots.AsStrings("", 0, 0)
			require.ElementsMatch(t, tt.wantWarnings, ws)
			require.Equal(t, tt.wantWarningCatCnts, CountWarningsByCategory(annots))

			require.NoError(t, app.Commit())
			teststorage.RequireEqual(t, tt.wantSeries(), appTest.ResultSamples())
		})
	}
}
