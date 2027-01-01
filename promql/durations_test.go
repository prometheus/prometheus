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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/promql/parser"
)

func TestDurationVisitor(t *testing.T) {
	p := parser.NewParser(parser.Options{})
	complexExpr := `sum_over_time(
		rate(metric[5m] offset 1h)[10m:30s] offset 2h
	) + 
	avg_over_time(
		metric[1h + 30m] offset -1h
	) * 
	count_over_time(
		metric[2h * 0.5]
	)`

	expr, err := p.ParseExpr(complexExpr)
	require.NoError(t, err)

	err = parser.Walk(&durationVisitor{}, expr, nil)
	require.NoError(t, err)

	// Verify different parts of the expression have correct durations.
	// This is a binary expression at the top level.
	binExpr, ok := expr.(*parser.BinaryExpr)
	require.True(t, ok, "Expected binary expression at top level")

	// Left side should be sum_over_time with subquery.
	leftCall, ok := binExpr.LHS.(*parser.Call)
	require.True(t, ok, "Expected call expression on left side")
	require.Equal(t, "sum_over_time", leftCall.Func.Name)

	// Extract the subquery from sum_over_time.
	sumSubquery, ok := leftCall.Args[0].(*parser.SubqueryExpr)
	require.True(t, ok, "Expected subquery in sum_over_time")
	require.Equal(t, 10*time.Minute, sumSubquery.Range)
	require.Equal(t, 30*time.Second, sumSubquery.Step)
	require.Equal(t, 2*time.Hour, sumSubquery.OriginalOffset)

	// Extract the rate call inside the subquery.
	rateCall, ok := sumSubquery.Expr.(*parser.Call)
	require.True(t, ok, "Expected rate call in subquery")
	require.Equal(t, "rate", rateCall.Func.Name)

	// Extract the matrix selector from rate.
	rateMatrix, ok := rateCall.Args[0].(*parser.MatrixSelector)
	require.True(t, ok, "Expected matrix selector in rate")
	require.Equal(t, 5*time.Minute, rateMatrix.Range)
	require.Equal(t, 1*time.Hour, rateMatrix.VectorSelector.(*parser.VectorSelector).OriginalOffset)

	// Right side should be another binary expression (multiplication).
	rightBinExpr, ok := binExpr.RHS.(*parser.BinaryExpr)
	require.True(t, ok, "Expected binary expression on right side")

	// Left side of multiplication should be avg_over_time.
	avgCall, ok := rightBinExpr.LHS.(*parser.Call)
	require.True(t, ok, "Expected call expression on left side of multiplication")
	require.Equal(t, "avg_over_time", avgCall.Func.Name)

	// Extract the matrix selector from avg_over_time.
	avgMatrix, ok := avgCall.Args[0].(*parser.MatrixSelector)
	require.True(t, ok, "Expected matrix selector in avg_over_time")
	require.Equal(t, 90*time.Minute, avgMatrix.Range) // 1h + 30m
	require.Equal(t, -1*time.Hour, avgMatrix.VectorSelector.(*parser.VectorSelector).OriginalOffset)

	// Right side of multiplication should be count_over_time.
	countCall, ok := rightBinExpr.RHS.(*parser.Call)
	require.True(t, ok, "Expected call expression on right side of multiplication")
	require.Equal(t, "count_over_time", countCall.Func.Name)

	// Extract the matrix selector from count_over_time.
	countMatrix, ok := countCall.Args[0].(*parser.MatrixSelector)
	require.True(t, ok, "Expected matrix selector in count_over_time")
	require.Equal(t, 1*time.Hour, countMatrix.Range) // 2h * 0.5
}

func TestCalculateDuration(t *testing.T) {
	tests := []struct {
		name                string
		expr                parser.Expr
		expected            time.Duration
		errorMessage        string
		allowZeroOrNegative bool
	}{
		{
			name: "addition",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 5},
				RHS: &parser.NumberLiteral{Val: 10},
				Op:  parser.ADD,
			},
			expected: 15 * time.Second,
		},
		{
			name: "subtraction",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 15},
				RHS: &parser.NumberLiteral{Val: 5},
				Op:  parser.SUB,
			},
			expected: 10 * time.Second,
		},
		{
			name: "subtraction with negative",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 5},
				RHS: &parser.NumberLiteral{Val: 10},
				Op:  parser.SUB,
			},
			errorMessage: "duration must be at least 1ms",
		},
		{
			name: "multiplication",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 5},
				RHS: &parser.NumberLiteral{Val: 3},
				Op:  parser.MUL,
			},
			expected: 15 * time.Second,
		},
		{
			name: "division",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 15},
				RHS: &parser.NumberLiteral{Val: 3},
				Op:  parser.DIV,
			},
			expected: 5 * time.Second,
		},
		{
			name: "modulo with numbers",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 17},
				RHS: &parser.NumberLiteral{Val: 5},
				Op:  parser.MOD,
			},
			expected: 2 * time.Second,
		},
		{
			name: "power",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 2},
				RHS: &parser.NumberLiteral{Val: 3},
				Op:  parser.POW,
			},
			expected: 8 * time.Second,
		},
		{
			name: "complex expression",
			expr: &parser.DurationExpr{
				LHS: &parser.DurationExpr{
					LHS: &parser.NumberLiteral{Val: 2},
					RHS: &parser.DurationExpr{
						LHS: &parser.NumberLiteral{Val: 3},
						RHS: &parser.NumberLiteral{Val: 4},
						Op:  parser.ADD,
					},
					Op: parser.MUL,
				},
				RHS: &parser.NumberLiteral{Val: 1},
				Op:  parser.SUB,
			},
			expected: 13 * time.Second,
		},
		{
			name: "unary negative",
			expr: &parser.DurationExpr{
				RHS: &parser.NumberLiteral{Val: 5},
				Op:  parser.SUB,
			},
			expected:            -5 * time.Second,
			allowZeroOrNegative: true,
		},
		{
			name: "step",
			expr: &parser.DurationExpr{
				Op: parser.STEP,
			},
			expected: 1 * time.Second,
		},
		{
			name: "step multiplication",
			expr: &parser.DurationExpr{
				LHS: &parser.DurationExpr{
					Op: parser.STEP,
				},
				RHS: &parser.NumberLiteral{Val: 3},
				Op:  parser.MUL,
			},
			expected: 3 * time.Second,
		},
		{
			name: "range",
			expr: &parser.DurationExpr{
				Op: parser.RANGE,
			},
			expected: 5 * time.Minute,
		},
		{
			name: "range division",
			expr: &parser.DurationExpr{
				LHS: &parser.DurationExpr{
					Op: parser.RANGE,
				},
				RHS: &parser.NumberLiteral{Val: 2},
				Op:  parser.DIV,
			},
			expected: 150 * time.Second,
		},
		{
			name: "max_of of step and range",
			expr: &parser.DurationExpr{
				LHS: &parser.DurationExpr{
					Op: parser.STEP,
				},
				RHS: &parser.DurationExpr{
					Op: parser.RANGE,
				},
				Op: parser.MAX_OF,
			},
			expected: 5 * time.Minute,
		},
		{
			name: "division by zero",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 5},
				RHS: &parser.DurationExpr{
					LHS: &parser.NumberLiteral{Val: 5},
					RHS: &parser.NumberLiteral{Val: 5},
					Op:  parser.SUB,
				},
				Op: parser.DIV,
			},
			errorMessage: "division by zero",
		},
		{
			name: "modulo by zero",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 5},
				RHS: &parser.DurationExpr{
					LHS: &parser.NumberLiteral{Val: 5},
					RHS: &parser.NumberLiteral{Val: 5},
					Op:  parser.SUB,
				},
				Op: parser.MOD,
			},
			errorMessage: "modulo by zero",
		},
		{
			name: "NaN from negative base raised to fractional power",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: -1},
				RHS: &parser.NumberLiteral{Val: 0.5},
				Op:  parser.POW,
			},
			errorMessage:        "duration is NaN or infinite",
			allowZeroOrNegative: true,
		},
		{
			name: "infinity from huge power",
			expr: &parser.DurationExpr{
				LHS: &parser.NumberLiteral{Val: 2},
				RHS: &parser.NumberLiteral{Val: 1e10},
				Op:  parser.POW,
			},
			errorMessage: "duration is NaN or infinite",
		},
		{
			name:         "duration exceeds time.Duration range",
			expr:         &parser.NumberLiteral{Val: 1e10},
			errorMessage: "duration is out of range",
		},
		{
			name:         "duration rounds down to zero",
			expr:         &parser.NumberLiteral{Val: 0.00025},
			errorMessage: "duration must be at least 1ms",
		},
		{
			name:                "zero after conversion is allowed for offsets",
			expr:                &parser.NumberLiteral{Val: 0.00025},
			allowZeroOrNegative: true,
			expected:            0,
		},
		{
			name: "duration just below the upper bound is accepted",
			expr: &parser.NumberLiteral{Val: 1e9},
			// 1e9 seconds is below 1<<63/1e9 seconds (~9.22e9), so it is
			// representable as a time.Duration. The exact value is preserved.
			expected: time.Duration(1e9) * time.Second,
		},
		{
			name: "duration rounding up past the upper bound is rejected",
			// 9223372036.8546s rounds to 9223372036855ms, one millisecond
			// more than a time.Duration can hold; converting it would
			// overflow.
			expr:         &parser.NumberLiteral{Val: 9223372036.8546},
			errorMessage: "duration is out of range",
		},
		{
			name:                "duration rounding down past the lower bound is rejected",
			expr:                &parser.NumberLiteral{Val: -9223372036.8546},
			errorMessage:        "duration is out of range",
			allowZeroOrNegative: true,
		},
		{
			name: "duration just inside the rounded upper bound is accepted",
			// 9223372036.8544s rounds to 9223372036854ms, the largest whole
			// number of milliseconds a time.Duration can hold.
			expr:     &parser.NumberLiteral{Val: 9223372036.8544},
			expected: time.Duration(9223372036854) * time.Millisecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := &durationVisitor{step: 1 * time.Second, queryRange: 5 * time.Minute}
			result, err := v.calculateDuration(tt.expr, tt.allowZeroOrNegative)
			if tt.errorMessage != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errorMessage)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.expected, result)
		})
	}
}

// Duration expressions must evaluate to exactly the same duration as the
// plain form: (1s1ms) is 1001ms, not 1000ms. The literal is carried as
// float64 seconds (1.001 is stored as 1.0009999999999998898...), so the
// conversion to time.Duration must round rather than truncate.
func TestDurationExprMillisecondExactness(t *testing.T) {
	p := parser.NewParser(parser.Options{})
	for _, tc := range []struct {
		query   string
		want    time.Duration
		wantErr string
	}{
		{query: "m offset (1s1ms)", want: 1001 * time.Millisecond},
		{query: "m offset (1s + 1ms)", want: 1001 * time.Millisecond},
		{query: "m offset (-1s1ms)", want: -1001 * time.Millisecond},
		{query: "m offset (2s500ms)", want: 2500 * time.Millisecond},
		{query: "m offset (1m1s1ms)", want: 61001 * time.Millisecond},
		// 9223372036.8546s rounds to a whole number of milliseconds that
		// overflows time.Duration, so it must be rejected instead of
		// wrapping to a negative duration.
		{query: "m offset (9223372036.8546 * 1s)", wantErr: "duration is out of range"},
		{query: "m offset (-9223372036.8546 * 1s)", wantErr: "duration is out of range"},
	} {
		expr, err := p.ParseExpr(tc.query)
		require.NoError(t, err)
		out, err := PreprocessExpr(expr, time.Unix(0, 0), time.Unix(3600, 0), time.Minute)
		if tc.wantErr != "" {
			require.Error(t, err, "query %q", tc.query)
			require.Contains(t, err.Error(), tc.wantErr, "query %q", tc.query)
			continue
		}
		require.NoError(t, err)
		vs, ok := out.(*parser.VectorSelector)
		require.True(t, ok, "expected vector selector for %q", tc.query)
		require.Equal(t, tc.want, vs.OriginalOffset, "query %q", tc.query)
	}
}

func TestDurationExprErrorPosition(t *testing.T) {
	engine := NewEngine(EngineOpts{Parser: parser.NewParser(parser.Options{})})
	t.Cleanup(func() { require.NoError(t, engine.Close()) })

	_, err := engine.NewInstantQuery(context.Background(), nil, nil, "rate(up[step()])", time.Unix(0, 0))
	require.EqualError(t, err, "1:9: parse error: duration must be at least 1ms")

	_, err = engine.NewRangeQuery(context.Background(), nil, nil, "sum(\n  rate(up[1m-1m]))", time.Unix(0, 0), time.Unix(60, 0), time.Second)
	require.EqualError(t, err, "2:11: parse error: duration must be at least 1ms")
}
