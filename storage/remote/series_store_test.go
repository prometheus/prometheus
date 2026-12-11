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
	"math"
	"strconv"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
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
	dst := make([]seriesEntry, len(samples))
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
	require.Equal(t, seriesStateMetadataOnly, store.lookup(denseMetaOnly).state)

	// Lower minSegment on a promoted dense page entry (seg=1 < p.minSegment=2) and verify reset(2) evicts it.
	store.updateSeriesSegment([]record.RefSeries{{Ref: boundaryRefs[0]}}, 1)
	store.reset(2, nil)
	require.Equal(t, seriesStateUnknown, store.lookup(boundaryRefs[0]).state)
	require.Equal(t, len(promoted)-1, store.activeLen())

	// Resetting at segment 3 removes the remaining promoted series.
	store.reset(3, nil)
	require.Equal(t, 0, store.activeLen())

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

	// Allocate page 0 after page 1 and page 65 exist and verify noTransform keeps empty labels active.
	require.Nil(t, store.stripes[1].pages[0].slots)
	store.storeSeries([]record.RefSeries{
		{Ref: stripe1Base, Labels: labels.EmptyLabels()},
	}, 5, nil, nil, nil, nil)
	require.NotNil(t, store.stripes[1].pages[0].slots)
	require.Equal(t, seriesStateActive, store.lookup(stripe1Base).state)
}
