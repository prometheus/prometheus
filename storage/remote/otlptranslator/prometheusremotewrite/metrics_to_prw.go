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
// Provenance-includes-location: https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/95e8f8fdc2a9dc87230406c9a3cf02be4fd68bea/pkg/translator/prometheusremotewrite/metrics_to_prw.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: Copyright The OpenTelemetry Authors.

package prometheusremotewrite

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/otlptranslator"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
)

type PromoteResourceAttributes struct {
	promoteAll bool
	attrs      map[string]struct{}
}

type Settings struct {
	Namespace                         string
	ExternalLabels                    map[string]string
	DisableTargetInfo                 bool
	AddMetricSuffixes                 bool
	AllowUTF8                         bool
	PromoteResourceAttributes         *PromoteResourceAttributes
	KeepIdentifyingResourceAttributes bool
	ConvertHistogramsToNHCB           bool
	AllowDeltaTemporality             bool
	// LookbackDelta is the PromQL engine lookback delta.
	LookbackDelta time.Duration
	// PromoteScopeMetadata controls whether to promote OTel scope metadata to metric labels.
	PromoteScopeMetadata    bool
	EnableTypeAndUnitLabels bool
	// LabelNameUnderscoreSanitization controls whether to enable prepending of 'key' to labels
	// starting with '_'. Reserved labels starting with `__` are not modified.
	LabelNameUnderscoreSanitization bool
	// LabelNamePreserveMultipleUnderscores enables preserving of multiple
	// consecutive underscores in label names when AllowUTF8 is false.
	LabelNamePreserveMultipleUnderscores bool
	// EnableOpenMetricsFloatLabels formats classic histogram le and summary
	// quantile labels as OpenMetrics canonical floats instead of using
	// strconv.FormatFloat.
	EnableOpenMetricsFloatLabels bool
}

// cachedResourceLabels holds precomputed labels constant for all datapoints in a ResourceMetrics.
// These are computed once per ResourceMetrics boundary and reused for all datapoints.
type cachedResourceLabels struct {
	jobLabel       string        // from service.name + service.namespace.
	instanceLabel  string        // from service.instance.id.
	promotedLabels labels.Labels // promoted resource attributes.
	externalLabels map[string]string
}

// cachedScopeLabels holds precomputed scope metadata labels.
// These are computed once per ScopeMetrics boundary and reused for all datapoints.
type cachedScopeLabels struct {
	scopeName      string
	scopeVersion   string
	scopeSchemaURL string
	scopeAttrs     labels.Labels // otel_scope_* labels.
}

// PrometheusConverter converts from OTel write format to Prometheus remote write format.
type PrometheusConverter struct {
	everyN         everyNTimes
	scratchBuilder labels.ScratchBuilder
	// exemplarBuilder is separate from scratchBuilder so that, with dedupelabels, series
	// labels don't share a symbol table with exemplar values such as trace IDs.
	exemplarBuilder labels.ScratchBuilder
	builder         *labels.Builder
	appender        storage.AppenderV2
	// sortedAttrs, labelOps and labelOrder are scratch space for createAttributes.
	sortedAttrs []labels.Label
	labelOps    []labelOp
	labelOrder  []uint32
	// seenTargetInfo tracks target_info samples within a batch to prevent duplicates.
	seenTargetInfo map[targetInfoKey]struct{}

	// Label caching for optimization - computed once per resource/scope boundary.
	resourceLabels *cachedResourceLabels
	scopeLabels    *cachedScopeLabels
	labelNamer     otlptranslator.LabelNamer

	// sanitizedLabels caches the results of label name sanitization within a request.
	// This avoids repeated string allocations for the same label names.
	sanitizedLabels map[string]string

	// plusInfAnnots collects warning annotations about classic histogram data
	// points that define +Inf as an explicit bound. Reset on every FromMetrics
	// call.
	plusInfAnnots annotations.Annotations
	// collisionAnnots collects warning annotations about attribute names that
	// collide after label name sanitization, causing their values to be
	// concatenated. Reset on every FromMetrics call.
	collisionAnnots annotations.Annotations
	// recordedCollisions tracks the sanitized label names whose collision has
	// already been recorded during the current FromMetrics call, so that a
	// collision repeated across data points is recorded once instead of
	// rebuilding the annotation per data point. Reset on
	// every FromMetrics call.
	recordedCollisions map[string]struct{}
	// collisionSource records whether the attributes currently being converted are
	// data point or resource attributes, so collision warnings can name the source.
	collisionSource collisionAttrSource
}

// collisionAttrSource identifies which OTLP attribute source is being converted,
// so label-name collision warnings can name it. The zero value is data point,
// which covers every path except target_info (resource attributes).
type collisionAttrSource int

const (
	collisionFromDataPoint collisionAttrSource = iota
	collisionFromResource
)

func (s collisionAttrSource) String() string {
	if s == collisionFromResource {
		return "resource"
	}
	return "data point"
}

// targetInfoKey uniquely identifies a target_info sample by its labelset and timestamp.
type targetInfoKey struct {
	labelsHash uint64
	timestamp  int64
}

const maxSanitizedLabels = 64

func NewPrometheusConverter(appender storage.AppenderV2) *PrometheusConverter {
	c := &PrometheusConverter{}
	c.Reset(appender)
	return c
}

// Reset prepares c for conversion with appender. It must only be called after
// Commit or Rollback has completed on the previous appender. Passing nil clears
// request-local references before c is returned to a pool.
func (c *PrometheusConverter) Reset(appender storage.AppenderV2) {
	sanitizedLabels := c.sanitizedLabels
	if len(sanitizedLabels) > maxSanitizedLabels {
		sanitizedLabels = nil
	} else {
		clear(sanitizedLabels)
	}

	// Preserve only the bounded label cache across requests.
	*c = PrometheusConverter{
		appender:        appender,
		sanitizedLabels: sanitizedLabels,
	}

	if appender == nil {
		return
	}

	// Builders retain their input strings in backing arrays after Reset, so use
	// fresh builders for every request.
	c.scratchBuilder = labels.NewScratchBuilder(0)
	c.exemplarBuilder = labels.NewScratchBuilder(0)
	c.builder = labels.NewBuilder(labels.EmptyLabels())
	if c.sanitizedLabels == nil {
		c.sanitizedLabels = make(map[string]string, maxSanitizedLabels)
	}
}

// buildLabelName returns a sanitized label name, using the cache to avoid repeated allocations.
func (c *PrometheusConverter) buildLabelName(label string) (string, error) {
	if sanitized, ok := c.sanitizedLabels[label]; ok {
		return sanitized, nil
	}

	sanitized, err := c.labelNamer.Build(label)
	if err != nil {
		return "", err
	}
	c.sanitizedLabels[label] = sanitized
	return sanitized, nil
}

// buildPromotedLabelName is buildLabelName with a blank attribute key rejected
// up front. The name builder rejects a blank key with an error that does not
// identify the input as the cause, which answers the request with 500 rather
// than 400.
func (c *PrometheusConverter) buildPromotedLabelName(label string) (string, error) {
	if label == "" {
		return "", validateLabelName(label)
	}
	return c.buildLabelName(label)
}

func TranslatorMetricFromOtelMetric(metric pmetric.Metric) otlptranslator.Metric {
	m := otlptranslator.Metric{
		Name: metric.Name(),
		Unit: metric.Unit(),
		Type: otlptranslator.MetricTypeUnknown,
	}
	switch metric.Type() {
	case pmetric.MetricTypeGauge:
		m.Type = otlptranslator.MetricTypeGauge
	case pmetric.MetricTypeSum:
		if metric.Sum().IsMonotonic() {
			m.Type = otlptranslator.MetricTypeMonotonicCounter
		} else {
			m.Type = otlptranslator.MetricTypeNonMonotonicCounter
		}
	case pmetric.MetricTypeSummary:
		m.Type = otlptranslator.MetricTypeSummary
	case pmetric.MetricTypeHistogram:
		m.Type = otlptranslator.MetricTypeHistogram
	case pmetric.MetricTypeExponentialHistogram:
		m.Type = otlptranslator.MetricTypeExponentialHistogram
	}
	return m
}

type scope struct {
	name       string
	version    string
	schemaURL  string
	attributes pcommon.Map
}

func newScopeFromScopeMetrics(scopeMetrics pmetric.ScopeMetrics) scope {
	s := scopeMetrics.Scope()
	return scope{
		name:       s.Name(),
		version:    s.Version(),
		schemaURL:  scopeMetrics.SchemaUrl(),
		attributes: s.Attributes(),
	}
}

// FromMetrics appends pmetric.Metrics to storage.AppenderV2.
func (c *PrometheusConverter) FromMetrics(ctx context.Context, md pmetric.Metrics, settings Settings) (annots annotations.Annotations, errs error) {
	namer := otlptranslator.MetricNamer{
		Namespace:          settings.Namespace,
		WithMetricSuffixes: settings.AddMetricSuffixes,
		UTF8Allowed:        settings.AllowUTF8,
	}
	unitNamer := otlptranslator.UnitNamer{}
	c.everyN = everyNTimes{n: 128}
	c.seenTargetInfo = make(map[targetInfoKey]struct{})
	c.collisionAnnots = nil
	c.plusInfAnnots = nil
	c.recordedCollisions = nil
	c.collisionSource = collisionFromDataPoint
	defer func() {
		annots.Merge(c.collisionAnnots)
		annots.Merge(c.plusInfAnnots)
	}()
	resourceMetricsSlice := md.ResourceMetrics()

	for i := range resourceMetricsSlice.Len() {
		resourceMetrics := resourceMetricsSlice.At(i)
		resource := resourceMetrics.Resource()
		scopeMetricsSlice := resourceMetrics.ScopeMetrics()
		if err := c.setResourceContext(resource, settings); err != nil {
			errs = errors.Join(errs, err)
			continue
		}

		// keep track of the earliest and latest timestamp in the ResourceMetrics for
		// use with the "target" info metric
		earliestTimestamp := pcommon.Timestamp(math.MaxUint64)
		latestTimestamp := pcommon.Timestamp(0)
		for j := range scopeMetricsSlice.Len() {
			scopeMetrics := scopeMetricsSlice.At(j)
			scope := newScopeFromScopeMetrics(scopeMetrics)
			if err := c.setScopeContext(scope, settings); err != nil {
				errs = errors.Join(errs, err)
				continue
			}

			metricSlice := scopeMetrics.Metrics()

			// TODO: decide if instrumentation library information should be exported as labels
			for k := 0; k < metricSlice.Len(); k++ {
				if err := c.everyN.checkContext(ctx); err != nil {
					errs = errors.Join(errs, err)
					return annots, errs
				}

				metric := metricSlice.At(k)
				earliestTimestamp, latestTimestamp = findMinAndMaxTimestamps(metric, earliestTimestamp, latestTimestamp)
				temporality, hasTemporality, err := aggregationTemporality(metric)
				if err != nil {
					errs = errors.Join(errs, err)
					continue
				}

				if hasTemporality &&
					// Cumulative temporality is always valid.
					// Delta temporality is also valid if AllowDeltaTemporality is true.
					// All other temporality values are invalid.
					//nolint:staticcheck // QF1001 Applying De Morgan’s law would make the conditions harder to read.
					!(temporality == pmetric.AggregationTemporalityCumulative ||
						(settings.AllowDeltaTemporality && temporality == pmetric.AggregationTemporalityDelta)) {
					// Drop only this metric. Returning an error would roll back
					// the other metrics in the request as well.
					annots.Add(newCategorizedWarningf(WarningCategoryInvalidTemporality, "invalid temporality and type combination for metric %q", metric.Name()))
					continue
				}

				promName, err := namer.Build(TranslatorMetricFromOtelMetric(metric))
				if err != nil {
					errs = errors.Join(errs, err)
					continue
				}
				// The name is kept as it is when UTF-8 is allowed, so it has
				// to be a valid metric name on its own. It is checked here
				// rather than where the series are built, because addLabels
				// derives the __name__ of classic histogram and summary series
				// from it without going through extras.
				if err := validateMetricName(promName); err != nil {
					errs = errors.Join(errs, err)
					continue
				}

				appOpts := storage.AOptions{
					Metadata: metadata.Metadata{
						Type: otelMetricTypeToPromMetricType(metric),
						Unit: unitNamer.Build(metric.Unit()),
						Help: metric.Description(),
					},
					MetricFamilyName: promName,
				}

				// handle individual metrics based on type
				//exhaustive:enforce
				switch metric.Type() {
				case pmetric.MetricTypeGauge:
					dataPoints := metric.Gauge().DataPoints()
					if dataPoints.Len() == 0 {
						annots.Add(newCategorizedWarningf(WarningCategoryEmptyDataPoints, "empty data points. %s is dropped", metric.Name()))
						break
					}
					if err := c.addGaugeNumberDataPoints(ctx, dataPoints, settings, appOpts); err != nil {
						errs = errors.Join(errs, err)
						if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							return annots, errs
						}
					}
				case pmetric.MetricTypeSum:
					dataPoints := metric.Sum().DataPoints()
					if dataPoints.Len() == 0 {
						annots.Add(newCategorizedWarningf(WarningCategoryEmptyDataPoints, "empty data points. %s is dropped", metric.Name()))
						break
					}
					if err := c.addSumNumberDataPoints(ctx, dataPoints, settings, appOpts); err != nil {
						errs = errors.Join(errs, err)
						if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							return annots, errs
						}
					}
				case pmetric.MetricTypeHistogram:
					dataPoints := metric.Histogram().DataPoints()
					if dataPoints.Len() == 0 {
						annots.Add(newCategorizedWarningf(WarningCategoryEmptyDataPoints, "empty data points. %s is dropped", metric.Name()))
						break
					}
					if settings.ConvertHistogramsToNHCB {
						ws, err := c.addCustomBucketsHistogramDataPoints(
							ctx, dataPoints, settings, temporality, appOpts,
						)
						annots.Merge(ws)
						if err != nil {
							errs = errors.Join(errs, err)
							if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
								return annots, errs
							}
						}
					} else {
						if err := c.addHistogramDataPoints(ctx, dataPoints, settings, appOpts); err != nil {
							errs = errors.Join(errs, err)
							if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
								return annots, errs
							}
						}
					}
				case pmetric.MetricTypeExponentialHistogram:
					dataPoints := metric.ExponentialHistogram().DataPoints()
					if dataPoints.Len() == 0 {
						annots.Add(newCategorizedWarningf(WarningCategoryEmptyDataPoints, "empty data points. %s is dropped", metric.Name()))
						break
					}
					ws, err := c.addExponentialHistogramDataPoints(
						ctx,
						dataPoints,
						settings,
						temporality,
						appOpts,
					)
					annots.Merge(ws)
					if err != nil {
						errs = errors.Join(errs, err)
						if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							return annots, errs
						}
					}
				case pmetric.MetricTypeSummary:
					dataPoints := metric.Summary().DataPoints()
					if dataPoints.Len() == 0 {
						annots.Add(newCategorizedWarningf(WarningCategoryEmptyDataPoints, "empty data points. %s is dropped", metric.Name()))
						break
					}
					if err := c.addSummaryDataPoints(ctx, dataPoints, settings, appOpts); err != nil {
						errs = errors.Join(errs, err)
						if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							return annots, errs
						}
					}
				default:
					errs = errors.Join(errs, errors.New("unsupported metric type"))
				}
			}
		}
		if earliestTimestamp < pcommon.Timestamp(math.MaxUint64) {
			// We have at least one metric sample for this resource.
			// Generate a corresponding target_info series.
			if err := c.addResourceTargetInfo(resource, settings, earliestTimestamp.AsTime(), latestTimestamp.AsTime()); err != nil {
				errs = errors.Join(errs, err)
			}
		}
	}

	return annots, errs
}

func NewPromoteResourceAttributes(otlpCfg config.OTLPConfig) *PromoteResourceAttributes {
	attrs := otlpCfg.PromoteResourceAttributes
	if otlpCfg.PromoteAllResourceAttributes {
		attrs = otlpCfg.IgnoreResourceAttributes
	}
	attrsMap := make(map[string]struct{}, len(attrs))
	for _, s := range attrs {
		attrsMap[s] = struct{}{}
	}
	return &PromoteResourceAttributes{
		promoteAll: otlpCfg.PromoteAllResourceAttributes,
		attrs:      attrsMap,
	}
}

// LabelNameBuilder is a function that builds/sanitizes label names.
type LabelNameBuilder func(string) (string, error)

// addPromotedAttributes adds labels for promoted resourceAttributes to the builder.
func (s *PromoteResourceAttributes) addPromotedAttributes(builder *labels.Builder, resourceAttributes pcommon.Map, buildLabelName LabelNameBuilder) error {
	if s == nil {
		return nil
	}

	if s.promoteAll {
		var err error
		resourceAttributes.Range(func(name string, value pcommon.Value) bool {
			if _, exists := s.attrs[name]; !exists {
				var normalized string
				normalized, err = buildLabelName(name)
				if err != nil {
					return false
				}
				builder.Set(normalized, value.AsString())
			}
			return true
		})
		return err
	}
	var err error
	resourceAttributes.Range(func(name string, value pcommon.Value) bool {
		if _, exists := s.attrs[name]; exists {
			var normalized string
			normalized, err = buildLabelName(name)
			if err != nil {
				return false
			}
			builder.Set(normalized, value.AsString())
		}
		return true
	})
	return err
}

// setResourceContext precomputes and caches resource-level labels.
// Called once per ResourceMetrics boundary, before processing any datapoints.
// If an error is returned, resource level cache is reset.
func (c *PrometheusConverter) setResourceContext(resource pcommon.Resource, settings Settings) error {
	resourceAttrs := resource.Attributes()
	c.resourceLabels = &cachedResourceLabels{
		externalLabels: settings.ExternalLabels,
	}

	c.labelNamer = otlptranslator.LabelNamer{
		UTF8Allowed: settings.AllowUTF8,
		// The deprecated field is still the only way to opt into this
		// behaviour, which is exposed as a Prometheus config option.
		UnderscoreLabelSanitization: settings.LabelNameUnderscoreSanitization, //nolint:staticcheck
		PreserveMultipleUnderscores: settings.LabelNamePreserveMultipleUnderscores,
	}

	if serviceName, ok := resourceAttrs.Get(string(semconv.ServiceNameKey)); ok {
		val := serviceName.AsString()
		if serviceNamespace, ok := resourceAttrs.Get(string(semconv.ServiceNamespaceKey)); ok {
			val = serviceNamespace.AsString() + "/" + val
		}
		c.resourceLabels.jobLabel = val
	}

	if instance, ok := resourceAttrs.Get(string(semconv.ServiceInstanceIDKey)); ok {
		c.resourceLabels.instanceLabel = instance.AsString()
	}

	// These labels are merged into the label set of every datapoint of this
	// resource, and nothing sanitizes the values, so check them once here
	// instead of once per datapoint. The external labels come from the
	// Prometheus configuration, which is validated when it is loaded.
	if err := validateLabelValue(model.JobLabel, c.resourceLabels.jobLabel); err != nil {
		c.clearResourceContext()
		return err
	}
	if err := validateLabelValue(model.InstanceLabel, c.resourceLabels.instanceLabel); err != nil {
		c.clearResourceContext()
		return err
	}

	if settings.PromoteResourceAttributes != nil {
		c.builder.Reset(labels.EmptyLabels())
		if err := settings.PromoteResourceAttributes.addPromotedAttributes(c.builder, resourceAttrs, c.buildPromotedLabelName); err != nil {
			c.clearResourceContext()
			return err
		}
		c.resourceLabels.promotedLabels = c.builder.Labels()
		// Promoted attribute keys keep their original form when UTF-8 is
		// allowed, so the names need checking as well as the values.
		if err := validateLabels(c.resourceLabels.promotedLabels); err != nil {
			c.clearResourceContext()
			return err
		}
	}
	return nil
}

// setScopeContext precomputes and caches scope-level labels.
// Called once per ScopeMetrics boundary, before processing any metrics.
// If an error is returned, scope level cache is reset.
func (c *PrometheusConverter) setScopeContext(scope scope, settings Settings) error {
	if !settings.PromoteScopeMetadata || scope.name == "" {
		c.scopeLabels = nil
		return nil
	}

	c.scopeLabels = &cachedScopeLabels{
		scopeName:      scope.name,
		scopeVersion:   scope.version,
		scopeSchemaURL: scope.schemaURL,
	}
	c.builder.Reset(labels.EmptyLabels())
	var err error
	scope.attributes.Range(func(k string, v pcommon.Value) bool {
		var name string
		name, err = c.buildLabelName("otel_scope_" + k)
		if err != nil {
			return false
		}
		c.builder.Set(name, v.AsString())
		return true
	})
	if err != nil {
		c.scopeLabels = nil
		return err
	}

	c.scopeLabels.scopeAttrs = c.builder.Labels()
	// As in setResourceContext, these labels end up in every datapoint of this
	// scope, so they are checked once here.
	if err := validateLabels(c.scopeLabels.scopeAttrs); err != nil {
		c.scopeLabels = nil
		return err
	}
	for _, l := range []labels.Label{
		{Name: "otel_scope_name", Value: scope.name},
		{Name: "otel_scope_version", Value: scope.version},
		{Name: "otel_scope_schema_url", Value: scope.schemaURL},
	} {
		if err := validateLabelValue(l.Name, l.Value); err != nil {
			c.scopeLabels = nil
			return err
		}
	}
	return nil
}

// clearResourceContext clears cached labels between ResourceMetrics.
func (c *PrometheusConverter) clearResourceContext() {
	c.resourceLabels = nil
	c.scopeLabels = nil
}
