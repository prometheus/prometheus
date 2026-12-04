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

package http

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/discovery/targetgroup"
)

const diskCacheVersion = 1

type diskCache struct {
	Version      int              `json:"version"`
	URL          string           `json:"url"`
	UpdatedAt    time.Time        `json:"updated_at"`
	ETag         string           `json:"etag,omitempty"`
	LastModified string           `json:"last_modified,omitempty"`
	Groups       []diskCacheGroup `json:"groups"`
}

type diskCacheGroup struct {
	Source  string           `json:"source"`
	Labels  model.LabelSet   `json:"labels,omitempty"`
	Targets []model.LabelSet `json:"targets,omitempty"`
}

func (d *Discovery) loadCache(now time.Time) []*targetgroup.Group {
	if d.cacheFile == "" {
		return nil
	}

	b, err := os.ReadFile(d.cacheFile)
	if err != nil {
		if !os.IsNotExist(err) {
			d.logger.Warn("Unable to read HTTP SD cache file", "file", d.cacheFile, "err", err)
		}
		return nil
	}

	var c diskCache
	if err := json.Unmarshal(b, &c); err != nil {
		d.logger.Warn("Ignoring invalid HTTP SD cache file", "file", d.cacheFile, "err", err)
		return nil
	}
	if c.Version != diskCacheVersion {
		d.logger.Warn("Ignoring HTTP SD cache file with unsupported version", "file", d.cacheFile, "version", c.Version)
		return nil
	}
	if c.URL != d.url {
		d.logger.Warn("Ignoring HTTP SD cache file for different URL", "file", d.cacheFile, "cached_url", c.URL)
		return nil
	}
	if d.maxStaleDuration > 0 && !c.UpdatedAt.IsZero() && now.Sub(c.UpdatedAt) > d.maxStaleDuration {
		d.logger.Info("Ignoring expired HTTP SD cache file", "file", d.cacheFile, "age", now.Sub(c.UpdatedAt))
		return nil
	}

	tgs := make([]*targetgroup.Group, 0, len(c.Groups))
	d.activeGroups = make(map[string]*targetgroup.Group, len(c.Groups))
	maxV1Idx := -1
	v1Prefix := d.url + ":"
	for _, g := range c.Groups {
		if g.Source == "" {
			continue
		}
		tg := &targetgroup.Group{
			Source:  g.Source,
			Labels:  maps.Clone(g.Labels),
			Targets: make([]model.LabelSet, len(g.Targets)),
		}
		for i, t := range g.Targets {
			tg.Targets[i] = maps.Clone(t)
		}
		if len(tg.Targets) > 0 {
			d.activeGroups[tg.Source] = tg
			tgs = append(tgs, tg)
			if rest, ok := strings.CutPrefix(tg.Source, v1Prefix); ok {
				if idx, err := strconv.Atoi(rest); err == nil && idx > maxV1Idx {
					maxV1Idx = idx
				}
			}
		}
	}
	d.tgLastLength = maxV1Idx + 1
	d.etag = c.ETag
	d.lastModified = c.LastModified
	d.lastSuccess = c.UpdatedAt

	return tgs
}

func (d *Discovery) saveCache(now time.Time) {
	if d.cacheFile == "" {
		return
	}

	sources := make([]string, 0, len(d.activeGroups))
	for src := range d.activeGroups {
		sources = append(sources, src)
	}
	slices.Sort(sources)

	groups := make([]diskCacheGroup, 0, len(sources))
	for _, src := range sources {
		tg := d.activeGroups[src]
		if tg == nil || len(tg.Targets) == 0 {
			continue
		}
		groups = append(groups, diskCacheGroup{
			Source:  tg.Source,
			Labels:  tg.Labels,
			Targets: tg.Targets,
		})
	}

	payload := diskCache{
		Version:      diskCacheVersion,
		URL:          d.url,
		UpdatedAt:    now.UTC(),
		ETag:         d.etag,
		LastModified: d.lastModified,
		Groups:       groups,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		d.logger.Warn("Unable to marshal HTTP SD cache", "file", d.cacheFile, "err", err)
		return
	}

	if err := writeFileAtomic(d.cacheFile, data); err != nil {
		d.logger.Warn("Unable to write HTTP SD cache file", "file", d.cacheFile, "err", err)
	}
}

func (d *Discovery) removeCache() {
	if d.cacheFile == "" {
		return
	}
	if err := os.Remove(d.cacheFile); err != nil && !os.IsNotExist(err) {
		d.logger.Warn("Unable to remove expired HTTP SD cache file", "file", d.cacheFile, "err", err)
	}
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".http-sd-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename cache file: %w", err)
	}
	cleanup = false
	return nil
}
