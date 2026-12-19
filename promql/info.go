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
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/grafana/regexp"
	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/model/histogram"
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

// evalInfo implements the info PromQL function.
func (ev *evaluator) evalInfo(ctx context.Context, args parser.Expressions) (parser.Value, annotations.Annotations) {
	// Extract modifiers before evaluating the first argument: evaluating a subquery replaces it
	// with a materialized matrix selector that no longer carries the modifiers inside it.
	nodeTimestamp, offset := infoSeriesSelectTimestampAndOffset(args[0])

	val, annots := ev.eval(ctx, args[0])
	mat := val.(Matrix)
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

	// Don't try to enrich info series.
	effectiveNameMatchers := effectiveInfoNameMatchers(infoNameMatchers)
	var ignoreSeries []bool
	for bi, s := range mat {
		name := s.Metric.Get(model.MetricNameLabel)
		matchesAllMatchers := true
		for _, m := range effectiveNameMatchers {
			if !m.Matches(name) {
				matchesAllMatchers = false
				break
			}
		}
		if matchesAllMatchers {
			if ignoreSeries == nil {
				ignoreSeries = make([]bool, len(mat))
			}
			ignoreSeries[bi] = true
		}
	}

	selectHints := ev.infoSelectHints(nodeTimestamp, offset)
	infoSeries, ws, err := ev.fetchInfoSeries(ctx, mat, ignoreSeries, dataLabelMatchers, selectHints, nodeTimestamp, offset)
	if err != nil {
		ev.error(err)
	}
	annots.Merge(ws)

	res, ws := ev.combineWithInfoSeries(ctx, mat, infoSeries, ignoreSeries, dataLabelMatchers)
	annots.Merge(ws)
	return res, annots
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
func (ev *evaluator) fetchInfoSeries(ctx context.Context, mat Matrix, ignoreSeries []bool, dataLabelMatchers map[string][]*labels.Matcher, selectHints storage.SelectHints, atTimestamp *int64, offset time.Duration) (Matrix, annotations.Annotations, error) {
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

// infoIdentifyingMatcherSets returns one disjoint storage matcher set per
// non-empty identifying-label presence pattern among non-ignored series in mat.
// Present labels match observed values; absent labels match the empty string.
func infoIdentifyingMatcherSets(mat Matrix, ignoreSeries []bool) [][]*labels.Matcher {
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

	for bi, s := range mat {
		if len(ignoreSeries) > 0 && ignoreSeries[bi] {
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

			values := make([]string, 0, len(g[i]))
			for value := range g[i] {
				values = append(values, value)
			}
			slices.Sort(values)

			var sb strings.Builder
			for i, value := range values {
				if i > 0 {
					sb.WriteRune('|')
				}
				sb.WriteString(regexp.QuoteMeta(value))
			}
			matchers = append(matchers, labels.MustNewMatcher(labels.MatchRegexp, name, sb.String()))
		}
		matcherSets = append(matcherSets, matchers)
	}
	return matcherSets
}

// hashIndex maps 64-bit hashes to dense int32 indices with a lazy overflow map for
// rare 64-bit hash collisions, avoiding per-entry slice allocations in the common case.
type hashIndex struct {
	primary  map[uint64]int32
	overflow map[uint64][]int32
}

func newHashIndex(sizeHint int) hashIndex {
	if sizeHint > 0 {
		return hashIndex{primary: make(map[uint64]int32, sizeHint)}
	}
	return hashIndex{primary: make(map[uint64]int32)}
}

func (hi *hashIndex) find(h uint64, match func(int32) bool) (int32, bool) {
	idx, ok := hi.primary[h]
	if !ok {
		return -1, false
	}
	if match(idx) {
		return idx, true
	}
	for _, oidx := range hi.overflow[h] {
		if match(oidx) {
			return oidx, true
		}
	}
	return -1, false
}

func (hi *hashIndex) insert(h uint64, idx int32) {
	if _, exists := hi.primary[h]; !exists {
		hi.primary[h] = idx
		return
	}
	if hi.overflow == nil {
		hi.overflow = make(map[uint64][]int32)
	}
	hi.overflow[h] = append(hi.overflow[h], idx)
}

// infoJoinIndex holds precomputed target ordinals, contiguous slot mappings, and filtered candidate data labels
// for joining mat with infoMat across evaluation steps. A slot identifies a (target, info metric name) pair:
// different names are complementary for a target and contribute data labels together, while series with the
// same target and name share a slot, keeping the newest sample and erroring on duplicate timestamps.
type infoJoinIndex struct {
	allMatchersMatchEmpty bool
	numInfoNames          int
	numSlots              int
	baseTargetOrd         []int32
	infoSlot              []int32
	targetSlotOffsets     []int32
	infoDataLabels        [][]labels.Label
}

// activeInfoEntry tracks the newest active info sample for a (targetOrd, infoNameOrd) slot
// at step lastStep (1-based).
type activeInfoEntry struct {
	seriesIdx int32
	origT     int64
	lastStep  uint64
}

// buildInfoJoinIndex precomputes target ordinals, slot mappings, and filtered data labels once per info()
// call. With multiple info metric names, slots use a Compressed Sparse Row (CSR) layout: rows are targets
// and each row stores only the info metric-name ordinals present for that target. It must run after
// fetchInfoSeries removes __name__ matchers from dataLabelMatchers.
func buildInfoJoinIndex(mat, infoMat Matrix, ignoreSeries []bool, dataLabelMatchers map[string][]*labels.Matcher) infoJoinIndex {
	allMatchersMatchEmpty := true
	for _, ms := range dataLabelMatchers {
		for _, m := range ms {
			if !m.Matches("") {
				allMatchersMatchEmpty = false
				break
			}
		}
		if !allMatchersMatchEmpty {
			break
		}
	}

	idx := infoJoinIndex{
		allMatchersMatchEmpty: allMatchersMatchEmpty,
	}
	if len(infoMat) == 0 {
		return idx
	}

	// Determine distinct info metric names. Most queries use only target_info (M == 1).
	firstName := infoMat[0].Metric.Get(model.MetricNameLabel)
	var nameSet map[string]struct{}
	for _, is := range infoMat[1:] {
		name := is.Metric.Get(model.MetricNameLabel)
		if name != firstName {
			if nameSet == nil {
				nameSet = map[string]struct{}{firstName: {}}
			}
			nameSet[name] = struct{}{}
		}
	}

	var infoNameOrd []int32
	if nameSet == nil {
		idx.numInfoNames = 1
	} else {
		names := make([]string, 0, len(nameSet))
		for name := range nameSet {
			names = append(names, name)
		}
		// Sort names so multi-info-metric conflict errors are deterministic.
		slices.Sort(names)
		idx.numInfoNames = len(names)
		nameToOrd := make(map[string]int32, len(names))
		for i, name := range names {
			nameToOrd[name] = int32(i)
		}
		infoNameOrd = make([]int32, len(infoMat))
		for ii, is := range infoMat {
			infoNameOrd[ii] = nameToOrd[is.Metric.Get(model.MetricNameLabel)]
		}
	}

	// Assign dense target ordinals over sorted identifyingLabels ("instance", "job").
	buf := make([]byte, 0, 256)
	targetSigToOrd := make(map[string]int32, len(infoMat))
	infoTargetOrd := make([]int32, len(infoMat))
	for ii, is := range infoMat {
		sigBytes := is.Metric.BytesWithLabels(buf, identifyingLabels[:]...)
		ord, ok := targetSigToOrd[string(sigBytes)]
		if !ok {
			ord = int32(len(targetSigToOrd))
			targetSigToOrd[string(sigBytes)] = ord
		}
		infoTargetOrd[ii] = ord
	}

	idx.baseTargetOrd = make([]int32, len(mat))
	for bi, bs := range mat {
		if len(ignoreSeries) > 0 && ignoreSeries[bi] {
			idx.baseTargetOrd[bi] = -1
			continue
		}
		sigBytes := bs.Metric.BytesWithLabels(buf, identifyingLabels[:]...)
		if ord, ok := targetSigToOrd[string(sigBytes)]; ok {
			idx.baseTargetOrd[bi] = ord
		} else {
			idx.baseTargetOrd[bi] = -1
		}
	}

	numTargets := len(targetSigToOrd)
	if idx.numInfoNames == 1 {
		idx.numSlots = numTargets
		idx.infoSlot = infoTargetOrd
	} else {
		// Use a Compressed Sparse Row (CSR) layout where rows are targets and columns are info
		// metric-name ordinals. Assign contiguous dense slots only for (targetOrd, infoNameOrd)
		// pairs actually present in infoMat, so sparse queries stay O(len(infoMat)) instead of O(T*M).
		type targetInfoPair struct {
			targetOrd int32
			nameOrd   int32
		}
		pairs := make([]targetInfoPair, len(infoMat))
		for ii := range infoMat {
			pairs[ii] = targetInfoPair{targetOrd: infoTargetOrd[ii], nameOrd: infoNameOrd[ii]}
		}
		slices.SortFunc(pairs, func(a, b targetInfoPair) int {
			if c := cmp.Compare(a.targetOrd, b.targetOrd); c != 0 {
				return c
			}
			return cmp.Compare(a.nameOrd, b.nameOrd)
		})
		// Series with the same target and info metric name share one logical slot.
		pairs = slices.Compact(pairs)

		idx.numSlots = len(pairs)
		// Build CSR offsets so target t's slots occupy pairs[offsets[t]:offsets[t+1]].
		idx.targetSlotOffsets = make([]int32, numTargets+1)
		for _, p := range pairs {
			// Count at targetOrd+1 so prefix summing yields range starts below.
			idx.targetSlotOffsets[p.targetOrd+1]++
		}
		for t := 1; t <= numTargets; t++ {
			// Prefix sum: offsets[t] becomes the start of target t's slot range.
			idx.targetSlotOffsets[t] += idx.targetSlotOffsets[t-1]
		}

		idx.infoSlot = make([]int32, len(infoMat))
		for ii := range infoMat {
			tOrd := infoTargetOrd[ii]
			nOrd := infoNameOrd[ii]
			start := idx.targetSlotOffsets[tOrd]
			end := idx.targetSlotOffsets[tOrd+1]
			pos, _ := slices.BinarySearchFunc(pairs[start:end], nOrd, func(p targetInfoPair, target int32) int {
				return cmp.Compare(p.nameOrd, target)
			})
			idx.infoSlot[ii] = start + int32(pos)
		}
	}

	// Pre-extract each info series' candidate data labels into a single contiguous arena.
	// Identifying labels ("instance", "job") always match the base series identically, so
	// they can never be newly added or conflict and are skipped up front.
	offsets := make([]int32, len(infoMat)+1)
	arena := make([]labels.Label, 0, len(infoMat))
	hasFilter := len(dataLabelMatchers) > 0
	for ii, is := range infoMat {
		is.Metric.Range(func(l labels.Label) {
			if schema.IsMetadataLabel(l.Name) {
				return
			}
			if l.Name == identifyingLabels[0] || l.Name == identifyingLabels[1] {
				return
			}
			if hasFilter {
				if _, ok := dataLabelMatchers[l.Name]; !ok {
					return
				}
			}
			arena = append(arena, l)
		})
		offsets[ii+1] = int32(len(arena))
	}
	idx.infoDataLabels = make([][]labels.Label, len(infoMat))
	for ii := range infoMat {
		s, e := offsets[ii], offsets[ii+1]
		idx.infoDataLabels[ii] = arena[s:e:e]
	}

	return idx
}

// mergedInfoLabel holds a candidate data label merged across all active info series of a target.
// If conflict is true, two active info series disagreed on Label.Name; any base series lacking
// Label.Name must report a conflict error.
type mergedInfoLabel struct {
	labels.Label
	conflict bool
}

// mergeTargetInfoLabels collects all candidate data labels from infoIdxs into dst in sorted
// label-name order, deduplicating equal values and marking any label name with conflicting values.
func mergeTargetInfoLabels(dst []mergedInfoLabel, infoIdxs []int32, infoDataLabels [][]labels.Label) []mergedInfoLabel {
	dst = dst[:0]
	for _, ii := range infoIdxs {
		if ii < 0 {
			continue
		}
		for _, l := range infoDataLabels[ii] {
			dst = append(dst, mergedInfoLabel{Label: l})
		}
	}
	if len(dst) <= 1 {
		return dst
	}
	slices.SortFunc(dst, func(a, b mergedInfoLabel) int {
		return cmp.Compare(a.Name, b.Name)
	})
	out := 0
	for i := 1; i < len(dst); i++ {
		if dst[i].Name == dst[out].Name {
			if dst[i].Value != dst[out].Value {
				dst[out].conflict = true
			}
			continue
		}
		out++
		dst[out] = dst[i]
	}
	return dst[:out+1]
}

// buildEnrichedLabels adds any labels from dataLabels that are not already present on base,
// returning base directly without allocation if no labels need to be added.
func buildEnrichedLabels(enh *EvalNodeHelper, base labels.Labels, dataLabels []labels.Label) labels.Labels {
	built := false
	for _, l := range dataLabels {
		if base.Has(l.Name) {
			continue
		}
		if !built {
			enh.resetBuilder(base)
			built = true
		}
		enh.lb.Set(l.Name, l.Value)
	}
	if !built {
		return base
	}
	return enh.lb.Labels()
}

// buildEnrichedMergedLabels adds any labels from merged that are not already present on base,
// returning an error if a conflicting label is absent from base or base directly if nothing is added.
func buildEnrichedMergedLabels(enh *EvalNodeHelper, base labels.Labels, merged []mergedInfoLabel) (labels.Labels, error) {
	built := false
	for _, m := range merged {
		if base.Has(m.Name) {
			continue
		}
		if m.conflict {
			return labels.EmptyLabels(), fmt.Errorf("conflicting label: %s", m.Name)
		}
		if !built {
			enh.resetBuilder(base)
			built = true
		}
		enh.lb.Set(m.Name, m.Value)
	}
	if !built {
		return base, nil
	}
	return enh.lb.Labels(), nil
}

const (
	// Cap lazy flap and per-step merge caches so pathological info-metric churn cannot retain
	// unbounded memory outside MaxSamples accounting. Once full, misses fall back to resolving
	// labels while keeping each base series' 1-entry inline cache active.
	maxInfoFlapEntries       = 65536
	maxInfoTupleFlapBytes    = 4 << 20
	tupleFlapEntryBytes      = 32 // Approximate per-entry map overhead alongside encoded key bytes.
	maxInfoStepMergedEntries = 65536
)

// infoTupleFlapCache bounds multi-info flap-history memory outside MaxSamples accounting.
type infoTupleFlapCache struct {
	entries  map[string]int32
	bytes    int
	maxBytes int
}

func (c *infoTupleFlapCache) canFitTuple(tupleLen int) bool {
	if c.maxBytes < tupleFlapEntryBytes+4 {
		return false
	}
	return tupleLen <= (c.maxBytes-tupleFlapEntryBytes)/4-1
}

func (c *infoTupleFlapCache) get(key []byte) (int32, bool) {
	v, ok := c.entries[string(key)]
	return v, ok
}

func (c *infoTupleFlapCache) put(key []byte, val int32) {
	if _, exists := c.entries[string(key)]; exists {
		return
	}
	remaining := c.maxBytes - c.bytes
	if remaining < tupleFlapEntryBytes || len(key) > remaining-tupleFlapEntryBytes {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]int32)
	}
	c.entries[string(key)] = val
	c.bytes += len(key) + tupleFlapEntryBytes
}

// encodeTupleKey encodes (id, tuple) as raw little-endian bytes for zero-allocation map lookups.
func encodeTupleKey(buf []byte, id int32, tuple []int32) []byte {
	buf = slices.Grow(buf[:0], 4*(len(tuple)+1))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(id))
	for _, ii := range tuple {
		buf = binary.LittleEndian.AppendUint32(buf, uint32(ii))
	}
	return buf
}

// populateActiveInfoEntry records an info sample at stepNum in activeInfo[slot], keeping the
// newest origT and erroring on duplicate timestamps.
func (ev *evaluator) populateActiveInfoEntry(activeInfo []activeInfoEntry, infoMat Matrix, slot, ii int32, origT int64, metric labels.Labels, stepNum uint64) {
	cur := &activeInfo[slot]
	if cur.lastStep != stepNum {
		*cur = activeInfoEntry{
			seriesIdx: ii,
			origT:     origT,
			lastStep:  stepNum,
		}
		return
	}
	switch {
	case cur.origT > origT:
		// Keep the other info sample, since it's newer.
	case cur.origT < origT:
		// Keep this info sample, since it's newer.
		cur.seriesIdx = ii
		cur.origT = origT
	default:
		// The two info samples have the same timestamp - conflict.
		ev.errorf("found duplicate series for info metric: existing %s @ %d, new %s @ %d",
			infoMat[cur.seriesIdx].Metric.String(), cur.origT, metric.String(), origT)
	}
}

// combineWithInfoSeries combines mat with select data labels from infoMat.
func (ev *evaluator) combineWithInfoSeries(ctx context.Context, mat, infoMat Matrix, ignoreSeries []bool, dataLabelMatchers map[string][]*labels.Matcher) (Matrix, annotations.Annotations) {
	// Keep copies of the original point slices so they are always returned to the pool,
	// even if evaluation aborts via ev.error.
	origMat := slices.Clone(mat)
	origInfoMat := slices.Clone(infoMat)
	defer func() {
		for _, s := range origMat {
			putFPointSlice(s.Floats)
			putHPointSlice(s.Histograms)
		}
		for _, s := range origInfoMat {
			putFPointSlice(s.Floats)
			putHPointSlice(s.Histograms)
		}
	}()

	idx := buildInfoJoinIndex(mat, infoMat, ignoreSeries, dataLabelMatchers)

	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1
	originalNumSamples := ev.currentSamples
	tempNumSamples := ev.currentSamples

	biggestLen := max(len(mat), len(infoMat))
	baseVector := make(Vector, 0, len(mat))
	infoVector := make(Vector, 0, len(infoMat))
	baseSeriesHelpers := make([]EvalSeriesHelper, len(mat))
	for i := range mat {
		baseSeriesHelpers[i] = EvalSeriesHelper{sigOrdinal: i}
	}
	infoSeriesHelpers := make([]EvalSeriesHelper, len(infoMat))
	for i := range infoMat {
		infoSeriesHelpers[i] = EvalSeriesHelper{sigOrdinal: i}
	}
	baseBufHelpers := make([]EvalSeriesHelper, 0, len(mat))
	infoBufHelpers := make([]EvalSeriesHelper, 0, len(infoMat))

	enh := &EvalNodeHelper{}
	activeInfo := make([]activeInfoEntry, idx.numSlots)

	output := make(Matrix, 0, biggestLen)
	outputLastStep := make([]uint64, 0, biggestLen)
	hashToOutIdx := newHashIndex(biggestLen)

	resolveOutputIdx := func(m labels.Labels, dropName bool) int32 {
		h := m.Hash()
		if outIdx, ok := hashToOutIdx.find(h, func(i int32) bool {
			return labels.Equal(output[i].Metric, m)
		}); ok {
			return outIdx
		}
		outIdx := int32(len(output))
		output = append(output, Series{Metric: m, DropName: dropName})
		outputLastStep = append(outputLastStep, 0)
		hashToOutIdx.insert(h, outIdx)
		return outIdx
	}

	// Decouple fallbackOutIdx (used by ignoreSeries entries, tOrd < 0, and unmatched fallback)
	// from cachedOutIdx (paired with cachedInfoIdx, which holds the active info series index
	// for M == 1 or the shared per-target tuple ID for M > 1) so unmatched steps never
	// overwrite or desync the matched cache.
	type infoBaseCache struct {
		fallbackOutIdx int32
		cachedInfoIdx  int32
		cachedOutIdx   int32
	}
	baseCache := make([]infoBaseCache, len(mat))
	for i := range baseCache {
		baseCache[i] = infoBaseCache{
			fallbackOutIdx: -1,
			cachedInfoIdx:  -2,
			cachedOutIdx:   -1,
		}
	}

	resolveFallback := func(bi int32, bs Sample) int32 {
		bc := &baseCache[bi]
		if bc.fallbackOutIdx < 0 {
			bc.fallbackOutIdx = resolveOutputIdx(bs.Metric, bs.DropName)
		}
		return bc.fallbackOutIdx
	}

	const (
		infoTupleUnmatched = -1
		infoTupleUncached  = -2
	)
	type infoTargetTupleState struct {
		stepNum       uint64
		mergedStep    uint64
		mergedStart   int
		mergedEnd     int
		stepTupleID   int32
		lastTupleID   int32
		singleInfoIdx int32
		baseCount     uint8
	}
	var (
		flapMap          map[[2]int32]int32
		targetState      []infoTargetTupleState
		targetLastTuples []int32
		curTuple         []int32
		tupleKeyBuf      []byte
		targetTupleIDs   = infoTupleFlapCache{maxBytes: maxInfoTupleFlapBytes}
		nextTupleID      int32
		scratchMerged    []mergedInfoLabel
		scratchStep      uint64
		scratchTarget    = int32(-1)
		stepMerged       []mergedInfoLabel
	)
	if idx.numInfoNames > 1 {
		numTargets := len(idx.targetSlotOffsets) - 1
		targetState = make([]infoTargetTupleState, numTargets)
		maxK := int32(0)
		for t := range numTargets {
			targetState[t] = infoTargetTupleState{
				stepTupleID:   infoTupleUnmatched,
				lastTupleID:   infoTupleUnmatched,
				singleInfoIdx: -1,
			}
			if k := idx.targetSlotOffsets[t+1] - idx.targetSlotOffsets[t]; k > maxK {
				maxK = k
			}
		}
		for _, tOrd := range idx.baseTargetOrd {
			if tOrd >= 0 && targetState[tOrd].baseCount < 2 {
				targetState[tOrd].baseCount++
			}
		}
		targetLastTuples = make([]int32, idx.numSlots)
		curTuple = make([]int32, 0, maxK)
	}

	type infoStepSample struct {
		outIdx int32
		f      float64
		h      *histogram.FloatHistogram
	}
	stepOut := make([]infoStepSample, 0, len(mat))

	var stepNum uint64
	resolveTargetTuple := func(tOrd int32) int32 {
		tState := &targetState[tOrd]
		if tState.stepNum == stepNum {
			return tState.stepTupleID
		}
		tState.stepNum = stepNum
		sStart, sEnd := idx.targetSlotOffsets[tOrd], idx.targetSlotOffsets[tOrd+1]
		curTuple = curTuple[:0]
		matchedCount := 0
		singleII := int32(-1)
		for s := sStart; s < sEnd; s++ {
			if activeInfo[s].lastStep == stepNum {
				ii := activeInfo[s].seriesIdx
				curTuple = append(curTuple, ii)
				matchedCount++
				singleII = ii
			} else {
				curTuple = append(curTuple, -1)
			}
		}
		if matchedCount != 1 {
			singleII = -1
		}
		tState.singleInfoIdx = singleII
		if matchedCount == 0 {
			tState.stepTupleID = infoTupleUnmatched
			return infoTupleUnmatched
		}
		prev := targetLastTuples[sStart:sEnd]
		if tState.lastTupleID >= 0 && slices.Equal(prev, curTuple) {
			tState.stepTupleID = tState.lastTupleID
			return tState.lastTupleID
		}
		tid := int32(infoTupleUncached)
		canIntern := targetTupleIDs.canFitTuple(len(curTuple))
		if tState.lastTupleID != infoTupleUnmatched && canIntern {
			// Lazily record the previous tuple on first change so steady-state targets never allocate.
			if tState.lastTupleID >= 0 {
				tupleKeyBuf = encodeTupleKey(tupleKeyBuf, tOrd, prev)
				targetTupleIDs.put(tupleKeyBuf, tState.lastTupleID)
			}
			if targetTupleIDs.entries != nil {
				tupleKeyBuf = encodeTupleKey(tupleKeyBuf, tOrd, curTuple)
				if existing, ok := targetTupleIDs.get(tupleKeyBuf); ok {
					tid = existing
				}
			}
		}
		if tid == infoTupleUncached && nextTupleID < math.MaxInt32 {
			tid = nextTupleID
			nextTupleID++
			if tState.lastTupleID != infoTupleUnmatched && canIntern && targetTupleIDs.entries != nil {
				// tupleKeyBuf already holds encodeTupleKey(tOrd, curTuple) from the lookup above.
				targetTupleIDs.put(tupleKeyBuf, tid)
			}
		}
		copy(prev, curTuple)
		tState.lastTupleID = tid
		tState.stepTupleID = tid
		return tid
	}

	for ts := ev.startTimestamp; ts <= ev.endTimestamp; ts += ev.interval {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		stepNum++

		// Reset number of samples in memory after each timestamp.
		ev.currentSamples = tempNumSamples
		// Gather both input vectors for this timestamp so infoMat always advances.
		baseVector, baseBufHelpers = ev.gatherVector(ts, mat, baseVector, baseBufHelpers[:0], baseSeriesHelpers)
		infoVector, infoBufHelpers = ev.gatherVector(ts, infoMat, infoVector, infoBufHelpers[:0], infoSeriesHelpers)
		if len(baseVector) == 0 {
			continue
		}

		for k, s := range infoVector {
			if s.H != nil {
				ev.error(errors.New("info sample should be float"))
			}
			ii := int32(infoBufHelpers[k].sigOrdinal)
			// Original info sample timestamps are encoded in the float value.
			ev.populateActiveInfoEntry(activeInfo, infoMat, idx.infoSlot[ii], ii, int64(s.F), s.Metric, stepNum)
		}

		stepOut = stepOut[:0]
		stepMerged = stepMerged[:0]
		vecNumSamples := 0
		for k, bs := range baseVector {
			bi := int32(baseBufHelpers[k].sigOrdinal)

			var outIdx int32
			switch {
			case len(ignoreSeries) > 0 && ignoreSeries[bi]:
				outIdx = resolveFallback(bi, bs)

			case idx.numInfoNames == 0 || idx.baseTargetOrd[bi] < 0:
				if !idx.allMatchersMatchEmpty {
					continue
				}
				outIdx = resolveFallback(bi, bs)

			case idx.numInfoNames == 1:
				slot := idx.baseTargetOrd[bi]
				if activeInfo[slot].lastStep != stepNum {
					if !idx.allMatchersMatchEmpty {
						continue
					}
					outIdx = resolveFallback(bi, bs)
					break
				}
				ii := activeInfo[slot].seriesIdx
				bc := &baseCache[bi]
				if bc.cachedInfoIdx == ii {
					outIdx = bc.cachedOutIdx
					break
				}
				if bc.cachedInfoIdx >= 0 && len(flapMap) < maxInfoFlapEntries {
					if flapMap == nil {
						flapMap = make(map[[2]int32]int32)
					}
					flapMap[[2]int32{bi, bc.cachedInfoIdx}] = bc.cachedOutIdx
				}
				if existing, ok := flapMap[[2]int32{bi, ii}]; ok {
					outIdx = existing
				} else {
					outMetric := buildEnrichedLabels(enh, bs.Metric, idx.infoDataLabels[ii])
					outIdx = resolveOutputIdx(outMetric, bs.DropName)
					if flapMap != nil && len(flapMap) < maxInfoFlapEntries {
						flapMap[[2]int32{bi, ii}] = outIdx
					}
				}
				bc.cachedInfoIdx = ii
				bc.cachedOutIdx = outIdx

			default:
				tOrd := idx.baseTargetOrd[bi]
				tupleID := resolveTargetTuple(tOrd)
				if tupleID == infoTupleUnmatched {
					if !idx.allMatchersMatchEmpty {
						continue
					}
					outIdx = resolveFallback(bi, bs)
					break
				}
				bc := &baseCache[bi]
				if tupleID >= 0 && bc.cachedInfoIdx == tupleID {
					outIdx = bc.cachedOutIdx
					break
				}
				if tupleID >= 0 {
					if bc.cachedInfoIdx >= 0 && len(flapMap) < maxInfoFlapEntries {
						if flapMap == nil {
							flapMap = make(map[[2]int32]int32)
						}
						flapMap[[2]int32{bi, bc.cachedInfoIdx}] = bc.cachedOutIdx
					}
					if existing, ok := flapMap[[2]int32{bi, tupleID}]; ok {
						outIdx = existing
						bc.cachedInfoIdx = tupleID
						bc.cachedOutIdx = outIdx
						break
					}
				}
				tState := &targetState[tOrd]
				var outMetric labels.Labels
				if tState.singleInfoIdx >= 0 {
					outMetric = buildEnrichedLabels(enh, bs.Metric, idx.infoDataLabels[tState.singleInfoIdx])
				} else {
					var merged []mergedInfoLabel
					switch {
					case tState.mergedStep == stepNum:
						merged = stepMerged[tState.mergedStart:tState.mergedEnd]
					case scratchStep == stepNum && scratchTarget == tOrd:
						merged = scratchMerged
					default:
						sStart, sEnd := idx.targetSlotOffsets[tOrd], idx.targetSlotOffsets[tOrd+1]
						scratchMerged = mergeTargetInfoLabels(scratchMerged, targetLastTuples[sStart:sEnd], idx.infoDataLabels)
						scratchStep = stepNum
						scratchTarget = tOrd
						if tState.baseCount > 1 && len(scratchMerged) <= maxInfoStepMergedEntries-len(stepMerged) {
							tState.mergedStart = len(stepMerged)
							stepMerged = append(stepMerged, scratchMerged...)
							tState.mergedEnd = len(stepMerged)
							tState.mergedStep = stepNum
						}
						merged = scratchMerged
					}
					var err error
					outMetric, err = buildEnrichedMergedLabels(enh, bs.Metric, merged)
					if err != nil {
						ev.error(err)
					}
				}
				outIdx = resolveOutputIdx(outMetric, bs.DropName)
				if tupleID >= 0 {
					if flapMap != nil && len(flapMap) < maxInfoFlapEntries {
						flapMap[[2]int32{bi, tupleID}] = outIdx
					}
					bc.cachedInfoIdx = tupleID
					bc.cachedOutIdx = outIdx
				}
			}

			stepOut = append(stepOut, infoStepSample{outIdx: outIdx, f: bs.F, h: bs.H})
			vecNumSamples++
			if bs.H != nil {
				vecNumSamples += bs.H.Size() / 16
			}
		}

		ev.currentSamples += vecNumSamples
		// When we reset currentSamples to tempNumSamples during the next iteration of the loop it also
		// needs to include the samples from the result here, as they're still in memory.
		tempNumSamples += vecNumSamples
		ev.samplesStats.UpdatePeak(ev.currentSamples)
		if ev.currentSamples > ev.maxSamples {
			ev.error(ErrTooManySamples(env))
		}

		// Add samples in stepOut to output series.
		for _, sample := range stepOut {
			if outputLastStep[sample.outIdx] == stepNum {
				ev.errorf("vector cannot contain metrics with the same labelset")
			}
			outputLastStep[sample.outIdx] = stepNum
			addToSeries(&output[sample.outIdx], ts, sample.f, sample.h, numSteps)
		}
	}

	numSamples := 0
	for _, s := range output {
		numSamples += len(s.Floats) + totalHPointSize(s.Histograms)
	}
	ev.currentSamples = originalNumSamples + numSamples
	ev.samplesStats.UpdatePeak(ev.currentSamples)
	return output, nil
}
