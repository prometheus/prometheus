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

type sdGroupUpdate struct {
	discoverer int
	groups     []*targetgroup.Group
}

type sdGroupKey struct {
	discoverer int
	source     string
}

// sdGroupAccumulator preserves the legacy source-group union unless latest is
// selected. In latest mode an empty target group removes only its own source.
type sdGroupAccumulator struct {
	latest bool
	groups map[sdGroupKey][]*targetgroup.Group
}

func (a *sdGroupAccumulator) add(update sdGroupUpdate) {
	for _, tg := range update.groups {
		if tg == nil {
			continue
		}
		key := sdGroupKey{source: tg.Source}
		if a.latest {
			key.discoverer = update.discoverer
			if len(tg.Targets) == 0 {
				delete(a.groups, key)
				continue
			}
			a.groups[key] = []*targetgroup.Group{tg}
		} else {
			a.groups[key] = append(a.groups[key], tg)
		}
	}
}

// CheckSD performs service discovery for the given job name and reports the results.
func CheckSD(sdConfigFiles, sdJobName string, sdTimeout time.Duration, _ prometheus.Registerer) int {
	return checkSD(sdConfigFiles, sdJobName, sdTimeout, false)
}

func checkSD(sdConfigFiles, sdJobName string, sdTimeout time.Duration, latest bool) int {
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

	updates := make(chan sdGroupUpdate)
	ctx, cancel := context.WithTimeout(context.Background(), sdTimeout)
	defer cancel()

	for i, cfg := range scrapeConfig.ServiceDiscoveryConfigs {
		reg := prometheus.NewRegistry()
		refreshMetrics := discovery.NewRefreshMetrics(reg)
		metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
		err := metrics.Register()
		if err != nil {
			fmt.Fprintln(os.Stderr, "Could not register service discovery metrics", err)
			return failureExitCode
		}

		d, err := cfg.NewDiscoverer(discovery.DiscovererOptions{Logger: logger, Metrics: metrics})
		if err != nil {
			fmt.Fprintln(os.Stderr, "Could not create new discoverer", err)
			return failureExitCode
		}
		// Each discoverer gets a distinct channel and identity; Source is
		// not guaranteed to be unique across discovery configurations.
		groups := make(chan []*targetgroup.Group)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer refreshMetrics.Unregister()
			defer metrics.Unregister()
			d.Run(ctx, groups)
		}()
		go func(discoverer int) {
			for {
				select {
				case tgs, ok := <-groups:
					if !ok {
						return
					}
					select {
					case updates <- sdGroupUpdate{discoverer: discoverer, groups: tgs}:
					case <-ctx.Done():
						return
					}
				case <-done:
					return
				case <-ctx.Done():
					return
				}
			}
		}(i)
	}

	accumulator := sdGroupAccumulator{latest: latest, groups: make(map[sdGroupKey][]*targetgroup.Group)}
outerLoop:
	for {
		select {
		case update := <-updates:
			accumulator.add(update)
		case <-ctx.Done():
			break outerLoop
		}
	}
	results := []sdCheckResult{}
	for _, tgs := range accumulator.groups {
		results = append(results, getSDCheckResult(tgs, scrapeConfig)...)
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
