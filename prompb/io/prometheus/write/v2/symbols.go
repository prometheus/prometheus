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

package writev2

import (
	"fmt"

	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/model/labels"
)

// SymbolsTable implements table for easy symbol use.
// The empty string "" always maps to 0.
type SymbolsTable struct {
	strings    []string
	symbolsMap map[string]uint32
}

// NewSymbolTable returns a symbol table.
func NewSymbolTable() SymbolsTable {
	return SymbolsTable{
		// Note we don't store "" in the map; it is fast-pathed in Symbolize.
		symbolsMap: make(map[string]uint32),
		strings:    []string{""},
	}
}

// Symbolize adds (if not added before) a string to the symbols table,
// while returning its reference number.
func (t *SymbolsTable) Symbolize(str string) uint32 {
	if str == "" {
		return 0
	}
	if ref, ok := t.symbolsMap[str]; ok {
		return ref
	}
	ref := uint32(len(t.strings))
	t.strings = append(t.strings, str)
	t.symbolsMap[str] = ref
	return ref
}

// SymbolizeLabels symbolize Prometheus labels.
func (t *SymbolsTable) SymbolizeLabels(lbls labels.Labels, buf []uint32) []uint32 {
	result := buf[:0]
	lbls.Range(func(l labels.Label) {
		off := t.Symbolize(l.Name)
		result = append(result, off)
		off = t.Symbolize(l.Value)
		result = append(result, off)
	})
	return result
}

// Symbols returns computes symbols table to put in e.g. Request.Symbols.
// As per spec, order does not matter.
func (t *SymbolsTable) Symbols() []string {
	return t.strings
}

// Reset clears symbols table.
func (t *SymbolsTable) Reset() {
	// Keep "" at index 0 in strings; symbolsMap does not store "".
	t.strings = t.strings[:1]
	clear(t.symbolsMap)
}

// desymbolizeLabels decodes label references, with given symbols to labels.
// This function requires labelRefs to have an even number of elements (name-value pairs) and
// all references must be valid indices within the symbols table. It will return an error if
// these invariants are violated.
func desymbolizeLabels(b *labels.ScratchBuilder, labelRefs []uint32, symbols []string) (labels.Labels, error) {
	b.Reset()
	if err := addDesymbolizedLabels(b, labelRefs, symbols, false); err != nil {
		return labels.EmptyLabels(), err
	}
	b.Sort()
	return b.Labels(), nil
}

// addDesymbolizedLabels decodes label references with given symbols and adds them to b,
// skipping __type__ and __unit__ labels if skipTypeAndUnit is true. It has the same requirements on
// labelRefs as desymbolizeLabels. It does not reset or sort b.
func addDesymbolizedLabels(b *labels.ScratchBuilder, labelRefs []uint32, symbols []string, skipTypeAndUnit bool) error {
	if len(labelRefs)%2 != 0 {
		return fmt.Errorf("invalid labelRefs length %d", len(labelRefs))
	}

	for i := 0; i < len(labelRefs); i += 2 {
		nameRef, valueRef := labelRefs[i], labelRefs[i+1]
		if int(nameRef) >= len(symbols) || int(valueRef) >= len(symbols) {
			return fmt.Errorf("labelRefs %d (name) = %d (value) outside of symbols table (size %d)", nameRef, valueRef, len(symbols))
		}
		name := symbols[nameRef]
		if skipTypeAndUnit && (name == model.MetricTypeLabel || name == model.MetricUnitLabel) {
			continue
		}
		b.Add(name, symbols[valueRef])
	}
	return nil
}
