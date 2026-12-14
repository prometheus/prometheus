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
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestSymbolsTable(t *testing.T) {
	s := NewSymbolTable()
	require.Equal(t, []string{""}, s.Symbols(), "required empty reference does not exist")
	require.Equal(t, uint32(0), s.Symbolize(""))
	require.Equal(t, []string{""}, s.Symbols())

	require.Equal(t, uint32(1), s.Symbolize("abc"))
	require.Equal(t, []string{"", "abc"}, s.Symbols())

	require.Equal(t, uint32(2), s.Symbolize("__name__"))
	require.Equal(t, []string{"", "abc", "__name__"}, s.Symbols())

	require.Equal(t, uint32(3), s.Symbolize("foo"))
	require.Equal(t, []string{"", "abc", "__name__", "foo"}, s.Symbols())

	s.Reset()
	require.Equal(t, []string{""}, s.Symbols(), "required empty reference does not exist")
	require.Equal(t, uint32(0), s.Symbolize(""))

	require.Equal(t, uint32(1), s.Symbolize("__name__"))
	require.Equal(t, []string{"", "__name__"}, s.Symbols())

	require.Equal(t, uint32(2), s.Symbolize("abc"))
	require.Equal(t, []string{"", "__name__", "abc"}, s.Symbols())

	ls := labels.FromStrings("__name__", "qwer", "zxcv", "1234")
	encoded := s.SymbolizeLabels(ls, nil)
	require.Equal(t, []uint32{1, 3, 4, 5}, encoded)
	b := labels.NewScratchBuilder(len(encoded))
	decoded, err := desymbolizeLabels(&b, encoded, s.Symbols())
	require.NoError(t, err)
	require.Equal(t, ls, decoded)

	// Different buf.
	ls = labels.FromStrings("__name__", "qwer", "zxcv2222", "1234")
	encoded = s.SymbolizeLabels(ls, []uint32{1, 3, 4, 5})
	require.Equal(t, []uint32{1, 3, 6, 5}, encoded)
}

// Recommended CLI invocation:
//
//	export bench=symbols && go test ./prompb/io/prometheus/write/v2 \
//		-run '^$' -bench '^BenchmarkSymbolsTable$' \
//		-benchtime 2s -count 6 -cpu 2 -timeout 999m -benchmem \
//		| tee ${bench}.txt
func BenchmarkSymbolsTable(b *testing.B) {
	const batchSize = 2_000
	series := make([]labels.Labels, batchSize)
	for i := range series {
		series[i] = labels.FromStrings(
			"__name__", "http_requests_total",
			"instance", "pod-"+strconv.Itoa(i),
			"job", "api-server",
			"namespace", "prod",
		)
	}
	st := NewSymbolTable()
	buf := make([]uint32, 0, 16)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for _, ls := range series {
			buf = st.SymbolizeLabels(ls, buf)
			_ = st.Symbolize("")
		}
		st.Reset()
	}
}

func TestToLabelsAndToExemplar(t *testing.T) {
	symbols := []string{"", "__name__", "test_metric", "foo", "bar", "f", "g", "b", "c"}
	b := labels.NewScratchBuilder(0)

	for _, tc := range []struct {
		name        string
		refs        []uint32
		expected    labels.Labels
		expectedErr string
	}{
		{
			name:     "valid sorted labels",
			refs:     []uint32{1, 2, 7, 8, 3, 4},
			expected: labels.FromStrings("__name__", "test_metric", "b", "c", "foo", "bar"),
		},
		{
			name:     "sorted strings with decreasing symbol refs",
			refs:     []uint32{1, 2, 7, 8, 5, 6},
			expected: labels.FromStrings("__name__", "test_metric", "b", "c", "f", "g"),
		},
		{
			name:        "unsorted labels",
			refs:        []uint32{1, 2, 3, 4, 7, 8},
			expectedErr: "labels are not sorted lexicographically: b is not after foo",
		},
		{
			name:        "duplicate label names",
			refs:        []uint32{1, 2, 3, 4, 3, 6},
			expectedErr: "duplicate label with name: foo",
		},
		{
			name:        "odd number of label refs",
			refs:        []uint32{1, 2, 3},
			expectedErr: "invalid labelRefs length 3",
		},
		{
			name:        "symbol ref out of bounds",
			refs:        []uint32{1, 2, 99, 2},
			expectedErr: "labelRefs 99 (name) = 2 (value) outside of symbols table (size 9)",
		},
		{
			name:        "32-bit overflow symbol ref",
			refs:        []uint32{1, 2, 0x80000001, 2},
			expectedErr: "labelRefs 2147483649 (name) = 2 (value) outside of symbols table (size 9)",
		},
		{
			name:     "empty label refs",
			refs:     []uint32{},
			expected: labels.EmptyLabels(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("TimeSeries.ToLabels", func(t *testing.T) {
				lbls, err := (TimeSeries{LabelsRefs: tc.refs}).ToLabels(&b, symbols)
				if tc.expectedErr != "" {
					require.EqualError(t, err, tc.expectedErr)
					return
				}
				require.NoError(t, err)
				testutil.RequireEqual(t, tc.expected, lbls)
			})
			t.Run("Exemplar.ToExemplar", func(t *testing.T) {
				ex, err := (Exemplar{LabelsRefs: tc.refs}).ToExemplar(&b, symbols)
				if tc.expectedErr != "" {
					require.EqualError(t, err, tc.expectedErr)
					return
				}
				require.NoError(t, err)
				testutil.RequireEqual(t, tc.expected, ex.Labels)
			})
		})
	}
}

func BenchmarkTimeSeries_ToLabels(b *testing.B) {
	symbols := []string{"", "__name__", "http_requests_total", "method", "POST", "handler", "/api/v1/query", "status", "200", "instance", "localhost:9090", "job", "prometheus"}
	ts := TimeSeries{
		// Sorted: __name__, handler, instance, job, method, status
		LabelsRefs: []uint32{1, 2, 5, 6, 9, 10, 11, 12, 3, 4, 7, 8},
	}
	builder := labels.NewScratchBuilder(0)

	var lbls labels.Labels
	var err error
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		lbls, err = ts.ToLabels(&builder, symbols)
		if err != nil {
			b.Fatal(err)
		}
	}
	if lbls.Len() != 6 {
		b.Fatalf("unexpected labels length %d", lbls.Len())
	}
}
