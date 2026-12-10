# Bug Investigation: prometheus_tsdb_head_chunks Goes Negative
## Issue: https://github.com/prometheus/prometheus/issues/10884
## PR under review: https://github.com/prometheus/prometheus/pull/17775

---

## Symptom

`prometheus_tsdb_head_chunks` (a Prometheus gauge tracking the total number of
chunks in the in-memory head block) reports negative values after a restart.
The metric is computed as `chunksCreated - chunksRemoved`. Production reports
show `chunksRemoved > chunksCreated` by tens of thousands.

---

## Root Cause

`deleteSeriesByID` (called during WAL replay when a full-range tombstone is
encountered) removes a series' chunk count from the gauge but does **not** clear
`series.mmappedChunks` or `series.headChunks` on the struct. A
`resetSeriesWithMMappedChunks` call for the same struct is already queued in
the same processor's FIFO channel. When it executes, it subtracts
`len(series.mmappedChunks)` from the gauge a **second time**.

### The WAL Structure That Triggers It

This happens when a stale series is truncated (`truncateStaleSeries`) and the
same label set is immediately re-created. The WAL ends up with this record
order in a single segment or checkpoint:

```
series(ref=1, labels={foo=bar})          ← old series
tombstone(ref=1, [MinInt64, MaxInt64])   ← written by truncateStaleSeries
series(ref=2, labels={foo=bar})          ← new series, same labels
samples(ref=2, ...)
```

### WAL Replay Processor Queue

Both series records map to the same `memSeries` (because they share labels).
Both reset items AND the delete item land in the **same processor shard** (items
are routed by `mSeries.ref % concurrency`), giving this FIFO queue:

```
[1] reset(mSeries, mmappedChunks[ref1]=M chunks, walRef=ref1)
[2] deleteSeriesByID(ref1)
[3] reset(mSeries, mmappedChunks[ref2]=N chunks, walRef=ref2)
```

### Step-by-Step Gauge Accounting (M=3, N=0)

| Step | Operation | chunksCreated | chunksRemoved | gauge | series.mmappedChunks |
|------|-----------|---------------|---------------|-------|----------------------|
| start | loadMmappedChunks | 0 | 0 | 0 | nil (in map, not counted) |
| [1] | reset(ref1): created+=3, removed+=0 | 3 | 0 | **3** | [3 chunks] |
| sample replay | staleNaN at t=3500, new head chunk | 4 | 0 | **4** | [3 chunks] |
| [2] | deleteSeriesByID: removed += 3+1=4 | 4 | 4 | **0** | **[3 chunks] ← not cleared!** |
| [3] | reset(ref2, N=0): created+=0, removed+=3 | 4 | 7 | **-3** ← BUG | nil |

The fix: clear `series.mmappedChunks = nil` (and `headChunks = nil`) in
`deleteSeriesByID` after accounting for them.

---

## Why the Processor Order Is Deterministic

The processor input channel has a buffer of 300 (`head_wal.go:600`). The main
WAL-replay goroutine queues all three items before the processor goroutine
processes any of them. Because both reset items use the same `mSeries.ref` for
routing (line `head_wal.go:270`), they go to the same shard. The queue order
exactly mirrors the WAL record order.

---

## Why PR #17775's Fix Is Incorrect

PR #17775 changes `resetSeriesWithMMappedChunks` to skip removing
`mSeries.mmappedChunks` when `mSeries.ref != walSeriesRef` (the "duplicate
ref" case). This is wrong for the **normal** multiRef scenario where no
tombstone is involved:

```
[1] reset(mSeries, ref1_chunks=5, walRef=ref1) → gauge=5, mmappedChunks=[5]
[2] reset(mSeries, ref2_chunks=2, walRef=ref2) → should be gauge=2
    With PR fix: skips removal of [5] → gauge=7 (overcounts!)
```

The correct fix is narrower: clear the stale fields in `deleteSeriesByID`
itself so any subsequent `resetSeriesWithMMappedChunks` sees zero old chunks.

---

## The Fix

**`tsdb/head.go` in `deleteSeriesByID`** (~line 2194):

```go
chunksRemoved += len(series.mmappedChunks)
// Clear to prevent double-subtraction if resetSeriesWithMMappedChunks
// is already queued on the same processor after this deletion.
series.mmappedChunks = nil
if series.headChunks != nil {
    chunksRemoved += series.headChunks.len()
    series.headChunks = nil
}
```

---

## The Reproducing Test

`tsdb/head_test.go:TestHead_WALMultiRef_StaleDeletion_ChunkGaugeNotNegative`

Sequence:
1. Create series ref1 with 3 m-mapped chunks (samples at t=100, 1200, 2300, 3400)
2. Append staleNaN at t=3500 → `series.lastValue = staleNaN`
3. Call `head.truncateStaleSeries([ref1], 3500)` → deletes ref1, writes tombstone to WAL
4. Append to same labels at t=5000 → creates ref2 with 0 m-mapped chunks
5. Close head
6. Reopen → WAL replay → check `head.metrics.chunks >= 0`

Without fix: gauge = -3 (5/5 runs). With fix: gauge = 1 (correct).

---

## Key File Locations

| Concern | File | Key lines |
|---------|------|-----------|
| The fix | `tsdb/head.go` | `deleteSeriesByID` ~line 2160 |
| Double-removal site | `tsdb/head_wal.go` | `resetSeriesWithMMappedChunks` line 514 |
| Processor FIFO | `tsdb/head_wal.go` | `processWALSamples` line 636 |
| Tombstone → delete dispatch | `tsdb/head_wal.go` | loadWAL line 312–351 |
| Tombstone writer | `tsdb/head.go` | `truncateStaleSeries` line 1216 |
| Stale series remover | `tsdb/head.go` | `gcStaleSeries` line 2122 |
| Processor routing | `tsdb/head_wal.go` | line 270 (`idx := mSeries.ref % concurrency`) |
| Channel buffer size | `tsdb/head_wal.go` | `walSubsetProcessor.setup()` line 599–603 |
