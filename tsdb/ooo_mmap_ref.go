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
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"

	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/fileutil"
)

const (
	minOOOMmapRefFilename = "min_ooo_mmap_ref"
	minOOOMmapRefMagic    = uint32(0x4f4f4f4d) // "OOOM"
	minOOOMmapRefVersion  = byte(1)
	minOOOMmapRefFileSize = 17
)

var minOOOMmapRefCastagnoli = crc32.MakeTable(crc32.Castagnoli)

// writeMinOOOMmapRef atomically persists the highest compacted out-of-order
// m-mapped chunk reference into chunksDir (chunks_head/) so restarts do not
// reload already-compacted out-of-order chunks sharing a segment file with
// live in-order chunks.
func writeMinOOOMmapRef(chunksDir string, ref chunks.ChunkDiskMapperRef) error {
	if err := os.MkdirAll(chunksDir, 0o777); err != nil {
		return fmt.Errorf("create chunks dir for min OOO mmap ref: %w", err)
	}

	var buf [minOOOMmapRefFileSize]byte
	binary.BigEndian.PutUint32(buf[0:4], minOOOMmapRefMagic)
	buf[4] = minOOOMmapRefVersion
	binary.BigEndian.PutUint64(buf[5:13], uint64(ref))
	checksum := crc32.Checksum(buf[0:13], minOOOMmapRefCastagnoli)
	binary.BigEndian.PutUint32(buf[13:17], checksum)

	path := filepath.Join(chunksDir, minOOOMmapRefFilename)
	tmpPath := path + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("create temp min OOO mmap ref file: %w", err)
	}
	if _, err := f.Write(buf[:]); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp min OOO mmap ref file: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp min OOO mmap ref file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp min OOO mmap ref file: %w", err)
	}
	if err := fileutil.Replace(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace min OOO mmap ref file: %w", err)
	}
	return nil
}

// readMinOOOMmapRef returns the persisted out-of-order m-map compaction cutoff
// from chunksDir. ok is false with a nil error when no file has been written yet.
func readMinOOOMmapRef(chunksDir string) (ref chunks.ChunkDiskMapperRef, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(chunksDir, minOOOMmapRefFilename))
	if os.IsNotExist(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read min OOO mmap ref file: %w", err)
	}
	if len(data) != minOOOMmapRefFileSize {
		return 0, false, fmt.Errorf("invalid min OOO mmap ref file size: %d", len(data))
	}
	if magic := binary.BigEndian.Uint32(data[0:4]); magic != minOOOMmapRefMagic {
		return 0, false, fmt.Errorf("invalid min OOO mmap ref magic: 0x%x", magic)
	}
	if version := data[4]; version != minOOOMmapRefVersion {
		return 0, false, fmt.Errorf("unsupported min OOO mmap ref version: %d", version)
	}
	gotCRC := binary.BigEndian.Uint32(data[13:17])
	wantCRC := crc32.Checksum(data[0:13], minOOOMmapRefCastagnoli)
	if gotCRC != wantCRC {
		return 0, false, fmt.Errorf("invalid min OOO mmap ref checksum: got 0x%x, want 0x%x", gotCRC, wantCRC)
	}
	return chunks.ChunkDiskMapperRef(binary.BigEndian.Uint64(data[5:13])), true, nil
}

// deleteMinOOOMmapRef removes the persisted out-of-order m-map compaction cutoff
// file from chunksDir if it exists and syncs chunksDir.
func deleteMinOOOMmapRef(chunksDir string) error {
	err := os.Remove(filepath.Join(chunksDir, minOOOMmapRefFilename))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	pdir, err := fileutil.OpenDir(chunksDir)
	if err != nil {
		return err
	}
	if err := pdir.Sync(); err != nil {
		pdir.Close()
		return err
	}
	return pdir.Close()
}
