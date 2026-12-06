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

package promql

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/grafana/regexp"
	"github.com/prometheus/common/model"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
)

const targetInfo = "target_info"

// identifyingLabels are the labels we consider as identifying for info metrics.
// Currently hard coded, so we don't need knowledge of individual info metrics.
var identifyingLabels = [...]string{"instance", "job"}

// infoPushdownMaxSeries is the most info series that info's lookup of the job and instance values its data label
// selector matches keeps before narrowing the first argument to them; past it, the first argument is selected whole,
// and the info series as without the lookup. Detecting overflow pulls one more series, so the lookup reads and
// charges at most infoPushdownMaxSeries+1 series while pushing at most infoPushdownMaxSeries values: up to 255, the
// pushed matchers keep TSDB's set matching, which looks up each value's postings, rather than matching every value of
// the label. 0 turns narrowing off.
var infoPushdownMaxSeries = 255

// infoPushdownRangeFunctions are the functions of a range vector that info's first argument may apply and still be
// narrowed: each is evaluated per series, keeping its labels but reserved ones, so job and instance among them.
var infoPushdownRangeFunctions = map[string]struct{}{
	"rate": {}, "irate": {}, "increase": {}, "delta": {}, "idelta": {}, "deriv": {}, "changes": {}, "resets": {},
	"avg_over_time": {}, "min_over_time": {}, "max_over_time": {}, "sum_over_time": {}, "count_over_time": {},
	"first_over_time": {}, "last_over_time": {}, "present_over_time": {}, "stddev_over_time": {}, "stdvar_over_time": {},
}

// infoFirstArgumentSelector returns the selector of first, an info call's first argument, if first is a vector
// selector, or one of infoPushdownRangeFunctions of a matrix selector, inside parentheses and step-invariant wrappers;
// otherwise nil.
func infoFirstArgumentSelector(first parser.Expr) *parser.VectorSelector {
	switch e := unwrapInfoArgument(first).(type) {
	case *parser.VectorSelector:
		return e
	case *parser.Call:
		if _, ok := infoPushdownRangeFunctions[e.Func.Name]; !ok || len(e.Args) != 1 {
			return nil
		}
		ms, ok := unwrapInfoArgument(e.Args[0]).(*parser.MatrixSelector)
		if !ok {
			return nil
		}
		vs, _ := ms.VectorSelector.(*parser.VectorSelector)
		return vs
	}
	return nil
}

func unwrapInfoArgument(e parser.Expr) parser.Expr {
	for {
		switch w := e.(type) {
		case *parser.ParenExpr:
			e = w.Expr
		case *parser.StepInvariantExpr:
			e = w.Expr
		default:
			return e
		}
	}
}

// infoPushdownSelector returns the selector of call's first argument if call is an info call whose first argument
// evalInfo may narrow to the job and instance values of the info series the data label selector matches, otherwise
// nil. Narrowing must drop only base series info drops anyway, those no such info series joins: so the data label
// selector must have a matcher not matching the empty string, without which unjoined base series are kept, and the
// first argument must map each series to one with the same job and instance, which info mustn't pass through as an
// info series. The matcher must also name values, as =~".+" matches nearly every info series, which would push
// thousands of values for little.
func infoPushdownSelector(call *parser.Call) *parser.VectorSelector {
	if infoPushdownMaxSeries <= 0 || call.Func.Name != "info" || len(call.Args) != 2 {
		return nil
	}
	vs := infoFirstArgumentSelector(call.Args[0])
	if vs == nil {
		return nil
	}
	name := ""
	for _, m := range vs.LabelMatchers {
		if m.Name == model.MetricNameLabel && m.Type == labels.MatchEqual {
			name = m.Value
		}
	}
	if name == "" {
		return nil
	}

	var nameMatchers []*labels.Matcher
	namesValues := false
	for _, m := range call.Args[1].(*parser.VectorSelector).LabelMatchers {
		if m.Name == model.MetricNameLabel {
			nameMatchers = append(nameMatchers, m)
			continue
		}
		namesValues = namesValues || matcherNamesValues(m)
	}
	if !namesValues {
		return nil
	}
	// info passes through, unjoined, the series whose name every effective name matcher matches: here the selector's,
	// or with delayed name removal off the empty one a range function's output has.
	effectiveNameMatchers := effectiveInfoNameMatchers(nameMatchers)
	if matchesAll(effectiveNameMatchers, name) || matchesAll(effectiveNameMatchers, "") {
		return nil
	}
	return vs
}

// matcherNamesValues reports whether m names a finite set of non-empty values that TSDB resolves via direct postings
// lookups rather than scanning every value of the label.
func matcherNamesValues(m *labels.Matcher) bool {
	switch m.Type {
	case labels.MatchEqual:
		return m.Value != ""
	case labels.MatchRegexp:
		return m.HasSetMatches() && !m.Matches("")
	default:
		return false
	}
}

func matchesAll(ms []*labels.Matcher, v string) bool {
	for _, m := range ms {
		if !m.Matches(v) {
			return false
		}
	}
	return true
}

// deferredSeriesSet selects a selector in an info call's first argument at its first Next, rather than in
// populateSeries, so that evalInfo can first narrow it to the job and instance values of the info series the data
// label selector matches. Read before evalInfo has handed it a context, it selects the selector's own matchers under
// the preparation context, as populateSeries would have.
type deferredSeriesSet struct {
	querier  storage.Querier
	ctx      context.Context
	hints    *storage.SelectHints
	selector *parser.VectorSelector
	extra    []*labels.Matcher
	empty    bool

	set storage.SeriesSet
}

// narrow hands the set the evaluation context and the matchers to add to its selector's, or with empty has it select
// nothing.
func (d *deferredSeriesSet) narrow(ctx context.Context, extra []*labels.Matcher, empty bool) {
	d.ctx, d.extra, d.empty = ctx, extra, empty
}

func (d *deferredSeriesSet) Next() bool {
	if d.set == nil {
		d.set = d.selectSeries()
	}
	return d.set.Next()
}

func (d *deferredSeriesSet) selectSeries() storage.SeriesSet {
	if d.empty {
		return storage.EmptySeriesSet()
	}
	matchers := d.selector.LabelMatchers
	if len(d.extra) > 0 {
		// A new slice, as the selector's own are printed for its expansion's span, and a querier may modify them.
		matchers = slices.Concat(d.selector.LabelMatchers, d.extra)
	}
	narrowed := *d.selector
	narrowed.LabelMatchers = matchers
	ctx, span := otel.Tracer("").Start(d.ctx, "querierSelect", trace.WithAttributes(
		attribute.String("selector", narrowed.String()),
		attribute.Int64("start", d.hints.Start),
		attribute.Int64("end", d.hints.End),
	))
	defer span.End()
	return d.querier.Select(ctx, false, d.hints, matchers...)
}

func (d *deferredSeriesSet) At() storage.Series {
	if d.set == nil {
		return nil
	}
	return d.set.At()
}

func (d *deferredSeriesSet) Err() error {
	if d.set == nil {
		return nil
	}
	return d.set.Err()
}

func (d *deferredSeriesSet) Warnings() annotations.Annotations {
	if d.set == nil {
		return nil
	}
	return d.set.Warnings()
}

// evalInfo implements the info PromQL function.
func (ev *evaluator) evalInfo(ctx context.Context, args parser.Expressions) (parser.Value, annotations.Annotations) {
	// Extract modifiers before evaluating the first argument: evaluating a subquery replaces it
	// with a materialized matrix selector that no longer carries the modifiers inside it.
	nodeTimestamp, offset := infoSeriesSelectTimestampAndOffset(args[0])

	// Map from data label name to matchers.
	dataLabelMatchers := map[string][]*labels.Matcher{}
	var infoNameMatchers []*labels.Matcher
	if len(args) > 1 {
		// TODO: Introduce a dedicated LabelSelector type.
		labelSelector := args[1].(*parser.VectorSelector)
		for _, m := range labelSelector.LabelMatchers {
			dataLabelMatchers[m.Name] = append(dataLabelMatchers[m.Name], m)
			if m.Name == model.MetricNameLabel {
				infoNameMatchers = append(infoNameMatchers, m)
			}
		}
	} else {
		infoNameMatchers = []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, targetInfo)}
	}
	effectiveNameMatchers := effectiveInfoNameMatchers(infoNameMatchers)
	selectHints := ev.infoSelectHints(nodeTimestamp, offset)

	var (
		annots      annotations.Annotations
		preselected []storage.Series
		reuse       bool
	)
	if vs := infoFirstArgumentSelector(args[0]); vs != nil && vs.Series == nil {
		if deferred, ok := vs.UnexpandedSeriesSet.(*deferredSeriesSet); ok {
			// Canceled by the time evalInfo returns, to end a remote read's stream the lookup stopped reading.
			lookupCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			preselected, reuse, annots = ev.narrowInfoFirstArgument(ctx, lookupCtx, cancel, deferred, dataLabelMatchers, effectiveNameMatchers, selectHints)
		}
	}

	val, ws := ev.eval(ctx, args[0])
	annots.Merge(ws)
	mat := val.(Matrix)

	// Don't try to enrich info series.
	ignoreSeries := map[uint64]struct{}{}
	for _, s := range mat {
		name := s.Metric.Get(model.MetricNameLabel)
		matchesAllMatchers := true
		for _, m := range effectiveNameMatchers {
			if !m.Matches(name) {
				matchesAllMatchers = false
				break
			}
		}
		if matchesAllMatchers {
			ignoreSeries[s.Metric.Hash()] = struct{}{}
		}
	}

	infoSeries, ws, err := ev.fetchInfoSeries(ctx, mat, ignoreSeries, dataLabelMatchers, selectHints, nodeTimestamp, offset, preselected, reuse)
	if err != nil {
		ev.error(err)
	}
	annots.Merge(ws)

	res, ws := ev.combineWithInfoSeries(ctx, mat, infoSeries, ignoreSeries, dataLabelMatchers)
	annots.Merge(ws)
	return res, annots
}

// narrowInfoFirstArgument looks up the info series that the data label, name, and direct-lookup identifying matchers
// from the first argument match, and narrows deferred, the first argument's selector, to the job and instance values
// they have, handing it evalCtx. It returns them, and whether fetchInfoSeries may take its info series from them,
// which narrowing needs too: they must have been read to the end, without warnings, as from a secondary querier that
// failed. Otherwise deferred selects its own matchers. The lookup selects under lookupCtx, a child of evalCtx canceled
// by cancel, and its error fails the query, as fetchInfoSeries' does: narrowing by part of the info series would drop
// base series.
func (ev *evaluator) narrowInfoFirstArgument(evalCtx, lookupCtx context.Context, cancel context.CancelFunc, deferred *deferredSeriesSet, dataLabelMatchers map[string][]*labels.Matcher, nameMatchers []*labels.Matcher, hints storage.SelectHints) ([]storage.Series, bool, annotations.Annotations) {
	maxSeries := infoPushdownMaxSeries
	if ev.budget != nil && ev.budget.maxSeries > 0 {
		// Keep the speculative lookup (including its +1 overflow probe) within half the remaining series budget so it
		// cannot itself trip ErrTooManySeries and leaves at least half the budget (at least 2 series for a minimal
		// base + join fallback) when it overflows.
		budgetCap := (ev.budget.maxSeries-ev.budget.series)/2 - 1
		if budgetCap <= 0 {
			deferred.narrow(evalCtx, nil, false)
			return nil, false, nil
		}
		if budgetCap < int64(maxSeries) {
			maxSeries = int(budgetCap)
		}
	}

	// Forward direct-lookup identifying matchers from the first argument so narrow queries (e.g. a single service or
	// instance) don't scan or sort every info series matching a broad data-label filter. Emit match-alls for any
	// remaining identifying labels, which fetchInfoSeries' selects always name, so that remote read adds an external
	// label's matcher here only where it adds one to those (see storage/remote's querier). TSDB ignores them.
	var (
		named [len(identifyingLabels)]bool
		exact [len(identifyingLabels)]bool
	)
	matchers := make([]*labels.Matcher, 0, len(identifyingLabels)+len(dataLabelMatchers)+len(nameMatchers))
	for _, m := range deferred.selector.LabelMatchers {
		if !matcherNamesValues(m) {
			continue
		}
		for i, name := range identifyingLabels {
			if m.Name != name {
				continue
			}
			forwarded := m
			if m.Type == labels.MatchEqual {
				exact[i] = true
				// Forward as a quoted regexp so the lookup matches fetchInfoSeries'
				// remote-read external-label and required-matcher semantics while
				// keeping TSDB's direct postings lookup via SetMatches.
				forwarded = labels.MustNewMatcher(labels.MatchRegexp, m.Name, regexp.QuoteMeta(m.Value))
			}
			matchers = append(matchers, forwarded)
			named[i] = true
			break
		}
	}
	for i, name := range identifyingLabels {
		if !named[i] {
			matchers = append(matchers, labels.MustNewMatcher(labels.MatchRegexp, name, ".*"))
		}
	}
	for name, ms := range dataLabelMatchers {
		if name != model.MetricNameLabel {
			matchers = append(matchers, ms...)
		}
	}
	matchers = append(matchers, nameMatchers...)

	set := ev.querier.Select(lookupCtx, false, &hints, matchers...)
	var series []storage.Series
	complete := true
	for set.Next() {
		if err := contextDone(lookupCtx, "expression evaluation"); err != nil {
			ev.error(errWithWarnings{err, set.Warnings()})
		}
		ev.samplesStats.IncrementSeries(1)
		ev.consumeSeries()
		if len(series) == maxSeries {
			complete = false
			break
		}
		series = append(series, set.At())
	}
	ws := set.Warnings()
	if err := contextDone(lookupCtx, "expression evaluation"); err != nil {
		ev.error(errWithWarnings{err, ws})
	}
	if err := set.Err(); err != nil {
		ev.error(errWithWarnings{err, ws})
	}
	if !complete {
		// End a stream without another Next, which would report the cancellation as an error.
		cancel()
	}
	if !complete || len(ws) > 0 {
		deferred.narrow(evalCtx, nil, false)
		return nil, false, ws
	}
	extra, empty := infoPushdownMatchers(series, exact)
	deferred.narrow(evalCtx, extra, empty)
	return series, true, ws
}

// infoPushdownMatchers returns a matcher of the values of each identifying label every one of series has, leaving out
// the series with neither label, which join no base series, and whether there are none but those. A label some lack
// isn't matched, as the base series they join lack it too, and labels marked in skip are omitted because the first
// argument already has an exact equality matcher on them.
func infoPushdownMatchers(series []storage.Series, skip [len(identifyingLabels)]bool) ([]*labels.Matcher, bool) {
	var (
		values   [len(identifyingLabels)]map[string]struct{}
		lacking  [len(identifyingLabels)]bool
		joinable bool
	)
	for _, s := range series {
		lset := s.Labels()
		var vs [len(identifyingLabels)]string
		for i, name := range identifyingLabels {
			vs[i] = lset.Get(name)
		}
		if vs == [len(identifyingLabels)]string{} {
			continue
		}
		joinable = true
		for i, v := range vs {
			if v == "" {
				lacking[i] = true
				continue
			}
			if values[i] == nil {
				values[i] = map[string]struct{}{}
			}
			values[i][v] = struct{}{}
		}
	}
	if !joinable {
		return nil, true
	}
	var matchers []*labels.Matcher
	for i, name := range identifyingLabels {
		if !lacking[i] && !skip[i] {
			// Keep regexp matchers even for single values so pushed matchers cannot newly satisfy
			// remote_read.required_matchers, while TSDB still uses direct postings lookups via SetMatches.
			matchers = append(matchers, identifyingValuesMatcher(name, values[i]))
		}
	}
	return matchers, false
}

// identifyingValuesMatcher returns a regexp matcher of the label name's values, quoted, as a value can hold regexp
// metacharacters, such as an IPv6 instance's brackets.
func identifyingValuesMatcher(name string, values map[string]struct{}) *labels.Matcher {
	var sb strings.Builder
	for i, value := range slices.Sorted(maps.Keys(values)) {
		if i > 0 {
			sb.WriteRune('|')
		}
		sb.WriteString(regexp.QuoteMeta(value))
	}
	return labels.MustNewMatcher(labels.MatchRegexp, name, sb.String())
}

// effectiveInfoNameMatchers returns the set of __name__ matchers that will
// actually be used to select info series.
// When positive matchers exist, all matchers (positive + negative) are returned.
// When only negative matchers exist, a synthetic .+_info matcher is prepended.
// When no matchers exist, a target_info equality matcher is returned.
func effectiveInfoNameMatchers(matchers []*labels.Matcher) []*labels.Matcher {
	for _, m := range matchers {
		if m.Type == labels.MatchEqual || m.Type == labels.MatchRegexp {
			// There's at least one positive matcher - return as-is.
			return matchers
		}
	}
	if len(matchers) > 0 {
		// Only negative matchers: prepend a synthetic .+_info matcher.
		return append([]*labels.Matcher{labels.MustNewMatcher(labels.MatchRegexp, model.MetricNameLabel, ".+_info")}, matchers...)
	}

	return []*labels.Matcher{labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, targetInfo)}
}

type infoSeriesReference struct {
	timestamp *int64
	offset    time.Duration
}

func (r infoSeriesReference) equal(other infoSeriesReference) bool {
	if r.timestamp == nil || other.timestamp == nil {
		return r.timestamp == nil && other.timestamp == nil &&
			durationMilliseconds(r.offset) == durationMilliseconds(other.offset)
	}
	return *r.timestamp-durationMilliseconds(r.offset) == *other.timestamp-durationMilliseconds(other.offset)
}

// infoSelectTimestampAndOffset returns the first vector-producing selector's reference and
// whether every vector-producing path has a selector with the same effective reference time.
func infoSelectTimestampAndOffset(expr parser.Expr) (nodeTimestamp *int64, offset time.Duration, uniform bool) {
	var (
		first         infoSeriesReference
		found         bool
		referenceFree bool
	)
	uniform = true

	var inspect func(parser.Expr, []parser.Node) bool
	inspect = func(expr parser.Expr, path []parser.Node) bool {
		if expr.Type() != parser.ValueTypeVector && expr.Type() != parser.ValueTypeMatrix {
			return false
		}

		if n, ok := expr.(*parser.VectorSelector); ok {
			ref := infoSeriesReference{
				timestamp: n.Timestamp,
				offset:    n.OriginalOffset,
			}
			// Enclosing subqueries shift the selector's reference time: their offsets add up until
			// an @ timestamp anchors it, making any modifiers further out irrelevant.
			for i := len(path) - 1; ref.timestamp == nil && i >= 0; i-- {
				if sq, ok := path[i].(*parser.SubqueryExpr); ok {
					ref.offset += sq.OriginalOffset
					ref.timestamp = sq.Timestamp
				}
			}

			if !found {
				first = ref
				found = true
			} else if !first.equal(ref) {
				uniform = false
			}
			return true
		}

		path = append(path, expr)
		if call, ok := expr.(*parser.Call); ok && call.Func.Name == "info" {
			// The second argument is selector syntax, but it is not evaluated as a vector.
			return inspect(call.Args[0], path)
		}

		hasSelector := false
		for child := range parser.ChildrenIter(expr) {
			childExpr, ok := child.(parser.Expr)
			if ok && inspect(childExpr, path) {
				hasSelector = true
			}
		}
		if !hasSelector {
			// Selector-free vectors use the evaluator time, which cannot be replaced by a
			// selector reference from another vector-producing path.
			referenceFree = true
		}
		return hasSelector
	}

	inspect(expr, nil)
	if !found {
		return nil, 0, false
	}
	return first.timestamp, first.offset, uniform && !referenceFree
}

// infoSeriesSelectTimestampAndOffset returns the reference used to select and
// evaluate info series. Inputs without a shared reference use the evaluation time.
func infoSeriesSelectTimestampAndOffset(expr parser.Expr) (*int64, time.Duration) {
	nodeTimestamp, offset, uniformReference := infoSelectTimestampAndOffset(expr)
	if !uniformReference {
		return nil, 0
	}
	return nodeTimestamp, offset
}

// infoSelectHints calculates the storage.SelectHints for selecting info series, given the
// shared @ timestamp and offset of the info call's first argument. nodeTimestamp is nil both
// when the first argument has no @ timestamp and when it has no single shared reference, in
// which case info series are selected across the whole query range.
func (ev *evaluator) infoSelectHints(nodeTimestamp *int64, offset time.Duration) storage.SelectHints {
	offsetMs := durationMilliseconds(offset)

	start := ev.startTimestamp
	end := ev.endTimestamp
	if nodeTimestamp != nil {
		// The timestamp on the selector overrides everything.
		start = *nodeTimestamp
		end = *nodeTimestamp
	}
	// Reduce the start by one fewer ms than the lookback delta
	// because wo want to exclude samples that are precisely the
	// lookback delta before the eval time.
	start -= durationMilliseconds(ev.lookbackDelta) - 1
	start -= offsetMs
	end -= offsetMs

	return storage.SelectHints{
		Start: start,
		End:   end,
		Step:  ev.interval,
		Func:  "info",
	}
}

// fetchInfoSeries fetches info series given matching identifying labels in mat.
// Series in ignoreSeries are not fetched.
// dataLabelMatchers may be mutated.
// With reusePreselected, it takes the info series from preselected, which narrowInfoFirstArgument read with the same
// hints, rather than selecting them again.
func (ev *evaluator) fetchInfoSeries(ctx context.Context, mat Matrix, ignoreSeries map[uint64]struct{}, dataLabelMatchers map[string][]*labels.Matcher, selectHints storage.SelectHints, atTimestamp *int64, offset time.Duration, preselected []storage.Series, reusePreselected bool) (Matrix, annotations.Annotations, error) {
	removeNameFromDataLabelMatchers := func() {
		for name, ms := range dataLabelMatchers {
			ms = slices.DeleteFunc(ms, func(m *labels.Matcher) bool {
				return m.Name == model.MetricNameLabel
			})
			if len(ms) > 0 {
				dataLabelMatchers[name] = ms
			} else {
				delete(dataLabelMatchers, name)
			}
		}
	}

	identifyingMatcherSets := infoIdentifyingMatcherSets(mat, ignoreSeries)
	if len(identifyingMatcherSets) == 0 {
		// Even when returning early, we need to remove __name__ from dataLabelMatchers
		// since it's not a data label selector (it's used to select which info metrics
		// to consider). Without this, combineWithInfoVector would incorrectly exclude
		// series when only __name__ is specified in the selector.
		removeNameFromDataLabelMatchers()
		return nil, nil, nil
	}

	var nameMatchers []*labels.Matcher
	var dataMatchers []*labels.Matcher
	for _, ms := range dataLabelMatchers {
		for _, m := range ms {
			if m.Name == model.MetricNameLabel {
				nameMatchers = append(nameMatchers, m)
				continue
			}
			dataMatchers = append(dataMatchers, m)
		}
	}
	removeNameFromDataLabelMatchers()
	effectiveNameMatchers := effectiveInfoNameMatchers(nameMatchers)

	var infoSeries []storage.Series
	var warnings annotations.Annotations
	for _, identifyingMatchers := range identifyingMatcherSets {
		matchers := make([]*labels.Matcher, 0, len(identifyingMatchers)+len(dataMatchers)+len(effectiveNameMatchers))
		matchers = append(matchers, identifyingMatchers...)
		matchers = append(matchers, dataMatchers...)
		matchers = append(matchers, effectiveNameMatchers...)

		if reusePreselected {
			// The preselected series are a superset of this select's, through the same querier, so those its matchers
			// match are the series it would return, in the order storage returns them. They're charged already.
			for _, s := range preselected {
				if matchesLabels(matchers, s.Labels()) {
					infoSeries = append(infoSeries, s)
				}
			}
			continue
		}

		infoIt := ev.querier.Select(ctx, false, &selectHints, matchers...)
		// Account for each info series in the shared query cost budget.
		series, ws, err := ev.expandSeriesSet(ctx, infoIt)
		warnings.Merge(ws)
		if err != nil {
			return nil, warnings, err
		}
		infoSeries = append(infoSeries, series...)
	}

	// Evaluate the info series at the @-pinned timestamp (when set) and shifted by the offset,
	// so enrichment reflects the info series as of the time selected by the first argument's
	// modifiers, consistently at every step, rather than the raw evaluation timestamp.
	infoMat := ev.evalSeries(ctx, infoSeries, offset, true, atTimestamp)
	return infoMat, warnings, nil
}

func matchesLabels(ms []*labels.Matcher, lset labels.Labels) bool {
	for _, m := range ms {
		if !m.Matches(lset.Get(m.Name)) {
			return false
		}
	}
	return true
}

// infoIdentifyingMatcherSets returns one disjoint storage matcher set per
// non-empty identifying-label presence pattern among non-ignored series in mat.
// Present labels match observed values; absent labels match the empty string.
func infoIdentifyingMatcherSets(mat Matrix, ignoreSeries map[uint64]struct{}) [][]*labels.Matcher {
	const (
		instanceLabelIndex = iota
		jobLabelIndex
	)
	type identifyingLabelPresence uint64
	const (
		jobPresent identifyingLabelPresence = 1 << iota
		instancePresent
	)
	presenceBits := [len(identifyingLabels)]identifyingLabelPresence{
		instanceLabelIndex: instancePresent,
		jobLabelIndex:      jobPresent,
	}

	type group [len(identifyingLabels)]map[string]struct{}
	groups := map[identifyingLabelPresence]*group{}

	for _, s := range mat {
		if _, exists := ignoreSeries[s.Metric.Hash()]; exists {
			continue
		}

		values := [len(identifyingLabels)]string{
			instanceLabelIndex: s.Metric.Get(identifyingLabels[instanceLabelIndex]),
			jobLabelIndex:      s.Metric.Get(identifyingLabels[jobLabelIndex]),
		}
		var presence identifyingLabelPresence
		if values[instanceLabelIndex] != "" {
			presence |= instancePresent
		}
		if values[jobLabelIndex] != "" {
			presence |= jobPresent
		}
		if presence == 0 {
			continue
		}

		g := groups[presence]
		if g == nil {
			g = &group{}
			groups[presence] = g
		}
		for i, value := range values {
			if value == "" {
				continue
			}
			if g[i] == nil {
				g[i] = map[string]struct{}{}
			}
			g[i][value] = struct{}{}
		}
	}

	presences := make([]identifyingLabelPresence, 0, len(groups))
	for presence := range groups {
		presences = append(presences, presence)
	}
	slices.Sort(presences)

	matcherSets := make([][]*labels.Matcher, 0, len(groups))
	for _, presence := range presences {
		g := groups[presence]
		matchers := make([]*labels.Matcher, 0, len(identifyingLabels))
		for i, name := range identifyingLabels {
			if presence&presenceBits[i] == 0 {
				matchers = append(matchers, labels.MustNewMatcher(labels.MatchEqual, name, ""))
				continue
			}

			matchers = append(matchers, identifyingValuesMatcher(name, g[i]))
		}
		matcherSets = append(matcherSets, matchers)
	}
	return matcherSets
}

// combineWithInfoSeries combines mat with select data labels from infoMat.
func (ev *evaluator) combineWithInfoSeries(ctx context.Context, mat, infoMat Matrix, ignoreSeries map[uint64]struct{}, dataLabelMatchers map[string][]*labels.Matcher) (Matrix, annotations.Annotations) {
	buf := make([]byte, 0, 1024)
	lb := labels.NewScratchBuilder(0)
	sigFunction := func(name string) func(labels.Labels) string {
		return func(lset labels.Labels) string {
			lb.Reset()
			lb.Add(model.MetricNameLabel, name)
			lset.MatchLabels(true, identifyingLabels[:]...).Range(func(l labels.Label) {
				lb.Add(l.Name, l.Value)
			})
			lb.Sort()
			return string(lb.Labels().Bytes(buf))
		}
	}

	infoMetrics := map[string]struct{}{}
	for _, is := range infoMat {
		lblMap := is.Metric.Map()
		infoMetrics[lblMap[model.MetricNameLabel]] = struct{}{}
	}
	sigfs := make(map[string]func(labels.Labels) string, len(infoMetrics))
	for name := range infoMetrics {
		sigfs[name] = sigFunction(name)
	}

	// Keep a copy of the original point slices so they can be returned to the pool.
	origMatrices := []Matrix{
		make(Matrix, len(mat)),
		make(Matrix, len(infoMat)),
	}
	copy(origMatrices[0], mat)
	copy(origMatrices[1], infoMat)

	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1
	originalNumSamples := ev.currentSamples

	// Create an output vector that is as big as the input matrix with
	// the most time series.
	biggestLen := max(len(mat), len(infoMat))
	baseVector := make(Vector, 0, len(mat))
	infoVector := make(Vector, 0, len(infoMat))
	enh := &EvalNodeHelper{
		Out: make(Vector, 0, biggestLen),
	}
	type seriesAndTimestamp struct {
		Series
		ts int64
	}
	seriess := make(map[uint64]seriesAndTimestamp, biggestLen) // Output series by series hash.
	tempNumSamples := ev.currentSamples

	// For every base series, compute signature per info metric.
	baseSigs := make(map[uint64]map[string]string, len(mat))
	for _, s := range mat {
		sigs := make(map[string]string, len(infoMetrics))
		for infoName := range infoMetrics {
			sigs[infoName] = sigfs[infoName](s.Metric)
		}
		baseSigs[s.Metric.Hash()] = sigs
	}

	infoSigs := make(map[uint64]string, len(infoMat))
	for _, s := range infoMat {
		name := s.Metric.Map()[model.MetricNameLabel]
		infoSigs[s.Metric.Hash()] = sigfs[name](s.Metric)
	}

	var warnings annotations.Annotations
	for ts := ev.startTimestamp; ts <= ev.endTimestamp; ts += ev.interval {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}

		// Reset number of samples in memory after each timestamp.
		ev.currentSamples = tempNumSamples
		// Gather input vectors for this timestamp.
		baseVector, _ = ev.gatherVector(ts, mat, baseVector, nil, nil)
		infoVector, _ = ev.gatherVector(ts, infoMat, infoVector, nil, nil)

		enh.Ts = ts
		result, err := ev.combineWithInfoVector(baseVector, infoVector, ignoreSeries, baseSigs, infoSigs, enh, dataLabelMatchers)
		if err != nil {
			ev.error(err)
		}
		enh.Out = result[:0] // Reuse result vector.

		vecNumSamples := result.TotalSamples()
		ev.currentSamples += vecNumSamples
		// When we reset currentSamples to tempNumSamples during the next iteration of the loop it also
		// needs to include the samples from the result here, as they're still in memory.
		tempNumSamples += vecNumSamples
		ev.samplesStats.UpdatePeak(ev.currentSamples)
		if ev.currentSamples > ev.maxSamples {
			ev.error(ErrTooManySamples(env))
		}

		// Add samples in result vector to output series.
		for _, sample := range result {
			h := sample.Metric.Hash()
			ss, exists := seriess[h]
			if exists {
				if ss.ts == ts { // If we've seen this output series before at this timestamp, it's a duplicate.
					ev.errorf("vector cannot contain metrics with the same labelset")
				}
				ss.ts = ts
			} else {
				ss = seriesAndTimestamp{Series{Metric: sample.Metric, DropName: sample.DropName}, ts}
			}
			addToSeries(&ss.Series, enh.Ts, sample.F, sample.H, numSteps)
			seriess[h] = ss
		}
	}

	// Reuse the original point slices.
	for _, m := range origMatrices {
		for _, s := range m {
			putFPointSlice(s.Floats)
			putHPointSlice(s.Histograms)
		}
	}
	// Assemble the output matrix. By the time we get here we know we don't have too many samples.
	numSamples := 0
	output := make(Matrix, 0, len(seriess))
	for _, ss := range seriess {
		numSamples += len(ss.Floats) + totalHPointSize(ss.Histograms)
		output = append(output, ss.Series)
	}
	ev.currentSamples = originalNumSamples + numSamples
	ev.samplesStats.UpdatePeak(ev.currentSamples)
	return output, warnings
}

// combineWithInfoVector combines base and info Vectors.
// Base series in ignoreSeries are not combined.
func (ev *evaluator) combineWithInfoVector(base, info Vector, ignoreSeries map[uint64]struct{}, baseSigs map[uint64]map[string]string, infoSigs map[uint64]string, enh *EvalNodeHelper, dataLabelMatchers map[string][]*labels.Matcher) (Vector, error) {
	if len(base) == 0 {
		return nil, nil // Short-circuit: nothing is going to match.
	}

	// All samples from the info Vector hashed by the matching label/values.
	if enh.rightStrSigs == nil {
		enh.rightStrSigs = make(map[string]Sample, len(enh.Out))
	} else {
		clear(enh.rightStrSigs)
	}

	for _, s := range info {
		if s.H != nil {
			ev.error(errors.New("info sample should be float"))
		}
		// We encode original info sample timestamps via the float value.
		origT := int64(s.F)

		sig := infoSigs[s.Metric.Hash()]
		if existing, exists := enh.rightStrSigs[sig]; exists {
			// We encode original info sample timestamps via the float value.
			existingOrigT := int64(existing.F)
			switch {
			case existingOrigT > origT:
				// Keep the other info sample, since it's newer.
			case existingOrigT < origT:
				// Keep this info sample, since it's newer.
				enh.rightStrSigs[sig] = s
			default:
				// The two info samples have the same timestamp - conflict.
				ev.errorf("found duplicate series for info metric: existing %s @ %d, new %s @ %d",
					existing.Metric.String(), existingOrigT, s.Metric.String(), origT)
			}
		} else {
			enh.rightStrSigs[sig] = s
		}
	}

	for _, bs := range base {
		hash := bs.Metric.Hash()

		if _, exists := ignoreSeries[hash]; exists {
			// This series should not be enriched with info metric data labels.
			enh.Out = append(enh.Out, Sample{
				Metric:   bs.Metric,
				F:        bs.F,
				H:        bs.H,
				DropName: bs.DropName,
			})
			continue
		}

		baseLabels := bs.Metric.Map()
		enh.resetBuilder(labels.Labels{})

		// For every info metric name, try to find an info series with the same signature.
		seenInfoMetrics := map[string]struct{}{}
		for infoName, sig := range baseSigs[hash] {
			is, exists := enh.rightStrSigs[sig]
			if !exists {
				continue
			}
			if _, exists := seenInfoMetrics[infoName]; exists {
				continue
			}

			err := is.Metric.Validate(func(l labels.Label) error {
				if schema.IsMetadataLabel(l.Name) {
					return nil
				}
				if _, exists := dataLabelMatchers[l.Name]; len(dataLabelMatchers) > 0 && !exists {
					// Not among the specified data label matchers.
					return nil
				}

				if v := enh.lb.Get(l.Name); v != "" && v != l.Value {
					return fmt.Errorf("conflicting label: %s", l.Name)
				}
				if _, exists := baseLabels[l.Name]; exists {
					// Skip labels already on the base metric.
					return nil
				}

				enh.lb.Set(l.Name, l.Value)
				return nil
			})
			if err != nil {
				return nil, err
			}
			seenInfoMetrics[infoName] = struct{}{}
		}

		infoLbls := enh.lb.Labels()
		if len(seenInfoMetrics) == 0 {
			// No info series matched this base series. If there's at least one data
			// label matcher not matching the empty string, we have to ignore this
			// series as there are no matching info series.
			allMatchersMatchEmpty := true
			for _, ms := range dataLabelMatchers {
				for _, m := range ms {
					if !m.Matches("") {
						allMatchersMatchEmpty = false
						break
					}
				}
			}
			if !allMatchersMatchEmpty {
				continue
			}
		}

		enh.resetBuilder(bs.Metric)
		infoLbls.Range(func(l labels.Label) {
			enh.lb.Set(l.Name, l.Value)
		})

		enh.Out = append(enh.Out, Sample{
			Metric:   enh.lb.Labels(),
			F:        bs.F,
			H:        bs.H,
			DropName: bs.DropName,
		})
	}
	return enh.Out, nil
}
