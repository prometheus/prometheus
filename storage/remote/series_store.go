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
	"maps"
	"math"
	"sync"
	"unique"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
)

const (
	seriesStripeBits = 6
	numSeriesStripes = 1 << seriesStripeBits // 64 stripes.
	seriesStripeMask = numSeriesStripes - 1

	// Each page holds 512 consecutive HeadSeriesRefs (16 KiB with default stringlabels
	// on 64-bit; 20 KiB with dedupelabels or slicelabels) belonging to a single stripe.
	// Because TSDB and Agent allocate HeadSeriesRefs monotonically (1, 2, 3, ...),
	// paged indexing keeps per-sample lookups compact and cache-friendly.
	seriesPageShift = 9
	seriesPageSize  = 1 << seriesPageShift
	seriesPageMask  = seriesPageSize - 1

	// Demote pages at or below 25% occupancy during reset into a compact per-stripe map
	// so long-lived survivors interleaved with churned refs do not pin 16-20 KiB pages.
	seriesPageDemoteThreshold = seriesPageSize / 4

	lookupChunkSize        = 1024
	maxPooledPreparedSlice = 4096
)

type seriesState uint8

const (
	seriesStateUnknown seriesState = iota
	seriesStateMetadataOnly
	seriesStateDropped
	seriesStateActive
)

// seriesEntry stores all per-series QueueManager state in a single 32-byte value
// under default stringlabels on 64-bit (40 bytes under dedupelabels and slicelabels),
// so Append resolves labels, metadata, and drop status in one load.
type seriesEntry struct {
	labels     labels.Labels
	metadata   unique.Handle[metadata.Metadata]
	segment    int32
	state      seriesState
	hasSegment bool
}

// seriesPage holds exactly 512 entries with no trailing header so heap allocations
// match Go's exact runtime size class (16 KiB for stringlabels, 20 KiB for
// dedupelabels/slicelabels) without internal fragmentation.
type seriesPage [seriesPageSize]seriesEntry

type seriesPageSlot struct {
	slots      *seriesPage
	minSegment int32 // Lower bound on segment across all hasSegment entries in slots.
	used       uint16
}

type seriesStripe struct {
	mtx          sync.RWMutex
	pages        map[uint64]seriesPageSlot
	sparse       map[chunks.HeadSeriesRef]seriesEntry // Entries demoted from sparse pages during reset; disjoint from pages.
	maxSparseRef chunks.HeadSeriesRef                 // Upper bound on keys in sparse to skip map probes for newer refs.
	sparsePeak   int                                  // Peak len(sparse) since last compaction, used to shrink after churn.
	// Pad to 64 bytes on 64-bit (RWMutex 24B + 2 maps 16B + uint64 8B + int 8B + 8B pad = 64B) to avoid false sharing.
	_ [8]byte
}

// seriesStore tracks relabeled series, metadata, dropped state, and WAL segment indexes
// across cache-line-padded stripes. Never lock more than one stripe at a time.
type seriesStore struct {
	stripes [numSeriesStripes]seriesStripe
}

type preparedSeries struct {
	ref    chunks.HeadSeriesRef
	labels labels.Labels
	keep   bool
}

var (
	seriesBuilderPool = sync.Pool{
		New: func() any {
			return labels.NewBuilder(labels.EmptyLabels())
		},
	}
	preparedSeriesPool = sync.Pool{
		New: func() any {
			s := make([]preparedSeries, 0, 512)
			return &s
		},
	}
)

func stripeIndex(ref chunks.HeadSeriesRef) int {
	return int((uint64(ref) >> seriesPageShift) & seriesStripeMask)
}

func pageAndSlot(ref chunks.HeadSeriesRef) (pageIdx, slot uint64) {
	u := uint64(ref)
	return u >> (seriesPageShift + seriesStripeBits), u & seriesPageMask
}

func (st *seriesStripe) lookupLocked(ref chunks.HeadSeriesRef) seriesEntry {
	pIdx, slot := pageAndSlot(ref)
	if slots := st.pages[pIdx].slots; slots != nil {
		if e := slots[slot]; e.state != seriesStateUnknown {
			return e
		}
	}
	if st.sparse != nil && ref <= st.maxSparseRef {
		return st.sparse[ref]
	}
	return seriesEntry{}
}

func resolveShardKey(ref chunks.HeadSeriesRef, state seriesState, seriesShardKeys map[chunks.HeadSeriesRef]uint64) uint64 {
	if state != seriesStateActive {
		return 0
	}
	if key, ok := seriesShardKeys[ref]; ok {
		return key
	}
	return uint64(ref)
}

func (s *seriesStore) lookup(ref chunks.HeadSeriesRef) seriesEntry {
	st := &s.stripes[stripeIndex(ref)]
	st.mtx.RLock()
	e := st.lookupLocked(ref)
	st.mtx.RUnlock()
	return e
}

// lookupWithShardKey resolves ref and (when seriesShardKeys is non-nil) its shard routing
// key under the same stripe read lock so concurrent SeriesReset cannot split the lookup.
func (s *seriesStore) lookupWithShardKey(ref chunks.HeadSeriesRef, shardKeyMtx *sync.RWMutex, seriesShardKeys map[chunks.HeadSeriesRef]uint64) (seriesEntry, uint64) {
	st := &s.stripes[stripeIndex(ref)]
	st.mtx.RLock()
	e := st.lookupLocked(ref)
	shardKey := uint64(ref)
	if seriesShardKeys != nil {
		shardKeyMtx.RLock()
		shardKey = resolveShardKey(ref, e.state, seriesShardKeys)
		shardKeyMtx.RUnlock()
	}
	st.mtx.RUnlock()
	return e, shardKey
}

// lookupSamples resolves refs for samples into dst (len(dst) >= len(samples),
// len(samples) <= lookupChunkSize). When seriesShardKeys is non-nil, len(shardKeys)
// must be at least len(samples); shard keys are resolved under each stripe read lock
// alongside the series entries.
func (s *seriesStore) lookupSamples(samples []record.RefSample, dst []seriesEntry, shardKeys []uint64, shardKeyMtx *sync.RWMutex, seriesShardKeys map[chunks.HeadSeriesRef]uint64) {
	n := len(samples)
	if n == 0 {
		return
	}
	if n <= 16 {
		curStripe := -1
		var stripe *seriesStripe
		for i := range samples {
			ref := samples[i].Ref
			stIdx := stripeIndex(ref)
			if stIdx != curStripe {
				if stripe != nil {
					if seriesShardKeys != nil {
						shardKeyMtx.RUnlock()
					}
					stripe.mtx.RUnlock()
				}
				curStripe = stIdx
				stripe = &s.stripes[stIdx]
				stripe.mtx.RLock()
				if seriesShardKeys != nil {
					shardKeyMtx.RLock()
				}
			}
			e := stripe.lookupLocked(ref)
			dst[i] = e
			if seriesShardKeys != nil {
				shardKeys[i] = resolveShardKey(ref, e.state, seriesShardKeys)
			}
		}
		if stripe != nil {
			if seriesShardKeys != nil {
				shardKeyMtx.RUnlock()
			}
			stripe.mtx.RUnlock()
		}
		return
	}

	var (
		counts      [numSeriesStripes]uint16
		offsets     [numSeriesStripes + 1]uint16
		cursors     [numSeriesStripes]uint16
		order       [lookupChunkSize]uint16
		orderedRefs [lookupChunkSize]chunks.HeadSeriesRef
	)
	for i := range samples {
		counts[stripeIndex(samples[i].Ref)]++
	}
	for st := range numSeriesStripes {
		offsets[st+1] = offsets[st] + counts[st]
	}
	cursors = *(*[numSeriesStripes]uint16)(offsets[:numSeriesStripes])
	for i := range samples {
		ref := samples[i].Ref
		st := stripeIndex(ref)
		pos := cursors[st]
		order[pos] = uint16(i)
		orderedRefs[pos] = ref
		cursors[st] = pos + 1
	}

	for st := range numSeriesStripes {
		start, end := offsets[st], offsets[st+1]
		if start == end {
			continue
		}
		stripe := &s.stripes[st]
		stripe.mtx.RLock()
		pages := stripe.pages
		sparse := stripe.sparse
		maxSparseRef := stripe.maxSparseRef
		var (
			cachedPIdx  uint64
			cachedSlots *seriesPage
		)
		if seriesShardKeys == nil {
			for k := start; k < end; k++ {
				ref := orderedRefs[k]
				pIdx, slot := pageAndSlot(ref)
				slots := cachedSlots
				if len(pages) > 0 && (slots == nil || pIdx != cachedPIdx) {
					slots = pages[pIdx].slots
					cachedPIdx = pIdx
					cachedSlots = slots
				}
				var e seriesEntry
				if slots != nil {
					e = slots[slot]
				}
				if e.state == seriesStateUnknown && sparse != nil && ref <= maxSparseRef {
					e = sparse[ref]
				}
				dst[order[k]] = e
			}
		} else {
			shardKeyMtx.RLock()
			for k := start; k < end; k++ {
				ref := orderedRefs[k]
				pIdx, slot := pageAndSlot(ref)
				slots := cachedSlots
				if len(pages) > 0 && (slots == nil || pIdx != cachedPIdx) {
					slots = pages[pIdx].slots
					cachedPIdx = pIdx
					cachedSlots = slots
				}
				var e seriesEntry
				if slots != nil {
					e = slots[slot]
				}
				if e.state == seriesStateUnknown && sparse != nil && ref <= maxSparseRef {
					e = sparse[ref]
				}
				idx := order[k]
				dst[idx] = e
				shardKeys[idx] = resolveShardKey(ref, e.state, seriesShardKeys)
			}
			shardKeyMtx.RUnlock()
		}
		stripe.mtx.RUnlock()
	}
}

// stripePageCursor holds one stripe write lock and caches the last resolved page descriptor
// so sequential writes in storeSeries, storeMetadata, and updateSeriesSegment perform at most
// one map lookup and descriptor write-back per 512-entry page.
type stripePageCursor struct {
	stripe *seriesStripe
	stIdx  int
	pIdx   uint64
	page   seriesPageSlot
	dirty  bool
}

func (c *stripePageCursor) flush() {
	if c.dirty {
		c.stripe.pages[c.pIdx] = c.page
		c.dirty = false
	}
	c.page = seriesPageSlot{}
}

func (c *stripePageCursor) close() {
	if c.stripe != nil {
		c.flush()
		c.stripe.mtx.Unlock()
		c.stripe = nil
	}
}

func (c *stripePageCursor) lockStripe(s *seriesStore, ref chunks.HeadSeriesRef) {
	stIdx := stripeIndex(ref)
	if c.stripe == nil || stIdx != c.stIdx {
		if c.stripe != nil {
			c.flush()
			c.stripe.mtx.Unlock()
		}
		c.stIdx = stIdx
		c.stripe = &s.stripes[stIdx]
		c.stripe.mtx.Lock()
	}
}

func (c *stripePageCursor) seekPage(ref chunks.HeadSeriesRef, create bool) (*seriesPage, uint64) {
	if !create && len(c.stripe.pages) == 0 {
		return nil, 0
	}
	pIdx, slot := pageAndSlot(ref)
	if c.page.slots == nil || pIdx != c.pIdx {
		c.flush()
		c.pIdx = pIdx
		c.page = c.stripe.pages[pIdx]
		if c.page.slots == nil && create {
			if c.stripe.pages == nil {
				c.stripe.pages = make(map[uint64]seriesPageSlot)
			}
			c.page = seriesPageSlot{slots: new(seriesPage), minSegment: math.MaxInt32}
			c.dirty = true
		}
	}
	return c.page.slots, slot
}

func (c *stripePageCursor) writeEntry(s *seriesStore, ref chunks.HeadSeriesRef, update func(prev seriesEntry) seriesEntry) {
	c.lockStripe(s, ref)
	// Update demoted refs in place so writes never duplicate them into a page or
	// re-allocate a 16-20 KiB page for an old churned ref range.
	if c.stripe.sparse != nil && ref <= c.stripe.maxSparseRef {
		if prev, ok := c.stripe.sparse[ref]; ok {
			c.stripe.sparse[ref] = update(prev)
			return
		}
	}
	slots, slot := c.seekPage(ref, true)
	prev := slots[slot]
	next := update(prev)
	if prev.state == seriesStateUnknown && next.state != seriesStateUnknown {
		c.page.used++
		c.dirty = true
	}
	if next.hasSegment && next.segment < c.page.minSegment {
		c.page.minSegment = next.segment
		c.dirty = true
	}
	slots[slot] = next
}

func stripEmptyLabels(lbls labels.Labels) labels.Labels {
	hasEmpty := false
	lbls.Range(func(l labels.Label) {
		if l.Value == "" {
			hasEmpty = true
		}
	})
	if !hasEmpty {
		return lbls
	}
	b := seriesBuilderPool.Get().(*labels.Builder)
	b.Reset(lbls)
	out := b.Labels()
	b.Reset(labels.EmptyLabels())
	seriesBuilderPool.Put(b)
	return out
}

func (s *seriesStore) storeSeries(series []record.RefSeries, index int, externalLabels []labels.Label, relabelConfigs []*relabel.Config, onKeep, onDelete func(chunks.HeadSeriesRef, labels.Labels)) {
	if len(series) == 0 {
		return
	}

	seg := int32(index)
	if len(externalLabels) == 0 && len(relabelConfigs) == 0 {
		var cur stripePageCursor
		for _, rs := range series {
			lbls := stripEmptyLabels(rs.Labels)
			cur.writeEntry(s, rs.Ref, func(e seriesEntry) seriesEntry {
				e.segment = seg
				e.hasSegment = true
				e.labels = lbls
				e.state = seriesStateActive
				return e
			})
			if onKeep != nil {
				onKeep(rs.Ref, lbls)
			}
		}
		cur.close()
		return
	}

	// Process external labels and relabeling outside stripe locks so regex evaluation
	// never blocks concurrent Append lookups.
	b := seriesBuilderPool.Get().(*labels.Builder)
	prepPtr := preparedSeriesPool.Get().(*[]preparedSeries)
	prep := (*prepPtr)[:0]
	if cap(prep) < len(series) {
		prep = make([]preparedSeries, 0, len(series))
	}

	for _, rs := range series {
		b.Reset(rs.Labels)
		processExternalLabels(b, externalLabels)
		if !relabel.ProcessBuilder(b, relabelConfigs...) {
			prep = append(prep, preparedSeries{ref: rs.Ref, keep: false})
			continue
		}
		prep = append(prep, preparedSeries{ref: rs.Ref, labels: b.Labels(), keep: true})
	}
	b.Reset(labels.EmptyLabels())
	seriesBuilderPool.Put(b)

	var cur stripePageCursor
	for _, ps := range prep {
		var (
			prevState  seriesState
			prevLabels labels.Labels
		)
		cur.writeEntry(s, ps.ref, func(e seriesEntry) seriesEntry {
			prevState = e.state
			prevLabels = e.labels
			e.segment = seg
			e.hasSegment = true
			if ps.keep {
				e.labels = ps.labels
				e.state = seriesStateActive
			} else {
				e.labels = labels.EmptyLabels()
				e.state = seriesStateDropped
			}
			return e
		})
		if ps.keep {
			if onKeep != nil {
				onKeep(ps.ref, ps.labels)
			}
		} else if prevState == seriesStateActive && onDelete != nil {
			onDelete(ps.ref, prevLabels)
		}
	}
	cur.close()

	if cap(prep) <= maxPooledPreparedSlice {
		clear(prep)
		*prepPtr = prep[:0]
		preparedSeriesPool.Put(prepPtr)
	}
}

func (s *seriesStore) storeMetadata(meta []record.RefMetadata, index int) {
	if len(meta) == 0 {
		return
	}
	seg := int32(index)
	var cur stripePageCursor
	for _, m := range meta {
		h := unique.Make(metadata.Metadata{
			Type: record.ToMetricType(m.Type),
			Unit: m.Unit,
			Help: m.Help,
		})
		cur.writeEntry(s, m.Ref, func(e seriesEntry) seriesEntry {
			if e.state == seriesStateUnknown {
				e.state = seriesStateMetadataOnly
			}
			e.metadata = h
			// Track the last segment the metadata record was seen in so reset
			// can evict metadata-only entries whose series record never arrives.
			e.segment = seg
			e.hasSegment = true
			return e
		})
	}
	cur.close()
}

func (s *seriesStore) updateSeriesSegment(series []record.RefSeries, index int) {
	if len(series) == 0 {
		return
	}
	seg := int32(index)
	var cur stripePageCursor
	for _, rs := range series {
		cur.lockStripe(s, rs.Ref)
		if slots, slot := cur.seekPage(rs.Ref, false); slots != nil && slots[slot].state != seriesStateUnknown {
			slots[slot].segment = seg
			slots[slot].hasSegment = true
			if seg < cur.page.minSegment {
				cur.page.minSegment = seg
				cur.dirty = true
			}
			continue
		}
		if cur.stripe.sparse != nil && rs.Ref <= cur.stripe.maxSparseRef {
			if e, ok := cur.stripe.sparse[rs.Ref]; ok {
				e.segment = seg
				e.hasSegment = true
				cur.stripe.sparse[rs.Ref] = e
			}
		}
	}
	cur.close()
}

func (s *seriesStore) reset(index int, onDelete func(chunks.HeadSeriesRef, labels.Labels)) {
	seg := int32(index)
	for stIdx := range numSeriesStripes {
		stripe := &s.stripes[stIdx]
		stripe.mtx.Lock()

		var maxSparse chunks.HeadSeriesRef
		for ref, e := range stripe.sparse {
			if e.hasSegment && e.segment < seg {
				if onDelete != nil && e.state == seriesStateActive {
					onDelete(ref, e.labels)
				}
				delete(stripe.sparse, ref)
				continue
			}
			if ref > maxSparse {
				maxSparse = ref
			}
		}

		for pIdx, p := range stripe.pages {
			if p.minSegment >= seg {
				continue
			}
			baseRef := ((pIdx << seriesStripeBits) | uint64(stIdx)) << seriesPageShift
			nextMin := int32(math.MaxInt32)
			for slot := range seriesPageSize {
				e := p.slots[slot]
				if e.state == seriesStateUnknown {
					continue
				}
				if e.hasSegment && e.segment < seg {
					if onDelete != nil && e.state == seriesStateActive {
						onDelete(chunks.HeadSeriesRef(baseRef|uint64(slot)), e.labels)
					}
					p.slots[slot] = seriesEntry{}
					p.used--
					continue
				}
				if e.hasSegment && e.segment < nextMin {
					nextMin = e.segment
				}
			}
			switch {
			case p.used == 0:
				delete(stripe.pages, pIdx)
			case p.used <= seriesPageDemoteThreshold:
				if stripe.sparse == nil {
					stripe.sparse = make(map[chunks.HeadSeriesRef]seriesEntry, int(p.used))
				}
				for slot := range seriesPageSize {
					e := p.slots[slot]
					if e.state == seriesStateUnknown {
						continue
					}
					ref := chunks.HeadSeriesRef(baseRef | uint64(slot))
					stripe.sparse[ref] = e
					if ref > maxSparse {
						maxSparse = ref
					}
				}
				delete(stripe.pages, pIdx)
			default:
				p.minSegment = nextMin
				stripe.pages[pIdx] = p
			}
		}

		if n := len(stripe.sparse); n == 0 {
			stripe.sparse = nil
			stripe.sparsePeak = 0
		} else if n > stripe.sparsePeak {
			stripe.sparsePeak = n
		} else if stripe.sparsePeak >= seriesPageDemoteThreshold && n*4 <= stripe.sparsePeak {
			compacted := make(map[chunks.HeadSeriesRef]seriesEntry, n)
			maps.Copy(compacted, stripe.sparse)
			stripe.sparse = compacted
			stripe.sparsePeak = n
		}
		stripe.maxSparseRef = maxSparse
		if len(stripe.pages) == 0 {
			stripe.pages = nil
		}
		stripe.mtx.Unlock()
	}
}

func (s *seriesStore) activeLen() int {
	total := 0
	for stIdx := range numSeriesStripes {
		stripe := &s.stripes[stIdx]
		stripe.mtx.RLock()
		for _, p := range stripe.pages {
			for slot := range seriesPageSize {
				if p.slots[slot].state == seriesStateActive {
					total++
				}
			}
		}
		for _, e := range stripe.sparse {
			if e.state == seriesStateActive {
				total++
			}
		}
		stripe.mtx.RUnlock()
	}
	return total
}

func (s *seriesStore) metadataLen() int {
	total := 0
	for stIdx := range numSeriesStripes {
		stripe := &s.stripes[stIdx]
		stripe.mtx.RLock()
		for _, p := range stripe.pages {
			for slot := range seriesPageSize {
				if !metadata.IsZeroHandle(p.slots[slot].metadata) {
					total++
				}
			}
		}
		for _, e := range stripe.sparse {
			if !metadata.IsZeroHandle(e.metadata) {
				total++
			}
		}
		stripe.mtx.RUnlock()
	}
	return total
}
