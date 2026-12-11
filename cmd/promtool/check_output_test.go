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
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
		return path
	}
	const secret = "secret123"
	goodConfig := write("good&config.yml", "{}\n")
	badConfig := write("bad-config.yml", "scrape_configs:\n  - job_name: test\n    basic_auth: "+secret+"\n")
	const goodRules = "testdata/rules.yml"
	badRuleYAML := "groups:\n- name: test\n  rules:\n  - record: test_metric\n    expr: 'up + \"" + secret + "\"'\n"
	badRules := write("bad-rules.yml", badRuleYAML)
	const lintRules = "testdata/prometheus-rules.lint.yml"
	const lintConfig = "testdata/prometheus-config.lint.yml"
	scrapeLintConfig := write("long-scrape.yml", "scrape_configs:\n- job_name: test\n  scrape_interval: 10m\n")
	run := func(t *testing.T, stdin string, args ...string) (stdout, stderr string, code int) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), promtoolPath, append([]string{"-test.main"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		var out, log bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &log
		if err := cmd.Run(); err != nil {
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			code = exitErr.ExitCode()
		}
		return out.String(), log.String(), code
	}

	for _, tc := range []struct {
		name, command string
		args          []string
		stdin         string
		code          int
		check         func(*testing.T, []*checkInput, string)
	}{
		{
			name: "mixed config files", command: "config", args: []string{badConfig, goodConfig}, code: 1,
			check: func(t *testing.T, inputs []*checkInput, stderr string) {
				require.Len(t, inputs, 2)
				require.Equal(t, badConfig, inputs[0].Path)
				require.Equal(t, "config", inputs[0].Kind)
				require.Equal(t, "file", inputs[0].Source)
				d := inputs[0].Diagnostics
				require.Len(t, d, 1)
				require.Equal(t, "error", d[0].Severity)
				require.Equal(t, "validation", d[0].Category)
				require.Equal(t, 3, d[0].Line)
				require.Equal(t, goodConfig, inputs[1].Path)
				require.Equal(t, []checkDiagnostic{}, inputs[1].Diagnostics)
				require.Empty(t, stderr)
			},
		},
		{
			name: "mixed rule files with lint fatal", command: "rules", args: []string{"--lint-fatal", badRules, goodRules, lintRules}, code: 1,
			check: func(t *testing.T, inputs []*checkInput, stderr string) {
				require.Len(t, inputs, 3)
				require.Equal(t, badRules, inputs[0].Path)
				d := inputs[0].Diagnostics
				require.Len(t, d, 1)
				require.Equal(t, "validation", d[0].Category)
				require.Equal(t, "Invalid PromQL expression in rule.", d[0].Message)
				require.Equal(t, 5, d[0].Line)
				require.Equal(t, 11, d[0].Column)
				require.Equal(t, goodRules, inputs[1].Path)
				require.Equal(t, []checkDiagnostic{}, inputs[1].Diagnostics)
				require.Equal(t, lintRules, inputs[2].Path)
				require.Equal(t, []checkDiagnostic{{Severity: "warning", Category: "lint", Message: "Duplicate rules found."}}, inputs[2].Diagnostics)
				require.Empty(t, stderr)
			},
		},
		{
			name: "config referenced rule lint", command: "config", args: []string{lintConfig},
			check: func(t *testing.T, inputs []*checkInput, _ string) {
				require.Len(t, inputs, 2)
				require.Equal(t, []checkDiagnostic{}, inputs[0].Diagnostics)
				require.Equal(t, lintConfig, inputs[1].ConfigPath)
				require.Equal(t, filepath.FromSlash(lintRules), inputs[1].Path)
				require.Equal(t, "rules", inputs[1].Kind)
				require.Equal(t, []checkDiagnostic{{Severity: "warning", Category: "lint", Message: "Duplicate rules found."}}, inputs[1].Diagnostics)
			},
		},
		{
			name: "fatal scrape lint", command: "config", args: []string{"--lint=too-long-scrape-interval", "--lint-fatal", scrapeLintConfig}, code: 3,
			check: func(t *testing.T, inputs []*checkInput, _ string) {
				require.Len(t, inputs, 1)
				require.Len(t, inputs[0].Diagnostics, 1)
				require.Equal(t, "lint", inputs[0].Diagnostics[0].Category)
				require.Equal(t, "warning", inputs[0].Diagnostics[0].Severity)
			},
		},
		{name: "nonfatal rule lint", command: "rules", args: []string{lintRules}},
		{name: "fatal rule lint", command: "rules", args: []string{"--lint-fatal", lintRules}, code: 3},
		{
			name: "stdin and unrelated logging", command: "rules",
			args: []string{"--enable-feature=unknown-feature", "--lint=unknown-lint"}, stdin: "groups: []\n---\ngroups: []\n",
			check: func(t *testing.T, inputs []*checkInput, stderr string) {
				require.Equal(t, []*checkInput{{Source: "stdin", Kind: "rules", Diagnostics: []checkDiagnostic{}}}, inputs)
				require.Contains(t, stderr, "Unknown feature passed to --enable-feature")
				require.Contains(t, stderr, "unknown lint option")
				require.Contains(t, stderr, "Multiple document yaml rules files")
			},
		},
		{
			name: "invalid stdin", command: "rules", stdin: badRuleYAML, code: 1,
			check: func(t *testing.T, inputs []*checkInput, _ string) {
				require.Len(t, inputs, 1)
				require.Equal(t, "stdin", inputs[0].Source)
				require.Empty(t, inputs[0].Path)
				require.Len(t, inputs[0].Diagnostics, 1)
				require.Equal(t, 5, inputs[0].Diagnostics[0].Line)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stdout, stderr, code := run(t, tc.stdin, append([]string{"check", tc.command, "--output=json"}, tc.args...)...)
			require.Equal(t, tc.code, code, stderr)
			require.NotContains(t, stdout+stderr, secret)
			var report checkReport
			require.NoError(t, json.Unmarshal([]byte(stdout), &report), stdout)
			require.Equal(t, 1, report.Version)
			require.Equal(t, code, report.ExitCode)
			if tc.check != nil {
				tc.check(t, report.Inputs, stderr)
			}
		})
	}

	t.Run("default text and streams", func(t *testing.T) {
		t.Parallel()
		stdout, stderr, code := run(t, "", "check", "config", goodConfig)
		require.Zero(t, code)
		require.Empty(t, stderr)
		require.Equal(t, "Checking "+goodConfig+"\n SUCCESS: "+goodConfig+" is valid prometheus config file syntax\n\n", stdout)

		stdout, stderr, code = run(t, badRuleYAML, "check", "rules")
		require.Equal(t, 1, code)
		require.Equal(t, "Checking standard input\n", stdout)
		require.Contains(t, stderr, "  FAILED:\n5:11: group \"test\", rule 1, \"test_metric\": could not parse expression:")
	})
}
