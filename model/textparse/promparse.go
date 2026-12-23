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

//go:generate golex -o=promlex.l.go promlex.l

package textparse

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/schema"
)

type promlexer struct {
	b     []byte
	i     int
	start int
	err   error
	state int
}

type token int

const (
	tInvalid   token = -1
	tEOF       token = 0
	tLinebreak token = iota
	tWhitespace
	tHelp
	tType
	tUnit
	tEOFWord
	tText
	tComment
	tBlank
	tMName
	tQString
	tBraceOpen
	tBraceClose
	tLName
	tLValue
	tComma
	tEqual
	tTimestamp
	tValue
	tStartTimestamp
	tCompOpen
	tCompClose
	tCompCount
	tCompGCount
	tCompSum
	tCompGSum
	tCompSchema
	tCompZeroThreshold
	tCompZeroCount
	tCompNegSpans
	tCompNegBuckets
	tCompPosSpans
	tCompPosBuckets
	tCompBucket
	tCompQuantile
)

func (t token) String() string {
	switch t {
	case tInvalid:
		return "INVALID"
	case tEOF:
		return "EOF"
	case tLinebreak:
		return "LINEBREAK"
	case tWhitespace:
		return "WHITESPACE"
	case tHelp:
		return "HELP"
	case tType:
		return "TYPE"
	case tUnit:
		return "UNIT"
	case tEOFWord:
		return "EOFWORD"
	case tText:
		return "TEXT"
	case tComment:
		return "COMMENT"
	case tBlank:
		return "BLANK"
	case tMName:
		return "MNAME"
	case tQString:
		return "QSTRING"
	case tBraceOpen:
		return "BOPEN"
	case tBraceClose:
		return "BCLOSE"
	case tLName:
		return "LNAME"
	case tLValue:
		return "LVALUE"
	case tEqual:
		return "EQUAL"
	case tComma:
		return "COMMA"
	case tTimestamp:
		return "TIMESTAMP"
	case tValue:
		return "VALUE"
	case tStartTimestamp:
		return "STARTTIMESTAMP"
	case tCompOpen:
		return "COMPOPEN"
	case tCompClose:
		return "COMPCLOSE"
	case tCompCount:
		return "COMPCOUNT"
	case tCompGCount:
		return "COMPGCOUNT"
	case tCompSum:
		return "COMPSUM"
	case tCompGSum:
		return "COMPGSUM"
	case tCompSchema:
		return "COMPSCHEMA"
	case tCompZeroThreshold:
		return "COMPZEROTHRESHOLD"
	case tCompZeroCount:
		return "COMPZEROCOUNT"
	case tCompNegSpans:
		return "COMPNEGSPANS"
	case tCompNegBuckets:
		return "COMPNEGBUCKETS"
	case tCompPosSpans:
		return "COMPPOSPANS"
	case tCompPosBuckets:
		return "COMPPOSBUCKETS"
	case tCompBucket:
		return "COMPBUCKET"
	case tCompQuantile:
		return "COMPQUANTILE"
	}
	return fmt.Sprintf("<invalid: %d>", t)
}

// buf returns the buffer of the current token.
func (l *promlexer) buf() []byte {
	return l.b[l.start:l.i]
}

func (l *promlexer) cur() byte {
	return l.b[l.i]
}

// next advances the promlexer to the next character.
func (l *promlexer) next() byte {
	l.i++
	if l.i >= len(l.b) {
		l.err = io.EOF
		return byte(tEOF)
	}
	// Lex struggles with null bytes. If we are in a label value or help string, where
	// they are allowed, consume them here immediately.
	for l.b[l.i] == 0 && (l.state == sLValue || l.state == sMeta2 || l.state == sComment) {
		l.i++
	}
	return l.b[l.i]
}

func (l *promlexer) Error(es string) {
	l.err = errors.New(es)
}

// PromParser parses samples from a byte slice of samples in the official
// Prometheus text exposition format.
type PromParser struct {
	l       *promlexer
	builder labels.ScratchBuilder
	series  []byte
	text    []byte
	mtype   model.MetricType
	val     float64
	ts      int64
	hasTS   bool
	start   int
	// offsets is a list of offsets into series that describe the positions
	// of the metric name and label names and values for this series.
	// p.offsets[0] is the start character of the metric name.
	// p.offsets[1] is the end of the metric name.
	// Subsequently, p.offsets is a pair of offsets for the positions
	// of the label name and value start and end characters.
	offsets []int

	enableTypeAndUnitLabels bool
}

// NewPromParser returns a new parser of the byte slice.
func NewPromParser(b []byte, st *labels.SymbolTable, enableTypeAndUnitLabels bool) Parser {
	return &PromParser{
		l:                       &promlexer{b: ensureEndsWithNewline(b)},
		builder:                 labels.NewScratchBuilderWithSymbolTable(st, 16),
		enableTypeAndUnitLabels: enableTypeAndUnitLabels,
	}
}

func ensureEndsWithNewline(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] == '\n' {
		return b
	}
	return append(b, '\n')
}

// Series returns the bytes of the series, the timestamp if set, and the value
// of the current sample.
func (p *PromParser) Series() ([]byte, *int64, float64) {
	if p.hasTS {
		return p.series, &p.ts, p.val
	}
	return p.series, nil, p.val
}

// Histogram returns (nil, nil, nil, nil) for now because the Prometheus text
// format does not support sparse histograms yet.
func (*PromParser) Histogram() ([]byte, *int64, *histogram.Histogram, *histogram.FloatHistogram) {
	return nil, nil, nil, nil
}

// Help returns the metric name and help text in the current entry.
// Must only be called after Next returned a help entry.
// The returned byte slices become invalid after the next call to Next.
func (p *PromParser) Help() ([]byte, []byte) {
	m := p.l.b[p.offsets[0]:p.offsets[1]]

	// Replacer causes allocations. Replace only when necessary.
	if bytes.IndexByte(p.text, byte('\\')) >= 0 {
		return m, []byte(helpReplacer.Replace(string(p.text)))
	}
	return m, p.text
}

// Type returns the metric name and type in the current entry.
// Must only be called after Next returned a type entry.
// The returned byte slices become invalid after the next call to Next.
func (p *PromParser) Type() ([]byte, model.MetricType) {
	return p.l.b[p.offsets[0]:p.offsets[1]], p.mtype
}

// Unit returns the metric name and unit in the current entry.
// Must only be called after Next returned a unit entry.
// The returned byte slices become invalid after the next call to Next.
func (*PromParser) Unit() ([]byte, []byte) {
	// The Prometheus format does not have units.
	return nil, nil
}

// Comment returns the text of the current comment.
// Must only be called after Next returned a comment entry.
// The returned byte slice becomes invalid after the next call to Next.
func (p *PromParser) Comment() []byte {
	return p.text
}

// Labels writes the labels of the current sample into the passed labels.
func (p *PromParser) Labels(l *labels.Labels) {
	// Defensive copy in case the following keeps a reference.
	// See https://github.com/prometheus/prometheus/issues/16490
	s := string(p.series)
	p.builder.Reset()
	metricName := unreplace(s[p.offsets[0]-p.start : p.offsets[1]-p.start])

	m := schema.Metadata{
		Name: metricName,
		// NOTE(bwplotka): There is a known case where the type is wrong on a broken exposition
		// (see the TestPromParse windspeed metric). Fixing it would require extra
		// allocs and benchmarks. Since it was always broken, don't fix for now.
		Type: p.mtype,
	}

	if p.enableTypeAndUnitLabels {
		m.AddToLabels(&p.builder)
	} else {
		p.builder.Add(labels.MetricName, metricName)
	}
	for i := 2; i < len(p.offsets); i += 4 {
		a := p.offsets[i] - p.start
		b := p.offsets[i+1] - p.start
		label := unreplace(s[a:b])
		if p.enableTypeAndUnitLabels && !m.IsEmptyFor(label) {
			// Dropping user provided metadata labels, if found in the OM metadata.
			continue
		}
		c := p.offsets[i+2] - p.start
		d := p.offsets[i+3] - p.start
		value := normalizeFloatsInLabelValues(p.mtype, label, unreplace(s[c:d]))
		p.builder.Add(label, value)
	}

	p.builder.Sort()
	*l = p.builder.Labels()
}

// Exemplar implements the Parser interface. However, since the classic
// Prometheus text format does not support exemplars, this implementation simply
// returns false and does nothing else.
func (*PromParser) Exemplar(*exemplar.Exemplar) bool {
	return false
}

// StartTimestamp returns 0 as it's not implemented yet.
// TODO(bwplotka): https://github.com/prometheus/prometheus/issues/12980
func (*PromParser) StartTimestamp() int64 {
	return 0
}

// nextToken returns the next token from the promlexer. It skips over tabs
// and spaces.
func (p *PromParser) nextToken() token {
	for {
		if tok := p.l.Lex(); tok != tWhitespace {
			return tok
		}
	}
}

func (p *PromParser) parseError(exp string, got token) error {
	e := min(len(p.l.b), p.l.i+1)
	return fmt.Errorf("%s, got %q (%q) while parsing: %q", exp, p.l.b[p.l.start:e], got, p.l.b[p.start:e])
}

// Next advances the parser to the next sample.
// It returns (EntryInvalid, io.EOF) if no samples were read.
func (p *PromParser) Next() (Entry, error) {
	for { // In some cases we skip a line and come back here to look at the next line.
		p.start = p.l.i
		p.offsets = p.offsets[:0]

		switch t := p.nextToken(); t { // Note every case either returns or continues.
		case tEOF:
			return EntryInvalid, io.EOF
		case tLinebreak:
			// Allow full blank lines.
			continue

		case tHelp, tType:
			switch t2 := p.nextToken(); t2 {
			case tMName:
				mStart := p.l.start
				mEnd := p.l.i
				if p.l.b[mStart] == '"' && p.l.b[mEnd-1] == '"' {
					mStart++
					mEnd--
				}
				p.offsets = append(p.offsets, mStart, mEnd)
			default:
				return EntryInvalid, p.parseError("expected metric name after "+t.String(), t2)
			}
			switch t2 := p.nextToken(); t2 {
			case tText:
				if len(p.l.buf()) > 1 {
					p.text = p.l.buf()[1:]
				} else {
					p.text = []byte{}
				}
			default:
				return EntryInvalid, fmt.Errorf("expected text in %s, got %v", t.String(), t2.String())
			}
			switch t {
			case tType:
				switch s := yoloString(p.text); s {
				case "counter":
					p.mtype = model.MetricTypeCounter
				case "gauge":
					p.mtype = model.MetricTypeGauge
				case "histogram":
					p.mtype = model.MetricTypeHistogram
				case "summary":
					p.mtype = model.MetricTypeSummary
				case "untyped":
					p.mtype = model.MetricTypeUnknown
				default:
					return EntryInvalid, fmt.Errorf("invalid metric type %q", s)
				}
			case tHelp:
				if !utf8.Valid(p.text) {
					return EntryInvalid, fmt.Errorf("help text %q is not a valid utf8 string", p.text)
				}
			}
			if t := p.nextToken(); t != tLinebreak {
				return EntryInvalid, p.parseError("linebreak expected after metadata", t)
			}
			switch t {
			case tHelp:
				return EntryHelp, nil
			case tType:
				return EntryType, nil
			}
		case tComment:
			p.text = p.l.buf()
			if t := p.nextToken(); t != tLinebreak {
				return EntryInvalid, p.parseError("linebreak expected after comment", t)
			}
			return EntryComment, nil
		case tBraceOpen:
			// We found a brace, so make room for the eventual metric name. If these
			// values aren't updated, then the metric name was not set inside the
			// braces and we can return an error.
			if len(p.offsets) == 0 {
				p.offsets = []int{-1, -1}
			}
			if err := p.parseLVals(); err != nil {
				return EntryInvalid, err
			}

			p.series = p.l.b[p.start:p.l.i]
			return p.parseMetricSuffix(p.nextToken())
		case tMName:
			p.offsets = append(p.offsets, p.start, p.l.i)
			p.series = p.l.b[p.start:p.l.i]
			t2 := p.nextToken()
			// If there's a brace, consume and parse the label values.
			if t2 == tBraceOpen {
				if err := p.parseLVals(); err != nil {
					return EntryInvalid, err
				}
				p.series = p.l.b[p.start:p.l.i]
				t2 = p.nextToken()
			}
			return p.parseMetricSuffix(t2)

		default:
			return EntryInvalid, p.parseError("expected a valid start token", t)
		}
	}
}

// parseLVals parses the contents inside the braces.
func (p *PromParser) parseLVals() error {
	t := p.nextToken()
	for {
		curTStart := p.l.start
		curTI := p.l.i
		var isQString bool
		switch t {
		case tBraceClose:
			return nil
		case tLName:
		case tQString:
			isQString = true
		default:
			return p.parseError("expected label name", t)
		}

		t = p.nextToken()
		// A quoted string followed by a comma or brace is a metric name. Set the
		// offsets and continue processing.
		if isQString && (t == tComma || t == tBraceClose) {
			if p.offsets[0] != -1 || p.offsets[1] != -1 {
				return fmt.Errorf("metric name already set while parsing: %q", p.l.b[p.start:p.l.i])
			}
			p.offsets[0] = curTStart + 1
			p.offsets[1] = curTI - 1
			if t == tBraceClose {
				return nil
			}
			t = p.nextToken()
			continue
		}
		// We have a label name, and it might be quoted.
		if p.l.b[curTStart] == '"' {
			curTStart++
			curTI--
		}
		p.offsets = append(p.offsets, curTStart, curTI)
		if t != tEqual {
			return p.parseError("expected equal", t)
		}
		if t := p.nextToken(); t != tLValue {
			return p.parseError("expected label value", t)
		}
		if !utf8.Valid(p.l.buf()) {
			return fmt.Errorf("invalid UTF-8 label value: %q", p.l.buf())
		}

		// The promlexer ensures the value string is quoted. Strip first
		// and last character.
		p.offsets = append(p.offsets, p.l.start+1, p.l.i-1)

		// Free trailing commas are allowed. NOTE: this allows spaces between label
		// names, unlike in OpenMetrics. It is not clear if this is intended or an
		// accidental bug.
		if t = p.nextToken(); t == tComma {
			t = p.nextToken()
		}
	}
}

// parseMetricSuffix parses the end of the line after the metric name and
// labels. It starts parsing with the provided token.
func (p *PromParser) parseMetricSuffix(t token) (Entry, error) {
	if p.offsets[0] == -1 {
		return EntryInvalid, fmt.Errorf("metric name not set while parsing: %q", p.l.b[p.start:p.l.i])
	}
	if t != tValue {
		return EntryInvalid, p.parseError("expected value after metric", t)
	}
	var err error
	if p.val, err = parseFloat(yoloString(p.l.buf())); err != nil {
		return EntryInvalid, fmt.Errorf("%w while parsing: %q", err, p.l.b[p.start:p.l.i])
	}
	// Ensure canonical NaN value.
	if math.IsNaN(p.val) {
		p.val = math.Float64frombits(value.NormalNaN)
	}
	p.hasTS = false
	switch t := p.nextToken(); t {
	case tLinebreak:
		break
	case tTimestamp:
		p.hasTS = true
		if p.ts, err = strconv.ParseInt(yoloString(p.l.buf()), 10, 64); err != nil {
			return EntryInvalid, fmt.Errorf("%w while parsing: %q", err, p.l.b[p.start:p.l.i])
		}
		if t2 := p.nextToken(); t2 != tLinebreak {
			return EntryInvalid, p.parseError("expected next entry after timestamp", t2)
		}
	default:
		return EntryInvalid, p.parseError("expected timestamp or new record", t)
	}

	return EntrySeries, nil
}

var lvalReplacer = strings.NewReplacer(
	`\"`, "\"",
	`\\`, "\\",
	`\n`, "\n",
)

var helpReplacer = strings.NewReplacer(
	`\\`, "\\",
	`\n`, "\n",
)

func unreplace(s string) string {
	// Replacer causes allocations. Replace only when necessary.
	if strings.IndexByte(s, byte('\\')) >= 0 {
		return lvalReplacer.Replace(s)
	}
	return s
}

func yoloString(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func yoloBytes(b string) []byte {
	return unsafe.Slice(unsafe.StringData(b), len(b))
}

func parseFloat(s string) (float64, error) {
	// Keep to pre-Go 1.13 float formats.
	if strings.ContainsAny(s, "pP_") {
		return 0, errors.New("unsupported character in float")
	}
	return strconv.ParseFloat(s, 64)
}

// parseTimestampMilliseconds converts a decimal seconds string to whole milliseconds,
// truncating sub-millisecond digits. It avoids float64 rounding errors that can drop
// a millisecond from values such as 1.001.
func parseTimestampMilliseconds(s string) int64 {
	neg := false
	i := 0
	if i < len(s) && (s[i] == '-' || s[i] == '+') {
		neg = s[i] == '-'
		i++
	}
	// Cap the exponent far beyond any fractional digit count we can see in s.
	expCap := len(s) + 64
	fracDigits := 0
	digitCount := 0
	dotSeen := false
	expSeen := false
	expNeg := false
	exp := 0
	for j := i; j < len(s); j++ {
		switch c := s[j]; {
		case c >= '0' && c <= '9':
			if expSeen {
				if exp < expCap {
					exp = exp*10 + int(c-'0')
					if exp > expCap {
						exp = expCap
					}
				}
				continue
			}
			digitCount++
			if dotSeen {
				fracDigits++
			}
		case c == '.':
			if !dotSeen && !expSeen {
				dotSeen = true
			}
		case c == 'e' || c == 'E':
			if !expSeen {
				expSeen = true
				if j+1 < len(s) && (s[j+1] == '-' || s[j+1] == '+') {
					expNeg = s[j+1] == '-'
					j++
				}
			}
		}
	}
	if expNeg {
		exp = -exp
	}
	shift := exp - fracDigits + 3
	maxMag := uint64(math.MaxInt64)
	var magnitude uint64
	overflow := false
	if shift >= 0 {
		for j := i; j < len(s); j++ {
			c := s[j]
			if c == 'e' || c == 'E' {
				break
			}
			if c < '0' || c > '9' {
				continue
			}
			if overflow {
				break
			}
			digit := uint64(c - '0')
			if magnitude > (maxMag-digit)/10 {
				overflow = true
				continue
			}
			magnitude = magnitude*10 + digit
		}
		if !overflow && magnitude != 0 {
			if shift > 19 {
				overflow = true
			} else {
				for range shift {
					if magnitude > maxMag/10 {
						overflow = true
						break
					}
					magnitude *= 10
				}
			}
		}
	} else {
		keep := digitCount + shift
		if keep > 0 {
			seen := 0
			for j := i; j < len(s) && seen < keep; j++ {
				c := s[j]
				if c == 'e' || c == 'E' {
					break
				}
				if c < '0' || c > '9' {
					continue
				}
				seen++
				if overflow {
					break
				}
				digit := uint64(c - '0')
				if magnitude > (maxMag-digit)/10 {
					overflow = true
					continue
				}
				magnitude = magnitude*10 + digit
			}
		}
	}
	if overflow || magnitude > maxMag {
		if neg {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	if neg {
		return -int64(magnitude)
	}
	return int64(magnitude)
}
