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
	"runtime"
	"testing"

	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
)

func makeBenchSeries(n int, startRef chunks.HeadSeriesRef, sharedLabel labels.Labels) []record.RefSeries {
	s := make([]record.RefSeries, n)
	for i := range n {
		s[i] = record.RefSeries{
			Ref:    startRef + chunks.HeadSeriesRef(i),
			Labels: sharedLabel,
		}
	}
	return s
}

func heapInuseAfterGC() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// BenchmarkQueueManagerSeriesStoreAndReset measures CPU, allocations, and
// retained heap before and after SeriesReset across contiguous churn,
// mixed 1% long-lived survivors, PRW2 metadata, and 90% relabel drops.
func BenchmarkQueueManagerSeriesStoreAndReset(b *testing.B) {
	const (
		numSegments  = 4
		seriesPerSeg = 50_000
		totalSeries  = numSegments * seriesPerSeg
	)
	// Reuse a single Labels backing string so retained heap measures only the
	// QueueManager series table overhead, not label string payloads.
	sharedLabel := labels.FromStrings("__name__", "http_requests_total", "job", "bench")
	dropLabel := labels.FromStrings("__name__", "drop_me", "job", "bench")

	dropRule := []*relabel.Config{{
		SourceLabels: model.LabelNames{"__name__"},
		Regex:        relabel.MustNewRegexp("drop_me"),
		Action:       relabel.Drop,
	}}

	b.Run("PRW1_ContiguousChurn", func(b *testing.B) {
		segBatches := make([][]record.RefSeries, numSegments)
		for seg := range numSegments {
			segBatches[seg] = makeBenchSeries(seriesPerSeg, chunks.HeadSeriesRef(seg*seriesPerSeg+1), sharedLabel)
		}

		var peakBytes, postResetBytes uint64
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			b.StopTimer()
			cfg := testDefaultQueueConfig()
			mcfg := config.DefaultMetadataConfig
			m := newTestQueueManager(b, cfg, mcfg, defaultFlushDeadline, NewNopWriteClient(), remoteapi.WriteV1MessageType)
			before := heapInuseAfterGC()
			b.StartTimer()

			for seg := range numSegments {
				m.StoreSeries(segBatches[seg], seg)
			}

			b.StopTimer()
			if afterPeak := heapInuseAfterGC(); afterPeak > before {
				peakBytes = afterPeak - before
			}
			b.StartTimer()

			// Evict all series from segments 0 and 1 (50% churn).
			m.SeriesReset(2)

			b.StopTimer()
			if afterReset := heapInuseAfterGC(); afterReset > before {
				postResetBytes = afterReset - before
			}
			runtime.KeepAlive(m)
			b.StartTimer()
		}
		b.ReportMetric(float64(peakBytes)/float64(totalSeries), "peak-B/series")
		b.ReportMetric(float64(postResetBytes)/float64(totalSeries/2), "post-reset-B/live")
	})

	b.Run("PRW1_Mixed1PctLongLived", func(b *testing.B) {
		allSeries := makeBenchSeries(totalSeries, 1, sharedLabel)
		survivors := make([]record.RefSeries, 0, totalSeries/100)
		for i := 0; i < totalSeries; i += 100 {
			survivors = append(survivors, allSeries[i])
		}

		var peakBytes, postResetBytes uint64
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			b.StopTimer()
			cfg := testDefaultQueueConfig()
			mcfg := config.DefaultMetadataConfig
			m := newTestQueueManager(b, cfg, mcfg, defaultFlushDeadline, NewNopWriteClient(), remoteapi.WriteV1MessageType)
			before := heapInuseAfterGC()
			b.StartTimer()

			m.StoreSeries(allSeries, 1)

			b.StopTimer()
			if afterPeak := heapInuseAfterGC(); afterPeak > before {
				peakBytes = afterPeak - before
			}
			b.StartTimer()

			m.UpdateSeriesSegment(survivors, 2)
			m.SeriesReset(2)

			b.StopTimer()
			if afterReset := heapInuseAfterGC(); afterReset > before {
				postResetBytes = afterReset - before
			}
			runtime.KeepAlive(m)
			b.StartTimer()
		}
		b.ReportMetric(float64(peakBytes)/float64(totalSeries), "peak-B/series")
		b.ReportMetric(float64(postResetBytes)/float64(len(survivors)), "post-reset-B/live")
	})

	b.Run("PRW2_WithMetadata", func(b *testing.B) {
		segBatches := make([][]record.RefSeries, numSegments)
		metaBatches := make([][]record.RefMetadata, numSegments)
		for seg := range numSegments {
			segBatches[seg] = makeBenchSeries(seriesPerSeg, chunks.HeadSeriesRef(seg*seriesPerSeg+1), sharedLabel)
			metaBatches[seg] = make([]record.RefMetadata, seriesPerSeg)
			for i := range seriesPerSeg {
				metaBatches[seg][i] = record.RefMetadata{
					Ref:  chunks.HeadSeriesRef(seg*seriesPerSeg + i + 1),
					Type: uint8(record.Counter),
					Unit: "seconds",
					Help: "bench help",
				}
			}
		}

		var peakBytes, postResetBytes uint64
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			b.StopTimer()
			cfg := testDefaultQueueConfig()
			mcfg := config.DefaultMetadataConfig
			m := newTestQueueManager(b, cfg, mcfg, defaultFlushDeadline, NewNopWriteClient(), remoteapi.WriteV2MessageType)
			before := heapInuseAfterGC()
			b.StartTimer()

			for seg := range numSegments {
				m.StoreSeries(segBatches[seg], seg)
				m.StoreMetadata(metaBatches[seg])
			}

			b.StopTimer()
			if afterPeak := heapInuseAfterGC(); afterPeak > before {
				peakBytes = afterPeak - before
			}
			b.StartTimer()

			m.SeriesReset(2)

			b.StopTimer()
			if afterReset := heapInuseAfterGC(); afterReset > before {
				postResetBytes = afterReset - before
			}
			runtime.KeepAlive(m)
			b.StartTimer()
		}
		b.ReportMetric(float64(peakBytes)/float64(totalSeries), "peak-B/series")
		b.ReportMetric(float64(postResetBytes)/float64(totalSeries/2), "post-reset-B/live")
	})

	b.Run("PRW1_Dropped90Pct", func(b *testing.B) {
		allSeries := make([]record.RefSeries, totalSeries)
		for i := range totalSeries {
			l := dropLabel
			if i%10 == 0 {
				l = sharedLabel
			}
			allSeries[i] = record.RefSeries{
				Ref:    chunks.HeadSeriesRef(i + 1),
				Labels: l,
			}
		}

		var peakBytes uint64
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			b.StopTimer()
			cfg := testDefaultQueueConfig()
			mcfg := config.DefaultMetadataConfig
			m := NewQueueManager(
				newQueueManagerMetrics(nil, "", ""),
				nil, nil, nil, b.TempDir(),
				newEWMARate(ewmaWeight, shardUpdateDuration),
				cfg, mcfg, labels.EmptyLabels(), dropRule,
				NewNopWriteClient(), defaultFlushDeadline, newPool(),
				nil, nil, false, false, false,
				remoteapi.WriteV1MessageType, remoteapi.WriteModeNone,
				nil, false, false,
			)
			before := heapInuseAfterGC()
			b.StartTimer()

			m.StoreSeries(allSeries, 1)

			b.StopTimer()
			if afterPeak := heapInuseAfterGC(); afterPeak > before {
				peakBytes = afterPeak - before
			}
			runtime.KeepAlive(m)
			b.StartTimer()
		}
		b.ReportMetric(float64(peakBytes)/float64(totalSeries), "peak-B/series")
	})

	b.Run("PRW1_SeriesResetOnly_50PctChurn", func(b *testing.B) {
		seg0 := makeBenchSeries(seriesPerSeg*2, 1, sharedLabel)
		seg1 := makeBenchSeries(seriesPerSeg*2, chunks.HeadSeriesRef(seriesPerSeg*2+1), sharedLabel)
		cfg := testDefaultQueueConfig()
		mcfg := config.DefaultMetadataConfig

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			b.StopTimer()
			m := newTestQueueManager(b, cfg, mcfg, defaultFlushDeadline, NewNopWriteClient(), remoteapi.WriteV1MessageType)
			m.StoreSeries(seg0, 1)
			m.StoreSeries(seg1, 2)
			b.StartTimer()

			m.SeriesReset(2)

			b.StopTimer()
			runtime.KeepAlive(m)
			b.StartTimer()
		}
	})
}

func BenchmarkQueueManagerUpdateSeriesSegment(b *testing.B) {
	const totalSeries = 200_000
	sharedLabel := labels.FromStrings("__name__", "http_requests_total", "job", "bench")
	allSeries := makeBenchSeries(totalSeries, 1, sharedLabel)
	cfg := testDefaultQueueConfig()
	mcfg := config.DefaultMetadataConfig

	m := newTestQueueManager(b, cfg, mcfg, defaultFlushDeadline, NewNopWriteClient(), remoteapi.WriteV1MessageType)
	m.StoreSeries(allSeries, 0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		m.UpdateSeriesSegment(allSeries, i+1)
	}
}
