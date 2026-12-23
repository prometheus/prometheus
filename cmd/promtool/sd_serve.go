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
	"github.com/prometheus/prometheus/discovery/dns"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/scrape"
)

const (
	sdJobsPath              = "/jobs/targets.json"
	sdAlertmanagersPath     = "/alertmanagers/targets.json"
	sdMetricsPath           = "/metrics"
	alertmanagerPathLbl     = "__alerts_path__"
	defaultInitialSyncGrace = 5 * time.Second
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

// sdReadinessTracker tracks full-snapshot providers that have completed an
// initial refresh, and bounded initial-sync grace deadlines for incremental
// providers (such as file, kubernetes, consul, and zookeeper).
type sdReadinessTracker struct {
	mu            sync.RWMutex
	grace         time.Duration
	reported      map[int]bool
	reportedEmpty map[int]bool
	incremental   map[int]time.Time
}

func newSDReadinessTracker(grace time.Duration) *sdReadinessTracker {
	if grace < 0 {
		grace = defaultInitialSyncGrace
	}
	return &sdReadinessTracker{
		grace:         grace,
		reported:      make(map[int]bool),
		reportedEmpty: make(map[int]bool),
		incremental:   make(map[int]time.Time),
	}
}

func (t *sdReadinessTracker) markReported(groupID int) {
	t.mu.Lock()
	t.reported[groupID] = true
	t.mu.Unlock()
}

func (t *sdReadinessTracker) hasReported(groupID int) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.reported[groupID]
}

func (t *sdReadinessTracker) markReportedEmpty(groupID int) {
	t.mu.Lock()
	t.reported[groupID] = true
	t.reportedEmpty[groupID] = true
	t.mu.Unlock()
}

func (t *sdReadinessTracker) isReportedEmpty(groupID int) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.reportedEmpty[groupID]
}

func (t *sdReadinessTracker) markIncremental(groupID int) {
	t.mu.Lock()
	t.incremental[groupID] = time.Now().Add(t.grace)
	t.mu.Unlock()
}

func (t *sdReadinessTracker) incrementalDeadline(groupID int) (time.Time, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	deadline, ok := t.incremental[groupID]
	return deadline, ok
}

func (t *sdReadinessTracker) prune(activeGroupIDs map[int]struct{}) {
	t.mu.Lock()
	for id := range t.reported {
		if _, ok := activeGroupIDs[id]; !ok {
			delete(t.reported, id)
		}
	}
	for id := range t.reportedEmpty {
		if _, ok := activeGroupIDs[id]; !ok {
			delete(t.reportedEmpty, id)
		}
	}
	for id := range t.incremental {
		if _, ok := activeGroupIDs[id]; !ok {
			delete(t.incremental, id)
		}
	}
	t.mu.Unlock()
}

// isFullSnapshotDiscoverer reports whether d emits complete target snapshots
// per send (static, refresh.Discovery-backed pollers, and kuma) rather than
// per-source incremental updates (file, kubernetes, consul, zookeeper).
func isFullSnapshotDiscoverer(cfg discovery.Config, d discovery.Discoverer) bool {
	if _, ok := cfg.(discovery.StaticConfig); ok {
		return true
	}
	if _, ok := d.(interface{ UpdateSetName(string) }); ok {
		return true
	}
	return cfg.Name() == "kuma"
}

// trackingConfig wraps a discovery.Config so sdServer can distinguish an
// unreported/failing full-snapshot provider from one that genuinely refreshed
// with 0 targets, and assign an initial-sync grace window to incremental
// providers without spawning proxy goroutines for them.
type trackingConfig struct {
	discovery.Config
	tracker *sdReadinessTracker
	groupID int

	// Started is true once a discoverer was handed over to the manager.
	started bool
	// Built is a discoverer created by build that the manager did not take yet.
	built        discovery.Discoverer
	builtSetName string
}

// build creates the discoverer that the next NewDiscoverer call returns, so
// that errors surface before the manager stops any running provider.
func (c *trackingConfig) build(opts discovery.DiscovererOptions) error {
	d, err := c.Config.NewDiscoverer(opts)
	if err != nil {
		return err
	}
	c.built = d
	c.builtSetName = opts.SetName
	return nil
}

// discard releases a built discoverer that the manager will not take. Some
// incremental providers acquire resources in NewDiscoverer and only release
// them when Run returns (e.g. the zookeeper connection), so run them with a
// canceled context.
func (c *trackingConfig) discard() {
	d := c.built
	c.built = nil
	if d == nil || isFullSnapshotDiscoverer(c.Config, d) {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	go d.Run(ctx, make(chan []*targetgroup.Group))
}

func (c *trackingConfig) NewDiscoverer(opts discovery.DiscovererOptions) (discovery.Discoverer, error) {
	if c.built == nil {
		if err := c.build(opts); err != nil {
			return nil, err
		}
	}
	d := c.built
	c.built = nil
	c.started = true
	if u, ok := d.(interface{ UpdateSetName(string) }); ok && c.builtSetName != opts.SetName {
		// The manager picks any of the set names sharing this config.
		u.UpdateSetName(opts.SetName)
	}
	if !isFullSnapshotDiscoverer(c.Config, d) {
		c.tracker.markIncremental(c.groupID)
		return d, nil
	}
	var minGroups int
	if dnsCfg, ok := c.Config.(*dns.SDConfig); ok {
		// dns.Discovery.refresh swallows lookup errors: it returns one group per
		// name that resolved, even on NXDOMAIN, and none for the names that
		// failed. Require one group per configured name before marking the
		// provider ready, so that consumers do not drop the targets of a name
		// that failed. A name that never resolves keeps the endpoint at 503.
		minGroups = len(dnsCfg.Names)
	}
	return &trackingDiscoverer{
		Discoverer: d,
		tracker:    c.tracker,
		groupID:    c.groupID,
		minGroups:  minGroups,
	}, nil
}

func (c *trackingConfig) RefreshMechanism() string {
	return sdRefreshMechanism(c.Config)
}

// sdRefreshMechanism returns the mechanism label of the refresh metrics of cfg.
func sdRefreshMechanism(cfg discovery.Config) string {
	if rm, ok := cfg.(interface{ RefreshMechanism() string }); ok {
		return rm.RefreshMechanism()
	}
	return cfg.Name()
}

type trackingDiscoverer struct {
	discovery.Discoverer
	tracker   *sdReadinessTracker
	groupID   int
	minGroups int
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
			switch {
			case len(tgs) < d.minGroups:
				// Incomplete refresh.
			case hasAnyTargets(tgs):
				d.tracker.markReported(d.groupID)
			default:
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
	logger           *slog.Logger
	relabel          bool
	initialSyncGrace time.Duration
	tracker          *sdReadinessTracker
	prevWrapped      []wrappedSDConfig
	nextGroupID      int
	metricsHandler   http.Handler
	lifecycle        *sdLifecycle

	mu            sync.RWMutex
	endpoints     []sdEndpoint
	views         []sdView
	endpointReady []bool
	groupTargets  map[int][]*targetgroup.Group
	payloads      map[string][]byte
	viewReady     map[string]bool
	startupReady  bool

	mux *http.ServeMux
}

func scrapeConfigDefaultLabels(scfg *config.ScrapeConfig) map[string]string {
	lb := labels.NewBuilder(labels.EmptyLabels())
	scrape.PopulateDiscoveredLabels(lb, scfg, nil, nil)
	res := lb.Labels()
	defaults := make(map[string]string, res.Len())
	res.Range(func(l labels.Label) {
		defaults[l.Name] = l.Value
	})
	return defaults
}

func alertmanagerConfigDefaultLabels(amcfg *config.AlertmanagerConfig) map[string]string {
	return map[string]string{
		model.SchemeLabel:   amcfg.Scheme,
		alertmanagerPathLbl: path.Join("/", amcfg.PathPrefix, fmt.Sprintf("/api/%v/alerts", string(amcfg.APIVersion))),
	}
}

// escapeSDJobName escapes a job name for a single URL path segment, including
// "." and ".." so http.ServeMux does not clean and redirect them.
func escapeSDJobName(jobName string) string {
	switch jobName {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	default:
		return url.PathEscape(jobName)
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
		escapedJob := escapeSDJobName(scfg.JobName)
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
				groupID:      -1,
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
				groupID:  -1,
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
		logger:           log,
		relabel:          applyRelabel,
		initialSyncGrace: defaultInitialSyncGrace,
		metricsHandler:   metricsHandler,
		lifecycle:        lifecycle,
		endpoints:        endpoints,
		views:            views,
		endpointReady:    make([]bool, len(endpoints)),
		groupTargets:     make(map[int][]*targetgroup.Group),
		payloads:         payloads,
		viewReady:        viewReady,
		startupReady:     viewReady[sdJobsPath] && viewReady[sdAlertmanagersPath],
		mux:              http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *sdServer) isStartupReady() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.startupReady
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
		if !s.isStartupReady() {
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
	return jobsPrefix + escapeSDJobName(jobName) + suffix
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

type sdStagedReload struct {
	endpoints      []sdEndpoint
	views          []sdView
	wrapped        []wrappedSDConfig
	mgrCfg         map[string]discovery.Configs
	activeGroupIDs map[int]struct{}
}

func (s *sdServer) buildManagerConfigLocked(endpoints []sdEndpoint) (map[string]discovery.Configs, []wrappedSDConfig, map[int]struct{}) {
	if s.tracker == nil {
		s.tracker = newSDReadinessTracker(s.initialSyncGrace)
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

	return cfg, newGroups, activeGroupIDs
}

func (s *sdServer) managerConfig() map[string]discovery.Configs {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, wrapped, activeGroupIDs := s.buildManagerConfigLocked(s.endpoints)
	s.prevWrapped = wrapped
	s.tracker.prune(activeGroupIDs)
	return cfg
}

// buildDiscoverers creates the discoverers of all groups that are not running
// yet. If any of them fails, it releases the others and returns the errors, and
// the groups must not be passed to the manager.
func (s *sdServer) buildDiscoverers(endpoints []sdEndpoint, groups []wrappedSDConfig, sdMetrics *discovery.SDMetrics) error {
	var (
		errs  []error
		built []*trackingConfig
	)
	for _, g := range groups {
		c := g.wrapped
		if c.started {
			continue
		}
		epIdx := slices.IndexFunc(endpoints, func(ep sdEndpoint) bool { return ep.groupID == c.groupID })
		setName := endpoints[epIdx].key
		if err := c.build(discovery.DiscovererOptions{
			Logger:  s.logger.With("discovery", c.Name(), "config", setName),
			Metrics: sdMetrics.MechanismMetrics[c.Name()],
			SetName: setName,
		}); err != nil {
			errs = append(errs, fmt.Errorf("%s (%s): %w", c.Name(), setName, err))
			continue
		}
		built = append(built, c)
	}
	if len(errs) == 0 {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range built {
		mechanism := c.RefreshMechanism()
		// Creating a discoverer also creates its refresh metrics. Delete them
		// unless they are shared with an active endpoint.
		if !slices.ContainsFunc(s.endpoints, func(ep sdEndpoint) bool {
			return ep.key == c.builtSetName && sdRefreshMechanism(ep.sdConfig) == mechanism
		}) {
			sdMetrics.RefreshManager.DeleteLabelValues(mechanism, c.builtSetName)
		}
		c.discard()
	}
	return errors.Join(errs...)
}

// prepareReload constructs endpoints, views, and discovery manager config for
// snap without mutating active server state, so the reload can be abandoned if
// buildDiscoverers fails.
func (s *sdServer) prepareReload(snap sdConfigSnapshot) sdStagedReload {
	newEndpoints, newViews := buildEndpointsAndViews(snap)

	s.mu.Lock()
	defer s.mu.Unlock()

	mgrCfg, wrapped, activeGroupIDs := s.buildManagerConfigLocked(newEndpoints)
	return sdStagedReload{
		endpoints:      newEndpoints,
		views:          newViews,
		wrapped:        wrapped,
		mgrCfg:         mgrCfg,
		activeGroupIDs: activeGroupIDs,
	}
}

// commitReload swaps the active endpoints and views for a staged reload while
// preserving trackingConfig instances and rebuilding ready views immediately
// from cached target groups before releasing s.mu.
func (s *sdServer) commitReload(staged sdStagedReload) {
	s.mu.Lock()
	defer s.mu.Unlock()

	prevReadyByGroup := make(map[int]bool, len(s.endpoints))
	for i, ep := range s.endpoints {
		if s.endpointReady[i] {
			prevReadyByGroup[ep.groupID] = true
		}
	}

	for id := range s.groupTargets {
		if _, ok := staged.activeGroupIDs[id]; !ok {
			delete(s.groupTargets, id)
		}
	}

	newEndpointReady := make([]bool, len(staged.endpoints))
	for i, ep := range staged.endpoints {
		if prevReadyByGroup[ep.groupID] {
			newEndpointReady[i] = true
		}
	}

	newPayloads, newViewReady := s.buildViews(staged.endpoints, staged.views, newEndpointReady, func(_ int, ep sdEndpoint) []*targetgroup.Group {
		return s.groupTargets[ep.groupID]
	})

	s.endpoints = staged.endpoints
	s.views = staged.views
	s.endpointReady = newEndpointReady
	s.payloads = newPayloads
	s.viewReady = newViewReady
	s.prevWrapped = staged.wrapped
	if s.viewReady[sdJobsPath] && s.viewReady[sdAlertmanagersPath] {
		s.startupReady = true
	}
	if s.tracker != nil {
		s.tracker.prune(staged.activeGroupIDs)
	}
}

func (s *sdServer) update(allGroups map[string][]*targetgroup.Group) {
	s.reconcile(allGroups, time.Now())
}

func (s *sdServer) flushGraceDeadlines() {
	s.reconcile(nil, time.Now())
}

func (s *sdServer) nextGraceDelay(now time.Time) (time.Duration, bool) {
	if s.tracker == nil {
		return 0, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var (
		earliest time.Time
		found    bool
	)
	for i, ep := range s.endpoints {
		if s.endpointReady[i] {
			continue
		}
		deadline, ok := s.tracker.incrementalDeadline(ep.groupID)
		if !ok {
			continue
		}
		if !found || deadline.Before(earliest) {
			earliest = deadline
			found = true
		}
	}
	if !found {
		return 0, false
	}
	return max(earliest.Sub(now), 0), true
}

func (s *sdServer) reconcile(allGroups map[string][]*targetgroup.Group, now time.Time) {
	s.mu.RLock()
	endpoints := slices.Clone(s.endpoints)
	views := slices.Clone(s.views)
	nextEndpointReady := slices.Clone(s.endpointReady)
	groupTargets := maps.Clone(s.groupTargets)
	s.mu.RUnlock()

	endpointTgs := make([][]*targetgroup.Group, len(endpoints))
	for i, ep := range endpoints {
		var (
			tgs      []*targetgroup.Group
			present  bool
			deadline time.Time
			isInc    bool
		)
		if s.tracker != nil && ep.groupID >= 0 {
			deadline, isInc = s.tracker.incrementalDeadline(ep.groupID)
		}

		if allGroups != nil {
			tgs, present = allGroups[ep.key]
			switch {
			case !present:
				// An in-flight pre-reload snapshot may not contain a renamed endpoint's new key;
				// preserve cached targets for its groupID rather than wiping the view to [].
				if ep.groupID >= 0 {
					tgs = groupTargets[ep.groupID]
				}
			case s.tracker != nil && ep.groupID >= 0 && !isInc && !s.tracker.hasReported(ep.groupID):
				// Ignore pre-reload targets under a reused positional key until this
				// full-snapshot provider sends its own update.
				tgs = groupTargets[ep.groupID]
			default:
				if ep.groupID >= 0 {
					groupTargets[ep.groupID] = tgs
				}
			}
		} else if ep.groupID >= 0 {
			tgs = groupTargets[ep.groupID]
		}
		endpointTgs[i] = tgs

		if !nextEndpointReady[i] {
			if s.tracker != nil {
				if isInc {
					if !now.Before(deadline) {
						nextEndpointReady[i] = true
						if !hasAnyTargets(tgs) {
							s.logger.Warn("Incremental service discovery initial sync grace period elapsed with no targets", "endpoint", ep.path, "provider", ep.sdConfig.Name())
						}
					}
				} else if s.tracker.hasReported(ep.groupID) && (hasAnyTargets(tgs) || s.tracker.isReportedEmpty(ep.groupID)) {
					nextEndpointReady[i] = true
				}
			} else if hasAnyTargets(tgs) || present {
				nextEndpointReady[i] = true
			}
		}
	}

	newPayloads, newViewReady := s.buildViews(endpoints, views, nextEndpointReady, func(i int, _ sdEndpoint) []*targetgroup.Group {
		return endpointTgs[i]
	})

	s.mu.Lock()
	copy(s.endpointReady, nextEndpointReady)
	if allGroups != nil {
		maps.Copy(s.groupTargets, groupTargets)
	}
	maps.Copy(s.viewReady, newViewReady)
	maps.Copy(s.payloads, newPayloads)
	if s.viewReady[sdJobsPath] && s.viewReady[sdAlertmanagersPath] {
		s.startupReady = true
	}
	s.mu.Unlock()
}

func (s *sdServer) buildViews(
	endpoints []sdEndpoint,
	views []sdView,
	endpointReady []bool,
	tgsForEndpoint func(i int, ep sdEndpoint) []*targetgroup.Group,
) (map[string][]byte, map[string]bool) {
	lb := labels.NewBuilder(labels.EmptyLabels())
	epTargets := make([][]sdTarget, len(endpoints))
	for i, ep := range endpoints {
		if !endpointReady[i] {
			continue
		}
		tgs := tgsForEndpoint(i, ep)
		if s.relabel {
			epTargets[i] = s.collectRelabeledTargets(ep, tgs, lb)
		} else {
			epTargets[i] = collectRawTargets(tgs)
		}
	}

	emptyJSON := []byte("[]")
	newPayloads := make(map[string][]byte, len(views))
	newViewReady := make(map[string]bool, len(views))
	for _, v := range views {
		ready := true
		for _, epIdx := range v.endpoints {
			if !endpointReady[epIdx] {
				ready = false
				break
			}
		}
		newViewReady[v.path] = ready
		if !ready {
			newPayloads[v.path] = emptyJSON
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
			newPayloads[v.path] = emptyJSON
			continue
		}
		newPayloads[v.path] = data
	}
	return newPayloads, newViewReady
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
	if v, ok := target[ln]; ok {
		return v != ""
	}
	return groupLabels[ln] != ""
}

// hasRawAlertmanagerDefaultLabel reports whether an alertmanager default label
// originated from groupLabels rather than amConfig. Because target[ln] is
// overwritten by config defaults before groupLabels are merged (matching
// notifier.AlertmanagerFromGroup), a raw value only survives when target omits
// ln and groupLabels sets it to a non-empty value.
func hasRawAlertmanagerDefaultLabel(target, groupLabels model.LabelSet, name string) bool {
	ln := model.LabelName(name)
	if _, ok := target[ln]; ok {
		return false
	}
	return groupLabels[ln] != ""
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
			if addr == "" {
				s.logger.Warn("Skipping alertmanager target after relabeling", "endpoint", ep.path, "err", errors.New("no address"))
				continue
			}
			if err := config.CheckTargetAddress(model.LabelValue(addr)); err != nil {
				s.logger.Warn("Skipping alertmanager target after relabeling", "endpoint", ep.path, "err", err)
				continue
			}

			res := lb.Labels()
			if err := res.Validate(func(l labels.Label) error {
				if strings.HasPrefix(l.Name, model.MetaLabelPrefix) {
					return nil
				}
				if !model.LabelValue(l.Value).IsValid() {
					return fmt.Errorf("invalid label value for %q: %q", l.Name, l.Value)
				}
				return nil
			}); err != nil {
				s.logger.Warn("Skipping alertmanager target after relabeling", "endpoint", ep.path, "err", err)
				continue
			}

			lbls := make(map[string]string, res.Len())
			res.Range(func(l labels.Label) {
				if l.Name == model.AddressLabel || strings.HasPrefix(l.Name, model.MetaLabelPrefix) {
					return
				}
				if defVal, isDefault := ep.defaults[l.Name]; isDefault && l.Value == defVal && !hasRawAlertmanagerDefaultLabel(target, tg.Labels, l.Name) {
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

	reg := prometheus.NewRegistry()
	if err := discovery.RegisterK8sClientMetricsWithPrometheus(reg); err != nil {
		fmt.Fprintln(os.Stderr, "Cannot register Kubernetes discovery client metrics:", err)
		return failureExitCode
	}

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

	runCfg := sdRunConfig{
		webConfigFile:    webConfigFile,
		enableLifecycle:  enableLifecycle,
		applyRelabel:     applyRelabel,
		initialSyncGrace: defaultInitialSyncGrace,
		registry:         reg,
	}
	if err := runSDServer(ctx, ln, snap, reloadCh, reloadFn, runCfg, log); err != nil {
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

type sdRunConfig struct {
	webConfigFile    string
	enableLifecycle  bool
	applyRelabel     bool
	initialSyncGrace time.Duration
	registry         *prometheus.Registry
	mgrOpts          []func(*discovery.Manager)
}

func runSDServer(
	ctx context.Context,
	ln net.Listener,
	snap sdConfigSnapshot,
	reloadCh <-chan struct{},
	reloadFn func() (sdConfigSnapshot, error),
	runCfg sdRunConfig,
	log *slog.Logger,
) error {
	defer ln.Close()

	reg := runCfg.registry
	if reg == nil {
		reg = prometheus.NewRegistry()
	}
	sdMetrics, err := discovery.CreateAndRegisterSDMetrics(reg)
	if err != nil {
		return fmt.Errorf("registering service discovery metrics: %w", err)
	}

	mgrCtx, mgrCancel := context.WithCancel(ctx)
	defer mgrCancel()

	httpReloadCh := make(chan chan error)
	quitCh := make(chan struct{})
	lifecycle := &sdLifecycle{
		enabled:  runCfg.enableLifecycle,
		reloadCh: httpReloadCh,
		quitCh:   quitCh,
		doneCh:   mgrCtx.Done(),
	}

	metricsHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	srv := newSDServer(snap, runCfg.applyRelabel, metricsHandler, lifecycle, log)
	if runCfg.initialSyncGrace > 0 {
		srv.initialSyncGrace = runCfg.initialSyncGrace
	}

	opts := append([]func(*discovery.Manager){discovery.Name("promtool_sd_serve")}, runCfg.mgrOpts...)
	mgr := discovery.NewManager(mgrCtx, log, reg, sdMetrics, opts...)
	if mgr == nil {
		return errors.New("failed to create service discovery manager")
	}

	mgrCfg := srv.managerConfig()
	if err := srv.buildDiscoverers(srv.endpoints, srv.prevWrapped, sdMetrics); err != nil {
		return fmt.Errorf("creating service discovery providers: %w", err)
	}
	if err := mgr.ApplyConfig(mgrCfg); err != nil {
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
		staged := srv.prepareReload(nextSnap)
		if err := srv.buildDiscoverers(staged.endpoints, staged.wrapped, sdMetrics); err != nil {
			log.Error("Failed to create reloaded service discovery providers; keeping previous config", "err", err)
			return err
		}
		// ApplyConfig cannot fail to create a provider at this point.
		if err := mgr.ApplyConfig(staged.mgrCfg); err != nil {
			log.Error("Failed to apply reloaded service discovery configuration", "err", err)
			return err
		}
		srv.commitReload(staged)
		log.Info("Reloaded HTTP-SD endpoints", "endpoints", srv.endpointPaths())
		return nil
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = mgr.Run()
	})
	wg.Go(func() {
		var (
			graceTimer *time.Timer
			graceCh    <-chan time.Time
		)
		stopGraceTimer := func() {
			if graceTimer == nil {
				return
			}
			if !graceTimer.Stop() {
				select {
				case <-graceTimer.C:
				default:
				}
			}
			graceTimer = nil
			graceCh = nil
		}
		defer stopGraceTimer()

		resetGraceTimer := func() {
			stopGraceTimer()
			if delay, ok := srv.nextGraceDelay(time.Now()); ok {
				graceTimer = time.NewTimer(delay)
				graceCh = graceTimer.C
			}
		}

		resetGraceTimer()
		for {
			select {
			case <-mgrCtx.Done():
				return
			case allGroups, ok := <-mgr.SyncCh():
				if !ok {
					return
				}
				srv.update(allGroups)
				resetGraceTimer()
			case <-graceCh:
				graceTimer = nil
				graceCh = nil
				srv.flushGraceDeadlines()
				resetGraceTimer()
			case <-reloadCh:
				_ = performReload()
				resetGraceTimer()
			case rc := <-httpReloadCh:
				rc <- performReload()
				resetGraceTimer()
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
		webConfigFile := runCfg.webConfigFile
		err := web.Serve(nl, httpServer, &web.FlagConfig{WebConfigFile: &webConfigFile}, log)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErrCh <- err
		}
	})

	log.Info("Serving HTTP-SD endpoints", "address", ln.Addr().String(), "endpoints", srv.endpointPaths(), "metrics", sdMetricsPath, "relabel", runCfg.applyRelabel, "enable_lifecycle", runCfg.enableLifecycle)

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
	// Exceed net/http's 5-6s StateNew idle-connection threshold (Go #22682) so
	// unopened/speculative keep-alive connections do not cause false timeouts.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		_ = httpServer.Close()
		if serveErr == nil {
			serveErr = fmt.Errorf("shutting down HTTP server: %w", err)
		}
	}

	wg.Wait()
	return serveErr
}
