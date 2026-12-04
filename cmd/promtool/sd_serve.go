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
	"html"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/exporter-toolkit/web"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/scrape"
)

const (
	sdJobsPath          = "/jobs/targets.json"
	sdAlertmanagersPath = "/alertmanagers/targets.json"
	sdMetricsPath       = "/metrics"
	alertmanagerPathLbl = "__alerts_path__"
)

// httpSDTargetGroup matches the JSON format expected by Prometheus HTTP SD.
type httpSDTargetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels,omitempty"`
}

type sdConfigSnapshot struct {
	scrapeConfigs       []*config.ScrapeConfig
	alertmanagerConfigs config.AlertmanagerConfigs
}

type sdTarget struct {
	address string
	labels  map[string]string
}

type sdEndpoint struct {
	key          string
	path         string
	sdConfig     discovery.Config
	scrapeConfig *config.ScrapeConfig
	amConfig     *config.AlertmanagerConfig
	defaults     map[string]string
	groupID      int
}

type sdView struct {
	path        string
	description string
	endpoints   []int
}

type wrappedSDConfig struct {
	sdConfig discovery.Config
	wrapped  *trackingConfig
}

// sdReadinessTracker tracks providers that completed a refresh with zero targets.
type sdReadinessTracker struct {
	mu            sync.RWMutex
	reportedEmpty map[int]bool
}

func newSDReadinessTracker() *sdReadinessTracker {
	return &sdReadinessTracker{
		reportedEmpty: make(map[int]bool),
	}
}

func (t *sdReadinessTracker) markReportedEmpty(groupID int) {
	t.mu.Lock()
	t.reportedEmpty[groupID] = true
	t.mu.Unlock()
}

func (t *sdReadinessTracker) isReportedEmpty(groupID int) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.reportedEmpty[groupID]
}

func (t *sdReadinessTracker) prune(activeGroupIDs map[int]struct{}) {
	t.mu.Lock()
	for id := range t.reportedEmpty {
		if _, ok := activeGroupIDs[id]; !ok {
			delete(t.reportedEmpty, id)
		}
	}
	t.mu.Unlock()
}

// trackingConfig wraps a discovery.Config so sdServer can distinguish an
// unreported/failing provider from one that genuinely refreshed with 0 targets.
type trackingConfig struct {
	discovery.Config
	tracker *sdReadinessTracker
	groupID int
}

func (c *trackingConfig) NewDiscoverer(opts discovery.DiscovererOptions) (discovery.Discoverer, error) {
	d, err := c.Config.NewDiscoverer(opts)
	if err != nil {
		return nil, err
	}
	return &trackingDiscoverer{
		Discoverer: d,
		tracker:    c.tracker,
		groupID:    c.groupID,
	}, nil
}

func (c *trackingConfig) RefreshMechanism() string {
	if rm, ok := c.Config.(interface{ RefreshMechanism() string }); ok {
		return rm.RefreshMechanism()
	}
	return c.Name()
}

type trackingDiscoverer struct {
	discovery.Discoverer
	tracker *sdReadinessTracker
	groupID int
}

// UpdateSetName forwards refresh metric set-name updates to the underlying discoverer.
func (d *trackingDiscoverer) UpdateSetName(setName string) {
	if u, ok := d.Discoverer.(interface{ UpdateSetName(string) }); ok {
		u.UpdateSetName(setName)
	}
}

func (d *trackingDiscoverer) Run(ctx context.Context, up chan<- []*targetgroup.Group) {
	ch := make(chan []*targetgroup.Group)
	var wg sync.WaitGroup
	wg.Go(func() {
		d.Discoverer.Run(ctx, ch)
	})
	defer wg.Wait()

	for {
		select {
		case <-ctx.Done():
			return
		case tgs, ok := <-ch:
			if !ok {
				// Static discoverers close ch after sending; wait for cancellation.
				<-ctx.Done()
				return
			}
			hasTargets := false
			for _, tg := range tgs {
				if tg != nil && len(tg.Targets) > 0 {
					hasTargets = true
					break
				}
			}
			if !hasTargets {
				d.tracker.markReportedEmpty(d.groupID)
			}
			select {
			case up <- tgs:
			case <-ctx.Done():
				return
			}
		}
	}
}

type sdLifecycle struct {
	enabled  bool
	reloadCh chan<- chan error
	quitCh   chan struct{}
	quitOnce sync.Once
	doneCh   <-chan struct{}
}

type sdServer struct {
	logger         *slog.Logger
	relabel        bool
	tracker        *sdReadinessTracker
	prevWrapped    []wrappedSDConfig
	nextGroupID    int
	metricsHandler http.Handler
	lifecycle      *sdLifecycle

	mu            sync.RWMutex
	endpoints     []sdEndpoint
	views         []sdView
	endpointReady []bool
	payloads      map[string][]byte
	viewReady     map[string]bool

	mux *http.ServeMux
}

func scrapeConfigDefaultLabels(scfg *config.ScrapeConfig) map[string]string {
	defaults := map[string]string{
		model.JobLabel:                           scfg.JobName,
		model.ScrapeIntervalLabel:                scfg.ScrapeInterval.String(),
		model.ScrapeTimeoutLabel:                 scfg.ScrapeTimeout.String(),
		model.MetricsPathLabel:                   scfg.MetricsPath,
		model.SchemeLabel:                        scfg.Scheme,
		"__convert_classic_histograms_to_nhcb__": strconv.FormatBool(scfg.ConvertClassicHistogramsToNHCBEnabled()),
		"__always_scrape_classic_histograms__":   strconv.FormatBool(scfg.AlwaysScrapeClassicHistogramsEnabled()),
		"__scrape_native_histograms__":           strconv.FormatBool(scfg.ScrapeNativeHistogramsEnabled()),
	}
	for k, v := range scfg.Params {
		if len(v) > 0 {
			defaults[model.ParamLabelPrefix+k] = v[0]
		}
	}
	return defaults
}

func alertmanagerConfigDefaultLabels(amcfg *config.AlertmanagerConfig) map[string]string {
	return map[string]string{
		model.SchemeLabel:   amcfg.Scheme,
		alertmanagerPathLbl: path.Join("/", amcfg.PathPrefix, fmt.Sprintf("/api/%v/alerts", string(amcfg.APIVersion))),
	}
}

func buildEndpointsAndViews(snap sdConfigSnapshot) ([]sdEndpoint, []sdView) {
	var (
		endpoints     []sdEndpoint
		allJobIndices []int
		jobViews      []sdView
		seenJobNames  = make(map[string]bool)
		allAMIndices  []int
		amViews       []sdView
	)

	for _, scfg := range snap.scrapeConfigs {
		escapedJob := url.PathEscape(scfg.JobName)
		jobPath := fmt.Sprintf("/jobs/%s/targets.json", escapedJob)
		var jobIndices []int

		for sdIdx, sdCfg := range scfg.ServiceDiscoveryConfigs {
			epIdx := len(endpoints)
			endpoints = append(endpoints, sdEndpoint{
				key:          fmt.Sprintf("job/%s/%d", scfg.JobName, sdIdx),
				path:         jobPath,
				sdConfig:     sdCfg,
				scrapeConfig: scfg,
				defaults:     scrapeConfigDefaultLabels(scfg),
			})
			allJobIndices = append(allJobIndices, epIdx)
			jobIndices = append(jobIndices, epIdx)
		}

		if !seenJobNames[escapedJob] {
			seenJobNames[escapedJob] = true
			jobViews = append(jobViews, sdView{
				path:        jobPath,
				description: fmt.Sprintf("job: %s", scfg.JobName),
				endpoints:   jobIndices,
			})
		}
	}

	for amIdx, amcfg := range snap.alertmanagerConfigs {
		amPath := fmt.Sprintf("/alertmanagers/%d/targets.json", amIdx)
		var amIndices []int

		for sdIdx, sdCfg := range amcfg.ServiceDiscoveryConfigs {
			epIdx := len(endpoints)
			endpoints = append(endpoints, sdEndpoint{
				key:      fmt.Sprintf("alertmanager/%d/%d", amIdx, sdIdx),
				path:     amPath,
				sdConfig: sdCfg,
				amConfig: amcfg,
				defaults: alertmanagerConfigDefaultLabels(amcfg),
			})
			allAMIndices = append(allAMIndices, epIdx)
			amIndices = append(amIndices, epIdx)
		}

		amViews = append(amViews, sdView{
			path:        amPath,
			description: fmt.Sprintf("alertmanagers[%d]", amIdx),
			endpoints:   amIndices,
		})
	}

	views := make([]sdView, 0, 2+len(jobViews)+len(amViews))
	views = append(views, sdView{
		path:        sdJobsPath,
		description: "all scrape jobs",
		endpoints:   allJobIndices,
	})
	views = append(views, jobViews...)
	views = append(views, sdView{
		path:        sdAlertmanagersPath,
		description: "all alertmanagers",
		endpoints:   allAMIndices,
	})
	views = append(views, amViews...)
	return endpoints, views
}

func newSDServer(snap sdConfigSnapshot, applyRelabel bool, metricsHandler http.Handler, lifecycle *sdLifecycle, log *slog.Logger) *sdServer {
	if log == nil {
		log = promslog.NewNopLogger()
	}
	if lifecycle == nil {
		lifecycle = &sdLifecycle{}
	}
	endpoints, views := buildEndpointsAndViews(snap)
	emptyJSON := []byte("[]")
	payloads := make(map[string][]byte, len(views))
	viewReady := make(map[string]bool, len(views))
	for _, v := range views {
		payloads[v.path] = emptyJSON
		// A view backed by zero endpoints (e.g. /jobs/targets.json with empty scrape_configs) is immediately ready.
		viewReady[v.path] = len(v.endpoints) == 0
	}

	s := &sdServer{
		logger:         log,
		relabel:        applyRelabel,
		metricsHandler: metricsHandler,
		lifecycle:      lifecycle,
		endpoints:      endpoints,
		views:          views,
		endpointReady:  make([]bool, len(endpoints)),
		payloads:       payloads,
		viewReady:      viewReady,
		mux:            http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *sdServer) isAllReady() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.viewReady[sdJobsPath] && s.viewReady[sdAlertmanagersPath]
}

func (s *sdServer) registerRoutes() {
	s.mux.HandleFunc("GET /{$}", s.handleIndex)
	if s.metricsHandler != nil {
		s.mux.Handle("GET "+sdMetricsPath, s.metricsHandler)
	}

	s.mux.HandleFunc("GET /-/healthy", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "promtool sd serve is Healthy.\n")
	})
	s.mux.HandleFunc("GET /-/ready", func(w http.ResponseWriter, _ *http.Request) {
		if !s.isAllReady() {
			http.Error(w, "promtool sd serve is not Ready.", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "promtool sd serve is Ready.\n")
	})

	methodNotAllowed := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
		fmt.Fprint(w, "Only POST or PUT requests allowed")
	}
	s.mux.HandleFunc("GET /-/reload", methodNotAllowed)
	s.mux.HandleFunc("GET /-/quit", methodNotAllowed)

	if s.lifecycle.enabled {
		s.mux.HandleFunc("POST /-/reload", s.handleReload)
		s.mux.HandleFunc("PUT /-/reload", s.handleReload)
		s.mux.HandleFunc("POST /-/quit", s.handleQuit)
		s.mux.HandleFunc("PUT /-/quit", s.handleQuit)
	} else {
		forbiddenAPINotEnabled := func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, "Lifecycle API is not enabled.")
		}
		s.mux.HandleFunc("POST /-/reload", forbiddenAPINotEnabled)
		s.mux.HandleFunc("PUT /-/reload", forbiddenAPINotEnabled)
		s.mux.HandleFunc("POST /-/quit", forbiddenAPINotEnabled)
		s.mux.HandleFunc("PUT /-/quit", forbiddenAPINotEnabled)
	}

	// Route all HTTP-SD endpoints dynamically via EscapedPath so SIGHUP reloads
	// can add or remove endpoints and job names containing slashes, commas, or
	// semicolons work cleanly whether percent-encoded or literal.
	s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		reqPath := canonicalSDRequestPath(r.URL.EscapedPath())
		s.mu.RLock()
		ready, exists := s.viewReady[reqPath]
		data := s.payloads[reqPath]
		s.mu.RUnlock()

		if !exists {
			http.NotFound(w, r)
			return
		}
		if !ready {
			http.Error(w, "service discovery initial sync in progress", http.StatusServiceUnavailable)
			return
		}
		writeHTTPSDJSON(w, data)
	})
}

func (s *sdServer) handleReload(w http.ResponseWriter, r *http.Request) {
	rc := make(chan error, 1)
	select {
	case s.lifecycle.reloadCh <- rc:
	case <-r.Context().Done():
		http.Error(w, "request canceled", http.StatusServiceUnavailable)
		return
	case <-s.lifecycle.doneCh:
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}

	select {
	case err := <-rc:
		if err != nil {
			http.Error(w, fmt.Sprintf("failed to reload config: %s", err), http.StatusInternalServerError)
		}
	case <-r.Context().Done():
		http.Error(w, "request canceled", http.StatusServiceUnavailable)
	case <-s.lifecycle.doneCh:
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
	}
}

func (s *sdServer) handleQuit(w http.ResponseWriter, _ *http.Request) {
	var closed bool
	s.lifecycle.quitOnce.Do(func() {
		closed = true
		close(s.lifecycle.quitCh)
		fmt.Fprint(w, "Requesting termination... Goodbye!")
	})
	if !closed {
		fmt.Fprint(w, "Termination already in progress.")
	}
}

func canonicalSDRequestPath(escapedPath string) string {
	const (
		jobsPrefix = "/jobs/"
		suffix     = "/targets.json"
	)
	if len(escapedPath) <= len(jobsPrefix)+len(suffix) || !strings.HasPrefix(escapedPath, jobsPrefix) || !strings.HasSuffix(escapedPath, suffix) {
		return escapedPath
	}
	rawJob := escapedPath[len(jobsPrefix) : len(escapedPath)-len(suffix)]
	if strings.Contains(rawJob, "/") {
		return escapedPath
	}
	jobName, err := url.PathUnescape(rawJob)
	if err != nil {
		return escapedPath
	}
	return jobsPrefix + url.PathEscape(jobName) + suffix
}

func (s *sdServer) handleIndex(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	views := slices.Clone(s.views)
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html><head><title>promtool HTTP-SD</title></head><body>\n")
	b.WriteString("<h1>HTTP Service Discovery Endpoints</h1>\n<ul>\n")
	for _, v := range views {
		escapedPath := html.EscapeString(v.path)
		fmt.Fprintf(&b, "<li><a href=\"%s\">%s</a> (%s)</li>\n", escapedPath, escapedPath, html.EscapeString(v.description))
	}
	if s.metricsHandler != nil {
		fmt.Fprintf(&b, "<li><a href=\"%s\">%s</a> (Prometheus metrics)</li>\n", sdMetricsPath, sdMetricsPath)
	}
	b.WriteString("</ul>\n</body></html>\n")
	_, _ = w.Write([]byte(b.String()))
}

func writeHTTPSDJSON(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (s *sdServer) handler() http.Handler {
	return s.mux
}

func (s *sdServer) endpointPaths() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	paths := make([]string, 0, len(s.views))
	for _, v := range s.views {
		paths = append(paths, v.path)
	}
	return paths
}

func (s *sdServer) buildManagerConfig(endpoints []sdEndpoint) map[string]discovery.Configs {
	if s.tracker == nil {
		s.tracker = newSDReadinessTracker()
	}

	cfg := make(map[string]discovery.Configs, len(endpoints))
	var newGroups []wrappedSDConfig
	activeGroupIDs := make(map[int]struct{})

	findWrapped := func(sdCfg discovery.Config) *trackingConfig {
		for _, g := range newGroups {
			if reflect.DeepEqual(sdCfg, g.sdConfig) {
				return g.wrapped
			}
		}
		for _, g := range s.prevWrapped {
			if reflect.DeepEqual(sdCfg, g.sdConfig) {
				newGroups = append(newGroups, g)
				return g.wrapped
			}
		}
		return nil
	}

	for i := range endpoints {
		wrapped := findWrapped(endpoints[i].sdConfig)
		if wrapped == nil {
			groupID := s.nextGroupID
			s.nextGroupID++
			wrapped = &trackingConfig{
				Config:  endpoints[i].sdConfig,
				tracker: s.tracker,
				groupID: groupID,
			}
			newGroups = append(newGroups, wrappedSDConfig{
				sdConfig: endpoints[i].sdConfig,
				wrapped:  wrapped,
			})
		}
		endpoints[i].groupID = wrapped.groupID
		activeGroupIDs[wrapped.groupID] = struct{}{}
		cfg[endpoints[i].key] = discovery.Configs{wrapped}
	}

	s.prevWrapped = newGroups
	s.tracker.prune(activeGroupIDs)
	return cfg
}

func (s *sdServer) managerConfig() map[string]discovery.Configs {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildManagerConfig(s.endpoints)
}

func relabelConfigsEqual(a, b []*relabel.Config) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if (a[i] == nil) != (b[i] == nil) {
			return false
		}
		if a[i] == nil {
			continue
		}
		if !slices.Equal(a[i].SourceLabels, b[i].SourceLabels) ||
			a[i].Separator != b[i].Separator ||
			a[i].Regex.String() != b[i].Regex.String() ||
			a[i].Modulus != b[i].Modulus ||
			a[i].TargetLabel != b[i].TargetLabel ||
			a[i].Replacement != b[i].Replacement ||
			a[i].Action != b[i].Action ||
			a[i].NameValidationScheme != b[i].NameValidationScheme {
			return false
		}
	}
	return true
}

func endpointRelabelConfigs(ep sdEndpoint) []*relabel.Config {
	if ep.amConfig != nil {
		return ep.amConfig.RelabelConfigs
	}
	if ep.scrapeConfig != nil {
		return ep.scrapeConfig.RelabelConfigs
	}
	return nil
}

func viewEndpointsUnchanged(oldView, newView sdView, oldEndpoints, newEndpoints []sdEndpoint, checkRelabel bool) bool {
	if len(oldView.endpoints) != len(newView.endpoints) {
		return false
	}
	for i := range oldView.endpoints {
		oldEP := oldEndpoints[oldView.endpoints[i]]
		newEP := newEndpoints[newView.endpoints[i]]
		if oldEP.groupID != newEP.groupID {
			return false
		}
		if checkRelabel {
			if (oldEP.amConfig != nil) != (newEP.amConfig != nil) ||
				!maps.Equal(oldEP.defaults, newEP.defaults) ||
				!relabelConfigsEqual(endpointRelabelConfigs(oldEP), endpointRelabelConfigs(newEP)) {
				return false
			}
		}
	}
	return true
}

// reload swaps the active endpoints and views for a new configuration while
// preserving trackingConfig instances and cached payloads for unchanged views.
func (s *sdServer) reload(snap sdConfigSnapshot) map[string]discovery.Configs {
	newEndpoints, newViews := buildEndpointsAndViews(snap)

	s.mu.Lock()
	defer s.mu.Unlock()

	prevReadyByGroup := make(map[int]bool, len(s.endpoints))
	for i, ep := range s.endpoints {
		if s.endpointReady[i] {
			prevReadyByGroup[ep.groupID] = true
		}
	}
	prevViewsByPath := make(map[string]sdView, len(s.views))
	for _, v := range s.views {
		prevViewsByPath[v.path] = v
	}

	mgrCfg := s.buildManagerConfig(newEndpoints)

	newEndpointReady := make([]bool, len(newEndpoints))
	for i, ep := range newEndpoints {
		if prevReadyByGroup[ep.groupID] {
			newEndpointReady[i] = true
		}
	}

	emptyJSON := []byte("[]")
	newPayloads := make(map[string][]byte, len(newViews))
	newViewReady := make(map[string]bool, len(newViews))
	for _, v := range newViews {
		newPayloads[v.path] = emptyJSON
		newViewReady[v.path] = false
		if len(v.endpoints) == 0 {
			newViewReady[v.path] = true
			continue
		}
		// Preserve cached payloads for views whose backing providers (and relabel
		// config when --relabel is enabled) did not change so unchanged endpoints
		// do not flicker to 503 on reload.
		if s.viewReady[v.path] {
			if oldView, ok := prevViewsByPath[v.path]; ok && viewEndpointsUnchanged(oldView, v, s.endpoints, newEndpoints, s.relabel) {
				newPayloads[v.path] = s.payloads[v.path]
				newViewReady[v.path] = true
			}
		}
	}

	s.endpoints = newEndpoints
	s.views = newViews
	s.endpointReady = newEndpointReady
	s.payloads = newPayloads
	s.viewReady = newViewReady

	return mgrCfg
}

func (s *sdServer) update(allGroups map[string][]*targetgroup.Group) {
	lb := labels.NewBuilder(labels.EmptyLabels())

	s.mu.RLock()
	endpoints := slices.Clone(s.endpoints)
	views := slices.Clone(s.views)
	nextEndpointReady := slices.Clone(s.endpointReady)
	s.mu.RUnlock()

	epTargets := make([][]sdTarget, len(endpoints))
	for i, ep := range endpoints {
		tgs, present := allGroups[ep.key]
		if !nextEndpointReady[i] {
			switch {
			case hasAnyTargets(tgs):
				nextEndpointReady[i] = true
			case s.tracker != nil:
				nextEndpointReady[i] = s.tracker.isReportedEmpty(ep.groupID)
			case present:
				nextEndpointReady[i] = true
			}
		}

		if s.relabel {
			epTargets[i] = s.collectRelabeledTargets(ep, tgs, lb)
		} else {
			epTargets[i] = collectRawTargets(tgs)
		}
	}

	newPayloads := make(map[string][]byte, len(views))
	newViewReady := make(map[string]bool, len(views))
	for _, v := range views {
		ready := true
		for _, epIdx := range v.endpoints {
			if !nextEndpointReady[epIdx] {
				ready = false
				break
			}
		}
		newViewReady[v.path] = ready
		if !ready {
			continue
		}

		acc := newHTTPSDGroupAccumulator()
		for _, epIdx := range v.endpoints {
			for _, t := range epTargets[epIdx] {
				acc.add(t.address, t.labels)
			}
		}
		data, err := json.Marshal(acc.groups())
		if err != nil {
			s.logger.Error("Failed to marshal HTTP-SD target groups", "endpoint", v.path, "err", err)
			continue
		}
		newPayloads[v.path] = data
	}

	s.mu.Lock()
	copy(s.endpointReady, nextEndpointReady)
	maps.Copy(s.viewReady, newViewReady)
	maps.Copy(s.payloads, newPayloads)
	s.mu.Unlock()
}

func hasAnyTargets(tgs []*targetgroup.Group) bool {
	for _, tg := range tgs {
		if tg != nil && len(tg.Targets) > 0 {
			return true
		}
	}
	return false
}

func collectRawTargets(tgs []*targetgroup.Group) []sdTarget {
	var out []sdTarget
	for _, tg := range tgs {
		if tg == nil {
			continue
		}
		for _, target := range tg.Targets {
			addrVal, ok := target[model.AddressLabel]
			if !ok {
				addrVal = tg.Labels[model.AddressLabel]
			}
			addr := string(addrVal)

			lbls := make(map[string]string, len(tg.Labels)+len(target))
			for ln, lv := range tg.Labels {
				if ln == model.AddressLabel {
					continue
				}
				lbls[string(ln)] = string(lv)
			}
			for ln, lv := range target {
				if ln == model.AddressLabel {
					continue
				}
				lbls[string(ln)] = string(lv)
			}

			out = append(out, sdTarget{address: addr, labels: lbls})
		}
	}
	return out
}

func hasRawNonEmptyLabel(target, groupLabels model.LabelSet, name string) bool {
	ln := model.LabelName(name)
	if v, ok := target[ln]; ok && v != "" {
		return true
	}
	if v, ok := groupLabels[ln]; ok && v != "" {
		return true
	}
	return false
}

func (s *sdServer) collectRelabeledTargets(ep sdEndpoint, tgs []*targetgroup.Group, lb *labels.Builder) []sdTarget {
	if ep.amConfig != nil {
		return s.collectRelabeledAlertmanagers(ep, tgs, lb)
	}
	var out []sdTarget
	for _, tg := range tgs {
		if tg == nil {
			continue
		}
		for _, target := range tg.Targets {
			res, err := scrape.PopulateLabels(lb, ep.scrapeConfig, target, tg.Labels)
			if err != nil {
				s.logger.Warn("Skipping target after relabeling", "endpoint", ep.path, "job", ep.scrapeConfig.JobName, "err", err)
				continue
			}
			if res.IsEmpty() {
				// Target was dropped by relabel_configs.
				continue
			}

			addr := res.Get(model.AddressLabel)
			lbls := make(map[string]string, res.Len())
			res.Range(func(l labels.Label) {
				if l.Name == model.AddressLabel {
					return
				}
				// Strip scrape-config defaults injected by PopulateDiscoveredLabels
				// unless they came from the raw target/group or were modified by relabeling.
				if defVal, isDefault := ep.defaults[l.Name]; isDefault && l.Value == defVal && !hasRawNonEmptyLabel(target, tg.Labels, l.Name) {
					return
				}
				// Strip default instance=<address> injected by PopulateLabels so downstream
				// consumers can still rewrite __address__ without stale instance labels.
				if l.Name == model.InstanceLabel && l.Value == addr && !hasRawNonEmptyLabel(target, tg.Labels, model.InstanceLabel) {
					return
				}
				lbls[l.Name] = l.Value
			})

			out = append(out, sdTarget{address: addr, labels: lbls})
		}
	}
	return out
}

func (s *sdServer) collectRelabeledAlertmanagers(ep sdEndpoint, tgs []*targetgroup.Group, lb *labels.Builder) []sdTarget {
	var out []sdTarget
	for _, tg := range tgs {
		if tg == nil {
			continue
		}
		for _, target := range tg.Targets {
			lb.Reset(labels.EmptyLabels())
			for ln, lv := range target {
				lb.Set(string(ln), string(lv))
			}
			// Match notifier.AlertmanagerFromGroup initial label population.
			lb.Set(model.SchemeLabel, ep.amConfig.Scheme)
			lb.Set(alertmanagerPathLbl, ep.defaults[alertmanagerPathLbl])
			for ln, lv := range tg.Labels {
				if _, ok := target[ln]; !ok {
					lb.Set(string(ln), string(lv))
				}
			}

			keep := relabel.ProcessBuilder(lb, ep.amConfig.RelabelConfigs...)
			if !keep {
				continue
			}

			addr := lb.Get(model.AddressLabel)
			if err := config.CheckTargetAddress(model.LabelValue(addr)); err != nil {
				s.logger.Warn("Skipping alertmanager target after relabeling", "endpoint", ep.path, "err", err)
				continue
			}

			res := lb.Labels()
			lbls := make(map[string]string, res.Len())
			res.Range(func(l labels.Label) {
				if l.Name == model.AddressLabel || strings.HasPrefix(l.Name, model.MetaLabelPrefix) {
					return
				}
				if defVal, isDefault := ep.defaults[l.Name]; isDefault && l.Value == defVal && !hasRawNonEmptyLabel(target, tg.Labels, l.Name) {
					return
				}
				lbls[l.Name] = l.Value
			})

			out = append(out, sdTarget{address: addr, labels: lbls})
		}
	}
	return out
}

type httpSDGroupBucket struct {
	labels  map[string]string
	targets map[string]struct{}
}

// httpSDGroupAccumulator groups targets that share identical non-address label sets.
type httpSDGroupAccumulator struct {
	byKey map[string]*httpSDGroupBucket
}

func newHTTPSDGroupAccumulator() *httpSDGroupAccumulator {
	return &httpSDGroupAccumulator{
		byKey: make(map[string]*httpSDGroupBucket),
	}
}

func (a *httpSDGroupAccumulator) add(address string, lbls map[string]string) {
	key := canonicalLabelKey(lbls)
	bucket, ok := a.byKey[key]
	if !ok {
		var copied map[string]string
		if len(lbls) > 0 {
			copied = maps.Clone(lbls)
		}
		bucket = &httpSDGroupBucket{
			labels:  copied,
			targets: make(map[string]struct{}),
		}
		a.byKey[key] = bucket
	}
	bucket.targets[address] = struct{}{}
}

func (a *httpSDGroupAccumulator) groups() []httpSDTargetGroup {
	keys := slices.Sorted(maps.Keys(a.byKey))
	result := make([]httpSDTargetGroup, 0, len(keys))
	for _, k := range keys {
		bucket := a.byKey[k]
		targets := slices.Sorted(maps.Keys(bucket.targets))
		result = append(result, httpSDTargetGroup{
			Targets: targets,
			Labels:  bucket.labels,
		})
	}
	return result
}

func canonicalLabelKey(lbls map[string]string) string {
	if len(lbls) == 0 {
		return ""
	}
	names := slices.Sorted(maps.Keys(lbls))
	var b strings.Builder
	for _, name := range names {
		val := lbls[name]
		b.WriteString(strconv.Itoa(len(name)))
		b.WriteByte(':')
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(len(val)))
		b.WriteByte(':')
		b.WriteString(val)
		b.WriteByte(';')
	}
	return b.String()
}

func loadSDConfig(configFile string, log *slog.Logger) (sdConfigSnapshot, error) {
	cfg, err := config.LoadFile(configFile, false, log)
	if err != nil {
		return sdConfigSnapshot{}, err
	}

	scfgs, err := cfg.GetScrapeConfigs()
	if err != nil {
		return sdConfigSnapshot{}, err
	}

	return sdConfigSnapshot{
		scrapeConfigs:       scfgs,
		alertmanagerConfigs: cfg.AlertingConfig.AlertmanagerConfigs,
	}, nil
}

// ServeSD runs service discovery for all scrape and alertmanager configs in configFile
// and exposes HTTP-SD endpoints on listenAddress. Configuration is reloaded on SIGHUP
// and optionally via HTTP when enableLifecycle is true.
func ServeSD(ctx context.Context, configFile, listenAddress, webConfigFile string, enableLifecycle, applyRelabel bool) int {
	log := promslog.New(&promslog.Config{})

	if webConfigFile != "" {
		if err := web.Validate(webConfigFile); err != nil {
			fmt.Fprintln(os.Stderr, "Invalid web config file:", err)
			return failureExitCode
		}
	}

	snap, err := loadSDConfig(configFile, log)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot load config:", err)
		return failureExitCode
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listenAddress)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Cannot listen on address:", err)
		return failureExitCode
	}

	hupCtx, hupCancel := context.WithCancel(ctx)
	defer hupCancel()

	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)

	reloadCh := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-hupCtx.Done():
				return
			case <-hupCh:
				select {
				case reloadCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	reloadFn := func() (sdConfigSnapshot, error) {
		return loadSDConfig(configFile, log)
	}

	if err := runSDServer(ctx, ln, snap, reloadCh, reloadFn, webConfigFile, enableLifecycle, applyRelabel, log); err != nil {
		fmt.Fprintln(os.Stderr, "HTTP-SD server failed:", err)
		return failureExitCode
	}
	return successExitCode
}

type notifyListener struct {
	net.Listener
	once    sync.Once
	readyCh chan struct{}
}

func (l *notifyListener) Accept() (net.Conn, error) {
	l.once.Do(func() { close(l.readyCh) })
	return l.Listener.Accept()
}

func runSDServer(
	ctx context.Context,
	ln net.Listener,
	snap sdConfigSnapshot,
	reloadCh <-chan struct{},
	reloadFn func() (sdConfigSnapshot, error),
	webConfigFile string,
	enableLifecycle bool,
	applyRelabel bool,
	log *slog.Logger,
	mgrOpts ...func(*discovery.Manager),
) error {
	reg := prometheus.NewRegistry()
	sdMetrics, err := discovery.CreateAndRegisterSDMetrics(reg)
	if err != nil {
		ln.Close()
		return fmt.Errorf("registering service discovery metrics: %w", err)
	}

	mgrCtx, mgrCancel := context.WithCancel(ctx)
	defer mgrCancel()

	httpReloadCh := make(chan chan error)
	quitCh := make(chan struct{})
	lifecycle := &sdLifecycle{
		enabled:  enableLifecycle,
		reloadCh: httpReloadCh,
		quitCh:   quitCh,
		doneCh:   mgrCtx.Done(),
	}

	metricsHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	srv := newSDServer(snap, applyRelabel, metricsHandler, lifecycle, log)

	opts := append([]func(*discovery.Manager){discovery.Name("promtool_sd_serve")}, mgrOpts...)
	mgr := discovery.NewManager(mgrCtx, log, reg, sdMetrics, opts...)
	if mgr == nil {
		ln.Close()
		return errors.New("failed to create service discovery manager")
	}

	if err := mgr.ApplyConfig(srv.managerConfig()); err != nil {
		ln.Close()
		return fmt.Errorf("applying service discovery config: %w", err)
	}

	httpServer := &http.Server{
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	performReload := func() error {
		if reloadFn == nil {
			return errors.New("reload is not configured")
		}
		log.Info("Reloading configuration")
		nextSnap, err := reloadFn()
		if err != nil {
			log.Error("Failed to reload configuration; keeping previous config", "err", err)
			return err
		}
		nextMgrCfg := srv.reload(nextSnap)
		if err := mgr.ApplyConfig(nextMgrCfg); err != nil {
			log.Error("Failed to apply reloaded service discovery configuration", "err", err)
			return err
		}
		log.Info("Reloaded HTTP-SD endpoints", "endpoints", srv.endpointPaths())
		return nil
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = mgr.Run()
	})
	wg.Go(func() {
		for {
			select {
			case <-mgrCtx.Done():
				return
			case allGroups, ok := <-mgr.SyncCh():
				if !ok {
					return
				}
				srv.update(allGroups)
			case <-reloadCh:
				_ = performReload()
			case rc := <-httpReloadCh:
				rc <- performReload()
			}
		}
	})

	nl := &notifyListener{
		Listener: ln,
		readyCh:  make(chan struct{}),
	}

	srvErrCh := make(chan error, 1)
	serveDoneCh := make(chan struct{})
	wg.Go(func() {
		defer close(serveDoneCh)
		err := web.Serve(nl, httpServer, &web.FlagConfig{WebConfigFile: &webConfigFile}, log)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErrCh <- err
		}
	})

	log.Info("Serving HTTP-SD endpoints", "address", ln.Addr().String(), "endpoints", srv.endpointPaths(), "metrics", sdMetricsPath, "relabel", applyRelabel, "enable_lifecycle", enableLifecycle)

	var serveErr error
	waitServerReadyOrDone := func() {
		// Wait until web.Serve has finished configuring httpServer (or exited) before calling Shutdown.
		select {
		case <-nl.readyCh:
		case <-serveDoneCh:
			select {
			case serveErr = <-srvErrCh:
			default:
			}
		}
	}

	select {
	case <-ctx.Done():
		waitServerReadyOrDone()
	case <-quitCh:
		log.Info("Received termination request via HTTP lifecycle API")
		waitServerReadyOrDone()
	case serveErr = <-srvErrCh:
	}

	mgrCancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil && serveErr == nil {
		serveErr = fmt.Errorf("shutting down HTTP server: %w", err)
	}

	wg.Wait()
	return serveErr
}
