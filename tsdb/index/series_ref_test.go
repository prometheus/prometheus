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

package index

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
)

func TestSeriesRefForOffset(t *testing.T) {
	const last = uint64(math.MaxUint32) * seriesByteAlign
	ref, err := seriesRefForOffset(last)
	require.NoError(t, err)
	require.Equal(t, uint32(math.MaxUint32), ref)

	_, err = seriesRefForOffset(last + seriesByteAlign)
	require.ErrorIs(t, err, ErrIndexExceeds64GiB)
	require.ErrorContains(t, err, "exceeds maximum representable offset")
	_, err = seriesRefForOffset(last - 1)
	require.ErrorContains(t, err, "not 16-byte aligned")
}

func TestWriter_WritePostings_V2FileLimit(t *testing.T) {
	dir := t.TempDir()
	f, err := NewFileWriter(filepath.Join(dir, "index"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	postings, err := NewFileWriter(filepath.Join(dir, "postings"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, postings.Close()) })
	require.NoError(t, postings.Write(make([]byte, 8)))

	// Only four bytes remain. Both the direct temporary-file copy and a
	// multi-slice Write must enforce the limit atomically before writing.
	const remainingPos = uint64(math.MaxUint32)*seriesByteAlign - 4
	f.pos = remainingPos
	w := &Writer{f: f, fP: postings}
	require.ErrorIs(t, w.writePostings(), ErrIndexExceeds64GiB)
	require.ErrorIs(t, f.Write(make([]byte, 2), make([]byte, 3)), ErrIndexExceeds64GiB)
	require.Equal(t, remainingPos, f.pos)
	require.Zero(t, f.fbuf.Buffered())
	require.NoError(t, f.Write(make([]byte, 4)))
	require.ErrorIs(t, f.Write([]byte{0}), ErrIndexExceeds64GiB)
}

func TestNewWriterWithOptions_V4TemporaryFileLimits(t *testing.T) {
	w, err := NewWriterWithOptions(t.Context(), filepath.Join(t.TempDir(), "index"), WriterOptions{FormatVersion: FormatV4})
	require.NoError(t, err)
	// The main file and either temporary file can exceed the legacy ceiling
	// independently on 64-bit platforms, while remaining bounded by math.MaxInt.
	for _, fw := range []*FileWriter{w.f, w.fP, w.fPO} {
		if strconv.IntSize >= 64 {
			require.NoError(t, fw.checkAdd(uint64(1)<<36))
		}
		require.NoError(t, fw.checkAdd(math.MaxInt-fw.pos))
		require.ErrorContains(t, fw.checkAdd(math.MaxInt-fw.pos+1), "exceeds addressable index size")
	}
	// Overflowing uint64 additions must never wrap around the size checks.
	require.ErrorIs(t, (&FileWriter{name: "v2", pos: math.MaxUint64 - 1}).checkAdd(4), ErrIndexExceeds64GiB)
	require.ErrorContains(t, (&FileWriter{name: "v4", pos: math.MaxUint64 - 1, allowLarge: true}).checkAdd(4), "exceeds addressable index size")
	require.NoError(t, w.Close())
}

func TestWriter_AddSeries_V4SeriesReach(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index")
	w, err := NewWriterWithOptions(t.Context(), path, WriterOptions{FormatVersion: FormatV4})
	require.NoError(t, err)
	require.NoError(t, w.AddSymbol("a"))
	require.NoError(t, w.ensureStage(idxStageSeries))
	pos := w.f.pos
	// Rounding even one byte beyond the last valid start would wrap the ref to zero.
	w.f.pos = uint64(math.MaxUint32)*seriesByteAlign + 1
	ls := labels.FromStrings("a", "a")
	err = w.AddSeries(0, ls)
	require.ErrorIs(t, err, ErrIndexExceeds64GiB)
	require.ErrorContains(t, err, "exceeds maximum representable offset")
	require.Equal(t, uint64(math.MaxUint32)*seriesByteAlign+1, w.f.pos)
	w.f.pos = pos
	require.NoError(t, w.Close())
}

func TestWriter_V4LargeIndexRoundTrip(t *testing.T) {
	if os.Getenv("PROMETHEUS_TEST_V4_LARGE") != "1" || strconv.IntSize < 64 {
		t.Skip("requires PROMETHEUS_TEST_V4_LARGE=1, a sparse filesystem and a 64-bit address space")
	}
	ls := labels.FromStrings("a", "b")
	// Measure the symbol framing on a small block so a sparse gap before the
	// symbols moves the first series to exactly the last representable start.
	small, err := os.ReadFile(writeFormatFixture(t, FormatV4, []labels.Labels{ls}))
	require.NoError(t, err)
	toc, err := NewTOCFromByteSlice(realByteSlice(small))
	require.NoError(t, err)
	const lastStart = uint64(math.MaxUint32) * seriesByteAlign
	gap := lastStart - alignSeriesOffset(toc.Series)

	path := filepath.Join(t.TempDir(), "index")
	w, err := NewWriterWithOptions(t.Context(), path, WriterOptions{FormatVersion: FormatV4})
	require.NoError(t, err)
	require.NoError(t, w.f.Flush())
	pos, err := w.f.f.Seek(int64(gap), io.SeekCurrent)
	require.NoError(t, err)
	w.f.pos = uint64(pos)
	require.NoError(t, w.AddSymbol("a"))
	require.NoError(t, w.AddSymbol("b"))
	wantChunk := chunks.Meta{Ref: 1, MinTime: 0, MaxTime: math.MaxInt64}
	// A wide chunk time range makes the record itself extend across 64 GiB.
	require.NoError(t, w.AddSeries(0, ls, wantChunk))
	require.Greater(t, w.f.pos, uint64(1)<<36)
	require.NoError(t, w.Close())

	r, err := NewFileReader(path, DecodePostingsRaw)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	require.Greater(t, r.toc.PostingsTable, uint64(1)<<36)
	vals, err := r.LabelValues(t.Context(), "a", nil)
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, vals)
	ranges, err := r.PostingsRanges()
	require.NoError(t, err)
	for _, key := range []labels.Label{{}, {Name: "a", Value: "b"}} {
		rng, ok := ranges[key]
		require.True(t, ok)
		require.Greater(t, rng.Start, int64(1)<<36)
		require.Greater(t, rng.End, rng.Start)
		p, err := r.Postings(t.Context(), key.Name, key.Value)
		require.NoError(t, err)
		refs, err := ExpandPostings(p)
		require.NoError(t, err)
		require.Equal(t, []storage.SeriesRef{math.MaxUint32}, refs)
		names, err := r.LabelNamesFor(t.Context(), NewListPostings(refs))
		require.NoError(t, err)
		require.Equal(t, []string{"a"}, names)
		var got labels.ScratchBuilder
		var gotChunks []chunks.Meta
		require.NoError(t, r.Series(refs[0], &got, &gotChunks))
		require.True(t, labels.Equal(ls, got.Labels()))
		require.Equal(t, []chunks.Meta{wantChunk}, gotChunks)
	}
}
