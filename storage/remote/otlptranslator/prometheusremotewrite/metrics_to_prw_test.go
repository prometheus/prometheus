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
// Provenance-includes-location: https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/95e8f8fdc2a9dc87230406c9a3cf02be4fd68bea/pkg/translator/prometheusremotewrite/metrics_to_prw_test.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: Copyright The OpenTelemetry Authors.

package prometheusremotewrite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/common/model"
	"github.com/prometheus/otlptranslator"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/teststorage"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestPrometheusConverter_Reset(t *testing.T) {
	t.Run("isolates requests", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		metrics := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
		metric := metrics.AppendEmpty()
		metric.SetName("test_gauge")
		dataPoint := metric.SetEmptyGauge().DataPoints().AppendEmpty()
		dataPoint.SetTimestamp(pcommon.NewTimestampFromTime(time.Unix(0, 0)))
		dataPoint.SetIntValue(1)
		dataPoint.Attributes().PutStr("foo.bar", "value")

		converter := NewPrometheusConverter(nil)
		for _, tc := range []struct {
			name           string
			allowUTF8      bool
			labelName      string
			otherLabelName string
		}{
			{
				name:           "escaped labels",
				labelName:      "foo_bar",
				otherLabelName: "foo.bar",
			},
			{
				name:           "UTF-8 labels",
				allowUTF8:      true,
				labelName:      "foo.bar",
				otherLabelName: "foo_bar",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				appendable := teststorage.NewAppendable()
				appender := appendable.AppenderV2(t.Context())
				converter.Reset(appender)

				annots, err := converter.FromMetrics(t.Context(), request.Metrics(), Settings{
					AllowUTF8:         tc.allowUTF8,
					DisableTargetInfo: true,
				})
				require.NoError(t, err)
				require.Empty(t, annots)
				require.NoError(t, appender.Commit())

				samples := appendable.ResultSamples()
				require.Len(t, samples, 1)
				require.Equal(t, "value", samples[0].L.Get(tc.labelName))
				require.False(t, samples[0].L.Has(tc.otherLabelName))

				converter.Reset(nil)
			})
		}
	})

	t.Run("clears request state", func(t *testing.T) {
		converter := NewPrometheusConverter(&noOpAppender{})
		converter.everyN = everyNTimes{n: 128, i: 1, err: context.Canceled}
		converter.scratchBuilder.Add("request_label", "request_value")
		converter.exemplarBuilder.Add("request_label", "request_value")
		converter.builder.Set("request_label", "request_value")
		converter.seenTargetInfo = map[targetInfoKey]struct{}{{}: {}}
		converter.resourceLabels = &cachedResourceLabels{jobLabel: "request_job"}
		converter.scopeLabels = &cachedScopeLabels{scopeName: "request_scope"}
		converter.labelNamer = otlptranslator.LabelNamer{UTF8Allowed: true}
		converter.sanitizedLabels["request_label"] = "request_label"
		converter.collisionAnnots = annotations.Annotations{"request": errors.New("request annotation")}
		converter.recordedCollisions = map[string]struct{}{"request_label": {}}
		converter.collisionSource = collisionFromResource

		converter.Reset(nil)

		require.Equal(t, PrometheusConverter{
			sanitizedLabels: map[string]string{},
		}, *converter)
	})

	t.Run("drops large label cache", func(t *testing.T) {
		converter := NewPrometheusConverter(&noOpAppender{})
		for i := range maxSanitizedLabels + 1 {
			label := fmt.Sprintf("request_label_%d", i)
			converter.sanitizedLabels[label] = label
		}

		converter.Reset(nil)
		require.Nil(t, converter.sanitizedLabels)

		converter.Reset(&noOpAppender{})
		require.NotNil(t, converter.sanitizedLabels)
		require.Empty(t, converter.sanitizedLabels)
	})
}

func TestFromMetrics(t *testing.T) {
	t.Run("Successful", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			settings    Settings
			temporality pmetric.AggregationTemporality
		}{
			{
				name:        "Default with cumulative temporality",
				settings:    Settings{},
				temporality: pmetric.AggregationTemporalityCumulative,
			},
			{
				name: "Default with delta temporality",
				settings: Settings{
					AllowDeltaTemporality: true,
				},
				temporality: pmetric.AggregationTemporalityDelta,
			},
			{
				name: "Keep identifying attributes",
				settings: Settings{
					KeepIdentifyingResourceAttributes: true,
				},
				temporality: pmetric.AggregationTemporalityCumulative,
			},
			{
				name: "Add metric suffixes with cumulative temporality",
				settings: Settings{
					AddMetricSuffixes: true,
				},
				temporality: pmetric.AggregationTemporalityCumulative,
			},
			{
				name: "Add metric suffixes with delta temporality",
				settings: Settings{
					AddMetricSuffixes:     true,
					AllowDeltaTemporality: true,
				},
				temporality: pmetric.AggregationTemporalityDelta,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				appTest := teststorage.NewAppendable()
				app := appTest.AppenderV2(t.Context())
				converter := NewPrometheusConverter(app)
				payload, wantPromMetrics := createExportRequest(5, 128, 128, 2, 0, tc.settings, tc.temporality)
				seenFamilyNames := map[string]struct{}{}
				for _, wantMetric := range wantPromMetrics {
					if _, exists := seenFamilyNames[wantMetric.familyName]; exists {
						continue
					}
					if wantMetric.familyName == "target_info" {
						continue
					}

					seenFamilyNames[wantMetric.familyName] = struct{}{}
				}

				annots, err := converter.FromMetrics(
					context.Background(),
					payload.Metrics(),
					tc.settings,
				)
				require.NoError(t, err)
				require.Empty(t, annots)

				require.NoError(t, app.Commit())

				got := appTest.ResultSamples()
				require.Len(t, got, 1536+1) // +1 for the target_info.

				tgtInfoCount := 0
				for _, s := range got {
					lbls := s.L
					if lbls.Get(labels.MetricName) == "target_info" {
						tgtInfoCount++
						require.Equal(t, "test-namespace/test-service", lbls.Get("job"))
						require.Equal(t, "id1234", lbls.Get("instance"))
						if tc.settings.KeepIdentifyingResourceAttributes {
							require.Equal(t, "test-service", lbls.Get("service_name"))
							require.Equal(t, "test-namespace", lbls.Get("service_namespace"))
							require.Equal(t, "id1234", lbls.Get("service_instance_id"))
						} else {
							require.False(t, lbls.Has("service_name"))
							require.False(t, lbls.Has("service_namespace"))
							require.False(t, lbls.Has("service_instance_id"))
						}
					}
				}
				require.Equal(t, 1, tgtInfoCount)
			})
		}
	})

	for _, convertHistogramsToNHCB := range []bool{false, true} {
		t.Run(fmt.Sprintf("successful/convertHistogramsToNHCB=%v", convertHistogramsToNHCB), func(t *testing.T) {
			request := pmetricotlp.NewExportRequest()
			rm := request.Metrics().ResourceMetrics().AppendEmpty()
			generateAttributes(rm.Resource().Attributes(), "resource", 10)

			metrics := rm.ScopeMetrics().AppendEmpty().Metrics()
			ts := pcommon.NewTimestampFromTime(time.Now())

			m := metrics.AppendEmpty()
			m.SetEmptyHistogram()
			m.SetName("histogram-1")
			m.Histogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
			h := m.Histogram().DataPoints().AppendEmpty()
			h.SetTimestamp(ts)

			h.SetCount(15)
			h.SetSum(155)
			// The last bucket is the (1.123, +Inf] overflow bucket. It has to be
			// counted for count to equal the sum of bucket_counts, which OTLP
			// requires and which sum=155 is only possible with.
			h.BucketCounts().FromRaw([]uint64{3, 11, 1})
			h.ExplicitBounds().FromRaw([]float64{0.124, 1.123})

			generateAttributes(h.Attributes(), "series", 1)

			appTest := teststorage.NewAppendable()
			app := appTest.AppenderV2(t.Context())
			converter := NewPrometheusConverter(app)
			annots, err := converter.FromMetrics(
				context.Background(),
				request.Metrics(),
				Settings{ConvertHistogramsToNHCB: convertHistogramsToNHCB},
			)
			require.NoError(t, err)
			require.Empty(t, annots)
			require.NoError(t, app.Commit())

			expectedSamples := []sample{
				{
					MF: "histogram_1", M: metadata.Metadata{Type: model.MetricTypeHistogram},
					L: labels.FromStrings("__name__", "histogram_1_sum", "series_name_1", "value-1"),
					T: ts.AsTime().UnixMilli(), V: 155,
				},
				{
					MF: "histogram_1", M: metadata.Metadata{Type: model.MetricTypeHistogram},
					L: labels.FromStrings("__name__", "histogram_1_count", "series_name_1", "value-1"),
					T: ts.AsTime().UnixMilli(), V: 15,
				},
				{
					MF: "histogram_1", M: metadata.Metadata{Type: model.MetricTypeHistogram},
					L: labels.FromStrings("__name__", "histogram_1_bucket", "le", "0.124", "series_name_1", "value-1"),
					T: ts.AsTime().UnixMilli(), V: 3,
				},
				{
					MF: "histogram_1", M: metadata.Metadata{Type: model.MetricTypeHistogram},
					L: labels.FromStrings("__name__", "histogram_1_bucket", "le", "1.123", "series_name_1", "value-1"),
					T: ts.AsTime().UnixMilli(), V: 14,
				},
				{
					MF: "histogram_1", M: metadata.Metadata{Type: model.MetricTypeHistogram},
					L: labels.FromStrings("__name__", "histogram_1_bucket", "le", "+Inf", "series_name_1", "value-1"),
					T: ts.AsTime().UnixMilli(), V: 15,
				},
			}
			if convertHistogramsToNHCB {
				expectedSamples = []sample{
					{
						MF: "histogram_1", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "histogram_1", "series_name_1", "value-1"),
						T: ts.AsTime().UnixMilli(), H: &histogram.Histogram{
							Schema: -53, Count: 15, Sum: 155,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
							PositiveBuckets: []int64{3, 8, -10},
							CustomValues:    []float64{0.124, 1.123},
						},
					},
				}
			}
			// Every expected native histogram here must be one the appender would
			// accept; otherwise the expectation is unreachable.
			for _, es := range expectedSamples {
				if es.H != nil {
					require.NoError(t, es.H.Validate(), "expected histogram for %s does not validate", es.L)
				}
			}
			teststorage.RequireEqual(t, expectedSamples, appTest.ResultSamples())
		})
	}

	t.Run("context cancellation", func(t *testing.T) {
		settings := Settings{}
		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		ctx, cancel := context.WithCancel(context.Background())
		// Verify that converter.FromMetrics respects cancellation.
		cancel()
		payload, _ := createExportRequest(5, 128, 128, 2, 0, settings, pmetric.AggregationTemporalityCumulative)

		annots, err := converter.FromMetrics(ctx, payload.Metrics(), settings)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, annots)
	})

	t.Run("context timeout", func(t *testing.T) {
		settings := Settings{}
		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		// Verify that converter.FromMetrics respects timeout.
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		t.Cleanup(cancel)
		payload, _ := createExportRequest(5, 128, 128, 2, 0, settings, pmetric.AggregationTemporalityCumulative)

		annots, err := converter.FromMetrics(ctx, payload.Metrics(), settings)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Empty(t, annots)
	})

	t.Run("exponential histogram warnings for zero count and non-zero sum", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		generateAttributes(rm.Resource().Attributes(), "resource", 10)

		metrics := rm.ScopeMetrics().AppendEmpty().Metrics()
		ts := pcommon.NewTimestampFromTime(time.Now())

		for i := 1; i <= 10; i++ {
			m := metrics.AppendEmpty()
			m.SetEmptyExponentialHistogram()
			m.SetName(fmt.Sprintf("histogram-%d", i))
			m.ExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
			h := m.ExponentialHistogram().DataPoints().AppendEmpty()
			h.SetTimestamp(ts)

			h.SetCount(0)
			h.SetSum(155)

			generateAttributes(h.Attributes(), "series", 10)
		}

		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		annots, err := converter.FromMetrics(context.Background(), request.Metrics(), Settings{})
		require.NoError(t, err)
		require.NotEmpty(t, annots)
		ws, infos := annots.AsStrings("", 0, 0)
		require.Empty(t, infos)
		require.Equal(t, []string{
			"exponential histogram data point has zero count, but non-zero sum: 155.000000",
		}, ws)
	})

	t.Run("explicit histogram to NHCB warnings for zero count and non-zero sum", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		generateAttributes(rm.Resource().Attributes(), "resource", 10)

		metrics := rm.ScopeMetrics().AppendEmpty().Metrics()
		ts := pcommon.NewTimestampFromTime(time.Now())

		for i := 1; i <= 10; i++ {
			m := metrics.AppendEmpty()
			m.SetEmptyHistogram()
			m.SetName(fmt.Sprintf("histogram-%d", i))
			m.Histogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
			h := m.Histogram().DataPoints().AppendEmpty()
			h.SetTimestamp(ts)

			h.SetCount(0)
			h.SetSum(155)

			generateAttributes(h.Attributes(), "series", 10)
		}

		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		annots, err := converter.FromMetrics(
			context.Background(),
			request.Metrics(),
			Settings{ConvertHistogramsToNHCB: true},
		)
		require.NoError(t, err)
		require.NotEmpty(t, annots)
		ws, infos := annots.AsStrings("", 0, 0)
		require.Empty(t, infos)
		require.Equal(t, []string{
			"histogram data point has zero count, but non-zero sum: 155.000000",
		}, ws)
	})

	t.Run("histogram without sum", func(t *testing.T) {
		ts := pcommon.NewTimestampFromTime(time.Unix(100, 0))
		tsMs := ts.AsTime().UnixMilli()

		for _, tc := range []struct {
			name               string
			settings           Settings
			buildMetrics       func(pmetric.MetricSlice)
			wantSamples        []sample
			wantWarnings       []string
			wantWarningCatCnts map[WarningCategory]int
		}{
			{
				name: "exponential histogram drops missing sum and keeps valid and stale points",
				buildMetrics: func(ms pmetric.MetricSlice) {
					m := ms.AppendEmpty()
					m.SetName("exp_hist")
					eh := m.SetEmptyExponentialHistogram()
					eh.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

					missing := eh.DataPoints().AppendEmpty()
					missing.SetTimestamp(ts)
					missing.SetCount(2)
					missing.SetScale(1)
					missing.Positive().BucketCounts().FromRaw([]uint64{2})
					missing.Attributes().PutStr("kind", "missing")

					valid := eh.DataPoints().AppendEmpty()
					valid.SetTimestamp(ts)
					valid.SetCount(2)
					valid.SetSum(0)
					valid.SetScale(1)
					valid.Positive().BucketCounts().FromRaw([]uint64{1})
					valid.Negative().BucketCounts().FromRaw([]uint64{1})
					valid.Attributes().PutStr("kind", "zero_sum")

					stale := eh.DataPoints().AppendEmpty()
					stale.SetTimestamp(ts)
					stale.SetScale(1)
					stale.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
					stale.Attributes().PutStr("kind", "stale")
				},
				wantSamples: []sample{
					{
						MF: "exp_hist", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "exp_hist", "kind", "zero_sum"),
						T: tsMs,
						H: &histogram.Histogram{
							Count:           2,
							Sum:             0,
							Schema:          1,
							PositiveSpans:   []histogram.Span{{Offset: 1, Length: 1}},
							PositiveBuckets: []int64{1},
							NegativeSpans:   []histogram.Span{{Offset: 1, Length: 1}},
							NegativeBuckets: []int64{1},
						},
					},
					{
						MF: "exp_hist", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "exp_hist", "kind", "stale"),
						T: tsMs,
						H: &histogram.Histogram{
							Count:  value.StaleNaN,
							Sum:    math.Float64frombits(value.StaleNaN),
							Schema: 1,
						},
					},
				},
				wantWarnings: []string{
					`exponential histogram data point for metric "exp_hist" has no sum set and is dropped`,
				},
				wantWarningCatCnts: map[WarningCategory]int{
					WarningCategoryHistogramMissingSum: 1,
				},
			},
			{
				name:     "NHCB histogram drops missing sum and keeps valid and stale points",
				settings: Settings{ConvertHistogramsToNHCB: true},
				buildMetrics: func(ms pmetric.MetricSlice) {
					m := ms.AppendEmpty()
					m.SetName("nhcb_hist")
					h := m.SetEmptyHistogram()
					h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

					missing := h.DataPoints().AppendEmpty()
					missing.SetTimestamp(ts)
					missing.SetCount(3)
					missing.BucketCounts().FromRaw([]uint64{1, 2})
					missing.ExplicitBounds().FromRaw([]float64{1})
					missing.Attributes().PutStr("kind", "missing")

					valid := h.DataPoints().AppendEmpty()
					valid.SetTimestamp(ts)
					valid.SetCount(3)
					valid.SetSum(0)
					valid.BucketCounts().FromRaw([]uint64{1, 2})
					valid.ExplicitBounds().FromRaw([]float64{1})
					valid.Attributes().PutStr("kind", "zero_sum")

					stale := h.DataPoints().AppendEmpty()
					stale.SetTimestamp(ts)
					stale.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
					stale.ExplicitBounds().FromRaw([]float64{1})
					stale.Attributes().PutStr("kind", "stale")
				},
				wantSamples: []sample{
					{
						MF: "nhcb_hist", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "nhcb_hist", "kind", "zero_sum"),
						T: tsMs,
						H: &histogram.Histogram{
							Count:           3,
							Sum:             0,
							Schema:          -53,
							PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
							PositiveBuckets: []int64{1, 1},
							CustomValues:    []float64{1},
						},
					},
					{
						MF: "nhcb_hist", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "nhcb_hist", "kind", "stale"),
						T: tsMs,
						H: &histogram.Histogram{
							Count:        value.StaleNaN,
							Sum:          math.Float64frombits(value.StaleNaN),
							Schema:       -53,
							CustomValues: []float64{1},
						},
					},
				},
				wantWarnings: []string{
					`histogram data point for metric "nhcb_hist" has no sum set and is dropped`,
				},
				wantWarningCatCnts: map[WarningCategory]int{
					WarningCategoryHistogramMissingSum: 1,
				},
			},
			{
				name:     "classic histogram omits _sum without dropping point",
				settings: Settings{ConvertHistogramsToNHCB: false},
				buildMetrics: func(ms pmetric.MetricSlice) {
					m := ms.AppendEmpty()
					m.SetName("classic_hist")
					h := m.SetEmptyHistogram()
					h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

					dp := h.DataPoints().AppendEmpty()
					dp.SetTimestamp(ts)
					dp.SetCount(3)
					dp.BucketCounts().FromRaw([]uint64{1, 2})
					dp.ExplicitBounds().FromRaw([]float64{1})
				},
				wantSamples: []sample{
					{
						MF: "classic_hist", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "classic_hist_count"),
						T: tsMs, V: 3,
					},
					{
						MF: "classic_hist", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "classic_hist_bucket", "le", "1"),
						T: tsMs, V: 1,
					},
					{
						MF: "classic_hist", M: metadata.Metadata{Type: model.MetricTypeHistogram},
						L: labels.FromStrings("__name__", "classic_hist_bucket", "le", "+Inf"),
						T: tsMs, V: 3,
					},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request := pmetricotlp.NewExportRequest()
				ms := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
				tc.buildMetrics(ms)

				appTest := teststorage.NewAppendable()
				app := appTest.AppenderV2(t.Context())
				converter := NewPrometheusConverter(app)
				annots, err := converter.FromMetrics(t.Context(), request.Metrics(), tc.settings)
				require.NoError(t, err)
				require.Equal(t, tc.wantWarningCatCnts, CountWarningsByCategory(annots))
				ws, infos := annots.AsStrings("", 0, 0)
				require.Empty(t, infos)
				require.ElementsMatch(t, tc.wantWarnings, ws)
				require.NoError(t, app.Commit())
				for _, es := range tc.wantSamples {
					if es.H != nil {
						require.NoError(t, es.H.Validate(), "expected histogram for %s does not validate", es.L)
					}
				}
				teststorage.RequireEqual(t, tc.wantSamples, appTest.ResultSamples())
			})
		}
	})

	t.Run("empty data points are surfaced as warnings", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			buildEmpty func(pmetric.Metric)
		}{
			{
				name: "gauge",
				buildEmpty: func(m pmetric.Metric) {
					m.SetEmptyGauge()
				},
			},
			{
				name: "sum",
				buildEmpty: func(m pmetric.Metric) {
					m.SetEmptySum().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
				},
			},
			{
				name: "histogram",
				buildEmpty: func(m pmetric.Metric) {
					m.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
				},
			},
			{
				name: "exponential histogram",
				buildEmpty: func(m pmetric.Metric) {
					m.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
				},
			},
			{
				name: "summary",
				buildEmpty: func(m pmetric.Metric) {
					m.SetEmptySummary()
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request := pmetricotlp.NewExportRequest()
				m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
				m.SetName("test_empty")
				tc.buildEmpty(m)

				converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
				annots, err := converter.FromMetrics(t.Context(), request.Metrics(), Settings{})
				require.NoError(t, err)
				require.Equal(t, map[WarningCategory]int{WarningCategoryEmptyDataPoints: 1}, CountWarningsByCategory(annots))

				ws, infos := annots.AsStrings("", 0, 0)
				require.Empty(t, infos)
				require.Equal(t, []string{"empty data points. test_empty is dropped"}, ws)
			})
		}
	})

	t.Run("attribute collision is surfaced as a warning", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test_gauge")
		dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
		dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
		dp.SetIntValue(1)
		dp.Attributes().PutStr("a.b", "x")
		dp.Attributes().PutStr("a_b", "y")

		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		annots, err := converter.FromMetrics(t.Context(), request.Metrics(), Settings{})
		require.NoError(t, err)

		want := []string{
			`OTLP data point attributes "a.b", "a_b" collide as label "a_b" after name sanitization, values are concatenated with ';'`,
		}
		ws, infos := annots.AsStrings("", 0, 0)
		require.Empty(t, infos)
		require.Equal(t, want, ws)
		require.Equal(t, want, collisionWarnings(annots))
	})

	t.Run("resource attribute collision is surfaced as a warning", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		rm.Resource().Attributes().PutStr("k8s.pod.name", "foo")
		rm.Resource().Attributes().PutStr("k8s_pod_name", "bar")
		m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test_gauge")
		dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
		dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
		dp.SetIntValue(1)

		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		annots, err := converter.FromMetrics(t.Context(), request.Metrics(), Settings{})
		require.NoError(t, err)
		ws, _ := annots.AsStrings("", 0, 0)
		require.Contains(t, ws, `OTLP resource attributes "k8s.pod.name", "k8s_pod_name" collide as label "k8s_pod_name" after name sanitization, values are concatenated with ';'`)
	})

	t.Run("repeated collision across data points is recorded once", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test_gauge")
		g := m.SetEmptyGauge()
		ts := pcommon.NewTimestampFromTime(time.Now())
		// Two distinct series sharing the same colliding attribute names.
		for i, v := range []string{"y", "z"} {
			dp := g.DataPoints().AppendEmpty()
			dp.SetTimestamp(ts)
			dp.SetIntValue(int64(i))
			dp.Attributes().PutStr("a.b", "x")
			dp.Attributes().PutStr("a_b", v)
		}

		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		annots, err := converter.FromMetrics(t.Context(), request.Metrics(), Settings{})
		require.NoError(t, err)

		ws, _ := annots.AsStrings("", 0, 0)
		require.Equal(t, []string{
			`OTLP data point attributes "a.b", "a_b" collide as label "a_b" after name sanitization, values are concatenated with ';'`,
		}, ws)
	})

	t.Run("no collision warning when UTF-8 is allowed", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test_gauge")
		dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
		dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
		dp.SetIntValue(1)
		dp.Attributes().PutStr("a.b", "x")
		dp.Attributes().PutStr("a_b", "y")

		converter := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		annots, err := converter.FromMetrics(t.Context(), request.Metrics(), Settings{AllowUTF8: true})
		require.NoError(t, err)
		require.Empty(t, collisionWarnings(annots))
		ws, _ := annots.AsStrings("", 0, 0)
		require.Empty(t, ws)
	})

	t.Run("openmetrics float formatting for le and quantile labels", func(t *testing.T) {
		ts := pcommon.NewTimestampFromTime(time.Unix(1000, 0))
		tsMs := convertTimeStamp(ts)
		staleVal := math.Float64frombits(value.StaleNaN)

		for _, tc := range []struct {
			name          string
			enableOMFloat bool
			wantHistLE    []string
			wantNegZeroLE string
			wantQuantiles []string
		}{
			{
				name:          "disabled",
				enableOMFloat: false,
				wantHistLE:    []string{"-1", "0", "0.00001", "0.5", "1", "10", "1000000", "+Inf"},
				wantNegZeroLE: "-0",
				wantQuantiles: []string{"0", "0.00001", "0.5", "0.99", "1"},
			},
			{
				name:          "enabled",
				enableOMFloat: true,
				wantHistLE:    []string{"-1.0", "0.0", "1e-05", "0.5", "1.0", "10.0", "1e+06", "+Inf"},
				wantNegZeroLE: "0.0",
				wantQuantiles: []string{"0.0", "1e-05", "0.5", "0.99", "1.0"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request := pmetricotlp.NewExportRequest()
				ms := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()

				// Classic histogram with integer, scientific-notation, and negative-zero bounds.
				hm := ms.AppendEmpty()
				hm.SetName("test_hist")
				h := hm.SetEmptyHistogram()
				h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				hdp := h.DataPoints().AppendEmpty()
				hdp.SetTimestamp(ts)
				hdp.SetCount(8)
				hdp.SetSum(12.5)
				hdp.ExplicitBounds().FromRaw([]float64{-1, 0, 0.00001, 0.5, 1, 10, 1e6})
				hdp.BucketCounts().FromRaw([]uint64{1, 1, 1, 1, 1, 1, 1, 1})

				// Stale classic histogram data point with negative-zero bound.
				staleHDP := h.DataPoints().AppendEmpty()
				staleHDP.SetTimestamp(ts)
				staleHDP.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				staleHDP.Attributes().PutStr("kind", "stale")
				staleHDP.ExplicitBounds().FromRaw([]float64{math.Copysign(0, -1)})
				staleHDP.BucketCounts().FromRaw([]uint64{0, 0})

				// Summary with boundary and scientific-notation quantiles, plus a stale data point.
				sm := ms.AppendEmpty()
				sm.SetName("test_summary")
				s := sm.SetEmptySummary()

				sdp := s.DataPoints().AppendEmpty()
				sdp.SetTimestamp(ts)
				sdp.SetCount(5)
				sdp.SetSum(10)
				for i, q := range []float64{0, 0.00001, 0.5, 0.99, 1} {
					qv := sdp.QuantileValues().AppendEmpty()
					qv.SetQuantile(q)
					qv.SetValue(float64(i + 1))
				}

				staleSDP := s.DataPoints().AppendEmpty()
				staleSDP.SetTimestamp(ts)
				staleSDP.SetFlags(pmetric.DefaultDataPointFlags.WithNoRecordedValue(true))
				staleSDP.Attributes().PutStr("kind", "stale")
				staleQV := staleSDP.QuantileValues().AppendEmpty()
				staleQV.SetQuantile(1)
				staleQV.SetValue(0)

				appTest := teststorage.NewAppendable()
				app := appTest.AppenderV2(t.Context())
				converter := NewPrometheusConverter(app)
				annots, err := converter.FromMetrics(t.Context(), request.Metrics(), Settings{
					EnableOpenMetricsFloatLabels: tc.enableOMFloat,
				})
				require.NoError(t, err)
				require.Empty(t, annots)
				require.NoError(t, app.Commit())

				histMeta := metadata.Metadata{Type: model.MetricTypeHistogram}
				summaryMeta := metadata.Metadata{Type: model.MetricTypeSummary}

				want := []sample{
					{MF: "test_hist", M: histMeta, L: labels.FromStrings(model.MetricNameLabel, "test_hist_sum"), T: tsMs, V: 12.5},
					{MF: "test_hist", M: histMeta, L: labels.FromStrings(model.MetricNameLabel, "test_hist_count"), T: tsMs, V: 8},
				}
				for i, le := range tc.wantHistLE {
					want = append(want, sample{
						MF: "test_hist",
						M:  histMeta,
						L:  labels.FromStrings(model.MetricNameLabel, "test_hist_bucket", model.BucketLabel, le),
						T:  tsMs,
						V:  float64(i + 1),
					})
				}
				want = append(want,
					sample{MF: "test_hist", M: histMeta, L: labels.FromStrings(model.MetricNameLabel, "test_hist_count", "kind", "stale"), T: tsMs, V: staleVal},
					sample{MF: "test_hist", M: histMeta, L: labels.FromStrings(model.MetricNameLabel, "test_hist_bucket", "kind", "stale", model.BucketLabel, tc.wantNegZeroLE), T: tsMs, V: staleVal},
					sample{MF: "test_hist", M: histMeta, L: labels.FromStrings(model.MetricNameLabel, "test_hist_bucket", "kind", "stale", model.BucketLabel, "+Inf"), T: tsMs, V: staleVal},
					sample{MF: "test_summary", M: summaryMeta, L: labels.FromStrings(model.MetricNameLabel, "test_summary_sum"), T: tsMs, V: 10},
					sample{MF: "test_summary", M: summaryMeta, L: labels.FromStrings(model.MetricNameLabel, "test_summary_count"), T: tsMs, V: 5},
				)
				for i, q := range tc.wantQuantiles {
					want = append(want, sample{
						MF: "test_summary",
						M:  summaryMeta,
						L:  labels.FromStrings(model.MetricNameLabel, "test_summary", model.QuantileLabel, q),
						T:  tsMs,
						V:  float64(i + 1),
					})
				}
				want = append(want,
					sample{MF: "test_summary", M: summaryMeta, L: labels.FromStrings(model.MetricNameLabel, "test_summary_sum", "kind", "stale"), T: tsMs, V: staleVal},
					sample{MF: "test_summary", M: summaryMeta, L: labels.FromStrings(model.MetricNameLabel, "test_summary_count", "kind", "stale"), T: tsMs, V: staleVal},
					sample{MF: "test_summary", M: summaryMeta, L: labels.FromStrings(model.MetricNameLabel, "test_summary", "kind", "stale", model.QuantileLabel, tc.wantQuantiles[len(tc.wantQuantiles)-1]), T: tsMs, V: staleVal},
				)

				teststorage.RequireEqual(t, want, appTest.ResultSamples())
			})
		}
	})

	t.Run("target_info's samples starts at the earliest metric sample timestamp and ends at the latest sample timestamp of the corresponding resource, with one sample every lookback delta/2 timestamps between", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		generateAttributes(rm.Resource().Attributes(), "resource", 5)

		// Fake some resource attributes.
		for k, v := range map[string]string{
			"service.name":        "test-service",
			"service.namespace":   "test-namespace",
			"service.instance.id": "id1234",
		} {
			rm.Resource().Attributes().PutStr(k, v)
		}
		metrics := rm.ScopeMetrics().AppendEmpty().Metrics()
		ts := pcommon.NewTimestampFromTime(time.Now())

		for i := range 3 {
			m := metrics.AppendEmpty()
			m.SetEmptyGauge()
			m.SetName(fmt.Sprintf("gauge-%v", i+1))
			m.SetDescription("gauge")
			m.SetUnit("unit")
			// Add samples every lookback delta / 4 timestamps.
			curTs := ts.AsTime()
			for range 6 {
				point := m.Gauge().DataPoints().AppendEmpty()
				point.SetTimestamp(pcommon.NewTimestampFromTime(curTs))
				point.SetDoubleValue(1.23)
				generateAttributes(point.Attributes(), "series", 2)
				curTs = curTs.Add(defaultLookbackDelta / 4)
			}
		}

		appTest := teststorage.NewAppendable()
		app := appTest.AppenderV2(t.Context())
		converter := NewPrometheusConverter(app)
		annots, err := converter.FromMetrics(
			context.Background(),
			request.Metrics(),
			Settings{
				LookbackDelta: defaultLookbackDelta,
			},
		)
		require.NoError(t, err)
		require.Empty(t, annots)
		require.NoError(t, app.Commit())

		got := appTest.ResultSamples()
		require.Len(t, got, 22)

		// There should be a target_info sample at the earliest metric timestamp, then two spaced lookback delta/2 apart,
		// then one at the latest metric timestamp.
		targetInfoLabels := labels.FromStrings(
			"__name__", "target_info",
			"instance", "id1234",
			"job", "test-namespace/test-service",
			"resource_name_1", "value-1",
			"resource_name_2", "value-2",
			"resource_name_3", "value-3",
			"resource_name_4", "value-4",
			"resource_name_5", "value-5",
		)
		targetInfoMeta := metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Target metadata",
		}
		teststorage.RequireEqual(t, []sample{
			{
				MF: "target_info",
				V:  1,
				T:  ts.AsTime().UnixMilli(),
				L:  targetInfoLabels,
				M:  targetInfoMeta,
			},
			{
				MF: "target_info",
				V:  1,
				T:  ts.AsTime().Add(defaultLookbackDelta / 2).UnixMilli(),
				L:  targetInfoLabels,
				M:  targetInfoMeta,
			},
			{
				MF: "target_info",
				V:  1,
				T:  ts.AsTime().Add(defaultLookbackDelta).UnixMilli(),
				L:  targetInfoLabels,
				M:  targetInfoMeta,
			},
			{
				MF: "target_info",
				V:  1,
				T:  ts.AsTime().Add(defaultLookbackDelta + defaultLookbackDelta/4).UnixMilli(),
				L:  targetInfoLabels,
				M:  targetInfoMeta,
			},
		}, got[len(got)-4:])
	})

	t.Run("target_info deduplication across multiple resources with same labels", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		ts := pcommon.NewTimestampFromTime(time.Now())

		// Create two ResourceMetrics with identical resource attributes.
		// Without deduplication, each would generate its own target_info samples,
		// resulting in duplicates.
		for range 2 {
			rm := request.Metrics().ResourceMetrics().AppendEmpty()
			generateAttributes(rm.Resource().Attributes(), "resource", 3)

			// Fake some resource attributes.
			for k, v := range map[string]string{
				"service.name":        "test-service",
				"service.namespace":   "test-namespace",
				"service.instance.id": "id1234",
			} {
				rm.Resource().Attributes().PutStr(k, v)
			}
			metrics := rm.ScopeMetrics().AppendEmpty().Metrics()

			// Add metrics.
			m := metrics.AppendEmpty()
			m.SetEmptyGauge()
			m.SetName("gauge-1")
			m.SetDescription("gauge")
			m.SetUnit("unit")

			point1 := m.Gauge().DataPoints().AppendEmpty()
			point1.SetTimestamp(ts)
			point1.SetDoubleValue(1.23)
			generateAttributes(point1.Attributes(), "series", 1)

			point2 := m.Gauge().DataPoints().AppendEmpty()
			point2.SetTimestamp(pcommon.NewTimestampFromTime(ts.AsTime().Add(defaultLookbackDelta / 2)))
			point2.SetDoubleValue(2.34)
			generateAttributes(point2.Attributes(), "series", 1)
		}

		appTest := teststorage.NewAppendable()
		app := appTest.AppenderV2(t.Context())
		converter := NewPrometheusConverter(app)
		annots, err := converter.FromMetrics(
			context.Background(),
			request.Metrics(),
			Settings{
				LookbackDelta: defaultLookbackDelta,
			},
		)
		require.NoError(t, err)
		require.Empty(t, annots)
		require.NoError(t, app.Commit())

		var targetInfoSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(labels.MetricName) == "target_info" {
				targetInfoSamples = append(targetInfoSamples, s)
			}
		}

		// Should have exactly 2 target_info samples (at ts and ts + lookbackDelta/2),
		// not 4 (which would happen if both resources generated their own target_info samples).
		require.Len(t, targetInfoSamples, 2)

		targetInfoLabels := labels.FromStrings(
			"__name__", "target_info",
			"instance", "id1234",
			"job", "test-namespace/test-service",
			"resource_name_1", "value-1",
			"resource_name_2", "value-2",
			"resource_name_3", "value-3",
		)
		targetInfoMeta := metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Target metadata",
		}
		teststorage.RequireEqual(t, []sample{
			{
				MF: "target_info",
				V:  1,
				T:  ts.AsTime().UnixMilli(),
				L:  targetInfoLabels,
				M:  targetInfoMeta,
			},
			{
				MF: "target_info",
				V:  1,
				T:  ts.AsTime().Add(defaultLookbackDelta / 2).UnixMilli(),
				L:  targetInfoLabels,
				M:  targetInfoMeta,
			},
		}, targetInfoSamples)
	})

	t.Run("target_info should not include scope labels when PromoteScopeMetadata is enabled", func(t *testing.T) {
		// Regression test: When PromoteScopeMetadata is enabled and a scope has a non-empty name,
		// the cached scopeLabels should NOT be merged into target_info.
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()

		// Set up resource attributes for job/instance labels.
		rm.Resource().Attributes().PutStr("service.name", "test-service")
		rm.Resource().Attributes().PutStr("service.instance.id", "instance-1")
		generateAttributes(rm.Resource().Attributes(), "resource", 2)

		// Create a scope with a non-empty name (this triggers scope label caching).
		scopeMetrics := rm.ScopeMetrics().AppendEmpty()
		scope := scopeMetrics.Scope()
		scope.SetName("my-scope")
		scope.SetVersion("1.0.0")
		scope.Attributes().PutStr("scope-attr", "scope-value")

		// Add a metric.
		ts := pcommon.NewTimestampFromTime(time.Now())
		m := scopeMetrics.Metrics().AppendEmpty()
		m.SetEmptyGauge()
		m.SetName("test_gauge")
		m.SetDescription("test gauge")
		point := m.Gauge().DataPoints().AppendEmpty()
		point.SetTimestamp(ts)
		point.SetDoubleValue(1.0)

		appTest := teststorage.NewAppendable()
		app := appTest.AppenderV2(t.Context())
		converter := NewPrometheusConverter(app)
		annots, err := converter.FromMetrics(
			context.Background(),
			request.Metrics(),
			Settings{
				PromoteScopeMetadata: true,
				LookbackDelta:        defaultLookbackDelta,
			},
		)
		require.NoError(t, err)
		require.Empty(t, annots)
		require.NoError(t, app.Commit())

		// Find target_info samples.
		var targetInfoSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(labels.MetricName) == "target_info" {
				targetInfoSamples = append(targetInfoSamples, s)
			}
		}
		require.NotEmpty(t, targetInfoSamples, "expected target_info samples")

		// Verify target_info does NOT have scope labels.
		for _, s := range targetInfoSamples {
			require.Empty(t, s.L.Get("otel_scope_name"), "target_info should not have otel_scope_name")
			require.Empty(t, s.L.Get("otel_scope_version"), "target_info should not have otel_scope_version")
			require.Empty(t, s.L.Get("otel_scope_schema_url"), "target_info should not have otel_scope_schema_url")
			require.Empty(t, s.L.Get("otel_scope_scope_attr"), "target_info should not have scope attributes")
		}

		// Verify the metric itself DOES have scope labels.
		var metricSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(labels.MetricName) == "test_gauge" {
				metricSamples = append(metricSamples, s)
			}
		}

		require.NotEmpty(t, metricSamples, "expected metric samples")
		require.Equal(t, "my-scope", metricSamples[0].L.Get("otel_scope_name"), "metric should have otel_scope_name")
		require.Equal(t, "1.0.0", metricSamples[0].L.Get("otel_scope_version"), "metric should have otel_scope_version")
	})

	t.Run("target_info should include promoted resource attributes", func(t *testing.T) {
		// Promoted resource attributes should appear on both metrics and target_info.
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()

		// Set up resource attributes.
		rm.Resource().Attributes().PutStr("service.name", "test-service")
		rm.Resource().Attributes().PutStr("service.instance.id", "instance-1")
		rm.Resource().Attributes().PutStr("custom.promoted.attr", "promoted-value")
		rm.Resource().Attributes().PutStr("another.resource.attr", "another-value")

		// Add a metric.
		ts := pcommon.NewTimestampFromTime(time.Now())
		scopeMetrics := rm.ScopeMetrics().AppendEmpty()
		m := scopeMetrics.Metrics().AppendEmpty()
		m.SetEmptyGauge()
		m.SetName("test_gauge")
		m.SetDescription("test gauge")
		point := m.Gauge().DataPoints().AppendEmpty()
		point.SetTimestamp(ts)
		point.SetDoubleValue(1.0)

		appTest := teststorage.NewAppendable()
		app := appTest.AppenderV2(t.Context())
		converter := NewPrometheusConverter(app)
		annots, err := converter.FromMetrics(
			context.Background(),
			request.Metrics(),
			Settings{
				PromoteResourceAttributes: NewPromoteResourceAttributes(config.OTLPConfig{
					PromoteResourceAttributes: []string{"custom.promoted.attr"},
				}),
				LookbackDelta: defaultLookbackDelta,
			},
		)
		require.NoError(t, err)
		require.Empty(t, annots)
		require.NoError(t, app.Commit())

		// Find target_info samples.
		var targetInfoSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(labels.MetricName) == "target_info" {
				targetInfoSamples = append(targetInfoSamples, s)
			}
		}
		require.NotEmpty(t, targetInfoSamples, "expected target_info samples")

		// Verify target_info has the promoted resource attribute.
		for _, s := range targetInfoSamples {
			require.Equal(t, "promoted-value", s.L.Get("custom_promoted_attr"), "target_info should have promoted resource attributes")
			require.Equal(t, "another-value", s.L.Get("another_resource_attr"), "target_info should have non-promoted resource attributes")
		}

		// Verify the metric also has the promoted resource attribute.
		var metricSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(labels.MetricName) == "test_gauge" {
				metricSamples = append(metricSamples, s)
			}
		}
		require.NotEmpty(t, metricSamples, "expected metric samples")
		require.Equal(t, "promoted-value", metricSamples[0].L.Get("custom_promoted_attr"), "metric should have promoted resource attribute")
	})

	t.Run("target_info should include promoted attributes when KeepIdentifyingResourceAttributes is enabled", func(t *testing.T) {
		// When both PromoteResourceAttributes and KeepIdentifyingResourceAttributes are configured,
		// target_info should include both the promoted attributes and the identifying attributes.
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()

		rm.Resource().Attributes().PutStr("service.name", "test-service")
		rm.Resource().Attributes().PutStr("service.namespace", "test-namespace")
		rm.Resource().Attributes().PutStr("service.instance.id", "instance-1")
		rm.Resource().Attributes().PutStr("custom.promoted.attr", "promoted-value")
		rm.Resource().Attributes().PutStr("another.resource.attr", "another-value")

		// Add a metric.
		ts := pcommon.NewTimestampFromTime(time.Now())
		scopeMetrics := rm.ScopeMetrics().AppendEmpty()
		m := scopeMetrics.Metrics().AppendEmpty()
		m.SetEmptyGauge()
		m.SetName("test_gauge")
		m.SetDescription("test gauge")
		point := m.Gauge().DataPoints().AppendEmpty()
		point.SetTimestamp(ts)
		point.SetDoubleValue(1.0)

		appTest := teststorage.NewAppendable()
		app := appTest.AppenderV2(t.Context())
		converter := NewPrometheusConverter(app)
		annots, err := converter.FromMetrics(
			context.Background(),
			request.Metrics(),
			Settings{
				PromoteResourceAttributes: NewPromoteResourceAttributes(config.OTLPConfig{
					PromoteResourceAttributes: []string{"custom.promoted.attr"},
				}),
				KeepIdentifyingResourceAttributes: true,
				LookbackDelta:                     defaultLookbackDelta,
			},
		)
		require.NoError(t, err)
		require.Empty(t, annots)
		require.NoError(t, app.Commit())

		var targetInfoSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(labels.MetricName) == "target_info" {
				targetInfoSamples = append(targetInfoSamples, s)
			}
		}
		require.NotEmpty(t, targetInfoSamples, "expected target_info samples")

		// Verify target_info has the promoted resource attribute.
		for _, s := range targetInfoSamples {
			require.Equal(t, "promoted-value", s.L.Get("custom_promoted_attr"), "target_info should have promoted resource attributes")
			// And it should have the identifying attributes (since KeepIdentifyingResourceAttributes is true).
			require.Equal(t, "test-service", s.L.Get("service_name"), "target_info should have service.name when KeepIdentifyingResourceAttributes is true")
			require.Equal(t, "test-namespace", s.L.Get("service_namespace"), "target_info should have service.namespace when KeepIdentifyingResourceAttributes is true")
			require.Equal(t, "instance-1", s.L.Get("service_instance_id"), "target_info should have service.instance.id when KeepIdentifyingResourceAttributes is true")
			// And the non-promoted resource attribute.
			require.Equal(t, "another-value", s.L.Get("another_resource_attr"), "target_info should have non-promoted resource attributes")
		}

		// Verify the metric also has the promoted resource attribute.
		var metricSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(labels.MetricName) == "test_gauge" {
				metricSamples = append(metricSamples, s)
			}
		}
		require.NotEmpty(t, metricSamples, "expected metric samples")
		require.Equal(t, "promoted-value", metricSamples[0].L.Get("custom_promoted_attr"), "metric should have promoted resource attribute")
	})

	t.Run("target_info when resource only has identifying attributes", func(t *testing.T) {
		for _, tc := range []struct {
			name                              string
			resourceAttrs                     map[string]string
			keepIdentifyingResourceAttributes bool
			expectedTargetInfo                labels.Labels
		}{
			{
				name: "emitted when KeepIdentifyingResourceAttributes is true",
				resourceAttrs: map[string]string{
					"service.name":        "test-service",
					"service.namespace":   "test-namespace",
					"service.instance.id": "instance-1",
				},
				keepIdentifyingResourceAttributes: true,
				expectedTargetInfo: labels.FromStrings(
					"__name__", "target_info",
					"instance", "instance-1",
					"job", "test-namespace/test-service",
					"service_instance_id", "instance-1",
					"service_name", "test-service",
					"service_namespace", "test-namespace",
				),
			},
			{
				name: "emitted with only service.name when KeepIdentifyingResourceAttributes is true",
				resourceAttrs: map[string]string{
					"service.name": "test-service",
				},
				keepIdentifyingResourceAttributes: true,
				expectedTargetInfo: labels.FromStrings(
					"__name__", "target_info",
					"job", "test-service",
					"service_name", "test-service",
				),
			},
			{
				name: "not emitted when KeepIdentifyingResourceAttributes is false",
				resourceAttrs: map[string]string{
					"service.name":        "test-service",
					"service.namespace":   "test-namespace",
					"service.instance.id": "instance-1",
				},
				keepIdentifyingResourceAttributes: false,
				expectedTargetInfo:                labels.EmptyLabels(),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request := pmetricotlp.NewExportRequest()
				rm := request.Metrics().ResourceMetrics().AppendEmpty()

				for k, v := range tc.resourceAttrs {
					rm.Resource().Attributes().PutStr(k, v)
				}

				ts := pcommon.NewTimestampFromTime(time.Now())
				scopeMetrics := rm.ScopeMetrics().AppendEmpty()
				m := scopeMetrics.Metrics().AppendEmpty()
				m.SetEmptyGauge()
				m.SetName("test_gauge")
				m.SetDescription("test gauge")
				point := m.Gauge().DataPoints().AppendEmpty()
				point.SetTimestamp(ts)
				point.SetDoubleValue(1.0)

				appTest := teststorage.NewAppendable()
				app := appTest.AppenderV2(t.Context())
				converter := NewPrometheusConverter(app)
				annots, err := converter.FromMetrics(
					context.Background(),
					request.Metrics(),
					Settings{
						KeepIdentifyingResourceAttributes: tc.keepIdentifyingResourceAttributes,
						LookbackDelta:                     defaultLookbackDelta,
					},
				)
				require.NoError(t, err)
				require.Empty(t, annots)
				require.NoError(t, app.Commit())

				var targetInfoSamples []sample
				for _, s := range appTest.ResultSamples() {
					if s.L.Get(labels.MetricName) == "target_info" {
						targetInfoSamples = append(targetInfoSamples, s)
					}
				}

				if tc.expectedTargetInfo.IsEmpty() {
					require.Empty(t, targetInfoSamples)
					return
				}
				require.Len(t, targetInfoSamples, 1)
				testutil.RequireEqual(t, tc.expectedTargetInfo, targetInfoSamples[0].L)
			})
		}
	})

	t.Run("all resource attributes identifying", func(t *testing.T) {
		// resource describes an OTLP Resource, with attrs alternating keys and raw values.
		type resource struct {
			attrs []any
		}
		ts := pcommon.NewTimestampFromTime(time.Now())
		// addResource appends a ResourceMetrics for r with one test_gauge sample.
		addResource := func(t *testing.T, md pmetric.Metrics, r resource) {
			t.Helper()
			rm := md.ResourceMetrics().AppendEmpty()
			attrs := rm.Resource().Attributes()
			for i := 0; i < len(r.attrs); i += 2 {
				require.NoError(t, attrs.PutEmpty(r.attrs[i].(string)).FromRaw(r.attrs[i+1]))
			}
			m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("test_gauge")
			dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
			dp.SetTimestamp(ts)
			dp.SetDoubleValue(1)
		}
		convert := func(t *testing.T, md pmetric.Metrics, settings Settings) ([]sample, annotations.Annotations) {
			t.Helper()
			appTest := teststorage.NewAppendable()
			app := appTest.AppenderV2(t.Context())
			annots, err := NewPrometheusConverter(app).FromMetrics(t.Context(), md, settings)
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			return appTest.ResultSamples(), annots
		}
		gaugeInstances := func(samples []sample) []string {
			var instances []string
			for _, s := range samples {
				if s.MF == "test_gauge" {
					instances = append(instances, s.L.Get(model.InstanceLabel))
				}
			}
			return instances
		}
		// with returns a copy of r with attribute key set to value.
		with := func(r resource, key string, value any) resource {
			attrs := slices.Clone(r.attrs)
			for i := 0; i < len(attrs); i += 2 {
				if attrs[i] == key {
					attrs[i+1] = value
					return resource{attrs: attrs}
				}
			}
			return resource{attrs: append(attrs, key, value)}
		}
		gauge := func(ls ...string) sample {
			return sample{
				MF: "test_gauge",
				M:  metadata.Metadata{Type: model.MetricTypeGauge},
				L:  labels.FromStrings(append([]string{model.MetricNameLabel, "test_gauge"}, ls...)...),
				T:  ts.AsTime().UnixMilli(),
				V:  1,
			}
		}
		targetInfo := func(ls ...string) sample {
			return sample{
				MF: "target_info",
				M:  metadata.Metadata{Type: model.MetricTypeGauge, Help: "Target metadata"},
				L:  labels.FromStrings(append([]string{model.MetricNameLabel, "target_info"}, ls...)...),
				T:  ts.AsTime().UnixMilli(),
				V:  1,
			}
		}

		base := resource{
			attrs: []any{
				"service.name", "checkout",
				"service.namespace", "shop",
				"service.instance.id", "id-1",
				"host.id", "h-1",
				"host.name", "node-1",
				"telemetry.sdk.version", "1.2.3",
			},
		}
		// goldenInstance is the instance of base, which is the test vector in
		// the OTLP Resource Identity section of docs/querying/api.md. It pins
		// the v1 identity encoding.
		const (
			goldenInstance                 = "763bb236-6401-5b7d-af15-0ac382e26493"
			baseHost2Instance              = "2a595c9a-5c3e-51f7-ba48-4c35e2255b78"
			serviceOnlyInstance            = "b622dd94-39ec-50ff-8e95-98fa49b48ed2"
			nonServiceOnlyInstance         = "0b9d5563-7e83-5c95-b028-848ab4aedf3e"
			resourceJobAndInstanceInstance = "23051c1e-9ad7-5a93-8948-dbd24a9b73b6"
		)
		serviceOnly := resource{
			attrs: []any{"service.name", "checkout", "service.instance.id", "id-1"},
		}
		nonServiceOnly := resource{
			attrs: []any{"k8s.pod.uid", "uid-1", "k8s.node.name", "node-1"},
		}

		t.Run("labels", func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				settings   Settings
				resources  []resource
				pointAttrs map[string]any
				want       []sample
			}{
				{
					name:      "legacy mapping when disabled",
					resources: []resource{base},
					want: []sample{
						gauge("job", "shop/checkout", "instance", "id-1"),
						targetInfo("job", "shop/checkout", "instance", "id-1", "host_id", "h-1", "host_name", "node-1", "telemetry_sdk_version", "1.2.3"),
					},
				},
				{
					name:      "instance is synthesized from all attributes with empty job",
					settings:  Settings{AllResourceAttributesIdentifying: true},
					resources: []resource{base},
					want: []sample{
						gauge("instance", goldenInstance),
						targetInfo("instance", goldenInstance, "host_id", "h-1", "host_name", "node-1", "service_instance_id", "id-1", "service_name", "checkout", "service_namespace", "shop", "telemetry_sdk_version", "1.2.3"),
					},
				},
				{
					name:      "synthesized instance is independent of AllowUTF8",
					settings:  Settings{AllResourceAttributesIdentifying: true, AllowUTF8: true},
					resources: []resource{base},
					want: []sample{
						gauge("instance", goldenInstance),
						targetInfo("instance", goldenInstance, "host.id", "h-1", "host.name", "node-1", "service.instance.id", "id-1", "service.name", "checkout", "service.namespace", "shop", "telemetry.sdk.version", "1.2.3"),
					},
				},
				{
					name:      "target_info is emitted for service-only resource without KeepIdentifyingResourceAttributes",
					settings:  Settings{AllResourceAttributesIdentifying: true},
					resources: []resource{serviceOnly},
					want: []sample{
						gauge("instance", serviceOnlyInstance),
						targetInfo("instance", serviceOnlyInstance, "service_instance_id", "id-1", "service_name", "checkout"),
					},
				},
				{
					name:      "instance and target_info are emitted for resource without service attributes",
					settings:  Settings{AllResourceAttributesIdentifying: true},
					resources: []resource{nonServiceOnly},
					want: []sample{
						gauge("instance", nonServiceOnlyInstance),
						targetInfo("instance", nonServiceOnlyInstance, "k8s_node_name", "node-1", "k8s_pod_uid", "uid-1"),
					},
				},
				{
					name:      "empty resource does not synthesize instance or emit target_info",
					settings:  Settings{AllResourceAttributesIdentifying: true},
					resources: []resource{{}},
					want: []sample{
						gauge(),
					},
				},
				{
					name:       "data point job and instance do not override synthesized identity",
					settings:   Settings{AllResourceAttributesIdentifying: true},
					resources:  []resource{serviceOnly},
					pointAttrs: map[string]any{"job": "point-job", "instance": "point-instance"},
					want: []sample{
						gauge("instance", serviceOnlyInstance),
						targetInfo("instance", serviceOnlyInstance, "service_instance_id", "id-1", "service_name", "checkout"),
					},
				},
				{
					name: "raw job and instance resource attributes enter the hash without overriding identity labels",
					settings: Settings{
						AllResourceAttributesIdentifying: true,
						PromoteResourceAttributes: NewPromoteResourceAttributes(config.OTLPConfig{
							PromoteResourceAttributes: []string{"job", "instance", "service.name"},
						}),
					},
					resources: []resource{with(with(serviceOnly, "job", "resource-job"), "instance", "resource-instance")},
					want: []sample{
						gauge("instance", resourceJobAndInstanceInstance, "service_name", "checkout"),
						targetInfo("instance", resourceJobAndInstanceInstance, "service_instance_id", "id-1", "service_name", "checkout"),
					},
				},
				{
					name: "external job and instance labels do not override synthesized identity",
					settings: Settings{
						AllResourceAttributesIdentifying: true,
						ExternalLabels: map[string]string{
							"cluster":  "external-cluster",
							"job":      "external-job",
							"instance": "external-instance",
						},
					},
					resources: []resource{base},
					want: []sample{
						gauge("instance", goldenInstance, "cluster", "external-cluster"),
						targetInfo("instance", goldenInstance, "cluster", "external-cluster", "host_id", "h-1", "host_name", "node-1", "service_instance_id", "id-1", "service_name", "checkout", "service_namespace", "shop", "telemetry_sdk_version", "1.2.3"),
					},
				},
				{
					name:      "DisableTargetInfo suppresses target_info while keeping synthesized instance",
					settings:  Settings{AllResourceAttributesIdentifying: true, DisableTargetInfo: true},
					resources: []resource{serviceOnly},
					want: []sample{
						gauge("instance", serviceOnlyInstance),
					},
				},
				{
					name: "KeepIdentifyingResourceAttributes alongside AllResourceAttributesIdentifying produces identical labels",
					settings: Settings{
						AllResourceAttributesIdentifying:  true,
						KeepIdentifyingResourceAttributes: true,
					},
					resources: []resource{serviceOnly},
					want: []sample{
						gauge("instance", serviceOnlyInstance),
						targetInfo("instance", serviceOnlyInstance, "service_instance_id", "id-1", "service_name", "checkout"),
					},
				},
				{
					name: "IgnoreResourceAttributes only filters promotion and keeps attribute in identity and target_info",
					settings: Settings{
						AllResourceAttributesIdentifying: true,
						PromoteResourceAttributes: NewPromoteResourceAttributes(config.OTLPConfig{
							PromoteAllResourceAttributes: true,
							IgnoreResourceAttributes:     []string{"telemetry.sdk.version"},
						}),
					},
					resources: []resource{base},
					want: []sample{
						gauge("instance", goldenInstance, "host_id", "h-1", "host_name", "node-1", "service_instance_id", "id-1", "service_name", "checkout", "service_namespace", "shop"),
						targetInfo("instance", goldenInstance, "host_id", "h-1", "host_name", "node-1", "service_instance_id", "id-1", "service_name", "checkout", "service_namespace", "shop", "telemetry_sdk_version", "1.2.3"),
					},
				},
				{
					name:     "multi-resource batch separates shared service attributes and isolates empty resource",
					settings: Settings{AllResourceAttributesIdentifying: true},
					// Exercises scratch buffer reuse across resources and verifies
					// instanceSynthesized does not leak into a trailing empty Resource.
					resources: []resource{base, with(base, "host.name", "node-2"), {}},
					want: []sample{
						gauge("instance", goldenInstance),
						targetInfo("instance", goldenInstance, "host_id", "h-1", "host_name", "node-1", "service_instance_id", "id-1", "service_name", "checkout", "service_namespace", "shop", "telemetry_sdk_version", "1.2.3"),
						gauge("instance", baseHost2Instance),
						targetInfo("instance", baseHost2Instance, "host_id", "h-1", "host_name", "node-2", "service_instance_id", "id-1", "service_name", "checkout", "service_namespace", "shop", "telemetry_sdk_version", "1.2.3"),
						gauge(),
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					md := pmetric.NewMetrics()
					for _, r := range tc.resources {
						addResource(t, md, r)
					}
					if len(tc.pointAttrs) > 0 {
						dp := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0).Gauge().DataPoints().At(0)
						require.NoError(t, dp.Attributes().FromRaw(tc.pointAttrs))
					}
					got, annots := convert(t, md, tc.settings)
					require.Empty(t, annots)
					teststorage.RequireEqual(t, tc.want, got)
				})
			}
		})

		t.Run("identity", func(t *testing.T) {
			// instance returns the synthesized instance of md. Target info is
			// disabled since its labels can differ for equal identities (e.g.
			// duplicate keys or canonicalized floats).
			instance := func(t *testing.T, md pmetric.Metrics) string {
				t.Helper()
				samples, annots := convert(t, md, Settings{AllResourceAttributesIdentifying: true, DisableTargetInfo: true})
				require.Empty(t, annots)
				instances := gaugeInstances(samples)
				require.Len(t, instances, 1)
				_, err := uuid.Parse(instances[0])
				require.NoError(t, err)
				return instances[0]
			}
			for _, tc := range []struct {
				name string
				a, b resource
				same bool
			}{
				{name: "attribute value change", a: base, b: with(base, "host.name", "node-2")},
				{name: "attribute added", a: base, b: with(base, "cloud.region", "eu-west-1")},
				{
					name: "attribute insertion order",
					a:    base,
					b: resource{
						attrs: []any{
							"telemetry.sdk.version", "1.2.3",
							"host.name", "node-1",
							"host.id", "h-1",
							"service.instance.id", "id-1",
							"service.namespace", "shop",
							"service.name", "checkout",
						},
					},
					same: true,
				},
				{name: "int and string values", a: with(base, "process.pid", int64(1)), b: with(base, "process.pid", "1")},
				{name: "bytes and string values", a: with(base, "x.bytes", []byte("a")), b: with(base, "x.bytes", "a")},
				{name: "empty string and empty value", a: with(base, "x.empty", ""), b: with(base, "x.empty", nil)},
				{name: "array order", a: with(base, "x.array", []any{"a", "b"}), b: with(base, "x.array", []any{"b", "a"})},
				{
					name: "nested kvlist key order",
					a:    with(base, "x.kvlist", map[string]any{"b": int64(1), "a": int64(2)}),
					b:    with(base, "x.kvlist", map[string]any{"a": int64(2), "b": int64(1)}),
					same: true,
				},
				{name: "finite double values", a: with(base, "x.ratio", 0.5), b: with(base, "x.ratio", 1.5)},
				{name: "negative zero", a: with(base, "x.ratio", math.Copysign(0, -1)), b: with(base, "x.ratio", 0.0), same: true},
				{name: "NaN payload", a: with(base, "x.ratio", math.NaN()), b: with(base, "x.ratio", math.Float64frombits(0x7FF8000000000002)), same: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					a, b := pmetric.NewMetrics(), pmetric.NewMetrics()
					addResource(t, a, tc.a)
					addResource(t, b, tc.b)
					if tc.same {
						require.Equal(t, instance(t, a), instance(t, b))
					} else {
						require.NotEqual(t, instance(t, a), instance(t, b))
					}
				})
			}

			t.Run("duplicate attribute keys", func(t *testing.T) {
				// Map.Put* overwrites existing keys, so build the Resources from
				// JSON. The first occurrence of duplicate keys wins at both
				// top-level and inside nested kvlists.
				fromJSON := func(t *testing.T, attrs string) pmetric.Metrics {
					t.Helper()
					md, err := (&pmetric.JSONUnmarshaler{}).UnmarshalMetrics([]byte(`{"resourceMetrics":[{` +
						`"resource":{"attributes":[` + attrs + `]},` +
						`"scopeMetrics":[{"metrics":[{"name":"test_gauge","gauge":{"dataPoints":[{"timeUnixNano":"1000000","asDouble":1}]}}]}]}]}`))
					require.NoError(t, err)
					return md
				}
				unique := `{"key":"host.id","value":{"stringValue":"h-1"}},{"key":"os.type","value":{"stringValue":"linux"}},{"key":"x.kv","value":{"kvlistValue":{"values":[{"key":"a","value":{"intValue":"1"}}]}}}`
				duplicated := `{"key":"host.id","value":{"stringValue":"h-1"}},{"key":"os.type","value":{"stringValue":"linux"}},{"key":"x.kv","value":{"kvlistValue":{"values":[{"key":"a","value":{"intValue":"1"}},{"key":"a","value":{"intValue":"2"}}]}}},{"key":"os.type","value":{"stringValue":"windows"}},{"key":"host.id","value":{"stringValue":"h-2"}}`
				require.Equal(t, instance(t, fromJSON(t, unique)), instance(t, fromJSON(t, duplicated)))
			})

			t.Run("every value type", func(t *testing.T) {
				// Pins the encoding of every OTLP AnyValue type, including empty
				// kvlist, which the string-only goldenInstance does not cover.
				md := pmetric.NewMetrics()
				addResource(t, md, resource{
					attrs: []any{
						"host.id", "h-1",
						"x.bool", true,
						"x.int", int64(-2),
						"x.double", 0.5,
						"x.neg_zero", math.Copysign(0, -1),
						"x.nan", math.NaN(),
						"x.array",
						[]any{"a", "a", int64(1)},
						"x.kvlist",
						map[string]any{"k": false, "a": int64(7)},
						"x.empty_kvlist",
						map[string]any{},
						"x.bytes",
						[]byte{0, 1},
						"x.empty", nil,
					},
				})
				require.Equal(t, "1045f8cd-442c-561c-b137-6d82b8e2d4a5", instance(t, md))
			})
		})
	})
}

func TestTemporality(t *testing.T) {
	ts := time.Unix(100, 0)

	tests := []struct {
		name             string
		allowDelta       bool
		convertToNHCB    bool
		inputSeries      []pmetric.Metric
		expectedSamples  []sample
		expectedWarnings []string
		expectedError    string
	}{
		{
			name:       "all cumulative when delta not allowed",
			allowDelta: false,
			inputSeries: []pmetric.Metric{
				createOtelSum("test_metric_1", pmetric.AggregationTemporalityCumulative, ts),
				createOtelSum("test_metric_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromFloatSeries("test_metric_1", ts, model.MetricTypeCounter),
				createPromFloatSeries("test_metric_2", ts, model.MetricTypeCounter),
			},
		},
		{
			name:       "all delta when allowed",
			allowDelta: true,
			inputSeries: []pmetric.Metric{
				createOtelSum("test_metric_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelSum("test_metric_2", pmetric.AggregationTemporalityDelta, ts),
			},
			expectedSamples: []sample{
				createPromFloatSeries("test_metric_1", ts, model.MetricTypeUnknown),
				createPromFloatSeries("test_metric_2", ts, model.MetricTypeUnknown),
			},
		},
		{
			name:       "mixed temporality when delta allowed",
			allowDelta: true,
			inputSeries: []pmetric.Metric{
				createOtelSum("test_metric_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelSum("test_metric_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromFloatSeries("test_metric_1", ts, model.MetricTypeUnknown),
				createPromFloatSeries("test_metric_2", ts, model.MetricTypeCounter),
			},
		},
		{
			name:       "delta rejected when not allowed",
			allowDelta: false,
			inputSeries: []pmetric.Metric{
				createOtelSum("test_metric_1", pmetric.AggregationTemporalityCumulative, ts),
				createOtelSum("test_metric_2", pmetric.AggregationTemporalityDelta, ts),
			},
			expectedSamples: []sample{
				createPromFloatSeries("test_metric_1", ts, model.MetricTypeCounter),
			},
			expectedWarnings: []string{`invalid temporality and type combination for metric "test_metric_2"`},
		},
		{
			name:       "unspecified temporality not allowed",
			allowDelta: true,
			inputSeries: []pmetric.Metric{
				createOtelSum("test_metric_1", pmetric.AggregationTemporalityCumulative, ts),
				createOtelSum("test_metric_2", pmetric.AggregationTemporalityUnspecified, ts),
			},
			expectedSamples: []sample{
				createPromFloatSeries("test_metric_1", ts, model.MetricTypeCounter),
			},
			expectedWarnings: []string{`invalid temporality and type combination for metric "test_metric_2"`},
		},
		{
			name:       "cumulative histogram",
			allowDelta: false,
			inputSeries: []pmetric.Metric{
				createOtelExponentialHistogram("test_histogram", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromNativeHistogramSeries("test_histogram", histogram.UnknownCounterReset, ts, model.MetricTypeHistogram),
			},
		},
		{
			name:       "delta histogram when allowed",
			allowDelta: true,
			inputSeries: []pmetric.Metric{
				createOtelExponentialHistogram("test_histogram_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelExponentialHistogram("test_histogram_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromNativeHistogramSeries("test_histogram_1", histogram.GaugeType, ts, model.MetricTypeUnknown),
				createPromNativeHistogramSeries("test_histogram_2", histogram.UnknownCounterReset, ts, model.MetricTypeHistogram),
			},
		},
		{
			name:       "delta histogram when not allowed",
			allowDelta: false,
			inputSeries: []pmetric.Metric{
				createOtelExponentialHistogram("test_histogram_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelExponentialHistogram("test_histogram_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromNativeHistogramSeries("test_histogram_2", histogram.UnknownCounterReset, ts, model.MetricTypeHistogram),
			},
			expectedWarnings: []string{`invalid temporality and type combination for metric "test_histogram_1"`},
		},
		{
			name:          "cumulative histogram with buckets",
			allowDelta:    false,
			convertToNHCB: true,
			inputSeries: []pmetric.Metric{
				createOtelExplicitHistogram("test_histogram", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromNHCBSeries("test_histogram", histogram.UnknownCounterReset, ts, model.MetricTypeHistogram),
			},
		},
		{
			name:          "delta histogram with buckets when allowed",
			allowDelta:    true,
			convertToNHCB: true,
			inputSeries: []pmetric.Metric{
				createOtelExplicitHistogram("test_histogram_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelExplicitHistogram("test_histogram_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromNHCBSeries("test_histogram_1", histogram.GaugeType, ts, model.MetricTypeUnknown),
				createPromNHCBSeries("test_histogram_2", histogram.UnknownCounterReset, ts, model.MetricTypeHistogram),
			},
		},
		{
			name:          "delta histogram with buckets when not allowed",
			allowDelta:    false,
			convertToNHCB: true,
			inputSeries: []pmetric.Metric{
				createOtelExplicitHistogram("test_histogram_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelExplicitHistogram("test_histogram_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: []sample{
				createPromNHCBSeries("test_histogram_2", histogram.UnknownCounterReset, ts, model.MetricTypeHistogram),
			},
			expectedWarnings: []string{`invalid temporality and type combination for metric "test_histogram_1"`},
		},
		{
			name:          "delta histogram with buckets and convertToNHCB=false when not allowed",
			allowDelta:    false,
			convertToNHCB: false,
			inputSeries: []pmetric.Metric{
				createOtelExplicitHistogram("test_histogram_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelExplicitHistogram("test_histogram_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples:  createPromClassicHistogramSeries("test_histogram_2", ts, model.MetricTypeHistogram),
			expectedWarnings: []string{`invalid temporality and type combination for metric "test_histogram_1"`},
		},
		{
			name:          "delta histogram with buckets and convertToNHCB=false when allowed",
			allowDelta:    true,
			convertToNHCB: false,
			inputSeries: []pmetric.Metric{
				createOtelExplicitHistogram("test_histogram_1", pmetric.AggregationTemporalityDelta, ts),
				createOtelExplicitHistogram("test_histogram_2", pmetric.AggregationTemporalityCumulative, ts),
			},
			expectedSamples: append(
				createPromClassicHistogramSeries("test_histogram_1", ts, model.MetricTypeUnknown),
				createPromClassicHistogramSeries("test_histogram_2", ts, model.MetricTypeHistogram)...,
			),
		},
		{
			name: "summary does not have temporality",
			inputSeries: []pmetric.Metric{
				createOtelSummary("test_summary_1", ts),
			},
			expectedSamples: createPromSummarySeries("test_summary_1", ts),
		},
		{
			name: "gauge does not have temporality",
			inputSeries: []pmetric.Metric{
				createOtelGauge("test_gauge_1", ts),
			},
			expectedSamples: []sample{
				createPromFloatSeries("test_gauge_1", ts, model.MetricTypeGauge),
			},
		},
		{
			name: "empty metric type errors",
			inputSeries: []pmetric.Metric{
				createOtelEmptyType("test_empty"),
			},
			expectedError: `could not get aggregation temporality for test_empty as it has unsupported metric type Empty`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			metrics := pmetric.NewMetrics()
			rm := metrics.ResourceMetrics().AppendEmpty()
			sm := rm.ScopeMetrics().AppendEmpty()

			for _, s := range tc.inputSeries {
				s.CopyTo(sm.Metrics().AppendEmpty())
			}

			appTest := teststorage.NewAppendable()
			app := appTest.AppenderV2(t.Context())
			c := NewPrometheusConverter(app)
			settings := Settings{
				AllowDeltaTemporality:   tc.allowDelta,
				ConvertHistogramsToNHCB: tc.convertToNHCB,
			}

			annots, err := c.FromMetrics(context.Background(), metrics, settings)
			if tc.expectedError != "" {
				require.EqualError(t, err, tc.expectedError)
			} else {
				require.NoError(t, err)
			}
			ws, _ := annots.AsStrings("", 0, 0)
			require.ElementsMatch(t, tc.expectedWarnings, ws)
			require.NoError(t, app.Commit())
			// Every expected native histogram here must be one the appender would
			// accept; otherwise the expectation is unreachable.
			for _, es := range tc.expectedSamples {
				if es.H != nil {
					require.NoError(t, es.H.Validate(), "expected histogram for %s does not validate", es.L)
				}
			}
			teststorage.RequireEqual(t, tc.expectedSamples, appTest.ResultSamples())
		})
	}
}

func createOtelSum(name string, temporality pmetric.AggregationTemporality, ts time.Time) pmetric.Metric {
	metrics := pmetric.NewMetricSlice()
	m := metrics.AppendEmpty()
	m.SetName(name)
	sum := m.SetEmptySum()
	sum.SetAggregationTemporality(temporality)
	sum.SetIsMonotonic(true)
	dp := sum.DataPoints().AppendEmpty()
	dp.SetDoubleValue(5)
	dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
	dp.Attributes().PutStr("test_label", "test_value")
	return m
}

func createPromFloatSeries(name string, ts time.Time, typ model.MetricType) sample {
	return sample{
		MF: name,
		L:  labels.FromStrings("__name__", name, "test_label", "test_value"),
		T:  ts.UnixMilli(),
		V:  5,
		M: metadata.Metadata{
			Type: typ,
		},
	}
}

func createOtelGauge(name string, ts time.Time) pmetric.Metric {
	metrics := pmetric.NewMetricSlice()
	m := metrics.AppendEmpty()
	m.SetName(name)
	gauge := m.SetEmptyGauge()
	dp := gauge.DataPoints().AppendEmpty()
	dp.SetDoubleValue(5)
	dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
	dp.Attributes().PutStr("test_label", "test_value")
	return m
}

func createOtelExponentialHistogram(name string, temporality pmetric.AggregationTemporality, ts time.Time) pmetric.Metric {
	metrics := pmetric.NewMetricSlice()
	m := metrics.AppendEmpty()
	m.SetName(name)
	hist := m.SetEmptyExponentialHistogram()
	hist.SetAggregationTemporality(temporality)
	dp := hist.DataPoints().AppendEmpty()
	dp.SetCount(1)
	dp.SetSum(5)
	dp.Positive().BucketCounts().FromRaw([]uint64{1})
	dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
	dp.Attributes().PutStr("test_label", "test_value")
	return m
}

func createPromNativeHistogramSeries(name string, hint histogram.CounterResetHint, ts time.Time, typ model.MetricType) sample {
	return sample{
		MF: name,
		L:  labels.FromStrings("__name__", name, "test_label", "test_value"),
		T:  ts.UnixMilli(),
		M: metadata.Metadata{
			Type: typ,
		},
		H: &histogram.Histogram{
			Count:            1,
			Sum:              5,
			Schema:           0,
			ZeroThreshold:    0,
			ZeroCount:        0,
			PositiveSpans:    []histogram.Span{{Offset: 1, Length: 1}},
			PositiveBuckets:  []int64{1},
			CounterResetHint: hint,
		},
	}
}

func createOtelExplicitHistogram(name string, temporality pmetric.AggregationTemporality, ts time.Time) pmetric.Metric {
	metrics := pmetric.NewMetricSlice()
	m := metrics.AppendEmpty()
	m.SetName(name)
	hist := m.SetEmptyHistogram()
	hist.SetAggregationTemporality(temporality)
	dp := hist.DataPoints().AppendEmpty()
	dp.SetCount(20)
	dp.SetSum(30)
	dp.BucketCounts().FromRaw([]uint64{10, 10, 0})
	dp.ExplicitBounds().FromRaw([]float64{1, 2})
	dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
	dp.Attributes().PutStr("test_label", "test_value")
	return m
}

func createPromNHCBSeries(name string, hint histogram.CounterResetHint, ts time.Time, typ model.MetricType) sample {
	return sample{
		MF: name,
		L:  labels.FromStrings("__name__", name, "test_label", "test_value"),
		M: metadata.Metadata{
			Type: typ,
		},
		T: ts.UnixMilli(),
		H: &histogram.Histogram{
			Count:         20,
			Sum:           30,
			Schema:        -53,
			ZeroThreshold: 0,
			PositiveSpans: []histogram.Span{
				{
					Length: 3,
				},
			},
			PositiveBuckets:  []int64{10, 0, -10},
			CustomValues:     []float64{1, 2},
			CounterResetHint: hint,
		},
	}
}

func createPromClassicHistogramSeries(name string, ts time.Time, typ model.MetricType) []sample {
	return []sample{
		{
			MF: name,
			L:  labels.FromStrings("__name__", name+"_sum", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  30,
			M: metadata.Metadata{
				Type: typ,
			},
		},
		{
			MF: name,
			L:  labels.FromStrings("__name__", name+"_count", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  20,
			M: metadata.Metadata{
				Type: typ,
			},
		},
		{
			MF: name,
			L:  labels.FromStrings("__name__", name+"_bucket", "le", "1", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  10,
			M: metadata.Metadata{
				Type: typ,
			},
		},
		{
			MF: name,
			L:  labels.FromStrings("__name__", name+"_bucket", "le", "2", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  20,
			M: metadata.Metadata{
				Type: typ,
			},
		},
		{
			MF: name,
			L:  labels.FromStrings("__name__", name+"_bucket", "le", "+Inf", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  20,
			M: metadata.Metadata{
				Type: typ,
			},
		},
	}
}

func createOtelSummary(name string, ts time.Time) pmetric.Metric {
	metrics := pmetric.NewMetricSlice()
	m := metrics.AppendEmpty()
	m.SetName(name)
	summary := m.SetEmptySummary()
	dp := summary.DataPoints().AppendEmpty()
	dp.SetCount(9)
	dp.SetSum(18)
	qv := dp.QuantileValues().AppendEmpty()
	qv.SetQuantile(0.5)
	qv.SetValue(2)
	dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
	dp.Attributes().PutStr("test_label", "test_value")
	return m
}

func createPromSummarySeries(name string, ts time.Time) []sample {
	return []sample{
		{
			MF: name,
			L:  labels.FromStrings("__name__", name+"_sum", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  18,
			M: metadata.Metadata{
				Type: model.MetricTypeSummary,
			},
		},
		{
			MF: name,
			L:  labels.FromStrings("__name__", name+"_count", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  9,
			M: metadata.Metadata{
				Type: model.MetricTypeSummary,
			},
		},
		{
			MF: name,
			L:  labels.FromStrings("__name__", name, "quantile", "0.5", "test_label", "test_value"),
			T:  ts.UnixMilli(),
			V:  2,
			M: metadata.Metadata{
				Type: model.MetricTypeSummary,
			},
		},
	}
}

func createOtelEmptyType(name string) pmetric.Metric {
	metrics := pmetric.NewMetricSlice()
	m := metrics.AppendEmpty()
	m.SetName(name)
	return m
}

func TestTranslatorMetricFromOtelMetric(t *testing.T) {
	tests := []struct {
		name           string
		inputMetric    pmetric.Metric
		expectedMetric otlptranslator.Metric
	}{
		{
			name:        "gauge metric",
			inputMetric: createOTelGaugeForTranslator("test_gauge", "bytes", "Test gauge metric"),
			expectedMetric: otlptranslator.Metric{
				Name: "test_gauge",
				Unit: "bytes",
				Type: otlptranslator.MetricTypeGauge,
			},
		},
		{
			name:        "monotonic sum metric",
			inputMetric: createOTelSumForTranslator("test_sum", "count", "Test sum metric", true),
			expectedMetric: otlptranslator.Metric{
				Name: "test_sum",
				Unit: "count",
				Type: otlptranslator.MetricTypeMonotonicCounter,
			},
		},
		{
			name:        "non-monotonic sum metric",
			inputMetric: createOTelSumForTranslator("test_sum", "count", "Test sum metric", false),
			expectedMetric: otlptranslator.Metric{
				Name: "test_sum",
				Unit: "count",
				Type: otlptranslator.MetricTypeNonMonotonicCounter,
			},
		},
		{
			name:        "histogram metric",
			inputMetric: createOTelHistogramForTranslator("test_histogram", "seconds", "Test histogram metric"),
			expectedMetric: otlptranslator.Metric{
				Name: "test_histogram",
				Unit: "seconds",
				Type: otlptranslator.MetricTypeHistogram,
			},
		},
		{
			name:        "exponential histogram metric",
			inputMetric: createOTelExponentialHistogramForTranslator("test_exp_histogram", "milliseconds", "Test exponential histogram metric"),
			expectedMetric: otlptranslator.Metric{
				Name: "test_exp_histogram",
				Unit: "milliseconds",
				Type: otlptranslator.MetricTypeExponentialHistogram,
			},
		},
		{
			name:        "summary metric",
			inputMetric: createOTelSummaryForTranslator("test_summary", "duration", "Test summary metric"),
			expectedMetric: otlptranslator.Metric{
				Name: "test_summary",
				Unit: "duration",
				Type: otlptranslator.MetricTypeSummary,
			},
		},
		{
			name:        "empty metric name and unit",
			inputMetric: createOTelGaugeForTranslator("", "", ""),
			expectedMetric: otlptranslator.Metric{
				Name: "",
				Unit: "",
				Type: otlptranslator.MetricTypeGauge,
			},
		},
		{
			name:        "empty metric type defaults to unknown",
			inputMetric: createOTelEmptyMetricForTranslator("test_empty"),
			expectedMetric: otlptranslator.Metric{
				Name: "test_empty",
				Unit: "",
				Type: otlptranslator.MetricTypeUnknown,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := TranslatorMetricFromOtelMetric(tc.inputMetric)
			require.Equal(t, tc.expectedMetric, result)
		})
	}
}

func createOTelMetricForTranslator(name, unit, description string) pmetric.Metric {
	m := pmetric.NewMetric()
	m.SetName(name)
	m.SetUnit(unit)
	m.SetDescription(description)
	return m
}

func createOTelGaugeForTranslator(name, unit, description string) pmetric.Metric {
	m := createOTelMetricForTranslator(name, unit, description)
	m.SetEmptyGauge()
	return m
}

func createOTelSumForTranslator(name, unit, description string, isMonotonic bool) pmetric.Metric {
	m := createOTelMetricForTranslator(name, unit, description)
	sum := m.SetEmptySum()
	sum.SetIsMonotonic(isMonotonic)
	return m
}

func createOTelHistogramForTranslator(name, unit, description string) pmetric.Metric {
	m := createOTelMetricForTranslator(name, unit, description)
	m.SetEmptyHistogram()
	return m
}

func createOTelExponentialHistogramForTranslator(name, unit, description string) pmetric.Metric {
	m := createOTelMetricForTranslator(name, unit, description)
	m.SetEmptyExponentialHistogram()
	return m
}

func createOTelSummaryForTranslator(name, unit, description string) pmetric.Metric {
	m := createOTelMetricForTranslator(name, unit, description)
	m.SetEmptySummary()
	return m
}

func createOTelEmptyMetricForTranslator(name string) pmetric.Metric {
	m := pmetric.NewMetric()
	m.SetName(name)
	return m
}

// Recommended CLI invocation(s):
/*
	export bench=fromMetrics && go test ./storage/remote/otlptranslator/prometheusremotewrite/... \
		-run '^$' -bench '^BenchmarkPrometheusConverter_FromMetrics' \
		-benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem \
		| tee ${bench}.txt
*/
func BenchmarkPrometheusConverter_FromMetrics(b *testing.B) {
	for _, resourceAttributeCount := range []int{0, 5, 50} {
		b.Run(fmt.Sprintf("resource attribute count: %v", resourceAttributeCount), func(b *testing.B) {
			for _, promoteResourceAttributes := range []bool{false, true} {
				b.Run(fmt.Sprintf("promote resource attributes: %v", promoteResourceAttributes), func(b *testing.B) {
					for _, metricCount := range []struct {
						histogramCount    int
						nonHistogramCount int
					}{
						{histogramCount: 0, nonHistogramCount: 1000},
						{histogramCount: 1000, nonHistogramCount: 0},
						{histogramCount: 1000, nonHistogramCount: 1000},
					} {
						b.Run(fmt.Sprintf("histogram count: %v/non-histogram count: %v", metricCount.histogramCount, metricCount.nonHistogramCount), func(b *testing.B) {
							for _, labelsPerMetric := range []int{2, 20} {
								b.Run(fmt.Sprintf("labels per metric: %v", labelsPerMetric), func(b *testing.B) {
									for _, exemplarsPerSeries := range []int{0, 5, 10} {
										b.Run(fmt.Sprintf("exemplars per series: %v", exemplarsPerSeries), func(b *testing.B) {
											settings := Settings{}
											if promoteResourceAttributes {
												settings.PromoteResourceAttributes = NewPromoteResourceAttributes(config.OTLPConfig{PromoteAllResourceAttributes: true})
											}
											payload, _ := createExportRequest(
												resourceAttributeCount,
												metricCount.histogramCount,
												metricCount.nonHistogramCount,
												labelsPerMetric,
												exemplarsPerSeries,
												settings,
												pmetric.AggregationTemporalityCumulative,
											)

											b.ResetTimer()
											for b.Loop() {
												app := &noOpAppender{}
												converter := NewPrometheusConverter(app)
												annots, err := converter.FromMetrics(context.Background(), payload.Metrics(), settings)
												require.NoError(b, err)
												require.Empty(b, annots)

												// TODO(bwplotka): This should be tested somewhere else, otherwise we benchmark
												// mock too.
												if metricCount.histogramCount+metricCount.nonHistogramCount > 0 {
													require.Positive(b, app.samples+app.histograms)
													require.Positive(b, app.metadata)
												} else {
													require.Zero(b, app.samples+app.histograms)
													require.Zero(b, app.metadata)
												}
											}
										})
									}
								})
							}
						})
					}
				})
			}
		})
	}
}

// BenchmarkPrometheusConverter_FromMetrics_ExplicitHistogram measures explicit
// histogram conversion as the number of data points and finite bounds changes.
func BenchmarkPrometheusConverter_FromMetrics_ExplicitHistogram(b *testing.B) {
	for _, tc := range []struct {
		dataPoints   int
		finiteBounds int
	}{
		{dataPoints: 1, finiteBounds: 1},
		{dataPoints: 1, finiteBounds: 64},
		{dataPoints: 64, finiteBounds: 1},
		{dataPoints: 64, finiteBounds: 64},
	} {
		b.Run(fmt.Sprintf("points=%d/bounds=%d", tc.dataPoints, tc.finiteBounds), func(b *testing.B) {
			settings := Settings{}
			payload := createExplicitHistogramExportRequest(tc.dataPoints, tc.finiteBounds)
			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				app := &noOpAppender{}
				converter := NewPrometheusConverter(app)
				annots, err := converter.FromMetrics(context.Background(), payload.Metrics(), settings)
				require.NoError(b, err)
				require.Empty(b, annots)
				require.Positive(b, app.samples)
				require.Positive(b, app.metadata)
			}
		})
	}
}

func createExplicitHistogramExportRequest(dataPoints, finiteBounds int) pmetricotlp.ExportRequest {
	request := pmetricotlp.NewExportRequest()
	metrics := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()
	metric := metrics.AppendEmpty()
	metric.SetName("explicit_histogram")
	histogram := metric.SetEmptyHistogram()
	histogram.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	bounds := make([]float64, finiteBounds)
	bucketCounts := make([]uint64, finiteBounds+1)
	for i := range bounds {
		bounds[i] = float64(i + 1)
		bucketCounts[i] = 1
	}
	bucketCounts[finiteBounds] = 1

	for i := range dataPoints {
		point := histogram.DataPoints().AppendEmpty()
		point.SetTimestamp(pcommon.NewTimestampFromTime(time.Unix(int64(i), 0)))
		point.SetCount(uint64(finiteBounds + 1))
		point.SetSum(float64(finiteBounds + 1))
		point.ExplicitBounds().FromRaw(bounds)
		point.BucketCounts().FromRaw(bucketCounts)
		point.Attributes().PutStr("test_label", "test_value")
	}
	return request
}

type noOpAppender struct {
	samples    int
	histograms int
	metadata   int
}

var _ storage.AppenderV2 = &noOpAppender{}

func (a *noOpAppender) Append(_ storage.SeriesRef, _ labels.Labels, _, _ int64, _ float64, h *histogram.Histogram, _ *histogram.FloatHistogram, opts storage.AOptions) (_ storage.SeriesRef, err error) {
	if !opts.Metadata.IsEmpty() {
		a.metadata++
	}
	if h != nil {
		a.histograms++
		return 1, nil
	}
	a.samples++
	return 1, nil
}

func (*noOpAppender) Commit() error {
	return nil
}

func (*noOpAppender) Rollback() error {
	return nil
}

type wantPrometheusMetric struct {
	name        string
	familyName  string
	metricType  model.MetricType
	description string
	unit        string
}

func createExportRequest(resourceAttributeCount, histogramCount, nonHistogramCount, labelsPerMetric, exemplarsPerSeries int, settings Settings, temporality pmetric.AggregationTemporality) (pmetricotlp.ExportRequest, []wantPrometheusMetric) {
	request := pmetricotlp.NewExportRequest()

	rm := request.Metrics().ResourceMetrics().AppendEmpty()
	generateAttributes(rm.Resource().Attributes(), "resource", resourceAttributeCount)

	// Fake some resource attributes.
	for k, v := range map[string]string{
		"service.name":        "test-service",
		"service.namespace":   "test-namespace",
		"service.instance.id": "id1234",
	} {
		rm.Resource().Attributes().PutStr(k, v)
	}

	metrics := rm.ScopeMetrics().AppendEmpty().Metrics()
	ts := pcommon.NewTimestampFromTime(time.Now())

	var suffix string
	if settings.AddMetricSuffixes {
		suffix = "_unit"
	}
	var wantPromMetrics []wantPrometheusMetric
	for i := 1; i <= histogramCount; i++ {
		m := metrics.AppendEmpty()
		m.SetEmptyHistogram()
		m.SetName(fmt.Sprintf("histogram-%v", i))
		m.SetDescription("histogram")
		m.SetUnit("unit")
		m.Histogram().SetAggregationTemporality(temporality)
		h := m.Histogram().DataPoints().AppendEmpty()
		h.SetTimestamp(ts)

		// Set 50 samples, 10 each with values 0.5, 1, 2, 4, and 8
		h.SetCount(50)
		h.SetSum(155)
		h.BucketCounts().FromRaw([]uint64{10, 10, 10, 10, 10, 0})
		h.ExplicitBounds().FromRaw([]float64{.5, 1, 2, 4, 8, 16}) // Bucket boundaries include the upper limit (ie. each sample is on the upper limit of its bucket)

		generateAttributes(h.Attributes(), "series", labelsPerMetric)
		generateExemplars(h.Exemplars(), exemplarsPerSeries, ts)

		metricType := model.MetricTypeHistogram
		if temporality != pmetric.AggregationTemporalityCumulative {
			// We're in an early phase of implementing delta support (proposal: https://github.com/prometheus/proposals/pull/48/)
			// We don't have a proper way to flag delta metrics yet, therefore marking the metric type as unknown for now.
			metricType = model.MetricTypeUnknown
		}
		wantPromMetrics = append(wantPromMetrics, wantPrometheusMetric{
			name:        fmt.Sprintf("histogram_%d%s_bucket", i, suffix),
			familyName:  fmt.Sprintf("histogram_%d%s", i, suffix),
			metricType:  metricType,
			unit:        "unit",
			description: "histogram",
		})
		wantPromMetrics = append(wantPromMetrics, wantPrometheusMetric{
			name:        fmt.Sprintf("histogram_%d%s_count", i, suffix),
			familyName:  fmt.Sprintf("histogram_%d%s", i, suffix),
			metricType:  metricType,
			unit:        "unit",
			description: "histogram",
		})
		wantPromMetrics = append(wantPromMetrics, wantPrometheusMetric{
			name:        fmt.Sprintf("histogram_%d%s_sum", i, suffix),
			familyName:  fmt.Sprintf("histogram_%d%s", i, suffix),
			metricType:  metricType,
			unit:        "unit",
			description: "histogram",
		})
	}

	for i := 1; i <= nonHistogramCount; i++ {
		m := metrics.AppendEmpty()
		m.SetEmptySum()
		m.SetName(fmt.Sprintf("non.monotonic.sum-%v", i))
		m.SetDescription("sum")
		m.SetUnit("unit")
		m.Sum().SetAggregationTemporality(temporality)
		point := m.Sum().DataPoints().AppendEmpty()
		point.SetTimestamp(ts)
		point.SetDoubleValue(1.23)
		generateAttributes(point.Attributes(), "series", labelsPerMetric)
		generateExemplars(point.Exemplars(), exemplarsPerSeries, ts)

		metricType := model.MetricTypeGauge
		if temporality != pmetric.AggregationTemporalityCumulative {
			// We're in an early phase of implementing delta support (proposal: https://github.com/prometheus/proposals/pull/48/)
			// We don't have a proper way to flag delta metrics yet, therefore marking the metric type as unknown for now.
			metricType = model.MetricTypeUnknown
		}
		wantPromMetrics = append(wantPromMetrics, wantPrometheusMetric{
			name:        fmt.Sprintf("non_monotonic_sum_%d%s", i, suffix),
			familyName:  fmt.Sprintf("non_monotonic_sum_%d%s", i, suffix),
			metricType:  metricType,
			unit:        "unit",
			description: "sum",
		})
	}

	for i := 1; i <= nonHistogramCount; i++ {
		m := metrics.AppendEmpty()
		m.SetEmptySum()
		m.SetName(fmt.Sprintf("monotonic.sum-%v", i))
		m.SetDescription("sum")
		m.SetUnit("unit")
		m.Sum().SetAggregationTemporality(temporality)
		m.Sum().SetIsMonotonic(true)
		point := m.Sum().DataPoints().AppendEmpty()
		point.SetTimestamp(ts)
		point.SetDoubleValue(1.23)
		generateAttributes(point.Attributes(), "series", labelsPerMetric)
		generateExemplars(point.Exemplars(), exemplarsPerSeries, ts)

		var counterSuffix string
		if settings.AddMetricSuffixes {
			counterSuffix = suffix + "_total"
		}

		metricType := model.MetricTypeCounter
		if temporality != pmetric.AggregationTemporalityCumulative {
			// We're in an early phase of implementing delta support (proposal: https://github.com/prometheus/proposals/pull/48/)
			// We don't have a proper way to flag delta metrics yet, therefore marking the metric type as unknown for now.
			metricType = model.MetricTypeUnknown
		}
		wantPromMetrics = append(wantPromMetrics, wantPrometheusMetric{
			name:        fmt.Sprintf("monotonic_sum_%d%s", i, counterSuffix),
			familyName:  fmt.Sprintf("monotonic_sum_%d%s", i, counterSuffix),
			metricType:  metricType,
			unit:        "unit",
			description: "sum",
		})
	}

	for i := 1; i <= nonHistogramCount; i++ {
		m := metrics.AppendEmpty()
		m.SetEmptyGauge()
		m.SetName(fmt.Sprintf("gauge-%v", i))
		m.SetDescription("gauge")
		m.SetUnit("unit")
		point := m.Gauge().DataPoints().AppendEmpty()
		point.SetTimestamp(ts)
		point.SetDoubleValue(1.23)
		generateAttributes(point.Attributes(), "series", labelsPerMetric)
		generateExemplars(point.Exemplars(), exemplarsPerSeries, ts)

		wantPromMetrics = append(wantPromMetrics, wantPrometheusMetric{
			name:        fmt.Sprintf("gauge_%d%s", i, suffix),
			familyName:  fmt.Sprintf("gauge_%d%s", i, suffix),
			metricType:  model.MetricTypeGauge,
			unit:        "unit",
			description: "gauge",
		})
	}

	wantPromMetrics = append(wantPromMetrics, wantPrometheusMetric{
		name:       "target_info",
		familyName: "target_info",
	})
	return request, wantPromMetrics
}

func generateAttributes(m pcommon.Map, prefix string, count int) {
	for i := 1; i <= count; i++ {
		m.PutStr(fmt.Sprintf("%v-name-%v", prefix, i), fmt.Sprintf("value-%v", i))
	}
}

func generateExemplars(exemplars pmetric.ExemplarSlice, count int, ts pcommon.Timestamp) {
	for i := 1; i <= count; i++ {
		e := exemplars.AppendEmpty()
		e.SetTimestamp(ts)
		e.SetDoubleValue(2.22)
		e.SetSpanID(pcommon.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08})
		e.SetTraceID(pcommon.TraceID{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f})
	}
}

// createMultiScopeExportRequest creates an export request with multiple scopes per resource.
// This is useful for benchmarking resource-level label caching, where cached resource labels
// (job, instance, promoted attributes) should be computed once and reused across all scopes.
func createMultiScopeExportRequest(
	resourceAttributeCount int,
	scopeCount int,
	metricsPerScope int,
	labelsPerMetric int,
	scopeAttributeCount int,
) pmetricotlp.ExportRequest {
	request := pmetricotlp.NewExportRequest()
	ts := pcommon.NewTimestampFromTime(time.Now())

	rm := request.Metrics().ResourceMetrics().AppendEmpty()
	generateAttributes(rm.Resource().Attributes(), "resource", resourceAttributeCount)

	// Set service attributes for job/instance label generation
	rm.Resource().Attributes().PutStr("service.name", "test-service")
	rm.Resource().Attributes().PutStr("service.namespace", "test-namespace")
	rm.Resource().Attributes().PutStr("service.instance.id", "instance-1")

	for s := range scopeCount {
		scopeMetrics := rm.ScopeMetrics().AppendEmpty()
		scope := scopeMetrics.Scope()
		scope.SetName(fmt.Sprintf("scope-%d", s))
		scope.SetVersion("1.0.0")
		generateAttributes(scope.Attributes(), "scope", scopeAttributeCount)

		metrics := scopeMetrics.Metrics()
		for m := range metricsPerScope {
			metric := metrics.AppendEmpty()
			metric.SetName(fmt.Sprintf("gauge_s%d_m%d", s, m))
			metric.SetDescription("gauge metric")
			metric.SetUnit("unit")
			point := metric.SetEmptyGauge().DataPoints().AppendEmpty()
			point.SetTimestamp(ts)
			point.SetDoubleValue(float64(m))
			generateAttributes(point.Attributes(), "series", labelsPerMetric)
		}
	}

	return request
}

// createRepeatedLabelsExportRequest creates an export request where the same label names
// appear repeatedly across many datapoints. This is useful for benchmarking the label
// sanitization cache, which should reduce allocations when the same label names are seen multiple times.
func createRepeatedLabelsExportRequest(
	uniqueLabelNames int,
	datapointCount int,
	labelsPerDatapoint int,
) pmetricotlp.ExportRequest {
	request := pmetricotlp.NewExportRequest()
	ts := pcommon.NewTimestampFromTime(time.Now())

	rm := request.Metrics().ResourceMetrics().AppendEmpty()
	rm.Resource().Attributes().PutStr("service.name", "test-service")
	rm.Resource().Attributes().PutStr("service.instance.id", "instance-1")

	metrics := rm.ScopeMetrics().AppendEmpty().Metrics()

	// Pre-generate label names that will be reused.
	labelNames := make([]string, uniqueLabelNames)
	for i := range uniqueLabelNames {
		labelNames[i] = fmt.Sprintf("label.name.%d", i)
	}

	for d := range datapointCount {
		metric := metrics.AppendEmpty()
		metric.SetName(fmt.Sprintf("gauge_%d", d))
		metric.SetDescription("gauge metric")
		metric.SetUnit("unit")
		point := metric.SetEmptyGauge().DataPoints().AppendEmpty()
		point.SetTimestamp(ts)
		point.SetDoubleValue(float64(d))

		// Add labels using the same label names (cycling through them).
		for l := range labelsPerDatapoint {
			labelName := labelNames[l%uniqueLabelNames]
			point.Attributes().PutStr(labelName, fmt.Sprintf("value-%d-%d", d, l))
		}
	}

	return request
}

// createMultiResourceExportRequest creates an export request with multiple ResourceMetrics.
// This is useful for benchmarking the overhead of cache clearing between resources and
// verifying that caching still helps within each resource.
func createMultiResourceExportRequest(
	resourceCount int,
	resourceAttributeCount int,
	metricsPerResource int,
	labelsPerMetric int,
) pmetricotlp.ExportRequest {
	request := pmetricotlp.NewExportRequest()
	ts := pcommon.NewTimestampFromTime(time.Now())

	for r := range resourceCount {
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		generateAttributes(rm.Resource().Attributes(), "resource", resourceAttributeCount)

		// Set unique service attributes per resource for job/instance label generation.
		rm.Resource().Attributes().PutStr("service.name", fmt.Sprintf("service-%d", r))
		rm.Resource().Attributes().PutStr("service.namespace", "test-namespace")
		rm.Resource().Attributes().PutStr("service.instance.id", fmt.Sprintf("instance-%d", r))

		metrics := rm.ScopeMetrics().AppendEmpty().Metrics()
		for m := range metricsPerResource {
			metric := metrics.AppendEmpty()
			metric.SetName(fmt.Sprintf("gauge_r%d_m%d", r, m))
			metric.SetDescription("gauge metric")
			metric.SetUnit("unit")
			point := metric.SetEmptyGauge().DataPoints().AppendEmpty()
			point.SetTimestamp(ts)
			point.SetDoubleValue(float64(m))
			generateAttributes(point.Attributes(), "series", labelsPerMetric)
		}
	}

	return request
}

// BenchmarkFromMetrics_LabelCaching_MultipleDatapointsPerResource benchmarks the resource-level
// label caching optimization. With caching, resource labels (job, instance, promoted
// attributes) should be computed once per ResourceMetrics and reused for all datapoints.
func BenchmarkFromMetrics_LabelCaching_MultipleDatapointsPerResource(b *testing.B) {
	const (
		labelsPerMetric     = 5
		scopeAttributeCount = 3
	)
	for _, resourceAttrs := range []int{5, 50} {
		for _, scopeCount := range []int{1, 10} {
			for _, metricsPerScope := range []int{10, 100} {
				b.Run(fmt.Sprintf("res_attrs=%d/scopes=%d/metrics=%d", resourceAttrs, scopeCount, metricsPerScope), func(b *testing.B) {
					settings := Settings{
						PromoteResourceAttributes: NewPromoteResourceAttributes(config.OTLPConfig{
							PromoteAllResourceAttributes: true,
						}),
					}
					payload := createMultiScopeExportRequest(
						resourceAttrs,
						scopeCount,
						metricsPerScope,
						labelsPerMetric,
						scopeAttributeCount,
					)
					b.ReportAllocs()
					b.ResetTimer()

					for b.Loop() {
						app := &noOpAppender{}
						converter := NewPrometheusConverter(app)
						_, err := converter.FromMetrics(context.Background(), payload.Metrics(), settings)
						require.NoError(b, err)
					}
				})
			}
		}
	}
}

// BenchmarkFromMetrics_LabelCaching_RepeatedLabelNames benchmarks the label sanitization cache.
// When the same label names appear across many datapoints, the sanitization should
// only happen once per unique label name within a ResourceMetrics.
func BenchmarkFromMetrics_LabelCaching_RepeatedLabelNames(b *testing.B) {
	const labelsPerDatapoint = 20
	for _, uniqueLabels := range []int{5, 50} {
		for _, datapoints := range []int{100, 1000} {
			b.Run(fmt.Sprintf("unique_labels=%d/datapoints=%d", uniqueLabels, datapoints), func(b *testing.B) {
				settings := Settings{}
				payload := createRepeatedLabelsExportRequest(
					uniqueLabels,
					datapoints,
					labelsPerDatapoint,
				)
				b.ReportAllocs()
				b.ResetTimer()

				for b.Loop() {
					app := &noOpAppender{}
					converter := NewPrometheusConverter(app)
					_, err := converter.FromMetrics(context.Background(), payload.Metrics(), settings)
					require.NoError(b, err)
				}
			})
		}
	}
}

// BenchmarkFromMetrics_LabelCaching_ScopeMetadata benchmarks scope-level label caching when
// PromoteScopeMetadata is enabled. Scope metadata labels (otel_scope_name, version, etc.)
// should be computed once per ScopeMetrics and reused for all metrics within that scope.
func BenchmarkFromMetrics_LabelCaching_ScopeMetadata(b *testing.B) {
	const (
		resourceAttributeCount = 5
		labelsPerMetric        = 5
	)
	for _, scopeAttrs := range []int{0, 10} {
		for _, metricsPerScope := range []int{10, 100} {
			b.Run(fmt.Sprintf("scope_attrs=%d/metrics=%d", scopeAttrs, metricsPerScope), func(b *testing.B) {
				settings := Settings{
					PromoteScopeMetadata: true,
				}
				payload := createMultiScopeExportRequest(
					resourceAttributeCount,
					1, // single scope to isolate scope caching benefit
					metricsPerScope,
					labelsPerMetric,
					scopeAttrs,
				)
				b.ReportAllocs()
				b.ResetTimer()

				for b.Loop() {
					app := &noOpAppender{}
					converter := NewPrometheusConverter(app)
					_, err := converter.FromMetrics(context.Background(), payload.Metrics(), settings)
					require.NoError(b, err)
				}
			})
		}
	}
}

// BenchmarkFromMetrics_LabelCaching_MultipleResources benchmarks requests with multiple
// ResourceMetrics. The label sanitization cache is cleared between resources, so this
// measures the overhead of cache clearing and verifies caching helps within each resource.
func BenchmarkFromMetrics_LabelCaching_MultipleResources(b *testing.B) {
	const (
		resourceAttributeCount = 10
		labelsPerMetric        = 10
	)
	for _, resourceCount := range []int{1, 10, 50} {
		for _, metricsPerResource := range []int{10, 100} {
			b.Run(fmt.Sprintf("resources=%d/metrics=%d", resourceCount, metricsPerResource), func(b *testing.B) {
				settings := Settings{
					PromoteResourceAttributes: NewPromoteResourceAttributes(config.OTLPConfig{
						PromoteAllResourceAttributes: true,
					}),
				}
				payload := createMultiResourceExportRequest(
					resourceCount,
					resourceAttributeCount,
					metricsPerResource,
					labelsPerMetric,
				)
				b.ReportAllocs()
				b.ResetTimer()

				for b.Loop() {
					app := &noOpAppender{}
					converter := NewPrometheusConverter(app)
					_, err := converter.FromMetrics(context.Background(), payload.Metrics(), settings)
					require.NoError(b, err)
				}
			})
		}
	}
}
