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
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"

	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/fileutil"
)

const (
	oooGCWatermarkFilename = "ooo_gc_watermark"
	oooGCWatermarkMagic    = "PROMOOOG"
	oooGCWatermarkVersion  = uint32(1)
)

func encodeOOOGCWatermark(ref chunks.ChunkDiskMapperRef) []byte {
	payload := make([]byte, 12)
	binary.BigEndian.PutUint32(payload[0:4], oooGCWatermarkVersion)
	binary.BigEndian.PutUint64(payload[4:12], uint64(ref))
	data := make([]byte, len(oooGCWatermarkMagic)+4+len(payload))
	copy(data, oooGCWatermarkMagic)
	binary.BigEndian.PutUint32(data[len(oooGCWatermarkMagic):], crc32.ChecksumIEEE(payload))
	copy(data[len(oooGCWatermarkMagic)+4:], payload)
	return data
}

func decodeOOOGCWatermark(data []byte) (chunks.ChunkDiskMapperRef, error) {
	const headerSize = len(oooGCWatermarkMagic) + 4
	if len(data) != headerSize+12 || string(data[:len(oooGCWatermarkMagic)]) != oooGCWatermarkMagic {
		return 0, errors.New("invalid OOO GC watermark format")
	}
	payload := data[headerSize:]
	wantCRC := binary.BigEndian.Uint32(data[len(oooGCWatermarkMagic):headerSize])
	if crc32.ChecksumIEEE(payload) != wantCRC {
		return 0, errors.New("OOO GC watermark checksum mismatch")
	}
	if version := binary.BigEndian.Uint32(payload[:4]); version != oooGCWatermarkVersion {
		return 0, fmt.Errorf("unsupported OOO GC watermark version %d", version)
	}
	return chunks.ChunkDiskMapperRef(binary.BigEndian.Uint64(payload[4:12])), nil
}

func writeOOOGCWatermark(dir string, ref chunks.ChunkDiskMapperRef) error {
	if dir == "" {
		return nil
	}
	tmp, err := os.CreateTemp(dir, ".ooo_gc_watermark-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(encodeOOOGCWatermark(ref)); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := fileutil.Rename(tmpName, filepath.Join(dir, oooGCWatermarkFilename)); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readOOOGCWatermark(dir string) (chunks.ChunkDiskMapperRef, bool, error) {
	if dir == "" {
		return 0, false, nil
	}
	data, err := os.ReadFile(filepath.Join(dir, oooGCWatermarkFilename))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	ref, err := decodeOOOGCWatermark(data)
	if err != nil {
		return 0, false, err
	}
	return ref, true, nil
}
