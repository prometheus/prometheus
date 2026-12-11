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
		expectedLabelNames = 6
		numChunks          = 4
	)

	ctx := b.Context()
	input := make(indexWriterSeriesSlice, 0, numSeries)
	for i := range numSeries {
		chks := make([]chunks.Meta, numChunks)
		for j := range chks {
			// Chunk references must increase across all series in the index.
			ref := int64(i*numChunks + j + 1)
			chks[j] = chunks.Meta{Ref: chunks.ChunkRef(ref), MinTime: ref * 2, MaxTime: ref*2 + 1}
		}
		input = append(input, &indexWriterSeries{
			labels: labels.FromStrings(
				"__name__", "benchmark",
				"cluster", "benchmark",
				"instance", fmt.Sprintf("%06d", i),
				"job", "benchmark",
				"namespace", "benchmark",
				"pod", fmt.Sprintf("pod-%06d", i),
			),
			chunks: chks,
		})
	}
	ir, _, _ := createFileReader(ctx, b, input)

	p, err := ir.Postings(ctx, "job", "benchmark")
	require.NoError(b, err)
	refs, err := ExpandPostings(p)
	require.NoError(b, err)
	require.Len(b, refs, numSeries)

	// Spread the input over the whole index without decoding every series per operation.
	sampledRefs := make([]storage.SeriesRef, numLabelNamesRefs)
	for i := range sampledRefs {
		sampledRefs[i] = refs[i*(len(refs)-1)/(numLabelNamesRefs-1)]
	}

	b.Run("Reader.Series", func(b *testing.B) {
		var (
			builder labels.ScratchBuilder
			chks    []chunks.Meta
		)
		require.NoError(b, ir.Series(sampledRefs[0], &builder, &chks))
		require.Equal(b, expectedLabelNames, builder.Labels().Len())
		require.Len(b, chks, numChunks)

		b.ReportAllocs()
		for n := 0; b.Loop(); n++ {
			// Cycle deterministically so different symbol table walk lengths are covered.
			ref := sampledRefs[n%len(sampledRefs)]
			if err := ir.Series(ref, &builder, &chks); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Reader.LabelNamesFor", func(b *testing.B) {
		names, err := ir.LabelNamesFor(ctx, NewListPostings(sampledRefs))
		require.NoError(b, err)
		require.Equal(b, []string{"__name__", "cluster", "instance", "job", "namespace", "pod"}, names)

		b.ReportAllocs()
		for b.Loop() {
			names, err = ir.LabelNamesFor(ctx, NewListPostings(sampledRefs))
			if err != nil {
				b.Fatal(err)
			}
		}
		require.Len(b, names, expectedLabelNames)
	})
}
