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
			Error: nil,
		},
	}

	testutil.RequireEqual(t, expectedSDCheckResult, getSDCheckResult(targetGroups, scrapeConfig))
}

func TestSDCheckResultsInSourceOrder(t *testing.T) {
	t.Parallel()

	scrapeConfig := &config.ScrapeConfig{
		ScrapeInterval: model.Duration(1 * time.Minute),
		ScrapeTimeout:  model.Duration(10 * time.Second),
	}

	groups := map[string][]*targetgroup.Group{
		"z-source": {{Source: "z-source", Targets: []model.LabelSet{{"__address__": "z:9090"}}}},
		"a-source": {{Source: "a-source", Targets: []model.LabelSet{{"__address__": "a:9090"}}}},
		"m-source": {{Source: "m-source", Targets: []model.LabelSet{{"__address__": "m:9090"}}}},
	}

	want := []string{"a:9090", "m:9090", "z:9090"}
	for range 20 {
		results := sdCheckResultsInSourceOrder(groups, scrapeConfig)
		got := make([]string, 0, len(results))
		for _, r := range results {
			got = append(got, r.Labels.Get("__address__"))
		}
		require.Equal(t, want, got)
	}
}

func TestSDCheckResultsWithinSourceOrder(t *testing.T) {
	t.Parallel()

	scrapeConfig := &config.ScrapeConfig{
		ScrapeInterval: model.Duration(1 * time.Minute),
		ScrapeTimeout:  model.Duration(10 * time.Second),
	}

	groupA := &targetgroup.Group{
		Source:  "same-source",
		Targets: []model.LabelSet{{"__address__": "host-a:9100"}},
	}
	groupB := &targetgroup.Group{
		Source:  "same-source",
		Targets: []model.LabelSet{{"__address__": "host-b:9200"}},
	}

	addresses := func(groups []*targetgroup.Group) []string {
		results := sdCheckResultsInSourceOrder(map[string][]*targetgroup.Group{"same-source": groups}, scrapeConfig)
		got := make([]string, 0, len(results))
		for _, r := range results {
			got = append(got, r.Labels.Get("__address__"))
		}
		return got
	}

	forward := addresses([]*targetgroup.Group{groupA, groupB})
	reversed := addresses([]*targetgroup.Group{groupB, groupA})

	require.Equal(t, []string{"host-a:9100", "host-b:9200"}, forward)
	require.Equal(t, forward, reversed)
}

func TestSDCheckResultsEqualLabelsOrder(t *testing.T) {
	t.Parallel()

	dropAll, err := relabel.NewRegexp("(.+)")
	require.NoError(t, err)

	scrapeConfig := &config.ScrapeConfig{
		ScrapeInterval: model.Duration(1 * time.Minute),
		ScrapeTimeout:  model.Duration(10 * time.Second),
		RelabelConfigs: []*relabel.Config{{
			SourceLabels:         model.LabelNames{"__address__"},
			Action:               relabel.Drop,
			Regex:                dropAll,
			NameValidationScheme: model.UTF8Validation,
		}},
	}

	groupA := &targetgroup.Group{
		Source:  "same-source",
		Targets: []model.LabelSet{{"__address__": "host-a:9100"}},
	}
	groupB := &targetgroup.Group{
		Source:  "same-source",
		Targets: []model.LabelSet{{"__address__": "host-b:9200"}},
	}

	discoveredAddresses := func(groups []*targetgroup.Group) []string {
		results := sdCheckResultsInSourceOrder(map[string][]*targetgroup.Group{"same-source": groups}, scrapeConfig)
		got := make([]string, 0, len(results))
		for _, r := range results {
			require.Empty(t, r.Labels)
			got = append(got, r.DiscoveredLabels.Get("__address__"))
		}
		return got
	}

	forward := discoveredAddresses([]*targetgroup.Group{groupA, groupB})
	reversed := discoveredAddresses([]*targetgroup.Group{groupB, groupA})

	require.Equal(t, []string{"host-a:9100", "host-b:9200"}, forward)
	require.Equal(t, forward, reversed)
}
