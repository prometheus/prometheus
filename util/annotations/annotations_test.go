// Copyright 2024 The Prometheus Authors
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

package annotations

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/promql/parser/posrange"
)

func TestAnnotations_AsStrings(t *testing.T) {
	var annos Annotations
	pos := posrange.PositionRange{Start: 3, End: 8}

	annos.Add(errors.New("this is a non-annotation error"))

	annos.Add(NewInvalidRatioWarning(1.1, 100, pos))
	annos.Add(NewInvalidRatioWarning(1.2, 123, pos))

	annos.Add(newTestCustomWarning(1.5, pos, 12, 14))
	annos.Add(newTestCustomWarning(1.5, pos, 10, 20))
	annos.Add(newTestCustomWarning(1.5, pos, 5, 15))
	annos.Add(newTestCustomWarning(1.5, pos, 12, 14))

	annos.Add(NewHistogramIgnoredInAggregationInfo("sum", pos))

	annos.Add(NewHistogramQuantileForcedMonotonicityInfo("series_1", pos, 1735084800000, 5, 50, 5.5))
	annos.Add(NewHistogramQuantileForcedMonotonicityInfo("series_1", pos, 1703462400000, 10, 100, 10))
	annos.Add(NewHistogramQuantileForcedMonotonicityInfo("series_1", pos, 1733011200000, 2.5, 75, 7.5))

	warnings, infos := annos.AsStrings("lorem ipsum dolor sit amet", 0, 0)
	require.ElementsMatch(t, warnings, []string{
		"this is a non-annotation error",
		"PromQL warning: ratio value should be between -1 and 1, got 1.1, capping to 100 (1:4)",
		"PromQL warning: ratio value should be between -1 and 1, got 1.2, capping to 123 (1:4)",
		"PromQL warning: custom value set to 1.5, 4 instances with smallest 5 and biggest 20 (1:4)",
	})
	require.ElementsMatch(t, infos, []string{
		"PromQL info: ignored histogram in sum aggregation (1:4)",
		`PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "series_1", from buckets 2.5 to 100, with a max diff of 10, over 3 samples from 2023-12-25T00:00:00Z to 2024-12-25T00:00:00Z (1:4)`,
	})

	// A limit must drop a deterministic set of annotations, not whichever
	// entries a random map iteration happens to visit first.
	limited := New()
	for _, s := range []string{"warning-b", "warning-c", "warning-a"} {
		limited.Add(errors.New(s))
	}
	want := []string{"warning-a", "2 more warning annotations omitted"}
	for range 20 {
		got, _ := limited.AsStrings("", 1, 0)
		require.Equal(t, want, got)
	}

	// Rendering doesn't change the annotations, so an annotation that is added after AsStrings
	// still merges with the earlier ones.
	annos.Add(NewHistogramQuantileForcedMonotonicityInfo("series_1", pos, 1733011200000, 2.5, 75, 7.5))
	_, infos = annos.AsStrings("lorem ipsum dolor sit amet", 0, 0)
	require.ElementsMatch(t, infos, []string{
		"PromQL info: ignored histogram in sum aggregation (1:4)",
		`PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "series_1", from buckets 2.5 to 100, with a max diff of 10, over 4 samples from 2023-12-25T00:00:00Z to 2024-12-25T00:00:00Z (1:4)`,
	})

	// Without a query, annotations are rendered as their raw messages, without details or positions.
	warnings, infos = annos.AsStrings("", 0, 0)
	require.ElementsMatch(t, warnings, []string{
		"this is a non-annotation error",
		"PromQL warning: ratio value should be between -1 and 1, got 1.1, capping to 100",
		"PromQL warning: ratio value should be between -1 and 1, got 1.2, capping to 123",
		"PromQL warning: custom value set to 1.5",
	})
	require.ElementsMatch(t, infos, []string{
		"PromQL info: ignored histogram in sum aggregation",
		`PromQL info: input to histogram_quantile needed to be fixed for monotonicity (see https://prometheus.io/docs/prometheus/latest/querying/functions/#histogram_quantile) for metric name "series_1"`,
	})
}

type testCustomError struct {
	PositionRange posrange.PositionRange
	Err           error
	Min           []float64
	Max           []float64
	Count         int
}

func (e *testCustomError) Error() string {
	return e.Err.Error()
}

func (e *testCustomError) Render(query string) string {
	if query == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("%s, %d instances with smallest %g and biggest %g", e.Err, e.Count+1, e.Min[0], e.Max[0]) + renderPosition(e.PositionRange, query)
}

func (e *testCustomError) Unwrap() error {
	return e.Err
}

func (e *testCustomError) Merge(other error) error {
	o := &testCustomError{}
	ok := errors.As(other, &o)
	if !ok {
		return e
	}
	if e.Err.Error() != o.Err.Error() || len(e.Min) != len(o.Min) || len(e.Max) != len(o.Max) {
		return e
	}
	for i, aMin := range e.Min {
		if aMin < o.Min[i] {
			o.Min[i] = aMin
		}
	}
	for i, aMax := range e.Max {
		if aMax > o.Max[i] {
			o.Max[i] = aMax
		}
	}
	o.Count += e.Count + 1
	return o
}

func newTestCustomWarning(q float64, pos posrange.PositionRange, smallest, largest float64) error {
	testCustomWarning := fmt.Errorf("%w: custom value set to", PromQLWarning)
	return &testCustomError{
		PositionRange: pos,
		Err:           fmt.Errorf("%w %g", testCustomWarning, q),
		Min:           []float64{smallest},
		Max:           []float64{largest},
	}
}

func TestStartTimeOverlapWarning(t *testing.T) {
	pos := posrange.PositionRange{Start: 5, End: 10}

	// Test single warning.
	warning := NewStartTimeOverlapWarning("test_metric", pos)
	require.Error(t, warning)
	require.ErrorIs(t, warning, StartTimeOverlapWarning)
	require.ErrorIs(t, warning, PromQLWarning)

	// Test merging of warnings.
	var annos Annotations
	annos.Add(NewStartTimeOverlapWarning("test_metric", pos))
	annos.Add(NewStartTimeOverlapWarning("test_metric", pos))
	annos.Add(NewStartTimeOverlapWarning("test_metric", pos))

	warnings, _ := annos.AsStrings("test query", 0, 0)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "sample has start time that overlaps with previous sample timestamp")
	require.Contains(t, warnings[0], "test_metric")
	// Each warning starts with count=1. After merging 3 warnings: 1+1+1=3 occurrences.
	require.Contains(t, warnings[0], "3 occurrences")
}

func TestStartTimeOverlapWarning_DifferentMetrics(t *testing.T) {
	pos := posrange.PositionRange{Start: 5, End: 10}

	var annos Annotations
	annos.Add(NewStartTimeOverlapWarning("metric_a", pos))
	annos.Add(NewStartTimeOverlapWarning("metric_b", pos))
	annos.Add(NewStartTimeOverlapWarning("metric_a", pos))

	warnings, _ := annos.AsStrings("test query", 0, 0)
	require.Len(t, warnings, 2)

	// Check that we have warnings for both metrics.
	hasMetricA := false
	hasMetricB := false
	for _, w := range warnings {
		if strings.Contains(w, "metric_a") {
			hasMetricA = true
			require.Contains(t, w, "2 occurrences")
		}
		if strings.Contains(w, "metric_b") {
			hasMetricB = true
			require.NotContains(t, w, "occurrences")
		}
	}
	require.True(t, hasMetricA)
	require.True(t, hasMetricB)
}
