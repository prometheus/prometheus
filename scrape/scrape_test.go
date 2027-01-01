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

package scrape

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	runtimemetrics "runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"text/template"
	"time"
	"unique"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/gogo/protobuf/proto"
	"github.com/grafana/regexp"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	config_util "github.com/prometheus/common/config"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/version"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/atomic"
	"go.uber.org/goleak"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/model/textparse"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/pool"
	"github.com/prometheus/prometheus/util/teststorage"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestMain(m *testing.M) {
	testutil.TolerantVerifyLeak(m)
}

func newTestRegistryAndScrapeMetrics(t testing.TB) (*prometheus.Registry, *scrapeMetrics) {
	reg := prometheus.NewRegistry()
	metrics, err := newScrapeMetrics(reg)
	require.NoError(t, err)
	return reg, metrics
}

func newTestScrapeMetrics(t testing.TB) *scrapeMetrics {
	_, metrics := newTestRegistryAndScrapeMetrics(t)
	return metrics
}

func TestNewScrapePool(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testNewScrapePool(t, appV2)
	})
}

func testNewScrapePool(t *testing.T, appV2 bool) {
	var (
		app = teststorage.NewAppendable()
		sa  = selectAppendable(app, appV2)
		cfg = &config.ScrapeConfig{
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
		}
		sp, err = newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	)
	require.NoError(t, err)

	if appV2 {
		a, ok := sp.appendableV2.(*teststorage.Appendable)
		require.True(t, ok, "Failure to append.")
		require.Equal(t, app, a, "Wrong sample AppenderV2.")
		require.Equal(t, cfg, sp.config, "Wrong scrape config.")

		require.Nil(t, sp.appendable)
		return
	}
	a, ok := sp.appendable.(*teststorage.Appendable)
	require.True(t, ok, "Failure to append.")
	require.Equal(t, app, a, "Wrong sample appender.")
	require.Equal(t, cfg, sp.config, "Wrong scrape config.")

	require.Nil(t, sp.appendableV2)
}

func TestStorageHandlesOutOfOrderTimestamps(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testStorageHandlesOutOfOrderTimestamps(t, appV2)
	})
}

func testStorageHandlesOutOfOrderTimestamps(t *testing.T, appV2 bool) {
	// Test with default OutOfOrderTimeWindow (0)
	t.Run("Out-Of-Order Sample Disabled", func(t *testing.T) {
		s := teststorage.New(t)
		runScrapeLoopTest(t, appV2, s, false)
	})

	// Test with specific OutOfOrderTimeWindow (600000)
	t.Run("Out-Of-Order Sample Enabled", func(t *testing.T) {
		s := teststorage.New(t, func(opt *tsdb.Options) {
			opt.OutOfOrderTimeWindow = 600000
		})

		runScrapeLoopTest(t, appV2, s, true)
	})
}

func runScrapeLoopTest(t *testing.T, appV2 bool, s *teststorage.TestStorage, expectOutOfOrder bool) {
	sl, _ := newTestScrapeLoop(t, withAppendable(s, appV2))

	// Current time for generating timestamps.
	now := time.Now()

	// Calculate timestamps for the samples based on the current time.
	now = now.Truncate(time.Minute) // round down the now timestamp to the nearest minute
	timestampInorder1 := now
	timestampOutOfOrder := now.Add(-5 * time.Minute)
	timestampInorder2 := now.Add(5 * time.Minute)

	app := sl.appender()
	_, _, _, err := app.append([]byte(`metric_total{a="1",b="1"} 1`), "text/plain", timestampInorder1)
	require.NoError(t, err)

	_, _, _, err = app.append([]byte(`metric_total{a="1",b="1"} 2`), "text/plain", timestampOutOfOrder)
	require.NoError(t, err)

	_, _, _, err = app.append([]byte(`metric_total{a="1",b="1"} 3`), "text/plain", timestampInorder2)
	require.NoError(t, err)

	require.NoError(t, app.Commit())

	// Query the samples back from the storage.
	q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })

	// Use a matcher to filter the metric name.
	series := q.Select(t.Context(), false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "metric_total"))

	var results []sample
	for series.Next() {
		it := series.At().Iterator(nil)
		for it.Next() == chunkenc.ValFloat {
			t, v := it.At()
			results = append(results, sample{
				L: series.At().Labels(),
				T: t,
				V: v,
			})
		}
		require.NoError(t, it.Err())
	}
	require.NoError(t, series.Err())

	// Define the expected results
	want := []sample{
		{
			L: labels.FromStrings("__name__", "metric_total", "a", "1", "b", "1"),
			T: timestamp.FromTime(timestampInorder1),
			V: 1,
		},
		{
			L: labels.FromStrings("__name__", "metric_total", "a", "1", "b", "1"),
			T: timestamp.FromTime(timestampInorder2),
			V: 3,
		},
	}

	if expectOutOfOrder {
		teststorage.RequireNotEqual(t, want, results, "Expected results to include out-of-order sample:\n%s", results)
	} else {
		teststorage.RequireEqual(t, want, results, "Appended samples not as expected:\n%s", results)
	}
}

// Regression test against https://github.com/prometheus/prometheus/issues/15831.
func TestScrapeAppend_MetadataUpdate(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeAppendMetadataUpdate(t, appV2)
	})
}

func testScrapeAppendMetadataUpdate(t *testing.T, appV2 bool) {
	const (
		scrape1 = `# TYPE test_metric counter
# HELP test_metric some help text
# UNIT test_metric metric
test_metric_total 1
# TYPE test_metric2 gauge
# HELP test_metric2 other help text
test_metric2{foo="bar"} 2
# TYPE test_metric3 gauge
# HELP test_metric3 this represents tricky case of "broken" text that is not trivial to detect
test_metric3_metric4{foo="bar"} 2
# EOF`
		scrape2 = `# TYPE test_metric counter
# HELP test_metric different help text
test_metric_total 11
# TYPE test_metric2 gauge
# HELP test_metric2 other help text
# UNIT test_metric2 metric2
test_metric2{foo="bar"} 22
# EOF`
	)

	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte(scrape1), "application/openmetrics-text", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	teststorage.RequireEqual(t, []sample{
		{L: labels.FromStrings("__name__", "test_metric_total"), M: metadata.Metadata{Type: "counter", Unit: "metric", Help: "some help text"}},
		{L: labels.FromStrings("__name__", "test_metric2", "foo", "bar"), M: metadata.Metadata{Type: "gauge", Unit: "", Help: "other help text"}},
	}, appTest.ResultMetadata())
	appTest.ResultReset()

	app = sl.appender()
	_, _, _, err = app.append([]byte(scrape1), "application/openmetrics-text", now.Add(15*time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	if appV2 {
		// Next (the same) scrape should pass new metadata entries as per always-on metadata Appendable V2 contract.
		teststorage.RequireEqual(t, []sample{
			{L: labels.FromStrings("__name__", "test_metric_total"), M: metadata.Metadata{Type: "counter", Unit: "metric", Help: "some help text"}},
			{L: labels.FromStrings("__name__", "test_metric2", "foo", "bar"), M: metadata.Metadata{Type: "gauge", Unit: "", Help: "other help text"}},
		}, appTest.ResultMetadata())
	} else {
		// Next (the same) scrape should not add new metadata entries.
		require.Empty(t, appTest.ResultMetadata())
	}
	appTest.ResultReset()

	app = sl.appender()
	_, _, _, err = app.append([]byte(scrape2), "application/openmetrics-text", now.Add(15*time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	teststorage.RequireEqual(t, []sample{
		{L: labels.FromStrings("__name__", "test_metric_total"), M: metadata.Metadata{Type: "counter", Unit: "metric", Help: "different help text"}}, // Here, technically we should have no unit, but it's a known limitation of the current implementation.
		{L: labels.FromStrings("__name__", "test_metric2", "foo", "bar"), M: metadata.Metadata{Type: "gauge", Unit: "metric2", Help: "other help text"}},
	}, appTest.ResultMetadata())
	appTest.ResultReset()
}

func TestScrapeReportMetadata(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeReportMetadata(t, appV2)
	})
}

func testScrapeReportMetadata(t *testing.T, appV2 bool) {
	t.Run("default", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))
		app := sl.appender()

		now := time.Now()
		require.NoError(t, sl.report(app, now, 2*time.Second, 1, 1, 1, 512, nil))
		require.NoError(t, app.Commit())
		teststorage.RequireEqual(t, []sample{
			{L: labels.FromStrings("__name__", "up"), M: scrapeHealthMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_duration_seconds"), M: scrapeDurationMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_samples_scraped"), M: scrapeSamplesMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_samples_post_metric_relabeling"), M: samplesPostRelabelMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_series_added"), M: scrapeSeriesAddedMetric.Metadata},
		}, appTest.ResultMetadata())
	})

	t.Run("extra_scrape_metrics_failed", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
			sl.reportExtraMetrics = true
		})
		app := sl.appender()

		now := time.Now()
		require.NoError(t, sl.report(app, now, 2*time.Second, 0, 0, 0, 0, context.DeadlineExceeded))
		require.NoError(t, app.Commit())
		teststorage.RequireEqual(t, []sample{
			{L: labels.FromStrings("__name__", "up"), M: scrapeHealthMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_duration_seconds"), M: scrapeDurationMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_samples_scraped"), M: scrapeSamplesMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_samples_post_metric_relabeling"), M: samplesPostRelabelMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_series_added"), M: scrapeSeriesAddedMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_timeout_seconds"), M: scrapeTimeoutMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_sample_limit"), M: scrapeSampleLimitMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrape_body_size_bytes"), M: scrapeBodySizeBytesMetric.Metadata},
			{L: labels.FromStrings("__name__", "scrapes_failed", "area", "timeout"), M: scrapeFailedMetadata},
		}, appTest.ResultMetadata())
	})
}

func TestScrapeCacheSizeMetadata(t *testing.T) {
	cases := []struct {
		name  string
		steps func(t *testing.T, c *scrapeCache)
	}{
		{
			name: "insert type on new family",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				require.Equal(t, 7, c.SizeMetadata())
			},
		},
		{
			name: "insert help on new family",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setHelp([]byte("metric_b"), []byte("help text"))
				require.Equal(t, 16, c.SizeMetadata())
			},
		},
		{
			name: "insert unit on new family",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setUnit([]byte("metric_c"), []byte("bytes"))
				require.Equal(t, 12, c.SizeMetadata())
			},
		},
		{
			name: "update type on existing family",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.setType([]byte("metric_a"), model.MetricTypeGauge)
				require.Equal(t, 5, c.SizeMetadata())
			},
		},
		{
			name: "update help on existing family",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.setHelp([]byte("metric_a"), []byte("new help"))
				require.Equal(t, 15, c.SizeMetadata())
			},
		},
		{
			name: "repeated set with same value does not grow size",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				require.Equal(t, 7, c.SizeMetadata())
			},
		},
		{
			name: "multiple families accumulate",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.setType([]byte("metric_b"), model.MetricTypeGauge)
				c.setHelp([]byte("metric_b"), []byte("help"))
				require.Equal(t, 16, c.SizeMetadata())
			},
		},
		{
			name: "stale entry removed on flush",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.setHelp([]byte("metric_a"), []byte("help"))
				c.iter = 20
				c.iterDone(true)
				require.Equal(t, 0, c.SizeMetadata())
			},
		},
		{
			name: "non-stale entry survives flush",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.iter = 5
				c.iterDone(true)
				require.Equal(t, 7, c.SizeMetadata())
			},
		},
		{
			name: "partial stale removal on flush",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.iter = 2
				c.setType([]byte("metric_b"), model.MetricTypeGauge)
				c.iter = 12
				c.iterDone(true)
				require.Equal(t, 5, c.SizeMetadata())
			},
		},
		{
			name: "full flush clears all stale entries",
			steps: func(t *testing.T, c *scrapeCache) {
				c.iter = 1
				c.setType([]byte("metric_a"), model.MetricTypeCounter)
				c.setHelp([]byte("metric_a"), []byte("help"))
				c.setType([]byte("metric_b"), model.MetricTypeGauge)
				c.setUnit([]byte("metric_b"), []byte("bytes"))
				c.iter = 100
				c.iterDone(true)
				require.Equal(t, 0, c.SizeMetadata())
			},
		},
		{
			name: "setMetadata empty type normalization, unchanged fast path, and updates",
			steps: func(t *testing.T, c *scrapeCache) {
				mf := unique.Make("metric_relabeled")
				c.iter = 1
				c.setMetadata(mf, unique.Make(metadata.Metadata{Help: "help"}))
				// Empty Type is normalized to MetricTypeUnknown ("unknown", len 7) + "help" (len 4) = 11.
				require.Equal(t, 11, c.SizeMetadata())
				md, ok := c.GetMetadata("metric_relabeled")
				require.True(t, ok)
				require.Equal(t, model.MetricTypeUnknown, md.Type)

				// Update with explicit type and unit: "counter" (7) + "help" (4) + "seconds" (7) = 18.
				metaHandle := unique.Make(metadata.Metadata{Type: model.MetricTypeCounter, Help: "help", Unit: "seconds"})
				c.setMetadata(mf, metaHandle)
				require.Equal(t, 18, c.SizeMetadata())

				// Unchanged handle fast path at iter=15 must refresh lastIter so iterDone(true) does not evict it.
				c.iter = 15
				c.setMetadata(mf, metaHandle)
				c.iterDone(true)
				require.Equal(t, 18, c.SizeMetadata())
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newScrapeCache(newTestScrapeMetrics(t))
			tc.steps(t, c)
		})
	}
}

func TestScrapeCacheMetadataInterning(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		require.Equal(t, uintptr(32), unsafe.Sizeof(metaEntry{}))
		require.Equal(t, uintptr(32), unsafe.Sizeof(seriesMetaEntry{}))
	}

	t.Run("zero values do not panic", func(t *testing.T) {
		var zeroMeta metaEntry
		require.Equal(t, metadata.Metadata{}, zeroMeta.metadata())
		require.Equal(t, 0, zeroMeta.size())

		var zeroSeriesMeta seriesMetaEntry
		require.Equal(t, metadata.Metadata{}, metadataValue(zeroSeriesMeta.origMeta))
		require.Equal(t, metadata.Metadata{}, metadataValue(zeroSeriesMeta.meta))
		require.Empty(t, stringValue(zeroSeriesMeta.origMFName))
		require.Empty(t, stringValue(zeroSeriesMeta.mfName))
	})

	t.Run("cross-target scrapeCache interning and buffer mutation safety", func(t *testing.T) {
		const (
			wantMF   = "intern_test_http_request_duration_seconds"
			wantHelp = "A histogram of the HTTP request durations in seconds."
			wantUnit = "seconds"
		)

		c1 := newScrapeCache(newTestScrapeMetrics(t))
		c2 := newScrapeCache(newTestScrapeMetrics(t))

		populate := func(c *scrapeCache) {
			mfBuf := []byte(wantMF)
			helpBuf := []byte(wantHelp)
			unitBuf := []byte(wantUnit)
			c.setType(mfBuf, model.MetricTypeHistogram)
			c.setHelp(mfBuf, helpBuf)
			c.setUnit(mfBuf, unitBuf)
			// Overwrite caller buffers before flushing pending metadata to verify staging does not alias them.
			for _, b := range [][]byte{mfBuf, helpBuf, unitBuf} {
				for i := range b {
					b[i] = 'x'
				}
			}
			c.iterDone(true)
		}

		populate(c1)
		// Run GC cycles between populating c1 and c2 to verify c1's handles keep canonical entries alive in unique.
		runtime.GC()
		runtime.GC()

		// Verify a cold target starting after GC does not allocate intermediate unique.Make handles
		// across sequential setHelp/setType/setUnit calls.
		coldMF := []byte(wantMF)
		coldHelp := []byte(wantHelp)
		coldUnit := []byte(wantUnit)
		metrics := newTestScrapeMetrics(t)
		var cCold *scrapeCache
		coldAllocs := testing.AllocsPerRun(1, func() {
			cCold = newScrapeCache(metrics)
			cCold.setHelp(coldMF, coldHelp)
			cCold.setType(coldMF, model.MetricTypeHistogram)
			cCold.setUnit(coldMF, coldUnit)
			cCold.iterDone(true)
		})
		// Expect only newScrapeCache + metadata map bucket + metaEntry + pendingHelp/pendingUnit scratch buffers (<= 10 allocs),
		// with zero unique.Make allocations or string clones.
		require.LessOrEqual(t, coldAllocs, float64(10))
		mdCold, ok := cCold.GetMetadata(wantMF)
		require.True(t, ok)

		populate(c2)
		runtime.GC()
		runtime.GC()

		list1 := c1.ListMetadata()
		list2 := c2.ListMetadata()
		require.Len(t, list1, 1)
		require.Equal(t, list1, list2)
		require.Equal(t, MetricMetadata{
			MetricFamily: wantMF,
			Type:         model.MetricTypeHistogram,
			Help:         wantHelp,
			Unit:         wantUnit,
		}, list1[0])

		// Both caches must share identical backing string pointers for MetricFamily, Type, Help, and Unit.
		require.Same(t, unsafe.StringData(list1[0].MetricFamily), unsafe.StringData(list2[0].MetricFamily))
		require.Same(t, unsafe.StringData(string(list1[0].Type)), unsafe.StringData(string(list2[0].Type)))
		require.Same(t, unsafe.StringData(list1[0].Help), unsafe.StringData(list2[0].Help))
		require.Same(t, unsafe.StringData(list1[0].Unit), unsafe.StringData(list2[0].Unit))
		require.Same(t, unsafe.StringData(list1[0].MetricFamily), unsafe.StringData(mdCold.MetricFamily))
		require.Same(t, unsafe.StringData(list1[0].Help), unsafe.StringData(mdCold.Help))
		require.Same(t, unsafe.StringData(list1[0].Unit), unsafe.StringData(mdCold.Unit))

		// GetMetadata with freshly cloned lookup keys must also return the canonical interned strings.
		md1, ok := c1.GetMetadata(strings.Clone(wantMF))
		require.True(t, ok)
		md2, ok := c2.GetMetadata(strings.Clone(wantMF))
		require.True(t, ok)
		require.Same(t, unsafe.StringData(list1[0].MetricFamily), unsafe.StringData(md1.MetricFamily))
		require.Same(t, unsafe.StringData(md1.MetricFamily), unsafe.StringData(md2.MetricFamily))
		require.Same(t, unsafe.StringData(md1.Help), unsafe.StringData(md2.Help))
		require.Same(t, unsafe.StringData(md1.Unit), unsafe.StringData(md2.Unit))

		// TSDB Head and Agent DB intern metadata.Metadata via unique.Make; verify identical string pointers.
		tsdbHandle := unique.Make(metadata.Metadata{
			Type: model.MetricTypeHistogram,
			Unit: strings.Clone(wantUnit),
			Help: strings.Clone(wantHelp),
		})
		tsdbMeta := tsdbHandle.Value()
		require.Same(t, unsafe.StringData(tsdbMeta.Help), unsafe.StringData(md1.Help))
		require.Same(t, unsafe.StringData(tsdbMeta.Unit), unsafe.StringData(md1.Unit))

		// Warm-scrape updates with unchanged values must not allocate.
		mfWarm := []byte(wantMF)
		helpWarm := []byte(wantHelp)
		unitWarm := []byte(wantUnit)
		var (
			parsedMFName []byte
			parsedHelp   []byte
			parsedUnit   []byte
			parsedMeta   metadata.Metadata
			hasParsed    bool
		)
		setParsedType(mfWarm, model.MetricTypeHistogram, &parsedMFName, &parsedMeta, &hasParsed)
		setParsedHelp(mfWarm, helpWarm, &parsedMFName, &parsedHelp, &parsedMeta, &hasParsed)
		setParsedUnit(mfWarm, unitWarm, &parsedMFName, &parsedUnit, &parsedMeta, &hasParsed)
		runtime.GC()
		runtime.GC()

		allocs := testing.AllocsPerRun(100, func() {
			c1.iter++
			c1.setType(mfWarm, model.MetricTypeHistogram)
			c1.setHelp(mfWarm, helpWarm)
			c1.setUnit(mfWarm, unitWarm)

			hasParsed = false
			setParsedType(mfWarm, model.MetricTypeHistogram, &parsedMFName, &parsedMeta, &hasParsed)
			setParsedHelp(mfWarm, helpWarm, &parsedMFName, &parsedHelp, &parsedMeta, &hasParsed)
			setParsedUnit(mfWarm, unitWarm, &parsedMFName, &parsedUnit, &parsedMeta, &hasParsed)
			c1.setMetadata(internBytes(parsedMFName), unique.Make(parsedMeta))
		})
		require.Zero(t, allocs)
		runtime.KeepAlive(tsdbHandle)
	})

	for _, hasMRC := range []bool{false, true} {
		t.Run(fmt.Sprintf("hasMRC=%v", hasMRC), func(t *testing.T) {
			var rc []*relabel.Config
			if hasMRC {
				rc = []*relabel.Config{
					{
						SourceLabels:         model.LabelNames{"__name__"},
						Separator:            ";",
						Regex:                relabel.MustNewRegexp("raw_(.*)"),
						TargetLabel:          "__name__",
						Replacement:          "$1",
						Action:               relabel.Replace,
						NameValidationScheme: model.UTF8Validation,
					},
				}
			}

			newLoop := func() *scrapeLoop {
				appTest := teststorage.NewAppendable()
				target := newTestTarget("localhost:9090", 10*time.Millisecond, labels.FromStrings("job", "test", "instance", "localhost:9090"))
				sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
					sl.mrc = rc
					sl.sampleMutator = func(l labels.Labels) labels.Labels {
						return mutateSampleLabels(l, target, false, rc)
					}
				})
				return sl
			}

			sl1 := newLoop()
			sl2 := newLoop()
			now := time.Now()
			const payload = `# HELP "" empty family counter help
# TYPE "" counter
foo 2
# TYPE "" histogram
# HELP "" empty family histogram help
{"_count"} 3
# TYPE raw_interned_requests counter
# HELP raw_interned_requests Total interned requests across targets
# UNIT raw_interned_requests requests
raw_interned_requests_total 1
# EOF`

			for i, sl := range []*scrapeLoop{sl1, sl2} {
				// Run >10 warm scrapes so iterDone(true) verifies lastIter is refreshed on the seriesMeta fast path.
				for scrapeIdx := range 12 {
					buf := []byte(payload)
					app := sl.appender()
					_, _, _, err := app.append(buf, "application/openmetrics-text", now.Add(time.Duration(i*100+scrapeIdx)*time.Second))
					require.NoError(t, err)
					require.NoError(t, app.Commit())
					for j := range buf {
						buf[j] = 'z'
					}
				}
				runtime.GC()
				runtime.GC()
			}

			wantFamily := "raw_interned_requests"
			if hasMRC {
				wantFamily = "interned_requests"
			}
			md1, ok := sl1.cache.GetMetadata(strings.Clone(wantFamily))
			require.True(t, ok)
			md2, ok := sl2.cache.GetMetadata(strings.Clone(wantFamily))
			require.True(t, ok)
			require.Equal(t, MetricMetadata{
				MetricFamily: wantFamily,
				Type:         model.MetricTypeCounter,
				Help:         "Total interned requests across targets",
				Unit:         "requests",
			}, md1)
			require.Equal(t, md1, md2)
			require.Same(t, unsafe.StringData(md1.MetricFamily), unsafe.StringData(md2.MetricFamily))
			require.Same(t, unsafe.StringData(md1.Help), unsafe.StringData(md2.Help))
			require.Same(t, unsafe.StringData(md1.Unit), unsafe.StringData(md2.Unit))
		})
	}
}

func TestIsSeriesPartOfFamily(t *testing.T) {
	t.Run("counter", func(t *testing.T) {
		require.True(t, isSeriesPartOfFamily("http_requests_total", []byte("http_requests_total"), model.MetricTypeCounter)) // Prometheus text style.
		require.True(t, isSeriesPartOfFamily("http_requests_total", []byte("http_requests"), model.MetricTypeCounter))       // OM text style.
		require.True(t, isSeriesPartOfFamily("http_requests_total", []byte("http_requests_total"), model.MetricTypeUnknown))

		require.False(t, isSeriesPartOfFamily("http_requests_total", []byte("http_requests"), model.MetricTypeUnknown)) // We don't know.
		require.False(t, isSeriesPartOfFamily("http_requests2_total", []byte("http_requests_total"), model.MetricTypeCounter))
		require.False(t, isSeriesPartOfFamily("http_requests_requests_total", []byte("http_requests"), model.MetricTypeCounter))

		require.False(t, isSeriesPartOfFamily("http_requests_total_total", []byte("http_requests_total"), model.MetricTypeCounter))
	})

	t.Run("gauge", func(t *testing.T) {
		require.True(t, isSeriesPartOfFamily("http_requests_count", []byte("http_requests_count"), model.MetricTypeGauge))
		require.True(t, isSeriesPartOfFamily("http_requests_count", []byte("http_requests_count"), model.MetricTypeUnknown))

		require.False(t, isSeriesPartOfFamily("http_requests_count2", []byte("http_requests_count"), model.MetricTypeCounter))
	})

	t.Run("histogram", func(t *testing.T) {
		require.True(t, isSeriesPartOfFamily("http_requests_seconds_sum", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.True(t, isSeriesPartOfFamily("http_requests_seconds_count", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.True(t, isSeriesPartOfFamily("http_requests_seconds_bucket", []byte("http_requests_seconds"), model.MetricTypeHistogram))
		require.True(t, isSeriesPartOfFamily("http_requests_seconds", []byte("http_requests_seconds"), model.MetricTypeHistogram))

		require.False(t, isSeriesPartOfFamily("http_requests_seconds_sum", []byte("http_requests_seconds"), model.MetricTypeUnknown)) // We don't know.
		require.False(t, isSeriesPartOfFamily("http_requests_seconds2_sum", []byte("http_requests_seconds"), model.MetricTypeHistogram))
	})

	t.Run("summary", func(t *testing.T) {
		require.True(t, isSeriesPartOfFamily("http_requests_seconds_sum", []byte("http_requests_seconds"), model.MetricTypeSummary))
		require.True(t, isSeriesPartOfFamily("http_requests_seconds_count", []byte("http_requests_seconds"), model.MetricTypeSummary))
		require.True(t, isSeriesPartOfFamily("http_requests_seconds", []byte("http_requests_seconds"), model.MetricTypeSummary))

		require.False(t, isSeriesPartOfFamily("http_requests_seconds_sum", []byte("http_requests_seconds"), model.MetricTypeUnknown)) // We don't know.
		require.False(t, isSeriesPartOfFamily("http_requests_seconds2_sum", []byte("http_requests_seconds"), model.MetricTypeSummary))
	})

	t.Run("info", func(t *testing.T) {
		require.True(t, isSeriesPartOfFamily("go_build_info", []byte("go_build_info"), model.MetricTypeInfo)) // Prometheus text style.
		require.True(t, isSeriesPartOfFamily("go_build_info", []byte("go_build"), model.MetricTypeInfo))      // OM text style.
		require.True(t, isSeriesPartOfFamily("go_build_info", []byte("go_build_info"), model.MetricTypeUnknown))

		require.False(t, isSeriesPartOfFamily("go_build_info", []byte("go_build"), model.MetricTypeUnknown)) // We don't know.
		require.False(t, isSeriesPartOfFamily("go_build2_info", []byte("go_build_info"), model.MetricTypeInfo))
		require.False(t, isSeriesPartOfFamily("go_build_build_info", []byte("go_build_info"), model.MetricTypeInfo))

		require.False(t, isSeriesPartOfFamily("go_build_info_info", []byte("go_build_info"), model.MetricTypeInfo))
	})
}

func TestDroppedTargetsList(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testDroppedTargetsList(t, appV2)
	})
}

func testDroppedTargetsList(t *testing.T, appV2 bool) {
	var (
		app = teststorage.NewAppendable()
		cfg = &config.ScrapeConfig{
			JobName:                    "dropMe",
			ScrapeInterval:             model.Duration(1),
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
			RelabelConfigs: []*relabel.Config{
				{
					Action:               relabel.Drop,
					Regex:                relabel.MustNewRegexp("dropMe"),
					SourceLabels:         model.LabelNames{"job"},
					NameValidationScheme: model.UTF8Validation,
				},
			},
		}
		tgs = []*targetgroup.Group{
			{
				Targets: []model.LabelSet{
					{model.AddressLabel: "127.0.0.1:9090"},
					{model.AddressLabel: "127.0.0.1:9091"},
				},
			},
		}
		sa                     = selectAppendable(app, appV2)
		sp, _                  = newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
		expectedLabelSetString = "{__address__=\"127.0.0.1:9090\", __always_scrape_classic_histograms__=\"false\", __convert_classic_histograms_to_nhcb__=\"false\", __scrape_interval__=\"0s\", __scrape_native_histograms__=\"false\", __scrape_timeout__=\"0s\", job=\"dropMe\"}"
		expectedLength         = 2
	)
	sp.Sync(tgs)
	sp.Sync(tgs)
	require.Len(t, sp.droppedTargets, expectedLength)
	require.Equal(t, expectedLength, sp.droppedTargetsCount)
	lb := labels.NewBuilder(labels.EmptyLabels())
	require.Equal(t, expectedLabelSetString, sp.droppedTargets[0].DiscoveredLabels(lb).String())

	// Check that count is still correct when we don't retain all dropped targets.
	sp.config.KeepDroppedTargets = 1
	sp.Sync(tgs)
	require.Len(t, sp.droppedTargets, 1)
	require.Equal(t, expectedLength, sp.droppedTargetsCount)
}

// TestDiscoveredLabelsUpdate checks that DiscoveredLabels are updated
// even when new labels don't affect the target `hash`.
func TestDiscoveredLabelsUpdate(t *testing.T) {
	sp := newTestScrapePool(t, nil, false, nil)

	// These are used when syncing so need this to avoid a panic.
	sp.config = &config.ScrapeConfig{
		ScrapeInterval:             model.Duration(1),
		ScrapeTimeout:              model.Duration(1),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
	}
	sp.activeTargets = make(map[uint64]*Target)
	t1 := &Target{
		tLabels:      model.LabelSet{"label": "name"},
		scrapeConfig: sp.config,
	}
	sp.activeTargets[t1.hash()] = t1

	t2 := &Target{
		tLabels:      model.LabelSet{"labelNew": "nameNew"},
		scrapeConfig: sp.config,
	}
	sp.sync([]*Target{t2})

	lb := labels.NewBuilder(labels.EmptyLabels())
	require.Equal(t, t2.DiscoveredLabels(lb), sp.activeTargets[t1.hash()].DiscoveredLabels(lb))
}

type testLoop struct {
	startFunc    func(interval, timeout time.Duration, errc chan<- error)
	stopFunc     func()
	forcedErr    error
	forcedErrMtx sync.Mutex
	runOnce      bool
	interval     time.Duration
	timeout      time.Duration
}

func (*testLoop) setScrapeFailureLogger(FailureLogger) {
}

func (l *testLoop) run(errc chan<- error) {
	if l.runOnce {
		panic("loop must be started only once")
	}
	l.runOnce = true
	l.startFunc(l.interval, l.timeout, errc)
}

func (*testLoop) disableEndOfRunStalenessMarkers() {
}

func (l *testLoop) setForcedError(err error) {
	l.forcedErrMtx.Lock()
	defer l.forcedErrMtx.Unlock()
	l.forcedErr = err
}

func (l *testLoop) getForcedError() error {
	l.forcedErrMtx.Lock()
	defer l.forcedErrMtx.Unlock()
	return l.forcedErr
}

func (l *testLoop) stop() {
	l.stopFunc()
}

func (*testLoop) getCache() *scrapeCache {
	return nil
}

func TestScrapePoolStop(t *testing.T) {
	t.Parallel()
	sp := newTestScrapePool(t, nil, false, nil)

	var mtx sync.Mutex
	stopped := map[uint64]bool{}
	numTargets := 20

	// Stopping the scrape pool must call stop() on all scrape loops,
	// clean them and the respective targets up. It must wait until each loop's
	// stop function returned before returning itself.

	for i := range numTargets {
		t := &Target{
			labels:       labels.FromStrings(model.AddressLabel, fmt.Sprintf("example.com:%d", i)),
			scrapeConfig: &config.ScrapeConfig{},
		}
		l := &testLoop{}
		d := time.Duration((i+1)*20) * time.Millisecond
		l.stopFunc = func() {
			time.Sleep(d)

			mtx.Lock()
			stopped[t.hash()] = true
			mtx.Unlock()
		}

		sp.activeTargets[t.hash()] = t
		sp.loops[t.hash()] = l
	}

	done := make(chan struct{})
	stopTime := time.Now()

	go func() {
		sp.stop()
		close(done)
	}()

	select {
	case <-time.After(5 * time.Second):
		require.Fail(t, "scrapeLoop.stop() did not return as expected")
	case <-done:
		// This should have taken at least as long as the last target slept.
		require.GreaterOrEqual(t, time.Since(stopTime), time.Duration(numTargets*20)*time.Millisecond, "scrapeLoop.stop() exited before all targets stopped")
	}

	mtx.Lock()
	require.Len(t, stopped, numTargets, "Unexpected number of stopped loops")
	mtx.Unlock()

	require.Empty(t, sp.activeTargets, "Targets were not cleared on stopping: %d left", len(sp.activeTargets))
	require.Empty(t, sp.loops, "Loops were not cleared on stopping: %d left", len(sp.loops))
}

// TestScrapePoolReload tests reloading logic, so:
// * all loops are reloaded, reusing cache if scrape config changed.
// * reloaded loops are stopped before new ones are started.
// * new scrapeLoops are configured with the updated scrape config.
func TestScrapePoolReload(t *testing.T) {
	t.Parallel()

	var (
		mtx        sync.Mutex
		numTargets = 20
		stopped    = map[uint64]bool{}
	)

	cfg0 := &config.ScrapeConfig{}
	cfg1 := &config.ScrapeConfig{
		ScrapeInterval:             model.Duration(3 * time.Second),
		ScrapeTimeout:              model.Duration(2 * time.Second),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,

		// Test a few example options.
		SampleLimit:            123,
		ScrapeFallbackProtocol: "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited",
	}
	newLoopCfg1 := func(opts scrapeLoopOptions) loop {
		// Test cfg1 is being used.
		require.Equal(t, cfg1, opts.sp.config)

		// Inject out testLoop that allows mocking start and stop.
		l := &testLoop{interval: opts.interval, timeout: opts.timeout}

		// On start, expect previous loop instances for the same target to be stopped.
		l.startFunc = func(interval, timeout time.Duration, _ chan<- error) {
			// Ensure cfg1 interval and timeout are correctly configured.
			require.Equal(t, time.Duration(cfg1.ScrapeInterval), interval, "Unexpected scrape interval")
			require.Equal(t, time.Duration(cfg1.ScrapeTimeout), timeout, "Unexpected scrape timeout")

			mtx.Lock()
			targetScraper := opts.scraper.(*targetScraper)
			require.True(t, stopped[targetScraper.hash()], "Scrape loop for %v not stopped yet", targetScraper)
			mtx.Unlock()
		}
		return l
	}

	// Create test pool.
	reg, metrics := newTestRegistryAndScrapeMetrics(t)
	sp := newTestScrapePool(t, nil, false, newLoopCfg1)
	sp.metrics = metrics

	// Prefill pool with 20 loops, simulating 20 scrape targets.
	for i := range numTargets {
		t := &Target{
			labels:       labels.FromStrings(model.AddressLabel, fmt.Sprintf("example.com:%d", i)),
			scrapeConfig: cfg0,
		}
		l := &testLoop{}
		d := time.Duration((i+1)*20) * time.Millisecond
		l.stopFunc = func() {
			time.Sleep(d) // Sleep uneven time on stop.

			mtx.Lock()
			stopped[t.hash()] = true
			mtx.Unlock()
		}

		sp.activeTargets[t.hash()] = t
		sp.loops[t.hash()] = l
	}

	beforeTargets := map[uint64]*Target{}
	maps.Copy(beforeTargets, sp.activeTargets)

	// Reloading a scrape pool with a new scrape configuration must stop all scrape
	// loops and start new ones. A new loop must not be started before the preceding
	// one terminated.
	require.NoError(t, sp.reload(cfg1))
	var stoppedCount int
	mtx.Lock()
	stoppedCount = len(stopped)
	mtx.Unlock()
	require.Equal(t, numTargets, stoppedCount, "Unexpected number of stopped loops")
	require.Equal(t, sp.activeTargets, beforeTargets, "Reloading affected target states unexpectedly")
	require.Len(t, sp.loops, numTargets, "Unexpected number of loops after reload")

	// Check if prometheus_target_reload_length_seconds points to cfg1.ScrapeInterval.
	got, err := gatherLabels(reg, "prometheus_target_reload_length_seconds")
	require.NoError(t, err)
	expectedName, expectedValue := "interval", cfg1.ScrapeInterval.String()
	require.Equal(t, [][]*dto.LabelPair{{{Name: &expectedName, Value: &expectedValue}}}, got)
	require.Equal(t, 1.0, prom_testutil.ToFloat64(sp.metrics.targetScrapePoolReloads))
}

func TestScrapePoolReloadPreserveRelabeledIntervalTimeout(t *testing.T) {
	reloadCfg := &config.ScrapeConfig{
		ScrapeInterval:             model.Duration(3 * time.Second),
		ScrapeTimeout:              model.Duration(2 * time.Second),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
	}
	newLoop := func(opts scrapeLoopOptions) loop {
		l := &testLoop{interval: opts.interval, timeout: opts.timeout}
		l.startFunc = func(interval, timeout time.Duration, _ chan<- error) {
			require.Equal(t, 5*time.Second, interval, "Unexpected scrape interval")
			require.Equal(t, 3*time.Second, timeout, "Unexpected scrape timeout")
		}
		return l
	}
	reg, metrics := newTestRegistryAndScrapeMetrics(t)
	sp := newTestScrapePool(t, nil, false, newLoop)
	sp.activeTargets[1] = &Target{
		labels: labels.FromStrings(model.ScrapeIntervalLabel, "5s", model.ScrapeTimeoutLabel, "3s"),
	}
	sp.metrics = metrics
	sp.loops[1] = noopLoop()

	err := sp.reload(reloadCfg)
	if err != nil {
		t.Fatalf("unable to reload configuration: %s", err)
	}
	// Check that the reload metric is labeled with the pool interval, not the overridden interval.
	got, err := gatherLabels(reg, "prometheus_target_reload_length_seconds")
	require.NoError(t, err)
	expectedName, expectedValue := "interval", "3s"
	require.Equal(t, [][]*dto.LabelPair{{{Name: &expectedName, Value: &expectedValue}}}, got)
}

// gatherLabels gathers metrics from the given family and returns their sets of name/value pairs.
func gatherLabels(g prometheus.Gatherer, familyName string) ([][]*dto.LabelPair, error) {
	families, err := g.Gather()
	if err != nil {
		return nil, err
	}
	ret := make([][]*dto.LabelPair, 0)
	for _, f := range families {
		if f.GetName() == familyName {
			for _, m := range f.GetMetric() {
				ret = append(ret, m.GetLabel())
			}
			break
		}
	}
	return ret, nil
}

func TestScrapePoolTargetLimit(t *testing.T) {
	var wg sync.WaitGroup
	// On starting to run, new loops created on reload check whether their preceding
	// equivalents have been stopped.
	newLoop := func(scrapeLoopOptions) loop {
		wg.Add(1)
		l := &testLoop{
			startFunc: func(_, _ time.Duration, _ chan<- error) {
				wg.Done()
			},
			stopFunc: func() {},
		}
		return l
	}

	sp := newTestScrapePool(t, nil, false, newLoop)

	var tgs []*targetgroup.Group
	for i := range 50 {
		tgs = append(tgs,
			&targetgroup.Group{
				Targets: []model.LabelSet{
					{model.AddressLabel: model.LabelValue(fmt.Sprintf("127.0.0.1:%d", 9090+i))},
				},
			},
		)
	}

	var limit uint
	reloadWithLimit := func(l uint) {
		limit = l
		require.NoError(t, sp.reload(&config.ScrapeConfig{
			ScrapeInterval:             model.Duration(3 * time.Second),
			ScrapeTimeout:              model.Duration(2 * time.Second),
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
			TargetLimit:                l,
		}))
	}

	var targets int
	loadTargets := func(n int) {
		targets = n
		sp.Sync(tgs[:n])
	}

	validateIsRunning := func() {
		wg.Wait()
		for _, l := range sp.loops {
			require.True(t, l.(*testLoop).runOnce, "loop should be running")
		}
	}

	validateErrorMessage := func(shouldErr bool) {
		for _, l := range sp.loops {
			lerr := l.(*testLoop).getForcedError()
			if shouldErr {
				require.Error(t, lerr, "error was expected for %d targets with a limit of %d", targets, limit)
				require.EqualError(t, lerr, fmt.Sprintf("target_limit exceeded (number of targets: %d, limit: %d)", targets, limit))
			} else {
				require.NoError(t, lerr)
			}
		}
	}

	reloadWithLimit(0)
	loadTargets(50)
	validateIsRunning()

	// Simulate an initial config with a limit.
	sp.config.TargetLimit = 30
	limit = 30
	loadTargets(50)
	validateIsRunning()
	validateErrorMessage(true)

	reloadWithLimit(50)
	validateIsRunning()
	validateErrorMessage(false)

	reloadWithLimit(40)
	validateIsRunning()
	validateErrorMessage(true)

	loadTargets(30)
	validateIsRunning()
	validateErrorMessage(false)

	loadTargets(40)
	validateIsRunning()
	validateErrorMessage(false)

	loadTargets(41)
	validateIsRunning()
	validateErrorMessage(true)

	reloadWithLimit(0)
	validateIsRunning()
	validateErrorMessage(false)

	reloadWithLimit(51)
	validateIsRunning()
	validateErrorMessage(false)

	tgs = append(tgs,
		&targetgroup.Group{
			Targets: []model.LabelSet{
				{model.AddressLabel: "127.0.0.1:1090"},
			},
		},
		&targetgroup.Group{
			Targets: []model.LabelSet{
				{model.AddressLabel: "127.0.0.1:1090"},
			},
		},
	)

	sp.Sync(tgs)
	validateIsRunning()
	validateErrorMessage(false)
}

func TestScrapePoolAppenderWithLimits(t *testing.T) {
	// Create a unique value, to validate the correct chain of appenders.
	baseAppender := struct{ storage.Appender }{}
	appendable := appendableFunc(func(context.Context) storage.Appender { return baseAppender })

	sl, _ := newTestScrapeLoop(t, func(sl *scrapeLoop) {
		sl.appendable = appendable
	})
	wrapped := appenderWithLimits(sl.appendable.Appender(context.Background()), 0, 0, histogram.ExponentialSchemaMax)

	tl, ok := wrapped.(*timeLimitAppender)
	require.True(t, ok, "Expected timeLimitAppender but got %T", wrapped)

	require.Equal(t, baseAppender, tl.Appender, "Expected base appender but got %T", tl.Appender)

	sampleLimit := 100
	sl, _ = newTestScrapeLoop(t, func(sl *scrapeLoop) {
		sl.appendable = appendable
		sl.sampleLimit = sampleLimit
	})
	wrapped = appenderWithLimits(sl.appendable.Appender(context.Background()), sampleLimit, 0, histogram.ExponentialSchemaMax)

	la, ok := wrapped.(*limitAppender)
	require.True(t, ok, "Expected limitAppender but got %T", wrapped)

	tl, ok = la.Appender.(*timeLimitAppender)
	require.True(t, ok, "Expected timeLimitAppender but got %T", la.Appender)

	require.Equal(t, baseAppender, tl.Appender, "Expected base appender but got %T", tl.Appender)

	wrapped = appenderWithLimits(sl.appendable.Appender(context.Background()), sampleLimit, 100, histogram.ExponentialSchemaMax)

	bl, ok := wrapped.(*bucketLimitAppender)
	require.True(t, ok, "Expected bucketLimitAppender but got %T", wrapped)

	la, ok = bl.Appender.(*limitAppender)
	require.True(t, ok, "Expected limitAppender but got %T", bl)

	tl, ok = la.Appender.(*timeLimitAppender)
	require.True(t, ok, "Expected timeLimitAppender but got %T", la.Appender)

	require.Equal(t, baseAppender, tl.Appender, "Expected base appender but got %T", tl.Appender)

	wrapped = appenderWithLimits(sl.appendable.Appender(context.Background()), sampleLimit, 100, 0)

	ml, ok := wrapped.(*maxSchemaAppender)
	require.True(t, ok, "Expected maxSchemaAppender but got %T", wrapped)

	bl, ok = ml.Appender.(*bucketLimitAppender)
	require.True(t, ok, "Expected bucketLimitAppender but got %T", wrapped)

	la, ok = bl.Appender.(*limitAppender)
	require.True(t, ok, "Expected limitAppender but got %T", bl)

	tl, ok = la.Appender.(*timeLimitAppender)
	require.True(t, ok, "Expected timeLimitAppender but got %T", la.Appender)

	require.Equal(t, baseAppender, tl.Appender, "Expected base appender but got %T", tl.Appender)
}

type appendableV2Func func(ctx context.Context) storage.AppenderV2

func (a appendableV2Func) AppenderV2(ctx context.Context) storage.AppenderV2 { return a(ctx) }

func TestScrapePoolAppenderWithLimits_AppendV2(t *testing.T) {
	// Create a unique value, to validate the correct chain of appenders.
	baseAppender := struct{ storage.AppenderV2 }{}
	appendable := appendableV2Func(func(context.Context) storage.AppenderV2 { return baseAppender })

	sl, _ := newTestScrapeLoop(t, func(sl *scrapeLoop) {
		sl.appendableV2 = appendable
	})
	wrapped := appenderV2WithLimits(sl.appendableV2.AppenderV2(context.Background()), 0, 0, histogram.ExponentialSchemaMax)

	tl, ok := wrapped.(*timeLimitAppenderV2)
	require.True(t, ok, "Expected timeLimitAppenderV2 but got %T", wrapped)

	require.Equal(t, baseAppender, tl.AppenderV2, "Expected base AppenderV2 but got %T", tl.AppenderV2)

	sampleLimit := 100
	sl, _ = newTestScrapeLoop(t, func(sl *scrapeLoop) {
		sl.appendableV2 = appendable
		sl.sampleLimit = sampleLimit
	})
	wrapped = appenderV2WithLimits(sl.appendableV2.AppenderV2(context.Background()), sampleLimit, 0, histogram.ExponentialSchemaMax)

	la, ok := wrapped.(*limitAppenderV2)
	require.True(t, ok, "Expected limitAppenderV2 but got %T", wrapped)

	tl, ok = la.AppenderV2.(*timeLimitAppenderV2)
	require.True(t, ok, "Expected timeLimitAppenderV2 but got %T", la.AppenderV2)

	require.Equal(t, baseAppender, tl.AppenderV2, "Expected base AppenderV2 but got %T", tl.AppenderV2)

	wrapped = appenderV2WithLimits(sl.appendableV2.AppenderV2(context.Background()), sampleLimit, 100, histogram.ExponentialSchemaMax)

	bl, ok := wrapped.(*bucketLimitAppenderV2)
	require.True(t, ok, "Expected bucketLimitAppenderV2 but got %T", wrapped)

	la, ok = bl.AppenderV2.(*limitAppenderV2)
	require.True(t, ok, "Expected limitAppenderV2 but got %T", bl)

	tl, ok = la.AppenderV2.(*timeLimitAppenderV2)
	require.True(t, ok, "Expected timeLimitAppenderV2 but got %T", la.AppenderV2)

	require.Equal(t, baseAppender, tl.AppenderV2, "Expected base AppenderV2 but got %T", tl.AppenderV2)

	wrapped = appenderV2WithLimits(sl.appendableV2.AppenderV2(context.Background()), sampleLimit, 100, 0)

	ml, ok := wrapped.(*maxSchemaAppenderV2)
	require.True(t, ok, "Expected maxSchemaAppenderV2 but got %T", wrapped)

	bl, ok = ml.AppenderV2.(*bucketLimitAppenderV2)
	require.True(t, ok, "Expected bucketLimitAppenderV2 but got %T", wrapped)

	la, ok = bl.AppenderV2.(*limitAppenderV2)
	require.True(t, ok, "Expected limitAppenderV2 but got %T", bl)

	tl, ok = la.AppenderV2.(*timeLimitAppenderV2)
	require.True(t, ok, "Expected timeLimitAppenderV2 but got %T", la.AppenderV2)

	require.Equal(t, baseAppender, tl.AppenderV2, "Expected base AppenderV2 but got %T", tl.AppenderV2)
}

func TestScrapePoolRaces(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapePoolRaces(t, appV2)
	})
}

func testScrapePoolRaces(t *testing.T, appV2 bool) {
	t.Parallel()
	interval, _ := model.ParseDuration("1s")
	timeout, _ := model.ParseDuration("500ms")
	newConfig := func() *config.ScrapeConfig {
		return &config.ScrapeConfig{
			ScrapeInterval:             interval,
			ScrapeTimeout:              timeout,
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
		}
	}
	sa := selectAppendable(teststorage.NewAppendable(), appV2)
	sp, _ := newScrapePool(newConfig(), sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	tgts := []*targetgroup.Group{
		{
			Targets: []model.LabelSet{
				{model.AddressLabel: "127.0.0.1:9090"},
				{model.AddressLabel: "127.0.0.2:9090"},
				{model.AddressLabel: "127.0.0.3:9090"},
				{model.AddressLabel: "127.0.0.4:9090"},
				{model.AddressLabel: "127.0.0.5:9090"},
				{model.AddressLabel: "127.0.0.6:9090"},
				{model.AddressLabel: "127.0.0.7:9090"},
				{model.AddressLabel: "127.0.0.8:9090"},
			},
		},
	}

	sp.Sync(tgts)
	active := sp.ActiveTargets()
	dropped := sp.DroppedTargets()
	expectedActive, expectedDropped := len(tgts[0].Targets), 0

	require.Len(t, active, expectedActive, "Invalid number of active targets")
	require.Len(t, dropped, expectedDropped, "Invalid number of dropped targets")

	for range 20 {
		time.Sleep(10 * time.Millisecond)
		_ = sp.reload(newConfig())
	}
	sp.stop()
}

func TestScrapePoolScrapeLoopsStarted(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapePoolScrapeLoopsStarted(t, appV2)
	})
}

func testScrapePoolScrapeLoopsStarted(t *testing.T, appV2 bool) {
	var wg sync.WaitGroup
	newLoop := func(scrapeLoopOptions) loop {
		wg.Add(1)
		l := &testLoop{
			startFunc: func(_, _ time.Duration, _ chan<- error) {
				wg.Done()
			},
			stopFunc: func() {},
		}
		return l
	}
	sp := newTestScrapePool(t, teststorage.NewAppendable(), appV2, newLoop)

	tgs := []*targetgroup.Group{
		{
			Targets: []model.LabelSet{
				{model.AddressLabel: model.LabelValue("127.0.0.1:9090")},
			},
		},
		{
			Targets: []model.LabelSet{
				{model.AddressLabel: model.LabelValue("127.0.0.1:9090")},
			},
		},
	}

	require.NoError(t, sp.reload(&config.ScrapeConfig{
		ScrapeInterval:             model.Duration(3 * time.Second),
		ScrapeTimeout:              model.Duration(2 * time.Second),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
	}))
	sp.Sync(tgs)

	require.Len(t, sp.loops, 1)

	wg.Wait()
	for _, l := range sp.loops {
		require.True(t, l.(*testLoop).runOnce, "loop should be running")
	}
}

func TestScrapeLoopStopBeforeRun(t *testing.T) {
	t.Parallel()

	sl, scraper := newTestScrapeLoop(t)

	// The scrape pool synchronizes on stopping scrape loops. However, new scrape
	// loops are started asynchronously. Thus, it's possible, that a loop is stopped
	// again before having started properly.
	// Stopping not-yet-started loops must block until the run method was called and exited.
	// The run method must exit immediately.

	stopDone := make(chan struct{})
	go func() {
		sl.stop()
		close(stopDone)
	}()

	select {
	case <-stopDone:
		require.FailNow(t, "Stopping terminated before run exited successfully.")
	case <-time.After(500 * time.Millisecond):
	}

	// Running the scrape loop must exit before calling the scraper even once.
	scraper.scrapeFunc = func(context.Context, io.Writer) error {
		require.FailNow(t, "Scraper was called for terminated scrape loop.")
		return nil
	}

	runDone := make(chan struct{})
	go func() {
		sl.run(nil)
		close(runDone)
	}()

	select {
	case <-runDone:
	case <-time.After(1 * time.Second):
		require.FailNow(t, "Running terminated scrape loop did not exit.")
	}

	select {
	case <-stopDone:
	case <-time.After(1 * time.Second):
		require.FailNow(t, "Stopping did not terminate after running exited.")
	}
}

func nopMutator(l labels.Labels) labels.Labels { return l }

func TestScrapeLoopStop(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopStop(t, appV2)
	})
}

func testScrapeLoopStop(t *testing.T, appV2 bool) {
	signal := make(chan struct{}, 1)

	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		// Since we're writing samples directly below we need to provide a protocol fallback.
		sl.fallbackScrapeProtocol = "text/plain"
	})

	// Terminate loop after 2 scrapes.
	numScrapes := 0
	scraper.scrapeFunc = func(ctx context.Context, w io.Writer) error {
		numScrapes++
		if numScrapes == 2 {
			go sl.stop()
			<-sl.ctx.Done()
		}
		_, _ = w.Write([]byte("metric_a 42\n"))
		return ctx.Err()
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape wasn't stopped.")
	}

	got := appTest.ResultSamples()
	// We expected 1 actual sample for each scrape plus 5 for report samples.
	// At least 2 scrapes were made, plus the final stale markers.
	require.GreaterOrEqual(t, len(got), 6*3, "Expected at least 3 scrapes with 6 samples each.")
	require.Zero(t, len(got)%6, "There is a scrape with missing samples.")
	// All samples in a scrape must have the same timestamp.
	var ts int64
	for i, s := range got {
		switch {
		case i%6 == 0:
			ts = s.T
		case s.T != ts:
			t.Fatal("Unexpected multiple timestamps within single scrape")
		}
	}
	// All samples from the last scrape must be stale markers.
	for _, s := range got[len(got)-5:] {
		require.True(t, value.IsStaleNaN(s.V), "Appended last sample not as expected. Wanted: stale NaN Got: %x", math.Float64bits(s.V))
	}
}

func TestScrapeLoopRun(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRun(t, appV2)
	})
}

func testScrapeLoopRun(t *testing.T, appV2 bool) {
	t.Parallel()
	var (
		signal = make(chan struct{}, 1)
		errc   = make(chan error)
	)

	ctx, cancel := context.WithCancel(t.Context())
	sl, scraper := newTestScrapeLoop(t, withCtx(ctx), withAppendable(teststorage.NewAppendable(), appV2))
	// The loop must terminate during the initial offset if the context
	// is canceled.
	scraper.offsetDur = time.Hour

	go func() {
		sl.run(errc)
		signal <- struct{}{}
	}()

	// Wait to make sure we are actually waiting on the offset.
	time.Sleep(1 * time.Second)

	cancel()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Cancellation during initial offset failed.")
	case err := <-errc:
		require.FailNow(t, "Unexpected error", "err: %s", err)
	}

	ctx, cancel = context.WithCancel(t.Context())
	sl, scraper = newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
		sl.timeout = 100 * time.Millisecond
	})
	// The provided timeout must cause cancellation of the context passed down to the
	// scraper. The scraper has to respect the context.
	scraper.offsetDur = 0

	blockCtx, blockCancel := context.WithCancel(t.Context())
	scraper.scrapeFunc = func(ctx context.Context, _ io.Writer) error {
		select {
		case <-blockCtx.Done():
			cancel()
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}

	go func() {
		sl.run(errc)
		signal <- struct{}{}
	}()

	select {
	case err := <-errc:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "Expected timeout error but got none.")
	}

	// We already caught the timeout error and are certainly in the loop.
	// Let the scrapes returns immediately to cause no further timeout errors
	// and check whether canceling the parent context terminates the loop.
	blockCancel()
	select {
	case <-signal:
		// Loop terminated as expected.
	case err := <-errc:
		require.FailNow(t, "Unexpected error", "err: %s", err)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "Loop did not terminate on context cancellation")
	}
}

func TestScrapeLoopForcedErr(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopForcedErr(t, appV2)
	})
}

func testScrapeLoopForcedErr(t *testing.T, appV2 bool) {
	var (
		signal = make(chan struct{}, 1)
		errc   = make(chan error)
	)

	ctx, cancel := context.WithCancel(t.Context())
	sl, scraper := newTestScrapeLoop(t, withCtx(ctx), withAppendable(teststorage.NewAppendable(), appV2))

	forcedErr := errors.New("forced err")
	sl.setForcedError(forcedErr)

	scraper.scrapeFunc = func(context.Context, io.Writer) error {
		require.FailNow(t, "Should not be scraped.")
		return nil
	}

	go func() {
		sl.run(errc)
		signal <- struct{}{}
	}()

	select {
	case err := <-errc:
		require.ErrorIs(t, err, forcedErr)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "Expected forced error but got none.")
	}
	cancel()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape not stopped.")
	}
}

func TestScrapeLoopRun_ContextCancelTerminatesBlockedSend(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRunContextCancelTerminatesBlockedSend(t, appV2)
	})
}

func testScrapeLoopRunContextCancelTerminatesBlockedSend(t *testing.T, appV2 bool) {
	// Regression test for issue #17553
	defer goleak.VerifyNone(t)

	var (
		signal = make(chan struct{})
		errc   = make(chan error)
	)

	ctx, cancel := context.WithCancel(t.Context())
	sl, scraper := newTestScrapeLoop(t, withCtx(ctx), withAppendable(teststorage.NewAppendable(), appV2))

	forcedErr := errors.New("forced err")
	sl.setForcedError(forcedErr)

	scraper.scrapeFunc = func(context.Context, io.Writer) error {
		return nil
	}

	go func() {
		sl.run(errc)
		close(signal)
	}()

	time.Sleep(50 * time.Millisecond)

	cancel()

	select {
	case <-signal:
		// success case
	case <-time.After(3 * time.Second):
		require.FailNow(t, "Scrape loop failed to exit on context cancellation (goroutine leak detected)")
	}
}

func TestScrapeLoopMetadata(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopMetadata(t, appV2)
	})
}

func testScrapeLoopMetadata(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2))

	app := sl.appender()
	total, _, _, err := app.append([]byte(`# TYPE test_metric counter
# HELP test_metric some help text
# UNIT test_metric metric
test_metric_total 1
# TYPE test_metric_no_help gauge
# HELP test_metric_no_type other help text
# EOF`), "application/openmetrics-text", time.Now())
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 1, total)

	md, ok := sl.cache.GetMetadata("test_metric")
	require.True(t, ok, "expected metadata to be present")
	require.Equal(t, model.MetricTypeCounter, md.Type, "unexpected metric type")
	require.Equal(t, "some help text", md.Help)
	require.Equal(t, "metric", md.Unit)

	md, ok = sl.cache.GetMetadata("test_metric_no_help")
	require.True(t, ok, "expected metadata to be present")
	require.Equal(t, model.MetricTypeGauge, md.Type, "unexpected metric type")
	require.Empty(t, md.Help)
	require.Empty(t, md.Unit)

	md, ok = sl.cache.GetMetadata("test_metric_no_type")
	require.True(t, ok, "expected metadata to be present")
	require.Equal(t, model.MetricTypeUnknown, md.Type, "unexpected metric type")
	require.Equal(t, "other help text", md.Help)
	require.Empty(t, md.Unit)
}

func TestScrapeLoopMetricRelabelMetadata(t *testing.T) {
	appTest := teststorage.NewAppendable()
	target := NewTarget(
		labels.FromStrings("instance", "localhost:9090", "job", "test"),
		&config.ScrapeConfig{},
		nil,
		nil,
	)
	rc := []*relabel.Config{
		// Drop dropped_metric_total completely; its metadata should not enter scrapeCache.
		{
			SourceLabels:         model.LabelNames{"__name__"},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("dropped_metric_total"),
			Replacement:          "$1",
			Action:               relabel.Drop,
			NameValidationScheme: model.UTF8Validation,
		},
		// Drop bar when its type changes to counter (with enableTypeAndUnitLabels enabled).
		{
			SourceLabels:         model.LabelNames{"__name__", "__type__"},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("bar;counter"),
			Replacement:          "$1",
			Action:               relabel.Drop,
			NameValidationScheme: model.UTF8Validation,
		},
		// Rename old_http_requests_total -> http_requests_total.
		{
			SourceLabels:         model.LabelNames{"__name__"},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("old_(http_requests_total)"),
			TargetLabel:          "__name__",
			Replacement:          "$1",
			Action:               relabel.Replace,
			NameValidationScheme: model.UTF8Validation,
		},
		// Rename old_latency_* -> latency_* for histogram family.
		{
			SourceLabels:         model.LabelNames{"__name__"},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("old_(latency.*)"),
			TargetLabel:          "__name__",
			Replacement:          "$1",
			Action:               relabel.Replace,
			NameValidationScheme: model.UTF8Validation,
		},
		// Rename old_summary -> summary_count (no component suffix on pre-relabel name).
		{
			SourceLabels:         model.LabelNames{"__name__"},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("old_summary"),
			TargetLabel:          "__name__",
			Replacement:          "summary_count",
			Action:               relabel.Replace,
			NameValidationScheme: model.UTF8Validation,
		},
	}

	var mutatorCalls int
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.mrc = rc
		sl.sampleMutator = func(l labels.Labels) labels.Labels {
			mutatorCalls++
			return mutateSampleLabels(l, target, false, rc)
		}
	})

	now := time.Now()
	scrapeText := []byte(`# TYPE dropped_metric counter
# HELP dropped_metric should not be cached
dropped_metric_total 10
# TYPE old_http_requests counter
# HELP old_http_requests Total HTTP requests
# UNIT old_http_requests requests
old_http_requests_total 42
# TYPE old_latency histogram
# HELP old_latency Request latency
old_latency_bucket{le="+Inf"} 1
old_latency_sum 0.5
old_latency_count 1
# TYPE old_summary summary
# HELP old_summary Summary renamed to end with _count
old_summary{quantile="0.5"} 0.25
# TYPE foo gauge
foo 1
bar 1
# EOF`)

	app := sl.appender()
	total, added, seriesAdded, err := app.append(scrapeText, "application/openmetrics-text", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 8, total)
	require.Equal(t, 7, added)
	require.Equal(t, 7, seriesAdded)
	require.Equal(t, 8, mutatorCalls)
	require.Len(t, sl.cache.series, 7)
	require.Len(t, sl.cache.seriesMeta, 7)
	require.Len(t, sl.cache.droppedSeries, 1)

	// Dropped metric metadata must not be stored in scrapeCache (#14013).
	_, ok := sl.cache.GetMetadata("dropped_metric")
	require.False(t, ok, "expected dropped metric metadata to be absent from scrapeCache")
	_, ok = sl.cache.GetMetadata("dropped_metric_total")
	require.False(t, ok, "expected dropped metric metadata to be absent from scrapeCache")

	// Pre-rename metric families must not be stored under the old names.
	_, ok = sl.cache.GetMetadata("old_http_requests")
	require.False(t, ok, "expected pre-rename metric family to be absent from scrapeCache")
	_, ok = sl.cache.GetMetadata("old_http_requests_total")
	require.False(t, ok, "expected pre-rename metric family to be absent from scrapeCache")
	_, ok = sl.cache.GetMetadata("old_latency")
	require.False(t, ok, "expected pre-rename histogram family to be absent from scrapeCache")

	// Renamed counter family must have its metadata stored under post-relabel family name.
	md, ok := sl.cache.GetMetadata("http_requests")
	require.True(t, ok)
	require.Equal(t, model.MetricTypeCounter, md.Type)
	require.Equal(t, "requests", md.Unit)
	require.Equal(t, "Total HTTP requests", md.Help)

	// Renamed histogram family must have its metadata stored under post-relabel family name ("latency").
	md, ok = sl.cache.GetMetadata("latency")
	require.True(t, ok)
	require.Equal(t, model.MetricTypeHistogram, md.Type)
	require.Equal(t, "Request latency", md.Help)

	// When pre-relabel series name equals its family name ("old_summary"), no suffix is stripped from the renamed name ("summary_count").
	md, ok = sl.cache.GetMetadata("summary_count")
	require.True(t, ok)
	require.Equal(t, model.MetricTypeSummary, md.Type)
	require.Equal(t, "Summary renamed to end with _count", md.Help)

	// bar had no metadata on the first scrape and must not inherit foo's metadata.
	_, ok = sl.cache.GetMetadata("bar")
	require.False(t, ok, "expected bar metadata to be absent on first scrape")

	// Verify WAL / Appender metadata is attached to renamed series.
	teststorage.RequireEqual(t, []sample{
		{
			L: labels.FromStrings("__name__", "http_requests_total", "instance", "localhost:9090", "job", "test"),
			M: metadata.Metadata{Type: model.MetricTypeCounter, Unit: "requests", Help: "Total HTTP requests"},
		},
		{
			L: labels.FromStrings("__name__", "latency_bucket", "instance", "localhost:9090", "job", "test", "le", "+Inf"),
			M: metadata.Metadata{Type: model.MetricTypeHistogram, Help: "Request latency"},
		},
		{
			L: labels.FromStrings("__name__", "latency_sum", "instance", "localhost:9090", "job", "test"),
			M: metadata.Metadata{Type: model.MetricTypeHistogram, Help: "Request latency"},
		},
		{
			L: labels.FromStrings("__name__", "latency_count", "instance", "localhost:9090", "job", "test"),
			M: metadata.Metadata{Type: model.MetricTypeHistogram, Help: "Request latency"},
		},
		{
			L: labels.FromStrings("__name__", "summary_count", "instance", "localhost:9090", "job", "test", "quantile", "0.5"),
			M: metadata.Metadata{Type: model.MetricTypeSummary, Help: "Summary renamed to end with _count"},
		},
		{
			L: labels.FromStrings("__name__", "foo", "instance", "localhost:9090", "job", "test"),
			M: metadata.Metadata{Type: model.MetricTypeGauge},
		},
	}, appTest.ResultMetadata())

	// Second scrape: dropped_metric_total must hit the droppedSeries cache without re-running
	// sampleMutator, foo hits the seriesMeta fast path, and bar now exposes its own "# TYPE bar gauge"
	// header with identical rawMeta to foo's header on the first scrape (invalidating bar's cached entry
	// because the source family name changed from "foo" to "bar").
	scrapeText2 := []byte(`# TYPE dropped_metric counter
# HELP dropped_metric should not be cached
dropped_metric_total 20
# TYPE foo gauge
foo 2
# TYPE bar gauge
bar 2
# EOF`)
	app = sl.appender()
	total, added, seriesAdded, err = app.append(scrapeText2, "application/openmetrics-text", now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 3, total)
	require.Equal(t, 2, added)
	require.Equal(t, 0, seriesAdded)
	require.Equal(t, 9, mutatorCalls)
	require.Len(t, sl.cache.series, 2)
	require.Len(t, sl.cache.seriesMeta, 2)
	require.Len(t, sl.cache.droppedSeries, 1)

	md, ok = sl.cache.GetMetadata("bar")
	require.True(t, ok, "expected bar metadata to be present after second scrape")
	require.Equal(t, model.MetricTypeGauge, md.Type)

	teststorage.RequireEqual(t, []sample{
		{
			L: labels.FromStrings("__name__", "foo", "instance", "localhost:9090", "job", "test"),
			M: metadata.Metadata{Type: model.MetricTypeGauge},
		},
		{
			L: labels.FromStrings("__name__", "bar", "instance", "localhost:9090", "job", "test"),
			M: metadata.Metadata{Type: model.MetricTypeGauge},
		},
	}, appTest.ResultMetadata()[6:])

	// Third scrape: when metadata changes and produces a different label set (e.g. with enableTypeAndUnitLabels),
	// the cached series entry must be replaced so seriesAdded is incremented and the old series is marked stale.
	sl.enableTypeAndUnitLabels = true
	scrapeText3 := []byte(`# TYPE bar gauge
# HELP bar Updated help
bar 3
# EOF`)
	app = sl.appender()
	total, added, seriesAdded, err = app.append(scrapeText3, "application/openmetrics-text", now.Add(2*time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 1, total)
	require.Equal(t, 1, added)
	require.Equal(t, 1, seriesAdded)

	// Verify the new series with __type__="gauge" was appended and the previous bar series without __type__ was marked stale.
	var sawNewBar, sawStaleOldBar bool
	for _, s := range appTest.ResultSamples() {
		if s.T != timestamp.FromTime(now.Add(2*time.Second)) {
			continue
		}
		if labels.Equal(s.L, labels.FromStrings("__name__", "bar", "__type__", "gauge", "instance", "localhost:9090", "job", "test")) && s.V == 3 {
			sawNewBar = true
		}
		if labels.Equal(s.L, labels.FromStrings("__name__", "bar", "instance", "localhost:9090", "job", "test")) && value.IsStaleNaN(s.V) {
			sawStaleOldBar = true
		}
	}
	require.True(t, sawNewBar, "expected new bar series with __type__ label to be appended")
	require.True(t, sawStaleOldBar, "expected old bar series without __type__ label to be marked stale")
	require.Len(t, sl.cache.series, 1)
	require.Len(t, sl.cache.seriesMeta, 1)
	require.Empty(t, sl.cache.droppedSeries)

	// Fourth scrape: when a previously cached series has its metadata change so that metric_relabel_configs
	// drops it, deleteSeries must remove it from series and seriesMeta and add it to droppedSeries.
	scrapeText4 := []byte(`# TYPE bar counter
bar 4
`)
	app = sl.appender()
	total, added, seriesAdded, err = app.append(scrapeText4, "text/plain", now.Add(3*time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 1, total)
	require.Equal(t, 0, added)
	require.Equal(t, 0, seriesAdded)
	require.Equal(t, 11, mutatorCalls)
	require.Empty(t, sl.cache.series)
	require.Empty(t, sl.cache.seriesMeta)
	require.Len(t, sl.cache.droppedSeries, 1)

	// Fifth scrape: the newly dropped series must hit droppedSeries without invoking sampleMutator.
	app = sl.appender()
	total, added, seriesAdded, err = app.append(scrapeText4, "text/plain", now.Add(4*time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 1, total)
	require.Equal(t, 0, added)
	require.Equal(t, 0, seriesAdded)
	require.Equal(t, 11, mutatorCalls)
	require.Len(t, sl.cache.droppedSeries, 1)
}

func TestScrapeLoopMetadataWithoutRelabelRules(t *testing.T) {
	for _, enableTypeAndUnitLabels := range []bool{false, true} {
		for _, typed := range []bool{false, true} {
			t.Run(fmt.Sprintf("typeAndUnitLabels=%v/typed=%v", enableTypeAndUnitLabels, typed), func(t *testing.T) {
				sink := teststorage.NewAppendable()
				target := &Target{labels: labels.EmptyLabels()}
				sl, _ := newTestScrapeLoop(t, withAppendable(sink, true), func(sl *scrapeLoop) {
					sl.enableTypeAndUnitLabels = enableTypeAndUnitLabels
					sl.sampleMutatorWithMetadata = func(l labels.Labels, m metadata.Metadata) (labels.Labels, metadata.Metadata) {
						return mutateSampleLabelsAndMetadata(l, m, target, false, enableTypeAndUnitLabels, nil)
					}
				})
				for step := range 3 {
					body := `foo{__help__="spoof",__type__="counter",__unit__="spoof"} 1` + "\n"
					var wantMeta metadata.Metadata
					wantLabels := labels.FromStrings("__name__", "foo")
					if typed {
						wantMeta = metadata.Metadata{Type: model.MetricTypeGauge, Help: fmt.Sprintf("Real help %d.", step/2)}
						body = "# TYPE foo gauge\n# HELP foo " + wantMeta.Help + "\n" + body
						if enableTypeAndUnitLabels {
							wantLabels = labels.FromStrings("__name__", "foo", "__type__", "gauge")
						}
					}
					app := sl.appender()
					_, added, _, err := app.append([]byte(body), "text/plain", time.Unix(int64(100+step), 0))
					require.NoError(t, err)
					require.NoError(t, app.Commit())
					require.Equal(t, 1, added)
					samples := sink.ResultSamples()
					require.Len(t, samples, step+1)
					testutil.RequireEqual(t, wantLabels, samples[step].L)
					require.True(t, wantMeta.Equals(samples[step].M), "metadata: got %v, want %v", samples[step].M, wantMeta)
				}
			})
		}
	}
}

func TestScrapeLoopMetadataRelabeling(t *testing.T) {
	for _, enableTypeAndUnitLabels := range []bool{false, true} {
		t.Run(fmt.Sprintf("enableTypeAndUnitLabels=%v", enableTypeAndUnitLabels), func(t *testing.T) {
			appTest := teststorage.NewAppendable()
			target := NewTarget(
				labels.FromStrings("instance", "localhost:9090", "job", "test"),
				&config.ScrapeConfig{},
				nil,
				nil,
			)
			rc := []*relabel.Config{
				// Drop dropped_metric_total completely; its metadata should not enter scrapeCache.
				{
					SourceLabels:         model.LabelNames{"__name__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("dropped_metric_total"),
					Replacement:          "$1",
					Action:               relabel.Drop,
					NameValidationScheme: model.UTF8Validation,
				},
				// Drop untyped_drop_me only when its __type__ is empty.
				{
					SourceLabels:         model.LabelNames{"__name__", "__type__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("untyped_drop_me;"),
					Replacement:          "$1",
					Action:               relabel.Drop,
					NameValidationScheme: model.UTF8Validation,
				},
				// Rename old_http_requests_total -> http_requests_total.
				{
					SourceLabels:         model.LabelNames{"__name__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("old_(http_requests_total)"),
					TargetLabel:          "__name__",
					Replacement:          "$1",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				// Infer counter type for untyped *_total metrics.
				{
					SourceLabels:         model.LabelNames{"__name__", "__type__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp(".*_total;"),
					TargetLabel:          "__type__",
					Replacement:          "counter",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				// Infer unit for http_requests_total.
				{
					SourceLabels:         model.LabelNames{"__name__", "__unit__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("http_requests_total;"),
					TargetLabel:          "__unit__",
					Replacement:          "requests",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				// Override help for legacy_untyped_total.
				{
					SourceLabels:         model.LabelNames{"__name__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("legacy_untyped_total"),
					TargetLabel:          "__help__",
					Replacement:          "Synthesized help text.",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				// Ensure labeldrop: __tmp_.* and __(type|unit|help)__ does not drop metadata.
				{
					Regex:                relabel.MustNewRegexp("__(tmp_.*|type__|unit__|help__)"),
					Replacement:          "$1",
					Action:               relabel.LabelDrop,
					NameValidationScheme: model.UTF8Validation,
				},
			}

			var mutatorCalls int
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
				sl.enableTypeAndUnitLabels = enableTypeAndUnitLabels
				sl.mrc = rc
				sl.sampleMutatorWithMetadata = func(l labels.Labels, m metadata.Metadata) (labels.Labels, metadata.Metadata) {
					mutatorCalls++
					return mutateSampleLabelsAndMetadata(l, m, target, false, enableTypeAndUnitLabels, rc)
				}
			})

			scrape1 := []byte(`# TYPE dropped_metric_total counter
# HELP dropped_metric_total should not be cached
dropped_metric_total 10
# TYPE old_http_requests counter
# HELP old_http_requests Total HTTP requests
old_http_requests_total 42
# HELP legacy_untyped Help from family without TYPE
legacy_untyped_total 7
untyped_drop_me 99
untyped_unitless_metric{__type__="gauge",__unit__="bytes",__help__="spoof"} 5
# EOF
`)
			now := time.Now()
			app := sl.appender()
			total, added, seriesAdded, err := app.append(scrape1, "application/openmetrics-text", now)
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			require.Equal(t, 5, total)
			require.Equal(t, 3, added)
			require.Equal(t, 3, seriesAdded)
			require.Equal(t, 5, mutatorCalls)
			require.Len(t, sl.cache.droppedSeries, 2)
			require.Len(t, sl.cache.droppedSeriesMeta, 2)

			// Scrape 2: identical payload to exercise the seriesMeta and droppedSeries cache fast paths.
			app = sl.appender()
			total, added, seriesAdded, err = app.append(scrape1, "application/openmetrics-text", now.Add(time.Second))
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			require.Equal(t, 5, total)
			require.Equal(t, 3, added)
			require.Equal(t, 0, seriesAdded)
			require.Equal(t, 5, mutatorCalls)

			// Scrape 3: untyped_drop_me now exposes # TYPE gauge, so droppedSeries must invalidate and ingest it.
			scrape3 := []byte(`# TYPE old_http_requests counter
# HELP old_http_requests Total HTTP requests
old_http_requests_total 43
# HELP legacy_untyped Help from family without TYPE
legacy_untyped_total 8
# TYPE untyped_drop_me gauge
# HELP untyped_drop_me Now typed as gauge
untyped_drop_me 100
untyped_unitless_metric{__type__="gauge",__unit__="bytes",__help__="spoof"} 6
# EOF
`)
			app = sl.appender()
			total, added, seriesAdded, err = app.append(scrape3, "application/openmetrics-text", now.Add(2*time.Second))
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			require.Equal(t, 4, total)
			require.Equal(t, 4, added)
			require.Equal(t, 1, seriesAdded)
			require.Equal(t, 7, mutatorCalls)
			require.Empty(t, sl.cache.droppedSeries)
			require.Empty(t, sl.cache.droppedSeriesMeta)

			// Dropped metric metadata must not be stored in scrapeCache (#14013).
			_, ok := sl.cache.GetMetadata("dropped_metric_total")
			require.False(t, ok, "expected dropped metric metadata to be absent from scrapeCache")

			// Pre-rename metric family must not be stored under the old name.
			_, ok = sl.cache.GetMetadata("old_http_requests")
			require.False(t, ok, "expected pre-rename metric family to be absent from scrapeCache")

			// Renamed metric family must have its metadata preserved + augmented with unit.
			md, ok := sl.cache.GetMetadata("http_requests")
			require.True(t, ok)
			require.Equal(t, model.MetricTypeCounter, md.Type)
			require.Equal(t, "requests", md.Unit)
			require.Equal(t, "Total HTTP requests", md.Help)

			// Untyped metric had its type and help synthesized under its family name.
			md, ok = sl.cache.GetMetadata("legacy_untyped")
			require.True(t, ok)
			require.Equal(t, model.MetricTypeCounter, md.Type)
			require.Empty(t, md.Unit)
			require.Equal(t, "Synthesized help text.", md.Help)

			// untyped_drop_me must have metadata after Scrape 3 added # TYPE gauge.
			md, ok = sl.cache.GetMetadata("untyped_drop_me")
			require.True(t, ok)
			require.Equal(t, model.MetricTypeGauge, md.Type)
			require.Equal(t, "Now typed as gauge", md.Help)

			// Verify WAL / Appender metadata matches post-relabel metadata, and untyped_unitless_metric
			// did not inherit sticky parser __type__ or __unit__.
			expectedLset1 := labels.FromStrings("__name__", "http_requests_total", "instance", "localhost:9090", "job", "test")
			expectedLset2 := labels.FromStrings("__name__", "legacy_untyped_total", "instance", "localhost:9090", "job", "test")
			expectedLset3 := labels.FromStrings("__name__", "untyped_unitless_metric", "instance", "localhost:9090", "job", "test")
			expectedLset4 := labels.FromStrings("__name__", "untyped_drop_me", "instance", "localhost:9090", "job", "test")
			if enableTypeAndUnitLabels {
				expectedLset1 = labels.FromStrings("__name__", "http_requests_total", "__type__", "counter", "__unit__", "requests", "instance", "localhost:9090", "job", "test")
				expectedLset2 = labels.FromStrings("__name__", "legacy_untyped_total", "__type__", "counter", "instance", "localhost:9090", "job", "test")
				expectedLset4 = labels.FromStrings("__name__", "untyped_drop_me", "__type__", "gauge", "instance", "localhost:9090", "job", "test")
			}
			teststorage.RequireEqual(t, []sample{
				{
					L: expectedLset1,
					M: metadata.Metadata{Type: model.MetricTypeCounter, Unit: "requests", Help: "Total HTTP requests"},
				},
				{
					L: expectedLset2,
					M: metadata.Metadata{Type: model.MetricTypeCounter, Help: "Synthesized help text."},
				},
				{
					L: expectedLset1,
					M: metadata.Metadata{Type: model.MetricTypeCounter, Unit: "requests", Help: "Total HTTP requests"},
				},
				{
					L: expectedLset2,
					M: metadata.Metadata{Type: model.MetricTypeCounter, Help: "Synthesized help text."},
				},
				{
					L: expectedLset1,
					M: metadata.Metadata{Type: model.MetricTypeCounter, Unit: "requests", Help: "Total HTTP requests"},
				},
				{
					L: expectedLset2,
					M: metadata.Metadata{Type: model.MetricTypeCounter, Help: "Synthesized help text."},
				},
				{
					L: expectedLset4,
					M: metadata.Metadata{Type: model.MetricTypeGauge, Help: "Now typed as gauge"},
				},
			}, appTest.ResultMetadata())
			// Verify untyped_unitless_metric was ingested without sticky or target-exposed __type__, __unit__, or __help__ labels.
			_, ok = sl.cache.GetMetadata("untyped_unitless_metric")
			require.False(t, ok, "expected target-exposed metadata labels not to spoof scrapeCache metadata")
			testutil.RequireEqual(t, expectedLset3, appTest.ResultSamples()[2].L)

			// Verify target-exposed __type__, __unit__, and __help__ do not leak into TSDB when metric_relabel_configs do not reference metadata.
			appNoMetaRules := teststorage.NewAppendable()
			rcNoMeta := []*relabel.Config{
				{
					SourceLabels:         model.LabelNames{"__name__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("dropped_metric_total"),
					Replacement:          "$1",
					Action:               relabel.Drop,
					NameValidationScheme: model.UTF8Validation,
				},
			}
			slNoMeta, _ := newTestScrapeLoop(t, withAppendable(appNoMetaRules, true), func(sl *scrapeLoop) {
				sl.enableTypeAndUnitLabels = enableTypeAndUnitLabels
				sl.mrc = rcNoMeta
				sl.sampleMutatorWithMetadata = func(l labels.Labels, m metadata.Metadata) (labels.Labels, metadata.Metadata) {
					return mutateSampleLabelsAndMetadata(l, m, target, false, enableTypeAndUnitLabels, rcNoMeta)
				}
			})
			app = slNoMeta.appender()
			_, _, _, err = app.append([]byte("untyped_unitless_metric{__type__=\"gauge\",__unit__=\"bytes\",__help__=\"spoof\"} 5\n# EOF\n"), "application/openmetrics-text", now)
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			testutil.RequireEqual(t, expectedLset3, appNoMetaRules.ResultSamples()[0].L)

			// Verify an untyped *_total series after a typed family does not overwrite the preceding family's metadata.
			appTypedFamily := teststorage.NewAppendable()
			slTypedFamily, _ := newTestScrapeLoop(t, withAppendable(appTypedFamily, true), func(sl *scrapeLoop) {
				sl.enableTypeAndUnitLabels = enableTypeAndUnitLabels
				sl.mrc = rc
				sl.sampleMutatorWithMetadata = func(l labels.Labels, m metadata.Metadata) (labels.Labels, metadata.Metadata) {
					return mutateSampleLabelsAndMetadata(l, m, target, false, enableTypeAndUnitLabels, rc)
				}
			})
			app = slTypedFamily.appender()
			_, _, _, err = app.append([]byte("# TYPE foo gauge\n# HELP foo Gauge help\nfoo 1\nfoo_total 2\n# EOF\n"), "application/openmetrics-text", now)
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			md, ok = slTypedFamily.cache.GetMetadata("foo")
			require.True(t, ok)
			require.Equal(t, model.MetricTypeGauge, md.Type)
			require.Equal(t, "Gauge help", md.Help)

			md, ok = slTypedFamily.cache.GetMetadata("foo_total")
			require.True(t, ok)
			require.Equal(t, model.MetricTypeCounter, md.Type)
			require.Empty(t, md.Help)

			// Verify relabel rules can read (e.g. truncate) and clear (__help__/__unit__ = "") metadata
			// from an untyped pre-relabel family when setting __type__ makes the series match that family,
			// while leaving suffixed series that do not match the family untyped and metadata-free.
			appUntypedFamily := teststorage.NewAppendable()
			rcUntypedFamily := []*relabel.Config{
				{
					SourceLabels:         model.LabelNames{"__name__", "__type__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp(".*_total;"),
					TargetLabel:          "__type__",
					Replacement:          "counter",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				{
					SourceLabels:         model.LabelNames{"__name__", "__help__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("trunc_seconds_total;(.{9}).*"),
					TargetLabel:          "__help__",
					Replacement:          "$1",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				{
					SourceLabels:         model.LabelNames{"__name__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("cleared_bytes_total"),
					TargetLabel:          "__help__",
					Replacement:          "",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				{
					SourceLabels:         model.LabelNames{"__name__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("cleared_bytes_total"),
					TargetLabel:          "__unit__",
					Replacement:          "",
					Action:               relabel.Replace,
					NameValidationScheme: model.UTF8Validation,
				},
				{
					SourceLabels:         model.LabelNames{"__name__", "__unit__"},
					Separator:            ";",
					Regex:                relabel.MustNewRegexp("dropped_seconds_total;seconds"),
					Replacement:          "$1",
					Action:               relabel.Drop,
					NameValidationScheme: model.UTF8Validation,
				},
			}
			slUntypedFamily, _ := newTestScrapeLoop(t, withAppendable(appUntypedFamily, true), func(sl *scrapeLoop) {
				sl.enableTypeAndUnitLabels = enableTypeAndUnitLabels
				sl.mrc = rcUntypedFamily
				sl.sampleMutatorWithMetadata = func(l labels.Labels, m metadata.Metadata) (labels.Labels, metadata.Metadata) {
					return mutateSampleLabelsAndMetadata(l, m, target, false, enableTypeAndUnitLabels, rcUntypedFamily)
				}
			})
			untypedPayload := []byte(`# HELP trunc_seconds Very long help string
# UNIT trunc_seconds seconds
trunc_seconds_total 10
# HELP cleared_bytes Help to be cleared
# UNIT cleared_bytes bytes
cleared_bytes_total 20
# HELP dropped_seconds Should be dropped by unit
# UNIT dropped_seconds seconds
dropped_seconds_total 30
# HELP unrelated_seconds Unrelated help
# UNIT unrelated_seconds seconds
unrelated_seconds 1
unrelated_seconds_bucket 2
# EOF
`)
			app = slUntypedFamily.appender()
			_, _, _, err = app.append(untypedPayload, "application/openmetrics-text", now)
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			md, ok = slUntypedFamily.cache.GetMetadata("trunc_seconds")
			require.True(t, ok)
			require.Equal(t, MetricMetadata{
				MetricFamily: "trunc_seconds",
				Type:         model.MetricTypeCounter,
				Unit:         "seconds",
				Help:         "Very long",
			}, md)

			md, ok = slUntypedFamily.cache.GetMetadata("cleared_bytes")
			require.True(t, ok)
			require.Equal(t, MetricMetadata{
				MetricFamily: "cleared_bytes",
				Type:         model.MetricTypeCounter,
			}, md)
			if enableTypeAndUnitLabels {
				require.Equal(t, "seconds", appUntypedFamily.ResultSamples()[0].L.Get(model.MetricUnitLabel))
				require.Empty(t, appUntypedFamily.ResultSamples()[1].L.Get(model.MetricUnitLabel))
				require.Empty(t, appUntypedFamily.ResultSamples()[3].L.Get(model.MetricUnitLabel))
			}

			_, ok = slUntypedFamily.cache.GetMetadata("dropped_seconds")
			require.False(t, ok)

			_, ok = slUntypedFamily.cache.GetMetadata("unrelated_seconds_bucket")
			require.False(t, ok)
		})
	}
}

func TestScrapeLoopSeriesAdded(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopSeriesAdded(t, appV2)
	})
}

func testScrapeLoopSeriesAdded(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2))

	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("test_metric 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 1, total)
	require.Equal(t, 1, added)
	require.Equal(t, 1, seriesAdded)

	app = sl.appender()
	total, added, seriesAdded, err = app.append([]byte("test_metric 1\n"), "text/plain", time.Time{})
	require.NoError(t, app.Commit())
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, 1, added)
	require.Equal(t, 0, seriesAdded)
}

func TestScrapeLoopAppendOpenMetrics2(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendOpenMetrics2(t, appV2)
	})
}

func testScrapeLoopAppendOpenMetrics2(t *testing.T, appV2 bool) {
	const body = "# TYPE test_metric gauge\ntest_metric 1\n# EOF\n"

	for _, contentType := range []string{
		"application/openmetrics-text; version=2.0.0",
		"application/openmetrics-text; version=2.0.0-rc",
	} {
		t.Run(contentType, func(t *testing.T) {
			t.Run("enabled", func(t *testing.T) {
				sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
					sl.enableOpenMetrics2 = true
				})

				app := sl.appender()
				total, added, seriesAdded, err := app.append([]byte(body), contentType, time.Time{})
				require.NoError(t, err)
				require.NoError(t, app.Commit())
				require.Equal(t, 1, total)
				require.Equal(t, 1, added)
				require.Equal(t, 1, seriesAdded)
			})

			// TODO(r.bizos): drop this subtest when OM2 is GA and the feature flag is gone.
			t.Run("disabled", func(t *testing.T) {
				sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2))

				app := sl.appender()
				_, _, _, err := app.append([]byte(body), contentType, time.Time{})
				require.ErrorContains(t, err, "the openmetrics2 feature flag is not enabled")
			})

			// TODO(r.bizos): drop this subtest when OM2 is GA and the feature flag is gone.
			t.Run("disabled falls back", func(t *testing.T) {
				sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
					sl.fallbackScrapeProtocol = "text/plain"
				})

				app := sl.appender()
				total, added, _, err := app.append([]byte("test_metric 1\n"), contentType, time.Time{})
				require.NoError(t, err)
				require.NoError(t, app.Commit())
				require.Equal(t, 1, total)
				require.Equal(t, 1, added)
			})
		})
	}
}

func TestScrapeLoopFailWithInvalidLabelsAfterRelabel(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopFailWithInvalidLabelsAfterRelabel(t, appV2)
	})
}

func testScrapeLoopFailWithInvalidLabelsAfterRelabel(t *testing.T, appV2 bool) {
	target := &Target{
		labels: labels.FromStrings("pod_label_invalid_012\xff", "test"),
	}
	relabelConfig := []*relabel.Config{{
		Action:               relabel.LabelMap,
		Regex:                relabel.MustNewRegexp("pod_label_invalid_(.+)"),
		Separator:            ";",
		Replacement:          "$1",
		NameValidationScheme: model.UTF8Validation,
	}}
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
		sl.sampleMutator = func(l labels.Labels) labels.Labels {
			return mutateSampleLabels(l, target, true, relabelConfig)
		}
	})

	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("test_metric 1\n"), "text/plain", time.Time{})
	require.ErrorContains(t, err, "invalid metric name or label names")
	require.NoError(t, app.Rollback())
	require.Equal(t, 1, total)
	require.Equal(t, 0, added)
	require.Equal(t, 0, seriesAdded)
}

func TestScrapeLoopFailLegacyUnderUTF8(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopFailLegacyUnderUTF8(t, appV2)
	})
}

func testScrapeLoopFailLegacyUnderUTF8(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
		sl.validationScheme = model.LegacyValidation
	})

	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("{\"test.metric\"} 1\n"), "text/plain", time.Time{})
	require.ErrorContains(t, err, "invalid metric name or label names")
	require.NoError(t, app.Rollback())
	require.Equal(t, 1, total)
	require.Equal(t, 0, added)
	require.Equal(t, 0, seriesAdded)

	// When scrapeloop has validation set to UTF-8, the metric is allowed.
	sl, _ = newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
		sl.validationScheme = model.UTF8Validation
	})

	app = sl.appender()
	total, added, seriesAdded, err = app.append([]byte("{\"test.metric\"} 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, 1, added)
	require.Equal(t, 1, seriesAdded)
}

func readTextParseTestMetrics(t testing.TB) []byte {
	t.Helper()
	return readTextParseTestdata(t, "alltypes.237mfs.prom.txt")
}

// readTextParseTestdata reads a file from model/textparse/testdata.
func readTextParseTestdata(t testing.TB, file string) []byte {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("..", "model", "textparse", "testdata", file))
	if err != nil {
		t.Fatal(err)
	}

	// Replace all Carriage Return chars that appear when testing on windows.
	return bytes.ReplaceAll(b, []byte{'\r'}, nil)
}

func makeTestMetricFamily(n int, name, typ string) []byte {
	sb := bytes.Buffer{}
	_, _ = fmt.Fprintf(&sb, "# TYPE %s %s\n", name, typ)
	_, _ = fmt.Fprintf(&sb, "# HELP %s help text\n", name)
	for i := range n {
		_, _ = fmt.Fprintf(&sb, "%s{foo=\"%d\",bar=\"%d\"} 1\n", name, i, i*100)
	}
	sb.WriteString("# EOF\n")
	return sb.Bytes()
}

func makeTestGauges(n int) []byte {
	return makeTestMetricFamily(n, "metric_a", "gauge")
}

func makeTestCounters(n int) []byte {
	return makeTestMetricFamily(n, "metric_b", "counter")
}

func makeTestFloatHistograms(n int) []byte {
	var sb strings.Builder
	sb.WriteString(`name: "test_float_hist"
help: "test help"
type: HISTOGRAM
`)
	for i := range n {
		_, _ = fmt.Fprintf(&sb, `metric: <
  label: < name: "foo" value: "%d" >
  label: < name: "bar" value: "%d" >
  histogram: <
    schema: 3
    sample_count_float: 3.0
    sample_sum: 5.0
    positive_span: <
      offset: 0
      length: 2
    >
    positive_count: 1.0
    positive_count: 2.0
  >
>
`, i, i*100)
	}
	buf := &bytes.Buffer{}
	if err := textToProto(sb.String(), buf); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func makeTestHistogramsWithExemplars(n int) []byte {
	sb := bytes.Buffer{}
	for i := range n {
		sb.WriteString(strings.ReplaceAll(`# HELP rpc_durations_histogram%d_seconds RPC latency distributions.
# TYPE rpc_durations_histogram%d_seconds histogram
rpc_durations_histogram%d_seconds_bucket{le="-0.00099"} 0
rpc_durations_histogram%d_seconds_bucket{le="-0.00089"} 1 # {dummyID="1242"} -0.00091 1.7268398142239082e+09
rpc_durations_histogram%d_seconds_bucket{le="-0.0007899999999999999"} 1 # {dummyID="17783"} -0.0003825067330956884 1.7268398142239082e+09
rpc_durations_histogram%d_seconds_bucket{le="-0.0006899999999999999"} 2 # {dummyID="17783"} -0.0003825067330956884 1.7268398142239082e+09
rpc_durations_histogram%d_seconds_bucket{le="-0.0005899999999999998"} 3 # {dummyID="17783"} -0.0003825067330956884 1.7268398142239082e+09
rpc_durations_histogram%d_seconds_bucket{le="-0.0004899999999999998"} 4 # {dummyID="17783"} -0.0003825067330956884 1.7268398142239082e+09
rpc_durations_histogram%d_seconds_bucket{le="-0.0003899999999999998"} 5 # {dummyID="17783"} -0.0003825067330956884 1.7268398142239082e+09
rpc_durations_histogram%d_seconds_bucket{le="-0.0002899999999999998"} 6 # {dummyID="17783"} -0.0003825067330956884 1.7268398142239082e+09
rpc_durations_histogram%d_seconds_bucket{le="-0.0001899999999999998"} 7 # {dummyID="84741"} -0.00020178290006788965 1.726839814829977e+09
rpc_durations_histogram%d_seconds_bucket{le="-8.999999999999979e-05"} 7
rpc_durations_histogram%d_seconds_bucket{le="1.0000000000000216e-05"} 8 # {dummyID="19206"} -4.6156147425468016e-05 1.7268398151337721e+09
rpc_durations_histogram%d_seconds_bucket{le="0.00011000000000000022"} 9 # {dummyID="3974"} 9.528436760156754e-05 1.726839814526797e+09
rpc_durations_histogram%d_seconds_bucket{le="0.00021000000000000023"} 11 # {dummyID="29640"} 0.00017459624183458996 1.7268398139220061e+09
rpc_durations_histogram%d_seconds_bucket{le="0.0003100000000000002"} 15 # {dummyID="9818"} 0.0002791130914009552 1.7268398149821382e+09
rpc_durations_histogram%d_seconds_bucket{le="0.0004100000000000002"} 15
rpc_durations_histogram%d_seconds_bucket{le="0.0005100000000000003"} 15
rpc_durations_histogram%d_seconds_bucket{le="0.0006100000000000003"} 15
rpc_durations_histogram%d_seconds_bucket{le="0.0007100000000000003"} 15
rpc_durations_histogram%d_seconds_bucket{le="0.0008100000000000004"} 15
rpc_durations_histogram%d_seconds_bucket{le="0.0009100000000000004"} 15
rpc_durations_histogram%d_seconds_bucket{le="+Inf"} 15
rpc_durations_histogram%d_seconds_sum -8.452185437166741e-05
rpc_durations_histogram%d_seconds_count 15
rpc_durations_histogram%d_seconds_created 1.726839813016302e+09
`, "%d", strconv.Itoa(i)))
	}
	sb.WriteString("# EOF\n")
	return sb.Bytes()
}

// promTextToProto converts Prometheus text to proto.
// Given expfmt decoding limitations, it does not support OpenMetrics fully (e.g. exemplars).
func promTextToProto(tb testing.TB, text []byte) []byte {
	tb.Helper()

	p := expfmt.NewTextParser(model.UTF8Validation)
	fams, err := p.TextToMetricFamilies(bytes.NewReader(text))
	if err != nil {
		tb.Fatal("TextToMetricFamilies:", err)
	}
	// Order by name for the deterministic tests.
	var names []string
	for n := range fams {
		names = append(names, n)
	}
	sort.Strings(names)

	buf := bytes.Buffer{}
	for _, n := range names {
		o, err := proto.Marshal(fams[n])
		if err != nil {
			tb.Fatal(err)
		}

		// Write first length, then binary protobuf.
		varintBuf := binary.AppendUvarint(nil, uint64(len(o)))
		buf.Write(varintBuf)
		buf.Write(o)
	}
	return buf.Bytes()
}

func TestPromTextToProto(t *testing.T) {
	metricsText := readTextParseTestMetrics(t)
	// On windows \r is added when reading, but parsers do not support this. Kill it.
	metricsText = bytes.ReplaceAll(metricsText, []byte("\r"), nil)

	metricsProto := promTextToProto(t, metricsText)
	d := expfmt.NewDecoder(bytes.NewReader(metricsProto), expfmt.NewFormat(expfmt.TypeProtoDelim))

	var got []string
	for {
		mf := &dto.MetricFamily{}
		if err := d.Decode(mf); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		got = append(got, mf.GetName())
	}
	require.Len(t, got, 237)
	// Check a few to see if those are not dups.
	require.Equal(t, "go_gc_cycles_automatic_gc_cycles_total", got[0])
	require.Equal(t, "prometheus_sd_kuma_fetch_duration_seconds", got[128])
	require.Equal(t, "promhttp_metric_handler_requests_total", got[236])
}

func promTextToOM2(tb testing.TB, text []byte) []byte {
	tb.Helper()

	p := expfmt.NewTextParser(model.UTF8Validation)
	fams, err := p.TextToMetricFamilies(bytes.NewReader(text))
	if err != nil {
		tb.Fatal("TextToMetricFamilies:", err)
	}
	// Order by name for the deterministic tests.
	var names []string
	for n := range fams {
		names = append(names, n)
	}
	sort.Strings(names)

	buf := bytes.Buffer{}
	for _, n := range names {
		if _, err := expfmt.MetricFamilyToOpenMetrics20(&buf, fams[n]); err != nil {
			tb.Fatal(err)
		}
	}
	if _, err := expfmt.FinalizeOpenMetrics(&buf); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}

// benchFormatCase is one scrape payload of a benchDataset in a given exposition format.
type benchFormatCase struct {
	name        string
	contentType string
	parsable    []byte
}

// benchDataset is a BenchmarkScrapeLoopAppend dataset: the same metrics in one
// or more exposition formats.
type benchDataset struct {
	name          string
	cases         []benchFormatCase
	convertToNHCB bool
}

// allFormatCases exposes promText as Prometheus text and OM 1.0 text, and
// converts it to protobuf and OM 2.0 text, so every format carries the same samples.
func allFormatCases(tb testing.TB, promText []byte) []benchFormatCase {
	tb.Helper()
	return []benchFormatCase{
		{name: "PromText", contentType: "text/plain", parsable: promText},
		{name: "OMText", contentType: "application/openmetrics-text", parsable: promText},
		{name: "OMText2", contentType: "application/openmetrics-text; version=2.0.0", parsable: promTextToOM2(tb, promText)},
		{name: "PromProto", contentType: "application/vnd.google.protobuf", parsable: promTextToProto(tb, promText)},
	}
}

// prometheusOMFormatCases is a real Prometheus server /metrics page
// (prometheus.demo.prometheus.io) as OM 1.0 with _created lines for every
// counter, summary and histogram, and the same metrics as OM 2.0 with the
// start timestamps inline (st@). Both files were generated with expfmt from the
// same families, with the created timestamp set to process_start_time_seconds.
func prometheusOMFormatCases(tb testing.TB) []benchFormatCase {
	tb.Helper()
	return []benchFormatCase{
		{name: "OMText", contentType: "application/openmetrics-text", parsable: readTextParseTestdata(tb, "prometheus.om1.txt")},
		{name: "OMText2", contentType: "application/openmetrics-text; version=2.0.0", parsable: readTextParseTestdata(tb, "prometheus.om2.txt")},
	}
}

func benchDatasets(tb testing.TB) []benchDataset {
	tb.Helper()
	return []benchDataset{
		{name: "1Fam2000Gauges", cases: allFormatCases(tb, makeTestGauges(2000))},                // ~68.1 KB, ~77.9 KB in proto, ~72.1 KB in OM2.
		{name: "265FamsPrometheus", cases: prometheusOMFormatCases(tb)},                          // ~253.4 KB in OM1 (with _created), ~120.4 KB in OM2.
		{name: "265FamsPrometheusNHCB", cases: prometheusOMFormatCases(tb), convertToNHCB: true}, // ~253.4 KB in OM1 (with _created), ~120.4 KB in OM2.
	}
}

// TestBenchDatasets checks that every format of a benchmark dataset appends the
// same number of samples, so BenchmarkScrapeLoopAppend compares equal work.
func TestBenchDatasets(t *testing.T) {
	for _, data := range benchDatasets(t) {
		t.Run(data.name, func(t *testing.T) {
			var want int
			for i, tc := range data.cases {
				appTest := teststorage.NewAppendable()
				sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
					sl.enableNativeHistogramScraping = true
					sl.convertClassicHistToNHCB = data.convertToNHCB
					sl.alwaysScrapeClassicHist = false
					sl.enableOpenMetrics2 = true
				})
				app := sl.appender()
				total, added, seriesAdded, err := app.append(tc.parsable, tc.contentType, time.Now())
				require.NoError(t, err)
				require.NoError(t, app.Commit())
				got := len(appTest.ResultSamples())
				t.Logf("fmt=%s: bytes=%d total=%d added=%d seriesAdded=%d samples=%d", tc.name, len(tc.parsable), total, added, seriesAdded, got)
				if i == 0 {
					want = got
					continue
				}
				require.Equal(t, want, got, "sample count mismatch between %s and %s", data.cases[0].name, tc.name)
			}
		})
	}
}

func seriesPerHistogramFor100HistsWithExemplars(appV2 bool) int {
	if appV2 {
		// AppenderV2 with parseST enabled, uses _created lines for ST instead of samples.
		return 23
	}
	return 24
}

// TestScrapeLoopAppend_WithStorage tests appends and storage integration for the
// large input files that are also used in benchmarks.
func TestScrapeLoopAppend_WithStorage(t *testing.T) {
	ts := time.Now()

	for _, appV2 := range []bool{false, true} {
		for _, tc := range []struct {
			name         string
			parsableText []byte

			expectedSamplesLen  int
			testAppendedSamples func(t *testing.T, committed []sample)
			testExemplars       func(t *testing.T, er []exemplar.QueryResult)
		}{
			{
				name:         "1Fam2000Gauges",
				parsableText: makeTestGauges(2000),

				expectedSamplesLen: 2000,
				testAppendedSamples: func(t *testing.T, committed []sample) {
					var expectedMF string
					if appV2 {
						expectedMF = "metric_a" // Only AppenderV2 supports metric family passing.
					}
					// Verify a few samples.
					testutil.RequireEqual(t, sample{
						MF: expectedMF,
						M:  metadata.Metadata{Type: model.MetricTypeGauge, Help: "help text"},
						L:  labels.FromStrings(model.MetricNameLabel, "metric_a", "foo", "0", "bar", "0"), V: 1, T: timestamp.FromTime(ts),
					}, committed[0])
					testutil.RequireEqual(t, sample{
						MF: expectedMF,
						M:  metadata.Metadata{Type: model.MetricTypeGauge, Help: "help text"},
						L:  labels.FromStrings(model.MetricNameLabel, "metric_a", "foo", "1245", "bar", "124500"), V: 1, T: timestamp.FromTime(ts),
					}, committed[1245])
					testutil.RequireEqual(t, sample{
						MF: expectedMF,
						M:  metadata.Metadata{Type: model.MetricTypeGauge, Help: "help text"},
						L:  labels.FromStrings(model.MetricNameLabel, "metric_a", "foo", "1999", "bar", "199900"), V: 1, T: timestamp.FromTime(ts),
					}, committed[len(committed)-1])
				},
			},
			{
				name:         "237FamsAllTypes",
				parsableText: readTextParseTestMetrics(t),

				expectedSamplesLen: 1857,
				testAppendedSamples: func(t *testing.T, committed []sample) {
					// Verify a few samples.
					testutil.RequireEqual(t, sample{
						MF: func() string {
							if !appV2 {
								return ""
							}
							return "go_gc_gomemlimit_bytes"
						}(),
						M: metadata.Metadata{Type: model.MetricTypeGauge, Help: "Go runtime memory limit configured by the user, otherwise math.MaxInt64. This value is set by the GOMEMLIMIT environment variable, and the runtime/debug.SetMemoryLimit function. Sourced from /gc/gomemlimit:bytes"},
						L: labels.FromStrings(model.MetricNameLabel, "go_gc_gomemlimit_bytes"), V: 9.03676723e+08, T: timestamp.FromTime(ts),
					}, committed[11])
					testutil.RequireEqual(t, sample{
						MF: func() string {
							if !appV2 {
								return "" // Only AppenderV2 supports metric family passing.
							}
							return "prometheus_http_request_duration_seconds"
						}(),
						M: metadata.Metadata{Type: model.MetricTypeHistogram, Help: "Histogram of latencies for HTTP requests."},
						L: labels.FromStrings(model.MetricNameLabel, "prometheus_http_request_duration_seconds_bucket", "handler", "/api/v1/query_range", "le", "120.0"), V: 118157, T: timestamp.FromTime(ts),
					}, committed[448])
					testutil.RequireEqual(t, sample{
						MF: func() string {
							if !appV2 {
								return "" // Only AppenderV2 supports metric family passing.
							}
							return "promhttp_metric_handler_requests_total"
						}(),
						M: metadata.Metadata{Type: model.MetricTypeCounter, Help: "Total number of scrapes by HTTP status code."},
						L: labels.FromStrings(model.MetricNameLabel, "promhttp_metric_handler_requests_total", "code", "503"), V: 0, T: timestamp.FromTime(ts),
					}, committed[len(committed)-1])
				},
			},
			{
				name:         "100HistsWithExemplars",
				parsableText: makeTestHistogramsWithExemplars(100),

				expectedSamplesLen: seriesPerHistogramFor100HistsWithExemplars(appV2) * 100,
				testAppendedSamples: func(t *testing.T, committed []sample) {
					st := int64(0)
					if appV2 {
						st = 1726839813016
					}

					// Verify a few samples.
					m := metadata.Metadata{Type: model.MetricTypeHistogram, Help: "RPC latency distributions."}
					testutil.RequireEqual(t, sample{
						MF: func() string {
							if !appV2 {
								return "" // Only AppenderV2 supports metric family passing.
							}
							return "rpc_durations_histogram0_seconds"
						}(),
						M: m, L: labels.FromStrings(model.MetricNameLabel, "rpc_durations_histogram0_seconds_bucket", "le", "0.0003100000000000002"), V: 15, ST: st, T: timestamp.FromTime(ts),
						ES: []exemplar.Exemplar{
							{Labels: labels.FromStrings("dummyID", "9818"), Value: 0.0002791130914009552, Ts: 1726839814982, HasTs: true},
						},
					}, committed[13])
					testutil.RequireEqual(t, sample{
						MF: func() string {
							if !appV2 {
								return "" // Only AppenderV2 supports metric family passing.
							}
							return "rpc_durations_histogram49_seconds"
						}(),
						M: m, L: labels.FromStrings(model.MetricNameLabel, "rpc_durations_histogram49_seconds_sum"), V: -8.452185437166741e-05, ST: st, T: timestamp.FromTime(ts),
					}, committed[seriesPerHistogramFor100HistsWithExemplars(appV2)*49+21])

					if !appV2 {
						// This series does not have metadata, nor metric family, because of isSeriesPartOfFamily bug and OpenMetric 1.0 limitations around _created series.
						// TODO(bwplotka): Fix with https://github.com/prometheus/prometheus/issues/17900
						testutil.RequireEqual(t, sample{
							L: labels.FromStrings(model.MetricNameLabel, "rpc_durations_histogram99_seconds_created"), V: 1.726839813016302e+09, T: timestamp.FromTime(ts),
						}, committed[len(committed)-1])
					} else {
						testutil.RequireEqual(t, sample{
							MF: "rpc_durations_histogram99_seconds",
							M:  m, L: labels.FromStrings(model.MetricNameLabel, "rpc_durations_histogram99_seconds_count"), V: 15, ST: st, T: timestamp.FromTime(ts),
						}, committed[len(committed)-1])
					}
				},
				testExemplars: func(t *testing.T, er []exemplar.QueryResult) {
					// 12 out of 23/24 histogram series have exemplars.
					require.Len(t, er, 12*100)
					testutil.RequireEqual(t, exemplar.QueryResult{
						SeriesLabels: labels.FromStrings(model.MetricNameLabel, "rpc_durations_histogram0_seconds_bucket", "le", "0.0003100000000000002"),
						Exemplars: []exemplar.Exemplar{
							{Labels: labels.FromStrings("dummyID", "9818"), Value: 0.0002791130914009552, Ts: 1726839814982, HasTs: true},
						},
					}, er[10])
					testutil.RequireEqual(t, exemplar.QueryResult{
						SeriesLabels: labels.FromStrings(model.MetricNameLabel, "rpc_durations_histogram9_seconds_bucket", "le", "1.0000000000000216e-05"),
						Exemplars: []exemplar.Exemplar{
							{Labels: labels.FromStrings("dummyID", "19206"), Value: -4.6156147425468016e-05, Ts: 1726839815133, HasTs: true},
						},
					}, er[len(er)-1])
				},
			},
		} {
			t.Run(fmt.Sprintf("appV2=%v/data=%v", appV2, tc.name), func(t *testing.T) {
				s := teststorage.New(t, func(opt *tsdb.Options) {
					opt.EnableMetadataWALRecords = true
				})

				appTest := teststorage.NewAppendable().Then(s)
				sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))
				app := sl.appender()

				_, _, _, err := app.append(tc.parsableText, "application/openmetrics-text", ts)
				require.NoError(t, err)
				require.NoError(t, app.Commit())

				// Check the recorded samples on the Appender layer.
				require.Nil(t, appTest.PendingSamples())
				require.Nil(t, appTest.RolledbackSamples())

				got := appTest.ResultSamples()
				require.Len(t, got, tc.expectedSamplesLen)
				tc.testAppendedSamples(t, got)

				// Check basic storage stats.
				stats := s.Head().Stats(model.MetricNameLabel, 2000)
				require.Equal(t, tc.expectedSamplesLen, int(stats.NumSeries))

				// Check exemplars.
				eq, err := s.ExemplarQuerier(t.Context())
				require.NoError(t, err)

				er, err := eq.Select(math.MinInt64, math.MaxInt64, nil)
				require.NoError(t, err)

				if tc.testExemplars != nil {
					tc.testExemplars(t, er)
				} else {
					// Expect no exemplars.
					require.Empty(t, er, "%v is not empty", er)
				}
			})
		}
	}
}

func TestScrapeLoopAppend_StartTimeSynthesis(t *testing.T) {
	ts := time.Now()

	requireSample := func(t *testing.T, s teststorage.Sample, name string, val float64, ts, st int64, isNaN bool) {
		t.Helper()
		require.Equal(t, name, s.L.Get(model.MetricNameLabel))
		require.Equal(t, ts, s.T)
		if isNaN {
			require.True(t, value.IsStaleNaN(s.V))
		} else {
			require.Equal(t, val, s.V)
		}
		require.Equal(t, st, s.ST)
	}

	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.parseST = true
	})

	// First Scrape: anchor the start time, append is skipped.
	scrapeA := []byte(`# TYPE test_metric counter
test_metric 10
# TYPE test_gauge gauge
test_gauge 10
# EOF
`)
	app := sl.appender()
	_, _, _, err := app.append(scrapeA, "application/openmetrics-text", ts)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Gauge should have 1 point, Counter should be skipped.
	got := appTest.ResultSamples()
	require.Len(t, got, 1)
	requireSample(t, got[0], "test_gauge", 10, timestamp.FromTime(ts), 0, false)

	// Second Scrape: Counter should yield 1 point with delta = 5, and ST = ts.
	ts2 := ts.Add(time.Second)
	scrapeB := []byte(`# TYPE test_metric counter
test_metric 15
# TYPE test_gauge gauge
test_gauge 12
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeB, "application/openmetrics-text", ts2)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	require.Len(t, got, 3)
	requireSample(t, got[0], "test_gauge", 10, timestamp.FromTime(ts), 0, false)
	requireSample(t, got[1], "test_metric", 5, timestamp.FromTime(ts2), timestamp.FromTime(ts), false)
	requireSample(t, got[2], "test_gauge", 12, timestamp.FromTime(ts2), 0, false)

	// Third Scrape: Simulate a Reset (value drops from 15 to 4).
	ts3 := ts2.Add(time.Second)
	scrapeC := []byte(`# TYPE test_metric counter
test_metric 4
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeC, "application/openmetrics-text", ts3)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	require.Len(t, got, 5)
	requireSample(t, got[3], "test_metric", 4, timestamp.FromTime(ts3), timestamp.FromTime(ts3)-1, false)
	requireSample(t, got[4], "test_gauge", 0, timestamp.FromTime(ts3), 0, true)

	// Fourth Scrape: Counter provides an explicit ST via _created. Synthesis is skipped. The cache is cleared.
	tsD := ts3.Add(time.Second)
	scrapeD := []byte(`# TYPE test_metric counter
test_metric 20
test_metric_created 1726839813.016
# TYPE test_gauge gauge
test_gauge 15
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeD, "application/openmetrics-text", tsD)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	require.Len(t, got, 7)
	requireSample(t, got[5], "test_metric", 20, timestamp.FromTime(tsD), 1726839813016, false)
	requireSample(t, got[6], "test_gauge", 15, timestamp.FromTime(tsD), 0, false)

	// Fifth Scrape: No explicit ST provided. Since Scrape D reset the cache, this is a fresh start and is skipped.
	tsE := tsD.Add(time.Second)
	scrapeE := []byte(`# TYPE test_metric counter
test_metric 25
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeE, "application/openmetrics-text", tsE)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	require.Len(t, got, 8)
	requireSample(t, got[7], "test_gauge", 0, timestamp.FromTime(tsE), 0, true)

	// Sixth Scrape: No explicit ST provided. Second sample after fresh start.
	tsF := tsE.Add(time.Second)
	scrapeF := []byte(`# TYPE test_metric counter
test_metric 32
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeF, "application/openmetrics-text", tsF)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	require.Len(t, got, 9)
	requireSample(t, got[8], "test_metric", 7, timestamp.FromTime(tsF), timestamp.FromTime(tsE), false)

	// Seventh & Eighth Scrapes: with metric_relabel_configs enabled, verify ST synthesis uses cached
	// seriesMeta and resets ce.st when metadata/relabeling changes the series label set.
	sl.mrc = []*relabel.Config{{
		SourceLabels:         model.LabelNames{"__name__"},
		Separator:            ";",
		Regex:                relabel.MustNewRegexp("(.*)"),
		TargetLabel:          "__name__",
		Replacement:          "$1",
		Action:               relabel.Replace,
		NameValidationScheme: model.UTF8Validation,
	}}
	tsG := tsF.Add(time.Second)
	scrapeG := []byte(`# TYPE test_metric counter
test_metric 40
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeG, "application/openmetrics-text", tsG)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()
	require.Len(t, got, 10)
	requireSample(t, got[9], "test_metric", 15, timestamp.FromTime(tsG), timestamp.FromTime(tsE), false)

	// Enabling enableTypeAndUnitLabels changes the post-relabel label set (__type__="counter"),
	// which must reset ce.st and re-anchor start time on the new series.
	sl.enableTypeAndUnitLabels = true
	tsH := tsG.Add(time.Second)
	scrapeH := []byte(`# TYPE test_metric counter
# HELP test_metric counter help
test_metric 50
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeH, "application/openmetrics-text", tsH)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// New series anchors at tsH (append skipped), while old series without __type__ gets a stale marker.
	got = appTest.ResultSamples()
	require.Len(t, got, 11)
	requireSample(t, got[10], "test_metric", 0, timestamp.FromTime(tsH), 0, true)

	tsI := tsH.Add(time.Second)
	scrapeI := []byte(`# TYPE test_metric counter
# HELP test_metric counter help
test_metric 55
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeI, "application/openmetrics-text", tsI)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()
	require.Len(t, got, 12)
	requireSample(t, got[11], "test_metric", 5, timestamp.FromTime(tsI), timestamp.FromTime(tsH), false)
}

func TestScrapeLoopAppend_StartTimeSynthesis_WithSTStorage(t *testing.T) {
	ts := time.Now()

	s := teststorage.New(t, func(opt *tsdb.Options) {
		opt.EnableSTStorage = true
		opt.FloatChunkEncoding = chunkenc.EncXOR2
		opt.EnableHistogramSTEncoding = true
	})

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.parseST = true
	})

	// First Scrape: anchor the start time, append is skipped.
	scrapeA := []byte(`# TYPE test_metric counter
test_metric 10
# EOF
`)
	app := sl.appender()
	_, _, _, err := app.append(scrapeA, "application/openmetrics-text", ts)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Second Scrape: Counter should yield 1 point with delta = 5, and ST = ts.
	ts2 := ts.Add(time.Second)
	scrapeB := []byte(`# TYPE test_metric counter
test_metric 15
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeB, "application/openmetrics-text", ts2)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Verify via querier that ST is actually stored.
	q, err := tsdb.NewBlockQuerier(s.Head(), math.MinInt64, math.MaxInt64)
	require.NoError(t, err)
	defer q.Close()

	ss := q.Select(t.Context(), false, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "test_metric"))
	require.True(t, ss.Next())
	series := ss.At()
	require.NoError(t, ss.Err())

	seriesIt := series.Iterator(nil)
	require.Equal(t, chunkenc.ValFloat, seriesIt.Next())

	// Check sample value and timestamp
	tVal, vVal := seriesIt.At()
	require.Equal(t, timestamp.FromTime(ts2), tVal)
	require.Equal(t, 5.0, vVal)

	// Check Start Timestamp
	st := seriesIt.AtST()
	require.Equal(t, timestamp.FromTime(ts), st)
	require.Equal(t, chunkenc.ValNone, seriesIt.Next())
}

func TestScrapeLoopAppend_StartTimeSynthesis_OutOfOrder(t *testing.T) {
	ts := time.Now()

	s := teststorage.New(t)
	// Simulate OOO error for "test_metric" on the second scrape.
	var returnOOO bool
	appTest := teststorage.NewAppendable().WithErrs(
		func(ls labels.Labels) error {
			if returnOOO && ls.Get(model.MetricNameLabel) == "test_metric" {
				return storage.ErrOutOfOrderSample
			}
			return nil
		}, nil, nil,
	).Then(s)

	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.parseST = true
	})

	// First Scrape: anchor the start time, append is skipped.
	scrapeA := []byte(`# TYPE test_metric counter
test_metric 10
# EOF
`)

	app := sl.appender()
	_, _, _, err := app.append(scrapeA, "application/openmetrics-text", ts)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Counter should be skipped (anchored).
	got := appTest.ResultSamples()
	require.Empty(t, got)

	// Second Scrape: Counter should be rejected due to OOO.
	// stCache is now non-nil for this series.
	ts2 := ts.Add(time.Second)
	scrapeB := []byte(`# TYPE test_metric counter
test_metric 15
# EOF
`)

	returnOOO = true // Now return OOO error
	app = sl.appender()
	total, added, seriesAdded, err := app.append(scrapeB, "application/openmetrics-text", ts2)
	require.NoError(t, err) // Scrape should not fail
	require.NoError(t, app.Commit())

	// Counter should NOT be in the result samples because it was dropped.
	got = appTest.ResultSamples()
	require.Empty(t, got)

	require.Equal(t, 1, total)
	require.Equal(t, 1, added)
	require.Equal(t, 0, seriesAdded)

	// Third Scrape: Counter is missing.
	// Since it was never successfully appended (anchored on first scrape, failed with OOO on second),
	// it should NOT have been tracked for staleness. Thus, no StaleNaN should be appended.
	ts3 := ts2.Add(time.Second)
	scrapeC := []byte(`# TYPE test_metric counter
# EOF
`)

	app = sl.appender()
	_, _, _, err = app.append(scrapeC, "application/openmetrics-text", ts3)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Verify that still no samples are appended (specifically no stale marker).
	got = appTest.ResultSamples()
	require.Empty(t, got, "Expected no samples (specifically no stale markers) because the series was never tracked for staleness")

	// When the series already exists in storage (GetRef hit) on a cold cache,
	// anchoring start time (skipAppend) must still leave ce.ref == 0 and avoid tracking staleness.
	seedApp := s.AppenderV2(t.Context())
	_, err = seedApp.Append(0, labels.FromStrings(model.MetricNameLabel, "test_metric"), 0, timestamp.FromTime(ts), 5, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	require.NoError(t, seedApp.Commit())

	slWithGetRef, _ := newTestScrapeLoop(t, withAppendable(storage.NewFanout(nil, s), true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.parseST = true
	})
	app = slWithGetRef.appender()
	_, _, _, err = app.append(scrapeA, "application/openmetrics-text", ts.Add(time.Minute))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Zero(t, slWithGetRef.cache.series[xxhash.Sum64([]byte("test_metric"))].ref)
	require.Empty(t, slWithGetRef.cache.seriesPrev)
}

func TestScrapeLoopAppend_StartTimeSynthesis_OOO_StateMutation(t *testing.T) {
	ts := time.Now()

	s := teststorage.New(t)
	var returnOOO bool
	appTest := teststorage.NewAppendable().WithErrs(
		func(ls labels.Labels) error {
			if returnOOO && ls.Get(model.MetricNameLabel) == "test_metric" {
				return storage.ErrOutOfOrderSample
			}
			return nil
		}, nil, nil,
	).Then(s)

	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.parseST = true
	})

	// First Scrape: anchor the start time, append is skipped.
	scrapeA := []byte(`# TYPE test_metric counter
test_metric 10
# EOF
`)

	app := sl.appender()
	_, _, _, err := app.append(scrapeA, "application/openmetrics-text", ts)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Second Scrape: Counter should be rejected due to OOO.
	// We pass a large value to trigger false reset on next scrape if state leaks.
	ts2 := ts.Add(time.Second)
	scrapeB := []byte(`# TYPE test_metric counter
test_metric 100
# EOF
`)

	returnOOO = true // Now return OOO error
	app = sl.appender()
	_, _, _, err = app.append(scrapeB, "application/openmetrics-text", ts2)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Third Scrape: Counter is valid again.
	// Since the previous scrape failed with OOO, we cleared the state (ce.st = nil).
	// This makes this scrape act like a first sample again, so it will be dropped to establish a new reference point.
	ts3 := ts2.Add(time.Second)
	scrapeC := []byte(`# TYPE test_metric counter
test_metric 25
# EOF
`)

	returnOOO = false // No error now
	app = sl.appender()
	_, _, _, err = app.append(scrapeC, "application/openmetrics-text", ts3)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got := appTest.ResultSamples()
	// We expect 0 samples because:
	// - 1st scrape: anchored (dropped)
	// - 2nd scrape: OOO (dropped)
	// - 3rd scrape: fresh start after cleared state (dropped)
	require.Empty(t, got, "Expected no samples because the state was cleared and the sample was used to re-anchor")
}

func TestScrapeLoopAppend_StartTimeSynthesis_Summary(t *testing.T) {
	ts := time.Now()

	requireSample := func(t *testing.T, s teststorage.Sample, name string, val float64, ts, st int64, isNaN bool) {
		t.Helper()
		require.Equal(t, name, s.L.Get(model.MetricNameLabel))
		require.Equal(t, ts, s.T)
		if isNaN {
			require.True(t, value.IsStaleNaN(s.V))
		} else {
			require.Equal(t, val, s.V)
		}
		require.Equal(t, st, s.ST)
	}

	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.parseST = true
	})

	// First Scrape: Anchor start time for _sum and _count. Quantiles are not cumulative, so quantile is appended directly without anchoring.
	scrapeA := []byte(`# TYPE test_summary summary
test_summary{quantile="0.5"} 10
test_summary_sum 100
test_summary_count 10
# EOF
`)
	app := sl.appender()
	_, _, _, err := app.append(scrapeA, "application/openmetrics-text", ts)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Quantile should be appended (1 point), _sum and _count should be skipped (anchored).
	got := appTest.ResultSamples()
	require.Len(t, got, 1)
	requireSample(t, got[0], "test_summary", 10, timestamp.FromTime(ts), 0, false)

	// Second Scrape: _sum and _count should yield points with delta values and synthesized ST = ts.
	ts2 := ts.Add(time.Second)
	scrapeB := []byte(`# TYPE test_summary summary
test_summary{quantile="0.5"} 12
test_summary_sum 150
test_summary_count 15
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeB, "application/openmetrics-text", ts2)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()
	require.Len(t, got, 4)
	requireSample(t, got[0], "test_summary", 10, timestamp.FromTime(ts), 0, false)
	requireSample(t, got[1], "test_summary", 12, timestamp.FromTime(ts2), 0, false)
	requireSample(t, got[2], "test_summary_sum", 50, timestamp.FromTime(ts2), timestamp.FromTime(ts), false)
	requireSample(t, got[3], "test_summary_count", 5, timestamp.FromTime(ts2), timestamp.FromTime(ts), false)
}

func requireSampleHist(t *testing.T, s teststorage.Sample, name, expectedHist string, ts, st int64, isNaN bool) {
	t.Helper()
	require.Equal(t, name, s.L.Get(model.MetricNameLabel))
	require.Equal(t, ts, s.T)
	if isNaN {
		require.True(t, s.IsStale())
	} else {
		switch {
		case s.H != nil:
			require.Equal(t, expectedHist, s.H.String())
		case s.FH != nil:
			require.Equal(t, expectedHist, s.FH.String())
		default:
			t.Fatal("expected sample to have either H or FH")
		}
	}
	require.Equal(t, st, s.ST)
}

func TestScrapeLoopAppend_StartTimeSynthesis_Histograms(t *testing.T) {
	t.Run("ClassicToNative", testScrapeLoopAppendStartTimeSynthesisHistogram)
	t.Run("FloatNative", testScrapeLoopAppendStartTimeSynthesisFloatHistogram)
	t.Run("InvalidNative", testScrapeLoopAppendStartTimeSynthesisInvalidHistogram)
}

func testScrapeLoopAppendStartTimeSynthesisHistogram(t *testing.T) {
	t.Helper()
	ts := time.Now()

	requireSample := requireSampleHist

	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.convertClassicHistToNHCB = true
		sl.enableNativeHistogramScraping = true
		// Avoid appending the classic bucket components so we just get the NHCB
		sl.alwaysScrapeClassicHist = false
	})

	// First Scrape: anchor the start time, append is skipped
	scrapeA := []byte(`# TYPE test_hist histogram
# HELP test_hist some help
test_hist_bucket{le="0.005"} 0
test_hist_bucket{le="0.01"} 0
test_hist_bucket{le="0.025"} 0
test_hist_bucket{le="0.05"} 0
test_hist_bucket{le="0.1"} 1
test_hist_bucket{le="0.25"} 1
test_hist_bucket{le="0.5"} 1
test_hist_bucket{le="1"} 2
test_hist_bucket{le="2.5"} 2
test_hist_bucket{le="5"} 2
test_hist_bucket{le="10"} 2
test_hist_bucket{le="+Inf"} 3
test_hist_sum 5.5
test_hist_count 3
# EOF
`)
	app := sl.appender()
	_, _, _, err := app.append(scrapeA, "application/openmetrics-text", ts)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got := appTest.ResultSamples()
	require.Empty(t, got) // Should be skipped as it just anchors.

	// Second Scrape: Histogram should yield points with start time.
	ts2 := ts.Add(time.Second)
	scrapeB := []byte(`# TYPE test_hist histogram
# HELP test_hist some help
test_hist_bucket{le="0.005"} 0
test_hist_bucket{le="0.01"} 0
test_hist_bucket{le="0.025"} 0
test_hist_bucket{le="0.05"} 0
test_hist_bucket{le="0.1"} 2
test_hist_bucket{le="0.25"} 2
test_hist_bucket{le="0.5"} 2
test_hist_bucket{le="1"} 5
test_hist_bucket{le="2.5"} 5
test_hist_bucket{le="5"} 5
test_hist_bucket{le="10"} 5
test_hist_bucket{le="+Inf"} 6
test_hist_sum 10.5
test_hist_count 6
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeB, "application/openmetrics-text", ts2)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	// Delta: Count 6-3=3, Sum 10.5-5.5=5.0.
	require.Len(t, got, 1)
	requireSample(t, got[0], "test_hist", "{count:3, sum:5, (0.05,0.1]:1, (0.5,1]:2}", timestamp.FromTime(ts2), timestamp.FromTime(ts), false)

	// Third Scrape: Simulate a Reset (count drops from 6 to 2).
	ts3 := ts2.Add(time.Second)
	scrapeC := []byte(`# TYPE test_hist histogram
# HELP test_hist some help
test_hist_bucket{le="0.005"} 0
test_hist_bucket{le="0.01"} 0
test_hist_bucket{le="0.025"} 0
test_hist_bucket{le="0.05"} 0
test_hist_bucket{le="0.1"} 1
test_hist_bucket{le="0.25"} 1
test_hist_bucket{le="0.5"} 1
test_hist_bucket{le="1"} 2
test_hist_bucket{le="2.5"} 2
test_hist_bucket{le="5"} 2
test_hist_bucket{le="10"} 2
test_hist_bucket{le="+Inf"} 2
test_hist_sum 4.0
test_hist_count 2
# EOF
`)
	app = sl.appender()
	_, _, _, err = app.append(scrapeC, "application/openmetrics-text", ts3)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	// V2 has 1 samples previously. 1 new sample is added with ST=ts3-1, Delta: Count 2-0=2, Sum 4.0-0=4.0.
	require.Len(t, got, 2)
	requireSample(t, got[0], "test_hist", "{count:3, sum:5, (0.05,0.1]:1, (0.5,1]:2}", timestamp.FromTime(ts2), timestamp.FromTime(ts), false)
	requireSample(t, got[1], "test_hist", "{count:2, sum:4, (0.05,0.1]:1, (0.5,1]:1}", timestamp.FromTime(ts3), timestamp.FromTime(ts3)-1, false)
}

func testScrapeLoopAppendStartTimeSynthesisFloatHistogram(t *testing.T) {
	t.Helper()
	ts := time.Now()

	requireSample := requireSampleHist

	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
		sl.synthesizeST = true
		sl.enableNativeHistogramScraping = true
		sl.alwaysScrapeClassicHist = false
		sl.fallbackScrapeProtocol = "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited"
	})

	// First Scrape: Initial Data.
	scrapeA := `name: "test_float_hist"
help: "test help"
type: HISTOGRAM
metric: <
  histogram: <
    schema: 3
    sample_count_float: 3.0
    sample_sum: 5.0
    positive_span: <
      offset: 0
      length: 2
    >
    positive_count: 1.0
    positive_count: 2.0
  >
>
`
	bufA := &bytes.Buffer{}
	require.NoError(t, textToProto(scrapeA, bufA))

	app := sl.appender()
	_, _, _, err := app.append(bufA.Bytes(), "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited", ts)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Second Scrape: Continuing (no reset).
	ts2 := ts.Add(time.Second)
	scrapeB := `name: "test_float_hist"
help: "test help"
type: HISTOGRAM
metric: <
  histogram: <
    schema: 3
    sample_count_float: 6.0
    sample_sum: 10.5
    positive_span: <
      offset: 0
      length: 2
    >
    positive_count: 2.0
    positive_count: 4.0
  >
>
`
	bufB := &bytes.Buffer{}
	require.NoError(t, textToProto(scrapeB, bufB))

	app = sl.appender()
	_, _, _, err = app.append(bufB.Bytes(), "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited", ts2)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got := appTest.ResultSamples()

	// Delta: Count 6.0-3.0=3.0, Sum 10.5-5.0=5.5.
	require.Len(t, got, 1)
	requireSample(t, got[0], "test_float_hist", "{count:3, sum:5.5, (0.9170040432046711,1]:1, (1,1.0905077326652577]:2}", timestamp.FromTime(ts2), timestamp.FromTime(ts), false)

	// Third Scrape: Simulate a Reset (count drops from 6 to 2).
	ts3 := ts2.Add(time.Second)
	scrapeC := `name: "test_float_hist"
help: "test help"
type: HISTOGRAM
metric: <
  histogram: <
    schema: 3
    sample_count_float: 2.0
    sample_sum: 4.0
    positive_span: <
      offset: 0
      length: 2
    >
    positive_count: 1.0
    positive_count: 1.0
  >
>
`
	bufC := &bytes.Buffer{}
	require.NoError(t, textToProto(scrapeC, bufC))

	app = sl.appender()
	_, _, _, err = app.append(bufC.Bytes(), "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited", ts3)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	got = appTest.ResultSamples()

	// V2 has 1 samples previously. 1 new sample is added with ST=ts3-1, Delta: Count 2.0-0=2.0, Sum 4.0-0=4.0.
	require.Len(t, got, 2)
	requireSample(t, got[0], "test_float_hist", "{count:3, sum:5.5, (0.9170040432046711,1]:1, (1,1.0905077326652577]:2}", timestamp.FromTime(ts2), timestamp.FromTime(ts), false)
	requireSample(t, got[1], "test_float_hist", "{count:2, sum:4, (0.9170040432046711,1]:1, (1,1.0905077326652577]:1}", timestamp.FromTime(ts3), timestamp.FromTime(ts3)-1, false)
}

// testScrapeLoopAppendStartTimeSynthesisInvalidHistogram checks that a native
// histogram with an invalid bucket layout is rejected on append, and that it does
// not become the anchor for start timestamp synthesis.
func testScrapeLoopAppendStartTimeSynthesisInvalidHistogram(t *testing.T) {
	t.Helper()
	const contentType = "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited"

	for _, tc := range []struct {
		name  string
		float bool
	}{
		{name: "Float", float: true},
		{name: "Integer", float: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// histogramProto returns a native histogram with the given schema,
			// positive spans and absolute positive bucket counts.
			histogramProto := func(schema int32, count, sum int, spans []histogram.Span, buckets ...int) []byte {
				var text strings.Builder
				fmt.Fprintf(&text, "name: \"test_hist\"\nhelp: \"test help\"\ntype: HISTOGRAM\nmetric: <\n  histogram: <\n    schema: %d\n    sample_sum: %d\n", schema, sum)
				if tc.float {
					fmt.Fprintf(&text, "    sample_count_float: %d\n", count)
				} else {
					fmt.Fprintf(&text, "    sample_count: %d\n", count)
				}
				for _, s := range spans {
					fmt.Fprintf(&text, "    positive_span: <\n      offset: %d\n      length: %d\n    >\n", s.Offset, s.Length)
				}
				last := 0
				for _, b := range buckets {
					if tc.float {
						fmt.Fprintf(&text, "    positive_count: %d\n", b)
					} else {
						fmt.Fprintf(&text, "    positive_delta: %d\n", b-last)
						last = b
					}
				}
				text.WriteString("  >\n>\n")
				buf := &bytes.Buffer{}
				require.NoError(t, textToProto(text.String(), buf))
				return buf.Bytes()
			}

			ts := time.Now()
			// The TSDB underneath is what rejects the invalid histogram.
			s := teststorage.New(t)
			appTest := teststorage.NewAppendable().Then(s)
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
				sl.synthesizeST = true
				sl.enableNativeHistogramScraping = true
				sl.alwaysScrapeClassicHist = false
				sl.fallbackScrapeProtocol = contentType
			})

			// First scrape: the second span has a negative offset, so the
			// histogram is invalid. The append rejects it, and it must not
			// become the anchor.
			app := sl.appender()
			_, _, _, err := app.append(histogramProto(1, 5, 10, []histogram.Span{{Offset: 0, Length: 1}, {Offset: -2, Length: 1}}, 2, 3), contentType, ts)
			require.ErrorIs(t, err, histogram.ErrHistogramSpanNegativeOffset)
			require.NoError(t, app.Rollback())
			require.Empty(t, appTest.ResultSamples())

			// Second scrape: a valid histogram with a lower schema. No sample is
			// appended, because this scrape anchors the start time, which
			// shows that the first scrape did not.
			ts2 := ts.Add(time.Second)
			app = sl.appender()
			_, _, _, err = app.append(histogramProto(0, 300, 600, []histogram.Span{{Offset: -1, Length: 3}}, 100, 100, 100), contentType, ts2)
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			require.Empty(t, appTest.ResultSamples())

			// Third scrape: adjusted against the second scrape.
			ts3 := ts2.Add(time.Second)
			app = sl.appender()
			_, _, _, err = app.append(histogramProto(0, 600, 1200, []histogram.Span{{Offset: -1, Length: 3}}, 200, 200, 200), contentType, ts3)
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			got := appTest.ResultSamples()
			require.Len(t, got, 1)
			requireSampleHist(t, got[0], "test_hist", "{count:300, sum:600, (0.25,0.5]:100, (0.5,1]:100, (1,2]:100}", timestamp.FromTime(ts3), timestamp.FromTime(ts2), false)
		})
	}
}

// BenchmarkScrapeLoopAppend benchmarks scrape appends for typical cases.
//
// Benchmark uses AppenderV2 and compares append function run across 6 dimensions:
// * `withStorage`: without storage isolates the benchmark to the scrape loop append code. With storage is an
// integration benchmark with the TSDB head appender code. For acceptance criteria run with storage, without for debugging.
// * `appendMetadataToWAL`: metadata-wal-records feature enabled or not (problematic feature we might need to change
// soon, see https://github.com/prometheus/prometheus/issues/15911.
// * `data`: different metrics scraped e.g. one big gauge metric family with
//  two thousand series and a real Prometheus server /metrics page; the NHCB
//  variant converts classic histograms to native histograms with custom buckets.
// * `fmt`: different scrape formats which will benchmark different parsers e.g.
//  promtext, omtext, omtext2 and promproto; see benchDatasets for which
//  formats each dataset has. All formats of a dataset carry the same samples.
// * `coldCache`: whether the scrape series cache is warm (steady state) or empty.
// * `parseST`: whether start timestamps are parsed. OM 1.0 pays for this with a
//  forward re-lex per counter/summary/histogram family (_created lookup),
//  OM 2.0 carries st@ inline.
//
// NOTE: withStorage=true uses sync.Pool buffers which is heavily non-deterministic and shared across go routines.
// As a result, it's recommended to run dimensions you want to compare with in e.g. separate go tool invocations.
// Recommended CLI invocation(s):
/*
	# Acceptance: With storage:
	export bench=append && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeLoopAppend/withStorage=true/$' \
		-benchtime 2s -count 6 -cpu 2 -timeout 999m \
		| tee ${bench}.txt

	# For debugging scrape overheads:
	export bench=appendNoStorage && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeLoopAppend/withStorage=false/$' \
		-benchtime 2s -count 6 -cpu 2 -timeout 999m \
		| tee ${bench}.txt

	# OM 1.0 vs OM 2.0 parsing in the scrape loop, in separate processes, then:
	# benchstat -col /fmt omtext.txt omtext2.txt
	for fmt in OMText OMText2; do
		export bench=$(echo ${fmt} | tr A-Z a-z) && go test ./scrape/... \
			-run '^$' -bench "^BenchmarkScrapeLoopAppend/withStorage=false/appendMetadataToWAL=false/data=265FamsPrometheus$/fmt=${fmt}$/coldCache=false/parseST=.+$" \
			-benchtime 2s -count 6 -cpu 2 -timeout 999m \
			| tee ${bench}.txt
	done
*/
func BenchmarkScrapeLoopAppend(b *testing.B) {
	datasets := benchDatasets(b)
	for _, withStorage := range []bool{false, true} {
		for _, appendMetadataToWAL := range []bool{false, true} {
			for _, data := range datasets {
				for _, bcase := range data.cases {
					for _, coldCache := range []bool{false, true} {
						for _, parseST := range []bool{true, false} {
							b.Run(fmt.Sprintf(
								"withStorage=%v/"+
									"appendMetadataToWAL=%v/"+
									"data=%v/"+
									"fmt=%v/"+
									"coldCache=%v/"+
									"parseST=%v",
								withStorage, appendMetadataToWAL, data.name, bcase.name, coldCache, parseST,
							), func(b *testing.B) {
								benchScrapeLoopAppend(b, withStorage, true, bcase.parsable, bcase.contentType, appendMetadataToWAL, false, false, data.convertToNHCB, coldCache, parseST)
							})
						}
					}
				}
			}
		}
	}
}

func BenchmarkScrapeLoopAppend_STSynthesis(b *testing.B) {
	for _, withStorage := range []bool{false, true} {
		for _, synthesizeST := range []bool{false, true} {
			for _, data := range []struct {
				name          string
				parsableText  []byte
				contentType   string
				convertToNHCB bool
			}{
				{name: "100Counters", parsableText: makeTestCounters(100), contentType: "application/openmetrics-text"},
				{name: "100Histograms", parsableText: makeTestHistogramsWithExemplars(100), contentType: "application/openmetrics-text"},
				{name: "100IntHistograms", parsableText: makeTestHistogramsWithExemplars(100), contentType: "application/openmetrics-text", convertToNHCB: true},
				{name: "100FloatHistograms", parsableText: makeTestFloatHistograms(100), contentType: "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited"},
				{name: "237FamsAllTypes", parsableText: readTextParseTestMetrics(b), contentType: "application/openmetrics-text", convertToNHCB: true}, // ~185.7 KB, ~70.6 KB in proto.
			} {
				b.Run(fmt.Sprintf("withStorage=%v/synthesizeST=%v/data=%v", withStorage, synthesizeST, data.name), func(b *testing.B) {
					benchScrapeLoopAppend(b, withStorage, true, data.parsableText, data.contentType, false, false, synthesizeST, data.convertToNHCB, false, true)
				})
			}
		}
	}
}

func benchScrapeLoopAppend(
	b *testing.B,
	withStorage bool,
	appV2 bool,
	parsable []byte,
	contentType string,
	appendMetadataToWAL bool,
	enableExemplarStorage bool,
	synthesizeST bool,
	convertToNHCB bool,
	coldCache bool,
	parseST bool,
) {
	var a compatAppendable = teststorage.NewAppendable().SkipRecording(true) // Make it noop for benchmark purposes.
	if withStorage {
		a = teststorage.New(b, func(opt *tsdb.Options) {
			opt.EnableMetadataWALRecords = appendMetadataToWAL
			if enableExemplarStorage {
				opt.EnableExemplarStorage = true
				opt.MaxExemplars = 1e5
			}
		})
	}
	sl, _ := newTestScrapeLoop(b, withAppendable(a, appV2), func(sl *scrapeLoop) {
		sl.appendMetadataToWAL = appendMetadataToWAL
		sl.synthesizeST = synthesizeST
		sl.enableNativeHistogramScraping = true
		sl.convertClassicHistToNHCB = convertToNHCB
		sl.alwaysScrapeClassicHist = false
		sl.enableOpenMetrics2 = true
		// Only AppenderV2 uses parseST; false skips p.StartTimestamp() entirely.
		sl.parseST = parseST
	})
	ts := time.Time{}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if coldCache {
			// Model the first scrape of a target, before any series are cached.
			sl.cache = newScrapeCache(sl.metrics)
		}
		app := sl.appender()
		ts = ts.Add(time.Second)
		_, _, _, err := app.append(parsable, contentType, ts)
		if err != nil {
			b.Fatal(err)
		}
		// Reset the appender so it doesn't grow indefinitely, and it mimics what prod scrape will do.
		// We do rollback, because it's cheaper than Commit.
		if err := app.Rollback(); err != nil {
			b.Fatal(err)
		}
	}
	if coldCache && withStorage {
		// Report the heap that the scrape cache holds after the last scrape, which
		// B/op does not show. The series are in the storage from the second
		// iteration on, like after a restart.
		before := liveHeapAfterGC()
		sl.cache = newScrapeCache(sl.metrics)
		b.ReportMetric(float64(int64(before)-int64(liveHeapAfterGC())), "retained-B")
	}
}

func liveHeapAfterGC() uint64 {
	runtime.GC()
	s := []runtimemetrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtimemetrics.Read(s)
	return s[0].Value.Uint64()
}

// BenchmarkScrapeLoopAppend_NewSeriesColdCache benchmarks the first scrape of
// a target whose series are all new to the storage, with an empty scrape cache.
//
// Recommended CLI invocation:
/*
	export bench=appendNewSeries && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeLoopAppend_NewSeriesColdCache' \
		-benchtime 200x -count 6 -cpu 2 -timeout 999m -benchmem \
		| tee ${bench}.txt
*/
func BenchmarkScrapeLoopAppend_NewSeriesColdCache(b *testing.B) {
	for _, bcase := range benchDatasets(b)[0].cases {
		b.Run("fmt="+bcase.name, func(b *testing.B) {
			sl, _ := newTestScrapeLoop(b, func(sl *scrapeLoop) {
				sl.enableOpenMetrics2 = true
			})
			ts := time.Time{}

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				s, err := teststorage.NewWithError()
				require.NoError(b, err)
				withAppendable(s, true)(sl)
				sl.cache = newScrapeCache(sl.metrics)
				b.StartTimer()

				app := sl.appender()
				ts = ts.Add(time.Second)
				_, _, _, err = app.append(bcase.parsable, bcase.contentType, ts)
				require.NoError(b, err)
				require.NoError(b, app.Rollback())

				b.StopTimer()
				require.NoError(b, s.Close())
				b.StartTimer()
			}
		})
	}
}

// BenchmarkScrapeLoopAppend_HistogramsWithExemplars benchmarks OM scrapes with histograms full of exemplars.
//
// For e2e TSDB impact, we enable the TSDB exemplar storage
//
// Recommended CLI invocation:
/*
	export bench=appendHistWithExemplars && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeLoopAppend_HistogramsWithExemplars' \
		-benchtime 5s -count 6 -cpu 2 -timeout 999m \
		| tee ${bench}.txt
*/
func BenchmarkScrapeLoopAppend_HistogramsWithExemplars(b *testing.B) {
	for _, appV2 := range []bool{false, true} {
		b.Run(fmt.Sprintf("appV2=%v", appV2), func(b *testing.B) {
			parsable := makeTestHistogramsWithExemplars(100) // ~255.8 KB in OM text.
			benchScrapeLoopAppend(b, true, appV2, parsable, "application/openmetrics-text", false, true, false, false, false, true)
		})
	}
}

// BenchmarkScrapeCacheSeries benchmarks populating and hitting scrapeCache across scrapes,
// reporting the steady-state retained heap bytes per cached series for both warm (coldCache=false)
// and cold+warm (coldCache=true) scrapes.
//
// Recommended CLI invocation:
/*
	export bench=scrapeCacheSeries && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeCacheSeries' \
		-benchtime 2s -count 6 -cpu 2 -timeout 999m -benchmem \
		| tee ${bench}.txt
*/
func BenchmarkScrapeCacheSeries(b *testing.B) {
	const seriesCount = 10000

	var payload bytes.Buffer
	for i := range seriesCount {
		fmt.Fprintf(&payload, "http_requests_total{cluster=\"prod-eu-west-1\",instance=\"10.0.0.%d:8080\",job=\"api-server\",method=\"GET\",path=\"/api/v1/items/%d\",status=\"200\"} %d\n", i%256, i, i)
	}
	parsable := payload.Bytes()

	liveHeap := func() uint64 {
		runtime.GC()
		runtime.GC() // The second cycle also empties sync.Pool victim caches.
		samples := []runtimemetrics.Sample{{Name: "/gc/heap/live:bytes"}}
		runtimemetrics.Read(samples)
		return samples[0].Value.Uint64()
	}

	for _, coldCache := range []bool{false, true} {
		b.Run(fmt.Sprintf("coldCache=%v", coldCache), func(b *testing.B) {
			a := teststorage.NewAppendable().SkipRecording(true)
			sl, _ := newTestScrapeLoop(b, withAppendable(a, true), func(sl *scrapeLoop) {
				sl.parseST = false
			})

			scrapeOnce := func(ts time.Time) {
				app := sl.appender()
				if _, _, _, err := app.append(parsable, "text/plain", ts); err != nil {
					b.Fatal(err)
				}
				if err := app.Rollback(); err != nil {
					b.Fatal(err)
				}
			}

			// Warm up symbolTable so retained heap measures scrapeCache rather than symbolTable growth.
			ts := time.Unix(1600000000, 0)
			scrapeOnce(ts)
			sl.cache = newScrapeCache(sl.metrics)

			before := liveHeap()

			if !coldCache {
				// Populate series, seriesPrev, and seriesCur to steady-state capacity before timing warm scrapes.
				ts = ts.Add(time.Second)
				scrapeOnce(ts)
				ts = ts.Add(time.Second)
				scrapeOnce(ts)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if coldCache {
					sl.cache = newScrapeCache(sl.metrics)

					// Cold scrape populates series and seriesPrev (via iterDone).
					ts = ts.Add(time.Second)
					scrapeOnce(ts)
				}

				// Warm scrape hits cached series and populates the swapped staleness map to steady-state capacity.
				ts = ts.Add(time.Second)
				scrapeOnce(ts)
			}
			b.StopTimer()

			after := liveHeap()
			runtime.KeepAlive(sl)
			runtime.KeepAlive(parsable)
			if after > before {
				b.ReportMetric(float64(after-before)/seriesCount, "retained-B/series")
			}
		})
	}
}

func TestScrapeLoopScrapeAndReport(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopScrapeAndReport(t, appV2)
	})
}

func testScrapeLoopScrapeAndReport(t *testing.T, appV2 bool) {
	parsableText := readTextParseTestMetrics(t)
	// On windows \r is added when reading, but parsers do not support this. Kill it.
	parsableText = bytes.ReplaceAll(parsableText, []byte("\r"), nil)

	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.fallbackScrapeProtocol = "application/openmetrics-text"
	})
	scraper.scrapeFunc = func(_ context.Context, writer io.Writer) error {
		_, err := writer.Write(parsableText)
		return err
	}

	ts := time.Time{}

	sl.scrapeAndReport(time.Time{}, ts, nil)
	require.NoError(t, scraper.lastError)

	require.Len(t, appTest.ResultSamples(), 1862)
	require.Len(t, appTest.ResultMetadata(), 1862)
}

// Recommended CLI invocation:
/*
	export bench=scrapeAndReport && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeLoopScrapeAndReport$' \
		-benchtime 5s -count 6 -cpu 2 -timeout 999m \
		| tee ${bench}.txt
*/
func BenchmarkScrapeLoopScrapeAndReport(b *testing.B) {
	for _, appV2 := range []bool{false, true} {
		for _, pooled := range []bool{true, false} {
			b.Run(fmt.Sprintf("appV2=%v/pooled=%v", appV2, pooled), func(b *testing.B) {
				parsableText := readTextParseTestMetrics(b)

				s := teststorage.New(b)

				sl, scraper := newTestScrapeLoop(b, withAppendable(s, appV2), func(sl *scrapeLoop) {
					sl.fallbackScrapeProtocol = "application/openmetrics-text"
					if !pooled {
						// Use a small pool to model production bodies above 59 MB.
						sl.buffers = pool.New(1e3, 1e3, 3, func(sz int) any { return make([]byte, 0, sz) })
					}
				})
				scraper.scrapeFunc = func(_ context.Context, writer io.Writer) error {
					// Exercise ReadFrom's EOF growth check, as in production.
					_, err := io.Copy(writer, io.LimitReader(bytes.NewReader(parsableText), int64(len(parsableText))))
					return err
				}

				ts := time.Time{}

				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					ts = ts.Add(time.Second)
					sl.scrapeAndReport(time.Time{}, ts, nil)
					require.NoError(b, scraper.lastError)
				}
			})
		}
	}
}

func TestScrapeLoopScrapeAndReportLazyAppender(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		newCountingLoop := func(t *testing.T) (*scrapeLoop, *testScraper, *teststorage.Appendable, *atomic.Int64) {
			t.Helper()
			appTest := teststorage.NewAppendable()
			appenderCalls := atomic.NewInt64(0)
			sl, scraper := newTestScrapeLoop(t, func(sl *scrapeLoop) {
				sl.fallbackScrapeProtocol = "text/plain"
				if appV2 {
					sl.appendableV2 = appendableV2Func(func(ctx context.Context) storage.AppenderV2 {
						appenderCalls.Inc()
						return appTest.AppenderV2(ctx)
					})
				} else {
					sl.appendable = appendableFunc(func(ctx context.Context) storage.Appender {
						appenderCalls.Inc()
						return appTest.Appender(ctx)
					})
				}
			})
			return sl, scraper, appTest, appenderCalls
		}

		t.Run("success", func(t *testing.T) {
			sl, scraper, appTest, appenderCalls := newCountingLoop(t)

			inScrape := make(chan struct{})
			unblockScrape := make(chan struct{})
			inRead := make(chan struct{})
			unblockRead := make(chan struct{})

			scraper.scrapeReqFunc = func(context.Context) (*http.Response, error) {
				close(inScrape)
				<-unblockScrape
				return &http.Response{StatusCode: http.StatusOK}, nil
			}
			scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
				close(inRead)
				<-unblockRead
				_, err := w.Write([]byte("metric_a 42\n"))
				return err
			}

			done := make(chan struct{})
			ts := time.Unix(1000, 0)
			go func() {
				defer close(done)
				sl.scrapeAndReport(time.Time{}, ts, nil)
			}()

			<-inScrape
			callsDuringScrape := appenderCalls.Load()
			close(unblockScrape)

			<-inRead
			callsDuringRead := appenderCalls.Load()
			close(unblockRead)

			<-done
			require.Zero(t, callsDuringScrape, "appender must not be acquired while HTTP scrape is in-flight")
			require.Zero(t, callsDuringRead, "appender must not be acquired while HTTP body read is in-flight")
			require.Equal(t, int64(1), appenderCalls.Load())
			require.NoError(t, scraper.lastError)
			// 1 target sample + 5 report samples.
			got := appTest.ResultSamples()
			require.Len(t, got, 6)
			require.Equal(t, 42.0, got[0].V)
			require.Equal(t, 1.0, got[1].V)
		})

		scrapeBoom := errors.New("dial timeout")
		forcedBoom := errors.New("forced target error")

		for _, tc := range []struct {
			name               string
			reportExtraMetrics bool
			forcedErr          error
			blockScrape        bool
			scrapeErr          error
			blockRead          bool
			readPayload        []byte
			readErr            error
			wantAppenderCalls  int64
			wantErrc           error
			wantBodySizeBytes  float64
		}{
			{
				name:              "scrape_error",
				blockScrape:       true,
				scrapeErr:         scrapeBoom,
				wantAppenderCalls: 1,
				wantErrc:          scrapeBoom,
			},
			{
				name:               "read_error",
				reportExtraMetrics: true,
				blockRead:          true,
				readPayload:        []byte("metric_a 99\n"),
				readErr:            errBodySizeLimit,
				wantAppenderCalls:  1,
				wantErrc:           errBodySizeLimit,
				wantBodySizeBytes:  -1,
			},
			{
				name:              "forced_error",
				forcedErr:         forcedBoom,
				wantAppenderCalls: 1,
				wantErrc:          forcedBoom,
			},
			{
				name:              "append_error",
				blockScrape:       true,
				blockRead:         true,
				readPayload:       []byte("invalid_metric_line\n"),
				wantAppenderCalls: 2,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sl, scraper, appTest, appenderCalls := newCountingLoop(t)
				sl.reportExtraMetrics = tc.reportExtraMetrics
				scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
					_, err := w.Write([]byte("metric_a 42\n"))
					return err
				}

				ts := time.Unix(1000, 0)
				sl.scrapeAndReport(time.Time{}, ts, nil)
				require.Equal(t, int64(1), appenderCalls.Load())
				appenderCalls.Store(0)
				appTest.ResultReset()

				inScrape := make(chan struct{})
				unblockScrape := make(chan struct{})
				inRead := make(chan struct{})
				unblockRead := make(chan struct{})

				if tc.forcedErr != nil {
					sl.setForcedError(tc.forcedErr)
					scraper.scrapeReqFunc = func(context.Context) (*http.Response, error) {
						t.Error("HTTP scrape must not be called when forcedErr is set")
						return nil, nil
					}
				} else {
					scraper.scrapeReqFunc = func(context.Context) (*http.Response, error) {
						if tc.blockScrape {
							close(inScrape)
							<-unblockScrape
						}
						if tc.scrapeErr != nil {
							return nil, tc.scrapeErr
						}
						return &http.Response{StatusCode: http.StatusOK}, nil
					}
				}

				if tc.forcedErr != nil || tc.scrapeErr != nil {
					scraper.scrapeFunc = func(context.Context, io.Writer) error {
						t.Error("HTTP response read must not be called when scrape did not succeed")
						return nil
					}
				} else {
					scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
						if tc.blockRead {
							close(inRead)
							<-unblockRead
						}
						if len(tc.readPayload) > 0 {
							_, _ = w.Write(tc.readPayload)
						}
						return tc.readErr
					}
				}

				errc := make(chan error, 1)
				done := make(chan struct{})
				go func() {
					defer close(done)
					sl.scrapeAndReport(ts, ts.Add(15*time.Second), errc)
				}()

				var callsDuringScrape, callsDuringRead int64
				if tc.blockScrape {
					<-inScrape
					callsDuringScrape = appenderCalls.Load()
					close(unblockScrape)
				}
				if tc.blockRead {
					<-inRead
					callsDuringRead = appenderCalls.Load()
					close(unblockRead)
				}

				<-done
				require.Zero(t, callsDuringScrape, "appender must not be acquired while HTTP scrape is in-flight")
				require.Zero(t, callsDuringRead, "appender must not be acquired while HTTP body read is in-flight")
				require.Equal(t, tc.wantAppenderCalls, appenderCalls.Load())
				if tc.wantErrc != nil {
					require.ErrorIs(t, <-errc, tc.wantErrc)
					require.ErrorIs(t, scraper.lastError, tc.wantErrc)
				} else {
					require.Empty(t, errc)
					require.Error(t, scraper.lastError)
				}

				got := appTest.ResultSamples()
				wantSamples := 6
				if tc.reportExtraMetrics {
					wantSamples = 10
				}
				require.Len(t, got, wantSamples)
				require.True(t, value.IsStaleNaN(got[0].V))
				require.Equal(t, 0.0, got[1].V)
				if tc.reportExtraMetrics {
					require.Equal(t, tc.wantBodySizeBytes, got[len(got)-2].V)
					require.Equal(t, "scrapes_failed", got[len(got)-1].L.Get(model.MetricNameLabel))
					require.Equal(t, "scrape_limit", got[len(got)-1].L.Get("area"))
					require.Equal(t, 1.0, got[len(got)-1].V)
				}
			})
		}
	})
}

var _ storage.Appender = &activeTrackingAppender{}

type activeTrackingAppender struct {
	storage.Appender
	pool *sync.Pool
	dec  func()
}

func (a *activeTrackingAppender) Commit() error {
	err := a.Appender.Commit()
	a.dec()
	a.Appender = nil
	a.pool.Put(a)
	return err
}

func (a *activeTrackingAppender) Rollback() error {
	err := a.Appender.Rollback()
	a.dec()
	a.Appender = nil
	a.pool.Put(a)
	return err
}

var _ storage.AppenderV2 = &activeTrackingAppenderV2{}

type activeTrackingAppenderV2 struct {
	storage.AppenderV2
	pool *sync.Pool
	dec  func()
}

func (a *activeTrackingAppenderV2) Commit() error {
	err := a.AppenderV2.Commit()
	a.dec()
	a.AppenderV2 = nil
	a.pool.Put(a)
	return err
}

func (a *activeTrackingAppenderV2) Rollback() error {
	err := a.AppenderV2.Rollback()
	a.dec()
	a.AppenderV2 = nil
	a.pool.Put(a)
	return err
}

// Recommended CLI invocation:
/*
	export bench=scrapeConcurrentSlow && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeLoopScrapeAndReportConcurrentSlow$' \
		-benchtime 2s -count 6 -cpu 2 -timeout 999m -benchmem \
		| tee ${bench}.txt
*/
func BenchmarkScrapeLoopScrapeAndReportConcurrentSlow(b *testing.B) {
	const numTargets = 64

	for _, appV2 := range []bool{false, true} {
		b.Run(fmt.Sprintf("appV2=%v", appV2), func(b *testing.B) {
			s := teststorage.New(b)

			var (
				active   atomic.Int64
				iterPeak atomic.Int64
				v1Pool   sync.Pool
				v2Pool   sync.Pool
			)
			incActive := func() {
				cur := active.Inc()
				for {
					prev := iterPeak.Load()
					if cur <= prev || iterPeak.CompareAndSwap(prev, cur) {
						break
					}
				}
			}
			decActive := func() {
				active.Dec()
			}
			v1Pool.New = func() any {
				return &activeTrackingAppender{pool: &v1Pool, dec: decActive}
			}
			v2Pool.New = func() any {
				return &activeTrackingAppenderV2{pool: &v2Pool, dec: decActive}
			}

			var (
				readyWg       sync.WaitGroup
				releaseScrape chan struct{}
			)

			loops := make([]*scrapeLoop, numTargets)
			scrapers := make([]*testScraper, numTargets)
			for i := range numTargets {
				payload := fmt.Appendf(nil, "metric_a{target=\"%d\"} 1\nmetric_b{target=\"%d\"} 2\n", i, i)
				targetLabels := &Target{labels: labels.FromStrings("instance", strconv.Itoa(i))}
				sl, scraper := newTestScrapeLoop(b, func(sl *scrapeLoop) {
					sl.fallbackScrapeProtocol = "text/plain"
					sl.sampleMutator = func(l labels.Labels) labels.Labels {
						return mutateSampleLabels(l, targetLabels, false, nil)
					}
					sl.reportSampleMutator = func(l labels.Labels) labels.Labels {
						return mutateReportSampleLabels(l, targetLabels)
					}
					if appV2 {
						sl.appendableV2 = appendableV2Func(func(ctx context.Context) storage.AppenderV2 {
							incActive()
							w := v2Pool.Get().(*activeTrackingAppenderV2)
							w.AppenderV2 = s.AppenderV2(ctx)
							return w
						})
					} else {
						sl.appendable = appendableFunc(func(ctx context.Context) storage.Appender {
							incActive()
							w := v1Pool.Get().(*activeTrackingAppender)
							w.Appender = s.Appender(ctx)
							return w
						})
					}
				})
				scraper.scrapeReqFunc = func(context.Context) (*http.Response, error) {
					readyWg.Done()
					<-releaseScrape
					return nil, nil
				}
				scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
					_, err := w.Write(payload)
					return err
				}
				loops[i] = sl
				scrapers[i] = scraper
			}

			ts := time.Unix(1_700_000_000, 0)
			// Warm up caches and pools once before timing.
			readyWg.Add(numTargets)
			releaseScrape = make(chan struct{})
			var warmWg sync.WaitGroup
			for i := range numTargets {
				warmWg.Go(func() {
					loops[i].scrapeAndReport(time.Time{}, ts, nil)
				})
			}
			readyWg.Wait()
			close(releaseScrape)
			warmWg.Wait()

			var totalPeak int64
			var iters int64

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				ts = ts.Add(time.Second)
				iterPeak.Store(0)
				readyWg.Add(numTargets)
				releaseScrape = make(chan struct{})

				var wg sync.WaitGroup
				for i := range numTargets {
					wg.Go(func() {
						loops[i].scrapeAndReport(time.Time{}, ts, nil)
					})
				}
				readyWg.Wait()
				if got := active.Load(); got != 0 {
					b.Fatalf("expected 0 active appenders while scrapes are blocked, got %d", got)
				}
				close(releaseScrape)
				wg.Wait()
				if got := active.Load(); got != 0 {
					b.Fatalf("leaked %d active appenders", got)
				}

				for i := range numTargets {
					if scrapers[i].lastError != nil {
						b.Fatalf("unexpected scrape error: %v", scrapers[i].lastError)
					}
				}
				totalPeak += iterPeak.Load()
				iters++
			}
			if iters > 0 {
				b.ReportMetric(float64(totalPeak)/float64(iters), "peak-appenders/op")
			}
		})
	}
}

// Recommended CLI invocation:
/*
	export bench=metadata && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeCacheMetadata$' \
		-benchtime 1s -count 6 -cpu 1,2,4 -timeout 999m -benchmem \
		| tee ${bench}.txt
*/
func BenchmarkScrapeCacheMetadata(b *testing.B) {
	const numFamilies = 250
	type family struct {
		name, help, unit []byte
		typ              model.MetricType
	}
	families := make([]family, numFamilies)
	types := []model.MetricType{
		model.MetricTypeCounter,
		model.MetricTypeGauge,
		model.MetricTypeHistogram,
		model.MetricTypeSummary,
	}
	for i := range numFamilies {
		families[i] = family{
			name: fmt.Appendf(nil, "process_service_subsystem_metric_family_%03d_seconds", i),
			help: fmt.Appendf(nil, "Detailed human-readable description for metric family %03d across scrape targets.", i),
			unit: []byte("seconds"),
			typ:  types[i%len(types)],
		}
	}

	populateCache := func(c *scrapeCache) {
		for _, f := range families {
			c.setType(f.name, f.typ)
			c.setHelp(f.name, f.help)
			c.setUnit(f.name, f.unit)
		}
		c.iterDone(true)
	}

	for _, coldCache := range []bool{false, true} {
		b.Run(fmt.Sprintf("coldCache=%v", coldCache), func(b *testing.B) {
			metrics := newTestScrapeMetrics(b)
			warmCache := newScrapeCache(metrics)
			populateCache(warmCache)
			runtime.GC()
			runtime.GC()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				c := warmCache
				if coldCache {
					c = newScrapeCache(metrics)
				}
				populateCache(c)
			}
			runtime.KeepAlive(warmCache)
		})

		for _, gcPressure := range []bool{false, true} {
			b.Run(fmt.Sprintf("parallel/coldCache=%v/gc=%v", coldCache, gcPressure), func(b *testing.B) {
				metrics := newTestScrapeMetrics(b)
				anchorCache := newScrapeCache(metrics)
				populateCache(anchorCache)
				runtime.GC()
				runtime.GC()

				b.ReportAllocs()
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					warmCache := newScrapeCache(metrics)
					if !coldCache {
						populateCache(warmCache)
					}
					var sink []byte
					for pb.Next() {
						if gcPressure {
							sink = make([]byte, 256*1024)
						}
						c := warmCache
						if coldCache {
							c = newScrapeCache(metrics)
						}
						populateCache(c)
					}
					runtime.KeepAlive(warmCache)
					runtime.KeepAlive(sink)
				})
				runtime.KeepAlive(anchorCache)
			})
		}
	}
}

func TestScrapeLoopFailedScrapes(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		tests := []struct {
			name               string
			reportExtraMetrics bool
			scrapeErr          error
			expectedArea       string
		}{
			{
				name:               "extra_metrics_disabled",
				reportExtraMetrics: false,
				scrapeErr:          context.DeadlineExceeded,
				expectedArea:       "",
			},
			{
				name:               "scrape_succeeded",
				reportExtraMetrics: true,
				scrapeErr:          nil,
				expectedArea:       "",
			},
			{
				name:               "timeout_deadline_exceeded",
				reportExtraMetrics: true,
				scrapeErr:          context.DeadlineExceeded,
				expectedArea:       "timeout",
			},
			{
				name:               "timeout_net_error",
				reportExtraMetrics: true,
				scrapeErr:          &net.DNSError{Err: "i/o timeout", IsTimeout: true},
				expectedArea:       "timeout",
			},
			{
				name:               "timeout_wrapped_deadline_exceeded",
				reportExtraMetrics: true,
				scrapeErr: &url.Error{
					Op:  "Get",
					URL: "http://example/metrics",
					Err: fmt.Errorf("readLoopPeekFailLocked: %w", &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}),
				},
				expectedArea: "timeout",
			},
			{
				name:               "timeout_wrapped_net_error",
				reportExtraMetrics: true,
				scrapeErr: &url.Error{
					Op:  "Get",
					URL: "http://example/metrics",
					Err: fmt.Errorf("transport: %w", &net.DNSError{Err: "i/o timeout", IsTimeout: true}),
				},
				expectedArea: "timeout",
			},
			{
				name:               "scrape_limit_body_size",
				reportExtraMetrics: true,
				scrapeErr:          errBodySizeLimit,
				expectedArea:       "scrape_limit",
			},
			{
				name:               "scrape_limit_sample",
				reportExtraMetrics: true,
				scrapeErr:          errSampleLimit,
				expectedArea:       "scrape_limit",
			},
			{
				name:               "scrape_limit_bucket",
				reportExtraMetrics: true,
				scrapeErr:          errBucketLimit,
				expectedArea:       "scrape_limit",
			},
			{
				name:               "scrape_limit_label",
				reportExtraMetrics: true,
				scrapeErr:          fmt.Errorf("%w (metric: foo, number of labels: 5, limit: 3)", errLabelLimit),
				expectedArea:       "scrape_limit",
			},
			{
				name:               "scrape_limit_label_name_length",
				reportExtraMetrics: true,
				scrapeErr:          fmt.Errorf("%w (metric: foo, label name: bar, length: 10, limit: 5)", errLabelNameLengthLimit),
				expectedArea:       "scrape_limit",
			},
			{
				name:               "scrape_limit_label_value_length",
				reportExtraMetrics: true,
				scrapeErr:          fmt.Errorf("%w (metric: foo, label name: bar, value: \"baz\", length: 10, limit: 5)", errLabelValueLengthLimit),
				expectedArea:       "scrape_limit",
			},
			{
				name:               "scrape_limit_target",
				reportExtraMetrics: true,
				scrapeErr:          fmt.Errorf("%w (number of targets: 5, limit: 3)", errTargetLimit),
				expectedArea:       "scrape_limit",
			},
			{
				name:               "http_4xx",
				reportExtraMetrics: true,
				scrapeErr:          &scrapeFailureError{area: scrapeFailureAreaHTTP4xx, err: errors.New("server returned HTTP status 404 Not Found")},
				expectedArea:       "http_4xx",
			},
			{
				name:               "http_5xx",
				reportExtraMetrics: true,
				scrapeErr:          &scrapeFailureError{area: scrapeFailureAreaHTTP5xx, err: errors.New("server returned HTTP status 500 Internal Server Error")},
				expectedArea:       "http_5xx",
			},
			{
				name:               "http_other",
				reportExtraMetrics: true,
				scrapeErr:          &scrapeFailureError{area: scrapeFailureAreaHTTPOther, err: errors.New("server returned HTTP status 302 Found")},
				expectedArea:       "http_other",
			},
			{
				name:               "network_tls",
				reportExtraMetrics: true,
				scrapeErr:          &scrapeFailureError{area: scrapeFailureAreaNetworkTLS, err: errors.New("tls handshake failed")},
				expectedArea:       "network_tls",
			},
			{
				name:               "network_other",
				reportExtraMetrics: true,
				scrapeErr:          &scrapeFailureError{area: scrapeFailureAreaNetworkOther, err: errors.New("connection refused")},
				expectedArea:       "network_other",
			},
			{
				name:               "parse_sentinel_missing_metric_name",
				reportExtraMetrics: true,
				scrapeErr:          errNameLabelMandatory,
				expectedArea:       "parse",
			},
			{
				name:               "parse_sentinel_zstd_not_enabled",
				reportExtraMetrics: true,
				scrapeErr:          errZstdNotEnabled,
				expectedArea:       "parse",
			},
			{
				name:               "parse_wrapped_error",
				reportExtraMetrics: true,
				scrapeErr:          &scrapeFailureError{area: scrapeFailureAreaParse, err: errors.New("expected a valid start token")},
				expectedArea:       "parse",
			},
			{
				name:               "context_canceled_other",
				reportExtraMetrics: true,
				scrapeErr:          context.Canceled,
				expectedArea:       "other",
			},
			{
				name:               "unknown_error_other",
				reportExtraMetrics: true,
				scrapeErr:          errors.New("some other error"),
				expectedArea:       "other",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				appTest := teststorage.NewAppendable()
				sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
					sl.reportExtraMetrics = tc.reportExtraMetrics
				})
				scraper.scrapeFunc = func(context.Context, io.Writer) error {
					return tc.scrapeErr
				}

				sl.scrapeAndReport(time.Time{}, time.Now(), nil)

				samples := appTest.ResultSamples()
				var found []sample
				for _, s := range samples {
					if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
						found = append(found, s)
					}
				}
				if tc.expectedArea == "" {
					require.Empty(t, found)
					return
				}
				require.Len(t, found, 1)
				require.Equal(t, tc.expectedArea, found[0].L.Get("area"))
				require.Equal(t, 1.0, found[0].V)
			})
		}
	})
}

func TestScrapeLoopFailedScrapesRealHTTP(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		runTargetScrape := func(t *testing.T, rawURL string, client *http.Client, configure func(sl *scrapeLoop, ts *targetScraper)) string {
			t.Helper()
			u, err := url.Parse(rawURL)
			require.NoError(t, err)

			appTest := teststorage.NewAppendable()
			metrics := newTestScrapeMetrics(t)
			target := NewTarget(
				labels.FromStrings(
					model.SchemeLabel, u.Scheme,
					model.AddressLabel, u.Host,
					model.MetricsPathLabel, u.Path,
				),
				&config.ScrapeConfig{},
				nil,
				nil,
			)
			ts := &targetScraper{
				Target:               target,
				client:               client,
				timeout:              10 * time.Second,
				acceptHeader:         acceptHeader(config.DefaultScrapeProtocols, model.UnderscoreEscaping),
				acceptEncodingHeader: "identity",
				reportExtraMetrics:   true,
				logger:               promslog.NewNopLogger(),
				metrics:              metrics,
			}
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
				sl.reportExtraMetrics = true
				sl.timeout = 10 * time.Second
				sl.fallbackScrapeProtocol = "text/plain"
			})
			sl.scraper = ts
			if configure != nil {
				configure(sl, ts)
			}

			sl.scrapeAndReport(time.Time{}, time.Now(), nil)

			var found []sample
			for _, s := range appTest.ResultSamples() {
				if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
					found = append(found, s)
				}
			}
			require.Len(t, found, 1, "expected scrapes_failed sample")
			require.Equal(t, 1.0, found[0].V)
			return found[0].L.Get("area")
		}

		t.Run("tls_untrusted_cert", func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\n"))
			}))
			defer srv.Close()

			client := &http.Client{Transport: &http.Transport{}}
			defer client.CloseIdleConnections()
			require.Equal(t, "network_tls", runTargetScrape(t, srv.URL+"/metrics", client, nil))
		})

		t.Run("tls_scheme_mismatch_plain_http", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\n"))
			}))
			defer srv.Close()

			httpsURL := strings.Replace(srv.URL, "http://", "https://", 1)
			client := &http.Client{Transport: &http.Transport{}}
			defer client.CloseIdleConnections()
			require.Equal(t, "network_tls", runTargetScrape(t, httpsURL+"/metrics", client, nil))
		})

		t.Run("tls_record_header_non_tls", func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			var wg sync.WaitGroup
			wg.Go(func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				_, _ = conn.Write([]byte("NOT TLS\r\n"))
				_ = conn.Close()
			})
			defer func() {
				_ = ln.Close()
				wg.Wait()
			}()

			client := &http.Client{Transport: &http.Transport{}}
			defer client.CloseIdleConnections()
			require.Equal(t, "network_tls", runTargetScrape(t, "https://"+ln.Addr().String()+"/metrics", client, nil))
		})

		t.Run("tls_remote_alert_missing_client_cert", func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				minVersion uint16
				maxVersion uint16
			}{
				{name: "tls12", maxVersion: tls.VersionTLS12},
				{name: "tls13", minVersion: tls.VersionTLS13},
			} {
				t.Run(tc.name, func(t *testing.T) {
					srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						_, _ = w.Write([]byte("metric_a 1\n"))
					}))
					srv.TLS = &tls.Config{
						ClientAuth: tls.RequireAnyClientCert,
						MinVersion: tc.minVersion,
						MaxVersion: tc.maxVersion,
					}
					srv.StartTLS()
					defer srv.Close()

					tr := srv.Client().Transport.(*http.Transport).Clone()
					client := &http.Client{Transport: tr}
					defer client.CloseIdleConnections()
					require.Equal(t, "network_tls", runTargetScrape(t, srv.URL+"/metrics", client, nil))
				})
			}
		})

		t.Run("tls_redirect_to_connection_refused", func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			closedAddr := ln.Addr().String()
			require.NoError(t, ln.Close())

			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://"+closedAddr+"/metrics", http.StatusFound)
			}))
			defer srv.Close()

			require.Equal(t, "network_other", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("network_other_connection_refused", func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			addr := ln.Addr().String()
			require.NoError(t, ln.Close())

			client := &http.Client{Transport: &http.Transport{}}
			defer client.CloseIdleConnections()
			require.Equal(t, "network_other", runTargetScrape(t, "http://"+addr+"/metrics", client, nil))
		})

		t.Run("network_other_body_read_drop_uncompressed", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("response writer does not support hijacking")
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nmetric_a 1\n")
				_ = buf.Flush()
				_ = conn.Close()
			}))
			defer srv.Close()

			require.Equal(t, "network_other", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("network_other_body_read_drop_gzip", func(t *testing.T) {
			var gz bytes.Buffer
			zw := gzip.NewWriter(&gz)
			_, err := zw.Write([]byte("metric_a 1\n"))
			require.NoError(t, err)
			require.NoError(t, zw.Flush())
			partialGzip := gz.Bytes()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("response writer does not support hijacking")
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n", len(partialGzip)+50)
				_, _ = buf.Write(partialGzip)
				_ = buf.Flush()
				_ = conn.Close()
			}))
			defer srv.Close()

			require.Equal(t, "network_other", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("network_other_body_read_drop_zstd", func(t *testing.T) {
			enc, err := zstd.NewWriter(nil)
			require.NoError(t, err)
			defer enc.Close()
			fullZstd := enc.EncodeAll([]byte("metric_a 1\nmetric_b 2\n"), nil)
			partialZstd := fullZstd[:len(fullZstd)/2]

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("response writer does not support hijacking")
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Encoding: zstd\r\nContent-Length: %d\r\n\r\n", len(fullZstd)+50)
				_, _ = buf.Write(partialZstd)
				_ = buf.Flush()
				_ = conn.Close()
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(_ *scrapeLoop, ts *targetScraper) {
				ts.enableZstd = true
			})
			require.Equal(t, "network_other", area)
		})

		t.Run("http_4xx", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}))
			defer srv.Close()

			require.Equal(t, "http_4xx", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("http_5xx", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()

			require.Equal(t, "http_5xx", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("http_other_204", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			require.Equal(t, "http_other", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("http_other_302_no_redirect", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/other", http.StatusFound)
			}))
			defer srv.Close()

			client := srv.Client()
			client.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
			require.Equal(t, "http_other", runTargetScrape(t, srv.URL+"/metrics", client, nil))
		})

		t.Run("parse_invalid_exposition", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("not_a_valid_metric_line\n"))
			}))
			defer srv.Close()

			require.Equal(t, "parse", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("parse_unsupported_content_type", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"metric": 1}`))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.fallbackScrapeProtocol = ""
			})
			require.Equal(t, "parse", area)
		})

		t.Run("parse_corrupt_gzip", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write([]byte("not valid gzip data"))
			}))
			defer srv.Close()

			require.Equal(t, "parse", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("parse_zstd_disabled", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", "zstd")
				_, _ = w.Write([]byte("fake zstd"))
			}))
			defer srv.Close()

			require.Equal(t, "parse", runTargetScrape(t, srv.URL+"/metrics", srv.Client(), nil))
		})

		t.Run("parse_corrupt_zstd", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", "zstd")
				_, _ = w.Write([]byte("not valid zstd data"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(_ *scrapeLoop, ts *targetScraper) {
				ts.enableZstd = true
			})
			require.Equal(t, "parse", area)
		})

		t.Run("parse_missing_metric_name", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a{a=\"1\"} 1\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					return labels.NewBuilder(l).Del(model.MetricNameLabel).Labels()
				}
			})
			require.Equal(t, "parse", area)
		})

		t.Run("parse_invalid_label_name", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.validationScheme = model.LegacyValidation
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					return labels.NewBuilder(l).Set("bad.label", "1").Labels()
				}
			})
			require.Equal(t, "parse", area)
		})

		t.Run("parse_invalid_label_name_with_metadata_mutator", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.validationScheme = model.LegacyValidation
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					return labels.NewBuilder(l).Set("bad.label", "1").Labels()
				}
				sl.sampleMutatorWithMetadata = func(l labels.Labels, md metadata.Metadata) (labels.Labels, metadata.Metadata) {
					return labels.NewBuilder(l).Set("bad.label", "1").Labels(), md
				}
			})
			require.Equal(t, "parse", area)
		})

		t.Run("other_failing_round_tripper", func(t *testing.T) {
			client := &http.Client{Transport: failingRoundTripper{err: errors.New("unix socket client setup failed")}}
			require.Equal(t, "other", runTargetScrape(t, "http://127.0.0.1:1/metrics", client, nil))
		})

		t.Run("other_context_canceled", func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.parentCtx = ctx
			})
			require.Equal(t, "other", area)
		})

		t.Run("timeout", func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				<-release
				w.WriteHeader(http.StatusOK)
			}))
			defer func() {
				close(release)
				srv.Close()
			}()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, ts *targetScraper) {
				sl.timeout = 50 * time.Millisecond
				ts.timeout = 50 * time.Millisecond
			})
			require.Equal(t, "timeout", area)
		})

		t.Run("scrape_limit_body_size", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\nmetric_b 2\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(_ *scrapeLoop, ts *targetScraper) {
				ts.bodySizeLimit = 5
			})
			require.Equal(t, "scrape_limit", area)
		})

		t.Run("scrape_limit_sample_limit", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\nmetric_b 2\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.sampleLimit = 1
			})
			require.Equal(t, "scrape_limit", area)
		})

		t.Run("scrape_limit_label_limit", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a{a=\"1\",b=\"2\"} 1\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.labelLimits = &labelLimits{labelLimit: 1}
			})
			require.Equal(t, "scrape_limit", area)
		})

		t.Run("scrape_limit_label_name_length_limit", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a{very_long_label_name=\"1\"} 1\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.labelLimits = &labelLimits{labelNameLengthLimit: 5}
			})
			require.Equal(t, "scrape_limit", area)
		})

		t.Run("scrape_limit_label_value_length_limit", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a{a=\"very_long_label_value\"} 1\n"))
			}))
			defer srv.Close()

			area := runTargetScrape(t, srv.URL+"/metrics", srv.Client(), func(sl *scrapeLoop, _ *targetScraper) {
				sl.labelLimits = &labelLimits{labelValueLengthLimit: 5}
			})
			require.Equal(t, "scrape_limit", area)
		})

		t.Run("scrape_limit_target_limit", func(t *testing.T) {
			sp := &scrapePool{
				config: &config.ScrapeConfig{TargetLimit: 1},
				activeTargets: map[uint64]*Target{
					1: {},
					2: {},
				},
				metrics: newTestScrapeMetrics(t),
			}
			forcedErr := sp.refreshTargetLimitErr()
			require.Error(t, forcedErr)

			area := runTargetScrape(t, "http://127.0.0.1:1/metrics", &http.Client{}, func(sl *scrapeLoop, _ *targetScraper) {
				sl.setForcedError(forcedErr)
			})
			require.Equal(t, "scrape_limit", area)
		})

		t.Run("scrape_pool_sync_and_reload_wiring", func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("metric_a 1\n"))
			}))
			defer srv.Close()

			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			appTest := teststorage.NewAppendable()
			sa := selectAppendable(appTest, appV2)
			extraMetrics := true
			cfg := &config.ScrapeConfig{
				JobName:                    "test",
				Scheme:                     "https",
				MetricsPath:                "/metrics",
				ScrapeInterval:             model.Duration(200 * time.Millisecond),
				ScrapeTimeout:              model.Duration(200 * time.Millisecond),
				ScrapeProtocols:            config.DefaultScrapeProtocols,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
				ExtraScrapeMetrics:         &extraMetrics,
			}
			sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{skipJitterOffsetting: true}, newTestScrapeMetrics(t))
			require.NoError(t, err)
			defer sp.stop()

			hasFailedArea := func(wantArea string) bool {
				for _, s := range appTest.ResultSamples() {
					if s.L.Get(model.MetricNameLabel) == "scrapes_failed" && s.L.Get("area") == wantArea && s.V == 1.0 {
						return true
					}
				}
				return false
			}

			sp.Sync([]*targetgroup.Group{{
				Targets: []model.LabelSet{{
					model.AddressLabel: model.LabelValue(u.Host),
				}},
			}})
			require.Eventually(t, func() bool {
				return hasFailedArea("network_tls")
			}, 5*time.Second, 20*time.Millisecond, "expected scrapes_failed{area=network_tls} after scrapePool.Sync")

			reloadedCfg := *cfg
			reloadedCfg.ScrapeInterval = model.Duration(250 * time.Millisecond)
			require.NoError(t, sp.reload(&reloadedCfg))
			appTest.ResultReset()

			require.Eventually(t, func() bool {
				return hasFailedArea("network_tls")
			}, 5*time.Second, 20*time.Millisecond, "expected scrapes_failed{area=network_tls} after scrapePool.reload")
		})
	})
}

func TestScrapeLoopFailedScrapesStaleness(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		appTest := teststorage.NewAppendable()
		sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
			sl.reportExtraMetrics = true
		})

		ts := time.Unix(1000, 0)

		// 1. First scrape fails with timeout.
		scraper.scrapeFunc = func(context.Context, io.Writer) error {
			return context.DeadlineExceeded
		}
		sl.scrapeAndReport(time.Time{}, ts, nil)

		var failedSamples []sample
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
				failedSamples = append(failedSamples, s)
			}
		}
		require.Len(t, failedSamples, 1)
		require.Equal(t, "timeout", failedSamples[0].L.Get("area"))
		require.Equal(t, 1.0, failedSamples[0].V)

		// 2. Second scrape fails with the same area (timeout): no stale marker emitted.
		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		sl.scrapeAndReport(ts.Add(-15*time.Second), ts, nil)

		failedSamples = nil
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
				failedSamples = append(failedSamples, s)
			}
		}
		require.Len(t, failedSamples, 1)
		require.Equal(t, "timeout", failedSamples[0].L.Get("area"))
		require.Equal(t, 1.0, failedSamples[0].V)

		// 3. Third scrape fails with a different area (network_other):
		// emits 1 for network_other and a stale marker for timeout.
		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		scraper.scrapeFunc = func(context.Context, io.Writer) error {
			return &scrapeFailureError{area: scrapeFailureAreaNetworkOther, err: errors.New("connection refused")}
		}
		sl.scrapeAndReport(ts.Add(-15*time.Second), ts, nil)

		var sawNetworkOther, sawTimeoutStale bool
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(model.MetricNameLabel) != "scrapes_failed" {
				continue
			}
			switch s.L.Get("area") {
			case "network_other":
				sawNetworkOther = true
				require.Equal(t, 1.0, s.V)
			case "timeout":
				sawTimeoutStale = true
				require.True(t, value.IsStaleNaN(s.V), "expected stale NaN for timeout, got %x", math.Float64bits(s.V))
			default:
				t.Fatalf("unexpected scrapes_failed area %q", s.L.Get("area"))
			}
		}
		require.True(t, sawNetworkOther)
		require.True(t, sawTimeoutStale)

		// 4. Fourth scrape succeeds: emits stale marker for network_other.
		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		scraper.scrapeFunc = func(context.Context, io.Writer) error {
			return nil
		}
		sl.scrapeAndReport(ts.Add(-15*time.Second), ts, nil)

		failedSamples = nil
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
				failedSamples = append(failedSamples, s)
			}
		}
		require.Len(t, failedSamples, 1)
		require.Equal(t, "network_other", failedSamples[0].L.Get("area"))
		require.True(t, value.IsStaleNaN(failedSamples[0].V), "expected stale NaN for network_other, got %x", math.Float64bits(failedSamples[0].V))

		// 5. Fifth scrape succeeds again: emits no scrapes_failed sample.
		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		sl.scrapeAndReport(ts.Add(-15*time.Second), ts, nil)

		for _, s := range appTest.ResultSamples() {
			require.NotEqual(t, "scrapes_failed", s.L.Get(model.MetricNameLabel))
		}

		// 6. Sixth scrape fails with http_5xx, then reportStale runs (target disappears):
		// emits stale marker for http_5xx.
		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		scraper.scrapeFunc = func(context.Context, io.Writer) error {
			return &scrapeFailureError{area: scrapeFailureAreaHTTP5xx, err: errors.New("server returned HTTP status 503 Service Unavailable")}
		}
		sl.scrapeAndReport(ts.Add(-15*time.Second), ts, nil)

		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		app := sl.appender()
		require.NoError(t, sl.reportStale(app, ts))
		require.NoError(t, app.Commit())

		failedSamples = nil
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
				failedSamples = append(failedSamples, s)
			}
		}
		require.Len(t, failedSamples, 1)
		require.Equal(t, "http_5xx", failedSamples[0].L.Get("area"))
		require.True(t, value.IsStaleNaN(failedSamples[0].V), "expected stale NaN for http_5xx, got %x", math.Float64bits(failedSamples[0].V))

		// 7. Reusing scrapeCache across a reload preserves staleness emission on recovery.
		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		scraper.scrapeFunc = func(context.Context, io.Writer) error {
			return context.DeadlineExceeded
		}
		sl.scrapeAndReport(ts.Add(-15*time.Second), ts, nil)

		reloadedLoop, reloadedScraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(rsl *scrapeLoop) {
			rsl.reportExtraMetrics = true
			rsl.cache = sl.cache
		})
		appTest.ResultReset()
		ts = ts.Add(15 * time.Second)
		reloadedScraper.scrapeFunc = func(context.Context, io.Writer) error {
			return nil
		}
		reloadedLoop.scrapeAndReport(ts.Add(-15*time.Second), ts, nil)

		failedSamples = nil
		for _, s := range appTest.ResultSamples() {
			if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
				failedSamples = append(failedSamples, s)
			}
		}
		require.Len(t, failedSamples, 1)
		require.Equal(t, "timeout", failedSamples[0].L.Get("area"))
		require.True(t, value.IsStaleNaN(failedSamples[0].V), "expected stale NaN for timeout after reload, got %x", math.Float64bits(failedSamples[0].V))

		// 8. Target with an existing area label preserves target label precedence via exported_area
		// (and exported_exported_area when exported_area is also present on the target).
		for _, tc := range []struct {
			name            string
			targetLabels    labels.Labels
			wantFailureAttr string
		}{
			{
				name:            "target_area_label_collision",
				targetLabels:    labels.FromStrings("area", "zone-a", "job", "test"),
				wantFailureAttr: "exported_area",
			},
			{
				name:            "target_area_and_exported_area_collision",
				targetLabels:    labels.FromStrings("area", "zone-a", "exported_area", "custom", "job", "test"),
				wantFailureAttr: "exported_exported_area",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				collisionApp := teststorage.NewAppendable()
				target := NewTarget(tc.targetLabels, &config.ScrapeConfig{}, nil, nil)
				csl, cscraper := newTestScrapeLoop(t, withAppendable(collisionApp, appV2), func(sl *scrapeLoop) {
					sl.reportExtraMetrics = true
					sl.reportSampleMutator = func(l labels.Labels) labels.Labels {
						return mutateReportSampleLabels(l, target)
					}
				})
				cscraper.scrapeFunc = func(context.Context, io.Writer) error {
					return context.DeadlineExceeded
				}
				t0 := time.Unix(2000, 0)
				csl.scrapeAndReport(time.Time{}, t0, nil)

				var got []sample
				for _, s := range collisionApp.ResultSamples() {
					if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
						got = append(got, s)
					}
				}
				require.Len(t, got, 1)
				require.Equal(t, "zone-a", got[0].L.Get("area"))
				require.Equal(t, "timeout", got[0].L.Get(tc.wantFailureAttr))
				require.Equal(t, 1.0, got[0].V)

				// Switching failure area marks timeout stale and records network_other without colliding.
				collisionApp.ResultReset()
				cscraper.scrapeFunc = func(context.Context, io.Writer) error {
					return &scrapeFailureError{area: scrapeFailureAreaNetworkOther, err: errors.New("connection refused")}
				}
				t1 := t0.Add(15 * time.Second)
				csl.scrapeAndReport(t0, t1, nil)

				var sawNetworkOther, sawTimeoutStale bool
				for _, s := range collisionApp.ResultSamples() {
					if s.L.Get(model.MetricNameLabel) != "scrapes_failed" {
						continue
					}
					require.Equal(t, "zone-a", s.L.Get("area"))
					switch s.L.Get(tc.wantFailureAttr) {
					case "network_other":
						sawNetworkOther = true
						require.Equal(t, 1.0, s.V)
					case "timeout":
						sawTimeoutStale = true
						require.True(t, value.IsStaleNaN(s.V))
					default:
						t.Fatalf("unexpected %s=%q", tc.wantFailureAttr, s.L.Get(tc.wantFailureAttr))
					}
				}
				require.True(t, sawNetworkOther)
				require.True(t, sawTimeoutStale)

				// Recovery marks the active series stale.
				collisionApp.ResultReset()
				cscraper.scrapeFunc = func(context.Context, io.Writer) error {
					return nil
				}
				csl.scrapeAndReport(t1, t1.Add(15*time.Second), nil)

				got = nil
				for _, s := range collisionApp.ResultSamples() {
					if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
						got = append(got, s)
					}
				}
				require.Len(t, got, 1)
				require.Equal(t, "zone-a", got[0].L.Get("area"))
				require.Equal(t, "network_other", got[0].L.Get(tc.wantFailureAttr))
				require.True(t, value.IsStaleNaN(got[0].V))
			})
		}

		// 9. Failed commit restores lastScrapeFailedArea so staleness is retried on recovery
		// and uncommitted initial failures do not emit spurious stale markers.
		t.Run("commit_failure_restores_state", func(t *testing.T) {
			commitApp := teststorage.NewAppendable()
			failCommit := false
			wrappedApp := &failCommitAppendable{
				compatAppendable: commitApp,
				failCommit:       &failCommit,
			}
			csl, cscraper := newTestScrapeLoop(t, withAppendable(wrappedApp, appV2), func(sl *scrapeLoop) {
				sl.reportExtraMetrics = true
			})

			t0 := time.Unix(3000, 0)

			// Scrape 1 fails with timeout and commits.
			cscraper.scrapeFunc = func(context.Context, io.Writer) error {
				return context.DeadlineExceeded
			}
			csl.scrapeAndReport(time.Time{}, t0, nil)

			// Scrape 2 recovers, but Commit fails: lastScrapeFailedArea must remain timeout.
			commitApp.ResultReset()
			failCommit = true
			cscraper.scrapeFunc = func(context.Context, io.Writer) error {
				return nil
			}
			t1 := t0.Add(15 * time.Second)
			csl.scrapeAndReport(t0, t1, nil)
			require.Empty(t, commitApp.ResultSamples())

			// Scrape 3 recovers and commits: stale marker for timeout is retried.
			commitApp.ResultReset()
			failCommit = false
			t2 := t1.Add(15 * time.Second)
			csl.scrapeAndReport(t1, t2, nil)

			var got []sample
			for _, s := range commitApp.ResultSamples() {
				if s.L.Get(model.MetricNameLabel) == "scrapes_failed" {
					got = append(got, s)
				}
			}
			require.Len(t, got, 1)
			require.Equal(t, "timeout", got[0].L.Get("area"))
			require.True(t, value.IsStaleNaN(got[0].V))

			// Scrape 4 fails with network_other, but Commit fails: no active area recorded.
			commitApp.ResultReset()
			failCommit = true
			cscraper.scrapeFunc = func(context.Context, io.Writer) error {
				return &scrapeFailureError{area: scrapeFailureAreaNetworkOther, err: errors.New("connection refused")}
			}
			t3 := t2.Add(15 * time.Second)
			csl.scrapeAndReport(t2, t3, nil)
			require.Empty(t, commitApp.ResultSamples())

			// Scrape 5 succeeds and commits: no spurious stale marker is emitted.
			commitApp.ResultReset()
			failCommit = false
			cscraper.scrapeFunc = func(context.Context, io.Writer) error {
				return nil
			}
			t4 := t3.Add(15 * time.Second)
			csl.scrapeAndReport(t3, t4, nil)

			for _, s := range commitApp.ResultSamples() {
				require.NotEqual(t, "scrapes_failed", s.L.Get(model.MetricNameLabel))
			}
		})
	})
}

type failCommitAppendable struct {
	compatAppendable
	failCommit *bool
}

func (a *failCommitAppendable) Appender(ctx context.Context) storage.Appender {
	return &failCommitAppender{
		Appender:   a.compatAppendable.Appender(ctx),
		failCommit: a.failCommit,
	}
}

func (a *failCommitAppendable) AppenderV2(ctx context.Context) storage.AppenderV2 {
	return &failCommitAppenderV2{
		AppenderV2: a.compatAppendable.AppenderV2(ctx),
		failCommit: a.failCommit,
	}
}

type failCommitAppender struct {
	storage.Appender
	failCommit *bool
}

func (a *failCommitAppender) Commit() error {
	if *a.failCommit {
		_ = a.Rollback()
		return errors.New("commit failed")
	}
	return a.Appender.Commit()
}

type failCommitAppenderV2 struct {
	storage.AppenderV2
	failCommit *bool
}

func (a *failCommitAppenderV2) Commit() error {
	if *a.failCommit {
		_ = a.Rollback()
		return errors.New("commit failed")
	}
	return a.AppenderV2.Commit()
}

func TestSetOptionsHandlingStaleness(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testSetOptionsHandlingStaleness(t, appV2)
	})
}

func testSetOptionsHandlingStaleness(t *testing.T, appV2 bool) {
	s := teststorage.New(t, func(opt *tsdb.Options) {
		opt.OutOfOrderTimeWindow = 600000
	})

	signal := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Function to run the scrape loop
	runScrapeLoop := func(ctx context.Context, t *testing.T, cue int, action func(*scrapeLoop)) {
		sl, scraper := newTestScrapeLoop(t, withAppendable(s, appV2), func(sl *scrapeLoop) {
			sl.ctx = ctx
		})

		numScrapes := 0
		scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
			numScrapes++
			if numScrapes == cue {
				action(sl)
			}
			_, _ = fmt.Fprintf(w, "metric_a{a=\"1\",b=\"1\"} %d\n", 42+numScrapes)
			return nil
		}
		sl.run(nil)
	}
	go func() {
		runScrapeLoop(ctx, t, 2, func(sl *scrapeLoop) {
			go sl.stop()
			// Wait a bit then start a new target.
			time.Sleep(100 * time.Millisecond)
			go func() {
				runScrapeLoop(ctx, t, 4, func(*scrapeLoop) {
					cancel()
				})
				signal <- struct{}{}
			}()
		})
	}()

	select {
	case <-signal:
	case <-time.After(10 * time.Second):
		t.Fatal("Scrape wasn't stopped.")
	}

	ctx1, cancel := context.WithCancel(t.Context())
	defer cancel()

	q, err := s.Querier(0, time.Now().UnixNano())

	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })

	series := q.Select(ctx1, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "metric_a"))

	var results []sample
	for series.Next() {
		it := series.At().Iterator(nil)
		for it.Next() == chunkenc.ValFloat {
			t, v := it.At()
			results = append(results, sample{
				L: series.At().Labels(),
				T: t,
				V: v,
			})
		}
		require.NoError(t, it.Err())
	}
	require.NoError(t, series.Err())
	var c int
	for _, s := range results {
		if value.IsStaleNaN(s.V) {
			c++
		}
	}
	require.Zero(t, c, "invalid count of staleness markers after stopping the engine")
}

func TestScrapeLoopRunCreatesStaleMarkersOnFailedScrape(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRunCreatesStaleMarkersOnFailedScrape(t, appV2)
	})
}

func testScrapeLoopRunCreatesStaleMarkersOnFailedScrape(t *testing.T, appV2 bool) {
	signal := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(t.Context())
	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
		// Since we're writing samples directly below we need to provide a protocol fallback.
		sl.fallbackScrapeProtocol = "text/plain"
	})

	// Succeed once, several failures, then stop.
	numScrapes := 0
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		numScrapes++

		switch numScrapes {
		case 1:
			_, _ = w.Write([]byte("metric_a 42\n"))
			return nil
		case 5:
			cancel()
		}
		return errors.New("scrape failed")
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape wasn't stopped.")
	}

	got := appTest.ResultSamples()
	// 1 successfully scraped sample
	// 1 stale marker after first fail
	// 5x 5 report samples for each scrape successful or not.
	require.Len(t, got, 27, "Appended samples not as expected:\n%s", appTest)
	require.Equal(t, 42.0, got[0].V, "Appended first sample not as expected")
	require.True(t, value.IsStaleNaN(got[6].V),
		"Appended second sample not as expected. Wanted: stale NaN Got: %x", math.Float64bits(got[6].V))
}

func TestScrapeLoopRunCreatesStaleMarkersOnParseFailure(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRunCreatesStaleMarkersOnParseFailure(t, appV2)
	})
}

func testScrapeLoopRunCreatesStaleMarkersOnParseFailure(t *testing.T, appV2 bool) {
	signal := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(t.Context())
	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
		// Since we're writing samples directly below we need to provide a protocol fallback.
		sl.fallbackScrapeProtocol = "text/plain"
	})

	// Succeed once, several failures, then stop.
	numScrapes := 0
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		numScrapes++

		switch numScrapes {
		case 1:
			_, _ = w.Write([]byte("metric_a 42\n"))
			return nil
		case 2:
			_, _ = w.Write([]byte("7&-\n"))
			return nil
		case 3:
			cancel()
		}
		return errors.New("scrape failed")
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	select {
	case <-signal:
		// TODO(bwplotka): Prone to flakiness, depend on atomic numScrapes.
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape wasn't stopped.")
	}

	got := appTest.ResultSamples()
	// 1 successfully scraped sample
	// 1 stale marker after first fail
	// 3x 5 report samples for each scrape successful or not.
	require.Len(t, got, 17, "Appended samples not as expected:\n%s", appTest)
	require.Equal(t, 42.0, got[0].V, "Appended first sample not as expected")
	require.True(t, value.IsStaleNaN(got[6].V),
		"Appended second sample not as expected. Wanted: stale NaN Got: %x", math.Float64bits(got[6].V))
}

// If we have a target with sample_limit set and scrape initially works, but then we hit the sample_limit error,
// then we don't expect to see any StaleNaNs appended for the series that disappeared due to sample_limit error.
func TestScrapeLoopRunCreatesStaleMarkersOnSampleLimit(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRunCreatesStaleMarkersOnSampleLimit(t, appV2)
	})
}

func testScrapeLoopRunCreatesStaleMarkersOnSampleLimit(t *testing.T, appV2 bool) {
	signal := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(t.Context())
	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
		// Since we're writing samples directly below we need to provide a protocol fallback.
		sl.fallbackScrapeProtocol = "text/plain"
		sl.sampleLimit = 4
	})

	// Succeed once, several failures, then stop.
	numScrapes := 0
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		numScrapes++
		switch numScrapes {
		case 1:
			_, _ = w.Write([]byte("metric_a 10\nmetric_b 10\nmetric_c 10\nmetric_d 10\n"))
			return nil
		case 2:
			_, _ = w.Write([]byte("metric_a 20\nmetric_b 20\nmetric_c 20\nmetric_d 20\nmetric_e 999\n"))
			return nil
		case 3:
			_, _ = w.Write([]byte("metric_a 30\nmetric_b 30\nmetric_c 30\nmetric_d 30\n"))
			return nil
		case 4:
			cancel()
		}
		return errors.New("scrape failed")
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape wasn't stopped.")
	}

	got := appTest.ResultSamples()

	// 4 scrapes in total:
	// #1 - success - 4 samples appended + 5 report series
	// #2 - sample_limit exceeded - no samples appended, only 5 report series
	// #3 - success - 4 samples appended + 5 report series
	// #4 - scrape canceled - 4 StaleNaNs appended because of scrape error + 5 report series
	require.Len(t, got, (4+5)+5+(4+5)+(4+5), "Appended samples not as expected:\n%s", appTest)
	// Expect first 4 samples to be metric_X [0-3].
	for i := range 4 {
		require.Equal(t, 10.0, got[i].V, "Appended %d sample not as expected", i)
	}
	// Next 5 samples are report series [4-8].
	// Next 5 samples are report series for the second scrape [9-13].
	// Expect first 4 samples to be metric_X from the third scrape [14-17].
	for i := 14; i <= 17; i++ {
		require.Equal(t, 30.0, got[i].V, "Appended %d sample not as expected", i)
	}
	// Next 5 samples are report series [18-22].
	// Next 5 samples are report series [23-26].
	for i := 23; i <= 26; i++ {
		require.True(t, value.IsStaleNaN(got[i].V),
			"Appended second sample not as expected. Wanted: stale NaN Got: %x", math.Float64bits(got[i].V))
	}
}

func TestScrapeLoopSeriesRefChange(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopSeriesRefChange(t, appV2)
	})
}

// testScrapeLoopSeriesRefChange tests scrapes against a storage that hands out a new
// storage.SeriesRef for a series it already gave a reference for, e.g. because the
// series was garbage collected and had to be recreated. The scrape loop has to pick up
// the new reference, without mistaking the series for one that stopped being exposed.
func testScrapeLoopSeriesRefChange(t *testing.T, appV2 bool) {
	const scrapeInterval = 15 * time.Second

	firstScrape := time.Unix(1600000000, 0)
	metricA := labels.FromStrings(model.MetricNameLabel, "metric_a")
	metricB := labels.FromStrings(model.MetricNameLabel, "metric_b")

	scrapeTime := func(scrape int) time.Time {
		return firstScrape.Add(time.Duration(scrape) * scrapeInterval)
	}
	sampleAtMs := func(ms int64, v float64) teststorage.Sample {
		return teststorage.Sample{L: metricA, T: ms, V: v}
	}
	sampleAt := func(scrape int, v float64) teststorage.Sample {
		return sampleAtMs(timestamp.FromTime(scrapeTime(scrape)), v)
	}
	staleAt := func(scrape int) teststorage.Sample {
		return sampleAt(scrape, math.Float64frombits(value.StaleNaN))
	}

	// A timestamp the target exposes for the second scrape, one second before that
	// scrape happens, so it is visible whether the scrape loop honoured it.
	explicitTS := timestamp.FromTime(scrapeTime(1)) - 1000
	explicitTSBody := fmt.Sprintf("metric_a 2 %d\n", explicitTS)

	// scrape is a single scrape of the target, together with the reference the storage
	// hands out while it is appended.
	type scrape struct {
		body string
		ref  storage.SeriesRef
		refB storage.SeriesRef
	}

	for _, tc := range []struct {
		name string

		scrapes []scrape

		expectedSamples []teststorage.Sample
		expectedRef     storage.SeriesRef // Reference cached once all scrapes are done.
	}{
		{
			name: "reference stays the same",
			scrapes: []scrape{
				{body: "metric_a 1\n", ref: 100},
				{body: "metric_a 2\n", ref: 100},
			},
			expectedSamples: []teststorage.Sample{sampleAt(0, 1), sampleAt(1, 2)},
			expectedRef:     100,
		},
		{
			name: "reference changes while the series is still exposed",
			scrapes: []scrape{
				{body: "metric_a 1\n", ref: 100},
				{body: "metric_a 2\n", ref: 200},
				{body: "metric_a 3\n", ref: 200},
			},
			expectedSamples: []teststorage.Sample{sampleAt(0, 1), sampleAt(1, 2), sampleAt(2, 3)},
			expectedRef:     200,
		},
		{
			name: "reference changes on every scrape",
			scrapes: []scrape{
				{body: "metric_a 1\n", ref: 100},
				{body: "metric_a 2\n", ref: 200},
				{body: "metric_a 3\n", ref: 300},
			},
			expectedSamples: []teststorage.Sample{sampleAt(0, 1), sampleAt(1, 2), sampleAt(2, 3)},
			expectedRef:     300,
		},
		{
			name: "series stops being exposed after the reference changed",
			scrapes: []scrape{
				{body: "metric_a 1\n", ref: 100},
				{body: "metric_a 2\n", ref: 200},
				{body: "", ref: 200},
			},
			expectedSamples: []teststorage.Sample{sampleAt(0, 1), sampleAt(1, 2), staleAt(2)},
			expectedRef:     200,
		},
		// A series that starts carrying an explicit timestamp drops out of the staleness
		// tracking and gets a stale marker, even though the target still exposes it. The
		// next two cases pin that down, to make sure a changing reference does not make
		// the scrape loop behave differently than an unchanged one.
		{
			name: "explicit timestamp appears, reference stays the same",
			scrapes: []scrape{
				{body: "metric_a 1\n", ref: 100},
				{body: explicitTSBody, ref: 100},
			},
			expectedSamples: []teststorage.Sample{sampleAt(0, 1), sampleAtMs(explicitTS, 2), staleAt(1)},
			expectedRef:     100,
		},
		{
			name: "explicit timestamp appears and the reference changes",
			scrapes: []scrape{
				{body: "metric_a 1\n", ref: 100},
				{body: explicitTSBody, ref: 200},
			},
			expectedSamples: []teststorage.Sample{sampleAt(0, 1), sampleAtMs(explicitTS, 2), staleAt(1)},
			expectedRef:     200,
		},
		{
			name: "old reference reused by another series in the same scrape",
			scrapes: []scrape{
				{body: "metric_a 1\n", ref: 100},
				{body: "metric_b 10\nmetric_a 2\n", ref: 200, refB: 100},
				{body: "metric_a 3\n", ref: 200},
			},
			expectedSamples: []teststorage.Sample{
				sampleAt(0, 1),
				{L: metricB, T: timestamp.FromTime(scrapeTime(1)), V: 10},
				sampleAt(1, 2),
				sampleAt(2, 3),
				{L: metricB, T: timestamp.FromTime(scrapeTime(2)), V: math.Float64frombits(value.StaleNaN)},
			},
			expectedRef: 200,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ref, refB storage.SeriesRef
			app := teststorage.NewAppendable().WithRefFn(func(l labels.Labels) storage.SeriesRef {
				if l.Get(model.MetricNameLabel) == "metric_b" {
					return refB
				}
				return ref
			})
			sl, _ := newTestScrapeLoop(t, withAppendable(app, appV2))

			for i, s := range tc.scrapes {
				ref = s.ref
				refB = s.refB

				appender := sl.appender()
				_, _, _, err := appender.append([]byte(s.body), "text/plain", scrapeTime(i))
				require.NoError(t, err)
				require.NoError(t, appender.Commit())
			}

			teststorage.RequireEqual(t, tc.expectedSamples, app.ResultSamples())

			ce, ok := sl.cache.series[xxhash.Sum64([]byte("metric_a"))]
			require.True(t, ok)
			require.Equal(t, tc.expectedRef, ce.ref)
		})
	}
}

type immutableLabelsTestStorage struct {
	storage.Storage
}

type immutableLabelsTestAppender struct {
	storage.Appender
}

func (a immutableLabelsTestAppender) GetRef(lset labels.Labels, hash uint64) (storage.SeriesRef, labels.Labels) {
	if gr, ok := a.Appender.(storage.GetRef); ok {
		return gr.GetRef(lset, hash)
	}
	return 0, labels.EmptyLabels()
}

func (immutableLabelsTestAppender) ImmutableGetRefLabels() bool { return true }

type immutableLabelsTestAppenderV2 struct {
	storage.AppenderV2
}

func (a immutableLabelsTestAppenderV2) GetRef(lset labels.Labels, hash uint64) (storage.SeriesRef, labels.Labels) {
	if gr, ok := a.AppenderV2.(storage.GetRef); ok {
		return gr.GetRef(lset, hash)
	}
	return 0, labels.EmptyLabels()
}

func (immutableLabelsTestAppenderV2) ImmutableGetRefLabels() bool { return true }

func (s immutableLabelsTestStorage) Appender(ctx context.Context) storage.Appender {
	return immutableLabelsTestAppender{Appender: s.Storage.Appender(ctx)}
}

func (s immutableLabelsTestStorage) AppenderV2(ctx context.Context) storage.AppenderV2 {
	return immutableLabelsTestAppenderV2{AppenderV2: s.Storage.AppenderV2(ctx)}
}

// TestScrapeLoopAppendLabelsFromStorage checks which labels the scrape cache
// keeps for a series that the storage already holds, for example after a restart.
func TestScrapeLoopAppendLabelsFromStorage(t *testing.T) {
	metricA := labels.FromStrings(model.MetricNameLabel, "metric_a")
	mrc := []*relabel.Config{
		{
			SourceLabels:         model.LabelNames{model.MetricNameLabel},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("raw_metric_a"),
			TargetLabel:          model.MetricNameLabel,
			Replacement:          "metric_a",
			Action:               relabel.Replace,
			NameValidationScheme: model.UTF8Validation,
		},
	}

	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		for _, immutableStorage := range []bool{false, true} {
			t.Run(fmt.Sprintf("immutableStorage=%v", immutableStorage), func(t *testing.T) {
				for _, hasMRC := range []bool{false, true} {
					t.Run(fmt.Sprintf("hasMRC=%v", hasMRC), func(t *testing.T) {
						expectReuse := immutableStorage || labels.ImplementationName != "dedupelabels"

						for _, tc := range []struct {
							name string
							// Whether the storage holds metric_a before the scrape.
							inStorage bool
							// Whether the appendable passes GetRef through to the primary storage.
							withGetRef bool
							// Whether metric_b is cached by an earlier scrape.
							warmCache bool
							// Whether an earlier scrape failed. Its report series are cached.
							failedScrape bool
							// Whether the cache entry of metric_a shares the storage's labels.
							shared bool
						}{
							{name: "series in storage, empty cache", inStorage: true, withGetRef: true, shared: expectReuse},
							// The storage keeps the labels it got from the scrape.
							{name: "series not in storage, empty cache", withGetRef: true, shared: true},
							{name: "series in storage, appendable without GetRef", inStorage: true},
							{name: "series in storage, warm cache", inStorage: true, withGetRef: true, warmCache: true},
							{name: "series in storage, failed earlier scrape", inStorage: true, withGetRef: true, failedScrape: true, shared: expectReuse},
						} {
							t.Run(tc.name, func(t *testing.T) {
								tsdbStorage := teststorage.New(t)
								var primary storage.Storage = tsdbStorage
								if immutableStorage {
									primary = immutableLabelsTestStorage{Storage: tsdbStorage}
								}
								// Like Prometheus, append through a fanout with the local storage as primary.
								var app compatAppendable = storage.NewFanout(nil, primary)
								if !tc.withGetRef {
									app = teststorage.NewAppendable().Then(tsdbStorage)
								}
								target := &Target{}
								sl, scraper := newTestScrapeLoop(t, withAppendable(app, appV2), func(sl *scrapeLoop) {
									if hasMRC {
										sl.mrc = mrc
										sl.sampleMutator = func(l labels.Labels) labels.Labels {
											return mutateSampleLabels(l, target, false, mrc)
										}
									}
								})

								ts := time.Now()
								if tc.failedScrape {
									scraper.scrapeFunc = func(context.Context, io.Writer) error { return errors.New("scrape failed") }
									sl.scrapeAndReport(time.Time{}, ts, nil)
									require.NotEmpty(t, sl.cache.series)
								}
								if tc.warmCache {
									scrapeApp := sl.appender()
									_, _, _, err := scrapeApp.append([]byte("metric_b 1\n"), "text/plain", ts)
									require.NoError(t, err)
									require.NoError(t, scrapeApp.Commit())
								}
								if tc.inStorage {
									storageApp := tsdbStorage.AppenderV2(t.Context())
									_, err := storageApp.Append(0, metricA, 0, timestamp.FromTime(ts), 1, nil, nil, storage.AOptions{})
									require.NoError(t, err)
									require.NoError(t, storageApp.Commit())
								}

								exposedMetricA := "metric_a"
								if hasMRC {
									exposedMetricA = "raw_metric_a"
								}
								payload := fmt.Sprintf("# TYPE %s gauge\n# HELP %s help\n%s 2\nmetric_b 2\n", exposedMetricA, exposedMetricA, exposedMetricA)
								scrapeApp := sl.appender()
								_, _, _, err := scrapeApp.append([]byte(payload), "text/plain", ts.Add(time.Minute))
								require.NoError(t, err)
								require.NoError(t, scrapeApp.Commit())

								ce, ok := sl.cache.series[xxhash.Sum64([]byte(exposedMetricA))]
								require.True(t, ok)
								checkApp := tsdbStorage.AppenderV2(t.Context())
								t.Cleanup(func() { _ = checkApp.Rollback() })
								ref, storageLabels := checkApp.(storage.GetRef).GetRef(metricA, metricA.Hash())
								require.Equal(t, ref, ce.ref)
								testutil.RequireEqual(t, metricA, ce.lset)
								name, storageName := ce.lset.Get(model.MetricNameLabel), storageLabels.Get(model.MetricNameLabel)
								require.Equal(t, tc.shared, unsafe.StringData(name) == unsafe.StringData(storageName))
							})
						}
					})
				}
			})
		}
	})
}

func TestScrapeLoopCache(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopCache(t, appV2)
	})
}

func testScrapeLoopCache(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	signal := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(t.Context())
	appTest := teststorage.NewAppendable().Then(s)
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
		sl.l = promslog.New(&promslog.Config{})
		// Since we're writing samples directly below we need to provide a protocol fallback.
		sl.fallbackScrapeProtocol = "text/plain"
		// Decreasing the scrape interval could make the test fail, as multiple scrapes might be initiated at identical millisecond timestamps.
		// See https://github.com/prometheus/prometheus/issues/12727.
		sl.interval = 100 * time.Millisecond
	})

	numScrapes := 0
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		switch numScrapes {
		case 1, 2:
			_, ok := sl.cache.series[xxhash.Sum64([]byte("metric_a"))]
			require.True(t, ok, "metric_a missing from cache after scrape %d", numScrapes)
			_, ok = sl.cache.series[xxhash.Sum64([]byte("metric_b"))]
			require.True(t, ok, "metric_b missing from cache after scrape %d", numScrapes)
		case 3:
			_, ok := sl.cache.series[xxhash.Sum64([]byte("metric_a"))]
			require.True(t, ok, "metric_a missing from cache after scrape %d", numScrapes)
			_, ok = sl.cache.series[xxhash.Sum64([]byte("metric_b"))]
			require.False(t, ok, "metric_b present in cache after scrape %d", numScrapes)
		}

		numScrapes++
		switch numScrapes {
		case 1:
			_, _ = w.Write([]byte("metric_a 42\nmetric_b 43\n"))
			return nil
		case 3:
			_, _ = w.Write([]byte("metric_a 44\n"))
			return nil
		case 4:
			cancel()
		}
		return errors.New("scrape failed")
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape wasn't stopped.")
	}

	// 3 successfully scraped samples
	// 3 stale marker after samples were missing.
	// 4x 5 report samples for each scrape successful or not.
	require.Len(t, appTest.ResultSamples(), 26, "Appended samples not as expected:\n%s", appTest)
}

func TestScrapeLoopCacheMemoryExhaustionProtection(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopCacheMemoryExhaustionProtection(t, appV2)
	})
}

func testScrapeLoopCacheMemoryExhaustionProtection(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	signal := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(t.Context())
	sl, scraper := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable().Then(s), appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
	})
	numScrapes := 0
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		numScrapes++
		if numScrapes < 5 {
			s := ""
			for i := range 500 {
				s = fmt.Sprintf("%smetric_%d_%d 42\n", s, i, numScrapes)
			}
			_, _ = w.Write([]byte(s + "&"))
		} else {
			cancel()
		}
		return nil
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape wasn't stopped.")
	}

	require.LessOrEqual(t, len(sl.cache.series), 2000, "More than 2000 series cached.")
}

func TestScrapeLoopAppend_HonorLabels(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendHonorLabels(t, appV2)
	})
}

func testScrapeLoopAppendHonorLabels(t *testing.T, appV2 bool) {
	for _, test := range []struct {
		title           string
		honorLabels     bool
		scrapeText      string
		discoveryLabels []string
		expLset         labels.Labels
	}{
		{
			// On label collision, when "honor_labels" is not set, prefix is added.
			title:           "HonorLabels=false",
			scrapeText:      `metric{n="1"} 1`,
			discoveryLabels: []string{"n", "2"},
			expLset:         labels.FromStrings("__name__", "metric", "exported_n", "1", "n", "2"),
		},
		{
			// Case where SD already has the prefixed label - it shouldn't be overridden.
			title:           "HonorLabels=false;exported prefix already exists in SD",
			scrapeText:      `metric{n="1"} 1`,
			discoveryLabels: []string{"n", "2", "exported_n", "2"},
			expLset:         labels.FromStrings("__name__", "metric", "n", "2", "exported_n", "2", "exported_exported_n", "1"),
		},
		{
			// Labels with no value need to be removed as these should not be ingested.
			title:           "HonorLabels=false;empty label",
			scrapeText:      `metric{n=""} 1`,
			discoveryLabels: nil,
			expLset:         labels.FromStrings("__name__", "metric"),
		},
		{
			// On label collision, when "honor_labels" is true, label is overridden.
			title:           "HonorLabels=true",
			honorLabels:     true,
			scrapeText:      `metric{n="1"} 1`,
			discoveryLabels: []string{"n", "2"},
			expLset:         labels.FromStrings("__name__", "metric", "n", "1"),
		},
	} {
		t.Run(test.title, func(t *testing.T) {
			discoveryLabels := &Target{
				labels: labels.FromStrings(test.discoveryLabels...),
			}

			appTest := teststorage.NewAppendable()
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					return mutateSampleLabels(l, discoveryLabels, test.honorLabels, nil)
				}
				sl.reportSampleMutator = func(l labels.Labels) labels.Labels {
					return mutateReportSampleLabels(l, discoveryLabels)
				}
			})

			now := time.Now()

			app := sl.appender()
			_, _, _, err := app.append([]byte(test.scrapeText), "text/plain", now)
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			expected := []sample{
				{
					L: test.expLset,
					T: timestamp.FromTime(now),
					V: 1,
				},
			}
			teststorage.RequireEqual(t, expected, appTest.ResultSamples())
		})
	}
}

func TestScrapeLoopAppendForConflictingPrefixedLabels(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendForConflictingPrefixedLabels(t, appV2)
	})
}

func testScrapeLoopAppendForConflictingPrefixedLabels(t *testing.T, appV2 bool) {
	for _, tc := range []struct {
		name          string
		targetLabels  []string
		exposedLabels string
		expected      []string
	}{
		{
			name:          "One target label collides with existing label",
			targetLabels:  []string{"foo", "2"},
			exposedLabels: `metric{foo="1"} 0`,
			expected:      []string{"__name__", "metric", "exported_foo", "1", "foo", "2"},
		},

		{
			name:          "One target label collides with existing label, plus target label already with prefix 'exported'",
			targetLabels:  []string{"foo", "2", "exported_foo", "3"},
			exposedLabels: `metric{foo="1"} 0`,
			expected:      []string{"__name__", "metric", "exported_exported_foo", "1", "exported_foo", "3", "foo", "2"},
		},
		{
			name:          "One target label collides with existing label, plus existing label already with prefix 'exported",
			targetLabels:  []string{"foo", "3"},
			exposedLabels: `metric{foo="1", exported_foo="2"} 0`,
			expected:      []string{"__name__", "metric", "exported_exported_foo", "1", "exported_foo", "2", "foo", "3"},
		},
		{
			name:          "One target label collides with existing label, both already with prefix 'exported'",
			targetLabels:  []string{"exported_foo", "2"},
			exposedLabels: `metric{exported_foo="1"} 0`,
			expected:      []string{"__name__", "metric", "exported_exported_foo", "1", "exported_foo", "2"},
		},
		{
			name:          "Two target labels collide with existing labels, both with and without prefix 'exported'",
			targetLabels:  []string{"foo", "3", "exported_foo", "4"},
			exposedLabels: `metric{foo="1", exported_foo="2"} 0`,
			expected: []string{
				"__name__", "metric", "exported_exported_foo", "1", "exported_exported_exported_foo",
				"2", "exported_foo", "4", "foo", "3",
			},
		},
		{
			name:          "Extreme example",
			targetLabels:  []string{"foo", "0", "exported_exported_foo", "1", "exported_exported_exported_foo", "2"},
			exposedLabels: `metric{foo="3", exported_foo="4", exported_exported_exported_foo="5"} 0`,
			expected: []string{
				"__name__", "metric",
				"exported_exported_exported_exported_exported_foo", "5",
				"exported_exported_exported_exported_foo", "3",
				"exported_exported_exported_foo", "2",
				"exported_exported_foo", "1",
				"exported_foo", "4",
				"foo", "0",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appTest := teststorage.NewAppendable()
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					return mutateSampleLabels(l, &Target{labels: labels.FromStrings(tc.targetLabels...)}, false, nil)
				}
			})

			app := sl.appender()
			_, _, _, err := app.append([]byte(tc.exposedLabels), "text/plain", time.Date(2000, 1, 1, 1, 0, 0, 0, time.UTC))
			require.NoError(t, err)

			require.NoError(t, app.Commit())

			teststorage.RequireEqual(t, []sample{
				{
					L: labels.FromStrings(tc.expected...),
					T: timestamp.FromTime(time.Date(2000, 1, 1, 1, 0, 0, 0, time.UTC)),
					V: 0,
				},
			}, appTest.ResultSamples())
		})
	}
}

func TestScrapeLoopAppendCacheEntryButErrNotFound(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendCacheEntryButErrNotFound(t, appV2)
	})
}

func testScrapeLoopAppendCacheEntryButErrNotFound(t *testing.T, appV2 bool) {
	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	fakeRef := storage.SeriesRef(1)
	expValue := float64(1)
	metric := []byte(`metric{n="1"} 1`)
	p, warning := textparse.New(metric, "text/plain", labels.NewSymbolTable(), textparse.ParserOptions{})
	require.NotNil(t, p)
	require.NoError(t, warning)

	var lset labels.Labels
	_, err := p.Next()
	require.NoError(t, err)
	p.Labels(&lset)

	// Create a fake entry in the cache.
	sl.cache.addRef(xxhash.Sum64(metric), fakeRef, lset, nil)
	now := time.Now()

	app := sl.appender()
	_, _, _, err = app.append(metric, "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	expected := []sample{
		{
			L: lset,
			T: timestamp.FromTime(now),
			V: expValue,
		},
	}
	teststorage.RequireEqual(t, expected, appTest.ResultSamples())
}

type appendableFunc func(ctx context.Context) storage.Appender

func (a appendableFunc) Appender(ctx context.Context) storage.Appender { return a(ctx) }

func TestScrapeLoopAppendSampleLimit(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendSampleLimit(t, appV2)
	})
}

func testScrapeLoopAppendSampleLimit(t *testing.T, appV2 bool) {
	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, func(sl *scrapeLoop) {
		if appV2 {
			sl.appendableV2 = appendableV2Func(func(ctx context.Context) storage.AppenderV2 {
				// Chain appTest to verify what samples passed through.
				return &limitAppenderV2{AppenderV2: appTest.AppenderV2(ctx), limit: 1}
			})
		} else {
			sl.appendable = appendableFunc(func(ctx context.Context) storage.Appender {
				// Chain appTest to verify what samples passed through.
				return &limitAppender{Appender: appTest.Appender(ctx), limit: 1}
			})
		}

		sl.sampleMutator = func(l labels.Labels) labels.Labels {
			if l.Has("deleteme") {
				return labels.EmptyLabels()
			}
			return l
		}
		sl.sampleLimit = 1 // Same as limitAppender.limit
	})

	// Get the value of the Counter before performing append.
	beforeMetric := dto.Metric{}
	err := sl.metrics.targetScrapeSampleLimit.Write(&beforeMetric)
	require.NoError(t, err)

	beforeMetricValue := beforeMetric.GetCounter().GetValue()

	now := time.Now()
	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("metric_a 1\nmetric_b 1\nmetric_c 1\n"), "text/plain", now)
	require.ErrorIs(t, err, errSampleLimit)
	require.NoError(t, app.Rollback())
	require.Equal(t, 3, total)
	require.Equal(t, 3, added)
	require.Equal(t, 1, seriesAdded)

	// Check that the Counter has been incremented a single time for the scrape,
	// not multiple times for each sample.
	metric := dto.Metric{}
	err = sl.metrics.targetScrapeSampleLimit.Write(&metric)
	require.NoError(t, err)

	v := metric.GetCounter().GetValue()
	change := v - beforeMetricValue
	require.Equal(t, 1.0, change, "Unexpected change of sample limit metric: %f", change)

	// And verify that we got the samples that fit under the limit.
	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now),
			V: 1,
		},
	}
	teststorage.RequireEqual(t, want, appTest.RolledbackSamples(), "Appended samples not as expected:\n%s", appTest)

	now = time.Now()
	app = sl.appender()
	total, added, seriesAdded, err = app.append([]byte("metric_a 1\nmetric_b 1\nmetric_c{deleteme=\"yes\"} 1\nmetric_d 1\nmetric_e 1\nmetric_f 1\nmetric_g 1\nmetric_h{deleteme=\"yes\"} 1\nmetric_i{deleteme=\"yes\"} 1\n"), "text/plain", now)
	require.ErrorIs(t, err, errSampleLimit)
	require.NoError(t, app.Rollback())
	require.Equal(t, 9, total)
	require.Equal(t, 6, added)
	require.Equal(t, 1, seriesAdded)
}

func TestScrapeLoop_HistogramBucketLimit(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopHistogramBucketLimit(t, appV2)
	})
}

func testScrapeLoopHistogramBucketLimit(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, func(sl *scrapeLoop) {
		if appV2 {
			sl.appendableV2 = appendableV2Func(func(ctx context.Context) storage.AppenderV2 {
				return &bucketLimitAppenderV2{AppenderV2: teststorage.NewAppendable().AppenderV2(ctx), limit: 2}
			})
		} else {
			sl.appendable = appendableFunc(func(ctx context.Context) storage.Appender {
				return &bucketLimitAppender{Appender: teststorage.NewAppendable().Appender(ctx), limit: 2}
			})
		}

		sl.enableNativeHistogramScraping = true
		sl.sampleMutator = func(l labels.Labels) labels.Labels {
			if l.Has("deleteme") {
				return labels.EmptyLabels()
			}
			return l
		}
	})
	app := sl.appender()

	metric := dto.Metric{}
	err := sl.metrics.targetScrapeNativeHistogramBucketLimit.Write(&metric)
	require.NoError(t, err)
	beforeMetricValue := metric.GetCounter().GetValue()

	nativeHistogram := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Namespace:                      "testing",
			Name:                           "example_native_histogram",
			Help:                           "This is used for testing",
			ConstLabels:                    map[string]string{"some": "value"},
			NativeHistogramBucketFactor:    1.1, // 10% increase from bucket to bucket
			NativeHistogramMaxBucketNumber: 100, // intentionally higher than the limit we'll use in the scraper
		},
		[]string{"size"},
	)
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(nativeHistogram))
	nativeHistogram.WithLabelValues("S").Observe(1.0)
	nativeHistogram.WithLabelValues("M").Observe(1.0)
	nativeHistogram.WithLabelValues("L").Observe(1.0)
	nativeHistogram.WithLabelValues("M").Observe(10.0)
	nativeHistogram.WithLabelValues("L").Observe(10.0) // in different bucket since > 1*1.1

	gathered, err := registry.Gather()
	require.NoError(t, err)
	require.NotEmpty(t, gathered)

	histogramMetricFamily := gathered[0]
	msg, err := MetricFamilyToProtobuf(histogramMetricFamily)
	require.NoError(t, err)

	now := time.Now()
	total, added, seriesAdded, err := app.append(msg, "application/vnd.google.protobuf", now)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, 3, added)
	require.Equal(t, 3, seriesAdded)

	err = sl.metrics.targetScrapeNativeHistogramBucketLimit.Write(&metric)
	require.NoError(t, err)
	metricValue := metric.GetCounter().GetValue()
	require.Equal(t, beforeMetricValue, metricValue)
	beforeMetricValue = metricValue

	nativeHistogram.WithLabelValues("L").Observe(100.0) // in different bucket since > 10*1.1

	gathered, err = registry.Gather()
	require.NoError(t, err)
	require.NotEmpty(t, gathered)

	histogramMetricFamily = gathered[0]
	msg, err = MetricFamilyToProtobuf(histogramMetricFamily)
	require.NoError(t, err)

	now = time.Now()
	total, added, seriesAdded, err = app.append(msg, "application/vnd.google.protobuf", now)
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.Equal(t, 3, added)
	require.Equal(t, 0, seriesAdded) // Series are cached.

	err = sl.metrics.targetScrapeNativeHistogramBucketLimit.Write(&metric)
	require.NoError(t, err)
	metricValue = metric.GetCounter().GetValue()
	require.Equal(t, beforeMetricValue, metricValue)
	beforeMetricValue = metricValue

	nativeHistogram.WithLabelValues("L").Observe(100000.0) // in different bucket since > 10*1.1

	gathered, err = registry.Gather()
	require.NoError(t, err)
	require.NotEmpty(t, gathered)

	histogramMetricFamily = gathered[0]
	msg, err = MetricFamilyToProtobuf(histogramMetricFamily)
	require.NoError(t, err)

	now = time.Now()
	total, added, seriesAdded, err = app.append(msg, "application/vnd.google.protobuf", now)
	if !errors.Is(err, errBucketLimit) {
		t.Fatalf("Did not see expected histogram bucket limit error: %s", err)
	}
	require.NoError(t, app.Rollback())
	require.Equal(t, 3, total)
	require.Equal(t, 3, added)
	require.Equal(t, 0, seriesAdded) // Series are cached.

	err = sl.metrics.targetScrapeNativeHistogramBucketLimit.Write(&metric)
	require.NoError(t, err)
	metricValue = metric.GetCounter().GetValue()
	require.Equal(t, beforeMetricValue+1, metricValue)
}

func TestScrapeLoop_ChangingMetricString(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopChangingMetricString(t, appV2)
	})
}

func testScrapeLoopChangingMetricString(t *testing.T, appV2 bool) {
	// This is a regression test for the scrape loop cache not properly maintaining
	// IDs when the string representation of a metric changes across a scrape. Thus,
	// we use a real storage appender here.
	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte(`metric_a{a="1",b="1"} 1`), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	app = sl.appender()
	_, _, _, err = app.append([]byte(`metric_a{b="1",a="1"} 2`), "text/plain", now.Add(time.Minute))
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings("__name__", "metric_a", "a", "1", "b", "1"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings("__name__", "metric_a", "a", "1", "b", "1"),
			T: timestamp.FromTime(now.Add(time.Minute)),
			V: 2,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

func TestScrapeLoopAppendFailsWithNoContentType(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendFailsWithNoContentType(t, appV2)
	})
}

func testScrapeLoopAppendFailsWithNoContentType(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
		// Explicitly setting the lack of fallback protocol here to make it obvious.
		sl.fallbackScrapeProtocol = ""
	})

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte("metric_a 1\n"), "", now)
	// We expected the appropriate error.
	require.ErrorContains(t, err, "non-compliant scrape target sending blank Content-Type and no fallback_scrape_protocol specified for target", "Expected \"non-compliant scrape\" error but got: %s", err)
}

// TestScrapeLoopAppendEmptyWithNoContentType ensures we there are no errors when we get a blank scrape or just want to append a stale marker.
func TestScrapeLoopAppendEmptyWithNoContentType(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendEmptyWithNoContentType(t, appV2)
	})
}

func testScrapeLoopAppendEmptyWithNoContentType(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
		// Explicitly setting the lack of fallback protocol here to make it obvious.
		sl.fallbackScrapeProtocol = ""
	})

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte(""), "", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
}

func TestScrapeLoopAppendStaleness(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendStaleness(t, appV2)
	})
}

func testScrapeLoopAppendStaleness(t *testing.T, appV2 bool) {
	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte("metric_a 1\n"), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	app = sl.appender()
	_, _, _, err = app.append([]byte(""), "", now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now.Add(time.Second)),
			V: math.Float64frombits(value.StaleNaN),
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

func TestScrapeLoopAppendNoStalenessIfTimestamp(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendNoStalenessIfTimestamp(t, appV2)
	})
}

func testScrapeLoopAppendNoStalenessIfTimestamp(t *testing.T, appV2 bool) {
	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))
	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte("metric_a 1 1000\n"), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	app = sl.appender()
	_, _, _, err = app.append([]byte(""), "", now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: 1000,
			V: 1,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

func TestScrapeLoopAppendStalenessIfTrackTimestampStaleness(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendStalenessIfTrackTimestampStaleness(t, appV2)
	})
}

func testScrapeLoopAppendStalenessIfTrackTimestampStaleness(t *testing.T, appV2 bool) {
	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.trackTimestampsStaleness = true
	})

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte("metric_a 1 1000\n"), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	app = sl.appender()
	_, _, _, err = app.append([]byte(""), "", now.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: 1000,
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now.Add(time.Second)),
			V: math.Float64frombits(value.StaleNaN),
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

// TestScrapeLoopAppend is the main table test testing the scrape appends, including histograms, exemplar and metadata.
func TestScrapeLoopAppend(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppend(t, appV2)
	})
}

func testScrapeLoopAppend(t *testing.T, appV2 bool) {
	st := int64(0)
	if appV2 {
		st = 111111001
	}

	for _, test := range []struct {
		title                           string
		alwaysScrapeClassicHist         bool
		enableNativeHistogramsIngestion bool
		scrapeText                      string
		contentType                     string
		discoveryLabels                 []string
		samples                         []sample
	}{
		{
			title:       "Normal NaN scraped",
			scrapeText:  "metric_total{n=\"1\"} NaN\n# EOF",
			contentType: "application/openmetrics-text",
			samples: []sample{{
				L: labels.FromStrings("__name__", "metric_total", "n", "1"),
				V: math.Float64frombits(value.NormalNaN),
			}},
		},
		{
			title:           "Metric without exemplars",
			scrapeText:      "metric_total{n=\"1\"} 0\n# EOF",
			contentType:     "application/openmetrics-text",
			discoveryLabels: []string{"n", "2"},
			samples: []sample{{
				L: labels.FromStrings("__name__", "metric_total", "exported_n", "1", "n", "2"),
				V: 0,
			}},
		},
		{
			title:           "Metric with exemplars",
			scrapeText:      "metric_total{n=\"1\"} 0 # {a=\"abc\"} 1.0\n# EOF",
			contentType:     "application/openmetrics-text",
			discoveryLabels: []string{"n", "2"},
			samples: []sample{{
				L: labels.FromStrings("__name__", "metric_total", "exported_n", "1", "n", "2"),
				V: 0,
				ES: []exemplar.Exemplar{
					{Labels: labels.FromStrings("a", "abc"), Value: 1},
				},
			}},
		},
		{
			title:           "Metric with exemplars and TS",
			scrapeText:      "metric_total{n=\"1\"} 0 # {a=\"abc\"} 1.0 10000\n# EOF",
			contentType:     "application/openmetrics-text",
			discoveryLabels: []string{"n", "2"},
			samples: []sample{{
				L:  labels.FromStrings("__name__", "metric_total", "exported_n", "1", "n", "2"),
				V:  0,
				ES: []exemplar.Exemplar{{Labels: labels.FromStrings("a", "abc"), Value: 1, Ts: 10000000, HasTs: true}},
			}},
		},
		{
			title: "Metric with ST",
			scrapeText: `# TYPE metric counter
metric_total{n="1"} 1.1
metric_created{n="1"} 9999.999
# EOF`,
			contentType: "application/openmetrics-text",
			samples: func() []sample {
				if !appV2 {
					return []sample{
						{
							L: labels.FromStrings("__name__", "metric_total", "n", "1"),
							V: 1.1,
						},
						{
							L: labels.FromStrings("__name__", "metric_created", "n", "1"),
							V: 9999.999,
						},
					}
				}
				return []sample{{
					L:  labels.FromStrings("__name__", "metric_total", "n", "1"),
					ST: 9999999, V: 1.1,
				}}
			}(),
		},
		{
			title: "Two metrics and exemplars",
			scrapeText: `metric_total{n="1"} 1 # {t="1"} 1.0 10000
metric_total{n="2"} 2 # {t="2"} 2.0 20000
# EOF`,
			contentType: "application/openmetrics-text",
			samples: []sample{{
				L:  labels.FromStrings("__name__", "metric_total", "n", "1"),
				V:  1,
				ES: []exemplar.Exemplar{{Labels: labels.FromStrings("t", "1"), Value: 1, Ts: 10000000, HasTs: true}},
			}, {
				L:  labels.FromStrings("__name__", "metric_total", "n", "2"),
				V:  2,
				ES: []exemplar.Exemplar{{Labels: labels.FromStrings("t", "2"), Value: 2, Ts: 20000000, HasTs: true}},
			}},
		},
		{
			title: "Native histogram with ST and three exemplars from classic buckets",

			enableNativeHistogramsIngestion: true,
			scrapeText: `name: "test_histogram"
help: "Test histogram with many buckets removed to keep it manageable in size."
type: HISTOGRAM
metric: <
  histogram: <
    created_timestamp: <
      seconds: 111111
      nanos: 1000000
    >
    sample_count: 175
    sample_sum: 0.0008280461746287094
    bucket: <
      cumulative_count: 2
      upper_bound: -0.0004899999999999998
    >
    bucket: <
      cumulative_count: 4
      upper_bound: -0.0003899999999999998
      exemplar: <
        label: <
          name: "dummyID"
          value: "59727"
        >
        value: -0.00039
        timestamp: <
          seconds: 1625851155
          nanos: 146848499
        >
      >
    >
    bucket: <
      cumulative_count: 16
      upper_bound: -0.0002899999999999998
      exemplar: <
        label: <
          name: "dummyID"
          value: "5617"
        >
        value: -0.00029
      >
    >
    bucket: <
      cumulative_count: 32
      upper_bound: -0.0001899999999999998
      exemplar: <
        label: <
          name: "dummyID"
          value: "58215"
        >
        value: -0.00019
        timestamp: <
          seconds: 1625851055
          nanos: 146848599
        >
      >
    >
    schema: 3
    zero_threshold: 2.938735877055719e-39
    zero_count: 2
    negative_span: <
      offset: -162
      length: 1
    >
    negative_span: <
      offset: 23
      length: 4
    >
    negative_delta: 1
    negative_delta: 3
    negative_delta: -2
    negative_delta: -1
    negative_delta: 1
    positive_span: <
      offset: -161
      length: 1
    >
    positive_span: <
      offset: 8
      length: 3
    >
    positive_delta: 1
    positive_delta: 2
    positive_delta: -1
    positive_delta: -1
  >
  timestamp_ms: 1234568
>

`,
			contentType: "application/vnd.google.protobuf",
			samples: []sample{{
				T:  1234568,
				ST: st,
				L:  labels.FromStrings("__name__", "test_histogram"),
				H: &histogram.Histogram{
					Count:         175,
					ZeroCount:     2,
					Sum:           0.0008280461746287094,
					ZeroThreshold: 2.938735877055719e-39,
					Schema:        3,
					PositiveSpans: []histogram.Span{
						{Offset: -161, Length: 1},
						{Offset: 8, Length: 3},
					},
					NegativeSpans: []histogram.Span{
						{Offset: -162, Length: 1},
						{Offset: 23, Length: 4},
					},
					PositiveBuckets: []int64{1, 2, -1, -1},
					NegativeBuckets: []int64{1, 3, -2, -1, 1},
				},
				ES: []exemplar.Exemplar{
					// Native histogram exemplars are arranged by timestamp, and those with missing timestamps are dropped.
					{Labels: labels.FromStrings("dummyID", "58215"), Value: -0.00019, Ts: 1625851055146, HasTs: true},
					{Labels: labels.FromStrings("dummyID", "59727"), Value: -0.00039, Ts: 1625851155146, HasTs: true},
				},
			}},
		},
		{
			title: "Native histogram with ST and three exemplars scraped as classic histogram",

			enableNativeHistogramsIngestion: true,
			scrapeText: `name: "test_histogram"
help: "Test histogram with many buckets removed to keep it manageable in size."
type: HISTOGRAM
metric: <
  histogram: <
    created_timestamp: <
      seconds: 111111
      nanos: 1000000
    >
    sample_count: 175
    sample_sum: 0.0008280461746287094
    bucket: <
      cumulative_count: 2
      upper_bound: -0.0004899999999999998
    >
    bucket: <
      cumulative_count: 4
      upper_bound: -0.0003899999999999998
      exemplar: <
        label: <
          name: "dummyID"
          value: "59727"
        >
        value: -0.00039
        timestamp: <
          seconds: 1625851155
          nanos: 146848499
        >
      >
    >
    bucket: <
      cumulative_count: 16
      upper_bound: -0.0002899999999999998
      exemplar: <
        label: <
          name: "dummyID"
          value: "5617"
        >
        value: -0.00029
      >
    >
    bucket: <
      cumulative_count: 32
      upper_bound: -0.0001899999999999998
      exemplar: <
        label: <
          name: "dummyID"
          value: "58215"
        >
        value: -0.00019
        timestamp: <
          seconds: 1625851055
          nanos: 146848599
        >
      >
    >
    schema: 3
    zero_threshold: 2.938735877055719e-39
    zero_count: 2
    negative_span: <
      offset: -162
      length: 1
    >
    negative_span: <
      offset: 23
      length: 4
    >
    negative_delta: 1
    negative_delta: 3
    negative_delta: -2
    negative_delta: -1
    negative_delta: 1
    positive_span: <
      offset: -161
      length: 1
    >
    positive_span: <
      offset: 8
      length: 3
    >
    positive_delta: 1
    positive_delta: 2
    positive_delta: -1
    positive_delta: -1
  >
  timestamp_ms: 1234568
>

`,
			alwaysScrapeClassicHist: true,
			contentType:             "application/vnd.google.protobuf",
			samples: []sample{
				{
					T:  1234568,
					ST: st,
					L:  labels.FromStrings("__name__", "test_histogram"),
					H: &histogram.Histogram{
						Count:         175,
						ZeroCount:     2,
						Sum:           0.0008280461746287094,
						ZeroThreshold: 2.938735877055719e-39,
						Schema:        3,
						PositiveSpans: []histogram.Span{
							{Offset: -161, Length: 1},
							{Offset: 8, Length: 3},
						},
						NegativeSpans: []histogram.Span{
							{Offset: -162, Length: 1},
							{Offset: 23, Length: 4},
						},
						PositiveBuckets: []int64{1, 2, -1, -1},
						NegativeBuckets: []int64{1, 3, -2, -1, 1},
					},
					ES: []exemplar.Exemplar{
						// Native histogram one is arranged by timestamp.
						// Exemplars with missing timestamps are dropped for native histograms.
						{Labels: labels.FromStrings("dummyID", "58215"), Value: -0.00019, Ts: 1625851055146, HasTs: true},
						{Labels: labels.FromStrings("dummyID", "59727"), Value: -0.00039, Ts: 1625851155146, HasTs: true},
					},
				},
				{L: labels.FromStrings("__name__", "test_histogram_count"), ST: st, T: 1234568, V: 175},
				{L: labels.FromStrings("__name__", "test_histogram_sum"), ST: st, T: 1234568, V: 0.0008280461746287094},
				{L: labels.FromStrings("__name__", "test_histogram_bucket", "le", "-0.0004899999999999998"), ST: st, T: 1234568, V: 2},
				{
					L: labels.FromStrings("__name__", "test_histogram_bucket", "le", "-0.0003899999999999998"), ST: st, T: 1234568, V: 4,
					ES: []exemplar.Exemplar{{Labels: labels.FromStrings("dummyID", "59727"), Value: -0.00039, Ts: 1625851155146, HasTs: true}},
				},
				{
					L: labels.FromStrings("__name__", "test_histogram_bucket", "le", "-0.0002899999999999998"), ST: st, T: 1234568, V: 16,
					ES: []exemplar.Exemplar{{Labels: labels.FromStrings("dummyID", "5617"), Value: -0.00029, Ts: 1234568, HasTs: false}},
				},
				{
					L: labels.FromStrings("__name__", "test_histogram_bucket", "le", "-0.0001899999999999998"), ST: st, T: 1234568, V: 32,
					ES: []exemplar.Exemplar{{Labels: labels.FromStrings("dummyID", "58215"), Value: -0.00019, Ts: 1625851055146, HasTs: true}},
				},
				{L: labels.FromStrings("__name__", "test_histogram_bucket", "le", "+Inf"), ST: st, T: 1234568, V: 175},
			},
		},
		{
			title:                           "Native histogram with ST, exemplars and no classic buckets",
			contentType:                     "application/vnd.google.protobuf",
			enableNativeHistogramsIngestion: true,
			scrapeText: `name: "test_histogram"
help: "Test histogram."
type: HISTOGRAM
metric: <
  histogram: <
    created_timestamp: <
      seconds: 111111
      nanos: 1000000
    >
    sample_count: 175
    sample_sum: 0.0008280461746287094
    schema: 3
    zero_threshold: 2.938735877055719e-39
    zero_count: 2
    negative_span: <
      offset: -162
      length: 1
    >
    negative_span: <
      offset: 23
      length: 4
    >
    negative_delta: 1
    negative_delta: 3
    negative_delta: -2
    negative_delta: -1
    negative_delta: 1
    positive_span: <
      offset: -161
      length: 1
    >
    positive_span: <
      offset: 8
      length: 3
    >
    positive_delta: 1
    positive_delta: 2
    positive_delta: -1
    positive_delta: -1
	exemplars: <
	  label: <
        name: "dummyID"
        value: "59732"
      >
      value: -0.00039
      timestamp: <
        seconds: 1625851155
        nanos: 146848499
      >
	>
	exemplars: <
	  label: <
        name: "dummyID"
        value: "58242"
      >
      value: -0.00019
      timestamp: <
        seconds: 1625851055
        nanos: 146848599
      >
	>
	exemplars: <
      label: <
        name: "dummyID"
        value: "5617"
      >
      value: -0.00029
    >
  >
  timestamp_ms: 1234568
>

`,
			samples: []sample{{
				T:  1234568,
				ST: st,
				L:  labels.FromStrings("__name__", "test_histogram"),
				H: &histogram.Histogram{
					Count:         175,
					ZeroCount:     2,
					Sum:           0.0008280461746287094,
					ZeroThreshold: 2.938735877055719e-39,
					Schema:        3,
					PositiveSpans: []histogram.Span{
						{Offset: -161, Length: 1},
						{Offset: 8, Length: 3},
					},
					NegativeSpans: []histogram.Span{
						{Offset: -162, Length: 1},
						{Offset: 23, Length: 4},
					},
					PositiveBuckets: []int64{1, 2, -1, -1},
					NegativeBuckets: []int64{1, 3, -2, -1, 1},
				},
				ES: []exemplar.Exemplar{
					// Exemplars with missing timestamps are dropped for native histograms.
					{Labels: labels.FromStrings("dummyID", "58242"), Value: -0.00019, Ts: 1625851055146, HasTs: true},
					{Labels: labels.FromStrings("dummyID", "59732"), Value: -0.00039, Ts: 1625851155146, HasTs: true},
				},
			}},
		},
		{
			title:                           "Native histogram with ST, exemplars but ingestion disabled",
			contentType:                     "application/vnd.google.protobuf",
			enableNativeHistogramsIngestion: false,
			scrapeText: `name: "test_histogram"
help: "Test histogram."
type: HISTOGRAM
metric: <
  histogram: <
    created_timestamp: <
      seconds: 111111
      nanos: 1000000
    >
    sample_count: 175
    sample_sum: 0.0008280461746287094
    schema: 3
    zero_threshold: 2.938735877055719e-39
    zero_count: 2
    negative_span: <
      offset: -162
      length: 1
    >
    negative_span: <
      offset: 23
      length: 4
    >
    negative_delta: 1
    negative_delta: 3
    negative_delta: -2
    negative_delta: -1
    negative_delta: 1
    positive_span: <
      offset: -161
      length: 1
    >
    positive_span: <
      offset: 8
      length: 3
    >
    positive_delta: 1
    positive_delta: 2
    positive_delta: -1
    positive_delta: -1
	exemplars: <
	  label: <
        name: "dummyID"
        value: "59732"
      >
      value: -0.00039
      timestamp: <
        seconds: 1625851155
        nanos: 146848499
      >
	>
	exemplars: <
	  label: <
        name: "dummyID"
        value: "58242"
      >
      value: -0.00019
      timestamp: <
        seconds: 1625851055
        nanos: 146848599
      >
	>
	exemplars: <
      label: <
        name: "dummyID"
        value: "5617"
      >
      value: -0.00029
    >
  >
  timestamp_ms: 1234568
>

`,
			samples: []sample{
				{L: labels.FromStrings("__name__", "test_histogram_count"), ST: st, T: 1234568, V: 175},
				{L: labels.FromStrings("__name__", "test_histogram_sum"), ST: st, T: 1234568, V: 0.0008280461746287094},
				{L: labels.FromStrings("__name__", "test_histogram_bucket", "le", "+Inf"), ST: st, T: 1234568, V: 175},
			},
		},
	} {
		t.Run(test.title, func(t *testing.T) {
			discoveryLabels := &Target{
				labels: labels.FromStrings(test.discoveryLabels...),
			}

			appTest := teststorage.NewAppendable()
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
				sl.enableNativeHistogramScraping = test.enableNativeHistogramsIngestion
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					return mutateSampleLabels(l, discoveryLabels, false, nil)
				}
				sl.reportSampleMutator = func(l labels.Labels) labels.Labels {
					return mutateReportSampleLabels(l, discoveryLabels)
				}
				sl.alwaysScrapeClassicHist = test.alwaysScrapeClassicHist
				// This test does not care about metadata.
				// Having this true would mean we need to add metadata to sample
				// expectations.
				// TODO(bwplotka): Add cases for append metadata to WAL and pass metadata.
				sl.appendMetadataToWAL = false
			})
			app := sl.appender()

			now := time.Now()

			// Process expected samples.
			for i := range test.samples {
				if !appV2 && test.samples[i].MF != "" {
					// AppenderV1 does not support metric family passing.
					test.samples[i].MF = ""
				}

				if test.samples[i].T != 0 {
					continue
				}
				test.samples[i].T = timestamp.FromTime(now)

				// We need to set the timestamp for expected exemplars that does not have a timestamp.
				for j := range test.samples[i].ES {
					if test.samples[i].ES[j].Ts == 0 {
						test.samples[i].ES[j].Ts = timestamp.FromTime(now)
					}
				}
			}

			buf := &bytes.Buffer{}
			if test.contentType == "application/vnd.google.protobuf" {
				require.NoError(t, textToProto(test.scrapeText, buf))
			} else {
				buf.WriteString(test.scrapeText)
			}

			_, _, _, err := app.append(buf.Bytes(), test.contentType, now)
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			teststorage.RequireEqual(t, test.samples, appTest.ResultSamples())
		})
	}
}

func textToProto(text string, buf *bytes.Buffer) error {
	// In case of protobuf, we have to create the binary representation.
	pb := &dto.MetricFamily{}
	// From text to proto message.
	err := proto.UnmarshalText(text, pb)
	if err != nil {
		return err
	}
	// From proto message to binary protobuf.
	protoBuf, err := proto.Marshal(pb)
	if err != nil {
		return err
	}
	// Write first length, then binary protobuf.
	varintBuf := binary.AppendUvarint(nil, uint64(len(protoBuf)))
	buf.Write(varintBuf)
	buf.Write(protoBuf)
	return nil
}

func TestScrapeLoopAppendExemplarSeries(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendExemplarSeries(t, appV2)
	})
}

func testScrapeLoopAppendExemplarSeries(t *testing.T, appV2 bool) {
	scrapeText := []string{`metric_total{n="1"} 1 # {t="1"} 1.0 10000
# EOF`, `metric_total{n="1"} 2 # {t="2"} 2.0 20000
# EOF`}
	samples := []sample{{
		L: labels.FromStrings("__name__", "metric_total", "n", "1"),
		V: 1,
		ES: []exemplar.Exemplar{
			{Labels: labels.FromStrings("t", "1"), Value: 1, Ts: 10000000, HasTs: true},
		},
	}, {
		L: labels.FromStrings("__name__", "metric_total", "n", "1"),
		V: 2,
		ES: []exemplar.Exemplar{
			{Labels: labels.FromStrings("t", "2"), Value: 2, Ts: 20000000, HasTs: true},
		},
	}}
	discoveryLabels := &Target{
		labels: labels.FromStrings(),
	}

	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.sampleMutator = func(l labels.Labels) labels.Labels {
			return mutateSampleLabels(l, discoveryLabels, false, nil)
		}
		sl.reportSampleMutator = func(l labels.Labels) labels.Labels {
			return mutateReportSampleLabels(l, discoveryLabels)
		}
		// This test does not care about metadata. Having this true would mean we need to add metadata to sample
		// expectations.
		sl.appendMetadataToWAL = false
	})

	now := time.Now()
	for i := range samples {
		ts := now.Add(time.Second * time.Duration(i))
		samples[i].T = timestamp.FromTime(ts)
	}

	for i, st := range scrapeText {
		app := sl.appender()
		_, _, _, err := app.append([]byte(st), "application/openmetrics-text", timestamp.Time(samples[i].T))
		require.NoError(t, err)
		require.NoError(t, app.Commit())
	}

	teststorage.RequireEqual(t, samples, appTest.ResultSamples())
}

func TestScrapeLoopRunReportsTargetDownOnScrapeError(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRunReportsTargetDownOnScrapeError(t, appV2)
	})
}

func testScrapeLoopRunReportsTargetDownOnScrapeError(t *testing.T, appV2 bool) {
	ctx, cancel := context.WithCancel(t.Context())
	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
	})
	scraper.scrapeFunc = func(context.Context, io.Writer) error {
		cancel()
		return errors.New("scrape failed")
	}

	sl.run(nil)
	require.Equal(t, 0.0, appTest.ResultSamples()[0].V, "bad 'up' value")
}

func TestScrapeLoopRunReportsTargetDownOnInvalidUTF8(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRunReportsTargetDownOnInvalidUTF8(t, appV2)
	})
}

func testScrapeLoopRunReportsTargetDownOnInvalidUTF8(t *testing.T, appV2 bool) {
	ctx, cancel := context.WithCancel(t.Context())
	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
	})
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		cancel()
		_, _ = w.Write([]byte("a{l=\"\xff\"} 1\n"))
		return nil
	}

	sl.run(nil)
	require.Equal(t, 0.0, appTest.ResultSamples()[0].V, "bad 'up' value")
}

func TestScrapeLoopAppendGracefullyIfAmendOrOutOfOrderOrOutOfBounds(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendGracefullyIfAmendOrOutOfOrderOrOutOfBounds(t, appV2)
	})
}

func testScrapeLoopAppendGracefullyIfAmendOrOutOfOrderOrOutOfBounds(t *testing.T, appV2 bool) {
	appTest := teststorage.NewAppendable().WithErrs(
		func(ls labels.Labels) error {
			switch ls.Get(model.MetricNameLabel) {
			case "out_of_order":
				return storage.ErrOutOfOrderSample
			case "amend":
				return storage.ErrDuplicateSampleForTimestamp
			case "out_of_bounds":
				return storage.ErrOutOfBounds
			default:
				return nil
			}
		}, nil, nil,
	)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	now := time.Unix(1, 0)
	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("out_of_order 1\namend 1\nnormal 1\nout_of_bounds 1\n"), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "normal"),
			T: timestamp.FromTime(now),
			V: 1,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
	require.Equal(t, 4, total)
	require.Equal(t, 4, added)
	require.Equal(t, 1, seriesAdded)
}

func TestScrapeLoopCreatesStaleMarkersOnOOOAppend(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopCreatesStaleMarkersOnOOOAppend(t, appV2)
	})
}

func testScrapeLoopCreatesStaleMarkersOnOOOAppend(t *testing.T, appV2 bool) {
	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	now := time.Unix(1, 0)
	app := sl.appender()
	_, _, _, err := app.append([]byte("metric1 1\n"), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	metric1Calls := 0
	// The test storage doesn't track order, so it cannot generate OOO error,
	// we have to emulate it.
	appTest.WithErrs(func(ls labels.Labels) error {
		switch ls.Get(model.MetricNameLabel) {
		case "metric1":
			metric1Calls++
			// Only return error on the first append, the second one will be the
			// staleness marker.
			if metric1Calls == 1 {
				return storage.ErrOutOfOrderSample
			}
			return nil
		default:
			return nil
		}
	}, nil, nil)

	now2 := time.Unix(2, 0)
	app2 := sl.appender()
	_, _, _, err = app2.append([]byte("metric1 2\n"), "text/plain", now2)
	require.NoError(t, err)
	require.NoError(t, app2.Commit())

	samples := appTest.ResultSamples()
	foundStale := false
	for _, s := range samples {
		if s.L.Get(model.MetricNameLabel) == "metric1" && value.IsStaleNaN(s.V) {
			foundStale = true
			break
		}
	}
	require.True(t, foundStale, "Stale NaN marker was expected for metric1 but was not found")
}

func TestScrapeLoopOutOfBoundsTimeError(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopOutOfBoundsTimeError(t, appV2)
	})
}

func testScrapeLoopOutOfBoundsTimeError(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, func(sl *scrapeLoop) {
		if appV2 {
			sl.appendableV2 = appendableV2Func(func(ctx context.Context) storage.AppenderV2 {
				return &timeLimitAppenderV2{
					AppenderV2: teststorage.NewAppendable().AppenderV2(ctx),
					maxTime:    timestamp.FromTime(time.Now().Add(10 * time.Minute)),
				}
			})
		} else {
			sl.appendable = appendableFunc(func(ctx context.Context) storage.Appender {
				return &timeLimitAppender{
					Appender: teststorage.NewAppendable().Appender(ctx),
					maxTime:  timestamp.FromTime(time.Now().Add(10 * time.Minute)),
				}
			})
		}
	})

	now := time.Now().Add(20 * time.Minute)
	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("normal 1\n"), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 1, total)
	require.Equal(t, 1, added)
	require.Equal(t, 0, seriesAdded)
}

func TestAcceptHeader(t *testing.T) {
	tests := []struct {
		name            string
		scrapeProtocols []config.ScrapeProtocol
		scheme          model.EscapingScheme
		expectedHeader  string
	}{
		{
			name:            "default scrape protocols with underscore escaping",
			scrapeProtocols: config.DefaultScrapeProtocols,
			scheme:          model.UnderscoreEscaping,
			expectedHeader:  "application/openmetrics-text;version=1.0.0;escaping=underscores;q=0.8,application/openmetrics-text;version=0.0.1;q=0.7,text/plain;version=1.0.0;escaping=underscores;q=0.6,text/plain;version=0.0.4;q=0.5,*/*;q=0.4",
		},
		{
			name:            "default proto first scrape protocols with underscore escaping",
			scrapeProtocols: config.DefaultProtoFirstScrapeProtocols,
			scheme:          model.DotsEscaping,
			expectedHeader:  "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.8,application/openmetrics-text;version=1.0.0;escaping=dots;q=0.7,application/openmetrics-text;version=0.0.1;q=0.6,text/plain;version=1.0.0;escaping=dots;q=0.5,text/plain;version=0.0.4;q=0.4,*/*;q=0.3",
		},
		{
			name:            "default scrape protocols with no escaping",
			scrapeProtocols: config.DefaultScrapeProtocols,
			scheme:          model.NoEscaping,
			expectedHeader:  "application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.8,application/openmetrics-text;version=0.0.1;q=0.7,text/plain;version=1.0.0;escaping=allow-utf-8;q=0.6,text/plain;version=0.0.4;q=0.5,*/*;q=0.4",
		},
		{
			name:            "default proto first scrape protocols with no escaping",
			scrapeProtocols: config.DefaultProtoFirstScrapeProtocols,
			scheme:          model.NoEscaping,
			expectedHeader:  "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.8,application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.7,application/openmetrics-text;version=0.0.1;q=0.6,text/plain;version=1.0.0;escaping=allow-utf-8;q=0.5,text/plain;version=0.0.4;q=0.4,*/*;q=0.3",
		},
		{
			name:            "openmetrics 2.0.0 and 2.0.0-rc first, with no escaping",
			scrapeProtocols: []config.ScrapeProtocol{config.OpenMetricsText2_0_0, config.OpenMetricsText2_0_0_rc, config.OpenMetricsText1_0_0},
			scheme:          model.NoEscaping,
			expectedHeader:  "application/openmetrics-text;version=2.0.0;escaping=allow-utf-8;q=0.8,application/openmetrics-text;version=2.0.0-rc;escaping=allow-utf-8;q=0.7,application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.6,*/*;q=0.5",
		},
		{
			name:            "openmetrics 2.0.0 first, with underscore escaping",
			scrapeProtocols: []config.ScrapeProtocol{config.OpenMetricsText2_0_0, config.OpenMetricsText1_0_0},
			scheme:          model.UnderscoreEscaping,
			expectedHeader:  "application/openmetrics-text;version=2.0.0;escaping=underscores;q=0.8,application/openmetrics-text;version=1.0.0;escaping=underscores;q=0.7,*/*;q=0.6",
		},
		{
			name:            "openmetrics 2.0.0 only, with no escaping",
			scrapeProtocols: []config.ScrapeProtocol{config.OpenMetricsText2_0_0},
			scheme:          model.NoEscaping,
			expectedHeader:  "application/openmetrics-text;version=2.0.0;escaping=allow-utf-8;q=0.8,*/*;q=0.7",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			header := acceptHeader(tc.scrapeProtocols, tc.scheme)
			require.Equal(t, tc.expectedHeader, header)
		})
	}
}

// setupTracing temporarily sets the global TracerProvider and Propagator
// and restores the original state after the test completes.
func setupTracing(t *testing.T) {
	t.Helper()

	origTracerProvider := otel.GetTracerProvider()
	origPropagator := otel.GetTextMapPropagator()

	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	t.Cleanup(func() {
		otel.SetTracerProvider(origTracerProvider)
		otel.SetTextMapPropagator(origPropagator)
	})
}

// TestRequestTraceparentHeader verifies that the HTTP client used by the target scraper
// propagates the OpenTelemetry "traceparent" header correctly.
func TestRequestTraceparentHeader(t *testing.T) {
	setupTracing(t)

	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// the traceparent header is sent.
		require.NotEmpty(t, r.Header.Get("traceparent"))
	}))
	defer server.Close()
	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	client, err := newScrapeClient(config_util.DefaultHTTPClientConfig, "test")
	require.NoError(t, err)

	ts := &targetScraper{
		Target: &Target{
			labels: labels.FromStrings(
				model.SchemeLabel, serverURL.Scheme,
				model.AddressLabel, serverURL.Host,
			),
			scrapeConfig: &config.ScrapeConfig{},
		},
		client: client,
	}

	resp, err := ts.scrape(context.Background())
	require.NoError(t, err)
	require.NotNil(t, resp)
	t.Cleanup(func() { _ = resp.Body.Close() })
}

func TestTargetScraperScrapeOK(t *testing.T) {
	const (
		configTimeout          = 1500 * time.Millisecond
		expectedTimeout        = "1.5"
		expectedAcceptEncoding = "gzip"
	)

	var (
		protobufParsing bool
		allowUTF8       bool
		qValuePattern   = regexp.MustCompile(`q=([0-9]+(\.\d+)?)`)
	)

	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			accept := r.Header.Get("Accept")
			if allowUTF8 {
				require.Containsf(t, accept, "escaping=allow-utf-8", "Expected Accept header to allow utf8, got %q", accept)
			} else {
				require.NotContainsf(t, accept, "escaping=allow-utf-8", "Expected Accept header to not allow utf8, got %q", accept)
			}
			if protobufParsing {
				require.True(t, strings.HasPrefix(accept, "application/vnd.google.protobuf;"),
					"Expected Accept header to prefer application/vnd.google.protobuf.")
			}

			contentTypes := strings.SplitSeq(accept, ",")
			for st := range contentTypes {
				match := qValuePattern.FindStringSubmatch(st)
				require.Len(t, match, 3)
				qValue, err := strconv.ParseFloat(match[1], 64)
				require.NoError(t, err, "Error parsing q value")
				require.GreaterOrEqual(t, qValue, float64(0))
				require.LessOrEqual(t, qValue, float64(1))
				require.LessOrEqual(t, len(strings.Split(match[1], ".")[1]), 3, "q value should have at most 3 decimal places")
			}

			timeout := r.Header.Get("X-Prometheus-Scrape-Timeout-Seconds")
			require.Equal(t, expectedTimeout, timeout, "Expected scrape timeout header.")

			userAgent := r.Header.Get("User-Agent")
			require.Equal(t, version.PrometheusUserAgent(), userAgent, "Unexpected User-Agent header")

			require.Equal(t, http.MethodGet, r.Method, "HTTP method should be GET")

			require.Equal(t, expectedAcceptEncoding, r.Header.Get("Accept-Encoding"), "Unexpected Accept-Encoding header")

			if allowUTF8 {
				w.Header().Set("Content-Type", `text/plain; version=1.0.0; escaping=allow-utf-8`)
			} else {
				w.Header().Set("Content-Type", `text/plain; version=0.0.4`)
			}
			_, _ = w.Write([]byte("metric_a 1\nmetric_b 2\n"))
		}),
	)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		panic(err)
	}

	runTest := func(t *testing.T, acceptHeader string) {
		ts := &targetScraper{
			Target: &Target{
				labels: labels.FromStrings(
					model.SchemeLabel, serverURL.Scheme,
					model.AddressLabel, serverURL.Host,
				),
				scrapeConfig: &config.ScrapeConfig{},
			},
			client:               http.DefaultClient,
			timeout:              configTimeout,
			acceptHeader:         acceptHeader,
			acceptEncodingHeader: expectedAcceptEncoding,
		}
		var buf bytes.Buffer

		resp, err := ts.scrape(context.Background())
		require.NoError(t, err)
		contentType, err := ts.readResponse(context.Background(), resp, &buf)
		require.NoError(t, err)
		if allowUTF8 {
			require.Equal(t, "text/plain; version=1.0.0; escaping=allow-utf-8", contentType)
		} else {
			require.Equal(t, "text/plain; version=0.0.4", contentType)
		}
		require.Equal(t, "metric_a 1\nmetric_b 2\n", buf.String())
	}

	for _, tc := range []struct {
		scrapeProtocols []config.ScrapeProtocol
		scheme          model.EscapingScheme
		protobufParsing bool
		allowUTF8       bool
	}{
		{
			scrapeProtocols: config.DefaultScrapeProtocols,
			scheme:          model.UnderscoreEscaping,
			protobufParsing: false,
			allowUTF8:       false,
		},
		{
			scrapeProtocols: config.DefaultProtoFirstScrapeProtocols,
			scheme:          model.UnderscoreEscaping,
			protobufParsing: true,
			allowUTF8:       false,
		},
		{
			scrapeProtocols: config.DefaultScrapeProtocols,
			scheme:          model.NoEscaping,
			protobufParsing: false,
			allowUTF8:       true,
		},
		{
			scrapeProtocols: config.DefaultProtoFirstScrapeProtocols,
			scheme:          model.NoEscaping,
			protobufParsing: true,
			allowUTF8:       true,
		},
	} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			protobufParsing = tc.protobufParsing
			allowUTF8 = tc.allowUTF8
			runTest(t, acceptHeader(tc.scrapeProtocols, tc.scheme))
		})
	}
}

func TestTargetScraperScrapeOverUnixSocket(t *testing.T) {
	// t.TempDir can produce paths exceeding the macOS 104-char socket
	// path limit, so we create our own temp dir in /tmp.
	tempDir, err := os.MkdirTemp("", "uds-scrape-test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tempDir) })
	socketPath := filepath.Join(tempDir, "s")

	// Create a Unix domain socket listener.
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer listener.Close()

	// Serve HTTP over the Unix socket.
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "localhost", r.Host)
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = w.Write([]byte("metric_a 1\nmetric_b 2\n"))
		}),
	}
	go server.Serve(listener)
	defer server.Close()

	// Create a client with a DialContext that routes to the unix socket.
	client, err := newUnixSocketScrapeClient(socketPath, config_util.HTTPClientConfig{}, "test_job")
	require.NoError(t, err)

	// No __address__ set — falls back to "localhost".
	ts := &targetScraper{
		Target: &Target{
			labels: labels.FromStrings(
				model.SchemeLabel, "http",
				model.MetricsPathLabel, "/metrics",
				UnixSocketLabel, socketPath,
			),
			scrapeConfig: &config.ScrapeConfig{},
		},
		client:       client,
		timeout:      1500 * time.Millisecond,
		acceptHeader: acceptHeader(config.DefaultScrapeProtocols, model.UnderscoreEscaping),
	}

	var buf bytes.Buffer
	resp, err := ts.scrape(context.Background())
	require.NoError(t, err)

	contentType, err := ts.readResponse(context.Background(), resp, &buf)
	require.NoError(t, err)
	require.Equal(t, "text/plain; version=0.0.4", contentType)
	require.Equal(t, "metric_a 1\nmetric_b 2\n", buf.String())
}

func TestTargetScraperScrapeOverUnixSocketTLS(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "uds-tls-test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tempDir) })
	socketPath := filepath.Join(tempDir, "s")

	// Create a Unix domain socket listener and wrap it with TLS using
	// the pre-generated test certificates (CN=localhost).
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	defer listener.Close()

	tlsListener := tls.NewListener(listener, newTLSConfig("server", t))

	// Serve HTTPS over the Unix socket. The pre-generated certificate
	// has SAN IP Address:127.0.0.1, so the __address__ must match.
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "127.0.0.1", r.Host)
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = w.Write([]byte("metric_a 1\nmetric_b 2\n"))
		}),
	}
	go server.Serve(tlsListener)
	defer server.Close()

	// Create a client configured to trust the test CA.
	client, err := newUnixSocketScrapeClient(socketPath, config_util.HTTPClientConfig{
		TLSConfig: config_util.TLSConfig{
			CAFile: caCertPath,
		},
	}, "test_job")
	require.NoError(t, err)

	ts := &targetScraper{
		Target: &Target{
			labels: labels.FromStrings(
				model.SchemeLabel, "https",
				model.AddressLabel, "127.0.0.1",
				model.MetricsPathLabel, "/metrics",
				UnixSocketLabel, socketPath,
			),
			scrapeConfig: &config.ScrapeConfig{},
		},
		client:       client,
		timeout:      1500 * time.Millisecond,
		acceptHeader: acceptHeader(config.DefaultScrapeProtocols, model.UnderscoreEscaping),
	}

	var buf bytes.Buffer
	resp, err := ts.scrape(context.Background())
	require.NoError(t, err)

	contentType, err := ts.readResponse(context.Background(), resp, &buf)
	require.NoError(t, err)
	require.Equal(t, "text/plain; version=0.0.4", contentType)
	require.Equal(t, "metric_a 1\nmetric_b 2\n", buf.String())
}

func TestTargetScraperUnixSocketConnectionsAreNotShared(t *testing.T) {
	// Two targets sharing the same __address__ but scraped through different
	// unix sockets must never exchange pooled keep-alive connections,
	// otherwise one target would receive the other target's metrics.
	tempDir, err := os.MkdirTemp("", "uds-pool-test")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(tempDir) })

	payloads := map[string]string{}
	var targets []*Target
	for i := range 2 {
		socketPath := filepath.Join(tempDir, fmt.Sprintf("s%d", i))
		listener, err := net.Listen("unix", socketPath)
		require.NoError(t, err)
		t.Cleanup(func() { listener.Close() })

		payload := fmt.Sprintf("metric_a %d\n", i)
		payloads[socketPath] = payload
		server := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain; version=0.0.4")
				_, _ = w.Write([]byte(payload))
			}),
		}
		go server.Serve(listener)
		t.Cleanup(func() { server.Close() })

		targets = append(targets, &Target{
			labels: labels.FromStrings(
				model.SchemeLabel, "http",
				model.AddressLabel, "localhost:9090",
				model.MetricsPathLabel, "/metrics",
				model.ScrapeIntervalLabel, "1s",
				model.ScrapeTimeoutLabel, "1s",
				UnixSocketLabel, socketPath,
			),
			scrapeConfig: &config.ScrapeConfig{},
		})
	}

	var scrapers []*targetScraper
	sp := newTestScrapePool(t, nil, false, func(opts scrapeLoopOptions) loop {
		scrapers = append(scrapers, opts.scraper.(*targetScraper))
		return &testLoop{
			startFunc: func(time.Duration, time.Duration, chan<- error) {},
			stopFunc:  func() {},
		}
	})
	client, err := newScrapeClient(config_util.HTTPClientConfig{}, "test_job")
	require.NoError(t, err)
	sp.client = client

	sp.sync(targets)
	require.Len(t, scrapers, 2)

	// Scrape each target twice so the second round is served from pooled
	// keep-alive connections.
	for range 2 {
		for _, ts := range scrapers {
			var buf bytes.Buffer
			resp, err := ts.scrape(context.Background())
			require.NoError(t, err)
			_, err = ts.readResponse(context.Background(), resp, &buf)
			require.NoError(t, err)
			require.Equal(t, payloads[ts.labels.Get(UnixSocketLabel)], buf.String())
		}
	}

	sp.stop()
}

func TestTargetScrapeScrapeCancel(t *testing.T) {
	block := make(chan struct{})

	server := httptest.NewServer(
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			<-block
		}),
	)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		panic(err)
	}

	ts := &targetScraper{
		Target: &Target{
			labels: labels.FromStrings(
				model.SchemeLabel, serverURL.Scheme,
				model.AddressLabel, serverURL.Host,
			),
			scrapeConfig: &config.ScrapeConfig{},
		},
		client:       http.DefaultClient,
		acceptHeader: acceptHeader(config.DefaultGlobalConfig.ScrapeProtocols, model.UnderscoreEscaping),
	}
	ctx, cancel := context.WithCancel(context.Background())

	errc := make(chan error, 1)

	go func() {
		time.Sleep(1 * time.Second)
		cancel()
	}()

	go func() {
		_, err := ts.scrape(ctx)
		switch {
		case err == nil:
			errc <- errors.New("expected error but got nil")
		case !errors.Is(ctx.Err(), context.Canceled):
			errc <- fmt.Errorf("expected context cancellation error but got: %w", ctx.Err())
		default:
			close(errc)
		}
	}()

	select {
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape function did not return unexpectedly.")
	case err := <-errc:
		require.NoError(t, err)
	}
	// If this is closed in a defer above the function the test server
	// doesn't terminate and the test doesn't complete.
	close(block)
}

func TestTargetScrapeScrapeNotFound(t *testing.T) {
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}),
	)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		panic(err)
	}

	ts := &targetScraper{
		Target: &Target{
			labels: labels.FromStrings(
				model.SchemeLabel, serverURL.Scheme,
				model.AddressLabel, serverURL.Host,
			),
			scrapeConfig: &config.ScrapeConfig{},
		},
		client:       http.DefaultClient,
		acceptHeader: acceptHeader(config.DefaultGlobalConfig.ScrapeProtocols, model.UnderscoreEscaping),
	}

	resp, err := ts.scrape(context.Background())
	require.NoError(t, err)
	_, err = ts.readResponse(context.Background(), resp, io.Discard)
	require.ErrorContains(t, err, "404", "Expected \"404 NotFound\" error but got: %s", err)
}

func TestTargetScraperBodySizeLimit(t *testing.T) {
	const (
		bodySizeLimit = 15
		responseBody  = "metric_a 1\nmetric_b 2\n"
	)

	for _, encoding := range []string{"identity", "gzip", "zstd"} {
		t.Run(encoding, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", `text/plain; version=0.0.4`)
				switch encoding {
				case "gzip":
					w.Header().Set("Content-Encoding", encoding)
					gw := gzip.NewWriter(w)
					defer func() { _ = gw.Close() }()
					_, _ = gw.Write([]byte(responseBody))
				case "zstd":
					w.Header().Set("Content-Encoding", encoding)
					zw, err := zstd.NewWriter(w)
					require.NoError(t, err)
					defer func() { _ = zw.Close() }()
					_, _ = zw.Write([]byte(responseBody))
				default:
					_, _ = w.Write([]byte(responseBody))
				}
			}))
			defer server.Close()

			serverURL, err := url.Parse(server.URL)
			require.NoError(t, err)

			ts := &targetScraper{
				Target: &Target{
					labels: labels.FromStrings(
						model.SchemeLabel, serverURL.Scheme,
						model.AddressLabel, serverURL.Host,
					),
					scrapeConfig: &config.ScrapeConfig{},
				},
				client:        http.DefaultClient,
				bodySizeLimit: bodySizeLimit,
				acceptHeader:  acceptHeader(config.DefaultGlobalConfig.ScrapeProtocols, model.UnderscoreEscaping),
				metrics:       newTestScrapeMetrics(t),
				enableZstd:    true,
				logger:        promslog.NewNopLogger(),
			}
			var buf bytes.Buffer

			resp, err := ts.scrape(context.Background())
			require.NoError(t, err)
			_, err = ts.readResponse(context.Background(), resp, &buf)
			require.ErrorIs(t, err, errBodySizeLimit)
			require.Equal(t, bodySizeLimit, buf.Len())

			buf.Reset()
			ts.bodySizeLimit = int64(len(responseBody))
			resp, err = ts.scrape(context.Background())
			require.NoError(t, err)
			_, err = ts.readResponse(context.Background(), resp, &buf)
			require.ErrorIs(t, err, errBodySizeLimit)
			require.Equal(t, len(responseBody), buf.Len())

			buf.Reset()
			ts.bodySizeLimit = 0
			resp, err = ts.scrape(context.Background())
			require.NoError(t, err)
			_, err = ts.readResponse(context.Background(), resp, &buf)
			require.NoError(t, err)
			require.Equal(t, responseBody, buf.String())
		})
	}
}

func TestTargetScraperMalformedCompressedResponse(t *testing.T) {
	for _, encoding := range []string{"gzip", "zstd"} {
		t.Run(encoding, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Encoding": []string{encoding},
				},
				Body: io.NopCloser(strings.NewReader("not compressed")),
			}
			ts := &targetScraper{
				bodySizeLimit: math.MaxInt64,
				metrics:       newTestScrapeMetrics(t),
				enableZstd:    true,
				logger:        promslog.NewNopLogger(),
			}

			_, err := ts.readResponse(context.Background(), resp, io.Discard)
			require.Error(t, err)
		})
	}
}

func TestTargetScraperZstdWindowLimit(t *testing.T) {
	encoder, err := zstd.NewWriter(nil, zstd.WithWindowSize(2*zstdMaxWindowSize))
	require.NoError(t, err)
	t.Cleanup(func() { encoder.Close() })

	compressed := encoder.EncodeAll(bytes.Repeat([]byte("a"), zstdMaxWindowSize+1), nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Encoding": []string{"zstd"},
		},
		Body: io.NopCloser(bytes.NewReader(compressed)),
	}
	ts := &targetScraper{
		bodySizeLimit: math.MaxInt64,
		metrics:       newTestScrapeMetrics(t),
		enableZstd:    true,
		logger:        promslog.NewNopLogger(),
	}

	_, err = ts.readResponse(context.Background(), resp, io.Discard)
	require.ErrorContains(t, err, "decompressed size exceeds configured limit")
}

func TestTargetScraperZstdFeatureFlag(t *testing.T) {
	const responseBody = "metric_a 1\nmetric_b 2\n"

	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	t.Cleanup(func() { encoder.Close() })
	compressed := encoder.EncodeAll([]byte(responseBody), nil)

	for _, tc := range []struct {
		name       string
		enableZstd bool
		expectErr  string
	}{
		{
			name:       "enabled decompresses the body",
			enableZstd: true,
		},
		{
			name:       "disabled rejects the response",
			enableZstd: false,
			expectErr:  "zstd-scrape",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Encoding": []string{"zstd"},
				},
				Body: io.NopCloser(bytes.NewReader(compressed)),
			}
			ts := &targetScraper{
				bodySizeLimit: math.MaxInt64,
				metrics:       newTestScrapeMetrics(t),
				enableZstd:    tc.enableZstd,
				logger:        promslog.NewNopLogger(),
			}

			var buf bytes.Buffer
			_, err := ts.readResponse(context.Background(), resp, &buf)
			if tc.expectErr != "" {
				require.ErrorContains(t, err, tc.expectErr)
				// The undecoded frame must not reach the parser.
				require.Empty(t, buf.String())
				return
			}
			require.NoError(t, err)
			require.Equal(t, responseBody, buf.String())
		})
	}
}

// testScraper implements the scraper interface and allows setting values
// returned by its methods. It also allows setting a custom scrape function.
type testScraper struct {
	offsetDur time.Duration

	lastStart    time.Time
	lastDuration time.Duration
	lastError    error

	scrapeErr     error
	scrapeReqFunc func(context.Context) (*http.Response, error)
	scrapeFunc    func(context.Context, io.Writer) error
}

func (ts *testScraper) offset(time.Duration, uint64) time.Duration {
	return ts.offsetDur
}

func (ts *testScraper) Report(start time.Time, duration time.Duration, err error) {
	ts.lastStart = start
	ts.lastDuration = duration
	ts.lastError = err
}

func (ts *testScraper) scrape(ctx context.Context) (*http.Response, error) {
	if ts.scrapeReqFunc != nil {
		return ts.scrapeReqFunc(ctx)
	}
	return nil, ts.scrapeErr
}

func (ts *testScraper) readResponse(ctx context.Context, _ *http.Response, w io.Writer) (string, error) {
	if ts.scrapeFunc != nil {
		return "", ts.scrapeFunc(ctx, w)
	}
	return "", ts.scrapeErr
}

func TestScrapeLoop_RespectTimestamps(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRespectTimestamps(t, appV2)
	})
}

func testScrapeLoopRespectTimestamps(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte(`metric_a{a="1",b="1"} 1 0`), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings("__name__", "metric_a", "a", "1", "b", "1"),
			T: 0,
			V: 1,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

func TestScrapeLoop_DiscardTimestamps(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopDiscardTimestamps(t, appV2)
	})
}

func testScrapeLoopDiscardTimestamps(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.honorTimestamps = false
	})

	now := time.Now()
	app := sl.appender()
	_, _, _, err := app.append([]byte(`metric_a{a="1",b="1"} 1 0`), "text/plain", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings("__name__", "metric_a", "a", "1", "b", "1"),
			T: timestamp.FromTime(now),
			V: 1,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

func TestScrapeLoopDiscardDuplicateLabels(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopDiscardDuplicateLabels(t, appV2)
	})
}

func testScrapeLoopDiscardDuplicateLabels(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

	// We add a good and a bad metric to check that both are discarded.
	app := sl.appender()
	_, _, _, err := app.append([]byte("test_metric{le=\"500\"} 1\ntest_metric{le=\"600\",le=\"700\"} 1\n"), "text/plain", time.Time{})
	require.Error(t, err)
	require.NoError(t, app.Rollback())
	// We need to cycle staleness cache maps after a manual rollback. Otherwise, they will have old entries in them,
	// which would cause ErrDuplicateSampleForTimestamp errors on the next append.
	sl.cache.iterDone(true)

	q, err := s.Querier(time.Time{}.UnixNano(), 0)
	require.NoError(t, err)
	series := q.Select(sl.ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", ".*"))
	require.False(t, series.Next(), "series found in tsdb")
	require.NoError(t, series.Err())

	// We add a good metric to check that it is recorded.
	app = sl.appender()
	_, _, _, err = app.append([]byte("test_metric{le=\"500\"} 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	q, err = s.Querier(time.Time{}.UnixNano(), 0)
	require.NoError(t, err)
	series = q.Select(sl.ctx, false, nil, labels.MustNewMatcher(labels.MatchEqual, "le", "500"))
	require.True(t, series.Next(), "series not found in tsdb")
	require.NoError(t, series.Err())
	require.False(t, series.Next(), "more than one series found in tsdb")
}

func TestScrapeLoopDiscardUnnamedMetrics(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopDiscardUnnamedMetrics(t, appV2)
	})
}

func testScrapeLoopDiscardUnnamedMetrics(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	appTest := teststorage.NewAppendable().Then(s)
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.sampleMutator = func(l labels.Labels) labels.Labels {
			if l.Has("drop") {
				return labels.FromStrings("no", "name") // This label set will trigger an error.
			}
			return l
		}
	})

	app := sl.appender()
	_, _, _, err := app.append([]byte("nok 1\nnok2{drop=\"drop\"} 1\n"), "text/plain", time.Time{})
	require.Error(t, err)
	require.NoError(t, app.Rollback())
	require.Equal(t, errNameLabelMandatory, err)

	q, err := s.Querier(time.Time{}.UnixNano(), 0)
	require.NoError(t, err)
	series := q.Select(sl.ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", ".*"))
	require.False(t, series.Next(), "series found in tsdb")
	require.NoError(t, series.Err())
}

func TestReusableConfig(t *testing.T) {
	variants := []*config.ScrapeConfig{
		{
			JobName:       "prometheus",
			ScrapeTimeout: model.Duration(15 * time.Second),
		},
		{
			JobName:       "httpd",
			ScrapeTimeout: model.Duration(15 * time.Second),
		},
		{
			JobName:       "prometheus",
			ScrapeTimeout: model.Duration(5 * time.Second),
		},
		{
			JobName:     "prometheus",
			MetricsPath: "/metrics",
		},
		{
			JobName:     "prometheus",
			MetricsPath: "/metrics2",
		},
		{
			JobName:       "prometheus",
			ScrapeTimeout: model.Duration(5 * time.Second),
			MetricsPath:   "/metrics2",
		},
		{
			JobName:        "prometheus",
			ScrapeInterval: model.Duration(5 * time.Second),
			MetricsPath:    "/metrics2",
		},
		{
			JobName:        "prometheus",
			ScrapeInterval: model.Duration(5 * time.Second),
			SampleLimit:    1000,
			MetricsPath:    "/metrics2",
		},
	}

	match := [][]int{
		{0, 2},
		{4, 5},
		{4, 6},
		{4, 7},
		{5, 6},
		{5, 7},
		{6, 7},
	}
	noMatch := [][]int{
		{1, 2},
		{0, 4},
		{3, 4},
	}

	for i, m := range match {
		require.True(t, reusableCache(variants[m[0]], variants[m[1]]), "match test %d", i)
		require.True(t, reusableCache(variants[m[1]], variants[m[0]]), "match test %d", i)
		require.True(t, reusableCache(variants[m[1]], variants[m[1]]), "match test %d", i)
		require.True(t, reusableCache(variants[m[0]], variants[m[0]]), "match test %d", i)
	}
	for i, m := range noMatch {
		require.False(t, reusableCache(variants[m[0]], variants[m[1]]), "not match test %d", i)
		require.False(t, reusableCache(variants[m[1]], variants[m[0]]), "not match test %d", i)
	}
}

func TestReusableConfigInheritedTimeout(t *testing.T) {
	load := func(globalTimeout string) *config.ScrapeConfig {
		cfg, err := config.Load(fmt.Sprintf(`
global:
  scrape_interval: 1m
  scrape_timeout: %s
scrape_configs:
  - job_name: test
`, globalTimeout), promslog.NewNopLogger())
		require.NoError(t, err)
		scfgs, err := cfg.GetScrapeConfigs()
		require.NoError(t, err)
		return scfgs[0]
	}
	require.True(t, reusableCache(load("20s"), load("30s")))
}

func TestReuseScrapeCache(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testReuseScrapeCache(t, appV2)
	})
}

func testReuseScrapeCache(t *testing.T, appV2 bool) {
	var (
		app = teststorage.NewAppendable()
		cfg = &config.ScrapeConfig{
			JobName:                    "Prometheus",
			ScrapeTimeout:              model.Duration(5 * time.Second),
			ScrapeInterval:             model.Duration(5 * time.Second),
			MetricsPath:                "/metrics",
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
		}
		sa    = selectAppendable(app, appV2)
		sp, _ = newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
		t1    = &Target{
			labels: labels.FromStrings("labelNew", "nameNew", "labelNew1", "nameNew1", "labelNew2", "nameNew2"),
			scrapeConfig: &config.ScrapeConfig{
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		}
		proxyURL, _ = url.Parse("http://localhost:2128")
	)
	defer sp.stop()
	sp.sync([]*Target{t1})

	steps := []struct {
		keep      bool
		newConfig *config.ScrapeConfig
	}{
		{
			keep: true,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(5 * time.Second),
				MetricsPath:                "/metrics",
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: false,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics2",
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: true,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				SampleLimit:                400,
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics2",
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: false,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				HonorTimestamps:            true,
				SampleLimit:                400,
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics2",
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: true,
			newConfig: &config.ScrapeConfig{
				JobName:         "Prometheus",
				HonorTimestamps: true,
				SampleLimit:     400,
				HTTPClientConfig: config_util.HTTPClientConfig{
					ProxyConfig: config_util.ProxyConfig{ProxyURL: config_util.URL{URL: proxyURL}},
				},
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics2",
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: false,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				HonorTimestamps:            true,
				HonorLabels:                true,
				SampleLimit:                400,
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics2",
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: false,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics",
				LabelLimit:                 1,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: false,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics",
				LabelLimit:                 15,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: false,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics",
				LabelLimit:                 15,
				LabelNameLengthLimit:       5,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
		{
			keep: false,
			newConfig: &config.ScrapeConfig{
				JobName:                    "Prometheus",
				ScrapeInterval:             model.Duration(5 * time.Second),
				ScrapeTimeout:              model.Duration(15 * time.Second),
				MetricsPath:                "/metrics",
				LabelLimit:                 15,
				LabelNameLengthLimit:       5,
				LabelValueLengthLimit:      7,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
		},
	}

	cacheAddr := func(sp *scrapePool) map[uint64]string {
		r := make(map[uint64]string)
		for fp, l := range sp.loops {
			r[fp] = fmt.Sprintf("%p", l.getCache())
		}
		return r
	}

	for i, s := range steps {
		initCacheAddr := cacheAddr(sp)
		require.NoError(t, sp.reload(s.newConfig))
		for fp, newCacheAddr := range cacheAddr(sp) {
			if s.keep {
				require.Equal(t, initCacheAddr[fp], newCacheAddr, "step %d: old cache and new cache are not the same", i)
			} else {
				require.NotEqual(t, initCacheAddr[fp], newCacheAddr, "step %d: old cache and new cache are the same", i)
			}
		}
		initCacheAddr = cacheAddr(sp)
		require.NoError(t, sp.reload(s.newConfig))
		for fp, newCacheAddr := range cacheAddr(sp) {
			require.Equal(t, initCacheAddr[fp], newCacheAddr, "step %d: reloading the exact config invalidates the cache", i)
		}
	}
}

func TestScrapeAddFast(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeAddFast(t, appV2)
	})
}

func testScrapeAddFast(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	sl, _ := newTestScrapeLoop(t, withAppendable(s, appV2))

	app := sl.appender()
	_, _, _, err := app.append([]byte("up 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	// Poison the cache. There is just one entry, and one series in the
	// storage. Changing the ref will create a 'not found' error.
	for k, v := range sl.getCache().series {
		v.ref++
		sl.getCache().series[k] = v
	}

	app = sl.appender()
	_, _, _, err = app.append([]byte("up 1\n"), "text/plain", time.Time{}.Add(time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())
}

func TestReuseCacheRace(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testReuseCacheRace(t, appV2)
	})
}

func testReuseCacheRace(t *testing.T, appV2 bool) {
	var (
		cfg = &config.ScrapeConfig{
			JobName:                    "Prometheus",
			ScrapeTimeout:              model.Duration(5 * time.Second),
			ScrapeInterval:             model.Duration(5 * time.Second),
			MetricsPath:                "/metrics",
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
		}
		buffers = pool.New(1e3, 100e6, 3, func(sz int) any { return make([]byte, 0, sz) })
		sa      = selectAppendable(teststorage.NewAppendable(), appV2)
		sp, _   = newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, buffers, &Options{}, newTestScrapeMetrics(t))
		t1      = &Target{
			labels:       labels.FromStrings("labelNew", "nameNew"),
			scrapeConfig: &config.ScrapeConfig{},
		}
	)
	defer sp.stop()
	sp.sync([]*Target{t1})

	start := time.Now()
	for i := uint(1); i > 0; i++ {
		if time.Since(start) > 5*time.Second {
			break
		}
		require.NoError(t, sp.reload(&config.ScrapeConfig{
			JobName:                    "Prometheus",
			ScrapeTimeout:              model.Duration(1 * time.Millisecond),
			ScrapeInterval:             model.Duration(1 * time.Millisecond),
			MetricsPath:                "/metrics",
			SampleLimit:                i,
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
		}))
	}
}

func TestCheckAddError(t *testing.T) {
	var appErrs appendErrors
	sl, _ := newTestScrapeLoop(t)
	// TODO: Check err etc
	_, _ = sl.checkAddError(nil, nil, storage.ErrOutOfOrderSample, nil, nil, &appErrs)
	require.Equal(t, 1, appErrs.numOutOfOrder)
	// TODO(bwplotka): Test partial error check and other cases
}

func TestScrapeReportSingleAppender(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeReportSingleAppender(t, appV2)
	})
}

func testScrapeReportSingleAppender(t *testing.T, appV2 bool) {
	t.Parallel()
	s := teststorage.New(t)

	signal := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(t.Context())
	sl, scraper := newTestScrapeLoop(t, withAppendable(s, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx
		// Since we're writing samples directly below we need to provide a protocol fallback.
		sl.fallbackScrapeProtocol = "text/plain"
	})

	numScrapes := 0
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		numScrapes++
		if numScrapes%4 == 0 {
			return errors.New("scrape failed")
		}
		_, _ = w.Write([]byte("metric_a 44\nmetric_b 44\nmetric_c 44\nmetric_d 44\n"))
		return nil
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	start := time.Now()
	for time.Since(start) < 3*time.Second {
		q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
		require.NoError(t, err)
		series := q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", ".+"))

		c := 0
		for series.Next() {
			i := series.At().Iterator(nil)
			for i.Next() != chunkenc.ValNone {
				c++
			}
		}

		require.Equal(t, 0, c%9, "Appended samples not as expected: %d", c)
		require.NoError(t, q.Close())
	}
	cancel()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Scrape wasn't stopped.")
	}
}

func TestScrapeReportLimit(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeReportLimit(t, appV2)
	})
}

func testScrapeReportLimit(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	cfg := &config.ScrapeConfig{
		JobName:                    "test",
		SampleLimit:                5,
		Scheme:                     "http",
		ScrapeInterval:             model.Duration(100 * time.Millisecond),
		ScrapeTimeout:              model.Duration(100 * time.Millisecond),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
	}

	ts, scrapedTwice := newScrapableServer("metric_a 44\nmetric_b 44\nmetric_c 44\nmetric_d 44\n")
	defer ts.Close()

	sa := selectAppendable(s, appV2)
	sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	require.NoError(t, err)
	defer sp.stop()

	testURL, err := url.Parse(ts.URL)
	require.NoError(t, err)
	sp.Sync([]*targetgroup.Group{
		{
			Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(testURL.Host)}},
		},
	})

	select {
	case <-time.After(5 * time.Second):
		t.Fatal("target was not scraped twice")
	case <-scrapedTwice:
		// If the target has been scraped twice, report samples from the first
		// scrape have been inserted in the database.
	}

	ctx := t.Context()
	require.Eventually(t, func() bool {
		q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
		require.NoError(t, err)
		defer q.Close()
		series := q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "up"))

		var found bool
		for series.Next() {
			i := series.At().Iterator(nil)
			for i.Next() == chunkenc.ValFloat {
				_, v := i.At()
				if v != 1.0 {
					return false
				}
				found = true
			}
		}
		return found
	}, 5*time.Second, 100*time.Millisecond, "up metric with value 1.0 not found or contains non-1.0 values")
}

func TestScrapeUTF8(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeUTF8(t, appV2)
	})
}

func testScrapeUTF8(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	cfg := &config.ScrapeConfig{
		JobName:                    "test",
		Scheme:                     "http",
		ScrapeInterval:             model.Duration(100 * time.Millisecond),
		ScrapeTimeout:              model.Duration(100 * time.Millisecond),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
	}
	ts, scrapedTwice := newScrapableServer("{\"with.dots\"} 42\n")
	defer ts.Close()

	sa := selectAppendable(s, appV2)
	sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	require.NoError(t, err)
	defer sp.stop()

	testURL, err := url.Parse(ts.URL)
	require.NoError(t, err)
	sp.Sync([]*targetgroup.Group{
		{
			Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(testURL.Host)}},
		},
	})

	select {
	case <-time.After(5 * time.Second):
		t.Fatal("target was not scraped twice")
	case <-scrapedTwice:
		// If the target has been scraped twice, report samples from the first
		// scrape have been inserted in the database.
	}

	ctx := t.Context()
	q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })
	series := q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "with.dots"))

	require.True(t, series.Next(), "series not found in tsdb")
}

func TestScrapeLoopLabelLimit(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopLabelLimit(t, appV2)
	})
}

func testScrapeLoopLabelLimit(t *testing.T, appV2 bool) {
	for _, test := range []struct {
		title           string
		scrapeLabels    string
		discoveryLabels []string
		labelLimits     labelLimits
		expectErr       bool
	}{
		{
			title:           "Valid number of labels",
			scrapeLabels:    `metric{l1="1", l2="2"} 0`,
			discoveryLabels: nil,
			labelLimits:     labelLimits{labelLimit: 5},
			expectErr:       false,
		}, {
			title:           "Too many labels",
			scrapeLabels:    `metric{l1="1", l2="2", l3="3", l4="4", l5="5", l6="6"} 0`,
			discoveryLabels: nil,
			labelLimits:     labelLimits{labelLimit: 5},
			expectErr:       true,
		}, {
			title:           "Too many labels including discovery labels",
			scrapeLabels:    `metric{l1="1", l2="2", l3="3", l4="4"} 0`,
			discoveryLabels: []string{"l5", "5", "l6", "6"},
			labelLimits:     labelLimits{labelLimit: 5},
			expectErr:       true,
		}, {
			title:           "Valid labels name length",
			scrapeLabels:    `metric{l1="1", l2="2"} 0`,
			discoveryLabels: nil,
			labelLimits:     labelLimits{labelNameLengthLimit: 10},
			expectErr:       false,
		}, {
			title:           "Label name too long",
			scrapeLabels:    `metric{label_name_too_long="0"} 0`,
			discoveryLabels: nil,
			labelLimits:     labelLimits{labelNameLengthLimit: 10},
			expectErr:       true,
		}, {
			title:           "Discovery label name too long",
			scrapeLabels:    `metric{l1="1", l2="2"} 0`,
			discoveryLabels: []string{"label_name_too_long", "0"},
			labelLimits:     labelLimits{labelNameLengthLimit: 10},
			expectErr:       true,
		}, {
			title:           "Valid labels value length",
			scrapeLabels:    `metric{l1="1", l2="2"} 0`,
			discoveryLabels: nil,
			labelLimits:     labelLimits{labelValueLengthLimit: 10},
			expectErr:       false,
		}, {
			title:           "Label value too long",
			scrapeLabels:    `metric{l1="label_value_too_long"} 0`,
			discoveryLabels: nil,
			labelLimits:     labelLimits{labelValueLengthLimit: 10},
			expectErr:       true,
		}, {
			title:           "Discovery label value too long",
			scrapeLabels:    `metric{l1="1", l2="2"} 0`,
			discoveryLabels: []string{"l1", "label_value_too_long"},
			labelLimits:     labelLimits{labelValueLengthLimit: 10},
			expectErr:       true,
		},
	} {
		discoveryLabels := &Target{
			labels: labels.FromStrings(test.discoveryLabels...),
		}

		sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
			sl.sampleMutator = func(l labels.Labels) labels.Labels {
				return mutateSampleLabels(l, discoveryLabels, false, nil)
			}
			sl.reportSampleMutator = func(l labels.Labels) labels.Labels {
				return mutateReportSampleLabels(l, discoveryLabels)
			}
			sl.labelLimits = &test.labelLimits
		})

		app := sl.appender()
		_, _, _, err := app.append([]byte(test.scrapeLabels), "text/plain", time.Now())

		t.Logf("Test:%s", test.title)
		if test.expectErr {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.NoError(t, app.Commit())
		}
	}
}

func TestTargetScrapeIntervalAndTimeoutRelabel(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testTargetScrapeIntervalAndTimeoutRelabel(t, appV2)
	})
}

func testTargetScrapeIntervalAndTimeoutRelabel(t *testing.T, appV2 bool) {
	interval, _ := model.ParseDuration("2s")
	timeout, _ := model.ParseDuration("500ms")
	cfg := &config.ScrapeConfig{
		ScrapeInterval:             interval,
		ScrapeTimeout:              timeout,
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
		RelabelConfigs: []*relabel.Config{
			{
				SourceLabels:         model.LabelNames{model.ScrapeIntervalLabel},
				Regex:                relabel.MustNewRegexp("2s"),
				Replacement:          "3s",
				TargetLabel:          model.ScrapeIntervalLabel,
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
			{
				SourceLabels:         model.LabelNames{model.ScrapeTimeoutLabel},
				Regex:                relabel.MustNewRegexp("500ms"),
				Replacement:          "750ms",
				TargetLabel:          model.ScrapeTimeoutLabel,
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
		},
	}

	sa := selectAppendable(teststorage.NewAppendable(), appV2)
	sp, _ := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	tgts := []*targetgroup.Group{
		{
			Targets: []model.LabelSet{{model.AddressLabel: "127.0.0.1:9090"}},
		},
	}

	sp.Sync(tgts)
	defer sp.stop()

	require.Equal(t, "3s", sp.ActiveTargets()[0].labels.Get(model.ScrapeIntervalLabel))
	require.Equal(t, "750ms", sp.ActiveTargets()[0].labels.Get(model.ScrapeTimeoutLabel))
}

func TestTargetScrapeConvertClassicHistogramsToNHCBRelabel(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testTargetScrapeConvertClassicHistogramsToNHCBRelabel(t, appV2)
	})
}

func testTargetScrapeConvertClassicHistogramsToNHCBRelabel(t *testing.T, appV2 bool) {
	interval, _ := model.ParseDuration("2s")
	timeout, _ := model.ParseDuration("500ms")
	cfg := &config.ScrapeConfig{
		ScrapeInterval:             interval,
		ScrapeTimeout:              timeout,
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
		RelabelConfigs: []*relabel.Config{
			{
				SourceLabels:         model.LabelNames{convertClassicHistogramsToNHCBLabel},
				Regex:                relabel.MustNewRegexp("false"),
				Replacement:          "true",
				TargetLabel:          convertClassicHistogramsToNHCBLabel,
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
		},
	}

	sa := selectAppendable(teststorage.NewAppendable(), appV2)
	sp, _ := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	tgts := []*targetgroup.Group{
		{
			Targets: []model.LabelSet{{model.AddressLabel: "127.0.0.1:9090"}},
		},
	}

	sp.Sync(tgts)
	defer sp.stop()

	require.Equal(t, "true", sp.ActiveTargets()[0].labels.Get(convertClassicHistogramsToNHCBLabel))

	sp.targetMtx.Lock()
	require.Len(t, sp.loops, 1)
	for _, l := range sp.loops {
		require.True(t, l.(*scrapeLoop).convertClassicHistToNHCB)
	}
	sp.targetMtx.Unlock()
}

// Testing whether we can remove trailing .0 from histogram 'le' and summary 'quantile' labels.
func TestLeQuantileReLabel(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testLeQuantileReLabel(t, appV2)
	})
}

func testLeQuantileReLabel(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	cfg := &config.ScrapeConfig{
		JobName: "test",
		MetricRelabelConfigs: []*relabel.Config{
			{
				SourceLabels:         model.LabelNames{"le", "__name__"},
				Regex:                relabel.MustNewRegexp("(\\d+)\\.0+;.*_bucket"),
				Replacement:          relabel.DefaultRelabelConfig.Replacement,
				Separator:            relabel.DefaultRelabelConfig.Separator,
				TargetLabel:          "le",
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
			{
				SourceLabels:         model.LabelNames{"quantile"},
				Regex:                relabel.MustNewRegexp("(\\d+)\\.0+"),
				Replacement:          relabel.DefaultRelabelConfig.Replacement,
				Separator:            relabel.DefaultRelabelConfig.Separator,
				TargetLabel:          "quantile",
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
		},
		SampleLimit:                100,
		Scheme:                     "http",
		ScrapeInterval:             model.Duration(100 * time.Millisecond),
		ScrapeTimeout:              model.Duration(100 * time.Millisecond),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
	}

	metricsText := `
# HELP test_histogram This is a histogram with default buckets
# TYPE test_histogram histogram
test_histogram_bucket{address="0.0.0.0",port="5001",le="0.005"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="0.01"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="0.025"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="0.05"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="0.1"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="0.25"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="0.5"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="1.0"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="2.5"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="5.0"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="10.0"} 0
test_histogram_bucket{address="0.0.0.0",port="5001",le="+Inf"} 0
test_histogram_sum{address="0.0.0.0",port="5001"} 0
test_histogram_count{address="0.0.0.0",port="5001"} 0
# HELP test_summary Number of inflight requests sampled at a regular interval. Quantile buckets keep track of inflight requests over the last 60s.
# TYPE test_summary summary
test_summary{quantile="0.5"} 0
test_summary{quantile="0.9"} 0
test_summary{quantile="0.95"} 0
test_summary{quantile="0.99"} 0
test_summary{quantile="1.0"} 1
test_summary_sum 1
test_summary_count 199
`

	// The expected "le" values do not have the trailing ".0".
	expectedLeValues := []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "+Inf"}

	// The expected "quantile" values do not have the trailing ".0".
	expectedQuantileValues := []string{"0.5", "0.9", "0.95", "0.99", "1"}

	ts, scrapedTwice := newScrapableServer(metricsText)
	defer ts.Close()

	sa := selectAppendable(s, appV2)
	sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	require.NoError(t, err)
	defer sp.stop()

	testURL, err := url.Parse(ts.URL)
	require.NoError(t, err)
	sp.Sync([]*targetgroup.Group{
		{
			Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(testURL.Host)}},
		},
	})
	require.Len(t, sp.ActiveTargets(), 1)

	select {
	case <-time.After(5 * time.Second):
		t.Fatal("target was not scraped")
	case <-scrapedTwice:
	}

	ctx := t.Context()
	q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.Close() })

	checkValues := func(labelName string, expectedValues []string, series storage.SeriesSet) {
		foundLeValues := map[string]bool{}

		for series.Next() {
			s := series.At()
			v := s.Labels().Get(labelName)
			require.NotContains(t, foundLeValues, v, "duplicate label value found")
			foundLeValues[v] = true
		}

		require.Len(t, foundLeValues, len(expectedValues), "number of label values not as expected")
		for _, v := range expectedValues {
			require.Contains(t, foundLeValues, v, "label value not found")
		}
	}

	series := q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "test_histogram_bucket"))
	checkValues("le", expectedLeValues, series)

	series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "test_summary"))
	checkValues("quantile", expectedQuantileValues, series)
}

// Testing whether we can automatically convert scraped classic histograms into native histograms with custom buckets.
func TestConvertClassicHistogramsToNHCB(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testConvertClassicHistogramsToNHCB(t, appV2)
	})
}

func testConvertClassicHistogramsToNHCB(t *testing.T, appV2 bool) {
	t.Parallel()

	genTestCounterText := func(name string) string {
		return fmt.Sprintf(`
# HELP %s some help text
# TYPE %s counter
%s{address="0.0.0.0",port="5001"} 1
`, name, name, name)
	}
	genTestHistText := func(name string) string {
		data := map[string]any{
			"name": name,
		}
		b := &bytes.Buffer{}
		require.NoError(t, template.Must(template.New("").Parse(`
# HELP {{.name}} This is a histogram with default buckets
# TYPE {{.name}} histogram
{{.name}}_bucket{address="0.0.0.0",port="5001",le="0.005"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="0.01"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="0.025"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="0.05"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="0.1"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="0.25"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="0.5"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="1"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="2.5"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="5"} 0
{{.name}}_bucket{address="0.0.0.0",port="5001",le="10"} 1
{{.name}}_bucket{address="0.0.0.0",port="5001",le="+Inf"} 1
{{.name}}_sum{address="0.0.0.0",port="5001"} 10
{{.name}}_count{address="0.0.0.0",port="5001"} 1
`)).Execute(b, data))
		return b.String()
	}
	genTestCounterProto := func(name string) string {
		return fmt.Sprintf(`
name: "%s"
help: "some help text"
type: COUNTER
metric: <
	label: <
		name: "address"
		value: "0.0.0.0"
	>
	label: <
		name: "port"
		value: "5001"
	>
	counter: <
		value: %d
	>
>
`, name, 1)
	}
	genTestHistProto := func(name string, hasClassic, hasExponential bool) string {
		var classic string
		if hasClassic {
			classic = `
bucket: <
	cumulative_count: 0
	upper_bound: 0.005
>
bucket: <
	cumulative_count: 0
	upper_bound: 0.01
>
bucket: <
	cumulative_count: 0
	upper_bound: 0.025
>
bucket: <
	cumulative_count: 0
	upper_bound: 0.05
>
bucket: <
	cumulative_count: 0
	upper_bound: 0.1
>
bucket: <
	cumulative_count: 0
	upper_bound: 0.25
>
bucket: <
	cumulative_count: 0
	upper_bound: 0.5
>
bucket: <
	cumulative_count: 0
	upper_bound: 1
>
bucket: <
	cumulative_count: 0
	upper_bound: 2.5
>
bucket: <
	cumulative_count: 0
	upper_bound: 5
>
bucket: <
	cumulative_count: 1
	upper_bound: 10
>`
		}
		var expo string
		if hasExponential {
			expo = `
schema: 3
zero_threshold: 2.938735877055719e-39
zero_count: 0
positive_span: <
	offset: 2
	length: 1
>
positive_delta: 1`
		}
		return fmt.Sprintf(`
name: "%s"
help: "This is a histogram with default buckets"
type: HISTOGRAM
metric: <
	label: <
		name: "address"
		value: "0.0.0.0"
	>
	label: <
		name: "port"
		value: "5001"
	>
	histogram: <
		sample_count: 1
		sample_sum: 10
		%s
		%s
	>
>
`, name, classic, expo)
	}

	genTestHistOM2 := func(name string, hasClassic, hasExponential bool) string {
		fields := []string{"count:1", "sum:10"}
		if hasExponential {
			fields = append(fields, "schema:3", "zero_threshold:2.938735877055719e-39", "zero_count:0", "positive_spans:[2:1]", "positive_buckets:[1]")
		}
		if hasClassic {
			fields = append(fields, "bucket:[0.005:0,0.01:0,0.025:0,0.05:0,0.1:0,0.25:0,0.5:0,1.0:0,2.5:0,5.0:0,10.0:1,+Inf:1]")
		}
		return fmt.Sprintf(`
# HELP %s This is a histogram with default buckets
# TYPE %s histogram
%s{address="0.0.0.0",port="5001"} {%s}
`, name, name, name, strings.Join(fields, ","))
	}

	metricsTexts := map[string]struct {
		text           []string
		contentType    string
		hasClassic     bool
		hasExponential bool
	}{
		"text": {
			text: []string{
				genTestCounterText("test_metric_1"),
				genTestCounterText("test_metric_1_count"),
				genTestCounterText("test_metric_1_sum"),
				genTestCounterText("test_metric_1_bucket"),
				genTestHistText("test_histogram_1"),
				genTestCounterText("test_metric_2"),
				genTestCounterText("test_metric_2_count"),
				genTestCounterText("test_metric_2_sum"),
				genTestCounterText("test_metric_2_bucket"),
				genTestHistText("test_histogram_2"),
				genTestCounterText("test_metric_3"),
				genTestCounterText("test_metric_3_count"),
				genTestCounterText("test_metric_3_sum"),
				genTestCounterText("test_metric_3_bucket"),
				genTestHistText("test_histogram_3"),
			},
			hasClassic: true,
		},
		"text, in different order": {
			text: []string{
				genTestCounterText("test_metric_1"),
				genTestCounterText("test_metric_1_count"),
				genTestCounterText("test_metric_1_sum"),
				genTestCounterText("test_metric_1_bucket"),
				genTestHistText("test_histogram_1"),
				genTestCounterText("test_metric_2"),
				genTestCounterText("test_metric_2_count"),
				genTestCounterText("test_metric_2_sum"),
				genTestCounterText("test_metric_2_bucket"),
				genTestHistText("test_histogram_2"),
				genTestHistText("test_histogram_3"),
				genTestCounterText("test_metric_3"),
				genTestCounterText("test_metric_3_count"),
				genTestCounterText("test_metric_3_sum"),
				genTestCounterText("test_metric_3_bucket"),
			},
			hasClassic: true,
		},
		"protobuf": {
			text: []string{
				genTestCounterProto("test_metric_1"),
				genTestCounterProto("test_metric_1_count"),
				genTestCounterProto("test_metric_1_sum"),
				genTestCounterProto("test_metric_1_bucket"),
				genTestHistProto("test_histogram_1", true, false),
				genTestCounterProto("test_metric_2"),
				genTestCounterProto("test_metric_2_count"),
				genTestCounterProto("test_metric_2_sum"),
				genTestCounterProto("test_metric_2_bucket"),
				genTestHistProto("test_histogram_2", true, false),
				genTestCounterProto("test_metric_3"),
				genTestCounterProto("test_metric_3_count"),
				genTestCounterProto("test_metric_3_sum"),
				genTestCounterProto("test_metric_3_bucket"),
				genTestHistProto("test_histogram_3", true, false),
			},
			contentType: "application/vnd.google.protobuf",
			hasClassic:  true,
		},
		"protobuf, in different order": {
			text: []string{
				genTestHistProto("test_histogram_1", true, false),
				genTestCounterProto("test_metric_1"),
				genTestCounterProto("test_metric_1_count"),
				genTestCounterProto("test_metric_1_sum"),
				genTestCounterProto("test_metric_1_bucket"),
				genTestHistProto("test_histogram_2", true, false),
				genTestCounterProto("test_metric_2"),
				genTestCounterProto("test_metric_2_count"),
				genTestCounterProto("test_metric_2_sum"),
				genTestCounterProto("test_metric_2_bucket"),
				genTestHistProto("test_histogram_3", true, false),
				genTestCounterProto("test_metric_3"),
				genTestCounterProto("test_metric_3_count"),
				genTestCounterProto("test_metric_3_sum"),
				genTestCounterProto("test_metric_3_bucket"),
			},
			contentType: "application/vnd.google.protobuf",
			hasClassic:  true,
		},
		"protobuf, with additional native exponential histogram": {
			text: []string{
				genTestCounterProto("test_metric_1"),
				genTestCounterProto("test_metric_1_count"),
				genTestCounterProto("test_metric_1_sum"),
				genTestCounterProto("test_metric_1_bucket"),
				genTestHistProto("test_histogram_1", true, true),
				genTestCounterProto("test_metric_2"),
				genTestCounterProto("test_metric_2_count"),
				genTestCounterProto("test_metric_2_sum"),
				genTestCounterProto("test_metric_2_bucket"),
				genTestHistProto("test_histogram_2", true, true),
				genTestCounterProto("test_metric_3"),
				genTestCounterProto("test_metric_3_count"),
				genTestCounterProto("test_metric_3_sum"),
				genTestCounterProto("test_metric_3_bucket"),
				genTestHistProto("test_histogram_3", true, true),
			},
			contentType:    "application/vnd.google.protobuf",
			hasClassic:     true,
			hasExponential: true,
		},
		"protobuf, with only native exponential histogram": {
			text: []string{
				genTestCounterProto("test_metric_1"),
				genTestCounterProto("test_metric_1_count"),
				genTestCounterProto("test_metric_1_sum"),
				genTestCounterProto("test_metric_1_bucket"),
				genTestHistProto("test_histogram_1", false, true),
				genTestCounterProto("test_metric_2"),
				genTestCounterProto("test_metric_2_count"),
				genTestCounterProto("test_metric_2_sum"),
				genTestCounterProto("test_metric_2_bucket"),
				genTestHistProto("test_histogram_2", false, true),
				genTestCounterProto("test_metric_3"),
				genTestCounterProto("test_metric_3_count"),
				genTestCounterProto("test_metric_3_sum"),
				genTestCounterProto("test_metric_3_bucket"),
				genTestHistProto("test_histogram_3", false, true),
			},
			contentType:    "application/vnd.google.protobuf",
			hasExponential: true,
		},
		"openmetrics2": {
			text: []string{
				genTestCounterText("test_metric_1"),
				genTestCounterText("test_metric_1_count"),
				genTestCounterText("test_metric_1_sum"),
				genTestCounterText("test_metric_1_bucket"),
				genTestHistOM2("test_histogram_1", true, false),
				genTestCounterText("test_metric_2"),
				genTestCounterText("test_metric_2_count"),
				genTestCounterText("test_metric_2_sum"),
				genTestCounterText("test_metric_2_bucket"),
				genTestHistOM2("test_histogram_2", true, false),
				genTestCounterText("test_metric_3"),
				genTestCounterText("test_metric_3_count"),
				genTestCounterText("test_metric_3_sum"),
				genTestCounterText("test_metric_3_bucket"),
				genTestHistOM2("test_histogram_3", true, false),
			},
			contentType: "application/openmetrics-text; version=2.0.0",
			hasClassic:  true,
		},
		"openmetrics2, in different order": {
			text: []string{
				genTestHistOM2("test_histogram_1", true, false),
				genTestCounterText("test_metric_1"),
				genTestCounterText("test_metric_1_count"),
				genTestCounterText("test_metric_1_sum"),
				genTestCounterText("test_metric_1_bucket"),
				genTestHistOM2("test_histogram_2", true, false),
				genTestCounterText("test_metric_2"),
				genTestCounterText("test_metric_2_count"),
				genTestCounterText("test_metric_2_sum"),
				genTestCounterText("test_metric_2_bucket"),
				genTestHistOM2("test_histogram_3", true, false),
				genTestCounterText("test_metric_3"),
				genTestCounterText("test_metric_3_count"),
				genTestCounterText("test_metric_3_sum"),
				genTestCounterText("test_metric_3_bucket"),
			},
			contentType: "application/openmetrics-text; version=2.0.0",
			hasClassic:  true,
		},
		"openmetrics2, with additional native exponential histogram": {
			text: []string{
				genTestCounterText("test_metric_1"),
				genTestCounterText("test_metric_1_count"),
				genTestCounterText("test_metric_1_sum"),
				genTestCounterText("test_metric_1_bucket"),
				genTestHistOM2("test_histogram_1", true, true),
				genTestCounterText("test_metric_2"),
				genTestCounterText("test_metric_2_count"),
				genTestCounterText("test_metric_2_sum"),
				genTestCounterText("test_metric_2_bucket"),
				genTestHistOM2("test_histogram_2", true, true),
				genTestCounterText("test_metric_3"),
				genTestCounterText("test_metric_3_count"),
				genTestCounterText("test_metric_3_sum"),
				genTestCounterText("test_metric_3_bucket"),
				genTestHistOM2("test_histogram_3", true, true),
			},
			contentType:    "application/openmetrics-text; version=2.0.0",
			hasClassic:     true,
			hasExponential: true,
		},
		"openmetrics2, with only native exponential histogram": {
			text: []string{
				genTestCounterText("test_metric_1"),
				genTestCounterText("test_metric_1_count"),
				genTestCounterText("test_metric_1_sum"),
				genTestCounterText("test_metric_1_bucket"),
				genTestHistOM2("test_histogram_1", false, true),
				genTestCounterText("test_metric_2"),
				genTestCounterText("test_metric_2_count"),
				genTestCounterText("test_metric_2_sum"),
				genTestCounterText("test_metric_2_bucket"),
				genTestHistOM2("test_histogram_2", false, true),
				genTestCounterText("test_metric_3"),
				genTestCounterText("test_metric_3_count"),
				genTestCounterText("test_metric_3_sum"),
				genTestCounterText("test_metric_3_bucket"),
				genTestHistOM2("test_histogram_3", false, true),
			},
			contentType:    "application/openmetrics-text; version=2.0.0",
			hasExponential: true,
		},
	}

	checkBucketValues := func(t testing.TB, expectedCount int, series storage.SeriesSet) {
		labelName := "le"
		var expectedValues []string
		if expectedCount > 0 {
			expectedValues = []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1.0", "2.5", "5.0", "10.0", "+Inf"}
		}
		foundLeValues := map[string]bool{}

		for series.Next() {
			s := series.At()
			v := s.Labels().Get(labelName)
			require.NotContains(t, foundLeValues, v, "duplicate label value found")
			foundLeValues[v] = true
		}

		require.Len(t, foundLeValues, len(expectedValues), "unexpected number of label values, expected %v but found %v", expectedValues, foundLeValues)
		for _, v := range expectedValues {
			require.Contains(t, foundLeValues, v, "label value not found")
		}
	}

	// Checks that the expected series is present and runs a basic sanity check of the float values.
	checkFloatSeries := func(t testing.TB, series storage.SeriesSet, expectedCount int, expectedFloat float64) {
		count := 0
		for series.Next() {
			i := series.At().Iterator(nil)
		loop:
			for {
				switch i.Next() {
				case chunkenc.ValNone:
					break loop
				case chunkenc.ValFloat:
					_, f := i.At()
					require.Equal(t, expectedFloat, f)
				case chunkenc.ValHistogram:
					panic("unexpected value type: histogram")
				case chunkenc.ValFloatHistogram:
					panic("unexpected value type: float histogram")
				default:
					panic("unexpected value type")
				}
			}
			count++
		}
		require.Equal(t, expectedCount, count, "number of float series not as expected")
	}

	// Checks that the expected series is present and runs a basic sanity check of the histogram values.
	checkHistSeries := func(t testing.TB, series storage.SeriesSet, expectedCount int, expectedSchema int32) {
		count := 0
		for series.Next() {
			i := series.At().Iterator(nil)
		loop:
			for {
				switch i.Next() {
				case chunkenc.ValNone:
					break loop
				case chunkenc.ValFloat:
					panic("unexpected value type: float")
				case chunkenc.ValHistogram:
					_, h := i.AtHistogram(nil)
					require.Equal(t, expectedSchema, h.Schema)
					require.Equal(t, uint64(1), h.Count)
					require.Equal(t, 10.0, h.Sum)
				case chunkenc.ValFloatHistogram:
					_, h := i.AtFloatHistogram(nil)
					require.Equal(t, expectedSchema, h.Schema)
					require.Equal(t, uint64(1), h.Count)
					require.Equal(t, 10.0, h.Sum)
				default:
					panic("unexpected value type")
				}
			}
			count++
		}
		require.Equal(t, expectedCount, count, "number of histogram series not as expected")
	}

	for metricsTextName, metricsText := range metricsTexts {
		for name, tc := range map[string]struct {
			alwaysScrapeClassicHistograms bool
			convertClassicHistToNHCB      bool
		}{
			"convert with scrape": {
				alwaysScrapeClassicHistograms: true,
				convertClassicHistToNHCB:      true,
			},
			"convert without scrape": {
				alwaysScrapeClassicHistograms: false,
				convertClassicHistToNHCB:      true,
			},
			"scrape without convert": {
				alwaysScrapeClassicHistograms: true,
				convertClassicHistToNHCB:      false,
			},
			"scrape with nil convert": {
				alwaysScrapeClassicHistograms: true,
			},
			"neither scrape nor convert": {
				alwaysScrapeClassicHistograms: false,
				convertClassicHistToNHCB:      false,
			},
		} {
			var expectedClassicHistCount, expectedNativeHistCount int
			var expectCustomBuckets bool
			if metricsText.hasExponential {
				expectedNativeHistCount = 1
				expectCustomBuckets = false
				expectedClassicHistCount = 0
				if metricsText.hasClassic && tc.alwaysScrapeClassicHistograms {
					expectedClassicHistCount = 1
				}
			} else if metricsText.hasClassic {
				switch {
				case !tc.convertClassicHistToNHCB:
					expectedClassicHistCount = 1
					expectedNativeHistCount = 0
				case tc.alwaysScrapeClassicHistograms && tc.convertClassicHistToNHCB:
					expectedClassicHistCount = 1
					expectedNativeHistCount = 1
					expectCustomBuckets = true
				case !tc.alwaysScrapeClassicHistograms && tc.convertClassicHistToNHCB:
					expectedClassicHistCount = 0
					expectedNativeHistCount = 1
					expectCustomBuckets = true
				}
			}

			t.Run(fmt.Sprintf("%s with %s", name, metricsTextName), func(t *testing.T) {
				t.Parallel()
				s := teststorage.New(t)

				sl, _ := newTestScrapeLoop(t, withAppendable(s, appV2), func(sl *scrapeLoop) {
					sl.alwaysScrapeClassicHist = tc.alwaysScrapeClassicHistograms
					sl.convertClassicHistToNHCB = tc.convertClassicHistToNHCB
					sl.enableNativeHistogramScraping = true
					sl.enableOpenMetrics2 = true
				})

				var content []byte
				contentType := metricsText.contentType
				switch contentType {
				case "application/vnd.google.protobuf":
					buf := &bytes.Buffer{}
					for _, text := range metricsText.text {
						// In case of protobuf, we have to create the binary representation.
						pb := &dto.MetricFamily{}
						// From text to proto message.
						require.NoError(t, proto.UnmarshalText(text, pb))
						// From proto message to binary protobuf.
						buf.Write(protoMarshalDelimited(t, pb))
					}
					content = buf.Bytes()
				case "application/openmetrics-text; version=2.0.0":
					var b strings.Builder
					for _, text := range metricsText.text {
						b.WriteString(strings.TrimLeft(text, "\n"))
					}
					b.WriteString("# EOF\n")
					content = []byte(b.String())
				case "text/plain", "":
					// The input text fragments already have a newline at the
					// end, so we just concatenate them without separator.
					content = []byte(strings.Join(metricsText.text, ""))
					contentType = "text/plain"
				default:
					t.Error("unexpected content type")
				}
				now := time.Now()
				app := sl.appender()
				_, _, _, err := app.append(content, contentType, now)
				require.NoError(t, err)
				require.NoError(t, app.Commit())

				var expectedSchema int32
				if expectCustomBuckets {
					expectedSchema = histogram.CustomBucketsSchema
				} else {
					expectedSchema = 3
				}

				// Validated what was appended can be queried.
				ctx := t.Context()
				q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
				require.NoError(t, err)
				t.Cleanup(func() { _ = q.Close() })

				var series storage.SeriesSet
				for i := 1; i <= 3; i++ {
					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_metric_%d", i)))
					checkFloatSeries(t, series, 1, 1.)

					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_metric_%d_count", i)))
					checkFloatSeries(t, series, 1, 1.)

					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_metric_%d_sum", i)))
					checkFloatSeries(t, series, 1, 1.)

					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_metric_%d_bucket", i)))
					checkFloatSeries(t, series, 1, 1.)

					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_histogram_%d_count", i)))
					checkFloatSeries(t, series, expectedClassicHistCount, 1.)

					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_histogram_%d_sum", i)))
					checkFloatSeries(t, series, expectedClassicHistCount, 10.)

					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_histogram_%d_bucket", i)))
					checkBucketValues(t, expectedClassicHistCount, series)

					series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", fmt.Sprintf("test_histogram_%d", i)))
					checkHistSeries(t, series, expectedNativeHistCount, expectedSchema)
				}
			})
		}
	}
}

func TestTypeUnitReLabel(t *testing.T) {
	for _, enableMetadataRelabeling := range []bool{false, true} {
		for _, enableTypeAndUnitLabels := range []bool{false, true} {
			if !enableMetadataRelabeling && !enableTypeAndUnitLabels {
				continue
			}
			t.Run(fmt.Sprintf("enableMetadataRelabeling=%v/enableTypeAndUnitLabels=%v", enableMetadataRelabeling, enableTypeAndUnitLabels), func(t *testing.T) {
				s := teststorage.New(t)

				cfg := &config.ScrapeConfig{
					JobName: "test",
					MetricRelabelConfigs: []*relabel.Config{
						{
							SourceLabels:         model.LabelNames{"__name__", "__type__"},
							Separator:            ";",
							Regex:                relabel.MustNewRegexp(".*_total;"),
							Replacement:          "counter",
							TargetLabel:          "__type__",
							Action:               relabel.Replace,
							NameValidationScheme: model.UTF8Validation,
						},
						{
							SourceLabels:         model.LabelNames{"__name__", "__unit__"},
							Separator:            ";",
							Regex:                relabel.MustNewRegexp(".*_bytes;"),
							Replacement:          "bytes",
							TargetLabel:          "__unit__",
							Action:               relabel.Replace,
							NameValidationScheme: model.UTF8Validation,
						},
						{
							SourceLabels:         model.LabelNames{"__name__", "__help__"},
							Separator:            ";",
							Regex:                relabel.MustNewRegexp("test_metric_2_total;"),
							Replacement:          "Inferred help for metric 2",
							TargetLabel:          "__help__",
							Action:               relabel.Replace,
							NameValidationScheme: model.UTF8Validation,
						},
					},
					SampleLimit:                100,
					Scheme:                     "http",
					ScrapeInterval:             model.Duration(100 * time.Millisecond),
					ScrapeTimeout:              model.Duration(100 * time.Millisecond),
					MetricNameValidationScheme: model.UTF8Validation,
					MetricNameEscapingScheme:   model.AllowUTF8,
				}

				metricsText := `
test_metric_2_total 234

# HELP test_metric_1_total This is a counter
# TYPE test_metric_1_total counter
test_metric_1_total 123

# HELP disk_usage_bytes This is a gauge
# TYPE disk_usage_bytes gauge
disk_usage_bytes 456
`

				ts, scrapedTwice := newScrapableServer(metricsText)
				defer ts.Close()

				sa := selectAppendable(s, true)
				sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{
					EnableTypeAndUnitLabels:  enableTypeAndUnitLabels,
					EnableMetadataRelabeling: enableMetadataRelabeling,
					AppendMetadata:           true,
				}, newTestScrapeMetrics(t))
				require.NoError(t, err)
				defer sp.stop()

				testURL, err := url.Parse(ts.URL)
				require.NoError(t, err)
				sp.Sync([]*targetgroup.Group{
					{
						Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(testURL.Host)}},
					},
				})
				targets := sp.ActiveTargets()
				require.Len(t, targets, 1)

				select {
				case <-time.After(5 * time.Second):
					t.Fatal("target was not scraped")
				case <-scrapedTwice:
				}

				ctx := t.Context()
				q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
				require.NoError(t, err)
				t.Cleanup(func() { _ = q.Close() })

				series := q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", ".*_total$"))
				var totalCount int
				for series.Next() {
					totalCount++
					s := series.At()
					if enableTypeAndUnitLabels {
						require.Equal(t, "counter", s.Labels().Get("__type__"))
					} else {
						require.Empty(t, s.Labels().Get("__type__"))
					}
				}
				require.Equal(t, 2, totalCount)

				series = q.Select(ctx, false, nil, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "disk_usage_bytes"))
				var diskCount int
				for series.Next() {
					diskCount++
					s := series.At()
					if enableTypeAndUnitLabels {
						require.Equal(t, "gauge", s.Labels().Get("__type__"))
						require.Equal(t, "bytes", s.Labels().Get("__unit__"))
					} else {
						require.Empty(t, s.Labels().Get("__type__"))
						require.Empty(t, s.Labels().Get("__unit__"))
					}
				}
				require.Equal(t, 1, diskCount)

				md, ok := targets[0].GetMetadata("test_metric_1_total")
				require.True(t, ok)
				require.Equal(t, model.MetricTypeCounter, md.Type)
				require.Equal(t, "This is a counter", md.Help)

				md, ok = targets[0].GetMetadata("test_metric_2_total")
				if enableMetadataRelabeling {
					require.True(t, ok)
					require.Equal(t, model.MetricTypeCounter, md.Type)
					require.Equal(t, "Inferred help for metric 2", md.Help)
				} else {
					require.False(t, ok)
				}

				md, ok = targets[0].GetMetadata("disk_usage_bytes")
				require.True(t, ok)
				require.Equal(t, model.MetricTypeGauge, md.Type)
				if enableMetadataRelabeling {
					require.Equal(t, "bytes", md.Unit)
				} else {
					require.Empty(t, md.Unit)
				}
				require.Equal(t, "This is a gauge", md.Help)
			})
		}
	}
}

func TestScrapeLoopRunCreatesStaleMarkersOnFailedScrapeForTimestampedMetrics(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopRunCreatesStaleMarkersOnFailedScrapeForTimestampedMetrics(t, appV2)
	})
}

func testScrapeLoopRunCreatesStaleMarkersOnFailedScrapeForTimestampedMetrics(t *testing.T, appV2 bool) {
	signal := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(t.Context())
	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.ctx = ctx // Since we're writing samples directly below we need to provide a protocol fallback.
		sl.fallbackScrapeProtocol = "text/plain"
		sl.trackTimestampsStaleness = true
	})

	// Succeed once, several failures, then stop.
	numScrapes := 0
	scraper.scrapeFunc = func(_ context.Context, w io.Writer) error {
		numScrapes++

		switch numScrapes {
		case 1:
			_, _ = fmt.Fprintf(w, "metric_a 42 %d\n", time.Now().UnixNano()/int64(time.Millisecond))
			return nil
		case 5:
			cancel()
		}
		return errors.New("scrape failed")
	}

	go func() {
		sl.run(nil)
		signal <- struct{}{}
	}()

	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("Scrape wasn't stopped.")
	}

	got := appTest.ResultSamples()
	// 1 successfully scraped sample, 1 stale marker after first fail, 5 report samples for
	// each scrape successful or not.
	require.Len(t, got, 27, "Appended samples not as expected:\n%s", appTest)
	require.Equal(t, 42.0, got[0].V, "Appended first sample not as expected")
	require.True(t, value.IsStaleNaN(got[6].V),
		"Appended second sample not as expected. Wanted: stale NaN Got: %x", math.Float64bits(got[6].V))
}

func TestScrapeLoopCompression(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopCompression(t, appV2)
	})
}

func testScrapeLoopCompression(t *testing.T, appV2 bool) {
	s := teststorage.New(t)

	metricsText := makeTestGauges(10)

	for _, tc := range []struct {
		enableCompression bool
		enableZstd        bool
		acceptEncoding    string
	}{
		{
			enableCompression: true,
			acceptEncoding:    "zstd,gzip",
			enableZstd:        true,
		},
		{
			enableCompression: true,
			acceptEncoding:    "gzip",
		},
		{
			enableCompression: false,
			acceptEncoding:    "identity",
		},
	} {
		t.Run(fmt.Sprintf("compression=%v,acceptEncoding=%s", tc.enableCompression, tc.acceptEncoding), func(t *testing.T) {
			scraped := make(chan bool)

			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, tc.acceptEncoding, r.Header.Get("Accept-Encoding"), "invalid value of the Accept-Encoding header")
				_, _ = fmt.Fprint(w, string(metricsText))
				close(scraped)
			}))
			defer ts.Close()

			cfg := &config.ScrapeConfig{
				JobName:                    "test",
				SampleLimit:                100,
				Scheme:                     "http",
				ScrapeInterval:             model.Duration(100 * time.Millisecond),
				ScrapeTimeout:              model.Duration(100 * time.Millisecond),
				EnableCompression:          tc.enableCompression,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			}

			sa := selectAppendable(s, appV2)
			sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{EnableZstdScrape: tc.enableZstd}, newTestScrapeMetrics(t))
			require.NoError(t, err)
			defer sp.stop()

			testURL, err := url.Parse(ts.URL)
			require.NoError(t, err)
			sp.Sync([]*targetgroup.Group{
				{
					Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(testURL.Host)}},
				},
			})
			require.Len(t, sp.ActiveTargets(), 1)

			select {
			case <-time.After(5 * time.Second):
				t.Fatal("target was not scraped")
			case <-scraped:
			}
		})
	}
}

func TestPickSchema(t *testing.T) {
	tcs := []struct {
		factor float64
		schema int32
	}{
		{
			factor: 65536,
			schema: -4,
		},
		{
			factor: 256,
			schema: -3,
		},
		{
			factor: 16,
			schema: -2,
		},
		{
			factor: 4,
			schema: -1,
		},
		{
			factor: 2,
			schema: 0,
		},
		{
			factor: 1.4,
			schema: 1,
		},
		{
			factor: 1.1,
			schema: 2,
		},
		{
			factor: 1.09,
			schema: 3,
		},
		{
			factor: 1.04,
			schema: 4,
		},
		{
			factor: 1.02,
			schema: 5,
		},
		{
			factor: 1.01,
			schema: 6,
		},
		{
			factor: 1.005,
			schema: 7,
		},
		{
			factor: 1.002,
			schema: 8,
		},
		// The default value of native_histogram_min_bucket_factor
		{
			factor: 0,
			schema: 8,
		},
	}

	for _, tc := range tcs {
		schema := pickSchema(tc.factor)
		require.Equal(t, tc.schema, schema)
	}
}

func BenchmarkTargetScraperGzip(b *testing.B) {
	scenarios := []struct {
		metricsCount int
		body         []byte
	}{
		{metricsCount: 1},
		{metricsCount: 100},
		{metricsCount: 1000},
		{metricsCount: 10000},
		{metricsCount: 100000},
	}

	for i := range scenarios {
		var buf bytes.Buffer
		var name string
		gw := gzip.NewWriter(&buf)
		for j := 0; j < scenarios[i].metricsCount; j++ {
			name = fmt.Sprintf("go_memstats_alloc_bytes_total_%d", j)
			_, _ = fmt.Fprintf(gw, "# HELP %s Total number of bytes allocated, even if freed.\n", name)
			_, _ = fmt.Fprintf(gw, "# TYPE %s counter\n", name)
			_, _ = fmt.Fprintf(gw, "%s %d\n", name, i*j)
		}
		require.NoError(b, gw.Close())
		scenarios[i].body = buf.Bytes()
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `text/plain; version=0.0.4`)
		w.Header().Set("Content-Encoding", "gzip")
		for _, scenario := range scenarios {
			if strconv.Itoa(scenario.metricsCount) == r.URL.Query()["count"][0] {
				_, _ = w.Write(scenario.body)
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
	})

	server := httptest.NewServer(handler)
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		panic(err)
	}

	client, err := config_util.NewClientFromConfig(config_util.DefaultHTTPClientConfig, "test_job")
	if err != nil {
		panic(err)
	}

	for _, scenario := range scenarios {
		b.Run(fmt.Sprintf("metrics=%d", scenario.metricsCount), func(b *testing.B) {
			ts := &targetScraper{
				Target: &Target{
					labels: labels.FromStrings(
						model.SchemeLabel, serverURL.Scheme,
						model.AddressLabel, serverURL.Host,
					),
					scrapeConfig: &config.ScrapeConfig{
						MetricNameValidationScheme: model.UTF8Validation,
						MetricNameEscapingScheme:   model.AllowUTF8,
						Params:                     url.Values{"count": []string{strconv.Itoa(scenario.metricsCount)}},
					},
				},
				client:  client,
				timeout: time.Second,
			}
			b.ResetTimer()
			for b.Loop() {
				_, err = ts.scrape(context.Background())
				require.NoError(b, err)
			}
		})
	}
}

// When a scrape contains multiple instances for the same time series we should increment
// prometheus_target_scrapes_sample_duplicate_timestamp_total metric.
func TestScrapeLoopSeriesAddedDuplicates(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopSeriesAddedDuplicates(t, appV2)
	})
}

func testScrapeLoopSeriesAddedDuplicates(t *testing.T, appV2 bool) {
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2))

	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("test_metric 1\ntest_metric 2\ntest_metric 3\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 3, total)
	require.Equal(t, 3, added)
	require.Equal(t, 1, seriesAdded)
	require.Equal(t, 2.0, prom_testutil.ToFloat64(sl.metrics.targetScrapeSampleDuplicate))

	app = sl.appender()
	total, added, seriesAdded, err = app.append([]byte("test_metric 1\ntest_metric 1\ntest_metric 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 3, total)
	require.Equal(t, 3, added)
	require.Equal(t, 0, seriesAdded)
	require.Equal(t, 4.0, prom_testutil.ToFloat64(sl.metrics.targetScrapeSampleDuplicate))

	// When different timestamps are supplied, multiple samples are accepted.
	app = sl.appender()
	total, added, seriesAdded, err = app.append([]byte("test_metric 1 1001\ntest_metric 1 1002\ntest_metric 1 1003\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 3, total)
	require.Equal(t, 3, added)
	require.Equal(t, 0, seriesAdded)
	// Metric is not higher than last time.
	require.Equal(t, 4.0, prom_testutil.ToFloat64(sl.metrics.targetScrapeSampleDuplicate))
}

// This tests running a full scrape loop and checking that the scrape option
// `native_histogram_min_bucket_factor` is used correctly.
func TestNativeHistogramMaxSchemaSet(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		for _, tc := range []struct {
			name            string
			minBucketFactor string
			expectedSchema  int32
		}{
			{
				name:            "min factor not specified",
				minBucketFactor: "",
				expectedSchema:  3, // Factor 1.09.
			},
			{
				name:            "min factor 1",
				minBucketFactor: "native_histogram_min_bucket_factor: 1",
				expectedSchema:  3, // Factor 1.09.
			},
			{
				name:            "min factor 2",
				minBucketFactor: "native_histogram_min_bucket_factor: 2",
				expectedSchema:  0, // Factor 2.00.
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				testNativeHistogramMaxSchemaSet(t, tc.minBucketFactor, tc.expectedSchema, appV2)
			})
		}
	})
}

func testNativeHistogramMaxSchemaSet(t *testing.T, minBucketFactor string, expectedSchema int32, appV2 bool) {
	// Create a ProtoBuf message to serve as a Prometheus metric.
	nativeHistogram := prometheus.NewHistogram(
		prometheus.HistogramOpts{
			Namespace:                      "testing",
			Name:                           "example_native_histogram",
			Help:                           "This is used for testing",
			NativeHistogramBucketFactor:    1.1,
			NativeHistogramMaxBucketNumber: 100,
		},
	)
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(nativeHistogram))
	nativeHistogram.Observe(1.0)
	nativeHistogram.Observe(1.0)
	nativeHistogram.Observe(1.0)
	nativeHistogram.Observe(10.0) // in different bucket since > 1*1.1.
	nativeHistogram.Observe(10.0)

	gathered, err := registry.Gather()
	require.NoError(t, err)
	require.NotEmpty(t, gathered)

	histogramMetricFamily := gathered[0]
	buffer := protoMarshalDelimited(t, histogramMetricFamily)

	// Create an HTTP server to serve /metrics via ProtoBuf
	metricsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", `application/vnd.google.protobuf; proto=io.prometheus.client.MetricFamily; encoding=delimited`)
		_, _ = w.Write(buffer)
	}))
	defer metricsServer.Close()

	// Create a scrape loop with the HTTP server as the target.
	configStr := fmt.Sprintf(`
global:
  metric_name_validation_scheme: legacy
  scrape_interval: 50ms
  scrape_timeout: 25ms
scrape_configs:
  - job_name: test
    scrape_native_histograms: true
    %s
    static_configs:
      - targets: [%s]
`, minBucketFactor, strings.ReplaceAll(metricsServer.URL, "http://", ""))

	s := teststorage.New(t)
	reg := prometheus.NewRegistry()

	sa := selectAppendable(s, appV2)
	mng, err := NewManager(&Options{DiscoveryReloadInterval: model.Duration(10 * time.Millisecond)}, nil, nil, sa.V1(), sa.V2(), reg)
	require.NoError(t, err)

	cfg, err := config.Load(configStr, promslog.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, mng.ApplyConfig(cfg))
	tsets := make(chan map[string][]*targetgroup.Group)
	go func() {
		require.NoError(t, mng.Run(tsets))
	}()
	defer mng.Stop()

	// Get the static targets and apply them to the scrape manager.
	require.Len(t, cfg.ScrapeConfigs, 1)
	scrapeCfg := cfg.ScrapeConfigs[0]
	require.Len(t, scrapeCfg.ServiceDiscoveryConfigs, 1)
	staticDiscovery, ok := scrapeCfg.ServiceDiscoveryConfigs[0].(discovery.StaticConfig)
	require.True(t, ok)
	require.Len(t, staticDiscovery, 1)
	tsets <- map[string][]*targetgroup.Group{"test": staticDiscovery}

	// Wait for the scrape loop to scrape the target.
	require.Eventually(t, func() bool {
		q, err := s.Querier(0, math.MaxInt64)
		require.NoError(t, err)
		seriesS := q.Select(context.Background(), false, nil, labels.MustNewMatcher(labels.MatchEqual, "__name__", "testing_example_native_histogram"))
		countSeries := 0
		for seriesS.Next() {
			countSeries++
		}
		return countSeries > 0
	}, 5*time.Second, 100*time.Millisecond)

	// Check that native histogram schema is as expected.
	q, err := s.Querier(0, math.MaxInt64)
	require.NoError(t, err)
	seriesS := q.Select(context.Background(), false, nil, labels.MustNewMatcher(labels.MatchEqual, "__name__", "testing_example_native_histogram"))
	var histogramSamples []*histogram.Histogram
	for seriesS.Next() {
		series := seriesS.At()
		it := series.Iterator(nil)
		for vt := it.Next(); vt != chunkenc.ValNone; vt = it.Next() {
			if vt != chunkenc.ValHistogram {
				// don't care about other samples
				continue
			}
			_, h := it.AtHistogram(nil)
			histogramSamples = append(histogramSamples, h)
		}
	}
	require.NoError(t, seriesS.Err())
	require.NotEmpty(t, histogramSamples)
	for _, h := range histogramSamples {
		require.Equal(t, expectedSchema, h.Schema)
	}
}

func TestTargetScrapeConfigWithLabels(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testTargetScrapeConfigWithLabels(t, appV2)
	})
}

func testTargetScrapeConfigWithLabels(t *testing.T, appV2 bool) {
	t.Parallel()
	const (
		configTimeout        = 1500 * time.Millisecond
		expectedTimeout      = "1.5"
		expectedTimeoutLabel = "1s500ms"
		secondTimeout        = 500 * time.Millisecond
		secondTimeoutLabel   = "500ms"
		expectedParam        = "value1"
		secondParam          = "value2"
		expectedPath         = "/metric-ok"
		secondPath           = "/metric-nok"
		httpScheme           = "http"
		paramLabel           = "__param_param"
		jobName              = "test"
	)

	createTestServer := func(t *testing.T, done chan struct{}) *url.URL {
		server := httptest.NewServer(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				require.Equal(t, expectedTimeout, r.Header.Get("X-Prometheus-Scrape-Timeout-Seconds"))
				require.Equal(t, expectedParam, r.URL.Query().Get("param"))
				require.Equal(t, expectedPath, r.URL.Path)

				w.Header().Set("Content-Type", `text/plain; version=0.0.4`)
				_, _ = w.Write([]byte("metric_a 1\nmetric_b 2\n"))
			}),
		)
		t.Cleanup(server.Close)
		serverURL, err := url.Parse(server.URL)
		require.NoError(t, err)
		return serverURL
	}

	run := func(t *testing.T, cfg *config.ScrapeConfig, targets []*targetgroup.Group) chan struct{} {
		done := make(chan struct{})
		srvURL := createTestServer(t, done)

		// Update target addresses to use the dynamically created server URL.
		for _, target := range targets {
			for i := range target.Targets {
				target.Targets[i][model.AddressLabel] = model.LabelValue(srvURL.Host)
			}
		}

		sa := selectAppendable(teststorage.NewAppendable(), appV2)
		sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
		require.NoError(t, err)
		t.Cleanup(sp.stop)

		sp.Sync(targets)
		return done
	}

	cases := []struct {
		name    string
		cfg     *config.ScrapeConfig
		targets []*targetgroup.Group
	}{
		{
			name: "Everything in scrape config",
			cfg: &config.ScrapeConfig{
				ScrapeInterval:             model.Duration(2 * time.Second),
				ScrapeTimeout:              model.Duration(configTimeout),
				Params:                     url.Values{"param": []string{expectedParam}},
				JobName:                    jobName,
				Scheme:                     httpScheme,
				MetricsPath:                expectedPath,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
			},
			targets: []*targetgroup.Group{
				{
					Targets: []model.LabelSet{
						{model.AddressLabel: model.LabelValue("")},
					},
				},
			},
		},
		{
			name: "Overridden in target",
			cfg: &config.ScrapeConfig{
				ScrapeInterval:             model.Duration(2 * time.Second),
				ScrapeTimeout:              model.Duration(secondTimeout),
				JobName:                    jobName,
				Scheme:                     httpScheme,
				MetricsPath:                secondPath,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
				Params:                     url.Values{"param": []string{secondParam}},
			},
			targets: []*targetgroup.Group{
				{
					Targets: []model.LabelSet{
						{
							model.AddressLabel:       model.LabelValue(""),
							model.ScrapeTimeoutLabel: expectedTimeoutLabel,
							model.MetricsPathLabel:   expectedPath,
							paramLabel:               expectedParam,
						},
					},
				},
			},
		},
		{
			name: "Overridden in relabel_config",
			cfg: &config.ScrapeConfig{
				ScrapeInterval:             model.Duration(2 * time.Second),
				ScrapeTimeout:              model.Duration(secondTimeout),
				JobName:                    jobName,
				Scheme:                     httpScheme,
				MetricsPath:                secondPath,
				MetricNameValidationScheme: model.UTF8Validation,
				MetricNameEscapingScheme:   model.AllowUTF8,
				Params:                     url.Values{"param": []string{secondParam}},
				RelabelConfigs: []*relabel.Config{
					{
						Action:               relabel.DefaultRelabelConfig.Action,
						Regex:                relabel.DefaultRelabelConfig.Regex,
						SourceLabels:         relabel.DefaultRelabelConfig.SourceLabels,
						TargetLabel:          model.ScrapeTimeoutLabel,
						Replacement:          expectedTimeoutLabel,
						NameValidationScheme: model.UTF8Validation,
					},
					{
						Action:               relabel.DefaultRelabelConfig.Action,
						Regex:                relabel.DefaultRelabelConfig.Regex,
						SourceLabels:         relabel.DefaultRelabelConfig.SourceLabels,
						TargetLabel:          paramLabel,
						Replacement:          expectedParam,
						NameValidationScheme: model.UTF8Validation,
					},
					{
						Action:               relabel.DefaultRelabelConfig.Action,
						Regex:                relabel.DefaultRelabelConfig.Regex,
						SourceLabels:         relabel.DefaultRelabelConfig.SourceLabels,
						TargetLabel:          model.MetricsPathLabel,
						Replacement:          expectedPath,
						NameValidationScheme: model.UTF8Validation,
					},
				},
			},
			targets: []*targetgroup.Group{
				{
					Targets: []model.LabelSet{
						{
							model.AddressLabel:       model.LabelValue(""),
							model.ScrapeTimeoutLabel: secondTimeoutLabel,
							model.MetricsPathLabel:   secondPath,
							paramLabel:               secondParam,
						},
					},
				},
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			select {
			case <-run(t, c.cfg, c.targets):
			case <-time.After(10 * time.Second):
				t.Fatal("timeout after 10 seconds")
			}
		})
	}
}

func newScrapableServer(scrapeText string) (s *httptest.Server, scrapedTwice chan bool) {
	var scrapes int
	scrapedTwice = make(chan bool)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, scrapeText)
		scrapes++
		if scrapes == 2 {
			close(scrapedTwice)
		}
	})), scrapedTwice
}

// Regression test for the panic fixed in https://github.com/prometheus/prometheus/pull/15523.
func TestScrapePoolScrapeAfterReload(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapePoolScrapeAfterReload(t, appV2)
	})
}

func testScrapePoolScrapeAfterReload(t *testing.T, appV2 bool) {
	h := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte{0x42, 0x42})
		},
	))
	t.Cleanup(h.Close)

	cfg := &config.ScrapeConfig{
		BodySizeLimit:              1,
		JobName:                    "test",
		Scheme:                     "http",
		ScrapeInterval:             model.Duration(100 * time.Millisecond),
		ScrapeTimeout:              model.Duration(100 * time.Millisecond),
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
		EnableCompression:          false,
		ServiceDiscoveryConfigs: discovery.Configs{
			&discovery.StaticConfig{
				{
					Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(h.URL)}},
				},
			},
		},
	}

	sa := selectAppendable(teststorage.NewAppendable(), appV2)
	p, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	require.NoError(t, err)
	t.Cleanup(p.stop)

	p.Sync([]*targetgroup.Group{
		{
			Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(strings.TrimPrefix(h.URL, "http://"))}},
			Source:  "test",
		},
	})

	require.NoError(t, p.reload(cfg))

	<-time.After(1 * time.Second)
}

// Regression test against https://github.com/prometheus/prometheus/issues/16160.
// The first scrape fails with a parsing error, but the second should
// succeed and cause `metric_1=11` to appear in the appender.
func TestScrapeAppendWithParseError(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeAppendWithParseError(t, appV2)
	})
}

func testScrapeAppendWithParseError(t *testing.T, appV2 bool) {
	const (
		scrape1 = `metric_a 1
`
		scrape2 = `metric_a 11
# EOF`
	)

	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))
	now := time.Now()

	app := sl.appender()
	_, _, _, err := app.append([]byte(scrape1), "application/openmetrics-text", now)
	require.Error(t, err)
	require.NoError(t, app.Rollback())

	app = sl.appender()
	_, _, _, err = app.append(nil, "application/openmetrics-text", now)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Empty(t, appTest.ResultSamples())

	app = sl.appender()
	_, _, _, err = app.append([]byte(scrape2), "application/openmetrics-text", now.Add(15*time.Second))
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now.Add(15 * time.Second)),
			V: 11,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

// This test covers a case where there's a target with sample_limit set and some samples
// changes between scrapes.
func TestScrapeLoopAppendSampleLimitWithDisappearingSeries(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendSampleLimitWithDisappearingSeries(t, appV2)
	})
}

func testScrapeLoopAppendSampleLimitWithDisappearingSeries(t *testing.T, appV2 bool) {
	const sampleLimit = 4

	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.sampleLimit = sampleLimit
	})

	now := time.Now()
	app := sl.appender()
	samplesScraped, samplesAfterRelabel, createdSeries, err := app.append(
		// Start with 3 samples, all accepted.
		[]byte("metric_a 1\nmetric_b 1\nmetric_c 1\n"),
		"text/plain",
		now,
	)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 3, samplesScraped)      // All on scrape.
	require.Equal(t, 3, samplesAfterRelabel) // This is series after relabeling.
	require.Equal(t, 3, createdSeries)       // Newly added to TSDB.
	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_b"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_c"),
			T: timestamp.FromTime(now),
			V: 1,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", app)

	now = now.Add(time.Minute)
	app = sl.appender()
	samplesScraped, samplesAfterRelabel, createdSeries, err = app.append(
		// Start exporting 3 more samples, so we're over the limit now.
		[]byte("metric_a 1\nmetric_b 1\nmetric_c 1\nmetric_d 1\nmetric_e 1\nmetric_f 1\n"),
		"text/plain",
		now,
	)
	require.ErrorIs(t, err, errSampleLimit)
	require.NoError(t, app.Rollback())
	require.Equal(t, 6, samplesScraped)
	require.Equal(t, 6, samplesAfterRelabel)
	require.Equal(t, 1, createdSeries) // We've added one series before hitting the limit.
	testutil.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", app)
	sl.cache.iterDone(false)

	now = now.Add(time.Minute)
	app = sl.appender()
	samplesScraped, samplesAfterRelabel, createdSeries, err = app.append(
		// Remove all samples except first 2.
		[]byte("metric_a 1\nmetric_b 1\n"),
		"text/plain",
		now,
	)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 2, samplesScraped)
	require.Equal(t, 2, samplesAfterRelabel)
	require.Equal(t, 0, createdSeries)
	// This is where important things happen. We should now see:
	// - Appends for samples from metric_a & metric_b.
	// - Append with stale markers for metric_c - this series was added during first scrape but disappeared during last scrape.
	// - Append with stale marker for metric_d - this series was added during second scrape before we hit the sample_limit.
	// We should NOT see:
	// - Appends with stale markers for metric_e & metric_f - both over the limit during second scrape, and so they never made it into TSDB.
	want = append(want, []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_b"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_c"),
			T: timestamp.FromTime(now),
			V: math.Float64frombits(value.StaleNaN),
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_d"),
			T: timestamp.FromTime(now),
			V: math.Float64frombits(value.StaleNaN),
		},
	}...)
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", appTest)
}

// This test covers a case where there's a target with sample_limit set and each scrape sees a completely
// different set of samples.
func TestScrapeLoopAppendSampleLimitReplaceAllSamples(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopAppendSampleLimitReplaceAllSamples(t, appV2)
	})
}

func testScrapeLoopAppendSampleLimitReplaceAllSamples(t *testing.T, appV2 bool) {
	const sampleLimit = 4

	appTest := teststorage.NewAppendable()
	sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
		sl.sampleLimit = sampleLimit
	})

	now := time.Now()
	app := sl.appender()
	samplesScraped, samplesAfterRelabel, createdSeries, err := app.append(
		// Start with 4 samples, all accepted.
		[]byte("metric_a 1\nmetric_b 1\nmetric_c 1\nmetric_d 1\n"),
		"text/plain",
		now,
	)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 4, samplesScraped)      // All on scrape.
	require.Equal(t, 4, samplesAfterRelabel) // This is series after relabeling.
	require.Equal(t, 4, createdSeries)       // Newly added to TSDB.
	want := []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_b"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_c"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_d"),
			T: timestamp.FromTime(now),
			V: 1,
		},
	}
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", app)

	now = now.Add(time.Minute)
	app = sl.appender()
	samplesScraped, samplesAfterRelabel, createdSeries, err = app.append(
		// Replace all samples with new time series.
		[]byte("metric_e 1\nmetric_f 1\nmetric_g 1\nmetric_h 1\n"),
		"text/plain",
		now,
	)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
	require.Equal(t, 4, samplesScraped)
	require.Equal(t, 4, samplesAfterRelabel)
	require.Equal(t, 4, createdSeries)
	// We replaced all samples from first scrape with new set of samples.
	// We expected to see:
	// - 4 appends for new samples.
	// - 4 appends with staleness markers for old samples.
	want = append(want, []sample{
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_e"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_f"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_g"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_h"),
			T: timestamp.FromTime(now),
			V: 1,
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_a"),
			T: timestamp.FromTime(now),
			V: math.Float64frombits(value.StaleNaN),
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_b"),
			T: timestamp.FromTime(now),
			V: math.Float64frombits(value.StaleNaN),
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_c"),
			T: timestamp.FromTime(now),
			V: math.Float64frombits(value.StaleNaN),
		},
		{
			L: labels.FromStrings(model.MetricNameLabel, "metric_d"),
			T: timestamp.FromTime(now),
			V: math.Float64frombits(value.StaleNaN),
		},
	}...)
	teststorage.RequireEqual(t, want, appTest.ResultSamples(), "Appended samples not as expected:\n%s", app)
}

func TestScrapeLoopDisableStalenessMarkerInjection(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testScrapeLoopDisableStalenessMarkerInjection(t, appV2)
	})
}

func testScrapeLoopDisableStalenessMarkerInjection(t *testing.T, appV2 bool) {
	loopDone := atomic.NewBool(false)

	appTest := teststorage.NewAppendable()
	sl, scraper := newTestScrapeLoop(t, withAppendable(appTest, appV2))
	scraper.scrapeFunc = func(ctx context.Context, w io.Writer) error {
		if _, err := w.Write([]byte("metric_a 42\n")); err != nil {
			return err
		}
		return ctx.Err()
	}

	// Start the scrape loop.
	go func() {
		sl.run(nil)
		loopDone.Store(true)
	}()

	// Wait for some samples to be appended.
	require.Eventually(t, func() bool {
		return len(appTest.ResultSamples()) > 2
	}, 5*time.Second, 100*time.Millisecond, "Scrape loop didn't append any samples.")

	// Disable end of run staleness markers and stop the loop.
	sl.disableEndOfRunStalenessMarkers()
	sl.stop()
	require.Eventually(t, func() bool {
		return loopDone.Load()
	}, 5*time.Second, 100*time.Millisecond, "Scrape loop didn't stop.")

	// No stale markers should be appended, since they were disabled.
	for _, s := range appTest.ResultSamples() {
		if value.IsStaleNaN(s.V) {
			t.Fatalf("Got stale NaN samples while end of run staleness is disabled: %x", math.Float64bits(s.V))
		}
	}
}

// Recommended CLI invocation:
/*
	export bench=restartLoops && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapePoolRestartLoops' \
		-benchtime 5s -count 6 -cpu 2 -timeout 999m \
		| tee ${bench}.txt
*/
func BenchmarkScrapePoolRestartLoops(b *testing.B) {
	sp, err := newScrapePool(
		&config.ScrapeConfig{
			MetricNameValidationScheme: model.UTF8Validation,
			ScrapeInterval:             model.Duration(1 * time.Hour),
			ScrapeTimeout:              model.Duration(1 * time.Hour),
		},
		nil,
		nil,
		0,
		nil,
		nil,
		&Options{},
		newTestScrapeMetrics(b),
	)
	require.NoError(b, err)
	b.Cleanup(sp.stop)

	for i := range 1000 {
		sp.activeTargets[uint64(i)] = &Target{scrapeConfig: &config.ScrapeConfig{}}
		sp.loops[uint64(i)] = noopLoop() // First restart will supplement those with proper scrapeLoops.
	}
	sp.restartLoops(true)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sp.restartLoops(true)
	}
}

func TestNewScrapeLoopJSONLoggerTarget(t *testing.T) {
	const (
		targetAddress = "test.invalid:80"
		wantTarget    = "http://test.invalid:80/metrics"
	)

	var output bytes.Buffer
	format := promslog.NewFormat()
	require.NoError(t, format.Set("json"))

	sp := newTestScrapePool(t, nil, false, nil)
	sp.logger = promslog.New(&promslog.Config{
		Format: format,
		Writer: &output,
	})
	target := newTestTarget(targetAddress, 0, labels.EmptyLabels())

	sl := newScrapeLoop(scrapeLoopOptions{
		target: target,
		cache:  newScrapeCache(sp.metrics),
		sp:     sp,
	})
	t.Cleanup(sl.cancel)

	sl.l.Warn("test message")

	var entry struct {
		Target string `json:"target"`
	}
	require.NoError(t, json.Unmarshal(output.Bytes(), &entry))
	require.Equal(t, wantTarget, entry.Target)
}

// TestNewScrapeLoopHonorLabelsWiring verifies that newScrapeLoop correctly wires
// HonorLabels (not HonorTimestamps) to the sampleMutator.
func TestNewScrapeLoopHonorLabelsWiring(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testNewScrapeLoopHonorLabelsWiring(t, appV2)
	})
}

func testNewScrapeLoopHonorLabelsWiring(t *testing.T, appV2 bool) {
	// Scraped metric has label "lbl" with value "scraped".
	// Discovery target has label "lbl" with value "discovery".
	// With honor_labels=true, the scraped value should win.
	// With honor_labels=false, the discovery value should win and scraped moves to exported_lbl.
	testCases := []struct {
		name           string
		honorLabels    bool
		expectedLbl    string
		expectedExpLbl string // exported_lbl value, empty if not expected
	}{
		{
			name:        "honor_labels=true",
			honorLabels: true,
			expectedLbl: "scraped",
		},
		{
			name:           "honor_labels=false",
			honorLabels:    false,
			expectedLbl:    "discovery",
			expectedExpLbl: "scraped",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ts, scrapedTwice := newScrapableServer(`metric{lbl="scraped"} 1`)
			defer ts.Close()

			testURL, err := url.Parse(ts.URL)
			require.NoError(t, err)

			s := teststorage.New(t)

			cfg := &config.ScrapeConfig{
				JobName:                    "test",
				Scheme:                     "http",
				HonorLabels:                tc.honorLabels,
				HonorTimestamps:            !tc.honorLabels, // Opposite of HonorLabels to catch wiring bugs
				ScrapeInterval:             model.Duration(1 * time.Second),
				ScrapeTimeout:              model.Duration(100 * time.Millisecond),
				MetricNameValidationScheme: model.UTF8Validation,
			}

			sa := selectAppendable(s, appV2)
			sp, err := newScrapePool(cfg, sa.V1(), sa.V2(), 0, nil, nil, &Options{skipJitterOffsetting: true}, newTestScrapeMetrics(t))
			require.NoError(t, err)
			defer sp.stop()

			// Sync with a target that has a conflicting label.
			sp.Sync([]*targetgroup.Group{{
				Targets: []model.LabelSet{{
					model.AddressLabel: model.LabelValue(testURL.Host),
					"lbl":              "discovery",
				}},
			}})
			require.Len(t, sp.ActiveTargets(), 1)

			// Wait for scrape to complete.
			select {
			case <-time.After(5 * time.Second):
				t.Fatal("scrape did not complete in time")
			case <-scrapedTwice:
			}

			// Query the storage to verify label values.
			q, err := s.Querier(time.Time{}.UnixNano(), time.Now().UnixNano())
			require.NoError(t, err)
			defer q.Close()

			series := q.Select(t.Context(), false, nil, labels.MustNewMatcher(labels.MatchEqual, "__name__", "metric"))
			require.True(t, series.Next(), "metric series not found")
			require.Equal(t, tc.expectedLbl, series.At().Labels().Get("lbl"))
			require.Equal(t, tc.expectedExpLbl, series.At().Labels().Get("exported_lbl"))
		})
	}
}

func TestDropsSeriesFromMetricRelabeling(t *testing.T) {
	foreachAppendable(t, func(t *testing.T, appV2 bool) {
		testDropsSeriesFromMetricRelabeling(t, appV2)
	})
}

func testDropsSeriesFromMetricRelabeling(t *testing.T, appV2 bool) {
	target := &Target{}
	relabelConfig := []*relabel.Config{
		{
			SourceLabels:         model.LabelNames{"__name__"},
			Regex:                relabel.MustNewRegexp("test_metric.*$"),
			Action:               relabel.Keep,
			NameValidationScheme: model.UTF8Validation,
		},
		{
			SourceLabels:         model.LabelNames{"__name__"},
			Regex:                relabel.MustNewRegexp("test_metric_2$"),
			Action:               relabel.Drop,
			NameValidationScheme: model.UTF8Validation,
		},
	}
	sl, _ := newTestScrapeLoop(t, withAppendable(teststorage.NewAppendable(), appV2), func(sl *scrapeLoop) {
		sl.sampleMutator = func(l labels.Labels) labels.Labels {
			return mutateSampleLabels(l, target, true, relabelConfig)
		}
	})

	app := sl.appender()
	total, added, seriesAdded, err := app.append([]byte("test_metric_1 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, 1, added)
	require.Equal(t, 1, seriesAdded)

	total, added, seriesAdded, err = app.append([]byte("test_metric_2 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, 0, added)
	require.Equal(t, 0, seriesAdded)

	total, added, seriesAdded, err = app.append([]byte("unwanted_metric 1\n"), "text/plain", time.Time{})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Equal(t, 0, added)
	require.Equal(t, 0, seriesAdded)

	require.NoError(t, app.Commit())
}

// noopFailureLogger is a minimal FailureLogger implementation for testing.
type noopFailureLogger struct{}

func (noopFailureLogger) Enabled(context.Context, slog.Level) bool  { return true }
func (noopFailureLogger) Handle(context.Context, slog.Record) error { return nil }
func (noopFailureLogger) WithAttrs([]slog.Attr) slog.Handler        { return noopFailureLogger{} }
func (noopFailureLogger) WithGroup(string) slog.Handler             { return noopFailureLogger{} }
func (noopFailureLogger) Close() error                              { return nil }

// TestScrapePoolSetScrapeFailureLoggerRace is a regression test for concurrent
// access to scrapeFailureLogger. Both must use targetMtx for synchronization.
func TestScrapePoolSetScrapeFailureLoggerRace(t *testing.T) {
	var (
		app = teststorage.NewAppendable()
		cfg = &config.ScrapeConfig{
			JobName:                    "test",
			ScrapeInterval:             model.Duration(100 * time.Millisecond),
			ScrapeTimeout:              model.Duration(50 * time.Millisecond),
			MetricNameValidationScheme: model.UTF8Validation,
			MetricNameEscapingScheme:   model.AllowUTF8,
		}
		sp, err = newScrapePool(cfg, app, nil, 0, nil, nil, &Options{}, newTestScrapeMetrics(t))
	)
	require.NoError(t, err)
	defer sp.stop()

	// Create a target group with a target.
	tg := &targetgroup.Group{
		Targets: []model.LabelSet{
			{model.AddressLabel: "127.0.0.1:9090"},
		},
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		for range 100 {
			sp.SetScrapeFailureLogger(noopFailureLogger{})
			sp.SetScrapeFailureLogger(nil)
		}
	})

	wg.Go(func() {
		for range 100 {
			sp.Sync([]*targetgroup.Group{tg})
		}
	})

	wg.Wait()
}

func TestScrapeOffsetDistribution(t *testing.T) {
	interval := 5 * time.Second

	synctest.Test(t, func(t *testing.T) {
		startTime := time.Now()

		listener := newPipeListener()

		var mu sync.Mutex
		scrapeTimes := make(map[string][]time.Duration)

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				return
			default:
				mu.Lock()
				target := r.URL.Path
				scrapeTimes[target] = append(scrapeTimes[target], time.Since(startTime))
				mu.Unlock()

				w.Header().Set("Content-Type", "text/plain; version=0.0.4")
				fmt.Fprintln(w, "expected_metric 1")
			}
		})

		srv := httptest.NewUnstartedServer(handler)
		srv.Listener = listener
		srv.Start()
		t.Cleanup(srv.Close)

		app := teststorage.NewAppendable()
		opts := &Options{
			HTTPClientOptions: []config_util.HTTPClientOption{
				config_util.WithDialContextFunc(func(ctx context.Context, _, _ string) (net.Conn, error) {
					srvConn, cliConn := net.Pipe()
					select {
					case listener.conns <- srvConn:
						return cliConn, nil
					case <-listener.closed:
						return nil, net.ErrClosed
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}),
			},
			// setupSynctestManager is unusable here: it also sets skipJitterOffsetting,
			// which zeroes the offsets asserted below.
			fqdn: synctestFQDN,
		}
		scrapeManager, err := NewManager(opts, promslog.NewNopLogger(), nil, app, nil, prometheus.NewRegistry())
		scrapeManager.offsetSeed = 1 // Set a fixed offset seed for deterministic testing.
		require.NoError(t, err)

		var targets []model.LabelSet
		for i := range 5 {
			targets = append(targets, model.LabelSet{
				model.SchemeLabel:      "http",
				model.AddressLabel:     model.LabelValue(fmt.Sprintf("target-%d.local", i)),
				model.MetricsPathLabel: model.LabelValue(fmt.Sprintf("/metrics/%d", i)),
			})
		}

		scrapeManager.updateTsets(map[string][]*targetgroup.Group{
			"test": {{Targets: targets}},
		})

		cfg := &config.Config{
			GlobalConfig: config.GlobalConfig{
				ScrapeInterval:  model.Duration(interval),
				ScrapeTimeout:   model.Duration(interval),
				ScrapeProtocols: []config.ScrapeProtocol{config.PrometheusProto},
			},
			ScrapeConfigs: []*config.ScrapeConfig{{JobName: "test"}},
		}
		cfgText, err := yaml.Marshal(*cfg)
		require.NoError(t, err)
		cfg = loadConfiguration(t, string(cfgText))
		require.NoError(t, scrapeManager.ApplyConfig(cfg))

		scrapeManager.reload()

		numScrapes := 4
		time.Sleep((time.Duration(numScrapes) * interval) + time.Second)
		synctest.Wait()

		scrapeManager.Stop()

		for i := range numScrapes {
			uniqueTimes := make(map[time.Duration]struct{})
			for _, times := range scrapeTimes {
				if i < len(times) {
					uniqueTimes[times[i]] = struct{}{}
				}
			}
			require.Greater(t, len(uniqueTimes), 2, "Expected targets to be scraped at staggered offsets rather than simultaneously at scrape index %d", i)
		}
	})
}

func TestCacheEntrySize(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("size assertion applies to 64-bit platforms")
	}
	if labels.ImplementationName == "stringlabels" {
		require.LessOrEqual(t, unsafe.Sizeof(cacheEntry{}), uintptr(40))
	} else {
		require.LessOrEqual(t, unsafe.Sizeof(cacheEntry{}), 24+unsafe.Sizeof(labels.Labels{}))
	}
}

func TestScrapeLoopStalenessSliceEdgeCases(t *testing.T) {
	t.Run("label_order_change", func(t *testing.T) {
		foreachAppendable(t, func(t *testing.T, appV2 bool) {
			appTest := teststorage.NewAppendable()
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2))

			ts := time.Unix(1700000000, 0)
			scrapeAt := func(step int, body string) {
				app := sl.appender()
				_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
				require.NoError(t, err)
				require.NoError(t, app.Commit())
			}

			// Scrape 0: initial label order.
			scrapeAt(0, "metric_a{a=\"1\",b=\"2\"} 1\nmetric_b{a=\"1\",b=\"2\"} 10\n")
			// Scrape 1: one series changes label order (exercises len(stale) == 1 check against seriesCur).
			scrapeAt(1, "metric_a{b=\"2\",a=\"1\"} 2\nmetric_b{a=\"1\",b=\"2\"} 20\n")
			// Scrape 2: both series flip label order simultaneously (exercises len(stale) > 1 check against seriesCur).
			scrapeAt(2, "metric_a{a=\"1\",b=\"2\"} 3\nmetric_b{b=\"2\",a=\"1\"} 30\n")
			// Scrape 3: empty scrape emits exactly one StaleNaN per series.
			scrapeAt(3, "")

			metricALabels := labels.FromStrings(model.MetricNameLabel, "metric_a", "a", "1", "b", "2")
			metricBLabels := labels.FromStrings(model.MetricNameLabel, "metric_b", "a", "1", "b", "2")
			want := []sample{
				{L: metricALabels, T: timestamp.FromTime(ts), V: 1},
				{L: metricBLabels, T: timestamp.FromTime(ts), V: 10},
				{L: metricALabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: 2},
				{L: metricBLabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: 20},
				{L: metricALabels, T: timestamp.FromTime(ts.Add(2 * time.Minute)), V: 3},
				{L: metricBLabels, T: timestamp.FromTime(ts.Add(2 * time.Minute)), V: 30},
				{L: metricALabels, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
				{L: metricBLabels, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			}
			teststorage.RequireEqual(t, want, appTest.ResultSamples())
		})
	})

	t.Run("duplicate_relabel_to_same_series", func(t *testing.T) {
		foreachAppendable(t, func(t *testing.T, appV2 bool) {
			appTest := teststorage.NewAppendable()
			mergedLabels := labels.FromStrings(model.MetricNameLabel, "metric_merged")
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					switch l.Get(model.MetricNameLabel) {
					case "metric_x", "metric_y":
						return mergedLabels
					default:
						return l
					}
				}
			})

			ts := time.Unix(1700000000, 0)
			scrapeAt := func(step int, body string) {
				app := sl.appender()
				_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
				require.NoError(t, err)
				require.NoError(t, app.Commit())
			}

			// Scrape 0: both raw metrics relabel to metric_merged and share one SeriesRef.
			scrapeAt(0, "metric_x 1\nmetric_y 1\n")
			// Scrape 1: metric_x disappears while metric_y remains; must NOT emit StaleNaN.
			scrapeAt(1, "metric_y 2\n")
			// Scrape 2: both raw metrics are exposed again.
			scrapeAt(2, "metric_x 3\nmetric_y 3\n")
			// Scrape 3: both raw metrics disappear; must emit only ONE StaleNaN for metric_merged.
			scrapeAt(3, "")

			want := []sample{
				{L: mergedLabels, T: timestamp.FromTime(ts), V: 1},
				{L: mergedLabels, T: timestamp.FromTime(ts), V: 1},
				{L: mergedLabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: 2},
				{L: mergedLabels, T: timestamp.FromTime(ts.Add(2 * time.Minute)), V: 3},
				{L: mergedLabels, T: timestamp.FromTime(ts.Add(2 * time.Minute)), V: 3},
				{L: mergedLabels, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			}
			teststorage.RequireEqual(t, want, appTest.ResultSamples())
		})
	})

	t.Run("mrc_drop_previously_scraped_series", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		target := NewTarget(
			labels.FromStrings("instance", "localhost:9090", "job", "test"),
			&config.ScrapeConfig{},
			nil,
			nil,
		)
		rc := []*relabel.Config{
			{
				SourceLabels:         model.LabelNames{"__type__"},
				Separator:            ";",
				Regex:                relabel.MustNewRegexp("gauge"),
				Replacement:          "$1",
				Action:               relabel.Drop,
				NameValidationScheme: model.UTF8Validation,
			},
		}
		sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
			sl.enableTypeAndUnitLabels = true
			sl.mrc = rc
			sl.sampleMutator = func(l labels.Labels) labels.Labels {
				return mutateSampleLabels(l, target, false, rc)
			}
		})

		ts := time.Unix(1700000000, 0)
		scrapeAt := func(step int, body string) {
			app := sl.appender()
			_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
			require.NoError(t, err)
			require.NoError(t, app.Commit())
		}

		// Scrape 0: metric_a has counter type and is scraped and cached.
		scrapeAt(0, "# TYPE metric_a counter\nmetric_a 1\n# TYPE metric_keep counter\nmetric_keep 10\n")
		// Scrape 1: metric_a changes to gauge and is dropped by MRC (calling deleteSeries); must emit StaleNaN once.
		scrapeAt(1, "# TYPE metric_a gauge\nmetric_a 2\n# TYPE metric_keep counter\nmetric_keep 20\n")
		// Scrape 2: metric_a remains dropped; must NOT emit a second StaleNaN.
		scrapeAt(2, "# TYPE metric_a gauge\nmetric_a 3\n# TYPE metric_keep counter\nmetric_keep 30\n")

		metricALabels := labels.FromStrings(model.MetricNameLabel, "metric_a", "__type__", "counter", "instance", "localhost:9090", "job", "test")
		metricKeepLabels := labels.FromStrings(model.MetricNameLabel, "metric_keep", "__type__", "counter", "instance", "localhost:9090", "job", "test")
		counterMeta := metadata.Metadata{Type: model.MetricTypeCounter}
		want := []sample{
			{MF: "metric_a", L: metricALabels, M: counterMeta, T: timestamp.FromTime(ts), V: 1},
			{MF: "metric_keep", L: metricKeepLabels, M: counterMeta, T: timestamp.FromTime(ts), V: 10},
			{MF: "metric_keep", L: metricKeepLabels, M: counterMeta, T: timestamp.FromTime(ts.Add(time.Minute)), V: 20},
			{L: metricALabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			{MF: "metric_keep", L: metricKeepLabels, M: counterMeta, T: timestamp.FromTime(ts.Add(2 * time.Minute)), V: 30},
		}
		teststorage.RequireEqual(t, want, appTest.ResultSamples())
	})

	t.Run("mrc_relabel_label_change_same_hash", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		target := NewTarget(
			labels.FromStrings("instance", "localhost:9090", "job", "test"),
			&config.ScrapeConfig{},
			nil,
			nil,
		)
		rc := []*relabel.Config{
			{
				SourceLabels:         model.LabelNames{"__type__"},
				Separator:            ";",
				Regex:                relabel.MustNewRegexp("(.*)"),
				TargetLabel:          "kind",
				Replacement:          "$1",
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
		}
		sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
			sl.enableTypeAndUnitLabels = true
			sl.mrc = rc
			sl.sampleMutator = func(l labels.Labels) labels.Labels {
				return mutateSampleLabels(l, target, false, rc)
			}
		})

		ts := time.Unix(1700000000, 0)
		scrapeAt := func(step int, body string) {
			app := sl.appender()
			_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
			require.NoError(t, err)
			require.NoError(t, app.Commit())
		}

		// Scrape 0: metric_a is counter (kind="counter").
		scrapeAt(0, "# TYPE metric_a counter\nmetric_a 1\n")
		// Scrape 1: same raw metric bytes "metric_a" now have type gauge (kind="gauge"),
		// calling deleteSeries + addRef on the same metHash. Must mark counter series stale.
		scrapeAt(1, "# TYPE metric_a gauge\nmetric_a 2\n")
		// Scrape 2: steady state with gauge; must NOT emit any StaleNaN.
		scrapeAt(2, "# TYPE metric_a gauge\nmetric_a 3\n")
		// Scrape 3: metric_a disappears; must mark the gauge series stale.
		scrapeAt(3, "")

		counterLabels := labels.FromStrings(model.MetricNameLabel, "metric_a", "__type__", "counter", "instance", "localhost:9090", "job", "test", "kind", "counter")
		gaugeLabels := labels.FromStrings(model.MetricNameLabel, "metric_a", "__type__", "gauge", "instance", "localhost:9090", "job", "test", "kind", "gauge")
		counterMeta := metadata.Metadata{Type: model.MetricTypeCounter}
		gaugeMeta := metadata.Metadata{Type: model.MetricTypeGauge}
		want := []sample{
			{MF: "metric_a", L: counterLabels, M: counterMeta, T: timestamp.FromTime(ts), V: 1},
			{MF: "metric_a", L: gaugeLabels, M: gaugeMeta, T: timestamp.FromTime(ts.Add(time.Minute)), V: 2},
			{L: counterLabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			{MF: "metric_a", L: gaugeLabels, M: gaugeMeta, T: timestamp.FromTime(ts.Add(2 * time.Minute)), V: 3},
			{L: gaugeLabels, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
		}
		teststorage.RequireEqual(t, want, appTest.ResultSamples())
	})

	t.Run("same_scrape_metadata_drop_and_change", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		target := NewTarget(
			labels.FromStrings("instance", "localhost:9090", "job", "test"),
			&config.ScrapeConfig{},
			nil,
			nil,
		)
		rc := []*relabel.Config{
			{
				SourceLabels:         model.LabelNames{"__type__"},
				Separator:            ";",
				Regex:                relabel.MustNewRegexp("summary"),
				Replacement:          "$1",
				Action:               relabel.Drop,
				NameValidationScheme: model.UTF8Validation,
			},
			{
				SourceLabels:         model.LabelNames{"__type__"},
				Separator:            ";",
				Regex:                relabel.MustNewRegexp("(.*)"),
				TargetLabel:          "kind",
				Replacement:          "$1",
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
		}
		sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
			sl.enableTypeAndUnitLabels = true
			sl.honorTimestamps = true
			sl.trackTimestampsStaleness = true
			sl.mrc = rc
			sl.sampleMutator = func(l labels.Labels) labels.Labels {
				return mutateSampleLabels(l, target, false, rc)
			}
		})

		ts := time.Unix(1700000000, 0)
		scrapeAt := func(step int, body string) {
			app := sl.appender()
			_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
			require.NoError(t, err)
			require.NoError(t, app.Commit())
		}

		// Scrape 0: metric_a changes from counter to gauge in the same scrape (triggers deleteSeries with
		// alreadyScraped=true, populating extraCur with counter while c.series holds gauge).
		scrapeAt(0, "# TYPE metric_a counter\nmetric_a 1 1700000000000\n# TYPE metric_a gauge\nmetric_a 2 1700000001000\n")
		// Scrape 1: metric_a exposes only counter (gauge must become stale; extraPrev counter stays alive).
		scrapeAt(1, "# TYPE metric_a counter\nmetric_a 3 1700000060000\n")
		// Scrape 2: metric_a changes from counter to gauge again, then metric_b is added and dropped in the same scrape.
		scrapeAt(2, "# TYPE metric_a counter\nmetric_a 4 1700000120000\n# TYPE metric_a gauge\nmetric_a 5 1700000121000\n# TYPE metric_b counter\nmetric_b 10 1700000120000\n# TYPE metric_b summary\nmetric_b 11 1700000121000\n")
		// Scrape 3: empty scrape must emit StaleNaN for counter metric_a, gauge metric_a, and counter metric_b.
		scrapeAt(3, "")

		counterA := labels.FromStrings(model.MetricNameLabel, "metric_a", "__type__", "counter", "instance", "localhost:9090", "job", "test", "kind", "counter")
		gaugeA := labels.FromStrings(model.MetricNameLabel, "metric_a", "__type__", "gauge", "instance", "localhost:9090", "job", "test", "kind", "gauge")
		counterB := labels.FromStrings(model.MetricNameLabel, "metric_b", "__type__", "counter", "instance", "localhost:9090", "job", "test", "kind", "counter")
		counterMeta := metadata.Metadata{Type: model.MetricTypeCounter}
		gaugeMeta := metadata.Metadata{Type: model.MetricTypeGauge}
		want := []sample{
			{MF: "metric_a", L: counterA, M: counterMeta, T: 1700000000000, V: 1},
			{MF: "metric_a", L: gaugeA, M: gaugeMeta, T: 1700000001000, V: 2},
			{MF: "metric_a", L: counterA, M: counterMeta, T: 1700000060000, V: 3},
			{L: gaugeA, T: timestamp.FromTime(ts.Add(time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			{MF: "metric_a", L: counterA, M: counterMeta, T: 1700000120000, V: 4},
			{MF: "metric_a", L: gaugeA, M: gaugeMeta, T: 1700000121000, V: 5},
			{MF: "metric_b", L: counterB, M: counterMeta, T: 1700000120000, V: 10},
			{L: counterA, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			{L: gaugeA, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			{L: counterB, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
		}
		teststorage.RequireEqual(t, want, appTest.ResultSamples())
	})

	t.Run("same_scrape_change_to_explicit_timestamp", func(t *testing.T) {
		appTest := teststorage.NewAppendable()
		target := NewTarget(
			labels.FromStrings("instance", "localhost:9090", "job", "test"),
			&config.ScrapeConfig{},
			nil,
			nil,
		)
		rc := []*relabel.Config{
			{
				SourceLabels:         model.LabelNames{"__type__"},
				Separator:            ";",
				Regex:                relabel.MustNewRegexp("(.*)"),
				TargetLabel:          "kind",
				Replacement:          "$1",
				Action:               relabel.Replace,
				NameValidationScheme: model.UTF8Validation,
			},
		}
		sl, _ := newTestScrapeLoop(t, withAppendable(appTest, true), func(sl *scrapeLoop) {
			sl.enableTypeAndUnitLabels = true
			sl.honorTimestamps = true
			sl.mrc = rc
			sl.sampleMutator = func(l labels.Labels) labels.Labels {
				return mutateSampleLabels(l, target, false, rc)
			}
		})

		ts := time.Unix(1700000000, 0)
		scrapeAt := func(step int, body string) {
			app := sl.appender()
			_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
			require.NoError(t, err)
			require.NoError(t, app.Commit())
		}

		// Scrape 0: metric_a is a counter without timestamp.
		scrapeAt(0, "# TYPE metric_a counter\nmetric_a 1\n")
		// Scrape 1: the counter is followed by a gauge with an explicit timestamp under the
		// same raw metric, replacing the tracked cache entry with an untracked one.
		scrapeAt(1, "# TYPE metric_a counter\nmetric_a 2\n# TYPE metric_a gauge\nmetric_a 3 1700000061000\n")
		// Scrape 2: only the counter must be marked stale, not the gauge with explicit timestamps.
		scrapeAt(2, "")
		// Scrape 3: metric_a is a counter again.
		scrapeAt(3, "# TYPE metric_a counter\nmetric_a 4\n")
		// Scrape 4: a gauge without timestamp replaces the counter, then a counter with an
		// explicit timestamp replaces the gauge. The counter must be marked stale in this scrape.
		scrapeAt(4, "# TYPE metric_a gauge\nmetric_a 5\n# TYPE metric_a counter\nmetric_a 6 1700000241000\n")
		// Scrape 5: only the gauge must be marked stale.
		scrapeAt(5, "")

		counterA := labels.FromStrings(model.MetricNameLabel, "metric_a", "__type__", "counter", "instance", "localhost:9090", "job", "test", "kind", "counter")
		gaugeA := labels.FromStrings(model.MetricNameLabel, "metric_a", "__type__", "gauge", "instance", "localhost:9090", "job", "test", "kind", "gauge")
		counterMeta := metadata.Metadata{Type: model.MetricTypeCounter}
		gaugeMeta := metadata.Metadata{Type: model.MetricTypeGauge}
		want := []sample{
			{MF: "metric_a", L: counterA, M: counterMeta, T: timestamp.FromTime(ts), V: 1},
			{MF: "metric_a", L: counterA, M: counterMeta, T: timestamp.FromTime(ts.Add(time.Minute)), V: 2},
			{MF: "metric_a", L: gaugeA, M: gaugeMeta, T: 1700000061000, V: 3},
			{L: counterA, T: timestamp.FromTime(ts.Add(2 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			{MF: "metric_a", L: counterA, M: counterMeta, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: 4},
			{MF: "metric_a", L: gaugeA, M: gaugeMeta, T: timestamp.FromTime(ts.Add(4 * time.Minute)), V: 5},
			{MF: "metric_a", L: counterA, M: counterMeta, T: 1700000241000, V: 6},
			{L: counterA, T: timestamp.FromTime(ts.Add(4 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			{L: gaugeA, T: timestamp.FromTime(ts.Add(5 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
		}
		teststorage.RequireEqual(t, want, appTest.ResultSamples())
	})

	t.Run("partial_survival_with_duplicate_live_ref", func(t *testing.T) {
		foreachAppendable(t, func(t *testing.T, appV2 bool) {
			appTest := teststorage.NewAppendable()
			mergedLabels := labels.FromStrings(model.MetricNameLabel, "metric_merged")
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
				sl.sampleMutator = func(l labels.Labels) labels.Labels {
					switch l.Get(model.MetricNameLabel) {
					case "metric_x", "metric_y", "metric_z":
						return mergedLabels
					default:
						return l
					}
				}
			})

			ts := time.Unix(1700000000, 0)
			scrapeAt := func(step int, body string) {
				app := sl.appender()
				_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
				require.NoError(t, err)
				require.NoError(t, app.Commit())
			}

			// Scrape 0: metric_x (merged) and metric_gone are scraped.
			scrapeAt(0, "metric_x 1\nmetric_gone 10\n")
			// Scrape 1: both cached hashes disappear while metric_y and metric_z both relabel to
			// metric_merged (two live hashes sharing the same SeriesRef); only metric_gone is stale.
			scrapeAt(1, "metric_y 2\nmetric_z 2\n")

			goneLabels := labels.FromStrings(model.MetricNameLabel, "metric_gone")
			want := []sample{
				{L: mergedLabels, T: timestamp.FromTime(ts), V: 1},
				{L: goneLabels, T: timestamp.FromTime(ts), V: 10},
				{L: mergedLabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: 2},
				{L: mergedLabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: 2},
				{L: goneLabels, T: timestamp.FromTime(ts.Add(time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			}
			teststorage.RequireEqual(t, want, appTest.ResultSamples())
		})
	})

	t.Run("non_adjacent_duplicate_timestamps", func(t *testing.T) {
		foreachAppendable(t, func(t *testing.T, appV2 bool) {
			appTest := teststorage.NewAppendable()
			sl, _ := newTestScrapeLoop(t, withAppendable(appTest, appV2), func(sl *scrapeLoop) {
				sl.honorTimestamps = true
				sl.trackTimestampsStaleness = true
			})

			ts := time.Unix(1700000000, 0)
			scrapeAt := func(step int, body string) {
				app := sl.appender()
				_, _, _, err := app.append([]byte(body), "text/plain", ts.Add(time.Duration(step)*time.Minute))
				require.NoError(t, err)
				require.NoError(t, app.Commit())
			}

			// Scrape 0: non-adjacent duplicate metric_a appends [hA, hB, hA] into seriesCur.
			scrapeAt(0, "metric_a 1 1700000000000\nmetric_b 1 1700000000000\nmetric_a 2 1700000001000\n")
			// Scrape 1: both still exposed once; extra hA in seriesPrev must NOT emit StaleNaN.
			scrapeAt(1, "metric_a 3 1700000060000\nmetric_b 2 1700000060000\n")
			// Scrape 2: repeat non-adjacent duplicate [hA, hB, hA].
			scrapeAt(2, "metric_a 4 1700000120000\nmetric_b 3 1700000120000\nmetric_a 5 1700000121000\n")
			// Scrape 3: metric_a disappears; duplicate hA must emit only ONE StaleNaN.
			scrapeAt(3, "metric_b 4 1700000180000\n")

			lA := labels.FromStrings(model.MetricNameLabel, "metric_a")
			lB := labels.FromStrings(model.MetricNameLabel, "metric_b")
			want := []sample{
				{L: lA, T: 1700000000000, V: 1},
				{L: lB, T: 1700000000000, V: 1},
				{L: lA, T: 1700000001000, V: 2},
				{L: lA, T: 1700000060000, V: 3},
				{L: lB, T: 1700000060000, V: 2},
				{L: lA, T: 1700000120000, V: 4},
				{L: lB, T: 1700000120000, V: 3},
				{L: lA, T: 1700000121000, V: 5},
				{L: lB, T: 1700000180000, V: 4},
				{L: lA, T: timestamp.FromTime(ts.Add(3 * time.Minute)), V: math.Float64frombits(value.StaleNaN)},
			}
			teststorage.RequireEqual(t, want, appTest.ResultSamples())
		})
	})

	t.Run("shared_lset_ref_rotation", func(t *testing.T) {
		c := newScrapeCache(newTestScrapeMetrics(t))

		lMerged := labels.FromStrings(model.MetricNameLabel, "metric_merged")
		hX := xxhash.Sum64String("metric_x")
		hY := xxhash.Sum64String("metric_y")
		ceX := c.addRef(hX, 10, lMerged, nil)
		ceY := c.addRef(hY, 10, lMerged, nil)

		// Scrape 0: both aliases share ref 10.
		c.trackStaleness(hX)
		c.trackStaleness(hY)
		c.iterDone(false)

		// Scrape 1: metric_x disappears while metric_y rotates from ref 10 to 20; must NOT be stale.
		c.updateRef(hY, &ceY, 20)
		c.trackStaleness(hY)
		c.forEachStale(func(ref storage.SeriesRef, lset labels.Labels) bool {
			t.Fatalf("unexpected stale series %d (%s) after shared-lset ref rotation", ref, lset)
			return false
		})
		c.iterDone(false)

		// Scrape 2: both aliases tracked again (hX still on 10, hY on 20).
		c.trackStaleness(hX)
		c.trackStaleness(hY)
		c.iterDone(false)

		// Scrape 3: hX rotates 10 -> 20 while untracked and hY disappears; must emit only ONE StaleNaN on ref 20.
		c.updateRef(hX, &ceX, 20)
		var staleRefs []storage.SeriesRef
		c.forEachStale(func(ref storage.SeriesRef, lset labels.Labels) bool {
			require.True(t, labels.Equal(lMerged, lset))
			staleRefs = append(staleRefs, ref)
			return true
		})
		require.Equal(t, []storage.SeriesRef{20}, staleRefs)
	})
}

func TestScrapeCacheStalenessSliceLifecycle(t *testing.T) {
	c := newScrapeCache(newTestScrapeMetrics(t))

	// Use spikeSize > hashMapThreshold (2048) plus tail entries so both mid-loop
	// curSet switches and tail appends into curSet are exercised.
	const (
		spikeSize = 2100
		tailExtra = 10
	)
	type entry struct {
		met  []byte
		hash uint64
		ce   cacheEntry
	}
	entries := make([]entry, spikeSize+tailExtra)
	for i := range entries {
		id := strconv.Itoa(i)
		met := []byte("m{i=\"" + id + "\"}")
		h := xxhash.Sum64(met)
		lset := labels.FromStrings(model.MetricNameLabel, "m", "i", id)
		ce := c.addRef(h, storage.SeriesRef(i+1), lset, nil)
		entries[i] = entry{met: met, hash: h, ce: ce}
	}

	collectStale := func(cache *scrapeCache) map[storage.SeriesRef]labels.Labels {
		t.Helper()
		got := make(map[storage.SeriesRef]labels.Labels)
		cache.forEachStale(func(ref storage.SeriesRef, lset labels.Labels) bool {
			_, dup := got[ref]
			require.False(t, dup, "duplicate stale emission for ref %d", ref)
			got[ref] = lset
			return true
		})
		return got
	}

	// Run two spike scrapes so both seriesCur and seriesPrev allocate >= spikeSize backing arrays,
	// and verify adjacent duplicate trackStaleness calls in the same iteration are ignored.
	for range 2 {
		for i := range spikeSize {
			c.get(entries[i].met)
			c.trackStaleness(entries[i].hash)
		}
		c.trackStaleness(entries[spikeSize-1].hash)
		require.Len(t, c.seriesCur, spikeSize)
		c.iterDone(true)
	}
	require.GreaterOrEqual(t, cap(c.seriesPrev), spikeSize)

	// Pure tail additions (len(seriesPrev) < len(seriesCur) with matching prefix) must emit 0 stale.
	for i := range spikeSize {
		c.get(entries[i].met)
		c.trackStaleness(entries[i].hash)
	}
	for i := spikeSize; i < spikeSize+tailExtra; i++ {
		entries[i].ce = c.addRef(entries[i].hash, entries[i].ce.ref, entries[i].ce.lset, nil)
		c.trackStaleness(entries[i].hash)
	}
	require.Empty(t, collectStale(c))
	c.iterDone(false)

	// Pure prefix-match shrink ([0..spikeSize+tailExtra-1] -> [0..spikeSize-1]) must emit exact tail entries.
	for i := range spikeSize {
		c.get(entries[i].met)
		c.trackStaleness(entries[i].hash)
	}
	wantTail := make(map[storage.SeriesRef]labels.Labels, tailExtra)
	for i := spikeSize; i < spikeSize+tailExtra; i++ {
		wantTail[entries[i].ce.ref] = entries[i].ce.lset
	}
	require.Equal(t, wantTail, collectStale(c))
	c.iterDone(false)

	// Reversed scrape with churn, tail growth, and a deleted series exercises curSet mid-loop
	// switch, post-switch inserts, tail append into curSet, replacedPrev, and !found swaps.
	c.deleteSeries(entries[5].hash, false)
	for i := spikeSize - 1; i >= 0; i-- {
		if i == 5 || i == 7 {
			continue // 5 deleted via deleteSeries, 7 absent.
		}
		c.get(entries[i].met)
		c.trackStaleness(entries[i].hash)
	}
	for i := spikeSize; i < spikeSize+tailExtra; i++ {
		c.get(entries[i].met)
		c.trackStaleness(entries[i].hash)
	}
	require.Equal(t, map[storage.SeriesRef]labels.Labels{
		entries[5].ce.ref: entries[5].ce.lset,
		entries[7].ce.ref: entries[7].ce.lset,
	}, collectStale(c))
	c.iterDone(false)
	// Restore entry 5 and return to [0..spikeSize-1] for subsequent steps.
	entries[5].ce = c.addRef(entries[5].hash, entries[5].ce.ref, entries[5].ce.lset, nil)
	for i := range spikeSize {
		c.get(entries[i].met)
		c.trackStaleness(entries[i].hash)
	}
	c.iterDone(false)

	// Track only odd indices so even indices are stale and interleaved, exercising in-place
	// partition swaps (staleEnd != i), early-exit, and retry safety before iterDone.
	for i := 1; i < spikeSize; i += 2 {
		c.get(entries[i].met)
		c.trackStaleness(entries[i].hash)
	}
	var staleCount int
	c.forEachStale(func(storage.SeriesRef, labels.Labels) bool {
		staleCount++
		return staleCount < 5 // Stop early to verify early-exit and retry safety.
	})
	require.Equal(t, 5, staleCount)

	// Retrying before iterDone must still see the exact spikeSize/2 even entries.
	wantEven := make(map[storage.SeriesRef]labels.Labels, spikeSize/2)
	for i := 0; i < spikeSize; i += 2 {
		wantEven[entries[i].ce.ref] = entries[i].ce.lset
	}
	require.Equal(t, wantEven, collectStale(c))
	c.iterDone(false)

	// Empty scrape with iterDone(false) must retain spike backing-array capacities.
	wantOdd := make(map[storage.SeriesRef]labels.Labels, spikeSize/2)
	for i := 1; i < spikeSize; i += 2 {
		wantOdd[entries[i].ce.ref] = entries[i].ce.lset
	}
	require.Equal(t, wantOdd, collectStale(c))
	c.iterDone(false)
	require.GreaterOrEqual(t, cap(c.seriesCur), spikeSize)

	// Two small successful scrapes with iterDone(true) should release both oversized backing arrays.
	for range 2 {
		c.get(entries[1].met)
		c.trackStaleness(entries[1].hash)
		c.iterDone(true)
	}
	require.LessOrEqual(t, cap(c.seriesCur), 1024)
	require.LessOrEqual(t, cap(c.seriesPrev), 1024)
}

func TestScrapeCacheForEachStaleBranches(t *testing.T) {
	collectStale := func(t *testing.T, cache *scrapeCache) map[storage.SeriesRef]labels.Labels {
		t.Helper()
		got := make(map[storage.SeriesRef]labels.Labels)
		cache.forEachStale(func(ref storage.SeriesRef, lset labels.Labels) bool {
			_, dup := got[ref]
			require.False(t, dup, "duplicate stale emission for ref %d", ref)
			got[ref] = lset
			return true
		})
		return got
	}

	t.Run("small_binary_search_swaps_and_replaced_prev", func(t *testing.T) {
		c := newScrapeCache(newTestScrapeMetrics(t))
		const n = 8
		hashes := make([]uint64, n)
		lsets := make([]labels.Labels, n)
		for i := range n {
			id := strconv.Itoa(i)
			hashes[i] = xxhash.Sum64String("small_" + id)
			lsets[i] = labels.FromStrings(model.MetricNameLabel, "small", "i", id)
			c.addRef(hashes[i], storage.SeriesRef(i+1), lsets[i], nil)
			c.trackStaleness(hashes[i])
		}
		c.iterDone(false)

		// Reorder index 0/1 so index 0 is found in unmatchedCur, mark index 2 replaced via deleteSeries
		// (plus missing-entry deleteSeries no-op), and drop index 4 so both <=16 swap paths run.
		c.deleteSeries(hashes[2], false)
		c.deleteSeries(hashes[2], false) // Missing-entry deletion is a safe no-op.
		c.addRef(hashes[2], 200, labels.FromStrings(model.MetricNameLabel, "small_new", "i", "2"), nil)
		c.trackStaleness(hashes[1])
		c.trackStaleness(hashes[0])
		c.trackStaleness(hashes[2])
		c.trackStaleness(hashes[3])
		for i := 5; i < n; i++ {
			c.trackStaleness(hashes[i])
		}

		want := map[storage.SeriesRef]labels.Labels{
			3: lsets[2],
			5: lsets[4],
		}
		require.Equal(t, want, collectStale(t, c))
		// Retry before iterDone must return the exact same set.
		require.Equal(t, want, collectStale(t, c))
	})

	t.Run("medium_sort_merge_with_replaced_prev", func(t *testing.T) {
		c := newScrapeCache(newTestScrapeMetrics(t))
		const n = 32
		hashes := make([]uint64, n)
		lsets := make([]labels.Labels, n)
		for i := range n {
			id := strconv.Itoa(i)
			hashes[i] = xxhash.Sum64String("med_" + id)
			lsets[i] = labels.FromStrings(model.MetricNameLabel, "med", "i", id)
			c.addRef(hashes[i], storage.SeriesRef(i+1), lsets[i], nil)
			c.trackStaleness(hashes[i])
		}
		c.iterDone(false)

		// Delete entry 10 and reverse order so len(unmatchedPrev) == 32 (17..2048 merge branch).
		c.deleteSeries(hashes[10], false)
		c.addRef(hashes[10], 500, labels.FromStrings(model.MetricNameLabel, "med_new", "i", "10"), nil)
		for i := n - 1; i >= 0; i-- {
			if i == 20 {
				continue
			}
			c.trackStaleness(hashes[i])
		}
		want := map[storage.SeriesRef]labels.Labels{
			11: lsets[10],
			21: lsets[20],
		}
		require.Equal(t, want, collectStale(t, c))
	})

	t.Run("low_density_post_loop_curset_fallback", func(t *testing.T) {
		c := newScrapeCache(newTestScrapeMetrics(t))
		// 6600 series with every 3rd series replaced yields 2200 (>2048) mismatches with 33% density,
		// bypassing the mid-loop high-density switch and exercising the post-loop curSet fallback.
		const n = 6600
		hashesA := make([]uint64, n)
		lsetsA := make([]labels.Labels, n)
		hashesB := make([]uint64, n)
		for i := range n {
			id := strconv.Itoa(i)
			hashesA[i] = xxhash.Sum64String("ld_a_" + id)
			lsetsA[i] = labels.FromStrings(model.MetricNameLabel, "ld_a", "i", id)
			c.addRef(hashesA[i], storage.SeriesRef(2*i+1), lsetsA[i], nil)
			c.trackStaleness(hashesA[i])
			if i%3 == 0 {
				hashesB[i] = xxhash.Sum64String("ld_b_" + id)
				lsetB := labels.FromStrings(model.MetricNameLabel, "ld_b", "i", id)
				c.addRef(hashesB[i], storage.SeriesRef(2*i+2), lsetB, nil)
			}
		}
		c.iterDone(false)

		want := make(map[storage.SeriesRef]labels.Labels, n/3)
		for i := range n {
			if i%3 == 0 {
				c.trackStaleness(hashesB[i])
				want[storage.SeriesRef(2*i+1)] = lsetsA[i]
			} else {
				c.trackStaleness(hashesA[i])
			}
		}
		require.Equal(t, want, collectStale(t, c))
	})

	t.Run("extra_cur_single_and_multi_live_ref_and_double_delete", func(t *testing.T) {
		c := newScrapeCache(newTestScrapeMetrics(t))
		h1 := xxhash.Sum64String("ec_1")
		l1 := labels.FromStrings(model.MetricNameLabel, "ec", "i", "1")
		h2 := xxhash.Sum64String("ec_2")
		l2 := labels.FromStrings(model.MetricNameLabel, "ec", "i", "2")
		c.addRef(h1, 101, l1, nil)
		c.addRef(h2, 102, l2, nil)
		c.trackStaleness(h1)
		c.trackStaleness(h2)
		c.iterDone(false)

		// Scrape 1: track h1 (single extraCur entry), then deleteSeries(h1, true) so ref 101 lives only in extraCur.
		// Only h1 is in staleHashes (len == 1) and extraCur keeps it alive.
		c.trackStaleness(h1)
		c.deleteSeries(h1, true)
		c.trackStaleness(h2)
		require.Empty(t, collectStale(t, c))
		c.iterDone(false)

		// Scrape 2: h1 is in extraPrev (ref 101) and h2 is in seriesPrev (ref 102); re-add both, track, then
		// delete both with alreadyScraped=true so both refs live only in extraCur (len(stale) > 1 path).
		c.addRef(h1, 101, l1, nil)
		c.trackStaleness(h1)
		c.deleteSeries(h1, true)
		c.trackStaleness(h2)
		c.deleteSeries(h2, true)
		require.Empty(t, collectStale(t, c))
		c.iterDone(false)

		// Scrape 3: empty scrape emits both 101 and 102 from extraPrev.
		require.Equal(t, map[storage.SeriesRef]labels.Labels{
			101: l1,
			102: l2,
		}, collectStale(t, c))
	})
}

func TestScrapeCacheUpdateRefStaleness(t *testing.T) {
	c := newScrapeCache(newTestScrapeMetrics(t))

	hA := xxhash.Sum64String("metric_a")
	lsetA := labels.FromStrings(model.MetricNameLabel, "metric_a")
	ceA := c.addRef(hA, 10, lsetA, nil)

	hB := xxhash.Sum64String("metric_b")
	lsetB := labels.FromStrings(model.MetricNameLabel, "metric_b")
	ceB := c.addRef(hB, 10, lsetB, nil) // Deliberately shares ref 10 to verify ref reuse isolation.

	// Scrape 0: only metric_b is tracked for staleness; metric_a is not (e.g. explicit timestamp).
	c.trackStaleness(hB)
	c.iterDone(false)

	// Scrape 1: metric_a's ref changes from 10 to 20 (still untracked), metric_b remains tracked on 10.
	c.updateRef(hA, &ceA, 20)
	c.trackStaleness(hB)
	c.forEachStale(func(ref storage.SeriesRef, lset labels.Labels) bool {
		t.Fatalf("unexpected stale series %d (%s)", ref, lset)
		return false
	})
	c.iterDone(false)

	// Scrape 2: metric_b's ref changes from 10 to 30 and is NOT tracked in this scrape;
	// forEachStale must emit the updated ref 30, not the old ref 10.
	c.updateRef(hB, &ceB, 30)
	var staleRefs []storage.SeriesRef
	c.forEachStale(func(ref storage.SeriesRef, lset labels.Labels) bool {
		require.True(t, labels.Equal(lsetB, lset))
		staleRefs = append(staleRefs, ref)
		return true
	})
	require.Equal(t, []storage.SeriesRef{30}, staleRefs)
}

// BenchmarkScrapeCacheStaleness benchmarks scrapeCache staleness tracking across
// steady-state scrapes, shuffled scrape order, and series churn, reporting
// retained staleness bytes per series.
//
// Recommended CLI invocation:
/*
	export bench=staleness && go test ./scrape/... \
		-run '^$' -bench '^BenchmarkScrapeCacheStaleness' \
		-benchtime 2s -count 6 -cpu 2 -timeout 999m -benchmem \
		| tee ${bench}.txt
*/
func BenchmarkScrapeCacheStaleness(b *testing.B) {
	metrics := newTestScrapeMetrics(b)

	liveHeap := func() uint64 {
		runtime.GC()
		runtime.GC() // The second cycle also empties sync.Pool victim caches.
		samples := []runtimemetrics.Sample{{Name: "/gc/heap/live:bytes"}}
		runtimemetrics.Read(samples)
		return samples[0].Value.Uint64()
	}

	type benchSeries struct {
		hash uint64
		ce   cacheEntry
	}

	for _, numSeries := range []int{10000, 100000} {
		entriesA := make([]benchSeries, numSeries)
		for i := range numSeries {
			id := strconv.Itoa(i)
			entriesA[i] = benchSeries{
				hash: xxhash.Sum64String("metric_a{id=\"" + id + "\"}"),
				ce: cacheEntry{
					// Leave even refs for churn=1pct replacements so both alternation
					// directions span the live SeriesRef range and exercise the Bloom filter.
					ref:  storage.SeriesRef(2*i + 1),
					lset: labels.FromStrings(model.MetricNameLabel, "metric_a", "id", id),
				},
			}
		}

		b.Run(fmt.Sprintf("series=%d/churn=none", numSeries), func(b *testing.B) {
			c := newScrapeCache(metrics)
			for i := range entriesA {
				entriesA[i].ce = c.addRef(entriesA[i].hash, entriesA[i].ce.ref, entriesA[i].ce.lset, nil)
			}
			// Record initial cache size so iterDone(false) in the benchmark loop does not trigger
			// forced cache eviction (targetScrapeCacheFlushForced).
			c.successfulCount = len(c.series)

			memBefore := liveHeap()
			for range 2 {
				for i := range entriesA {
					c.trackStaleness(entriesA[i].hash)
				}
				staleCount := 0
				c.forEachStale(func(storage.SeriesRef, labels.Labels) bool {
					staleCount++
					return true
				})
				if staleCount != 0 {
					b.Fatalf("expected 0 stale series, got %d", staleCount)
				}
				c.iterDone(false)
			}
			memAfter := liveHeap()
			var retainedPerSeries float64
			if memAfter > memBefore {
				retainedPerSeries = float64(memAfter-memBefore) / float64(numSeries)
			}

			var totalStale int
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				for i := range entriesA {
					c.trackStaleness(entriesA[i].hash)
				}
				c.forEachStale(func(storage.SeriesRef, labels.Labels) bool {
					totalStale++
					return true
				})
				c.iterDone(false)
			}
			b.StopTimer()
			if totalStale != 0 {
				b.Fatalf("expected 0 stale series across benchmark, got %d", totalStale)
			}
			runtime.KeepAlive(c)
			if retainedPerSeries > 0 {
				b.ReportMetric(retainedPerSeries, "retained-B/series")
			}
		})

		b.Run(fmt.Sprintf("series=%d/churn=none_shuffled", numSeries), func(b *testing.B) {
			// Alternate forward and reverse scrape order so seriesCur and seriesPrev
			// never match by index even with zero churn.
			revA := make([]benchSeries, numSeries)
			for i := range numSeries {
				revA[i] = entriesA[numSeries-1-i]
			}

			c := newScrapeCache(metrics)
			for i := range entriesA {
				ce := c.addRef(entriesA[i].hash, entriesA[i].ce.ref, entriesA[i].ce.lset, nil)
				entriesA[i].ce = ce
				revA[numSeries-1-i].ce = ce
			}
			c.successfulCount = len(c.series)

			memBefore := liveHeap()
			for i := range entriesA {
				c.trackStaleness(entriesA[i].hash)
			}
			c.iterDone(false)
			for i := range revA {
				c.trackStaleness(revA[i].hash)
			}
			staleCount := 0
			c.forEachStale(func(storage.SeriesRef, labels.Labels) bool {
				staleCount++
				return true
			})
			if staleCount != 0 {
				b.Fatalf("expected 0 stale series, got %d", staleCount)
			}
			c.iterDone(false)
			memAfter := liveHeap()
			var retainedPerSeries float64
			if memAfter > memBefore {
				retainedPerSeries = float64(memAfter-memBefore) / float64(numSeries)
			}

			useFwd := true
			var totalStale int
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				scrapeSet := revA
				if useFwd {
					scrapeSet = entriesA
				}
				useFwd = !useFwd
				for i := range scrapeSet {
					c.trackStaleness(scrapeSet[i].hash)
				}
				c.forEachStale(func(storage.SeriesRef, labels.Labels) bool {
					totalStale++
					return true
				})
				c.iterDone(false)
			}
			b.StopTimer()
			if totalStale != 0 {
				b.Fatalf("expected 0 stale series across benchmark, got %d", totalStale)
			}
			runtime.KeepAlive(c)
			if retainedPerSeries > 0 {
				b.ReportMetric(retainedPerSeries, "retained-B/series")
			}
		})

		b.Run(fmt.Sprintf("series=%d/churn=1pct", numSeries), func(b *testing.B) {
			// Interleave the 1% churning series across the scrape order and SeriesRef
			// range so stale entries are scattered across seriesPrev and both alternation
			// directions exercise the Bloom filter.
			churnEntries := make([]benchSeries, numSeries/100)
			scrapeSetA := make([]*benchSeries, numSeries)
			scrapeSetB := make([]*benchSeries, numSeries)
			c := newScrapeCache(metrics)
			for i := range numSeries {
				entriesA[i].ce = c.addRef(entriesA[i].hash, entriesA[i].ce.ref, entriesA[i].ce.lset, nil)
				scrapeSetA[i] = &entriesA[i]
				if i%100 == 0 {
					idx := i / 100
					id := strconv.Itoa(i)
					h := xxhash.Sum64String("metric_b{id=\"" + id + "\"}")
					lset := labels.FromStrings(model.MetricNameLabel, "metric_b", "id", id)
					churnEntries[idx] = benchSeries{
						hash: h,
						ce:   c.addRef(h, storage.SeriesRef(2*i+2), lset, nil),
					}
					scrapeSetB[i] = &churnEntries[idx]
				} else {
					scrapeSetB[i] = &entriesA[i]
				}
			}
			c.successfulCount = len(c.series)

			memBefore := liveHeap()
			for _, s := range scrapeSetA {
				c.trackStaleness(s.hash)
			}
			c.iterDone(false)
			for _, s := range scrapeSetB {
				c.trackStaleness(s.hash)
			}
			staleCount := 0
			c.forEachStale(func(storage.SeriesRef, labels.Labels) bool {
				staleCount++
				return true
			})
			if staleCount != numSeries/100 {
				b.Fatalf("expected %d stale series, got %d", numSeries/100, staleCount)
			}
			c.iterDone(false)
			memAfter := liveHeap()
			var retainedPerSeries float64
			if memAfter > memBefore {
				retainedPerSeries = float64(memAfter-memBefore) / float64(numSeries)
			}

			useA := true
			var totalStale int
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				scrapeSet := scrapeSetB
				if useA {
					scrapeSet = scrapeSetA
				}
				useA = !useA
				for _, s := range scrapeSet {
					c.trackStaleness(s.hash)
				}
				c.forEachStale(func(storage.SeriesRef, labels.Labels) bool {
					totalStale++
					return true
				})
				c.iterDone(false)
			}
			b.StopTimer()
			if totalStale != b.N*(numSeries/100) {
				b.Fatalf("expected %d stale series across benchmark, got %d", b.N*(numSeries/100), totalStale)
			}
			runtime.KeepAlive(c)
			if retainedPerSeries > 0 {
				b.ReportMetric(retainedPerSeries, "retained-B/series")
			}
		})
	}
}
