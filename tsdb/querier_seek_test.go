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
	"errors"
	"fmt"
	"math"
	"math/rand"
	"testing"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/tombstones"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
)

type countingChunkReader struct {
	ChunkReader
	calls int
}

func (c *countingChunkReader) ChunkOrIterable(meta chunks.Meta) (chunkenc.Chunk, chunkenc.Iterable, error) {
	c.calls++
	return c.ChunkReader.ChunkOrIterable(meta)
}

type failingChunkReader struct {
	ChunkReader
	failRef chunks.ChunkRef
	err     error
}

func (f *failingChunkReader) ChunkOrIterable(meta chunks.Meta) (chunkenc.Chunk, chunkenc.Iterable, error) {
	if meta.Ref == f.failRef {
		return nil, nil, f.err
	}
	return f.ChunkReader.ChunkOrIterable(meta)
}

// referenceSeek replicates the original linear-scan Seek behavior on a
// populateWithDelSeriesIterator for differential testing.
func referenceSeek(p *populateWithDelSeriesIterator, t int64) chunkenc.ValueType {
	if p.curr != nil {
		if valueType := p.curr.Seek(t); valueType != chunkenc.ValNone {
			return valueType
		}
	}
	for p.Next() != chunkenc.ValNone {
		if valueType := p.curr.Seek(t); valueType != chunkenc.ValNone {
			return valueType
		}
	}
	return chunkenc.ValNone
}

func makeFloatChunkSamples(numChunks, samplesPerChunk int, stepMs int64) [][]chunks.Sample {
	res := make([][]chunks.Sample, numChunks)
	for c := range numChunks {
		s := make([]chunks.Sample, samplesPerChunk)
		base := int64(c*samplesPerChunk) * stepMs
		for j := range samplesPerChunk {
			ts := base + int64(j)*stepMs
			s[j] = sample{t: ts, f: float64(c*samplesPerChunk + j)}
		}
		res[c] = s
	}
	return res
}

func TestPopulateWithDelSeriesIterator_SeekSkipsChunks(t *testing.T) {
	const samplesPerChunk = 120
	const stepMs = 15_000

	for _, numChunks := range []int{1, 10, 100, 1000} {
		t.Run(fmt.Sprintf("chunks=%d", numChunks), func(t *testing.T) {
			chunkSamples := makeFloatChunkSamples(numChunks, samplesPerChunk, stepMs)
			f, chkMetas := createFakeReaderAndNotPopulatedChunks(chunkSamples...)

			lastChunk := chkMetas[numChunks-1]
			lastMid := lastChunk.MinTime + (samplesPerChunk/2)*stepMs
			expectedIdx := (numChunks-1)*samplesPerChunk + samplesPerChunk/2

			t.Run("before first Next", func(t *testing.T) {
				cr := &countingChunkReader{ChunkReader: f}
				it := &populateWithDelSeriesIterator{}
				it.reset(ulid.ULID{}, cr, chkMetas, nil)

				require.Equal(t, chunkenc.ValFloat, it.Seek(lastMid))
				ts, v := it.At()
				require.Equal(t, lastMid, ts)
				require.Equal(t, float64(expectedIdx), v)
				require.NoError(t, it.Err())
				require.Equal(t, 1, cr.calls, "should load only the target chunk")
			})

			t.Run("mid-iteration", func(t *testing.T) {
				cr := &countingChunkReader{ChunkReader: f}
				it := &populateWithDelSeriesIterator{}
				it.reset(ulid.ULID{}, cr, chkMetas, nil)

				require.Equal(t, chunkenc.ValFloat, it.Next())
				ts, v := it.At()
				require.Equal(t, int64(0), ts)
				require.Equal(t, 0.0, v)

				require.Equal(t, chunkenc.ValFloat, it.Seek(lastMid))
				ts, v = it.At()
				require.Equal(t, lastMid, ts)
				require.Equal(t, float64(expectedIdx), v)
				require.NoError(t, it.Err())
				if numChunks == 1 {
					require.Equal(t, 1, cr.calls)
				} else {
					require.Equal(t, 2, cr.calls, "should load only first and target chunks")
				}
			})

			t.Run("past end", func(t *testing.T) {
				cr := &countingChunkReader{ChunkReader: f}
				it := &populateWithDelSeriesIterator{}
				it.reset(ulid.ULID{}, cr, chkMetas, nil)

				require.Equal(t, chunkenc.ValNone, it.Seek(lastChunk.MaxTime+1))
				require.Equal(t, chunkenc.ValNone, it.Next())
				require.NoError(t, it.Err())
				require.Equal(t, 1, cr.calls, "should skip all intermediate chunks")
			})
		})
	}
}

func TestPopulateWithDelSeriesIterator_SeekBoundariesAndEdgeCases(t *testing.T) {
	// 5 chunks: [100..190], [200..290], [300..390], [400..490], [500..590] (10 samples each, step 10).
	chunkSamples := make([][]chunks.Sample, 5)
	for c := range 5 {
		s := make([]chunks.Sample, 10)
		base := int64((c + 1) * 100)
		for j := range 10 {
			ts := base + int64(j*10)
			s[j] = sample{t: ts, f: float64(ts)}
		}
		chunkSamples[c] = s
	}
	f, chkMetas := createFakeReaderAndNotPopulatedChunks(chunkSamples...)

	t.Run("seek before mint", func(t *testing.T) {
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, f, chkMetas, nil)
		require.Equal(t, chunkenc.ValFloat, it.Seek(math.MinInt64))
		ts, v := it.At()
		require.Equal(t, int64(100), ts)
		require.Equal(t, 100.0, v)
	})

	t.Run("seek exact MaxTime and MaxTime+1", func(t *testing.T) {
		cr := &countingChunkReader{ChunkReader: f}
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, cr, chkMetas, nil)

		// Seek to exact MaxTime of chunk 2 (390).
		require.Equal(t, chunkenc.ValFloat, it.Seek(chkMetas[2].MaxTime))
		ts, _ := it.At()
		require.Equal(t, int64(390), ts)
		require.Equal(t, 1, cr.calls)

		// Seek to MaxTime + 1 of chunk 2 (391) -> should land on chunk 3 start (400).
		require.Equal(t, chunkenc.ValFloat, it.Seek(chkMetas[2].MaxTime+1))
		ts, _ = it.At()
		require.Equal(t, int64(400), ts)
		require.Equal(t, 2, cr.calls)

		// Repeated seek to same or earlier timestamp must be a no-op.
		require.Equal(t, chunkenc.ValFloat, it.Seek(400))
		require.Equal(t, int64(400), it.AtT())
		require.Equal(t, chunkenc.ValFloat, it.Seek(150))
		require.Equal(t, int64(400), it.AtT())
		require.Equal(t, 2, cr.calls)

		// Seek to MaxTime + 1 of chunk 3 (491) -> chunk 4 start (500).
		require.Equal(t, chunkenc.ValFloat, it.Seek(chkMetas[3].MaxTime+1))
		require.Equal(t, int64(500), it.AtT())
		require.Equal(t, 3, cr.calls)
	})

	t.Run("seek with tombstones covering target chunk", func(t *testing.T) {
		// Delete all of chunk 2 ([300..390]) and first half of chunk 3 ([400..440]).
		intervals := tombstones.Intervals{
			{Mint: 300, Maxt: 440},
		}
		cr := &countingChunkReader{ChunkReader: f}
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, cr, chkMetas, intervals)

		require.Equal(t, chunkenc.ValFloat, it.Seek(320))
		ts, v := it.At()
		require.Equal(t, int64(450), ts)
		require.Equal(t, 450.0, v)
		require.NoError(t, it.Err())
		// Chunks 0 and 1 skipped; chunk 2 loaded (all deleted) then chunk 3 loaded.
		require.Equal(t, 2, cr.calls)
	})

	t.Run("seek with trim intervals beyond maxt", func(t *testing.T) {
		intervals := tombstones.Intervals{
			{Mint: math.MinInt64, Maxt: 149},
			{Mint: 451, Maxt: math.MaxInt64},
		}
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, f, chkMetas, intervals)

		require.Equal(t, chunkenc.ValFloat, it.Seek(100))
		require.Equal(t, int64(150), it.AtT())

		require.Equal(t, chunkenc.ValNone, it.Seek(460))
		require.NoError(t, it.Err())
	})

	t.Run("seek with reader error on target chunk", func(t *testing.T) {
		boom := errors.New("corrupt chunk")
		fr := &failingChunkReader{ChunkReader: f, failRef: chkMetas[3].Ref, err: boom}
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, fr, chkMetas, nil)

		require.Equal(t, chunkenc.ValFloat, it.Seek(120))
		require.Equal(t, int64(120), it.AtT())

		require.Equal(t, chunkenc.ValNone, it.Seek(410))
		require.ErrorIs(t, it.Err(), boom)

		// Subsequent seeks after error must keep returning ValNone and preserve Err.
		require.Equal(t, chunkenc.ValNone, it.Seek(100))
		require.ErrorIs(t, it.Err(), boom)
	})

	t.Run("seek with open head chunk MaxInt64", func(t *testing.T) {
		metasWithOpenHead := append([]chunks.Meta(nil), chkMetas...)
		metasWithOpenHead[len(metasWithOpenHead)-1].MaxTime = math.MaxInt64

		cr := &countingChunkReader{ChunkReader: f}
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, cr, metasWithOpenHead, nil)

		require.Equal(t, chunkenc.ValFloat, it.Seek(550))
		require.Equal(t, int64(550), it.AtT())
		require.Equal(t, 1, cr.calls)

		require.Equal(t, chunkenc.ValNone, it.Seek(math.MaxInt64))
		require.NoError(t, it.Err())
	})

	t.Run("seek with overlapping chunks non-monotonic MaxTime", func(t *testing.T) {
		overlapping := [][]chunks.Sample{
			{sample{t: 10, f: 10}, sample{t: 80, f: 80}, sample{t: 100, f: 100}},
			{sample{t: 20, f: 20}, sample{t: 50, f: 50}},
			{sample{t: 60, f: 60}, sample{t: 200, f: 200}},
		}
		of, oMetas := createFakeReaderAndNotPopulatedChunks(overlapping...)
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, of, oMetas, nil)

		// Must NOT skip chunk 0 ([10, 100]) even though chunk 1 has MaxTime=50 < 80.
		require.Equal(t, chunkenc.ValFloat, it.Seek(80))
		require.Equal(t, int64(80), it.AtT())
		require.Equal(t, chunkenc.ValFloat, it.Next())
		require.Equal(t, int64(100), it.AtT())
		// Now seeking to 150 must skip chunk 1 ([20, 50]) and land on chunk 2 (200).
		require.Equal(t, chunkenc.ValFloat, it.Seek(150))
		require.Equal(t, int64(200), it.AtT())
	})

	t.Run("seek with empty metas", func(t *testing.T) {
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, f, nil, nil)
		require.Equal(t, chunkenc.ValNone, it.Seek(0))
		require.Equal(t, chunkenc.ValNone, it.Next())
		require.NoError(t, it.Err())
	})
}

func TestPopulateWithDelSeriesIterator_SeekMixedAndHistograms(t *testing.T) {
	chunkSamples := [][]chunks.Sample{
		{
			sample{st: 1, t: 10, f: 1.5},
			sample{st: 2, t: 20, f: 2.5},
		},
		{
			sample{t: 30, h: tsdbutil.GenerateTestHistogram(3)},
			sample{t: 40, h: tsdbutil.GenerateTestHistogram(4)},
		},
		{
			sample{t: 50, fh: tsdbutil.GenerateTestFloatHistogram(5)},
			sample{t: 60, fh: tsdbutil.GenerateTestFloatHistogram(6)},
		},
		{
			sample{st: 7, t: 70, f: 7.5},
			sample{st: 8, t: 80, f: 8.5},
		},
	}

	f, chkMetas := createFakeReaderAndNotPopulatedChunks(chunkSamples...)

	t.Run("skip float to histogram", func(t *testing.T) {
		cr := &countingChunkReader{ChunkReader: f}
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, cr, chkMetas, nil)

		require.Equal(t, chunkenc.ValHistogram, it.Seek(35))
		ts, h := it.AtHistogram(nil)
		require.Equal(t, int64(40), ts)
		h.CounterResetHint = histogram.UnknownCounterReset
		require.Equal(t, tsdbutil.GenerateTestHistogram(4), h)
		require.Equal(t, 1, cr.calls)
	})

	t.Run("skip to float histogram then to float with ST", func(t *testing.T) {
		cr := &countingChunkReader{ChunkReader: f}
		it := &populateWithDelSeriesIterator{}
		it.reset(ulid.ULID{}, cr, chkMetas, nil)

		require.Equal(t, chunkenc.ValFloatHistogram, it.Seek(55))
		ts, fh := it.AtFloatHistogram(nil)
		require.Equal(t, int64(60), ts)
		fh.CounterResetHint = histogram.UnknownCounterReset
		require.Equal(t, tsdbutil.GenerateTestFloatHistogram(6), fh)
		require.Equal(t, 1, cr.calls)

		require.Equal(t, chunkenc.ValFloat, it.Seek(75))
		ts, v := it.At()
		require.Equal(t, int64(80), ts)
		require.Equal(t, 8.5, v)
		require.Equal(t, int64(8), it.AtST())
		require.Equal(t, 2, cr.calls)
	})
}

func TestPopulateWithDelSeriesIterator_SeekDifferential(t *testing.T) {
	rng := rand.New(rand.NewSource(42))

	for trial := range 50 {
		numChunks := 1 + rng.Intn(25)
		chunkSamples := make([][]chunks.Sample, numChunks)
		ts := int64(rng.Intn(50)) - 25
		for c := range numChunks {
			n := rng.Intn(12) // Includes occasional empty chunks.
			s := make([]chunks.Sample, n)
			for j := range n {
				ts += int64(1 + rng.Intn(10))
				s[j] = sample{t: ts, f: float64(ts) * 0.5}
			}
			chunkSamples[c] = s
			ts += int64(rng.Intn(20))
		}
		maxTs := ts

		var intervals tombstones.Intervals
		numDels := rng.Intn(6)
		for range numDels {
			a := int64(rng.Intn(int(maxTs)+50)) - 25
			b := a + int64(rng.Intn(40))
			intervals = intervals.Add(tombstones.Interval{Mint: a, Maxt: b})
		}

		useIterables := trial%2 == 1
		var f *fakeChunksReader
		var chkMetas []chunks.Meta
		if useIterables {
			f, chkMetas = createFakeReaderAndIterables(chunkSamples...)
		} else {
			f, chkMetas = createFakeReaderAndNotPopulatedChunks(chunkSamples...)
		}

		// Run a randomized sequence of Next and Seek operations (including backward/repeated seeks
		// and past-end seeks) on both iterators and verify identical results at every step.
		gotIt := &populateWithDelSeriesIterator{}
		gotIt.reset(ulid.ULID{}, f, chkMetas, intervals)

		refIt := &populateWithDelSeriesIterator{}
		refIt.reset(ulid.ULID{}, f, chkMetas, intervals)

		curSeek := int64(-30)
		for step := range 40 {
			op := rng.Intn(4)
			var gotVT, refVT chunkenc.ValueType
			switch op {
			case 0:
				gotVT = gotIt.Next()
				refVT = refIt.Next()
			case 1:
				// Forward seek.
				curSeek += int64(rng.Intn(40))
				gotVT = gotIt.Seek(curSeek)
				refVT = referenceSeek(refIt, curSeek)
			case 2:
				// Repeated or slightly backward seek.
				target := curSeek - int64(rng.Intn(15))
				gotVT = gotIt.Seek(target)
				refVT = referenceSeek(refIt, target)
			case 3:
				// Arbitrary seek across full range including past end.
				target := int64(rng.Intn(int(maxTs)+80)) - 30
				gotVT = gotIt.Seek(target)
				refVT = referenceSeek(refIt, target)
			}

			require.Equal(t, refVT, gotVT, "trial=%d step=%d op=%d", trial, step, op)
			if refVT != chunkenc.ValNone {
				refT, refV := refIt.At()
				gotT, gotV := gotIt.At()
				require.Equal(t, refT, gotT, "trial=%d step=%d", trial, step)
				require.Equal(t, refV, gotV, "trial=%d step=%d", trial, step)
			}
			require.Equal(t, refIt.Err(), gotIt.Err(), "trial=%d step=%d", trial, step)
		}
	}
}

func BenchmarkPopulateWithDelSeriesIteratorSeek(b *testing.B) {
	const samplesPerChunk = 120
	const stepMs = 15_000

	for _, numChunks := range []int{10, 100, 1000} {
		chunkSamples := makeFloatChunkSamples(numChunks, samplesPerChunk, stepMs)
		f, chkMetas := createFakeReaderAndNotPopulatedChunks(chunkSamples...)
		lastChunkMid := chkMetas[numChunks-1].MinTime + (samplesPerChunk/2)*stepMs
		pastEnd := chkMetas[numChunks-1].MaxTime + stepMs

		b.Run(fmt.Sprintf("chunks=%d/SeekToLast", numChunks), func(b *testing.B) {
			it := &populateWithDelSeriesIterator{}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				it.reset(ulid.ULID{}, f, chkMetas, nil)
				if it.Seek(lastChunkMid) != chunkenc.ValFloat {
					b.Fatal("expected ValFloat")
				}
			}
		})

		b.Run(fmt.Sprintf("chunks=%d/MidToLast", numChunks), func(b *testing.B) {
			it := &populateWithDelSeriesIterator{}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				it.reset(ulid.ULID{}, f, chkMetas, nil)
				if it.Next() != chunkenc.ValFloat {
					b.Fatal("expected ValFloat")
				}
				if it.Seek(lastChunkMid) != chunkenc.ValFloat {
					b.Fatal("expected ValFloat")
				}
			}
		})

		b.Run(fmt.Sprintf("chunks=%d/SeekPastEnd", numChunks), func(b *testing.B) {
			it := &populateWithDelSeriesIterator{}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				it.reset(ulid.ULID{}, f, chkMetas, nil)
				if it.Seek(pastEnd) != chunkenc.ValNone {
					b.Fatal("expected ValNone")
				}
			}
		})
	}
}
