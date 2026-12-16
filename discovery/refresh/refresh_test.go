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

package refresh

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/targetgroup"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestRefresh(t *testing.T) {
	tg1 := []*targetgroup.Group{
		{
			Source: "tg",
			Targets: []model.LabelSet{
				{
					model.LabelName("t1"): model.LabelValue("v1"),
				},
				{
					model.LabelName("t2"): model.LabelValue("v2"),
				},
			},
			Labels: model.LabelSet{
				model.LabelName("l1"): model.LabelValue("lv1"),
			},
		},
	}
	tg2 := []*targetgroup.Group{
		{
			Source: "tg",
		},
	}

	var i int
	refresh := func(context.Context) ([]*targetgroup.Group, error) {
		i++
		switch i {
		case 1:
			return tg1, nil
		case 2:
			return tg2, nil
		}
		return nil, errors.New("some error")
	}
	interval := time.Millisecond

	metrics := discovery.NewRefreshMetrics(prometheus.NewRegistry())
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()

	d := NewDiscovery(
		Options{
			Logger:              nil,
			Mech:                "test",
			SetName:             "test-refresh",
			Interval:            interval,
			RefreshF:            refresh,
			MetricsInstantiator: metrics,
		},
	)

	ch := make(chan []*targetgroup.Group)
	ctx := t.Context()
	go d.Run(ctx, ch)

	tg := <-ch
	require.Equal(t, tg1, tg)

	tg = <-ch
	require.Equal(t, tg2, tg)

	tick := time.NewTicker(2 * interval)
	defer tick.Stop()
	select {
	case <-ch:
		require.FailNow(t, "Unexpected target group")
	case <-tick.C:
	}
}

func TestRefreshUpdateSetName(t *testing.T) {
	metrics := discovery.NewRefreshMetrics(prometheus.NewRegistry())
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()

	d := NewDiscovery(
		Options{
			Mech:     "test",
			SetName:  "old",
			Interval: time.Hour,
			RefreshF: func(context.Context) ([]*targetgroup.Group, error) {
				return nil, errors.New("some error")
			},
			MetricsInstantiator: metrics,
		},
	)
	d.UpdateSetName("new")

	_, err := d.refresh(t.Context())
	require.Error(t, err)
	require.Equal(t, 0.0, testutil.ToFloat64(metrics.Instantiate("test", "old").Failures))
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.Instantiate("test", "new").Failures))
}

func TestNonPositiveIntervalDoesNotPanic(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			metrics := discovery.NewRefreshMetrics(prometheus.NewRegistry())
			require.NoError(t, metrics.Register())
			defer metrics.Unregister()

			refreshed := 0
			var logs bytes.Buffer
			d := NewDiscovery(
				Options{
					Logger:   slog.New(slog.NewTextHandler(&logs, nil)),
					Mech:     "test",
					SetName:  "nonpositive",
					Interval: interval,
					RefreshF: func(context.Context) ([]*targetgroup.Group, error) {
						refreshed++
						return []*targetgroup.Group{{Source: "unexpected"}}, nil
					},
					MetricsInstantiator: metrics,
				},
			)
			ch := make(chan []*targetgroup.Group, 1)
			require.NotPanics(t, func() {
				d.Run(t.Context(), ch)
			})
			require.Zero(t, refreshed)
			select {
			case got, ok := <-ch:
				t.Fatalf("unexpected target update: %v (channel open: %v)", got, ok)
			default:
			}
			require.Contains(t, logs.String(), "Refresh interval must be positive")
			require.Contains(t, logs.String(), "used to crash the process")
			require.Contains(t, logs.String(), "targets delivered by the initial refresh stay frozen until a config reload")
			require.Contains(t, logs.String(), "the only signal is this error log")
			require.Contains(t, logs.String(), "interval="+interval.String())
			require.NotContains(t, logs.String(), "mech=")
		})
	}
}

func TestRunReturnsPromptlyForNonPositiveInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			metrics := discovery.NewRefreshMetrics(prometheus.NewRegistry())
			require.NoError(t, metrics.Register())
			defer metrics.Unregister()

			d := NewDiscovery(Options{
				Mech:     "test",
				SetName:  "nonpositive-return",
				Interval: interval,
				RefreshF: func(context.Context) ([]*targetgroup.Group, error) {
					return []*targetgroup.Group{{Source: "unexpected"}}, nil
				},
				MetricsInstantiator: metrics,
			})

			done := make(chan struct{})
			go func() {
				defer close(done)
				d.Run(t.Context(), make(chan []*targetgroup.Group, 1))
			}()

			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("Run did not return promptly for a non-positive refresh interval")
			}
		})
	}
}

func TestInitialRefreshErrorIsLoggedAndRetried(t *testing.T) {
	metrics := discovery.NewRefreshMetrics(prometheus.NewRegistry())
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var logs bytes.Buffer
	refreshed := 0
	d := NewDiscovery(Options{
		Logger:   slog.New(slog.NewTextHandler(&logs, nil)),
		Mech:     "test",
		SetName:  "initial-error",
		Interval: time.Millisecond,
		RefreshF: func(context.Context) ([]*targetgroup.Group, error) {
			refreshed++
			if refreshed == 1 {
				return nil, errors.New("initial refresh failed")
			}
			cancel()
			return []*targetgroup.Group{{Source: "retried"}}, nil
		},
		MetricsInstantiator: metrics,
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx, make(chan []*targetgroup.Group, 1))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not stop after retrying")
	}
	require.Equal(t, 2, refreshed)
	require.Contains(t, logs.String(), "Unable to refresh target groups")
	require.Contains(t, logs.String(), "initial refresh failed")
}
