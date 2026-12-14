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
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"

	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
)

func newTestUniqueSeriesQueueManager(
	t testing.TB,
	cfg config.QueueConfig,
	relabelCfgs []*relabel.Config,
	c WriteClient,
	protoMsg remoteapi.WriteMessageType,
	mode remoteapi.WriteMode,
	sendExemplars, sendNativeHistograms, convertNHCBToClassic bool,
) (*QueueManager, *queueManagerMetrics) {
	t.Helper()
	metrics := newQueueManagerMetrics(nil, "", "")
	m := NewQueueManager(
		metrics,
		nil,
		nil,
		nil,
		t.TempDir(),
		newEWMARate(ewmaWeight, shardUpdateDuration),
		cfg,
		config.DefaultMetadataConfig,
		labels.EmptyLabels(),
		relabelCfgs,
		c,
		defaultFlushDeadline,
		newPool(),
		newHighestTimestampMetric(),
		nil,
		sendExemplars,
		sendNativeHistograms,
		false,
		protoMsg,
		mode,
		record.NewBuffersPool(),
		false,
		convertNHCBToClassic,
		-1,
		false,
	)
	return m, metrics
}

func assertUniqueSeriesPerRequest(t *testing.T, c *TestWriteClient, protoMsg remoteapi.WriteMessageType) (reqCount int) {
	t.Helper()
	c.mtx.Lock()
	defer c.mtx.Unlock()

	b := labels.NewScratchBuilder(4)
	switch protoMsg {
	case remoteapi.WriteV1MessageType:
		require.NotEmpty(t, c.receivedV1Requests)
		for reqIdx, req := range c.receivedV1Requests {
			seen := make(map[string]struct{}, len(req.Timeseries))
			for _, ts := range req.Timeseries {
				id := ts.ToLabels(&b, nil).String()
				_, dup := seen[id]
				require.False(t, dup, "v1 request %d contained duplicate series %s", reqIdx, id)
				seen[id] = struct{}{}
			}
		}
		return len(c.receivedV1Requests)
	case remoteapi.WriteV2MessageType:
		require.NotEmpty(t, c.receivedV2Requests)
		for reqIdx, req := range c.receivedV2Requests {
			seen := make(map[string]struct{}, len(req.Timeseries))
			for _, ts := range req.Timeseries {
				lbls, err := ts.ToLabels(&b, req.Symbols)
				require.NoError(t, err)
				id := lbls.String()
				_, dup := seen[id]
				require.False(t, dup, "v2 request %d contained duplicate series %s", reqIdx, id)
				seen[id] = struct{}{}
			}
		}
		return len(c.receivedV2Requests)
	default:
		t.Fatalf("unexpected protoMsg %q", protoMsg)
		return 0
	}
}

func TestQueueUniqueSeriesPerSend(t *testing.T) {
	t.Parallel()

	s1 := labels.FromStrings("__name__", "m1", "instance", "a")
	s2 := labels.FromStrings("__name__", "m2", "instance", "a")
	staleVal := math.Float64frombits(value.StaleNaN)

	t.Run("flushes open batch on duplicate and preserves order", func(t *testing.T) {
		t.Parallel()

		q := newQueue(10, 40, true, remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST)
		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 1000, value: 1, sType: tSample}))
		require.True(t, q.Append(timeSeries{seriesLabels: s2, timestamp: 1000, value: 2, sType: tSample}))
		require.Empty(t, q.Chan())

		// Second sample for s1 flushes [s1@1000, s2@1000] and starts a new batch with s1@2000.
		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 2000, value: 3, sType: tSample}))
		require.Len(t, q.Chan(), 1)

		b1 := <-q.Chan()
		require.Len(t, b1, 2)
		require.Equal(t, int64(1000), b1[0].timestamp)
		require.Equal(t, int64(1000), b1[1].timestamp)
		q.ReturnForReuse(b1)

		b2 := q.Batch()
		require.Len(t, b2, 1)
		require.Equal(t, int64(2000), b2[0].timestamp)
		require.Equal(t, s1, b2[0].seriesLabels)
		q.ReturnForReuse(b2)
	})

	t.Run("backpressure when batchQueue is full leaves open batch intact", func(t *testing.T) {
		t.Parallel()

		// capacity == batchSize creates a 1-slot batchQueue channel.
		q := newQueue(4, 4, true, remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST)

		// Fill batch 1 (flushed when s1@2000 arrives) into the single channel slot.
		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 1000, value: 1, sType: tSample}))
		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 2000, value: 2, sType: tSample}))
		require.Len(t, q.Chan(), 1)

		// Now batchQueue is full and open batch holds [s1@2000].
		// Appending s1@3000 must fail without mutating the open batch or seenSeries.
		require.False(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 3000, value: 3, sType: tSample}))
		// Appending a distinct series s2@2000 still succeeds into the open batch.
		require.True(t, q.Append(timeSeries{seriesLabels: s2, timestamp: 2000, value: 20, sType: tSample}))
		// Retrying s1@3000 while batchQueue is still full still fails.
		require.False(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 3000, value: 3, sType: tSample}))

		// Drain batch 1 from batchQueue; retry of s1@3000 now flushes [s1@2000, s2@2000].
		b1 := <-q.Chan()
		require.Len(t, b1, 1)
		require.Equal(t, int64(1000), b1[0].timestamp)
		q.ReturnForReuse(b1)

		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 3000, value: 3, sType: tSample}))
		b2 := <-q.Chan()
		require.Len(t, b2, 2)
		require.Equal(t, int64(2000), b2[0].timestamp)
		require.Equal(t, int64(2000), b2[1].timestamp)
		q.ReturnForReuse(b2)

		b3 := q.Batch()
		require.Len(t, b3, 1)
		require.Equal(t, int64(3000), b3[0].timestamp)
		q.ReturnForReuse(b3)
	})

	t.Run("Batch timer flush clears seenSeries", func(t *testing.T) {
		t.Parallel()

		q := newQueue(10, 40, true, remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST)
		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 1000, value: 1, sType: tSample}))
		b1 := q.Batch()
		require.Len(t, b1, 1)
		q.ReturnForReuse(b1)

		// Next append for s1 must not flush an empty batch.
		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 2000, value: 2, sType: tSample}))
		require.Empty(t, q.Chan())
		b2 := q.Batch()
		require.Len(t, b2, 1)
		require.Equal(t, int64(2000), b2[0].timestamp)
		q.ReturnForReuse(b2)
	})

	t.Run("max_samples_per_send=1 handles backpressure rollback", func(t *testing.T) {
		t.Parallel()

		q := newQueue(1, 1, true, remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST)
		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 1000, value: 1, sType: tSample}))
		require.Len(t, q.Chan(), 1)
		// Channel full -> rollback must keep queue empty and allow retry once drained.
		require.False(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 2000, value: 2, sType: tSample}))
		b1 := <-q.Chan()
		require.Len(t, b1, 1)
		q.ReturnForReuse(b1)

		require.True(t, q.Append(timeSeries{seriesLabels: s1, timestamp: 2000, value: 2, sType: tSample}))
		b2 := <-q.Chan()
		require.Len(t, b2, 1)
		require.Equal(t, int64(2000), b2[0].timestamp)
		q.ReturnForReuse(b2)
	})

	t.Run("exemplar and stale interactions by protocol and mode", func(t *testing.T) {
		t.Parallel()

		live := timeSeries{seriesLabels: s1, timestamp: 1000, value: 1, sType: tSample}
		live2 := timeSeries{seriesLabels: s1, timestamp: 2000, value: 2, sType: tSample}
		stale := timeSeries{seriesLabels: s1, timestamp: 1500, value: staleVal, sType: tSample}
		ex1 := timeSeries{seriesLabels: s1, timestamp: 1000, value: 1, exemplarLabels: labels.FromStrings("trace_id", "1"), sType: tExemplar}
		ex2 := timeSeries{seriesLabels: s1, timestamp: 1001, value: 1, exemplarLabels: labels.FromStrings("trace_id", "2"), sType: tExemplar}

		for _, tc := range []struct {
			name          string
			protoMsg      remoteapi.WriteMessageType
			mode          remoteapi.WriteMode
			items         []timeSeries
			wantBatchLens []int
		}{
			{
				name:          "v1/sample_then_exemplar_splits",
				protoMsg:      remoteapi.WriteV1MessageType,
				mode:          remoteapi.WriteModeNone,
				items:         []timeSeries{live, ex1},
				wantBatchLens: []int{1, 1},
			},
			{
				name:          "v2_stateless_st/sample_and_exemplars_coalesce_then_next_sample_splits",
				protoMsg:      remoteapi.WriteV2MessageType,
				mode:          remoteapi.WriteModeStatelessST,
				items:         []timeSeries{live, ex1, ex2, live2},
				wantBatchLens: []int{3, 1},
			},
			{
				name:          "v2_stateless_st/exemplar_before_sample_coalesces",
				protoMsg:      remoteapi.WriteV2MessageType,
				mode:          remoteapi.WriteModeStatelessST,
				items:         []timeSeries{ex1, live, live2},
				wantBatchLens: []int{2, 1},
			},
			{
				name:          "v2_none/live_and_exemplars_coalesce",
				protoMsg:      remoteapi.WriteV2MessageType,
				mode:          remoteapi.WriteModeNone,
				items:         []timeSeries{live, ex1, ex2, live2},
				wantBatchLens: []int{3, 1},
			},
			{
				name:          "v2_none/exemplar_before_live_coalesces",
				protoMsg:      remoteapi.WriteV2MessageType,
				mode:          remoteapi.WriteModeNone,
				items:         []timeSeries{ex1, live, live2},
				wantBatchLens: []int{2, 1},
			},
			{
				name:          "v2_none/two_detached_exemplars_split",
				protoMsg:      remoteapi.WriteV2MessageType,
				mode:          remoteapi.WriteModeNone,
				items:         []timeSeries{ex1, ex2},
				wantBatchLens: []int{1, 1},
			},
			{
				name:          "v2_none/stale_then_exemplar_splits",
				protoMsg:      remoteapi.WriteV2MessageType,
				mode:          remoteapi.WriteModeNone,
				items:         []timeSeries{stale, ex1},
				wantBatchLens: []int{1, 1},
			},
			{
				name:          "v2_none/exemplar_then_stale_splits",
				protoMsg:      remoteapi.WriteV2MessageType,
				mode:          remoteapi.WriteModeNone,
				items:         []timeSeries{ex1, stale},
				wantBatchLens: []int{1, 1},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				q := newQueue(10, 100, true, tc.protoMsg, tc.mode)
				for _, item := range tc.items {
					require.True(t, q.Append(item))
				}
				var gotLens []int
				for len(q.Chan()) > 0 {
					b := <-q.Chan()
					gotLens = append(gotLens, len(b))
					q.ReturnForReuse(b)
				}
				if b := q.Batch(); len(b) > 0 {
					gotLens = append(gotLens, len(b))
					q.ReturnForReuse(b)
				}
				require.Equal(t, tc.wantBatchLens, gotLens)
			})
		}
	})
}

func TestQueueManagerUniqueSeriesPerSendBacklogCatchUp(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		protoMsg remoteapi.WriteMessageType
		mode     remoteapi.WriteMode
	}{
		{name: "v1", protoMsg: remoteapi.WriteV1MessageType, mode: remoteapi.WriteModeNone},
		{name: "v2_none", protoMsg: remoteapi.WriteV2MessageType, mode: remoteapi.WriteModeNone},
		{name: "v2_stateless_st", protoMsg: remoteapi.WriteV2MessageType, mode: remoteapi.WriteModeStatelessST},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const (
				numFloatSeries = 12
				numHistSeries  = 4
				numFloatHists  = 4
				numScrapes     = 5
			)

			// Long deadline and max_samples_per_send=200 > total points per scrape (20)
			// so default batching packs all 5 catch-up scrapes into a single request.
			cfg := testDefaultQueueConfig()
			cfg.MinShards = 1
			cfg.MaxShards = 1
			cfg.MaxSamplesPerSend = 200
			cfg.Capacity = 1000
			cfg.BatchSendDeadline = model.Duration(time.Minute)
			cfg.UniqueSeriesPerSend = true

			c := NewTestWriteClient(tc.protoMsg)
			m, _ := newTestUniqueSeriesQueueManager(t, cfg, nil, c, tc.protoMsg, tc.mode, false, true, false)

			var (
				series          []record.RefSeries
				meta            []record.RefMetadata
				samples         []record.RefSample
				histograms      []record.RefHistogramSample
				floatHistograms []record.RefFloatHistogramSample
			)
			totalSeries := numFloatSeries + numHistSeries + numFloatHists
			for i := range totalSeries {
				ref := chunks.HeadSeriesRef(i)
				series = append(series, record.RefSeries{
					Ref:    ref,
					Labels: labels.FromStrings("__name__", fmt.Sprintf("metric_%d", i), "job", "app", "instance", "10.0.0.1:8080"),
				})
				mType := record.GetMetricType(model.MetricTypeCounter)
				if i >= numFloatSeries {
					mType = record.GetMetricType(model.MetricTypeHistogram)
				}
				meta = append(meta, record.RefMetadata{Ref: ref, Type: mType, Help: "test metric"})
			}

			baseHist := &histogram.Histogram{
				Count:           5,
				ZeroCount:       1,
				Sum:             12.5,
				ZeroThreshold:   0.001,
				Schema:          0,
				PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
				PositiveBuckets: []int64{2, 0},
			}

			var st int64
			if tc.protoMsg == remoteapi.WriteV2MessageType {
				st = 5_000
			}
			for scrape := range numScrapes {
				ts := int64(10_000 + scrape*30_000)
				for i := range numFloatSeries {
					samples = append(samples, record.RefSample{
						Ref: chunks.HeadSeriesRef(i),
						ST:  st,
						T:   ts,
						V:   float64(scrape + 1),
					})
				}
				for i := range numHistSeries {
					h := baseHist.Copy()
					h.Count += uint64(scrape)
					histograms = append(histograms, record.RefHistogramSample{
						Ref: chunks.HeadSeriesRef(numFloatSeries + i),
						ST:  st,
						T:   ts,
						H:   h,
					})
				}
				for i := range numFloatHists {
					fh := baseHist.ToFloat(nil)
					fh.Count += float64(scrape)
					floatHistograms = append(floatHistograms, record.RefFloatHistogramSample{
						Ref: chunks.HeadSeriesRef(numFloatSeries + numHistSeries + i),
						ST:  st,
						T:   ts,
						FH:  fh,
					})
				}
			}

			m.StoreSeries(series, 0)
			if tc.protoMsg == remoteapi.WriteV2MessageType {
				m.StoreMetadata(meta)
			}
			c.expectSamples(samples, series)
			c.expectHistograms(histograms, series)
			c.expectFloatHistograms(floatHistograms, series)

			m.Start()
			stop := sync.OnceFunc(m.Stop)
			t.Cleanup(stop)

			// Interleave scrapes in WAL order (as seen during catch-up after downtime).
			for scrape := range numScrapes {
				fStart := scrape * numFloatSeries
				hStart := scrape * numHistSeries
				fhStart := scrape * numFloatHists
				require.True(t, m.Append(samples[fStart:fStart+numFloatSeries]))
				require.True(t, m.AppendHistograms(histograms[hStart:hStart+numHistSeries]))
				require.True(t, m.AppendFloatHistograms(floatHistograms[fhStart:fhStart+numFloatHists]))
			}
			// Trigger final batch flush via Stop rather than waiting for BatchSendDeadline.
			stop()

			c.waitForExpectedData(t, 5*time.Second)
			reqCount := assertUniqueSeriesPerRequest(t, c, tc.protoMsg)
			require.Equal(t, numScrapes, reqCount, "expected one request per catch-up scrape")
		})
	}

	t.Run("default packs duplicates in catch-up", func(t *testing.T) {
		t.Parallel()

		cfg := testDefaultQueueConfig()
		cfg.MinShards = 1
		cfg.MaxShards = 1
		cfg.MaxSamplesPerSend = 200
		cfg.BatchSendDeadline = model.Duration(time.Minute)

		c := NewTestWriteClient(remoteapi.WriteV2MessageType)
		m, _ := newTestUniqueSeriesQueueManager(t, cfg, nil, c, remoteapi.WriteV2MessageType, remoteapi.WriteModeNone, false, false, false)

		series := []record.RefSeries{
			{Ref: 0, Labels: labels.FromStrings("__name__", "m0")},
			{Ref: 1, Labels: labels.FromStrings("__name__", "m1")},
		}
		samples := []record.RefSample{
			{Ref: 0, T: 1000, V: 1},
			{Ref: 1, T: 1000, V: 2},
			{Ref: 0, T: 2000, V: 3},
			{Ref: 1, T: 2000, V: 4},
		}
		m.StoreSeries(series, 0)
		c.expectSamples(samples, series)
		m.Start()
		stop := sync.OnceFunc(m.Stop)
		t.Cleanup(stop)
		require.True(t, m.Append(samples))
		stop()

		c.waitForExpectedData(t, 5*time.Second)
		c.mtx.Lock()
		defer c.mtx.Unlock()
		require.Len(t, c.receivedV2Requests, 1)
		require.Len(t, c.receivedV2Requests[0].Timeseries, 4)
	})
}

func TestQueueManagerUniqueSeriesPerSendExemplarCoalescing(t *testing.T) {
	t.Parallel()

	cfg := testDefaultQueueConfig()
	cfg.MinShards = 1
	cfg.MaxShards = 1
	cfg.MaxSamplesPerSend = 200
	cfg.BatchSendDeadline = model.Duration(time.Minute)
	cfg.UniqueSeriesPerSend = true

	c := NewTestWriteClient(remoteapi.WriteV2MessageType)
	m, _ := newTestUniqueSeriesQueueManager(t, cfg, nil, c, remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST, true, true, false)

	series := []record.RefSeries{
		{Ref: 0, Labels: labels.FromStrings("__name__", "req_duration_seconds", "job", "api")},
		{Ref: 1, Labels: labels.FromStrings("__name__", "req_total", "job", "api")},
	}
	m.StoreSeries(series, 0)
	m.StoreMetadata([]record.RefMetadata{
		{Ref: 0, Type: record.GetMetricType(model.MetricTypeHistogram), Help: "latency"},
		{Ref: 1, Type: record.GetMetricType(model.MetricTypeCounter), Help: "requests"},
	})

	h := &histogram.Histogram{
		Count:           5,
		ZeroCount:       1,
		Sum:             10,
		ZeroThreshold:   0.001,
		Schema:          0,
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
		PositiveBuckets: []int64{4},
	}

	const numScrapes = 3
	var (
		histograms []record.RefHistogramSample
		samples    []record.RefSample
		exemplars  []record.RefExemplar
	)
	for s := range numScrapes {
		ts := int64(10_000 + s*30_000)
		hc := h.Copy()
		hc.Count += uint64(s)
		histograms = append(histograms, record.RefHistogramSample{Ref: 0, ST: 5_000, T: ts, H: hc})
		samples = append(samples, record.RefSample{Ref: 1, ST: 5_000, T: ts, V: float64(s + 1)})
		exemplars = append(exemplars, record.RefExemplar{
			Ref:    0,
			T:      ts,
			V:      0.42,
			Labels: labels.FromStrings("trace_id", fmt.Sprintf("trace-%d", s)),
		})
	}
	c.expectHistograms(histograms, series)
	c.expectSamples(samples, series)
	c.expectExemplars(exemplars, series)

	m.Start()
	stop := sync.OnceFunc(m.Stop)
	t.Cleanup(stop)
	for s := range numScrapes {
		require.True(t, m.AppendHistograms(histograms[s:s+1]))
		require.True(t, m.Append(samples[s:s+1]))
		require.True(t, m.AppendExemplars(exemplars[s:s+1]))
	}
	stop()

	c.waitForExpectedData(t, 5*time.Second)
	reqCount := assertUniqueSeriesPerRequest(t, c, remoteapi.WriteV2MessageType)
	require.Equal(t, numScrapes, reqCount)

	c.mtx.Lock()
	defer c.mtx.Unlock()
	for i, req := range c.receivedV2Requests {
		require.Len(t, req.Timeseries, 2, "request %d should coalesce exemplar onto histogram series", i)
		require.Len(t, req.Timeseries[0].Histograms, 1)
		require.Len(t, req.Timeseries[0].Exemplars, 1)
	}
}

func TestQueueManagerUniqueSeriesPerSendNHCBConversion(t *testing.T) {
	t.Parallel()

	cfg := testDefaultQueueConfig()
	cfg.MinShards = 1
	cfg.MaxShards = 1
	cfg.MaxSamplesPerSend = 200
	cfg.BatchSendDeadline = model.Duration(time.Minute)
	cfg.UniqueSeriesPerSend = true

	c := NewTestWriteClient(remoteapi.WriteV2MessageType)
	m, _ := newTestUniqueSeriesQueueManager(t, cfg, nil, c, remoteapi.WriteV2MessageType, remoteapi.WriteModeNone, false, false, true)

	series := []record.RefSeries{
		{Ref: 0, Labels: labels.FromStrings("__name__", "http_latency", "job", "api")},
	}
	m.StoreSeries(series, 0)

	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		Count:           5,
		Sum:             1.2,
		CustomValues:    []float64{0.1, 0.5},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
		PositiveBuckets: []int64{1, 1, 0},
	}
	require.NoError(t, nhcb.Validate())

	m.Start()
	stop := sync.OnceFunc(m.Stop)
	t.Cleanup(stop)
	// Two scrapes of one NHCB (each expands to 3 _bucket + _count + _sum = 5 distinct classic series).
	require.True(t, m.AppendHistograms([]record.RefHistogramSample{
		{Ref: 0, ST: 5_000, T: 10_000, H: nhcb.Copy()},
		{Ref: 0, ST: 5_000, T: 40_000, H: nhcb.Copy()},
	}))
	stop()

	reqCount := assertUniqueSeriesPerRequest(t, c, remoteapi.WriteV2MessageType)
	// All 5 expanded classic series from scrape 1 must stay in request 1, and scrape 2 in request 2.
	require.Equal(t, 2, reqCount)
	c.mtx.Lock()
	defer c.mtx.Unlock()
	require.Len(t, c.receivedV2Requests[0].Timeseries, 5)
	require.Len(t, c.receivedV2Requests[1].Timeseries, 5)
}

func TestQueueManagerUniqueSeriesPerSendRelabelCollision(t *testing.T) {
	t.Parallel()

	cfg := testDefaultQueueConfig()
	cfg.MinShards = 4
	cfg.MaxShards = 4
	cfg.MaxSamplesPerSend = 200
	cfg.BatchSendDeadline = model.Duration(time.Minute)
	cfg.ShardByLabels = model.LabelNames{"job"}
	cfg.UniqueSeriesPerSend = true

	// Drop the distinguishing pod label so ref 0 and ref 1 collide to identical
	// labels on the same shard. Keying seenSeries by seriesLabels.Hash() splits them.
	relabelCfgs := []*relabel.Config{{
		Action: relabel.LabelDrop,
		Regex:  relabel.MustNewRegexp("pod"),
	}}

	c := NewTestWriteClient(remoteapi.WriteV2MessageType)
	m, _ := newTestUniqueSeriesQueueManager(t, cfg, relabelCfgs, c, remoteapi.WriteV2MessageType, remoteapi.WriteModeNone, false, false, false)

	series := []record.RefSeries{
		{Ref: 0, Labels: labels.FromStrings("__name__", "up", "job", "api", "pod", "a")},
		{Ref: 1, Labels: labels.FromStrings("__name__", "up", "job", "api", "pod", "b")},
	}
	m.StoreSeries(series, 0)

	m.Start()
	stop := sync.OnceFunc(m.Stop)
	t.Cleanup(stop)
	require.True(t, m.Append([]record.RefSample{
		{Ref: 0, T: 10_000, V: 1},
		{Ref: 1, T: 10_000, V: 1},
	}))
	stop()

	reqCount := assertUniqueSeriesPerRequest(t, c, remoteapi.WriteV2MessageType)
	require.Equal(t, 2, reqCount)
}

func TestWriteStorageApplyConfigUniqueSeriesPerSendReload(t *testing.T) {
	t.Parallel()

	s := NewWriteStorage(nil, nil, t.TempDir(), defaultFlushDeadline, nil, false, false, false, false)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	rw := baseRemoteWriteConfig("http://test-storage.com")
	conf := &config.Config{
		GlobalConfig:       config.DefaultGlobalConfig,
		RemoteWriteConfigs: []*config.RemoteWriteConfig{rw},
	}
	require.NoError(t, s.ApplyConfig(conf))
	require.Len(t, s.queues, 1)
	for _, q := range s.queues {
		require.False(t, q.cfg.UniqueSeriesPerSend)
	}

	rwUpdated := baseRemoteWriteConfig("http://test-storage.com")
	rwUpdated.QueueConfig.UniqueSeriesPerSend = true
	conf.RemoteWriteConfigs = []*config.RemoteWriteConfig{rwUpdated}
	require.NoError(t, s.ApplyConfig(conf))
	require.Len(t, s.queues, 1)
	for _, q := range s.queues {
		require.True(t, q.cfg.UniqueSeriesPerSend)
	}
}

// Recommended CLI invocation:
//
//	export bench=queueAppendUniqueSeries && go test ./storage/remote/... \
//		-run '^$' -bench '^BenchmarkQueueAppendUniqueSeriesPerSend$' \
//		-benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem \
//		| tee ${bench}.txt
func BenchmarkQueueAppendUniqueSeriesPerSend(b *testing.B) {
	const batchSize = 200

	distinct := make([]timeSeries, batchSize)
	for i := range distinct {
		distinct[i] = timeSeries{
			seriesLabels: labels.FromStrings(
				"__name__", "http_requests_total",
				"job", "api",
				"instance", "10.0.0.1:8080",
				"series", strconv.Itoa(i),
			),
			timestamp: 1_700_000_000_000,
			value:     float64(i),
			sType:     tSample,
		}
	}

	// Simulate 4 back-to-back catch-up scrapes of 50 series (200 samples total).
	const catchUpSeries = 50
	catchUp := make([]timeSeries, 0, batchSize)
	for scrape := range batchSize / catchUpSeries {
		for i := range catchUpSeries {
			ts := distinct[i]
			ts.timestamp += int64(scrape * 30_000)
			catchUp = append(catchUp, ts)
		}
	}

	for _, pattern := range []struct {
		name  string
		items []timeSeries
	}{
		{name: "distinct", items: distinct},
		{name: "catchup", items: catchUp},
	} {
		for _, unique := range []bool{false, true} {
			b.Run(fmt.Sprintf("pattern=%s/unique=%t", pattern.name, unique), func(b *testing.B) {
				q := newQueue(batchSize, batchSize*8, unique, remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST)
				// Warm batchPool and seenSeries so steady-state iterations measure queue.Append without cold-start allocs.
				for _, item := range pattern.items {
					if !q.Append(item) {
						b.Fatal("unexpected queue full")
					}
				}
				for len(q.Chan()) > 0 {
					q.ReturnForReuse(<-q.Chan())
				}
				q.ReturnForReuse(q.Batch())

				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					for _, item := range pattern.items {
						if !q.Append(item) {
							b.Fatal("unexpected queue full")
						}
					}
					for len(q.Chan()) > 0 {
						q.ReturnForReuse(<-q.Chan())
					}
					q.ReturnForReuse(q.Batch())
				}
			})
		}
	}
}
