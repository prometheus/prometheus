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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/util/compression"
)

func TestOOOGCWatermarkFile(t *testing.T) {
	dir := t.TempDir()
	ref, ok, err := readOOOGCWatermark(dir)
	require.NoError(t, err)
	require.False(t, ok)
	require.Zero(t, ref)

	want := chunks.ChunkDiskMapperRef(uint64(2)<<32 | 123)
	require.NoError(t, writeOOOGCWatermark(dir, want))
	got, ok, err := readOOOGCWatermark(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, want, got)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, oooGCWatermarkFilename, entries[0].Name())

	path := filepath.Join(dir, oooGCWatermarkFilename)
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	for name, data := range map[string][]byte{
		"bad magic": func() []byte {
			b := append([]byte(nil), original...)
			b[0] = 'X'
			return b
		}(),
		"truncated": original[:len(original)-1],
		"bad checksum": func() []byte {
			b := append([]byte(nil), original...)
			b[len(b)-1] ^= 1
			return b
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, data, 0o600))
			_, _, err := readOOOGCWatermark(dir)
			require.Error(t, err)
		})
	}
}

func TestTruncateOOORetriesFailedWatermarkPersistence(t *testing.T) {
	opts := newTestHeadDefaultOptions(10000, true)
	h, _ := newTestHeadWithOptions(t, compression.None, opts)
	wmPath := filepath.Join(h.opts.ChunkDirRoot, oooGCWatermarkFilename)
	require.NoError(t, os.Mkdir(wmPath, 0o700))

	newRef := chunks.ChunkDiskMapperRef(uint64(1) << 32)
	err := h.truncateOOO(0, newRef)
	require.Error(t, err)
	require.Zero(t, h.minOOOMmapRef.Load())

	require.NoError(t, os.Remove(wmPath))
	require.NoError(t, h.truncateOOO(0, newRef))
	require.Equal(t, uint64(newRef), h.minOOOMmapRef.Load())
	got, ok, err := readOOOGCWatermark(h.opts.ChunkDirRoot)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, newRef, got)
}

func TestTruncateOOOWatermarkIsMonotonic(t *testing.T) {
	opts := newTestHeadDefaultOptions(10000, true)
	h, _ := newTestHeadWithOptions(t, compression.None, opts)
	high := chunks.ChunkDiskMapperRef(uint64(5) << 32)
	require.NoError(t, writeOOOGCWatermark(h.opts.ChunkDirRoot, high))
	h.oooGCWatermark.Store(uint64(high))
	h.oooGCWatermarkPersisted = true
	before, err := os.ReadFile(filepath.Join(h.opts.ChunkDirRoot, oooGCWatermarkFilename))
	require.NoError(t, err)

	lower := chunks.ChunkDiskMapperRef(uint64(3) << 32)
	require.NoError(t, h.truncateOOO(0, lower))
	require.Equal(t, uint64(high), h.minOOOMmapRef.Load())
	require.Equal(t, uint64(high), h.oooGCWatermark.Load())
	after, err := os.ReadFile(filepath.Join(h.opts.ChunkDirRoot, oooGCWatermarkFilename))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestChunkDiskMapperSequenceFloor(t *testing.T) {
	opts := newTestHeadDefaultOptions(10000, true)
	opts.ChunkWriteQueueSize = 0
	h, _ := newTestHeadWithOptions(t, compression.None, opts)
	require.NoError(t, h.chunkDiskMapper.SetSequenceFloor(5))
	require.NoError(t, h.chunkDiskMapper.DeleteCorrupted(&chunks.ChunkCorruptionErr{
		FileIndex: 0,
		Err:       os.ErrInvalid,
	}))
	chunk := chunkenc.NewXORChunk()
	var writeErr error
	ref := h.chunkDiskMapper.WriteChunk(10, 100, 200, chunk, true, func(err error) { writeErr = err })
	require.NoError(t, writeErr)
	seq, _ := ref.Unpack()
	require.Greater(t, seq, 5)
}

func TestInitAppliesOOOGCWatermarkSequenceFloor(t *testing.T) {
	opts := newTestHeadDefaultOptions(10000, true)
	opts.ChunkWriteQueueSize = 0
	h, _ := newTestHeadWithOptions(t, compression.None, opts)
	high := chunks.ChunkDiskMapperRef(uint64(5) << 32)
	require.NoError(t, writeOOOGCWatermark(h.opts.ChunkDirRoot, high))
	require.NoError(t, h.Init(0))
	require.Equal(t, uint64(high), h.minOOOMmapRef.Load())

	chunk := chunkenc.NewXORChunk()
	var writeErr error
	ref := h.chunkDiskMapper.WriteChunk(10, 100, 200, chunk, true, func(err error) { writeErr = err })
	require.NoError(t, writeErr)
	seq, _ := ref.Unpack()
	require.Greater(t, seq, 5)
}

func TestChunkDiskMapperSequenceFloorCreatesConsecutiveGapFiles(t *testing.T) {
	dir := t.TempDir()
	cdm, err := chunks.NewChunkDiskMapper(nil, dir, chunkenc.NewPool(), chunks.DefaultWriteBufferSize, 0)
	require.NoError(t, err)
	chunk := chunkenc.NewXORChunk()
	write := func(mapper *chunks.ChunkDiskMapper) chunks.ChunkDiskMapperRef {
		var writeErr error
		ref := mapper.WriteChunk(10, 100, 200, chunk, true, func(err error) { writeErr = err })
		require.NoError(t, writeErr)
		return ref
	}
	write(cdm)
	cdm.CutNewFile()
	write(cdm)
	require.NoError(t, cdm.SetSequenceFloor(5))
	require.NoError(t, cdm.DeleteCorrupted(&chunks.ChunkCorruptionErr{
		FileIndex: 2,
		Err:       os.ErrInvalid,
	}))
	ref := write(cdm)
	seq, _ := ref.Unpack()
	require.Greater(t, seq, 5)
	require.NoError(t, cdm.Close())

	reopened, err := chunks.NewChunkDiskMapper(nil, dir, chunkenc.NewPool(), chunks.DefaultWriteBufferSize, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for i, entry := range entries {
		require.Equal(t, fmt.Sprintf("%06d", i+1), entry.Name())
	}
}

func TestOpenFailsOnCorruptOOOGCWatermark(t *testing.T) {
	dir := t.TempDir()
	opts := DefaultOptions()
	db := newTestDB(t, withDir(dir), withOpts(opts))
	require.NoError(t, db.Close())

	path := filepath.Join(dir, oooGCWatermarkFilename)
	require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
	failed, err := Open(dir, nil, nil, opts, nil)
	require.Nil(t, failed)
	var startupErr *errStartupMetadata
	require.ErrorAs(t, err, &startupErr)

	require.NoError(t, os.WriteFile(path, encodeOOOGCWatermark(chunks.ChunkDiskMapperRef(uint64(2)<<32)), 0o600))
	db = newTestDB(t, withDir(dir), withOpts(opts))
	require.NoError(t, db.Close())
}
