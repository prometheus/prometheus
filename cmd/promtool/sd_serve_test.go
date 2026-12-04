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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/file"
	discoveryhttp "github.com/prometheus/prometheus/discovery/http"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/discovery/vultr"
	"github.com/prometheus/prometheus/model/relabel"
)

type channelSDConfig struct {
	name string
	ch   <-chan []*targetgroup.Group
}

func (c *channelSDConfig) Name() string { return c.name }

func (c *channelSDConfig) NewDiscoverer(discovery.DiscovererOptions) (discovery.Discoverer, error) {
	return &channelDiscoverer{ch: c.ch}, nil
}

func (*channelSDConfig) NewDiscovererMetrics(prometheus.Registerer, discovery.RefreshMetricsInstantiator) discovery.DiscovererMetrics {
	return &discovery.NoopDiscovererMetrics{}
}

type setNameDiscoverer struct {
	setName string
}

func (*setNameDiscoverer) Run(ctx context.Context, _ chan<- []*targetgroup.Group) {
	<-ctx.Done()
}

func (d *setNameDiscoverer) UpdateSetName(name string) {
	d.setName = name
}

type channelDiscoverer struct {
	ch <-chan []*targetgroup.Group
}

func (d *channelDiscoverer) Run(ctx context.Context, up chan<- []*targetgroup.Group) {
	for {
		select {
		case <-ctx.Done():
			return
		case tgs, ok := <-d.ch:
			if !ok {
				return
			}
			select {
			case up <- tgs:
			case <-ctx.Done():
				return
			}
		}
	}
}

func TestSDServerEndpointsAndResponses(t *testing.T) {
	t.Parallel()

	keepReg, err := relabel.NewRegexp("prod")
	require.NoError(t, err)
	replaceReg, err := relabel.NewRegexp("(.*)")
	require.NoError(t, err)

	snap := sdConfigSnapshot{
		scrapeConfigs: []*config.ScrapeConfig{
			{
				JobName:        "vultr-prod",
				ScrapeInterval: model.Duration(1 * time.Minute),
				ScrapeTimeout:  model.Duration(10 * time.Second),
				MetricsPath:    "/metrics",
				Scheme:         "http",
				Params:         url.Values{"module": []string{"http_2xx"}},
				ServiceDiscoveryConfigs: discovery.Configs{
					&vultr.SDConfig{Port: 9100},
					&vultr.SDConfig{Port: 9101},
				},
				RelabelConfigs: []*relabel.Config{
					{
						SourceLabels:         model.LabelNames{"__meta_vultr_instance_region"},
						Action:               relabel.Replace,
						TargetLabel:          "region",
						Regex:                replaceReg,
						Replacement:          "$1",
						NameValidationScheme: model.UTF8Validation,
					},
					{
						SourceLabels:         model.LabelNames{"__meta_vultr_instance_id"},
						Action:               relabel.Replace,
						TargetLabel:          "__metrics_path__",
						Regex:                replaceReg,
						Replacement:          "/probe/$1",
						NameValidationScheme: model.UTF8Validation,
					},
					{
						SourceLabels:         model.LabelNames{"env"},
						Action:               relabel.Keep,
						Regex:                keepReg,
						NameValidationScheme: model.UTF8Validation,
					},
				},
			},
			{
				JobName:        "team/static&ops",
				ScrapeInterval: model.Duration(30 * time.Second),
				ScrapeTimeout:  model.Duration(5 * time.Second),
				MetricsPath:    "/metrics",
				Scheme:         "http",
				ServiceDiscoveryConfigs: discovery.Configs{
					discovery.StaticConfig{
						{
							Targets: []model.LabelSet{
								{model.AddressLabel: "10.0.0.1:9100"},
							},
						},
					},
					&vultr.SDConfig{Port: 80},
				},
			},
		},
		alertmanagerConfigs: config.AlertmanagerConfigs{
			{
				Scheme:     "http",
				APIVersion: config.AlertmanagerAPIVersionV2,
				ServiceDiscoveryConfigs: discovery.Configs{
					discovery.StaticConfig{
						{
							Targets: []model.LabelSet{
								{model.AddressLabel: "10.9.0.1:9093"},
							},
						},
					},
				},
				RelabelConfigs: []*relabel.Config{
					{
						SourceLabels:         model.LabelNames{"__meta_am_cluster"},
						Action:               relabel.Replace,
						TargetLabel:          "cluster",
						Regex:                replaceReg,
						Replacement:          "$1",
						NameValidationScheme: model.UTF8Validation,
					},
				},
			},
		},
	}

	updates := map[string][]*targetgroup.Group{
		"job/vultr-prod/0": {
			{
				Source: "Vultr",
				Labels: model.LabelSet{
					"env": "prod",
				},
				Targets: []model.LabelSet{
					{
						model.AddressLabel:             "192.0.2.1:9100",
						"__meta_vultr_instance_id":     "inst-1",
						"__meta_vultr_instance_region": "ewr",
					},
					{
						model.AddressLabel:             "192.0.2.2:9100",
						"__meta_vultr_instance_id":     "inst-2",
						"__meta_vultr_instance_region": "ams",
						"env":                          "staging",
					},
				},
			},
		},
		"job/vultr-prod/1": {},
		"job/team/static&ops/0": {
			{
				Source: "0",
				Labels: model.LabelSet{
					"team": "infra",
				},
				Targets: []model.LabelSet{
					{model.AddressLabel: "10.0.0.2:9100"},
					{model.AddressLabel: "10.0.0.1:9100"},
				},
			},
		},
		"job/team/static&ops/1": {
			{
				Source: "Vultr",
				Targets: []model.LabelSet{
					{
						model.AddressLabel:         "198.51.100.1:80",
						"__meta_vultr_instance_id": "inst-3",
					},
				},
			},
		},
		"alertmanager/0/0": {
			{
				Source: "0",
				Labels: model.LabelSet{
					"__meta_am_cluster": "eu-west",
					"role":              "alertmanager",
				},
				Targets: []model.LabelSet{
					{model.AddressLabel: "10.9.0.1:9093"},
				},
			},
		},
	}

	t.Run("raw mode returns 503 before sync and serves jobs and alertmanagers separately", func(t *testing.T) {
		t.Parallel()

		srv := newSDServer(snap, false, nil, nil, promslog.NewNopLogger())
		require.Equal(t, []string{
			"/jobs/targets.json",
			"/jobs/vultr-prod/targets.json",
			"/jobs/team%2Fstatic&ops/targets.json",
			"/alertmanagers/targets.json",
			"/alertmanagers/0/targets.json",
		}, srv.endpointPaths())

		// Before any update, registered endpoints return 503 so HTTP-SD clients keep cached targets.
		for _, p := range []string{
			"/jobs/targets.json",
			"/jobs/vultr-prod/targets.json",
			"/jobs/team%2Fstatic&ops/targets.json",
			"/alertmanagers/targets.json",
			"/alertmanagers/0/targets.json",
		} {
			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, http.NoBody))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, p)
		}

		// Partial sync: only job/vultr-prod/0 and job/vultr-prod/1 report -> /jobs/vultr-prod/targets.json
		// becomes 200 while /jobs/targets.json and /alertmanagers/targets.json stay 503.
		srv.update(map[string][]*targetgroup.Group{
			"job/vultr-prod/0": updates["job/vultr-prod/0"],
			"job/vultr-prod/1": updates["job/vultr-prod/1"],
		})
		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/vultr-prod/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)

		for _, p := range []string{"/jobs/targets.json", "/jobs/team%2Fstatic&ops/targets.json", "/alertmanagers/targets.json"} {
			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, http.NoBody))
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, p)
		}

		// Unknown endpoints return 404.
		for _, p := range []string{"/targets.json", "/vultr/0/targets.json", "/jobs/missing/targets.json", "/alertmanagers/9/targets.json"} {
			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, http.NoBody))
			require.Equal(t, http.StatusNotFound, rec.Code, p)
		}

		// Index page lists all endpoints and properly HTML-escapes '&' in href attributes.
		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "/jobs/targets.json")
		require.Contains(t, rec.Body.String(), "/jobs/vultr-prod/targets.json")
		require.Contains(t, rec.Body.String(), `href="/jobs/team%2Fstatic&amp;ops/targets.json"`)
		require.Contains(t, rec.Body.String(), "/alertmanagers/targets.json")
		require.Contains(t, rec.Body.String(), "/alertmanagers/0/targets.json")

		// Full sync.
		srv.update(updates)

		cases := []struct {
			path     string
			expected []httpSDTargetGroup
		}{
			{
				path: "/jobs/vultr-prod/targets.json",
				expected: []httpSDTargetGroup{
					{
						Targets: []string{"192.0.2.1:9100"},
						Labels: map[string]string{
							"__meta_vultr_instance_id":     "inst-1",
							"__meta_vultr_instance_region": "ewr",
							"env":                          "prod",
						},
					},
					{
						Targets: []string{"192.0.2.2:9100"},
						Labels: map[string]string{
							"__meta_vultr_instance_id":     "inst-2",
							"__meta_vultr_instance_region": "ams",
							"env":                          "staging",
						},
					},
				},
			},
			{
				path: "/jobs/team%2Fstatic&ops/targets.json",
				expected: []httpSDTargetGroup{
					{
						Targets: []string{"198.51.100.1:80"},
						Labels: map[string]string{
							"__meta_vultr_instance_id": "inst-3",
						},
					},
					{
						Targets: []string{"10.0.0.1:9100", "10.0.0.2:9100"},
						Labels: map[string]string{
							"team": "infra",
						},
					},
				},
			},
			{
				// Consolidated /jobs/targets.json contains scrape targets only (no alertmanager push endpoints).
				path: "/jobs/targets.json",
				expected: []httpSDTargetGroup{
					{
						Targets: []string{"192.0.2.1:9100"},
						Labels: map[string]string{
							"__meta_vultr_instance_id":     "inst-1",
							"__meta_vultr_instance_region": "ewr",
							"env":                          "prod",
						},
					},
					{
						Targets: []string{"192.0.2.2:9100"},
						Labels: map[string]string{
							"__meta_vultr_instance_id":     "inst-2",
							"__meta_vultr_instance_region": "ams",
							"env":                          "staging",
						},
					},
					{
						Targets: []string{"198.51.100.1:80"},
						Labels: map[string]string{
							"__meta_vultr_instance_id": "inst-3",
						},
					},
					{
						Targets: []string{"10.0.0.1:9100", "10.0.0.2:9100"},
						Labels: map[string]string{
							"team": "infra",
						},
					},
				},
			},
			{
				path: "/alertmanagers/targets.json",
				expected: []httpSDTargetGroup{
					{
						Targets: []string{"10.9.0.1:9093"},
						Labels: map[string]string{
							"__meta_am_cluster": "eu-west",
							"role":              "alertmanager",
						},
					},
				},
			},
			{
				path: "/alertmanagers/0/targets.json",
				expected: []httpSDTargetGroup{
					{
						Targets: []string{"10.9.0.1:9093"},
						Labels: map[string]string{
							"__meta_am_cluster": "eu-west",
							"role":              "alertmanager",
						},
					},
				},
			},
		}

		for _, tc := range cases {
			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, http.NoBody))
			require.Equal(t, http.StatusOK, rec.Code, tc.path)
			require.Equal(t, "application/json", rec.Header().Get("Content-Type"), tc.path)

			var got []httpSDTargetGroup
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got), tc.path)
			require.ElementsMatch(t, tc.expected, got, tc.path)
		}
	})

	t.Run("job names with commas and semicolons work literal or percent-encoded", func(t *testing.T) {
		t.Parallel()

		specialSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName: "a,b;c",
					ServiceDiscoveryConfigs: discovery.Configs{
						discovery.StaticConfig{
							{
								Source:  "0",
								Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.5:9100"}},
							},
						},
					},
				},
			},
		}

		srv := newSDServer(specialSnap, false, nil, nil, promslog.NewNopLogger())
		srv.update(map[string][]*targetgroup.Group{
			"job/a,b;c/0": {
				{
					Source:  "0",
					Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.5:9100"}},
				},
			},
		})

		for _, p := range []string{"/jobs/a,b;c/targets.json", "/jobs/a%2Cb%3Bc/targets.json"} {
			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, http.NoBody))
			require.Equal(t, http.StatusOK, rec.Code, p)
			require.JSONEq(t, `[{"targets":["10.0.0.5:9100"]}]`, rec.Body.String(), p)
		}
	})

	t.Run("relabel strips all default labels injected by PopulateLabels on a bare target", func(t *testing.T) {
		t.Parallel()

		bareCfg := config.DefaultScrapeConfig
		bareCfg.JobName = "bare"
		bareCfg.ScrapeInterval = model.Duration(time.Minute)
		bareCfg.ScrapeTimeout = model.Duration(10 * time.Second)
		bareCfg.Params = url.Values{"module": []string{"http_2xx"}}
		bareCfg.ServiceDiscoveryConfigs = discovery.Configs{
			discovery.StaticConfig{
				{
					Source:  "0",
					Targets: []model.LabelSet{{model.AddressLabel: "127.0.0.1:9100"}},
				},
			},
		}

		srv := newSDServer(sdConfigSnapshot{scrapeConfigs: []*config.ScrapeConfig{&bareCfg}}, true, nil, nil, promslog.NewNopLogger())
		srv.update(map[string][]*targetgroup.Group{
			"job/bare/0": {
				{
					Source:  "0",
					Targets: []model.LabelSet{{model.AddressLabel: "127.0.0.1:9100"}},
				},
			},
		})

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/bare/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)

		var got []httpSDTargetGroup
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, []httpSDTargetGroup{
			{
				Targets: []string{"127.0.0.1:9100"},
			},
		}, got)
	})

	t.Run("trackingDiscoverer forwards UpdateSetName", func(t *testing.T) {
		t.Parallel()

		inner := &setNameDiscoverer{}
		td := &trackingDiscoverer{Discoverer: inner}
		var updater interface{ UpdateSetName(string) } = td
		updater.UpdateSetName("job/renamed/0")
		require.Equal(t, "job/renamed/0", inner.setName)
	})

	t.Run("empty config immediately serves 200 [] on /jobs/targets.json and /alertmanagers/targets.json", func(t *testing.T) {
		t.Parallel()

		srv := newSDServer(sdConfigSnapshot{}, false, nil, nil, promslog.NewNopLogger())
		for _, p := range []string{"/jobs/targets.json", "/alertmanagers/targets.json"} {
			rec := httptest.NewRecorder()
			srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, http.NoBody))
			require.Equal(t, http.StatusOK, rec.Code, p)
			require.JSONEq(t, "[]", rec.Body.String(), p)
		}
	})

	t.Run("relabel mode applies relabel_configs without leaking defaults for jobs and alertmanagers", func(t *testing.T) {
		t.Parallel()

		srv := newSDServer(snap, true, nil, nil, promslog.NewNopLogger())
		srv.update(updates)

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/vultr-prod/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)

		var got []httpSDTargetGroup
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Equal(t, []httpSDTargetGroup{
			{
				Targets: []string{"192.0.2.1:9100"},
				Labels: map[string]string{
					"env":              "prod",
					"region":           "ewr",
					"__metrics_path__": "/probe/inst-1",
				},
			},
		}, got)

		// Alertmanager relabeling applies relabel_configs, drops __meta_*, and strips unmodified __scheme__/__alerts_path__.
		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/alertmanagers/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)

		var gotAM []httpSDTargetGroup
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotAM))
		require.Equal(t, []httpSDTargetGroup{
			{
				Targets: []string{"10.9.0.1:9093"},
				Labels: map[string]string{
					"cluster": "eu-west",
					"role":    "alertmanager",
				},
			},
		}, gotAM)
	})
}

func TestRunSDServerReadinessTransitions(t *testing.T) {
	t.Parallel()

	chA := make(chan []*targetgroup.Group, 2)
	chB := make(chan []*targetgroup.Group, 2)

	snap := sdConfigSnapshot{
		scrapeConfigs: []*config.ScrapeConfig{
			{
				JobName:        "job-a",
				ScrapeInterval: model.Duration(1 * time.Minute),
				ScrapeTimeout:  model.Duration(10 * time.Second),
				ServiceDiscoveryConfigs: discovery.Configs{
					&channelSDConfig{name: "alpha", ch: chA},
				},
			},
			{
				JobName:        "job-b",
				ScrapeInterval: model.Duration(1 * time.Minute),
				ScrapeTimeout:  model.Duration(10 * time.Second),
				ServiceDiscoveryConfigs: discovery.Configs{
					&channelSDConfig{name: "beta", ch: chB},
				},
			},
		},
	}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	baseURL := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runSDServer(ctx, ln, snap, nil, nil, "", false, false, promslog.NewNopLogger(), discovery.Updatert(10*time.Millisecond))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-errCh)
	}()

	getStatus := func(p string) (int, string) {
		resp, err := http.Get(baseURL + p)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(b)
	}

	// Wait past initial Manager.ApplyConfig sync: both providers have not reported yet, so all job endpoints stay 503.
	time.Sleep(150 * time.Millisecond)
	code, _ := getStatus("/jobs/targets.json")
	require.Equal(t, http.StatusServiceUnavailable, code)
	code, _ = getStatus("/jobs/job-a/targets.json")
	require.Equal(t, http.StatusServiceUnavailable, code)
	code, _ = getStatus("/jobs/job-b/targets.json")
	require.Equal(t, http.StatusServiceUnavailable, code)

	// /metrics is immediately available even before SD sync completes.
	code, metricsBody := getStatus("/metrics")
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, metricsBody, "prometheus_sd_")

	// Provider B reports genuinely empty target list -> /jobs/job-b/targets.json becomes 200 [], while /jobs/targets.json stays 503.
	chB <- []*targetgroup.Group{}
	require.Eventually(t, func() bool {
		c, body := getStatus("/jobs/job-b/targets.json")
		return c == http.StatusOK && body == "[]"
	}, 3*time.Second, 20*time.Millisecond)
	code, _ = getStatus("/jobs/targets.json")
	require.Equal(t, http.StatusServiceUnavailable, code)

	// Provider A reports a target -> /jobs/job-a/targets.json and /jobs/targets.json both become 200.
	chA <- []*targetgroup.Group{{
		Source:  "s1",
		Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
	}}
	require.Eventually(t, func() bool {
		c, _ := getStatus("/jobs/targets.json")
		return c == http.StatusOK
	}, 3*time.Second, 20*time.Millisecond)

	// Provider A later drops all targets -> endpoints remain 200 [] (never revert to 503).
	chA <- []*targetgroup.Group{{Source: "s1"}}
	require.Eventually(t, func() bool {
		c, body := getStatus("/jobs/targets.json")
		return c == http.StatusOK && body == "[]"
	}, 3*time.Second, 20*time.Millisecond)
}

func TestRunSDServerReload(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		applyRelabel bool
		expectedKeep string
	}{
		{
			name:         "raw mode",
			applyRelabel: false,
			expectedKeep: `[{"targets":["10.0.0.9:9100"],"labels":{"__meta_env":"prod"}}]`,
		},
		{
			name:         "relabel mode",
			applyRelabel: true,
			expectedKeep: `[{"targets":["10.0.0.9:9100"],"labels":{"env":"prod"}}]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Build a fresh ScrapeConfig (with a freshly compiled regexp, matching config.LoadFile)
			// on every call so carry-over does not rely on pointer identity.
			makeKeepJob := func() *config.ScrapeConfig {
				reg, err := relabel.NewRegexp("(.*)")
				require.NoError(t, err)
				return &config.ScrapeConfig{
					JobName:        "job-keep",
					ScrapeInterval: model.Duration(1 * time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					MetricsPath:    "/metrics",
					Scheme:         "http",
					ServiceDiscoveryConfigs: discovery.Configs{
						discovery.StaticConfig{
							{
								Source:  "0",
								Labels:  model.LabelSet{"__meta_env": "prod"},
								Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.9:9100"}},
							},
						},
					},
					RelabelConfigs: []*relabel.Config{
						{
							SourceLabels:         model.LabelNames{"__meta_env"},
							Action:               relabel.Replace,
							TargetLabel:          "env",
							Regex:                reg,
							Replacement:          "$1",
							NameValidationScheme: model.UTF8Validation,
						},
					},
				}
			}

			makeInitialSnap := func() sdConfigSnapshot {
				return sdConfigSnapshot{
					scrapeConfigs: []*config.ScrapeConfig{
						makeKeepJob(),
						{
							JobName:        "job-a",
							ScrapeInterval: model.Duration(1 * time.Minute),
							ScrapeTimeout:  model.Duration(10 * time.Second),
							MetricsPath:    "/metrics",
							Scheme:         "http",
							ServiceDiscoveryConfigs: discovery.Configs{
								discovery.StaticConfig{
									{
										Source:  "0",
										Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
									},
								},
							},
						},
					},
				}
			}

			reloadedSnap := sdConfigSnapshot{
				scrapeConfigs: []*config.ScrapeConfig{
					makeKeepJob(),
					{
						JobName:        "job-b",
						ScrapeInterval: model.Duration(1 * time.Minute),
						ScrapeTimeout:  model.Duration(10 * time.Second),
						MetricsPath:    "/metrics",
						Scheme:         "http",
						ServiceDiscoveryConfigs: discovery.Configs{
							discovery.StaticConfig{
								{
									Source:  "0",
									Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.2:9100"}},
								},
							},
						},
					},
				},
				alertmanagerConfigs: config.AlertmanagerConfigs{
					{
						Scheme:     "http",
						APIVersion: config.AlertmanagerAPIVersionV2,
						ServiceDiscoveryConfigs: discovery.Configs{
							discovery.StaticConfig{
								{
									Source:  "0",
									Targets: []model.LabelSet{{model.AddressLabel: "10.9.0.1:9093"}},
								},
							},
						},
					},
				},
			}

			var reloadStep atomic.Int32
			reloadCh := make(chan struct{}, 1)
			reloadFn := func() (sdConfigSnapshot, error) {
				switch reloadStep.Inc() {
				case 1:
					return sdConfigSnapshot{}, errors.New("simulated invalid config")
				case 2:
					// No-op reload with freshly constructed configs: every view and /-/ready must stay 200.
					return makeInitialSnap(), nil
				default:
					return reloadedSnap, nil
				}
			}

			ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			baseURL := "http://" + ln.Addr().String()

			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() {
				errCh <- runSDServer(ctx, ln, makeInitialSnap(), reloadCh, reloadFn, "", false, tc.applyRelabel, promslog.NewNopLogger(), discovery.Updatert(200*time.Millisecond))
			}()
			defer func() {
				cancel()
				require.NoError(t, <-errCh)
			}()

			getBody := func(p string) (int, string) {
				resp, err := http.Get(baseURL + p)
				require.NoError(t, err)
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				return resp.StatusCode, string(b)
			}

			// Wait for initial sync of job-keep and job-a.
			require.Eventually(t, func() bool {
				c1, b1 := getBody("/jobs/job-keep/targets.json")
				c2, b2 := getBody("/jobs/job-a/targets.json")
				return c1 == http.StatusOK && b1 == tc.expectedKeep &&
					c2 == http.StatusOK && b2 == `[{"targets":["10.0.0.1:9100"]}]`
			}, 3*time.Second, 20*time.Millisecond)

			// Poll the unchanged job continuously across all reloads to verify it never flickers to 503.
			pollCtx, pollCancel := context.WithCancel(context.Background())
			var keepNon200 atomic.Int32
			pollDone := make(chan struct{})
			go func() {
				defer close(pollDone)
				for pollCtx.Err() == nil {
					resp, err := http.Get(baseURL + "/jobs/job-keep/targets.json")
					if err != nil {
						continue
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						keepNon200.Inc()
					}
					time.Sleep(5 * time.Millisecond)
				}
			}()

			// First reload fails: existing job-a config stays active and healthy.
			reloadCh <- struct{}{}
			require.Eventually(t, func() bool {
				return reloadStep.Load() == 1
			}, 3*time.Second, 10*time.Millisecond)
			code, body := getBody("/jobs/job-a/targets.json")
			require.Equal(t, http.StatusOK, code)
			require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, body)

			// Second reload is a no-op with freshly built ScrapeConfigs: /-/ready and /jobs/targets.json stay 200.
			reloadCh <- struct{}{}
			require.Eventually(t, func() bool {
				return reloadStep.Load() == 2
			}, 3*time.Second, 10*time.Millisecond)
			code, _ = getBody("/-/ready")
			require.Equal(t, http.StatusOK, code)
			code, _ = getBody("/jobs/targets.json")
			require.Equal(t, http.StatusOK, code)

			// Third reload changes jobs: job-a disappears (404), job-b and alertmanagers appear.
			reloadCh <- struct{}{}
			require.Eventually(t, func() bool {
				c, b := getBody("/jobs/job-b/targets.json")
				return c == http.StatusOK && b == `[{"targets":["10.0.0.2:9100"]}]`
			}, 3*time.Second, 20*time.Millisecond)

			code, _ = getBody("/jobs/job-a/targets.json")
			require.Equal(t, http.StatusNotFound, code)

			require.Eventually(t, func() bool {
				c, b := getBody("/alertmanagers/targets.json")
				return c == http.StatusOK && b == `[{"targets":["10.9.0.1:9093"]}]`
			}, 3*time.Second, 20*time.Millisecond)

			pollCancel()
			<-pollDone
			require.Zero(t, keepNon200.Load(), "unchanged job should not return non-200 during reload")
		})
	}
}

func TestRunSDServerWithHTTPSDClient(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	sdFile := filepath.Join(tmpDir, "targets.json")
	require.NoError(t, os.WriteFile(sdFile, []byte(`[
		{"targets": ["10.1.0.1:9100", "10.1.0.2:9100"], "labels": {"__meta_source": "file-initial"}}
	]`), 0o600))

	snap := sdConfigSnapshot{
		scrapeConfigs: []*config.ScrapeConfig{
			{
				JobName:        "static-job",
				ScrapeInterval: model.Duration(1 * time.Minute),
				ScrapeTimeout:  model.Duration(10 * time.Second),
				ServiceDiscoveryConfigs: discovery.Configs{
					discovery.StaticConfig{
						{
							Source: "0",
							Targets: []model.LabelSet{
								{model.AddressLabel: "127.0.0.1:9090"},
							},
							Labels: model.LabelSet{
								"role": "prometheus",
							},
						},
					},
				},
			},
			{
				JobName:        "file-job",
				ScrapeInterval: model.Duration(1 * time.Minute),
				ScrapeTimeout:  model.Duration(10 * time.Second),
				ServiceDiscoveryConfigs: discovery.Configs{
					&file.SDConfig{
						Files:           []string{sdFile},
						RefreshInterval: model.Duration(50 * time.Millisecond),
					},
				},
			},
		},
		alertmanagerConfigs: config.AlertmanagerConfigs{
			{
				Scheme:     "http",
				APIVersion: config.AlertmanagerAPIVersionV2,
				ServiceDiscoveryConfigs: discovery.Configs{
					discovery.StaticConfig{
						{
							Source:  "0",
							Targets: []model.LabelSet{{model.AddressLabel: "127.0.0.1:9093"}},
						},
					},
				},
			},
		},
	}

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	baseURL := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runSDServer(ctx, ln, snap, nil, nil, "", false, false, promslog.NewNopLogger(), discovery.Updatert(10*time.Millisecond))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-errCh)
	}()

	// Verify Prometheus's own HTTP-SD client can discover targets from jobs and alertmanagers endpoints.
	fetchWithHTTPSD := func(endpoint string) ([]*targetgroup.Group, error) {
		reg := prometheus.NewRegistry()
		rm := discovery.NewRefreshMetrics(reg)
		sdCfg := discoveryhttp.DefaultSDConfig
		sdCfg.URL = baseURL + endpoint
		metrics := sdCfg.NewDiscovererMetrics(reg, rm)
		if err := metrics.Register(); err != nil {
			return nil, err
		}
		defer metrics.Unregister()
		defer rm.Unregister()

		d, err := discoveryhttp.NewDiscovery(&sdCfg, discovery.DiscovererOptions{
			Logger:  promslog.NewNopLogger(),
			Metrics: metrics,
		})
		if err != nil {
			return nil, err
		}
		return d.Refresh(context.Background())
	}

	require.Eventually(t, func() bool {
		tgs, err := fetchWithHTTPSD("/jobs/targets.json")
		if err != nil {
			return false
		}
		totalTargets := 0
		for _, tg := range tgs {
			totalTargets += len(tg.Targets)
		}
		return totalTargets == 3
	}, 5*time.Second, 25*time.Millisecond)

	staticTGs, err := fetchWithHTTPSD("/jobs/static-job/targets.json")
	require.NoError(t, err)
	require.Len(t, staticTGs, 1)
	require.Equal(t, []model.LabelSet{{model.AddressLabel: "127.0.0.1:9090"}}, staticTGs[0].Targets)
	require.Equal(t, model.LabelValue("prometheus"), staticTGs[0].Labels["role"])

	amTGs, err := fetchWithHTTPSD("/alertmanagers/targets.json")
	require.NoError(t, err)
	require.Len(t, amTGs, 1)
	require.Equal(t, []model.LabelSet{{model.AddressLabel: "127.0.0.1:9093"}}, amTGs[0].Targets)

	fileTGs, err := fetchWithHTTPSD("/jobs/file-job/targets.json")
	require.NoError(t, err)
	require.Len(t, fileTGs, 1)
	require.Equal(t, []model.LabelSet{
		{model.AddressLabel: "10.1.0.1:9100"},
		{model.AddressLabel: "10.1.0.2:9100"},
	}, fileTGs[0].Targets)
	require.Equal(t, model.LabelValue("file-initial"), fileTGs[0].Labels["__meta_source"])

	// Update file_sd targets and verify live propagation to /jobs/file-job/targets.json and /jobs/targets.json.
	require.NoError(t, os.WriteFile(sdFile, []byte(`[
		{"targets": ["10.2.0.1:9100"], "labels": {"__meta_source": "file-updated"}}
	]`), 0o600))

	require.Eventually(t, func() bool {
		tgs, err := fetchWithHTTPSD("/jobs/file-job/targets.json")
		if err != nil || len(tgs) != 1 || len(tgs[0].Targets) != 1 {
			return false
		}
		return tgs[0].Targets[0][model.AddressLabel] == "10.2.0.1:9100" &&
			tgs[0].Labels["__meta_source"] == "file-updated"
	}, 5*time.Second, 25*time.Millisecond)

	// Verify consolidated /jobs/targets.json reflects the updated file_sd target.
	resp, err := http.Get(baseURL + "/jobs/targets.json")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var consolidated []httpSDTargetGroup
	require.NoError(t, json.Unmarshal(body, &consolidated))
	require.ElementsMatch(t, []httpSDTargetGroup{
		{
			Targets: []string{"127.0.0.1:9090"},
			Labels:  map[string]string{"role": "prometheus"},
		},
		{
			Targets: []string{"10.2.0.1:9100"},
			Labels: map[string]string{
				"__meta_filepath": sdFile,
				"__meta_source":   "file-updated",
			},
		},
	}, consolidated)
}

func TestRunSDServerWithWebConfig(t *testing.T) {
	t.Parallel()

	webCfgPath := filepath.Join(t.TempDir(), "web.yml")
	// bcrypt hash of "dave123" from exporter-toolkit test fixtures.
	require.NoError(t, os.WriteFile(webCfgPath, []byte(`
basic_auth_users:
  dave: "$2y$10$2UXri9cIDdgeKjBo4Rlpx.U3ZLDV8X1IxKmsfOvhcM5oXQt/mLmXq"
`), 0o600))

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	baseURL := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runSDServer(ctx, ln, sdConfigSnapshot{}, nil, nil, webCfgPath, false, false, promslog.NewNopLogger())
	}()
	defer func() {
		cancel()
		require.NoError(t, <-errCh)
	}()

	// Unauthenticated requests are rejected with 401 by exporter-toolkit.
	require.Eventually(t, func() bool {
		resp, err := http.Get(baseURL + "/jobs/targets.json")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusUnauthorized
	}, 3*time.Second, 20*time.Millisecond)

	// Wrong credentials are rejected with 401.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/jobs/targets.json", http.NoBody)
	require.NoError(t, err)
	req.SetBasicAuth("dave", "wrong")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// Valid credentials succeed with 200 [].
	req, err = http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/jobs/targets.json", http.NoBody)
	require.NoError(t, err)
	req.SetBasicAuth("dave", "dave123")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, "[]", string(body))
}

func TestRunSDServerLifecycleAndHealth(t *testing.T) {
	t.Parallel()

	doReq := func(t *testing.T, method, urlStr string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, urlStr, http.NoBody)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(b)
	}

	t.Run("lifecycle disabled returns 403 on POST/PUT and 405 on GET", func(t *testing.T) {
		t.Parallel()

		ch := make(chan []*targetgroup.Group, 1)
		snap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "job-a",
					ScrapeInterval: model.Duration(1 * time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "alpha", ch: ch},
					},
				},
			},
		}

		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		baseURL := "http://" + ln.Addr().String()

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runSDServer(ctx, ln, snap, nil, nil, "", false, false, promslog.NewNopLogger(), discovery.Updatert(10*time.Millisecond))
		}()
		defer func() {
			cancel()
			require.NoError(t, <-errCh)
		}()

		// /-/healthy is 200 immediately; /-/ready is 503 until initial sync finishes.
		require.Eventually(t, func() bool {
			code, _ := doReq(t, http.MethodGet, baseURL+"/-/healthy")
			return code == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)
		code, _ := doReq(t, http.MethodHead, baseURL+"/-/healthy")
		require.Equal(t, http.StatusOK, code)

		code, _ = doReq(t, http.MethodGet, baseURL+"/-/ready")
		require.Equal(t, http.StatusServiceUnavailable, code)

		ch <- []*targetgroup.Group{{
			Source:  "s1",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
		}}
		require.Eventually(t, func() bool {
			c, _ := doReq(t, http.MethodGet, baseURL+"/-/ready")
			return c == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)
		code, _ = doReq(t, http.MethodHead, baseURL+"/-/ready")
		require.Equal(t, http.StatusOK, code)

		for _, endpoint := range []string{"/-/reload", "/-/quit"} {
			for _, method := range []string{http.MethodPost, http.MethodPut} {
				code, body := doReq(t, method, baseURL+endpoint)
				require.Equal(t, http.StatusForbidden, code, "%s %s", method, endpoint)
				require.Contains(t, body, "Lifecycle API is not enabled.")
			}
			code, _ := doReq(t, http.MethodGet, baseURL+endpoint)
			require.Equal(t, http.StatusMethodNotAllowed, code, "GET %s", endpoint)
		}
	})

	t.Run("lifecycle enabled supports synchronous reload and quit", func(t *testing.T) {
		t.Parallel()

		initialSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "job-v1",
					ScrapeInterval: model.Duration(1 * time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						discovery.StaticConfig{{
							Source:  "0",
							Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
						}},
					},
				},
			},
		}
		chV2 := make(chan []*targetgroup.Group, 1)
		reloadedSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "job-v2",
					ScrapeInterval: model.Duration(1 * time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "v2sd", ch: chV2},
					},
				},
			},
		}

		var step atomic.Int32
		reloadFn := func() (sdConfigSnapshot, error) {
			if step.Inc() == 1 {
				return sdConfigSnapshot{}, errors.New("bad config")
			}
			return reloadedSnap, nil
		}

		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		baseURL := "http://" + ln.Addr().String()

		errCh := make(chan error, 1)
		go func() {
			errCh <- runSDServer(t.Context(), ln, initialSnap, nil, reloadFn, "", true, false, promslog.NewNopLogger(), discovery.Updatert(10*time.Millisecond))
		}()

		require.Eventually(t, func() bool {
			c, _ := doReq(t, http.MethodGet, baseURL+"/-/ready")
			return c == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)

		// GET is still 405 even with lifecycle enabled.
		code, _ := doReq(t, http.MethodGet, baseURL+"/-/reload")
		require.Equal(t, http.StatusMethodNotAllowed, code)
		code, _ = doReq(t, http.MethodGet, baseURL+"/-/quit")
		require.Equal(t, http.StatusMethodNotAllowed, code)

		// Failing POST /-/reload returns 500 and keeps job-v1 intact.
		code, body := doReq(t, http.MethodPost, baseURL+"/-/reload")
		require.Equal(t, http.StatusInternalServerError, code)
		require.Contains(t, body, "bad config")
		code, body = doReq(t, http.MethodGet, baseURL+"/jobs/job-v1/targets.json")
		require.Equal(t, http.StatusOK, code)
		require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, body)

		// Succeeding PUT /-/reload returns 200: removed job-v1 returns 404,
		// while newly added job-v2 and aggregate /jobs/targets.json return 503 (not 404) until synced.
		code, _ = doReq(t, http.MethodPut, baseURL+"/-/reload")
		require.Equal(t, http.StatusOK, code)
		code, _ = doReq(t, http.MethodGet, baseURL+"/jobs/job-v1/targets.json")
		require.Equal(t, http.StatusNotFound, code)
		code, _ = doReq(t, http.MethodGet, baseURL+"/jobs/job-v2/targets.json")
		require.Equal(t, http.StatusServiceUnavailable, code)
		code, _ = doReq(t, http.MethodGet, baseURL+"/jobs/targets.json")
		require.Equal(t, http.StatusServiceUnavailable, code)
		code, _ = doReq(t, http.MethodGet, baseURL+"/-/ready")
		require.Equal(t, http.StatusServiceUnavailable, code)

		// Once job-v2 reports targets, all endpoints and /-/ready transition to 200.
		chV2 <- []*targetgroup.Group{{
			Source:  "0",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.2:9100"}},
		}}
		require.Eventually(t, func() bool {
			c, b := doReq(t, http.MethodGet, baseURL+"/jobs/job-v2/targets.json")
			return c == http.StatusOK && b == `[{"targets":["10.0.0.2:9100"]}]`
		}, 3*time.Second, 20*time.Millisecond)
		code, _ = doReq(t, http.MethodGet, baseURL+"/-/ready")
		require.Equal(t, http.StatusOK, code)

		// POST /-/quit triggers clean shutdown with nil error.
		code, body = doReq(t, http.MethodPost, baseURL+"/-/quit")
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, body, "Requesting termination")

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("runSDServer did not exit after POST /-/quit")
		}
	})
}

func TestServeSD(t *testing.T) {
	t.Parallel()

	t.Run("missing config file fails", func(t *testing.T) {
		t.Parallel()
		exitCode := ServeSD(context.Background(), filepath.Join(t.TempDir(), "does-not-exist.yml"), "127.0.0.1:0", "", false, false)
		require.Equal(t, failureExitCode, exitCode)
	})

	t.Run("invalid web config file fails", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "prometheus.yml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("scrape_configs: []\n"), 0o600))
		exitCode := ServeSD(context.Background(), cfgPath, "127.0.0.1:0", filepath.Join(t.TempDir(), "missing-web.yml"), false, false)
		require.Equal(t, failureExitCode, exitCode)
	})

	t.Run("invalid listen address fails", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "prometheus.yml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("scrape_configs: []\n"), 0o600))
		exitCode := ServeSD(context.Background(), cfgPath, "127.0.0.1:-1", "", false, false)
		require.Equal(t, failureExitCode, exitCode)
	})

	t.Run("requires experimental flag via CLI", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "prometheus.yml")
		require.NoError(t, os.WriteFile(cfgPath, []byte("scrape_configs: []\n"), 0o600))

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, promtoolPath, "-test.main", "sd", "serve", cfgPath)
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Contains(t, string(out), "--experimental")
	})

	t.Run("valid config file exits cleanly on context cancellation", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "prometheus.yml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(`
scrape_configs:
  - job_name: test
    static_configs:
      - targets: ['127.0.0.1:9090']
`), 0o600))

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- ServeSD(ctx, cfgPath, "127.0.0.1:0", "", false, false)
		}()

		time.Sleep(50 * time.Millisecond)
		cancel()

		select {
		case code := <-done:
			require.Equal(t, successExitCode, code)
		case <-time.After(5 * time.Second):
			t.Fatal("ServeSD did not exit after context cancellation")
		}
	})
}
