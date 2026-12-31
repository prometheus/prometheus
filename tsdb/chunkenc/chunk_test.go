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
	"errors"
	"math"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/value"
)

type triple struct {
	st, t int64
	v     float64
}

func TestChunk(t *testing.T) {
	testcases := []struct {
		encoding   Encoding
		supportsST bool
		factory    func() Chunk
	}{
		{encoding: EncXOR, supportsST: false, factory: func() Chunk { return NewXORChunk() }},
		{encoding: EncXOR2, supportsST: true, factory: func() Chunk { return NewXOR2Chunk() }},
	}
	for _, tc := range testcases {
		t.Run(tc.encoding.String(), func(t *testing.T) {
			for range make([]struct{}, 1) {
				c := tc.factory()
				testChunk(t, c, tc.supportsST)
			}
		})
	}
}

func testChunk(t *testing.T, c Chunk, supportsST bool) {
	app, err := c.Appender()
	require.NoError(t, err)

	var exp []triple
	var (
		ts = int64(1234123324)
		v  = 1243535.123
	)
	for i := range 300 {
		ts += int64(rand.Intn(10000) + 1)
		if i%2 == 0 {
			v += float64(rand.Intn(1000000))
		} else {
			v -= float64(rand.Intn(1000000))
		}

		// Start with a new appender every 10th sample. This emulates starting
		// appending to a partially filled chunk.
		if i%10 == 0 {
			app, err = c.Appender()
			require.NoError(t, err)
		}

		app.Append(ts-100, ts, v)
		expST := int64(0)
		if supportsST {
			expST = ts - 100
		}
		exp = append(exp, triple{st: expST, t: ts, v: v})
	}

	// 1. Expand iterator in simple case.
	it1 := c.Iterator(nil)
	var res1 []triple
	for it1.Next() == ValFloat {
		ts, v := it1.At()
		res1 = append(res1, triple{st: it1.AtST(), t: ts, v: v})
	}
	require.NoError(t, it1.Err())
	require.Equal(t, exp, res1)

	// 2. Expand second iterator while reusing first one.
	it2 := c.Iterator(it1)
	var res2 []triple
	for it2.Next() == ValFloat {
		ts, v := it2.At()
		res2 = append(res2, triple{st: it2.AtST(), t: ts, v: v})
	}
	require.NoError(t, it2.Err())
	require.Equal(t, exp, res2)

	// 3. Test iterator Seek.
	mid := len(exp) / 2

	it3 := c.Iterator(nil)
	var res3 []triple
	require.Equal(t, ValFloat, it3.Seek(exp[mid].t))
	// Below ones should not matter.
	require.Equal(t, ValFloat, it3.Seek(exp[mid].t))
	require.Equal(t, ValFloat, it3.Seek(exp[mid].t))
	ts, v = it3.At()
	res3 = append(res3, triple{st: it3.AtST(), t: ts, v: v})

	lastTs := ts
	for it3.Next() == ValFloat {
		ts, v := it3.At()
		lastTs = ts
		res3 = append(res3, triple{st: it3.AtST(), t: ts, v: v})
	}
	// Seeking to last timestamp should work and it is a no-op.
	require.Equal(t, ValFloat, it3.Seek(lastTs))
	require.NoError(t, it3.Err())
	require.Equal(t, exp[mid:], res3)
	require.Equal(t, ValNone, it3.Seek(exp[len(exp)-1].t+1))
}

func TestPool(t *testing.T) {
	p := NewPool()
	for _, tc := range []struct {
		name     string
		encoding Encoding
		expErr   error
	}{
		{
			name:     "xor",
			encoding: EncXOR,
		},
		{
			name:     "histogram",
			encoding: EncHistogram,
		},
		{
			name:     "float histogram",
			encoding: EncFloatHistogram,
		},
		{
			name:     "xor opt st",
			encoding: EncXOR2,
		},
		{
			name:     "histogram st",
			encoding: EncHistogramST,
		},
		{
			name:     "float histogram st",
			encoding: EncFloatHistogramST,
		},
		{
			name:     "invalid encoding",
			encoding: EncNone,
			expErr:   errors.New(`invalid chunk encoding "none"`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := p.Get(tc.encoding, []byte("test"))
			if tc.expErr != nil {
				require.EqualError(t, err, tc.expErr.Error())
				return
			}

			require.NoError(t, err)

			var b *bstream
			switch tc.encoding {
			case EncHistogram:
				b = &c.(*HistogramChunk).b
			case EncFloatHistogram:
				b = &c.(*FloatHistogramChunk).b
			case EncXOR2:
				b = &c.(*XOR2Chunk).b
			case EncHistogramST:
				b = &c.(*HistogramSTChunk).b
			case EncFloatHistogramST:
				b = &c.(*FloatHistogramSTChunk).b
			default:
				b = &c.(*XORChunk).b
			}

			require.Equal(t, &bstream{
				stream: []byte("test"),
				count:  0,
			}, b)

			b.count = 1
			require.NoError(t, p.Put(c))
			require.Equal(t, &bstream{
				stream: nil,
				count:  0,
			}, b)
		})
	}

	t.Run("put bad chunk wrapper", func(t *testing.T) {
		// When a wrapping chunk poses as an encoding it can't be converted to, Put should skip it.
		c := fakeChunk{
			encoding: EncXOR,
			t:        t,
		}
		require.NoError(t, p.Put(c))
	})
	t.Run("put invalid encoding", func(t *testing.T) {
		c := fakeChunk{
			encoding: EncNone,
			t:        t,
		}
		require.EqualError(t, p.Put(c), `invalid chunk encoding "none"`)
	})
}

type fakeChunk struct {
	Chunk

	encoding Encoding
	t        *testing.T
}

func (c fakeChunk) Encoding() Encoding {
	return c.encoding
}

func (c fakeChunk) Reset([]byte) {
	c.t.Fatal("Reset should not be called")
}

func testChunkOverFlowPanics(t *testing.T, e Encoding, vt ValueType) {
	chunk, err := NewEmptyChunk(e)
	require.NoError(t, err)
	app, err := chunk.Appender()
	require.NoError(t, err)

	require.PanicsWithValue(t, "chunk capacity exceeded", func() {
		for i := range int64(1000000) {
			switch vt {
			case ValFloat:
				app.Append(0, i, float64(i))
			case ValHistogram:
				app.AppendHistogram(nil, 0, i, &histogram.Histogram{Count: uint64(i), ZeroThreshold: 1e-128, ZeroCount: uint64(i)}, true)
			case ValFloatHistogram:
				app.AppendFloatHistogram(nil, 0, i, &histogram.FloatHistogram{Count: float64(i), ZeroThreshold: 1e-128, ZeroCount: float64(i)}, true)
			}
		}
	})
}

func TestCompatibleValues(t *testing.T) {
	// CompatibleValues is about whether a chunk can continue to receive appends for a
	// different encoding without being cut. Only the XOR float family (EncXOR and
	// EncXOR2) is mutually compatible. All other pairs — including same-type
	// histogram pairs — return false because histogram encodings are not part of the
	// XOR family and no cross-family compatibility is defined.
	cases := []struct {
		a, b Encoding
		want bool
	}{
		{EncXOR, EncXOR, true},
		{EncXOR2, EncXOR2, true},
		{EncXOR, EncXOR2, true},
		{EncXOR2, EncXOR, true},
		{EncHistogram, EncHistogram, false},
		{EncHistogram, EncFloatHistogram, false},
		{EncFloatHistogram, EncHistogram, false},
		{EncFloatHistogram, EncFloatHistogram, false},
		{EncXOR, EncHistogram, false},
		{EncXOR2, EncHistogram, false},
		{EncXOR, EncFloatHistogram, false},
		{EncXOR2, EncFloatHistogram, false},
		{EncHistogram, EncXOR, false},
		{EncHistogram, EncXOR2, false},
		{EncFloatHistogram, EncXOR, false},
		{EncFloatHistogram, EncXOR2, false},
		{EncNone, EncXOR, false},
		{EncNone, EncXOR2, false},
		{EncXOR, EncNone, false},
		{EncXOR2, EncNone, false},
		{EncNone, EncNone, false},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, CompatibleValues(tc.a, tc.b), "CompatibleValues(%v, %v)", tc.a, tc.b)
	}
}

func TestChunkAppenderAfterReload(t *testing.T) {
	for _, enc := range []Encoding{EncXOR, EncXOR2, EncHistogram, EncFloatHistogram, EncHistogramST, EncFloatHistogramST} {
		t.Run(enc.String(), func(t *testing.T) {
			c, err := NewEmptyChunk(enc)
			require.NoError(t, err)
			app, err := c.Appender()
			require.NoError(t, err)
			appendSample := func(ts int64) {
				switch enc {
				case EncHistogram, EncHistogramST:
					_, _, app, err = app.AppendHistogram(nil, 0, ts, &histogram.Histogram{}, false)
				case EncFloatHistogram, EncFloatHistogramST:
					_, _, app, err = app.AppendFloatHistogram(nil, 0, ts, &histogram.FloatHistogram{}, false)
				default:
					app.Append(0, ts, 1)
				}
				require.NoError(t, err)
			}
			appendSample(10)
			appendSample(11)
			c, err = FromData(enc, append([]byte(nil), c.Bytes()...))
			require.NoError(t, err)
			app, err = c.Appender()
			require.NoError(t, err)
			appendSample(13)
			it := c.Iterator(nil)
			for _, ts := range []int64{10, 11, 13} {
				require.NotEqual(t, ValNone, it.Next())
				require.Equal(t, ts, it.AtT())
			}
			require.Equal(t, ValNone, it.Next())
			require.NoError(t, it.Err())
		})
	}
}

func TestAppenderLastValue(t *testing.T) {
	staleNaN := math.Float64frombits(value.StaleNaN)
	// The float sequence covers changed and unchanged values around stale
	// markers, including repeating the last non-stale value after a stale
	// marker, which XOR2 encodes as unchanged relative to its baseline.
	floats := []float64{1, 1, staleNaN, staleNaN, 1, 2, staleNaN, 2, 3}
	// The histogram sequence covers a layout change that recodes the chunk, a
	// stale marker with buckets and a non-stale sample after it, which cuts a
	// new chunk.
	histograms := []*histogram.Histogram{
		{Count: 2, Sum: 1, PositiveSpans: []histogram.Span{{Offset: 0, Length: 1}}, PositiveBuckets: []int64{2}},
		{Count: 2, Sum: 1, PositiveSpans: []histogram.Span{{Offset: 0, Length: 1}}, PositiveBuckets: []int64{2}},
		{Count: 5, Sum: 3, PositiveSpans: []histogram.Span{{Offset: 0, Length: 2}}, PositiveBuckets: []int64{3, -1}},
		{Count: 5, Sum: staleNaN, PositiveSpans: []histogram.Span{{Offset: 0, Length: 2}}, PositiveBuckets: []int64{3, -1}},
		{Count: 6, Sum: 4, PositiveSpans: []histogram.Span{{Offset: 0, Length: 2}}, PositiveBuckets: []int64{3, 0}},
	}
	// Index of the sample in histograms that recodes the chunk.
	const recodeIdx = 2
	stFuncs := map[string]func(ts int64) int64{
		"no ST":       func(int64) int64 { return 0 },
		"constant ST": func(int64) int64 { return 1 },
		"changing ST": func(ts int64) int64 { return ts - 1 },
	}
	// Irregular steps exercise both the zero and the non-zero delta-of-delta paths.
	steps := []int64{10, 10, 10, 13, 13, 7, 10, 10, 10}

	for _, enc := range []Encoding{EncXOR, EncXOR2, EncHistogram, EncFloatHistogram, EncHistogramST, EncFloatHistogramST} {
		for stName, stFunc := range stFuncs {
			t.Run(enc.String()+"/"+stName, func(t *testing.T) {
				c, err := NewEmptyChunk(enc)
				require.NoError(t, err)
				app, err := c.Appender()
				require.NoError(t, err)

				v, h, fh := app.LastValue()
				require.Zero(t, v)
				require.Nil(t, h)
				require.Nil(t, fh)

				ts := int64(0)
				switch enc {
				case EncXOR, EncXOR2:
					for i, f := range floats {
						ts += steps[i]
						app.Append(stFunc(ts), ts, f)
						v, h, fh = app.LastValue()
						require.Equal(t, math.Float64bits(f), math.Float64bits(v), "sample %d", i)
						require.Nil(t, h)
						require.Nil(t, fh)

						// An appender obtained from the chunk restores the last float value.
						reloaded, err := c.Appender()
						require.NoError(t, err)
						v, _, _ = reloaded.LastValue()
						require.Equal(t, math.Float64bits(f), math.Float64bits(v), "reloaded sample %d", i)
					}
				case EncHistogram, EncHistogramST:
					for i, orig := range histograms {
						ts += steps[i]
						in := orig.Copy()
						var (
							newChunk Chunk
							recoded  bool
						)
						newChunk, recoded, app, err = app.AppendHistogram(nil, stFunc(ts), ts, in, false)
						require.NoError(t, err)
						require.Equal(t, i == recodeIdx, recoded, "sample %d", i)
						if newChunk != nil {
							c = newChunk
						}
						v, h, fh = app.LastValue()
						require.Zero(t, v)
						require.Same(t, in, h, "sample %d", i)
						require.Nil(t, fh)
					}
					reloaded, err := c.Appender()
					require.NoError(t, err)
					_, h, _ = reloaded.LastValue()
					require.Nil(t, h)
					last := histograms[len(histograms)-1]
					reloaded.(interface{ SetLastHistogram(*histogram.Histogram) }).SetLastHistogram(last)
					_, h, _ = reloaded.LastValue()
					require.Same(t, last, h)
				case EncFloatHistogram, EncFloatHistogramST:
					for i, orig := range histograms {
						ts += steps[i]
						in := orig.ToFloat(nil)
						var (
							newChunk Chunk
							recoded  bool
						)
						newChunk, recoded, app, err = app.AppendFloatHistogram(nil, stFunc(ts), ts, in, false)
						require.NoError(t, err)
						require.Equal(t, i == recodeIdx, recoded, "sample %d", i)
						if newChunk != nil {
							c = newChunk
						}
						v, h, fh = app.LastValue()
						require.Zero(t, v)
						require.Nil(t, h)
						require.Same(t, in, fh, "sample %d", i)
					}
					reloaded, err := c.Appender()
					require.NoError(t, err)
					_, _, fh = reloaded.LastValue()
					require.Nil(t, fh)
					last := histograms[len(histograms)-1].ToFloat(nil)
					reloaded.(interface {
						SetLastFloatHistogram(*histogram.FloatHistogram)
					}).SetLastFloatHistogram(last)
					_, _, fh = reloaded.LastValue()
					require.Same(t, last, fh)
				}
			})
		}
	}
}
