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
	"math/bits"
	"unique"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
)

const (
	seriesPageShift = 8
	seriesPageSize  = 1 << seriesPageShift // 256 slots per page.
	seriesPageMask  = seriesPageSize - 1

	// seriesPageSparseMax is the maximum number of occupied slots kept in
	// compact sparse slices before promoting a page to fixed 256-slot arrays.
	// Dense pages that drop to at most this many occupied slots on SeriesReset
	// demote back to sparse form so a few long-lived series do not pin full pages.
	seriesPageSparseMax = 16

	// seriesPageShrinkMinPeak avoids rebuilding small page directories.
	seriesPageShrinkMinPeak = 256
)

type seriesState uint8

const (
	seriesUnknown seriesState = iota
	seriesKept
	seriesDropped
)

// seriesTable stores per-HeadSeriesRef labels, metadata, dropped state, and WAL
// segment numbers in 256-entry pages keyed by ref>>8.
//
// Locking contract (shared with QueueManager's seriesMtx and seriesSegmentMtx;
// if acquiring both, always acquire seriesMtx before seriesSegmentMtx):
//   - Structural changes (pages map mutations, sparse<->dense transitions,
//     sparse offset insertion/compaction, present/dropped bit mutations) require
//     BOTH seriesMtx and seriesSegmentMtx.
//   - Label, dropped, and metadata reads/writes (get, setMeta fast path) require
//     seriesMtx. setMeta acquires seriesSegmentMtx only on the slow path when a
//     metadata record arrives before StoreSeries creates the slot.
//   - Segment updates (updateSegmentRefs, updateSegmentSeries) require only
//     seriesSegmentMtx and only touch segs/maxSeg while reading immutable
//     structure/present bits.
type seriesTable struct {
	pages     map[uint64]*seriesPage
	peakPages int
	numLabels int
	numMeta   int
}

type seriesPage struct {
	// Pointer fields first to minimize GC pointer scan span.
	dense  *denseSeriesPage
	sparse *sparseSeriesPage

	// maxSeg is an upper bound on segment numbers of present entries in this
	// page; accessed under seriesSegmentMtx (or both locks).
	maxSeg int32
}

type denseSeriesPage struct {
	// Pointer fields first so GC scans only the first 16 bytes of the struct
	// and skips the remaining 1120+ bytes of noscan arrays.
	labels *[seriesPageSize]labels.Labels
	meta   *[seriesPageSize]unique.Handle[metadata.Metadata]

	// segs is accessed under seriesSegmentMtx (or both locks).
	segs [seriesPageSize]int32

	// present tracks slots registered via StoreSeries; mutated only under both locks.
	present [seriesPageSize / 64]uint64
	// dropped tracks present slots dropped via write_relabel_configs; mutated under both locks.
	dropped [seriesPageSize / 64]uint64
	// hasMeta tracks slots holding non-zero metadata; accessed under seriesMtx.
	hasMeta [seriesPageSize / 64]uint64

	count     uint16 // Set bits in present.
	keptCount uint16 // Set bits in present &^ dropped.
	metaCount uint16 // Set bits in hasMeta.
}

type sparseSeriesPage struct {
	// Pointer-bearing slices first so GC scans only the first 48 bytes.
	labels []labels.Labels
	meta   []unique.Handle[metadata.Metadata]

	// Fixed inline noscan arrays avoid slice allocations for offsets and segs.
	// segs is accessed under seriesSegmentMtx (or both locks).
	// offsets[:length] is sorted ascending and mutated only under both locks.
	segs    [seriesPageSparseMax]int32
	offsets [seriesPageSparseMax]uint8

	// Bit i corresponds to slot index i in offsets[:length] (length <= 16).
	presentMask uint16 // Mutated only under both locks.
	droppedMask uint16 // Mutated only under both locks.
	metaMask    uint16 // Accessed only under seriesMtx.
	length      uint8  // Mutated only under both locks.
}

func newSeriesTable() seriesTable {
	return seriesTable{
		pages: make(map[uint64]*seriesPage),
	}
}

func clampSeg(index int) int32 {
	if index > math.MaxInt32 {
		return math.MaxInt32
	}
	if index < math.MinInt32 {
		return math.MinInt32
	}
	return int32(index)
}

func (t *seriesTable) labelsLen() int {
	return t.numLabels
}

func (t *seriesTable) metaLen() int {
	return t.numMeta
}

// get returns the cached labels, metadata, and status for ref.
// Caller must hold seriesMtx.
func (t *seriesTable) get(ref chunks.HeadSeriesRef) (labels.Labels, unique.Handle[metadata.Metadata], seriesState) {
	p := t.pages[uint64(ref)>>seriesPageShift]
	if p == nil {
		return labels.EmptyLabels(), unique.Handle[metadata.Metadata]{}, seriesUnknown
	}
	off := uint8(ref & seriesPageMask)
	if d := p.dense; d != nil {
		w := off >> 6
		bit := uint64(1) << (off & 63)
		if d.present[w]&bit == 0 {
			return labels.EmptyLabels(), unique.Handle[metadata.Metadata]{}, seriesUnknown
		}
		if d.dropped[w]&bit != 0 {
			return labels.EmptyLabels(), unique.Handle[metadata.Metadata]{}, seriesDropped
		}
		var meta unique.Handle[metadata.Metadata]
		if d.meta != nil {
			meta = d.meta[off]
		}
		return d.labels[off], meta, seriesKept
	}

	s := p.sparse
	idx := s.find(off)
	if idx < 0 || s.presentMask&(uint16(1)<<idx) == 0 {
		return labels.EmptyLabels(), unique.Handle[metadata.Metadata]{}, seriesUnknown
	}
	if s.droppedMask&(uint16(1)<<idx) != 0 {
		return labels.EmptyLabels(), unique.Handle[metadata.Metadata]{}, seriesDropped
	}
	var meta unique.Handle[metadata.Metadata]
	if s.meta != nil {
		meta = s.meta[idx]
	}
	return s.labels[idx], meta, seriesKept
}

// setSeries stores or updates a series entry (kept or dropped) and its segment index.
// When preferDense is true and a new page is created, it allocates directly in
// dense mode to avoid temporary sparse-to-dense promotion allocations on dense batches.
// Caller must hold both seriesMtx and seriesSegmentMtx.
func (t *seriesTable) setSeries(ref chunks.HeadSeriesRef, lbls labels.Labels, dropped bool, seg int32, preferDense bool, lastPageID *uint64, lastPage **seriesPage) {
	pageID := uint64(ref) >> seriesPageShift
	var p *seriesPage
	if *lastPage != nil && *lastPageID == pageID {
		p = *lastPage
	} else {
		p = t.getOrCreatePage(pageID, preferDense)
		*lastPageID = pageID
		*lastPage = p
	}
	off := uint8(ref & seriesPageMask)

	if p.dense == nil {
		s := p.sparse
		idx, found := s.search(off)
		if found || int(s.length) < seriesPageSparseMax {
			if !found {
				s.insertEmpty(idx, off)
			}
			t.setSparseSeries(p, idx, lbls, dropped, seg)
			return
		}
		p.promoteToDense()
	}
	t.setDenseSeries(p, off, lbls, dropped, seg)
}

func (t *seriesTable) getOrCreatePage(pageID uint64, preferDense bool) *seriesPage {
	if p := t.pages[pageID]; p != nil {
		return p
	}
	var p *seriesPage
	if preferDense {
		p = &seriesPage{dense: &denseSeriesPage{}}
	} else {
		p = &seriesPage{sparse: &sparseSeriesPage{}}
	}
	t.pages[pageID] = p
	if len(t.pages) > t.peakPages {
		t.peakPages = len(t.pages)
	}
	return p
}

func (t *seriesTable) setSparseSeries(p *seriesPage, idx int, lbls labels.Labels, dropped bool, seg int32) {
	s := p.sparse
	bit := uint16(1) << idx
	wasPresent := s.presentMask&bit != 0
	wasDropped := s.droppedMask&bit != 0
	wasKept := wasPresent && !wasDropped

	if s.presentMask == 0 || seg > p.maxSeg {
		p.maxSeg = seg
	}
	s.segs[idx] = seg
	s.presentMask |= bit

	if dropped {
		s.droppedMask |= bit
		if wasKept {
			s.labels[idx] = labels.EmptyLabels()
			t.numLabels--
			if s.presentMask&^s.droppedMask == 0 {
				s.labels = nil
			}
		}
		return
	}

	s.droppedMask &^= bit
	if s.labels == nil {
		n := int(s.length)
		s.labels = make([]labels.Labels, n, max(n, 4))
	}
	s.labels[idx] = lbls
	if !wasKept {
		t.numLabels++
	}
}

func (t *seriesTable) setDenseSeries(p *seriesPage, off uint8, lbls labels.Labels, dropped bool, seg int32) {
	d := p.dense
	w := off >> 6
	bit := uint64(1) << (off & 63)
	wasPresent := d.present[w]&bit != 0
	wasDropped := d.dropped[w]&bit != 0
	wasKept := wasPresent && !wasDropped

	if d.count == 0 || seg > p.maxSeg {
		p.maxSeg = seg
	}
	d.segs[off] = seg
	if !wasPresent {
		d.present[w] |= bit
		d.count++
	}

	if dropped {
		d.dropped[w] |= bit
		if wasKept {
			d.labels[off] = labels.EmptyLabels()
			d.keptCount--
			t.numLabels--
			if d.keptCount == 0 {
				d.labels = nil
			}
		}
		return
	}

	d.dropped[w] &^= bit
	if d.labels == nil {
		d.labels = new([seriesPageSize]labels.Labels)
	}
	d.labels[off] = lbls
	if !wasKept {
		d.keptCount++
		t.numLabels++
	}
}

// setMeta stores or clears metadata for ref.
// Caller must hold seriesMtx. If the slot does not yet exist in the table,
// lockSeg/unlockSeg are invoked to acquire seriesSegmentMtx in lock order
// (seriesMtx -> seriesSegmentMtx) before creating the slot.
func (t *seriesTable) setMeta(ref chunks.HeadSeriesRef, m unique.Handle[metadata.Metadata], lockSeg, unlockSeg func()) {
	pageID := uint64(ref) >> seriesPageShift
	off := uint8(ref & seriesPageMask)
	isZero := metadata.IsZeroHandle(m)

	p := t.pages[pageID]
	if p != nil {
		if d := p.dense; d != nil {
			t.setDenseMeta(d, off, m, isZero)
			return
		}
		if idx := p.sparse.find(off); idx >= 0 {
			t.setSparseMeta(p.sparse, idx, m, isZero)
			return
		}
	}

	if isZero {
		return
	}

	// Slow path: metadata arrived before StoreSeries created the slot.
	lockSeg()
	defer unlockSeg()

	p = t.getOrCreatePage(pageID, false)
	if p.dense == nil {
		s := p.sparse
		idx, found := s.search(off)
		if found || int(s.length) < seriesPageSparseMax {
			if !found {
				s.insertEmpty(idx, off)
			}
			t.setSparseMeta(s, idx, m, false)
			return
		}
		p.promoteToDense()
	}
	t.setDenseMeta(p.dense, off, m, false)
}

func (t *seriesTable) setDenseMeta(d *denseSeriesPage, off uint8, m unique.Handle[metadata.Metadata], isZero bool) {
	w := off >> 6
	bit := uint64(1) << (off & 63)
	hadMeta := d.hasMeta[w]&bit != 0
	if isZero {
		if hadMeta {
			d.hasMeta[w] &^= bit
			d.meta[off] = unique.Handle[metadata.Metadata]{}
			d.metaCount--
			t.numMeta--
			if d.metaCount == 0 {
				d.meta = nil
			}
		}
		return
	}
	if d.meta == nil {
		d.meta = new([seriesPageSize]unique.Handle[metadata.Metadata])
	}
	d.meta[off] = m
	if !hadMeta {
		d.hasMeta[w] |= bit
		d.metaCount++
		t.numMeta++
	}
}

func (t *seriesTable) setSparseMeta(s *sparseSeriesPage, idx int, m unique.Handle[metadata.Metadata], isZero bool) {
	bit := uint16(1) << idx
	hadMeta := s.metaMask&bit != 0
	if isZero {
		if hadMeta {
			s.metaMask &^= bit
			s.meta[idx] = unique.Handle[metadata.Metadata]{}
			t.numMeta--
			if s.metaMask == 0 {
				s.meta = nil
			}
		}
		return
	}
	if s.meta == nil {
		n := int(s.length)
		s.meta = make([]unique.Handle[metadata.Metadata], n, max(n, 4))
	}
	s.meta[idx] = m
	if !hadMeta {
		s.metaMask |= bit
		t.numMeta++
	}
}

// updateSegmentRefs updates the stored segment index for each known ref.
// Caller must hold seriesSegmentMtx.
func (t *seriesTable) updateSegmentRefs(refs []chunks.HeadSeriesRef, seg int32) {
	var lastPageID uint64
	var lastPage *seriesPage
	for _, ref := range refs {
		t.updateSegmentOne(ref, seg, &lastPageID, &lastPage)
	}
}

// updateSegmentSeries updates the stored segment index for each known RefSeries.
// Caller must hold seriesSegmentMtx.
func (t *seriesTable) updateSegmentSeries(series []record.RefSeries, seg int32) {
	var lastPageID uint64
	var lastPage *seriesPage
	for _, s := range series {
		t.updateSegmentOne(s.Ref, seg, &lastPageID, &lastPage)
	}
}

func (t *seriesTable) updateSegmentOne(ref chunks.HeadSeriesRef, seg int32, lastPageID *uint64, lastPage **seriesPage) {
	pageID := uint64(ref) >> seriesPageShift
	var p *seriesPage
	if *lastPage != nil && *lastPageID == pageID {
		p = *lastPage
	} else {
		p = t.pages[pageID]
		*lastPageID = pageID
		*lastPage = p
	}
	if p == nil {
		return
	}
	off := uint8(ref & seriesPageMask)
	if d := p.dense; d != nil {
		w := off >> 6
		bit := uint64(1) << (off & 63)
		if d.present[w]&bit != 0 {
			d.segs[off] = seg
			if seg > p.maxSeg {
				p.maxSeg = seg
			}
		}
		return
	}
	s := p.sparse
	idx := s.find(off)
	if idx >= 0 && s.presentMask&(uint16(1)<<idx) != 0 {
		s.segs[idx] = seg
		if seg > p.maxSeg {
			p.maxSeg = seg
		}
	}
}

// reset removes all series whose segment index is strictly less than minSeg,
// demoting sparse survivors and shrinking the page directory when appropriate.
// If onDelete is non-nil, it is called for every removed tracked series ref.
// Caller must hold both seriesMtx and seriesSegmentMtx.
func (t *seriesTable) reset(minSeg int32, onDelete func(chunks.HeadSeriesRef)) {
	for pageID, p := range t.pages {
		baseRef := chunks.HeadSeriesRef(pageID << seriesPageShift)
		if d := p.dense; d != nil {
			t.resetDensePage(pageID, baseRef, p, d, minSeg, onDelete)
		} else {
			t.resetSparsePage(pageID, baseRef, p, minSeg, onDelete)
		}
	}

	// Shrink the page directory after large cardinality drops.
	if t.peakPages >= seriesPageShrinkMinPeak && len(t.pages)*2 <= t.peakPages {
		if len(t.pages) == 0 {
			t.pages = make(map[uint64]*seriesPage)
		} else {
			rebuilt := make(map[uint64]*seriesPage, len(t.pages))
			maps.Copy(rebuilt, t.pages)
			t.pages = rebuilt
		}
		t.peakPages = len(t.pages)
	}
}

func (t *seriesTable) resetDensePage(pageID uint64, baseRef chunks.HeadSeriesRef, p *seriesPage, d *denseSeriesPage, minSeg int32, onDelete func(chunks.HeadSeriesRef)) {
	// Fast path: every tracked entry in this page is older than minSeg and no
	// metadata-only slots need to be preserved.
	if d.count > 0 && p.maxSeg < minSeg && (d.metaCount == 0 || !d.hasMetaOnlySlots()) {
		if onDelete != nil {
			for w, bitsWord := range d.present {
				for bitsWord != 0 {
					tz := bits.TrailingZeros64(bitsWord)
					onDelete(baseRef | chunks.HeadSeriesRef((w<<6)+tz))
					bitsWord &= bitsWord - 1
				}
			}
		}
		t.numLabels -= int(d.keptCount)
		t.numMeta -= int(d.metaCount)
		delete(t.pages, pageID)
		return
	}

	newMaxSeg := int32(math.MinInt32)
	for w, bitsWord := range d.present {
		for bitsWord != 0 {
			tz := bits.TrailingZeros64(bitsWord)
			off := (w << 6) + tz
			bit := uint64(1) << tz
			bitsWord &= bitsWord - 1

			if seg := d.segs[off]; seg >= minSeg {
				if seg > newMaxSeg {
					newMaxSeg = seg
				}
				continue
			}

			d.present[w] &^= bit
			d.count--
			if d.dropped[w]&bit != 0 {
				d.dropped[w] &^= bit
			} else {
				d.labels[off] = labels.EmptyLabels()
				d.keptCount--
				t.numLabels--
			}
			if d.hasMeta[w]&bit != 0 {
				d.hasMeta[w] &^= bit
				d.meta[off] = unique.Handle[metadata.Metadata]{}
				d.metaCount--
				t.numMeta--
			}
			if onDelete != nil {
				onDelete(baseRef | chunks.HeadSeriesRef(off))
			}
		}
	}

	if d.count == 0 {
		p.maxSeg = 0
		if d.metaCount == 0 {
			delete(t.pages, pageID)
			return
		}
	} else {
		p.maxSeg = newMaxSeg
	}

	if d.keptCount == 0 {
		d.labels = nil
	}
	if d.metaCount == 0 {
		d.meta = nil
	}

	if occ := d.occupiedCount(); occ <= seriesPageSparseMax {
		p.demoteToSparse(occ)
	}
}

func (t *seriesTable) resetSparsePage(pageID uint64, baseRef chunks.HeadSeriesRef, p *seriesPage, minSeg int32, onDelete func(chunks.HeadSeriesRef)) {
	s := p.sparse
	// Fast path: whole sparse page expires with no metadata-only survivors.
	if s.presentMask != 0 && p.maxSeg < minSeg && (s.metaMask&^s.presentMask) == 0 {
		if onDelete != nil {
			for m := s.presentMask; m != 0; m &= m - 1 {
				idx := bits.TrailingZeros16(m)
				onDelete(baseRef | chunks.HeadSeriesRef(s.offsets[idx]))
			}
		}
		t.numLabels -= bits.OnesCount16(s.presentMask &^ s.droppedMask)
		t.numMeta -= bits.OnesCount16(s.metaMask)
		delete(t.pages, pageID)
		return
	}

	var (
		writeIdx       int
		newPresentMask uint16
		newDroppedMask uint16
		newMetaMask    uint16
		newMaxSeg      = int32(math.MinInt32)
		n              = int(s.length)
	)

	for i := range n {
		off := s.offsets[i]
		bit := uint16(1) << i
		present := s.presentMask&bit != 0
		dropped := s.droppedMask&bit != 0
		hasMeta := s.metaMask&bit != 0

		if present && s.segs[i] < minSeg {
			if !dropped {
				t.numLabels--
			}
			if hasMeta {
				t.numMeta--
			}
			if onDelete != nil {
				onDelete(baseRef | chunks.HeadSeriesRef(off))
			}
			continue
		}

		if writeIdx != i {
			s.offsets[writeIdx] = off
			s.segs[writeIdx] = s.segs[i]
			if s.labels != nil {
				s.labels[writeIdx] = s.labels[i]
			}
			if s.meta != nil {
				s.meta[writeIdx] = s.meta[i]
			}
		}
		newBit := uint16(1) << writeIdx
		if present {
			newPresentMask |= newBit
			if s.segs[i] > newMaxSeg {
				newMaxSeg = s.segs[i]
			}
		}
		if dropped {
			newDroppedMask |= newBit
		}
		if hasMeta {
			newMetaMask |= newBit
		}
		writeIdx++
	}

	if writeIdx == 0 {
		delete(t.pages, pageID)
		return
	}

	if writeIdx < n {
		if s.labels != nil {
			clear(s.labels[writeIdx:])
			s.labels = s.labels[:writeIdx]
		}
		if s.meta != nil {
			clear(s.meta[writeIdx:])
			s.meta = s.meta[:writeIdx]
		}
		s.length = uint8(writeIdx)
	}

	s.presentMask = newPresentMask
	s.droppedMask = newDroppedMask
	s.metaMask = newMetaMask
	if newPresentMask == 0 {
		p.maxSeg = 0
	} else {
		p.maxSeg = newMaxSeg
	}
	if newPresentMask&^newDroppedMask == 0 {
		s.labels = nil
	}
	if newMetaMask == 0 {
		s.meta = nil
	}
}

func (d *denseSeriesPage) hasMetaOnlySlots() bool {
	for w := range d.hasMeta {
		if d.hasMeta[w]&^d.present[w] != 0 {
			return true
		}
	}
	return false
}

func (d *denseSeriesPage) occupiedCount() int {
	n := 0
	for w := range d.present {
		n += bits.OnesCount64(d.present[w] | d.hasMeta[w])
	}
	return n
}

func (p *seriesPage) promoteToDense() {
	s := p.sparse
	d := &denseSeriesPage{}
	if s.labels != nil {
		d.labels = new([seriesPageSize]labels.Labels)
	}
	if s.meta != nil {
		d.meta = new([seriesPageSize]unique.Handle[metadata.Metadata])
	}
	for i := range int(s.length) {
		off := s.offsets[i]
		sBit := uint16(1) << i
		w := off >> 6
		dBit := uint64(1) << (off & 63)
		if s.presentMask&sBit != 0 {
			d.present[w] |= dBit
			d.segs[off] = s.segs[i]
			d.count++
			if s.droppedMask&sBit != 0 {
				d.dropped[w] |= dBit
			} else {
				d.labels[off] = s.labels[i]
				d.keptCount++
			}
		}
		if s.metaMask&sBit != 0 {
			d.hasMeta[w] |= dBit
			d.meta[off] = s.meta[i]
			d.metaCount++
		}
	}
	p.dense = d
	p.sparse = nil
}

func (p *seriesPage) demoteToSparse(occ int) {
	d := p.dense
	s := &sparseSeriesPage{}
	if d.keptCount > 0 {
		s.labels = make([]labels.Labels, 0, occ)
	}
	if d.metaCount > 0 {
		s.meta = make([]unique.Handle[metadata.Metadata], 0, occ)
	}
	for w := range d.present {
		occWord := d.present[w] | d.hasMeta[w]
		for occWord != 0 {
			tz := bits.TrailingZeros64(occWord)
			off := uint8((w << 6) + tz)
			dBit := uint64(1) << tz
			occWord &= occWord - 1

			idx := int(s.length)
			sBit := uint16(1) << idx
			s.offsets[idx] = off
			s.segs[idx] = d.segs[off]
			s.length++

			if d.present[w]&dBit != 0 {
				s.presentMask |= sBit
				if d.dropped[w]&dBit != 0 {
					s.droppedMask |= sBit
				}
			}
			if s.labels != nil {
				if d.present[w]&dBit != 0 && d.dropped[w]&dBit == 0 {
					s.labels = append(s.labels, d.labels[off])
				} else {
					s.labels = append(s.labels, labels.EmptyLabels())
				}
			}
			if s.meta != nil {
				if d.hasMeta[w]&dBit != 0 {
					s.metaMask |= sBit
					s.meta = append(s.meta, d.meta[off])
				} else {
					s.meta = append(s.meta, unique.Handle[metadata.Metadata]{})
				}
			}
		}
	}
	p.sparse = s
	p.dense = nil
}

// find returns the index of off in sorted offsets[:length], or -1 if absent.
func (s *sparseSeriesPage) find(off uint8) int {
	n := int(s.length)
	for i := range n {
		if o := s.offsets[i]; o >= off {
			if o == off {
				return i
			}
			return -1
		}
	}
	return -1
}

// search returns the index of off in sorted offsets[:length] and whether it was found.
// If not found, the returned index is the sorted insertion position.
func (s *sparseSeriesPage) search(off uint8) (int, bool) {
	n := int(s.length)
	for i := range n {
		if o := s.offsets[i]; o >= off {
			return i, o == off
		}
	}
	return n, false
}

// insertEmpty inserts a new empty slot at position idx for offset off.
// Caller must ensure int(s.length) < seriesPageSparseMax.
func (s *sparseSeriesPage) insertEmpty(idx int, off uint8) {
	n := int(s.length)
	copy(s.offsets[idx+1:n+1], s.offsets[idx:n])
	s.offsets[idx] = off

	copy(s.segs[idx+1:n+1], s.segs[idx:n])
	s.segs[idx] = 0
	s.length++

	if s.labels != nil {
		s.labels = append(s.labels, labels.EmptyLabels())
		copy(s.labels[idx+1:], s.labels[idx:])
		s.labels[idx] = labels.EmptyLabels()
	}
	if s.meta != nil {
		s.meta = append(s.meta, unique.Handle[metadata.Metadata]{})
		copy(s.meta[idx+1:], s.meta[idx:])
		s.meta[idx] = unique.Handle[metadata.Metadata]{}
	}

	s.presentMask = insertBit16(s.presentMask, idx)
	s.droppedMask = insertBit16(s.droppedMask, idx)
	s.metaMask = insertBit16(s.metaMask, idx)
}

func insertBit16(mask uint16, idx int) uint16 {
	lowMask := (uint16(1) << idx) - 1
	return (mask & lowMask) | ((mask &^ lowMask) << 1)
}
