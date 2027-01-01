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
	"iter"
	"math"
	"sort"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

// OOOChunk maintains samples in time-ascending order.
// Inserts for timestamps already seen, are dropped.
// Samples are stored uncompressed to allow easy sorting.
// Perhaps we can be more efficient later.
type OOOChunk struct {
	samples []sample
}

func NewOOOChunk() *OOOChunk {
	return &OOOChunk{samples: make([]sample, 0, 4)}
}

// Insert inserts the sample such that order is maintained.
// Returns false if insert was not possible due to the same timestamp already existing.
func (o *OOOChunk) Insert(st, t int64, v float64, h *histogram.Histogram, fh *histogram.FloatHistogram) bool {
	// Although out-of-order samples can be out-of-order amongst themselves, we
	// are opinionated and expect them to be usually in-order meaning we could
	// try to append at the end first if the new timestamp is higher than the
	// last known timestamp.
	if len(o.samples) == 0 || t > o.samples[len(o.samples)-1].t {
		o.samples = append(o.samples, sample{st, t, v, h, fh})
		return true
	}

	// Find index of sample we should replace.
	i := sort.Search(len(o.samples), func(i int) bool { return o.samples[i].t >= t })

	if i >= len(o.samples) {
		// none found. append it at the end
		o.samples = append(o.samples, sample{st, t, v, h, fh})
		return true
	}

	// Duplicate sample for timestamp is not allowed.
	if o.samples[i].t == t {
		return false
	}

	// Expand length by 1 to make room. use a zero sample, we will overwrite it anyway.
	o.samples = append(o.samples, sample{})
	copy(o.samples[i+1:], o.samples[i:])
	o.samples[i] = sample{st, t, v, h, fh}

	return true
}

// hasEqualSample reports whether the chunk has a sample at t whose value equals
// (v, h, fh). A sample of a different type counts as different.
func (o *OOOChunk) hasEqualSample(t int64, v float64, h *histogram.Histogram, fh *histogram.FloatHistogram) bool {
	i := sort.Search(len(o.samples), func(i int) bool { return o.samples[i].t >= t })
	if i == len(o.samples) || o.samples[i].t != t {
		return false
	}
	s := o.samples[i]
	switch {
	case h != nil:
		return s.h != nil && h.Equals(s.h)
	case fh != nil:
		return s.fh != nil && fh.Equals(s.fh)
	default:
		return s.h == nil && s.fh == nil && math.Float64bits(s.f) == math.Float64bits(v)
	}
}

func (o *OOOChunk) NumSamples() int {
	return len(o.samples)
}

// ToEncodedChunks returns an iterator over chunks with the samples in the OOOChunk.
// If encoding fails, the iterator yields the error as its last element.
// The iterator must not be used after the OOOChunk is modified.
// useXOR2 selects XOR2 encoding for float samples; useHistogramST selects the
// ST-capable chunk encoding for integer and float histogram samples.
func (o *OOOChunk) ToEncodedChunks(mint, maxt int64, useXOR2, useHistogramST bool) iter.Seq2[memChunk, error] {
	return func(yield func(memChunk, error) bool) {
		o.encodeChunks(mint, maxt, useXOR2, useHistogramST, yield)
	}
}

func (o *OOOChunk) encodeChunks(mint, maxt int64, useXOR2, useHistogramST bool, yield func(memChunk, error) bool) {
	if len(o.samples) == 0 {
		return
	}
	var (
		err   error
		cmint int64
		cmaxt int64
		chunk chunkenc.Chunk
		app   chunkenc.Appender
	)
	prevEncoding := chunkenc.EncNone // Yes we could call the chunk for this, but this is more efficient.
	for _, s := range o.samples {
		if s.t < mint {
			continue
		}
		if s.t > maxt {
			break
		}
		encoding := chunkenc.ValFloat.ChunkEncoding(useXOR2, useHistogramST)
		switch {
		case s.h != nil:
			encoding = chunkenc.ValHistogram.ChunkEncoding(useXOR2, useHistogramST)
		case s.fh != nil:
			encoding = chunkenc.ValFloatHistogram.ChunkEncoding(useXOR2, useHistogramST)
		}

		// prevApp is the appender for the previous sample.
		prevApp := app

		if encoding != prevEncoding { // For the first sample, this will always be true as EncNone != EncXOR | EncXOR2 | EncHistogram | EncFloatHistogram
			if prevEncoding != chunkenc.EncNone {
				if !yield(memChunk{chunk, cmint, cmaxt, nil}, nil) {
					return
				}
			}
			cmint = s.t
			chunk, err = chunkenc.NewEmptyChunk(encoding)
			if err != nil {
				// This should never happen. No point using a default type as
				// calling the wrong append function would panic.
				yield(memChunk{}, err)
				return
			}
			app, err = chunk.Appender()
			if err != nil {
				yield(memChunk{}, err)
				return
			}
		}
		switch encoding {
		case chunkenc.EncXOR, chunkenc.EncXOR2:
			app.Append(s.st, s.t, s.f)
		case chunkenc.EncHistogram, chunkenc.EncHistogramST:
			var (
				newChunk chunkenc.Chunk
				recoded  bool
			)
			newChunk, recoded, app, _ = app.AppendHistogram(prevApp, s.st, s.t, s.h, false)
			if newChunk != nil { // A new chunk was allocated.
				if !recoded {
					if !yield(memChunk{chunk, cmint, cmaxt, nil}, nil) {
						return
					}
					cmint = s.t
				}
				chunk = newChunk
			}
		case chunkenc.EncFloatHistogram, chunkenc.EncFloatHistogramST:
			var (
				newChunk chunkenc.Chunk
				recoded  bool
			)
			newChunk, recoded, app, _ = app.AppendFloatHistogram(prevApp, s.st, s.t, s.fh, false)
			if newChunk != nil { // A new chunk was allocated.
				if !recoded {
					if !yield(memChunk{chunk, cmint, cmaxt, nil}, nil) {
						return
					}
					cmint = s.t
				}
				chunk = newChunk
			}
		}
		cmaxt = s.t
		prevEncoding = encoding
	}
	if prevEncoding != chunkenc.EncNone {
		yield(memChunk{chunk, cmint, cmaxt, nil}, nil)
	}
}
