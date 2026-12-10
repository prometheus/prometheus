# Future Fix: OOO Chunk Gauge Inflation in deleteSeriesByID
## Related to: https://github.com/prometheus/prometheus/issues/10884

---

## Summary

`deleteSeriesByID` (WAL replay only) does not account for
`series.ooo.oooMmappedChunks` when updating the `prometheus_tsdb_head_chunks`
gauge. This causes the gauge to be inflated by the number of OOO m-mapped
chunks that were loaded for that series during WAL replay.

This is the OOO counterpart of the double-subtract bug fixed in the same
function for in-order `mmappedChunks` (see `notes/bug-10884-investigation.md`).

---

## Why It Was Not Included in the Original Fix PR

The production path that writes the tombstone to WAL
(`CompactStaleHead` → `SortedStaleSeriesRefsNoOOOData` → `truncateStaleSeries`)
explicitly skips any series where `s.ooo != nil`. Therefore `deleteSeriesByID`
is never called during WAL replay for a series that *currently* has OOO data.

However, a narrower window exists:

1. A series accumulates OOO data → OOO compaction runs → `series.ooo` is cleared
   in memory, but the OOO m-mapped chunk files on disk are not yet truncated.
2. The series receives a staleNaN → `SortedStaleSeriesRefsNoOOOData` now sees
   `s.ooo == nil` → includes the series → tombstone written to WAL.
3. The process restarts before `chunkDiskMapper.Truncate(mint)` fires.
4. On WAL replay: `loadMmappedChunks` finds the old OOO disk chunks for this
   ref and loads them. `resetSeriesWithMMappedChunks` adds them to the gauge.
   `deleteSeriesByID` subtracts only `mmappedChunks` and `headChunks`, not
   `ooo.oooMmappedChunks` → gauge inflated by N.

The test written during the original investigation (`TestHead_WALMultiRef_
StaleDeletion_OOOChunkGaugeNotInflated`) exercised the fix correctly but drove
`truncateStaleSeries` directly with `s.ooo != nil`, which is not the production
path. It was removed to keep the PR focused.

---

## The Fix

In `deleteSeriesByID` (`tsdb/head.go`), after the existing `mmappedChunks`
accounting, add:

```go
if series.ooo != nil {
    chunksRemoved += len(series.ooo.oooMmappedChunks)
}
series.ooo = nil
```

The full block becomes:

```go
chunksRemoved += len(series.mmappedChunks)
if series.headChunks != nil {
    chunksRemoved += series.headChunks.len()
}
if series.ooo != nil {
    chunksRemoved += len(series.ooo.oooMmappedChunks)
}
// Clear chunk fields so that a resetSeriesWithMMappedChunks call already
// queued on the same WAL-replay processor shard does not subtract the
// same chunks from the gauge a second time.
series.mmappedChunks = nil
series.ooo = nil
```

---

## Test Approach for the Follow-up PR

The test must faithfully reproduce the production path. The sequence is:

1. Use a real `DB` (not a bare `Head`) so that `CompactStaleHead` and
   `compactOOO` can be exercised.
2. Append in-order and OOO samples to a series.
3. Run OOO compaction so that the OOO data is written to a block and
   `series.ooo` is cleared in memory, but do NOT run `head.Truncate` (so
   that the OOO m-mapped chunk files remain on disk).
4. Mark the series stale (append staleNaN).
5. Call `db.CompactStaleHead()` — this time `SortedStaleSeriesRefsNoOOOData`
   will include the series (ooo == nil) and write the tombstone to WAL.
6. Close and reopen the DB.
7. Assert `prometheus_tsdb_head_chunks == 0.0`.

Without the fix the gauge is inflated by the number of OOO m-mapped chunks
that were on disk for the deleted series.

---

## Why the Fix Is Safe

- `deleteSeriesByID` is only called during WAL replay (single-threaded phase).
- After the function removes the series from both the ref map and hash map,
  nothing can look up that `memSeries` pointer anymore.
- Setting `series.ooo = nil` after accounting prevents a subsequent
  `resetSeriesWithMMappedChunks` (already in the FIFO queue for the same
  processor shard, from a re-registration of the same label set) from
  double-subtracting the OOO chunks — it would see `ooo == nil` and subtract
  nothing, which is correct because `deleteSeriesByID` already accounted for
  those chunks.
- `series.ooo.oooHeadChunk` is never counted here because partial OOO head
  chunks are not persisted to disk (without a WBL) and are never loaded by
  `loadMmappedChunks`. There is nothing to subtract.
