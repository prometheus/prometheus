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
	"context"
	"fmt"
	"net/url"
	"sort"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	config_util "github.com/prometheus/common/config"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/teststorage"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestStorage_CostSamplingQueryable_ConfigReload(t *testing.T) {
	s := NewStorage(nil, prometheus.NewRegistry(), nil, t.TempDir(), defaultFlushDeadline, nil, false, false, false)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	empty := &config.Config{GlobalConfig: config.DefaultGlobalConfig}
	configured := &config.Config{GlobalConfig: config.DefaultGlobalConfig}
	reader := config.DefaultRemoteReadConfig
	reader.URL = &config_util.URL{URL: &url.URL{Scheme: "http", Host: "example.invalid"}}
	configured.RemoteReadConfigs = []*config.RemoteReadConfig{&reader}
	for _, cfg := range []*config.Config{empty, configured, empty} {
		require.NoError(t, s.ApplyConfig(cfg))
		source, supported := s.CostSamplingQueryable()
		require.Nil(t, source)
		require.Equal(t, len(cfg.RemoteReadConfigs) == 0, supported)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			_, _ = s.CostSamplingQueryable()
		}
	})
	for range 10 {
		require.NoError(t, s.ApplyConfig(configured))
		require.NoError(t, s.ApplyConfig(empty))
	}
	wg.Wait()
}

func TestNoDuplicateReadConfigs(t *testing.T) {
	dir := t.TempDir()

	cfg1 := config.RemoteReadConfig{
		Name: "write-1",
		URL: &config_util.URL{
			URL: &url.URL{
				Scheme: "http",
				Host:   "localhost1",
			},
		},
	}
	cfg2 := config.RemoteReadConfig{
		Name: "write-2",
		URL: &config_util.URL{
			URL: &url.URL{
				Scheme: "http",
				Host:   "localhost2",
			},
		},
	}
	cfg3 := config.RemoteReadConfig{
		URL: &config_util.URL{
			URL: &url.URL{
				Scheme: "http",
				Host:   "localhost3",
			},
		},
	}

	type testcase struct {
		cfgs []*config.RemoteReadConfig
		err  bool
	}

	cases := []testcase{
		{ // Duplicates but with different names, we should not get an error.
			cfgs: []*config.RemoteReadConfig{
				&cfg1,
				&cfg2,
			},
			err: false,
		},
		{ // Duplicates but one with no name, we should not get an error.
			cfgs: []*config.RemoteReadConfig{
				&cfg1,
				&cfg3,
			},
			err: false,
		},
		{ // Duplicates both with no name, we should get an error.
			cfgs: []*config.RemoteReadConfig{
				&cfg3,
				&cfg3,
			},
			err: true,
		},
	}

	for _, tc := range cases {
		t.Run("", func(t *testing.T) {
			s := NewStorage(nil, nil, nil, dir, defaultFlushDeadline, nil, false, false, false)
			conf := &config.Config{
				GlobalConfig:      config.DefaultGlobalConfig,
				RemoteReadConfigs: tc.cfgs,
			}
			err := s.ApplyConfig(conf)
			prometheus.Unregister(s.rws.highestTimestamp)
			gotError := err != nil
			require.Equal(t, tc.err, gotError)
			require.NoError(t, s.Close())
		})
	}
}

func TestExternalLabelsQuerierAddExternalLabels(t *testing.T) {
	tests := []struct {
		el          labels.Labels
		inMatchers  []*labels.Matcher
		outMatchers []*labels.Matcher
		added       []string
	}{
		{
			inMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "job", "api-server"),
			},
			outMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "job", "api-server"),
			},
			added: []string{},
		},
		{
			el: labels.FromStrings("dc", "berlin-01", "region", "europe"),
			inMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "job", "api-server"),
			},
			outMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "job", "api-server"),
				labels.MustNewMatcher(labels.MatchEqual, "region", "europe"),
				labels.MustNewMatcher(labels.MatchEqual, "dc", "berlin-01"),
			},
			added: []string{"dc", "region"},
		},
		{
			el: labels.FromStrings("dc", "berlin-01", "region", "europe"),
			inMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "job", "api-server"),
				labels.MustNewMatcher(labels.MatchEqual, "dc", "munich-02"),
			},
			outMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "job", "api-server"),
				labels.MustNewMatcher(labels.MatchEqual, "region", "europe"),
				labels.MustNewMatcher(labels.MatchEqual, "dc", "munich-02"),
			},
			added: []string{"region"},
		},
	}

	for i, test := range tests {
		q := &querier{externalLabels: test.el}
		matchers, added := q.addExternalLabels(test.inMatchers)

		sort.Slice(test.outMatchers, func(i, j int) bool { return test.outMatchers[i].Name < test.outMatchers[j].Name })
		sort.Slice(matchers, func(i, j int) bool { return matchers[i].Name < matchers[j].Name })

		require.Equal(t, test.outMatchers, matchers, "%d", i)
		require.Equal(t, test.added, added, "%d", i)
	}
}

func TestSeriesSetFilter(t *testing.T) {
	tests := []struct {
		in       *prompb.QueryResult
		toRemove []string

		expected *prompb.QueryResult
	}{
		{
			toRemove: []string{"foo"},
			in: &prompb.QueryResult{
				Timeseries: []*prompb.TimeSeries{
					{Labels: prompb.FromLabels(labels.FromStrings("foo", "bar", "a", "b"), nil)},
				},
			},
			expected: &prompb.QueryResult{
				Timeseries: []*prompb.TimeSeries{
					{Labels: prompb.FromLabels(labels.FromStrings("a", "b"), nil)},
				},
			},
		},
	}

	for _, tc := range tests {
		filtered := newSeriesSetFilter(FromQueryResult(true, tc.in), tc.toRemove)
		act, ws, err := ToQueryResult(filtered, 1e6)
		require.NoError(t, err)
		require.Empty(t, ws)
		require.Equal(t, tc.expected, act)
	}
}

type mockedRemoteClient struct {
	got         *prompb.Query
	gotMultiple []*prompb.Query
	store       []*prompb.TimeSeries
	b           labels.ScratchBuilder
}

func (c *mockedRemoteClient) Read(_ context.Context, query *prompb.Query, sortSeries bool) (storage.SeriesSet, error) {
	if c.got != nil {
		return nil, fmt.Errorf("expected only one call to remote client got: %v", query)
	}
	c.got = query

	matchers, err := FromLabelMatchers(query.Matchers)
	if err != nil {
		return nil, err
	}

	q := &prompb.QueryResult{}
	for _, s := range c.store {
		l := s.ToLabels(&c.b, nil)
		var notMatch bool

		for _, m := range matchers {
			if v := l.Get(m.Name); v != "" {
				if !m.Matches(v) {
					notMatch = true
					break
				}
			}
		}

		if notMatch {
			continue
		}
		// Filter samples by query time range
		var filteredSamples []prompb.Sample
		for _, sample := range s.Samples {
			if sample.Timestamp >= query.StartTimestampMs && sample.Timestamp <= query.EndTimestampMs {
				filteredSamples = append(filteredSamples, sample)
			}
		}
		q.Timeseries = append(q.Timeseries, &prompb.TimeSeries{Labels: s.Labels, Samples: filteredSamples})
	}
	return FromQueryResult(sortSeries, q), nil
}

func (c *mockedRemoteClient) ReadMultiple(_ context.Context, queries []*prompb.Query, sortSeries bool) (storage.SeriesSet, error) {
	// Store the queries for verification
	c.gotMultiple = make([]*prompb.Query, len(queries))
	copy(c.gotMultiple, queries)

	// Simulate the same behavior as the real client
	var results []*prompb.QueryResult
	for _, query := range queries {
		matchers, err := FromLabelMatchers(query.Matchers)
		if err != nil {
			return nil, err
		}

		q := &prompb.QueryResult{}
		for _, s := range c.store {
			l := s.ToLabels(&c.b, nil)
			var notMatch bool

			for _, m := range matchers {
				v := l.Get(m.Name)
				if !m.Matches(v) {
					notMatch = true
					break
				}
			}

			if notMatch {
				continue
			}
			// Filter samples by query time range
			var filteredSamples []prompb.Sample
			for _, sample := range s.Samples {
				if sample.Timestamp >= query.StartTimestampMs && sample.Timestamp <= query.EndTimestampMs {
					filteredSamples = append(filteredSamples, sample)
				}
			}
			q.Timeseries = append(q.Timeseries, &prompb.TimeSeries{Labels: s.Labels, Samples: filteredSamples})
		}
		results = append(results, q)
	}

	// Use the same logic as the real client
	return combineQueryResults(results, sortSeries)
}

func (c *mockedRemoteClient) reset() {
	c.got = nil
	c.gotMultiple = nil
}

func TestChunkQuerierFloatEncoding(t *testing.T) {
	for name, tc := range map[string]struct {
		floatEncoding storage.FloatEncodingFunc
		expected      chunkenc.Encoding
	}{
		"nil getter defaults to xor": {
			floatEncoding: nil,
			expected:      chunkenc.EncXOR,
		},
		"xor": {
			floatEncoding: func() chunkenc.Encoding { return chunkenc.EncXOR },
			expected:      chunkenc.EncXOR,
		},
		"xor2": {
			floatEncoding: func() chunkenc.Encoding { return chunkenc.EncXOR2 },
			expected:      chunkenc.EncXOR2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := &mockedRemoteClient{
				store: []*prompb.TimeSeries{
					{
						Labels:  []prompb.Label{{Name: "a", Value: "b"}},
						Samples: []prompb.Sample{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}},
					},
				},
			}
			c := newSampleAndChunkQueryableClient(
				m,
				labels.EmptyLabels(),
				nil,
				true,
				func() (int64, error) { return 0, nil },
				tc.floatEncoding,
			)
			q, err := c.ChunkQuerier(0, 10)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, q.Close()) })

			ss := q.Select(context.Background(), true, nil, labels.MustNewMatcher(labels.MatchEqual, "a", "b"))
			require.True(t, ss.Next())
			chks, err := storage.ExpandChunks(ss.At().Iterator(nil))
			require.NoError(t, err)
			require.Len(t, chks, 1)
			require.Equal(t, tc.expected, chks[0].Chunk.Encoding())
			require.False(t, ss.Next())
			require.NoError(t, ss.Err())
		})
	}

	t.Run("snapshot once per ChunkQuerier", func(t *testing.T) {
		m := &mockedRemoteClient{
			store: []*prompb.TimeSeries{
				{
					Labels:  []prompb.Label{{Name: "a", Value: "1"}, {Name: "job", Value: "test"}},
					Samples: []prompb.Sample{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}},
				},
				{
					Labels:  []prompb.Label{{Name: "a", Value: "2"}, {Name: "job", Value: "test"}},
					Samples: []prompb.Sample{{Timestamp: 1, Value: 1}, {Timestamp: 2, Value: 2}},
				},
			},
		}
		enc := chunkenc.EncXOR
		c := newSampleAndChunkQueryableClient(
			m,
			labels.EmptyLabels(),
			nil,
			true,
			func() (int64, error) { return 0, nil },
			func() chunkenc.Encoding { return enc },
		)
		q, err := c.ChunkQuerier(0, 10)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, q.Close()) })

		matcher := labels.MustNewMatcher(labels.MatchEqual, "job", "test")

		// Flipping the getter mid-iteration must not change the encoding of
		// remaining series in the same ChunkQuerier.
		ss := q.Select(context.Background(), true, nil, matcher)
		require.True(t, ss.Next())
		chks, err := storage.ExpandChunks(ss.At().Iterator(nil))
		require.NoError(t, err)
		require.Len(t, chks, 1)
		require.Equal(t, chunkenc.EncXOR, chks[0].Chunk.Encoding())

		enc = chunkenc.EncXOR2

		require.True(t, ss.Next())
		chks, err = storage.ExpandChunks(ss.At().Iterator(nil))
		require.NoError(t, err)
		require.Len(t, chks, 1)
		require.Equal(t, chunkenc.EncXOR, chks[0].Chunk.Encoding())
		require.False(t, ss.Next())
		require.NoError(t, ss.Err())

		// A new ChunkQuerier picks up the updated encoding.
		m.reset()
		q2, err := c.ChunkQuerier(0, 10)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, q2.Close()) })

		ss = q2.Select(context.Background(), true, nil, matcher)
		var got int
		for ss.Next() {
			got++
			chks, err := storage.ExpandChunks(ss.At().Iterator(nil))
			require.NoError(t, err)
			require.Len(t, chks, 1)
			require.Equal(t, chunkenc.EncXOR2, chks[0].Chunk.Encoding())
		}
		require.NoError(t, ss.Err())
		require.Equal(t, 2, got)
	})
}

func TestSampleAndChunkQueryableClient(t *testing.T) {
	m := &mockedRemoteClient{
		// Samples does not matter for below tests.
		store: []*prompb.TimeSeries{
			{Labels: []prompb.Label{{Name: "a", Value: "b"}}},
			{Labels: []prompb.Label{{Name: "a", Value: "b3"}, {Name: "region", Value: "us"}}},
			{Labels: []prompb.Label{{Name: "a", Value: "b2"}, {Name: "region", Value: "europe"}}},
		},
		b: labels.NewScratchBuilder(0),
	}

	for _, tc := range []struct {
		name             string
		matchers         []*labels.Matcher
		mint, maxt       int64
		externalLabels   labels.Labels
		requiredMatchers []*labels.Matcher
		readRecent       bool
		callback         startTimeCallback

		expectedQuery  *prompb.Query
		expectedSeries []labels.Labels
	}{
		{
			name: "empty",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchNotEqual, "a", "something"),
			},
			readRecent: true,

			expectedQuery: &prompb.Query{
				StartTimestampMs: 1,
				EndTimestampMs:   2,
				Matchers: []*prompb.LabelMatcher{
					{Type: prompb.LabelMatcher_NEQ, Name: "a", Value: "something"},
				},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b"),
				labels.FromStrings("a", "b2", "region", "europe"),
				labels.FromStrings("a", "b3", "region", "us"),
			},
		},
		{
			name: "external labels specified, not explicitly requested",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchNotEqual, "a", "something"),
			},
			readRecent:     true,
			externalLabels: labels.FromStrings("region", "europe"),

			expectedQuery: &prompb.Query{
				StartTimestampMs: 1,
				EndTimestampMs:   2,
				Matchers: []*prompb.LabelMatcher{
					{Type: prompb.LabelMatcher_NEQ, Name: "a", Value: "something"},
					{Type: prompb.LabelMatcher_EQ, Name: "region", Value: "europe"},
				},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b"),
				labels.FromStrings("a", "b2"),
			},
		},
		{
			name: "external labels specified, explicitly requested europe",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchNotEqual, "a", "something"),
				labels.MustNewMatcher(labels.MatchEqual, "region", "europe"),
			},
			readRecent:     true,
			externalLabels: labels.FromStrings("region", "europe"),

			expectedQuery: &prompb.Query{
				StartTimestampMs: 1,
				EndTimestampMs:   2,
				Matchers: []*prompb.LabelMatcher{
					{Type: prompb.LabelMatcher_NEQ, Name: "a", Value: "something"},
					{Type: prompb.LabelMatcher_EQ, Name: "region", Value: "europe"},
				},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b"),
				labels.FromStrings("a", "b2", "region", "europe"),
			},
		},
		{
			name: "external labels specified, explicitly requested not europe",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchNotEqual, "a", "something"),
				labels.MustNewMatcher(labels.MatchEqual, "region", "us"),
			},
			readRecent:     true,
			externalLabels: labels.FromStrings("region", "europe"),

			expectedQuery: &prompb.Query{
				StartTimestampMs: 1,
				EndTimestampMs:   2,
				Matchers: []*prompb.LabelMatcher{
					{Type: prompb.LabelMatcher_NEQ, Name: "a", Value: "something"},
					{Type: prompb.LabelMatcher_EQ, Name: "region", Value: "us"},
				},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b"),
				labels.FromStrings("a", "b3", "region", "us"),
			},
		},
		{
			name: "prefer local storage",
			mint: 0, maxt: 50,
			callback:   func() (i int64, err error) { return 100, nil },
			readRecent: false,

			expectedQuery: &prompb.Query{
				StartTimestampMs: 0,
				EndTimestampMs:   50,
				Matchers:         []*prompb.LabelMatcher{},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b"),
				labels.FromStrings("a", "b2", "region", "europe"),
				labels.FromStrings("a", "b3", "region", "us"),
			},
		},
		{
			name: "prefer local storage, limited time",
			mint: 0, maxt: 50,
			callback:   func() (i int64, err error) { return 20, nil },
			readRecent: false,

			expectedQuery: &prompb.Query{
				StartTimestampMs: 0,
				EndTimestampMs:   20,
				Matchers:         []*prompb.LabelMatcher{},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b"),
				labels.FromStrings("a", "b2", "region", "europe"),
				labels.FromStrings("a", "b3", "region", "us"),
			},
		},
		{
			name: "prefer local storage, skipped",
			mint: 30, maxt: 50,
			callback:   func() (i int64, err error) { return 20, nil },
			readRecent: false,

			expectedQuery:  nil,
			expectedSeries: nil, // Noop should be used.
		},
		{
			name: "required matcher specified, user also specifies same",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "a", "b2"),
			},
			readRecent: true,
			requiredMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "a", "b2"),
			},

			expectedQuery: &prompb.Query{
				StartTimestampMs: 1,
				EndTimestampMs:   2,
				Matchers: []*prompb.LabelMatcher{
					{Type: prompb.LabelMatcher_EQ, Name: "a", Value: "b2"},
				},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b2", "region", "europe"),
			},
		},
		{
			name: "required matcher specified",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "a", "b2"),
			},
			readRecent: true,
			requiredMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "a", "b2"),
			},

			expectedQuery: &prompb.Query{
				StartTimestampMs: 1,
				EndTimestampMs:   2,
				Matchers: []*prompb.LabelMatcher{
					{Type: prompb.LabelMatcher_EQ, Name: "a", Value: "b2"},
				},
			},
			expectedSeries: []labels.Labels{
				labels.FromStrings("a", "b2", "region", "europe"),
			},
		},
		{
			name: "required matcher specified, given matcher does not match",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchNotEqual, "a", "something"),
			},
			readRecent: true,
			requiredMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "a", "b2"),
			},

			expectedQuery:  nil,
			expectedSeries: nil, // Given matchers does not match with required ones, noop expected.
		},
		{
			name: "required matcher specified, given matcher does not match2",
			mint: 1, maxt: 2,
			matchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchNotEqual, "x", "something"),
			},
			readRecent: true,
			requiredMatchers: []*labels.Matcher{
				labels.MustNewMatcher(labels.MatchEqual, "a", "b2"),
			},
			expectedQuery:  nil,
			expectedSeries: nil, // Given matchers does not match with required ones, noop expected.
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.reset()

			c := NewSampleAndChunkQueryableClient(
				m,
				tc.externalLabels,
				tc.requiredMatchers,
				tc.readRecent,
				tc.callback,
			)
			q, err := c.Querier(tc.mint, tc.maxt)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, q.Close())
			}()

			ss := q.Select(t.Context(), true, nil, tc.matchers...)
			require.NoError(t, err)
			require.Equal(t, annotations.Annotations(nil), ss.Warnings())

			require.Equal(t, tc.expectedQuery, m.got)

			var got []labels.Labels
			for ss.Next() {
				got = append(got, ss.At().Labels())
			}
			require.NoError(t, ss.Err())
			testutil.RequireEqual(t, tc.expectedSeries, got)
		})
	}

	t.Run("search warnings", func(t *testing.T) {
		local := teststorage.New(t)
		app := local.AppenderV2(t.Context())
		lbls := labels.FromStrings("__name__", "up", "job", "prometheus")
		ref, err := app.Append(0, lbls, 0, 1000, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		_, err = app.Append(ref, lbls, 0, 1500, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		require.NoError(t, app.Commit())

		for _, tc := range []struct {
			name       string
			mint, maxt int64
			readRecent bool
			warning    bool
			empty      bool
		}{
			{name: "overlapping local history", mint: 0, maxt: 2000, warning: true},
			{name: "before local history", mint: 0, maxt: 999, warning: true, empty: true},
			{name: "local start boundary", mint: 1000, maxt: 2000, warning: true},
			{name: "recent range excludes remote", mint: 1001, maxt: 2000},
			{name: "read recent includes remote", mint: 1001, maxt: 2000, readRecent: true, warning: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client := &mockedRemoteClient{}
				remote := &Storage{queryables: []storage.SampleAndChunkQueryable{NewSampleAndChunkQueryableClient(
					client, labels.EmptyLabels(), nil, tc.readRecent, func() (int64, error) { return 1000, nil },
				)}}
				primary, err := local.Querier(tc.mint, tc.maxt)
				require.NoError(t, err)
				secondary, err := remote.Querier(tc.mint, tc.maxt)
				require.NoError(t, err)
				q := storage.NewMergeQuerier([]storage.Querier{primary}, []storage.Querier{secondary}, storage.ChainedSeriesMerge)
				defer func() { require.NoError(t, q.Close()) }()
				searcher, ok := q.(storage.Searcher)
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
						if tc.empty {
							require.Empty(t, values)
						} else {
							require.Equal(t, method.expected, values)
						}
						if tc.warning {
							warnings := rs.Warnings().AsErrors()
							require.Len(t, warnings, 1)
							require.EqualError(t, warnings[0], "search is not supported by a secondary storage backend; results may be incomplete")
						} else {
							require.Empty(t, rs.Warnings())
						}
						require.Nil(t, client.got)
						require.Empty(t, client.gotMultiple)
					})
				}
			})
		}
	})
}
