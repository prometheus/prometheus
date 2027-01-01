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

package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/otlptranslator"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/util/teststorage"
)

type sample = teststorage.Sample

func TestOTLPWriteHandler(t *testing.T) {
	ts := time.Now()
	st := ts.Add(-1 * time.Millisecond)

	// Expected samples passed via OTLP request without details (labels for now) that
	// depend on translation or type and unit labels options.
	expectedSamplesWithoutLabelsFn := func() []sample {
		return []sample{
			{
				M: metadata.Metadata{Type: model.MetricTypeCounter, Unit: "bytes", Help: "test-counter-description"},
				V: 10.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts), ES: []exemplar.Exemplar{
					{
						Labels: labels.FromStrings("span_id", "0001020304050607", "trace_id", "000102030405060708090a0b0c0d0e0f"),
						Value:  10, Ts: timestamp.FromTime(ts), HasTs: true,
					},
				},
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeGauge, Unit: "bytes", Help: "test-gauge-description"},
				V: 10.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 30.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 12.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 2.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 4.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 6.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 8.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 10.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 12.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-histogram-description"},
				V: 12.0, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "bytes", Help: "test-exponential-histogram-description"},
				H: &histogram.Histogram{
					Count:           10,
					Sum:             30.0,
					Schema:          2,
					ZeroThreshold:   0,
					ZeroCount:       2,
					PositiveSpans:   []histogram.Span{{Offset: 1, Length: 5}},
					PositiveBuckets: []int64{2, 0, 0, 0, 0},
				}, ST: timestamp.FromTime(st), T: timestamp.FromTime(ts),
			},
			{
				M: metadata.Metadata{Type: model.MetricTypeGauge, Unit: "", Help: "Target metadata"}, V: 1, T: timestamp.FromTime(ts),
			},
		}
	}

	exportRequest := generateOTLPWriteRequest(ts, st)
	for _, testCase := range []struct {
		name                   string
		otlpCfg                config.OTLPConfig
		typeAndUnitLabels      bool
		openMetricsFloatLabels bool
		expectedLabelsAndMFs   []sample
	}{
		{
			name: "NoTranslation/NoTypeAndUnitLabels",
			otlpCfg: config.OTLPConfig{
				TranslationStrategy: otlptranslator.NoTranslation,
			},
			expectedLabelsAndMFs: []sample{
				{MF: "test.counter", L: labels.FromStrings(model.MetricNameLabel, "test.counter", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.gauge", L: labels.FromStrings(model.MetricNameLabel, "test.gauge", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_sum", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_count", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "1")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "2")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "3")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "4")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "5")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "+Inf")},
				{MF: "test.exponential.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.exponential.histogram", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "target_info", L: labels.FromStrings(model.MetricNameLabel, "target_info", "host.name", "test-host", "instance", "test-instance", "job", "test-service")},
			},
		},
		{
			name: "NoTranslation/WithTypeAndUnitLabels",
			otlpCfg: config.OTLPConfig{
				TranslationStrategy: otlptranslator.NoTranslation,
			},
			typeAndUnitLabels: true,
			expectedLabelsAndMFs: []sample{
				{MF: "test.counter", L: labels.FromStrings(model.MetricNameLabel, "test.counter", "__type__", "counter", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.gauge", L: labels.FromStrings(model.MetricNameLabel, "test.gauge", "__type__", "gauge", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_sum", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_count", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "1")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "2")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "3")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "4")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "5")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "+Inf")},
				{MF: "test.exponential.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.exponential.histogram", "__type__", "histogram", "__unit__", "bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "target_info", L: labels.FromStrings(model.MetricNameLabel, "target_info", "host.name", "test-host", "instance", "test-instance", "job", "test-service")},
			},
		},
		// For the following cases, skip type and unit cases, it has nothing todo with translation.
		{
			name: "UnderscoreEscapingWithSuffixes",
			otlpCfg: config.OTLPConfig{
				TranslationStrategy: otlptranslator.UnderscoreEscapingWithSuffixes,
			},
			expectedLabelsAndMFs: []sample{
				{MF: "test_counter_bytes_total", L: labels.FromStrings(model.MetricNameLabel, "test_counter_bytes_total", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_gauge_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_gauge_bytes", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_sum", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_count", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "0")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "1")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "2")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "3")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "4")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "5")},
				{MF: "test_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bytes_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "+Inf")},
				{MF: "test_exponential_histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test_exponential_histogram_bytes", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "target_info", L: labels.FromStrings(model.MetricNameLabel, "target_info", "host_name", "test-host", "instance", "test-instance", "job", "test-service")},
			},
		},
		{
			name: "UnderscoreEscapingWithoutSuffixes",
			otlpCfg: config.OTLPConfig{
				TranslationStrategy: otlptranslator.UnderscoreEscapingWithoutSuffixes,
			},
			expectedLabelsAndMFs: []sample{
				{MF: "test_counter", L: labels.FromStrings(model.MetricNameLabel, "test_counter", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_gauge", L: labels.FromStrings(model.MetricNameLabel, "test_gauge", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_sum", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_count", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "0")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "1")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "2")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "3")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "4")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "5")},
				{MF: "test_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_histogram_bucket", "foo_bar", "baz", "instance", "test-instance", "job", "test-service", "le", "+Inf")},
				{MF: "test_exponential_histogram", L: labels.FromStrings(model.MetricNameLabel, "test_exponential_histogram", "foo_bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "target_info", L: labels.FromStrings(model.MetricNameLabel, "target_info", "host_name", "test-host", "instance", "test-instance", "job", "test-service")},
			},
		},
		{
			name: "NoUTF8EscapingWithSuffixes",
			otlpCfg: config.OTLPConfig{
				TranslationStrategy: otlptranslator.NoUTF8EscapingWithSuffixes,
			},
			expectedLabelsAndMFs: []sample{
				// TODO: Counter MF name looks likea bug. Uncovered in unrelated refactor. fix it.
				{MF: "test.counter_bytes_total", L: labels.FromStrings(model.MetricNameLabel, "test.counter_bytes_total", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.gauge_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.gauge_bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_sum", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_count", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "0")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "1")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "2")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "3")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "4")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "5")},
				{MF: "test.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bytes_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "+Inf")},
				{MF: "test.exponential.histogram_bytes", L: labels.FromStrings(model.MetricNameLabel, "test.exponential.histogram_bytes", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "target_info", L: labels.FromStrings(model.MetricNameLabel, "target_info", "host.name", "test-host", "instance", "test-instance", "job", "test-service")},
			},
		},
		{
			name: "NoTranslation/WithOpenMetricsFloatLabels",
			otlpCfg: config.OTLPConfig{
				TranslationStrategy: otlptranslator.NoTranslation,
			},
			openMetricsFloatLabels: true,
			expectedLabelsAndMFs: []sample{
				{MF: "test.counter", L: labels.FromStrings(model.MetricNameLabel, "test.counter", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.gauge", L: labels.FromStrings(model.MetricNameLabel, "test.gauge", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_sum", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_count", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "0.0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "1.0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "2.0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "3.0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "4.0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "5.0")},
				{MF: "test.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.histogram_bucket", "foo.bar", "baz", "instance", "test-instance", "job", "test-service", "le", "+Inf")},
				{MF: "test.exponential.histogram", L: labels.FromStrings(model.MetricNameLabel, "test.exponential.histogram", "foo.bar", "baz", "instance", "test-instance", "job", "test-service")},
				{MF: "target_info", L: labels.FromStrings(model.MetricNameLabel, "target_info", "host.name", "test-host", "instance", "test-instance", "job", "test-service")},
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			otlpOpts := OTLPOptions{
				EnableTypeAndUnitLabels:      testCase.typeAndUnitLabels,
				EnableOpenMetricsFloatLabels: testCase.openMetricsFloatLabels,
			}
			appendable := handleOTLP(t, exportRequest, testCase.otlpCfg, otlpOpts)

			// Compile final expected samples.
			expectedSamples := expectedSamplesWithoutLabelsFn()
			for i, s := range testCase.expectedLabelsAndMFs {
				expectedSamples[i].L = s.L
				expectedSamples[i].MF = s.MF
			}
			teststorage.RequireEqual(t, expectedSamples, appendable.ResultSamples())
		})
	}

	t.Run("summary openmetrics float labels", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test_summary")
		dp := m.SetEmptySummary().DataPoints().AppendEmpty()
		dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
		dp.SetCount(3)
		dp.SetSum(6)
		for i, q := range []float64{0, 0.5, 1} {
			qv := dp.QuantileValues().AppendEmpty()
			qv.SetQuantile(q)
			qv.SetValue(float64(i + 1))
		}

		for _, tc := range []struct {
			name          string
			enableOMFloat bool
			wantQuantiles []string
		}{
			{name: "disabled", enableOMFloat: false, wantQuantiles: []string{"0", "0.5", "1"}},
			{name: "enabled", enableOMFloat: true, wantQuantiles: []string{"0.0", "0.5", "1.0"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				appendable := handleOTLP(t, request, config.DefaultOTLPConfig, OTLPOptions{
					EnableOpenMetricsFloatLabels: tc.enableOMFloat,
				})
				wantMeta := metadata.Metadata{Type: model.MetricTypeSummary}
				want := []sample{
					{MF: "test_summary", M: wantMeta, L: labels.FromStrings(model.MetricNameLabel, "test_summary_sum"), T: timestamp.FromTime(ts), V: 6},
					{MF: "test_summary", M: wantMeta, L: labels.FromStrings(model.MetricNameLabel, "test_summary_count"), T: timestamp.FromTime(ts), V: 3},
				}
				for i, q := range tc.wantQuantiles {
					want = append(want, sample{
						MF: "test_summary",
						M:  wantMeta,
						L:  labels.FromStrings(model.MetricNameLabel, "test_summary", model.QuantileLabel, q),
						T:  timestamp.FromTime(ts),
						V:  float64(i + 1),
					})
				}
				teststorage.RequireEqual(t, want, appendable.ResultSamples())
			})
		}
	})

	t.Run("translation warnings metric", func(t *testing.T) {
		newExporterWithCfg := func(otlpCfg config.OTLPConfig) *rwExporter {
			log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
			handler := NewOTLPWriteHandler(log, prometheus.NewRegistry(), teststorage.NewAppendable(), func() config.Config {
				return config.Config{OTLPConfig: otlpCfg}
			}, OTLPOptions{})
			return handler.(*otlpWriteHandler).defaultConsumer.(*rwExporter)
		}
		newExporter := func() *rwExporter {
			return newExporterWithCfg(config.OTLPConfig{TranslationStrategy: otlptranslator.UnderscoreEscapingWithSuffixes})
		}

		t.Run("label name collision", func(t *testing.T) {
			// Two attributes that collide after sanitization (`a.b` and `a_b` both
			// map to `a_b`) produce one collision warning. Escaping must be enabled
			// for the collision to occur, hence UnderscoreEscapingWithSuffixes.
			request := pmetricotlp.NewExportRequest()
			m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("test_gauge")
			dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
			dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
			dp.SetIntValue(1)
			dp.Attributes().PutStr("a.b", "x")
			dp.Attributes().PutStr("a_b", "y")

			ex := newExporter()
			require.Equal(t, 0.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("label_name_collision")))
			require.NoError(t, ex.ConsumeMetrics(t.Context(), request.Metrics()))
			require.Equal(t, 1.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("label_name_collision")))
		})

		t.Run("histogram zero count non-zero sum", func(t *testing.T) {
			// An exponential histogram data point with zero count but a non-zero sum
			// produces one warning in the histogram_zero_count_non_zero_sum category.
			request := pmetricotlp.NewExportRequest()
			m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("test_exponential_histogram")
			m.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
			h := m.ExponentialHistogram().DataPoints().AppendEmpty()
			h.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
			h.SetCount(0)
			h.SetSum(155)

			ex := newExporter()
			require.Equal(t, 0.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("histogram_zero_count_non_zero_sum")))
			require.NoError(t, ex.ConsumeMetrics(t.Context(), request.Metrics()))
			require.Equal(t, 1.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("histogram_zero_count_non_zero_sum")))
		})

		t.Run("empty data points", func(t *testing.T) {
			request := pmetricotlp.NewExportRequest()
			m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("test_empty_gauge")
			m.SetEmptyGauge()

			ex := newExporter()
			require.Equal(t, 0.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("empty_data_points")))
			require.NoError(t, ex.ConsumeMetrics(t.Context(), request.Metrics()))
			require.Equal(t, 1.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("empty_data_points")))
		})

		t.Run("invalid temporality", func(t *testing.T) {
			request := pmetricotlp.NewExportRequest()
			m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("test_delta_sum")
			sum := m.SetEmptySum()
			sum.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
			dp := sum.DataPoints().AppendEmpty()
			dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
			dp.SetIntValue(1)

			ex := newExporter()
			require.Equal(t, 0.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("invalid_temporality")))
			require.NoError(t, ex.ConsumeMetrics(t.Context(), request.Metrics()))
			require.Equal(t, 1.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("invalid_temporality")))
		})

		t.Run("exponential histogram missing sum", func(t *testing.T) {
			request := pmetricotlp.NewExportRequest()
			m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("test_exponential_histogram")
			m.SetEmptyExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
			dp := m.ExponentialHistogram().DataPoints().AppendEmpty()
			dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
			dp.SetCount(1)
			dp.Positive().BucketCounts().FromRaw([]uint64{1})

			ex := newExporter()
			require.Equal(t, 0.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("histogram_missing_sum")))
			require.NoError(t, ex.ConsumeMetrics(t.Context(), request.Metrics()))
			require.Equal(t, 1.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("histogram_missing_sum")))
		})

		t.Run("NHCB histogram missing sum", func(t *testing.T) {
			request := pmetricotlp.NewExportRequest()
			m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("test_nhcb_histogram")
			m.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
			dp := m.Histogram().DataPoints().AppendEmpty()
			dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
			dp.SetCount(1)
			dp.BucketCounts().FromRaw([]uint64{1, 0})
			dp.ExplicitBounds().FromRaw([]float64{1})

			ex := newExporterWithCfg(config.OTLPConfig{
				TranslationStrategy:     otlptranslator.UnderscoreEscapingWithSuffixes,
				ConvertHistogramsToNHCB: true,
			})
			require.Equal(t, 0.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("histogram_missing_sum")))
			require.NoError(t, ex.ConsumeMetrics(t.Context(), request.Metrics()))
			require.Equal(t, 1.0, testutil.ToFloat64(ex.translationWarnings.WithLabelValues("histogram_missing_sum")))
		})
	})

	t.Run("dropped metric does not reject healthy metrics", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			otlpCfg      config.OTLPConfig
			buildDropped func(pmetric.Metric)
		}{
			{
				name: "empty data points",
				buildDropped: func(m pmetric.Metric) {
					m.SetEmptyGauge()
				},
			},
			{
				// Delta temporality is dropped unless native delta ingestion
				// is enabled.
				name: "delta temporality",
				buildDropped: func(m pmetric.Metric) {
					sum := m.SetEmptySum()
					sum.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
					sum.SetIsMonotonic(true)
					dp := sum.DataPoints().AppendEmpty()
					dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
					dp.SetIntValue(1)
				},
			},
			{
				name: "exponential histogram missing sum",
				buildDropped: func(m pmetric.Metric) {
					eh := m.SetEmptyExponentialHistogram()
					eh.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
					dp := eh.DataPoints().AppendEmpty()
					dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
					dp.SetCount(1)
					dp.Positive().BucketCounts().FromRaw([]uint64{1})
				},
			},
			{
				name:    "NHCB histogram missing sum",
				otlpCfg: config.OTLPConfig{ConvertHistogramsToNHCB: true},
				buildDropped: func(m pmetric.Metric) {
					h := m.SetEmptyHistogram()
					h.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
					dp := h.DataPoints().AppendEmpty()
					dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
					dp.SetCount(1)
					dp.BucketCounts().FromRaw([]uint64{1, 0})
					dp.ExplicitBounds().FromRaw([]float64{1})
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request := pmetricotlp.NewExportRequest()
				metrics := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()

				healthy := metrics.AppendEmpty()
				healthy.SetName("healthy_metric")
				dp := healthy.SetEmptyGauge().DataPoints().AppendEmpty()
				dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
				dp.SetIntValue(1)

				dropped := metrics.AppendEmpty()
				dropped.SetName("dropped_metric")
				tc.buildDropped(dropped)

				appendable := handleOTLP(t, request, tc.otlpCfg, OTLPOptions{})
				samples := appendable.ResultSamples()
				require.Len(t, samples, 1)
				require.Equal(t, "healthy_metric", samples[0].L.Get(labels.MetricName))
			})
		}
	})

	t.Run("resource_constant_labels promotes matching resource attributes", func(t *testing.T) {
		request := pmetricotlp.NewExportRequest()
		rm := request.Metrics().ResourceMetrics().AppendEmpty()
		rm.Resource().Attributes().PutStr("service.name", "checkout")
		rm.Resource().Attributes().PutStr("service.instance.id", "inst-1")
		rm.Resource().Attributes().PutStr("k8s.cluster.name", "prod")
		rm.Resource().Attributes().PutStr("k8s.pod.uid", "pod-123")
		rm.Resource().Attributes().PutStr("host.name", "node-1")

		m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("requests_total")
		dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
		dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
		dp.SetIntValue(42)

		otlpCfg := config.DefaultOTLPConfig
		otlpCfg.ResourceConstantLabels = &config.OTLPResourceConstantLabels{
			Included: []string{"k8s.*"},
			Excluded: []string{"k8s.pod.uid"},
		}
		appendable := handleOTLP(t, request, otlpCfg, OTLPOptions{})

		var gotMetric *teststorage.Sample
		for _, s := range appendable.ResultSamples() {
			if s.L.Get(labels.MetricName) == "requests_total" {
				sample := s
				gotMetric = &sample
			}
		}
		require.NotNil(t, gotMetric)
		require.Equal(t, "prod", gotMetric.L.Get("k8s_cluster_name"))
		require.Empty(t, gotMetric.L.Get("k8s_pod_uid"))
		require.Empty(t, gotMetric.L.Get("host_name"))
	})

	t.Run("promoteResourceAttributes caches across requests and rebuilds on config reload", func(t *testing.T) {
		newRequest := func(sampleTS time.Time) pmetric.Metrics {
			request := pmetricotlp.NewExportRequest()
			rm := request.Metrics().ResourceMetrics().AppendEmpty()
			rm.Resource().Attributes().PutStr("service.name", "checkout")
			rm.Resource().Attributes().PutStr("k8s.cluster.name", "prod")
			rm.Resource().Attributes().PutStr("k8s.pod.uid", "pod-123")
			rm.Resource().Attributes().PutStr("host.name", "node-1")
			m := rm.ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
			m.SetName("requests_total")
			dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
			dp.SetTimestamp(pcommon.NewTimestampFromTime(sampleTS))
			dp.SetIntValue(1)
			return request.Metrics()
		}

		currentCfg := config.DefaultOTLPConfig
		appendable := teststorage.NewAppendable()
		handler := NewOTLPWriteHandler(slog.New(slog.DiscardHandler), nil, appendable, func() config.Config {
			return config.Config{OTLPConfig: currentCfg}
		}, OTLPOptions{})
		ex := handler.(*otlpWriteHandler).defaultConsumer.(*rwExporter)

		withCfg := func(fn func(*config.OTLPConfig)) config.OTLPConfig {
			cfg := config.DefaultOTLPConfig
			fn(&cfg)
			return cfg
		}

		steps := []struct {
			name        string
			cfg         config.OTLPConfig
			wantCluster string
			wantPodUID  string
			wantHost    string
		}{
			{
				name: "initial resource_constant_labels",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.ResourceConstantLabels = &config.OTLPResourceConstantLabels{
						Included: []string{"k8s.*"},
						Excluded: []string{"k8s.pod.uid"},
					}
				}),
				wantCluster: "prod",
			},
			{
				name: "update Included",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.ResourceConstantLabels = &config.OTLPResourceConstantLabels{
						Included: []string{"k8s.*", "host.*"},
						Excluded: []string{"k8s.pod.uid"},
					}
				}),
				wantCluster: "prod",
				wantHost:    "node-1",
			},
			{
				name: "update Excluded only",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.ResourceConstantLabels = &config.OTLPResourceConstantLabels{
						Included: []string{"k8s.*", "host.*"},
						Excluded: []string{"host.name"},
					}
				}),
				wantCluster: "prod",
				wantPodUID:  "pod-123",
			},
			{
				name: "switch to default config",
				cfg:  config.DefaultOTLPConfig,
			},
			{
				name: "set PromoteResourceAttributes",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.PromoteResourceAttributes = []string{"host.name"}
				}),
				wantHost: "node-1",
			},
			{
				name: "update PromoteResourceAttributes",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.PromoteResourceAttributes = []string{"k8s.cluster.name"}
				}),
				wantCluster: "prod",
			},
			{
				name: "clear PromoteResourceAttributes",
				cfg:  config.DefaultOTLPConfig,
			},
			{
				name: "enable PromoteAllResourceAttributes",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.PromoteAllResourceAttributes = true
				}),
				wantCluster: "prod",
				wantPodUID:  "pod-123",
				wantHost:    "node-1",
			},
			{
				name: "set IgnoreResourceAttributes",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.PromoteAllResourceAttributes = true
					c.IgnoreResourceAttributes = []string{"k8s.pod.uid"}
				}),
				wantCluster: "prod",
				wantHost:    "node-1",
			},
			{
				name: "update IgnoreResourceAttributes",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.PromoteAllResourceAttributes = true
					c.IgnoreResourceAttributes = []string{"host.name"}
				}),
				wantCluster: "prod",
				wantPodUID:  "pod-123",
			},
			{
				name: "switch from existing fields back to resource_constant_labels",
				cfg: withCfg(func(c *config.OTLPConfig) {
					c.ResourceConstantLabels = &config.OTLPResourceConstantLabels{
						Included: []string{"host.*"},
					}
				}),
				wantHost: "node-1",
			},
		}

		var prev *cachedPromoteResourceAttributes
		for i, step := range steps {
			currentCfg = step.cfg
			stepTS := ts.Add(time.Duration(i) * time.Second)
			require.NoError(t, ex.ConsumeMetrics(t.Context(), newRequest(stepTS)), step.name)

			cached := ex.promotedAttrs.Load()
			require.NotNil(t, cached, step.name)
			if prev != nil {
				require.NotSame(t, prev.compiled, cached.compiled, "step %q should invalidate cached matcher", step.name)
			}
			require.Same(t, cached.compiled, ex.promoteResourceAttributes(step.cfg), "step %q should reuse cached matcher", step.name)
			prev = cached

			wantTS := timestamp.FromTime(stepTS)
			var gotMetric *teststorage.Sample
			for _, s := range appendable.ResultSamples() {
				if s.L.Get(labels.MetricName) == "requests_total" && s.T == wantTS {
					sample := s
					gotMetric = &sample
				}
			}
			require.NotNil(t, gotMetric, "missing sample for step %q", step.name)
			require.Equal(t, step.wantCluster, gotMetric.L.Get("k8s_cluster_name"), step.name)
			require.Equal(t, step.wantPodUID, gotMetric.L.Get("k8s_pod_uid"), step.name)
			require.Equal(t, step.wantHost, gotMetric.L.Get("host_name"), step.name)
		}

		// Concurrent ConsumeMetrics calls and config swaps remain race-free.
		var mu sync.RWMutex
		concurrentCfg := steps[1].cfg
		concurrentHandler := NewOTLPWriteHandler(slog.New(slog.DiscardHandler), nil, discardAppendable{}, func() config.Config {
			mu.RLock()
			defer mu.RUnlock()
			return config.Config{OTLPConfig: concurrentCfg}
		}, OTLPOptions{})
		concurrentEx := concurrentHandler.(*otlpWriteHandler).defaultConsumer.(*rwExporter)
		concurrentMD := newRequest(ts)

		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := range 20 {
					if id == 0 && j%5 == 0 {
						mu.Lock()
						if j%10 == 0 {
							concurrentCfg = steps[1].cfg
						} else {
							concurrentCfg = steps[4].cfg
						}
						mu.Unlock()
					}
					if err := concurrentEx.ConsumeMetrics(t.Context(), concurrentMD); err != nil {
						t.Errorf("ConsumeMetrics failed: %v", err)
					}
				}
			}(i)
		}
		wg.Wait()
	})

	t.Run("future exemplar is dropped without failing request", func(t *testing.T) {
		for _, exOffset := range []time.Duration{0, time.Hour} {
			t.Run(exOffset.String(), func(t *testing.T) {
				now := time.Now()
				request := pmetricotlp.NewExportRequest()
				m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
				m.SetName("test_histogram")
				eh := m.SetEmptyExponentialHistogram()
				eh.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
				dp := eh.DataPoints().AppendEmpty()
				dp.SetTimestamp(pcommon.NewTimestampFromTime(now))
				dp.SetCount(1)
				dp.SetSum(1)
				dp.SetScale(0)
				dp.Positive().BucketCounts().FromRaw([]uint64{1})
				ex := dp.Exemplars().AppendEmpty()
				ex.SetTimestamp(pcommon.NewTimestampFromTime(now.Add(exOffset)))
				ex.SetDoubleValue(1)
				ex.SetTraceID(pcommon.TraceID{1})

				appendable := handleOTLP(t, request, config.OTLPConfig{}, OTLPOptions{})
				samples := appendable.ResultSamples()
				require.Len(t, samples, 1, "histogram sample should be stored")
				if exOffset == 0 {
					require.Len(t, samples[0].ES, 1)
				} else {
					require.Empty(t, samples[0].ES)
				}
			})
		}
	})

	t.Run("exemplars out of timestamp order are all stored", func(t *testing.T) {
		opts := tsdb.DefaultOptions()
		opts.EnableExemplarStorage = true
		opts.MaxExemplars = 10
		db, err := tsdb.Open(t.TempDir(), nil, nil, opts, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })

		now := time.Now()
		request := pmetricotlp.NewExportRequest()
		m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
		m.SetName("test_counter")
		sum := m.SetEmptySum()
		sum.SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
		sum.SetIsMonotonic(true)
		dp := sum.DataPoints().AppendEmpty()
		dp.SetTimestamp(pcommon.NewTimestampFromTime(now))
		dp.SetDoubleValue(1)
		// The newer exemplar comes first.
		for i, offset := range []time.Duration{0, -time.Second} {
			ex := dp.Exemplars().AppendEmpty()
			ex.SetTimestamp(pcommon.NewTimestampFromTime(now.Add(offset)))
			ex.SetDoubleValue(float64(i))
			ex.SetTraceID(pcommon.TraceID{byte(i + 1)})
		}

		buf, err := request.MarshalProto()
		require.NoError(t, err)
		req, err := http.NewRequest("", "", bytes.NewReader(buf))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/x-protobuf")
		handler := NewOTLPWriteHandler(slog.New(slog.DiscardHandler), nil, db, func() config.Config {
			return config.Config{}
		}, OTLPOptions{})
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		require.Equal(t, http.StatusOK, recorder.Code)

		q, err := db.ExemplarQuerier(t.Context())
		require.NoError(t, err)
		res, err := q.Select(math.MinInt64, math.MaxInt64, []*labels.Matcher{
			labels.MustNewMatcher(labels.MatchRegexp, model.MetricNameLabel, ".+"),
		})
		require.NoError(t, err)
		require.Len(t, res, 1)
		require.Len(t, res[0].Exemplars, 2)
	})

	t.Run("concurrent requests", func(t *testing.T) {
		handler, payload := newOTLPWriteHandlerFixture(t)

		const requests = 64
		statuses := make(chan int, requests)
		var wg sync.WaitGroup
		for range requests {
			wg.Go(func() {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, newOTLPWriteHandlerRequest(payload))
				statuses <- recorder.Code
			})
		}
		wg.Wait()
		close(statuses)

		for status := range statuses {
			require.Equal(t, http.StatusOK, status)
		}
	})

	t.Run("metadata WAL", func(t *testing.T) {
		for _, packed := range []bool{true, false} {
			for _, stress := range []bool{false, true} {
				for _, state := range []string{"new", "changed", "unchanged", "distinct series"} {
					t.Run(fmt.Sprintf("packed=%t/stress=%t/%s", packed, stress, state), func(t *testing.T) {
						dir := t.TempDir()
						db := openOTLPMetadataDB(t, dir, true)
						defer func() { require.NoError(t, db.Close()) }()
						handler := newOTLPMetadataHandler(db)
						a, b := otlpMetadataDescriptions(stress)
						series, observations := 1, 64
						if state == "distinct series" {
							series, observations = 64, 1
						}
						first, initialEntries := 0, 0
						if state == "changed" || state == "unchanged" {
							serveOTLPMetadata(t, handler, otlpMetadataRequest(series, 1, 0, []string{a}, packed))
							first = 1
							initialEntries = len(readOTLPMetadataWAL(t, db))
						}
						description := a
						if state == "changed" {
							description = b
						}
						serveOTLPMetadata(t, handler, otlpMetadataRequest(series, observations, first, []string{description}, packed))
						entries := readOTLPMetadataWAL(t, db)[initialEntries:]
						wantEntries := series
						if state == "unchanged" {
							wantEntries = 0
						}
						gotEntries := len(entries)
						require.Equal(t, wantEntries, gotEntries, "metadata entry count")
						for _, entry := range entries {
							require.Equal(t, uint8(record.Gauge), entry.Type)
							require.Empty(t, entry.Unit)
							require.Equal(t, description, entry.Help)
						}
						for replay := range 2 {
							requireOTLPMetadataSamples(t, db, series, first+observations)
							if replay == 0 {
								require.NoError(t, db.Close())
								db = openOTLPMetadataDB(t, dir, true)
							}
						}
					})
				}
			}
		}

		t.Run("return to committed description", func(t *testing.T) {
			dir := t.TempDir()
			db := openOTLPMetadataDB(t, dir, true)
			defer func() { require.NoError(t, db.Close()) }()
			handler := newOTLPMetadataHandler(db)
			a, b := otlpMetadataDescriptions(false)
			serveOTLPMetadata(t, handler, otlpMetadataRequest(1, 1, 0, []string{a}, false))
			initialEntries := len(readOTLPMetadataWAL(t, db))
			serveOTLPMetadata(t, handler, otlpMetadataRequest(1, 2, 1, []string{b, a}, false))
			entries := readOTLPMetadataWAL(t, db)[initialEntries:]
			wantEntries, gotEntries := 2, len(entries)
			require.Equal(t, wantEntries, gotEntries, "metadata entry count")
			require.Equal(t, entries[0].Ref, entries[1].Ref)
			require.Equal(t, []string{b, a}, []string{entries[0].Help, entries[1].Help})
			for replay := range 2 {
				requireOTLPMetadataSamples(t, db, 1, 3)
				if replay == 0 {
					require.NoError(t, db.Close())
					db = openOTLPMetadataDB(t, dir, true)
				}
			}
		})
	})
}

func handleOTLP(t *testing.T, exportRequest pmetricotlp.ExportRequest, otlpCfg config.OTLPConfig, otlpOpts OTLPOptions) *teststorage.Appendable {
	t.Helper()

	buf, err := exportRequest.MarshalProto()
	require.NoError(t, err)

	req, err := http.NewRequest("", "", bytes.NewReader(buf))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	appendable := teststorage.NewAppendable()
	handler := NewOTLPWriteHandler(log, nil, appendable, func() config.Config {
		return config.Config{
			OTLPConfig: otlpCfg,
		}
	}, otlpOpts)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	resp := recorder.Result()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	return appendable
}

func generateOTLPWriteRequest(timestamp, startTime time.Time) pmetricotlp.ExportRequest {
	d := pmetric.NewMetrics()

	// Generate One Counter, One Gauge, One Histogram, One Exponential-Histogram
	// with resource attributes: service.name="test-service", service.instance.id="test-instance", host.name="test-host"
	// with metric attribute: foo.bar="baz"

	resourceMetric := d.ResourceMetrics().AppendEmpty()
	resourceMetric.Resource().Attributes().PutStr("service.name", "test-service")
	resourceMetric.Resource().Attributes().PutStr("service.instance.id", "test-instance")
	resourceMetric.Resource().Attributes().PutStr("host.name", "test-host")

	scopeMetric := resourceMetric.ScopeMetrics().AppendEmpty()

	// Generate One Counter
	counterMetric := scopeMetric.Metrics().AppendEmpty()
	counterMetric.SetName("test.counter")
	counterMetric.SetDescription("test-counter-description")
	counterMetric.SetUnit("By")
	counterMetric.SetEmptySum()
	counterMetric.Sum().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)
	counterMetric.Sum().SetIsMonotonic(true)

	counterDataPoint := counterMetric.Sum().DataPoints().AppendEmpty()
	counterDataPoint.SetTimestamp(pcommon.NewTimestampFromTime(timestamp))
	counterDataPoint.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	counterDataPoint.SetDoubleValue(10.0)
	counterDataPoint.Attributes().PutStr("foo.bar", "baz")

	counterExemplar := counterDataPoint.Exemplars().AppendEmpty()

	counterExemplar.SetTimestamp(pcommon.NewTimestampFromTime(timestamp))
	counterExemplar.SetDoubleValue(10.0)
	counterExemplar.SetSpanID(pcommon.SpanID{0, 1, 2, 3, 4, 5, 6, 7})
	counterExemplar.SetTraceID(pcommon.TraceID{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})

	// Generate One Gauge
	gaugeMetric := scopeMetric.Metrics().AppendEmpty()
	gaugeMetric.SetName("test.gauge")
	gaugeMetric.SetDescription("test-gauge-description")
	gaugeMetric.SetUnit("By")
	gaugeMetric.SetEmptyGauge()

	gaugeDataPoint := gaugeMetric.Gauge().DataPoints().AppendEmpty()
	gaugeDataPoint.SetTimestamp(pcommon.NewTimestampFromTime(timestamp))
	gaugeDataPoint.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	gaugeDataPoint.SetDoubleValue(10.0)
	gaugeDataPoint.Attributes().PutStr("foo.bar", "baz")

	// Generate One Histogram
	histogramMetric := scopeMetric.Metrics().AppendEmpty()
	histogramMetric.SetName("test.histogram")
	histogramMetric.SetDescription("test-histogram-description")
	histogramMetric.SetUnit("By")
	histogramMetric.SetEmptyHistogram()
	histogramMetric.Histogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	histogramDataPoint := histogramMetric.Histogram().DataPoints().AppendEmpty()
	histogramDataPoint.SetTimestamp(pcommon.NewTimestampFromTime(timestamp))
	histogramDataPoint.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	histogramDataPoint.ExplicitBounds().FromRaw([]float64{0.0, 1.0, 2.0, 3.0, 4.0, 5.0})
	histogramDataPoint.BucketCounts().FromRaw([]uint64{2, 2, 2, 2, 2, 2})
	histogramDataPoint.SetCount(12)
	histogramDataPoint.SetSum(30.0)
	histogramDataPoint.Attributes().PutStr("foo.bar", "baz")

	// Generate One Exponential-Histogram
	exponentialHistogramMetric := scopeMetric.Metrics().AppendEmpty()
	exponentialHistogramMetric.SetName("test.exponential.histogram")
	exponentialHistogramMetric.SetDescription("test-exponential-histogram-description")
	exponentialHistogramMetric.SetUnit("By")
	exponentialHistogramMetric.SetEmptyExponentialHistogram()
	exponentialHistogramMetric.ExponentialHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	exponentialHistogramDataPoint := exponentialHistogramMetric.ExponentialHistogram().DataPoints().AppendEmpty()
	exponentialHistogramDataPoint.SetTimestamp(pcommon.NewTimestampFromTime(timestamp))
	exponentialHistogramDataPoint.SetStartTimestamp(pcommon.NewTimestampFromTime(startTime))
	exponentialHistogramDataPoint.SetScale(2.0)
	exponentialHistogramDataPoint.Positive().BucketCounts().FromRaw([]uint64{2, 2, 2, 2, 2})
	exponentialHistogramDataPoint.SetZeroCount(2)
	exponentialHistogramDataPoint.SetCount(10)
	exponentialHistogramDataPoint.SetSum(30.0)
	exponentialHistogramDataPoint.Attributes().PutStr("foo.bar", "baz")

	return pmetricotlp.NewExportRequestFromMetrics(d)
}

func TestOTLPDelta(t *testing.T) {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	appendable := teststorage.NewAppendable()
	cfg := func() config.Config {
		return config.Config{OTLPConfig: config.DefaultOTLPConfig}
	}
	handler := NewOTLPWriteHandler(log, nil, appendable, cfg, OTLPOptions{ConvertDelta: true})

	md := pmetric.NewMetrics()
	ms := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics()

	m := ms.AppendEmpty()
	m.SetName("some.delta.total")

	sum := m.SetEmptySum()
	sum.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)

	ts := time.Date(2000, 1, 2, 3, 4, 0, 0, time.UTC)
	for i := range 3 {
		dp := sum.DataPoints().AppendEmpty()
		dp.SetIntValue(int64(i))
		dp.SetTimestamp(pcommon.NewTimestampFromTime(ts.Add(time.Duration(i) * time.Second)))
	}

	proto, err := pmetricotlp.NewExportRequestFromMetrics(md).MarshalProto()
	require.NoError(t, err)

	req, err := http.NewRequest("", "", bytes.NewReader(proto))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Result().StatusCode)

	ls := labels.FromStrings("__name__", "some_delta_total")
	milli := func(sec int) int64 {
		return time.Date(2000, 1, 2, 3, 4, sec, 0, time.UTC).UnixMilli()
	}

	want := []sample{
		{MF: "some_delta_total", M: metadata.Metadata{Type: model.MetricTypeGauge}, T: milli(0), L: ls, V: 0}, // +0
		{MF: "some_delta_total", M: metadata.Metadata{Type: model.MetricTypeGauge}, T: milli(1), L: ls, V: 1}, // +1
		{MF: "some_delta_total", M: metadata.Metadata{Type: model.MetricTypeGauge}, T: milli(2), L: ls, V: 3}, // +2
	}
	if diff := cmp.Diff(want, appendable.ResultSamples(), cmp.Exporter(func(reflect.Type) bool { return true })); diff != "" {
		t.Fatal(diff)
	}
}

// BenchmarkOTLPWriteHandler measures a decoded OTLP request through the HTTP
// handler, translation, and appender commit paths. The appendable discards
// samples so that the benchmark does not retain prior requests.
func BenchmarkOTLPWriteHandler(b *testing.B) {
	handler, payload := newOTLPWriteHandlerFixture(b)

	b.Run("serial", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, newOTLPWriteHandlerRequest(payload))
			if recorder.Code != http.StatusOK {
				b.Fatalf("unexpected status code %d", recorder.Code)
			}
		}
	})

	b.Run("parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, newOTLPWriteHandlerRequest(payload))
				if recorder.Code != http.StatusOK {
					b.Errorf("unexpected status code %d", recorder.Code)
					return
				}
			}
		})
	})
}

func newOTLPWriteHandlerFixture(tb testing.TB) (http.Handler, []byte) {
	tb.Helper()

	request := generateOTLPWriteRequest(time.Unix(0, 0), time.Unix(0, 0))
	payload, err := request.MarshalProto()
	require.NoError(tb, err)

	handler := NewOTLPWriteHandler(
		slog.New(slog.DiscardHandler),
		nil,
		discardAppendable{},
		func() config.Config { return config.Config{OTLPConfig: config.DefaultOTLPConfig} },
		OTLPOptions{},
	)
	return handler, payload
}

func newOTLPWriteHandlerRequest(payload []byte) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))
	req.Header.Set("Content-Type", pbContentType)
	return req
}

type discardAppendable struct{}

var _ storage.AppendableV2 = discardAppendable{}

func (discardAppendable) AppenderV2(context.Context) storage.AppenderV2 {
	return discardAppender{}
}

type discardAppender struct{}

var _ storage.AppenderV2 = discardAppender{}

func (discardAppender) Append(storage.SeriesRef, labels.Labels, int64, int64, float64, *histogram.Histogram, *histogram.FloatHistogram, storage.AOptions) (storage.SeriesRef, error) {
	return 0, nil
}

func (discardAppender) Commit() error {
	return nil
}

func (discardAppender) Rollback() error {
	return nil
}

// commitErrorAppendable returns an appender whose Commit always fails.
type commitErrorAppendable struct {
	err error
}

func (a commitErrorAppendable) AppenderV2(context.Context) storage.AppenderV2 {
	return commitErrorAppender{err: a.err}
}

type commitErrorAppender struct {
	discardAppender
	err error
}

func (a commitErrorAppender) Commit() error { return a.err }

func TestConsumeMetricsPropagatesCommitError(t *testing.T) {
	t.Parallel()

	commitErr := errors.New("commit failed")
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	reg := prometheus.NewRegistry()
	handler := NewOTLPWriteHandler(log, reg, commitErrorAppendable{err: commitErr}, func() config.Config {
		return config.Config{OTLPConfig: config.DefaultOTLPConfig}
	}, OTLPOptions{})
	ex := handler.(*otlpWriteHandler).defaultConsumer.(*rwExporter)

	request := pmetricotlp.NewExportRequest()
	m := request.Metrics().ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty().Metrics().AppendEmpty()
	m.SetName("test_gauge")
	dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
	dp.SetTimestamp(pcommon.NewTimestampFromTime(time.Now()))
	dp.SetIntValue(1)

	require.ErrorIs(t, ex.ConsumeMetrics(t.Context(), request.Metrics()), commitErr)
}

func BenchmarkOTLP(b *testing.B) {
	b.Skip("Not supported by teststorage Appender")
	start := time.Date(2000, 1, 2, 3, 4, 5, 0, time.UTC)

	type Type struct {
		name string
		data func(mode pmetric.AggregationTemporality, dpc, epoch int) []pmetric.Metric
	}
	types := []Type{{
		name: "sum",
		data: func() func(mode pmetric.AggregationTemporality, dpc, epoch int) []pmetric.Metric {
			cumul := make(map[int]float64)
			return func(mode pmetric.AggregationTemporality, dpc, epoch int) []pmetric.Metric {
				m := pmetric.NewMetric()
				sum := m.SetEmptySum()
				sum.SetAggregationTemporality(mode)
				dps := sum.DataPoints()
				for id := range dpc {
					dp := dps.AppendEmpty()
					dp.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
					dp.SetTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Duration(epoch) * time.Minute)))
					dp.Attributes().PutStr("id", strconv.Itoa(id))
					v := float64(rand.IntN(100)) / 10
					switch mode {
					case pmetric.AggregationTemporalityDelta:
						dp.SetDoubleValue(v)
					case pmetric.AggregationTemporalityCumulative:
						cumul[id] += v
						dp.SetDoubleValue(cumul[id])
					}
				}
				return []pmetric.Metric{m}
			}
		}(),
	}, {
		name: "histogram",
		data: func() func(mode pmetric.AggregationTemporality, dpc, epoch int) []pmetric.Metric {
			bounds := [4]float64{1, 10, 100, 1000}
			type state struct {
				counts [4]uint64
				count  uint64
				sum    float64
			}
			var cumul []state
			return func(mode pmetric.AggregationTemporality, dpc, epoch int) []pmetric.Metric {
				if cumul == nil {
					cumul = make([]state, dpc)
				}
				m := pmetric.NewMetric()
				hist := m.SetEmptyHistogram()
				hist.SetAggregationTemporality(mode)
				dps := hist.DataPoints()
				for id := range dpc {
					dp := dps.AppendEmpty()
					dp.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
					dp.SetTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Duration(epoch) * time.Minute)))
					dp.Attributes().PutStr("id", strconv.Itoa(id))
					dp.ExplicitBounds().FromRaw(bounds[:])

					var obs *state
					switch mode {
					case pmetric.AggregationTemporalityDelta:
						obs = new(state)
					case pmetric.AggregationTemporalityCumulative:
						obs = &cumul[id]
					}

					for i := range obs.counts {
						v := uint64(rand.IntN(10))
						obs.counts[i] += v
						obs.count++
						obs.sum += float64(v)
					}

					dp.SetCount(obs.count)
					dp.SetSum(obs.sum)
					dp.BucketCounts().FromRaw(obs.counts[:])
				}
				return []pmetric.Metric{m}
			}
		}(),
	}, {
		name: "exponential",
		data: func() func(mode pmetric.AggregationTemporality, dpc, epoch int) []pmetric.Metric {
			type state struct {
				counts [4]uint64
				count  uint64
				sum    float64
			}
			var cumul []state
			return func(mode pmetric.AggregationTemporality, dpc, epoch int) []pmetric.Metric {
				if cumul == nil {
					cumul = make([]state, dpc)
				}
				m := pmetric.NewMetric()
				ex := m.SetEmptyExponentialHistogram()
				ex.SetAggregationTemporality(mode)
				dps := ex.DataPoints()
				for id := range dpc {
					dp := dps.AppendEmpty()
					dp.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
					dp.SetTimestamp(pcommon.NewTimestampFromTime(start.Add(time.Duration(epoch) * time.Minute)))
					dp.Attributes().PutStr("id", strconv.Itoa(id))
					dp.SetScale(2)

					var obs *state
					switch mode {
					case pmetric.AggregationTemporalityDelta:
						obs = new(state)
					case pmetric.AggregationTemporalityCumulative:
						obs = &cumul[id]
					}

					for i := range obs.counts {
						v := uint64(rand.IntN(10))
						obs.counts[i] += v
						obs.count++
						obs.sum += float64(v)
					}

					dp.Positive().BucketCounts().FromRaw(obs.counts[:])
					dp.SetCount(obs.count)
					dp.SetSum(obs.sum)
				}

				return []pmetric.Metric{m}
			}
		}(),
	}}

	modes := []struct {
		name string
		data func(func(pmetric.AggregationTemporality, int, int) []pmetric.Metric, int) []pmetric.Metric
	}{{
		name: "cumulative",
		data: func(data func(pmetric.AggregationTemporality, int, int) []pmetric.Metric, epoch int) []pmetric.Metric {
			return data(pmetric.AggregationTemporalityCumulative, 10, epoch)
		},
	}, {
		name: "delta",
		data: func(data func(pmetric.AggregationTemporality, int, int) []pmetric.Metric, epoch int) []pmetric.Metric {
			return data(pmetric.AggregationTemporalityDelta, 10, epoch)
		},
	}, {
		name: "mixed",
		data: func(data func(pmetric.AggregationTemporality, int, int) []pmetric.Metric, epoch int) []pmetric.Metric {
			cumul := data(pmetric.AggregationTemporalityCumulative, 5, epoch)
			delta := data(pmetric.AggregationTemporalityDelta, 5, epoch)
			out := append(cumul, delta...)
			rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
			return out
		},
	}}

	configs := []struct {
		name string
		opts OTLPOptions
	}{
		{name: "default"},
		{name: "convert", opts: OTLPOptions{ConvertDelta: true}},
	}

	Workers := runtime.GOMAXPROCS(0)
	for _, cs := range types {
		for _, mode := range modes {
			for _, cfg := range configs {
				b.Run(fmt.Sprintf("type=%s/temporality=%s/cfg=%s", cs.name, mode.name, cfg.name), func(b *testing.B) {
					if !cfg.opts.ConvertDelta && (mode.name == "delta" || mode.name == "mixed") {
						b.Skip("not possible")
					}

					var total int

					// reqs is a [b.N]*http.Request, divided across the workers.
					// deltatocumulative requires timestamps to be strictly in
					// order on a per-series basis. to ensure this, each reqs[k]
					// contains samples of differently named series, sorted
					// strictly in time order
					reqs := make([][]*http.Request, Workers)
					for n := range b.N {
						k := n % Workers

						md := pmetric.NewMetrics()
						ms := md.ResourceMetrics().AppendEmpty().
							ScopeMetrics().AppendEmpty().
							Metrics()

						for i, m := range mode.data(cs.data, n) {
							m.SetName(fmt.Sprintf("benchmark_%d_%d", k, i))
							m.MoveTo(ms.AppendEmpty())
						}

						total += sampleCount(md)

						ex := pmetricotlp.NewExportRequestFromMetrics(md)
						data, err := ex.MarshalProto()
						require.NoError(b, err)

						req, err := http.NewRequest("", "", bytes.NewReader(data))
						require.NoError(b, err)
						req.Header.Set("Content-Type", "application/x-protobuf")

						reqs[k] = append(reqs[k], req)
					}

					log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

					appendable := teststorage.NewAppendable()
					cfgfn := func() config.Config {
						return config.Config{OTLPConfig: config.DefaultOTLPConfig}
					}
					handler := NewOTLPWriteHandler(log, nil, appendable, cfgfn, cfg.opts)

					fail := make(chan struct{})
					done := make(chan struct{})

					b.ResetTimer()
					b.ReportAllocs()

					// we use multiple workers to mimic a real-world scenario
					// where multiple OTel collectors are sending their
					// time-series in parallel.
					// this is necessary to exercise potential lock-contention
					// in this benchmark
					for k := range Workers {
						go func() {
							rec := httptest.NewRecorder()
							for _, req := range reqs[k] {
								handler.ServeHTTP(rec, req)
								if rec.Result().StatusCode != http.StatusOK {
									fail <- struct{}{}
									return
								}
							}
							done <- struct{}{}
						}()
					}

					for range Workers {
						select {
						case <-fail:
							b.FailNow()
						case <-done:
						}
					}

					require.Len(b, appendable.ResultSamples(), total)
				})
			}
		}
	}
}

func sampleCount(md pmetric.Metrics) int {
	var total int
	rms := md.ResourceMetrics()
	for i := range rms.Len() {
		sms := rms.At(i).ScopeMetrics()
		for i := range sms.Len() {
			ms := sms.At(i).Metrics()
			for i := range ms.Len() {
				m := ms.At(i)
				switch m.Type() {
				case pmetric.MetricTypeSum:
					total += m.Sum().DataPoints().Len()
				case pmetric.MetricTypeGauge:
					total += m.Gauge().DataPoints().Len()
				case pmetric.MetricTypeHistogram:
					dps := m.Histogram().DataPoints()
					for i := range dps.Len() {
						total += dps.At(i).BucketCounts().Len()
						total++ // le=+Inf series
						total++ // _sum series
						total++ // _count series
					}
				case pmetric.MetricTypeExponentialHistogram:
					total += m.ExponentialHistogram().DataPoints().Len()
				case pmetric.MetricTypeSummary:
					total += m.Summary().DataPoints().Len()
				}
			}
		}
	}
	return total
}

func TestOTLPInstrumentedAppendable(t *testing.T) {
	t.Run("no problems", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		oa := newOTLPInstrumentedAppendable(prometheus.NewRegistry(), appTest)

		require.Equal(t, 0.0, testutil.ToFloat64(oa.outOfOrderExemplars))
		require.Equal(t, 0.0, testutil.ToFloat64(oa.samplesAppendedWithoutMetadata))

		app := oa.AppenderV2(t.Context())
		_, err := app.Append(0, labels.EmptyLabels(), -1, 1, 2, nil, nil, storage.AOptions{Metadata: metadata.Metadata{Help: "yo"}})
		require.NoError(t, err)
		require.NoError(t, app.Commit())
		require.Len(t, appTest.ResultSamples(), 1)

		require.Equal(t, 0.0, testutil.ToFloat64(oa.outOfOrderExemplars))
		require.Equal(t, 0.0, testutil.ToFloat64(oa.samplesAppendedWithoutMetadata))
	})
	t.Run("without metadata", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		oa := newOTLPInstrumentedAppendable(prometheus.NewRegistry(), appTest)

		require.Equal(t, 0.0, testutil.ToFloat64(oa.outOfOrderExemplars))
		require.Equal(t, 0.0, testutil.ToFloat64(oa.samplesAppendedWithoutMetadata))

		app := oa.AppenderV2(t.Context())
		_, err := app.Append(0, labels.EmptyLabels(), -1, 1, 2, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		require.NoError(t, app.Commit())
		require.Len(t, appTest.ResultSamples(), 1)

		require.Equal(t, 0.0, testutil.ToFloat64(oa.outOfOrderExemplars))
		require.Equal(t, 1.0, testutil.ToFloat64(oa.samplesAppendedWithoutMetadata))
	})
	t.Run("without metadata; 2 exemplar OOO errors", func(t *testing.T) {
		appTest := teststorage.NewAppendable().WithErrs(nil, storage.ErrOutOfOrderExemplar, nil)
		oa := newOTLPInstrumentedAppendable(prometheus.NewRegistry(), appTest)

		require.Equal(t, 0.0, testutil.ToFloat64(oa.outOfOrderExemplars))
		require.Equal(t, 0.0, testutil.ToFloat64(oa.samplesAppendedWithoutMetadata))

		app := oa.AppenderV2(t.Context())
		_, err := app.Append(0, labels.EmptyLabels(), -1, 1, 2, nil, nil, storage.AOptions{Exemplars: []exemplar.Exemplar{{}, {}}})
		// Partial errors should be handled in the middleware, OTLP converter does not handle it.
		require.NoError(t, err)
		require.NoError(t, app.Commit())
		require.Len(t, appTest.ResultSamples(), 1)

		require.Equal(t, 2.0, testutil.ToFloat64(oa.outOfOrderExemplars))
		require.Equal(t, 1.0, testutil.ToFloat64(oa.samplesAppendedWithoutMetadata))
	})
	t.Run("exemplar errors other than out of order are not counted", func(t *testing.T) {
		appTest := teststorage.NewAppendable().WithErrs(nil, storage.ErrExemplarLabelLength, nil)
		oa := newOTLPInstrumentedAppendable(prometheus.NewRegistry(), appTest)

		app := oa.AppenderV2(t.Context())
		_, err := app.Append(0, labels.EmptyLabels(), -1, 1, 2, nil, nil, storage.AOptions{Exemplars: []exemplar.Exemplar{{}, {}}})
		require.NoError(t, err)
		require.NoError(t, app.Commit())
		require.Len(t, appTest.ResultSamples(), 1)

		require.Equal(t, 0.0, testutil.ToFloat64(oa.outOfOrderExemplars))
	})
	t.Run("exemplars too far in the future are not counted", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		oa := newOTLPInstrumentedAppendable(prometheus.NewRegistry(), appTest)

		future := timestamp.FromTime(time.Now().Add(time.Hour))
		app := oa.AppenderV2(t.Context())
		_, err := app.Append(0, labels.EmptyLabels(), -1, 1, 2, nil, nil, storage.AOptions{Exemplars: []exemplar.Exemplar{{Ts: future, HasTs: true}}})
		require.NoError(t, err)
		require.NoError(t, app.Commit())
		require.Len(t, appTest.ResultSamples(), 1)

		require.Equal(t, 0.0, testutil.ToFloat64(oa.outOfOrderExemplars))
	})
}
