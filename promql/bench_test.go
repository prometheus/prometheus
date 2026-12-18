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

package promql_test

import (
	"context"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
	"github.com/prometheus/prometheus/util/teststorage"
)

var testParser = parser.NewParser(parser.Options{})

func setupRangeQueryTestData(stor *teststorage.TestStorage, _ *promql.Engine, interval, numIntervals int) error {
	ctx := context.Background()

	metrics := []labels.Labels{}
	// Generating test series: a_X, b_X, and h_X, where X can take values of one, ten, or hundred,
	// representing the number of series each metric name contains.
	// Metric a_X and b_X are simple metrics where h_X is a histogram.
	// These metrics will have data for all test time range
	metrics = append(metrics, labels.FromStrings("__name__", "a_one"))
	metrics = append(metrics, labels.FromStrings("__name__", "b_one"))
	for j := range 10 {
		metrics = append(metrics, labels.FromStrings("__name__", "h_one", "le", strconv.Itoa(j)))
	}
	metrics = append(metrics, labels.FromStrings("__name__", "h_one", "le", "+Inf"))

	for i := range 10 {
		metrics = append(metrics, labels.FromStrings("__name__", "a_ten", "l", strconv.Itoa(i)))
		metrics = append(metrics, labels.FromStrings("__name__", "b_ten", "l", strconv.Itoa(i)))
		for j := range 10 {
			metrics = append(metrics, labels.FromStrings("__name__", "h_ten", "l", strconv.Itoa(i), "le", strconv.Itoa(j)))
		}
		metrics = append(metrics, labels.FromStrings("__name__", "h_ten", "l", strconv.Itoa(i), "le", "+Inf"))
	}

	for i := range 100 {
		metrics = append(metrics, labels.FromStrings("__name__", "a_hundred", "l", strconv.Itoa(i)))
		metrics = append(metrics, labels.FromStrings("__name__", "b_hundred", "l", strconv.Itoa(i)))
		for j := range 10 {
			metrics = append(metrics, labels.FromStrings("__name__", "h_hundred", "l", strconv.Itoa(i), "le", strconv.Itoa(j)))
		}
		metrics = append(metrics, labels.FromStrings("__name__", "h_hundred", "l", strconv.Itoa(i), "le", "+Inf"))
	}
	refs := make([]storage.SeriesRef, len(metrics))

	// Number points for each different label value of "l" for the sparse series
	pointsPerSparseSeries := numIntervals / 50

	for s := range numIntervals {
		a := stor.AppenderV2(context.Background())
		ts := int64(s * interval)
		for i, metric := range metrics {
			ref, _ := a.Append(refs[i], metric, 0, ts, float64(s)+float64(i)/float64(len(metrics)), nil, nil, storage.AOptions{})
			refs[i] = ref
		}
		// Generating a sparse time series: each label value of "l" will contain data only for
		// pointsPerSparseSeries points
		metric := labels.FromStrings("__name__", "sparse", "l", strconv.Itoa(s/pointsPerSparseSeries))
		_, err := a.Append(0, metric, 0, ts, float64(s)/float64(len(metrics)), nil, nil, storage.AOptions{})
		if err != nil {
			return err
		}
		if err := a.Commit(); err != nil {
			return err
		}
	}

	stor.ForceHeadMMap() // Ensure we have at most one head chunk for every series.
	stor.Compact(ctx)
	return nil
}

// setupJoinQueryTestData creates numInstances series for two metrics ("rpc_request_success_total" and
// "rpc_request_error_total") that can be joined on "instance" label for benchmarking join performance.
func setupJoinQueryTestData(stor *teststorage.TestStorage, _ *promql.Engine, interval, numIntervals, numInstances int) error {
	ctx := context.Background()

	commonLabels := labels.FromStrings(
		"environment", "staging",
		"cluster", "test-kubernetes-cluster",
		"namespace", "test-kubernetes-namespace",
		"job", "worker",
		"rpc_method", "fetch-my-data-from-this-service",
		"domain", "test-domain",
	)
	builder := labels.NewBuilder(commonLabels)

	rnd := rand.New(rand.NewSource(0)) // Fixed seed for deterministic results.

	var metrics []labels.Labels
	for range numInstances {
		instance, err := uuid.NewRandomFromReader(rnd)
		if err != nil {
			return err
		}
		builder.Set("instance", instance.String())

		builder.Set("__name__", "rpc_request_success_total")
		metrics = append(metrics, builder.Labels())

		builder.Set("__name__", "rpc_request_error_total")
		metrics = append(metrics, builder.Labels())
	}

	refs := make([]storage.SeriesRef, len(metrics))

	for s := range numIntervals {
		a := stor.AppenderV2(context.Background())
		ts := int64(s * interval)
		for i, metric := range metrics {
			ref, _ := a.Append(refs[i], metric, 0, ts, float64(s)+float64(i)/float64(len(metrics)), nil, nil, storage.AOptions{})
			refs[i] = ref
		}
		if err := a.Commit(); err != nil {
			return err
		}
	}

	stor.ForceHeadMMap() // Ensure we have at most one head chunk for every series.
	stor.Compact(ctx)
	return nil
}

type benchCase struct {
	expr  string
	steps int
}

func rangeQueryCases() []benchCase {
	cases := []benchCase{
		// Plain retrieval.
		{
			expr: "a_X",
		},
		// Simple rate.
		{
			expr: "rate(a_X[1m])",
		},
		{
			expr:  "rate(a_X[1m])",
			steps: 10000,
		},
		{
			expr:  "rate(sparse[1m])",
			steps: 10000,
		},
		// Smoothed rate.
		{
			expr: "rate(a_X[1m] smoothed)",
		},
		{
			expr:  "rate(a_X[1m] smoothed)",
			steps: 10000,
		},
		{
			expr:  "rate(sparse[1m] smoothed)",
			steps: 10000,
		},
		// Holt-Winters and long ranges.
		{
			expr: "double_exponential_smoothing(a_X[1d], 0.3, 0.3)",
		},
		{
			expr: "changes(a_X[1d])",
		},
		{
			expr: "rate(a_X[1d])",
		},
		{
			expr: "absent_over_time(a_X[1d])",
		},
		// Unary operators.
		{
			expr: "-a_X",
		},
		// Binary operators.
		{
			expr: "a_X - b_X",
		},
		{
			expr:  "a_X - b_X",
			steps: 10000,
		},
		{
			expr: "a_X and b_X{l=~'.*[0-4]$'}",
		},
		{
			expr: "a_X or b_X{l=~'.*[0-4]$'}",
		},
		{
			expr: "a_X unless b_X{l=~'.*[0-4]$'}",
		},
		{
			expr: "a_X and b_X{l='notfound'}",
		},
		// Simple functions.
		{
			expr: "abs(a_X)",
		},
		{
			expr: "label_replace(a_X, 'l2', '$1', 'l', '(.*)')",
		},
		{
			expr: "label_join(a_X, 'l2', '-', 'l', 'l')",
		},
		// Simple aggregations.
		{
			expr: "sum(a_X)",
		},
		{
			expr: "avg(a_X)",
		},
		{
			expr: "sum without (l)(h_X)",
		},
		{
			expr: "sum without (le)(h_X)",
		},
		{
			expr: "sum by (l)(h_X)",
		},
		{
			expr: "sum by (le)(h_X)",
		},
		{
			expr:  "count_values('value', h_X)",
			steps: 100,
		},
		{
			expr: "topk(1, a_X)",
		},
		{
			expr: "topk(5, a_X)",
		},
		{
			expr: "limitk(1, a_X)",
		},
		{
			expr: "limitk(5, a_X)",
		},
		{
			expr: "limit_ratio(0.1, a_X)",
		},
		{
			expr: "limit_ratio(0.5, a_X)",
		},
		{
			expr: "limit_ratio(-0.5, a_X)",
		},
		// Combinations.
		{
			expr: "rate(a_X[1m]) + rate(b_X[1m])",
		},
		{
			expr: "sum without (l)(rate(a_X[1m]))",
		},
		{
			expr: "sum without (l)(rate(a_X[1m])) / sum without (l)(rate(b_X[1m]))",
		},
		{
			expr: "histogram_quantile(0.9, rate(h_X[5m]))",
		},
		// Many-to-one join.
		{
			expr: "a_X + on(l) group_right a_one",
		},
		// Label compared to blank string.
		{
			expr:  "count({__name__!=\"\"})",
			steps: 1,
		},
		{
			expr:  "count({__name__!=\"\",l=\"\"})",
			steps: 1,
		},
		{
			expr: "quantile_over_time(time() % 100 / 100, a_X[1m:10s] @ 86400)",
		},
		// Functions which have special handling inside eval().
		{
			expr: "timestamp(a_X)",
		},
	}

	// X in an expr will be replaced by different metric sizes.
	tmp := []benchCase{}
	for _, c := range cases {
		if !strings.Contains(c.expr, "X") {
			tmp = append(tmp, c)
		} else {
			tmp = append(tmp, benchCase{expr: strings.ReplaceAll(c.expr, "X", "one"), steps: c.steps})
			tmp = append(tmp, benchCase{expr: strings.ReplaceAll(c.expr, "X", "hundred"), steps: c.steps})
		}
	}
	cases = tmp

	// No step will be replaced by cases with the standard step.
	tmp = []benchCase{}
	for _, c := range cases {
		if c.steps != 0 {
			tmp = append(tmp, c)
		} else {
			tmp = append(tmp, benchCase{expr: c.expr, steps: 1})
			tmp = append(tmp, benchCase{expr: c.expr, steps: 1000})
		}
	}
	return tmp
}

func BenchmarkRangeQuery(b *testing.B) {
	stor := teststorage.New(b)
	stor.DisableCompactions() // Don't want auto-compaction disrupting timings.

	opts := promql.EngineOpts{
		Logger:           nil,
		Reg:              nil,
		MaxSamples:       50000000,
		Timeout:          100 * time.Second,
		EnableAtModifier: true,
		Parser:           parser.NewParser(parser.Options{EnableExperimentalFunctions: true}),
	}
	engine := promqltest.NewTestEngineWithOpts(b, opts)

	const interval = 10000 // 10s interval.
	// A day of data plus 10k steps.
	numIntervals := 8640 + 10000

	err := setupRangeQueryTestData(stor, engine, interval, numIntervals)
	if err != nil {
		b.Fatal(err)
	}
	cases := rangeQueryCases()

	for _, c := range cases {
		name := fmt.Sprintf("expr=%s,steps=%d", c.expr, c.steps)
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				qry, err := engine.NewRangeQuery(
					ctx, stor, nil, c.expr,
					time.Unix(int64((numIntervals-c.steps)*10), 0),
					time.Unix(int64(numIntervals*10), 0), time.Second*10,
				)
				if err != nil {
					b.Fatal(err)
				}
				res := qry.Exec(ctx)
				if res.Err != nil {
					b.Fatal(res.Err)
				}
				qry.Close()
			}
		})
	}
}

func BenchmarkJoinQuery(b *testing.B) {
	stor := teststorage.New(b)
	stor.DisableCompactions() // Don't want auto-compaction disrupting timings.

	opts := promql.EngineOpts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 50000000,
		Timeout:    100 * time.Second,
	}
	engine := promqltest.NewTestEngineWithOpts(b, opts)

	const (
		interval     = 10000 // 10s interval.
		steps        = 5000
		numInstances = 1000
	)

	// A day of data plus steps.
	numIntervals := 8640 + steps

	require.NoError(b, setupJoinQueryTestData(stor, engine, interval, numIntervals, numInstances))

	for _, c := range []benchCase{
		{
			expr:  `rpc_request_success_total + rpc_request_error_total`,
			steps: steps,
		},
		{
			expr:  `rpc_request_success_total + ON (job, instance) GROUP_LEFT rpc_request_error_total`,
			steps: steps,
		},
		{
			expr:  `rpc_request_success_total AND rpc_request_error_total{instance=~"0.*"}`, // 0.* keeps 1/16 of UUID values
			steps: steps,
		},
		{
			expr:  `rpc_request_success_total OR rpc_request_error_total{instance=~"0.*"}`, // 0.* keeps 1/16 of UUID values
			steps: steps,
		},
		{
			expr:  `rpc_request_success_total UNLESS rpc_request_error_total{instance=~"0.*"}`, // 0.* keeps 1/16 of UUID values
			steps: steps,
		},
	} {
		name := fmt.Sprintf("expr=%s/steps=%d", c.expr, c.steps)
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()

			queryFn := func() {
				qry, err := engine.NewRangeQuery(
					ctx, stor, nil, c.expr,
					timestamp.Time(int64((numIntervals-c.steps)*10_000)),
					timestamp.Time(int64(numIntervals*10_000)),
					time.Second*10,
				)
				require.NoError(b, err)

				res := qry.Exec(ctx)
				require.NoError(b, res.Err)

				qry.Close()
			}

			queryFn() // Warm up run.

			b.ResetTimer()
			b.ReportAllocs()
			for b.Loop() {
				queryFn()
			}
		})
	}
}

func BenchmarkNativeHistograms(b *testing.B) {
	testStorage := teststorage.New(b)

	app := testStorage.AppenderV2(context.TODO())
	if err := generateNativeHistogramSeries(app, 3000); err != nil {
		b.Fatal(err)
	}
	if err := app.Commit(); err != nil {
		b.Fatal(err)
	}

	start := time.Unix(0, 0)
	end := start.Add(2 * time.Hour)
	step := time.Second * 30

	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "sum",
			query: "sum(native_histogram_series)",
		},
		{
			name:  "sum rate with short rate interval",
			query: "sum(rate(native_histogram_series[2m]))",
		},
		{
			name:  "sum rate with long rate interval",
			query: "sum(rate(native_histogram_series[20m]))",
		},
		{
			name:  "histogram_count with short rate interval",
			query: "histogram_count(sum(rate(native_histogram_series[2m])))",
		},
		{
			name:  "histogram_count with long rate interval",
			query: "histogram_count(sum(rate(native_histogram_series[20m])))",
		},
		{
			name:  "two-legged histogram_count/sum with short rate interval",
			query: "histogram_count(sum(rate(native_histogram_series[2m]))) + histogram_sum(sum(rate(native_histogram_series[2m])))",
		},
		{
			name:  "two-legged histogram_count/sum with long rate interval",
			query: "histogram_count(sum(rate(native_histogram_series[20m]))) + histogram_sum(sum(rate(native_histogram_series[20m])))",
		},
		{
			name:  "sum timestamp",
			query: "sum(timestamp(native_histogram_series))",
		},
	}

	opts := promql.EngineOpts{
		Logger:               nil,
		Reg:                  nil,
		MaxSamples:           50000000,
		Timeout:              100 * time.Second,
		EnableAtModifier:     true,
		EnableNegativeOffset: true,
	}

	b.ResetTimer()
	b.ReportAllocs()

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			ng := promqltest.NewTestEngineWithOpts(b, opts)
			for b.Loop() {
				qry, err := ng.NewRangeQuery(context.Background(), testStorage, nil, tc.query, start, end, step)
				if err != nil {
					b.Fatal(err)
				}
				if result := qry.Exec(context.Background()); result.Err != nil {
					b.Fatal(result.Err)
				}
			}
		})
	}
}

func BenchmarkNativeHistogramsCustomBuckets(b *testing.B) {
	testStorage := teststorage.New(b)

	app := testStorage.AppenderV2(context.TODO())
	if err := generateNativeHistogramCustomBucketsSeries(app, 3000); err != nil {
		b.Fatal(err)
	}
	if err := app.Commit(); err != nil {
		b.Fatal(err)
	}

	start := time.Unix(0, 0)
	end := start.Add(2 * time.Hour)
	step := time.Second * 30

	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "sum",
			query: "sum(native_histogram_custom_bucket_series)",
		},
		{
			name:  "sum rate with short rate interval",
			query: "sum(rate(native_histogram_custom_bucket_series[2m]))",
		},
		{
			name:  "sum rate with long rate interval",
			query: "sum(rate(native_histogram_custom_bucket_series[20m]))",
		},
		{
			name:  "histogram_count with short rate interval",
			query: "histogram_count(sum(rate(native_histogram_custom_bucket_series[2m])))",
		},
		{
			name:  "histogram_count with long rate interval",
			query: "histogram_count(sum(rate(native_histogram_custom_bucket_series[20m])))",
		},
	}

	opts := promql.EngineOpts{
		Logger:               nil,
		Reg:                  nil,
		MaxSamples:           50000000,
		Timeout:              100 * time.Second,
		EnableAtModifier:     true,
		EnableNegativeOffset: true,
	}

	b.ResetTimer()
	b.ReportAllocs()

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			ng := promqltest.NewTestEngineWithOpts(b, opts)
			for b.Loop() {
				qry, err := ng.NewRangeQuery(context.Background(), testStorage, nil, tc.query, start, end, step)
				if err != nil {
					b.Fatal(err)
				}
				if result := qry.Exec(context.Background()); result.Err != nil {
					b.Fatal(result.Err)
				}
			}
		})
	}
}

// BenchmarkNHCBAsClassic compares equivalent queries over stored classic
// histograms, native custom-bucket histograms, and NHCB converted to classic.
func BenchmarkNHCBAsClassic(b *testing.B) {
	const (
		numSeries  = 1000
		numBuckets = 30
		numSamples = 70
	)
	testStorage := newClassicAndNHCBStorage(b, numSeries, numBuckets, numSamples)
	opts := promql.EngineOpts{
		MaxSamples: 500000000,
		Timeout:    100 * time.Second,
	}
	ng := promqltest.NewTestEngineWithOpts(b, opts)
	opts.EnableNativeHistogramsAsClassic = true
	compatEngine := promqltest.NewTestEngineWithOpts(b, opts)

	end := time.UnixMilli(int64(numSamples-1) * time.Minute.Milliseconds())
	rangeStart := end.Add(-30 * time.Minute)

	cases := []struct {
		name          string
		classic       string
		nhcb          string
		nhcbAsClassic string
	}{
		{
			name:          "count",
			classic:       `sum(rate(bench_classic_seconds_count[5m]))`,
			nhcb:          `sum(histogram_count(rate(bench_nhcb_seconds[5m])))`,
			nhcbAsClassic: `sum(rate(bench_nhcb_seconds_count[5m]))`,
		},
		{
			name:          "sum",
			classic:       `sum(rate(bench_classic_seconds_sum[5m]))`,
			nhcb:          `sum(histogram_sum(rate(bench_nhcb_seconds[5m])))`,
			nhcbAsClassic: `sum(rate(bench_nhcb_seconds_sum[5m]))`,
		},
		{
			name:          "quantile",
			classic:       `histogram_quantile(0.99, sum by (le) (rate(bench_classic_seconds_bucket[5m])))`,
			nhcb:          `histogram_quantile(0.99, sum(rate(bench_nhcb_seconds[5m])))`,
			nhcbAsClassic: `histogram_quantile(0.99, sum by (le) (rate(bench_nhcb_seconds_bucket[5m])))`,
		},
	}
	ctx := context.Background()
	for _, tc := range cases {
		// Check that conversion returns the same value as stored classic histograms
		// so the timings compare equivalent queries.
		classic := instantQueryValue(b, ng, testStorage, tc.classic, end)
		converted := instantQueryValue(b, compatEngine, testStorage, tc.nhcbAsClassic, end)
		require.InDelta(b, classic, converted, 1e-6*classic, tc.name)

		modes := []struct {
			name   string
			engine *promql.Engine
			query  string
		}{
			{"classic", ng, tc.classic},
			{"nhcb", ng, tc.nhcb},
			{"nhcb_as_classic", compatEngine, tc.nhcbAsClassic},
		}
		for _, shape := range []string{"instant", "range_30m"} {
			for _, m := range modes {
				b.Run(tc.name+"/"+shape+"/"+m.name, func(b *testing.B) {
					newQuery := func() (promql.Query, error) {
						return m.engine.NewInstantQuery(ctx, testStorage, nil, m.query, end)
					}
					if shape == "range_30m" {
						newQuery = func() (promql.Query, error) {
							return m.engine.NewRangeQuery(ctx, testStorage, nil, m.query, rangeStart, end, time.Minute)
						}
					}
					b.ReportAllocs()
					for b.Loop() {
						qry, err := newQuery()
						require.NoError(b, err)
						res := qry.Exec(ctx)
						qry.Close()
						require.NoError(b, res.Err)
					}
				})
			}
		}
	}
}

func instantQueryValue(tb testing.TB, ng *promql.Engine, q storage.Queryable, query string, ts time.Time) float64 {
	tb.Helper()

	ctx := context.Background()
	qry, err := ng.NewInstantQuery(ctx, q, nil, query, ts)
	require.NoError(tb, err)
	defer qry.Close()

	v, err := qry.Exec(ctx).Vector()
	require.NoError(tb, err, query)
	require.Len(tb, v, 1, query)
	return v[0].F
}

// newClassicAndNHCBStorage returns a storage holding numSeries synthetic
// latency histograms with numBuckets buckets and numSamples samples taken one
// minute apart. Each histogram is stored twice: as classic histograms
// (bench_classic_seconds_{bucket,count,sum}) and as NHCB (bench_nhcb_seconds).
func newClassicAndNHCBStorage(tb testing.TB, numSeries, numBuckets, numSamples int) *teststorage.TestStorage {
	tb.Helper()

	bounds := make([]float64, numBuckets)
	for i := range bounds {
		bounds[i] = float64(i + 1)
	}

	testStorage := teststorage.New(tb)
	app := testStorage.AppenderV2(context.Background())
	for s := range numSeries {
		appendClassicAndNHCBSeries(tb, app, s, bounds, numSamples)
	}
	require.NoError(tb, app.Commit())
	return testStorage
}

// appendClassicAndNHCBSeries appends one latency histogram, identified by id,
// as classic series and as an NHCB series. Counters grow linearly over time.
func appendClassicAndNHCBSeries(tb testing.TB, app storage.AppenderV2, id int, bounds []float64, numSamples int) {
	tb.Helper()

	common := []string{
		"tenant", "tenant-" + strconv.Itoa(id%100),
		"handler", "/api/" + strconv.Itoa(id%50),
		"method", []string{"GET", "POST"}[id%2],
		"status", []string{"200", "400", "500"}[id%3],
		"series", strconv.Itoa(id),
	}
	lsetFor := func(name string, extra ...string) labels.Labels {
		return labels.FromStrings(append(append([]string{labels.MetricName, name}, common...), extra...)...)
	}
	appendFloat := func(lset labels.Labels, ts int64, v float64) {
		_, err := app.Append(0, lset, 0, ts, v, nil, nil, storage.AOptions{})
		require.NoError(tb, err)
	}

	bucketLabels := make([]labels.Labels, len(bounds))
	for i, bound := range bounds {
		bucketLabels[i] = lsetFor("bench_classic_seconds_bucket", "le", labels.FormatOpenMetricsFloat(bound))
	}
	infLabels := lsetFor("bench_classic_seconds_bucket", "le", "+Inf")
	countLabels := lsetFor("bench_classic_seconds_count")
	sumLabels := lsetFor("bench_classic_seconds_sum")
	nhcbLabels := lsetFor("bench_nhcb_seconds")

	for j := range numSamples {
		ts := int64(j) * time.Minute.Milliseconds()

		// Classic buckets store cumulative counts. NHCB buckets store deltas
		// between successive non-cumulative bucket counts.
		deltas := make([]int64, len(bounds))
		var total, prev int64
		for k, lset := range bucketLabels {
			count := int64(j+1) * int64(k%5+1)
			total += count
			appendFloat(lset, ts, float64(total))
			deltas[k] = count - prev
			prev = count
		}
		sum := float64(total) * 1.5
		appendFloat(infLabels, ts, float64(total))
		appendFloat(countLabels, ts, float64(total))
		appendFloat(sumLabels, ts, sum)

		_, err := app.Append(0, nhcbLabels, 0, ts, 0, &histogram.Histogram{
			Schema:          histogram.CustomBucketsSchema,
			Count:           uint64(total),
			Sum:             sum,
			CustomValues:    bounds,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: uint32(len(bounds))}},
			PositiveBuckets: deltas,
		}, nil, storage.AOptions{})
		require.NoError(tb, err)
	}
}

func BenchmarkInfoFunction(b *testing.B) {
	// Initialize test storage and generate test series data.
	testStorage := teststorage.New(b)

	start := time.Unix(0, 0)
	end := start.Add(2 * time.Hour)
	step := 30 * time.Second

	// Generate time series data for the benchmark.
	generateInfoFunctionTestSeries(b, testStorage, 100, 2000, 3600)

	// Define test cases with queries to benchmark.
	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "Joining info metrics with other metrics with group_left example 1",
			query: "rate(http_server_request_duration_seconds_count[2m]) * on (job, instance) group_left (k8s_cluster_name) target_info{k8s_cluster_name=\"us-east\"}",
		},
		{
			name:  "Joining info metrics with other metrics with info() example 1",
			query: `info(rate(http_server_request_duration_seconds_count[2m]), {k8s_cluster_name="us-east"})`,
		},
		{
			name:  "Joining info metrics with other metrics with group_left example 2",
			query: "sum by (k8s_cluster_name, http_status_code) (rate(http_server_request_duration_seconds_count[2m]) * on (job, instance) group_left (k8s_cluster_name) target_info)",
		},
		{
			name:  "Joining info metrics with other metrics with info() example 2",
			query: `sum by (k8s_cluster_name, http_status_code) (info(rate(http_server_request_duration_seconds_count[2m]), {k8s_cluster_name=~".+"}))`,
		},
	}

	// Benchmark each query type.
	for _, tc := range cases {
		// Initialize the PromQL engine once for all benchmarks.
		opts := promql.EngineOpts{
			Logger:               nil,
			Reg:                  nil,
			MaxSamples:           50000000,
			Timeout:              100 * time.Second,
			EnableAtModifier:     true,
			EnableNegativeOffset: true,
			Parser:               parser.NewParser(parser.Options{EnableExperimentalFunctions: true}),
		}
		engine := promql.NewEngine(opts)
		b.Run(tc.name, func(b *testing.B) {
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer() // Stop the timer to exclude setup time.
				qry, err := engine.NewRangeQuery(context.Background(), testStorage, nil, tc.query, start, end, step)
				require.NoError(b, err)
				b.StartTimer()
				result := qry.Exec(context.Background())
				require.NoError(b, result.Err)
			}
		})
	}

	// Report allocations.
	b.ReportAllocs()
}

// BenchmarkInfoFunctionPromotedDataLabels measures info() whose data label selector names labels the data series
// carry too, as OTLP's promoted resource attributes put them there, so that the selector alone matches every series of
// the cluster or namespace, whatever its name.
func BenchmarkInfoFunctionPromotedDataLabels(b *testing.B) {
	benchmarkInfoFunctionQueries(b, generatePromotedDataLabelSeries, []infoBenchmarkCase{
		{
			// One service's 100 series, a hundredth of them, filtered by cluster, which all 11,000 series carry.
			name:  "service base with cluster filter",
			query: `info(rate(http_server_request_duration_seconds_count{job="namespace-3/service-3"}[2m]), {k8s_cluster_name="cluster-1"})`,
		},
		{
			// The same base, filtered by its namespace, which 550 series carry.
			name:  "service base with namespace filter",
			query: `info(rate(http_server_request_duration_seconds_count{job="namespace-3/service-3"}[2m]), {k8s_namespace_name="namespace-3"})`,
		},
	})
}

type infoBenchmarkCase struct {
	name  string
	query string
}

// benchmarkInfoFunctionQueries runs each case's query as a range query over the 2h of series generate appends, both
// with the head alone (merged=false) and with the first hour compacted into a block (merged=true), so that the querier
// merges the two and asks the head for sorted series, as it does with a block in range or remote read configured.
func benchmarkInfoFunctionQueries(b *testing.B, generate func(tb testing.TB, stor *teststorage.TestStorage, start, end int64), cases []infoBenchmarkCase) {
	const (
		start = 0
		end   = 2 * 60 * 60 * 1000
		step  = 30 * time.Second
	)
	for _, merged := range []bool{false, true} {
		b.Run(fmt.Sprintf("merged=%t", merged), func(b *testing.B) {
			// Records whether a select on the head's querier asked for sorted series, which is what makes the head sort
			// them, so that the setup can't silently measure the other wiring.
			var headSortedSelect atomic.Bool
			testStorage := teststorage.New(b, func(opts *tsdb.Options) {
				opts.BlockQuerierFunc = func(br tsdb.BlockReader, mint, maxt int64) (storage.Querier, error) {
					q, err := tsdb.NewBlockQuerier(br, mint, maxt)
					if _, isHead := br.(*tsdb.RangeHead); err != nil || !isHead {
						return q, err
					}
					return &headSortRecordingQuerier{Querier: q, sorted: &headSortedSelect}, nil
				}
			})
			generate(b, testStorage, start, end)
			if merged {
				// teststorage's 24h blocks make Compact a no-op on 2h of data, so compact the older half explicitly.
				require.NoError(b, testStorage.CompactHead(tsdb.NewRangeHead(testStorage.Head(), start, end/2-1)))
			}

			engine := promql.NewEngine(promql.EngineOpts{
				MaxSamples:           50000000,
				Timeout:              100 * time.Second,
				EnableAtModifier:     true,
				EnableNegativeOffset: true,
				Parser:               parser.NewParser(parser.Options{EnableExperimentalFunctions: true}),
			})
			for _, tc := range cases {
				b.Run(tc.name, func(b *testing.B) {
					headSortedSelect.Store(false)
					runQuery := func() {
						qry, err := engine.NewRangeQuery(b.Context(), testStorage, nil, tc.query, timestamp.Time(start), timestamp.Time(end), step)
						require.NoError(b, err)
						result := qry.Exec(b.Context())
						require.NoError(b, result.Err)
						qry.Close()
					}
					runQuery()
					require.Equal(b, merged, headSortedSelect.Load(), "whether the head was asked for sorted series")

					b.ReportAllocs()
					for b.Loop() {
						runQuery()
					}
				})
			}
		})
	}
}

type headSortRecordingQuerier struct {
	storage.Querier
	sorted *atomic.Bool
}

func (q *headSortRecordingQuerier) Select(ctx context.Context, sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	if sortSeries {
		q.sorted.Store(true)
	}
	return q.Querier.Select(ctx, sortSeries, hints, matchers...)
}

// generatePromotedDataLabelSeries appends 1000 targets in one cluster, across 20 namespaces and 10 nodes, each with a
// target_info series and 10 counter series carrying the promoted k8s_cluster_name and k8s_namespace_name, scraped every
// 30s over [start, end]. Series are created in shuffled order, as targets come and go in no order, since the head sorts
// presorted series far faster than shuffled ones.
func generatePromotedDataLabelSeries(tb testing.TB, stor *teststorage.TestStorage, start, end int64) {
	tb.Helper()

	const (
		numNodes   = 10
		numTargets = 1000
		interval   = 30 * 1000
	)
	routes := []string{"/", "/api", "/health", "/login", "/metrics"}
	statusCodes := []string{"200", "500"}

	type target struct {
		series []labels.Labels
		refs   []storage.SeriesRef
	}
	targets := make([]*target, 0, numTargets)
	for i := range numTargets {
		namespace := "namespace-" + strconv.Itoa(i%20)
		instance := "pod-" + strconv.Itoa(i) + ":8080"
		job := namespace + "/service-" + strconv.Itoa(i%100)
		t := &target{series: []labels.Labels{labels.FromStrings(
			"__name__", "target_info",
			"instance", instance,
			"job", job,
			"k8s_cluster_name", "cluster-1",
			"k8s_namespace_name", namespace,
			"k8s_node_name", "node-"+strconv.Itoa(i%numNodes),
			"k8s_pod_name", "pod-"+strconv.Itoa(i),
		)}}
		for _, route := range routes {
			for _, code := range statusCodes {
				t.series = append(t.series, labels.FromStrings(
					"__name__", "http_server_request_duration_seconds_count",
					"instance", instance,
					"job", job,
					"http_route", route,
					"http_status_code", code,
					"k8s_cluster_name", "cluster-1",
					"k8s_namespace_name", namespace,
				))
			}
		}
		t.refs = make([]storage.SeriesRef, len(t.series))
		targets = append(targets, t)
	}
	rng := rand.New(rand.NewSource(1))
	rng.Shuffle(len(targets), func(i, j int) { targets[i], targets[j] = targets[j], targets[i] })

	for ts := start; ts <= end; ts += interval {
		app := stor.AppenderV2(tb.Context())
		for _, t := range targets {
			for j, lset := range t.series {
				v := float64(ts / interval)
				if j == 0 {
					v = 1
				}
				ref, err := app.Append(t.refs[j], lset, 0, ts, v, nil, nil, storage.AOptions{})
				require.NoError(tb, err)
				t.refs[j] = ref
			}
		}
		require.NoError(tb, app.Commit())
	}
	stor.ForceHeadMMap()
}

// Helper function to generate target_info and http_server_request_duration_seconds_count series for info function benchmarking.
func generateInfoFunctionTestSeries(tb testing.TB, stor *teststorage.TestStorage, infoSeriesNum, interval, numIntervals int) {
	tb.Helper()

	ctx := context.Background()
	statusCodes := []string{"200", "400", "500"}

	// Generate target_info metrics with instance and job labels, and k8s_cluster_name label.
	// Generate http_server_request_duration_seconds_count metrics with instance and job labels, and http_status_code label.
	// the classic target_info metrics is gauge type.
	metrics := make([]labels.Labels, 0, infoSeriesNum+len(statusCodes))
	for i := range infoSeriesNum {
		clusterName := "us-east"
		if i >= infoSeriesNum/2 {
			clusterName = "eu-south"
		}
		metrics = append(metrics, labels.FromStrings(
			"__name__", "target_info",
			"instance", "instance"+strconv.Itoa(i),
			"job", "job"+strconv.Itoa(i),
			"k8s_cluster_name", clusterName,
		))
	}

	for _, statusCode := range statusCodes {
		metrics = append(metrics, labels.FromStrings(
			"__name__", "http_server_request_duration_seconds_count",
			"instance", "instance0",
			"job", "job0",
			"http_status_code", statusCode,
		))
	}

	// Append the generated metrics and samples to the storage.
	refs := make([]storage.SeriesRef, len(metrics))

	for i := range numIntervals {
		a := stor.AppenderV2(context.Background())
		ts := int64(i * interval)
		for j, metric := range metrics[:infoSeriesNum] {
			ref, _ := a.Append(refs[j], metric, 0, ts, 1, nil, nil, storage.AOptions{})
			refs[j] = ref
		}

		for j, metric := range metrics[infoSeriesNum:] {
			ref, _ := a.Append(refs[j+infoSeriesNum], metric, 0, ts, float64(i), nil, nil, storage.AOptions{})
			refs[j+infoSeriesNum] = ref
		}

		require.NoError(tb, a.Commit())
	}

	stor.ForceHeadMMap() // Ensure we have at most one head chunk for every series.
	stor.Compact(ctx)
}

func generateNativeHistogramSeries(app storage.AppenderV2, numSeries int) error {
	commonLabels := []string{labels.MetricName, "native_histogram_series", "foo", "bar"}
	series := make([][]*histogram.Histogram, numSeries)
	for i := range series {
		series[i] = tsdbutil.GenerateTestHistograms(2000)
	}
	higherSchemaHist := &histogram.Histogram{
		Schema: 3,
		PositiveSpans: []histogram.Span{
			{Offset: -5, Length: 2}, // -5 -4
			{Offset: 2, Length: 3},  // -1 0 1
			{Offset: 2, Length: 2},  // 4 5
		},
		PositiveBuckets: []int64{1, 2, -2, 1, -1, 0, 3},
		Count:           13,
	}
	for sid, histograms := range series {
		seriesLabels := labels.FromStrings(append(commonLabels, "h", strconv.Itoa(sid))...)
		for i := range histograms {
			ts := time.Unix(int64(i*15), 0).UnixMilli()
			if i == 0 {
				// Inject a histogram with a higher schema.
				if _, err := app.Append(0, seriesLabels, 0, ts, 0, higherSchemaHist, nil, storage.AOptions{}); err != nil {
					return err
				}
			}
			if _, err := app.Append(0, seriesLabels, 0, ts, 0, histograms[i], nil, storage.AOptions{}); err != nil {
				return err
			}
		}
	}

	return nil
}

func generateNativeHistogramCustomBucketsSeries(app storage.AppenderV2, numSeries int) error {
	commonLabels := []string{labels.MetricName, "native_histogram_custom_bucket_series", "foo", "bar"}
	series := make([][]*histogram.Histogram, numSeries)
	for i := range series {
		series[i] = tsdbutil.GenerateTestCustomBucketsHistograms(2000)
	}

	for sid, histograms := range series {
		seriesLabels := labels.FromStrings(append(commonLabels, "h", strconv.Itoa(sid))...)
		for i := range histograms {
			ts := time.Unix(int64(i*15), 0).UnixMilli()
			if _, err := app.Append(0, seriesLabels, 0, ts, 0, histograms[i], nil, storage.AOptions{}); err != nil {
				return err
			}
		}
	}

	return nil
}

func BenchmarkParser(b *testing.B) {
	cases := []string{
		"a",
		"metric",
		"1",
		"1 >= bool 1",
		"1 + 2/(3*1)",
		"foo or bar",
		"foo and bar unless baz or qux",
		"bar + on(foo) bla / on(baz, buz) group_right(test) blub",
		"foo / ignoring(test,blub) group_left(blub) bar",
		"foo - ignoring(test,blub) group_right(bar,foo) bar",
		`foo{a="b", foo!="bar", test=~"test", bar!~"baz"}`,
		`min_over_time(rate(foo{bar="baz"}[2s])[5m:])[4m:3s]`,
		"sum without(and, by, avg, count, alert, annotations)(some_metric) [30m:10s]",
		`sort_by_label(metric, "foo", "bar")`,
	}
	errCases := []string{
		"(",
		"}",
		"1 or 1",
		"1 or on(bar) foo",
		"foo unless on(bar) group_left(baz) bar",
		"test[5d] OFFSET 10s [10m:5s]",
	}

	for _, c := range cases {
		b.Run(c, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				testParser.ParseExpr(c)
			}
		})
	}
	for _, c := range cases {
		b.Run("preprocess "+c, func(b *testing.B) {
			expr, _ := testParser.ParseExpr(c)
			start, end := time.Now().Add(-time.Hour), time.Now()
			for b.Loop() {
				promql.PreprocessExpr(expr, start, end, 0)
			}
		})
	}
	for _, c := range errCases {
		name := fmt.Sprintf("%s (should fail)", c)
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				testParser.ParseExpr(c)
			}
		})
	}
}
