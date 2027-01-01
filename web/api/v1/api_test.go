// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v1

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/grafana/regexp"
	jsoniter "github.com/json-iterator/go"
	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	config_util "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/route"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/rules"
	"github.com/prometheus/prometheus/scrape"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/storage/remote"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/prometheus/prometheus/util/stats"
	"github.com/prometheus/prometheus/util/teststorage"
	"github.com/prometheus/prometheus/util/testutil"
	"github.com/prometheus/prometheus/web/api/testhelpers"
)

var testParser = parser.NewParser(parser.Options{})

func testEngine(t *testing.T) *promql.Engine {
	t.Helper()
	return promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
		Logger:                   nil,
		Reg:                      nil,
		MaxSamples:               10000,
		Timeout:                  100 * time.Second,
		NoStepSubqueryIntervalFn: func(int64) int64 { return 60 * 1000 },
		EnableAtModifier:         true,
		EnableNegativeOffset:     true,
		EnablePerStepStats:       true,
	})
}

// testMetaStore satisfies the scrape.MetricMetadataStore interface.
// It is used to inject specific metadata as part of a test case.
type testMetaStore struct {
	Metadata []scrape.MetricMetadata
}

func (s *testMetaStore) ListMetadata() []scrape.MetricMetadata {
	return s.Metadata
}

func (s *testMetaStore) GetMetadata(metric string) (scrape.MetricMetadata, bool) {
	for _, m := range s.Metadata {
		if metric == m.MetricFamily {
			return m, true
		}
	}

	return scrape.MetricMetadata{}, false
}

func (*testMetaStore) SizeMetadata() int   { return 0 }
func (*testMetaStore) LengthMetadata() int { return 0 }

// testTargetRetriever represents a list of targets to scrape.
// It is used to represent targets as part of test cases.
type testTargetRetriever struct {
	activeTargets       map[string][]*scrape.Target
	droppedTargets      map[string][]*scrape.Target
	scrapePoolConfigErr error
}

type testTargetParams struct {
	Identifier   string
	Labels       labels.Labels
	targetLabels model.LabelSet
	Params       url.Values
	Reports      []*testReport
	Active       bool
}

type testReport struct {
	Start    time.Time
	Duration time.Duration
	Error    error
}

func newTestTargetRetriever(targetsInfo []*testTargetParams) *testTargetRetriever {
	var activeTargets map[string][]*scrape.Target
	var droppedTargets map[string][]*scrape.Target
	activeTargets = make(map[string][]*scrape.Target)
	droppedTargets = make(map[string][]*scrape.Target)

	for _, t := range targetsInfo {
		nt := scrape.NewTarget(t.Labels, &config.ScrapeConfig{Params: t.Params}, t.targetLabels, nil)

		for _, r := range t.Reports {
			nt.Report(r.Start, r.Duration, r.Error)
		}

		if t.Active {
			activeTargets[t.Identifier] = []*scrape.Target{nt}
		} else {
			droppedTargets[t.Identifier] = []*scrape.Target{nt}
		}
	}

	return &testTargetRetriever{
		activeTargets:  activeTargets,
		droppedTargets: droppedTargets,
	}
}

var scrapeStart = time.Now().Add(-11 * time.Second)

func (t testTargetRetriever) TargetsActive() map[string][]*scrape.Target {
	return t.activeTargets
}

func (t testTargetRetriever) TargetsDropped() map[string][]*scrape.Target {
	return t.droppedTargets
}

func (t testTargetRetriever) TargetsDroppedCounts() map[string]int {
	r := make(map[string]int)
	for k, v := range t.droppedTargets {
		r[k] = len(v)
	}
	return r
}

func (t testTargetRetriever) ScrapePoolConfig(pool string) (*config.ScrapeConfig, error) {
	if t.scrapePoolConfigErr != nil {
		return nil, t.scrapePoolConfigErr
	}

	cfg := &config.ScrapeConfig{
		JobName: pool,
		HTTPClientConfig: config_util.HTTPClientConfig{
			Authorization: &config_util.Authorization{
				Credentials: config_util.Secret("credential helper secret"),
			},
		},
		RelabelConfigs: []*relabel.Config{
			{
				Action:               relabel.Replace,
				Replacement:          "example.com:443",
				TargetLabel:          "__address__",
				Regex:                relabel.MustNewRegexp(""),
				NameValidationScheme: model.LegacyValidation,
			},
			{
				Action:       relabel.Drop,
				SourceLabels: []model.LabelName{"__address__"},
				Regex:        relabel.MustNewRegexp(`example\.com:.*`),
			},
		},
	}
	if pool == "testpool3" {
		cfg.RelabelConfigs = append(cfg.RelabelConfigs, &relabel.Config{
			Action:      relabel.Replace,
			TargetLabel: "job",
			Regex:       relabel.MustNewRegexp(".*"),
			Replacement: "should_not_apply",
		})
	}
	return cfg, nil
}

func (t *testTargetRetriever) SetMetadataStoreForTargets(identifier string, metadata scrape.MetricMetadataStore) error {
	targets, ok := t.activeTargets[identifier]
	if !ok {
		return fmt.Errorf("no active target for %v", identifier)
	}
	for _, at := range targets {
		at.SetMetadataStore(metadata)
	}
	return nil
}

func (t *testTargetRetriever) ResetMetadataStore() {
	for _, at := range t.activeTargets {
		for _, tt := range at {
			tt.SetMetadataStore(&testMetaStore{})
		}
	}
}

func (t *testTargetRetriever) toFactory() func(context.Context) TargetRetriever {
	return func(context.Context) TargetRetriever { return t }
}

type testAlertmanagerRetriever struct{}

func (testAlertmanagerRetriever) Alertmanagers() []*url.URL {
	return []*url.URL{
		{
			Scheme: "http",
			Host:   "alertmanager.example.com:8080",
			Path:   "/api/v1/alerts",
		},
	}
}

func (testAlertmanagerRetriever) DroppedAlertmanagers() []*url.URL {
	return []*url.URL{
		{
			Scheme: "http",
			Host:   "dropped.alertmanager.example.com:8080",
			Path:   "/api/v1/alerts",
		},
	}
}

func (t testAlertmanagerRetriever) toFactory() func(context.Context) AlertmanagerRetriever {
	return func(context.Context) AlertmanagerRetriever { return t }
}

type rulesRetrieverMock struct {
	alertingRules []*rules.AlertingRule
	ruleGroups    []*rules.Group
	testing       *testing.T
}

func (m *rulesRetrieverMock) CreateAlertingRules() {
	expr1, err := testParser.ParseExpr(`absent(test_metric3) != 1`)
	require.NoError(m.testing, err)
	expr2, err := testParser.ParseExpr(`up == 1`)
	require.NoError(m.testing, err)
	expr3, err := testParser.ParseExpr(`vector(1)`)
	require.NoError(m.testing, err)

	rule1 := rules.NewAlertingRule(
		"test_metric3",
		expr1,
		time.Second,
		0,
		labels.Labels{},
		labels.Labels{},
		labels.Labels{},
		"",
		true,
		promslog.NewNopLogger(),
	)
	rule2 := rules.NewAlertingRule(
		"test_metric4",
		expr2,
		time.Second,
		0,
		labels.Labels{},
		labels.Labels{},
		labels.Labels{},
		"",
		true,
		promslog.NewNopLogger(),
	)
	rule3 := rules.NewAlertingRule(
		"test_metric5",
		expr3,
		time.Second,
		0,
		labels.FromStrings("name", "tm5"),
		labels.Labels{},
		labels.FromStrings("name", "tm5"),
		"",
		false,
		promslog.NewNopLogger(),
	)
	rule4 := rules.NewAlertingRule(
		"test_metric6",
		expr2,
		time.Second,
		0,
		labels.FromStrings("testlabel", "rule"),
		labels.Labels{},
		labels.Labels{},
		"",
		true,
		promslog.NewNopLogger(),
	)
	rule5 := rules.NewAlertingRule(
		"test_metric7",
		expr2,
		time.Second,
		0,
		labels.FromStrings("templatedlabel", "{{ $externalURL }}"),
		labels.Labels{},
		labels.Labels{},
		"",
		true,
		promslog.NewNopLogger(),
	)
	var r []*rules.AlertingRule
	r = append(r, rule1)
	r = append(r, rule2)
	r = append(r, rule3)
	r = append(r, rule4)
	r = append(r, rule5)
	m.alertingRules = r
}

func (m *rulesRetrieverMock) CreateRuleGroups() {
	m.CreateAlertingRules()
	arules := m.AlertingRules()
	// Create separate storage for recordings to not pollute the main one.
	s := teststorage.New(m.testing)

	engineOpts := promql.EngineOpts{
		Logger:     nil,
		Reg:        nil,
		MaxSamples: 10,
		Timeout:    100 * time.Second,
	}
	engine := promqltest.NewTestEngineWithOpts(m.testing, engineOpts)
	opts := &rules.ManagerOptions{
		QueryFunc:    rules.EngineQueryFunc(engine, s),
		AppendableV2: s,
		Context:      context.Background(),
		Logger:       promslog.NewNopLogger(),
		NotifyFunc:   func(context.Context, string, ...*rules.Alert) {},
	}

	var r []rules.Rule

	for _, alertrule := range arules {
		r = append(r, alertrule)
	}

	recordingExpr, err := testParser.ParseExpr(`vector(1)`)
	require.NoError(m.testing, err, "unable to parse alert expression")
	recordingRule := rules.NewRecordingRule("recording-rule-1", recordingExpr, labels.Labels{})
	recordingRule2 := rules.NewRecordingRule("recording-rule-2", recordingExpr, labels.FromStrings("testlabel", "rule"))
	r = append(r, recordingRule)
	r = append(r, recordingRule2)

	group := rules.NewGroup(rules.GroupOptions{
		Name:          "grp",
		File:          "/path/to/file",
		Interval:      time.Second,
		Rules:         r,
		ShouldRestore: false,
		Opts:          opts,
	})
	group2 := rules.NewGroup(rules.GroupOptions{
		Name:          "grp2",
		File:          "/path/to/file",
		Interval:      time.Second,
		Rules:         []rules.Rule{r[0]},
		ShouldRestore: false,
		Opts:          opts,
	})
	m.ruleGroups = []*rules.Group{group, group2}
}

func (m *rulesRetrieverMock) AlertingRules() []*rules.AlertingRule {
	return m.alertingRules
}

func (m *rulesRetrieverMock) RuleGroups() []*rules.Group {
	return m.ruleGroups
}

func (m *rulesRetrieverMock) toFactory() func(context.Context) RulesRetriever {
	return func(context.Context) RulesRetriever { return m }
}

var samplePrometheusCfg = config.Config{
	GlobalConfig:       config.GlobalConfig{},
	AlertingConfig:     config.AlertingConfig{},
	RuleFiles:          []string{},
	ScrapeConfigs:      []*config.ScrapeConfig{},
	RemoteWriteConfigs: []*config.RemoteWriteConfig{},
	RemoteReadConfigs:  []*config.RemoteReadConfig{},
	OTLPConfig:         config.OTLPConfig{},
}

var sampleFlagMap = map[string]string{
	"flag1": "value1",
	"flag2": "value2",
}

func appendExemplars(t testing.TB, s storage.Storage, ex []exemplar.QueryResult) {
	t.Helper()

	app := s.AppenderV2(t.Context())
	exApp, ok := app.(storage.ExemplarAppenderV2)
	require.True(t, ok)
	for _, ed := range ex {
		_, err := exApp.AppendExemplars(0, ed.SeriesLabels, ed.Exemplars)
		require.NoError(t, err)
	}
	require.NoError(t, app.Commit())
}

func TestEndpoints(t *testing.T) {
	s := promqltest.LoadedStorage(t, `
		load 1m
			test_metric1{foo="bar"} 0+100x100
			test_metric1{foo="boo"} 1+0x100
			test_metric2{foo="boo"} 1+0x100
			test_metric3{foo="bar", dup="1"} 1+0x100
			test_metric3{foo="boo", dup="1"} 1+0x100
			test_metric4{foo="bar", dup="1"} 1+0x100
			test_metric4{foo="boo", dup="1"} 1+0x100
			test_metric4{foo="boo"} 1+0x100
			test_metric5{"host.name"="localhost"} 1+0x100
			test_metric5{"junk\n{},=:  chars"="bar"} 1+0x100
	`)

	// Add exemplar testdata here, given promqltest does not support exemplars.
	start := time.Unix(0, 0)
	exemplars := []exemplar.QueryResult{
		{
			SeriesLabels: labels.FromStrings("__name__", "test_metric3", "foo", "boo", "dup", "1"),
			Exemplars: []exemplar.Exemplar{
				{
					Labels: labels.FromStrings("id", "abc"),
					Value:  10,
					Ts:     timestamp.FromTime(start.Add(2 * time.Second)),
				},
			},
		},
		{
			SeriesLabels: labels.FromStrings("__name__", "test_metric4", "foo", "bar", "dup", "1"),
			Exemplars: []exemplar.Exemplar{
				{
					Labels: labels.FromStrings("id", "lul"),
					Value:  10,
					Ts:     timestamp.FromTime(start.Add(4 * time.Second)),
				},
			},
		},
		{
			SeriesLabels: labels.FromStrings("__name__", "test_metric3", "foo", "boo", "dup", "1"),
			Exemplars: []exemplar.Exemplar{
				{
					Labels: labels.FromStrings("id", "abc2"),
					Value:  10,
					Ts:     timestamp.FromTime(start.Add(4053 * time.Millisecond)),
				},
			},
		},
		{
			SeriesLabels: labels.FromStrings("__name__", "test_metric4", "foo", "bar", "dup", "1"),
			Exemplars: []exemplar.Exemplar{
				{
					Labels: labels.FromStrings("id", "lul2"),
					Value:  10,
					Ts:     timestamp.FromTime(start.Add(4153 * time.Millisecond)),
				},
			},
		},
	}
	appendExemplars(t, s, exemplars)

	now := time.Now()
	ng := testEngine(t)
	t.Run("local", func(t *testing.T) {
		algr := rulesRetrieverMock{testing: t}

		algr.CreateAlertingRules()
		algr.CreateRuleGroups()

		g := algr.RuleGroups()
		g[0].Eval(context.Background(), time.Now())

		testTargetRetriever := setupTestTargetRetriever(t)

		api := &API{
			Queryable:             s,
			QueryEngine:           ng,
			ExemplarQueryable:     s,
			targetRetriever:       testTargetRetriever.toFactory(),
			alertmanagerRetriever: testAlertmanagerRetriever{}.toFactory(),
			flagsMap:              sampleFlagMap,
			now:                   func() time.Time { return now },
			config:                func() config.Config { return samplePrometheusCfg },
			ready:                 func(f http.HandlerFunc) http.HandlerFunc { return f },
			rulesRetriever:        algr.toFactory(),
			parser:                testParser,
		}
		testEndpoints(t, api, testTargetRetriever, true)
	})

	// Run all the API tests against an API that is wired to forward queries via
	// the remote read client to a test server, which in turn sends them to the
	// data from the test storage.
	t.Run("remote", func(t *testing.T) {
		server := setupRemote(s)
		defer server.Close()

		u, err := url.Parse(server.URL)
		require.NoError(t, err)

		al := promslog.NewLevel()
		require.NoError(t, al.Set("debug"))

		af := promslog.NewFormat()
		require.NoError(t, af.Set("logfmt"))

		promslogConfig := promslog.Config{
			Level:  al,
			Format: af,
		}

		dbDir := t.TempDir()

		remote := remote.NewStorage(promslog.New(&promslogConfig), prometheus.DefaultRegisterer, func() (int64, error) {
			return 0, nil
		}, dbDir, 1*time.Second, nil, false, false, false, false)
		t.Cleanup(func() { _ = remote.Close() })

		err = remote.ApplyConfig(&config.Config{
			RemoteReadConfigs: []*config.RemoteReadConfig{
				{
					URL:           &config_util.URL{URL: u},
					RemoteTimeout: model.Duration(1 * time.Second),
					ReadRecent:    true,
				},
			},
		})
		require.NoError(t, err)

		algr := rulesRetrieverMock{testing: t}

		algr.CreateAlertingRules()
		algr.CreateRuleGroups()

		g := algr.RuleGroups()
		g[0].Eval(context.Background(), time.Now())

		testTargetRetriever := setupTestTargetRetriever(t)

		api := &API{
			Queryable:             remote,
			QueryEngine:           ng,
			ExemplarQueryable:     s,
			targetRetriever:       testTargetRetriever.toFactory(),
			alertmanagerRetriever: testAlertmanagerRetriever{}.toFactory(),
			flagsMap:              sampleFlagMap,
			now:                   func() time.Time { return now },
			config:                func() config.Config { return samplePrometheusCfg },
			ready:                 func(f http.HandlerFunc) http.HandlerFunc { return f },
			rulesRetriever:        algr.toFactory(),
			parser:                testParser,
		}
		testEndpoints(t, api, testTargetRetriever, false)
	})
}

func TestScrapePoolConfig(t *testing.T) {
	api := &API{targetRetriever: (&testTargetRetriever{}).toFactory()}

	t.Run("returns redacted effective config", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?scrapePool=testpool", http.NoBody)
		res := api.scrapePoolConfig(req)

		require.Nil(t, res.err)
		cfg, ok := res.data.(*prometheusConfig)
		require.True(t, ok)
		require.Contains(t, cfg.YAML, "job_name: testpool")
		require.Contains(t, cfg.YAML, "credentials: <secret>")
		require.NotContains(t, cfg.YAML, "credential helper secret")
	})

	t.Run("requires scrape pool", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
		res := api.scrapePoolConfig(req)

		assertAPIError(t, res.err, errorBadData)
		require.EqualError(t, res.err.err, "no scrapePool parameter provided")
	})

	t.Run("reports unknown scrape pool", func(t *testing.T) {
		api := &API{
			targetRetriever: (&testTargetRetriever{
				scrapePoolConfigErr: errors.New("scrape pool not found"),
			}).toFactory(),
		}
		req := httptest.NewRequest(http.MethodGet, "/?scrapePool=missing", http.NoBody)
		res := api.scrapePoolConfig(req)

		assertAPIError(t, res.err, errorBadData)
		require.EqualError(t, res.err.err, "error retrieving scrape config: scrape pool not found")
	})
}

type byLabels []labels.Labels

func (b byLabels) Len() int           { return len(b) }
func (b byLabels) Swap(i, j int)      { b[i], b[j] = b[j], b[i] }
func (b byLabels) Less(i, j int) bool { return labels.Compare(b[i], b[j]) < 0 }

func TestGetSeries(t *testing.T) {
	// TestEndpoints doesn't have enough label names to test api.labelNames
	// endpoint properly. Hence we test it separately.
	s := promqltest.LoadedStorage(t, `
		load 1m
			test_metric1{foo1="bar", baz="abc"} 0+100x100
			test_metric1{foo2="boo"} 1+0x100
			test_metric2{foo="boo"} 1+0x100
			test_metric2{foo="boo", xyz="qwerty"} 1+0x100
			test_metric2{foo="baz", abc="qwerty"} 1+0x100
	`)

	api := &API{
		Queryable: s,
		parser:    testParser,
	}
	request := func(method string, matchers ...string) (*http.Request, error) {
		u, err := url.Parse("http://example.com")
		require.NoError(t, err)
		q := u.Query()
		for _, matcher := range matchers {
			q.Add("match[]", matcher)
		}
		u.RawQuery = q.Encode()

		r, err := http.NewRequest(method, u.String(), http.NoBody)
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return r, err
	}

	for _, tc := range []struct {
		name              string
		api               *API
		matchers          []string
		expected          []labels.Labels
		expectedErrorType errorType
	}{
		{
			name:              "no matchers",
			expectedErrorType: errorBadData,
			api:               api,
		},
		{
			name:     "non empty label matcher",
			matchers: []string{`{foo=~".+"}`},
			expected: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "abc", "qwerty", "foo", "baz"),
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
				labels.FromStrings("__name__", "test_metric2", "foo", "boo", "xyz", "qwerty"),
			},
			api: api,
		},
		{
			name:     "exact label matcher",
			matchers: []string{`{foo="boo"}`},
			expected: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
				labels.FromStrings("__name__", "test_metric2", "foo", "boo", "xyz", "qwerty"),
			},
			api: api,
		},
		{
			name:     "two matchers",
			matchers: []string{`{foo="boo"}`, `{foo="baz"}`},
			expected: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "abc", "qwerty", "foo", "baz"),
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
				labels.FromStrings("__name__", "test_metric2", "foo", "boo", "xyz", "qwerty"),
			},
			api: api,
		},
		{
			name:              "exec error type",
			matchers:          []string{`{foo="boo"}`, `{foo="baz"}`},
			expectedErrorType: errorExec,
			api: &API{
				Queryable: errorTestQueryable{err: errors.New("generic")},
				parser:    testParser,
			},
		},
		{
			name:              "storage error type",
			matchers:          []string{`{foo="boo"}`, `{foo="baz"}`},
			expectedErrorType: errorInternal,
			api: &API{
				Queryable: errorTestQueryable{err: promql.ErrStorage{Err: errors.New("generic")}},
				parser:    testParser,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			req, err := request(http.MethodGet, tc.matchers...)
			require.NoError(t, err)
			res := tc.api.series(req.WithContext(ctx))
			assertAPIError(t, res.err, tc.expectedErrorType)
			if tc.expectedErrorType == errorNone {
				r := res.data.([]labels.Labels)
				sort.Sort(byLabels(tc.expected))
				sort.Sort(byLabels(r))
				testutil.RequireEqual(t, tc.expected, r)
			}
		})
	}
}

func TestQueryExemplars(t *testing.T) {
	start := time.Unix(0, 0)
	s := promqltest.LoadedStorage(t, `
		load 1m
			test_metric1{foo="bar"} 0+100x100
			test_metric1{foo="boo"} 1+0x100
			test_metric2{foo="boo"} 1+0x100
			test_metric3{foo="bar", dup="1"} 1+0x100
			test_metric3{foo="boo", dup="1"} 1+0x100
			test_metric4{foo="bar", dup="1"} 1+0x100
			test_metric4{foo="boo", dup="1"} 1+0x100
			test_metric4{foo="boo"} 1+0x100
	`)

	api := &API{
		Queryable:         s,
		QueryEngine:       testEngine(t),
		ExemplarQueryable: s,
		parser:            testParser,
	}

	request := func(method string, qs url.Values) (*http.Request, error) {
		u, err := url.Parse("http://example.com")
		require.NoError(t, err)
		u.RawQuery = qs.Encode()
		r, err := http.NewRequest(method, u.String(), http.NoBody)
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return r, err
	}

	for _, tc := range []struct {
		name              string
		query             url.Values
		exemplars         []exemplar.QueryResult
		api               *API
		expectedErrorType errorType
	}{
		{
			name: "no error",
			api:  api,
			query: url.Values{
				"query": []string{`test_metric3{foo="boo"} - test_metric4{foo="bar"}`},
				"start": []string{"0"},
				"end":   []string{"4"},
			},
			exemplars: []exemplar.QueryResult{
				{
					SeriesLabels: labels.FromStrings("__name__", "test_metric3", "foo", "boo", "dup", "1"),
					Exemplars: []exemplar.Exemplar{
						{
							Labels: labels.FromStrings("id", "abc"),
							Value:  10,
							Ts:     timestamp.FromTime(start.Add(0 * time.Second)),
						},
					},
				},
				{
					SeriesLabels: labels.FromStrings("__name__", "test_metric4", "foo", "bar", "dup", "1"),
					Exemplars: []exemplar.Exemplar{
						{
							Labels: labels.FromStrings("id", "lul"),
							Value:  10,
							Ts:     timestamp.FromTime(start.Add(3 * time.Second)),
						},
					},
				},
			},
		},
		{
			name:              "should return errorExec upon genetic error",
			expectedErrorType: errorExec,
			api: &API{
				ExemplarQueryable: errorTestQueryable{err: errors.New("generic")},
				parser:            testParser,
			},
			query: url.Values{
				"query": []string{`test_metric3{foo="boo"} - test_metric4{foo="bar"}`},
				"start": []string{"0"},
				"end":   []string{"4"},
			},
		},
		{
			name:              "should return errorInternal err type is ErrStorage",
			expectedErrorType: errorInternal,
			api: &API{
				ExemplarQueryable: errorTestQueryable{err: promql.ErrStorage{Err: errors.New("generic")}},
				parser:            testParser,
			},
			query: url.Values{
				"query": []string{`test_metric3{foo="boo"} - test_metric4{foo="bar"}`},
				"start": []string{"0"},
				"end":   []string{"4"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			es := s
			ctx := context.Background()

			appendExemplars(t, es, tc.exemplars)

			req, err := request(http.MethodGet, tc.query)
			require.NoError(t, err)
			res := tc.api.queryExemplars(req.WithContext(ctx))
			assertAPIError(t, res.err, tc.expectedErrorType)

			if tc.expectedErrorType == errorNone {
				assertAPIResponse(t, res.data, tc.exemplars)
			}
		})
	}
}

func TestLabelNames(t *testing.T) {
	// TestEndpoints doesn't have enough label names to test api.labelNames
	// endpoint properly. Hence we test it separately.
	s := promqltest.LoadedStorage(t, `
		load 1m
			test_metric1{foo1="bar", baz="abc"} 0+100x100
			test_metric1{foo2="boo"} 1+0x100
			test_metric2{foo="boo"} 1+0x100
			test_metric2{foo="boo", xyz="qwerty"} 1+0x100
			test_metric2{foo="baz", abc="qwerty"} 1+0x100
	`)

	api := &API{
		Queryable: s,
		parser:    testParser,
	}
	request := func(method, limit string, matchers ...string) (*http.Request, error) {
		u, err := url.Parse("http://example.com")
		require.NoError(t, err)
		q := u.Query()
		for _, matcher := range matchers {
			q.Add("match[]", matcher)
		}
		if limit != "" {
			q.Add("limit", limit)
		}
		u.RawQuery = q.Encode()

		r, err := http.NewRequest(method, u.String(), http.NoBody)
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return r, err
	}

	for _, tc := range []struct {
		name              string
		api               *API
		matchers          []string
		limit             string
		expected          []string
		expectedErrorType errorType
	}{
		{
			name:     "no matchers",
			expected: []string{"__name__", "abc", "baz", "foo", "foo1", "foo2", "xyz"},
			api:      api,
		},
		{
			name:     "non empty label matcher",
			matchers: []string{`{foo=~".+"}`},
			expected: []string{"__name__", "abc", "foo", "xyz"},
			api:      api,
		},
		{
			name:     "non empty label matcher with limit",
			matchers: []string{`{foo=~".+"}`},
			expected: []string{"__name__", "abc"},
			limit:    "2",
			api:      api,
		},
		{
			name:     "exact label matcher",
			matchers: []string{`{foo="boo"}`},
			expected: []string{"__name__", "foo", "xyz"},
			api:      api,
		},
		{
			name:     "two matchers",
			matchers: []string{`{foo="boo"}`, `{foo="baz"}`},
			expected: []string{"__name__", "abc", "foo", "xyz"},
			api:      api,
		},
		{
			name:              "exec error type",
			matchers:          []string{`{foo="boo"}`, `{foo="baz"}`},
			expectedErrorType: errorExec,
			api: &API{
				Queryable: errorTestQueryable{err: errors.New("generic")},
				parser:    testParser,
			},
		},
		{
			name:              "storage error type",
			matchers:          []string{`{foo="boo"}`, `{foo="baz"}`},
			expectedErrorType: errorInternal,
			api: &API{
				Queryable: errorTestQueryable{err: promql.ErrStorage{Err: errors.New("generic")}},
				parser:    testParser,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				ctx := context.Background()
				req, err := request(method, tc.limit, tc.matchers...)
				require.NoError(t, err)
				res := tc.api.labelNames(req.WithContext(ctx))
				assertAPIError(t, res.err, tc.expectedErrorType)
				if tc.expectedErrorType == errorNone {
					assertAPIResponse(t, res.data, tc.expected)
				}
			}
		})
	}
}

// infoLabelsResult detects any regression to the removed combined response shape.
type infoLabelsResult struct {
	Name       string          `json:"name"`
	Score      *float64        `json:"score,omitempty"`
	WireValues json.RawMessage `json:"values,omitempty"`
}

func TestInfoLabelSearchRoutes(t *testing.T) {
	api := minimalSearchAPI()
	api.Queryable = promqltest.LoadedStorage(t, `
		load 1m
			target_info{job="api", instance="one", env="prod", version="2.0"} 1+0x130
			target_info{job="api", instance="two", env="staging", version="3.0", region="eu"} 1+0x130
			target_info{job="node", instance="three", env="prod", version="4.0", zone="a"} 1+0x130
			up{job="api", instance="one"} 1+0x130
			up{job="api", instance="two"} 1+0x130
			up{job="node", instance="three"} 1+0x130
	`)
	api.QueryEngine = testEngine(t)
	api.enableExperimentalFunctions = true
	api.queryTimeoutFlag = 2 * time.Minute
	router := route.New().WithPrefix("/api/v1")
	api.Register(router)

	for _, tc := range []struct {
		path                string
		label               string
		expected            []map[string]string
		expectedWithoutExpr []map[string]string
	}{
		{
			path:                "/api/v1/search/info_labels",
			expected:            []map[string]string{{"name": "env"}, {"name": "version"}},
			expectedWithoutExpr: []map[string]string{{"name": "env"}, {"name": "version"}, {"name": "zone"}},
		},
		{
			path:                "/api/v1/search/info_label_values",
			label:               "version",
			expected:            []map[string]string{{"value": "2.0"}},
			expectedWithoutExpr: []map[string]string{{"value": "2.0"}, {"value": "4.0"}},
		},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, withExpr := range []bool{false, true} {
				for _, oversizedBatch := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/expr=%t/oversized_batch=%t", strings.ToLower(method), strings.TrimPrefix(tc.path, "/api/v1/"), withExpr, oversizedBatch), func(t *testing.T) {
						params := url.Values{
							"data_match[]": {`env="prod"`},
							"sort_by":      {"alpha"},
						}
						expected := tc.expectedWithoutExpr
						if withExpr {
							params.Set("expr", `up{job="api"}`)
							expected = tc.expected
						}
						hasMore := false
						if oversizedBatch {
							params.Set("batch_size", strconv.Itoa(math.MaxInt))
							params.Set("limit", "1")
							hasMore = len(expected) > 1
							expected = expected[:1]
						}
						if tc.label != "" {
							params.Set("label", tc.label)
						}
						rec := httptest.NewRecorder()
						router.ServeHTTP(rec, searchEndpointRequest(t, method, tc.path, params))
						require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
						require.Equal(t, "application/x-ndjson; charset=utf-8", rec.Header().Get("Content-Type"))
						records, trailer, errLine := parseInfoSearchNDJSON[map[string]string](t, rec.Body.String())
						require.Nil(t, errLine)
						require.Equal(t, expected, records)
						require.Equal(t, &searchTrailer{Status: "success", HasMore: hasMore, Returned: len(expected)}, trailer)
					})
				}
			}
		}
	}
}

func TestInfoLabelSearchBatching(t *testing.T) {
	results := make([]storage.SearchResult, 1002)
	for i := range results {
		results[i].Value = fmt.Sprintf("value_%04d", i)
	}
	for _, tc := range []struct {
		path  string
		field string
		label string
	}{
		{path: "/api/v1/search/info_labels", field: "name"},
		{path: "/api/v1/search/info_label_values", field: "value", label: "version"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, limit := range []int{1001, 1002} {
				t.Run(fmt.Sprintf("%s/%s/limit=%d", strings.ToLower(method), strings.TrimPrefix(tc.path, "/api/v1/"), limit), func(t *testing.T) {
					api := minimalSearchAPI()
					api.enableExperimentalFunctions = true
					api.queryTimeoutFlag = time.Minute
					api.Queryable = errorTestQueryable{q: fixedSearchQuerier{rs: storage.NewSearchResultSetFromSlice(results, nil)}}
					router := route.New().WithPrefix("/api/v1")
					api.Register(router)
					params := url.Values{"batch_size": {"10000"}, "limit": {strconv.Itoa(limit)}}
					if tc.label != "" {
						params.Set("label", tc.label)
					}
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, searchEndpointRequest(t, method, tc.path, params))
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Equal(t, "application/x-ndjson; charset=utf-8", rec.Header().Get("Content-Type"))
					lines := parseNDJSON(t, rec.Body.String())
					require.Len(t, lines, 3)
					var records []map[string]string
					for i, size := range []int{1000, limit - 1000} {
						var batch searchBatch[map[string]string]
						require.NoError(t, json.Unmarshal(lines[i], &batch))
						require.Len(t, batch.Results, size)
						records = append(records, batch.Results...)
					}
					expected := make([]map[string]string, limit)
					for i := range expected {
						expected[i] = map[string]string{tc.field: results[i].Value}
					}
					require.Equal(t, expected, records)
					var trailer searchTrailer
					require.NoError(t, json.Unmarshal(lines[2], &trailer))
					require.Equal(t, searchTrailer{Status: "success", HasMore: limit < len(results), Returned: min(limit, len(results))}, trailer)
				})
			}
		}
	}
}

type infoLabelSearchTestCase[T any] struct {
	name              string
	params            url.Values
	expected          []T
	expectedHasMore   bool
	expectedHTTPCode  int
	expectedErrorType errorType
	configure         func(*testing.T, *API)
}

func runInfoLabelSearchCases[T any](t *testing.T, base *API, path string, handler func(*API, http.ResponseWriter, *http.Request), cases []infoLabelSearchTestCase[T], checkRecords func(*testing.T, []T)) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(method, func(t *testing.T) {
					api := *base
					if tc.configure != nil {
						tc.configure(t, &api)
					}
					params := url.Values{}
					for name, values := range tc.params {
						params[name] = append([]string(nil), values...)
					}
					rec := httptest.NewRecorder()
					handler(&api, rec, searchEndpointRequest(t, method, path, params))
					if tc.expectedErrorType != errorNone {
						require.Equal(t, tc.expectedHTTPCode, rec.Code, rec.Body.String())
						var response Response
						require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
						require.Equal(t, statusError, response.Status)
						require.Equal(t, tc.expectedErrorType.str, response.ErrorType)
						return
					}
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Equal(t, "application/x-ndjson; charset=utf-8", rec.Header().Get("Content-Type"))
					records, trailer, errLine := parseInfoSearchNDJSON[T](t, rec.Body.String())
					require.Nil(t, errLine)
					require.NotNil(t, trailer)
					require.Equal(t, "success", trailer.Status)
					require.Equal(t, tc.expectedHasMore, trailer.HasMore)
					require.Equal(t, tc.expected, records)
					if checkRecords != nil {
						checkRecords(t, records)
					}
				})
			}
		})
	}
}

func TestInfoLabelSearch(t *testing.T) {
	queryable := promqltest.LoadedStorage(t, `
		load 1m
			target_info{job="prometheus", instance="localhost:9090", version="2.0", env="prod"} 1+0x130
			target_info{job="prometheus", instance="localhost:9091", version="2.1", env="staging"} 1+0x130
			target_info{job="node", instance="node1:9100", version="1.0", region="us-east"} 1+0x130
			http_requests_total{job="prometheus", instance="localhost:9090"} 100+0x130
			http_requests_total{job="prometheus", instance="localhost:9091"} 200+0x130
			http_requests_total{job="node", instance="node1:9100"} 50+0x130
			custom_info{job="app", instance="app1:8080", custom_label="custom_value"} 1+0x130
	`)
	api := minimalSearchAPI()
	api.Queryable = queryable
	api.QueryEngine = testEngine(t)
	api.enableExperimentalFunctions = true
	api.queryTimeoutFlag = 2 * time.Minute
	tooManyMatchers := url.Values{}
	for i := 0; i <= maxInfoMatchersPerRequest; i++ {
		tooManyMatchers.Add("data_match[]", fmt.Sprintf(`label_%d="value"`, i))
	}
	t.Run("names", func(t *testing.T) {
		runInfoLabelSearchCases(t, api, "/api/v1/search/info_labels", (*API).infoLabels, []infoLabelSearchTestCase[infoLabelsResult]{
			{
				name: "all target_info labels without filter",
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "region"},
					{Name: "version"},
				},
			},
			{
				name:   "filter by job=prometheus using expr",
				params: url.Values{"expr": {`http_requests_total{job="prometheus"}`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "version"},
				},
			},
			{
				name:   "filter by specific instance using expr",
				params: url.Values{"expr": {`http_requests_total{instance="localhost:9090"}`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "version"},
				},
			},
			{
				name:   "filter with aggregation expression",
				params: url.Values{"expr": {`sum by (job, instance) (http_requests_total{job="prometheus", instance="localhost:9090"})`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "version"},
				},
			},
			{
				name:   "filter with regex in expr",
				params: url.Values{"expr": {`http_requests_total{job=~"prometheus|node", instance=~"localhost:9090|node1:9100"}`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "region"},
					{Name: "version"},
				},
			},
			{
				name:   "custom info metric with __name__ data_match[]",
				params: url.Values{"data_match[]": {`__name__="custom_info"`}},
				expected: []infoLabelsResult{
					{Name: "custom_label"},
				},
			},
			{
				name:     "non-existent info metric",
				params:   url.Values{"data_match[]": {`__name__="nonexistent_info"`}},
				expected: []infoLabelsResult{},
			},
			{
				name:   "regex match on info metric name",
				params: url.Values{"data_match[]": {`__name__=~".*_info"`}},
				expected: []infoLabelsResult{
					{Name: "custom_label"},
					{Name: "env"},
					{Name: "region"},
					{Name: "version"},
				},
			},
			{
				name:   "negated match on info metric",
				params: url.Values{"data_match[]": {`__name__!="custom_info"`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "region"},
					{Name: "version"},
				},
			},
			{
				name:   "multiple metric matchers are ANDed",
				params: url.Values{"data_match[]": {`__name__=~".+_info"`, `__name__!~"custom.*"`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "region"},
					{Name: "version"},
				},
			},
			{
				name:     "exact empty metric matcher is accepted",
				params:   url.Values{"data_match[]": {`__name__=""`}},
				expected: []infoLabelsResult{},
			},
			{
				name:   "data matcher scopes info series",
				params: url.Values{"data_match[]": {`env="prod"`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "version"},
				},
			},
			{
				name:   "name and data matchers share data_match[]",
				params: url.Values{"data_match[]": {`__name__=~".+_info"`, `env="prod"`}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "version"},
				},
			},
			{
				name:     "no matching expr results",
				params:   url.Values{"expr": {`http_requests_total{job="nonexistent"}`}},
				expected: []infoLabelsResult{},
			},
			{
				name:     "time controls expression evaluation",
				params:   url.Values{"expr": {`http_requests_total{job="prometheus"}`}, "time": {"20000"}},
				expected: []infoLabelsResult{},
			},
			{
				name:   "limit truncates label names and sets has_more",
				params: url.Values{"limit": {"2"}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "region"},
				},
				expectedHasMore: true,
			},
			{
				name:            "omitted limit honors lower operator maximum",
				configure:       func(_ *testing.T, api *API) { api.maxSearchLimit = 1 },
				expected:        []infoLabelsResult{{Name: "env"}},
				expectedHasMore: true,
			},
			{
				name:   "search=ver matches version only",
				params: url.Values{"search": {"ver"}},
				expected: []infoLabelsResult{
					{Name: "version"},
				},
			},
			{
				name:     "default fuzzy algorithm matches name subsequences",
				params:   url.Values{"search": {"rg"}},
				expected: []infoLabelsResult{{Name: "region"}},
			},
			{
				name:   "search=env exact match",
				params: url.Values{"search": {"env"}},
				expected: []infoLabelsResult{
					{Name: "env"},
				},
			},
			{
				name:   "search=ion position ordering with sort_by=score",
				params: url.Values{"search": {"ion"}, "sort_by": {"score"}},
				expected: []infoLabelsResult{
					{Name: "region"},
					{Name: "version"},
				},
			},
			{
				name:     "search=zzz no matches",
				params:   url.Values{"search": {"zzz"}},
				expected: []infoLabelsResult{},
			},
			{
				// Default case_sensitive=true (search-api convention); "ENV"
				// does not match "env" without case_sensitive=false.
				name:     "search=ENV case-sensitive default rejects",
				params:   url.Values{"search": {"ENV"}},
				expected: []infoLabelsResult{},
			},
			{
				name:   "search=ENV case_sensitive=false matches env",
				params: url.Values{"search": {"ENV"}, "case_sensitive": {"false"}},
				expected: []infoLabelsResult{
					{Name: "env"},
				},
			},
			{
				name:   "sort_by=alpha sort_dir=dsc reverses alphabetical order",
				params: url.Values{"sort_by": {"alpha"}, "sort_dir": {"dsc"}},
				expected: []infoLabelsResult{
					{Name: "version"},
					{Name: "region"},
					{Name: "env"},
				},
			},
			{
				name:   "search with OR expression matches",
				params: url.Values{"search": {"env OR region"}},
				expected: []infoLabelsResult{
					{Name: "env"},
					{Name: "region"},
				},
			},
			{
				name:   "threshold + jarowinkler accepts near-matches",
				params: url.Values{"search": {"envi"}, "algorithm": {"jarowinkler"}, "threshold": {"80"}},
				expected: []infoLabelsResult{
					// "env" is close enough to "envi" under Jaro-Winkler at
					// threshold 0.8; "region" and "version" are not.
					{Name: "env"},
				},
			},
			{
				name:   "include_score=true surfaces scores",
				params: url.Values{"search": {"env"}, "include_score": {"true"}},
				expected: []infoLabelsResult{
					{Name: "env", Score: float64Ptr(1.0)},
				},
			},
			{
				name:              "invalid data_match[] returns 400",
				params:            url.Values{"data_match[]": {`__name__=~"["`}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "matcher value must contain exactly one matcher",
				params:            url.Values{"data_match[]": {`env="prod",version="2.0"`}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "matcher count is bounded",
				params:            tooManyMatchers,
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "invalid expr parameter",
				params:            url.Values{"expr": {`invalid{`}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "invalid expression evaluation time",
				params:            url.Values{"time": {"not-a-time"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "expression still validates start syntax",
				params:            url.Values{"expr": {"up"}, "start": {"not-a-time"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "expression still validates end syntax",
				params:            url.Values{"expr": {"up"}, "end": {"not-a-time"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "inverted range without expression is rejected",
				params:            url.Values{"start": {"7200"}, "end": {"3600"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "scalar expr returns error",
				params:            url.Values{"expr": {`1+1`}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "matrix expr returns error",
				params:            url.Values{"expr": {`http_requests_total[5m]`}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "match[] is rejected",
				params:            url.Values{"match[]": {`{job="prometheus"}`}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "label is rejected on name endpoint",
				params:            url.Values{"label": {"version"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "sort_by=score without search is rejected",
				params:            url.Values{"sort_by": {"score"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "exec error from queryable",
				params:            url.Values{},
				configure:         func(_ *testing.T, api *API) { api.Queryable = errorTestQueryable{err: errors.New("generic")} },
				expectedErrorType: errorExec,
				expectedHTTPCode:  http.StatusUnprocessableEntity,
			},
			{
				// errorUnavailable maps to HTTP 500 via getDefaultErrorCode —
				// same as the search-api flow when the gate is disabled.
				name:              "search-api flag disabled returns errorUnavailable",
				params:            url.Values{},
				configure:         func(_ *testing.T, api *API) { api.enableSearch = false },
				expectedErrorType: errorUnavailable,
				expectedHTTPCode:  http.StatusInternalServerError,
			},
			{
				// /search/info_labels is dual-gated; the experimental-functions flag
				// must also be enabled because the endpoint only exists to
				// serve info() autocomplete.
				name:              "experimental-functions flag disabled returns errorUnavailable",
				params:            url.Values{},
				configure:         func(_ *testing.T, api *API) { api.enableExperimentalFunctions = false },
				expectedErrorType: errorUnavailable,
				expectedHTTPCode:  http.StatusInternalServerError,
			},
			{
				name:              "agent mode is unavailable",
				params:            url.Values{},
				configure:         func(_ *testing.T, api *API) { api.isAgent = true },
				expectedErrorType: errorExec,
				expectedHTTPCode:  http.StatusUnprocessableEntity,
			},
			{
				name:              "unsupported primary storage is unavailable",
				configure:         func(_ *testing.T, api *API) { api.Queryable = errorTestQueryable{q: errorTestQuerier{}} },
				expectedErrorType: errorUnavailable,
				expectedHTTPCode:  http.StatusInternalServerError,
			},
		}, func(t *testing.T, records []infoLabelsResult) {
			for _, record := range records {
				require.Nil(t, record.WireValues, "name records must not contain values")
			}
		})
	})
	t.Run("values", func(t *testing.T) {
		runInfoLabelSearchCases(t, api, "/api/v1/search/info_label_values", (*API).infoLabelValues, []infoLabelSearchTestCase[searchLabelValueResult]{
			{
				name:     "all values for exact data label",
				params:   url.Values{"label": {"version"}},
				expected: []searchLabelValueResult{{Value: "1.0"}, {Value: "2.0"}, {Value: "2.1"}},
			},
			{
				name:     "expression scopes values",
				params:   url.Values{"label": {"version"}, "expr": {`http_requests_total{job="prometheus"}`}},
				expected: []searchLabelValueResult{{Value: "2.0"}, {Value: "2.1"}},
			},
			{
				name:     "expression ignores inverted search range",
				params:   url.Values{"label": {"version"}, "expr": {`http_requests_total{job="prometheus"}`}, "start": {"7200"}, "end": {"3600"}},
				expected: []searchLabelValueResult{{Value: "2.0"}, {Value: "2.1"}},
			},
			{
				name:     "name and data matchers scope values with same-label AND semantics",
				params:   url.Values{"label": {"version"}, "data_match[]": {`__name__="target_info"`, `env=~".+"`, `env!="staging"`}},
				expected: []searchLabelValueResult{{Value: "2.0"}},
			},
			{
				name:     "typed search filters values",
				params:   url.Values{"label": {"env"}, "search": {"STAG"}, "case_sensitive": {"false"}, "sort_by": {"score"}},
				expected: []searchLabelValueResult{{Value: "staging"}},
			},
			{
				name:     "default fuzzy algorithm matches value subsequences",
				params:   url.Values{"label": {"env"}, "search": {"pd"}},
				expected: []searchLabelValueResult{{Value: "prod"}},
			},
			{
				name:            "limit is value-specific and sets has_more",
				params:          url.Values{"label": {"version"}, "limit": {"2"}},
				expected:        []searchLabelValueResult{{Value: "1.0"}, {Value: "2.0"}},
				expectedHasMore: true,
			},
			{
				name:     "include_score surfaces value score",
				params:   url.Values{"label": {"env"}, "search": {"prod"}, "include_score": {"true"}},
				expected: []searchLabelValueResult{{Value: "prod", Score: float64Ptr(1)}},
			},
			{
				name:     "no identifying values returns complete empty stream",
				params:   url.Values{"label": {"version"}, "expr": {`http_requests_total{job="missing"}`}},
				expected: []searchLabelValueResult{},
			},
			{
				name:              "label is required",
				params:            url.Values{},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "metric name is not a data label",
				params:            url.Values{"label": {labels.MetricName}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "identifying label is rejected",
				params:            url.Values{"label": {"job"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "match is rejected",
				params:            url.Values{"label": {"version"}, "match[]": {"up"}},
				expectedErrorType: errorBadData,
				expectedHTTPCode:  http.StatusBadRequest,
			},
			{
				name:              "experimental function gate is required",
				params:            url.Values{"label": {"version"}},
				configure:         func(_ *testing.T, api *API) { api.enableExperimentalFunctions = false },
				expectedErrorType: errorUnavailable,
				expectedHTTPCode:  http.StatusInternalServerError,
			},
			{
				name:              "unsupported primary storage is unavailable",
				params:            url.Values{"label": {"version"}},
				configure:         func(_ *testing.T, api *API) { api.Queryable = errorTestQueryable{q: errorTestQuerier{}} },
				expectedErrorType: errorUnavailable,
				expectedHTTPCode:  http.StatusInternalServerError,
			},
		}, nil)
	})

	t.Run("secondary warnings", func(t *testing.T) {
		for _, noop := range []bool{false, true} {
			for _, endpoint := range []struct {
				path     string
				field    string
				expected []string
			}{
				{"/api/v1/search/info_labels", "name", []string{"env", "region", "version"}},
				{"/api/v1/search/info_label_values", "value", []string{"1.0", "2.0", "2.1"}},
			} {
				for _, method := range []string{http.MethodGet, http.MethodPost} {
					t.Run(fmt.Sprintf("noop=%t/%s/%s", noop, endpoint.field, method), func(t *testing.T) {
						api := *api
						var primary, root *closeCountingSearchQuerier
						var secondary *closeCountingQuerier
						api.Queryable = searchTestQueryable{Queryable: storage.QueryableFunc(func(mint, maxt int64) (storage.Querier, error) {
							q, err := queryable.Querier(mint, maxt)
							if err != nil {
								return nil, err
							}
							primary = &closeCountingSearchQuerier{closeCountingQuerier: &closeCountingQuerier{Querier: q}}
							secondaryQuerier := storage.NoopQuerier()
							if !noop {
								secondary = &closeCountingQuerier{Querier: errorTestQuerier{}}
								secondaryQuerier = secondary
							}
							merged := storage.NewMergeQuerier([]storage.Querier{primary}, []storage.Querier{secondaryQuerier}, storage.ChainedSeriesMerge)
							root = &closeCountingSearchQuerier{closeCountingQuerier: &closeCountingQuerier{Querier: merged}}
							return root, nil
						}), ChunkQueryable: queryable}
						params := url.Values{"batch_size": {"1"}}
						if endpoint.field == "value" {
							params.Set("label", "version")
						}
						router := route.New().WithPrefix("/api/v1")
						api.Register(router)
						rec := httptest.NewRecorder()
						router.ServeHTTP(rec, searchEndpointRequest(t, method, endpoint.path, params).WithContext(t.Context()))
						require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
						lines := parseNDJSON(t, rec.Body.String())
						require.GreaterOrEqual(t, len(lines), 2)
						var results, warnings []string
						for _, line := range lines[:len(lines)-1] {
							var batch searchBatch[map[string]string]
							require.NoError(t, json.Unmarshal(line, &batch))
							for _, result := range batch.Results {
								results = append(results, result[endpoint.field])
							}
							warnings = append(warnings, batch.Warnings...)
						}
						var trailer searchTrailer
						require.NoError(t, json.Unmarshal(lines[len(lines)-1], &trailer))
						require.Equal(t, "success", trailer.Status)
						require.False(t, trailer.HasMore)
						warnings = append(warnings, trailer.Warnings...)
						require.Equal(t, endpoint.expected, results)
						if noop {
							require.Empty(t, warnings)
						} else {
							require.Equal(t, []string{"search is not supported by a secondary storage backend; results may be incomplete"}, warnings)
							require.Equal(t, 1, secondary.closeCalls)
						}
						for _, q := range []*closeCountingSearchQuerier{primary, root} {
							require.Equal(t, 1, q.closeCalls)
							for _, set := range q.sets {
								require.Equal(t, 1, set.closeCalls)
							}
						}
					})
				}
			}
		}
	})
}

func TestInfoLabelsMixedIdentifierPresence(t *testing.T) {
	storage := promqltest.LoadedStorage(t, `
		load 1m
			metric{job="api"} 1+0x130
			metric{instance="standalone"} 1+0x130
			metric{job="api", instance="a"} 1+0x130
			metric{job="worker", instance="b"} 1+0x130
			target_info{job="api", job_data="job-only"} 1+0x130
			target_info{instance="standalone", instance_data="instance-only"} 1+0x130
			target_info{job="api", instance="a", pair_data="api-a"} 1+0x130
			target_info{job="worker", instance="b", pair_data="worker-b"} 1+0x130
			target_info{job="api", instance="b", cross_pair="conservative"} 1+0x130
	`)
	api := &API{
		Queryable:                   storage,
		QueryEngine:                 testEngine(t),
		now:                         func() time.Time { return time.Unix(7200, 0) },
		parser:                      parser.NewParser(parser.Options{}),
		enableSearch:                true,
		enableExperimentalFunctions: true,
		queryTimeoutFlag:            2 * time.Minute,
	}

	for _, tc := range []struct {
		name     string
		expr     string
		expected []infoLabelsResult
	}{
		{name: "mixed identities", expr: "metric", expected: []infoLabelsResult{
			{Name: "cross_pair"}, {Name: "instance_data"}, {Name: "job_data"}, {Name: "pair_data"},
		}},
		{name: "info series do not scope discovery", expr: "target_info", expected: []infoLabelsResult{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			api.infoLabels(rec, infoLabelsRequest(t, http.MethodGet, url.Values{"expr": {tc.expr}}))
			require.Equal(t, http.StatusOK, rec.Code)
			records, trailer, errLine := parseInfoLabelsNDJSON(t, rec.Body.String())
			require.Nil(t, errLine)
			require.NotNil(t, trailer)
			require.Equal(t, tc.expected, records)
		})
	}
}

type recordingSampleAndChunkQueryable struct {
	storage.SampleAndChunkQueryable
	querierRanges [][2]int64
	afterOpen     func()
}

type recordingInfoSearchQuerier struct {
	errorTestQuerier
	contexts []context.Context
	results  []storage.SearchResult
	closed   int
}

func (q *recordingInfoSearchQuerier) Close() error {
	q.closed++
	return q.errorTestQuerier.Close()
}

func (q *recordingInfoSearchQuerier) SearchLabelNames(ctx context.Context, _ *storage.SearchHints, _ ...*labels.Matcher) storage.SearchResultSet {
	q.contexts = append(q.contexts, ctx)
	return storage.NewSearchResultSetFromSlice(q.results, nil)
}

func (q *recordingInfoSearchQuerier) SearchLabelValues(ctx context.Context, _ string, _ *storage.SearchHints, _ ...*labels.Matcher) storage.SearchResultSet {
	q.contexts = append(q.contexts, ctx)
	return storage.NewSearchResultSetFromSlice(q.results, nil)
}

type infoTimeoutContextKey struct{}

func newInfoTimeoutTestAPI(t *testing.T, queryTimeout time.Duration) (*API, *fakeEngine, *recordingInfoSearchQuerier) {
	t.Helper()
	expr, err := testParser.ParseExpr("metric")
	require.NoError(t, err)
	engine := &fakeEngine{query: fakeQuery{
		statement: &parser.EvalStmt{
			Expr:          expr,
			Start:         time.Unix(7200, 0),
			End:           time.Unix(7200, 0),
			LookbackDelta: 5 * time.Minute,
		},
		result: &promql.Result{Value: promql.Vector{{Metric: labels.FromStrings("job", "api", "instance", "a")}}},
	}}
	querier := &recordingInfoSearchQuerier{results: []storage.SearchResult{{Value: "version", Score: 1}}}
	return &API{
		Queryable:                   errorTestQueryable{q: querier},
		QueryEngine:                 engine,
		now:                         func() time.Time { return time.Unix(7200, 0) },
		parser:                      testParser,
		enableSearch:                true,
		enableExperimentalFunctions: true,
		queryTimeoutFlag:            queryTimeout,
	}, engine, querier
}

func TestInfoLabelTimeoutContext(t *testing.T) {
	for _, endpoint := range []string{"/api/v1/search/info_labels", "/api/v1/search/info_label_values"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, tc := range []struct {
				name     string
				timeout  string
				expected time.Duration
			}{
				{name: "omitted", expected: 2 * time.Minute},
				{name: "shorter", timeout: "30s", expected: 30 * time.Second},
				{name: "capped", timeout: "5m", expected: 2 * time.Minute},
			} {
				t.Run(endpoint+"/"+method+"/"+tc.name, func(t *testing.T) {
					api, engine, querier := newInfoTimeoutTestAPI(t, 2*time.Minute)
					params := url.Values{"expr": {"metric"}}
					if endpoint == "/api/v1/search/info_label_values" {
						params.Set("label", "version")
					}
					if tc.timeout != "" {
						params.Set("timeout", tc.timeout)
					}
					marker := new(int)
					ctx := context.WithValue(t.Context(), infoTimeoutContextKey{}, marker)
					before := time.Now()
					req := searchEndpointRequest(t, method, endpoint, params).WithContext(ctx)
					rec := httptest.NewRecorder()
					if endpoint == "/api/v1/search/info_labels" {
						api.infoLabels(rec, req)
					} else {
						api.infoLabelValues(rec, req)
					}

					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					require.Len(t, engine.query.execCalls, 1)
					require.Len(t, querier.contexts, 1)
					execDeadline, ok := engine.query.execCalls[0].Deadline()
					require.True(t, ok)
					searchDeadline, ok := querier.contexts[0].Deadline()
					require.True(t, ok)
					require.Equal(t, execDeadline, searchDeadline)
					require.WithinDuration(t, before.Add(tc.expected), execDeadline, time.Second)
					require.Same(t, marker, engine.query.execCalls[0].Value(infoTimeoutContextKey{}))
					require.Same(t, marker, querier.contexts[0].Value(infoTimeoutContextKey{}))
				})
			}
		}
	}
}

func TestInfoLabelTimeoutErrors(t *testing.T) {
	for _, endpoint := range []string{"/api/v1/search/info_labels", "/api/v1/search/info_label_values"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, tc := range []struct {
				name string
				// timeout is the request's timeout parameter, omitted when empty.
				timeout string
				// serverTimeout is the server-wide --query.timeout ceiling.
				serverTimeout time.Duration
				code          int
				errorType     errorType
			}{
				{name: "invalid", timeout: "invalid", serverTimeout: 2 * time.Minute, code: http.StatusBadRequest, errorType: errorBadData},
				// A non-positive request timeout could only produce an already-expired
				// deadline, so it is rejected like on the other query endpoints.
				{name: "non-positive", timeout: "0", serverTimeout: 2 * time.Minute, code: http.StatusBadRequest, errorType: errorBadData},
				// A server timeout that has already elapsed makes the deadline expire
				// before any search work starts. A negative value is used instead of a
				// tiny positive one, as it expires deterministically.
				{name: "expired", serverTimeout: -time.Nanosecond, code: http.StatusServiceUnavailable, errorType: errorTimeout},
			} {
				t.Run(endpoint+"/"+method+"/"+tc.name, func(t *testing.T) {
					api, _, _ := newInfoTimeoutTestAPI(t, tc.serverTimeout)
					params := url.Values{}
					if tc.timeout != "" {
						params.Set("timeout", tc.timeout)
					}
					if endpoint == "/api/v1/search/info_label_values" {
						params.Set("label", "version")
					}
					req := searchEndpointRequest(t, method, endpoint, params)
					rec := httptest.NewRecorder()
					if endpoint == "/api/v1/search/info_labels" {
						api.infoLabels(rec, req)
					} else {
						api.infoLabelValues(rec, req)
					}

					require.Equal(t, tc.code, rec.Code, rec.Body.String())
					var response Response
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
					require.Equal(t, tc.errorType.str, response.ErrorType)
				})
			}
		}
	}
}

func (q *recordingSampleAndChunkQueryable) Querier(mint, maxt int64) (storage.Querier, error) {
	q.querierRanges = append(q.querierRanges, [2]int64{mint, maxt})
	querier, err := q.SampleAndChunkQueryable.Querier(mint, maxt)
	if q.afterOpen != nil {
		q.afterOpen()
	}
	return querier, err
}

func TestInfoLabelSearchLifecycle(t *testing.T) {
	for _, values := range []bool{false, true} {
		endpoint := "/api/v1/search/info_labels"
		labelError := "label is not supported by info_labels"
		if values {
			endpoint = "/api/v1/search/info_label_values"
			labelError = `missing required parameter "label"`
		}
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, tc := range []struct {
				name         string
				params       url.Values
				invalidLabel bool
				disabled     bool
				warning      bool
				unsupported  bool
				cancelOpen   bool
				opens        int
				execs        int
				code         int
				errorText    string
			}{
				{name: "default scope searches", opens: 1, code: http.StatusOK},
				{name: "empty scope preserves warnings", params: url.Values{"expr": {"metric"}}, warning: true, execs: 1, code: http.StatusOK},
				{name: "label validation precedes scope", params: url.Values{"expr": {"invalid{"}, "data_match[]": {"invalid"}}, invalidLabel: true, code: http.StatusBadRequest, errorText: labelError},
				{name: "feature gate precedes validation", invalidLabel: true, disabled: true, code: http.StatusInternalServerError, errorText: "requires --enable-feature=promql-experimental-functions"},
				{name: "timeout validation precedes label", params: url.Values{"timeout": {"invalid"}}, invalidLabel: true, code: http.StatusBadRequest, errorText: "timeout"},
				{name: "match validation precedes timeout", params: url.Values{"match[]": {"up"}, "timeout": {"invalid"}}, invalidLabel: true, code: http.StatusBadRequest, errorText: "match[] is not supported"},
				{name: "unsupported storage closes", unsupported: true, opens: 1, code: http.StatusInternalServerError, errorText: "search not supported by storage"},
				{name: "cancellation during acquisition closes", cancelOpen: true, opens: 1, code: http.StatusOK},
			} {
				t.Run(endpoint+"/"+method+"/"+tc.name, func(t *testing.T) {
					api, engine, searcher := newInfoTimeoutTestAPI(t, time.Minute)
					queryable := &recordingSampleAndChunkQueryable{SampleAndChunkQueryable: api.Queryable}
					api.Queryable = queryable
					api.enableExperimentalFunctions = !tc.disabled
					if tc.warning {
						engine.query.result.Value = promql.Vector{}
						engine.query.result.Warnings = annotations.Annotations{"expression warning": errors.New("expression warning")}
					}
					if tc.unsupported {
						// Expose only Querier to exercise missing Searcher capability.
						queryable.SampleAndChunkQueryable = errorTestQueryable{q: struct{ storage.Querier }{searcher}}
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					if tc.cancelOpen {
						queryable.afterOpen = cancel
					}
					params := url.Values{}
					for name, values := range tc.params {
						params[name] = append([]string(nil), values...)
					}
					if values {
						params.Set("label", "version")
					}
					if tc.invalidLabel {
						params.Set("label", "")
					}
					rec := httptest.NewRecorder()
					req := searchEndpointRequest(t, method, endpoint, params).WithContext(ctx)
					if values {
						api.infoLabelValues(rec, req)
					} else {
						api.infoLabels(rec, req)
					}
					require.Equal(t, tc.code, rec.Code, rec.Body.String())
					require.Len(t, engine.query.execCalls, tc.execs)
					require.Len(t, queryable.querierRanges, tc.opens)
					require.Equal(t, tc.opens, searcher.closed, "querier leak or double close")
					switch {
					case tc.cancelOpen:
						require.Empty(t, rec.Body.String())
						require.Empty(t, searcher.contexts, "search must not start after cancellation")
					case tc.errorText != "":
						var response Response
						require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
						require.Equal(t, statusError, response.Status)
						require.Contains(t, response.Error, tc.errorText)
					case tc.warning:
						lines := parseNDJSON(t, rec.Body.String())
						require.Len(t, lines, 2)
						var batch searchBatch[json.RawMessage]
						require.NoError(t, json.Unmarshal(lines[0], &batch))
						require.Empty(t, batch.Results)
						require.Equal(t, []string{"expression warning"}, batch.Warnings)
						var trailer searchTrailer
						require.NoError(t, json.Unmarshal(lines[1], &trailer))
						require.Equal(t, "success", trailer.Status)
					}
				})
			}
		}
	}
}

func TestInfoLabelsExprStorageRange(t *testing.T) {
	loaded := promqltest.LoadedStorage(t, `
		load 1m
			metric{job="api", instance="a"} 1+0x130
			target_info{job="api", instance="a", version="1"} 1+0x130
	`)

	for _, tc := range []struct {
		name     string
		params   url.Values
		expected [2]int64
	}{
		{
			name:     "default lookback ignores search start",
			params:   url.Values{"expr": {"metric"}, "time": {"7200"}, "start": {"0"}},
			expected: [2]int64{6_900_001, 7_200_000},
		},
		{
			name:     "historical end defaults expression time",
			params:   url.Values{"expr": {"metric"}, "end": {"1800"}},
			expected: [2]int64{1_500_001, 1_800_000},
		},
		{
			name:     "expression ignores inverted search range",
			params:   url.Values{"expr": {"metric"}, "start": {"7200"}, "end": {"3600"}},
			expected: [2]int64{3_300_001, 3_600_000},
		},
		{
			name:     "request lookback delta",
			params:   url.Values{"expr": {"metric"}, "time": {"7200"}, "lookback_delta": {"1m"}},
			expected: [2]int64{7_140_001, 7_200_000},
		},
		{
			name:     "offset",
			params:   url.Values{"expr": {"metric offset 1h"}, "time": {"7200"}},
			expected: [2]int64{3_300_001, 3_600_000},
		},
		{
			name:     "at modifier",
			params:   url.Values{"expr": {"metric @ 3600"}, "time": {"7200"}},
			expected: [2]int64{3_300_001, 3_600_000},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queryable := &recordingSampleAndChunkQueryable{SampleAndChunkQueryable: loaded}
			api := &API{
				Queryable:                   queryable,
				QueryEngine:                 testEngine(t),
				now:                         func() time.Time { return time.Unix(7200, 0) },
				parser:                      parser.NewParser(parser.Options{}),
				enableSearch:                true,
				enableExperimentalFunctions: true,
				queryTimeoutFlag:            2 * time.Minute,
			}

			rec := httptest.NewRecorder()
			api.infoLabels(rec, infoLabelsRequest(t, http.MethodGet, tc.params))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.NotEmpty(t, queryable.querierRanges)
			require.Equal(t, tc.expected, queryable.querierRanges[len(queryable.querierRanges)-1])
		})
	}
}

func TestInfoLabelsRejectsOversizedExprBeforeSearch(t *testing.T) {
	values := make(promql.Vector, maxInfoIdentifyingValues+1)
	for i := range values {
		values[i].Metric = labels.FromStrings("job", strconv.Itoa(i))
	}
	for _, tc := range []struct {
		name   string
		vector promql.Vector
	}{
		{name: "value limit", vector: values},
		{name: "escaped byte limit", vector: promql.Vector{{Metric: labels.FromStrings("job", strings.Repeat(".", maxInfoIdentifyingRegexpBytes/2+1))}}},
	} {
		for _, endpoint := range []string{"/api/v1/search/info_labels", "/api/v1/search/info_label_values"} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				t.Run(tc.name+"/"+endpoint+"/"+method, func(t *testing.T) {
					api, engine, _ := newInfoTimeoutTestAPI(t, time.Minute)
					engine.query.result.Value = tc.vector
					queryable := &recordingSampleAndChunkQueryable{SampleAndChunkQueryable: api.Queryable}
					api.Queryable = queryable
					params := url.Values{"expr": {"metric"}}
					if endpoint == "/api/v1/search/info_label_values" {
						params.Set("label", "version")
					}
					rec := httptest.NewRecorder()
					req := searchEndpointRequest(t, method, endpoint, params)
					if endpoint == "/api/v1/search/info_label_values" {
						api.infoLabelValues(rec, req)
					} else {
						api.infoLabels(rec, req)
					}
					require.Equal(t, http.StatusBadRequest, rec.Code)
					var response Response
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
					require.Equal(t, errorBadData.str, response.ErrorType)
					require.Contains(t, response.Error, "expr scope is too broad")
					require.Empty(t, queryable.querierRanges, "info storage must not open after scope validation fails")
				})
			}
		}
	}
}

// cancelOnWriteRecorder cancels its context after the first streamed batch.
type cancelOnWriteRecorder struct {
	*httptest.ResponseRecorder
	cancel    func()
	triggered bool
}

func (r *cancelOnWriteRecorder) Write(b []byte) (int, error) {
	n, err := r.ResponseRecorder.Write(b)
	if !r.triggered {
		r.triggered = true
		r.cancel()
	}
	return n, err
}

func (*cancelOnWriteRecorder) Flush() {}

// TestInfoLabelStreamFailures verifies partial output and resource closure on failure.
func TestInfoLabelStreamFailures(t *testing.T) {
	queryable := promqltest.LoadedStorage(t, `
		load 1m
			target_info{job="prometheus", instance="localhost:9090", version="2.0", env="prod"} 1+0x130
			target_info{job="node", instance="node1:9100", version="1.0", region="us-east"} 1+0x130
			metric{job="prometheus", instance="localhost:9090"} 1+0x130
	`)
	engine := testEngine(t)
	for _, tc := range []struct {
		name      string
		cause     error
		expr      string
		errorType errorType
	}{
		{name: "cancellation", cause: context.Canceled},
		{name: "deadline", cause: context.DeadlineExceeded, expr: "metric", errorType: errorTimeout},
		{name: "write error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			trace := &infoCancelTrace{}
			api := minimalSearchAPI()
			api.Queryable = infoCancelQueryable{SampleAndChunkQueryable: queryable, trace: trace}
			api.QueryEngine = engine
			api.enableExperimentalFunctions = true
			api.queryTimeoutFlag = 2 * time.Minute
			params := url.Values{"batch_size": {"1"}}
			if tc.expr != "" {
				params.Set("expr", tc.expr)
			}
			rec := httptest.NewRecorder()
			var writer http.ResponseWriter
			var failing *failingResponseWriter
			if tc.cause != nil {
				writer = &cancelOnWriteRecorder{ResponseRecorder: rec, cancel: func() { cancel(tc.cause) }}
			} else {
				failing = &failingResponseWriter{ResponseRecorder: rec, failAfter: 1}
				writer = failing
			}
			require.NotPanics(t, func() {
				api.infoLabels(writer, infoLabelsRequest(t, http.MethodGet, params).WithContext(ctx))
			})
			require.Equal(t, http.StatusOK, rec.Code)
			records, trailer, errLine := parseInfoLabelsNDJSON(t, rec.Body.String())
			require.Len(t, records, 1)
			require.Nil(t, trailer)
			if tc.errorType != errorNone {
				require.NotNil(t, errLine)
				require.Equal(t, tc.errorType.str, errLine.ErrorType)
			} else {
				require.Nil(t, errLine)
			}
			if tc.cause != nil {
				require.ErrorIs(t, context.Cause(ctx), tc.cause)
			} else {
				require.Greater(t, failing.writeCount, failing.failAfter, "write failure checkpoint was not reached")
			}
			require.Positive(t, trace.opened.Load())
			require.Equal(t, trace.opened.Load(), trace.closed.Load(), "querier leak or double close")
			require.Positive(t, trace.sets.Load())
			require.Equal(t, trace.sets.Load(), trace.setsClosed.Load(), "result-set leak or double close")
		})
	}
}

// failingResponseWriter returns io.ErrShortWrite after a configurable number
// of successful writes.
type failingResponseWriter struct {
	*httptest.ResponseRecorder
	writeCount int
	failAfter  int
}

func (w *failingResponseWriter) Write(b []byte) (int, error) {
	w.writeCount++
	if w.writeCount > w.failAfter {
		return 0, io.ErrShortWrite
	}
	return w.ResponseRecorder.Write(b)
}

func (*failingResponseWriter) Flush() {
	// Required by ndjsonWriter; no-op for the recorder.
}

// searchEndpointRequest builds a GET or form-encoded POST request.
func searchEndpointRequest(t *testing.T, method, path string, params url.Values) *http.Request {
	t.Helper()
	if method == http.MethodPost {
		req := httptest.NewRequest(method, "http://example.com"+path, strings.NewReader(params.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return req
	}
	return httptest.NewRequest(method, "http://example.com"+path+"?"+params.Encode(), http.NoBody)
}

func infoLabelsRequest(t *testing.T, method string, params url.Values) *http.Request {
	return searchEndpointRequest(t, method, "/api/v1/search/info_labels", params)
}

func parseInfoLabelsNDJSON(t *testing.T, body string) ([]infoLabelsResult, *searchTrailer, *searchErrorResponse) {
	return parseInfoSearchNDJSON[infoLabelsResult](t, body)
}

// parseInfoSearchNDJSON returns the accumulated records and terminal line.
func parseInfoSearchNDJSON[T any](t *testing.T, body string) ([]T, *searchTrailer, *searchErrorResponse) {
	t.Helper()
	records := []T{}
	var trailer *searchTrailer
	var errLine *searchErrorResponse

	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		// Probe the line's shape via its top-level fields.
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(line, &fields))
		_, hasResults := fields["results"]
		_, hasStatus := fields["status"]
		_, hasErrorType := fields["errorType"]

		switch {
		case hasErrorType:
			var er searchErrorResponse
			require.NoError(t, json.Unmarshal(line, &er))
			errLine = &er
		case hasStatus && !hasResults:
			var tr searchTrailer
			require.NoError(t, json.Unmarshal(line, &tr))
			trailer = &tr
		case hasResults:
			var batch searchBatch[T]
			require.NoError(t, json.Unmarshal(line, &batch))
			records = append(records, batch.Results...)
		}
	}
	require.NoError(t, scanner.Err())
	return records, trailer, errLine
}

type testStats struct {
	Custom string `json:"custom"`
}

func (testStats) Builtin() (_ stats.BuiltinStats) {
	return
}

func TestStats(t *testing.T) {
	s := teststorage.New(t)

	api := &API{
		Queryable:   s,
		QueryEngine: testEngine(t),
		parser:      testParser,
		now: func() time.Time {
			return time.Unix(123, 0)
		},
	}
	request := func(method, param string) (*http.Request, error) {
		u, err := url.Parse("http://example.com")
		require.NoError(t, err)
		q := u.Query()
		q.Add("stats", param)
		q.Add("query", "up")
		q.Add("start", "0")
		q.Add("end", "100")
		q.Add("step", "10")
		u.RawQuery = q.Encode()

		r, err := http.NewRequest(method, u.String(), http.NoBody)
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return r, err
	}

	for _, tc := range []struct {
		name        string
		renderer    StatsRenderer
		param       string
		wantErr     errorType
		wantWarning bool
		expected    func(*testing.T, any)
	}{
		{
			name:  "stats is blank",
			param: "",
			expected: func(t *testing.T, i any) {
				require.IsType(t, &QueryData{}, i)
				qd := i.(*QueryData)
				require.Nil(t, qd.Stats)
			},
		},
		{
			name:        "stats is an unsupported value",
			param:       "foo",
			wantWarning: true,
			expected: func(t *testing.T, i any) {
				// Deprecated values keep the historical behaviour for now:
				// any non-empty value enables basic statistics.
				require.IsType(t, &QueryData{}, i)
				qd := i.(*QueryData)
				require.NotNil(t, qd.Stats)
			},
		},
		{
			name:        "stats is an unsupported truthy value",
			param:       "1",
			wantWarning: true,
			expected: func(t *testing.T, i any) {
				require.IsType(t, &QueryData{}, i)
				qd := i.(*QueryData)
				require.NotNil(t, qd.Stats)
			},
		},
		{
			name:  "stats is true",
			param: "true",
			expected: func(t *testing.T, i any) {
				require.IsType(t, &QueryData{}, i)
				qd := i.(*QueryData)
				require.NotNil(t, qd.Stats)
				qs := qd.Stats.Builtin()
				require.NotNil(t, qs.Timings)
				// GreaterOrEqual, not Greater: on Windows the monotonic clock has
				// millisecond-scale granularity, so evaluating this trivial query
				// legitimately measures 0. Non-nil Timings already proves the
				// timings were populated.
				require.GreaterOrEqual(t, qs.Timings.EvalTotalTime, float64(0))
				require.NotNil(t, qs.Samples)
				require.NotNil(t, qs.Samples.TotalQueryableSamples)
				require.Nil(t, qs.Samples.TotalQueryableSamplesPerStep)
				require.GreaterOrEqual(t, qs.Samples.SamplesRead, int64(0))
			},
		},
		{
			name:  "stats is all",
			param: "all",
			expected: func(t *testing.T, i any) {
				require.IsType(t, &QueryData{}, i)
				qd := i.(*QueryData)
				require.NotNil(t, qd.Stats)
				qs := qd.Stats.Builtin()
				require.NotNil(t, qs.Timings)
				// GreaterOrEqual, not Greater: on Windows the monotonic clock has
				// millisecond-scale granularity, so evaluating this trivial query
				// legitimately measures 0. Non-nil Timings already proves the
				// timings were populated.
				require.GreaterOrEqual(t, qs.Timings.EvalTotalTime, float64(0))
				require.NotNil(t, qs.Samples)
				require.NotNil(t, qs.Samples.TotalQueryableSamples)
				require.NotNil(t, qs.Samples.TotalQueryableSamplesPerStep)
				require.GreaterOrEqual(t, qs.Samples.SamplesRead, int64(0))
				require.NotNil(t, qs.Samples.SamplesReadPerStep)
			},
		},
		{
			name: "custom handler with known value",
			renderer: func(_ context.Context, _ *stats.Statistics, p string) stats.QueryStats {
				if p == "known" {
					return testStats{"Custom Value"}
				}
				return nil
			},
			param: "known",
			expected: func(t *testing.T, i any) {
				require.IsType(t, &QueryData{}, i)
				qd := i.(*QueryData)
				require.NotNil(t, qd.Stats)
				json := jsoniter.ConfigCompatibleWithStandardLibrary
				j, err := json.Marshal(qd.Stats)
				require.NoError(t, err)
				require.JSONEq(t, `{"custom":"Custom Value"}`, string(j))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, customBefore := api.statsRenderer, api.customStatsRenderer
			defer func() { api.statsRenderer, api.customStatsRenderer = before, customBefore }()
			// Installing a renderer through NewAPI marks it as custom, which
			// exempts the `stats` value from validation; mirror that here.
			api.statsRenderer = tc.renderer
			api.customStatsRenderer = tc.renderer != nil

			assertWarnings := func(res apiFuncResult) {
				if tc.wantWarning {
					require.Len(t, res.warnings, 1)
					for msg := range res.warnings {
						require.Contains(t, msg, "deprecated")
					}
				} else {
					require.Empty(t, res.warnings)
				}
			}

			for _, method := range []string{http.MethodGet, http.MethodPost} {
				ctx := context.Background()
				req, err := request(method, tc.param)
				require.NoError(t, err)
				res := api.query(req.WithContext(ctx))
				assertAPIError(t, res.err, tc.wantErr)
				if tc.wantErr == errorNone {
					tc.expected(t, res.data)
					assertWarnings(res)
				}

				res = api.queryRange(req.WithContext(ctx))
				assertAPIError(t, res.err, tc.wantErr)
				if tc.wantErr == errorNone {
					tc.expected(t, res.data)
					assertWarnings(res)
				}
			}
		})
	}
}

func setupTestTargetRetriever(t *testing.T) *testTargetRetriever {
	t.Helper()

	targets := []*testTargetParams{
		{
			Identifier: "test",
			Labels: labels.FromMap(map[string]string{
				model.SchemeLabel:         "http",
				model.AddressLabel:        "example.com:8080",
				model.MetricsPathLabel:    "/metrics",
				model.JobLabel:            "test",
				model.ScrapeIntervalLabel: "15s",
				model.ScrapeTimeoutLabel:  "5s",
			}),
			Params:  url.Values{},
			Reports: []*testReport{{scrapeStart, 70 * time.Millisecond, nil}},
			Active:  true,
		},
		{
			Identifier: "blackbox",
			Labels: labels.FromMap(map[string]string{
				model.SchemeLabel:         "http",
				model.AddressLabel:        "localhost:9115",
				model.MetricsPathLabel:    "/probe",
				model.JobLabel:            "blackbox",
				model.ScrapeIntervalLabel: "20s",
				model.ScrapeTimeoutLabel:  "10s",
			}),
			Params:  url.Values{"target": []string{"example.com"}},
			Reports: []*testReport{{scrapeStart, 100 * time.Millisecond, errors.New("failed")}},
			Active:  true,
		},
		{
			Identifier: "blackbox",
			Labels:     labels.EmptyLabels(),
			targetLabels: model.LabelSet{
				model.SchemeLabel:         "http",
				model.AddressLabel:        "http://dropped.example.com:9115",
				model.MetricsPathLabel:    "/probe",
				model.JobLabel:            "blackbox",
				model.ScrapeIntervalLabel: "30s",
				model.ScrapeTimeoutLabel:  "15s",
			},
			Params: url.Values{},
			Active: false,
		},
	}

	return newTestTargetRetriever(targets)
}

func setupRemote(s storage.Storage) *httptest.Server {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, err := remote.DecodeReadRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := prompb.ReadResponse{
			Results: make([]*prompb.QueryResult, len(req.Queries)),
		}
		for i, query := range req.Queries {
			matchers, err := remote.FromLabelMatchers(query.Matchers)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			var hints *storage.SelectHints
			if query.Hints != nil {
				hints = &storage.SelectHints{
					Start: query.Hints.StartMs,
					End:   query.Hints.EndMs,
					Step:  query.Hints.StepMs,
					Func:  query.Hints.Func,
				}
			}

			querier, err := s.Querier(query.StartTimestampMs, query.EndTimestampMs)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer querier.Close()

			set := querier.Select(r.Context(), false, hints, matchers...)
			resp.Results[i], _, err = remote.ToQueryResult(set, 1e6)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}

		w.Header().Set("Content-Type", "application/x-protobuf")
		w.Header().Set("Content-Encoding", "snappy")

		if err := remote.EncodeReadResponse(&resp, w); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	})

	return httptest.NewServer(handler)
}

func testEndpoints(t *testing.T, api *API, tr *testTargetRetriever, testLabelAPI bool) {
	start := time.Unix(0, 0)

	type targetMetadata struct {
		identifier string
		metadata   []scrape.MetricMetadata
	}

	type test struct {
		endpoint              apiFunc
		params                map[string]string
		query                 url.Values
		response              any
		responseLen           int // If nonzero, check only the length; `response` is ignored.
		responseMetadataTotal int
		responseAsJSON        string
		warningsCount         int
		errType               errorType
		sorter                func(any)
		metadata              []targetMetadata
		zeroFunc              func(any)
	}

	rulesZeroFunc := func(i any) {
		if i != nil {
			v := i.(*RuleDiscovery)
			for _, ruleGroup := range v.RuleGroups {
				ruleGroup.EvaluationTime = float64(0)
				ruleGroup.LastEvaluation = time.Time{}
				for k, rule := range ruleGroup.Rules {
					switch r := rule.(type) {
					case AlertingRule:
						r.LastEvaluation = time.Time{}
						r.EvaluationTime = float64(0)
						r.LastError = ""
						r.Health = "ok"
						for _, alert := range r.Alerts {
							alert.ActiveAt = nil
						}
						ruleGroup.Rules[k] = r
					case RecordingRule:
						r.LastEvaluation = time.Time{}
						r.EvaluationTime = float64(0)
						r.LastError = ""
						r.Health = "ok"
						ruleGroup.Rules[k] = r
					}
				}
			}
		}
	}

	tests := []test{
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"2"},
				"time":  []string{"123.4"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeScalar,
				Result: promql.Scalar{
					V: 2,
					T: timestamp.FromTime(start.Add(123*time.Second + 400*time.Millisecond)),
				},
			},
		},
		// Only matrix and vector responses are limited/truncated. String and scalar responses aren't truncated.
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"2"},
				"time":  []string{"123.4"},
				"limit": []string{"1"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeScalar,
				Result: promql.Scalar{
					V: 2,
					T: timestamp.FromTime(start.Add(123*time.Second + 400*time.Millisecond)),
				},
			},
			warningsCount: 0,
		},
		// When limit = 0, limit is disabled.
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"2"},
				"time":  []string{"123.4"},
				"limit": []string{"0"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeScalar,
				Result: promql.Scalar{
					V: 2,
					T: timestamp.FromTime(start.Add(123*time.Second + 400*time.Millisecond)),
				},
			},
			warningsCount: 0,
		},
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"2"},
				"time":  []string{"123.4"},
				"limit": []string{"-1"},
			},
			errType: errorBadData,
		},
		// A non-positive timeout could only produce an already-expired deadline.
		{
			endpoint: api.query,
			query: url.Values{
				"query":   []string{"2"},
				"time":    []string{"123.4"},
				"timeout": []string{"0s"},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query":   []string{"time()"},
				"start":   []string{"0"},
				"end":     []string{"2"},
				"step":    []string{"1"},
				"timeout": []string{"-1"},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"0.333"},
				"time":  []string{"1970-01-01T00:02:03Z"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeScalar,
				Result: promql.Scalar{
					V: 0.333,
					T: timestamp.FromTime(start.Add(123 * time.Second)),
				},
			},
		},
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"0.333"},
				"time":  []string{"1970-01-01T01:02:03+01:00"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeScalar,
				Result: promql.Scalar{
					V: 0.333,
					T: timestamp.FromTime(start.Add(123 * time.Second)),
				},
			},
		},
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"0.333"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeScalar,
				Result: promql.Scalar{
					V: 0.333,
					T: timestamp.FromTime(api.now()),
				},
			},
		},
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{
					`label_replace(vector(42), "foo", "bar", "", "") or label_replace(vector(3.1415), "dings", "bums", "", "")`,
				},
				"time":  []string{"123.4"},
				"limit": []string{"2"},
			},
			warningsCount: 0,
			responseAsJSON: `{
		"resultType": "vector",
		"result": [
			{
				"metric": {
					"foo": "bar"
				},
				"value": [123.4, "42"]
			},
			{
				"metric": {
					"dings": "bums"
				},
				"value": [123.4, "3.1415"]
			}
		]
	}`,
		},
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{
					`label_replace(vector(42), "foo", "bar", "", "") or label_replace(vector(3.1415), "dings", "bums", "", "")`,
				},
				"time":  []string{"123.4"},
				"limit": []string{"1"},
			},
			warningsCount: 1,
			responseAsJSON: `{
		"resultType": "vector",
		"result": [
			{
				"metric": {
					"foo": "bar"
				},
				"value": [123.4, "42"]
			}
		]
	}`,
		},
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{
					`label_replace(vector(42), "foo", "bar", "", "") or label_replace(vector(3.1415), "dings", "bums", "", "")`,
				},
				"time":  []string{"123.4"},
				"limit": []string{"0"},
			},
			responseAsJSON: `{
		"resultType": "vector",
		"result": [
			{
				"metric": {
					"foo": "bar"
				},
				"value": [123.4, "42"]
			},
			{
				"metric": {
					"dings": "bums"
				},
				"value": [123.4, "3.1415"]
			}
		]
	}`,
			warningsCount: 0,
		},
		// limit=0 means no limit.
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{
					`label_replace(vector(42), "foo", "bar", "", "") or label_replace(vector(3.1415), "dings", "bums", "", "")`,
				},
				"start": []string{"0"},
				"end":   []string{"2"},
				"step":  []string{"1"},
				"limit": []string{"0"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeMatrix,
				Result: promql.Matrix{
					promql.Series{
						Metric: labels.FromMap(map[string]string{"dings": "bums"}),
						Floats: []promql.FPoint{
							{F: 3.1415, T: timestamp.FromTime(start)},
							{F: 3.1415, T: timestamp.FromTime(start.Add(1 * time.Second))},
							{F: 3.1415, T: timestamp.FromTime(start.Add(2 * time.Second))},
						},
					},
					promql.Series{
						Metric: labels.FromMap(map[string]string{"foo": "bar"}),
						Floats: []promql.FPoint{
							{F: 42, T: timestamp.FromTime(start)},
							{F: 42, T: timestamp.FromTime(start.Add(1 * time.Second))},
							{F: 42, T: timestamp.FromTime(start.Add(2 * time.Second))},
						},
					},
				},
			},
			warningsCount: 0,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{
					`label_replace(vector(42), "foo", "bar", "", "") or label_replace(vector(3.1415), "dings", "bums", "", "")`,
				},
				"start": []string{"0"},
				"end":   []string{"2"},
				"step":  []string{"1"},
				"limit": []string{"1"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeMatrix,
				Result: promql.Matrix{
					promql.Series{
						Metric: labels.FromMap(map[string]string{"dings": "bums"}),
						Floats: []promql.FPoint{
							{F: 3.1415, T: timestamp.FromTime(start)},
							{F: 3.1415, T: timestamp.FromTime(start.Add(1 * time.Second))},
							{F: 3.1415, T: timestamp.FromTime(start.Add(2 * time.Second))},
						},
					},
				},
			},
			warningsCount: 1,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{
					`label_replace(vector(42), "foo", "bar", "", "") or label_replace(vector(3.1415), "dings", "bums", "", "")`,
				},
				"start": []string{"0"},
				"end":   []string{"2"},
				"step":  []string{"1"},
				"limit": []string{"2"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeMatrix,
				Result: promql.Matrix{
					promql.Series{
						Metric: labels.FromMap(map[string]string{"dings": "bums"}),
						Floats: []promql.FPoint{
							{F: 3.1415, T: timestamp.FromTime(start)},
							{F: 3.1415, T: timestamp.FromTime(start.Add(1 * time.Second))},
							{F: 3.1415, T: timestamp.FromTime(start.Add(2 * time.Second))},
						},
					},
					promql.Series{
						Metric: labels.FromMap(map[string]string{"foo": "bar"}),
						Floats: []promql.FPoint{
							{F: 42, T: timestamp.FromTime(start)},
							{F: 42, T: timestamp.FromTime(start.Add(1 * time.Second))},
							{F: 42, T: timestamp.FromTime(start.Add(2 * time.Second))},
						},
					},
				},
			},
			warningsCount: 0,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"time()"},
				"start": []string{"0"},
				"end":   []string{"2"},
				"step":  []string{"1"},
			},
			response: &QueryData{
				ResultType: parser.ValueTypeMatrix,
				Result: promql.Matrix{
					promql.Series{
						Floats: []promql.FPoint{
							{F: 0, T: timestamp.FromTime(start)},
							{F: 1, T: timestamp.FromTime(start.Add(1 * time.Second))},
							{F: 2, T: timestamp.FromTime(start.Add(2 * time.Second))},
						},
					},
				},
			},
		},
		// Test empty vector result
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"bottomk(2, notExists)"},
			},
			responseAsJSON: `{"resultType":"vector","result":[]}`,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"bottomk(2, notExists)"},
				"start": []string{"0"},
				"end":   []string{"2"},
				"step":  []string{"1"},
				"limit": []string{"-1"},
			},
			errType: errorBadData,
		},
		// Test empty matrix result
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"bottomk(2, notExists)"},
				"start": []string{"0"},
				"end":   []string{"2"},
				"step":  []string{"1"},
			},
			responseAsJSON: `{"resultType":"matrix","result":[]}`,
		},
		// Missing query params in range queries.
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"time()"},
				"end":   []string{"2"},
				"step":  []string{"1"},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"time()"},
				"start": []string{"0"},
				"step":  []string{"1"},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"time()"},
				"start": []string{"0"},
				"end":   []string{"2"},
			},
			errType: errorBadData,
		},
		// Bad query expression.
		{
			endpoint: api.query,
			query: url.Values{
				"query": []string{"invalid][query"},
				"time":  []string{"1970-01-01T01:02:03+01:00"},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"invalid][query"},
				"start": []string{"0"},
				"end":   []string{"100"},
				"step":  []string{"1"},
			},
			errType: errorBadData,
		},
		// Invalid step.
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"time()"},
				"start": []string{"1"},
				"end":   []string{"2"},
				"step":  []string{"0"},
			},
			errType: errorBadData,
		},
		// Start after end.
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"time()"},
				"start": []string{"2"},
				"end":   []string{"1"},
				"step":  []string{"1"},
			},
			errType: errorBadData,
		},
		// Start overflows int64 internally.
		{
			endpoint: api.queryRange,
			query: url.Values{
				"query": []string{"time()"},
				"start": []string{"148966367200.372"},
				"end":   []string{"1489667272.372"},
				"step":  []string{"1"},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.formatQuery,
			query: url.Values{
				"query": []string{"foo+bar"},
			},
			response: "foo + bar",
		},
		{
			endpoint: api.formatQuery,
			query: url.Values{
				"query": []string{"invalid_expression/"},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric2`},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
			},
		},
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`{foo=""}`},
			},
			errType: errorBadData,
		},
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric1{foo=~".+o"}`},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric1", "foo", "boo"),
			},
		},
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric1{foo=~".+o$"}`, `test_metric1{foo=~".+o"}`},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric1", "foo", "boo"),
			},
		},
		// Try to overlap the selected series set as much as possible to test the result de-duplication works well.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric4{foo=~".+o$"}`, `test_metric4{dup=~"^1"}`},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric4", "dup", "1", "foo", "bar"),
				labels.FromStrings("__name__", "test_metric4", "dup", "1", "foo", "boo"),
				labels.FromStrings("__name__", "test_metric4", "foo", "boo"),
			},
		},
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric1{foo=~".+o"}`, `none`},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric1", "foo", "boo"),
			},
		},
		// Start and end before series starts.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric2`},
				"start":   []string{"-2"},
				"end":     []string{"-1"},
			},
			response: []labels.Labels{},
		},
		// Start and end after series ends.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric2`},
				"start":   []string{"100000"},
				"end":     []string{"100001"},
			},
			response: []labels.Labels{},
		},
		// Start before series starts, end after series ends.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric2`},
				"start":   []string{"-1"},
				"end":     []string{"100000"},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
			},
		},
		// Start and end within series.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric2`},
				"start":   []string{"1"},
				"end":     []string{"100"},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
			},
		},
		// Start within series, end after.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric2`},
				"start":   []string{"1"},
				"end":     []string{"100000"},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
			},
		},
		// Start before series, end within series.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{`test_metric2`},
				"start":   []string{"-1"},
				"end":     []string{"1"},
			},
			response: []labels.Labels{
				labels.FromStrings("__name__", "test_metric2", "foo", "boo"),
			},
		},
		// Series request with limit.
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{"test_metric1"},
				"limit":   []string{"1"},
			},
			responseLen:   1, // API does not specify which particular value will come back.
			warningsCount: 1,
		},
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{"test_metric1"},
				"limit":   []string{"2"},
			},
			responseLen:   2, // API does not specify which particular value will come back.
			warningsCount: 0, // No warnings if limit isn't exceeded.
		},
		{
			endpoint: api.series,
			query: url.Values{
				"match[]": []string{"test_metric1"},
				"limit":   []string{"0"},
			},
			responseLen:   2, // API does not specify which particular value will come back.
			warningsCount: 0, // No warnings if limit isn't exceeded.
		},
		// Missing match[] query params in series requests.
		{
			endpoint: api.series,
			errType:  errorBadData,
		},
		{
			endpoint: api.targets,
			response: &TargetDiscovery{
				ActiveTargets: []*Target{
					{
						DiscoveredLabels:   labels.FromStrings("__always_scrape_classic_histograms__", "false", "__convert_classic_histograms_to_nhcb__", "false", "__param_target", "example.com", "__scrape_interval__", "0s", "__scrape_native_histograms__", "false", "__scrape_timeout__", "0s"),
						Labels:             labels.FromStrings("job", "blackbox"),
						ScrapePool:         "blackbox",
						ScrapeURL:          "http://localhost:9115/probe?target=example.com",
						GlobalURL:          "http://localhost:9115/probe?target=example.com",
						Health:             "down",
						LastError:          "failed: missing port in address",
						LastScrape:         scrapeStart,
						LastScrapeDuration: 0.1,
						ScrapeInterval:     "20s",
						ScrapeTimeout:      "10s",
					},
					{
						DiscoveredLabels:   labels.FromStrings("__always_scrape_classic_histograms__", "false", "__convert_classic_histograms_to_nhcb__", "false", "__scrape_interval__", "0s", "__scrape_native_histograms__", "false", "__scrape_timeout__", "0s"),
						Labels:             labels.FromStrings("job", "test"),
						ScrapePool:         "test",
						ScrapeURL:          "http://example.com:8080/metrics",
						GlobalURL:          "http://example.com:8080/metrics",
						Health:             "up",
						LastError:          "",
						LastScrape:         scrapeStart,
						LastScrapeDuration: 0.07,
						ScrapeInterval:     "15s",
						ScrapeTimeout:      "5s",
					},
				},
				DroppedTargets: []*DroppedTarget{
					{
						DiscoveredLabels: labels.FromStrings(
							"__address__", "http://dropped.example.com:9115",
							"__always_scrape_classic_histograms__", "false",
							"__convert_classic_histograms_to_nhcb__", "false",
							"__metrics_path__", "/probe",
							"__scheme__", "http",
							"job", "blackbox",
							"__scrape_interval__", "30s",
							"__scrape_native_histograms__", "false",
							"__scrape_timeout__", "15s",
						),
						ScrapePool: "blackbox",
					},
				},
				DroppedTargetCounts: map[string]int{"blackbox": 1},
			},
		},
		{
			endpoint: api.targets,
			query: url.Values{
				"state": []string{"any"},
			},
			response: &TargetDiscovery{
				ActiveTargets: []*Target{
					{
						DiscoveredLabels:   labels.FromStrings("__always_scrape_classic_histograms__", "false", "__convert_classic_histograms_to_nhcb__", "false", "__param_target", "example.com", "__scrape_interval__", "0s", "__scrape_native_histograms__", "false", "__scrape_timeout__", "0s"),
						Labels:             labels.FromStrings("job", "blackbox"),
						ScrapePool:         "blackbox",
						ScrapeURL:          "http://localhost:9115/probe?target=example.com",
						GlobalURL:          "http://localhost:9115/probe?target=example.com",
						Health:             "down",
						LastError:          "failed: missing port in address",
						LastScrape:         scrapeStart,
						LastScrapeDuration: 0.1,
						ScrapeInterval:     "20s",
						ScrapeTimeout:      "10s",
					},
					{
						DiscoveredLabels:   labels.FromStrings("__always_scrape_classic_histograms__", "false", "__convert_classic_histograms_to_nhcb__", "false", "__scrape_interval__", "0s", "__scrape_native_histograms__", "false", "__scrape_timeout__", "0s"),
						Labels:             labels.FromStrings("job", "test"),
						ScrapePool:         "test",
						ScrapeURL:          "http://example.com:8080/metrics",
						GlobalURL:          "http://example.com:8080/metrics",
						Health:             "up",
						LastError:          "",
						LastScrape:         scrapeStart,
						LastScrapeDuration: 0.07,
						ScrapeInterval:     "15s",
						ScrapeTimeout:      "5s",
					},
				},
				DroppedTargets: []*DroppedTarget{
					{
						DiscoveredLabels: labels.FromStrings(
							"__address__", "http://dropped.example.com:9115",
							"__always_scrape_classic_histograms__", "false",
							"__convert_classic_histograms_to_nhcb__", "false",
							"__metrics_path__", "/probe",
							"__scheme__", "http",
							"job", "blackbox",
							"__scrape_interval__", "30s",
							"__scrape_native_histograms__", "false",
							"__scrape_timeout__", "15s",
						),
						ScrapePool: "blackbox",
					},
				},
				DroppedTargetCounts: map[string]int{"blackbox": 1},
			},
		},
		{
			endpoint: api.targets,
			query: url.Values{
				"state": []string{"active"},
			},
			response: &TargetDiscovery{
				ActiveTargets: []*Target{
					{
						DiscoveredLabels:   labels.FromStrings("__always_scrape_classic_histograms__", "false", "__convert_classic_histograms_to_nhcb__", "false", "__param_target", "example.com", "__scrape_interval__", "0s", "__scrape_native_histograms__", "false", "__scrape_timeout__", "0s"),
						Labels:             labels.FromStrings("job", "blackbox"),
						ScrapePool:         "blackbox",
						ScrapeURL:          "http://localhost:9115/probe?target=example.com",
						GlobalURL:          "http://localhost:9115/probe?target=example.com",
						Health:             "down",
						LastError:          "failed: missing port in address",
						LastScrape:         scrapeStart,
						LastScrapeDuration: 0.1,
						ScrapeInterval:     "20s",
						ScrapeTimeout:      "10s",
					},
					{
						DiscoveredLabels:   labels.FromStrings("__always_scrape_classic_histograms__", "false", "__convert_classic_histograms_to_nhcb__", "false", "__scrape_interval__", "0s", "__scrape_native_histograms__", "false", "__scrape_timeout__", "0s"),
						Labels:             labels.FromStrings("job", "test"),
						ScrapePool:         "test",
						ScrapeURL:          "http://example.com:8080/metrics",
						GlobalURL:          "http://example.com:8080/metrics",
						Health:             "up",
						LastError:          "",
						LastScrape:         scrapeStart,
						LastScrapeDuration: 0.07,
						ScrapeInterval:     "15s",
						ScrapeTimeout:      "5s",
					},
				},
				DroppedTargets: []*DroppedTarget{},
			},
		},
		{
			endpoint: api.targets,
			query: url.Values{
				"state": []string{"Dropped"},
			},
			response: &TargetDiscovery{
				ActiveTargets: []*Target{},
				DroppedTargets: []*DroppedTarget{
					{
						DiscoveredLabels: labels.FromStrings(
							"__address__", "http://dropped.example.com:9115",
							"__always_scrape_classic_histograms__", "false",
							"__convert_classic_histograms_to_nhcb__", "false",
							"__metrics_path__", "/probe",
							"__scheme__", "http",
							"job", "blackbox",
							"__scrape_interval__", "30s",
							"__scrape_native_histograms__", "false",
							"__scrape_timeout__", "15s",
						),
						ScrapePool: "blackbox",
					},
				},
				DroppedTargetCounts: map[string]int{"blackbox": 1},
			},
		},
		{
			endpoint: api.targetRelabelSteps,
			query:    url.Values{"scrapePool": []string{"testpool"}, "labels": []string{`{"job":"test","__address__":"localhost:9090"}`}},
			response: &RelabelStepsResponse{
				Steps: []RelabelStep{
					{
						Rule: &relabel.Config{
							Action:               relabel.Replace,
							Replacement:          "example.com:443",
							TargetLabel:          "__address__",
							Regex:                relabel.MustNewRegexp(""),
							NameValidationScheme: model.LegacyValidation,
						},
						Output: labels.FromMap(map[string]string{
							"job":         "test",
							"__address__": "example.com:443",
						}),
						Keep: true,
					},
					{
						Rule: &relabel.Config{
							Action:       relabel.Drop,
							SourceLabels: []model.LabelName{"__address__"},
							Regex:        relabel.MustNewRegexp(`example\.com:.*`),
						},
						Output: labels.EmptyLabels(),
						Keep:   false,
					},
				},
			},
		},
		{
			endpoint: api.targetRelabelSteps,
			query:    url.Values{"scrapePool": []string{"testpool3"}, "labels": []string{`{"job":"test","__address__":"localhost:9090"}`}},
			response: &RelabelStepsResponse{
				Steps: []RelabelStep{
					{
						Rule: &relabel.Config{
							Action:               relabel.Replace,
							Replacement:          "example.com:443",
							TargetLabel:          "__address__",
							Regex:                relabel.MustNewRegexp(""),
							NameValidationScheme: model.LegacyValidation,
						},
						Output: labels.FromMap(map[string]string{
							"job":         "test",
							"__address__": "example.com:443",
						}),
						Keep: true,
					},
					{
						Rule: &relabel.Config{
							Action:       relabel.Drop,
							SourceLabels: []model.LabelName{"__address__"},
							Regex:        relabel.MustNewRegexp(`example\.com:.*`),
						},
						Output: labels.EmptyLabels(),
						Keep:   false,
					},
					{
						Rule: &relabel.Config{
							Action:      relabel.Replace,
							TargetLabel: "job",
							Regex:       relabel.MustNewRegexp(".*"),
							Replacement: "should_not_apply",
						},
						Output: labels.EmptyLabels(),
						Keep:   false,
					},
				},
			},
		},
		// With a matching metric.
		{
			endpoint: api.targetMetadata,
			query: url.Values{
				"metric": []string{"go_threads"},
			},
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created.",
							Unit:         "",
						},
					},
				},
			},
			response: []metricMetadata{
				{
					Target: labels.FromMap(map[string]string{
						"job": "test",
					}),
					Help: "Number of OS threads created.",
					Type: model.MetricTypeGauge,
					Unit: "",
				},
			},
		},
		// With a matching target.
		{
			endpoint: api.targetMetadata,
			query: url.Values{
				"match_target": []string{"{job=\"blackbox\"}"},
			},
			metadata: []targetMetadata{
				{
					identifier: "blackbox",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "prometheus_tsdb_storage_blocks_bytes",
							Type:         model.MetricTypeGauge,
							Help:         "The number of bytes that are currently used for local storage by all blocks.",
							Unit:         "",
						},
					},
				},
			},
			response: []metricMetadata{
				{
					Target: labels.FromMap(map[string]string{
						"job": "blackbox",
					}),
					MetricFamily: "prometheus_tsdb_storage_blocks_bytes",
					Help:         "The number of bytes that are currently used for local storage by all blocks.",
					Type:         model.MetricTypeGauge,
					Unit:         "",
				},
			},
		},
		// Without a target or metric.
		{
			endpoint: api.targetMetadata,
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created.",
							Unit:         "",
						},
					},
				},
				{
					identifier: "blackbox",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "prometheus_tsdb_storage_blocks_bytes",
							Type:         model.MetricTypeGauge,
							Help:         "The number of bytes that are currently used for local storage by all blocks.",
							Unit:         "",
						},
					},
				},
			},
			response: []metricMetadata{
				{
					Target: labels.FromMap(map[string]string{
						"job": "test",
					}),
					MetricFamily: "go_threads",
					Help:         "Number of OS threads created.",
					Type:         model.MetricTypeGauge,
					Unit:         "",
				},
				{
					Target: labels.FromMap(map[string]string{
						"job": "blackbox",
					}),
					MetricFamily: "prometheus_tsdb_storage_blocks_bytes",
					Help:         "The number of bytes that are currently used for local storage by all blocks.",
					Type:         model.MetricTypeGauge,
					Unit:         "",
				},
			},
			sorter: func(m any) {
				sort.Slice(m.([]metricMetadata), func(i, j int) bool {
					mm := m.([]metricMetadata)
					return mm[i].MetricFamily < mm[j].MetricFamily
				})
			},
		},
		// Without a matching metric.
		{
			endpoint: api.targetMetadata,
			query: url.Values{
				"match_target": []string{"{job=\"non-existentblackbox\"}"},
			},
			response: []metricMetadata{},
		},
		{
			endpoint: api.alertmanagers,
			response: &AlertmanagerDiscovery{
				ActiveAlertmanagers: []*AlertmanagerTarget{
					{
						URL: "http://alertmanager.example.com:8080/api/v1/alerts",
					},
				},
				DroppedAlertmanagers: []*AlertmanagerTarget{
					{
						URL: "http://dropped.alertmanager.example.com:8080/api/v1/alerts",
					},
				},
			},
		},
		// With metadata available.
		{
			endpoint: api.metricMetadata,
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "prometheus_engine_query_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "Query timings",
							Unit:         "",
						},
						{
							MetricFamily: "go_info",
							Type:         model.MetricTypeGauge,
							Help:         "Information about the Go environment.",
							Unit:         "",
						},
					},
				},
			},
			response: map[string][]metadata.Metadata{
				"prometheus_engine_query_duration_seconds": {{Type: model.MetricTypeSummary, Help: "Query timings", Unit: ""}},
				"go_info": {{Type: model.MetricTypeGauge, Help: "Information about the Go environment.", Unit: ""}},
			},
			responseAsJSON: `{"prometheus_engine_query_duration_seconds":[{"type":"summary","unit":"",
"help":"Query timings"}], "go_info":[{"type":"gauge","unit":"",
"help":"Information about the Go environment."}]}`,
		},
		// With duplicate metadata for a metric that comes from different targets.
		{
			endpoint: api.metricMetadata,
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
					},
				},
				{
					identifier: "blackbox",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
					},
				},
			},
			response: map[string][]metadata.Metadata{
				"go_threads": {{Type: model.MetricTypeGauge, Help: "Number of OS threads created"}},
			},
			responseAsJSON: `{"go_threads": [{"type":"gauge","unit":"",
"help":"Number of OS threads created"}]}`,
		},
		// With non-duplicate metadata for the same metric from different targets.
		{
			endpoint: api.metricMetadata,
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
					},
				},
				{
					identifier: "blackbox",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads that were created.",
							Unit:         "",
						},
					},
				},
			},
			response: map[string][]metadata.Metadata{
				"go_threads": {
					{Type: model.MetricTypeGauge, Help: "Number of OS threads created"},
					{Type: model.MetricTypeGauge, Help: "Number of OS threads that were created."},
				},
			},
			responseAsJSON: `{"go_threads": [{"type":"gauge","unit":"",
"help":"Number of OS threads created"},{"type":"gauge","unit":"",
"help":"Number of OS threads that were created."}]}`,
			sorter: func(m any) {
				v := m.(map[string][]metadata.Metadata)["go_threads"]

				sort.Slice(v, func(i, j int) bool {
					return v[i].Help < v[j].Help
				})
			},
		},
		// With a limit for the number of metrics returned.
		{
			endpoint: api.metricMetadata,
			query: url.Values{
				"limit": []string{"2"},
			},
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
						{
							MetricFamily: "prometheus_engine_query_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "Query Timings.",
							Unit:         "",
						},
					},
				},
				{
					identifier: "blackbox",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_gc_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "A summary of the GC invocation durations.",
							Unit:         "",
						},
					},
				},
			},
			responseLen: 2,
		},
		// With a limit for the number of metadata per metric.
		{
			endpoint: api.metricMetadata,
			query:    url.Values{"limit_per_metric": []string{"1"}},
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Repeated metadata",
							Unit:         "",
						},
						{
							MetricFamily: "go_gc_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "A summary of the GC invocation durations.",
							Unit:         "",
						},
					},
				},
			},
			response: map[string][]metadata.Metadata{
				"go_threads": {
					{Type: model.MetricTypeGauge, Help: "Number of OS threads created"},
				},
				"go_gc_duration_seconds": {
					{Type: model.MetricTypeSummary, Help: "A summary of the GC invocation durations."},
				},
			},
			responseAsJSON: `{"go_gc_duration_seconds":[{"help":"A summary of the GC invocation durations.","type":"summary","unit":""}],"go_threads": [{"type":"gauge","unit":"","help":"Number of OS threads created"}]}`,
		},
		// With a limit for the number of metadata per metric and per metric.
		{
			endpoint: api.metricMetadata,
			query:    url.Values{"limit_per_metric": []string{"1"}, "limit": []string{"1"}},
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Repeated metadata",
							Unit:         "",
						},
						{
							MetricFamily: "go_gc_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "A summary of the GC invocation durations.",
							Unit:         "",
						},
					},
				},
			},
			responseLen:           1,
			responseMetadataTotal: 1,
		},

		// With a limit for the number of metadata per metric and per metric, while having multiple targets.
		{
			endpoint: api.metricMetadata,
			query:    url.Values{"limit_per_metric": []string{"1"}, "limit": []string{"1"}},
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Repeated metadata",
							Unit:         "",
						},
						{
							MetricFamily: "go_gc_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "A summary of the GC invocation durations.",
							Unit:         "",
						},
					},
				},
				{
					identifier: "blackbox",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created, but from a different target",
							Unit:         "",
						},
						{
							MetricFamily: "go_gc_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "A summary of the GC invocation durations, but from a different target.",
							Unit:         "",
						},
					},
				},
			},
			responseLen:           1,
			responseMetadataTotal: 1,
		},
		// When requesting a specific metric that is present.
		{
			endpoint: api.metricMetadata,
			query:    url.Values{"metric": []string{"go_threads"}},
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
					},
				},
				{
					identifier: "blackbox",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_gc_duration_seconds",
							Type:         model.MetricTypeSummary,
							Help:         "A summary of the GC invocation durations.",
							Unit:         "",
						},
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads that were created.",
							Unit:         "",
						},
					},
				},
			},
			response: map[string][]metadata.Metadata{
				"go_threads": {
					{Type: model.MetricTypeGauge, Help: "Number of OS threads created"},
					{Type: model.MetricTypeGauge, Help: "Number of OS threads that were created."},
				},
			},
			responseAsJSON: `{"go_threads": [{"type":"gauge","unit":"","help":"Number of OS threads created"},{"type":"gauge","unit":"","help":"Number of OS threads that were created."}]}`,
			sorter: func(m any) {
				v := m.(map[string][]metadata.Metadata)["go_threads"]

				sort.Slice(v, func(i, j int) bool {
					return v[i].Help < v[j].Help
				})
			},
		},
		// With a specific metric that is not present.
		{
			endpoint: api.metricMetadata,
			query:    url.Values{"metric": []string{"go_gc_duration_seconds"}},
			metadata: []targetMetadata{
				{
					identifier: "test",
					metadata: []scrape.MetricMetadata{
						{
							MetricFamily: "go_threads",
							Type:         model.MetricTypeGauge,
							Help:         "Number of OS threads created",
							Unit:         "",
						},
					},
				},
			},
			response: map[string][]metadata.Metadata{},
		},
		// With no available metadata.
		{
			endpoint: api.metricMetadata,
			response: map[string][]metadata.Metadata{},
		},
		{
			endpoint: api.serveConfig,
			response: &prometheusConfig{
				YAML: samplePrometheusCfg.String(),
			},
		},
		{
			endpoint: api.serveFlags,
			response: sampleFlagMap,
		},
		{
			endpoint: api.alerts,
			response: &AlertDiscovery{
				Alerts: []*Alert{
					{
						Labels:      labels.FromStrings("alertname", "test_metric5", "name", "tm5"),
						Annotations: labels.Labels{},
						State:       "pending",
						Value:       "1e+00",
					},
				},
			},
			zeroFunc: func(i any) {
				if i != nil {
					v := i.(*AlertDiscovery)
					for _, alert := range v.Alerts {
						alert.ActiveAt = nil
					}
				}
			},
		},
		{
			endpoint: api.rules,
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric4",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "pending",
								Name:        "test_metric5",
								Query:       "vector(1)",
								Duration:    1,
								Labels:      labels.FromStrings("name", "tm5"),
								Annotations: labels.Labels{},
								Alerts: []*Alert{
									{
										Labels:      labels.FromStrings("alertname", "test_metric5", "name", "tm5"),
										Annotations: labels.Labels{},
										State:       "pending",
										Value:       "1e+00",
									},
								},
								Health: "ok",
								Type:   "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric6",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("testlabel", "rule"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric7",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("templatedlabel", "{{ $externalURL }}"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							RecordingRule{
								Name:   "recording-rule-1",
								Query:  "vector(1)",
								Labels: labels.Labels{},
								Health: "ok",
								Type:   "recording",
							},
							RecordingRule{
								Name:   "recording-rule-2",
								Query:  "vector(1)",
								Labels: labels.FromStrings("testlabel", "rule"),
								Health: "ok",
								Type:   "recording",
							},
						},
					},
					{
						Name:     "grp2",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"exclude_alerts": []string{"true"},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      nil,
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric4",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      nil,
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "pending",
								Name:        "test_metric5",
								Query:       "vector(1)",
								Duration:    1,
								Labels:      labels.FromStrings("name", "tm5"),
								Annotations: labels.Labels{},
								Alerts:      nil,
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric6",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("testlabel", "rule"),
								Annotations: labels.Labels{},
								Alerts:      nil,
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric7",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("templatedlabel", "{{ $externalURL }}"),
								Annotations: labels.Labels{},
								Alerts:      nil,
								Health:      "ok",
								Type:        "alerting",
							},
							RecordingRule{
								Name:   "recording-rule-1",
								Query:  "vector(1)",
								Labels: labels.Labels{},
								Health: "ok",
								Type:   "recording",
							},
							RecordingRule{
								Name:   "recording-rule-2",
								Query:  "vector(1)",
								Labels: labels.FromStrings("testlabel", "rule"),
								Health: "ok",
								Type:   "recording",
							},
						},
					},
					{
						Name:     "grp2",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      nil,
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"type": []string{"alert"},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric4",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "pending",
								Name:        "test_metric5",
								Query:       "vector(1)",
								Duration:    1,
								Labels:      labels.FromStrings("name", "tm5"),
								Annotations: labels.Labels{},
								Alerts: []*Alert{
									{
										Labels:      labels.FromStrings("alertname", "test_metric5", "name", "tm5"),
										Annotations: labels.Labels{},
										State:       "pending",
										Value:       "1e+00",
									},
								},
								Health: "ok",
								Type:   "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric6",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("testlabel", "rule"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric7",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("templatedlabel", "{{ $externalURL }}"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
					{
						Name:     "grp2",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"type": []string{"record"},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							RecordingRule{
								Name:   "recording-rule-1",
								Query:  "vector(1)",
								Labels: labels.Labels{},
								Health: "ok",
								Type:   "recording",
							},
							RecordingRule{
								Name:   "recording-rule-2",
								Query:  "vector(1)",
								Labels: labels.FromStrings("testlabel", "rule"),
								Health: "ok",
								Type:   "recording",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query:    url.Values{"rule_name[]": []string{"test_metric4"}},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric4",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query:    url.Values{"rule_group[]": []string{"respond-with-nothing"}},
			response: &RuleDiscovery{RuleGroups: []*RuleGroup{}},
		},
		{
			endpoint: api.rules,
			query:    url.Values{"file[]": []string{"/path/to/file"}, "rule_name[]": []string{"test_metric4"}},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric4",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"match[]": []string{`{testlabel="rule"}`},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric6",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("testlabel", "rule"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							RecordingRule{
								Name:   "recording-rule-2",
								Query:  "vector(1)",
								Labels: labels.FromStrings("testlabel", "rule"),
								Health: "ok",
								Type:   "recording",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"type":    []string{"alert"},
				"match[]": []string{`{templatedlabel="{{ $externalURL }}"}`},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric7",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("templatedlabel", "{{ $externalURL }}"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"match[]": []string{`{testlabel="abc"}`},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{},
			},
		},
		// This is testing OR condition, the api response should return rule if it matches one of the label selector
		{
			endpoint: api.rules,
			query: url.Values{
				"match[]": []string{`{testlabel="abc"}`, `{testlabel="rule"}`},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric6",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("testlabel", "rule"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							RecordingRule{
								Name:   "recording-rule-2",
								Query:  "vector(1)",
								Labels: labels.FromStrings("testlabel", "rule"),
								Health: "ok",
								Type:   "recording",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"type":    []string{"record"},
				"match[]": []string{`{testlabel="rule"}`},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							RecordingRule{
								Name:   "recording-rule-2",
								Query:  "vector(1)",
								Labels: labels.FromStrings("testlabel", "rule"),
								Health: "ok",
								Type:   "recording",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"type":    []string{"alert"},
				"match[]": []string{`{testlabel="rule"}`},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric6",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("testlabel", "rule"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"group_limit": []string{"1"},
			},
			response: &RuleDiscovery{
				GroupNextToken: getRuleGroupNextToken("/path/to/file", "grp2"),
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric4",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "pending",
								Name:        "test_metric5",
								Query:       "vector(1)",
								Duration:    1,
								Labels:      labels.FromStrings("name", "tm5"),
								Annotations: labels.Labels{},
								Alerts: []*Alert{
									{
										Labels:      labels.FromStrings("alertname", "test_metric5", "name", "tm5"),
										Annotations: labels.Labels{},
										State:       "pending",
										Value:       "1e+00",
									},
								},
								Health: "ok",
								Type:   "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric6",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("testlabel", "rule"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric7",
								Query:       "up == 1",
								Duration:    1,
								Labels:      labels.FromStrings("templatedlabel", "{{ $externalURL }}"),
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
							RecordingRule{
								Name:   "recording-rule-1",
								Query:  "vector(1)",
								Labels: labels.Labels{},
								Health: "ok",
								Type:   "recording",
							},
							RecordingRule{
								Name:   "recording-rule-2",
								Query:  "vector(1)",
								Labels: labels.FromStrings("testlabel", "rule"),
								Health: "ok",
								Type:   "recording",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{
			endpoint: api.rules,
			query: url.Values{
				"group_limit":      []string{"1"},
				"group_next_token": []string{getRuleGroupNextToken("/path/to/file", "grp2")},
			},
			response: &RuleDiscovery{
				RuleGroups: []*RuleGroup{
					{
						Name:     "grp2",
						File:     "/path/to/file",
						Interval: 1,
						Limit:    0,
						Rules: []Rule{
							AlertingRule{
								State:       "inactive",
								Name:        "test_metric3",
								Query:       "absent(test_metric3) != 1",
								Duration:    1,
								Labels:      labels.Labels{},
								Annotations: labels.Labels{},
								Alerts:      []*Alert{},
								Health:      "ok",
								Type:        "alerting",
							},
						},
					},
				},
			},
			zeroFunc: rulesZeroFunc,
		},
		{ // invalid pagination request
			endpoint: api.rules,
			query: url.Values{
				"group_next_token": []string{getRuleGroupNextToken("/path/to/file", "grp2")},
			},
			errType:  errorBadData,
			zeroFunc: rulesZeroFunc,
		},
		{ // invalid group_limit
			endpoint: api.rules,
			query: url.Values{
				"group_limit":      []string{"0"},
				"group_next_token": []string{getRuleGroupNextToken("/path/to/file", "grp2")},
			},
			errType:  errorBadData,
			zeroFunc: rulesZeroFunc,
		},
		{ // Pagination token is invalid due to changes in the rule groups
			endpoint: api.rules,
			query: url.Values{
				"group_limit":      []string{"1"},
				"group_next_token": []string{getRuleGroupNextToken("/removed/file", "notfound")},
			},
			errType:  errorBadData,
			zeroFunc: rulesZeroFunc,
		},
		{ // groupNextToken should not be in empty response
			endpoint: api.rules,
			query: url.Values{
				"match[]":     []string{`{testlabel="abc-cannot-find"}`},
				"group_limit": []string{"1"},
			},
			responseAsJSON: `{"groups":[]}`,
		},
		{
			endpoint: api.queryExemplars,
			query: url.Values{
				"query": []string{`test_metric3{foo="boo"} - test_metric4{foo="bar"}`},
				"start": []string{"0"},
				"end":   []string{"4"},
			},
			// Note extra integer length of timestamps for exemplars because of millisecond preservation
			// of timestamps within Prometheus (see timestamp package).

			response: []exemplar.QueryResult{
				{
					SeriesLabels: labels.FromStrings("__name__", "test_metric3", "foo", "boo", "dup", "1"),
					Exemplars: []exemplar.Exemplar{
						{
							Labels: labels.FromStrings("id", "abc"),
							Value:  10,
							Ts:     timestamp.FromTime(start.Add(2 * time.Second)),
						},
					},
				},
				{
					SeriesLabels: labels.FromStrings("__name__", "test_metric4", "foo", "bar", "dup", "1"),
					Exemplars: []exemplar.Exemplar{
						{
							Labels: labels.FromStrings("id", "lul"),
							Value:  10,
							Ts:     timestamp.FromTime(start.Add(4 * time.Second)),
						},
					},
				},
			},
		},
		{
			endpoint: api.queryExemplars,
			query: url.Values{
				"query": []string{`{foo="boo"}`},
				"start": []string{"4"},
				"end":   []string{"4.1"},
			},
			response: []exemplar.QueryResult{
				{
					SeriesLabels: labels.FromStrings("__name__", "test_metric3", "foo", "boo", "dup", "1"),
					Exemplars: []exemplar.Exemplar{
						{
							Labels: labels.FromStrings("id", "abc2"),
							Value:  10,
							Ts:     4053,
						},
					},
				},
			},
		},
		{
			endpoint: api.queryExemplars,
			query: url.Values{
				"query": []string{`{foo="boo"}`},
			},
			response: []exemplar.QueryResult{
				{
					SeriesLabels: labels.FromStrings("__name__", "test_metric3", "foo", "boo", "dup", "1"),
					Exemplars: []exemplar.Exemplar{
						{
							Labels: labels.FromStrings("id", "abc"),
							Value:  10,
							Ts:     2000,
						},
						{
							Labels: labels.FromStrings("id", "abc2"),
							Value:  10,
							Ts:     4053,
						},
					},
				},
			},
		},
		{
			endpoint: api.queryExemplars,
			query: url.Values{
				"query": []string{`{__name__="test_metric5"}`},
			},
			response: []exemplar.QueryResult{},
		},
	}

	if testLabelAPI {
		tests = append(tests, []test{
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "__name__",
				},
				response: []string{
					"test_metric1",
					"test_metric2",
					"test_metric3",
					"test_metric4",
					"test_metric5",
				},
			},
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Bad name parameter
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "host.name\xff",
				},
				errType: errorBadData,
			},
			// Valid utf8 name parameter for utf8 validation.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "host.name",
				},
				response: []string{
					"localhost",
				},
			},
			// Valid escaped utf8 name parameter for utf8 validation.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "U__junk_0a__7b__7d__2c__3d_:_20__20_chars",
				},
				response: []string{
					"bar",
				},
			},
			// Start and end before LabelValues starts.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"-2"},
					"end":   []string{"-1"},
				},
				response: []string{},
			},
			// Start and end within LabelValues.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"1"},
					"end":   []string{"100"},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Start before LabelValues, end within LabelValues.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"-1"},
					"end":   []string{"3"},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Start before LabelValues starts, end after LabelValues ends.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"1969-12-31T00:00:00Z"},
					"end":   []string{"1970-02-01T00:02:03Z"},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Start with bad data, end within LabelValues.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"boop"},
					"end":   []string{"1"},
				},
				errType: errorBadData,
			},
			// Start within LabelValues, end after.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"1"},
					"end":   []string{"100000000"},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Start and end after LabelValues ends.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"148966367200.372"},
					"end":   []string{"148966367200.972"},
				},
				response: []string{},
			},
			// Only provide Start within LabelValues, don't provide an end time.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"start": []string{"2"},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Only provide end within LabelValues, don't provide a start time.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"end": []string{"100"},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Label values with bad matchers.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`{foo=""`, `test_metric2`},
				},
				errType: errorBadData,
			},
			// Label values with empty matchers.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`{foo=""}`},
				},
				errType: errorBadData,
			},
			// Label values with matcher.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`test_metric2`},
				},
				response: []string{
					"boo",
				},
			},
			// Label values with matcher.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`test_metric1`},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Label values with matcher using label filter.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`test_metric1{foo="bar"}`},
				},
				response: []string{
					"bar",
				},
			},
			// Label values with matcher and time range.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`test_metric1`},
					"start":   []string{"1"},
					"end":     []string{"100000000"},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Try to overlap the selected series set as much as possible to test that the value de-duplication works.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`test_metric4{dup=~"^1"}`, `test_metric4{foo=~".+o$"}`},
				},
				response: []string{
					"bar",
					"boo",
				},
			},
			// Label values with limit.
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "__name__",
				},
				query: url.Values{
					"limit": []string{"2"},
				},
				responseLen:   2, // API does not specify which particular values will come back.
				warningsCount: 1,
			},
			{
				endpoint: api.labelValues,
				params: map[string]string{
					"name": "__name__",
				},
				query: url.Values{
					"limit": []string{"5"},
				},
				responseLen:   5, // API does not specify which particular values will come back.
				warningsCount: 0, // No warnings if limit isn't exceeded.
			},
			// Label names.
			{
				endpoint: api.labelNames,
				response: []string{"__name__", "dup", "foo", "host.name", "junk\n{},=:  chars"},
			},
			// Start and end before Label names starts.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"-2"},
					"end":   []string{"-1"},
				},
				response: []string{},
			},
			// Start and end within Label names.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"1"},
					"end":   []string{"100"},
				},
				response: []string{"__name__", "dup", "foo", "host.name", "junk\n{},=:  chars"},
			},
			// Start before Label names, end within Label names.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"-1"},
					"end":   []string{"10"},
				},
				response: []string{"__name__", "dup", "foo", "host.name", "junk\n{},=:  chars"},
			},

			// Start before Label names starts, end after Label names ends.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"-1"},
					"end":   []string{"100000"},
				},
				response: []string{"__name__", "dup", "foo", "host.name", "junk\n{},=:  chars"},
			},
			// Start with bad data for Label names, end within Label names.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"boop"},
					"end":   []string{"1"},
				},
				errType: errorBadData,
			},
			// Start within Label names, end after.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"1"},
					"end":   []string{"1000000006"},
				},
				response: []string{"__name__", "dup", "foo", "host.name", "junk\n{},=:  chars"},
			},
			// Start and end after Label names ends.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"148966367200.372"},
					"end":   []string{"148966367200.972"},
				},
				response: []string{},
			},
			// Only provide Start within Label names, don't provide an end time.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"start": []string{"4"},
				},
				response: []string{"__name__", "dup", "foo", "host.name", "junk\n{},=:  chars"},
			},
			// Only provide End within Label names, don't provide a start time.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"end": []string{"20"},
				},
				response: []string{"__name__", "dup", "foo", "host.name", "junk\n{},=:  chars"},
			},
			// Label names with bad matchers.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"match[]": []string{`{foo=""`, `test_metric2`},
				},
				errType: errorBadData,
			},
			// Label values with empty matchers.
			{
				endpoint: api.labelNames,
				params: map[string]string{
					"name": "foo",
				},
				query: url.Values{
					"match[]": []string{`{foo=""}`},
				},
				errType: errorBadData,
			},
			// Label names with matcher.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"match[]": []string{`test_metric2`},
				},
				response: []string{"__name__", "foo"},
			},
			// Label names with matcher.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"match[]": []string{`test_metric3`},
				},
				response: []string{"__name__", "dup", "foo"},
			},
			// Label names with matcher using label filter.
			// There is no matching series.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"match[]": []string{`test_metric1{foo="test"}`},
				},
				response: []string{},
			},
			// Label names with matcher and time range.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"match[]": []string{`test_metric2`},
					"start":   []string{"1"},
					"end":     []string{"100000000"},
				},
				response: []string{"__name__", "foo"},
			},
			// Label names with limit.
			{
				endpoint: api.labelNames,
				query: url.Values{
					"limit": []string{"2"},
				},
				responseLen:   2, // API does not specify which particular values will come back.
				warningsCount: 1,
			},
			{
				endpoint: api.labelNames,
				query: url.Values{
					"limit": []string{"5"},
				},
				responseLen:   5, // API does not specify which particular values will come back.
				warningsCount: 0, // No warnings if limit isn't exceeded.
			},
		}...)
	}

	methods := func(f apiFunc) []string {
		fp := reflect.ValueOf(f).Pointer()
		if fp == reflect.ValueOf(api.query).Pointer() || fp == reflect.ValueOf(api.queryRange).Pointer() || fp == reflect.ValueOf(api.series).Pointer() {
			return []string{http.MethodGet, http.MethodPost}
		}
		return []string{http.MethodGet}
	}

	request := func(m string, q url.Values) (*http.Request, error) {
		if m == http.MethodPost {
			r, err := http.NewRequest(m, "http://example.com", strings.NewReader(q.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.RemoteAddr = "127.0.0.1:20201"
			return r, err
		}
		r, err := http.NewRequest(m, fmt.Sprintf("http://example.com?%s", q.Encode()), http.NoBody)
		r.RemoteAddr = "127.0.0.1:20201"
		return r, err
	}

	for i, test := range tests {
		t.Run(fmt.Sprintf("run %d %s %q", i, describeAPIFunc(test.endpoint), test.query.Encode()), func(t *testing.T) {
			for _, method := range methods(test.endpoint) {
				t.Run(method, func(t *testing.T) {
					// Build a context with the correct request params.
					ctx := context.Background()
					for p, v := range test.params {
						ctx = route.WithParam(ctx, p, v) //nolint:fatcontext // This is intentional to provide the route params.
					}

					req, err := request(method, test.query)
					require.NoError(t, err)

					tr.ResetMetadataStore()
					for _, tm := range test.metadata {
						err := tr.SetMetadataStoreForTargets(tm.identifier, &testMetaStore{Metadata: tm.metadata})
						require.NoError(t, err)
					}

					res := test.endpoint(req.WithContext(ctx))
					if res.finalizer != nil {
						// Finalizers were added to ensure closed readers on API panics, ensure they are closed here too.
						res.finalizer()
					}
					assertAPIError(t, res.err, test.errType)

					if test.sorter != nil {
						test.sorter(res.data)
					}

					if test.responseLen != 0 {
						assertAPIResponseLength(t, res.data, test.responseLen)
						if test.responseMetadataTotal != 0 {
							assertAPIResponseMetadataLen(t, res.data, test.responseMetadataTotal)
						}
					} else {
						if test.zeroFunc != nil {
							test.zeroFunc(res.data)
						}
						if test.response != nil {
							assertAPIResponse(t, res.data, test.response)
						}
					}

					if test.responseAsJSON != "" {
						json := jsoniter.ConfigCompatibleWithStandardLibrary
						s, err := json.Marshal(res.data)
						require.NoError(t, err)
						require.JSONEq(t, test.responseAsJSON, string(s))
					}

					require.Len(t, res.warnings, test.warningsCount)
				})
			}
		})
	}
}

func describeAPIFunc(f apiFunc) string {
	name := runtime.FuncForPC(reflect.ValueOf(f).Pointer()).Name()
	return strings.Split(name[strings.LastIndex(name, ".")+1:], "-")[0]
}

func assertAPIError(t *testing.T, got *apiError, exp errorType) {
	t.Helper()

	if exp.num == ErrorNone {
		require.Nil(t, got)
	} else {
		require.NotNil(t, got)
		require.Equal(t, exp, got.typ, "(%q)", got)
	}
}

func assertAPIResponse(t *testing.T, got, exp any) {
	t.Helper()

	testutil.RequireEqualWithOptions(t, exp, got, []cmp.Option{
		cmpopts.IgnoreUnexported(regexp.Regexp{}),
	})
}

func assertAPIResponseLength(t *testing.T, got any, expLen int) {
	t.Helper()

	gotLen := reflect.ValueOf(got).Len()
	require.Equal(t, expLen, gotLen, "Response length does not match")
}

func assertAPIResponseMetadataLen(t *testing.T, got any, expLen int) {
	t.Helper()

	var gotLen int
	response := got.(map[string][]metadata.Metadata)
	for _, m := range response {
		gotLen += len(m)
	}

	require.Equal(t, expLen, gotLen, "Amount of metadata in the response does not match")
}

type fakeDB struct {
	err        error
	blockMetas []tsdb.BlockMeta
}

func (f *fakeDB) CleanTombstones() error { return f.err }

func (f *fakeDB) BlockMetas() ([]tsdb.BlockMeta, error) {
	return f.blockMetas, nil
}
func (f *fakeDB) Delete(context.Context, int64, int64, ...*labels.Matcher) error { return f.err }
func (f *fakeDB) Snapshot(string, bool) error                                    { return f.err }
func (*fakeDB) Stats(statsByLabelName string, limit int) (_ *tsdb.Stats, retErr error) {
	dbDir, err := os.MkdirTemp("", "tsdb-api-ready")
	if err != nil {
		return nil, err
	}
	defer func() {
		err := os.RemoveAll(dbDir)
		if retErr != nil {
			retErr = err
		}
	}()
	opts := tsdb.DefaultHeadOptions()
	opts.ChunkRange = 1000
	h, _ := tsdb.NewHead(nil, nil, nil, nil, opts, nil)
	return h.Stats(statsByLabelName, limit), nil
}

func (*fakeDB) WALReplayStatus() (tsdb.WALReplayStatus, error) {
	return tsdb.WALReplayStatus{}, nil
}

func TestAdminEndpoints(t *testing.T) {
	tsdb, tsdbWithError, tsdbNotReady := &fakeDB{}, &fakeDB{err: errors.New("some error")}, &fakeDB{err: fmt.Errorf("wrap: %w", tsdb.ErrNotReady)}
	snapshotAPI := func(api *API) apiFunc { return api.snapshot }
	cleanAPI := func(api *API) apiFunc { return api.cleanTombstones }
	deleteAPI := func(api *API) apiFunc { return api.deleteSeries }

	for _, tc := range []struct {
		db          *fakeDB
		enableAdmin bool
		endpoint    func(api *API) apiFunc
		method      string
		values      url.Values

		errType errorType
	}{
		// Tests for the snapshot endpoint.
		{
			db:          tsdb,
			enableAdmin: false,
			endpoint:    snapshotAPI,

			errType: errorUnavailable,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    snapshotAPI,

			errType: errorNone,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    snapshotAPI,
			values:      map[string][]string{"skip_head": {"true"}},

			errType: errorNone,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    snapshotAPI,
			values:      map[string][]string{"skip_head": {"xxx"}},

			errType: errorBadData,
		},
		{
			db:          tsdbWithError,
			enableAdmin: true,
			endpoint:    snapshotAPI,

			errType: errorInternal,
		},
		{
			db:          tsdbNotReady,
			enableAdmin: true,
			endpoint:    snapshotAPI,

			errType: errorUnavailable,
		},
		// Tests for the cleanTombstones endpoint.
		{
			db:          tsdb,
			enableAdmin: false,
			endpoint:    cleanAPI,

			errType: errorUnavailable,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    cleanAPI,

			errType: errorNone,
		},
		{
			db:          tsdbWithError,
			enableAdmin: true,
			endpoint:    cleanAPI,

			errType: errorInternal,
		},
		{
			db:          tsdbNotReady,
			enableAdmin: true,
			endpoint:    cleanAPI,

			errType: errorUnavailable,
		},
		// Tests for the deleteSeries endpoint.
		{
			db:          tsdb,
			enableAdmin: false,
			endpoint:    deleteAPI,

			errType: errorUnavailable,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    deleteAPI,

			errType: errorBadData,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    deleteAPI,
			values:      map[string][]string{"match[]": {"123"}},

			errType: errorBadData,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    deleteAPI,
			values:      map[string][]string{"match[]": {"up"}, "start": {"xxx"}},

			errType: errorBadData,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    deleteAPI,
			values:      map[string][]string{"match[]": {"up"}, "end": {"xxx"}},

			errType: errorBadData,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    deleteAPI,
			values:      map[string][]string{"match[]": {"up"}},

			errType: errorNone,
		},
		{
			db:          tsdb,
			enableAdmin: true,
			endpoint:    deleteAPI,
			values:      map[string][]string{"match[]": {"up{job!=\"foo\"}", "{job=~\"bar.+\"}", "up{instance!~\"fred.+\"}"}},

			errType: errorNone,
		},
		{
			db:          tsdbWithError,
			enableAdmin: true,
			endpoint:    deleteAPI,
			values:      map[string][]string{"match[]": {"up"}},

			errType: errorInternal,
		},
		{
			db:          tsdbNotReady,
			enableAdmin: true,
			endpoint:    deleteAPI,
			values:      map[string][]string{"match[]": {"up"}},

			errType: errorUnavailable,
		},
	} {
		t.Run("", func(t *testing.T) {
			dir := t.TempDir()

			api := &API{
				db:          tc.db,
				dbDir:       dir,
				ready:       func(f http.HandlerFunc) http.HandlerFunc { return f },
				enableAdmin: tc.enableAdmin,
				parser:      testParser,
			}

			endpoint := tc.endpoint(api)
			req, err := http.NewRequest(tc.method, fmt.Sprintf("?%s", tc.values.Encode()), http.NoBody)
			require.NoError(t, err)

			res := setUnavailStatusOnTSDBNotReady(endpoint(req))
			assertAPIError(t, res.err, tc.errType)
		})
	}
}

func TestRespondSuccess(t *testing.T) {
	api := API{
		logger: promslog.NewNopLogger(),
	}

	api.ClearCodecs()
	api.InstallCodec(JSONCodec{})
	api.InstallCodec(&testCodec{contentType: MIMEType{"test", "cannot-encode"}, canEncode: false})
	api.InstallCodec(&testCodec{contentType: MIMEType{"test", "can-encode"}, canEncode: true})
	api.InstallCodec(&testCodec{contentType: MIMEType{"test", "can-encode-2"}, canEncode: true})

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.respond(w, r, "test", nil, "")
	}))
	defer s.Close()

	for _, tc := range []struct {
		name                string
		acceptHeader        string
		expectedContentType string
		expectedBody        string
	}{
		{
			name:                "no Accept header",
			expectedContentType: "application/json",
			expectedBody:        `{"status":"success","data":"test"}`,
		},
		{
			name:                "Accept header with single content type which is suitable",
			acceptHeader:        "test/can-encode",
			expectedContentType: "test/can-encode",
			expectedBody:        `response from test/can-encode codec`,
		},
		{
			name:                "Accept header with single content type which is not available",
			acceptHeader:        "test/not-registered",
			expectedContentType: "application/json",
			expectedBody:        `{"status":"success","data":"test"}`,
		},
		{
			name:                "Accept header with single content type which cannot encode the response payload",
			acceptHeader:        "test/cannot-encode",
			expectedContentType: "application/json",
			expectedBody:        `{"status":"success","data":"test"}`,
		},
		{
			name:                "Accept header with multiple content types, all of which are suitable",
			acceptHeader:        "test/can-encode, test/can-encode-2",
			expectedContentType: "test/can-encode",
			expectedBody:        `response from test/can-encode codec`,
		},
		{
			name:                "Accept header with multiple content types, only one of which is available",
			acceptHeader:        "test/not-registered, test/can-encode",
			expectedContentType: "test/can-encode",
			expectedBody:        `response from test/can-encode codec`,
		},
		{
			name:                "Accept header with multiple content types, only one of which can encode the response payload",
			acceptHeader:        "test/cannot-encode, test/can-encode",
			expectedContentType: "test/can-encode",
			expectedBody:        `response from test/can-encode codec`,
		},
		{
			name:                "Accept header with multiple content types, none of which are available",
			acceptHeader:        "test/not-registered, test/also-not-registered",
			expectedContentType: "application/json",
			expectedBody:        `{"status":"success","data":"test"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, s.URL, http.NoBody)
			require.NoError(t, err)

			if tc.acceptHeader != "" {
				req.Header.Set("Accept", tc.acceptHeader)
			}

			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)

			body, err := io.ReadAll(resp.Body)
			defer resp.Body.Close()
			require.NoError(t, err)

			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, tc.expectedContentType, resp.Header.Get("Content-Type"))
			require.Equal(t, tc.expectedBody, string(body))
		})
	}
}

func TestRespondSuccess_DefaultCodecCannotEncodeResponse(t *testing.T) {
	api := API{
		logger: promslog.NewNopLogger(),
	}

	api.ClearCodecs()
	api.InstallCodec(&testCodec{contentType: MIMEType{"application", "default-format"}, canEncode: false})

	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.respond(w, r, "test", nil, "")
	}))
	defer s.Close()

	req, err := http.NewRequest(http.MethodGet, s.URL, http.NoBody)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	body, err := io.ReadAll(resp.Body)
	defer resp.Body.Close()
	require.NoError(t, err)

	require.Equal(t, http.StatusNotAcceptable, resp.StatusCode)
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	require.JSONEq(t, `{"status":"error","errorType":"not_acceptable","error":"cannot encode response as application/default-format"}`, string(body))
}

func TestServeTSDBBlocks(t *testing.T) {
	blockMeta := tsdb.BlockMeta{
		ULID:    ulid.MustNew(ulid.Now(), nil),
		MinTime: 0,
		MaxTime: 1000,
		Stats: tsdb.BlockStats{
			NumSeries: 10,
		},
	}

	db := &fakeDB{
		blockMetas: []tsdb.BlockMeta{blockMeta},
	}

	api := &API{
		db: db,
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/status/tsdb/blocks", http.NoBody)
	w := httptest.NewRecorder()

	result := api.serveTSDBBlocks(req)

	json.NewEncoder(w).Encode(result.data)

	resp := w.Result()
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)

	var resultData struct {
		Blocks []tsdb.BlockMeta `json:"blocks"`
	}
	err := json.NewDecoder(resp.Body).Decode(&resultData)
	require.NoError(t, err)
	require.Len(t, resultData.Blocks, 1)
	require.Equal(t, blockMeta, resultData.Blocks[0])
}

func TestRespondError(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		api := API{}
		api.respondError(w, &apiError{errorTimeout, errors.New("message")}, "test")
	}))
	defer s.Close()

	resp, err := http.Get(s.URL)
	require.NoError(t, err, "Error on test request")
	body, err := io.ReadAll(resp.Body)
	defer resp.Body.Close()
	require.NoError(t, err, "Error reading response body")
	want, have := http.StatusServiceUnavailable, resp.StatusCode
	require.Equal(t, want, have, "Return code %d expected in error response but got %d", want, have)
	h := resp.Header.Get("Content-Type")
	require.Equal(t, "application/json", h, "Expected Content-Type %q but got %q", "application/json", h)
	require.JSONEq(t, `{"status": "error", "data": "test", "errorType": "timeout", "error": "message"}`, string(body))
}

func TestMetadataDefaultTimeRange(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	var (
		gotMint, gotMaxt int64
		querierCalled    bool
	)
	queryable := searchTestQueryable{Queryable: storage.QueryableFunc(func(mint, maxt int64) (storage.Querier, error) {
		gotMint, gotMaxt, querierCalled = mint, maxt, true
		return storage.NoopQuerier(), nil
	})}

	for _, tc := range []struct {
		name        string
		defaultTR   time.Duration
		params      url.Values
		wantStart   time.Time
		wantEnd     time.Time
		wantWarning string
	}{
		{
			name:      "disabled, no start or end",
			params:    url.Values{},
			wantStart: MinTime,
			wantEnd:   MaxTime,
		},
		{
			name:      "disabled, start only",
			params:    url.Values{"start": {"9000"}},
			wantStart: time.Unix(9000, 0),
			wantEnd:   MaxTime,
		},
		{
			name:        "enabled, no start or end",
			defaultTR:   10 * time.Minute,
			params:      url.Values{},
			wantStart:   time.Unix(9400, 0),
			wantEnd:     now,
			wantWarning: "start or end not given, applied a default: start=1970-01-01T02:36:40Z, end=1970-01-01T02:46:40Z",
		},
		{
			name:        "enabled, end only",
			defaultTR:   10 * time.Minute,
			params:      url.Values{"end": {"5000"}},
			wantStart:   time.Unix(4400, 0),
			wantEnd:     time.Unix(5000, 0),
			wantWarning: "start or end not given, applied a default: start=1970-01-01T01:13:20Z, end=1970-01-01T01:23:20Z",
		},
		{
			name:        "enabled, start only",
			defaultTR:   10 * time.Minute,
			params:      url.Values{"start": {"9000"}},
			wantStart:   time.Unix(9000, 0),
			wantEnd:     now,
			wantWarning: "start or end not given, applied a default: start=1970-01-01T02:30:00Z, end=1970-01-01T02:46:40Z",
		},
		{
			name:      "enabled, start and end",
			defaultTR: 10 * time.Minute,
			params:    url.Values{"start": {"1000"}, "end": {"2000"}},
			wantStart: time.Unix(1000, 0),
			wantEnd:   time.Unix(2000, 0),
		},
	} {
		for _, endpoint := range []struct {
			name string
			call func(*API, *http.Request) apiFuncResult
		}{
			{"series", (*API).series},
			{"label names", (*API).labelNames},
			{"label values", func(api *API, r *http.Request) apiFuncResult {
				return api.labelValues(r.WithContext(route.WithParam(r.Context(), "name", "job")))
			}},
		} {
			t.Run(tc.name+"/"+endpoint.name, func(t *testing.T) {
				gotMint, gotMaxt, querierCalled = 0, 0, false
				api := &API{
					Queryable:                queryable,
					parser:                   testParser,
					now:                      func() time.Time { return now },
					metadataDefaultTimeRange: tc.defaultTR,
				}
				params := maps.Clone(tc.params)
				params.Set("match[]", "up")
				req := httptest.NewRequest(http.MethodGet, "/?"+params.Encode(), http.NoBody)

				res := endpoint.call(api, req)
				if res.finalizer != nil {
					res.finalizer()
				}
				require.Nil(t, res.err)
				require.True(t, querierCalled)
				require.Equal(t, timestamp.FromTime(tc.wantStart), gotMint)
				require.Equal(t, timestamp.FromTime(tc.wantEnd), gotMaxt)
				if tc.wantWarning == "" {
					require.Empty(t, res.warnings)
				} else {
					require.Len(t, res.warnings, 1)
					require.Contains(t, res.warnings, tc.wantWarning)
				}
			})
		}
	}
}

func TestParseTimeParam(t *testing.T) {
	type resultType struct {
		asTime  time.Time
		asError func() error
	}

	ts, err := parseTime("1582468023986")
	require.NoError(t, err)

	tests := []struct {
		paramName    string
		paramValue   string
		defaultValue time.Time
		result       resultType
	}{
		{ // When data is valid.
			paramName:    "start",
			paramValue:   "1582468023986",
			defaultValue: MinTime,
			result: resultType{
				asTime:  ts,
				asError: nil,
			},
		},
		{ // When data is empty string.
			paramName:    "end",
			paramValue:   "",
			defaultValue: MaxTime,
			result: resultType{
				asTime:  MaxTime,
				asError: nil,
			},
		},
		{ // When data is not valid.
			paramName:    "foo",
			paramValue:   "baz",
			defaultValue: MaxTime,
			result: resultType{
				asTime: time.Time{},
				asError: func() error {
					_, err := parseTime("baz")
					return fmt.Errorf("invalid time value for '%s': %w", "foo", err)
				},
			},
		},
	}

	for _, test := range tests {
		req, err := http.NewRequest(http.MethodGet, "localhost:42/foo?"+test.paramName+"="+test.paramValue, http.NoBody)
		require.NoError(t, err)

		result := test.result
		asTime, err := parseTimeParam(req, test.paramName, test.defaultValue)

		if err != nil {
			require.EqualError(t, err, result.asError().Error())
		} else {
			require.True(t, asTime.Equal(result.asTime), "time as return value: %s not parsed correctly. Expected %s. Actual %s", test.paramValue, result.asTime, asTime)
		}
	}
}

func TestParseTime(t *testing.T) {
	ts, err := time.Parse(time.RFC3339Nano, "2015-06-03T13:21:58.555Z")
	if err != nil {
		panic(err)
	}

	tests := []struct {
		input  string
		fail   bool
		result time.Time
	}{
		{
			input: "",
			fail:  true,
		},
		{
			input: "abc",
			fail:  true,
		},
		{
			input: "30s",
			fail:  true,
		},
		{
			input:  "123",
			result: time.Unix(123, 0),
		},
		{
			input:  "123.123",
			result: time.Unix(123, 123000000),
		},
		{
			input:  "2015-06-03T13:21:58.555Z",
			result: ts,
		},
		{
			input:  "2015-06-03T14:21:58.555+01:00",
			result: ts,
		},
		{
			// Test float rounding.
			input:  "1543578564.705",
			result: time.Unix(1543578564, 705*1e6),
		},
		{
			input:  MinTime.Format(time.RFC3339Nano),
			result: MinTime,
		},
		{
			input:  MaxTime.Format(time.RFC3339Nano),
			result: MaxTime,
		},
	}

	for _, test := range tests {
		ts, err := parseTime(test.input)
		if !test.fail {
			require.NoError(t, err, "Unexpected error for %q", test.input)
			require.NotNil(t, ts)
			require.True(t, ts.Equal(test.result), "Expected time %v for input %q but got %v", test.result, test.input, ts)
			continue
		}
		require.Error(t, err, "Expected error for %q but got none", test.input)
	}
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		input  string
		fail   bool
		result time.Duration
	}{
		{
			input: "",
			fail:  true,
		}, {
			input: "abc",
			fail:  true,
		}, {
			input: "2015-06-03T13:21:58.555Z",
			fail:  true,
		}, {
			// Internal int64 overflow.
			input: "-148966367200.372",
			fail:  true,
		}, {
			// Internal int64 overflow.
			input: "148966367200.372",
			fail:  true,
		}, {
			// Exactly 2^63 nanoseconds, the value float64(math.MaxInt64) rounds to.
			input: "9223372036.854776",
			fail:  true,
		}, {
			input: "NaN",
			fail:  true,
		}, {
			// Largest duration that still fits in int64.
			input:  "9223372036.85477",
			result: time.Duration(9223372036854770688),
		}, {
			// float64(math.MinInt64) is exactly -2^63, which int64 does hold,
			// so the lower bound stays exclusive.
			input:  "-9223372036.854775808",
			result: time.Duration(-9223372036854775808),
		}, {
			input:  "123",
			result: 123 * time.Second,
		}, {
			input:  "123.333",
			result: 123*time.Second + 333*time.Millisecond,
		}, {
			// 1.001*1e9 is 1000999999.9999999 in float64: must not lose a nanosecond.
			input:  "1.001",
			result: time.Second + time.Millisecond,
		}, {
			input:  "1.003",
			result: time.Second + 3*time.Millisecond,
		}, {
			input:  "-1.001",
			result: -(time.Second + time.Millisecond),
		}, {
			input:  "15s",
			result: 15 * time.Second,
		}, {
			input:  "5m",
			result: 5 * time.Minute,
		},
	}

	for _, test := range tests {
		d, err := parseDuration(test.input)
		if !test.fail {
			require.NoError(t, err, "Unexpected error for %q", test.input)
			require.Equal(t, test.result, d, "Expected duration %v for input %q but got %v", test.result, test.input, d)
			continue
		}
		require.Error(t, err, "Expected error for %q but got none", test.input)
	}
}

func TestOptionsMethod(t *testing.T) {
	r := route.New()
	api := &API{ready: func(f http.HandlerFunc) http.HandlerFunc { return f }}
	api.Register(r)

	s := httptest.NewServer(r)
	defer s.Close()

	req, err := http.NewRequest(http.MethodOptions, s.URL+"/any_path", http.NoBody)
	require.NoError(t, err, "Error creating OPTIONS request")
	client := &http.Client{}
	resp, err := client.Do(req)
	require.NoError(t, err, "Error executing OPTIONS request")
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestTSDBStatus(t *testing.T) {
	tsdb := &fakeDB{}
	tsdbStatusAPI := func(api *API) apiFunc { return api.serveTSDBStatus }

	for i, tc := range []struct {
		db       *fakeDB
		endpoint func(api *API) apiFunc
		method   string
		values   url.Values

		errType errorType
	}{
		// Tests for the TSDB Status endpoint.
		{
			db:       tsdb,
			endpoint: tsdbStatusAPI,
			errType:  errorNone,
		},
		{
			db:       tsdb,
			endpoint: tsdbStatusAPI,
			values:   map[string][]string{"limit": {"20"}},
			errType:  errorNone,
		},
		{
			db:       tsdb,
			endpoint: tsdbStatusAPI,
			values:   map[string][]string{"limit": {"0"}},
			errType:  errorBadData,
		},
		{
			db:       tsdb,
			endpoint: tsdbStatusAPI,
			values:   map[string][]string{"limit": {"10000"}},
			errType:  errorNone,
		},
		{
			db:       tsdb,
			endpoint: tsdbStatusAPI,
			values:   map[string][]string{"limit": {"10001"}},
			errType:  errorBadData,
		},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			api := &API{db: tc.db, gatherer: prometheus.DefaultGatherer}
			endpoint := tc.endpoint(api)
			req, err := http.NewRequest(tc.method, fmt.Sprintf("?%s", tc.values.Encode()), http.NoBody)
			require.NoError(t, err, "Error when creating test request")
			res := endpoint(req)
			assertAPIError(t, res.err, tc.errType)
		})
	}
}

func TestSelfMetrics(t *testing.T) {
	api := &API{gatherer: prometheus.DefaultGatherer}

	t.Run("returns all metrics without filter", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "", http.NoBody)
		require.NoError(t, err)
		res := api.selfMetrics(req)
		assertAPIError(t, res.err, errorNone)
		families, ok := res.data.([]json.RawMessage)
		require.True(t, ok, "expected []json.RawMessage")
		require.NotEmpty(t, families, "expected at least one metric family from default gatherer")
	})

	t.Run("filters metrics by regex", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "?metric_name_pattern=go_.*", http.NoBody)
		require.NoError(t, err)
		req.Form = url.Values{"metric_name_pattern": {"go_.*"}}
		res := api.selfMetrics(req)
		assertAPIError(t, res.err, errorNone)
		families, ok := res.data.([]json.RawMessage)
		require.True(t, ok, "expected []json.RawMessage")
		require.NotEmpty(t, families)
		for _, raw := range families {
			var f map[string]any
			require.NoError(t, json.Unmarshal(raw, &f))
			name, _ := f["name"].(string)
			require.True(t, strings.HasPrefix(name, "go_"), "expected metric name to start with 'go_', got %q", name)
		}
	})

	t.Run("non-matching pattern returns empty", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "?metric_name_pattern=nonexistent_prefix_xyz_", http.NoBody)
		require.NoError(t, err)
		req.Form = url.Values{"metric_name_pattern": {"nonexistent_prefix_xyz_"}}
		res := api.selfMetrics(req)
		assertAPIError(t, res.err, errorNone)
		families, ok := res.data.([]json.RawMessage)
		require.True(t, ok, "expected []json.RawMessage")
		require.Empty(t, families)
	})

	t.Run("invalid regex returns error", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "?metric_name_pattern=[invalid", http.NoBody)
		require.NoError(t, err)
		req.Form = url.Values{"metric_name_pattern": {"[invalid"}}
		res := api.selfMetrics(req)
		assertAPIError(t, res.err, errorBadData)
	})

	t.Run("metric families have expected ProtoJSON structure", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "", http.NoBody)
		require.NoError(t, err)
		res := api.selfMetrics(req)
		assertAPIError(t, res.err, errorNone)
		families := res.data.([]json.RawMessage)
		for _, raw := range families {
			var f map[string]any
			require.NoError(t, json.Unmarshal(raw, &f))
			name, _ := f["name"].(string)
			require.NotEmpty(t, name, "metric family name should not be empty")
			typ, _ := f["type"].(string)
			require.NotEmpty(t, typ, "metric family type should not be empty")
			metrics, _ := f["metric"].([]any)
			require.NotEmpty(t, metrics, "metric family %q should have at least one metric", name)
		}
	})
}

func TestReturnAPIError(t *testing.T) {
	cases := []struct {
		err      error
		expected errorType
	}{
		{
			err:      promql.ErrStorage{Err: errors.New("storage error")},
			expected: errorInternal,
		}, {
			err:      fmt.Errorf("wrapped: %w", promql.ErrStorage{Err: errors.New("storage error")}),
			expected: errorInternal,
		}, {
			err:      promql.ErrQueryTimeout("timeout error"),
			expected: errorTimeout,
		}, {
			err:      fmt.Errorf("wrapped: %w", promql.ErrQueryTimeout("timeout error")),
			expected: errorTimeout,
		}, {
			err:      promql.ErrQueryCanceled("canceled error"),
			expected: errorCanceled,
		}, {
			err:      fmt.Errorf("wrapped: %w", promql.ErrQueryCanceled("canceled error")),
			expected: errorCanceled,
		}, {
			err:      errors.New("exec error"),
			expected: errorExec,
		}, {
			err:      context.Canceled,
			expected: errorCanceled,
		},
	}

	for ix, c := range cases {
		actual := returnAPIError(c.err)
		require.Error(t, actual, ix)
		require.Equal(t, c.expected, actual.typ, ix)
	}
}

// This is a global to avoid the benchmark being optimized away.
var testResponseWriter = httptest.ResponseRecorder{}

func BenchmarkRespond(b *testing.B) {
	points := []promql.FPoint{}
	for i := range 10000 {
		points = append(points, promql.FPoint{F: float64(i * 1000000), T: int64(i)})
	}
	matrix := promql.Matrix{}
	for i := range 1000 {
		matrix = append(matrix, promql.Series{
			Metric: labels.FromStrings("__name__", fmt.Sprintf("series%v", i),
				"label", fmt.Sprintf("series%v", i),
				"label2", fmt.Sprintf("series%v", i)),
			Floats: points[:10],
		})
	}
	series := []labels.Labels{}
	for i := range 1000 {
		series = append(series, labels.FromStrings("__name__", fmt.Sprintf("series%v", i),
			"label", fmt.Sprintf("series%v", i),
			"label2", fmt.Sprintf("series%v", i)))
	}

	cases := []struct {
		name     string
		response any
	}{
		{name: "10000 points no labels", response: &QueryData{
			ResultType: parser.ValueTypeMatrix,
			Result: promql.Matrix{
				promql.Series{
					Floats: points,
					Metric: labels.EmptyLabels(),
				},
			},
		}},
		{name: "1000 labels", response: series},
		{name: "1000 series 10 points", response: &QueryData{
			ResultType: parser.ValueTypeMatrix,
			Result:     matrix,
		}},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			request, err := http.NewRequest(http.MethodGet, "/does-not-matter", http.NoBody)
			require.NoError(b, err)
			b.ResetTimer()
			api := API{}
			api.InstallCodec(JSONCodec{})
			for b.Loop() {
				api.respond(&testResponseWriter, request, c.response, nil, "")
			}
		})
	}
}

func TestGetGlobalURL(t *testing.T) {
	mustParseURL := func(t *testing.T, u string) *url.URL {
		parsed, err := url.Parse(u)
		require.NoError(t, err)
		return parsed
	}

	testcases := []struct {
		input    *url.URL
		opts     GlobalURLOptions
		expected *url.URL
		errorful bool
	}{
		{
			mustParseURL(t, "http://127.0.0.1:9090"),
			GlobalURLOptions{
				ListenAddress: "127.0.0.1:9090",
				Host:          "127.0.0.1:9090",
				Scheme:        "http",
			},
			mustParseURL(t, "http://127.0.0.1:9090"),
			false,
		},
		{
			mustParseURL(t, "http://127.0.0.1:9090"),
			GlobalURLOptions{
				ListenAddress: "127.0.0.1:9090",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "https://prometheus.io"),
			false,
		},
		{
			mustParseURL(t, "http://example.com"),
			GlobalURLOptions{
				ListenAddress: "127.0.0.1:9090",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://example.com"),
			false,
		},
		{
			mustParseURL(t, "http://localhost:8080"),
			GlobalURLOptions{
				ListenAddress: "127.0.0.1:9090",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://prometheus.io:8080"),
			false,
		},
		{
			mustParseURL(t, "http://[::1]:8080"),
			GlobalURLOptions{
				ListenAddress: "127.0.0.1:9090",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://prometheus.io:8080"),
			false,
		},
		{
			mustParseURL(t, "http://localhost"),
			GlobalURLOptions{
				ListenAddress: "127.0.0.1:9090",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://prometheus.io"),
			false,
		},
		{
			mustParseURL(t, "http://localhost:9091"),
			GlobalURLOptions{
				ListenAddress: "[::1]:9090",
				Host:          "[::1]",
				Scheme:        "https",
			},
			mustParseURL(t, "http://[::1]:9091"),
			false,
		},
		{
			mustParseURL(t, "http://localhost:9091"),
			GlobalURLOptions{
				ListenAddress: "[::1]:9090",
				Host:          "[::1]:9090",
				Scheme:        "https",
			},
			mustParseURL(t, "http://[::1]:9091"),
			false,
		},
		{
			mustParseURL(t, "http://127.0.0.1:9100/metrics"),
			GlobalURLOptions{
				ListenAddress: "unix:///tmp/prom:1.sock",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://prometheus.io:9100/metrics"),
			false,
		},
		{
			mustParseURL(t, "http://localhost:8080"),
			GlobalURLOptions{
				ListenAddress: "unix://C:/prometheus/prom.sock",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://prometheus.io:8080"),
			false,
		},
		{
			mustParseURL(t, "http://localhost:8080"),
			GlobalURLOptions{
				ListenAddress: "unix:///tmp/prom.sock",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://prometheus.io:8080"),
			false,
		},
		{
			mustParseURL(t, "http://localhost/metrics"),
			GlobalURLOptions{
				ListenAddress: "unix:///tmp/prom.sock",
				Host:          "prometheus.io",
				Scheme:        "https",
			},
			mustParseURL(t, "http://prometheus.io/metrics"),
			false,
		},
	}

	for i, tc := range testcases {
		t.Run(fmt.Sprintf("Test %d", i), func(t *testing.T) {
			output, err := getGlobalURL(tc.input, tc.opts)
			if tc.errorful {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expected, output)
		})
	}
}

type testCodec struct {
	contentType MIMEType
	canEncode   bool
}

func (t *testCodec) ContentType() MIMEType {
	return t.contentType
}

func (t *testCodec) CanEncode(*Response) bool {
	return t.canEncode
}

func (t *testCodec) Encode(*Response) ([]byte, error) {
	return fmt.Appendf(nil, "response from %v codec", t.contentType), nil
}

func TestExtractQueryOpts(t *testing.T) {
	trueVal := true
	falseVal := false

	tests := []struct {
		name   string
		form   url.Values
		header http.Header
		expect promql.QueryOpts
		err    error
	}{
		{
			name: "with stats all",
			form: url.Values{
				"stats": []string{"all"},
			},
			expect: promql.NewPrometheusQueryOpts(true, 0, nil),

			err: nil,
		},
		{
			name: "with stats none",
			form: url.Values{
				"stats": []string{"none"},
			},
			expect: promql.NewPrometheusQueryOpts(false, 0, nil),
			err:    nil,
		},
		{
			name: "with lookback delta",
			form: url.Values{
				"stats":          []string{"all"},
				"lookback_delta": []string{"30s"},
			},
			expect: promql.NewPrometheusQueryOpts(true, 30*time.Second, nil),
			err:    nil,
		},
		{
			name: "with X-Prometheus-Use-Start-Timestamps header true",
			header: http.Header{
				"X-Prometheus-Use-Start-Timestamps": []string{"true"},
			},
			expect: promql.NewPrometheusQueryOpts(false, 0, &trueVal),
			err:    nil,
		},
		{
			name: "with X-Prometheus-Use-Start-Timestamps header false",
			header: http.Header{
				"X-Prometheus-Use-Start-Timestamps": []string{"false"},
			},
			expect: promql.NewPrometheusQueryOpts(false, 0, &falseVal),
			err:    nil,
		},
		{
			name: "with invalid X-Prometheus-Use-Start-Timestamps header",
			header: http.Header{
				"X-Prometheus-Use-Start-Timestamps": []string{"invalid"},
			},
			expect: nil,
			err:    errors.New(`error parsing X-Prometheus-Use-Start-Timestamps header: strconv.ParseBool: parsing "invalid": invalid syntax`),
		},
		{
			name: "with invalid lookback delta",
			form: url.Values{
				"lookback_delta": []string{"invalid"},
			},
			expect: nil,
			err:    errors.New(`error parsing lookback delta duration: cannot parse "invalid" to a valid duration`),
		},
	}

	for _, enableQueryCost := range []bool{false, true} {
		t.Run(fmt.Sprintf("query-cost=%t", enableQueryCost), func(t *testing.T) {
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					req := &http.Request{Form: test.form, Header: test.header}
					if req.Header == nil {
						req.Header = make(http.Header)
					}
					api := &API{enableQueryCost: enableQueryCost}
					opts, err := api.extractQueryOpts(req)
					require.Equal(t, test.expect, opts)
					if test.err == nil {
						require.NoError(t, err)
					} else {
						require.EqualError(t, err, test.err.Error())
					}
				})
			}
		})
	}
}

// Test query timeout parameter.
func TestQueryTimeout(t *testing.T) {
	s := promqltest.LoadedStorage(t, `
		load 1m
			test_metric1{foo="bar"} 0+100x100
	`)

	now := time.Now()

	for _, tc := range []struct {
		name   string
		method string
	}{
		{
			name:   "GET method",
			method: http.MethodGet,
		},
		{
			name:   "POST method",
			method: http.MethodPost,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &fakeEngine{}
			api := &API{
				Queryable:             s,
				QueryEngine:           engine,
				ExemplarQueryable:     s,
				alertmanagerRetriever: testAlertmanagerRetriever{}.toFactory(),
				flagsMap:              sampleFlagMap,
				now:                   func() time.Time { return now },
				config:                func() config.Config { return samplePrometheusCfg },
				ready:                 func(f http.HandlerFunc) http.HandlerFunc { return f },
				parser:                testParser,
			}

			query := url.Values{
				"query":   []string{"2"},
				"timeout": []string{"1s"},
			}
			ctx := context.Background()
			req, err := http.NewRequest(tc.method, fmt.Sprintf("http://example.com?%s", query.Encode()), http.NoBody)
			require.NoError(t, err)
			req.RemoteAddr = "127.0.0.1:20201"

			res := api.query(req.WithContext(ctx))
			assertAPIError(t, res.err, errorNone)

			require.Len(t, engine.query.execCalls, 1)
			deadline, ok := engine.query.execCalls[0].Deadline()
			require.True(t, ok)
			require.Equal(t, now.Add(time.Second), deadline)
		})
	}
}

// fakeEngine is a fake QueryEngine implementation.
type fakeEngine struct {
	query fakeQuery
}

func (e *fakeEngine) NewInstantQuery(context.Context, storage.Queryable, promql.QueryOpts, string, time.Time) (promql.Query, error) {
	return &e.query, nil
}

func (e *fakeEngine) NewRangeQuery(context.Context, storage.Queryable, promql.QueryOpts, string, time.Time, time.Time, time.Duration) (promql.Query, error) {
	return &e.query, nil
}

// fakeQuery is a fake Query implementation.
type fakeQuery struct {
	query     string
	execCalls []context.Context
	afterExec func()
	statement parser.Statement
	result    *promql.Result
}

func (q *fakeQuery) Exec(ctx context.Context) *promql.Result {
	q.execCalls = append(q.execCalls, ctx)
	if q.afterExec != nil {
		q.afterExec()
	}
	if q.result != nil {
		return q.result
	}
	return &promql.Result{
		Value: &parser.StringLiteral{
			Val: "test",
		},
	}
}

func (*fakeQuery) Close() {}

func (q *fakeQuery) Statement() parser.Statement {
	return q.statement
}

func (*fakeQuery) Stats() *stats.Statistics {
	return nil
}

func (*fakeQuery) Cancel() {}

func (q *fakeQuery) String() string {
	return q.query
}

// TestDeleteSeriesEndpointRemoved verifies that the deprecated DELETE /api/v1/series
// endpoint is no longer registered and does not return HTTP 500 "not implemented".
func TestDeleteSeriesEndpointRemoved(t *testing.T) {
	api := newTestAPI(t, testhelpers.APIConfig{})

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/series", http.NoBody)
	recorder := httptest.NewRecorder()
	api.Handler.ServeHTTP(recorder, req)

	// The endpoint previously returned HTTP 500 with "not implemented".
	// After removal, the router should no longer match DELETE on /series,
	// so we must not get the old 500 error.
	require.NotEqual(t, http.StatusInternalServerError, recorder.Code,
		"DELETE /api/v1/series should no longer return 500; the endpoint has been removed")
}

func TestGetRuleGroupNextToken(t *testing.T) {
	// The token is a SHA-256 hex digest, so it must be deterministic and 64
	// characters long.
	token := getRuleGroupNextToken("/path/to/file", "group")
	require.Len(t, token, hex.EncodedLen(sha256.Size))
	require.Equal(t, token, getRuleGroupNextToken("/path/to/file", "group"))

	// Distinct file and group inputs must produce distinct tokens.
	require.NotEqual(t, token, getRuleGroupNextToken("/path/to/file", "other"))
	require.NotEqual(t, token, getRuleGroupNextToken("/other/file", "group"))
}

// newQueryCostTestAPI builds an API wired to a small test storage with the
// query-cost feature enabled (or disabled when enabled is false). As in
// production, the flag enables the feature in both the API and the engine; the
// engine has no query-cost limits until a test sets them.
func newQueryCostTestAPI(t *testing.T, enabled, isAgent bool) *API {
	t.Helper()
	s := promqltest.LoadedStorage(t, `
		load 1m
			test_metric1{foo="bar"} 0+100x100
			test_metric1{foo="boo"} 1+0x100
			test_metric2{foo="boo"} 1+0x100
	`)
	t.Cleanup(func() { _ = s.Close() })

	now := time.Now()
	return &API{
		Queryable: s,
		QueryEngine: promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
			MaxSamples:               10000,
			Timeout:                  100 * time.Second,
			NoStepSubqueryIntervalFn: func(int64) int64 { return 60 * 1000 },
			EnableAtModifier:         true,
			EnableNegativeOffset:     true,
			EnablePerStepStats:       true,
			EnableQueryCost:          enabled,
		}),
		now:             func() time.Time { return now },
		config:          func() config.Config { return samplePrometheusCfg },
		ready:           func(f http.HandlerFunc) http.HandlerFunc { return f },
		parser:          testParser,
		statsRenderer:   DefaultStatsRenderer,
		enableQueryCost: enabled,
		isAgent:         isAgent,
	}
}

// queryCostConfig returns a configuration carrying the operator-set query-cost
// ceilings, for tests that exercise the per-query override rules.
func queryCostConfig(maxSeries, maxSamplesRead uint64, maxDuration time.Duration) config.Config {
	cfg := samplePrometheusCfg
	cfg.GlobalConfig.QueryMaxSeries = maxSeries
	cfg.GlobalConfig.QueryMaxSamplesRead = maxSamplesRead
	cfg.GlobalConfig.QueryMaxDuration = model.Duration(maxDuration)
	return cfg
}

// queryCostRequest builds a request carrying params either in the URL query
// (GET) or as a form-encoded body (POST), so a case can be run over both
// methods.
func queryCostRequest(t *testing.T, method string, params url.Values) *http.Request {
	t.Helper()
	if method == http.MethodGet {
		req, err := http.NewRequest(method, "http://example.com?"+params.Encode(), http.NoBody)
		require.NoError(t, err)
		return req
	}
	req, err := http.NewRequest(method, "http://example.com", strings.NewReader(params.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// withParams returns a copy of base with the given key/value pairs set, so a
// table can extend a shared parameter set without mutating it.
func withParams(base url.Values, kv ...string) url.Values {
	out := url.Values{}
	maps.Copy(out, base)
	for i := 0; i+1 < len(kv); i += 2 {
		out.Set(kv[i], kv[i+1])
	}
	return out
}

// jsonFields marshals v as JSON and returns the field names of the resulting
// object, so tests can assert on the exact wire shape of a payload.
func jsonFields(t *testing.T, v any) []string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &obj))
	fields := make([]string, 0, len(obj))
	for k := range obj {
		fields = append(fields, k)
	}
	return fields
}

// queryCostEndpoint is one of the endpoints that accept the query-cost
// parameters, together with the parameters it requires.
type queryCostEndpoint struct {
	name    string
	handler func(*http.Request) apiFuncResult
	params  url.Values
}

// queryCostEndpoints returns the instant and range query endpoints together
// with their cost-estimation counterparts. The proposal requires the cost
// endpoints to take the same parameters as the query endpoints, so every case
// built on this list runs against all four.
func queryCostEndpoints(api *API) []queryCostEndpoint {
	instant := url.Values{"query": {"test_metric1"}, "time": {"120"}}
	rangeParams := url.Values{"query": {"test_metric1"}, "start": {"0"}, "end": {"120"}, "step": {"60"}}
	return []queryCostEndpoint{
		{name: "query", handler: api.query, params: instant},
		{name: "query_range", handler: api.queryRange, params: rangeParams},
		{name: "query_cost", handler: api.queryCost, params: instant},
		{name: "query_range_cost", handler: api.queryRangeCost, params: rangeParams},
	}
}

// TestQueryCostEstimateEndpoint verifies that both cost endpoints return, over
// GET and POST, a payload that is exactly {"estimate": {"seriesTouched": N,
// "samplesRead": N}}: the estimate carries no third field.
func TestQueryCostEstimateEndpoint(t *testing.T) {
	api := newQueryCostTestAPI(t, true, false)

	for _, ep := range queryCostEndpoints(api) {
		if ep.name != "query_cost" && ep.name != "query_range_cost" {
			continue
		}
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(ep.name+" "+method, func(t *testing.T) {
				res := ep.handler(queryCostRequest(t, method, ep.params))
				require.Nil(t, res.err)

				data, ok := res.data.(*QueryCostData)
				require.True(t, ok, "expected *QueryCostData, got %T", res.data)
				require.GreaterOrEqual(t, data.Estimate.SeriesTouched, int64(1))
				require.GreaterOrEqual(t, data.Estimate.SamplesRead, int64(1))
				// The estimate never reports peak samples, so the field is omitted.
				require.Zero(t, data.Estimate.PeakSamples)

				require.Equal(t, []string{"estimate"}, jsonFields(t, data))
				require.ElementsMatch(t, []string{"seriesTouched", "samplesRead"}, jsonFields(t, data.Estimate))
			})
		}
	}
}

// TestQueryCostEndpointParameterParity verifies that the cost endpoints accept
// and validate parameters the same way the query endpoints do, so a request
// accepted by one endpoint is accepted by the other. That covers the parameters
// that only shape an executed query's response as well as the per-query cost
// overrides.
func TestQueryCostEndpointParameterParity(t *testing.T) {
	api := newQueryCostTestAPI(t, true, false)

	for _, tc := range []struct {
		name    string
		params  []string
		errType errorType
		warning bool
	}{
		{name: "valid limit", params: []string{"limit", "10"}},
		{name: "invalid limit", params: []string{"limit", "notanumber"}, errType: errorBadData},
		{name: "negative limit", params: []string{"limit", "-1"}, errType: errorBadData},
		{name: "valid stats", params: []string{"stats", "all"}},
		{name: "deprecated stats value warns", params: []string{"stats", "bogus"}, warning: true},
		{name: "valid cost", params: []string{"cost", "true"}},
		{name: "invalid cost", params: []string{"cost", "maybe"}, errType: errorBadData},
		{name: "invalid max_series", params: []string{"max_series", "notanumber"}, errType: errorBadData},
		{name: "invalid max_samples_read", params: []string{"max_samples_read", "-1"}, errType: errorBadData},
		{name: "invalid max_query_duration", params: []string{"max_query_duration", "notaduration"}, errType: errorBadData},
		// A malformed expression is a client error on /query, so it must be one
		// here too rather than looking like an execution failure.
		{name: "malformed query", params: []string{"query", "up{"}, errType: errorBadData},
		// A non-positive timeout could only produce an already-expired deadline.
		{name: "zero timeout", params: []string{"timeout", "0s"}, errType: errorBadData},
		{name: "negative timeout", params: []string{"timeout", "-1"}, errType: errorBadData},
		// Zero means no override, but a negative duration is never valid.
		{name: "negative max_query_duration", params: []string{"max_query_duration", "-1"}, errType: errorBadData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, ep := range queryCostEndpoints(api) {
				t.Run(ep.name, func(t *testing.T) {
					res := ep.handler(queryCostRequest(t, http.MethodGet, withParams(ep.params, tc.params...)))
					assertAPIError(t, res.err, tc.errType)
					if tc.warning {
						require.NotEmpty(t, res.warnings.AsErrors())
					}
				})
			}
		})
	}
}

// TestQueryRangeCostEndpointValidation verifies that the queryRangeCost handler
// validates step and the start/end ordering like queryRange.
func TestQueryRangeCostEndpointValidation(t *testing.T) {
	api := newQueryCostTestAPI(t, true, false)

	for _, tc := range []struct {
		name    string
		query   url.Values
		errType errorType
	}{
		{
			name:    "zero step",
			query:   url.Values{"query": {"test_metric1"}, "start": {"0"}, "end": {"120"}, "step": {"0"}},
			errType: errorBadData,
		},
		{
			name:    "negative step",
			query:   url.Values{"query": {"test_metric1"}, "start": {"0"}, "end": {"120"}, "step": {"-1"}},
			errType: errorBadData,
		},
		{
			name:    "end before start",
			query:   url.Values{"query": {"test_metric1"}, "start": {"120"}, "end": {"0"}, "step": {"60"}},
			errType: errorBadData,
		},
		{
			name:    "matrix expression",
			query:   url.Values{"query": {"test_metric1[5m]"}, "start": {"0"}, "end": {"120"}, "step": {"60"}},
			errType: errorBadData,
		},
		{
			name:    "string expression",
			query:   url.Values{"query": {`"hello"`}, "start": {"0"}, "end": {"120"}, "step": {"60"}},
			errType: errorBadData,
		},
		{
			name:  "valid range",
			query: url.Values{"query": {"test_metric1"}, "start": {"0"}, "end": {"120"}, "step": {"60"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://example.com?"+tc.query.Encode(), http.NoBody)
			require.NoError(t, err)

			res := api.queryRangeCost(req)
			assertAPIError(t, res.err, tc.errType)
			if tc.errType == errorNone {
				_, ok := res.data.(*QueryCostData)
				require.True(t, ok, "expected *QueryCostData, got %T", res.data)
			}
		})
	}
}

// TestQueryCostComparisonGating verifies that the cost comparison object is
// present on a query response only when the cost parameter is true, the feature
// is enabled and estimation succeeds. A failing estimate must never turn a
// successful query into an API error: the result is returned without a
// comparison, and the estimation error becomes a warning.
func TestQueryCostComparisonGating(t *testing.T) {
	for _, tc := range []struct {
		name         string
		enabled      bool
		cost         string
		failEstimate bool
		errType      errorType
		wantCost     bool
	}{
		{name: "present when cost=1 and feature enabled", enabled: true, cost: "1", wantCost: true},
		{name: "absent without cost param", enabled: true},
		{name: "absent when feature disabled even with cost=1", cost: "1"},
		{name: "absent when cost=false", enabled: true, cost: "false"},
		{name: "rejected when cost is not a boolean", enabled: true, cost: "maybe", errType: errorBadData},
		{name: "absent with a warning when estimation fails", enabled: true, cost: "1", failEstimate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newQueryCostTestAPI(t, tc.enabled, false)
			if tc.failEstimate {
				api.Queryable = failEstimateQueryable{SampleAndChunkQueryable: api.Queryable}
			}
			for _, ep := range queryCostEndpoints(api) {
				if ep.name != "query" && ep.name != "query_range" {
					continue
				}
				t.Run(ep.name, func(t *testing.T) {
					params := ep.params
					if tc.cost != "" {
						params = withParams(params, "cost", tc.cost)
					}
					res := ep.handler(queryCostRequest(t, http.MethodGet, params))
					if res.finalizer != nil {
						defer res.finalizer()
					}
					assertAPIError(t, res.err, tc.errType)
					if tc.errType != errorNone {
						return
					}

					data, ok := res.data.(*QueryData)
					require.True(t, ok, "expected *QueryData, got %T", res.data)
					require.NotNil(t, data.Result)
					if tc.wantCost {
						require.NotNil(t, data.Cost)
						require.GreaterOrEqual(t, data.Cost.Estimated.SeriesTouched, int64(1))
						require.GreaterOrEqual(t, data.Cost.Actual.SeriesTouched, int64(1))
					} else {
						require.Nil(t, data.Cost)
					}
					if tc.failEstimate {
						require.NotEmpty(t, res.warnings.AsErrors())
					}
				})
			}
		})
	}
}

// TestQueryCostRoutesUnavailableInAgentMode verifies that the cost endpoints are
// registered when the feature is enabled but respond with an error in agent
// mode, and that they are not registered at all when the feature is disabled.
func TestQueryCostRoutesUnavailableInAgentMode(t *testing.T) {
	t.Run("agent mode returns error", func(t *testing.T) {
		api := newQueryCostTestAPI(t, true, true)
		r := route.New()
		api.Register(r)
		s := httptest.NewServer(r)
		defer s.Close()

		for _, path := range []string{
			"/query_cost?query=test_metric1&time=120",
			"/query_range_cost?query=test_metric1&start=0&end=120&step=60",
		} {
			resp, err := http.Get(s.URL + path)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			require.NoError(t, err)
			require.Contains(t, string(body), "unavailable with Prometheus Agent")
		}
	})

	t.Run("routes not registered when feature disabled", func(t *testing.T) {
		api := newQueryCostTestAPI(t, false, false)
		r := route.New()
		api.Register(r)
		s := httptest.NewServer(r)
		defer s.Close()

		resp, err := http.Get(s.URL + "/query_cost?query=test_metric1&time=120")
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
	})
}

// TestQueryCostLimitExceeded verifies that a query which trips a cost limit
// surfaces as an errorCostLimit API error mapping to HTTP 422 Unprocessable
// Entity, for both the series and the scanned-samples limit, on the instant and
// the range query handlers.
func TestQueryCostLimitExceeded(t *testing.T) {
	newAPI := func(t *testing.T, maxSeries, maxSamplesRead uint64) *API {
		t.Helper()
		api := newQueryCostTestAPI(t, true, false)
		api.QueryEngine.(*promql.Engine).SetQueryLimits(maxSeries, maxSamplesRead, 0)
		return api
	}

	// The loaded dataset has two series matching test_metric1, each with many
	// samples, so a max_series of 1 trips ErrTooManySeries and a
	// max_samples_read of 1 trips ErrTooManySamplesRead.
	for _, tc := range []struct {
		name           string
		maxSeries      uint64
		maxSamplesRead uint64
	}{
		{name: "max_series", maxSeries: 1},
		{name: "max_samples_read", maxSamplesRead: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("instant query", func(t *testing.T) {
				api := newAPI(t, tc.maxSeries, tc.maxSamplesRead)
				req, err := http.NewRequest(http.MethodGet, "http://example.com?query=test_metric1&time=120", http.NoBody)
				require.NoError(t, err)

				res := api.query(req)
				require.NotNil(t, res.err)
				require.Equal(t, errorCostLimit, res.err.typ)
				require.Equal(t, http.StatusUnprocessableEntity, getDefaultErrorCode(res.err.typ))
			})

			t.Run("range query", func(t *testing.T) {
				api := newAPI(t, tc.maxSeries, tc.maxSamplesRead)
				req, err := http.NewRequest(http.MethodGet, "http://example.com?query=test_metric1&start=0&end=120&step=60", http.NoBody)
				require.NoError(t, err)

				res := api.queryRange(req)
				require.NotNil(t, res.err)
				require.Equal(t, errorCostLimit, res.err.typ)
				require.Equal(t, http.StatusUnprocessableEntity, getDefaultErrorCode(res.err.typ))
			})
		})
	}
}

// failEstimateQueryable fails chunk probes used by cost estimation while leaving
// the plain querier used by normal query execution untouched.
type failEstimateQueryable struct {
	storage.SampleAndChunkQueryable
}

// CostSamplingQueryable enables the injected estimation probe.
func (q failEstimateQueryable) CostSamplingQueryable() (storage.SampleAndChunkQueryable, bool) {
	return q, true
}

func (q failEstimateQueryable) ChunkQuerier(mint, maxt int64) (storage.ChunkQuerier, error) {
	inner, err := q.SampleAndChunkQueryable.ChunkQuerier(mint, maxt)
	if err != nil {
		return nil, err
	}
	return failEstimateChunkQuerier{ChunkQuerier: inner}, nil
}

// failEstimateChunkQuerier delegates every method to the wrapped chunk querier
// except Select, which it always fails to simulate an estimation-probe failure.
type failEstimateChunkQuerier struct {
	storage.ChunkQuerier
}

func (failEstimateChunkQuerier) Select(context.Context, bool, *storage.SelectHints, ...*labels.Matcher) storage.ChunkSeriesSet {
	return storage.ErrChunkSeriesSet(errors.New("injected estimation failure"))
}

// TestQueryCostComparisonShape verifies the wire shape of the estimated-vs-actual
// comparison returned on data.cost: estimated carries the two estimate fields and
// actual additionally carries the peak samples, which only exist for the measured
// cost.
func TestQueryCostComparisonShape(t *testing.T) {
	api := newQueryCostTestAPI(t, true, false)

	for _, ep := range queryCostEndpoints(api) {
		if ep.name != "query" && ep.name != "query_range" {
			continue
		}
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(ep.name+" "+method, func(t *testing.T) {
				res := ep.handler(queryCostRequest(t, method, withParams(ep.params, "cost", "true")))
				require.Nil(t, res.err)

				data, ok := res.data.(*QueryData)
				require.True(t, ok, "expected *QueryData, got %T", res.data)
				require.NotNil(t, data.Cost)
				require.ElementsMatch(t, []string{"estimated", "actual"}, jsonFields(t, data.Cost))
				require.ElementsMatch(t, []string{"seriesTouched", "samplesRead"}, jsonFields(t, data.Cost.Estimated))
				require.ElementsMatch(t, []string{"seriesTouched", "samplesRead", "peakSamples"}, jsonFields(t, data.Cost.Actual))
				require.Positive(t, data.Cost.Actual.PeakSamples)

				// Basic stats expose actual input costs without another estimation.
				statsResult := ep.handler(queryCostRequest(t, method, withParams(ep.params, "stats", "true")))
				require.Nil(t, statsResult.err)
				statsData := statsResult.data.(*QueryData)
				require.Nil(t, statsData.Cost)
				samples := statsData.Stats.Builtin().Samples
				require.Equal(t, data.Cost.Actual.SeriesTouched, samples.SeriesTouched)
				require.Equal(t, data.Cost.Actual.SamplesRead, samples.SamplesRead)
				require.Positive(t, samples.SeriesTouched)
				require.Contains(t, jsonFields(t, samples), "seriesTouched")
			})
		}
	}
}

// TestQueryCostOverrideAboveCeilingRejected verifies that a per-query override
// asking for more than the operator-set ceiling is rejected with a bad_data
// error naming the limit, rather than being silently clamped down, on every
// endpoint that accepts the override.
func TestQueryCostOverrideAboveCeilingRejected(t *testing.T) {
	const (
		seriesCeiling  = 10
		samplesCeiling = 100
	)
	durationCeiling := 30 * time.Second

	newAPI := func(t *testing.T) *API {
		t.Helper()
		api := newQueryCostTestAPI(t, true, false)
		cfg := queryCostConfig(seriesCeiling, samplesCeiling, durationCeiling)
		api.config = func() config.Config { return cfg }
		return api
	}

	for _, tc := range []struct {
		limit, above, atCeiling string
	}{
		{limit: "max_series", above: "11", atCeiling: "10"},
		{limit: "max_samples_read", above: "101", atCeiling: "100"},
		{limit: "max_query_duration", above: "31s", atCeiling: "30s"},
	} {
		t.Run(tc.limit, func(t *testing.T) {
			api := newAPI(t)
			for _, ep := range queryCostEndpoints(api) {
				t.Run(ep.name, func(t *testing.T) {
					res := ep.handler(queryCostRequest(t, http.MethodGet, withParams(ep.params, tc.limit, tc.above)))
					require.NotNil(t, res.err)
					require.Equal(t, errorBadData, res.err.typ)
					require.Equal(t, http.StatusBadRequest, getDefaultErrorCode(res.err.typ))
					require.Contains(t, res.err.err.Error(), tc.limit)

					// A request equal to the ceiling is accepted: only asking for
					// more than the ceiling is an error.
					res = ep.handler(queryCostRequest(t, http.MethodGet, withParams(ep.params, tc.limit, tc.atCeiling)))
					require.Nil(t, res.err)
				})
			}
		})
	}

	t.Run("below the ceiling the override applies", func(t *testing.T) {
		api := newAPI(t)
		req := queryCostRequest(t, http.MethodGet, url.Values{
			"max_series":         {"5"},
			"max_samples_read":   {"50"},
			"max_query_duration": {"10s"},
		})
		opts, err := api.extractQueryOpts(req)
		require.NoError(t, err)
		costOpts, ok := opts.(promql.QueryCostOpts)
		require.True(t, ok, "the returned opts must carry the per-query cost overrides")
		require.Equal(t, uint64(5), costOpts.MaxSeries())
		require.Equal(t, uint64(50), costOpts.MaxSamplesRead())
		require.Equal(t, 10*time.Second, costOpts.MaxQueryDuration())
	})

	t.Run("below the ceiling the override is enforced", func(t *testing.T) {
		// The loaded dataset has two series matching test_metric1, so a per-query
		// max_series of 1 must reject the query even though the operator ceiling
		// of 10 would allow it.
		api := newAPI(t)
		api.QueryEngine.(*promql.Engine).SetQueryLimits(seriesCeiling, samplesCeiling, 0)

		for _, ep := range queryCostEndpoints(api) {
			if ep.name != "query" && ep.name != "query_range" {
				continue
			}
			t.Run(ep.name, func(t *testing.T) {
				res := ep.handler(queryCostRequest(t, http.MethodGet, withParams(ep.params, "max_series", "1")))
				require.NotNil(t, res.err)
				require.Equal(t, errorCostLimit, res.err.typ)
			})
		}
	})
}

// TestQueryCostDisabledIgnoresCeilings verifies that with the query-cost feature
// disabled the endpoints behave as they did before the feature existed: the
// configured ceilings are not enforced and the per-query overrides are ignored,
// without even being parsed.
func TestQueryCostDisabledIgnoresCeilings(t *testing.T) {
	api := newQueryCostTestAPI(t, false, false)
	cfg := queryCostConfig(10, 100, 30*time.Second)
	api.config = func() config.Config { return cfg }

	t.Run("overrides are ignored", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			params url.Values
		}{
			{
				name: "above the ceiling",
				params: url.Values{
					"max_series":         {"1000000"},
					"max_samples_read":   {"1000000"},
					"max_query_duration": {"1h"},
				},
			},
			{
				name: "malformed",
				params: url.Values{
					"max_series":         {"notanumber"},
					"max_samples_read":   {"notanumber"},
					"max_query_duration": {"notaduration"},
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				opts, err := api.extractQueryOpts(queryCostRequest(t, http.MethodGet, tc.params))
				require.NoError(t, err)
				costOpts, ok := opts.(promql.QueryCostOpts)
				require.True(t, ok, "the returned opts must carry the per-query cost overrides")
				require.Zero(t, costOpts.MaxSeries())
				require.Zero(t, costOpts.MaxSamplesRead())
				require.Zero(t, costOpts.MaxQueryDuration())
			})
		}
	})
}

// TestQueryCostConstructionErrorMapped verifies how errors raised by the engine
// while building the query are reported. None of them is an invalid "query"
// parameter: an ErrLimitAboveCeiling is a bad_data error carrying the engine's
// message, and running out of time or being canceled while waiting for a query
// slot is a timeout or a cancellation.
func TestQueryCostConstructionErrorMapped(t *testing.T) {
	t.Run("limit above the ceiling is bad data", func(t *testing.T) {
		// The engine is the authority for executed queries, so this path is
		// exercised with ceilings set on the engine only.
		api := newQueryCostTestAPI(t, true, false)
		api.QueryEngine.(*promql.Engine).SetQueryLimits(10, 0, 0)

		for _, ep := range queryCostEndpoints(api) {
			if ep.name != "query" && ep.name != "query_range" {
				continue
			}
			t.Run(ep.name, func(t *testing.T) {
				res := ep.handler(queryCostRequest(t, http.MethodGet, withParams(ep.params, "max_series", "11")))
				require.NotNil(t, res.err)
				require.Equal(t, errorBadData, res.err.typ)
				require.Contains(t, res.err.err.Error(), "max_series")
				require.NotContains(t, res.err.err.Error(), `invalid parameter "query"`)
			})
		}
	})

	t.Run("waiting for a query slot", func(t *testing.T) {
		tracker, err := promql.NewActiveQueryTracker(t.TempDir(), 1, promslog.NewNopLogger())
		require.NoError(t, err)
		api := newQueryCostTestAPI(t, true, false)
		eng := promqltest.NewTestEngineWithOpts(t, promql.EngineOpts{
			MaxSamples:               10000,
			Timeout:                  100 * time.Millisecond,
			NoStepSubqueryIntervalFn: func(int64) int64 { return 60 * 1000 },
			ActiveQueryTracker:       tracker,
			EnableQueryCost:          true,
		})
		api.QueryEngine = eng

		// Hold the only slot, so building the query waits until its deadline
		// passes or its request is canceled. The slot is released before the
		// engine cleanup closes the tracker.
		release, err := eng.AcquireQuerySlot(t.Context(), "held")
		require.NoError(t, err)
		defer release()

		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		for _, tc := range []struct {
			name string
			ctx  context.Context
			want errorType
		}{
			{name: "deadline exceeded", ctx: t.Context(), want: errorTimeout},
			{name: "request canceled", ctx: canceled, want: errorCanceled},
		} {
			t.Run(tc.name, func(t *testing.T) {
				for _, ep := range queryCostEndpoints(api) {
					if ep.name != "query" && ep.name != "query_range" {
						continue
					}
					t.Run(ep.name, func(t *testing.T) {
						req := queryCostRequest(t, http.MethodGet, ep.params).WithContext(tc.ctx)
						res := ep.handler(req)
						require.NotNil(t, res.err)
						require.Equal(t, tc.want, res.err.typ)
						require.NotContains(t, res.err.err.Error(), `invalid parameter "query"`)
					})
				}
			})
		}
	})
}

// estimationSlotEngine tracks the slot reserved for estimation, independently
// of the underlying engine's normal execution slot, and whether a query had
// already executed when that slot was requested.
type estimationSlotEngine struct {
	promql.QueryEngine
	active            bool
	acquired          int
	released          int
	wait              bool
	executed          bool
	acquiredAfterExec bool
	// builtAt is no earlier than the start of the built query's duration limit.
	built               bool
	builtAt             time.Time
	acquiredBeforeBuild bool
}

func (e *estimationSlotEngine) NewInstantQuery(ctx context.Context, q storage.Queryable, opts promql.QueryOpts, qs string, ts time.Time) (promql.Query, error) {
	qry, err := e.QueryEngine.NewInstantQuery(ctx, q, opts, qs, ts)
	if err != nil {
		return nil, err
	}
	e.built, e.builtAt = true, time.Now()
	return execTrackingQuery{Query: qry, engine: e}, nil
}

func (e *estimationSlotEngine) NewRangeQuery(ctx context.Context, q storage.Queryable, opts promql.QueryOpts, qs string, start, end time.Time, interval time.Duration) (promql.Query, error) {
	qry, err := e.QueryEngine.NewRangeQuery(ctx, q, opts, qs, start, end, interval)
	if err != nil {
		return nil, err
	}
	e.built, e.builtAt = true, time.Now()
	return execTrackingQuery{Query: qry, engine: e}, nil
}

func (e *estimationSlotEngine) AcquireQuerySlot(ctx context.Context, _ string) (func(), error) {
	e.acquired++
	e.acquiredAfterExec = e.acquiredAfterExec || e.executed
	e.acquiredBeforeBuild = e.acquiredBeforeBuild || !e.built
	release := func() {
		e.active = false
		e.released++
	}
	if e.wait {
		<-ctx.Done()
		return release, ctx.Err()
	}
	e.active = true
	return release, nil
}

// execTrackingQuery records on its engine that the query has executed.
type execTrackingQuery struct {
	promql.Query
	engine *estimationSlotEngine
}

func (q execTrackingQuery) Exec(ctx context.Context) *promql.Result {
	q.engine.executed = true
	return q.Query.Exec(ctx)
}

type estimationBoundsQueryable struct {
	storage.SampleAndChunkQueryable
	t        *testing.T
	engine   *estimationSlotEngine
	duration time.Duration
	observed bool
}

// CostSamplingQueryable enables the deadline and concurrency probe.
func (q *estimationBoundsQueryable) CostSamplingQueryable() (storage.SampleAndChunkQueryable, bool) {
	return q, true
}

func (q *estimationBoundsQueryable) ChunkQuerier(mint, maxt int64) (storage.ChunkQuerier, error) {
	inner, err := q.SampleAndChunkQueryable.ChunkQuerier(mint, maxt)
	return estimationBoundsQuerier{ChunkQuerier: inner, owner: q}, err
}

type estimationBoundsQuerier struct {
	storage.ChunkQuerier
	owner *estimationBoundsQueryable
}

func (q estimationBoundsQuerier) Select(ctx context.Context, sorted bool, hints *storage.SelectHints, matchers ...*labels.Matcher) storage.ChunkSeriesSet {
	q.owner.observed = true
	require.True(q.owner.t, q.owner.engine.active, "estimation must hold a concurrency slot")
	deadline, ok := ctx.Deadline()
	require.True(q.owner.t, ok, "estimation must have a deadline")
	// The deadline was set before this call, so at most the expected duration
	// remains; a remainder far below it means a shorter limit was applied.
	remaining := time.Until(deadline)
	require.LessOrEqual(q.owner.t, remaining, q.owner.duration, "estimation must honor the shortest duration limit")
	require.Greater(q.owner.t, remaining, q.owner.duration/2, "estimation must not apply a shorter duration limit")
	if e := q.owner.engine; e.built {
		require.False(q.owner.t, deadline.After(e.builtAt.Add(q.owner.duration)), "estimation must not outlast the query's duration limit")
	}
	return q.ChunkQuerier.Select(ctx, sorted, hints, matchers...)
}

func TestQueryCostEstimationBounds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ceiling  time.Duration
		params   []string
		duration time.Duration
	}{
		{name: "flag fallback", duration: time.Minute},
		{name: "configured ceiling", ceiling: 30 * time.Second, duration: 30 * time.Second},
		{name: "query duration", ceiling: 30 * time.Second, params: []string{"max_query_duration", "1s"}, duration: time.Second},
		{name: "request timeout", ceiling: 30 * time.Second, params: []string{"timeout", "1s"}, duration: time.Second},
		{name: "request timeout above the configured ceiling", ceiling: 30 * time.Second, params: []string{"timeout", "1m"}, duration: 30 * time.Second},
		{name: "request timeout above the flag", params: []string{"timeout", "5m"}, duration: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newQueryCostTestAPI(t, true, false)
			api.config = func() config.Config { return queryCostConfig(0, 0, tc.ceiling) }
			api.queryTimeoutFlag = time.Minute
			e := &estimationSlotEngine{QueryEngine: api.QueryEngine}
			api.QueryEngine = e
			q := &estimationBoundsQueryable{SampleAndChunkQueryable: api.Queryable, t: t, engine: e, duration: tc.duration}
			api.Queryable = q
			for _, ep := range queryCostEndpoints(api) {
				t.Run(ep.name, func(t *testing.T) {
					q.t = t
					q.observed = false
					e.executed = false
					e.acquiredAfterExec = false
					e.built = false
					e.acquiredBeforeBuild = false
					params := withParams(ep.params, "cost", "true")
					params = withParams(params, tc.params...)
					res := ep.handler(queryCostRequest(t, http.MethodGet, params))
					if res.finalizer != nil {
						defer res.finalizer()
					}
					require.Nil(t, res.err)
					require.True(t, q.observed)
					require.False(t, e.active)
					require.Equal(t, e.acquired, e.released)
					// Estimating before execution means no finished result is
					// held while the estimation waits for a slot.
					require.False(t, e.acquiredAfterExec, "estimation must run before the query executes")
					if ep.name == "query" || ep.name == "query_range" {
						// Building the query first starts its duration limit,
						// which the estimation then counts against.
						require.False(t, e.acquiredBeforeBuild, "the query must be built before it is estimated")
					}
				})
			}
		})
	}

	t.Run("malformed query is rejected before estimating", func(t *testing.T) {
		api := newQueryCostTestAPI(t, true, false)
		e := &estimationSlotEngine{QueryEngine: api.QueryEngine}
		api.QueryEngine = e
		for _, ep := range queryCostEndpoints(api) {
			if ep.name != "query" && ep.name != "query_range" {
				continue
			}
			t.Run(ep.name, func(t *testing.T) {
				e.acquired = 0
				params := withParams(ep.params, "cost", "true", "query", "sum(")
				res := ep.handler(queryCostRequest(t, http.MethodGet, params))
				assertAPIError(t, res.err, errorBadData)
				require.Zero(t, e.acquired, "a malformed query must not wait for an estimation slot")
			})
		}
	})
}

// TestQueryCostEstimationQueueTimeout verifies what happens when the estimation
// never gets a query slot. The cost endpoints fail. For a cost comparison, an
// estimation that runs out of time only drops the comparison: the engine here
// enforces no duration limit of its own, so the query still runs. Once the
// request times out or is canceled, the query fails too.
func TestQueryCostEstimationQueueTimeout(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name    string
		ceiling time.Duration
		params  []string
		ctx     context.Context
		// queryErr is the error of the query endpoints, where errorNone means a
		// successful result with a warning and no cost comparison.
		queryErr errorType
		costErr  errorType
	}{
		{name: "duration limit", ceiling: 10 * time.Millisecond, ctx: t.Context(), costErr: errorTimeout},
		{name: "request timeout", params: []string{"timeout", "50ms"}, ctx: t.Context(), queryErr: errorTimeout, costErr: errorTimeout},
		{name: "request canceled", ctx: canceled, queryErr: errorCanceled, costErr: errorCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newQueryCostTestAPI(t, true, false)
			api.config = func() config.Config { return queryCostConfig(0, 0, tc.ceiling) }
			e := &estimationSlotEngine{QueryEngine: api.QueryEngine, wait: true}
			api.QueryEngine = e
			for _, ep := range queryCostEndpoints(api) {
				t.Run(ep.name, func(t *testing.T) {
					params := withParams(ep.params, "cost", "true")
					params = withParams(params, tc.params...)
					res := ep.handler(queryCostRequest(t, http.MethodGet, params).WithContext(tc.ctx))
					if res.finalizer != nil {
						defer res.finalizer()
					}
					want := tc.costErr
					if ep.name == "query" || ep.name == "query_range" {
						want = tc.queryErr
					}
					assertAPIError(t, res.err, want)
					if want == errorNone {
						require.Nil(t, res.data.(*QueryData).Cost)
						require.NotEmpty(t, res.warnings)
					}
					require.Equal(t, e.acquired, e.released)
				})
			}
		})
	}
}
