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

package textparse

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestIsSeriesPartOfFamily(t *testing.T) {
	t.Run("empty metric family", func(t *testing.T) {
		require.False(t, IsSeriesPartOfFamily("http_requests_total", nil, model.MetricTypeCounter))
		require.False(t, IsSeriesPartOfFamily("http_requests_total", []byte(""), model.MetricTypeGauge))
	})

	t.Run("prefix collision", func(t *testing.T) {
		require.False(t, IsSeriesPartOfFamily("test_metric3_metric4", []byte("test_metric3"), model.MetricTypeGauge))
		require.False(t, IsSeriesPartOfFamily("test_metric3_metric4", []byte("test_metric3"), model.MetricTypeCounter))
		require.False(t, IsSeriesPartOfFamily("test_metric3_metric4", []byte("test_metric3"), model.MetricTypeHistogram))
		require.False(t, IsSeriesPartOfFamily("test_metric3_metric4", []byte("test_metric3"), model.MetricTypeSummary))
	})

	t.Run("counter", func(t *testing.T) {
		require.True(t, IsSeriesPartOfFamily("http_requests_total", []byte("http_requests_total"), model.MetricTypeCounter))
		require.True(t, IsSeriesPartOfFamily("http_requests_total", []byte("http_requests"), model.MetricTypeCounter))
		require.True(t, IsSeriesPartOfFamily("http_requests", []byte("http_requests_total"), model.MetricTypeCounter))
		require.False(t, IsSeriesPartOfFamily("http_requests_total", []byte("http_requests"), model.MetricTypeUnknown))
		require.False(t, IsSeriesPartOfFamily("http_requests2_total", []byte("http_requests_total"), model.MetricTypeCounter))
		require.False(t, IsSeriesPartOfFamily("http_requests_total_total", []byte("http_requests_total"), model.MetricTypeCounter))
	})

	t.Run("histogram", func(t *testing.T) {
		require.True(t, IsSeriesPartOfFamily("http_requests_seconds_bucket", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.True(t, IsSeriesPartOfFamily("http_requests_seconds_sum", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.True(t, IsSeriesPartOfFamily("http_requests_seconds_count", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.True(t, IsSeriesPartOfFamily("http_requests_seconds", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.False(t, IsSeriesPartOfFamily("http_requests_seconds_gsum", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.False(t, IsSeriesPartOfFamily("http_requests_seconds2_sum", []byte("http_requests_seconds"), model.MetricTypeHistogram))
	})

	t.Run("gaugehistogram", func(t *testing.T) {
		require.True(t, IsSeriesPartOfFamily("req_bucket", []byte("req"), model.MetricTypeGaugeHistogram))
		require.True(t, IsSeriesPartOfFamily("req_gsum", []byte("req"), model.MetricTypeGaugeHistogram))
		require.True(t, IsSeriesPartOfFamily("req_gcount", []byte("req"), model.MetricTypeGaugeHistogram))
		require.False(t, IsSeriesPartOfFamily("req_sum", []byte("req"), model.MetricTypeGaugeHistogram))
		require.False(t, IsSeriesPartOfFamily("req_count", []byte("req"), model.MetricTypeGaugeHistogram))
	})

	t.Run("summary", func(t *testing.T) {
		require.True(t, IsSeriesPartOfFamily("lat_sum", []byte("lat"), model.MetricTypeSummary))
		require.True(t, IsSeriesPartOfFamily("lat_count", []byte("lat"), model.MetricTypeSummary))
		require.True(t, IsSeriesPartOfFamily("lat", []byte("lat"), model.MetricTypeSummary))
		require.False(t, IsSeriesPartOfFamily("lat_bucket", []byte("lat"), model.MetricTypeSummary))
	})

	t.Run("info", func(t *testing.T) {
		require.True(t, IsSeriesPartOfFamily("go_build_info", []byte("go_build_info"), model.MetricTypeInfo))
		require.True(t, IsSeriesPartOfFamily("go_build_info", []byte("go_build"), model.MetricTypeInfo))
		require.False(t, IsSeriesPartOfFamily("go_build_info_info", []byte("go_build_info"), model.MetricTypeInfo))
	})
}

func TestParsersDoNotLeakMetadataAcrossFamilies(t *testing.T) {
	t.Run("prom text prefix collision", func(t *testing.T) {
		input := `# TYPE test_metric3 gauge
# HELP test_metric3 help text
test_metric3{foo="bar"} 1
test_metric3_metric4{foo="bar"} 2
`
		p := NewPromParser([]byte(input), labels.NewSymbolTable(), true)
		entries := testParse(t, p)
		require.Len(t, entries, 4)
		testutil.RequireEqual(t, labels.FromStrings("__name__", "test_metric3", "__type__", "gauge", "foo", "bar"), entries[2].lset)
		testutil.RequireEqual(t, labels.FromStrings("__name__", "test_metric3_metric4", "foo", "bar"), entries[3].lset)
	})

	t.Run("openmetrics prefix collision and unit", func(t *testing.T) {
		input := `# TYPE test_metric3_seconds gauge
# UNIT test_metric3_seconds seconds
test_metric3_seconds{foo="bar"} 1
test_metric3_seconds_other{foo="bar"} 2
# EOF
`
		p := NewOpenMetricsParser([]byte(input), labels.NewSymbolTable(), WithOMParserTypeAndUnitLabels())
		entries := testParse(t, p)
		require.Len(t, entries, 4)
		testutil.RequireEqual(t, labels.FromStrings("__name__", "test_metric3_seconds", "__type__", "gauge", "__unit__", "seconds", "foo", "bar"), entries[2].lset)
		testutil.RequireEqual(t, labels.FromStrings("__name__", "test_metric3_seconds_other", "foo", "bar"), entries[3].lset)
	})
}
