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

	"github.com/cespare/xxhash/v2"
	"github.com/grafana/regexp"
	"github.com/prometheus/common/model"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/kahansum"
	"github.com/prometheus/prometheus/util/stats"
)

const targetInfo = "target_info"

// identifyingLabels are the labels we consider as identifying for info metrics.
// Currently hard coded, so we don't need knowledge of individual info metrics.
var identifyingLabels = [...]string{"instance", "job"}

// infoInputs holds the evaluated base matrix, matched info matrix, ignored-series flags,
// and cleaned data-label matchers produced by prepareInfoInputs.
type infoInputs struct {
	mat               Matrix
	infoMat           Matrix
	ignored           []bool
	dataLabelMatchers map[string][]*labels.Matcher
	annots            annotations.Annotations
}

// prepareInfoInputs evaluates an info() call's first argument, identifies base series that
// should pass through unenriched, and fetches the corresponding info series.
func (ev *evaluator) prepareInfoInputs(ctx context.Context, args parser.Expressions) infoInputs {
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

	// Don't try to enrich info series. Allocate ignored lazily since most queries have none.
	effectiveNameMatchers := effectiveInfoNameMatchers(infoNameMatchers)
	var ignored []bool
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
			if ignored == nil {
				ignored = make([]bool, len(mat))
			}
			ignored[bi] = true
		}
	}

	selectHints := ev.infoSelectHints(nodeTimestamp, offset)
	infoSeries, ws, err := ev.fetchInfoSeries(ctx, mat, ignored, dataLabelMatchers, selectHints, nodeTimestamp, offset)
	if err != nil {
		ev.error(err)
	}
	annots.Merge(ws)

	return infoInputs{
		mat:               mat,
		infoMat:           infoSeries,
		ignored:           ignored,
		dataLabelMatchers: dataLabelMatchers,
		annots:            annots,
	}
}

// evalInfo implements the info PromQL function.
func (ev *evaluator) evalInfo(ctx context.Context, args parser.Expressions) (parser.Value, annotations.Annotations) {
	in := ev.prepareInfoInputs(ctx, args)
	res, ws := ev.combineWithInfoSeries(ctx, in.mat, in.infoMat, in.ignored, in.dataLabelMatchers)
	in.annots.Merge(ws)
	return res, in.annots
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
// Series marked in ignored are not fetched.
// dataLabelMatchers may be mutated.
func (ev *evaluator) fetchInfoSeries(ctx context.Context, mat Matrix, ignored []bool, dataLabelMatchers map[string][]*labels.Matcher, selectHints storage.SelectHints, atTimestamp *int64, offset time.Duration) (Matrix, annotations.Annotations, error) {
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

	identifyingMatcherSets := infoIdentifyingMatcherSets(mat, ignored)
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
func infoIdentifyingMatcherSets(mat Matrix, ignored []bool) [][]*labels.Matcher {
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
		if len(ignored) > 0 && ignored[bi] {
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

// infoJoinIndex holds precomputed target ordinals, contiguous slot mappings, and filtered
// candidate data labels for joining mat with infoMat across evaluation steps.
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

// buildInfoJoinIndex precomputes target ordinals, sparse CSR slot mappings, and filtered
// data labels once per info() call. It must run after fetchInfoSeries removes __name__
// matchers from dataLabelMatchers.
func buildInfoJoinIndex(mat, infoMat Matrix, ignored []bool, dataLabelMatchers map[string][]*labels.Matcher) infoJoinIndex {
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
		if len(ignored) > 0 && ignored[bi] {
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
		// Assign contiguous dense slots only for (targetOrd, infoNameOrd) pairs actually present
		// in infoMat so sparse multi-info-metric queries stay O(len(infoMat)) instead of O(T*M).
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
		pairs = slices.Compact(pairs)

		idx.numSlots = len(pairs)
		idx.targetSlotOffsets = make([]int32, numTargets+1)
		for _, p := range pairs {
			idx.targetSlotOffsets[p.targetOrd+1]++
		}
		for t := 1; t <= numTargets; t++ {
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

// mergeMultiInfoLabels collects non-overlapping labels from the active info series in infoIdxs
// into dst in sorted label-name order, deduplicating equal values and returning an error if two
// info series disagree on a label absent from base.
func mergeMultiInfoLabels(dst []labels.Label, base labels.Labels, infoIdxs []int32, infoDataLabels [][]labels.Label) ([]labels.Label, error) {
	dst = dst[:0]
	matchedCount := 0
	lastII := int32(-1)
	for _, ii := range infoIdxs {
		if ii >= 0 {
			matchedCount++
			lastII = ii
		}
	}
	if matchedCount == 0 {
		return dst, nil
	}
	if matchedCount == 1 {
		// A single info series' labels are already sorted and unique.
		for _, l := range infoDataLabels[lastII] {
			if !base.Has(l.Name) {
				dst = append(dst, l)
			}
		}
		return dst, nil
	}

	for _, ii := range infoIdxs {
		if ii < 0 {
			continue
		}
		for _, l := range infoDataLabels[ii] {
			if !base.Has(l.Name) {
				dst = append(dst, l)
			}
		}
	}
	if len(dst) <= 1 {
		return dst, nil
	}
	slices.SortFunc(dst, func(a, b labels.Label) int {
		return cmp.Compare(a.Name, b.Name)
	})
	out := 0
	for i := 1; i < len(dst); i++ {
		if dst[i].Name == dst[out].Name {
			if dst[i].Value != dst[out].Value {
				return nil, fmt.Errorf("conflicting label: %s", dst[i].Name)
			}
			continue
		}
		out++
		dst[out] = dst[i]
	}
	return dst[:out+1], nil
}

// buildEnrichedLabels adds any labels from dataLabels that are not already present on base,
// returning base directly without allocation if no labels need to be added.
func buildEnrichedLabels(enh *EvalNodeHelper, base labels.Labels, dataLabels []labels.Label, checkBaseHas bool) labels.Labels {
	built := false
	for _, l := range dataLabels {
		if checkBaseHas && base.Has(l.Name) {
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

const (
	// Cap lazy flap caches so pathological info-metric churn cannot retain unbounded
	// memory outside MaxSamples accounting. Once full, misses fall back to resolving
	// labels while keeping each base series' 1-entry inline cache active.
	maxInfoFlapEntries    = 65536
	maxInfoTupleFlapBytes = 4 << 20
	tupleFlapEntryBytes   = 32 // Approximate per-entry map overhead alongside encoded key bytes.
)

// infoTupleFlapCache bounds multi-info flap-history memory outside MaxSamples accounting.
type infoTupleFlapCache struct {
	entries  map[string]int32
	bytes    int
	maxBytes int
}

func (c *infoTupleFlapCache) get(key []byte) (int32, bool) {
	v, ok := c.entries[string(key)]
	return v, ok
}

func (c *infoTupleFlapCache) put(key []byte, val int32) {
	if _, exists := c.entries[string(key)]; exists {
		return
	}
	cost := len(key) + tupleFlapEntryBytes
	if c.bytes+cost > c.maxBytes {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]int32)
	}
	c.entries[string(key)] = val
	c.bytes += cost
}

// encodeTupleKey encodes (bi, tuple) as raw little-endian bytes for zero-allocation map lookups.
func encodeTupleKey(buf []byte, bi int32, tuple []int32) []byte {
	buf = buf[:0]
	buf = binary.LittleEndian.AppendUint32(buf, uint32(bi))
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
func (ev *evaluator) combineWithInfoSeries(ctx context.Context, mat, infoMat Matrix, ignored []bool, dataLabelMatchers map[string][]*labels.Matcher) (Matrix, annotations.Annotations) {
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

	idx := buildInfoJoinIndex(mat, infoMat, ignored, dataLabelMatchers)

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

	// Decouple fallbackOutIdx (used by ignored series, tOrd < 0, and unmatched fallback)
	// from cachedOutIdx (paired with cachedInfoIdx for M <= 1 or lastTuples for M > 1) so
	// unmatched steps never overwrite or desync the matched cache.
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

	var (
		flapMap      map[[2]int32]int32
		baseTupleOff []int32
		lastTuples   []int32
		curTuple     []int32
		tupleKeyBuf  []byte
		tupleFlap    = infoTupleFlapCache{maxBytes: maxInfoTupleFlapBytes}
		addedLabels  []labels.Label
	)
	if idx.numInfoNames > 1 {
		baseTupleOff = make([]int32, len(mat))
		totalTupleLen := int32(0)
		maxK := int32(0)
		for bi := range mat {
			tOrd := idx.baseTargetOrd[bi]
			if tOrd < 0 {
				baseTupleOff[bi] = -1
				continue
			}
			baseTupleOff[bi] = totalTupleLen
			k := idx.targetSlotOffsets[tOrd+1] - idx.targetSlotOffsets[tOrd]
			totalTupleLen += k
			if k > maxK {
				maxK = k
			}
		}
		lastTuples = make([]int32, totalTupleLen)
		for i := range lastTuples {
			lastTuples[i] = -2
		}
		curTuple = make([]int32, 0, maxK)
		tupleKeyBuf = make([]byte, 0, 4*(maxK+1))
	}

	type infoStepSample struct {
		outIdx int32
		f      float64
		h      *histogram.FloatHistogram
	}
	stepOut := make([]infoStepSample, 0, len(mat))

	var stepNum uint64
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
		vecNumSamples := 0
		for k, bs := range baseVector {
			bi := int32(baseBufHelpers[k].sigOrdinal)

			var outIdx int32
			switch {
			case len(ignored) > 0 && ignored[bi]:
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
					outMetric := buildEnrichedLabels(enh, bs.Metric, idx.infoDataLabels[ii], true)
					outIdx = resolveOutputIdx(outMetric, bs.DropName)
					if flapMap != nil && len(flapMap) < maxInfoFlapEntries {
						flapMap[[2]int32{bi, ii}] = outIdx
					}
				}
				bc.cachedInfoIdx = ii
				bc.cachedOutIdx = outIdx

			default:
				tOrd := idx.baseTargetOrd[bi]
				sStart, sEnd := idx.targetSlotOffsets[tOrd], idx.targetSlotOffsets[tOrd+1]
				curTuple = curTuple[:0]
				matchedCount := 0
				for s := sStart; s < sEnd; s++ {
					if activeInfo[s].lastStep == stepNum {
						curTuple = append(curTuple, activeInfo[s].seriesIdx)
						matchedCount++
					} else {
						curTuple = append(curTuple, -1)
					}
				}
				if matchedCount == 0 {
					if !idx.allMatchersMatchEmpty {
						continue
					}
					outIdx = resolveFallback(bi, bs)
					break
				}
				bc := &baseCache[bi]
				off := baseTupleOff[bi]
				prev := lastTuples[off : off+int32(len(curTuple))]
				if slices.Equal(prev, curTuple) {
					outIdx = bc.cachedOutIdx
					break
				}
				if prev[0] != -2 {
					tupleKeyBuf = encodeTupleKey(tupleKeyBuf, bi, prev)
					tupleFlap.put(tupleKeyBuf, bc.cachedOutIdx)
				}
				tupleKeyBuf = encodeTupleKey(tupleKeyBuf, bi, curTuple)
				if existing, ok := tupleFlap.get(tupleKeyBuf); ok {
					outIdx = existing
				} else {
					var err error
					addedLabels, err = mergeMultiInfoLabels(addedLabels[:0], bs.Metric, curTuple, idx.infoDataLabels)
					if err != nil {
						ev.error(err)
					}
					outMetric := buildEnrichedLabels(enh, bs.Metric, addedLabels, false)
					outIdx = resolveOutputIdx(outMetric, bs.DropName)
					if tupleFlap.entries != nil {
						tupleFlap.put(tupleKeyBuf, outIdx)
					}
				}
				copy(prev, curTuple)
				bc.cachedOutIdx = outIdx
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

var errLabelMismatch = errors.New("label mismatch")

// fusedAggInfoCall returns the inner info() call when e is a grouping aggregation whose
// direct expression (ignoring enclosing parentheses) is an info() call that can be fused
// without materializing an intermediate enriched matrix.
func fusedAggInfoCall(e *parser.AggregateExpr) *parser.Call {
	switch e.Op {
	case parser.SUM, parser.AVG, parser.MIN, parser.MAX, parser.COUNT, parser.GROUP, parser.STDVAR, parser.STDDEV, parser.QUANTILE:
	default:
		return nil
	}
	inner := e.Expr
	unwrapParenExpr(&inner)
	call, ok := inner.(*parser.Call)
	if !ok || call.Func.Name != "info" {
		return nil
	}
	return call
}

// mergeLabelsInto writes the sorted union of base and disjoint sorted added into dst.
func mergeLabelsInto(dst []labels.Label, base labels.Labels, added []labels.Label) []labels.Label {
	dst = dst[:0]
	ai := 0
	base.Range(func(l labels.Label) {
		for ai < len(added) && added[ai].Name < l.Name {
			dst = append(dst, added[ai])
			ai++
		}
		dst = append(dst, l)
	})
	for ai < len(added) {
		dst = append(dst, added[ai])
		ai++
	}
	return dst
}

// hashLabelSlice hashes a sorted label slice with 0xff delimiters, reusing hashBuf.
func hashLabelSlice(hashBuf []byte, ls []labels.Label) (uint64, []byte) {
	hashBuf = hashBuf[:0]
	for _, l := range ls {
		hashBuf = append(hashBuf, l.Name...)
		hashBuf = append(hashBuf, 0xff)
		hashBuf = append(hashBuf, l.Value...)
		hashBuf = append(hashBuf, 0xff)
	}
	return xxhash.Sum64(hashBuf), hashBuf
}

// extractGroupingLabels filters sorted, unique fullLabels according to without and
// sorted grouping into dst. Iterating over unique fullLabels tolerates duplicate
// entries in grouping (for example by (a, a) or without (a, a)) without mutating it.
func extractGroupingLabels(dst, fullLabels []labels.Label, grouping []string, without bool) []labels.Label {
	dst = dst[:0]
	if without {
		// grouping is sorted and already includes __name__, __type__, __unit__.
		gi := 0
		for _, l := range fullLabels {
			for gi < len(grouping) && grouping[gi] < l.Name {
				gi++
			}
			if gi < len(grouping) && grouping[gi] == l.Name {
				gi++
				continue
			}
			dst = append(dst, l)
		}
		return dst
	}
	if len(grouping) == 0 {
		return dst
	}
	gi := 0
	for _, l := range fullLabels {
		for gi < len(grouping) && grouping[gi] < l.Name {
			gi++
		}
		if gi >= len(grouping) {
			break
		}
		if grouping[gi] == l.Name {
			dst = append(dst, l)
			gi++
		}
	}
	return dst
}

// labelsEqualSlice reports whether m contains the exact sorted, unique labels in want
// without allocating a labels.Labels value.
func labelsEqualSlice(m labels.Labels, want []labels.Label) bool {
	i := 0
	err := m.Validate(func(l labels.Label) error {
		if i >= len(want) || l.Name != want[i].Name || l.Value != want[i].Value {
			return errLabelMismatch
		}
		i++
		return nil
	})
	return err == nil && i == len(want)
}

// buildLabelsFromSlice builds a labels.Labels from an already-sorted, unique label slice.
func buildLabelsFromSlice(sb *labels.ScratchBuilder, ls []labels.Label) labels.Labels {
	if len(ls) == 0 {
		return labels.EmptyLabels()
	}
	sb.Reset()
	for _, l := range ls {
		sb.Add(l.Name, l.Value)
	}
	return sb.Labels()
}

// aggCacheEntry represents a distinct enriched labelset resolved during evalAggInfo.
// Each entry maps to an output group and tracks whether another distinct base series
// has ever resolved to the same enriched labelset (dupSlot >= 0).
type aggCacheEntry struct {
	groupIdx int32
	dupSlot  int32 // -1 until another distinct base series collides on this enriched labelset.
	bi       int32
	infoOff  int32 // Inline info index when infoLen == 1; offset into entryInfoIdxs when infoLen > 1.
	infoLen  int32 // 0 when no labels were added; 1 for single info match; >1 for multi-info match.
}

// evalAggInfo evaluates a grouping aggregation directly over an info() call in a single
// streaming pass without materializing intermediate enriched series or labels.Labels.
// sortedGrouping must be sorted (and include __name__, __type__, __unit__ when
// aggExpr.Without is true).
func (ev *evaluator) evalAggInfo(ctx context.Context, aggExpr *parser.AggregateExpr, sortedGrouping []string, fp *fParams, infoCall *parser.Call) (Matrix, annotations.Annotations) {
	// Emit a child span matching evaluator.eval's *parser.Call span for tracing parity.
	ctx, span := otel.Tracer("").Start(ctx, stats.InnerEvalTime.SpanOperation()+" eval *parser.Call")
	defer span.End()
	span.SetAttributes(attribute.String("operation", infoCall.ShortString()))

	in := ev.prepareInfoInputs(ctx, infoCall.Args)
	mat := in.mat
	infoMat := in.infoMat
	ignored := in.ignored
	annos := in.annots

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

	idx := buildInfoJoinIndex(mat, infoMat, ignored, in.dataLabelMatchers)
	numSteps := int((ev.endTimestamp-ev.startTimestamp)/ev.interval) + 1
	tempNumSamples := ev.currentSamples
	activeInfo := make([]activeInfoEntry, idx.numSlots)

	var (
		result  Matrix
		groups  []groupedAggregation
		sb      = labels.NewScratchBuilder(0)
		hashBuf = make([]byte, 0, 256)
	)
	// Output group cardinality is typically much smaller than len(mat), so keep the
	// group index small while sizing fullHashTable for distinct enriched series.
	groupToResultIndex := newHashIndex(0)
	fullHashTable := newHashIndex(len(mat))
	entries := make([]aggCacheEntry, 0, len(mat))
	var (
		entryInfoIdxs []int32
		dupLastStep   []uint64
	)

	// Separate retroactive collision tracking (lastStep, lastRunEntryIdx) from cache
	// fields (fallbackEntryIdx, cachedInfoIdx, cachedEntryIdx) so unmatched steps never
	// desync the matched cache and lastRunEntryIdx is never read as a cache hit.
	type aggBaseCache struct {
		lastStep         uint64
		lastRunEntryIdx  int32
		fallbackEntryIdx int32
		cachedInfoIdx    int32
		cachedEntryIdx   int32
	}
	baseCache := make([]aggBaseCache, len(mat))
	for i := range baseCache {
		baseCache[i] = aggBaseCache{
			lastRunEntryIdx:  -1,
			fallbackEntryIdx: -1,
			cachedInfoIdx:    -2,
			cachedEntryIdx:   -1,
		}
	}

	var (
		candAdded       []labels.Label
		candFullLabels  []labels.Label
		candGroupLabels []labels.Label
		otherAdded      []labels.Label
		otherFullLabels []labels.Label
	)

	reconstructEntryFullLabels := func(e aggCacheEntry) []labels.Label {
		baseMetric := mat[e.bi].Metric
		otherAdded = otherAdded[:0]
		switch e.infoLen {
		case 0:
		case 1:
			for _, l := range idx.infoDataLabels[e.infoOff] {
				if !baseMetric.Has(l.Name) {
					otherAdded = append(otherAdded, l)
				}
			}
		default:
			// Existing entries already passed conflict checking on insertion.
			otherAdded, _ = mergeMultiInfoLabels(otherAdded[:0], baseMetric, entryInfoIdxs[e.infoOff:e.infoOff+e.infoLen], idx.infoDataLabels)
		}
		otherFullLabels = mergeLabelsInto(otherFullLabels, baseMetric, otherAdded)
		return otherFullLabels
	}

	// resolveEntry resolves a base series plus its sorted, disjoint added labels to a
	// canonical aggCacheEntry index. It checks fullHashTable before groupToResultIndex so
	// duplicate enriched labelsets across distinct base series share a dupSlot and can
	// retroactively detect same-step collisions.
	resolveEntry := func(bi int32, baseMetric labels.Labels, added []labels.Label, matchedCount int, singleII int32, curTuple []int32, stepNum uint64) int32 {
		candFullLabels = mergeLabelsInto(candFullLabels, baseMetric, added)
		var fullHash uint64
		fullHash, hashBuf = hashLabelSlice(hashBuf, candFullLabels)

		if e0Idx, ok := fullHashTable.find(fullHash, func(i int32) bool {
			return slices.Equal(candFullLabels, reconstructEntryFullLabels(entries[i]))
		}); ok {
			if entries[e0Idx].bi == bi {
				// Same base series resolved to the exact same enriched labelset (for
				// example after an unselected info label churned). Reuse e0Idx directly
				// so lastRunEntryIdx stays equal to e0Idx if another base series collides.
				return e0Idx
			}
			// Distinct base series resolved to the same enriched labelset.
			if entries[e0Idx].dupSlot < 0 {
				slot := int32(len(dupLastStep))
				dupLastStep = append(dupLastStep, 0)
				entries[e0Idx].dupSlot = slot
				e0BI := entries[e0Idx].bi
				if baseCache[e0BI].lastStep == stepNum && baseCache[e0BI].lastRunEntryIdx == e0Idx {
					ev.errorf("vector cannot contain metrics with the same labelset")
				}
			}
			return e0Idx
		}

		candGroupLabels = extractGroupingLabels(candGroupLabels, candFullLabels, sortedGrouping, aggExpr.Without)
		var groupingKey uint64
		if len(candGroupLabels) > 0 {
			groupingKey, hashBuf = hashLabelSlice(hashBuf, candGroupLabels)
		}

		groupIdx, ok := groupToResultIndex.find(groupingKey, func(i int32) bool {
			return labelsEqualSlice(result[i].Metric, candGroupLabels)
		})
		if !ok {
			groupIdx = int32(len(result))
			result = append(result, Series{Metric: buildLabelsFromSlice(&sb, candGroupLabels)})
			groups = append(groups, groupedAggregation{})
			groupToResultIndex.insert(groupingKey, groupIdx)
		}

		var infoOff, infoLen int32
		if len(added) > 0 {
			if matchedCount == 1 {
				infoOff = singleII
				infoLen = 1
			} else {
				infoOff = int32(len(entryInfoIdxs))
				for _, ii := range curTuple {
					if ii >= 0 {
						entryInfoIdxs = append(entryInfoIdxs, ii)
					}
				}
				infoLen = int32(matchedCount)
			}
		}

		entryIdx := int32(len(entries))
		entries = append(entries, aggCacheEntry{
			groupIdx: groupIdx,
			dupSlot:  -1,
			bi:       bi,
			infoOff:  infoOff,
			infoLen:  infoLen,
		})
		fullHashTable.insert(fullHash, entryIdx)
		return entryIdx
	}

	resolveFallback := func(bi int32, stepNum uint64) int32 {
		bc := &baseCache[bi]
		if bc.fallbackEntryIdx < 0 {
			candAdded = candAdded[:0]
			bc.fallbackEntryIdx = resolveEntry(bi, mat[bi].Metric, candAdded, 0, -1, nil, stepNum)
		}
		return bc.fallbackEntryIdx
	}

	var (
		flapMap      map[[2]int32]int32
		baseTupleOff []int32
		lastTuples   []int32
		curTuple     []int32
		tupleKeyBuf  []byte
		tupleFlap    = infoTupleFlapCache{maxBytes: maxInfoTupleFlapBytes}
	)
	if idx.numInfoNames > 1 {
		baseTupleOff = make([]int32, len(mat))
		totalTupleLen := int32(0)
		maxK := int32(0)
		for bi := range mat {
			tOrd := idx.baseTargetOrd[bi]
			if tOrd < 0 {
				baseTupleOff[bi] = -1
				continue
			}
			baseTupleOff[bi] = totalTupleLen
			k := idx.targetSlotOffsets[tOrd+1] - idx.targetSlotOffsets[tOrd]
			totalTupleLen += k
			if k > maxK {
				maxK = k
			}
		}
		lastTuples = make([]int32, totalTupleLen)
		for i := range lastTuples {
			lastTuples[i] = -2
		}
		curTuple = make([]int32, 0, maxK)
		tupleKeyBuf = make([]byte, 0, 4*(maxK+1))
	}

	op := aggExpr.Op
	var stepNum uint64
	for ts := ev.startTimestamp; ts <= ev.endTimestamp; ts += ev.interval {
		if err := contextDone(ctx, "expression evaluation"); err != nil {
			ev.error(err)
		}
		// Always advance fp at every step before any empty-base continue so dynamic
		// quantile parameters stay aligned with timestamps.
		fParam := fp.Next()
		stepNum++

		// Reset number of samples in memory after each timestamp.
		ev.currentSamples = tempNumSamples

		anyBase := false
		for bi := range mat {
			s := &mat[bi]
			if (len(s.Floats) > 0 && s.Floats[0].T == ts) || (len(s.Histograms) > 0 && s.Histograms[0].T == ts) {
				anyBase = true
				break
			}
		}
		if !anyBase {
			// Advance infoMat so later steps stay aligned while preserving the empty-base
			// short-circuit that skips duplicate info-series checks.
			for ii := range infoMat {
				_, _, _ = ev.nextValues(ts, &infoMat[ii])
			}
			continue
		}

		for ii := range infoMat {
			f, h, ok := ev.nextValues(ts, &infoMat[ii])
			if !ok {
				continue
			}
			if h != nil {
				ev.error(errors.New("info sample should be float"))
			}
			// Original info sample timestamps are encoded in the float value.
			ev.populateActiveInfoEntry(activeInfo, infoMat, idx.infoSlot[ii], int32(ii), int64(f), infoMat[ii].Metric, stepNum)
		}

		for i := range groups {
			groups[i].seen = false
		}

		for bi := range mat {
			f, h, ok := ev.nextValues(ts, &mat[bi])
			if !ok {
				continue
			}
			bi32 := int32(bi)

			var entryIdx int32
			switch {
			case len(ignored) > 0 && ignored[bi]:
				entryIdx = resolveFallback(bi32, stepNum)

			case idx.numInfoNames == 0 || idx.baseTargetOrd[bi] < 0:
				if !idx.allMatchersMatchEmpty {
					continue
				}
				entryIdx = resolveFallback(bi32, stepNum)

			case idx.numInfoNames == 1:
				slot := idx.baseTargetOrd[bi]
				if activeInfo[slot].lastStep != stepNum {
					if !idx.allMatchersMatchEmpty {
						continue
					}
					entryIdx = resolveFallback(bi32, stepNum)
					break
				}
				ii := activeInfo[slot].seriesIdx
				bc := &baseCache[bi]
				if bc.cachedInfoIdx == ii {
					entryIdx = bc.cachedEntryIdx
					break
				}
				if bc.cachedInfoIdx >= 0 && len(flapMap) < maxInfoFlapEntries {
					if flapMap == nil {
						flapMap = make(map[[2]int32]int32)
					}
					flapMap[[2]int32{bi32, bc.cachedInfoIdx}] = bc.cachedEntryIdx
				}
				if existing, ok := flapMap[[2]int32{bi32, ii}]; ok {
					entryIdx = existing
				} else {
					baseMetric := mat[bi].Metric
					candAdded = candAdded[:0]
					for _, l := range idx.infoDataLabels[ii] {
						if !baseMetric.Has(l.Name) {
							candAdded = append(candAdded, l)
						}
					}
					entryIdx = resolveEntry(bi32, baseMetric, candAdded, 1, ii, nil, stepNum)
					if flapMap != nil && len(flapMap) < maxInfoFlapEntries {
						flapMap[[2]int32{bi32, ii}] = entryIdx
					}
				}
				bc.cachedInfoIdx = ii
				bc.cachedEntryIdx = entryIdx

			default:
				tOrd := idx.baseTargetOrd[bi]
				sStart, sEnd := idx.targetSlotOffsets[tOrd], idx.targetSlotOffsets[tOrd+1]
				curTuple = curTuple[:0]
				matchedCount := 0
				lastActiveII := int32(-1)
				for s := sStart; s < sEnd; s++ {
					if activeInfo[s].lastStep == stepNum {
						ii := activeInfo[s].seriesIdx
						curTuple = append(curTuple, ii)
						matchedCount++
						lastActiveII = ii
					} else {
						curTuple = append(curTuple, -1)
					}
				}
				if matchedCount == 0 {
					if !idx.allMatchersMatchEmpty {
						continue
					}
					entryIdx = resolveFallback(bi32, stepNum)
					break
				}
				bc := &baseCache[bi]
				off := baseTupleOff[bi]
				prev := lastTuples[off : off+int32(len(curTuple))]
				if slices.Equal(prev, curTuple) {
					entryIdx = bc.cachedEntryIdx
					break
				}
				if prev[0] != -2 {
					tupleKeyBuf = encodeTupleKey(tupleKeyBuf, bi32, prev)
					tupleFlap.put(tupleKeyBuf, bc.cachedEntryIdx)
				}
				tupleKeyBuf = encodeTupleKey(tupleKeyBuf, bi32, curTuple)
				if existing, ok := tupleFlap.get(tupleKeyBuf); ok {
					entryIdx = existing
				} else {
					baseMetric := mat[bi].Metric
					var err error
					candAdded, err = mergeMultiInfoLabels(candAdded[:0], baseMetric, curTuple, idx.infoDataLabels)
					if err != nil {
						ev.error(err)
					}
					entryIdx = resolveEntry(bi32, baseMetric, candAdded, matchedCount, lastActiveII, curTuple, stepNum)
					if tupleFlap.entries != nil {
						tupleFlap.put(tupleKeyBuf, entryIdx)
					}
				}
				copy(prev, curTuple)
				bc.cachedEntryIdx = entryIdx
			}

			bc := &baseCache[bi]
			bc.lastStep = stepNum
			bc.lastRunEntryIdx = entryIdx

			entry := &entries[entryIdx]
			if entry.dupSlot >= 0 {
				if dupLastStep[entry.dupSlot] == stepNum {
					ev.errorf("vector cannot contain metrics with the same labelset")
				}
				dupLastStep[entry.dupSlot] = stepNum
			}

			// Take &groups[entry.groupIdx] only after resolveEntry has completed any append.
			group := &groups[entry.groupIdx]
			if h == nil {
				switch op {
				case parser.SUM:
					if !group.seen {
						*group = groupedAggregation{
							seen:       true,
							floatValue: f,
							floatMean:  f,
							hasFloat:   true,
							groupCount: 1,
							dropName:   mat[bi].DropName,
						}
						continue
					}
					if !group.incompatibleHistograms {
						if mat[bi].DropName {
							group.dropName = true
						}
						group.hasFloat = true
						group.floatValue, group.floatKahanC = kahansum.Inc(f, group.floatValue, group.floatKahanC)
					}
					continue
				case parser.AVG:
					if !group.seen {
						*group = groupedAggregation{
							seen:       true,
							floatValue: f,
							floatMean:  f,
							hasFloat:   true,
							groupCount: 1,
							dropName:   mat[bi].DropName,
						}
						continue
					}
					if group.incompatibleHistograms {
						continue
					}
					if !group.floatIncrementalMean {
						newV, newC := kahansum.Inc(f, group.floatValue, group.floatKahanC)
						if !math.IsInf(newV, 0) {
							if mat[bi].DropName {
								group.dropName = true
							}
							group.groupCount++
							group.hasFloat = true
							group.floatValue, group.floatKahanC = newV, newC
							continue
						}
					}
				case parser.COUNT:
					if !group.seen {
						*group = groupedAggregation{
							seen:       true,
							floatValue: f,
							floatMean:  f,
							groupCount: 1,
							dropName:   mat[bi].DropName,
						}
						continue
					}
					if !group.incompatibleHistograms {
						if mat[bi].DropName {
							group.dropName = true
						}
						group.groupCount++
					}
					continue
				}
			}
			accumulateGroupSample(aggExpr, group, f, h, &mat[bi], &annos)
		}

		emitted := finalizeAggGroups(aggExpr, fParam, ts, numSteps, groups, result, &annos)
		tempNumSamples += emitted
		ev.currentSamples = tempNumSamples
		ev.samplesStats.UpdatePeak(ev.currentSamples)
		if ev.currentSamples > ev.maxSamples {
			ev.error(ErrTooManySamples(env))
		}
	}

	if aggExpr.Op == parser.QUANTILE {
		if fp.HasAnyNaN() {
			annos.Add(annotations.NewInvalidQuantileWarning(math.NaN(), aggExpr.Param.PositionRange()))
		}
		if fp.Max() > 1 {
			annos.Add(annotations.NewInvalidQuantileWarning(fp.Max(), aggExpr.Param.PositionRange()))
		}
		if fp.Min() < 0 {
			annos.Add(annotations.NewInvalidQuantileWarning(fp.Min(), aggExpr.Param.PositionRange()))
		}
	}

	// Remove empty result rows (for example histogram-only groups under min/max/stddev/stdvar/quantile).
	dst := 0
	for _, series := range result {
		if len(series.Floats) > 0 || len(series.Histograms) > 0 {
			result[dst] = series
			dst++
		}
	}
	result = result[:dst]
	return result, annos
}
