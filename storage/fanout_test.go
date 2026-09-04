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

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/teststorage"
	"github.com/prometheus/prometheus/util/testutil"
)

type costSamplingTestStorage struct {
	storage.Storage
	source    storage.SampleAndChunkQueryable
	supported bool
	queries   int
}

func (s *costSamplingTestStorage) CostSamplingQueryable() (storage.SampleAndChunkQueryable, bool) {
	return s.source, s.supported
}

func (s *costSamplingTestStorage) Querier(int64, int64) (storage.Querier, error) {
	s.queries++
	return nil, errors.New("unexpected secondary sampling")
}

func (s *costSamplingTestStorage) ChunkQuerier(int64, int64) (storage.ChunkQuerier, error) {
	s.queries++
	return nil, errors.New("unexpected secondary sampling")
}

// Hide the optional sampling capability of the embedded concrete storage.
type costSamplingUnknownStorage struct{ storage.Storage }

func TestFanout_CostSamplingQueryable(t *testing.T) {
	primary := teststorage.New(t)
	native, supported := primary.CostSamplingQueryable()
	require.True(t, supported)
	empty := &costSamplingTestStorage{Storage: primary, supported: true}
	unsafe := &costSamplingTestStorage{Storage: primary}
	extraNative := &costSamplingTestStorage{Storage: primary, source: native, supported: true}
	unknown := costSamplingUnknownStorage{Storage: primary}
	for _, tc := range []struct {
		name      string
		primary   storage.Storage
		secondary []storage.Storage
		supported bool
		empty     bool
	}{
		{name: "native primary", primary: primary, supported: true},
		{name: "empty secondary", primary: primary, secondary: []storage.Storage{empty}, supported: true},
		{name: "unsafe secondary", primary: primary, secondary: []storage.Storage{unsafe}},
		{name: "unknown secondary", primary: primary, secondary: []storage.Storage{unknown}},
		{name: "multiple native sources", primary: primary, secondary: []storage.Storage{extraNative}},
		{name: "unknown primary", primary: unknown},
		{name: "all empty", primary: empty, secondary: []storage.Storage{empty}, supported: true, empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fanout := storage.NewFanout(nil, tc.primary, tc.secondary...)
			source, supported := fanout.(storage.CostSamplingQueryable).CostSamplingQueryable()
			require.Equal(t, tc.supported, supported)
			if !supported || tc.empty {
				require.Nil(t, source)
			} else {
				require.Equal(t, native, source)
			}
		})
	}
	t.Run("selected source survives secondary reload", func(t *testing.T) {
		source, supported := storage.NewFanout(nil, primary, empty).(storage.CostSamplingQueryable).CostSamplingQueryable()
		require.True(t, supported)
		empty.supported = false
		q, err := source.ChunkQuerier(0, 100)
		require.NoError(t, err)
		require.NoError(t, q.Close())
		require.Zero(t, empty.queries, "the selected source must not re-enter the live fanout")
		_, supported = storage.NewFanout(nil, primary, empty).(storage.CostSamplingQueryable).CostSamplingQueryable()
		require.False(t, supported)
	})
}

func TestFanout_SelectSorted(t *testing.T) {
	inputLabel := labels.FromStrings(model.MetricNameLabel, "a")
	outputLabel := labels.FromStrings(model.MetricNameLabel, "a")

	inputTotalSize := 0
	ctx := context.Background()

	priStorage := teststorage.New(t)
	app1 := priStorage.Appender(ctx)
	app1.Append(0, inputLabel, 0, 0)
	inputTotalSize++
	app1.Append(0, inputLabel, 1000, 1)
	inputTotalSize++
	app1.Append(0, inputLabel, 2000, 2)
	inputTotalSize++
	err := app1.Commit()
	require.NoError(t, err)

	remoteStorage1 := teststorage.New(t)
	app2 := remoteStorage1.Appender(ctx)
	app2.Append(0, inputLabel, 3000, 3)
	inputTotalSize++
	app2.Append(0, inputLabel, 4000, 4)
	inputTotalSize++
	app2.Append(0, inputLabel, 5000, 5)
	inputTotalSize++
	err = app2.Commit()
	require.NoError(t, err)

	remoteStorage2 := teststorage.New(t)

	app3 := remoteStorage2.Appender(ctx)
	app3.Append(0, inputLabel, 6000, 6)
	inputTotalSize++
	app3.Append(0, inputLabel, 7000, 7)
	inputTotalSize++
	app3.Append(0, inputLabel, 8000, 8)
	inputTotalSize++

	err = app3.Commit()
	require.NoError(t, err)

	fanoutStorage := storage.NewFanout(nil, priStorage, remoteStorage1, remoteStorage2)

	t.Run("querier", func(t *testing.T) {
		querier, err := fanoutStorage.Querier(0, 8000)
		require.NoError(t, err)
		defer querier.Close()

		matcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "a")
		require.NoError(t, err)

		seriesSet := querier.Select(ctx, true, nil, matcher)

		result := make(map[int64]float64)
		var labelsResult labels.Labels
		var iterator chunkenc.Iterator
		for seriesSet.Next() {
			series := seriesSet.At()
			seriesLabels := series.Labels()
			labelsResult = seriesLabels
			iterator := series.Iterator(iterator)
			for iterator.Next() == chunkenc.ValFloat {
				timestamp, value := iterator.At()
				result[timestamp] = value
			}
		}

		require.Equal(t, labelsResult, outputLabel)
		require.Len(t, result, inputTotalSize)
	})
	t.Run("chunk querier", func(t *testing.T) {
		querier, err := fanoutStorage.ChunkQuerier(0, 8000)
		require.NoError(t, err)
		defer querier.Close()

		matcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "a")
		require.NoError(t, err)

		seriesSet := storage.NewSeriesSetFromChunkSeriesSet(querier.Select(ctx, true, nil, matcher))

		result := make(map[int64]float64)
		var labelsResult labels.Labels
		var iterator chunkenc.Iterator
		for seriesSet.Next() {
			series := seriesSet.At()
			seriesLabels := series.Labels()
			labelsResult = seriesLabels
			iterator := series.Iterator(iterator)
			for iterator.Next() == chunkenc.ValFloat {
				timestamp, value := iterator.At()
				result[timestamp] = value
			}
		}

		require.NoError(t, seriesSet.Err())
		require.Equal(t, labelsResult, outputLabel)
		require.Len(t, result, inputTotalSize)
	})
}

func TestFanout_SelectSorted_AppenderV2(t *testing.T) {
	inputLabel := labels.FromStrings(model.MetricNameLabel, "a")
	outputLabel := labels.FromStrings(model.MetricNameLabel, "a")

	inputTotalSize := 0

	priStorage := teststorage.New(t)
	app1 := priStorage.AppenderV2(t.Context())
	_, err := app1.Append(0, inputLabel, 0, 0, 0, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	_, err = app1.Append(0, inputLabel, 0, 1000, 1, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	_, err = app1.Append(0, inputLabel, 0, 2000, 2, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	require.NoError(t, app1.Commit())

	remoteStorage1 := teststorage.New(t)
	app2 := remoteStorage1.AppenderV2(t.Context())
	_, err = app2.Append(0, inputLabel, 0, 3000, 3, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	_, err = app2.Append(0, inputLabel, 0, 4000, 4, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	_, err = app2.Append(0, inputLabel, 0, 5000, 5, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	require.NoError(t, app2.Commit())

	remoteStorage2 := teststorage.New(t)
	app3 := remoteStorage2.AppenderV2(t.Context())
	_, err = app3.Append(0, inputLabel, 0, 6000, 6, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	_, err = app3.Append(0, inputLabel, 0, 7000, 7, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++
	_, err = app3.Append(0, inputLabel, 0, 8000, 8, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	inputTotalSize++

	require.NoError(t, app3.Commit())

	fanoutStorage := storage.NewFanout(nil, priStorage, remoteStorage1, remoteStorage2)

	t.Run("querier", func(t *testing.T) {
		querier, err := fanoutStorage.Querier(0, 8000)
		require.NoError(t, err)
		defer querier.Close()

		matcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "a")
		require.NoError(t, err)

		seriesSet := querier.Select(t.Context(), true, nil, matcher)

		result := make(map[int64]float64)
		var labelsResult labels.Labels
		var iterator chunkenc.Iterator
		for seriesSet.Next() {
			series := seriesSet.At()
			seriesLabels := series.Labels()
			labelsResult = seriesLabels
			iterator := series.Iterator(iterator)
			for iterator.Next() == chunkenc.ValFloat {
				timestamp, value := iterator.At()
				result[timestamp] = value
			}
		}

		require.Equal(t, labelsResult, outputLabel)
		require.Len(t, result, inputTotalSize)
	})
	t.Run("chunk querier", func(t *testing.T) {
		querier, err := fanoutStorage.ChunkQuerier(0, 8000)
		require.NoError(t, err)
		defer querier.Close()

		matcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "a")
		require.NoError(t, err)

		seriesSet := storage.NewSeriesSetFromChunkSeriesSet(querier.Select(t.Context(), true, nil, matcher))

		result := make(map[int64]float64)
		var labelsResult labels.Labels
		var iterator chunkenc.Iterator
		for seriesSet.Next() {
			series := seriesSet.At()
			seriesLabels := series.Labels()
			labelsResult = seriesLabels
			iterator := series.Iterator(iterator)
			for iterator.Next() == chunkenc.ValFloat {
				timestamp, value := iterator.At()
				result[timestamp] = value
			}
		}

		require.NoError(t, seriesSet.Err())
		require.Equal(t, labelsResult, outputLabel)
		require.Len(t, result, inputTotalSize)
	})
}

func TestFanoutErrors(t *testing.T) {
	workingStorage := teststorage.New(t)

	cases := []struct {
		primary   storage.Storage
		secondary storage.Storage
		warning   error
		err       error
	}{
		{
			primary:   workingStorage,
			secondary: errStorage{},
			warning:   errSelect,
			err:       nil,
		},
		{
			primary:   errStorage{},
			secondary: workingStorage,
			warning:   nil,
			err:       errSelect,
		},
	}

	for _, tc := range cases {
		fanoutStorage := storage.NewFanout(nil, tc.primary, tc.secondary)

		t.Run("samples", func(t *testing.T) {
			querier, err := fanoutStorage.Querier(0, 8000)
			require.NoError(t, err)
			defer querier.Close()

			matcher := labels.MustNewMatcher(labels.MatchEqual, "a", "b")
			ss := querier.Select(context.Background(), true, nil, matcher)

			// Exhaust.
			for ss.Next() {
				ss.At()
			}

			if tc.err != nil {
				require.EqualError(t, ss.Err(), tc.err.Error())
			}

			if tc.warning != nil {
				w := ss.Warnings()
				require.NotEmpty(t, w, "warnings expected")
				require.EqualError(t, w.AsErrors()[0], tc.warning.Error())
			}
		})
		t.Run("chunks", func(t *testing.T) {
			t.Skip("enable once TestStorage and TSDB implements ChunkQuerier")
			querier, err := fanoutStorage.ChunkQuerier(0, 8000)
			require.NoError(t, err)
			defer querier.Close()

			matcher := labels.MustNewMatcher(labels.MatchEqual, "a", "b")
			ss := querier.Select(context.Background(), true, nil, matcher)

			// Exhaust.
			for ss.Next() {
				ss.At()
			}

			if tc.err != nil {
				require.EqualError(t, ss.Err(), tc.err.Error())
			}

			if tc.warning != nil {
				w := ss.Warnings()
				require.NotEmpty(t, w, "warnings expected")
				require.EqualError(t, w.AsErrors()[0], tc.warning.Error())
			}
		})
	}
}

func TestFanout_Querier_SearcherCapability(t *testing.T) {
	primary := teststorage.New(t)
	app := primary.Appender(t.Context())
	_, err := app.Append(0, labels.FromStrings("__name__", "up", "job", "prometheus"), 0, 1)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	for _, tc := range []struct {
		name      string
		secondary storage.Storage
		warning   bool
	}{
		{
			name:      "active unsupported secondary",
			secondary: errStorage{},
			warning:   true,
		},
		{
			name:      "noop secondary",
			secondary: fixedQuerierStorage{q: storage.NoopQuerier()},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fanoutStorage := storage.NewFanout(nil, primary, tc.secondary)
			querier, err := fanoutStorage.Querier(0, 1)
			require.NoError(t, err)
			defer querier.Close()

			searcher, ok := querier.(storage.Searcher)
			require.True(t, ok)
			for _, method := range []struct {
				name     string
				search   func() storage.SearchResultSet
				expected []string
			}{
				{"names", func() storage.SearchResultSet { return searcher.SearchLabelNames(t.Context(), nil) }, []string{"__name__", "job"}},
				{"values", func() storage.SearchResultSet { return searcher.SearchLabelValues(t.Context(), "job", nil) }, []string{"prometheus"}},
			} {
				t.Run(method.name, func(t *testing.T) {
					rs := method.search()
					defer func() { require.NoError(t, rs.Close()) }()
					var values []string
					for rs.Next() {
						values = append(values, rs.At().Value)
					}
					require.NoError(t, rs.Err())
					require.Equal(t, method.expected, values)
					if tc.warning {
						warnings := rs.Warnings().AsErrors()
						require.Len(t, warnings, 1)
						require.EqualError(t, warnings[0], "search is not supported by a secondary storage backend; results may be incomplete")
					} else {
						require.Empty(t, rs.Warnings())
					}
				})
			}
		})
	}
}

var errSelect = errors.New("select error")

type errStorage struct{}

type fixedQuerierStorage struct {
	storage.Storage
	q storage.Querier
}

func (s fixedQuerierStorage) Querier(_, _ int64) (storage.Querier, error) {
	return s.q, nil
}

type errQuerier struct{}

func (errStorage) Querier(_, _ int64) (storage.Querier, error) {
	return errQuerier{}, nil
}

type errChunkQuerier struct{ errQuerier }

func (errStorage) ChunkQuerier(_, _ int64) (storage.ChunkQuerier, error) {
	return errChunkQuerier{}, nil
}
func (errStorage) Appender(context.Context) storage.Appender     { return nil }
func (errStorage) AppenderV2(context.Context) storage.AppenderV2 { return nil }
func (errStorage) StartTime() (int64, error)                     { return 0, nil }
func (errStorage) Close() error                                  { return nil }

func (errQuerier) Select(context.Context, bool, *storage.SelectHints, ...*labels.Matcher) storage.SeriesSet {
	return storage.ErrSeriesSet(errSelect)
}

func (errQuerier) LabelValues(context.Context, string, *storage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errors.New("label values error")
}

func (errQuerier) LabelNames(context.Context, *storage.LabelHints, ...*labels.Matcher) ([]string, annotations.Annotations, error) {
	return nil, nil, errors.New("label names error")
}

func (errQuerier) Close() error { return nil }

func (errChunkQuerier) Select(context.Context, bool, *storage.SelectHints, ...*labels.Matcher) storage.ChunkSeriesSet {
	return storage.ErrChunkSeriesSet(errSelect)
}

type mockStorage struct {
	app   storage.Appendable
	appV2 storage.AppendableV2
	storage.Storage
}

func (m mockStorage) Appender(ctx context.Context) storage.Appender {
	return m.app.Appender(ctx)
}

func (m mockStorage) AppenderV2(ctx context.Context) storage.AppenderV2 {
	return m.appV2.AppenderV2(ctx)
}

type sample = teststorage.Sample

func withoutExemplars(s []sample) (ret []sample) {
	ret = make([]sample, len(s))
	copy(ret, s)
	for i := range ret {
		ret[i].ES = nil
	}
	return ret
}

type fanoutAppenderTestCase struct {
	name      string
	primary   *teststorage.Appendable
	secondary *teststorage.Appendable

	expectAppendErr     bool
	expectExemplarError bool
	expectCommitError   bool

	expectPrimarySamples   []sample
	expectSecondarySamples []sample
}

func fanoutAppenderTestCases(expected []sample) []fanoutAppenderTestCase {
	appErr := errors.New("append test error")
	exErr := errors.New("exemplar test error")
	commitErr := errors.New("commit test error")

	return []fanoutAppenderTestCase{
		{
			name:      "both works",
			primary:   teststorage.NewAppendable(),
			secondary: teststorage.NewAppendable(),

			expectPrimarySamples:   expected,
			expectSecondarySamples: expected,
		},
		{
			name:      "primary errors",
			primary:   teststorage.NewAppendable().WithErrs(func(labels.Labels) error { return appErr }, exErr, commitErr),
			secondary: teststorage.NewAppendable(),

			expectAppendErr:     true,
			expectExemplarError: true,
			expectCommitError:   true,
		},
		{
			name:      "exemplar errors",
			primary:   teststorage.NewAppendable().WithErrs(func(labels.Labels) error { return nil }, exErr, nil),
			secondary: teststorage.NewAppendable().WithErrs(func(labels.Labels) error { return nil }, exErr, nil),

			expectAppendErr:     false,
			expectExemplarError: true,
			expectCommitError:   false,

			expectPrimarySamples:   withoutExemplars(expected),
			expectSecondarySamples: withoutExemplars(expected),
		},
		{
			name:      "secondary errors",
			primary:   teststorage.NewAppendable(),
			secondary: teststorage.NewAppendable().WithErrs(func(labels.Labels) error { return appErr }, exErr, commitErr),

			expectAppendErr:     true,
			expectExemplarError: true,
			expectCommitError:   true,

			expectPrimarySamples: expected,
		},
	}
}

func TestFanoutAppender(t *testing.T) {
	h := tsdbutil.GenerateTestHistogram(0)
	fh := tsdbutil.GenerateTestFloatHistogram(0)
	ex := exemplar.Exemplar{Value: 1}

	expected := []sample{
		{L: labels.FromStrings(model.MetricNameLabel, "metric1"), V: 1, ES: []exemplar.Exemplar{ex}},
		{L: labels.FromStrings(model.MetricNameLabel, "metric2"), T: 1, H: h},
		{L: labels.FromStrings(model.MetricNameLabel, "metric3"), T: 2, FH: fh},
	}
	for _, tt := range fanoutAppenderTestCases(expected) {
		t.Run(tt.name, func(t *testing.T) {
			f := storage.NewFanout(nil, mockStorage{app: tt.primary}, mockStorage{app: tt.secondary})

			app := f.Appender(t.Context())
			ref, err := app.Append(0, labels.FromStrings(model.MetricNameLabel, "metric1"), 0, 1)
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			_, err = app.AppendExemplar(ref, labels.FromStrings(model.MetricNameLabel, "metric1"), ex)
			if tt.expectExemplarError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			_, err = app.AppendHistogram(0, labels.FromStrings(model.MetricNameLabel, "metric2"), 1, h, nil)
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			_, err = app.AppendHistogram(0, labels.FromStrings(model.MetricNameLabel, "metric3"), 2, nil, fh)
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			err = app.Commit()
			if tt.expectCommitError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Nil(t, tt.primary.PendingSamples())
			testutil.RequireEqual(t, tt.expectPrimarySamples, tt.primary.ResultSamples())
			require.Nil(t, tt.primary.RolledbackSamples())

			require.Nil(t, tt.secondary.PendingSamples())
			testutil.RequireEqual(t, tt.expectSecondarySamples, tt.secondary.ResultSamples())
			require.Nil(t, tt.secondary.RolledbackSamples())
		})
	}
}

func TestFanoutAppenderV2(t *testing.T) {
	h := tsdbutil.GenerateTestHistogram(0)
	fh := tsdbutil.GenerateTestFloatHistogram(0)
	ex := exemplar.Exemplar{Value: 1}

	expected := []sample{
		{L: labels.FromStrings(model.MetricNameLabel, "metric1"), ST: -1, V: 1, ES: []exemplar.Exemplar{ex}},
		{L: labels.FromStrings(model.MetricNameLabel, "metric2"), ST: -2, T: 1, H: h},
		{L: labels.FromStrings(model.MetricNameLabel, "metric3"), ST: -3, T: 2, FH: fh},
	}

	for _, tt := range fanoutAppenderTestCases(expected) {
		t.Run(tt.name, func(t *testing.T) {
			f := storage.NewFanout(nil, mockStorage{appV2: tt.primary}, mockStorage{appV2: tt.secondary})

			app := f.AppenderV2(t.Context())
			_, err := app.Append(0, labels.FromStrings(model.MetricNameLabel, "metric1"), -1, 0, 1, nil, nil, storage.AOptions{
				Exemplars: []exemplar.Exemplar{ex},
			})
			switch {
			case tt.expectAppendErr:
				require.Error(t, err)
			case tt.expectExemplarError:
				var pErr *storage.AppendPartialError
				require.ErrorAs(t, err, &pErr)
				// One for primary, one for secondary.
				// This is because in V2 flow we must append sample even when first append partially failed with exemplars.
				// Filtering out exemplars is neither feasible, nor important.
				require.Len(t, pErr.ExemplarErrors, 2)
				// Both errors refer to the same, only exemplar.
				for _, eErr := range pErr.ExemplarErrors {
					require.Equal(t, 0, eErr.Index)
				}
			default:
				require.NoError(t, err)
			}

			_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "metric2"), -2, 1, 0, h, nil, storage.AOptions{})
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "metric3"), -3, 2, 0, nil, fh, storage.AOptions{})
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			err = app.Commit()
			if tt.expectCommitError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Nil(t, tt.primary.PendingSamples())
			testutil.RequireEqual(t, tt.expectPrimarySamples, tt.primary.ResultSamples())
			require.Nil(t, tt.primary.RolledbackSamples())

			require.Nil(t, tt.secondary.PendingSamples())
			testutil.RequireEqual(t, tt.expectSecondarySamples, tt.secondary.ResultSamples())
			require.Nil(t, tt.secondary.RolledbackSamples())
		})
	}
}

func TestFanoutAppenderV2_CommitStats(t *testing.T) {
	primaryStats := storage.CommitStats{DiscardedSamples: storage.DiscardedSampleStats{
		SameTimestampSameValue: []storage.DiscardedSeriesSamples{{Labels: labels.FromStrings("source", "primary"), Count: 2}},
	}}
	secondaryStats := storage.CommitStats{DiscardedSamples: storage.DiscardedSampleStats{
		SameTimestampDifferentValue: []storage.DiscardedSeriesSamples{{Labels: labels.FromStrings("source", "secondary"), Count: 3}},
	}}

	for _, tc := range []struct {
		name             string
		primaryReports   bool
		secondaryReports bool
		want             storage.CommitStats
	}{
		{name: "primary reports", primaryReports: true, want: primaryStats},
		{name: "secondary does not contribute", primaryReports: true, secondaryReports: true, want: primaryStats},
		{name: "primary does not report", secondaryReports: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var primary storage.AppendableV2 = teststorage.NewAppendable()
			if tc.primaryReports {
				primary = commitStatsAppendableV2{AppendableV2: primary, stats: primaryStats}
			}
			var secondary storage.AppendableV2 = teststorage.NewAppendable()
			if tc.secondaryReports {
				secondary = commitStatsAppendableV2{AppendableV2: secondary, stats: secondaryStats}
			}

			f := storage.NewFanout(nil, mockStorage{appV2: primary}, mockStorage{appV2: secondary})
			app := f.AppenderV2(t.Context())
			require.NoError(t, app.Commit())
			reporter, ok := app.(storage.CommitStatsReporter)
			require.True(t, ok)
			require.Equal(t, tc.want, reporter.CommitStats())
		})
	}
}

type commitStatsAppendableV2 struct {
	storage.AppendableV2
	stats storage.CommitStats
}

func (a commitStatsAppendableV2) AppenderV2(ctx context.Context) storage.AppenderV2 {
	return commitStatsAppenderV2{AppenderV2: a.AppendableV2.AppenderV2(ctx), stats: a.stats}
}

type commitStatsAppenderV2 struct {
	storage.AppenderV2
	stats storage.CommitStats
}

func (a commitStatsAppenderV2) CommitStats() storage.CommitStats {
	return a.stats
}

type immutableStorage struct {
	storage.Storage
}

type immutableAppender struct {
	storage.Appender
}

func (a immutableAppender) GetRef(lset labels.Labels, hash uint64) (storage.SeriesRef, labels.Labels) {
	if gr, ok := a.Appender.(storage.GetRef); ok {
		return gr.GetRef(lset, hash)
	}
	return 0, labels.EmptyLabels()
}

func (immutableAppender) ImmutableGetRefLabels() bool { return true }

type immutableAppenderV2 struct {
	storage.AppenderV2
}

func (a immutableAppenderV2) GetRef(lset labels.Labels, hash uint64) (storage.SeriesRef, labels.Labels) {
	if gr, ok := a.AppenderV2.(storage.GetRef); ok {
		return gr.GetRef(lset, hash)
	}
	return 0, labels.EmptyLabels()
}

func (immutableAppenderV2) ImmutableGetRefLabels() bool { return true }

func (s immutableStorage) Appender(ctx context.Context) storage.Appender {
	return immutableAppender{Appender: s.Storage.Appender(ctx)}
}

func (s immutableStorage) AppenderV2(ctx context.Context) storage.AppenderV2 {
	return immutableAppenderV2{AppenderV2: s.Storage.AppenderV2(ctx)}
}

func TestFanoutAppender_GetRef(t *testing.T) {
	stored := labels.FromStrings(model.MetricNameLabel, "metric1", "job", "prometheus")
	lookup := labels.FromStrings(model.MetricNameLabel, "metric1", "job", strings.Clone("prometheus"))
	missing := labels.FromStrings(model.MetricNameLabel, "metric2", "job", "prometheus")
	require.NotSame(t, unsafe.StringData(stored.Get("job")), unsafe.StringData(lookup.Get("job")))

	db := teststorage.New(t)
	app := db.AppenderV2(t.Context())
	ref, err := app.Append(0, stored, 0, 1, 1, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	type immutableChecker interface {
		ImmutableGetRefLabels() bool
	}

	for _, appV2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("appV2=%v", appV2), func(t *testing.T) {
			for _, tc := range []struct {
				name          string
				primary       storage.Storage
				lset          labels.Labels
				wantRef       storage.SeriesRef
				wantImmutable bool
			}{
				{name: "series in primary", primary: db, lset: lookup, wantRef: ref, wantImmutable: false},
				{name: "series in immutable primary", primary: immutableStorage{Storage: db}, lset: lookup, wantRef: ref, wantImmutable: true},
				{name: "series not in primary", primary: db, lset: missing, wantImmutable: false},
				{
					name:    "primary without GetRef",
					primary: mockStorage{app: teststorage.NewAppendable(), appV2: teststorage.NewAppendable()},
					lset:    lookup,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := storage.NewFanout(nil, tc.primary, mockStorage{app: teststorage.NewAppendable(), appV2: teststorage.NewAppendable()})
					var fanoutApp any
					if appV2 {
						a := f.AppenderV2(t.Context())
						t.Cleanup(func() { _ = a.Rollback() })
						fanoutApp = a
					} else {
						a := f.Appender(t.Context())
						t.Cleanup(func() { _ = a.Rollback() })
						fanoutApp = a
					}

					gr, ok := fanoutApp.(storage.GetRef)
					require.True(t, ok)
					ic, ok := fanoutApp.(immutableChecker)
					require.True(t, ok)
					require.Equal(t, tc.wantImmutable, ic.ImmutableGetRefLabels())

					gotRef, gotLset := gr.GetRef(tc.lset, tc.lset.Hash())
					require.Equal(t, tc.wantRef, gotRef)
					if tc.wantRef == 0 {
						require.True(t, gotLset.IsEmpty())
						return
					}
					testutil.RequireEqual(t, stored, gotLset)
					require.Same(t, unsafe.StringData(stored.Get("job")), unsafe.StringData(gotLset.Get("job")))
					require.NotSame(t, unsafe.StringData(lookup.Get("job")), unsafe.StringData(gotLset.Get("job")))
				})
			}
		})
	}
}

func TestFanoutAppenderV2_AppendExemplars(t *testing.T) {
	h := tsdbutil.GenerateTestHistogram(0)
	fh := tsdbutil.GenerateTestFloatHistogram(0)
	ex := exemplar.Exemplar{Value: 1}

	expected := []sample{
		{L: labels.FromStrings(model.MetricNameLabel, "metric1"), ST: -1, V: 1, ES: []exemplar.Exemplar{ex}},
		{L: labels.FromStrings(model.MetricNameLabel, "metric2"), ST: -2, T: 1, H: h},
		{L: labels.FromStrings(model.MetricNameLabel, "metric3"), ST: -3, T: 2, FH: fh},
	}

	for _, tt := range fanoutAppenderTestCases(expected) {
		t.Run(tt.name, func(t *testing.T) {
			f := storage.NewFanout(nil, mockStorage{appV2: tt.primary}, mockStorage{appV2: tt.secondary})

			app := f.AppenderV2(t.Context())
			exApp, ok := app.(storage.ExemplarAppenderV2)
			require.True(t, ok)

			ref, err := exApp.Append(0, labels.FromStrings(model.MetricNameLabel, "metric1"), -1, 0, 1, nil, nil, storage.AOptions{})
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			_, err = exApp.AppendExemplars(ref, labels.FromStrings(model.MetricNameLabel, "metric1"), []exemplar.Exemplar{ex})
			switch {
			case tt.expectAppendErr:
				require.Error(t, err)
			case tt.expectExemplarError:
				var pErr *storage.AppendPartialError
				require.ErrorAs(t, err, &pErr)
				// One for primary, one for secondary, both for the only exemplar.
				require.Len(t, pErr.ExemplarErrors, 2)
				for _, eErr := range pErr.ExemplarErrors {
					require.Equal(t, 0, eErr.Index)
				}
			default:
				require.NoError(t, err)
			}

			_, err = exApp.Append(0, labels.FromStrings(model.MetricNameLabel, "metric2"), -2, 1, 0, h, nil, storage.AOptions{})
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			_, err = exApp.Append(0, labels.FromStrings(model.MetricNameLabel, "metric3"), -3, 2, 0, nil, fh, storage.AOptions{})
			if tt.expectAppendErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			err = exApp.Commit()
			if tt.expectCommitError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			require.Nil(t, tt.primary.PendingSamples())
			testutil.RequireEqual(t, tt.expectPrimarySamples, tt.primary.ResultSamples())
			require.Nil(t, tt.primary.RolledbackSamples())

			require.Nil(t, tt.secondary.PendingSamples())
			testutil.RequireEqual(t, tt.expectSecondarySamples, tt.secondary.ResultSamples())
			require.Nil(t, tt.secondary.RolledbackSamples())
		})
	}

	t.Run("secondary without ExemplarAppenderV2 is skipped", func(t *testing.T) {
		primary := teststorage.NewAppendable()
		secondary := teststorage.NewAppendable()
		f := storage.NewFanout(nil, mockStorage{appV2: primary}, mockStorage{appV2: &appendableV2WithoutExemplars{AppendableV2: secondary}})

		exApp := f.AppenderV2(t.Context()).(storage.ExemplarAppenderV2)
		lbls := labels.FromStrings(model.MetricNameLabel, "metric1")
		ref, err := exApp.Append(0, lbls, -1, 0, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)

		_, err = exApp.AppendExemplars(ref, lbls, []exemplar.Exemplar{ex})
		require.NoError(t, err)
		require.NoError(t, exApp.Commit())

		testutil.RequireEqual(t, []sample{{L: lbls, ST: -1, V: 1, ES: []exemplar.Exemplar{ex}}}, primary.ResultSamples())
		testutil.RequireEqual(t, []sample{{L: lbls, ST: -1, V: 1}}, secondary.ResultSamples())
	})

	t.Run("primary without ExemplarAppenderV2 returns error", func(t *testing.T) {
		primary := teststorage.NewAppendable()
		secondary := teststorage.NewAppendable()
		f := storage.NewFanout(nil, mockStorage{appV2: &appendableV2WithoutExemplars{AppendableV2: primary}}, mockStorage{appV2: secondary})

		exApp := f.AppenderV2(t.Context()).(storage.ExemplarAppenderV2)
		lbls := labels.FromStrings(model.MetricNameLabel, "metric1")
		ref, err := exApp.Append(0, lbls, -1, 0, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)

		_, err = exApp.AppendExemplars(ref, lbls, []exemplar.Exemplar{ex})
		require.ErrorContains(t, err, "does not implement ExemplarAppenderV2")
		require.NoError(t, exApp.Rollback())
	})
}

type appendableV2WithoutExemplars struct {
	storage.AppendableV2
}

type appenderV2WithoutExemplars struct {
	storage.AppenderV2
}

func (a *appendableV2WithoutExemplars) AppenderV2(ctx context.Context) storage.AppenderV2 {
	return &appenderV2WithoutExemplars{AppenderV2: a.AppendableV2.AppenderV2(ctx)}
}

// Recommended CLI invocation:
/*
	export bench=fanoutAppender && go test ./storage/... \
		-run '^$' -bench '^BenchmarkFanoutAppenderV2' \
		-benchtime 2s -count 6 -cpu 2 -timeout 999m \
		| tee ${bench}.txt
*/
func BenchmarkFanoutAppenderV2(b *testing.B) {
	ex := []exemplar.Exemplar{{Value: 1}}

	var series []labels.Labels
	for i := range 1000 {
		series = append(series, labels.FromStrings(model.MetricNameLabel, "metric1", "i", strconv.Itoa(i)))
	}
	for _, tt := range fanoutAppenderTestCases(nil) {
		// Turn our mock appender into ~noop for no allocs.
		tt.primary.SkipRecording(true)
		tt.secondary.SkipRecording(true)

		b.Run(tt.name, func(b *testing.B) {
			f := storage.NewFanout(nil, mockStorage{appV2: tt.primary}, mockStorage{appV2: tt.secondary})

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				app := f.AppenderV2(b.Context())
				for _, s := range series {
					// Purposefully skip errors as we want to benchmark error cases too (majority of the fanout logic).
					_, _ = app.Append(0, s, 0, 0, 1, nil, nil, storage.AOptions{
						Exemplars: ex,
					})
				}
				require.NoError(b, app.Rollback())
			}
		})
	}
}

func TestFanout_ChunkQuerierFloatEncoding(t *testing.T) {
	ctx := context.Background()
	lbls := labels.FromStrings(model.MetricNameLabel, "a")

	// The primary and the secondary hold interleaved samples for the same
	// series, so their chunks overlap and have to be re-encoded on merge.
	newStorage := func(timestamps ...int64) storage.Storage {
		s := teststorage.New(t)
		app := s.Appender(ctx)
		for _, ts := range timestamps {
			_, err := app.Append(0, lbls, ts, float64(ts))
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
		return s
	}

	for name, tc := range map[string]struct {
		newFanout func(primary, secondary storage.Storage) storage.Storage
		expected  chunkenc.Encoding
	}{
		"nil getter defaults to xor": {
			newFanout: func(primary, secondary storage.Storage) storage.Storage {
				return storage.NewFanout(nil, primary, secondary)
			},
			expected: chunkenc.EncXOR,
		},
		"xor": {
			newFanout: func(primary, secondary storage.Storage) storage.Storage {
				return storage.NewFanoutWithOptions(nil, storage.FanoutOptions{FloatEncoding: func() chunkenc.Encoding { return chunkenc.EncXOR }}, primary, secondary)
			},
			expected: chunkenc.EncXOR,
		},
		"xor2": {
			newFanout: func(primary, secondary storage.Storage) storage.Storage {
				return storage.NewFanoutWithOptions(nil, storage.FanoutOptions{FloatEncoding: func() chunkenc.Encoding { return chunkenc.EncXOR2 }}, primary, secondary)
			},
			expected: chunkenc.EncXOR2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := tc.newFanout(newStorage(0, 2000, 4000), newStorage(1000, 3000, 5000))

			q, err := f.ChunkQuerier(0, 5000)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, q.Close()) })

			ss := q.Select(ctx, true, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, "a"))
			require.True(t, ss.Next())
			chks, err := storage.ExpandChunks(ss.At().Iterator(nil))
			require.NoError(t, err)
			require.Len(t, chks, 1)
			require.Equal(t, tc.expected, chks[0].Chunk.Encoding())

			samples, err := storage.ExpandSamples(chks[0].Chunk.Iterator(nil), nil)
			require.NoError(t, err)
			require.Len(t, samples, 6)

			require.False(t, ss.Next())
			require.NoError(t, ss.Err())
		})
	}

	t.Run("snapshot once per ChunkQuerier", func(t *testing.T) {
		newMultiSeriesStorage := func(timestamps ...int64) storage.Storage {
			s := teststorage.New(t)
			app := s.Appender(ctx)
			for _, name := range []string{"a", "b"} {
				l := labels.FromStrings(model.MetricNameLabel, name, "job", "test")
				for _, ts := range timestamps {
					_, err := app.Append(0, l, ts, float64(ts))
					require.NoError(t, err)
				}
			}
			require.NoError(t, app.Commit())
			return s
		}

		enc := chunkenc.EncXOR
		f := storage.NewFanoutWithOptions(
			nil,
			storage.FanoutOptions{FloatEncoding: func() chunkenc.Encoding { return enc }},
			newMultiSeriesStorage(0, 2000, 4000),
			newMultiSeriesStorage(1000, 3000, 5000),
		)

		q, err := f.ChunkQuerier(0, 5000)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, q.Close()) })

		matcher := labels.MustNewMatcher(labels.MatchEqual, "job", "test")
		ss := q.Select(ctx, true, nil, matcher)
		require.True(t, ss.Next())
		chks, err := storage.ExpandChunks(ss.At().Iterator(nil))
		require.NoError(t, err)
		require.Len(t, chks, 1)
		require.Equal(t, chunkenc.EncXOR, chks[0].Chunk.Encoding())

		// Flipping the getter mid-query must not switch later overlapping
		// series in the same ChunkQuerier.
		enc = chunkenc.EncXOR2

		require.True(t, ss.Next())
		chks, err = storage.ExpandChunks(ss.At().Iterator(nil))
		require.NoError(t, err)
		require.Len(t, chks, 1)
		require.Equal(t, chunkenc.EncXOR, chks[0].Chunk.Encoding())
		require.False(t, ss.Next())
		require.NoError(t, ss.Err())

		// A new ChunkQuerier picks up the reloaded encoding.
		q2, err := f.ChunkQuerier(0, 5000)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, q2.Close()) })

		ss2 := q2.Select(ctx, true, nil, matcher)
		var got int
		for ss2.Next() {
			got++
			chks, err := storage.ExpandChunks(ss2.At().Iterator(nil))
			require.NoError(t, err)
			require.Len(t, chks, 1)
			require.Equal(t, chunkenc.EncXOR2, chks[0].Chunk.Encoding())
		}
		require.NoError(t, ss2.Err())
		require.Equal(t, 2, got)
	})
}
