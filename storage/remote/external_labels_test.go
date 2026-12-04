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
	"testing"
	"time"

	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/prompb"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestRelabelConfigsAreFilterOnly(t *testing.T) {
	require.True(t, relabelConfigsAreFilterOnly(nil))
	require.True(t, relabelConfigsAreFilterOnly([]*relabel.Config{
		{Action: relabel.Keep},
		{Action: relabel.Drop},
		{Action: relabel.KeepEqual},
		{Action: relabel.DropEqual},
	}))

	mutating := []relabel.Action{
		relabel.Replace,
		relabel.HashMod,
		relabel.LabelMap,
		relabel.LabelDrop,
		relabel.LabelKeep,
		relabel.Lowercase,
		relabel.Uppercase,
	}
	for _, action := range mutating {
		require.False(t, relabelConfigsAreFilterOnly([]*relabel.Config{
			{Action: relabel.Keep},
			{Action: action},
		}), "action %s can mutate labels", action)
	}
}

func TestFromLabelsAndSymbolizeWithExternal(t *testing.T) {
	manyExternal := make([]labels.Label, 0, 12)
	for i := range 12 {
		manyExternal = append(manyExternal, labels.Label{
			Name:  fmt.Sprintf("ext_%02d", i),
			Value: fmt.Sprintf("val_%02d", i),
		})
	}

	testCases := []struct {
		name           string
		lbls           labels.Labels
		externalLabels []labels.Label
		forbiddenSyms  []string
	}{
		{
			name:           "no external labels",
			lbls:           labels.FromStrings("__name__", "up", "job", "prom"),
			externalLabels: nil,
		},
		{
			name: "interleaved before between and after",
			lbls: labels.FromStrings("b", "2", "d", "4"),
			externalLabels: []labels.Label{
				{Name: "a", Value: "1"},
				{Name: "c", Value: "3"},
				{Name: "e", Value: "5"},
			},
		},
		{
			name: "series label overrides external label without polluting symbol table",
			lbls: labels.FromStrings("__name__", "up", "cluster", "local"),
			externalLabels: []labels.Label{
				{Name: "cluster", Value: "overridden_ext"},
				{Name: "region", Value: "eu-west"},
			},
			forbiddenSyms: []string{"overridden_ext"},
		},
		{
			name: "empty external label value skipped",
			lbls: labels.FromStrings("__name__", "up"),
			externalLabels: []labels.Label{
				{Name: "empty_ext", Value: ""},
				{Name: "region", Value: "us"},
			},
			forbiddenSyms: []string{"empty_ext"},
		},
		{
			name: "empty series label falls back to external label",
			lbls: labels.New(
				labels.Label{Name: "__name__", Value: "up"},
				labels.Label{Name: "cluster", Value: ""},
			),
			externalLabels: []labels.Label{
				{Name: "cluster", Value: "prod"},
			},
		},
		{
			name:           "more than inline external labels",
			lbls:           labels.FromStrings("__name__", "up", "ext_05", "override"),
			externalLabels: manyExternal,
			forbiddenSyms:  []string{"val_05"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Compute ground truth with Builder + processExternalLabels.
			b := labels.NewBuilder(tc.lbls)
			processExternalLabels(b, tc.externalLabels)
			want := b.Labels()

			// PRW v1 merge.
			gotV1Proto := fromLabelsWithExternal(tc.lbls, tc.externalLabels, nil)
			sb := labels.NewScratchBuilder(0)
			gotV1 := (prompb.TimeSeries{Labels: gotV1Proto}).ToLabels(&sb, nil)
			testutil.RequireEqual(t, want, gotV1)

			// PRW v2 merge.
			st := writev2.NewSymbolTable()
			var extSyms externalLabelSymbols
			extSyms.init(tc.externalLabels)
			refs := extSyms.symbolizeLabels(&st, tc.lbls, nil)
			gotV2, err := (writev2.TimeSeries{LabelsRefs: refs}).ToLabels(&sb, st.Symbols())
			require.NoError(t, err)
			testutil.RequireEqual(t, want, gotV2)

			for _, sym := range tc.forbiddenSyms {
				require.NotContains(t, st.Symbols(), sym)
			}
		})
	}
}

func TestPopulateV2TimeSeries_ExemplarCoalescingWithDeferredExternalLabels(t *testing.T) {
	ext := []labels.Label{
		{Name: "cluster", Value: "prod"},
		{Name: "region", Value: "eu"},
	}
	// sImplicit inherits cluster="prod", region="eu" from external_labels.
	// sExplicit carries cluster="prod" explicitly and inherits region="eu".
	// After merging external_labels, both represent the same series.
	sImplicit := labels.FromStrings("__name__", "http_requests_total", "job", "api")
	sExplicit := labels.FromStrings("__name__", "http_requests_total", "cluster", "prod", "job", "api")
	sDifferent := labels.FromStrings("__name__", "http_requests_total", "cluster", "staging", "job", "api")

	require.True(t, equalWithExternal(sImplicit, sExplicit, ext))
	require.True(t, equalWithExternal(sExplicit, sImplicit, ext))
	require.Equal(t, hashWithExternal(sImplicit, ext), hashWithExternal(sExplicit, ext))
	require.False(t, equalWithExternal(sImplicit, sDifferent, ext))
	require.False(t, equalWithExternal(sExplicit, sDifferent, ext))

	for _, tc := range []struct {
		name       string
		nExemplars int
	}{
		{name: "linear path", nExemplars: 2},
		{name: "indexed path", nExemplars: sparseExemplarLinearThreshold + 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := writev2.NewSymbolTable()
			batch := []timeSeries{
				{sType: tSample, seriesLabels: sImplicit, value: 1, timestamp: 100},
				{sType: tSample, seriesLabels: sDifferent, value: 2, timestamp: 100},
			}
			for i := range tc.nExemplars {
				batch = append(batch, timeSeries{
					sType:          tExemplar,
					seriesLabels:   sExplicit,
					exemplarLabels: labels.FromStrings("trace_id", fmt.Sprintf("t%d", i)),
					value:          float64(i + 1),
					timestamp:      int64(100 + i),
				})
			}

			pending := make([]writev2.TimeSeries, len(batch))
			seriesIdx := make(map[uint64]exemplarTarget)
			nSeries, nSamples, nExemplars, _, _, nDropped := populateV2TimeSeries(
				&st, batch, pending, seriesIdx, ext, true, false, false, remoteapi.WriteModeStateless,
			)
			require.Equal(t, 2, nSeries)
			require.Equal(t, 2, nSamples)
			require.Equal(t, tc.nExemplars, nExemplars)
			require.Equal(t, 0, nDropped)
			require.Len(t, pending[0].Exemplars, tc.nExemplars)
			require.Empty(t, pending[1].Exemplars)

			sb := labels.NewScratchBuilder(0)
			gotLbls, err := pending[0].ToLabels(&sb, st.Symbols())
			require.NoError(t, err)
			testutil.RequireEqual(t, labels.FromStrings("__name__", "http_requests_total", "cluster", "prod", "job", "api", "region", "eu"), gotLbls)
		})
	}
}

func TestQueueManager_DeferredExternalLabelsEndToEnd(t *testing.T) {
	extLabels := labels.FromStrings("cluster", "prod", "region", "eu-west")

	filterKeepExternal := []*relabel.Config{{
		SourceLabels:         model.LabelNames{"cluster"},
		Separator:            ";",
		Regex:                relabel.MustNewRegexp("prod"),
		Action:               relabel.Keep,
		NameValidationScheme: model.UTF8Validation,
	}}
	mutatingDropExternal := []*relabel.Config{{
		Regex:                relabel.MustNewRegexp("cluster"),
		Action:               relabel.LabelDrop,
		NameValidationScheme: model.UTF8Validation,
	}}

	for _, protoMsg := range []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType} {
		t.Run(string(protoMsg), func(t *testing.T) {
			t.Run("no relabel configs merges external labels at send time without copying in StoreSeries", func(t *testing.T) {
				c := NewTestWriteClient(protoMsg)
				dir := t.TempDir()
				cfg := config.DefaultQueueConfig
				cfg.BatchSendDeadline = model.Duration(50 * time.Millisecond)
				cfg.MinShards = 1
				cfg.MaxShards = 1

				m := NewQueueManager(
					newQueueManagerMetrics(nil, "", ""), nil, nil, nil, dir,
					newEWMARate(ewmaWeight, shardUpdateDuration), cfg, config.DefaultMetadataConfig,
					extLabels, nil, c, defaultFlushDeadline, newPool(), newHighestTimestampMetric(),
					nil, false, false, false, protoMsg, remoteapi.WriteModeNone, record.NewBuffersPool(), false, false,
				)
				require.True(t, m.deferExternalLabels())

				raw1 := labels.FromStrings("__name__", "up", "instance", "a")
				raw2 := labels.FromStrings("__name__", "up", "cluster", "override", "instance", "b")
				m.StoreSeries([]record.RefSeries{
					{Ref: 0, Labels: raw1},
					{Ref: 1, Labels: raw2},
				}, 0)

				// Stored series labels remain unmerged (no external_labels copy).
				got0, _, st0 := m.series.get(0)
				require.Equal(t, seriesKept, st0)
				testutil.RequireEqual(t, raw1, got0)

				expectedSeries := []record.RefSeries{
					{Ref: 0, Labels: labels.FromStrings("__name__", "up", "cluster", "prod", "instance", "a", "region", "eu-west")},
					{Ref: 1, Labels: labels.FromStrings("__name__", "up", "cluster", "override", "instance", "b", "region", "eu-west")},
				}
				samples := []record.RefSample{
					{Ref: 0, T: 1000, V: 1},
					{Ref: 1, T: 1000, V: 2},
				}
				c.expectSamples(samples, expectedSeries)
				m.Start()
				defer m.Stop()

				require.True(t, m.Append(samples))
				c.waitForExpectedData(t, 5*time.Second)
			})

			t.Run("filter-only relabel configs see external labels and still defer merge", func(t *testing.T) {
				c := NewTestWriteClient(protoMsg)
				dir := t.TempDir()
				cfg := config.DefaultQueueConfig
				cfg.BatchSendDeadline = model.Duration(50 * time.Millisecond)
				cfg.MinShards = 1
				cfg.MaxShards = 1

				m := NewQueueManager(
					newQueueManagerMetrics(nil, "", ""), nil, nil, nil, dir,
					newEWMARate(ewmaWeight, shardUpdateDuration), cfg, config.DefaultMetadataConfig,
					extLabels, filterKeepExternal, c, defaultFlushDeadline, newPool(), newHighestTimestampMetric(),
					nil, false, false, false, protoMsg, remoteapi.WriteModeNone, record.NewBuffersPool(), false, false,
				)
				require.True(t, m.deferExternalLabels())

				kept := labels.FromStrings("__name__", "up", "instance", "a")
				dropped := labels.FromStrings("__name__", "up", "cluster", "staging", "instance", "b")
				m.StoreSeries([]record.RefSeries{
					{Ref: 0, Labels: kept},
					{Ref: 1, Labels: dropped},
				}, 0)

				got0, _, st0 := m.series.get(0)
				require.Equal(t, seriesKept, st0)
				testutil.RequireEqual(t, kept, got0)
				_, _, st1 := m.series.get(1)
				require.Equal(t, seriesDropped, st1)

				c.expectSamples(
					[]record.RefSample{{Ref: 0, T: 1000, V: 1}},
					[]record.RefSeries{{Ref: 0, Labels: labels.FromStrings("__name__", "up", "cluster", "prod", "instance", "a", "region", "eu-west")}},
				)
				m.Start()
				defer m.Stop()

				require.True(t, m.Append([]record.RefSample{
					{Ref: 0, T: 1000, V: 1},
					{Ref: 1, T: 1000, V: 2},
				}))
				c.waitForExpectedData(t, 5*time.Second)
			})

			t.Run("mutating relabel configs that drop an external label do not re-add it", func(t *testing.T) {
				c := NewTestWriteClient(protoMsg)
				dir := t.TempDir()
				cfg := config.DefaultQueueConfig
				cfg.BatchSendDeadline = model.Duration(50 * time.Millisecond)
				cfg.MinShards = 1
				cfg.MaxShards = 1

				m := NewQueueManager(
					newQueueManagerMetrics(nil, "", ""), nil, nil, nil, dir,
					newEWMARate(ewmaWeight, shardUpdateDuration), cfg, config.DefaultMetadataConfig,
					extLabels, mutatingDropExternal, c, defaultFlushDeadline, newPool(), newHighestTimestampMetric(),
					nil, false, false, false, protoMsg, remoteapi.WriteModeNone, record.NewBuffersPool(), false, false,
				)
				require.False(t, m.deferExternalLabels())

				raw := labels.FromStrings("__name__", "up", "instance", "a")
				m.StoreSeries([]record.RefSeries{{Ref: 0, Labels: raw}}, 0)

				// cluster was dropped by labeldrop; only region must be sent.
				c.expectSamples(
					[]record.RefSample{{Ref: 0, T: 1000, V: 1}},
					[]record.RefSeries{{Ref: 0, Labels: labels.FromStrings("__name__", "up", "instance", "a", "region", "eu-west")}},
				)
				m.Start()
				defer m.Stop()

				require.True(t, m.Append([]record.RefSample{{Ref: 0, T: 1000, V: 1}}))
				c.waitForExpectedData(t, 5*time.Second)
			})
		})
	}
}

func TestQueueManager_DeferredExternalLabels_NHCBAndStateless(t *testing.T) {
	t.Run("NHCB conversion preserves deferred external labels", func(t *testing.T) {
		c := NewTestWriteClient(remoteapi.WriteV1MessageType)
		dir := t.TempDir()
		cfg := config.DefaultQueueConfig
		cfg.BatchSendDeadline = model.Duration(50 * time.Millisecond)
		cfg.MinShards = 1
		cfg.MaxShards = 1

		ext := labels.FromStrings("cluster", "prod")
		m := NewQueueManager(
			newQueueManagerMetrics(nil, "", ""), nil, nil, nil, dir,
			newEWMARate(ewmaWeight, shardUpdateDuration), cfg, config.DefaultMetadataConfig,
			ext, nil, c, defaultFlushDeadline, newPool(), newHighestTimestampMetric(),
			nil, false, false, false, remoteapi.WriteV1MessageType, remoteapi.WriteModeNone, record.NewBuffersPool(), false, true,
		)
		m.StoreSeries([]record.RefSeries{
			{Ref: 0, Labels: labels.FromStrings("__name__", "req_dur", "job", "api")},
		}, 0)

		c.expectSamples(
			[]record.RefSample{
				{Ref: 0, T: 1000, V: 2},
				{Ref: 1, T: 1000, V: 3},
				{Ref: 2, T: 1000, V: 3},
				{Ref: 3, T: 1000, V: 1.5},
			},
			[]record.RefSeries{
				{Ref: 0, Labels: labels.FromStrings("__name__", "req_dur_bucket", "cluster", "prod", "job", "api", "le", "0.5")},
				{Ref: 1, Labels: labels.FromStrings("__name__", "req_dur_bucket", "cluster", "prod", "job", "api", "le", "+Inf")},
				{Ref: 2, Labels: labels.FromStrings("__name__", "req_dur_count", "cluster", "prod", "job", "api")},
				{Ref: 3, Labels: labels.FromStrings("__name__", "req_dur_sum", "cluster", "prod", "job", "api")},
			},
		)
		m.Start()
		defer m.Stop()

		nhcb := &histogram.Histogram{
			Schema:          histogram.CustomBucketsSchema,
			CustomValues:    []float64{0.5},
			Count:           3,
			Sum:             1.5,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}},
			PositiveBuckets: []int64{2, -1},
		}
		require.True(t, m.AppendHistograms([]record.RefHistogramSample{{Ref: 0, T: 1000, H: nhcb}}))
		c.waitForExpectedData(t, 5*time.Second)
	})

	t.Run("PRW2 stateless mode reads external __type__ and __unit__ labels", func(t *testing.T) {
		ext := labels.FromStrings("__type__", "counter", "__unit__", "seconds", "cluster", "prod")
		c := NewTestWriteClient(remoteapi.WriteV2MessageType)
		dir := t.TempDir()
		cfg := config.DefaultQueueConfig
		cfg.BatchSendDeadline = model.Duration(50 * time.Millisecond)
		cfg.MinShards = 1
		cfg.MaxShards = 1

		m := NewQueueManager(
			newQueueManagerMetrics(nil, "", ""), nil, nil, nil, dir,
			newEWMARate(ewmaWeight, shardUpdateDuration), cfg, config.DefaultMetadataConfig,
			ext, nil, c, defaultFlushDeadline, newPool(), newHighestTimestampMetric(),
			nil, false, false, true, remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST, record.NewBuffersPool(), false, false,
		)
		raw := labels.FromStrings("__name__", "req_seconds_total", "job", "api")
		m.StoreSeries([]record.RefSeries{{Ref: 1, Labels: raw}}, 0)

		// Without start timestamp, stateless-st must drop the counter.
		_, meta, _ := m.series.get(1)
		require.True(t, m.shouldDropFloatSampleForMode(1, 0, false, raw, meta))
		// With start timestamp, stateless-st accepts it and populates metadata in PRW 2.0.
		require.False(t, m.shouldDropFloatSampleForMode(1, 500, false, raw, meta))

		st := writev2.NewSymbolTable()
		pending := make([]writev2.TimeSeries, 1)
		nSeries, nSamples, _, _, _, _ := populateV2TimeSeries(
			&st,
			[]timeSeries{{sType: tSample, seriesLabels: raw, startTimestamp: 500, timestamp: 1000, value: 42}},
			pending, nil, m.sendExternalLabels(), false, false, true, remoteapi.WriteModeStatelessST,
		)
		require.Equal(t, 1, nSeries)
		require.Equal(t, 1, nSamples)
		require.Equal(t, writev2.Metadata_METRIC_TYPE_COUNTER, pending[0].Metadata.Type)
		require.Equal(t, "seconds", st.Symbols()[pending[0].Metadata.UnitRef])
	})
}

func BenchmarkPopulateWithExternalLabels(b *testing.B) {
	ext := []labels.Label{
		{Name: "cluster", Value: "prod-eu-west-1"},
		{Name: "replica", Value: "0"},
	}
	rawBatch := createDummyTimeSeries(100)
	preBakedBatch := make([]timeSeries, len(rawBatch))
	lb := labels.NewBuilder(labels.EmptyLabels())
	for i, ts := range rawBatch {
		lb.Reset(ts.seriesLabels)
		processExternalLabels(lb, ext)
		ts.seriesLabels = lb.Labels()
		preBakedBatch[i] = ts
	}

	b.Run("PRW1/prebaked", func(b *testing.B) {
		buf := make([]prompb.TimeSeries, len(preBakedBatch))
		populateTimeSeries(preBakedBatch, buf, nil, false, false)
		b.ReportAllocs()
		for b.Loop() {
			populateTimeSeries(preBakedBatch, buf, nil, false, false)
		}
	})
	b.Run("PRW1/deferred", func(b *testing.B) {
		buf := make([]prompb.TimeSeries, len(rawBatch))
		populateTimeSeries(rawBatch, buf, ext, false, false)
		b.ReportAllocs()
		for b.Loop() {
			populateTimeSeries(rawBatch, buf, ext, false, false)
		}
	})
	b.Run("PRW2/prebaked", func(b *testing.B) {
		st := writev2.NewSymbolTable()
		buf := make([]writev2.TimeSeries, len(preBakedBatch))
		populateV2TimeSeries(&st, preBakedBatch, buf, nil, nil, false, false, false, remoteapi.WriteModeNone)
		b.ReportAllocs()
		for b.Loop() {
			st.Reset()
			populateV2TimeSeries(&st, preBakedBatch, buf, nil, nil, false, false, false, remoteapi.WriteModeNone)
		}
	})
	b.Run("PRW2/deferred", func(b *testing.B) {
		st := writev2.NewSymbolTable()
		buf := make([]writev2.TimeSeries, len(rawBatch))
		populateV2TimeSeries(&st, rawBatch, buf, nil, ext, false, false, false, remoteapi.WriteModeNone)
		b.ReportAllocs()
		for b.Loop() {
			st.Reset()
			populateV2TimeSeries(&st, rawBatch, buf, nil, ext, false, false, false, remoteapi.WriteModeNone)
		}
	})
}
