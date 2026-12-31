// Copyright The Prometheus Authors
//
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

package wlog

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/prometheus/prometheus/util/compression"
)

// Reader reads WAL records from an io.Reader.
type Reader struct {
	rdr io.Reader
	err error
	rec []byte

	precomprBuf []byte
	decBuf      compression.DecodeBuffer
	buf         [pageSize]byte
	total       int64   // Total bytes processed.
	curRecTyp   recType // Used for checking that the last record is not torn.

	lenient            bool  // lenient skips corrupted records instead of aborting.
	corruptionsSkipped int64 // Number of corruptions skipped in lenient mode.
}

type ReaderOption func(*Reader)

func Lenient(lenient bool) ReaderOption {
	return func(r *Reader) {
		r.lenient = lenient
	}
}

// NewReader returns a new reader.
func NewReader(r io.Reader, opts ...ReaderOption) *Reader {
	rd := &Reader{
		rdr:    r,
		decBuf: compression.NewSyncDecodeBuffer(),
	}
	for _, opt := range opts {
		opt(rd)
	}
	return rd
}

// Next advances the reader to the next records and returns true if it exists.
// It must not be called again after it returned false.
func (r *Reader) Next() bool {
	for {
		err := r.nextNew()
		if err == nil {
			return true
		}

		if errors.Is(err, io.EOF) {
			// The last WAL segment record shouldn't be torn (should be full or last).
			// The last record would be torn after a crash just before
			// the last record part could be persisted to disk.
			if !r.lenient && (r.curRecTyp == recFirst || r.curRecTyp == recMiddle) {
				r.err = errors.New("last record is torn")
			}
			return false
		}

		cerr, ok := errors.AsType[*WLCorruptionErr](err)
		if !r.lenient || !ok {
			r.err = err
			return false
		}

		if err := r.skipToNextPage(); err != nil {
			if errors.Is(err, io.EOF) {
				r.corruptionsSkipped++
			} else {
				r.err = fmt.Errorf("corruption recovery failed: %w, corruption error: %w", err, cerr)
			}
			return false
		}
		// Position is reliable, just retry from here.
		r.corruptionsSkipped++
	}
}

func (r *Reader) nextNew() (err error) {
	// We have to use r.buf since allocating byte arrays here fails escape
	// analysis and ends up on the heap, even though it seemingly should not.
	hdr := r.buf[:recordHeaderSize]
	buf := r.buf[recordHeaderSize:]

	r.precomprBuf = r.precomprBuf[:0]

	i := 0
	for {
		if _, err = io.ReadFull(r.rdr, hdr[:1]); err != nil {
			return fmt.Errorf("read first header byte: %w", err)
		}
		r.total++
		r.curRecTyp = recTypeFromHeader(hdr[0])

		compr := compression.None
		if hdr[0]&snappyMask == snappyMask {
			compr = compression.Snappy
		} else if hdr[0]&zstdMask == zstdMask {
			compr = compression.Zstd
		}

		// Gobble up zero bytes.
		if r.curRecTyp == recPageTerm {
			// recPageTerm is a single byte that indicates the rest of the page is padded.
			// If it's the first byte in a page, buf is too small and
			// needs to be resized to fit pageSize-1 bytes.
			buf = r.buf[1:]

			// We are pedantic and check whether the zeros are actually up to a page boundary.
			// It's not strictly necessary but may catch sketchy state early.
			k := pageSize - (r.total % pageSize)
			if k == pageSize {
				continue // Initial 0 byte was last page byte.
			}
			n, err := io.ReadFull(r.rdr, buf[:k])
			if err != nil {
				return fmt.Errorf("read remaining zeros: %w", err)
			}
			r.total += int64(n)

			for _, c := range buf[:k] {
				if c != 0 {
					return r.WrapWLCorruptionErr(errors.New("unexpected non-zero byte in padded page"))
				}
			}
			continue
		}
		n, err := io.ReadFull(r.rdr, hdr[1:])
		if err != nil {
			return fmt.Errorf("read remaining header: %w", err)
		}
		r.total += int64(n)

		var (
			length = binary.BigEndian.Uint16(hdr[1:])
			crc    = binary.BigEndian.Uint32(hdr[3:])
		)
		if length > pageSize-recordHeaderSize {
			return r.WrapWLCorruptionErr(fmt.Errorf("invalid record size %d", length))
		}
		n, err = io.ReadFull(r.rdr, buf[:length])
		if err != nil {
			return fmt.Errorf("read record data: %w", err)
		}
		r.total += int64(n)

		if c := crc32.Checksum(buf[:length], castagnoliTable); c != crc {
			return r.WrapWLCorruptionErr(fmt.Errorf("unexpected checksum %x, expected %x", c, crc))
		}
		action, err := validateRecord(r.curRecTyp, i)
		if action != acceptRec {
			if !r.lenient {
				return r.WrapWLCorruptionErr(err)
			}
			r.corruptionsSkipped++
			r.precomprBuf = r.precomprBuf[:0]
			i = 0
			if action != resetRec {
				continue
			}
		}

		r.precomprBuf = append(r.precomprBuf, buf[:length]...)
		if r.curRecTyp == recLast || r.curRecTyp == recFull {
			r.rec, err = compression.Decode(compr, r.precomprBuf, r.decBuf)
			// Decompression errors may come from corrupted or inconsistent compression
			// bits in the record header, or from a bug in the decompression layer.
			// Not skipped in lenient mode for now as this is rare in practice.
			return err
		}

		// Only increment i for non-zero records since we use it
		// to determine valid content record sequences.
		i++
	}
}

// Err returns the last encountered error wrapped in a corruption error.
// If the reader does not allow to infer a segment index and offset, a total
// offset in the reader stream will be provided.
func (r *Reader) Err() error {
	if r.err == nil {
		return nil
	}
	if _, ok := errors.AsType[*WLCorruptionErr](r.err); ok {
		return r.err
	}
	return r.WrapWLCorruptionErr(r.err)
}

// Record returns the current record. The returned byte slice is only
// valid until the next call to Next.
func (r *Reader) Record() []byte {
	return r.rec
}

// Segment returns the current segment being read.
func (r *Reader) Segment() int {
	if b, ok := r.rdr.(*segmentBufReader); ok {
		return b.segs[b.cur].Index()
	}
	return -1
}

// Offset returns the current position of the segment being read.
func (r *Reader) Offset() int64 {
	if b, ok := r.rdr.(*segmentBufReader); ok {
		return int64(b.off)
	}
	return r.total
}

// skipToNextPage discards bytes until the reader is aligned to the next
// page boundary.
func (r *Reader) skipToNextPage() error {
	skip := pageSize - (r.total % pageSize)
	if skip == pageSize {
		return nil
	}

	n, err := io.CopyN(io.Discard, r.rdr, skip)
	r.total += n
	if err != nil {
		return fmt.Errorf("skip to next page: %w", err)
	}
	return nil
}

func (r *Reader) WrapWLCorruptionErr(err error) error {
	if err == nil {
		return nil
	}
	if b, ok := r.rdr.(*segmentBufReader); ok {
		return &WLCorruptionErr{
			Err:     err,
			Dir:     b.segs[b.cur].Dir(),
			Segment: b.segs[b.cur].Index(),
			Offset:  int64(b.off),
		}
	}
	return &WLCorruptionErr{
		Err:     err,
		Segment: -1,
		Offset:  r.total,
	}
}

// CorruptionsSkipped returns the number of corruptions that have been
// skipped so far.
func (r *Reader) CorruptionsSkipped() int64 {
	return r.corruptionsSkipped
}
