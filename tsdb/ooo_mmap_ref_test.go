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
	"os"
	"path/filepath"
	"testing"
	"time"

	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/wlog"
	"github.com/prometheus/prometheus/util/compression"
)

func testOOOMmapRef(seq, offset uint64) chunks.ChunkDiskMapperRef {
	return chunks.ChunkDiskMapperRef((seq << 32) | offset)
}

func TestMinOOOMmapRefRoundTripAndValidation(t *testing.T) {
	chunksDir := filepath.Join(t.TempDir(), "chunks_head")

	ref, ok, err := readMinOOOMmapRef(chunksDir)
	require.NoError(t, err)
	require.False(t, ok)
	require.Zero(t, ref)

	want := testOOOMmapRef(3, 1024)
	require.NoError(t, writeMinOOOMmapRef(chunksDir, want))

	got, ok, err := readMinOOOMmapRef(chunksDir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want, got)

	// Overwrite atomically with a higher reference.
	want2 := testOOOMmapRef(5, 4096)
	require.NoError(t, writeMinOOOMmapRef(chunksDir, want2))
	got, ok, err = readMinOOOMmapRef(chunksDir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want2, got)

	// Deleting removes the file cleanly; deleting again is a no-op.
	require.NoError(t, deleteMinOOOMmapRef(chunksDir))
	require.NoError(t, deleteMinOOOMmapRef(chunksDir))
	_, ok, err = readMinOOOMmapRef(chunksDir)
	require.NoError(t, err)
	require.False(t, ok)

	// Corrupt checksum, unsupported version, bad magic, and wrong size must fail cleanly.
	require.NoError(t, writeMinOOOMmapRef(chunksDir, want))
	path := filepath.Join(chunksDir, minOOOMmapRefFilename)
	data, err := os.ReadFile(path)
	require.NoError(t, err)

	badCRC := append([]byte(nil), data...)
	badCRC[16] ^= 0xff
	require.NoError(t, os.WriteFile(path, badCRC, 0o600))
	_, ok, err = readMinOOOMmapRef(chunksDir)
	require.ErrorContains(t, err, "checksum")
	require.False(t, ok)

	badVer := append([]byte(nil), data...)
	badVer[4] = 2
	require.NoError(t, os.WriteFile(path, badVer, 0o600))
	_, ok, err = readMinOOOMmapRef(chunksDir)
	require.ErrorContains(t, err, "version")
	require.False(t, ok)

	badMagic := append([]byte(nil), data...)
	badMagic[0] = 'X'
	require.NoError(t, os.WriteFile(path, badMagic, 0o600))
	_, ok, err = readMinOOOMmapRef(chunksDir)
	require.ErrorContains(t, err, "magic")
	require.False(t, ok)

	require.NoError(t, os.WriteFile(path, data[:10], 0o600))
	_, ok, err = readMinOOOMmapRef(chunksDir)
	require.ErrorContains(t, err, "size")
	require.False(t, ok)
}

func TestHeadInitSkipsMinOOOMmapRefWhenWALDisabledWithoutSnapshot(t *testing.T) {
	dir := t.TempDir()
	staleRef := testOOOMmapRef(2, 256)
	require.NoError(t, writeMinOOOMmapRef(mmappedChunksDir(dir), staleRef))

	opts := DefaultHeadOptions()
	opts.ChunkDirRoot = dir
	opts.EnableMemorySnapshotOnShutdown = false

	h, err := NewHead(nil, nil, nil, nil, opts, NewHeadStats())
	require.NoError(t, err)
	defer func() { require.NoError(t, h.Close()) }()

	require.NoError(t, h.Init(0))
	require.Zero(t, h.minOOOMmapRef.Load())

	// truncateOOO must also skip persisting when WAL and snapshots are both disabled.
	require.NoError(t, h.truncateOOO(0, testOOOMmapRef(3, 512)))
	got, ok, err := readMinOOOMmapRef(mmappedChunksDir(dir))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, staleRef, got)
}

func TestHeadInitClampsMinOOOMmapRef(t *testing.T) {
	t.Run("lastMmapRef == 0 deletes stale file and preserves new OOO chunks", func(t *testing.T) {
		opts := DefaultOptions()
		opts.OutOfOrderTimeWindow = (3 * time.Hour).Milliseconds()
		opts.OutOfOrderCapMax = 5

		dir := t.TempDir()
		db, err := Open(dir, nil, nil, opts, nil)
		require.NoError(t, err)
		db.DisableCompactions()

		m := labels.FromStrings("__name__", "m")
		hour := time.Hour.Milliseconds()
		app := db.AppenderV2(t.Context())
		ref, err := app.Append(0, m, 0, 2*hour, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		require.NoError(t, app.Commit())
		require.NoError(t, db.Close())

		// Simulate wiped chunks_head with a stale high min_ooo_mmap_ref left behind.
		chunksDir := mmappedChunksDir(dir)
		require.NoError(t, os.RemoveAll(chunksDir))
		require.NoError(t, writeMinOOOMmapRef(chunksDir, testOOOMmapRef(5, 1024)))

		db2, err := Open(dir, nil, nil, opts, nil)
		require.NoError(t, err)
		require.Zero(t, db2.head.minOOOMmapRef.Load())

		_, ok, err := readMinOOOMmapRef(chunksDir)
		require.NoError(t, err)
		require.False(t, ok, "stale min_ooo_mmap_ref must be deleted when chunks_head has no chunks")

		// Append > OutOfOrderCapMax OOO samples so a new chunk is mmapped at 000001.
		app = db2.AppenderV2(t.Context())
		for i := range 7 {
			ts := hour + int64(i)*time.Minute.Milliseconds()
			_, err = app.Append(ref, m, 0, ts, float64(10+i), nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
		require.NoError(t, db2.Close())

		db3, err := Open(dir, nil, nil, opts, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, db3.Close()) }()

		q, err := db3.Querier(hour, hour+6*time.Minute.Milliseconds())
		require.NoError(t, err)
		res := query(t, q, labels.MustNewMatcher(labels.MatchEqual, "__name__", "m"))
		require.Len(t, res[m.String()], 7, "new OOO chunks after clamping must survive GC and restart")
	})

	t.Run("0 < lastMmapRef < minOOOMmapRef after trailing corruption clamps to lastMmapRef", func(t *testing.T) {
		h, _ := newTestHead(t, 10000, compression.None, true)
		dir := h.opts.ChunkDirRoot
		chunksDir := mmappedChunksDir(dir)

		// Cut 3 mmapped segments so segment 1 stays valid after corrupting segment 2.
		for i := range 3 {
			s, _, _ := h.getOrCreate(uint64(i+1), labels.FromStrings("a", string(rune('a'+i))), false)
			cOpts := chunkOpts{chunkRange: 10000}
			ok, _ := s.append(0, int64(i*10000), float64(i), 0, cOpts)
			require.True(t, ok)
			ok, _ = s.append(0, int64(i*10000+9999), float64(i+1), 0, cOpts)
			require.True(t, ok)
			if i > 0 {
				h.chunkDiskMapper.CutNewFile()
			}
			s.mmapChunks(h.chunkDiskMapper)
		}
		require.NoError(t, h.Close())

		files, err := os.ReadDir(chunksDir)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(files), 2)

		// Corrupt the 2nd segment file so removeCorruptedMmappedChunks truncates back to segment 1.
		f, err := os.OpenFile(filepath.Join(chunksDir, files[1].Name()), os.O_WRONLY, 0o666)
		require.NoError(t, err)
		_, err = f.WriteAt([]byte{67, 88}, chunks.HeadChunkFileHeaderSize+2)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		// Persist a min_ooo_mmap_ref beyond segment 1.
		require.NoError(t, writeMinOOOMmapRef(chunksDir, testOOOMmapRef(10, 4096)))

		wal, err := wlog.NewSize(nil, nil, filepath.Join(dir, "wal"), 32768, compression.None)
		require.NoError(t, err)
		opts := newTestHeadDefaultOptions(10000, true)
		opts.ChunkDirRoot = dir
		h2, err := NewHead(nil, nil, wal, nil, opts, NewHeadStats())
		require.NoError(t, err)
		defer func() { require.NoError(t, h2.Close()) }()

		require.NoError(t, h2.Init(0))
		clamped := chunks.ChunkDiskMapperRef(h2.minOOOMmapRef.Load())
		seq, _ := clamped.Unpack()
		require.Equal(t, 1, seq)

		persisted, ok, err := readMinOOOMmapRef(chunksDir)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, clamped, persisted)
	})
}

func TestLoadWBLMmapMarkerHandlesMinOOOMmapRef(t *testing.T) {
	h, _ := newTestHead(t, 10000, compression.None, true)
	minRef := testOOOMmapRef(2, 100)
	h.minOOOMmapRef.Store(uint64(minRef))

	// Prepare three known series with live oooHeadChunks covering <, ==, and > minOOOMmapRef;
	// all known-series markers must still clear oooHeadChunk so uncompacted samples already
	// mmapped before a crash/compaction are not re-mmapped past minOOOMmapRef on restart.
	sBelow, _, _ := h.getOrCreate(1, labels.FromStrings("__name__", "below_ooo"), false)
	sBelow.ooo = &memSeriesOOOFields{oooHeadChunk: &oooHeadChunk{minTime: 10, maxTime: 20}}
	sEqual, _, _ := h.getOrCreate(2, labels.FromStrings("__name__", "equal_ooo"), false)
	sEqual.ooo = &memSeriesOOOFields{oooHeadChunk: &oooHeadChunk{minTime: 10, maxTime: 20}}
	sAbove, _, _ := h.getOrCreate(3, labels.FromStrings("__name__", "above_ooo"), false)
	sAbove.ooo = &memSeriesOOOFields{oooHeadChunk: &oooHeadChunk{minTime: 10, maxTime: 20}}

	wblDir := filepath.Join(h.opts.ChunkDirRoot, "wbl")
	wl, err := wlog.NewSize(nil, nil, wblDir, 32768, compression.None)
	require.NoError(t, err)

	var enc record.Encoder
	buf := enc.MmapMarkers([]record.RefMmapMarker{
		// Initial marker with MmapRef == 0 for an unknown series must still count.
		{Ref: 999, MmapRef: 0},
		// Already-compacted markers (< and == minOOOMmapRef) for unknown series must not count.
		{Ref: 998, MmapRef: testOOOMmapRef(1, 50)},
		{Ref: 997, MmapRef: minRef},
		// Unknown series marker strictly above minOOOMmapRef must count.
		{Ref: 996, MmapRef: testOOOMmapRef(3, 50)},
		// Known series markers at <, ==, and > minOOOMmapRef must all clear oooHeadChunk.
		{Ref: sBelow.ref, MmapRef: testOOOMmapRef(1, 50)},
		{Ref: sEqual.ref, MmapRef: minRef},
		{Ref: sAbove.ref, MmapRef: testOOOMmapRef(3, 50)},
	}, nil)
	require.NoError(t, wl.Log(buf))
	require.NoError(t, wl.Close())

	sr, err := wlog.NewSegmentsReader(wblDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, sr.Close()) }()

	lastMmapRef := testOOOMmapRef(4, 0)
	require.NoError(t, h.loadWBL(wlog.NewReader(sr), labels.NewSymbolTable(), map[chunks.HeadSeriesRef]chunks.HeadSeriesRef{}, lastMmapRef))

	require.Nil(t, sBelow.ooo.oooHeadChunk, "known-series marker < minOOOMmapRef must still clear oooHeadChunk")
	require.Nil(t, sEqual.ooo.oooHeadChunk, "known-series marker == minOOOMmapRef must still clear oooHeadChunk")
	require.Nil(t, sAbove.ooo.oooHeadChunk, "known-series marker > minOOOMmapRef must clear oooHeadChunk")
	require.Equal(t, 2.0, prom_testutil.ToFloat64(h.metrics.wblReplayUnknownRefsTotal.WithLabelValues("mmap_markers")))
}

func TestCompactOOOHeadPersistFailureLeavesLastGarbageCollectedMmapRefUnchanged(t *testing.T) {
	opts := DefaultOptions()
	opts.OutOfOrderTimeWindow = (3 * time.Hour).Milliseconds()
	opts.OutOfOrderCapMax = 5
	opts.MinBlockDuration = (2 * time.Hour).Milliseconds()
	opts.MaxBlockDuration = (2 * time.Hour).Milliseconds()

	db := newTestDB(t, withOpts(opts))
	db.DisableCompactions()

	m := labels.FromStrings("__name__", "m")
	hour := time.Hour.Milliseconds()
	app := db.AppenderV2(t.Context())
	mRef, err := app.Append(0, m, 0, 2*hour, 1, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	for i := range 7 {
		ts := 30*time.Minute.Milliseconds() + int64(i)*time.Minute.Milliseconds()
		_, err = app.Append(mRef, m, 0, ts, float64(i), nil, nil, storage.AOptions{})
		require.NoError(t, err)
	}
	require.NoError(t, app.Commit())

	// Block writeMinOOOMmapRef by placing a directory at the temp file path.
	chunksDir := mmappedChunksDir(db.Dir())
	require.NoError(t, os.MkdirAll(chunksDir, 0o777))
	blockerDir := filepath.Join(chunksDir, minOOOMmapRefFilename+".tmp")
	require.NoError(t, os.MkdirAll(blockerDir, 0o777))

	err = db.compactOOOHead(t.Context())
	require.ErrorContains(t, err, "persist min ooo mmap ref")
	require.Zero(t, db.lastGarbageCollectedMmapRef)
	require.Zero(t, db.head.minOOOMmapRef.Load())
}
