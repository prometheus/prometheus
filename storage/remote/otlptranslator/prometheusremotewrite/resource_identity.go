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

package prometheusremotewrite

import (
	"encoding/binary"
	"math"
	"slices"
	"strings"

	"github.com/google/uuid"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

// resourceIdentityNamespace is the UUIDv5 namespace of instance labels
// synthesized from OTel Resource identity. Its name is versioned together with
// the canonical identity encoding.
var resourceIdentityNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://prometheus.io/otlp/resource-identity/v1"))

// Type tags of the canonical identity encoding. They are the field numbers of
// the OTLP AnyValue oneof, with 0 for an empty value.
const (
	identityTagEmpty  = 0
	identityTagString = 1
	identityTagBool   = 2
	identityTagInt    = 3
	identityTagDouble = 4
	identityTagArray  = 5
	identityTagKvlist = 6
	identityTagBytes  = 7
)

// canonicalNaNBits is the bit pattern every NaN is hashed as.
const canonicalNaNBits = 0x7FF8000000000001

// identityAttr pairs an attribute key and typed value for zero-map canonical
// sorting and deduplication.
type identityAttr struct {
	key string
	val pcommon.Value
}

// appendResourceIdentity appends the canonical encoding (v1) of a Resource's
// identity when all resource attributes are treated as identifying. It starts
// with a 0 entity-type count so the wire format matches entity-aware identity
// encoding with zero entity types. The encoding is specified in
// docs/querying/api.md; changing it changes every synthesized instance label.
func appendResourceIdentity(dst []byte, scratch []identityAttr, attrs pcommon.Map) ([]byte, []identityAttr) {
	dst = binary.AppendUvarint(dst, 0)
	return appendIdentityAttributes(dst, scratch, attrs)
}

// appendIdentityAttributes appends m as an attribute map: the number of
// distinct keys followed by each key and typed value, sorted bytewise by key.
// Of duplicate keys, the first one wins, matching pcommon.Map.Get.
func appendIdentityAttributes(b []byte, scratch []identityAttr, m pcommon.Map) ([]byte, []identityAttr) {
	if m.Len() == 0 {
		return binary.AppendUvarint(b, 0), scratch
	}
	attrs := scratch[:0]
	if cap(attrs) < m.Len() {
		attrs = make([]identityAttr, 0, m.Len())
	}
	for k, v := range m.All() {
		attrs = append(attrs, identityAttr{key: k, val: v})
	}
	slices.SortStableFunc(attrs, func(x, y identityAttr) int {
		return strings.Compare(x.key, y.key)
	})
	attrs = slices.CompactFunc(attrs, func(x, y identityAttr) bool {
		return x.key == y.key
	})
	b = binary.AppendUvarint(b, uint64(len(attrs)))
	for _, a := range attrs {
		b = appendIdentityValue(appendIdentityString(b, a.key), a.val)
	}
	return b, attrs
}

// appendIdentityValue appends an identityTag* byte followed by the payload of v.
func appendIdentityValue(b []byte, v pcommon.Value) []byte {
	switch v.Type() {
	case pcommon.ValueTypeStr:
		return appendIdentityString(append(b, identityTagString), v.Str())
	case pcommon.ValueTypeBool:
		b = append(b, identityTagBool)
		if v.Bool() {
			return append(b, 1)
		}
		return append(b, 0)
	case pcommon.ValueTypeInt:
		return binary.BigEndian.AppendUint64(append(b, identityTagInt), uint64(v.Int()))
	case pcommon.ValueTypeDouble:
		f := v.Double()
		bits := math.Float64bits(f)
		switch {
		case f == 0:
			// Hash -0 as +0.
			bits = 0
		case math.IsNaN(f):
			bits = canonicalNaNBits
		}
		return binary.BigEndian.AppendUint64(append(b, identityTagDouble), bits)
	case pcommon.ValueTypeSlice:
		s := v.Slice()
		b = binary.AppendUvarint(append(b, identityTagArray), uint64(s.Len()))
		for _, e := range s.All() {
			b = appendIdentityValue(b, e)
		}
		return b
	case pcommon.ValueTypeMap:
		b, _ = appendIdentityAttributes(append(b, identityTagKvlist), nil, v.Map())
		return b
	case pcommon.ValueTypeBytes:
		raw := v.Bytes().AsRaw()
		b = binary.AppendUvarint(append(b, identityTagBytes), uint64(len(raw)))
		return append(b, raw...)
	default:
		return append(b, identityTagEmpty)
	}
}

// appendIdentityString appends s prefixed with its byte length.
func appendIdentityString(b []byte, s string) []byte {
	b = binary.AppendUvarint(b, uint64(len(s)))
	return append(b, s...)
}
