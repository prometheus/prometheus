// Copyright The Prometheus Authors
//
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

package wlog

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math/big"
	mathrand "math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/util/compression"
)

type reader interface {
	Next() bool
	Err() error
	Record() []byte
	Offset() int64
}

type rec struct {
	t recType
	b []byte
}

const lenientReaderName = "lenientReader"

var lenientReaderConstructor = func(r io.Reader) reader {
	return NewReader(r, Lenient(true))
}

var readerConstructors = map[string]func(io.Reader) reader{
	"Reader": func(r io.Reader) reader {
		return NewReader(r)
	},
	"LiveReader": func(r io.Reader) reader {
		lr := NewLiveReader(promslog.NewNopLogger(), NewLiveReaderMetrics(nil), r)
		lr.eofNonErr = true
		return lr
	},
}

var (
	data            = make([]byte, 100000)
	testReaderCases = []struct {
		t    []rec
		exp  [][]byte
		fail bool
	}{
		// Sequence of valid records.
		{
			t: []rec{
				{recFull, data[0:200]},
				{recFirst, data[200:300]},
				{recLast, data[300:400]},
				{recFirst, data[400:800]},
				{recMiddle, data[800:900]},
				{recPageTerm, make([]byte, pageSize-900-recordHeaderSize*5-1)}, // exactly lines up with page boundary.
				{recLast, data[900:900]},
				{recFirst, data[900:1000]},
				{recMiddle, data[1000:1200]},
				{recMiddle, data[1200:30000]},
				{recMiddle, data[30000:30001]},
				{recMiddle, data[30001:30001]},
				{recLast, data[30001:32000]},
			},
			exp: [][]byte{
				data[0:200],
				data[200:400],
				data[400:900],
				data[900:32000],
			},
		},
		// Exactly at the limit of one page minus the header size
		{
			t: []rec{
				{recFull, data[0 : pageSize-recordHeaderSize]},
			},
			exp: [][]byte{
				data[:pageSize-recordHeaderSize],
			},
		},
		// More than a full page, this exceeds our buffer and can never happen
		// when written by the WAL.
		{
			t: []rec{
				{recFull, data[0 : pageSize+1]},
			},
			fail: true,
		},
		// Two records the together are too big for a page.
		// NB currently the non-live reader succeeds on this. I think this is a bug.
		// but we've seen it in production.
		{
			t: []rec{
				{recFull, data[:pageSize/2]},
				{recFull, data[:pageSize/2]},
			},
			exp: [][]byte{
				data[:pageSize/2],
				data[:pageSize/2],
			},
		},
		// Invalid orders of record types.
		{
			t:    []rec{{recMiddle, data[:200]}},
			fail: true,
		},
		{
			t:    []rec{{recLast, data[:200]}},
			fail: true,
		},
		{
			t: []rec{
				{recFirst, data[:200]},
				{recFull, data[200:400]},
			},
			fail: true,
		},
		{
			t: []rec{
				{recFirst, data[:100]},
				{recMiddle, data[100:200]},
				{recFull, data[200:400]},
			},
			fail: true,
		},
		// Non-zero data after page termination.
		{
			t: []rec{
				{recFull, data[:100]},
				{recPageTerm, append(make([]byte, pageSize-recordHeaderSize-102), 1)},
			},
			exp:  [][]byte{data[:100]},
			fail: true,
		},
	}
)

func encodedRecord(t recType, b []byte) []byte {
	if t == recPageTerm {
		return append([]byte{0}, b...)
	}
	r := make([]byte, recordHeaderSize)
	r[0] = byte(t)
	binary.BigEndian.PutUint16(r[1:], uint16(len(b)))
	binary.BigEndian.PutUint32(r[3:], crc32.Checksum(b, castagnoliTable))
	return append(r, b...)
}

// TestReader feeds the reader a stream of encoded records with different types.
func TestReader(t *testing.T) {
	for name, fn := range readerConstructors {
		for i, c := range testReaderCases {
			t.Run(fmt.Sprintf("%s/%d", name, i), func(t *testing.T) {
				var buf []byte
				for _, r := range c.t {
					buf = append(buf, encodedRecord(r.t, r.b)...)
				}
				r := fn(bytes.NewReader(buf))

				for j := 0; r.Next(); j++ {
					t.Logf("record %d", j)
					rec := r.Record()

					require.Less(t, j, len(c.exp), "received more records than expected")
					require.Equal(t, c.exp[j], rec, "Bytes within record did not match expected Bytes")
				}
				if !c.fail {
					require.NoError(t, r.Err())
				} else {
					require.Error(t, r.Err())
				}
			})
		}
	}
}

func TestReader_Live(t *testing.T) {
	logger := promslog.NewNopLogger()

	for i := range testReaderCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			writeFd, err := os.CreateTemp("", "TestReader_Live")
			require.NoError(t, err)
			defer os.Remove(writeFd.Name())

			go func(i int) {
				for _, rec := range testReaderCases[i].t {
					rec := encodedRecord(rec.t, rec.b)
					_, err := writeFd.Write(rec)
					require.NoError(t, err)
					runtime.Gosched()
				}
				writeFd.Close()
			}(i)

			// Read from a second FD on the same file.
			readFd, err := os.Open(writeFd.Name())
			require.NoError(t, err)
			reader := NewLiveReader(logger, NewLiveReaderMetrics(nil), readFd)
			for _, exp := range testReaderCases[i].exp {
				for !reader.Next() {
					require.Equal(t, io.EOF, reader.Err(), "expect EOF, got: %v", reader.Err())
					runtime.Gosched()
				}

				actual := reader.Record()
				require.Equal(t, exp, actual, "read wrong record")
			}

			require.False(t, reader.Next(), "unexpected record")
			if testReaderCases[i].fail {
				require.Error(t, reader.Err())
			}
		})
	}
}

const fuzzLen = 500

func generateRandomEntries(w *WL, records chan []byte) error {
	var recs [][]byte
	for i := range fuzzLen {
		var sz int64
		switch i % 5 {
		case 0, 1:
			sz = 50
		case 2, 3:
			sz = pageSize
		default:
			sz = pageSize * 8
		}
		n, err := rand.Int(rand.Reader, big.NewInt(sz))
		if err != nil {
			return err
		}
		rec := make([]byte, n.Int64())
		if _, err := rand.Read(rec); err != nil {
			return err
		}

		records <- rec

		// Randomly batch up records.
		recs = append(recs, rec)
		n, err = rand.Int(rand.Reader, big.NewInt(int64(4)))
		if err != nil {
			return err
		}
		if int(n.Int64()) < 3 {
			if err := w.Log(recs...); err != nil {
				return err
			}
			recs = recs[:0]
		}
	}
	return w.Log(recs...)
}

type multiReadCloser struct {
	reader  io.Reader
	closers []io.Closer
}

func (m *multiReadCloser) Read(p []byte) (n int, err error) {
	return m.reader.Read(p)
}

func (m *multiReadCloser) Close() error {
	return errors.Join(closeAll(m.closers))
}

func allSegments(dir string) (io.ReadCloser, error) {
	seg, err := listSegments(dir)
	if err != nil {
		return nil, err
	}

	var readers []io.Reader
	var closers []io.Closer
	for _, r := range seg {
		f, err := os.Open(filepath.Join(dir, r.name))
		if err != nil {
			return nil, err
		}
		readers = append(readers, f)
		closers = append(closers, f)
	}

	return &multiReadCloser{
		reader:  io.MultiReader(readers...),
		closers: closers,
	}, nil
}

func TestReaderFuzz(t *testing.T) {
	t.Parallel()
	constructors := maps.Clone(readerConstructors)
	constructors[lenientReaderName] = lenientReaderConstructor
	for name, fn := range constructors {
		for _, compress := range compression.Types() {
			t.Run(fmt.Sprintf("%s,compress=%s", name, compress), func(t *testing.T) {
				dir := t.TempDir()

				w, err := NewSize(nil, nil, dir, 128*pageSize, compress)
				require.NoError(t, err)

				// Buffering required as we're not reading concurrently.
				input := make(chan []byte, fuzzLen)
				err = generateRandomEntries(w, input)
				require.NoError(t, err)
				close(input)

				err = w.Close()
				require.NoError(t, err)

				sr, err := allSegments(w.Dir())
				require.NoError(t, err)
				defer sr.Close()

				reader := fn(sr)
				for expected := range input {
					require.True(t, reader.Next(), "expected record: %v", reader.Err())
					r := reader.Record()
					// Expected value may come as nil or empty slice, so it requires special comparison.
					if len(expected) == 0 {
						require.Empty(t, r)
					} else {
						require.Equal(t, expected, r, "read wrong record")
					}
				}
				require.False(t, reader.Next(), "unexpected record")
			})
		}
	}
}

func TestReaderFuzz_Live(t *testing.T) {
	t.Parallel()
	logger := promslog.NewNopLogger()
	for _, compress := range compression.Types() {
		t.Run(fmt.Sprintf("compress=%s", compress), func(t *testing.T) {
			dir := t.TempDir()

			w, err := NewSize(nil, nil, dir, 128*pageSize, compress)
			require.NoError(t, err)
			defer w.Close()

			// In the background, generate a stream of random records and write them
			// to the WAL.
			input := make(chan []byte, fuzzLen/10) // buffering required as we sometimes batch WAL writes.
			done := make(chan struct{})
			go func() {
				err := generateRandomEntries(w, input)
				require.NoError(t, err)
				time.Sleep(100 * time.Millisecond)
				close(done)
			}()

			// Tail the WAL and compare the results.
			m, _, err := Segments(w.Dir())
			require.NoError(t, err)

			seg, err := OpenReadSegment(SegmentName(dir, m))
			require.NoError(t, err)
			defer seg.Close()

			r := NewLiveReader(logger, nil, seg)
			segmentTicker := time.NewTicker(100 * time.Millisecond)
			readTicker := time.NewTicker(10 * time.Millisecond)

			readSegment := func(r *LiveReader) bool {
				for r.Next() {
					rec := r.Record()
					expected, ok := <-input
					require.True(t, ok, "unexpected record")
					// Expected value may come as nil or empty slice, so it requires special comparison.
					if len(expected) == 0 {
						require.Empty(t, rec)
					} else {
						require.Equal(t, expected, rec, "record does not match expected")
					}
				}
				require.Equal(t, io.EOF, r.Err(), "expected EOF, got: %v", r.Err())
				return true
			}

		outer:
			for {
				select {
				case <-segmentTicker.C:
					// check if new segments exist
					_, last, err := Segments(w.Dir())
					require.NoError(t, err)
					if last <= seg.i {
						continue
					}

					// read to end of segment.
					readSegment(r)

					fi, err := os.Stat(SegmentName(dir, seg.i))
					require.NoError(t, err)
					require.Equal(t, r.Offset(), fi.Size(), "expected to have read whole segment, but read %d of %d", r.Offset(), fi.Size())

					seg, err = OpenReadSegment(SegmentName(dir, seg.i+1))
					require.NoError(t, err)
					defer seg.Close()
					r = NewLiveReader(logger, nil, seg)

				case <-readTicker.C:
					readSegment(r)

				case <-done:
					readSegment(r)
					break outer
				}
			}

			require.Equal(t, io.EOF, r.Err(), "expected EOF")
		})
	}
}

func TestLiveReaderCorrupt_ShortFile(t *testing.T) {
	// Write a corrupt WAL segment, there is one record of pageSize in length,
	// but the segment is only half written.
	logger := promslog.NewNopLogger()
	dir := t.TempDir()

	w, err := NewSize(nil, nil, dir, pageSize, compression.None)
	require.NoError(t, err)

	rec := make([]byte, pageSize-recordHeaderSize)
	_, err = rand.Read(rec)
	require.NoError(t, err)

	err = w.Log(rec)
	require.NoError(t, err)

	err = w.Close()
	require.NoError(t, err)

	segmentFile, err := os.OpenFile(filepath.Join(dir, "00000000"), os.O_RDWR, 0o666)
	require.NoError(t, err)

	err = segmentFile.Truncate(pageSize / 2)
	require.NoError(t, err)

	err = segmentFile.Close()
	require.NoError(t, err)

	// Try and LiveReader it.
	m, _, err := Segments(w.Dir())
	require.NoError(t, err)

	seg, err := OpenReadSegment(SegmentName(dir, m))
	require.NoError(t, err)
	defer seg.Close()

	r := NewLiveReader(logger, nil, seg)
	require.False(t, r.Next(), "expected no records")
	require.Equal(t, io.EOF, r.Err(), "expected error, got: %v", r.Err())
}

func TestLiveReaderCorrupt_RecordTooLongAndShort(t *testing.T) {
	// Write a corrupt WAL segment, when record len > page size.
	logger := promslog.NewNopLogger()
	dir := t.TempDir()

	w, err := NewSize(nil, nil, dir, pageSize*2, compression.None)
	require.NoError(t, err)

	rec := make([]byte, pageSize-recordHeaderSize)
	_, err = rand.Read(rec)
	require.NoError(t, err)

	err = w.Log(rec)
	require.NoError(t, err)

	err = w.Close()
	require.NoError(t, err)

	segmentFile, err := os.OpenFile(filepath.Join(dir, "00000000"), os.O_RDWR, 0o666)
	require.NoError(t, err)

	// Override the record length
	buf := make([]byte, 3)
	buf[0] = byte(recFull)
	binary.BigEndian.PutUint16(buf[1:], 0xFFFF)
	_, err = segmentFile.WriteAt(buf, 0)
	require.NoError(t, err)

	err = segmentFile.Close()
	require.NoError(t, err)

	// Try and LiveReader it.
	m, _, err := Segments(w.Dir())
	require.NoError(t, err)

	seg, err := OpenReadSegment(SegmentName(dir, m))
	require.NoError(t, err)
	defer seg.Close()

	r := NewLiveReader(logger, NewLiveReaderMetrics(nil), seg)
	require.False(t, r.Next(), "expected no records")
	require.EqualError(t, r.Err(), "record length greater than a single page: 65542 > 32768", "expected error, got: %v", r.Err())
}

func TestReaderData(t *testing.T) {
	dir := os.Getenv("WALDIR")
	if dir == "" {
		return
	}

	constructors := maps.Clone(readerConstructors)
	constructors[lenientReaderName] = lenientReaderConstructor
	for name, fn := range constructors {
		t.Run(name, func(t *testing.T) {
			w, err := New(nil, nil, dir, compression.Snappy)
			require.NoError(t, err)

			sr, err := allSegments(dir)
			require.NoError(t, err)

			reader := fn(sr)
			for reader.Next() {
			}
			require.NoError(t, reader.Err())

			err = w.Repair(reader.Err(), LenientReader(name == lenientReaderName))
			require.NoError(t, err)
		})
	}
}

// closeAll closes all given closers while recording all errors.
func closeAll(cs []io.Closer) error {
	var errs []error
	for _, c := range cs {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

// TestLenientReaderFuzz writes a valid WAL, verifies the lenient reader
// recovers everything, then corrupts the WAL and verifies the reader never fabricates data.
// Guard invariant: every returned record must byte-match an originally
// written record, in the same relative order and lenient should recover at least as many
// records as strict.
func TestLenientReaderFuzz(t *testing.T) {
	t.Parallel()
	for _, compress := range compression.Types() {
		t.Run(fmt.Sprintf("compress=%s", compress), func(t *testing.T) {
			dir := t.TempDir()

			w, err := NewSize(nil, nil, dir, 128*pageSize, compress)
			require.NoError(t, err)

			input := make(chan []byte, fuzzLen)
			err = generateRandomEntries(w, input)
			require.NoError(t, err)
			close(input)
			require.NoError(t, w.Close())

			var written [][]byte
			for rec := range input {
				written = append(written, rec)
			}

			// Every record must round-trip, zero corruptions.
			sr, err := allSegments(dir)
			require.NoError(t, err)
			reader := NewReader(sr, Lenient(true))
			for i := 0; reader.Next(); i++ {
				require.Less(t, i, len(written))
				if len(written[i]) == 0 {
					require.Empty(t, reader.Record())
				} else {
					require.Equal(t, written[i], reader.Record())
				}
			}
			sr.Close()
			require.NoError(t, reader.Err())
			require.Equal(t, int64(0), reader.CorruptionsSkipped())

			// Corrupt the WAL with real-world patterns.
			rng := mathrand.New(mathrand.NewPCG(1, 2))
			segs, err := listSegments(dir)
			require.NoError(t, err)
			for i, seg := range segs {
				path := filepath.Join(dir, seg.name)
				raw, err := os.ReadFile(path)
				require.NoError(t, err)

				// Bit rot.
				for range len(raw) / 5000 {
					pos := rng.IntN(len(raw))
					raw[pos] ^= byte(1 + rng.IntN(255))
				}

				// ENOSPC: zero-fill a random span up to one page.
				if len(raw) > pageSize {
					start := rng.IntN(len(raw) - pageSize)
					clear(raw[start : start+rng.IntN(pageSize)])
				}

				// Crash: truncate last segment at non-page boundary.
				if i == len(segs)-1 && len(raw) > pageSize {
					raw = raw[:len(raw)-rng.IntN(pageSize)]
				}

				require.NoError(t, os.WriteFile(path, raw, 0o644))
			}

			// Every returned record must match a written record in the same relative order.
			sr, err = allSegments(dir)
			require.NoError(t, err)
			defer sr.Close()

			reader = NewReader(sr, Lenient(true))
			var j, recovered int
			for reader.Next() {
				rec := reader.Record()
				for j < len(written) && !bytes.Equal(rec, written[j]) {
					j++
				}
				require.Lessf(t, j, len(written),
					"recovered record %d not found or out of order", recovered)
				j++
				recovered++
			}

			require.GreaterOrEqual(t, reader.CorruptionsSkipped(), int64(1))
			t.Logf("recovered %d/%d records, skipped %d corruptions",
				recovered, len(written), reader.CorruptionsSkipped())

			// Lenient must recover at least as many records as strict.
			sr, err = allSegments(w.Dir())
			require.NoError(t, err)
			readerStrict := NewReader(sr, Lenient(false))
			recoveredStrict := 0
			for readerStrict.Next() {
				recoveredStrict++
			}
			sr.Close()

			require.GreaterOrEqual(t, recovered, recoveredStrict)
		})
	}
}

var testLenientReaderCases = []struct {
	t                     []rec
	exp                   [][]byte
	expCorruptionsSkipped int64
}{
	// No corruption.
	{
		t:   []rec{{recFull, data[:100]}, {recFirst, data[100:200]}, {recMiddle, data[200:300]}, {recLast, data[300:400]}},
		exp: [][]byte{data[:100], data[100:400]},
	},
	{
		t:   []rec{{recFull, data[:200]}, {recPageTerm, make([]byte, pageSize-200-recordHeaderSize-1)}, {recFull, data[200:400]}},
		exp: [][]byte{data[:200], data[200:400]},
	},
	{
		t:   []rec{{recFull, data[:pageSize-recordHeaderSize-1]}, {recPageTerm, nil}, {recFull, data[:200]}},
		exp: [][]byte{data[:pageSize-recordHeaderSize-1], data[:200]},
	},
	{
		t: []rec{},
	},
	// Orphan MiddleRec/LastRec.
	{t: []rec{{recMiddle, data[:200]}}, expCorruptionsSkipped: 1},
	{t: []rec{{recLast, data[:200]}}, expCorruptionsSkipped: 1},
	{
		t:                     []rec{{recMiddle, data[:100]}, {recFull, data[100:200]}},
		exp:                   [][]byte{data[100:200]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recLast, data[:100]}, {recFull, data[100:200]}},
		exp:                   [][]byte{data[100:200]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recMiddle, data[:100]}, {recFirst, data[100:200]}, {recLast, data[200:400]}},
		exp:                   [][]byte{data[100:400]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recMiddle, data[:100]}, {recLast, data[100:200]}},
		expCorruptionsSkipped: 2,
	},
	{
		t:                     []rec{{recMiddle, data[:100]}, {recLast, data[100:200]}, {recFull, data[200:400]}},
		exp:                   [][]byte{data[200:400]},
		expCorruptionsSkipped: 2,
	},
	{
		t:                     []rec{{recMiddle, data[:100]}, {recMiddle, data[100:200]}, {recFull, data[200:400]}},
		exp:                   [][]byte{data[200:400]},
		expCorruptionsSkipped: 2,
	},

	// Unexpected FirstRec/FullRec.
	{
		t:                     []rec{{recFirst, data[:100]}, {recFull, data[100:200]}},
		exp:                   [][]byte{data[100:200]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recFirst, data[:100]}, {recFirst, data[100:200]}, {recLast, data[200:300]}},
		exp:                   [][]byte{data[100:300]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recFirst, data[:100]}, {recMiddle, data[100:200]}, {recFull, data[200:400]}},
		exp:                   [][]byte{data[200:400]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recFirst, data[:100]}, {recMiddle, data[100:200]}, {recFirst, data[200:300]}, {recLast, data[300:400]}},
		exp:                   [][]byte{data[200:400]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recFirst, data[:100]}, {recMiddle, data[100:200]}, {recFirst, data[200:300]}, {recMiddle, data[300:400]}, {recLast, data[400:500]}},
		exp:                   [][]byte{data[200:500]},
		expCorruptionsSkipped: 1,
	},
	// Valid record, broken sequence, valid record.
	{
		t:                     []rec{{recFull, data[:100]}, {recMiddle, data[100:200]}, {recFull, data[200:300]}},
		exp:                   [][]byte{data[:100], data[200:300]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recFull, data[:100]}, {recLast, data[100:200]}, {recFull, data[200:300]}},
		exp:                   [][]byte{data[:100], data[200:300]},
		expCorruptionsSkipped: 1,
	},
	{
		t:                     []rec{{recFirst, data[:100]}, {recLast, data[100:200]}, {recMiddle, data[200:300]}, {recFull, data[300:400]}},
		exp:                   [][]byte{data[:200], data[300:400]},
		expCorruptionsSkipped: 1,
	},
	// Mixed invalid records.
	{
		t:                     []rec{{recMiddle, data[:100]}, {recFirst, data[100:200]}, {recFull, data[200:400]}},
		exp:                   [][]byte{data[200:400]},
		expCorruptionsSkipped: 2,
	},
	{
		t:                     []rec{{recFirst, data[:100]}, {recFirst, data[100:200]}, {recFull, data[200:400]}},
		exp:                   [][]byte{data[200:400]},
		expCorruptionsSkipped: 2,
	},
	// Page-level corruption.
	{
		t:                     []rec{{recFull, data[:100]}, {recPageTerm, append(make([]byte, pageSize-recordHeaderSize-102), 1)}},
		exp:                   [][]byte{data[:100]},
		expCorruptionsSkipped: 1,
	},
	// Trailing torn record.
	{
		t:                     []rec{{recFirst, data[:100]}, {recFull, data[100:200]}, {recFirst, data[200:300]}},
		exp:                   [][]byte{data[100:200]},
		expCorruptionsSkipped: 1,
	},
}

func TestLenientReader(t *testing.T) {
	t.Parallel()
	for i, c := range testLenientReaderCases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			var buf []byte
			for _, r := range c.t {
				buf = append(buf, encodedRecord(r.t, r.b)...)
			}
			r := NewReader(bytes.NewReader(buf), Lenient(true))

			for j := 0; r.Next(); j++ {
				t.Logf("record %d", j)
				require.Less(t, j, len(c.exp), "received more records than expected")
				require.Equal(t, c.exp[j], r.Record(), "Bytes within record did not match expected Bytes")
			}
			require.NoError(t, r.Err())
			require.Equal(t, c.expCorruptionsSkipped, r.CorruptionsSkipped())
		})
	}
}

// failAfterReader serves data normally from an inner bytes.Reader,
// then returns err on any read after failAt bytes have been consumed.
type failAfterReader struct {
	inner  *bytes.Reader
	read   int
	failAt int
	err    error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.read >= r.failAt {
		return 0, r.err
	}
	n, err := r.inner.Read(p)
	r.read += n
	if r.read >= r.failAt {
		return n, r.err
	}
	return n, err
}

// TestLenientReaderCorruption tests corruption that requires manually
// constructed byte streams: CRC mismatch, invalid size, unknown record
// type, truncated stream, and I/O errors during corruption recovery.
func TestLenientReaderCorruption(t *testing.T) {
	t.Parallel()
	var corrErr *WLCorruptionErr
	t.Run("crc_mismatch_then_valid", func(t *testing.T) {
		corrupted := encodedRecord(recFull, data[:pageSize-recordHeaderSize])
		corrupted[recordHeaderSize] ^= 0xff
		buf := append(corrupted, encodedRecord(recFull, data[:200])...)

		r := NewReader(bytes.NewReader(buf), Lenient(true))
		require.True(t, r.Next())
		require.Equal(t, data[:200], r.Record())

		require.False(t, r.Next())
		require.NoError(t, r.Err())
		require.Equal(t, int64(1), r.CorruptionsSkipped())
	})

	t.Run("crc_mismatch_then_eof", func(t *testing.T) {
		corrupted := encodedRecord(recFull, data[:100])
		corrupted[recordHeaderSize] ^= 0xff

		r := NewReader(bytes.NewReader(corrupted), Lenient(true))
		require.False(t, r.Next())
		require.NoError(t, r.Err())
		require.Equal(t, int64(1), r.CorruptionsSkipped())
	})

	t.Run("two_crc_corruptions_then_valid", func(t *testing.T) {
		page1 := encodedRecord(recFull, data[:pageSize-recordHeaderSize])
		page1[recordHeaderSize] ^= 0xff
		page2 := encodedRecord(recFull, data[:pageSize-recordHeaderSize])
		page2[recordHeaderSize] ^= 0xff
		buf := append(append(page1, page2...), encodedRecord(recFull, data[:200])...)

		r := NewReader(bytes.NewReader(buf), Lenient(true))
		require.True(t, r.Next())
		require.Equal(t, data[:200], r.Record())
		require.NoError(t, r.Err())
		require.Equal(t, int64(2), r.CorruptionsSkipped())

		require.False(t, r.Next())
		require.NoError(t, r.Err())
		require.Equal(t, int64(2), r.CorruptionsSkipped())
	})

	t.Run("invalid_record_size", func(t *testing.T) {
		page := make([]byte, pageSize)
		page[0] = byte(recFull)
		binary.BigEndian.PutUint16(page[1:], pageSize)
		buf := append(page, encodedRecord(recFull, data[:200])...)

		r := NewReader(bytes.NewReader(buf), Lenient(true))
		require.True(t, r.Next())
		require.Equal(t, data[:200], r.Record())
		require.Equal(t, int64(1), r.CorruptionsSkipped())

		require.False(t, r.Next())
		require.NoError(t, r.Err())
		require.Equal(t, int64(1), r.CorruptionsSkipped())
	})

	t.Run("unknown_record_type", func(t *testing.T) {
		rec := encodedRecord(recFull, data[:pageSize-recordHeaderSize])
		rec[0] = 77
		buf := append(rec, encodedRecord(recFull, data[:200])...)

		r := NewReader(bytes.NewReader(buf), Lenient(true))
		require.True(t, r.Next())
		require.Equal(t, data[:200], r.Record())
		require.Equal(t, int64(1), r.CorruptionsSkipped())

		require.False(t, r.Next())
		require.NoError(t, r.Err())
		require.Equal(t, int64(1), r.CorruptionsSkipped())
	})

	t.Run("truncated_header", func(t *testing.T) {
		buf := make([]byte, 3)
		buf[0] = byte(recFull)

		r := NewReader(bytes.NewReader(buf), Lenient(true))
		require.False(t, r.Next())
		require.ErrorAs(t, r.Err(), &corrErr)
		require.Equal(t, int64(0), r.CorruptionsSkipped())
	})

	t.Run("truncated_data", func(t *testing.T) {
		rec := encodedRecord(recFull, data[:100])
		truncated := rec[:recordHeaderSize+50]

		r := NewReader(bytes.NewReader(truncated), Lenient(true))
		require.False(t, r.Next())
		require.ErrorAs(t, r.Err(), &corrErr)
		require.Equal(t, int64(0), r.CorruptionsSkipped())
	})

	t.Run("truncated_pageterm_padding", func(t *testing.T) {
		buf := encodedRecord(recFull, data[:100])
		buf = append(buf, 0)
		// Not all the rest of the page.
		buf = append(buf, make([]byte, 10)...)

		r := NewReader(bytes.NewReader(buf), Lenient(true))
		require.True(t, r.Next())
		require.Equal(t, data[:100], r.Record())

		require.False(t, r.Next())
		require.ErrorAs(t, r.Err(), &corrErr)
		require.Equal(t, int64(0), r.CorruptionsSkipped())
	})

	t.Run("corruption_recovery_io_error", func(t *testing.T) {
		corrupted := encodedRecord(recFull, data[:100])
		corrupted[recordHeaderSize] ^= 0xff
		allData := append(corrupted, make([]byte, 500)...)
		errIO := errors.New("disk read error")
		rdr := &failAfterReader{
			inner:  bytes.NewReader(allData),
			failAt: 300, // Past the record.
			err:    errIO,
		}

		r := NewReader(rdr, Lenient(true))
		require.False(t, r.Next())
		require.ErrorAs(t, r.Err(), &corrErr)
		require.Equal(t, int64(0), r.CorruptionsSkipped())
	})

	t.Run("torn_record", func(t *testing.T) {
		buf := encodedRecord(recFirst, data[:100])
		r := NewReader(bytes.NewReader(buf), Lenient(true))
		require.False(t, r.Next())
		require.NoError(t, r.Err())
		require.Equal(t, int64(0), r.CorruptionsSkipped())
	})
}

func TestValidateRecord(t *testing.T) {
	cases := []struct {
		name   string
		typ    recType
		i      int
		action recAction
		hasErr bool
	}{
		// recFull: valid only at i==0.
		{"Full/i=0", recFull, 0, acceptRec, false},
		{"Full/i=1", recFull, 1, resetRec, true},
		{"Full/i=100", recFull, 100, resetRec, true},

		// recFirst: valid only at i==0.
		{"First/i=0", recFirst, 0, acceptRec, false},
		{"First/i=1", recFirst, 1, resetRec, true},
		{"First/i=100", recFirst, 100, resetRec, true},

		// recMiddle: valid only at i>0.
		{"Middle/i=0", recMiddle, 0, skipRec, true},
		{"Middle/i=1", recMiddle, 1, acceptRec, false},
		{"Middle/i=100", recMiddle, 100, acceptRec, false},

		// recLast: valid only at i>0.
		{"Last/i=0", recLast, 0, skipRec, true},
		{"Last/i=1", recLast, 1, acceptRec, false},
		{"Last/i=100", recLast, 100, acceptRec, false},

		// Unknown types — always rejectRec regardless of i.
		{"PageTerm/i=0", recPageTerm, 0, rejectRec, true},
		{"Type5/i=0", recType(5), 0, rejectRec, true},
		{"Type5/i=1", recType(5), 1, rejectRec, true},
		{"Type255/i=0", recType(255), 0, rejectRec, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			action, err := validateRecord(c.typ, c.i)
			require.Equal(t, c.action, action)
			if c.hasErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
