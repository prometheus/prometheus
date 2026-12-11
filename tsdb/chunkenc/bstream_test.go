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
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBstream_Reset(t *testing.T) {
	bs := bstream{
		stream: []byte("test"),
		count:  10,
	}
	bs.Reset([]byte("was reset"))

	require.Equal(t, bstream{
		stream: []byte("was reset"),
		count:  0,
	}, bs)
}

// BenchmarkWriteBits benchmarks writeBits for various bit widths.
func BenchmarkWriteBits(b *testing.B) {
	sizes := []int{1, 8, 17, 32, 52, 64}
	for _, nbits := range sizes {
		b.Run(fmt.Sprintf("nbits=%d", nbits), func(b *testing.B) {
			b.ReportAllocs()
			var bs bstream
			bs.stream = make([]byte, 0, 1024)
			for range b.N {
				bs.stream = bs.stream[:0]
				bs.count = 0
				for j := range 100 {
					bs.writeBits(uint64(j), nbits)
				}
			}
		})
	}
}

// BenchmarkWriteBitsFast benchmarks writeBitsFast for various bit widths.
func BenchmarkWriteBitsFast(b *testing.B) {
	sizes := []int{1, 8, 17, 32, 52, 64}
	for _, nbits := range sizes {
		b.Run(fmt.Sprintf("nbits=%d", nbits), func(b *testing.B) {
			b.ReportAllocs()
			var bs bstream
			bs.stream = make([]byte, 0, 1024)
			for range b.N {
				bs.stream = bs.stream[:0]
				bs.count = 0
				for j := range 100 {
					bs.writeBitsFast(uint64(j), nbits)
				}
			}
		})
	}
}

func TestBstreamReader(t *testing.T) {
	// Write to the bit stream.
	w := bstream{}
	for _, bit := range []bit{true, false} {
		w.writeBit(bit)
	}
	for nbits := 1; nbits <= 64; nbits++ {
		w.writeBits(uint64(nbits), nbits)
	}
	for v := 1; v < 10000; v += 123 {
		w.writeBits(uint64(v), 29)
	}

	// Read back.
	r := newBReader(w.bytes())
	for _, bit := range []bit{true, false} {
		v, err := r.readBitFast()
		if err != nil {
			v, err = r.readBit()
		}
		require.NoError(t, err)
		require.Equal(t, bit, v)
	}
	for nbits := uint8(1); nbits <= 64; nbits++ {
		v, err := r.readBitsFast(nbits)
		if err != nil {
			v, err = r.readBits(nbits)
		}
		require.NoError(t, err)
		require.Equal(t, uint64(nbits), v, "nbits=%d", nbits)
	}
	for v := 1; v < 10000; v += 123 {
		actual, err := r.readBitsFast(29)
		if err != nil {
			actual, err = r.readBits(29)
		}
		require.NoError(t, err)
		require.Equal(t, uint64(v), actual, "v=%d", v)
	}
}

func TestBstreamReaderUvarint(t *testing.T) {
	for _, v := range []uint64{0, 1, 127, 128, 1 << 32, 1<<63 - 1, 1 << 63, math.MaxUint64} {
		r := newBReader(binary.AppendUvarint(nil, v))
		got, err := r.readUvarint()
		require.NoError(t, err)
		require.Equal(t, v, got)
	}

	// Ten-byte encodings whose last byte is above 1, and encodings longer than
	// ten bytes, do not fit in a uint64.
	// encoding/binary rejects them, and so should readUvarint.
	for _, in := range [][]byte{
		{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02},
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
		{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01},
	} {
		_, n := binary.Uvarint(in)
		require.Negative(t, n)

		r := newBReader(in)
		_, err := r.readUvarint()
		require.ErrorIs(t, err, errUvarintOverflow, "input %x", in)
	}
}
