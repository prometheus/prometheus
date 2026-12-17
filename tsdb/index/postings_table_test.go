// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0.

package index

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/tsdb/fileutil"
)

func writeFormatFixture(tb testing.TB, version int, series []labels.Labels) string {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "index")
	w, err := NewWriterWithOptions(context.Background(), path, WriterOptions{FormatVersion: version})
	require.NoError(tb, err)
	symbols := map[string]struct{}{}
	for _, ls := range series {
		ls.Range(func(l labels.Label) { symbols[l.Name] = struct{}{}; symbols[l.Value] = struct{}{} })
	}
	sorted := make([]string, 0, len(symbols))
	for s := range symbols {
		sorted = append(sorted, s)
	}
	slices.Sort(sorted)
	for _, s := range sorted {
		require.NoError(tb, w.AddSymbol(s))
	}
	series = slices.Clone(series)
	slices.SortFunc(series, labels.Compare)
	for i, ls := range series {
		require.NoError(tb, w.AddSeries(storage.SeriesRef(i), ls, chunks.Meta{Ref: chunks.ChunkRef(i + 1), MinTime: 1, MaxTime: 2}))
	}
	require.NoError(tb, w.Close())
	_, err = os.Stat(path + "_tmp_po")
	require.ErrorIs(tb, err, os.ErrNotExist)
	return path
}

func TestIndexV4(t *testing.T) {
	ctx := context.Background()
	var series []labels.Labels
	for i := range 513 {
		series = append(series, labels.FromStrings("__name__", "m", "instance", fmt.Sprintf("prefix-%06d", i), "zone", strconv.Itoa(i%7)))
	}
	// Keep "" and >64 KiB values on a separate label so "instance" retains a non-empty common prefix across pages.
	series = append(series, labels.FromStrings("__name__", "m", "edge", "", "zero\x00", "\x00"), labels.FromStrings("__name__", "m", "edge", strings.Repeat("x", 100000), "unicode", "東京"))
	for _, version := range []int{FormatV2, FormatV4} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			path := writeFormatFixture(t, version, series)
			r, err := NewFileReader(path, DecodePostingsRaw)
			require.NoError(t, err)
			defer r.Close()
			require.Equal(t, version, r.Version())
			names, err := r.LabelNames(ctx)
			require.NoError(t, err)
			require.Equal(t, []string{"__name__", "edge", "instance", "unicode", "zero\x00", "zone"}, names)
			if version == FormatV4 {
				require.NotEmpty(t, r.paged.groups["instance"].prefix)
			}
			symbolSet := map[string]struct{}{}
			for _, ls := range series {
				ls.Range(func(l labels.Label) { symbolSet[l.Name] = struct{}{}; symbolSet[l.Value] = struct{}{} })
			}
			it := r.Symbols()
			count := 0
			for it.Next() {
				_, ok := symbolSet[it.At()]
				require.True(t, ok)
				count++
			}
			require.NoError(t, it.Err())
			require.Len(t, symbolSet, count)
			for _, name := range names {
				values := map[string]struct{}{}
				for _, ls := range series {
					ls.Range(func(l labels.Label) {
						if l.Name == name {
							values[l.Value] = struct{}{}
						}
					})
				}
				want := make([]string, 0, len(values))
				for v := range values {
					want = append(want, v)
				}
				slices.Sort(want)
				got, err := r.SortedLabelValues(ctx, name, nil)
				require.NoError(t, err)
				require.Equal(t, want, got)
				for _, limit := range []int{1, 31, 32, 33, 128, 129, 1000} {
					got, err := r.LabelValues(ctx, name, &storage.LabelHints{Limit: limit})
					require.NoError(t, err)
					require.Equal(t, want[:min(limit, len(want))], got)
				}
				for _, tc := range []struct {
					startAfter string
					limit      int
				}{
					{"", 0},
					{"!", 0},
					{"prefix-", 5},
					{want[0], 0},
					{want[0], 3},
					{want[len(want)/2], 0},
					{want[len(want)/2], 2},
					{want[len(want)-1], 0},
					{want[len(want)-1] + "z", 3},
					{"\xff", 3},
				} {
					idx := 0
					if tc.startAfter != "" {
						idx = sort.SearchStrings(want, tc.startAfter)
						if idx < len(want) && want[idx] == tc.startAfter {
							idx++
						}
					}
					expected := want[idx:]
					if tc.limit > 0 && len(expected) > tc.limit {
						expected = expected[:tc.limit]
					}
					got, err := r.LabelValues(ctx, name, &storage.LabelHints{StartAfter: tc.startAfter, Limit: tc.limit})
					require.NoError(t, err)
					if len(expected) == 0 {
						require.Empty(t, got)
					} else {
						require.Equal(t, expected, got)
					}
				}
				for _, v := range want {
					p, err := r.Postings(ctx, name, v)
					require.NoError(t, err)
					found := 0
					for p.Next() {
						var sb labels.ScratchBuilder
						var cs []chunks.Meta
						require.NoError(t, r.Series(p.At(), &sb, &cs))
						require.Equal(t, v, sb.Labels().Get(name))
						require.Len(t, cs, 1)
						found++
					}
					require.NoError(t, p.Err())
					require.Positive(t, found)
				}
				for _, q := range []string{"!missing", "prefix-000128x", "prefix-000999", "zzzz"} {
					p, err := r.Postings(ctx, name, q)
					require.NoError(t, err)
					require.False(t, p.Next())
					require.NoError(t, p.Err())
				}
				p, err := r.Postings(ctx, name, want[len(want)-1], want[0], want[0])
				require.NoError(t, err)
				refs, err := ExpandPostings(p)
				require.NoError(t, err)
				require.NotEmpty(t, refs)
				require.True(t, slices.IsSorted(refs))
				require.Equal(t, slices.Compact(slices.Clone(refs)), refs)
				matched := r.PostingsForLabelMatching(ctx, name, func(v string) bool { return strings.HasSuffix(v, "0") })
				for matched.Next() {
					var sb labels.ScratchBuilder
					require.NoError(t, r.Series(matched.At(), &sb, nil))
					require.True(t, strings.HasSuffix(sb.Labels().Get(name), "0"))
				}
				require.NoError(t, matched.Err())
				all := r.PostingsForAllLabelValues(ctx, name)
				require.True(t, all.Next())
				require.NoError(t, all.Err())
			}
			ranges, err := r.PostingsRanges()
			require.NoError(t, err)
			require.Contains(t, ranges, labels.Label{Name: "instance", Value: "prefix-000128"})
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if version == FormatV4 {
				_, err = r.Postings(canceled, "instance", "prefix-000001")
				require.ErrorIs(t, err, context.Canceled)
				_, err = r.LabelValues(canceled, "instance", nil)
				require.ErrorIs(t, err, context.Canceled)
				p := r.PostingsForAllLabelValues(canceled, "instance")
				require.False(t, p.Next())
				require.ErrorIs(t, p.Err(), context.Canceled)
			}
			p, err := r.Postings(ctx, "", "")
			require.NoError(t, err)
			refs, err := ExpandPostings(p)
			require.NoError(t, err)
			require.Len(t, refs, len(series))
			p, err = r.Postings(ctx, "instance", "prefix-000128")
			require.NoError(t, err)
			names, err = r.LabelNamesFor(ctx, p)
			require.NoError(t, err)
			require.Equal(t, []string{"__name__", "instance", "zone"}, names)
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					for range 10 {
						p, e := r.Postings(ctx, "instance", "prefix-000128")
						if e != nil {
							t.Error(e)
							return
						}
						if !p.Next() {
							t.Error("missing postings")
						}
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestIndexV4Empty(t *testing.T) {
	ctx := t.Context()
	for _, version := range []int{FormatV2, FormatV4} {
		path := writeFormatFixture(t, version, nil)
		r, err := NewFileReader(path, DecodePostingsRaw)
		require.NoError(t, err)
		names, err := r.LabelNames(ctx)
		require.NoError(t, err)
		require.Empty(t, names)
		it := r.Symbols()
		require.False(t, it.Next())
		require.NoError(t, it.Err())
		require.NoError(t, r.Close())
	}

	// The V4 format allows an empty index to omit ("", "") and store zero directory groups.
	t.Run("v4-zero-groups", func(t *testing.T) {
		var buf encoding.Encbuf
		buf.PutBE32(MagicIndex)
		buf.PutByte(FormatV4)

		symbolsOff := uint64(buf.Len())
		buf.PutBE64(4) // Payload length: count only.
		buf.PutBE32(0) // Symbol count.
		buf.PutBE32(crc32.Checksum(buf.Get()[symbolsOff+8:], castagnoliTable))
		symDirStart := buf.Len()
		buf.PutBE32(4) // Sample directory payload length: interval only.
		buf.PutBE32(symbolFactor)
		buf.PutBE32(crc32.Checksum(buf.Get()[symDirStart+4:], castagnoliTable))

		seriesOff := uint64(buf.Len())
		postingsOff := seriesOff
		postingsTableOff := postingsOff

		dirOff := postingsTableOff + pagedTableHeaderSize
		headerStart := buf.Len()
		buf.PutString(pagedTableMagic)
		buf.PutBE64(dirOff)
		buf.PutBE64(8) // 4-byte zero group count + 4-byte CRC.
		buf.PutBE32(crc32.Checksum(buf.Get()[headerStart:], castagnoliTable))

		dirStart := buf.Len()
		buf.PutBE32(0) // Zero label groups.
		buf.PutBE32(crc32.Checksum(buf.Get()[dirStart:], castagnoliTable))

		tocStart := buf.Len()
		buf.PutBE64(symbolsOff)
		buf.PutBE64(seriesOff)
		buf.PutBE64(postingsOff)
		buf.PutBE64(postingsTableOff)
		buf.PutBE64(postingsOff)
		buf.PutBE64(postingsTableOff)
		buf.PutBE32(crc32.Checksum(buf.Get()[tocStart:], castagnoliTable))

		raw := realByteSlice(buf.Get())
		r, err := NewReader(raw, DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })

		names, err := r.LabelNames(ctx)
		require.NoError(t, err)
		require.Empty(t, names)
		vals, err := r.LabelValues(ctx, "a", nil)
		require.NoError(t, err)
		require.Empty(t, vals)
		p, err := r.Postings(ctx, "", "")
		require.NoError(t, err)
		require.False(t, p.Next())
		require.NoError(t, p.Err())
		ranges, err := r.PostingsRanges()
		require.NoError(t, err)
		require.Empty(t, ranges)

		entries := 0
		require.NoError(t, ReadPostingsOffsetTable(raw, postingsTableOff, func(_, _ []byte, _ uint64, _ int) error {
			entries++
			return nil
		}))
		require.Zero(t, entries)
	})
}

func TestIndexV4Corruption(t *testing.T) {
	var series []labels.Labels
	for i := range 256 {
		series = append(series, labels.FromStrings("x", fmt.Sprintf("v%05d", i)))
	}
	path := writeFormatFixture(t, FormatV4, series)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	toc, err := NewTOCFromByteSlice(realByteSlice(data))
	require.NoError(t, err)
	root := binary.BigEndian.Uint64(data[toc.PostingsTable+8:])
	for _, at := range []uint64{toc.Symbols, toc.Symbols + 8, toc.PostingsTable, root, toc.PostingsTable + pagedTableHeaderSize} {
		t.Run(strconv.FormatUint(at, 10), func(t *testing.T) {
			bad := slices.Clone(data)
			bad[at] ^= 255
			r, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
			if at == toc.PostingsTable+pagedTableHeaderSize {
				require.NoError(t, err)
				_, err = r.Postings(context.Background(), "", "")
				require.Error(t, err)
				require.NoError(t, r.Close())
			} else {
				require.Error(t, err)
			}
		})
	}
	// Directory bounds are checked even when a corrupted directory has a valid checksum.
	rootSize := binary.BigEndian.Uint64(data[toc.PostingsTable+16:])
	d := encoding.Decbuf{B: data[root : root+rootSize-4]}
	_ = d.Be32()
	_ = d.UvarintStr()
	_ = d.UvarintStr()
	_ = d.Be32()
	_ = d.Be64()
	_ = d.Be32()
	_ = d.Be32()
	firstOffsetAt := root + rootSize - 4 - uint64(d.Len())
	for _, offset := range []uint64{0, toc.PostingsTable, math.MaxUint64} {
		t.Run(fmt.Sprintf("directory-postings-bound-%d", offset), func(t *testing.T) {
			bad := slices.Clone(data)
			binary.BigEndian.PutUint64(bad[firstOffsetAt:], offset)
			binary.BigEndian.PutUint32(bad[root+rootSize-4:], crc32.Checksum(bad[root:root+rootSize-4], castagnoliTable))
			_, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
			require.EqualError(t, err, "read paged postings: invalid postings page bounds")
		})
	}
	t.Run("directory-page-disagreement", func(t *testing.T) {
		bad := slices.Clone(data)
		binary.BigEndian.PutUint64(bad[firstOffsetAt:], binary.BigEndian.Uint64(data[firstOffsetAt:])+4)
		binary.BigEndian.PutUint32(bad[root+rootSize-4:], crc32.Checksum(bad[root:root+rootSize-4], castagnoliTable))
		r, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
		require.NoError(t, err)
		_, err = r.Postings(t.Context(), "", "")
		require.EqualError(t, err, "postings offsets do not match page bounds")
		require.NoError(t, r.Close())
	})
	t.Run("invalid-directory-magic", func(t *testing.T) {
		bad := slices.Clone(data)
		copy(bad[toc.PostingsTable:], "PPOT0001")
		binary.BigEndian.PutUint32(bad[toc.PostingsTable+24:], crc32.Checksum(bad[toc.PostingsTable:toc.PostingsTable+24], castagnoliTable))
		_, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
		require.EqualError(t, err, "read paged postings: invalid paged postings header")
	})
	for _, size := range []int{0, 4, HeaderLen, len(data) - 1} {
		_, err := NewReader(realByteSlice(data[:size]), DecodePostingsRaw)
		require.Error(t, err)
	}
	// A wide length must not wrap to a small, apparently valid symbol section.
	bad := slices.Clone(data)
	binary.BigEndian.PutUint64(bad[toc.Symbols:], 1<<32+binary.BigEndian.Uint64(data[toc.Symbols:]))
	_, err = NewReader(realByteSlice(bad), DecodePostingsRaw)
	require.Error(t, err)
	// A correctly checksummed malformed page must return an error, never panic.
	page := toc.PostingsTable + pagedTableHeaderSize
	r, err := NewReader(realByteSlice(data), DecodePostingsRaw)
	require.NoError(t, err)
	size := uint64(r.paged.groups[""].pages[0].size)
	require.NoError(t, r.Close())
	for _, field := range []uint64{0, 4, 16, 20} {
		bad := slices.Clone(data)
		binary.BigEndian.PutUint32(bad[page+field:], math.MaxUint32)
		binary.BigEndian.PutUint32(bad[page+size-4:], crc32.Checksum(bad[page:page+size-4], castagnoliTable))
		r, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
		require.NoError(t, err)
		_, err = r.Postings(context.Background(), "", "")
		require.Error(t, err)
		require.NoError(t, r.Close())
	}

	// Verify fused value/prefix/offset/delta/routing checks on a multi-page group
	// with a non-empty common prefix ("v00").
	r, err = NewReader(realByteSlice(data), DecodePostingsRaw)
	require.NoError(t, err)
	xGroup := r.paged.groups["x"]
	require.Equal(t, "v00", xGroup.prefix)
	xPage := &xGroup.pages[1]
	xOff, xSize, xCount := xPage.offset, uint64(xPage.size), xPage.count
	require.NoError(t, r.Close())
	xWidth := int(data[xOff+16])
	require.Equal(t, 2, xWidth)
	startsOff := xOff + 20
	deltasOff := startsOff + uint64(4*(xCount+1))
	valuesOff := deltasOff + uint64(xWidth*xCount)
	for _, tc := range []struct {
		name    string
		mutate  func(bad []byte)
		wantErr string
	}{
		{
			name: "last-start-mismatch",
			mutate: func(bad []byte) {
				binary.BigEndian.PutUint32(bad[startsOff+uint64(4*xCount):], binary.BigEndian.Uint32(bad[startsOff+uint64(4*xCount):])-1)
			},
			wantErr: "invalid postings value offsets",
		},
		{
			name: "first-start-out-of-bounds",
			mutate: func(bad []byte) {
				binary.BigEndian.PutUint32(bad[startsOff+4:], math.MaxUint32)
			},
			wantErr: "invalid postings value offsets",
		},
		{
			name: "first-entry-prefix-mismatch",
			mutate: func(bad []byte) {
				bad[valuesOff] = 'z'
			},
			wantErr: "unsorted postings values",
		},
		{
			name: "first-entry-shorter-than-prefix",
			mutate: func(bad []byte) {
				binary.BigEndian.PutUint32(bad[startsOff+4:], 1)
			},
			wantErr: "unsorted postings values",
		},
		{
			name: "interior-start-out-of-bounds",
			mutate: func(bad []byte) {
				binary.BigEndian.PutUint32(bad[startsOff+8:], math.MaxUint32)
			},
			wantErr: "invalid postings value offsets",
		},
		{
			name: "interior-start-decreasing",
			mutate: func(bad []byte) {
				firstEnd := binary.BigEndian.Uint32(bad[startsOff+4:])
				binary.BigEndian.PutUint32(bad[startsOff+8:], firstEnd-1)
			},
			wantErr: "invalid postings value offsets",
		},
		{
			name: "prefix-mismatch",
			mutate: func(bad []byte) {
				// Break the shared "v00" prefix on the second entry while keeping offsets valid.
				second := binary.BigEndian.Uint32(bad[startsOff+4:])
				bad[valuesOff+uint64(second)] = 'z'
			},
			wantErr: "unsorted postings values",
		},
		{
			name: "entry-shorter-than-prefix",
			mutate: func(bad []byte) {
				second := binary.BigEndian.Uint32(bad[startsOff+4:])
				binary.BigEndian.PutUint32(bad[startsOff+8:], second+1)
			},
			wantErr: "unsorted postings values",
		},
		{
			name: "duplicate-suffix",
			mutate: func(bad []byte) {
				// Copy the first entry's value bytes over the second entry so suffixes are equal.
				first := binary.BigEndian.Uint32(bad[startsOff:])
				second := binary.BigEndian.Uint32(bad[startsOff+4:])
				third := binary.BigEndian.Uint32(bad[startsOff+8:])
				copy(bad[valuesOff+uint64(second):valuesOff+uint64(third)], bad[valuesOff+uint64(first):valuesOff+uint64(second)])
			},
			wantErr: "unsorted postings values",
		},
		{
			name: "delta-gap-too-small",
			mutate: func(bad []byte) {
				binary.BigEndian.PutUint16(bad[deltasOff+2:], 4)
			},
			wantErr: "postings offsets do not match page bounds",
		},
		{
			name: "final-delta-exceeds-page-end",
			mutate: func(bad []byte) {
				binary.BigEndian.PutUint16(bad[deltasOff+uint64(2*(xCount-1)):], math.MaxUint16)
			},
			wantErr: "postings offset outside postings section",
		},
		{
			name: "routing-fence-mismatch",
			mutate: func(bad []byte) {
				// Perturb the last byte of the final entry's suffix without breaking ordering.
				lastEnd := binary.BigEndian.Uint32(bad[startsOff+uint64(4*xCount):])
				bad[valuesOff+uint64(lastEnd)-1] = 'z'
			},
			wantErr: "postings page does not match routing",
		},
		{
			name: "lower-routing-fence-equal",
			mutate: func(bad []byte) {
				// Overwrite the first entry ("v00032") with the previous page's end ("v00031")
				// while keeping prefix, ordering, and upper routing fence valid.
				firstEnd := binary.BigEndian.Uint32(bad[startsOff+4:])
				copy(bad[valuesOff:valuesOff+uint64(firstEnd)], "v00031")
			},
			wantErr: "postings page does not match routing",
		},
	} {
		t.Run("prefixed-page/"+tc.name, func(t *testing.T) {
			bad := slices.Clone(data)
			tc.mutate(bad)
			binary.BigEndian.PutUint32(bad[xOff+xSize-4:], crc32.Checksum(bad[xOff:xOff+xSize-4], castagnoliTable))
			r, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
			require.NoError(t, err)
			defer r.Close()
			_, err = r.Postings(t.Context(), "x", "v00032")
			require.EqualError(t, err, tc.wantErr)
		})
	}

	// Verify fused value/offset/routing checks on a multi-page group with an empty
	// common prefix (the prefixLen == 0 path in loadPage).
	unprefixedSeries := make([]labels.Labels, 0, 64)
	for i := range 32 {
		unprefixedSeries = append(unprefixedSeries, labels.FromStrings("y", fmt.Sprintf("a%04d", i)))
	}
	for i := range 32 {
		unprefixedSeries = append(unprefixedSeries, labels.FromStrings("y", fmt.Sprintf("b%04d", i+32)))
	}
	uData, err := os.ReadFile(writeFormatFixture(t, FormatV4, unprefixedSeries))
	require.NoError(t, err)
	r, err = NewReader(realByteSlice(uData), DecodePostingsRaw)
	require.NoError(t, err)
	yGroup := r.paged.groups["y"]
	require.Empty(t, yGroup.prefix)
	require.Len(t, yGroup.pages, 2)
	yPage := &yGroup.pages[1]
	yOff, ySize, yCount := yPage.offset, uint64(yPage.size), yPage.count
	require.NoError(t, r.Close())
	yWidth := int(uData[yOff+16])
	yStartsOff := yOff + 20
	yValuesOff := yStartsOff + uint64(4*(yCount+1)) + uint64(yWidth*yCount)
	for _, tc := range []struct {
		name    string
		mutate  func(bad []byte)
		wantErr string
	}{
		{
			name: "interior-start-out-of-bounds",
			mutate: func(bad []byte) {
				binary.BigEndian.PutUint32(bad[yStartsOff+8:], math.MaxUint32)
			},
			wantErr: "invalid postings value offsets",
		},
		{
			name: "interior-start-decreasing",
			mutate: func(bad []byte) {
				firstEnd := binary.BigEndian.Uint32(bad[yStartsOff+4:])
				binary.BigEndian.PutUint32(bad[yStartsOff+8:], firstEnd-1)
			},
			wantErr: "invalid postings value offsets",
		},
		{
			name: "duplicate-value",
			mutate: func(bad []byte) {
				first := binary.BigEndian.Uint32(bad[yStartsOff:])
				second := binary.BigEndian.Uint32(bad[yStartsOff+4:])
				third := binary.BigEndian.Uint32(bad[yStartsOff+8:])
				copy(bad[yValuesOff+uint64(second):yValuesOff+uint64(third)], bad[yValuesOff+uint64(first):yValuesOff+uint64(second)])
			},
			wantErr: "unsorted postings values",
		},
		{
			name: "out-of-order-value",
			mutate: func(bad []byte) {
				second := binary.BigEndian.Uint32(bad[yStartsOff+4:])
				third := binary.BigEndian.Uint32(bad[yStartsOff+8:])
				copy(bad[yValuesOff+uint64(second):yValuesOff+uint64(third)], "b0031")
			},
			wantErr: "unsorted postings values",
		},
		{
			name: "lower-routing-fence-equal",
			mutate: func(bad []byte) {
				firstEnd := binary.BigEndian.Uint32(bad[yStartsOff+4:])
				copy(bad[yValuesOff:yValuesOff+uint64(firstEnd)], "a0031")
			},
			wantErr: "postings page does not match routing",
		},
	} {
		t.Run("unprefixed-page/"+tc.name, func(t *testing.T) {
			bad := slices.Clone(uData)
			tc.mutate(bad)
			binary.BigEndian.PutUint32(bad[yOff+ySize-4:], crc32.Checksum(bad[yOff:yOff+ySize-4], castagnoliTable))
			r, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
			require.NoError(t, err)
			defer r.Close()
			_, err = r.Postings(t.Context(), "y", "b0032")
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestValidatePostingsDeltas(t *testing.T) {
	encode := func(width int, vals ...uint64) []byte {
		b := make([]byte, len(vals)*width)
		for i, v := range vals {
			for j := range width {
				b[i*width+j] = byte(v >> ((width - 1 - j) * 8))
			}
		}
		return b
	}

	for _, width := range []int{1, 2, 4, 8} {
		for _, tc := range []struct {
			name     string
			vals     []uint64
			maxDelta uint64
			wantErr  string
		}{
			{name: "valid-single", vals: []uint64{0}, maxDelta: 0},
			{name: "valid-multi", vals: []uint64{0, 8, 24}, maxDelta: 24},
			{name: "nonzero-first", vals: []uint64{8, 16}, maxDelta: 32, wantErr: "postings offsets do not match page bounds"},
			{name: "gap-below-8", vals: []uint64{0, 7}, maxDelta: 32, wantErr: "postings offsets do not match page bounds"},
			{name: "decreasing", vals: []uint64{0, 16, 8}, maxDelta: 32, wantErr: "postings offsets do not match page bounds"},
			{name: "exceeds-max-delta", vals: []uint64{0, 8, 25}, maxDelta: 24, wantErr: "postings offset outside postings section"},
		} {
			t.Run(fmt.Sprintf("width=%d/%s", width, tc.name), func(t *testing.T) {
				err := validatePostingsDeltas(encode(width, tc.vals...), len(tc.vals), width, tc.maxDelta)
				if tc.wantErr == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.wantErr)
				}
			})
		}
	}
}

func TestIndexV4Compatibility(t *testing.T) {
	series := []labels.Labels{labels.FromStrings("a", "b")}
	path := writeFormatFixture(t, 0, series)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, byte(FormatV2), data[4])
	path2 := writeFormatFixture(t, FormatV2, series)
	explicit, err := os.ReadFile(path2)
	require.NoError(t, err)
	require.Equal(t, data, explicit)
	data[4] = FormatV3
	r, err := NewReader(realByteSlice(data), DecodePostingsRaw)
	require.NoError(t, err)
	p, err := r.Postings(context.Background(), "a", "b")
	require.NoError(t, err)
	require.True(t, p.Next())
	require.NoError(t, r.Close())
	for _, version := range []int{FormatV1, FormatV3, 5} {
		_, err := NewWriterWithOptions(context.Background(), path, WriterOptions{FormatVersion: version})
		require.Error(t, err)
	}
	unchanged, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, explicit, unchanged)
}

func TestIndexV4CustomPostingsDecoder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index")
	w, err := NewWriterWithOptions(context.Background(), path, WriterOptions{FormatVersion: FormatV4, PostingsEncoder: func(e *encoding.Encbuf, refs []uint32) error { e.PutByte(42); return EncodePostingsRaw(e, refs) }})
	require.NoError(t, err)
	require.NoError(t, w.AddSymbol("a"))
	require.NoError(t, w.AddSymbol("b"))
	require.NoError(t, w.AddSeries(0, labels.FromStrings("a", "b")))
	require.NoError(t, w.Close())
	r, err := NewFileReader(path, func(d encoding.Decbuf) (int, Postings, error) {
		if d.Byte() != 42 {
			return 0, nil, errors.New("missing custom prefix")
		}
		return DecodePostingsRaw(d)
	})
	require.NoError(t, err)
	defer r.Close()
	p, err := r.Postings(context.Background(), "a", "b")
	require.NoError(t, err)
	require.True(t, p.Next())
	require.NoError(t, p.Err())
}

func FuzzIndexV4Page(f *testing.F) {
	// Use a 3-page prefixed fixture and fuzz the middle page so both lower and upper
	// routing fences and prefix stripping are exercised.
	series := make([]labels.Labels, 80)
	for i := range series {
		series[i] = labels.FromStrings("pod", fmt.Sprintf("pod-%03d", i))
	}
	path := writeFormatFixture(f, FormatV4, series)
	original, err := os.ReadFile(path)
	require.NoError(f, err)
	r, err := NewReader(realByteSlice(original), DecodePostingsRaw)
	require.NoError(f, err)
	group := r.paged.groups["pod"]
	require.Len(f, group.pages, 3)
	require.Equal(f, "pod-0", group.prefix)
	page := &group.pages[1]
	off, size := int(page.offset), int(page.size)
	require.NoError(f, r.Close())
	f.Add(slices.Clone(original[off : off+size-4]))
	f.Fuzz(func(t *testing.T, payload []byte) {
		if len(payload) > size-4 {
			return
		}
		data := slices.Clone(original)
		clear(data[off : off+size-4])
		copy(data[off:], payload)
		binary.BigEndian.PutUint32(data[off+size-4:], crc32.Checksum(data[off:off+size-4], castagnoliTable))
		reader, err := NewReader(realByteSlice(data), DecodePostingsRaw)
		if err != nil {
			return
		}
		defer reader.Close()
		ctx := t.Context()
		_, _ = reader.LabelValues(ctx, "pod", nil)
		_, _ = reader.LabelValues(ctx, "pod", &storage.LabelHints{StartAfter: "pod-031", Limit: 5})
		for _, v := range []string{"pod-040", "pod-040x", "other"} {
			p, err := reader.Postings(ctx, "pod", v)
			if err == nil {
				for p.Next() {
				}
				_ = p.Err()
			}
		}
		mp := reader.PostingsForLabelMatching(ctx, "pod", func(v string) bool { return strings.HasSuffix(v, "0") })
		for mp.Next() {
		}
		_ = mp.Err()
		_, _ = reader.PostingsRanges()
	})
}

func TestIndexV4LargeTables(t *testing.T) {
	if os.Getenv("PROMETHEUS_TEST_V4_LARGE") != "1" {
		t.Skip("Set PROMETHEUS_TEST_V4_LARGE=1; this test writes about 9 GB and needs several GB of RAM.")
	}
	const count = 66000
	prefix := strings.Repeat("x", 65520)
	value := func(i int) string { return fmt.Sprintf("%s%016x", prefix, i) }
	path := filepath.Join(t.TempDir(), "index")
	w, err := NewWriterWithOptions(context.Background(), path, WriterOptions{FormatVersion: FormatV4})
	require.NoError(t, err)
	require.NoError(t, w.AddSymbol("x"))
	for i := range count {
		require.NoError(t, w.AddSymbol(value(i)))
	}
	t.Log("Symbols written; writing series.")
	for i := range count {
		require.NoError(t, w.AddSeries(storage.SeriesRef(i), labels.FromStrings("x", value(i))))
	}
	t.Log("Series written; finishing postings and directory.")
	require.NoError(t, w.Close())
	w = nil
	runtime.GC()
	mapped, err := fileutil.OpenMmapFile(path)
	require.NoError(t, err)
	defer mapped.Close()
	data := realByteSlice(mapped.Bytes())
	toc, err := NewTOCFromByteSlice(data)
	require.NoError(t, err)
	symbolSize := binary.BigEndian.Uint64(data.Range(int(toc.Symbols), int(toc.Symbols)+8))
	postingsSize := uint64(data.Len()-indexTOCLen) - toc.PostingsTable
	require.Greater(t, symbolSize, uint64(math.MaxUint32))
	require.Greater(t, postingsSize, uint64(math.MaxUint32))
	t.Logf("index_bytes=%d symbol_payload_bytes=%d postings_table_bytes=%d", data.Len(), symbolSize, postingsSize)
	r, err := NewFileReader(path, DecodePostingsRaw)
	require.NoError(t, err)
	defer r.Close()
	for _, i := range []int{0, 32768, 65999} {
		p, err := r.Postings(context.Background(), "x", value(i))
		require.NoError(t, err)
		require.True(t, p.Next())
		var sb labels.ScratchBuilder
		require.NoError(t, r.Series(p.At(), &sb, nil))
		require.Equal(t, value(i), sb.Labels().Get("x"))
		require.False(t, p.Next())
		require.NoError(t, p.Err())
	}
	values, err := r.LabelValues(context.Background(), "x", nil)
	require.NoError(t, err)
	require.Len(t, values, count)
	require.Equal(t, value(count-1), values[count-1])
	it := r.Symbols()
	n := 0
	for it.Next() {
		n++
	}
	require.NoError(t, it.Err())
	require.Equal(t, count+1, n)
}

func TestIndexV4ConcurrentFirstRead(t *testing.T) {
	var series []labels.Labels
	for i := range 257 {
		series = append(series, labels.FromStrings("x", fmt.Sprintf("v%05d", i)))
	}
	path := writeFormatFixture(t, FormatV4, series)
	r, err := NewFileReader(path, DecodePostingsRaw)
	require.NoError(t, err)
	defer r.Close()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		wg.Go(func() {
			<-start
			p, err := r.Postings(context.Background(), "x", "v00128")
			if err != nil {
				t.Error(err)
				return
			}
			if !p.Next() {
				t.Error("missing postings")
			}
			if err = p.Err(); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
}

func FuzzIndexV4Directory(f *testing.F) {
	// Use a 3-page prefixed fixture and splice arbitrary-length directory payloads
	// (patching the PPOT0002 header length/CRC and re-appending the TOC) so zero-group,
	// multi-page, and variable-length framing paths are all exercised.
	series := make([]labels.Labels, 80)
	for i := range series {
		series[i] = labels.FromStrings("pod", fmt.Sprintf("pod-%03d", i))
	}
	path := writeFormatFixture(f, FormatV4, series)
	original, err := os.ReadFile(path)
	require.NoError(f, err)
	toc, err := NewTOCFromByteSlice(realByteSlice(original))
	require.NoError(f, err)
	off := int(binary.BigEndian.Uint64(original[toc.PostingsTable+8:]))
	size := int(binary.BigEndian.Uint64(original[toc.PostingsTable+16:]))
	require.Equal(f, len(original)-indexTOCLen, off+size)
	trailer := slices.Clone(original[len(original)-indexTOCLen:])
	f.Add(slices.Clone(original[off : off+size-4]))
	f.Fuzz(func(t *testing.T, payload []byte) {
		if len(payload) > 8192 {
			return
		}
		data := make([]byte, 0, off+len(payload)+4+indexTOCLen)
		data = append(data, original[:off]...)
		data = append(data, payload...)
		data = binary.BigEndian.AppendUint32(data, crc32.Checksum(payload, castagnoliTable))
		data = append(data, trailer...)
		hdr := data[toc.PostingsTable : toc.PostingsTable+pagedTableHeaderSize]
		binary.BigEndian.PutUint64(hdr[16:24], uint64(len(payload)+4))
		binary.BigEndian.PutUint32(hdr[24:28], crc32.Checksum(hdr[:24], castagnoliTable))
		bs := realByteSlice(data)
		_ = ReadPostingsOffsetTable(bs, toc.PostingsTable, func(_, _ []byte, _ uint64, _ int) error {
			return nil
		})
		reader, err := NewReader(bs, DecodePostingsRaw)
		if err != nil {
			return
		}
		defer reader.Close()
		ctx := t.Context()
		names, err := reader.LabelNames(ctx)
		if err != nil {
			return
		}
		for _, name := range names {
			_, _ = reader.LabelValues(ctx, name, nil)
			_, _ = reader.LabelValues(ctx, name, &storage.LabelHints{StartAfter: "pod-031", Limit: 5})
			p, err := reader.Postings(ctx, name, "pod-040")
			if err == nil {
				for p.Next() {
				}
				_ = p.Err()
			}
			mp := reader.PostingsForLabelMatching(ctx, name, func(v string) bool { return strings.HasSuffix(v, "0") })
			for mp.Next() {
			}
			_ = mp.Err()
		}
		_, _ = reader.PostingsRanges()
	})
}

func TestIndexV4PostingsPageBounds(t *testing.T) {
	var series []labels.Labels
	for i := range 300 {
		series = append(series, labels.FromStrings("cluster", "prod", "pod", fmt.Sprintf("pod-%04d", i)))
	}
	path := writeFormatFixture(t, FormatV4, series)
	r, err := NewFileReader(path, DecodePostingsRaw)
	require.NoError(t, err)
	defer r.Close()
	names := []string{"", "cluster", "pod"}
	previousEnd := uint64(0)
	for _, name := range names {
		pages := r.paged.groups[name].pages
		for pi := range pages {
			p := &pages[pi]
			require.Nil(t, p.data)
			require.Greater(t, p.postingsEnd, p.postingsStart)
			if previousEnd != 0 {
				require.Equal(t, previousEnd, p.postingsStart)
			}
			previousEnd = p.postingsEnd
		}
	}
	require.Equal(t, r.toc.PostingsTable, previousEnd)
	ranges, err := r.PostingsRanges()
	require.NoError(t, err)
	for _, name := range names {
		for pi := range r.paged.groups[name].pages {
			p, err := r.paged.load(r.paged.groups[name], pi)
			require.NoError(t, err)
			first := ranges[labels.Label{Name: name, Value: p.value(0)}]
			last := ranges[labels.Label{Name: name, Value: p.value(p.count - 1)}]
			require.Equal(t, uint64(first.Start)-4, p.postingsStart)
			require.Equal(t, uint64(last.End)+4, p.postingsEnd)
		}
	}
}

func TestReader_V4TOCBoundsAndFinalPostings(t *testing.T) {
	const padding = 8
	path := filepath.Join(t.TempDir(), "index")
	// Reserve room in the final frame so we can turn it into top-level padding
	// without relocating the pages or their absolute directory offsets.
	rawLen := 0
	lists := 0
	w, err := NewWriterWithOptions(t.Context(), path, WriterOptions{FormatVersion: FormatV4, PostingsEncoder: func(e *encoding.Encbuf, refs []uint32) error {
		if err := EncodePostingsRaw(e, refs); err != nil {
			return err
		}
		lists++
		if lists == 2 { // The ordinary list follows all-series in key order.
			rawLen = e.Len()
			e.PutBytes(make([]byte, padding))
		}
		return nil
	}})
	require.NoError(t, err)
	ls := labels.FromStrings("a", "b")
	require.NoError(t, w.AddSymbol("a"))
	require.NoError(t, w.AddSymbol("b"))
	require.NoError(t, w.AddSeries(0, ls))
	require.NoError(t, w.Close())
	require.Equal(t, 2, lists)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	toc, err := NewTOCFromByteSlice(realByteSlice(data))
	require.NoError(t, err)
	require.Equal(t, toc.Postings, toc.LabelIndices)
	require.Equal(t, toc.PostingsTable, toc.LabelIndicesTable)
	require.Less(t, toc.Series, toc.Postings)
	end := int(toc.PostingsTable)
	frameStart := end - 4 - rawLen - padding - crc32.Size
	frame := data[frameStart:end]
	require.EqualValues(t, rawLen+padding, binary.BigEndian.Uint32(frame))
	binary.BigEndian.PutUint32(frame, uint32(rawLen))
	binary.BigEndian.PutUint32(frame[4+rawLen:], crc32.Checksum(frame[4:4+rawLen], castagnoliTable))
	clear(frame[4+rawLen+crc32.Size:])

	for _, tc := range []struct {
		name              string
		series            uint64
		labelIndices      uint64
		labelIndicesTable uint64
		errContains       string
	}{
		{"valid", toc.Series, toc.Postings, toc.PostingsTable, ""},
		{"series past postings", toc.Postings + 1, toc.Postings, toc.PostingsTable, "invalid V4 section bounds"},
		{"zero label indices", toc.Series, 0, toc.PostingsTable, "invalid V4 label indices offset"},
		{"label indices before postings", toc.Series, toc.Series, toc.PostingsTable, "invalid V4 label indices offset"},
		{"label indices past postings", toc.Series, toc.Postings + 1, toc.PostingsTable, "invalid V4 label indices offset"},
		{"zero label indices table", toc.Series, toc.Postings, 0, "invalid V4 label indices table offset"},
		{"label indices table before padding", toc.Series, toc.Postings, toc.PostingsTable - padding, "invalid V4 label indices table offset"},
		{"label indices table past postings table", toc.Series, toc.Postings, toc.PostingsTable + 1, "invalid V4 label indices table offset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Recompute the TOC checksum so invalid cases exercise the TOC field checks.
			input := slices.Clone(data)
			trailer := input[len(input)-indexTOCLen:]
			binary.BigEndian.PutUint64(trailer[1*8:], tc.series)
			binary.BigEndian.PutUint64(trailer[2*8:], tc.labelIndices)
			binary.BigEndian.PutUint64(trailer[3*8:], tc.labelIndicesTable)
			binary.BigEndian.PutUint32(trailer[len(trailer)-crc32.Size:], crc32.Checksum(trailer[:len(trailer)-crc32.Size], castagnoliTable))
			r, err := NewReader(realByteSlice(input), DecodePostingsRaw)
			if tc.errContains != "" {
				require.ErrorContains(t, err, tc.errContains)
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			p, err := r.Postings(t.Context(), "a", "b")
			require.NoError(t, err)
			refs, err := ExpandPostings(p)
			require.NoError(t, err)
			require.Len(t, refs, 1)
			var got labels.ScratchBuilder
			require.NoError(t, r.Series(refs[0], &got, nil))
			require.True(t, labels.Equal(ls, got.Labels()))
			ranges, err := r.PostingsRanges()
			require.NoError(t, err)
			require.EqualValues(t, toc.PostingsTable-padding, ranges[labels.Label{Name: "a", Value: "b"}].End+crc32.Size)
			require.Equal(t, toc.PostingsTable, r.paged.groups["a"].pages[0].postingsEnd)
		})
	}

	t.Run("final list crosses postings table", func(t *testing.T) {
		// Extend the final list's declared length 1 byte into the postings-offset table.
		// Because the file continues well past end+1, NewDecbufAt alone would fail with
		// a checksum error; ErrInvalidSize proves the PostingsTable bound was enforced.
		input := slices.Clone(data)
		require.Less(t, end+1, len(input))
		binary.BigEndian.PutUint32(input[frameStart:], uint32(rawLen+padding+1))
		r, err := NewReader(realByteSlice(input), DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		_, err = r.Postings(t.Context(), "a", "b")
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
		_, err = r.PostingsRanges()
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})

	t.Run("nonfinal list crosses page bound", func(t *testing.T) {
		input := slices.Clone(data)
		r, err := NewReader(realByteSlice(input), DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })
		page := &r.paged.groups[""].pages[0]
		require.Less(t, page.postingsEnd, r.toc.PostingsTable)
		frame := input[page.postingsStart:]
		binary.BigEndian.PutUint32(frame, uint32(page.postingsEnd-page.postingsStart-8+1))
		_, err = r.Postings(t.Context(), "", "")
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
		_, err = r.PostingsRanges()
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})
}

func TestReader_V4SeriesBounds(t *testing.T) {
	ctx := t.Context()
	data, err := os.ReadFile(writeFormatFixture(t, FormatV4, []labels.Labels{labels.FromStrings("a", "b")}))
	require.NoError(t, err)
	toc, err := NewTOCFromByteSlice(realByteSlice(data))
	require.NoError(t, err)

	r, err := NewReader(realByteSlice(data), DecodePostingsRaw)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })

	p, err := r.Postings(ctx, "a", "b")
	require.NoError(t, err)
	refs, err := ExpandPostings(p)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	validRef := refs[0]

	for _, tc := range []struct {
		name string
		ref  storage.SeriesRef
	}{
		{name: "before series section", ref: 1},
		{name: "at or past postings section", ref: storage.SeriesRef((toc.Postings + seriesByteAlign - 1) / seriesByteAlign)},
		{name: "signed int64 wrap", ref: storage.SeriesRef(1 << 59)},
		{name: "uint64 multiplication wrap", ref: storage.SeriesRef(math.MaxUint64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sb labels.ScratchBuilder
			require.NotPanics(t, func() {
				err = r.Series(tc.ref, &sb, nil)
			})
			require.ErrorIs(t, err, encoding.ErrInvalidSize)

			require.NotPanics(t, func() {
				_, err = r.LabelNamesFor(ctx, NewListPostings([]storage.SeriesRef{tc.ref}))
			})
			require.ErrorIs(t, err, encoding.ErrInvalidSize)
		})
	}

	t.Run("series record crosses postings section", func(t *testing.T) {
		// Extend the series record's declared length 1 byte into the postings section.
		// ErrInvalidSize (instead of ErrInvalidChecksum) proves the [Series, Postings) bound fires.
		bad := slices.Clone(data)
		off := int(validRef) * seriesByteAlign
		origLen, n := binary.Uvarint(bad[off : off+binary.MaxVarintLen32])
		require.Positive(t, n)
		oversized := origLen + 1
		require.Equal(t, n, binary.PutUvarint(bad[off:], oversized))

		badReader, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, badReader.Close()) })

		var sb labels.ScratchBuilder
		require.ErrorIs(t, badReader.Series(validRef, &sb, nil), encoding.ErrInvalidSize)
		_, err = badReader.LabelNamesFor(ctx, NewListPostings([]storage.SeriesRef{validRef}))
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})

	t.Run("ReadPostingsOffsetTable enforces full-index TOC bounds", func(t *testing.T) {
		// Extending directory length into the trailing 52-byte TOC must be rejected.
		badDir := slices.Clone(data)
		dirSize := binary.BigEndian.Uint64(badDir[toc.PostingsTable+16:])
		binary.BigEndian.PutUint64(badDir[toc.PostingsTable+16:], dirSize+4)
		binary.BigEndian.PutUint32(badDir[toc.PostingsTable+24:], crc32.Checksum(badDir[toc.PostingsTable:toc.PostingsTable+24], castagnoliTable))
		err := ReadPostingsOffsetTable(realByteSlice(badDir), toc.PostingsTable, func(_, _ []byte, _ uint64, _ int) error {
			return nil
		})
		require.ErrorIs(t, err, encoding.ErrInvalidSize)

		// A postings offset pointing before TOC.Postings (into Symbols) must be rejected.
		badPosting := slices.Clone(data)
		root := binary.BigEndian.Uint64(badPosting[toc.PostingsTable+8:])
		rootSize := binary.BigEndian.Uint64(badPosting[toc.PostingsTable+16:])
		d := encoding.Decbuf{B: badPosting[root : root+rootSize-4]}
		_ = d.Be32()
		_ = d.UvarintStr()
		_ = d.UvarintStr()
		_ = d.Be32()
		_ = d.Be64()
		_ = d.Be32()
		_ = d.Be32()
		firstOffsetAt := root + rootSize - 4 - uint64(d.Len())
		binary.BigEndian.PutUint64(badPosting[firstOffsetAt:], toc.Symbols)
		binary.BigEndian.PutUint32(badPosting[root+rootSize-4:], crc32.Checksum(badPosting[root:root+rootSize-4], castagnoliTable))
		err = ReadPostingsOffsetTable(realByteSlice(badPosting), toc.PostingsTable, func(_, _ []byte, _ uint64, _ int) error {
			return nil
		})
		require.EqualError(t, err, "invalid postings page bounds")
	})

	t.Run("ReadPostingsOffsetTable rejects mismatched offset", func(t *testing.T) {
		err := ReadPostingsOffsetTable(realByteSlice(data), toc.PostingsTable+1, func(_, _ []byte, _ uint64, _ int) error {
			return nil
		})
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})

	t.Run("ReadPostingsOffsetTable rejects postings after postings table", func(t *testing.T) {
		input := slices.Clone(data)
		trailer := input[len(input)-indexTOCLen:]
		binary.BigEndian.PutUint64(trailer[4*8:], toc.PostingsTable+1)
		binary.BigEndian.PutUint32(trailer[len(trailer)-crc32.Size:], crc32.Checksum(trailer[:len(trailer)-crc32.Size], castagnoliTable))

		err := ReadPostingsOffsetTable(realByteSlice(input), toc.PostingsTable, func(_, _ []byte, _ uint64, _ int) error {
			return nil
		})
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
	})
}

func TestWriter_V4SeriesAndPostingsMembership(t *testing.T) {
	// Some series share a pair; an empty value and an absent label have
	// distinct postings. Include enough symbols to cross a sample boundary.
	var series []labels.Labels
	for i := range 48 {
		ls := labels.FromStrings("id", strconv.Itoa(i))
		if i%2 == 0 {
			ls = labels.FromStrings("id", strconv.Itoa(i), "zone", "")
		}
		series = append(series, ls)
	}
	slices.SortFunc(series, labels.Compare)
	data, err := os.ReadFile(writeFormatFixture(t, FormatV4, series))
	require.NoError(t, err)
	r, err := NewReader(realByteSlice(data), DecodePostingsRaw)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	symbols := r.Symbols()
	var previous string
	count := 0
	for symbols.Next() {
		if count > 0 {
			require.Greater(t, symbols.At(), previous)
		}
		previous = symbols.At()
		count++
	}
	require.NoError(t, symbols.Err())
	require.Equal(t, len(series)+3, count) // The ID values plus "id", "zone" and the empty string.

	// Walk record frames independently of all-postings so an omitted series is visible.
	expected := map[labels.Label][]storage.SeriesRef{}
	pos := r.toc.Series
	for _, ls := range series {
		start := alignSeriesOffset(pos)
		require.Less(t, start, r.toc.Postings)
		require.Equal(t, make([]byte, start-pos), data[pos:start])
		body, prefix := binary.Uvarint(data[start:r.toc.Postings])
		require.Positive(t, prefix)
		ref := storage.SeriesRef(start / seriesByteAlign)
		var got labels.ScratchBuilder
		require.NoError(t, r.Series(ref, &got, nil))
		require.True(t, labels.Equal(ls, got.Labels()))
		expected[labels.Label{}] = append(expected[labels.Label{}], ref)
		ls.Range(func(l labels.Label) { expected[l] = append(expected[l], ref) })
		pos = start + uint64(prefix) + body + crc32.Size
	}
	require.Equal(t, r.toc.Postings, pos)
	require.Equal(t, r.toc.Postings, r.toc.LabelIndices)
	require.Equal(t, r.toc.PostingsTable, r.toc.LabelIndicesTable)

	actual := map[labels.Label][]storage.SeriesRef{}
	require.NoError(t, ReadPostingsOffsetTable(realByteSlice(data), r.toc.PostingsTable, func(name, value []byte, offset uint64, _ int) error {
		key := labels.Label{Name: string(name), Value: string(value)}
		require.NotContains(t, actual, key)
		_, p, err := DecodePostingsRaw(encoding.NewDecbufAt(realByteSlice(data), int(offset), castagnoliTable))
		if err != nil {
			return err
		}
		actual[key], err = ExpandPostings(p)
		return err
	}))
	require.Equal(t, expected, actual)
}

func TestIndexV4PostingsPageLimit(t *testing.T) {
	ctx := t.Context()

	// Exercise the maximum reader-accepted page size (128 entries), which the default
	// 32-entry writer does not emit, across multiple full pages plus a partial tail page.
	t.Run("max-entries-roundtrip", func(t *testing.T) {
		const count = 300
		want := make([]string, count)
		series := make([]labels.Labels, count)
		for i := range count {
			v := fmt.Sprintf("pod-%04d", i)
			want[i] = v
			series[i] = labels.FromStrings("cluster", "prod", "pod", v)
		}

		path := filepath.Join(t.TempDir(), "index")
		w, err := NewWriterWithOptions(ctx, path, WriterOptions{FormatVersion: FormatV4})
		require.NoError(t, err)
		w.postingsPageLimit = maxPostingsPageEntries
		symbols := append([]string{"cluster", "pod", "prod"}, want...)
		slices.Sort(symbols)
		for _, sym := range symbols {
			require.NoError(t, w.AddSymbol(sym))
		}
		for i, ls := range series {
			require.NoError(t, w.AddSeries(storage.SeriesRef(i), ls, chunks.Meta{Ref: chunks.ChunkRef(i + 1), MinTime: 1, MaxTime: 2}))
		}
		require.NoError(t, w.Close())

		r, err := NewFileReader(path, DecodePostingsRaw)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, r.Close()) })

		pages := r.paged.groups["pod"].pages
		require.Len(t, pages, 3)
		require.Equal(t, []int{128, 128, 44}, []int{pages[0].count, pages[1].count, pages[2].count})

		// Verify hits on both sides of every page boundary and misses inside and just past each page.
		at := 0
		for pi := range pages {
			page := &pages[pi]
			for _, v := range []string{want[at], want[at+page.count-1]} {
				p, err := r.Postings(ctx, "pod", v)
				require.NoError(t, err)
				require.True(t, p.Next())
				var sb labels.ScratchBuilder
				require.NoError(t, r.Series(p.At(), &sb, nil))
				require.Equal(t, v, sb.Labels().Get("pod"))
				require.False(t, p.Next())
				require.NoError(t, p.Err())
			}
			for _, missing := range []string{want[at] + "~missing", want[at+page.count-1] + "~missing"} {
				p, err := r.Postings(ctx, "pod", missing)
				require.NoError(t, err)
				require.False(t, p.Next())
				require.NoError(t, p.Err())
			}
			at += page.count
		}
		require.Equal(t, len(want), at)

		got, err := r.LabelValues(ctx, "pod", nil)
		require.NoError(t, err)
		require.Equal(t, want, got)

		ranges, err := r.PostingsRanges()
		require.NoError(t, err)
		previousEnd := uint64(0)
		for _, name := range []string{"", "cluster", "pod"} {
			groupPages := r.paged.groups[name].pages
			for pi := range groupPages {
				page := &groupPages[pi]
				if previousEnd != 0 {
					require.Equal(t, previousEnd, page.postingsStart)
				}
				loaded, err := r.paged.load(r.paged.groups[name], pi)
				require.NoError(t, err)
				first := ranges[labels.Label{Name: name, Value: loaded.value(0)}]
				last := ranges[labels.Label{Name: name, Value: loaded.value(loaded.count - 1)}]
				require.Equal(t, uint64(first.Start)-4, page.postingsStart)
				require.Equal(t, uint64(last.End)+4, page.postingsEnd)
				previousEnd = page.postingsEnd
			}
		}
		require.Equal(t, r.toc.PostingsTable, previousEnd)
	})

	// Reject out-of-range writer limits before writing pages so callers cannot silently emit
	// degenerate 1-entry pages (limit <= 0) or pages that readPagedPostingsTable rejects (> 128).
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{name: "zero", limit: 0},
		{name: "negative", limit: -1},
		{name: "above-reader-max", limit: maxPostingsPageEntries + 1},
	} {
		t.Run("invalid-limit/"+tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index")
			w, err := NewWriterWithOptions(ctx, path, WriterOptions{FormatVersion: FormatV4})
			require.NoError(t, err)
			w.postingsPageLimit = tc.limit
			require.NoError(t, w.AddSymbol("a"))
			require.NoError(t, w.AddSymbol("b"))
			require.NoError(t, w.AddSeries(0, labels.FromStrings("a", "b")))
			wantErr := fmt.Sprintf("postings page limit %d outside [1, %d]", tc.limit, maxPostingsPageEntries)
			require.ErrorContains(t, w.Close(), wantErr)
		})
	}
}

func TestIndexV4LabelValuesStartAfter(t *testing.T) {
	ctx := t.Context()
	const valueCount = 100
	want := make([]string, valueCount)
	series := make([]labels.Labels, valueCount)
	for i := range valueCount {
		want[i] = fmt.Sprintf("pod-%03d", i)
		series[i] = labels.FromStrings("pod", want[i])
	}
	for _, version := range []int{FormatV2, FormatV4} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			path := writeFormatFixture(t, version, series)
			r, err := NewFileReader(path, DecodePostingsRaw)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, r.Close()) })
			if version == FormatV4 {
				require.Equal(t, "pod-0", r.paged.groups["pod"].prefix)
				require.Greater(t, len(r.paged.groups["pod"].pages), 1)
			}
			for _, tc := range []struct {
				startAfter string
				limit      int
				want       []string
			}{
				{"", 0, want},
				{"a", 0, want},
				{"pod", 0, want},
				{"pod-", 5, want[:5]},
				{"pod-0", 3, want[:3]},
				{"pod-000", 3, want[1:4]},
				{"pod-000", math.MaxInt, want[1:]},
				{"pod-031", 2, want[32:34]},
				{"pod-031x", 2, want[32:34]},
				{"pod-032", 2, want[33:35]},
				{"pod-062", math.MaxInt - 1, want[63:]},
				{"pod-063", 0, want[64:]},
				{"pod-097", 5, want[98:]},
				{"pod-098", 0, want[99:]},
				{"pod-099", 0, nil},
				{"pod-999", 3, nil},
				{"z", 3, nil},
			} {
				got, err := r.SortedLabelValues(ctx, "pod", &storage.LabelHints{StartAfter: tc.startAfter, Limit: tc.limit})
				require.NoError(t, err)
				if tc.want == nil {
					require.Empty(t, got, "startAfter=%q limit=%d", tc.startAfter, tc.limit)
					continue
				}
				require.Equal(t, tc.want, got, "startAfter=%q limit=%d", tc.startAfter, tc.limit)
			}
		})
	}
}

func TestIndexV4PostingsCancellation(t *testing.T) {
	for _, version := range []int{FormatV2, FormatV4} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			path := writeFormatFixture(t, version, []labels.Labels{labels.FromStrings("test", "match")})
			for _, tc := range []struct {
				name   string
				values []string
			}{
				{"single", []string{"match"}},
				{"batch", []string{"earlier", "match", "match"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					r, err := NewFileReader(path, func(d encoding.Decbuf) (int, Postings, error) {
						cancel()
						return DecodePostingsRaw(d)
					})
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, r.Close()) })
					_, err = r.Postings(ctx, "test", tc.values...)
					require.ErrorIs(t, err, context.Canceled)
				})
			}
			t.Run("matching", func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r, err := NewFileReader(path, DecodePostingsRaw)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, r.Close()) })
				p := r.PostingsForLabelMatching(ctx, "test", func(string) bool {
					cancel()
					return true
				})
				require.ErrorIs(t, p.Err(), context.Canceled)
			})
		})
	}
}

func TestReadPostingsOffsetTableWithVersion_V4Allocs(t *testing.T) {
	measure := func(entryCount int) float64 {
		series := make([]labels.Labels, entryCount)
		for i := range entryCount {
			series[i] = labels.FromStrings("pod", fmt.Sprintf("pod-%04d", i))
		}
		data, err := os.ReadFile(writeFormatFixture(t, FormatV4, series))
		require.NoError(t, err)
		toc, err := NewTOCFromByteSlice(realByteSlice(data))
		require.NoError(t, err)
		bs := realByteSlice(data)
		var seen int
		allocs := testing.AllocsPerRun(5, func() {
			seen = 0
			err := ReadPostingsOffsetTableWithVersion(bs, toc.PostingsTable, FormatV4, func(_, _ []byte, _ uint64, _ int) error {
				seen++
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
		require.Equal(t, entryCount+1, seen) // All-series ("", "") plus each pod value.
		return allocs
	}

	// Both fixtures have the same 2 multi-page-capable label groups ("", "pod") but 8x
	// as many pages and entries; allocations must stay O(groups), independent of page/entry count.
	allocs64 := measure(64)
	allocs512 := measure(512)
	require.Equal(t, allocs64, allocs512)
	require.Less(t, allocs512, float64(32))
}
