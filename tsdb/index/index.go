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

package index

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"unsafe"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/tsdb/fileutil"
)

const (
	// MagicIndex 4 bytes at the head of an index file.
	MagicIndex = 0xBAAAD700
	// HeaderLen represents number of bytes reserved of index for header.
	HeaderLen = 5

	// FormatV1 represents version 1 of index.
	FormatV1 = 1
	// FormatV2 represents version 2 of index.
	FormatV2 = 2
	// FormatV3 represents version 3 of index.
	FormatV3 = 3
	// FormatV4 represents version 4, with paged postings offsets, 64-bit symbol framing, and persisted symbol samples.
	FormatV4 = 4

	indexFilename = "index"

	seriesByteAlign = 16

	// checkContextEveryNIterations is used in some tight loops to check if the context is done.
	checkContextEveryNIterations = 128
)

type indexWriterSeries struct {
	labels labels.Labels
	chunks []chunks.Meta // series file offset of chunks
}

type indexWriterSeriesSlice []*indexWriterSeries

func (s indexWriterSeriesSlice) Len() int      { return len(s) }
func (s indexWriterSeriesSlice) Swap(i, j int) { s[i], s[j] = s[j], s[i] }

func (s indexWriterSeriesSlice) Less(i, j int) bool {
	return labels.Compare(s[i].labels, s[j].labels) < 0
}

type indexWriterState uint8

const (
	writerStateOpen indexWriterState = iota
	writerStateCommitted
	writerStateAborted
)

type indexWriterStage uint8

const (
	idxStageNone indexWriterStage = iota
	idxStageSymbols
	idxStageSeries
	idxStageDone
)

func (s indexWriterStage) String() string {
	switch s {
	case idxStageNone:
		return "none"
	case idxStageSymbols:
		return "symbols"
	case idxStageSeries:
		return "series"
	case idxStageDone:
		return "done"
	}
	return "<unknown>"
}

// ErrPostingsOffsetTableTooLarge is returned when the postings offset table length
// would exceed 4 bytes (table would exceed the 4GB limit).
var ErrPostingsOffsetTableTooLarge = errors.New("length size exceeds 4 bytes")

// ErrIndexExceeds64GiB is returned when a V2 index file would exceed the 64GiB
// limit or when a V4 series record starts past the 64GiB - 16 byte addressable
// series-reference limit.
var ErrIndexExceeds64GiB = errors.New("exceeding max size of 64GiB")

// ErrSymbolTableTooLarge is returned when the symbol table size exceeds 4 bytes (4GiB limit).
var ErrSymbolTableTooLarge = fmt.Errorf("symbol table size exceeds %d bytes", uint32(math.MaxUint32))

// The table gets initialized with sync.Once but may still cause a race
// with any other use of the crc32 package anywhere. Thus we initialize it
// before.
var castagnoliTable *crc32.Table

func init() {
	castagnoliTable = crc32.MakeTable(crc32.Castagnoli)
}

// newCRC32 initializes a CRC32 hash with a preconfigured polynomial, so the
// polynomial may be easily changed in one location at a later time, if necessary.
func newCRC32() hash.Hash32 {
	return crc32.New(castagnoliTable)
}

type PostingsEncoder func(*encoding.Encbuf, []uint32) error

type PostingsDecoder func(encoding.Decbuf) (int, Postings, error)

// Writer implements the IndexWriter interface for the standard
// serialization format.
type Writer struct {
	ctx context.Context

	// For the main index file.
	f *FileWriter

	// Temporary file for postings.
	fP *FileWriter
	// Temporary file for posting offsets table.
	fPO   *FileWriter
	cntPO uint64

	toc           TOC
	stage         indexWriterStage
	state         indexWriterState
	postingsStart uint64 // Due to padding, can differ from TOC entry.

	// Reusable memory.
	buf1 encoding.Encbuf
	buf2 encoding.Encbuf

	numSymbols  int
	symbols     *Symbols
	symbolFile  *fileutil.MmapFile
	lastSymbol  string
	symbolCache map[string]uint32 // From symbol to index in table.

	symbolDirectory  encoding.Encbuf
	lastSymbolOffset uint64

	labelNames map[string]uint64 // Label names, and their usage.

	// Hold last series to validate that clients insert new series in order.
	lastSeries    labels.Labels
	lastSeriesRef storage.SeriesRef

	// Hold last added chunk reference to make sure that chunks are ordered properly.
	lastChunkRef chunks.ChunkRef

	crc32 hash.Hash

	// Version is the index format version written by this Writer.
	// It must not be modified after the Writer is created.
	Version int

	postingsEncoder   PostingsEncoder
	postingsPageLimit int
}

// TOC represents the index Table Of Contents that states where each section of the index starts.
type TOC struct {
	Symbols           uint64
	Series            uint64
	LabelIndices      uint64
	LabelIndicesTable uint64
	Postings          uint64
	PostingsTable     uint64
}

// NewTOCFromByteSlice returns a parsed TOC from the given index byte slice.
func NewTOCFromByteSlice(bs ByteSlice) (*TOC, error) {
	if bs.Len() < indexTOCLen {
		return nil, encoding.ErrInvalidSize
	}
	b := bs.Range(bs.Len()-indexTOCLen, bs.Len())

	expCRC := binary.BigEndian.Uint32(b[len(b)-4:])
	d := encoding.Decbuf{B: b[:len(b)-4]}

	if d.Crc32(castagnoliTable) != expCRC {
		return nil, fmt.Errorf("read TOC: %w", encoding.ErrInvalidChecksum)
	}

	toc := &TOC{
		Symbols:           d.Be64(),
		Series:            d.Be64(),
		LabelIndices:      d.Be64(),
		LabelIndicesTable: d.Be64(),
		Postings:          d.Be64(),
		PostingsTable:     d.Be64(),
	}
	return toc, d.Err()
}

// NewWriterWithEncoder returns a new Writer to the given filename. It
// serializes data in format version 2. It uses the given encoder to encode each
// postings list.
func NewWriterWithEncoder(ctx context.Context, fn string, encoder PostingsEncoder) (*Writer, error) {
	return NewWriterWithOptions(ctx, fn, WriterOptions{PostingsEncoder: encoder})
}

// WriterOptions configures the index serialization format and postings encoder.
type WriterOptions struct {
	// FormatVersion selects V2 or V4. Zero selects V2 for backward compatibility.
	FormatVersion int
	// PostingsEncoder defaults to EncodePostingsRaw when nil.
	PostingsEncoder PostingsEncoder
}

// NewWriterWithOptions creates an index writer with an explicitly selected format.
// V4 output requires V4-capable readers; existing constructors keep writing V2.
func NewWriterWithOptions(ctx context.Context, fn string, opts WriterOptions) (*Writer, error) {
	version := opts.FormatVersion
	if version == 0 {
		version = FormatV2
	}
	if version != FormatV2 && version != FormatV4 {
		return nil, fmt.Errorf("unsupported index write version %d", version)
	}
	encoder := opts.PostingsEncoder
	if encoder == nil {
		encoder = EncodePostingsRaw
	}
	dir := filepath.Dir(fn)

	df, err := fileutil.OpenDir(dir)
	if err != nil {
		return nil, err
	}
	defer df.Close() // Close for platform windows.

	if err := os.RemoveAll(fn); err != nil {
		return nil, fmt.Errorf("remove any existing index at path: %w", err)
	}

	// Main index file we are building.
	f, err := newFileWriter(fn, version)
	if err != nil {
		return nil, err
	}
	// Temporary file for postings.
	fP, err := newFileWriter(fn+"_tmp_p", version)
	if err != nil {
		return nil, errors.Join(err, closeAndRemoveFileWriters(f))
	}
	// Temporary file for posting offset table.
	fPO, err := newFileWriter(fn+"_tmp_po", version)
	if err != nil {
		return nil, errors.Join(err, closeAndRemoveFileWriters(f, fP))
	}
	if err := df.Sync(); err != nil {
		return nil, errors.Join(fmt.Errorf("sync dir: %w", err), closeAndRemoveFileWriters(f, fP, fPO))
	}

	iw := &Writer{
		ctx:     ctx,
		Version: version,
		f:       f,
		fP:      fP,
		fPO:     fPO,
		stage:   idxStageNone,

		// Reusable memory.
		buf1: encoding.Encbuf{B: make([]byte, 0, 1<<22)},
		buf2: encoding.Encbuf{B: make([]byte, 0, 1<<22)},

		symbolCache:       make(map[string]uint32, 1<<16),
		labelNames:        make(map[string]uint64, 1<<8),
		crc32:             newCRC32(),
		postingsEncoder:   encoder,
		postingsPageLimit: defaultPostingsPageLimit,
	}
	if err := iw.writeMeta(); err != nil {
		return nil, errors.Join(err, iw.Abort())
	}
	return iw, nil
}

// NewWriter creates a new index writer using the default encoder. See
// NewWriterWithEncoder.
func NewWriter(ctx context.Context, fn string) (*Writer, error) {
	return NewWriterWithEncoder(ctx, fn, EncodePostingsRaw)
}

func (w *Writer) write(bufs ...[]byte) error {
	return w.f.Write(bufs...)
}

func (w *Writer) writeAt(buf []byte, pos uint64) error {
	return w.f.WriteAt(buf, pos)
}

func (w *Writer) addPadding(size int) error {
	return w.f.AddPadding(size)
}

type FileWriter struct {
	f          *os.File
	fbuf       *bufio.Writer
	pos        uint64
	name       string
	allowLarge bool // V4 bounds series starts independently of the final file size.
}

func NewFileWriter(name string) (*FileWriter, error) {
	return newFileWriter(name, FormatV2)
}

func newFileWriter(name string, version int) (*FileWriter, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, err
	}
	return &FileWriter{
		f:          f,
		fbuf:       bufio.NewWriterSize(f, 1<<22),
		pos:        0,
		name:       name,
		allowLarge: version == FormatV4,
	}, nil
}

func (fw *FileWriter) Pos() uint64 {
	return fw.pos
}

func (fw *FileWriter) Write(bufs ...[]byte) error {
	if fw.f == nil {
		return os.ErrClosed
	}
	var total uint64
	for _, b := range bufs {
		n := uint64(len(b))
		if n > math.MaxUint64-total {
			return fw.sizeLimitError()
		}
		total += n
	}
	if err := fw.checkAdd(total); err != nil {
		return err
	}
	for _, b := range bufs {
		n, err := fw.fbuf.Write(b)
		fw.pos += uint64(n)
		if err != nil {
			return err
		}
	}
	return nil
}

func (fw *FileWriter) maxSize() uint64 {
	if fw.allowLarge {
		return math.MaxInt
	}
	return seriesByteAlign * math.MaxUint32
}

func (fw *FileWriter) sizeLimitError() error {
	if fw.allowLarge {
		return fmt.Errorf("%q exceeds addressable index size", fw.name)
	}
	return fmt.Errorf("%q %w", fw.name, ErrIndexExceeds64GiB)
}

func (fw *FileWriter) checkAdd(n uint64) error {
	limit := fw.maxSize()
	if fw.pos > limit || n > limit-fw.pos {
		return fw.sizeLimitError()
	}
	return nil
}

func (fw *FileWriter) Flush() error {
	if fw.f == nil {
		return os.ErrClosed
	}
	return fw.fbuf.Flush()
}

func (fw *FileWriter) WriteAt(buf []byte, pos uint64) error {
	if err := fw.Flush(); err != nil {
		return err
	}
	_, err := fw.f.WriteAt(buf, int64(pos))
	return err
}

// AddPadding adds zero byte padding until the file size is a multiple size.
func (fw *FileWriter) AddPadding(size int) error {
	if fw.f == nil {
		return os.ErrClosed
	}
	p := fw.pos % uint64(size)
	if p == 0 {
		return nil
	}
	p = uint64(size) - p

	if err := fw.Write(make([]byte, p)); err != nil {
		return fmt.Errorf("add padding: %w", err)
	}
	return nil
}

func (fw *FileWriter) Close() error {
	if fw.f == nil {
		return nil
	}
	flushErr := fw.Flush()
	var syncErr error
	if flushErr == nil {
		syncErr = fw.f.Sync()
	}
	closeErr := fw.f.Close()
	fw.f = nil
	return errors.Join(flushErr, syncErr, closeErr)
}

func (fw *FileWriter) closeNoSync() error {
	if fw.f == nil {
		return nil
	}
	err := fw.f.Close()
	fw.f = nil
	return err
}

func closeAndRemoveFileWriters(files ...*FileWriter) error {
	var errs []error
	// Close all handles before removing files (required on Windows).
	for _, fw := range files {
		if fw == nil {
			continue
		}
		errs = append(errs, fw.closeNoSync())
	}
	for _, fw := range files {
		if fw == nil {
			continue
		}
		if err := fw.Remove(); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (fw *FileWriter) Remove() error {
	return os.Remove(fw.name)
}

// ensureStage handles transitions between write stages and ensures that IndexWriter
// methods are called in an order valid for the implementation.
func (w *Writer) ensureStage(s indexWriterStage) error {
	switch w.state {
	case writerStateAborted:
		return errors.New("index writer aborted")
	case writerStateCommitted:
		return errors.New("index writer closed")
	}

	select {
	case <-w.ctx.Done():
		return w.ctx.Err()
	default:
	}

	if w.stage == s {
		return nil
	}
	if w.stage < s-1 {
		// A stage has been skipped.
		if err := w.ensureStage(s - 1); err != nil {
			return err
		}
	}
	if w.stage > s {
		return fmt.Errorf("invalid stage %q, currently at %q", s, w.stage)
	}

	// Mark start of sections in table of contents.
	switch s {
	case idxStageSymbols:
		w.toc.Symbols = w.f.pos
		if err := w.startSymbols(); err != nil {
			return err
		}
	case idxStageSeries:
		if err := w.finishSymbols(); err != nil {
			return err
		}
		w.toc.Series = w.f.pos

	case idxStageDone:
		w.toc.LabelIndices = w.f.pos
		// LabelIndices generation depends on the posting offset
		// table produced at this stage.
		if err := w.writePostingsToTmpFiles(); err != nil {
			return err
		}

		w.toc.Postings = w.f.pos
		if err := w.writePostings(); err != nil {
			return err
		}

		w.toc.LabelIndicesTable = w.f.pos

		w.toc.PostingsTable = w.f.pos
		if err := w.writePostingsOffsetTable(); err != nil {
			return err
		}
		if err := w.writeTOC(); err != nil {
			return err
		}
	}

	w.stage = s
	return nil
}

func (w *Writer) writeMeta() error {
	w.buf1.Reset()
	w.buf1.PutBE32(MagicIndex)
	w.buf1.PutByte(byte(w.Version))

	return w.write(w.buf1.Get())
}

// alignSeriesOffset rounds pos up to the next seriesByteAlign-byte boundary.
func alignSeriesOffset(pos uint64) uint64 {
	if rem := pos % seriesByteAlign; rem != 0 {
		return pos + (seriesByteAlign - rem)
	}
	return pos
}

// seriesRefForOffset converts an absolute, aligned series start into a postings reference.
func seriesRefForOffset(start uint64) (uint32, error) {
	if start%seriesByteAlign != 0 {
		return 0, fmt.Errorf("series not %d-byte aligned at %d", seriesByteAlign, start)
	}
	if start/seriesByteAlign > math.MaxUint32 {
		return 0, fmt.Errorf("series start %d exceeds maximum representable offset %d: %w", start, uint64(seriesByteAlign)*math.MaxUint32, ErrIndexExceeds64GiB)
	}
	return uint32(start / seriesByteAlign), nil
}

// AddSeries adds the series one at a time along with its chunks.
func (w *Writer) AddSeries(ref storage.SeriesRef, lset labels.Labels, chunks ...chunks.Meta) error {
	if err := w.ensureStage(idxStageSeries); err != nil {
		return err
	}
	if labels.Compare(lset, w.lastSeries) <= 0 {
		return fmt.Errorf("out-of-order series added with label set %q, last label set %q", lset, w.lastSeries)
	}

	if ref < w.lastSeriesRef && !w.lastSeries.IsEmpty() {
		return fmt.Errorf("series with reference greater than %d already added", ref)
	}

	lastChunkRef := w.lastChunkRef
	lastMaxT := int64(0)
	for ix, c := range chunks {
		if c.Ref < lastChunkRef {
			return fmt.Errorf("unsorted chunk reference: %d, previous: %d", c.Ref, lastChunkRef)
		}
		lastChunkRef = c.Ref

		if ix > 0 && c.MinTime <= lastMaxT {
			return fmt.Errorf("chunk minT %d is not higher than previous chunk maxT %d", c.MinTime, lastMaxT)
		}
		if c.MaxTime < c.MinTime {
			return fmt.Errorf("chunk maxT %d is less than minT %d", c.MaxTime, c.MinTime)
		}
		lastMaxT = c.MaxTime
	}

	// We add padding to 16 bytes to increase the addressable space we get through 4 byte
	// series references.
	if _, err := seriesRefForOffset(alignSeriesOffset(w.f.pos)); err != nil {
		return err
	}
	if err := w.addPadding(seriesByteAlign); err != nil {
		return fmt.Errorf("failed to write padding bytes: %w", err)
	}

	w.buf2.Reset()
	w.buf2.PutUvarint(lset.Len())

	if err := lset.Validate(func(l labels.Label) error {
		nameIndex, ok := w.symbolCache[l.Name]
		if !ok {
			return fmt.Errorf("symbol entry for %q does not exist", l.Name)
		}
		w.labelNames[l.Name]++
		w.buf2.PutUvarint32(nameIndex)

		valueIndex, ok := w.symbolCache[l.Value]
		if !ok {
			return fmt.Errorf("symbol entry for %q does not exist", l.Value)
		}
		w.buf2.PutUvarint32(valueIndex)
		return nil
	}); err != nil {
		return err
	}

	w.buf2.PutUvarint(len(chunks))

	if len(chunks) > 0 {
		c := chunks[0]
		w.buf2.PutVarint64(c.MinTime)
		w.buf2.PutUvarint64(uint64(c.MaxTime - c.MinTime))
		w.buf2.PutUvarint64(uint64(c.Ref))
		t0 := c.MaxTime
		ref0 := int64(c.Ref)

		for _, c := range chunks[1:] {
			w.buf2.PutUvarint64(uint64(c.MinTime - t0))
			w.buf2.PutUvarint64(uint64(c.MaxTime - c.MinTime))
			t0 = c.MaxTime

			w.buf2.PutVarint64(int64(c.Ref) - ref0)
			ref0 = int64(c.Ref)
		}
	}

	w.buf1.Reset()
	w.buf1.PutUvarint(w.buf2.Len())

	w.buf2.PutHash(w.crc32)

	if err := w.write(w.buf1.Get(), w.buf2.Get()); err != nil {
		return fmt.Errorf("write series data: %w", err)
	}

	w.lastSeries.CopyFrom(lset)
	w.lastSeriesRef = ref
	w.lastChunkRef = lastChunkRef

	return nil
}

func (w *Writer) startSymbols() error {
	// We are at w.toc.Symbols.
	// Leave space for the length, and another 4 bytes for the number of symbols
	// which will both be calculated later.
	if w.Version == FormatV4 {
		w.symbolDirectory.PutBE32(symbolFactor)
		return w.write(make([]byte, 12))
	}
	return w.write([]byte("alenblen"))
}

func (w *Writer) AddSymbol(sym string) error {
	if err := w.ensureStage(idxStageSymbols); err != nil {
		return err
	}
	if w.numSymbols != 0 && sym <= w.lastSymbol {
		return fmt.Errorf("symbol %q out-of-order", sym)
	}
	if uint64(w.numSymbols) >= math.MaxUint32 {
		return errors.New("too many symbols")
	}
	if w.Version == FormatV4 && w.numSymbols%symbolFactor == 0 {
		offset := w.f.pos - w.toc.Symbols
		w.symbolDirectory.PutUvarint64(offset - w.lastSymbolOffset)
		w.lastSymbolOffset = offset
	}
	w.lastSymbol = sym
	w.symbolCache[sym] = uint32(w.numSymbols)
	w.numSymbols++
	w.buf1.Reset()
	w.buf1.PutUvarintStr(sym)
	return w.write(w.buf1.Get())
}

func (w *Writer) finishSymbols() error {
	lengthSize := uint64(4)
	if w.Version == FormatV4 {
		lengthSize = 8
	}
	symbolTableSize := w.f.pos - w.toc.Symbols - lengthSize
	// Legacy symbol tables have a four-byte length and cannot exceed 2^32-1 bytes.
	if w.Version != FormatV4 && symbolTableSize > math.MaxUint32 {
		return fmt.Errorf("%w: %d", ErrSymbolTableTooLarge, symbolTableSize)
	}

	// Write out the length and symbol count.
	w.buf1.Reset()
	if w.Version == FormatV4 {
		w.buf1.PutBE64(symbolTableSize)
	} else {
		w.buf1.PutBE32int(int(symbolTableSize))
	}
	w.buf1.PutBE32int(w.numSymbols)
	if err := w.writeAt(w.buf1.Get(), w.toc.Symbols); err != nil {
		return err
	}

	hashPos := w.f.pos
	// Leave space for the hash. We can only calculate it
	// now that the number of symbols is known, so mmap and do it from there.
	if err := w.write([]byte("hash")); err != nil {
		return err
	}
	if w.Version == FormatV4 {
		w.buf1.Reset()
		w.buf1.PutBE32int(w.symbolDirectory.Len())
		w.buf2.Reset()
		w.buf2.PutBE32(crc32.Checksum(w.symbolDirectory.Get(), castagnoliTable))
		if err := w.write(w.buf1.Get(), w.symbolDirectory.Get(), w.buf2.Get()); err != nil {
			return err
		}
		w.symbolDirectory = encoding.Encbuf{}
	}
	if err := w.f.Flush(); err != nil {
		return err
	}

	sf, err := fileutil.OpenMmapFile(w.f.name)
	if err != nil {
		return err
	}
	w.symbolFile = sf
	hash := crc32.Checksum(w.symbolFile.Bytes()[w.toc.Symbols+lengthSize:hashPos], castagnoliTable)
	w.buf1.Reset()
	w.buf1.PutBE32(hash)
	if err := w.writeAt(w.buf1.Get(), hashPos); err != nil {
		return err
	}

	// Load in the symbol table efficiently for the rest of the index writing.
	w.symbols, err = NewSymbols(realByteSlice(w.symbolFile.Bytes()), w.Version, int(w.toc.Symbols))
	if err != nil {
		return fmt.Errorf("read symbols: %w", err)
	}
	return nil
}

// writePostingsOffsetTable writes the postings offset table.
func (w *Writer) writePostingsOffsetTable() error {
	if w.Version == FormatV4 {
		return w.writePagedPostingsOffsetTable()
	}
	// Ensure everything is in the temporary file.
	if err := w.fPO.Flush(); err != nil {
		return err
	}

	startPos := w.f.pos
	// Leave 4 bytes of space for the length, which will be calculated later.
	if err := w.write([]byte("alen")); err != nil {
		return err
	}

	// Copy over the tmp posting offset table, however we need to
	// adjust the offsets.
	adjustment := w.postingsStart

	w.buf1.Reset()
	w.crc32.Reset()
	w.buf1.PutBE32int(int(w.cntPO)) // Count.
	w.buf1.WriteToHash(w.crc32)
	if err := w.write(w.buf1.Get()); err != nil {
		return err
	}

	f, err := fileutil.OpenMmapFile(w.fPO.name)
	if err != nil {
		return err
	}
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	d := encoding.NewDecbufRaw(realByteSlice(f.Bytes()), int(w.fPO.pos))
	cnt := w.cntPO
	for d.Err() == nil && cnt > 0 {
		w.buf1.Reset()
		w.buf1.PutUvarint(d.Uvarint())                     // Keycount.
		w.buf1.PutUvarintStr(yoloString(d.UvarintBytes())) // Label name.
		w.buf1.PutUvarintStr(yoloString(d.UvarintBytes())) // Label value.
		w.buf1.PutUvarint64(d.Uvarint64() + adjustment)    // Offset.
		w.buf1.WriteToHash(w.crc32)
		if err := w.write(w.buf1.Get()); err != nil {
			return err
		}
		cnt--
	}
	if d.Err() != nil {
		return d.Err()
	}

	// Cleanup temporary file.
	if err := f.Close(); err != nil {
		return err
	}
	f = nil
	if err := w.fPO.Close(); err != nil {
		return err
	}
	if err := w.fPO.Remove(); err != nil {
		return err
	}
	w.fPO = nil

	err = w.writeLengthAndHash(startPos)
	if err != nil {
		return fmt.Errorf("postings offset table length/crc32 write error: %w", err)
	}
	return nil
}

func (w *Writer) writeLengthAndHash(startPos uint64) error {
	w.buf1.Reset()
	l := w.f.pos - startPos - 4
	if l > math.MaxUint32 {
		return fmt.Errorf("%w: %d", ErrPostingsOffsetTableTooLarge, l)
	}
	w.buf1.PutBE32int(int(l))
	if err := w.writeAt(w.buf1.Get(), startPos); err != nil {
		return fmt.Errorf("write length from buffer error: %w", err)
	}

	// Write out the hash.
	w.buf1.Reset()
	w.buf1.PutHashSum(w.crc32)
	if err := w.write(w.buf1.Get()); err != nil {
		return fmt.Errorf("write buffer's crc32 error: %w", err)
	}
	return nil
}

const indexTOCLen = 6*8 + crc32.Size

func (w *Writer) writeTOC() error {
	w.buf1.Reset()

	w.buf1.PutBE64(w.toc.Symbols)
	w.buf1.PutBE64(w.toc.Series)
	w.buf1.PutBE64(w.toc.LabelIndices)
	w.buf1.PutBE64(w.toc.LabelIndicesTable)
	w.buf1.PutBE64(w.toc.Postings)
	w.buf1.PutBE64(w.toc.PostingsTable)

	w.buf1.PutHash(w.crc32)

	return w.write(w.buf1.Get())
}

func (w *Writer) writePostingsToTmpFiles() error {
	names := make([]string, 0, len(w.labelNames))
	for n := range w.labelNames {
		names = append(names, n)
	}
	slices.Sort(names)

	if err := w.f.Flush(); err != nil {
		return err
	}
	f, err := fileutil.OpenMmapFile(w.f.name)
	if err != nil {
		return err
	}
	defer f.Close()

	// Write out the special all posting.
	offsets := []uint32{}
	d := encoding.NewDecbufRaw(realByteSlice(f.Bytes()), int(w.toc.LabelIndices))
	d.Skip(int(w.toc.Series))
	for d.Len() > 0 {
		d.ConsumePadding()
		startPos := w.toc.LabelIndices - uint64(d.Len())
		ref, err := seriesRefForOffset(startPos)
		if err != nil {
			return err
		}
		offsets = append(offsets, ref)
		// Skip to next series.
		x := d.Uvarint()
		d.Skip(x + crc32.Size)
		if err := d.Err(); err != nil {
			return err
		}
	}
	if err := w.writePosting("", "", offsets); err != nil {
		return err
	}
	maxPostings := uint64(len(offsets)) // No label name can have more postings than this.

	for len(names) > 0 {
		batchNames := []string{}
		var c uint64
		// Try to bunch up label names into one loop, but avoid
		// using more memory than a single label name can.
		for len(names) > 0 {
			if w.labelNames[names[0]]+c > maxPostings {
				if c > 0 {
					break
				}
				return fmt.Errorf("corruption detected when writing postings to index: label %q has %d uses, but maxPostings is %d", names[0], w.labelNames[names[0]], maxPostings)
			}
			batchNames = append(batchNames, names[0])
			c += w.labelNames[names[0]]
			names = names[1:]
		}

		nameSymbols := map[uint32]string{}
		for _, name := range batchNames {
			sid, ok := w.symbolCache[name]
			if !ok {
				return fmt.Errorf("symbol entry for %q does not exist", name)
			}
			nameSymbols[sid] = name
		}
		// Label name -> label value -> positions.
		postings := map[uint32]map[uint32][]uint32{}

		d := encoding.NewDecbufRaw(realByteSlice(f.Bytes()), int(w.toc.LabelIndices))
		d.Skip(int(w.toc.Series))
		for d.Len() > 0 {
			d.ConsumePadding()
			startPos := w.toc.LabelIndices - uint64(d.Len())
			ref, err := seriesRefForOffset(startPos)
			if err != nil {
				return err
			}
			l := d.Uvarint() // Length of this series in bytes.
			startLen := d.Len()

			// See if label names we want are in the series.
			numLabels := d.Uvarint()
			for range numLabels {
				lno := uint32(d.Uvarint())
				lvo := uint32(d.Uvarint())

				if _, ok := nameSymbols[lno]; ok {
					if _, ok := postings[lno]; !ok {
						postings[lno] = map[uint32][]uint32{}
					}
					postings[lno][lvo] = append(postings[lno][lvo], ref)
				}
			}
			// Skip to next series.
			d.Skip(l - (startLen - d.Len()) + crc32.Size)
			if err := d.Err(); err != nil {
				return err
			}
		}

		for _, name := range batchNames {
			// Write out postings for this label name.
			sid, ok := w.symbolCache[name]
			if !ok {
				return fmt.Errorf("symbol entry for %q does not exist", name)
			}
			values := make([]uint32, 0, len(postings[sid]))
			for v := range postings[sid] {
				values = append(values, v)
			}
			// Symbol numbers are in order, so the strings will also be in order.
			slices.Sort(values)
			for _, v := range values {
				value, err := w.symbols.Lookup(v)
				if err != nil {
					return err
				}
				if err := w.writePosting(name, value, postings[sid][v]); err != nil {
					return err
				}
			}
		}
		select {
		case <-w.ctx.Done():
			return w.ctx.Err()
		default:
		}
	}
	return nil
}

// EncodePostingsRaw uses the "basic" postings list encoding format with no compression:
// <BE uint32 len X><BE uint32 0><BE uint32 1>...<BE uint32 X-1>.
func EncodePostingsRaw(e *encoding.Encbuf, offs []uint32) error {
	e.PutBE32int(len(offs))

	for _, off := range offs {
		if off > (1<<32)-1 {
			return fmt.Errorf("series offset %d exceeds 4 bytes", off)
		}
		e.PutBE32(off)
	}
	return nil
}

func (w *Writer) writePosting(name, value string, offs []uint32) error {
	// Align beginning to 4 bytes for more efficient postings list scans.
	if err := w.fP.AddPadding(4); err != nil {
		return err
	}

	// Write out postings offset table to temporary file as we go.
	w.buf1.Reset()
	w.buf1.PutUvarint(2)
	w.buf1.PutUvarintStr(name)
	w.buf1.PutUvarintStr(value)
	w.buf1.PutUvarint64(w.fP.pos) // This is relative to the postings tmp file, not the final index file.
	if err := w.fPO.Write(w.buf1.Get()); err != nil {
		return err
	}
	w.cntPO++

	w.buf1.Reset()
	if err := w.postingsEncoder(&w.buf1, offs); err != nil {
		return err
	}

	w.buf2.Reset()
	l := w.buf1.Len()
	// We convert to uint to make code compile on 32-bit systems, as math.MaxUint32 doesn't fit into int there.
	if uint(l) > math.MaxUint32 {
		return fmt.Errorf("posting size exceeds 4 bytes: %d", l)
	}
	w.buf2.PutBE32int(l)
	w.buf1.PutHash(w.crc32)
	return w.fP.Write(w.buf2.Get(), w.buf1.Get())
}

func (w *Writer) writePostings() error {
	// There's padding in the tmp file, make sure it actually works.
	if err := w.f.AddPadding(4); err != nil {
		return err
	}
	w.postingsStart = w.f.pos

	// The direct copy below bypasses FileWriter.Write. Check its final size first.
	if err := w.f.checkAdd(w.fP.pos); err != nil {
		return err
	}

	// Copy temporary file into main index.
	if err := w.fP.Flush(); err != nil {
		return err
	}
	if _, err := w.fP.f.Seek(0, 0); err != nil {
		return err
	}
	// Don't need to calculate a checksum, so can copy directly.
	n, err := io.CopyBuffer(w.f.fbuf, w.fP.f, make([]byte, 1<<20))
	if err != nil {
		return err
	}
	if uint64(n) != w.fP.pos {
		return fmt.Errorf("wrote %d bytes to posting temporary file, but only read back %d", w.fP.pos, n)
	}
	w.f.pos += uint64(n)

	if err := w.fP.Close(); err != nil {
		return err
	}
	if err := w.fP.Remove(); err != nil {
		return err
	}
	w.fP = nil
	return nil
}

// Abort releases all open mappings and files without finalizing, flushing, or
// syncing the index, and removes the partial index and temporary files.
// Abort is a no-op if Close or Abort has already been called.
func (w *Writer) Abort() error {
	if w.state != writerStateOpen {
		return nil
	}
	w.state = writerStateAborted

	var symbolErr error
	if w.symbolFile != nil {
		symbolErr = w.symbolFile.Close()
		w.symbolFile = nil
		w.symbols = nil
	}
	fP, fPO, f := w.fP, w.fPO, w.f
	w.fP, w.fPO, w.f = nil, nil, nil
	return errors.Join(symbolErr, closeAndRemoveFileWriters(fP, fPO, f))
}

// Close finalizes the index, flushes and syncs all pending data, and closes
// the underlying files. If finalization fails, Close aborts the writer and
// removes partial and temporary files.
func (w *Writer) Close() error {
	switch w.state {
	case writerStateCommitted:
		return nil
	case writerStateAborted:
		return errors.New("index writer aborted")
	}

	if ensureErr := w.ensureStage(idxStageDone); ensureErr != nil {
		return errors.Join(ensureErr, w.Abort())
	}

	var symbolErr error
	if w.symbolFile != nil {
		symbolErr = w.symbolFile.Close()
		w.symbolFile = nil
		w.symbols = nil
	}
	var fPErr, fPOErr, fErr error
	if w.fP != nil {
		fPErr = w.fP.Close()
		w.fP = nil
	}
	if w.fPO != nil {
		fPOErr = w.fPO.Close()
		w.fPO = nil
	}
	f := w.f
	w.f = nil
	if f != nil {
		fErr = f.Close()
	}

	closeErr := errors.Join(symbolErr, fPErr, fPOErr, fErr)
	if closeErr != nil {
		w.state = writerStateAborted
		if f != nil {
			if rmErr := f.Remove(); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				closeErr = errors.Join(closeErr, rmErr)
			}
		}
		return closeErr
	}
	w.state = writerStateCommitted
	return nil
}

// StringIter iterates over a sorted list of strings.
type StringIter interface {
	// Next advances the iterator and returns true if another value was found.
	Next() bool

	// At returns the value at the current iterator position.
	At() string

	// Err returns the last error of the iterator.
	Err() error
}

type Reader struct {
	b   ByteSlice
	toc *TOC

	// Close that releases the underlying resources of the byte slice.
	c io.Closer

	// Map of LabelName to a list of some LabelValues's position in the offset table.
	// The first and last values for each name are always present.
	postings map[string][]postingOffset
	// For the v1 format, labelname -> labelvalue -> offset.
	postingsV1 map[string]map[string]uint64
	paged      *pagedPostingsTable

	symbols     *Symbols
	nameSymbols map[uint32]string // Cache of the label name symbol lookups,
	// as there are not many and they are half of all lookups.
	st *labels.SymbolTable // TODO: see if we can merge this with nameSymbols.

	dec *Decoder

	version int
}

type postingOffset struct {
	value string
	off   int
}

// ByteSlice abstracts a byte slice.
type ByteSlice interface {
	Len() int
	Range(start, end int) []byte
}

type realByteSlice []byte

func (b realByteSlice) Len() int {
	return len(b)
}

func (b realByteSlice) Range(start, end int) []byte {
	return b[start:end]
}

func (b realByteSlice) Sub(start, end int) ByteSlice {
	return b[start:end]
}

// NewReader returns a new index reader on the given byte slice. It automatically
// handles different format versions.
func NewReader(b ByteSlice, decoder PostingsDecoder) (*Reader, error) {
	return newReader(b, io.NopCloser(nil), decoder)
}

// NewFileReader returns a new index reader against the given index file.
func NewFileReader(path string, decoder PostingsDecoder) (*Reader, error) {
	f, err := fileutil.OpenMmapFile(path)
	if err != nil {
		return nil, err
	}
	r, err := newReader(realByteSlice(f.Bytes()), f, decoder)
	if err != nil {
		return nil, errors.Join(
			err,
			f.Close(),
		)
	}

	return r, nil
}

func newReader(b ByteSlice, c io.Closer, postingsDecoder PostingsDecoder) (*Reader, error) {
	r := &Reader{
		b:        b,
		c:        c,
		postings: map[string][]postingOffset{},
		st:       labels.NewSymbolTable(),
	}

	// Verify header.
	if r.b.Len() < HeaderLen {
		return nil, fmt.Errorf("index header: %w", encoding.ErrInvalidSize)
	}
	if m := binary.BigEndian.Uint32(r.b.Range(0, 4)); m != MagicIndex {
		return nil, fmt.Errorf("invalid magic number %x", m)
	}
	r.version = int(r.b.Range(4, 5)[0])

	switch r.version {
	case FormatV1, FormatV2, FormatV3, FormatV4:
	default:
		return nil, fmt.Errorf("unknown index file version %d", r.version)
	}

	var err error
	r.toc, err = NewTOCFromByteSlice(b)
	if err != nil {
		return nil, fmt.Errorf("read TOC: %w", err)
	}

	if r.version == FormatV4 {
		end := uint64(r.b.Len() - indexTOCLen)
		if r.toc.Symbols < HeaderLen || r.toc.Symbols > r.toc.Series || r.toc.Series > r.toc.Postings || r.toc.Postings > r.toc.PostingsTable || r.toc.PostingsTable > end {
			return nil, errors.New("invalid V4 section bounds")
		}
		// V4 omits the legacy label-index sections while retaining the six-offset TOC;
		// aliasing the following section keeps section spans unambiguous and matches V2 writers.
		if r.toc.LabelIndices != r.toc.Postings {
			return nil, errors.New("invalid V4 label indices offset")
		}
		if r.toc.LabelIndicesTable != r.toc.PostingsTable {
			return nil, errors.New("invalid V4 label indices table offset")
		}
		h, err := checkedRange(r.b, r.toc.Symbols, 8)
		if err != nil {
			return nil, err
		}
		if r.toc.Series-r.toc.Symbols < 12 || binary.BigEndian.Uint64(h) > r.toc.Series-r.toc.Symbols-12 {
			return nil, errors.New("symbols overlap series")
		}
	}
	symbolsOff, err := checkedOffset(r.toc.Symbols)
	if err != nil {
		return nil, fmt.Errorf("read symbols: %w", err)
	}
	r.symbols, err = NewSymbols(r.b, r.version, symbolsOff)
	if err != nil {
		return nil, fmt.Errorf("read symbols: %w", err)
	}
	if r.version == FormatV4 && uint64(r.symbols.end) != r.toc.Series {
		return nil, errors.New("invalid symbol directory bounds")
	}

	switch r.version {
	case FormatV4:
		r.paged, err = readPagedPostingsTable(r.b, r.toc.PostingsTable, uint64(r.b.Len()-indexTOCLen), r.toc.Postings)
		if err != nil {
			return nil, fmt.Errorf("read paged postings: %w", err)
		}
		for name := range r.paged.groups {
			r.postings[name] = nil
		}
	case FormatV1:
		// Earlier V1 formats don't have a sorted postings offset table, so
		// load the whole offset table into memory.
		r.postingsV1 = map[string]map[string]uint64{}
		if err := ReadPostingsOffsetTable(r.b, r.toc.PostingsTable, func(name, value []byte, off uint64, _ int) error {
			if _, ok := r.postingsV1[string(name)]; !ok {
				r.postingsV1[string(name)] = map[string]uint64{}
				r.postings[string(name)] = nil // Used to get a list of labelnames in places.
			}
			r.postingsV1[string(name)][string(value)] = off
			return nil
		}); err != nil {
			return nil, fmt.Errorf("read postings table: %w", err)
		}
	default:
		var lastName, lastValue []byte
		lastOff := 0
		valueCount := 0
		// For the postings offset table we keep every label name but only every nth
		// label value (plus the first and last one), to save memory.
		if err := ReadPostingsOffsetTable(r.b, r.toc.PostingsTable, func(name, value []byte, _ uint64, off int) error {
			if _, ok := r.postings[string(name)]; !ok {
				// Next label name.
				r.postings[string(name)] = []postingOffset{}
				if lastName != nil {
					// Always include last value for each label name.
					r.postings[string(lastName)] = append(r.postings[string(lastName)], postingOffset{value: string(lastValue), off: lastOff})
				}
				valueCount = 0
			}
			if valueCount%symbolFactor == 0 {
				r.postings[string(name)] = append(r.postings[string(name)], postingOffset{value: string(value), off: off})
				lastName, lastValue = nil, nil
			} else {
				lastName, lastValue = name, value
				lastOff = off
			}
			valueCount++
			return nil
		}); err != nil {
			return nil, fmt.Errorf("read postings table: %w", err)
		}
		if lastName != nil {
			r.postings[string(lastName)] = append(r.postings[string(lastName)], postingOffset{value: string(lastValue), off: lastOff})
		}
		// Trim any extra space in the slices.
		for k, v := range r.postings {
			l := make([]postingOffset, len(v))
			copy(l, v)
			r.postings[k] = l
		}
	}

	r.nameSymbols = make(map[uint32]string, len(r.postings))
	for k := range r.postings {
		if k == "" {
			continue
		}
		off, err := r.symbols.ReverseLookup(k)
		if err != nil {
			return nil, fmt.Errorf("reverse symbol lookup: %w", err)
		}
		r.nameSymbols[off] = k
	}

	r.dec = &Decoder{LookupSymbol: r.lookupSymbol, DecodePostings: postingsDecoder}

	return r, nil
}

// Version returns the file format version of the underlying index.
func (r *Reader) Version() int {
	return r.version
}

// Range marks a byte range.
type Range struct {
	Start, End int64
}

// PostingsRanges returns a new map of byte range in the underlying index file
// for all postings lists.
func (r *Reader) PostingsRanges() (map[labels.Label]Range, error) {
	m := map[labels.Label]Range{}
	if r.paged != nil {
		for name := range r.paged.groups {
			if err := r.paged.traverse(context.Background(), name, func(value string, off, end uint64, _ int) (bool, error) {
				d := r.pagedPostingsDecbuf(off, end)
				if d.Err() != nil {
					return false, d.Err()
				}
				m[labels.Label{Name: name, Value: value}] = Range{
					Start: int64(off) + 4,
					End:   int64(off) + 4 + int64(d.Len()),
				}
				return true, nil
			}); err != nil {
				return nil, fmt.Errorf("read postings table: %w", err)
			}
		}
		return m, nil
	}
	if err := ReadPostingsOffsetTable(r.b, r.toc.PostingsTable, func(name, value []byte, off uint64, _ int) error {
		postingsOff, err := checkedOffset(off)
		if err != nil {
			return err
		}
		d := encoding.NewDecbufAt(r.b, postingsOff, castagnoliTable)
		if d.Err() != nil {
			return d.Err()
		}
		m[labels.Label{Name: string(name), Value: string(value)}] = Range{
			Start: int64(postingsOff) + 4,
			End:   int64(postingsOff) + 4 + int64(d.Len()),
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read postings table: %w", err)
	}
	return m, nil
}

type Symbols struct {
	bs      ByteSlice
	off     int
	dataEnd int
	end     int
	seen    int
	version int

	// Offsets store byte positions in bs for every symbolFactor-th symbol.
	offsets []int
	// Dense offsets are relative to off+4 and are only built for compaction.
	denseOffsets []uint32
}

const (
	symbolFactor = 32
	// Limit the additional offset storage per compaction input reader to 1 MiB.
	maxDenseSymbolOffsets = (1 << 20) / 4
)

// NewSymbols returns a Symbols object for symbol lookups.
func NewSymbols(bs ByteSlice, version, off int) (*Symbols, error) {
	if version == FormatV4 {
		return newSymbolsV4(bs, off)
	}
	s := &Symbols{
		bs:      bs,
		version: version,
		off:     off,
	}
	d := symbolDecbuf(bs, version, off)
	origLen := d.Len()
	cnt := d.Be32()
	if d.Err() != nil {
		return nil, d.Err()
	}
	// Each symbol takes at least one byte (its uvarint length), so a count larger
	// than the remaining payload is corrupt and must not drive slice allocation.
	if uint64(cnt) > uint64(d.Len()) {
		return nil, encoding.ErrInvalidSize
	}
	cntInt := int(cnt)
	s.offsets = make([]int, 0, 1+cntInt/symbolFactor)
	basePos := off + 4
	for d.Err() == nil && s.seen < cntInt {
		if s.seen%symbolFactor == 0 {
			s.offsets = append(s.offsets, basePos+origLen-d.Len())
		}
		d.UvarintBytes()
		s.seen++
	}
	if d.Err() != nil {
		return nil, d.Err()
	}
	return s, nil
}

func (s *Symbols) bytes() []byte {
	if s.version == FormatV4 {
		return s.bs.Range(0, s.dataEnd)
	}
	return s.bs.Range(0, s.bs.Len())
}

func (s *Symbols) groupRange(group int) (int, int) {
	end := s.dataEnd
	if group+1 < len(s.offsets) {
		end = s.offsets[group+1]
	}
	return s.offsets[group], end
}

// With dense offsets, the sparse offsets remain shared and immutable for reverse lookup.
func (s Symbols) withDenseOffsets() (*Symbols, error) {
	if s.version == FormatV1 || s.denseOffsets != nil || s.seen > maxDenseSymbolOffsets {
		return &s, nil
	}
	// NewSymbols already validated the immutable symbol table and its checksum.
	d := encoding.NewDecbufAt(s.bs, s.off, nil)
	if d.Err() != nil {
		return nil, d.Err()
	}
	origLen := d.Len()
	d.Skip(4) // Skip the symbol count, already validated by NewSymbols.
	if d.Err() != nil {
		return nil, d.Err()
	}
	s.denseOffsets = make([]uint32, s.seen)
	for i := range s.denseOffsets {
		s.denseOffsets[i] = uint32(origLen - d.Len())
		d.UvarintBytes()
	}
	if d.Err() != nil {
		return nil, d.Err()
	}
	return &s, nil
}

func (s Symbols) Lookup(o uint32) (string, error) {
	return s.lookup(o)
}

func (s *Symbols) lookup(o uint32) (string, error) {
	if s.version == FormatV1 {
		d := encoding.Decbuf{
			B: s.bytes(),
		}
		d.Skip(int(o))
		sym := d.UvarintStr()
		if d.Err() != nil {
			return "", d.Err()
		}
		return sym, nil
	}
	if uint64(o) >= uint64(s.seen) {
		return "", fmt.Errorf("unknown symbol offset %d", o)
	}
	var d encoding.Decbuf
	if s.denseOffsets != nil {
		d = encoding.Decbuf{B: s.bytes()}
		d.Skip(s.off + 4 + int(s.denseOffsets[o]))
	} else {
		group := int(o / symbolFactor)
		if s.version == FormatV4 {
			// Isolate each V4 group to its sampled byte span so a malformed unsampled
			// group cannot bleed into the next group.
			start, end := s.groupRange(group)
			d = encoding.Decbuf{B: s.bs.Range(start, end)}
		} else {
			d = encoding.Decbuf{B: s.bytes()}
			d.Skip(s.offsets[group])
		}
		// Walk until we find the one we want.
		for i := o - (o / symbolFactor * symbolFactor); i > 0; i-- {
			d.UvarintBytes()
		}
	}
	sym := d.UvarintStr()
	if d.Err() != nil {
		return "", d.Err()
	}
	if s.version == FormatV4 && (int(o) == s.seen-1 || o%symbolFactor == symbolFactor-1) && d.Len() != 0 {
		return "", errors.New("invalid symbol count")
	}
	return sym, nil
}

func (s Symbols) ReverseLookup(sym string) (uint32, error) {
	if len(s.offsets) == 0 {
		return 0, fmt.Errorf("unknown symbol %q - no symbols", sym)
	}
	i := sort.Search(len(s.offsets), func(i int) bool {
		// Sampled symbols were validated at startup.
		d := encoding.Decbuf{
			B: s.bytes(),
		}
		d.Skip(s.offsets[i])
		return yoloString(d.UvarintBytes()) > sym
	})
	if i > 0 {
		i--
	}
	var d encoding.Decbuf
	if s.version == FormatV4 {
		start, end := s.groupRange(i)
		d = encoding.Decbuf{B: s.bs.Range(start, end)}
	} else {
		d = encoding.Decbuf{B: s.bytes()}
		d.Skip(s.offsets[i])
	}
	res := i * symbolFactor
	limit := res + min(symbolFactor, s.seen-res)
	var lastLen int
	var lastSymbol, prevSymbol string
	for d.Err() == nil && res < limit {
		lastLen = d.Len()
		lastSymbol = yoloString(d.UvarintBytes())
		if d.Err() != nil {
			break
		}
		if s.version == FormatV4 && res > i*symbolFactor && lastSymbol <= prevSymbol {
			return 0, errors.New("unsorted symbols")
		}
		if lastSymbol >= sym {
			break
		}
		prevSymbol = lastSymbol
		res++
	}
	if d.Err() != nil {
		return 0, d.Err()
	}
	// A hit on the group's last expected symbol breaks with res == limit-1, so
	// check exact consumption for that case as well as a full group walk.
	if s.version == FormatV4 && res >= limit-1 && d.Len() != 0 {
		return 0, errors.New("invalid symbol count")
	}
	if lastSymbol != sym {
		return 0, fmt.Errorf("unknown symbol %q", sym)
	}
	if s.version == FormatV1 {
		return uint32(s.bs.Len() - lastLen), nil
	}
	return uint32(res), nil
}

// Size returns the symbol-offset size used by reader memory accounting, in bytes.
func (s Symbols) Size() int {
	return len(s.offsets)*8 + len(s.denseOffsets)*4
}

func (s Symbols) Iter() StringIter {
	d := symbolDecbuf(s.bs, s.version, s.off)
	cnt := d.Be32()
	err := d.Err()
	if err == nil && uint64(cnt) > uint64(d.Len()) {
		err = encoding.ErrInvalidSize
	}
	cntInt := 0
	if err == nil {
		cntInt = int(cnt)
	}
	// Defensive: NewSymbols rejects a zero symbol count with trailing payload bytes.
	if err == nil && s.version == FormatV4 && cntInt == 0 && d.Len() != 0 {
		err = errors.New("invalid symbol count")
	}
	return &symbolsIter{
		d:       d,
		version: s.version,
		cnt:     cntInt,
		dataEnd: s.dataEnd,
		offsets: s.offsets,
		err:     err,
	}
}

// symbolsIter implements StringIter.
type symbolsIter struct {
	d       encoding.Decbuf
	version int
	cnt     int
	// dataEnd is the absolute end of the V4 symbol payload and offsets holds
	// the sampled group starts, used to enforce per-group entry counts.
	dataEnd int
	offsets []int
	decoded int
	cur     string
	prev    string
	hasPrev bool
	err     error
}

func (s *symbolsIter) Next() bool {
	if s.cnt <= 0 || s.err != nil {
		return false
	}
	cur := yoloString(s.d.UvarintBytes())
	if s.d.Err() != nil {
		s.err = s.d.Err()
		return false
	}
	if s.version == FormatV4 && s.hasPrev && cur <= s.prev {
		s.err = errors.New("unsorted symbols")
		return false
	}
	s.cur = cur
	s.prev = cur
	s.hasPrev = true
	s.cnt--
	if s.version == FormatV4 {
		s.decoded++
		group := s.decoded / symbolFactor
		pos := s.dataEnd - s.d.Len()
		if s.decoded%symbolFactor == 0 {
			// The group ended, so the next symbol must start at the next sampled offset.
			if group < len(s.offsets) && pos != s.offsets[group] {
				s.err = errors.New("invalid symbol count")
				return false
			}
		} else if group+1 < len(s.offsets) && pos >= s.offsets[group+1] {
			// The group ended before its expected number of symbols.
			s.err = errors.New("invalid symbol count")
			return false
		}
		if s.cnt == 0 && s.d.Len() != 0 {
			// Defensive: newSymbolsV4 verifies that the final group ends exactly at the payload boundary.
			s.err = errors.New("invalid symbol count")
			return false
		}
	}
	return true
}

func (s symbolsIter) At() string { return s.cur }
func (s symbolsIter) Err() error { return s.err }

// ReadPostingsOffsetTable reads the postings offset table and at the given position calls f for each
// found entry.
//
// For V4 indexes, bs must be the complete index file because the TOC is read
// from its end. Use ReadPostingsOffsetTableWithVersion for a table extracted
// from its index.
//
// The name and value parameters passed to f reuse the backing memory of the underlying byte slice,
// so they shouldn't be persisted without previously copying them.
// If f returns an error it stops decoding and returns the received error.
func ReadPostingsOffsetTable(bs ByteSlice, off uint64, f func(name, value []byte, postingsOffset uint64, labelOffset int) error) error {
	version := FormatV2
	if off >= HeaderLen && bs.Len() >= HeaderLen && binary.BigEndian.Uint32(bs.Range(0, 4)) == MagicIndex {
		version = int(bs.Range(4, 5)[0])
	}
	if version == FormatV4 {
		toc, err := NewTOCFromByteSlice(bs)
		if err != nil {
			return err
		}
		if off != toc.PostingsTable || toc.Postings > toc.PostingsTable {
			return encoding.ErrInvalidSize
		}
		return readPagedPostingsOffsetTable(bs, off, uint64(bs.Len()-indexTOCLen), toc.Postings, f)
	}
	return ReadPostingsOffsetTableWithVersion(bs, off, version, f)
}

// ReadPostingsOffsetTableWithVersion reads a table using the specified index version.
// Use it for extracted tables without an index header. V4 labelOffset identifies
// the value-offset field relative to the table start, not a V2 encoded entry.
// Callback name and value bytes borrow bs and must be copied before retaining them.
func ReadPostingsOffsetTableWithVersion(bs ByteSlice, off uint64, version int, f func(name, value []byte, postingsOffset uint64, labelOffset int) error) error {
	if version == FormatV4 {
		return readPagedPostingsOffsetTable(bs, off, uint64(bs.Len()), 0, f)
	}
	if version != FormatV1 && version != FormatV2 && version != FormatV3 {
		return fmt.Errorf("unknown index version %d", version)
	}
	intOff, err := checkedOffset(off)
	if err != nil {
		return err
	}
	d := encoding.NewDecbufAt(bs, intOff, castagnoliTable)
	startLen := d.Len()
	cnt := d.Be32()

	for d.Err() == nil && d.Len() > 0 && cnt > 0 {
		offsetPos := startLen - d.Len()

		if keyCount := d.Uvarint64(); keyCount != 2 {
			return fmt.Errorf("unexpected number of keys for postings offset table %d", keyCount)
		}
		name := d.UvarintBytes()
		value := d.UvarintBytes()
		o := d.Uvarint64()
		if d.Err() != nil {
			break
		}
		if err := f(name, value, o, offsetPos); err != nil {
			return err
		}
		cnt--
	}
	return d.Err()
}

func readPagedPostingsOffsetTable(bs ByteSlice, off, end, postingsStart uint64, f func(name, value []byte, postingsOffset uint64, labelOffset int) error) error {
	table, err := readPagedPostingsTable(bs, off, end, postingsStart)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(table.groups))
	for name := range table.groups {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		nameBytes := []byte(name)
		if err := table.traverseBytes(context.Background(), name, func(value []byte, offset, _ uint64, pos int) (bool, error) {
			return true, f(nameBytes, value, offset, pos)
		}); err != nil {
			return err
		}
	}
	return nil
}

// Close the reader and its underlying resources.
func (r *Reader) Close() error {
	return r.c.Close()
}

func (r *Reader) lookupSymbol(_ context.Context, o uint32) (string, error) {
	if s, ok := r.nameSymbols[o]; ok {
		return s, nil
	}
	return r.symbols.lookup(o)
}

// WithDenseSymbolOffsets returns a reader with a dense symbol-offset table for
// V2/V3 compaction. V1, V4 and tables exceeding 262144 symbols keep their
// original lookup. The symbol count limit bounds the
// additional offset storage to 1 MiB per reader. Its construction and memory
// cost are paid by the caller, not by ordinary readers. The returned reader borrows the original reader's byte slice:
// the original reader must remain open until the returned reader is no longer
// used. Closing the returned reader does not close the original reader.
func (r *Reader) WithDenseSymbolOffsets() (*Reader, error) {
	reader := *r
	reader.c = io.NopCloser(nil)
	if r.version == FormatV1 || r.version == FormatV4 {
		return &reader, nil
	}
	symbols, err := r.symbols.withDenseOffsets()
	if err != nil {
		return nil, err
	}
	reader.symbols = symbols
	reader.dec = &Decoder{LookupSymbol: reader.lookupSymbol, DecodePostings: r.dec.DecodePostings}
	return &reader, nil
}

// Symbols returns an iterator over the symbols that exist within the index.
func (r *Reader) Symbols() StringIter {
	return r.symbols.Iter()
}

// SymbolTableSize returns the symbol table size in bytes.
func (r *Reader) SymbolTableSize() uint64 {
	return uint64(r.symbols.Size())
}

// SortedLabelValues returns value tuples that exist for the given label name.
// It is not safe to use the return value beyond the lifetime of the byte slice
// passed into the Reader.
func (r *Reader) SortedLabelValues(ctx context.Context, name string, hints *storage.LabelHints, matchers ...*labels.Matcher) ([]string, error) {
	values, err := r.LabelValues(ctx, name, hints, matchers...)
	if err == nil && r.version == FormatV1 {
		slices.Sort(values)
	}
	return values, err
}

// LabelValues returns value tuples that exist for the given label name.
// It is not safe to use the return value beyond the lifetime of the byte slice
// passed into the Reader.
// TODO(replay): Support filtering by matchers.
func (r *Reader) LabelValues(ctx context.Context, name string, hints *storage.LabelHints, matchers ...*labels.Matcher) ([]string, error) {
	if len(matchers) > 0 {
		return nil, fmt.Errorf("matchers parameter is not implemented: %+v", matchers)
	}

	if r.paged != nil {
		return r.pagedLabelValues(ctx, name, hints)
	}

	if r.version == FormatV1 {
		e, ok := r.postingsV1[name]
		if !ok {
			return nil, nil
		}
		// The offsets are held in a map, so they are read in an arbitrary
		// order. Stopping at the limit would return an arbitrary subset, which
		// a caller asking for the smallest values cannot use.
		earlyLimit := hints.AllowsEarlyStop()
		values := make([]string, 0, len(e))
		for k := range e {
			if earlyLimit && len(values) >= hints.Limit {
				break
			}
			// Without an early stop, ApplyLimit below drops these values.
			if earlyLimit && hints.StartAfter != "" && k <= hints.StartAfter {
				continue
			}
			values = append(values, k)
		}
		if !earlyLimit {
			values, _ = hints.ApplyLimit(values)
		}
		return values, nil
	}
	e, ok := r.postings[name]
	if !ok {
		return nil, nil
	}
	if len(e) == 0 {
		return nil, nil
	}

	startAfter := ""
	if hints != nil {
		startAfter = hints.StartAfter
	}
	start := 0
	if startAfter != "" {
		// e is ascending and ends with the last value, so the traversal can
		// begin at the last sampled entry that is not greater than startAfter.
		start = sort.Search(len(e), func(i int) bool { return e[i].value > startAfter })
		if start == len(e) {
			return nil, nil
		}
		if start > 0 {
			start--
		}
	}

	valuesLength := (len(e) - start) * symbolFactor
	if hints != nil && hints.Limit > 0 && valuesLength > hints.Limit {
		valuesLength = hints.Limit
	}
	values := make([]string, 0, valuesLength)
	lastVal := e[len(e)-1].value
	collect := func(val string, _ uint64) (bool, error) {
		if hints != nil && hints.Limit > 0 && len(values) >= hints.Limit {
			return false, nil
		}
		values = append(values, val)
		return val != lastVal, nil
	}
	// The skip runs in its own callback, so a read without startAfter does
	// not pay for the comparison on every value.
	cb := collect
	if startAfter != "" {
		cb = func(val string, off uint64) (bool, error) {
			if val <= startAfter {
				// lastVal is greater than startAfter, so the traversal goes on.
				return true, nil
			}
			return collect(val, off)
		}
	}
	err := r.traversePostingOffsets(ctx, e[start].off, cb)
	return values, err
}

// LabelNamesFor returns all the label names for the series referred to by IDs.
// The names returned are sorted.
func (r *Reader) LabelNamesFor(ctx context.Context, postings Postings) ([]string, error) {
	// Gather offsetsMap the name offsetsMap in the symbol table first
	offsetsMap := make(map[uint32]struct{})
	i := 0
	for postings.Next() {
		id := postings.At()
		i++

		if i%checkContextEveryNIterations == 0 {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
		}

		d := r.seriesDecbuf(id)
		buf := d.Get()
		if d.Err() != nil {
			return nil, fmt.Errorf("get buffer for series: %w", d.Err())
		}

		offsets, err := r.dec.LabelNamesOffsetsFor(buf)
		if err != nil {
			return nil, fmt.Errorf("get label name offsets: %w", err)
		}
		for _, off := range offsets {
			offsetsMap[off] = struct{}{}
		}
	}

	// Lookup the unique symbols.
	names := make([]string, 0, len(offsetsMap))
	for off := range offsetsMap {
		name, err := r.lookupSymbol(ctx, off)
		if err != nil {
			return nil, fmt.Errorf("lookup symbol in LabelNamesFor: %w", err)
		}
		names = append(names, name)
	}

	slices.Sort(names)

	return names, nil
}

func checkedOffset(off uint64) (int, error) {
	if off > math.MaxInt {
		return 0, encoding.ErrInvalidSize
	}
	return int(off), nil
}

// seriesOffset converts a series reference into a byte offset in r.b.
func (r *Reader) seriesOffset(id storage.SeriesRef) (int, error) {
	offset := uint64(id)
	// In version 2 series IDs are no longer exact references but series are 16-byte padded
	// and the ID is the multiple of 16 of the actual position.
	if r.version != FormatV1 {
		if offset > math.MaxInt/seriesByteAlign {
			return 0, encoding.ErrInvalidSize
		}
		offset *= seriesByteAlign
	}
	return checkedOffset(offset)
}

func (r *Reader) seriesDecbuf(id storage.SeriesRef) encoding.Decbuf {
	offset, err := r.seriesOffset(id)
	if err != nil {
		return encoding.Decbuf{E: err}
	}
	if r.version == FormatV4 {
		// Enforce the V4 invariant that every series record lies entirely within [Series, Postings).
		off := uint64(offset)
		if off < r.toc.Series || off >= r.toc.Postings || r.toc.Postings-off < binary.MaxVarintLen32 {
			return encoding.Decbuf{E: encoding.ErrInvalidSize}
		}
		l, n := binary.Uvarint(r.b.Range(offset, offset+binary.MaxVarintLen32))
		if n <= 0 || n > binary.MaxVarintLen32 {
			return encoding.Decbuf{E: fmt.Errorf("invalid uvarint %d", n)}
		}
		rem := r.toc.Postings - off - uint64(n)
		if rem < 4 || l > rem-4 {
			return encoding.Decbuf{E: encoding.ErrInvalidSize}
		}
	}
	return encoding.NewDecbufUvarintAt(r.b, offset, castagnoliTable)
}

// Series reads the series with the given ID and writes its labels and chunks into builder and chks.
func (r *Reader) Series(id storage.SeriesRef, builder *labels.ScratchBuilder, chks *[]chunks.Meta) error {
	d := r.seriesDecbuf(id)
	if d.Err() != nil {
		return d.Err()
	}
	builder.SetSymbolTable(r.st)
	builder.Reset()
	err := r.dec.Series(d.Get(), builder, chks)
	if err != nil {
		return fmt.Errorf("read series: %w", err)
	}
	return nil
}

// traversePostingOffsets traverses r's posting offsets table, starting at off, and calls cb with every label value and postings offset.
// If cb returns false (or an error), the traversing is interrupted.
func (r *Reader) traversePostingOffsets(ctx context.Context, off int, cb func(string, uint64) (bool, error)) error {
	// Don't Crc32 the entire postings offset table, this is very slow
	// so hope any issues were caught at startup.
	tableOff, err := checkedOffset(r.toc.PostingsTable)
	if err != nil {
		return fmt.Errorf("get postings offset entry: %w", err)
	}
	d := encoding.NewDecbufAt(r.b, tableOff, nil)
	d.Skip(off)
	skip := 0
	ctxErr := ctx.Err()
	for d.Err() == nil && ctxErr == nil {
		if skip == 0 {
			// These are always the same number of bytes,
			// and it's faster to skip than to parse.
			skip = d.Len()
			d.Uvarint()      // Keycount.
			d.UvarintBytes() // Label name.
			skip -= d.Len()
		} else {
			d.Skip(skip)
		}
		v := yoloString(d.UvarintBytes()) // Label value.
		postingsOff := d.Uvarint64()      // Offset.
		ok, err := cb(v, postingsOff)
		if err != nil {
			return err
		}
		// Read the context before the break: a callback that stops the scan can
		// have canceled it, and the caller has to hear about that.
		ctxErr = ctx.Err()
		if !ok {
			break
		}
	}
	if d.Err() != nil {
		return fmt.Errorf("get postings offset entry: %w", d.Err())
	}
	if ctxErr != nil {
		return fmt.Errorf("get postings offset entry: %w", ctxErr)
	}
	return nil
}

func (r *Reader) Postings(ctx context.Context, name string, values ...string) (Postings, error) {
	if r.paged != nil {
		return r.pagedPostings(ctx, name, values...)
	}
	if r.version == FormatV1 {
		e, ok := r.postingsV1[name]
		if !ok {
			return EmptyPostings(), nil
		}
		res := make([]Postings, 0, len(values))
		for _, v := range values {
			postingsOff, ok := e[v]
			if !ok {
				continue
			}
			// Read from the postings table.
			p, err := r.decodePostingsAt(postingsOff)
			if err != nil {
				return nil, err
			}
			res = append(res, p)
		}
		return Merge(ctx, res...), nil
	}

	e, ok := r.postings[name]
	if !ok {
		return EmptyPostings(), nil
	}

	if len(values) == 0 {
		return EmptyPostings(), nil
	}

	slices.Sort(values) // Values must be in order so we can step through the table on disk.
	res := make([]Postings, 0, len(values))
	valueIndex := 0
	for valueIndex < len(values) && values[valueIndex] < e[0].value {
		// Discard values before the start.
		valueIndex++
	}
	for valueIndex < len(values) {
		value := values[valueIndex]

		i := sort.Search(len(e), func(i int) bool { return e[i].value >= value })
		if i == len(e) {
			// We're past the end.
			break
		}
		if i > 0 && e[i].value != value {
			// Need to look from previous entry.
			i--
		}

		if err := r.traversePostingOffsets(ctx, e[i].off, func(val string, postingsOff uint64) (bool, error) {
			for val >= value {
				if val == value {
					// Read from the postings table.
					p, err := r.decodePostingsAt(postingsOff)
					if err != nil {
						return false, err
					}
					res = append(res, p)
				}
				valueIndex++
				if valueIndex == len(values) {
					break
				}
				value = values[valueIndex]
			}
			if i+1 == len(e) || value >= e[i+1].value || valueIndex == len(values) {
				// Need to go to a later postings offset entry, if there is one.
				return false, nil
			}
			return true, nil
		}); err != nil {
			return nil, err
		}
	}

	return Merge(ctx, res...), nil
}

func (r *Reader) PostingsForLabelMatching(ctx context.Context, name string, match func(string) bool) Postings {
	return r.postingsForLabelMatching(ctx, name, match)
}

func (r *Reader) PostingsForAllLabelValues(ctx context.Context, name string) Postings {
	return r.postingsForLabelMatching(ctx, name, nil)
}

// postingsForLabelMatching implements PostingsForLabelMatching if match is non-nil, and PostingsForAllLabelValues otherwise.
func (r *Reader) postingsForLabelMatching(ctx context.Context, name string, match func(string) bool) Postings {
	if r.paged != nil {
		return r.pagedPostingsMatching(ctx, name, match)
	}
	if r.version == FormatV1 {
		return r.postingsForLabelMatchingV1(ctx, name, match)
	}

	e := r.postings[name]
	if len(e) == 0 {
		return EmptyPostings()
	}

	lastVal := e[len(e)-1].value

	if match == nil {
		// The caller wants every value, so the number of iterators is already
		// known well enough to size the slice, and each one is decoded as the
		// scan reaches it. traversePostingOffsets checks the context after each
		// decode.
		its := make([]Postings, 0, len(e)*symbolFactor)
		if err := r.traversePostingOffsets(ctx, e[0].off, func(val string, postingsOff uint64) (bool, error) {
			p, err := r.decodePostingsAt(postingsOff)
			if err != nil {
				return false, err
			}
			its = append(its, p)
			return val != lastVal, nil
		}); err != nil {
			return ErrPostings(err)
		}
		return Merge(ctx, its...)
	}

	// The number of matches is not known before the scan. Collect the offsets of
	// the matching values, so the iterator slice below is allocated once at the
	// exact size: growing it one match at a time allocates more in total, and one
	// scan combined for several matchers on the same label matches many values.
	// Most scans match few values, so the first offsets go to a stack buffer.
	// The rest go to heap chunks that double in size. A full chunk is kept as it
	// is, so no offset is copied again when the scan outgrows a chunk.
	var first [32]uint64
	nFirst := 0
	// 16 doubling chunks hold about four million offsets before rest itself
	// has to grow on the heap.
	var restBuf [16][]uint64
	rest := restBuf[:0]
	if err := r.traversePostingOffsets(ctx, e[0].off, func(val string, postingsOff uint64) (bool, error) {
		if !match(val) {
			return val != lastVal, nil
		}
		if nFirst < len(first) {
			first[nFirst] = postingsOff
			nFirst++
			return val != lastVal, nil
		}
		if len(rest) == 0 || len(rest[len(rest)-1]) == cap(rest[len(rest)-1]) {
			rest = append(rest, make([]uint64, 0, len(first)<<(len(rest)+1)))
		}
		rest[len(rest)-1] = append(rest[len(rest)-1], postingsOff)
		return val != lastVal, nil
	}); err != nil {
		return ErrPostings(err)
	}

	// Each decode verifies the checksum of a whole postings list, so the context
	// is checked before each one, as traversePostingOffsets does between lists.
	if ctx.Err() != nil {
		return ErrPostings(ctx.Err())
	}
	n := nFirst
	for _, c := range rest {
		n += len(c)
	}
	its := make([]Postings, 0, n)
	for k := -1; k < len(rest); k++ {
		offsets := first[:nFirst]
		if k >= 0 {
			offsets = rest[k]
		}
		for _, off := range offsets {
			if ctx.Err() != nil {
				return ErrPostings(ctx.Err())
			}
			p, err := r.decodePostingsAt(off)
			if err != nil {
				return ErrPostings(err)
			}
			its = append(its, p)
		}
	}
	// The last decode can cancel the context.
	if ctx.Err() != nil {
		return ErrPostings(ctx.Err())
	}

	return Merge(ctx, its...)
}

// decodePostingsAt reads the postings list that starts at off.
func (r *Reader) decodePostingsAt(off uint64) (Postings, error) {
	postingsOff, err := checkedOffset(off)
	if err != nil {
		return nil, fmt.Errorf("decode postings: %w", err)
	}
	d := encoding.NewDecbufAt(r.b, postingsOff, castagnoliTable)
	_, p, err := r.dec.DecodePostings(d)
	if err != nil {
		return nil, fmt.Errorf("decode postings: %w", err)
	}
	return p, nil
}

func (r *Reader) postingsForLabelMatchingV1(ctx context.Context, name string, match func(string) bool) Postings {
	e := r.postingsV1[name]
	if len(e) == 0 {
		return EmptyPostings()
	}

	var its []Postings
	count := 1
	for val, offset := range e {
		if count%checkContextEveryNIterations == 0 && ctx.Err() != nil {
			return ErrPostings(ctx.Err())
		}
		count++
		if match != nil && !match(val) {
			continue
		}

		// Read from the postings table.
		p, err := r.decodePostingsAt(offset)
		if err != nil {
			return ErrPostings(err)
		}

		its = append(its, p)
	}

	return Merge(ctx, its...)
}

// SortedPostings returns the given postings list reordered so that the backing series
// are sorted.
func (*Reader) SortedPostings(_ context.Context, p Postings) Postings {
	return p
}

// ShardedPostings returns a postings list filtered by the provided shardIndex out of shardCount.
func (r *Reader) ShardedPostings(ctx context.Context, p Postings, shardIndex, shardCount uint64) Postings {
	var (
		out     = make([]storage.SeriesRef, 0, 128)
		bufLbls = labels.ScratchBuilder{}
	)

	for i := 0; p.Next(); i++ {
		if i%checkContextEveryNIterations == 0 && ctx.Err() != nil {
			return ErrPostings(ctx.Err())
		}
		id := p.At()

		// Get the series labels (no chunks).
		err := r.Series(id, &bufLbls, nil)
		if err != nil {
			return ErrPostings(fmt.Errorf("series %d not found", id))
		}

		// Check if the series belong to the shard.
		if labels.StableHash(bufLbls.Labels())%shardCount != shardIndex {
			continue
		}

		out = append(out, id)
	}
	if err := p.Err(); err != nil {
		return ErrPostings(fmt.Errorf("expand postings: %w", err))
	}

	return NewListPostings(out)
}

// Size returns the size of an index file.
func (r *Reader) Size() int64 {
	return int64(r.b.Len())
}

// LabelNames returns all the unique label names present in the index.
// TODO(twilkie) implement support for matchers.
func (r *Reader) LabelNames(_ context.Context, matchers ...*labels.Matcher) ([]string, error) {
	if len(matchers) > 0 {
		return nil, fmt.Errorf("matchers parameter is not implemented: %+v", matchers)
	}

	labelNames := make([]string, 0, len(r.postings))
	for name := range r.postings {
		if name == allPostingsKey.Name {
			// This is not from any metric.
			continue
		}
		labelNames = append(labelNames, name)
	}
	slices.Sort(labelNames)
	return labelNames, nil
}

// NewStringListIter returns a StringIter for the given sorted list of strings.
func NewStringListIter(s []string) StringIter {
	return &stringListIter{l: s}
}

// stringListIter implements StringIter.
type stringListIter struct {
	l   []string
	cur string
}

func (s *stringListIter) Next() bool {
	if len(s.l) == 0 {
		return false
	}
	s.cur = s.l[0]
	s.l = s.l[1:]
	return true
}
func (s stringListIter) At() string { return s.cur }
func (stringListIter) Err() error   { return nil }

// Decoder provides decoding methods for the v1 and v2 index file format.
//
// It currently does not contain decoding methods for all entry types but can be extended
// by them if there's demand.
type Decoder struct {
	LookupSymbol   func(context.Context, uint32) (string, error)
	DecodePostings PostingsDecoder
}

// DecodePostingsRaw returns a postings list for d and its number of elements.
func DecodePostingsRaw(d encoding.Decbuf) (int, Postings, error) {
	n := d.Be32()
	l := d.Get()
	if d.Err() != nil {
		return 0, nil, d.Err()
	}
	if uint64(len(l)) != 4*uint64(n) {
		return 0, nil, fmt.Errorf("unexpected postings length, should be %d bytes for %d postings, got %d bytes", 4*uint64(n), n, len(l))
	}
	return int(n), newBigEndianPostings(l), nil
}

// LabelNamesOffsetsFor decodes the offsets of the name symbols for a given series.
// They are returned in the same order they're stored, which should be sorted lexicographically.
func (*Decoder) LabelNamesOffsetsFor(b []byte) ([]uint32, error) {
	d := encoding.Decbuf{B: b}
	k := d.Uvarint64()
	if d.Err() != nil {
		return nil, d.Err()
	}
	// Each label pair encodes two uvarints (name and value symbol offsets), taking at least 2 bytes.
	if k > uint64(d.Len())/2 {
		return nil, fmt.Errorf("read series label offsets: %w", encoding.ErrInvalidSize)
	}

	offsets := make([]uint32, int(k))
	for i := range offsets {
		offsets[i] = d.Uvarint32()
		_ = d.Uvarint32() // Skip the label value.

		if d.Err() != nil {
			return nil, fmt.Errorf("read series label offsets: %w", d.Err())
		}
	}

	return offsets, d.Err()
}

// Series decodes a series entry from the given byte slice into builder and chks.
// Previous contents of builder can be overwritten - make sure you copy before retaining.
// Skips reading chunks metadata if chks is nil.
func (dec *Decoder) Series(b []byte, builder *labels.ScratchBuilder, chks *[]chunks.Meta) error {
	builder.Reset()
	if chks != nil {
		*chks = (*chks)[:0]
	}

	d := encoding.Decbuf{B: b}

	k := d.Uvarint64()
	if d.Err() != nil {
		return d.Err()
	}
	// Each label pair encodes two uvarints (name and value symbol offsets), taking at least 2 bytes.
	if k > uint64(d.Len())/2 {
		return fmt.Errorf("read series label offsets: %w", encoding.ErrInvalidSize)
	}

	for range int(k) {
		lno := d.Uvarint32()
		lvo := d.Uvarint32()

		if d.Err() != nil {
			return fmt.Errorf("read series label offsets: %w", d.Err())
		}

		ln, err := dec.LookupSymbol(context.TODO(), lno)
		if err != nil {
			return fmt.Errorf("lookup label name: %w", err)
		}
		lv, err := dec.LookupSymbol(context.TODO(), lvo)
		if err != nil {
			return fmt.Errorf("lookup label value: %w", err)
		}

		builder.Add(ln, lv)
	}

	// Skip reading chunks metadata if chks is nil.
	if chks == nil {
		return d.Err()
	}

	// Read the chunks meta data.
	k = d.Uvarint64()
	if d.Err() != nil {
		return d.Err()
	}

	if k == 0 {
		return nil
	}
	// Each chunk encodes three varints (minTime, maxTime delta, and ref/delta), taking at least 3 bytes.
	if k > uint64(d.Len())/3 {
		return encoding.ErrInvalidSize
	}

	t0 := d.Varint64()
	maxt := int64(d.Uvarint64()) + t0
	ref0 := int64(d.Uvarint64())

	*chks = append(*chks, chunks.Meta{
		Ref:     chunks.ChunkRef(ref0),
		MinTime: t0,
		MaxTime: maxt,
	})
	t0 = maxt

	for i := 1; i < int(k); i++ {
		mint := int64(d.Uvarint64()) + t0
		maxt := int64(d.Uvarint64()) + mint

		ref0 += d.Varint64()
		t0 = maxt

		if d.Err() != nil {
			return fmt.Errorf("read meta for chunk %d: %w", i, d.Err())
		}

		*chks = append(*chks, chunks.Meta{
			Ref:     chunks.ChunkRef(ref0),
			MinTime: mint,
			MaxTime: maxt,
		})
	}
	return d.Err()
}

func yoloString(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}
