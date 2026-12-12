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

package tsdb

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/wlog"
)

func TestCompactedSeriesRefsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	refsDir := filepath.Join(dir, compactedRefsDir)
	require.NoError(t, writeCompactedSeriesRefs(dir, 0, nil))
	require.NoDirExists(t, refsDir)

	require.NoError(t, writeCompactedSeriesRefs(dir, 1, []chunks.HeadSeriesRef{1, 128}))
	require.NoError(t, writeCompactedSeriesRefs(dir, 2, []chunks.HeadSeriesRef{128, 300}))
	load := func(first, last int) map[chunks.HeadSeriesRef]struct{} {
		return loadCompactedSeriesRefs(slog.Default(), dir, first, last)
	}
	require.Equal(t, map[chunks.HeadSeriesRef]struct{}{1: {}, 128: {}, 300: {}}, load(1, 2))
	require.Equal(t, map[chunks.HeadSeriesRef]struct{}{1: {}, 128: {}}, load(1, 1))
	remaining := map[chunks.HeadSeriesRef]struct{}{128: {}, 300: {}}
	require.Equal(t, remaining, load(2, 2))
	require.NoError(t, truncateCompactedSeriesRefs(dir, 2))
	require.NoFileExists(t, wlog.SegmentName(refsDir, 1))
	require.Equal(t, remaining, load(1, 2))

	// Ignore interrupted writes and reject the entire file if the last ref is truncated.
	tmp, err := os.CreateTemp(refsDir, "refs-*")
	require.NoError(t, err)
	_, err = tmp.WriteString(compactedRefsHeader + "\x02\x03\x80")
	require.NoError(t, err)
	require.NoError(t, tmp.Close())
	require.Equal(t, remaining, load(1, 3))
	require.NoError(t, os.Rename(tmp.Name(), wlog.SegmentName(refsDir, 3)))
	require.Equal(t, remaining, load(1, 3))
}
