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
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/tombstones"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
	"github.com/prometheus/prometheus/tsdb/wlog"
	"github.com/prometheus/prometheus/util/compression"
)

func TestWALReplayPreservesMappedChunksAcrossSeriesRefs(t *testing.T) {
	t.Parallel()
	for name, scenario := range sampleTypeScenarios {
		for _, tc := range []struct {
			name                                            string
			refs                                            int
			initialOOO, totalOOO                            int
			mappedInOrder, initialMappedInOrder, corruptWAL bool
		}{
			{name: "single reference", refs: 1, initialOOO: 1, totalOOO: 33},
			{name: "unmapped OOO", refs: 2, initialOOO: 1, totalOOO: 32},
			{name: "mapped OOO under earlier reference", refs: 2, initialOOO: 1, totalOOO: 33},
			{name: "mapped OOO under later reference", refs: 2, initialOOO: 33, totalOOO: 33},
			{name: "mapped OOO under both references", refs: 2, initialOOO: 33, totalOOO: 65},
			{name: "three references", refs: 3, initialOOO: 1, totalOOO: 33},
			{name: "mapped in-order", refs: 2, mappedInOrder: true},
			{name: "mapped in-order under both references", refs: 2, mappedInOrder: true, initialMappedInOrder: true},
			{name: "mapped in-order and OOO", refs: 2, mappedInOrder: true, initialOOO: 1, totalOOO: 33},
			{name: "WAL repair with single reference", refs: 1, mappedInOrder: true, corruptWAL: true},
			{name: "WAL repair with two references", refs: 2, mappedInOrder: true, corruptWAL: true},
		} {
			t.Run(fmt.Sprintf("%s/%s", tc.name, name), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				opts := DefaultOptions()
				opts.StripeSize = 16
				opts.WALSegmentSize = 32 * 1024
				opts.MaxBlockChunkSegmentSize = 1024 * 1024
				opts.OutOfOrderTimeWindow = 300 * time.Minute.Milliseconds()
				openDB := func() *DB {
					db := newTestDB(t, withDir(dir), withOpts(opts))
					db.DisableCompactions()
					return db
				}
				ls := labels.FromStrings("foo", "bar")
				expected := map[string][]chunks.Sample{ls.String(): {}}
				appendOne := func(db *DB, ts int64) storage.SeriesRef {
					app := db.AppenderV2(t.Context())
					ref, _, err := scenario.appendFunc(app, ls, ts, ts)
					require.NoError(t, err)
					require.NoError(t, app.Commit())
					return ref
				}
				expectSample := func(ts int64) {
					expected[ls.String()] = append(expected[ls.String()], scenario.sampleFunc(ts, ts))
				}
				checkSamples := func(db *DB) {
					q, err := db.Querier(math.MinInt64, math.MaxInt64)
					require.NoError(t, err)
					requireEqualSeries(t, expected, query(t, q, labels.MustNewMatcher(labels.MatchEqual, "foo", "bar")), true)
					require.Zero(t, prom_testutil.ToFloat64(db.head.metrics.mmapChunkCorruptionTotal))
				}

				db := openDB()
				var firstRef storage.SeriesRef
				// Compact and recreate the series, leaving its earlier definitions in the WAL.
				for i := 1; i < tc.refs; i++ {
					ts := int64(i) * 100 * time.Minute.Milliseconds()
					ref := appendOne(db, ts)
					if i == 1 {
						firstRef = ref
					}
					expectSample(ts)
					require.NoError(t, db.CompactHead(NewRangeHead(db.head, db.head.MinTime(), ts)))
					require.Zero(t, db.head.NumSeries())
				}
				ref := appendOne(db, 300*time.Minute.Milliseconds())
				if tc.refs > 1 {
					require.NotEqual(t, firstRef, ref)
				} else {
					firstRef = ref
				}
				for i := 0; i < tc.initialOOO; i++ {
					appendOne(db, 250*time.Minute.Milliseconds()+int64(i))
				}
				if tc.initialMappedInOrder {
					appendOne(db, 400*time.Minute.Milliseconds())
					db.head.mmapHeadChunks()
				}
				require.NoError(t, db.Close())

				if tc.refs > 1 {
					// Keep firstRef eligible across the compaction cutoff so replay
					// exercises multiRef aliasing and merges mapped chunks across
					// both references. Without this, replay skips the obsolete
					// compacted firstRef and keeps ref directly.
					w, err := wlog.NewSize(nil, nil, db.head.wal.Dir(), opts.WALSegmentSize, compression.None)
					require.NoError(t, err)
					var enc record.Encoder
					const keepAliveTs = 299 * int64(time.Minute/time.Millisecond)
					require.NoError(t, w.Log(enc.Tombstones([]tombstones.Stone{
						{Ref: storage.SeriesRef(firstRef), Intervals: tombstones.Intervals{{Mint: keepAliveTs, Maxt: keepAliveTs}}},
					}, nil)))
					require.NoError(t, w.Close())
				}

				// Replay merges the references. Subsequent chunks belong to the earlier reference.
				db = openDB()
				require.Equal(t, chunks.HeadSeriesRef(firstRef), db.head.series.getByHash(ls.Hash(), ls).ref)
				segment, offset, err := db.head.wal.LastSegmentAndOffset()
				require.NoError(t, err)
				for i := tc.initialOOO; i < tc.totalOOO; i++ {
					appendOne(db, 250*time.Minute.Milliseconds()+int64(i))
				}
				for i := 0; i < tc.totalOOO; i++ {
					expectSample(250*time.Minute.Milliseconds() + int64(i))
				}
				expectSample(300 * time.Minute.Milliseconds())
				if tc.mappedInOrder {
					for _, minute := range []int64{400, 500, 650} {
						ts := minute * time.Minute.Milliseconds()
						if !tc.initialMappedInOrder || minute != 400 {
							appendOne(db, ts)
						}
						expectSample(ts)
					}
					db.head.mmapHeadChunks()
					require.Len(t, db.head.series.getByHash(ls.Hash(), ls).mmappedChunks, 3)
				}
				checkSamples(db)
				require.NoError(t, db.Close())

				if tc.corruptWAL {
					// The chunks at 300, 400 and 500 are safely on disk. Only 650 still
					// depends on the WAL tail which repair will discard.
					f, err := os.OpenFile(wlog.SegmentName(db.head.wal.Dir(), segment), os.O_WRONLY, 0)
					require.NoError(t, err)
					_, err = f.WriteAt([]byte{255}, int64(offset))
					require.NoError(t, err)
					require.NoError(t, f.Close())
					expected[ls.String()] = expected[ls.String()][:len(expected[ls.String()])-1]
				}

				for range 3 {
					db = openDB()
					checkSamples(db)
					require.NoError(t, db.Close())
					if tc.mappedInOrder {
						// Replaying samples already covered by mapped chunks must not write
						// duplicate chunks that the next restart would treat as corruption.
						mapper, err := chunks.NewChunkDiskMapper(nil, mmappedChunksDir(dir), chunkenc.NewPool(), chunks.DefaultWriteBufferSize, 0)
						require.NoError(t, err)
						count := 0
						require.NoError(t, mapper.IterateAllChunks(func(_ chunks.HeadSeriesRef, _ chunks.ChunkDiskMapperRef, _, _ int64, _ uint16, _ chunkenc.Encoding, ooo bool) error {
							if !ooo {
								count++
							}
							return nil
						}))
						require.NoError(t, mapper.Close())
						require.Equal(t, 3, count)
					}
				}
			})
		}
	}
}

func TestMergeReplayMmappedChunks(t *testing.T) {
	a := &mmappedChunk{ref: 1, minTime: 100, maxTime: 150}
	b := &mmappedChunk{ref: 2, minTime: 200, maxTime: 250}
	// Disk order can differ from time order after series references are merged.
	c := &mmappedChunk{ref: 3, minTime: 0, maxTime: 50}
	replayed := &mmappedChunk{ref: 4, minTime: 300, maxTime: 350}
	overlap := &mmappedChunk{ref: 5, minTime: 125, maxTime: 225}
	for _, tc := range []struct {
		name                     string
		existing, incoming, want []*mmappedChunk
		lastRef                  chunks.ChunkDiskMapperRef
		ooo                      bool
	}{
		{name: "first definition", incoming: []*mmappedChunk{a, b}, want: []*mmappedChunk{a, b}, lastRef: 3},
		{name: "empty later definition", existing: []*mmappedChunk{a, b}, want: []*mmappedChunk{a, b}, lastRef: 3},
		{name: "earlier chunks arrive later", existing: []*mmappedChunk{b}, incoming: []*mmappedChunk{c, a}, want: []*mmappedChunk{c, a, b}, lastRef: 3},
		{name: "later chunks arrive later", existing: []*mmappedChunk{c, a}, incoming: []*mmappedChunk{b}, want: []*mmappedChunk{c, a, b}, lastRef: 3},
		{name: "repeated definition", existing: []*mmappedChunk{a, b}, incoming: []*mmappedChunk{a, b}, want: []*mmappedChunk{a, b}, lastRef: 3},
		{name: "discard replayed chunks", existing: []*mmappedChunk{c, a, replayed}, incoming: []*mmappedChunk{b}, want: []*mmappedChunk{c, a, b}, lastRef: 3},
		{name: "discard all replayed chunks", existing: []*mmappedChunk{a, b}, want: []*mmappedChunk{}, lastRef: 0},
		{name: "overlapping in-order chunks", existing: []*mmappedChunk{c, a, b}, incoming: []*mmappedChunk{overlap}, want: []*mmappedChunk{c, overlap}, lastRef: 5},
		{name: "OOO sorted by disk reference", existing: []*mmappedChunk{b}, incoming: []*mmappedChunk{a, c}, want: []*mmappedChunk{a, b, c}, lastRef: 3, ooo: true},
		{name: "repeated OOO definition", existing: []*mmappedChunk{a, b}, incoming: []*mmappedChunk{a, b}, want: []*mmappedChunk{a, b}, lastRef: 3, ooo: true},
		{name: "overlapping OOO chunks", existing: []*mmappedChunk{a, b}, incoming: []*mmappedChunk{overlap}, want: []*mmappedChunk{a, b, overlap}, lastRef: 5, ooo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := append([]*mmappedChunk(nil), tc.existing...)
			incoming := append([]*mmappedChunk(nil), tc.incoming...)
			require.Equal(t, tc.want, mergeReplayMmappedChunks(tc.existing, tc.incoming, tc.lastRef, tc.ooo))
			require.Equal(t, existing, tc.existing, "do not modify the attached chunk list")
			require.Equal(t, incoming, tc.incoming, "do not modify the replay inventory")
		})
	}
}

// recordingExemplarStorage records the series of the exemplars added to it.
type recordingExemplarStorage struct {
	ExemplarStorage
	added sync.Map
}

func (s *recordingExemplarStorage) AddExemplar(l labels.Labels, e exemplar.Exemplar) error {
	err := s.ExemplarStorage.AddExemplar(l, e)
	if err == nil {
		s.added.Store(l.String(), struct{}{})
	}
	return err
}

// exemplarCheckingSeriesCallback counts the deleted series whose exemplar has not been added yet.
type exemplarCheckingSeriesCallback struct {
	// Keep missing first so that it is 64-bit aligned on 32-bit platforms.
	missing atomic.Int64
	noopSeriesLifecycleCallback
	exemplars *recordingExemplarStorage
}

func (c *exemplarCheckingSeriesCallback) PostDeletion(deleted map[chunks.HeadSeriesRef]labels.Labels) {
	for _, l := range deleted {
		if _, ok := c.exemplars.added.Load(l.String()); !ok {
			c.missing.Inc()
		}
	}
}

// TestHead_WALReplay_ExemplarsBeforeFullRangeTombstone verifies that a series deleted by
// a full-range tombstone during WAL replay is only deleted after the exemplars preceding
// the tombstone have been replayed, so that they are not counted as unknown references.
func TestHead_WALReplay_ExemplarsBeforeFullRangeTombstone(t *testing.T) {
	// The exemplar of the last series is queued behind the others when its tombstone
	// is replayed.
	const numSeries = 1000
	series := make([]record.RefSeries, 0, numSeries)
	samples := make([]record.RefSample, 0, numSeries)
	exemplars := make([]record.RefExemplar, 0, numSeries)
	for i := range numSeries {
		ref := chunks.HeadSeriesRef(i + 1)
		series = append(series, record.RefSeries{Ref: ref, Labels: labels.FromStrings("a", strconv.Itoa(i))})
		samples = append(samples, record.RefSample{Ref: ref, T: 100, V: 1})
		exemplars = append(exemplars, record.RefExemplar{Ref: ref, T: 100, V: 1, Labels: labels.FromStrings("trace_id", strconv.Itoa(i))})
	}
	stones := []tombstones.Stone{{Ref: numSeries, Intervals: tombstones.Intervals{{Mint: math.MinInt64, Maxt: math.MaxInt64}}}}
	entries := []any{series, samples, exemplars, stones}

	cb := &exemplarCheckingSeriesCallback{}
	opts := newTestHeadDefaultOptions(1000, false)
	opts.SeriesCallback = cb
	head, w := newTestHeadWithOptions(t, compression.None, opts)
	defer func() {
		require.NoError(t, head.Close())
	}()
	populateTestWL(t, w, entries, nil, false)

	cb.exemplars = &recordingExemplarStorage{ExemplarStorage: head.exemplars}
	head.exemplars = cb.exemplars

	require.NoError(t, head.Init(math.MinInt64))

	require.Equal(t, uint64(numSeries-1), head.NumSeries())
	require.Zero(t, cb.missing.Load(), "series must not be deleted before their exemplars are replayed")
	require.Zero(t, prom_testutil.ToFloat64(head.metrics.walReplayUnknownRefsTotal.WithLabelValues("exemplars")))

	q, err := head.ExemplarQuerier(context.Background())
	require.NoError(t, err)
	res, err := q.Select(0, 100, []*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, "a", ".+")})
	require.NoError(t, err)
	require.Len(t, res, numSeries)
	for _, r := range res {
		require.Len(t, r.Exemplars, 1)
		require.Equal(t, r.SeriesLabels.Get("a"), r.Exemplars[0].Labels.Get("trace_id"))
	}
}

// TestWALReplaySkipsObsoleteSeries verifies that when minValidTime filters out
// old data, WAL replay does not materialize obsolete series (avoiding transient
// memSeries, postings, and stripe-map allocations), while preserving all live
// data types, metadata, exemplars, partial tombstones, WBL samples,
// lastSeriesID progression, lifecycle callbacks, and corruption reporting.
func TestWALReplaySkipsObsoleteSeries(t *testing.T) {
	const (
		minValidTime = int64(10000)
		oldTime      = int64(1000)
		liveTime     = int64(20000)
	)

	t.Run("skips dead series and preserves all live record types", func(t *testing.T) {
		dir := t.TempDir()
		walDir := filepath.Join(dir, "wal")
		wblDir := filepath.Join(dir, wlog.WblDirName)

		wal, err := wlog.NewSize(nil, nil, walDir, 32*1024, compression.Snappy)
		require.NoError(t, err)
		wbl, err := wlog.NewSize(nil, nil, wblDir, 32*1024, compression.Snappy)
		require.NoError(t, err)

		const (
			deadCount = 200
			// Live refs after dead series.
			refLiveFloat      = chunks.HeadSeriesRef(deadCount + 1)
			refLiveHist       = chunks.HeadSeriesRef(deadCount + 2)
			refLiveFloatHist  = chunks.HeadSeriesRef(deadCount + 3)
			refLiveExemplar   = chunks.HeadSeriesRef(deadCount + 4)
			refLiveWBL        = chunks.HeadSeriesRef(deadCount + 5)
			refLiveTombDup    = chunks.HeadSeriesRef(deadCount + 6)
			refHighDeadSeries = chunks.HeadSeriesRef(deadCount + 500)
		)

		lblLiveFloat := labels.FromStrings("__name__", "live_float")
		lblLiveHist := labels.FromStrings("__name__", "live_hist")
		lblLiveFloatHist := labels.FromStrings("__name__", "live_float_hist")
		lblLiveExemplar := labels.FromStrings("__name__", "live_exemplar")
		lblLiveWBL := labels.FromStrings("__name__", "live_wbl")

		// Write dead series (with samples < minValidTime and metadata) across a
		// checkpoint and segment to verify both paths skip obsolete series.
		var buf []byte
		deadSeries := make([]record.RefSeries, 0, deadCount)
		deadSamples := make([]record.RefSample, 0, deadCount)
		deadMeta := make([]record.RefMetadata, 0, deadCount)
		for i := range deadCount {
			ref := chunks.HeadSeriesRef(i + 1)
			deadSeries = append(deadSeries, record.RefSeries{
				Ref:    ref,
				Labels: labels.FromStrings("__name__", "dead_metric", "i", strconv.Itoa(i)),
			})
			deadSamples = append(deadSamples, record.RefSample{Ref: ref, T: oldTime, V: float64(i)})
			deadMeta = append(deadMeta, record.RefMetadata{Ref: ref, Type: uint8(record.Counter), Help: "dead help"})
		}
		buf = populateTestWL(t, wal, []any{deadSeries, deadSamples, deadMeta}, buf, false)
		_, err = wal.NextSegment()
		require.NoError(t, err)
		_, err = wlog.Checkpoint(promslog.NewNopLogger(), wal, 0, 0, func(chunks.HeadSeriesRef) bool { return true }, oldTime, false)
		require.NoError(t, err)
		require.NoError(t, wal.Truncate(1))

		histSample := tsdbutil.GenerateTestHistogram(1)
		floatHistSample := tsdbutil.GenerateTestFloatHistogram(2)
		liveEntries := []any{
			[]record.RefSeries{
				{Ref: refLiveFloat, Labels: lblLiveFloat},
				{Ref: refLiveHist, Labels: lblLiveHist},
				{Ref: refLiveFloatHist, Labels: lblLiveFloatHist},
				{Ref: refLiveExemplar, Labels: lblLiveExemplar},
				{Ref: refLiveWBL, Labels: lblLiveWBL},
				// Duplicate ref for lblLiveFloat that carries only an in-range partial tombstone.
				{Ref: refLiveTombDup, Labels: lblLiveFloat},
				// Trailing high-ID dead series to verify lastSeriesID still advances past it.
				{Ref: refHighDeadSeries, Labels: labels.FromStrings("__name__", "dead_high")},
			},
			[]record.RefMetadata{
				{Ref: refLiveFloat, Type: uint8(record.Gauge), Unit: "requests", Help: "live float"},
				{Ref: refHighDeadSeries, Type: uint8(record.Counter), Help: "dead high help"},
			},
			[]record.RefSample{
				{Ref: refLiveFloat, T: liveTime, V: 42.5},
				{Ref: refLiveFloat, T: liveTime + 1000, V: 99.0},
				{Ref: refLiveWBL, T: oldTime, V: 7.0},
				{Ref: refHighDeadSeries, T: oldTime, V: 1.0},
			},
			[]record.RefHistogramSample{
				{Ref: refLiveHist, T: liveTime, H: histSample},
			},
			[]record.RefFloatHistogramSample{
				{Ref: refLiveFloatHist, T: liveTime, FH: floatHistSample},
			},
			[]record.RefExemplar{
				{Ref: refLiveExemplar, T: liveTime, V: 1.25, Labels: labels.FromStrings("trace_id", "abc")},
			},
			[]tombstones.Stone{
				// Deletes the first sample of refLiveFloat through its duplicate ref.
				{Ref: storage.SeriesRef(refLiveTombDup), Intervals: tombstones.Intervals{{Mint: liveTime, Maxt: liveTime}}},
			},
		}
		populateTestWL(t, wal, liveEntries, buf, false)
		populateTestWL(t, wbl, []any{
			[]record.RefSample{{Ref: refLiveWBL, T: oldTime + 500, V: 13.5}},
		}, nil, false)
		require.NoError(t, wal.Close())
		require.NoError(t, wbl.Close())

		wal, err = wlog.NewSize(nil, nil, walDir, 32*1024, compression.Snappy)
		require.NoError(t, err)
		wbl, err = wlog.NewSize(nil, nil, wblDir, 32*1024, compression.Snappy)
		require.NoError(t, err)

		cb := &countSeriesLifecycleCallback{}
		opts := DefaultHeadOptions()
		opts.ChunkDirRoot = dir
		opts.EnableExemplarStorage = true
		opts.MaxExemplars.Store(100)
		opts.OutOfOrderTimeWindow.Store(100000)
		opts.SeriesCallback = cb
		h, err := NewHead(nil, nil, wal, wbl, opts, nil)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, h.Close())
		}()

		require.NoError(t, h.Init(minValidTime))

		// Only the 5 live series must ever be created (refLiveTombDup aliases refLiveFloat).
		const wantSeries = 5
		require.Equal(t, uint64(wantSeries), h.NumSeries())
		require.Equal(t, float64(wantSeries), prom_testutil.ToFloat64(h.metrics.seriesCreated))
		require.Zero(t, prom_testutil.ToFloat64(h.metrics.seriesRemoved))
		require.Equal(t, int64(wantSeries), cb.created.Load())
		require.Zero(t, cb.deleted.Load())

		// lastSeriesID must still advance past the skipped dead series.
		require.Equal(t, uint64(refHighDeadSeries), h.lastSeriesID.Load())

		// No spurious unknown references from skipped dead metadata/series.
		for _, typ := range []string{"series", "samples", "exemplars", "histograms", "metadata", "tombstones"} {
			require.Zero(t, prom_testutil.ToFloat64(h.metrics.walReplayUnknownRefsTotal.WithLabelValues(typ)), "unexpected unknown WAL ref for %s", typ)
		}
		require.Zero(t, prom_testutil.ToFloat64(h.metrics.wblReplayUnknownRefsTotal.WithLabelValues("series")))

		// Verify live metadata is preserved.
		ms := h.series.getByHash(lblLiveFloat.Hash(), lblLiveFloat)
		require.NotNil(t, ms)
		require.Equal(t, metadata.Metadata{Type: "gauge", Unit: "requests", Help: "live float"}, ms.meta.Value())

		// Verify samples, timestamps, and duplicate-ref partial tombstone.
		q, err := NewBlockQuerier(h, math.MinInt64, math.MaxInt64)
		require.NoError(t, err)
		defer q.Close()
		got := query(t, q, labels.MustNewMatcher(labels.MatchRegexp, "__name__", "live_.*"))
		expected := map[string][]chunks.Sample{
			lblLiveFloat.String():     {sample{t: liveTime + 1000, f: 99.0}},
			lblLiveHist.String():      {sample{t: liveTime, h: histSample}},
			lblLiveFloatHist.String(): {sample{t: liveTime, fh: floatHistSample}},
		}
		requireEqualSeries(t, expected, got, true)

		// Verify WBL-only series recovered its out-of-order sample.
		oooIso := h.oooIso.TrackReadAfter(0)
		oooQ := NewHeadAndOOOQuerier(math.MinInt64, math.MinInt64, math.MaxInt64, h, oooIso, nil, false)
		defer oooIso.Close()
		gotOOO := query(t, oooQ, labels.MustNewMatcher(labels.MatchEqual, "__name__", "live_wbl"))
		requireEqualSeries(t, map[string][]chunks.Sample{
			lblLiveWBL.String(): {sample{t: oldTime + 500, f: 13.5}},
		}, gotOOO, true)

		// Verify exemplar-only series recovered its exemplar.
		eq, err := h.ExemplarQuerier(context.Background())
		require.NoError(t, err)
		exRes, err := eq.Select(liveTime, liveTime, []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "__name__", "live_exemplar")})
		require.NoError(t, err)
		require.Len(t, exRes, 1)
		require.Len(t, exRes[0].Exemplars, 1)
		require.Equal(t, "abc", exRes[0].Exemplars[0].Labels.Get("trace_id"))
	})

	t.Run("corruption in WAL segment still replays valid prefix and reports error", func(t *testing.T) {
		dir := t.TempDir()
		walDir := filepath.Join(dir, "wal")
		wal, err := wlog.NewSize(nil, nil, walDir, 32*1024, compression.None)
		require.NoError(t, err)

		lblLive := labels.FromStrings("__name__", "live_before_corrupt")
		populateTestWL(t, wal, []any{
			[]record.RefSeries{
				{Ref: 1, Labels: labels.FromStrings("__name__", "dead_before_corrupt")},
				{Ref: 2, Labels: lblLive},
			},
			[]record.RefSample{
				{Ref: 1, T: oldTime, V: 1},
				{Ref: 2, T: liveTime, V: 123},
			},
		}, nil, false)
		seg, off, err := wal.LastSegmentAndOffset()
		require.NoError(t, err)
		// Write another record past the valid prefix, then corrupt it.
		populateTestWL(t, wal, []any{
			[]record.RefSample{{Ref: 2, T: liveTime + 1000, V: 456}},
		}, nil, false)
		require.NoError(t, wal.Close())

		f, err := os.OpenFile(wlog.SegmentName(walDir, seg), os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteAt([]byte{0xff}, int64(off))
		require.NoError(t, err)
		require.NoError(t, f.Close())

		wal, err = wlog.NewSize(nil, nil, walDir, 32*1024, compression.None)
		require.NoError(t, err)
		opts := DefaultHeadOptions()
		opts.ChunkDirRoot = dir
		h, err := NewHead(nil, nil, wal, nil, opts, nil)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, h.Close())
		}()

		err = h.Init(minValidTime)
		var corrErr *wlog.WLCorruptionErr
		require.ErrorAs(t, err, &corrErr)

		// The valid prefix live series was still loaded, and the dead series was skipped.
		require.Equal(t, uint64(1), h.NumSeries())
		require.Equal(t, float64(1), prom_testutil.ToFloat64(h.metrics.seriesCreated))
		q, err := NewBlockQuerier(h, math.MinInt64, math.MaxInt64)
		require.NoError(t, err)
		defer q.Close()
		requireEqualSeries(t, map[string][]chunks.Sample{
			lblLive.String(): {sample{t: liveTime, f: 123}},
		}, query(t, q, labels.MustNewMatcher(labels.MatchEqual, "__name__", "live_before_corrupt")), true)
	})

	t.Run("corruption in WBL segment still replays WAL and returns errLoadWbl", func(t *testing.T) {
		dir := t.TempDir()
		walDir := filepath.Join(dir, "wal")
		wblDir := filepath.Join(dir, wlog.WblDirName)

		wal, err := wlog.NewSize(nil, nil, walDir, 32*1024, compression.None)
		require.NoError(t, err)
		wbl, err := wlog.NewSize(nil, nil, wblDir, 32*1024, compression.None)
		require.NoError(t, err)

		lblLive := labels.FromStrings("__name__", "live_wal")
		populateTestWL(t, wal, []any{
			[]record.RefSeries{
				{Ref: 1, Labels: labels.FromStrings("__name__", "dead_wal")},
				{Ref: 2, Labels: lblLive},
			},
			[]record.RefSample{
				{Ref: 1, T: oldTime, V: 1},
				{Ref: 2, T: liveTime, V: 77},
			},
		}, nil, false)
		populateTestWL(t, wbl, []any{
			[]record.RefSample{{Ref: 2, T: oldTime + 100, V: 88}},
		}, nil, false)
		wblSeg, _, err := wbl.LastSegmentAndOffset()
		require.NoError(t, err)
		require.NoError(t, wal.Close())
		require.NoError(t, wbl.Close())

		f, err := os.OpenFile(wlog.SegmentName(wblDir, wblSeg), os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteAt([]byte{0xff}, 0)
		require.NoError(t, err)
		require.NoError(t, f.Close())

		wal, err = wlog.NewSize(nil, nil, walDir, 32*1024, compression.None)
		require.NoError(t, err)
		wbl, err = wlog.NewSize(nil, nil, wblDir, 32*1024, compression.None)
		require.NoError(t, err)
		opts := DefaultHeadOptions()
		opts.ChunkDirRoot = dir
		opts.OutOfOrderTimeWindow.Store(100000)
		h, err := NewHead(nil, nil, wal, wbl, opts, nil)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, h.Close())
		}()

		err = h.Init(minValidTime)
		var wblErr *errLoadWbl
		require.ErrorAs(t, err, &wblErr)
		require.Equal(t, uint64(1), h.NumSeries())
		require.Equal(t, float64(1), prom_testutil.ToFloat64(h.metrics.seriesCreated))
	})

	t.Run("restart recovery after compaction preserves live series and skips dead ones", func(t *testing.T) {
		dir := t.TempDir()
		opts := DefaultOptions()
		opts.MinBlockDuration = 1000
		opts.MaxBlockDuration = 1000
		db, err := Open(dir, nil, nil, opts, nil)
		require.NoError(t, err)
		db.DisableCompactions()

		app := db.AppenderV2(context.Background())
		for i := range 50 {
			_, err := app.Append(0, labels.FromStrings("__name__", "dead", "i", strconv.Itoa(i)), 0, 100, float64(i), nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		for i := range 10 {
			_, err := app.Append(0, labels.FromStrings("__name__", "live", "i", strconv.Itoa(i)), 0, 2000, float64(i), nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
		require.NoError(t, db.CompactHead(NewRangeHead(db.head, 0, 1000)))
		require.NoError(t, db.Close())

		db, err = Open(dir, nil, nil, opts, nil)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, db.Close())
		}()

		require.Equal(t, uint64(10), db.Head().NumSeries())
		require.Equal(t, float64(10), prom_testutil.ToFloat64(db.head.metrics.seriesCreated))
		require.Zero(t, prom_testutil.ToFloat64(db.head.metrics.seriesRemoved))
		require.Zero(t, prom_testutil.ToFloat64(db.head.metrics.walReplayUnknownRefsTotal.WithLabelValues("samples")))

		q, err := db.Querier(1500, 2500)
		require.NoError(t, err)
		defer q.Close()
		got := query(t, q, labels.MustNewMatcher(labels.MatchEqual, "__name__", "live"))
		require.Len(t, got, 10)
		for i := range 10 {
			l := labels.FromStrings("__name__", "live", "i", strconv.Itoa(i))
			require.Equal(t, []chunks.Sample{sample{t: 2000, f: float64(i)}}, got[l.String()])
		}
	})
}

// BenchmarkWALReplayWithDeadSeries measures WAL replay latency and peak heap
// usage as the number of already-obsolete series (< minValidTime) grows while
// the live series set stays constant.
func BenchmarkWALReplayWithDeadSeries(b *testing.B) {
	const (
		liveCount    = 10000
		minValidTime = int64(10000)
		deadTime     = int64(1000)
		liveTime     = int64(20000)
		batchSize    = 500
	)
	for _, deadCount := range []int{0, 50000, 100000} {
		b.Run(fmt.Sprintf("dead=%d,live=%d", deadCount, liveCount), func(b *testing.B) {
			dir := b.TempDir()
			wal, err := wlog.NewSize(nil, nil, dir, 32*1024*1024, compression.Snappy)
			require.NoError(b, err)

			var buf []byte
			ref := chunks.HeadSeriesRef(1)
			seriesBatch := make([]record.RefSeries, 0, batchSize)
			sampleBatch := make([]record.RefSample, 0, batchSize)
			sb := labels.NewScratchBuilder(10)

			writeBatch := func(n int, ts int64, prefix string) {
				for written := 0; written < n; {
					m := min(batchSize, n-written)
					seriesBatch = seriesBatch[:0]
					sampleBatch = sampleBatch[:0]
					for range m {
						sb.Reset()
						sb.Add("__name__", "http_requests_total")
						sb.Add("env", "production")
						sb.Add("cluster", "us-east-1")
						sb.Add("namespace", "payments")
						sb.Add("service", "checkout-api")
						sb.Add("instance", fmt.Sprintf("%s-pod-%d", prefix, ref))
						sb.Add("method", "POST")
						sb.Add("status", "200")
						sb.Add("series_id", strconv.FormatUint(uint64(ref), 10))
						seriesBatch = append(seriesBatch, record.RefSeries{Ref: ref, Labels: sb.Labels()})
						sampleBatch = append(sampleBatch, record.RefSample{Ref: ref, T: ts, V: float64(ref)})
						ref++
					}
					buf = populateTestWL(b, wal, []any{seriesBatch, sampleBatch}, buf, false)
					written += m
				}
			}

			writeBatch(deadCount, deadTime, "dead")
			writeBatch(liveCount, liveTime, "live")
			require.NoError(b, wal.Close())

			b.ResetTimer()
			for b.Loop() {
				reopenWAL, err := wlog.NewSize(nil, nil, dir, 32*1024*1024, compression.Snappy)
				require.NoError(b, err)
				opts := DefaultHeadOptions()
				opts.ChunkDirRoot = b.TempDir()
				h, err := NewHead(nil, nil, reopenWAL, nil, opts, nil)
				require.NoError(b, err)
				require.NoError(b, h.Init(minValidTime))
				require.Equal(b, uint64(liveCount), h.NumSeries())
				require.NoError(b, h.Close())
			}

			// Measure peak HeapInuse delta outside the timed loop so periodic
			// runtime.ReadMemStats pauses do not distort ns/op, B/op, or allocs/op.
			b.StopTimer()
			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)

			var peak atomic.Uint64
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				var ms runtime.MemStats
				ticker := time.NewTicker(1 * time.Millisecond)
				defer ticker.Stop()
				for {
					runtime.ReadMemStats(&ms)
					for cur := peak.Load(); ms.HeapInuse > cur && !peak.CompareAndSwap(cur, ms.HeapInuse); cur = peak.Load() {
					}
					select {
					case <-stop:
						return
					case <-ticker.C:
					}
				}
			}()

			reopenWAL, err := wlog.NewSize(nil, nil, dir, 32*1024*1024, compression.Snappy)
			require.NoError(b, err)
			opts := DefaultHeadOptions()
			opts.ChunkDirRoot = b.TempDir()
			h, err := NewHead(nil, nil, reopenWAL, nil, opts, nil)
			require.NoError(b, err)
			err = h.Init(minValidTime)
			close(stop)
			<-done
			require.NoError(b, err)
			require.Equal(b, uint64(liveCount), h.NumSeries())
			require.NoError(b, h.Close())

			var peakDelta uint64
			if p := peak.Load(); p > before.HeapInuse {
				peakDelta = p - before.HeapInuse
			}
			b.ReportMetric(float64(peakDelta)/(1024*1024), "peak-heap-inuse-MB")
		})
	}
}
