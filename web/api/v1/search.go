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

// Search API stream contract:
//
//   - Successful responses use Content-Type "application/x-ndjson" and consist
//     of one JSON object per line.
//   - Zero or more searchBatch lines are emitted, each carrying a "results"
//     array and an optional "warnings" array. The first batch always emits
//     even when "results" is empty so clients can observe warnings reliably.
//   - The stream then terminates with EITHER a searchTrailer line (status
//     "success", optional "warnings" delta, "has_more" indicator, "returned"
//     record count) OR a searchErrorResponse line (status "error",
//     "errorType", "error") if the storage backend errored mid-stream after
//     the first batch was sent.
//   - Errors that occur before the first batch is written are reported as the
//     usual non-streaming JSON error object with a 4xx/5xx status code.
//   - Clients MUST tolerate an abrupt EOF without a trailer (e.g. transport
//     failures or server shutdown) and MUST ignore unknown fields in the
//     trailer for forward compatibility.
//
// Pagination: when "has_more" is true for a value ordering (sort_by unset or
// "alpha"), the trailer carries a "next_cursor". The client sends it back as
// the only "cursor" parameter to get the next page. The cursor holds every
// parameter of the search that produced it, so it is only valid for that
// search. It is unsigned: the server parses every field again with the same
// validation as a fresh request. sort_by=score has no cursor. The trailer
// carries a warning instead of a cursor when the cursor would exceed
// maxSearchCursorBytes, holds invalid UTF-8, or would resume after an empty
// value.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	jsoniter "github.com/json-iterator/go"
	"github.com/prometheus/common/model"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/scrape"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/httputil"
	"github.com/prometheus/prometheus/util/searchexpr"
)

// defaultFuzzAlg is the algorithm assumed when fuzz_alg is not specified.
const defaultFuzzAlg = "subsequence"

// defaultSearchLimit is the default value for the limit parameter when the client omits it.
const defaultSearchLimit = 100

// defaultSearchBatchSize is the default value for the batch_size parameter when the client omits it.
const defaultSearchBatchSize = 100

// maxSearchBatchSize bounds batch allocations even when the result limit is uncapped.
const maxSearchBatchSize = 1000

// maxSearchTermsPerRequest caps the number of search[] query parameters
// accepted in one request. Per-value filter cost grows with the number of
// terms (each term adds at least one substring filter, optionally a fuzzy
// filter), so an unbounded count is a DoS surface. 32 is comfortably above
// realistic autocomplete usage (typically 1–3 terms) and tight enough that
// worst-case per-value evaluation stays bounded.
const maxSearchTermsPerRequest = 32

// searchCursorVersion is the version of the cursor payload. A server rejects
// any other version, so a change to the payload must bump it.
const searchCursorVersion = 1

// maxSearchCursorBytes caps the encoded cursor, which bounds the work to
// decode one. The cursor holds every match[] selector, search[] term and
// search_expr of the request, so the server omits next_cursor for a request
// whose cursor would be longer. The cap is far below the 1 MB default header
// limit of net/http, so a GET request to the Prometheus server can carry the
// cursor.
const maxSearchCursorBytes = 16 << 10

var (
	errSearchCursorTooLarge   = fmt.Errorf("next_cursor omitted: the cursor for this search exceeds %d bytes; narrow match[], search[] or search_expr to paginate", maxSearchCursorBytes)
	errSearchCursorNotUTF8    = errors.New("next_cursor omitted: a matcher, search term, search expression, label or result of this search is not valid UTF-8")
	errSearchCursorEmptyValue = errors.New("next_cursor omitted: the last result of this page is an empty string")
	errSearchResumeIgnored    = errors.New("a storage backend ignored the cursor position; this page may be incomplete")
)

// fuzzAlgorithms is the canonical list of supported fuzzy matching algorithms,
// used by validation, feature registration, and API documentation. It is kept
// unexported so it cannot be mutated by external packages; use FuzzAlgorithms()
// to obtain a defensive copy.
var fuzzAlgorithms = []string{defaultFuzzAlg, "jarowinkler"}

// FuzzAlgorithms returns the canonical list of supported fuzzy matching
// algorithms. The returned slice is a copy and may be modified safely.
func FuzzAlgorithms() []string {
	return slices.Clone(fuzzAlgorithms)
}

// searchParams holds the common parsed parameters for all search endpoints.
type searchParams struct {
	matcherSets   [][]*labels.Matcher
	searches      []string
	searchExpr    searchexpr.Expr // Nil when search_expr is absent or empty.
	fuzzThreshold int             // 0-100, default 0 (lowest fuzzy threshold).
	fuzzAlg       string          // "subsequence" (default) or "jarowinkler".
	caseSensitive bool            // Default true.
	sortBy        string
	sortDir       string // "asc" (default) or "dsc".
	includeScore  bool   // Include relevance score in each result record.
	start, end    time.Time
	rangeWarning  error
	limit         int    // Default 100.
	batchSize     int    // Default 100.
	resumeAfter   string // Set only from a cursor.
}

// searchMetricNameResult is a single result record for the metric_names endpoint.
type searchMetricNameResult struct {
	Name  string   `json:"name"`
	Score *float64 `json:"score,omitempty"`
	Type  string   `json:"type,omitempty"`
	Help  string   `json:"help,omitempty"`
	Unit  string   `json:"unit,omitempty"`
}

// searchLabelNameResult is a single result record for the label_names endpoint.
type searchLabelNameResult struct {
	Name  string   `json:"name"`
	Score *float64 `json:"score,omitempty"`
}

// searchLabelValueResult is a single result record for the label_values endpoint.
type searchLabelValueResult struct {
	Value string   `json:"value"`
	Score *float64 `json:"score,omitempty"`
}

// searchBatch is a single NDJSON batch line containing results and optional warnings.
type searchBatch[T any] struct {
	Results  []T      `json:"results"`
	Warnings []string `json:"warnings,omitempty"`
}

// searchTrailer is the final NDJSON line indicating completion status.
type searchTrailer struct {
	Status  string `json:"status"`
	HasMore bool   `json:"has_more"`
	// Returned is the number of records in the response, across all batches.
	// It excludes the record read past the limit to set HasMore.
	Returned   int      `json:"returned"`
	NextCursor string   `json:"next_cursor,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
}

// searchErrorResponse is an NDJSON error line.
type searchErrorResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType"`
	Error     string `json:"error"`
}

// ndjsonWriter writes newline-delimited JSON lines with flushing.
type ndjsonWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	json    jsoniter.API
}

// newNDJSONWriter creates a new NDJSON writer, setting the appropriate content type.
func newNDJSONWriter(w http.ResponseWriter) (*ndjsonWriter, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, errors.New("response writer does not support flushing")
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	return &ndjsonWriter{
		w:       w,
		flusher: flusher,
		json:    jsoniter.ConfigCompatibleWithStandardLibrary,
	}, nil
}

// writeLine marshals v as JSON, writes it as a single line, and flushes.
func (nw *ndjsonWriter) writeLine(v any) error {
	b, err := nw.json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = nw.w.Write(b)
	if err != nil {
		return err
	}
	nw.flusher.Flush()
	return nil
}

// parseSearchParams parses the common query parameters for search endpoints.
func (api *API) parseSearchParams(r *http.Request) (searchParams, *apiError) {
	var sp searchParams

	now := api.now()
	start, err := parseTimeParam(r, "start", now.Add(-time.Hour))
	if err != nil {
		return sp, &apiError{errorBadData, err}
	}
	sp.start = start

	end, err := parseTimeParam(r, "end", now)
	if err != nil {
		return sp, &apiError{errorBadData, err}
	}
	sp.end = end
	sp.start, sp.end, sp.rangeWarning = api.applyMetadataDefaultTimeRange(r, sp.start, sp.end)
	// end == start is permitted: it represents a zero-duration "snapshot at
	// this instant" search. Only strictly inverted ranges are rejected, so
	// a client that accidentally sets end < start gets an immediate error
	// rather than empty (and possibly misleading) results.
	if sp.end.Before(sp.start) {
		return sp, &apiError{errorBadData, errors.New("end timestamp must not be before start timestamp")}
	}

	if matchers := r.Form["match[]"]; len(matchers) > 0 {
		matcherSets, err := api.parseMatchersParam(matchers)
		if err != nil {
			return sp, &apiError{errorBadData, err}
		}
		sp.matcherSets = matcherSets
	}

	sp.searches = r.Form["search[]"]
	if len(sp.searches) > maxSearchTermsPerRequest {
		return sp, &apiError{errorBadData, fmt.Errorf(
			"too many search[] terms: got %d, maximum is %d",
			len(sp.searches), maxSearchTermsPerRequest,
		)}
	}

	if v := r.FormValue("search_expr"); v != "" {
		// buildSearchFilter skips empty search[] terms, so they do not conflict.
		if slices.ContainsFunc(sp.searches, func(s string) bool { return s != "" }) {
			return sp, &apiError{errorBadData, errors.New("search[] and search_expr are mutually exclusive")}
		}
		expr, err := searchexpr.Parse(v)
		if err != nil {
			return sp, &apiError{errorBadData, fmt.Errorf("invalid search_expr: %w", err)}
		}
		sp.searchExpr = expr
	}

	sp.fuzzThreshold = 0
	if v := r.FormValue("fuzz_threshold"); v != "" {
		ft, err := strconv.Atoi(v)
		if err != nil || ft < 0 || ft > 100 {
			return sp, &apiError{errorBadData, fmt.Errorf("invalid fuzz_threshold %q: must be 0-100", v)}
		}
		sp.fuzzThreshold = ft
	}

	// Validate fuzz_alg if provided; fuzzAlgorithms lists all supported values.
	sp.fuzzAlg = defaultFuzzAlg
	if v := r.FormValue("fuzz_alg"); v != "" {
		if !slices.Contains(fuzzAlgorithms, v) {
			return sp, &apiError{errorBadData, fmt.Errorf("unsupported fuzz_alg %q: must be one of %v", v, fuzzAlgorithms)}
		}
		sp.fuzzAlg = v
	}

	caseSensitive, apiErr := parseSearchBoolParam(r, "case_sensitive", true)
	if apiErr != nil {
		return sp, apiErr
	}
	sp.caseSensitive = caseSensitive

	includeScore, apiErr := parseSearchBoolParam(r, "include_score", false)
	if apiErr != nil {
		return sp, apiErr
	}
	sp.includeScore = includeScore

	sp.sortBy = r.FormValue("sort_by")
	sp.sortDir = r.FormValue("sort_dir")
	if sp.sortDir != "" && sp.sortBy == "" {
		return sp, &apiError{errorBadData, errors.New("sort_dir is only valid when sort_by is set")}
	}
	if sp.sortDir != "" && sp.sortBy == "score" {
		return sp, &apiError{errorBadData, errors.New("sort_dir is not supported for sort_by=score")}
	}
	if sp.sortDir == "" {
		sp.sortDir = "asc"
	}
	if sp.sortDir != "asc" && sp.sortDir != "dsc" {
		return sp, &apiError{errorBadData, fmt.Errorf("invalid sort_dir %q: must be \"asc\" or \"dsc\"", sp.sortDir)}
	}
	if sp.sortBy == "score" && len(sp.searches) == 0 && sp.searchExpr == nil {
		return sp, &apiError{errorBadData, errors.New("sort_by=score requires search[] or search_expr to be set")}
	}

	// Default limit is shrunk to maxSearchLimit when the operator configured
	// a smaller cap, so a request that omits "limit" still serves up to the
	// configured maximum rather than failing the cap check unconditionally.
	sp.limit = defaultSearchLimit
	if api.maxSearchLimit > 0 && sp.limit > api.maxSearchLimit {
		sp.limit = api.maxSearchLimit
	}
	if v := r.FormValue("limit"); v != "" {
		l, err := strconv.Atoi(v)
		if err != nil || l <= 0 {
			return sp, &apiError{errorBadData, fmt.Errorf("invalid limit %q: must be a positive integer", v)}
		}
		if api.maxSearchLimit > 0 && l > api.maxSearchLimit {
			return sp, &apiError{errorBadData, fmt.Errorf("limit %d exceeds the configured maximum (%d, see --web.search.max-limit)", l, api.maxSearchLimit)}
		}
		sp.limit = l
	}

	sp.batchSize = defaultSearchBatchSize
	if v := r.FormValue("batch_size"); v != "" {
		bs, err := strconv.Atoi(v)
		if err != nil || bs <= 0 {
			return sp, &apiError{errorBadData, fmt.Errorf("invalid batch_size %q: must be a positive integer", v)}
		}
		sp.batchSize = bs
	}
	sp.batchSize = min(sp.batchSize, sp.limit, maxSearchBatchSize)

	return sp, nil
}

// searchHintsLimit returns the storage-level Limit for a request: one above
// spLimit so the streamer can detect has_more by probing past the cap. The
// saturation guard avoids the int overflow that would be possible when the
// operator has disabled the cap with --web.search.max-limit=0 and a client
// supplies a near-MaxInt limit.
func searchHintsLimit(spLimit int) int {
	if spLimit >= math.MaxInt {
		return math.MaxInt
	}
	return spLimit + 1
}

// searchCursor is the JSON payload of the opaque cursor parameter. It holds
// every parameter of the search that issued it, so that a cursor cannot
// resume a different search. The ordering is always sort_by=alpha.
type searchCursor struct {
	Version         int      `json:"v"`
	Endpoint        string   `json:"endpoint"`
	Match           []string `json:"match,omitempty"`
	Search          []string `json:"search,omitempty"`
	SearchExpr      string   `json:"search_expr,omitempty"`
	FuzzThreshold   int      `json:"fuzz_threshold"`
	FuzzAlg         string   `json:"fuzz_alg"`
	CaseSensitive   bool     `json:"case_sensitive"`
	SortDir         string   `json:"sort_dir"`
	IncludeScore    bool     `json:"include_score"`
	IncludeMetadata bool     `json:"include_metadata,omitempty"`
	Label           string   `json:"label,omitempty"`
	Start           int64    `json:"start"`
	End             int64    `json:"end"`
	Limit           int      `json:"limit"`
	BatchSize       int      `json:"batch_size"`
	ResumeAfter     string   `json:"resume_after"`
}

// decodeSearchCursor decodes the cursor parameter of form and checks the
// fields that the request parser does not see. The cursor is unsigned, so the
// caller must also parse formValues with the same validation as a fresh
// request.
func decodeSearchCursor(form url.Values, endpoint string) (*searchCursor, error) {
	if len(form) != 1 {
		return nil, errors.New("cursor and other search parameters are mutually exclusive")
	}
	values := form["cursor"]
	if len(values) != 1 {
		return nil, errors.New("invalid cursor: cursor must be given once")
	}
	raw := values[0]
	if len(raw) > maxSearchCursorBytes {
		return nil, fmt.Errorf("invalid cursor: length %d exceeds maximum of %d bytes", len(raw), maxSearchCursorBytes)
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor: %w", err)
	}
	c, err := unmarshalSearchCursor(data)
	if err != nil {
		return nil, fmt.Errorf("invalid cursor: %w", err)
	}
	if c.Version != searchCursorVersion {
		return nil, fmt.Errorf("invalid cursor: unsupported version %d", c.Version)
	}
	if c.Endpoint != endpoint {
		return nil, fmt.Errorf("invalid cursor: issued by %q, not %q", c.Endpoint, endpoint)
	}
	if c.ResumeAfter == "" {
		return nil, errors.New("invalid cursor: resume_after must not be empty")
	}
	return c, nil
}

// searchCursorField is one JSON key of searchCursor. Fields that encode with
// omitempty are optional.
type searchCursorField struct {
	key      string
	ptr      any
	optional bool
}

func (c *searchCursor) jsonFields() []searchCursorField {
	return []searchCursorField{
		{"v", &c.Version, false},
		{"endpoint", &c.Endpoint, false},
		{"match", &c.Match, true},
		{"search", &c.Search, true},
		{"search_expr", &c.SearchExpr, true},
		{"fuzz_threshold", &c.FuzzThreshold, false},
		{"fuzz_alg", &c.FuzzAlg, false},
		{"case_sensitive", &c.CaseSensitive, false},
		{"sort_dir", &c.SortDir, false},
		{"include_score", &c.IncludeScore, false},
		{"include_metadata", &c.IncludeMetadata, true},
		{"label", &c.Label, true},
		{"start", &c.Start, false},
		{"end", &c.End, false},
		{"limit", &c.Limit, false},
		{"batch_size", &c.BatchSize, false},
		{"resume_after", &c.ResumeAfter, false},
	}
}

// unmarshalSearchCursor decodes data as a searchCursor. encoding/json matches
// keys without regard to case and keeps the last of duplicate keys, so this
// reads the object one key at a time and requires each key to be exact,
// unique, not null, and present unless optional.
func unmarshalSearchCursor(data []byte) (*searchCursor, error) {
	var c searchCursor
	fields := c.jsonFields()
	var seen uint32
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("payload is not a JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		i := slices.IndexFunc(fields, func(f searchCursorField) bool { return f.key == key })
		if i < 0 {
			return nil, fmt.Errorf("unknown field %q", key)
		}
		if seen&(1<<i) != 0 {
			return nil, fmt.Errorf("duplicate field %q", key)
		}
		seen |= 1 << i
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		if string(value) == "null" {
			return nil, fmt.Errorf("field %q is null", key)
		}
		if err := json.Unmarshal(value, fields[i].ptr); err != nil {
			return nil, fmt.Errorf("field %q: %w", key, err)
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after the payload")
	}
	for i, f := range fields {
		if !f.optional && seen&(1<<i) == 0 {
			return nil, fmt.Errorf("missing field %q", f.key)
		}
	}
	return &c, nil
}

// formValues returns the request parameters that the cursor stands for,
// except start and end, which the caller sets from the exact millisecond
// values.
func (c *searchCursor) formValues() url.Values {
	v := url.Values{
		"fuzz_threshold": {strconv.Itoa(c.FuzzThreshold)},
		"fuzz_alg":       {c.FuzzAlg},
		"case_sensitive": {strconv.FormatBool(c.CaseSensitive)},
		"sort_by":        {"alpha"},
		"sort_dir":       {c.SortDir},
		"include_score":  {strconv.FormatBool(c.IncludeScore)},
		"limit":          {strconv.Itoa(c.Limit)},
		"batch_size":     {strconv.Itoa(c.BatchSize)},
	}
	if len(c.Match) > 0 {
		v["match[]"] = c.Match
	}
	if len(c.Search) > 0 {
		v["search[]"] = c.Search
	}
	if c.SearchExpr != "" {
		v["search_expr"] = []string{c.SearchExpr}
	}
	if c.IncludeMetadata {
		v["include_metadata"] = []string{"true"}
	}
	if c.Label != "" {
		v["label"] = []string{c.Label}
	}
	return v
}

// encodeSearchCursor returns the next_cursor that resumes the search of c
// after resumeAfter. The JSON encoder replaces invalid UTF-8, which would
// change the search, so such a search gets no cursor. An empty resumeAfter
// means "no resume point", so it gets no cursor either.
func encodeSearchCursor(c searchCursor, resumeAfter string) (string, error) {
	if resumeAfter == "" {
		return "", errSearchCursorEmptyValue
	}
	c.ResumeAfter = resumeAfter
	if !utf8.ValidString(c.ResumeAfter) || !utf8.ValidString(c.Label) || !utf8.ValidString(c.SearchExpr) || !allValidUTF8(c.Match) || !allValidUTF8(c.Search) {
		return "", errSearchCursorNotUTF8
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// HTML escaping writes each of <, > and & as six bytes.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(c); err != nil {
		return "", err
	}
	data := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if base64.RawURLEncoding.EncodedLen(len(data)) > maxSearchCursorBytes {
		return "", errSearchCursorTooLarge
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func allValidUTF8(ss []string) bool {
	for _, s := range ss {
		if !utf8.ValidString(s) {
			return false
		}
	}
	return true
}

// resumeAfterSearchResultSet drops the leading values at or before
// resumeAfter. It guards against a Searcher that ignores
// SearchHints.ResumeAfter, and adds a warning when it drops a value, because
// that Searcher applied the limit from the first value.
type resumeAfterSearchResultSet struct {
	storage.SearchResultSet
	resumeAfter string
	desc        bool
	past        bool
	dropped     bool
}

func (s *resumeAfterSearchResultSet) Next() bool {
	for s.SearchResultSet.Next() {
		if s.past {
			return true
		}
		v := s.At().Value
		if (s.desc && v < s.resumeAfter) || (!s.desc && v > s.resumeAfter) {
			s.past = true
			return true
		}
		s.dropped = true
	}
	return false
}

func (s *resumeAfterSearchResultSet) Warnings() annotations.Annotations {
	ws := s.SearchResultSet.Warnings()
	if !s.dropped {
		return ws
	}
	out := annotations.New()
	out.Merge(ws)
	return out.Add(errSearchResumeIgnored)
}

func parseSearchBoolParam(r *http.Request, name string, defaultValue bool) (bool, *apiError) {
	v := r.FormValue(name)
	if v == "" {
		return defaultValue, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, &apiError{errorBadData, fmt.Errorf("invalid %s %q: must be boolean", name, v)}
	}
	return b, nil
}

// metricMetadataCacheTTL is the lifetime of a cached metric-metadata map.
// Autocomplete UIs hit /api/v1/search/metric_names with include_metadata=true
// on every keystroke; without a cache each request locks the scrape manager
// and walks every active target's metadata. The TTL is short so that operators
// who push new scrape targets see them in the search results within seconds.
const metricMetadataCacheTTL = 5 * time.Second

// metadataCacheEntry is the immutable payload stored in searchMetadataCache.
// Both fields are set together on each cache update so a reader observing a
// non-nil entry can read built and data without further synchronisation.
type metadataCacheEntry struct {
	built time.Time
	data  map[string][]scrape.MetricMetadata
}

// searchMetadataCache caches the metric metadata map produced by
// buildMetricMetadataMap for a short TTL. It is shared across all in-flight
// /api/v1/search/metric_names requests on one API instance. Reads are
// lock-free via atomic.Pointer; concurrent writers race and the last Store
// wins, which is acceptable because the underlying scrape-manager snapshot is
// idempotent.
type searchMetadataCache struct {
	entry atomic.Pointer[metadataCacheEntry]
}

// buildMetricMetadataMap snapshots metric metadata across all active targets
// into a single map keyed by metric family name. Each family holds the first
// metadata seen for every distinct type. It is intended to be called
// once per request when include_metadata=true so that per-result metadata
// lookups are O(1) and we acquire the scrape manager lock only once instead
// of once per emitted result.
//
// Results are cached on api.metaCache for metricMetadataCacheTTL so that a
// burst of autocomplete requests does not re-lock the scrape manager on every
// keystroke. Concurrent cache misses may rebuild redundantly — the alternative
// (sync/singleflight) is more complexity than the experimental endpoint
// warrants. Partial maps from a cancelled ctx are not stored in the cache.
//
// Callers must treat the returned map as read-only: on a cache hit the map
// is shared across concurrent requests, and any mutation would race with
// every other reader holding the same reference.
//
// Iteration order over active targets is non-deterministic; for a metric
// family that appears on multiple targets with the same type we keep the
// first metadata seen, matching the prior per-result fallthrough behaviour.
// Distinct types are all kept so that whether metadataForMetric finds a
// suffix match does not depend on which target was seen first. If multiple
// types allow the suffix, the first compatible metadata entry wins.
//
// The traversal aborts as soon as ctx is done so a request that the client
// has already abandoned (or one that has run past its deadline) does not
// keep accumulating per-target locks. Callers tolerate a partial map: a
// missing entry just means the result is emitted without metadata.
func (api *API) buildMetricMetadataMap(ctx context.Context) map[string][]scrape.MetricMetadata {
	if c := api.metaCache; c != nil {
		if e := c.entry.Load(); e != nil && api.now().Sub(e.built) < metricMetadataCacheTTL {
			return e.data
		}
	}

	tr := api.targetRetriever(ctx)
	if tr == nil {
		return nil
	}
	out := map[string][]scrape.MetricMetadata{}
	for _, targets := range tr.TargetsActive() {
		if ctx.Err() != nil {
			return out
		}
		for _, t := range targets {
			if ctx.Err() != nil {
				return out
			}
			for _, md := range t.ListMetadata() {
				if ctx.Err() != nil {
					return out
				}
				mds := out[md.MetricFamily]
				if !slices.ContainsFunc(mds, func(m scrape.MetricMetadata) bool { return m.Type == md.Type }) {
					out[md.MetricFamily] = append(mds, md)
				}
			}
		}
	}

	if ctx.Err() == nil && api.metaCache != nil {
		api.metaCache.entry.Store(&metadataCacheEntry{built: api.now(), data: out})
	}
	return out
}

// metadataForMetric returns the metadata of the metric family a metric name
// belongs to. An exact match on the family name wins. Otherwise the last
// suffix is stripped and the metadata is returned if the family type allows
// that suffix.
//
// A family name that already ends with _total or _info is in the Prometheus
// text style, where the series has the family name, so it is not matched for
// the same suffix again: x_total_total is not a series of the x_total family.
// This follows isSeriesPartOfFamily in scrape/scrape.go.
func metadataForMetric(metaMap map[string][]scrape.MetricMetadata, name string) (scrape.MetricMetadata, bool) {
	if mds := metaMap[name]; len(mds) > 0 {
		return mds[0], true
	}
	i := strings.LastIndexByte(name, '_')
	if i < 0 {
		return scrape.MetricMetadata{}, false
	}
	family, suffix := name[:i], name[i:]
	if (suffix == "_total" || suffix == "_info") && strings.HasSuffix(family, suffix) {
		return scrape.MetricMetadata{}, false
	}
	for _, md := range metaMap[family] {
		if typeAllowsSuffix(md.Type, suffix) {
			return md, true
		}
	}
	return scrape.MetricMetadata{}, false
}

// typeAllowsSuffix reports whether series of a metric family with the given
// type can be named with the given suffix. It follows isSeriesPartOfFamily in
// scrape/scrape.go (see #17900) and additionally accepts _sum and _count for
// gauge histograms, which is how the protobuf parser names them. The _created
// suffix is not accepted because that series holds a timestamp, not a value of
// the family type.
func typeAllowsSuffix(typ model.MetricType, suffix string) bool {
	switch suffix {
	case "_total":
		return typ == model.MetricTypeCounter
	case "_bucket":
		return typ == model.MetricTypeHistogram || typ == model.MetricTypeGaugeHistogram
	case "_sum", "_count":
		return typ == model.MetricTypeHistogram || typ == model.MetricTypeGaugeHistogram || typ == model.MetricTypeSummary
	case "_gsum", "_gcount":
		return typ == model.MetricTypeGaugeHistogram
	case "_info":
		return typ == model.MetricTypeInfo
	default:
		return false
	}
}

// sortOrdering maps sort_by and sort_dir parameters to a storage.Ordering.
func sortOrdering(sortBy, sortDir string) storage.Ordering {
	switch sortBy {
	case "score":
		return storage.OrderByScoreDesc
	case "alpha":
		if sortDir == "dsc" {
			return storage.OrderByValueDesc
		}
	}
	return storage.OrderByValueAsc
}

func searchAPIError(err error) *apiError {
	if errors.Is(err, context.DeadlineExceeded) {
		return &apiError{errorTimeout, err}
	}
	result := setUnavailStatusOnTSDBNotReady(apiFuncResult{err: returnAPIError(err)})
	return result.err
}

func (api *API) respondPreStreamSearchError(w http.ResponseWriter, err error) {
	api.respondError(w, searchAPIError(err), nil)
}

func writeStreamSearchError(nw *ndjsonWriter, err error) {
	apiErr := searchAPIError(err)
	_ = nw.writeLine(searchErrorResponse{Status: "error", ErrorType: apiErr.typ.str, Error: apiErr.err.Error()})
}

func writeStreamInternalError(nw *ndjsonWriter, err error) {
	_ = nw.writeLine(searchErrorResponse{Status: "error", ErrorType: errorInternal.str, Error: err.Error()})
}

// streamContextDone reports whether ctx is done, ending the stream with a timeout
// record on deadline expiry and writing nothing for a canceled request.
func streamContextDone(ctx context.Context, nw *ndjsonWriter) bool {
	err := ctx.Err()
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeStreamSearchError(nw, err)
	}
	return true
}

func searchWarnings(rs storage.SearchResultSet) []string {
	var warnings []string
	for _, w := range rs.Warnings() {
		warnings = append(warnings, w.Error())
	}
	return warnings
}

// searchResultStreamer is generic because each endpoint streams a distinct result record type.
// The batching and has_more logic is shared.
type searchResultStreamer[T any] struct {
	rs        storage.SearchResultSet
	limit     int
	batchSize int
	emitted   int
	hasMore   bool
	lastValue string
	toResult  func(storage.SearchResult) T
}

func (s *searchResultStreamer[T]) nextBatch() ([]T, error) {
	if s.hasMore {
		return nil, nil
	}
	capacity := s.batchSize
	if s.limit > 0 {
		capacity = min(capacity, s.limit-s.emitted)
	}
	batch := make([]T, 0, capacity)
	for len(batch) < s.batchSize {
		if s.limit > 0 && s.emitted >= s.limit {
			if s.rs.Next() {
				s.hasMore = true
			}
			return batch, s.rs.Err()
		}
		if !s.rs.Next() {
			return batch, s.rs.Err()
		}
		s.emitted++
		r := s.rs.At()
		s.lastValue = r.Value
		batch = append(batch, s.toResult(r))
	}
	return batch, nil
}

// streamSearchResults streams rs to w. A non-nil cursor is the search to
// resume in next_cursor when the limit truncates the results.
func streamSearchResults[T any](ctx context.Context, api *API, w http.ResponseWriter, rs storage.SearchResultSet, sp searchParams, cursor *searchCursor, toResult func(storage.SearchResult) T) {
	defer func() { _ = rs.Close() }()

	streamer := &searchResultStreamer[T]{
		rs:        rs,
		limit:     sp.limit,
		batchSize: sp.batchSize,
		toResult:  toResult,
	}

	firstBatch, firstErr := streamer.nextBatch()
	if err := ctx.Err(); errors.Is(err, context.DeadlineExceeded) {
		api.respondPreStreamSearchError(w, err)
		return
	}
	// A non-nil firstErr with zero results means the underlying iterator
	// could not produce anything; respond with the standard JSON error so
	// clients see a well-formed failure. When firstErr arrives alongside
	// partial results (e.g. one matcher-set succeeded and another failed,
	// fitting in the first batch), we open the stream so the partial data
	// is not lost — the in-band error line below signals the failure.
	if firstErr != nil && len(firstBatch) == 0 {
		api.respondPreStreamSearchError(w, firstErr)
		return
	}
	// Sort warnings so the order is deterministic on the wire and the
	// trailer dedup against trailerWarnings below is order-independent.
	// annotations.Annotations is map-backed.
	firstWarnings := searchWarnings(rs)
	slices.Sort(firstWarnings)

	nw, err := newNDJSONWriter(w)
	if err != nil {
		api.respondError(w, &apiError{errorInternal, err}, nil)
		return
	}

	// The range warning goes in the first batch only, not in the trailer. A
	// stream can end with an error line or an abrupt EOF and no trailer, but
	// the client still has results from the defaulted range. The trailer
	// carries only storage warnings that appear during iteration, and the
	// range is known before iteration starts. The range warning is not part
	// of firstWarnings, because the trailer dedup below compares against the
	// storage warnings only.
	batchWarnings := firstWarnings
	if sp.rangeWarning != nil {
		batchWarnings = append([]string{sp.rangeWarning.Error()}, firstWarnings...)
		slices.Sort(batchWarnings)
	}

	// Always emit a first batch line so warnings are observable before any
	// trailer or error line, even when there are no results.
	if writeErr := nw.writeLine(searchBatch[T]{Results: firstBatch, Warnings: batchWarnings}); writeErr != nil {
		writeStreamInternalError(nw, writeErr)
		return
	}

	if firstErr != nil {
		writeStreamSearchError(nw, firstErr)
		return
	}

	if len(firstBatch) == 0 {
		_ = nw.writeLine(searchTrailer{Status: "success", HasMore: streamer.hasMore, Returned: streamer.emitted})
		return
	}

	for {
		// Stop pulling from storage as soon as the client goes away.
		// Without this check, an abandoned request keeps iterating the
		// underlying SearchResultSet (which may itself be doing real I/O).
		if streamContextDone(ctx, nw) {
			return
		}
		batch, err := streamer.nextBatch()
		if streamContextDone(ctx, nw) {
			return
		}
		if len(batch) > 0 {
			if writeErr := nw.writeLine(searchBatch[T]{Results: batch}); writeErr != nil {
				writeStreamInternalError(nw, writeErr)
				return
			}
		}
		if err != nil {
			writeStreamSearchError(nw, err)
			return
		}
		if len(batch) == 0 {
			break
		}
	}

	// Re-snapshot warnings after iteration: a Searcher may emit new warnings
	// while the merge tree is drained (e.g. a secondary querier whose error
	// becomes a warning at exhaustion). Dedup against the first batch so we
	// don't echo warnings the client has already received. Sort to match
	// firstWarnings' canonical order.
	trailerWarnings := searchWarnings(rs)
	slices.Sort(trailerWarnings)
	if slices.Equal(trailerWarnings, firstWarnings) {
		trailerWarnings = nil
	}
	trailer := searchTrailer{Status: "success", HasMore: streamer.hasMore, Returned: streamer.emitted, Warnings: trailerWarnings}
	if streamer.hasMore && cursor != nil {
		next, err := encodeSearchCursor(*cursor, streamer.lastValue)
		if err != nil {
			trailer.Warnings = append(trailer.Warnings, err.Error())
		} else {
			trailer.NextCursor = next
		}
	}
	_ = nw.writeLine(trailer)
}

// searchLabelValues retrieves label values using the Searcher interface.
// For multiple matcher sets the per-set results are merged via the storage
// helper, which handles deduplication, max-score collapse, and ordering.
// Each per-set sub-query is wrapped in a lazy SearchResultSet so the merge
// tree can short-circuit on limit without paying construction cost for
// branches it never pulls from.
func searchLabelValues(ctx context.Context, searcher storage.Searcher, name string, matcherSets [][]*labels.Matcher, hints *storage.SearchHints) storage.SearchResultSet {
	if len(matcherSets) > 1 {
		sets := make([]storage.SearchResultSet, 0, len(matcherSets))
		for _, matchers := range matcherSets {
			sets = append(sets, storage.NewLazySearchResultSet(func() storage.SearchResultSet {
				return searcher.SearchLabelValues(ctx, name, hints, matchers...)
			}))
		}
		return storage.MergeSearchResultSets(sets, hints)
	}

	var matchers []*labels.Matcher
	if len(matcherSets) == 1 {
		matchers = matcherSets[0]
	}
	return searcher.SearchLabelValues(ctx, name, hints, matchers...)
}

// searchLabelNames retrieves label names using the Searcher interface.
// For multiple matcher sets the per-set results are merged via the storage
// helper, which handles deduplication, max-score collapse, and ordering.
// Each per-set sub-query is wrapped in a lazy SearchResultSet so the merge
// tree can short-circuit on limit without paying construction cost for
// branches it never pulls from.
func searchLabelNames(ctx context.Context, searcher storage.Searcher, matcherSets [][]*labels.Matcher, hints *storage.SearchHints) storage.SearchResultSet {
	if len(matcherSets) > 1 {
		sets := make([]storage.SearchResultSet, 0, len(matcherSets))
		for _, matchers := range matcherSets {
			sets = append(sets, storage.NewLazySearchResultSet(func() storage.SearchResultSet {
				return searcher.SearchLabelNames(ctx, hints, matchers...)
			}))
		}
		return storage.MergeSearchResultSets(sets, hints)
	}

	var matchers []*labels.Matcher
	if len(matcherSets) == 1 {
		matchers = matcherSets[0]
	}
	return searcher.SearchLabelNames(ctx, hints, matchers...)
}

// buildSearchFilter builds a Filter for the given search terms and fuzzy settings.
// When multiple search terms are given, results matching any term are accepted (OR logic).
// Empty search terms are skipped. Returns nil when no usable search terms remain.
// For case-insensitive search, the query is lowercased here and the chain is wrapped
// with caseFoldingFilter so values are lowercased once at the top of the chain.
// When the chain contains an expensive matcher (subsequence, or Jaro-Winkler with a
// non-zero threshold) it is wrapped with memoizingFilter so values that reach the
// chain multiple times in one search (e.g. once per TSDB block) are scored once.
// Substring-only chains skip the memo: substring scoring is already O(L) and
// the cache lookup would only add overhead.
func buildSearchFilter(searches []string, fuzzThreshold int, fuzzAlg string, caseSensitive bool) storage.Filter {
	terms := make([]string, 0, len(searches))
	for _, s := range searches {
		if s == "" {
			continue
		}
		if !caseSensitive {
			s = strings.ToLower(s)
		}
		terms = append(terms, s)
	}
	if len(terms) == 0 {
		return nil
	}
	filters := make([]storage.Filter, 0, len(terms))
	for _, s := range terms {
		filters = append(filters, newSearchTermFilter(s, fuzzThreshold, fuzzAlg))
	}
	var combined storage.Filter
	if len(filters) == 1 {
		combined = filters[0]
	} else {
		combined = newOrSearchesFilter(filters...)
	}
	return wrapSearchFilter(combined, fuzzThreshold, fuzzAlg, caseSensitive)
}

// buildSearchExprFilter compiles a search_expr expression. Positive terms use
// the same filter as a search[] term. Negated terms use a literal substring
// match, because a fuzzy match would also exclude values that do not contain
// the term. Compile ignores the score of a negated term, so the negated filter
// does not compute one. The case folding and memoization rules of
// buildSearchFilter apply.
func buildSearchExprFilter(expr searchexpr.Expr, fuzzThreshold int, fuzzAlg string, caseSensitive bool) (storage.Filter, error) {
	filter, err := searchexpr.Compile(expr, func(term string, negated bool) (storage.Filter, error) {
		if !caseSensitive {
			term = strings.ToLower(term)
		}
		if negated {
			return &containsFilter{query: term}, nil
		}
		return newSearchTermFilter(term, fuzzThreshold, fuzzAlg), nil
	})
	if err != nil {
		return nil, err
	}
	return wrapSearchFilter(filter, fuzzThreshold, fuzzAlg, caseSensitive), nil
}

// newSearchTermFilter returns the filter for one search term. The term must
// already be lowercased for a case-insensitive search.
func newSearchTermFilter(term string, fuzzThreshold int, fuzzAlg string) storage.Filter {
	threshold := float64(fuzzThreshold) / 100.0
	if fuzzAlg == "subsequence" {
		return NewSubsequenceFilter(term, threshold)
	}
	// Jaro-Winkler: substring OR Jaro-Winkler fuzzy.
	var fuzzyFilter *FuzzyFilter
	if fuzzThreshold > 0 {
		fuzzyFilter = NewFuzzyFilter(term, threshold)
	}
	return &orFilter{
		substringFilter: NewSubstringFilter(term),
		fuzzyFilter:     fuzzyFilter,
	}
}

// wrapSearchFilter adds the case folding and memoization wrappers that
// buildSearchFilter documents.
func wrapSearchFilter(filter storage.Filter, fuzzThreshold int, fuzzAlg string, caseSensitive bool) storage.Filter {
	if !caseSensitive {
		filter = newCaseFoldingFilter(filter)
	}
	if filterChainHasExpensiveScoring(fuzzThreshold, fuzzAlg) {
		filter = newMemoizingFilter(filter)
	}
	return filter
}

// filterChainHasExpensiveScoring reports whether the search filter chain built
// by buildSearchFilter or buildSearchExprFilter will exercise a non-trivial
// scoring path that justifies memoization across blocks.
func filterChainHasExpensiveScoring(fuzzThreshold int, fuzzAlg string) bool {
	if fuzzAlg == "subsequence" {
		return true
	}
	// Jaro-Winkler is only constructed when fuzzThreshold > 0; below that the
	// chain is substring-only and memoization is not worth its overhead.
	return fuzzThreshold > 0
}

// searchRequest holds the common objects prepared by newSearchRequest for a search request.
type searchRequest struct {
	sp       searchParams
	hints    *storage.SearchHints
	searcher storage.Searcher
	q        storage.Querier
	// cursor is the search that next_cursor resumes, or nil when the
	// ordering has no cursor. Handlers set the endpoint-specific fields.
	cursor *searchCursor
}

// resumeResults wraps rs with the cursor backstop when the request resumes
// a previous page.
func (req *searchRequest) resumeResults(rs storage.SearchResultSet) storage.SearchResultSet {
	if req.sp.resumeAfter == "" {
		return rs
	}
	return &resumeAfterSearchResultSet{
		SearchResultSet: rs,
		resumeAfter:     req.sp.resumeAfter,
		desc:            req.hints.OrderBy == storage.OrderByValueDesc,
	}
}

// newSearchRequest handles the setup shared by all search endpoints: CORS headers,
// feature-gate checks, form parsing, common parameter parsing, sort_by
// validation, querier acquisition, and search hint construction. On success a
// non-nil searchRequest is returned and the caller must defer req.q.Close(). On
// failure the error has already been written to w and nil is returned.
func (api *API) newSearchRequest(w http.ResponseWriter, r *http.Request, endpoint string) *searchRequest {
	httputil.SetCORS(w, api.CORSOrigin, r)

	if !api.enableSearch {
		api.respondError(w, &apiError{errorUnavailable, errors.New("search API disabled")}, nil)
		return nil
	}

	if api.isAgent {
		api.respondError(w, &apiError{errorExec, errors.New("unavailable with Prometheus Agent")}, nil)
		return nil
	}

	if err := r.ParseForm(); err != nil {
		api.respondError(w, &apiError{errorBadData, fmt.Errorf("error parsing form values: %w", err)}, nil)
		return nil
	}

	var cursor *searchCursor
	if _, ok := r.Form["cursor"]; ok {
		c, err := decodeSearchCursor(r.Form, endpoint)
		if err != nil {
			api.respondError(w, &apiError{errorBadData, err}, nil)
			return nil
		}
		// The handlers and parseSearchParams read r.Form, so replacing it
		// gives the cursor the same validation as a fresh request.
		r.Form = c.formValues()
		cursor = c
	}

	sp, apiErr := api.parseSearchParams(r)
	if apiErr != nil {
		if cursor != nil {
			apiErr = &apiError{errorBadData, fmt.Errorf("invalid cursor: %w", apiErr.err)}
		}
		api.respondError(w, apiErr, nil)
		return nil
	}
	if cursor != nil {
		sp.start, sp.end = timestamp.Time(cursor.Start), timestamp.Time(cursor.End)
		// formValues omits start and end, so the parser reports a default
		// range that this request does not use.
		sp.rangeWarning = nil
		if sp.end.Before(sp.start) {
			api.respondError(w, &apiError{errorBadData, errors.New("invalid cursor: end timestamp must not be before start timestamp")}, nil)
			return nil
		}
		sp.resumeAfter = cursor.ResumeAfter
	}

	if sp.sortBy != "" && sp.sortBy != "alpha" && sp.sortBy != "score" {
		api.respondError(w, &apiError{errorBadData, fmt.Errorf("invalid sort_by %q for %s: must be \"alpha\" or \"score\"", sp.sortBy, endpoint)}, nil)
		return nil
	}

	var filter storage.Filter
	if sp.searchExpr != nil {
		var err error
		filter, err = buildSearchExprFilter(sp.searchExpr, sp.fuzzThreshold, sp.fuzzAlg, sp.caseSensitive)
		if err != nil {
			api.respondError(w, &apiError{errorBadData, fmt.Errorf("invalid search_expr: %w", err)}, nil)
			return nil
		}
	} else {
		filter = buildSearchFilter(sp.searches, sp.fuzzThreshold, sp.fuzzAlg, sp.caseSensitive)
	}

	q, err := api.Queryable.Querier(timestamp.FromTime(sp.start), timestamp.FromTime(sp.end))
	if err != nil {
		api.respondPreStreamSearchError(w, err)
		return nil
	}

	searcher, ok := q.(storage.Searcher)
	if !ok {
		_ = q.Close()
		api.respondError(w, &apiError{errorUnavailable, errors.New("search not supported by storage")}, nil)
		return nil
	}

	hints := &storage.SearchHints{
		Filter: filter,
		Limit:  searchHintsLimit(sp.limit), // Fetch one extra to detect has_more (with saturation guard).
	}
	hints.OrderBy = sortOrdering(sp.sortBy, sp.sortDir)
	hints.ResumeAfter = sp.resumeAfter

	req := &searchRequest{sp: sp, hints: hints, searcher: searcher, q: q}
	if hints.OrderBy != storage.OrderByScoreDesc {
		req.cursor = &searchCursor{
			Version:       searchCursorVersion,
			Endpoint:      endpoint,
			Match:         r.Form["match[]"],
			Search:        sp.searches,
			SearchExpr:    r.FormValue("search_expr"),
			FuzzThreshold: sp.fuzzThreshold,
			FuzzAlg:       sp.fuzzAlg,
			CaseSensitive: sp.caseSensitive,
			SortDir:       sp.sortDir,
			IncludeScore:  sp.includeScore,
			Start:         timestamp.FromTime(sp.start),
			End:           timestamp.FromTime(sp.end),
			Limit:         sp.limit,
			BatchSize:     sp.batchSize,
		}
	}
	return req
}

// searchMetricNames handles GET/POST /api/v1/search/metric_names.
func (api *API) searchMetricNames(w http.ResponseWriter, r *http.Request) {
	req := api.newSearchRequest(w, r, "metric_names")
	if req == nil {
		return
	}
	defer req.q.Close()

	includeMetadata, apiErr := parseSearchBoolParam(r, "include_metadata", false)
	if apiErr != nil {
		api.respondError(w, apiErr, nil)
		return
	}

	ctx := r.Context()

	// metaMap is built lazily on the first metadata lookup so a search that
	// returns zero results never pays the scrape-manager lock + map-build
	// cost. The streamer drives toResult from a single goroutine, so the
	// captured flag does not need a lock.
	var (
		metaMap     map[string][]scrape.MetricMetadata
		metaMapDone bool
	)

	if req.cursor != nil {
		req.cursor.IncludeMetadata = includeMetadata
	}
	searchResults := req.resumeResults(searchLabelValues(ctx, req.searcher, labels.MetricName, req.sp.matcherSets, req.hints))
	streamSearchResults(ctx, api, w, searchResults, req.sp, req.cursor, func(sr storage.SearchResult) searchMetricNameResult {
		result := searchMetricNameResult{Name: sr.Value}
		if req.sp.includeScore {
			score := sr.Score
			result.Score = &score
		}
		if includeMetadata {
			if !metaMapDone {
				metaMap = api.buildMetricMetadataMap(ctx)
				metaMapDone = true
			}
			if md, ok := metadataForMetric(metaMap, sr.Value); ok {
				result.Type = string(md.Type)
				result.Help = md.Help
				result.Unit = md.Unit
			}
		}
		return result
	})
}

// searchLabelNames handles GET/POST /api/v1/search/label_names.
func (api *API) searchLabelNames(w http.ResponseWriter, r *http.Request) {
	req := api.newSearchRequest(w, r, "label_names")
	if req == nil {
		return
	}
	defer req.q.Close()

	ctx := r.Context()
	searchResults := req.resumeResults(searchLabelNames(ctx, req.searcher, req.sp.matcherSets, req.hints))
	streamSearchResults(ctx, api, w, searchResults, req.sp, req.cursor, func(sr storage.SearchResult) searchLabelNameResult {
		result := searchLabelNameResult{Name: sr.Value}
		if req.sp.includeScore {
			score := sr.Score
			result.Score = &score
		}
		return result
	})
}

// searchLabelValues handles GET/POST /api/v1/search/label_values.
func (api *API) searchLabelValues(w http.ResponseWriter, r *http.Request) {
	req := api.newSearchRequest(w, r, "label_values")
	if req == nil {
		return
	}
	defer req.q.Close()

	labelName := r.FormValue("label")
	if labelName == "" {
		api.respondError(w, &apiError{errorBadData, errors.New("missing required parameter \"label\"")}, nil)
		return
	}

	if req.cursor != nil {
		req.cursor.Label = labelName
	}
	ctx := r.Context()
	searchResults := req.resumeResults(searchLabelValues(ctx, req.searcher, labelName, req.sp.matcherSets, req.hints))
	streamSearchResults(ctx, api, w, searchResults, req.sp, req.cursor, func(sr storage.SearchResult) searchLabelValueResult {
		result := searchLabelValueResult{Value: sr.Value}
		if req.sp.includeScore {
			score := sr.Score
			result.Score = &score
		}
		return result
	})
}
