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

package promql_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	config_util "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/storage"
	promremote "github.com/prometheus/prometheus/storage/remote"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/teststorage"
)

// The tests of info's narrowing of its first argument compare a query's run with narrowing to its run with the cap set
// to 0, which turns narrowing off, as info ran before it.

// infoPushdownTestMaxSeries is the cap of the runs with narrowing but those setting their own, above the info series
// their lookups match, so that the tests don't depend on the default.
const infoPushdownTestMaxSeries = 10

// infoPushdownTestLoad has targets a and c with node="X", and b with node="Y". Target d has node="X" only in its first
// minutes, so that a lookup over too narrow or shifted a range misses it, dropping d where the query reaches back.
const infoPushdownTestLoad = `
load 1m
	metric{instance="a", job="1"} 0+1x10
	metric{instance="b", job="1"} 0+1x10
	metric{instance="c", job="2"} 0+1x10
	metric{instance="d", job="2"} 0+1x10
	build_info{instance="a", job="1", version="1"} 1x10
	target_info{instance="a", job="1", node="X"} 1x10
	target_info{instance="b", job="1", node="Y"} 1x10
	target_info{instance="c", job="2", node="X"} 1x10
	target_info{instance="d", job="2", node="X"} 1x2
	target_info{instance="d", job="2", node="Y"} _x3 1x7
`

func newInfoPushdownTestEngine(t *testing.T, delayedNameRemoval bool) *promql.Engine {
	return promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
		MaxSamples:               promqltest.DefaultMaxSamplesPerQuery,
		Timeout:                  10 * time.Second,
		NoStepSubqueryIntervalFn: func(int64) int64 { return time.Minute.Milliseconds() },
		EnableAtModifier:         true,
		EnableNegativeOffset:     true,
		EnableDelayedNameRemoval: delayedNameRemoval,
		Parser:                   parser.NewParser(promqltest.TestParserOpts),
	})
}

// infoQuery is a query run as an instant query at start if step is 0, otherwise as a range query.
type infoQuery struct {
	expr       string
	start, end time.Time
	step       time.Duration
}

func instantInfoQuery(expr string, ts time.Duration) infoQuery {
	return infoQuery{expr: expr, start: time.Unix(0, 0).Add(ts)}
}

func rangeInfoQuery(expr string, start, end, step time.Duration) infoQuery {
	return infoQuery{expr: expr, start: time.Unix(0, 0).Add(start), end: time.Unix(0, 0).Add(end), step: step}
}

// execInfoQuery runs q with the cap set to maxSeries.
func execInfoQuery(t *testing.T, engine *promql.Engine, queryable storage.Queryable, q infoQuery, maxSeries int) *promql.Result {
	t.Helper()
	defer promql.SetInfoPushdownMaxSeries(maxSeries)()
	var (
		qry promql.Query
		err error
	)
	if q.step == 0 {
		qry, err = engine.NewInstantQuery(t.Context(), queryable, nil, q.expr, q.start)
	} else {
		qry, err = engine.NewRangeQuery(t.Context(), queryable, nil, q.expr, q.start, q.end, q.step)
	}
	require.NoError(t, err)
	t.Cleanup(qry.Close)
	return qry.Exec(t.Context())
}

// requireSameInfoResult requires got to have want's value, or fail with its error.
func requireSameInfoResult(t *testing.T, want, got *promql.Result) {
	t.Helper()
	if want.Err != nil {
		require.EqualError(t, got.Err, want.Err.Error())
		return
	}
	require.NoError(t, got.Err)
	require.Equal(t, sortedInfoResult(want), sortedInfoResult(got))
}

// sortedInfoResult returns res's value as a string, its series sorted by labels, as info returns them in no order.
func sortedInfoResult(res *promql.Result) string {
	switch v := res.Value.(type) {
	case promql.Vector:
		v = slices.Clone(v)
		slices.SortFunc(v, func(a, b promql.Sample) int { return labels.Compare(a.Metric, b.Metric) })
		return v.String()
	case promql.Matrix:
		v = slices.Clone(v)
		slices.SortFunc(v, func(a, b promql.Series) int { return labels.Compare(a.Metric, b.Metric) })
		return v.String()
	}
	return res.Value.String()
}

func resultWarnings(res *promql.Result) []string {
	warnings, _ := res.Warnings.AsStrings("", 0, 0)
	return warnings
}

// recordedSelect is a Select made through a selectRecorder.
type recordedSelect struct {
	matchers []string // Sorted, as the lookup's data matchers come from a map.
	hints    storage.SelectHints
}

func (s recordedSelect) has(matcher string) bool {
	return slices.Contains(s.matchers, matcher)
}

// isLookup reports whether s is info's lookup of the info series, the only select naming its match-alls.
func (s recordedSelect) isLookup() bool {
	return s.has(`instance=~".*"`) && s.has(`job=~".*"`)
}

func (s recordedSelect) String() string {
	return "{" + strings.Join(s.matchers, ", ") + "}"
}

func selectsOf(selects []recordedSelect, name string) []recordedSelect {
	var of []recordedSelect
	for _, s := range selects {
		if s.has(`__name__="` + name + `"`) {
			of = append(of, s)
		}
	}
	return of
}

// selectRecorder records the Selects made through its queriers, and lets a test replace the series set one returns.
type selectRecorder struct {
	storage.Queryable
	selects []recordedSelect
	// replace, if set, returns the series set to return for sel, made under ctx, given set, the queryable's.
	replace func(ctx context.Context, sel recordedSelect, set storage.SeriesSet) storage.SeriesSet
}

// take returns the selects recorded since the last take.
func (r *selectRecorder) take() []recordedSelect {
	selects := r.selects
	r.selects = nil
	return selects
}

func (r *selectRecorder) Querier(mint, maxt int64) (storage.Querier, error) {
	querier, err := r.Queryable.Querier(mint, maxt)
	if err != nil {
		return nil, err
	}
	return &recordingQuerier{Querier: querier, r: r}, nil
}

type recordingQuerier struct {
	storage.Querier
	r *selectRecorder
}

func (q *recordingQuerier) Select(ctx context.Context, sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	sel := recordedSelect{}
	for _, m := range matchers {
		sel.matchers = append(sel.matchers, m.String())
	}
	slices.Sort(sel.matchers)
	if hints != nil {
		sel.hints = *hints
	}
	q.r.selects = append(q.r.selects, sel)
	set := q.Querier.Select(ctx, sortSeries, hints, matchers...)
	if q.r.replace != nil {
		return q.r.replace(ctx, sel, set)
	}
	return set
}

// warningSeriesSet adds a warning to a series set's.
type warningSeriesSet struct {
	storage.SeriesSet
	warning error
}

func (s warningSeriesSet) Warnings() annotations.Annotations {
	ws := s.SeriesSet.Warnings()
	return ws.Add(s.warning)
}

// TestEngine_InfoPushdownNarrowsSelects checks that an eligible info call's first argument is selected with the job
// and instance values of the info series its data label selector matches, which info's lookup selects with the hints
// of the select that it replaces, as labels only, and which the join selects again, and that the answer is info's
// without narrowing. The cases are the shapes of the lookup's range, all reaching d's node="X" but the first two.
func TestEngine_InfoPushdownNarrowsSelects(t *testing.T) {
	recorder := &selectRecorder{Queryable: promqltest.LoadedStorage(t, infoPushdownTestLoad)}
	engine := newInfoPushdownTestEngine(t, true)
	withD := []string{`instance=~"a|c|d"`, `job=~"1|2"`}

	for _, tc := range []struct {
		name  string
		query infoQuery
		// lookupMatchers, if set, are the exact matchers expected on the lookup select; otherwise isLookup() is checked.
		lookupMatchers []string
		// pushed are the matchers the first argument's select gets besides its own.
		pushed []string
	}{
		{
			name:   "vector selector",
			query:  instantInfoQuery(`info(metric, {node="X"})`, 10*time.Minute),
			pushed: []string{`instance=~"a|c"`, `job=~"1|2"`},
		},
		{
			name:   "range function",
			query:  instantInfoQuery(`info(rate(metric[2m]), {node="X"})`, 10*time.Minute),
			pushed: []string{`instance=~"a|c"`, `job=~"1|2"`},
		},
		{
			name:   "first_over_time",
			query:  instantInfoQuery(`info(first_over_time(metric[2m]), {node="X"})`, 10*time.Minute),
			pushed: []string{`instance=~"a|c"`, `job=~"1|2"`},
		},
		{
			// Forwarding job="1" as a quoted regexp narrows the lookup to target a alone, pushes instance=~"a",
			// and skips redundantly pushing job="1".
			name:           "first argument naming job",
			query:          instantInfoQuery(`info(metric{job="1"}, {node="X"})`, 10*time.Minute),
			lookupMatchers: []string{`__name__="target_info"`, `instance=~".*"`, `job=~"1"`, `node="X"`},
			pushed:         []string{`instance=~"a"`},
		},
		{
			// Forwarding instance="a" as a quoted regexp narrows the lookup to target a alone, pushes job=~"1",
			// and skips redundantly pushing instance="a".
			name:           "first argument naming instance",
			query:          instantInfoQuery(`info(metric{instance="a"}, {node="X"})`, 10*time.Minute),
			lookupMatchers: []string{`__name__="target_info"`, `instance=~"a"`, `job=~".*"`, `node="X"`},
			pushed:         []string{`job=~"1"`},
		},
		{
			// Both identifying labels already have equality matchers on the base selector, so nothing extra is pushed,
			// and the lookup and the join select the same target_info series.
			name:           "first argument naming both instance and job",
			query:          instantInfoQuery(`info(metric{instance="a", job="1"}, {node="X"})`, 10*time.Minute),
			lookupMatchers: []string{`__name__="target_info"`, `instance=~"a"`, `job=~"1"`, `node="X"`},
		},
		{
			// A set-matching regex on job is forwarded to the lookup and still narrowed on the base selector.
			name:           "first argument naming job set regex",
			query:          instantInfoQuery(`info(metric{job=~"1|9"}, {node="X"})`, 10*time.Minute),
			lookupMatchers: []string{`__name__="target_info"`, `instance=~".*"`, `job=~"1|9"`, `node="X"`},
			pushed:         []string{`instance=~"a"`, `job=~"1"`},
		},
		{
			// A scanning regex on job is not forwarded to the lookup, which falls back to job=~".*".
			name:   "first argument with scanning regex on job",
			query:  instantInfoQuery(`info(metric{job=~"1.*"}, {node="X"})`, 10*time.Minute),
			pushed: []string{`instance=~"a|c"`, `job=~"1|2"`},
		},
		{
			name:   "range query",
			query:  rangeInfoQuery(`info(metric, {node="X"})`, 5*time.Minute, 10*time.Minute, time.Minute),
			pushed: withD,
		},
		{
			name:   "offset",
			query:  instantInfoQuery(`info(metric offset 7m, {node="X"})`, 10*time.Minute),
			pushed: withD,
		},
		{
			name:   "@",
			query:  instantInfoQuery(`info(metric @ 180, {node="X"})`, 10*time.Minute),
			pushed: withD,
		},
		{
			// A range query of a call with @ runs in a step-invariant evaluator, which must reach the deferred select.
			name:   "@ in a range query",
			query:  rangeInfoQuery(`info(metric @ 180, {node="X"})`, 5*time.Minute, 10*time.Minute, time.Minute),
			pushed: withD,
		},
		{
			// The subquery's evaluator's range reaches back to d's node="X", the outer evaluator's doesn't.
			name:   "subquery",
			query:  instantInfoQuery(`max_over_time(info(metric, {node="X"})[5m:1m])`, 10*time.Minute),
			pushed: withD,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := execInfoQuery(t, engine, recorder, tc.query, 0)
			unnarrowed := recorder.take()
			got := execInfoQuery(t, engine, recorder, tc.query, infoPushdownTestMaxSeries)
			selects := recorder.take()
			requireSameInfoResult(t, want, got)
			require.NotEmpty(t, sortedInfoResult(got), "an empty answer would show nothing")

			unnarrowedInfo := selectsOf(unnarrowed, "target_info")
			require.Len(t, unnarrowedInfo, 1, "one select of target_info without narrowing, in %v", unnarrowed)
			info := selectsOf(selects, "target_info")
			require.Len(t, info, 2, "target_info is selected by the lookup and again by the join, in %v", selects)
			lookup := info[0]
			if tc.lookupMatchers != nil {
				require.ElementsMatch(t, tc.lookupMatchers, lookup.matchers)
			} else {
				require.True(t, lookup.isLookup(), "the lookup names both identifying labels: %v", lookup)
			}
			require.Equal(t, "series", lookup.hints.Func, "the lookup reads labels only")
			require.Equal(t, unnarrowedInfo[0].hints, info[1].hints)

			unnarrowedBase := selectsOf(unnarrowed, "metric")
			require.Len(t, unnarrowedBase, 1)
			base := selectsOf(selects, "metric")
			require.Len(t, base, 1)
			require.ElementsMatch(t, append(slices.Clone(unnarrowedBase[0].matchers), tc.pushed...), base[0].matchers)
		})
	}
}

// TestEngine_InfoPushdownNotNarrowed checks that the info calls whose answer narrowing would change, or which it would
// gain little for, make the selects they make without narrowing, but for the lookup where info decides not to narrow
// only after it. Each case is one excluded shape.
func TestEngine_InfoPushdownNotNarrowed(t *testing.T) {
	recorder := &selectRecorder{Queryable: promqltest.LoadedStorage(t, infoPushdownTestLoad)}

	for _, tc := range []struct {
		name  string
		query string
		// disableDelayedNameRemoval has range functions drop the name right away, so that info sees empty names.
		disableDelayedNameRemoval bool
		// maxSeries, if set, is the cap in place of infoPushdownTestMaxSeries.
		maxSeries int
		// lookupWarning, if set, is added to the lookup's warnings.
		lookupWarning error
		// lookup is whether info looks up the info series before deciding not to narrow.
		lookup bool
	}{
		{
			// It matches nearly every info series, which would push their every value for little.
			name:  "presence-only filter",
			query: `info(metric, {node=~".+"})`,
		},
		{
			// info keeps the base series no info series joins, which narrowing would drop.
			name:  "filter matching the empty string",
			query: `info(metric, {node=~"X|"})`,
		},
		{
			// The output's instance isn't the selected series'.
			name:  "first argument rewriting instance",
			query: `info(label_replace(metric, "instance", "a", "instance", ".*"), {node="X"})`,
		},
		{
			// Which series topk returns depends on all the selected ones.
			name:  "aggregation as first argument",
			query: `info(topk(1, metric), {node="X"})`,
		},
		{
			// info passes the base series through as info series, joined or not.
			name:  "selector the name matchers match",
			query: `info(build_info, {__name__=~".+_info", node="X"})`,
		},
		{
			// rate's output has no name, which the name matcher matches, so info passes it through as an info series.
			name:                      "name matcher matching a range function's empty name",
			query:                     `info(rate(metric[5m]), {__name__=~"target_info|", node="X"})`,
			disableDelayedNameRemoval: true,
		},
		{
			// Of a and c's info series, the lookup reads one, and stops at the other.
			name:      "lookup over the cap",
			query:     `info(metric, {node="X"})`,
			maxSeries: 1,
			lookup:    true,
		},
		{
			// A warning, such as a secondary querier's failure, means the lookup may have missed info series.
			name:          "lookup with a warning",
			query:         `info(metric, {node="X"})`,
			lookupWarning: errors.New("lookup warning"),
			lookup:        true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newInfoPushdownTestEngine(t, !tc.disableDelayedNameRemoval)
			query := instantInfoQuery(tc.query, 10*time.Minute)
			maxSeries := infoPushdownTestMaxSeries
			if tc.maxSeries != 0 {
				maxSeries = tc.maxSeries
			}
			recorder.replace = func(_ context.Context, sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
				if tc.lookupWarning != nil && sel.isLookup() {
					return warningSeriesSet{SeriesSet: set, warning: tc.lookupWarning}
				}
				return set
			}

			want := execInfoQuery(t, engine, recorder, query, 0)
			unnarrowed := recorder.take()
			got := execInfoQuery(t, engine, recorder, query, maxSeries)
			selects := recorder.take()
			requireSameInfoResult(t, want, got)
			if tc.lookupWarning != nil {
				require.Contains(t, resultWarnings(got), tc.lookupWarning.Error())
			}

			if tc.lookup {
				require.NotEmpty(t, selects)
				require.True(t, selects[0].isLookup(), "the first select is the lookup: %v", selects)
				selects = selects[1:]
			}
			require.Equal(t, unnarrowed, selects)
		})
	}
}

// contextBoundSeriesSet ends once its context is canceled, reporting the cancellation as its error, as a remote read's
// stream does.
type contextBoundSeriesSet struct {
	storage.SeriesSet
	ctx context.Context
}

func (s contextBoundSeriesSet) Next() bool {
	return s.ctx.Err() == nil && s.SeriesSet.Next()
}

func (s contextBoundSeriesSet) Err() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	return s.SeriesSet.Err()
}

// TestEngine_InfoPushdownCancelsLookupAtCap checks that a lookup that stops at the cap cancels its select without
// reading it on, before the first argument is selected, so that a remote read's stream ends and its cancellation
// doesn't fail the query.
func TestEngine_InfoPushdownCancelsLookupAtCap(t *testing.T) {
	recorder := &selectRecorder{Queryable: promqltest.LoadedStorage(t, infoPushdownTestLoad)}
	engine := newInfoPushdownTestEngine(t, true)
	query := instantInfoQuery(`info(metric, {node="X"})`, 10*time.Minute)
	// Of a and c's info series, the lookup reads one, and stops at the other.
	const maxSeries = 1

	var (
		lookupErr            func() error // The lookup's context's Err.
		canceledAtNextSelect *bool
	)
	recorder.replace = func(ctx context.Context, sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
		switch {
		case sel.isLookup():
			lookupErr = ctx.Err
			return contextBoundSeriesSet{SeriesSet: set, ctx: ctx}
		case lookupErr != nil && canceledAtNextSelect == nil:
			canceled := lookupErr() != nil
			canceledAtNextSelect = &canceled
		}
		return set
	}

	want := execInfoQuery(t, engine, recorder, query, 0)
	got := execInfoQuery(t, engine, recorder, query, maxSeries)
	requireSameInfoResult(t, want, got)
	require.NotNil(t, lookupErr, "a lookup")
	require.NotNil(t, canceledAtNextSelect, "a select after the lookup")
	require.True(t, *canceledAtNextSelect, "the lookup was canceled by the next select")
}

// TestEngine_InfoPushdownSkipsLabelSomeInfoSeriesLack checks that an identifying label some of the info series lack
// isn't pushed, as the base series they join lack it too.
func TestEngine_InfoPushdownSkipsLabelSomeInfoSeriesLack(t *testing.T) {
	recorder := &selectRecorder{Queryable: promqltest.LoadedStorage(t, `
load 1m
	metric{job="1"} 1
	metric{instance="a", job="2"} 1
	metric{instance="b", job="3"} 1
	target_info{job="1", node="X"} 1
	target_info{instance="a", job="2", node="X"} 1
	target_info{instance="b", job="3", node="Y"} 1
`)}
	engine := newInfoPushdownTestEngine(t, true)
	query := instantInfoQuery(`info(metric, {node="X"})`, 0)

	want := execInfoQuery(t, engine, recorder, query, 0)
	recorder.take()
	got := execInfoQuery(t, engine, recorder, query, infoPushdownTestMaxSeries)
	requireSameInfoResult(t, want, got)
	require.Contains(t, sortedInfoResult(got), `{__name__="metric", job="1", node="X"}`, "the base series without instance")

	base := selectsOf(recorder.take(), "metric")
	require.Len(t, base, 1)
	require.ElementsMatch(t, []string{`__name__="metric"`, `job=~"1|2"`}, base[0].matchers)
}

// TestEngine_InfoPushdownWithoutJoinableInfoSeries checks that when no info series the data label selector matches has
// an identifying label, so none joins a base series, the first argument isn't selected, yet still evaluated.
func TestEngine_InfoPushdownWithoutJoinableInfoSeries(t *testing.T) {
	recorder := &selectRecorder{Queryable: promqltest.LoadedStorage(t, `
load 1m
	metric{instance="a", job="1"} 0+1x10
	target_info{instance="a", job="1", node="X"} 1x10
	target_info{node="W"} 1x10
`)}
	engine := newInfoPushdownTestEngine(t, true)

	for _, tc := range []struct {
		name  string
		query string
	}{
		{name: "no info series", query: `info(metric, {node="Z"})`},
		{name: "info series with neither identifying label", query: `info(metric, {node="W"})`},
		{
			// Forwarding instance="z" makes the lookup find no matching info series, skipping the base select.
			name:  "first argument with non-matching instance",
			query: `info(metric{instance="z"}, {node="X"})`,
		},
		{
			// The first argument's evaluation errors are raised as without narrowing.
			name:  "first argument failing",
			query: `info(irate(metric[3m] anchored), {node="Z"})`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := instantInfoQuery(tc.query, 10*time.Minute)
			want := execInfoQuery(t, engine, recorder, query, 0)
			recorder.take()
			got := execInfoQuery(t, engine, recorder, query, infoPushdownTestMaxSeries)
			requireSameInfoResult(t, want, got)
			require.Empty(t, selectsOf(recorder.take(), "metric"))
		})
	}
}

// TestEngine_InfoPushdownChangesOnlyWhatDroppedSeriesCause pins what narrowing changes: what only the base series it
// drops, which no info series passing the filter joins, caused without it, or the values these add to the info series'
// select, which matches the cross product of the base series' job and instance values. Each case is one such effect, or
// shows one isn't lost for the series narrowing keeps.
func TestEngine_InfoPushdownChangesOnlyWhatDroppedSeriesCause(t *testing.T) {
	for _, tc := range []struct {
		name  string
		load  string
		query infoQuery
		// unnarrowedErr is in the error the query fails with without narrowing, if set.
		unnarrowedErr string
		// narrowed is the answer with narrowing, if not the same result as without it.
		narrowed string
		// unnarrowedWarning is a warning only without narrowing, if set.
		unnarrowedWarning string
	}{
		{
			// The pair is selected for metric{instance="b"}'s job, and metric{instance="a"}'s instance.
			name: "duplicate info series through the cross product",
			load: `
load 1m
	metric{instance="a", job="1"} 1
	metric{instance="b", job="2"} 1
	target_info{instance="a", job="1", node="X"} 1
	target_info{instance="a", job="2", node="X", v="1"} 1
	target_info{instance="a", job="2", node="X", v="2"} 1
`,
			query:         instantInfoQuery(`info(metric, {node="X"})`, 0),
			unnarrowedErr: "found duplicate series for info metric",
			narrowed:      `{__name__="metric", instance="a", job="1", node="X"} => 1 @[0]`,
		},
		{
			// The pair is a's, but conflicts only after a's last sample, at 8m, where only b has one: info checks for
			// duplicates at the steps where the base has samples.
			name: "duplicate info series at a dropped series' steps",
			load: `
load 1m
	metric{instance="a", job="1"} 1 1
	metric{instance="b", job="2"} 1x9
	target_info{instance="a", job="1", node="X", v="1"} 1x9
	target_info{instance="a", job="1", node="X", v="2"} _x8 1
`,
			query:         rangeInfoQuery(`info(metric, {node="X"})`, 0, 9*time.Minute, time.Minute),
			unnarrowedErr: "found duplicate series for info metric",
			narrowed:      "{__name__=\"metric\", instance=\"a\", job=\"1\", node=\"X\"} =>\n1 @[0]\n1 @[60000]\n1 @[120000]\n1 @[180000]\n1 @[240000]\n1 @[300000]",
		},
		{
			// A kept series' duplicate fails the query either way, the same pair reported.
			name: "duplicate info series of a kept series",
			load: `
load 1m
	metric{instance="a", job="1"} 1
	target_info{instance="a", job="1", node="X", v="1"} 1
	target_info{instance="a", job="1", node="X", v="2"} 1
`,
			query:         instantInfoQuery(`info(metric, {node="X"})`, 0),
			unnarrowedErr: "found duplicate series for info metric",
		},
		{
			// Like the first case's duplicates, the histogram is selected through the cross product.
			name: "histogram-valued info series",
			load: `
load 1m
	metric{instance="a", job="1"} 1
	metric{instance="b", job="2"} 1
	metric{instance="c", job="1"} 1
	target_info{instance="a", job="1", node="X"} 1
	target_info{instance="b", job="1", node="X"} {{schema:0 sum:1 count:1}}
`,
			query:         instantInfoQuery(`info(metric, {node="X"})`, 0),
			unnarrowedErr: "this should be an info metric, with float samples",
			narrowed:      `{__name__="metric", instance="a", job="1", node="X"} => 1 @[0]`,
		},
		{
			name: "mix of floats and histograms in a dropped series",
			load: `
load 1m
	metric{instance="a", job="1"} 0+1x5
	metric{instance="b", job="1"} 0 1 2 {{schema:0 sum:1 count:1}} {{schema:0 sum:2 count:2}} {{schema:0 sum:3 count:3}}
	target_info{instance="a", job="1", node="X"} 1x5
	target_info{instance="b", job="1", node="Y"} 1x5
`,
			query:             instantInfoQuery(`info(rate(metric[5m]), {node="X"})`, 5*time.Minute),
			unnarrowedWarning: `encountered a mix of histograms and floats for metric name "metric"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testStorage := promqltest.LoadedStorage(t, tc.load)
			engine := newInfoPushdownTestEngine(t, true)

			want := execInfoQuery(t, engine, testStorage, tc.query, 0)
			got := execInfoQuery(t, engine, testStorage, tc.query, infoPushdownTestMaxSeries)
			if tc.unnarrowedErr != "" {
				require.ErrorContains(t, want.Err, tc.unnarrowedErr)
			} else {
				require.NoError(t, want.Err)
			}
			if tc.narrowed != "" {
				require.NoError(t, got.Err)
				require.Equal(t, tc.narrowed, sortedInfoResult(got))
			} else {
				requireSameInfoResult(t, want, got)
			}
			if tc.unnarrowedWarning != "" {
				require.Contains(t, strings.Join(resultWarnings(want), "\n"), tc.unnarrowedWarning)
				require.NotContains(t, strings.Join(resultWarnings(got), "\n"), tc.unnarrowedWarning)
			}
		})
	}
}

// TestEngine_InfoPushdownJoinsInfoSeriesInSelectOrder checks that info joins the info series the lookup read in the
// order of the selects they replace, one per identifying label presence pattern, job only before both, so that of two
// conflicting pairs it reports the one it reports without narrowing.
func TestEngine_InfoPushdownJoinsInfoSeriesInSelectOrder(t *testing.T) {
	// The pair with both labels is loaded first, so that storage, and the lookup, return it first.
	testStorage := promqltest.LoadedStorage(t, `
load 1m
	target_info{instance="b", job="1", node="X", v="1"} 1
	target_info{instance="b", job="1", node="X", v="2"} 1

load 1m
	metric{job="1"} 1
	metric{instance="b", job="1"} 1
	target_info{job="1", node="X", v="1"} 1
	target_info{job="1", node="X", v="2"} 1
`)
	querier, err := testStorage.Querier(0, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, querier.Close()) })
	set := querier.Select(t.Context(), false, nil, labels.MustNewMatcher(labels.MatchEqual, labels.MetricName, "target_info"))
	require.True(t, set.Next())
	require.Equal(t, "b", set.At().Labels().Get("instance"), "storage returns the pair with both labels first")

	engine := newInfoPushdownTestEngine(t, true)
	query := instantInfoQuery(`info(metric, {node="X"})`, 0)
	want := execInfoQuery(t, engine, testStorage, query, 0)
	got := execInfoQuery(t, engine, testStorage, query, infoPushdownTestMaxSeries)
	require.ErrorContains(t, want.Err, `found duplicate series for info metric: existing {__name__="target_info", job="1", node="X"`)
	requireSameInfoResult(t, want, got)
}

// hookNextSeriesSet invokes onNext on each Next call, letting tests trigger context cancellation or deadline expiry
// during lookup iteration.
type hookNextSeriesSet struct {
	storage.SeriesSet
	onNext func(storage.SeriesSet) bool
}

func (s hookNextSeriesSet) Next() bool {
	return s.onNext(s.SeriesSet)
}

// TestEngine_InfoPushdownSelectFailures checks that the deferred select's warnings and errors surface as the first
// argument's select's do without narrowing, and that the lookup's error fails the query, as narrowing by part of the
// info series would drop base series.
func TestEngine_InfoPushdownSelectFailures(t *testing.T) {
	recorder := &selectRecorder{Queryable: promqltest.LoadedStorage(t, infoPushdownTestLoad)}
	engine := newInfoPushdownTestEngine(t, true)
	query := instantInfoQuery(`info(metric, {node="X"})`, 10*time.Minute)
	errSelect := errors.New("select failed")
	errWarning := errors.New("lookup warning")

	for _, tc := range []struct {
		name string
		// replace returns the series set for a select of the first argument, or of the lookup, given set.
		replace func(sel recordedSelect, set storage.SeriesSet) storage.SeriesSet
		check   func(t *testing.T, want, got *promql.Result)
	}{
		{
			name: "first argument's select warning",
			replace: func(sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
				if !sel.has(`__name__="metric"`) {
					return set
				}
				return warningSeriesSet{SeriesSet: set, warning: errSelect}
			},
			check: func(t *testing.T, want, got *promql.Result) {
				requireSameInfoResult(t, want, got)
				require.Equal(t, resultWarnings(want), resultWarnings(got))
				require.Contains(t, resultWarnings(got), errSelect.Error())
			},
		},
		{
			name: "first argument's select error",
			replace: func(sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
				if !sel.has(`__name__="metric"`) {
					return set
				}
				return storage.ErrSeriesSet(errSelect)
			},
			check: func(t *testing.T, want, got *promql.Result) {
				require.EqualError(t, want.Err, "expanding series: "+errSelect.Error())
				requireSameInfoResult(t, want, got)
			},
		},
		{
			name: "lookup error",
			replace: func(sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
				if !sel.isLookup() {
					return set
				}
				return storage.ErrSeriesSet(errSelect)
			},
			check: func(t *testing.T, want, got *promql.Result) {
				require.NoError(t, want.Err)
				require.ErrorIs(t, got.Err, errSelect)
			},
		},
		{
			name: "lookup error preserves warnings",
			replace: func(sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
				if !sel.isLookup() {
					return set
				}
				return warningSeriesSet{SeriesSet: storage.ErrSeriesSet(errSelect), warning: errWarning}
			},
			check: func(t *testing.T, want, got *promql.Result) {
				require.NoError(t, want.Err)
				require.ErrorIs(t, got.Err, errSelect)
				require.Contains(t, resultWarnings(got), errWarning.Error())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder.replace = func(_ context.Context, sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
				return tc.replace(sel, set)
			}
			want := execInfoQuery(t, engine, recorder, query, 0)
			got := execInfoQuery(t, engine, recorder, query, infoPushdownTestMaxSeries)
			tc.check(t, want, got)
		})
	}

	t.Run("lookup canceled", func(t *testing.T) {
		defer promql.SetInfoPushdownMaxSeries(infoPushdownTestMaxSeries)()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		recorder.replace = func(_ context.Context, sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
			if !sel.isLookup() {
				return set
			}
			// Cancel inside Next while returning true so the in-loop contextDone check triggers.
			return hookNextSeriesSet{SeriesSet: set, onNext: func(inner storage.SeriesSet) bool {
				cancel()
				return inner.Next()
			}}
		}
		qry, err := engine.NewInstantQuery(ctx, recorder, nil, query.expr, query.start)
		require.NoError(t, err)
		t.Cleanup(qry.Close)
		res := qry.Exec(ctx)
		var canceled promql.ErrQueryCanceled
		require.ErrorAs(t, res.Err, &canceled)
	})

	t.Run("lookup timed out", func(t *testing.T) {
		defer promql.SetInfoPushdownMaxSeries(infoPushdownTestMaxSeries)()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
		defer cancel()
		recorder.replace = func(selCtx context.Context, sel recordedSelect, set storage.SeriesSet) storage.SeriesSet {
			if !sel.isLookup() {
				return set
			}
			// Wait for the deadline and return false with Err() == nil so the post-loop contextDone check triggers.
			return hookNextSeriesSet{SeriesSet: set, onNext: func(storage.SeriesSet) bool {
				<-selCtx.Done()
				return false
			}}
		}
		qry, err := engine.NewInstantQuery(t.Context(), recorder, nil, query.expr, query.start)
		require.NoError(t, err)
		t.Cleanup(qry.Close)
		res := qry.Exec(ctx)
		var timeout promql.ErrQueryTimeout
		require.ErrorAs(t, res.Err, &timeout)
	})
}

// TestEngine_InfoPushdownChargesLookupSeries checks that the info series the lookup reads count against the query's
// series: of a narrow non-identifying first argument and a broad filter, up to the cap it charges them all, and past
// it, those it read including the overflow probe, and in both cases those of the join's own select; forwarding
// instance= avoids reading unrelated info series; and a query maxSeries limit caps or skips the speculative lookup so
// it neither falsely fails narrow queries nor disables selective pushdowns.
func TestEngine_InfoPushdownChargesLookupSeries(t *testing.T) {
	testStorage := promqltest.LoadedStorage(t, `
load 1m
	metric{instance="a", job="1", route="only-a"} 1
	metric{instance="b", job="1", route="other"} 1
	metric{instance="c", job="1", route="other"} 1
	metric{instance="d", job="1", route="other"} 1
	metric{instance="e", job="1", route="other"} 1
	metric{instance="f", job="2", route="other"} 1
	target_info{instance="a", job="1", node="X"} 1
	target_info{instance="b", job="1", node="X"} 1
	target_info{instance="c", job="1", node="X"} 1
	target_info{instance="d", job="1", node="X"} 1
	target_info{instance="e", job="1", node="X"} 1
	target_info{instance="f", job="2", node="Y"} 1
`)

	for _, tc := range []struct {
		name           string
		expr           string
		maxSeries      int
		queryMaxSeries uint64
		// series are those charged: the lookup's (including its +1 overflow probe when over cap), the base series, and
		// those of the join's own select.
		series int64
	}{
		{
			name:      "without narrowing",
			expr:      `info(metric{route="only-a"}, {node="X"})`,
			maxSeries: 0,
			series:    2,
		},
		{
			name:      "under the cap",
			expr:      `info(metric{route="only-a"}, {node="X"})`,
			maxSeries: infoPushdownTestMaxSeries,
			series:    5 + 1 + 1,
		},
		{
			name:      "over the cap",
			expr:      `info(metric{route="only-a"}, {node="X"})`,
			maxSeries: 3,
			series:    4 + 1 + 1,
		},
		{
			// Forwarding instance="a" limits the lookup to a's target_info alone.
			name:      "first argument naming instance",
			expr:      `info(metric{instance="a"}, {node="X"})`,
			maxSeries: infoPushdownTestMaxSeries,
			series:    1 + 1 + 1,
		},
		{
			// Remaining budget of 3 yields budgetCap == 0, so the speculative lookup is skipped instead of tripping
			// ErrTooManySeries.
			name:           "tight query limit skips speculative lookup",
			expr:           `info(metric{route="only-a"}, {node="X"})`,
			maxSeries:      infoPushdownTestMaxSeries,
			queryMaxSeries: 3,
			series:         2,
		},
		{
			// Remaining budget of 7 yields budgetCap == 2, so the lookup stops after 3 series (within half the budget)
			// and leaves room for the 2-series base + join.
			name:           "moderate query limit caps speculative lookup",
			expr:           `info(metric{route="only-a"}, {node="X"})`,
			maxSeries:      infoPushdownTestMaxSeries,
			queryMaxSeries: 7,
			series:         3 + 1 + 1,
		},
		{
			// Without pushdown all 6 metric series would exceed limit 5; with budgetCap == 1 the selective node="Y"
			// lookup reads 1 target_info and narrows metric to 1.
			name:           "moderate query limit still narrows selective filter",
			expr:           `info(metric, {node="Y"})`,
			maxSeries:      infoPushdownTestMaxSeries,
			queryMaxSeries: 5,
			series:         1 + 1 + 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer promql.SetInfoPushdownMaxSeries(tc.maxSeries)()
			engine := newQueryCostEngine(t)
			engine.SetQueryLimits(tc.queryMaxSeries, 0, 0)
			qry, err := engine.NewInstantQuery(t.Context(), testStorage, nil, tc.expr, time.Unix(0, 0))
			require.NoError(t, err)
			t.Cleanup(qry.Close)
			require.NoError(t, qry.Exec(t.Context()).Err)
			require.Equal(t, tc.series, qry.Stats().Samples.TotalSeries)
		})
	}
}

// failingSelectQueryable fails the selects fail matches on their first Next, as a remote read does that gets an error.
// Unlike selectRecorder, it's safe for a merge querier's concurrent selects.
type failingSelectQueryable struct {
	storage.Queryable
	fail func(sel recordedSelect) bool
	err  error
}

func (q failingSelectQueryable) Querier(mint, maxt int64) (storage.Querier, error) {
	querier, err := q.Queryable.Querier(mint, maxt)
	if err != nil {
		return nil, err
	}
	return failingSelectQuerier{Querier: querier, q: q}, nil
}

type failingSelectQuerier struct {
	storage.Querier
	q failingSelectQueryable
}

func (q failingSelectQuerier) Select(ctx context.Context, sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	sel := recordedSelect{}
	for _, m := range matchers {
		sel.matchers = append(sel.matchers, m.String())
	}
	if q.q.fail(sel) {
		return storage.ErrSeriesSet(q.q.err)
	}
	return q.Querier.Select(ctx, sortSeries, hints, matchers...)
}

// secondaryTestStorage is a fanout's secondary storage, querying queryable, through a merge querier if merged, as
// remote storage wraps each endpoint's querier, which makes two layers of secondary querier.
type secondaryTestStorage struct {
	storage.Storage
	queryable storage.Queryable
	merged    bool
}

func (s secondaryTestStorage) Querier(mint, maxt int64) (storage.Querier, error) {
	querier, err := s.queryable.Querier(mint, maxt)
	if err != nil {
		return nil, err
	}
	if s.merged {
		return storage.NewMergeQuerier(nil, []storage.Querier{querier}, storage.ChainedSeriesMerge), nil
	}
	return querier, nil
}

func infoResultSeries(t *testing.T, res *promql.Result) []string {
	t.Helper()
	require.NoError(t, res.Err)
	vec, err := res.Vector()
	require.NoError(t, err)
	series := make([]string, 0, len(vec))
	for _, s := range vec {
		series = append(series, s.Metric.String())
	}
	slices.Sort(series)
	return series
}

// TestEngine_InfoPushdownWithSecondaryStorage checks info's narrowing over a fanout with a secondary storage, as
// cmd/prometheus wires remote read. A secondary querier turns a select's failure into a warning. Of the selects made
// before any is read, the first one read reads them all, and if one fails, empties the others, as it does the selects
// made after: so a lookup failing where info's own selects wouldn't costs the query the secondary's series. Which select
// the warning goes to differs by wiring, and so whether info narrows, but not the answer. The targets with node="X"
// are p, on the primary, and s, on the secondary.
func TestEngine_InfoPushdownWithSecondaryStorage(t *testing.T) {
	primary := promqltest.LoadedStorage(t, `
load 1m
	a{instance="p", job="1"} 1
	a{instance="q", job="1"} 1
	b{instance="p", job="1"} 1
	target_info{instance="p", job="1", node="X"} 1
	target_info{instance="q", job="1", node="Y"} 1
`)
	secondary := promqltest.LoadedStorage(t, `
load 1m
	a{instance="s", job="1"} 1
	b{instance="s", job="1"} 1
	target_info{instance="s", job="1", node="X"} 1
`)
	errSecondary := errors.New("secondary failed")
	failNone := func(recordedSelect) bool { return false }
	failLookup := recordedSelect.isLookup
	// The narrowed select of a names a pushed instance.
	failNarrowed := func(sel recordedSelect) bool {
		return sel.has(`__name__="a"`) && slices.ContainsFunc(sel.matchers, func(m string) bool {
			return strings.HasPrefix(m, `instance=~`) && m != `instance=~".*"`
		})
	}
	var (
		a  = []string{`{__name__="a", instance="p", job="1", node="X"}`}
		as = []string{`{__name__="a", instance="s", job="1", node="X"}`}
		b  = []string{`{__name__="b", instance="p", job="1"}`}
		bs = []string{`{__name__="b", instance="s", job="1"}`}
	)

	for _, tc := range []struct {
		name  string
		query string
		fail  func(sel recordedSelect) bool
		want  []string
		// warns is whether the secondary's failure is reported.
		warns bool
	}{
		{
			name:  "no failure",
			query: `info(a, {node="X"})`,
			fail:  failNone,
			want:  slices.Concat(a, as),
		},
		{
			// The secondary's other selects come after the failure, so they return nothing.
			name:  "lookup failing",
			query: `info(a, {node="X"})`,
			fail:  failLookup,
			want:  a,
			warns: true,
		},
		{
			// b's select is made, and on two layers read, with the lookup's, so it returns nothing either.
			name:  "lookup failing before another select",
			query: `info(a, {node="X"}) or b`,
			fail:  failLookup,
			want:  slices.Concat(a, b),
			warns: true,
		},
		{
			// b's select is read before the lookup's is made, so only the lookup fails.
			name:  "lookup failing after another select",
			query: `b or info(a, {node="X"})`,
			fail:  failLookup,
			want:  slices.Concat(a, as, b, bs),
			warns: true,
		},
		{
			// The narrowed select is made after the others were read, so it fails alone.
			name:  "narrowed select failing",
			query: `info(a, {node="X"}) or b`,
			fail:  failNarrowed,
			want:  slices.Concat(a, b, bs),
			warns: true,
		},
	} {
		for _, merged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/merged=%t", tc.name, merged), func(t *testing.T) {
				fanout := storage.NewFanout(promslog.NewNopLogger(), primary, secondaryTestStorage{
					queryable: failingSelectQueryable{Queryable: secondary, fail: tc.fail, err: errSecondary},
					merged:    merged,
				})
				engine := newInfoPushdownTestEngine(t, true)
				got := execInfoQuery(t, engine, fanout, instantInfoQuery(tc.query, 0), infoPushdownTestMaxSeries)
				require.Equal(t, slices.Sorted(slices.Values(tc.want)), infoResultSeries(t, got))
				if tc.warns {
					require.Equal(t, []string{errSecondary.Error()}, resultWarnings(got))
				} else {
					require.Empty(t, resultWarnings(got))
				}
			})
		}
	}
}

// newRemoteReadTestQueryable returns a queryable reading remote over remote read, with externalLabels as this
// server's, remoteExternalLabels as the remote's, and requiredMatchers gating selects to the remote.
func newRemoteReadTestQueryable(t *testing.T, remote storage.SampleAndChunkQueryable, externalLabels, remoteExternalLabels labels.Labels, requiredMatchers []*labels.Matcher) storage.Queryable {
	handler := promremote.NewReadHandler(nil, nil, remote, func() config.Config {
		return config.Config{GlobalConfig: config.GlobalConfig{ExternalLabels: remoteExternalLabels}}
	}, 1e6, 1, 1048576)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	client, err := promremote.NewReadClient("test", &promremote.ClientConfig{
		URL:              &config_util.URL{URL: u},
		Timeout:          model.Duration(10 * time.Second),
		ChunkedReadLimit: config.DefaultChunkedReadLimit,
	})
	require.NoError(t, err)
	return promremote.NewSampleAndChunkQueryableClient(client, externalLabels, requiredMatchers, true, func() (int64, error) { return 0, nil })
}

// TestEngine_InfoPushdownWithRemoteRead checks info's narrowing over remote read, where external labels named job and
// required_matchers make the remote's answer depend on which labels and matcher types a select uses. With this
// server's external labels, remote read adds an equality matcher for each one a select doesn't name, and strips the
// label from the series. With the remote's, the remote adds its labels to the series lacking them, but matches its own
// data by a regexp matcher, such as the pushed ones; similarly, required_matchers only admit selects carrying matching
// equality matchers.
func TestEngine_InfoPushdownWithRemoteRead(t *testing.T) {
	// Enough info series that the remote's stream outlasts what the client buffers, about 8KiB, so that reading it on
	// after its context is canceled reads the canceled connection.
	var manyInfoSeries strings.Builder
	for i := range 300 {
		fmt.Fprintf(&manyInfoSeries, "\ttarget_info{instance=\"%d\", job=\"1\", node=\"X\"} 1\n", i)
	}

	for _, tc := range []struct {
		name string
		// query defaults to info(metric, {node="X"}).
		query                                string
		local, remote                        string
		externalLabels, remoteExternalLabels labels.Labels
		requiredMatchers                     []*labels.Matcher
		// maxSeries, if set, is the cap in place of infoPushdownTestMaxSeries.
		maxSeries int
		// want, if set, is the expected answer for the unnarrowed query.
		want []string
		// narrowed is the answer with narrowing, if not the same as without it.
		narrowed []string
	}{
		{
			// The lookup names job, as info's own selects do, so that it finds the remote's info series, rather than
			// none with job="ext".
			name: "external label, base series local",
			local: `
load 1m
	metric{instance="a", job="1"} 1
`,
			remote: `
load 1m
	target_info{instance="a", job="1", node="X"} 1
`,
			externalLabels: labels.FromStrings("job", "ext"),
		},
		{
			// Without narrowing, the base select doesn't name job, so it selects the remote's series with job="ext",
			// whose label is stripped, and which then joins none of its info series. The narrowed one names job.
			name: "external label, base series remote",
			remote: `
load 1m
	metric{instance="a", job="1"} 1
	metric{instance="b", job="ext"} 1
	target_info{instance="a", job="1", node="X"} 1
	target_info{instance="b", job="ext", node="X"} 1
`,
			externalLabels: labels.FromStrings("job", "ext"),
			narrowed: []string{
				`{__name__="metric", instance="a", job="1", node="X"}`,
				`{__name__="metric", instance="b", job="ext", node="X"}`,
			},
		},
		{
			// The base series carries job="v" only from the remote's external labels, so the pushed job=~"v" doesn't
			// match it in the remote's data.
			name: "remote's external label",
			local: `
load 1m
	target_info{instance="a", job="v", node="X"} 1
`,
			remote: `
load 1m
	metric{instance="a"} 1
`,
			remoteExternalLabels: labels.FromStrings("job", "v"),
			narrowed:             []string{},
		},
		{
			// Forwarded equality matchers use quoted regexps so a remote with external job="svc" does not rewrite the
			// lookup's job matcher to job="" and exclude a stored target_info, and IPv6 brackets are matched literally.
			name:  "remote's external label, stored info series with identifying matchers",
			query: `info(metric{instance="[::1]:9100", job="svc"}, {node="X"})`,
			local: `
load 1m
	metric{instance="[::1]:9100", job="svc"} 1
`,
			remote: `
load 1m
	target_info{instance="[::1]:9100", job="svc", node="X"} 1
`,
			remoteExternalLabels: labels.FromStrings("job", "svc"),
			want: []string{
				`{__name__="metric", instance="[::1]:9100", job="svc", node="X"}`,
			},
		},
		{
			// Pushed single-value matchers stay regexps (job=~"svc"), so they do not newly satisfy remote_read's
			// required_matchers and admit remote series that the original selector excluded.
			name: "required matchers not satisfied by pushed matchers",
			local: `
load 1m
	metric{instance="a", job="svc", src="local"} 1
	target_info{instance="a", job="svc", node="X"} 1
`,
			remote: `
load 1m
	metric{instance="a", job="svc", src="remote"} 1
`,
			requiredMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "svc")},
			want: []string{
				`{__name__="metric", instance="a", job="svc", node="X", src="local"}`,
			},
		},
		{
			// When the original selector satisfies required_matchers, the narrowed base select keeps the original
			// equality matcher and continues to read from the remote.
			name:  "required matchers satisfied by original selector",
			query: `info(metric{job="svc"}, {node="X"})`,
			local: `
load 1m
	target_info{instance="a", job="svc", node="X"} 1
`,
			remote: `
load 1m
	metric{instance="a", job="svc"} 1
`,
			requiredMatchers: []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, "job", "svc")},
			want: []string{
				`{__name__="metric", instance="a", job="svc", node="X"}`,
			},
		},
		{
			// The lookup stops reading the remote's stream, which then reports its cancellation from Next.
			name: "lookup over the cap",
			remote: `
load 1m
	metric{instance="0", job="1"} 1
	metric{instance="1", job="1"} 1
` + manyInfoSeries.String(),
			maxSeries: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := promqltest.LoadedStorage(t, tc.local)
			remote := promqltest.LoadedStorage(t, tc.remote)
			fanout := storage.NewFanout(promslog.NewNopLogger(), local, secondaryTestStorage{
				queryable: newRemoteReadTestQueryable(t, remote, tc.externalLabels, tc.remoteExternalLabels, tc.requiredMatchers),
				merged:    true,
			})
			engine := newInfoPushdownTestEngine(t, true)
			expr := tc.query
			if expr == "" {
				expr = `info(metric, {node="X"})`
			}
			query := instantInfoQuery(expr, 0)
			maxSeries := infoPushdownTestMaxSeries
			if tc.maxSeries != 0 {
				maxSeries = tc.maxSeries
			}

			want := infoResultSeries(t, execInfoQuery(t, engine, fanout, query, 0))
			got := infoResultSeries(t, execInfoQuery(t, engine, fanout, query, maxSeries))
			if tc.want != nil {
				require.Equal(t, tc.want, want)
			}
			if tc.narrowed == nil {
				require.NotEmpty(t, want)
				require.Equal(t, want, got)
				return
			}
			require.NotEqual(t, want, tc.narrowed, "the answer without narrowing differs")
			require.Equal(t, tc.narrowed, got)
		})
	}
}

type recordedBlockSelect struct {
	isHead     bool
	sortSeries bool
	sel        recordedSelect
}

type blockSelectRecorder struct {
	mu      sync.Mutex
	selects []recordedBlockSelect
}

func (r *blockSelectRecorder) take() []recordedBlockSelect {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.selects
	r.selects = nil
	return out
}

func (r *blockSelectRecorder) wrap(br tsdb.BlockReader, q storage.Querier) storage.Querier {
	_, isHead := br.(*tsdb.RangeHead)
	return &blockRecordingQuerier{Querier: q, r: r, isHead: isHead}
}

type blockRecordingQuerier struct {
	storage.Querier
	r      *blockSelectRecorder
	isHead bool
}

func (q *blockRecordingQuerier) Select(ctx context.Context, sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
	sel := recordedSelect{}
	for _, m := range matchers {
		sel.matchers = append(sel.matchers, m.String())
	}
	slices.Sort(sel.matchers)
	if hints != nil {
		sel.hints = *hints
	}
	q.r.mu.Lock()
	q.r.selects = append(q.r.selects, recordedBlockSelect{
		isHead:     q.isHead,
		sortSeries: sortSeries,
		sel:        sel,
	})
	q.r.mu.Unlock()
	return q.Querier.Select(ctx, sortSeries, hints, matchers...)
}

// TestEngine_InfoPushdownWithCompactedBlock verifies that when TSDB merges head
// and a compacted block, info()'s lookup uses bounded unsorted merge: it skips
// sorting head postings, skips compacted blocks on head overflow, vertically
// merges block and head chunks when under the cap, and preserves Fanout
// secondary semantics.
func TestEngine_InfoPushdownWithCompactedBlock(t *testing.T) {
	const (
		start    = int64(0)
		mid      = int64(60 * 60 * 1000)
		end      = int64(2 * 60 * 60 * 1000)
		interval = int64(60 * 1000)
		step     = 10 * time.Minute
	)

	var blockRec blockSelectRecorder
	stor := teststorage.New(t, func(opts *tsdb.Options) {
		opts.BlockQuerierFunc = func(br tsdb.BlockReader, mint, maxt int64) (storage.Querier, error) {
			q, err := tsdb.NewBlockQuerier(br, mint, maxt)
			if err != nil {
				return nil, err
			}
			return blockRec.wrap(br, q), nil
		}
	})

	// Five targets in cluster="c1" so a cap of 2 overflows in the head alone:
	// - t0 (node="X", canary="true") spans both compacted block and head.
	// - t1 (node="X") exists only in the compacted block (first hour).
	// - t2..t5 (node="Y") exist in both block and head to push head count past cap=2.
	type targetSpec struct {
		instance, job, node string
		canary              bool
		blockOnly           bool
	}
	specs := []targetSpec{
		{instance: "t0", job: "svc", node: "X", canary: true},
		{instance: "t1", job: "svc", node: "X", blockOnly: true},
		{instance: "t2", job: "svc", node: "Y"},
		{instance: "t3", job: "svc", node: "Y"},
		{instance: "t4", job: "svc", node: "Y"},
		{instance: "t5", job: "svc", node: "Y"},
	}
	for ts := start; ts <= end; ts += interval {
		app := stor.AppenderV2(t.Context())
		for _, sp := range specs {
			if sp.blockOnly && ts >= mid {
				continue
			}
			infoLset := labels.FromStrings(
				"__name__", "target_info",
				"instance", sp.instance,
				"job", sp.job,
				"cluster", "c1",
				"node", sp.node,
			)
			_, err := app.Append(0, infoLset, 0, ts, 1, nil, nil, storage.AOptions{})
			require.NoError(t, err)

			metricLbls := []string{
				"__name__", "metric",
				"instance", sp.instance,
				"job", sp.job,
			}
			if sp.canary {
				metricLbls = append(metricLbls, "canary", "true")
			}
			_, err = app.Append(0, labels.FromStrings(metricLbls...), 0, ts, float64(ts/interval), nil, nil, storage.AOptions{})
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}
	stor.ForceHeadMMap()
	// Compact the first hour into a persistent block so queries over [start, end]
	// merge head and block queriers.
	require.NoError(t, stor.CompactHead(tsdb.NewRangeHead(stor.Head(), start, mid-1)))

	engine := newInfoPushdownTestEngine(t, true)
	rangeQ := func(expr string) infoQuery {
		return rangeInfoQuery(expr, time.Duration(start), time.Duration(end)*time.Millisecond, step)
	}

	t.Run("broad non-identifying lookup overflows head without sorting head or querying block", func(t *testing.T) {
		query := rangeQ(`info(rate(metric{canary="true"}[2m]), {cluster="c1"})`)
		want := execInfoQuery(t, engine, stor, query, 0)
		blockRec.take()

		got := execInfoQuery(t, engine, stor, query, 2)
		sels := blockRec.take()
		requireSameInfoResult(t, want, got)
		require.NotEmpty(t, sortedInfoResult(got))

		var headLookups, blockLookups []recordedBlockSelect
		for _, s := range sels {
			if s.sel.isLookup() {
				if s.isHead {
					headLookups = append(headLookups, s)
				} else {
					blockLookups = append(blockLookups, s)
				}
			}
		}
		require.Len(t, headLookups, 1, "head should serve the lookup once")
		require.False(t, headLookups[0].sortSeries, "head lookup must not request sorted series")
		require.Empty(t, blockLookups, "compacted block must be skipped once head overflows the cap")
	})

	t.Run("selective lookup under cap merges compacted block and head chunks without head sort", func(t *testing.T) {
		// node="X" matches 2 targets: t0 spans block+head and t1 is block-only.
		query := rangeQ(`info(rate(metric[2m]), {node="X"})`)
		want := execInfoQuery(t, engine, stor, query, 0)
		blockRec.take()

		got := execInfoQuery(t, engine, stor, query, 10)
		sels := blockRec.take()
		requireSameInfoResult(t, want, got)

		// Confirm both the block-only target (t1) and the spanning target (t0)
		// produced enriched samples across the full range.
		mat, err := got.Matrix()
		require.NoError(t, err)
		require.Len(t, mat, 2)

		var headInfo, blockInfo []recordedBlockSelect
		for _, s := range sels {
			if s.sel.has(`__name__="target_info"`) {
				if s.isHead {
					headInfo = append(headInfo, s)
				} else {
					blockInfo = append(blockInfo, s)
				}
			}
		}
		require.Len(t, headInfo, 2, "target_info selected by the lookup and the join on head")
		require.Len(t, blockInfo, 2, "target_info selected by the lookup and the join on block")
		require.True(t, headInfo[0].sel.isLookup())
		require.True(t, blockInfo[0].sel.isLookup())
		require.Equal(t, "series", headInfo[0].sel.hints.Func, "head lookup reads labels only")
		require.Equal(t, "series", blockInfo[0].sel.hints.Func, "block lookup reads labels only")
		require.False(t, headInfo[0].sortSeries, "head lookup under cap must not request sorted series")
		require.False(t, blockInfo[0].sortSeries, "block lookup under cap must not request sorted series")
	})

	t.Run("fanout with multi-block primary overflow preserves secondary semantics", func(t *testing.T) {
		secondary := promqltest.LoadedStorage(t, `
load 10m
	metric{instance="s", job="svc", canary="true"} 1x12
	other{instance="s", job="svc"} 1x12
	target_info{instance="s", job="svc", cluster="c1"} 1x12
`)
		errSecondary := errors.New("secondary failed")
		query := rangeQ(`info(metric{canary="true"}, {cluster="c1"}) or other`)

		for _, failLookup := range []bool{false, true} {
			t.Run(fmt.Sprintf("failLookup=%t", failLookup), func(t *testing.T) {
				fanout := storage.NewFanout(promslog.NewNopLogger(), stor, secondaryTestStorage{
					queryable: failingSelectQueryable{
						Queryable: secondary,
						fail: func(sel recordedSelect) bool {
							return failLookup && sel.isLookup()
						},
						err: errSecondary,
					},
					merged: true,
				})
				blockRec.take()
				got := execInfoQuery(t, engine, fanout, query, 2)
				sels := blockRec.take()
				require.NoError(t, got.Err)

				var headLookups, blockLookups []recordedBlockSelect
				for _, s := range sels {
					if s.sel.isLookup() {
						if s.isHead {
							headLookups = append(headLookups, s)
						} else {
							blockLookups = append(blockLookups, s)
						}
					}
				}
				require.Len(t, headLookups, 1, "head should serve the lookup once")
				require.False(t, headLookups[0].sortSeries, "head lookup under Fanout must not request sorted series")
				require.Empty(t, blockLookups, "compacted block must be skipped once head overflows the cap")

				mat, err := got.Matrix()
				require.NoError(t, err)
				gotSeries := make([]string, 0, len(mat))
				for _, s := range mat {
					gotSeries = append(gotSeries, s.Metric.String())
				}
				slices.Sort(gotSeries)

				if failLookup {
					// Secondary's lookup failure triggers its all-or-nothing check,
					// emptying both its info and sibling "other" series and warning.
					require.Equal(t, []string{
						`{__name__="metric", canary="true", cluster="c1", instance="t0", job="svc"}`,
					}, gotSeries)
					require.Equal(t, []string{errSecondary.Error()}, resultWarnings(got))
				} else {
					require.Equal(t, []string{
						`{__name__="metric", canary="true", cluster="c1", instance="s", job="svc"}`,
						`{__name__="metric", canary="true", cluster="c1", instance="t0", job="svc"}`,
						`{__name__="other", instance="s", job="svc"}`,
					}, gotSeries)
					require.Empty(t, resultWarnings(got))
				}
			})
		}
	})
}

// TestEngine_InfoPushdownWithNativeHistogramsAsClassic verifies that when
// EnableNativeHistogramsAsClassic is enabled and info() probes a synthesized
// classic histogram metric (e.g. resource_count backed by an NHCB), clearing the
// labels-only hint on the NHCB select lets conversion read samples so pushdown
// narrows the base selector instead of returning an empty result.
func TestEngine_InfoPushdownWithNativeHistogramsAsClassic(t *testing.T) {
	stor := promqltest.LoadedStorage(t, `
load 1m
	metric{instance="a", job="1"} 10
	metric{instance="b", job="2"} 20
	resource{instance="a", job="1", node="X"} {{schema:-53 sum:5 count:4 custom_values:[1 2] buckets:[1 2 1]}}
	resource{instance="b", job="2", node="Y"} {{schema:-53 sum:3 count:2 custom_values:[1 2] buckets:[0 1 1]}}
`)
	recorder := &selectRecorder{Queryable: stor}
	engine := promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
		MaxSamples:                      promqltest.DefaultMaxSamplesPerQuery,
		Timeout:                         10 * time.Second,
		EnableNativeHistogramsAsClassic: true,
		Parser:                          parser.NewParser(promqltest.TestParserOpts),
	})
	query := instantInfoQuery(`info(metric, {__name__="resource_count", node="X"})`, 0)

	want := execInfoQuery(t, engine, recorder, query, 0)
	recorder.take()
	got := execInfoQuery(t, engine, recorder, query, infoPushdownTestMaxSeries)
	selects := recorder.take()

	requireSameInfoResult(t, want, got)
	require.Equal(t, []string{`{__name__="metric", instance="a", job="1", node="X"}`}, infoResultSeries(t, got))

	base := selectsOf(selects, "metric")
	require.Len(t, base, 1)
	require.ElementsMatch(t, []string{`__name__="metric"`, `instance=~"a"`, `job=~"1"`}, base[0].matchers)

	// The lookup's classic select keeps Func="series", while the NHCB select clears
	// it so conversion can read histogram samples; the join's NHCB select keeps "info".
	classicSelects := selectsOf(selects, "resource_count")
	require.Len(t, classicSelects, 2)
	require.Equal(t, "series", classicSelects[0].hints.Func)

	nhcbSelects := selectsOf(selects, "resource")
	require.Len(t, nhcbSelects, 2)
	require.Empty(t, nhcbSelects[0].hints.Func)
	require.Equal(t, "info", nhcbSelects[1].hints.Func)
}
