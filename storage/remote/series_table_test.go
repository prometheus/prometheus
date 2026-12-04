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
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"unique"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
)

// seriesTableOracle mirrors QueueManager's original 4-map representation to
// verify exact behavioral parity across randomized operations.
type seriesTableOracle struct {
	lbls    map[chunks.HeadSeriesRef]labels.Labels
	meta    map[chunks.HeadSeriesRef]unique.Handle[metadata.Metadata]
	dropped map[chunks.HeadSeriesRef]struct{}
	segs    map[chunks.HeadSeriesRef]int32
}

func newSeriesTableOracle() *seriesTableOracle {
	return &seriesTableOracle{
		lbls:    make(map[chunks.HeadSeriesRef]labels.Labels),
		meta:    make(map[chunks.HeadSeriesRef]unique.Handle[metadata.Metadata]),
		dropped: make(map[chunks.HeadSeriesRef]struct{}),
		segs:    make(map[chunks.HeadSeriesRef]int32),
	}
}

func (o *seriesTableOracle) setSeries(ref chunks.HeadSeriesRef, l labels.Labels, dropped bool, seg int32) {
	o.segs[ref] = seg
	if dropped {
		delete(o.lbls, ref)
		o.dropped[ref] = struct{}{}
		return
	}
	delete(o.dropped, ref)
	o.lbls[ref] = l
}

func (o *seriesTableOracle) setMeta(ref chunks.HeadSeriesRef, m unique.Handle[metadata.Metadata]) {
	if metadata.IsZeroHandle(m) {
		delete(o.meta, ref)
		return
	}
	o.meta[ref] = m
}

func (o *seriesTableOracle) updateSeg(ref chunks.HeadSeriesRef, seg int32) {
	if _, ok := o.segs[ref]; ok {
		o.segs[ref] = seg
	}
}

func (o *seriesTableOracle) reset(minSeg int32) map[chunks.HeadSeriesRef]struct{} {
	deleted := make(map[chunks.HeadSeriesRef]struct{})
	for ref, seg := range o.segs {
		if seg >= minSeg {
			continue
		}
		deleted[ref] = struct{}{}
		delete(o.segs, ref)
		delete(o.lbls, ref)
		delete(o.meta, ref)
		delete(o.dropped, ref)
	}
	return deleted
}

func TestSeriesTable_DifferentialOracle(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(42, 1337))
	tbl := newSeriesTable()
	oracle := newSeriesTableOracle()

	// Pool of refs spanning dense clusters, sparse clusters, page boundaries,
	// and very large 64-bit refs.
	refs := make([]chunks.HeadSeriesRef, 0, 1200)
	for i := range 600 {
		refs = append(refs, chunks.HeadSeriesRef(i))
	}
	for i := range 200 {
		refs = append(refs, chunks.HeadSeriesRef(10000+i*17))
	}
	for i := range 200 {
		refs = append(refs, chunks.HeadSeriesRef(100000+i*256+(i%5)))
	}
	refs = append(refs,
		chunks.HeadSeriesRef(1<<50),
		chunks.HeadSeriesRef((1<<50)+1),
		chunks.HeadSeriesRef((1<<50)+255),
		chunks.HeadSeriesRef(math.MaxUint64-1),
		chunks.HeadSeriesRef(math.MaxUint64),
	)

	metas := []unique.Handle[metadata.Metadata]{
		{},
		unique.Make(metadata.Metadata{Type: model.MetricTypeCounter, Unit: "seconds", Help: "help1"}),
		unique.Make(metadata.Metadata{Type: model.MetricTypeGauge, Unit: "bytes", Help: "help2"}),
		unique.Make(metadata.Metadata{Type: model.MetricTypeHistogram, Unit: "", Help: "help3"}),
	}

	var segMtx sync.Mutex
	verifyAll := func(step int) {
		t.Helper()
		require.Equal(t, len(oracle.lbls), tbl.labelsLen(), "labelsLen mismatch at step %d", step)
		require.Equal(t, len(oracle.meta), tbl.metaLen(), "metaLen mismatch at step %d", step)

		for _, ref := range refs {
			gotLbls, gotMeta, gotState := tbl.get(ref)
			wantLbls, kept := oracle.lbls[ref]
			_, dropped := oracle.dropped[ref]
			switch {
			case kept:
				require.Equal(t, seriesKept, gotState, "ref %d step %d", ref, step)
				require.True(t, labels.Equal(wantLbls, gotLbls), "labels mismatch ref %d step %d", ref, step)
				require.Equal(t, oracle.meta[ref], gotMeta, "meta mismatch ref %d step %d", ref, step)
			case dropped:
				require.Equal(t, seriesDropped, gotState, "ref %d step %d", ref, step)
				require.True(t, gotLbls.IsEmpty(), "dropped labels not empty ref %d step %d", ref, step)
			default:
				require.Equal(t, seriesUnknown, gotState, "ref %d step %d", ref, step)
				require.True(t, gotLbls.IsEmpty(), "unknown labels not empty ref %d step %d", ref, step)
			}
		}
	}

	var segClock int32 = 1
	for step := range 2000 {
		op := rng.IntN(100)
		switch {
		case op < 45:
			// Batch setSeries (dense + random).
			batchSize := 1 + rng.IntN(32)
			var lastPageID uint64
			var lastPage *seriesPage
			seg := segClock + int32(rng.IntN(3))
			for range batchSize {
				ref := refs[rng.IntN(len(refs))]
				dropped := rng.IntN(4) == 0
				var l labels.Labels
				if !dropped {
					l = labels.FromStrings("__name__", "m", "ref", strconv.FormatUint(uint64(ref), 10), "s", strconv.Itoa(step))
				}
				tbl.setSeries(ref, l, dropped, seg, rng.IntN(2) == 0, &lastPageID, &lastPage)
				oracle.setSeries(ref, l, dropped, seg)
			}
		case op < 70:
			// Metadata updates (including before StoreSeries and clears to zero).
			for range 1 + rng.IntN(10) {
				ref := refs[rng.IntN(len(refs))]
				m := metas[rng.IntN(len(metas))]
				tbl.setMeta(ref, m, segMtx.Lock, segMtx.Unlock)
				oracle.setMeta(ref, m)
			}
		case op < 88:
			// UpdateSegmentRefs or UpdateSegmentSeries.
			seg := segClock + int32(rng.IntN(4))
			batchSize := 1 + rng.IntN(40)
			if rng.IntN(2) == 0 {
				batch := make([]chunks.HeadSeriesRef, batchSize)
				for i := range batch {
					ref := refs[rng.IntN(len(refs))]
					batch[i] = ref
					oracle.updateSeg(ref, seg)
				}
				tbl.updateSegmentRefs(batch, seg)
			} else {
				batch := make([]record.RefSeries, batchSize)
				for i := range batch {
					ref := refs[rng.IntN(len(refs))]
					batch[i] = record.RefSeries{Ref: ref}
					oracle.updateSeg(ref, seg)
				}
				tbl.updateSegmentSeries(batch, seg)
			}
		default:
			// Reset at advancing minSeg.
			segClock += int32(rng.IntN(3))
			gotDeleted := make(map[chunks.HeadSeriesRef]struct{})
			tbl.reset(segClock, func(ref chunks.HeadSeriesRef) {
				_, dup := gotDeleted[ref]
				require.False(t, dup, "duplicate onDelete for ref %d at step %d", ref, step)
				gotDeleted[ref] = struct{}{}
			})
			wantDeleted := oracle.reset(segClock)
			require.Equal(t, wantDeleted, gotDeleted, "deleted set mismatch at step %d", step)
			verifyAll(step)
		}

		if step%200 == 0 {
			verifyAll(step)
		}
	}
	verifyAll(2000)
}

func TestSeriesTable_ShrinksAndDemotes(t *testing.T) {
	t.Parallel()

	tbl := newSeriesTable()
	const total = 100_000
	lset := labels.FromStrings("__name__", "test_metric", "job", "demo")

	var lastPageID uint64
	var lastPage *seriesPage
	for i := range total {
		seg := int32(1)
		if i%100 == 0 {
			// 1% long-lived survivors scattered across every dense page.
			seg = 5
		}
		tbl.setSeries(chunks.HeadSeriesRef(i), lset, false, seg, false, &lastPageID, &lastPage)
	}

	require.Equal(t, total, tbl.labelsLen())
	expectedPages := (total + seriesPageSize - 1) / seriesPageSize
	require.Len(t, tbl.pages, expectedPages)
	for _, p := range tbl.pages {
		require.NotNil(t, p.dense, "expected full page to be dense")
	}

	// Expire 99% of series; each page has 2-3 survivors and must demote to sparse.
	tbl.reset(5, nil)
	require.Equal(t, total/100, tbl.labelsLen())
	require.Len(t, tbl.pages, expectedPages)
	for _, p := range tbl.pages {
		require.Nil(t, p.dense, "expected sparse survivor page to demote")
		require.NotNil(t, p.sparse)
		require.LessOrEqual(t, int(p.sparse.length), 3)
	}

	// Expire the remaining 1%; all pages must disappear and peakPages must reset.
	tbl.reset(6, nil)
	require.Zero(t, tbl.labelsLen())
	require.Empty(t, tbl.pages)
	require.Zero(t, tbl.peakPages)
}

func TestSeriesTable_DroppedOnlyNoLabelsSlab(t *testing.T) {
	t.Parallel()

	tbl := newSeriesTable()
	var lastPageID uint64
	var lastPage *seriesPage
	for i := range 1000 {
		tbl.setSeries(chunks.HeadSeriesRef(i), labels.EmptyLabels(), true, 1, false, &lastPageID, &lastPage)
	}

	require.Zero(t, tbl.labelsLen())
	for _, p := range tbl.pages {
		require.NotNil(t, p.dense)
		require.Nil(t, p.dense.labels, "dropped-only dense page must not allocate labels slab")
		require.Nil(t, p.dense.meta, "page without metadata must not allocate meta slab")
	}

	// Promoting one ref from dropped to kept allocates labels slab; dropping it again releases it.
	ref := chunks.HeadSeriesRef(10)
	tbl.setSeries(ref, labels.FromStrings("__name__", "kept"), false, 1, false, &lastPageID, &lastPage)
	require.Equal(t, 1, tbl.labelsLen())
	p := tbl.pages[0]
	require.NotNil(t, p.dense.labels)

	tbl.setSeries(ref, labels.EmptyLabels(), true, 1, false, &lastPageID, &lastPage)
	require.Zero(t, tbl.labelsLen())
	require.Nil(t, p.dense.labels, "labels slab must be released once keptCount drops to zero")
}

func TestSeriesTable_ConcurrentAccess(t *testing.T) {
	t.Parallel()

	tbl := newSeriesTable()
	var seriesMtx sync.Mutex
	var segMtx sync.Mutex

	const numRefs = 2048
	lset := labels.FromStrings("__name__", "concurrent_metric")
	metaHandle := unique.Make(metadata.Metadata{Type: model.MetricTypeCounter, Help: "c"})

	var wg sync.WaitGroup
	// Goroutine 1: StoreSeries + SeriesReset (acquires seriesMtx then segMtx).
	wg.Go(func() {
		for round := range 20 {
			seriesMtx.Lock()
			segMtx.Lock()
			var lastPageID uint64
			var lastPage *seriesPage
			seg := int32(round + 1)
			for i := range numRefs {
				ref := chunks.HeadSeriesRef(round*256 + i)
				tbl.setSeries(ref, lset, i%7 == 0, seg, i%2 == 0, &lastPageID, &lastPage)
			}
			if round > 1 {
				tbl.reset(int32(round-1), nil)
			}
			segMtx.Unlock()
			seriesMtx.Unlock()
		}
	})

	// Goroutine 2: Append-style lookups + StoreMetadata (acquires seriesMtx).
	wg.Go(func() {
		for round := range 40 {
			seriesMtx.Lock()
			for i := range numRefs {
				ref := chunks.HeadSeriesRef((round/2)*256 + i)
				_, _, _ = tbl.get(ref)
				if i%13 == 0 {
					tbl.setMeta(ref, metaHandle, segMtx.Lock, segMtx.Unlock)
				}
			}
			seriesMtx.Unlock()
		}
	})

	// Goroutine 3: Checkpoint GC UpdateSeriesSegmentRefs (acquires only segMtx).
	wg.Go(func() {
		refs := make([]chunks.HeadSeriesRef, numRefs)
		for round := range 40 {
			for i := range refs {
				refs[i] = chunks.HeadSeriesRef((round/2)*256 + i)
			}
			segMtx.Lock()
			tbl.updateSegmentRefs(refs, int32(round/2+1))
			segMtx.Unlock()
		}
	})

	wg.Wait()
}
