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
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type series struct {
	l      labels.Labels
	chunks []chunks.Meta
}

type mockIndex struct {
	series   map[storage.SeriesRef]series
	postings map[labels.Label][]storage.SeriesRef
	symbols  map[string]struct{}
}

func newMockIndex() mockIndex {
	ix := mockIndex{
		series:   make(map[storage.SeriesRef]series),
		postings: make(map[labels.Label][]storage.SeriesRef),
		symbols:  make(map[string]struct{}),
	}
	ix.postings[allPostingsKey] = []storage.SeriesRef{}
	return ix
}

func (m mockIndex) Symbols() (map[string]struct{}, error) {
	return m.symbols, nil
}

func (m mockIndex) AddSeries(ref storage.SeriesRef, l labels.Labels, chunks ...chunks.Meta) error {
	if _, ok := m.series[ref]; ok {
		return fmt.Errorf("series with reference %d already added", ref)
	}
	l.Range(func(lbl labels.Label) {
		m.symbols[lbl.Name] = struct{}{}
		m.symbols[lbl.Value] = struct{}{}
		if _, ok := m.postings[lbl]; !ok {
			m.postings[lbl] = []storage.SeriesRef{}
		}
		m.postings[lbl] = append(m.postings[lbl], ref)
	})
	m.postings[allPostingsKey] = append(m.postings[allPostingsKey], ref)

	s := series{l: l}
	// Actual chunk data is not stored in the index.
	for _, c := range chunks {
		c.Chunk = nil
		s.chunks = append(s.chunks, c)
	}
	m.series[ref] = s

	return nil
}

func (mockIndex) Close() error {
	return nil
}

func (m mockIndex) LabelValues(_ context.Context, name string) ([]string, error) {
	values := []string{}
	for l := range m.postings {
		if l.Name == name {
			values = append(values, l.Value)
		}
	}
	return values, nil
}

func (m mockIndex) Postings(ctx context.Context, name string, values ...string) (Postings, error) {
	p := []Postings{}
	for _, value := range values {
		l := labels.Label{Name: name, Value: value}
		p = append(p, m.SortedPostings(ctx, NewListPostings(m.postings[l])))
	}
	return Merge(ctx, p...), nil
}

func (m mockIndex) SortedPostings(_ context.Context, p Postings) Postings {
	ep, err := ExpandPostings(p)
	if err != nil {
		return ErrPostings(fmt.Errorf("expand postings: %w", err))
	}

	sort.Slice(ep, func(i, j int) bool {
		return labels.Compare(m.series[ep[i]].l, m.series[ep[j]].l) < 0
	})
	return NewListPostings(ep)
}

func (m mockIndex) Series(ref storage.SeriesRef, builder *labels.ScratchBuilder, chks *[]chunks.Meta) error {
	s, ok := m.series[ref]
	if !ok {
		return errors.New("not found")
	}
	builder.Assign(s.l)
	*chks = append((*chks)[:0], s.chunks...)

	return nil
}

func TestIndexRW_Create_Open(t *testing.T) {
	dir := t.TempDir()

	fn := filepath.Join(dir, indexFilename)

	// An empty index must still result in a readable file.
	iw, err := NewWriter(context.Background(), fn)
	require.NoError(t, err)
	require.NoError(t, iw.Close())

	ir, err := NewFileReader(fn, DecodePostingsRaw)
	require.NoError(t, err)
	require.NoError(t, ir.Close())

	// Modify magic header must cause open to fail.
	f, err := os.OpenFile(fn, os.O_WRONLY, 0o666)
	require.NoError(t, err)
	_, err = f.WriteAt([]byte{0, 0}, 0)
	require.NoError(t, err)
	f.Close()

	_, err = NewFileReader(dir, DecodePostingsRaw)
	require.Error(t, err)
}

func TestIndexRW_Postings(t *testing.T) {
	ctx := context.Background()
	var input indexWriterSeriesSlice
	for i := 1; i < 5; i++ {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("a", "1", "b", strconv.Itoa(i)),
		})
	}
	ir, fn, _ := createFileReader(ctx, t, input)

	p, err := ir.Postings(ctx, "a", "1")
	require.NoError(t, err)

	var c []chunks.Meta
	var builder labels.ScratchBuilder

	for i := 0; p.Next(); i++ {
		err := ir.Series(p.At(), &builder, &c)

		require.NoError(t, err)
		require.Empty(t, c)
		testutil.RequireEqual(t, input[i].labels, builder.Labels())
	}
	require.NoError(t, p.Err())

	t.Run("ShardedPostings()", func(t *testing.T) {
		ir, err := NewFileReader(fn, DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, ir.Close())
		})

		// List all postings for a given label value. This is what we expect to get
		// in output from all shards.
		p, err = ir.Postings(ctx, "a", "1")
		require.NoError(t, err)

		var expected []storage.SeriesRef
		for p.Next() {
			expected = append(expected, p.At())
		}
		require.NoError(t, p.Err())
		require.NotEmpty(t, expected)

		// Query the same postings for each shard.
		const shardCount = uint64(4)
		actualShards := make(map[uint64][]storage.SeriesRef)
		actualPostings := make([]storage.SeriesRef, 0, len(expected))

		for shardIndex := range shardCount {
			p, err = ir.Postings(ctx, "a", "1")
			require.NoError(t, err)

			p = ir.ShardedPostings(ctx, p, shardIndex, shardCount)
			for p.Next() {
				ref := p.At()

				actualShards[shardIndex] = append(actualShards[shardIndex], ref)
				actualPostings = append(actualPostings, ref)
			}
			require.NoError(t, p.Err())
		}

		// We expect the postings merged out of shards is the exact same of the non sharded ones.
		require.ElementsMatch(t, expected, actualPostings)

		// We expect the series in each shard are the expected ones.
		for shardIndex, ids := range actualShards {
			for _, id := range ids {
				var lbls labels.ScratchBuilder

				require.NoError(t, ir.Series(id, &lbls, nil))
				require.Equal(t, shardIndex, labels.StableHash(lbls.Labels())%shardCount)
			}
		}

		errExpected := errors.New("postings error")
		for _, tc := range []struct {
			name string
			refs []storage.SeriesRef
		}{
			{name: "empty"},
			{name: "non-empty", refs: expected},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := Merge(ctx, NewListPostings(tc.refs), ErrPostings(errExpected))
				p = ir.ShardedPostings(ctx, p, 0, shardCount)
				require.False(t, p.Next())
				require.ErrorIs(t, p.Err(), errExpected)
			})
		}

		t.Run("context canceled", func(t *testing.T) {
			cancelCtx := &testutil.MockContextErrAfter{FailAfter: 1}
			p := ir.ShardedPostings(cancelCtx, NewListPostings(expected), 0, shardCount)
			require.False(t, p.Next())
			require.ErrorIs(t, p.Err(), context.Canceled)
		})
	})
}

func TestPostingsMany(t *testing.T) {
	ctx := context.Background()
	// Create a label in the index which has 999 values.
	var input indexWriterSeriesSlice
	for i := 1; i < 1000; i++ {
		v := fmt.Sprintf("%03d", i)
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("i", v, "foo", "bar"),
		})
	}
	ir, _, symbols := createFileReader(ctx, t, input)

	cases := []struct {
		in []string
	}{
		// Simple cases, everything is present.
		{in: []string{"002"}},
		{in: []string{"031", "032", "033"}},
		{in: []string{"032", "033"}},
		{in: []string{"127", "128"}},
		{in: []string{"127", "128", "129"}},
		{in: []string{"127", "129"}},
		{in: []string{"128", "129"}},
		{in: []string{"998", "999"}},
		{in: []string{"999"}},
		// Before actual values.
		{in: []string{"000"}},
		{in: []string{"000", "001"}},
		{in: []string{"000", "002"}},
		// After actual values.
		{in: []string{"999a"}},
		{in: []string{"999", "999a"}},
		{in: []string{"998", "999", "999a"}},
		// In the middle of actual values.
		{in: []string{"126a", "127", "128"}},
		{in: []string{"127", "127a", "128"}},
		{in: []string{"127", "127a", "128", "128a", "129"}},
		{in: []string{"127", "128a", "129"}},
		{in: []string{"128", "128a", "129"}},
		{in: []string{"128", "129", "129a"}},
		{in: []string{"126a", "126b", "127", "127a", "127b", "128", "128a", "128b", "129", "129a", "129b"}},
	}

	var builder labels.ScratchBuilder
	for _, c := range cases {
		it, err := ir.Postings(ctx, "i", c.in...)
		require.NoError(t, err)

		got := []string{}
		var metas []chunks.Meta
		for it.Next() {
			require.NoError(t, ir.Series(it.At(), &builder, &metas))
			got = append(got, builder.Labels().Get("i"))
		}
		require.NoError(t, it.Err())
		exp := []string{}
		for _, e := range c.in {
			if _, ok := symbols[e]; ok && e != "l" {
				exp = append(exp, e)
			}
		}
		require.Equalf(t, exp, got, "input: %v", c.in)
	}
}

func TestPersistence_index_e2e(t *testing.T) {
	ctx := context.Background()
	lbls, err := labels.ReadLabels(filepath.Join("..", "testdata", "20kseries.json"), 20000)
	require.NoError(t, err)
	// Sort labels as the index writer expects series in sorted order.
	sort.Sort(labels.Slice(lbls))

	var input indexWriterSeriesSlice
	ref := uint64(0)
	// Generate ChunkMetas for every label set.
	for i, lset := range lbls {
		var metas []chunks.Meta

		for j := 0; j <= (i % 20); j++ {
			ref++
			metas = append(metas, chunks.Meta{
				MinTime: int64(j * 10000),
				MaxTime: int64((j+1)*10000) - 1,
				Ref:     chunks.ChunkRef(ref),
				Chunk:   chunkenc.NewXORChunk(),
			})
		}
		input = append(input, &indexWriterSeries{
			labels: lset,
			chunks: metas,
		})
	}

	ir, _, _ := createFileReader(ctx, t, input)

	// Population procedure as done by compaction.
	var (
		postings = NewMemPostings()
		values   = map[string]map[string]struct{}{}
	)

	mi := newMockIndex()

	for i, s := range input {
		require.NoError(t, mi.AddSeries(storage.SeriesRef(i), s.labels, s.chunks...))

		s.labels.Range(func(l labels.Label) {
			valset, ok := values[l.Name]
			if !ok {
				valset = map[string]struct{}{}
				values[l.Name] = valset
			}
			valset[l.Value] = struct{}{}
		})
		postings.Add(storage.SeriesRef(i), s.labels)
	}

	for p := range mi.postings {
		gotp, err := ir.Postings(ctx, p.Name, p.Value)
		require.NoError(t, err)

		expp, err := mi.Postings(ctx, p.Name, p.Value)
		require.NoError(t, err)

		var chks, expchks []chunks.Meta
		var builder, eBuilder labels.ScratchBuilder

		for gotp.Next() {
			require.True(t, expp.Next())

			ref := gotp.At()

			err := ir.Series(ref, &builder, &chks)
			require.NoError(t, err)

			err = mi.Series(expp.At(), &eBuilder, &expchks)
			require.NoError(t, err)
			testutil.RequireEqual(t, eBuilder.Labels(), builder.Labels())
			require.Equal(t, expchks, chks)
		}
		require.False(t, expp.Next(), "Expected no more postings for %q=%q", p.Name, p.Value)
		require.NoError(t, gotp.Err())
	}

	labelPairs := map[string][]string{}
	for l := range mi.postings {
		labelPairs[l.Name] = append(labelPairs[l.Name], l.Value)
	}
	for k, v := range labelPairs {
		sort.Strings(v)

		res, err := ir.SortedLabelValues(ctx, k, nil)
		require.NoError(t, err)

		require.Len(t, res, len(v))
		for i := range v {
			require.Equal(t, v[i], res[i])
		}
	}

	gotSymbols := []string{}
	it := ir.Symbols()
	for it.Next() {
		gotSymbols = append(gotSymbols, it.At())
	}
	require.NoError(t, it.Err())
	expSymbols := []string{}
	for s := range mi.symbols {
		expSymbols = append(expSymbols, s)
	}
	sort.Strings(expSymbols)
	require.Equal(t, expSymbols, gotSymbols)
}

func TestWriter_ShouldReturnErrorOnSeriesWithDuplicatedLabelNames(t *testing.T) {
	w, err := NewWriter(context.Background(), filepath.Join(t.TempDir(), "index"))
	require.NoError(t, err)

	require.NoError(t, w.AddSymbol("__name__"))
	require.NoError(t, w.AddSymbol("metric_1"))
	require.NoError(t, w.AddSymbol("metric_2"))

	require.NoError(t, w.AddSeries(0, labels.FromStrings("__name__", "metric_1", "__name__", "metric_2")))

	err = w.Close()
	require.Error(t, err)
	require.ErrorContains(t, err, "corruption detected when writing postings to index")
}

func TestDecbufUvarintWithInvalidBuffer(t *testing.T) {
	b := realByteSlice([]byte{0x81, 0x81, 0x81, 0x81, 0x81, 0x81})

	db := encoding.NewDecbufUvarintAt(b, 0, castagnoliTable)
	require.Error(t, db.Err())
}

func TestReaderWithInvalidBuffer(t *testing.T) {
	b := realByteSlice([]byte{0x81, 0x81, 0x81, 0x81, 0x81, 0x81})

	_, err := NewReader(b, DecodePostingsRaw)
	require.Error(t, err)
}

// TestNewFileReaderErrorNoOpenFiles ensures that in case of an error no file remains open.
func TestNewFileReaderErrorNoOpenFiles(t *testing.T) {
	dir := testutil.NewTemporaryDirectory("block", t)

	idxName := filepath.Join(dir.Path(), "index")
	err := os.WriteFile(idxName, []byte("corrupted contents"), 0o666)
	require.NoError(t, err)

	_, err = NewFileReader(idxName, DecodePostingsRaw)
	require.Error(t, err)

	// dir.Close will fail on Win if idxName fd is not closed on error path.
	dir.Close()
}

func TestSymbols(t *testing.T) {
	for _, dense := range []bool{false, true} {
		t.Run(fmt.Sprintf("dense=%t", dense), func(t *testing.T) {
			for _, version := range []int{FormatV1, FormatV2, FormatV3} {
				t.Run(fmt.Sprintf("format=%d", version), func(t *testing.T) {
					buf := encoding.Encbuf{}

					// Add prefix to the buffer to simulate symbols as part of larger buffer.
					buf.PutUvarintStr("something")

					symbolsStart := buf.Len()
					buf.PutBE32int(204) // Length of symbols table.
					buf.PutBE32int(100) // Number of symbols.
					symbolOffsets := make([]uint32, 100)
					for i := range 100 {
						// i represents index in unicode characters table.
						if version == FormatV1 {
							symbolOffsets[i] = uint32(buf.Len())
						} else {
							symbolOffsets[i] = uint32(i)
						}
						buf.PutUvarintStr(string(rune(i))) // Symbol.
					}
					checksum := crc32.Checksum(buf.Get()[symbolsStart+4:], castagnoliTable)
					buf.PutBE32(checksum) // Check sum at the end.

					s, err := newSymbols(realByteSlice(buf.Get()), version, symbolsStart, dense)
					require.NoError(t, err)
					if dense && version != FormatV1 {
						require.Equal(t, 32+100*4, s.Size())
					} else {
						require.Equal(t, 32, s.Size())
					}

					for i := 99; i >= 0; i-- {
						got, err := s.Lookup(symbolOffsets[i])
						require.NoError(t, err)
						require.Equal(t, string(rune(i)), got)
					}
					if version == FormatV1 {
						_, err = s.Lookup(uint32(buf.Len()))
						require.Error(t, err)
					} else {
						_, err = s.Lookup(100)
						require.Error(t, err)
						for _, offset := range []uint32{1 << 31, ^uint32(0)} {
							_, err = s.Lookup(offset)
							require.EqualError(t, err, fmt.Sprintf("unknown symbol offset %d", offset))
						}
					}

					for i := 99; i >= 0; i-- {
						r, err := s.ReverseLookup(string(rune(i)))
						require.NoError(t, err)
						require.Equal(t, symbolOffsets[i], r)
					}
					// Missing keys before, between, and after the symbols, including across sparse blocks.
					for _, missing := range []string{"", string(rune(31)) + "a", string(rune(50)) + "a", string(rune(100))} {
						_, err = s.ReverseLookup(missing)
						require.EqualError(t, err, fmt.Sprintf("unknown symbol %q", missing))
					}

					iter := s.Iter()
					i := 0
					for iter.Next() {
						require.Equal(t, string(rune(i)), iter.At())
						i++
					}
					require.NoError(t, iter.Err())

					t.Run("offset above signed 16-bit range", func(t *testing.T) {
						// The fourth symbol's byte position is above the signed 16-bit range.
						symbols := []string{
							"a",
							strings.Repeat("b", 20_000),
							strings.Repeat("c", 20_000),
							strings.Repeat("d", 5_000),
							"e",
						}
						var symbolData encoding.Encbuf
						symbolData.PutBE32int(len(symbols))
						symbolOffsets := make([]uint32, len(symbols))
						for i, symbol := range symbols {
							if version == FormatV1 {
								symbolOffsets[i] = uint32(4 + symbolData.Len())
							} else {
								symbolOffsets[i] = uint32(i)
							}
							symbolData.PutUvarintStr(symbol)
						}
						var symbolFile encoding.Encbuf
						symbolFile.PutBE32int(symbolData.Len())
						symbolFile.PutBytes(symbolData.Get())
						symbolFile.PutBE32(crc32.Checksum(symbolData.Get(), castagnoliTable))

						gotSymbols, err := newSymbols(realByteSlice(symbolFile.Get()), version, 0, dense)
						require.NoError(t, err)
						if dense && version != FormatV1 {
							require.Equal(t, 8+len(symbols)*4, gotSymbols.Size())
						} else {
							require.Equal(t, 8, gotSymbols.Size())
						}
						for i, symbol := range symbols {
							got, err := gotSymbols.Lookup(symbolOffsets[i])
							require.NoError(t, err)
							require.Equal(t, symbol, got)
							offset, err := gotSymbols.ReverseLookup(symbol)
							require.NoError(t, err)
							require.Equal(t, symbolOffsets[i], offset)
						}
					})
				})
			}
		})
	}
}

func TestSymbolsLargeTable(t *testing.T) {
	const count = 1000
	buf := encoding.Encbuf{}
	buf.PutUvarintStr("prefix")
	symbolsStart := buf.Len()

	content := encoding.Encbuf{}
	content.PutBE32int(count)
	for i := range count {
		content.PutUvarintStr(fmt.Sprintf("%05d-%0100d", i, i))
	}
	buf.PutBE32int(content.Len())
	buf.PutBytes(content.Get())
	buf.PutBE32(crc32.Checksum(content.Get(), castagnoliTable))

	for _, dense := range []bool{false, true} {
		s, err := newSymbols(realByteSlice(buf.Get()), FormatV3, symbolsStart, dense)
		require.NoError(t, err)
		wantSize := (count + symbolFactor - 1) / symbolFactor * 8
		if dense {
			wantSize += count * 4
		}
		require.Equal(t, wantSize, s.Size())
		if dense {
			again, err := s.withDenseOffsets()
			require.NoError(t, err)
			require.Same(t, &s.denseOffsets[0], &again.denseOffsets[0])
		}
		for _, i := range []int{0, 31, 32, count - 1} {
			want := fmt.Sprintf("%05d-%0100d", i, i)
			got, err := s.Lookup(uint32(i))
			require.NoError(t, err)
			require.Equal(t, want, got)
			o, err := s.ReverseLookup(want)
			require.NoError(t, err)
			require.Equal(t, uint32(i), o)
		}
	}
}

func TestSymbolsInvalidTable(t *testing.T) {
	t.Run("negative symbol count", func(t *testing.T) {
		var content encoding.Encbuf
		content.PutBE32int(-1)
		var buf encoding.Encbuf
		buf.PutBE32int(content.Len())
		buf.PutBytes(content.Get())
		buf.PutBE32(crc32.Checksum(content.Get(), castagnoliTable))

		_, err := NewSymbols(realByteSlice(buf.Get()), FormatV2, 0)
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})

	t.Run("symbol count exceeds remaining bytes", func(t *testing.T) {
		var content encoding.Encbuf
		content.PutBE32int(100)
		var buf encoding.Encbuf
		buf.PutBE32int(content.Len())
		buf.PutBytes(content.Get())
		buf.PutBE32(crc32.Checksum(content.Get(), castagnoliTable))

		_, err := NewSymbols(realByteSlice(buf.Get()), FormatV2, 0)
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})

	t.Run("truncated symbol record", func(t *testing.T) {
		var content encoding.Encbuf
		content.PutBE32int(1)
		content.PutByte(1) // Length of the symbol, without the symbol bytes.
		var buf encoding.Encbuf
		buf.PutBE32int(content.Len())
		buf.PutBytes(content.Get())
		buf.PutBE32(crc32.Checksum(content.Get(), castagnoliTable))

		_, err := NewSymbols(realByteSlice(buf.Get()), FormatV3, 0)
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})
}

func TestSymbols_CorruptHeader(t *testing.T) {
	withCount := func(cnt uint32) []byte {
		buf := encoding.Encbuf{}
		buf.PutBE32int(6) // 4-byte count + 1-byte length + 1-byte symbol.
		buf.PutBE32(cnt)
		buf.PutUvarintStr("a")
		buf.PutBE32(crc32.Checksum(buf.Get()[4:], castagnoliTable))
		return buf.Get()
	}

	valid := withCount(1)
	corruptCRC := slices.Clone(valid)
	corruptCRC[len(corruptCRC)-1] ^= 1

	// Valid CRC over a 2-byte payload passes NewDecbufAt and fails inside d.Be32().
	truncatedCountBuf := encoding.Encbuf{}
	truncatedCountBuf.PutBE32int(2)
	truncatedCountBuf.PutBytes([]byte{0, 0})
	truncatedCountBuf.PutBE32(crc32.Checksum(truncatedCountBuf.Get()[4:], castagnoliTable))

	for _, tc := range []struct {
		name    string
		data    []byte
		wantErr error
	}{
		{name: "bad checksum", data: corruptCRC, wantErr: encoding.ErrInvalidChecksum},
		{name: "truncated header", data: valid[:3], wantErr: encoding.ErrInvalidSize},
		{name: "truncated count", data: truncatedCountBuf.Get(), wantErr: encoding.ErrInvalidSize},
		// Valid-CRC payloads include symbol "a" (2 bytes) so Iter().Next() would yield
		// a symbol before hitting EOF if the upfront count bound were missing.
		{name: "count exceeds payload", data: withCount(3), wantErr: encoding.ErrInvalidSize},
		// Wraps Be32int negative on 32-bit platforms (makeslice panic in NewSymbols without guard).
		{name: "high bit count", data: withCount(1 << 31), wantErr: encoding.ErrInvalidSize},
		// Wraps Be32int to -1 on 32-bit (silent empty Symbols) and drives 1 GiB alloc on 64-bit.
		{name: "max uint32 count", data: withCount(math.MaxUint32), wantErr: encoding.ErrInvalidSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() {
				_, err = NewSymbols(realByteSlice(tc.data), FormatV2, 0)
			})
			require.ErrorIs(t, err, tc.wantErr)

			it := (Symbols{bs: realByteSlice(tc.data), version: FormatV2, off: 0}).Iter()
			// Error must be populated eagerly by Iter(), before Next() is called.
			require.ErrorIs(t, it.Err(), tc.wantErr)
			require.False(t, it.Next())
			require.ErrorIs(t, it.Err(), tc.wantErr)
		})
	}
}

func TestReader_Series_And_LabelNamesFor_OverflowRef(t *testing.T) {
	ctx := t.Context()

	assertRejected := func(t *testing.T, r *Reader, ref storage.SeriesRef) {
		t.Helper()
		var (
			sb  labels.ScratchBuilder
			err error
		)
		require.NotPanics(t, func() {
			err = r.Series(ref, &sb, nil)
		})
		require.ErrorIs(t, err, encoding.ErrInvalidSize)

		require.NotPanics(t, func() {
			_, err = r.LabelNamesFor(ctx, NewListPostings([]storage.SeriesRef{ref}))
		})
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	}

	t.Run("v2", func(t *testing.T) {
		fn := filepath.Join(t.TempDir(), indexFilename)
		w, err := NewWriter(ctx, fn)
		require.NoError(t, err)
		require.NoError(t, w.AddSymbol("a"))
		require.NoError(t, w.AddSymbol("b"))
		require.NoError(t, w.AddSeries(1, labels.FromStrings("a", "b")))
		require.NoError(t, w.Close())

		r, err := NewFileReader(fn, DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })

		p, err := r.Postings(ctx, "a", "b")
		require.NoError(t, err)
		require.True(t, p.Next())
		validRef := p.At()
		require.False(t, p.Next())
		require.NoError(t, p.Err())

		// Confirm validRef decodes the written series so an unguarded wrap back to
		// validRef would silently succeed instead of returning an error.
		var sb labels.ScratchBuilder
		require.NoError(t, r.Series(validRef, &sb, nil))
		testutil.RequireEqual(t, labels.FromStrings("a", "b"), sb.Labels())

		for _, tc := range []struct {
			name string
			ref  storage.SeriesRef
		}{
			// Wraps int64(ref * 16) negative on 64-bit platforms.
			{name: "signed int64 wrap", ref: storage.SeriesRef(1 << 59)},
			// Overflows uint64(ref * 16) back to validRef * 16 if unchecked, aliasing the readable series.
			{name: "uint64 multiplication wrap aliasing valid series", ref: storage.SeriesRef(1<<60) | validRef},
			// Does not overflow uint64(ref * 16), but truncates int(ref * 16) to validRef * 16 on 32-bit platforms.
			{name: "32-bit int truncation aliasing valid series", ref: storage.SeriesRef(1<<28) | validRef},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertRejected(t, r, tc.ref)
			})
		}

		t.Run("ReadPostingsOffsetTable overflow offset", func(t *testing.T) {
			validOff := r.toc.PostingsTable
			entries := 0
			require.NoError(t, ReadPostingsOffsetTable(r.b, validOff, func(_, _ []byte, _ uint64, _ int) error {
				entries++
				return nil
			}))
			require.Positive(t, entries)

			for _, tc := range []struct {
				name string
				off  uint64
			}{
				// Truncates int(off) to validOff on 32-bit platforms if unchecked.
				{name: "32-bit int truncation aliasing valid table", off: (uint64(1) << 32) | validOff},
				// Wraps int(off) negative on 64-bit and truncates to validOff on 32-bit.
				{name: "signed int64 wrap aliasing valid table", off: (uint64(1) << 63) | validOff},
			} {
				t.Run(tc.name, func(t *testing.T) {
					called := false
					err := ReadPostingsOffsetTable(r.b, tc.off, func(_, _ []byte, _ uint64, _ int) error {
						called = true
						return nil
					})
					require.ErrorIs(t, err, encoding.ErrInvalidSize)
					require.False(t, called)
				})
			}
		})
	})

	t.Run("v1", func(t *testing.T) {
		r, err := NewFileReader(filepath.Join("..", "testdata", "index_format_v1", "index"), DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		require.Equal(t, FormatV1, r.Version())

		p, err := r.Postings(ctx, "foo", "bar")
		require.NoError(t, err)
		require.True(t, p.Next())
		validRef := p.At()
		require.False(t, p.Next())
		require.NoError(t, p.Err())

		var sb labels.ScratchBuilder
		require.NoError(t, r.Series(validRef, &sb, nil))
		testutil.RequireEqual(t, labels.FromStrings("foo", "bar"), sb.Labels())

		for _, tc := range []struct {
			name string
			ref  storage.SeriesRef
		}{
			// Truncates int(ref) to validRef on 32-bit platforms if unchecked.
			{name: "32-bit int truncation aliasing valid series", ref: storage.SeriesRef(1<<32) | validRef},
			// Wraps int(ref) negative on 64-bit and truncates to validRef on 32-bit.
			{name: "signed int64 wrap aliasing valid series", ref: storage.SeriesRef(1<<63) | validRef},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertRejected(t, r, tc.ref)
			})
		}
	})
}

func BenchmarkReader_ShardedPostings(b *testing.B) {
	const (
		numSeries = 10000
		numShards = 16
	)

	ctx := context.Background()
	var input indexWriterSeriesSlice
	for i := 1; i <= numSeries; i++ {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("const", fmt.Sprintf("%10d", 1), "unique", fmt.Sprintf("%10d", i)),
		})
	}
	ir, _, _ := createFileReader(ctx, b, input)

	for n := 0; b.Loop(); n++ {
		allPostings, err := ir.Postings(ctx, "const", fmt.Sprintf("%10d", 1))
		require.NoError(b, err)

		ir.ShardedPostings(ctx, allPostings, uint64(n%numShards), numShards)
	}
}

func TestDecoder_Postings_WrongInput(t *testing.T) {
	withCount := func(n uint32, payloadLen int) []byte {
		b := make([]byte, 4+payloadLen)
		binary.BigEndian.PutUint32(b, n)
		return b
	}

	dec := &Decoder{DecodePostings: DecodePostingsRaw}
	for _, tc := range []struct {
		name       string
		input      []byte
		wantCount  uint32
		payloadLen int
	}{
		{
			name:       "arbitrary bytes",
			input:      []byte("the cake is a lie"),
			wantCount:  binary.BigEndian.Uint32([]byte("the ")),
			payloadLen: len("cake is a lie"),
		},
		// On 32-bit platforms, 4*n wrapped to 0, 4, and 0 respectively, bypassing len(l) != 4*n.
		{name: "32-bit 4*n wrap to zero", input: withCount(1<<30, 0), wantCount: 1 << 30, payloadLen: 0},
		{name: "32-bit 4*n wrap to four", input: withCount((1<<30)+1, 4), wantCount: (1 << 30) + 1, payloadLen: 4},
		{name: "32-bit negative Be32int count", input: withCount(1<<31, 0), wantCount: 1 << 31, payloadLen: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := dec.DecodePostings(encoding.Decbuf{B: tc.input})
			wantErr := fmt.Sprintf(
				"unexpected postings length, should be %d bytes for %d postings, got %d bytes",
				4*uint64(tc.wantCount), tc.wantCount, tc.payloadLen,
			)
			require.EqualError(t, err, wantErr)
		})
	}
}

func TestDecoder_Series_And_LabelNamesOffsetsFor_Overflow(t *testing.T) {
	dec := &Decoder{
		LookupSymbol: func(context.Context, uint32) (string, error) { return "s", nil },
	}

	t.Run("LabelNamesOffsetsFor count", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			count uint64
		}{
			{name: "exceeds remaining bytes", count: 2},
			// Negative int on 32-bit (makeslice panic).
			{name: "signed int32 wrap", count: 1 << 31},
			// Truncates to 0 on 32-bit (silent empty slice).
			{name: "32-bit zero wrap", count: 1 << 32},
			// Huge positive count on 64-bit (OOM / makeslice panic).
			{name: "huge positive count", count: 1 << 60},
			// Negative int on 64-bit (makeslice panic).
			{name: "signed int64 wrap", count: 1 << 63},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := binary.AppendUvarint(nil, tc.count)
				b = append(b, 0, 0) // Enough bytes for 1 label pair (2 bytes).
				var err error
				require.NotPanics(t, func() {
					_, err = dec.LabelNamesOffsetsFor(b)
				})
				require.ErrorIs(t, err, encoding.ErrInvalidSize)
			})
		}
	})

	t.Run("Series label count", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			count uint64
		}{
			{name: "exceeds remaining bytes", count: 2},
			// Negative int on 32-bit (skipped loop, silent nil error when chks == nil).
			{name: "signed int32 wrap", count: 1 << 31},
			// Truncates to 0 on 32-bit (skipped loop, silent nil error when chks == nil).
			{name: "32-bit zero wrap", count: 1 << 32},
			// Negative int on 64-bit (skipped loop, silent nil error when chks == nil).
			{name: "signed int64 wrap", count: 1 << 63},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := binary.AppendUvarint(nil, tc.count)
				b = append(b, 0, 0)
				var (
					sb  labels.ScratchBuilder
					err error
				)
				require.NotPanics(t, func() {
					err = dec.Series(b, &sb, nil)
				})
				require.ErrorIs(t, err, encoding.ErrInvalidSize)
			})
		}
	})

	t.Run("Series chunk count", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			count uint64
		}{
			{name: "exceeds remaining bytes", count: 2},
			// Negative int on 32-bit (reads chunk 0, skips loop, silent nil error).
			{name: "signed int32 wrap", count: 1 << 31},
			// Truncates to 0 on 32-bit (returns early with silent nil error).
			{name: "32-bit zero wrap", count: 1 << 32},
			// Negative int on 64-bit (reads chunk 0, skips loop, silent nil error).
			{name: "signed int64 wrap", count: 1 << 63},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// 0 labels, followed by uvarint chunk count and 3 zero bytes for chunk 0
				// so unchecked negative counts would decode chunk 0 and return nil.
				b := []byte{0}
				b = binary.AppendUvarint(b, tc.count)
				b = append(b, 0, 0, 0)
				var (
					sb   labels.ScratchBuilder
					chks []chunks.Meta
					err  error
				)
				require.NotPanics(t, func() {
					err = dec.Series(b, &sb, &chks)
				})
				require.ErrorIs(t, err, encoding.ErrInvalidSize)
			})
		}
	})

	t.Run("symbol offset exceeds uint32", func(t *testing.T) {
		encodeSingleLabel := func(nameOff, valueOff uint64) []byte {
			b := binary.AppendUvarint(nil, 1)
			b = binary.AppendUvarint(b, nameOff)
			b = binary.AppendUvarint(b, valueOff)
			return b
		}

		// Confirm valid symbol offset 0 decodes cleanly so an unchecked uint32 truncation
		// of (1<<32) would silently alias symbol 0 instead of returning an error.
		valid := encodeSingleLabel(0, 0)
		offs, err := dec.LabelNamesOffsetsFor(valid)
		require.NoError(t, err)
		require.Equal(t, []uint32{0}, offs)
		sb := labels.NewScratchBuilder(1)
		require.NoError(t, dec.Series(valid, &sb, nil))
		testutil.RequireEqual(t, labels.FromStrings("s", "s"), sb.Labels())

		for _, tc := range []struct {
			name     string
			nameOff  uint64
			valueOff uint64
		}{
			// Truncates to 0 if Uvarint32 does not reject values above MaxUint32.
			{name: "label name offset", nameOff: 1 << 32, valueOff: 0},
			{name: "label value offset", nameOff: 0, valueOff: 1 << 32},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b := encodeSingleLabel(tc.nameOff, tc.valueOff)
				_, err := dec.LabelNamesOffsetsFor(b)
				require.ErrorIs(t, err, encoding.ErrInvalidSize)

				sb := labels.NewScratchBuilder(1)
				err = dec.Series(b, &sb, nil)
				require.ErrorIs(t, err, encoding.ErrInvalidSize)
			})
		}
	})
}

func TestChunksRefOrdering(t *testing.T) {
	dir := t.TempDir()

	idx, err := NewWriter(context.Background(), filepath.Join(dir, "index"))
	require.NoError(t, err)

	require.NoError(t, idx.AddSymbol("1"))
	require.NoError(t, idx.AddSymbol("2"))
	require.NoError(t, idx.AddSymbol("__name__"))

	c50 := chunks.Meta{Ref: 50}
	c100 := chunks.Meta{Ref: 100}
	c200 := chunks.Meta{Ref: 200}

	require.NoError(t, idx.AddSeries(1, labels.FromStrings("__name__", "1"), c100))
	require.EqualError(t, idx.AddSeries(2, labels.FromStrings("__name__", "2"), c50), "unsorted chunk reference: 50, previous: 100")
	require.NoError(t, idx.AddSeries(2, labels.FromStrings("__name__", "2"), c200))
	require.NoError(t, idx.Close())
}

func TestChunksTimeOrdering(t *testing.T) {
	dir := t.TempDir()

	idx, err := NewWriter(context.Background(), filepath.Join(dir, "index"))
	require.NoError(t, err)

	require.NoError(t, idx.AddSymbol("1"))
	require.NoError(t, idx.AddSymbol("2"))
	require.NoError(t, idx.AddSymbol("__name__"))

	require.NoError(t, idx.AddSeries(1, labels.FromStrings("__name__", "1"),
		chunks.Meta{Ref: 1, MinTime: 0, MaxTime: 10}, // Also checks that first chunk can have MinTime: 0.
		chunks.Meta{Ref: 2, MinTime: 11, MaxTime: 20},
		chunks.Meta{Ref: 3, MinTime: 21, MaxTime: 30},
	))

	require.EqualError(t, idx.AddSeries(1, labels.FromStrings("__name__", "2"),
		chunks.Meta{Ref: 10, MinTime: 0, MaxTime: 10},
		chunks.Meta{Ref: 20, MinTime: 10, MaxTime: 20},
	), "chunk minT 10 is not higher than previous chunk maxT 10")

	require.EqualError(t, idx.AddSeries(1, labels.FromStrings("__name__", "2"),
		chunks.Meta{Ref: 10, MinTime: 100, MaxTime: 30},
	), "chunk maxT 30 is less than minT 100")

	require.NoError(t, idx.Close())
}

func TestReader_PostingsForLabelMatching(t *testing.T) {
	const seriesCount = 9
	var input indexWriterSeriesSlice
	for i := 1; i <= seriesCount; i++ {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("__name__", strconv.Itoa(i)),
			chunks: []chunks.Meta{
				{Ref: 1, MinTime: 0, MaxTime: 10},
			},
		})
	}
	ir, _, _ := createFileReader(context.Background(), t, input)

	p := ir.PostingsForLabelMatching(context.Background(), "__name__", func(v string) bool {
		iv, err := strconv.Atoi(v)
		if err != nil {
			panic(err)
		}
		return iv%2 == 0
	})
	require.NoError(t, p.Err())
	refs, err := ExpandPostings(p)
	require.NoError(t, err)
	require.Equal(t, []storage.SeriesRef{4, 6, 8, 10}, refs)
}

// TestReader_LabelValuesStartAfter checks StartAfter against the sampled
// postings offset table: 100 values hold samples at every symbolFactor-th
// value plus the last one, so resume points land on, between and after the
// samples.
func TestReader_LabelValuesStartAfter(t *testing.T) {
	const valueCount = 100
	var input indexWriterSeriesSlice
	all := make([]string, valueCount)
	for i := range valueCount {
		all[i] = fmt.Sprintf("v%03d", i)
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("lbl", all[i]),
			chunks: []chunks.Meta{{Ref: 1, MinTime: 0, MaxTime: 10}},
		})
	}
	ir, _, _ := createFileReader(context.Background(), t, input)

	for _, tc := range []struct {
		startAfter string
		limit      int
		want       []string
	}{
		{"a", 0, all},
		{"v000", 3, all[1:4]},
		{"v031", 2, all[32:34]},
		{"v032", 2, all[33:35]},
		{"v032x", 0, all[33:]},
		{"v063", 0, all[64:]},
		{"v097", 5, all[98:]},
		{"v098", 0, all[99:]},
		{"v099", 0, nil},
		{"z", 3, nil},
	} {
		t.Run(fmt.Sprintf("%s/%d", tc.startAfter, tc.limit), func(t *testing.T) {
			for _, smallest := range []bool{false, true} {
				hints := &storage.LabelHints{StartAfter: tc.startAfter, Limit: tc.limit, LimitSmallest: smallest && tc.limit > 0}
				got, err := ir.SortedLabelValues(context.Background(), "lbl", hints)
				require.NoError(t, err)
				if tc.want == nil {
					require.Empty(t, got)
					continue
				}
				require.Equal(t, tc.want, got, "LimitSmallest: %v", hints.LimitSmallest)
			}
		})
	}
}

func TestReader_PostingsForAllLabelValues(t *testing.T) {
	const seriesCount = 9
	var input indexWriterSeriesSlice
	for i := 1; i <= seriesCount; i++ {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("__name__", strconv.Itoa(i)),
			chunks: []chunks.Meta{
				{Ref: 1, MinTime: 0, MaxTime: 10},
			},
		})
	}
	ir, _, _ := createFileReader(context.Background(), t, input)

	p := ir.PostingsForAllLabelValues(context.Background(), "__name__")
	require.NoError(t, p.Err())
	refs, err := ExpandPostings(p)
	require.NoError(t, err)
	require.Equal(t, []storage.SeriesRef{3, 4, 5, 6, 7, 8, 9, 10, 11}, refs)
}

// TestReader_PostingsHonorsContextCancelFromDecoder covers a scan that is
// canceled while it decodes a postings list. No decode may follow the one that
// canceled, and a cancel on the last value must still be reported, although the
// traversal stops on that value.
func TestReader_PostingsHonorsContextCancelFromDecoder(t *testing.T) {
	// More values than checkContextEveryNIterations, so a check that runs only
	// every checkContextEveryNIterations decodes is caught.
	const seriesCount = 2 * checkContextEveryNIterations
	var input indexWriterSeriesSlice
	for i := range seriesCount {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("__name__", fmt.Sprintf("%03d", i)),
			chunks: []chunks.Meta{{Ref: 1, MinTime: 0, MaxTime: 10}},
		})
	}
	_, filename, _ := createFileReader(context.Background(), t, input)

	allValues := func(ctx context.Context, r *Reader) Postings {
		return r.PostingsForAllLabelValues(ctx, "__name__")
	}
	matchAll := func(ctx context.Context, r *Reader) Postings {
		return r.PostingsForLabelMatching(ctx, "__name__", func(string) bool { return true })
	}
	for _, tc := range []struct {
		name     string
		read     func(context.Context, *Reader) Postings
		cancelAt int
	}{
		{name: "PostingsForAllLabelValues/first decode", read: allValues, cancelAt: 1},
		{name: "PostingsForAllLabelValues/last decode", read: allValues, cancelAt: seriesCount},
		{name: "PostingsForLabelMatching/first decode", read: matchAll, cancelAt: 1},
		{name: "PostingsForLabelMatching/last decode", read: matchAll, cancelAt: seriesCount},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			decoded := 0
			r, err := NewFileReader(filename, func(d encoding.Decbuf) (int, Postings, error) {
				decoded++
				if decoded == tc.cancelAt {
					cancel()
				}
				return DecodePostingsRaw(d)
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, r.Close()) })

			p := tc.read(ctx, r)
			require.ErrorIs(t, p.Err(), context.Canceled)
			require.False(t, p.Next())
			require.Equal(t, tc.cancelAt, decoded)
		})
	}
}

func TestReader_PostingsForLabelMatchingHonorsContextCancel(t *testing.T) {
	const seriesCount = 1000
	var input indexWriterSeriesSlice
	for i := 1; i <= seriesCount; i++ {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings("__name__", fmt.Sprintf("%4d", i)),
			chunks: []chunks.Meta{
				{Ref: 1, MinTime: 0, MaxTime: 10},
			},
		})
	}
	ir, _, _ := createFileReader(context.Background(), t, input)

	failAfter := uint64(seriesCount / 2) // Fail after processing half of the series.
	ctx := &testutil.MockContextErrAfter{FailAfter: failAfter}
	p := ir.PostingsForLabelMatching(ctx, "__name__", func(string) bool {
		return true
	})
	require.Error(t, p.Err())
	require.Equal(t, failAfter, ctx.Count())
}

func TestReader_LabelNamesForHonorsContextCancel(t *testing.T) {
	const seriesCount = 1000
	var input indexWriterSeriesSlice
	for i := 1; i <= seriesCount; i++ {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings(labels.MetricName, fmt.Sprintf("%4d", i)),
			chunks: []chunks.Meta{
				{Ref: 1, MinTime: 0, MaxTime: 10},
			},
		})
	}
	ir, _, _ := createFileReader(context.Background(), t, input)

	name, value := AllPostingsKey()
	p, err := ir.Postings(context.Background(), name, value)
	require.NoError(t, err)
	// We check context cancellation every 128 iterations so 3 will fail after
	// iterating 3 * 128 series.
	failAfter := uint64(3)
	ctx := &testutil.MockContextErrAfter{FailAfter: failAfter}
	_, err = ir.LabelNamesFor(ctx, p)
	require.Error(t, err)
	require.Equal(t, failAfter, ctx.Count())
}

func TestWriter_Abort(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *Writer)
	}{
		{
			name:  "fresh",
			setup: func(*testing.T, *Writer) {},
		},
		{
			name: "after_symbols",
			setup: func(t *testing.T, w *Writer) {
				require.NoError(t, w.AddSymbol("a"))
				require.NoError(t, w.AddSymbol("b"))
			},
		},
		{
			name: "after_series",
			setup: func(t *testing.T, w *Writer) {
				require.NoError(t, w.AddSymbol("a"))
				require.NoError(t, w.AddSymbol("b"))
				require.NoError(t, w.AddSeries(0, labels.FromStrings("a", "b")))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), indexFilename)
			encoded := false
			w, err := NewWriterWithEncoder(t.Context(), path, func(e *encoding.Encbuf, refs []uint32) error {
				encoded = true
				return EncodePostingsRaw(e, refs)
			})
			require.NoError(t, err)
			tc.setup(t, w)

			require.NoError(t, w.Abort())
			require.False(t, encoded)
			for _, p := range []string{path, path + "_tmp_p", path + "_tmp_po"} {
				_, err := os.Stat(p)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			// Repeat Abort is a no-op; subsequent Close and writes must fail.
			require.NoError(t, w.Abort())
			require.Error(t, w.Close())
			require.Error(t, w.AddSymbol("c"))
			require.Error(t, w.AddSeries(1, labels.FromStrings("a", "b")))
		})
	}

	t.Run("after_committed_close", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), indexFilename)
		w, err := NewWriter(t.Context(), path)
		require.NoError(t, err)
		require.NoError(t, w.AddSymbol("a"))
		require.NoError(t, w.AddSymbol("b"))
		require.NoError(t, w.AddSeries(0, labels.FromStrings("a", "b")))
		require.NoError(t, w.Close())
		// A deferred Abort after a committed Close must not remove the index.
		require.NoError(t, w.Abort())
		require.NoError(t, w.Close())

		r, err := NewFileReader(path, DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		p, err := r.Postings(t.Context(), "a", "b")
		require.NoError(t, err)
		require.True(t, p.Next())
		require.NoError(t, p.Err())
	})

	t.Run("failed_close_cleans_up", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), indexFilename)
		errEncode := errors.New("encode failed")
		w, err := NewWriterWithEncoder(t.Context(), path, func(*encoding.Encbuf, []uint32) error {
			return errEncode
		})
		require.NoError(t, err)
		require.NoError(t, w.AddSymbol("a"))
		require.NoError(t, w.AddSymbol("b"))
		require.NoError(t, w.AddSeries(0, labels.FromStrings("a", "b")))

		require.ErrorIs(t, w.Close(), errEncode)
		for _, p := range []string{path, path + "_tmp_p", path + "_tmp_po"} {
			_, err := os.Stat(p)
			require.ErrorIs(t, err, os.ErrNotExist)
		}
		require.Error(t, w.Close())
		require.NoError(t, w.Abort())
	})
}

func TestFileWriter_PostCloseErrors(t *testing.T) {
	fw, err := NewFileWriter(filepath.Join(t.TempDir(), indexFilename))
	require.NoError(t, err)
	require.NoError(t, fw.Write([]byte("abcd")))
	require.NoError(t, fw.Close())
	require.NoError(t, fw.Close())
	require.ErrorIs(t, fw.Write([]byte("x")), os.ErrClosed)
	require.ErrorIs(t, fw.Flush(), os.ErrClosed)
	require.ErrorIs(t, fw.WriteAt([]byte("x"), 0), os.ErrClosed)
	require.ErrorIs(t, fw.AddPadding(4), os.ErrClosed)
}

// failingWriter fails every write with err.
type failingWriter struct {
	err error
}

func (w failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestFileWriter_Close_FlushError(t *testing.T) {
	fw, err := NewFileWriter(filepath.Join(t.TempDir(), indexFilename))
	require.NoError(t, err)
	f := fw.f
	// No exported API can make a flush fail, so buffer the write in front of a
	// failing writer. Close used to return before closing the file when the
	// flush failed, leaking the handle.
	errFlush := errors.New("flush failed")
	fw.fbuf = bufio.NewWriter(failingWriter{err: errFlush})
	require.NoError(t, fw.Write([]byte("abcd")))

	require.ErrorIs(t, fw.Close(), errFlush)
	// Closing the file again fails only if Close closed it.
	require.ErrorIs(t, f.Close(), os.ErrClosed)
}

// createFileReader creates a temporary index file. It writes the provided input to this file.
// It returns a Reader for this file, the file's name, and the symbol map.
func createFileReader(ctx context.Context, tb testing.TB, input indexWriterSeriesSlice) (*Reader, string, map[string]struct{}) {
	tb.Helper()

	fn := filepath.Join(tb.TempDir(), indexFilename)

	iw, err := NewWriter(ctx, fn)
	require.NoError(tb, err)

	symbols := map[string]struct{}{}
	for _, s := range input {
		s.labels.Range(func(l labels.Label) {
			symbols[l.Name] = struct{}{}
			symbols[l.Value] = struct{}{}
		})
	}

	syms := []string{}
	for s := range symbols {
		syms = append(syms, s)
	}
	slices.Sort(syms)
	for _, s := range syms {
		require.NoError(tb, iw.AddSymbol(s))
	}
	for i, s := range input {
		require.NoError(tb, iw.AddSeries(storage.SeriesRef(i), s.labels, s.chunks...))
	}
	require.NoError(tb, iw.Close())

	ir, err := NewFileReader(fn, DecodePostingsRaw)
	require.NoError(tb, err)
	tb.Cleanup(func() {
		require.NoError(tb, ir.Close())
	})
	return ir, fn, symbols
}

func TestReaderWithDenseSymbolOffsets(t *testing.T) {
	ctx := context.Background()
	t.Run("V2", func(t *testing.T) {
		input := make(indexWriterSeriesSlice, symbolFactor+1)
		for i := range input {
			input[i] = &indexWriterSeries{labels: labels.FromStrings("a", "1", "b", fmt.Sprintf("%04d", i))}
		}
		ir, _, _ := createFileReader(ctx, t, input)
		size := ir.SymbolTableSize()
		dense, err := ir.WithDenseSymbolOffsets()
		require.NoError(t, err)
		require.Equal(t, size, ir.SymbolTableSize())
		require.Greater(t, dense.SymbolTableSize(), size)
		for _, reader := range []*Reader{dense, ir} {
			p, err := reader.Postings(ctx, "a", "1")
			require.NoError(t, err)
			var builder labels.ScratchBuilder
			i := 0
			for p.Next() {
				require.NoError(t, reader.Series(p.At(), &builder, nil))
				testutil.RequireEqual(t, input[i].labels, builder.Labels())
				i++
			}
			require.NoError(t, p.Err())
			require.Len(t, input, i)
			// Closing the borrowed reader must leave the original usable.
			if reader == dense {
				require.NoError(t, dense.Close())
			}
		}
	})
	t.Run("V1", func(t *testing.T) {
		ir, err := NewFileReader("../testdata/index_format_v1/index", DecodePostingsRaw)
		require.NoError(t, err)
		defer func() { require.NoError(t, ir.Close()) }()
		dense, err := ir.WithDenseSymbolOffsets()
		require.NoError(t, err)
		require.Equal(t, ir.SymbolTableSize(), dense.SymbolTableSize())
		name, value := AllPostingsKey()
		p, err := ir.Postings(ctx, name, value)
		require.NoError(t, err)
		var original, borrowed labels.ScratchBuilder
		seen := 0
		var last storage.SeriesRef
		for p.Next() {
			last = p.At()
			require.NoError(t, ir.Series(p.At(), &original, nil))
			require.NoError(t, dense.Series(p.At(), &borrowed, nil))
			testutil.RequireEqual(t, original.Labels(), borrowed.Labels())
			seen++
		}
		require.NoError(t, p.Err())
		require.Positive(t, seen)
		require.NoError(t, dense.Close())
		require.NoError(t, ir.Series(last, &original, nil))
	})
}

func TestSymbolsBoundaryCounts(t *testing.T) {
	for _, count := range []int{0, symbolFactor} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			var content, buf encoding.Encbuf
			content.PutBE32int(count)
			for i := range count {
				content.PutUvarintStr(fmt.Sprintf("%04d", i))
			}
			buf.PutBE32int(content.Len())
			buf.PutBytes(content.Get())
			buf.PutBE32(crc32.Checksum(content.Get(), castagnoliTable))
			for _, version := range []int{FormatV2, FormatV3} {
				for _, dense := range []bool{false, true} {
					s, err := newSymbols(realByteSlice(buf.Get()), version, 0, dense)
					require.NoError(t, err)
					wantSize := (count + symbolFactor - 1) / symbolFactor * 8
					if dense {
						wantSize += count * 4
					}
					require.Equal(t, wantSize, s.Size())
					for i := range count {
						got, err := s.Lookup(uint32(i))
						require.NoError(t, err)
						require.Equal(t, fmt.Sprintf("%04d", i), got)
						o, err := s.ReverseLookup(fmt.Sprintf("%04d", i))
						require.NoError(t, err)
						require.Equal(t, uint32(i), o)
					}
					_, err = s.ReverseLookup("missing")
					require.Error(t, err)
					_, err = s.Lookup(uint32(count))
					require.Error(t, err)
				}
			}
		})
	}
}

func TestSymbolsDenseOffsetsLimit(t *testing.T) {
	for _, count := range []int{maxDenseSymbolOffsets, maxDenseSymbolOffsets + 1} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			var content, buf encoding.Encbuf
			content.PutBE32int(count)
			for i := range count {
				content.PutUvarintStr(fmt.Sprintf("%06d", i))
			}
			buf.PutBE32int(content.Len())
			buf.PutBytes(content.Get())
			buf.PutBE32(crc32.Checksum(content.Get(), castagnoliTable))
			for _, version := range []int{FormatV2, FormatV3} {
				s, err := newSymbols(realByteSlice(buf.Get()), version, 0, true)
				require.NoError(t, err)
				wantSize := (count + symbolFactor - 1) / symbolFactor * 8
				if count <= maxDenseSymbolOffsets {
					wantSize += count * 4
				}
				require.Equal(t, wantSize, s.Size())
				for _, i := range []int{0, 31, 32, count - 1} {
					want := fmt.Sprintf("%06d", i)
					got, err := s.Lookup(uint32(i))
					require.NoError(t, err)
					require.Equal(t, want, got)
					o, err := s.ReverseLookup(want)
					require.NoError(t, err)
					require.Equal(t, uint32(i), o)
				}
			}
		})
	}
}

func BenchmarkSymbols(b *testing.B) {
	for _, length := range []int{8, 128} {
		b.Run(fmt.Sprintf("symbolLength=%d", length), func(b *testing.B) {
			const count = 1000
			var content, buf encoding.Encbuf
			content.PutBE32int(count)
			for i := range count {
				content.PutUvarintStr(fmt.Sprintf("%04d", i) + strings.Repeat("x", length-4))
			}
			buf.PutBE32int(content.Len())
			buf.PutBytes(content.Get())
			buf.PutBE32(crc32.Checksum(content.Get(), castagnoliTable))
			bs := realByteSlice(buf.Get())
			b.Run("NewSymbols", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := NewSymbols(bs, FormatV2, 0); err != nil {
						b.Fatal(err)
					}
				}
			})
			sparse, err := NewSymbols(bs, FormatV2, 0)
			require.NoError(b, err)
			b.Run("DenseOffsets", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := sparse.withDenseOffsets(); err != nil {
						b.Fatal(err)
					}
				}
			})
			for _, dense := range []bool{false, true} {
				b.Run(fmt.Sprintf("dense=%t/Lookup", dense), func(b *testing.B) {
					s, err := newSymbols(bs, FormatV2, 0, dense)
					require.NoError(b, err)
					b.ReportAllocs()
					i := uint32(0)
					for b.Loop() {
						if _, err := s.Lookup(i % count); err != nil {
							b.Fatal(err)
						}
						i++
					}
				})
			}
		})
	}
}

func newSymbols(bs ByteSlice, version, off int, dense bool) (*Symbols, error) {
	s, err := NewSymbols(bs, version, off)
	if err != nil || !dense {
		return s, err
	}
	return s.withDenseOffsets()
}
