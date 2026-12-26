# Design proposal: Persist exemplars in TSDB blocks

Status: initial proposal for discussion  
Related issue: https://github.com/prometheus/prometheus/issues/11964

## Problem

The OpenMetrics backfill path parses exemplar records, but the resulting TSDB blocks do not persist them. The head exemplar store is a bounded in-memory circular buffer and is not part of the persisted block representation. As a result, exemplars supplied to `promtool tsdb create-blocks-from openmetrics` are not available after the generated blocks are loaded.

The immediate use case is reproducible offline backfill and validation of metrics together with their trace exemplars. The broader requirement is to make exemplars queryable for the lifetime of the samples in a persisted block.

## Goals

- Persist exemplars associated with a series and timestamp in a TSDB block.
- Preserve the existing exemplar query semantics and label-based series selection.
- Make block creation from OpenMetrics retain exemplars.
- Preserve compatibility with existing blocks that contain no exemplar data.
- Ensure compaction, block deletion, and retention handle exemplar data with the parent block.

## Non-goals for an initial implementation

- Changing scrape-time exemplar ingestion or the head circular-buffer retention policy.
- Introducing a new remote-write protocol or changing exemplar labels.
- Guaranteeing an exact historical exemplar audit trail beyond the data accepted by the TSDB.
- Designing a general-purpose trace store or cross-block global exemplar index.

## Proposed block representation

Add an optional, versioned exemplar data file to each block. The file is owned by the block directory and is removed, copied, and compacted with the rest of that block's files. Existing blocks without the file remain valid and are interpreted as containing no persisted exemplars.

Each stored record needs:

- A block-local series reference (resolved through the block index).
- The exemplar timestamp.
- The exemplar value.
- The exemplar label set.

The file should be independently readable without loading all exemplars into memory. A first implementation can use a sequential, bounded-record encoding grouped by series reference and ordered by timestamp, with an offset table that lets a query seek to the records for selected series. The exact encoding and compression should be selected after measuring representative block sizes and query costs; reusing existing chunk encodings should not be assumed to fit exemplar records.

The file format needs an explicit version/magic header and strict bounds checking. Readers must reject malformed lengths, invalid label encodings, and unsupported versions rather than allocating based on untrusted sizes.

## Write path

The block writer should accept exemplar records alongside series data. It should validate that each exemplar references a series in the block, preserve the accepted timestamp/value/label tuple, and write records in deterministic series-reference/timestamp order.

For `promtool tsdb create-blocks-from openmetrics`, the parser's exemplar records should be passed to the block writer instead of being discarded. The backfill command should report exemplar write errors with the same care as sample write errors and must not leave a block that appears successful after a partial exemplar write.

The head-to-block compaction path should also include exemplars that fall within the block's time range. This needs an explicit decision about which head exemplars are eligible, since the head circular buffer may have evicted older records before compaction.

## Read and query path

Expose an optional exemplar reader from the block reader. The TSDB exemplar query path should:

1. Resolve the requested label matchers to series references using the existing block index.
2. Read exemplar records only for those references and the requested time interval.
3. Merge results across blocks and the head store.
4. Preserve the existing response ordering and result limits.

Blocks without an exemplar file return an empty result. Query cancellation and limits must be applied while scanning, not only after materializing every matching exemplar.

## Compaction and lifecycle

Compaction must merge exemplar records from all source blocks into the output block, applying the same time-range and retention boundaries as the samples. Duplicate handling and ordering must be deterministic. Once the output block is committed, source-block deletion removes their exemplar files as part of normal directory cleanup.

A crash during block creation must not make a block with a partially written exemplar file appear complete. The existing temporary-file and atomic block-finalization pattern should be reused.

## Compatibility and migration

- Existing block directories without the optional file continue to open.
- New readers can read both old blocks and blocks with the new exemplar file.
- Older Prometheus versions are not expected to read blocks written with persisted exemplars unless the format is explicitly designed for forward compatibility. This compatibility boundary needs to be documented before implementation.
- No migration is required for existing blocks; they simply have no persisted exemplars.

## Testing plan

- Round-trip tests for exemplar timestamp, value, labels, and series association.
- Empty and absent-file compatibility tests.
- Malformed/truncated file and unsupported-version tests.
- Block writer failure and crash-safe finalization tests.
- Compaction tests covering multiple source blocks, ordering, duplicates, and time boundaries.
- Query tests combining head and block exemplars, selectors, time ranges, cancellation, and result limits.
- An end-to-end `promtool` test that creates a block from OpenMetrics containing exemplars, opens it, and verifies that `query_exemplars` returns them.

## Decisions needed before implementation

1. Should persisted exemplars be retained for the full sample-block retention period, or should they have an independent cap/retention policy?
2. Is a separate exemplar file with a series-reference offset index acceptable, or is there a preferred block-format design?
3. What backward/forward compatibility guarantee is required for mixed-version Prometheus deployments?
4. Should head exemplars be persisted during compaction, and if so, what policy should govern exemplars already evicted from the circular buffer?
5. Is the first deliverable limited to OpenMetrics backfill, or should block persistence and query support land together?

This proposal deliberately leaves the on-disk encoding and compatibility versioning open until maintainers agree on the desired retention and compatibility contract.
