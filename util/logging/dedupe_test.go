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

package logging

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
)

// TestDedupe verifies that the Deduper suppresses identical log lines emitted
// within its configured window and re-emits them once the window has elapsed.
//
// The test runs inside a synctest bubble so the dedupe window and the
// subsequent sleep use a fake clock, avoiding flakes on loaded runners where
// wall-clock time can exceed the window mid-loop.
func TestDedupe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		d := Dedupe(promslog.New(&promslog.Config{Writer: &buf}), time.Minute)
		dlog := slog.New(d)
		defer d.Stop()

		// Log 10 times quickly, ensure they are deduped.
		for range 10 {
			dlog.Info("test", "hello", "world")
		}

		// Trim empty lines
		lines := []string{}
		for line := range strings.SplitSeq(buf.String(), "\n") {
			if line != "" {
				lines = append(lines, line)
			}
		}
		require.Len(t, lines, 1)

		// Wait, then log again, make sure it is logged.
		time.Sleep(2 * time.Minute)
		dlog.Info("test", "hello", "world")
		// Trim empty lines
		lines = []string{}
		for line := range strings.SplitSeq(buf.String(), "\n") {
			if line != "" {
				lines = append(lines, line)
			}
		}
		require.Len(t, lines, 2)
	})
}

func TestDedupeConcurrent(t *testing.T) {
	d := Dedupe(promslog.New(&promslog.Config{}), 250*time.Millisecond)
	dlog := slog.New(d)
	defer d.Stop()

	concurrentWriteFunc := func() {
		go func() {
			dlog1 := dlog.With("writer", 1)
			for range 10 {
				dlog1.With("foo", "bar").Info("test", "hello", "world")
			}
		}()

		go func() {
			dlog2 := dlog.With("writer", 2)
			for range 10 {
				dlog2.With("foo", "bar").Info("test", "hello", "world")
			}
		}()
	}

	require.NotPanics(t, func() { concurrentWriteFunc() })
}

func TestDedupeAtMaxEntriesRefreshesExistingEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		d := Dedupe(promslog.New(&promslog.Config{Writer: &buf}), time.Second)
		dlog := slog.New(d)
		defer d.Stop()

		for i := range maxEntries {
			dlog.Info(fmt.Sprintf("msg-%d", i))
		}
		buf.Reset()

		// Advance past repeat window while staying before garbage collection.
		time.Sleep(2 * time.Second)
		dlog.Info("msg-0")
		dlog.Info("msg-0")
		require.Equal(t, 1, strings.Count(buf.String(), "\n"))
	})
}

func TestDedupeRepeatLongerThanDefaultExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		d := Dedupe(promslog.New(&promslog.Config{Writer: &buf}), 5*time.Minute)
		dlog := slog.New(d)
		defer d.Stop()

		dlog.Info("slow-repeat")

		// Past expireEntriesAfter (1m), still inside the 5m repeat window.
		time.Sleep(2 * time.Minute)
		dlog.Info("slow-repeat")
		require.Equal(t, 1, strings.Count(buf.String(), "\n"))

		// Advance past the 5m repeat window.
		time.Sleep(4 * time.Minute)
		dlog.Info("slow-repeat")
		require.Equal(t, 2, strings.Count(buf.String(), "\n"))
	})
}
