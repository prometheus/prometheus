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
	"context"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"
	"unsafe"

	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	client_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestSeriesStore_DenseSparseAndLifecycle(t *testing.T) {
	t.Parallel()

	dropRule := []*relabel.Config{{
		SourceLabels:         model.LabelNames{"__name__"},
		Separator:            ";",
		Regex:                relabel.MustNewRegexp("drop_.*"),
		Action:               relabel.Drop,
		NameValidationScheme: model.UTF8Validation,
	}}
	extLabels := []labels.Label{{Name: "cluster", Value: "eu-1"}}

	var store seriesStore

	// Store metadata before StoreSeries for both dense and sparse refs.
	const (
		densePreMetaKeep chunks.HeadSeriesRef = 7
		densePreMetaDrop chunks.HeadSeriesRef = 8
		denseMetaOnly    chunks.HeadSeriesRef = 9
		sparseRef        chunks.HeadSeriesRef = 1 << 40
		maxRef           chunks.HeadSeriesRef = math.MaxUint64
	)

	store.storeMetadata([]record.RefMetadata{
		{Ref: densePreMetaKeep, Type: uint8(record.Counter), Unit: "seconds", Help: "pre-keep"},
		{Ref: densePreMetaDrop, Type: uint8(record.Gauge), Unit: "bytes", Help: "pre-drop"},
		{Ref: denseMetaOnly, Type: uint8(record.Gauge), Unit: "", Help: "meta-only"},
		{Ref: sparseRef, Type: uint8(record.Counter), Unit: "requests", Help: "sparse-help"},
	})

	// Metadata-only entries are not active series yet.
	require.Equal(t, 0, store.activeLen())
	require.Equal(t, 4, store.metadataLen())
	require.Equal(t, seriesStateMetadataOnly, store.lookup(denseMetaOnly).state)

	// Store series across page and stripe boundaries, plus sparse refs.
	boundaryRefs := []chunks.HeadSeriesRef{
		0, 1, densePreMetaKeep, seriesPageSize - 1, seriesPageSize,
		seriesPageSize*numSeriesStripes - 1, seriesPageSize * numSeriesStripes,
		sparseRef, maxRef,
	}
	var seg0 []record.RefSeries
	for i, ref := range boundaryRefs {
		seg0 = append(seg0, record.RefSeries{
			Ref:    ref,
			Labels: labels.FromStrings("__name__", "metric_"+strconv.Itoa(i)),
		})
	}
	seg0 = append(seg0, record.RefSeries{
		Ref:    densePreMetaDrop,
		Labels: labels.FromStrings("__name__", "drop_me"),
	})
	store.storeSeries(seg0, 0, extLabels, dropRule, nil, nil)

	require.Equal(t, len(boundaryRefs), store.activeLen())

	// Pre-stored metadata is preserved when StoreSeries activates the ref.
	keptEntry := store.lookup(densePreMetaKeep)
	require.Equal(t, seriesStateActive, keptEntry.state)
	require.Equal(t, "eu-1", keptEntry.labels.Get("cluster"))
	require.False(t, metadata.IsZeroHandle(keptEntry.metadata))
	require.Equal(t, "pre-keep", keptEntry.metadata.Value().Help)

	sparseEntry := store.lookup(sparseRef)
	require.Equal(t, seriesStateActive, sparseEntry.state)
	require.Equal(t, "eu-1", sparseEntry.labels.Get("cluster"))
	require.Equal(t, "sparse-help", sparseEntry.metadata.Value().Help)

	// Dropped series transition to seriesStateDropped.
	droppedEntry := store.lookup(densePreMetaDrop)
	require.Equal(t, seriesStateDropped, droppedEntry.state)
	require.True(t, droppedEntry.labels.IsEmpty())

	// Batch lookup across >16 samples (exercising radix stripe bucketing with mixed dense + sparse + unknown).
	samples := make([]record.RefSample, 0, 32)
	for range 3 {
		for _, ref := range boundaryRefs {
			samples = append(samples, record.RefSample{Ref: ref})
		}
		samples = append(samples,
			record.RefSample{Ref: densePreMetaDrop},
			record.RefSample{Ref: denseMetaOnly},
			record.RefSample{Ref: 999_999}, // Unknown.
		)
	}
	// Pre-fill dst with a non-zero sentinel matching lookupEntriesPool reuse in Append.
	sentinel := seriesEntry{state: seriesStateActive, labels: labels.FromStrings("__name__", "stale")}
	dst := make([]seriesEntry, len(samples))
	for i := range dst {
		dst[i] = sentinel
	}
	shardKeys := map[chunks.HeadSeriesRef]uint64{
		densePreMetaKeep: 777,
		sparseRef:        888,
	}
	var shardKeyMtx sync.RWMutex
	for _, n := range []int{0, 16, 17, len(samples)} {
		gotDst := make([]seriesEntry, len(samples))
		gotKeys := make([]uint64, len(samples))
		for i := range gotDst {
			gotDst[i] = sentinel
			gotKeys[i] = 999
		}
		store.lookupSamples(samples[:n], gotDst, gotKeys, &shardKeyMtx, shardKeys)
		for i, s := range samples[:n] {
			want, wantKey := store.lookupWithShardKey(s.Ref, &shardKeyMtx, shardKeys)
			require.Equal(t, want, gotDst[i], "n=%d sample %d (ref=%d)", n, i, s.Ref)
			require.Equal(t, wantKey, gotKeys[i], "n=%d shardKey %d (ref=%d)", n, i, s.Ref)
		}
	}
	store.lookupSamples(samples, dst, nil, nil, nil)
	for i, s := range samples {
		require.Equal(t, store.lookup(s.Ref), dst[i], "mismatch at sample %d (ref=%d)", i, s.Ref)
	}

	// Promote half of boundaryRefs to segment 2 via updateSeriesSegment, then reset(<2).
	var promoted []record.RefSeries
	for i, ref := range boundaryRefs {
		if i%2 == 0 {
			promoted = append(promoted, record.RefSeries{Ref: ref})
		}
	}
	store.updateSeriesSegment(promoted, 2)

	store.reset(2, nil)
	// Unpromoted boundaryRefs + densePreMetaDrop are evicted; denseMetaOnly (no segment) remains.
	for i, ref := range boundaryRefs {
		if i%2 == 0 {
			require.Equal(t, seriesStateActive, store.lookup(ref).state, "promoted ref=%d should remain active", ref)
		} else {
			require.Equal(t, seriesStateUnknown, store.lookup(ref).state, "unpromoted ref=%d should be evicted", ref)
		}
	}
	require.Equal(t, seriesStateUnknown, store.lookup(densePreMetaDrop).state)
	require.Equal(t, len(promoted), store.activeLen())
	require.Equal(t, 2, store.metadataLen())
	require.Equal(t, seriesStateMetadataOnly, store.lookup(denseMetaOnly).state)

	// Lower minSegment on a promoted dense page entry (seg=1 < p.minSegment=2) and verify reset(2) evicts it.
	store.updateSeriesSegment([]record.RefSeries{{Ref: boundaryRefs[0]}}, 1)
	store.reset(2, nil)
	require.Equal(t, seriesStateUnknown, store.lookup(boundaryRefs[0]).state)
	require.Equal(t, len(promoted)-1, store.activeLen())

	// Resetting at segment 3 removes the remaining promoted series, leaving only denseMetaOnly.
	store.reset(3, nil)
	require.Equal(t, 0, store.activeLen())
	require.Equal(t, 1, store.metadataLen())

	// Overwriting denseMetaOnly's segment and resetting reclaims stripe 0 completely (verifying p.used after metadataOnly promotion).
	store.updateSeriesSegment([]record.RefSeries{{Ref: denseMetaOnly}}, 3)
	store.reset(4, nil)
	require.Equal(t, 0, store.metadataLen())
	require.Nil(t, store.stripes[0].pages)
	require.Nil(t, store.stripes[0].sparse)
	require.Zero(t, store.stripes[0].maxSparseRef)

	// Exercise high starting page allocation without empty intermediate entries on an empty stripe.
	const (
		stripe1Base = chunks.HeadSeriesRef(seriesPageSize) // stIdx = 1, pIdx = 0, slot = 0.
		pageStride  = chunks.HeadSeriesRef(seriesPageSize * numSeriesStripes)
		highPageIdx = 65
		highRef0    = stripe1Base + highPageIdx*pageStride     // stIdx = 1, pIdx = 65, slot = 0.
		highRef1    = stripe1Base + highPageIdx*pageStride + 1 // stIdx = 1, pIdx = 65, slot = 1.
		page1Ref    = stripe1Base + pageStride                 // stIdx = 1, pIdx = 1, slot = 0.
	)
	require.Nil(t, store.stripes[1].pages)
	store.storeSeries([]record.RefSeries{
		{Ref: highRef0, Labels: labels.FromStrings("__name__", "high_first")},
		{Ref: page1Ref, Labels: labels.FromStrings("__name__", "page_one")},
		{Ref: highRef1, Labels: labels.FromStrings("__name__", "high_second")},
	}, 5, nil, nil, nil, nil)
	require.Len(t, store.stripes[1].pages, 2)
	require.Equal(t, "high_first", store.lookup(highRef0).labels.Get("__name__"))
	require.Equal(t, "high_second", store.lookup(highRef1).labels.Get("__name__"))

	var highDst [2]seriesEntry
	store.lookupSamples([]record.RefSample{{Ref: highRef0}, {Ref: highRef1}}, highDst[:], nil, nil, nil)
	require.Equal(t, "high_first", highDst[0].labels.Get("__name__"))
	require.Equal(t, "high_second", highDst[1].labels.Get("__name__"))

	// Allocate page 0 after page 1 and page 65 exist and verify noTransform keeps empty labels active
	// while stripping individual empty-valued labels to match labels.Builder.
	require.Nil(t, store.stripes[1].pages[0].slots)
	sb := labels.NewScratchBuilder(2)
	sb.Add("__name__", "keep_metric")
	sb.Add("empty_lbl", "")
	sb.Sort()
	withEmptyVal := sb.Labels()
	store.storeSeries([]record.RefSeries{
		{Ref: stripe1Base, Labels: labels.EmptyLabels()},
		{Ref: stripe1Base + 1, Labels: withEmptyVal},
	}, 5, nil, nil, nil, nil)
	require.NotNil(t, store.stripes[1].pages[0].slots)
	require.Equal(t, seriesStateActive, store.lookup(stripe1Base).state)
	testutil.RequireEqual(t, labels.FromStrings("__name__", "keep_metric"), store.lookup(stripe1Base+1).labels)

	t.Run("callbacks and segment invariants", func(t *testing.T) {
		t.Parallel()
		for _, withTransform := range []bool{false, true} {
			t.Run("transform="+strconv.FormatBool(withTransform), func(t *testing.T) {
				t.Parallel()
				var s seriesStore
				const (
					refCrossPage = chunks.HeadSeriesRef(((3<<seriesStripeBits)|5)<<seriesPageShift | 17)
					refHigh      = chunks.HeadSeriesRef(1 << 40)
					refMax       = chunks.HeadSeriesRef(math.MaxUint64)
					refDropped   = refCrossPage + 1
					refMetaOnly  = refCrossPage + 2
					refUnknown   = chunks.HeadSeriesRef(((7<<seriesStripeBits)|9)<<seriesPageShift | 4)
				)
				var (
					ext   []labels.Label
					rules []*relabel.Config
				)
				if withTransform {
					ext = extLabels
					rules = dropRule
				}
				kept := map[chunks.HeadSeriesRef]string{}
				deleted := map[chunks.HeadSeriesRef]string{}
				onKeep := func(ref chunks.HeadSeriesRef, lbls labels.Labels) { kept[ref] = lbls.String() }
				onDelete := func(ref chunks.HeadSeriesRef, lbls labels.Labels) { deleted[ref] = lbls.String() }

				s.storeMetadata([]record.RefMetadata{{Ref: refMetaOnly, Type: uint8(record.Gauge)}})
				s.updateSeriesSegment([]record.RefSeries{{Ref: refMetaOnly}, {Ref: refUnknown}}, 1)
				require.Nil(t, s.stripes[9].pages, "updateSeriesSegment must not allocate pages for unknown refs")

				batch := []record.RefSeries{
					{Ref: refCrossPage, Labels: labels.FromStrings("__name__", "m_cross")},
					{Ref: refHigh, Labels: labels.FromStrings("__name__", "m_high")},
					{Ref: refMax, Labels: labels.FromStrings("__name__", "m_max")},
					{Ref: refDropped, Labels: labels.FromStrings("__name__", "drop_me")},
				}
				s.storeSeries(batch, 1, ext, rules, onKeep, onDelete)
				s.updateSeriesSegment([]record.RefSeries{{Ref: refDropped}}, 4)

				wantKept := map[chunks.HeadSeriesRef]string{
					refCrossPage: s.lookup(refCrossPage).labels.String(),
					refHigh:      s.lookup(refHigh).labels.String(),
					refMax:       s.lookup(refMax).labels.String(),
				}
				if !withTransform {
					wantKept[refDropped] = s.lookup(refDropped).labels.String()
				}
				require.Equal(t, wantKept, kept)
				require.Empty(t, deleted)

				if withTransform {
					// Overwriting an active ref with a dropped series invokes onDelete with its prior active labels.
					prevLbls := s.lookup(refHigh).labels.String()
					s.storeSeries([]record.RefSeries{{Ref: refHigh, Labels: labels.FromStrings("__name__", "drop_now")}}, 2, ext, rules, onKeep, onDelete)
					require.Equal(t, map[chunks.HeadSeriesRef]string{refHigh: prevLbls}, deleted)
					require.Equal(t, seriesStateDropped, s.lookup(refHigh).state)
				}

				// Retain distinct segments (2 and 4) on the same page and confirm nextMin tracks the lower one.
				s.storeSeries([]record.RefSeries{
					{Ref: refCrossPage + 10, Labels: labels.FromStrings("__name__", "seg2")},
					{Ref: refCrossPage + 11, Labels: labels.FromStrings("__name__", "seg4")},
				}, 0, ext, rules, nil, nil)
				s.updateSeriesSegment([]record.RefSeries{{Ref: refCrossPage + 10}}, 2)
				s.updateSeriesSegment([]record.RefSeries{{Ref: refCrossPage + 11}}, 4)

				s.reset(2, onDelete)
				require.Equal(t, wantKept[refCrossPage], deleted[refCrossPage])
				require.Equal(t, wantKept[refMax], deleted[refMax])
				require.NotContains(t, deleted, refMetaOnly)
				if withTransform {
					require.Equal(t, seriesStateDropped, s.lookup(refDropped).state)
					require.NotContains(t, deleted, refDropped)
				}
				require.Equal(t, seriesStateActive, s.lookup(refCrossPage+10).state)
				require.Equal(t, seriesStateActive, s.lookup(refCrossPage+11).state)

				s.reset(3, onDelete)
				require.Equal(t, seriesStateUnknown, s.lookup(refCrossPage+10).state)
				require.Equal(t, seriesStateActive, s.lookup(refCrossPage+11).state)

				s.reset(5, onDelete)
				require.Equal(t, 0, s.activeLen())
				require.Nil(t, s.stripes[5].pages)
				require.Nil(t, s.stripes[5].sparse)
			})
		}
	})

	t.Run("sparse page demotion and compaction", func(t *testing.T) {
		t.Parallel()
		require.LessOrEqual(t, unsafe.Sizeof(seriesStripe{}), uintptr(64))

		var s seriesStore
		fullPage := make([]record.RefSeries, seriesPageSize)
		for i := range seriesPageSize {
			fullPage[i] = record.RefSeries{
				Ref:    chunks.HeadSeriesRef(i),
				Labels: labels.FromStrings("__name__", "m_"+strconv.Itoa(i)),
			}
		}
		s.storeSeries(fullPage, 0, nil, nil, nil, nil)
		require.Len(t, s.stripes[0].pages, 1)
		require.Nil(t, s.stripes[0].sparse)

		// Retaining one entry above the demotion threshold keeps the dense page intact.
		aboveThreshold := seriesPageDemoteThreshold + 1
		s.updateSeriesSegment(fullPage[:aboveThreshold], 2)
		s.reset(2, nil)
		require.Equal(t, aboveThreshold, s.activeLen())
		require.Len(t, s.stripes[0].pages, 1)
		require.Nil(t, s.stripes[0].sparse)
		require.Equal(t, int32(2), s.stripes[0].pages[0].minSegment)

		// Lowering minSegment on one dense entry and resetting drops occupancy to the
		// threshold, demoting the remaining entries (including ref 0) into stripe.sparse.
		s.updateSeriesSegment([]record.RefSeries{{Ref: 1}}, 1)
		s.reset(2, nil)
		require.Equal(t, seriesPageDemoteThreshold, s.activeLen())
		require.Nil(t, s.stripes[0].pages)
		require.Len(t, s.stripes[0].sparse, seriesPageDemoteThreshold)
		require.Equal(t, seriesPageDemoteThreshold, s.stripes[0].sparsePeak)
		require.Equal(t, chunks.HeadSeriesRef(aboveThreshold-1), s.stripes[0].maxSparseRef)
		require.Equal(t, seriesStateUnknown, s.lookup(1).state)
		require.Equal(t, "m_0", s.lookup(0).labels.Get("__name__"))

		// Updates to demoted refs (metadata, segment, re-store, drop) stay in sparse
		// without re-allocating a dense page.
		s.storeMetadata([]record.RefMetadata{{Ref: 0, Type: uint8(record.Counter), Help: "demoted-help"}})
		s.updateSeriesSegment([]record.RefSeries{{Ref: 0}}, 4)
		s.storeSeries([]record.RefSeries{{Ref: 2, Labels: labels.FromStrings("__name__", "m_2_updated")}}, 2, nil, nil, nil, nil)
		dropped := map[chunks.HeadSeriesRef]string{}
		s.storeSeries(
			[]record.RefSeries{{Ref: 3, Labels: labels.FromStrings("__name__", "drop_sparse")}},
			2, extLabels, dropRule, nil,
			func(ref chunks.HeadSeriesRef, lbls labels.Labels) { dropped[ref] = lbls.String() },
		)
		require.Nil(t, s.stripes[0].pages)
		require.Equal(t, "demoted-help", s.lookup(0).metadata.Value().Help)
		require.Equal(t, "m_2_updated", s.lookup(2).labels.Get("__name__"))
		require.Equal(t, seriesStateDropped, s.lookup(3).state)
		require.Contains(t, dropped, chunks.HeadSeriesRef(3))

		// Allocating a new ref in the same page range must not shadow demoted entries in sparse.
		const newPageRef = chunks.HeadSeriesRef(seriesPageSize - 1)
		s.storeSeries([]record.RefSeries{{Ref: newPageRef, Labels: labels.FromStrings("__name__", "m_paged")}}, 4, nil, nil, nil, nil)
		require.Len(t, s.stripes[0].pages, 1)

		var shardKeyMtx sync.RWMutex
		shardKeys := map[chunks.HeadSeriesRef]uint64{0: 111, newPageRef: 222}
		probeSamples := make([]record.RefSample, 0, 20)
		for range 4 {
			probeSamples = append(probeSamples,
				record.RefSample{Ref: 0},          // Demoted active with metadata.
				record.RefSample{Ref: 1},          // Evicted unknown.
				record.RefSample{Ref: 3},          // Demoted dropped.
				record.RefSample{Ref: newPageRef}, // Newly paged in same page index.
				record.RefSample{Ref: 9999},       // Unknown above maxSparseRef.
			)
		}
		for _, n := range []int{5, len(probeSamples)} {
			got := make([]seriesEntry, n)
			gotKeys := make([]uint64, n)
			for i := range got {
				got[i] = sentinel
				gotKeys[i] = 999
			}
			s.lookupSamples(probeSamples[:n], got, gotKeys, &shardKeyMtx, shardKeys)
			for i, smpl := range probeSamples[:n] {
				want, wantKey := s.lookupWithShardKey(smpl.Ref, &shardKeyMtx, shardKeys)
				require.Equal(t, want, got[i], "n=%d sample %d (ref=%d)", n, i, smpl.Ref)
				require.Equal(t, wantKey, gotKeys[i], "n=%d shardKey %d (ref=%d)", n, i, smpl.Ref)
			}
			// Also cover the nil-shardKeys fast path.
			for i := range got {
				got[i] = sentinel
			}
			s.lookupSamples(probeSamples[:n], got, nil, nil, nil)
			for i, smpl := range probeSamples[:n] {
				require.Equal(t, s.lookup(smpl.Ref), got[i], "nil-keys n=%d sample %d (ref=%d)", n, i, smpl.Ref)
			}
		}

		// Resetting to segment 4 evicts old sparse entries and compacts stripe.sparse,
		// while skipping page 0 whose minSegment (4) is not below 4.
		evicted := map[chunks.HeadSeriesRef]struct{}{}
		s.reset(4, func(ref chunks.HeadSeriesRef, _ labels.Labels) { evicted[ref] = struct{}{} })
		require.NotContains(t, evicted, chunks.HeadSeriesRef(0))
		require.NotContains(t, evicted, chunks.HeadSeriesRef(3), "dropped sparse ref must not trigger onDelete")
		require.Contains(t, evicted, chunks.HeadSeriesRef(2))
		require.Len(t, s.stripes[0].pages, 1)
		require.Len(t, s.stripes[0].sparse, 1)
		require.Equal(t, 1, s.stripes[0].sparsePeak)
		require.Zero(t, s.stripes[0].maxSparseRef)
		require.Equal(t, 2, s.activeLen())
		require.Equal(t, 1, s.metadataLen())

		// Promoting both refs to segment 5 and resetting to 5 scans page 0 (minSegment 4 < 5)
		// and demotes newPageRef into stripe.sparse.
		s.updateSeriesSegment([]record.RefSeries{{Ref: 0}, {Ref: newPageRef}}, 5)
		s.reset(5, nil)
		require.Nil(t, s.stripes[0].pages)
		require.Len(t, s.stripes[0].sparse, 2)
		require.Equal(t, 2, s.stripes[0].sparsePeak)
		require.Equal(t, newPageRef, s.stripes[0].maxSparseRef)
		require.Equal(t, 2, s.activeLen())
		require.Equal(t, 1, s.metadataLen())

		// Final reset reclaims sparse completely.
		s.reset(6, nil)
		require.Equal(t, 0, s.activeLen())
		require.Equal(t, 0, s.metadataLen())
		require.Nil(t, s.stripes[0].pages)
		require.Nil(t, s.stripes[0].sparse)
		require.Zero(t, s.stripes[0].sparsePeak)
		require.Zero(t, s.stripes[0].maxSparseRef)
	})

	t.Run("metadata-only entries are garbage collected", func(t *testing.T) {
		t.Parallel()
		var s seriesStore
		const (
			orphanRef = chunks.HeadSeriesRef(3)
			liveRef   = chunks.HeadSeriesRef(4)
		)
		// Metadata records for refs whose series records the watcher never sees,
		// e.g. a metadata record read after a concurrent SeriesReset evicted the
		// series entry of an already dead series.
		s.storeMetadata([]record.RefMetadata{
			{Ref: orphanRef, Type: uint8(record.Gauge)},
			{Ref: liveRef, Type: uint8(record.Counter)},
		})
		// The live series appears in a later checkpoint; the orphan does not.
		s.updateSeriesSegment([]record.RefSeries{{Ref: liveRef}}, 2)
		s.reset(2, nil)
		require.Equal(t, seriesStateMetadataOnly, s.lookup(liveRef).state, "metadata for a live series must survive reset")
		require.Equal(t, seriesStateUnknown, s.lookup(orphanRef).state, "orphaned metadata-only entry must be evicted")
		require.Equal(t, 1, s.metadataLen())

		// Once the live series falls behind the checkpoint too, its metadata goes with it.
		s.reset(3, nil)
		require.Equal(t, seriesStateUnknown, s.lookup(liveRef).state)
		require.Equal(t, 0, s.metadataLen())
	})
}

func TestQueueManager_ConcurrentAppendBackpressureAndSeriesReset(t *testing.T) {
	t.Parallel()

	for _, maxBatch := range []int{1, 10} {
		t.Run("max_batch="+strconv.Itoa(maxBatch), func(t *testing.T) {
			t.Parallel()

			recClient := NewTestWriteClient(remoteapi.WriteV2MessageType)
			client := &MockWriteClient{
				StoreFunc: func(ctx context.Context, req []byte, attempt int) (WriteResponseStats, error) {
					// Small delay so shard queues fill and exercise drained wakeups.
					select {
					case <-time.After(time.Millisecond):
					case <-ctx.Done():
						return WriteResponseStats{}, ctx.Err()
					}
					return recClient.Store(ctx, req, attempt)
				},
				NameFunc:     recClient.Name,
				EndpointFunc: recClient.Endpoint,
			}

			cfg := config.DefaultQueueConfig
			cfg.MinShards = 4
			cfg.MaxShards = 4
			cfg.MaxSamplesPerSend = maxBatch
			cfg.Capacity = maxBatch * 2
			cfg.BatchSendDeadline = model.Duration(10 * time.Millisecond)

			qm := newTestQueueManager(t, cfg, config.DefaultMetadataConfig, 5*time.Second, client, remoteapi.WriteV2MessageType)

			const activeSeries = 200
			var initial []record.RefSeries
			var initialMeta []record.RefMetadata
			for i := range activeSeries {
				ref := chunks.HeadSeriesRef(i + 1)
				initial = append(initial, record.RefSeries{
					Ref:    ref,
					Labels: labels.FromStrings("__name__", "active_metric", "idx", strconv.Itoa(i)),
				})
				initialMeta = append(initialMeta, record.RefMetadata{
					Ref:  ref,
					Type: uint8(record.Counter),
					Help: "active counter",
				})
			}
			qm.StoreSeries(initial, 10)
			qm.StoreMetadata(initialMeta)

			qm.Start()

			// Run concurrent ephemeral series churn + SeriesReset alongside Append.
			var wg sync.WaitGroup
			stopChurn := make(chan struct{})
			wg.Go(func() {
				seg := 1
				for {
					select {
					case <-stopChurn:
						return
					default:
					}
					ephemeral := []record.RefSeries{
						{Ref: chunks.HeadSeriesRef(10_000 + seg), Labels: labels.FromStrings("__name__", "churn")},
					}
					qm.StoreSeries(ephemeral, seg)
					qm.UpdateSeriesSegment(initial, 10)
					qm.SeriesReset(seg + 1)
					seg++
					if seg >= 9 {
						seg = 1
					}
				}
			})

			samples := make([]record.RefSample, activeSeries)
			for round := range 5 {
				for i := range activeSeries {
					samples[i] = record.RefSample{
						Ref: chunks.HeadSeriesRef(i + 1),
						T:   int64(1_000_000 + round*1000 + i),
						V:   float64(round),
					}
				}
				require.True(t, qm.Append(samples))
			}

			close(stopChurn)
			wg.Wait()
			qm.Stop()

			require.Zero(t, client_testutil.ToFloat64(qm.metrics.droppedSamplesTotal.WithLabelValues(reasonUnintentionalDroppedSeries)))
			require.Zero(t, client_testutil.ToFloat64(qm.metrics.failedSamplesTotal))
			require.Zero(t, client_testutil.ToFloat64(qm.metrics.pendingSamples))
			require.Equal(t, 5*activeSeries, deepLen(recClient.receivedSamples))
			for i, s := range initial {
				got := recClient.receivedSamples[s.Labels.String()]
				require.Len(t, got, 5, "series %d (%s)", i, s.Labels)
				for round := range 5 {
					require.Equal(t, int64(1_000_000+round*1000+i), got[round].Timestamp)
					require.Equal(t, float64(round), got[round].Value)
				}
			}
		})
	}
}

func TestShards_TryEnqueueBatchPartialMultiShard(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultQueueConfig
	cfg.MinShards = 2
	cfg.MaxShards = 2
	cfg.MaxSamplesPerSend = 2
	cfg.Capacity = 2 // 1 batch of 2 in batchQueue + 1 partial batch of <2 in q.batch (max 3 buffered before blocking).

	qm := newTestQueueManager(t, cfg, config.DefaultMetadataConfig, defaultFlushDeadline, NewTestBlockedWriteClient(), remoteapi.WriteV2MessageType)
	// Populate 2 shard queues without starting background runShard consumers so we can
	// deterministically inspect partial acceptance and compaction.
	qm.shards.queues = []*queue{
		newQueue(cfg.MaxSamplesPerSend, cfg.Capacity),
		newQueue(cfg.MaxSamplesPerSend, cfg.Capacity),
	}

	// Pre-fill shard 1 (1 full batch of 2 in batchQueue + 1 item in partial batch = 3 items).
	// Next item on shard 1 will fill the partial batch to 2 and fail flushFullBatchLocked().
	require.Equal(t, 3, qm.shards.queues[1].appendShardedItems([]shardedItem{
		{ts: timeSeries{timestamp: 100}},
		{ts: timeSeries{timestamp: 101}},
		{ts: timeSeries{timestamp: 102}},
	}))

	sc := &appendScratch{
		items: []shardedItem{
			{shardKey: 0, ts: timeSeries{timestamp: 1000, value: 1, sType: tSample}}, // Shard 0 (even key).
			{shardKey: 1, ts: timeSeries{timestamp: 5000, value: 2, sType: tSample}}, // Shard 1 (odd key, blocked).
			{shardKey: 2, ts: timeSeries{timestamp: 2000, value: 3, sType: tSample}}, // Shard 0 (even key).
			{shardKey: 3, ts: timeSeries{timestamp: 6000, value: 4, sType: tSample}}, // Shard 1 (odd key, blocked).
		},
	}

	blocked, _ := qm.shards.tryEnqueueBatch(sc, tSample, 6000)
	require.Same(t, qm.shards.queues[1], blocked)
	// Only the 2 shard-0 items were accepted; the 2 shard-1 items must remain compacted in sc.items.
	require.Len(t, sc.items, 2)
	require.Equal(t, uint64(1), sc.items[0].shardKey)
	require.Equal(t, uint64(3), sc.items[1].shardKey)
	require.Equal(t, 2.0, client_testutil.ToFloat64(qm.metrics.pendingSamples))
	require.Equal(t, 2.0, qm.metrics.highestTimestamp.Get()) // 2000ms / 1000 = 2s (not 6000ms from unaccepted shard 1).

	// Drain 1 batch from shard 1 and retry: now the remaining 2 shard-1 items are accepted.
	_ = qm.shards.queues[1].Batch()
	blocked, _ = qm.shards.tryEnqueueBatch(sc, tSample, 6000)
	require.Nil(t, blocked)
	require.Empty(t, sc.items)
	require.Equal(t, 4, sc.usedItems)
	require.Equal(t, 4.0, client_testutil.ToFloat64(qm.metrics.pendingSamples))
	require.Equal(t, 6.0, qm.metrics.highestTimestamp.Get()) // 6000ms / 1000 = 6s.

	// Reset must clear all 4 high-water slots even though len(sc.items) is already 0.
	sc.reset()
	require.Zero(t, sc.usedItems)
	require.Empty(t, sc.items)
	for i := range cap(sc.items) {
		require.Zero(t, sc.items[:cap(sc.items)][i], "slot %d should be cleared", i)
	}
}

func TestAppendScratch_ResetBounded(t *testing.T) {
	t.Parallel()

	sentinelEntry := seriesEntry{state: seriesStateActive, labels: labels.FromStrings("__name__", "sentinel")}
	sentinelItem := shardedItem{
		shardKey: 42,
		ts: timeSeries{
			seriesLabels: labels.FromStrings("__name__", "sentinel"),
			timestamp:    1234,
			sType:        tSample,
		},
	}

	t.Run("high_water_after_resetItems", func(t *testing.T) {
		t.Parallel()

		sc := &appendScratch{items: make([]shardedItem, 0, 8)}
		// Seed sentinels past the used range to verify reset does not zero untouched capacity.
		for i := range 6 {
			sc.entries[i] = sentinelEntry
		}
		backing := sc.items[:cap(sc.items)]
		for i := range backing {
			backing[i] = sentinelItem
		}

		sc.usedEntries = 3
		sc.items = backing[:4]
		sc.resetItems()
		// A smaller second batch must not shrink the recorded high-water mark.
		sc.items = backing[:2]
		sc.reset()

		require.Zero(t, sc.usedEntries)
		require.Zero(t, sc.usedItems)
		require.Empty(t, sc.items)
		for i := range 3 {
			require.Zero(t, sc.entries[i], "entry %d should be cleared", i)
		}
		for i := 3; i < 6; i++ {
			require.Equal(t, sentinelEntry, sc.entries[i], "entry %d past usedEntries should stay untouched", i)
		}
		for i := range 4 {
			require.Zero(t, backing[i], "item %d should be cleared", i)
		}
		for i := 4; i < len(backing); i++ {
			require.Equal(t, sentinelItem, backing[i], "item %d past usedItems should stay untouched", i)
		}
	})

	t.Run("unflushed_items_on_early_return", func(t *testing.T) {
		t.Parallel()

		sc := &appendScratch{items: make([]shardedItem, 0, 6)}
		backing := sc.items[:cap(sc.items)]
		for i := range backing {
			backing[i] = sentinelItem
		}

		// Items appended without resetItems or tryEnqueueBatch must still be cleared up to len(items).
		sc.items = backing[:3]
		sc.reset()

		require.Zero(t, sc.usedItems)
		require.Empty(t, sc.items)
		for i := range 3 {
			require.Zero(t, backing[i], "item %d should be cleared", i)
		}
		for i := 3; i < len(backing); i++ {
			require.Equal(t, sentinelItem, backing[i], "item %d past len should stay untouched", i)
		}
	})
}
