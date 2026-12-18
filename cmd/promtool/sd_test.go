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
	"encoding/json"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestSDCheckResult(t *testing.T) {
	t.Parallel()
	targetGroups := []*targetgroup.Group{{
		Targets: []model.LabelSet{
			map[model.LabelName]model.LabelValue{"__address__": "localhost:8080", "foo": "bar"},
		},
	}}

	reg, err := relabel.NewRegexp("(.*)")
	require.NoError(t, err)

	scrapeConfig := &config.ScrapeConfig{
		ScrapeInterval: model.Duration(1 * time.Minute),
		ScrapeTimeout:  model.Duration(10 * time.Second),
		RelabelConfigs: []*relabel.Config{{
			SourceLabels:         model.LabelNames{"foo"},
			Action:               relabel.Replace,
			TargetLabel:          "newfoo",
			Regex:                reg,
			Replacement:          "$1",
			NameValidationScheme: model.UTF8Validation,
		}},
	}

	expectedSDCheckResult := []sdCheckResult{
		{
			DiscoveredLabels: labels.FromStrings(
				"__address__", "localhost:8080",
				"__always_scrape_classic_histograms__", "false",
				"__convert_classic_histograms_to_nhcb__", "false",
				"__scrape_interval__", "1m",
				"__scrape_native_histograms__", "false",
				"__scrape_timeout__", "10s",
				"foo", "bar",
			),
			Labels: labels.FromStrings(
				"__address__", "localhost:8080",
				"__always_scrape_classic_histograms__", "false",
				"__convert_classic_histograms_to_nhcb__", "false",
				"__scrape_interval__", "1m",
				"__scrape_native_histograms__", "false",
				"__scrape_timeout__", "10s",
				"foo", "bar",
				"instance", "localhost:8080",
				"newfoo", "bar",
			),
			Error: "",
		},
	}

	testutil.RequireEqual(t, expectedSDCheckResult, getSDCheckResult(targetGroups, scrapeConfig))
}

func TestSDCheckResultRelabelError(t *testing.T) {
	t.Parallel()
	targetGroups := []*targetgroup.Group{{
		Targets: []model.LabelSet{
			map[model.LabelName]model.LabelValue{"__address__": "host-a:9100"},
			map[model.LabelName]model.LabelValue{"__address__": "host-b:9100"},
		},
	}}

	reg, err := relabel.NewRegexp("(.*)")
	require.NoError(t, err)

	scrapeConfig := &config.ScrapeConfig{
		ScrapeInterval: model.Duration(1 * time.Minute),
		ScrapeTimeout:  model.Duration(10 * time.Second),
		RelabelConfigs: []*relabel.Config{{
			SourceLabels:         model.LabelNames{"__address__"},
			Action:               relabel.Replace,
			TargetLabel:          "__address__",
			Regex:                reg,
			Replacement:          "",
			NameValidationScheme: model.UTF8Validation,
		}},
	}

	results := getSDCheckResult(targetGroups, scrapeConfig)
	require.Len(t, results, 2)
	for _, r := range results {
		require.Equal(t, "no address", r.Error)
	}

	encoded, err := json.Marshal(results)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"error":"no address"`)
	require.NotContains(t, string(encoded), `"error":{}`)
}
