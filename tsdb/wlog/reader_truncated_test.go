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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/util/compression"
)

// truncateSegment truncates segment 0 of the WAL in dir to size bytes.
func truncateSegment(t *testing.T, dir string, size int) {
	t.Helper()

	seg := filepath.Join(dir, "00000000")
	data, err := os.ReadFile(seg)
	require.NoError(t, err)
	require.Less(t, size, len(data))
	require.NoError(t, os.WriteFile(seg, data[:size], 0o600))
}

// replay reads every record in the WAL in dir and returns the lengths of the
// records it got before the reader stopped.
func replay(t *testing.T, dir string) ([]int, error) {
	t.Helper()

	sr, err := NewSegmentsReader(dir)
	require.NoError(t, err)
	defer sr.Close()

	r := NewReader(sr)
	var lengths []int
	for r.Next() {
		lengths = append(lengths, len(r.Record()))
	}
	return lengths, r.Err()
}

// TestReaderTruncatedRecordHeader covers a segment torn inside a record header.
// segmentBufReader pads the end of a short segment with zeros so that Err can
// report the right segment, and those zero bytes decode as a record with a zero
// length and a zero checksum, which is the CRC32 of an empty payload. The
// reader must report the truncation instead of returning that phantom record.
func TestReaderTruncatedRecordHeader(t *testing.T) {
	dir := t.TempDir()
	wl, err := NewSize(nil, nil, dir, 128*1024, compression.Snappy)
	require.NoError(t, err)
	require.NoError(t, wl.Log(bytes.Repeat([]byte("prometheus-tsdb-wal-record-"), 20)))
	require.NoError(t, wl.Close())

	// Keep only the record type byte, so the rest of the header is padding.
	truncateSegment(t, dir, 1)

	lengths, err := replay(t, dir)
	require.Error(t, err)
	require.Empty(t, lengths, "a truncated header must not produce a record")
}

// TestReaderTruncatedMultiFragment covers a record split across a page boundary
// whose second fragment was never written.
func TestReaderTruncatedMultiFragment(t *testing.T) {
	dir := t.TempDir()
	wl, err := NewSize(nil, nil, dir, 128*1024, compression.None)
	require.NoError(t, err)

	rec := make([]byte, 50000) // Spans page 0 as recFirst and page 1 as recLast.
	for i := range rec {
		rec[i] = byte(i)
	}
	require.NoError(t, wl.Log(rec))
	require.NoError(t, wl.Close())

	// Keep the recFirst fragment and the recLast type byte only.
	truncateSegment(t, dir, pageSize+1)

	lengths, err := replay(t, dir)
	require.Error(t, err)
	require.Empty(t, lengths, "a truncated record must not be returned as its prefix")
}

// TestReaderTruncatedRecordHeaderAtOffset covers a reader created with an
// offset, as tsdb.Open does when replaying from a checkpoint. The offset has to
// count towards the position in the segment, otherwise a truncation after the
// offset is measured from zero and the padding is accepted.
func TestReaderTruncatedRecordHeaderAtOffset(t *testing.T) {
	dir := t.TempDir()

	// Page 0 holds a recFirst fragment that fills it exactly; page 1 starts with
	// the recFull type byte and then the file ends.
	var buf []byte
	buf = append(buf, encodedRecord(recFirst, make([]byte, pageSize-recordHeaderSize))...)
	buf = append(buf, byte(recFull))
	require.Len(t, buf, pageSize+1)

	path := filepath.Join(dir, "00000000")
	require.NoError(t, os.WriteFile(path, buf, 0o600))

	seg, err := OpenReadSegment(path)
	require.NoError(t, err)
	defer seg.Close()

	sr, err := NewSegmentBufReaderWithOffset(pageSize, seg)
	require.NoError(t, err)
	defer sr.Close()

	r := NewReader(sr)
	var lengths []int
	for r.Next() {
		lengths = append(lengths, len(r.Record()))
	}
	require.Error(t, r.Err(), "a truncated header was accepted when reading from an offset")
	require.Empty(t, lengths)
}
