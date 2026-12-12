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

package promql

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grafana/regexp"
	"github.com/stretchr/testify/require"
)

type queryLogWriter struct {
	written int
	err     error
}

func (w *queryLogWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.written += len(p)
	return len(p), nil
}

func (*queryLogWriter) Sync() error {
	return nil
}

type shortQueryLogWriter struct{}

func (*shortQueryLogWriter) Write(p []byte) (int, error) {
	return len(p) - 1, nil
}

func (*shortQueryLogWriter) Sync() error {
	return nil
}

type syncErrorQueryLogWriter struct {
	queryLogWriter
	syncErr error
}

func (w *syncErrorQueryLogWriter) Sync() error {
	return w.syncErr
}

func TestQueryLogging(t *testing.T) {
	fileAsBytes := make([]byte, 1+6*entrySize)
	queryLogger := ActiveQueryTracker{
		mmappedFile:  fileAsBytes,
		logger:       nil,
		getNextIndex: make(chan int, 6),
	}

	queryLogger.generateIndices(6)
	veryLongString := "MassiveQueryThatNeverEndsAndExceedsTwoHundredBytesWhichIsTheSizeOfEntrySizeAndShouldThusBeTruncatedAndIamJustGoingToRepeatTheSameCharactersAgainProbablyBecauseWeAreStillOnlyHalfWayDoneOrMaybeNotOrMaybeMassiveQueryThatNeverEndsAndExceedsTwoHundredBytesWhichIsTheSizeOfEntrySizeAndShouldThusBeTruncatedAndIamJustGoingToRepeatTheSameCharactersAgainProbablyBecauseWeAreStillOnlyHalfWayDoneOrMaybeNotOrMaybeMassiveQueryThatNeverEndsAndExceedsTwoHundredBytesWhichIsTheSizeOfEntrySizeAndShouldThusBeTruncatedAndIamJustGoingToRepeatTheSameCharactersAgainProbablyBecauseWeAreStillOnlyHalfWayDoneOrMaybeNotOrMaybeMassiveQueryThatNeverEndsAndExceedsTwoHundredBytesWhichIsTheSizeOfEntrySizeAndShouldThusBeTruncatedAndIamJustGoingToRepeatTheSameCharactersAgainProbablyBecauseWeAreStillOnlyHalfWayDoneOrMaybeNotOrMaybeMassiveQueryThatNeverEndsAndExceedsTwoHundredBytesWhichIsTheSizeOfEntrySizeAndShouldThusBeTruncatedAndIamJustGoingToRepeatTheSameCharactersAgainProbablyBecauseWeAreStillOnlyHalfWayDoneOrMaybeNotOrMaybe"
	// JSON encodes each &, < and > as six bytes, so this matcher takes several
	// times entrySize bytes once encoded and has to be trimmed to fit.
	urlRegexQuery := `http_requests_total{path=~"` + strings.Repeat("/s?a=1&b=2<c>|", 80) + `"}`
	// Control characters expand the same way, most of them to six bytes, so
	// the trimming turns on the encoded length rather than on HTML escaping.
	controlCharQuery := "up{label=\"" + strings.Repeat("a\x01\x02\n", 200) + "\"}"
	queries := []string{
		"TestQuery",
		veryLongString,
		"",
		"SpecialCharQuery{host=\"2132132\", id=123123}",
		urlRegexQuery,
		controlCharQuery,
	}

	// Where the encoding decides the cut point, pin the shape of the entry
	// here and let the checks below assert the invariants the trimming is for:
	// the entry fits its slot and stays a prefix of the query.
	escapedQueryEntry := `^{"query":".+","timestamp_sec":\d+}\x00*,$`
	want := []string{
		`^{"query":"TestQuery","timestamp_sec":\d+}\x00*,$`,
		`^{"query":"` + trimStringByBytes(veryLongString, entrySize-40) + `","timestamp_sec":\d+}\x00*,$`,
		`^{"query":"","timestamp_sec":\d+}\x00*,$`,
		`^{"query":"SpecialCharQuery{host=\\"2132132\\", id=123123}","timestamp_sec":\d+}\x00*,$`,
		escapedQueryEntry,
		escapedQueryEntry,
	}

	// Check for inserts of queries.
	for i := range queries {
		start := 1 + i*entrySize
		end := start + entrySize

		queryLogger.Insert(context.Background(), queries[i])

		have := string(fileAsBytes[start:end])
		require.True(t, regexp.MustCompile(want[i]).MatchString(have),
			"Query not written correctly: %s", queries[i])

		// Whatever the query encodes to, the entry has to end inside its own
		// slot, or it overwrites the record of the query running in the next
		// one, and what it records has to stay a prefix of that query.
		entryJSON := strings.TrimRight(strings.TrimSuffix(have, ","), "\x00")
		require.LessOrEqual(t, len(entryJSON), maxEntryJSONSize,
			"Entry does not fit in its slot: %s", queries[i])

		var entry Entry
		require.NoError(t, json.Unmarshal([]byte(entryJSON), &entry))
		require.True(t, strings.HasPrefix(queries[i], entry.Query),
			"Logged query is not a prefix of: %s", queries[i])
	}

	// Check if all queries have been deleted.
	for i := range queries {
		queryLogger.Delete(1 + i*entrySize)
	}
	require.True(t, regexp.MustCompile(`^\x00+$`).Match(fileAsBytes[1:1+entrySize*len(queries)]),
		"All queries not deleted properly. Want only null bytes \\x00")
}

func TestIndexReuse(t *testing.T) {
	queryBytes := make([]byte, 1+3*entrySize)
	queryLogger := ActiveQueryTracker{
		mmappedFile:  queryBytes,
		logger:       nil,
		getNextIndex: make(chan int, 3),
	}

	queryLogger.generateIndices(3)
	queryLogger.Insert(context.Background(), "TestQuery1")
	queryLogger.Insert(context.Background(), "TestQuery2")
	queryLogger.Insert(context.Background(), "TestQuery3")

	queryLogger.Delete(1 + entrySize)
	queryLogger.Delete(1)
	newQuery2 := "ThisShouldBeInsertedAtIndex2"
	newQuery1 := "ThisShouldBeInsertedAtIndex1"
	queryLogger.Insert(context.Background(), newQuery2)
	queryLogger.Insert(context.Background(), newQuery1)

	want := []string{
		`^{"query":"ThisShouldBeInsertedAtIndex1","timestamp_sec":\d+}\x00*,$`,
		`^{"query":"ThisShouldBeInsertedAtIndex2","timestamp_sec":\d+}\x00*,$`,
		`^{"query":"TestQuery3","timestamp_sec":\d+}\x00*,$`,
	}

	// Check all bytes and verify new query was inserted at index 2
	for i := range 3 {
		start := 1 + i*entrySize
		end := start + entrySize

		have := queryBytes[start:end]
		require.True(t, regexp.MustCompile(want[i]).Match(have),
			"Index not reused properly.")
	}
}

func TestMMapFile(t *testing.T) {
	dir := t.TempDir()
	fpath := filepath.Join(dir, "mmappedFile")
	const data = "ab"

	fileAsBytes, closer, err := getMMappedFile(fpath, 2, nil)
	require.NoError(t, err)
	copy(fileAsBytes, data)
	require.NoError(t, closer.Close())

	f, err := os.Open(fpath)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = f.Close()
	})

	bytes := make([]byte, 4)
	n, err := f.Read(bytes)
	require.NoError(t, err, "Unexpected error while reading file.")
	require.Equal(t, 2, n)
	require.Equal(t, []byte(data), bytes[:2], "Mmap failed")
}

func TestAllocateQueryLogFile(t *testing.T) {
	writer := &queryLogWriter{}
	require.NoError(t, allocateQueryLogFile(writer, 100_000))
	require.Equal(t, 100_000, writer.written)
}

func TestAllocateQueryLogFileReturnsWriteErrors(t *testing.T) {
	require.ErrorIs(t, allocateQueryLogFile(&queryLogWriter{err: os.ErrPermission}, 1), os.ErrPermission)
	require.ErrorIs(t, allocateQueryLogFile(&shortQueryLogWriter{}, 1), io.ErrShortWrite)
}

func TestAllocateQueryLogFileReturnsSyncError(t *testing.T) {
	require.ErrorIs(t, allocateQueryLogFile(&syncErrorQueryLogWriter{syncErr: os.ErrPermission}, 1), os.ErrPermission)
}

func TestNewActiveQueryTrackerReturnsError(t *testing.T) {
	localStoragePath := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(localStoragePath, nil, 0o666))

	logger := slog.New(slog.DiscardHandler)
	queryLogger, err := NewActiveQueryTracker(localStoragePath, 1, logger)
	require.Error(t, err)
	require.Nil(t, queryLogger)
}

func TestTrimStringByBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		input    string
		size     int
		expected string
	}{
		{
			name:     "normal ASCII string",
			input:    "hello",
			size:     3,
			expected: "hel",
		},
		{
			name:     "no trimming needed",
			input:    "hi",
			size:     10,
			expected: "hi",
		},
		{
			name:     "UTF-8 multibyte character boundary",
			input:    "日本", // 6 bytes (3 bytes per character)
			size:     4,
			expected: "日", // trims back to complete character boundary
		},
		{
			name:     "invalid UTF-8 continuation-only bytes",
			input:    string([]byte{0x80, 0x81, 0x82, 0x83, 0x84}), // only continuation bytes
			size:     4,
			expected: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotPanics(t, func() {
				result := trimStringByBytes(tc.input, tc.size)
				require.Equal(t, tc.expected, result)
			})
		})
	}
}

func TestParseBrokenJSON(t *testing.T) {
	for _, tc := range []struct {
		b []byte

		ok  bool
		out string
	}{
		{
			b: []byte(""),
		},
		{
			b: []byte("\x00\x00"),
		},
		{
			b: []byte("\x00[\x00"),
		},
		{
			b:   []byte("\x00[]\x00"),
			ok:  true,
			out: "[]",
		},
		{
			b:   []byte("[\"up == 0\",\"rate(http_requests[2w]\"]\x00\x00\x00"),
			ok:  true,
			out: "[\"up == 0\",\"rate(http_requests[2w]\"]",
		},
	} {
		t.Run("", func(t *testing.T) {
			out, ok := parseBrokenJSON(tc.b)
			require.Equal(t, tc.ok, ok)
			if ok {
				require.Equal(t, tc.out, out)
			}
		})
	}
}
