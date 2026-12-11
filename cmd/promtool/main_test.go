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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/rulefmt"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/tsdb"
)

func init() {
	// This can be removed when the legacy global mode is fully deprecated.
	//nolint:staticcheck
	model.NameValidationScheme = model.UTF8Validation
}

var promtoolPath = os.Args[0]

func TestMain(m *testing.M) {
	for i, arg := range os.Args {
		if arg == "-test.main" {
			os.Args = append(os.Args[:i], os.Args[i+1:]...)
			main()
			return
		}
	}

	exitCode := m.Run()
	os.Exit(exitCode)
}

func TestQueryRange(t *testing.T) {
	t.Parallel()
	s, getRequest := mockServer(200, `{"status": "success", "data": {"resultType": "matrix", "result": []}}`)
	defer s.Close()

	urlObject, err := url.Parse(s.URL)
	require.NoError(t, err)

	p := &promqlPrinter{}
	exitCode := QueryRange(urlObject, http.DefaultTransport, map[string]string{}, "up", "0", "300", 0, p)
	require.Equal(t, "/api/v1/query_range", getRequest().URL.Path)
	form := getRequest().Form
	require.Equal(t, "up", form.Get("query"))
	require.Equal(t, "1", form.Get("step"))
	require.Equal(t, 0, exitCode)

	exitCode = QueryRange(urlObject, http.DefaultTransport, map[string]string{}, "up", "0", "300", 10*time.Millisecond, p)
	require.Equal(t, "/api/v1/query_range", getRequest().URL.Path)
	form = getRequest().Form
	require.Equal(t, "up", form.Get("query"))
	require.Equal(t, "0.01", form.Get("step"))
	require.Equal(t, 0, exitCode)
}

func TestQueryInstant(t *testing.T) {
	t.Parallel()
	s, getRequest := mockServer(200, `{"status": "success", "data": {"resultType": "vector", "result": []}}`)
	defer s.Close()

	urlObject, err := url.Parse(s.URL)
	require.NoError(t, err)

	p := &promqlPrinter{}
	exitCode := QueryInstant(urlObject, http.DefaultTransport, map[string]string{}, "up", "300", p)
	require.Equal(t, "/api/v1/query", getRequest().URL.Path)
	form := getRequest().Form
	require.Equal(t, "up", form.Get("query"))
	require.Equal(t, "300", form.Get("time"))
	require.Equal(t, 0, exitCode)
}

func TestQueryInstantHeaders(t *testing.T) {
	t.Parallel()
	s, getRequest := mockServer(200, `{"status": "success", "data": {"resultType": "vector", "result": []}}`)
	defer s.Close()

	urlObject, err := url.Parse(s.URL)
	require.NoError(t, err)

	p := &promqlPrinter{}
	headers := map[string]string{"X-Scope-OrgID": "prom", "X-Custom": "value"}
	exitCode := QueryInstant(urlObject, http.DefaultTransport, headers, "up", "300", p)
	require.Equal(t, 0, exitCode)
	require.Equal(t, "prom", getRequest().Header.Get("X-Scope-OrgID"))
	require.Equal(t, "value", getRequest().Header.Get("X-Custom"))
}

func TestCheckServerStatus(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		urlSuffix string
	}{
		{name: "no trailing slash", urlSuffix: ""},
		{name: "trailing slash", urlSuffix: "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, getRequest := mockServer(200, "Prometheus is Healthy.\n")
			defer s.Close()

			urlObject, err := url.Parse(s.URL + tc.urlSuffix)
			require.NoError(t, err)

			err = CheckServerStatus(urlObject, checkHealth, http.DefaultTransport)
			require.NoError(t, err)
			// The endpoint path must be requested verbatim regardless of a
			// trailing slash in the user-provided URL. A naive string
			// concatenation would request "//-/healthy" here, which the
			// Prometheus router does not match.
			require.Equal(t, checkHealth, getRequest().URL.Path)
		})
	}
}

func mockServer(code int, body string) (*httptest.Server, func() *http.Request) {
	var req *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		req = r
		w.WriteHeader(code)
		fmt.Fprintln(w, body)
	}))

	f := func() *http.Request {
		return req
	}
	return server, f
}

func TestCheckSDFile(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		file string
		err  string
	}{
		{
			name: "good .yml",
			file: "./testdata/good-sd-file.yml",
		},
		{
			name: "good .yaml",
			file: "./testdata/good-sd-file.yaml",
		},
		{
			name: "good .json",
			file: "./testdata/good-sd-file.json",
		},
		{
			name: "bad file extension",
			file: "./testdata/bad-sd-file-extension.nonexistent",
			err:  "invalid file extension: \".nonexistent\"",
		},
		{
			name: "bad format",
			file: "./testdata/bad-sd-file-format.yml",
			err:  "yaml: unmarshal errors:\n  line 1: field targats not found in type struct { Targets []string \"yaml:\\\"targets\\\"\"; Labels model.LabelSet \"yaml:\\\"labels\\\"\" }",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := checkSDFile(test.file)
			if test.err != "" {
				require.EqualErrorf(t, err, test.err, "Expected error %q, got %q", test.err, err.Error())
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCheckDuplicates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		ruleFile     string
		expectedDups []compareRuleType
	}{
		{
			name:     "no duplicates",
			ruleFile: "./testdata/rules.yml",
		},
		{
			name:     "duplicate in other group",
			ruleFile: "./testdata/rules_duplicates.yml",
			expectedDups: []compareRuleType{
				{
					metric: "job:test:count_over_time1m",
					label:  labels.New(),
				},
			},
		},
	}

	for _, test := range cases {
		c := test
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rgs, err := rulefmt.ParseFile(c.ruleFile, false, model.UTF8Validation, parser.NewParser(parser.Options{}), promslog.NewNopLogger())
			require.Empty(t, err)
			dups := checkDuplicates(rgs.Groups)
			require.Equal(t, c.expectedDups, dups)
		})
	}
}

func BenchmarkCheckDuplicates(b *testing.B) {
	rgs, err := rulefmt.ParseFile("./testdata/rules_large.yml", false, model.UTF8Validation, parser.NewParser(parser.Options{}), promslog.NewNopLogger())
	require.Empty(b, err)

	for b.Loop() {
		checkDuplicates(rgs.Groups)
	}
}

func TestCheckTargetConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		file string
		err  string
	}{
		{
			name: "url_in_scrape_targetgroup_with_relabel_config.good",
			file: "url_in_scrape_targetgroup_with_relabel_config.good.yml",
			err:  "",
		},
		{
			name: "url_in_alert_targetgroup_with_relabel_config.good",
			file: "url_in_alert_targetgroup_with_relabel_config.good.yml",
			err:  "",
		},
		{
			name: "url_in_scrape_targetgroup_with_relabel_config.bad",
			file: "url_in_scrape_targetgroup_with_relabel_config.bad.yml",
			err:  "instance 0 in group 0: \"http://bad\" is not a valid hostname",
		},
		{
			name: "url_in_alert_targetgroup_with_relabel_config.bad",
			file: "url_in_alert_targetgroup_with_relabel_config.bad.yml",
			err:  "\"http://bad\" is not a valid hostname",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := checkConfig(false, "testdata/"+test.file, false)
			if test.err != "" {
				require.EqualErrorf(t, err, test.err, "Expected error %q, got %q", test.err, err.Error())
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCheckConfigSyntax(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		file       string
		syntaxOnly bool
		err        string
		errWindows string
	}{
		{
			name:       "check with syntax only succeeds with nonexistent rule files",
			file:       "config_with_rule_files.yml",
			syntaxOnly: true,
			err:        "",
			errWindows: "",
		},
		{
			name:       "check without syntax only fails with nonexistent rule files",
			file:       "config_with_rule_files.yml",
			syntaxOnly: false,
			err:        "\"testdata/non-existent-file.yml\" does not point to an existing file",
			errWindows: "\"testdata\\\\non-existent-file.yml\" does not point to an existing file",
		},
		{
			name:       "check with syntax only succeeds with nonexistent service discovery files",
			file:       "config_with_service_discovery_files.yml",
			syntaxOnly: true,
			err:        "",
			errWindows: "",
		},
		// The test below doesn't fail because the file verification for ServiceDiscoveryConfigs doesn't fail the check if
		// file isn't found; it only outputs a warning message.
		{
			name:       "check without syntax only succeeds with nonexistent service discovery files",
			file:       "config_with_service_discovery_files.yml",
			syntaxOnly: false,
			err:        "",
			errWindows: "",
		},
		{
			name:       "check with syntax only succeeds with nonexistent TLS files",
			file:       "config_with_tls_files.yml",
			syntaxOnly: true,
			err:        "",
			errWindows: "",
		},
		{
			name:       "check without syntax only fails with nonexistent TLS files",
			file:       "config_with_tls_files.yml",
			syntaxOnly: false,
			err: "error checking client cert file \"testdata/nonexistent_cert_file.yml\": " +
				"stat testdata/nonexistent_cert_file.yml: no such file or directory",
			errWindows: "error checking client cert file \"testdata\\\\nonexistent_cert_file.yml\": " +
				"GetFileAttributesEx testdata\\nonexistent_cert_file.yml: The system cannot find the file specified.",
		},
		{
			name:       "check with syntax only succeeds with nonexistent credentials file",
			file:       "authorization_credentials_file.bad.yml",
			syntaxOnly: true,
			err:        "",
			errWindows: "",
		},
		{
			name:       "check without syntax only fails with nonexistent credentials file",
			file:       "authorization_credentials_file.bad.yml",
			syntaxOnly: false,
			err: "error checking authorization credentials or bearer token file \"/random/file/which/does/not/exist.yml\": " +
				"stat /random/file/which/does/not/exist.yml: no such file or directory",
			errWindows: "error checking authorization credentials or bearer token file \"testdata\\\\random\\\\file\\\\which\\\\does\\\\not\\\\exist.yml\": " +
				"GetFileAttributesEx testdata\\random\\file\\which\\does\\not\\exist.yml: The system cannot find the path specified.",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := checkConfig(false, "testdata/"+test.file, test.syntaxOnly)
			expectedErrMsg := test.err
			if strings.Contains(runtime.GOOS, "windows") {
				expectedErrMsg = test.errWindows
			}
			if expectedErrMsg != "" {
				require.EqualErrorf(t, err, expectedErrMsg, "Expected error %q, got %q", test.err, err.Error())
				return
			}
			require.NoError(t, err)
		})
	}
	for _, tc := range []struct {
		name, config, missing, other, wantError string
	}{
		{"alertmanager certificate file", "    tls_config:\n      cert_file: cert.pem\n      key_file: key.pem\n", "cert.pem", "key.pem", "checking alertmanager TLS config: error checking client cert file"},
		{"alertmanager key file", "    tls_config:\n      cert_file: cert.pem\n      key_file: key.pem\n", "key.pem", "cert.pem", "checking alertmanager TLS config: error checking client key file"},
		{"alertmanager inline cert and file key", "    tls_config:\n      cert: inline-cert\n      key_file: key.pem\n", "key.pem", "", "checking alertmanager TLS config: error checking client key file"},
		{"alertmanager file cert and inline key", "    tls_config:\n      cert_file: cert.pem\n      key: inline-key\n", "cert.pem", "", "checking alertmanager TLS config: error checking client cert file"},
		{"alertmanager authorization file", "    authorization:\n      credentials_file: token\n", "token", "", "checking alertmanager authorization credentials file"},
		{"alertmanager Kubernetes SD TLS", "    kubernetes_sd_configs:\n    - role: pod\n      api_server: https://localhost:6443\n      tls_config:\n        cert_file: cert.pem\n        key_file: key.pem\n", "cert.pem", "key.pem", "checking alertmanager Kubernetes SD TLS config: error checking client cert file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			filename := filepath.Join(dir, "prometheus.yml")
			data := "alerting:\n  alertmanagers:\n  - scheme: https\n" + tc.config + "    static_configs:\n    - targets: ['localhost:9093']\n"
			require.NoError(t, os.WriteFile(filename, []byte(data), 0o600))
			if tc.other != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, tc.other), nil, 0o600))
			}
			_, _, err := checkConfig(false, filename, true)
			require.NoError(t, err)
			_, _, err = checkConfig(false, filename, false)
			require.ErrorContains(t, err, tc.wantError)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.NoError(t, os.WriteFile(filepath.Join(dir, tc.missing), nil, 0o600))
			_, _, err = checkConfig(false, filename, false)
			require.NoError(t, err)
		})
	}
}

func TestAuthorizationConfig(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		file string
		err  string
	}{
		{
			name: "authorization_credentials_file.bad",
			file: "authorization_credentials_file.bad.yml",
			err:  "error checking authorization credentials or bearer token file",
		},
		{
			name: "authorization_credentials_file.good",
			file: "authorization_credentials_file.good.yml",
			err:  "",
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := checkConfig(false, "testdata/"+test.file, false)
			if test.err != "" {
				require.ErrorContains(t, err, test.err, "Expected error to contain %q, got %q", test.err, err.Error())
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCheckMetricsExtended(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping on windows")
	}
	t.Parallel()

	f, err := os.Open("testdata/metrics-test.prom")
	require.NoError(t, err)
	defer f.Close()

	stats, total, err := checkMetricsExtended(f)
	require.NoError(t, err)
	require.Equal(t, 27, total)
	require.Equal(t, []metricStat{
		{
			name:        "prometheus_tsdb_compaction_chunk_size_bytes",
			cardinality: 15,
			percentage:  float64(15) / float64(27),
		},
		{
			name:        "go_gc_duration_seconds",
			cardinality: 7,
			percentage:  float64(7) / float64(27),
		},
		{
			name:        "net_conntrack_dialer_conn_attempted_total",
			cardinality: 4,
			percentage:  float64(4) / float64(27),
		},
		{
			name:        "go_info",
			cardinality: 1,
			percentage:  float64(1) / float64(27),
		},
	}, stats)
}

func TestCheckMetricsLintOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Skipping on windows")
	}

	const testMetrics = `
# HELP testMetric_CamelCase A test metric with camelCase
# TYPE testMetric_CamelCase gauge
testMetric_CamelCase{label="value1"} 1
`

	tests := []struct {
		name        string
		lint        string
		extended    bool
		wantErrCode int
		wantLint    bool
		wantCard    bool
	}{
		{
			name:        "default_all_with_extended",
			lint:        lintOptionAll,
			extended:    true,
			wantErrCode: lintErrExitCode,
			wantLint:    true,
			wantCard:    true,
		},
		{
			name:        "lint_none_with_extended",
			lint:        lintOptionNone,
			extended:    true,
			wantErrCode: successExitCode,
			wantLint:    false,
			wantCard:    true,
		},
		{
			name:        "both_disabled_fails",
			lint:        lintOptionNone,
			extended:    false,
			wantErrCode: failureExitCode,
			wantLint:    false,
			wantCard:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			require.NoError(t, err)
			_, err = w.WriteString(testMetrics)
			require.NoError(t, err)
			w.Close()

			oldStdin := os.Stdin
			os.Stdin = r
			defer func() { os.Stdin = oldStdin }()

			oldStdout := os.Stdout
			oldStderr := os.Stderr
			rOut, wOut, err := os.Pipe()
			require.NoError(t, err)
			rErr, wErr, err := os.Pipe()
			require.NoError(t, err)
			os.Stdout = wOut
			os.Stderr = wErr

			code := CheckMetrics(tt.extended, tt.lint)

			wOut.Close()
			wErr.Close()
			os.Stdout = oldStdout
			os.Stderr = oldStderr

			var outBuf, errBuf bytes.Buffer
			_, _ = io.Copy(&outBuf, rOut)
			_, _ = io.Copy(&errBuf, rErr)

			require.Equal(t, tt.wantErrCode, code)
			if tt.wantLint {
				require.Contains(t, errBuf.String(), "testMetric_CamelCase")
			} else {
				require.NotContains(t, errBuf.String(), "testMetric_CamelCase")
			}

			if tt.wantCard {
				require.Contains(t, outBuf.String(), "Cardinality")
			} else {
				require.NotContains(t, outBuf.String(), "Cardinality")
			}
		})
	}
}

func TestExitCodes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}
	t.Parallel()

	for _, c := range []struct {
		file      string
		exitCode  int
		lintIssue bool
	}{
		{
			file: "prometheus-config.good.yml",
		},
		{
			// Regression test for https://github.com/prometheus/prometheus/issues/6092:
			// AWS SDs with empty region must parse without IMDS calls.
			file: "prometheus-aws-sd-empty-region.good.yml",
		},
		{
			file:     "prometheus-config.bad.yml",
			exitCode: 1,
		},
		{
			file:     "prometheus-config.nonexistent.yml",
			exitCode: 1,
		},
		{
			file:      "prometheus-config.lint.yml",
			lintIssue: true,
			exitCode:  3,
		},
	} {
		t.Run(c.file, func(t *testing.T) {
			t.Parallel()
			for _, lintFatal := range []bool{true, false} {
				t.Run(strconv.FormatBool(lintFatal), func(t *testing.T) {
					t.Parallel()
					args := []string{"-test.main", "check", "config", "testdata/" + c.file}
					if lintFatal {
						args = append(args, "--lint-fatal")
					}
					tool := exec.Command(promtoolPath, args...)
					err := tool.Run()
					if c.exitCode == 0 || (c.lintIssue && !lintFatal) {
						require.NoError(t, err)
						return
					}

					require.Error(t, err)

					if exitError, ok := errors.AsType[*exec.ExitError](err); ok {
						status := exitError.Sys().(syscall.WaitStatus)
						require.Equal(t, c.exitCode, status.ExitStatus())
					} else {
						t.Errorf("unable to retrieve the exit status for promtool: %v", err)
					}
				})
			}
		})
	}
}

func TestDocumentation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.SkipNow()
	}
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, promtoolPath, "-test.main", "write-documentation")

	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	if err := cmd.Run(); err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() != 0 {
			fmt.Println("Command failed with non-zero exit code")
		}
	}

	generatedContent := strings.ReplaceAll(stdout.String(), filepath.Base(promtoolPath), strings.TrimSuffix(filepath.Base(promtoolPath), ".test"))

	expectedContent, err := os.ReadFile(filepath.Join("..", "..", "docs", "command-line", "promtool.md"))
	require.NoError(t, err)

	require.Equal(t, string(expectedContent), generatedContent, "Generated content does not match documentation. Hint: run `make cli-documentation`.")
}

func TestCheckRules(t *testing.T) {
	t.Run("rules-good", func(t *testing.T) {
		data, err := os.ReadFile("./testdata/rules.yml")
		require.NoError(t, err)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}

		_, err = w.Write(data)
		if err != nil {
			t.Error(err)
		}
		w.Close()

		// Restore stdin right after the test.
		defer func(v *os.File) { os.Stdin = v }(os.Stdin)
		os.Stdin = r

		exitCode := CheckRules(newRulesLintConfig(lintOptionDuplicateRules, false, false, model.UTF8Validation), parser.NewParser(parser.Options{}))
		require.Equal(t, successExitCode, exitCode)
	})

	t.Run("rules-bad", func(t *testing.T) {
		data, err := os.ReadFile("./testdata/rules-bad.yml")
		require.NoError(t, err)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}

		_, err = w.Write(data)
		if err != nil {
			t.Error(err)
		}
		w.Close()

		// Restore stdin right after the test.
		defer func(v *os.File) { os.Stdin = v }(os.Stdin)
		os.Stdin = r

		exitCode := CheckRules(newRulesLintConfig(lintOptionDuplicateRules, false, false, model.UTF8Validation), parser.NewParser(parser.Options{}))
		require.Equal(t, failureExitCode, exitCode)
	})

	t.Run("rules-lint-fatal", func(t *testing.T) {
		data, err := os.ReadFile("./testdata/prometheus-rules.lint.yml")
		require.NoError(t, err)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}

		_, err = w.Write(data)
		if err != nil {
			t.Error(err)
		}
		w.Close()

		// Restore stdin right after the test.
		defer func(v *os.File) { os.Stdin = v }(os.Stdin)
		os.Stdin = r

		exitCode := CheckRules(newRulesLintConfig(lintOptionDuplicateRules, true, false, model.UTF8Validation), parser.NewParser(parser.Options{}))
		require.Equal(t, lintErrExitCode, exitCode)
	})
}

func TestCheckRulesWithFeatureFlag(t *testing.T) {
	// As opposed to TestCheckRules calling CheckRules directly we run promtool
	// so the feature flag parsing can be tested.

	args := []string{"-test.main", "--enable-feature=promql-experimental-functions", "--enable-feature=promql-extended-range-selectors", "--enable-feature=promql-binop-fill-modifiers", "check", "rules", "testdata/features.yml"}
	tool := exec.Command(promtoolPath, args...)
	err := tool.Run()
	require.NoError(t, err)
}

func TestCheckRulesWithRuleFiles(t *testing.T) {
	t.Run("rules-good", func(t *testing.T) {
		t.Parallel()
		exitCode := CheckRules(newRulesLintConfig(lintOptionDuplicateRules, false, false, model.UTF8Validation), parser.NewParser(parser.Options{}), "./testdata/rules.yml")
		require.Equal(t, successExitCode, exitCode)
	})

	t.Run("rules-bad", func(t *testing.T) {
		t.Parallel()
		exitCode := CheckRules(newRulesLintConfig(lintOptionDuplicateRules, false, false, model.UTF8Validation), parser.NewParser(parser.Options{}), "./testdata/rules-bad.yml")
		require.Equal(t, failureExitCode, exitCode)
	})

	t.Run("rules-lint-fatal", func(t *testing.T) {
		t.Parallel()
		exitCode := CheckRules(newRulesLintConfig(lintOptionDuplicateRules, true, false, model.UTF8Validation), parser.NewParser(parser.Options{}), "./testdata/prometheus-rules.lint.yml")
		require.Equal(t, lintErrExitCode, exitCode)
	})
}

func TestCheckScrapeConfigs(t *testing.T) {
	for _, tc := range []struct {
		name          string
		lookbackDelta model.Duration
		expectError   bool
	}{
		{
			name:          "scrape interval less than lookback delta",
			lookbackDelta: model.Duration(11 * time.Minute),
			expectError:   false,
		},
		{
			name:          "scrape interval greater than lookback delta",
			lookbackDelta: model.Duration(5 * time.Minute),
			expectError:   true,
		},
		{
			name:          "scrape interval same as lookback delta",
			lookbackDelta: model.Duration(10 * time.Minute),
			expectError:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Non-fatal linting.
			p := parser.NewParser(parser.Options{})
			code := CheckConfig(false, false, newConfigLintConfig(lintOptionTooLongScrapeInterval, false, false, model.UTF8Validation, tc.lookbackDelta), p, "./testdata/prometheus-config.lint.too_long_scrape_interval.yml")
			require.Equal(t, successExitCode, code, "Non-fatal linting should return success")
			// Fatal linting.
			code = CheckConfig(false, false, newConfigLintConfig(lintOptionTooLongScrapeInterval, true, false, model.UTF8Validation, tc.lookbackDelta), p, "./testdata/prometheus-config.lint.too_long_scrape_interval.yml")
			if tc.expectError {
				require.Equal(t, lintErrExitCode, code, "Fatal linting should return error")
			} else {
				require.Equal(t, successExitCode, code, "Fatal linting should return success when there are no problems")
			}
			// Check syntax only, no linting.
			code = CheckConfig(false, true, newConfigLintConfig(lintOptionTooLongScrapeInterval, true, false, model.UTF8Validation, tc.lookbackDelta), p, "./testdata/prometheus-config.lint.too_long_scrape_interval.yml")
			require.Equal(t, successExitCode, code, "Fatal linting should return success when checking syntax only")
			// Lint option "none" should disable linting.
			code = CheckConfig(false, false, newConfigLintConfig(lintOptionNone+","+lintOptionTooLongScrapeInterval, true, false, model.UTF8Validation, tc.lookbackDelta), p, "./testdata/prometheus-config.lint.too_long_scrape_interval.yml")
			require.Equal(t, successExitCode, code, `Fatal linting should return success when lint option "none" is specified`)
		})
	}
}

func TestTSDBDumpCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}
	t.Parallel()

	storage := promqltest.LoadedStorage(t, `
	load 1m
		metric{foo="bar"} 1 2 3
	`)

	for _, c := range []struct {
		name           string
		subCmd         string
		sandboxDirRoot string
	}{
		{
			name:   "dump",
			subCmd: "dump",
		},
		{
			name:           "dump with sandbox dir root",
			subCmd:         "dump",
			sandboxDirRoot: t.TempDir(),
		},
		{
			name:   "dump-openmetrics",
			subCmd: "dump-openmetrics",
		},
		{
			name:           "dump-openmetrics with sandbox dir root",
			subCmd:         "dump-openmetrics",
			sandboxDirRoot: t.TempDir(),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			args := []string{"-test.main", "tsdb", c.subCmd, storage.Dir()}
			cmd := exec.Command(promtoolPath, args...)
			require.NoError(t, cmd.Run())
		})
	}
}

func TestCreateBlocksFromMaxBlockDuration(t *testing.T) {
	t.Parallel()
	// The samples are within one 18h compaction range, but either side of a day boundary.
	input := filepath.Join(t.TempDir(), "input.om")
	require.NoError(t, os.WriteFile(input, []byte(`# TYPE http_requests_total counter
http_requests_total{code="200"} 1 1624474800.000
http_requests_total{code="200"} 2 1624528800.000
# EOF
`), 0o666))

	for _, tc := range []struct {
		name           string
		args           []string
		expectedBlocks int
	}{
		{
			name:           "rounded down to a compaction range",
			expectedBlocks: 1,
		},
		{
			name:           "incompatible block duration allowed",
			args:           []string{"--allow-incompatible-block-duration"},
			expectedBlocks: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outputDir := t.TempDir()
			args := append([]string{"-test.main", "tsdb", "create-blocks-from", "--max-block-duration=24h"}, tc.args...)
			args = append(args, "openmetrics", input, outputDir)
			require.NoError(t, exec.Command(promtoolPath, args...).Run())

			db, err := tsdb.OpenDBReadOnly(outputDir, "", nil)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, db.Close())
			}()
			blocks, err := db.Blocks()
			require.NoError(t, err)
			require.Len(t, blocks, tc.expectedBlocks)
		})
	}
}

func TestCheckConfigMixedTLSCredentials(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		tlsConfig string
	}{
		{
			name:      "certificate file and inline key",
			tlsConfig: "    cert_file: client.pem\n    key: inline-key\n",
		},
		{
			name:      "inline certificate and key file",
			tlsConfig: "    cert: inline-cert\n    key_file: client.pem\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			filename := filepath.Join(dir, "prometheus.yml")
			data := "scrape_configs:\n- job_name: example\n  scheme: https\n  tls_config:\n" +
				tc.tlsConfig + "  static_configs:\n  - targets: ['localhost:9090']\n"
			require.NoError(t, os.WriteFile(filename, []byte(data), 0o600))

			_, _, err := checkConfig(false, filename, true)
			require.NoError(t, err)
			_, _, err = checkConfig(false, filename, false)
			require.ErrorContains(t, err, "client.pem")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "client.pem"), nil, 0o600))
			_, _, err = checkConfig(false, filename, false)
			require.NoError(t, err)
		})
	}

	for _, tc := range []struct {
		name, tlsConfig, wantError string
	}{
		{"certificate without key", "    cert_file: client.pem\n", "exactly one of key or key_file must be configured when a client certificate is configured"},
		{"key without certificate", "    key_file: client.pem\n", "exactly one of cert or cert_file must be configured when a client key is configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			filename := filepath.Join(t.TempDir(), "prometheus.yml")
			data := "scrape_configs:\n- job_name: example\n  tls_config:\n" +
				tc.tlsConfig + "  static_configs:\n  - targets: ['localhost:9090']\n"
			require.NoError(t, os.WriteFile(filename, []byte(data), 0o600))
			_, _, err := checkConfig(false, filename, true)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestCheckConfigRemoteAndTracingFiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, cfg, missing, wantErr string }{
		{"remote_write tls", "remote_write:\n- url: https://localhost:9090/write\n  tls_config:\n    cert: inline\n    key_file: key.pem\n", "key.pem", "checking remote_write[0] TLS config: error checking client key file"},
		{"remote_write second entry tls", "remote_write:\n- url: https://localhost:9090/write-ok\n- url: https://localhost:9090/write-bad\n  tls_config:\n    cert: inline\n    key_file: key.pem\n", "key.pem", "checking remote_write[1] TLS config: error checking client key file"},
		{"remote_write authorization", "remote_write:\n- url: https://localhost:9090/write\n  authorization:\n    credentials_file: token\n", "token", "checking remote_write[0] authorization credentials file"},
		{"remote_write basic_auth username_file", "remote_write:\n- url: https://localhost:9090/write\n  basic_auth:\n    username_file: user.txt\n    password: secret\n", "user.txt", "checking remote_write[0] basic_auth username_file"},
		{"remote_write basic_auth password_file", "remote_write:\n- url: https://localhost:9090/write\n  basic_auth:\n    username: alice\n    password_file: pass.txt\n", "pass.txt", "checking remote_write[0] basic_auth password_file"},
		{"remote_write oauth2 client_secret_file", "remote_write:\n- url: https://localhost:9090/write\n  oauth2:\n    client_id: id\n    client_secret_file: secret.txt\n    token_url: https://localhost:9090/token\n", "secret.txt", "checking remote_write[0] oauth2 client_secret_file"},
		{"remote_write oauth2 tls", "remote_write:\n- url: https://localhost:9090/write\n  oauth2:\n    client_id: id\n    client_secret: sec\n    token_url: https://localhost:9090/token\n    tls_config:\n      cert: inline\n      key_file: oauth-key.pem\n", "oauth-key.pem", "checking remote_write[0] oauth2 TLS config: error checking client key file"},
		{"remote_read second entry auth", "remote_read:\n- url: https://localhost:9090/read-ok\n- url: https://localhost:9090/read-bad\n  authorization:\n    credentials_file: token\n", "token", "checking remote_read[1] authorization credentials file"},
		{"remote_read tls", "remote_read:\n- url: https://localhost:9090/read\n  tls_config:\n    cert_file: cert.pem\n    key: inline\n", "cert.pem", "checking remote_read[0] TLS config: error checking client cert file"},
		{"tracing tls", "tracing:\n  endpoint: localhost:4317\n  tls_config:\n    cert_file: cert.pem\n    key: inline\n", "cert.pem", "checking tracing TLS config: error checking client cert file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fn := filepath.Join(t.TempDir(), "prometheus.yml")
			require.NoError(t, os.WriteFile(fn, []byte(tc.cfg), 0o600))
			_, _, err := checkConfig(false, fn, true)
			require.NoError(t, err)
			_, _, err = checkConfig(false, fn, false)
			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(fn), tc.missing), nil, 0o600))
			_, _, err = checkConfig(false, fn, false)
			require.NoError(t, err)
		})
	}

	t.Run("remote_write oauth2 client_certificate_key_file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		keyPath := filepath.Join(dir, "jwt.key")
		fn := filepath.Join(dir, "prometheus.yml")
		cfg := fmt.Sprintf("remote_write:\n- url: https://localhost:9090/write\n  oauth2:\n    client_id: id\n    token_url: https://localhost:9090/token\n    grant_type: urn:ietf:params:oauth:grant-type:jwt-bearer\n    client_certificate_key_file: %s\n", keyPath)
		require.NoError(t, os.WriteFile(fn, []byte(cfg), 0o600))
		_, _, err := checkConfig(false, fn, true)
		require.NoError(t, err)
		_, _, err = checkConfig(false, fn, false)
		require.ErrorContains(t, err, "checking remote_write[0] oauth2 client_certificate_key_file")
		require.ErrorIs(t, err, os.ErrNotExist)
		require.NoError(t, os.WriteFile(keyPath, nil, 0o600))
		_, _, err = checkConfig(false, fn, false)
		require.NoError(t, err)
	})
}
