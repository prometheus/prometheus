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
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promslog"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/scrape"
)

type sdCheckResult struct {
	DiscoveredLabels labels.Labels `json:"discoveredLabels"`
	Labels           labels.Labels `json:"labels"`
	Error            error         `json:"error,omitempty"`
}

// CheckSD performs service discovery for the given job name and reports the results.
func CheckSD(sdConfigFiles, sdJobName string, sdTimeout time.Duration, _ prometheus.Registerer, snapshotLatest bool) int {
	logger := promslog.New(&promslog.Config{})

	cfg, err := config.LoadFile(sdConfigFiles, false, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot load config", err)
		return failureExitCode
	}

	var scrapeConfig *config.ScrapeConfig
	scfgs, err := cfg.GetScrapeConfigs()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot load scrape configs", err)
		return failureExitCode
	}

	jobs := []string{}
	jobMatched := false
	for _, v := range scfgs {
		jobs = append(jobs, v.JobName)
		if v.JobName == sdJobName {
			jobMatched = true
			scrapeConfig = v
			break
		}
	}

	if !jobMatched {
		fmt.Fprintf(os.Stderr, "Job %s not found. Select one of:\n", sdJobName)
		for _, job := range jobs {
			fmt.Fprintf(os.Stderr, "\t%s\n", job)
		}
		return failureExitCode
	}

	targetGroupChan := make(chan []*targetgroup.Group)
	ctx, cancel := context.WithTimeout(context.Background(), sdTimeout)
	defer cancel()

	type discoveryUpdate struct {
		discovererID int
		groups       []*targetgroup.Group
	}

	var updates chan discoveryUpdate
	var snapshot *sdTargetGroupSnapshot

	if snapshotLatest {
		updates = make(chan discoveryUpdate)
		snapshot = newSDTargetGroupSnapshot()
	}

	for discovererID, cfg := range scrapeConfig.ServiceDiscoveryConfigs {
		reg := prometheus.NewRegistry()
		refreshMetrics := discovery.NewRefreshMetrics(reg)
		metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)

		if err := metrics.Register(); err != nil {
			fmt.Fprintln(os.Stderr, "Could not register service discovery metrics", err)
			return failureExitCode
		}

		d, err := cfg.NewDiscoverer(discovery.DiscovererOptions{
			Logger:  logger,
			Metrics: metrics,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "Could not create new discoverer", err)
			return failureExitCode
		}

		if snapshotLatest {
			discovererChan := make(chan []*targetgroup.Group)

			go func() {
				d.Run(ctx, discovererChan)
				metrics.Unregister()
				refreshMetrics.Unregister()
			}()

			go func(id int) {
				for {
					select {
					case groups, ok := <-discovererChan:
						if !ok {
							return
						}
						select {
						case updates <- discoveryUpdate{id, groups}:
						case <-ctx.Done():
							return
						}
					case <-ctx.Done():
						return
					}
				}
			}(discovererID)
		} else {
			go func() {
				d.Run(ctx, targetGroupChan)
				metrics.Unregister()
				refreshMetrics.Unregister()
			}()
		}
	}

	sdCheckResults := make(map[string][]*targetgroup.Group)

outerLoop:
	for {
		select {
		case update := <-updates:
			snapshot.Update(update.discovererID, update.groups)

		case targetGroups := <-targetGroupChan:
			if !snapshotLatest {
				for _, tg := range targetGroups {
					sdCheckResults[tg.Source] = append(
						sdCheckResults[tg.Source], tg,
					)
				}
			}

		case <-ctx.Done():
			break outerLoop
		}
	}

	results := []sdCheckResult{}

	if snapshotLatest {
		results = append(
			results,
			getSDCheckResult(snapshot.Groups(), scrapeConfig)...,
		)
	} else {
		for _, tgs := range sdCheckResults {
			results = append(
				results,
				getSDCheckResult(tgs, scrapeConfig)...,
			)
		}
	}
	res, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not marshal result json: %s", err)
		return failureExitCode
	}

	fmt.Printf("%s", res)
	return successExitCode
}

func getSDCheckResult(targetGroups []*targetgroup.Group, scrapeConfig *config.ScrapeConfig) []sdCheckResult {
	sdCheckResults := []sdCheckResult{}
	lb := labels.NewBuilder(labels.EmptyLabels())
	for _, targetGroup := range targetGroups {
		for _, target := range targetGroup.Targets {
			lb.Reset(labels.EmptyLabels())

			for name, value := range target {
				lb.Set(string(name), string(value))
			}

			for name, value := range targetGroup.Labels {
				if _, ok := target[name]; !ok {
					lb.Set(string(name), string(value))
				}
			}

			scrape.PopulateDiscoveredLabels(lb, scrapeConfig, target, targetGroup.Labels)
			orig := lb.Labels()
			res, err := scrape.PopulateLabels(lb, scrapeConfig, target, targetGroup.Labels)
			result := sdCheckResult{
				DiscoveredLabels: orig,
				Labels:           res,
				Error:            err,
			}

			duplicateRes := false
			for _, sdCheckRes := range sdCheckResults {
				if cmp.Equal(sdCheckRes, result, cmp.Comparer(labels.Equal)) {
					duplicateRes = true
					break
				}
			}

			if !duplicateRes {
				sdCheckResults = append(sdCheckResults, result)
			}
		}
	}
	return sdCheckResults
}

// sdTargetGroupSnapshot keeps the latest target group for each discoverer
// and source pair.
type sdTargetGroupSnapshot struct {
	groups map[int]map[string]*targetgroup.Group
}

func newSDTargetGroupSnapshot() *sdTargetGroupSnapshot {
	return &sdTargetGroupSnapshot{
		groups: make(map[int]map[string]*targetgroup.Group),
	}
}

func (s *sdTargetGroupSnapshot) Update(discovererID int, groups []*targetgroup.Group) {
	if s.groups[discovererID] == nil {
		s.groups[discovererID] = make(map[string]*targetgroup.Group)
	}

	for _, group := range groups {
		if group == nil {
			continue
		}

		if len(group.Targets) == 0 && len(group.Labels) == 0 {
			delete(s.groups[discovererID], group.Source)
			continue
		}

		s.groups[discovererID][group.Source] = group
	}
}

func (s *sdTargetGroupSnapshot) Groups() []*targetgroup.Group {
	var result []*targetgroup.Group

	ids := make([]int, 0, len(s.groups))
	for id := range s.groups {
		ids = append(ids, id)
	}
	sort.Ints(ids)

	for _, id := range ids {
		groups := s.groups[id]

		sources := make([]string, 0, len(groups))
		for source := range groups {
			sources = append(sources, source)
		}
		sort.Strings(sources)

		for _, source := range sources {
			result = append(result, groups[source])
		}
	}

	return result
}
