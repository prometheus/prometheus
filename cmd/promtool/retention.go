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
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/tsdb"
)

// retentionConfig is the content of the config file of the apply-retention command.
type retentionConfig struct {
	Overrides []retentionOverride `yaml:"overrides"`
}

// retentionOverride sets a retention time for the series matching a selector.
type retentionOverride struct {
	Selector string         `yaml:"selector"`
	Time     model.Duration `yaml:"time"`
}

// loadRetentionOverrides reads and validates the retention overrides in a config file.
func loadRetentionOverrides(filename string, p parser.Parser) ([]tsdb.RetentionOverride, error) {
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var cfg retentionConfig
	if err := yaml.UnmarshalStrict(content, &cfg); err != nil {
		return nil, fmt.Errorf("parse retention config %s: %w", filename, err)
	}

	overrides := make([]tsdb.RetentionOverride, 0, len(cfg.Overrides))
	for _, o := range cfg.Overrides {
		matchers, err := p.ParseMetricSelector(o.Selector)
		if err != nil {
			return nil, fmt.Errorf("invalid selector %q in retention config: %w", o.Selector, err)
		}
		// As in PromQL, require a non-empty matcher to not select all series by accident.
		if !slices.ContainsFunc(matchers, func(m *labels.Matcher) bool { return !m.Matches("") }) {
			return nil, fmt.Errorf("selector %q in retention config must contain at least one non-empty matcher", o.Selector)
		}
		if o.Time <= 0 {
			return nil, fmt.Errorf("retention time for selector %q must be greater than 0", o.Selector)
		}
		overrides = append(overrides, tsdb.RetentionOverride{
			Matchers: matchers,
			Duration: time.Duration(o.Time).Milliseconds(),
		})
	}
	return overrides, nil
}

// applyRetention drops the series expired according to the overrides in
// configFile from the blocks in dbDir that are within [mint, maxt].
func applyRetention(ctx context.Context, dbDir, configFile string, mint, maxt int64, p parser.Parser) error {
	overrides, err := loadRetentionOverrides(configFile, p)
	if err != nil {
		return err
	}
	return tsdb.ApplyRetentionOverrides(ctx, logger, dbDir, mint, maxt, overrides)
}
