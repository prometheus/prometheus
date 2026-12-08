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
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
)

func testScrapeConfig() *config.ScrapeConfig {
	return &config.ScrapeConfig{
		JobName:                    "test",
		Scheme:                     "http",
		MetricsPath:                "/metrics",
		ScrapeInterval:             model.Duration(15 * time.Second),
		ScrapeTimeout:              model.Duration(10 * time.Second),
		HonorLabels:                false,
		MetricNameValidationScheme: model.UTF8Validation,
		MetricNameEscapingScheme:   model.AllowUTF8,
	}
}

func newScrapeTestServer(t *testing.T, payload string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, payload)
	}))
}

func TestCheckScrapeJobNotFound(t *testing.T) {
	t.Parallel()

	cfgFile := filepath.Join(t.TempDir(), "prometheus.yml")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`scrape_configs:
  - job_name: other
    static_configs:
      - targets: ["localhost:9090"]
`), 0o600))

	require.Equal(t, failureExitCode, CheckScrape(cfgFile, "missing", "localhost:9100", 0, "table", false))
}

func TestCheckScrapeTargetKeepsAndDrops(t *testing.T) {
	t.Parallel()

	ts := newScrapeTestServer(t, `# HELP go_info Info.
# TYPE go_info gauge
go_info{version="1"} 1
drop_a{id="a"} 2
drop_b{id="b"} 3
`)
	defer ts.Close()

	sc := testScrapeConfig()
	sc.MetricRelabelConfigs = []*relabel.Config{
		{
			SourceLabels: model.LabelNames{"__name__"},
			Separator:    ";",
			Regex:        relabel.MustNewRegexp("drop_a"),
			Action:       relabel.Drop,
		},
		{
			SourceLabels: model.LabelNames{"__name__"},
			Separator:    ";",
			Regex:        relabel.MustNewRegexp("drop_b"),
			Action:       relabel.Drop,
		},
	}

	report, err := checkScrapeTarget(context.Background(), sc, ts.URL, 5*time.Second, false)
	require.NoError(t, err)
	require.False(t, report.TargetDropped)
	require.Equal(t, 3, report.SamplesParsed)
	require.Equal(t, 1, report.SamplesKept)
	require.Equal(t, 2, report.SamplesDropped)
	require.Empty(t, report.LimitViolations)
	require.Len(t, report.DropReasons, 2)
	require.Equal(t, 0, report.DropReasons[0].RuleIndex)
	require.Equal(t, 1, report.DropReasons[0].Count)
	require.Equal(t, 1, report.DropReasons[1].RuleIndex)
	require.Equal(t, 1, report.DropReasons[1].Count)
}

func TestCheckScrapeTargetShowsSeries(t *testing.T) {
	t.Parallel()

	ts := newScrapeTestServer(t, "metric{a=\"1\"} 1\nmetric{a=\"2\"} 2\n")
	defer ts.Close()

	report, err := checkScrapeTarget(context.Background(), testScrapeConfig(), ts.URL, 5*time.Second, true)
	require.NoError(t, err)
	require.Equal(t, 2, report.SamplesKept)
	require.Len(t, report.Series, 2)
	require.Contains(t, report.Series[0], `metric{a="1"`)
}

func TestCheckScrapeTargetLabelLimit(t *testing.T) {
	t.Parallel()

	ts := newScrapeTestServer(t, "metric{a=\"1\",b=\"2\"} 1\n")
	defer ts.Close()

	sc := testScrapeConfig()
	sc.LabelLimit = 1

	report, err := checkScrapeTarget(context.Background(), sc, ts.URL, 5*time.Second, false)
	require.NoError(t, err)
	require.Equal(t, 0, report.SamplesKept)
	require.Len(t, report.LimitViolations, 1)
	require.Contains(t, report.LimitViolations[0], "label_limit exceeded")
}

func TestCheckScrapeTargetSampleLimit(t *testing.T) {
	t.Parallel()

	ts := newScrapeTestServer(t, "metric{a=\"1\"} 1\nmetric{a=\"2\"} 2\nmetric{a=\"3\"} 3\n")
	defer ts.Close()

	sc := testScrapeConfig()
	sc.SampleLimit = 2

	report, err := checkScrapeTarget(context.Background(), sc, ts.URL, 5*time.Second, false)
	require.NoError(t, err)
	require.Equal(t, 3, report.SamplesKept)
	require.Len(t, report.LimitViolations, 1)
	require.Equal(t, "sample_limit exceeded (3 > 2)", report.LimitViolations[0])
}

func TestCheckScrapeTargetDropped(t *testing.T) {
	t.Parallel()

	ts := newScrapeTestServer(t, "metric 1\n")
	defer ts.Close()

	sc := testScrapeConfig()
	sc.RelabelConfigs = []*relabel.Config{
		{
			Separator: ";",
			Regex:     relabel.MustNewRegexp(".*"),
			Action:    relabel.Drop,
		},
	}

	report, err := checkScrapeTarget(context.Background(), sc, ts.URL, 5*time.Second, false)
	require.NoError(t, err)
	require.True(t, report.TargetDropped)
	require.Zero(t, report.SamplesParsed)
}

func TestScrapeTargetLabels(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		target  string
		want    model.LabelSet
		wantErr bool
	}{
		{
			name:   "address",
			target: "localhost:9100",
			want:   model.LabelSet{model.AddressLabel: "localhost:9100"},
		},
		{
			name:   "url",
			target: "https://localhost:9100/custom/metrics",
			want: model.LabelSet{
				model.AddressLabel:     "localhost:9100",
				model.SchemeLabel:      "https",
				model.MetricsPathLabel: "/custom/metrics",
			},
		},
		{
			name:    "empty",
			target:  "",
			wantErr: true,
		},
		{
			name:    "url without host",
			target:  "http:///metrics",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := scrapeTargetLabels(tc.target)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestReadScrapeBodyLimit(t *testing.T) {
	t.Parallel()

	report := &scrapeCheckReport{}
	body, truncated, err := readScrapeBody(strings.NewReader("0123456789abcdef"), 10, report)
	require.NoError(t, err)
	require.True(t, truncated)
	require.Len(t, body, 10)
	require.Equal(t, 10, report.BodySizeBytes)
	require.Len(t, report.LimitViolations, 1)
	require.Contains(t, report.LimitViolations[0], "body_size_limit exceeded")
}

func TestCheckScrapeTargetBodySizeLimit(t *testing.T) {
	t.Parallel()

	ts := newScrapeTestServer(t, strings.Repeat("metric{a=\"1\"} 1\n", 50))
	defer ts.Close()

	sc := testScrapeConfig()
	sc.BodySizeLimit = 16

	report, err := checkScrapeTarget(context.Background(), sc, ts.URL, 5*time.Second, false)
	require.NoError(t, err)
	require.Equal(t, 16, report.BodySizeBytes)
	require.Zero(t, report.SamplesParsed)
	require.Zero(t, report.SamplesKept)
	require.Len(t, report.LimitViolations, 1)
	require.Contains(t, report.LimitViolations[0], "body_size_limit exceeded")
}

func TestFormatSeries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		lset labels.Labels
		want string
	}{
		{
			name: "legacy metric name",
			lset: labels.FromStrings(model.MetricNameLabel, "metric", "a", "1"),
			want: `metric{a="1"}`,
		},
		{
			name: "no labels",
			lset: labels.FromStrings(model.MetricNameLabel, "metric"),
			want: "metric",
		},
		{
			name: "utf8 metric name",
			lset: labels.FromStrings(model.MetricNameLabel, "my.metric", "a", "1"),
			want: `{__name__="my.metric", a="1"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, formatSeries(tc.lset))
		})
	}
}

func TestPrintScrapeReport(t *testing.T) {
	t.Parallel()

	report := &scrapeCheckReport{
		Target:          "example:9100",
		Job:             "demo",
		URL:             "http://example:9100/metrics",
		BodySizeBytes:   42,
		DurationSeconds: 0.001,
		SamplesParsed:   3,
		SamplesKept:     2,
		SamplesDropped:  1,
		DropReasons: []scrapeDropReason{
			{RuleIndex: 0, Rule: "drop __name__ =~ foo.*", Count: 1},
		},
		LimitViolations: []string{"sample_limit exceeded (2 > 1)"},
		Series:          []string{`up{job="demo"}`},
	}

	var buf bytes.Buffer
	printScrapeReport(&buf, report)
	out := buf.String()

	require.Contains(t, out, "Samples parsed")
	require.Contains(t, out, "rule 0: drop __name__ =~ foo.* (1 series)")
	require.Contains(t, out, "FAIL  sample_limit exceeded (2 > 1)")
	require.Contains(t, out, `up{job="demo"}`)
}

func TestDescribeRelabelRule(t *testing.T) {
	t.Parallel()

	rule := &relabel.Config{
		SourceLabels: model.LabelNames{"__name__", "job"},
		Separator:    ";",
		Regex:        relabel.MustNewRegexp("foo.*"),
		Action:       relabel.Drop,
	}
	require.Equal(t, "drop __name__;job =~ foo.*", describeRelabelRule(rule))
}
