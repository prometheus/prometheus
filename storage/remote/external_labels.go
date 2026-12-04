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

package remote

import (
	"errors"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/prompb"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/schema"
)

var (
	errLabelsNotEqual = errors.New("labels not equal")
	externalHashSep   = [1]byte{0xff}
)

// relabelConfigsAreFilterOnly reports whether every relabel rule can only keep
// or drop a series without modifying, adding, or deleting any labels.
func relabelConfigsAreFilterOnly(cfgs []*relabel.Config) bool {
	for _, cfg := range cfgs {
		switch cfg.Action {
		case relabel.Keep, relabel.Drop, relabel.KeepEqual, relabel.DropEqual:
		default:
			return false
		}
	}
	return true
}

// externalLabelValue returns the value of name in externalLabels, which must be
// sorted by Name with unique names, or "" if absent.
func externalLabelValue(externalLabels []labels.Label, name string) string {
	for _, el := range externalLabels {
		if el.Name == name {
			return el.Value
		}
		if el.Name > name {
			return ""
		}
	}
	return ""
}

// labelValueWithExternal returns the effective value of name after merging
// externalLabels into lbls, where a non-empty label in lbls wins.
func labelValueWithExternal(lbls labels.Labels, externalLabels []labels.Label, name string) string {
	if v := lbls.Get(name); v != "" {
		return v
	}
	return externalLabelValue(externalLabels, name)
}

// metadataFromLabelsWithExternal extracts schema metadata from lbls with
// fallback to externalLabels when a metadata label is absent in lbls.
func metadataFromLabelsWithExternal(lbls labels.Labels, externalLabels []labels.Label) schema.Metadata {
	if len(externalLabels) == 0 {
		return schema.NewMetadataFromLabels(lbls)
	}
	typ := model.MetricTypeUnknown
	if got := model.MetricType(labelValueWithExternal(lbls, externalLabels, model.MetricTypeLabel)); schema.IsValidMetricType(got) {
		typ = got
	}
	return schema.Metadata{
		Name: labelValueWithExternal(lbls, externalLabels, model.MetricNameLabel),
		Type: typ,
		Unit: labelValueWithExternal(lbls, externalLabels, model.MetricUnitLabel),
	}
}

// fromLabelsWithExternal transforms lbls merged with externalLabels into prompb
// labels without allocating a merged labels.Labels. externalLabels must be
// sorted by Name with unique names; non-empty series labels take precedence.
func fromLabelsWithExternal(lbls labels.Labels, externalLabels []labels.Label, buf []prompb.Label) []prompb.Label {
	if len(externalLabels) == 0 {
		return prompb.FromLabels(lbls, buf)
	}
	result := buf[:0]
	ei := 0
	lbls.Range(func(l labels.Label) {
		for ei < len(externalLabels) && externalLabels[ei].Name < l.Name {
			if externalLabels[ei].Value != "" {
				result = append(result, prompb.Label{
					Name:  externalLabels[ei].Name,
					Value: externalLabels[ei].Value,
				})
			}
			ei++
		}
		if ei < len(externalLabels) && externalLabels[ei].Name == l.Name {
			if l.Value != "" {
				result = append(result, prompb.Label{Name: l.Name, Value: l.Value})
			} else if externalLabels[ei].Value != "" {
				result = append(result, prompb.Label{Name: externalLabels[ei].Name, Value: externalLabels[ei].Value})
			}
			ei++
			return
		}
		result = append(result, prompb.Label{Name: l.Name, Value: l.Value})
	})
	for ; ei < len(externalLabels); ei++ {
		if externalLabels[ei].Value != "" {
			result = append(result, prompb.Label{
				Name:  externalLabels[ei].Name,
				Value: externalLabels[ei].Value,
			})
		}
	}
	return result
}

// externalLabelSymbols lazily caches PRW 2.0 symbol references for external
// labels within a single batch so overridden or unused external labels never
// enter the symbol table, while reused external labels avoid repeated map lookups.
type externalLabelSymbols struct {
	labels []labels.Label
	inline [8][2]uint32
	refs   [][2]uint32
}

func (e *externalLabelSymbols) init(externalLabels []labels.Label) {
	e.labels = externalLabels
	if len(externalLabels) == 0 {
		e.refs = nil
		return
	}
	if len(externalLabels) <= len(e.inline) {
		e.refs = e.inline[:len(externalLabels)]
	} else {
		e.refs = make([][2]uint32, len(externalLabels))
	}
}

func (e *externalLabelSymbols) symbolizeLabels(symbolTable *writev2.SymbolsTable, lbls labels.Labels, buf []uint32) []uint32 {
	if len(e.labels) == 0 {
		return symbolTable.SymbolizeLabels(lbls, buf)
	}
	result := buf[:0]
	ei := 0
	emitExternal := func(idx int) {
		el := e.labels[idx]
		if el.Value == "" {
			return
		}
		r := &e.refs[idx]
		// Empty string is symbol ref 0 in writev2.SymbolsTable, so any
		// non-empty external label value has a non-zero symbol ref once cached.
		if r[1] == 0 {
			r[0] = symbolTable.Symbolize(el.Name)
			r[1] = symbolTable.Symbolize(el.Value)
		}
		result = append(result, r[0], r[1])
	}
	lbls.Range(func(l labels.Label) {
		for ei < len(e.labels) && e.labels[ei].Name < l.Name {
			emitExternal(ei)
			ei++
		}
		if ei < len(e.labels) && e.labels[ei].Name == l.Name {
			if l.Value != "" {
				result = append(result, symbolTable.Symbolize(l.Name), symbolTable.Symbolize(l.Value))
			} else {
				emitExternal(ei)
			}
			ei++
			return
		}
		result = append(result, symbolTable.Symbolize(l.Name), symbolTable.Symbolize(l.Value))
	})
	for ; ei < len(e.labels); ei++ {
		emitExternal(ei)
	}
	return result
}

// hashWithExternal returns a hash of lbls merged with externalLabels for
// batch-local exemplar coalescing.
func hashWithExternal(lbls labels.Labels, externalLabels []labels.Label) uint64 {
	if len(externalLabels) == 0 {
		return lbls.Hash()
	}
	var d xxhash.Digest
	d.Reset()
	ei := 0
	writeLabel := func(name, val string) {
		_, _ = d.WriteString(name)
		_, _ = d.Write(externalHashSep[:])
		_, _ = d.WriteString(val)
		_, _ = d.Write(externalHashSep[:])
	}
	lbls.Range(func(l labels.Label) {
		for ei < len(externalLabels) && externalLabels[ei].Name < l.Name {
			if externalLabels[ei].Value != "" {
				writeLabel(externalLabels[ei].Name, externalLabels[ei].Value)
			}
			ei++
		}
		if ei < len(externalLabels) && externalLabels[ei].Name == l.Name {
			if l.Value != "" {
				writeLabel(l.Name, l.Value)
			} else if externalLabels[ei].Value != "" {
				writeLabel(externalLabels[ei].Name, externalLabels[ei].Value)
			}
			ei++
			return
		}
		if l.Value != "" {
			writeLabel(l.Name, l.Value)
		}
	})
	for ; ei < len(externalLabels); ei++ {
		if externalLabels[ei].Value != "" {
			writeLabel(externalLabels[ei].Name, externalLabels[ei].Value)
		}
	}
	return d.Sum64()
}

// equalWithExternal reports whether lbls a and b produce identical label sets
// after merging externalLabels (where non-empty series labels win).
func equalWithExternal(a, b labels.Labels, externalLabels []labels.Label) bool {
	if labels.Equal(a, b) {
		return true
	}
	if len(externalLabels) == 0 {
		return false
	}
	if a.Validate(func(l labels.Label) error {
		if l.Value == "" {
			return nil
		}
		if labelValueWithExternal(b, externalLabels, l.Name) != l.Value {
			return errLabelsNotEqual
		}
		return nil
	}) != nil {
		return false
	}
	return b.Validate(func(l labels.Label) error {
		if l.Value == "" {
			return nil
		}
		if labelValueWithExternal(a, externalLabels, l.Name) != l.Value {
			return errLabelsNotEqual
		}
		return nil
	}) == nil
}
