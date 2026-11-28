# Index Disk Format

The following describes the format of the `index` file found in each block directory.
It is terminated by a table of contents which serves as an entry point into the index.

```
┌────────────────────────────┬─────────────────────┐
│ magic(0xBAAAD700) <4b>     │ version(1) <1 byte> │
├────────────────────────────┴─────────────────────┤
│ ┌──────────────────────────────────────────────┐ │
│ │                 Symbol Table                 │ │
│ ├──────────────────────────────────────────────┤ │
│ │                    Series                    │ │
│ ├──────────────────────────────────────────────┤ │
│ │                 Label Index 1                │ │
│ ├──────────────────────────────────────────────┤ │
│ │                      ...                     │ │
│ ├──────────────────────────────────────────────┤ │
│ │                 Label Index N                │ │
│ ├──────────────────────────────────────────────┤ │
│ │                   Postings 1                 │ │
│ ├──────────────────────────────────────────────┤ │
│ │                      ...                     │ │
│ ├──────────────────────────────────────────────┤ │
│ │                   Postings N                 │ │
│ ├──────────────────────────────────────────────┤ │
│ │               Label Offset Table             │ │
│ ├──────────────────────────────────────────────┤ │
│ │             Postings Offset Table            │ │
│ ├──────────────────────────────────────────────┤ │
│ │                      TOC                     │ │
│ └──────────────────────────────────────────────┘ │
└──────────────────────────────────────────────────┘
```

When the index is written, an arbitrary number of padding bytes may be added between the lined out main sections above. When sequentially scanning through the file, any zero bytes after a section's specified length must be skipped.

Most of the sections described below start with a `len` field. It always specifies the number of bytes just before the trailing CRC32 checksum. The checksum is always calculated over those `len` bytes.


### Symbol Table

The symbol table holds a sorted list of deduplicated strings that occur in label pairs of the stored series. They can be referenced from subsequent sections and significantly reduce the total index size.

The section contains a sequence of the string entries, each prefixed with the string's length in raw bytes. All strings are utf-8 encoded.
Strings are referenced by sequential indexing. The strings are sorted in lexicographically ascending order.

```
┌────────────────────┬─────────────────────┐
│ len <4b>           │ #symbols <4b>       │
├────────────────────┴─────────────────────┤
│ ┌──────────────────────┬───────────────┐ │
│ │ len(str_1) <uvarint> │ str_1 <bytes> │ │
│ ├──────────────────────┴───────────────┤ │
│ │                . . .                 │ │
│ ├──────────────────────┬───────────────┤ │
│ │ len(str_n) <uvarint> │ str_n <bytes> │ │
│ └──────────────────────┴───────────────┘ │
├──────────────────────────────────────────┤
│ CRC32 <4b>                               │
└──────────────────────────────────────────┘
```


### Series

The section contains a sequence of series that hold the label set of the series as well as its chunks within the block. The series are sorted lexicographically by their label sets.  
Each series section is aligned to 16 bytes. The ID for a series is the `offset/16`. This serves as the series' ID in all subsequent references. Thereby, a sorted list of series IDs implies a lexicographically sorted list of series label sets. 

```
┌───────────────────────────────────────┐
│ ┌───────────────────────────────────┐ │
│ │   series_1                        │ │
│ ├───────────────────────────────────┤ │
│ │                 . . .             │ │
│ ├───────────────────────────────────┤ │
│ │   series_n                        │ │
│ └───────────────────────────────────┘ │
└───────────────────────────────────────┘
```

Every series entry first holds its number of labels, followed by tuples of symbol table references that contain the label name and value. The label pairs are lexicographically sorted.  
After the labels, the number of indexed chunks is encoded, followed by a sequence of metadata entries containing the chunks minimum (`mint`) and maximum (`maxt`) timestamp and a reference to its position in the chunk file. The `mint` is the time of the first sample and `maxt` is the time of the last sample in the chunk. Holding the time range data in the index allows dropping chunks irrelevant to queried time ranges without accessing them directly.

Chunk references within single series must be increasing, and chunk references for `series_(N+1)` must be higher than chunk references for `series_N`.
This property guarantees that chunks that belong to the same series are grouped together in the segment files.
Furthermore chunk `mint` must be less or equal than `maxt`, and subsequent chunks within single series must have increasing `mint` and `maxt` and not overlap.

`mint` of the first chunk is stored, it's `maxt` is stored as a delta and the `mint` and `maxt` are encoded as deltas to the previous time for subsequent chunks. Similarly, the reference of the first chunk is stored and the next ref is stored as a delta to the previous one.

```
┌──────────────────────────────────────────────────────────────────────────┐
│ len <uvarint>                                                            │
├──────────────────────────────────────────────────────────────────────────┤
│ ┌──────────────────────────────────────────────────────────────────────┐ │
│ │                     labels count <uvarint64>                         │ │
│ ├──────────────────────────────────────────────────────────────────────┤ │
│ │              ┌────────────────────────────────────────────┐          │ │
│ │              │ ref(l_i.name) <uvarint32>                  │          │ │
│ │              ├────────────────────────────────────────────┤          │ │
│ │              │ ref(l_i.value) <uvarint32>                 │          │ │
│ │              └────────────────────────────────────────────┘          │ │
│ │                             ...                                      │ │
│ ├──────────────────────────────────────────────────────────────────────┤ │
│ │                     chunks count <uvarint64>                         │ │
│ ├──────────────────────────────────────────────────────────────────────┤ │
│ │              ┌────────────────────────────────────────────┐          │ │
│ │              │ c_0.mint <varint64>                        │          │ │
│ │              ├────────────────────────────────────────────┤          │ │
│ │              │ c_0.maxt - c_0.mint <uvarint64>            │          │ │
│ │              ├────────────────────────────────────────────┤          │ │
│ │              │ ref(c_0.data) <uvarint64>                  │          │ │
│ │              └────────────────────────────────────────────┘          │ │
│ │              ┌────────────────────────────────────────────┐          │ │
│ │              │ c_i.mint - c_i-1.maxt <uvarint64>          │          │ │
│ │              ├────────────────────────────────────────────┤          │ │
│ │              │ c_i.maxt - c_i.mint <uvarint64>            │          │ │
│ │              ├────────────────────────────────────────────┤          │ │
│ │              │ ref(c_i.data) - ref(c_i-1.data) <varint64> │          │ │
│ │              └────────────────────────────────────────────┘          │ │
│ │                             ...                                      │ │
│ └──────────────────────────────────────────────────────────────────────┘ │
├──────────────────────────────────────────────────────────────────────────┤
│ CRC32 <4b>                                                               │
└──────────────────────────────────────────────────────────────────────────┘
```



### Label Index

A label index section indexes the existing (combined) values for one or more label names.
The `#names` field determines the number of indexed label names, followed by the total number of entries in the `#entries` field. The body holds `#entries / #names` tuples of symbol table references, each tuple being of #names length. The value tuples are sorted in lexicographically increasing order. This is no longer used.

```
┌───────────────┬────────────────┬────────────────┐
│ len <4b>      │ #names <4b>    │ #entries <4b>  │
├───────────────┴────────────────┴────────────────┤
│ ┌─────────────────────────────────────────────┐ │
│ │ ref(value_0) <4b>                           │ │
│ ├─────────────────────────────────────────────┤ │
│ │ ...                                         │ │
│ ├─────────────────────────────────────────────┤ │
│ │ ref(value_n) <4b>                           │ │
│ └─────────────────────────────────────────────┘ │
│                      . . .                      │
├─────────────────────────────────────────────────┤
│ CRC32 <4b>                                      │
└─────────────────────────────────────────────────┘
```

For instance, a single label name with 4 different values will be encoded as:

```
┌────┬───┬───┬──────────────┬──────────────┬──────────────┬──────────────┬───────┐
│ 24 │ 1 │ 4 │ ref(value_0) | ref(value_1) | ref(value_2) | ref(value_3) | CRC32 |
└────┴───┴───┴──────────────┴──────────────┴──────────────┴──────────────┴───────┘
```

The sequence of label index sections is finalized by a [label offset table](#label-offset-table) containing label offset entries that points to the beginning of each label index section for a given label name.

### Postings

Postings sections store monotonically increasing lists of series references that contain a given label pair associated with the list.

```
┌────────────────────┬────────────────────┐
│ len <4b>           │ #entries <4b>      │
├────────────────────┴────────────────────┤
│ ┌─────────────────────────────────────┐ │
│ │ ref(series_1) <4b>                  │ │
│ ├─────────────────────────────────────┤ │
│ │ ...                                 │ │
│ ├─────────────────────────────────────┤ │
│ │ ref(series_n) <4b>                  │ │
│ └─────────────────────────────────────┘ │
├─────────────────────────────────────────┤
│ CRC32 <4b>                              │
└─────────────────────────────────────────┘
```

The sequence of postings sections is finalized by a [postings offset table](#postings-offset-table) containing postings offset entries that points to the beginning of each postings section for a given label pair.

### Label Offset Table

A label offset table stores a sequence of label offset entries.
Every label offset entry holds the label name and the offset to its values in the label index section.
They are used to track label index sections. This is no longer used.

```
┌─────────────────────┬──────────────────────┐
│ len <4b>            │ #entries <4b>        │
├─────────────────────┴──────────────────────┤
│ ┌────────────────────────────────────────┐ │
│ │  n = 1 <1b>                            │ │
│ ├──────────────────────┬─────────────────┤ │
│ │ len(name) <uvarint>  │ name <bytes>    │ │
│ ├──────────────────────┴─────────────────┤ │
│ │  offset <uvarint64>                    │ │
│ └────────────────────────────────────────┘ │
│                    . . .                   │
├────────────────────────────────────────────┤
│  CRC32 <4b>                                │
└────────────────────────────────────────────┘
```


### Postings Offset Table

A postings offset table stores a sequence of postings offset entries, sorted by label name and value.
Every postings offset entry holds the label name/value pair and the offset to its series list in the postings section.
They are used to track postings sections. They are partially read into memory when an index file is loaded.

```
┌─────────────────────┬──────────────────────┐
│ len <4b>            │ #entries <4b>        │
├─────────────────────┴──────────────────────┤
│ ┌────────────────────────────────────────┐ │
│ │  n = 2 <1b>                            │ │
│ ├──────────────────────┬─────────────────┤ │
│ │ len(name) <uvarint>  │ name <bytes>    │ │
│ ├──────────────────────┼─────────────────┤ │
│ │ len(value) <uvarint> │ value <bytes>   │ │
│ ├──────────────────────┴─────────────────┤ │
│ │  offset <uvarint64>                    │ │
│ └────────────────────────────────────────┘ │
│                    . . .                   │
├────────────────────────────────────────────┤
│  CRC32 <4b>                                │
└────────────────────────────────────────────┘
```


### TOC

The table of contents serves as an entry point to the entire index and points to various sections in the file.
If a reference is zero, it indicates the respective section does not exist and empty results should be returned upon lookup.

```
┌─────────────────────────────────────────┐
│ ref(symbols) <8b>                       │
├─────────────────────────────────────────┤
│ ref(series) <8b>                        │
├─────────────────────────────────────────┤
│ ref(label indices start) <8b>           │
├─────────────────────────────────────────┤
│ ref(label offset table) <8b>            │
├─────────────────────────────────────────┤
│ ref(postings start) <8b>                │
├─────────────────────────────────────────┤
│ ref(postings offset table) <8b>         │
├─────────────────────────────────────────┤
│ CRC32 <4b>                              │
└─────────────────────────────────────────┘
```

## Version 4

Version 4 retains the existing series encoding, 16-byte series alignment,
postings-list encoding, and six-offset TOC. V1, V2 and the V2-compatible V3
reader paths are unchanged. V4 writing is opt-in; existing writer constructors
continue to emit V2. See [the proposal](index-v4-proposal.md) for motivation and
rollout requirements.

All fixed-width integers below are unsigned and big-endian. CRCs use CRC32C
(Castagnoli). File offsets are absolute. Zero padding may separate top-level
sections, except that the symbol sample directory ends directly at `Series`;
pages inside the postings-offset table are contiguous.

V4 omits the legacy label indices and their offset table. Unlike the general
TOC rule above, V4 does not allow zero TOC offsets:
`5 ≤ Symbols ≤ Series ≤ Postings ≤ PostingsTable ≤ TOC start` (where `5` is
the magic-and-version header and `TOC start` is `file size − 52`), with
`LabelIndices == Postings` and `LabelIndicesTable == PostingsTable`.

Each series record lies entirely within `[Series, Postings)` and begins on a
16-byte boundary; its series reference is its start offset divided by 16. Any
bytes in `[Series, Postings)` outside series records (before the first record,
between records, or after the final record) are zero padding bytes.
Prometheus's writer aligns each record up to a 16-byte boundary with 0–15
zero bytes and adds no trailing padding before `Postings`.

When the index contains at least one series, the internal all-series postings
list `("", "")` contains exactly the references of all series records in
strictly increasing order. When the index contains zero series, the directory
may omit `("", "")` (zero groups) or store an empty all-series list.
Excluding `("", "")`, a label pair appears in the postings-offset table if
and only if at least one series carries that pair (unused pairs must not
appear), and its list contains exactly the references of those series in
strictly increasing order.

### V4 symbol table

```
payload length <8b>
symbol count   <4b>
symbols        <uvarint length + bytes, repeated symbol count times>
CRC32C         <4b>
sample-directory payload length <4b>
sampling interval              <4b, always 32>
sampled offset deltas          <uvarint, ceil(symbol count / 32) entries>
directory CRC32C               <4b>
```

The payload length includes the count and encoded symbols, and excludes the
length and CRC fields. CRC32C covers the payload. Symbol IDs remain 32-bit
ordinals into the strictly increasing symbol list. The length can exceed 4 GiB;
the count must fit a uint32.

The sample directory immediately follows the symbol payload checksum and ends at
the TOC series offset. Its length includes the sampling interval and encoded
offset deltas, excluding its length and CRC fields. The directory CRC32C covers
the interval and deltas. Offsets are relative to the start of the symbol section;
the first offset is 12, and subsequent deltas advance to every 32nd symbol.
An empty symbol table has an empty delta stream and still records the interval.

Writers record these offsets while adding symbols. Readers verify both checksums,
decode the sampled offsets and validate sampled symbols and the final group,
instead of decoding every symbol at open. The writer validates the ordering of
all symbols; readers decode unsampled symbols on demand. Symbol IDs and lookup
sampling remain unchanged. The full symbol-payload checksum still requires
reading all symbol bytes when opening a Prometheus index.

This revises the experimental V4 prototype: readers requiring the sample
directory reject earlier V4 files without it. Earlier V4 prototype readers can
ignore the appended directory and read newly written files. V1, V2 and V3 are
unchanged.

### V4 postings-offset table

The TOC postings-table offset points to a 28-byte header:

```
magic              <8b: "PPOT0002">
directory offset   <8b>
directory length   <8b>
header CRC32C      <4b>
```

The header CRC covers its preceding 24 bytes. The directory length includes
its own trailing CRC. Between the header and directory are the value pages,
in label-name and then label-value order. There is no whole-table uint32 length.

Each page contains:

```
entry count             <4b>
value bytes length      <4b>
minimum postings offset <8b>
delta width             <1b: 1, 2, 4 or 8>
reserved                <3b: zero>
value starts            <(entry count + 1) * 4b>
postings offset deltas  <entry count * delta width>
contiguous value bytes  <value bytes length>
page CRC32C             <4b>
```

The page CRC covers all preceding page bytes. The first value start is zero;
starts are nondecreasing and the last equals the value byte length. Empty
values are valid. Values must be strictly increasing. Each postings offset is
the minimum plus the corresponding delta, without overflow, and must fall in
the postings section. Page size must fit a uint32. Writers target 64 KiB with
at most 32 entries; readers accept up to 128 entries for compatibility with
earlier experimental writers. An oversized single value gets a dedicated page.

The directory is:

```
label-group count <4b>
for each label group:
    name          <uvarint length + bytes>
    common prefix <uvarint length + bytes>
    page count    <4b>
    for each page:
        offset       <8b>
        size         <4b, including page CRC>
        entry count  <4b>
        first postings offset <8b>
        maximum key  <uvarint length + bytes>
directory CRC32C  <4b>
```

Directory CRC32C covers everything preceding it within the directory. Label
names and page maximum keys are strictly increasing. The maximum key is the
page's last value with the group's common prefix removed. The prefix is at most
64 KiB. For a single-page group, prefix and maximum key are empty and lookup
searches the page directly. Groups contain at least one page; the directory may
contain zero groups. Total entries must fit a uint32. The internal all-series
entry uses the empty label name and value, as in V2.

The first postings offset is the absolute start of the first postings list in
that page, including its length field. Postings offsets are strictly increasing
in directory and value order. The next page's first postings offset, including
across label groups, is the exclusive upper bound for the current page's lists.
For the final page, `PostingsTable` supplies that bound.
The last list ends after its declared payload and CRC. Any number of zero padding
bytes may follow it before `PostingsTable`. These spans include list framing and
padding. They allow conservative postings-byte estimates without loading value
pages, and avoid loading a neighboring page to find the end of a boundary entry.
They do not describe matcher selectivity or the bytes of the corresponding series.

This experimental layout uses `PPOT0002`; readers reject the earlier
`PPOT0001` layout rather than interpreting its descriptors as this format.

Readers validate directory bounds, ordering and page spans at open. Page CRC,
value boundaries, ordering, routing fences and postings offsets are validated
on first access. Returned label-value strings are valid only while the backing
index remains open.

V4 postings encode each series reference as the absolute start of its record
divided by 16, in a uint32. The last representable start is therefore
`16 × (2³² − 1)` bytes (64 GiB − 16 bytes). A series starting there may
extend across 64 GiB, and the postings sections and TOC may follow it.
This bound applies to series starts. There is no 64 GiB total file-size
limit in V4.

`ReadPostingsOffsetTable` recognizes V4 from a full index header. Consumers of
extracted tables must use `ReadPostingsOffsetTableWithVersion` and provide a
byte slice preserving the absolute file offsets. For V4, its callback's
`labelOffset` is the location of the entry's value-start field relative to the
postings-table start. It is not a V2 variable-length entry offset.
