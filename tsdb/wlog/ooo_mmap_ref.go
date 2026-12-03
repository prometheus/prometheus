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

package wlog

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
	minOOOMmapRefFileSize = 16
)

var minOOOMmapRefCastagnoli = crc32.MakeTable(crc32.Castagnoli)

// WriteMinOOOMmapRef atomically persists the highest compacted out-of-order
// m-mapped chunk reference into dir so restarts do not reload already-compacted
// out-of-order chunks that still share a segment file with live in-order chunks.
func WriteMinOOOMmapRef(dir string, ref chunks.ChunkDiskMapperRef) error {
	var buf [minOOOMmapRefFileSize]byte
	binary.BigEndian.PutUint32(buf[0:4], minOOOMmapRefMagic)
	binary.BigEndian.PutUint64(buf[4:12], uint64(ref))
	checksum := crc32.Checksum(buf[0:12], minOOOMmapRefCastagnoli)
	binary.BigEndian.PutUint32(buf[12:16], checksum)

	path := filepath.Join(dir, minOOOMmapRefFilename)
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

// ReadMinOOOMmapRef returns the persisted out-of-order m-map compaction cutoff
// from dir. ok is false with a nil error when no file has been written yet.
func ReadMinOOOMmapRef(dir string) (ref chunks.ChunkDiskMapperRef, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, minOOOMmapRefFilename))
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
	gotCRC := binary.BigEndian.Uint32(data[12:16])
	wantCRC := crc32.Checksum(data[0:12], minOOOMmapRefCastagnoli)
	if gotCRC != wantCRC {
		return 0, false, fmt.Errorf("invalid min OOO mmap ref checksum: got 0x%x, want 0x%x", gotCRC, wantCRC)
	}
	return chunks.ChunkDiskMapperRef(binary.BigEndian.Uint64(data[4:12])), true, nil
}

// DeleteMinOOOMmapRef removes the persisted out-of-order m-map compaction cutoff
// file from dir if it exists.
func DeleteMinOOOMmapRef(dir string) error {
	err := os.Remove(filepath.Join(dir, minOOOMmapRefFilename))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
