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

func TestLatestTargetGroupSnapshot(t *testing.T) {
	snapshot := newSDTargetGroupSnapshot()

	first := &targetgroup.Group{
		Source: "service-a",
		Targets: []model.LabelSet{
			{"__address__": "localhost:8080"},
		},
	}

	updated := &targetgroup.Group{
		Source: "service-a",
		Targets: []model.LabelSet{
			{"__address__": "localhost:9090"},
		},
	}

	other := &targetgroup.Group{
		Source: "service-a",
		Targets: []model.LabelSet{
			{"__address__": "localhost:7070"},
		},
	}

	snapshot.Update(0, []*targetgroup.Group{first})
	snapshot.Update(0, []*targetgroup.Group{updated})

	require.Equal(t, []*targetgroup.Group{updated}, snapshot.Groups())

	snapshot.Update(1, []*targetgroup.Group{other})

	require.ElementsMatch(t,
		[]*targetgroup.Group{updated, other},
		snapshot.Groups(),
	)

	snapshot.Update(0, []*targetgroup.Group{
		{Source: "service-a"},
	})

	require.Equal(t, []*targetgroup.Group{other}, snapshot.Groups())
}

func TestLatestTargetGroupSnapshotOrdering(t *testing.T) {
	snapshot := newSDTargetGroupSnapshot()

	groupZ := &targetgroup.Group{
		Source:  "z",
		Targets: []model.LabelSet{{"__address__": "localhost:9003"}},
	}
	groupA2 := &targetgroup.Group{
		Source:  "a",
		Targets: []model.LabelSet{{"__address__": "localhost:9002"}},
	}
	groupB := &targetgroup.Group{
		Source:  "b",
		Targets: []model.LabelSet{{"__address__": "localhost:9001"}},
	}
	groupA1 := &targetgroup.Group{
		Source:  "a",
		Targets: []model.LabelSet{{"__address__": "localhost:9000"}},
	}

	snapshot.Update(2, []*targetgroup.Group{groupZ, groupA2})
	snapshot.Update(1, []*targetgroup.Group{groupB, groupA1})

	require.Equal(t,
		[]*targetgroup.Group{groupA1, groupB, groupA2, groupZ},
		snapshot.Groups(),
	)
}
