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

package encoding

import (
	"encoding/binary"
	"hash/crc32"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

type testByteSlice []byte

func (b testByteSlice) Len() int                    { return len(b) }
func (b testByteSlice) Range(start, end int) []byte { return b[start:end] }

func TestDecbuf_UvarintBytes_OversizedLength(t *testing.T) {
	for _, length := range []uint64{2, 1 << 31, 1 << 32, 1 << 63, math.MaxUint64} {
		t.Run(strconv.FormatUint(length, 10), func(t *testing.T) {
			data := binary.AppendUvarint(nil, length)
			data = append(data, 0)
			d := Decbuf{B: data}
			require.NotPanics(t, func() { require.Empty(t, d.UvarintBytes()) })
			require.ErrorIs(t, d.Err(), ErrInvalidSize)
		})
	}
}

func TestNewDecbufAt_InvalidBounds(t *testing.T) {
	table := crc32.MakeTable(crc32.Castagnoli)
	withLength := func(l uint32) testByteSlice {
		b := make([]byte, 8)
		binary.BigEndian.PutUint32(b, l)
		return testByteSlice(b)
	}
	cases := []struct {
		name string
		bs   testByteSlice
		off  int
	}{
		// Negative offsets and off near math.MaxInt previously bypassed bs.Len() < off+4 via signed wrap.
		{name: "negative offset", bs: testByteSlice(make([]byte, 16)), off: -1},
		{name: "overflowing offset", bs: testByteSlice(make([]byte, 16)), off: math.MaxInt},
		// Uses bsLen >= 8 so it exercises off > bsLen-8 rather than short-circuiting on bsLen < 8.
		{name: "truncated length header", bs: testByteSlice(make([]byte, 10)), off: 7},
		{name: "missing checksum after header", bs: testByteSlice(make([]byte, 7)), off: 0},
		// Exercises the exact maxLen+1 boundary (maxLen is 0 on an 8-byte buffer).
		{name: "length exceeds remaining bytes", bs: withLength(1), off: 0},
		// Wraps to -1 on 32-bit, where off+4+l+4 stayed in-bounds for bs.Range and panicked on b[:len(b)-4].
		{name: "max uint32 length", bs: withLength(math.MaxUint32), off: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d Decbuf
			require.NotPanics(t, func() { d = NewDecbufAt(tc.bs, tc.off, table) })
			require.ErrorIs(t, d.Err(), ErrInvalidSize)
		})
	}
}

func TestNewDecbufUvarintAt_InvalidBounds(t *testing.T) {
	table := crc32.MakeTable(crc32.Castagnoli)
	withLength := func(l uint64, trailing int) testByteSlice {
		b := binary.AppendUvarint(nil, l)
		b = append(b, make([]byte, trailing)...)
		return testByteSlice(b)
	}
	cases := []struct {
		name string
		bs   testByteSlice
		off  int
	}{
		{name: "negative offset", bs: testByteSlice(make([]byte, 16)), off: -1},
		{name: "overflowing offset", bs: testByteSlice(make([]byte, 16)), off: math.MaxInt},
		{name: "truncated prefix", bs: testByteSlice(make([]byte, 8)), off: 4},
		// A 2-byte uvarint (128) plus 3 trailing bytes passes the MaxVarintLen32 prefix check
		// but leaves fewer than 4 bytes for the checksum, exercising maxLen < 0.
		{name: "missing checksum after length", bs: withLength(128, 3), off: 0},
		// Exercises the exact maxLen+1 boundary (8 trailing bytes minus 4-byte checksum leaves maxLen = 4).
		{name: "length exceeds remaining bytes", bs: withLength(5, 8), off: 0},
		// 5-byte uvarints up to (1<<35)-1 fit within MaxVarintLen32 and must not wrap int(l):
		// MaxUint32 wraps to -1 on 32-bit (panicking on b[:len(b)-4]), and 1<<32 wraps to 0
		// (matching the all-zero CRC).
		{name: "max uint32 uvarint length", bs: withLength(math.MaxUint32, 8), off: 0},
		{name: "32-bit zero wrap uvarint length", bs: withLength(1<<32, 8), off: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d Decbuf
			require.NotPanics(t, func() { d = NewDecbufUvarintAt(tc.bs, tc.off, table) })
			require.ErrorIs(t, d.Err(), ErrInvalidSize)
		})
	}
}

func TestNewDecbufRaw_NegativeLength(t *testing.T) {
	var raw Decbuf
	require.NotPanics(t, func() { raw = NewDecbufRaw(testByteSlice([]byte{1, 2, 3}), -1) })
	require.ErrorIs(t, raw.Err(), ErrInvalidSize)
}

func TestDecbuf_Skip(t *testing.T) {
	d := Decbuf{B: []byte{1, 2, 3}}
	require.NotPanics(t, func() { d.Skip(-1) })
	require.ErrorIs(t, d.Err(), ErrInvalidSize)

	// Skip must preserve a prior error (matching other Decbuf methods) instead of
	// overwriting it with ErrInvalidSize or advancing the buffer.
	for _, skip := range []int{1, -1} {
		d = Decbuf{E: ErrInvalidChecksum}
		d.Skip(skip)
		require.ErrorIs(t, d.Err(), ErrInvalidChecksum)
	}
	d = Decbuf{B: []byte{1, 2, 3}, E: ErrInvalidChecksum}
	d.Skip(1)
	require.ErrorIs(t, d.Err(), ErrInvalidChecksum)
	require.Equal(t, 3, d.Len())
}

func TestDecbuf_Uvarint32(t *testing.T) {
	// MaxUint32 is the largest valid 32-bit uvarint and must decode cleanly.
	d := Decbuf{B: binary.AppendUvarint(nil, math.MaxUint32)}
	require.Equal(t, uint32(math.MaxUint32), d.Uvarint32())
	require.NoError(t, d.Err())
	require.Zero(t, d.Len())

	for _, tc := range []struct {
		name string
		val  uint64
	}{
		// Smallest value above uint32; previously wrapped silently to 0.
		{name: "min overflow wraps to zero", val: 1 << 32},
		// Largest 64-bit uvarint; previously wrapped silently to MaxUint32.
		{name: "max uint64 overflow", val: math.MaxUint64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := Decbuf{B: binary.AppendUvarint(nil, tc.val)}
			require.Zero(t, d.Uvarint32())
			require.ErrorIs(t, d.Err(), ErrInvalidSize)
		})
	}

	// Uvarint32 must preserve a prior error rather than overwriting it with ErrInvalidSize.
	raw := binary.AppendUvarint(nil, 1<<32)
	d = Decbuf{B: raw, E: ErrInvalidChecksum}
	require.Zero(t, d.Uvarint32())
	require.ErrorIs(t, d.Err(), ErrInvalidChecksum)
	require.Equal(t, len(raw), d.Len())
}
