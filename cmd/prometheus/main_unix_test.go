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
//
//go:build !windows

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/util/testutil"
)

// As soon as prometheus starts responding to http request it should be able to
// accept Interrupt signals for a graceful shutdown.
func TestStartupInterrupt(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}
	t.Parallel()

	port := fmt.Sprintf(":%d", testutil.RandomUnprivilegedPort(t))

	prom := exec.Command(promPath, "-test.main", "--config.file="+promConfig, "--storage.tsdb.path="+t.TempDir(), "--web.listen-address=0.0.0.0"+port)
	err := prom.Start()
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		done <- prom.Wait()
	}()

	var startedOk bool
	var stoppedErr error

	url := "http://localhost" + port + "/graph"

Loop:
	// 30 attempts at 500ms gives a 15s startup budget, which leaves enough
	// headroom for -race builds on contended CI runners where GOMAXPROCS-based
	// CPU quota detection fails and scheduling is delayed.
	for range 30 {
		// error=nil means prometheus has started, so we can send the interrupt
		// signal and wait for the graceful shutdown.
		if _, err := http.Get(url); err == nil {
			startedOk = true
			prom.Process.Signal(os.Interrupt)
			select {
			case stoppedErr = <-done:
				break Loop
			case <-time.After(10 * time.Second):
			}
			break Loop
		}
		time.Sleep(500 * time.Millisecond)
	}

	require.True(t, startedOk, "prometheus didn't start in the specified timeout")
	err = prom.Process.Kill()
	require.Error(t, err, "prometheus didn't shutdown gracefully after sending the Interrupt signal")
	// TODO - find a better way to detect when the process didn't exit as expected!
	if stoppedErr != nil {
		require.EqualError(t, stoppedErr, "signal: interrupt", "prometheus exit")
	}
}

func TestUnixSocketWithExternalURL(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}
	t.Parallel()

	// t.TempDir can produce paths exceeding the Unix socket sun_path limit
	// (104 bytes on macOS, 108 bytes on Linux) when $TMPDIR is long.
	newSocketPath := func(t *testing.T) string {
		t.Helper()
		dir, err := os.MkdirTemp("", "prom-uds-*")
		require.NoError(t, err)
		sock := filepath.Join(dir, "s")
		if len(sock) >= 100 {
			_ = os.RemoveAll(dir)
			dir, err = os.MkdirTemp("/tmp", "prom-uds-*")
			require.NoError(t, err)
			sock = filepath.Join(dir, "s")
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return sock
	}

	t.Run("serves ready over unix socket", func(t *testing.T) {
		t.Parallel()
		socketPath := newSocketPath(t)

		prom := commandWithLogging(t, nil, promPath,
			"-test.main",
			"--config.file="+promConfig,
			"--storage.tsdb.path="+t.TempDir(),
			"--web.listen-address=unix://"+socketPath,
			"--web.external-url=http://example.com/",
		)
		require.NoError(t, prom.Start())

		client := &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
			},
		}

		require.Eventually(t, func() bool {
			resp, err := client.Get("http://unix/-/ready")
			if err != nil {
				return false
			}
			resp.Body.Close()

			return resp.StatusCode == http.StatusOK
		}, readyTimeout, 500*time.Millisecond,
			"Prometheus didn't become ready on Unix socket in time")
	})

	t.Run("invalid web config does not leak unix socket", func(t *testing.T) {
		t.Parallel()
		socketPath := newSocketPath(t)

		cmd := exec.Command(promPath,
			"-test.main",
			"--config.file="+promConfig,
			"--storage.tsdb.path="+t.TempDir(),
			"--web.listen-address=unix://"+socketPath,
			"--web.external-url=http://example.com/",
			"--web.config.file="+filepath.Join(t.TempDir(), "nonexistent.yml"),
		)
		_, err := cmd.CombinedOutput()
		require.Error(t, err)

		_, statErr := os.Stat(socketPath)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})
}
