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
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
)

func BenchmarkDecodeHotPaths(b *testing.B) {
	const (
		numSeries          = 100000
		numLabelNamesRefs  = 1024
		expectedLabelNames = 3
	)

	ctx := b.Context()
	input := make(indexWriterSeriesSlice, 0, numSeries)
	for i := range numSeries {
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings(
				"__name__", "benchmark",
				"instance", fmt.Sprintf("%06d", i),
				"job", "benchmark",
			),
			chunks: []chunks.Meta{{Ref: 1, MinTime: 0, MaxTime: 1}},
		})
	}
	ir, _, _ := createFileReader(ctx, b, input)

	p, err := ir.Postings(ctx, "job", "benchmark")
	require.NoError(b, err)
	refs, err := ExpandPostings(p)
	require.NoError(b, err)
	require.Len(b, refs, numSeries)

	b.Run("Reader.Series", func(b *testing.B) {
		var (
			builder labels.ScratchBuilder
			chks    []chunks.Meta
		)
		// Decode the same series to keep cache behavior constant across comparisons.
		ref := refs[len(refs)/2]
		require.NoError(b, ir.Series(ref, &builder, &chks))
		require.Equal(b, expectedLabelNames, builder.Labels().Len())
		require.Len(b, chks, 1)

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			require.NoError(b, ir.Series(ref, &builder, &chks))
		}
	})

	b.Run("Reader.LabelNamesFor", func(b *testing.B) {
		// Spread the input over the whole index without decoding every series per operation.
		sampledRefs := make([]storage.SeriesRef, numLabelNamesRefs)
		for i := range sampledRefs {
			sampledRefs[i] = refs[i*(len(refs)-1)/(numLabelNamesRefs-1)]
		}

		names, err := ir.LabelNamesFor(ctx, NewListPostings(sampledRefs))
		require.NoError(b, err)
		require.Equal(b, []string{"__name__", "instance", "job"}, names)

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			names, err = ir.LabelNamesFor(ctx, NewListPostings(sampledRefs))
			require.NoError(b, err)
		}
		require.Len(b, names, expectedLabelNames)
	})
}
