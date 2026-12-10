# Prometheus TSDB and WAL Architecture

A bottom-up deep-dive into how Prometheus stores, replays, and compacts time-series
data. Every claim links to a specific file and line so you can jump straight to the
code.

---

## Table of Contents

1. [Bird's-eye view](#1-birds-eye-view)
2. [On-disk layout](#2-on-disk-layout)
3. [The WAL (Write-Ahead Log)](#3-the-wal)
4. [The Head block](#4-the-head-block)
5. [memSeries — one series in memory](#5-memseries)
6. [The append path](#6-the-append-path)
7. [M-mapped chunks (ChunkDiskMapper)](#7-m-mapped-chunks)
8. [WAL replay (Init)](#8-wal-replay)
9. [Stale series and truncation](#9-stale-series-and-truncation)
10. [Compaction: Head → Block](#10-compaction)
11. [Key metrics and gauges](#11-key-metrics)
12. [Thread-safety summary](#12-thread-safety)

---

## 1. Bird's-eye view

```
┌──────────────────────────────────────────────────────────┐
│                         DB                               │
│  tsdb/db.go:288                                          │
│                                                          │
│  ┌────────────┐   ┌────────────┐   ┌────────────────┐   │
│  │  Block[0]  │   │  Block[1]  │   │   Head block   │   │
│  │ (immutable)│   │ (immutable)│   │  (mutable)     │   │
│  └────────────┘   └────────────┘   │  tsdb/head.go  │   │
│                                    └────────────────┘   │
└──────────────────────────────────────────────────────────┘
```

`DB` (`tsdb/db.go:288`) is the top-level object. It owns:

- `blocks []*Block` — zero or more immutable, compacted blocks persisted to disk.
- `head *Head` — the single mutable in-memory block that receives all new writes.
- A background compactor goroutine that periodically moves Head data into new Blocks.

A **Block** is a directory containing:
- `chunks/` — raw chunk data files
- `index` — a postings + label index
- `tombstones` — deleted time ranges
- `meta.json` — block metadata (ULID, mint, maxt, stats)

The **Head** is different: it is backed by a WAL for durability and by
memory-mapped chunk files for large chunk data that doesn't fit in RAM.

---

## 2. On-disk layout

```
<data-dir>/
  wal/                    ← Write-Ahead Log
    00000001              ← segment files (128 MB each by default)
    00000002
    checkpoint.000002/    ← latest checkpoint (compacted WAL snapshot)
      00000000
  chunks_head/            ← m-mapped head chunks (ChunkDiskMapper)
    000001
    000002
  01HZ.../                ← immutable Block (ULID directory name)
    chunks/
      000001
    index
    tombstones
    meta.json
  01IA.../                ← another Block
    ...
```

---

## 3. The WAL

### 3.1 Physical format

The WAL (`tsdb/wlog/wlog.go`) is a sequence of fixed-size **segments**
(default 128 MB, `wlog.go:41`). Each segment is divided into 32 KB **pages**
(`wlog.go:42`). Each page holds one or more **record fragments**, each with a
7-byte header (`wlog.go:43`):

```
 0      1      2      3      4      5      6      7…
┌──────┬──────┬──────┬──────┬──────┬──────┬──────┬──────────────────────┐
│ type │      CRC32 (4 bytes)      │  data length  │  payload …          │
└──────┴──────┴──────┴──────┴──────┴──────┴──────┴──────────────────────┘
```

Fragment `type` values:
- `recFull=1` — the entire record fits in one fragment
- `recFirst=2` — first fragment of a multi-page record
- `recMiddle=3` — middle fragment
- `recLast=4` — last fragment

The `WL` struct (`wlog.go:182`) keeps an active `*Segment` and an in-memory
`*page`. When a page fills up it is `sync.Write`-flushed to the segment file.
When a segment reaches `segmentSize`, a new segment is created.

### 3.2 Logical record types

Each full (reassembled) record starts with a 1-byte type tag defined in
`tsdb/record/record.go:38`:

| Value | Name | Contents |
|-------|------|----------|
| 1 | `Series` | Label set + series reference (uint64) |
| 2 | `Samples` | (ref, timestamp, value) tuples |
| 3 | `Tombstones` | (ref, [mint,maxt]) pairs |
| 4 | `Exemplars` | Exemplar data |
| 5 | `MmapMarkers` | OOO WBL: marks a chunk as m-mapped |
| 6 | `Metadata` | Series metadata |
| 7 | `HistogramSamples` | Native histogram samples |
| 8 | `FloatHistogramSamples` | Float histogram samples |
| 9 | `CustomBucketsHistogramSamples` | |
| 10 | `CustomBucketsFloatHistogramSamples` | |
| 11 | `SamplesV2` | Enhanced float samples with optional start-time |

### 3.3 WAL checkpoints

Periodically (every 2× segment count by default) the WAL is **checkpointed**:
all live series records plus recent samples (after a cutoff) are written into a
fresh `checkpoint.NNNNNN/` directory. Old segments up to that point are then
deleted. On the next restart, replay starts from the checkpoint, then continues
through the remaining segments.

This bounds replay time: instead of replaying months of segments, you only
replay the checkpoint plus the last few segments.

### 3.4 WBL (Write-Behind Log for OOO)

Out-of-order samples have their own `wbl/` directory (same WAL format). OOO
samples are written to both the WAL and the WBL. The WBL's `MmapMarkers` record
type notifies replay that an OOO chunk has been m-mapped and its WBL entries can
be discarded.

---

## 4. The Head block

`Head` (`tsdb/head.go:68`) is the central in-memory write buffer. Key fields:

```go
type Head struct {
    chunkRange  atomic.Int64      // chunk duration target (default 2h)
    minTime, maxTime atomic.Int64 // time range of all samples in head

    metrics         *headMetrics   // Prometheus metrics (including chunks gauge)
    wal, wbl        *wlog.WL       // WAL and out-of-order WAL
    series          *stripeSeries  // all memSeries, sharded by hash
    postings        *index.MemPostings // inverted label index
    tombstones      *tombstones.MemTombstones
    chunkDiskMapper *chunks.ChunkDiskMapper // mmap chunk writer/reader
    // ...
}
```
(`head.go:68–146`)

`stripeSeries` is a hash-sharded map (default 512 stripes) of
`chunks.HeadSeriesRef → *memSeries`. Each stripe has its own `sync.RWMutex`,
giving fine-grained lock parallelism.

### 4.1 Startup sequence: `Init`

`head.Init(minValidTime)` (`head.go:675`) is called once on startup:

```
Init()
  ├─ loadChunkSnapshot()        (if snapshot-on-shutdown enabled)
  ├─ loadMmappedChunks()        enumerate chunks_head/ files
  ├─ loadWAL(checkpoint)        replay checkpoint WAL
  ├─ loadWAL(segments)          replay remaining segments
  ├─ loadWBL()                  replay OOO WBL (if OOO enabled)
  └─ gc()                       discard series older than minValidTime
```

Each phase is described in detail in §8.

### 4.2 Shutdown sequence: `Close`

`head.Close()` (`head.go:1815`):

1. `mmapHeadChunks()` — flush all in-memory head chunks to disk.
2. Flush and close the WAL.
3. `performChunkSnapshot()` — optionally write a chunk snapshot so the next
   startup can skip most of WAL replay.

---

## 5. memSeries

`memSeries` (`head.go:2398`) represents one time series. It is NOT goroutine-safe;
callers hold `ms.Lock()` when writing.

```go
type memSeries struct {
    ref  chunks.HeadSeriesRef  // stable unique ID (monotonically increasing)
    lset labels.Labels

    // Immutable on-disk chunks not yet compacted into a Block.
    // Sorted by time. Older chunks are at lower indices.
    mmappedChunks []*mmappedChunk  // pointers into chunks_head/ files
    firstChunkID  chunks.HeadChunkID

    // In-memory chunks still being written.
    // headChunks points to the NEWEST chunk; headChunks.prev → older chunks.
    headChunks *memChunk

    mmMaxTime int64   // max timestamp of any mmapped chunk (WAL replay cache)
    nextAt    int64   // timestamp at which to cut the next chunk
    lastValue float64 // last float sample (duplicate detection)
    app       chunkenc.Appender

    ooo *memSeriesOOOFields // out-of-order data (nil if OOO disabled)
}
```

### 5.1 mmappedChunk vs memChunk

`mmappedChunk` (`head.go:2641`) is a lightweight descriptor:

```go
type mmappedChunk struct {
    ref        chunks.ChunkDiskMapperRef // encodes (fileSeq, offset) into 8 bytes
    minTime    int64
    maxTime    int64
    numSamples uint16
}
```

The actual bytes live in a memory-mapped file managed by `ChunkDiskMapper`.
`mmappedChunk` is cheap to keep in RAM; the kernel pages the data in on demand.

`memChunk` (`head.go:2564`) holds an active, mutable chunk:

```go
type memChunk struct {
    chunk            chunkenc.Chunk   // XOR/histogram encoded data
    minTime, maxTime int64
    prev             *memChunk        // linked list → older chunk
}
```

The linked list grows newest-first. When a chunk is full and gets m-mapped,
the `memChunk` node is discarded and a `mmappedChunk` descriptor is prepended
to `mmappedChunks`.

### 5.2 HeadChunkID vs HeadSeriesRef

- `HeadSeriesRef` — a **series** identifier, assigned once at series creation,
  never reused.
- `HeadChunkID` — a **chunk** identifier within a series, starting at
  `firstChunkID`. `mmappedChunks[i]` has ID `firstChunkID + i`.

---

## 6. The append path

A scrape calls `head.Appender(ctx)`, gets a `headAppender`, then calls
`Append(ref, labels, ts, val)` for each sample, then `Commit()`.

### 6.1 Series lookup / creation

`Append` calls `h.getOrCreate(hash, labels)` which:
1. Looks up `stripeSeries` by label hash.
2. If not found, calls `h.createSeriesForLabels` which:
   - Assigns a new `HeadSeriesRef` (atomic increment of `lastSeriesID`).
   - Creates `memSeries`.
   - Inserts into `stripeSeries` and `postings`.
   - Writes a `Series` record to the WAL.

### 6.2 Chunk management

`ms.append(startTime, ts, val, appendID, opts)` appends the sample to
`ms.headChunks`. If the chunk is full (by byte size or time range), it calls
`ms.cutNewHeadChunk()` which:
1. Creates a new `memChunk`.
2. Prepends it to the `headChunks` linked list.
3. Returns `chunkCreated = true`.

The appender then calls `ms.mmapChunks(chunkDiskMapper)` which walks
`headChunks` from oldest to newest and flushes any chunk older than the current
one to `ChunkDiskMapper`. The flushed chunks become `mmappedChunk` entries.

### 6.3 WAL write

`headAppender.Commit()` batches all new samples and writes a `Samples` record to
the WAL. New series were already written in `Append()` above. The WAL write is
the durability guarantee: if Prometheus crashes before `Commit` returns, the
samples are lost, but if it returns successfully the WAL has them.

---

## 7. M-mapped chunks

### 7.1 ChunkDiskMapper

`ChunkDiskMapper` (`tsdb/chunks/head_chunks.go:193`) manages the `chunks_head/`
directory. It maintains a sequence of files (named `000001`, `000002`, …). Each
file is memory-mapped with `mmap(2)`. Chunks are written sequentially; the
`ChunkDiskMapperRef` encodes `(fileSeq << 32) | offset` into a single `uint64`.

`WriteChunk` (`head_chunks.go:457`) appends the encoded chunk bytes to the active
file. Reading is zero-copy: the kernel pages in just the needed bytes.

### 7.2 Why m-map?

The head can accumulate many hours of data across millions of series. Keeping all
chunks in Go heap memory would bloat RSS enormously. M-mapping lets the kernel
manage which pages are physically resident based on recent access patterns.

### 7.3 IterateAllChunks

`loadMmappedChunks` (`head.go:907`) calls `chunkDiskMapper.IterateAllChunks`
which scans all `chunks_head/` files in sequence-order and invokes a callback
per chunk. This is how chunk descriptors are loaded back into `memSeries` on
startup.

---

## 8. WAL replay

WAL replay is where most of the subtle concurrency lives. This section maps each
step to its code.

### 8.1 loadMmappedChunks (head.go:907)

Runs before WAL replay. Reads every chunk from `chunks_head/` files:

- If the series was loaded from a **chunk snapshot** (`refSeries` map is populated):
  the chunk is appended directly to `ms.mmappedChunks` **with** gauge increment
  (`chunksCreated++`, `chunks++`).
- Otherwise the chunk descriptor is placed into a temporary
  `mmappedChunks[seriesRef]` map **without** gauge increment.
  The gauge will be updated later by `resetSeriesWithMMappedChunks`.

This distinction matters for the bug described in the companion document.

### 8.2 loadWAL (head_wal.go:78)

Spawns `N = WALReplayConcurrency` worker goroutines (`walSubsetProcessor`), each
processing a disjoint shard of series IDs (`ref % N`), plus one exemplar goroutine.

```
main goroutine:                    worker goroutines:
  decode loop                        processWALSamples()
  ──────────────                     ──────────────────
  Series record                  →   resetSeriesWithMMappedChunks
  Samples record                 →   ms.append for each sample
  Tombstone (full-range)         →   deleteSeriesByID
  Tombstone (partial)            →   h.tombstones.AddInterval
  Exemplar record                →   exemplar goroutine
```

#### Series records (head_wal.go:255)

```go
mSeries, created, err := h.getOrCreateWithOptionalID(walSeries.Ref, hash, labels, false)
if !created {
    multiRef[walSeries.Ref] = mSeries.ref   // different ref → same labels
}
idx := uint64(mSeries.ref) % uint64(concurrency)
processors[idx].input <- walSubsetProcessorInputItem{
    walSeriesRef:   walSeries.Ref,
    existingSeries: mSeries,
}
```

`getOrCreateWithOptionalID` tries to reuse the WAL ref as the series ref. If a
series with those labels already exists in memory (same labels, different ref),
`created=false` and the `multiRef` map records the alias.

The processor item uses `mSeries.ref` (the **in-memory** ref) for routing, but
carries `walSeriesRef` (the **WAL** ref) so `resetSeriesWithMMappedChunks` can
look up the correct chunk slice.

#### resetSeriesWithMMappedChunks (head_wal.go:514)

Called by the worker goroutine when it dequeues a series item:

```go
func (h *Head) resetSeriesWithMMappedChunks(mSeries *memSeries, mmc, oooMmc []*mmappedChunk, walSeriesRef chunks.HeadSeriesRef) (overlapped bool) {
    // Gauge update: new chunks in, old chunks out
    h.metrics.chunksCreated.Add(float64(len(mmc) + len(oooMmc)))
    h.metrics.chunksRemoved.Add(float64(len(mSeries.mmappedChunks)))
    h.metrics.chunks.Add(float64(len(mmc) + len(oooMmc) - len(mSeries.mmappedChunks)))

    mSeries.mmappedChunks = mmc
    mSeries.headChunks = nil  // any prior head chunk is now stale
    mSeries.app = nil
    // ...
}
```

For the **duplicate-ref** case (`mSeries.ref != walSeriesRef`), it first checks
if the new and old chunk ranges overlap (logs a debug message if so).

#### Samples (head_wal.go:277)

Samples are routed by their series ref (remapped via `multiRef` if necessary) to
the corresponding worker. The worker calls `ms.append` for each sample.

#### Tombstones (head_wal.go:312)

Full-range tombstones (`[MinInt64, MaxInt64]`):
```go
mod := uint64(s.Ref) % uint64(concurrency)
deleteSeriesShards[mod] = append(deleteSeriesShards[mod], chunks.HeadSeriesRef(s.Ref))
if r, ok := multiRef[chunks.HeadSeriesRef(s.Ref)]; ok {
    // also delete the in-memory alias
    mod := uint64(r) % uint64(concurrency)
    deleteSeriesShards[mod] = append(deleteSeriesShards[mod], r)
}
```
Then `processors[i].input <- walSubsetProcessorInputItem{deletedSeriesRefs: ...}`.

Partial tombstones are added directly to `h.tombstones` (no worker needed).

#### deleteSeriesByID (head.go:2160)

Called by the worker at the end of processing a batch:

```go
func (h *Head) deleteSeriesByID(ids []chunks.HeadSeriesRef) {
    for _, id := range ids {
        series := h.series.getByID(id)
        if series == nil { continue }
        // Subtract its chunks from the gauge
        chunksRemoved += len(series.mmappedChunks)
        series.mmappedChunks = nil    // ← critical: clear so double-removal can't happen
        if series.headChunks != nil {
            chunksRemoved += series.headChunks.len()
            series.headChunks = nil   // ← same
        }
        h.removeSeries(series)
    }
    h.metrics.chunksRemoved.Add(float64(chunksRemoved))
    h.metrics.chunks.Sub(float64(chunksRemoved))
}
```

The nil-assignments are the fix for issue #10884. Without them, a
`resetSeriesWithMMappedChunks` already queued in the same processor's FIFO
would see the old (non-nil) `mmappedChunks` and subtract them again.

### 8.3 Processor FIFO determinism

Each `walSubsetProcessor` has a buffered input channel of 300 items
(`head_wal.go:600`). The main decode loop runs ahead of the worker goroutines.
With only a few records per series, all items for a given shard land in the buffer
before the worker processes any of them. This makes the ordering deterministic and
is key to reproducing WAL replay bugs.

### 8.4 multiRef map

The `multiRef` map (`map[walRef]inMemoryRef`) handles the case where the same
labels appear under two different series refs in the WAL. This happens when:

1. Series with ref=1 is created.
2. Series is garbage-collected / truncated.
3. The same labels are re-used, creating ref=2.
4. Both records appear in the same WAL segment or checkpoint.

When replaying, `getOrCreateWithOptionalID(ref=2, labels)` finds an existing
`memSeries` still in memory (from step 1) and records `multiRef[2] = 1`.
Subsequent samples/tombstones with ref=2 are rerouted to ref=1's shard.

---

## 9. Stale series and truncation

### 9.1 What is a stale NaN?

Prometheus uses the special float64 value `0x7ff0000000000002` (`value.StaleNaN`)
as a sentinel. When a scrape target disappears, the scrape loop appends a stale
NaN for each series. This tells the query engine to stop interpolating beyond that
point.

### 9.2 gcStaleSeries

`head.gcStaleSeries()` (called during WAL truncation) finds all series whose
last sample is a stale NaN with timestamp ≤ the truncation horizon. For each such
series it:

1. Removes it from `stripeSeries` and `postings`.
2. Decrements the series count.
3. Subtracts its chunks from the gauge.

`truncateStaleSeries` (`head.go:1216`) additionally **writes a full-range
tombstone to the WAL**. This is the record that triggers `deleteSeriesByID` on
the next replay.

### 9.3 Why write a tombstone?

Without the WAL tombstone, a restart would replay the series' records and
reconstruct the series in memory, even though it was already truncated. The
tombstone tells the replayer "this ref should be deleted even if you see a newer
series record for the same labels."

---

## 10. Compaction: Head → Block

The background compactor (`db.go`) runs periodically and calls
`db.compactHead()` when the head block's oldest data is old enough to be frozen.

Compaction:
1. Reads all series from the Head (via a `headChunkReader`).
2. Iterates mmappedChunks and headChunks.
3. Writes them out as a new immutable Block directory.
4. Calls `head.truncateMemory(mint)` to remove the compacted range from memory.
5. Deletes old m-mapped chunk files that are no longer needed.

After compaction, `firstChunkID` advances for each series, and the front of
`mmappedChunks` is trimmed.

---

## 11. Key metrics and gauges

| Metric | Type | What it counts |
|--------|------|----------------|
| `prometheus_tsdb_head_chunks` | Gauge | `chunksCreated - chunksRemoved` |
| `prometheus_tsdb_head_series` | Gauge | Active series in head |
| `prometheus_tsdb_head_samples_appended_total` | Counter | Total samples written |
| `prometheus_tsdb_wal_writes_failed_total` | Counter | WAL write failures |
| `prometheus_tsdb_wal_truncations_total` | Counter | WAL checkpoints attempted |
| `prometheus_tsdb_compactions_total` | Counter | Head→Block compactions |

`prometheus_tsdb_head_chunks` is computed from two counters:
- `chunksCreated` — incremented every time a new chunk is cut
- `chunksRemoved` — incremented every time chunks are deleted or replaced

Both are updated atomically. The gauge `= chunksCreated - chunksRemoved`. If
removal happens more than once for the same chunk (double-subtraction bug), the
gauge goes negative.

---

## 12. Thread-safety summary

| Object | Protection mechanism |
|--------|---------------------|
| `memSeries` fields | Per-series `sync.Mutex` (series.Lock()) |
| `stripeSeries` map | Per-stripe `sync.RWMutex` |
| `Head.minTime/maxTime` | `atomic.Int64` |
| `Head.metrics.chunks*` | `atomic.Int64` inside prometheus counter/gauge |
| WAL writes | Internal mutex in `wlog.WL` |
| ChunkDiskMapper | Internal `sync.RWMutex` |
| WAL replay workers | FIFO channels (no shared mutable state between workers) |

The WAL replay workers intentionally touch different series (routed by
`ref % concurrency`) so they don't need to synchronise with each other.
However, the main decode goroutine and the workers share the `Head` struct, which
is safe because the main goroutine only _enqueues_ items, and the workers
only _dequeue_ and process them.

---

## Appendix: Key file index

| Concern | File | Lines |
|---------|------|-------|
| Top-level DB | `tsdb/db.go` | 288 |
| Head struct | `tsdb/head.go` | 68 |
| Head init/startup | `tsdb/head.go` | 675 |
| loadMmappedChunks | `tsdb/head.go` | 907 |
| memSeries struct | `tsdb/head.go` | 2400 |
| deleteSeriesByID | `tsdb/head.go` | 2160 |
| truncateStaleSeries | `tsdb/head.go` | 1216 |
| loadWAL | `tsdb/head_wal.go` | 78 |
| WAL decode loop | `tsdb/head_wal.go` | 250 |
| Tombstone dispatch | `tsdb/head_wal.go` | 312 |
| resetSeriesWithMMappedChunks | `tsdb/head_wal.go` | 514 |
| walSubsetProcessor | `tsdb/head_wal.go` | 585 |
| processWALSamples | `tsdb/head_wal.go` | 636 |
| WAL physical format | `tsdb/wlog/wlog.go` | 40–59, 182 |
| WAL record type constants | `tsdb/record/record.go` | 38 |
| ChunkDiskMapper | `tsdb/chunks/head_chunks.go` | 193 |
