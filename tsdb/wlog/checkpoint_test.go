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

package wlog

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/tombstones"
	"github.com/prometheus/prometheus/util/compression"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestLastCheckpoint(t *testing.T) {
	dir := t.TempDir()

	_, _, err := LastCheckpoint(dir)
	require.Equal(t, record.ErrNotFound, err)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.0000"), 0o777))
	s, k, err := LastCheckpoint(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "checkpoint.0000"), s)
	require.Equal(t, 0, k)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.xyz"), 0o777))
	s, k, err = LastCheckpoint(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "checkpoint.0000"), s)
	require.Equal(t, 0, k)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.1"), 0o777))
	s, k, err = LastCheckpoint(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "checkpoint.1"), s)
	require.Equal(t, 1, k)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.1000"), 0o777))
	s, k, err = LastCheckpoint(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "checkpoint.1000"), s)
	require.Equal(t, 1000, k)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.99999999"), 0o777))
	s, k, err = LastCheckpoint(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "checkpoint.99999999"), s)
	require.Equal(t, 99999999, k)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.100000000"), 0o777))
	s, k, err = LastCheckpoint(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "checkpoint.100000000"), s)
	require.Equal(t, 100000000, k)
}

func TestDeleteCheckpoints(t *testing.T) {
	dir := t.TempDir()

	require.NoError(t, DeleteCheckpoints(dir, 0))

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.00"), 0o777))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.01"), 0o777))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.02"), 0o777))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.03"), 0o777))

	require.NoError(t, DeleteCheckpoints(dir, 2))

	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	fns := []string{}
	for _, f := range files {
		fns = append(fns, f.Name())
	}
	require.Equal(t, []string{"checkpoint.02", "checkpoint.03"}, fns)

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.99999999"), 0o777))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.100000000"), 0o777))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.100000001"), 0o777))

	require.NoError(t, DeleteCheckpoints(dir, 100000000))

	files, err = os.ReadDir(dir)
	require.NoError(t, err)
	fns = []string{}
	for _, f := range files {
		fns = append(fns, f.Name())
	}
	require.Equal(t, []string{"checkpoint.100000000", "checkpoint.100000001"}, fns)
}

func TestReadMinValidTime_NoCheckpointYet(t *testing.T) {
	dir := t.TempDir()

	mint, ok, err := ReadMinValidTime(dir)
	require.NoError(t, err)
	require.False(t, ok, "a WAL with no checkpoint yet must have no recoverable min valid time")
	require.Zero(t, mint)
}

func TestReadMinValidTime_AfterCheckpoint(t *testing.T) {
	dir := t.TempDir()
	w, err := New(nil, nil, dir, compression.None)
	require.NoError(t, err)
	defer w.Close()

	_, err = Checkpoint(promslog.NewNopLogger(), w, 0, 1000, func(chunks.HeadSeriesRef) bool { return true }, 100, false)
	require.NoError(t, err)

	mint, ok, err := ReadMinValidTime(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(100), mint)
}

func TestReadMinValidTime_ReflectsOnlyLatestCheckpoint(t *testing.T) {
	dir := t.TempDir()
	w, err := New(nil, nil, dir, compression.None)
	require.NoError(t, err)
	defer w.Close()

	_, err = Checkpoint(promslog.NewNopLogger(), w, 0, 1000, func(chunks.HeadSeriesRef) bool { return true }, 100, false)
	require.NoError(t, err)

	_, err = Checkpoint(promslog.NewNopLogger(), w, 1001, 2000, func(chunks.HeadSeriesRef) bool { return true }, 200, false)
	require.NoError(t, err)

	// The second checkpoint's own mint must win, and the first checkpoint's carried-forward
	// copy must not have been kept alongside it (there must be exactly one such record).
	mint, ok, err := ReadMinValidTime(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(200), mint)

	checkpointDir, _, err := LastCheckpoint(dir)
	require.NoError(t, err)
	sr, err := NewSegmentsReader(checkpointDir)
	require.NoError(t, err)
	defer sr.Close()
	dec := record.NewDecoder(nil, promslog.NewNopLogger())
	r := NewReader(sr)
	minValidTimeRecords := 0
	for r.Next() {
		if dec.Type(r.Record()) == record.MinValidTime {
			minValidTimeRecords++
		}
	}
	require.NoError(t, r.Err())
	require.Equal(t, 1, minValidTimeRecords, "a checkpoint must carry exactly one min valid time record")
}

// TestCheckpoint_MinValidTimeNeverRegressesAcrossRestarts covers the case a restart
// introduces: the guard that makes truncateWAL's calls to Checkpoint use a strictly
// increasing mint (Head.lastWALTruncationTime) lives only in memory and resets on every
// restart, so a later checkpoint, in a later process, can legitimately be asked to persist a
// mint lower than what an earlier checkpoint already recorded. The persisted value must
// still never regress.
func TestCheckpoint_MinValidTimeNeverRegressesAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	w, err := New(nil, nil, dir, compression.None)
	require.NoError(t, err)
	defer w.Close()

	_, err = Checkpoint(promslog.NewNopLogger(), w, 0, 1000, func(chunks.HeadSeriesRef) bool { return true }, 5000, false)
	require.NoError(t, err)

	mint, ok, err := ReadMinValidTime(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(5000), mint)

	// A restart happened here: lastWALTruncationTime is gone, so this next checkpoint is free
	// to use a mint lower than 5000 -- it's still a legitimate, real truncation point for the
	// process it's running in now, just not the highest one ever seen.
	_, err = Checkpoint(promslog.NewNopLogger(), w, 1001, 2000, func(chunks.HeadSeriesRef) bool { return true }, 100, false)
	require.NoError(t, err)

	mint, ok, err = ReadMinValidTime(dir)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, int64(5000), mint, "the persisted min valid time must never regress, even across a restart")
}

func TestReadMinValidTime_OlderCheckpointWithoutRecord(t *testing.T) {
	dir := t.TempDir()

	// Simulate a checkpoint written before this record existed: its first (and only) record
	// is a Series record, not a MinValidTime one.
	w, err := New(nil, nil, filepath.Join(dir, "checkpoint.0000"), compression.None)
	require.NoError(t, err)
	var enc record.Encoder
	require.NoError(t, w.Log(enc.Series([]record.RefSeries{{Ref: 0, Labels: labels.FromStrings("a", "b")}}, nil)))
	require.NoError(t, w.Close())

	mint, ok, err := ReadMinValidTime(dir)
	require.NoError(t, err)
	require.False(t, ok, "an older checkpoint with no min valid time record must not be mistaken for one recording 0")
	require.Zero(t, mint)
}

func TestCheckpoint(t *testing.T) {
	t.Parallel()
	makeHistogram := func(i int) *histogram.Histogram {
		return &histogram.Histogram{
			Count:         5 + uint64(i*4),
			ZeroCount:     2 + uint64(i),
			ZeroThreshold: 0.001,
			Sum:           18.4 * float64(i+1),
			Schema:        1,
			PositiveSpans: []histogram.Span{
				{Offset: 0, Length: 2},
				{Offset: 1, Length: 2},
			},
			PositiveBuckets: []int64{int64(i + 1), 1, -1, 0},
		}
	}
	makeCustomBucketHistogram := func(i int) *histogram.Histogram {
		return &histogram.Histogram{
			Count:         5 + uint64(i*4),
			ZeroCount:     2 + uint64(i),
			ZeroThreshold: 0.001,
			Sum:           18.4 * float64(i+1),
			Schema:        -53,
			PositiveSpans: []histogram.Span{
				{Offset: 0, Length: 2},
				{Offset: 1, Length: 2},
			},
			CustomValues: []float64{0, 1, 2, 3, 4},
		}
	}
	makeFloatHistogram := func(i int) *histogram.FloatHistogram {
		return &histogram.FloatHistogram{
			Count:         5 + float64(i*4),
			ZeroCount:     2 + float64(i),
			ZeroThreshold: 0.001,
			Sum:           18.4 * float64(i+1),
			Schema:        1,
			PositiveSpans: []histogram.Span{
				{Offset: 0, Length: 2},
				{Offset: 1, Length: 2},
			},
			PositiveBuckets: []float64{float64(i + 1), 1, -1, 0},
		}
	}
	makeCustomBucketFloatHistogram := func(i int) *histogram.FloatHistogram {
		return &histogram.FloatHistogram{
			Count:         5 + float64(i*4),
			ZeroCount:     2 + float64(i),
			ZeroThreshold: 0.001,
			Sum:           18.4 * float64(i+1),
			Schema:        -53,
			PositiveSpans: []histogram.Span{
				{Offset: 0, Length: 2},
				{Offset: 1, Length: 2},
			},
			CustomValues: []float64{0, 1, 2, 3, 4},
		}
	}

	for _, enableSTStorage := range []bool{false, true} {
		for _, compress := range compression.Types() {
			t.Run(fmt.Sprintf("compress=%s,stStorage=%v", compress, enableSTStorage), func(t *testing.T) {
				dir := t.TempDir()

				enc := record.Encoder{EnableSTStorage: enableSTStorage}
				// Create a dummy segment to bump the initial number.
				seg, err := CreateSegment(dir, 100)
				require.NoError(t, err)
				require.NoError(t, seg.Close())

				// Manually create checkpoint for 99 and earlier.
				w, err := New(nil, nil, filepath.Join(dir, "checkpoint.0099"), compress)
				require.NoError(t, err)

				// Add some data we expect to be around later.
				err = w.Log(enc.Series([]record.RefSeries{
					{Ref: 0, Labels: labels.FromStrings("a", "b", "c", "0")},
					{Ref: 1, Labels: labels.FromStrings("a", "b", "c", "1")},
				}, nil))
				require.NoError(t, err)
				// Log an unknown record, that might have come from a future Prometheus version.
				require.NoError(t, w.Log([]byte{255}))
				require.NoError(t, w.Close())

				// Start a WAL and write records to it as usual.
				w, err = NewSize(nil, nil, dir, 128*1024, compress)
				require.NoError(t, err)

				samplesInWAL, histogramsInWAL, floatHistogramsInWAL := 0, 0, 0
				var last int64
				for i := 0; ; i++ {
					_, n, err := Segments(w.Dir())
					require.NoError(t, err)
					if n >= 106 {
						break
					}
					// Write some series initially.
					if i == 0 {
						b := enc.Series([]record.RefSeries{
							{Ref: 2, Labels: labels.FromStrings("a", "b", "c", "2")},
							{Ref: 3, Labels: labels.FromStrings("a", "b", "c", "3")},
							{Ref: 4, Labels: labels.FromStrings("a", "b", "c", "4")},
							{Ref: 5, Labels: labels.FromStrings("a", "b", "c", "5")},
						}, nil)
						require.NoError(t, w.Log(b))

						b = enc.Metadata([]record.RefMetadata{
							{Ref: 2, Unit: "unit", Help: "help"},
							{Ref: 3, Unit: "unit", Help: "help"},
							{Ref: 4, Unit: "unit", Help: "help"},
							{Ref: 5, Unit: "unit", Help: "help"},
						}, nil)
						require.NoError(t, w.Log(b))
					}
					// Write samples until the WAL has enough segments.
					// Make them have drifting timestamps within a record to see that they
					// get filtered properly.
					// Start times are ignored at encoding time if start time storage is
					// disabled.
					samples := []record.RefSample{
						{Ref: 0, ST: last - 1, T: last, V: float64(i)},
						{Ref: 1, ST: last + 9999, T: last + 10000, V: float64(i)},
						{Ref: 2, ST: last + 19999, T: last + 20000, V: float64(i)},
						{Ref: 3, ST: last + 29999, T: last + 30000, V: float64(i)},
					}
					b := enc.Samples(samples, nil)
					require.NoError(t, w.Log(b))
					samplesInWAL += 4
					h := makeHistogram(i)
					histograms := []record.RefHistogramSample{
						{Ref: 0, ST: last - 1, T: last, H: h},
						{Ref: 1, ST: last + 9999, T: last + 10000, H: h},
						{Ref: 2, ST: last + 19999, T: last + 20000, H: h},
						{Ref: 3, ST: last + 29999, T: last + 30000, H: h},
					}
					b, _ = enc.HistogramSamples(histograms, nil)
					require.NoError(t, w.Log(b))
					histogramsInWAL += 4
					cbh := makeCustomBucketHistogram(i)
					customBucketHistograms := []record.RefHistogramSample{
						{Ref: 0, ST: last - 1, T: last, H: cbh},
						{Ref: 1, ST: last + 9999, T: last + 10000, H: cbh},
						{Ref: 2, ST: last + 19999, T: last + 20000, H: cbh},
						{Ref: 3, ST: last + 29999, T: last + 30000, H: cbh},
					}
					b = enc.CustomBucketsHistogramSamples(customBucketHistograms, nil)
					require.NoError(t, w.Log(b))
					histogramsInWAL += 4
					fh := makeFloatHistogram(i)
					floatHistograms := []record.RefFloatHistogramSample{
						{Ref: 0, ST: last - 1, T: last, FH: fh},
						{Ref: 1, ST: last + 9999, T: last + 10000, FH: fh},
						{Ref: 2, ST: last + 19999, T: last + 20000, FH: fh},
						{Ref: 3, ST: last + 29999, T: last + 30000, FH: fh},
					}
					b, _ = enc.FloatHistogramSamples(floatHistograms, nil)
					require.NoError(t, w.Log(b))
					floatHistogramsInWAL += 4
					cbfh := makeCustomBucketFloatHistogram(i)
					customBucketFloatHistograms := []record.RefFloatHistogramSample{
						{Ref: 0, ST: last - 1, T: last, FH: cbfh},
						{Ref: 1, ST: last + 9999, T: last + 10000, FH: cbfh},
						{Ref: 2, ST: last + 19999, T: last + 20000, FH: cbfh},
						{Ref: 3, ST: last + 29999, T: last + 30000, FH: cbfh},
					}
					b = enc.CustomBucketsFloatHistogramSamples(customBucketFloatHistograms, nil)
					require.NoError(t, w.Log(b))
					floatHistogramsInWAL += 4

					b = enc.Exemplars([]record.RefExemplar{
						{Ref: 1, T: last, V: float64(i), Labels: labels.FromStrings("trace_id", fmt.Sprintf("trace-%d", i))},
					}, nil)
					require.NoError(t, w.Log(b))

					// Write changing metadata for each series. In the end, only the latest
					// version should end up in the checkpoint.
					b = enc.Metadata([]record.RefMetadata{
						{Ref: 0, Unit: strconv.FormatInt(last, 10), Help: strconv.FormatInt(last, 10)},
						{Ref: 1, Unit: strconv.FormatInt(last, 10), Help: strconv.FormatInt(last, 10)},
						{Ref: 2, Unit: strconv.FormatInt(last, 10), Help: strconv.FormatInt(last, 10)},
						{Ref: 3, Unit: strconv.FormatInt(last, 10), Help: strconv.FormatInt(last, 10)},
					}, nil)
					require.NoError(t, w.Log(b))

					last += 100
				}
				require.NoError(t, w.Close())

				stats, err := Checkpoint(promslog.NewNopLogger(), w, 100, 106, func(x chunks.HeadSeriesRef) bool {
					return x%2 == 0
				}, last/2, enableSTStorage)
				require.NoError(t, err)
				require.NoError(t, w.Truncate(107))
				require.NoError(t, DeleteCheckpoints(w.Dir(), 106))
				require.Equal(t, histogramsInWAL+floatHistogramsInWAL+samplesInWAL, stats.TotalSamples)
				require.Positive(t, stats.DroppedSamples)

				// Only the new checkpoint should be left.
				files, err := os.ReadDir(dir)
				require.NoError(t, err)
				require.Len(t, files, 1)
				require.Equal(t, "checkpoint.00000106", files[0].Name())

				sr, err := NewSegmentsReader(filepath.Join(dir, "checkpoint.00000106"))
				require.NoError(t, err)
				defer sr.Close()

				dec := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
				var series []record.RefSeries
				var metadata []record.RefMetadata
				r := NewReader(sr)
				require.True(t, r.Next())
				require.Equal(t, record.MinValidTime, dec.Type(r.Record()))
				mint, err := dec.MinValidTime(r.Record())
				require.NoError(t, err)
				require.Equal(t, last/2, mint)

				samplesInCheckpoint, histogramsInCheckpoint, floatHistogramsInCheckpoint := 0, 0, 0
				for r.Next() {
					rec := r.Record()

					switch dec.Type(rec) {
					case record.Series:
						series, err = dec.Series(rec, series)
						require.NoError(t, err)
					case record.Samples, record.SamplesV2:
						samples, err := dec.Samples(rec, nil)
						require.NoError(t, err)
						for _, s := range samples {
							require.GreaterOrEqual(t, s.T, last/2, "sample with wrong timestamp")
							if enableSTStorage {
								require.Equal(t, s.T-1, s.ST, "sample with wrong start timestamp")
							} else {
								// Start times should have not survived the round trip.
								require.Zero(t, s.ST, "sample should not have start timestamp")
							}
						}
						samplesInCheckpoint += len(samples)
					case record.HistogramSamples, record.CustomBucketsHistogramSamples, record.HistogramSamplesV2:
						histograms, err := dec.HistogramSamples(rec, nil)
						require.NoError(t, err)
						for _, h := range histograms {
							require.GreaterOrEqual(t, h.T, last/2, "histogram with wrong timestamp")
							if enableSTStorage {
								require.Equal(t, h.T-1, h.ST, "histogram with wrong start timestamp")
							} else {
								require.Zero(t, h.ST, "histogram should not have start timestamp")
							}
						}
						histogramsInCheckpoint += len(histograms)
					case record.FloatHistogramSamples, record.CustomBucketsFloatHistogramSamples, record.FloatHistogramSamplesV2:
						floatHistograms, err := dec.FloatHistogramSamples(rec, nil)
						require.NoError(t, err)
						for _, h := range floatHistograms {
							require.GreaterOrEqual(t, h.T, last/2, "float histogram with wrong timestamp")
							if enableSTStorage {
								require.Equal(t, h.T-1, h.ST, "float histogram with wrong start timestamp")
							} else {
								require.Zero(t, h.ST, "float histogram should not have start timestamp")
							}
						}
						floatHistogramsInCheckpoint += len(floatHistograms)
					case record.Exemplars:
						exemplars, err := dec.Exemplars(rec, nil)
						require.NoError(t, err)
						for _, e := range exemplars {
							require.GreaterOrEqual(t, e.T, last/2, "exemplar with wrong timestamp")
						}
					case record.Metadata:
						metadata, err = dec.Metadata(rec, metadata)
						require.NoError(t, err)
					}
				}
				require.NoError(t, r.Err())
				// Making sure we replayed some samples. We expect >50% samples to be still present.
				require.Greater(t, float64(samplesInCheckpoint)/float64(samplesInWAL), 0.5)
				require.Less(t, float64(samplesInCheckpoint)/float64(samplesInWAL), 0.8)
				require.Greater(t, float64(histogramsInCheckpoint)/float64(histogramsInWAL), 0.5)
				require.Less(t, float64(histogramsInCheckpoint)/float64(histogramsInWAL), 0.8)
				require.Greater(t, float64(floatHistogramsInCheckpoint)/float64(floatHistogramsInWAL), 0.5)
				require.Less(t, float64(floatHistogramsInCheckpoint)/float64(floatHistogramsInWAL), 0.8)

				expectedRefSeries := []record.RefSeries{
					{Ref: 0, Labels: labels.FromStrings("a", "b", "c", "0")},
					{Ref: 2, Labels: labels.FromStrings("a", "b", "c", "2")},
					{Ref: 4, Labels: labels.FromStrings("a", "b", "c", "4")},
				}
				testutil.RequireEqual(t, expectedRefSeries, series)

				expectedRefMetadata := []record.RefMetadata{
					{Ref: 0, Unit: strconv.FormatInt(last-100, 10), Help: strconv.FormatInt(last-100, 10)},
					{Ref: 2, Unit: strconv.FormatInt(last-100, 10), Help: strconv.FormatInt(last-100, 10)},
					{Ref: 4, Unit: "unit", Help: "help"},
				}
				sort.Slice(metadata, func(i, j int) bool { return metadata[i].Ref < metadata[j].Ref })
				require.Equal(t, expectedRefMetadata, metadata)
			})
		}
	}
}

// TestCheckpoint_FilteredHistogramSamplesDoNotAlias verifies that the
// checkpoint's in-place mint filtering does not corrupt the histogram
// contents of subsequent records: dropping samples leaves stale, duplicated
// pointers in the reused decode slice's spare capacity, so a later record's
// decode could otherwise take the same histogram object for two different
// samples (see nextHistogram in tsdb/record).
func TestCheckpoint_FilteredHistogramSamplesDoNotAlias(t *testing.T) {
	t.Parallel()
	mkInt := func(i int) *histogram.Histogram {
		return &histogram.Histogram{
			Count:           uint64(100 + i),
			ZeroCount:       uint64(i),
			ZeroThreshold:   0.001,
			Sum:             float64(i),
			Schema:          1,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
			PositiveBuckets: []int64{int64(i)},
		}
	}
	mkCustom := func(i int) *histogram.Histogram {
		return &histogram.Histogram{
			Count:           uint64(100 + i),
			Sum:             float64(i),
			Schema:          -53,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: 4}},
			PositiveBuckets: []int64{int64(i), 1, -1, 0},
			CustomValues:    []float64{float64(i), float64(i) + 1, float64(i) + 2, float64(i) + 3, float64(i) + 4},
		}
	}
	mkFloat := func(i int) *histogram.FloatHistogram {
		return &histogram.FloatHistogram{
			Count:           float64(100 + i),
			ZeroCount:       float64(i),
			ZeroThreshold:   0.001,
			Sum:             float64(i),
			Schema:          1,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
			PositiveBuckets: []float64{float64(i)},
		}
	}
	mkCustomFloat := func(i int) *histogram.FloatHistogram {
		return &histogram.FloatHistogram{
			Count:           float64(100 + i),
			Sum:             float64(i),
			Schema:          -53,
			PositiveSpans:   []histogram.Span{{Offset: 0, Length: 4}},
			PositiveBuckets: []float64{float64(i), 1, -1, 0},
			CustomValues:    []float64{float64(i), float64(i) + 1, float64(i) + 2, float64(i) + 3, float64(i) + 4},
		}
	}

	const mint = int64(50)

	for _, enableSTStorage := range []bool{false, true} {
		for _, compress := range compression.Types() {
			t.Run(fmt.Sprintf("compress=%s,stStorage=%v", compress, enableSTStorage), func(t *testing.T) {
				dir := t.TempDir()
				enc := record.Encoder{EnableSTStorage: enableSTStorage}

				w, err := NewSize(nil, nil, dir, 128*1024, compress)
				require.NoError(t, err)

				series := make([]record.RefSeries, 16)
				for i := range series {
					series[i] = record.RefSeries{Ref: chunks.HeadSeriesRef(i), Labels: labels.FromStrings("a", "b", "c", strconv.Itoa(i))}
				}
				require.NoError(t, w.Log(enc.Series(series, nil)))

				// Each record type gets a first record whose first sample is below
				// mint (dropped by the filter) and a second record that survives
				// the filter completely. The dropped samples force the in-place
				// compaction to relocate the surviving pointers, which is what
				// triggers the aliasing in the next record's decode.
				intDropped := []record.RefHistogramSample{
					{Ref: 0, T: 1, H: mkInt(1)},
					{Ref: 1, T: 100, H: mkInt(2)},
				}
				intKept := []record.RefHistogramSample{
					{Ref: 2, T: 101, H: mkInt(3)},
					{Ref: 3, T: 102, H: mkInt(4)},
				}
				b, leftover := enc.HistogramSamples(intDropped, nil)
				require.Empty(t, leftover)
				require.NoError(t, w.Log(b))
				b, leftover = enc.HistogramSamples(intKept, nil)
				require.Empty(t, leftover)
				require.NoError(t, w.Log(b))

				customDropped := []record.RefHistogramSample{
					{Ref: 4, T: 1, H: mkCustom(5)},
					{Ref: 5, T: 100, H: mkCustom(6)},
				}
				customKept := []record.RefHistogramSample{
					{Ref: 6, T: 101, H: mkCustom(7)},
					{Ref: 7, T: 102, H: mkCustom(8)},
				}
				require.NoError(t, w.Log(enc.CustomBucketsHistogramSamples(customDropped, nil)))
				require.NoError(t, w.Log(enc.CustomBucketsHistogramSamples(customKept, nil)))

				floatDropped := []record.RefFloatHistogramSample{
					{Ref: 8, T: 1, FH: mkFloat(9)},
					{Ref: 9, T: 100, FH: mkFloat(10)},
				}
				floatKept := []record.RefFloatHistogramSample{
					{Ref: 10, T: 101, FH: mkFloat(11)},
					{Ref: 11, T: 102, FH: mkFloat(12)},
				}
				b, floatLeftover := enc.FloatHistogramSamples(floatDropped, nil)
				require.Empty(t, floatLeftover)
				require.NoError(t, w.Log(b))
				b, floatLeftover = enc.FloatHistogramSamples(floatKept, nil)
				require.Empty(t, floatLeftover)
				require.NoError(t, w.Log(b))

				customFloatDropped := []record.RefFloatHistogramSample{
					{Ref: 12, T: 1, FH: mkCustomFloat(13)},
					{Ref: 13, T: 100, FH: mkCustomFloat(14)},
				}
				customFloatKept := []record.RefFloatHistogramSample{
					{Ref: 14, T: 101, FH: mkCustomFloat(15)},
					{Ref: 15, T: 102, FH: mkCustomFloat(16)},
				}
				require.NoError(t, w.Log(enc.CustomBucketsFloatHistogramSamples(customFloatDropped, nil)))
				require.NoError(t, w.Log(enc.CustomBucketsFloatHistogramSamples(customFloatKept, nil)))

				require.NoError(t, w.Close())

				first, last, err := Segments(w.Dir())
				require.NoError(t, err)
				stats, err := Checkpoint(promslog.NewNopLogger(), w, first, last, func(chunks.HeadSeriesRef) bool {
					return true
				}, mint, enableSTStorage)
				require.NoError(t, err)
				require.Equal(t, 16, stats.TotalSamples)
				require.Equal(t, 4, stats.DroppedSamples)

				// Read the checkpoint back and verify that every surviving sample
				// carries its original histogram contents.
				cpDir, _, err := LastCheckpoint(dir)
				require.NoError(t, err)
				sr, err := NewSegmentsReader(cpDir)
				require.NoError(t, err)
				t.Cleanup(func() {
					require.NoError(t, sr.Close())
				})
				dec := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
				expectedInt := map[chunks.HeadSeriesRef]*histogram.Histogram{
					1: mkInt(2), 2: mkInt(3), 3: mkInt(4),
					5: mkCustom(6), 6: mkCustom(7), 7: mkCustom(8),
				}
				expectedFloat := map[chunks.HeadSeriesRef]*histogram.FloatHistogram{
					9: mkFloat(10), 10: mkFloat(11), 11: mkFloat(12),
					13: mkCustomFloat(14), 14: mkCustomFloat(15), 15: mkCustomFloat(16),
				}

				r := NewReader(sr)
				require.True(t, r.Next())
				require.Equal(t, record.MinValidTime, dec.Type(r.Record()))
				for r.Next() {
					rec := r.Record()
					switch dec.Type(rec) {
					case record.HistogramSamples, record.CustomBucketsHistogramSamples, record.HistogramSamplesV2:
						hs, err := dec.HistogramSamples(rec, nil)
						require.NoError(t, err)
						for _, s := range hs {
							exp, ok := expectedInt[s.Ref]
							require.True(t, ok, "unexpected histogram sample for series ref %d", s.Ref)
							require.Equal(t, exp, s.H, "histogram sample for series ref %d has wrong contents", s.Ref)
							// Consume the entry so the final check asserts that every
							// surviving sample appears in the checkpoint exactly once,
							// and that none was dropped or duplicated.
							delete(expectedInt, s.Ref)
						}
					case record.FloatHistogramSamples, record.CustomBucketsFloatHistogramSamples, record.FloatHistogramSamplesV2:
						fhs, err := dec.FloatHistogramSamples(rec, nil)
						require.NoError(t, err)
						for _, s := range fhs {
							exp, ok := expectedFloat[s.Ref]
							require.True(t, ok, "unexpected float histogram sample for series ref %d", s.Ref)
							require.Equal(t, exp, s.FH, "float histogram sample for series ref %d has wrong contents", s.Ref)
							delete(expectedFloat, s.Ref)
						}
					case record.Series:
						// Covered by TestCheckpoint.
					default:
						t.Fatalf("unexpected record type %v in checkpoint", dec.Type(rec))
					}
				}
				require.NoError(t, r.Err())
				// Every surviving sample must have appeared exactly once: dropping
				// or duplicating samples must not masquerade as a fix.
				require.Empty(t, expectedInt, "histogram samples missing from the checkpoint")
				require.Empty(t, expectedFloat, "float histogram samples missing from the checkpoint")
			})
		}
	}
}

// TestCheckpointMetadataAcrossBatches checkpoints more series than a single
// metadata record covers, so the metadata is written as several records.
func TestCheckpointMetadataAcrossBatches(t *testing.T) {
	t.Parallel()

	const numSeries = 2*metadataBatchSize + 1

	dir := t.TempDir()
	var enc record.Encoder

	w, err := NewSize(nil, nil, dir, 8*1024*1024, compression.None)
	require.NoError(t, err)

	expected := make([]record.RefMetadata, 0, numSeries)
	for i := range numSeries {
		ref := chunks.HeadSeriesRef(i)
		m := record.RefMetadata{Ref: ref, Unit: "seconds", Help: strings.Repeat("x", flushThreshold/metadataBatchSize) + strconv.Itoa(i)}
		expected = append(expected, m)
		require.NoError(t, w.Log(
			enc.Series([]record.RefSeries{{Ref: ref, Labels: labels.FromStrings("a", strconv.Itoa(i))}}, nil),
			enc.Metadata([]record.RefMetadata{m}, nil),
		))
	}
	first, last, err := Segments(dir)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	stats, err := Checkpoint(promslog.NewNopLogger(), w, first, last, func(chunks.HeadSeriesRef) bool { return true }, 0, false)
	require.NoError(t, err)
	require.Equal(t, numSeries, stats.TotalMetadata)

	sr, err := NewSegmentsReader(CheckpointDir(dir, last))
	require.NoError(t, err)
	defer sr.Close()

	var (
		dec        = record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
		got        []record.RefMetadata
		batchSizes []int
	)
	r := NewReader(sr)
	for r.Next() {
		rec := r.Record()
		if dec.Type(rec) != record.Metadata {
			continue
		}
		batch, err := dec.Metadata(rec, nil)
		require.NoError(t, err)
		batchSizes = append(batchSizes, len(batch))
		got = append(got, batch...)
	}
	require.NoError(t, r.Err())
	require.Equal(t, []int{metadataBatchSize, metadataBatchSize, 1}, batchSizes)

	sort.Slice(got, func(i, j int) bool { return got[i].Ref < got[j].Ref })
	require.Equal(t, expected, got)
}

// TestCheckpoint_Tombstones verifies tombstone retention. A tombstone is dropped
// together with its series record, or once all its intervals age out of the WAL.
func TestCheckpoint_Tombstones(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	seg, err := CreateSegment(dir, 0)
	require.NoError(t, err)
	require.NoError(t, seg.Close())

	w, err := NewSize(nil, nil, dir, 128*1024, compression.None)
	require.NoError(t, err)
	var enc record.Encoder
	fullRange := tombstones.Intervals{{Mint: math.MinInt64, Maxt: math.MaxInt64}}
	require.NoError(t, w.Log(enc.Tombstones([]tombstones.Stone{
		// Full-range tombstones: kept iff keep(ref).
		{Ref: 1, Intervals: fullRange},
		{Ref: 2, Intervals: fullRange},
		// Finite intervals with keep(ref) = true: kept iff they extend past mint.
		{Ref: 3, Intervals: tombstones.Intervals{{Mint: 0, Maxt: 100}}},
		{Ref: 4, Intervals: tombstones.Intervals{{Mint: 0, Maxt: 5}}},
		// Dropped because keep(ref) is false, even though their intervals extend past mint.
		{Ref: 5, Intervals: tombstones.Intervals{{Mint: 1000, Maxt: math.MaxInt64}}},
		{Ref: 6, Intervals: tombstones.Intervals{{Mint: 0, Maxt: 100}}},
	}, nil)))
	first, last, err := Segments(w.Dir())
	require.NoError(t, err)
	_, err = w.NextSegment()
	require.NoError(t, err)

	_, err = Checkpoint(promslog.NewNopLogger(), w, first, last, func(id chunks.HeadSeriesRef) bool {
		return id == 2 || id == 3 || id == 4
	}, 10, false)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	cpDir, _, err := LastCheckpoint(w.Dir())
	require.NoError(t, err)
	sr, err := NewSegmentsReader(cpDir)
	require.NoError(t, err)
	defer sr.Close()

	dec := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
	r := NewReader(sr)
	var stones []tombstones.Stone
	for r.Next() {
		rec := r.Record()
		if dec.Type(rec) == record.Tombstones {
			stones, err = dec.Tombstones(rec, stones)
			require.NoError(t, err)
		}
	}
	require.NoError(t, r.Err())

	expected := []tombstones.Stone{
		// Refs 1, 5, and 6 are dropped by keep(ref); ref 4 aged out.
		{Ref: 2, Intervals: fullRange},
		{Ref: 3, Intervals: tombstones.Intervals{{Mint: 0, Maxt: 100}}},
	}
	require.Equal(t, expected, stones)
}

// TestCheckpointV2HistogramsToV1 verifies that when a WAL contains V2 histogram
// records (where exponential and custom-bucket histograms are interleaved in a
// single record) and Checkpoint is asked to re-encode them using the V1 encoder,
// the custom-bucket histograms returned as leftover by the V1 encoder are not
// dropped. They must be re-encoded as a separate CustomBuckets(Float)Histogram
// record in the checkpoint.
func TestCheckpointV2HistogramsToV1(t *testing.T) {
	t.Parallel()

	// Converting a custom-only V2 record must retain earlier batched records.
	for _, floating := range []bool{false, true} {
		for _, nameLength := range []int{1, 100} {
			t.Run(fmt.Sprintf("custom-only/float=%t/nameLength=%d", floating, nameLength), func(t *testing.T) {
				dir := t.TempDir()
				encoder := record.Encoder{EnableSTStorage: true}
				series := []record.RefSeries{{Ref: 1, Labels: labels.FromStrings("__name__", strings.Repeat("a", nameLength))}}
				w, err := NewSize(nil, nil, dir, 128*1024, compression.None)
				require.NoError(t, err)
				require.NoError(t, w.Log(encoder.Series(series, nil)))
				var wire []byte
				if floating {
					input := []record.RefFloatHistogramSample{{Ref: 1, T: 10, FH: &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, Count: 1, Sum: 0.5, PositiveSpans: []histogram.Span{{Length: 1}}, PositiveBuckets: []float64{1}, CustomValues: []float64{1}}}}
					require.NoError(t, input[0].FH.Validate())
					wire, _ = encoder.FloatHistogramSamples(input, nil)
				} else {
					input := []record.RefHistogramSample{{Ref: 1, T: 10, H: &histogram.Histogram{Schema: histogram.CustomBucketsSchema, Count: 1, Sum: 0.5, PositiveSpans: []histogram.Span{{Length: 1}}, PositiveBuckets: []int64{1}, CustomValues: []float64{1}}}}
					require.NoError(t, input[0].H.Validate())
					wire, _ = encoder.HistogramSamples(input, nil)
				}
				require.NoError(t, w.Log(wire))
				require.NoError(t, w.Close())
				w, err = NewSize(nil, nil, dir, 128*1024, compression.None)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, w.Close()) })
				require.NotPanics(t, func() {
					_, err = Checkpoint(promslog.NewNopLogger(), w, 0, 0, func(chunks.HeadSeriesRef) bool { return true }, 0, false)
				})
				require.NoError(t, err)
				sr, err := NewSegmentsReader(CheckpointDir(dir, 0))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sr.Close()) })
				reader := NewReader(sr)
				decoder := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
				require.True(t, reader.Next())
				require.Equal(t, record.MinValidTime, decoder.Type(reader.Record()))
				require.True(t, reader.Next())
				require.Equal(t, record.Series, decoder.Type(reader.Record()))
				gotSeries, err := decoder.Series(reader.Record(), nil)
				require.NoError(t, err)
				require.Equal(t, series, gotSeries)
				require.True(t, reader.Next())
				if floating {
					require.Equal(t, record.CustomBucketsFloatHistogramSamples, decoder.Type(reader.Record()))
					got, err := decoder.FloatHistogramSamples(reader.Record(), nil)
					require.NoError(t, err)
					require.Equal(t, []record.RefFloatHistogramSample{{Ref: 1, T: 10, FH: &histogram.FloatHistogram{Schema: histogram.CustomBucketsSchema, Count: 1, Sum: 0.5, PositiveSpans: []histogram.Span{{Length: 1}}, PositiveBuckets: []float64{1}, CustomValues: []float64{1}}}}, got)
				} else {
					require.Equal(t, record.CustomBucketsHistogramSamples, decoder.Type(reader.Record()))
					got, err := decoder.HistogramSamples(reader.Record(), nil)
					require.NoError(t, err)
					require.Equal(t, []record.RefHistogramSample{{Ref: 1, T: 10, H: &histogram.Histogram{Schema: histogram.CustomBucketsSchema, Count: 1, Sum: 0.5, PositiveSpans: []histogram.Span{{Length: 1}}, PositiveBuckets: []int64{1}, CustomValues: []float64{1}}}}, got)
				}
				require.False(t, reader.Next())
				require.NoError(t, reader.Err())
			})
		}
	}

	expH := &histogram.Histogram{
		Count: 5, ZeroCount: 2, ZeroThreshold: 0.001, Sum: 18.4, Schema: 1,
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}, {Offset: 1, Length: 2}},
		PositiveBuckets: []int64{1, 1, -1, 0},
	}
	cbH := &histogram.Histogram{
		Count: 5, ZeroCount: 2, ZeroThreshold: 0.001, Sum: 18.4, Schema: histogram.CustomBucketsSchema,
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 2}, {Offset: 1, Length: 2}},
		PositiveBuckets: []int64{1, 1, -1, 0},
		CustomValues:    []float64{0, 1, 2, 3, 4},
	}

	dir := t.TempDir()

	encV2 := record.Encoder{EnableSTStorage: true}
	w, err := NewSize(nil, nil, dir, 128*1024, compression.None)
	require.NoError(t, err)

	require.NoError(t, w.Log(encV2.Series([]record.RefSeries{
		{Ref: 0, Labels: labels.FromStrings("a", "b", "c", "exp0")},
		{Ref: 1, Labels: labels.FromStrings("a", "b", "c", "cb1")},
		{Ref: 2, Labels: labels.FromStrings("a", "b", "c", "exp2")},
		{Ref: 3, Labels: labels.FromStrings("a", "b", "c", "cb3")},
	}, nil)))

	// V2 encoder writes exp and custom-bucket histograms into a single
	// HistogramSamplesV2 record (interleaved). Verify there is no leftover.
	histSamples := []record.RefHistogramSample{
		{Ref: 0, T: 1000, H: expH},
		{Ref: 1, T: 1000, H: cbH},
		{Ref: 0, T: 2000, H: expH},
		{Ref: 1, T: 2000, H: cbH},
	}
	histRec, leftover := encV2.HistogramSamples(histSamples, nil)
	require.Empty(t, leftover, "v2 encoder must not return leftover")
	require.NoError(t, w.Log(histRec))

	floatHistSamples := make([]record.RefFloatHistogramSample, len(histSamples))
	for i, h := range histSamples {
		floatHistSamples[i] = record.RefFloatHistogramSample{
			Ref: h.Ref + 2, // float series live at refs 2 and 3.
			T:   h.T,
			FH:  h.H.ToFloat(nil),
		}
	}
	floatHistRec, floatLeftover := encV2.FloatHistogramSamples(floatHistSamples, nil)
	require.Empty(t, floatLeftover, "v2 encoder must not return leftover")
	require.NoError(t, w.Log(floatHistRec))

	require.NoError(t, w.Close())

	_, last, err := Segments(w.Dir())
	require.NoError(t, err)

	// Re-open so Checkpoint can take a read lock on the directory.
	w, err = NewSize(nil, nil, dir, 128*1024, compression.None)
	require.NoError(t, err)
	t.Cleanup(func() { w.Close() })

	// Run Checkpoint with V1 encoding (enableSTStorage=false) to force the
	// V1 leftover path in checkpoint.go.
	stats, err := Checkpoint(promslog.NewNopLogger(), w, 0, last, func(_ chunks.HeadSeriesRef) bool { return true }, 0, false)
	require.NoError(t, err)
	require.Equal(t, len(histSamples)+len(floatHistSamples), stats.TotalSamples)
	require.Zero(t, stats.DroppedSamples, "no histogram samples should be dropped")

	cpDir := CheckpointDir(w.Dir(), last)
	sr, err := NewSegmentsReader(cpDir)
	require.NoError(t, err)
	t.Cleanup(func() { sr.Close() })

	dec := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
	r := NewReader(sr)

	// For each V1 record type we expect to see exactly 2 samples for a
	// specific series ref, with the matching UsesCustomBuckets flag.
	type expectation struct {
		ref           chunks.HeadSeriesRef
		usesCB        bool
		seen, samples int
	}
	expects := map[record.Type]*expectation{
		record.HistogramSamples:                   {ref: 0, usesCB: false},
		record.CustomBucketsHistogramSamples:      {ref: 1, usesCB: true},
		record.FloatHistogramSamples:              {ref: 2, usesCB: false},
		record.CustomBucketsFloatHistogramSamples: {ref: 3, usesCB: true},
	}

	for r.Next() {
		rec := r.Record()
		typ := dec.Type(rec)
		exp, ok := expects[typ]
		switch typ {
		case record.HistogramSamples, record.CustomBucketsHistogramSamples:
			hs, err := dec.HistogramSamples(rec, nil)
			require.NoError(t, err)
			exp.seen++
			exp.samples += len(hs)
			for _, h := range hs {
				require.Equal(t, exp.ref, h.Ref)
				require.Equal(t, exp.usesCB, h.H.UsesCustomBuckets())
			}
		case record.FloatHistogramSamples, record.CustomBucketsFloatHistogramSamples:
			fhs, err := dec.FloatHistogramSamples(rec, nil)
			require.NoError(t, err)
			exp.seen++
			exp.samples += len(fhs)
			for _, h := range fhs {
				require.Equal(t, exp.ref, h.Ref)
				require.Equal(t, exp.usesCB, h.FH.UsesCustomBuckets())
			}
		case record.HistogramSamplesV2, record.FloatHistogramSamplesV2:
			t.Fatalf("unexpected V2 record in V1 checkpoint: %v", typ)
		default:
			require.False(t, ok, "unhandled expected type %v", typ)
		}
	}
	require.NoError(t, r.Err())

	for typ, exp := range expects {
		require.Positive(t, exp.seen, "expected record type %v in checkpoint", typ)
		require.Equal(t, 2, exp.samples, "expected 2 samples in record type %v", typ)
	}
}

func TestCheckpointNoTmpFolderAfterError(t *testing.T) {
	for _, enableSTStorage := range []bool{false, true} {
		t.Run("enableSTStorage="+strconv.FormatBool(enableSTStorage), func(t *testing.T) {
			// Create a new wlog with invalid data.
			dir := t.TempDir()
			w, err := NewSize(nil, nil, dir, 64*1024, compression.None)
			require.NoError(t, err)
			enc := record.Encoder{EnableSTStorage: enableSTStorage}
			require.NoError(t, w.Log(enc.Series([]record.RefSeries{
				{Ref: 0, Labels: labels.FromStrings("a", "b", "c", "2")},
			}, nil)))
			require.NoError(t, w.Close())

			// Corrupt data.
			f, err := os.OpenFile(filepath.Join(w.Dir(), "00000000"), os.O_WRONLY, 0o666)
			require.NoError(t, err)
			_, err = f.WriteAt([]byte{42}, 1)
			require.NoError(t, err)
			require.NoError(t, f.Close())

			// Run the checkpoint and since the wlog contains corrupt data this should return an error.
			_, err = Checkpoint(promslog.NewNopLogger(), w, 0, 1, nil, 0, enableSTStorage)
			require.Error(t, err)

			// Walk the wlog dir to make sure there are no tmp folder left behind after the error.
			err = filepath.Walk(w.Dir(), func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return fmt.Errorf("access err %q: %w", path, err)
				}
				if info.IsDir() && strings.HasSuffix(info.Name(), ".tmp") {
					return fmt.Errorf("wlog dir contains temporary folder:%s", info.Name())
				}
				return nil
			})
			require.NoError(t, err)
		})
	}
}

func TestCheckpointDeletesTemporaryCheckpoints(t *testing.T) {
	dir := t.TempDir()

	// Create one tmp checkpoint directory
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "checkpoint.00001000.tmp"), 0o777))

	w, err := New(nil, nil, dir, compression.None)
	require.NoError(t, err)
	defer w.Close()

	_, err = Checkpoint(promslog.NewNopLogger(), w, 0, 1000, func(_ chunks.HeadSeriesRef) bool { return true }, 1000, false)
	require.NoError(t, err)

	files, err := os.ReadDir(dir)
	require.NoError(t, err)

	var actualDirectories []string
	for _, f := range files {
		if !f.IsDir() {
			continue
		}
		actualDirectories = append(actualDirectories, f.Name())
	}
	require.Equal(t, []string{"checkpoint.00001000"}, actualDirectories)
}

func TestDeleteTempCheckpoints(t *testing.T) {
	testCases := []struct {
		name                          string
		checkpointDirectoriesToCreate []string
		expectedDirectories           []string
	}{
		{
			name:                          "no tmp checkpoints",
			checkpointDirectoriesToCreate: nil,
			expectedDirectories:           nil,
		},
		{
			name:                          "one tmp checkpoint",
			checkpointDirectoriesToCreate: []string{"checkpoint.00001000.tmp"},
			expectedDirectories:           nil,
		},
		{
			name:                          "many tmp checkpoints",
			checkpointDirectoriesToCreate: []string{"checkpoint.00000001.tmp", "checkpoint.00001000.tmp", "checkpoint.00002000.tmp"},
			expectedDirectories:           nil,
		},
		{
			name:                          "mix of tmp and regular checkpoints",
			checkpointDirectoriesToCreate: []string{"checkpoint.00000001", "checkpoint.00000001.tmp", "checkpoint.00001000.tmp", "checkpoint.00002000"},
			expectedDirectories:           []string{"checkpoint.00000001", "checkpoint.00002000"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, fn := range tc.checkpointDirectoriesToCreate {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, fn), 0o777))
			}

			require.NoError(t, DeleteTempCheckpoints(promslog.NewNopLogger(), dir))

			files, err := os.ReadDir(dir)
			require.NoError(t, err)

			var actualDirectories []string
			for _, f := range files {
				if !f.IsDir() {
					continue
				}
				actualDirectories = append(actualDirectories, f.Name())
			}
			require.Equal(t, tc.expectedDirectories, actualDirectories)
		})
	}
}

// benchHelpText returns roughly helpLen bytes of descriptive text for a metric.
func benchHelpText(helpLen, metric int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Total number of requests handled by metric_%d_total, partitioned by method and response code.", metric)
	for sb.Len() < helpLen {
		sb.WriteString(" Further detail about what this metric counts and how to interpret it.")
	}
	return sb.String()[:helpLen]
}

// BenchmarkCheckpointMetadata covers both sides of the metadata records a
// checkpoint writes: building them in Checkpoint, and reading them back the way
// WAL replay and the remote write watcher do.
//
// Help text is emitted once per metric and shared by all of that metric's
// series, which is what an exporter produces. helpLen is what a real target was
// measured emitting, and metadata bytes per series is what drives record size.
func BenchmarkCheckpointMetadata(b *testing.B) {
	const (
		seriesPerMetric = 100
		inputBatch      = 1000
		helpLen         = 400
	)

	dirSize := func(b *testing.B, dir string) int64 {
		entries, err := os.ReadDir(dir)
		require.NoError(b, err)
		var size int64
		for _, e := range entries {
			info, err := e.Info()
			require.NoError(b, err)
			size += info.Size()
		}
		return size
	}

	// Cost scales linearly with the series count; 300k is roughly what the
	// feature was benchmarked against upstream.
	for _, numSeries := range []int{100_000, 300_000} {
		b.Run(fmt.Sprintf("series=%d", numSeries), func(b *testing.B) {
			dir := b.TempDir()
			var enc record.Encoder

			helpByMetric := make([]string, numSeries/seriesPerMetric+1)
			for m := range helpByMetric {
				helpByMetric[m] = benchHelpText(helpLen, m)
			}

			// Start above 0 so the checkpoint Checkpoint writes does not collide
			// with the source segments.
			seg, err := CreateSegment(dir, 1)
			require.NoError(b, err)
			require.NoError(b, seg.Close())

			w, err := NewSize(nil, nil, dir, 8*1024*1024, compression.Snappy)
			require.NoError(b, err)

			series := make([]record.RefSeries, 0, inputBatch)
			meta := make([]record.RefMetadata, 0, inputBatch)
			samples := make([]record.RefSample, 0, inputBatch)
			flush := func() {
				require.NoError(b, w.Log(enc.Series(series, nil), enc.Metadata(meta, nil), enc.Samples(samples, nil)))
				series, meta, samples = series[:0], meta[:0], samples[:0]
			}
			for i := range numSeries {
				ref := chunks.HeadSeriesRef(i + 1)
				metric := i / seriesPerMetric
				series = append(series, record.RefSeries{
					Ref: ref,
					Labels: labels.FromStrings(
						"__name__", fmt.Sprintf("metric_%d_total", metric),
						"instance", strconv.Itoa(i%seriesPerMetric),
						"job", "bench",
					),
				})
				meta = append(meta, record.RefMetadata{
					Ref:  ref,
					Type: record.GetMetricType(model.MetricTypeCounter),
					Unit: "seconds",
					Help: helpByMetric[metric],
				})
				samples = append(samples, record.RefSample{Ref: ref, T: 1, V: float64(i)})
				if len(series) == inputBatch {
					flush()
				}
			}
			if len(series) > 0 {
				flush()
			}

			first, last, err := Segments(dir)
			require.NoError(b, err)
			require.NoError(b, w.Close())

			keep := func(chunks.HeadSeriesRef) bool { return true }
			cpDir := CheckpointDir(dir, last)

			b.Run("write", func(b *testing.B) {
				// Batching splits one record into many, which costs a little
				// compressed size, so the benchmark reports it.
				var checkpointSize int64

				b.ReportAllocs()
				for b.Loop() {
					_, err := Checkpoint(promslog.NewNopLogger(), w, first, last, keep, 0, false)
					require.NoError(b, err)

					b.StopTimer()
					checkpointSize = dirSize(b, cpDir)
					require.NoError(b, os.RemoveAll(cpDir))
					b.StartTimer()
				}
				b.ReportMetric(float64(checkpointSize), "checkpoint_size")
			})

			b.Run("read", func(b *testing.B) {
				_, err := Checkpoint(promslog.NewNopLogger(), w, first, last, keep, 0, false)
				require.NoError(b, err)
				b.Cleanup(func() { require.NoError(b, os.RemoveAll(cpDir)) })

				b.ReportAllocs()
				for b.Loop() {
					sr, err := NewSegmentsReader(cpDir)
					require.NoError(b, err)

					var (
						dec  = record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
						r    = NewReader(sr)
						meta []record.RefMetadata
						read int
					)
					for r.Next() {
						rec := r.Record()
						if dec.Type(rec) != record.Metadata {
							continue
						}
						meta, err = dec.Metadata(rec, meta[:0])
						require.NoError(b, err)
						read += len(meta)
					}
					require.NoError(b, r.Err())
					require.NoError(b, sr.Close())
					require.Equal(b, numSeries, read)
				}
			})
		})
	}
}
