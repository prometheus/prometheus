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
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/annotations"
)

const (
	chunkedReadV2ContentType = "application/x-streamed-protobuf; proto=prometheus.ChunkedReadResponseV2"

	// defaultStreamSymbolTableSize bounds per-stream encoder memory while keeping
	// common label names, external labels, and recent values hot in cache.
	defaultStreamSymbolTableSize = 4096

	// maxStreamSymbolTableSize bounds decoder memory against oversized frames or
	// malicious symbol IDs.
	maxStreamSymbolTableSize = 65536

	noSymbolIdx int32 = -1
)

type cachedLabelRef struct {
	nameID uint32
	valID  uint32
}

type symbolSlot struct {
	val   string
	prev  int32
	next  int32
	frame uint64
}

// streamSymbolEncoder maintains a fixed-capacity LRU symbol table across a
// chunked v2 stream and tracks pending symbol additions/evictions per frame.
// Slots pinned during the currently open frame are never evicted until the
// frame is flushed so the decoder can apply frame symbols before decoding series.
type streamSymbolEncoder struct {
	capacity      int
	slots         []symbolSlot
	byVal         map[string]uint32
	head          int32
	tail          int32
	frameEpoch    uint64
	pinnedInFrame int

	pendingSymbols   []string
	pendingSymbolIDs []uint32
	hasCustomIDs     bool

	// Reusable per-stream scratch buffers for StreamChunkedReadResponsesV2.
	seriesLbls     []prompb.Label
	lbls           []prompb.Label
	lastLabels     []cachedLabelRef
	frameSeries    []prompb.ChunkedSeriesV2
	frameRefsBuf   []uint32
	frameChunksBuf []prompb.Chunk
}

func newStreamSymbolEncoder(capacity int) *streamSymbolEncoder {
	if capacity <= 0 {
		capacity = defaultStreamSymbolTableSize
	}
	if capacity > maxStreamSymbolTableSize {
		capacity = maxStreamSymbolTableSize
	}
	return &streamSymbolEncoder{
		capacity:   capacity,
		slots:      make([]symbolSlot, 0, min(capacity, 256)),
		byVal:      make(map[string]uint32, min(capacity, 256)),
		head:       noSymbolIdx,
		tail:       noSymbolIdx,
		frameEpoch: 1,
	}
}

func (e *streamSymbolEncoder) reset(capacity int) {
	if capacity <= 0 {
		capacity = defaultStreamSymbolTableSize
	}
	if capacity > maxStreamSymbolTableSize {
		capacity = maxStreamSymbolTableSize
	}
	e.capacity = capacity
	clear(e.slots)
	e.slots = e.slots[:0]
	clear(e.byVal)
	e.head = noSymbolIdx
	e.tail = noSymbolIdx
	e.frameEpoch = 1
	e.pinnedInFrame = 0
	clear(e.pendingSymbols)
	e.pendingSymbols = e.pendingSymbols[:0]
	e.pendingSymbolIDs = e.pendingSymbolIDs[:0]
	e.hasCustomIDs = false
	e.resetFrameBuffers()
	clear(e.seriesLbls)
	e.seriesLbls = e.seriesLbls[:0]
	clear(e.lbls)
	e.lbls = e.lbls[:0]
	e.lastLabels = e.lastLabels[:0]
}

func (e *streamSymbolEncoder) resetFrameBuffers() {
	clear(e.frameSeries)
	e.frameSeries = e.frameSeries[:0]
	e.frameRefsBuf = e.frameRefsBuf[:0]
	clear(e.frameChunksBuf)
	e.frameChunksBuf = e.frameChunksBuf[:0]
}

func (e *streamSymbolEncoder) availableForSeries() int {
	return e.capacity - e.pinnedInFrame
}

func (e *streamSymbolEncoder) ensureMinCapacity(needed int) {
	if needed <= e.capacity {
		return
	}
	e.capacity = min(needed, maxStreamSymbolTableSize)
}

func (e *streamSymbolEncoder) internHint(s string, hintID uint32) (id uint32, byteCost int, err error) {
	if int(hintID) < len(e.slots) && e.slots[hintID].val == s {
		if e.slots[hintID].frame != e.frameEpoch {
			e.touch(hintID)
		}
		return hintID, 0, nil
	}
	return e.intern(s)
}

func (e *streamSymbolEncoder) internLabelPair(name, value string, labelIdx int) (nid, vid uint32, byteCost int, err error) {
	var nCost, vCost int
	if labelIdx < len(e.lastLabels) {
		c := e.lastLabels[labelIdx]
		nid, nCost, err = e.internHint(name, c.nameID)
		if err == nil {
			vid, vCost, err = e.internHint(value, c.valID)
		}
	} else {
		nid, nCost, err = e.intern(name)
		if err == nil {
			vid, vCost, err = e.intern(value)
		}
	}
	if err != nil {
		return 0, 0, 0, err
	}
	if labelIdx < len(e.lastLabels) {
		e.lastLabels[labelIdx] = cachedLabelRef{nameID: nid, valID: vid}
	} else {
		e.lastLabels = append(e.lastLabels, cachedLabelRef{nameID: nid, valID: vid})
	}
	return nid, vid, nCost + vCost + uvarintSize(nid) + uvarintSize(vid), nil
}

func (e *streamSymbolEncoder) intern(s string) (id uint32, byteCost int, err error) {
	if existingID, ok := e.byVal[s]; ok {
		if e.slots[existingID].frame != e.frameEpoch {
			e.touch(existingID)
		}
		return existingID, 0, nil
	}

	if len(e.slots) < e.capacity {
		id = uint32(len(e.slots))
		e.slots = append(e.slots, symbolSlot{
			val:   s,
			prev:  noSymbolIdx,
			next:  e.head,
			frame: e.frameEpoch,
		})
		if e.head != noSymbolIdx {
			e.slots[e.head].prev = int32(id)
		} else {
			e.tail = int32(id)
		}
		e.head = int32(id)
		e.byVal[s] = id
		e.pinnedInFrame++
		e.pendingSymbols = append(e.pendingSymbols, s)
		e.pendingSymbolIDs = append(e.pendingSymbolIDs, id)
		return id, 2 + len(s), nil
	}

	cand := e.tail
	for cand != noSymbolIdx && e.slots[cand].frame == e.frameEpoch {
		cand = e.slots[cand].prev
	}
	if cand == noSymbolIdx {
		return 0, 0, fmt.Errorf("stream symbol table capacity %d exhausted within a single frame", e.capacity)
	}

	id = uint32(cand)
	delete(e.byVal, e.slots[id].val)
	e.slots[id].val = s
	e.byVal[s] = id
	e.touch(id)

	e.pendingSymbols = append(e.pendingSymbols, s)
	e.pendingSymbolIDs = append(e.pendingSymbolIDs, id)
	e.hasCustomIDs = true
	return id, 4 + len(s), nil
}

func (e *streamSymbolEncoder) touch(id uint32) {
	slot := &e.slots[id]
	if slot.frame != e.frameEpoch {
		slot.frame = e.frameEpoch
		e.pinnedInFrame++
	}
	idx := int32(id)
	if idx == e.head {
		return
	}

	if slot.prev != noSymbolIdx {
		e.slots[slot.prev].next = slot.next
	}
	if slot.next != noSymbolIdx {
		e.slots[slot.next].prev = slot.prev
	} else {
		e.tail = slot.prev
	}

	slot.prev = noSymbolIdx
	slot.next = e.head
	if e.head != noSymbolIdx {
		e.slots[e.head].prev = idx
	} else {
		e.tail = idx
	}
	e.head = idx
}

func (e *streamSymbolEncoder) pendingForFrame() ([]string, []uint32) {
	if !e.hasCustomIDs {
		return e.pendingSymbols, nil
	}
	return e.pendingSymbols, e.pendingSymbolIDs
}

func (e *streamSymbolEncoder) nextFrame() {
	e.frameEpoch++
	e.pinnedInFrame = 0
	e.hasCustomIDs = false
	clear(e.pendingSymbols)
	e.pendingSymbols = e.pendingSymbols[:0]
	e.pendingSymbolIDs = e.pendingSymbolIDs[:0]
}

// StreamChunkedReadResponsesV2 batches series chunks into delimited ChunkedReadResponseV2
// frames up to maxBytesInFrame while encoding series labels against a bounded per-stream
// symbol table. If symEnc is nil, a default bounded encoder is created for the call.
func StreamChunkedReadResponsesV2(
	stream io.Writer,
	queryIndex int64,
	ss storage.ChunkSeriesSet,
	sortedExternalLabels []prompb.Label,
	maxBytesInFrame int,
	marshalPool *sync.Pool,
	symEnc *streamSymbolEncoder,
) (annotations.Annotations, error) {
	if symEnc == nil {
		symEnc = newStreamSymbolEncoder(defaultStreamSymbolTableSize)
	}
	if maxBytesInFrame <= 0 {
		maxBytesInFrame = 1
	}

	var (
		iter           chunks.Iterator
		frameBytesLeft = maxBytesInFrame
	)
	symEnc.resetFrameBuffers()

	flushFrame := func() error {
		if len(symEnc.frameSeries) == 0 {
			return nil
		}
		symbols, symbolIDs := symEnc.pendingForFrame()
		resp := &prompb.ChunkedReadResponseV2{
			ChunkedSeries: symEnc.frameSeries,
			QueryIndex:    queryIndex,
			Symbols:       symbols,
			SymbolIds:     symbolIDs,
		}
		b, err := resp.PooledMarshal(marshalPool)
		if err != nil {
			return fmt.Errorf("marshal ChunkedReadResponseV2: %w", err)
		}
		if _, err := stream.Write(b); err != nil {
			return fmt.Errorf("write ChunkedReadResponseV2 to stream: %w", err)
		}
		if marshalPool != nil {
			marshalPool.Put(&b)
		}

		symEnc.nextFrame()
		symEnc.resetFrameBuffers()
		frameBytesLeft = maxBytesInFrame
		return nil
	}

	encodeSeriesLabels := func(seriesLabels []prompb.Label, rawLabels labels.Labels, useMerged bool) ([]uint32, int, error) {
		numPairs := rawLabels.Len()
		if useMerged {
			numPairs = len(seriesLabels)
		}
		if len(symEnc.frameSeries) > 0 && symEnc.availableForSeries() < 2*numPairs {
			if err := flushFrame(); err != nil {
				return nil, 0, err
			}
		}
		symEnc.ensureMinCapacity(2 * numPairs)

		refStart := len(symEnc.frameRefsBuf)
		bytesAdded := 0
		labelIdx := 0
		if useMerged {
			for _, lbl := range seriesLabels {
				nid, vid, cost, err := symEnc.internLabelPair(lbl.Name, lbl.Value, labelIdx)
				if err != nil {
					return nil, 0, err
				}
				labelIdx++
				symEnc.frameRefsBuf = append(symEnc.frameRefsBuf, nid, vid)
				bytesAdded += cost
			}
		} else {
			var internErr error
			rawLabels.Range(func(lbl labels.Label) {
				if internErr != nil {
					return
				}
				nid, vid, cost, err := symEnc.internLabelPair(lbl.Name, lbl.Value, labelIdx)
				if err != nil {
					internErr = err
					return
				}
				labelIdx++
				symEnc.frameRefsBuf = append(symEnc.frameRefsBuf, nid, vid)
				bytesAdded += cost
			})
			if internErr != nil {
				return nil, 0, internErr
			}
		}
		symEnc.lastLabels = symEnc.lastLabels[:labelIdx]
		refs := symEnc.frameRefsBuf[refStart:len(symEnc.frameRefsBuf):len(symEnc.frameRefsBuf)]
		return refs, bytesAdded + 8, nil
	}

	for ss.Next() {
		series := ss.At()
		rawLabels := series.Labels()
		useMerged := len(sortedExternalLabels) > 0
		if useMerged {
			symEnc.seriesLbls = prompb.FromLabels(rawLabels, symEnc.seriesLbls)
			symEnc.lbls = mergedLabelsInto(symEnc.lbls, symEnc.seriesLbls, sortedExternalLabels)
		}

		iter = series.Iterator(iter)
		isNext := iter.Next()
		if !isNext {
			if err := iter.Err(); err != nil {
				return ss.Warnings(), err
			}
			continue
		}

		var (
			labelRefs []uint32
			lblBytes  int
			err       error
		)

		labelRefs, lblBytes, err = encodeSeriesLabels(symEnc.lbls, rawLabels, useMerged)
		if err != nil {
			return ss.Warnings(), err
		}
		chunkStartIdx := len(symEnc.frameChunksBuf)
		frameBytesLeft -= lblBytes

		for isNext {
			chk := iter.At()
			if chk.Chunk == nil {
				return ss.Warnings(), fmt.Errorf("StreamChunkedReadResponsesV2: found not populated chunk returned by SeriesSet at ref: %v", chk.Ref)
			}

			pbChk := prompb.Chunk{
				MinTimeMs: chk.MinTime,
				MaxTimeMs: chk.MaxTime,
				Type:      prompb.Chunk_Encoding(chk.Chunk.Encoding()),
				Data:      chk.Chunk.Bytes(),
			}
			symEnc.frameChunksBuf = append(symEnc.frameChunksBuf, pbChk)
			frameBytesLeft -= pbChk.Size() + 4

			isNext = iter.Next()
			if frameBytesLeft > 0 && isNext {
				continue
			}

			// Commit the accumulated chunks for this series into the open frame.
			if len(symEnc.frameChunksBuf) > chunkStartIdx {
				chks := symEnc.frameChunksBuf[chunkStartIdx:len(symEnc.frameChunksBuf):len(symEnc.frameChunksBuf)]
				symEnc.frameSeries = append(symEnc.frameSeries, prompb.ChunkedSeriesV2{
					LabelRefs: labelRefs,
					Chunks:    chks,
				})
			}

			if frameBytesLeft <= 0 {
				if err := flushFrame(); err != nil {
					return ss.Warnings(), err
				}
				chunkStartIdx = len(symEnc.frameChunksBuf)
				if isNext {
					labelRefs, lblBytes, err = encodeSeriesLabels(symEnc.lbls, rawLabels, useMerged)
					if err != nil {
						return ss.Warnings(), err
					}
					chunkStartIdx = len(symEnc.frameChunksBuf)
					frameBytesLeft -= lblBytes
				}
			}
		}
		if err := iter.Err(); err != nil {
			return ss.Warnings(), err
		}
	}

	if err := flushFrame(); err != nil {
		return ss.Warnings(), err
	}
	return ss.Warnings(), ss.Err()
}

func uvarintSize(v uint32) int {
	switch {
	case v < 1<<7:
		return 1
	case v < 1<<14:
		return 2
	case v < 1<<21:
		return 3
	case v < 1<<28:
		return 4
	default:
		return 5
	}
}

type chunkedV2SeriesSet struct {
	chunkedReader  *ChunkedReader
	respBody       io.ReadCloser
	mint, maxt     int64
	cancel         func(error)
	symbols        []string
	maxSymbols     int
	scratchBuilder labels.ScratchBuilder
	frameSeries    []prompb.ChunkedSeriesV2
	frameIdx       int

	current   storage.Series
	err       error
	exhausted bool
}

// NewChunkedV2SeriesSet returns a streaming storage.SeriesSet for STREAMED_CHUNKS_V2 responses.
func NewChunkedV2SeriesSet(chunkedReader *ChunkedReader, respBody io.ReadCloser, mint, maxt int64, cancel func(error)) storage.SeriesSet {
	return &chunkedV2SeriesSet{
		chunkedReader: chunkedReader,
		respBody:      respBody,
		mint:          mint,
		maxt:          maxt,
		cancel:        cancel,
		maxSymbols:    maxStreamSymbolTableSize,
	}
}

func (s *chunkedV2SeriesSet) finish(err error) bool {
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
		if s.respBody != nil {
			_, _ = io.Copy(io.Discard, s.respBody)
		}
	}
	if s.respBody != nil {
		_ = s.respBody.Close()
	}
	if s.cancel != nil {
		s.cancel(err)
	}
	s.exhausted = true
	return false
}

func (s *chunkedV2SeriesSet) applySymbols(syms []string, ids []uint32) error {
	if len(ids) == 0 {
		if len(s.symbols)+len(syms) > s.maxSymbols {
			return fmt.Errorf("remote read v2 symbol table exceeded max size %d", s.maxSymbols)
		}
		s.symbols = append(s.symbols, syms...)
		return nil
	}
	if len(ids) != len(syms) {
		return fmt.Errorf("remote read v2 symbol_ids length %d does not match symbols length %d", len(ids), len(syms))
	}
	for i, id := range ids {
		if int(id) >= s.maxSymbols {
			return fmt.Errorf("remote read v2 symbol id %d exceeded max size %d", id, s.maxSymbols)
		}
		switch {
		case int(id) < len(s.symbols):
			s.symbols[id] = syms[i]
		case int(id) == len(s.symbols):
			s.symbols = append(s.symbols, syms[i])
		default:
			return fmt.Errorf("remote read v2 symbol id %d out of bounds for table size %d", id, len(s.symbols))
		}
	}
	return nil
}

func (s *chunkedV2SeriesSet) Next() bool {
	if s.exhausted {
		return false
	}

	if s.frameIdx >= len(s.frameSeries) {
		var res prompb.ChunkedReadResponseV2
		err := s.chunkedReader.NextProto(&res)
		if err == nil {
			err = s.applySymbols(res.Symbols, res.SymbolIds)
		}
		if err == nil && len(res.ChunkedSeries) == 0 {
			err = errors.New("remote read v2 response contains no chunked series")
		}
		if err != nil {
			return s.finish(err)
		}
		s.frameSeries = res.ChunkedSeries
		s.frameIdx = 0
	}

	cs := &s.frameSeries[s.frameIdx]
	s.frameIdx++

	if len(cs.LabelRefs)%2 != 0 {
		return s.finish(fmt.Errorf("remote read v2 series has odd label_refs length %d", len(cs.LabelRefs)))
	}

	s.scratchBuilder.Reset()
	for i := 0; i < len(cs.LabelRefs); i += 2 {
		nameID := cs.LabelRefs[i]
		valID := cs.LabelRefs[i+1]
		if int(nameID) >= len(s.symbols) || int(valID) >= len(s.symbols) {
			return s.finish(fmt.Errorf("remote read v2 label_ref out of bounds (%d, %d) for symbol table size %d", nameID, valID, len(s.symbols)))
		}
		s.scratchBuilder.Add(s.symbols[nameID], s.symbols[valID])
	}
	s.scratchBuilder.Sort()

	s.current = &chunkedV2Series{
		labels: s.scratchBuilder.Labels(),
		chunks: cs.Chunks,
		mint:   s.mint,
		maxt:   s.maxt,
	}
	return true
}

func (s *chunkedV2SeriesSet) At() storage.Series {
	return s.current
}

func (s *chunkedV2SeriesSet) Err() error {
	return s.err
}

func (*chunkedV2SeriesSet) Warnings() annotations.Annotations {
	return nil
}

type chunkedV2Series struct {
	labels     labels.Labels
	chunks     []prompb.Chunk
	mint, maxt int64
}

var _ storage.Series = &chunkedV2Series{}

func (s *chunkedV2Series) Labels() labels.Labels {
	return s.labels
}

func (s *chunkedV2Series) Iterator(it chunkenc.Iterator) chunkenc.Iterator {
	csIt, ok := it.(*chunkedSeriesIterator)
	if ok {
		csIt.reset(s.chunks, s.mint, s.maxt)
		return csIt
	}
	return newChunkedSeriesIterator(s.chunks, s.mint, s.maxt)
}
