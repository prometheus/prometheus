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

package record

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/tsdb/tombstones"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestRecord_EncodeDecode(t *testing.T) {
	var enc Encoder
	dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())

	series := []RefSeries{
		{
			Ref:    100,
			Labels: labels.FromStrings("abc", "def", "123", "456"),
		}, {
			Ref:    1,
			Labels: labels.FromStrings("abc", "def2", "1234", "4567"),
		}, {
			Ref:    435245,
			Labels: labels.FromStrings("xyz", "def", "foo", "bar"),
		},
	}
	for _, tc := range []struct {
		name   string
		series []RefSeries
	}{
		{name: "empty"},
		{name: "empty_labels", series: []RefSeries{{Ref: 0, Labels: labels.EmptyLabels()}}},
		{name: "multiple", series: series},
		{name: "large_record", series: []RefSeries{{Ref: math.MaxUint64, Labels: labels.FromStrings("name", strings.Repeat("x", 4096))}}},
	} {
		t.Run("series/"+tc.name, func(t *testing.T) {
			for _, prefix := range [][]byte{nil, {0xaa, 0xbb, 0xcc}} {
				for _, extraCapacity := range []int{0, 8192} {
					t.Run(fmt.Sprintf("prefix=%d/capacity=%d", len(prefix), extraCapacity), func(t *testing.T) {
						buf := make([]byte, len(prefix), len(prefix)+extraCapacity)
						copy(buf, prefix)
						calls := 0
						got := enc.SeriesFromFunc(len(tc.series), func(i int) RefSeries {
							require.Equal(t, calls, i, "the function must be called in order")
							calls++
							return tc.series[i]
						}, buf)
						require.Equal(t, len(tc.series), calls)
						want := enc.Series(tc.series, append([]byte(nil), prefix...))
						require.Equal(t, want, got, "both encoders must produce identical WAL bytes")
						decoded, err := dec.Series(got[len(prefix):], nil)
						require.NoError(t, err)
						require.Len(t, decoded, len(tc.series))
						for i, s := range tc.series {
							require.Equal(t, s.Ref, decoded[i].Ref)
							require.True(t, labels.Equal(s.Labels, decoded[i].Labels))
						}
					})
				}
			}
		})
	}

	metadata := []RefMetadata{
		{
			Ref:  100,
			Type: uint8(Counter),
			Unit: "",
			Help: "some magic counter",
		},
		{
			Ref:  1,
			Type: uint8(Counter),
			Unit: "seconds",
			Help: "CPU time counter",
		},
		{
			Ref:  147741,
			Type: uint8(Gauge),
			Unit: "percentage",
			Help: "current memory usage",
		},
	}
	decMetadata, err := dec.Metadata(enc.Metadata(metadata, nil), nil)
	require.NoError(t, err)
	require.Equal(t, metadata, decMetadata)

	// Without ST.
	samples := []RefSample{
		{Ref: 0, T: 12423423, V: 1.2345},
		{Ref: 123, T: -1231, V: -123},
		{Ref: 2, T: 0, V: 99999},
	}
	encoded := enc.Samples(samples, nil)
	require.Equal(t, Samples, dec.Type(encoded))
	decSamples, err := dec.Samples(encoded, nil)
	require.NoError(t, err)
	require.Equal(t, samples, decSamples)

	enc = Encoder{EnableSTStorage: true}
	// Without ST again, but with V1 encoder that enables SamplesV2.
	samples = []RefSample{
		{Ref: 0, T: 12423423, V: 1.2345},
		{Ref: 123, T: -1231, V: -123},
		{Ref: 2, T: 0, V: 99999},
	}
	encoded = enc.Samples(samples, nil)
	require.Equal(t, SamplesV2, dec.Type(encoded))
	decSamples, err = dec.Samples(encoded, nil)
	require.NoError(t, err)
	require.Equal(t, samples, decSamples)

	// With ST.
	samplesWithST := []RefSample{
		{Ref: 0, T: 12423423, ST: 14, V: 1.2345},
		{Ref: 123, T: -1231, ST: 14, V: -123},
		{Ref: 2, T: 0, ST: 14, V: 99999},
	}
	encoded = enc.Samples(samplesWithST, nil)
	require.Equal(t, SamplesV2, dec.Type(encoded))
	decSamples, err = dec.Samples(encoded, nil)
	require.NoError(t, err)
	require.Equal(t, samplesWithST, decSamples)

	// With ST (ST[i] == T[i-1]).
	samplesWithSTDelta := []RefSample{
		{Ref: 0, T: 12423400, ST: 12423300, V: 1.2345},
		{Ref: 123, T: 12423500, ST: 12423400, V: -123},
		{Ref: 2, T: 12423600, ST: 12423500, V: 99999},
	}
	decSamples, err = dec.Samples(enc.Samples(samplesWithSTDelta, nil), nil)
	require.NoError(t, err)
	require.Equal(t, samplesWithSTDelta, decSamples)

	// With ST (ST[i] == ST[i-1]).
	samplesWithConstST := []RefSample{
		{Ref: 0, T: 12423400, ST: 12423300, V: 1.2345},
		{Ref: 123, T: 12423500, ST: 12423300, V: -123},
		{Ref: 2, T: 12423600, ST: 12423300, V: 99999},
	}
	decSamples, err = dec.Samples(enc.Samples(samplesWithConstST, nil), nil)
	require.NoError(t, err)
	require.Equal(t, samplesWithConstST, decSamples)

	t.Run("Samples append", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			recordType Type
			samples    []RefSample
		}{
			{"V1/empty", Samples, nil},
			{"V1/one sample", Samples, []RefSample{{Ref: 1, T: 10, V: 1}}},
			{"V1/two samples", Samples, []RefSample{{Ref: 1, T: 10, V: 1}, {Ref: 2, T: 11, V: 2}}},
			{"V2/empty", SamplesV2, nil},
			{"V2/one sample", SamplesV2, []RefSample{{Ref: 1, T: 10, V: 1}}},
			{"V2/two samples", SamplesV2, []RefSample{{Ref: 1, T: 10, V: 1}, {Ref: 2, T: 11, V: 2}}},
			// Initial ST=5, same ST, absent ST, then ST=4 as a delta to the first.
			{"V2/ST markers", SamplesV2, []RefSample{{Ref: 1, ST: 5, T: 10, V: 1}, {Ref: 2, ST: 5, T: 11, V: 2}, {Ref: 3, T: 12, V: 3}, {Ref: 4, ST: 4, T: 13, V: 4}}},
		} {
			// Small capacities exercise growth; ample capacity isolates V2 initialization.
			for _, dst := range []struct {
				name     string
				prefix   bool
				capacity int
			}{
				{"nil", false, 0},
				{"empty", false, 64},
				{"prefix/cap1", true, 1},
				{"prefix/cap2", true, 2},
				{"prefix/cap64", true, 64},
			} {
				t.Run(tc.name+"/"+dst.name, func(t *testing.T) {
					var destination []RefSample
					if dst.capacity > 0 {
						destination = make([]RefSample, 0, dst.capacity)
					}
					if dst.prefix {
						destination = append(destination, RefSample{Ref: 7, ST: 3, T: 5, V: 2})
					}
					want := slices.Clone(destination)
					enc := Encoder{EnableSTStorage: tc.recordType == SamplesV2}
					wire := enc.Samples(tc.samples, nil)
					require.Equal(t, tc.recordType, dec.Type(wire))
					for range 2 {
						var err error
						destination, err = dec.Samples(wire, destination)
						require.NoError(t, err)
						want = append(want, tc.samples...)
						require.Equal(t, want, destination)
					}
				})
			}
		}
	})

	// Intervals get split up into single entries. So we don't get back exactly
	// what we put in.
	tstones := []tombstones.Stone{
		{Ref: 123, Intervals: tombstones.Intervals{
			{Mint: -1000, Maxt: 1231231},
			{Mint: 5000, Maxt: 0},
		}},
		{Ref: 13, Intervals: tombstones.Intervals{
			{Mint: -1000, Maxt: -11},
			{Mint: 5000, Maxt: 1000},
		}},
	}
	decTstones, err := dec.Tombstones(enc.Tombstones(tstones, nil), nil)
	require.NoError(t, err)
	require.Equal(t, []tombstones.Stone{
		{Ref: 123, Intervals: tombstones.Intervals{{Mint: -1000, Maxt: 1231231}}},
		{Ref: 123, Intervals: tombstones.Intervals{{Mint: 5000, Maxt: 0}}},
		{Ref: 13, Intervals: tombstones.Intervals{{Mint: -1000, Maxt: -11}}},
		{Ref: 13, Intervals: tombstones.Intervals{{Mint: 5000, Maxt: 1000}}},
	}, decTstones)

	exemplars := []RefExemplar{
		{Ref: 0, T: 12423423, V: 1.2345, Labels: labels.FromStrings("trace_id", "qwerty")},
		{Ref: 123, T: -1231, V: -123, Labels: labels.FromStrings("trace_id", "asdf")},
		{Ref: 2, T: 0, V: 99999, Labels: labels.FromStrings("trace_id", "zxcv")},
	}
	decExemplars, err := dec.Exemplars(enc.Exemplars(exemplars, nil), nil)
	require.NoError(t, err)
	testutil.RequireEqual(t, exemplars, decExemplars)

	histograms := []RefHistogramSample{
		{
			Ref: 56,
			T:   1234,
			H: &histogram.Histogram{
				Count:         5,
				ZeroCount:     2,
				ZeroThreshold: 0.001,
				Sum:           18.4 * rand.Float64(),
				Schema:        1,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 1, Length: 2},
				},
				PositiveBuckets: []int64{1, 1, -1, 0},
			},
		},
		{
			Ref: 42,
			T:   5678,
			H: &histogram.Histogram{
				Count:         11,
				ZeroCount:     4,
				ZeroThreshold: 0.001,
				Sum:           35.5,
				Schema:        1,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 2, Length: 2},
				},
				PositiveBuckets: []int64{1, 1, -1, 0},
				NegativeSpans: []histogram.Span{
					{Offset: 0, Length: 1},
					{Offset: 1, Length: 2},
				},
				NegativeBuckets: []int64{1, 2, -1},
			},
		},
		{
			Ref: 67,
			T:   5678,
			H: &histogram.Histogram{
				Count:         8,
				ZeroThreshold: 0.001,
				Sum:           35.5,
				Schema:        -53,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 2, Length: 2},
				},
				PositiveBuckets: []int64{2, -1, 2, 0},
				CustomValues:    []float64{0, 2, 4, 6, 8},
			},
		},
	}

	histSamples, customBucketsHistograms := enc.HistogramSamples(histograms, nil)
	customBucketsHistSamples := enc.CustomBucketsHistogramSamples(customBucketsHistograms, nil)
	decHistograms, err := dec.HistogramSamples(histSamples, nil)
	require.NoError(t, err)
	decCustomBucketsHistograms, err := dec.HistogramSamples(customBucketsHistSamples, nil)
	require.NoError(t, err)
	decHistograms = append(decHistograms, decCustomBucketsHistograms...)
	require.Equal(t, histograms, decHistograms)

	floatHistograms := make([]RefFloatHistogramSample, len(histograms))
	for i, h := range histograms {
		floatHistograms[i] = RefFloatHistogramSample{
			Ref: h.Ref,
			T:   h.T,
			FH:  h.H.ToFloat(nil),
		}
	}
	floatHistSamples, customBucketsFloatHistograms := enc.FloatHistogramSamples(floatHistograms, nil)
	customBucketsFloatHistSamples := enc.CustomBucketsFloatHistogramSamples(customBucketsFloatHistograms, nil)
	decFloatHistograms, err := dec.FloatHistogramSamples(floatHistSamples, nil)
	require.NoError(t, err)
	decCustomBucketsFloatHistograms, err := dec.FloatHistogramSamples(customBucketsFloatHistSamples, nil)
	require.NoError(t, err)
	decFloatHistograms = append(decFloatHistograms, decCustomBucketsFloatHistograms...)
	require.Equal(t, floatHistograms, decFloatHistograms)

	enc = Encoder{EnableSTStorage: true}

	// Gauge integer histograms.
	for i := range histograms {
		histograms[i].H.CounterResetHint = histogram.GaugeType
	}

	gaugeHistSamples, customBucketsGaugeHistograms := enc.HistogramSamples(histograms, nil)
	customBucketsGaugeHistSamples := enc.CustomBucketsHistogramSamples(customBucketsGaugeHistograms, nil)
	decGaugeHistograms, err := dec.HistogramSamples(gaugeHistSamples, nil)
	require.NoError(t, err)
	decCustomBucketsGaugeHistograms, err := dec.HistogramSamples(customBucketsGaugeHistSamples, nil)
	require.NoError(t, err)
	decGaugeHistograms = append(decGaugeHistograms, decCustomBucketsGaugeHistograms...)
	require.Equal(t, histograms, decGaugeHistograms)

	// Gauge float histograms.
	for i := range floatHistograms {
		floatHistograms[i].FH.CounterResetHint = histogram.GaugeType
	}

	gaugeFloatHistSamples, customBucketsGaugeFloatHistograms := enc.FloatHistogramSamples(floatHistograms, nil)
	customBucketsGaugeFloatHistSamples := enc.CustomBucketsFloatHistogramSamples(customBucketsGaugeFloatHistograms, nil)
	decGaugeFloatHistograms, err := dec.FloatHistogramSamples(gaugeFloatHistSamples, nil)
	require.NoError(t, err)
	decCustomBucketsGaugeFloatHistograms, err := dec.FloatHistogramSamples(customBucketsGaugeFloatHistSamples, nil)
	require.NoError(t, err)
	decGaugeFloatHistograms = append(decGaugeFloatHistograms, decCustomBucketsGaugeFloatHistograms...)
	require.Equal(t, floatHistograms, decGaugeFloatHistograms)

	// V2 gauge int-histogram round-trip. V2 does not disentangle regular and custom bucket histograms, so the encoder never returns a slice of leftover items.
	t.Run("V2 gauge int-histogram", func(t *testing.T) {
		enc = Encoder{EnableSTStorage: true}
		gaugeHistsV2 := []RefHistogramSample{
			{Ref: 56, T: 1234, ST: 1000, H: histograms[0].H},
			{Ref: 42, T: 5678, ST: 1000, H: histograms[1].H},
			{Ref: 67, T: 5678, ST: 1000, H: histograms[2].H},
		}
		histSamplesV2, leftOver := enc.HistogramSamples(gaugeHistsV2, nil)
		require.Nil(t, leftOver)
		decHistsV2, err := dec.HistogramSamples(histSamplesV2, nil)
		require.NoError(t, err)
		require.Equal(t, gaugeHistsV2, decHistsV2)
	})

	// V2 gauge float-histogram round-trip.
	t.Run("V2 gauge float-histogram", func(t *testing.T) {
		gaugeHistsV2 := []RefHistogramSample{
			{Ref: 56, T: 1234, ST: 1000, H: histograms[0].H},
			{Ref: 42, T: 5678, ST: 1000, H: histograms[1].H},
			{Ref: 67, T: 5678, ST: 1000, H: histograms[2].H},
		}
		gaugeFloatHistsV2 := make([]RefFloatHistogramSample, len(gaugeHistsV2))
		for i, h := range gaugeHistsV2 {
			gaugeFloatHistsV2[i] = RefFloatHistogramSample{
				Ref: h.Ref,
				T:   h.T,
				ST:  h.ST,
				FH:  h.H.ToFloat(nil),
			}
		}
		floatHistSamplesV2, leftOver := enc.FloatHistogramSamples(gaugeFloatHistsV2, nil)
		require.Nil(t, leftOver)
		decFloatHistsV2, err := dec.FloatHistogramSamples(floatHistSamplesV2, nil)
		require.NoError(t, err)
		require.Equal(t, gaugeFloatHistsV2, decFloatHistsV2)
	})

	for _, enableSTStorage := range []bool{false, true} {
		t.Run(fmt.Sprintf("int-histogram empty slice stStorage=%v", enableSTStorage), func(t *testing.T) {
			enc := Encoder{EnableSTStorage: enableSTStorage}
			histBuf, customBuckets := enc.HistogramSamples(nil, nil)
			require.Nil(t, customBuckets)

			decoded, err := dec.HistogramSamples(histBuf, nil)
			require.NoError(t, err)
			require.Empty(t, decoded)
		})

		t.Run(fmt.Sprintf("float-histogram empty slice stStorage=%v", enableSTStorage), func(t *testing.T) {
			enc := Encoder{EnableSTStorage: enableSTStorage}
			floatBuf, customBucketsFloat := enc.FloatHistogramSamples(nil, nil)
			require.Nil(t, customBucketsFloat)

			decoded, err := dec.FloatHistogramSamples(floatBuf, nil)
			require.NoError(t, err)
			require.Empty(t, decoded)
		})
	}

	// When all histograms are custom-bucket, V1 HistogramSamples must discard only
	// the new record, preserving any caller prefix, and pass every sample through as custom.
	allCustomPrefixes := []struct {
		name      string
		newPrefix func() []byte
		want      []byte
	}{
		{
			name:      "nil",
			newPrefix: func() []byte { return nil },
		},
		{
			name:      "tight prefix",
			newPrefix: func() []byte { return []byte{0xca, 0xfe} },
			want:      []byte{0xca, 0xfe},
		},
		{
			name:      "spare capacity prefix",
			newPrefix: func() []byte { return append(make([]byte, 0, 2+17), 0xca, 0xfe) },
			want:      []byte{0xca, 0xfe},
		},
	}

	t.Run("V1 int-histogram all custom bucket", func(t *testing.T) {
		encV1 := Encoder{}
		allCustom := []RefHistogramSample{
			{Ref: 56, T: 1234, H: histograms[2].H},
			{Ref: 67, T: 5678, H: histograms[2].H},
		}
		for _, tc := range allCustomPrefixes {
			t.Run(tc.name, func(t *testing.T) {
				histBuf, customBuckets := encV1.HistogramSamples(allCustom, tc.newPrefix())
				if len(tc.want) == 0 {
					require.Empty(t, histBuf, "regular histogram buffer must be empty when all samples are custom bucket")
				} else {
					require.Equal(t, tc.want, histBuf, "caller prefix must be preserved when all samples are custom bucket")
				}
				require.Equal(t, allCustom, customBuckets)

				customBuf := encV1.CustomBucketsHistogramSamples(customBuckets, nil)
				decoded, err := dec.HistogramSamples(customBuf, nil)
				require.NoError(t, err)
				require.Equal(t, allCustom, decoded)
			})
		}
	})

	t.Run("V1 float-histogram all custom bucket", func(t *testing.T) {
		encV1 := Encoder{}
		allCustomFloat := []RefFloatHistogramSample{
			{Ref: 56, T: 1234, FH: histograms[2].H.ToFloat(nil)},
			{Ref: 67, T: 5678, FH: histograms[2].H.ToFloat(nil)},
		}
		for _, tc := range allCustomPrefixes {
			t.Run(tc.name, func(t *testing.T) {
				floatBuf, customBucketsFloat := encV1.FloatHistogramSamples(allCustomFloat, tc.newPrefix())
				if len(tc.want) == 0 {
					require.Empty(t, floatBuf, "regular float histogram buffer must be empty when all samples are custom bucket")
				} else {
					require.Equal(t, tc.want, floatBuf, "caller prefix must be preserved when all samples are custom bucket")
				}
				require.Equal(t, allCustomFloat, customBucketsFloat)

				customFloatBuf := encV1.CustomBucketsFloatHistogramSamples(customBucketsFloat, nil)
				decoded, err := dec.FloatHistogramSamples(customFloatBuf, nil)
				require.NoError(t, err)
				require.Equal(t, allCustomFloat, decoded)
			})
		}
	})

	// Backward compat: V1-encoded histograms decode with ST=0.
	t.Run("V1 backward compat int-histogram ST=0", func(t *testing.T) {
		encV1 := Encoder{}
		v1HistSamples, v1CustomBucketsHists := encV1.HistogramSamples(histograms, nil)
		v1CustomBucketsHistSamples := encV1.CustomBucketsHistogramSamples(v1CustomBucketsHists, nil)
		decV1Hists, err := dec.HistogramSamples(v1HistSamples, nil)
		require.NoError(t, err)
		decV1CustomBuckets, err := dec.HistogramSamples(v1CustomBucketsHistSamples, nil)
		require.NoError(t, err)
		for _, h := range append(decV1Hists, decV1CustomBuckets...) {
			require.Equal(t, int64(0), h.ST, "V1 histogram records must decode with ST=0")
		}
	})

	// Backward compat: V1-encoded float histograms decode with ST=0.
	t.Run("V1 backward compat float-histogram ST=0", func(t *testing.T) {
		encV1 := Encoder{}
		v1FloatHistSamples, v1CustomBucketsFloatHists := encV1.FloatHistogramSamples(floatHistograms, nil)
		v1CustomBucketsFloatHistSamples := encV1.CustomBucketsFloatHistogramSamples(v1CustomBucketsFloatHists, nil)
		decV1FloatHists, err := dec.FloatHistogramSamples(v1FloatHistSamples, nil)
		require.NoError(t, err)
		decV1CustomBucketsFloatHists, err := dec.FloatHistogramSamples(v1CustomBucketsFloatHistSamples, nil)
		require.NoError(t, err)
		for _, h := range append(decV1FloatHists, decV1CustomBucketsFloatHists...) {
			require.Equal(t, int64(0), h.ST, "V1 float histogram records must decode with ST=0")
		}
	})
}

func TestRecord_MinValidTime(t *testing.T) {
	var enc Encoder
	var dec Decoder

	for _, mint := range []int64{0, 1, -1, 12345, math.MinInt64, math.MaxInt64} {
		encoded := enc.MinValidTime(mint, nil)
		require.Equal(t, MinValidTime, dec.Type(encoded))

		decoded, err := dec.MinValidTime(encoded)
		require.NoError(t, err)
		require.Equal(t, mint, decoded)
	}
}

func TestRecord_MinValidTimeDecodeWrongType(t *testing.T) {
	var enc Encoder
	var dec Decoder

	_, err := dec.MinValidTime(enc.Series(nil, nil))
	require.Error(t, err)
}

// TestRecord_V1MixedRegularAndCustomBucketHistogramPermutations verifies that
// V1 encoding correctly splits mixed regular and custom-bucket histograms into
// separate records regardless of input ordering. The split is only meaningful
// for V1, which keeps the two record types distinct for backwards
// compatibility. See TestRecord_V2HistogramRoundTrip for the
// V2 behaviour.
func TestRecord_V1MixedRegularAndCustomBucketHistogramPermutations(t *testing.T) {
	dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())

	regularA := &histogram.Histogram{
		Count:         5,
		ZeroCount:     2,
		ZeroThreshold: 0.001,
		Sum:           18.4,
		Schema:        1,
		PositiveSpans: []histogram.Span{
			{Offset: 0, Length: 2},
			{Offset: 1, Length: 2},
		},
		PositiveBuckets: []int64{1, 1, -1, 0},
	}
	regularB := &histogram.Histogram{
		Count:         11,
		ZeroCount:     4,
		ZeroThreshold: 0.001,
		Sum:           35.5,
		Schema:        1,
		PositiveSpans: []histogram.Span{
			{Offset: 0, Length: 2},
			{Offset: 2, Length: 2},
		},
		PositiveBuckets: []int64{1, 1, -1, 0},
		NegativeSpans: []histogram.Span{
			{Offset: 0, Length: 1},
			{Offset: 1, Length: 2},
		},
		NegativeBuckets: []int64{1, 2, -1},
	}
	custom := &histogram.Histogram{
		Count:         8,
		ZeroThreshold: 0.001,
		Sum:           42.0,
		Schema:        histogram.CustomBucketsSchema,
		PositiveSpans: []histogram.Span{
			{Offset: 0, Length: 2},
			{Offset: 2, Length: 2},
		},
		PositiveBuckets: []int64{2, -1, 2, 0},
		CustomValues:    []float64{0, 2, 4, 6, 8},
	}

	type tc struct {
		name  string
		kinds []string
	}

	testCases := []tc{
		{
			name:  "regular then custom",
			kinds: []string{"regularA", "custom"},
		},
		{
			name:  "custom then regular",
			kinds: []string{"custom", "regularA"},
		},
		{
			name:  "regular custom regular",
			kinds: []string{"regularA", "custom", "regularB"},
		},
		{
			name:  "custom regular custom",
			kinds: []string{"custom", "regularA", "custom"},
		},
	}

	buildIntSamples := func(kinds []string) []RefHistogramSample {
		samples := make([]RefHistogramSample, 0, len(kinds))
		for i, kind := range kinds {
			var h *histogram.Histogram
			switch kind {
			case "regularA":
				h = regularA
			case "regularB":
				h = regularB
			case "custom":
				h = custom
			default:
				t.Fatalf("unknown histogram kind %q", kind)
			}

			samples = append(samples, RefHistogramSample{
				Ref: chunks.HeadSeriesRef(100 + i*11),
				T:   int64(1000 + i*250),
				H:   h,
			})
		}
		return samples
	}

	toExpectedIntPartitions := func(samples []RefHistogramSample) ([]RefHistogramSample, []RefHistogramSample) {
		var regularSamples []RefHistogramSample
		var customSamples []RefHistogramSample
		for _, sample := range samples {
			if sample.H.UsesCustomBuckets() {
				customSamples = append(customSamples, sample)
				continue
			}
			regularSamples = append(regularSamples, sample)
		}
		return regularSamples, customSamples
	}

	toFloatSamples := func(samples []RefHistogramSample) []RefFloatHistogramSample {
		floatSamples := make([]RefFloatHistogramSample, 0, len(samples))
		for _, sample := range samples {
			floatSamples = append(floatSamples, RefFloatHistogramSample{
				Ref: sample.Ref,
				T:   sample.T,
				FH:  sample.H.ToFloat(nil),
			})
		}
		return floatSamples
	}

	toExpectedFloatPartitions := func(samples []RefFloatHistogramSample) ([]RefFloatHistogramSample, []RefFloatHistogramSample) {
		var regularSamples []RefFloatHistogramSample
		var customSamples []RefFloatHistogramSample
		for _, sample := range samples {
			if sample.FH.UsesCustomBuckets() {
				customSamples = append(customSamples, sample)
				continue
			}
			regularSamples = append(regularSamples, sample)
		}
		return regularSamples, customSamples
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			enc := Encoder{}

			intSamples := buildIntSamples(tc.kinds)
			wantRegularInt, wantCustomInt := toExpectedIntPartitions(intSamples)

			histBuf, customInt := enc.HistogramSamples(intSamples, nil)
			customBuf := enc.CustomBucketsHistogramSamples(customInt, nil)

			gotRegularInt, err := dec.HistogramSamples(histBuf, nil)
			require.NoError(t, err)
			gotCustomInt, err := dec.HistogramSamples(customBuf, nil)
			require.NoError(t, err)

			require.Equal(t, wantRegularInt, gotRegularInt)
			require.Equal(t, wantCustomInt, gotCustomInt)

			floatSamples := toFloatSamples(intSamples)
			wantRegularFloat, wantCustomFloat := toExpectedFloatPartitions(floatSamples)

			floatBuf, customFloat := enc.FloatHistogramSamples(floatSamples, nil)
			customFloatBuf := enc.CustomBucketsFloatHistogramSamples(customFloat, nil)

			gotRegularFloat, err := dec.FloatHistogramSamples(floatBuf, nil)
			require.NoError(t, err)
			gotCustomFloat, err := dec.FloatHistogramSamples(customFloatBuf, nil)
			require.NoError(t, err)

			require.Equal(t, wantRegularFloat, gotRegularFloat)
			require.Equal(t, wantCustomFloat, gotCustomFloat)
		})
	}
}

// TestRecord_V2HistogramRoundTrip verifies that V2 encodes
// regular and custom-bucket histograms into a single HistogramSamplesV2 /
// FloatHistogramSamplesV2 record. V2 drops the V1 split because the on-wire
// format has no need to preserve backwards compatibility with readers that
// predate custom buckets.
func TestRecord_V2HistogramRoundTrip(t *testing.T) {
	dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())

	regularA := &histogram.Histogram{
		Count:         5,
		ZeroCount:     2,
		ZeroThreshold: 0.001,
		Sum:           18.4,
		Schema:        1,
		PositiveSpans: []histogram.Span{
			{Offset: 0, Length: 2},
			{Offset: 1, Length: 2},
		},
		PositiveBuckets: []int64{1, 1, -1, 0},
	}
	regularB := &histogram.Histogram{
		Count:         11,
		ZeroCount:     4,
		ZeroThreshold: 0.001,
		Sum:           35.5,
		Schema:        1,
		PositiveSpans: []histogram.Span{
			{Offset: 0, Length: 2},
			{Offset: 2, Length: 2},
		},
		PositiveBuckets: []int64{1, 1, -1, 0},
		NegativeSpans: []histogram.Span{
			{Offset: 0, Length: 1},
			{Offset: 1, Length: 2},
		},
		NegativeBuckets: []int64{1, 2, -1},
	}
	custom := &histogram.Histogram{
		Count:         8,
		ZeroThreshold: 0.001,
		Sum:           42.0,
		Schema:        histogram.CustomBucketsSchema,
		PositiveSpans: []histogram.Span{
			{Offset: 0, Length: 2},
			{Offset: 2, Length: 2},
		},
		PositiveBuckets: []int64{2, -1, 2, 0},
		CustomValues:    []float64{0, 2, 4, 6, 8},
	}

	enc := Encoder{EnableSTStorage: true}

	intSamples := []RefHistogramSample{
		{Ref: 100, T: 1000, ST: 1000, H: regularA},
		{Ref: 111, T: 1250, ST: 1000, H: custom},
		{Ref: 122, T: 1500, ST: 1234, H: regularB},
	}

	histBuf, leftOver := enc.HistogramSamples(intSamples, nil)
	require.Nil(t, leftOver, "V2 must not return a separate custom-bucket slice")
	require.Equal(t, HistogramSamplesV2, dec.Type(histBuf), "V2 must emit a single HistogramSamplesV2 record for mixed inputs")

	gotInt, err := dec.HistogramSamples(histBuf, nil)
	require.NoError(t, err)
	require.Equal(t, intSamples, gotInt)

	floatSamples := make([]RefFloatHistogramSample, len(intSamples))
	for i, s := range intSamples {
		floatSamples[i] = RefFloatHistogramSample{
			Ref: s.Ref,
			T:   s.T,
			ST:  s.ST,
			FH:  s.H.ToFloat(nil),
		}
	}

	floatBuf, leftOverFloat := enc.FloatHistogramSamples(floatSamples, nil)
	require.Nil(t, leftOverFloat)
	require.Equal(t, FloatHistogramSamplesV2, dec.Type(floatBuf), "V2 must emit a single FloatHistogramSamplesV2 record for mixed inputs")

	gotFloat, err := dec.FloatHistogramSamples(floatBuf, nil)
	require.NoError(t, err)
	require.Equal(t, floatSamples, gotFloat)
}

// TestRecord_DecodeHistogramSamplesAcrossCalls verifies that every decode call
// returns exactly what was encoded, and that histograms returned by earlier
// calls stay valid as Decoder.ReuseHistograms guarantees, whatever the caller
// leaves in the slice it passes back.
func TestRecord_DecodeHistogramSamplesAcrossCalls(t *testing.T) {
	gen := func(custom bool, from, to int) []RefHistogramSample {
		var out []RefHistogramSample
		for i := from; i < to; i++ {
			h := tsdbutil.GenerateTestHistogram(int64(i))
			if custom {
				h = tsdbutil.GenerateTestCustomBucketsHistogram(int64(i))
				// Distinct bounds, so a decode writing into earlier bounds is detected.
				for j := range h.CustomValues {
					h.CustomValues[j] += float64(i)
				}
			}
			out = append(out, RefHistogramSample{Ref: chunks.HeadSeriesRef(i), T: int64(i), H: h})
		}
		return out
	}
	// Consecutive records differ in schema, bounds or length, so a reused
	// object must be overwritten completely.
	intRecords := [][]RefHistogramSample{gen(false, 0, 3), gen(true, 3, 6), gen(true, 6, 8), gen(false, 8, 12)}
	floatRecords := make([][]RefFloatHistogramSample, len(intRecords))
	for i, rec := range intRecords {
		for _, s := range rec {
			floatRecords[i] = append(floatRecords[i], RefFloatHistogramSample{Ref: s.Ref, T: s.T, FH: s.H.ToFloat(nil)})
		}
	}

	for _, enableSTStorage := range []bool{false, true} {
		for _, reuse := range []bool{false, true} {
			t.Run(fmt.Sprintf("stStorage=%v,reuse=%v", enableSTStorage, reuse), func(t *testing.T) {
				enc := Encoder{EnableSTStorage: enableSTStorage}

				t.Run("int histograms", func(t *testing.T) {
					dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
					dec.ReuseHistograms = reuse
					var got, retained, want []RefHistogramSample
					var prev []*histogram.Histogram
					for _, rec := range intRecords {
						b, leftover := enc.HistogramSamples(rec, nil)
						if rec[0].H.UsesCustomBuckets() {
							b = enc.CustomBucketsHistogramSamples(rec, nil)
						} else {
							require.Empty(t, leftover)
						}
						var err error
						got, err = dec.HistogramSamples(b, got[:0])
						require.NoError(t, err)
						require.Equal(t, rec, got)

						for i := range min(len(prev), len(got)) {
							if reuse {
								require.Same(t, prev[i], got[i].H, "histogram objects must be reused")
							}
						}
						prev = prev[:0]
						for _, s := range got {
							prev = append(prev, s.H)
							if reuse {
								s.H = s.H.Copy()
							}
							retained = append(retained, s)
						}
						want = append(want, rec...)
						// Filter in place, leaving duplicate pointers past len(got).
						got = append(got[:0], got[1:]...)
					}
					require.Equal(t, want, retained, "a decode call modified histograms returned by an earlier one")
				})

				t.Run("float histograms", func(t *testing.T) {
					dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
					dec.ReuseHistograms = reuse
					var got, retained, want []RefFloatHistogramSample
					var prev []*histogram.FloatHistogram
					for _, rec := range floatRecords {
						b, leftover := enc.FloatHistogramSamples(rec, nil)
						if rec[0].FH.UsesCustomBuckets() {
							b = enc.CustomBucketsFloatHistogramSamples(rec, nil)
						} else {
							require.Empty(t, leftover)
						}
						var err error
						got, err = dec.FloatHistogramSamples(b, got[:0])
						require.NoError(t, err)
						require.Equal(t, rec, got)

						for i := range min(len(prev), len(got)) {
							if reuse {
								require.Same(t, prev[i], got[i].FH, "histogram objects must be reused")
							}
						}
						prev = prev[:0]
						for _, s := range got {
							prev = append(prev, s.FH)
							if reuse {
								s.FH = s.FH.Copy()
							}
							retained = append(retained, s)
						}
						want = append(want, rec...)
						// Filter in place, leaving duplicate pointers past len(got).
						got = append(got[:0], got[1:]...)
					}
					require.Equal(t, want, retained, "a decode call modified histograms returned by an earlier one")
				})
			})
		}
	}
}

func TestRecord_DecodeInvalidHistogramSchema(t *testing.T) {
	for _, enableSTStorage := range []bool{false, true} {
		for _, schema := range []int32{-100, 100} {
			t.Run(fmt.Sprintf("schema=%d,stStorage=%v", schema, enableSTStorage), func(t *testing.T) {
				enc := Encoder{EnableSTStorage: enableSTStorage}

				var output bytes.Buffer
				logger := promslog.New(&promslog.Config{Writer: &output})
				dec := NewDecoder(labels.NewSymbolTable(), logger)
				histograms := []RefHistogramSample{
					{
						Ref: 56,
						T:   1234,
						H: &histogram.Histogram{
							Count:         5,
							ZeroCount:     2,
							ZeroThreshold: 0.001,
							Sum:           18.4 * rand.Float64(),
							Schema:        schema,
							PositiveSpans: []histogram.Span{
								{Offset: 0, Length: 2},
								{Offset: 1, Length: 2},
							},
							PositiveBuckets: []int64{1, 1, -1, 0},
						},
					},
				}
				histSamples, _ := enc.HistogramSamples(histograms, nil)
				decHistograms, err := dec.HistogramSamples(histSamples, nil)
				require.NoError(t, err)
				require.Empty(t, decHistograms)
				require.Contains(t, output.String(), "skipping histogram with unknown schema in WAL record")
			})
		}
	}
}

func TestRecord_DecodeInvalidFloatHistogramSchema(t *testing.T) {
	for _, enableSTStorage := range []bool{false, true} {
		for _, schema := range []int32{-100, 100} {
			t.Run(fmt.Sprintf("schema=%d,stStorage=%v", schema, enableSTStorage), func(t *testing.T) {
				enc := Encoder{EnableSTStorage: enableSTStorage}

				var output bytes.Buffer
				logger := promslog.New(&promslog.Config{Writer: &output})
				dec := NewDecoder(labels.NewSymbolTable(), logger)
				histograms := []RefFloatHistogramSample{
					{
						Ref: 56,
						T:   1234,
						FH: &histogram.FloatHistogram{
							Count:         5,
							ZeroCount:     2,
							ZeroThreshold: 0.001,
							Sum:           18.4 * rand.Float64(),
							Schema:        schema,
							PositiveSpans: []histogram.Span{
								{Offset: 0, Length: 2},
								{Offset: 1, Length: 2},
							},
							PositiveBuckets: []float64{1, 1, -1, 0},
						},
					},
				}
				histSamples, _ := enc.FloatHistogramSamples(histograms, nil)
				decHistograms, err := dec.FloatHistogramSamples(histSamples, nil)
				require.NoError(t, err)
				require.Empty(t, decHistograms)
				require.Contains(t, output.String(), "skipping histogram with unknown schema in WAL record")
			})
		}
	}
}

// TestRecord_DecodeHistogramCorruptLengthsDoNotPanic verifies that decoding a
// histogram whose span or bucket count overflows an int is handled gracefully.
// The counts are read as Uvarints, so a corrupt record can produce a negative
// length; replaying or checkpointing a WAL must not panic on it.
func TestRecord_DecodeHistogramCorruptLengthsDoNotPanic(t *testing.T) {
	// A Uvarint above MaxInt64 decodes into a negative int.
	const overflow = uint64(1) << 63

	// zeroFixedFields writes the fields preceding the length fields. They are
	// all zero — schema 0 is a valid exponential schema, so no custom values
	// follow — which lets a correct decode be compared against the zero value
	// of the histogram type.
	zeroFixedFields := func(e *encoding.Encbuf, float bool) {
		e.PutByte(byte(histogram.UnknownCounterReset))
		e.PutVarint64(0) // Schema: exponential, so no custom values follow.
		if float {
			e.PutBEFloat64(0) // ZeroThreshold
			e.PutBEFloat64(0) // ZeroCount
			e.PutBEFloat64(0) // Count
			e.PutBEFloat64(0) // Sum
			return
		}
		e.PutBE64(0)      // ZeroThreshold
		e.PutUvarint64(0) // ZeroCount
		e.PutUvarint64(0) // Count
		e.PutBEFloat64(0) // Sum
	}

	// corruptPayload returns a complete histogram payload whose field-th length
	// is an overflowing count and whose other lengths are zero.
	corruptPayload := func(field int, float bool) []byte {
		var e encoding.Encbuf
		zeroFixedFields(&e, float)
		for i := range 4 {
			if i == field {
				e.PutUvarint64(overflow)
				continue
			}
			e.PutUvarint64(0)
		}
		return e.Get()
	}

	// truncatedPayload returns a histogram payload that ends right after an
	// overflowing count, so nothing follows the malformed length.
	truncatedPayload := func(float bool) []byte {
		var e encoding.Encbuf
		zeroFixedFields(&e, float)
		e.PutUvarint64(overflow)
		return e.Get()
	}

	// withFraming wraps a histogram payload in a samples record of type typ.
	withFraming := func(typ Type, payload []byte) []byte {
		var e encoding.Encbuf
		e.PutByte(byte(typ))
		if typ == HistogramSamplesV2 || typ == FloatHistogramSamplesV2 {
			e.PutVarint64(1) // firstRef
			e.PutVarint64(2) // firstT
			e.PutVarint64(3) // firstST
		} else {
			e.PutBE64(1)      // baseRef
			e.PutBE64int64(2) // baseTime
			e.PutVarint64(0)  // ref delta
			e.PutVarint64(0)  // time delta
		}
		e.PutBytes(payload)
		return e.Get()
	}

	for field, name := range []string{"positive spans", "negative spans", "positive buckets", "negative buckets"} {
		t.Run("DecodeHistogram/"+name, func(t *testing.T) {
			h := &histogram.Histogram{}
			dec := encoding.Decbuf{B: corruptPayload(field, false)}
			require.NotPanics(t, func() {
				DecodeHistogram(&dec, h)
			})
			require.Equal(t, histogram.Histogram{}, *h, "an overflowing count must not decode into buckets")
		})
		t.Run("DecodeFloatHistogram/"+name, func(t *testing.T) {
			fh := &histogram.FloatHistogram{}
			dec := encoding.Decbuf{B: corruptPayload(field, true)}
			require.NotPanics(t, func() {
				DecodeFloatHistogram(&dec, fh)
			})
			require.Equal(t, histogram.FloatHistogram{}, *fh, "an overflowing count must not decode into buckets")
		})
	}

	for _, tc := range []struct {
		name   string
		typ    Type
		float  bool
		decode func(dec *Decoder, rec []byte) (int, error)
	}{
		{"HistogramSamples", HistogramSamples, false, func(dec *Decoder, rec []byte) (int, error) {
			out, err := dec.HistogramSamples(rec, nil)
			return len(out), err
		}},
		{"HistogramSamplesV2", HistogramSamplesV2, false, func(dec *Decoder, rec []byte) (int, error) {
			out, err := dec.HistogramSamples(rec, nil)
			return len(out), err
		}},
		{"FloatHistogramSamples", FloatHistogramSamples, true, func(dec *Decoder, rec []byte) (int, error) {
			out, err := dec.FloatHistogramSamples(rec, nil)
			return len(out), err
		}},
		{"FloatHistogramSamplesV2", FloatHistogramSamplesV2, true, func(dec *Decoder, rec []byte) (int, error) {
			out, err := dec.FloatHistogramSamples(rec, nil)
			return len(out), err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
			rec := withFraming(tc.typ, truncatedPayload(tc.float))
			var n int
			var err error
			require.NotPanics(t, func() {
				n, err = tc.decode(&dec, rec)
			})
			require.True(t, err != nil || n == 0, "truncated record must not decode into samples")
		})
	}

	// Control: the framing used above is otherwise well-formed.
	t.Run("valid record still decodes", func(t *testing.T) {
		valid := &histogram.Histogram{
			Count:           2,
			Sum:             3,
			Schema:          1,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
			PositiveBuckets: []int64{2},
		}
		var buf encoding.Encbuf
		EncodeHistogram(&buf, valid)

		dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
		out, err := dec.HistogramSamples(withFraming(HistogramSamplesV2, buf.Get()), nil)
		require.NoError(t, err)
		require.Len(t, out, 1)
		require.Equal(t, valid, out[0].H)
	})
}

func TestRecord_DecodeV2UnknownFirstHistogramSchema(t *testing.T) {
	enc := Encoder{EnableSTStorage: true}

	var output bytes.Buffer
	logger := promslog.New(&promslog.Config{Writer: &output})
	dec := NewDecoder(labels.NewSymbolTable(), logger)
	histograms := []RefHistogramSample{
		{
			Ref: 56,
			ST:  1000,
			T:   1234,
			H: &histogram.Histogram{
				Count:         5,
				ZeroCount:     2,
				ZeroThreshold: 0.001,
				Sum:           18.4,
				Schema:        -100, // "unknown" schema
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 1, Length: 2},
				},
				PositiveBuckets: []int64{1, 1, -1, 0},
			},
		},
		{
			Ref: 42,
			ST:  1000,
			T:   5678,
			H: &histogram.Histogram{
				Count:         11,
				ZeroCount:     4,
				ZeroThreshold: 0.001,
				Sum:           35.5,
				Schema:        1,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 2, Length: 2},
				},
				PositiveBuckets: []int64{1, 1, -1, 0},
				NegativeSpans: []histogram.Span{
					{Offset: 0, Length: 1},
					{Offset: 1, Length: 2},
				},
				NegativeBuckets: []int64{1, 2, -1},
			},
		},
	}
	histSamples, _ := enc.HistogramSamples(histograms, nil)
	decHistograms, err := dec.HistogramSamples(histSamples, nil)
	require.NoError(t, err)
	require.Equal(t, histograms[1:], decHistograms)
	// Ensure that the schema ID above is actually unknown. If this fails then
	// someone started using that value.
	require.Contains(t, output.String(), "skipping histogram with unknown schema in WAL record")
}

func TestRecord_DecodeV2UnknownFirstFloatHistogramSchema(t *testing.T) {
	enc := Encoder{EnableSTStorage: true}

	var output bytes.Buffer
	logger := promslog.New(&promslog.Config{Writer: &output})
	dec := NewDecoder(labels.NewSymbolTable(), logger)
	histograms := []RefFloatHistogramSample{
		{
			Ref: 56,
			ST:  1000,
			T:   1234,
			FH: &histogram.FloatHistogram{
				Count:         5,
				ZeroCount:     2,
				ZeroThreshold: 0.001,
				Sum:           18.4,
				Schema:        -100,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 1, Length: 2},
				},
				PositiveBuckets: []float64{1, 1, -1, 0},
			},
		},
		{
			Ref: 42,
			ST:  1000,
			T:   5678,
			FH: &histogram.FloatHistogram{
				Count:         11,
				ZeroCount:     4,
				ZeroThreshold: 0.001,
				Sum:           35.5,
				Schema:        1,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 2, Length: 2},
				},
				PositiveBuckets: []float64{1, 1, -1, 0},
				NegativeSpans: []histogram.Span{
					{Offset: 0, Length: 1},
					{Offset: 1, Length: 2},
				},
				NegativeBuckets: []float64{1, 2, -1},
			},
		},
	}
	histSamples, _ := enc.FloatHistogramSamples(histograms, nil)
	decHistograms, err := dec.FloatHistogramSamples(histSamples, nil)
	require.NoError(t, err)
	require.Equal(t, histograms[1:], decHistograms)
	require.Contains(t, output.String(), "skipping histogram with unknown schema in WAL record")
}

func TestRecord_DecodeTooHighResolutionHistogramSchema(t *testing.T) {
	for _, enableSTStorage := range []bool{false, true} {
		for _, schema := range []int32{9, 52} {
			t.Run(fmt.Sprintf("schema=%d,stStorage=%v", schema, enableSTStorage), func(t *testing.T) {
				enc := Encoder{EnableSTStorage: enableSTStorage}

				var output bytes.Buffer
				logger := promslog.New(&promslog.Config{Writer: &output})
				dec := NewDecoder(labels.NewSymbolTable(), logger)
				histograms := []RefHistogramSample{
					{
						Ref: 56,
						T:   1234,
						H: &histogram.Histogram{
							Count:         5,
							ZeroCount:     2,
							ZeroThreshold: 0.001,
							Sum:           18.4 * rand.Float64(),
							Schema:        schema,
							PositiveSpans: []histogram.Span{
								{Offset: 0, Length: 2},
								{Offset: 1, Length: 2},
							},
							PositiveBuckets: []int64{1, 1, -1, 0},
						},
					},
				}
				histSamples, _ := enc.HistogramSamples(histograms, nil)
				decHistograms, err := dec.HistogramSamples(histSamples, nil)
				require.NoError(t, err)
				require.Len(t, decHistograms, 1)
				require.Equal(t, histogram.ExponentialSchemaMax, decHistograms[0].H.Schema)
			})
		}
	}
}

func TestRecord_DecodeTooHighResolutionFloatHistogramSchema(t *testing.T) {
	for _, enableSTStorage := range []bool{false, true} {
		for _, schema := range []int32{9, 52} {
			t.Run(fmt.Sprintf("schema=%d,stStorage=%v", schema, enableSTStorage), func(t *testing.T) {
				enc := Encoder{EnableSTStorage: enableSTStorage}

				var output bytes.Buffer
				logger := promslog.New(&promslog.Config{Writer: &output})
				dec := NewDecoder(labels.NewSymbolTable(), logger)
				histograms := []RefFloatHistogramSample{
					{
						Ref: 56,
						T:   1234,
						FH: &histogram.FloatHistogram{
							Count:         5,
							ZeroCount:     2,
							ZeroThreshold: 0.001,
							Sum:           18.4 * rand.Float64(),
							Schema:        schema,
							PositiveSpans: []histogram.Span{
								{Offset: 0, Length: 2},
								{Offset: 1, Length: 2},
							},
							PositiveBuckets: []float64{1, 1, -1, 0},
						},
					},
				}
				histSamples, _ := enc.FloatHistogramSamples(histograms, nil)
				decHistograms, err := dec.FloatHistogramSamples(histSamples, nil)
				require.NoError(t, err)
				require.Len(t, decHistograms, 1)
				require.Equal(t, histogram.ExponentialSchemaMax, decHistograms[0].FH.Schema)
			})
		}
	}
}

// TestRecord_Corrupted ensures that corrupted records return the correct error.
// Bugfix check for pull/521 and pull/523.
func TestRecord_Corrupted(t *testing.T) {
	for _, enableSTStorage := range []bool{false, true} {
		enc := Encoder{EnableSTStorage: enableSTStorage}
		dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())

		t.Run("Test corrupted series record", func(t *testing.T) {
			series := []RefSeries{
				{
					Ref:    100,
					Labels: labels.FromStrings("abc", "def", "123", "456"),
				},
			}

			corrupted := enc.Series(series, nil)[:8]
			_, err := dec.Series(corrupted, nil)
			require.Equal(t, err, encoding.ErrInvalidSize)
		})

		t.Run("Test corrupted sample record", func(t *testing.T) {
			samples := []RefSample{
				{Ref: 0, T: 12423423, V: 1.2345},
			}

			corrupted := enc.Samples(samples, nil)[:8]
			_, err := dec.Samples(corrupted, nil)
			require.ErrorIs(t, err, encoding.ErrInvalidSize)
		})

		t.Run("Test corrupted tombstone record", func(t *testing.T) {
			tstones := []tombstones.Stone{
				{Ref: 123, Intervals: tombstones.Intervals{
					{Mint: -1000, Maxt: 1231231},
					{Mint: 5000, Maxt: 0},
				}},
			}

			corrupted := enc.Tombstones(tstones, nil)[:8]
			_, err := dec.Tombstones(corrupted, nil)
			require.Equal(t, err, encoding.ErrInvalidSize)
		})

		t.Run("Test corrupted exemplar record", func(t *testing.T) {
			exemplars := []RefExemplar{
				{Ref: 0, T: 12423423, V: 1.2345, Labels: labels.FromStrings("trace_id", "asdf")},
			}

			corrupted := enc.Exemplars(exemplars, nil)[:8]
			_, err := dec.Exemplars(corrupted, nil)
			require.ErrorIs(t, err, encoding.ErrInvalidSize)
		})

		t.Run("Test corrupted metadata record", func(t *testing.T) {
			meta := []RefMetadata{
				{Ref: 147, Type: uint8(Counter), Unit: "unit", Help: "help"},
			}

			corrupted := enc.Metadata(meta, nil)[:8]
			_, err := dec.Metadata(corrupted, nil)
			require.ErrorIs(t, err, encoding.ErrInvalidSize)
		})

		t.Run("Test corrupted histogram record", func(t *testing.T) {
			histograms := []RefHistogramSample{
				{
					Ref: 56,
					T:   1234,
					H: &histogram.Histogram{
						Count:         5,
						ZeroCount:     2,
						ZeroThreshold: 0.001,
						Sum:           18.4 * rand.Float64(),
						Schema:        1,
						PositiveSpans: []histogram.Span{
							{Offset: 0, Length: 2},
							{Offset: 1, Length: 2},
						},
						PositiveBuckets: []int64{1, 1, -1, 0},
					},
				},
				{
					Ref: 67,
					T:   5678,
					H: &histogram.Histogram{
						Count:         8,
						ZeroThreshold: 0.001,
						Sum:           35.5,
						Schema:        -53,
						PositiveSpans: []histogram.Span{
							{Offset: 0, Length: 2},
							{Offset: 2, Length: 2},
						},
						PositiveBuckets: []int64{2, -1, 2, 0},
						CustomValues:    []float64{0, 2, 4, 6, 8},
					},
				},
			}

			corruptedHists, customBucketsHists := enc.HistogramSamples(histograms, nil)
			corruptedHists = corruptedHists[:8]
			corruptedCustomBucketsHists := enc.CustomBucketsHistogramSamples(customBucketsHists, nil)
			corruptedCustomBucketsHists = corruptedCustomBucketsHists[:8]
			_, err := dec.HistogramSamples(corruptedHists, nil)
			require.ErrorIs(t, err, encoding.ErrInvalidSize)
			_, err = dec.HistogramSamples(corruptedCustomBucketsHists, nil)
			require.ErrorIs(t, err, encoding.ErrInvalidSize)
		})
	}
}

func TestRecord_Type(t *testing.T) {
	var enc Encoder
	var dec Decoder

	series := []RefSeries{{Ref: 100, Labels: labels.FromStrings("abc", "123")}}
	recordType := dec.Type(enc.Series(series, nil))
	require.Equal(t, Series, recordType)

	samples := []RefSample{{Ref: 123, T: 12345, V: 1.2345}}
	recordType = dec.Type(enc.Samples(samples, nil))
	require.Equal(t, Samples, recordType)

	// With EnableSTStorage set, all Samples are V2.
	enc = Encoder{EnableSTStorage: true}
	samples = []RefSample{{Ref: 123, T: 12345, V: 1.2345}}
	recordType = dec.Type(enc.Samples(samples, nil))
	require.Equal(t, SamplesV2, recordType)

	samplesST := []RefSample{{Ref: 123, ST: 1, T: 12345, V: 1.2345}}
	recordType = dec.Type(enc.Samples(samplesST, nil))
	require.Equal(t, SamplesV2, recordType)

	tstones := []tombstones.Stone{{Ref: 1, Intervals: tombstones.Intervals{{Mint: 1, Maxt: 2}}}}
	recordType = dec.Type(enc.Tombstones(tstones, nil))
	require.Equal(t, Tombstones, recordType)

	metadata := []RefMetadata{{Ref: 147, Type: uint8(Counter), Unit: "unit", Help: "help"}}
	recordType = dec.Type(enc.Metadata(metadata, nil))
	require.Equal(t, Metadata, recordType)

	histograms := []RefHistogramSample{
		{
			Ref: 56,
			T:   1234,
			H: &histogram.Histogram{
				Count:         5,
				ZeroCount:     2,
				ZeroThreshold: 0.001,
				Sum:           18.4 * rand.Float64(),
				Schema:        1,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 1, Length: 2},
				},
				PositiveBuckets: []int64{1, 1, -1, 0},
			},
		},
		{
			Ref: 67,
			T:   5678,
			H: &histogram.Histogram{
				Count:         8,
				ZeroThreshold: 0.001,
				Sum:           35.5,
				Schema:        -53,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 2, Length: 2},
				},
				PositiveBuckets: []int64{2, -1, 2, 0},
				CustomValues:    []float64{0, 2, 4, 6, 8},
			},
		},
	}
	// V1 histogram type recognition (requires EnableSTStorage off).
	enc = Encoder{}
	hists, customBucketsHistograms := enc.HistogramSamples(histograms, nil)
	recordType = dec.Type(hists)
	require.Equal(t, HistogramSamples, recordType)
	customBucketsHists := enc.CustomBucketsHistogramSamples(customBucketsHistograms, nil)
	recordType = dec.Type(customBucketsHists)
	require.Equal(t, CustomBucketsHistogramSamples, recordType)

	// V2 histogram type recognition.
	enc = Encoder{EnableSTStorage: true}
	hists, leftOver := enc.HistogramSamples(histograms, nil)
	require.Nil(t, leftOver)
	recordType = dec.Type(hists)
	require.Equal(t, HistogramSamplesV2, recordType)

	// V2 float-histogram type recognition.
	floatHistograms := make([]RefFloatHistogramSample, len(histograms))
	for i, h := range histograms {
		floatHistograms[i] = RefFloatHistogramSample{
			Ref: h.Ref,
			T:   h.T,
			FH:  h.H.ToFloat(nil),
		}
	}
	floatHists, leftOverFloat := enc.FloatHistogramSamples(floatHistograms, nil)
	require.Nil(t, leftOverFloat)
	recordType = dec.Type(floatHists)
	require.Equal(t, FloatHistogramSamplesV2, recordType)

	recordType = dec.Type(nil)
	require.Equal(t, Unknown, recordType)

	recordType = dec.Type([]byte{0})
	require.Equal(t, Unknown, recordType)
}

func TestRecord_MetadataDecodeUnknownExtraFields(t *testing.T) {
	var enc encoding.Encbuf
	var dec Decoder

	// Write record type.
	enc.PutByte(byte(Metadata))

	// Write first metadata entry, all known fields.
	enc.PutUvarint64(101)
	enc.PutByte(byte(Counter))
	enc.PutUvarint(2)
	enc.PutUvarintStr(unitMetaName)
	enc.PutUvarintStr("")
	enc.PutUvarintStr(helpMetaName)
	enc.PutUvarintStr("some magic counter")

	// Write second metadata entry, known fields + unknown fields.
	enc.PutUvarint64(99)
	enc.PutByte(byte(Counter))
	enc.PutUvarint(3)
	// Known fields.
	enc.PutUvarintStr(unitMetaName)
	enc.PutUvarintStr("seconds")
	enc.PutUvarintStr(helpMetaName)
	enc.PutUvarintStr("CPU time counter")
	// Unknown fields.
	enc.PutUvarintStr("an extra field name to be skipped")
	enc.PutUvarintStr("with its value")

	// Write third metadata entry, with unknown fields and different order.
	enc.PutUvarint64(47250)
	enc.PutByte(byte(Gauge))
	enc.PutUvarint(4)
	enc.PutUvarintStr("extra name one")
	enc.PutUvarintStr("extra value one")
	enc.PutUvarintStr(helpMetaName)
	enc.PutUvarintStr("current memory usage")
	enc.PutUvarintStr("extra name two")
	enc.PutUvarintStr("extra value two")
	enc.PutUvarintStr(unitMetaName)
	enc.PutUvarintStr("percentage")

	// Should yield known fields for all entries and skip over unknown fields.
	expectedMetadata := []RefMetadata{
		{
			Ref:  101,
			Type: uint8(Counter),
			Unit: "",
			Help: "some magic counter",
		}, {
			Ref:  99,
			Type: uint8(Counter),
			Unit: "seconds",
			Help: "CPU time counter",
		}, {
			Ref:  47250,
			Type: uint8(Gauge),
			Unit: "percentage",
			Help: "current memory usage",
		},
	}

	decMetadata, err := dec.Metadata(enc.Get(), nil)
	require.NoError(t, err)
	require.Equal(t, expectedMetadata, decMetadata)
}

func TestRecord_MetadataInternsStrings(t *testing.T) {
	var enc Encoder
	dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())

	input := []RefMetadata{
		{Ref: 1, Type: uint8(Counter), Unit: "seconds", Help: "Total CPU time spent in seconds."},
		{Ref: 2, Type: uint8(Counter), Unit: "seconds", Help: "Total CPU time spent in seconds."},
	}
	raw1 := enc.Metadata(input, nil)

	out1, err := dec.Metadata(raw1, nil)
	require.NoError(t, err)
	require.Len(t, out1, 2)
	require.Equal(t, unsafe.StringData(out1[0].Unit), unsafe.StringData(out1[1].Unit))
	require.Equal(t, unsafe.StringData(out1[0].Help), unsafe.StringData(out1[1].Help))

	// Mutating the input byte buffer must not mutate the decoded strings.
	for i := range raw1 {
		raw1[i] = 'X'
	}
	require.Equal(t, "seconds", out1[0].Unit)
	require.Equal(t, "Total CPU time spent in seconds.", out1[0].Help)

	// Interned strings on the same Decoder survive across GC cycles.
	runtime.GC()
	raw2 := enc.Metadata(input, nil)
	out2, err := dec.Metadata(raw2, nil)
	require.NoError(t, err)
	require.Equal(t, unsafe.StringData(out1[0].Unit), unsafe.StringData(out2[0].Unit))
	require.Equal(t, unsafe.StringData(out1[0].Help), unsafe.StringData(out2[0].Help))
}

type refsCreateFn func(labelCount, histograms, buckets int) ([]RefSeries, []RefSample, []RefHistogramSample)

type recordsMaker struct {
	name string
	make refsCreateFn
}

// BenchmarkSeriesEncoding compares encoding from a slice or function using a reused output buffer.
func BenchmarkSeriesEncoding(b *testing.B) {
	for _, tc := range []struct{ series, extraLabelBytes int }{{1, 0}, {100, 0}, {1000, 0}, {1, 4096}} {
		b.Run(fmt.Sprintf("series=%d/extra_label_bytes=%d", tc.series, tc.extraLabelBytes), func(b *testing.B) {
			series := make([]RefSeries, tc.series)
			for i := range series {
				series[i] = RefSeries{
					Ref:    chunks.HeadSeriesRef(i + 1),
					Labels: labels.FromStrings("__name__", "requests_total", "instance", strconv.Itoa(i), "padding", strings.Repeat("x", tc.extraLabelBytes)),
				}
			}
			b.Run("slice", func(b *testing.B) {
				enc := Encoder{}
				buf := enc.Series(series, nil)
				b.ReportAllocs()
				b.SetBytes(int64(len(buf)))
				for b.Loop() {
					buf = enc.Series(series, buf[:0])
				}
			})
			b.Run("func", func(b *testing.B) {
				enc := Encoder{}
				seriesAt := func(i int) RefSeries { return series[i] }
				buf := enc.SeriesFromFunc(len(series), seriesAt, nil)
				b.ReportAllocs()
				b.SetBytes(int64(len(buf)))
				for b.Loop() {
					buf = enc.SeriesFromFunc(len(series), seriesAt, buf[:0])
				}
			})
		})
	}
}

// BenchmarkWAL_HistogramEncoding measures efficiency of encoding classic
// histograms and native histograms with custom buckets (NHCB).
func BenchmarkWAL_HistogramEncoding(b *testing.B) {
	initClassicRefs := func(labelCount, histograms, buckets int) (series []RefSeries, floatSamples []RefSample, histSamples []RefHistogramSample) {
		ref := chunks.HeadSeriesRef(0)
		lbls := map[string]string{}
		for i := range labelCount {
			lbls[fmt.Sprintf("l%d", i)] = fmt.Sprintf("v%d", i)
		}
		for i := range histograms {
			lbls[model.MetricNameLabel] = fmt.Sprintf("series_%d_count", i)
			series = append(series, RefSeries{
				Ref:    ref,
				Labels: labels.FromMap(lbls),
			})
			floatSamples = append(floatSamples, RefSample{
				Ref: ref,
				T:   100,
				V:   float64(i),
			})
			ref++

			lbls[model.MetricNameLabel] = fmt.Sprintf("series_%d_sum", i)
			series = append(series, RefSeries{
				Ref:    ref,
				Labels: labels.FromMap(lbls),
			})
			floatSamples = append(floatSamples, RefSample{
				Ref: ref,
				T:   100,
				V:   float64(i),
			})
			ref++

			if buckets == 0 {
				continue
			}
			lbls[model.MetricNameLabel] = fmt.Sprintf("series_%d_bucket", i)
			for j := range buckets {
				lbls[model.BucketLabel] = fmt.Sprintf("%d.0", j)
				series = append(series, RefSeries{
					Ref:    ref,
					Labels: labels.FromMap(lbls),
				})
				floatSamples = append(floatSamples, RefSample{
					Ref: ref,
					T:   100,
					V:   float64(i + j),
				})
				ref++
			}
			delete(lbls, model.BucketLabel)
		}
		return series, floatSamples, histSamples
	}

	initNHCBRefs := func(labelCount, histograms, buckets int) (series []RefSeries, floatSamples []RefSample, histSamples []RefHistogramSample) {
		ref := chunks.HeadSeriesRef(0)
		lbls := map[string]string{}
		for i := range labelCount {
			lbls[fmt.Sprintf("l%d", i)] = fmt.Sprintf("v%d", i)
		}
		for i := range histograms {
			lbls[model.MetricNameLabel] = fmt.Sprintf("series_%d", i)
			series = append(series, RefSeries{
				Ref:    ref,
				Labels: labels.FromMap(lbls),
			})
			h := &histogram.Histogram{
				Schema:          histogram.CustomBucketsSchema,
				Count:           uint64(i),
				Sum:             float64(i),
				PositiveSpans:   []histogram.Span{{Length: uint32(buckets)}},
				PositiveBuckets: make([]int64, buckets+1),
				CustomValues:    make([]float64, buckets),
			}
			for j := range buckets {
				h.PositiveBuckets[j] = int64(i + j)
			}
			histSamples = append(histSamples, RefHistogramSample{
				Ref: ref,
				T:   100,
				H:   h,
			})
			ref++
		}
		return series, floatSamples, histSamples
	}

	for _, maker := range []recordsMaker{
		{
			name: "classic",
			make: initClassicRefs,
		},
		{
			name: "nhcb",
			make: initNHCBRefs,
		},
	} {
		for _, enableSTStorage := range []bool{false, true} {
			for _, labelCount := range []int{0, 10, 50} {
				for _, histograms := range []int{10, 100, 1000} {
					for _, buckets := range []int{0, 1, 10, 100} {
						b.Run(fmt.Sprintf("type=%s/labels=%d/histograms=%d/buckets=%d", maker.name, labelCount, histograms, buckets), func(b *testing.B) {
							series, samples, nhcbs := maker.make(labelCount, histograms, buckets)
							enc := Encoder{EnableSTStorage: enableSTStorage}
							for b.Loop() {
								var buf []byte
								enc.Series(series, buf)
								enc.Samples(samples, buf)
								var leftOver []RefHistogramSample
								_, leftOver = enc.HistogramSamples(nhcbs, buf)
								if len(leftOver) > 0 {
									enc.CustomBucketsHistogramSamples(leftOver, buf)
								}
								b.ReportMetric(float64(len(buf)), "recordBytes/ops")
							}
						})
					}
				}
			}
		}
	}
}

// BenchmarkDecodeHistogramSamples measures per-sample allocation cost for
// histogram WAL decoding — both V1 and V2 paths. This exercises the hot
// path identified in finding B/C of the allocation analysis: one
// *histogram.Histogram allocation per sample (unavoidable with current
// design) plus one escaped *RefHistogramSample per V2 iteration (fixable).
func BenchmarkDecodeHistogramSamples(b *testing.B) {
	const numSamples = 1000

	makeHistogram := func(buckets int) *histogram.Histogram {
		spans := make([]histogram.Span, buckets)
		for i := range spans {
			spans[i] = histogram.Span{Offset: int32(i), Length: 1}
		}
		bkts := make([]int64, buckets)
		for i := range bkts {
			bkts[i] = int64(i + 1)
		}
		return &histogram.Histogram{
			Schema:          1,
			Count:           uint64(buckets * 10),
			Sum:             float64(buckets),
			PositiveSpans:   spans,
			PositiveBuckets: bkts,
		}
	}

	for _, buckets := range []int{0, 4, 16} {
		for _, version := range []string{"v1", "v2"} {
			b.Run(fmt.Sprintf("buckets=%d/%s", buckets, version), func(b *testing.B) {
				samples := make([]RefHistogramSample, numSamples)
				for i := range samples {
					samples[i] = RefHistogramSample{
						Ref: chunks.HeadSeriesRef(i),
						T:   int64(i) * 1000,
						H:   makeHistogram(buckets),
					}
				}

				var raw []byte
				if version == "v1" {
					enc := Encoder{}
					raw, _ = enc.HistogramSamples(samples, raw)
				} else {
					enc := Encoder{EnableSTStorage: true}
					raw, _ = enc.HistogramSamples(samples, raw)
				}

				dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
				buf := make([]RefHistogramSample, 0, numSamples)

				b.ResetTimer()
				b.ReportAllocs()
				for b.Loop() {
					buf, _ = dec.HistogramSamples(raw, buf[:0])
				}
				_ = buf
			})
		}
	}
}

// Recommended CLI invocation:
//
//	export bench=decode_metadata && go test ./tsdb/record -run '^$' -bench '^BenchmarkDecodeMetadata' -benchtime 1s -count 6 -cpu 1,2,4 -timeout 999m -benchmem | tee ${bench}.txt
func BenchmarkDecodeMetadata(b *testing.B) {
	const numSeries = 1000

	for _, numFamilies := range []int{10, 100} {
		meta := make([]RefMetadata, numSeries)
		for i := range meta {
			fam := i % numFamilies
			unit := ""
			if fam%2 == 0 {
				unit = "seconds"
			}
			meta[i] = RefMetadata{
				Ref:  chunks.HeadSeriesRef(i + 1),
				Type: uint8(Counter),
				Unit: unit,
				Help: fmt.Sprintf("Total time spent in subsystem %d across all worker goroutines in seconds.", fam),
			}
		}

		var enc Encoder
		raw := enc.Metadata(meta, nil)

		b.Run(fmt.Sprintf("series=%d/families=%d", numSeries, numFamilies), func(b *testing.B) {
			dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
			buf := make([]RefMetadata, 0, numSeries)

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				var err error
				buf, err = dec.Metadata(raw, buf[:0])
				if err != nil {
					b.Fatal(err)
				}
			}
		})

		for _, gcPressure := range []bool{false, true} {
			b.Run(fmt.Sprintf("parallel/series=%d/families=%d/gc=%t", numSeries, numFamilies, gcPressure), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					dec := NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
					buf := make([]RefMetadata, 0, numSeries)
					var sink []byte
					for pb.Next() {
						if gcPressure {
							sink = make([]byte, 256*1024)
						}
						var err error
						buf, err = dec.Metadata(raw, buf[:0])
						if err != nil {
							b.Fatal(err)
						}
					}
					runtime.KeepAlive(sink)
				})
			})
		}
	}
}
