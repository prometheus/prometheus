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

package agent

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/storage/remote"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
	"github.com/prometheus/prometheus/tsdb/wlog"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestDB_InvalidSeries_AppendV2(t *testing.T) {
	s := createTestAgentDB(t, nil, DefaultOptions())
	defer s.Close()

	app := s.AppenderV2(context.Background())
	t.Run("Samples", func(t *testing.T) {
		_, err := app.Append(0, labels.Labels{}, 0, 0, 0, nil, nil, storage.AOptions{})
		require.ErrorIs(t, err, tsdb.ErrInvalidSample, "should reject empty labels")

		_, err = app.Append(0, labels.FromStrings("a", "1", "a", "2"), 0, 0, 0, nil, nil, storage.AOptions{})
		require.ErrorIs(t, err, tsdb.ErrInvalidSample, "should reject duplicate labels")
	})

	t.Run("Histograms", func(t *testing.T) {
		_, err := app.Append(0, labels.Labels{}, 0, 0, 0, tsdbutil.GenerateTestHistograms(1)[0], nil, storage.AOptions{})
		require.ErrorIs(t, err, tsdb.ErrInvalidSample, "should reject empty labels")

		_, err = app.Append(0, labels.FromStrings("a", "1", "a", "2"), 0, 0, 0, tsdbutil.GenerateTestHistograms(1)[0], nil, storage.AOptions{})
		require.ErrorIs(t, err, tsdb.ErrInvalidSample, "should reject duplicate labels")
	})

	t.Run("Exemplars", func(t *testing.T) {
		e := exemplar.Exemplar{Labels: labels.FromStrings("a", "1", "a", "2")}
		_, err := app.Append(0, labels.FromStrings("a", "1"), 0, 0, 0, nil, nil, storage.AOptions{
			Exemplars: []exemplar.Exemplar{e},
		})
		partErr := &storage.AppendPartialError{}
		require.ErrorAs(t, err, &partErr)
		require.Len(t, partErr.ExemplarErrors, 1)
		require.ErrorIs(t, partErr.ExemplarErrors[0], tsdb.ErrInvalidExemplar, "should reject duplicate labels")

		e = exemplar.Exemplar{Labels: labels.FromStrings("a_somewhat_long_trace_id", "nYJSNtFrFTY37VR7mHzEE/LIDt7cdAQcuOzFajgmLDAdBSRHYPDzrxhMA4zz7el8naI/AoXFv9/e/G0vcETcIoNUi3OieeLfaIRQci2oa")}
		_, err = app.Append(0, labels.FromStrings("a", "2"), 0, 0, 0, nil, nil, storage.AOptions{
			Exemplars: []exemplar.Exemplar{{Labels: labels.FromStrings("a", "1")}, e},
		})
		partErr = &storage.AppendPartialError{}
		require.ErrorAs(t, err, &partErr)
		require.Len(t, partErr.ExemplarErrors, 1)
		require.ErrorIs(t, partErr.ExemplarErrors[0], storage.ErrExemplarLabelLength, "should reject too long label length")
		require.Equal(t, 1, partErr.ExemplarErrors[0].Index, "should report the position of the rejected exemplar")

		// Inverse check.
		e = exemplar.Exemplar{Labels: labels.FromStrings("a", "1"), Value: 20, Ts: 10, HasTs: true}
		_, err = app.Append(0, labels.FromStrings("a", "1"), 0, 0, 0, nil, nil, storage.AOptions{
			Exemplars: []exemplar.Exemplar{e},
		})
		require.NoError(t, err, "should not reject valid exemplars")
	})
}

// TestCommit_AppendV2 tests Appender commit.
// TODO(bwplotka): Rewrite this so Refs are generated, then appended, then expected so we test the
// exact data durability.
func TestCommit_AppendV2(t *testing.T) {
	const (
		numDatapoints = 1000
		numHistograms = 100
		numSeries     = 8
	)
	for _, enableSTStorage := range []bool{false, true} {
		t.Run("enableSTStorage="+strconv.FormatBool(enableSTStorage), func(t *testing.T) {
			opts := DefaultOptions()
			opts.EnableSTStorage = enableSTStorage
			s := createTestAgentDB(t, nil, opts)

			var (
				expectedSampleSTs []int64
				gotSampleSTs      []int64

				expectedHistogramSTs []int64
				gotHistogramSTs      []int64

				expectedFloatHistogramSTs []int64
				gotFloatHistogramSTs      []int64
			)
			if enableSTStorage {
				expectedSampleSTs = make([]int64, 0, numSeries*numDatapoints)
				gotSampleSTs = make([]int64, 0, numSeries*numDatapoints)

				expectedHistogramSTs = make([]int64, 0, numSeries*numHistograms*2)
				gotHistogramSTs = make([]int64, 0, numSeries*numHistograms*2)

				expectedFloatHistogramSTs = make([]int64, 0, numSeries*numHistograms*2)
				gotFloatHistogramSTs = make([]int64, 0, numSeries*numHistograms*2)
			}

			app := s.AppenderV2(t.Context())
			lbls := labelsForTest(t.Name(), numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				for i := range numDatapoints {
					sample := chunks.GenerateSamples(0, 1)
					st := int64(i + 1234)
					_, err := app.Append(0, lset, st, sample[0].T()+2000, sample[0].F(), nil, nil, storage.AOptions{
						Exemplars: []exemplar.Exemplar{{
							Labels: lset,
							Ts:     sample[0].T() + int64(i) + 2000,
							Value:  sample[0].F(),
							HasTs:  true,
						}},
					})
					require.NoError(t, err)
					if enableSTStorage {
						expectedSampleSTs = append(expectedSampleSTs, st)
					}
				}
			}

			lbls = labelsForTest(t.Name()+"_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				histograms := tsdbutil.GenerateTestHistograms(numHistograms)

				for i := range numHistograms {
					st := int64(i + 2234)
					_, err := app.Append(0, lset, st, int64(i+2000), 0, histograms[i], nil, storage.AOptions{})
					require.NoError(t, err)
					if enableSTStorage {
						expectedHistogramSTs = append(expectedHistogramSTs, st)
					}
				}
			}

			lbls = labelsForTest(t.Name()+"_custom_buckets_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				customBucketHistograms := tsdbutil.GenerateTestCustomBucketsHistograms(numHistograms)

				for i := range numHistograms {
					st := int64(i + 3234)
					_, err := app.Append(0, lset, st, int64(i+2000), 0, customBucketHistograms[i], nil, storage.AOptions{})
					require.NoError(t, err)
					if enableSTStorage {
						expectedHistogramSTs = append(expectedHistogramSTs, st)
					}
				}
			}

			lbls = labelsForTest(t.Name()+"_float_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				floatHistograms := tsdbutil.GenerateTestFloatHistograms(numHistograms)

				for i := range numHistograms {
					st := int64(i + 4234)
					_, err := app.Append(0, lset, st, int64(i+2000), 0, nil, floatHistograms[i], storage.AOptions{})
					require.NoError(t, err)
					if enableSTStorage {
						expectedFloatHistogramSTs = append(expectedFloatHistogramSTs, st)
					}
				}
			}

			lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				customBucketFloatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numHistograms)

				for i := range numHistograms {
					st := int64(i + 5234)
					_, err := app.Append(0, lset, st, int64(i+2000), 0, nil, customBucketFloatHistograms[i], storage.AOptions{})
					require.NoError(t, err)
					if enableSTStorage {
						expectedFloatHistogramSTs = append(expectedFloatHistogramSTs, st)
					}
				}
			}

			require.NoError(t, app.Commit())
			require.NoError(t, s.Close())

			sr, err := wlog.NewSegmentsReader(s.wal.Dir())
			require.NoError(t, err)
			defer func() {
				require.NoError(t, sr.Close())
			}()

			// Read records from WAL and check for expected count of series, samples, and exemplars.
			var (
				r   = wlog.NewReader(sr)
				dec = record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())

				walSeriesCount, walSamplesCount, walExemplarsCount, walHistogramCount, walFloatHistogramCount int
			)
			for r.Next() {
				rec := r.Record()
				switch dec.Type(rec) {
				case record.Series:
					var series []record.RefSeries
					series, err = dec.Series(rec, series)
					require.NoError(t, err)
					walSeriesCount += len(series)

				case record.Samples:
					if enableSTStorage {
						t.Error("Got V1 Samples when ST enabled")
					}
					var samples []record.RefSample
					samples, err = dec.Samples(rec, samples)
					require.NoError(t, err)
					walSamplesCount += len(samples)
				case record.SamplesV2:
					if !enableSTStorage {
						t.Error("Got V2 Samples when ST disabled")
					}
					var samples []record.RefSample
					samples, err = dec.Samples(rec, samples)
					require.NoError(t, err)

					for _, s := range samples {
						gotSampleSTs = append(gotSampleSTs, s.ST)
					}
					walSamplesCount += len(samples)

				case record.HistogramSamples, record.CustomBucketsHistogramSamples:
					if enableSTStorage {
						t.Error("Got V1 Samples when ST enabled")
					}
					var histograms []record.RefHistogramSample
					histograms, err = dec.HistogramSamples(rec, histograms)
					require.NoError(t, err)
					walHistogramCount += len(histograms)

				case record.HistogramSamplesV2:
					if !enableSTStorage {
						t.Error("Got V2 Samples when ST disabled")
					}
					var histograms []record.RefHistogramSample
					histograms, err = dec.HistogramSamples(rec, histograms)
					require.NoError(t, err)
					for _, h := range histograms {
						gotHistogramSTs = append(gotHistogramSTs, h.ST)
					}
					walHistogramCount += len(histograms)

				case record.FloatHistogramSamples, record.CustomBucketsFloatHistogramSamples:
					if enableSTStorage {
						t.Error("Got V1 Samples when ST enabled")
					}
					var floatHistograms []record.RefFloatHistogramSample
					floatHistograms, err = dec.FloatHistogramSamples(rec, floatHistograms)
					require.NoError(t, err)
					walFloatHistogramCount += len(floatHistograms)

				case record.FloatHistogramSamplesV2:
					if !enableSTStorage {
						t.Error("Got V2 Samples when ST disabled")
					}
					var floatHistograms []record.RefFloatHistogramSample
					floatHistograms, err = dec.FloatHistogramSamples(rec, floatHistograms)
					require.NoError(t, err)
					for _, h := range floatHistograms {
						gotFloatHistogramSTs = append(gotFloatHistogramSTs, h.ST)
					}
					walFloatHistogramCount += len(floatHistograms)

				case record.Exemplars:
					var exemplars []record.RefExemplar
					exemplars, err = dec.Exemplars(rec, exemplars)
					require.NoError(t, err)
					walExemplarsCount += len(exemplars)

				default:
				}
			}

			// Check that the WAL contained the same number of committed series/samples/exemplars.
			require.Equal(t, numSeries*5, walSeriesCount, "unexpected number of series")
			require.Equal(t, numSeries*numDatapoints, walSamplesCount, "unexpected number of samples")
			require.Equal(t, expectedSampleSTs, gotSampleSTs, "unexpected STs received")
			require.Equal(t, numSeries*numDatapoints, walExemplarsCount, "unexpected number of exemplars")
			require.Equal(t, numSeries*numHistograms*2, walHistogramCount, "unexpected number of histograms")
			require.Equal(t, numSeries*numHistograms*2, walFloatHistogramCount, "unexpected number of float histograms")
			require.Equal(t, expectedHistogramSTs, gotHistogramSTs, "unexpected histogram STs received")
			require.Equal(t, expectedFloatHistogramSTs, gotFloatHistogramSTs, "unexpected float histogram STs received")

			// Check that we can still create an AppenderV2.
			// Regression test against https://github.com/prometheus/prometheus/issues/17800.
			_ = s.AppenderV2(t.Context())
		})
	}
}

func TestRollbackAppendV2(t *testing.T) {
	const (
		numDatapoints = 1000
		numHistograms = 100
		numSeries     = 8
	)

	for _, enableSTStorage := range []bool{false, true} {
		opts := DefaultOptions()
		opts.EnableSTStorage = enableSTStorage
		s := createTestAgentDB(t, nil, opts)
		app := s.AppenderV2(context.TODO())

		lbls := labelsForTest(t.Name(), numSeries)
		for _, l := range lbls {
			lset := labels.New(l...)

			for i := range numDatapoints {
				sample := chunks.GenerateSamples(0, 1)
				_, err := app.Append(0, lset, int64(i), sample[0].T()+2000, sample[0].F(), nil, nil, storage.AOptions{})
				require.NoError(t, err)
			}
		}

		lbls = labelsForTest(t.Name()+"_histogram", numSeries)
		for _, l := range lbls {
			lset := labels.New(l...)

			histograms := tsdbutil.GenerateTestHistograms(numHistograms)

			for i := range numHistograms {
				_, err := app.Append(0, lset, int64(i), int64(i+2000), 0, histograms[i], nil, storage.AOptions{})
				require.NoError(t, err)
			}
		}

		lbls = labelsForTest(t.Name()+"_custom_buckets_histogram", numSeries)
		for _, l := range lbls {
			lset := labels.New(l...)

			histograms := tsdbutil.GenerateTestCustomBucketsHistograms(numHistograms)

			for i := range numHistograms {
				_, err := app.Append(0, lset, int64(i), int64(i+2000), 0, histograms[i], nil, storage.AOptions{})
				require.NoError(t, err)
			}
		}

		lbls = labelsForTest(t.Name()+"_float_histogram", numSeries)
		for _, l := range lbls {
			lset := labels.New(l...)

			floatHistograms := tsdbutil.GenerateTestFloatHistograms(numHistograms)

			for i := range numHistograms {
				_, err := app.Append(0, lset, int64(i), int64(i+2000), 0, nil, floatHistograms[i], storage.AOptions{})
				require.NoError(t, err)
			}
		}

		lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram", numSeries)
		for _, l := range lbls {
			lset := labels.New(l...)

			floatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numHistograms)

			for i := range numHistograms {
				_, err := app.Append(0, lset, int64(i), int64(i+2000), 0, nil, floatHistograms[i], storage.AOptions{})
				require.NoError(t, err)
			}
		}

		// Do a rollback, which should clear uncommitted data. A followup call to
		// commit should persist nothing to the WAL.
		require.NoError(t, app.Rollback())
		require.NoError(t, app.Commit())
		require.NoError(t, s.Close())

		sr, err := wlog.NewSegmentsReader(s.wal.Dir())
		require.NoError(t, err)
		defer func() {
			require.NoError(t, sr.Close())
		}()

		// Read records from WAL and check for expected count of series and samples.
		var (
			r   = wlog.NewReader(sr)
			dec = record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())

			walSeriesCount int
		)
		for r.Next() {
			rec := r.Record()
			switch dec.Type(rec) {
			case record.Series:
				var series []record.RefSeries
				series, err = dec.Series(rec, series)
				require.NoError(t, err)
				walSeriesCount += len(series)

			case record.Samples, record.SamplesV2:
				t.Error("should not have found samples")

			case record.Exemplars:
				t.Error("should not have found exemplars")

			case record.HistogramSamples, record.CustomBucketsHistogramSamples, record.FloatHistogramSamples, record.CustomBucketsFloatHistogramSamples, record.HistogramSamplesV2, record.FloatHistogramSamplesV2:
				t.Error("should not have found histograms")

			default:
			}
		}

		// Check that only series get stored after calling Rollback.
		require.Equal(t, numSeries*5, walSeriesCount, "series should have been written to WAL")
	}
}

func TestFullTruncateWAL_AppendV2(t *testing.T) {
	const (
		numDatapoints = 1000
		numHistograms = 100
		numSeries     = 800
		lastTs        = 500
	)

	reg := prometheus.NewRegistry()
	opts := DefaultOptions()
	opts.TruncateFrequency = time.Minute * 2

	s := createTestAgentDB(t, reg, opts)
	defer func() {
		require.NoError(t, s.Close())
	}()
	app := s.AppenderV2(context.TODO())

	lbls := labelsForTest(t.Name(), numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		for range numDatapoints {
			_, err := app.Append(0, lset, 0, int64(lastTs), 0, nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestHistograms(numHistograms)

		for i := range numHistograms {
			_, err := app.Append(0, lset, 0, int64(lastTs), 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestCustomBucketsHistograms(numHistograms)

		for i := range numHistograms {
			_, err := app.Append(0, lset, 0, int64(lastTs), 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_float_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestFloatHistograms(numHistograms)

		for i := range numHistograms {
			_, err := app.Append(0, lset, 0, int64(lastTs), 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numHistograms)

		for i := range numHistograms {
			_, err := app.Append(0, lset, 0, int64(lastTs), 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	// Truncate WAL with mint to GC all the samples.
	s.truncate(lastTs + 1)

	m := gatherFamily(t, reg, "prometheus_agent_deleted_series")
	require.Equal(t, float64(numSeries*5), m.Metric[0].Gauge.GetValue(), "agent wal truncate mismatch of deleted series count")
}

func TestPartialTruncateWAL_AppendV2(t *testing.T) {
	const (
		numDatapoints = 1000
		numSeries     = 800
	)

	opts := DefaultOptions()

	reg := prometheus.NewRegistry()
	s := createTestAgentDB(t, reg, opts)
	defer func() {
		require.NoError(t, s.Close())
	}()
	app := s.AppenderV2(context.TODO())

	// Create first batch of 800 series with 1000 data-points with a fixed lastTs as 500.
	var lastTs int64 = 500
	lbls := labelsForTest(t.Name()+"batch-1", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		for range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_histogram_batch-1", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_histogram_batch-1", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestCustomBucketsHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_float_histogram_batch-1", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestFloatHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram_batch-1", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	// Create second batch of 800 series with 1000 data-points with a fixed lastTs as 600.
	lastTs = 600
	lbls = labelsForTest(t.Name()+"batch-2", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		for range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_histogram_batch-2", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_histogram_batch-2", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestCustomBucketsHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_float_histogram_batch-2", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestFloatHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram_batch-2", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numDatapoints)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, lastTs, 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	// Truncate WAL with mint to GC only the first batch of 800 series and retaining 2nd batch of 800 series.
	s.truncate(lastTs - 1)

	m := gatherFamily(t, reg, "prometheus_agent_deleted_series")
	require.Len(t, m.Metric, 1)
	require.Equal(t, float64(numSeries*5), m.Metric[0].Gauge.GetValue(), "agent wal truncate mismatch of deleted series count")
}

func TestWALReplay_AppendV2(t *testing.T) {
	const (
		numDatapoints = 1000
		numHistograms = 100
		numSeries     = 8
		lastTs        = 500
	)

	var enc record.Encoder
	for _, tc := range []struct {
		name   string
		record []byte
	}{
		{name: "baseline"},
		{name: "unknown", record: []byte{255, 1, 2, 3}},
		{name: "min valid time", record: enc.MinValidTime(100, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := createTestAgentDB(t, nil, DefaultOptions())
			if tc.record != nil {
				// Valid records following an ignored type must still be replayed.
				require.NoError(t, s.wal.Log(tc.record))
			}
			app := s.AppenderV2(context.TODO())

			lbls := labelsForTest(t.Name(), numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				for range numDatapoints {
					_, err := app.Append(0, lset, 0, lastTs, 0, nil, nil, storage.AOptions{})
					require.NoError(t, err)
				}
			}

			lbls = labelsForTest(t.Name()+"_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				histograms := tsdbutil.GenerateTestHistograms(numHistograms)

				for i := range numHistograms {
					_, err := app.Append(0, lset, 0, lastTs, 0, histograms[i], nil, storage.AOptions{})
					require.NoError(t, err)
				}
			}

			lbls = labelsForTest(t.Name()+"_custom_buckets_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				histograms := tsdbutil.GenerateTestCustomBucketsHistograms(numHistograms)

				for i := range numHistograms {
					_, err := app.Append(0, lset, 0, lastTs, 0, histograms[i], nil, storage.AOptions{})
					require.NoError(t, err)
				}
			}

			lbls = labelsForTest(t.Name()+"_float_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				floatHistograms := tsdbutil.GenerateTestFloatHistograms(numHistograms)

				for i := range numHistograms {
					_, err := app.Append(0, lset, 0, lastTs, 0, nil, floatHistograms[i], storage.AOptions{})
					require.NoError(t, err)
				}
			}

			lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram", numSeries)
			for _, l := range lbls {
				lset := labels.New(l...)

				floatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numHistograms)

				for i := range numHistograms {
					_, err := app.Append(0, lset, 0, lastTs, 0, nil, floatHistograms[i], storage.AOptions{})
					require.NoError(t, err)
				}
			}

			require.NoError(t, app.Commit())
			require.NoError(t, s.Close())

			// Hack: s.wal.Dir() is the /wal subdirectory of the original storage path.
			// We need the original directory so we can recreate the storage for replay.
			storageDir := filepath.Dir(s.wal.Dir())

			// Replay twice to ensure unknown records do not trigger destructive WAL repair.
			for range 2 {
				reg := prometheus.NewRegistry()
				replayStorage, err := Open(s.logger, reg, nil, storageDir, s.opts)
				if err != nil {
					t.Fatalf("unable to create storage for the agent: %v", err)
				}

				// Check if all the series are retrieved back from the WAL.
				m := gatherFamily(t, reg, "prometheus_agent_active_series")
				require.Equal(t, float64(numSeries*5), m.Metric[0].Gauge.GetValue(), "agent wal replay mismatch of active series count")

				// Check if lastTs of the samples retrieved from the WAL is retained.
				metrics := replayStorage.series.series
				for i := range metrics {
					mp := metrics[i]
					for _, v := range mp {
						require.Equal(t, v.lastTs, int64(lastTs))
					}
				}
				require.NoError(t, replayStorage.Close())
			}
		})
	}
}

func Test_ExistingWAL_NextRef_AppendV2(t *testing.T) {
	dbDir := t.TempDir()
	rs := remote.NewStorage(promslog.NewNopLogger(), nil, startTime, dbDir, time.Second*30, nil, false, false, false, false)
	defer func() {
		require.NoError(t, rs.Close())
	}()

	db, err := Open(promslog.NewNopLogger(), nil, rs, dbDir, DefaultOptions())
	require.NoError(t, err)

	seriesCount := 10

	// Append <seriesCount> series
	app := db.AppenderV2(context.Background())
	for i := range seriesCount {
		lset := labels.FromStrings(model.MetricNameLabel, fmt.Sprintf("series_%d", i))
		_, err := app.Append(0, lset, 0, 0, 100, nil, nil, storage.AOptions{})
		require.NoError(t, err)
	}

	histogramCount := 10
	histograms := tsdbutil.GenerateTestHistograms(histogramCount)
	// Append <histogramCount> series
	for i := range histogramCount {
		lset := labels.FromStrings(model.MetricNameLabel, fmt.Sprintf("histogram_%d", i))
		_, err := app.Append(0, lset, 0, 0, 0, histograms[i], nil, storage.AOptions{})
		require.NoError(t, err)
	}
	require.NoError(t, app.Commit())

	// Truncate the WAL to force creation of a new segment.
	require.NoError(t, db.truncate(0))
	require.NoError(t, db.Close())

	// Create a new storage and see what nextRef is initialized to.
	db, err = Open(promslog.NewNopLogger(), nil, rs, dbDir, DefaultOptions())
	require.NoError(t, err)
	defer func() {
		require.NoError(t, db.Close())
	}()

	require.Equal(t, uint64(seriesCount+histogramCount), db.nextRef.Load(), "nextRef should be equal to the number of series written across the entire WAL")
}

func TestStorage_DuplicateExemplarsIgnored_AppendV2(t *testing.T) {
	s := createTestAgentDB(t, nil, DefaultOptions())
	app := s.AppenderV2(context.Background())
	defer s.Close()

	// Write a few exemplars to our appender and call Commit().
	// If the Labels, Value or Timestamp are different than the last exemplar,
	// then a new one should be appended; Otherwise, it should be skipped.
	e1 := exemplar.Exemplar{Labels: labels.FromStrings("a", "1"), Value: 20, Ts: 10, HasTs: true}
	e2 := exemplar.Exemplar{Labels: labels.FromStrings("b", "2"), Value: 20, Ts: 10, HasTs: true}
	e3 := exemplar.Exemplar{Labels: labels.FromStrings("b", "2"), Value: 42, Ts: 10, HasTs: true}
	e4 := exemplar.Exemplar{Labels: labels.FromStrings("b", "2"), Value: 42, Ts: 25, HasTs: true}

	_, err := app.Append(0, labels.FromStrings("a", "1"), 0, 0, 0, nil, nil, storage.AOptions{
		Exemplars: []exemplar.Exemplar{e1, e1, e2, e2, e2, e3, e3, e4, e4},
	})
	require.NoError(t, err, "should not reject valid series")
	require.NoError(t, app.Commit())

	// Read back what was written to the WAL.
	var walExemplarsCount int
	sr, err := wlog.NewSegmentsReader(s.wal.Dir())
	require.NoError(t, err)
	defer sr.Close()
	r := wlog.NewReader(sr)

	dec := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
	for r.Next() {
		rec := r.Record()
		if dec.Type(rec) == record.Exemplars {
			var exemplars []record.RefExemplar
			exemplars, err = dec.Exemplars(rec, exemplars)
			require.NoError(t, err)
			walExemplarsCount += len(exemplars)
		}
	}

	// We had 9 calls to AppendExemplar but only 4 of those should have gotten through.
	require.Equal(t, 4, walExemplarsCount)
}

func TestStorage_AppendExemplars_AppendV2(t *testing.T) {
	s := createTestAgentDB(t, nil, DefaultOptions())
	defer s.Close()

	app, ok := s.AppenderV2(context.Background()).(storage.ExemplarAppenderV2)
	require.True(t, ok)

	// Unknown series should return storage.ErrNotFound.
	_, err := app.AppendExemplars(0, labels.FromStrings("a", "unknown"), []exemplar.Exemplar{{Labels: labels.FromStrings("id", "1"), Value: 1, Ts: 10}})
	require.ErrorIs(t, err, storage.ErrNotFound)

	lset := labels.FromStrings("a", "1")
	ref, err := app.Append(0, lset, 0, 10, 1, nil, nil, storage.AOptions{})
	require.NoError(t, err)

	// Empty exemplars slice should still validate series and return SeriesRef.
	retRef, err := app.AppendExemplars(ref, lset, nil)
	require.NoError(t, err)
	require.Equal(t, ref, retRef)

	e1 := exemplar.Exemplar{Labels: labels.FromStrings("id", "1"), Value: 20, Ts: 10, HasTs: true}
	e2 := exemplar.Exemplar{Labels: labels.FromStrings("id", "2"), Value: 42, Ts: 25, HasTs: true}

	// Append via ref.
	retRef, err = app.AppendExemplars(ref, labels.EmptyLabels(), []exemplar.Exemplar{e1, e1})
	require.NoError(t, err)
	require.Equal(t, ref, retRef)

	// Append via labels lookup (with empty label value that gets canonicalized).
	retRef, err = app.AppendExemplars(0, labels.FromStrings("a", "1", "empty", ""), []exemplar.Exemplar{e2})
	require.NoError(t, err)
	require.Equal(t, ref, retRef)

	require.NoError(t, app.Commit())

	var walExemplarsCount int
	sr, err := wlog.NewSegmentsReader(s.wal.Dir())
	require.NoError(t, err)
	defer sr.Close()
	r := wlog.NewReader(sr)

	dec := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
	for r.Next() {
		rec := r.Record()
		if dec.Type(rec) == record.Exemplars {
			var exemplars []record.RefExemplar
			exemplars, err = dec.Exemplars(rec, exemplars)
			require.NoError(t, err)
			walExemplarsCount += len(exemplars)
		}
	}
	require.Equal(t, 2, walExemplarsCount)
}

func TestDBAllowOOOSamples_AppendV2(t *testing.T) {
	const (
		numDatapoints = 5
		numHistograms = 5
		numSeries     = 4
		offset        = 100
	)

	reg := prometheus.NewRegistry()
	opts := DefaultOptions()
	opts.OutOfOrderTimeWindow = math.MaxInt64
	s := createTestAgentDB(t, reg, opts)
	app := s.AppenderV2(context.TODO())

	// Let's add some samples in the [offset, offset+numDatapoints) range.
	lbls := labelsForTest(t.Name(), numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		for i := offset; i < numDatapoints+offset; i++ {
			_, err := app.Append(0, lset, 0, int64(i), float64(i), nil, nil, storage.AOptions{
				Exemplars: []exemplar.Exemplar{{
					Labels: lset,
					Ts:     int64(i) * 2,
					Value:  float64(i),
					HasTs:  true,
				}},
			})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestHistograms(numHistograms)

		for i := offset; i < numDatapoints+offset; i++ {
			_, err := app.Append(0, lset, 0, int64(i), 0, histograms[i-offset], nil, storage.AOptions{})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestCustomBucketsHistograms(numHistograms)

		for i := offset; i < numDatapoints+offset; i++ {
			_, err := app.Append(0, lset, 0, int64(i), 0, histograms[i-offset], nil, storage.AOptions{})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_float_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestFloatHistograms(numHistograms)

		for i := offset; i < numDatapoints+offset; i++ {
			_, err := app.Append(0, lset, 0, int64(i), 0, nil, floatHistograms[i-offset], storage.AOptions{})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram", numSeries)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numHistograms)

		for i := offset; i < numDatapoints+offset; i++ {
			_, err := app.Append(0, lset, 0, int64(i), 0, nil, floatHistograms[i-offset], storage.AOptions{})
			require.NoError(t, err)
		}
	}

	require.NoError(t, app.Commit())
	m := gatherFamily(t, reg, "prometheus_agent_samples_appended_total")
	require.Equal(t, float64(20), m.Metric[0].Counter.GetValue(), "agent wal mismatch of total appended samples")
	require.Equal(t, float64(80), m.Metric[1].Counter.GetValue(), "agent wal mismatch of total appended histograms")
	require.NoError(t, s.Close())

	// Hack: s.wal.Dir() is the /wal subdirectory of the original storage path.
	// We need the original directory so we can recreate the storage for replay.
	storageDir := filepath.Dir(s.wal.Dir())

	// Replay the storage so that the lastTs for each series is recorded.
	reg2 := prometheus.NewRegistry()
	db, err := Open(s.logger, reg2, nil, storageDir, s.opts)
	if err != nil {
		t.Fatalf("unable to create storage for the agent: %v", err)
	}

	app = db.AppenderV2(context.Background())

	// Now the lastTs will have been recorded successfully.
	// Let's try appending twice as many OOO samples in the [0, numDatapoints) range.
	lbls = labelsForTest(t.Name()+"_histogram", numSeries*2)
	for _, l := range lbls {
		lset := labels.New(l...)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, int64(i), float64(i), nil, nil, storage.AOptions{
				Exemplars: []exemplar.Exemplar{{
					Labels: lset,
					Ts:     int64(i) * 2,
					Value:  float64(i),
					HasTs:  true,
				}},
			})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_histogram", numSeries*2)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestHistograms(numHistograms)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, int64(i), 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_histogram", numSeries*2)
	for _, l := range lbls {
		lset := labels.New(l...)

		histograms := tsdbutil.GenerateTestCustomBucketsHistograms(numHistograms)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, int64(i), 0, histograms[i], nil, storage.AOptions{})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_float_histogram", numSeries*2)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestFloatHistograms(numHistograms)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, int64(i), 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
	}

	lbls = labelsForTest(t.Name()+"_custom_buckets_float_histogram", numSeries*2)
	for _, l := range lbls {
		lset := labels.New(l...)

		floatHistograms := tsdbutil.GenerateTestCustomBucketsFloatHistograms(numHistograms)

		for i := range numDatapoints {
			_, err := app.Append(0, lset, 0, int64(i), 0, nil, floatHistograms[i], storage.AOptions{})
			require.NoError(t, err)
		}
	}

	require.NoError(t, app.Commit())
	m = gatherFamily(t, reg2, "prometheus_agent_samples_appended_total")
	require.Equal(t, float64(40), m.Metric[0].Counter.GetValue(), "agent wal mismatch of total appended samples")
	require.Equal(t, float64(160), m.Metric[1].Counter.GetValue(), "agent wal mismatch of total appended histograms")
	require.NoError(t, db.Close())
}

func TestDBOutOfOrderTimeWindow_AppendV2(t *testing.T) {
	tc := []struct {
		outOfOrderTimeWindow, firstTs, secondTs int64
		rejectOutOfOrder                        bool
		expectedError                           error
	}{
		{0, 100, 101, false, nil},
		{0, 100, 100, false, storage.ErrOutOfOrderSample},
		{0, 100, 99, false, storage.ErrOutOfOrderSample},
		{100, 100, 1, false, nil},
		{100, 100, 0, false, storage.ErrOutOfOrderSample},
		{100, 100, 101, true, nil},
		{100, 100, 100, true, storage.ErrOutOfOrderSample},
		{100, 100, 99, true, storage.ErrOutOfOrderSample},
		{100, 100, 1, true, storage.ErrOutOfOrderSample},
	}

	for _, c := range tc {
		t.Run(fmt.Sprintf("outOfOrderTimeWindow=%d, firstTs=%d, secondTs=%d, rejectOutOfOrder=%t, expectedError=%v", c.outOfOrderTimeWindow, c.firstTs, c.secondTs, c.rejectOutOfOrder, c.expectedError), func(t *testing.T) {
			reg := prometheus.NewRegistry()
			opts := DefaultOptions()
			opts.OutOfOrderTimeWindow = c.outOfOrderTimeWindow
			s := createTestAgentDB(t, reg, opts)
			defer func() { require.NoError(t, s.Close()) }()

			sampleCases := []struct {
				name       string
				v, secondV float64
				h          *histogram.Histogram
				fh         *histogram.FloatHistogram
			}{
				{name: "float", v: 1, secondV: 2},
				{name: "stale_nan", v: 1, secondV: math.Float64frombits(value.StaleNaN)},
				{name: "histogram", h: tsdbutil.GenerateTestHistograms(1)[0]},
				{name: "float_histogram", fh: tsdbutil.GenerateTestFloatHistograms(1)[0]},
			}

			for _, sc := range sampleCases {
				lset := labels.FromStrings("__name__", sc.name)

				app := s.AppenderV2(t.Context())
				_, err := app.Append(0, lset, 0, c.firstTs, sc.v, sc.h, sc.fh, storage.AOptions{})
				require.NoError(t, err)
				require.NoError(t, app.Commit())

				app = s.AppenderV2(t.Context())
				_, err = app.Append(0, lset, 0, c.secondTs, sc.secondV, sc.h, sc.fh, storage.AOptions{RejectOutOfOrder: c.rejectOutOfOrder})
				require.ErrorIs(t, err, c.expectedError)
				require.NoError(t, app.Rollback())
			}

			expectedAppendedSamples := float64(4)
			expectedOOOSamples := float64(0)
			if c.expectedError != nil {
				expectedAppendedSamples = 2
				expectedOOOSamples = 4
			}
			m := gatherFamily(t, reg, "prometheus_agent_samples_appended_total")
			require.Equal(t, expectedAppendedSamples, m.Metric[0].Counter.GetValue(), "agent wal mismatch of total appended samples")
			require.Equal(t, expectedAppendedSamples, m.Metric[1].Counter.GetValue(), "agent wal mismatch of total appended histograms")
			ooo := gatherFamily(t, reg, "prometheus_agent_out_of_order_samples_total")
			require.Equal(t, expectedOOOSamples, ooo.Metric[0].Counter.GetValue(), "agent wal mismatch of total out of order samples")
		})
	}
}

// TestDB_EnableSTZeroInjection_AppendV2 verifies zero-sample injection and WAL payloads
// with and without start timestamp storage.
func TestDB_EnableSTZeroInjection_AppendV2(t *testing.T) {
	t.Parallel()

	// NOTE: Eventually wal sample and appendable sample should be the same.
	type appendableSample struct {
		st, t int64
		v     float64
		lbls  labels.Labels
		h     *histogram.Histogram
		fh    *histogram.FloatHistogram
	}

	testHistograms := tsdbutil.GenerateTestHistograms(2)
	zeroHistogram := &histogram.Histogram{
		// The STZeroSample represents a counter reset by definition.
		CounterResetHint: histogram.CounterReset,
		// Replicate other fields to avoid needless chunk creation.
		Schema:        testHistograms[0].Schema,
		ZeroThreshold: testHistograms[0].ZeroThreshold,
		CustomValues:  testHistograms[0].CustomValues,
	}
	testFloatHistograms := tsdbutil.GenerateTestFloatHistograms(2)
	zeroFloatHistogram := &histogram.FloatHistogram{
		// The STZeroSample represents a counter reset by definition.
		CounterResetHint: histogram.CounterReset,
		// Replicate other fields to avoid needless chunk creation.
		Schema:        testFloatHistograms[0].Schema,
		ZeroThreshold: testFloatHistograms[0].ZeroThreshold,
		CustomValues:  testFloatHistograms[0].CustomValues,
	}

	lbls := labelsForTest(t.Name(), 1)
	defLbls := labels.New(lbls[0]...)

	testCases := []struct {
		name                string
		inputSamples        []appendableSample
		expectedSamples     []walSample
		expectedSeriesCount int
	}{
		{
			name: "in order ct+normal sample/floatSamples",
			inputSamples: []appendableSample{
				{t: 100, st: 1, v: 10, lbls: defLbls},
				{t: 101, st: 1, v: 10, lbls: defLbls},
			},
			expectedSamples: []walSample{
				{t: 1, st: 1, f: 0, lbls: defLbls, ref: 1},
				{t: 100, st: 1, f: 10, lbls: defLbls, ref: 1},
				{t: 101, st: 1, f: 10, lbls: defLbls, ref: 1},
			},
		},
		{
			name: "ST+float && ST+histogram samples",
			inputSamples: []appendableSample{
				{
					t:    100,
					st:   30,
					v:    20,
					lbls: defLbls,
				},
				{
					t:    300,
					st:   230,
					h:    testHistograms[0],
					lbls: defLbls,
				},
			},
			expectedSamples: []walSample{
				{t: 30, st: 30, f: 0, lbls: defLbls, ref: 1},
				{t: 100, st: 30, f: 20, lbls: defLbls, ref: 1},
				{t: 230, st: 230, h: zeroHistogram, lbls: defLbls, ref: 1},
				{t: 300, st: 230, h: testHistograms[0], lbls: defLbls, ref: 1},
			},
			expectedSeriesCount: 1,
		},
		{
			name: "ST+float && ST+histogram samples with error; should be ignored",
			inputSamples: []appendableSample{
				{
					// ST equal to the sample timestamp suppresses zero-sample insertion.
					t:    100,
					st:   100,
					v:    10,
					lbls: defLbls,
				},
				{
					// ST equal to the sample timestamp suppresses zero-histogram insertion.
					t:    300,
					st:   300,
					h:    testHistograms[0],
					lbls: defLbls,
				},
			},
			expectedSamples: []walSample{
				// Ordinary samples retain their ST even when zero-sample insertion is skipped.
				{t: 100, st: 100, f: 10, lbls: defLbls, ref: 1},
				{t: 300, st: 300, h: testHistograms[0], lbls: defLbls, ref: 1},
			},
			expectedSeriesCount: 0,
		},
		{
			name: "In order ct+normal sample/histogram",
			inputSamples: []appendableSample{
				{t: 100, h: testHistograms[0], st: 1, lbls: defLbls},
				{t: 101, h: testHistograms[1], st: 1, lbls: defLbls},
			},
			expectedSamples: []walSample{
				{t: 1, st: 1, h: zeroHistogram, lbls: defLbls, ref: 1},
				{t: 100, st: 1, h: testHistograms[0], lbls: defLbls, ref: 1},
				{t: 101, st: 1, h: testHistograms[1], lbls: defLbls, ref: 1},
			},
		},
		{
			name: "In order ct+normal sample/floatHistogram",
			inputSamples: []appendableSample{
				{t: 100, fh: testFloatHistograms[0], st: 1, lbls: defLbls},
				{t: 101, fh: testFloatHistograms[1], st: 1, lbls: defLbls},
			},
			expectedSamples: []walSample{
				{t: 1, st: 1, fh: zeroFloatHistogram, lbls: defLbls, ref: 1},
				{t: 100, st: 1, fh: testFloatHistograms[0], lbls: defLbls, ref: 1},
				{t: 101, st: 1, fh: testFloatHistograms[1], lbls: defLbls, ref: 1},
			},
		},
		{
			name: "ct+normal then OOO sample/float",
			inputSamples: []appendableSample{
				{t: 60_000, st: 40_000, v: 10, lbls: defLbls},
				{t: 120_000, st: 40_000, v: 10, lbls: defLbls},
				{t: 180_000, st: 40_000, v: 10, lbls: defLbls},
				{t: 50_000, st: 40_000, v: 10, lbls: defLbls},
			},
			expectedSamples: []walSample{
				{t: 40_000, st: 40_000, f: 0, lbls: defLbls, ref: 1},
				{t: 60_000, st: 40_000, f: 10, lbls: defLbls, ref: 1},
				{t: 120_000, st: 40_000, f: 10, lbls: defLbls, ref: 1},
				{t: 180_000, st: 40_000, f: 10, lbls: defLbls, ref: 1},
				{t: 50_000, st: 40_000, f: 10, lbls: defLbls, ref: 1}, // OOO sample.
			},
		},
	}

	for _, enableSTStorage := range []bool{false, true} {
		t.Run("enableSTStorage="+strconv.FormatBool(enableSTStorage), func(t *testing.T) {
			for _, tc := range testCases {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()

					reg := prometheus.NewRegistry()
					opts := DefaultOptions()
					opts.OutOfOrderTimeWindow = 360_000
					opts.EnableSTAsZeroSample = true
					opts.EnableSTStorage = enableSTStorage
					s := createTestAgentDB(t, reg, opts)

					for _, sample := range tc.inputSamples {
						// Simulate one sample per series logic we have in all our ingestion paths in Prometheus.
						app := s.AppenderV2(t.Context())
						_, err := app.Append(0, sample.lbls, sample.st, sample.t, sample.v, sample.h, sample.fh, storage.AOptions{})
						require.NoError(t, err)
						require.NoError(t, app.Commit())
					}

					// Close the DB to ensure all data is flushed to the WAL.
					require.NoError(t, s.Close())

					// Check that we don't have any OOO samples in the WAL by checking metrics.
					families, err := reg.Gather()
					require.NoError(t, err, "failed to gather metrics")
					for _, f := range families {
						if f.GetName() == "prometheus_agent_out_of_order_samples_total" {
							t.Fatalf("unexpected metric %s", f.GetName())
						}
					}

					// Legacy WAL records omit ST. Clone the expectations to keep parallel subtests independent.
					expectedSamples := slices.Clone(tc.expectedSamples)
					if !enableSTStorage {
						for i := range expectedSamples {
							expectedSamples[i].st = 0
						}
					}
					got := readWALSamples(t, s.wal.Dir())
					testutil.RequireEqualWithOptions(t, expectedSamples, got, cmp.Options{cmp.AllowUnexported(walSample{})})
				})
			}
		})
	}
}

func TestMetadataInWAL_AppenderV2(t *testing.T) {
	t.Run("feature disabled", func(t *testing.T) {
		opts := DefaultOptions()
		opts.EnableMetadataWALRecords = false
		s := createTestAgentDB(t, nil, opts)
		defer s.Close()

		app := s.AppenderV2(t.Context())
		lbls := labels.FromStrings("a", "b")
		m := metadata.Metadata{Type: "gauge", Unit: "unit_1", Help: "help_1"}
		_, err := app.Append(0, lbls, 0, 1000, 1.0, nil, nil, storage.AOptions{Metadata: m})
		require.NoError(t, err)
		require.NoError(t, app.Commit())

		recs := readTestWAL(t, s.wal.Dir())
		require.NotEmpty(t, recs)
		for _, rec := range recs {
			_, ok := rec.([]record.RefMetadata)
			require.False(t, ok, "unexpected metadata record in WAL when feature is disabled")
		}
	})

	for _, tc := range []struct {
		name string
		h    *histogram.Histogram
		fh   *histogram.FloatHistogram
	}{
		{name: "float"},
		{name: "histogram", h: &histogram.Histogram{Sum: math.Float64frombits(value.StaleNaN)}},
		{name: "float histogram", fh: &histogram.FloatHistogram{Sum: math.Float64frombits(value.StaleNaN)}},
	} {
		t.Run("stale "+tc.name+" preserves metadata", func(t *testing.T) {
			opts := DefaultOptions()
			opts.EnableMetadataWALRecords = true
			s := createTestAgentDB(t, nil, opts)
			defer s.Close()

			lbls := labels.FromStrings("a", "b")
			var wantMetadata []record.RefMetadata
			for i, help := range []string{"help_1", "help_2"} {
				app := s.AppenderV2(t.Context())
				m := metadata.Metadata{Type: "gauge", Unit: "unit_1", Help: help}
				ref, err := app.Append(0, lbls, 0, int64(1000+i), math.Float64frombits(value.StaleNaN), tc.h, tc.fh, storage.AOptions{
					Metadata: m,
					Exemplars: []exemplar.Exemplar{{
						Labels: labels.FromStrings("trace_id", "abc"),
						Value:  1, Ts: int64(1000 + i), HasTs: true,
					}},
				})
				require.NoError(t, err)
				require.NoError(t, app.Commit())
				wantMetadata = append(wantMetadata, record.RefMetadata{
					Ref: chunks.HeadSeriesRef(ref), Type: record.GetMetricType(m.Type), Unit: m.Unit, Help: m.Help,
				})
			}

			var gotMetadata []record.RefMetadata
			for _, rec := range readTestWAL(t, s.wal.Dir()) {
				switch rec := rec.(type) {
				case []record.RefMetadata:
					gotMetadata = append(gotMetadata, rec...)
				case []record.RefExemplar:
					require.Empty(t, rec, "stale samples must not append exemplars")
				}
			}
			require.Equal(t, wantMetadata, gotMetadata)
		})
	}

	t.Run("metadata logged and deduplicated", func(t *testing.T) {
		opts := DefaultOptions()
		opts.EnableMetadataWALRecords = true
		s := createTestAgentDB(t, nil, opts)
		defer s.Close()
		ctx := t.Context()

		// Add some series so we can attach metadata to them.
		s1 := labels.FromStrings("a", "b")
		s2 := labels.FromStrings("c", "d")
		s3 := labels.FromStrings("e", "f")
		s4 := labels.FromStrings("g", "h")

		// Add a first round of metadata to the first three series.
		m1 := metadata.Metadata{Type: "gauge", Unit: "unit_1", Help: "help_1"}
		m2 := metadata.Metadata{Type: "gauge", Unit: "unit_2", Help: "help_2"}
		m3 := metadata.Metadata{Type: "gauge", Unit: "unit_3", Help: "help_3"}

		app := s.AppenderV2(ctx)
		ts := int64(0)
		_, err := app.Append(0, s1, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m1})
		require.NoError(t, err)
		_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m2})
		require.NoError(t, err)
		_, err = app.Append(0, s3, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m3})
		require.NoError(t, err)
		_, err = app.Append(0, s4, 0, ts, 0, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		require.NoError(t, app.Commit())

		// Add a replicated metadata entry to the first series (deduplication check),
		// a completely new metadata entry for the fourth series,
		// and a changed metadata entry to the second series.
		m4 := metadata.Metadata{Type: "counter", Unit: "unit_4", Help: "help_4"}
		m5 := metadata.Metadata{Type: "counter", Unit: "unit_5", Help: "help_5"}
		app = s.AppenderV2(ctx)
		ts++
		_, err = app.Append(0, s1, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m1})
		require.NoError(t, err)
		_, err = app.Append(0, s4, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m4})
		require.NoError(t, err)
		_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m5})
		require.NoError(t, err)
		require.NoError(t, app.Commit())

		// Read the WAL to see if the disk storage format is correct.
		recs := readTestWAL(t, s.wal.Dir())
		var gotMetadataBlocks [][]record.RefMetadata
		for _, rec := range recs {
			if mr, ok := rec.([]record.RefMetadata); ok {
				gotMetadataBlocks = append(gotMetadataBlocks, mr)
			}
		}

		expectedMetadata := []record.RefMetadata{
			{Ref: 1, Type: record.GetMetricType(m1.Type), Unit: m1.Unit, Help: m1.Help},
			{Ref: 2, Type: record.GetMetricType(m2.Type), Unit: m2.Unit, Help: m2.Help},
			{Ref: 3, Type: record.GetMetricType(m3.Type), Unit: m3.Unit, Help: m3.Help},
			{Ref: 4, Type: record.GetMetricType(m4.Type), Unit: m4.Unit, Help: m4.Help},
			{Ref: 2, Type: record.GetMetricType(m5.Type), Unit: m5.Unit, Help: m5.Help},
		}
		require.Len(t, gotMetadataBlocks, 2)
		require.Equal(t, expectedMetadata[:3], gotMetadataBlocks[0])
		require.Equal(t, expectedMetadata[3:], gotMetadataBlocks[1])
	})
}

func TestMetadataAssertInMemoryData_AppenderV2(t *testing.T) {
	opts := DefaultOptions()
	opts.EnableMetadataWALRecords = true
	s := createTestAgentDB(t, nil, opts)
	defer s.Close()
	ctx := t.Context()

	s1 := labels.FromStrings("a", "b")
	s2 := labels.FromStrings("c", "d")
	s3 := labels.FromStrings("e", "f")
	s4 := labels.FromStrings("g", "h")

	m1 := metadata.Metadata{Type: "gauge", Unit: "unit_1", Help: "help_1"}
	m2 := metadata.Metadata{Type: "gauge", Unit: "unit_2", Help: "help_2"}
	m3 := metadata.Metadata{Type: "gauge", Unit: "unit_3", Help: "help_3"}

	app := s.AppenderV2(ctx)
	ts := int64(0)
	_, err := app.Append(0, s1, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m1})
	require.NoError(t, err)
	_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m2})
	require.NoError(t, err)
	_, err = app.Append(0, s3, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m3})
	require.NoError(t, err)
	_, err = app.Append(0, s4, 0, ts, 0, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	series1 := s.series.GetByHash(s1.Hash(), s1)
	series2 := s.series.GetByHash(s2.Hash(), s2)
	series3 := s.series.GetByHash(s3.Hash(), s3)
	series4 := s.series.GetByHash(s4.Hash(), s4)
	require.Equal(t, m1, series1.Metadata().Value())
	require.Equal(t, m2, series2.Metadata().Value())
	require.Equal(t, m3, series3.Metadata().Value())
	require.True(t, metadata.IsZeroHandle(series4.Metadata()))

	// Update metadata.
	m4 := metadata.Metadata{Type: "counter", Unit: "unit_4", Help: "help_4"}
	m5 := metadata.Metadata{Type: "counter", Unit: "unit_5", Help: "help_5"}
	app = s.AppenderV2(ctx)
	ts++
	_, err = app.Append(0, s1, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m1})
	require.NoError(t, err)
	_, err = app.Append(0, s4, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m4})
	require.NoError(t, err)
	_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m5})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	require.Equal(t, m1, series1.Metadata().Value())
	require.Equal(t, m5, series2.Metadata().Value())
	require.Equal(t, m3, series3.Metadata().Value())
	require.Equal(t, m4, series4.Metadata().Value())
}

func TestMetadataCheckpointing_AppenderV2(t *testing.T) {
	for _, inMemCheckpoint := range []bool{false, true} {
		t.Run("CheckpointFromInMemorySeries="+strconv.FormatBool(inMemCheckpoint), func(t *testing.T) {
			ctx := t.Context()
			opts := DefaultOptions()
			opts.EnableMetadataWALRecords = true
			opts.CheckpointFromInMemorySeries = inMemCheckpoint
			opts.WALSegmentSize = walSegmentSize

			s := createTestAgentDB(t, nil, opts)
			defer s.Close()

			s1 := labels.FromStrings("a", "b")
			s2 := labels.FromStrings("c", "d")
			s3 := labels.FromStrings("e", "f")
			s4 := labels.FromStrings("g", "h")

			m1 := metadata.Metadata{Type: "gauge", Unit: "unit_1", Help: "help_1"}
			m2 := metadata.Metadata{Type: "gauge", Unit: "unit_2", Help: "help_2"}
			m3 := metadata.Metadata{Type: "gauge", Unit: "unit_3", Help: "help_3"}
			m4 := metadata.Metadata{Type: "gauge", Unit: "unit_4", Help: "help_4"}

			app := s.AppenderV2(ctx)
			ts := int64(0)
			_, err := app.Append(0, s1, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m1})
			require.NoError(t, err)
			_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m2})
			require.NoError(t, err)
			_, err = app.Append(0, s3, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m3})
			require.NoError(t, err)
			_, err = app.Append(0, s4, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m4})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			// Update metadata for first series.
			m5 := metadata.Metadata{Type: "counter", Unit: "unit_5", Help: "help_5"}
			app = s.AppenderV2(ctx)
			ts++
			_, err = app.Append(0, s1, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m5})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			// Switch back-and-forth metadata for second series.
			// Since it ended on a new metadata record, we expect m6.
			m6 := metadata.Metadata{Type: "counter", Unit: "unit_6", Help: "help_6"}

			app = s.AppenderV2(ctx)
			ts++
			_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m6})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			app = s.AppenderV2(ctx)
			ts++
			_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m2})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			app = s.AppenderV2(ctx)
			ts++
			_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m6})
			require.NoError(t, err)
			_, err = app.Append(0, s4, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m4})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			// GC series 3 (lastTs=0) in segment 0 so its lastSegment is 0 (will be dropped at checkpoint 0).
			s.gc(1)

			// Advance to segment 1 and GC series 4 (lastTs=4) while keeping series 1 and 2 alive.
			_, err = s.wal.NextSegmentSync()
			require.NoError(t, err)
			app = s.AppenderV2(ctx)
			ts++
			_, err = app.Append(0, s1, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m5})
			require.NoError(t, err)
			_, err = app.Append(0, s2, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m6})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			// GC series 4 in segment 1 so its lastSegment is 1 > 0 (must be retained as deletedSeries in checkpoint 0).
			s.gc(ts)

			// Recreate series 4 in segment 1 with updated metadata m5 before checkpointing at segment 0,
			// so series 4 is present in both activeSeries (Ref 5, m5) and deletedSeries (Ref 4, m4).
			app = s.AppenderV2(ctx)
			_, err = app.Append(0, s4, 0, ts, 0, nil, nil, storage.AOptions{Metadata: m5})
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			// Create a checkpoint at segment 0 using the configured checkpoint strategy.
			first, _, err := wlog.Segments(s.wal.Dir())
			require.NoError(t, err)

			if inMemCheckpoint {
				err = Checkpoint(promslog.NewNopLogger(), s.wal, 0, 1000, s.series.allSeries(), deletedSeriesIter(s.deleted, 0))
				require.NoError(t, err)
			} else {
				_, err = wlog.Checkpoint(promslog.NewNopLogger(), s.wal, first, 0, s.keepSeriesInWALCheckpointFn(0), 0, false)
				require.NoError(t, err)
			}

			// Confirm checkpoint exists.
			cdir, _, err := wlog.LastCheckpoint(s.wal.Dir())
			require.NoError(t, err)

			// Read checkpoint records.
			recs := readTestWAL(t, cdir)
			var gotMetadata []record.RefMetadata
			for _, rec := range recs {
				if mr, ok := rec.([]record.RefMetadata); ok {
					gotMetadata = append(gotMetadata, mr...)
				}
			}

			sort.Slice(gotMetadata, func(i, j int) bool { return gotMetadata[i].Ref < gotMetadata[j].Ref })

			// Both checkpoint strategies keep active series 1 and 2, drop series 3 (deleted at segment 0 <= 0),
			// and retain deleted series 4 (deleted at segment 1 > 0) along with its metadata.
			// In-memory checkpoint also includes recreated active series 4 (Ref 5) with m5.
			wantMetadata := []record.RefMetadata{
				{Ref: 1, Type: record.GetMetricType(m5.Type), Unit: m5.Unit, Help: m5.Help},
				{Ref: 2, Type: record.GetMetricType(m6.Type), Unit: m6.Unit, Help: m6.Help},
				{Ref: 4, Type: record.GetMetricType(m4.Type), Unit: m4.Unit, Help: m4.Help},
			}
			if inMemCheckpoint {
				wantMetadata = append(wantMetadata, record.RefMetadata{
					Ref: 5, Type: record.GetMetricType(m5.Type), Unit: m5.Unit, Help: m5.Help,
				})
			}

			require.Equal(t, wantMetadata, gotMetadata)

			if inMemCheckpoint {
				// Replaying the in-memory checkpoint alone must keep the recreated active series 4's
				// newer metadata (m5) rather than overwriting it with deleted Ref 4's stale metadata (m4).
				replayed := createTestAgentDB(t, nil, opts)
				defer replayed.Close()
				sr, err := wlog.NewSegmentsReader(cdir)
				require.NoError(t, err)
				defer sr.Close()
				require.NoError(t, replayed.loadWAL(wlog.NewReader(sr), map[chunks.HeadSeriesRef]chunks.HeadSeriesRef{}, 0))
				replayedS4 := replayed.series.GetByHash(s4.Hash(), s4)
				require.NotNil(t, replayedS4)
				require.Equal(t, m5, replayedS4.Metadata().Value())
			}
		})
	}
}

func TestAppenderV2_GetRef(t *testing.T) {
	dir := t.TempDir()
	opts := DefaultOptions()
	rs := remote.NewStorage(promslog.NewNopLogger(), nil, startTime, dir, 30*time.Second, nil, false, opts.EnableMetadataWALRecords, opts.EnableSTStorage, false)
	t.Cleanup(func() {
		require.NoError(t, rs.Close())
	})

	db, err := Open(promslog.NewNopLogger(), nil, rs, dir, opts)
	require.NoError(t, err)
	var dbClosed bool
	t.Cleanup(func() {
		if !dbClosed {
			require.NoError(t, db.Close())
		}
	})

	ctx := t.Context()
	stored := labels.FromStrings(model.MetricNameLabel, "test_metric", "job", "prometheus")
	lookup := labels.FromStrings(model.MetricNameLabel, "test_metric", "job", strings.Clone("prometheus"))
	require.NotSame(t, unsafe.StringData(stored.Get("job")), unsafe.StringData(lookup.Get("job")))

	// Series miss returns (0, EmptyLabels).
	app := db.AppenderV2(ctx)
	gr, ok := app.(storage.GetRef)
	require.True(t, ok)
	ic, ok := app.(interface{ ImmutableGetRefLabels() bool })
	require.True(t, ok)
	require.True(t, ic.ImmutableGetRefLabels())

	fanout := storage.NewFanout(promslog.NewNopLogger(), db)
	fanoutApp := fanout.AppenderV2(ctx)
	fanoutIC, ok := fanoutApp.(interface{ ImmutableGetRefLabels() bool })
	require.True(t, ok)
	require.True(t, fanoutIC.ImmutableGetRefLabels())
	require.NoError(t, fanoutApp.Rollback())
	gotRef, gotLset := gr.GetRef(lookup, lookup.Hash())
	require.Zero(t, gotRef)
	require.True(t, gotLset.IsEmpty())

	// Append series and verify GetRef returns the canonical ref and label backing memory.
	wantRef, err := app.Append(0, stored, 0, 1000, 1.0, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	app = db.AppenderV2(ctx)
	gr = app.(storage.GetRef)
	gotRef, gotLset = gr.GetRef(lookup, lookup.Hash())
	require.Equal(t, wantRef, gotRef)
	testutil.RequireEqual(t, stored, gotLset)
	require.Same(t, unsafe.StringData(stored.Get("job")), unsafe.StringData(gotLset.Get("job")))
	require.NotSame(t, unsafe.StringData(lookup.Get("job")), unsafe.StringData(gotLset.Get("job")))
	require.NoError(t, app.Rollback())

	// Close and reopen DB to replay the WAL; GetRef must return the replayed series and its canonical labels.
	require.NoError(t, db.Close())
	dbClosed = true

	db2, err := Open(promslog.NewNopLogger(), nil, rs, dir, opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db2.Close())
	})

	replayed := db2.series.GetByID(chunks.HeadSeriesRef(wantRef))
	require.NotNil(t, replayed)

	app2 := db2.AppenderV2(ctx)
	gr2 := app2.(storage.GetRef)
	gotRef, gotLset = gr2.GetRef(lookup, lookup.Hash())
	require.Equal(t, wantRef, gotRef)
	testutil.RequireEqual(t, stored, gotLset)
	require.Same(t, unsafe.StringData(replayed.Labels().Get("job")), unsafe.StringData(gotLset.Get("job")))
	require.NotSame(t, unsafe.StringData(lookup.Get("job")), unsafe.StringData(gotLset.Get("job")))
	require.NoError(t, app2.Rollback())

	// GC the inactive series and verify GetRef returns (0, EmptyLabels).
	db2.gc(1001)

	app2 = db2.AppenderV2(ctx)
	gr2 = app2.(storage.GetRef)
	gotRef, gotLset = gr2.GetRef(lookup, lookup.Hash())
	require.Zero(t, gotRef)
	require.True(t, gotLset.IsEmpty())
	require.NoError(t, app2.Rollback())
}

// BenchmarkAppenderV2_Append_OldST appends to long-running counters, whose start timestamp is
// older than their last sample, so they get no zero sample.
func BenchmarkAppenderV2_Append_OldST(b *testing.B) {
	series := labelsForTest(b.Name(), 1000)
	for _, zeroIngestion := range []bool{false, true} {
		b.Run(fmt.Sprintf("EnableSTAsZeroSample=%t", zeroIngestion), func(b *testing.B) {
			opts := DefaultOptions()
			opts.EnableSTAsZeroSample = zeroIngestion
			db := createTestAgentDB(b, prometheus.NewRegistry(), opts)
			b.Cleanup(func() {
				require.NoError(b, db.Close())
			})

			const st = 1
			ts := int64(1000)
			refs := make([]storage.SeriesRef, len(series))
			appendAll := func() {
				app := db.AppenderV2(b.Context())
				for i, lbls := range series {
					var err error
					refs[i], err = app.Append(refs[i], labels.New(lbls...), st, ts, 1, nil, nil, storage.AOptions{})
					if err != nil {
						b.Fatal(err)
					}
				}
				if err := app.Commit(); err != nil {
					b.Fatal(err)
				}
				ts += 15_000
			}
			appendAll() // Gives every series a sample newer than st.

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				appendAll()
			}
		})
	}
}
