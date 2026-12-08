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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	promconfig "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/model/textparse"
	"github.com/prometheus/prometheus/scrape"
)

// scrapeDropReason aggregates the samples dropped by one metric relabel rule.
type scrapeDropReason struct {
	RuleIndex int    `json:"ruleIndex"`
	Rule      string `json:"rule"`
	Count     int    `json:"count"`
}

// scrapeCheckReport is the result of a single dry-run scrape.
type scrapeCheckReport struct {
	Target          string             `json:"target"`
	Job             string             `json:"job"`
	URL             string             `json:"url,omitempty"`
	ContentType     string             `json:"contentType,omitempty"`
	DurationSeconds float64            `json:"durationSeconds"`
	BodySizeBytes   int                `json:"bodySizeBytes"`
	SamplesParsed   int                `json:"samplesParsed"`
	SamplesKept     int                `json:"samplesKept"`
	SamplesDropped  int                `json:"samplesDropped"`
	TargetDropped   bool               `json:"targetDropped,omitempty"`
	DropReasons     []scrapeDropReason `json:"dropReasons,omitempty"`
	LimitViolations []string           `json:"limitViolations,omitempty"`
	Warnings        []string           `json:"warnings,omitempty"`
	Series          []string           `json:"series,omitempty"`
}

// CheckScrape scrapes the given target once using the configuration of the
// named job and reports what Prometheus would ingest.
func CheckScrape(configFile, jobName, target string, timeout time.Duration, output string, showSeries bool) int {
	cfg, err := config.LoadFile(configFile, false, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot load config:", err)
		return failureExitCode
	}

	scrapeConfigs, err := cfg.GetScrapeConfigs()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot load scrape configs:", err)
		return failureExitCode
	}

	var scrapeConfig *config.ScrapeConfig
	var jobs []string
	for _, sc := range scrapeConfigs {
		jobs = append(jobs, sc.JobName)
		if sc.JobName == jobName {
			scrapeConfig = sc
		}
	}
	if scrapeConfig == nil {
		fmt.Fprintf(os.Stderr, "Job %s not found. Select one of:\n", jobName)
		for _, job := range jobs {
			fmt.Fprintf(os.Stderr, "\t%s\n", job)
		}
		return failureExitCode
	}

	report, err := checkScrapeTarget(context.Background(), scrapeConfig, target, timeout, showSeries)
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAILED:", err)
		return failureExitCode
	}

	switch output {
	case "json":
		out, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, "FAILED: cannot marshal result:", err)
			return failureExitCode
		}
		fmt.Printf("%s\n", out)
	default:
		printScrapeReport(os.Stdout, report)
	}

	if report.TargetDropped || len(report.LimitViolations) > 0 {
		return failureExitCode
	}
	return successExitCode
}

// checkScrapeTarget performs a single scrape of target using sc and applies the
// same target and metric relabeling and the same limits as the scrape loop.
func checkScrapeTarget(ctx context.Context, sc *config.ScrapeConfig, target string, timeout time.Duration, showSeries bool) (*scrapeCheckReport, error) {
	report := &scrapeCheckReport{
		Target: target,
		Job:    sc.JobName,
	}

	tLabels, err := scrapeTargetLabels(target)
	if err != nil {
		return nil, err
	}
	tgLabels := model.LabelSet{}

	lb := labels.NewBuilder(labels.EmptyLabels())
	resolved, err := scrape.PopulateLabels(lb, sc, tLabels, tgLabels)
	if err != nil {
		return nil, fmt.Errorf("resolving target labels: %w", err)
	}
	if resolved.IsEmpty() {
		report.TargetDropped = true
		return report, nil
	}

	targetObj := scrape.NewTarget(resolved, sc, tLabels, tgLabels)
	scrapeURL := targetObj.URL()
	report.URL = scrapeURL.String()

	if timeout <= 0 {
		timeout = time.Duration(sc.ScrapeTimeout)
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	client, err := promconfig.NewClientFromConfig(sc.HTTPClientConfig, "promtool")
	if err != nil {
		return nil, fmt.Errorf("creating HTTP client: %w", err)
	}

	escapingScheme, err := config.ToEscapingScheme(sc.MetricNameEscapingScheme, sc.MetricNameValidationScheme)
	if err != nil {
		return nil, fmt.Errorf("determining escaping scheme: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scrapeURL.String(), http.NoBody)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", scrape.AcceptHeader(sc.ScrapeProtocols, escapingScheme))
	req.Header.Set("User-Agent", scrape.UserAgent)
	req.Header.Set("X-Prometheus-Scrape-Timeout-Seconds", strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64))
	// Go's transport asks for gzip and transparently decompresses it when the
	// header is left unset. Only request identity explicitly when compression is
	// disabled, so the configured behaviour is honoured without breaking that.
	if !sc.EnableCompression {
		req.Header.Set("Accept-Encoding", "identity")
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("scraping %s: %w", scrapeURL.Redacted(), err)
	}
	defer resp.Body.Close()
	report.ContentType = resp.Header.Get("Content-Type")

	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("unexpected response status %q from %s", resp.Status, scrapeURL.Redacted())
	}

	body, truncated, err := readScrapeBody(resp.Body, int64(sc.BodySizeLimit), report)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}
	report.DurationSeconds = time.Since(start).Seconds()
	if truncated {
		// The scrape loop aborts on an oversized body, so parsing the truncated
		// payload would only produce misleading results.
		return report, nil
	}

	parser, parseErr := textparse.New(body, report.ContentType, labels.NewSymbolTable(), textparse.ParserOptions{
		IgnoreNativeHistograms:                  !sc.ScrapeNativeHistogramsEnabled(),
		ConvertClassicHistogramsToNHCB:          sc.ConvertClassicHistogramsToNHCBEnabled(),
		KeepClassicOnClassicAndNativeHistograms: sc.AlwaysScrapeClassicHistogramsEnabled(),
		FallbackContentType:                     sc.ScrapeFallbackProtocol.HeaderMediaType(),
	})
	if parser == nil {
		return nil, fmt.Errorf("cannot parse scrape response: %w", parseErr)
	}
	if parseErr != nil {
		report.Warnings = append(report.Warnings, parseErr.Error())
	}

	limits := &scrape.LabelLimits{
		LabelLimit:            int(sc.LabelLimit),
		LabelNameLengthLimit:  int(sc.LabelNameLengthLimit),
		LabelValueLengthLimit: int(sc.LabelValueLengthLimit),
	}

	// Limit violations are reported once each, as they would otherwise repeat
	// for every offending series.
	violations := map[string]struct{}{}
	recordViolation := func(msg string) {
		if _, ok := violations[msg]; ok {
			return
		}
		violations[msg] = struct{}{}
		report.LimitViolations = append(report.LimitViolations, msg)
	}

	dropCounts := map[int]int{}
	var lset labels.Labels
	for {
		entry, err := parser.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parsing scrape response: %w", err)
		}

		switch entry {
		case textparse.EntryType, textparse.EntryHelp, textparse.EntryUnit, textparse.EntryComment:
			continue
		case textparse.EntrySeries:
			parser.Series()
		case textparse.EntryHistogram:
			parser.Histogram()
		default:
			continue
		}
		parser.Labels(&lset)
		report.SamplesParsed++

		kept, droppedBy := applyMetricRelabelConfigs(lset, targetObj, sc.HonorLabels, sc.MetricRelabelConfigs)
		if kept.IsEmpty() {
			report.SamplesDropped++
			dropCounts[droppedBy]++
			continue
		}
		if !kept.Has(model.MetricNameLabel) {
			recordViolation(fmt.Sprintf("series without a metric name: %s", kept.String()))
			continue
		}
		if err := scrape.VerifyLabelLimits(kept, limits); err != nil {
			recordViolation(err.Error())
			continue
		}

		report.SamplesKept++
		if showSeries {
			report.Series = append(report.Series, formatSeries(kept))
		}
	}

	if sc.SampleLimit > 0 && report.SamplesKept > int(sc.SampleLimit) {
		recordViolation(fmt.Sprintf("sample_limit exceeded (%d > %d)", report.SamplesKept, sc.SampleLimit))
	}

	report.DropReasons = make([]scrapeDropReason, 0, len(dropCounts))
	for ruleIdx, count := range dropCounts {
		reason := scrapeDropReason{RuleIndex: ruleIdx, Count: count}
		if ruleIdx >= 0 && ruleIdx < len(sc.MetricRelabelConfigs) {
			reason.Rule = describeRelabelRule(sc.MetricRelabelConfigs[ruleIdx])
		}
		report.DropReasons = append(report.DropReasons, reason)
	}
	sort.Slice(report.DropReasons, func(i, j int) bool {
		return report.DropReasons[i].RuleIndex < report.DropReasons[j].RuleIndex
	})

	return report, nil
}

// applyMetricRelabelConfigs applies the target labels and the metric relabel
// configs, returning the resulting label set and the index of the rule that
// dropped the sample, or -1 when it was kept.
func applyMetricRelabelConfigs(lset labels.Labels, target *scrape.Target, honor bool, rcs []*relabel.Config) (labels.Labels, int) {
	base := scrape.MutateSampleLabels(lset, target, honor, nil)
	if base.IsEmpty() || len(rcs) == 0 {
		return base, -1
	}
	lb := labels.NewBuilder(base)
	for i, rc := range rcs {
		if !relabel.ProcessBuilder(lb, rc) {
			return labels.EmptyLabels(), i
		}
	}
	return lb.Labels(), -1
}

// formatSeries renders lset in the usual metric{label="value"} notation when
// the metric name is a valid legacy name, and in the fully quoted form
// otherwise.
func formatSeries(lset labels.Labels) string {
	name := lset.Get(model.MetricNameLabel)
	if name == "" || !model.LegacyValidation.IsValidMetricName(name) {
		return lset.String()
	}
	rest := lset.DropMetricName()
	if rest.IsEmpty() {
		return name
	}
	return name + rest.String()
}

// describeRelabelRule renders a relabel rule compactly for the report.
func describeRelabelRule(c *relabel.Config) string {
	if c == nil {
		return ""
	}
	parts := []string{string(c.Action)}
	if len(c.SourceLabels) > 0 {
		names := make([]string, 0, len(c.SourceLabels))
		for _, l := range c.SourceLabels {
			names = append(names, string(l))
		}
		separator := c.Separator
		if separator == "" {
			separator = ";"
		}
		parts = append(parts, strings.Join(names, separator))
	}
	if c.TargetLabel != "" {
		parts = append(parts, "-> "+c.TargetLabel)
	}
	if re := c.Regex.String(); re != "" && re != "(?:.*)" {
		parts = append(parts, "=~ "+re)
	}
	return strings.Join(parts, " ")
}

// readScrapeBody reads at most the configured body size limit from r. It
// records a violation and reports truncated when the limit is reached, matching
// the scrape loop, which aborts instead of parsing an oversized body.
func readScrapeBody(r io.Reader, limit int64, report *scrapeCheckReport) (body []byte, truncated bool, err error) {
	if limit > 0 {
		body, err = io.ReadAll(io.LimitReader(r, limit))
	} else {
		body, err = io.ReadAll(r)
	}
	if err != nil {
		return nil, false, err
	}
	report.BodySizeBytes = len(body)
	if limit > 0 && int64(len(body)) >= limit {
		report.LimitViolations = append(report.LimitViolations, fmt.Sprintf("body_size_limit exceeded (%d >= %d bytes)", len(body), limit))
		return body, true, nil
	}
	return body, false, nil
}

// scrapeTargetLabels builds the initial discovered labels for target. It
// accepts either a host:port address or a full URL.
func scrapeTargetLabels(target string) (model.LabelSet, error) {
	if target == "" {
		return nil, errors.New("target cannot be empty")
	}

	ls := model.LabelSet{}
	if !strings.Contains(target, "://") {
		ls[model.AddressLabel] = model.LabelValue(target)
		return ls, nil
	}

	u, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("invalid target %q: %w", target, err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("invalid target %q: missing host", target)
	}
	ls[model.AddressLabel] = model.LabelValue(u.Host)
	ls[model.SchemeLabel] = model.LabelValue(u.Scheme)
	if u.Path != "" {
		ls[model.MetricsPathLabel] = model.LabelValue(u.Path)
	}
	return ls, nil
}

func printScrapeReport(w io.Writer, report *scrapeCheckReport) {
	if report.TargetDropped {
		fmt.Fprintf(w, "Target %s was dropped by relabel_configs and would not be scraped.\n", report.Target)
		return
	}

	fmt.Fprintf(w, "Target   %s  (job=%q)\n", report.Target, report.Job)
	fmt.Fprintf(w, "URL      %s\n", report.URL)
	if report.ContentType != "" {
		fmt.Fprintf(w, "Protocol %s\n", report.ContentType)
	}
	fmt.Fprintf(w, "Size     %d bytes in %.3fs\n\n", report.BodySizeBytes, report.DurationSeconds)

	tw := tabwriter.NewWriter(w, 4, 4, 4, ' ', tabwriter.TabIndent)
	fmt.Fprintf(tw, "Samples parsed\t%d\n", report.SamplesParsed)
	fmt.Fprintf(tw, "Kept after relabel\t%d\n", report.SamplesKept)
	fmt.Fprintf(tw, "Dropped\t%d\n", report.SamplesDropped)
	tw.Flush()
	for _, reason := range report.DropReasons {
		rule := reason.Rule
		if rule == "" {
			rule = "(unknown rule)"
		}
		fmt.Fprintf(w, "    rule %d: %s (%d series)\n", reason.RuleIndex, rule, reason.Count)
	}

	if len(report.Warnings) > 0 {
		fmt.Fprintln(w, "\nWarnings")
		for _, warning := range report.Warnings {
			fmt.Fprintf(w, "    %s\n", warning)
		}
	}

	if len(report.LimitViolations) > 0 {
		fmt.Fprintln(w, "\nLimits")
		for _, violation := range report.LimitViolations {
			fmt.Fprintf(w, "    FAIL  %s\n", violation)
		}
	}

	if len(report.Series) > 0 {
		fmt.Fprintf(w, "\nSeries (%d)\n", len(report.Series))
		for _, series := range report.Series {
			fmt.Fprintf(w, "    %s\n", series)
		}
	}
}
