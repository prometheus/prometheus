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

package tsdb

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/index"
	"github.com/prometheus/prometheus/util/compression"
)

type benchAppendFunc func(b *testing.B, h *Head, ts int64, series []storage.Series, samplesPerAppend int64) storage.AppenderTransaction

func appendV2Float(b *testing.B, h *Head, ts int64, series []storage.Series, samplesPerAppend int64) storage.AppenderTransaction {
	var err error
	app := h.AppenderV2(b.Context())
	for _, s := range series {
		var ref storage.SeriesRef
		for sampleIndex := range samplesPerAppend {
			ref, err = app.Append(ref, s.Labels(), 0, ts+sampleIndex, float64(ts+sampleIndex), nil, nil, storage.AOptions{})
			require.NoError(b, err)
		}
	}
	return app
}

func appendV2FloatOrHistogramWithExemplars(b *testing.B, h *Head, ts int64, series []storage.Series, samplesPerAppend int64) storage.AppenderTransaction {
	var (
		err error
		ex  = make([]exemplar.Exemplar, 3)
	)

	app := h.AppenderV2(b.Context())
	for i, s := range series {
		var ref storage.SeriesRef
		for sampleIndex := range samplesPerAppend {
			aOpts := storage.AOptions{Exemplars: ex[:0]}

			// if i is even, append a sample, else append a histogram.
			if i%2 == 0 {
				// Every sample also has an exemplar attached.
				aOpts.Exemplars = append(aOpts.Exemplars, exemplar.Exemplar{
					Labels: labels.FromStrings("trace_id", strconv.Itoa(rand.Int())),
					Value:  rand.Float64(),
					Ts:     ts + sampleIndex,
				})
				ref, err = app.Append(ref, s.Labels(), 0, ts, float64(ts), nil, nil, aOpts)
				require.NoError(b, err)
				continue
			}
			h := &histogram.Histogram{
				Count:         7 + uint64(ts*5),
				ZeroCount:     2 + uint64(ts),
				ZeroThreshold: 0.001,
				Sum:           18.4 * rand.Float64(),
				Schema:        1,
				PositiveSpans: []histogram.Span{
					{Offset: 0, Length: 2},
					{Offset: 1, Length: 2},
				},
				PositiveBuckets: []int64{ts + 1, 1, -1, 0},
			}

			// Every histogram sample also has 3 exemplars attached.
			aOpts.Exemplars = append(aOpts.Exemplars,
				exemplar.Exemplar{
					Labels: labels.FromStrings("trace_id", strconv.Itoa(rand.Int())),
					Value:  rand.Float64(),
					Ts:     ts + sampleIndex,
				},
				exemplar.Exemplar{
					Labels: labels.FromStrings("trace_id", strconv.Itoa(rand.Int())),
					Value:  rand.Float64(),
					Ts:     ts + sampleIndex,
				},
				exemplar.Exemplar{
					Labels: labels.FromStrings("trace_id", strconv.Itoa(rand.Int())),
					Value:  rand.Float64(),
					Ts:     ts + sampleIndex,
				},
			)
			ref, err = app.Append(ref, s.Labels(), 0, ts, 0, h, nil, aOpts)
			require.NoError(b, err)
		}
	}
	return app
}

type appendCase struct {
	name       string
	appendFunc benchAppendFunc
	// If nonzero, enables out-of-order ingestion (with a WBL) and is the timestamp of an
	// initial in-order sample for each series, so the head max time is far ahead of
	// everything appended in the benchmark loop, making all those samples out-of-order.
	ooo int64
}

func appendCases() []appendCase {
	return []appendCase{
		{
			name:       "appender=v2/case=floats",
			appendFunc: appendV2Float,
		},
		{
			name:       "appender=v2/case=floatsHistogramsExemplars",
			appendFunc: appendV2FloatOrHistogramWithExemplars,
		},
		{
			name:       "appender=v2/case=floatsOOO",
			appendFunc: appendV2Float,
			// This is far past any timestamp the benchmark appends.
			ooo: int64(1) << 40,
		},
	}
}

/*
	export bench=append && go test \
	  -run '^$' -bench '^BenchmarkHeadAppender_AppendCommit$' \
	  -benchtime 5s -count 6 -cpu 2 -timeout 999m \
	  | tee ${bench}.txt
*/
func BenchmarkHeadAppender_AppendCommit(b *testing.B) {
	// NOTE(bwplotka): Previously we also had 1k and 10k series case. There is nothing
	// special happening in 100 vs 1k vs 10k, so let's save considerable amount of benchmark time
	// for quicker feedback. In return, we add more sample type cases.
	// Similarly, we removed the 2 sample in append case.
	//
	// TODO(bwplotka): This still takes ~6500s (~2h) for -benchtime 5s -count 6 to complete.
	// We might want to reduce the time bit more. 5s is really important as the slowest
	// case (appender=v1/case=floatsHistogramsExemplars/series=100/samples_per_append=100-2)
	// in 5s yields only 255 iters 23184892 ns/op. Perhaps -benchtime=300x would be better?
	seriesCounts := []int{10, 100}
	series := genSeries(100, 10, 0, 0) // Only using the generated labels.
	for _, appendCase := range appendCases() {
		for _, seriesCount := range seriesCounts {
			for _, samplesPerAppend := range []int64{1, 5, 100} {
				b.Run(fmt.Sprintf("%s/series=%d/samples_per_append=%d", appendCase.name, seriesCount, samplesPerAppend), func(b *testing.B) {
					opts := newTestHeadDefaultOptions(10000, false)
					opts.EnableExemplarStorage = true // We benchmark with exemplars, benchmark with them.
					// The window must cover the distance from the head max time down to the loop's timestamps.
					opts.OutOfOrderTimeWindow.Store(appendCase.ooo)
					h, _ := newTestHeadWithOptions(b, compression.None, opts)
					if appendCase.ooo != 0 {
						// Move the head max time ahead, so all appends in the benchmark loop are out-of-order.
						app := h.AppenderV2(b.Context())
						for _, s := range series[:seriesCount] {
							_, err := app.Append(0, s.Labels(), 0, appendCase.ooo, 0, nil, nil, storage.AOptions{})
							require.NoError(b, err)
						}
						require.NoError(b, app.Commit())
					}

					ts := int64(1000)

					// Init series, that's not what we're benchmarking here.
					app := appendCase.appendFunc(b, h, ts, series[:seriesCount], samplesPerAppend)
					require.NoError(b, app.Commit())
					ts += 1000 // should increment more than highest samplesPerAppend

					b.ReportAllocs()
					b.ResetTimer()

					for b.Loop() {
						app := appendCase.appendFunc(b, h, ts, series[:seriesCount], samplesPerAppend)
						require.NoError(b, app.Commit())
						ts += 1000 // should increment more than highest samplesPerAppend
					}
				})
			}
		}
	}
}

func BenchmarkHeadStripeSeriesCreate(b *testing.B) {
	chunkDir := b.TempDir()
	// Put a series, select it. GC it and then access it.
	opts := DefaultHeadOptions()
	opts.ChunkRange = 1000
	opts.ChunkDirRoot = chunkDir
	h, err := NewHead(nil, nil, nil, nil, opts, nil)
	require.NoError(b, err)
	defer h.Close()

	for i := 0; b.Loop(); i++ {
		h.getOrCreate(uint64(i), labels.FromStrings("a", strconv.Itoa(i)), false)
	}
}

func BenchmarkHeadStripeSeriesCreateParallel(b *testing.B) {
	for _, parallelism := range []int{1, 10, 100, 1000} {
		b.Run(fmt.Sprintf("goroutines-per-cpu=%d", parallelism), func(b *testing.B) {
			chunkDir := b.TempDir()
			opts := DefaultHeadOptions()
			opts.ChunkRange = 1000
			opts.ChunkDirRoot = chunkDir
			h, err := NewHead(nil, nil, nil, nil, opts, nil)
			require.NoError(b, err)
			defer h.Close()
			// Init orders the postings, as on a running head.
			require.NoError(b, h.Init(0))

			var count atomic.Int64

			b.ResetTimer()
			b.SetParallelism(parallelism)
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					i := count.Inc()
					h.getOrCreate(uint64(i), labels.FromStrings("a", strconv.Itoa(int(i)), "job", "bench"), false)
				}
			})
		})
	}
}

func BenchmarkHeadStripeSeriesCreate_PreCreationFailure(b *testing.B) {
	chunkDir := b.TempDir()
	// Put a series, select it. GC it and then access it.
	opts := DefaultHeadOptions()
	opts.ChunkRange = 1000
	opts.ChunkDirRoot = chunkDir

	// Mock the PreCreation() callback to fail on each series.
	opts.SeriesCallback = failingSeriesLifecycleCallback{}

	h, err := NewHead(nil, nil, nil, nil, opts, nil)
	require.NoError(b, err)
	defer h.Close()

	for i := 0; b.Loop(); i++ {
		h.getOrCreate(uint64(i), labels.FromStrings("a", strconv.Itoa(i)), false)
	}
}

type failingSeriesLifecycleCallback struct{}

func (failingSeriesLifecycleCallback) PreCreation(labels.Labels) error                     { return errors.New("failed") }
func (failingSeriesLifecycleCallback) PostCreation(labels.Labels)                          {}
func (failingSeriesLifecycleCallback) PostDeletion(map[chunks.HeadSeriesRef]labels.Labels) {}

func BenchmarkMmapHeadChunks(b *testing.B) {
	for _, seriesCount := range []int{1000, 10000, 100000} {
		for _, readyPct := range []float64{0.01, 0.1, 1.0} {
			readyCount := max(int(float64(seriesCount)*readyPct), 1)
			b.Run(fmt.Sprintf("series=%d/ready=%d", seriesCount, readyCount), func(b *testing.B) {
				db := newTestDB(b)
				db.DisableCompactions()
				chunkRange := DefaultBlockDuration

				// Create all series in batches.
				refs := make([]storage.SeriesRef, seriesCount)
				lblsPerSeries := make([]labels.Labels, seriesCount)
				ts := int64(0)
				const batchSize = 1000
				for batchStart := 0; batchStart < seriesCount; batchStart += batchSize {
					app := db.AppenderV2(b.Context())
					batchEnd := min(batchStart+batchSize, seriesCount)
					for i := batchStart; i < batchEnd; i++ {
						lbls := labels.FromStrings("__name__", "bench", "i", strconv.Itoa(i))
						lblsPerSeries[i] = lbls
						ref, err := app.Append(0, lbls, 0, ts, float64(i), nil, nil, storage.AOptions{})
						require.NoError(b, err)
						refs[i] = ref
					}
					require.NoError(b, app.Commit())
				}

				// Pick a random, spread-out set of series to make ready each iteration.
				// Using a Fisher-Yates shuffle prefix ensures coverage across stripes.
				rng := rand.New(rand.NewSource(42))
				perm := rng.Perm(seriesCount)
				readyIndices := perm[:readyCount]

				// makeReady appends a sample past the chunk range boundary to
				// trigger a new head chunk on each ready series. Two appends
				// suffice: one near the current ts, one past nextAt.
				makeReady := func() {
					ts++ // small increment for first sample
					app := db.AppenderV2(b.Context())
					for _, idx := range readyIndices {
						var err error
						refs[idx], err = app.Append(refs[idx], lblsPerSeries[idx], 0, ts, float64(ts), nil, nil, storage.AOptions{})
						require.NoError(b, err)
					}
					require.NoError(b, app.Commit())

					ts += chunkRange // jump past nextAt to force chunk cut
					app = db.AppenderV2(b.Context())
					for _, idx := range readyIndices {
						var err error
						refs[idx], err = app.Append(refs[idx], lblsPerSeries[idx], 0, ts, float64(ts), nil, nil, storage.AOptions{})
						require.NoError(b, err)
					}
					require.NoError(b, app.Commit())
				}

				makeReady()

				b.ResetTimer()
				b.ReportAllocs()

				for range b.N {
					db.ForceHeadMMap()
					b.StopTimer()
					makeReady()
					b.StartTimer()
				}
			})
		}
	}
}

// BenchmarkHeadAppenderV2_Append_OldST appends to long-running counters, whose start timestamp is
// older than the head's min valid time, so they get no zero sample.
func BenchmarkHeadAppenderV2_Append_OldST(b *testing.B) {
	series := genSeries(1000, 10, 0, 0) // Only using the generated labels.
	for _, zeroIngestion := range []bool{false, true} {
		b.Run(fmt.Sprintf("EnableSTAsZeroSample=%t", zeroIngestion), func(b *testing.B) {
			opts := newTestHeadDefaultOptions(DefaultBlockDuration, false)
			opts.ChunkDirRoot = b.TempDir()
			opts.EnableSTAsZeroSample = zeroIngestion
			// No WAL, so that the appender dominates the measurement.
			h, err := NewHead(nil, nil, nil, nil, opts, nil)
			require.NoError(b, err)
			b.Cleanup(func() {
				require.NoError(b, h.Close())
			})

			const st = 1
			ts := 10 * DefaultBlockDuration
			refs := make([]storage.SeriesRef, len(series))
			appendAll := func() {
				app := h.AppenderV2(b.Context())
				for i, s := range series {
					var err error
					refs[i], err = app.Append(refs[i], s.Labels(), st, ts, 1, nil, nil, storage.AOptions{})
					if err != nil {
						b.Fatal(err)
					}
				}
				if err := app.Commit(); err != nil {
					b.Fatal(err)
				}
				ts += 15_000
			}
			appendAll() // Moves the head's min valid time past st.

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				appendAll()
			}
		})
	}
}

func BenchmarkHeadSortedPostings(b *testing.B) {
	setupHead := func(b testing.TB, numSeries int) (*Head, []storage.SeriesRef) {
		b.Helper()

		opts := DefaultHeadOptions()
		opts.ChunkRange = 1000
		opts.ChunkDirRoot = b.TempDir()
		opts.EnableSharding = true
		h, err := NewHead(nil, nil, nil, nil, opts, nil)
		require.NoError(b, err)
		b.Cleanup(func() { require.NoError(b, h.Close()) })

		refs := make([]storage.SeriesRef, 0, numSeries)
		for i := range numSeries {
			lset := labels.FromStrings("const", "1", "unique", strconv.Itoa(i))
			s, _, err := h.getOrCreate(lset.Hash(), lset, false)
			require.NoError(b, err)
			refs = append(refs, storage.SeriesRef(s.ref))
		}
		return h, refs
	}

	for _, numSeries := range []int{100_000, 1_000_000} {
		b.Run(fmt.Sprintf("series=%d", numSeries), func(b *testing.B) {
			h, refs := setupHead(b, numSeries)
			ir := h.indexRange(math.MinInt64, math.MaxInt64)

			b.ReportAllocs()
			for b.Loop() {
				sp := ir.SortedPostings(b.Context(), index.NewListPostings(refs))
				for sp.Next() {
				}
				require.NoError(b, sp.Err())
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(refs)), "ns/series")
		})
	}

	// Input shaped like the sharded query pipeline: sort the output of
	// ShardedPostings for one shard.
	b.Run("series=1000000/postSharding", func(b *testing.B) {
		const numSeries = 1_000_000
		h, refs := setupHead(b, numSeries)
		ir := h.indexRange(math.MinInt64, math.MaxInt64)

		b.ReportAllocs()
		shard := uint64(0)
		for b.Loop() {
			sp := ir.SortedPostings(b.Context(), ir.ShardedPostings(b.Context(), index.NewListPostings(refs), shard%16, 16))
			for sp.Next() {
			}
			require.NoError(b, sp.Err())
			shard++
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(refs)), "ns/series")
	})

	// Production-shaped label sets: long shared prefixes mean every
	// comparison scans through the common bytes, unlike the quickly
	// diverging labels of the other variants.
	for _, numSeries := range []int{100_000, 1_000_000} {
		b.Run(fmt.Sprintf("series=%d/realisticLabels", numSeries), func(b *testing.B) {
			h, refs := setupHeadWithRealisticSeries(b, numSeries)
			ir := h.indexRange(math.MinInt64, math.MaxInt64)

			b.ReportAllocs()
			for b.Loop() {
				sp := ir.SortedPostings(b.Context(), index.NewListPostings(refs))
				for sp.Next() {
				}
				require.NoError(b, sp.Err())
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(refs)), "ns/series")
		})
	}
}

// setupHeadWithRealisticSeries returns a head with numSeries series shaped
// like Kubernetes container metrics: a dozen labels whose leading values are
// shared across all series (the shape of single-metric selects), diverging
// only at the instance/node/pod labels.
func setupHeadWithRealisticSeries(b testing.TB, numSeries int) (*Head, []storage.SeriesRef) {
	b.Helper()

	opts := DefaultHeadOptions()
	opts.ChunkRange = 1000
	opts.ChunkDirRoot = b.TempDir()
	opts.EnableSharding = true
	h, err := NewHead(nil, nil, nil, nil, opts, nil)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, h.Close()) })

	refs := make([]storage.SeriesRef, 0, numSeries)
	for i := range numSeries {
		lset := labels.FromStrings(
			"__name__", "container_network_transmit_bytes_total",
			"cluster", "prod-us-central-0-very-long-cluster-name",
			"container", "server",
			"endpoint", "https-metrics",
			"instance", fmt.Sprintf("10.128.%d.%d:10250", i/250%250, i%250),
			"job", "integrations/kubernetes/cadvisor",
			"metrics_path", "/metrics/cadvisor",
			"namespace", "very-long-production-namespace-name",
			"node", fmt.Sprintf("gke-prod-us-central-0-pool-1-%08d", i/8),
			"pod", fmt.Sprintf("server-deployment-7d4b9c8f6d-%05x", i),
			"prometheus", "monitoring/kube-prometheus-stack",
			"service", "kubelet",
		)
		s, _, err := h.getOrCreate(lset.Hash(), lset, false)
		require.NoError(b, err)
		refs = append(refs, storage.SeriesRef(s.ref))
	}
	return h, refs
}
