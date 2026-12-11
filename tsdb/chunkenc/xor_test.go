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
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkXorRead(b *testing.B) {
	c := NewXORChunk()
	app, err := c.Appender()
	require.NoError(b, err)
	for i := int64(0); i < 120*1000; i += 1000 {
		app.Append(0, i, float64(i)+float64(i)/10+float64(i)/100+float64(i)/1000)
	}

	b.ReportAllocs()

	var it Iterator
	for b.Loop() {
		var ts int64
		var v float64
		it = c.Iterator(it)
		for it.Next() != ValNone {
			ts, v = it.At()
		}
		_, _ = ts, v
	}
}

func TestXORChunkOverFlowPanics(t *testing.T) {
	testChunkOverFlowPanics(t, EncXOR, ValFloat)
}

// TestXORDodPrefixesAcrossPadding checks every delta-of-delta prefix class at
// each bit offset, so that the prefix is read both from a full buffer and
// across a buffer refill.
func TestXORDodPrefixesAcrossPadding(t *testing.T) {
	const (
		startT      = int64(1_000_000)
		startTDelta = uint64(15_000)
	)
	cases := []struct {
		name      string
		prefix    uint64
		prefixLen int
		dodLen    int
		dod       int64
	}{
		{name: "zero", prefix: 0b0, prefixLen: 1},
		{name: "14_bit", prefix: 0b10, prefixLen: 2, dodLen: 14, dod: -8191},
		{name: "17_bit", prefix: 0b110, prefixLen: 3, dodLen: 17, dod: 65536},
		{name: "20_bit", prefix: 0b1110, prefixLen: 4, dodLen: 20, dod: -524287},
		{name: "64_bit", prefix: 0b1111, prefixLen: 4, dodLen: 64, dod: 1 << 40},
	}
	writeDod := func(bs *bstream, prefix uint64, prefixLen, dodLen int, dod int64) {
		bs.writeBitsFast(prefix, prefixLen)
		if dodLen > 0 {
			bs.writeBitsFast(uint64(dod), dodLen)
		}
	}

	newIterator := func(t *testing.T, padding int, payload func(*bstream), tail bool) *xorIterator {
		t.Helper()
		var bs bstream
		if padding > 0 {
			bs.writeBitsFast(0, padding)
		}
		payload(&bs)
		if tail {
			// The value is unchanged, then add tail bytes so that the reader
			// can fill a full 64-bit buffer.
			bs.writeBit(zero)
			bs.writeBitsFast(0, 64)
		}
		it := &xorIterator{
			br:       newBReader(bs.bytes()),
			numTotal: 3,
			numRead:  2,
			t:        startT,
			tDelta:   startTDelta,
		}
		if padding > 0 {
			_, err := it.br.readBits(uint8(padding))
			require.NoError(t, err)
		}
		return it
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for padding := range 64 {
				t.Run(fmt.Sprintf("padding=%d", padding), func(t *testing.T) {
					it := newIterator(t, padding, func(bs *bstream) {
						writeDod(bs, tc.prefix, tc.prefixLen, tc.dodLen, tc.dod)
					}, true)
					require.Equal(t, ValFloat, it.Next())
					require.NoError(t, it.Err())
					require.Equal(t, startTDelta+uint64(tc.dod), it.tDelta)
					require.Equal(t, startT+int64(startTDelta)+tc.dod, it.t)
				})
			}
		})
	}

	// A chunk that ends inside the prefix, or right after it, returns io.EOF.
	for _, tc := range cases[1:] {
		t.Run(tc.name+"/truncated", func(t *testing.T) {
			for padding := range 64 {
				var bs bstream
				if padding > 0 {
					bs.writeBitsFast(0, padding)
				}
				writeDod(&bs, tc.prefix, tc.prefixLen, tc.dodLen, tc.dod)
				full := bs.bytes()
				for n := (padding + 7) / 8; n*8 <= padding+tc.prefixLen; n++ {
					if n*8 <= padding {
						continue
					}
					it := &xorIterator{br: newBReader(full[:n]), numTotal: 3, numRead: 2, t: startT, tDelta: startTDelta}
					if padding > 0 {
						_, err := it.br.readBits(uint8(padding))
						require.NoError(t, err)
					}
					require.Equal(t, ValNone, it.Next(), "bytes=%d padding=%d", n, padding)
					require.ErrorIs(t, it.Err(), io.EOF, "bytes=%d padding=%d", n, padding)
				}
			}
		})
	}
}
