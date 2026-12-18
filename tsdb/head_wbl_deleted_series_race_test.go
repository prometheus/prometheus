package tsdb

import (
	"context"
	"strconv"
	"testing"

	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
)

// TestWBLReplay_FindsSeriesGarbageCollectedAfterConcurrentOOOCompaction commits out-of-order
// samples of many series while the out-of-order compaction runs. Commit inserts the samples into
// the series' out-of-order head chunks before it logs them to the WBL, and the compaction cuts the
// WBL before it m-maps those chunks, so a commit can log to the WBL segment that the compaction
// keeps samples that the compaction writes to the block. The head GC then deletes the series,
// and a restart from a chunk snapshot must still find the series of those WBL records.
func TestWBLReplay_FindsSeriesGarbageCollectedAfterConcurrentOOOCompaction(t *testing.T) {
	const (
		chunkRange = 1000 // Blocks and head chunks span 1000ms, to keep timestamps small.
		// Enough series that the commit and the compaction overlap: each walks every series.
		numSeries = 5000
		// The race usually hits on the first attempt, but it depends on timing.
		attempts = 20
	)
	ctx := context.Background()

	for attempt := range attempts {
		opts := DefaultOptions()
		opts.MinBlockDuration = chunkRange
		opts.MaxBlockDuration = chunkRange
		// Accept samples up to 10 blocks older than the newest sample in the head.
		opts.OutOfOrderTimeWindow = 10 * chunkRange
		// Close writes a chunk snapshot, which only holds the series in the head, and Open loads it
		// instead of replaying the WAL before it.
		opts.EnableMemorySnapshotOnShutdown = true

		db := newTestDB(t, withOpts(opts))
		// The test runs each compaction itself.
		db.DisableCompactions()

		// Setup: compact in-order data of another series to blocks, so that the head only accepts
		// samples at t=500 and t=501 as out-of-order samples.
		other := labels.FromStrings("series", "other")
		app := db.AppenderV2(ctx)
		_, err := app.Append(0, other, 0, 10, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		_, err = app.Append(0, other, 0, 3*chunkRange, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		require.NoError(t, app.Commit())
		require.NoError(t, db.Compact(ctx))

		// Step 1: each series has only out-of-order data in the head.
		series := make([]labels.Labels, numSeries)
		app = db.AppenderV2(ctx)
		for i := range series {
			series[i] = labels.FromStrings("series", "ooo", "i", strconv.Itoa(i))
			_, err := app.Append(0, series[i], 0, 500, 1, nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())

		// Step 2: commit another out-of-order sample of each series while the out-of-order
		// compaction runs. For each series whose sample the commit inserts before the compaction
		// m-maps the series' head chunk, and logs to the WBL after the compaction cuts the WBL, the
		// sample is in the block and its WBL record is in the segment that the compaction keeps.
		errc := make(chan error, 1)
		go func() {
			app := db.AppenderV2(ctx)
			for _, s := range series {
				if _, err := app.Append(0, s, 0, 501, 1, nil, nil, storage.AOptions{}); err != nil {
					errc <- err
					return
				}
			}
			errc <- app.Commit()
		}()
		// Step 3: the out-of-order compaction cuts a new WBL segment, writes the series' samples to
		// a block, and deletes the WBL segments before the new one. Head GC then deletes the series
		// that have no data left in the head.
		require.NoError(t, db.CompactOOOHead(ctx))
		require.NoError(t, <-errc)

		// Step 4: restart. Close writes a chunk snapshot without the deleted series. Open loads it
		// and replays the WAL after it, which doesn't declare those series, then replays the WBL
		// segment that the compaction kept.
		dir := db.Dir()
		require.NoError(t, db.Close())
		db, err = Open(dir, nil, nil, opts, nil)
		require.NoError(t, err)

		// No data is lost: every series is queryable, from the block, or from the head if the race
		// missed it.
		q, err := db.Querier(0, 10*chunkRange)
		require.NoError(t, err)
		require.Len(t, query(t, q, labels.MustNewMatcher(labels.MatchEqual, "series", "ooo")), numSeries)

		// The bug: WBL replay finds records of series it doesn't know, and reports them as unknown
		// series references.
		unknown := prom_testutil.ToFloat64(db.head.metrics.wblReplayUnknownRefsTotal.WithLabelValues("series"))
		require.NoError(t, db.Close())
		require.Zero(t, unknown, "attempt %d: WBL replay found records of unknown series", attempt)
	}
}
