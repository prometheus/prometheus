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
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/fileutil"
	"github.com/prometheus/prometheus/tsdb/wlog"
)

const (
	compactedRefsDir    = "compacted-refs"
	compactedRefsHeader = "OOOCREFS\x01" // Magic and format version.
)

// A commit can log samples after the WBL segment cut even though compaction
// already included them in a block. Keep their series refs alongside the WBL
// so replay can recognize them after head GC removes the series.
func writeCompactedSeriesRefs(wblDir string, segment int, refs []chunks.HeadSeriesRef) error {
	if len(refs) == 0 {
		return nil
	}
	dir := filepath.Join(wblDir, compactedRefsDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "refs-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())

	buf := binary.AppendUvarint([]byte(compactedRefsHeader), uint64(len(refs)))
	for _, ref := range refs {
		buf = binary.AppendUvarint(buf, uint64(ref))
	}
	if _, err = f.Write(buf); err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return fileutil.Rename(f.Name(), wlog.SegmentName(dir, segment))
}

func readCompactedSeriesRefs(path string) ([]chunks.HeadSeriesRef, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	data, ok := bytes.CutPrefix(data, []byte(compactedRefsHeader))
	if !ok {
		return nil, errors.New("invalid compacted refs header")
	}
	count, n := binary.Uvarint(data)
	if n <= 0 || count > uint64(len(data)-n) {
		return nil, errors.New("invalid compacted refs count")
	}
	data = data[n:]
	refs := make([]chunks.HeadSeriesRef, count)
	for i := range refs {
		ref, n := binary.Uvarint(data)
		if n <= 0 {
			return nil, errors.New("invalid compacted series ref")
		}
		refs[i] = chunks.HeadSeriesRef(ref)
		data = data[n:]
	}
	if len(data) != 0 {
		return nil, errors.New("trailing data in compacted refs")
	}
	return refs, nil
}

func loadCompactedSeriesRefs(logger *slog.Logger, wblDir string, first, last int) map[chunks.HeadSeriesRef]struct{} {
	dir := filepath.Join(wblDir, compactedRefsDir)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		logger.Warn("Failed to list compacted WBL series refs", "err", err)
	}
	var all map[chunks.HeadSeriesRef]struct{}
	for _, entry := range entries {
		segment, err := strconv.Atoi(entry.Name())
		if err != nil || segment < first || segment > last {
			continue
		}
		refs, err := readCompactedSeriesRefs(filepath.Join(dir, entry.Name()))
		if err != nil {
			logger.Warn("Failed to read compacted WBL series refs", "segment", segment, "err", err)
			continue
		}
		if all == nil {
			all = make(map[chunks.HeadSeriesRef]struct{}, len(refs))
		}
		for _, ref := range refs {
			all[ref] = struct{}{}
		}
	}
	return all
}

func truncateCompactedSeriesRefs(wblDir string, first int) error {
	dir := filepath.Join(wblDir, compactedRefsDir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		segment, err := strconv.Atoi(entry.Name())
		if err != nil || segment >= first {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}
