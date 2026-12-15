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
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/util/testutil"
)

const configReloadMetric = "prometheus_config_last_reload_successful"

func TestAutoReloadConfig_ValidToValid(t *testing.T) {
	steps := []struct {
		configText       string
		expectedInterval string
		expectedMetric   float64
	}{
		{
			configText: `
global:
  scrape_interval: 30s
`,
			expectedInterval: "30s",
			expectedMetric:   1,
		},
		{
			configText: `
global:
  scrape_interval: 15s
`,
			expectedInterval: "15s",
			expectedMetric:   1,
		},
		{
			configText: `
global:
  scrape_interval: 30s
`,
			expectedInterval: "30s",
			expectedMetric:   1,
		},
	}

	runTestSteps(t, steps)
}

func TestAutoReloadConfig_ValidToInvalidToValid(t *testing.T) {
	steps := []struct {
		configText       string
		expectedInterval string
		expectedMetric   float64
	}{
		{
			configText: `
global:
  scrape_interval: 30s
`,
			expectedInterval: "30s",
			expectedMetric:   1,
		},
		{
			configText: `
global:
  scrape_interval: 15s
invalid_syntax
`,
			expectedInterval: "30s",
			expectedMetric:   0,
		},
		{
			configText: `
global:
  scrape_interval: 30s
`,
			expectedInterval: "30s",
			expectedMetric:   1,
		},
		{
			configText: `
global:
  scrape_interval: 15s
  scrape_timeout: 30s
`,
			expectedInterval: "30s",
			expectedMetric:   0,
		},
		{
			configText: `
global:
  scrape_interval: 30s
`,
			expectedInterval: "30s",
			expectedMetric:   1,
		},
	}

	runTestSteps(t, steps)
}

// TestRuleQueryOffsetReload checks that a change to global.rule_query_offset is
// applied on reload to rule groups that don't set their own query_offset.
func TestRuleQueryOffsetReload(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}
	t.Parallel()

	dir := t.TempDir()
	rulesPath := filepath.Join(dir, "rules.yml")
	configPath := filepath.Join(dir, "prometheus.yml")
	writeConfig := func(offset string) {
		cfg := "global:\n  rule_query_offset: " + offset + "\nrule_files: [" + rulesPath + "]\n"
		require.NoError(t, os.WriteFile(configPath, []byte(cfg), 0o644))
	}
	require.NoError(t, os.WriteFile(rulesPath, []byte(`
groups:
  - name: offset
    interval: 1s
    rules:
      - record: t
        expr: vector(1)
`), 0o644))
	writeConfig("1m")

	port := testutil.RandomUnprivilegedPort(t)
	prom := prometheusCommandWithLogging(t, configPath, port, "--web.enable-lifecycle", "--storage.tsdb.path="+filepath.Join(dir, "data"))
	require.NoError(t, prom.Start())
	waitForPrometheusReady(t, port)
	baseURL := "http://127.0.0.1:" + strconv.Itoa(port)

	// lag returns how far the newest sample of t is behind the query time.
	lag := func() float64 {
		resp, err := http.Get(baseURL + "/api/v1/query?query=time()-timestamp(t)")
		require.NoError(t, err)
		defer resp.Body.Close()
		var r struct {
			Data struct {
				Result []struct {
					Value [2]any `json:"value"`
				} `json:"result"`
			} `json:"data"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&r))
		if len(r.Data.Result) == 0 {
			return -1
		}
		v, err := strconv.ParseFloat(r.Data.Result[0].Value[1].(string), 64)
		require.NoError(t, err)
		return v
	}

	require.Eventually(t, func() bool { return lag() >= 55 }, 30*time.Second, 500*time.Millisecond, "rules not evaluated with the initial offset")

	// Lowering the offset avoids out-of-order rejects for the new samples.
	writeConfig("0s")
	reloadPrometheusConfig(t, baseURL+"/-/reload")

	require.Eventually(t, func() bool {
		l := lag()
		return l >= 0 && l < 30
	}, 30*time.Second, 500*time.Millisecond, "new rule_query_offset not applied after reload")
}

func runTestSteps(t *testing.T, steps []struct {
	configText       string
	expectedInterval string
	expectedMetric   float64
},
) {
	configDir := t.TempDir()
	configFilePath := filepath.Join(configDir, "prometheus.yml")

	t.Logf("Config file path: %s", configFilePath)

	require.NoError(t, os.WriteFile(configFilePath, []byte(steps[0].configText), 0o644), "Failed to write initial config file")

	port := testutil.RandomUnprivilegedPort(t)
	prom := prometheusCommandWithLogging(t, configFilePath, port, "--config.auto-reload", "--config.auto-reload-interval=1s")
	require.NoError(t, prom.Start())

	baseURL := "http://localhost:" + strconv.Itoa(port)
	waitForPrometheusReady(t, port)

	for i, step := range steps {
		t.Logf("Step %d", i)
		require.NoError(t, os.WriteFile(configFilePath, []byte(step.configText), 0o644), "Failed to write config file for step")

		require.Eventually(t, func() bool {
			return verifyScrapeInterval(t, baseURL, step.expectedInterval) &&
				verifyConfigReloadMetric(t, baseURL, step.expectedMetric)
		}, 10*time.Second, 500*time.Millisecond, "Prometheus config reload didn't happen in time")
	}
}

func verifyScrapeInterval(t *testing.T, baseURL, expectedInterval string) bool {
	resp, err := http.Get(baseURL + "/api/v1/status/config")
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	config := struct {
		Data struct {
			YAML string `json:"yaml"`
		} `json:"data"`
	}{}

	require.NoError(t, json.Unmarshal(body, &config))
	return strings.Contains(config.Data.YAML, "scrape_interval: "+expectedInterval)
}

func verifyConfigReloadMetric(t *testing.T, baseURL string, expectedValue float64) bool {
	resp, err := http.Get(baseURL + "/metrics")
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	lines := string(body)
	var actualValue float64
	found := false

	for line := range strings.SplitSeq(lines, "\n") {
		if strings.HasPrefix(line, configReloadMetric) {
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				actualValue, err = strconv.ParseFloat(parts[1], 64)
				require.NoError(t, err)
				found = true
				break
			}
		}
	}

	return found && actualValue == expectedValue
}

func captureLogsToTLog(t testing.TB, r io.Reader) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		t.Log(scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Logf("Error reading logs: %v", err)
	}
}

func commandWithLogging(t testing.TB, logProcessor func(testing.TB, io.Reader), name string, args ...string) *exec.Cmd {
	if logProcessor == nil {
		logProcessor = captureLogsToTLog
	}

	stdoutPipe, stdoutWriter := io.Pipe()
	stderrPipe, stderrWriter := io.Pipe()

	var wg sync.WaitGroup
	wg.Add(2)

	cmd := exec.Command(name, args...)
	cmd.Stdout = stdoutWriter
	cmd.Stderr = stderrWriter

	go func() {
		defer wg.Done()
		defer func() { _, _ = io.Copy(io.Discard, stdoutPipe) }()
		logProcessor(t, stdoutPipe)
	}()
	go func() {
		defer wg.Done()
		defer func() { _, _ = io.Copy(io.Discard, stderrPipe) }()
		logProcessor(t, stderrPipe)
	}()

	t.Cleanup(func() {
		// Terminate the process gracefully, as that's the expected shutdown path.
		// Prometheus must handle this signal cleanly.
		if runtime.GOOS != "windows" {
			require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
			require.NoError(t, cmd.Wait())
		} else {
			require.NoError(t, cmd.Process.Kill())
			cmd.Wait()
		}
		require.NoError(t, stdoutWriter.Close())
		require.NoError(t, stderrWriter.Close())
		wg.Wait()
	})
	return cmd
}

func prometheusCommandWithLogging(t testing.TB, configFilePath string, port int, extraArgs ...string) *exec.Cmd {
	args := []string{
		"-test.main",
		"--config.file=" + configFilePath,
		"--web.listen-address=0.0.0.0:" + strconv.Itoa(port),
		"--log.level=debug",
	}
	args = append(args, extraArgs...)
	return commandWithLogging(t, nil, promPath, args...)
}

// readyTimeout is how long we wait for a Prometheus process to become ready. It
// is generous on purpose: CI runs these tests with the race detector, which
// slows down both the test binary and the Prometheus processes it spawns in
// parallel.
const readyTimeout = 30 * time.Second

// waitForPrometheusReady waits until the Prometheus instance listening on port
// reports itself as ready, which means it has opened its storage and applied
// its initial configuration.
func waitForPrometheusReady(t testing.TB, port int) {
	t.Helper()

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/-/ready")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, readyTimeout, 100*time.Millisecond, "Prometheus didn't become ready in time")
}
