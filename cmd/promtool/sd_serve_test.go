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
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/dns"
	"github.com/prometheus/prometheus/discovery/file"
	discoveryhttp "github.com/prometheus/prometheus/discovery/http"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/discovery/vultr"
	"github.com/prometheus/prometheus/model/relabel"
)

type channelSDConfig struct {
	name        string
	ch          <-chan []*targetgroup.Group
	incremental bool
}

func (c *channelSDConfig) Name() string { return c.name }

func (c *channelSDConfig) NewDiscoverer(discovery.DiscovererOptions) (discovery.Discoverer, error) {
	d := &channelDiscoverer{ch: c.ch}
	if c.incremental {
		return d, nil
	}
	return &fullSnapshotChannelDiscoverer{channelDiscoverer: d}, nil
}

func (*channelSDConfig) NewDiscovererMetrics(prometheus.Registerer, discovery.RefreshMetricsInstantiator) discovery.DiscovererMetrics {
	return &discovery.NoopDiscovererMetrics{}
}

type fullSnapshotChannelDiscoverer struct {
	*channelDiscoverer
}

func (*fullSnapshotChannelDiscoverer) UpdateSetName(string) {}

type failingSDConfig struct {
	name string
	err  error
}

func (c *failingSDConfig) Name() string { return c.name }

func (c *failingSDConfig) NewDiscoverer(discovery.DiscovererOptions) (discovery.Discoverer, error) {
	return nil, c.err
}

func (*failingSDConfig) NewDiscovererMetrics(prometheus.Registerer, discovery.RefreshMetricsInstantiator) discovery.DiscovererMetrics {
	return &discovery.NoopDiscovererMetrics{}
}

// runRecordingSDConfig is an incremental provider that signals when its
// discoverer returns from Run, which is where some providers release resources
// acquired by NewDiscoverer.
type runRecordingSDConfig struct {
	stopped chan struct{}
}

func (*runRecordingSDConfig) Name() string { return "run-recording-sd" }

func (c *runRecordingSDConfig) NewDiscoverer(discovery.DiscovererOptions) (discovery.Discoverer, error) {
	return &runRecordingDiscoverer{stopped: c.stopped}, nil
}

func (*runRecordingSDConfig) NewDiscovererMetrics(prometheus.Registerer, discovery.RefreshMetricsInstantiator) discovery.DiscovererMetrics {
	return &discovery.NoopDiscovererMetrics{}
}

type runRecordingDiscoverer struct {
	stopped chan struct{}
}

func (d *runRecordingDiscoverer) Run(ctx context.Context, _ chan<- []*targetgroup.Group) {
	<-ctx.Done()
	close(d.stopped)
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

	t.Run("dot and dotdot job names bypass ServeMux path cleaning", func(t *testing.T) {
		t.Parallel()

		dotSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName: ".",
					ServiceDiscoveryConfigs: discovery.Configs{
						discovery.StaticConfig{{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.10:9100"}}}},
					},
				},
				{
					JobName: "..",
					ServiceDiscoveryConfigs: discovery.Configs{
						discovery.StaticConfig{{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.11:9100"}}}},
					},
				},
			},
		}

		srv := newSDServer(dotSnap, false, nil, nil, promslog.NewNopLogger())
		require.Equal(t, []string{
			"/jobs/targets.json",
			"/jobs/%2E/targets.json",
			"/jobs/%2E%2E/targets.json",
			"/alertmanagers/targets.json",
		}, srv.endpointPaths())

		srv.update(map[string][]*targetgroup.Group{
			"job/./0":  {{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.10:9100"}}}},
			"job/../0": {{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.11:9100"}}}},
		})

		ts := httptest.NewServer(srv.handler())
		defer ts.Close()
		client := &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}

		for _, tc := range []struct {
			path string
			want string
		}{
			{path: "/jobs/%2E/targets.json", want: `[{"targets":["10.0.0.10:9100"]}]`},
			{path: "/jobs/%2e/targets.json", want: `[{"targets":["10.0.0.10:9100"]}]`},
			{path: "/jobs/%2E%2E/targets.json", want: `[{"targets":["10.0.0.11:9100"]}]`},
			{path: "/jobs/targets.json", want: `[{"targets":["10.0.0.10:9100","10.0.0.11:9100"]}]`},
		} {
			resp, err := client.Get(ts.URL + tc.path)
			require.NoError(t, err, tc.path)
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err, tc.path)
			require.Equal(t, http.StatusOK, resp.StatusCode, tc.path)
			require.JSONEq(t, tc.want, string(body), tc.path)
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

	t.Run("relabel handles empty target override, alertmanager default overwrite, empty address, and invalid label values", func(t *testing.T) {
		t.Parallel()

		clearAddrReg, err := relabel.NewRegexp("drop-addr")
		require.NoError(t, err)
		edgeSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "edge-job",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					MetricsPath:    "/metrics",
					Scheme:         "http",
					ServiceDiscoveryConfigs: discovery.Configs{
						discovery.StaticConfig{{Source: "0"}},
					},
				},
			},
			alertmanagerConfigs: config.AlertmanagerConfigs{
				{
					Scheme:     "http",
					APIVersion: config.AlertmanagerAPIVersionV2,
					ServiceDiscoveryConfigs: discovery.Configs{
						discovery.StaticConfig{{Source: "0"}},
					},
					RelabelConfigs: []*relabel.Config{
						{
							SourceLabels:         model.LabelNames{"__meta_clear"},
							Action:               relabel.Replace,
							TargetLabel:          model.AddressLabel,
							Regex:                clearAddrReg,
							Replacement:          "",
							NameValidationScheme: model.UTF8Validation,
						},
					},
				},
			},
		}

		srv := newSDServer(edgeSnap, true, nil, nil, promslog.NewNopLogger())
		srv.update(map[string][]*targetgroup.Group{
			"job/edge-job/0": {
				{
					Source: "0",
					Labels: model.LabelSet{
						model.JobLabel: "from-group",
					},
					Targets: []model.LabelSet{
						{
							model.AddressLabel: "10.0.0.1:9100",
							// Empty target label shadows tg.Labels["job"], so PopulateDiscoveredLabels injects "edge-job".
							model.JobLabel: "",
						},
					},
				},
			},
			"alertmanager/0/0": {
				{
					Source: "0",
					Targets: []model.LabelSet{
						{
							// Target __scheme__ and __alerts_path__ are overwritten by amConfig defaults, so defaults must be stripped.
							model.AddressLabel:  "10.9.0.1:9093",
							model.SchemeLabel:   "https",
							alertmanagerPathLbl: "/custom",
						},
						{
							// Relabel clears __address__ -> must be skipped, not emitted as {"targets":[""]}.
							model.AddressLabel: "10.9.0.2:9093",
							"__meta_clear":     "drop-addr",
						},
						{
							// Invalid UTF-8 label value -> must be skipped.
							model.AddressLabel: "10.9.0.3:9093",
							"bad":              model.LabelValue("\xff"),
						},
						{
							// Unused __meta_* label with invalid UTF-8 -> stripped before validation, target kept.
							model.AddressLabel: "10.9.0.5:9093",
							"__meta_bad":       model.LabelValue("\xff"),
						},
					},
				},
				{
					Source: "1",
					Labels: model.LabelSet{
						// Group __scheme__ survives when target omits it, so it should be preserved.
						model.SchemeLabel: "http",
					},
					Targets: []model.LabelSet{
						{
							model.AddressLabel: "10.9.0.4:9093",
						},
					},
				},
			},
		})

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/edge-job/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, rec.Body.String())

		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/alertmanagers/0/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)
		var gotAM []httpSDTargetGroup
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &gotAM))
		require.ElementsMatch(t, []httpSDTargetGroup{
			{Targets: []string{"10.9.0.1:9093", "10.9.0.5:9093"}},
			{Targets: []string{"10.9.0.4:9093"}, Labels: map[string]string{model.SchemeLabel: "http"}},
		}, gotAM)
	})

	t.Run("DNS refresh requires a group per configured name before becoming ready", func(t *testing.T) {
		t.Parallel()

		reg := prometheus.NewRegistry()
		rm := discovery.NewRefreshMetrics(reg)
		dnsCfg := &dns.SDConfig{
			Names: []string{"a.example.com", "b.example.com"},
			Type:  "A",
			Port:  9100,
		}
		dnsMetrics := dnsCfg.NewDiscovererMetrics(reg, rm)

		tracker := newSDReadinessTracker(defaultInitialSyncGrace)
		tc := &trackingConfig{
			Config:  dnsCfg,
			tracker: tracker,
			groupID: 0,
		}
		disc, err := tc.NewDiscoverer(discovery.DiscovererOptions{
			Logger:  promslog.NewNopLogger(),
			Metrics: dnsMetrics,
			SetName: "job/dns-job/0",
		})
		require.NoError(t, err)
		td, ok := disc.(*trackingDiscoverer)
		require.True(t, ok)
		require.Equal(t, 2, td.minGroups)

		ch := make(chan []*targetgroup.Group, 4)
		up := make(chan []*targetgroup.Group, 4)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			(&trackingDiscoverer{
				Discoverer: &channelDiscoverer{ch: ch},
				tracker:    tracker,
				groupID:    0,
				minGroups:  td.minGroups,
			}).Run(ctx, up)
		}()
		defer func() {
			cancel()
			<-done
		}()

		// Total DNS failure returns an empty slice with nil error -> must stay fail-closed.
		ch <- []*targetgroup.Group{}
		<-up
		require.False(t, tracker.hasReported(0))
		require.False(t, tracker.isReportedEmpty(0))

		// Partial DNS failure (only 1 of 2 names resolved as NXDOMAIN) -> must stay fail-closed.
		ch <- []*targetgroup.Group{{Source: "a.example.com"}}
		<-up
		require.False(t, tracker.hasReported(0))
		require.False(t, tracker.isReportedEmpty(0))

		// Partial DNS failure where the resolved name has targets -> must stay fail-closed,
		// otherwise consumers would drop the targets of the failed name.
		ch <- []*targetgroup.Group{{Source: "a.example.com", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}}}}
		<-up
		require.False(t, tracker.hasReported(0))
		require.False(t, tracker.isReportedEmpty(0))

		// All configured names resolved (e.g. NXDOMAIN) -> genuinely empty and ready.
		ch <- []*targetgroup.Group{{Source: "a.example.com"}, {Source: "b.example.com"}}
		<-up
		require.True(t, tracker.hasReported(0))
		require.True(t, tracker.isReportedEmpty(0))
	})

	t.Run("stale pre-reload snapshot preserves renamed jobs and does not poison replaced providers", func(t *testing.T) {
		t.Parallel()

		chKeep := make(chan []*targetgroup.Group, 1)
		chOld := make(chan []*targetgroup.Group, 1)
		chNew := make(chan []*targetgroup.Group, 1)

		snap1 := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "job-old-name",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "keep-sd", ch: chKeep},
					},
				},
				{
					JobName:        "job-replace",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "old-sd", ch: chOld},
					},
				},
			},
		}

		srv := newSDServer(snap1, false, nil, nil, promslog.NewNopLogger())
		srv.managerConfig()

		// Simulate both initial providers reporting targets.
		srv.tracker.markReported(srv.endpoints[0].groupID)
		srv.tracker.markReported(srv.endpoints[1].groupID)
		preReloadGroups := map[string][]*targetgroup.Group{
			"job/job-old-name/0": {{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}}}},
			"job/job-replace/0":  {{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.2:9100"}}}},
		}
		srv.update(preReloadGroups)

		// Reload renames job-old-name -> job-new-name (reusing keep-sd) and replaces job-replace's provider.
		snap2 := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "job-new-name",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "keep-sd", ch: chKeep},
					},
				},
				{
					JobName:        "job-replace",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "new-sd", ch: chNew},
					},
				},
			},
		}
		staged := srv.prepareReload(snap2)
		srv.commitReload(staged)

		// An in-flight pre-reload allGroups arrives right after reload:
		// job-new-name is missing from preReloadGroups (must keep cached 10.0.0.1:9100),
		// and job-replace reuses the same positional key (must stay 503 until new-sd reports).
		srv.update(preReloadGroups)

		rec := httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/job-new-name/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, rec.Body.String())

		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/job-replace/targets.json", http.NoBody))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)

		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/targets.json", http.NoBody))
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)

		// Once new-sd reports its own targets, job-replace and /jobs/targets.json become 200 with the new targets.
		srv.tracker.markReported(srv.endpoints[1].groupID)
		srv.update(map[string][]*targetgroup.Group{
			"job/job-new-name/0": {{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}}}},
			"job/job-replace/0":  {{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.3:9100"}}}},
		})

		rec = httptest.NewRecorder()
		srv.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs/job-replace/targets.json", http.NoBody))
		require.Equal(t, http.StatusOK, rec.Code)
		require.JSONEq(t, `[{"targets":["10.0.0.3:9100"]}]`, rec.Body.String())
	})
}

func TestRunSDServerReadinessTransitions(t *testing.T) {
	t.Parallel()

	t.Run("full-snapshot providers stay 503 past grace window until they report", func(t *testing.T) {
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
			errCh <- runSDServer(ctx, ln, snap, nil, nil, sdRunConfig{
				initialSyncGrace: 60 * time.Millisecond,
				mgrOpts:          []func(*discovery.Manager){discovery.Updatert(10 * time.Millisecond)},
			}, promslog.NewNopLogger())
		}()
		defer func() {
			cancel()
			require.NoError(t, <-errCh)
		}()

		getStatus := func(p string) (int, string, error) {
			resp, err := http.Get(baseURL + p)
			if err != nil {
				return 0, "", err
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				return 0, "", err
			}
			return resp.StatusCode, string(b), nil
		}

		require.Eventually(t, func() bool {
			c, _, err := getStatus("/-/healthy")
			return err == nil && c == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)

		// Wait past both initial ApplyConfig sync and initialSyncGrace: unreported full-snapshot providers must stay 503.
		time.Sleep(150 * time.Millisecond)
		code, _, err := getStatus("/jobs/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)
		code, _, err = getStatus("/jobs/job-a/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)
		code, _, err = getStatus("/jobs/job-b/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)

		// /metrics is immediately available even before SD sync completes.
		code, metricsBody, err := getStatus("/metrics")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, metricsBody, "prometheus_sd_")

		// Provider B reports genuinely empty target list -> /jobs/job-b/targets.json becomes 200 [], while /jobs/targets.json stays 503.
		chB <- []*targetgroup.Group{}
		require.Eventually(t, func() bool {
			c, body, err := getStatus("/jobs/job-b/targets.json")
			return err == nil && c == http.StatusOK && body == "[]"
		}, 3*time.Second, 20*time.Millisecond)
		code, _, err = getStatus("/jobs/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)

		// Provider A reports a target -> /jobs/job-a/targets.json and /jobs/targets.json both become 200.
		chA <- []*targetgroup.Group{{
			Source:  "s1",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
		}}
		require.Eventually(t, func() bool {
			c, _, err := getStatus("/jobs/targets.json")
			return err == nil && c == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)

		// Provider A later drops all targets -> endpoints remain 200 [] (never revert to 503).
		chA <- []*targetgroup.Group{{Source: "s1"}}
		require.Eventually(t, func() bool {
			c, body, err := getStatus("/jobs/targets.json")
			return err == nil && c == http.StatusOK && body == "[]"
		}, 3*time.Second, 20*time.Millisecond)
	})

	t.Run("incremental providers use bounded grace window for empty globs and partial syncs", func(t *testing.T) {
		t.Parallel()

		chInc := make(chan []*targetgroup.Group, 4)
		emptyGlob := filepath.Join(t.TempDir(), "does-not-match-*.json")

		snap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "empty-file-glob",
					ScrapeInterval: model.Duration(1 * time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&file.SDConfig{
							Files:           []string{emptyGlob},
							RefreshInterval: model.Duration(5 * time.Minute),
						},
					},
				},
				{
					JobName:        "streaming-job",
					ScrapeInterval: model.Duration(1 * time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "streaming", ch: chInc, incremental: true},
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
			errCh <- runSDServer(ctx, ln, snap, nil, nil, sdRunConfig{
				initialSyncGrace: 1 * time.Second,
				mgrOpts:          []func(*discovery.Manager){discovery.Updatert(10 * time.Millisecond)},
			}, promslog.NewNopLogger())
		}()
		defer func() {
			cancel()
			require.NoError(t, <-errCh)
		}()

		getStatus := func(p string) (int, string, error) {
			resp, err := http.Get(baseURL + p)
			if err != nil {
				return 0, "", err
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				return 0, "", err
			}
			return resp.StatusCode, string(b), nil
		}

		require.Eventually(t, func() bool {
			c, _, err := getStatus("/-/healthy")
			return err == nil && c == http.StatusOK
		}, 3*time.Second, 10*time.Millisecond)

		// Emit a per-source empty group (like a Pending pod) and a first partial target well before grace expires.
		chInc <- []*targetgroup.Group{{Source: "pending-pod"}}
		chInc <- []*targetgroup.Group{{
			Source:  "pod-1",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.1.1:9100"}},
		}}

		// Wait deterministically for Manager.sender() to flush pod-1, then verify endpoints remain 503 during grace window.
		require.Eventually(t, func() bool {
			c, body, err := getStatus("/metrics")
			return err == nil && c == http.StatusOK &&
				strings.Contains(body, `prometheus_sd_discovered_targets{config="job/streaming-job/0",name="promtool_sd_serve"} 1`)
		}, 3*time.Second, 10*time.Millisecond)
		code, _, err := getStatus("/jobs/streaming-job/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)
		code, _, err = getStatus("/jobs/empty-file-glob/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)

		// Second target arrives before the grace window expires; both targets should be served once grace elapses.
		chInc <- []*targetgroup.Group{{
			Source:  "pod-2",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.1.2:9100"}},
		}}

		require.Eventually(t, func() bool {
			c1, b1, err1 := getStatus("/jobs/empty-file-glob/targets.json")
			c2, b2, err2 := getStatus("/jobs/streaming-job/targets.json")
			c3, _, err3 := getStatus("/-/ready")
			return err1 == nil && c1 == http.StatusOK && b1 == "[]" &&
				err2 == nil && c2 == http.StatusOK && b2 == `[{"targets":["10.0.1.1:9100","10.0.1.2:9100"]}]` &&
				err3 == nil && c3 == http.StatusOK
		}, 5*time.Second, 20*time.Millisecond)
	})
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
			makeKeepJob := func(jobName, targetLabel string) *config.ScrapeConfig {
				reg, err := relabel.NewRegexp("(.*)")
				require.NoError(t, err)
				return &config.ScrapeConfig{
					JobName:        jobName,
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
							TargetLabel:          targetLabel,
							Regex:                reg,
							Replacement:          "$1",
							NameValidationScheme: model.UTF8Validation,
						},
					},
				}
			}

			makeJobA := func() *config.ScrapeConfig {
				return &config.ScrapeConfig{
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
				}
			}

			makeInitialSnap := func() sdConfigSnapshot {
				return sdConfigSnapshot{
					scrapeConfigs: []*config.ScrapeConfig{
						makeKeepJob("job-keep", "env"),
						makeJobA(),
					},
				}
			}

			// Reorder scrape_configs, edit relabel_configs on job-keep (env -> environment),
			// and rename job-a -> job-a-renamed while reusing already-synced SD providers.
			reorderedRenamedRelabeledSnap := func() sdConfigSnapshot {
				jobARenamed := makeJobA()
				jobARenamed.JobName = "job-a-renamed"
				return sdConfigSnapshot{
					scrapeConfigs: []*config.ScrapeConfig{
						jobARenamed,
						makeKeepJob("job-keep", "environment"),
					},
				}
			}

			// Remove job-a-renamed while keeping job-keep: /jobs/targets.json must stay 200 immediately.
			removedJobSnap := func() sdConfigSnapshot {
				return sdConfigSnapshot{
					scrapeConfigs: []*config.ScrapeConfig{
						makeKeepJob("job-keep", "environment"),
					},
				}
			}

			reloadedSnap := sdConfigSnapshot{
				scrapeConfigs: []*config.ScrapeConfig{
					makeKeepJob("job-keep", "env"),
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
				case 3:
					// Reorder, rename, and edit relabel_configs on already-synced providers: rebuild immediately without 503.
					return reorderedRenamedRelabeledSnap(), nil
				case 4:
					// Remove a job: consolidated /jobs/targets.json must rebuild immediately without 503.
					return removedJobSnap(), nil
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
				errCh <- runSDServer(ctx, ln, makeInitialSnap(), reloadCh, reloadFn, sdRunConfig{
					enableLifecycle: true,
					applyRelabel:    tc.applyRelabel,
					mgrOpts:         []func(*discovery.Manager){discovery.Updatert(2 * time.Second)},
				}, promslog.NewNopLogger())
			}()
			defer func() {
				cancel()
				require.NoError(t, <-errCh)
			}()

			getBody := func(p string) (int, string, error) {
				resp, err := http.Get(baseURL + p)
				if err != nil {
					return 0, "", err
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				if err != nil {
					return 0, "", err
				}
				return resp.StatusCode, string(b), nil
			}

			postReload := func() int {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/-/reload", http.NoBody)
				require.NoError(t, err)
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				return resp.StatusCode
			}

			// Wait for initial sync of job-keep and job-a.
			require.Eventually(t, func() bool {
				c1, b1, err1 := getBody("/jobs/job-keep/targets.json")
				c2, b2, err2 := getBody("/jobs/job-a/targets.json")
				return err1 == nil && c1 == http.StatusOK && b1 == tc.expectedKeep &&
					err2 == nil && c2 == http.StatusOK && b2 == `[{"targets":["10.0.0.1:9100"]}]`
			}, 3*time.Second, 20*time.Millisecond)

			// Poll unchanged job-keep continuously across all reloads to verify it never flickers to 503.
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
			defer func() {
				pollCancel()
				<-pollDone
			}()

			// First reload fails: existing job-a config stays active and healthy.
			require.Equal(t, http.StatusInternalServerError, postReload())
			code, body, err := getBody("/jobs/job-a/targets.json")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)
			require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, body)

			// Second reload is a no-op with freshly built ScrapeConfigs: /-/ready and /jobs/targets.json stay 200 immediately after reload finishes.
			require.Equal(t, http.StatusOK, postReload())
			code, _, err = getBody("/-/ready")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)
			code, _, err = getBody("/jobs/targets.json")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)

			// Third reload reorders scrape_configs, renames job-a -> job-a-renamed, and edits relabel_configs on job-keep:
			// all ready views must immediately return 200 (never 503) with updated labels, even before Manager.sender ticks.
			require.Equal(t, http.StatusOK, postReload())
			code, body, err = getBody("/jobs/job-a-renamed/targets.json")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)
			require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, body)
			code, body, err = getBody("/jobs/job-keep/targets.json")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)
			if tc.applyRelabel {
				require.JSONEq(t, `[{"targets":["10.0.0.9:9100"],"labels":{"environment":"prod"}}]`, body)
			} else {
				require.JSONEq(t, tc.expectedKeep, body)
			}
			code, _, err = getBody("/jobs/targets.json")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)
			code, _, err = getBody("/-/ready")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)

			// Fourth reload removes job-a-renamed: /jobs/targets.json and /-/ready stay 200 immediately with only job-keep.
			require.Equal(t, http.StatusOK, postReload())
			code, _, err = getBody("/jobs/job-a-renamed/targets.json")
			require.NoError(t, err)
			require.Equal(t, http.StatusNotFound, code)
			code, body, err = getBody("/jobs/targets.json")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)
			if tc.applyRelabel {
				require.JSONEq(t, `[{"targets":["10.0.0.9:9100"],"labels":{"environment":"prod"}}]`, body)
			} else {
				require.JSONEq(t, tc.expectedKeep, body)
			}
			code, _, err = getBody("/-/ready")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, code)

			// Fifth reload (via SIGHUP channel) adds new job-b and alertmanagers.
			reloadCh <- struct{}{}
			require.Eventually(t, func() bool {
				c, b, err := getBody("/jobs/job-b/targets.json")
				return err == nil && c == http.StatusOK && b == `[{"targets":["10.0.0.2:9100"]}]`
			}, 5*time.Second, 20*time.Millisecond)

			require.Eventually(t, func() bool {
				c, b, err := getBody("/alertmanagers/targets.json")
				return err == nil && c == http.StatusOK && b == `[{"targets":["10.9.0.1:9093"]}]`
			}, 5*time.Second, 20*time.Millisecond)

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
		errCh <- runSDServer(ctx, ln, snap, nil, nil, sdRunConfig{
			initialSyncGrace: 80 * time.Millisecond,
			mgrOpts:          []func(*discovery.Manager){discovery.Updatert(10 * time.Millisecond)},
		}, promslog.NewNopLogger())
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
	// Cost-4 bcrypt hash of "dave123" so -race runs do not spend seconds in bcrypt.
	require.NoError(t, os.WriteFile(webCfgPath, []byte(`
basic_auth_users:
  dave: "$2a$04$ldpW.npat5ZEB.zjlFxj4edkmicPR5bfQmFN95IlPL7F3G.xPMnNm"
`), 0o600))

	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	baseURL := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runSDServer(ctx, ln, sdConfigSnapshot{}, nil, nil, sdRunConfig{
			webConfigFile: webCfgPath,
		}, promslog.NewNopLogger())
	}()
	client := &http.Client{Transport: &http.Transport{}}
	defer func() {
		client.CloseIdleConnections()
		cancel()
		require.NoError(t, <-errCh)
	}()

	// Unauthenticated requests are rejected with 401 by exporter-toolkit.
	require.Eventually(t, func() bool {
		resp, err := client.Get(baseURL + "/jobs/targets.json")
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode == http.StatusUnauthorized
	}, 3*time.Second, 20*time.Millisecond)

	// Wrong credentials are rejected with 401.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/jobs/targets.json", http.NoBody)
	require.NoError(t, err)
	req.SetBasicAuth("dave", "wrong")
	resp, err := client.Do(req)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// Valid credentials succeed with 200 [].
	req, err = http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/jobs/targets.json", http.NoBody)
	require.NoError(t, err)
	req.SetBasicAuth("dave", "dave123")
	resp, err = client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.JSONEq(t, "[]", string(body))

	t.Run("listener is closed when web.Serve fails before serving", func(t *testing.T) {
		t.Parallel()

		badLn, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		err = runSDServer(context.Background(), badLn, sdConfigSnapshot{}, nil, nil, sdRunConfig{
			webConfigFile: filepath.Join(t.TempDir(), "nonexistent-web.yml"),
		}, promslog.NewNopLogger())
		require.Error(t, err)

		// Accept must fail with net.ErrClosed rather than leaking the listener open.
		_, acceptErr := badLn.Accept()
		require.ErrorIs(t, acceptErr, net.ErrClosed)
	})
}

func TestRunSDServerLifecycleAndHealth(t *testing.T) {
	t.Parallel()

	doReq := func(method, urlStr string) (int, string, error) {
		req, err := http.NewRequestWithContext(context.Background(), method, urlStr, http.NoBody)
		if err != nil {
			return 0, "", err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return 0, "", err
		}
		return resp.StatusCode, string(b), nil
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
			errCh <- runSDServer(ctx, ln, snap, nil, nil, sdRunConfig{
				mgrOpts: []func(*discovery.Manager){discovery.Updatert(10 * time.Millisecond)},
			}, promslog.NewNopLogger())
		}()
		defer func() {
			cancel()
			require.NoError(t, <-errCh)
		}()

		// /-/healthy is 200 immediately; /-/ready is 503 until initial sync finishes.
		require.Eventually(t, func() bool {
			code, _, err := doReq(http.MethodGet, baseURL+"/-/healthy")
			return err == nil && code == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)
		code, _, err := doReq(http.MethodHead, baseURL+"/-/healthy")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)

		code, _, err = doReq(http.MethodGet, baseURL+"/-/ready")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)

		ch <- []*targetgroup.Group{{
			Source:  "s1",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
		}}
		require.Eventually(t, func() bool {
			c, _, err := doReq(http.MethodGet, baseURL+"/-/ready")
			return err == nil && c == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)
		code, _, err = doReq(http.MethodHead, baseURL+"/-/ready")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)

		for _, endpoint := range []string{"/-/reload", "/-/quit"} {
			for _, method := range []string{http.MethodPost, http.MethodPut} {
				code, body, err := doReq(method, baseURL+endpoint)
				require.NoError(t, err)
				require.Equal(t, http.StatusForbidden, code, "%s %s", method, endpoint)
				require.Contains(t, body, "Lifecycle API is not enabled.")
			}
			code, _, err := doReq(http.MethodGet, baseURL+endpoint)
			require.NoError(t, err)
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
			errCh <- runSDServer(t.Context(), ln, initialSnap, nil, reloadFn, sdRunConfig{
				enableLifecycle: true,
				mgrOpts:         []func(*discovery.Manager){discovery.Updatert(10 * time.Millisecond)},
			}, promslog.NewNopLogger())
		}()

		require.Eventually(t, func() bool {
			c, _, err := doReq(http.MethodGet, baseURL+"/-/ready")
			return err == nil && c == http.StatusOK
		}, 3*time.Second, 20*time.Millisecond)

		// GET is still 405 even with lifecycle enabled.
		code, _, err := doReq(http.MethodGet, baseURL+"/-/reload")
		require.NoError(t, err)
		require.Equal(t, http.StatusMethodNotAllowed, code)
		code, _, err = doReq(http.MethodGet, baseURL+"/-/quit")
		require.NoError(t, err)
		require.Equal(t, http.StatusMethodNotAllowed, code)

		// Failing POST /-/reload returns 500 and keeps job-v1 intact.
		code, body, err := doReq(http.MethodPost, baseURL+"/-/reload")
		require.NoError(t, err)
		require.Equal(t, http.StatusInternalServerError, code)
		require.Contains(t, body, "bad config")
		code, body, err = doReq(http.MethodGet, baseURL+"/jobs/job-v1/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, body)

		// Succeeding PUT /-/reload returns 200: removed job-v1 returns 404,
		// newly added job-v2 and aggregate /jobs/targets.json return 503 (not 404) until synced,
		// while /-/ready stays latched at 200 so live pods are not removed from service endpoints on reload.
		code, _, err = doReq(http.MethodPut, baseURL+"/-/reload")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		code, _, err = doReq(http.MethodGet, baseURL+"/jobs/job-v1/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, code)
		code, _, err = doReq(http.MethodGet, baseURL+"/jobs/job-v2/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)
		code, _, err = doReq(http.MethodGet, baseURL+"/jobs/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, code)
		code, _, err = doReq(http.MethodGet, baseURL+"/-/ready")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)

		// Once job-v2 reports targets, all endpoints transition to 200.
		chV2 <- []*targetgroup.Group{{
			Source:  "0",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.2:9100"}},
		}}
		require.Eventually(t, func() bool {
			c, b, err := doReq(http.MethodGet, baseURL+"/jobs/job-v2/targets.json")
			return err == nil && c == http.StatusOK && b == `[{"targets":["10.0.0.2:9100"]}]`
		}, 3*time.Second, 20*time.Millisecond)
		code, _, err = doReq(http.MethodGet, baseURL+"/-/ready")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)

		// POST /-/quit triggers clean shutdown with nil error.
		code, body, err = doReq(http.MethodPost, baseURL+"/-/quit")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, body, "Requesting termination")

		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("runSDServer did not exit after POST /-/quit")
		}
	})

	t.Run("NewDiscoverer error fails startup and reload without wiping targets", func(t *testing.T) {
		t.Parallel()

		// Startup fails fast if NewDiscoverer returns an error.
		failLn, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		failSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "bad-startup",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&failingSDConfig{name: "bad-sd", err: errors.New("startup discoverer boom")},
					},
				},
			},
		}
		err = runSDServer(context.Background(), failLn, failSnap, nil, nil, sdRunConfig{}, promslog.NewNopLogger())
		require.ErrorContains(t, err, "startup discoverer boom")

		// Reload returns 500 on NewDiscoverer failure, and keeps the previous provider and its targets.
		chV1 := make(chan []*targetgroup.Group, 2)
		initialSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "job-v1",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&channelSDConfig{name: "v1-sd", ch: chV1},
					},
				},
			},
		}
		badReloadSnap := sdConfigSnapshot{
			scrapeConfigs: []*config.ScrapeConfig{
				{
					JobName:        "job-bad",
					ScrapeInterval: model.Duration(time.Minute),
					ScrapeTimeout:  model.Duration(10 * time.Second),
					ServiceDiscoveryConfigs: discovery.Configs{
						&failingSDConfig{name: "bad-reload-sd", err: errors.New("reload discoverer boom")},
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
			errCh <- runSDServer(ctx, ln, initialSnap, nil, func() (sdConfigSnapshot, error) {
				return badReloadSnap, nil
			}, sdRunConfig{
				enableLifecycle: true,
				mgrOpts:         []func(*discovery.Manager){discovery.Updatert(10 * time.Millisecond)},
			}, promslog.NewNopLogger())
		}()
		defer func() {
			cancel()
			require.NoError(t, <-errCh)
		}()

		chV1 <- []*targetgroup.Group{{
			Source:  "0",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
		}}
		require.Eventually(t, func() bool {
			c, b, err := doReq(http.MethodGet, baseURL+"/jobs/job-v1/targets.json")
			return err == nil && c == http.StatusOK && b == `[{"targets":["10.0.0.1:9100"]}]`
		}, 3*time.Second, 20*time.Millisecond)

		// POST /-/reload must fail with 500 rather than leaving endpoints stuck at 503.
		code, body, err := doReq(http.MethodPost, baseURL+"/-/reload")
		require.NoError(t, err)
		require.Equal(t, http.StatusInternalServerError, code)
		require.Contains(t, body, "reload discoverer boom")

		// The running provider was not restarted, so the manager still has its targets.
		code, body, err = doReq(http.MethodGet, baseURL+"/metrics")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		require.Contains(t, body, `prometheus_sd_discovered_targets{config="job/job-v1/0",name="promtool_sd_serve"} 1`)
		code, body, err = doReq(http.MethodGet, baseURL+"/jobs/job-v1/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, body)
		code, body, err = doReq(http.MethodGet, baseURL+"/jobs/targets.json")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, code)
		require.JSONEq(t, `[{"targets":["10.0.0.1:9100"]}]`, body)

		// The previous provider continues delivering live updates.
		chV1 <- []*targetgroup.Group{{
			Source:  "0",
			Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.2:9100"}},
		}}
		require.Eventually(t, func() bool {
			c, b, err := doReq(http.MethodGet, baseURL+"/jobs/job-v1/targets.json")
			return err == nil && c == http.StatusOK && b == `[{"targets":["10.0.0.2:9100"]}]`
		}, 3*time.Second, 20*time.Millisecond)
	})
}

func TestRunSDServerFailedReload(t *testing.T) {
	t.Parallel()

	job := func(name string, sdCfg discovery.Config) *config.ScrapeConfig {
		return &config.ScrapeConfig{
			JobName:                 name,
			ScrapeInterval:          model.Duration(time.Minute),
			ScrapeTimeout:           model.Duration(10 * time.Second),
			ServiceDiscoveryConfigs: discovery.Configs{sdCfg},
		}
	}
	snapshot := func(jobs ...*config.ScrapeConfig) sdConfigSnapshot {
		return sdConfigSnapshot{scrapeConfigs: jobs}
	}
	get := func(t *testing.T, u string) (int, string) {
		resp, err := http.Get(u)
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(b)
	}
	waitForBody := func(t *testing.T, u, expected string) {
		require.Eventually(t, func() bool {
			code, body := get(t, u)
			return code == http.StatusOK && body == expected
		}, 5*time.Second, 20*time.Millisecond)
	}
	failReload := func(t *testing.T, baseURL string) {
		resp, err := http.Post(baseURL+"/-/reload", "", http.NoBody)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	}
	// start runs a server for initial whose reloads load next, and returns its base URL.
	start := func(t *testing.T, initial, next sdConfigSnapshot) string {
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- runSDServer(ctx, ln, initial, nil, func() (sdConfigSnapshot, error) {
				return next, nil
			}, sdRunConfig{
				enableLifecycle:  true,
				initialSyncGrace: 500 * time.Millisecond,
				mgrOpts:          []func(*discovery.Manager){discovery.Updatert(10 * time.Millisecond)},
			}, promslog.NewNopLogger())
		}()
		t.Cleanup(func() {
			cancel()
			require.NoError(t, <-errCh)
		})
		return "http://" + ln.Addr().String()
	}

	t.Run("targets are kept when the running config can no longer be instantiated", func(t *testing.T) {
		t.Parallel()

		sdSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"targets":["10.0.0.1:9100"]}]`)
		}))
		t.Cleanup(sdSrv.Close)
		caFile := filepath.Join(t.TempDir(), "ca.pem")
		require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: sdSrv.Certificate().Raw}), 0o600))

		httpSD := func(u string) *discoveryhttp.SDConfig {
			cfg := discoveryhttp.DefaultSDConfig
			cfg.URL = u
			cfg.HTTPClientConfig.TLSConfig.CAFile = caFile
			return &cfg
		}
		baseURL := start(t,
			snapshot(job("j", httpSD(sdSrv.URL))),
			snapshot(job("j", httpSD(sdSrv.URL+"/new")), job("extra", &channelSDConfig{name: "extra-sd"})),
		)
		require.Eventually(t, func() bool {
			code, _ := get(t, baseURL+"/jobs/j/targets.json")
			return code == http.StatusOK
		}, 5*time.Second, 20*time.Millisecond)
		_, before := get(t, baseURL+"/jobs/j/targets.json")
		require.Contains(t, before, "10.0.0.1:9100")

		// Both the running and the reloaded configs need the CA file.
		require.NoError(t, os.Remove(caFile))
		failReload(t, baseURL)

		// Let the manager send several updates.
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			code, body := get(t, baseURL+"/jobs/j/targets.json")
			require.Equal(t, http.StatusOK, code)
			require.Equal(t, before, body)
		}
	})

	t.Run("incremental providers keep all their sources", func(t *testing.T) {
		t.Parallel()

		group := func(source, addr string) *targetgroup.Group {
			return &targetgroup.Group{Source: source, Targets: []model.LabelSet{{model.AddressLabel: model.LabelValue(addr)}}}
		}
		ch := make(chan []*targetgroup.Group, 2)
		baseURL := start(t,
			snapshot(job("j", &channelSDConfig{name: "inc-sd", ch: ch, incremental: true})),
			snapshot(job("j", &failingSDConfig{name: "bad-sd", err: errors.New("boom")})),
		)
		ch <- []*targetgroup.Group{group("a", "10.0.0.1:9100"), group("b", "10.0.0.2:9100")}
		waitForBody(t, baseURL+"/jobs/j/targets.json", `[{"targets":["10.0.0.1:9100","10.0.0.2:9100"]}]`)

		failReload(t, baseURL)

		// Only source a is updated: source b must still be served.
		ch <- []*targetgroup.Group{group("a", "10.0.0.3:9100")}
		waitForBody(t, baseURL+"/jobs/j/targets.json", `[{"targets":["10.0.0.2:9100","10.0.0.3:9100"]}]`)
	})

	t.Run("discoverers created for the failed config are released", func(t *testing.T) {
		t.Parallel()

		httpSD := func(u string) *discoveryhttp.SDConfig {
			cfg := discoveryhttp.DefaultSDConfig
			cfg.URL = u
			return &cfg
		}
		stopped := make(chan struct{})
		ch := make(chan []*targetgroup.Group, 1)
		baseURL := start(t,
			snapshot(
				job("j", &channelSDConfig{name: "sd", ch: ch}),
				job("changed-http", httpSD("http://127.0.0.1:1/old")),
			),
			snapshot(
				job("changed-http", httpSD("http://127.0.0.1:1/new")),
				job("unused", &runRecordingSDConfig{stopped: stopped}),
				job("unused-http", httpSD("http://127.0.0.1:1/unused")),
				job("bad", &failingSDConfig{name: "bad-sd", err: errors.New("boom")}),
			),
		)
		ch <- []*targetgroup.Group{{Source: "0", Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}}}}
		waitForBody(t, baseURL+"/jobs/j/targets.json", `[{"targets":["10.0.0.1:9100"]}]`)

		failReload(t, baseURL)

		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("discarded discoverer was not released")
		}
		// The discarded providers leave no refresh metrics, and the running one keeps its own.
		_, metrics := get(t, baseURL+"/metrics")
		require.NotContains(t, metrics, "job/unused-http/0")
		require.Contains(t, metrics, `prometheus_sd_refresh_failures_total{config="job/changed-http/0",mechanism="http"}`)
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

		// Dummy Kubernetes API server so client-go performs a real request and populates
		// prometheus_sd_kubernetes_* metrics registered by ServeSD.
		k8sAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not ready", http.StatusInternalServerError)
		}))
		defer k8sAPI.Close()

		cfgPath := filepath.Join(t.TempDir(), "prometheus.yml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(fmt.Sprintf(`
scrape_configs:
  - job_name: test
    static_configs:
      - targets: ['127.0.0.1:9090']
  - job_name: k8s
    kubernetes_sd_configs:
      - role: pod
        api_server: %q
`, k8sAPI.URL)), 0o600))

		// Reserve a free loopback port so we can wait for /-/healthy before canceling ctx.
		tmpLn, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		listenAddr := tmpLn.Addr().String()
		require.NoError(t, tmpLn.Close())

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- ServeSD(ctx, cfgPath, listenAddr, "", false, false)
		}()

		client := &http.Client{Transport: &http.Transport{}}
		defer client.CloseIdleConnections()

		require.Eventually(t, func() bool {
			resp, err := client.Get("http://" + listenAddr + "/-/healthy")
			if err != nil {
				return false
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		}, 5*time.Second, 20*time.Millisecond)

		// Verify both SD manager metrics and k8s client-go metrics are exposed on /metrics.
		require.Eventually(t, func() bool {
			resp, err := client.Get("http://" + listenAddr + "/metrics")
			if err != nil {
				return false
			}
			metricsBody, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK {
				return false
			}
			body := string(metricsBody)
			return strings.Contains(body, "prometheus_sd_discovered_targets") &&
				strings.Contains(body, "prometheus_sd_kubernetes_http_request_total")
		}, 5*time.Second, 20*time.Millisecond)

		client.CloseIdleConnections()
		cancel()

		select {
		case code := <-done:
			require.Equal(t, successExitCode, code)
		case <-time.After(5 * time.Second):
			t.Fatal("ServeSD did not exit after context cancellation")
		}
	})
}
