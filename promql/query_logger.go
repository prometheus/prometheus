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
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/edsrzf/mmap-go"
)

type ActiveQueryTracker struct {
	mmappedFile   []byte
	getNextIndex  chan int
	logger        *slog.Logger
	closer        io.Closer
	maxConcurrent int
}

var _ io.Closer = &ActiveQueryTracker{}

type Entry struct {
	Query     string `json:"query"`
	Timestamp int64  `json:"timestamp_sec"`
}

const (
	entrySize int = 1000
	// maxEntryJSONSize is the space an entry has inside its entrySize slot,
	// leaving the last byte for the separator Insert appends.
	maxEntryJSONSize int = entrySize - 1
	// minEntryJSONSize is the smallest JSON an entry can take: the field
	// names and the punctuation, plus one digit of timestamp.
	minEntryJSONSize int = len(`{"query":"","timestamp_sec":0}`)
)

func parseBrokenJSON(brokenJSON []byte) (string, bool) {
	queries := strings.ReplaceAll(string(brokenJSON), "\x00", "")
	if queries != "" {
		queries = queries[:len(queries)-1] + "]"
	}

	// Conditional because of implementation detail: len() = 1 implies file consisted of a single char: '['.
	if len(queries) <= 1 {
		return "[]", false
	}

	return queries, true
}

type syncWriter interface {
	io.Writer
	Sync() error
}

func allocateQueryLogFile(file syncWriter, filesize int) error {
	zeroes := make([]byte, min(filesize, 32*1024))
	remaining := filesize
	for remaining > 0 {
		writeBytes := zeroes
		if remaining < len(writeBytes) {
			writeBytes = writeBytes[:remaining]
		}
		n, err := file.Write(writeBytes)
		if err != nil {
			return err
		}
		if n != len(writeBytes) {
			return io.ErrShortWrite
		}
		remaining -= n
	}
	return file.Sync()
}

func logUnfinishedQueries(filename string, filesize int, logger *slog.Logger) {
	if _, err := os.Stat(filename); err == nil {
		fd, err := os.Open(filename)
		if err != nil {
			logger.Error("Failed to open query log file", "err", err)
			return
		}
		defer fd.Close()

		brokenJSON := make([]byte, filesize)
		_, err = fd.Read(brokenJSON)
		if err != nil {
			logger.Error("Failed to read query log file", "err", err)
			return
		}

		queries, queriesExist := parseBrokenJSON(brokenJSON)
		if !queriesExist {
			return
		}
		logger.Info("These queries didn't finish in prometheus' last run:", "queries", queries)
	}
}

type mmappedFile struct {
	f io.Closer
	m mmap.MMap
}

func (f *mmappedFile) Close() error {
	err := f.m.Unmap()
	if err != nil {
		err = fmt.Errorf("mmappedFile: unmapping: %w", err)
	}
	if fErr := f.f.Close(); fErr != nil {
		return errors.Join(fmt.Errorf("close mmappedFile.f: %w", fErr), err)
	}

	return err
}

func getMMappedFile(filename string, filesize int, logger *slog.Logger) ([]byte, io.Closer, error) {
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o666)
	if err != nil {
		absPath, pathErr := filepath.Abs(filename)
		if pathErr != nil {
			absPath = filename
		}
		logger.Error("Error opening query log file", "file", absPath, "err", err)
		return nil, nil, err
	}

	if err := allocateQueryLogFile(file, filesize); err != nil {
		file.Close()
		logger.Error("Error allocating query log file.", "filesize", filesize, "err", err)
		return nil, nil, err
	}

	fileAsBytes, err := mmap.Map(file, mmap.RDWR, 0)
	if err != nil {
		file.Close()
		logger.Error("Failed to mmap", "file", filename, "Attempted size", filesize, "err", err)
		return nil, nil, err
	}

	return fileAsBytes, &mmappedFile{f: file, m: fileAsBytes}, err
}

func NewActiveQueryTracker(localStoragePath string, maxConcurrent int, logger *slog.Logger) (*ActiveQueryTracker, error) {
	err := os.MkdirAll(localStoragePath, 0o777)
	if err != nil {
		logger.Error("Failed to create directory for logging active queries", "err", err)
		return nil, fmt.Errorf("create active query log directory: %w", err)
	}

	filename, filesize := filepath.Join(localStoragePath, "queries.active"), 1+maxConcurrent*entrySize
	logUnfinishedQueries(filename, filesize, logger)

	fileAsBytes, closer, err := getMMappedFile(filename, filesize, logger)
	if err != nil {
		return nil, fmt.Errorf("create mmap-ed active query log: %w", err)
	}

	copy(fileAsBytes, "[")
	activeQueryTracker := ActiveQueryTracker{
		mmappedFile:   fileAsBytes,
		closer:        closer,
		getNextIndex:  make(chan int, maxConcurrent),
		logger:        logger,
		maxConcurrent: maxConcurrent,
	}

	activeQueryTracker.generateIndices(maxConcurrent)

	return &activeQueryTracker, nil
}

func trimStringByBytes(str string, size int) string {
	bytesStr := []byte(str)

	trimIndex := len(bytesStr)
	if size < len(bytesStr) {
		for size > 0 && !utf8.RuneStart(bytesStr[size]) {
			size--
		}
		trimIndex = size
	}

	return string(bytesStr[:trimIndex])
}

func _newJSONEntry(query string, timestamp int64, logger *slog.Logger) []byte {
	entry := Entry{query, timestamp}
	jsonEntry, err := json.Marshal(entry)
	if err != nil {
		logger.Error("Cannot create json of query", "query", query)
		return []byte{}
	}

	return jsonEntry
}

// newJSONEntry returns the JSON of query, trimmed so that it fits in the
// maxEntryJSONSize bytes an entry has in the mmapped file.
func newJSONEntry(query string, logger *slog.Logger) []byte {
	timestamp := time.Now().Unix()
	// The JSON of a query is never shorter than the query itself, so a query
	// longer than the room an entry has cannot fit however it encodes. Bound
	// what gets encoded by that, so neither the encoding here nor the search
	// below ever works on the whole of a very large query.
	maxQueryBytes := maxEntryJSONSize - minEntryJSONSize
	if len(query) <= maxQueryBytes {
		jsonEntry := _newJSONEntry(query, timestamp, logger)
		if len(jsonEntry) <= maxEntryJSONSize {
			return jsonEntry
		}
	}

	// JSON escaping turns one byte of the query into up to six, so the entry
	// has to be measured once encoded. Binary search the longest prefix of
	// the query whose entry still fits, starting from the bound above so that
	// no probe encodes more than one entry's worth of query.
	lo, hi := 0, min(len(query), maxQueryBytes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if len(_newJSONEntry(trimStringByBytes(query, mid), timestamp, logger)) <= maxEntryJSONSize {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return _newJSONEntry(trimStringByBytes(query, lo), timestamp, logger)
}

func (tracker ActiveQueryTracker) generateIndices(maxConcurrent int) {
	for i := range maxConcurrent {
		tracker.getNextIndex <- 1 + (i * entrySize)
	}
}

func (tracker ActiveQueryTracker) GetMaxConcurrent() int {
	return tracker.maxConcurrent
}

func (tracker ActiveQueryTracker) Delete(insertIndex int) {
	copy(tracker.mmappedFile[insertIndex:], strings.Repeat("\x00", entrySize))
	tracker.getNextIndex <- insertIndex
}

func (tracker ActiveQueryTracker) Insert(ctx context.Context, query string) (int, error) {
	select {
	case i := <-tracker.getNextIndex:
		fileBytes := tracker.mmappedFile
		entry := newJSONEntry(query, tracker.logger)
		start, end := i, i+entrySize

		// newJSONEntry keeps the entry within maxEntryJSONSize, so the slot
		// bound here only backs that up: a longer entry would be truncated
		// into broken JSON rather than overwrite the next query's record.
		copy(fileBytes[start:end-1], entry)
		copy(fileBytes[end-1:], ",")
		return i, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// Close closes tracker.
func (tracker *ActiveQueryTracker) Close() error {
	if tracker == nil || tracker.closer == nil {
		return nil
	}
	if err := tracker.closer.Close(); err != nil {
		return fmt.Errorf("close ActiveQueryTracker.closer: %w", err)
	}
	return nil
}
