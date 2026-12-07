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
// Provenance-includes-location: https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/debbf30360b8d3a0ded8db09c4419d2a9c99b94a/pkg/translator/prometheusremotewrite/helper_test.go
// Provenance-includes-license: Apache-2.0
// Provenance-includes-copyright: Copyright The OpenTelemetry Authors.

package prometheusremotewrite

import (
	"context"
	"io"
	"log"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/otlptranslator"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/internal/otlpglob"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/teststorage"
	"github.com/prometheus/prometheus/util/testutil"
)

type sample = teststorage.Sample

func TestPrometheusConverter_createAttributes(t *testing.T) {
	resourceAttrs := map[string]string{
		"service.name":        "service name",
		"service.instance.id": "service ID",
		"existent-attr":       "resource value",
		// This one is for testing conflict with metric attribute.
		"metric-attr": "resource value",
		// This one is for testing conflict with auto-generated job attribute.
		"job": "resource value",
		// This one is for testing conflict with auto-generated instance attribute.
		"instance": "resource value",
	}
	scopeAttrs := pcommon.NewMap()
	scopeAttrs.FromRaw(map[string]any{
		"attr1": "value1",
		"attr2": "value2",
	})
	defaultScope := scope{
		name:       "test-scope",
		version:    "1.0.0",
		schemaURL:  "https://schema.com",
		attributes: scopeAttrs,
	}

	resource := pcommon.NewResource()
	for k, v := range resourceAttrs {
		resource.Attributes().PutStr(k, v)
	}
	attrs := pcommon.NewMap()
	attrs.PutStr("metric-attr", "metric value")
	attrs.PutStr("metric-attr-other", "metric value other")

	// Setup resources with underscores for sanitization tests
	resourceAttrsWithUnderscores := map[string]string{
		"service.name":        "service name",
		"service.instance.id": "service ID",
		"_private":            "private value",
		"__reserved__":        "reserved value",
		"label___multi":       "multi value",
	}
	resourceWithUnderscores := pcommon.NewResource()
	for k, v := range resourceAttrsWithUnderscores {
		resourceWithUnderscores.Attributes().PutStr(k, v)
	}
	attrsWithUnderscores := pcommon.NewMap()
	attrsWithUnderscores.PutStr("_metric_private", "private metric")
	attrsWithUnderscores.PutStr("metric___multi", "multi metric")

	// Attribute names that collide after sanitization (`.` and `-` both map to `_`).
	collidingAttrs := pcommon.NewMap()
	collidingAttrs.PutStr("a.b", "1")
	collidingAttrs.PutStr("a_b", "2")
	tripleCollidingAttrs := pcommon.NewMap()
	tripleCollidingAttrs.PutStr("a-b", "1")
	tripleCollidingAttrs.PutStr("a.b", "2")
	tripleCollidingAttrs.PutStr("a_b", "3")
	// Two independent collision groups in one attribute set.
	multiGroupCollidingAttrs := pcommon.NewMap()
	multiGroupCollidingAttrs.PutStr("a.b", "1")
	multiGroupCollidingAttrs.PutStr("a_b", "2")
	multiGroupCollidingAttrs.PutStr("c.d", "3")
	multiGroupCollidingAttrs.PutStr("c_d", "4")
	// A colliding group plus an attribute that does not participate in it.
	collisionWithExtraAttrs := pcommon.NewMap()
	collisionWithExtraAttrs.PutStr("a.b", "1")
	collisionWithExtraAttrs.PutStr("a_b", "2")
	collisionWithExtraAttrs.PutStr("unrelated", "9")

	testCases := []struct {
		name                                 string
		resource                             pcommon.Resource
		attrs                                pcommon.Map
		scope                                scope
		promoteAllResourceAttributes         bool
		promoteResourceAttributes            []string
		promoteScope                         bool
		ignoreResourceAttributes             []string
		resourceConstantLabels               *config.OTLPResourceConstantLabels
		allowUTF8                            bool
		ignoreAttrs                          []string
		labelNameUnderscoreSanitization      bool
		labelNamePreserveMultipleUnderscores bool
		expectedLabels                       labels.Labels
		expectedCollisionWarnings            []string
	}{
		{
			name:                      "Successful conversion without resource attribute promotion and without scope promotion",
			scope:                     defaultScope,
			promoteScope:              false,
			promoteResourceAttributes: nil,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name:                      "Successful conversion without resource attribute promotion and with scope promotion",
			scope:                     defaultScope,
			promoteScope:              true,
			promoteResourceAttributes: nil,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
				"otel_scope_name", defaultScope.name,
				"otel_scope_schema_url", defaultScope.schemaURL,
				"otel_scope_version", defaultScope.version,
				"otel_scope_attr1", "value1",
				"otel_scope_attr2", "value2",
			),
		},
		{
			name:                      "Successful conversion without resource attribute promotion and with scope promotion, but without scope",
			scope:                     scope{},
			promoteResourceAttributes: nil,
			promoteScope:              true,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name:                      "Successful conversion with some attributes ignored",
			promoteResourceAttributes: nil,
			ignoreAttrs:               []string{"metric-attr-other"},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
			),
		},
		{
			name:                      "Successful conversion with some attributes ignored and with scope promotion",
			scope:                     defaultScope,
			promoteScope:              true,
			promoteResourceAttributes: nil,
			ignoreAttrs:               []string{"metric-attr-other"},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"otel_scope_name", defaultScope.name,
				"otel_scope_schema_url", defaultScope.schemaURL,
				"otel_scope_version", defaultScope.version,
				"otel_scope_attr1", "value1",
				"otel_scope_attr2", "value2",
			),
		},
		{
			name:                      "Successful conversion with resource attribute promotion and with scope promotion",
			scope:                     defaultScope,
			promoteResourceAttributes: []string{"non-existent-attr", "existent-attr"},
			promoteScope:              true,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
				"existent_attr", "resource value",
				"otel_scope_name", defaultScope.name,
				"otel_scope_schema_url", defaultScope.schemaURL,
				"otel_scope_version", defaultScope.version,
				"otel_scope_attr1", "value1",
				"otel_scope_attr2", "value2",
			),
		},
		{
			name:                      "Successful conversion with resource attribute promotion and with scope promotion, conflicting resource attributes are ignored",
			scope:                     defaultScope,
			promoteScope:              true,
			promoteResourceAttributes: []string{"non-existent-attr", "existent-attr", "metric-attr", "job", "instance"},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"existent_attr", "resource value",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
				"otel_scope_name", defaultScope.name,
				"otel_scope_schema_url", defaultScope.schemaURL,
				"otel_scope_version", defaultScope.version,
				"otel_scope_attr1", "value1",
				"otel_scope_attr2", "value2",
			),
		},
		{
			name:                      "Successful conversion with resource attribute promotion and with scope promotion, attributes are only promoted once",
			scope:                     defaultScope,
			promoteScope:              true,
			promoteResourceAttributes: []string{"existent-attr", "existent-attr"},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"existent_attr", "resource value",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
				"otel_scope_name", defaultScope.name,
				"otel_scope_schema_url", defaultScope.schemaURL,
				"otel_scope_version", defaultScope.version,
				"otel_scope_attr1", "value1",
				"otel_scope_attr2", "value2",
			),
		},
		{
			name:                         "Successful conversion promoting all resource attributes and with scope promotion",
			scope:                        defaultScope,
			promoteAllResourceAttributes: true,
			promoteScope:                 true,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"existent_attr", "resource value",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
				"service_name", "service name",
				"service_instance_id", "service ID",
				"otel_scope_name", defaultScope.name,
				"otel_scope_schema_url", defaultScope.schemaURL,
				"otel_scope_version", defaultScope.version,
				"otel_scope_attr1", "value1",
				"otel_scope_attr2", "value2",
			),
		},
		{
			name:                         "Successful conversion promoting all resource attributes and with scope promotion, ignoring 'service.instance.id'",
			scope:                        defaultScope,
			promoteScope:                 true,
			promoteAllResourceAttributes: true,
			ignoreResourceAttributes: []string{
				"service.instance.id",
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"existent_attr", "resource value",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
				"service_name", "service name",
				"otel_scope_name", defaultScope.name,
				"otel_scope_schema_url", defaultScope.schemaURL,
				"otel_scope_version", defaultScope.version,
				"otel_scope_attr1", "value1",
				"otel_scope_attr2", "value2",
			),
		},
		// ResourceConstantLabels test cases.
		{
			name:                   "ResourceConstantLabels empty block promotes no resource attributes",
			resourceConstantLabels: &config.OTLPResourceConstantLabels{},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels exact and wildcard included with excluded precedence",
			resource: func() pcommon.Resource {
				r := pcommon.NewResource()
				r.Attributes().PutStr("service.name", "service name")
				r.Attributes().PutStr("service.instance.id", "service ID")
				r.Attributes().PutStr("k8s.cluster.name", "prod")
				r.Attributes().PutStr("k8s.namespace.name", "payments")
				r.Attributes().PutStr("k8s.pod.uid", "uid-1")
				r.Attributes().PutStr("k8s.pod.name", "pod-1")
				r.Attributes().PutStr("K8s.upper", "ignored-case")
				r.Attributes().PutStr("env.a", "one-char")
				r.Attributes().PutStr("env.é", "utf8-char")
				r.Attributes().PutStr("env.ab", "two-chars")
				r.Attributes().PutStr("host.name", "node-1")
				r.Attributes().PutStr("other.attr", "ignored")
				return r
			}(),
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"host.name", "k8s.*", "env.?"},
				Excluded: []string{"k8s.pod.*"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"env_", "utf8-char",
				"env_a", "one-char",
				"host_name", "node-1",
				"instance", "service ID",
				"job", "service name",
				"k8s_cluster_name", "prod",
				"k8s_namespace_name", "payments",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels matches original keys before label sanitization",
			resource: func() pcommon.Resource {
				r := pcommon.NewResource()
				r.Attributes().PutStr("service.name", "service name")
				r.Attributes().PutStr("service.instance.id", "service ID")
				r.Attributes().PutStr("k8s.cluster.name", "prod")
				return r
			}(),
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"k8s_*"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels with UTF-8 enabled preserves original label names",
			resource: func() pcommon.Resource {
				r := pcommon.NewResource()
				r.Attributes().PutStr("service.name", "service name")
				r.Attributes().PutStr("service.instance.id", "service ID")
				r.Attributes().PutStr("k8s.cluster.name", "prod")
				r.Attributes().PutStr("k8s.pod.uid", "uid-1")
				return r
			}(),
			allowUTF8: true,
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"k8s.*"},
				Excluded: []string{"*.uid"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"k8s.cluster.name", "prod",
				"metric-attr", "metric value",
				"metric-attr-other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels included star with excluded promotes all non-excluded",
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"*"},
				Excluded: []string{"service.*"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"existent_attr", "resource value",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels excluded only promotes all non-excluded",
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Excluded: []string{"service.*"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"existent_attr", "resource value",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels excluded star overrides included star",
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"*"},
				Excluded: []string{"*"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels exact overlap prefers excluded",
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"existent-attr"},
				Excluded: []string{"existent-attr"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels multi-star included matches all non-excluded",
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"existent-attr", "**"},
				Excluded: []string{"service.*"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"existent_attr", "resource value",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "ResourceConstantLabels excluded multi-star overrides included",
			resourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"*"},
				Excluded: []string{"**"},
			},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "Legacy promote_resource_attributes does not expand wildcards",
			resource: func() pcommon.Resource {
				r := pcommon.NewResource()
				r.Attributes().PutStr("service.name", "service name")
				r.Attributes().PutStr("service.instance.id", "service ID")
				r.Attributes().PutStr("k8s.cluster.name", "prod")
				return r
			}(),
			promoteResourceAttributes: []string{"k8s.*"},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name: "Legacy ignore_resource_attributes does not expand wildcards",
			resource: func() pcommon.Resource {
				r := pcommon.NewResource()
				r.Attributes().PutStr("service.name", "service name")
				r.Attributes().PutStr("service.instance.id", "service ID")
				r.Attributes().PutStr("k8s.cluster.name", "prod")
				return r
			}(),
			promoteAllResourceAttributes: true,
			ignoreResourceAttributes:     []string{"k8s.*"},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"k8s_cluster_name", "prod",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
				"service_instance_id", "service ID",
				"service_name", "service name",
			),
		},
		// Label sanitization test cases
		{
			name:                                 "Underscore sanitization enabled - prepends key_ to labels starting with single _",
			resource:                             resourceWithUnderscores,
			attrs:                                attrsWithUnderscores,
			promoteResourceAttributes:            []string{"_private"},
			labelNameUnderscoreSanitization:      true,
			labelNamePreserveMultipleUnderscores: true,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"key_private", "private value",
				"key_metric_private", "private metric",
				"metric___multi", "multi metric",
			),
		},
		{
			name:                                 "Underscore sanitization disabled - keeps labels with _ as-is",
			resource:                             resourceWithUnderscores,
			attrs:                                attrsWithUnderscores,
			promoteResourceAttributes:            []string{"_private"},
			labelNameUnderscoreSanitization:      false,
			labelNamePreserveMultipleUnderscores: true,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"_private", "private value",
				"_metric_private", "private metric",
				"metric___multi", "multi metric",
			),
		},
		{
			name:                                 "Multiple underscores preserved - keeps consecutive underscores",
			resource:                             resourceWithUnderscores,
			attrs:                                attrsWithUnderscores,
			promoteResourceAttributes:            []string{"label___multi"},
			labelNameUnderscoreSanitization:      false,
			labelNamePreserveMultipleUnderscores: true,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"label___multi", "multi value",
				"_metric_private", "private metric",
				"metric___multi", "multi metric",
			),
		},
		{
			name:                                 "Multiple underscores collapsed - collapses to single underscore",
			resource:                             resourceWithUnderscores,
			attrs:                                attrsWithUnderscores,
			promoteResourceAttributes:            []string{"label___multi"},
			labelNameUnderscoreSanitization:      false,
			labelNamePreserveMultipleUnderscores: false,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"label_multi", "multi value",
				"_metric_private", "private metric",
				"metric_multi", "multi metric",
			),
		},
		{
			name:                                 "Both sanitization options enabled",
			resource:                             resourceWithUnderscores,
			attrs:                                attrsWithUnderscores,
			promoteResourceAttributes:            []string{"_private", "label___multi"},
			labelNameUnderscoreSanitization:      true,
			labelNamePreserveMultipleUnderscores: true,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"key_private", "private value",
				"label___multi", "multi value",
				"key_metric_private", "private metric",
				"metric___multi", "multi metric",
			),
		},
		{
			name:                                 "Both sanitization options disabled",
			resource:                             resourceWithUnderscores,
			attrs:                                attrsWithUnderscores,
			promoteResourceAttributes:            []string{"_private", "label___multi"},
			labelNameUnderscoreSanitization:      false,
			labelNamePreserveMultipleUnderscores: false,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"_private", "private value",
				"label_multi", "multi value",
				"_metric_private", "private metric",
				"metric_multi", "multi metric",
			),
		},
		{
			name:                                 "Reserved labels (starting with __) are never modified",
			resource:                             resourceWithUnderscores,
			attrs:                                attrsWithUnderscores,
			promoteResourceAttributes:            []string{"__reserved__"},
			labelNameUnderscoreSanitization:      true,
			labelNamePreserveMultipleUnderscores: false,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"__reserved__", "reserved value",
				"key_metric_private", "private metric",
				"metric_multi", "multi metric",
			),
		},
		{
			name:                      "__name__ attribute is filtered when passed in ignoreAttrs",
			promoteResourceAttributes: nil,
			ignoreAttrs:               []string{model.MetricNameLabel},
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"instance", "service ID",
				"job", "service name",
				"metric_attr", "metric value",
				"metric_attr_other", "metric value other",
			),
		},
		{
			name:  "Attributes colliding after sanitization are concatenated and recorded as a warning",
			attrs: collidingAttrs,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"a_b", "1;2",
				"instance", "service ID",
				"job", "service name",
			),
			expectedCollisionWarnings: []string{
				`OTLP data point attributes "a.b", "a_b" collide as label "a_b" after name sanitization, values are concatenated with ';'`,
			},
		},
		{
			name:  "Three colliding attributes report all names in concatenation order",
			attrs: tripleCollidingAttrs,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"a_b", "1;2;3",
				"instance", "service ID",
				"job", "service name",
			),
			expectedCollisionWarnings: []string{
				`OTLP data point attributes "a-b", "a.b", "a_b" collide as label "a_b" after name sanitization, values are concatenated with ';'`,
			},
		},
		{
			name:  "Multiple independent collision groups each produce a distinct warning",
			attrs: multiGroupCollidingAttrs,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"a_b", "1;2",
				"c_d", "3;4",
				"instance", "service ID",
				"job", "service name",
			),
			expectedCollisionWarnings: []string{
				`OTLP data point attributes "a.b", "a_b" collide as label "a_b" after name sanitization, values are concatenated with ';'`,
				`OTLP data point attributes "c.d", "c_d" collide as label "c_d" after name sanitization, values are concatenated with ';'`,
			},
		},
		{
			name:  "Attributes not participating in a collision are excluded from the warning",
			attrs: collisionWithExtraAttrs,
			expectedLabels: labels.FromStrings(
				"__name__", "test_metric",
				"a_b", "1;2",
				"instance", "service ID",
				"job", "service name",
				"unrelated", "9",
			),
			expectedCollisionWarnings: []string{
				`OTLP data point attributes "a.b", "a_b" collide as label "a_b" after name sanitization, values are concatenated with ';'`,
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
			settings := Settings{
				AllowUTF8: tc.allowUTF8,
				PromoteResourceAttributes: NewPromoteResourceAttributes(config.OTLPConfig{
					PromoteAllResourceAttributes: tc.promoteAllResourceAttributes,
					PromoteResourceAttributes:    tc.promoteResourceAttributes,
					IgnoreResourceAttributes:     tc.ignoreResourceAttributes,
					ResourceConstantLabels:       tc.resourceConstantLabels,
				}),
				PromoteScopeMetadata:                 tc.promoteScope,
				LabelNameUnderscoreSanitization:      tc.labelNameUnderscoreSanitization,
				LabelNamePreserveMultipleUnderscores: tc.labelNamePreserveMultipleUnderscores,
			}
			// Use test case specific resource/attrs if provided, otherwise use defaults
			// Check if tc.resource is initialized (non-zero) by trying to get its attributes
			testResource := resource
			testAttrs := attrs
			// For pcommon types, we can check if they're non-zero by seeing if they have attributes
			// Since zero-initialized Resource is not valid, we use a simple heuristic:
			// if the struct has been explicitly set in the test case, use it
			if tc.resource != (pcommon.Resource{}) {
				testResource = tc.resource
			}
			if tc.attrs != (pcommon.Map{}) {
				testAttrs = tc.attrs
			}
			// Initialize resource and scope context as FromMetrics would.
			require.NoError(t, c.setResourceContext(testResource, settings))
			require.NoError(t, c.setScopeContext(tc.scope, settings))

			lbls, err := c.createAttributes(testAttrs, settings, tc.ignoreAttrs, false, metadata.Metadata{}, model.MetricNameLabel, "test_metric")
			require.NoError(t, err)

			testutil.RequireEqual(t, tc.expectedLabels, lbls)
			require.ElementsMatch(t, tc.expectedCollisionWarnings, collisionWarnings(c.collisionAnnots))
		})
	}

	// Test that __name__ attributes in OTLP data are filtered out to prevent
	// duplicate labels.
	t.Run("__name__ attribute in OTLP data is filtered", func(t *testing.T) {
		resource := pcommon.NewResource()
		resource.Attributes().PutStr("service.name", "test-service")
		resource.Attributes().PutStr("service.instance.id", "test-instance")

		// Create attributes with __name__ to simulate problematic OTLP data.
		attrsWithNameLabel := pcommon.NewMap()
		attrsWithNameLabel.PutStr("__name__", "wrong_metric_name")
		attrsWithNameLabel.PutStr("other_attr", "value")

		c := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		settings := Settings{}

		require.NoError(t, c.setResourceContext(resource, settings))
		require.NoError(t, c.setScopeContext(scope{}, settings))

		// Call createAttributes with reservedLabelNames to filter __name__.
		lbls, err := c.createAttributes(
			attrsWithNameLabel,
			settings,
			reservedLabelNames,
			true,
			metadata.Metadata{},
			model.MetricNameLabel, "correct_metric_name",
		)
		require.NoError(t, err)

		// Verify there's exactly one __name__ label with the correct value.
		nameCount := 0
		var nameValue string
		lbls.Range(func(l labels.Label) {
			if l.Name == model.MetricNameLabel {
				nameCount++
				nameValue = l.Value
			}
		})

		require.Equal(t, 1, nameCount)
		require.Equal(t, "correct_metric_name", nameValue)
		require.Equal(t, "value", lbls.Get("other_attr"))
	})

	// Test that __type__ and __unit__ attributes in OTLP data are overwritten
	// by auto-generated labels from metadata when EnableTypeAndUnitLabels is true.
	t.Run("__type__ and __unit__ attributes are overwritten by metadata", func(t *testing.T) {
		resource := pcommon.NewResource()
		resource.Attributes().PutStr("service.name", "test-service")
		resource.Attributes().PutStr("service.instance.id", "test-instance")

		// Create attributes with __type__ and __unit__ to simulate problematic OTLP data.
		attrsWithTypeAndUnit := pcommon.NewMap()
		attrsWithTypeAndUnit.PutStr(model.MetricTypeLabel, "wrong_type")
		attrsWithTypeAndUnit.PutStr(model.MetricUnitLabel, "wrong_unit")
		attrsWithTypeAndUnit.PutStr("other_attr", "value")

		c := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		settings := Settings{EnableTypeAndUnitLabels: true}

		require.NoError(t, c.setResourceContext(resource, settings))
		require.NoError(t, c.setScopeContext(scope{}, settings))

		// Call createAttributes with Metadata containing correct Type and Unit.
		lbls, err := c.createAttributes(
			attrsWithTypeAndUnit,
			settings,
			reservedLabelNames,
			true,
			metadata.Metadata{Type: model.MetricTypeGauge, Unit: "seconds"},
			model.MetricNameLabel, "test_metric",
		)
		require.NoError(t, err)

		// Verify there's exactly one __type__ label with the correct value (from metadata).
		typeCount := 0
		var typeValue string
		lbls.Range(func(l labels.Label) {
			if l.Name == model.MetricTypeLabel {
				typeCount++
				typeValue = l.Value
			}
		})
		require.Equal(t, 1, typeCount)
		require.Equal(t, "gauge", typeValue)

		// Verify there's exactly one __unit__ label with the correct value (from metadata).
		unitCount := 0
		var unitValue string
		lbls.Range(func(l labels.Label) {
			if l.Name == model.MetricUnitLabel {
				unitCount++
				unitValue = l.Value
			}
		})
		require.Equal(t, 1, unitCount)
		require.Equal(t, "seconds", unitValue)
		require.Equal(t, "value", lbls.Get("other_attr"))
	})
}

// TestPrometheusConverter_createAttributes_Precedence checks how createAttributes merges
// each label source with the others, including empty values, which are the same as missing
// labels, and label names that fail to build.
func TestPrometheusConverter_createAttributes_Precedence(t *testing.T) {
	// Some cases log overwritten labels.
	prevLogOutput := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(prevLogOutput) })

	// pairs makes a map in the given key order, which is not sorted on purpose.
	pairs := func(kv ...string) pcommon.Map {
		m := pcommon.NewMap()
		for i := 0; i < len(kv); i += 2 {
			m.PutStr(kv[i], kv[i+1])
		}
		return m
	}
	collision := func(keys, label string) string {
		return `OTLP data point attributes ` + keys + ` collide as label "` + label + `" after name sanitization, values are concatenated with ';'`
	}
	promote := func(attrs ...string) *PromoteResourceAttributes {
		return NewPromoteResourceAttributes(config.OTLPConfig{PromoteResourceAttributes: attrs})
	}
	fullScope := scope{name: "s", version: "v", schemaURL: "u", attributes: pairs("k", "sv")}

	testCases := []struct {
		name           string
		resourceAttrs  []string
		scope          scope
		settings       Settings
		attrs          []string
		ignoreAttrs    []string
		logOnOverwrite bool
		meta           metadata.Metadata
		// extras defaults to __name__="m".
		extras           []string
		expectedLabels   labels.Labels
		expectedErr      string
		expectedWarnings []string
	}{
		// Data point attributes.
		{
			name:           "no attributes",
			expectedLabels: labels.FromStrings("__name__", "m"),
		},
		{
			name:           "attributes are sanitized and sorted",
			attrs:          []string{"z.z", "1", "a-a", "2"},
			expectedLabels: labels.FromStrings("__name__", "m", "a_a", "2", "z_z", "1"),
		},
		{
			name:           "attributes are not sanitized with UTF-8",
			settings:       Settings{AllowUTF8: true},
			attrs:          []string{"a_b", "2", "a.b", "1"},
			expectedLabels: labels.FromStrings("__name__", "m", "a.b", "1", "a_b", "2"),
		},
		{
			name:           "attribute with empty value is dropped",
			attrs:          []string{"a", "", "b", "1"},
			expectedLabels: labels.FromStrings("__name__", "m", "b", "1"),
		},
		{
			name:           "ignored attribute is dropped",
			attrs:          []string{"a", "1", "b", "2"},
			ignoreAttrs:    []string{"a"},
			expectedLabels: labels.FromStrings("__name__", "m", "b", "2"),
		},
		{
			name:             "colliding attributes are joined in sorted key order",
			attrs:            []string{"a_b", "3", "a-b", "1", "a.b", "2"},
			expectedLabels:   labels.FromStrings("__name__", "m", "a_b", "1;2;3"),
			expectedWarnings: []string{collision(`"a-b", "a.b", "a_b"`, "a_b")},
		},
		{
			name:           "colliding attribute after an empty value is not a collision",
			attrs:          []string{"a.b", "", "a_b", "2"},
			expectedLabels: labels.FromStrings("__name__", "m", "a_b", "2"),
		},
		{
			name:             "colliding attribute with an empty value is joined",
			attrs:            []string{"a.b", "1", "a_b", ""},
			expectedLabels:   labels.FromStrings("__name__", "m", "a_b", "1;"),
			expectedWarnings: []string{collision(`"a.b", "a_b"`, "a_b")},
		},
		{
			name:        "empty attribute name fails",
			attrs:       []string{"", "1"},
			expectedErr: "label name is empty",
		},
		{
			name:        "attribute name that sanitizes to underscores fails",
			attrs:       []string{"~", "1"},
			expectedErr: `normalization for label name "~" resulted in invalid name "_"`,
		},
		{
			name:             "collision before a failing attribute name is reported",
			attrs:            []string{"~", "1", "a_b", "2", "a.b", "3"},
			expectedErr:      `normalization for label name "~" resulted in invalid name "_"`,
			expectedWarnings: []string{collision(`"a.b", "a_b"`, "a_b")},
		},
		{
			name:           "attribute name that fails to sanitize is kept with UTF-8",
			settings:       Settings{AllowUTF8: true},
			attrs:          []string{"~", "1"},
			expectedLabels: labels.FromStrings("__name__", "m", "~", "1"),
		},

		// Promoted resource attributes.
		{
			name:           "promoted resource attribute is added",
			resourceAttrs:  []string{"r.a", "1", "r.b", "2"},
			settings:       Settings{PromoteResourceAttributes: promote("r.a")},
			expectedLabels: labels.FromStrings("__name__", "m", "r_a", "1"),
		},
		{
			name:           "attribute wins over promoted resource attribute",
			resourceAttrs:  []string{"r.a", "1"},
			settings:       Settings{PromoteResourceAttributes: promote("r.a")},
			attrs:          []string{"r.a", "2"},
			expectedLabels: labels.FromStrings("__name__", "m", "r_a", "2"),
		},
		{
			name:           "promoted resource attribute replaces an empty attribute",
			resourceAttrs:  []string{"r.a", "1"},
			settings:       Settings{PromoteResourceAttributes: promote("r.a")},
			attrs:          []string{"r.a", ""},
			expectedLabels: labels.FromStrings("__name__", "m", "r_a", "1"),
		},
		{
			name:           "promoted resource attribute with empty value is dropped",
			resourceAttrs:  []string{"r.a", ""},
			settings:       Settings{PromoteResourceAttributes: promote("r.a")},
			expectedLabels: labels.FromStrings("__name__", "m"),
		},

		// job and instance.
		{
			name:           "job and instance from the resource overwrite attributes",
			resourceAttrs:  []string{"service.name", "svc", "service.namespace", "ns", "service.instance.id", "id"},
			attrs:          []string{"job", "x", "instance", "y"},
			expectedLabels: labels.FromStrings("__name__", "m", "instance", "id", "job", "ns/svc"),
		},
		{
			name:           "empty service name and instance ID keep the attributes",
			resourceAttrs:  []string{"service.name", "", "service.instance.id", ""},
			attrs:          []string{"job", "x", "instance", "y"},
			expectedLabels: labels.FromStrings("__name__", "m", "instance", "y", "job", "x"),
		},
		{
			name:           "job overwrites a promoted resource attribute",
			resourceAttrs:  []string{"service.name", "svc", "job", "j"},
			settings:       Settings{PromoteResourceAttributes: promote("job")},
			expectedLabels: labels.FromStrings("__name__", "m", "job", "svc"),
		},

		// External labels.
		{
			name:           "external label is added",
			settings:       Settings{ExternalLabels: map[string]string{"e": "1"}},
			expectedLabels: labels.FromStrings("__name__", "m", "e", "1"),
		},
		{
			name:           "external label with empty value is dropped",
			settings:       Settings{ExternalLabels: map[string]string{"e": ""}},
			expectedLabels: labels.FromStrings("__name__", "m"),
		},
		{
			name:           "attribute wins over external label",
			settings:       Settings{ExternalLabels: map[string]string{"e": "1"}},
			attrs:          []string{"e", "2"},
			expectedLabels: labels.FromStrings("__name__", "m", "e", "2"),
		},
		{
			name:           "external label replaces an empty attribute",
			settings:       Settings{ExternalLabels: map[string]string{"e": "1"}},
			attrs:          []string{"e", ""},
			expectedLabels: labels.FromStrings("__name__", "m", "e", "1"),
		},
		{
			name:           "promoted resource attribute wins over external label",
			resourceAttrs:  []string{"r.a", "1"},
			settings:       Settings{PromoteResourceAttributes: promote("r.a"), ExternalLabels: map[string]string{"r_a": "e"}},
			expectedLabels: labels.FromStrings("__name__", "m", "r_a", "1"),
		},
		{
			name:           "job from the resource wins over external job",
			resourceAttrs:  []string{"service.name", "svc"},
			settings:       Settings{ExternalLabels: map[string]string{"job": "e"}},
			expectedLabels: labels.FromStrings("__name__", "m", "job", "svc"),
		},
		{
			name:           "external job is added without service name",
			settings:       Settings{ExternalLabels: map[string]string{"job": "e"}},
			expectedLabels: labels.FromStrings("__name__", "m", "job", "e"),
		},

		// Scope labels.
		{
			name:     "scope labels overwrite attributes",
			scope:    fullScope,
			settings: Settings{PromoteScopeMetadata: true},
			attrs:    []string{"otel_scope_name", "x", "otel_scope_k", "y"},
			expectedLabels: labels.FromStrings("__name__", "m",
				"otel_scope_k", "sv", "otel_scope_name", "s", "otel_scope_schema_url", "u", "otel_scope_version", "v"),
		},
		{
			name:           "empty scope version and schema URL remove the attributes",
			scope:          scope{name: "s", attributes: pcommon.NewMap()},
			settings:       Settings{PromoteScopeMetadata: true},
			attrs:          []string{"otel_scope_version", "x", "otel_scope_schema_url", "y"},
			expectedLabels: labels.FromStrings("__name__", "m", "otel_scope_name", "s"),
		},
		{
			name:           "scope labels overwrite external labels",
			scope:          fullScope,
			settings:       Settings{PromoteScopeMetadata: true, ExternalLabels: map[string]string{"otel_scope_name": "e", "otel_scope_version": "e"}},
			expectedLabels: labels.FromStrings("__name__", "m", "otel_scope_k", "sv", "otel_scope_name", "s", "otel_scope_schema_url", "u", "otel_scope_version", "v"),
		},
		{
			name:           "scope labels are not added without scope promotion",
			scope:          fullScope,
			attrs:          []string{"otel_scope_name", "x"},
			expectedLabels: labels.FromStrings("__name__", "m", "otel_scope_name", "x"),
		},

		// Type and unit labels.
		{
			name:           "type and unit labels overwrite attributes",
			settings:       Settings{EnableTypeAndUnitLabels: true},
			meta:           metadata.Metadata{Type: model.MetricTypeGauge, Unit: "s"},
			attrs:          []string{"__type__", "x", "__unit__", "y"},
			expectedLabels: labels.FromStrings("__name__", "m", "__type__", "gauge", "__unit__", "seconds"),
		},
		{
			name:           "unknown type and empty unit keep the attributes",
			settings:       Settings{EnableTypeAndUnitLabels: true},
			meta:           metadata.Metadata{Type: model.MetricTypeUnknown},
			attrs:          []string{"__type__", "x", "__unit__", "y"},
			expectedLabels: labels.FromStrings("__name__", "m", "__type__", "x", "__unit__", "y"),
		},
		{
			name:           "type and unit labels overwrite scope labels",
			scope:          scope{name: "s", attributes: pcommon.NewMap()},
			settings:       Settings{EnableTypeAndUnitLabels: true, PromoteScopeMetadata: true, ExternalLabels: map[string]string{"__type__": "e"}},
			meta:           metadata.Metadata{Type: model.MetricTypeCounter},
			expectedLabels: labels.FromStrings("__name__", "m", "__type__", "counter", "otel_scope_name", "s"),
		},

		// Extra labels.
		{
			name:           "extra label overwrites every other source",
			resourceAttrs:  []string{"service.name", "svc"},
			scope:          fullScope,
			settings:       Settings{PromoteScopeMetadata: true, ExternalLabels: map[string]string{"le": "e"}},
			attrs:          []string{"le", "x"},
			extras:         []string{"__name__", "m", "le", "0.5", "job", "j", "otel_scope_name", "n"},
			expectedLabels: labels.FromStrings("__name__", "m", "job", "j", "le", "0.5", "otel_scope_k", "sv", "otel_scope_name", "n", "otel_scope_schema_url", "u", "otel_scope_version", "v"),
		},
		{
			name:           "extra label overwrites with logging",
			attrs:          []string{"le", "x"},
			logOnOverwrite: true,
			extras:         []string{"__name__", "m", "le", "0.5"},
			expectedLabels: labels.FromStrings("__name__", "m", "le", "0.5"),
		},
		{
			name:           "extra label with empty value removes the attribute",
			attrs:          []string{"le", "x"},
			extras:         []string{"__name__", "m", "le", ""},
			expectedLabels: labels.FromStrings("__name__", "m"),
		},
		{
			name:           "extra label name is sanitized",
			attrs:          []string{"a_b", "x"},
			extras:         []string{"__name__", "m", "a.b", "y"},
			expectedLabels: labels.FromStrings("__name__", "m", "a_b", "y"),
		},
		{
			name:           "reserved extra label name is not sanitized",
			extras:         []string{"__name__", "m", "__a.b__", "y"},
			expectedLabels: labels.FromStrings("__a.b__", "y", "__name__", "m"),
		},
		{
			name:           "extra label without a value is ignored",
			extras:         []string{"__name__", "m", "dangling"},
			expectedLabels: labels.FromStrings("__name__", "m"),
		},
		{
			name:             "collision before a failing extra label name is reported",
			attrs:            []string{"a.b", "1", "a_b", "2"},
			extras:           []string{"__name__", "m", "..", "x"},
			expectedErr:      `normalization for label name ".." resulted in invalid name "_"`,
			expectedWarnings: []string{collision(`"a.b", "a_b"`, "a_b")},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
			resource := pcommon.NewResource()
			pairs(tc.resourceAttrs...).CopyTo(resource.Attributes())
			require.NoError(t, c.setResourceContext(resource, tc.settings))
			require.NoError(t, c.setScopeContext(tc.scope, tc.settings))
			extras := tc.extras
			if extras == nil {
				extras = []string{model.MetricNameLabel, "m"}
			}

			lbls, err := c.createAttributes(pairs(tc.attrs...), tc.settings, tc.ignoreAttrs, tc.logOnOverwrite, tc.meta, extras...)
			if tc.expectedErr != "" {
				require.EqualError(t, err, tc.expectedErr)
				require.True(t, lbls.IsEmpty())
			} else {
				require.NoError(t, err)
				testutil.RequireEqual(t, tc.expectedLabels, lbls)
			}
			require.ElementsMatch(t, tc.expectedWarnings, collisionWarnings(c.collisionAnnots))
		})
	}

	t.Run("repeated calls reuse the converter", func(t *testing.T) {
		c := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))
		require.NoError(t, c.setResourceContext(pcommon.NewResource(), Settings{}))
		require.NoError(t, c.setScopeContext(scope{}, Settings{}))
		create := func(attrs ...string) labels.Labels {
			lbls, err := c.createAttributes(pairs(attrs...), Settings{}, nil, false, metadata.Metadata{}, model.MetricNameLabel, "m")
			require.NoError(t, err)
			return lbls
		}

		testutil.RequireEqual(t, labels.FromStrings("__name__", "m", "a_b", "1;2", "c", "3"), create("a.b", "1", "a_b", "2", "c", "3"))
		testutil.RequireEqual(t, labels.FromStrings("__name__", "m", "a_b", "4;5"), create("a_b", "5", "a.b", "4"))
		testutil.RequireEqual(t, labels.FromStrings("__name__", "m", "x", "1"), create("x", "1"))
		// Each label name is reported once per converter.
		require.Equal(t, []string{collision(`"a.b", "a_b"`, "a_b")}, collisionWarnings(c.collisionAnnots))
	})
}

func Test_convertTimeStamp(t *testing.T) {
	tests := []struct {
		name string
		arg  pcommon.Timestamp
		want int64
	}{
		{"zero", 0, 0},
		{"1ms", 1_000_000, 1},
		{"1s", pcommon.Timestamp(time.Unix(1, 0).UnixNano()), 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := convertTimeStamp(tt.arg)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestPrometheusConverter_AddSummaryDataPoints(t *testing.T) {
	scopeAttrs := pcommon.NewMap()
	scopeAttrs.FromRaw(map[string]any{
		"attr1": "value1",
		"attr2": "value2",
	})
	defaultScope := scope{
		name:       "test-scope",
		version:    "1.0.0",
		schemaURL:  "https://schema.com",
		attributes: scopeAttrs,
	}
	ts := pcommon.Timestamp(time.Now().UnixNano())
	tests := []struct {
		name         string
		metric       func() pmetric.Metric
		scope        scope
		promoteScope bool
		want         func() []sample
	}{
		{
			name: "summary with start time and without scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_summary")
				metric.SetEmptySummary()

				dp := metric.Summary().DataPoints().AppendEmpty()
				dp.SetTimestamp(ts)
				dp.SetStartTimestamp(ts)

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			want: func() []sample {
				return []sample{
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary"+sumStr,
						),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary"+countStr,
						),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
				}
			},
		},
		{
			name: "summary with start time and with scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_summary")
				metric.SetEmptySummary()

				dp := metric.Summary().DataPoints().AppendEmpty()
				dp.SetTimestamp(ts)
				dp.SetStartTimestamp(ts)

				return metric
			},
			scope:        defaultScope,
			promoteScope: true,
			want: func() []sample {
				scopeLabels := []string{
					"otel_scope_attr1", "value1",
					"otel_scope_attr2", "value2",
					"otel_scope_name", defaultScope.name,
					"otel_scope_schema_url", defaultScope.schemaURL,
					"otel_scope_version", defaultScope.version,
				}
				return []sample{
					{
						MF: "test_summary",
						L: labels.FromStrings(append(scopeLabels,
							model.MetricNameLabel, "test_summary"+sumStr)...),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
					{
						MF: "test_summary",
						L: labels.FromStrings(append(scopeLabels,
							model.MetricNameLabel, "test_summary"+countStr)...),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
				}
			},
		},
		{
			name: "summary without start time and without scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_summary")
				metric.SetEmptySummary()

				dp := metric.Summary().DataPoints().AppendEmpty()
				dp.SetTimestamp(ts)

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			want: func() []sample {
				return []sample{
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary"+sumStr,
						),
						T: convertTimeStamp(ts),
						V: 0,
					},
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary"+countStr,
						),
						T: convertTimeStamp(ts),
						V: 0,
					},
				}
			},
		},
		{
			name: "summary without start time and without scope promotion and some quantiles",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_summary")
				metric.SetEmptySummary()

				dp := metric.Summary().DataPoints().AppendEmpty()
				dp.SetTimestamp(ts)
				dp.SetCount(50)
				dp.SetSum(100)
				dp.QuantileValues().EnsureCapacity(2)
				h := dp.QuantileValues().AppendEmpty()
				h.SetQuantile(0.5)
				h.SetValue(30)
				n := dp.QuantileValues().AppendEmpty()
				n.SetQuantile(0.9)
				n.SetValue(40)

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			want: func() []sample {
				return []sample{
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary"+sumStr,
						),
						T: convertTimeStamp(ts),
						V: 100,
					},
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary"+countStr,
						),
						T: convertTimeStamp(ts),
						V: 50,
					},
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary",
							quantileStr, "0.5",
						),
						T: convertTimeStamp(ts),
						V: 30,
					},
					{
						MF: "test_summary",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_summary",
							quantileStr, "0.9",
						),
						T: convertTimeStamp(ts),
						V: 40,
					},
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metric := tt.metric()
			appTest := teststorage.NewAppendable()
			app := appTest.AppenderV2(t.Context())
			converter := NewPrometheusConverter(app)
			settings := Settings{
				PromoteScopeMetadata: tt.promoteScope,
			}
			resource := pcommon.NewResource()

			// Initialize resource and scope context as FromMetrics would.
			require.NoError(t, converter.setResourceContext(resource, settings))
			require.NoError(t, converter.setScopeContext(tt.scope, settings))

			require.NoError(t, converter.addSummaryDataPoints(
				context.Background(),
				metric.Summary().DataPoints(),
				settings,
				storage.AOptions{
					MetricFamilyName: metric.Name(),
				},
			))
			require.NoError(t, app.Commit())
			teststorage.RequireEqual(t, tt.want(), appTest.ResultSamples())
		})
	}
}

func TestPrometheusConverter_AddHistogramDataPoints(t *testing.T) {
	scopeAttrs := pcommon.NewMap()
	scopeAttrs.FromRaw(map[string]any{
		"attr1": "value1",
		"attr2": "value2",
	})
	defaultScope := scope{
		name:       "test-scope",
		version:    "1.0.0",
		schemaURL:  "https://schema.com",
		attributes: scopeAttrs,
	}
	ts := pcommon.Timestamp(time.Now().UnixNano())
	tests := []struct {
		name         string
		metric       func() pmetric.Metric
		scope        scope
		promoteScope bool
		want         func() []sample
		wantWarnings map[WarningCategory]int
	}{
		{
			name: "histogram with start time and without scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetTimestamp(ts)
				pt.SetStartTimestamp(ts)

				return metric
			},
			scope:        defaultScope,
			promoteScope: false,
			want: func() []sample {
				return []sample{
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+countStr,
						),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist_bucket",
							model.BucketLabel, "+Inf",
						),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
				}
			},
		},
		{
			name: "histogram with start time and with scope promotion",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetTimestamp(ts)
				pt.SetStartTimestamp(ts)

				return metric
			},
			scope:        defaultScope,
			promoteScope: true,
			want: func() []sample {
				scopeLabels := []string{
					"otel_scope_attr1", "value1",
					"otel_scope_attr2", "value2",
					"otel_scope_name", defaultScope.name,
					"otel_scope_schema_url", defaultScope.schemaURL,
					"otel_scope_version", defaultScope.version,
				}
				return []sample{
					{
						MF: "test_hist",
						L: labels.FromStrings(append(scopeLabels,
							model.MetricNameLabel, "test_hist"+countStr)...),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(append(scopeLabels,
							model.MetricNameLabel, "test_hist_bucket",
							model.BucketLabel, "+Inf")...),
						T:  convertTimeStamp(ts),
						ST: convertTimeStamp(ts),
						V:  0,
					},
				}
			},
		},
		{
			name: "histogram without start time",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetTimestamp(ts)

				return metric
			},
			want: func() []sample {
				return []sample{
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+countStr,
						),
						T: convertTimeStamp(ts),
						V: 0,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist_bucket",
							model.BucketLabel, "+Inf",
						),
						T: convertTimeStamp(ts),
						V: 0,
					},
				}
			},
		},
		{
			name: "histogram with exemplars out of timestamp order",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetTimestamp(ts)
				pt.SetCount(4)
				pt.ExplicitBounds().FromRaw([]float64{5})
				pt.BucketCounts().FromRaw([]uint64{2, 2})
				// Each bucket gets a newer exemplar followed by an older one.
				older := ts - pcommon.Timestamp(time.Second)
				for _, e := range []struct {
					value float64
					ts    pcommon.Timestamp
				}{{1, ts}, {2, older}, {7, ts}, {8, older}} {
					ex := pt.Exemplars().AppendEmpty()
					ex.SetDoubleValue(e.value)
					ex.SetTimestamp(e.ts)
				}

				return metric
			},
			want: func() []sample {
				newer := convertTimeStamp(ts)
				older := convertTimeStamp(ts - pcommon.Timestamp(time.Second))
				return []sample{
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+countStr,
						),
						T: newer,
						V: 4,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist_bucket",
							model.BucketLabel, "5",
						),
						T: newer,
						V: 2,
						ES: []exemplar.Exemplar{
							{Value: 2, Ts: older, HasTs: true},
							{Value: 1, Ts: newer, HasTs: true},
						},
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist_bucket",
							model.BucketLabel, "+Inf",
						),
						T: newer,
						V: 4,
						ES: []exemplar.Exemplar{
							{Value: 8, Ts: older, HasTs: true},
							{Value: 7, Ts: newer, HasTs: true},
						},
					},
				}
			},
		},
		{
			// An explicit +Inf bound leaves the implicit last bucket spanning
			// (+Inf, +infinity), so its count can only be 0. This is the shape a
			// producer emits, and the duplicate le="+Inf" appears in it.
			name:         "histogram with an explicit +Inf bound and an empty trailing bucket",
			wantWarnings: map[WarningCategory]int{WarningCategoryHistogramPlusInfBound: 1},
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetTimestamp(ts)
				pt.SetCount(35)
				pt.SetSum(35)
				pt.BucketCounts().FromRaw([]uint64{5, 10, 20, 0})
				pt.ExplicitBounds().FromRaw([]float64{1, 2, math.Inf(1)})

				return metric
			},
			want: func() []sample {
				return []sample{
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+sumStr,
						),
						T: convertTimeStamp(ts),
						V: 35,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+countStr,
						),
						T: convertTimeStamp(ts),
						V: 35,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "1",
						),
						T: convertTimeStamp(ts),
						V: 5,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "2",
						),
						T: convertTimeStamp(ts),
						V: 15,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "+Inf",
						),
						T: convertTimeStamp(ts),
						V: 35,
					},
				}
			},
		},
		{
			// Invalid input: a trailing count of 7 could not have been observed.
			// The two le="+Inf" values then differ.
			name:         "histogram with an explicit +Inf bound and a non-empty trailing bucket",
			wantWarnings: map[WarningCategory]int{WarningCategoryHistogramPlusInfBound: 1},
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetTimestamp(ts)
				pt.SetCount(42)
				pt.SetSum(42)
				pt.BucketCounts().FromRaw([]uint64{5, 10, 20, 7})
				pt.ExplicitBounds().FromRaw([]float64{1, 2, math.Inf(1)})

				return metric
			},
			want: func() []sample {
				return []sample{
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+sumStr,
						),
						T: convertTimeStamp(ts),
						V: 42,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+countStr,
						),
						T: convertTimeStamp(ts),
						V: 42,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "1",
						),
						T: convertTimeStamp(ts),
						V: 5,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "2",
						),
						T: convertTimeStamp(ts),
						V: 15,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "+Inf",
						),
						T: convertTimeStamp(ts),
						V: 42,
					},
				}
			},
		},
		{
			// Invalid the other way: the trailing bucket is empty, but count is
			// not the sum of the bucket counts, which also makes them differ.
			name: "histogram with an explicit +Inf bound and a count above its bucket sum",
			metric: func() pmetric.Metric {
				metric := pmetric.NewMetric()
				metric.SetName("test_hist")
				metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

				pt := metric.Histogram().DataPoints().AppendEmpty()
				pt.SetTimestamp(ts)
				pt.SetCount(99)
				pt.SetSum(99)
				pt.BucketCounts().FromRaw([]uint64{5, 10, 20, 0})
				pt.ExplicitBounds().FromRaw([]float64{1, 2, math.Inf(1)})

				return metric
			},
			wantWarnings: map[WarningCategory]int{WarningCategoryHistogramPlusInfBound: 1},
			want: func() []sample {
				return []sample{
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+sumStr,
						),
						T: convertTimeStamp(ts),
						V: 99,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+countStr,
						),
						T: convertTimeStamp(ts),
						V: 99,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "1",
						),
						T: convertTimeStamp(ts),
						V: 5,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "2",
						),
						T: convertTimeStamp(ts),
						V: 15,
					},
					{
						MF: "test_hist",
						L: labels.FromStrings(
							model.MetricNameLabel, "test_hist"+bucketStr,
							model.BucketLabel, "+Inf",
						),
						T: convertTimeStamp(ts),
						V: 99,
					},
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metric := tt.metric()
			appTest := teststorage.NewAppendable()
			app := appTest.AppenderV2(t.Context())
			converter := NewPrometheusConverter(app)
			settings := Settings{
				PromoteScopeMetadata: tt.promoteScope,
			}
			resource := pcommon.NewResource()

			// Initialize resource and scope context as FromMetrics would.
			require.NoError(t, converter.setResourceContext(resource, settings))
			require.NoError(t, converter.setScopeContext(tt.scope, settings))

			require.NoError(t, converter.addHistogramDataPoints(
				context.Background(),
				metric.Histogram().DataPoints(),
				settings,
				storage.AOptions{
					MetricFamilyName: metric.Name(),
				},
			))
			require.NoError(t, app.Commit())
			teststorage.RequireEqual(t, tt.want(), appTest.ResultSamples())
			require.Equal(t, tt.wantWarnings, CountWarningsByCategory(converter.plusInfAnnots))
		})
	}
}

// TestAddHistogramDataPoints_ExemplarLeakAcrossDataPoints verifies that
// exemplars from a previous data point don't leak into _sum/_count of the
// next data point. Regression test for stale exemplar leak.
func TestAddHistogramDataPoints_ExemplarLeakAcrossDataPoints(t *testing.T) {
	ts := pcommon.Timestamp(time.Now().UnixNano())
	exTs := pcommon.Timestamp(time.Now().Add(time.Second).UnixNano())

	metric := pmetric.NewMetric()
	metric.SetName("test_hist")
	metric.SetEmptyHistogram().SetAggregationTemporality(pmetric.AggregationTemporalityCumulative)

	// First data point: has buckets and an exemplar with value 200 (> bound 100, so falls into +Inf).
	pt1 := metric.Histogram().DataPoints().AppendEmpty()
	pt1.SetTimestamp(ts)
	pt1.SetStartTimestamp(ts)
	pt1.SetSum(42)
	pt1.SetCount(10)
	pt1.ExplicitBounds().FromRaw([]float64{100})
	pt1.BucketCounts().FromRaw([]uint64{7, 3})

	ex := pt1.Exemplars().AppendEmpty()
	ex.SetTimestamp(exTs)
	ex.SetDoubleValue(200) // > 100, so falls into the +Inf bucket.

	// Second data point: no exemplars.
	pt2 := metric.Histogram().DataPoints().AppendEmpty()
	pt2.SetTimestamp(ts)
	pt2.SetStartTimestamp(ts)
	pt2.SetSum(84)
	pt2.SetCount(20)
	pt2.ExplicitBounds().FromRaw([]float64{100})
	pt2.BucketCounts().FromRaw([]uint64{14, 6})

	appTest := teststorage.NewAppendable()
	app := appTest.AppenderV2(t.Context())
	converter := NewPrometheusConverter(app)
	settings := Settings{}
	resource := pcommon.NewResource()

	require.NoError(t, converter.setResourceContext(resource, settings))
	require.NoError(t, converter.setScopeContext(scope{}, settings))
	require.NoError(t, converter.addHistogramDataPoints(
		context.Background(),
		metric.Histogram().DataPoints(),
		settings,
		storage.AOptions{
			MetricFamilyName: metric.Name(),
		},
	))
	require.NoError(t, app.Commit())

	exConverted := exemplar.Exemplar{
		Value: 200,
		Ts:    convertTimeStamp(exTs),
		HasTs: true,
	}
	tsMs := convertTimeStamp(ts)

	want := []sample{
		// -- First data point --
		// _sum: no exemplars.
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_sum"),
			T:  tsMs, ST: tsMs, V: 42,
		},
		// _count: no exemplars.
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_count"),
			T:  tsMs, ST: tsMs, V: 10,
		},
		// le=100 bucket: no exemplars (exemplar value 200 > 100).
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_bucket", model.BucketLabel, "100"),
			T:  tsMs, ST: tsMs, V: 7,
		},
		// le=+Inf bucket: gets the exemplar.
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_bucket", model.BucketLabel, "+Inf"),
			T:  tsMs, ST: tsMs, V: 10,
			ES: []exemplar.Exemplar{exConverted},
		},
		// -- Second data point --
		// _sum: NO exemplars (this is the regression check).
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_sum"),
			T:  tsMs, ST: tsMs, V: 84,
		},
		// _count: NO exemplars (this is the regression check).
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_count"),
			T:  tsMs, ST: tsMs, V: 20,
		},
		// le=100 bucket: no exemplars.
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_bucket", model.BucketLabel, "100"),
			T:  tsMs, ST: tsMs, V: 14,
		},
		// le=+Inf bucket: no exemplars.
		{
			MF: "test_hist",
			L:  labels.FromStrings(model.MetricNameLabel, "test_hist_bucket", model.BucketLabel, "+Inf"),
			T:  tsMs, ST: tsMs, V: 20,
		},
	}

	teststorage.RequireEqual(t, want, appTest.ResultSamples())
}

func TestGetPromExemplars(t *testing.T) {
	ctx := context.Background()
	c := NewPrometheusConverter(teststorage.NewAppendable().AppenderV2(t.Context()))

	t.Run("Exemplars with int value", func(t *testing.T) {
		es := pmetric.NewExemplarSlice()
		exemplar := es.AppendEmpty()
		exemplar.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
		exemplar.SetIntValue(42)
		exemplars, err := c.getPromExemplars(ctx, es)
		require.NoError(t, err)
		require.Len(t, exemplars, 1)
		require.Equal(t, float64(42), exemplars[0].Value)
	})

	t.Run("Exemplars with double value", func(t *testing.T) {
		es := pmetric.NewExemplarSlice()
		exemplar := es.AppendEmpty()
		exemplar.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
		exemplar.SetDoubleValue(69.420)
		exemplars, err := c.getPromExemplars(ctx, es)
		require.NoError(t, err)
		require.Len(t, exemplars, 1)
		require.Equal(t, 69.420, exemplars[0].Value)
	})

	t.Run("Exemplars with unsupported value type", func(t *testing.T) {
		es := pmetric.NewExemplarSlice()
		exemplar := es.AppendEmpty()
		exemplar.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
		_, err := c.getPromExemplars(ctx, es)
		require.Error(t, err)
	})

	t.Run("Exemplars with filtered attributes colliding with trace context", func(t *testing.T) {
		traceID := pcommon.TraceID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}
		spanID := pcommon.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
		const (
			traceIDHex = "0102030405060708090a0b0c0d0e0f10"
			spanIDHex  = "0102030405060708"
		)
		for _, tc := range []struct {
			name           string
			traceID        pcommon.TraceID
			spanID         pcommon.SpanID
			attrs          map[string]any
			expectedLabels labels.Labels
		}{
			{
				name:    "trace and span ID override filtered attributes",
				traceID: traceID,
				spanID:  spanID,
				attrs:   map[string]any{"trace_id": "attr-trace", "span_id": "attr-span", "foo": "bar"},
				expectedLabels: labels.FromStrings(
					"trace_id", traceIDHex,
					"span_id", spanIDHex,
					"foo", "bar",
				),
			},
			{
				name:    "only trace ID overrides filtered attribute",
				traceID: traceID,
				attrs:   map[string]any{"trace_id": "attr-trace", "span_id": "attr-span"},
				expectedLabels: labels.FromStrings(
					"trace_id", traceIDHex,
					"span_id", "attr-span",
				),
			},
			{
				name:   "only span ID overrides filtered attribute",
				spanID: spanID,
				attrs:  map[string]any{"trace_id": "attr-trace", "span_id": "attr-span"},
				expectedLabels: labels.FromStrings(
					"trace_id", "attr-trace",
					"span_id", spanIDHex,
				),
			},
			{
				name:           "filtered attributes are kept without trace context",
				attrs:          map[string]any{"trace_id": "attr-trace", "span_id": "attr-span"},
				expectedLabels: labels.FromStrings("trace_id", "attr-trace", "span_id", "attr-span"),
			},
			{
				name:    "overridden filtered attributes do not count towards rune limit",
				traceID: traceID,
				spanID:  spanID,
				attrs:   map[string]any{"trace_id": strings.Repeat("a", maxExemplarRunes), "foo": "bar"},
				expectedLabels: labels.FromStrings(
					"trace_id", traceIDHex,
					"span_id", spanIDHex,
					"foo", "bar",
				),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				es := pmetric.NewExemplarSlice()
				ex := es.AppendEmpty()
				ex.SetTimestamp(pcommon.Timestamp(time.Now().UnixNano()))
				ex.SetDoubleValue(1)
				ex.SetTraceID(tc.traceID)
				ex.SetSpanID(tc.spanID)
				require.NoError(t, ex.FilteredAttributes().FromRaw(tc.attrs))

				exemplars, err := c.getPromExemplars(ctx, es)
				require.NoError(t, err)
				require.Len(t, exemplars, 1)
				testutil.RequireEqual(t, tc.expectedLabels, exemplars[0].Labels)
			})
		}
	})
}

func TestAddTypeAndUnitLabels(t *testing.T) {
	testCases := []struct {
		name           string
		inputLabels    []prompb.Label
		metadata       prompb.MetricMetadata
		expectedLabels []prompb.Label
	}{
		{
			name: "overwrites existing type and unit labels and preserves other labels",
			inputLabels: []prompb.Label{
				{Name: "job", Value: "test-job"},
				{Name: "__type__", Value: "old_type"},
				{Name: "instance", Value: "test-instance"},
				{Name: "__unit__", Value: "old_unit"},
				{Name: "custom_label", Value: "custom_value"},
			},
			metadata: prompb.MetricMetadata{
				Type: prompb.MetricMetadata_COUNTER,
				Unit: "seconds",
			},
			expectedLabels: []prompb.Label{
				{Name: "job", Value: "test-job"},
				{Name: "instance", Value: "test-instance"},
				{Name: "custom_label", Value: "custom_value"},
				{Name: "__type__", Value: "counter"},
				{Name: "__unit__", Value: "seconds"},
			},
		},
		{
			name: "adds type and unit labels when missing",
			inputLabels: []prompb.Label{
				{Name: "job", Value: "test-job"},
				{Name: "instance", Value: "test-instance"},
			},
			metadata: prompb.MetricMetadata{
				Type: prompb.MetricMetadata_GAUGE,
				Unit: "bytes",
			},
			expectedLabels: []prompb.Label{
				{Name: "job", Value: "test-job"},
				{Name: "instance", Value: "test-instance"},
				{Name: "__type__", Value: "gauge"},
				{Name: "__unit__", Value: "bytes"},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := addTypeAndUnitLabels(tc.inputLabels, tc.metadata, Settings{AllowUTF8: false})
			require.ElementsMatch(t, tc.expectedLabels, result)
		})
	}
}

// addTypeAndUnitLabels appends type and unit labels to the given labels slice.
func addTypeAndUnitLabels(labels []prompb.Label, metadata prompb.MetricMetadata, settings Settings) []prompb.Label {
	unitNamer := otlptranslator.UnitNamer{UTF8Allowed: settings.AllowUTF8}

	labels = slices.DeleteFunc(labels, func(l prompb.Label) bool {
		return l.Name == "__type__" || l.Name == "__unit__"
	})

	labels = append(labels, prompb.Label{Name: "__type__", Value: strings.ToLower(metadata.Type.String())})
	labels = append(labels, prompb.Label{Name: "__unit__", Value: unitNamer.Build(metadata.Unit)})

	return labels
}

func TestGlobToRegexp(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		matches []string
		misses  []string
	}{
		{
			pattern: "",
			matches: []string{""},
			misses:  []string{"a"},
		},
		{
			pattern: "*",
			matches: []string{"", "a", "k8s.pod.name", "a\nb", "é", "🔥"},
		},
		{
			pattern: "?",
			matches: []string{"a", "\n", "é", "🔥"},
			misses:  []string{"", "ab"},
		},
		{
			pattern: "k8s.*",
			matches: []string{"k8s.", "k8s.pod.name", "k8s.cluster.name", "k8s.a\nb"},
			misses:  []string{"k8s", "K8s.cluster.name", "other.k8s.name"},
		},
		{
			pattern: "*.name",
			matches: []string{".name", "k8s.pod.name", "service.name"},
			misses:  []string{"name", "k8s.pod.name.extra"},
		},
		{
			pattern: "*pod*",
			matches: []string{"pod", "k8s.pod.name", "mypod"},
			misses:  []string{"k8s.cluster.name", "POD"},
		},
		{
			pattern: "a?c",
			matches: []string{"abc", "a\nc", "aéc", "a🔥c"},
			misses:  []string{"ac", "abdc", "Abc"},
		},
		{
			pattern: `a\*b`,
			matches: []string{`a\b`, `a\*b`, `a\xb`, `a\xyzb`},
			misses:  []string{"ab", "a*b"},
		},
		{
			pattern: `a\?b`,
			matches: []string{`a\?b`, `a\xb`},
			misses:  []string{`a\b`, "a?b", `a\xyb`},
		},
		{
			pattern: "foo[0]+(bar)$^.",
			matches: []string{"foo[0]+(bar)$^."},
			misses:  []string{"foo0bar", "foo[0]+(bar)$^x"},
		},
		{
			pattern: "a*🔥*",
			matches: []string{"a🔥", "a🔥c", "a123🔥bc"},
			misses:  []string{"🔥", "a"},
		},
		{
			pattern: "🔥?",
			matches: []string{"🔥a", "🔥é"},
			misses:  []string{"🔥", "🔥ab"},
		},
		{
			pattern: "*a*a*a*a*a*a*a*a*a*a*b",
			matches: []string{"aaaaaaaaaab"},
			misses:  []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaac"},
		},
	} {
		re, err := otlpglob.GlobToRegexp(tc.pattern)
		require.NoError(t, err, "pattern=%q", tc.pattern)
		for _, s := range tc.matches {
			require.True(t, re.MatchString(s), "pattern=%q should match %q", tc.pattern, s)
		}
		for _, s := range tc.misses {
			require.False(t, re.MatchString(s), "pattern=%q should not match %q", tc.pattern, s)
		}
	}

	// Invalid UTF-8 returns an error and does not panic in NewPromoteResourceAttributes.
	_, err := otlpglob.GlobToRegexp("\x80*")
	require.Error(t, err)
	require.NotPanics(t, func() {
		p := NewPromoteResourceAttributes(config.OTLPConfig{
			ResourceConstantLabels: &config.OTLPResourceConstantLabels{
				Included: []string{"\x80*", "k8s.*"},
				Excluded: []string{"\x80?"},
			},
		})
		require.True(t, p.shouldPromote("k8s.cluster.name"))
		require.False(t, p.shouldPromote("\x80foo"))
	})
}
