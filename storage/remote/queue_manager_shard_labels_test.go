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
	"strconv"
	"testing"
	"time"

	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/util/compression"
)

func newTestShardLabelsQueueManager(
	t testing.TB,
	cfg config.QueueConfig,
	extLabels labels.Labels,
	relabelCfgs []*relabel.Config,
	c WriteClient,
	protoMsg remoteapi.WriteMessageType,
	sendExemplars, sendNativeHistograms, convertNHCBToClassic bool,
) *QueueManager {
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
		extLabels,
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
		remoteapi.WriteModeNone,
		record.NewBuffersPool(),
		false,
		convertNHCBToClassic,
	)
	return m
}

func TestQueueManagerShardByLabelsRouting(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		shardByLabels model.LabelNames
		groupKey      func(lbls labels.Labels) string
	}{
		{
			name:          "single_label=job",
			shardByLabels: model.LabelNames{"job"},
			groupKey:      func(lbls labels.Labels) string { return lbls.Get("job") },
		},
		{
			name:          "multi_label=job_instance",
			shardByLabels: model.LabelNames{"job", "instance"},
			groupKey:      func(lbls labels.Labels) string { return lbls.Get("job") + "|" + lbls.Get("instance") },
		},
		{
			name:          "unsorted_and_duplicate_labels",
			shardByLabels: model.LabelNames{"instance", "job", "instance"},
			groupKey:      func(lbls labels.Labels) string { return lbls.Get("job") + "|" + lbls.Get("instance") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := testDefaultQueueConfig()
			cfg.MinShards = 16
			cfg.MaxShards = 16
			cfg.ShardByLabels = tc.shardByLabels

			m := newTestShardLabelsQueueManager(t, cfg, labels.EmptyLabels(), nil, NewNopWriteClient(), remoteapi.WriteV2MessageType, true, true, false)

			// Interleave HeadSeriesRef values across jobs and instances so default
			// ref-based sharding would scatter every group across shards.
			var series []record.RefSeries
			var ref chunks.HeadSeriesRef
			for metricIdx := range 8 {
				for jobIdx := range 4 {
					for instIdx := range 4 {
						ref++
						series = append(series, record.RefSeries{
							Ref: ref,
							Labels: labels.FromStrings(
								"__name__", fmt.Sprintf("http_requests_total_%d", metricIdx),
								"job", fmt.Sprintf("job-%d", jobIdx),
								"instance", fmt.Sprintf("10.0.0.%d:8080", instIdx),
							),
						})
					}
				}
			}

			m.StoreSeries(series, 0)
			require.Len(t, m.seriesShardKeys, len(series))

			// All series sharing the same shard label values must receive the exact same shard key.
			groupShardKeys := make(map[string]uint64)
			distinctKeys := make(map[uint64]struct{})
			for _, s := range series {
				key := m.seriesShardKeys[s.Ref]
				gk := tc.groupKey(s.Labels)
				if prev, ok := groupShardKeys[gk]; ok {
					require.Equal(t, prev, key, "series in group %q must share shard key", gk)
				} else {
					groupShardKeys[gk] = key
				}
				distinctKeys[key] = struct{}{}
			}
			// Distinct label groups should hash to distinct shard keys.
			require.Len(t, distinctKeys, len(groupShardKeys))

			// Verify order-insensitivity against sorted canonical labels.
			if tc.name == "unsorted_and_duplicate_labels" {
				canonCfg := cfg
				canonCfg.ShardByLabels = model.LabelNames{"job", "instance"}
				canon := newTestShardLabelsQueueManager(t, canonCfg, labels.EmptyLabels(), nil, NewNopWriteClient(), remoteapi.WriteV2MessageType, false, false, false)
				canon.StoreSeries(series, 0)
				require.Equal(t, canon.seriesShardKeys, m.seriesShardKeys)
			}
		})
	}
}

func TestQueueManagerShardByLabelsDeliveryAllTypes(t *testing.T) {
	t.Parallel()

	for _, protoMsg := range []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType} {
		t.Run(fmt.Sprintf("proto=%s", protoMsg), func(t *testing.T) {
			t.Parallel()

			cfg := testDefaultQueueConfig()
			cfg.MinShards = 8
			cfg.MaxShards = 8
			cfg.MaxSamplesPerSend = 10
			cfg.ShardByLabels = model.LabelNames{"job", "instance"}

			c := NewTestWriteClient(protoMsg)
			m := newTestShardLabelsQueueManager(t, cfg, labels.EmptyLabels(), nil, c, protoMsg, true, true, false)

			var (
				series          []record.RefSeries
				samples         []record.RefSample
				exemplars       []record.RefExemplar
				histograms      []record.RefHistogramSample
				floatHistograms []record.RefFloatHistogramSample
			)
			h := &histogram.Histogram{
				Count:         5,
				ZeroCount:     1,
				Sum:           12.5,
				ZeroThreshold: 0.001,
				Schema:        0,
				PositiveSpans: []histogram.Span{{Offset: 0, Length: 2}},
				PositiveBuckets: []int64{
					2, 0,
				},
			}
			fh := h.ToFloat(nil)

			for i := range 24 {
				ref := chunks.HeadSeriesRef(i)
				lbls := labels.FromStrings(
					"__name__", fmt.Sprintf("metric_%d", i%3),
					"job", fmt.Sprintf("job_%d", i%4),
					"instance", fmt.Sprintf("inst_%d", i%2),
				)
				series = append(series, record.RefSeries{Ref: ref, Labels: lbls})
				samples = append(samples, record.RefSample{Ref: ref, T: 1000 + int64(i), V: float64(i)})
				exemplars = append(exemplars, record.RefExemplar{
					Ref:    ref,
					T:      1000 + int64(i),
					V:      float64(i),
					Labels: labels.FromStrings("trace_id", strconv.Itoa(i)),
				})
				histograms = append(histograms, record.RefHistogramSample{Ref: ref, T: 2000 + int64(i), H: h.Copy()})
				floatHistograms = append(floatHistograms, record.RefFloatHistogramSample{Ref: ref, T: 3000 + int64(i), FH: fh.Copy()})
			}

			m.StoreSeries(series, 0)
			c.expectSamples(samples, series)
			c.expectExemplars(exemplars, series)
			c.expectHistograms(histograms, series)
			c.expectFloatHistograms(floatHistograms, series)

			m.Start()
			t.Cleanup(m.Stop)

			require.True(t, m.Append(samples))
			require.True(t, m.AppendExemplars(exemplars))
			require.True(t, m.AppendHistograms(histograms))
			require.True(t, m.AppendFloatHistograms(floatHistograms))

			c.waitForExpectedData(t, 10*time.Second)
		})
	}
}

func TestQueueManagerShardByLabelsMissingAndPartial(t *testing.T) {
	t.Parallel()

	cfg := testDefaultQueueConfig()
	cfg.MinShards = 8
	cfg.MaxShards = 8
	cfg.ShardByLabels = model.LabelNames{"job", "instance"}

	m := newTestShardLabelsQueueManager(t, cfg, labels.EmptyLabels(), nil, NewNopWriteClient(), remoteapi.WriteV2MessageType, false, false, false)

	series := []record.RefSeries{
		// Both labels present.
		{Ref: 1, Labels: labels.FromStrings("__name__", "m1", "job", "api", "instance", "a:80")},
		{Ref: 2, Labels: labels.FromStrings("__name__", "m2", "job", "api", "instance", "a:80")},
		// Only one configured label present: groups by job="api", distinct from job="api",instance="a:80".
		{Ref: 3, Labels: labels.FromStrings("__name__", "m3", "job", "api")},
		{Ref: 4, Labels: labels.FromStrings("__name__", "m4", "job", "api")},
		// Neither configured label present (for example recording rules): falls back to uint64(ref).
		{Ref: 100, Labels: labels.FromStrings("__name__", "rule:sum", "cluster", "eu")},
		{Ref: 101, Labels: labels.FromStrings("__name__", "rule:avg", "cluster", "eu")},
		{Ref: 102, Labels: labels.FromStrings("__name__", "rule:max", "cluster", "us")},
	}

	m.StoreSeries(series, 0)

	require.Equal(t, m.seriesShardKeys[1], m.seriesShardKeys[2])
	require.Equal(t, m.seriesShardKeys[3], m.seriesShardKeys[4])
	require.NotEqual(t, m.seriesShardKeys[1], m.seriesShardKeys[3])

	require.Equal(t, uint64(100), m.seriesShardKeys[100])
	require.Equal(t, uint64(101), m.seriesShardKeys[101])
	require.Equal(t, uint64(102), m.seriesShardKeys[102])
}

func TestQueueManagerShardByLabelsRelabelAndExternalLabels(t *testing.T) {
	t.Parallel()

	cfg := testDefaultQueueConfig()
	cfg.MinShards = 8
	cfg.MaxShards = 8
	cfg.ShardByLabels = model.LabelNames{"tenant", "cluster"}

	relabelCfgs := []*relabel.Config{
		{
			SourceLabels:         model.LabelNames{"raw_tenant"},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("(.+)"),
			TargetLabel:          "tenant",
			Replacement:          "$1",
			Action:               relabel.Replace,
			NameValidationScheme: model.UTF8Validation,
		},
		{
			SourceLabels:         model.LabelNames{"drop_me"},
			Separator:            ";",
			Regex:                relabel.MustNewRegexp("true"),
			Action:               relabel.Drop,
			NameValidationScheme: model.UTF8Validation,
		},
	}

	m := newTestShardLabelsQueueManager(
		t,
		cfg,
		labels.FromStrings("cluster", "prod-eu"),
		relabelCfgs,
		NewNopWriteClient(),
		remoteapi.WriteV2MessageType,
		false,
		false,
		false,
	)

	series := []record.RefSeries{
		// Gains tenant="alpha" via relabeling and cluster="prod-eu" via external_labels.
		{Ref: 10, Labels: labels.FromStrings("__name__", "m1", "raw_tenant", "alpha")},
		// Already has tenant="alpha" and cluster="prod-eu": must share shard key with ref 10.
		{Ref: 25, Labels: labels.FromStrings("__name__", "m2", "tenant", "alpha", "cluster", "prod-eu")},
		// Different tenant.
		{Ref: 30, Labels: labels.FromStrings("__name__", "m3", "raw_tenant", "beta")},
		// Dropped by write_relabel_configs.
		{Ref: 40, Labels: labels.FromStrings("__name__", "m4", "raw_tenant", "alpha", "drop_me", "true")},
	}

	m.StoreSeries(series, 0)

	require.Equal(t, m.seriesShardKeys[10], m.seriesShardKeys[25])
	require.NotEqual(t, m.seriesShardKeys[10], m.seriesShardKeys[30])
	_, exists := m.seriesShardKeys[40]
	require.False(t, exists, "dropped series must not retain a shard key")
}

func TestQueueManagerShardByLabelsSeriesReset(t *testing.T) {
	t.Parallel()

	t.Run("disabled keeps seriesShardKeys nil", func(t *testing.T) {
		t.Parallel()
		m := newTestShardLabelsQueueManager(t, testDefaultQueueConfig(), labels.EmptyLabels(), nil, NewNopWriteClient(), remoteapi.WriteV2MessageType, false, false, false)
		m.StoreSeries([]record.RefSeries{{Ref: 1, Labels: labels.FromStrings("__name__", "m", "job", "a")}}, 0)
		require.Nil(t, m.seriesShardKeys)
	})

	t.Run("enabled cleans up evicted refs on SeriesReset", func(t *testing.T) {
		t.Parallel()
		cfg := testDefaultQueueConfig()
		cfg.ShardByLabels = model.LabelNames{"job"}
		m := newTestShardLabelsQueueManager(t, cfg, labels.EmptyLabels(), nil, NewNopWriteClient(), remoteapi.WriteV2MessageType, false, false, false)

		for seg := range 4 {
			var batch []record.RefSeries
			for j := range 10 {
				ref := chunks.HeadSeriesRef(seg*100 + j)
				batch = append(batch, record.RefSeries{
					Ref:    ref,
					Labels: labels.FromStrings("__name__", "m", "job", fmt.Sprintf("job-%d", j)),
				})
			}
			m.StoreSeries(batch, seg)
		}
		require.Len(t, m.seriesShardKeys, 40)

		m.SeriesReset(2)
		require.Len(t, m.seriesLabels, 20)
		require.Len(t, m.seriesShardKeys, 20)
	})
}

func TestQueueManagerShardByLabelsNHCBConversion(t *testing.T) {
	t.Parallel()

	cfg := testDefaultQueueConfig()
	cfg.MinShards = 8
	cfg.MaxShards = 8
	cfg.MaxSamplesPerSend = 20
	cfg.ShardByLabels = model.LabelNames{"job"}

	c := NewTestWriteClient(remoteapi.WriteV1MessageType)
	m := newTestShardLabelsQueueManager(t, cfg, labels.EmptyLabels(), nil, c, remoteapi.WriteV1MessageType, false, false, true)

	series := []record.RefSeries{
		{Ref: 1, Labels: labels.FromStrings("__name__", "req_duration", "job", "frontend")},
	}
	m.StoreSeries(series, 0)

	nhcb := &histogram.Histogram{
		Schema:          histogram.CustomBucketsSchema,
		CustomValues:    []float64{0.1, 0.5},
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 3}},
		PositiveBuckets: []int64{1, 1, 0},
		Count:           5,
		Sum:             1.2,
	}
	require.NoError(t, nhcb.Validate())

	m.Start()
	t.Cleanup(m.Stop)

	require.True(t, m.AppendHistograms([]record.RefHistogramSample{{Ref: 1, T: 1000, H: nhcb}}))

	require.Eventually(t, func() bool {
		c.mtx.Lock()
		defer c.mtx.Unlock()
		return len(c.receivedSamples) == 5 // 3 buckets + _count + _sum.
	}, 5*time.Second, 20*time.Millisecond)
}

func TestWriteStorageApplyConfigShardByLabelsReload(t *testing.T) {
	t.Parallel()

	s := NewWriteStorage(nil, nil, t.TempDir(), defaultFlushDeadline, nil, false, false, false)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	rw := baseRemoteWriteConfig("http://test-storage.com")
	conf := &config.Config{
		GlobalConfig:       config.DefaultGlobalConfig,
		RemoteWriteConfigs: []*config.RemoteWriteConfig{rw},
	}
	require.NoError(t, s.ApplyConfig(conf))
	require.Len(t, s.queues, 1)
	for _, q := range s.queues {
		require.Empty(t, q.shardByLabels)
		require.Nil(t, q.seriesShardKeys)
	}

	rwUpdated := baseRemoteWriteConfig("http://test-storage.com")
	rwUpdated.QueueConfig.ShardByLabels = model.LabelNames{"instance", "job"}
	conf.RemoteWriteConfigs = []*config.RemoteWriteConfig{rwUpdated}
	require.NoError(t, s.ApplyConfig(conf))
	require.Len(t, s.queues, 1)
	for _, q := range s.queues {
		require.Equal(t, []string{"instance", "job"}, q.shardByLabels)
		require.NotNil(t, q.seriesShardKeys)
	}
}

func TestQueueManagerShardByLabelsBatchLocality(t *testing.T) {
	t.Parallel()

	// Pick two distinct job values guaranteed to land on different shards.
	const numShards = 16
	jobA := "job-alpha"
	var jobB string
	hA, _ := labels.FromStrings("job", jobA).HashForLabels(nil, "job")
	for i := range 1000 {
		cand := fmt.Sprintf("job-beta-%d", i)
		hB, _ := labels.FromStrings("job", cand).HashForLabels(nil, "job")
		if hB%numShards != hA%numShards {
			jobB = cand
			break
		}
	}
	require.NotEmpty(t, jobB)

	cfg := testDefaultQueueConfig()
	cfg.MinShards = numShards
	cfg.MaxShards = numShards
	cfg.MaxSamplesPerSend = 10
	cfg.ShardByLabels = model.LabelNames{"job"}

	c := NewTestWriteClient(remoteapi.WriteV2MessageType)
	m := newTestShardLabelsQueueManager(t, cfg, labels.EmptyLabels(), nil, c, remoteapi.WriteV2MessageType, false, false, false)

	// Interleave refs so ref%numShards would mix jobA and jobB across every shard.
	var (
		series  []record.RefSeries
		samples []record.RefSample
	)
	for i := range 40 {
		ref := chunks.HeadSeriesRef(i)
		job := jobA
		if i%2 == 1 {
			job = jobB
		}
		series = append(series, record.RefSeries{
			Ref:    ref,
			Labels: labels.FromStrings("__name__", fmt.Sprintf("m_%d", i), "job", job),
		})
		samples = append(samples, record.RefSample{Ref: ref, T: 1000 + int64(i), V: float64(i)})
	}

	m.StoreSeries(series, 0)
	c.expectSamples(samples, series)

	m.Start()
	t.Cleanup(m.Stop)

	require.True(t, m.Append(samples))
	c.waitForExpectedData(t, 10*time.Second)

	c.mtx.Lock()
	defer c.mtx.Unlock()
	require.NotEmpty(t, c.receivedV2Requests)
	b := labels.NewScratchBuilder(4)
	for _, req := range c.receivedV2Requests {
		jobsInBatch := make(map[string]struct{})
		for _, ts := range req.Timeseries {
			lbls, err := ts.ToLabels(&b, req.Symbols)
			require.NoError(t, err)
			jobsInBatch[lbls.Get("job")] = struct{}{}
		}
		// Because jobA and jobB hash to different shards, no single request may mix them.
		require.Len(t, jobsInBatch, 1, "expected each batch to contain a single job, got %v", jobsInBatch)
	}
}

// Recommended CLI invocation:
//
//	export bench=storeSeriesShardByLabels && go test ./storage/remote/... \
//		-run '^$' -bench '^BenchmarkStoreSeriesShardByLabels$' \
//		-benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem \
//		| tee ${bench}.txt
func BenchmarkStoreSeriesShardByLabels(b *testing.B) {
	const (
		numJobs       = 10
		instsPerJob   = 20
		seriesPerInst = 25
	)
	series := make([]record.RefSeries, 0, numJobs*instsPerJob*seriesPerInst)
	var ref chunks.HeadSeriesRef
	for j := range numJobs {
		job := fmt.Sprintf("kube-service-%02d", j)
		for inst := range instsPerJob {
			instance := fmt.Sprintf("10.244.%d.%d:9090", j, inst)
			pod := fmt.Sprintf("%s-pod-%02d", job, inst)
			for s := range seriesPerInst {
				ref++
				series = append(series, record.RefSeries{
					Ref: ref,
					Labels: labels.FromStrings(
						"__name__", fmt.Sprintf("http_request_duration_seconds_bucket_%02d", s),
						"job", job,
						"instance", instance,
						"namespace", fmt.Sprintf("ns-%02d", j),
						"pod", pod,
						"node", fmt.Sprintf("gke-node-pool-%02d", inst%5),
					),
				})
			}
		}
	}

	dir := b.TempDir()
	for _, tc := range []struct {
		name          string
		shardByLabels model.LabelNames
	}{
		{name: "sharding=default"},
		{name: "sharding=job", shardByLabels: model.LabelNames{"job"}},
		{name: "sharding=job_instance", shardByLabels: model.LabelNames{"job", "instance"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			cfg := config.DefaultQueueConfig
			cfg.ShardByLabels = tc.shardByLabels

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				m := NewQueueManager(
					newQueueManagerMetrics(nil, "", ""),
					nil, nil, nil, dir,
					newEWMARate(ewmaWeight, shardUpdateDuration),
					cfg, config.DefaultMetadataConfig,
					labels.EmptyLabels(), nil, NewNopWriteClient(),
					defaultFlushDeadline, newPool(), newHighestTimestampMetric(),
					nil, false, false, false,
					remoteapi.WriteV2MessageType, remoteapi.WriteModeNone,
					record.NewBuffersPool(), false, false,
				)
				b.StartTimer()
				m.StoreSeries(series, 0)
			}
		})
	}
}

// Recommended CLI invocation:
//
//	export bench=v2ShardingLocality && go test ./storage/remote/... \
//		-run '^$' -bench '^BenchmarkRemoteWriteV2ShardingLocality$' \
//		-benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem \
//		| tee ${bench}.txt
func BenchmarkRemoteWriteV2ShardingLocality(b *testing.B) {
	const (
		numJobs       = 10
		instsPerJob   = 20
		seriesPerInst = 25
		numShards     = 20
	)

	// Assign HeadSeriesRef consecutively per target, matching real Prometheus scrapes.
	series := make([]record.RefSeries, 0, numJobs*instsPerJob*seriesPerInst)
	var ref chunks.HeadSeriesRef
	for j := range numJobs {
		job := fmt.Sprintf("kube-service-%02d", j)
		ns := fmt.Sprintf("prod-namespace-%02d", j)
		for inst := range instsPerJob {
			instance := fmt.Sprintf("10.244.%d.%d:9090", j, inst)
			pod := fmt.Sprintf("%s-deployment-7f8b9c-%02d", job, inst)
			node := fmt.Sprintf("gke-prod-europe-west3-pool-%02d", inst%8)
			for s := range seriesPerInst {
				ref++
				series = append(series, record.RefSeries{
					Ref: ref,
					Labels: labels.FromStrings(
						"__name__", fmt.Sprintf("http_server_requests_total_%02d", s),
						"job", job,
						"instance", instance,
						"namespace", ns,
						"pod", pod,
						"node", node,
						"container", "app",
					),
				})
			}
		}
	}

	noopLogger := promslog.NewNopLogger()

	for _, batchSize := range []int{200, 2000} {
		for _, tc := range []struct {
			name          string
			shardByLabels model.LabelNames
		}{
			{name: "default"},
			{name: "job", shardByLabels: model.LabelNames{"job"}},
			{name: "job_instance", shardByLabels: model.LabelNames{"job", "instance"}},
		} {
			b.Run(fmt.Sprintf("batch=%d/sharding=%s", batchSize, tc.name), func(b *testing.B) {
				cfg := config.DefaultQueueConfig
				cfg.MinShards = numShards
				cfg.MaxShards = numShards
				cfg.MaxSamplesPerSend = batchSize
				cfg.ShardByLabels = tc.shardByLabels

				m := newTestShardLabelsQueueManager(b, cfg, labels.EmptyLabels(), nil, NewNopWriteClient(), remoteapi.WriteV2MessageType, false, false, false)
				m.StoreSeries(series, 0)

				// Partition samples across shards using QueueManager's actual shard keys,
				// then slice each shard into MaxSamplesPerSend batches.
				shardBuckets := make([][]timeSeries, numShards)
				for _, s := range series {
					m.seriesMtx.Lock()
					sk := m.shardKey(s.Ref)
					lbls := m.seriesLabels[s.Ref]
					m.seriesMtx.Unlock()
					idx := sk % numShards
					shardBuckets[idx] = append(shardBuckets[idx], timeSeries{
						seriesLabels: lbls,
						timestamp:    1_700_000_000_000,
						value:        42.5,
						sType:        tSample,
					})
				}

				var batches [][]timeSeries
				var totalTargets, totalJobs int
				for _, bucket := range shardBuckets {
					for start := 0; start < len(bucket); start += batchSize {
						end := min(start+batchSize, len(bucket))
						batch := bucket[start:end]
						batches = append(batches, batch)

						targets := make(map[string]struct{})
						jobs := make(map[string]struct{})
						for _, ts := range batch {
							targets[ts.seriesLabels.Get("job")+"|"+ts.seriesLabels.Get("instance")] = struct{}{}
							jobs[ts.seriesLabels.Get("job")] = struct{}{}
						}
						totalTargets += len(targets)
						totalJobs += len(jobs)
					}
				}

				symbolTable := writev2.NewSymbolTable()
				cEnc := compression.NewSyncEncodeBuffer()
				seriesBuff := make([]writev2.TimeSeries, batchSize)
				for i := range seriesBuff {
					seriesBuff[i].Samples = []writev2.Sample{{}}
				}
				var pBuf []byte

				// Warm reusable buffers.
				nSeries, _, _, _, _, _ := populateV2TimeSeries(&symbolTable, batches[0], seriesBuff, nil, false, false, false, remoteapi.WriteModeNone)
				if _, _, _, _, err := buildV2WriteRequest(noopLogger, seriesBuff[:nSeries], symbolTable.Symbols(), &pBuf, nil, cEnc, compression.Snappy); err != nil {
					b.Fatal(err)
				}

				var totalBytes, totalSymbols int
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					totalBytes = 0
					totalSymbols = 0
					for _, batch := range batches {
						symbolTable.Reset()
						nSeries, _, _, _, _, _ := populateV2TimeSeries(&symbolTable, batch, seriesBuff, nil, false, false, false, remoteapi.WriteModeNone)
						req, _, _, _, err := buildV2WriteRequest(noopLogger, seriesBuff[:nSeries], symbolTable.Symbols(), &pBuf, nil, cEnc, compression.Snappy)
						if err != nil {
							b.Fatal(err)
						}
						totalBytes += len(req)
						totalSymbols += len(symbolTable.Symbols())
					}
				}
				b.ReportMetric(float64(totalBytes)/float64(len(series)), "compressed-B/sample")
				b.ReportMetric(float64(totalSymbols)/float64(len(batches)), "symbols/batch")
				b.ReportMetric(float64(totalTargets)/float64(len(batches)), "targets/batch")
				b.ReportMetric(float64(totalJobs)/float64(len(batches)), "jobs/batch")
			})
		}
	}
}
