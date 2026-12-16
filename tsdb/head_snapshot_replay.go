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
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"

	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/tombstones"
	"github.com/prometheus/prometheus/tsdb/wlog"
)

// errStartupMetadata prevents repair of persisted state when metadata needed for startup cannot be read.
type errStartupMetadata struct{ err error }

func (e *errStartupMetadata) Error() string {
	return "startup metadata: " + e.err.Error()
}
func (e *errStartupMetadata) Unwrap() error { return e.err }

func isNonRepairableStartupError(err error) bool {
	if _, ok := errors.AsType[*errSnapshotSeriesRecovery](err); ok {
		return true
	}
	_, ok := errors.AsType[*errStartupMetadata](err)
	return ok
}

var errSnapshotScanStop = errors.New("snapshot replay scan complete")

// errSnapshotSeriesRecovery prevents repair of WAL history skipped by a valid snapshot.
type errSnapshotSeriesRecovery struct{ err error }

func (e *errSnapshotSeriesRecovery) Error() string {
	return "recover snapshot series references: " + e.err.Error()
}
func (e *errSnapshotSeriesRecovery) Unwrap() error { return e.err }

// snapshotReplayReader tracks physical bytes consumed through a bounded reader.
type snapshotReplayReader struct {
	io.Reader
	offset int64
}

func (r *snapshotReplayReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.offset += int64(n)
	return n, err
}

// readSnapshotReplaySegment bounds records to a physical segment or a snapshot offset.
func (h *Head) readSnapshotReplaySegment(dir string, segment, offset, end int, sealed bool, visit func(*wlog.Reader, *record.Decoder) error) error {
	s, err := wlog.OpenReadSegment(wlog.SegmentName(dir, segment))
	if err != nil {
		return fmt.Errorf("open segment %s: %w", wlog.SegmentName(dir, segment), err)
	}
	defer s.Close()
	stat, err := s.Stat()
	if err != nil {
		return err
	}
	if offset < 0 || int64(offset) > stat.Size() || end < -1 || end >= 0 && (end < offset || int64(end) > stat.Size()) {
		return &wlog.WLCorruptionErr{Dir: dir, Segment: segment, Offset: int64(offset), Err: fmt.Errorf("snapshot range [%d, %d] exceeds segment size %d", offset, end, stat.Size())}
	}
	if sealed && stat.Size()%int64(wlog.PageSize) != 0 {
		return &wlog.WLCorruptionErr{Dir: dir, Segment: segment, Offset: stat.Size(), Err: fmt.Errorf("sealed segment size %d is not page aligned", stat.Size())}
	}
	sr, err := wlog.NewSegmentBufReaderWithOffset(offset, s)
	if err != nil {
		return err
	}
	limit := stat.Size() - int64(offset)
	if end >= 0 {
		limit = int64(end - offset)
	}
	// A segment reader can synthesize page padding after EOF. The auxiliary
	// scan must not hide physical truncation of required history.
	input := &snapshotReplayReader{Reader: io.LimitReader(sr, limit), offset: int64(offset)}
	r := wlog.NewStrictReaderWithOffset(input, int64(offset))
	// Decoder symbol tables must not retain unrelated historical labels across segments.
	dec := record.NewDecoder(nil, h.logger)
	for r.Next() {
		if err := visit(r, &dec); err != nil {
			if errors.Is(err, errSnapshotScanStop) {
				return errSnapshotScanStop
			}
			return &wlog.WLCorruptionErr{Dir: dir, Segment: segment, Offset: input.offset, Err: err}
		}
	}
	if err := r.Err(); err != nil {
		// The bounded reader hides segment identity from wlog.Reader.Err.
		if cause, ok := errors.AsType[*wlog.WLCorruptionErr](err); ok {
			err = cause.Err
		}
		return &wlog.WLCorruptionErr{Dir: dir, Segment: segment, Offset: input.offset, Err: err}
	}
	return nil
}

type snapshotRequiredRefSource uint8

const (
	snapshotRequiredMapped snapshotRequiredRefSource = 1 << iota
	snapshotRequiredOOOMapped
	snapshotRequiredWBL
	snapshotRequiredTailUncertain
)

// snapshotRequiredSeriesRefs returns persisted references that snapshot replay cannot resolve yet.
func (h *Head) snapshotRequiredSeriesRefs(snapIdx, snapOffset, endAt int, snapshotSeries map[chunks.HeadSeriesRef]*memSeries, knownAliases map[chunks.HeadSeriesRef]chunks.HeadSeriesRef, mapped, oooMapped map[chunks.HeadSeriesRef][]*mmappedChunk) map[chunks.HeadSeriesRef]snapshotRequiredRefSource {
	required := make(map[chunks.HeadSeriesRef]snapshotRequiredRefSource)
	if h.wbl == nil && len(mapped) == 0 && len(oooMapped) == 0 {
		return required
	}
	known := make(map[chunks.HeadSeriesRef]struct{}, len(snapshotSeries)+len(knownAliases))
	for ref := range snapshotSeries {
		known[ref] = struct{}{}
	}
	for ref := range knownAliases {
		known[ref] = struct{}{}
	}
	candidates := make(map[chunks.HeadSeriesRef]snapshotRequiredRefSource)
	for ref := range mapped {
		if _, ok := known[ref]; !ok {
			candidates[ref] |= snapshotRequiredMapped
		}
	}
	oooWatermark := chunks.ChunkDiskMapperRef(h.oooGCWatermark.Load())
	for ref, chunkList := range oooMapped {
		live := false
		for _, ch := range chunkList {
			if oooWatermark == 0 || ch.ref.GreaterThan(oooWatermark) {
				live = true
				break
			}
		}
		if !live {
			continue
		}
		if _, ok := known[ref]; !ok {
			candidates[ref] |= snapshotRequiredOOOMapped
		}
	}
	if h.wbl != nil {
		first, last, err := wlog.Segments(h.wbl.Dir())
		if err == nil {
			var (
				samples    []record.RefSample
				hists      []record.RefHistogramSample
				floatHists []record.RefFloatHistogramSample
				markers    []record.RefMmapMarker
			)
			check := func(ref chunks.HeadSeriesRef) {
				if _, ok := known[ref]; !ok {
					candidates[ref] |= snapshotRequiredWBL
				}
			}
			for segment := first; segment <= last; segment++ {
				sealed := segment < last
				err := h.readSnapshotReplaySegment(h.wbl.Dir(), segment, 0, -1, sealed, func(r *wlog.Reader, dec *record.Decoder) error {
					var err error
					switch dec.Type(r.Record()) {
					case record.Samples, record.SamplesV2:
						samples, err = dec.Samples(r.Record(), samples[:0])
						for _, s := range samples {
							check(s.Ref)
						}
					case record.HistogramSamples, record.CustomBucketsHistogramSamples, record.HistogramSamplesV2:
						hists, err = dec.HistogramSamples(r.Record(), hists[:0])
						for _, s := range hists {
							check(s.Ref)
						}
						clear(hists)
					case record.FloatHistogramSamples, record.CustomBucketsFloatHistogramSamples, record.FloatHistogramSamplesV2:
						floatHists, err = dec.FloatHistogramSamples(r.Record(), floatHists[:0])
						for _, s := range floatHists {
							check(s.Ref)
						}
						clear(floatHists)
					case record.MmapMarkers:
						markers, err = dec.MmapMarkers(r.Record(), markers[:0])
						for _, m := range markers {
							check(m.Ref)
						}
					}
					return err
				})
				if err != nil {
					break
				}
			}
		}
	}
	if len(candidates) == 0 {
		return required
	}
	var series []record.RefSeries
	remaining := len(candidates)
	tailScanIncomplete := false
	for segment := snapIdx; segment <= endAt; segment++ {
		offset := 0
		if segment == snapIdx {
			offset = snapOffset
		}
		sealed := segment < endAt
		err := h.readSnapshotReplaySegment(h.wal.Dir(), segment, offset, -1, sealed, func(r *wlog.Reader, dec *record.Decoder) error {
			if dec.Type(r.Record()) != record.Series {
				return nil
			}
			var err error
			series, err = dec.Series(r.Record(), series[:0])
			if err != nil {
				return err
			}
			for _, s := range series {
				if _, ok := candidates[s.Ref]; ok {
					delete(candidates, s.Ref)
					remaining--
				}
			}
			clear(series)
			if remaining == 0 {
				return errSnapshotScanStop
			}
			return nil
		})
		if err != nil {
			if !errors.Is(err, errSnapshotScanStop) {
				tailScanIncomplete = true
			}
			break
		}
	}
	for ref, source := range candidates {
		required[ref] |= source
	}
	if tailScanIncomplete {
		for ref := range required {
			required[ref] |= snapshotRequiredTailUncertain
		}
	}
	return required
}

type snapshotSeriesGeneration struct {
	series *memSeries
	refs   []chunks.HeadSeriesRef // Definition order determines precedence for overlapping IO chunks.
}

type snapshotRefDisposition uint8

const (
	snapshotRefUnseen snapshotRefDisposition = iota
	snapshotRefLive
	snapshotRefRetired
	snapshotRefInactive
)

func (h *Head) filterOOOChunksByWatermark(oooChunks []*mmappedChunk) []*mmappedChunk {
	if len(oooChunks) == 0 {
		return oooChunks
	}
	watermark := chunks.ChunkDiskMapperRef(h.oooGCWatermark.Load())
	if watermark == 0 {
		return oooChunks
	}
	filtered := make([]*mmappedChunk, 0, len(oooChunks))
	for _, ch := range oooChunks {
		if ch.ref.GreaterThan(watermark) {
			filtered = append(filtered, ch)
		}
	}
	return filtered
}

// recoverSnapshotSeries restores skipped aliases without replaying historical samples.
func (h *Head) recoverSnapshotSeries(checkpoint string, checkpointIdx, snapIdx, snapOffset int, required map[chunks.HeadSeriesRef]snapshotRequiredRefSource, alreadyRestored map[chunks.HeadSeriesRef]struct{}, mmapped, oooMapped map[chunks.HeadSeriesRef][]*mmappedChunk, lastMmapRef chunks.ChunkDiskMapperRef) (map[chunks.HeadSeriesRef]chunks.HeadSeriesRef, error) {
	active := make(map[*memSeries]*snapshotSeriesGeneration)
	byRef := make(map[chunks.HeadSeriesRef]*snapshotSeriesGeneration)
	disposition := make(map[chunks.HeadSeriesRef]snapshotRefDisposition)
	lastID := h.lastSeriesID.Load()
	var series []record.RefSeries
	var stones []tombstones.Stone
	visit := func(r *wlog.Reader, dec *record.Decoder) error {
		switch dec.Type(r.Record()) {
		case record.Series:
			var err error
			series, err = dec.Series(r.Record(), series[:0])
			if err != nil {
				return err
			}
			for _, s := range series {
				lastID = max(lastID, uint64(s.Ref))
				ms := h.series.getByHash(s.Labels.Hash(), s.Labels)
				if ms == nil {
					if disposition[s.Ref] != snapshotRefLive {
						disposition[s.Ref] = snapshotRefInactive
					}
					continue
				}
				g := active[ms]
				if g == nil {
					g = &snapshotSeriesGeneration{series: ms}
					active[ms] = g
				}
				g.refs = append(g.refs, s.Ref)
				byRef[s.Ref] = g
				disposition[s.Ref] = snapshotRefLive
			}
			clear(series)
		case record.Tombstones:
			var err error
			stones, err = dec.Tombstones(r.Record(), stones[:0])
			if err != nil {
				return err
			}
			for _, stone := range stones {
				lastID = max(lastID, uint64(stone.Ref))
				if len(stone.Intervals) != 1 || stone.Intervals[0].Mint != math.MinInt64 || stone.Intervals[0].Maxt != math.MaxInt64 {
					continue
				}
				ref := chunks.HeadSeriesRef(stone.Ref)
				g := byRef[ref]
				if g == nil {
					disposition[ref] = snapshotRefRetired
					continue
				}
				delete(active, g.series)
				for _, alias := range g.refs {
					delete(byRef, alias)
					disposition[alias] = snapshotRefRetired
				}
			}
			clear(stones)
		}
		return nil
	}
	if checkpoint != "" {
		first, last, err := wlog.Segments(checkpoint)
		if err != nil {
			return nil, err
		}
		for i := first; i <= last; i++ {
			if err := h.readSnapshotReplaySegment(checkpoint, i, 0, -1, true, visit); err != nil {
				return nil, err
			}
		}
	}
	_, _, err := wlog.Segments(h.wal.Dir())
	if err != nil {
		return nil, err
	}
	first := 0
	if checkpoint != "" {
		first = checkpointIdx + 1
	}
	for i := first; i <= snapIdx; i++ {
		end := -1
		if i == snapIdx {
			end = snapOffset
		}
		if err := h.readSnapshotReplaySegment(h.wal.Dir(), i, 0, end, end < 0, visit); err != nil {
			return nil, err
		}
	}

	// Stage all metadata until the entire prefix is verified. Attach persisted chunks
	// before WAL-tail replay, which can write chunks newer than lastMmapRef.
	aliases := make(map[chunks.HeadSeriesRef]chunks.HeadSeriesRef)
	for ms, g := range active {
		for _, ref := range g.refs {
			if ref != ms.ref {
				aliases[ref] = ms.ref
			}
		}
	}
	var missing []chunks.HeadSeriesRef
	obsolete := 0
	uncertain := 0
	for ref := range required {
		if _, ok := aliases[ref]; ok {
			continue
		}
		if h.series.getByID(ref) != nil {
			continue
		}
		if d := disposition[ref]; d == snapshotRefRetired || d == snapshotRefInactive {
			obsolete++
			continue
		}
		source := required[ref]
		if source&snapshotRequiredTailUncertain != 0 {
			uncertain++
			continue
		}
		if !h.oooGCWatermarkPersisted && source&(snapshotRequiredMapped|snapshotRequiredWBL) == 0 && source&snapshotRequiredOOOMapped != 0 {
			continue
		}
		missing = append(missing, ref)
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("unresolved required series references: %v", missing)
	}
	if obsolete > 0 {
		h.logger.Info("Ignoring retired series references during snapshot recovery", "refs", obsolete)
	}
	if uncertain > 0 {
		h.logger.Warn("Ignoring unresolved series references possibly defined in corrupt WAL tail", "refs", uncertain)
	}
	mappedPins := make(map[chunks.HeadSeriesRef]chunks.ChunkDiskMapperRef)
	for ms, g := range active {
		for _, ref := range g.refs {
			if ref == ms.ref {
				// Canonical chunks were already attached by loadMmappedChunks.
				continue
			}
			if _, ok := alreadyRestored[ref]; ok {
				ms.addAlias(ref)
				continue
			}
			h.attachSnapshotAliasChunks(ms, ref, mmapped[ref], oooMapped[ref], lastMmapRef, mappedPins)
		}
	}
	h.pinMappedSeriesRefs(mappedPins)

	h.lastSeriesID.Store(lastID)
	return aliases, nil
}

const (
	snapshotAliasesFilename = "series_aliases"
	snapshotAliasesMagic    = "PROMALIA"
	snapshotAliasesVersion  = uint32(1)
)

type snapshotAliasEntry struct {
	Ref       chunks.HeadSeriesRef
	Canonical chunks.HeadSeriesRef
}

func encodeSnapshotAliases(lastSeriesID uint64, aliases []snapshotAliasEntry) []byte {
	payload := make([]byte, 16+len(aliases)*16)
	binary.BigEndian.PutUint32(payload[0:4], snapshotAliasesVersion)
	binary.BigEndian.PutUint64(payload[4:12], lastSeriesID)
	binary.BigEndian.PutUint32(payload[12:16], uint32(len(aliases)))
	for i, alias := range aliases {
		off := 16 + i*16
		binary.BigEndian.PutUint64(payload[off:off+8], uint64(alias.Ref))
		binary.BigEndian.PutUint64(payload[off+8:off+16], uint64(alias.Canonical))
	}
	data := make([]byte, len(snapshotAliasesMagic)+4+len(payload))
	copy(data, snapshotAliasesMagic)
	binary.BigEndian.PutUint32(data[len(snapshotAliasesMagic):], crc32.ChecksumIEEE(payload))
	copy(data[len(snapshotAliasesMagic)+4:], payload)
	return data
}

func decodeSnapshotAliases(data []byte) (uint64, []snapshotAliasEntry, error) {
	const headerSize = len(snapshotAliasesMagic) + 4
	if len(data) < headerSize || string(data[:len(snapshotAliasesMagic)]) != snapshotAliasesMagic {
		return 0, nil, errors.New("invalid snapshot aliases magic")
	}
	payload := data[headerSize:]
	wantCRC := binary.BigEndian.Uint32(data[len(snapshotAliasesMagic):headerSize])
	if crc32.ChecksumIEEE(payload) != wantCRC {
		return 0, nil, errors.New("snapshot aliases checksum mismatch")
	}
	if len(payload) < 16 {
		return 0, nil, errors.New("snapshot aliases payload too short")
	}
	if version := binary.BigEndian.Uint32(payload[:4]); version != snapshotAliasesVersion {
		return 0, nil, fmt.Errorf("unsupported snapshot aliases version %d", version)
	}
	lastSeriesID := binary.BigEndian.Uint64(payload[4:12])
	count := binary.BigEndian.Uint32(payload[12:16])
	if uint64(count)*16+16 != uint64(len(payload)) {
		return 0, nil, fmt.Errorf("snapshot aliases length mismatch: %d entries in %d bytes", count, len(payload))
	}
	entries := make([]snapshotAliasEntry, 0, count)
	seen := make(map[chunks.HeadSeriesRef]struct{}, count)
	for i := range count {
		off := 16 + int(i)*16
		entry := snapshotAliasEntry{
			Ref:       chunks.HeadSeriesRef(binary.BigEndian.Uint64(payload[off : off+8])),
			Canonical: chunks.HeadSeriesRef(binary.BigEndian.Uint64(payload[off+8 : off+16])),
		}
		if entry.Ref == 0 || entry.Canonical == 0 || entry.Ref == entry.Canonical {
			return 0, nil, fmt.Errorf("invalid snapshot alias %d -> %d", entry.Ref, entry.Canonical)
		}
		if _, ok := seen[entry.Ref]; ok {
			return 0, nil, fmt.Errorf("duplicate snapshot alias %d", entry.Ref)
		}
		seen[entry.Ref] = struct{}{}
		entries = append(entries, entry)
	}
	return lastSeriesID, entries, nil
}

func writeSnapshotAliases(dir string, lastSeriesID uint64, aliases []snapshotAliasEntry) error {
	data := encodeSnapshotAliases(lastSeriesID, aliases)
	tmp, err := os.CreateTemp(dir, ".series_aliases-*")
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
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, snapshotAliasesFilename)); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func readSnapshotAliases(dir string, snapshotSeries map[chunks.HeadSeriesRef]*memSeries) (uint64, []snapshotAliasEntry, error) {
	data, err := os.ReadFile(filepath.Join(dir, snapshotAliasesFilename))
	if err != nil {
		return 0, nil, err
	}
	lastSeriesID, entries, err := decodeSnapshotAliases(data)
	if err != nil {
		return 0, nil, err
	}
	for _, entry := range entries {
		ms := snapshotSeries[entry.Canonical]
		if ms == nil || ms.ref != entry.Canonical {
			return 0, nil, fmt.Errorf("snapshot alias %d targets missing canonical series %d", entry.Ref, entry.Canonical)
		}
		if _, ok := snapshotSeries[entry.Ref]; ok {
			return 0, nil, fmt.Errorf("snapshot alias %d collides with a snapshot series", entry.Ref)
		}
	}
	return lastSeriesID, entries, nil
}

// snapshotAliases returns live aliases in definition order within each canonical series.
func (h *Head) snapshotAliases() []snapshotAliasEntry {
	type aliasGroup struct {
		canonical chunks.HeadSeriesRef
		refs      []chunks.HeadSeriesRef
	}
	var groups []aliasGroup
	for i := range h.series.size {
		h.series.locks[i].RLock()
		for _, s := range h.series.series[i] {
			if len(s.aliasRefs) > 0 {
				groups = append(groups, aliasGroup{canonical: s.ref, refs: append([]chunks.HeadSeriesRef(nil), s.aliasRefs...)})
			}
		}
		h.series.locks[i].RUnlock()
	}
	slices.SortFunc(groups, func(a, b aliasGroup) int {
		return cmp.Compare(a.canonical, b.canonical)
	})
	total := 0
	for _, g := range groups {
		total += len(g.refs)
	}
	entries := make([]snapshotAliasEntry, 0, total)
	for _, g := range groups {
		for _, ref := range g.refs {
			entries = append(entries, snapshotAliasEntry{Ref: ref, Canonical: g.canonical})
		}
	}
	return entries
}

func (h *Head) attachSnapshotAliasChunks(ms *memSeries, ref chunks.HeadSeriesRef, ioChunks, oooChunks []*mmappedChunk, lastMmapRef chunks.ChunkDiskMapperRef, mappedPins map[chunks.HeadSeriesRef]chunks.ChunkDiskMapperRef) {
	oooChunks = h.filterOOOChunksByWatermark(oooChunks)
	ms.addAlias(ref)
	if len(ioChunks) > 0 {
		maxTime := ioChunks[0].maxTime
		for _, ch := range ioChunks[1:] {
			if ch.maxTime > maxTime {
				maxTime = ch.maxTime
			}
		}
		h.updateWALExpiry(ref, maxTime)
	}
	if len(oooChunks) > 0 {
		latestRef := oooChunks[0].ref
		for _, ch := range oooChunks[1:] {
			if ch.ref.GreaterThan(latestRef) {
				latestRef = ch.ref
			}
		}
		if current, ok := mappedPins[ref]; !ok || latestRef.GreaterThan(current) {
			mappedPins[ref] = latestRef
		}
	}
	if len(ioChunks) > 0 || len(oooChunks) > 0 {
		h.mergeSeriesMMappedChunks(ms, ioChunks, oooChunks, lastMmapRef)
	}
}

// restoreSnapshotSeriesAliases restores aliases persisted in the snapshot sidecar.
func (h *Head) restoreSnapshotSeriesAliases(lastSeriesID uint64, aliases []snapshotAliasEntry, snapshotSeries map[chunks.HeadSeriesRef]*memSeries, mapped, oooMapped map[chunks.HeadSeriesRef][]*mmappedChunk, lastMmapRef chunks.ChunkDiskMapperRef) (map[chunks.HeadSeriesRef]chunks.HeadSeriesRef, bool) {
	mappedPins := make(map[chunks.HeadSeriesRef]chunks.ChunkDiskMapperRef)
	restored := make(map[chunks.HeadSeriesRef]chunks.HeadSeriesRef, len(aliases))
	for _, entry := range aliases {
		ms := snapshotSeries[entry.Canonical]
		if ms == nil {
			return nil, false
		}
		h.attachSnapshotAliasChunks(ms, entry.Ref, mapped[entry.Ref], oooMapped[entry.Ref], lastMmapRef, mappedPins)
		restored[entry.Ref] = entry.Canonical
		if entry.Ref > 0 {
			lastSeriesID = max(lastSeriesID, uint64(entry.Ref))
		}
	}
	h.pinMappedSeriesRefs(mappedPins)
	h.lastSeriesID.Store(max(h.lastSeriesID.Load(), lastSeriesID))
	return restored, true
}
