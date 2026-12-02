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

package storage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/util/annotations"
)

// prefixScoreFilter accepts values starting with prefix and returns a score
// inversely proportional to the value length (shorter = higher score). Useful
// for asserting top-K behaviour where the filter produces a non-trivial
// distribution of scores.
type prefixScoreFilter struct{ prefix string }

func (f prefixScoreFilter) Accept(v string) (bool, float64) {
	if !strings.HasPrefix(v, f.prefix) {
		return false, 0
	}
	// Score in (0, 1], higher for shorter values.
	return true, 1.0 / float64(1+len(v)-len(f.prefix))
}

// constScoreFilter accepts every value with the same score. It is used to
// exercise the OrderByScoreDesc tie-break on Value asc.
type constScoreFilter float64

func (f constScoreFilter) Accept(string) (bool, float64) { return true, float64(f) }

func TestApplySearchHints(t *testing.T) {
	values := []string{"alpha", "beta", "delta", "epsilon", "gamma"}
	unsortedValues := []string{"alpha", "beta", "gamma", "delta", "epsilon"}

	t.Run("nil hints returns all with score 1", func(t *testing.T) {
		got, err := ApplySearchHints(t.Context(), values, nil)
		require.NoError(t, err)
		require.Len(t, got, len(values))
		for i, r := range got {
			require.Equal(t, values[i], r.Value)
			require.Equal(t, 1.0, r.Score)
		}
	})

	t.Run("no filter ascending limit", func(t *testing.T) {
		got, err := ApplySearchHints(t.Context(), values, &SearchHints{Limit: 3})
		require.NoError(t, err)
		require.Equal(t, []SearchResult{
			{Value: "alpha", Score: 1.0},
			{Value: "beta", Score: 1.0},
			{Value: "delta", Score: 1.0},
		}, got)
	})

	t.Run("no filter descending limit walks input in reverse", func(t *testing.T) {
		got, err := ApplySearchHints(t.Context(), values, &SearchHints{OrderBy: OrderByValueDesc, Limit: 2})
		require.NoError(t, err)
		require.Equal(t, []SearchResult{
			{Value: "gamma", Score: 1.0},
			{Value: "epsilon", Score: 1.0},
		}, got)
	})

	t.Run("filter ascending early exit at limit", func(t *testing.T) {
		hits := 0
		filter := FilterFunc(func(_ string) (bool, float64) {
			hits++
			return true, 1.0
		})
		got, err := ApplySearchHints(t.Context(), values, &SearchHints{Filter: filter, Limit: 2})
		require.NoError(t, err)
		require.Len(t, got, 2)
		// Early exit: the filter should not have been called for values past
		// the second match.
		require.Equal(t, 2, hits)
	})

	t.Run("filter descending reverses then limits", func(t *testing.T) {
		got, err := ApplySearchHints(t.Context(), values, &SearchHints{
			Filter:  prefixScoreFilter{prefix: ""}, // accepts everything.
			OrderBy: OrderByValueDesc,
			Limit:   2,
		})
		require.NoError(t, err)
		require.Len(t, got, 2)
		// Reverse picks gamma then epsilon.
		require.Equal(t, "gamma", got[0].Value)
		require.Equal(t, "epsilon", got[1].Value)
	})

	t.Run("filter descending limit early exits without scanning all", func(t *testing.T) {
		// Counting filter that accepts every value. With early exit we
		// should call Accept at most Limit times for ValueDesc + Filter.
		hits := 0
		filter := FilterFunc(func(string) (bool, float64) {
			hits++
			return true, 1.0
		})
		got, err := ApplySearchHints(t.Context(), values, &SearchHints{
			Filter:  filter,
			OrderBy: OrderByValueDesc,
			Limit:   2,
		})
		require.NoError(t, err)
		require.Equal(t, []SearchResult{
			{Value: "gamma", Score: 1.0},
			{Value: "epsilon", Score: 1.0},
		}, got)
		require.Equal(t, 2, hits, "must early-exit at limit for OrderByValueDesc")
	})

	t.Run("score desc top-K returns best K", func(t *testing.T) {
		// Build a wide value set where score is inversely tied to length.
		// Top-K of size 3 should pick the three shortest "x" values.
		var input []string
		for i := range 100 {
			input = append(input, fmt.Sprintf("x%0*d", i+1, i))
		}
		got, err := ApplySearchHints(t.Context(), input, &SearchHints{
			Filter:  prefixScoreFilter{prefix: "x"},
			OrderBy: OrderByScoreDesc,
			Limit:   3,
		})
		require.NoError(t, err)
		require.Len(t, got, 3)
		// Scores are non-increasing.
		for i := 1; i < len(got); i++ {
			require.GreaterOrEqual(t, got[i-1].Score, got[i].Score)
		}
		// Best score is the shortest value ("x0").
		require.Equal(t, "x0", got[0].Value)
	})

	t.Run("score desc tie-break on Value asc", func(t *testing.T) {
		// With a constant score, ordering tie-breaks on Value ascending.
		got, err := ApplySearchHints(t.Context(), unsortedValues, &SearchHints{
			Filter:  constScoreFilter(0.5),
			OrderBy: OrderByScoreDesc,
			Limit:   3,
		})
		require.NoError(t, err)
		require.Equal(t, []SearchResult{
			{Value: "alpha", Score: 0.5},
			{Value: "beta", Score: 0.5},
			{Value: "delta", Score: 0.5},
		}, got)
	})

	t.Run("score desc unlimited keeps all matches sorted", func(t *testing.T) {
		got, err := ApplySearchHints(t.Context(), unsortedValues, &SearchHints{
			Filter:  prefixScoreFilter{prefix: ""},
			OrderBy: OrderByScoreDesc,
		})
		require.NoError(t, err)
		require.Len(t, got, len(values))
		for i := 1; i < len(got); i++ {
			if got[i-1].Score == got[i].Score {
				require.Less(t, got[i-1].Value, got[i].Value)
				continue
			}
			require.Greater(t, got[i-1].Score, got[i].Score)
		}
	})

	t.Run("near-MaxInt limit does not panic top-K", func(t *testing.T) {
		// Reachable when --web.search.max-limit=0 disables the cap and a
		// client supplies a near-MaxInt limit. The pre-allocation must
		// clamp to len(values) rather than blowing up makeslice.
		got, err := ApplySearchHints(t.Context(), []string{"alpha", "beta", "gamma"}, &SearchHints{
			Filter:  FilterFunc(func(string) (bool, float64) { return true, 0.5 }),
			OrderBy: OrderByScoreDesc,
			Limit:   math.MaxInt,
		})
		require.NoError(t, err)
		require.Len(t, got, 3)
	})

	t.Run("near-MaxInt limit does not panic reverse early exit", func(t *testing.T) {
		got, err := ApplySearchHints(t.Context(), []string{"alpha", "beta", "gamma"}, &SearchHints{
			Filter:  FilterFunc(func(string) (bool, float64) { return true, 1.0 }),
			OrderBy: OrderByValueDesc,
			Limit:   math.MaxInt,
		})
		require.NoError(t, err)
		require.Equal(t, []SearchResult{
			{Value: "gamma", Score: 1.0},
			{Value: "beta", Score: 1.0},
			{Value: "alpha", Score: 1.0},
		}, got)
	})

	t.Run("near-MaxInt limit does not panic linear ascending path", func(t *testing.T) {
		// Same DoS-shape input but routed through applySearchHintsLinear
		// via OrderByValueAsc. linearResultCap must absorb the overflow
		// without makeslice panicking.
		got, err := ApplySearchHints(t.Context(), []string{"alpha", "beta", "gamma"}, &SearchHints{
			Filter:  FilterFunc(func(string) (bool, float64) { return true, 0.5 }),
			OrderBy: OrderByValueAsc,
			Limit:   math.MaxInt,
		})
		require.NoError(t, err)
		require.Len(t, got, 3)
		require.Equal(t, "alpha", got[0].Value)
		require.Equal(t, "gamma", got[2].Value)
	})

	t.Run("resume after", func(t *testing.T) {
		sorted := []string{"a", "c", "e", "g"}
		acceptAll := FilterFunc(func(string) (bool, float64) { return true, 0.5 })
		for _, tc := range []struct {
			name  string
			hints SearchHints
			want  []string
		}{
			{"asc present value", SearchHints{ResumeAfter: "c"}, []string{"e", "g"}},
			{"asc absent value", SearchHints{ResumeAfter: "d"}, []string{"e", "g"}},
			{"asc before every value", SearchHints{ResumeAfter: "0"}, []string{"a", "c", "e", "g"}},
			{"asc last value", SearchHints{ResumeAfter: "g"}, []string{}},
			{"asc limit counts after resume", SearchHints{ResumeAfter: "a", Limit: 2}, []string{"c", "e"}},
			{"asc filter limit", SearchHints{ResumeAfter: "a", Limit: 2, Filter: acceptAll}, []string{"c", "e"}},
			{"desc present value", SearchHints{ResumeAfter: "e", OrderBy: OrderByValueDesc}, []string{"c", "a"}},
			{"desc absent value", SearchHints{ResumeAfter: "f", OrderBy: OrderByValueDesc}, []string{"e", "c", "a"}},
			{"desc first value", SearchHints{ResumeAfter: "a", OrderBy: OrderByValueDesc}, []string{}},
			{"desc filter limit", SearchHints{ResumeAfter: "g", OrderBy: OrderByValueDesc, Limit: 2, Filter: acceptAll}, []string{"e", "c"}},
			{"desc filter no limit", SearchHints{ResumeAfter: "g", OrderBy: OrderByValueDesc, Filter: acceptAll}, []string{"e", "c", "a"}},
			{"value order ignores ScoreAfter", SearchHints{ResumeAfter: "c", ScoreAfter: math.NaN()}, []string{"e", "g"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := ApplySearchHints(t.Context(), sorted, &tc.hints)
				require.NoError(t, err)
				gotValues := make([]string, len(got))
				for i, r := range got {
					gotValues[i] = r.Value
				}
				require.Equal(t, tc.want, gotValues)
			})
		}
	})

	t.Run("score resume after", func(t *testing.T) {
		// Score order is (0.9, c), (0.9, g), (0.5, a), (0.5, e). The input is
		// not sorted, because tsdb passes unsorted values for score order.
		unsorted := []string{"g", "a", "e", "c"}
		scores := map[string]float64{"a": 0.5, "c": 0.9, "e": 0.5, "g": 0.9}
		filter := FilterFunc(func(v string) (bool, float64) { return true, scores[v] })
		for _, tc := range []struct {
			name       string
			after      string
			afterScore float64
			want       []string
		}{
			{"tie at the resume score", "c", 0.9, []string{"g", "a", "e"}},
			{"last value of a score", "g", 0.9, []string{"a", "e"}},
			{"absent value at the resume score", "d", 0.9, []string{"g", "a", "e"}},
			{"absent score", "zzz", 0.7, []string{"a", "e"}},
			{"above every score", "a", 1, []string{"c", "g", "a", "e"}},
			{"inside the lowest score", "a", 0.5, []string{"e"}},
			{"last result", "e", 0.5, []string{}},
		} {
			for _, limit := range []int{0, 1, 2, 10} {
				t.Run(fmt.Sprintf("%s/limit=%d", tc.name, limit), func(t *testing.T) {
					hints := &SearchHints{Filter: filter, OrderBy: OrderByScoreDesc, Limit: limit, ResumeAfter: tc.after, ScoreAfter: tc.afterScore}
					got, err := ApplySearchHints(t.Context(), unsorted, hints)
					require.NoError(t, err)
					want := tc.want
					if limit > 0 && len(want) > limit {
						want = want[:limit]
					}
					gotValues := make([]string, len(got))
					for i, r := range got {
						gotValues[i] = r.Value
						require.Equal(t, scores[r.Value], r.Score)
					}
					require.Equal(t, want, gotValues)
					_, wrapped := hints.Filter.(*scoreCursorFilter)
					require.False(t, wrapped, "ApplySearchHints must not change the hints of the caller")
				})
			}
		}

		t.Run("pages walk every value once", func(t *testing.T) {
			var values []string
			scores := map[string]float64{}
			for i := range 50 {
				v := fmt.Sprintf("v%02d", i)
				values = append(values, v)
				// Five scores, so every page boundary below falls inside a tie.
				scores[v] = float64(i%5+1) / 5
			}
			filter := FilterFunc(func(v string) (bool, float64) { return true, scores[v] })
			all, err := ApplySearchHints(t.Context(), values, &SearchHints{Filter: filter, OrderBy: OrderByScoreDesc})
			require.NoError(t, err)
			require.Len(t, all, len(values))
			for _, limit := range []int{1, 3, 7} {
				var got []SearchResult
				hints := SearchHints{Filter: filter, OrderBy: OrderByScoreDesc, Limit: limit}
				for range len(values) + 1 {
					page, err := ApplySearchHints(t.Context(), values, &hints)
					require.NoError(t, err)
					if len(page) == 0 {
						break
					}
					got = append(got, page...)
					last := page[len(page)-1]
					hints.ResumeAfter, hints.ScoreAfter = last.Value, last.Score
				}
				require.Equal(t, all, got, "limit=%d", limit)
			}
		})

		t.Run("no filter", func(t *testing.T) {
			sorted := []string{"a", "c", "e", "g"}
			for _, tc := range []struct {
				name       string
				afterScore float64
				limit      int
				want       []string
			}{
				{"resume at score 1", 1, 0, []string{"e", "g"}},
				{"resume at score 1 with limit", 1, 1, []string{"e"}},
				{"resume below score 1", 0.5, 0, []string{}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					got, err := ApplySearchHints(t.Context(), sorted, &SearchHints{OrderBy: OrderByScoreDesc, Limit: tc.limit, ResumeAfter: "c", ScoreAfter: tc.afterScore})
					require.NoError(t, err)
					gotValues := make([]string, len(got))
					for i, r := range got {
						gotValues[i] = r.Value
					}
					require.Equal(t, tc.want, gotValues)
				})
			}
		})

		for _, tc := range []struct {
			name  string
			hints SearchHints
			want  string
		}{
			{"NaN", SearchHints{ResumeAfter: "a", ScoreAfter: math.NaN()}, "ScoreAfter NaN is not in [0, 1]"},
			{"negative", SearchHints{ResumeAfter: "a", ScoreAfter: -0.1}, "ScoreAfter -0.1 is not in [0, 1]"},
			{"above 1", SearchHints{ResumeAfter: "a", ScoreAfter: 1.1}, "ScoreAfter 1.1 is not in [0, 1]"},
			{"without ResumeAfter", SearchHints{ScoreAfter: 0.5}, "ScoreAfter must be 0 when ResumeAfter is empty"},
		} {
			for _, withFilter := range []bool{false, true} {
				t.Run(fmt.Sprintf("invalid %s/filter=%t", tc.name, withFilter), func(t *testing.T) {
					hints := tc.hints
					hints.OrderBy = OrderByScoreDesc
					if withFilter {
						hints.Filter = filter
					}
					_, err := ApplySearchHints(t.Context(), unsorted, &hints)
					require.EqualError(t, err, "invalid search hints: "+tc.want)
				})
			}
		}
	})

	t.Run("filter selectivity 1 percent caps allocation", func(t *testing.T) {
		// 10k values, 1% match. Without the alloc cap fix the result slice
		// would be sized to 10k. We don't directly assert capacity here (it
		// is implementation-defined), but exercising this path under -race
		// catches regressions in the linear capacity helper.
		var input []string
		for i := range 10000 {
			input = append(input, fmt.Sprintf("v%04d", i))
		}
		got, err := ApplySearchHints(t.Context(), input, &SearchHints{
			Filter: FilterFunc(func(v string) (bool, float64) {
				// Match values whose decimal representation ends in "00".
				return strings.HasSuffix(v, "00"), 0.5
			}),
			Limit: 50,
		})
		require.NoError(t, err)
		require.LessOrEqual(t, len(got), 50)
	})

	// The contexts below carry custom causes because callers classify the
	// returned error by the standard context errors, which a cause must not
	// replace.
	t.Run("cancellation", func(t *testing.T) {
		t.Run("already canceled", func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(errors.New("request canceled"))

			for _, hints := range []*SearchHints{nil, {OrderBy: OrderByValueAsc}, {OrderBy: OrderByValueDesc}, {OrderBy: OrderByScoreDesc}} {
				results, err := ApplySearchHints(ctx, []string{"alpha"}, hints)
				require.ErrorIs(t, err, context.Canceled)
				require.Nil(t, results)
			}
		})

		for _, order := range []Ordering{OrderByValueAsc, OrderByValueDesc, OrderByScoreDesc} {
			t.Run(fmt.Sprintf("order_%d", order), func(t *testing.T) {
				t.Run("during filtering", func(t *testing.T) {
					cause := errors.New("filter canceled")
					ctx, cancel := context.WithCancelCause(t.Context())
					defer cancel(nil)
					calls := 0
					values := make([]string, 1024)
					for i := range values {
						values[i] = fmt.Sprintf("value-%04d", i)
					}
					hints := &SearchHints{
						OrderBy: order,
						Limit:   512,
						Filter: FilterFunc(func(string) (bool, float64) {
							calls++
							if calls == 5 {
								cancel(cause)
							}
							return true, 1
						}),
					}

					results, err := ApplySearchHints(ctx, values, hints)
					require.ErrorIs(t, err, context.Canceled)
					require.Nil(t, results)
					require.LessOrEqual(t, calls, checkContextEveryNIterations)
				})

				// The context is only checked every checkContextEveryNIterations
				// values, so a cancellation during the last call goes unseen. The
				// scan has finished by then, and the complete result is returned
				// rather than discarded.
				t.Run("on final filter call returns completed results", func(t *testing.T) {
					ctx, cancel := context.WithCancelCause(t.Context())
					defer cancel(nil)
					calls := 0
					hints := &SearchHints{
						OrderBy: order,
						Limit:   3,
						Filter: FilterFunc(func(string) (bool, float64) {
							calls++
							if calls == 3 {
								cancel(errors.New("filter canceled"))
							}
							return true, 1
						}),
					}

					results, err := ApplySearchHints(ctx, []string{"alpha", "beta", "gamma"}, hints)
					require.NoError(t, err)
					require.Equal(t, 3, calls)
					// Uniform scores tie-break on Value asc, so only OrderByValueDesc
					// reverses the input.
					expected := []SearchResult{{Value: "alpha", Score: 1}, {Value: "beta", Score: 1}, {Value: "gamma", Score: 1}}
					if order == OrderByValueDesc {
						expected = []SearchResult{{Value: "gamma", Score: 1}, {Value: "beta", Score: 1}, {Value: "alpha", Score: 1}}
					}
					require.Equal(t, expected, results)
				})
			})
		}
	})
}

func TestNewSearchResultSetFromSliceAndError(t *testing.T) {
	// Verify that the warns parameter round-trips through Warnings() and
	// that Err() is hidden until the slice is exhausted, so callers see
	// the partial-results-then-error shape the helper documents.
	var warns annotations.Annotations
	warns.Add(errors.New("upstream warning"))

	results := []SearchResult{
		{Value: "alpha", Score: 1.0},
		{Value: "beta", Score: 1.0},
	}
	rs := NewSearchResultSetFromSliceAndError(results, warns, errors.New("tail failure"))

	var got []SearchResult
	for rs.Next() {
		got = append(got, rs.At())
		// Warnings are observable from the start, before iteration ends.
		require.NotNil(t, rs.Warnings())
		// Err() must remain nil while the slice is still producing values.
		require.NoError(t, rs.Err())
	}
	require.Equal(t, results, got)
	require.Error(t, rs.Err())
	require.Contains(t, rs.Err().Error(), "tail failure")

	// Warnings still reflect the upstream payload after iteration ended.
	gotWarnings := rs.Warnings().AsErrors()
	require.Len(t, gotWarnings, 1)
	require.Contains(t, gotWarnings[0].Error(), "upstream warning")

	require.NoError(t, rs.Close())
}

func TestLinearResultCap(t *testing.T) {
	// Boundary: limit smaller than the floor.
	require.Equal(t, minLinearAllocCap, linearResultCap(10000, 10))
	// Limit zero means unlimited; cap grows to len.
	require.Equal(t, 10000, linearResultCap(10000, 0))
	// Cap is capped by len(values).
	require.Equal(t, 50, linearResultCap(50, 100))
	// 2*limit dominates when above the floor and below len.
	require.Equal(t, 1000, linearResultCap(10000, 500))
	// Overflow fallback returns the small-allocation floor so a near-MaxInt
	// limit does not pull a multi-MB upfront allocation when the filter
	// would reject most of the input anyway.
	require.Equal(t, minLinearAllocCap, linearResultCap(10000, math.MaxInt))
}

// FilterFunc adapts a function to the Filter interface for testing.
type FilterFunc func(string) (bool, float64)

func (f FilterFunc) Accept(v string) (bool, float64) { return f(v) }

func BenchmarkApplySearchHints(b *testing.B) {
	const n = 100_000
	values := make([]string, n)
	for i := range values {
		values[i] = fmt.Sprintf("metric_%07d", i)
	}

	cases := []struct {
		name  string
		hints *SearchHints
	}{
		{"NoFilter_NoLimit_Asc", &SearchHints{OrderBy: OrderByValueAsc}},
		{"NoFilter_Limit100_Asc", &SearchHints{OrderBy: OrderByValueAsc, Limit: 100}},
		{"NoFilter_Limit100_Desc", &SearchHints{OrderBy: OrderByValueDesc, Limit: 100}},
		{"Filter1pct_NoLimit_Asc", &SearchHints{Filter: FilterFunc(func(v string) (bool, float64) {
			return strings.HasSuffix(v, "00"), 1.0
		})}},
		{"Filter1pct_Limit100_Asc", &SearchHints{Filter: FilterFunc(func(v string) (bool, float64) {
			return strings.HasSuffix(v, "00"), 1.0
		}), Limit: 100}},
		{"Filter50pct_TopK100_ScoreDesc", &SearchHints{Filter: FilterFunc(func(v string) (bool, float64) {
			// Diversify scores by hashing the trailing two characters
			// so the heap exercises real reorderings, not just the
			// tied-score replace path.
			b0 := v[len(v)-1]
			if b0&1 != 0 {
				return false, 0
			}
			b1 := v[len(v)-2]
			score := float64(int(b0)*31+int(b1)%53) / 1024.0
			if score > 1.0 {
				score = 1.0
			}
			return true, score
		}), OrderBy: OrderByScoreDesc, Limit: 100}},
	}

	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			ctx := b.Context()
			for b.Loop() {
				_, err := ApplySearchHints(ctx, values, c.hints)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
