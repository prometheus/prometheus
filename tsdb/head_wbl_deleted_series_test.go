package tsdb

import (
	"context"
	"testing"

	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/wlog"
)

// TestWBLReplay_FindsSeriesGarbageCollectedAfterOOOCompaction covers a series with only
// out-of-order data, which the out-of-order compaction writes to a block and the head GC then
// deletes. Commit inserts out-of-order samples into the head before it logs them to the WBL, and the
// compaction cuts the WBL before it m-maps the head chunks, so a commit that runs during the
// compaction can log a sample that the compaction writes to the block to the WBL segment that the
// compaction keeps. A restart must find the series of that record: after a WAL checkpoint, or from
// a chunk snapshot. The test writes that WBL record directly, so that it doesn't depend on timing.
func TestWBLReplay_FindsSeriesGarbageCollectedAfterOOOCompaction(t *testing.T) {
	// The same sequence, with the two kinds of restart that lose the series record.
	for name, snapshot := range map[string]bool{"WAL checkpoint": false, "chunk snapshot": true} {
		t.Run(name, func(t *testing.T) {
			const chunkRange = 1000 // Blocks and head chunks span 1000ms, to keep timestamps small.
			ctx := context.Background()
			opts := DefaultOptions()
			opts.MinBlockDuration = chunkRange
			opts.MaxBlockDuration = chunkRange
			// Accept samples up to 10 blocks older than the newest sample in the head.
			opts.OutOfOrderTimeWindow = 10 * chunkRange
			// In the snapshot variant, Close writes a chunk snapshot, which only holds the series
			// in the head, and Open loads it instead of replaying the WAL before it.
			opts.EnableMemorySnapshotOnShutdown = snapshot

			db := newTestDB(t, withOpts(opts))
			// The test runs each compaction itself.
			db.DisableCompactions()
			ooo := labels.FromStrings("series", "ooo")
			other := labels.FromStrings("series", "other")

			// Setup: compact in-order data of another series to blocks, so that the head only
			// accepts a sample at t=500 as an out-of-order sample.
			app := db.AppenderV2(ctx)
			_, err := app.Append(0, other, 0, 10, 1, nil, nil, storage.AOptions{})
			require.NoError(t, err)
			_, err = app.Append(0, other, 0, 3*chunkRange, 1, nil, nil, storage.AOptions{})
			require.NoError(t, err)
			require.NoError(t, app.Commit())
			require.NoError(t, db.Compact(ctx))

			// Step 1: the series has only out-of-order data in the head. Its series record goes to
			// the WAL, and its sample to the WAL and the WBL.
			app = db.AppenderV2(ctx)
			oooRef, err := app.Append(0, ooo, 0, 500, 1, nil, nil, storage.AOptions{})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			// Step 3: the out-of-order compaction cuts a new WBL segment, writes the sample to a
			// block, and deletes the WBL segments before the new one. Head GC then deletes the
			// series, since it has no data left in the head.
			require.NoError(t, db.CompactOOOHead(ctx))
			require.Nil(t, db.head.series.getByHash(ooo.Hash(), ooo), "the head GC must delete the series")

			// Step 2, which the test does after the compaction instead of during it: the WBL record
			// of a commit that inserted the sample before the compaction m-mapped its chunk, and
			// logged it after the compaction cut the WBL. Its sample is the one in the block. The
			// record ends up in the same WBL segment as in the race: the one that the compaction
			// cut and kept.
			var enc record.Encoder
			require.NoError(t, db.head.wbl.Log(enc.Samples([]record.RefSample{{Ref: chunks.HeadSeriesRef(oooRef), T: 500, V: 1}}, nil)))

			if !snapshot {
				// Step 4, WAL checkpoint variant: checkpoint the WAL with a mint past the series'
				// WAL expiry, so that the checkpoint drops its series record. Each truncateWAL call
				// starts a new WAL segment and checkpoints only the older two thirds of the
				// segments, so it takes a few calls until a checkpoint covers the segment with the
				// series record. Resetting lastWALTruncationTime lets each call use the same mint.
				_, firstCheckpoint, err := wlog.LastCheckpoint(db.head.wal.Dir())
				if err != nil {
					firstCheckpoint = -1 // No checkpoint yet.
				}
				for i := 0; i < 10; i++ {
					db.head.lastWALTruncationTime.Store(0)
					require.NoError(t, db.head.truncateWAL(5*chunkRange))
				}
				_, lastCheckpoint, err := wlog.LastCheckpoint(db.head.wal.Dir())
				require.NoError(t, err)
				require.Greater(t, lastCheckpoint, firstCheckpoint)
			}

			// Step 4: restart. Open replays the checkpoint and the WAL after it, or loads the
			// chunk snapshot and replays the WAL after it. Neither declares the series anymore.
			// Then it replays the WBL segment that the compaction kept.
			dir := db.Dir()
			require.NoError(t, db.Close())
			db, err = Open(dir, nil, nil, opts, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })

			// The bug: WBL replay finds the record of a series it doesn't know, and reports it as an
			// unknown series reference. The sample isn't lost, since it is in the block.
			for _, kind := range []string{"series", "samples", "mmap_markers"} {
				require.Zero(t, prom_testutil.ToFloat64(db.head.metrics.wblReplayUnknownRefsTotal.WithLabelValues(kind)), kind)
			}
		})
	}
}
