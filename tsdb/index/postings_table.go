// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0.

package index

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/encoding"
	"github.com/prometheus/prometheus/tsdb/fileutil"
)

const (
	pagedTableMagic          = "PPOT0002"
	pagedTableHeaderSize     = 28
	defaultPostingsPageLimit = 32
	maxPostingsPageEntries   = 128
	postingsPageTargetBytes  = 64 << 10
)

type (
	pagedEntry struct {
		value  string
		offset uint64
	}
	pageDescriptor struct {
		offset        uint64
		postingsStart uint64
		last          string
		size          uint32
		count         uint32
	}
	// postingsTableBuilder encodes grouped V4 postings pages and their directory.
	// Callers must keep value strings passed to add immutable until finishGroup
	// completes (satisfied by the open temporary postings-offset mmap).
	postingsTableBuilder struct {
		file                   *FileWriter
		start                  uint64
		pos                    uint64
		limit                  int
		target                 int
		entries                []pagedEntry
		valueBytes             int
		name, prefix, previous string
		started                bool
		previousPosting        uint64
		pages                  []pageDescriptor
		groups                 uint32
		directory              encoding.Encbuf
		pageBuf                []byte
	}
)

func newPostingsTableBuilder(f *FileWriter, limit int) (*postingsTableBuilder, error) {
	if limit <= 0 || limit > maxPostingsPageEntries {
		return nil, fmt.Errorf("postings page limit %d outside [1, %d]", limit, maxPostingsPageEntries)
	}
	b := &postingsTableBuilder{
		file:    f,
		start:   f.pos,
		pos:     f.pos,
		limit:   limit,
		target:  postingsPageTargetBytes,
		entries: make([]pagedEntry, 0, limit),
	}
	// Reserve 4 bytes at the front of the directory for the group count patched in finish.
	b.directory.PutBE32(0)
	return b, b.write(make([]byte, pagedTableHeaderSize))
}

func (b *postingsTableBuilder) write(bufs ...[]byte) error {
	err := b.file.Write(bufs...)
	b.pos = b.file.pos
	return err
}

func (b *postingsTableBuilder) add(name, value string, offset uint64) error {
	if uint64(len(value)) > math.MaxUint32-1024 {
		return errors.New("value exceeds page limit")
	}
	if b.started && (offset <= b.previousPosting || offset-b.previousPosting < 8) {
		return errors.New("postings offsets must be increasing and non-overlapping")
	}
	if b.started && (name < b.name || name == b.name && value <= b.previous) {
		return errors.New("keys must be strictly sorted")
	}
	if !b.started || name != b.name {
		if b.started {
			if err := b.finishGroup(); err != nil {
				return err
			}
		}
		b.started = true
		b.name = name
		b.prefix = value[:min(len(value), 64<<10)]
	} else {
		n := min(len(b.prefix), len(value))
		i := 0
		for i < n && b.prefix[i] == value[i] {
			i++
		}
		b.prefix = b.prefix[:i]
	}
	if len(b.entries) > 0 && (len(b.entries) >= b.limit || uint64(b.valueBytes)+uint64(len(value))+uint64(12*(len(b.entries)+1)) > uint64(b.target)) {
		if err := b.flush(); err != nil {
			return err
		}
	}
	b.entries = append(b.entries, pagedEntry{value, offset})
	b.valueBytes += len(value)
	b.previous = value
	b.previousPosting = offset
	return nil
}

func (b *postingsTableBuilder) flush() error {
	if len(b.entries) == 0 {
		return nil
	}
	base, high := b.entries[0].offset, b.entries[0].offset
	for _, e := range b.entries {
		base = min(base, e.offset)
		high = max(high, e.offset)
	}
	width := 1
	for width < 8 && high-base > uint64(1)<<(width*8)-1 {
		width *= 2
	}
	n := len(b.entries)
	header := 20 + 4*(n+1) + width*n
	size := uint64(header) + uint64(b.valueBytes) + 4
	if size > math.MaxUint32 || size > uint64(math.MaxInt) {
		return encoding.ErrInvalidSize
	}
	var payload []byte
	if size <= 2*uint64(b.target) {
		b.pageBuf = slices.Grow(b.pageBuf[:0], int(size))[:int(size)]
		payload = b.pageBuf
	} else {
		payload = make([]byte, int(size))
	}
	binary.BigEndian.PutUint32(payload, uint32(n))
	binary.BigEndian.PutUint32(payload[4:], uint32(b.valueBytes))
	binary.BigEndian.PutUint64(payload[8:], base)
	payload[16] = byte(width)
	// Reserved bytes must be explicitly zeroed when reusing b.pageBuf.
	payload[17], payload[18], payload[19] = 0, 0, 0
	at := 0
	for i, e := range b.entries {
		binary.BigEndian.PutUint32(payload[20+4*i:], uint32(at))
		delta := e.offset - base
		start := 20 + 4*(n+1) + i*width
		for j := range width {
			payload[start+j] = byte(delta >> ((width - 1 - j) * 8))
		}
		at += copy(payload[header+at:], e.value)
	}
	binary.BigEndian.PutUint32(payload[20+4*n:], uint32(at))
	binary.BigEndian.PutUint32(payload[len(payload)-4:], crc32.Checksum(payload[:len(payload)-4], castagnoliTable))
	d := pageDescriptor{
		offset:        b.pos,
		postingsStart: base,
		last:          b.entries[n-1].value,
		size:          uint32(len(payload)),
		count:         uint32(n),
	}
	if err := b.write(payload); err != nil {
		return err
	}
	b.pages = append(b.pages, d)
	clear(b.entries)
	b.entries = b.entries[:0]
	b.valueBytes = 0
	return nil
}

func (b *postingsTableBuilder) finishGroup() error {
	if err := b.flush(); err != nil {
		return err
	}
	prefix := b.prefix
	if len(b.pages) == 1 {
		prefix = ""
	}
	b.directory.PutUvarintStr(b.name)
	b.directory.PutUvarintStr(prefix)
	b.directory.PutBE32(uint32(len(b.pages)))
	for _, p := range b.pages {
		b.directory.PutBE64(p.offset)
		b.directory.PutBE32(p.size)
		b.directory.PutBE32(p.count)
		b.directory.PutBE64(p.postingsStart)
		if len(b.pages) > 1 {
			b.directory.PutUvarintStr(p.last[len(prefix):])
		} else {
			b.directory.PutUvarintStr("")
		}
	}
	b.groups++
	clear(b.pages)
	b.pages = b.pages[:0]
	b.previous = ""
	return nil
}

func (b *postingsTableBuilder) finish() error {
	if b.started {
		if err := b.finishGroup(); err != nil {
			return err
		}
	}
	binary.BigEndian.PutUint32(b.directory.B[:4], b.groups)
	var crc [4]byte
	binary.BigEndian.PutUint32(crc[:], crc32.Checksum(b.directory.B, castagnoliTable))
	off := b.pos
	dirLen := uint64(len(b.directory.B)) + 4
	if err := b.write(b.directory.B, crc[:]); err != nil {
		return err
	}
	header := append([]byte{}, pagedTableMagic...)
	header = binary.BigEndian.AppendUint64(header, off)
	header = binary.BigEndian.AppendUint64(header, dirLen)
	header = binary.BigEndian.AppendUint32(header, crc32.Checksum(header, castagnoliTable))
	return b.file.WriteAt(header, b.start)
}

// The directory is read eagerly; immutable value pages are validated on first use.
// Returned strings borrow the reader's ByteSlice and share its lifetime.
type pagedPostingsTable struct {
	bs                   ByteSlice
	start, postingsStart uint64
	groups               map[string]*postingsGroup
}

type postingsGroup struct {
	prefix string
	count  int
	pages  []postingsPage
}

type postingsPage struct {
	offset                     uint64
	postingsStart, postingsEnd uint64
	size                       uint32
	count                      int
	end                        string
	once                       sync.Once
	err                        error
	starts, deltas, data       []byte
	base                       uint64
	width                      int
}

func checkedRange(bs ByteSlice, off, size uint64) ([]byte, error) {
	if off > uint64(bs.Len()) || size > uint64(bs.Len())-off {
		return nil, encoding.ErrInvalidSize
	}
	return bs.Range(int(off), int(off+size)), nil
}

func readPagedPostingsTable(bs ByteSlice, start, end, postingsStart uint64) (*pagedPostingsTable, error) {
	h, err := checkedRange(bs, start, pagedTableHeaderSize)
	if err != nil {
		return nil, err
	}
	if string(h[:8]) != pagedTableMagic || crc32.Checksum(h[:24], castagnoliTable) != binary.BigEndian.Uint32(h[24:]) {
		return nil, errors.New("invalid paged postings header")
	}
	off, size := binary.BigEndian.Uint64(h[8:]), binary.BigEndian.Uint64(h[16:])
	if off < start+pagedTableHeaderSize || off > end || size < 8 || size > end-off {
		return nil, encoding.ErrInvalidSize
	}
	root, err := checkedRange(bs, off, size)
	if err != nil {
		return nil, err
	}
	if crc32.Checksum(root[:len(root)-4], castagnoliTable) != binary.BigEndian.Uint32(root[len(root)-4:]) {
		return nil, encoding.ErrInvalidChecksum
	}
	d := encoding.Decbuf{B: root[:len(root)-4]}
	n := d.Be32()
	if uint64(n) > uint64(d.Len())/31 {
		return nil, encoding.ErrInvalidSize
	}
	r := &pagedPostingsTable{bs: bs, start: start, postingsStart: postingsStart, groups: make(map[string]*postingsGroup)}
	previous := ""
	nextPage := start + pagedTableHeaderSize
	var total uint64
	var previousPage *postingsPage
	for i := range n {
		// Copy label name once per group so Reader.LabelNames stays valid after Close;
		// internal prefix and fence strings borrow bs.
		name := d.UvarintStr()
		prefix := yoloString(d.UvarintBytes())
		np := d.Be32()
		if d.Err() != nil || len(prefix) > 64<<10 || np == 0 || uint64(np) > uint64(d.Len())/25 || i > 0 && name <= previous {
			return nil, errors.New("invalid postings group")
		}
		previous = name
		g := &postingsGroup{prefix: prefix, pages: make([]postingsPage, np)}
		lastEnd := ""
		for j := range np {
			po, ps, count := d.Be64(), d.Be32(), d.Be32()
			firstPosting := d.Be64()
			fence := yoloString(d.UvarintBytes())
			if d.Err() != nil || po != nextPage || po > off || uint64(ps) > off-po || ps < 33 || count == 0 || count > maxPostingsPageEntries || j > 0 && fence <= lastEnd {
				return nil, errors.New("invalid postings page descriptor")
			}
			if uint64(g.count)+uint64(count) > uint64(math.MaxInt) {
				return nil, encoding.ErrInvalidSize
			}
			g.count += int(count)
			total += uint64(count)
			if total > math.MaxUint32 {
				return nil, errors.New("too many postings entries")
			}
			if firstPosting < postingsStart || firstPosting > start || uint64(count)*8 > start-firstPosting {
				return nil, errors.New("invalid postings page bounds")
			}
			if previousPage != nil {
				if firstPosting <= previousPage.postingsStart || firstPosting-previousPage.postingsStart < uint64(previousPage.count)*8 {
					return nil, errors.New("invalid postings page bounds")
				}
				previousPage.postingsEnd = firstPosting
			}
			p := &g.pages[j]
			p.offset = po
			p.size = ps
			p.count = int(count)
			p.end = fence
			p.postingsStart = firstPosting
			p.postingsEnd = start
			previousPage = p
			nextPage = po + uint64(ps)
			lastEnd = fence
		}
		if np == 1 && (prefix != "" || lastEnd != "") {
			return nil, errors.New("invalid single-page routing")
		}
		r.groups[name] = g
	}
	if d.Err() != nil || d.Len() != 0 || nextPage != off {
		return nil, errors.New("invalid postings directory")
	}
	return r, nil
}

func (r *pagedPostingsTable) load(g *postingsGroup, page int) (*postingsPage, error) {
	p := &g.pages[page]
	p.once.Do(func() { r.loadPage(g, p, page) })
	return p, p.err
}

func (r *pagedPostingsTable) loadPage(g *postingsGroup, p *postingsPage, page int) {
	b, err := checkedRange(r.bs, p.offset, uint64(p.size))
	if err != nil {
		p.err = err
		return
	}
	if crc32.Checksum(b[:len(b)-4], castagnoliTable) != binary.BigEndian.Uint32(b[len(b)-4:]) {
		p.err = encoding.ErrInvalidChecksum
		return
	}
	n, nb := uint64(binary.BigEndian.Uint32(b)), uint64(binary.BigEndian.Uint32(b[4:]))
	width := uint64(b[16])
	if n != uint64(p.count) || width != 1 && width != 2 && width != 4 && width != 8 || b[17] != 0 || b[18] != 0 || b[19] != 0 {
		p.err = errors.New("invalid postings page header")
		return
	}
	end := 20 + 4*(n+1) + width*n
	if end+nb+4 != uint64(len(b)) {
		p.err = encoding.ErrInvalidSize
		return
	}
	p.base = binary.BigEndian.Uint64(b[8:])
	p.width = int(width)
	p.starts = b[20 : 20+4*(n+1)]
	p.deltas = b[20+4*(n+1) : end]
	p.data = b[end : end+nb]
	starts, data := p.starts, p.data
	nb32 := uint32(nb)
	if binary.BigEndian.Uint32(starts) != 0 || binary.BigEndian.Uint32(starts[4*p.count:]) != nb32 {
		p.err = errors.New("invalid postings value offsets")
		return
	}
	// Validate offsets, common prefix, and strict value ordering in one pass
	// so starts are decoded once and g.prefix is not re-compared across entries.
	startOff := binary.BigEndian.Uint32(starts[4:])
	if startOff > nb32 {
		p.err = errors.New("invalid postings value offsets")
		return
	}
	prefix := g.prefix
	prefixLen := len(prefix)
	firstSuffix := yoloString(data[:startOff])
	if prefixLen > 0 {
		if len(firstSuffix) < prefixLen || firstSuffix[:prefixLen] != prefix {
			p.err = errors.New("unsorted postings values")
			return
		}
		firstSuffix = firstSuffix[prefixLen:]
	}
	prevSuffix := firstSuffix
	if prefixLen > 0 {
		for i := 1; i < p.count; i++ {
			endOff := binary.BigEndian.Uint32(starts[4*(i+1):])
			if endOff > nb32 || endOff < startOff {
				p.err = errors.New("invalid postings value offsets")
				return
			}
			value := yoloString(data[startOff:endOff])
			startOff = endOff
			if len(value) < prefixLen || value[:prefixLen] != prefix {
				p.err = errors.New("unsorted postings values")
				return
			}
			suffix := value[prefixLen:]
			if suffix <= prevSuffix {
				p.err = errors.New("unsorted postings values")
				return
			}
			prevSuffix = suffix
		}
	} else {
		for i := 1; i < p.count; i++ {
			endOff := binary.BigEndian.Uint32(starts[4*(i+1):])
			if endOff > nb32 || endOff < startOff {
				p.err = errors.New("invalid postings value offsets")
				return
			}
			value := yoloString(data[startOff:endOff])
			startOff = endOff
			if value <= prevSuffix {
				p.err = errors.New("unsorted postings values")
				return
			}
			prevSuffix = value
		}
	}
	if p.base != p.postingsStart {
		p.err = errors.New("postings offsets do not match page bounds")
		return
	}
	if p.postingsEnd < p.base || p.postingsEnd-p.base < 8 {
		p.err = errors.New("postings offset outside postings section")
		return
	}
	if err := validatePostingsDeltas(p.deltas, p.count, p.width, p.postingsEnd-8-p.base); err != nil {
		p.err = err
		return
	}
	if len(g.pages) > 1 && (prevSuffix != p.end || page > 0 && firstSuffix <= g.pages[page-1].end) {
		p.err = errors.New("postings page does not match routing")
		return
	}
}

// validatePostingsDeltas checks that deltas start at zero, advance by at least
// 8 bytes per entry, and stay within maxDelta. Because deltas are strictly
// increasing, checking the final delta against maxDelta bounds every entry.
func validatePostingsDeltas(deltas []byte, count, width int, maxDelta uint64) error {
	var prev uint64
	switch width {
	case 1:
		if deltas[0] != 0 {
			return errors.New("postings offsets do not match page bounds")
		}
		for i := 1; i < count; i++ {
			d := uint64(deltas[i])
			if d <= prev || d-prev < 8 {
				return errors.New("postings offsets do not match page bounds")
			}
			prev = d
		}
	case 2:
		if binary.BigEndian.Uint16(deltas) != 0 {
			return errors.New("postings offsets do not match page bounds")
		}
		for i := 1; i < count; i++ {
			d := uint64(binary.BigEndian.Uint16(deltas[2*i:]))
			if d <= prev || d-prev < 8 {
				return errors.New("postings offsets do not match page bounds")
			}
			prev = d
		}
	case 4:
		if binary.BigEndian.Uint32(deltas) != 0 {
			return errors.New("postings offsets do not match page bounds")
		}
		for i := 1; i < count; i++ {
			d := uint64(binary.BigEndian.Uint32(deltas[4*i:]))
			if d <= prev || d-prev < 8 {
				return errors.New("postings offsets do not match page bounds")
			}
			prev = d
		}
	default:
		if binary.BigEndian.Uint64(deltas) != 0 {
			return errors.New("postings offsets do not match page bounds")
		}
		for i := 1; i < count; i++ {
			d := binary.BigEndian.Uint64(deltas[8*i:])
			if d <= prev || d-prev < 8 {
				return errors.New("postings offsets do not match page bounds")
			}
			prev = d
		}
	}
	if prev > maxDelta {
		return errors.New("postings offset outside postings section")
	}
	return nil
}

func (p *postingsPage) valueBytes(i int) []byte {
	a, b := binary.BigEndian.Uint32(p.starts[4*i:]), binary.BigEndian.Uint32(p.starts[4*(i+1):])
	return p.data[a:b]
}

func (p *postingsPage) value(i int) string {
	return yoloString(p.valueBytes(i))
}

func (p *postingsPage) delta(i int) uint64 {
	b := p.deltas[i*p.width:]
	switch p.width {
	case 1:
		return uint64(b[0])
	case 2:
		return uint64(binary.BigEndian.Uint16(b))
	case 4:
		return uint64(binary.BigEndian.Uint32(b))
	default:
		return binary.BigEndian.Uint64(b)
	}
}

func (p *postingsPage) postingsBound(i int) uint64 {
	if i+1 < p.count {
		return p.base + p.delta(i+1)
	}
	return p.postingsEnd
}

func (r *pagedPostingsTable) lookup(g *postingsGroup, value string) (uint64, uint64, bool, error) {
	page := 0
	if len(g.pages) > 1 {
		if !strings.HasPrefix(value, g.prefix) {
			return 0, 0, false, nil
		}
		suffix := value[len(g.prefix):]
		page = sort.Search(len(g.pages), func(i int) bool { return g.pages[i].end >= suffix })
		if page == len(g.pages) {
			return 0, 0, false, nil
		}
	}
	p, err := r.load(g, page)
	if err != nil {
		return 0, 0, false, err
	}
	i := sort.Search(p.count, func(i int) bool { return p.value(i) >= value })
	if i == p.count || p.value(i) != value {
		return 0, 0, false, nil
	}
	return p.base + p.delta(i), p.postingsBound(i), true, nil
}

func (r *pagedPostingsTable) traverseBytes(ctx context.Context, name string, f func([]byte, uint64, uint64, int) (bool, error)) error {
	g := r.groups[name]
	if g == nil {
		return ctx.Err()
	}
	for pi := range g.pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := r.load(g, pi)
		if err != nil {
			return err
		}
		for i := range p.count {
			if err := ctx.Err(); err != nil {
				return err
			}
			pos := p.offset + 20 + uint64(4*i) - r.start
			ok, err := f(p.valueBytes(i), p.base+p.delta(i), p.postingsBound(i), int(pos))
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}
	}
	return nil
}

func (r *pagedPostingsTable) traverse(ctx context.Context, name string, f func(string, uint64, uint64, int) (bool, error)) error {
	return r.traverseBytes(ctx, name, func(value []byte, off, bound uint64, pos int) (bool, error) {
		return f(yoloString(value), off, bound, pos)
	})
}

func (w *Writer) writePagedPostingsOffsetTable() error {
	if w.cntPO > math.MaxUint32 {
		return errors.New("too many postings entries")
	}
	if err := w.fPO.Flush(); err != nil {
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
	b, err := newPostingsTableBuilder(w.f, w.postingsPageLimit)
	if err != nil {
		return err
	}
	d := encoding.NewDecbufRaw(realByteSlice(f.Bytes()), int(w.fPO.pos))
	for range w.cntPO {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if d.Uvarint() != 2 {
			return errors.New("invalid temporary postings key")
		}
		name, value := yoloString(d.UvarintBytes()), yoloString(d.UvarintBytes())
		offset := d.Uvarint64()
		if d.Err() != nil {
			return d.Err()
		}
		if offset > math.MaxUint64-w.postingsStart {
			return encoding.ErrInvalidSize
		}
		if err := b.add(name, value, offset+w.postingsStart); err != nil {
			return err
		}
	}
	if d.Err() != nil || d.Len() != 0 {
		return errors.New("invalid temporary postings table")
	}
	if err := b.finish(); err != nil {
		return err
	}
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
	return nil
}

// SymbolDecbuf keeps the legacy symbol payload and count, widening only its length.
func symbolDecbuf(bs ByteSlice, version, off int) encoding.Decbuf {
	if version != FormatV4 {
		return encoding.NewDecbufAt(bs, off, castagnoliTable)
	}
	if off < 0 {
		return encoding.Decbuf{E: encoding.ErrInvalidSize}
	}
	header, err := checkedRange(bs, uint64(off), 8)
	if err != nil {
		return encoding.Decbuf{E: err}
	}
	size := binary.BigEndian.Uint64(header)
	if size < 4 || size > uint64(bs.Len())-uint64(off)-8 || uint64(bs.Len())-uint64(off)-8-size < 4 {
		return encoding.Decbuf{E: encoding.ErrInvalidSize}
	}
	b, err := checkedRange(bs, uint64(off)+8, size+4)
	if err != nil {
		return encoding.Decbuf{E: err}
	}
	if crc32.Checksum(b[:len(b)-4], castagnoliTable) != binary.BigEndian.Uint32(b[len(b)-4:]) {
		return encoding.Decbuf{E: encoding.ErrInvalidChecksum}
	}
	return encoding.Decbuf{B: b[:len(b)-4]}
}

func (r *Reader) pagedLabelValues(ctx context.Context, name string, hints *storage.LabelHints) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := r.paged.groups[name]
	if g == nil {
		return nil, nil
	}
	startAfter := ""
	limit := 0
	if hints != nil {
		startAfter = hints.StartAfter
		limit = hints.Limit
	}
	startPage := 0
	if startAfter != "" && len(g.pages) > 1 {
		switch {
		case strings.HasPrefix(startAfter, g.prefix):
			suffix := startAfter[len(g.prefix):]
			startPage = sort.Search(len(g.pages), func(i int) bool { return g.pages[i].end > suffix })
			if startPage == len(g.pages) {
				return nil, nil
			}
		case startAfter > g.prefix:
			return nil, nil
		default:
			// Every value in this group starts with g.prefix and is greater than startAfter.
			startAfter = ""
		}
	}
	var count int
	switch {
	case limit > 0:
		count = min(g.count, limit)
	case startPage > 0:
		for pi := startPage; pi < len(g.pages); pi++ {
			count += g.pages[pi].count
		}
	default:
		count = g.count
	}
	values := make([]string, 0, count)
	for pi := startPage; pi < len(g.pages); pi++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := &g.pages[pi]
		p.once.Do(func() { r.paged.loadPage(g, p, pi) })
		if p.err != nil {
			return nil, p.err
		}
		startIdx := 0
		if startAfter != "" && pi == startPage {
			startIdx = sort.Search(p.count, func(i int) bool { return p.value(i) > startAfter })
		}
		endIdx := p.count
		if limit > 0 {
			// Bound the remaining count before adding startIdx, since
			// startIdx+limit can overflow for near-MaxInt limits.
			remaining := limit - len(values)
			endIdx = startIdx + min(remaining, p.count-startIdx)
		}
		if startIdx < endIdx {
			starts, data := p.starts, p.data
			start := binary.BigEndian.Uint32(starts[4*startIdx:])
			for i := startIdx; i < endIdx; i++ {
				end := binary.BigEndian.Uint32(starts[4*(i+1):])
				values = append(values, yoloString(data[start:end]))
				start = end
			}
		}
		if limit > 0 && len(values) == limit {
			break
		}
	}
	return values, nil
}

type pagedPostingsSpan struct {
	off, end uint64
}

func (r *Reader) pagedPostingsDecbuf(off, end uint64) encoding.Decbuf {
	if off < r.toc.Postings || off > end || end > r.toc.PostingsTable || end-off < 8 {
		return encoding.Decbuf{E: encoding.ErrInvalidSize}
	}
	h, err := checkedRange(r.b, off, 4)
	if err != nil {
		return encoding.Decbuf{E: err}
	}
	if uint64(binary.BigEndian.Uint32(h)) > end-off-8 {
		return encoding.Decbuf{E: encoding.ErrInvalidSize}
	}
	return encoding.NewDecbufAt(r.b, int(off), castagnoliTable)
}

func (r *Reader) decodePagedPostings(off, end uint64) (Postings, error) {
	d := r.pagedPostingsDecbuf(off, end)
	if d.Err() != nil {
		return nil, d.Err()
	}
	_, p, err := r.dec.DecodePostings(d)
	return p, err
}

func (r *Reader) pagedPostings(ctx context.Context, name string, values ...string) (Postings, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := r.paged.groups[name]
	if g == nil || len(values) == 0 {
		return EmptyPostings(), nil
	}
	if len(values) == 1 {
		off, end, found, err := r.paged.lookup(g, values[0])
		if err != nil {
			return nil, err
		}
		if !found {
			return EmptyPostings(), nil
		}
		p, err := r.decodePagedPostings(off, end)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return p, nil
	}
	slices.Sort(values)
	result := make([]Postings, 0, len(values))
	for i, value := range values {
		if i > 0 && value == values[i-1] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		off, end, found, err := r.paged.lookup(g, value)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		p, err := r.decodePagedPostings(off, end)
		if err != nil {
			return nil, err
		}
		result = append(result, p)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return Merge(ctx, result...), nil
}

func (r *Reader) pagedPostingsMatching(ctx context.Context, name string, match func(string) bool) Postings {
	g := r.paged.groups[name]
	if g == nil {
		if err := ctx.Err(); err != nil {
			return ErrPostings(err)
		}
		return EmptyPostings()
	}
	if match == nil {
		its := make([]Postings, 0, g.count)
		err := r.paged.traverse(ctx, name, func(_ string, offset, end uint64, _ int) (bool, error) {
			p, err := r.decodePagedPostings(offset, end)
			if err != nil {
				return false, err
			}
			its = append(its, p)
			return true, nil
		})
		if err != nil {
			return ErrPostings(err)
		}
		return Merge(ctx, its...)
	}

	var first [32]pagedPostingsSpan
	nFirst := 0
	var restBuf [16][]pagedPostingsSpan
	rest := restBuf[:0]
	err := r.paged.traverse(ctx, name, func(value string, offset, end uint64, _ int) (bool, error) {
		if !match(value) {
			return true, nil
		}
		span := pagedPostingsSpan{off: offset, end: end}
		if nFirst < len(first) {
			first[nFirst] = span
			nFirst++
			return true, nil
		}
		if len(rest) == 0 || len(rest[len(rest)-1]) == cap(rest[len(rest)-1]) {
			rest = append(rest, make([]pagedPostingsSpan, 0, len(first)<<(len(rest)+1)))
		}
		rest[len(rest)-1] = append(rest[len(rest)-1], span)
		return true, nil
	})
	if err != nil {
		return ErrPostings(err)
	}
	if err := ctx.Err(); err != nil {
		return ErrPostings(err)
	}
	n := nFirst
	for _, c := range rest {
		n += len(c)
	}
	its := make([]Postings, 0, n)
	for k := -1; k < len(rest); k++ {
		spans := first[:nFirst]
		if k >= 0 {
			spans = rest[k]
		}
		for _, span := range spans {
			if err := ctx.Err(); err != nil {
				return ErrPostings(err)
			}
			p, err := r.decodePagedPostings(span.off, span.end)
			if err != nil {
				return ErrPostings(err)
			}
			its = append(its, p)
		}
	}
	if err := ctx.Err(); err != nil {
		return ErrPostings(err)
	}
	return Merge(ctx, its...)
}
