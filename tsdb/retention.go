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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"

	"github.com/oklog/ulid/v2"
	"github.com/prometheus/common/promslog"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/fileutil"
	"github.com/prometheus/prometheus/tsdb/tsdbutil"
)

// RetentionOverride sets a retention duration for the series matching Matchers.
type RetentionOverride struct {
	// Matchers select the series the override applies to.
	Matchers []*labels.Matcher
	// Duration to keep the matching series for. It must be positive and use the
	// same unit as the block timestamps, typically milliseconds.
	Duration int64
}

// DropExpiredSeries writes a copy of the block to dest without the series whose
// retention override has expired. An override expires once the whole block is
// at least its Duration older than now, so the shortest matching override wins.
//
// It returns false if the block contains no expired series, in which case
// nothing is written. Otherwise, it returns the ULIDs of the blocks written,
// which are none if all series expired, and the caller should delete the block.
// The expired series are also tombstoned in the block itself.
func (pb *Block) DropExpiredSeries(ctx context.Context, dest string, c Compactor, now int64, overrides []RetentionOverride) ([]ulid.ULID, bool, error) {
	meta := pb.Meta()
	expired := false
	for _, o := range overrides {
		if now-meta.MaxTime < o.Duration {
			continue
		}
		ok, err := pb.hasSeries(ctx, o.Matchers)
		if err != nil {
			return nil, false, fmt.Errorf("select expired series: %w", err)
		}
		if !ok {
			continue
		}
		if err := pb.Delete(ctx, meta.MinTime, meta.MaxTime, o.Matchers...); err != nil {
			return nil, false, fmt.Errorf("delete expired series: %w", err)
		}
		expired = true
	}
	if !expired {
		return nil, false, nil
	}
	return pb.CleanTombstones(dest, c)
}

// hasSeries returns whether the block contains any series matching ms.
func (pb *Block) hasSeries(ctx context.Context, ms []*labels.Matcher) (bool, error) {
	ir, err := pb.Index()
	if err != nil {
		return false, err
	}
	defer ir.Close()

	p, err := PostingsForMatchers(ctx, ir, ms...)
	if err != nil {
		return false, err
	}
	return p.Next(), p.Err()
}

// ApplyRetentionOverrides drops expired series, as defined by
// Block.DropExpiredSeries, from the blocks in dir that are entirely within
// [mint, maxt]. Like time-based retention, it measures the age of a block from
// the MaxTime of the newest block in dir. Affected blocks are replaced one at a
// time. The WAL and the head chunks are not modified.
// Obsolete blocks left behind by an interrupted replacement are deleted.
//
// It locks dir, and fails if a running Prometheus holds the lock.
func ApplyRetentionOverrides(ctx context.Context, l *slog.Logger, dir string, mint, maxt int64, overrides []RetentionOverride) (err error) {
	if l == nil {
		l = promslog.NewNopLogger()
	}

	// Locking would create a missing directory.
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("opening the db dir: %w", err)
	}
	locker, err := tsdbutil.NewDirLocker(dir, "tsdb", l, nil)
	if err != nil {
		return err
	}
	if err := locker.Lock(); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, locker.Release())
	}()

	metas, err := readableBlockMetas(l, dir)
	if err != nil {
		return err
	}
	newest := int64(math.MinInt64)
	replaced := make(map[ulid.ULID]struct{})
	for _, meta := range metas {
		newest = max(newest, meta.MaxTime)
		for _, p := range meta.Compaction.Parents {
			replaced[p.ULID] = struct{}{}
		}
	}
	// Like Prometheus on startup, delete the blocks left behind by a process that
	// crashed after replacing them. They are only known to be obsolete as long as
	// their replacement exists, and would become live again once it is rewritten.
	for id := range replaced {
		if err := deleteBlockDir(filepath.Join(dir, id.String())); err != nil {
			return fmt.Errorf("delete obsolete block %s: %w", id, err)
		}
	}

	// The compactor only rewrites single blocks, so the range is irrelevant.
	compactor, err := NewLeveledCompactorWithOptions(ctx, nil, l, []int64{DefaultBlockDuration}, nil, LeveledCompactorOptions{})
	if err != nil {
		return fmt.Errorf("create compactor: %w", err)
	}
	for _, meta := range metas {
		if _, ok := replaced[meta.ULID]; ok || meta.Compaction.Deletable || meta.MinTime < mint || meta.MaxTime > maxt {
			continue
		}
		if err := replaceBlockWithoutExpiredSeries(ctx, l, filepath.Join(dir, meta.ULID.String()), compactor, newest, overrides); err != nil {
			return fmt.Errorf("apply retention overrides to block %s: %w", meta.ULID, err)
		}
	}
	return nil
}

// readableBlockMetas returns the metadata of the blocks in dir. It fails if a
// block that has not been replaced by another one is corrupted.
func readableBlockMetas(l *slog.Logger, dir string) (metas []BlockMeta, err error) {
	db, err := OpenDBReadOnly(dir, "", l)
	if err != nil {
		return nil, err
	}
	defer func() {
		err = errors.Join(err, db.Close())
	}()
	blocks, err := db.Blocks()
	if err != nil {
		return nil, err
	}
	for _, b := range blocks {
		metas = append(metas, b.Meta())
	}
	return metas, nil
}

// deleteBlockDir deletes blockDir if it exists. It renames the directory first
// to not leave a partial block behind if the process crashes during deletion.
func deleteBlockDir(blockDir string) error {
	tmp := blockDir + tmpForDeletionBlockDirSuffix
	if err := fileutil.Replace(blockDir, tmp); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return os.RemoveAll(tmp)
}

// replaceBlockWithoutExpiredSeries replaces the block in blockDir with a copy
// without its expired series, if it has any.
func replaceBlockWithoutExpiredSeries(ctx context.Context, l *slog.Logger, blockDir string, c Compactor, now int64, overrides []RetentionOverride) error {
	b, err := OpenBlock(l, blockDir, nil, DefaultPostingsDecoderFactory)
	if err != nil {
		return err
	}
	uids, dropped, err := b.DropExpiredSeries(ctx, filepath.Dir(blockDir), c, now, overrides)
	// The block must be closed before it can be deleted on Windows.
	if err := errors.Join(err, b.Close()); err != nil {
		return err
	}
	if !dropped {
		return nil
	}

	if err := deleteBlockDir(blockDir); err != nil {
		return err
	}
	l.Info("Dropped expired series from block", "block", b.Meta().ULID, "replaced_by", uids)
	return nil
}
