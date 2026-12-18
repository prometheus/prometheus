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
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/index"
)

// headChunksBufMaxCap is the maximum capacity retained for reusable []*memChunk
// buffers. If a buffer grows beyond this, it is released to avoid holding
// oversized backing arrays across series iterations.
const headChunksBufMaxCap = 256

func (h *Head) ExemplarQuerier(ctx context.Context) (storage.ExemplarQuerier, error) {
	return h.exemplars.ExemplarQuerier(ctx)
}

// Index returns an IndexReader against the block.
// The reader is not safe for concurrent use from multiple goroutines.
func (h *Head) Index() (IndexReader, error) {
	return h.indexRange(math.MinInt64, math.MaxInt64), nil
}

func (h *Head) indexRange(mint, maxt int64) *headIndexReader {
	if hmin := h.MinTime(); hmin > mint {
		mint = hmin
	}
	return &headIndexReader{head: h, mint: mint, maxt: maxt}
}

// headIndexReader provides index reading for the head block.
// Not safe for concurrent use from multiple goroutines.
type headIndexReader struct {
	head                     *Head
	mint, maxt               int64
	shardPostingsReaderLease shardPostingsReaderLease
	// Reusable buffer for collectHeadChunks inside appendSeriesChunks,
	// avoiding a per-series allocation during iteration.
	headChunksBuf []*memChunk
}

func (h *headIndexReader) Close() error {
	h.shardPostingsReaderLease.close()
	return nil
}

func (h *headIndexReader) Symbols() index.StringIter {
	return h.head.postings.Symbols()
}

// SortedLabelValues returns label values present in the head for the
// specific label name that are within the time range mint to maxt.
// If matchers are specified the returned result set is reduced
// to label values of metrics matching the matchers.
func (h *headIndexReader) SortedLabelValues(ctx context.Context, name string, hints *storage.LabelHints, matchers ...*labels.Matcher) ([]string, error) {
	values, err := h.LabelValues(ctx, name, hints, matchers...)
	if err == nil {
		slices.Sort(values)
	}
	return values, err
}

// LabelValues returns label values present in the head for the
// specific label name that are within the time range mint to maxt.
// If matchers are specified the returned result set is reduced
// to label values of metrics matching the matchers.
func (h *headIndexReader) LabelValues(ctx context.Context, name string, hints *storage.LabelHints, matchers ...*labels.Matcher) ([]string, error) {
	if h.maxt < h.head.MinTime() || h.mint > h.head.MaxTime() {
		return []string{}, nil
	}

	if len(matchers) == 0 {
		return h.head.postings.LabelValues(ctx, name, hints), nil
	}

	return labelValuesWithMatchers(ctx, h, name, hints, matchers...)
}

// LabelNames returns all the unique label names present in the head
// that are within the time range mint to maxt.
func (h *headIndexReader) LabelNames(ctx context.Context, matchers ...*labels.Matcher) ([]string, error) {
	if h.maxt < h.head.MinTime() || h.mint > h.head.MaxTime() {
		return []string{}, nil
	}

	if len(matchers) == 0 {
		labelNames := h.head.postings.LabelNames()
		slices.Sort(labelNames)
		return labelNames, nil
	}

	return labelNamesWithMatchers(ctx, h, matchers...)
}

// Postings returns the postings list iterator for the label pairs.
func (h *headIndexReader) Postings(ctx context.Context, name string, values ...string) (index.Postings, error) {
	return h.head.postings.Postings(ctx, name, values...), nil
}

func (h *headIndexReader) PostingsForLabelMatching(ctx context.Context, name string, match func(string) bool) index.Postings {
	return h.head.postings.PostingsForLabelMatching(ctx, name, match)
}

func (h *headIndexReader) PostingsForAllLabelValues(ctx context.Context, name string) index.Postings {
	return h.head.postings.PostingsForAllLabelValues(ctx, name)
}

func (h *headIndexReader) SortedPostings(ctx context.Context, p index.Postings) index.Postings {
	series := make([]*memSeries, 0, 128)

	notFoundSeriesCount := 0
	// Fetch all the series only once.
	for i := 0; p.Next(); i++ {
		if i%checkContextEveryNIterations == 0 && ctx.Err() != nil {
			return index.ErrPostings(ctx.Err())
		}
		s := h.head.series.getByID(chunks.HeadSeriesRef(p.At()))
		if s == nil {
			notFoundSeriesCount++
		} else {
			series = append(series, s)
		}
	}
	if notFoundSeriesCount > 0 {
		h.head.logger.Debug("Looked up series not found", "count", notFoundSeriesCount)
	}
	if err := p.Err(); err != nil {
		return index.ErrPostings(fmt.Errorf("expand postings: %w", err))
	}

	slices.SortFunc(series, func(a, b *memSeries) int {
		return labels.Compare(a.labels(), b.labels())
	})

	// Convert back to list.
	ep := make([]storage.SeriesRef, 0, len(series))
	for _, p := range series {
		ep = append(ep, storage.SeriesRef(p.ref))
	}
	return index.NewListPostings(ep)
}

// ShardedPostings implements IndexReader. This function returns a failing postings list if sharding
// has not been enabled in the Head.
func (h *headIndexReader) ShardedPostings(ctx context.Context, p index.Postings, shardIndex, shardCount uint64) index.Postings {
	if !h.head.opts.EnableSharding {
		return index.ErrPostings(errors.New("sharding is disabled"))
	}
	if shardIndex >= shardCount {
		// An out-of-range shard index selects nothing: hash % shardCount
		// never reaches shardIndex.
		return index.EmptyPostings()
	}
	if shardCount == 1 {
		// Every series belongs to shard 0 of 1.
		return withContextCheck(ctx, p)
	}
	if h.head.shardBuckets == nil || !isPowerOfTwo(shardCount) {
		return h.shardedPostingsViaSeriesLookup(ctx, p, shardIndex, shardCount)
	}
	h.ensureShardPostingsReaderLease()

	// Candidate bucket postings are intersected with the input postings; when
	// the shard count exceeds the bucket count, the bucket candidates need a
	// final shard-hash filter.
	lists, needsShardHashFilter := h.head.shardBuckets.postingsFor(shardIndex, shardCount)
	// Wrap the caller's postings so intersection Next and Seek loops check
	// cancellation even when they make no progress. Keep the bucket merge
	// uncancelled so iteration remains caller-controlled.
	shardPostings := index.Intersect(
		withContextCheck(ctx, p),
		index.Merge(context.Background(), lists...),
	)
	if needsShardHashFilter {
		h.head.metrics.shardedPostingsSubfiltered.Inc()
		return newShardHashLookupFilterPostings(shardPostings, h.head.series, shardIndex, shardCount)
	}
	return shardPostings
}

// contextCheckedPostings checks the context periodically while postings are
// consumed, preserving the Head ShardedPostings cancellation contract for
// lazy postings implementations.
type contextCheckedPostings struct {
	ctx        context.Context
	p          index.Postings
	iterations int
}

func withContextCheck(ctx context.Context, p index.Postings) index.Postings {
	return &contextCheckedPostings{ctx: ctx, p: p}
}

func (c *contextCheckedPostings) Next() bool {
	if c.iterations%checkContextEveryNIterations == 0 && c.ctx.Err() != nil {
		return false
	}
	c.iterations++
	return c.p.Next()
}

func (c *contextCheckedPostings) Seek(v storage.SeriesRef) bool {
	if c.iterations%checkContextEveryNIterations == 0 && c.ctx.Err() != nil {
		return false
	}
	c.iterations++
	return c.p.Seek(v)
}

func (c *contextCheckedPostings) At() storage.SeriesRef {
	return c.p.At()
}

func (c *contextCheckedPostings) Err() error {
	if err := c.p.Err(); err != nil {
		return err
	}
	return c.ctx.Err()
}

// ShardedAllPostings implements ShardedAllPostingsReader.
func (h *headIndexReader) ShardedAllPostings(ctx context.Context, shardIndex, shardCount uint64) index.Postings {
	head := h.head
	if !head.opts.EnableSharding || shardIndex >= shardCount {
		return index.EmptyPostings()
	}
	if err := ctx.Err(); err != nil {
		return index.ErrPostings(err)
	}
	if shardCount == 1 {
		p := head.postings.All()
		if err := ctx.Err(); err != nil {
			return index.ErrPostings(err)
		}
		return p
	}
	if head.shardBuckets == nil || !isPowerOfTwo(shardCount) {
		return head.shardedAllPostingsViaSeriesScan(ctx, shardIndex, shardCount)
	}
	h.ensureShardPostingsReaderLease()
	lists, needsShardHashFilter := head.shardBuckets.postingsFor(shardIndex, shardCount)
	if err := ctx.Err(); err != nil {
		return index.ErrPostings(err)
	}
	// Iteration is caller-controlled, so do not bind the lazy merge to ctx.
	p := index.Merge(context.Background(), lists...)
	if err := ctx.Err(); err != nil {
		return index.ErrPostings(err)
	}
	if needsShardHashFilter {
		return newShardHashLookupFilterPostings(p, head.series, shardIndex, shardCount)
	}
	return p
}

func (h *headIndexReader) ensureShardPostingsReaderLease() {
	if h.shardPostingsReaderLease.lifecycle == nil {
		h.head.shardPostingsBufferLifecycle.acquireReader(&h.shardPostingsReaderLease)
	}
}

// shardedPostingsViaSeriesLookup serves arbitrary shard counts or disabled
// bucket indexes by looking up every input series and testing its shard hash. It
// preserves the IndexReader modulo-sharding contract for embedders that enabled
// head sharding before the shard bucket optimization started assuming
// power-of-two shard counts.
func (h *headIndexReader) shardedPostingsViaSeriesLookup(ctx context.Context, p index.Postings, shardIndex, shardCount uint64) index.Postings {
	h.head.metrics.shardedPostingsFallback.Inc()
	out := make([]storage.SeriesRef, 0, 128)
	for i := 0; p.Next(); i++ {
		if i%checkContextEveryNIterations == 0 && ctx.Err() != nil {
			return index.ErrPostings(ctx.Err())
		}
		s := h.head.series.getByID(chunks.HeadSeriesRef(p.At()))
		if s == nil {
			continue
		}
		if s.shardHash%shardCount != shardIndex {
			continue
		}
		out = append(out, storage.SeriesRef(s.ref))
	}
	if err := p.Err(); err != nil {
		return index.ErrPostings(err)
	}
	return index.NewListPostings(out)
}

// shardHashLookupFilterPostings filters candidate refs by resolving their series
// shard hashes. It is used only after shard bucket intersection has reduced the
// input to the single candidate bucket for shard counts larger than the bucket
// count. Refs deleted before lookup are skipped like other stale postings.
type shardHashLookupFilterPostings struct {
	input      index.Postings
	series     *stripeSeries
	shardIndex uint64
	shardCount uint64
	cur        storage.SeriesRef
}

func newShardHashLookupFilterPostings(input index.Postings, series *stripeSeries, shardIndex, shardCount uint64) *shardHashLookupFilterPostings {
	return &shardHashLookupFilterPostings{
		input:      input,
		series:     series,
		shardIndex: shardIndex,
		shardCount: shardCount,
	}
}

func (p *shardHashLookupFilterPostings) Next() bool {
	for p.input.Next() {
		if p.accept(p.input.At()) {
			return true
		}
	}
	p.cur = 0
	return false
}

func (p *shardHashLookupFilterPostings) Seek(v storage.SeriesRef) bool {
	if p.cur != 0 && p.cur >= v {
		return true
	}
	if !p.input.Seek(v) {
		p.cur = 0
		return false
	}
	if p.accept(p.input.At()) {
		return true
	}
	return p.Next()
}

func (p *shardHashLookupFilterPostings) At() storage.SeriesRef {
	return p.cur
}

func (p *shardHashLookupFilterPostings) Err() error {
	return p.input.Err()
}

func (p *shardHashLookupFilterPostings) accept(ref storage.SeriesRef) bool {
	s := p.series.getByID(chunks.HeadSeriesRef(ref))
	if s == nil {
		return false
	}
	if s.shardHash%p.shardCount != p.shardIndex {
		return false
	}
	p.cur = ref
	return true
}

// Series returns the series for the given reference.
// Chunks are skipped if chks is nil.
func (h *headIndexReader) Series(ref storage.SeriesRef, builder *labels.ScratchBuilder, chks *[]chunks.Meta) error {
	s := h.head.series.getByID(chunks.HeadSeriesRef(ref))

	if s == nil {
		h.head.metrics.seriesNotFound.Inc()
		return storage.ErrNotFound
	}
	builder.Assign(s.labels())

	if chks == nil {
		return nil
	}

	s.Lock()
	defer s.Unlock()

	*chks = (*chks)[:0]
	*chks, h.headChunksBuf = appendSeriesChunks(s, h.mint, h.maxt, *chks, h.headChunksBuf)
	if cap(h.headChunksBuf) > headChunksBufMaxCap {
		h.headChunksBuf = nil
	}

	return nil
}

func (h *Head) selectedSeriesIndex(mint, maxt int64, selectedSeriesRefs seriesRefs) (*headSelectedSeriesIndexReader, error) {
	return &headSelectedSeriesIndexReader{
		headIndexReader:    h.indexRange(mint, maxt),
		selectedSeriesRefs: selectedSeriesRefs,
	}, nil
}

// headSelectedSeriesIndexReader exposes the head index restricted to an explicit list of
// series refs. Compaction callers only request AllPostings, which is served from the
// precomputed ref list without re-reading the Head. Other IndexReader methods delegate to
// the caller-supplied filter, which encodes the compaction flow's notion of "matching series".
type headSelectedSeriesIndexReader struct {
	*headIndexReader
	selectedSeriesRefs seriesRefs
}

func (h *headSelectedSeriesIndexReader) ShardedAllPostings(ctx context.Context, shardIndex, shardCount uint64) index.Postings {
	selected := index.NewListPostings(h.selectedSeriesRefs.sortedByRef)
	return index.Intersect(selected, h.headIndexReader.ShardedAllPostings(ctx, shardIndex, shardCount))
}

type allSelectedSeriesPostings struct{ index.Postings }

func (h *headSelectedSeriesIndexReader) Postings(ctx context.Context, name string, values ...string) (index.Postings, error) {
	if len(h.selectedSeriesRefs.sortedByRef) == 0 {
		return index.EmptyPostings(), nil
	}

	selectedSeriesPostings := index.NewListPostings(h.selectedSeriesRefs.sortedByRef)
	// This method is only expected to be called during compaction from the AllSortedPostings, with AllPostingsKey.
	// The result of this method will be passed to SortedPostings().
	// In order to avoid sorting head twice, but still return the correct results, we return a postings type with a marker here.
	// This marker will be used by SortedPostings to swap the full postings by the ones sorted by labels.
	// However, the results is still valid to be used as normal postings as well.
	if k, v := index.AllPostingsKey(); name == k && len(values) == 1 && values[0] == v {
		return allSelectedSeriesPostings{selectedSeriesPostings}, nil
	}

	// This is not expected to be used, as headSelectedSeriesIndexReader is only expected to be used during compaction.
	return index.Intersect(selectedSeriesPostings, h.head.postings.Postings(ctx, name, values...)), nil
}

func (h *headSelectedSeriesIndexReader) PostingsForLabelMatching(ctx context.Context, name string, match func(string) bool) index.Postings {
	// This is not expected to be used, as headSelectedSeriesIndexReader is only expected to be used during compaction.
	return index.Intersect(
		index.NewListPostings(h.selectedSeriesRefs.sortedByRef),
		h.head.postings.PostingsForLabelMatching(ctx, name, match),
	)
}

func (h *headSelectedSeriesIndexReader) PostingsForAllLabelValues(ctx context.Context, name string) index.Postings {
	// This is not expected to be used, as headSelectedSeriesIndexReader is only expected to be used during compaction.
	return index.Intersect(
		index.NewListPostings(h.selectedSeriesRefs.sortedByRef),
		h.head.postings.PostingsForAllLabelValues(ctx, name),
	)
}

type seriesRefs struct {
	sortedByRef    []storage.SeriesRef
	sortedByLabels []storage.SeriesRef
}

// filterSeriesAndSortPostings resolves the series referenced by p and
// returns the subset that exists in the head and, when keep is non-nil,
// satisfies keep.
//
// The returned series are provided in two orders:
//
//   - sortedByRef preserves the order of the input postings, which are sorted in ascending order of the refs
//   - sortedByLabels is sorted by series labels
//
// When keep is non-nil, it is invoked while holding the series lock and
// may inspect any series field. A nil keep accepts all resolved series.
//
// Refs that do not resolve to a head series are silently dropped and
// reported in a single debug log line per call. Errors returned by the
// underlying postings iterator are wrapped with "expand postings".
func (h *Head) filterSeriesAndSortPostings(p index.Postings, keep func(*memSeries) bool) (seriesRefs, error) {
	sortedByRef := make([]storage.SeriesRef, 0, 1024)
	keptSeries := make([]*memSeries, 0, 1024)

	notFoundSeriesCount := 0
	for p.Next() {
		ref := p.At()
		s := h.series.getByID(chunks.HeadSeriesRef(ref))
		if s == nil {
			notFoundSeriesCount++
			continue
		}

		if keep != nil {
			s.Lock()
			ok := keep(s)
			s.Unlock()
			if !ok {
				continue
			}
		}

		sortedByRef = append(sortedByRef, ref)
		keptSeries = append(keptSeries, s)
	}
	if notFoundSeriesCount > 0 {
		h.logger.Debug("Looked up series not found", "count", notFoundSeriesCount)
	}
	if err := p.Err(); err != nil {
		return seriesRefs{}, fmt.Errorf("expand postings: %w", err)
	}

	slices.SortFunc(keptSeries, func(a, b *memSeries) int {
		return labels.Compare(a.labels(), b.labels())
	})

	sortedByLabels := make([]storage.SeriesRef, 0, len(keptSeries))
	for _, s := range keptSeries {
		sortedByLabels = append(sortedByLabels, storage.SeriesRef(s.ref))
	}
	return seriesRefs{sortedByRef: sortedByRef, sortedByLabels: sortedByLabels}, nil
}

// SortedPostings returns the provided postings sorted by labels.
// This implementation expects the input postings to be the one returned by headStaleIndexReader.Postings() with AllPostingsKey,
// and will return the pre-sorted postings by labels in that case.
func (h *headSelectedSeriesIndexReader) SortedPostings(ctx context.Context, p index.Postings) index.Postings {
	switch p.(type) {
	case allSelectedSeriesPostings:
		// This is the marker we expect.
		return index.NewListPostings(h.selectedSeriesRefs.sortedByLabels)
	default:
		// This is not expected, but implementing it is easy: just delegate to headIndexReader's logic.
		return h.headIndexReader.SortedPostings(ctx, p)
	}
}

// staleSeriesRefsNoOOOData returns all the series refs of the stale series that do not have any out-of-order data.
func (h *Head) staleSeriesRefsNoOOOData(ctx context.Context) (seriesRefs, error) {
	k, v := index.AllPostingsKey()
	return h.filterSeriesAndSortPostings(h.postings.Postings(ctx, k, v), func(s *memSeries) bool {
		return isSeriesWithoutOOO(s) && isStaleSeries(s)
	})
}

// appendSeriesChunks appends chunk metadata for s to chks.
// headChunksBuf is a reusable buffer for collectHeadChunks; the (possibly grown) buffer is returned
// so callers can pass it back on the next call to avoid per-series allocations.
func appendSeriesChunks(s *memSeries, mint, maxt int64, chks []chunks.Meta, headChunksBuf []*memChunk) ([]chunks.Meta, []*memChunk) {
	for i, c := range s.mmappedChunks {
		// Do not expose chunks that are outside of the specified range.
		if !c.OverlapsClosedInterval(mint, maxt) {
			continue
		}
		chks = append(chks, chunks.Meta{
			MinTime: c.minTime,
			MaxTime: c.maxTime,
			Ref:     chunks.ChunkRef(chunks.NewHeadChunkRef(s.ref, s.headChunkID(i))),
		})
	}

	if s.headChunks == nil {
		return chks, headChunksBuf
	}

	// Fast path: single head chunk — no allocation, no linked-list walk.
	if s.headChunks.prev == nil {
		if s.headChunks.OverlapsClosedInterval(mint, maxt) {
			chks = append(chks, chunks.Meta{
				MinTime: s.headChunks.minTime,
				MaxTime: math.MaxInt64,
				Ref:     chunks.ChunkRef(chunks.NewHeadChunkRef(s.ref, s.headChunkID(len(s.mmappedChunks)))),
			})
		}
		return chks, headChunksBuf
	}

	// Multiple head chunks: collect once O(N), iterate O(N).
	headChunksBuf = collectHeadChunks(s.headChunks, headChunksBuf[:0])
	for i, chk := range headChunksBuf {
		maxTime := chk.maxTime
		if i == len(headChunksBuf)-1 {
			maxTime = math.MaxInt64 // Open (newest) chunk.
		}
		if chk.OverlapsClosedInterval(mint, maxt) {
			chks = append(chks, chunks.Meta{
				MinTime: chk.minTime,
				MaxTime: maxTime,
				Ref:     chunks.ChunkRef(chunks.NewHeadChunkRef(s.ref, s.headChunkID(len(s.mmappedChunks)+i))),
			})
		}
	}
	return chks, headChunksBuf
}

const oooChunkIDMask = 1 << 23

// wrapChunkID reduces id into the 23-bit chunk ID space (bits 0..22 of HeadChunkRef),
// so that IDs never overflow into the OOO flag at bit 23. Callers wrap in both
// directions: pos + firstChunkID when a chunk ID is assigned, and id - firstChunkID
// when its position is looked up.
// HeadChunkID is uint64, so id - firstChunkID wraps modulo 2^64 when firstChunkID > id;
// masking with oooChunkIDMask-1 recovers the 23-bit position.
func wrapChunkID(id chunks.HeadChunkID) chunks.HeadChunkID {
	return id & (oooChunkIDMask - 1)
}

// headChunkID returns the HeadChunkID referred to by the given position.
// * 0 <= pos < len(s.mmappedChunks) refer to s.mmappedChunks[pos]
// * pos >= len(s.mmappedChunks) refers to s.headChunks linked list.
//
// The position is wrapped modulo oooChunkIDMask so that firstChunkID can grow
// indefinitely without overflowing the 23-bit ID space. Correctness requires the
// number of chunks a series holds to stay below 2^23,
// which pushHeadChunk enforces.
func (s *memSeries) headChunkID(pos int) chunks.HeadChunkID {
	return wrapChunkID(chunks.HeadChunkID(pos) + s.firstChunkID)
}

// oooHeadChunkID returns the HeadChunkID referred to by the given position.
// Only the bottom 24 bits are used. Bit 23 is always 1 for an OOO chunk; for the rest:
// * 0 <= pos < len(s.oooMmappedChunks) refer to s.oooMmappedChunks[pos]
// * pos == len(s.oooMmappedChunks) refers to s.oooHeadChunk
// The caller must ensure that s.ooo is not nil.
//
// The position is wrapped modulo oooChunkIDMask so that firstOOOChunkID can
// grow indefinitely without overflowing the 23-bit ID space. Correctness
// requires len(oooMmappedChunks) to stay below 2^23, which is
// enforced by the guard in mmapCurrentOOOHeadChunk.
func (s *memSeries) oooHeadChunkID(pos int) chunks.HeadChunkID {
	return wrapChunkID(chunks.HeadChunkID(pos)+s.ooo.firstOOOChunkID) | oooChunkIDMask
}

func unpackHeadChunkRef(ref chunks.ChunkRef) (seriesID chunks.HeadSeriesRef, chunkID chunks.HeadChunkID, isOOO bool) {
	sid, cid := chunks.HeadChunkRef(ref).Unpack()
	return sid, (cid & (oooChunkIDMask - 1)), (cid & oooChunkIDMask) != 0
}

// LabelNamesFor returns all the label names for the series referred to by the postings.
// The names returned are sorted.
func (h *headIndexReader) LabelNamesFor(ctx context.Context, series index.Postings) ([]string, error) {
	namesMap := make(map[string]struct{})
	i := 0
	for series.Next() {
		i++
		if i%checkContextEveryNIterations == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		memSeries := h.head.series.getByID(chunks.HeadSeriesRef(series.At()))
		if memSeries == nil {
			// Series not found, this happens during compaction,
			// when series was garbage collected after the caller got the series IDs.
			continue
		}
		memSeries.labels().Range(func(lbl labels.Label) {
			namesMap[lbl.Name] = struct{}{}
		})
	}
	if err := series.Err(); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(namesMap))
	for name := range namesMap {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

// Chunks returns a ChunkReader against the block.
// The reader is not safe for concurrent use from multiple goroutines.
func (h *Head) Chunks() (ChunkReader, error) {
	return h.chunksRange(math.MinInt64, math.MaxInt64, h.iso.State(math.MinInt64, math.MaxInt64))
}

func (h *Head) chunksRange(mint, maxt int64, is *isolationState) (*headChunkReader, error) {
	h.closedMtx.Lock()
	defer h.closedMtx.Unlock()
	if h.closed {
		return nil, errors.New("can't read from a closed head")
	}
	if hmin := h.MinTime(); hmin > mint {
		mint = hmin
	}
	return &headChunkReader{
		head:     h,
		mint:     mint,
		maxt:     maxt,
		isoState: is,
	}, nil
}

// headChunkReader provides chunk reading for the head block.
// Not safe for concurrent use from multiple goroutines.
type headChunkReader struct {
	head       *Head
	mint, maxt int64
	isoState   *isolationState
	// evicting captures the series eviction in progress when this reader is opened.
	// It allows missing chunks from that eviction to be skipped. Set only for query
	// readers that also read the blocks containing those samples.
	//
	// Before setting evicting, the caller must ensure that the series' samples have
	// been written to blocks and those blocks have been added to the DB.
	evicting *evictedSeries
	// When true, enables the head-chunks cache. Range queries benefit from
	// caching because they look up every chunk of a series; instant queries
	// only need one chunk per series, so the cache is wasted overhead.
	enableCache bool
	// Cache for head chunks — avoids O(n²) linked-list walks when
	// iterating all chunks of a series oldest-to-newest.
	cachedKey        headChunkCacheKey
	cachedHeadChunks []*memChunk
}

// headChunkCacheKey identifies the chunk-layout state of a series at
// collection time; any layout change (append, mmapping, truncation) alters at
// least one field, invalidating the cached slice.
type headChunkCacheKey struct {
	ref          storage.SeriesRef
	head         *memChunk          // Head pointer; detects head-chunk replacement.
	mmapLen      int                // len(s.mmappedChunks); detects mmap events.
	firstChunkID chunks.HeadChunkID // Detects truncation.
}

// headChunkCacheKeyFor returns the cache key for the current chunk layout of s.
// The series lock must be held.
func headChunkCacheKeyFor(s *memSeries) headChunkCacheKey {
	return headChunkCacheKey{
		ref:          storage.SeriesRef(s.ref),
		head:         s.headChunks,
		mmapLen:      len(s.mmappedChunks),
		firstChunkID: s.firstChunkID,
	}
}

func (h *headChunkReader) Close() error {
	if h.isoState != nil {
		h.isoState.Close()
	}
	// Release the cache so a closed reader retains no chunk data.
	h.cachedKey = headChunkCacheKey{}
	h.cachedHeadChunks = nil
	return nil
}

// EnableChunkCache enables the head-chunk cache for sequential chunk access
// patterns (range queries, compaction), which look up every chunk of a series.
// The cache is invalidated whenever the series' chunk layout changes (a
// parallel append, mmapping, or truncation), falling back to O(n) for that
// lookup.
func (h *headChunkReader) EnableChunkCache() {
	h.enableCache = true
}

// getOrCollectHeadChunks returns the cached head-chunk slice for s, collecting
// it first if the cache does not match the series' current chunk layout.
// The series lock must be held; the fingerprint comparison is only consistent
// against concurrent appends, mmapping, and truncation under that lock.
func (h *headChunkReader) getOrCollectHeadChunks(s *memSeries) []*memChunk {
	// Skip if the cache is disabled (instant queries) or there are no head chunks or there's only one.
	if !h.enableCache || s.headChunks == nil || s.headChunks.prev == nil {
		return nil
	}

	key := headChunkCacheKeyFor(s)
	if key == h.cachedKey {
		return h.cachedHeadChunks
	}

	buf := h.cachedHeadChunks[:0]
	// Pre-size the first collection, and do not carry oversized backing arrays
	// from one series to the next (the headChunksBufMaxCap policy used for
	// headChunksBuf) — but keep a large array while it still serves the same
	// series.
	if c := cap(buf); c == 0 || (c > headChunksBufMaxCap && key.ref != h.cachedKey.ref) {
		buf = make([]*memChunk, 0, s.headChunkCount.Load())
	}
	h.cachedHeadChunks = collectHeadChunks(s.headChunks, buf)
	h.cachedKey = key
	return h.cachedHeadChunks
}

// ChunkOrIterable returns the chunk for the reference number.
func (h *headChunkReader) ChunkOrIterable(meta chunks.Meta) (chunkenc.Chunk, chunkenc.Iterable, error) {
	chk, _, err := h.chunk(meta, false)
	if errors.Is(err, storage.ErrNotFound) && h.skipEvictedSeries(meta) {
		return nil, noSamples{}, nil
	}
	return chk, nil, err
}

type ChunkReaderWithCopy interface {
	ChunkOrIterableWithCopy(meta chunks.Meta) (chunkenc.Chunk, chunkenc.Iterable, int64, error)
}

// ChunkOrIterableWithCopy returns the chunk for the reference number.
// If the chunk is the in-memory chunk, then it makes a copy and returns the copied chunk, plus the max time of the chunk.
func (h *headChunkReader) ChunkOrIterableWithCopy(meta chunks.Meta) (chunkenc.Chunk, chunkenc.Iterable, int64, error) {
	chk, maxTime, err := h.chunk(meta, true)
	if errors.Is(err, storage.ErrNotFound) && h.skipEvictedSeries(meta) {
		return nil, noSamples{}, 0, nil
	}
	return chk, nil, maxTime, err
}

// skipEvictedSeries reports whether a chunk can be skipped because its series
// was removed by this eviction.
func (h *headChunkReader) skipEvictedSeries(meta chunks.Meta) bool {
	sid, _, isOOO := unpackHeadChunkRef(meta.Ref)
	// Series with out-of-order data are excluded from these evictions, so missing
	// out-of-order chunks must not be skipped.
	if isOOO {
		return false
	}
	if !h.evicting.contains(sid) {
		return false
	}
	if h.head.series.getByID(sid) != nil {
		// The series was retained, so preserve the missing-chunk error.
		return false
	}
	h.head.metrics.chunkReadsOfRemovedSeries.Inc()
	return true
}

// noSamples is a chunkenc.Iterable without samples.
type noSamples struct{}

func (noSamples) Iterator(chunkenc.Iterator) chunkenc.Iterator {
	return chunkenc.NewNopIterator()
}

// chunk returns the chunk for the reference number.
// If copyLastChunk is true, then it makes a copy of the head chunk if asked for it.
// Also returns max time of the chunk.
func (h *headChunkReader) chunk(meta chunks.Meta, copyLastChunk bool) (chunkenc.Chunk, int64, error) {
	sid, cid, isOOO := unpackHeadChunkRef(meta.Ref)

	s := h.head.series.getByID(sid)
	// This means that the series has been garbage collected.
	if s == nil {
		return nil, 0, storage.ErrNotFound
	}

	s.Lock()
	defer s.Unlock()
	var headChunks []*memChunk
	if !isOOO {
		headChunks = h.getOrCollectHeadChunks(s)
	}
	return h.head.chunkFromSeries(s, cid, isOOO, h.mint, h.maxt, h.isoState, copyLastChunk, headChunks)
}

// Dumb thing to defeat chunk pool.
type wrapOOOHeadChunk struct {
	chunkenc.Chunk
}

// Call with s locked.
func (h *Head) chunkFromSeries(s *memSeries, cid chunks.HeadChunkID, isOOO bool, mint, maxt int64, isoState *isolationState, copyLastChunk bool, headChunks []*memChunk) (chunkenc.Chunk, int64, error) {
	if isOOO {
		chk, maxTime, err := s.oooChunk(cid, h.chunkDiskMapper, &h.memChunkPool)
		return wrapOOOHeadChunk{chk}, maxTime, err
	}
	c, headChunk, isOpen, err := s.chunk(cid, h.chunkDiskMapper, &h.memChunkPool, headChunks)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if !headChunk {
			// Set this to nil so that Go GC can collect it after it has been used.
			c.chunk = nil
			c.prev = nil
			h.memChunkPool.Put(c)
		}
	}()

	// This means that the chunk is outside the specified range.
	if !c.OverlapsClosedInterval(mint, maxt) {
		return nil, 0, storage.ErrNotFound
	}

	chk, maxTime := c.chunk, c.maxTime
	if headChunk && isOpen && copyLastChunk {
		// The caller may ask to copy the head chunk in order to take the
		// bytes of the chunk without causing the race between read and append.
		newB := bytes.Clone(s.headChunks.chunk.Bytes())
		// TODO(codesome): Put back in the pool (non-trivial).
		chk, err = h.opts.ChunkPool.Get(s.headChunks.chunk.Encoding(), newB)
		if err != nil {
			return nil, 0, err
		}
	}

	// Skip the per-sample isolation scan in iteratorForChunkCopy when every sample in s is already visible:
	// - s.txs is empty, meaning all append IDs were already pruned below lowWatermark or loaded via WAL replay.
	// - No appends were in flight at snapshot time and lastAppendID <= maxAppendID, meaning nothing was appended after the snapshot.
	// NOTE: When incompleteAppends is non-empty, lastAppendID alone is not enough because appendIDs are assigned when
	// opening an appender while s.txs records commit order, so an incomplete higher ID can sit before a committed lower ID.
	if copyLastChunk && isoState != nil && !isoState.IsolationDisabled() {
		if len(isoState.incompleteAppends) == 0 {
			if lastAppendID, ok := s.txs.lastAppendID(); !ok || lastAppendID <= isoState.maxAppendID {
				isoState = nil
			}
		} else if _, ok := s.txs.lastAppendID(); !ok {
			isoState = nil
		}
	}

	return &safeHeadChunk{
		Chunk:    chk,
		s:        s,
		cid:      cid,
		isoState: isoState,
	}, maxTime, nil
}

// chunk returns the chunk for the HeadChunkID from memory or by m-mapping it from the disk.
// If headChunk is false, it means that the returned *memChunk
// (and not the chunkenc.Chunk inside it) can be garbage collected after its usage.
// if isOpen is true, it means that the returned *memChunk is used for appends.
func (s *memSeries) chunk(id chunks.HeadChunkID, chunkDiskMapper *chunks.ChunkDiskMapper, memChunkPool *sync.Pool, headChunks []*memChunk) (chunk *memChunk, headChunk, isOpen bool, err error) {
	// ix is the chunk's oldest-first position in the logical sequence. Chunk IDs
	// increase by one per chunk, so wrapChunkID(id-firstChunkID) yields that
	// position even after the IDs have wrapped past 0.
	// s.mmappedChunks is stored oldest-first, while the s.headChunks linked list is
	// stored newest-first:
	//
	// memSeries {
	//   mmappedChunks: [t0, t1, t2]
	//   headChunks:    {t5}->{t4}->{t3}
	// }
	//
	// Values below len(s.mmappedChunks) index the slice directly. Remaining values
	// index head chunks oldest-first; the pre-collected headChunks slice already uses
	// this order, while the linked-list fallback reverses the index.
	ix := int(wrapChunkID(id - s.firstChunkID))

	if ix < len(s.mmappedChunks) {
		chk, err := chunkDiskMapper.Chunk(s.mmappedChunks[ix].ref)
		if err != nil {
			if _, ok := errors.AsType[*chunks.ChunkCorruptionErr](err); ok {
				panic(err)
			}
			return nil, false, false, err
		}
		mc := memChunkPool.Get().(*memChunk)
		mc.chunk = chk
		mc.minTime = s.mmappedChunks[ix].minTime
		mc.maxTime = s.mmappedChunks[ix].maxTime
		return mc, false, false, nil
	}

	// Head chunk lookup.
	ix -= len(s.mmappedChunks)

	// Fast path: use pre-collected slice for O(1) indexed lookup.
	if headChunks != nil {
		if ix >= len(headChunks) {
			return nil, false, false, storage.ErrNotFound
		}
		return headChunks[ix], true, ix == len(headChunks)-1, nil
	}

	// Fallback: walk the linked list.
	headChunksLen := int(s.headChunkCount.Load())
	if ix >= headChunksLen {
		return nil, false, false, storage.ErrNotFound
	}
	// Walk from newest (offset 0) to target. The list is newest-first,
	// but ix is oldest-first, so reverse the offset.
	offset := headChunksLen - ix - 1
	elem := s.headChunks
	for range offset {
		if elem == nil {
			break
		}
		elem = elem.prev
	}
	if elem == nil {
		// Defensive: headChunkCount disagreed with the actual list length.
		// This only catches walks that run off the end of the list.
		return nil, false, false, storage.ErrNotFound
	}
	return elem, true, offset == 0, nil
}

// oooChunk returns the chunk for the HeadChunkID by m-mapping it from the disk.
// It never returns the head OOO chunk.
func (s *memSeries) oooChunk(id chunks.HeadChunkID, chunkDiskMapper *chunks.ChunkDiskMapper, _ *sync.Pool) (chunk chunkenc.Chunk, maxTime int64, err error) {
	// ix is the index into s.ooo.oooMmappedChunks. Chunk IDs increase by one per
	// chunk, so wrapChunkID(id-firstOOOChunkID) recovers the index even after the
	// IDs have wrapped past 0.
	ix := int(wrapChunkID(id - s.ooo.firstOOOChunkID))

	if ix >= len(s.ooo.oooMmappedChunks) {
		return nil, 0, storage.ErrNotFound
	}

	chk, err := chunkDiskMapper.Chunk(s.ooo.oooMmappedChunks[ix].ref)
	return chk, s.ooo.oooMmappedChunks[ix].maxTime, err
}

// safeHeadChunk makes sure that the chunk can be accessed without a race condition.
type safeHeadChunk struct {
	chunkenc.Chunk
	s        *memSeries
	cid      chunks.HeadChunkID
	isoState *isolationState
}

func (c *safeHeadChunk) Iterator(reuseIter chunkenc.Iterator) chunkenc.Iterator {
	it, _ := c.iterator(reuseIter, false)
	return it
}

// The isolation-filtered iterator for a copied chunk also reports whether it hides samples.
// The chunk bytes are stable at this point: open chunks were copied, and closed or mmapped chunks cannot be appended to.
func (c *safeHeadChunk) iteratorForChunkCopy(reuseIter chunkenc.Iterator) (chunkenc.Iterator, bool) {
	if c.isoState == nil || c.isoState.IsolationDisabled() {
		return nil, false
	}
	return c.iterator(reuseIter, true)
}

func (c *safeHeadChunk) iterator(reuseIter chunkenc.Iterator, onlyIfFiltered bool) (chunkenc.Iterator, bool) {
	c.s.Lock()
	it, filtersSamples := c.s.iterator(c.cid, c.Chunk, c.isoState, reuseIter, onlyIfFiltered)
	c.s.Unlock()
	return it, filtersSamples
}

// The iterator for the requested chunk ID reports whether it filters any samples.
// If onlyIfFiltered is true, it returns nil instead when no samples are hidden.
// It is unsafe to call this concurrently with s.append(...) without holding the series lock.
func (s *memSeries) iterator(id chunks.HeadChunkID, c chunkenc.Chunk, isoState *isolationState, it chunkenc.Iterator, onlyIfFiltered bool) (chunkenc.Iterator, bool) {
	ix := int(wrapChunkID(id - s.firstChunkID))

	numSamples := c.NumSamples()
	stopAfter := numSamples

	if isoState != nil && !isoState.IsolationDisabled() {
		totalSamples := 0    // Total samples in this series.
		previousSamples := 0 // Samples before this chunk.

		for j, d := range s.mmappedChunks {
			totalSamples += int(d.numSamples)
			if j < ix {
				previousSamples += int(d.numSamples)
			}
		}

		if s.headChunks != nil {
			// Reset ix, so its base is 0 (oldest non-mmapped head chunk).
			ix -= len(s.mmappedChunks)

			// Head chunks are indexed oldest-first, matching chunk ID order, but the list is walked newest-first,
			// so j starts at the highest (newest) index and counts down.
			j := int(s.headChunkCount.Load()) - 1
			for elem := s.headChunks; elem != nil; elem = elem.prev {
				chkSamples := elem.chunk.NumSamples()
				totalSamples += chkSamples
				if j < ix {
					previousSamples += chkSamples
				}
				j--
			}
		}

		// Removing the extra transactionIDs that are relevant for samples that
		// come after this chunk, from the total transactionIDs.
		appendIDsToConsider := int(s.txs.txIDCount) - (totalSamples - (previousSamples + numSamples))

		// Iterate over the appendIDs, find the first one that the isolation state says not
		// to return.
		it := s.txs.iterator()
		for index := range appendIDsToConsider {
			appendID := it.At()
			if appendID <= isoState.maxAppendID { // Easy check first.
				if _, ok := isoState.incompleteAppends[appendID]; !ok {
					it.Next()
					continue
				}
			}
			// Stopped in a previous chunk.
			stopAfter = max(numSamples-(appendIDsToConsider-index), 0)
			break
		}
	}

	if onlyIfFiltered && stopAfter == numSamples {
		return nil, false
	}
	if stopAfter == 0 {
		return chunkenc.NewNopIterator(), numSamples > 0
	}
	if stopAfter == numSamples {
		return c.Iterator(it), false
	}
	return makeStopIterator(c, it, stopAfter), stopAfter < numSamples
}

// stopIterator wraps an Iterator, but only returns the first
// stopAfter values, if initialized with i=-1.
type stopIterator struct {
	chunkenc.Iterator

	i, stopAfter int
	// valueType is the type of the current value, or ValNone before the
	// first and after the last one.
	valueType chunkenc.ValueType
}

func (it *stopIterator) Next() chunkenc.ValueType {
	if it.i+1 >= it.stopAfter {
		it.valueType = chunkenc.ValNone
		return chunkenc.ValNone
	}
	it.i++
	it.valueType = it.Iterator.Next()
	return it.valueType
}

// Seek advances with Next, since the wrapped iterator's Seek would not stop
// after stopAfter values.
func (it *stopIterator) Seek(t int64) chunkenc.ValueType {
	for it.valueType == chunkenc.ValNone || it.AtT() < t {
		if it.Next() == chunkenc.ValNone {
			return chunkenc.ValNone
		}
	}
	return it.valueType
}

func makeStopIterator(c chunkenc.Chunk, it chunkenc.Iterator, stopAfter int) chunkenc.Iterator {
	// Re-use the Iterator object if it is a stopIterator.
	if stopIter, ok := it.(*stopIterator); ok {
		stopIter.Iterator = c.Iterator(stopIter.Iterator)
		stopIter.i = -1
		stopIter.stopAfter = stopAfter
		stopIter.valueType = chunkenc.ValNone
		return stopIter
	}

	return &stopIterator{
		Iterator:  c.Iterator(it),
		i:         -1,
		stopAfter: stopAfter,
		valueType: chunkenc.ValNone,
	}
}
