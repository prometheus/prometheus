// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v1

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/common/route"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/scrape"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/searchexpr"
)

// searchAll matches every metric name and every label name of the test data.
// The metric_names and label_names endpoints require a search.
const searchAll = "_ OR up OR instance OR job"

// newSearchTestAPI creates a minimal API suitable for search endpoint testing.
func newSearchTestAPI(t *testing.T) *API {
	t.Helper()

	s := promqltest.LoadedStorage(t, `
		load 1m
			go_gc_duration_seconds{instance="localhost:9090", job="prometheus"} 0+1x100
			go_gc_heap_goal_bytes{instance="localhost:9090", job="prometheus"} 0+1x100
			go_goroutines{instance="localhost:9090", job="prometheus"} 0+1x100
			up{instance="localhost:9090", job="prometheus"} 1+0x100
			up{instance="localhost:9091", job="node"} 1+0x100
			process_cpu_seconds_total{instance="localhost:9090", job="prometheus"} 0+1x100
	`)

	tr := newTestTargetRetriever([]*testTargetParams{
		{
			Identifier: "test",
			Labels: labels.FromMap(map[string]string{
				model.SchemeLabel:      "http",
				model.AddressLabel:     "localhost:9090",
				model.MetricsPathLabel: "/metrics",
				model.JobLabel:         "prometheus",
			}),
			Params: url.Values{},
			Active: true,
		},
	})
	require.NoError(t, tr.SetMetadataStoreForTargets("test", &testMetaStore{
		Metadata: []scrape.MetricMetadata{
			{MetricFamily: "go_gc_duration_seconds", Type: model.MetricTypeGauge, Help: "GC duration.", Unit: "seconds"},
			{MetricFamily: "go_goroutines", Type: model.MetricTypeGauge, Help: "Number of goroutines."},
			{MetricFamily: "up", Type: model.MetricTypeGauge, Help: "Target is up."},
		},
	}))

	// The test data is loaded from t=0 to t=6000s (100 minutes at 1m intervals).
	// Use a fixed now at t=7200s so the default 1-hour lookback [3600s, 7200s] covers the data.
	fixedNow := time.Unix(7200, 0)
	return &API{
		Queryable:       s,
		targetRetriever: tr.toFactory(),
		now:             func() time.Time { return fixedNow },
		config:          func() config.Config { return samplePrometheusCfg },
		ready:           func(f http.HandlerFunc) http.HandlerFunc { return f },
		parser:          parser.NewParser(parser.Options{}),
		enableSearch:    true,
		metaCache:       &searchMetadataCache{},
	}
}

// minimalSearchAPI returns an API with only the fields a search-endpoint
// test needs when it doesn't want the full target-retriever/storage
// scaffolding from newSearchTestAPI. metaCache is initialized so the
// metadata-cache path matches production. Callers must set Queryable
// before use.
func minimalSearchAPI() *API {
	return &API{
		now:          func() time.Time { return time.Unix(7200, 0) },
		ready:        func(f http.HandlerFunc) http.HandlerFunc { return f },
		parser:       parser.NewParser(parser.Options{}),
		enableSearch: true,
		metaCache:    &searchMetadataCache{},
	}
}

// parseNDJSON parses NDJSON response body into individual JSON objects.
func parseNDJSON(t *testing.T, body string) []json.RawMessage {
	t.Helper()
	var lines []json.RawMessage
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		lines = append(lines, json.RawMessage(line))
	}
	require.NoError(t, scanner.Err())
	return lines
}

// doSearchRequest performs a GET request to the search endpoint.
func doSearchRequest(t *testing.T, api *API, path string, params url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return doSearchRequestCtx(t.Context(), t, api, path, params)
}

// doSearchRequestCtx performs a GET request to the search endpoint with a
// caller-supplied context. A nil ctx uses the default request context.
func doSearchRequestCtx(ctx context.Context, t *testing.T, api *API, path string, params url.Values) *httptest.ResponseRecorder {
	t.Helper()

	r := route.New()
	api.Register(r)

	req := httptest.NewRequest(http.MethodGet, path+"?"+params.Encode(), http.NoBody)
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)
	return rec
}

type errorSearchQuerier struct {
	errorTestQuerier
	err error
}

func (q errorSearchQuerier) SearchLabelNames(context.Context, *storage.SearchHints, ...*labels.Matcher) storage.SearchResultSet {
	return storage.ErrSearchResultSet(q.err)
}

func (q errorSearchQuerier) SearchLabelValues(context.Context, string, *storage.SearchHints, ...*labels.Matcher) storage.SearchResultSet {
	return storage.ErrSearchResultSet(q.err)
}

func TestAPI_SearchEndpoints_UnavailableStorage(t *testing.T) {
	testCases := []struct {
		name          string
		newQueryable  func() errorTestQueryable
		expectedError string
	}{
		{
			name:          "querier error",
			newQueryable:  func() errorTestQueryable { return errorTestQueryable{err: tsdb.ErrNotReady} },
			expectedError: tsdb.ErrNotReady.Error(),
		},
		{
			name: "search result error",
			newQueryable: func() errorTestQueryable {
				return errorTestQueryable{q: errorSearchQuerier{err: tsdb.ErrNotReady}}
			},
			expectedError: tsdb.ErrNotReady.Error(),
		},
		{
			name: "unsupported primary",
			newQueryable: func() errorTestQueryable {
				return errorTestQueryable{q: &closeCountingQuerier{Querier: errorTestQuerier{}}}
			},
			expectedError: "search not supported by storage",
		},
		{
			name: "unsupported primary in a merge",
			newQueryable: func() errorTestQueryable {
				return errorTestQueryable{q: &closeCountingQuerier{Querier: storage.NewMergeQuerier(
					[]storage.Querier{fixedSearchQuerier{rs: storage.EmptySearchResultSet()}, errorTestQuerier{}},
					nil,
					storage.ChainedSeriesMerge,
				)}}
			},
			expectedError: "search not supported by storage",
		},
	}

	endpoints := []struct {
		name   string
		path   string
		params url.Values
	}{
		{name: "metric names", path: "/search/metric_names", params: url.Values{"search": {searchAll}}},
		{name: "label names", path: "/search/label_names", params: url.Values{"search": {searchAll}}},
		{name: "label values", path: "/search/label_values", params: url.Values{"label": []string{"job"}}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			api := minimalSearchAPI()
			r := route.New()
			api.Register(r)

			for _, endpoint := range endpoints {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					t.Run(method+" "+endpoint.name, func(t *testing.T) {
						queryable := tc.newQueryable()
						api.Queryable = queryable
						var req *http.Request
						if method == http.MethodPost {
							req = httptest.NewRequest(method, "http://example.com"+endpoint.path, strings.NewReader(endpoint.params.Encode()))
							req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
						} else {
							req = httptest.NewRequest(method, "http://example.com"+endpoint.path+"?"+endpoint.params.Encode(), http.NoBody)
						}
						rec := httptest.NewRecorder()
						r.ServeHTTP(rec, req.WithContext(t.Context()))
						if q, ok := queryable.q.(*closeCountingQuerier); ok {
							require.Equal(t, 1, q.closeCalls)
						}
						require.Equal(t, http.StatusInternalServerError, rec.Code)
						require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

						var response Response
						require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
						require.Equal(t, statusError, response.Status)
						require.Equal(t, errorUnavailable.str, response.ErrorType)
						require.Equal(t, tc.expectedError, response.Error)
					})
				}
			}
		})
	}
}

type closeCountingQuerier struct {
	storage.Querier
	closeCalls int
}

type searchTestQueryable struct {
	storage.Queryable
	storage.ChunkQueryable
}

func (q *closeCountingQuerier) Close() error {
	q.closeCalls++
	return q.Querier.Close()
}

type closeCountingSearchQuerier struct {
	*closeCountingQuerier
	sets []*closeCountingSearchSet
}

func (q *closeCountingSearchQuerier) track(rs storage.SearchResultSet) storage.SearchResultSet {
	set := &closeCountingSearchSet{SearchResultSet: rs}
	q.sets = append(q.sets, set)
	return set
}

func (q *closeCountingSearchQuerier) SearchLabelNames(ctx context.Context, hints *storage.SearchHints, matchers ...*labels.Matcher) storage.SearchResultSet {
	return q.track(q.Querier.(storage.Searcher).SearchLabelNames(ctx, hints, matchers...))
}

func (q *closeCountingSearchQuerier) SearchLabelValues(ctx context.Context, name string, hints *storage.SearchHints, matchers ...*labels.Matcher) storage.SearchResultSet {
	return q.track(q.Querier.(storage.Searcher).SearchLabelValues(ctx, name, hints, matchers...))
}

type closeCountingSearchSet struct {
	storage.SearchResultSet
	closeCalls int
}

func (s *closeCountingSearchSet) Close() error {
	s.closeCalls++
	return s.SearchResultSet.Close()
}

func TestAPI_SearchEndpoints_SecondaryWarnings(t *testing.T) {
	local := promqltest.LoadedStorage(t, `
		load 1m
			up{job="prometheus"} 1+0x2
			requests_total{job="node"} 0+1x2
	`)

	for _, tc := range []struct {
		name          string
		nested        bool
		secondaryOnly bool
		noopSecondary bool
		empty         bool
		emptyRange    bool
	}{
		{name: "unsupported secondary"},
		{name: "nested unsupported secondaries", nested: true},
		{name: "unsupported secondary only", secondaryOnly: true, empty: true},
		{name: "empty matching results", empty: true},
		{name: "noop secondary", noopSecondary: true},
		{name: "empty time range", empty: true, emptyRange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, endpoint := range []struct {
				name     string
				path     string
				field    string
				expected []string
			}{
				{"metric names", "/search/metric_names", "name", []string{"requests_total", "up"}},
				{"label names", "/search/label_names", "name", []string{"__name__", "job"}},
				{"label values", "/search/label_values", "value", []string{"node", "prometheus"}},
			} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					for _, limit := range []int{1, 100} {
						t.Run(fmt.Sprintf("%s/%s/limit=%d", endpoint.name, method, limit), func(t *testing.T) {
							api := minimalSearchAPI()
							var queriers []*closeCountingQuerier
							var searchers []*closeCountingSearchQuerier
							api.Queryable = searchTestQueryable{Queryable: storage.QueryableFunc(func(mint, maxt int64) (storage.Querier, error) {
								if tc.emptyRange {
									return local.Querier(mint, maxt)
								}
								var primaries []storage.Querier
								if !tc.secondaryOnly {
									q, err := local.Querier(mint, maxt)
									if err != nil {
										return nil, err
									}
									primary := &closeCountingSearchQuerier{closeCountingQuerier: &closeCountingQuerier{Querier: q}}
									queriers = append(queriers, primary.closeCountingQuerier)
									searchers = append(searchers, primary)
									primaries = []storage.Querier{primary}
								}
								secondary := storage.NoopQuerier()
								if !tc.noopSecondary {
									unsupported := &closeCountingQuerier{Querier: errorTestQuerier{}}
									queriers = append(queriers, unsupported)
									secondary = unsupported
									if tc.nested {
										other := &closeCountingQuerier{Querier: errorTestQuerier{}}
										queriers = append(queriers, other)
										secondary = storage.NewMergeQuerier(nil, []storage.Querier{unsupported, other}, storage.ChainedSeriesMerge)
									}
								}
								merged := storage.NewMergeQuerier(primaries, []storage.Querier{secondary}, storage.ChainedSeriesMerge)
								root := &closeCountingSearchQuerier{closeCountingQuerier: &closeCountingQuerier{Querier: merged}}
								queriers = append(queriers, root.closeCountingQuerier)
								searchers = append(searchers, root)
								return root, nil
							}), ChunkQueryable: local}
							params := url.Values{"start": {"0"}, "end": {"120"}, "limit": {strconv.Itoa(limit)}, "batch_size": {"1"}}
							if endpoint.field == "value" {
								params.Set("label", "job")
							} else {
								params.Set("search", searchAll)
							}
							if tc.emptyRange {
								params.Set("start", "-120")
								params.Set("end", "-60")
							} else if tc.empty {
								params.Set("match[]", "absent")
							}
							var req *http.Request
							if method == http.MethodPost {
								req = httptest.NewRequest(method, endpoint.path, strings.NewReader(params.Encode()))
								req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
							} else {
								req = httptest.NewRequest(method, endpoint.path+"?"+params.Encode(), http.NoBody)
							}
							r := route.New()
							api.Register(r)
							rec := httptest.NewRecorder()
							r.ServeHTTP(rec, req.WithContext(t.Context()))
							require.Equal(t, http.StatusOK, rec.Code)
							require.Equal(t, "application/x-ndjson; charset=utf-8", rec.Header().Get("Content-Type"))

							lines := parseNDJSON(t, rec.Body.String())
							require.GreaterOrEqual(t, len(lines), 2)
							var results, warnings []string
							for _, line := range lines[:len(lines)-1] {
								var batch searchBatch[map[string]string]
								require.NoError(t, json.Unmarshal(line, &batch))
								for _, result := range batch.Results {
									results = append(results, result[endpoint.field])
								}
								warnings = append(warnings, batch.Warnings...)
							}
							var trailer searchTrailer
							require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
							require.Equal(t, "success", trailer.Status)
							require.Empty(t, trailer.Warnings)
							expected := endpoint.expected
							if tc.empty {
								expected = nil
							}
							require.Equal(t, !tc.empty && limit < len(expected), trailer.HasMore)
							if limit < len(expected) {
								expected = expected[:limit]
							}
							require.Equal(t, expected, results)
							wantTrailer := map[string]any{"status": "success", "has_more": trailer.HasMore, "returned": len(results)}
							if trailer.HasMore {
								require.NotEmpty(t, trailer.NextCursor)
								wantTrailer["next_cursor"] = trailer.NextCursor
							}
							wantJSON, err := json.Marshal(wantTrailer)
							require.NoError(t, err)
							require.JSONEq(t, string(wantJSON), string(lines[len(lines)-1]))
							if tc.noopSecondary || tc.emptyRange {
								require.Empty(t, warnings)
							} else {
								require.Equal(t, []string{"search is not supported by a secondary storage backend; results may be incomplete"}, warnings)
							}
							for _, q := range queriers {
								require.Equal(t, 1, q.closeCalls)
							}
							for _, q := range searchers {
								require.Len(t, q.sets, 1)
								require.Equal(t, 1, q.sets[0].closeCalls)
							}
						})
					}
				}
			}
		})
	}
}

func TestSearchMetricNames(t *testing.T) {
	api := newSearchTestAPI(t)

	t.Run("default fuzzy algorithm matches subsequences", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search": {"ggcb"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Equal(t, []searchMetricNameResult{{Name: "go_gc_heap_goal_bytes"}}, batch.Results)
	})

	t.Run("basic search", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search": []string{"go_gc"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "application/x-ndjson; charset=utf-8", rec.Header().Get("Content-Type"))

		lines := parseNDJSON(t, rec.Body.String())
		require.GreaterOrEqual(t, len(lines), 2) // At least one batch + trailer.

		// Check trailer.
		var trailer searchTrailer
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
		require.Equal(t, "success", trailer.Status)

		// Check first batch contains results.
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.NotEmpty(t, batch.Results)

		// All results should contain "go_gc".
		for _, r := range batch.Results {
			require.Contains(t, r.Name, "go_gc")
		}
	})

	t.Run("search that matches every name", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{"search": {searchAll}})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		// Should have all 5 distinct metric names.
		require.Len(t, batch.Results, 5)
	})

	t.Run("with limit", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search": []string{searchAll},
			"limit":  []string{"2"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 2)

		var trailer searchTrailer
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
		require.True(t, trailer.HasMore)
	})

	t.Run("with metadata", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			metadata scrape.MetricMetadata
			// Extra metadata is exposed by a second target.
			extra      []scrape.MetricMetadata
			extraFirst bool
			search     string
			matching   []string
			missing    []string
			// Filtered series are loaded but excluded by the search term.
			filtered []string
		}{
			{
				name:     "gauge",
				metadata: scrape.MetricMetadata{MetricFamily: "go_goroutines", Type: model.MetricTypeGauge, Help: "Number of goroutines."},
				matching: []string{"go_goroutines"},
				missing:  []string{"go_goroutines_total", "go_goroutines_count", "go_goroutines_bucket", "go_goroutines_info"},
			},
			{
				name:     "search filter",
				metadata: scrape.MetricMetadata{MetricFamily: "go_goroutines", Type: model.MetricTypeGauge, Help: "Number of goroutines."},
				search:   "go_goroutines",
				matching: []string{"go_goroutines"},
				filtered: []string{"go_threads"},
			},
			{
				name:     "name without underscore",
				metadata: scrape.MetricMetadata{MetricFamily: "up", Type: model.MetricTypeGauge, Help: "Target is up."},
				matching: []string{"up"},
				missing:  []string{"uptime"},
			},
			{
				name:     "OpenMetrics counter",
				metadata: scrape.MetricMetadata{MetricFamily: "process_cpu_seconds", Type: model.MetricTypeCounter, Help: "Total CPU time.", Unit: "seconds"},
				matching: []string{"process_cpu_seconds_total"},
				missing:  []string{"process_cpu_seconds_created", "process_cpu_seconds_sum", "process_cpu_seconds_bucket", "process_cpu_seconds_total_total"},
			},
			{
				name:     "Prometheus counter",
				metadata: scrape.MetricMetadata{MetricFamily: "process_cpu_seconds_total", Type: model.MetricTypeCounter, Help: "Total CPU time.", Unit: "seconds"},
				matching: []string{"process_cpu_seconds_total"},
				missing:  []string{"process_cpu_seconds"},
			},
			{
				// A counter family named with _total is in the Prometheus text
				// style, so its series has the family name, as in
				// isSeriesPartOfFamily in scrape/scrape.go.
				name:     "Prometheus counter with doubled suffix",
				metadata: scrape.MetricMetadata{MetricFamily: "process_cpu_seconds_total", Type: model.MetricTypeCounter, Help: "Total CPU time.", Unit: "seconds"},
				matching: []string{"process_cpu_seconds_total"},
				missing:  []string{"process_cpu_seconds_total_total"},
			},
			{
				name:     "exact metadata for doubled suffix",
				metadata: scrape.MetricMetadata{MetricFamily: "requests_total_total", Type: model.MetricTypeGauge, Help: "Independent gauge."},
				extra:    []scrape.MetricMetadata{{MetricFamily: "requests_total", Type: model.MetricTypeCounter, Help: "Requests."}},
				matching: []string{"requests_total_total"},
			},
			{
				name:     "conflicting types across targets",
				metadata: scrape.MetricMetadata{MetricFamily: "requests", Type: model.MetricTypeCounter, Help: "Requests."},
				extra:    []scrape.MetricMetadata{{MetricFamily: "requests", Type: model.MetricTypeGauge, Help: "In-flight requests."}},
				matching: []string{"requests_total"},
			},
			{
				name:       "conflicting types across targets with incompatible type first",
				metadata:   scrape.MetricMetadata{MetricFamily: "requests", Type: model.MetricTypeCounter, Help: "Requests."},
				extra:      []scrape.MetricMetadata{{MetricFamily: "requests", Type: model.MetricTypeGauge, Help: "In-flight requests."}},
				extraFirst: true,
				matching:   []string{"requests_total"},
			},
			{
				name:     "exact metadata takes precedence",
				metadata: scrape.MetricMetadata{MetricFamily: "http_request_duration_seconds_count", Type: model.MetricTypeGauge, Help: "Independent gauge."},
				extra:    []scrape.MetricMetadata{{MetricFamily: "http_request_duration_seconds", Type: model.MetricTypeHistogram, Help: "Request duration.", Unit: "seconds"}},
				matching: []string{"http_request_duration_seconds_count"},
			},
			{
				name:     "histogram",
				metadata: scrape.MetricMetadata{MetricFamily: "http_request_duration_seconds", Type: model.MetricTypeHistogram, Help: "Request duration.", Unit: "seconds"},
				matching: []string{"http_request_duration_seconds", "http_request_duration_seconds_bucket", "http_request_duration_seconds_sum", "http_request_duration_seconds_count"},
				missing:  []string{"http_request_duration_seconds_created", "http_request_duration_seconds_total", "http_request_duration_seconds_gsum", "http_request_duration_seconds_gcount"},
			},
			{
				name:     "summary",
				metadata: scrape.MetricMetadata{MetricFamily: "go_gc_duration_seconds", Type: model.MetricTypeSummary, Help: "GC duration.", Unit: "seconds"},
				matching: []string{"go_gc_duration_seconds", "go_gc_duration_seconds_sum", "go_gc_duration_seconds_count"},
				missing:  []string{"go_gc_duration_seconds_created", "go_gc_duration_seconds_bucket", "go_gc_duration_seconds_total"},
			},
			{
				// OpenMetrics text uses _gsum and _gcount, the protobuf format
				// uses _sum and _count.
				name:     "gauge histogram",
				metadata: scrape.MetricMetadata{MetricFamily: "queue_size", Type: model.MetricTypeGaugeHistogram, Help: "Queue size."},
				matching: []string{"queue_size", "queue_size_bucket", "queue_size_gsum", "queue_size_gcount", "queue_size_sum", "queue_size_count"},
				missing:  []string{"queue_size_total", "queue_size_created"},
			},
			{
				name:     "info",
				metadata: scrape.MetricMetadata{MetricFamily: "target", Type: model.MetricTypeInfo, Help: "Target information."},
				matching: []string{"target_info"},
				missing:  []string{"target_total", "target_created"},
			},
			{
				name:     "Prometheus info with doubled suffix",
				metadata: scrape.MetricMetadata{MetricFamily: "go_build_info", Type: model.MetricTypeInfo, Help: "Build information."},
				matching: []string{"go_build_info"},
				missing:  []string{"go_build_info_info"},
			},
			{
				name:     "unknown type",
				metadata: scrape.MetricMetadata{MetricFamily: "custom_metric", Type: model.MetricTypeUnknown, Help: "Custom metric."},
				matching: []string{"custom_metric"},
				missing:  []string{"custom_metric_total", "custom_metric_sum", "custom_metric_count", "custom_metric_created"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				api := minimalSearchAPI()
				var input strings.Builder
				input.WriteString("load 1m\n")
				for _, names := range [][]string{tc.matching, tc.missing, tc.filtered} {
					for _, name := range names {
						fmt.Fprintf(&input, "  %s{job=\"test\"} 0+1x100\n", name)
					}
				}
				api.Queryable = promqltest.LoadedStorage(t, input.String())
				tr := newTestTargetRetriever([]*testTargetParams{
					{Identifier: "a", Labels: labels.FromStrings(model.AddressLabel, "a:9090"), Params: url.Values{}, Active: true},
					{Identifier: "b", Labels: labels.FromStrings(model.AddressLabel, "b:9090"), Params: url.Values{}, Active: true},
				})
				require.NoError(t, tr.SetMetadataStoreForTargets("a", &testMetaStore{Metadata: []scrape.MetricMetadata{tc.metadata}}))
				require.NoError(t, tr.SetMetadataStoreForTargets("b", &testMetaStore{Metadata: tc.extra}))
				// Keep both targets in one pool so their traversal order is deterministic.
				targets := []*scrape.Target{tr.activeTargets["a"][0], tr.activeTargets["b"][0]}
				if tc.extraFirst {
					targets[0], targets[1] = targets[1], targets[0]
				}
				tr.activeTargets = map[string][]*scrape.Target{"test": targets}
				api.targetRetriever = tr.toFactory()

				for _, includeMetadata := range []bool{true, false} {
					params := url.Values{
						"include_metadata": []string{strconv.FormatBool(includeMetadata)},
					}
					if tc.search != "" {
						params.Set("search", tc.search)
					} else {
						params.Set("search", searchAll)
					}
					rec := doSearchRequest(t, api, "/search/metric_names", params)
					require.Equal(t, http.StatusOK, rec.Code)

					lines := parseNDJSON(t, rec.Body.String())
					var batch searchBatch[searchMetricNameResult]
					require.NoError(t, json.Unmarshal(lines[0], &batch))
					var want []searchMetricNameResult
					for _, name := range tc.matching {
						result := searchMetricNameResult{Name: name}
						if includeMetadata {
							result.Type = string(tc.metadata.Type)
							result.Help = tc.metadata.Help
							result.Unit = tc.metadata.Unit
						}
						want = append(want, result)
					}
					for _, name := range tc.missing {
						want = append(want, searchMetricNameResult{Name: name})
					}
					require.ElementsMatch(t, want, batch.Results)
				}
			})
		}
	})

	t.Run("with include_score", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":        []string{"go_gc"},
			"include_score": []string{"true"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.NotEmpty(t, batch.Results)
		for _, r := range batch.Results {
			require.NotNil(t, r.Score, "score should be set when include_score=true")
		}
	})

	t.Run("without include_score score is absent", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search": []string{"go_gc"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.NotEmpty(t, batch.Results)
		for _, r := range batch.Results {
			require.Nil(t, r.Score, "score should be absent when include_score is not set")
		}
	})

	t.Run("unknown params are ignored", func(t *testing.T) {
		// include_cardinality is no longer supported; the endpoint should succeed and ignore it.
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":              []string{"up"},
			"include_cardinality": []string{"true"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 1)
		require.Equal(t, "up", batch.Results[0].Name)
	})

	t.Run("sort by alpha ascending", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":  []string{searchAll},
			"sort_by": []string{"alpha"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		for i := 1; i < len(batch.Results); i++ {
			require.LessOrEqual(t, batch.Results[i-1].Name, batch.Results[i].Name)
		}
	})

	t.Run("sort by alpha descending", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":   []string{searchAll},
			"sort_by":  []string{"alpha"},
			"sort_dir": []string{"dsc"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		for i := 1; i < len(batch.Results); i++ {
			require.GreaterOrEqual(t, batch.Results[i-1].Name, batch.Results[i].Name)
		}
	})

	t.Run("sort_by=score without search is rejected", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"sort_by": []string{"score"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("case insensitive search", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":         []string{"GO_GC"},
			"case_sensitive": []string{"false"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.NotEmpty(t, batch.Results)
		for _, r := range batch.Results {
			require.Contains(t, strings.ToLower(r.Name), "go_gc")
		}
	})

	t.Run("fuzzy search", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":    []string{"go_goroutins"},
			"threshold": []string{"80"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		// Should find go_goroutines via fuzzy match.
		found := false
		for _, r := range batch.Results {
			if r.Name == "go_goroutines" {
				found = true
			}
		}
		require.True(t, found, "expected to find go_goroutines via fuzzy match")
	})

	t.Run("invalid sort_by", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":  []string{searchAll},
			"sort_by": []string{"invalid"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("invalid sort_dir", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":   []string{searchAll},
			"sort_dir": []string{"invalid"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("invalid threshold", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":    []string{searchAll},
			"threshold": []string{"200"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("invalid bool params", func(t *testing.T) {
		tests := []string{
			"case_sensitive",
			"include_score",
			"include_metadata",
		}

		for _, param := range tests {
			t.Run(param, func(t *testing.T) {
				rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
					"search": []string{searchAll},
					param:    []string{"maybe"},
				})
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Contains(t, rec.Body.String(), "bad_data")
				require.Contains(t, rec.Body.String(), "invalid "+param)
			})
		}
	})

	t.Run("sort_dir without sort_by", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":   []string{searchAll},
			"sort_dir": []string{"asc"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("unsupported algorithm", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":    []string{searchAll},
			"algorithm": []string{"levenshtein"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	for _, alg := range SearchAlgorithms() {
		t.Run("valid algorithm "+alg, func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
				"search":    []string{"go_gc"},
				"algorithm": []string{alg},
			})
			require.Equal(t, http.StatusOK, rec.Code)
		})
	}

	for _, v := range []string{"0", "-1"} {
		t.Run("batch_size "+v+" is rejected", func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
				"search":     []string{searchAll},
				"batch_size": []string{v},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "must be a positive integer")
		})
		t.Run("limit "+v+" is rejected", func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
				"search": []string{searchAll},
				"limit":  []string{v},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "must be a positive integer")
		})
	}

	for _, v := range []string{"1", "1000", "10001"} {
		t.Run("batch_size "+v+" is accepted", func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
				"search":     []string{"up"},
				"batch_size": []string{v},
				"limit":      []string{"1"},
			})
			require.Equal(t, http.StatusOK, rec.Code)
		})
	}

	t.Run("sort_by cardinality is invalid", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":  []string{"up"},
			"sort_by": []string{"cardinality"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("sort_dir with sort_by=score is invalid", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":   []string{"up"},
			"sort_by":  []string{"score"},
			"sort_dir": []string{"asc"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("batch_size splitting", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":     []string{searchAll},
			"batch_size": []string{"2"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		// With 5 metrics and batch_size=2, should have 3 batch lines (2+2+1) + 1 trailer.
		require.Len(t, lines, 4)

		// First two batches should have 2 results each.
		for i := range 2 {
			var batch searchBatch[searchMetricNameResult]
			require.NoError(t, json.Unmarshal(lines[i], &batch))
			require.Len(t, batch.Results, 2)
		}
		// Third batch should have 1 result (5 total).
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[2], &batch))
		require.Len(t, batch.Results, 1)
	})

	t.Run("end before start is rejected even with unrelated expr", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search": []string{searchAll},
			"start":  []string{"7200"},
			"end":    []string{"3600"},
			"expr":   []string{"up"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "end timestamp must not be before start timestamp")
	})

	t.Run("limit cap rejects excessive limits", func(t *testing.T) {
		capped := newSearchTestAPI(t)
		capped.maxSearchLimit = 50

		rec := doSearchRequest(t, capped, "/search/metric_names", url.Values{
			"search": []string{searchAll},
			"limit":  []string{"5000"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "exceeds the configured maximum")
	})

	t.Run("limit cap below default still serves request", func(t *testing.T) {
		// Operators with a small cap should still be able to serve requests
		// that omit "limit"; the implicit default must shrink to the cap,
		// and the trailer must still report has_more so the client knows
		// the cap truncated the result set.
		capped := newSearchTestAPI(t)
		capped.maxSearchLimit = 3

		rec := doSearchRequest(t, capped, "/search/metric_names", url.Values{"search": {searchAll}})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		require.NotEmpty(t, lines)
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.LessOrEqual(t, len(batch.Results), 3,
			"default limit must be clamped to maxSearchLimit when smaller")

		var trailer searchTrailer
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
		require.Equal(t, "success", trailer.Status)
		require.True(t, trailer.HasMore,
			"has_more must be true when the cap truncated a fixture with more values than the cap")
	})

	t.Run("limit cap allows in-range explicit limit", func(t *testing.T) {
		capped := newSearchTestAPI(t)
		capped.maxSearchLimit = 50

		rec := doSearchRequest(t, capped, "/search/metric_names", url.Values{
			"search": []string{searchAll},
			"limit":  []string{"2"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("limit cap zero disables the cap", func(t *testing.T) {
		// maxSearchLimit defaults to 0 in the test fixture; oversize limits
		// must therefore be accepted.
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search": []string{searchAll},
			"limit":  []string{"100000"},
		})
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("multiple match sets are merged and deduplicated", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
			"search":  []string{searchAll},
			"match[]": []string{"up", `{job="prometheus"}`},
			"sort_by": []string{"alpha"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 5)

		seen := map[string]struct{}{}
		for i, r := range batch.Results {
			_, ok := seen[r.Name]
			require.False(t, ok, "duplicate result %q", r.Name)
			seen[r.Name] = struct{}{}
			if i > 0 {
				require.LessOrEqual(t, batch.Results[i-1].Name, r.Name)
			}
		}
		require.Contains(t, seen, "up")
	})
}

func TestSearchLabelNames(t *testing.T) {
	api := newSearchTestAPI(t)

	t.Run("basic search", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_names", url.Values{
			"search": []string{"inst"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.NotEmpty(t, batch.Results)
		found := false
		for _, r := range batch.Results {
			if r.Name == "instance" {
				found = true
			}
		}
		require.True(t, found)
	})

	t.Run("search that matches every name", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_names", url.Values{"search": {searchAll}})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		// Should have __name__, instance, job at minimum.
		require.GreaterOrEqual(t, len(batch.Results), 3)
	})

	t.Run("search by exact name", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_names", url.Values{
			"search": []string{"job"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 1)
		require.Equal(t, "job", batch.Results[0].Name)
	})

	t.Run("sort by alpha", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_names", url.Values{
			"search":  []string{searchAll},
			"sort_by": []string{"alpha"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		for i := 1; i < len(batch.Results); i++ {
			require.LessOrEqual(t, batch.Results[i-1].Name, batch.Results[i].Name)
		}
	})

	t.Run("invalid sort_by", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_names", url.Values{
			"search":  []string{searchAll},
			"sort_by": []string{"invalid"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})
	for _, v := range []string{"0", "-1"} {
		t.Run("limit "+v+" is rejected", func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/label_names", url.Values{
				"search": []string{searchAll},
				"limit":  []string{v},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "must be a positive integer")
		})
		t.Run("batch_size "+v+" is rejected", func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/label_names", url.Values{
				"search":     []string{searchAll},
				"batch_size": []string{v},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "must be a positive integer")
		})
	}
}

func TestSearchLabelValues(t *testing.T) {
	api := newSearchTestAPI(t)

	t.Run("basic search", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label":  []string{"job"},
			"search": []string{"prom"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelValueResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 1)
		require.Equal(t, "prometheus", batch.Results[0].Value)
	})

	t.Run("missing label parameter", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("all values for label", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label": []string{"job"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelValueResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 2) // "prometheus" and "node".
	})

	t.Run("search exact value", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label":  []string{"job"},
			"search": []string{"prometheus"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelValueResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 1)
		require.Equal(t, "prometheus", batch.Results[0].Value)
	})

	t.Run("sort by alpha descending", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label":    []string{"job"},
			"sort_by":  []string{"alpha"},
			"sort_dir": []string{"dsc"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelValueResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 2)
		require.Equal(t, "prometheus", batch.Results[0].Value)
		require.Equal(t, "node", batch.Results[1].Value)
	})

	t.Run("with limit and has_more", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label": []string{"instance"},
			"limit": []string{"1"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelValueResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 1)

		var trailer searchTrailer
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
		require.True(t, trailer.HasMore)
	})

	t.Run("invalid sort_by", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label":   []string{"job"},
			"sort_by": []string{"cardinality"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("sort_by frequency is invalid", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label":   []string{"job"},
			"sort_by": []string{"frequency"},
		})
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})
	for _, v := range []string{"0", "-1"} {
		t.Run("limit "+v+" is rejected", func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/label_values", url.Values{
				"label": []string{"job"},
				"limit": []string{v},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "must be a positive integer")
		})
		t.Run("batch_size "+v+" is rejected", func(t *testing.T) {
			rec := doSearchRequest(t, api, "/search/label_values", url.Values{
				"label":      []string{"job"},
				"batch_size": []string{v},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "must be a positive integer")
		})
	}

	t.Run("multiple search terms OR logic", func(t *testing.T) {
		rec := doSearchRequest(t, api, "/search/label_values", url.Values{
			"label":  []string{"job"},
			"search": []string{"prometheus OR node"},
		})
		require.Equal(t, http.StatusOK, rec.Code)

		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelValueResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		// Both "prometheus" and "node" should be returned.
		require.Len(t, batch.Results, 2)
	})
}

func TestMatchName(t *testing.T) {
	tests := []struct {
		name          string
		search        string
		threshold     int
		algorithm     string // Default "jarowinkler".
		caseSensitive bool
		wantMatched   bool
		wantScore     float64
	}{
		{
			name: "go_goroutines", search: "go_gor", threshold: 100, caseSensitive: true,
			wantMatched: true, wantScore: 1.0,
		},
		{
			name: "go_goroutines", search: "GO_GOR", threshold: 100, caseSensitive: true,
			wantMatched: false,
		},
		{
			name: "go_goroutines", search: "GO_GOR", threshold: 100, caseSensitive: false,
			wantMatched: true, wantScore: 1.0,
		},
		{
			name: "go_goroutines", search: "xyz_not_found", threshold: 100, caseSensitive: true,
			wantMatched: false,
		},
		{
			name: "go_goroutines", search: "go_goroutins", threshold: 80, caseSensitive: true,
			wantMatched: true,
		},
		{
			name: "go_goroutines", search: "go_goroutins", threshold: 100, caseSensitive: true,
			wantMatched: false, // Fuzzy disabled with threshold=100.
		},
		{
			// Substring but not prefix gets a position-based score < 1.0.
			// idx=3, maxIdx=13-9=4 -> 1.0 - 0.9*3/4 = 0.325.
			name: "go_goroutines", search: "goroutine", threshold: 100, caseSensitive: true,
			wantMatched: true, wantScore: 0.325,
		},
		{
			name: "go_goroutines", search: "go_gor", algorithm: "substring_left", caseSensitive: true,
			wantMatched: true, wantScore: 1.0,
		},
		{
			// The same position score as jarowinkler, at any threshold.
			name: "go_goroutines", search: "goroutine", threshold: 100, algorithm: "substring_left", caseSensitive: true,
			wantMatched: true, wantScore: 0.325,
		},
		{
			// jarowinkler accepts this at threshold 80, but substring_left has no fuzzy match.
			name: "go_goroutines", search: "go_goroutins", threshold: 80, algorithm: "substring_left", caseSensitive: true,
			wantMatched: false,
		},
		{
			name: "go_goroutines", search: "GO_GOR", algorithm: "substring_left", caseSensitive: false,
			wantMatched: true, wantScore: 1.0,
		},
		{
			name: "go_goroutines", search: "goroutine", algorithm: "substring", caseSensitive: true,
			wantMatched: true, wantScore: 1.0,
		},
		{
			name: "go_goroutines", search: "go_goroutins", threshold: 80, algorithm: "substring", caseSensitive: true,
			wantMatched: false,
		},
		{
			// A subsequence of the name that is not a substring.
			name: "go_goroutines", search: "gortns", algorithm: "substring", caseSensitive: true,
			wantMatched: false,
		},
		{
			name: "go_goroutines", search: "GOROUTINE", algorithm: "substring", caseSensitive: true,
			wantMatched: false,
		},
		{
			name: "go_goroutines", search: "GOROUTINE", algorithm: "substring", caseSensitive: false,
			wantMatched: true, wantScore: 1.0,
		},
	}

	for _, tt := range tests {
		algorithm := tt.algorithm
		if algorithm == "" {
			algorithm = "jarowinkler"
		}
		t.Run(algorithm+"_"+tt.name+"_"+tt.search, func(t *testing.T) {
			expr, err := searchexpr.Parse(tt.search)
			require.NoError(t, err)
			filter, err := buildSearchFilter(expr, tt.threshold, algorithm, tt.caseSensitive)
			require.NoError(t, err)
			matched, score := filter.Accept(tt.name)

			require.Equal(t, tt.wantMatched, matched)
			if tt.wantMatched && tt.wantScore > 0 {
				require.InDelta(t, tt.wantScore, score, 0.01)
			}
		})
	}
}

// countingTargetRetriever wraps a TargetRetriever and counts TargetsActive
// invocations, used to assert that buildMetricMetadataMap is called once per
// search request rather than once per result.
type countingTargetRetriever struct {
	inner            TargetRetriever
	targetsActiveCnt int
}

func (c *countingTargetRetriever) ScrapePoolConfig(pool string) (*config.ScrapeConfig, error) {
	return c.inner.ScrapePoolConfig(pool)
}

func (c *countingTargetRetriever) TargetsActive() map[string][]*scrape.Target {
	c.targetsActiveCnt++
	return c.inner.TargetsActive()
}

func (c *countingTargetRetriever) TargetsDropped() map[string][]*scrape.Target {
	return c.inner.TargetsDropped()
}

func (c *countingTargetRetriever) TargetsDroppedCounts() map[string]int {
	return c.inner.TargetsDroppedCounts()
}

func TestSearchMetricNamesMetadataMapBuiltOnce(t *testing.T) {
	api := newSearchTestAPI(t)
	counting := &countingTargetRetriever{inner: api.targetRetriever(t.Context())}
	api.targetRetriever = func(context.Context) TargetRetriever { return counting }

	rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
		"search":           []string{searchAll},
		"include_metadata": []string{"true"},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	lines := parseNDJSON(t, rec.Body.String())
	var batch searchBatch[searchMetricNameResult]
	require.NoError(t, json.Unmarshal(lines[0], &batch))
	require.GreaterOrEqual(t, len(batch.Results), 5)

	require.Equal(t, 1, counting.targetsActiveCnt,
		"buildMetricMetadataMap must call TargetsActive exactly once per request")
}

func TestSearchMetricNamesMetadataMapCachedAcrossRequests(t *testing.T) {
	// The TTL cache must serve the second request without re-locking the
	// scrape manager. A regression that drops the cache check would make
	// every keystroke in an autocomplete UI walk every active target.
	api := newSearchTestAPI(t)
	counting := &countingTargetRetriever{inner: api.targetRetriever(t.Context())}
	api.targetRetriever = func(context.Context) TargetRetriever { return counting }

	rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
		"search":           []string{searchAll},
		"include_metadata": []string{"true"},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, counting.targetsActiveCnt,
		"first request must build the metadata map exactly once")

	rec = doSearchRequest(t, api, "/search/metric_names", url.Values{
		"search":           []string{searchAll},
		"include_metadata": []string{"true"},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, counting.targetsActiveCnt,
		"second request within TTL must hit the cache; targetsActiveCnt must not grow")
}

func TestSearchMetricNamesMetadataMapNotBuiltWhenEmpty(t *testing.T) {
	// With no matching results, the lazy metadata builder must not run at
	// all so that the request avoids the scrape-manager lock entirely.
	api := newSearchTestAPI(t)
	counting := &countingTargetRetriever{inner: api.targetRetriever(t.Context())}
	api.targetRetriever = func(context.Context) TargetRetriever { return counting }

	rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
		"include_metadata": []string{"true"},
		"search":           []string{"this_metric_definitely_does_not_exist_xyz"},
	})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 0, counting.targetsActiveCnt,
		"buildMetricMetadataMap must not be called when no results are emitted")
}

// sequentialSearchQuerier returns a different SearchResultSet for each
// successive call to SearchLabelNames or SearchLabelValues. It is used to test
// the multi-matcher-set merge behaviour where one set fails and the others
// must still surface their results.
type sequentialSearchQuerier struct {
	errorTestQuerier
	calls           []sequentialResp
	labelNameCount  int
	labelValueCount int
}

type sequentialResp struct {
	results []storage.SearchResult
	err     error
}

func (q *sequentialSearchQuerier) nextResp(idx int) sequentialResp {
	if idx >= len(q.calls) {
		return sequentialResp{}
	}
	return q.calls[idx]
}

func (q *sequentialSearchQuerier) SearchLabelNames(context.Context, *storage.SearchHints, ...*labels.Matcher) storage.SearchResultSet {
	r := q.nextResp(q.labelNameCount)
	q.labelNameCount++
	if r.err != nil {
		return storage.ErrSearchResultSet(r.err)
	}
	return storage.NewSearchResultSetFromSlice(r.results, nil)
}

func (q *sequentialSearchQuerier) SearchLabelValues(context.Context, string, *storage.SearchHints, ...*labels.Matcher) storage.SearchResultSet {
	r := q.nextResp(q.labelValueCount)
	q.labelValueCount++
	if r.err != nil {
		return storage.ErrSearchResultSet(r.err)
	}
	return storage.NewSearchResultSetFromSlice(r.results, nil)
}

func TestSearchEndpointsPartialMatcherSetError(t *testing.T) {
	// Two match[] sets: the first yields three values, the second errors.
	// The merge should emit the surviving set's values and the streamer
	// then writes a mid-stream error line.
	q := &sequentialSearchQuerier{
		calls: []sequentialResp{
			{results: []storage.SearchResult{
				{Value: "alpha", Score: 1.0},
				{Value: "beta", Score: 1.0},
				{Value: "gamma", Score: 1.0},
			}},
			{err: errors.New("simulated set failure")},
		},
	}
	queryable := errorTestQueryable{q: q}

	api := minimalSearchAPI()
	api.Queryable = queryable

	rec := doSearchRequest(t, api, "/search/metric_names", url.Values{
		"search":     []string{searchAll},
		"match[]":    []string{"up", `{job="prometheus"}`},
		"batch_size": []string{"2"},
	})
	require.Equal(t, http.StatusOK, rec.Code)

	lines := parseNDJSON(t, rec.Body.String())
	require.NotEmpty(t, lines)

	// Concatenate batch values across all batch lines.
	var values []string
	var lastIsError bool
	for i, line := range lines {
		var trailer searchTrailer
		if err := json.Unmarshal(line, &trailer); err == nil && trailer.Status != "" {
			if i == len(lines)-1 && trailer.Status == "error" {
				lastIsError = true
				continue
			}
		}
		var batch searchBatch[searchMetricNameResult]
		if err := json.Unmarshal(line, &batch); err == nil && batch.Results != nil {
			for _, r := range batch.Results {
				values = append(values, r.Name)
			}
		}
	}
	require.Equal(t, []string{"alpha", "beta", "gamma"}, values, "values from the surviving match[] set must reach the client")
	require.True(t, lastIsError, "stream must terminate with an NDJSON error line, not a success trailer")
}

func TestSearchEndpointsCtxCancelled(t *testing.T) {
	// Use a controlled fake searcher so the test does not depend on the
	// shape of any storage fixture. With three explicit results and
	// batch_size=1, firstBatch is non-empty and the streaming loop must
	// observe the pre-cancelled context on its first iteration, returning
	// before it pulls more results or writes a success trailer.
	rs := &hookedSearchResultSet{SearchResultSet: storage.NewSearchResultSetFromSlice([]storage.SearchResult{
		{Value: "alpha", Score: 1.0},
		{Value: "beta", Score: 1.0},
		{Value: "gamma", Score: 1.0},
	}, nil)}

	api := minimalSearchAPI()
	api.Queryable = errorTestQueryable{q: fixedSearchQuerier{rs: rs}}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	rec := doSearchRequestCtx(ctx, t, api, "/search/metric_names", url.Values{
		"search":     []string{searchAll},
		"batch_size": []string{"1"},
	})

	require.Equal(t, http.StatusOK, rec.Code)
	lines := parseNDJSON(t, rec.Body.String())

	// The streaming loop only checks ctx.Done() AFTER writing the first
	// batch, so a successful run always emits at least one line before
	// returning. An empty body would otherwise let a regression slip
	// through this test silently.
	require.NotEmpty(t, lines, "expected at least the first batch line to be written before ctx-cancel takes effect")
	// An abandoned request must not keep iterating storage past the first batch.
	require.Equal(t, 1, rs.calls, "expected no Next call after the first batch")

	// No line should decode as a success trailer. This is robust to a
	// truncated body, an empty firstBatch path, or an earlier exit before
	// any batch is written.
	for i, line := range lines {
		var trailer searchTrailer
		if err := json.Unmarshal(line, &trailer); err == nil {
			require.NotEqual(t, "success", trailer.Status,
				"line %d is a success trailer but ctx was cancelled before iteration began: %s", i, line)
		}
	}
}

// fixedSearchQuerier returns a caller-provided SearchResultSet for both label
// search methods. It's used to construct controlled failure modes in tests.
type fixedSearchQuerier struct {
	errorTestQuerier
	rs storage.SearchResultSet
}

func (q fixedSearchQuerier) SearchLabelNames(context.Context, *storage.SearchHints, ...*labels.Matcher) storage.SearchResultSet {
	return q.rs
}

func (q fixedSearchQuerier) SearchLabelValues(context.Context, string, *storage.SearchHints, ...*labels.Matcher) storage.SearchResultSet {
	return q.rs
}

// hookedSearchResultSet counts Next calls and runs onNext, if set, before each
// one, so tests can observe how far streaming pulls or act at a given call.
type hookedSearchResultSet struct {
	storage.SearchResultSet
	calls  int
	onNext func(call int)
}

func (s *hookedSearchResultSet) Next() bool {
	s.calls++
	if s.onNext != nil {
		s.onNext(s.calls)
	}
	return s.SearchResultSet.Next()
}

// TestAPI_SearchMetricNames_StreamErrors checks storage errors and request
// deadlines before streaming and after partial results.
func TestAPI_SearchMetricNames_StreamErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		resultSet storage.SearchResultSet
		// expireOnNext, when positive, lets the request deadline pass during that Next call.
		expireOnNext      int
		expectedNames     []string
		expectedCode      int
		expectedErrorType string
		expectedError     string
	}{
		{
			name: "execution error after partial results",
			resultSet: storage.NewSearchResultSetFromSliceAndError(
				[]storage.SearchResult{{Value: "alpha", Score: 1.0}, {Value: "beta", Score: 1.0}},
				nil,
				errors.New("tail failure"),
			),
			expectedNames:     []string{"alpha", "beta"},
			expectedCode:      http.StatusOK,
			expectedErrorType: errorExec.str,
			expectedError:     "tail failure",
		},
		{
			name:              "deadline error before streaming",
			resultSet:         storage.ErrSearchResultSet(context.DeadlineExceeded),
			expectedCode:      http.StatusServiceUnavailable,
			expectedErrorType: errorTimeout.str,
			expectedError:     context.DeadlineExceeded.Error(),
		},
		{
			name: "deadline error after partial results",
			resultSet: storage.NewSearchResultSetFromSliceAndError(
				[]storage.SearchResult{{Value: "alpha", Score: 1.0}},
				nil,
				context.DeadlineExceeded,
			),
			expectedNames:     []string{"alpha"},
			expectedCode:      http.StatusOK,
			expectedErrorType: errorTimeout.str,
			expectedError:     context.DeadlineExceeded.Error(),
		},
		{
			// Composites turn secondary errors, deadlines included, into
			// warnings, so a nil Err does not prove the results are complete.
			// Unlike a finished ApplySearchHints scan, results pulled after
			// the deadline are therefore rejected.
			name: "deadline during first batch",
			resultSet: storage.NewSearchResultSetFromSlice(
				[]storage.SearchResult{{Value: "alpha", Score: 1.0}, {Value: "beta", Score: 1.0}},
				nil,
			),
			expireOnNext:      2,
			expectedCode:      http.StatusServiceUnavailable,
			expectedErrorType: errorTimeout.str,
			expectedError:     context.DeadlineExceeded.Error(),
		},
		{
			name: "deadline after first batch",
			resultSet: storage.NewSearchResultSetFromSlice(
				[]storage.SearchResult{
					{Value: "alpha", Score: 1.0},
					{Value: "beta", Score: 1.0},
					{Value: "gamma", Score: 1.0},
					{Value: "delta", Score: 1.0},
					{Value: "epsilon", Score: 1.0},
					{Value: "zeta", Score: 1.0},
				},
				nil,
			),
			expireOnNext:      6,
			expectedNames:     []string{"alpha", "beta", "gamma", "delta", "epsilon"},
			expectedCode:      http.StatusOK,
			expectedErrorType: errorTimeout.str,
			expectedError:     context.DeadlineExceeded.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The bubble's fake clock lets a Next call sleep past the request
			// deadline deterministically.
			synctest.Test(t, func(t *testing.T) {
				// A custom cause must not hide the deadline from the stream.
				ctx, cancel := context.WithTimeoutCause(t.Context(), time.Minute, errors.New("search deadline"))
				defer cancel()
				rs := tc.resultSet
				if tc.expireOnNext > 0 {
					rs = &hookedSearchResultSet{SearchResultSet: rs, onNext: func(call int) {
						if call == tc.expireOnNext {
							time.Sleep(2 * time.Minute)
						}
					}}
				}
				api := minimalSearchAPI()
				api.Queryable = errorTestQueryable{q: fixedSearchQuerier{rs: rs}}

				// With a batch size of five, storage errors surface while the first
				// batch is assembled, and a sixth result is pulled for the second.
				rec := doSearchRequestCtx(ctx, t, api, "/search/metric_names", url.Values{"search": {searchAll}, "batch_size": {"5"}})
				require.Equal(t, tc.expectedCode, rec.Code)

				if tc.expectedCode != http.StatusOK {
					require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
					var response Response
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
					require.Equal(t, statusError, response.Status)
					require.Equal(t, tc.expectedErrorType, response.ErrorType)
					require.Equal(t, tc.expectedError, response.Error)
					return
				}

				require.Equal(t, "application/x-ndjson; charset=utf-8", rec.Header().Get("Content-Type"))
				lines := parseNDJSON(t, rec.Body.String())
				require.Len(t, lines, 2, "expected a batch line followed by an error line")

				var firstBatch searchBatch[searchMetricNameResult]
				require.NoError(t, json.Unmarshal(lines[0], &firstBatch))
				names := make([]string, 0, len(firstBatch.Results))
				for _, result := range firstBatch.Results {
					names = append(names, result.Name)
				}
				require.Equal(t, tc.expectedNames, names)

				var terminal searchErrorResponse
				require.NoError(t, json.Unmarshal(lines[1], &terminal))
				require.Equal(t, "error", terminal.Status)
				require.Equal(t, tc.expectedErrorType, terminal.ErrorType)
				require.Equal(t, tc.expectedError, terminal.Error)
			})
		})
	}
}

// TestStreamSearchResultsWarningsSorted verifies that warnings emitted in the
// first NDJSON batch are sorted (so the on-wire order is deterministic) and
// that the trailer's order-independent dedup correctly omits them when the
// warning set is unchanged at iteration end.
func TestStreamSearchResultsWarningsSorted(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rangeWarning  error
		unknownParams error
		want          []string
	}{
		{name: "storage warnings only", want: []string{"a-warn", "b-warn", "c-warn"}},
		{name: "with range warning", rangeWarning: errors.New("b-range-warn"), want: []string{"a-warn", "b-range-warn", "b-warn", "c-warn"}},
		{name: "with unknown parameters warning", unknownParams: errors.New("b-unknown-warn"), want: []string{"a-warn", "b-unknown-warn", "b-warn", "c-warn"}},
		{name: "with range and unknown parameters warnings", rangeWarning: errors.New("d-range-warn"), unknownParams: errors.New("0-unknown-warn"), want: []string{"0-unknown-warn", "a-warn", "b-warn", "c-warn", "d-range-warn"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warns annotations.Annotations
			// Add in non-alphabetical order to stress the map-iteration behaviour.
			warns.Add(errors.New("c-warn"))
			warns.Add(errors.New("a-warn"))
			warns.Add(errors.New("b-warn"))

			results := []storage.SearchResult{
				{Value: "alpha", Score: 1.0},
				{Value: "beta", Score: 0.9},
			}
			rs := storage.NewSearchResultSetFromSlice(results, warns)

			api := newSearchTestAPI(t)
			rec := httptest.NewRecorder()
			// httptest.NewRecorder implements http.Flusher; streamSearchResults
			// requires that.
			sp := searchParams{limit: 100, batchSize: 100, rangeWarning: tc.rangeWarning, unknownParams: tc.unknownParams}

			streamSearchResults(t.Context(), api, rec, rs, sp, &searchCursor{}, func(sr storage.SearchResult) string {
				return sr.Value
			})

			lines := parseNDJSON(t, rec.Body.String())
			require.GreaterOrEqual(t, len(lines), 2, "expected at least a batch and a trailer line")

			var batch searchBatch[string]
			require.NoError(t, json.Unmarshal(lines[0], &batch))
			require.Equal(t, tc.want, batch.Warnings,
				"first batch must carry warnings in sorted order so the on-wire format is deterministic")

			var trailer searchTrailer
			require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
			require.Equal(t, "success", trailer.Status)
			require.Empty(t, trailer.Warnings,
				"trailer must not re-emit warnings already carried by the first batch")
		})
	}
}

// warningsOnExhaustResultSet is a SearchResultSet that returns base warnings
// throughout iteration and additionally surfaces extra warnings once Next
// has returned false. It models a merge tree where a secondary querier's
// error becomes a warning only at exhaustion.
type warningsOnExhaustResultSet struct {
	inner    storage.SearchResultSet
	extra    annotations.Annotations
	finished bool
}

func (s *warningsOnExhaustResultSet) Next() bool {
	ok := s.inner.Next()
	if !ok {
		s.finished = true
	}
	return ok
}

func (s *warningsOnExhaustResultSet) At() storage.SearchResult { return s.inner.At() }
func (s *warningsOnExhaustResultSet) Err() error               { return s.inner.Err() }
func (s *warningsOnExhaustResultSet) Close() error             { return s.inner.Close() }

func (s *warningsOnExhaustResultSet) Warnings() annotations.Annotations {
	base := s.inner.Warnings()
	if !s.finished {
		return base
	}
	// Return a fresh map so the inner's warnings are not mutated.
	merged := annotations.Annotations{}
	merged.Merge(base)
	merged.Merge(s.extra)
	return merged
}

// TestStreamSearchResultsWarningsTrailerDiff covers the "warnings changed
// after iteration" path: warnings present at the first-batch snapshot must
// not duplicate, and warnings surfacing only at exhaustion must reach the
// trailer.
func TestStreamSearchResultsWarningsTrailerDiff(t *testing.T) {
	var base annotations.Annotations
	base.Add(errors.New("base-warn"))
	var extra annotations.Annotations
	extra.Add(errors.New("late-warn"))

	results := []storage.SearchResult{
		{Value: "alpha"},
		{Value: "beta"},
		{Value: "gamma"},
	}
	rs := &warningsOnExhaustResultSet{
		inner: storage.NewSearchResultSetFromSlice(results, base),
		extra: extra,
	}

	api := newSearchTestAPI(t)
	rec := httptest.NewRecorder()
	// batch_size=1 forces iteration past the first batch so the first-batch
	// warnings snapshot is taken before the inner is exhausted.
	sp := searchParams{limit: 100, batchSize: 1}

	streamSearchResults(t.Context(), api, rec, rs, sp, &searchCursor{}, func(sr storage.SearchResult) string {
		return sr.Value
	})

	lines := parseNDJSON(t, rec.Body.String())
	// batch_size=1 with 3 results emits three batch lines, then the trailer.
	require.Len(t, lines, 4, "expected three batch lines plus a trailer")

	var firstBatch searchBatch[string]
	require.NoError(t, json.Unmarshal(lines[0], &firstBatch))
	require.Equal(t, []string{"base-warn"}, firstBatch.Warnings,
		"first batch must see only the warnings present before iteration exhausts")

	var trailer searchTrailer
	require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
	require.Equal(t, "success", trailer.Status)
	require.Equal(t, []string{"base-warn", "late-warn"}, trailer.Warnings,
		"trailer must surface warnings that appeared only after iteration exhausted")
}

func TestSearch(t *testing.T) {
	api := minimalSearchAPI()
	// Go_Threads is the only mixed-case value, so it shows whether values are case folded.
	api.Queryable = promqltest.LoadedStorage(t, `
		load 1m
			go_gc_duration_seconds{instance="localhost:9090", job="prometheus"} 0+1x100
			go_gc_heap_goal_bytes{instance="localhost:9090", job="prometheus"} 0+1x100
			go_goroutines{instance="localhost:9090", job="prometheus"} 0+1x100
			up{instance="localhost:9090", job="prometheus"} 1+0x100
			up{instance="localhost:9091", job="node"} 1+0x100
			process_cpu_seconds_total{instance="localhost:9090", job="prometheus"} 0+1x100
			Go_Threads{job="test"} 0+1x100
	`)
	r := route.New()
	api.Register(r)
	type result struct {
		Name, Value string
		Score       *float64
	}
	search := func(t *testing.T, method, path string, params url.Values) *httptest.ResponseRecorder {
		var req *http.Request
		if method == http.MethodPost {
			req = httptest.NewRequest(method, path, strings.NewReader(params.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			req = httptest.NewRequest(method, path+"?"+params.Encode(), http.NoBody)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req.WithContext(t.Context()))
		return rec
	}
	results := func(t *testing.T, rec *httptest.ResponseRecorder) []result {
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		lines := parseNDJSON(t, rec.Body.String())
		var trailer searchTrailer
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
		require.Equal(t, "success", trailer.Status)
		require.Empty(t, trailer.Warnings)
		got := []result{}
		for _, line := range lines[:len(lines)-1] {
			var batch searchBatch[result]
			require.NoError(t, json.Unmarshal(line, &batch))
			got = append(got, batch.Results...)
		}
		return got
	}
	goMetrics := []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes", "go_goroutines"}

	for _, tc := range []struct {
		name   string
		path   string
		params url.Values
		want   []string
		// ordered makes the order of want significant.
		ordered bool
		// wantScores is checked when it is set. It needs include_score.
		wantScores []float64
		// wantErr is a substring of the 400 error. want is ignored when it is set.
		wantErr string
		// wantWarnings are the warnings of the first batch.
		wantWarnings []string
	}{
		{
			name:   "AND",
			path:   "/search/metric_names",
			params: url.Values{"search": {"go AND gc"}, "algorithm": {"jarowinkler"}},
			want:   []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes"},
		},
		{
			name:   "OR",
			path:   "/search/metric_names",
			params: url.Values{"search": {"up OR goroutines"}, "algorithm": {"jarowinkler"}},
			want:   []string{"go_goroutines", "up"},
		},
		{
			name:   "AND NOT",
			path:   "/search/metric_names",
			params: url.Values{"search": {"go AND NOT gc"}, "algorithm": {"jarowinkler"}},
			want:   []string{"go_goroutines"},
		},
		{
			name:   "grouped OR AND NOT",
			path:   "/search/metric_names",
			params: url.Values{"search": {"(gc OR cpu) AND NOT heap"}, "algorithm": {"jarowinkler"}},
			want:   []string{"go_gc_duration_seconds", "process_cpu_seconds_total"},
		},
		{
			name:   "double NOT is positive",
			path:   "/search/metric_names",
			params: url.Values{"search": {"NOT NOT goroutines"}, "algorithm": {"jarowinkler"}},
			want:   []string{"go_goroutines"},
		},
		{
			name:   "case insensitive",
			path:   "/search/metric_names",
			params: url.Values{"search": {"GO AND NOT GC"}, "algorithm": {"jarowinkler"}, "case_sensitive": {"false"}},
			want:   []string{"go_goroutines", "Go_Threads"},
		},
		{
			name:   "case insensitive negated term",
			path:   "/search/metric_names",
			params: url.Values{"search": {"go AND NOT THREADS"}, "algorithm": {"jarowinkler"}, "case_sensitive": {"false"}},
			want:   goMetrics,
		},
		{
			name:   "case sensitive positive term",
			path:   "/search/metric_names",
			params: url.Values{"search": {"GO"}, "algorithm": {"jarowinkler"}},
			want:   []string{},
		},
		{
			name:   "case sensitive negated term",
			path:   "/search/metric_names",
			params: url.Values{"search": {"go AND NOT GC"}, "algorithm": {"jarowinkler"}},
			want:   goMetrics,
		},
		{
			// "grtn" is a subsequence of go_goroutines and go_gc_duration_seconds but a substring of neither.
			name:   "positive term is fuzzy",
			path:   "/search/metric_names",
			params: url.Values{"search": {"grtn AND NOT gc"}},
			want:   []string{"go_goroutines"},
		},
		{
			// "gs" is a subsequence of every go_ metric but a substring of none.
			name:   "negated term is not fuzzy",
			path:   "/search/metric_names",
			params: url.Values{"search": {"go AND NOT gs"}},
			want:   goMetrics,
		},
		{
			name:   "label_values",
			path:   "/search/label_values",
			params: url.Values{"label": {"job"}, "search": {"NOT prom AND o"}, "algorithm": {"jarowinkler"}},
			want:   []string{"node"},
		},
		{
			name:   "label_names",
			path:   "/search/label_names",
			params: url.Values{"search": {"NOT job AND n"}, "algorithm": {"jarowinkler"}},
			want:   []string{"__name__", "instance"},
		},
		{
			// Substring scores are 1 - 0.9*position/(len(value)-len(term)).
			// go_gc_duration_seconds scores the mean of "go" at 0 and "duration" at 6 of 14.
			// go_goroutines scores "goroutines" at 3 of 3.
			name:       "sort_by score orders by mean term score",
			path:       "/search/metric_names",
			params:     url.Values{"search": {"(go AND duration) OR goroutines"}, "algorithm": {"jarowinkler"}, "sort_by": {"score"}, "include_score": {"true"}},
			want:       []string{"go_gc_duration_seconds", "go_goroutines"},
			ordered:    true,
			wantScores: []float64{(1 + (1 - 0.9*6.0/14.0)) / 2, 1 - 0.9*3.0/3.0},
		},
		{
			// substring_left ignores threshold, so the scores match the row above.
			name:       "substring_left scores by position",
			path:       "/search/metric_names",
			params:     url.Values{"search": {"(go AND duration) OR goroutines"}, "algorithm": {"substring_left"}, "threshold": {"100"}, "sort_by": {"score"}, "include_score": {"true"}},
			want:       []string{"go_gc_duration_seconds", "go_goroutines"},
			ordered:    true,
			wantScores: []float64{(1 + (1 - 0.9*6.0/14.0)) / 2, 1 - 0.9*3.0/3.0},
		},
		{
			name:       "substring scores every match 1",
			path:       "/search/metric_names",
			params:     url.Values{"search": {"(go AND duration) OR goroutines"}, "algorithm": {"substring"}, "sort_by": {"score"}, "include_score": {"true"}},
			want:       []string{"go_gc_duration_seconds", "go_goroutines"},
			wantScores: []float64{1, 1},
		},
		{
			// "grtn" is a subsequence of go_goroutines but not a substring.
			name:   "substring positive term is not fuzzy",
			path:   "/search/metric_names",
			params: url.Values{"search": {"grtn AND NOT gc"}, "algorithm": {"substring"}},
			want:   []string{},
		},
		{
			name:    "metric_names requires search",
			path:    "/search/metric_names",
			params:  url.Values{},
			wantErr: `missing required parameter "search"`,
		},
		{
			name:    "label_names requires search",
			path:    "/search/label_names",
			params:  url.Values{},
			wantErr: `missing required parameter "search"`,
		},
		{
			name:    "empty search is missing",
			path:    "/search/metric_names",
			params:  url.Values{"search": {""}},
			wantErr: `missing required parameter "search"`,
		},
		{
			name:   "label_values does not require search",
			path:   "/search/label_values",
			params: url.Values{"label": {"job"}},
			want:   []string{"node", "prometheus", "test"},
		},
		{
			name:         "old parameter names are ignored",
			path:         "/search/metric_names",
			params:       url.Values{"search": {"goroutines"}, "algorithm": {"jarowinkler"}, "search[]": {"up"}, "search_expr": {"process"}, "fuzz_alg": {"levenshtein"}, "fuzz_threshold": {"200"}},
			want:         []string{"go_goroutines"},
			wantWarnings: []string{`ignored unknown parameters: "fuzz_alg", "fuzz_threshold", "search[]", "search_expr"`},
		},
		{
			name:         "unknown parameters with no results",
			path:         "/search/label_names",
			params:       url.Values{"search": {"absent"}, "requestId": {"Q100"}},
			want:         []string{},
			wantWarnings: []string{`ignored unknown parameters: "requestId"`},
		},
		{
			name:    "error names the unknown parameters",
			path:    "/search/metric_names",
			params:  url.Values{"search[]": {"up"}, `x"y`: {"1"}},
			wantErr: `missing required parameter "search"; ignored unknown parameters: "search[]", "x\"y"`,
		},
		{
			name:   "repeated search uses the first value",
			path:   "/search/metric_names",
			params: url.Values{"search": {"goroutines", "up"}, "algorithm": {"jarowinkler"}},
			want:   []string{"go_goroutines"},
		},
		{
			// No value contains go_goroutins, so only the fuzzy matcher accepts values.
			name:   "threshold adds fuzzy matches",
			path:   "/search/metric_names",
			params: url.Values{"search": {"go_goroutins"}, "algorithm": {"jarowinkler"}, "threshold": {"80"}},
			want:   []string{"go_gc_duration_seconds", "go_goroutines"},
		},
		{
			name:   "higher threshold rejects weaker fuzzy matches",
			path:   "/search/metric_names",
			params: url.Values{"search": {"go_goroutins"}, "algorithm": {"jarowinkler"}, "threshold": {"90"}},
			want:   []string{"go_goroutines"},
		},
		{
			name:    "parse error",
			path:    "/search/metric_names",
			params:  url.Values{"search": {"go AND"}},
			wantErr: "invalid search: search expression: ",
		},
		{
			name:    "spaces only",
			path:    "/search/metric_names",
			params:  url.Values{"search": {"   "}},
			wantErr: "invalid search: search expression: expected term or (",
		},
		{
			name:    "compile error",
			path:    "/search/metric_names",
			params:  url.Values{"search": {"NOT go"}},
			wantErr: "invalid search: search expression: every accepting path must require a positive term",
		},
		{
			name:    "sort_by score without search",
			path:    "/search/metric_names",
			params:  url.Values{"sort_by": {"score"}},
			wantErr: "sort_by=score requires search to be set",
		},
		{
			name:    "sort_by score with empty search",
			path:    "/search/metric_names",
			params:  url.Values{"sort_by": {"score"}, "search": {""}},
			wantErr: "sort_by=score requires search to be set",
		},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(method+" "+tc.name, func(t *testing.T) {
				rec := search(t, method, tc.path, tc.params)
				if tc.wantErr != "" {
					require.Equal(t, http.StatusBadRequest, rec.Code)
					var response Response
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
					require.Equal(t, errorBadData.str, response.ErrorType)
					require.Contains(t, response.Error, tc.wantErr)
					return
				}
				got := results(t, rec)
				var first searchBatch[result]
				require.NoError(t, json.Unmarshal(parseNDJSON(t, rec.Body.String())[0], &first))
				require.Equal(t, tc.wantWarnings, first.Warnings)
				values := make([]string, 0, len(got))
				for _, r := range got {
					values = append(values, r.Name+r.Value)
				}
				if tc.ordered {
					require.Equal(t, tc.want, values)
				} else {
					require.ElementsMatch(t, tc.want, values)
				}
				if tc.wantScores != nil {
					require.Len(t, got, len(tc.wantScores))
					for i, r := range got {
						require.NotNil(t, r.Score, values[i])
						require.InDelta(t, tc.wantScores[i], *r.Score, 1e-9, values[i])
					}
				}
			})
		}
	}

	// The API documentation states this equivalence.
	t.Run("substring_left matches jarowinkler with threshold 0", func(t *testing.T) {
		for _, expr := range []string{"go", "gorutines", "GO_Thr", "go AND NOT gc", "(go AND duration) OR goroutines"} {
			for _, caseSensitive := range []string{"true", "false"} {
				t.Run(expr+" case_sensitive="+caseSensitive, func(t *testing.T) {
					params := url.Values{"search": {expr}, "case_sensitive": {caseSensitive}, "sort_by": {"score"}, "include_score": {"true"}}
					params.Set("algorithm", "substring_left")
					want := results(t, search(t, http.MethodGet, "/search/metric_names", params))
					params.Set("algorithm", "jarowinkler")
					params.Set("threshold", "0")
					require.Equal(t, want, results(t, search(t, http.MethodGet, "/search/metric_names", params)))
				})
			}
		}
	})
}

func TestSearchBatchSize(t *testing.T) {
	t.Run("oversized batch on all generic endpoints", func(t *testing.T) {
		api := newSearchTestAPI(t)
		for _, path := range []string{"/search/metric_names", "/search/label_names", "/search/label_values"} {
			t.Run(strings.TrimPrefix(path, "/search/"), func(t *testing.T) {
				params := url.Values{
					"batch_size": {strconv.Itoa(math.MaxInt)},
					"limit":      {"1"},
				}
				if path == "/search/label_values" {
					params.Set("label", "job")
				} else {
					params.Set("search", searchAll)
				}
				rec := doSearchRequest(t, api, path, params)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				lines := parseNDJSON(t, rec.Body.String())
				require.Len(t, lines, 2)
				var batch searchBatch[json.RawMessage]
				require.NoError(t, json.Unmarshal(lines[0], &batch))
				require.Len(t, batch.Results, 1)
				var trailer searchTrailer
				require.NoError(t, json.Unmarshal(lines[1], &trailer))
				require.Equal(t, "success", trailer.Status)
				require.True(t, trailer.HasMore)
			})
		}
	})

	for _, tc := range []struct {
		name      string
		batchSize string
		limit     string
		maxLimit  int
		wantBatch int
		wantLimit int
	}{
		{name: "default", wantBatch: 100, wantLimit: 100},
		{name: "small batch", batchSize: "2", wantBatch: 2, wantLimit: 100},
		{name: "default limited by result limit", limit: "1", wantBatch: 1, wantLimit: 1},
		{name: "default limited by operator cap", maxLimit: 3, wantBatch: 3, wantLimit: 3},
		{name: "large batch limited by result limit", batchSize: strconv.Itoa(math.MaxInt), limit: "1", wantBatch: 1, wantLimit: 1},
		{name: "large batch limited by operator cap", batchSize: strconv.Itoa(math.MaxInt), maxLimit: 3, wantBatch: 3, wantLimit: 3},
		{name: "large batch without operator cap", batchSize: strconv.Itoa(math.MaxInt), limit: strconv.Itoa(math.MaxInt), wantBatch: 1000, wantLimit: math.MaxInt},
		{name: "batch at maximum", batchSize: "1000", limit: "2000", wantBatch: 1000, wantLimit: 2000},
		{name: "batch above maximum", batchSize: "1001", limit: "2000", wantBatch: 1000, wantLimit: 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := minimalSearchAPI()
			api.maxSearchLimit = tc.maxLimit
			params := url.Values{"batch_size": {tc.batchSize}, "limit": {tc.limit}}
			req := httptest.NewRequest(http.MethodGet, "/search/metric_names?"+params.Encode(), http.NoBody)
			sp, err := api.parseSearchParams(req, true)
			require.Nil(t, err)
			require.Equal(t, tc.wantBatch, sp.batchSize)
			require.Equal(t, tc.wantLimit, sp.limit)
		})
	}

	for _, value := range []string{"0", "-1", "invalid", strconv.Itoa(math.MaxInt) + "0"} {
		t.Run("invalid batch "+value, func(t *testing.T) {
			params := url.Values{"batch_size": {value}}
			req := httptest.NewRequest(http.MethodGet, "/search/metric_names?"+params.Encode(), http.NoBody)
			_, err := minimalSearchAPI().parseSearchParams(req, true)
			require.NotNil(t, err)
			require.Equal(t, errorBadData, err.typ)
		})
	}
}

func TestSearchParamsDefaultTimeRange(t *testing.T) {
	// newSearchTestAPI fixes now at t=7200s.
	now := time.Unix(7200, 0)
	for _, tc := range []struct {
		name        string
		defaultTR   time.Duration
		params      url.Values
		wantStart   time.Time
		wantEnd     time.Time
		wantWarning string
	}{
		{
			name:      "disabled, no start or end keeps the 1h search default",
			params:    url.Values{},
			wantStart: now.Add(-time.Hour),
			wantEnd:   now,
		},
		{
			name:        "enabled, no start or end",
			defaultTR:   2 * time.Hour,
			params:      url.Values{},
			wantStart:   time.Unix(0, 0),
			wantEnd:     now,
			wantWarning: "start or end not given, applied a default: start=1970-01-01T00:00:00Z, end=1970-01-01T02:00:00Z",
		},
		{
			name:        "enabled, end only",
			defaultTR:   2 * time.Hour,
			params:      url.Values{"end": {"9000"}},
			wantStart:   time.Unix(1800, 0),
			wantEnd:     time.Unix(9000, 0),
			wantWarning: "start or end not given, applied a default: start=1970-01-01T00:30:00Z, end=1970-01-01T02:30:00Z",
		},
		{
			name:        "enabled, start only",
			defaultTR:   2 * time.Hour,
			params:      url.Values{"start": {"3600"}},
			wantStart:   time.Unix(3600, 0),
			wantEnd:     now,
			wantWarning: "start or end not given, applied a default: start=1970-01-01T01:00:00Z, end=1970-01-01T02:00:00Z",
		},
		{
			name:      "enabled, start and end",
			defaultTR: 2 * time.Hour,
			params:    url.Values{"start": {"100"}, "end": {"200"}},
			wantStart: time.Unix(100, 0),
			wantEnd:   time.Unix(200, 0),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newSearchTestAPI(t)
			api.metadataDefaultTimeRange = tc.defaultTR
			req := httptest.NewRequest(http.MethodGet, "/search/metric_names?"+tc.params.Encode(), http.NoBody)
			sp, apiErr := api.parseSearchParams(req, true)
			require.Nil(t, apiErr)
			require.True(t, tc.wantStart.Equal(sp.start), "start: want %s, got %s", tc.wantStart, sp.start)
			require.True(t, tc.wantEnd.Equal(sp.end), "end: want %s, got %s", tc.wantEnd, sp.end)
			if tc.wantWarning == "" {
				require.NoError(t, sp.rangeWarning)
			} else {
				require.EqualError(t, sp.rangeWarning, tc.wantWarning)
			}
		})
	}

	for _, endpoint := range []struct {
		path   string
		params url.Values
	}{
		{"/search/metric_names", url.Values{"search": {searchAll}}},
		{"/search/label_names", url.Values{"search": {searchAll}}},
		{"/search/label_values", url.Values{"label": {"job"}}},
	} {
		t.Run("over HTTP"+endpoint.path, func(t *testing.T) {
			api := newSearchTestAPI(t)
			api.metadataDefaultTimeRange = 2 * time.Hour
			rec := doSearchRequest(t, api, endpoint.path, endpoint.params)
			require.Equal(t, http.StatusOK, rec.Code)

			lines := parseNDJSON(t, rec.Body.String())
			require.GreaterOrEqual(t, len(lines), 2, "expected at least a batch and a trailer line")
			var batch searchBatch[map[string]any]
			require.NoError(t, json.Unmarshal(lines[0], &batch))
			require.NotEmpty(t, batch.Results)
			require.Equal(t, []string{"start or end not given, applied a default: start=1970-01-01T00:00:00Z, end=1970-01-01T02:00:00Z"}, batch.Warnings)

			var trailer searchTrailer
			require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
			require.Equal(t, "success", trailer.Status)
			require.Empty(t, trailer.Warnings)
		})
	}
}

func TestSearchResultStreamerBatchCapacity(t *testing.T) {
	for _, count := range []int{3, 4} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			rs := storage.NewSearchResultSetFromSlice(make([]storage.SearchResult, count), nil)
			t.Cleanup(func() { require.NoError(t, rs.Close()) })
			streamer := searchResultStreamer[string]{
				rs: rs, limit: 3, batchSize: 2,
				toResult: func(sr storage.SearchResult) string { return sr.Value },
			}
			for _, want := range []int{2, 1, 0} {
				batch, err := streamer.nextBatch()
				require.NoError(t, err)
				require.Len(t, batch, want)
				require.LessOrEqual(t, cap(batch), want)
			}
			require.Equal(t, count > 3, streamer.hasMore)
		})
	}
}

// searchPage runs one search request and returns the names or values of its
// results and its trailer.
func searchPage(t *testing.T, api *API, path string, params url.Values) ([]string, searchTrailer) {
	t.Helper()
	rec := doSearchRequest(t, api, path, params)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	lines := parseNDJSON(t, rec.Body.String())
	require.NotEmpty(t, lines)
	var got []string
	for _, line := range lines[:len(lines)-1] {
		var batch searchBatch[map[string]any]
		require.NoError(t, json.Unmarshal(line, &batch))
		for _, r := range batch.Results {
			v, ok := r["value"]
			if !ok {
				v = r["name"]
			}
			got = append(got, v.(string))
		}
	}
	var trailer searchTrailer
	require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
	require.Equal(t, "success", trailer.Status)
	return got, trailer
}

// decodeTestCursor decodes a next_cursor without the server-side checks.
func decodeTestCursor(t *testing.T, raw string) searchCursor {
	t.Helper()
	data, err := base64.RawURLEncoding.DecodeString(raw)
	require.NoError(t, err)
	var c searchCursor
	require.NoError(t, json.Unmarshal(data, &c))
	return c
}

func encodeTestCursor(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(data)
}

func TestSearchCursorPagination(t *testing.T) {
	api := newSearchTestAPI(t)
	metricNames := []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes", "go_goroutines", "process_cpu_seconds_total", "up"}
	metricNamesDesc := slices.Clone(metricNames)
	slices.Reverse(metricNamesDesc)

	for _, tc := range []struct {
		name   string
		path   string
		params url.Values
		want   []string
	}{
		{"metric names ascending", "/search/metric_names", url.Values{"search": {searchAll}}, metricNames},
		{"metric names descending", "/search/metric_names", url.Values{"search": {searchAll}, "sort_by": {"alpha"}, "sort_dir": {"dsc"}}, metricNamesDesc},
		{"metric names with search", "/search/metric_names", url.Values{"search": {"go_g"}, "algorithm": {"jarowinkler"}}, []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes", "go_goroutines"}},
		{"metric names with threshold", "/search/metric_names", url.Values{"search": {"go_goroutins"}, "algorithm": {"jarowinkler"}, "threshold": {"80"}}, []string{"go_gc_duration_seconds", "go_goroutines"}},
		{"metric names with NOT", "/search/metric_names", url.Values{"search": {"go AND NOT heap"}, "algorithm": {"jarowinkler"}}, []string{"go_gc_duration_seconds", "go_goroutines"}},
		{"metric names with substring", "/search/metric_names", url.Values{"search": {"_g"}, "algorithm": {"substring"}}, []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes", "go_goroutines"}},
		{"metric names with substring_left", "/search/metric_names", url.Values{"search": {"_g"}, "algorithm": {"substring_left"}}, []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes", "go_goroutines"}},
		{"label names", "/search/label_names", url.Values{"search": {searchAll}}, []string{"__name__", "instance", "job"}},
		{"label values one matcher set", "/search/label_values", url.Values{"label": {"instance"}, "match[]": {"up"}}, []string{"localhost:9090", "localhost:9091"}},
		{"label values merged matcher sets", "/search/label_values", url.Values{"label": {"job"}, "match[]": {"up", "go_goroutines"}}, []string{"node", "prometheus"}},
		{"label values merged matcher sets descending", "/search/label_values", url.Values{"label": {"instance"}, "match[]": {"up", "go_goroutines"}, "sort_by": {"alpha"}, "sort_dir": {"dsc"}}, []string{"localhost:9091", "localhost:9090"}},
		// Every result scores 1.0, so each page boundary falls inside a tie.
		{"metric names by score with ties", "/search/metric_names", url.Values{"search": {"go"}, "sort_by": {"score"}}, []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes", "go_goroutines"}},
		{"metric names by score", "/search/metric_names", url.Values{"search": {"seconds"}, "algorithm": {"jarowinkler"}, "sort_by": {"score"}}, []string{"process_cpu_seconds_total", "go_gc_duration_seconds"}},
		// Three results tie at 1.0, then one scores lower.
		{"metric names by score with OR", "/search/metric_names", url.Values{"search": {"go OR seconds"}, "algorithm": {"jarowinkler"}, "sort_by": {"score"}}, []string{"go_gc_duration_seconds", "go_gc_heap_goal_bytes", "go_goroutines", "process_cpu_seconds_total"}},
		{"label values by score merged matcher sets", "/search/label_values", url.Values{"label": {"instance"}, "match[]": {"up", "go_goroutines"}, "search": {"localhost"}, "sort_by": {"score"}}, []string{"localhost:9090", "localhost:9091"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := tc.params
			params.Set("limit", "1")
			var got []string
			for range len(tc.want) + 1 {
				page, trailer := searchPage(t, api, tc.path, params)
				got = append(got, page...)
				if !trailer.HasMore {
					require.Empty(t, trailer.NextCursor)
					break
				}
				require.NotEmpty(t, trailer.NextCursor)
				params = url.Values{"cursor": {trailer.NextCursor}}
			}
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("cursor keeps the request fields", func(t *testing.T) {
		params := url.Values{
			"limit":            {"1"},
			"start":            {"3600.123"},
			"end":              {"7000.456"},
			"include_score":    {"true"},
			"include_metadata": {"true"},
			"match[]":          {`{job="prometheus"}`},
			"search":           {searchAll},
		}
		_, trailer := searchPage(t, api, "/search/metric_names", params)
		c := decodeTestCursor(t, trailer.NextCursor)
		require.Equal(t, searchCursor{
			Version:         searchCursorVersion,
			Endpoint:        "metric_names",
			Match:           []string{`{job="prometheus"}`},
			Search:          searchAll,
			Algorithm:       defaultSearchAlgorithm,
			CaseSensitive:   true,
			SortDir:         "asc",
			IncludeScore:    true,
			IncludeMetadata: true,
			Start:           int64Ptr(3600123),
			End:             int64Ptr(7000456),
			Limit:           1,
			BatchSize:       1,
			ResumeAfter:     "go_gc_duration_seconds",
		}, c)

		rec := doSearchRequest(t, api, "/search/metric_names", url.Values{"cursor": {trailer.NextCursor}})
		require.Equal(t, http.StatusOK, rec.Code)
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(parseNDJSON(t, rec.Body.String())[0], &batch))
		require.Len(t, batch.Results, 1)
		require.Equal(t, "go_gc_heap_goal_bytes", batch.Results[0].Name)
		require.NotNil(t, batch.Results[0].Score, "include_score must carry over")

		_, trailer = searchPage(t, api, "/search/metric_names", url.Values{"cursor": {trailer.NextCursor}})
		rec = doSearchRequest(t, api, "/search/metric_names", url.Values{"cursor": {trailer.NextCursor}})
		require.NoError(t, json.Unmarshal(parseNDJSON(t, rec.Body.String())[0], &batch))
		require.Equal(t, searchMetricNameResult{Name: "go_goroutines", Score: batch.Results[0].Score, Type: "gauge", Help: "Number of goroutines."}, batch.Results[0], "include_metadata must carry over")
	})

	t.Run("cursor keeps search", func(t *testing.T) {
		_, trailer := searchPage(t, api, "/search/metric_names", url.Values{"search": {"go AND NOT heap"}, "limit": {"1"}})
		require.Equal(t, "go AND NOT heap", decodeTestCursor(t, trailer.NextCursor).Search)
	})

	for _, alg := range []string{"substring", "substring_left"} {
		t.Run("cursor keeps algorithm "+alg, func(t *testing.T) {
			_, trailer := searchPage(t, api, "/search/metric_names", url.Values{"search": {"_g"}, "algorithm": {alg}, "limit": {"1"}})
			require.Equal(t, alg, decodeTestCursor(t, trailer.NextCursor).Algorithm)
		})
	}

	t.Run("cursor of label values keeps the label", func(t *testing.T) {
		_, trailer := searchPage(t, api, "/search/label_values", url.Values{"label": {"job"}, "limit": {"1"}})
		require.Equal(t, "job", decodeTestCursor(t, trailer.NextCursor).Label)
	})

	// A score cursor compares scores exactly, so it must keep every bit of the score.
	t.Run("score cursor keeps the exact score", func(t *testing.T) {
		params := url.Values{"search": {"seconds"}, "algorithm": {"jarowinkler"}, "sort_by": {"score"}, "include_score": {"true"}, "limit": {"1"}}
		rec := doSearchRequest(t, api, "/search/metric_names", params)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchMetricNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		require.Len(t, batch.Results, 1)
		var trailer searchTrailer
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
		c := decodeTestCursor(t, trailer.NextCursor)
		require.Equal(t, "score", c.SortBy)
		require.Empty(t, c.SortDir)
		require.Equal(t, batch.Results[0].Name, c.ResumeAfter)
		require.NotNil(t, c.ScoreAfter)
		require.Equal(t, math.Float64bits(*batch.Results[0].Score), math.Float64bits(*c.ScoreAfter))

		for _, score := range []float64{0, 1, 0.1 + 0.2, math.Nextafter(1, 0), math.Nextafter(0.5, 1), math.SmallestNonzeroFloat64} {
			encoded, err := encodeSearchCursor(c, c.ResumeAfter, score)
			require.NoError(t, err)
			got, err := decodeSearchCursor(url.Values{"cursor": {encoded}}, "metric_names")
			require.NoError(t, err)
			require.NotNil(t, got.ScoreAfter)
			require.Equal(t, math.Float64bits(score), math.Float64bits(*got.ScoreAfter), "score %v", score)
		}
	})

	t.Run("unknown parameter is ignored", func(t *testing.T) {
		_, trailer := searchPage(t, api, "/search/label_names", url.Values{"search": {searchAll}, "limit": {"1"}})
		rec := doSearchRequest(t, api, "/search/label_names", url.Values{"cursor": {trailer.NextCursor}, "requestId": {"Q100"}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(parseNDJSON(t, rec.Body.String())[0], &batch))
		require.Equal(t, []searchLabelNameResult{{Name: "instance"}}, batch.Results)
		require.Equal(t, []string{`ignored unknown parameters: "requestId"`}, batch.Warnings)
	})

	t.Run("old parameter names are ignored", func(t *testing.T) {
		_, trailer := searchPage(t, api, "/search/label_names", url.Values{"search": {searchAll}, "limit": {"1"}})
		rec := doSearchRequest(t, api, "/search/label_names", url.Values{"cursor": {trailer.NextCursor}, "search[]": {"go"}, "search_expr": {"go"}, "fuzz_alg": {"substring"}, "fuzz_threshold": {"50"}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(parseNDJSON(t, rec.Body.String())[0], &batch))
		require.Equal(t, []searchLabelNameResult{{Name: "instance"}}, batch.Results)
		require.Equal(t, []string{`ignored unknown parameters: "fuzz_alg", "fuzz_threshold", "search[]", "search_expr"`}, batch.Warnings)
	})

	t.Run("POST form", func(t *testing.T) {
		_, trailer := searchPage(t, api, "/search/label_names", url.Values{"search": {searchAll}, "limit": {"1"}})
		r := route.New()
		api.Register(r)
		req := httptest.NewRequest(http.MethodPost, "/search/label_names", strings.NewReader(url.Values{"cursor": {trailer.NextCursor}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(parseNDJSON(t, rec.Body.String())[0], &batch))
		require.Equal(t, []searchLabelNameResult{{Name: "instance"}}, batch.Results)
	})
}

func TestSearchCursorRejected(t *testing.T) {
	api := newSearchTestAPI(t)
	api.maxSearchLimit = 50
	_, trailer := searchPage(t, api, "/search/label_values", url.Values{"label": {"job"}, "limit": {"1"}})
	valid := decodeTestCursor(t, trailer.NextCursor)
	with := func(f func(c *searchCursor)) string {
		c := valid
		f(&c)
		return encodeTestCursor(t, c)
	}
	validFields := func() map[string]any {
		var m map[string]any
		data, err := json.Marshal(valid)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &m))
		return m
	}
	unknownField := validFields()
	unknownField["after"] = 0.5
	oldField := validFields()
	oldField["search_expr"] = "go"
	_, scoreTrailer := searchPage(t, api, "/search/label_values", url.Values{"label": {"job"}, "search": {"o"}, "sort_by": {"score"}, "limit": {"1"}})
	validScore := decodeTestCursor(t, scoreTrailer.NextCursor)
	require.Equal(t, "score", validScore.SortBy)
	withScore := func(f func(c *searchCursor)) string {
		c := validScore
		f(&c)
		return encodeTestCursor(t, c)
	}
	scoreOutOfRange := validFields()
	scoreOutOfRange["sort_by"], scoreOutOfRange["sort_dir"], scoreOutOfRange["score_after"] = "score", "", json.Number("1e400")
	scorePtr := func(f float64) *float64 { return &f }
	missingStart := validFields()
	delete(missingStart, "start")
	nullStart := validFields()
	nullStart["start"] = nil
	stringLimit := validFields()
	stringLimit["limit"] = "5"

	for _, tc := range []struct {
		name    string
		path    string
		params  url.Values
		wantErr string
	}{
		{"other parameter", "/search/label_values", url.Values{"cursor": {trailer.NextCursor}, "limit": {"5"}}, "cursor and other search parameters are mutually exclusive"},
		{"other parameter with empty value", "/search/label_values", url.Values{"cursor": {trailer.NextCursor}, "match[]": {""}}, "cursor and other search parameters are mutually exclusive"},
		{"other parameter and unknown parameter", "/search/label_values", url.Values{"cursor": {trailer.NextCursor}, "limit": {"5"}, "requestId": {"Q100"}}, `cursor and other search parameters are mutually exclusive; ignored unknown parameters: \"requestId\"`},
		{"invalid field and unknown parameter", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Limit = 0 })}, "requestId": {"Q100"}}, `invalid cursor: invalid limit \"0\": must be a positive integer; ignored unknown parameters: \"requestId\"`},
		{"cursor twice", "/search/label_values", url.Values{"cursor": {trailer.NextCursor, trailer.NextCursor}}, "cursor must be given once"},
		{"empty cursor", "/search/label_values", url.Values{"cursor": {""}}, "invalid cursor"},
		{"too long", "/search/label_values", url.Values{"cursor": {strings.Repeat("A", maxSearchCursorBytes+1)}}, "exceeds maximum of 16384 bytes"},
		{"not base64", "/search/label_values", url.Values{"cursor": {"!!!"}}, "invalid cursor"},
		{"not JSON", "/search/label_values", url.Values{"cursor": {base64.RawURLEncoding.EncodeToString([]byte("nope"))}}, "invalid cursor"},
		{"unknown field", "/search/label_values", url.Values{"cursor": {encodeTestCursor(t, unknownField)}}, `unknown field \"after\"`},
		{"old field name", "/search/label_values", url.Values{"cursor": {encodeTestCursor(t, oldField)}}, `unknown field \"search_expr\"`},
		{"explicit sort_by alpha", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.SortBy = "alpha" })}}, `invalid cursor: unsupported sort_by \"alpha\"`},
		{"score_after without sort_by score", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.ScoreAfter = scorePtr(0.5) })}}, "invalid cursor: score_after is only valid with sort_by score"},
		{"sort_by score without score_after", "/search/label_values", url.Values{"cursor": {withScore(func(c *searchCursor) { c.ScoreAfter = nil })}}, "invalid cursor: score_after must be set with sort_by score"},
		{"score_after above 1", "/search/label_values", url.Values{"cursor": {withScore(func(c *searchCursor) { c.ScoreAfter = scorePtr(1.5) })}}, "invalid cursor: score_after 1.5 is not in [0, 1]"},
		{"negative score_after", "/search/label_values", url.Values{"cursor": {withScore(func(c *searchCursor) { c.ScoreAfter = scorePtr(-0.5) })}}, "invalid cursor: score_after -0.5 is not in [0, 1]"},
		{"score_after out of float64 range", "/search/label_values", url.Values{"cursor": {encodeTestCursor(t, scoreOutOfRange)}}, "searchCursor.score_after"},
		{"sort_dir with sort_by score", "/search/label_values", url.Values{"cursor": {withScore(func(c *searchCursor) { c.SortDir = "asc" })}}, "invalid cursor: sort_dir is not supported for sort_by score"},
		{"score cursor without search", "/search/label_values", url.Values{"cursor": {withScore(func(c *searchCursor) { c.Search = "" })}}, "invalid cursor: sort_by=score requires search to be set"},
		{"missing field", "/search/label_values", url.Values{"cursor": {encodeTestCursor(t, missingStart)}}, "invalid cursor: start and end must be set"},
		{"null field", "/search/label_values", url.Values{"cursor": {encodeTestCursor(t, nullStart)}}, "invalid cursor: start and end must be set"},
		{"wrong type", "/search/label_values", url.Values{"cursor": {encodeTestCursor(t, stringLimit)}}, "searchCursor.limit"},
		{"not an object", "/search/label_values", url.Values{"cursor": {base64.RawURLEncoding.EncodeToString([]byte("[1]"))}}, "cannot unmarshal array"},
		{"other version", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Version = 2 })}}, "unsupported version 2"},
		{"other endpoint", "/search/label_names", url.Values{"cursor": {trailer.NextCursor}}, `issued by \"label_values\", not \"label_names\"`},
		{"empty resume_after", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.ResumeAfter = "" })}}, "resume_after must not be empty"},
		{"limit zero", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Limit = 0 })}}, `invalid cursor: invalid limit \"0\"`},
		{"limit above maximum", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Limit = 51 })}}, "invalid cursor: limit 51 exceeds the configured maximum"},
		{"algorithm", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Algorithm = "soundex" })}}, `invalid cursor: unsupported algorithm \"soundex\"`},
		{"invalid search", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Search = "go AND" })}}, "invalid cursor: invalid search"},
		{"search that does not compile", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Search = "NOT go" })}}, "invalid cursor: invalid search: search expression: every accepting path must require a positive term"},
		{"matcher", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Match = []string{`{job=~".*"}`} })}}, "invalid cursor: match[] must contain at least one non-empty matcher"},
		{"inverted time range", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Start, c.End = int64Ptr(2), int64Ptr(1) })}}, "invalid cursor: end timestamp must not be before start timestamp"},
		{"missing search on metric_names", "/search/metric_names", url.Values{"cursor": {with(func(c *searchCursor) { c.Endpoint = "metric_names"; c.Label = ""; c.Search = "" })}}, `invalid cursor: missing required parameter \"search\"`},
		{"missing search on label_names", "/search/label_names", url.Values{"cursor": {with(func(c *searchCursor) { c.Endpoint = "label_names"; c.Label = ""; c.Search = "" })}}, `invalid cursor: missing required parameter \"search\"`},
		{"missing label", "/search/label_values", url.Values{"cursor": {with(func(c *searchCursor) { c.Label = "" })}}, `missing required parameter \"label\"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doSearchRequest(t, api, tc.path, tc.params)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), tc.wantErr)
		})
	}
}

func TestSearchCursorOmitted(t *testing.T) {
	api := newSearchTestAPI(t)
	for _, tc := range []struct {
		name   string
		params url.Values
		want   error
	}{
		{
			// A search is at most 4096 bytes, so a long matcher makes the cursor too large.
			"too large",
			url.Values{
				"search":  {`go OR "` + strings.Repeat("x", 4000) + `"`},
				"match[]": {`{__name__=~"go.+|` + strings.Repeat("y", 9000) + `"}`},
			},
			errSearchCursorTooLarge,
		},
		{"search not UTF-8", url.Values{"search": {"go OR \xff"}}, errSearchCursorNotUTF8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.params.Set("limit", "1")
			_, trailer := searchPage(t, api, "/search/metric_names", tc.params)
			require.True(t, trailer.HasMore)
			require.Empty(t, trailer.NextCursor)
			require.Equal(t, []string{tc.want.Error()}, trailer.Warnings)
		})
	}
}

func TestSearchCursorLongestSearch(t *testing.T) {
	api := newSearchTestAPI(t)
	expr := `go OR "` + strings.Repeat("x", 4096-len(`go OR ""`)) + `"`
	require.Len(t, expr, 4096)
	_, trailer := searchPage(t, api, "/search/metric_names", url.Values{"search": {expr}, "limit": {"1"}})
	require.True(t, trailer.HasMore)
	require.Empty(t, trailer.Warnings)
	require.Equal(t, expr, decodeTestCursor(t, trailer.NextCursor).Search)
}

// TestSearchCursorDefaultTimeRange checks that a cursor page uses the range
// of the first page and carries no default range warning.
func TestSearchCursorDefaultTimeRange(t *testing.T) {
	api := newSearchTestAPI(t)
	api.metadataDefaultTimeRange = 2 * time.Hour
	firstBatch := func(params url.Values) (searchBatch[searchLabelNameResult], searchTrailer) {
		rec := doSearchRequest(t, api, "/search/label_names", params)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		lines := parseNDJSON(t, rec.Body.String())
		var batch searchBatch[searchLabelNameResult]
		require.NoError(t, json.Unmarshal(lines[0], &batch))
		var trailer searchTrailer
		require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
		return batch, trailer
	}

	batch, trailer := firstBatch(url.Values{"search": {searchAll}, "limit": {"1"}})
	require.Equal(t, []string{"start or end not given, applied a default: start=1970-01-01T00:00:00Z, end=1970-01-01T02:00:00Z"}, batch.Warnings)
	c := decodeTestCursor(t, trailer.NextCursor)
	require.Equal(t, int64Ptr(0), c.Start)
	require.Equal(t, int64Ptr(7200000), c.End)

	batch, _ = firstBatch(url.Values{"cursor": {trailer.NextCursor}})
	require.Empty(t, batch.Warnings)
	require.Equal(t, []searchLabelNameResult{{Name: "instance"}}, batch.Results)
}

func TestSearchCursorEmptyLastValue(t *testing.T) {
	api := minimalSearchAPI()
	api.Queryable = errorTestQueryable{q: fixedSearchQuerier{rs: storage.NewSearchResultSetFromSlice([]storage.SearchResult{
		{Value: "", Score: 1},
		{Value: "a", Score: 1},
	}, nil)}}
	_, trailer := searchPage(t, api, "/search/label_names", url.Values{"search": {searchAll}, "limit": {"1"}})
	require.True(t, trailer.HasMore)
	require.Empty(t, trailer.NextCursor)
	require.Equal(t, []string{errSearchCursorEmptyValue.Error()}, trailer.Warnings)
}

func TestSearchCursorLength(t *testing.T) {
	base := searchCursor{
		Version:       searchCursorVersion,
		Endpoint:      "label_names",
		Algorithm:     defaultSearchAlgorithm,
		CaseSensitive: true,
		SortDir:       "asc",
		Start:         int64Ptr(3600000),
		End:           int64Ptr(7200000),
		Limit:         10,
		BatchSize:     10,
	}
	// The cursor has the maximum length when its JSON has 3/4 of the bytes.
	withTerm := func(n int) searchCursor {
		c := base
		c.Match = []string{strings.Repeat("x", n)}
		return c
	}
	empty, err := encodeSearchCursor(withTerm(0), "a", 0)
	require.NoError(t, err)
	termAtMax := maxSearchCursorBytes*3/4 - base64.RawURLEncoding.DecodedLen(len(empty))

	atMax, err := encodeSearchCursor(withTerm(termAtMax), "a", 0)
	require.NoError(t, err)
	require.Len(t, atMax, maxSearchCursorBytes)
	_, err = decodeSearchCursor(url.Values{"cursor": {atMax}}, "label_names")
	require.NoError(t, err, "a cursor at the maximum length must decode")

	_, err = encodeSearchCursor(withTerm(termAtMax+1), "a", 0)
	require.ErrorIs(t, err, errSearchCursorTooLarge)

	// HTML escaping would make each of these characters six bytes.
	c := base
	c.Search = "<>&"
	encoded, err := encodeSearchCursor(c, "a", 0)
	require.NoError(t, err)
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	require.NoError(t, err)
	require.Contains(t, string(decoded), `"search":"<>&"`)
	got, err := decodeSearchCursor(url.Values{"cursor": {encoded}}, "label_names")
	require.NoError(t, err)
	require.Equal(t, "<>&", got.Search)
}

func TestSearchRequestParamsMatchOpenAPI(t *testing.T) {
	builder := &OpenAPIBuilder{}
	allPaths := builder.getAllPathDefinitions()
	components := builder.buildComponents()

	queryParams := map[string]struct{}{}
	postProps := map[string]struct{}{}
	searchPaths := 0

	for pair := allPaths.First(); pair != nil; pair = pair.Next() {
		if !strings.HasPrefix(pair.Key(), "/search/") {
			continue
		}
		searchPaths++
		pathItem := pair.Value()
		require.NotNil(t, pathItem.Get, "search path %s must define GET", pair.Key())
		for _, p := range pathItem.Get.Parameters {
			if p.In == "query" && p.Name != "cursor" {
				queryParams[p.Name] = struct{}{}
			}
		}
		require.NotNil(t, pathItem.Post, "search path %s must define POST", pair.Key())
		mt, ok := pathItem.Post.RequestBody.Content.Get("application/x-www-form-urlencoded")
		require.True(t, ok, "search path %s POST must accept form-urlencoded", pair.Key())
		schemaName := strings.TrimPrefix(mt.Schema.GetReference(), "#/components/schemas/")
		schemaProxy, ok := components.Schemas.Get(schemaName)
		require.True(t, ok, "schema %s not found", schemaName)
		for prop := schemaProxy.Schema().Properties.First(); prop != nil; prop = prop.Next() {
			if prop.Key() != "cursor" {
				postProps[prop.Key()] = struct{}{}
			}
		}
	}

	require.Positive(t, searchPaths)

	got := slices.Clone(searchRequestParams)
	slices.Sort(got)

	wantQuery := slices.Sorted(maps.Keys(queryParams))
	require.Equal(t, wantQuery, got, "searchRequestParams must match the non-cursor OpenAPI query parameters on /search/* endpoints")

	wantPost := slices.Sorted(maps.Keys(postProps))
	require.Equal(t, wantPost, got, "searchRequestParams must match the non-cursor OpenAPI POST form fields on /search/* endpoints")
}

func TestSearchStreamLimitProbeError(t *testing.T) {
	for _, batchSize := range []int{2, 3} {
		t.Run(strconv.Itoa(batchSize), func(t *testing.T) {
			rs := storage.NewSearchResultSetFromSliceAndError([]storage.SearchResult{
				{Value: "alpha"}, {Value: "beta"}, {Value: "gamma"},
			}, nil, errors.New("tail failure"))
			rec := httptest.NewRecorder()
			streamSearchResults(t.Context(), minimalSearchAPI(), rec, rs, searchParams{batchSize: batchSize, limit: 3}, nil, func(sr storage.SearchResult) string {
				return sr.Value
			})
			require.Equal(t, http.StatusOK, rec.Code)
			lines := parseNDJSON(t, rec.Body.String())
			require.Len(t, lines, (3+batchSize-1)/batchSize+1)
			var values []string
			for _, line := range lines[:len(lines)-1] {
				var batch searchBatch[string]
				require.NoError(t, json.Unmarshal(line, &batch))
				values = append(values, batch.Results...)
			}
			require.Equal(t, []string{"alpha", "beta", "gamma"}, values)
			var terminal searchErrorResponse
			require.NoError(t, json.Unmarshal(lines[len(lines)-1], &terminal))
			require.Equal(t, "error", terminal.Status)
			require.Contains(t, terminal.Error, "tail failure")
		})
	}
}
