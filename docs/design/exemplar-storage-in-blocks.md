# Design proposal: Persist exemplars in TSDB blocks

Status: proposal for maintainer discussion  
Related issue: https://github.com/prometheus/prometheus/issues/11964

## Problem statement

The OpenMetrics backfill command writes samples into TSDB blocks, but exemplars from the input are not available through the exemplar query API after the block is created.

This is not only a missing call in the backfill loop. The current TSDB has no block-level exemplar representation:

- The OpenMetrics parser already exposes exemplars through its Exemplar method.
- AppenderV2 accepts exemplars in AppendV2Options.Exemplars.
- The TSDB head stores exemplars in CircularExemplarStorage, a bounded in-memory circular buffer.
- BlockWriter.Flush delegates to the compactor, which writes samples and their indexes/chunks, not exemplars.
- DB.ExemplarQuerier currently returns a querier over the head exemplar store only.
- Head garbage collection explicitly documents that exemplars are not persisted in blocks and that exemplar recovery after restart is not guaranteed.

Relevant implementation paths:

- model/textparse/openmetricsparse.go: OpenMetricsParser.Exemplar
- model/textparse/openmetrics2parse.go: openMetrics2Parser.Exemplar
- storage/interface_append.go: AppendV2Options.Exemplars
- tsdb/exemplar.go: CircularExemplarStorage
- tsdb/blockwriter.go: BlockWriter.Flush
- tsdb/compact.go: LeveledCompactor
- tsdb/db.go: DB.ExemplarQuerier
- cmd/promtool/backfill.go: createBlocks

A backfill-only change that extracts exemplars and passes them to AppendV2Options.Exemplars would exercise the existing ingestion API, but it would not make the exemplars queryable from the flushed block. The storage and query path must be designed together.

## Goals

- Persist accepted exemplars with the TSDB block whose time range contains them.
- Make exemplars queryable after reopening a database containing only persisted blocks.
- Preserve existing exemplar selector semantics: series label matchers, time bounds, and grouping by series labels.
- Preserve exemplars through block compaction and tombstone cleanup.
- Keep old blocks readable without migration.
- Allow promtool OpenMetrics backfill to write the same exemplar data that a live scrape can ingest.
- Bound memory and query work for large blocks.

## Non-goals

- Replacing the head's bounded circular exemplar buffer.
- Changing OpenMetrics parsing or exemplar label validation rules.
- Guaranteeing recovery of exemplars that were already evicted from the head buffer before a block is created.
- Introducing a remote trace store or changing the exemplar API response format.
- Defining a general-purpose audit log for every exemplar ever observed.

## Proposed architecture

### Block-owned exemplar data

Add an optional exemplar data file to each TSDB block. The file belongs to the block directory and follows the same temporary-directory, atomic-finalization, deletion, and compaction lifecycle as the index and chunk files.

The first implementation should keep the on-disk encoding behind a small internal reader/writer interface. It should not expose file-format details to the storage API.

Each record needs:

- A block-local series identifier that resolves to the series labels in the block index.
- Exemplar timestamp in milliseconds.
- Exemplar value.
- Exemplar label set.

Records should be ordered by series identifier and timestamp. The format should support bounded sequential reads and seeking to a series range. A compact offset table can map series identifiers to record ranges; the exact encoding and compression should be selected after measuring representative blocks.

The file needs a magic header and explicit format version. Readers must validate record lengths, label counts, and offsets before allocating memory. Truncated files, unsupported versions, and invalid offsets must return errors rather than panic or allocate from untrusted lengths.

Blocks without the exemplar file represent an empty exemplar set and remain valid.

### Block reader API

Avoid adding a mandatory method to BlockReader if doing so would break downstream implementations. Introduce an optional block-exemplar reader interface, or an equivalent internal capability, that exposes exemplar selection by time range and series matchers.

The block reader should use the existing block index to resolve series selectors. It should not load every exemplar in a block into memory for each query.

### Head and block query merging

DB.ExemplarQuerier must merge results from:

1. The current head exemplar store.
2. Every block overlapping the requested time range that implements the optional exemplar reader.

The merged result must preserve the existing storage.ExemplarQuerier.Select contract:

- A matcher slice is an intersection.
- Multiple matcher slices are a union.
- Results are grouped by series labels.
- Time bounds are applied consistently to head and block data.

Define deterministic ordering and duplicate handling before implementation. In particular, compaction must not cause the same exemplar to be returned from both a source block and its replacement after a block reload.

### Ingestion and promtool backfill

The OpenMetrics parsers already expose exemplar records. The backfill loop should collect the exemplars belonging to the current sample and pass them through AppendV2Options.Exemplars when appending that sample.

For OpenMetrics 1.0, the parser exposes at most one exemplar per sample. The OpenMetrics 2 parser can expose multiple exemplars, so the implementation must consume all available exemplars before advancing to the next parsed entry.

The existing AppenderV2 contract requires the exemplar slice to be sorted by exemplar timestamp and treats the slice as unsafe for reuse. The backfill implementation must respect both requirements.

This ingestion change is only complete when the block writer and compactor persist the head's accepted exemplars into the resulting block. Do not treat a successful Append or Commit as proof that exemplars have been written to the block.

If exemplar appends can partially fail while the sample succeeds, promtool must report those failures. A command must not report a successful backfill while silently dropping rejected exemplars.

### Compaction and tombstone cleanup

Compaction must read exemplar records from every source block, select records within the output block's time range, remap their series identifiers to the output index, and write them to the output exemplar file.

The compactor must define whether identical exemplars are deduplicated. If deduplicated, equality should include series labels, timestamp, value, and exemplar labels. Ordering must be deterministic.

Tombstone cleanup must apply the same series and time-range deletion semantics to exemplars as to samples. If a series or time range is removed from a block, the matching exemplar records must not remain queryable.

The output block should not be committed until the exemplar file has been fully written and validated. Reuse the existing block temporary-directory and atomic rename behavior so a partial exemplar file cannot make a block appear complete.

### Retention and deletion

Exemplars should initially follow the retention period and block deletion lifecycle of the samples in their block. A separate exemplar retention policy would complicate block selection, deletion, and query semantics and should be considered only with a concrete use case.

Deleting a block removes its exemplar file as part of the normal block-directory deletion. Database deletion requests must also filter exemplars by the same time range and series matchers.

## Compatibility

- Existing blocks without an exemplar file continue to open and return no block exemplars.
- New readers support both existing blocks and blocks containing the optional exemplar file.
- New writers should not change the meaning of existing index or chunk files.
- Older Prometheus versions are not expected to read new exemplar-bearing blocks unless maintainers explicitly require forward compatibility.
- No migration is required for existing blocks.

The block format versioning policy and compatibility boundary need maintainer agreement before the file format is finalized.

## Testing plan

### File format

- Round-trip records with multiple series, timestamps, values, and exemplar label sets.
- Empty exemplar files and blocks where the file is absent.
- Truncated headers, truncated records, invalid offsets, invalid label encodings, and unsupported versions.
- Large record counts and bounded-memory reads.

### Ingestion and block writing

- OpenMetrics 1.0 input with one exemplar attached to a sample.
- OpenMetrics 2 input with multiple exemplars attached to a sample.
- Appender partial exemplar errors.
- Backfill across multiple block time ranges.
- Flush/reopen/query verifies the exemplar is present after the writer has closed.

### Query behavior

- Query head-only exemplars.
- Query block-only exemplars after restart.
- Query a range spanning head and multiple blocks.
- Matchers as intersections and unions.
- Time bounds at block boundaries.
- Duplicate handling across compaction and reload.
- Query cancellation and limits while scanning.

### Compaction and deletion

- Compact multiple source blocks containing exemplars.
- Verify series identifier remapping.
- Verify deterministic order and duplicate policy.
- Apply tombstones to a series and a partial time range.
- Verify source block deletion does not lose exemplars from the committed output block.

### End-to-end

Run promtool against an OpenMetrics fixture containing exemplars, open the resulting TSDB, and verify query_exemplars returns the expected series labels and exemplar values after the database is reopened.

## Decisions needed

1. Should the exemplar file be an optional block component, or should exemplar data be incorporated into an existing block structure?
2. What series identifier should the file use: index reference, label hash plus collision resolution, or another stable block-local key?
3. Should exemplar timestamps outside the sample's block time range be rejected, assigned to another block, or handled by a documented boundary rule?
4. What exact duplicate policy should apply during ingestion and compaction?
5. Should exemplars accepted by the head be copied to a block during normal head compaction, and what happens to exemplars evicted from the head buffer before compaction?
6. Is backward compatibility with older Prometheus binaries required for blocks written by the new format?
7. Should the first implementation include both block persistence and query support, with promtool backfill enabled only after both are available?

## Suggested implementation sequence

1. Agree on block ownership, series references, duplicate semantics, and compatibility.
2. Add the block exemplar reader/writer and file-format tests.
3. Persist exemplars from the head during block creation and compaction.
4. Merge block and head exemplars in DB.ExemplarQuerier; add query, tombstone, and retention tests.
5. Update promtool backfill to extract parser exemplars and pass them to AppenderV2.
6. Add end-to-end backfill, reopen, and query coverage.

The implementation should not start by adding only an AppendV2Options.Exemplars argument in promtool: without block persistence and block querying, that change does not satisfy the issue.
