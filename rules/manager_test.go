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

package rules

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unique"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/rulefmt"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/tsdb/agent"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
	"github.com/prometheus/prometheus/tsdb/wlog"
	"github.com/prometheus/prometheus/util/features"
	"github.com/prometheus/prometheus/util/stats"
	"github.com/prometheus/prometheus/util/teststorage"
	prom_testutil "github.com/prometheus/prometheus/util/testutil"
)

func TestMain(m *testing.M) {
	prom_testutil.TolerantVerifyLeak(m)
}

func TestAlertingRule(t *testing.T) {
	storage := promqltest.LoadedStorage(t, `
		load 5m
			http_requests{job="app-server", instance="0", group="canary", severity="overwrite-me"}	75 85  95 105 105  95  85
			http_requests{job="app-server", instance="1", group="canary", severity="overwrite-me"}	80 90 100 110 120 130 140
	`)

	expr, err := testParser.ParseExpr(`http_requests{group="canary", job="app-server"} < 100`)
	require.NoError(t, err)

	rule := NewAlertingRule(
		"HTTPRequestRateLow",
		expr,
		time.Minute,
		0,
		labels.FromStrings("severity", "{{\"c\"}}ritical"),
		labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil,
	)
	result := promql.Vector{
		promql.Sample{
			Metric: labels.FromStrings(
				"__name__", "ALERTS",
				"alertname", "HTTPRequestRateLow",
				"alertstate", "pending",
				"group", "canary",
				"instance", "0",
				"job", "app-server",
				"severity", "critical",
			),
			F: 1,
		},
		promql.Sample{
			Metric: labels.FromStrings(
				"__name__", "ALERTS",
				"alertname", "HTTPRequestRateLow",
				"alertstate", "pending",
				"group", "canary",
				"instance", "1",
				"job", "app-server",
				"severity", "critical",
			),
			F: 1,
		},
		promql.Sample{
			Metric: labels.FromStrings(
				"__name__", "ALERTS",
				"alertname", "HTTPRequestRateLow",
				"alertstate", "firing",
				"group", "canary",
				"instance", "0",
				"job", "app-server",
				"severity", "critical",
			),
			F: 1,
		},
		promql.Sample{
			Metric: labels.FromStrings(
				"__name__", "ALERTS",
				"alertname", "HTTPRequestRateLow",
				"alertstate", "firing",
				"group", "canary",
				"instance", "1",
				"job", "app-server",
				"severity", "critical",
			),
			F: 1,
		},
	}

	baseTime := time.Unix(0, 0)

	tests := []struct {
		time   time.Duration
		result promql.Vector
	}{
		{
			time:   0,
			result: result[:2],
		},
		{
			time:   5 * time.Minute,
			result: result[2:],
		},
		{
			time:   10 * time.Minute,
			result: result[2:3],
		},
		{
			time:   15 * time.Minute,
			result: nil,
		},
		{
			time:   20 * time.Minute,
			result: nil,
		},
		{
			time:   25 * time.Minute,
			result: result[:1],
		},
		{
			time:   30 * time.Minute,
			result: result[2:3],
		},
	}

	ng := testEngine(t)
	for i, test := range tests {
		t.Logf("case %d", i)

		evalTime := baseTime.Add(test.time)

		res, err := rule.Eval(context.TODO(), 0, evalTime, EngineQueryFunc(ng, storage), nil, 0)
		require.NoError(t, err)

		var filteredRes promql.Vector // After removing 'ALERTS_FOR_STATE' samples.
		for _, smpl := range res {
			smplName := smpl.Metric.Get("__name__")
			if smplName == "ALERTS" {
				filteredRes = append(filteredRes, smpl)
			} else {
				// If not 'ALERTS', it has to be 'ALERTS_FOR_STATE'.
				require.Equal(t, "ALERTS_FOR_STATE", smplName)
			}
		}
		for i := range test.result {
			test.result[i].T = timestamp.FromTime(evalTime)
		}
		require.Len(t, filteredRes, len(test.result), "%d. Number of samples in expected and actual output don't match (%d vs. %d)", i, len(test.result), len(res))

		sort.Slice(filteredRes, func(i, j int) bool {
			return labels.Compare(filteredRes[i].Metric, filteredRes[j].Metric) < 0
		})
		prom_testutil.RequireEqual(t, test.result, filteredRes)

		for _, aa := range rule.ActiveAlerts() {
			require.Empty(t, aa.Labels.Get(model.MetricNameLabel), "%s label set on active alert: %s", model.MetricNameLabel, aa.Labels)
		}
	}
}

func TestForStateAddSamples(t *testing.T) {
	for _, queryOffset := range []time.Duration{0, time.Minute} {
		t.Run(fmt.Sprintf("queryOffset %s", queryOffset.String()), func(t *testing.T) {
			storage := promqltest.LoadedStorage(t, `
		load 5m
			http_requests{job="app-server", instance="0", group="canary", severity="overwrite-me"}	75 85  95 105 105  95  85
			http_requests{job="app-server", instance="1", group="canary", severity="overwrite-me"}	80 90 100 110 120 130 140
	`)

			expr, err := testParser.ParseExpr(`http_requests{group="canary", job="app-server"} < 100`)
			require.NoError(t, err)

			rule := NewAlertingRule(
				"HTTPRequestRateLow",
				expr,
				time.Minute,
				0,
				labels.FromStrings("severity", "{{\"c\"}}ritical"),
				labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil,
			)
			result := promql.Vector{
				promql.Sample{
					Metric: labels.FromStrings(
						"__name__", "ALERTS_FOR_STATE",
						"alertname", "HTTPRequestRateLow",
						"group", "canary",
						"instance", "0",
						"job", "app-server",
						"severity", "critical",
					),
					F: 1,
				},
				promql.Sample{
					Metric: labels.FromStrings(
						"__name__", "ALERTS_FOR_STATE",
						"alertname", "HTTPRequestRateLow",
						"group", "canary",
						"instance", "1",
						"job", "app-server",
						"severity", "critical",
					),
					F: 1,
				},
				promql.Sample{
					Metric: labels.FromStrings(
						"__name__", "ALERTS_FOR_STATE",
						"alertname", "HTTPRequestRateLow",
						"group", "canary",
						"instance", "0",
						"job", "app-server",
						"severity", "critical",
					),
					F: 1,
				},
				promql.Sample{
					Metric: labels.FromStrings(
						"__name__", "ALERTS_FOR_STATE",
						"alertname", "HTTPRequestRateLow",
						"group", "canary",
						"instance", "1",
						"job", "app-server",
						"severity", "critical",
					),
					F: 1,
				},
			}

			baseTime := time.Unix(0, 0)

			tests := []struct {
				time            time.Duration
				result          promql.Vector
				persistThisTime bool // If true, it means this 'time' is persisted for 'for'.
			}{
				{
					time:            0,
					result:          append(promql.Vector{}, result[:2]...),
					persistThisTime: true,
				},
				{
					time:   5 * time.Minute,
					result: append(promql.Vector{}, result[2:]...),
				},
				{
					time:   10 * time.Minute,
					result: append(promql.Vector{}, result[2:3]...),
				},
				{
					time:   15 * time.Minute,
					result: nil,
				},
				{
					time:   20 * time.Minute,
					result: nil,
				},
				{
					time:            25 * time.Minute,
					result:          append(promql.Vector{}, result[:1]...),
					persistThisTime: true,
				},
				{
					time:   30 * time.Minute,
					result: append(promql.Vector{}, result[2:3]...),
				},
			}

			ng := testEngine(t)
			var forState float64
			for i, test := range tests {
				t.Logf("case %d", i)
				evalTime := baseTime.Add(test.time).Add(queryOffset)

				if test.persistThisTime {
					forState = float64(evalTime.Unix())
				}
				if test.result == nil {
					forState = float64(value.StaleNaN)
				}

				res, err := rule.Eval(context.TODO(), queryOffset, evalTime, EngineQueryFunc(ng, storage), nil, 0)
				require.NoError(t, err)

				var filteredRes promql.Vector // After removing 'ALERTS' samples.
				for _, smpl := range res {
					smplName := smpl.Metric.Get("__name__")
					if smplName == "ALERTS_FOR_STATE" {
						filteredRes = append(filteredRes, smpl)
					} else {
						// If not 'ALERTS_FOR_STATE', it has to be 'ALERTS'.
						require.Equal(t, "ALERTS", smplName)
					}
				}
				for i := range test.result {
					test.result[i].T = timestamp.FromTime(evalTime.Add(-queryOffset))
					// Updating the expected 'for' state.
					if test.result[i].F >= 0 {
						test.result[i].F = forState
					}
				}
				require.Len(t, filteredRes, len(test.result), "%d. Number of samples in expected and actual output don't match (%d vs. %d)", i, len(test.result), len(res))

				sort.Slice(filteredRes, func(i, j int) bool {
					return labels.Compare(filteredRes[i].Metric, filteredRes[j].Metric) < 0
				})
				prom_testutil.RequireEqual(t, test.result, filteredRes)

				for _, aa := range rule.ActiveAlerts() {
					require.Empty(t, aa.Labels.Get(model.MetricNameLabel), "%s label set on active alert: %s", model.MetricNameLabel, aa.Labels)
				}
			}
		})
	}
}

// sortAlerts sorts `[]*Alert` w.r.t. the Labels.
func sortAlerts(items []*Alert) {
	sort.Slice(items, func(i, j int) bool {
		return labels.Compare(items[i].Labels, items[j].Labels) <= 0
	})
}

func TestForStateRestoreHoldDuration(t *testing.T) {
	for _, test := range []struct {
		name               string
		holdDuration       time.Duration
		initialEvaluations []time.Duration
		restoreDuration    time.Duration
		priorState         AlertState
		activeAt           time.Duration
		nextState          AlertState
	}{
		{
			name:               "firing below grace period",
			holdDuration:       5 * time.Minute,
			initialEvaluations: []time.Duration{0, 4 * time.Minute, 6 * time.Minute, 8 * time.Minute},
			restoreDuration:    12 * time.Minute,
			priorState:         StateFiring,
			nextState:          StateFiring,
		},
		{
			name:               "firing at grace period",
			holdDuration:       10 * time.Minute,
			initialEvaluations: []time.Duration{0, 9 * time.Minute, 11 * time.Minute, 13 * time.Minute},
			restoreDuration:    17 * time.Minute,
			priorState:         StateFiring,
			nextState:          StateFiring,
		},
		{
			name:               "firing above grace period",
			holdDuration:       15 * time.Minute,
			initialEvaluations: []time.Duration{0, 14 * time.Minute, 16 * time.Minute, 18 * time.Minute},
			restoreDuration:    22 * time.Minute,
			priorState:         StateFiring,
			nextState:          StateFiring,
		},
		{
			name:               "pending below grace period restarts hold duration",
			holdDuration:       5 * time.Minute,
			initialEvaluations: []time.Duration{0, 2 * time.Minute},
			restoreDuration:    6 * time.Minute,
			priorState:         StatePending,
			activeAt:           5 * time.Minute,
			nextState:          StatePending,
		},
		{
			name:               "pending above grace period excludes outage",
			holdDuration:       25 * time.Minute,
			initialEvaluations: []time.Duration{0, 5 * time.Minute},
			restoreDuration:    15 * time.Minute,
			priorState:         StatePending,
			activeAt:           10 * time.Minute,
			nextState:          StatePending,
		},
		{
			name:               "pending near hold duration receives grace period",
			holdDuration:       25 * time.Minute,
			initialEvaluations: []time.Duration{0, 20 * time.Minute},
			restoreDuration:    25 * time.Minute,
			priorState:         StatePending,
			activeAt:           10 * time.Minute,
			nextState:          StatePending,
		},
		{
			name:               "firing outside outage tolerance restarts hold duration",
			holdDuration:       5 * time.Minute,
			initialEvaluations: []time.Duration{0, 4 * time.Minute, 6 * time.Minute, 8 * time.Minute},
			restoreDuration:    40 * time.Minute,
			priorState:         StateFiring,
			activeAt:           39 * time.Minute,
			nextState:          StatePending,
		},
		{
			name:               "zero hold duration keeps evaluated firing timestamp",
			initialEvaluations: []time.Duration{0, 2 * time.Minute},
			restoreDuration:    6 * time.Minute,
			priorState:         StateFiring,
			nextState:          StateFiring,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := teststorage.New(t)
			expr, err := testParser.ParseExpr(`vector(1)`)
			require.NoError(t, err)
			opts := &ManagerOptions{
				QueryFunc:       EngineQueryFunc(testEngine(t), st),
				AppendableV2:    st,
				Queryable:       st,
				Context:         context.Background(),
				Logger:          promslog.NewNopLogger(),
				NotifyFunc:      func(context.Context, string, ...*Alert) {},
				OutageTolerance: 30 * time.Minute,
				ForGracePeriod:  10 * time.Minute,
			}
			const alertName = "AlwaysActive"
			baseTime := time.Unix(1_700_000_000, 0).UTC()
			rule := NewAlertingRule(
				alertName, expr, test.holdDuration, 0,
				labels.EmptyLabels(), labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil,
			)
			group := NewGroup(GroupOptions{
				Name:     "default",
				Interval: time.Minute,
				Rules:    []Rule{rule},
				Opts:     opts,
			})
			for _, evaluation := range test.initialEvaluations {
				group.Eval(context.Background(), baseTime.Add(evaluation))
			}
			require.Equal(t, test.priorState, rule.State())
			if test.priorState == StateFiring && test.holdDuration > 0 {
				// The firing transition occurs at an evaluation, not at ActiveAt + for.
				require.Equal(t, baseTime.Add(test.holdDuration+time.Minute), rule.ActiveAlerts()[0].FiredAt)
			}

			restoredRule := NewAlertingRule(
				alertName, expr, test.holdDuration, 0,
				labels.EmptyLabels(), labels.EmptyLabels(), labels.EmptyLabels(), "", false, nil,
			)
			restoredGroup := NewGroup(GroupOptions{
				Name:          "default",
				Interval:      time.Minute,
				Rules:         []Rule{restoredRule},
				ShouldRestore: true,
				Opts:          opts,
			})
			restoreTime := baseTime.Add(test.restoreDuration)
			// Group.run evaluates twice before restoring state after a restart.
			restoredGroup.Eval(context.Background(), restoreTime.Add(-time.Minute))
			restoredGroup.Eval(context.Background(), restoreTime)
			restoredGroup.RestoreForState(restoreTime)
			require.True(t, restoredRule.Restored())
			require.Len(t, restoredRule.ActiveAlerts(), 1)
			require.Equal(t, baseTime.Add(test.activeAt), restoredRule.ActiveAlerts()[0].ActiveAt)

			// Eval sets FiredAt when the restored ActiveAt satisfies the hold duration.
			nextEvaluation := restoreTime.Add(time.Minute)
			restoredGroup.Eval(context.Background(), nextEvaluation)
			require.Equal(t, test.nextState, restoredRule.State())
			if test.nextState == StateFiring {
				expectedFiredAt := nextEvaluation
				if test.holdDuration == 0 {
					expectedFiredAt = restoreTime.Add(-time.Minute)
				}
				require.Equal(t, expectedFiredAt, restoredRule.ActiveAlerts()[0].FiredAt)
			} else {
				require.Zero(t, restoredRule.ActiveAlerts()[0].FiredAt)
				// Pending alerts must still wait for the entire remaining hold duration.
				firingTime := baseTime.Add(test.activeAt + test.holdDuration)
				restoredGroup.Eval(context.Background(), firingTime.Add(-time.Second))
				require.Equal(t, StatePending, restoredRule.State())
				restoredGroup.Eval(context.Background(), firingTime)
				require.Equal(t, StateFiring, restoredRule.State())
				require.Equal(t, firingTime, restoredRule.ActiveAlerts()[0].FiredAt)
			}
		})
	}
}

func TestForStateRestore(t *testing.T) {
	for _, queryOffset := range []time.Duration{0, time.Minute} {
		t.Run(fmt.Sprintf("queryOffset %s", queryOffset.String()), func(t *testing.T) {
			storage := promqltest.LoadedStorage(t, `
		load 5m
		http_requests{job="app-server", instance="0", group="canary", severity="overwrite-me"}	75  85 50 0 0 25 0 0 40 0 120
		http_requests{job="app-server", instance="1", group="canary", severity="overwrite-me"}	125 90 60 0 0 25 0 0 40 0 130
	`)

			expr, err := testParser.ParseExpr(`http_requests{group="canary", job="app-server"} < 100`)
			require.NoError(t, err)

			ng := testEngine(t)
			opts := &ManagerOptions{
				QueryFunc:       EngineQueryFunc(ng, storage),
				AppendableV2:    storage,
				Queryable:       storage,
				Context:         context.Background(),
				Logger:          promslog.NewNopLogger(),
				NotifyFunc:      func(context.Context, string, ...*Alert) {},
				OutageTolerance: 30 * time.Minute,
				ForGracePeriod:  10 * time.Minute,
			}

			alertForDuration := 25 * time.Minute
			// Initial run before prometheus goes down.
			rule := NewAlertingRule(
				"HTTPRequestRateLow",
				expr,
				alertForDuration,
				0,
				labels.FromStrings("severity", "critical"),
				labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil,
			)

			group := NewGroup(GroupOptions{
				Name:          "default",
				Interval:      time.Second,
				Rules:         []Rule{rule},
				ShouldRestore: true,
				Opts:          opts,
			})
			groups := make(map[string]*Group)
			groups["default;"] = group

			initialRuns := []time.Duration{0, 5 * time.Minute}

			baseTime := time.Unix(0, 0)
			for _, duration := range initialRuns {
				evalTime := baseTime.Add(duration)
				group.Eval(context.TODO(), evalTime)
			}

			// Prometheus goes down here. We create new rules and groups.
			type testInput struct {
				name            string
				restoreDuration time.Duration
				expectedAlerts  []*Alert

				num          int
				noRestore    bool
				gracePeriod  bool
				downDuration time.Duration
				before       func()
			}

			tests := []testInput{
				{
					name:            "normal restore (alerts were not firing)",
					restoreDuration: 15 * time.Minute,
					expectedAlerts:  rule.ActiveAlerts(),
					downDuration:    10 * time.Minute,
				},
				{
					name:            "outage tolerance",
					restoreDuration: 40 * time.Minute,
					noRestore:       true,
					num:             2,
				},
				{
					name:            "no active alerts",
					restoreDuration: 50 * time.Minute,
					expectedAlerts:  []*Alert{},
				},
				{
					name:            "test the grace period",
					restoreDuration: 25 * time.Minute,
					expectedAlerts:  []*Alert{},
					gracePeriod:     true,
					before: func() {
						for _, duration := range []time.Duration{10 * time.Minute, 15 * time.Minute, 20 * time.Minute} {
							evalTime := baseTime.Add(duration)
							group.Eval(context.TODO(), evalTime)
						}
					},
					num: 2,
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					if tt.before != nil {
						tt.before()
					}

					newRule := NewAlertingRule(
						"HTTPRequestRateLow",
						expr,
						alertForDuration,
						0,
						labels.FromStrings("severity", "critical"),
						labels.EmptyLabels(), labels.EmptyLabels(), "", false, nil,
					)
					newGroup := NewGroup(GroupOptions{
						Name:          "default",
						Interval:      time.Second,
						Rules:         []Rule{newRule},
						ShouldRestore: true,
						Opts:          opts,
						QueryOffset:   &queryOffset,
					})

					newGroups := make(map[string]*Group)
					newGroups["default;"] = newGroup

					restoreTime := baseTime.Add(tt.restoreDuration).Add(queryOffset)
					// First eval before restoration.
					newGroup.Eval(context.TODO(), restoreTime)
					// Restore happens here.
					newGroup.RestoreForState(restoreTime)

					got := newRule.ActiveAlerts()
					for _, aa := range got {
						require.Empty(t, aa.Labels.Get(model.MetricNameLabel), "%s label set on active alert: %s", model.MetricNameLabel, aa.Labels)
					}
					sort.Slice(got, func(i, j int) bool {
						return labels.Compare(got[i].Labels, got[j].Labels) < 0
					})

					// In all cases, we expect the restoration process to have completed.
					require.Truef(t, newRule.Restored(), "expected the rule restoration process to have completed")

					// Checking if we have restored it correctly.
					switch {
					case tt.noRestore:
						require.Len(t, got, tt.num)
						for _, e := range got {
							require.Equal(t, e.ActiveAt, restoreTime)
						}
					case tt.gracePeriod:

						require.Len(t, got, tt.num)
						for _, e := range got {
							require.Equal(t, opts.ForGracePeriod, e.ActiveAt.Add(alertForDuration).Sub(restoreTime))
						}
					default:
						exp := tt.expectedAlerts
						require.Len(t, got, len(exp))
						sortAlerts(exp)
						sortAlerts(got)
						for i, e := range exp {
							require.Equal(t, e.Labels, got[i].Labels)

							// Difference in time should be within 1e6 ns, i.e. 1ms
							// (due to conversion between ns & ms, float64 & int64).
							activeAtDiff := queryOffset.Seconds() + float64(e.ActiveAt.Unix()+int64(tt.downDuration/time.Second)-got[i].ActiveAt.Unix())
							require.Equal(t, 0.0, math.Abs(activeAtDiff), "'for' state restored time is wrong")
						}
					}
				})
			}
		})
	}
}

func TestStaleness(t *testing.T) {
	for _, queryOffset := range []time.Duration{0, time.Minute} {
		st := teststorage.New(t)

		engineOpts := promql.EngineOpts{
			Logger:     nil,
			Reg:        nil,
			MaxSamples: 10,
			Timeout:    10 * time.Second,
		}
		engine := promqltest.NewTestEngineWithOpts(t, engineOpts)
		opts := &ManagerOptions{
			QueryFunc:    EngineQueryFunc(engine, st),
			AppendableV2: st,
			Queryable:    st,
			Context:      context.Background(),
			Logger:       promslog.NewNopLogger(),
		}

		expr, err := testParser.ParseExpr("a + 1")
		require.NoError(t, err)
		rule := NewRecordingRule("a_plus_one", expr, labels.Labels{})
		group := NewGroup(GroupOptions{
			Name:          "default",
			Interval:      time.Second,
			Rules:         []Rule{rule},
			ShouldRestore: true,
			Opts:          opts,
			QueryOffset:   &queryOffset,
		})

		// A time series that has two samples and then goes stale.
		app := st.AppenderV2(context.Background())
		_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 0, 1, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 1000, 2, nil, nil, storage.AOptions{})
		require.NoError(t, err)
		_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 2000, math.Float64frombits(value.StaleNaN), nil, nil, storage.AOptions{})
		require.NoError(t, err)

		err = app.Commit()
		require.NoError(t, err)

		ctx := context.Background()

		// Execute 3 times, 1 second apart.
		group.Eval(ctx, time.Unix(0, 0).Add(queryOffset))
		group.Eval(ctx, time.Unix(1, 0).Add(queryOffset))
		group.Eval(ctx, time.Unix(2, 0).Add(queryOffset))

		querier, err := st.Querier(0, 2000)
		require.NoError(t, err)
		defer querier.Close()

		matcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "a_plus_one")
		require.NoError(t, err)

		set := querier.Select(ctx, false, nil, matcher)
		samples, err := readSeriesSet(set)
		require.NoError(t, err)

		metric := labels.FromStrings(model.MetricNameLabel, "a_plus_one").String()
		metricSample, ok := samples[metric]

		require.True(t, ok, "Series %s not returned.", metric)
		require.True(t, value.IsStaleNaN(metricSample[2].F), "Appended second sample not as expected. Wanted: stale NaN Got: %x", math.Float64bits(metricSample[2].F))
		metricSample[2].F = 42 // require.Equal cannot handle NaN.

		want := map[string][]promql.FPoint{
			metric: {{T: 0, F: 2}, {T: 1000, F: 3}, {T: 2000, F: 42}},
		}

		require.Equal(t, want, samples)
	}
}

// Convert a SeriesSet into a form usable with require.Equal.
func readSeriesSet(ss storage.SeriesSet) (map[string][]promql.FPoint, error) {
	result := map[string][]promql.FPoint{}
	var it chunkenc.Iterator

	for ss.Next() {
		series := ss.At()

		points := []promql.FPoint{}
		it := series.Iterator(it)
		for it.Next() == chunkenc.ValFloat {
			t, v := it.At()
			points = append(points, promql.FPoint{T: t, F: v})
		}

		name := series.Labels().String()
		result[name] = points
	}
	return result, ss.Err()
}

func TestGroup_QueryOffset(t *testing.T) {
	config := `
groups:
  - name: group1
    query_offset: 2m
  - name: group2
    query_offset: 0s
  - name: group3
`

	dir := t.TempDir()
	fname := path.Join(dir, "rules.yaml")
	err := os.WriteFile(fname, []byte(config), fs.ModePerm)
	require.NoError(t, err)

	m := NewManager(&ManagerOptions{
		Logger: promslog.NewNopLogger(),
		DefaultRuleQueryOffset: func() time.Duration {
			return time.Minute
		},
	})
	m.start()
	err = m.Update(time.Second, []string{fname}, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)

	rgs := m.RuleGroups()
	sort.Slice(rgs, func(i, j int) bool {
		return rgs[i].Name() < rgs[j].Name()
	})

	// From config.
	require.Equal(t, 2*time.Minute, rgs[0].QueryOffset())
	// Setting 0 in config is detected.
	require.Equal(t, time.Duration(0), rgs[1].QueryOffset())
	// Default when nothing is set.
	require.Equal(t, time.Minute, rgs[2].QueryOffset())

	m.Stop()
}

func TestCopyState(t *testing.T) {
	oldGroup := &Group{
		rules: []Rule{
			NewAlertingRule("alert", nil, 0, 0, labels.EmptyLabels(), labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil),
			NewRecordingRule("rule1", nil, labels.EmptyLabels()),
			NewRecordingRule("rule2", nil, labels.EmptyLabels()),
			NewRecordingRule("rule3", nil, labels.FromStrings("l1", "v1")),
			NewRecordingRule("rule3", nil, labels.FromStrings("l1", "v2")),
			NewRecordingRule("rule3", nil, labels.FromStrings("l1", "v3")),
			NewAlertingRule("alert2", nil, 0, 0, labels.FromStrings("l2", "v1"), labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil),
			NewRecordingRule("rule3", nil, labels.FromStrings("l1", "v2")),
		},
		seriesInPreviousEval: []map[string]trackedSeries{
			{},
			{},
			{},
			{"r3a": {labels: labels.FromStrings("l1", "v1")}},
			{"r3b": {labels: labels.FromStrings("l1", "v2")}},
			{"r3c": {labels: labels.FromStrings("l1", "v3")}},
			{"a2": {labels: labels.FromStrings("l2", "v1")}},
			{"r3d": {labels: labels.FromStrings("l1", "v4")}},
		},
		evaluationTime: time.Second,
	}
	oldGroup.rules[0].(*AlertingRule).active[42] = nil
	newGroup := &Group{
		rules: []Rule{
			NewRecordingRule("rule3", nil, labels.FromStrings("l1", "v0")),
			NewRecordingRule("rule3", nil, labels.FromStrings("l1", "v1")),
			NewRecordingRule("rule3", nil, labels.FromStrings("l1", "v2")),
			NewAlertingRule("alert", nil, 0, 0, labels.EmptyLabels(), labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil),
			NewRecordingRule("rule1", nil, labels.EmptyLabels()),
			NewAlertingRule("alert2", nil, 0, 0, labels.FromStrings("l2", "v0"), labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil),
			NewAlertingRule("alert2", nil, 0, 0, labels.FromStrings("l2", "v1"), labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil),
			NewRecordingRule("rule4", nil, labels.EmptyLabels()),
		},
		seriesInPreviousEval: make([]map[string]trackedSeries, 8),
	}
	newGroup.CopyState(oldGroup)

	want := []map[string]trackedSeries{
		nil,
		{"r3a": {labels: labels.FromStrings("l1", "v1")}},
		{"r3b": {labels: labels.FromStrings("l1", "v2")}},
		{},
		{},
		nil,
		{"a2": {labels: labels.FromStrings("l2", "v1")}},
		nil,
	}
	require.Equal(t, want, newGroup.seriesInPreviousEval)
	require.Equal(t, oldGroup.rules[0], newGroup.rules[3])
	require.Equal(t, oldGroup.evaluationTime, newGroup.evaluationTime)
	require.Equal(t, oldGroup.lastEvaluation, newGroup.lastEvaluation)
	require.Equal(t, []trackedSeries{{labels: labels.FromStrings("l1", "v3")}, {labels: labels.FromStrings("l1", "v4")}}, newGroup.staleSeries)
}

func TestDeletedRuleMarkedStale(t *testing.T) {
	st := teststorage.New(t)
	app := teststorage.NewAppendable().Then(st)
	staleMeta := metadata.Metadata{Type: model.MetricTypeGauge, Unit: "seconds"}

	oldGroup := &Group{
		rules: []Rule{
			NewRecordingRule("rule1", nil, labels.FromStrings("l1", "v1")),
		},
		seriesInPreviousEval: []map[string]trackedSeries{
			{"r1": {labels: labels.FromStrings("l1", "v1"), metadata: unique.Make(staleMeta)}},
		},
	}
	newGroup := &Group{
		rules:                []Rule{},
		seriesInPreviousEval: []map[string]trackedSeries{},
		opts: &ManagerOptions{
			AppendableV2:              app,
			RuleConcurrencyController: sequentialRuleEvalController{},
		},
		metrics: NewGroupMetrics(nil),
	}
	newGroup.CopyState(oldGroup)
	require.Equal(t, []trackedSeries{{labels: labels.FromStrings("l1", "v1"), metadata: unique.Make(staleMeta)}}, newGroup.staleSeries)

	newGroup.Eval(context.Background(), time.Unix(0, 0))
	teststorage.RequireEqual(t, []teststorage.Sample{{
		L: labels.FromStrings("l1", "v1"),
		M: staleMeta,
		V: math.Float64frombits(value.StaleNaN),
	}}, app.ResultSamples())

	querier, err := st.Querier(0, 2000)
	require.NoError(t, err)
	defer querier.Close()

	matcher, err := labels.NewMatcher(labels.MatchEqual, "l1", "v1")
	require.NoError(t, err)

	set := querier.Select(context.Background(), false, nil, matcher)
	samples, err := readSeriesSet(set)
	require.NoError(t, err)

	metric := labels.FromStrings("l1", "v1").String()
	metricSample, ok := samples[metric]

	require.True(t, ok, "Series %s not returned.", metric)
	require.True(t, value.IsStaleNaN(metricSample[0].F), "Appended sample not as expected. Wanted: stale NaN Got: %x", math.Float64bits(metricSample[0].F))
}

func TestUpdate(t *testing.T) {
	files := []string{"fixtures/rules.yaml"}
	expected := map[string]trackedSeries{
		"test": {labels: labels.FromStrings("name", "value")},
	}
	st := teststorage.New(t)

	opts := promql.EngineOpts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 10,
		Timeout:    10 * time.Second,
	}
	engine := promqltest.NewTestEngineWithOpts(t, opts)
	ruleManager := NewManager(&ManagerOptions{
		AppendableV2: st,
		Queryable:    st,
		QueryFunc:    EngineQueryFunc(engine, st),
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
	})
	ruleManager.start()
	defer ruleManager.Stop()

	err := ruleManager.Update(10*time.Second, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	require.NotEmpty(t, ruleManager.groups, "expected non-empty rule groups")
	ogs := map[string]*Group{}
	for h, g := range ruleManager.groups {
		g.seriesInPreviousEval = []map[string]trackedSeries{
			expected,
		}
		ogs[h] = g
	}

	err = ruleManager.Update(10*time.Second, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	for h, g := range ruleManager.groups {
		for _, actual := range g.seriesInPreviousEval {
			require.Equal(t, expected, actual)
		}
		// Groups are the same because of no updates.
		require.Equal(t, ogs[h], g)
	}

	// Groups will be recreated if updated.
	rgs, errs := rulefmt.ParseFile("fixtures/rules.yaml", false, model.UTF8Validation, testParser, promslog.NewNopLogger())
	require.Empty(t, errs, "file parsing failures")

	tmpFile, err := os.CreateTemp("", "rules.test.*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	err = ruleManager.Update(10*time.Second, []string{tmpFile.Name()}, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)

	maps.Copy(ogs, ruleManager.groups)

	// Update interval and reload.
	for i, g := range rgs.Groups {
		if g.Interval != 0 {
			rgs.Groups[i].Interval = g.Interval * 2
		} else {
			rgs.Groups[i].Interval = model.Duration(10)
		}
	}
	reloadAndValidate(rgs, t, tmpFile, ruleManager, ogs)

	// Update limit and reload.
	for i := range rgs.Groups {
		rgs.Groups[i].Limit = 1
	}
	reloadAndValidate(rgs, t, tmpFile, ruleManager, ogs)

	// Change group rules and reload.
	for i, g := range rgs.Groups {
		for j, r := range g.Rules {
			rgs.Groups[i].Rules[j].Expr = fmt.Sprintf("%s * 0", r.Expr)
		}
	}
	reloadAndValidate(rgs, t, tmpFile, ruleManager, ogs)
}

// ruleGroupsTest for running tests over rules.
type ruleGroupsTest struct {
	Groups []ruleGroupTest `yaml:"groups"`
}

// ruleGroupTest forms a testing struct for running tests over rules.
type ruleGroupTest struct {
	Name     string            `yaml:"name"`
	Interval model.Duration    `yaml:"interval,omitempty"`
	Limit    int               `yaml:"limit,omitempty"`
	Rules    []rulefmt.Rule    `yaml:"rules"`
	Labels   map[string]string `yaml:"labels,omitempty"`
}

func formatRules(r *rulefmt.RuleGroups) ruleGroupsTest {
	grps := r.Groups
	tmp := []ruleGroupTest{}
	for _, g := range grps {
		rtmp := []rulefmt.Rule{}
		for _, r := range g.Rules {
			rtmp = append(rtmp, rulefmt.Rule{
				Record:      r.Record,
				Alert:       r.Alert,
				Expr:        r.Expr,
				For:         r.For,
				Labels:      r.Labels,
				Annotations: r.Annotations,
			})
		}
		tmp = append(tmp, ruleGroupTest{
			Name:     g.Name,
			Interval: g.Interval,
			Limit:    g.Limit,
			Rules:    rtmp,
			Labels:   g.Labels,
		})
	}
	return ruleGroupsTest{
		Groups: tmp,
	}
}

func reloadAndValidate(rgs *rulefmt.RuleGroups, t *testing.T, tmpFile *os.File, ruleManager *Manager, ogs map[string]*Group) {
	bs, err := yaml.Marshal(formatRules(rgs))
	require.NoError(t, err)
	tmpFile.Seek(0, 0)
	_, err = tmpFile.Write(bs)
	require.NoError(t, err)
	err = ruleManager.Update(10*time.Second, []string{tmpFile.Name()}, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	for h, g := range ruleManager.groups {
		if ogs[h] == g {
			t.Fail()
		}
		ogs[h] = g
	}
}

func TestNotify(t *testing.T) {
	st := teststorage.New(t)

	engineOpts := promql.EngineOpts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 10,
		Timeout:    10 * time.Second,
	}
	engine := promqltest.NewTestEngineWithOpts(t, engineOpts)
	var lastNotified []*Alert
	notifyFunc := func(_ context.Context, _ string, alerts ...*Alert) {
		lastNotified = alerts
	}
	opts := &ManagerOptions{
		QueryFunc:    EngineQueryFunc(engine, st),
		AppendableV2: st,
		Queryable:    st,
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
		NotifyFunc:   notifyFunc,
		ResendDelay:  2 * time.Second,
	}

	expr, err := testParser.ParseExpr("a > 1")
	require.NoError(t, err)
	rule := NewAlertingRule("aTooHigh", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())
	group := NewGroup(GroupOptions{
		Name:          "alert",
		Interval:      time.Second,
		Rules:         []Rule{rule},
		ShouldRestore: true,
		Opts:          opts,
	})

	app := st.AppenderV2(context.Background())
	_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 1000, 2, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 2000, 3, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 5000, 3, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 6000, 0, nil, nil, storage.AOptions{})
	require.NoError(t, err)

	err = app.Commit()
	require.NoError(t, err)

	ctx := context.Background()

	// Alert sent right away
	group.Eval(ctx, time.Unix(1, 0))
	require.Len(t, lastNotified, 1)
	require.NotZero(t, lastNotified[0].ValidUntil, "ValidUntil should not be zero")

	// Alert is not sent 1s later
	group.Eval(ctx, time.Unix(2, 0))
	require.Empty(t, lastNotified)

	// Alert is resent at t=5s
	group.Eval(ctx, time.Unix(5, 0))
	require.Len(t, lastNotified, 1)

	// Resolution alert sent right away
	group.Eval(ctx, time.Unix(6, 0))
	require.Len(t, lastNotified, 1)
}

func TestMetricsUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := []string{"fixtures/rules.yaml", "fixtures/rules2.yaml"}
		metricNames := []string{
			"prometheus_rule_evaluations_total",
			"prometheus_rule_evaluation_failures_total",
			"prometheus_rule_group_interval_seconds",
			"prometheus_rule_group_iterations_missed_total",
			"prometheus_rule_group_iterations_total",
			"prometheus_rule_group_last_duration_seconds",
			"prometheus_rule_group_last_rule_duration_sum_seconds",
			"prometheus_rule_group_last_evaluation_samples",
			"prometheus_rule_group_last_evaluation_timestamp_seconds",
			"prometheus_rule_group_last_restore_duration_seconds",
			"prometheus_rule_group_rules",
		}

		storage := teststorage.New(t)

		registry := prometheus.NewRegistry()
		opts := promql.EngineOpts{
			Logger:     nil,
			Reg:        nil,
			MaxSamples: 10,
			Timeout:    10 * time.Second,
		}
		engine := promqltest.NewTestEngineWithOpts(t, opts)
		ruleManager := NewManager(&ManagerOptions{
			AppendableV2: storage,
			Queryable:    storage,
			QueryFunc:    EngineQueryFunc(engine, storage),
			Context:      context.Background(),
			Logger:       promslog.NewNopLogger(),
			Registerer:   registry,

			// Every group restores its `for` state, so every group has a restore duration series.
			RestoreNewRuleGroups: true,
		})
		ruleManager.start()
		defer ruleManager.Stop()

		countMetrics := func() int {
			ms, err := registry.Gather()
			require.NoError(t, err)
			var metrics int
			for _, m := range ms {
				s := m.GetName()
				if slices.Contains(metricNames, s) {
					metrics += len(m.Metric)
				}
			}
			return metrics
		}

		cases := []struct {
			files []string
			// A case with unload calls UnloadGroups with these keys in place of Update.
			unload   []string
			unloaded int
			metrics  int
		}{
			{
				files:   files,
				metrics: 22,
			},
			{
				files:   files[:1],
				metrics: 11,
			},
			{
				files:   files[:0],
				metrics: 0,
			},
			{
				files:   files[1:],
				metrics: 11,
			},
			{
				files:   files,
				metrics: 22,
			},
			{
				// Unloading one group should delete only its metrics. UnloadGroups should ignore a
				// duplicate key and an unknown key.
				unload:   []string{GroupKey("fixtures/rules.yaml", "test"), GroupKey("fixtures/rules.yaml", "test"), "unknown"},
				unloaded: 1,
				metrics:  11,
			},
			{
				unload:   []string{GroupKey("fixtures/rules2.yaml", "test_2")},
				unloaded: 1,
				metrics:  0,
			},
			{
				files:   files,
				metrics: 22,
			},
			{
				unload:   []string{GroupKey("fixtures/rules.yaml", "test"), GroupKey("fixtures/rules2.yaml", "test_2")},
				unloaded: 2,
				metrics:  0,
			},
		}

		for i, c := range cases {
			if c.unload != nil {
				require.Equal(t, c.unloaded, ruleManager.UnloadGroups(c.unload...), "test %d: invalid count of unloaded groups", i)
			} else {
				err := ruleManager.Update(time.Second, c.files, labels.EmptyLabels(), "", nil)
				require.NoError(t, err)
			}
			time.Sleep(2 * time.Second)
			require.Equal(t, c.metrics, countMetrics(), "test %d: invalid count of metrics", i)
		}
	})
}

func TestGroupStalenessOnRemoval(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}

	synctest.Test(t, func(t *testing.T) {
		files := []string{"fixtures/rules2.yaml"}
		sameFiles := []string{"fixtures/rules2_copy.yaml"}

		storage := teststorage.New(t)

		opts := promql.EngineOpts{
			Logger:     nil,
			Reg:        nil,
			MaxSamples: 10,
			Timeout:    10 * time.Second,
		}
		engine := promqltest.NewTestEngineWithOpts(t, opts)
		ruleManager := NewManager(&ManagerOptions{
			AppendableV2: storage,
			Queryable:    storage,
			QueryFunc:    EngineQueryFunc(engine, storage),
			Context:      context.Background(),
			Logger:       promslog.NewNopLogger(),
		})
		var stopped bool
		ruleManager.start()
		defer func() {
			if !stopped {
				ruleManager.Stop()
			}
		}()

		cases := []struct {
			files []string
			// A case with unload calls UnloadGroups with these keys in place of Update.
			unload   []string
			staleNaN int
		}{
			{
				files:    files,
				staleNaN: 0,
			},
			{
				// When we remove the files, it should produce a staleness marker.
				files:    files[:0],
				staleNaN: 1,
			},
			{
				// Rules that produce the same metrics but in a different file
				// should not produce staleness marker.
				files:    sameFiles,
				staleNaN: 0,
			},
			{
				// Staleness marker should be present as we don't have any rules
				// loaded anymore.
				files:    files[:0],
				staleNaN: 1,
			},
			{
				// Load the groups again. The next case unloads them.
				files:    files,
				staleNaN: 0,
			},
			{
				// Unloading the groups stands for a hand-off to another evaluator. So it should not
				// produce staleness markers.
				unload:   []string{GroupKey("fixtures/rules2.yaml", "test_2")},
				staleNaN: 0,
			},
			{
				// The groups are unloaded already. So removing the files should not produce
				// staleness markers.
				files:    files[:0],
				staleNaN: 0,
			},
			{
				// Loading the same groups again stands for a move back to this evaluator.
				files:    files,
				staleNaN: 0,
			},
			{
				// The groups that are loaded again should produce a staleness marker on removal.
				files:    files[:0],
				staleNaN: 1,
			},
			{
				// Add rules back so we have rules loaded when we stop the manager
				// and check for the absence of staleness markers.
				files:    sameFiles,
				staleNaN: 0,
			},
		}

		var totalStaleNaN int
		for i, c := range cases {
			if c.unload != nil {
				require.Equal(t, len(c.unload), ruleManager.UnloadGroups(c.unload...), "test %d: invalid count of unloaded groups", i)
			} else {
				err := ruleManager.Update(time.Second, c.files, labels.EmptyLabels(), "", nil)
				require.NoError(t, err)
			}
			time.Sleep(3 * time.Second)
			totalStaleNaN += c.staleNaN
			require.Equal(t, totalStaleNaN, countStaleNaN(t, storage), "test %d/%q: invalid count of staleness markers", i, c.files)
		}
		ruleManager.Stop()
		stopped = true
		require.Equal(t, totalStaleNaN, countStaleNaN(t, storage), "invalid count of staleness markers after stopping the engine")

		// Unloading groups from a stopped manager should do nothing.
		require.Zero(t, ruleManager.UnloadGroups(GroupKey("fixtures/rules2_copy.yaml", "test_2 copy")))
		require.Len(t, ruleManager.RuleGroups(), 1)
	})
}

func TestUnloadGroupsWaitsForGroupStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		evaluating := make(chan struct{}, 10)
		release := make(chan struct{})
		storage := teststorage.New(t)
		registry := prometheus.NewRegistry()
		ruleManager := NewManager(&ManagerOptions{
			AppendableV2: storage,
			Queryable:    storage,
			QueryFunc: func(context.Context, string, time.Time) (promql.Vector, error) {
				evaluating <- struct{}{}
				<-release
				return promql.Vector{}, nil
			},
			Context:    context.Background(),
			Logger:     promslog.NewNopLogger(),
			Registerer: registry,
		})
		ruleManager.start()
		defer ruleManager.Stop()

		require.NoError(t, ruleManager.Update(time.Second, []string{"fixtures/rules.yaml"}, labels.EmptyLabels(), "", nil))
		<-evaluating

		unloaded := make(chan int, 1)
		go func() {
			unloaded <- ruleManager.UnloadGroups(GroupKey("fixtures/rules.yaml", "test"))
		}()
		// The group waits in a query. So UnloadGroups should not return yet.
		synctest.Wait()
		if len(unloaded) != 0 {
			t.Error("UnloadGroups returned before the group stopped")
		}

		close(release)
		require.Equal(t, 1, <-unloaded)

		// The group finished an evaluation while UnloadGroups waited. Its metrics should still be gone.
		mfs, err := registry.Gather()
		require.NoError(t, err)
		for _, mf := range mfs {
			for _, m := range mf.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "rule_group" {
						t.Errorf("metric %s has a series for the unloaded group %s", mf.GetName(), l.GetValue())
					}
				}
			}
		}
	})
}

func TestMetricsStalenessOnManagerShutdown(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}

	files := []string{"fixtures/rules2.yaml"}

	storage := teststorage.New(t)

	opts := promql.EngineOpts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 10,
		Timeout:    10 * time.Second,
	}
	engine := promqltest.NewTestEngineWithOpts(t, opts)
	ruleManager := NewManager(&ManagerOptions{
		AppendableV2: storage,
		Queryable:    storage,
		QueryFunc:    EngineQueryFunc(engine, storage),
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
	})
	var stopped bool
	ruleManager.start()
	defer func() {
		if !stopped {
			ruleManager.Stop()
		}
	}()

	err := ruleManager.Update(2*time.Second, files, labels.EmptyLabels(), "", nil)
	time.Sleep(4 * time.Second)
	require.NoError(t, err)
	start := time.Now()
	err = ruleManager.Update(3*time.Second, files[:0], labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	ruleManager.Stop()
	stopped = true
	require.Less(t, time.Since(start), 1*time.Second, "rule manager does not stop early")
	time.Sleep(5 * time.Second)
	require.Equal(t, 0, countStaleNaN(t, storage), "invalid count of staleness markers after stopping the engine")
}

func TestUnloadGroupsDropsPendingStaleMarkers(t *testing.T) {
	// An Update that removes a rule from a group leaves the staleness markers of the rule pending
	// until the next full evaluation of the group. UnloadGroups drops them.
	for _, unload := range []bool{false, true} {
		t.Run(fmt.Sprintf("unload=%t", unload), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "rules.yaml")
				writeRules := func(rules string) {
					require.NoError(t, os.WriteFile(file, []byte("groups:\n  - name: test\n    rules:\n"+rules), 0o644))
				}
				const keep = "      - record: test\n        expr: vector(1)\n"
				writeRules(keep + "      - record: test_2\n        expr: vector(2)\n")

				storage := teststorage.New(t)
				engine := promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{MaxSamples: 10, Timeout: 10 * time.Second})
				ruleManager := NewManager(&ManagerOptions{
					AppendableV2: storage,
					Queryable:    storage,
					QueryFunc:    EngineQueryFunc(engine, storage),
					Context:      context.Background(),
					Logger:       promslog.NewNopLogger(),
				})
				ruleManager.start()
				defer ruleManager.Stop()

				require.NoError(t, ruleManager.Update(time.Second, []string{file}, labels.EmptyLabels(), "", nil))
				time.Sleep(3 * time.Second)

				writeRules(keep)
				require.NoError(t, ruleManager.Update(time.Second, []string{file}, labels.EmptyLabels(), "", nil))
				if unload {
					// The group has not evaluated since the Update, so the markers are still pending.
					require.Equal(t, 1, ruleManager.UnloadGroups(GroupKey(file, "test")))
				}
				time.Sleep(3 * time.Second)

				want := 1
				if unload {
					want = 0
				}
				require.Equal(t, want, countStaleNaN(t, storage), "invalid count of staleness markers for the removed rule")
			})
		})
	}
}

func TestUnloadGroupsHandBackForState(t *testing.T) {
	// UnloadGroups stands for a hand-off to another rule evaluator, and a later Update for the move
	// back. The group that the Update loads starts without the state of the unloaded group. With
	// RestoreNewRuleGroups, it restores the `for` state of its alerts from the ALERTS_FOR_STATE
	// series. That series has no staleness marker, because UnloadGroups writes none.
	for _, restore := range []bool{false, true} {
		t.Run(fmt.Sprintf("restore=%t", restore), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "rules.yaml")
				require.NoError(t, os.WriteFile(file, []byte("groups:\n  - name: test\n    rules:\n      - alert: test\n        expr: vector(1)\n        for: 2s\n"), 0o644))

				storage := teststorage.New(t)
				engine := promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{MaxSamples: 10, Timeout: 10 * time.Second})
				ruleManager := NewManager(&ManagerOptions{
					AppendableV2:         storage,
					Queryable:            storage,
					QueryFunc:            EngineQueryFunc(engine, storage),
					NotifyFunc:           func(context.Context, string, ...*Alert) {},
					Context:              context.Background(),
					Logger:               promslog.NewNopLogger(),
					OutageTolerance:      time.Hour,
					RestoreNewRuleGroups: restore,
				})
				ruleManager.start()
				defer ruleManager.Stop()

				activeAt := func() time.Time {
					groups := ruleManager.RuleGroups()
					require.Len(t, groups, 1)
					alerts := groups[0].AlertingRules()[0].ActiveAlerts()
					require.Len(t, alerts, 1)
					return alerts[0].ActiveAt
				}

				require.NoError(t, ruleManager.Update(time.Second, []string{file}, labels.EmptyLabels(), "", nil))
				time.Sleep(5 * time.Second)
				unloadedActiveAt := activeAt()

				require.Equal(t, 1, ruleManager.UnloadGroups(GroupKey(file, "test")))
				time.Sleep(5 * time.Second)
				loadedAt := time.Now()
				require.NoError(t, ruleManager.Update(time.Second, []string{file}, labels.EmptyLabels(), "", nil))
				time.Sleep(5 * time.Second)

				if restore {
					// ALERTS_FOR_STATE has a precision of one second.
					require.Equal(t, unloadedActiveAt.Unix(), activeAt().Unix(), "the alert should keep its active time")
				} else {
					require.False(t, activeAt().Before(loadedAt), "the alert should start again")
				}
			})
		})
	}
}

func countStaleNaN(t *testing.T, st storage.Storage) int {
	var c int
	querier, err := st.Querier(0, time.Now().Unix()*1000)
	require.NoError(t, err)
	defer querier.Close()

	matcher, err := labels.NewMatcher(labels.MatchEqual, model.MetricNameLabel, "test_2")
	require.NoError(t, err)

	set := querier.Select(context.Background(), false, nil, matcher)
	samples, err := readSeriesSet(set)
	require.NoError(t, err)

	metric := labels.FromStrings(model.MetricNameLabel, "test_2").String()
	metricSample, ok := samples[metric]

	require.True(t, ok, "Series %s not returned.", metric)
	for _, s := range metricSample {
		if value.IsStaleNaN(s.F) {
			c++
		}
	}
	return c
}

func TestRuleMovedBetweenGroups(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}

	storage := teststorage.New(t, func(opt *tsdb.Options) {
		opt.OutOfOrderTimeWindow = 600000
	})

	opts := promql.EngineOpts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 10,
		Timeout:    10 * time.Second,
	}
	engine := promql.NewEngine(opts)
	ruleManager := NewManager(&ManagerOptions{
		AppendableV2: storage,
		Queryable:    storage,
		QueryFunc:    EngineQueryFunc(engine, storage),
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
	})
	var stopped bool
	ruleManager.start()
	defer func() {
		if !stopped {
			ruleManager.Stop()
		}
	}()

	rule2 := "fixtures/rules2.yaml"
	rule1 := "fixtures/rules1.yaml"

	// Load initial configuration of rules2
	require.NoError(t, ruleManager.Update(1*time.Second, []string{rule2}, labels.EmptyLabels(), "", nil))

	// Wait for rule to be evaluated
	time.Sleep(3 * time.Second)

	// Reload configuration  of rules1
	require.NoError(t, ruleManager.Update(1*time.Second, []string{rule1}, labels.EmptyLabels(), "", nil))

	// Wait for rule to be evaluated in new location and potential staleness marker
	time.Sleep(3 * time.Second)

	require.Equal(t, 0, countStaleNaN(t, storage)) // Not expecting any stale markers.
}

func TestGroupHasAlertingRules(t *testing.T) {
	tests := []struct {
		group *Group
		want  bool
	}{
		{
			group: &Group{
				name: "HasAlertingRule",
				rules: []Rule{
					NewAlertingRule("alert", nil, 0, 0, labels.EmptyLabels(), labels.EmptyLabels(), labels.EmptyLabels(), "", true, nil),
					NewRecordingRule("record", nil, labels.EmptyLabels()),
				},
			},
			want: true,
		},
		{
			group: &Group{
				name:  "HasNoRule",
				rules: []Rule{},
			},
			want: false,
		},
		{
			group: &Group{
				name: "HasOnlyRecordingRule",
				rules: []Rule{
					NewRecordingRule("record", nil, labels.EmptyLabels()),
				},
			},
			want: false,
		},
	}

	for i, test := range tests {
		got := test.group.HasAlertingRules()
		require.Equal(t, test.want, got, "test case %d failed, expected:%t got:%t", i, test.want, got)
	}
}

func TestRuleHealthUpdates(t *testing.T) {
	st := teststorage.New(t)

	engineOpts := promql.EngineOpts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 10,
		Timeout:    10 * time.Second,
	}
	engine := promqltest.NewTestEngineWithOpts(t, engineOpts)
	opts := &ManagerOptions{
		QueryFunc:    EngineQueryFunc(engine, st),
		AppendableV2: st,
		Queryable:    st,
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
	}

	expr, err := testParser.ParseExpr("a + 1")
	require.NoError(t, err)
	rule := NewRecordingRule("a_plus_one", expr, labels.Labels{})
	group := NewGroup(GroupOptions{
		Name:          "default",
		Interval:      time.Second,
		Rules:         []Rule{rule},
		ShouldRestore: true,
		Opts:          opts,
	})

	// A time series that has two samples.
	app := st.AppenderV2(context.Background())
	_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 0, 1, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	_, err = app.Append(0, labels.FromStrings(model.MetricNameLabel, "a"), 0, 1000, 2, nil, nil, storage.AOptions{})
	require.NoError(t, err)
	err = app.Commit()
	require.NoError(t, err)

	ctx := context.Background()

	rules := group.Rules()[0]
	require.NoError(t, rules.LastError())
	require.Equal(t, HealthUnknown, rules.Health())

	// Execute 2 times, it should be all green.
	group.Eval(ctx, time.Unix(0, 0))
	group.Eval(ctx, time.Unix(1, 0))

	rules = group.Rules()[0]
	require.NoError(t, rules.LastError())
	require.Equal(t, HealthGood, rules.Health())

	// Now execute the rule in the past again, this should cause append failures.
	group.Eval(ctx, time.Unix(0, 0))
	rules = group.Rules()[0]
	require.EqualError(t, rules.LastError(), storage.ErrOutOfOrderSample.Error())
	require.Equal(t, HealthBad, rules.Health())
}

func TestRuleGroupEvalIterationFunc(t *testing.T) {
	t.Parallel()
	storage := promqltest.LoadedStorage(t, `
		load 5m
		http_requests{instance="0"}	75  85 50 0 0 25 0 0 40 0 120
	`)

	expr, err := testParser.ParseExpr(`http_requests{group="canary", job="app-server"} < 100`)
	require.NoError(t, err)

	testValue := 1

	evalIterationFunc := func(ctx context.Context, g *Group, evalTimestamp time.Time) {
		testValue = 2
		DefaultEvalIterationFunc(ctx, g, evalTimestamp)
		testValue = 3
	}

	skipEvalIterationFunc := func(context.Context, *Group, time.Time) {
		testValue = 4
	}

	type testInput struct {
		evalIterationFunc       GroupEvalIterationFunc
		expectedValue           int
		lastEvalTimestampIsZero bool
	}

	tests := []testInput{
		// testValue should still have value of 1 since the default iteration function will be called.
		{
			evalIterationFunc:       nil,
			expectedValue:           1,
			lastEvalTimestampIsZero: false,
		},
		// testValue should be incremented to 3 since evalIterationFunc is called.
		{
			evalIterationFunc:       evalIterationFunc,
			expectedValue:           3,
			lastEvalTimestampIsZero: false,
		},
		// testValue should be incremented to 4 since skipEvalIterationFunc is called.
		{
			evalIterationFunc:       skipEvalIterationFunc,
			expectedValue:           4,
			lastEvalTimestampIsZero: true,
		},
	}

	ng := testEngine(t)
	testFunc := func(tst testInput) {
		opts := &ManagerOptions{
			QueryFunc:       EngineQueryFunc(ng, storage),
			AppendableV2:    storage,
			Queryable:       storage,
			Context:         context.Background(),
			Logger:          promslog.NewNopLogger(),
			NotifyFunc:      func(context.Context, string, ...*Alert) {},
			OutageTolerance: 30 * time.Minute,
			ForGracePeriod:  10 * time.Minute,
		}

		activeAlert := &Alert{
			State:    StateFiring,
			ActiveAt: time.Now(),
		}

		m := map[uint64]*Alert{}
		m[1] = activeAlert

		rule := &AlertingRule{
			name:                "HTTPRequestRateLow",
			vector:              expr,
			holdDuration:        5 * time.Minute,
			labels:              labels.FromStrings("severity", "critical"),
			annotations:         labels.EmptyLabels(),
			externalLabels:      nil,
			externalURL:         "",
			active:              m,
			logger:              nil,
			restored:            atomic.NewBool(true),
			health:              atomic.NewString(string(HealthUnknown)),
			evaluationTimestamp: atomic.NewTime(time.Time{}),
			evaluationDuration:  atomic.NewDuration(0),
			lastError:           atomic.NewError(nil),
		}

		group := NewGroup(GroupOptions{
			Name:              "default",
			Interval:          time.Second,
			Rules:             []Rule{rule},
			ShouldRestore:     true,
			Opts:              opts,
			EvalIterationFunc: tst.evalIterationFunc,
		})

		go func() {
			group.run(opts.Context)
		}()

		time.Sleep(3 * time.Second)
		group.stop()

		require.Equal(t, tst.expectedValue, testValue)
		if tst.lastEvalTimestampIsZero {
			require.Zero(t, group.GetLastEvalTimestamp())
		} else {
			oneMinute, _ := time.ParseDuration("1m")
			require.WithinDuration(t, time.Now(), group.GetLastEvalTimestamp(), oneMinute)
		}
	}

	for i, tst := range tests {
		t.Logf("case %d", i)
		testFunc(tst)
	}
}

func TestNativeHistogramsInRecordingRules(t *testing.T) {
	st := teststorage.New(t)

	// Add some histograms.
	db := st.DB
	hists := tsdbutil.GenerateTestHistograms(5)
	ts := time.Now()
	app := db.AppenderV2(context.Background())
	for i, h := range hists {
		l := labels.FromStrings("__name__", "histogram_metric", "idx", strconv.Itoa(i))
		_, err := app.Append(0, l, 0, ts.UnixMilli(), 0, h.Copy(), nil, storage.AOptions{})
		require.NoError(t, err)
	}
	require.NoError(t, app.Commit())

	ng := testEngine(t)
	opts := &ManagerOptions{
		QueryFunc:    EngineQueryFunc(ng, st),
		AppendableV2: st,
		Queryable:    st,
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
	}

	expr, err := testParser.ParseExpr("sum(histogram_metric)")
	require.NoError(t, err)
	rule := NewRecordingRule("sum:histogram_metric", expr, labels.Labels{})

	group := NewGroup(GroupOptions{
		Name:          "default",
		Interval:      time.Hour,
		Rules:         []Rule{rule},
		ShouldRestore: true,
		Opts:          opts,
	})

	group.Eval(context.Background(), ts.Add(10*time.Second))

	q, err := db.Querier(ts.UnixMilli(), ts.Add(20*time.Second).UnixMilli())
	require.NoError(t, err)
	ss := q.Select(context.Background(), false, nil, labels.MustNewMatcher(labels.MatchEqual, "__name__", "sum:histogram_metric"))
	require.True(t, ss.Next())
	s := ss.At()
	require.False(t, ss.Next())

	require.Equal(t, labels.FromStrings("__name__", "sum:histogram_metric"), s.Labels())

	expHist := hists[0].ToFloat(nil)
	for _, h := range hists[1:] {
		expHist, _, _, err = expHist.Add(h.ToFloat(nil))
		require.NoError(t, err)
	}

	it := s.Iterator(nil)
	require.Equal(t, chunkenc.ValFloatHistogram, it.Next())
	tsp, fh := it.AtFloatHistogram(nil)
	require.Equal(t, ts.Add(10*time.Second).UnixMilli(), tsp)
	require.Equal(t, expHist, fh)
	require.Equal(t, chunkenc.ValNone, it.Next())
}

// TestManager_LoadGroups_WithoutLogger covers the nil pointer dereference in the
// default GroupLoader. ManagerOptions.Logger is optional, but NewManager used to
// build FileLoader before substituting a no-op logger for a nil one, so the loader
// kept the nil and panicked on the first rule file it had to warn about.
func TestManager_LoadGroups_WithoutLogger(t *testing.T) {
	ruleManager := NewManager(&ManagerOptions{})

	var (
		groups map[string]*Group
		errs   []error
	)
	require.NotPanics(t, func() {
		groups, errs = ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, "fixtures/rules_multi_doc.yaml")
	})
	require.Empty(t, errs)
	require.Len(t, groups, 1)
}

func TestManager_LoadGroups_ShouldCheckWhetherEachRuleHasDependentsAndDependencies(t *testing.T) {
	storage := teststorage.New(t)

	ruleManager := NewManager(&ManagerOptions{
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
		AppendableV2: storage,
		QueryFunc:    func(context.Context, string, time.Time) (promql.Vector, error) { return nil, nil },
	})

	t.Run("load a mix of dependent and independent rules", func(t *testing.T) {
		groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_multiple.yaml"}...)
		require.Empty(t, errs)
		require.Len(t, groups, 1)

		expected := map[string]struct {
			noDependentRules  bool
			noDependencyRules bool
		}{
			"job:http_requests:rate1m": {
				noDependentRules:  true,
				noDependencyRules: true,
			},
			"job:http_requests:rate5m": {
				noDependentRules:  true,
				noDependencyRules: true,
			},
			"job:http_requests:rate15m": {
				noDependentRules:  true,
				noDependencyRules: false,
			},
			"TooManyRequests": {
				noDependentRules:  false,
				noDependencyRules: true,
			},
		}

		for _, r := range ruleManager.Rules() {
			exp, ok := expected[r.Name()]
			require.Truef(t, ok, "rule: %s", r.String())
			require.Equalf(t, exp.noDependentRules, r.NoDependentRules(), "rule: %s", r.String())
			require.Equalf(t, exp.noDependencyRules, r.NoDependencyRules(), "rule: %s", r.String())
		}
	})

	t.Run("load only independent rules", func(t *testing.T) {
		groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_multiple_independent.yaml"}...)
		require.Empty(t, errs)
		require.Len(t, groups, 1)

		for _, r := range ruleManager.Rules() {
			require.Truef(t, r.NoDependentRules(), "rule: %s", r.String())
			require.Truef(t, r.NoDependencyRules(), "rule: %s", r.String())
		}
	})
}

func TestDependencyMap(t *testing.T) {
	ctx := context.Background()
	opts := &ManagerOptions{
		Context: ctx,
		Logger:  promslog.NewNopLogger(),
	}

	expr, err := testParser.ParseExpr("sum by (user) (rate(requests[1m]))")
	require.NoError(t, err)
	rule := NewRecordingRule("user:requests:rate1m", expr, labels.Labels{})

	expr, err = testParser.ParseExpr("user:requests:rate1m <= 0")
	require.NoError(t, err)
	rule2 := NewAlertingRule("ZeroRequests", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

	expr, err = testParser.ParseExpr("sum by (user) (rate(requests[5m]))")
	require.NoError(t, err)
	rule3 := NewRecordingRule("user:requests:rate5m", expr, labels.Labels{})

	expr, err = testParser.ParseExpr("increase(user:requests:rate1m[1h])")
	require.NoError(t, err)
	rule4 := NewRecordingRule("user:requests:increase1h", expr, labels.Labels{})

	expr, err = testParser.ParseExpr(`sum by (user) ({__name__=~"user:requests.+5m"})`)
	require.NoError(t, err)
	rule5 := NewRecordingRule("user:requests:sum5m", expr, labels.Labels{})

	group := NewGroup(GroupOptions{
		Name:     "rule_group",
		Interval: time.Second,
		Rules:    []Rule{rule, rule2, rule3, rule4, rule5},
		Opts:     opts,
	})

	depMap := buildDependencyMap(group.rules)

	require.Zero(t, depMap.dependencies(rule))
	require.Equal(t, []Rule{rule2, rule4}, depMap.dependents(rule))
	require.Len(t, depMap.dependents(rule), 2)
	require.False(t, depMap.isIndependent(rule))

	require.Zero(t, depMap.dependents(rule2))
	require.Equal(t, []Rule{rule}, depMap.dependencies(rule2))
	require.False(t, depMap.isIndependent(rule2))

	require.Equal(t, []Rule{rule5}, depMap.dependents(rule3))
	require.Zero(t, depMap.dependencies(rule3))
	require.False(t, depMap.isIndependent(rule3))

	require.Zero(t, depMap.dependents(rule4))
	require.Equal(t, []Rule{rule}, depMap.dependencies(rule4))
	require.False(t, depMap.isIndependent(rule4))

	require.Zero(t, depMap.dependents(rule5))
	require.Equal(t, []Rule{rule3}, depMap.dependencies(rule5))
	require.False(t, depMap.isIndependent(rule5))
}

func TestNoDependency(t *testing.T) {
	ctx := context.Background()
	opts := &ManagerOptions{
		Context: ctx,
		Logger:  promslog.NewNopLogger(),
	}

	expr, err := testParser.ParseExpr("sum by (user) (rate(requests[1m]))")
	require.NoError(t, err)
	rule := NewRecordingRule("user:requests:rate1m", expr, labels.Labels{})

	group := NewGroup(GroupOptions{
		Name:     "rule_group",
		Interval: time.Second,
		Rules:    []Rule{rule},
		Opts:     opts,
	})

	depMap := buildDependencyMap(group.rules)
	// A group with only one rule cannot have dependencies.
	require.Empty(t, depMap)
}

func TestDependenciesEdgeCases(t *testing.T) {
	ctx := context.Background()
	opts := &ManagerOptions{
		Context: ctx,
		Logger:  promslog.NewNopLogger(),
	}

	t.Run("empty group", func(t *testing.T) {
		group := NewGroup(GroupOptions{
			Name:     "rule_group",
			Interval: time.Second,
			Rules:    []Rule{}, // empty group
			Opts:     opts,
		})

		expr, err := testParser.ParseExpr("sum by (user) (rate(requests[1m]))")
		require.NoError(t, err)
		rule := NewRecordingRule("user:requests:rate1m", expr, labels.Labels{})

		depMap := buildDependencyMap(group.rules)
		// A group with no rules has no dependency map, but doesn't panic if the map is queried.
		require.Empty(t, depMap)
		require.True(t, depMap.isIndependent(rule))
	})

	t.Run("rules which reference no series", func(t *testing.T) {
		expr, err := testParser.ParseExpr("one")
		require.NoError(t, err)
		rule1 := NewRecordingRule("1", expr, labels.Labels{})

		expr, err = testParser.ParseExpr("two")
		require.NoError(t, err)
		rule2 := NewRecordingRule("2", expr, labels.Labels{})

		group := NewGroup(GroupOptions{
			Name:     "rule_group",
			Interval: time.Second,
			Rules:    []Rule{rule1, rule2},
			Opts:     opts,
		})

		depMap := buildDependencyMap(group.rules)
		// A group with rules which reference no series will still produce a dependency map
		require.True(t, depMap.isIndependent(rule1))
		require.True(t, depMap.isIndependent(rule2))
	})

	t.Run("rule with regexp matcher on metric name", func(t *testing.T) {
		expr, err := testParser.ParseExpr("sum(requests)")
		require.NoError(t, err)
		rule1 := NewRecordingRule("first", expr, labels.Labels{})

		expr, err = testParser.ParseExpr(`sum({__name__=~".+"})`)
		require.NoError(t, err)
		rule2 := NewRecordingRule("second", expr, labels.Labels{})

		group := NewGroup(GroupOptions{
			Name:     "rule_group",
			Interval: time.Second,
			Rules:    []Rule{rule1, rule2},
			Opts:     opts,
		})

		depMap := buildDependencyMap(group.rules)
		// A rule with regexp matcher on metric name causes the whole group to be indeterminate.
		require.False(t, depMap.isIndependent(rule1))
		require.False(t, depMap.isIndependent(rule2))
	})

	t.Run("rule with not equal matcher on metric name", func(t *testing.T) {
		expr, err := testParser.ParseExpr("sum(requests)")
		require.NoError(t, err)
		rule1 := NewRecordingRule("first", expr, labels.Labels{})

		expr, err = testParser.ParseExpr(`sum({__name__!="requests", service="app"})`)
		require.NoError(t, err)
		rule2 := NewRecordingRule("second", expr, labels.Labels{})

		group := NewGroup(GroupOptions{
			Name:     "rule_group",
			Interval: time.Second,
			Rules:    []Rule{rule1, rule2},
			Opts:     opts,
		})

		depMap := buildDependencyMap(group.rules)
		// A rule with not equal matcher on metric name causes the whole group to be indeterminate.
		require.False(t, depMap.isIndependent(rule1))
		require.False(t, depMap.isIndependent(rule2))
	})

	t.Run("rule with not regexp matcher on metric name", func(t *testing.T) {
		expr, err := testParser.ParseExpr("sum(requests)")
		require.NoError(t, err)
		rule1 := NewRecordingRule("first", expr, labels.Labels{})

		expr, err = testParser.ParseExpr(`sum({__name__!~"requests.+", service="app"})`)
		require.NoError(t, err)
		rule2 := NewRecordingRule("second", expr, labels.Labels{})

		group := NewGroup(GroupOptions{
			Name:     "rule_group",
			Interval: time.Second,
			Rules:    []Rule{rule1, rule2},
			Opts:     opts,
		})

		depMap := buildDependencyMap(group.rules)
		// A rule with not regexp matcher on metric name causes the whole group to be indeterminate.
		require.False(t, depMap.isIndependent(rule1))
		require.False(t, depMap.isIndependent(rule2))
	})

	for _, metaMetric := range []string{alertMetricName, alertForStateMetricName} {
		t.Run(metaMetric, func(t *testing.T) {
			t.Run("rule querying alerts meta-metric with alertname", func(t *testing.T) {
				expr, err := testParser.ParseExpr("sum(requests) > 0")
				require.NoError(t, err)
				rule1 := NewAlertingRule("first", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				expr, err = testParser.ParseExpr(fmt.Sprintf(`sum(%s{alertname="test"}) > 0`, metaMetric))
				require.NoError(t, err)
				rule2 := NewAlertingRule("second", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				expr, err = testParser.ParseExpr(fmt.Sprintf(`sum(%s{alertname=~"first.*"}) > 0`, metaMetric))
				require.NoError(t, err)
				rule3 := NewAlertingRule("third", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				expr, err = testParser.ParseExpr(fmt.Sprintf(`sum(%s{alertname!="first"}) > 0`, metaMetric))
				require.NoError(t, err)
				rule4 := NewAlertingRule("fourth", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				expr, err = testParser.ParseExpr("sum(failures)")
				require.NoError(t, err)
				rule5 := NewRecordingRule("fifth", expr, labels.Labels{})

				expr, err = testParser.ParseExpr(fmt.Sprintf(`fifth > 0 and sum(%s{alertname="fourth"}) > 0`, metaMetric))
				require.NoError(t, err)
				rule6 := NewAlertingRule("sixth", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				group := NewGroup(GroupOptions{
					Name:     "rule_group",
					Interval: time.Second,
					Rules:    []Rule{rule1, rule2, rule3, rule4, rule5, rule6},
					Opts:     opts,
				})

				depMap := buildDependencyMap(group.rules)

				require.False(t, depMap.isIndependent(rule1))
				require.Empty(t, depMap.dependencies(rule1))
				require.ElementsMatch(t, depMap.dependents(rule1), []Rule{rule3})

				require.False(t, depMap.isIndependent(rule2))
				require.Empty(t, depMap.dependencies(rule2))
				require.ElementsMatch(t, depMap.dependents(rule2), []Rule{rule4})

				require.False(t, depMap.isIndependent(rule3))
				require.ElementsMatch(t, depMap.dependencies(rule3), []Rule{rule1})
				require.ElementsMatch(t, depMap.dependents(rule3), []Rule{rule4})

				require.False(t, depMap.isIndependent(rule4))
				require.ElementsMatch(t, depMap.dependencies(rule4), []Rule{rule2, rule3})
				require.ElementsMatch(t, depMap.dependents(rule4), []Rule{rule6})

				require.False(t, depMap.isIndependent(rule5))
				require.Empty(t, depMap.dependencies(rule5))
				require.ElementsMatch(t, depMap.dependents(rule5), []Rule{rule6})

				require.False(t, depMap.isIndependent(rule6))
				require.ElementsMatch(t, depMap.dependencies(rule6), []Rule{rule4, rule5})
				require.Empty(t, depMap.dependents(rule6))
			})

			t.Run("rule querying alerts meta-metric without alertname", func(t *testing.T) {
				expr, err := testParser.ParseExpr("sum(requests)")
				require.NoError(t, err)
				rule1 := NewRecordingRule("first", expr, labels.Labels{})

				expr, err = testParser.ParseExpr(`sum(requests) > 0`)
				require.NoError(t, err)
				rule2 := NewAlertingRule("second", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				expr, err = testParser.ParseExpr(fmt.Sprintf(`sum(%s) > 0`, metaMetric))
				require.NoError(t, err)
				rule3 := NewAlertingRule("third", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				expr, err = testParser.ParseExpr("sum(failures)")
				require.NoError(t, err)
				rule4 := NewRecordingRule("fourth", expr, labels.Labels{})

				expr, err = testParser.ParseExpr(fmt.Sprintf(`fourth > 0 and sum(%s) > 0`, metaMetric))
				require.NoError(t, err)
				rule5 := NewAlertingRule("fifth", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

				group := NewGroup(GroupOptions{
					Name:     "rule_group",
					Interval: time.Second,
					Rules:    []Rule{rule1, rule2, rule3, rule4, rule5},
					Opts:     opts,
				})

				depMap := buildDependencyMap(group.rules)

				require.True(t, depMap.isIndependent(rule1))
				require.Empty(t, depMap.dependencies(rule1))
				require.Empty(t, depMap.dependents(rule1))

				require.False(t, depMap.isIndependent(rule2))
				require.Empty(t, depMap.dependencies(rule2))
				require.ElementsMatch(t, depMap.dependents(rule2), []Rule{rule3, rule5})

				require.False(t, depMap.isIndependent(rule3))
				require.ElementsMatch(t, depMap.dependencies(rule3), []Rule{rule2})
				require.ElementsMatch(t, depMap.dependents(rule3), []Rule{rule5})

				require.False(t, depMap.isIndependent(rule4))
				require.Empty(t, depMap.dependencies(rule4))
				require.ElementsMatch(t, depMap.dependents(rule4), []Rule{rule5})

				require.False(t, depMap.isIndependent(rule5))
				require.ElementsMatch(t, depMap.dependencies(rule5), []Rule{rule2, rule3, rule4})
				require.Empty(t, depMap.dependents(rule5))
			})
		})
	}
}

func TestNoMetricSelector(t *testing.T) {
	ctx := context.Background()
	opts := &ManagerOptions{
		Context: ctx,
		Logger:  promslog.NewNopLogger(),
	}

	expr, err := testParser.ParseExpr("sum by (user) (rate(requests[1m]))")
	require.NoError(t, err)
	rule := NewRecordingRule("user:requests:rate1m", expr, labels.Labels{})

	expr, err = testParser.ParseExpr(`count({user="bob"})`)
	require.NoError(t, err)
	rule2 := NewRecordingRule("user:requests:rate1m", expr, labels.Labels{})

	group := NewGroup(GroupOptions{
		Name:     "rule_group",
		Interval: time.Second,
		Rules:    []Rule{rule, rule2},
		Opts:     opts,
	})

	depMap := buildDependencyMap(group.rules)
	// A rule with no metric selector cannot be reliably determined to have no dependencies on other rules, and therefore
	// all rules are not considered independent.
	require.False(t, depMap.isIndependent(rule))
	require.False(t, depMap.isIndependent(rule2))
}

func TestDependentRulesWithNonMetricExpression(t *testing.T) {
	ctx := context.Background()
	opts := &ManagerOptions{
		Context: ctx,
		Logger:  promslog.NewNopLogger(),
	}

	expr, err := testParser.ParseExpr("sum by (user) (rate(requests[1m]))")
	require.NoError(t, err)
	rule := NewRecordingRule("user:requests:rate1m", expr, labels.Labels{})

	expr, err = testParser.ParseExpr("user:requests:rate1m <= 0")
	require.NoError(t, err)
	rule2 := NewAlertingRule("ZeroRequests", expr, 0, 0, labels.Labels{}, labels.Labels{}, labels.EmptyLabels(), "", true, promslog.NewNopLogger())

	expr, err = testParser.ParseExpr("3")
	require.NoError(t, err)
	rule3 := NewRecordingRule("three", expr, labels.Labels{})

	group := NewGroup(GroupOptions{
		Name:     "rule_group",
		Interval: time.Second,
		Rules:    []Rule{rule, rule2, rule3},
		Opts:     opts,
	})

	depMap := buildDependencyMap(group.rules)
	require.False(t, depMap.isIndependent(rule))
	require.False(t, depMap.isIndependent(rule2))
	require.True(t, depMap.isIndependent(rule3))
}

func TestDependencyMapUpdatesOnGroupUpdate(t *testing.T) {
	storage := teststorage.New(t)
	engine := testEngine(t)

	files := []string{"fixtures/rules.yaml"}
	ruleManager := NewManager(&ManagerOptions{
		AppendableV2: storage,
		Queryable:    storage,
		QueryFunc:    EngineQueryFunc(engine, storage),
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
	})

	ruleManager.start()
	defer ruleManager.Stop()

	err := ruleManager.Update(10*time.Second, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	require.NotEmpty(t, ruleManager.groups, "expected non-empty rule groups")

	orig := make(map[string]dependencyMap, len(ruleManager.groups))
	for _, g := range ruleManager.groups {
		depMap := buildDependencyMap(g.rules)
		// No dependency map is expected because there is only one rule in the group.
		require.Empty(t, depMap)
		orig[g.Name()] = depMap
	}

	// Update once without changing groups.
	err = ruleManager.Update(10*time.Second, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	for h, g := range ruleManager.groups {
		depMap := buildDependencyMap(g.rules)
		// Dependency maps are the same because of no updates.
		if orig[h] == nil {
			require.Empty(t, orig[h])
			require.Empty(t, depMap)
		} else {
			require.Equal(t, orig[h], depMap)
		}
	}

	// Groups will be recreated when updated.
	files[0] = "fixtures/rules_dependencies.yaml"
	err = ruleManager.Update(10*time.Second, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)

	for h, g := range ruleManager.groups {
		const ruleName = "job:http_requests:rate5m"
		var rr *RecordingRule

		for _, r := range g.rules {
			if r.Name() == ruleName {
				rr = r.(*RecordingRule)
			}
		}

		require.NotEmptyf(t, rr, "expected to find %q recording rule in fixture", ruleName)

		depMap := buildDependencyMap(g.rules)
		// Dependency maps must change because the groups would've been updated.
		require.NotEqual(t, orig[h], depMap)
		// We expect there to be some dependencies since the new rule group contains a dependency.
		require.NotEmpty(t, depMap)
		require.Len(t, depMap.dependents(rr), 1)
		require.Equal(t, "HighRequestRate", depMap.dependents(rr)[0].Name())
		require.Zero(t, depMap.dependencies(rr))
	}
}

func TestAsyncRuleEvaluation(t *testing.T) {
	t.Run("synchronous evaluation with independent rules", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			storage := teststorage.New(t)

			inflightQueries := atomic.Int32{}
			maxInflight := atomic.Int32{}

			ctx := t.Context()

			ruleManager := NewManager(optsFactory(storage, &maxInflight, &inflightQueries, 0))
			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_multiple.yaml"}...)
			require.Empty(t, errs)
			require.Len(t, groups, 1)

			expectedRuleCount := 6
			expectedSampleCount := 4

			for _, group := range groups {
				require.Len(t, group.rules, expectedRuleCount)

				start := time.Now()
				DefaultEvalIterationFunc(ctx, group, start)

				// Expected evaluation order
				order := group.opts.RuleConcurrencyController.SplitGroupIntoBatches(ctx, group)
				require.Nil(t, order)

				// Never expect more than 1 inflight query at a time.
				require.EqualValues(t, 1, maxInflight.Load())
				// Each rule should take at least 1 second to execute sequentially.
				require.GreaterOrEqual(t, time.Since(start).Seconds(), (time.Duration(expectedRuleCount) * artificialDelay).Seconds())
				// Each recording rule produces one vector.
				require.EqualValues(t, expectedSampleCount, testutil.ToFloat64(group.metrics.GroupSamples))
				// Group duration is higher than the sum of rule durations (group overhead).
				require.GreaterOrEqual(t, group.GetEvaluationTime(), group.GetRuleEvaluationTimeSum())
			}
		})
	})

	t.Run("asynchronous evaluation with independent and dependent rules", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			storage := teststorage.New(t)

			inflightQueries := atomic.Int32{}
			maxInflight := atomic.Int32{}

			ctx := t.Context()

			expectedRuleCount := 6
			expectedSampleCount := 4
			opts := optsFactory(storage, &maxInflight, &inflightQueries, 0)

			// Configure concurrency settings.
			opts.ConcurrentEvalsEnabled = true
			opts.MaxConcurrentEvals = 2
			opts.RuleConcurrencyController = nil
			ruleManager := NewManager(opts)

			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_multiple.yaml"}...)
			require.Empty(t, errs)
			require.Len(t, groups, 1)

			for _, group := range groups {
				require.Len(t, group.rules, expectedRuleCount)

				start := time.Now()
				DefaultEvalIterationFunc(ctx, group, start)

				// Max inflight can be 1 synchronous eval and up to MaxConcurrentEvals concurrent evals.
				require.EqualValues(t, opts.MaxConcurrentEvals+1, maxInflight.Load())
				// Some rules should execute concurrently so should complete quicker.
				require.Less(t, time.Since(start).Seconds(), (time.Duration(expectedRuleCount) * artificialDelay).Seconds())
				// Each recording rule produces one vector.
				require.EqualValues(t, expectedSampleCount, testutil.ToFloat64(group.metrics.GroupSamples))
			}
		})
	})

	t.Run("asynchronous evaluation of all independent rules, insufficient concurrency", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			storage := teststorage.New(t)

			inflightQueries := atomic.Int32{}
			maxInflight := atomic.Int32{}

			ctx := t.Context()

			expectedRuleCount := 8
			expectedSampleCount := expectedRuleCount
			opts := optsFactory(storage, &maxInflight, &inflightQueries, 0)

			// Configure concurrency settings.
			opts.ConcurrentEvalsEnabled = true
			opts.MaxConcurrentEvals = 2
			opts.RuleConcurrencyController = nil
			ruleManager := NewManager(opts)

			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_multiple_independent.yaml"}...)
			require.Empty(t, errs)
			require.Len(t, groups, 1)

			for _, group := range groups {
				require.Len(t, group.rules, expectedRuleCount)

				start := time.Now()
				DefaultEvalIterationFunc(ctx, group, start)

				// Expected evaluation order (isn't affected by concurrency settings)
				order := group.opts.RuleConcurrencyController.SplitGroupIntoBatches(ctx, group)
				require.Equal(t, []ConcurrentRules{
					{0, 1, 2, 3, 4, 5, 6, 7},
				}, order)

				// Max inflight can be 1 synchronous eval and up to MaxConcurrentEvals concurrent evals.
				require.EqualValues(t, opts.MaxConcurrentEvals+1, maxInflight.Load())
				// Some rules should execute concurrently so should complete quicker.
				require.Less(t, time.Since(start).Seconds(), (time.Duration(expectedRuleCount) * artificialDelay).Seconds())
				// Each recording rule produces one vector.
				require.EqualValues(t, expectedSampleCount, testutil.ToFloat64(group.metrics.GroupSamples))
			}
		})
	})

	t.Run("asynchronous evaluation of all independent rules, sufficient concurrency", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			storage := teststorage.New(t)

			inflightQueries := atomic.Int32{}
			maxInflight := atomic.Int32{}

			ctx := t.Context()

			expectedRuleCount := 8
			expectedSampleCount := expectedRuleCount
			opts := optsFactory(storage, &maxInflight, &inflightQueries, 0)

			// Configure concurrency settings.
			opts.ConcurrentEvalsEnabled = true
			opts.MaxConcurrentEvals = int64(expectedRuleCount) * 2
			opts.RuleConcurrencyController = nil
			ruleManager := NewManager(opts)

			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_multiple_independent.yaml"}...)
			require.Empty(t, errs)
			require.Len(t, groups, 1)

			for _, group := range groups {
				require.Len(t, group.rules, expectedRuleCount)

				start := time.Now()

				DefaultEvalIterationFunc(ctx, group, start)

				// Expected evaluation order
				order := group.opts.RuleConcurrencyController.SplitGroupIntoBatches(ctx, group)
				require.Equal(t, []ConcurrentRules{
					{0, 1, 2, 3, 4, 5, 6, 7},
				}, order)

				// Max inflight can be up to MaxConcurrentEvals concurrent evals, since there is sufficient concurrency to run all rules at once.
				require.LessOrEqual(t, int64(maxInflight.Load()), opts.MaxConcurrentEvals)
				// Some rules should execute concurrently so should complete quicker.
				require.Less(t, time.Since(start).Seconds(), (time.Duration(expectedRuleCount) * artificialDelay).Seconds())
				// Each recording rule produces one vector.
				require.EqualValues(t, expectedSampleCount, testutil.ToFloat64(group.metrics.GroupSamples))
				// Group duration is less than the sum of rule durations
				require.Less(t, group.GetEvaluationTime(), group.GetRuleEvaluationTimeSum())
			}
		})
	})

	t.Run("asynchronous evaluation of independent rules, with indeterminate. Should be synchronous", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			storage := teststorage.New(t)

			inflightQueries := atomic.Int32{}
			maxInflight := atomic.Int32{}

			ctx := t.Context()

			ruleCount := 7
			opts := optsFactory(storage, &maxInflight, &inflightQueries, 0)

			// Configure concurrency settings.
			opts.ConcurrentEvalsEnabled = true
			opts.MaxConcurrentEvals = int64(ruleCount) * 2
			opts.RuleConcurrencyController = nil
			ruleManager := NewManager(opts)

			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_indeterminates.yaml"}...)
			require.Empty(t, errs)
			require.Len(t, groups, 1)

			for _, group := range groups {
				require.Len(t, group.rules, ruleCount)

				start := time.Now()

				group.Eval(ctx, start)

				// Never expect more than 1 inflight query at a time.
				require.EqualValues(t, 1, maxInflight.Load())
				// Each rule should take at least 1 second to execute sequentially.
				require.GreaterOrEqual(t, time.Since(start).Seconds(), (time.Duration(ruleCount) * artificialDelay).Seconds())
				// Each rule produces one vector.
				require.EqualValues(t, ruleCount, testutil.ToFloat64(group.metrics.GroupSamples))
			}
		})
	})

	t.Run("asynchronous evaluation of rules that benefit from reordering", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			storage := teststorage.New(t)

			inflightQueries := atomic.Int32{}
			maxInflight := atomic.Int32{}

			ctx := t.Context()

			ruleCount := 8
			opts := optsFactory(storage, &maxInflight, &inflightQueries, 0)

			// Configure concurrency settings.
			opts.ConcurrentEvalsEnabled = true
			opts.MaxConcurrentEvals = int64(ruleCount) * 2
			opts.RuleConcurrencyController = nil
			ruleManager := NewManager(opts)

			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_multiple_dependents_on_base.yaml"}...)
			require.Empty(t, errs)
			require.Len(t, groups, 1)
			var group *Group
			for _, g := range groups {
				group = g
			}

			start := time.Now()

			// Expected evaluation order
			order := group.opts.RuleConcurrencyController.SplitGroupIntoBatches(ctx, group)
			require.Equal(t, []ConcurrentRules{
				{0, 4},
				{1, 2, 3, 5, 6, 7},
			}, order)

			group.Eval(ctx, start)

			// Inflight queries should be equal to 6. This is the size of the second batch of rules that can be executed concurrently.
			require.EqualValues(t, 6, maxInflight.Load())
			// Some rules should execute concurrently so should complete quicker.
			require.Less(t, time.Since(start).Seconds(), (time.Duration(ruleCount) * artificialDelay).Seconds())
			// Each rule produces one vector.
			require.EqualValues(t, ruleCount, testutil.ToFloat64(group.metrics.GroupSamples))
		})
	})

	t.Run("attempted asynchronous evaluation of chained rules", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			storage := teststorage.New(t)

			inflightQueries := atomic.Int32{}
			maxInflight := atomic.Int32{}

			ctx := t.Context()

			ruleCount := 7
			opts := optsFactory(storage, &maxInflight, &inflightQueries, 0)

			// Configure concurrency settings.
			opts.ConcurrentEvalsEnabled = true
			opts.MaxConcurrentEvals = int64(ruleCount) * 2
			opts.RuleConcurrencyController = nil
			ruleManager := NewManager(opts)

			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, []string{"fixtures/rules_chain.yaml"}...)
			require.Empty(t, errs)
			require.Len(t, groups, 1)
			var group *Group
			for _, g := range groups {
				group = g
			}

			start := time.Now()

			// Expected evaluation order
			order := group.opts.RuleConcurrencyController.SplitGroupIntoBatches(ctx, group)
			require.Equal(t, []ConcurrentRules{
				{0, 1},
				{2},
				{3},
				{4, 5, 6},
			}, order)

			group.Eval(ctx, start)

			require.EqualValues(t, 3, maxInflight.Load())
			// Some rules should execute concurrently so should complete quicker.
			require.Less(t, time.Since(start).Seconds(), (time.Duration(ruleCount) * artificialDelay).Seconds())
			// Each rule produces one vector.
			require.EqualValues(t, ruleCount, testutil.ToFloat64(group.metrics.GroupSamples))
		})
	})
}

func TestNewRuleGroupRestoration(t *testing.T) {
	t.Parallel()
	store := teststorage.New(t)

	var (
		inflightQueries atomic.Int32
		maxInflight     atomic.Int32
		maxConcurrency  int64
		interval        = 60 * time.Second
	)

	waitForEvaluations := func(_ *testing.T, ch <-chan int32, targetCount int32) {
		for {
			select {
			case cnt := <-ch:
				if cnt == targetCount {
					return
				}
			case <-time.After(5 * time.Second):
				return
			}
		}
	}

	files := []string{"fixtures/alert_rule.yaml"}

	option := optsFactory(store, &maxInflight, &inflightQueries, maxConcurrency)
	option.Queryable = store
	option.AppendableV2 = store
	option.NotifyFunc = func(context.Context, string, ...*Alert) {}

	var evalCount atomic.Int32
	ch := make(chan int32)
	noopEvalIterFunc := func(context.Context, *Group, time.Time) {
		evalCount.Inc()
		ch <- evalCount.Load()
	}

	ruleManager := NewManager(option)
	go ruleManager.Run()
	err := ruleManager.Update(interval, files, labels.EmptyLabels(), "", noopEvalIterFunc)
	require.NoError(t, err)

	waitForEvaluations(t, ch, 3)
	require.Equal(t, int32(3), evalCount.Load())
	ruleGroups := make(map[string]struct{})
	for _, group := range ruleManager.groups {
		ruleGroups[group.Name()] = struct{}{}
		require.False(t, group.shouldRestore)
		for _, rule := range group.rules {
			require.True(t, rule.(*AlertingRule).restored.Load())
		}
	}

	files = append(files, "fixtures/alert_rule1.yaml")
	err = ruleManager.Update(interval, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	ruleManager.Stop()
	for _, group := range ruleManager.groups {
		// new rule groups added to existing manager will not be restored
		require.False(t, group.shouldRestore)
	}
}

func TestNewRuleGroupRestorationWithRestoreNewGroupOption(t *testing.T) {
	t.Parallel()
	store := teststorage.New(t)

	var (
		inflightQueries atomic.Int32
		maxInflight     atomic.Int32
		maxConcurrency  int64
		interval        = 60 * time.Second
	)

	waitForEvaluations := func(_ *testing.T, ch <-chan int32, targetCount int32) {
		for {
			select {
			case cnt := <-ch:
				if cnt == targetCount {
					return
				}
			case <-time.After(5 * time.Second):
				return
			}
		}
	}

	files := []string{"fixtures/alert_rule.yaml"}

	option := optsFactory(store, &maxInflight, &inflightQueries, maxConcurrency)
	option.Queryable = store
	option.AppendableV2 = store
	option.RestoreNewRuleGroups = true
	option.NotifyFunc = func(context.Context, string, ...*Alert) {}

	var evalCount atomic.Int32
	ch := make(chan int32)
	noopEvalIterFunc := func(context.Context, *Group, time.Time) {
		evalCount.Inc()
		ch <- evalCount.Load()
	}

	ruleManager := NewManager(option)
	go ruleManager.Run()
	err := ruleManager.Update(interval, files, labels.EmptyLabels(), "", noopEvalIterFunc)
	require.NoError(t, err)

	waitForEvaluations(t, ch, 3)
	require.Equal(t, int32(3), evalCount.Load())
	ruleGroups := make(map[string]struct{})
	for _, group := range ruleManager.groups {
		ruleGroups[group.Name()] = struct{}{}
		require.False(t, group.shouldRestore)
		for _, rule := range group.rules {
			require.True(t, rule.(*AlertingRule).restored.Load())
		}
	}

	files = append(files, "fixtures/alert_rule1.yaml")
	err = ruleManager.Update(interval, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	// stop eval
	ruleManager.Stop()
	for _, group := range ruleManager.groups {
		if _, OK := ruleGroups[group.Name()]; OK {
			// already restored
			require.False(t, group.shouldRestore)
			continue
		}
		// new rule groups added to existing manager will be restored
		require.True(t, group.shouldRestore)
	}
}

func TestBoundedRuleEvalConcurrency(t *testing.T) {
	storage := teststorage.New(t)

	var (
		inflightQueries atomic.Int32
		maxInflight     atomic.Int32
		maxConcurrency  int64 = 3
		groupCount            = 2
	)

	files := []string{"fixtures/rules_multiple_groups.yaml"}

	ruleManager := NewManager(optsFactory(storage, &maxInflight, &inflightQueries, maxConcurrency))

	groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, files...)
	require.Empty(t, errs)
	require.Len(t, groups, groupCount)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Evaluate groups concurrently (like they normally do).
	var wg sync.WaitGroup
	for _, group := range groups {
		wg.Go(func() {
			group.Eval(ctx, time.Now())
		})
	}

	wg.Wait()

	// Synchronous queries also count towards inflight, so at most we can have maxConcurrency+$groupCount inflight evaluations.
	require.Equal(t, maxInflight.Load(), int32(maxConcurrency)+int32(groupCount))
}

func TestUpdateWhenStopped(t *testing.T) {
	files := []string{"fixtures/rules.yaml"}
	// The group is evaluated if its evaluation slot falls between Update and Stop,
	// so the manager needs a working QueryFunc and AppendableV2.
	ruleManager := NewManager(&ManagerOptions{
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
		AppendableV2: teststorage.New(t),
		QueryFunc:    func(context.Context, string, time.Time) (promql.Vector, error) { return nil, nil },
	})
	ruleManager.start()
	err := ruleManager.Update(10*time.Second, files, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
	require.NotEmpty(t, ruleManager.groups)

	ruleManager.Stop()
	// Updates following a stop are no-op.
	err = ruleManager.Update(10*time.Second, []string{}, labels.EmptyLabels(), "", nil)
	require.NoError(t, err)
}

func TestGroup_Eval_RaceConditionOnStoppingGroupEvaluationWhileRulesAreEvaluatedConcurrently(t *testing.T) {
	storage := teststorage.New(t)

	var (
		inflightQueries atomic.Int32
		maxInflight     atomic.Int32
		maxConcurrency  int64 = 10
	)

	files := []string{"fixtures/rules_multiple_groups.yaml"}
	files2 := []string{"fixtures/rules.yaml"}

	ruleManager := NewManager(optsFactory(storage, &maxInflight, &inflightQueries, maxConcurrency))
	go func() {
		ruleManager.Run()
	}()
	<-ruleManager.block

	// Update the group a decent number of times to simulate start and stopping in the middle of an evaluation.
	for range 10 {
		err := ruleManager.Update(time.Second, files, labels.EmptyLabels(), "", nil)
		require.NoError(t, err)

		// Wait half of the query execution duration and then change the rule groups loaded by the manager
		// so that the previous rule group will be interrupted while the query is executing.
		time.Sleep(artificialDelay / 2)

		err = ruleManager.Update(time.Second, files2, labels.EmptyLabels(), "", nil)
		require.NoError(t, err)
	}

	ruleManager.Stop()
}

const artificialDelay = 250 * time.Millisecond

func optsFactory(storage storage.Storage, maxInflight, inflightQueries *atomic.Int32, maxConcurrent int64) *ManagerOptions {
	var inflightMu sync.Mutex

	concurrent := maxConcurrent > 0

	return &ManagerOptions{
		Context:                context.Background(),
		Logger:                 promslog.NewNopLogger(),
		ConcurrentEvalsEnabled: concurrent,
		MaxConcurrentEvals:     maxConcurrent,
		AppendableV2:           storage,
		QueryFunc: func(_ context.Context, _ string, ts time.Time) (promql.Vector, error) {
			inflightMu.Lock()

			current := inflightQueries.Add(1)
			defer func() {
				inflightQueries.Add(-1)
			}()

			highWatermark := maxInflight.Load()

			if current > highWatermark {
				maxInflight.Store(current)
			}
			inflightMu.Unlock()

			// Artificially delay all query executions to highlight concurrent execution improvement.
			time.Sleep(artificialDelay)

			// Return a stub sample.
			return promql.Vector{
				promql.Sample{Metric: labels.FromStrings("__name__", "test"), T: ts.UnixMilli(), F: 12345},
			}, nil
		},
		NotifyFunc: func(_ context.Context, _ string, _ ...*Alert) {
			// No-op in tests.
		},
	}
}

func TestLabels_FromMaps(t *testing.T) {
	mLabels := FromMaps(
		map[string]string{"aaa": "101", "bbb": "222"},
		map[string]string{"aaa": "111", "ccc": "333"},
	)

	expected := labels.New(
		labels.Label{Name: "aaa", Value: "111"},
		labels.Label{Name: "bbb", Value: "222"},
		labels.Label{Name: "ccc", Value: "333"},
	)

	require.Equal(t, expected, mLabels, "unexpected labelset")
}

func TestParseFiles(t *testing.T) {
	t.Run("good files", func(t *testing.T) {
		err := ParseFiles([]string{filepath.Join("fixtures", "rules.y*ml")}, model.UTF8Validation, testParser, promslog.NewNopLogger())
		require.NoError(t, err)
	})
	t.Run("bad files", func(t *testing.T) {
		err := ParseFiles([]string{filepath.Join("fixtures", "invalid_rules.y*ml")}, model.UTF8Validation, testParser, promslog.NewNopLogger())
		require.ErrorContains(t, err, "field unexpected_field not found in type rulefmt.Rule")
	})
}

func TestRuleDependencyController_AnalyseRules(t *testing.T) {
	type expectedDependencies struct {
		noDependentRules  bool
		noDependencyRules bool
	}

	testCases := []struct {
		name     string
		ruleFile string
		expected map[string]expectedDependencies
	}{
		{
			name:     "all independent rules",
			ruleFile: "fixtures/rules_multiple_independent.yaml",
			expected: map[string]expectedDependencies{
				"job:http_requests:rate1m": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests:rate5m": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests:rate15m": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests:rate30m": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests:rate1h": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests:rate2h": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests_unless_single_alert:rate2h": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests_unless_multiple_alerts:rate2h": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
			},
		},
		{
			name:     "some dependent rules",
			ruleFile: "fixtures/rules_multiple.yaml",
			expected: map[string]expectedDependencies{
				"job:http_requests:rate1m": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests:rate5m": {
					noDependentRules:  true,
					noDependencyRules: true,
				},
				"job:http_requests:rate15m": {
					noDependentRules:  false,
					noDependencyRules: true,
				},
				"TooManyRequests": {
					noDependentRules:  true,
					noDependencyRules: false,
				},
				"TooManyFailures": {
					noDependentRules:  false,
					noDependencyRules: true,
				},
				"TooManyFailuresAlerts": {
					noDependentRules:  true,
					noDependencyRules: false,
				},
			},
		},
		{
			name:     "indeterminate rules",
			ruleFile: "fixtures/rules_indeterminates.yaml",
			expected: map[string]expectedDependencies{
				"job:http_requests:rate1m": {
					noDependentRules:  false,
					noDependencyRules: false,
				},
				"job:http_requests:rate5m": {
					noDependentRules:  false,
					noDependencyRules: false,
				},
				"job:http_requests:rate15m": {
					noDependentRules:  false,
					noDependencyRules: false,
				},
				"job:http_requests:rate30m": {
					noDependentRules:  false,
					noDependencyRules: false,
				},
				"job:http_requests:rate1h": {
					noDependentRules:  false,
					noDependencyRules: false,
				},
				"job:http_requests:rate2h": {
					noDependentRules:  false,
					noDependencyRules: false,
				},
				"matcher": {
					noDependentRules:  false,
					noDependencyRules: false,
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			storage := teststorage.New(t)

			ruleManager := NewManager(&ManagerOptions{
				Context:      context.Background(),
				Logger:       promslog.NewNopLogger(),
				AppendableV2: storage,
				QueryFunc:    func(context.Context, string, time.Time) (promql.Vector, error) { return nil, nil },
			})

			groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, tc.ruleFile)
			require.Empty(t, errs)
			require.Len(t, groups, 1)

			for _, g := range groups {
				ruleManager.opts.RuleDependencyController.AnalyseRules(g.rules)

				for _, r := range g.rules {
					exp, ok := tc.expected[r.Name()]
					require.Truef(t, ok, "rule not found in expected: %s", r.String())
					require.Equalf(t, exp.noDependentRules, r.NoDependentRules(), "rule: %s", r.String())
					require.Equalf(t, exp.noDependencyRules, r.NoDependencyRules(), "rule: %s", r.String())
				}
			}
		})
	}
}

func BenchmarkRuleDependencyController_AnalyseRules(b *testing.B) {
	storage := teststorage.New(b)

	ruleManager := NewManager(&ManagerOptions{
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
		AppendableV2: storage,
		QueryFunc:    func(context.Context, string, time.Time) (promql.Vector, error) { return nil, nil },
	})

	groups, errs := ruleManager.LoadGroups(time.Second, labels.EmptyLabels(), "", nil, false, "fixtures/rules_multiple.yaml")
	require.Empty(b, errs)
	require.Len(b, groups, 1)

	for b.Loop() {
		for _, g := range groups {
			ruleManager.opts.RuleDependencyController.AnalyseRules(g.rules)
		}
	}
}

// TestEngineQueryFunc_ClosesQuery verifies EngineQueryFunc Close()s the
// promql.Query it creates after every evaluation.
func TestEngineQueryFunc_ClosesQuery(t *testing.T) {
	eng := &closeCountingEngine{}
	qf := EngineQueryFunc(eng, nil)

	_, err := qf(context.Background(), "vector(0)", time.Unix(0, 0))
	require.NoError(t, err)
	require.Equal(t, 1, eng.q.closeCalls, "Close must be called exactly once")
}

type closeCountingEngine struct{ q closeCountingQuery }

func (e *closeCountingEngine) NewInstantQuery(context.Context, storage.Queryable, promql.QueryOpts, string, time.Time) (promql.Query, error) {
	return &e.q, nil
}

func (e *closeCountingEngine) NewRangeQuery(context.Context, storage.Queryable, promql.QueryOpts, string, time.Time, time.Time, time.Duration) (promql.Query, error) {
	return &e.q, nil
}

type closeCountingQuery struct{ closeCalls int }

func (*closeCountingQuery) Exec(context.Context) *promql.Result {
	return &promql.Result{Value: promql.Vector{}}
}
func (q *closeCountingQuery) Close()                    { q.closeCalls++ }
func (*closeCountingQuery) Statement() parser.Statement { return nil }
func (*closeCountingQuery) Stats() *stats.Statistics    { return nil }
func (*closeCountingQuery) Cancel()                     {}
func (*closeCountingQuery) String() string              { return "" }

func readWALMetadataByMetricName(t *testing.T, walDir string) map[string]metadata.Metadata {
	t.Helper()
	sr, err := wlog.NewSegmentsReader(walDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, sr.Close()) }()

	r := wlog.NewReader(sr)
	dec := record.NewDecoder(labels.NewSymbolTable(), promslog.NewNopLogger())
	refToName := make(map[chunks.HeadSeriesRef]string)
	got := make(map[string]metadata.Metadata)

	for r.Next() {
		rec := r.Record()
		switch dec.Type(rec) {
		case record.Series:
			series, err := dec.Series(rec, nil)
			require.NoError(t, err)
			for _, s := range series {
				refToName[s.Ref] = s.Labels.Get(model.MetricNameLabel)
			}
		case record.Metadata:
			metas, err := dec.Metadata(rec, nil)
			require.NoError(t, err)
			for _, m := range metas {
				name := refToName[m.Ref]
				got[name] = metadata.Metadata{
					Type: record.ToMetricType(m.Type),
					Unit: m.Unit,
					Help: m.Help,
				}
			}
		}
	}
	require.NoError(t, r.Err())
	return got
}

func TestGroupEvalAppendsMetadata(t *testing.T) {
	ruleYAML := `
groups:
- name: metadata_rules
  rules:
  - record: job:http_requests:rate5m
    expr: sum by (job) (rate(http_requests_total[5m]))
    metadata:
      help: Per-job HTTP request rate.
      type: gauge
      unit: requests_per_second
  - record: job:http_requests:unannotated_rate5m
    expr: sum by (job) (rate(http_requests_total[5m]))
  - record: cluster:http_requests_total
    expr: label_replace(http_requests_total, "cluster", "prod", "job", ".*")
  - record: job:latency_seconds:sum
    expr: sum by (job) (latency_seconds)
  - record: job:latency_seconds:rate5m
    expr: rate(latency_seconds[5m])
  - alert: HighRequests
    expr: http_requests_total > 0
`
	ruleFile := filepath.Join(t.TempDir(), "rules.yaml")
	require.NoError(t, os.WriteFile(ruleFile, []byte(ruleYAML), 0o600))

	queryStore := teststorage.New(t)
	baseTime := time.Unix(0, 0).UTC()
	evalTime := baseTime.Add(5 * time.Minute)

	seedApp := queryStore.AppenderV2(t.Context())
	for step := range 6 {
		tsMs := timestamp.FromTime(baseTime.Add(time.Duration(step) * time.Minute))
		_, err := seedApp.Append(
			0,
			labels.FromStrings(model.MetricNameLabel, "http_requests_total", "job", "api"),
			0,
			tsMs,
			float64(step*10),
			nil,
			nil,
			storage.AOptions{},
		)
		require.NoError(t, err)
		_, err = seedApp.Append(
			0,
			labels.FromStrings(model.MetricNameLabel, "latency_seconds", "job", "api"),
			0,
			tsMs,
			0,
			tsdbutil.GenerateTestHistogram(int64(step+1)),
			nil,
			storage.AOptions{},
		)
		require.NoError(t, err)
	}
	require.NoError(t, seedApp.Commit())

	engine := promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
		MaxSamples: 10000,
		Timeout:    100 * time.Second,
	})

	wantMetadata := map[string]metadata.Metadata{
		"job:http_requests:rate5m": {
			Type: model.MetricTypeGauge,
			Unit: "requests_per_second",
			Help: "Per-job HTTP request rate.",
		},
		"job:http_requests:unannotated_rate5m": {
			Type: model.MetricTypeGauge,
		},
		"cluster:http_requests_total": {
			Type: model.MetricTypeCounter,
		},
		"job:latency_seconds:sum": {
			Type: model.MetricTypeHistogram,
		},
		"job:latency_seconds:rate5m": {
			Type: model.MetricTypeGaugeHistogram,
		},
		alertMetricName: {
			Type: model.MetricTypeGauge,
		},
		alertForStateMetricName: {
			Type: model.MetricTypeGauge,
		},
	}

	t.Run("storage=tsdb", func(t *testing.T) {
		appendStore := teststorage.New(t, func(opt *tsdb.Options) {
			opt.EnableMetadataWALRecords = true
		})
		featReg := features.NewRegistry()

		mgr := NewManager(&ManagerOptions{
			Context:               t.Context(),
			AppendableV2:          appendStore,
			Queryable:             queryStore,
			QueryFunc:             EngineQueryFunc(engine, queryStore),
			NotifyFunc:            func(context.Context, string, ...*Alert) {},
			Logger:                promslog.NewNopLogger(),
			FeatureRegistry:       featReg,
			AppendMetadata:        true,
			AutoRecordingMetadata: true,
		})
		require.True(t, featReg.Get()[features.Rules]["auto_recording_metadata"])
		mgr.restored = true // Skip initial restore delay so AlertingRule emits ALERTS immediately.

		groups, errs := mgr.LoadGroups(time.Minute, labels.EmptyLabels(), "", nil, false, ruleFile)
		require.Empty(t, errs)
		require.Len(t, groups, 1)

		for _, g := range groups {
			g.Eval(t.Context(), evalTime)
			for _, r := range g.Rules() {
				require.NoError(t, r.LastError())
			}
		}

		// Close TSDB to flush WAL buffers before reading segments.
		walDir := filepath.Join(appendStore.Dir(), "wal")
		require.NoError(t, appendStore.DB.Close())
		got := readWALMetadataByMetricName(t, walDir)
		require.Equal(t, wantMetadata, got)
	})

	t.Run("storage=tsdb_without_auto_recording_metadata", func(t *testing.T) {
		appendStore := teststorage.New(t, func(opt *tsdb.Options) {
			opt.EnableMetadataWALRecords = true
		})
		featReg := features.NewRegistry()

		mgr := NewManager(&ManagerOptions{
			Context:               t.Context(),
			AppendableV2:          appendStore,
			Queryable:             queryStore,
			QueryFunc:             EngineQueryFunc(engine, queryStore),
			NotifyFunc:            func(context.Context, string, ...*Alert) {},
			Logger:                promslog.NewNopLogger(),
			FeatureRegistry:       featReg,
			AppendMetadata:        true,
			AutoRecordingMetadata: false,
		})
		require.False(t, featReg.Get()[features.Rules]["auto_recording_metadata"])
		mgr.restored = true

		groups, errs := mgr.LoadGroups(time.Minute, labels.EmptyLabels(), "", nil, false, ruleFile)
		require.Empty(t, errs)
		for _, g := range groups {
			g.Eval(t.Context(), evalTime)
			for _, r := range g.Rules() {
				require.NoError(t, r.LastError())
			}
		}

		walDir := filepath.Join(appendStore.Dir(), "wal")
		require.NoError(t, appendStore.DB.Close())
		got := readWALMetadataByMetricName(t, walDir)
		require.Equal(t, map[string]metadata.Metadata{
			"job:http_requests:rate5m": {
				Type: model.MetricTypeGauge,
				Unit: "requests_per_second",
				Help: "Per-job HTTP request rate.",
			},
			alertMetricName: {
				Type: model.MetricTypeGauge,
			},
			alertForStateMetricName: {
				Type: model.MetricTypeGauge,
			},
		}, got)
	})

	t.Run("storage=tsdb_with_type_and_unit_labels", func(t *testing.T) {
		schemaQueryStore := teststorage.New(t)
		app := schemaQueryStore.AppenderV2(t.Context())
		for step := range 6 {
			tsMs := timestamp.FromTime(baseTime.Add(time.Duration(step) * time.Minute))
			_, err := app.Append(
				0,
				labels.FromStrings(
					model.MetricNameLabel, "http_requests_total",
					model.MetricTypeLabel, "counter",
					model.MetricUnitLabel, "requests",
					"job", "api",
				),
				0,
				tsMs,
				float64(step*10),
				nil,
				nil,
				storage.AOptions{},
			)
			require.NoError(t, err)
			_, err = app.Append(
				0,
				labels.FromStrings(
					model.MetricNameLabel, "http_request_duration_seconds_bucket",
					model.MetricTypeLabel, "histogram",
					model.MetricUnitLabel, "seconds",
					"job", "api",
					"le", "+Inf",
				),
				0,
				tsMs,
				float64(step*5),
				nil,
				nil,
				storage.AOptions{},
			)
			require.NoError(t, err)
			_, err = app.Append(
				0,
				labels.FromStrings(
					model.MetricNameLabel, "latency_seconds",
					model.MetricTypeLabel, "histogram",
					model.MetricUnitLabel, "seconds",
					"job", "api",
				),
				0,
				tsMs,
				0,
				tsdbutil.GenerateTestHistogram(int64(step+1)),
				nil,
				storage.AOptions{},
			)
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())

		schemaRuleYAML := ruleYAML + `  - record: prod:http_request_duration_seconds_bucket
    expr: http_request_duration_seconds_bucket{job="api"}
`
		schemaRuleFile := filepath.Join(t.TempDir(), "schema_rules.yaml")
		require.NoError(t, os.WriteFile(schemaRuleFile, []byte(schemaRuleYAML), 0o600))

		schemaEngine := promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
			MaxSamples:              10000,
			Timeout:                 100 * time.Second,
			EnableTypeAndUnitLabels: true,
		})
		appendStore := teststorage.New(t, func(opt *tsdb.Options) {
			opt.EnableMetadataWALRecords = true
		})

		var notified []*Alert
		mgr := NewManager(&ManagerOptions{
			Context:                 t.Context(),
			AppendableV2:            appendStore,
			Queryable:               schemaQueryStore,
			QueryFunc:               EngineQueryFunc(schemaEngine, schemaQueryStore),
			NotifyFunc:              func(_ context.Context, _ string, alerts ...*Alert) { notified = append(notified, alerts...) },
			Logger:                  promslog.NewNopLogger(),
			AppendMetadata:          true,
			EnableTypeAndUnitLabels: true,
			AutoRecordingMetadata:   true,
		})
		mgr.restored = true

		groups, errs := mgr.LoadGroups(time.Minute, labels.EmptyLabels(), "", nil, false, schemaRuleFile)
		require.Empty(t, errs)
		for _, g := range groups {
			g.Eval(t.Context(), evalTime)
			for _, r := range g.Rules() {
				require.NoError(t, r.LastError())
			}
		}
		require.Len(t, notified, 1)
		require.Equal(t, StateFiring, notified[0].State)
		prom_testutil.RequireEqual(t, labels.FromStrings(labels.AlertName, "HighRequests", "job", "api"), notified[0].Labels)

		q, err := appendStore.Querier(0, timestamp.FromTime(evalTime))
		require.NoError(t, err)
		wantLabelsByMetric := map[string]labels.Labels{
			"job:http_requests:rate5m": labels.FromStrings(
				model.MetricNameLabel, "job:http_requests:rate5m",
				model.MetricTypeLabel, "gauge",
				model.MetricUnitLabel, "requests_per_second",
				"job", "api",
			),
			"job:http_requests:unannotated_rate5m": labels.FromStrings(
				model.MetricNameLabel, "job:http_requests:unannotated_rate5m",
				model.MetricTypeLabel, "gauge",
				"job", "api",
			),
			"cluster:http_requests_total": labels.FromStrings(
				model.MetricNameLabel, "cluster:http_requests_total",
				model.MetricTypeLabel, "counter",
				model.MetricUnitLabel, "requests",
				"cluster", "prod",
				"job", "api",
			),
			"prod:http_request_duration_seconds_bucket": labels.FromStrings(
				model.MetricNameLabel, "prod:http_request_duration_seconds_bucket",
				model.MetricTypeLabel, "histogram",
				model.MetricUnitLabel, "seconds",
				"job", "api",
				"le", "+Inf",
			),
			"job:latency_seconds:sum": labels.FromStrings(
				model.MetricNameLabel, "job:latency_seconds:sum",
				model.MetricTypeLabel, "histogram",
				"job", "api",
			),
			"job:latency_seconds:rate5m": labels.FromStrings(
				model.MetricNameLabel, "job:latency_seconds:rate5m",
				model.MetricTypeLabel, "gaugehistogram",
				"job", "api",
			),
			alertMetricName: labels.FromStrings(
				model.MetricNameLabel, alertMetricName,
				model.MetricTypeLabel, "gauge",
				labels.AlertName, "HighRequests",
				alertStateLabel, "firing",
				"job", "api",
			),
			alertForStateMetricName: labels.FromStrings(
				model.MetricNameLabel, alertForStateMetricName,
				model.MetricTypeLabel, "gauge",
				labels.AlertName, "HighRequests",
				"job", "api",
			),
		}
		for metricName, wantLbls := range wantLabelsByMetric {
			ss := q.Select(t.Context(), false, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, metricName))
			require.True(t, ss.Next(), "expected series for %s", metricName)
			prom_testutil.RequireEqual(t, wantLbls, ss.At().Labels())
			require.False(t, ss.Next())
			require.NoError(t, ss.Err())
		}
		require.NoError(t, q.Close())

		walDir := filepath.Join(appendStore.Dir(), "wal")
		require.NoError(t, appendStore.DB.Close())
		got := readWALMetadataByMetricName(t, walDir)
		require.Equal(t, map[string]metadata.Metadata{
			"job:http_requests:rate5m": {
				Type: model.MetricTypeGauge,
				Unit: "requests_per_second",
				Help: "Per-job HTTP request rate.",
			},
			"job:http_requests:unannotated_rate5m": {
				Type: model.MetricTypeGauge,
			},
			"cluster:http_requests_total": {
				Type: model.MetricTypeCounter,
				Unit: "requests",
			},
			"prod:http_request_duration_seconds_bucket": {
				Type: model.MetricTypeHistogram,
				Unit: "seconds",
			},
			"job:latency_seconds:sum": {
				Type: model.MetricTypeHistogram,
			},
			"job:latency_seconds:rate5m": {
				Type: model.MetricTypeGaugeHistogram,
			},
			alertMetricName: {
				Type: model.MetricTypeGauge,
			},
			alertForStateMetricName: {
				Type: model.MetricTypeGauge,
			},
		}, got)
	})

	t.Run("storage=agent_and_staleness", func(t *testing.T) {
		agentDir := t.TempDir()
		agentOpts := agent.DefaultOptions()
		agentOpts.EnableMetadataWALRecords = true
		agentDB, err := agent.Open(promslog.NewNopLogger(), nil, nil, agentDir, agentOpts)
		require.NoError(t, err)
		recApp := teststorage.NewAppendable().Then(agentDB)

		var returnEmpty atomic.Bool
		baseQF := EngineQueryFunc(engine, queryStore)
		mgr := NewManager(&ManagerOptions{
			Context:      t.Context(),
			AppendableV2: recApp,
			Queryable:    queryStore,
			QueryFunc: func(ctx context.Context, q string, ts time.Time) (promql.Vector, error) {
				if returnEmpty.Load() {
					return nil, nil
				}
				return baseQF(ctx, q, ts)
			},
			NotifyFunc:            func(context.Context, string, ...*Alert) {},
			Logger:                promslog.NewNopLogger(),
			AppendMetadata:        true,
			AutoRecordingMetadata: true,
		})
		mgr.restored = true

		groups, errs := mgr.LoadGroups(time.Minute, labels.EmptyLabels(), "", nil, false, ruleFile)
		require.Empty(t, errs)
		for _, g := range groups {
			g.Eval(t.Context(), evalTime)
			for _, r := range g.Rules() {
				require.NoError(t, r.LastError())
			}
			// Trigger staleness markers on the next evaluation and verify every stale append preserves metadata.
			recApp.ResultReset()
			returnEmpty.Store(true)
			g.Eval(t.Context(), evalTime.Add(time.Minute))
			for _, r := range g.Rules() {
				require.NoError(t, r.LastError())
			}
		}

		staleSamples := recApp.ResultSamples()
		require.NotEmpty(t, staleSamples)
		gotStaleMeta := make(map[string]metadata.Metadata, len(staleSamples))
		for _, s := range staleSamples {
			require.True(t, s.IsStale())
			if !s.M.IsEmpty() {
				gotStaleMeta[s.L.Get(model.MetricNameLabel)] = s.M
			}
		}
		require.Equal(t, wantMetadata, gotStaleMeta)

		require.NoError(t, agentDB.Close())
		got := readWALMetadataByMetricName(t, filepath.Join(agentDir, "wal"))
		require.Equal(t, wantMetadata, got)
	})

	t.Run("reload_detects_metadata_changes", func(t *testing.T) {
		updatedYAML := `
groups:
- name: metadata_rules
  rules:
  - record: job:http_requests:rate5m
    expr: sum by (job) (rate(http_requests_total[5m]))
    metadata:
      help: Updated help text.
      unit: requests_per_second
  - record: cluster:http_requests_total
    expr: label_replace(http_requests_total, "cluster", "prod", "job", ".*")
  - record: job:latency_seconds:sum
    expr: sum by (job) (latency_seconds)
  - record: job:latency_seconds:rate5m
    expr: rate(latency_seconds[5m])
  - alert: HighRequests
    expr: http_requests_total > 0
`
		updatedFile := filepath.Join(t.TempDir(), "rules.yaml")
		require.NoError(t, os.WriteFile(updatedFile, []byte(ruleYAML), 0o600))

		mgr := NewManager(&ManagerOptions{
			Context: t.Context(),
			Logger:  promslog.NewNopLogger(),
		})
		g1, errs := mgr.LoadGroups(time.Minute, labels.EmptyLabels(), "", nil, false, updatedFile)
		require.Empty(t, errs)

		require.NoError(t, os.WriteFile(updatedFile, []byte(updatedYAML), 0o600))
		g2, errs := mgr.LoadGroups(time.Minute, labels.EmptyLabels(), "", nil, false, updatedFile)
		require.Empty(t, errs)

		key := GroupKey(updatedFile, "metadata_rules")
		require.False(t, g1[key].Equals(g2[key]), "Group.Equals must detect YAML metadata updates")
	})
}

func TestAlertingRuleSchemaLabelsAndRestoreForState(t *testing.T) {
	baseTime := time.Unix(1_700_000_000, 0).UTC()
	engine := promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
		MaxSamples:              1000,
		Timeout:                 10 * time.Second,
		EnableTypeAndUnitLabels: true,
	})
	expr, err := testParser.ParseExpr("http_requests_total > 0")
	require.NoError(t, err)

	seedInputCounter := func(t *testing.T, st *teststorage.TestStorage) {
		t.Helper()
		app := st.AppenderV2(t.Context())
		for step := range 5 {
			tsMs := timestamp.FromTime(baseTime.Add(time.Duration(step) * time.Minute))
			_, err := app.Append(
				0,
				labels.FromStrings(
					model.MetricNameLabel, "http_requests_total",
					model.MetricTypeLabel, "counter",
					model.MetricUnitLabel, "requests",
					"job", "api",
				),
				0,
				tsMs,
				float64((step+1)*10),
				nil,
				nil,
				storage.AOptions{},
			)
			require.NoError(t, err)
		}
		require.NoError(t, app.Commit())
	}

	t.Run("strips_schema_labels_from_alerts_and_restores_across_schema_labels", func(t *testing.T) {
		st := teststorage.New(t)
		seedInputCounter(t, st)

		// Seed a pre-fix ALERTS_FOR_STATE series carrying leaked __type__ and __unit__ labels at t=0.
		preFixApp := st.AppenderV2(t.Context())
		_, err := preFixApp.Append(
			0,
			labels.FromStrings(
				model.MetricNameLabel, alertForStateMetricName,
				model.MetricTypeLabel, "counter",
				model.MetricUnitLabel, "requests",
				labels.AlertName, "HighRequests",
				"job", "api",
				"severity", "critical",
			),
			0,
			timestamp.FromTime(baseTime),
			float64(baseTime.Unix()),
			nil,
			nil,
			storage.AOptions{},
		)
		require.NoError(t, err)
		require.NoError(t, preFixApp.Commit())

		opts := &ManagerOptions{
			Context:                 t.Context(),
			AppendableV2:            st,
			Queryable:               st,
			QueryFunc:               EngineQueryFunc(engine, st),
			NotifyFunc:              func(context.Context, string, ...*Alert) {},
			Logger:                  promslog.NewNopLogger(),
			EnableTypeAndUnitLabels: true,
			OutageTolerance:         30 * time.Minute,
			ForGracePeriod:          10 * time.Minute,
		}
		ruleLabels := labels.FromStrings(
			"severity", "critical",
			model.MetricTypeLabel, "counter",
			model.MetricUnitLabel, "bytes",
		)

		restoredRule := NewAlertingRule(
			"HighRequests",
			expr,
			15*time.Minute,
			0,
			ruleLabels,
			labels.FromStrings("summary", "{{ $labels.__name__ }} {{ $labels.__type__ }} {{ $labels.__unit__ }}"),
			labels.EmptyLabels(),
			"",
			false,
			promslog.NewNopLogger(),
		)
		restoredGroup := NewGroup(GroupOptions{
			Name:          "alert_schema",
			Interval:      time.Minute,
			Rules:         []Rule{restoredRule},
			ShouldRestore: true,
			Opts:          opts,
		})

		restoreTime := baseTime.Add(2 * time.Minute)
		restoredGroup.Eval(t.Context(), restoreTime.Add(-time.Minute))
		restoredGroup.Eval(t.Context(), restoreTime)
		restoredGroup.RestoreForState(restoreTime)
		require.True(t, restoredRule.Restored())

		alerts := restoredRule.ActiveAlerts()
		require.Len(t, alerts, 1)
		prom_testutil.RequireEqual(
			t,
			labels.FromStrings(labels.AlertName, "HighRequests", "job", "api", "severity", "critical"),
			alerts[0].Labels,
		)
		// Alert templates still see the input series's schema labels before stripping.
		prom_testutil.RequireEqual(
			t,
			labels.FromStrings("summary", "http_requests_total counter requests"),
			alerts[0].Annotations,
		)
		// Restored ActiveAt shifts by downDuration (restoreTime - baseTime = 2m) from baseTime.
		require.Equal(t, baseTime.Add(2*time.Minute), alerts[0].ActiveAt)

		// Subsequent evaluation writes ALERTS and ALERTS_FOR_STATE with gauge type and no leaked unit.
		evalTime := restoreTime.Add(time.Minute)
		restoredGroup.Eval(t.Context(), evalTime)

		q, err := st.Querier(timestamp.FromTime(evalTime), timestamp.FromTime(evalTime))
		require.NoError(t, err)
		defer func() { require.NoError(t, q.Close()) }()

		for _, metricName := range []string{alertMetricName, alertForStateMetricName} {
			ss := q.Select(t.Context(), false, nil, labels.MustNewMatcher(labels.MatchEqual, model.MetricNameLabel, metricName))
			require.True(t, ss.Next())
			require.Equal(t, string(model.MetricTypeGauge), ss.At().Labels().Get(model.MetricTypeLabel))
			require.Empty(t, ss.At().Labels().Get(model.MetricUnitLabel))
			require.False(t, ss.Next())
			require.NoError(t, ss.Err())
		}
	})

	t.Run("prefers_newest_for_state_sample_when_colliding_schema_series_exist", func(t *testing.T) {
		type seededSeries struct {
			lbls labels.Labels
			ts   time.Time
			val  float64
		}
		stale := math.Float64frombits(value.StaleNaN)
		restoredActiveAt := baseTime.Add(-20 * time.Minute)
		activeVal := float64(restoredActiveAt.Unix())
		restoreTime := baseTime.Add(2 * time.Minute)

		untypedLbls := labels.FromStrings(
			model.MetricNameLabel, alertForStateMetricName,
			labels.AlertName, "HighRequests",
			"job", "api",
		)
		typedGaugeLbls := labels.FromStrings(
			model.MetricNameLabel, alertForStateMetricName,
			model.MetricTypeLabel, "gauge",
			labels.AlertName, "HighRequests",
			"job", "api",
		)

		// QueryForStateSeries uses sortSeries=false, so teststorage returns series in
		// append order. Append the winning/older series in orders that would fail under
		// a naive last-series-wins overwrite or missing same-timestamp tie-breaker.
		for _, tc := range []struct {
			name         string
			series       []seededSeries
			wantActiveAt time.Time
		}{
			{
				name: "newer_stale_first_beats_older_active",
				series: []seededSeries{
					{lbls: typedGaugeLbls, ts: baseTime.Add(time.Minute), val: stale},
					{lbls: untypedLbls, ts: baseTime, val: activeVal},
				},
				wantActiveAt: restoreTime,
			},
			{
				name: "newer_active_first_beats_older_stale",
				series: []seededSeries{
					{lbls: typedGaugeLbls, ts: baseTime.Add(time.Minute), val: activeVal},
					{lbls: untypedLbls, ts: baseTime, val: stale},
				},
				wantActiveAt: restoredActiveAt,
			},
			{
				name: "same_timestamp_stale_first_loses_to_active",
				series: []seededSeries{
					{lbls: typedGaugeLbls, ts: baseTime.Add(time.Minute), val: stale},
					{lbls: untypedLbls, ts: baseTime.Add(time.Minute), val: activeVal},
				},
				wantActiveAt: restoredActiveAt,
			},
			{
				name: "same_timestamp_active_first_beats_stale",
				series: []seededSeries{
					{lbls: untypedLbls, ts: baseTime.Add(time.Minute), val: activeVal},
					{lbls: typedGaugeLbls, ts: baseTime.Add(time.Minute), val: stale},
				},
				wantActiveAt: restoredActiveAt,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st := teststorage.New(t)
				seedInputCounter(t, st)

				seedApp := st.AppenderV2(t.Context())
				for _, s := range tc.series {
					_, err := seedApp.Append(0, s.lbls, 0, timestamp.FromTime(s.ts), s.val, nil, nil, storage.AOptions{})
					require.NoError(t, err)
				}
				require.NoError(t, seedApp.Commit())

				opts := &ManagerOptions{
					Context:                 t.Context(),
					AppendableV2:            st,
					Queryable:               st,
					QueryFunc:               EngineQueryFunc(engine, st),
					NotifyFunc:              func(context.Context, string, ...*Alert) {},
					Logger:                  promslog.NewNopLogger(),
					EnableTypeAndUnitLabels: true,
					OutageTolerance:         30 * time.Minute,
					ForGracePeriod:          10 * time.Minute,
				}

				restoredRule := NewAlertingRule(
					"HighRequests",
					expr,
					15*time.Minute,
					0,
					labels.EmptyLabels(),
					labels.EmptyLabels(),
					labels.EmptyLabels(),
					"",
					false,
					promslog.NewNopLogger(),
				)
				restoredGroup := NewGroup(GroupOptions{
					Name:          "alert_schema",
					Interval:      time.Minute,
					Rules:         []Rule{restoredRule},
					ShouldRestore: true,
					Opts:          opts,
				})

				restoredGroup.Eval(t.Context(), restoreTime)
				restoredGroup.RestoreForState(restoreTime)
				require.True(t, restoredRule.Restored())

				alerts := restoredRule.ActiveAlerts()
				require.Len(t, alerts, 1)
				require.Equal(t, tc.wantActiveAt, alerts[0].ActiveAt)
			})
		}
	})

	t.Run("skips_restore_on_series_set_iteration_error", func(t *testing.T) {
		st := teststorage.New(t)
		seedInputCounter(t, st)

		restoreTime := baseTime.Add(2 * time.Minute)
		seedApp := st.AppenderV2(t.Context())
		_, err := seedApp.Append(
			0,
			labels.FromStrings(
				model.MetricNameLabel, alertForStateMetricName,
				labels.AlertName, "HighRequests",
				"job", "api",
			),
			0,
			timestamp.FromTime(baseTime),
			float64(baseTime.Add(-20*time.Minute).Unix()),
			nil,
			nil,
			storage.AOptions{},
		)
		require.NoError(t, err)
		require.NoError(t, seedApp.Commit())

		// Wrap the Queryable so Select returns a SeriesSet with Err()==nil initially,
		// yields the older active series, and then fails during iteration before a
		// newer series could be read.
		errQueryable := storage.QueryableFunc(func(mint, maxt int64) (storage.Querier, error) {
			q, err := st.Querier(mint, maxt)
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { require.NoError(t, q.Close()) })
			return &storage.MockQuerier{
				SelectMockFunction: func(sortSeries bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.SeriesSet {
					return &errAfterFirstSeriesSet{
						SeriesSet: q.Select(t.Context(), sortSeries, hints, matchers...),
						err:       errors.New("series set iteration failed"),
					}
				},
			}, nil
		})

		restoredRule := NewAlertingRule(
			"HighRequests",
			expr,
			15*time.Minute,
			0,
			labels.EmptyLabels(),
			labels.EmptyLabels(),
			labels.EmptyLabels(),
			"",
			false,
			promslog.NewNopLogger(),
		)
		restoredGroup := NewGroup(GroupOptions{
			Name:          "alert_schema",
			Interval:      time.Minute,
			Rules:         []Rule{restoredRule},
			ShouldRestore: true,
			Opts: &ManagerOptions{
				Context:                 t.Context(),
				AppendableV2:            st,
				Queryable:               errQueryable,
				QueryFunc:               EngineQueryFunc(engine, st),
				NotifyFunc:              func(context.Context, string, ...*Alert) {},
				Logger:                  promslog.NewNopLogger(),
				EnableTypeAndUnitLabels: true,
				OutageTolerance:         30 * time.Minute,
				ForGracePeriod:          10 * time.Minute,
			},
		})

		restoredGroup.Eval(t.Context(), restoreTime)
		restoredGroup.RestoreForState(restoreTime)
		require.True(t, restoredRule.Restored())

		// Restore must be skipped on iteration error rather than applying partial state.
		alerts := restoredRule.ActiveAlerts()
		require.Len(t, alerts, 1)
		require.Equal(t, restoreTime, alerts[0].ActiveAt)
	})
}

type errAfterFirstSeriesSet struct {
	storage.SeriesSet
	yielded bool
	failed  bool
	err     error
}

func (s *errAfterFirstSeriesSet) Next() bool {
	if s.yielded {
		s.failed = true
		return false
	}
	if s.SeriesSet.Next() {
		s.yielded = true
		return true
	}
	return false
}

func (s *errAfterFirstSeriesSet) Err() error {
	if s.failed {
		return s.err
	}
	return s.SeriesSet.Err()
}
