// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0.

package index

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/tsdb/encoding"
)

func writeSymbolDirectoryFixture(tb testing.TB, count, width int) ([]byte, []string, *TOC) {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "index")
	w, err := NewWriterWithOptions(tb.Context(), path, WriterOptions{FormatVersion: FormatV4})
	require.NoError(tb, err)
	symbols := make([]string, count)
	for i := range symbols {
		symbols[i] = fmt.Sprintf("%08d%s", i, strings.Repeat("x", width))
		require.NoError(tb, w.AddSymbol(symbols[i]))
	}
	require.NoError(tb, w.Close())
	data, err := os.ReadFile(path)
	require.NoError(tb, err)
	toc, err := NewTOCFromByteSlice(realByteSlice(data))
	require.NoError(tb, err)
	return data, symbols, toc
}

func TestIndexV4SymbolDirectory(t *testing.T) {
	for _, count := range []int{0, 1, 31, 32, 33, 64, 65, 1025} {
		for _, width := range []int{0, 1000} {
			t.Run(fmt.Sprintf("count=%d/width=%d", count, width), func(t *testing.T) {
				data, want, toc := writeSymbolDirectoryFixture(t, count, width)
				symbols, err := NewSymbols(realByteSlice(data), FormatV4, int(toc.Symbols))
				require.NoError(t, err)
				require.Len(t, symbols.offsets, (count+31)/32)
				require.Equal(t, int(toc.Series), symbols.end)
				for i, s := range want {
					got, err := symbols.Lookup(uint32(i))
					require.NoError(t, err)
					require.Equal(t, s, got)
					ref, err := symbols.ReverseLookup(s)
					require.NoError(t, err)
					require.Equal(t, uint32(i), ref)
				}
				it := symbols.Iter()
				for _, s := range want {
					require.True(t, it.Next())
					require.Equal(t, s, it.At())
				}
				require.False(t, it.Next())
				require.NoError(t, it.Err())
				_, err = symbols.Lookup(uint32(count))
				require.EqualError(t, err, fmt.Sprintf("unknown symbol offset %d", count))
				_, err = symbols.Lookup(1 << 31)
				require.EqualError(t, err, fmt.Sprintf("unknown symbol offset %d", uint32(1<<31)))
				// Missing keys before the first symbol, between symbols, and after the last
				// symbol must report unknown symbol rather than ErrInvalidSize.
				for _, missing := range []string{"", "00000000a", "missing"} {
					_, err = symbols.ReverseLookup(missing)
					if count == 0 {
						require.EqualError(t, err, fmt.Sprintf("unknown symbol %q - no symbols", missing))
					} else {
						require.EqualError(t, err, fmt.Sprintf("unknown symbol %q", missing))
					}
				}
				r, err := NewReader(realByteSlice(data), DecodePostingsRaw)
				require.NoError(t, err)
				require.NoError(t, r.Close())
			})
		}
	}
}

func TestIndexV4SymbolDirectoryCorruption(t *testing.T) {
	data, _, toc := writeSymbolDirectoryFixture(t, 65, 4)
	start := int(toc.Symbols) + 8 + int(binary.BigEndian.Uint64(data[toc.Symbols:])) + 4
	payloadSize := int(binary.BigEndian.Uint32(data[start:]))
	tests := []struct {
		name     string
		mutate   func([]byte)
		checksum bool
	}{
		{"checksum", func(b []byte) { b[start+8] ^= 1 }, false},
		{"truncated length", func(b []byte) { binary.BigEndian.PutUint32(b[start:], math.MaxUint32) }, false},
		{"sampling interval", func(b []byte) { binary.BigEndian.PutUint32(b[start+4:], 64) }, true},
		{"first offset", func(b []byte) { b[start+8] = 13 }, true},
		{"zero delta", func(b []byte) { b[start+9] = 0 }, true},
		{"overflowing delta", func(b []byte) {
			for i := start + 9; i < start+4+payloadSize; i++ {
				b[i] = 255
			}
		}, true},
		{"symbol checksum", func(b []byte) { b[toc.Symbols+12] ^= 1 }, false},
		{"incorrect count", func(b []byte) {
			binary.BigEndian.PutUint32(b[toc.Symbols+8:], 66)
			end := int(toc.Symbols) + 8 + int(binary.BigEndian.Uint64(b[toc.Symbols:]))
			binary.BigEndian.PutUint32(b[end:], crc32.Checksum(b[toc.Symbols+8:uint64(end)], castagnoliTable))
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bad := slices.Clone(data)
			tc.mutate(bad)
			if tc.checksum {
				binary.BigEndian.PutUint32(bad[start+4+payloadSize:], crc32.Checksum(bad[start+4:start+4+payloadSize], castagnoliTable))
			}
			_, err := NewReader(realByteSlice(bad), DecodePostingsRaw)
			require.Error(t, err)
		})
	}
	// An index from the earlier PoC has no directory and must not silently open as the revised format.
	_, err := NewSymbols(realByteSlice(data[:start]), FormatV4, int(toc.Symbols))
	require.Error(t, err)
}

func TestIndexV4SymbolDirectory_UnsampledGroupCorruption(t *testing.T) {
	writeCustom := func(t *testing.T, syms []string) ([]byte, *TOC) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "index")
		w, err := NewWriterWithOptions(t.Context(), path, WriterOptions{FormatVersion: FormatV4})
		require.NoError(t, err)
		for _, sym := range syms {
			require.NoError(t, w.AddSymbol(sym))
		}
		require.NoError(t, w.Close())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		toc, err := NewTOCFromByteSlice(realByteSlice(data))
		require.NoError(t, err)
		return data, toc
	}
	recomputePayloadCRC := func(b []byte, toc *TOC) {
		payloadLen := binary.BigEndian.Uint64(b[toc.Symbols:])
		crcPos := int(toc.Symbols) + 8 + int(payloadLen)
		binary.BigEndian.PutUint32(b[crcPos:], crc32.Checksum(b[toc.Symbols+8:crcPos], castagnoliTable))
	}

	// Build 64 fixed-width symbols (7 bytes each: 1-byte length + 6 chars) so group 0
	// occupies [toc.Symbols+12, toc.Symbols+12+32*7) with symbol 0 < "b!" < symbol 32.
	baseSyms := make([]string, 64)
	for i := range 32 {
		baseSyms[i] = fmt.Sprintf("a%05d", i)
	}
	for i := 32; i < 64; i++ {
		baseSyms[i] = fmt.Sprintf("z%05d", i)
	}
	data, toc := writeCustom(t, baseSyms)
	g0Sym1 := int(toc.Symbols) + 12 + 7
	g1Start := int(toc.Symbols) + 12 + 32*7

	t.Run("short-group-no-bleed", func(t *testing.T) {
		// Replace group 0's remaining 31 symbols (217 bytes) with one 215-byte string
		// (2-byte uvarint length + 215 bytes = 217 bytes) under a valid payload CRC.
		bad := slices.Clone(data)
		n := binary.PutUvarint(bad[g0Sym1:], 215)
		require.Equal(t, 2, n)
		copy(bad[g0Sym1+2:g1Start], "a00001"+strings.Repeat("x", 209))
		recomputePayloadCRC(bad, toc)

		s, err := NewSymbols(realByteSlice(bad), FormatV4, int(toc.Symbols))
		require.NoError(t, err)
		_, err = s.Lookup(5)
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
		_, err = s.ReverseLookup("a00020")
		require.ErrorIs(t, err, encoding.ErrInvalidSize)
		it := s.Iter()
		for it.Next() {
		}
		require.EqualError(t, it.Err(), "invalid symbol count")
	})

	t.Run("extra-entries-in-group", func(t *testing.T) {
		// Pack 54 sorted short symbols into the 217 bytes of group 0's symbols 1..31
		// (53 4-byte entries + 1 5-byte entry = 217 bytes), all strictly between a00000 and z00032.
		bad := slices.Clone(data)
		p := g0Sym1
		for k := range 53 {
			bad[p] = 3
			bad[p+1] = 'b'
			bad[p+2] = '!'
			bad[p+3] = byte('!' + k)
			p += 4
		}
		copy(bad[p:g1Start], []byte{4, 'b', '!', '~', 'a'})
		recomputePayloadCRC(bad, toc)

		s, err := NewSymbols(realByteSlice(bad), FormatV4, int(toc.Symbols))
		require.NoError(t, err)
		_, err = s.Lookup(31)
		require.EqualError(t, err, "invalid symbol count")
		_, err = s.ReverseLookup("m")
		require.EqualError(t, err, "invalid symbol count")
		// A hit on the last expected symbol must also reject trailing entries.
		_, err = s.ReverseLookup("b!?")
		require.EqualError(t, err, "invalid symbol count")
		it := s.Iter()
		for it.Next() {
		}
		require.EqualError(t, it.Err(), "invalid symbol count")
	})

	t.Run("uneven-group-boundaries", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			groups []int
			want32 string
		}{
			{name: "long-first-group", groups: []int{33, 31, 32}, want32: "a00033"},
			{name: "short-first-group", groups: []int{31, 33, 32}, want32: "a00031"},
			{name: "short-first-group-by-4", groups: []int{28, 36, 32}, want32: "a00028"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Split 96 fixed-width symbols across the three sampled spans. The
				// sampled first symbols stay sorted and the final group still ends at
				// the payload boundary, so open succeeds with only intermediate group
				// counts wrong.
				const width = 7
				syms := make([]string, 96)
				for i := range syms {
					syms[i] = fmt.Sprintf("a%05d", i)
				}
				uneven, unevenTOC := writeCustom(t, syms)
				payload := symbolDecbuf(realByteSlice(uneven), FormatV4, int(unevenTOC.Symbols))
				require.NoError(t, payload.Err())
				dataEnd := int(unevenTOC.Symbols) + 8 + payload.Len()
				dirSize := int(binary.BigEndian.Uint32(uneven[dataEnd+4:]))
				dir := uneven[dataEnd+8 : dataEnd+8+dirSize]
				require.Equal(t, uint32(symbolFactor), binary.BigEndian.Uint32(dir[:4]))
				require.Equal(t, byte(12), dir[4])
				p := 5
				for _, n := range tc.groups[:len(tc.groups)-1] {
					written := binary.PutUvarint(dir[p:], uint64(n*width))
					require.Equal(t, 2, written)
					p += written
				}
				require.Equal(t, len(dir), p)
				binary.BigEndian.PutUint32(uneven[dataEnd+8+dirSize:], crc32.Checksum(dir, castagnoliTable))

				s, err := NewSymbols(realByteSlice(uneven), FormatV4, int(unevenTOC.Symbols))
				require.NoError(t, err)
				got, err := s.Lookup(32)
				require.NoError(t, err)
				require.Equal(t, tc.want32, got)

				// Iter must not yield a symbol whose ordinal resolves to a
				// different value through Lookup.
				it := s.Iter()
				ordinal := 0
				for it.Next() {
					got, err := s.Lookup(uint32(ordinal))
					require.NoError(t, err, "Lookup(%d)", ordinal)
					require.Equal(t, got, it.At(), "ordinal %d", ordinal)
					ordinal++
				}
				require.EqualError(t, it.Err(), "invalid symbol count")
			})
		}
	})

	t.Run("unsorted-unsampled-symbols", func(t *testing.T) {
		// Swap symbols 1 and 2 inside unsampled group 0 under a valid payload CRC.
		bad := slices.Clone(data)
		sym1 := slices.Clone(bad[g0Sym1 : g0Sym1+7])
		copy(bad[g0Sym1:g0Sym1+7], bad[g0Sym1+7:g0Sym1+14])
		copy(bad[g0Sym1+7:g0Sym1+14], sym1)
		recomputePayloadCRC(bad, toc)

		s, err := NewSymbols(realByteSlice(bad), FormatV4, int(toc.Symbols))
		require.NoError(t, err)
		_, err = s.ReverseLookup("a00005")
		require.EqualError(t, err, "unsorted symbols")
		it := s.Iter()
		for it.Next() {
		}
		require.EqualError(t, it.Err(), "unsorted symbols")
	})

	t.Run("duplicate-empty-symbol", func(t *testing.T) {
		// Symbol 0 is empty (""); corrupting symbol 1 to also be empty exercises
		// ordering checks when the previous symbol is the empty string.
		emptySyms := make([]string, 64)
		emptySyms[0] = ""
		emptySyms[1] = "a"
		for i := 2; i < 64; i++ {
			emptySyms[i] = fmt.Sprintf("s%05d", i)
		}
		emptyData, emptyTOC := writeCustom(t, emptySyms)
		// Group 0 starts with "\x00" (1B) + "\x01a" (2B) + "\x06s00002" (7B).
		// Rewrite symbols 1..2 (9 bytes) as "\x00" (1B) + "\x07s00002x" (8B) = 9 bytes.
		bad := slices.Clone(emptyData)
		sym1Pos := int(emptyTOC.Symbols) + 12 + 1
		copy(bad[sym1Pos:sym1Pos+9], []byte{0, 7, 's', '0', '0', '0', '0', '2', 'x'})
		recomputePayloadCRC(bad, emptyTOC)

		s, err := NewSymbols(realByteSlice(bad), FormatV4, int(emptyTOC.Symbols))
		require.NoError(t, err)
		_, err = s.ReverseLookup("s00005")
		require.EqualError(t, err, "unsorted symbols")
		it := s.Iter()
		for it.Next() {
		}
		require.EqualError(t, it.Err(), "unsorted symbols")
	})
}

func FuzzIndexV4SymbolDirectory(f *testing.F) {
	data, _, toc := writeSymbolDirectoryFixture(f, 65, 4)
	start := int(toc.Symbols) + 8 + int(binary.BigEndian.Uint64(data[toc.Symbols:])) + 4
	size := int(binary.BigEndian.Uint32(data[start:]))
	f.Add(slices.Clone(data[start+4 : start+4+size]))
	f.Add([]byte{0, 0, 0, 32, 12})
	f.Fuzz(func(t *testing.T, payload []byte) {
		if len(payload) > 4096 {
			t.Skip()
		}
		b := slices.Clone(data[:start])
		b = binary.BigEndian.AppendUint32(b, uint32(len(payload)))
		b = append(b, payload...)
		b = binary.BigEndian.AppendUint32(b, crc32.Checksum(payload, castagnoliTable))
		s, err := NewSymbols(realByteSlice(b), FormatV4, int(toc.Symbols))
		if err != nil {
			return
		}
		for i := 0; i < s.seen; i++ {
			_, _ = s.Lookup(uint32(i))
		}
		for _, sym := range []string{"", "00000000x", "00000001x", "missing", "zzz"} {
			_, _ = s.ReverseLookup(sym)
		}
		it := s.Iter()
		for it.Next() {
		}
		_ = it.Err()
	})
}

var symbolDirectoryBenchmarkSink []uint64

func BenchmarkSymbolDirectoryEncoding(b *testing.B) {
	for _, width := range []uint64{17, 65, 1025} {
		offsets := make([]uint64, 31250)
		for i := range offsets {
			offsets[i] = 12 + uint64(i)*32*width
		}
		for _, codec := range []string{"fixed64", "absolute_varint", "delta_varint"} {
			var data []byte
			var previous uint64
			for _, offset := range offsets {
				switch codec {
				case "fixed64":
					data = binary.BigEndian.AppendUint64(data, offset)
				case "absolute_varint":
					data = binary.AppendUvarint(data, offset)
				case "delta_varint":
					data = binary.AppendUvarint(data, offset-previous)
				}
				previous = offset
			}
			b.Run(fmt.Sprintf("bytes_per_symbol=%d/%s", width, codec), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				b.ReportMetric(float64(len(data)), "encoded_bytes")
				for i := 0; i < b.N; i++ {
					out := make([]uint64, len(offsets))
					d := encoding.Decbuf{B: data}
					var previous uint64
					for j := range out {
						if codec == "fixed64" {
							out[j] = d.Be64()
						} else {
							out[j] = d.Uvarint64()
							if codec == "delta_varint" {
								out[j] += previous
							}
						}
						previous = out[j]
					}
					if d.Err() != nil || d.Len() != 0 || out[len(out)-1] != offsets[len(offsets)-1] {
						b.Fatal("invalid round trip")
					}
					symbolDirectoryBenchmarkSink = out
				}
			})
		}
	}
}
