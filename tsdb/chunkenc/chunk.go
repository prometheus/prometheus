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

package chunkenc

import (
	"fmt"
	"math"
	"sync"

	"github.com/prometheus/prometheus/model/histogram"
)

// Encoding is the identifier for a chunk encoding.
type Encoding uint8

// The different available chunk encodings.
const (
	EncNone Encoding = iota
	EncXOR
	EncHistogram
	EncFloatHistogram
	EncXOR2
	EncHistogramST
	EncFloatHistogramST
)

func (e Encoding) String() string {
	switch e {
	case EncNone:
		return "none"
	case EncXOR:
		return "XOR"
	case EncHistogram:
		return "histogram"
	case EncFloatHistogram:
		return "floathistogram"
	case EncXOR2:
		return "XOR2"
	case EncHistogramST:
		return "histogramST"
	case EncFloatHistogramST:
		return "floathistogramST"
	}
	return "<unknown>"
}

// IsValidEncoding returns true for supported encodings.
func IsValidEncoding(e Encoding) bool {
	return e == EncXOR || e == EncHistogram || e == EncFloatHistogram || e == EncXOR2 || e == EncHistogramST || e == EncFloatHistogramST
}

const (
	// MaxBytesPerXORChunk is the maximum size an XOR chunk can be.
	MaxBytesPerXORChunk = 1024
	// MaxBytesPerXORChunkBeforeAppend is used for cutting new XOR chunks, to prevent going over MaxBytesPerXORChunk
	// as a hard limit. We assume the next sample will be a maximally-sized sample (19 bytes).
	MaxBytesPerXORChunkBeforeAppend = MaxBytesPerXORChunk - 19
	// TargetBytesPerHistogramChunk sets a size target for each histogram chunk.
	TargetBytesPerHistogramChunk = 1024
	// MinSamplesPerHistogramChunk sets a minimum sample count for histogram chunks. This is desirable because a single
	// histogram sample can be larger than TargetBytesPerHistogramChunk but we want to avoid too-small sample count
	// chunks so we can achieve some measure of compression advantage even while dealing with really large histograms.
	// Note that this minimum sample count is not enforced across chunk range boundaries (for example, if the chunk
	// range is 100 and the first sample in the chunk range is 99, the next sample will be included in a new chunk
	// resulting in the old chunk containing only a single sample).
	MinSamplesPerHistogramChunk = 10
)

// Chunk holds a sequence of sample pairs that can be iterated over and appended to.
type Chunk interface {
	Iterable

	// Bytes returns the underlying byte slice of the chunk.
	Bytes() []byte

	// Encoding returns the encoding type of the chunk.
	// If the chunk is capable of storing ST (start timestamps), it should
	// return the appropriate encoding type (e.g., EncXOR2).
	Encoding() Encoding

	// Appender returns an appender to append samples to the chunk.
	Appender() (Appender, error)

	// NumSamples returns the number of samples in the chunk.
	NumSamples() int

	// Compact is called whenever a chunk is expected to be complete (no more
	// samples appended) and the underlying implementation can eventually
	// optimize the chunk.
	// There's no strong guarantee that no samples will be appended once
	// Compact() is called. Implementing this function is optional.
	Compact()

	// Reset resets the chunk given stream.
	Reset(stream []byte)
}

type Iterable interface {
	// The iterator passed as argument is for re-use.
	// Depending on implementation, the iterator can
	// be re-used or a new iterator can be allocated.
	Iterator(Iterator) Iterator
}

// Appender adds sample with start timestamp, timestamp, and value to a chunk.
type Appender interface {
	// Append may panic if the chunk is already at full capacity. It is the
	// responsibility of the caller to decide how to cut new chunks before that.
	Append(st, t int64, v float64)

	// AppendHistogram and AppendFloatHistogram append a histogram sample to a histogram or float histogram chunk.
	//
	// The caller may reuse the histogram and its slices after the call returns.
	// Implementations must copy any data they need to retain.
	//
	// Appending may panic if the chunk is already at full capacity. It is the
	// responsibility of the caller to decide how to cut new chunks before that.
	// Appending a histogram may require creating a completely new chunk or recoding (changing) the current chunk.
	// The Appender prev is used to determine if there is a counter reset between the previous Appender and the current Appender.
	// The Appender prev is optional and only taken into account when the first sample is being appended.
	// It is typed as the generic Appender interface so callers can pass whichever concrete appender they
	// currently hold without first type-asserting; each implementation performs the type check itself,
	// and only on the code path that actually needs the previous appender's state.
	// The bool appendOnly governs what happens when a sample cannot be appended to the current chunk. If appendOnly is true, then
	// in such case an error is returned without modifying the chunk. If appendOnly is false, then a new chunk is created or the
	// current chunk is recoded to accommodate the sample.
	// The returned Chunk c is nil if sample could be appended to the current Chunk, otherwise c is the new Chunk.
	// The returned bool isRecoded can be used to distinguish between the new Chunk c being a completely new Chunk
	// or the current Chunk recoded to a new Chunk.
	// The Appender app that can be used for the next append is always returned.
	AppendHistogram(prev Appender, st, t int64, h *histogram.Histogram, appendOnly bool) (c Chunk, isRecoded bool, app Appender, err error)
	AppendFloatHistogram(prev Appender, st, t int64, h *histogram.FloatHistogram, appendOnly bool) (c Chunk, isRecoded bool, app Appender, err error)
}

// Iterator is a simple iterator that can only get the next value.
// Iterator iterates over the samples of a time series, in timestamp-increasing order.
type Iterator interface {
	// Next advances the iterator by one and returns the type of the value
	// at the new position (or ValNone if the iterator is exhausted).
	Next() ValueType
	// Seek advances the iterator forward to the first sample with a
	// timestamp equal or greater than t. If the current sample found by a
	// previous `Next` or `Seek` operation already has this property, Seek
	// has no effect. If a sample has been found, Seek returns the type of
	// its value. Otherwise, it returns ValNone, after which the iterator is
	// exhausted.
	Seek(t int64) ValueType
	// At returns the current timestamp/value pair if the value is a float.
	// Before the iterator has advanced, the behaviour is unspecified.
	At() (int64, float64)
	// AtHistogram returns the current timestamp/value pair if the value is a
	// histogram with integer counts. Before the iterator has advanced, the behaviour
	// is unspecified.
	// The method accepts an optional Histogram object which will be
	// reused when not nil. Otherwise, a new Histogram object will be allocated.
	AtHistogram(*histogram.Histogram) (int64, *histogram.Histogram)
	// AtFloatHistogram returns the current timestamp/value pair if the
	// value is a histogram with floating-point counts. It also works if the
	// value is a histogram with integer counts, in which case a
	// FloatHistogram copy of the histogram is returned. Before the iterator
	// has advanced, the behaviour is unspecified.
	// The method accepts an optional FloatHistogram object which will be
	// reused when not nil. Otherwise, a new FloatHistogram object will be allocated.
	AtFloatHistogram(*histogram.FloatHistogram) (int64, *histogram.FloatHistogram)
	// AtT returns the current timestamp.
	// Before the iterator has advanced, the behaviour is unspecified.
	AtT() int64
	// AtST returns the current start timestamp.
	// Returns 0 if the start timestamp is not implemented or not set.
	// Before the iterator has advanced, the behaviour is unspecified.
	AtST() int64
	// Err returns the current error. It should be used only after the
	// iterator is exhausted, i.e. `Next` or `Seek` have returned ValNone.
	Err() error
}

// ValueType defines the type of a value an Iterator points to.
type ValueType uint8

// Possible values for ValueType.
const (
	ValNone           ValueType = iota // No value at the current position.
	ValFloat                           // A simple float, retrieved with At.
	ValHistogram                       // A histogram, retrieve with AtHistogram, but AtFloatHistogram works, too.
	ValFloatHistogram                  // A floating-point histogram, retrieve with AtFloatHistogram.
)

func (v ValueType) String() string {
	switch v {
	case ValNone:
		return "none"
	case ValFloat:
		return "float"
	case ValHistogram:
		return "histogram"
	case ValFloatHistogram:
		return "floathistogram"
	default:
		return "unknown"
	}
}

// ChunkEncoding returns the chunk encoding to use for new chunks of this value type.
// The useXOR2 flag selects EncXOR2 over EncXOR for ValFloat. The useHistogramST flag
// selects EncHistogramST over EncHistogram for ValHistogram and EncFloatHistogramST
// over EncFloatHistogram for ValFloatHistogram. The two flags are independent;
// callers gating purely on whether ST is present in the data should pass the same
// value for both.
func (v ValueType) ChunkEncoding(useXOR2, useHistogramST bool) Encoding {
	switch v {
	case ValFloat:
		if useXOR2 {
			return EncXOR2
		}
		return EncXOR
	case ValHistogram:
		if useHistogramST {
			return EncHistogramST
		}
		return EncHistogram
	case ValFloatHistogram:
		if useHistogramST {
			return EncFloatHistogramST
		}
		return EncFloatHistogram
	default:
		return EncNone
	}
}

// NewChunk returns a new empty chunk for the given value type.
// See ChunkEncoding for the meaning of useXOR2 and useHistogramST.
func (v ValueType) NewChunk(useXOR2, useHistogramST bool) (Chunk, error) {
	return NewEmptyChunk(v.ChunkEncoding(useXOR2, useHistogramST))
}

// CompatibleValues reports whether two encodings are mutually compatible with
// respect to sample-value encoding, meaning a chunk opened with one encoding can
// continue to receive appends even when the desired encoding changes to the other,
// without requiring a new chunk to be started.
// Data written into the existing chunk continues to use the chunk's original encoding;
// the new encoding takes effect only when a new chunk is created.
// The EncXOR family (EncXOR and EncXOR2) is mutually compatible; all other encoding
// pairs, including same-histogram-type pairs, are not compatible.
// This concerns only the sample-value encoding. Start timestamp (ST) compatibility
// is a separate concern that the caller must check itself.
func CompatibleValues(a, b Encoding) bool {
	return isFloatXOREncoding(a) && isFloatXOREncoding(b)
}

// isFloatXOREncoding reports whether the encoding e belongs to the XOR float family (EncXOR or EncXOR2).
func isFloatXOREncoding(e Encoding) bool {
	return e == EncXOR || e == EncXOR2
}

// MockSeriesIterator returns an iterator for a mock series with custom
// start timestamp, timestamps, and values.
// Start timestamps is optional, pass nil or empty slice to indicate no start
// timestamps.
func MockSeriesIterator(startTimestamps, timestamps []int64, values []float64) Iterator {
	return &mockSeriesIterator{
		startTimestamps: startTimestamps,
		timestamps:      timestamps,
		values:          values,
		currIndex:       -1,
	}
}

type mockSeriesIterator struct {
	timestamps      []int64
	startTimestamps []int64
	values          []float64
	currIndex       int
}

func (*mockSeriesIterator) Seek(int64) ValueType { return ValNone }

func (it *mockSeriesIterator) At() (int64, float64) {
	return it.timestamps[it.currIndex], it.values[it.currIndex]
}

func (*mockSeriesIterator) AtHistogram(*histogram.Histogram) (int64, *histogram.Histogram) {
	return math.MinInt64, nil
}

func (*mockSeriesIterator) AtFloatHistogram(*histogram.FloatHistogram) (int64, *histogram.FloatHistogram) {
	return math.MinInt64, nil
}

func (it *mockSeriesIterator) AtT() int64 {
	return it.timestamps[it.currIndex]
}

func (it *mockSeriesIterator) AtST() int64 {
	if len(it.startTimestamps) == 0 {
		return 0
	}
	return it.startTimestamps[it.currIndex]
}

func (it *mockSeriesIterator) Next() ValueType {
	if it.currIndex < len(it.timestamps)-1 {
		it.currIndex++
		return ValFloat
	}

	return ValNone
}
func (*mockSeriesIterator) Err() error { return nil }

// NewNopIterator returns a new chunk iterator that does not hold any data.
func NewNopIterator() Iterator {
	return nopIterator{}
}

type nopIterator struct{}

func (nopIterator) Next() ValueType      { return ValNone }
func (nopIterator) Seek(int64) ValueType { return ValNone }
func (nopIterator) At() (int64, float64) { return math.MinInt64, 0 }
func (nopIterator) AtHistogram(*histogram.Histogram) (int64, *histogram.Histogram) {
	return math.MinInt64, nil
}

func (nopIterator) AtFloatHistogram(*histogram.FloatHistogram) (int64, *histogram.FloatHistogram) {
	return math.MinInt64, nil
}
func (nopIterator) AtT() int64  { return math.MinInt64 }
func (nopIterator) AtST() int64 { return 0 }
func (nopIterator) Err() error  { return nil }

// Pool is used to create and reuse chunk references to avoid allocations.
type Pool interface {
	Put(Chunk) error
	Get(e Encoding, b []byte) (Chunk, error)
}

// pool is a memory pool of chunk objects.
type pool struct {
	xor              sync.Pool
	histogram        sync.Pool
	floatHistogram   sync.Pool
	xo2              sync.Pool
	histogramST      sync.Pool
	floatHistogramST sync.Pool
}

// NewPool returns a new pool.
func NewPool() Pool {
	return &pool{
		xor: sync.Pool{
			New: func() any {
				return &XORChunk{b: bstream{}}
			},
		},
		histogram: sync.Pool{
			New: func() any {
				return &HistogramChunk{b: bstream{}}
			},
		},
		floatHistogram: sync.Pool{
			New: func() any {
				return &FloatHistogramChunk{b: bstream{}}
			},
		},
		xo2: sync.Pool{
			New: func() any {
				return &XOR2Chunk{b: bstream{}}
			},
		},
		histogramST: sync.Pool{
			New: func() any {
				return &HistogramSTChunk{b: bstream{}}
			},
		},
		floatHistogramST: sync.Pool{
			New: func() any {
				return &FloatHistogramSTChunk{b: bstream{}}
			},
		},
	}
}

func (p *pool) Get(e Encoding, b []byte) (Chunk, error) {
	if err := checkChunkHeader(e, b); err != nil {
		return nil, err
	}
	var c Chunk
	switch e {
	case EncXOR:
		c = p.xor.Get().(*XORChunk)
	case EncHistogram:
		c = p.histogram.Get().(*HistogramChunk)
	case EncFloatHistogram:
		c = p.floatHistogram.Get().(*FloatHistogramChunk)
	case EncXOR2:
		c = p.xo2.Get().(*XOR2Chunk)
	case EncHistogramST:
		c = p.histogramST.Get().(*HistogramSTChunk)
	case EncFloatHistogramST:
		c = p.floatHistogramST.Get().(*FloatHistogramSTChunk)
	default:
		return nil, fmt.Errorf("invalid chunk encoding %q", e)
	}

	c.Reset(b)
	return c, nil
}

func (p *pool) Put(c Chunk) error {
	var sp *sync.Pool
	var ok bool
	switch c.Encoding() {
	case EncXOR:
		_, ok = c.(*XORChunk)
		sp = &p.xor
	case EncHistogram:
		_, ok = c.(*HistogramChunk)
		sp = &p.histogram
	case EncFloatHistogram:
		_, ok = c.(*FloatHistogramChunk)
		sp = &p.floatHistogram
	case EncXOR2:
		_, ok = c.(*XOR2Chunk)
		sp = &p.xo2
	case EncHistogramST:
		_, ok = c.(*HistogramSTChunk)
		sp = &p.histogramST
	case EncFloatHistogramST:
		_, ok = c.(*FloatHistogramSTChunk)
		sp = &p.floatHistogramST
	default:
		return fmt.Errorf("invalid chunk encoding %q", c.Encoding())
	}
	if !ok {
		// This may happen often with wrapped chunks. Nothing we can really do about
		// it but returning an error would cause a lot of allocations again. Thus,
		// we just skip it.
		return nil
	}

	c.Reset(nil)
	sp.Put(c)
	return nil
}

// checkChunkHeader returns an error when d is too short to hold the fixed-size
// header that a chunk of encoding e starts with. The iterators read that header
// without bounds checks, so shorter data must not reach them. An unknown
// encoding is left for the caller to reject.
func checkChunkHeader(e Encoding, d []byte) error {
	var n int
	switch e {
	case EncXOR:
		n = chunkHeaderSize
	case EncXOR2:
		n = chunkHeaderSize + chunkSTHeaderSize
	case EncHistogram, EncFloatHistogram, EncHistogramST, EncFloatHistogramST:
		n = histogramHeaderSize
	default:
		return nil
	}
	if len(d) < n {
		return fmt.Errorf("%q chunk of %d bytes is shorter than its %d byte header", e, len(d), n)
	}
	return nil
}

// FromData returns a chunk from a byte slice of chunk data.
// This is there so that users of the library can easily create chunks from
// bytes.
func FromData(e Encoding, d []byte) (Chunk, error) {
	if err := checkChunkHeader(e, d); err != nil {
		return nil, err
	}
	switch e {
	case EncXOR:
		return &XORChunk{b: bstream{count: 0, stream: d}}, nil
	case EncHistogram:
		return &HistogramChunk{b: bstream{count: 0, stream: d}}, nil
	case EncFloatHistogram:
		return &FloatHistogramChunk{b: bstream{count: 0, stream: d}}, nil
	case EncXOR2:
		return &XOR2Chunk{b: bstream{count: 0, stream: d}}, nil
	case EncHistogramST:
		return &HistogramSTChunk{b: bstream{count: 0, stream: d}}, nil
	case EncFloatHistogramST:
		return &FloatHistogramSTChunk{b: bstream{count: 0, stream: d}}, nil
	}
	return nil, fmt.Errorf("invalid chunk encoding %q", e)
}

// NewEmptyChunk returns an empty chunk for the given encoding.
func NewEmptyChunk(e Encoding) (Chunk, error) {
	switch e {
	case EncXOR:
		return NewXORChunk(), nil
	case EncHistogram:
		return NewHistogramChunk(), nil
	case EncFloatHistogram:
		return NewFloatHistogramChunk(), nil
	case EncXOR2:
		return NewXOR2Chunk(), nil
	case EncHistogramST:
		return NewHistogramSTChunk(), nil
	case EncFloatHistogramST:
		return NewFloatHistogramSTChunk(), nil
	}
	return nil, fmt.Errorf("invalid chunk encoding %q", e)
}
