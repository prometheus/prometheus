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

package storage

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/internal/selectcap"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestExtractHistogramSuffix(t *testing.T) {
	tests := []struct {
		name             string
		matchers         []*labels.Matcher
		expectedBaseName string
		expectedSuffix   string
	}{
		{
			name:             "bucket suffix",
			matchers:         []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
			expectedBaseName: "http_requests",
			expectedSuffix:   "_bucket",
		},
		{
			name:             "count suffix",
			matchers:         []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count")},
			expectedBaseName: "http_requests",
			expectedSuffix:   "_count",
		},
		{
			name:             "sum suffix",
			matchers:         []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_sum")},
			expectedBaseName: "http_requests",
			expectedSuffix:   "_sum",
		},
		{
			name:             "no suffix - regular metric",
			matchers:         []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "my_gauge")},
			expectedBaseName: "",
			expectedSuffix:   "",
		},
		{
			name:     "bare bucket suffix is not rewritten",
			matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "_bucket")},
		},
		{
			name:             "no metric name matcher",
			matchers:         []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "prometheus")},
			expectedBaseName: "",
			expectedSuffix:   "",
		},
		{
			name:             "bucket regex suffix",
			matchers:         []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, ".+_bucket")},
			expectedBaseName: ".+",
			expectedSuffix:   "_bucket",
		},
		{
			name:     "bucket regex matcher is not rewritten",
			matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, model.MetricNameLabel, ".+_bucket")},
		},
		{
			name:     "bucket not-equal matcher is not rewritten",
			matchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, model.MetricNameLabel, "http_requests_bucket")},
		},
		{
			name: "contradictory metric name matchers are not rewritten",
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
				labels.MustNewMatcher(labels.MatchNotEqual, model.MetricNameLabel, "http_requests_bucket"),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			baseName, suffix, _ := extractHistogramSuffix(tc.matchers)
			require.Equal(t, tc.expectedBaseName, baseName)
			require.Equal(t, tc.expectedSuffix, suffix)
		})
	}
}

func TestNativeHistogramsAsClassicQuerier_Select(t *testing.T) {
	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           16,
		Sum:             100.0,
		CustomValues:    []float64{1.0, 5.0, 10.0},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 4}},
		PositiveBuckets: []int64{2, 1, 2, 1},
	}

	type testCase struct {
		name              string
		queryMatchers     []*labels.Matcher
		classicSeries     []Series
		nhcbSeries        []Series
		passthroughSeries []Series
		nhcbErr           error
		expectedCount     int
		expectedSuffix    string
		expectedSamples   []seriesSamples
	}

	groups := []struct {
		name  string
		cases []testCase
	}{
		{
			name: "conversion",
			cases: []testCase{
				{
					name:          "non-histogram query passes through",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "my_gauge")},
					passthroughSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "my_gauge"), []chunks.Sample{fSample{t: 1, f: 42}}),
					},
					expectedCount: 1,
				},
				{
					name:          "classic histogram exists - return classic",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "1"), []chunks.Sample{fSample{t: 1, f: 5}}),
					},
					expectedCount: 1,
				},
				{
					name:          "regex name matcher passes through without conversion",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, model.MetricNameLabel, ".+_requests_bucket")},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount: 0,
				},
				{
					name:          "not-equal name matcher passes through without conversion",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchNotEqual, model.MetricNameLabel, "http_requests_bucket")},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "rpc_latency"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount: 0,
				},
				{
					name: "contradictory name matchers pass through without conversion",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
						labels.MustNewMatcher(labels.MatchNotEqual, model.MetricNameLabel, "http_requests_bucket"),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "rpc_latency"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount: 0,
				},
				{
					name:          "no classic - convert NHCB to bucket series",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  4,
					expectedSuffix: "_bucket",
				},
				{
					name:          "no classic - convert NHCB to count series",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count")},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  1,
					expectedSuffix: "_count",
				},
				{
					name:          "no classic - convert NHCB to sum series",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_sum")},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  1,
					expectedSuffix: "_sum",
				},
				{
					name:          "both classic and NHCB - return both",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "1"), []chunks.Sample{fSample{t: 1, f: 5}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  5,
					expectedSuffix: "_bucket",
				},
				{
					name:          "no classic and no NHCB - return empty",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					classicSeries: []Series{},
					nhcbSeries:    []Series{},
					expectedCount: 0,
				},
				{
					name: "le exact match filters to single bucket",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
						labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "5.0"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  1,
					expectedSuffix: "_bucket",
				},
				{
					name: "le exact match +Inf",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
						labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "+Inf"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  1,
					expectedSuffix: "_bucket",
				},
				{
					name: "le exact match no match",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
						labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "99.0"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  0,
					expectedSuffix: "_bucket",
				},
				{
					name: "le regex match filters to matching buckets",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
						labels.MustNewMatcher(labels.MatchRegexp, labels.BucketLabel, "1.0|10.0"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  2,
					expectedSuffix: "_bucket",
				},
				{
					name: "le not equal excludes one bucket",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
						labels.MustNewMatcher(labels.MatchNotEqual, labels.BucketLabel, "+Inf"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  3,
					expectedSuffix: "_bucket",
				},
				{
					name: "multiple le matchers all apply",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
						labels.MustNewMatcher(labels.MatchNotEqual, labels.BucketLabel, "+Inf"),
						labels.MustNewMatcher(labels.MatchNotEqual, labels.BucketLabel, "1.0"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  2,
					expectedSuffix: "_bucket",
				},
				{
					name: "le matcher on count query excludes series without le label",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count"),
						labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "1.0"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  0,
					expectedSuffix: "_count",
				},
				{
					name: "le matcher on sum query excludes series without le label",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_sum"),
						labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "1.0"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  0,
					expectedSuffix: "_sum",
				},
				{
					name: "le matcher not matching empty le on count query skips NHCB select",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count"),
						labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "1.0"),
					},
					classicSeries: []Series{},
					nhcbErr:       errors.New("NHCB select must be skipped"),
					expectedCount: 0,
				},
				{
					name: "le matcher matching empty le on count query converts NHCB",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count"),
						labels.MustNewMatcher(labels.MatchNotEqual, labels.BucketLabel, "1.0"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  1,
					expectedSuffix: "_count",
				},
				{
					name: "le matcher on count query returns stored classic count series with le label and excludes NHCB",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count"),
						labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "1.0"),
					},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_count", "le", "1.0"), []chunks.Sample{fSample{t: 1, f: 5}}),
						NewListSeries(labels.FromStrings("__name__", "http_requests_count"), []chunks.Sample{fSample{t: 1, f: 10}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount:  1,
					expectedSuffix: "_count",
				},
				{
					name:          "non-histogram _bucket series without le label is returned alongside converted NHCB",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "notahist_bucket")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "notahist_bucket", "job", "api"), []chunks.Sample{fSample{t: 1, f: 42}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "notahist", "job", "api"), []chunks.Sample{hSample{t: 1, h: makeNHCB([]float64{1.0}, []int64{5, 5})}}),
					},
					expectedCount: 3,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="notahist_bucket", job="api"}`, samples: []fSample{{t: 1, f: 42}}},
						{labels: `{__name__="notahist_bucket", job="api", le="1.0"}`, samples: []fSample{{t: 1, f: 5}}},
						{labels: `{__name__="notahist_bucket", job="api", le="+Inf"}`, samples: []fSample{{t: 1, f: 10}}},
					},
				},
				{
					name:          "NHCB series that already has le label is ignored",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests", "le", "custom"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
					},
					expectedCount: 0,
				},
				{
					name: "multiple samples per series with mid-series bucket layout change and builder reuse across series",
					queryMatchers: []*labels.Matcher{
						labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"),
					},
					classicSeries: []Series{},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "api"), []chunks.Sample{
							hSample{t: 1, h: makeNHCB([]float64{1.0, 2.0, 3.0}, []int64{1, 2, 3, 4})},
							hSample{t: 2, h: makeNHCB([]float64{1.0, 2.0, 3.0}, []int64{2, 4, 6, 8})},
							hSample{t: 3, h: makeNHCB([]float64{1.0, 5.0}, []int64{3, 7, 5})},
							hSample{t: 4, h: makeNHCB([]float64{1.0, 2.0, 3.0}, []int64{4, 5, 6, 7})},
						}),
						NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "web"), []chunks.Sample{
							hSample{t: 1, h: makeNHCB([]float64{1.0, 5.0}, []int64{5, 10, 15})},
							hSample{t: 2, h: makeNHCB([]float64{1.0, 5.0}, []int64{6, 12, 18})},
						}),
					},
					expectedCount:  8,
					expectedSuffix: "_bucket",
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_bucket", job="api", le="1.0"}`, samples: []fSample{{t: 1, f: 1}, {t: 2, f: 2}, {t: 3, f: 3}, {t: 4, f: 4}}},
						{labels: `{__name__="http_requests_bucket", job="api", le="2.0"}`, samples: []fSample{{t: 1, f: 3}, {t: 2, f: 6}, {t: 4, f: 9}}},
						{labels: `{__name__="http_requests_bucket", job="api", le="3.0"}`, samples: []fSample{{t: 1, f: 6}, {t: 2, f: 12}, {t: 4, f: 15}}},
						{labels: `{__name__="http_requests_bucket", job="api", le="+Inf"}`, samples: []fSample{{t: 1, f: 10}, {t: 2, f: 20}, {t: 3, f: 15}, {t: 4, f: 22}}},
						{labels: `{__name__="http_requests_bucket", job="api", le="5.0"}`, samples: []fSample{{t: 3, f: 10}}},
						{labels: `{__name__="http_requests_bucket", job="web", le="1.0"}`, samples: []fSample{{t: 1, f: 5}, {t: 2, f: 6}}},
						{labels: `{__name__="http_requests_bucket", job="web", le="5.0"}`, samples: []fSample{{t: 1, f: 15}, {t: 2, f: 18}}},
						{labels: `{__name__="http_requests_bucket", job="web", le="+Inf"}`, samples: []fSample{{t: 1, f: 30}, {t: 2, f: 36}}},
					},
				},
				{
					name:          "start timestamps are preserved",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{
							hSample{st: 10, t: 20, h: makeNHCB([]float64{1.0}, []int64{2, 3})},
							hSample{st: 25, t: 30, h: makeNHCB([]float64{1.0}, []int64{1, 1})},
						}),
					},
					expectedCount:  2,
					expectedSuffix: "_bucket",
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_bucket", le="1.0"}`, samples: []fSample{{st: 10, t: 20, f: 2}, {st: 25, t: 30, f: 1}}},
						{labels: `{__name__="http_requests_bucket", le="+Inf"}`, samples: []fSample{{st: 10, t: 20, f: 5}, {st: 25, t: 30, f: 2}}},
					},
				},
			},
		},
		{
			// Stored classic and NHCB series of the same histogram are not merged yet.
			// Each case asserts the current output so a fix has to update it.
			name: "collisions not yet handled",
			cases: []testCase{
				{
					// Should: return only the stored classic series.
					// Currently: returns the classic series and the converted one, with identical labels.
					// TODO: let stored classic shadow converted NHCB samples at the same timestamp.
					name:          "identical labelset and timestamp returns duplicate series",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_count", "job", "api"), []chunks.Sample{fSample{t: 1, f: 10}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "api"), []chunks.Sample{hSample{t: 1, h: makeNHCB([]float64{1.0}, []int64{50, 49})}}),
					},
					expectedCount: 2,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 1, f: 10}}},
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 1, f: 99}}},
					},
				},
				{
					// Should: return one series with samples t=1..4.
					// Currently: returns two series with identical labels, classic t=1..2 and converted t=3..4.
					// TODO: merge classic and converted samples across the migration cutover.
					name:          "disjoint timestamps across migration cutover returns two series",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_count", "job", "api"), []chunks.Sample{fSample{t: 1, f: 10}, fSample{t: 2, f: 20}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "api"), []chunks.Sample{
							hSample{t: 3, h: makeNHCB([]float64{1.0}, []int64{15, 15})},
							hSample{t: 4, h: makeNHCB([]float64{1.0}, []int64{20, 20})},
						}),
					},
					expectedCount: 2,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 1, f: 10}, {t: 2, f: 20}}},
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 3, f: 30}, {t: 4, f: 40}}},
					},
				},
				{
					// Should: return one series 10, 20, 30, keeping the live sample at t=2.
					// Currently: returns two series with identical labels, the classic one ending in a StaleNaN at t=2.
					// TODO: prefer a live sample over a StaleNaN at the same timestamp across the cutover.
					name:          "staleness marker and live sample at cutover timestamp returns two series",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_count", "job", "api"), []chunks.Sample{fSample{t: 1, f: 10}, fSample{t: 2, f: math.Float64frombits(value.StaleNaN)}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "api"), []chunks.Sample{
							hSample{t: 2, h: makeNHCB([]float64{1.0}, []int64{10, 10})},
							hSample{t: 3, h: makeNHCB([]float64{1.0}, []int64{15, 15})},
						}),
					},
					expectedCount: 2,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 1, f: 10}, {t: 2, f: math.Float64frombits(value.StaleNaN)}}},
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 2, f: 20}, {t: 3, f: 30}}},
					},
				},
				{
					// Should: return one series 10, 20, 40, dropping the delayed classic StaleNaN at t=3.
					// Currently: returns two series with identical labels, the classic one ending in a StaleNaN at t=3.
					// TODO: drop staleness markers of the old representation once the new one is active.
					name:          "delayed classic staleness marker after cutover returns two series",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_count")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_count", "job", "api"), []chunks.Sample{fSample{t: 1, f: 10}, fSample{t: 3, f: math.Float64frombits(value.StaleNaN)}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "api"), []chunks.Sample{
							hSample{t: 2, h: makeNHCB([]float64{1.0}, []int64{10, 10})},
							hSample{t: 4, h: makeNHCB([]float64{1.0}, []int64{20, 20})},
						}),
					},
					expectedCount: 2,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 1, f: 10}, {t: 3, f: math.Float64frombits(value.StaleNaN)}}},
						{labels: `{__name__="http_requests_count", job="api"}`, samples: []fSample{{t: 2, f: 20}, {t: 4, f: 40}}},
					},
				},
				{
					// Should: return the classic le="1" and le="+Inf" at t=1, and converted buckets only at t=2.
					// Currently: returns both bucket layouts at t=1, including le="+Inf" twice.
					// TODO: let stored classic shadow every bucket of the NHCB at the same timestamp.
					name:          "different le formatting at same timestamp returns both bucket layouts",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "1"), []chunks.Sample{fSample{t: 1, f: 5}}),
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "+Inf"), []chunks.Sample{fSample{t: 1, f: 10}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{
							hSample{t: 1, h: makeNHCB([]float64{1.0, 5.0}, []int64{5, 3, 2})},
							hSample{t: 2, h: makeNHCB([]float64{1.0, 5.0}, []int64{10, 6, 4})},
						}),
					},
					expectedCount: 5,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_bucket", le="1"}`, samples: []fSample{{t: 1, f: 5}}},
						{labels: `{__name__="http_requests_bucket", le="+Inf"}`, samples: []fSample{{t: 1, f: 10}}},
						{labels: `{__name__="http_requests_bucket", le="1.0"}`, samples: []fSample{{t: 1, f: 5}, {t: 2, f: 10}}},
						{labels: `{__name__="http_requests_bucket", le="5.0"}`, samples: []fSample{{t: 1, f: 8}, {t: 2, f: 16}}},
						{labels: `{__name__="http_requests_bucket", le="+Inf"}`, samples: []fSample{{t: 1, f: 10}, {t: 2, f: 20}}},
					},
				},
				{
					// Should: return le="5.0" only at t=2, since stored classic is active at t=1.
					// Currently: returns le="5.0" at t=1 and t=2.
					// TODO: shadow the whole NHCB group even when the le matcher selects no classic bucket.
					name:          "le matcher on a bucket missing from stored classic returns converted sample at shadowed timestamp",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"), labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, "5.0")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "1.0"), []chunks.Sample{fSample{t: 1, f: 5}}),
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "+Inf"), []chunks.Sample{fSample{t: 1, f: 10}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{
							hSample{t: 1, h: makeNHCB([]float64{1.0, 5.0}, []int64{5, 3, 2})},
							hSample{t: 2, h: makeNHCB([]float64{1.0, 5.0}, []int64{10, 6, 4})},
						}),
					},
					expectedCount: 1,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_bucket", le="5.0"}`, samples: []fSample{{t: 1, f: 8}, {t: 2, f: 16}}},
					},
				},
				{
					// Should: return one series per le, with le="5.0" ending in a StaleNaN at t=2.
					// Currently: returns le="1.0" and le="+Inf" twice, and le="5.0" never goes stale.
					// TODO: merge across the cutover and mark buckets dropped by classic as stale.
					name:          "NHCB to classic cutover returns both layouts without staleness",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					classicSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "1.0"), []chunks.Sample{fSample{t: 2, f: 12}}),
						NewListSeries(labels.FromStrings("__name__", "http_requests_bucket", "le", "+Inf"), []chunks.Sample{fSample{t: 2, f: 20}}),
					},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{
							hSample{t: 1, h: makeNHCB([]float64{1.0, 5.0}, []int64{5, 3, 2})},
						}),
					},
					expectedCount: 5,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_bucket", le="1.0"}`, samples: []fSample{{t: 2, f: 12}}},
						{labels: `{__name__="http_requests_bucket", le="+Inf"}`, samples: []fSample{{t: 2, f: 20}}},
						{labels: `{__name__="http_requests_bucket", le="1.0"}`, samples: []fSample{{t: 1, f: 5}}},
						{labels: `{__name__="http_requests_bucket", le="5.0"}`, samples: []fSample{{t: 1, f: 8}}},
						{labels: `{__name__="http_requests_bucket", le="+Inf"}`, samples: []fSample{{t: 1, f: 10}}},
					},
				},
			},
		},
		{
			// NHCB staleness markers and removed buckets are not converted to StaleNaN yet.
			// Each case asserts the current output so a fix has to update it.
			name: "staleness not yet handled",
			cases: []testCase{
				{
					// Should: end le="5.0" with a StaleNaN at t=2 and every series with a StaleNaN at t=3.
					// Currently: drops the staleness marker and the removed bucket, nothing goes stale.
					// TODO: emit StaleNaN on converted series for NHCB staleness markers and removed buckets.
					name:          "NHCB staleness marker and removed bucket are dropped",
					queryMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket")},
					nhcbSeries: []Series{
						NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{
							hSample{t: 1, h: makeNHCB([]float64{1.0, 5.0}, []int64{5, 3, 2})},
							hSample{t: 2, h: makeNHCB([]float64{1.0}, []int64{8, 7})},
							hSample{t: 3, h: &histogram.Histogram{Sum: math.Float64frombits(value.StaleNaN)}},
						}),
					},
					expectedCount: 3,
					expectedSamples: []seriesSamples{
						{labels: `{__name__="http_requests_bucket", le="1.0"}`, samples: []fSample{{t: 1, f: 5}, {t: 2, f: 8}}},
						{labels: `{__name__="http_requests_bucket", le="5.0"}`, samples: []fSample{{t: 1, f: 8}}},
						{labels: `{__name__="http_requests_bucket", le="+Inf"}`, samples: []fSample{{t: 1, f: 10}, {t: 2, f: 15}}},
					},
				},
			},
		},
	}

	for _, g := range groups {
		t.Run(g.name, func(t *testing.T) {
			for _, tc := range g.cases {
				t.Run(tc.name, func(t *testing.T) {
					mock := &nhcbMockQuerier{
						classicSeries:     tc.classicSeries,
						nhcbSeries:        tc.nhcbSeries,
						passthroughSeries: tc.passthroughSeries,
						nhcbErr:           tc.nhcbErr,
					}
					q := NewNativeHistogramsAsClassicQuerier(mock)

					ss := q.Select(context.Background(), false, nil, tc.queryMatchers...)
					var collected []Series
					for ss.Next() {
						s := ss.At()
						if tc.expectedSuffix != "" {
							require.Contains(t, s.Labels().Get(model.MetricNameLabel), tc.expectedSuffix)
						}
						collected = append(collected, s)
					}
					require.NoError(t, ss.Err())
					require.Len(t, collected, tc.expectedCount)

					if tc.expectedSamples != nil {
						// Iterate collected series after draining the SeriesSet to verify
						// that each series's sample slab remains valid across Next() calls
						// and that fSampleSeries.Iterator reuses an existing fSampleIterator.
						gotSamples := make([]seriesSamples, 0, len(collected))
						var it chunkenc.Iterator
						for _, s := range collected {
							it = s.Iterator(it)
							var samples []fSample
							for it.Next() == chunkenc.ValFloat {
								ts, v := it.At()
								require.Equal(t, ts, it.AtT())
								samples = append(samples, fSample{st: it.AtST(), t: ts, f: v})
							}
							require.NoError(t, it.Err())
							gotSamples = append(gotSamples, seriesSamples{labels: s.Labels().String(), samples: samples})

							// Also verify Seek on the same series using iterator reuse.
							if len(samples) > 0 {
								it = s.Iterator(it)
								mid := samples[len(samples)/2]
								require.Equal(t, chunkenc.ValFloat, it.Seek(mid.t))
								ts, v := it.At()
								require.Equal(t, mid.t, ts)
								require.Equal(t, math.Float64bits(mid.f), math.Float64bits(v))
								require.Equal(t, chunkenc.ValNone, it.Seek(samples[len(samples)-1].t+100))
								require.Panics(t, func() { it.AtHistogram(nil) })
								require.Panics(t, func() { it.AtFloatHistogram(nil) })
							}
						}
						testutil.RequireEqualWithOptions(t, tc.expectedSamples, gotSamples, []cmp.Option{cmp.AllowUnexported(seriesSamples{}, fSample{}), cmpopts.EquateNaNs()})
					}
				})
			}
		})
	}
}

func TestNativeHistogramsAsClassicQuerier_ConsistentOrder(t *testing.T) {
	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           16,
		Sum:             100.0,
		CustomValues:    []float64{1.0, 5.0, 10.0},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 4}},
		PositiveBuckets: []int64{2, 1, 2, 1},
	}

	mock := &nhcbMockQuerier{
		classicSeries: []Series{},
		nhcbSeries: []Series{
			NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "api"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
			NewListSeries(labels.FromStrings("__name__", "http_requests", "job", "web"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
		},
	}
	q := NewNativeHistogramsAsClassicQuerier(mock)

	// Run the same query multiple times and verify order is consistent.
	for range 5 {
		ss := q.Select(context.Background(), false, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"))
		var seriesLabels []string
		for ss.Next() {
			seriesLabels = append(seriesLabels, ss.At().Labels().String())
		}
		require.NoError(t, ss.Err())

		// 2 NHCB series × 4 buckets each (le=1.0, 5.0, 10.0, +Inf) = 8 series.
		require.Len(t, seriesLabels, 8)

		// Expect buckets for "api" job first (in le order), then "web" job (in le order).
		expectedOrder := []string{
			`{__name__="http_requests_bucket", job="api", le="1.0"}`,
			`{__name__="http_requests_bucket", job="api", le="5.0"}`,
			`{__name__="http_requests_bucket", job="api", le="10.0"}`,
			`{__name__="http_requests_bucket", job="api", le="+Inf"}`,
			`{__name__="http_requests_bucket", job="web", le="1.0"}`,
			`{__name__="http_requests_bucket", job="web", le="5.0"}`,
			`{__name__="http_requests_bucket", job="web", le="10.0"}`,
			`{__name__="http_requests_bucket", job="web", le="+Inf"}`,
		}
		require.Equal(t, expectedOrder, seriesLabels)
	}
}

func TestNativeHistogramsAsClassicQuerier_SortedSelect(t *testing.T) {
	// z_job sorts after le, so sorted order interleaves the buckets of both NHCB series.
	q := NewNativeHistogramsAsClassicQuerier(&nhcbMockQuerier{
		nhcbSeries: []Series{
			NewListSeries(labels.FromStrings("__name__", "http_requests", "z_job", "api"), []chunks.Sample{hSample{t: 1, h: makeNHCB([]float64{1.0, 5.0}, []int64{2, 3, 5})}}),
			NewListSeries(labels.FromStrings("__name__", "http_requests", "z_job", "web"), []chunks.Sample{hSample{t: 1, h: makeNHCB([]float64{1.0, 5.0}, []int64{2, 3, 5})}}),
		},
	})

	ss := q.Select(context.Background(), true, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"))
	var seriesLabels []string
	for ss.Next() {
		seriesLabels = append(seriesLabels, ss.At().Labels().String())
	}
	require.NoError(t, ss.Err())

	// Should: return series in labels.Compare order, as NewMergeQuerier and remote read require.
	// Currently: returns the buckets of each NHCB series together, in bucket boundary order.
	// TODO: sort converted bucket series across NHCB series when sortSeries is true.
	require.Equal(t, []string{
		`{__name__="http_requests_bucket", le="1.0", z_job="api"}`,
		`{__name__="http_requests_bucket", le="5.0", z_job="api"}`,
		`{__name__="http_requests_bucket", le="+Inf", z_job="api"}`,
		`{__name__="http_requests_bucket", le="1.0", z_job="web"}`,
		`{__name__="http_requests_bucket", le="5.0", z_job="web"}`,
		`{__name__="http_requests_bucket", le="+Inf", z_job="web"}`,
	}, seriesLabels)
}

func TestNativeHistogramsAsClassicQuerier_FloatHistogram(t *testing.T) {
	fhNHCB := &histogram.FloatHistogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           15,
		Sum:             150.0,
		CustomValues:    []float64{1.0, 5.0},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
		PositiveBuckets: []float64{3, 5, 7},
	}

	mock := &nhcbMockQuerier{
		classicSeries: []Series{},
		nhcbSeries: []Series{
			NewListSeries(labels.FromStrings("__name__", "latency"), []chunks.Sample{fhSample{t: 1, fh: fhNHCB}}),
		},
	}
	q := NewNativeHistogramsAsClassicQuerier(mock)

	ss := q.Select(context.Background(), false, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "latency_bucket"))
	var count int
	for ss.Next() {
		count++
	}
	require.NoError(t, ss.Err())
	require.Equal(t, 3, count)
}

// makeNHCB builds a custom buckets histogram from per-bucket counts, the last
// count being the +Inf bucket.
func makeNHCB(customValues []float64, counts []int64) *histogram.Histogram {
	deltas := make([]int64, len(counts))
	var total uint64
	var prev int64
	for i, c := range counts {
		deltas[i] = c - prev
		prev = c
		total += uint64(c)
	}
	return &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           total,
		Sum:             float64(total),
		CustomValues:    customValues,
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: uint32(len(counts))}},
		PositiveBuckets: deltas,
	}
}

// seriesSamples is a series' labels and float samples, in the order returned.
type seriesSamples struct {
	labels  string
	samples []fSample
}

type nhcbMockQuerier struct {
	classicSeries     []Series
	nhcbSeries        []Series
	passthroughSeries []Series // For non-histogram queries

	// For error/warning injection in tests.
	classicErr   error
	nhcbErr      error
	nhcbWarnings annotations.Annotations
}

func (m *nhcbMockQuerier) Select(_ context.Context, _ bool, _ *SelectHints, matchers ...*labels.Matcher) SeriesSet {
	for _, matcher := range matchers {
		if matcher.Name != model.MetricNameLabel {
			continue
		}
		// Check if this is a histogram suffix query (classic histogram query)
		if strings.HasSuffix(matcher.Value, "_bucket") ||
			strings.HasSuffix(matcher.Value, "_count") ||
			strings.HasSuffix(matcher.Value, "_sum") {
			if m.classicErr != nil {
				return ErrSeriesSet(m.classicErr)
			}
			var matched []Series
			for _, s := range m.classicSeries {
				if matchesAll(s.Labels(), matchers) {
					matched = append(matched, s)
				}
			}
			return NewMockSeriesSet(matched...)
		}
		// If passthroughSeries is set, use it for non-histogram metric queries
		if len(m.passthroughSeries) > 0 {
			return NewMockSeriesSet(m.passthroughSeries...)
		}
		// Base metric name query - return NHCB series
		if m.nhcbErr != nil {
			return ErrSeriesSet(m.nhcbErr)
		}
		var matched []Series
		for _, s := range m.nhcbSeries {
			if matchesAll(s.Labels(), matchers) {
				matched = append(matched, s)
			}
		}
		return &mockSeriesSet{idx: -1, series: matched, warnings: m.nhcbWarnings}
	}
	return NewMockSeriesSet()
}

func (*nhcbMockQuerier) LabelValues(context.Context, string, *LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, nil
}

func (*nhcbMockQuerier) LabelNames(context.Context, *LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, nil
}

func (*nhcbMockQuerier) Close() error {
	return nil
}

func matchesAll(lset labels.Labels, matchers []*labels.Matcher) bool {
	for _, m := range matchers {
		if !m.Matches(lset.Get(m.Name)) {
			return false
		}
	}
	return true
}

// deferredErrSeriesSet returns series normally but reports a non-nil error only
// after Next() has been exhausted. This lets the pre-iteration Err() check pass
// while still exercising error paths that are evaluated after draining the set.
type deferredErrSeriesSet struct {
	series    []Series
	idx       int
	err       error
	exhausted bool
}

func newDeferredErrSeriesSet(err error, series ...Series) SeriesSet {
	return &deferredErrSeriesSet{idx: -1, series: series, err: err}
}

func (s *deferredErrSeriesSet) Next() bool {
	s.idx++
	if s.idx >= len(s.series) {
		s.exhausted = true
		return false
	}
	return true
}

func (s *deferredErrSeriesSet) At() Series { return s.series[s.idx] }

func (s *deferredErrSeriesSet) Err() error {
	if s.exhausted {
		return s.err
	}
	return nil
}

func (*deferredErrSeriesSet) Warnings() annotations.Annotations { return nil }

// nhcbSetQuerier routes suffix queries (_bucket/_count/_sum) to classicSet and
// all other queries to nhcbSet. This lets tests inject arbitrary SeriesSet
// implementations for either path without duplicating routing logic.
type nhcbSetQuerier struct {
	classicSet SeriesSet
	nhcbSet    SeriesSet
}

func (m *nhcbSetQuerier) Select(_ context.Context, _ bool, _ *SelectHints, matchers ...*labels.Matcher) SeriesSet {
	for _, matcher := range matchers {
		if matcher.Name == model.MetricNameLabel {
			if strings.HasSuffix(matcher.Value, "_bucket") ||
				strings.HasSuffix(matcher.Value, "_count") ||
				strings.HasSuffix(matcher.Value, "_sum") {
				return m.classicSet
			}
			return m.nhcbSet
		}
	}
	return NewMockSeriesSet()
}

func (*nhcbSetQuerier) LabelValues(context.Context, string, *LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, nil
}

func (*nhcbSetQuerier) LabelNames(context.Context, *LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, nil
}

func (*nhcbSetQuerier) Close() error { return nil }

func TestNativeHistogramsAsClassicQuerier_ErrorPropagation(t *testing.T) {
	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           3,
		Sum:             10.0,
		CustomValues:    []float64{1.0},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
		PositiveBuckets: []int64{1, 1},
	}
	testError := errors.New("storage error")
	iteratorErrorSeries := NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}})
	it := iteratorErrorSeries.Iterator(nil)
	iteratorErrorSeries.SampleIteratorFn = func(chunkenc.Iterator) chunkenc.Iterator {
		return sampleErrorIterator{Iterator: it, err: testError}
	}

	tests := []struct {
		name    string
		querier Querier
	}{
		{
			name: "classic set immediate error",
			querier: &nhcbMockQuerier{
				classicErr: testError,
				nhcbSeries: []Series{
					NewListSeries(labels.FromStrings("__name__", "http_requests"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
				},
			},
		},
		{
			name: "nhcb set immediate error",
			querier: &nhcbMockQuerier{
				classicSeries: []Series{},
				nhcbErr:       testError,
			},
		},
		{
			name: "sample iterator error after a valid histogram",
			querier: &nhcbMockQuerier{
				nhcbSeries: []Series{iteratorErrorSeries},
			},
		},
		{
			// The nhcb set's Err() is nil initially (passes the pre-check) but
			// becomes non-nil once Next() is exhausted, exercising the error
			// path inside nhcbToClassicSeriesSet.Next().
			name: "nhcb set error during iteration inside nhcbToClassicSeriesSet",
			querier: &nhcbSetQuerier{
				classicSet: NewMockSeriesSet(),
				nhcbSet:    newDeferredErrSeriesSet(testError),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := NewNativeHistogramsAsClassicQuerier(tc.querier)
			ss := q.Select(context.Background(), false, nil,
				labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"))
			for ss.Next() {
			}
			require.ErrorIs(t, ss.Err(), testError)
		})
	}
}

type sampleErrorIterator struct {
	chunkenc.Iterator
	err error
}

func (it sampleErrorIterator) Err() error { return it.err }

func TestNativeHistogramsAsClassicQuerier_Cancellation(t *testing.T) {
	const numSamples = 64
	h := makeNHCB([]float64{1, 2}, []int64{1, 2, 1})
	tests := []struct {
		name        string
		suffix      string
		le          string
		cancelAfter int
	}{
		{name: "before iteration", suffix: "_count", cancelAfter: 0},
		{name: "during conversion", suffix: "_bucket", cancelAfter: 3},
		{name: "rejected buckets", suffix: "_bucket", le: "99", cancelAfter: 3},
		{name: "before materialization", suffix: "_sum", cancelAfter: numSamples + 1},
		{name: "between output series", suffix: "_bucket", cancelAfter: -1},
	}
	for _, histogramType := range []struct {
		name  string
		float bool
	}{
		{name: "NHCB"},
		{name: "float-NHCB", float: true},
	} {
		t.Run(histogramType.name, func(t *testing.T) {
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					samples := make([]chunks.Sample, numSamples)
					for i := range samples {
						if histogramType.float {
							samples[i] = fhSample{st: 1, t: int64(i + 2), fh: h.ToFloat(nil)}
						} else {
							samples[i] = hSample{st: 1, t: int64(i + 2), h: h}
						}
					}
					series := NewListSeries(labels.FromStrings("__name__", "latency"), samples)
					it := &cancelingHistogramIterator{Iterator: series.Iterator(nil), cancel: cancel, cancelAfter: tc.cancelAfter}
					series.SampleIteratorFn = func(chunkenc.Iterator) chunkenc.Iterator { return it }
					q := NewNativeHistogramsAsClassicQuerier(&nhcbMockQuerier{nhcbSeries: []Series{series}})
					matchers := []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "latency"+tc.suffix)}
					if tc.le != "" {
						matchers = append(matchers, labels.MustNewMatcher(labels.MatchEqual, labels.BucketLabel, tc.le))
					}
					ss := q.Select(ctx, false, nil, matchers...)
					if tc.cancelAfter == 0 {
						cancel()
					}
					if tc.cancelAfter == -1 {
						require.True(t, ss.Next())
						cancel()
					}
					require.False(t, ss.Next(), "cancelled conversion must not publish another series")
					require.ErrorIs(t, ss.Err(), context.Canceled)
					if tc.cancelAfter >= 0 {
						require.Equal(t, tc.cancelAfter, it.calls, "cancelled conversion must stop advancing the history")
					}
					require.False(t, ss.Next())
					require.ErrorIs(t, ss.Err(), context.Canceled)
				})
			}
		})
	}
}

type cancelingHistogramIterator struct {
	chunkenc.Iterator
	cancel      context.CancelFunc
	cancelAfter int
	calls       int
}

func (it *cancelingHistogramIterator) Next() chunkenc.ValueType {
	v := it.Iterator.Next()
	it.calls++
	if it.calls == it.cancelAfter {
		it.cancel()
	}
	return v
}

func TestNativeHistogramsAsClassicQuerier_WarningPropagation(t *testing.T) {
	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           3,
		Sum:             10.0,
		CustomValues:    []float64{1.0},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
		PositiveBuckets: []int64{1, 1},
	}
	nhcbSeries := NewListSeries(
		labels.FromStrings("__name__", "http_requests"),
		[]chunks.Sample{hSample{t: 1, h: nhcb}},
	)

	t.Run("nhcb set warnings propagate", func(t *testing.T) {
		warn := annotations.New().Add(errors.New("nhcb warning"))
		q := NewNativeHistogramsAsClassicQuerier(&nhcbMockQuerier{
			classicSeries: []Series{},
			nhcbSeries:    []Series{nhcbSeries},
			nhcbWarnings:  warn,
		})

		ss := q.Select(context.Background(), false, nil,
			labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_bucket"))
		for ss.Next() {
		}
		require.NoError(t, ss.Err())
		require.Equal(t, warn, ss.Warnings())
	})

	t.Run("non-histogram passthrough preserves warnings", func(t *testing.T) {
		warn := annotations.New().Add(errors.New("passthrough warning"))
		series := []Series{NewListSeries(labels.FromStrings("__name__", "my_gauge"), []chunks.Sample{fSample{t: 1, f: 1}})}
		q := NewNativeHistogramsAsClassicQuerier(&nhcbSetQuerier{
			nhcbSet: &mockSeriesSet{idx: -1, series: series, warnings: warn},
		})

		ss := q.Select(context.Background(), false, nil,
			labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "my_gauge"))
		for ss.Next() {
		}
		require.NoError(t, ss.Err())
		require.Equal(t, warn, ss.Warnings())
	})
}

func TestNativeHistogramsAsClassicQuerier_SelectWithMaxSeries(t *testing.T) {
	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           3,
		Sum:             10.0,
		CustomValues:    []float64{1.0},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
		PositiveBuckets: []int64{1, 1},
	}

	t.Run("histogram suffix clears cap so NHCB series past float series are not dropped", func(t *testing.T) {
		// Child 0 holds two plain float series exceeding maxSeries=1; child 1 holds
		// the only NHCB series. Without clearing selectcap, MergeQuerier would
		// truncate at child 0's float series and nhcbToClassicSeriesSet would yield 0.
		q0 := &mockQuerier{toReturn: []Series{
			NewListSeries(labels.FromStrings("__name__", "http_requests", "instance", "a"), []chunks.Sample{fSample{t: 1, f: 1}}),
			NewListSeries(labels.FromStrings("__name__", "http_requests", "instance", "b"), []chunks.Sample{fSample{t: 1, f: 2}}),
		}}
		q1 := &mockQuerier{toReturn: []Series{
			NewListSeries(labels.FromStrings("__name__", "http_requests", "instance", "c"), []chunks.Sample{hSample{t: 1, h: nhcb}}),
		}}
		merged := NewMergeQuerier([]Querier{q0, q1}, nil, ChainedSeriesMerge)
		q := NewNativeHistogramsAsClassicQuerier(merged)

		ctx := selectcap.WithMaxSeries(t.Context(), 1)
		ss := q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "http_requests_sum"))
		var converted []labels.Labels
		for ss.Next() {
			if ss.At().Labels().Get("__name__") == "http_requests_sum" {
				converted = append(converted, ss.At().Labels())
			}
		}
		require.NoError(t, ss.Err())
		testutil.RequireEqual(t, []labels.Labels{
			labels.FromStrings("__name__", "http_requests_sum", "instance", "c"),
		}, converted)
		// Both children were queried sorted (cap cleared) for classicSet and nhcbSet.
		require.Equal(t, []bool{true, true}, q0.sortedSeriesRequested)
		require.Equal(t, []bool{true, true}, q1.sortedSeriesRequested)
	})

	t.Run("non-histogram metric preserves cap", func(t *testing.T) {
		q0 := &mockQuerier{toReturn: []Series{
			NewListSeries(labels.FromStrings("__name__", "target_info", "instance", "b"), []chunks.Sample{fSample{t: 1, f: 1}}),
			NewListSeries(labels.FromStrings("__name__", "target_info", "instance", "a"), []chunks.Sample{fSample{t: 1, f: 1}}),
		}}
		q1 := &mockQuerier{toReturn: []Series{
			NewListSeries(labels.FromStrings("__name__", "target_info", "instance", "c"), []chunks.Sample{fSample{t: 1, f: 1}}),
		}}
		merged := NewMergeQuerier([]Querier{q0, q1}, nil, ChainedSeriesMerge)
		q := NewNativeHistogramsAsClassicQuerier(merged)

		ctx := selectcap.WithMaxSeries(t.Context(), 1)
		ss := q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "target_info"))
		count := 0
		for ss.Next() {
			count++
		}
		require.NoError(t, ss.Err())
		require.Equal(t, 2, count)
		require.Equal(t, []bool{false}, q0.sortedSeriesRequested)
		require.Empty(t, q1.sortedSeriesRequested)
	})
}

// seriesHintMockQuerier wraps nhcbMockQuerier to record received hints and strip
// samples when hints.Func == "series", mirroring TSDB's labels-only selects.
type seriesHintMockQuerier struct {
	*nhcbMockQuerier
	receivedHints []*SelectHints
}

func (m *seriesHintMockQuerier) Select(ctx context.Context, sortSeries bool, hints *SelectHints, matchers ...*labels.Matcher) SeriesSet {
	if hints != nil {
		copied := *hints
		m.receivedHints = append(m.receivedHints, &copied)
	} else {
		m.receivedHints = append(m.receivedHints, nil)
	}
	ss := m.nhcbMockQuerier.Select(ctx, sortSeries, hints, matchers...)
	if hints == nil || hints.Func != "series" {
		return ss
	}
	var labelsOnly []Series
	for ss.Next() {
		labelsOnly = append(labelsOnly, NewListSeries(ss.At().Labels(), nil))
	}
	if err := ss.Err(); err != nil {
		return ErrSeriesSet(err)
	}
	return NewMockSeriesSet(labelsOnly...)
}

func TestNativeHistogramsAsClassicQuerier_SelectSeriesHint(t *testing.T) {
	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           3,
		Sum:             10.0,
		CustomValues:    []float64{1.0},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
		PositiveBuckets: []int64{1, 1},
	}

	classicSeries := NewListSeries(
		labels.FromStrings("__name__", "http_requests_count", "instance", "classic"),
		[]chunks.Sample{fSample{t: 1, f: 5}},
	)
	nhcbSeries := NewListSeries(
		labels.FromStrings("__name__", "http_requests", "instance", "nhcb"),
		[]chunks.Sample{hSample{t: 1, h: nhcb}},
	)
	targetInfoSeries := NewListSeries(
		labels.FromStrings("__name__", "target_info", "instance", "a"),
		[]chunks.Sample{fSample{t: 1, f: 1}},
	)

	for _, tc := range []struct {
		name              string
		metricName        string
		classicSeries     []Series
		nhcbSeries        []Series
		passthroughSeries []Series
		hintFunc          string
		wantLabels        []labels.Labels
		wantHintFuncs     []string
	}{
		{
			// Classic series keep Func="series" (skipping samples), while the NHCB
			// select clears it so conversion can read histogram samples.
			name:          "histogram suffix clears series hint on NHCB select",
			metricName:    "http_requests_count",
			classicSeries: []Series{classicSeries},
			nhcbSeries:    []Series{nhcbSeries},
			hintFunc:      "series",
			wantLabels: []labels.Labels{
				labels.FromStrings("__name__", "http_requests_count", "instance", "classic"),
				labels.FromStrings("__name__", "http_requests_count", "instance", "nhcb"),
			},
			wantHintFuncs: []string{"series", ""},
		},
		{
			// Non-series hints pass through unchanged to both classic and NHCB selects.
			name:          "histogram suffix preserves non-series hint",
			metricName:    "http_requests_count",
			classicSeries: []Series{classicSeries},
			nhcbSeries:    []Series{nhcbSeries},
			hintFunc:      "rate",
			wantLabels: []labels.Labels{
				labels.FromStrings("__name__", "http_requests_count", "instance", "classic"),
				labels.FromStrings("__name__", "http_requests_count", "instance", "nhcb"),
			},
			wantHintFuncs: []string{"rate", "rate"},
		},
		{
			// Non-histogram selects bypass conversion and preserve Func="series".
			name:              "non-histogram metric preserves series hint",
			metricName:        "target_info",
			passthroughSeries: []Series{targetInfoSeries},
			hintFunc:          "series",
			wantLabels: []labels.Labels{
				labels.FromStrings("__name__", "target_info", "instance", "a"),
			},
			wantHintFuncs: []string{"series"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &seriesHintMockQuerier{
				nhcbMockQuerier: &nhcbMockQuerier{
					classicSeries:     tc.classicSeries,
					nhcbSeries:        tc.nhcbSeries,
					passthroughSeries: tc.passthroughSeries,
				},
			}
			q := NewNativeHistogramsAsClassicQuerier(mock)

			hints := &SelectHints{Start: 0, End: 10, Func: tc.hintFunc}
			ss := q.Select(t.Context(), false, hints,
				labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, tc.metricName))
			var got []labels.Labels
			for ss.Next() {
				got = append(got, ss.At().Labels())
			}
			require.NoError(t, ss.Err())
			testutil.RequireEqual(t, tc.wantLabels, got)

			// Caller hints must not be mutated in place.
			require.Equal(t, tc.hintFunc, hints.Func)

			wantHints := make([]*SelectHints, len(tc.wantHintFuncs))
			for i, fn := range tc.wantHintFuncs {
				wantHints[i] = &SelectHints{Start: 0, End: 10, Func: fn}
			}
			require.Equal(t, wantHints, mock.receivedHints)
		})
	}
}
