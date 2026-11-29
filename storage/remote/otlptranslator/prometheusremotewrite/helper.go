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
// Provenance-includes-location: https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/95e8f8fdc2a9dc87230406c9a3cf02be4fd68bea/pkg/translator/prometheusremotewrite/helper.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: Copyright The OpenTelemetry Authors.

package prometheusremotewrite

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/common/model"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
)

const (
	sumStr      = "_sum"
	countStr    = "_count"
	bucketStr   = "_bucket"
	leStr       = "le"
	quantileStr = "quantile"
	pInfStr     = "+Inf"
	// maxExemplarRunes is the maximum number of UTF-8 exemplar characters
	// according to the prometheus specification
	// https://github.com/prometheus/OpenMetrics/blob/v1.0.0/specification/OpenMetrics.md#exemplars
	maxExemplarRunes = 128
	// Trace and Span id keys are defined as part of the spec:
	// https://github.com/open-telemetry/opentelemetry-specification/blob/main/specification%2Fmetrics%2Fdatamodel.md#exemplars-2
	traceIDKey           = "trace_id"
	spanIDKey            = "span_id"
	targetMetricName     = "target_info"
	defaultLookbackDelta = 5 * time.Minute
)

// ErrInvalidLabels is returned when OTLP attributes do not form a valid
// Prometheus label set. It is wrapped in the error returned by FromMetrics so
// that callers can tell input that no retry can make acceptable apart from a
// server-side failure.
var ErrInvalidLabels = errors.New("invalid labels")

// validateLabelName returns an error if name cannot be stored as a label name.
// Only names that bypass buildLabelName need this, the sanitized ones are valid
// by construction.
func validateLabelName(name string) error {
	if !model.UTF8Validation.IsValidLabelName(name) {
		return fmt.Errorf("%w: invalid label name %q", ErrInvalidLabels, name)
	}
	return nil
}

// validateLabelValue returns an error if value cannot be stored as the value of
// the label name. No path in this package sanitizes values, so every value that
// reaches the builder has to be checked. The value of __name__ is checked with
// validateMetricName instead, and only where the final name is set: a __name__
// attribute is always overwritten by the metric name, so applying the metric
// name rules to the attribute value would reject input that produces a valid
// series.
func validateLabelValue(name, value string) error {
	if !model.LabelValue(value).IsValid() {
		return fmt.Errorf("%w: invalid value %q for label %q", ErrInvalidLabels, value, name)
	}
	return nil
}

// validateMetricName returns an error if name cannot be stored as the value of
// the __name__ label.
func validateMetricName(name string) error {
	if !model.UTF8Validation.IsValidMetricName(name) {
		return fmt.Errorf("%w: invalid metric name %q", ErrInvalidLabels, name)
	}
	return nil
}

// validateLabels returns an error if ls cannot be part of the label set of a
// series. It is meant for label sets that are built once per resource or per
// scope, where the cost of walking the whole set is spread over the datapoints
// they are merged into.
func validateLabels(ls labels.Labels) error {
	return ls.Validate(func(l labels.Label) error {
		if err := validateLabelName(l.Name); err != nil {
			return err
		}
		return validateLabelValue(l.Name, l.Value)
	})
}

// reservedLabelNames contains label names that should be filtered from
// OTLP attributes because they are set separately (via extras parameter).
// Allowing these through could create duplicate labels.
var reservedLabelNames = []string{
	model.MetricNameLabel, // "__name__" - set from metric name
}

// createAttributes creates a slice of Prometheus Labels with OTLP attributes and pairs of string values.
// Unpaired string values are ignored. String pairs overwrite OTLP labels if collisions happen and
// if logOnOverwrite is true, the overwrite is logged. Resulting label names are sanitized.
//
// This function requires for cached resource and scope labels to be set up first.
func (c *PrometheusConverter) createAttributes(
	attributes pcommon.Map,
	settings Settings,
	ignoreAttrs []string,
	logOnOverwrite bool,
	meta metadata.Metadata,
	extras ...string,
) (labels.Labels, error) {
	if c.resourceLabels == nil {
		return labels.EmptyLabels(), errors.New("createAttributes called without initializing resource context")
	}

	// Collect the attributes sorted by key, for consistent merging of keys which
	// collide when sanitized.
	// XXX: Should we always drop service namespace/service name/service instance ID from the labels
	// (as they get mapped to other Prometheus labels)?
	c.sortedAttrs = c.sortedAttrs[:0]
	attributes.Range(func(key string, value pcommon.Value) bool {
		if !slices.Contains(ignoreAttrs, key) {
			c.sortedAttrs = append(c.sortedAttrs, labels.Label{Name: key, Value: value.AsString()})
		}
		return true
	})
	slices.SortFunc(c.sortedAttrs, func(a, b labels.Label) int { return strings.Compare(a.Name, b.Name) })

	// Record every label change as an operation, in the order in which it applies.
	// They are applied below with one sort, instead of one lookup per label.
	c.labelOps = c.labelOps[:0]
	err := c.addLabelOps(settings, logOnOverwrite, meta, extras)
	// Apply the operations before the error check on purpose. If a label name fails to build,
	// the labels are dropped, but applying the operations added before the failing name
	// still records their collision warnings. FromMetrics returns these warnings with the error.
	c.applyLabelOps()
	if err != nil {
		return labels.EmptyLabels(), err
	}
	return c.scratchBuilder.Labels(), nil
}

// labelOpKind says how a labelOp changes the value of its label.
type labelOpKind uint8

const (
	// labelOpJoin appends the value to the current value with ";". It is used for
	// attributes, which can collide after name sanitization.
	labelOpJoin labelOpKind = iota
	// labelOpSetIfAbsent sets the value only if the label has no value yet.
	labelOpSetIfAbsent
	// labelOpOverwrite sets the value. An empty value removes the label.
	labelOpOverwrite
	// labelOpOverwriteLogged is labelOpOverwrite, but it logs when it replaces a value.
	labelOpOverwriteLogged
)

// labelOp is one change to one label, made by createAttributes.
type labelOp struct {
	name, value string
	kind        labelOpKind
}

func (c *PrometheusConverter) addLabelOp(name, value string, kind labelOpKind) {
	c.labelOps = append(c.labelOps, labelOp{name: name, value: value, kind: kind})
}

// addLabelOps adds the label operations of createAttributes to c.labelOps, in the order in
// which they apply. It stops at the first label name that cannot be built, and returns its
// error. The operations added before the error are still valid.
func (c *PrometheusConverter) addLabelOps(settings Settings, logOnOverwrite bool, meta metadata.Metadata, extras []string) error {
	for _, l := range c.sortedAttrs {
		// With UTF-8, names are not sanitized, so they can't collide.
		name := l.Name
		if settings.AllowUTF8 || name == "" {
			// When UTF-8 is allowed the key becomes the label name
			// unchanged, bypassing buildLabelName, so it has to be a valid
			// label name on its own. A blank one in particular breaks the
			// labels.Labels invariants, so it is rejected here, before the
			// name reaches the builder. A blank key is checked under every
			// strategy, because buildLabelName rejects it with an error that
			// does not identify the input as the cause, which answers the
			// request with 500 rather than 400.
			if err := validateLabelName(name); err != nil {
				return err
			}
		} else {
			var err error
			if name, err = c.buildLabelName(l.Name); err != nil {
				return err
			}
		}
		if err := validateLabelValue(l.Name, l.Value); err != nil {
			return err
		}
		c.addLabelOp(name, l.Value, labelOpJoin)
	}

	if settings.PromoteResourceAttributes != nil {
		// Merge cached promoted resource labels.
		c.resourceLabels.promotedLabels.Range(func(l labels.Label) {
			c.addLabelOp(l.Name, l.Value, labelOpSetIfAbsent)
		})
	}
	// Merge cached job/instance labels.
	if c.resourceLabels.jobLabel != "" {
		c.addLabelOp(model.JobLabel, c.resourceLabels.jobLabel, labelOpOverwrite)
	}
	if c.resourceLabels.instanceLabel != "" {
		c.addLabelOp(model.InstanceLabel, c.resourceLabels.instanceLabel, labelOpOverwrite)
	}
	// Merge cached external labels.
	for key, value := range c.resourceLabels.externalLabels {
		c.addLabelOp(key, value, labelOpSetIfAbsent)
	}

	if c.scopeLabels != nil {
		// Merge cached scope labels if scope promotion is enabled.
		c.scopeLabels.scopeAttrs.Range(func(l labels.Label) {
			c.addLabelOp(l.Name, l.Value, labelOpOverwrite)
		})
		c.addLabelOp("otel_scope_name", c.scopeLabels.scopeName, labelOpOverwrite)
		c.addLabelOp("otel_scope_version", c.scopeLabels.scopeVersion, labelOpOverwrite)
		c.addLabelOp("otel_scope_schema_url", c.scopeLabels.scopeSchemaURL, labelOpOverwrite)
	}

	if settings.EnableTypeAndUnitLabels {
		unitNamer := otlptranslator.UnitNamer{UTF8Allowed: settings.AllowUTF8}
		if meta.Type != model.MetricTypeUnknown {
			c.addLabelOp(model.MetricTypeLabel, strings.ToLower(string(meta.Type)), labelOpOverwrite)
		}
		if meta.Unit != "" {
			unit := unitNamer.Build(meta.Unit)
			if err := validateLabelValue(model.MetricUnitLabel, unit); err != nil {
				return err
			}
			c.addLabelOp(model.MetricUnitLabel, unit, labelOpOverwrite)
		}
	}

	extrasKind := labelOpOverwrite
	if logOnOverwrite {
		extrasKind = labelOpOverwriteLogged
	}
	for i := 0; i < len(extras); i += 2 {
		if i+1 >= len(extras) {
			break
		}

		name := extras[i]
		// internal labels should be maintained.
		if len(name) <= 4 || name[:2] != "__" || name[len(name)-2:] != "__" {
			var err error
			name, err = c.buildLabelName(name)
			if err != nil {
				return err
			}
		}
		if name == model.MetricNameLabel {
			if err := validateMetricName(extras[i+1]); err != nil {
				return err
			}
		} else if err := validateLabelValue(name, extras[i+1]); err != nil {
			return err
		}
		c.addLabelOp(name, extras[i+1], extrasKind)
	}
	return nil
}

// applyLabelOps applies c.labelOps and adds the resulting labels to c.scratchBuilder, sorted
// by name. A label with an empty value is the same as a missing label.
func (c *PrometheusConverter) applyLabelOps() {
	// Sort the positions of the operations instead of the operations: the sort moves elements
	// a lot, and a uint32 is cheaper to move than a labelOp. A stable sort keeps the
	// operations on the same label in the order in which they apply.
	ops := c.labelOps
	c.labelOrder = c.labelOrder[:0]
	for i := range ops {
		c.labelOrder = append(c.labelOrder, uint32(i))
	}
	slices.SortStableFunc(c.labelOrder, func(a, b uint32) int { return strings.Compare(ops[a].name, ops[b].name) })

	c.scratchBuilder.Reset()
	for i := 0; i < len(c.labelOrder); {
		name := ops[c.labelOrder[i]].name
		value := ""
		for ; i < len(c.labelOrder) && ops[c.labelOrder[i]].name == name; i++ {
			op := ops[c.labelOrder[i]]
			switch op.kind {
			case labelOpJoin:
				if value != "" {
					c.recordLabelCollision(c.sortedAttrs, name)
					value += ";" + op.value
				} else {
					value = op.value
				}
			case labelOpSetIfAbsent:
				if value == "" {
					value = op.value
				}
			case labelOpOverwriteLogged:
				if value != "" {
					log.Println("label " + name + " is overwritten. Check if Prometheus reserved labels are used.")
				}
				value = op.value
			case labelOpOverwrite:
				value = op.value
			}
		}
		if value != "" {
			c.scratchBuilder.Add(name, value)
		}
	}
}

// recordLabelCollision adds a warning annotation naming the original attribute
// keys that map to the same label name finalKey after sanitization, so that
// callers of FromMetrics can surface which attributes produced a concatenated
// label value. Name lookups hit the sanitizedLabels cache.
//
// Each finalKey is recorded at most once per FromMetrics call.
// Accepted limitation: if different attribute sets
// collide as the same finalKey within one call, only the first set is recorded.
func (c *PrometheusConverter) recordLabelCollision(sortedAttrs []labels.Label, finalKey string) {
	if _, ok := c.recordedCollisions[finalKey]; ok {
		return
	}

	var keys strings.Builder
	for _, l := range sortedAttrs {
		// No need to handle errors here.
		if name, err := c.buildLabelName(l.Name); err != nil || name != finalKey {
			continue
		}
		if keys.Len() > 0 {
			keys.WriteString(", ")
		}
		fmt.Fprintf(&keys, "%q", l.Name)
	}
	c.collisionAnnots.Add(newCategorizedWarningf(WarningCategoryLabelNameCollision,
		"OTLP %s attributes %s collide as label %q after name sanitization, values are concatenated with ';'",
		c.collisionSource.String(), keys.String(), finalKey))

	if c.recordedCollisions == nil {
		c.recordedCollisions = make(map[string]struct{}, 4)
	}
	c.recordedCollisions[finalKey] = struct{}{}
}

func aggregationTemporality(metric pmetric.Metric) (pmetric.AggregationTemporality, bool, error) {
	//exhaustive:enforce
	switch metric.Type() {
	case pmetric.MetricTypeGauge, pmetric.MetricTypeSummary:
		return 0, false, nil
	case pmetric.MetricTypeSum:
		return metric.Sum().AggregationTemporality(), true, nil
	case pmetric.MetricTypeHistogram:
		return metric.Histogram().AggregationTemporality(), true, nil
	case pmetric.MetricTypeExponentialHistogram:
		return metric.ExponentialHistogram().AggregationTemporality(), true, nil
	}
	return 0, false, fmt.Errorf("could not get aggregation temporality for %s as it has unsupported metric type %s", metric.Name(), metric.Type())
}

// addHistogramDataPoints adds OTel histogram data points to the corresponding Prometheus time series
// as classical histogram samples.
//
// Note that we can't convert to native histograms, since these have exponential buckets and don't line up
// with the user defined bucket boundaries of non-exponential OTel histograms.
// However, work is under way to resolve this shortcoming through a feature called native histograms custom buckets:
// https://github.com/prometheus/prometheus/issues/13485.
func (c *PrometheusConverter) addHistogramDataPoints(
	ctx context.Context,
	dataPoints pmetric.HistogramDataPointSlice,
	settings Settings,
	appOpts storage.AOptions,
) error {
	countMetricName := appOpts.MetricFamilyName + countStr
	bucketMetricName := appOpts.MetricFamilyName + bucketStr
	var sumMetricName string
	for x := 0; x < dataPoints.Len(); x++ {
		if err := c.everyN.checkContext(ctx); err != nil {
			return err
		}

		pt := dataPoints.At(x)
		// Clear stale exemplars from the previous data point to prevent
		// them from leaking into _sum and _count of this data point.
		appOpts.Exemplars = nil
		timestamp := convertTimeStamp(pt.Timestamp())
		startTimestamp := convertTimeStamp(pt.StartTimestamp())
		baseLabels, err := c.createAttributes(pt.Attributes(), settings, reservedLabelNames, false, appOpts.Metadata)
		if err != nil {
			return err
		}

		// If the sum is unset, it indicates the _sum metric point should be
		// omitted
		if pt.HasSum() {
			if sumMetricName == "" {
				sumMetricName = appOpts.MetricFamilyName + sumStr
			}
			// Treat sum as a sample in an individual TimeSeries.
			val := pt.Sum()
			if pt.Flags().NoRecordedValue() {
				val = math.Float64frombits(value.StaleNaN)
			}
			sumLabels := c.addLabels(sumMetricName, baseLabels)
			if _, err := c.appender.Append(0, sumLabels, startTimestamp, timestamp, val, nil, nil, appOpts); err != nil {
				return err
			}
		}

		// Treat count as a sample in an individual TimeSeries.
		val := float64(pt.Count())
		if pt.Flags().NoRecordedValue() {
			val = math.Float64frombits(value.StaleNaN)
		}
		countLabels := c.addLabels(countMetricName, baseLabels)
		if _, err := c.appender.Append(0, countLabels, startTimestamp, timestamp, val, nil, nil, appOpts); err != nil {
			return err
		}
		exemplars, err := c.getPromExemplars(ctx, pt.Exemplars())
		if err != nil {
			return err
		}
		nextExemplarIdx := 0

		// Cumulative count for conversion to cumulative histogram.
		var cumulativeCount uint64

		// Process each bound, based on histograms proto definition, # of buckets = # of explicit bounds + 1.
		for i := 0; i < pt.ExplicitBounds().Len() && i < pt.BucketCounts().Len(); i++ {
			if err := c.everyN.checkContext(ctx); err != nil {
				return err
			}

			bound := pt.ExplicitBounds().At(i)
			cumulativeCount += pt.BucketCounts().At(i)

			// The le="+Inf" series is synthesized from count below; emitting
			// this bound would write it a second time at the same timestamp.
			if math.IsInf(bound, 1) {
				c.plusInfAnnots.Add(newCategorizedWarningf(WarningCategoryHistogramPlusInfBound,
					"histogram data point has an explicit +Inf bound, le=\"+Inf\" is taken from count"))
				continue
			}

			// Find exemplars that belong to this bucket. Both exemplars and
			// buckets are sorted in ascending order.
			appOpts.Exemplars = appOpts.Exemplars[:0]
			for ; nextExemplarIdx < len(exemplars); nextExemplarIdx++ {
				ex := exemplars[nextExemplarIdx]
				if ex.Value > bound {
					// This exemplar belongs in a higher bucket.
					break
				}
				appOpts.Exemplars = append(appOpts.Exemplars, ex)
			}
			// Appenders require exemplars sorted by timestamp.
			slices.SortFunc(appOpts.Exemplars, exemplar.Compare)
			val := float64(cumulativeCount)
			if pt.Flags().NoRecordedValue() {
				val = math.Float64frombits(value.StaleNaN)
			}
			boundStr := formatFloatLabel(bound, settings.EnableOpenMetricsFloatLabels)
			bucketLabels := c.addLabels(bucketMetricName, baseLabels, leStr, boundStr)
			if _, err := c.appender.Append(0, bucketLabels, startTimestamp, timestamp, val, nil, nil, appOpts); err != nil {
				return err
			}
		}

		appOpts.Exemplars = exemplars[nextExemplarIdx:]
		slices.SortFunc(appOpts.Exemplars, exemplar.Compare)
		// Add le=+Inf bucket.
		val = float64(pt.Count())
		if pt.Flags().NoRecordedValue() {
			val = math.Float64frombits(value.StaleNaN)
		}
		infLabels := c.addLabels(bucketMetricName, baseLabels, leStr, pInfStr)
		if _, err := c.appender.Append(0, infLabels, startTimestamp, timestamp, val, nil, nil, appOpts); err != nil {
			return err
		}
	}

	return nil
}

func (c *PrometheusConverter) getPromExemplars(ctx context.Context, exemplars pmetric.ExemplarSlice) ([]exemplar.Exemplar, error) {
	if exemplars.Len() == 0 {
		return nil, nil
	}
	outputExemplars := make([]exemplar.Exemplar, 0, exemplars.Len())
	for i := 0; i < exemplars.Len(); i++ {
		if err := c.everyN.checkContext(ctx); err != nil {
			return nil, err
		}

		ex := exemplars.At(i)
		exemplarRunes := 0

		ts := timestamp.FromTime(ex.Timestamp().AsTime())
		newExemplar := exemplar.Exemplar{
			Ts:    ts,
			HasTs: ts != 0,
		}
		c.exemplarBuilder.Reset()
		switch ex.ValueType() {
		case pmetric.ExemplarValueTypeInt:
			newExemplar.Value = float64(ex.IntValue())
		case pmetric.ExemplarValueTypeDouble:
			newExemplar.Value = ex.DoubleValue()
		default:
			return nil, fmt.Errorf("unsupported exemplar value type: %v", ex.ValueType())
		}

		var hasTraceID, hasSpanID bool
		if traceID := ex.TraceID(); !traceID.IsEmpty() {
			hasTraceID = true
			val := hex.EncodeToString(traceID[:])
			exemplarRunes += utf8.RuneCountInString(traceIDKey) + utf8.RuneCountInString(val)
			c.exemplarBuilder.Add(traceIDKey, val)
		}
		if spanID := ex.SpanID(); !spanID.IsEmpty() {
			hasSpanID = true
			val := hex.EncodeToString(spanID[:])
			exemplarRunes += utf8.RuneCountInString(spanIDKey) + utf8.RuneCountInString(val)
			c.exemplarBuilder.Add(spanIDKey, val)
		}

		attrs := ex.FilteredAttributes()
		attrs.Range(func(key string, value pcommon.Value) bool {
			if isOverriddenByTraceContext(key, hasTraceID, hasSpanID) {
				return true
			}
			exemplarRunes += utf8.RuneCountInString(key) + utf8.RuneCountInString(value.AsString())
			return true
		})

		// Only append filtered attributes if it does not cause exemplar
		// labels to exceed the max number of runes.
		if exemplarRunes <= maxExemplarRunes {
			var attrErr error
			attrs.Range(func(key string, value pcommon.Value) bool {
				if isOverriddenByTraceContext(key, hasTraceID, hasSpanID) {
					return true
				}
				// Filtered attributes become exemplar labels unchanged under
				// every strategy, keys included, so both have to be checked
				// here.
				if attrErr = validateLabelName(key); attrErr != nil {
					return false
				}
				v := value.AsString()
				if attrErr = validateLabelValue(key, v); attrErr != nil {
					return false
				}
				c.exemplarBuilder.Add(key, v)
				return true
			})
			if attrErr != nil {
				return nil, attrErr
			}
		}
		c.exemplarBuilder.Sort()
		newExemplar.Labels = c.exemplarBuilder.Labels()
		outputExemplars = append(outputExemplars, newExemplar)
	}

	return outputExemplars, nil
}

// isOverriddenByTraceContext reports whether the exemplar filtered attribute
// with the given key collides with a trace_id or span_id label that was set
// from the exemplar's trace context. Such attributes are dropped, as the trace
// context takes precedence.
func isOverriddenByTraceContext(key string, hasTraceID, hasSpanID bool) bool {
	return (hasTraceID && key == traceIDKey) || (hasSpanID && key == spanIDKey)
}

// findMinAndMaxTimestamps returns the minimum of minTimestamp and the earliest timestamp in metric and
// the maximum of maxTimestamp and the latest timestamp in metric, respectively.
func findMinAndMaxTimestamps(metric pmetric.Metric, minTimestamp, maxTimestamp pcommon.Timestamp) (pcommon.Timestamp, pcommon.Timestamp) {
	// handle individual metric based on type
	//exhaustive:enforce
	switch metric.Type() {
	case pmetric.MetricTypeGauge:
		dataPoints := metric.Gauge().DataPoints()
		for x := 0; x < dataPoints.Len(); x++ {
			ts := dataPoints.At(x).Timestamp()
			minTimestamp = min(minTimestamp, ts)
			maxTimestamp = max(maxTimestamp, ts)
		}
	case pmetric.MetricTypeSum:
		dataPoints := metric.Sum().DataPoints()
		for x := 0; x < dataPoints.Len(); x++ {
			ts := dataPoints.At(x).Timestamp()
			minTimestamp = min(minTimestamp, ts)
			maxTimestamp = max(maxTimestamp, ts)
		}
	case pmetric.MetricTypeHistogram:
		dataPoints := metric.Histogram().DataPoints()
		for x := 0; x < dataPoints.Len(); x++ {
			ts := dataPoints.At(x).Timestamp()
			minTimestamp = min(minTimestamp, ts)
			maxTimestamp = max(maxTimestamp, ts)
		}
	case pmetric.MetricTypeExponentialHistogram:
		dataPoints := metric.ExponentialHistogram().DataPoints()
		for x := 0; x < dataPoints.Len(); x++ {
			ts := dataPoints.At(x).Timestamp()
			minTimestamp = min(minTimestamp, ts)
			maxTimestamp = max(maxTimestamp, ts)
		}
	case pmetric.MetricTypeSummary:
		dataPoints := metric.Summary().DataPoints()
		for x := 0; x < dataPoints.Len(); x++ {
			ts := dataPoints.At(x).Timestamp()
			minTimestamp = min(minTimestamp, ts)
			maxTimestamp = max(maxTimestamp, ts)
		}
	}
	return minTimestamp, maxTimestamp
}

func (c *PrometheusConverter) addSummaryDataPoints(
	ctx context.Context,
	dataPoints pmetric.SummaryDataPointSlice,
	settings Settings,
	appOpts storage.AOptions,
) error {
	for x := 0; x < dataPoints.Len(); x++ {
		if err := c.everyN.checkContext(ctx); err != nil {
			return err
		}

		pt := dataPoints.At(x)
		timestamp := convertTimeStamp(pt.Timestamp())
		startTimestamp := convertTimeStamp(pt.StartTimestamp())
		baseLabels, err := c.createAttributes(pt.Attributes(), settings, reservedLabelNames, false, appOpts.Metadata)
		if err != nil {
			return err
		}

		// treat sum as a sample in an individual TimeSeries
		val := pt.Sum()
		if pt.Flags().NoRecordedValue() {
			val = math.Float64frombits(value.StaleNaN)
		}
		sumLabels := c.addLabels(appOpts.MetricFamilyName+sumStr, baseLabels)
		if _, err := c.appender.Append(0, sumLabels, startTimestamp, timestamp, val, nil, nil, appOpts); err != nil {
			return err
		}

		// treat count as a sample in an individual TimeSeries
		val = float64(pt.Count())
		if pt.Flags().NoRecordedValue() {
			val = math.Float64frombits(value.StaleNaN)
		}
		countLabels := c.addLabels(appOpts.MetricFamilyName+countStr, baseLabels)
		if _, err := c.appender.Append(0, countLabels, startTimestamp, timestamp, val, nil, nil, appOpts); err != nil {
			return err
		}

		// process each percentile/quantile
		for i := 0; i < pt.QuantileValues().Len(); i++ {
			qt := pt.QuantileValues().At(i)
			val = qt.Value()
			if pt.Flags().NoRecordedValue() {
				val = math.Float64frombits(value.StaleNaN)
			}
			percentileStr := formatFloatLabel(qt.Quantile(), settings.EnableOpenMetricsFloatLabels)
			qtlabels := c.addLabels(appOpts.MetricFamilyName, baseLabels, quantileStr, percentileStr)
			if _, err := c.appender.Append(0, qtlabels, startTimestamp, timestamp, val, nil, nil, appOpts); err != nil {
				return err
			}
		}
	}

	return nil
}

// formatFloatLabel formats a classic histogram le or summary quantile label value.
func formatFloatLabel(v float64, openMetricsFloat bool) string {
	if openMetricsFloat {
		return labels.FormatOpenMetricsFloat(v)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// addLabels returns a copy of baseLabels, adding to it the pair model.MetricNameLabel=name.
// If extras are provided, corresponding label pairs are also added to the returned slice.
// If extras is uneven length, the last (unpaired) extra will be ignored.
func (c *PrometheusConverter) addLabels(name string, baseLabels labels.Labels, extras ...string) labels.Labels {
	c.builder.Reset(baseLabels)

	n := len(extras)
	n -= n % 2
	for extrasIdx := 0; extrasIdx < n; extrasIdx += 2 {
		c.builder.Set(extras[extrasIdx], extras[extrasIdx+1])
	}
	c.builder.Set(model.MetricNameLabel, name)
	return c.builder.Labels()
}

// addResourceTargetInfo converts the resource to the target info metric.
func (c *PrometheusConverter) addResourceTargetInfo(resource pcommon.Resource, settings Settings, earliestTimestamp, latestTimestamp time.Time) error {
	if settings.DisableTargetInfo {
		return nil
	}

	attributes := resource.Attributes()
	if attributes.Len() == 0 {
		return nil
	}
	identifyingAttrs := []string{
		string(semconv.ServiceNamespaceKey),
		string(semconv.ServiceNameKey),
		string(semconv.ServiceInstanceIDKey),
	}
	nonIdentifyingAttrsCount := attributes.Len()
	for _, a := range identifyingAttrs {
		_, haveAttr := attributes.Get(a)
		if haveAttr {
			nonIdentifyingAttrsCount--
		}
	}
	if !settings.KeepIdentifyingResourceAttributes && nonIdentifyingAttrsCount == 0 {
		// If we only have job + instance, then target_info isn't useful, so don't add it.
		return nil
	}

	name := targetMetricName
	if settings.Namespace != "" {
		name = settings.Namespace + "_" + name
	}

	settings.PromoteResourceAttributes = nil
	if settings.KeepIdentifyingResourceAttributes {
		// Do not pass identifying attributes as ignoreAttrs below.
		identifyingAttrs = nil
	}
	appOpts := storage.AOptions{
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Target metadata",
		},
		MetricFamilyName: name,
	}
	// TODO: should target info have the __type__ metadata label?
	// target_info is a resource-level metric and should not include scope labels.
	// Temporarily clear scope labels for this call.
	savedScopeLabels := c.scopeLabels
	c.scopeLabels = nil
	c.collisionSource = collisionFromResource
	lbls, err := c.createAttributes(attributes, settings, identifyingAttrs, false, metadata.Metadata{}, model.MetricNameLabel, name)
	c.collisionSource = collisionFromDataPoint
	c.scopeLabels = savedScopeLabels
	if err != nil {
		return err
	}
	haveIdentifier := false
	lbls.Range(func(l labels.Label) {
		if l.Name == model.JobLabel || l.Name == model.InstanceLabel {
			haveIdentifier = true
		}
	})

	if !haveIdentifier {
		// We need at least one identifying label to generate target_info.
		return nil
	}

	// Generate target_info samples starting at earliestTimestamp and ending at latestTimestamp,
	// with a sample at every interval between them.
	// Use an interval corresponding to half of the lookback delta, to ensure that target_info samples are found
	// for the entirety of the relevant period.
	if settings.LookbackDelta == 0 {
		settings.LookbackDelta = defaultLookbackDelta
	}
	interval := settings.LookbackDelta / 2

	// Deduplicate target_info samples with the same labelset and timestamp across
	// multiple resources in the same batch.
	labelsHash := lbls.Hash()

	var key targetInfoKey
	for timestamp := earliestTimestamp; timestamp.Before(latestTimestamp); timestamp = timestamp.Add(interval) {
		timestampMs := timestamp.UnixMilli()
		key = targetInfoKey{
			labelsHash: labelsHash,
			timestamp:  timestampMs,
		}
		if _, exists := c.seenTargetInfo[key]; exists {
			// Skip duplicate.
			continue
		}

		c.seenTargetInfo[key] = struct{}{}
		_, err = c.appender.Append(0, lbls, 0, timestampMs, 1.0, nil, nil, appOpts)
		if err != nil {
			return err
		}
	}

	// Append the final sample at latestTimestamp.
	finalTimestampMs := latestTimestamp.UnixMilli()
	key = targetInfoKey{
		labelsHash: labelsHash,
		timestamp:  finalTimestampMs,
	}
	if _, exists := c.seenTargetInfo[key]; exists {
		return nil
	}

	c.seenTargetInfo[key] = struct{}{}
	_, err = c.appender.Append(0, lbls, 0, finalTimestampMs, 1.0, nil, nil, appOpts)
	return err
}

// convertTimeStamp converts OTLP timestamp in ns to timestamp in ms.
func convertTimeStamp(timestamp pcommon.Timestamp) int64 {
	return int64(timestamp) / 1_000_000
}
