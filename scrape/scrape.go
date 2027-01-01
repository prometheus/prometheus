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

package scrape

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unique"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	config_util "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/version"
	"go.opentelemetry.io/contrib/instrumentation/net/http/httptrace/otelhttptrace"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/model/textparse"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/logging"
	"github.com/prometheus/prometheus/util/pool"
)

var aOptionRejectEarlyOOO = storage.AppendOptions{DiscardOutOfOrder: true}

// ScrapeTimestampTolerance is the tolerance for scrape appends timestamps
// alignment, to enable better compression at the TSDB level.
// See https://github.com/prometheus/prometheus/issues/7846
var ScrapeTimestampTolerance = 2 * time.Millisecond

// AlignScrapeTimestamps enables the tolerance for scrape appends timestamps described above.
var AlignScrapeTimestamps = true

var errNameLabelMandatory = fmt.Errorf("missing metric name (%s label)", model.MetricNameLabel)

var _ FailureLogger = (*logging.JSONFileLogger)(nil)

// FailureLogger is an interface that can be used to log all failed
// scrapes.
type FailureLogger interface {
	slog.Handler
	io.Closer
}

// scrapePool manages scrapes for sets of targets.
type scrapePool struct {
	appendable   storage.Appendable
	appendableV2 storage.AppendableV2
	logger       *slog.Logger
	ctx          context.Context
	cancel       context.CancelFunc
	options      *Options

	// mtx must not be taken after targetMtx.
	mtx    sync.Mutex
	config *config.ScrapeConfig
	client *http.Client
	// unixSocketClients caches dedicated HTTP clients for targets scraped
	// through a unix domain socket, keyed by socket path. See clientForTarget.
	unixSocketClients map[string]*http.Client
	loops             map[uint64]loop

	symbolTable           *labels.SymbolTable
	lastSymbolTableCheck  time.Time
	initialSymbolTableLen int

	targetMtx sync.Mutex
	// activeTargets and loops must always be synchronized to have the same
	// set of hashes.
	activeTargets       map[uint64]*Target
	droppedTargets      []*Target // Subject to KeepDroppedTargets limit.
	droppedTargetsCount int       // Count of all dropped targets.
	scrapeFailureLogger FailureLogger

	// newLoop injection for testing purposes.
	injectTestNewLoop func(scrapeLoopOptions) loop

	metrics    *scrapeMetrics
	buffers    *pool.Pool
	offsetSeed uint64
}

type labelLimits struct {
	labelLimit            int
	labelNameLengthLimit  int
	labelValueLengthLimit int
}

const maxAheadTime = 10 * time.Minute

// returning an empty label set is interpreted as "drop".
// TODO(bwplotka): Remove labelsMutator in favor of labelsAndMetadataMutator once metadata-relabeling is stable.
type labelsMutator func(labels.Labels) labels.Labels

// labelsAndMetadataMutator mutates both the label set and metadata of a scraped sample.
// Returning an empty label set is interpreted as "drop".
type labelsAndMetadataMutator func(labels.Labels, metadata.Metadata) (labels.Labels, metadata.Metadata)

// scrapeLoopAppendAdapter allows support for multiple storage.Appender versions.
type scrapeLoopAppendAdapter interface {
	Commit() error
	Rollback() error

	addReportSample(s reportSample, t int64, v float64, b *labels.Builder, rejectOOO bool) error
	append(b []byte, contentType string, ts time.Time) (total, added, seriesAdded int, err error)
}

func newScrapePool(
	cfg *config.ScrapeConfig,
	appendable storage.Appendable,
	appendableV2 storage.AppendableV2,
	offsetSeed uint64,
	logger *slog.Logger,
	buffers *pool.Pool,
	options *Options,
	metrics *scrapeMetrics,
) (*scrapePool, error) {
	if logger == nil {
		logger = promslog.NewNopLogger()
	}
	if buffers == nil {
		buffers = pool.New(1e3, 1e6, 3, func(sz int) any { return make([]byte, 0, sz) })
	}

	client, err := newScrapeClient(cfg.HTTPClientConfig, cfg.JobName, options.HTTPClientOptions...)
	if err != nil {
		return nil, err
	}

	// Validate scheme so we don't need to do it later.
	// We also do it on scrapePool.reload(...)

	if _, err = config.ToEscapingScheme(cfg.MetricNameEscapingScheme, cfg.MetricNameValidationScheme); err != nil {
		return nil, fmt.Errorf("invalid metric name escaping scheme, %w", err)
	}

	symbols := labels.NewSymbolTable()
	ctx, cancel := context.WithCancel(context.Background())
	sp := &scrapePool{
		appendable:           appendable,
		appendableV2:         appendableV2,
		logger:               logger,
		ctx:                  ctx,
		cancel:               cancel,
		options:              options,
		config:               cfg,
		client:               client,
		loops:                map[uint64]loop{},
		symbolTable:          symbols,
		lastSymbolTableCheck: time.Now(),
		activeTargets:        map[uint64]*Target{},
		metrics:              metrics,
		buffers:              buffers,
		offsetSeed:           offsetSeed,
	}
	sp.metrics.targetScrapePoolTargetLimit.WithLabelValues(sp.config.JobName).Set(float64(sp.config.TargetLimit))
	return sp, nil
}

func (sp *scrapePool) newLoop(opts scrapeLoopOptions) loop {
	if sp.injectTestNewLoop != nil {
		return sp.injectTestNewLoop(opts)
	}
	return newScrapeLoop(opts)
}

// clientForTarget returns the HTTP client that scrapes of the given target
// must use. Targets scraped through a unix domain socket get a dedicated
// client per socket path: the HTTP transport pools idle connections by
// scheme and host:port only, so sharing one client across sockets could
// reuse a connection dialed to one socket for a target on another one.
// Must be called with sp.mtx held.
func (sp *scrapePool) clientForTarget(t *Target) *http.Client {
	socketPath := t.labels.Get(UnixSocketLabel)
	if socketPath == "" {
		return sp.client
	}
	if client, ok := sp.unixSocketClients[socketPath]; ok {
		return client
	}
	client, err := newUnixSocketScrapeClient(socketPath, sp.config.HTTPClientConfig, sp.config.JobName, sp.options.HTTPClientOptions...)
	if err != nil {
		// The same configuration was already used to build sp.client, so
		// this should never happen. Fail the target's scrapes rather than
		// falling back to the shared client, which would silently dial the
		// target's __address__ over TCP instead of the socket.
		sp.logger.Error("Failed to create unix socket scrape client", "socket_path", socketPath, "err", err)
		client = &http.Client{Transport: failingRoundTripper{err: fmt.Errorf("creating unix socket scrape client for %q: %w", socketPath, err)}}
	}
	if sp.unixSocketClients == nil {
		sp.unixSocketClients = make(map[string]*http.Client)
	}
	sp.unixSocketClients[socketPath] = client
	return client
}

func (sp *scrapePool) ActiveTargets() []*Target {
	sp.targetMtx.Lock()
	defer sp.targetMtx.Unlock()

	var tActive []*Target
	for _, t := range sp.activeTargets {
		tActive = append(tActive, t)
	}
	return tActive
}

// Return dropped targets, subject to KeepDroppedTargets limit.
func (sp *scrapePool) DroppedTargets() []*Target {
	sp.targetMtx.Lock()
	defer sp.targetMtx.Unlock()
	return sp.droppedTargets
}

func (sp *scrapePool) DroppedTargetsCount() int {
	sp.targetMtx.Lock()
	defer sp.targetMtx.Unlock()
	return sp.droppedTargetsCount
}

func (sp *scrapePool) SetScrapeFailureLogger(l FailureLogger) {
	sp.targetMtx.Lock()
	defer sp.targetMtx.Unlock()
	if l != nil {
		l = slog.New(l).With("job_name", sp.config.JobName).Handler().(FailureLogger)
	}
	sp.scrapeFailureLogger = l

	for _, s := range sp.loops {
		s.setScrapeFailureLogger(sp.scrapeFailureLogger)
	}
}

// stop terminates all scrape loops and returns after they all terminated.
func (sp *scrapePool) stop() {
	sp.mtx.Lock()
	defer sp.mtx.Unlock()
	var wg sync.WaitGroup

	sp.targetMtx.Lock()

	for fp, l := range sp.loops {
		wg.Add(1)

		go func(l loop) {
			l.stop()
			wg.Done()
		}(l)

		delete(sp.loops, fp)
		delete(sp.activeTargets, fp)
	}

	sp.targetMtx.Unlock()

	wg.Wait()
	// Cancel the context after all loops have stopped. This is required for
	// scrapeOnShutdown to work properly, as the shutdown scrape uses this
	// context (via sl.parentCtx) and would fail if the context was cancelled early.
	sp.cancel()
	sp.client.CloseIdleConnections()
	for _, c := range sp.unixSocketClients {
		c.CloseIdleConnections()
	}

	if sp.config != nil {
		sp.metrics.targetScrapePoolSyncsCounter.DeleteLabelValues(sp.config.JobName)
		sp.metrics.targetScrapePoolTargetLimit.DeleteLabelValues(sp.config.JobName)
		sp.metrics.targetScrapePoolTargetsAdded.DeleteLabelValues(sp.config.JobName)
		sp.metrics.targetScrapePoolSymbolTableItems.DeleteLabelValues(sp.config.JobName)
		sp.metrics.targetSyncIntervalLength.DeleteLabelValues(sp.config.JobName)
		sp.metrics.targetSyncIntervalLengthHistogram.DeleteLabelValues(sp.config.JobName)
		sp.metrics.targetSyncFailed.DeleteLabelValues(sp.config.JobName)
	}
}

// reload the scrape pool with the given scrape configuration. The target state is preserved
// but all scrape loops are restarted with the new scrape configuration.
// This method returns after all scrape loops that were stopped have stopped scraping.
func (sp *scrapePool) reload(cfg *config.ScrapeConfig) error {
	sp.mtx.Lock()
	defer sp.mtx.Unlock()
	sp.metrics.targetScrapePoolReloads.Inc()
	start := time.Now()

	client, err := newScrapeClient(cfg.HTTPClientConfig, cfg.JobName, sp.options.HTTPClientOptions...)
	if err != nil {
		sp.metrics.targetScrapePoolReloadsFailed.Inc()
		return err
	}

	// Validate scheme so we don't need to do it later.

	if _, err = config.ToEscapingScheme(cfg.MetricNameEscapingScheme, cfg.MetricNameValidationScheme); err != nil {
		return fmt.Errorf("scrapePool.reload: invalid metric name escaping scheme, %w", err)
	}

	reuseCache := reusableCache(sp.config, cfg)
	sp.config = cfg
	oldClient := sp.client
	sp.client = client
	// The new configuration may change the HTTP client settings, so the
	// per-socket clients are rebuilt by restartLoops below.
	oldUnixSocketClients := sp.unixSocketClients
	sp.unixSocketClients = nil
	sp.metrics.targetScrapePoolTargetLimit.WithLabelValues(sp.config.JobName).Set(float64(sp.config.TargetLimit))

	sp.restartLoops(reuseCache)
	oldClient.CloseIdleConnections()
	for _, c := range oldUnixSocketClients {
		c.CloseIdleConnections()
	}
	sp.metrics.targetReloadIntervalLength.WithLabelValues(time.Duration(sp.config.ScrapeInterval).String()).Observe(
		time.Since(start).Seconds(),
	)
	return nil
}

func (sp *scrapePool) restartLoops(reuseCache bool) {
	var wg sync.WaitGroup
	sp.targetMtx.Lock()

	forcedErr := sp.refreshTargetLimitErr()
	scrapeFailureLogger := sp.scrapeFailureLogger
	for fp, oldLoop := range sp.loops {
		var cache *scrapeCache
		if oc := oldLoop.getCache(); reuseCache && oc != nil {
			oldLoop.disableEndOfRunStalenessMarkers()
			cache = oc
		} else {
			cache = newScrapeCache(sp.metrics)
		}

		t := sp.activeTargets[fp]
		targetInterval, targetTimeout, err := t.intervalAndTimeout(
			time.Duration(sp.config.ScrapeInterval),
			time.Duration(sp.config.ScrapeTimeout),
		)
		escapingScheme, _ := config.ToEscapingScheme(sp.config.MetricNameEscapingScheme, sp.config.MetricNameValidationScheme)
		newLoop := sp.newLoop(scrapeLoopOptions{
			target: t,
			scraper: &targetScraper{
				Target:               t,
				client:               sp.clientForTarget(t),
				timeout:              targetTimeout,
				bodySizeLimit:        int64(sp.config.BodySizeLimit),
				acceptHeader:         acceptHeader(sp.config.ScrapeProtocols, escapingScheme),
				acceptEncodingHeader: acceptEncodingHeader(sp.config.EnableCompression, sp.options.EnableZstdScrape),
				enableZstd:           sp.options.EnableZstdScrape,
				reportExtraMetrics:   sp.config.ExtraScrapeMetricsEnabled(),
				logger:               sp.logger,
				metrics:              sp.metrics,
			},
			cache:    cache,
			interval: targetInterval,
			timeout:  targetTimeout,
			sp:       sp,
		})
		if err != nil {
			newLoop.setForcedError(err)
		}
		wg.Add(1)

		go func(oldLoop, newLoop loop) {
			oldLoop.stop()
			wg.Done()

			newLoop.setForcedError(forcedErr)
			newLoop.setScrapeFailureLogger(scrapeFailureLogger)
			newLoop.run(nil)
		}(oldLoop, newLoop)

		sp.loops[fp] = newLoop
	}

	sp.targetMtx.Unlock()

	wg.Wait()
}

// Must be called with sp.mtx held.
func (sp *scrapePool) checkSymbolTable() {
	// Here we take steps to clear out the symbol table if it has grown a lot.
	// After waiting some time for things to settle, we take the size of the symbol-table.
	// If, after some more time, the table has grown to twice that size, we start a new one.
	const minTimeToCleanSymbolTable = 5 * time.Minute
	if time.Since(sp.lastSymbolTableCheck) > minTimeToCleanSymbolTable {
		if sp.initialSymbolTableLen == 0 {
			sp.initialSymbolTableLen = sp.symbolTable.Len()
		} else if sp.symbolTable.Len() > 2*sp.initialSymbolTableLen {
			sp.symbolTable = labels.NewSymbolTable()
			sp.initialSymbolTableLen = 0
			sp.restartLoops(false) // To drop all caches.
		}
		sp.lastSymbolTableCheck = time.Now()
	}
}

// Sync converts target groups into actual scrape targets and synchronizes
// the currently running scraper with the resulting set and returns all scraped and dropped targets.
func (sp *scrapePool) Sync(tgs []*targetgroup.Group) {
	sp.mtx.Lock()
	defer sp.mtx.Unlock()
	start := time.Now()

	sp.targetMtx.Lock()
	var all []*Target
	var targets []*Target
	lb := labels.NewBuilderWithSymbolTable(sp.symbolTable)
	sp.droppedTargets = []*Target{}
	sp.droppedTargetsCount = 0
	for _, tg := range tgs {
		targets, failures := TargetsFromGroup(tg, sp.config, targets, lb)
		for _, err := range failures {
			sp.logger.Error("Creating target failed", "err", err)
		}
		sp.metrics.targetSyncFailed.WithLabelValues(sp.config.JobName).Add(float64(len(failures)))
		for _, t := range targets {
			// Replicate .Labels().IsEmpty() with a loop here to avoid generating garbage.
			nonEmpty := false
			t.LabelsRange(func(labels.Label) { nonEmpty = true })
			switch {
			case nonEmpty:
				all = append(all, t)
			default:
				if sp.config.KeepDroppedTargets == 0 || uint(len(sp.droppedTargets)) < sp.config.KeepDroppedTargets {
					sp.droppedTargets = append(sp.droppedTargets, t)
				}
				sp.droppedTargetsCount++
			}
		}
	}
	sp.metrics.targetScrapePoolSymbolTableItems.WithLabelValues(sp.config.JobName).Set(float64(sp.symbolTable.Len()))
	sp.targetMtx.Unlock()
	sp.sync(all)
	sp.checkSymbolTable()

	sp.metrics.targetSyncIntervalLength.WithLabelValues(sp.config.JobName).Observe(
		time.Since(start).Seconds(),
	)
	sp.metrics.targetSyncIntervalLengthHistogram.WithLabelValues(sp.config.JobName).Observe(
		time.Since(start).Seconds(),
	)
	sp.metrics.targetScrapePoolSyncsCounter.WithLabelValues(sp.config.JobName).Inc()
}

// sync takes a list of potentially duplicated targets, deduplicates them, starts
// scrape loops for new targets, and stops scrape loops for disappeared targets.
// It returns after all stopped scrape loops terminated.
func (sp *scrapePool) sync(targets []*Target) {
	uniqueLoops := make(map[uint64]loop)

	sp.targetMtx.Lock()
	escapingScheme, _ := config.ToEscapingScheme(sp.config.MetricNameEscapingScheme, sp.config.MetricNameValidationScheme)
	var socketsInUse map[string]struct{}
	for _, t := range targets {
		hash := t.hash()

		if socketPath := t.labels.Get(UnixSocketLabel); socketPath != "" {
			if socketsInUse == nil {
				socketsInUse = make(map[string]struct{})
			}
			socketsInUse[socketPath] = struct{}{}
		}

		if _, ok := sp.activeTargets[hash]; !ok {
			// The scrape interval and timeout labels are set to the config's values initially,
			// so whether changed via relabeling or not, they'll exist and hold the correct values
			// for every target.
			var err error
			targetInterval, targetTimeout, err := t.intervalAndTimeout(
				time.Duration(sp.config.ScrapeInterval),
				time.Duration(sp.config.ScrapeTimeout),
			)
			l := sp.newLoop(scrapeLoopOptions{
				target: t,
				scraper: &targetScraper{
					Target:               t,
					client:               sp.clientForTarget(t),
					timeout:              targetTimeout,
					bodySizeLimit:        int64(sp.config.BodySizeLimit),
					acceptHeader:         acceptHeader(sp.config.ScrapeProtocols, escapingScheme),
					acceptEncodingHeader: acceptEncodingHeader(sp.config.EnableCompression, sp.options.EnableZstdScrape),
					enableZstd:           sp.options.EnableZstdScrape,
					reportExtraMetrics:   sp.config.ExtraScrapeMetricsEnabled(),
					logger:               sp.logger,
					metrics:              sp.metrics,
				},
				cache:    newScrapeCache(sp.metrics),
				interval: targetInterval,
				timeout:  targetTimeout,
				sp:       sp,
			})
			if err != nil {
				l.setForcedError(err)
			}
			l.setScrapeFailureLogger(sp.scrapeFailureLogger)

			sp.activeTargets[hash] = t
			sp.loops[hash] = l

			uniqueLoops[hash] = l
		} else {
			// This might be a duplicated target.
			if _, ok := uniqueLoops[hash]; !ok {
				uniqueLoops[hash] = nil
			}
			// Need to keep the most updated ScrapeConfig for
			// displaying labels in the Service Discovery web page.
			sp.activeTargets[hash].SetScrapeConfig(sp.config, t.tLabels, t.tgLabels)
		}
	}

	var wg sync.WaitGroup

	// Stop and remove old targets and scraper loops.
	for hash := range sp.activeTargets {
		if _, ok := uniqueLoops[hash]; !ok {
			wg.Add(1)
			go func(l loop) {
				l.stop()
				wg.Done()
			}(sp.loops[hash])

			delete(sp.loops, hash)
			delete(sp.activeTargets, hash)
		}
	}

	// Drop cached unix socket clients whose socket is no longer scraped by
	// any target.
	for socketPath, client := range sp.unixSocketClients {
		if _, ok := socketsInUse[socketPath]; !ok {
			client.CloseIdleConnections()
			delete(sp.unixSocketClients, socketPath)
		}
	}

	sp.targetMtx.Unlock()

	sp.metrics.targetScrapePoolTargetsAdded.WithLabelValues(sp.config.JobName).Set(float64(len(uniqueLoops)))
	forcedErr := sp.refreshTargetLimitErr()
	for _, l := range sp.loops {
		l.setForcedError(forcedErr)
	}
	for _, l := range uniqueLoops {
		if l != nil {
			go l.run(nil)
		}
	}
	// Wait for all potentially stopped scrapers to terminate.
	// This covers the case of flapping targets. If the server is under high load, a new scraper
	// may be active and tries to insert. The old scraper that didn't terminate yet could still
	// be inserting a previous sample set.
	wg.Wait()
}

// refreshTargetLimitErr returns an error that can be passed to the scrape loops
// if the number of targets exceeds the configured limit.
func (sp *scrapePool) refreshTargetLimitErr() error {
	if sp.config == nil || sp.config.TargetLimit == 0 {
		return nil
	}
	if l := len(sp.activeTargets); l > int(sp.config.TargetLimit) {
		sp.metrics.targetScrapePoolExceededTargetLimit.Inc()
		return fmt.Errorf("%w (number of targets: %d, limit: %d)", errTargetLimit, l, sp.config.TargetLimit)
	}
	return nil
}

func (sp *scrapePool) disableEndOfRunStalenessMarkers(targets []*Target) {
	sp.mtx.Lock()
	defer sp.mtx.Unlock()
	for i := range targets {
		if l, ok := sp.loops[targets[i].hash()]; ok {
			l.disableEndOfRunStalenessMarkers()
		}
	}
}

func verifyLabelLimits(lset labels.Labels, limits *labelLimits) error {
	if limits == nil {
		return nil
	}

	met := lset.Get(model.MetricNameLabel)
	if limits.labelLimit > 0 {
		nbLabels := lset.Len()
		if nbLabels > limits.labelLimit {
			return fmt.Errorf("%w (metric: %.50s, number of labels: %d, limit: %d)", errLabelLimit, met, nbLabels, limits.labelLimit)
		}
	}

	if limits.labelNameLengthLimit == 0 && limits.labelValueLengthLimit == 0 {
		return nil
	}

	return lset.Validate(func(l labels.Label) error {
		if limits.labelNameLengthLimit > 0 {
			nameLength := len(l.Name)
			if nameLength > limits.labelNameLengthLimit {
				return fmt.Errorf("%w (metric: %.50s, label name: %.50s, length: %d, limit: %d)", errLabelNameLengthLimit, met, l.Name, nameLength, limits.labelNameLengthLimit)
			}
		}

		if limits.labelValueLengthLimit > 0 {
			valueLength := len(l.Value)
			if valueLength > limits.labelValueLengthLimit {
				return fmt.Errorf("%w (metric: %.50s, label name: %.50s, value: %.50q, length: %d, limit: %d)", errLabelValueLengthLimit, met, l.Name, l.Value, valueLength, limits.labelValueLengthLimit)
			}
		}
		return nil
	})
}

func mutateSampleLabels(lset labels.Labels, target *Target, honor bool, rc []*relabel.Config) labels.Labels {
	lb := labels.NewBuilder(lset)
	applyTargetLabels(lb, lset, target, honor)
	if keep := relabel.ProcessBuilder(lb, rc...); !keep {
		return labels.EmptyLabels()
	}
	return lb.Labels()
}

func mutateSampleLabelsAndMetadata(lset labels.Labels, meta metadata.Metadata, target *Target, honor, enableTypeAndUnitLabels bool, rc []*relabel.Config) (labels.Labels, metadata.Metadata) {
	lb := labels.NewBuilder(lset)
	applyTargetLabels(lb, lset, target, honor)
	// ProcessBuilderWithMetadata strips any parser-injected or target-exposed __type__,
	// __unit__, and __help__ labels so wire labels cannot spoof metadata or leak into TSDB,
	// and untyped/unitless series do not inherit a preceding family's sticky parser state.
	keep, meta := relabel.ProcessBuilderWithMetadata(lb, meta, rc...)
	if !keep {
		return labels.EmptyLabels(), metadata.Metadata{}
	}
	if enableTypeAndUnitLabels {
		schema.Metadata{
			Name: lb.Get(model.MetricNameLabel),
			Type: meta.Type,
			Unit: meta.Unit,
		}.SetToLabels(lb)
	}
	return lb.Labels(), meta
}

func applyTargetLabels(lb *labels.Builder, lset labels.Labels, target *Target, honor bool) {
	if honor {
		target.LabelsRange(func(l labels.Label) {
			if !lset.Has(l.Name) {
				lb.Set(l.Name, l.Value)
			}
		})
	} else {
		var conflictingExposedLabels []labels.Label
		target.LabelsRange(func(l labels.Label) {
			existingValue := lset.Get(l.Name)
			if existingValue != "" {
				conflictingExposedLabels = append(conflictingExposedLabels, labels.Label{Name: l.Name, Value: existingValue})
			}
			// It is now safe to set the target label.
			lb.Set(l.Name, l.Value)
		})

		if len(conflictingExposedLabels) > 0 {
			resolveConflictingExposedLabels(lb, conflictingExposedLabels)
		}
	}
}

func resolveConflictingExposedLabels(lb *labels.Builder, conflictingExposedLabels []labels.Label) {
	slices.SortStableFunc(conflictingExposedLabels, func(a, b labels.Label) int {
		return len(a.Name) - len(b.Name)
	})

	for _, l := range conflictingExposedLabels {
		newName := l.Name
		for {
			newName = model.ExportedLabelPrefix + newName
			if lb.Get(newName) == "" {
				lb.Set(newName, l.Value)
				break
			}
		}
	}
}

func mutateReportSampleLabels(lset labels.Labels, target *Target) labels.Labels {
	lb := labels.NewBuilder(lset)
	applyTargetLabels(lb, lset, target, false)
	return lb.Labels()
}

// appenderWithLimits returns an appender with additional validation.
func appenderWithLimits(app storage.Appender, sampleLimit, bucketLimit int, maxSchema int32) storage.Appender {
	app = &timeLimitAppender{
		Appender: app,
		maxTime:  timestamp.FromTime(time.Now().Add(maxAheadTime)),
	}

	// The sampleLimit is applied after metrics are potentially dropped via relabeling.
	if sampleLimit > 0 {
		app = &limitAppender{
			Appender: app,
			limit:    sampleLimit,
		}
	}

	if bucketLimit > 0 {
		app = &bucketLimitAppender{
			Appender: app,
			limit:    bucketLimit,
		}
	}

	if maxSchema < histogram.ExponentialSchemaMax {
		app = &maxSchemaAppender{
			Appender:  app,
			maxSchema: maxSchema,
		}
	}

	return app
}

// A scraper retrieves samples and accepts a status report at the end.
type scraper interface {
	scrape(ctx context.Context) (*http.Response, error)
	readResponse(ctx context.Context, resp *http.Response, w io.Writer) (string, error)
	Report(start time.Time, dur time.Duration, err error)
	offset(interval time.Duration, offsetSeed uint64) time.Duration
}

// targetScraper implements the scraper interface for a target.
type targetScraper struct {
	*Target

	client  *http.Client
	req     *http.Request
	timeout time.Duration

	gzipr      *gzip.Reader
	buf        *bufio.Reader
	bodyReader errTrackingReader

	bodySizeLimit        int64
	acceptHeader         string
	acceptEncodingHeader string
	enableZstd           bool
	reportExtraMetrics   bool
	logger               *slog.Logger

	metrics *scrapeMetrics
}

type scrapeFailureError struct {
	area scrapeFailureArea
	err  error
}

func (e *scrapeFailureError) Error() string {
	return e.err.Error()
}

func (e *scrapeFailureError) Unwrap() error {
	return e.err
}

type errTrackingReader struct {
	r   io.Reader
	err error
}

func (r *errTrackingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && r.err == nil {
		r.err = err
	}
	return n, err
}

var (
	errBodySizeLimit         = errors.New("body size limit exceeded")
	errTargetLimit           = errors.New("target_limit exceeded")
	errLabelLimit            = errors.New("label_limit exceeded")
	errLabelNameLengthLimit  = errors.New("label_name_length_limit exceeded")
	errLabelValueLengthLimit = errors.New("label_value_length_limit exceeded")
	errZstdNotEnabled        = errors.New(`received a zstd-compressed response, but the "zstd-scrape" feature flag is not enabled`)
)

const zstdMaxWindowSize = 8 << 20

var zstdDecoderPool = sync.Pool{
	New: func() any {
		decoder, err := zstd.NewReader(
			nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxWindow(zstdMaxWindowSize),
		)
		if err != nil {
			panic(err)
		}
		return decoder
	},
}

// acceptHeader transforms preference from the options into specific header values as
// https://www.rfc-editor.org/rfc/rfc9110.html#name-accept defines.
// No validation is here, we expect scrape protocols to be validated already.
func acceptHeader(sps []config.ScrapeProtocol, scheme model.EscapingScheme) string {
	var vals []string
	weight := len(config.ScrapeProtocolsHeaders) + 1
	for _, sp := range sps {
		val := config.ScrapeProtocolsHeaders[sp]
		// Escaping header is only valid for newer versions of the text formats.
		if sp == config.PrometheusText1_0_0 || sp == config.OpenMetricsText1_0_0 || sp == config.OpenMetricsText2_0_0 || sp == config.OpenMetricsText2_0_0_rc {
			val += ";" + model.EscapingKey + "=" + scheme.String()
		}
		val += fmt.Sprintf(";q=0.%d", weight)
		vals = append(vals, val)
		weight--
	}
	// Default match anything.
	vals = append(vals, fmt.Sprintf("*/*;q=0.%d", weight))
	return strings.Join(vals, ",")
}

func acceptEncodingHeader(enableCompression, enableZstd bool) string {
	if enableCompression {
		if enableZstd {
			return "zstd,gzip"
		}
		return "gzip"
	}
	return "identity"
}

var UserAgent = version.PrometheusUserAgent()

func (s *targetScraper) scrape(ctx context.Context) (*http.Response, error) {
	if s.req == nil {
		req, err := http.NewRequest(http.MethodGet, s.URL().String(), http.NoBody)
		if err != nil {
			return nil, &scrapeFailureError{area: scrapeFailureAreaOther, err: err}
		}
		req.Header.Add("Accept", s.acceptHeader)
		req.Header.Add("Accept-Encoding", s.acceptEncodingHeader)
		req.Header.Set("User-Agent", UserAgent)
		req.Header.Set("X-Prometheus-Scrape-Timeout-Seconds", strconv.FormatFloat(s.timeout.Seconds(), 'f', -1, 64))

		s.req = req
	}
	ctx, span := otel.Tracer("").Start(ctx, "scrapeRequest", trace.WithSpanKind(trace.SpanKindClient))
	span.SetAttributes(attribute.String("url", s.URL().Redacted()))
	defer span.End()

	var tlsFailed atomic.Bool
	if s.reportExtraMetrics {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
				tlsFailed.Store(err != nil)
			},
		})
	}

	resp, err := s.client.Do(s.req.WithContext(ctx))
	if err != nil && s.reportExtraMetrics {
		return nil, classifyClientScrapeError(ctx, err, tlsFailed.Load())
	}
	return resp, err
}

func (s *targetScraper) readResponse(ctx context.Context, resp *http.Response, w io.Writer) (string, error) {
	defer func() {
		s.bodyReader = errTrackingReader{}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return "", &scrapeFailureError{
			area: classifyHTTPStatusArea(resp.StatusCode),
			err:  fmt.Errorf("server returned HTTP status %s", resp.Status),
		}
	}

	if s.bodySizeLimit <= 0 {
		s.bodySizeLimit = math.MaxInt64
	}
	s.bodyReader = errTrackingReader{r: resp.Body}
	var reader io.Reader = &s.bodyReader
	compressed := false
	switch resp.Header.Get("Content-Encoding") {
	case "gzip":
		compressed = true
		if s.gzipr == nil {
			s.buf = bufio.NewReader(&s.bodyReader)
			var err error
			s.gzipr, err = gzip.NewReader(s.buf)
			if err != nil {
				return "", classifyReadError(ctx, err, s.bodyReader.err, true)
			}
		} else {
			s.buf.Reset(&s.bodyReader)
			if err := s.gzipr.Reset(s.buf); err != nil {
				return "", classifyReadError(ctx, err, s.bodyReader.err, true)
			}
		}
		defer s.gzipr.Close()
		reader = s.gzipr
	case "zstd":
		compressed = true
		if !s.enableZstd {
			// Nothing here can decode the body, and passing the raw frame on
			// would hand a zstd stream to the metrics parser.
			return "", errZstdNotEnabled
		}
		if s.Target == nil {
			s.logger.Debug("Using zstd-compressed scrape response")
		} else {
			s.logger.Debug("Using zstd-compressed scrape response", "target", s.URL().Redacted())
		}
		zstdr := zstdDecoderPool.Get().(*zstd.Decoder)
		if err := zstdr.Reset(&s.bodyReader); err != nil {
			_ = zstdr.Reset(nil)
			zstdDecoderPool.Put(zstdr)
			return "", classifyReadError(ctx, err, s.bodyReader.err, true)
		}
		defer func() {
			_ = zstdr.Reset(nil)
			zstdDecoderPool.Put(zstdr)
		}()
		reader = zstdr
	}

	n, err := io.Copy(w, io.LimitReader(reader, s.bodySizeLimit))
	if err != nil {
		return "", classifyReadError(ctx, err, s.bodyReader.err, compressed)
	}
	if n >= s.bodySizeLimit {
		s.metrics.targetScrapeExceededBodySizeLimit.Inc()
		return "", errBodySizeLimit
	}
	return resp.Header.Get("Content-Type"), nil
}

// A loop can run and be stopped again. It must not be reused after it was stopped.
type loop interface {
	run(errc chan<- error)
	setForcedError(err error)
	setScrapeFailureLogger(FailureLogger)
	stop()
	getCache() *scrapeCache
	disableEndOfRunStalenessMarkers()
}

type cacheEntry struct {
	ref      storage.SeriesRef
	lastIter uint64
	lset     labels.Labels

	// st is an optional state for ST synthesis.
	st *stCache
}

type staleSeries struct {
	lset  labels.Labels
	ref   storage.SeriesRef
	alive bool
}

// seriesMetaEntry caches a series' post-relabel metadata and metric family name (meta, mfName)
// alongside the pre-relabel parser state (origMeta, origMFName) that produced them.
// When metric_relabel_configs is configured, the fast path checks origMeta and origMFName
// before parsing labels or running relabeling so unchanged series can reuse
// meta and mfName directly.
// All fields are interned handles so entries stay compact and share canonical strings across targets.
type seriesMetaEntry struct {
	origMeta, meta     unique.Handle[metadata.Metadata]
	origMFName, mfName unique.Handle[string]
}

type scrapeLoop struct {
	// ctx represents a local context that is cancellable via s.cancel.
	// It's meant to synchronize run() with stop().
	// It inherits parentCtx.
	ctx     context.Context
	cancel  func()
	stopped chan struct{}
	// parentCtx represents manager-level context, typically connected
	// to process shutdown.
	parentCtx context.Context
	// appenderCtx is a parentCtx with some extra context for appender
	// implementations. Potentially remove-able with removal of AppenderV1.
	appenderCtx context.Context
	l           *slog.Logger
	cache       *scrapeCache

	interval                  time.Duration
	timeout                   time.Duration
	sampleMutator             labelsMutator
	sampleMutatorWithMetadata labelsAndMetadataMutator
	reportSampleMutator       labelsMutator
	scraper                   scraper

	// Static params per scrapePool.
	appendable   storage.Appendable
	appendableV2 storage.AppendableV2
	buffers      *pool.Pool

	offsetSeed  uint64
	symbolTable *labels.SymbolTable
	metrics     *scrapeMetrics

	// Options from config.ScrapeConfig.
	sampleLimit                   int
	bucketLimit                   int
	labelLimits                   *labelLimits
	fallbackScrapeProtocol        string
	mrc                           []*relabel.Config
	validationScheme              model.ValidationScheme
	maxSchema                     int32
	honorLabels                   bool
	honorTimestamps               bool
	trackTimestampsStaleness      bool
	enableNativeHistogramScraping bool
	alwaysScrapeClassicHist       bool
	convertClassicHistToNHCB      bool
	enableCompression             bool

	// Options from scrape.Options.
	synthesizeST            bool
	enableSTZeroIngestion   bool
	parseST                 bool // Used by AppenderV2 only.
	enableTypeAndUnitLabels bool
	enableOpenMetrics2      bool
	reportExtraMetrics      bool
	appendMetadataToWAL     bool
	passMetadataInContext   bool
	skipJitterOffsetting    bool // For testability.
	scrapeOnShutdown        bool
	initialScrapeOffset     time.Duration
	// error injection through setForcedError.
	forcedErr    error
	forcedErrMtx sync.Mutex

	// Special logger set on setScrapeFailureLogger
	scrapeFailureLoggerMtx sync.RWMutex
	scrapeFailureLogger    FailureLogger

	// Locally cached data.
	lastScrapeSize                   int
	disabledEndOfRunStalenessMarkers atomic.Bool
}

// scrapeCache tracks mappings of exposed metric strings to label sets and
// storage references. Additionally, it tracks staleness of series between
// scrapes.
// Cache is meant to be used per a single target.
type scrapeCache struct {
	iter uint64 // Current scrape iteration.

	// How many series and metadata entries there were at the last success.
	successfulCount int

	// Hash of exposed metric string (xxhash.Sum64) to an entry with information
	// about the actual label set and its storage reference. Keyed by hash and
	// stored by value to avoid retaining a heap-allocated metric string and
	// *cacheEntry pointer per active series.
	series map[uint64]cacheEntry

	// Cache of dropped metric string hashes (xxhash.Sum64) and their last seen iteration.
	droppedSeries map[uint64]uint64

	// Metric hashes (matching keys in series) seen in the current and previous
	// scrape, for staleness detection. Storing uint64 hashes keeps both slices
	// pointer-free (noscan) at ~16 B/series across both slices.
	seriesCur  []uint64
	seriesPrev []uint64

	// Lazily allocated only when deleteSeries removes a cached entry mid-scrape
	// (e.g. metadata relabeling drops or changes a series' labels):
	// - replacedPrev preserves the previous-scrape (ref, lset) when a cached entry
	//   is deleted before being tracked in the current scrape (cleared in iterDone).
	// - extraPrev/extraCur preserve entries already tracked in seriesCur before a
	//   mid-scrape deletion (swapped in iterDone) so they never shadow a newer
	//   series stored under the same metHash in c.series.
	replacedPrev map[uint64]staleSeries
	extraPrev    []staleSeries
	extraCur     []staleSeries
	// Lazily populated only when deleteSeries runs on an already-scraped hash so
	// checking seriesCur membership stays amortized O(1) instead of O(N).
	seriesCurSet     map[uint64]struct{}
	seriesCurIndexed int
	// Lazily populated when deleteSeries moves an entry already tracked in
	// seriesCur to extraCur. Until trackStaleness records the hash again, its
	// occurrences in seriesCur refer to the extraCur entry, not to the newer
	// untracked entry stored under the same hash in c.series, so
	// dropShadowedCur removes them before staleness detection.
	shadowedCur map[uint64]struct{}
	// Lazily populated only when updateRef changes a non-zero SeriesRef, recording
	// oldRef -> (newRef, lset) so stale aliases sharing the same label set follow
	// the rotated reference in forEachStale (cleared in iterDone).
	movedRefs map[storage.SeriesRef][]staleSeries

	// Per-series post-relabel metadata cache, lazily allocated when metric relabel rules
	// or metadata relabeling are enabled.
	seriesMeta        map[uint64]seriesMetaEntry
	droppedSeriesMeta map[uint64]seriesMetaEntry

	// TODO(bwplotka): Consider moving metadata caching to head. See
	// https://github.com/prometheus/prometheus/issues/17619.
	metaMtx  sync.Mutex            // Mutex is needed due to api touching it when metadata is queried.
	metadata map[string]*metaEntry // metadata by metric family name.
	// metadataSize is the total metadata size across all metaEntry.
	// We calculate it as parse scrape results so we don't have to re-calculate it all when SizeMetadata is called.
	metadataSize int
	// pendingEntry stages consecutive setType, setHelp, and setUnit updates for the current metric
	// family so unique.Make is called once with the complete metadata.Metadata rather than creating
	// intermediate handles that become garbage on the next GC cycle.
	pendingEntry   *metaEntry
	pendingMeta    metadata.Metadata
	pendingOldSize int
	pendingHelp    []byte
	pendingUnit    []byte

	// lastScrapeFailedArea tracks the active scrapes_failed area label for staleness
	// emission when extra_scrape_metrics is enabled. Stored on scrapeCache so it is
	// preserved across config reloads that reuse the cache.
	lastScrapeFailedArea scrapeFailureArea

	metrics *scrapeMetrics
}

var unknownMetadataHandle = unique.Make(metadata.Metadata{Type: model.MetricTypeUnknown})

// metaEntry holds meta information about a metric.
// Metric family name and metadata are stored as interned handles so identical metric families
// across targets share canonical values across GC cycles (also shared with TSDB Head and Agent DB).
type metaEntry struct {
	mfName         unique.Handle[string]
	meta           unique.Handle[metadata.Metadata]
	lastIter       uint64 // Last scrape iteration the entry was observed at.
	lastIterChange uint64 // Last scrape iteration the entry was changed at.
}

func metadataValue(h unique.Handle[metadata.Metadata]) metadata.Metadata {
	if metadata.IsZeroHandle(h) {
		return metadata.Metadata{}
	}
	return h.Value()
}

func stringValue(h unique.Handle[string]) string {
	if h == (unique.Handle[string]{}) {
		return ""
	}
	return h.Value()
}

// internBytes returns a canonical string handle for b without allocating when b was already interned.
// NOTE: Passing yoloString(b) to unique.Make is safe because unique.Make only hashes/compares the
// lookup string and clones newly inserted strings onto the heap before retaining them.
func internBytes(b []byte) unique.Handle[string] {
	return unique.Make(yoloString(b))
}

func (m *metaEntry) metadata() metadata.Metadata {
	return metadataValue(m.meta)
}

func (m *metaEntry) size() int {
	// The attribute lastIter although part of the struct it is not metadata.
	md := m.metadata()
	return len(md.Help) + len(md.Unit) + len(md.Type)
}

func newScrapeCache(metrics *scrapeMetrics) *scrapeCache {
	return &scrapeCache{
		series:        map[uint64]cacheEntry{},
		droppedSeries: map[uint64]uint64{},
		metadata:      map[string]*metaEntry{},
		metrics:       metrics,
	}
}

func (c *scrapeCache) iterDone(flushCache bool) {
	c.metaMtx.Lock()
	c.flushPending()
	c.pendingHelp = nil
	c.pendingUnit = nil
	count := len(c.series) + len(c.droppedSeries) + len(c.metadata)
	c.metaMtx.Unlock()

	switch {
	case flushCache:
		c.successfulCount = count
	case count > c.successfulCount*2+1000:
		// If a target had varying labels in scrapes that ultimately failed,
		// the caches would grow indefinitely. Force a flush when this happens.
		// We use the heuristic that this is a doubling of the cache size
		// since the last scrape, and allow an additional 1000 in case
		// initial scrapes all fail.
		flushCache = true
		c.metrics.targetScrapeCacheFlushForced.Inc()
	}

	if flushCache {
		// All caches may grow over time through series churn
		// or multiple string representations of the same metric. Clean up entries
		// that haven't appeared in the last scrape.
		for h, e := range c.series {
			if c.iter != e.lastIter {
				delete(c.series, h)
				if c.seriesMeta != nil {
					delete(c.seriesMeta, h)
				}
			}
		}
		for h, iter := range c.droppedSeries {
			if c.iter != iter {
				delete(c.droppedSeries, h)
				if c.droppedSeriesMeta != nil {
					delete(c.droppedSeriesMeta, h)
				}
			}
		}
		c.metaMtx.Lock()
		for m, e := range c.metadata {
			// Keep metadata around for 10 scrapes after its metric disappeared.
			if c.iter-e.lastIter > 10 {
				c.metadataSize -= e.size()
				delete(c.metadata, m)
			}
		}
		c.metaMtx.Unlock()
	}

	c.dropShadowedCur()
	// Swap current and previous series slices, reusing backing arrays.
	// Elements are uint64 hashes (pointer-free), so no clear() is needed.
	c.seriesPrev, c.seriesCur = c.seriesCur, c.seriesPrev[:0]
	if flushCache && cap(c.seriesCur) > 1024 && len(c.seriesPrev) < cap(c.seriesCur)/4 {
		c.seriesCur = nil
	}
	c.replacedPrev = nil
	c.extraPrev, c.extraCur = c.extraCur, nil
	c.seriesCurSet = nil
	c.seriesCurIndexed = 0
	c.movedRefs = nil

	c.iter++
}

func (c *scrapeCache) get(met []byte) (uint64, cacheEntry, bool, bool) {
	h := xxhash.Sum64(met)
	e, ok := c.series[h]
	if !ok {
		return h, cacheEntry{}, false, false
	}
	alreadyScraped := e.lastIter == c.iter
	if !alreadyScraped {
		e.lastIter = c.iter
		c.series[h] = e
	}
	return h, e, true, alreadyScraped
}

func (c *scrapeCache) addRef(metHash uint64, ref storage.SeriesRef, lset labels.Labels, st *stCache) cacheEntry {
	ce := cacheEntry{ref: ref, lastIter: c.iter, lset: lset, st: st}
	c.series[metHash] = ce
	return ce
}

func (c *scrapeCache) setSeriesMeta(metHash uint64, origMeta, meta unique.Handle[metadata.Metadata], origMFName, mfName unique.Handle[string]) {
	if c.seriesMeta == nil {
		c.seriesMeta = make(map[uint64]seriesMetaEntry)
	}
	c.seriesMeta[metHash] = seriesMetaEntry{
		origMeta:   origMeta,
		meta:       meta,
		origMFName: origMFName,
		mfName:     mfName,
	}
}

func (c *scrapeCache) inSeriesCur(metHash uint64) bool {
	if len(c.seriesCur) == 0 {
		return false
	}
	if c.seriesCurSet == nil {
		c.seriesCurSet = make(map[uint64]struct{}, len(c.seriesCur))
	}
	for _, h := range c.seriesCur[c.seriesCurIndexed:] {
		c.seriesCurSet[h] = struct{}{}
	}
	c.seriesCurIndexed = len(c.seriesCur)
	_, ok := c.seriesCurSet[metHash]
	return ok
}

// deleteSeries removes metHash from series and seriesMeta while preserving its
// (ref, lset) for staleness emission. Callers must pass alreadyScraped from get
// because get updates ce.lastIter to c.iter before deleteSeries runs; when true
// and metHash was already tracked in seriesCur, the deleted entry is saved in
// extraCur instead of replacedPrev.
func (c *scrapeCache) deleteSeries(metHash uint64, alreadyScraped bool) {
	if ce, ok := c.series[metHash]; ok {
		if ce.ref != 0 {
			old := staleSeries{ref: ce.ref, lset: ce.lset}
			if alreadyScraped && c.inSeriesCur(metHash) {
				// When shadowed, the entry replaced a tracked one in this scrape
				// but was never tracked itself, so there is nothing to keep.
				if _, shadowed := c.shadowedCur[metHash]; !shadowed {
					c.extraCur = append(c.extraCur, old)
					if c.shadowedCur == nil {
						c.shadowedCur = make(map[uint64]struct{})
					}
					c.shadowedCur[metHash] = struct{}{}
					// The entry may also be the previous scrape's entry for
					// metHash, which must not resolve to its replacement.
					c.setReplacedPrev(metHash, old)
				}
			} else {
				c.setReplacedPrev(metHash, old)
			}
		}
		delete(c.series, metHash)
	}
	if c.seriesMeta != nil {
		delete(c.seriesMeta, metHash)
	}
}

// setReplacedPrev records old as the previous-scrape entry for metHash unless
// an earlier deletion in this scrape already recorded one.
func (c *scrapeCache) setReplacedPrev(metHash uint64, old staleSeries) {
	if c.replacedPrev == nil {
		c.replacedPrev = make(map[uint64]staleSeries)
	}
	if _, exists := c.replacedPrev[metHash]; !exists {
		c.replacedPrev[metHash] = old
	}
}

func (c *scrapeCache) addDropped(metHash uint64) {
	c.droppedSeries[metHash] = c.iter
}

func (c *scrapeCache) addDroppedWithMeta(metHash uint64, origMFName unique.Handle[string], origMeta unique.Handle[metadata.Metadata]) {
	c.addDropped(metHash)
	if c.droppedSeriesMeta == nil {
		c.droppedSeriesMeta = make(map[uint64]seriesMetaEntry)
	}
	c.droppedSeriesMeta[metHash] = seriesMetaEntry{
		origMFName: origMFName,
		origMeta:   origMeta,
	}
}

func (c *scrapeCache) getDropped(metHash uint64) bool {
	lastIter, ok := c.droppedSeries[metHash]
	if ok && lastIter != c.iter {
		c.droppedSeries[metHash] = c.iter
	}
	return ok
}

func (c *scrapeCache) getDroppedWithMeta(metHash uint64, origMFName unique.Handle[string], origMeta unique.Handle[metadata.Metadata]) bool {
	lastIter, ok := c.droppedSeries[metHash]
	if !ok {
		return false
	}
	if c.droppedSeriesMeta != nil {
		if dm, hasMeta := c.droppedSeriesMeta[metHash]; hasMeta && (dm.origMFName != origMFName || dm.origMeta != origMeta) {
			delete(c.droppedSeries, metHash)
			delete(c.droppedSeriesMeta, metHash)
			return false
		}
	}
	if lastIter != c.iter {
		c.droppedSeries[metHash] = c.iter
	}
	return true
}

// updateRef points the cache entry at a new storage reference, e.g. because the
// storage garbage collected the series and had to recreate it. Updating c.series
// keeps the current metric hash in sync, and recording the remap in movedRefs
// lets any other cached metric hash sharing the same label set follow the new
// reference in forEachStale without affecting unrelated series.
func (c *scrapeCache) updateRef(metHash uint64, ce *cacheEntry, ref storage.SeriesRef) {
	if ce.ref == ref {
		return
	}
	if ce.ref != 0 {
		if c.movedRefs == nil {
			c.movedRefs = make(map[storage.SeriesRef][]staleSeries)
		}
		c.movedRefs[ce.ref] = append(c.movedRefs[ce.ref], staleSeries{ref: ref, lset: ce.lset})
	}
	ce.ref = ref
	c.series[metHash] = *ce
}

func (c *scrapeCache) remapRef(ref storage.SeriesRef, lset labels.Labels) storage.SeriesRef {
	for range len(c.movedRefs) {
		moves, ok := c.movedRefs[ref]
		if !ok {
			return ref
		}
		var next storage.SeriesRef
		for _, m := range slices.Backward(moves) {
			if labels.Equal(m.lset, lset) {
				next = m.ref
				break
			}
		}
		if next == 0 || next == ref {
			return ref
		}
		ref = next
	}
	return ref
}

// trackStaleness records metHash as exposed in the current scrape. Callers must
// ensure metHash is present in c.series with a non-zero ref and lastIter == c.iter
// (via get or addRef) so iterDone(true) does not evict it before forEachStale runs.
// Only adjacent duplicates are skipped on the hot path; non-adjacent duplicates
// (possible only with explicit timestamps) are deduplicated by SeriesRef in forEachStale.
func (c *scrapeCache) trackStaleness(metHash uint64) {
	if c.shadowedCur != nil {
		delete(c.shadowedCur, metHash)
	}
	if n := len(c.seriesCur); n > 0 && c.seriesCur[n-1] == metHash {
		return
	}
	c.seriesCur = append(c.seriesCur, metHash)
}

// dropShadowedCur removes from seriesCur the hashes whose tracked entry was
// moved to extraCur and whose current entry in c.series was not tracked since.
// Keeping them would resolve to the untracked entry in forEachStale and in the
// next scrape. It is idempotent, so forEachStale retries stay safe.
func (c *scrapeCache) dropShadowedCur() {
	if len(c.shadowedCur) == 0 {
		return
	}
	c.seriesCur = slices.DeleteFunc(c.seriesCur, func(h uint64) bool {
		_, shadowed := c.shadowedCur[h]
		return shadowed
	})
	c.shadowedCur = nil
	c.seriesCurSet = nil
	c.seriesCurIndexed = 0
}

func cmpStaleSeriesByRef(a, b staleSeries) int {
	return cmp.Compare(a.ref, b.ref)
}

func cmpStaleSeriesRef(s staleSeries, ref storage.SeriesRef) int {
	return cmp.Compare(s.ref, ref)
}

// refBloom is a stack-allocated 1 KiB 2-hash Bloom filter over SeriesRef values.
// For typical churn (up to ~1k stale series), it rejects >95% of non-matching live
// refs in L1 cache without touching the stale slice.
type refBloom [128]uint64

func (b *refBloom) add(ref storage.SeriesRef) {
	h1 := uint64(ref) * 0x9e3779b97f4a7c15
	b[(h1>>57)&127] |= 1 << (h1 & 63)
	h2 := (h1 >> 32) * 0xbf58476d1ce4e5b9
	b[(h2>>57)&127] |= 1 << (h2 & 63)
}

func (b *refBloom) mayContain(ref storage.SeriesRef) bool {
	h1 := uint64(ref) * 0x9e3779b97f4a7c15
	if b[(h1>>57)&127]&(1<<(h1&63)) == 0 {
		return false
	}
	h2 := (h1 >> 32) * 0xbf58476d1ce4e5b9
	return b[(h2>>57)&127]&(1<<(h2&63)) != 0
}

// filterStaleHashes partitions unmatchedPrev in-place via swaps so all hashes
// missing from unmatchedCur/curSet (or present in replacedPrev) occupy the returned
// prefix, keeping every hash intact in unmatchedPrev for retry safety.
func filterStaleHashes(unmatchedPrev, unmatchedCur []uint64, curSet map[uint64]struct{}, replacedPrev map[uint64]staleSeries, hashMapThreshold int) []uint64 {
	if curSet == nil && len(unmatchedCur) == 0 {
		return unmatchedPrev
	}
	if curSet == nil && len(unmatchedCur) > hashMapThreshold {
		curSet = make(map[uint64]struct{}, len(unmatchedCur))
		for _, h := range unmatchedCur {
			curSet[h] = struct{}{}
		}
		unmatchedCur = nil
	}

	hasReplacedPrev := len(replacedPrev) > 0
	keep := func(staleEnd, i int) int {
		if staleEnd != i {
			unmatchedPrev[staleEnd], unmatchedPrev[i] = unmatchedPrev[i], unmatchedPrev[staleEnd]
		}
		return staleEnd + 1
	}
	isReplaced := func(h uint64) bool {
		if !hasReplacedPrev {
			return false
		}
		_, replaced := replacedPrev[h]
		return replaced
	}

	staleEnd := 0
	switch {
	case curSet != nil:
		for i, h := range unmatchedPrev {
			if isReplaced(h) {
				staleEnd = keep(staleEnd, i)
				continue
			}
			if _, found := curSet[h]; !found {
				staleEnd = keep(staleEnd, i)
			}
		}
	case len(unmatchedPrev) <= 16:
		slices.Sort(unmatchedCur)
		for i, h := range unmatchedPrev {
			if isReplaced(h) {
				staleEnd = keep(staleEnd, i)
				continue
			}
			if _, found := slices.BinarySearch(unmatchedCur, h); !found {
				staleEnd = keep(staleEnd, i)
			}
		}
	default:
		slices.Sort(unmatchedCur)
		slices.Sort(unmatchedPrev)
		ci := 0
		// NOTE: staleEnd <= i holds throughout, so swapping into unmatchedPrev[staleEnd]
		// only touches already-visited indices and preserves sorted order of unmatchedPrev[i+1:].
		for i, h := range unmatchedPrev {
			if isReplaced(h) {
				staleEnd = keep(staleEnd, i)
				continue
			}
			for ci < len(unmatchedCur) && unmatchedCur[ci] < h {
				ci++
			}
			if ci >= len(unmatchedCur) || unmatchedCur[ci] != h {
				staleEnd = keep(staleEnd, i)
			}
		}
	}
	return unmatchedPrev[:staleEnd]
}

// markLiveStaleSeries marks entries in sorted, deduplicated stale whose SeriesRef
// is still live in seriesCur or extraCur. Returns true if all entries are alive.
func (c *scrapeCache) markLiveStaleSeries(stale []staleSeries, hasMovedRefs bool) bool {
	minRef := stale[0].ref
	maxRef := stale[len(stale)-1].ref
	var bloom refBloom
	for _, s := range stale {
		bloom.add(s.ref)
	}

	remaining := len(stale)
	markAlive := func(ref storage.SeriesRef) bool {
		if ref < minRef || ref > maxRef || !bloom.mayContain(ref) {
			return false
		}
		if idx, ok := slices.BinarySearchFunc(stale, ref, cmpStaleSeriesRef); ok && !stale[idx].alive {
			stale[idx].alive = true
			remaining--
			return remaining == 0
		}
		return false
	}

	for _, curH := range c.seriesCur {
		if ce, ok := c.series[curH]; ok {
			curRef := ce.ref
			if hasMovedRefs {
				curRef = c.remapRef(curRef, ce.lset)
			}
			if markAlive(curRef) {
				return true
			}
		}
	}
	for _, cur := range c.extraCur {
		curRef := cur.ref
		if hasMovedRefs {
			curRef = c.remapRef(curRef, cur.lset)
		}
		if markAlive(curRef) {
			return true
		}
	}
	return false
}

func (c *scrapeCache) prevSeries(h uint64) (storage.SeriesRef, labels.Labels, bool) {
	if len(c.replacedPrev) > 0 {
		if old, ok := c.replacedPrev[h]; ok {
			return old.ref, old.lset, true
		}
	}
	if ce, ok := c.series[h]; ok {
		return ce.ref, ce.lset, true
	}
	return 0, labels.EmptyLabels(), false
}

func (c *scrapeCache) forEachStale(f func(storage.SeriesRef, labels.Labels) bool) {
	c.dropShadowedCur()
	if len(c.seriesPrev) == 0 && len(c.extraPrev) == 0 {
		return
	}

	hasReplacedPrev := len(c.replacedPrev) > 0
	hasExtraPrev := len(c.extraPrev) > 0

	// Fast path: when no cached entries were deleted mid-scrape and the scrape
	// exposed the exact same metric hashes in the same order, nothing is stale.
	if !hasReplacedPrev && !hasExtraPrev && slices.Equal(c.seriesPrev, c.seriesCur) {
		return
	}

	var staleHashes []uint64
	if len(c.seriesPrev) > 0 {
		// Scan index-by-index so unchanged series at identical positions skip hash
		// sorting and map lookups completely.
		minLen := min(len(c.seriesPrev), len(c.seriesCur))
		firstMismatch := -1
		for i := range minLen {
			ph := c.seriesPrev[i]
			if ph != c.seriesCur[i] {
				firstMismatch = i
				break
			}
			if hasReplacedPrev {
				if _, replaced := c.replacedPrev[ph]; replaced {
					firstMismatch = i
					break
				}
			}
		}
		if firstMismatch < 0 && len(c.seriesPrev) > len(c.seriesCur) {
			firstMismatch = minLen
		}

		if firstMismatch >= 0 {
			// Partition mismatched previous hashes into c.seriesPrev[firstMismatch:prevEnd]
			// via swaps so c.seriesPrev keeps every hash intact for any retry before iterDone.
			// Collect mismatched current hashes separately so c.seriesCur retains scrape order
			// for the next iteration's fast path.
			const hashMapThreshold = 2048
			prevEnd := firstMismatch
			var stackCur [64]uint64
			unmatchedCur := stackCur[:0]
			var curSet map[uint64]struct{}
			for i := firstMismatch; i < minLen; i++ {
				ph := c.seriesPrev[i]
				ch := c.seriesCur[i]
				if ph == ch {
					if !hasReplacedPrev {
						continue
					}
					if _, replaced := c.replacedPrev[ph]; !replaced {
						continue
					}
				}
				if prevEnd != i {
					c.seriesPrev[prevEnd], c.seriesPrev[i] = c.seriesPrev[i], c.seriesPrev[prevEnd]
				}
				prevEnd++
				if curSet != nil {
					curSet[ch] = struct{}{}
				} else {
					unmatchedCur = append(unmatchedCur, ch)
					// When mismatch density is high (e.g. shuffled scrape order or heavy churn),
					// switch to a presized map directly instead of growing and sorting a large slice.
					if len(unmatchedCur) == hashMapThreshold && i-firstMismatch < hashMapThreshold*2 {
						curSet = make(map[uint64]struct{}, len(c.seriesCur)-firstMismatch)
						for _, h := range unmatchedCur {
							curSet[h] = struct{}{}
						}
						unmatchedCur = nil
					}
				}
			}
			for i := max(firstMismatch, minLen); i < len(c.seriesPrev); i++ {
				if prevEnd != i {
					c.seriesPrev[prevEnd], c.seriesPrev[i] = c.seriesPrev[i], c.seriesPrev[prevEnd]
				}
				prevEnd++
			}
			if tailStart := max(firstMismatch, minLen); len(c.seriesCur) > tailStart {
				if curSet != nil {
					for _, h := range c.seriesCur[tailStart:] {
						curSet[h] = struct{}{}
					}
				} else {
					unmatchedCur = append(unmatchedCur, c.seriesCur[tailStart:]...)
				}
			}

			unmatchedPrev := c.seriesPrev[firstMismatch:prevEnd]
			if len(unmatchedPrev) > 0 {
				// Remove hashes from unmatchedPrev that still appear in unmatchedCur (e.g. due to
				// reordered metrics or shifted positions), unless they were deleted/replaced mid-scrape.
				staleHashes = filterStaleHashes(unmatchedPrev, unmatchedCur, curSet, c.replacedPrev, hashMapThreshold)
			}
		}
	}

	totalCandidates := len(staleHashes) + len(c.extraPrev)
	if totalCandidates == 0 {
		return
	}

	hasMovedRefs := len(c.movedRefs) > 0

	// Another cacheEntry (e.g. from changed label ordering or multiple raw metrics
	// relabeling to the same series) may still have kept ref alive in seriesCur,
	// or multiple disappearing entries may share the same ref.
	if totalCandidates == 1 {
		var (
			ref  storage.SeriesRef
			lset labels.Labels
			ok   bool
		)
		if len(staleHashes) == 1 {
			ref, lset, ok = c.prevSeries(staleHashes[0])
		} else {
			ref, lset, ok = c.extraPrev[0].ref, c.extraPrev[0].lset, true
		}
		if !ok {
			return
		}
		if hasMovedRefs {
			ref = c.remapRef(ref, lset)
		}
		if len(c.seriesCur) > 0 || len(c.extraCur) > 0 {
			for _, curH := range c.seriesCur {
				if ce, ok := c.series[curH]; ok {
					curRef := ce.ref
					if hasMovedRefs {
						curRef = c.remapRef(curRef, ce.lset)
					}
					if curRef == ref {
						return
					}
				}
			}
			for _, cur := range c.extraCur {
				curRef := cur.ref
				if hasMovedRefs {
					curRef = c.remapRef(curRef, cur.lset)
				}
				if curRef == ref {
					return
				}
			}
		}
		f(ref, lset)
		return
	}

	var stackStale [32]staleSeries
	var stale []staleSeries
	if totalCandidates <= len(stackStale) {
		stale = stackStale[:0]
	} else {
		stale = make([]staleSeries, 0, totalCandidates)
	}
	for _, h := range staleHashes {
		if ref, lset, ok := c.prevSeries(h); ok {
			if hasMovedRefs {
				ref = c.remapRef(ref, lset)
			}
			stale = append(stale, staleSeries{ref: ref, lset: lset})
		}
	}
	for _, extra := range c.extraPrev {
		ref := extra.ref
		if hasMovedRefs {
			ref = c.remapRef(ref, extra.lset)
		}
		stale = append(stale, staleSeries{ref: ref, lset: extra.lset})
	}
	if len(stale) == 0 {
		return
	}

	slices.SortFunc(stale, cmpStaleSeriesByRef)
	stale = slices.CompactFunc(stale, func(a, b staleSeries) bool {
		return a.ref == b.ref
	})

	if len(c.seriesCur) > 0 || len(c.extraCur) > 0 {
		if c.markLiveStaleSeries(stale, hasMovedRefs) {
			return
		}
	}

	for _, s := range stale {
		if s.alive {
			continue
		}
		if !f(s.ref, s.lset) {
			return
		}
	}
}

func yoloString(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// flushPending interns the staged metadata for pendingEntry once all consecutive
// setType, setHelp, and setUnit updates for that metric family have completed.
// Caller must hold c.metaMtx.
func (c *scrapeCache) flushPending() {
	if c.pendingEntry == nil {
		return
	}
	c.pendingEntry.meta = unique.Make(c.pendingMeta)
	c.metadataSize += len(c.pendingMeta.Help) + len(c.pendingMeta.Unit) + len(c.pendingMeta.Type) - c.pendingOldSize
	c.pendingEntry = nil
}

// stageMeta prepares e, or a newly created metaEntry for mfName, as c.pendingEntry.
// Caller must hold c.metaMtx.
func (c *scrapeCache) stageMeta(mfName []byte, e *metaEntry, ok bool) *metaEntry {
	c.flushPending()
	if !ok {
		mfHandle := internBytes(mfName)
		e = &metaEntry{mfName: mfHandle, meta: unknownMetadataHandle}
		c.metadata[mfHandle.Value()] = e
		c.pendingEntry = e
		c.pendingMeta = metadata.Metadata{Type: model.MetricTypeUnknown}
		c.pendingOldSize = 0
		return e
	}
	cur := e.metadata()
	c.pendingEntry = e
	c.pendingMeta = cur
	c.pendingOldSize = len(cur.Help) + len(cur.Unit) + len(cur.Type)
	return e
}

func (c *scrapeCache) metadataOf(e *metaEntry) metadata.Metadata {
	c.metaMtx.Lock()
	c.flushPending()
	md := e.metadata()
	c.metaMtx.Unlock()
	return md
}

func (c *scrapeCache) setType(mfName []byte, t model.MetricType) ([]byte, *metaEntry) {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()

	if e := c.pendingEntry; e != nil && e.mfName.Value() == string(mfName) {
		if c.pendingMeta.Type != t {
			c.pendingMeta.Type = t
			e.lastIterChange = c.iter
		}
		e.lastIter = c.iter
		return mfName, e
	}

	e, ok := c.metadata[string(mfName)]
	// Fast path on warm scrapes when metadata is unchanged: skip staging and unique.Make.
	if ok && e.meta.Value().Type == t {
		e.lastIter = c.iter
		return mfName, e
	}

	e = c.stageMeta(mfName, e, ok)
	if c.pendingMeta.Type != t {
		c.pendingMeta.Type = t
		e.lastIterChange = c.iter
	}
	e.lastIter = c.iter
	return mfName, e
}

func (c *scrapeCache) setHelp(mfName, help []byte) ([]byte, *metaEntry) {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()

	if e := c.pendingEntry; e != nil && e.mfName.Value() == string(mfName) {
		if c.pendingMeta.Help != string(help) {
			c.pendingHelp = append(c.pendingHelp[:0], help...)
			c.pendingMeta.Help = yoloString(c.pendingHelp)
			e.lastIterChange = c.iter
		}
		e.lastIter = c.iter
		return mfName, e
	}

	e, ok := c.metadata[string(mfName)]
	// Fast path on warm scrapes when metadata is unchanged: skip staging and unique.Make.
	if ok && e.meta.Value().Help == string(help) {
		e.lastIter = c.iter
		return mfName, e
	}

	e = c.stageMeta(mfName, e, ok)
	if c.pendingMeta.Help != string(help) {
		c.pendingHelp = append(c.pendingHelp[:0], help...)
		c.pendingMeta.Help = yoloString(c.pendingHelp)
		e.lastIterChange = c.iter
	}
	e.lastIter = c.iter
	return mfName, e
}

func (c *scrapeCache) setUnit(mfName, unit []byte) ([]byte, *metaEntry) {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()

	if e := c.pendingEntry; e != nil && e.mfName.Value() == string(mfName) {
		if c.pendingMeta.Unit != string(unit) {
			c.pendingUnit = append(c.pendingUnit[:0], unit...)
			c.pendingMeta.Unit = yoloString(c.pendingUnit)
			e.lastIterChange = c.iter
		}
		e.lastIter = c.iter
		return mfName, e
	}

	e, ok := c.metadata[string(mfName)]
	// Fast path on warm scrapes when metadata is unchanged: skip staging and unique.Make.
	if ok && e.meta.Value().Unit == string(unit) {
		e.lastIter = c.iter
		return mfName, e
	}

	e = c.stageMeta(mfName, e, ok)
	if c.pendingMeta.Unit != string(unit) {
		c.pendingUnit = append(c.pendingUnit[:0], unit...)
		c.pendingMeta.Unit = yoloString(c.pendingUnit)
		e.lastIterChange = c.iter
	}
	e.lastIter = c.iter
	return mfName, e
}

func (c *scrapeCache) setMetadata(mfName unique.Handle[string], m unique.Handle[metadata.Metadata]) {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()

	c.flushPending()

	mfKey := stringValue(mfName)
	e, ok := c.metadata[mfKey]
	if ok && e.meta == m {
		e.lastIter = c.iter
		return
	}
	next := metadataValue(m)
	if !ok && next.IsEmpty() {
		return
	}

	var (
		cur     metadata.Metadata
		oldSize int
	)
	if !ok {
		cur = metadata.Metadata{Type: model.MetricTypeUnknown}
		e = &metaEntry{mfName: mfName, meta: unknownMetadataHandle}
		c.metadata[mfKey] = e
	} else {
		cur = e.metadata()
		oldSize = len(cur.Help) + len(cur.Unit) + len(cur.Type)
	}
	if !cur.Equals(next) {
		if next.Type == "" {
			next.Type = model.MetricTypeUnknown
			m = unique.Make(next)
		}
		e.meta = m
		e.lastIterChange = c.iter
		cur = next
	}
	e.lastIter = c.iter
	c.metadataSize += len(cur.Help) + len(cur.Unit) + len(cur.Type) - oldSize
}

// GetMetadata returns metadata given the metric family name.
func (c *scrapeCache) GetMetadata(mfName string) (MetricMetadata, bool) {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()

	c.flushPending()

	m, ok := c.metadata[mfName]
	if !ok {
		return MetricMetadata{}, false
	}
	md := m.metadata()
	return MetricMetadata{
		MetricFamily: stringValue(m.mfName),
		Type:         md.Type,
		Help:         md.Help,
		Unit:         md.Unit,
	}, true
}

// ListMetadata lists metadata.
func (c *scrapeCache) ListMetadata() []MetricMetadata {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()

	c.flushPending()

	res := make([]MetricMetadata, 0, len(c.metadata))

	for m, e := range c.metadata {
		md := e.metadata()
		res = append(res, MetricMetadata{
			MetricFamily: m,
			Type:         md.Type,
			Help:         md.Help,
			Unit:         md.Unit,
		})
	}
	return res
}

// SizeMetadata returns the size of the metadata cache.
func (c *scrapeCache) SizeMetadata() int {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()
	c.flushPending()
	return c.metadataSize
}

// LengthMetadata returns the number of metadata entries in the cache.
func (c *scrapeCache) LengthMetadata() int {
	c.metaMtx.Lock()
	defer c.metaMtx.Unlock()

	return len(c.metadata)
}

// scrapeLoopOptions contains static options that do not change per scrapePool lifecycle.
type scrapeLoopOptions struct {
	target            *Target
	scraper           scraper
	cache             *scrapeCache
	interval, timeout time.Duration

	sp *scrapePool
}

// newScrapeLoop constructs new scrapeLoop.
// NOTE: Technically this could be a scrapePool method, but it's a standalone function to make it clear scrapeLoop
// can be used outside scrapePool lifecycle (e.g. in tests).
func newScrapeLoop(opts scrapeLoopOptions) *scrapeLoop {
	// Update the targets retrieval function for metadata to a new target.
	opts.target.SetMetadataStore(opts.cache)

	appenderCtx := opts.sp.ctx
	if opts.sp.options.PassMetadataInContext {
		// Store the cache and target in the context. This is then used by downstream OTel Collector
		// to lookup the metadata required to process the samples. Not used by Prometheus itself.
		// TODO(gouthamve) We're using a dedicated context because using the parentCtx caused a memory
		// leak. We should ideally fix the main leak. See: https://github.com/prometheus/prometheus/pull/10590
		// TODO(bwplotka): Remove once OpenTelemetry collector uses AppenderV2 (add issue)
		appenderCtx = ContextWithMetricMetadataStore(appenderCtx, opts.cache)
		appenderCtx = ContextWithTarget(appenderCtx, opts.target)
	}

	var sampleMutatorWithMetadata labelsAndMetadataMutator
	if opts.sp.options.EnableMetadataRelabeling {
		sampleMutatorWithMetadata = func(l labels.Labels, m metadata.Metadata) (labels.Labels, metadata.Metadata) {
			return mutateSampleLabelsAndMetadata(l, m, opts.target, opts.sp.config.HonorLabels, opts.sp.options.EnableTypeAndUnitLabels, opts.sp.config.MetricRelabelConfigs)
		}
	}

	ctx, cancel := context.WithCancel(opts.sp.ctx)
	return &scrapeLoop{
		ctx:         ctx,
		cancel:      cancel,
		stopped:     make(chan struct{}),
		parentCtx:   opts.sp.ctx,
		appenderCtx: appenderCtx,
		l:           opts.sp.logger.With("target", opts.target),
		cache:       opts.cache,

		interval: opts.interval,
		timeout:  opts.timeout,
		sampleMutator: func(l labels.Labels) labels.Labels {
			return mutateSampleLabels(l, opts.target, opts.sp.config.HonorLabels, opts.sp.config.MetricRelabelConfigs)
		},
		sampleMutatorWithMetadata: sampleMutatorWithMetadata,
		reportSampleMutator:       func(l labels.Labels) labels.Labels { return mutateReportSampleLabels(l, opts.target) },
		scraper:                   opts.scraper,

		// Static params per scrapePool.
		appendable:   opts.sp.appendable,
		appendableV2: opts.sp.appendableV2,
		buffers:      opts.sp.buffers,
		offsetSeed:   opts.sp.offsetSeed,
		symbolTable:  opts.sp.symbolTable,
		metrics:      opts.sp.metrics,

		// config.ScrapeConfig.
		sampleLimit: int(opts.sp.config.SampleLimit),
		bucketLimit: int(opts.sp.config.NativeHistogramBucketLimit),
		maxSchema:   pickSchema(opts.sp.config.NativeHistogramMinBucketFactor),
		labelLimits: &labelLimits{
			labelLimit:            int(opts.sp.config.LabelLimit),
			labelNameLengthLimit:  int(opts.sp.config.LabelNameLengthLimit),
			labelValueLengthLimit: int(opts.sp.config.LabelValueLengthLimit),
		},
		honorLabels:                   opts.sp.config.HonorLabels,
		honorTimestamps:               opts.sp.config.HonorTimestamps,
		trackTimestampsStaleness:      opts.sp.config.TrackTimestampsStaleness,
		enableNativeHistogramScraping: opts.target.boolLabel(scrapeNativeHistogramsLabel, opts.sp.config.ScrapeNativeHistogramsEnabled()),
		alwaysScrapeClassicHist:       opts.target.boolLabel(alwaysScrapeClassicHistogramsLabel, opts.sp.config.AlwaysScrapeClassicHistogramsEnabled()),
		convertClassicHistToNHCB:      opts.target.boolLabel(convertClassicHistogramsToNHCBLabel, opts.sp.config.ConvertClassicHistogramsToNHCBEnabled()),
		fallbackScrapeProtocol:        opts.sp.config.ScrapeFallbackProtocol.HeaderMediaType(),
		enableCompression:             opts.sp.config.EnableCompression,
		mrc:                           opts.sp.config.MetricRelabelConfigs,
		reportExtraMetrics:            opts.sp.config.ExtraScrapeMetricsEnabled(),
		validationScheme:              opts.sp.config.MetricNameValidationScheme,

		// scrape.Options.
		enableSTZeroIngestion: opts.sp.options.EnableStartTimestampZeroIngestion,
		// parseST was added recently. Before EnableStartTimestampZeroIngestion
		// was enabling parsing ST. For non-Prometheus users of the scrape
		// manager, we ensure appenderV2 parseST is set on EnableStartTimestampZeroIngestion
		// This will be removed when EnableStartTimestampZeroIngestion is removed.
		parseST:                 opts.sp.options.ParseST || opts.sp.options.EnableStartTimestampZeroIngestion,
		synthesizeST:            opts.sp.options.SynthesizeST,
		enableTypeAndUnitLabels: opts.sp.options.EnableTypeAndUnitLabels,
		enableOpenMetrics2:      opts.sp.options.EnableOpenMetrics2,
		appendMetadataToWAL:     opts.sp.options.AppendMetadata,
		passMetadataInContext:   opts.sp.options.PassMetadataInContext,
		skipJitterOffsetting:    opts.sp.options.skipJitterOffsetting,
		scrapeOnShutdown:        opts.sp.options.ScrapeOnShutdown,
		initialScrapeOffset:     opts.sp.options.InitialScrapeOffset,
	}
}

func (sl *scrapeLoop) setScrapeFailureLogger(l FailureLogger) {
	sl.scrapeFailureLoggerMtx.Lock()
	defer sl.scrapeFailureLoggerMtx.Unlock()
	if ts, ok := sl.scraper.(fmt.Stringer); ok && l != nil {
		l = slog.New(l).With("target", ts.String()).Handler().(FailureLogger)
	}
	sl.scrapeFailureLogger = l
}

func (sl *scrapeLoop) getScrapeOffset() time.Duration {
	offset := sl.scraper.offset(sl.interval, sl.offsetSeed)
	if sl.skipJitterOffsetting {
		offset = time.Duration(0)
	}
	return sl.initialScrapeOffset + offset
}

func (sl *scrapeLoop) run(errc chan<- error) {
	var (
		last   time.Time
		ticker = time.NewTicker(sl.interval)
	)
	defer func() {
		if sl.scrapeOnShutdown {
			last = sl.scrapeAndReport(last, time.Now().Round(0), errc)
		}
		// Let the stop() know it can continue.
		close(sl.stopped)
		if sl.parentCtx.Err() == nil {
			if !sl.disabledEndOfRunStalenessMarkers.Load() {
				sl.endOfRunStaleness(last, ticker, sl.interval)
			}
		}
		ticker.Stop()
	}()

	// Initial offset and jitter offset, if any.
	offset := sl.getScrapeOffset()
	if offset > 0 {
		select {
		case <-time.After(offset):
			// Continue after a scraping offset.
		case <-sl.ctx.Done():
			return
		}
	}

	// Take the alignment anchor before resetting the ticker, so that no tick
	// can fire before its grid point and miss the timestamp alignment below.
	alignedScrapeTime := time.Now().Round(0)
	// Reset the ticker so target scrape times are aligned to the offset+intervals.
	ticker.Reset(sl.interval)

	for {
		select {
		case <-sl.ctx.Done():
			return
		default:
		}

		// Temporary workaround for a jitter in go timers that causes disk space
		// increase in TSDB.
		// See https://github.com/prometheus/prometheus/issues/7846
		// Calling Round ensures the time used is the wall clock, as otherwise .Sub
		// and .Add on time.Time behave differently (see time package docs).
		scrapeTime := time.Now().Round(0)
		if AlignScrapeTimestamps {
			// Tolerance is clamped to maximum 1% of the scrape interval.
			tolerance := min(sl.interval/100, ScrapeTimestampTolerance)
			// For some reason, a tick might have been skipped, in which case we
			// would call alignedScrapeTime.Add(interval) multiple times.
			for scrapeTime.Sub(alignedScrapeTime) >= sl.interval {
				alignedScrapeTime = alignedScrapeTime.Add(sl.interval)
			}
			// Align the scrape time if we are in the tolerance boundaries.
			if scrapeTime.Sub(alignedScrapeTime) <= tolerance {
				scrapeTime = alignedScrapeTime
			}
		}

		last = sl.scrapeAndReport(last, scrapeTime, errc)

		select {
		case <-sl.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (sl *scrapeLoop) appender() scrapeLoopAppendAdapter {
	if sl.appendableV2 != nil {
		return &scrapeLoopAppenderV2{scrapeLoop: sl, AppenderV2: sl.appendableV2.AppenderV2(sl.appenderCtx)}
	}
	return &scrapeLoopAppender{scrapeLoop: sl, Appender: sl.appendable.Appender(sl.appenderCtx)}
}

// scrapeAndReport performs a scrape and then appends the result to the storage
// together with reporting metrics, by using as few appenders as possible.
// In the happy scenario, a single appender is used.
// This function uses sl.appenderCtx instead of sl.ctx on purpose. A scrape should
// only be cancelled on shutdown, not on reloads.
func (sl *scrapeLoop) scrapeAndReport(last, appendTime time.Time, errc chan<- error) time.Time {
	start := time.Now()

	spanCtx, span := otel.Tracer("").Start(sl.appenderCtx, "scrape")
	defer span.End()

	// Only record after the first scrape.
	if !last.IsZero() {
		sl.metrics.targetIntervalLength.WithLabelValues(sl.interval.String()).Observe(
			time.Since(last).Seconds(),
		)
		sl.metrics.targetIntervalLengthHistogram.WithLabelValues(sl.interval.String()).Observe(
			time.Since(last).Seconds(),
		)
	}

	var total, added, seriesAdded, bytesRead int
	var err, appErr, scrapeErr error
	var contentType string
	var b []byte

	forcedErr := sl.getForcedError()
	if forcedErr != nil {
		scrapeErr = forcedErr
	} else {
		var resp *http.Response
		var buf *bytes.Buffer
		scrapeCtx, cancel := context.WithTimeout(trace.ContextWithSpan(sl.parentCtx, span), sl.timeout)
		resp, scrapeErr = sl.scraper.scrape(scrapeCtx)
		if scrapeErr == nil {
			// Avoid copying the body when bytes.Buffer.ReadFrom grows before reading EOF.
			b = sl.buffers.Get(sl.lastScrapeSize + bytes.MinRead).([]byte)
			defer sl.buffers.Put(b)
			buf = bytes.NewBuffer(b)
			// Trace the response body read and decompression into the buffer.
			_, readSpan := otel.Tracer("").Start(spanCtx, "scrapeRead")
			contentType, scrapeErr = sl.scraper.readResponse(scrapeCtx, resp, buf)
			if scrapeErr != nil {
				readSpan.RecordError(scrapeErr)
				readSpan.SetStatus(codes.Error, scrapeErr.Error())
			}
			readSpan.End()
		}
		cancel()

		if scrapeErr == nil {
			b = buf.Bytes()
			// NOTE: There were issues with misbehaving clients in the past
			// that occasionally returned empty results. We don't want those
			// to falsely reset our buffer size.
			if len(b) > 0 {
				sl.lastScrapeSize = len(b)
			}
			bytesRead = len(b)
		} else {
			sl.l.Debug("Scrape failed", "err", scrapeErr)
			sl.scrapeFailureLoggerMtx.RLock()
			if sl.scrapeFailureLogger != nil {
				slog.New(sl.scrapeFailureLogger).Error(scrapeErr.Error())
			}
			sl.scrapeFailureLoggerMtx.RUnlock()
			if errors.Is(scrapeErr, errBodySizeLimit) {
				bytesRead = -1
			}
		}
	}

	// Acquire the storage appender only after the HTTP scrape and body read finish
	// so slow or blocked targets do not hold open storage appenders during network I/O.
	_, appenderSpan := otel.Tracer("").Start(spanCtx, "newAppender")
	app := sl.appender()
	appenderSpan.End()
	prevFailedArea := sl.cache.lastScrapeFailedArea
	defer func() {
		if err != nil {
			sl.cache.lastScrapeFailedArea = prevFailedArea
			_ = app.Rollback()
			return
		}
		_, commitSpan := otel.Tracer("").Start(spanCtx, "scrapeCommit")
		err = app.Commit()
		if err != nil {
			sl.cache.lastScrapeFailedArea = prevFailedArea
			commitSpan.RecordError(err)
			commitSpan.SetStatus(codes.Error, err.Error())
		}
		commitSpan.End()
		if sl.reportExtraMetrics {
			totalDuration := time.Since(start)
			// Record total scrape duration metric.
			sl.metrics.targetScrapeDuration.Observe(totalDuration.Seconds())
		}
		if err != nil {
			sl.l.Error("Scrape commit failed", "err", err)
		}
	}()

	defer func() {
		_, reportSpan := otel.Tracer("").Start(spanCtx, "scrapeReport")
		err = sl.report(app, appendTime, time.Since(start), total, added, seriesAdded, bytesRead, scrapeErr)
		if err != nil {
			reportSpan.RecordError(err)
			reportSpan.SetStatus(codes.Error, err.Error())
		}
		reportSpan.End()
		if err != nil {
			sl.l.Warn("Appending scrape report failed", "err", err)
		}
	}()

	if forcedErr != nil {
		// Add stale markers.
		if _, _, _, err := app.append([]byte{}, "", appendTime); err != nil {
			_ = app.Rollback()
			app = sl.appender()
			sl.l.Warn("Append failed", "err", err)
		}
		if errc != nil {
			select {
			case errc <- forcedErr:
			case <-sl.ctx.Done():
			}
		}

		return start
	}

	// A failed scrape is the same as an empty scrape,
	// we still call sl.append to trigger stale markers.
	_, appendSpan := otel.Tracer("").Start(spanCtx, "scrapeAppend")
	total, added, seriesAdded, appErr = app.append(b, contentType, appendTime)
	if appErr != nil {
		appendSpan.RecordError(appErr)
		appendSpan.SetStatus(codes.Error, appErr.Error())
	}
	appendSpan.End()
	if appErr != nil {
		_ = app.Rollback()
		app = sl.appender()
		sl.l.Debug("Append failed", "err", appErr)
		// The append failed, probably due to a parse error or sample limit.
		// Call sl.append again with an empty scrape to trigger stale markers.
		if _, _, _, err := app.append([]byte{}, "", appendTime); err != nil {
			_ = app.Rollback()
			app = sl.appender()
			sl.l.Warn("Append failed", "err", err)
		}
	}

	if scrapeErr != nil {
		if errc != nil {
			select {
			case errc <- scrapeErr:
			case <-sl.ctx.Done():
			}
		}
	} else {
		scrapeErr = appErr
	}

	span.SetAttributes(
		attribute.Int("samples_scraped", total),
		attribute.Int("samples_added", added),
		attribute.Int("series_added", seriesAdded),
		attribute.Int("bytes", bytesRead),
	)
	if scrapeErr != nil {
		span.RecordError(scrapeErr)
		span.SetStatus(codes.Error, scrapeErr.Error())
	}

	return start
}

func (sl *scrapeLoop) setForcedError(err error) {
	sl.forcedErrMtx.Lock()
	defer sl.forcedErrMtx.Unlock()
	sl.forcedErr = err
}

func (sl *scrapeLoop) getForcedError() error {
	sl.forcedErrMtx.Lock()
	defer sl.forcedErrMtx.Unlock()
	return sl.forcedErr
}

func (sl *scrapeLoop) endOfRunStaleness(last time.Time, ticker *time.Ticker, interval time.Duration) {
	// Scraping has stopped. We want to write stale markers but
	// the target may be recreated, so we wait just over 2 scrape intervals
	// before creating them.
	// If the context is canceled, we presume the server is shutting down
	// and will restart where is was. We do not attempt to write stale markers
	// in this case.

	if last.IsZero() {
		// There never was a scrape, so there will be no stale markers.
		return
	}

	// Wait for when the next scrape would have been, record its timestamp.
	var staleTime time.Time
	select {
	case <-sl.parentCtx.Done():
		return
	case <-ticker.C:
		staleTime = time.Now()
	}

	// Wait for when the next scrape would have been, if the target was recreated
	// samples should have been ingested by now.
	select {
	case <-sl.parentCtx.Done():
		return
	case <-ticker.C:
	}

	// Wait for an extra 10% of the interval, just to be safe.
	select {
	case <-sl.parentCtx.Done():
		return
	case <-time.After(interval / 10):
	}

	// Check if end-of-run staleness markers have been disabled while we were waiting.
	if sl.disabledEndOfRunStalenessMarkers.Load() {
		return
	}

	// Call sl.append again with an empty scrape to trigger stale markers.
	// If the target has since been recreated and scraped, the
	// stale markers will be out of order and ignored.
	// sl.context would have been cancelled, hence using sl.appenderCtx.
	app := sl.appender()
	var err error
	prevFailedArea := sl.cache.lastScrapeFailedArea
	defer func() {
		if err != nil {
			sl.cache.lastScrapeFailedArea = prevFailedArea
			_ = app.Rollback()
			return
		}
		err = app.Commit()
		if err != nil {
			sl.cache.lastScrapeFailedArea = prevFailedArea
			sl.l.Warn("Stale commit failed", "err", err)
		}
	}()
	if _, _, _, err = app.append([]byte{}, "", staleTime); err != nil {
		_ = app.Rollback()
		app = sl.appender()
		sl.l.Warn("Stale append failed", "err", err)
	}
	if err = sl.reportStale(app, staleTime); err != nil {
		sl.l.Warn("Stale report failed", "err", err)
	}
}

// Stop the scraping. May still write data and stale markers after it has
// returned. Cancel the context to stop all writes.
func (sl *scrapeLoop) stop() {
	sl.cancel()
	<-sl.stopped
}

func (sl *scrapeLoop) disableEndOfRunStalenessMarkers() {
	sl.disabledEndOfRunStalenessMarkers.Store(true)
}

func (sl *scrapeLoop) getCache() *scrapeCache {
	return sl.cache
}

type appendErrors struct {
	numOutOfOrder         int
	numDuplicates         int
	numOutOfBounds        int
	numExemplarOutOfOrder int
}

// Update the stale markers.
func (sl *scrapeLoop) updateStaleMarkers(app storage.Appender, defTime int64) (err error) {
	sl.cache.forEachStale(func(ref storage.SeriesRef, lset labels.Labels) bool {
		// Series no longer exposed, mark it stale.
		app.SetOptions(&aOptionRejectEarlyOOO)
		_, err = app.Append(ref, lset, defTime, math.Float64frombits(value.StaleNaN))
		app.SetOptions(nil)
		switch {
		case errors.Is(err, storage.ErrOutOfOrderSample), errors.Is(err, storage.ErrDuplicateSampleForTimestamp):
			// Do not count these in logging, as this is expected if a target
			// goes away and comes back again with a new scrape loop.
			err = nil
		}
		return err == nil
	})
	return err
}

type scrapeLoopAppender struct {
	*scrapeLoop

	storage.Appender
}

var _ scrapeLoopAppendAdapter = &scrapeLoopAppender{}

func (sl *scrapeLoopAppender) append(b []byte, contentType string, ts time.Time) (total, added, seriesAdded int, err error) {
	defTime := timestamp.FromTime(ts)

	if len(b) == 0 {
		// Empty scrape. Just update the stale makers and swap the cache (but don't flush it).
		err = sl.updateStaleMarkers(sl.Appender, defTime)
		sl.cache.iterDone(false)
		return total, added, seriesAdded, err
	}

	p, err := textparse.New(b, contentType, sl.symbolTable, textparse.ParserOptions{
		EnableTypeAndUnitLabels:                 sl.enableTypeAndUnitLabels,
		IgnoreNativeHistograms:                  !sl.enableNativeHistogramScraping,
		ConvertClassicHistogramsToNHCB:          sl.convertClassicHistToNHCB,
		KeepClassicOnClassicAndNativeHistograms: sl.alwaysScrapeClassicHist,
		OpenMetricsSkipSTSeries:                 sl.enableSTZeroIngestion,
		EnableOpenMetrics2:                      sl.enableOpenMetrics2,
		FallbackContentType:                     sl.fallbackScrapeProtocol,
	})
	if p == nil {
		sl.l.Error(
			"Failed to determine correct type of scrape target.",
			"content_type", contentType,
			"fallback_media_type", sl.fallbackScrapeProtocol,
			"err", err,
		)
		return total, added, seriesAdded, &scrapeFailureError{area: scrapeFailureAreaParse, err: err}
	}
	if err != nil {
		sl.l.Debug(
			"Invalid content type on scrape, using fallback setting.",
			"content_type", contentType,
			"fallback_media_type", sl.fallbackScrapeProtocol,
			"err", err,
		)
	}
	var (
		appErrs         = appendErrors{}
		sampleLimitErr  error
		bucketLimitErr  error
		lset            labels.Labels     // Escapes to heap so hoisted out of loop.
		e               exemplar.Exemplar // Escapes to heap so hoisted out of loop.
		lastMeta        *metaEntry
		lastMetaMD      metadata.Metadata
		lastMetaFlushed bool
		lastMFName      []byte
	)

	exemplars := make([]exemplar.Exemplar, 0, 1)

	// Take an appender with limits.
	app := appenderWithLimits(sl.Appender, sl.sampleLimit, sl.bucketLimit, sl.maxSchema)

	// Until a scrape of the target succeeds, for example after a restart, the
	// storage may already hold the target's series while the cache does not.
	// Take their labels from the storage, so that the cache does not keep a
	// second copy. After that, a miss is usually a series new to the storage,
	// and GetRef would only add a hash and a lookup.
	var getRef storage.GetRef
	if sl.cache.successfulCount == 0 {
		getRef = storageGetRef(sl.Appender)
	}

	defer func() {
		if err != nil {
			return
		}
		// Flush and swap the cache as the scrape was non-empty.
		sl.cache.iterDone(true)
	}()

loop:
	for {
		var (
			et                       textparse.Entry
			sampleAdded, isHistogram bool
			met                      []byte
			parsedTimestamp          *int64
			val                      float64
			h                        *histogram.Histogram
			fh                       *histogram.FloatHistogram
		)
		if et, err = p.Next(); err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			} else {
				err = &scrapeFailureError{area: scrapeFailureAreaParse, err: err}
			}
			break
		}
		switch et {
		// TODO(bwplotka): Consider changing parser to give metadata at once instead of type, help and unit in separation, ideally on `Series()/Histogram()`
		// otherwise we can expose metadata without series on metadata API.
		case textparse.EntryType:
			// TODO(bwplotka): Build meta entry directly instead of locking and updating the map. This will
			// allow to properly update metadata when e.g unit was added, then removed;
			lastMFName, lastMeta = sl.cache.setType(p.Type())
			lastMetaFlushed = false
			continue
		case textparse.EntryHelp:
			lastMFName, lastMeta = sl.cache.setHelp(p.Help())
			lastMetaFlushed = false
			continue
		case textparse.EntryUnit:
			lastMFName, lastMeta = sl.cache.setUnit(p.Unit())
			lastMetaFlushed = false
			continue
		case textparse.EntryComment:
			continue
		case textparse.EntryHistogram:
			isHistogram = true
		default:
		}
		total++

		t := defTime
		if isHistogram {
			met, parsedTimestamp, h, fh = p.Histogram()
		} else {
			met, parsedTimestamp, val = p.Series()
		}
		if !sl.honorTimestamps {
			parsedTimestamp = nil
		}
		if parsedTimestamp != nil {
			t = *parsedTimestamp
		}

		metHash, ce, seriesCached, seriesAlreadyScraped := sl.cache.get(met)
		if !seriesCached && sl.cache.getDropped(metHash) {
			continue
		}
		var ref storage.SeriesRef

		if seriesCached {
			ref = ce.ref
			lset = ce.lset
		} else {
			p.Labels(&lset)

			// Add target labels and apply relabeling before storing the final label set.
			lset = sl.sampleMutator(lset)

			// The label set may be set to empty to indicate dropping.
			if lset.IsEmpty() {
				sl.cache.addDropped(metHash)
				continue
			}

			if !lset.Has(model.MetricNameLabel) {
				err = errNameLabelMandatory
				break loop
			}
			if !lset.IsValid(sl.validationScheme) {
				err = &scrapeFailureError{
					area: scrapeFailureAreaParse,
					err:  fmt.Errorf("invalid metric name or label names: %s", lset.String()),
				}
				break loop
			}

			// If any label limits is exceeded the scrape should fail.
			if err = verifyLabelLimits(lset, sl.labelLimits); err != nil {
				sl.metrics.targetScrapePoolExceededLabelLimits.Inc()
				break loop
			}

			if getRef != nil {
				// Parsers and relabeling build new labels on every call, so the next
				// iteration does not modify the storage's labels held in lset.
				if r, l := getRef.GetRef(lset, lset.Hash()); r != 0 {
					ref, lset = r, l
				}
			}
		}

		if seriesAlreadyScraped && parsedTimestamp == nil {
			err = storage.ErrDuplicateSampleForTimestamp
		} else {
			if sl.enableSTZeroIngestion {
				if stMs := p.StartTimestamp(); stMs != 0 {
					if isHistogram {
						if h != nil {
							ref, err = app.AppendHistogramSTZeroSample(ref, lset, t, stMs, h, nil)
						} else {
							ref, err = app.AppendHistogramSTZeroSample(ref, lset, t, stMs, nil, fh)
						}
					} else {
						ref, err = app.AppendSTZeroSample(ref, lset, t, stMs)
					}
					if err != nil && !errors.Is(err, storage.ErrOutOfOrderST) { // OOO is a common case, ignoring completely for now.
						// ST is an experimental feature. For now, we don't need to fail the
						// scrape on errors updating the created timestamp, log debug.
						sl.l.Debug("Error when appending ST in scrape loop", "series", string(met), "ct", stMs, "t", t, "err", err)
					}
				}
			}

			if isHistogram {
				if h != nil {
					ref, err = app.AppendHistogram(ref, lset, t, h, nil)
				} else {
					ref, err = app.AppendHistogram(ref, lset, t, nil, fh)
				}
			} else {
				ref, err = app.Append(ref, lset, t, val)
			}
		}

		if err == nil && seriesCached {
			// Append may return a new ref; keep the cache in sync.
			if ref != 0 {
				sl.cache.updateRef(metHash, &ce, ref)
			}
			if (parsedTimestamp == nil || sl.trackTimestampsStaleness) && ce.ref != 0 {
				sl.cache.trackStaleness(metHash)
			}
		}

		sampleAdded, err = sl.checkAddError(met, nil, err, &sampleLimitErr, &bucketLimitErr, &appErrs)
		if err != nil {
			if !errors.Is(err, storage.ErrNotFound) {
				sl.l.Debug("Unexpected error", "series", string(met), "err", err)
			}
			break loop
		}

		// If series wasn't cached (is new, not seen on previous scrape) we need need to add it to the scrape cache.
		// But we only do this for series that were appended to TSDB without errors.
		// If a series was new but we didn't append it due to sample_limit or other errors then we don't need
		// it in the scrape cache because we don't need to emit StaleNaNs for it when it disappears.
		if !seriesCached && sampleAdded {
			ce = sl.cache.addRef(metHash, ref, lset, nil)
			if ce.ref != 0 && (parsedTimestamp == nil || sl.trackTimestampsStaleness) {
				// Bypass staleness logic if there is an explicit timestamp.
				sl.cache.trackStaleness(metHash)
			}
			if sampleLimitErr == nil && bucketLimitErr == nil {
				seriesAdded++
			}
		}

		// Increment added even if there's an error so we correctly report the
		// number of samples remaining after relabeling.
		// We still report duplicated samples here since this number should be the exact number
		// of time series exposed on a scrape after relabelling.
		added++
		exemplars = exemplars[:0] // Reset and reuse the exemplar slice.
		for hasExemplar := p.Exemplar(&e); hasExemplar; hasExemplar = p.Exemplar(&e) {
			if !e.HasTs {
				if isHistogram {
					// We drop exemplars for native histograms if they don't have a timestamp.
					// Missing timestamps are deliberately not supported as we want to start
					// enforcing timestamps for exemplars as otherwise proper deduplication
					// is inefficient and purely based on heuristics: we cannot distinguish
					// between repeated exemplars and new instances with the same values.
					// This is done silently without logs as it is not an error but out of spec.
					// This does not affect classic histograms so that behaviour is unchanged.
					e = exemplar.Exemplar{} // Reset for next time round loop.
					continue
				}
				e.Ts = t
			}
			exemplars = append(exemplars, e)
			e = exemplar.Exemplar{} // Reset for next time round loop.
		}
		// Sort so that checking for duplicates / out of order is more efficient during validation.
		slices.SortFunc(exemplars, exemplar.Compare)
		outOfOrderExemplars := 0
		for _, e := range exemplars {
			_, exemplarErr := app.AppendExemplar(ref, lset, e)
			switch {
			case exemplarErr == nil:
				// Do nothing.
			case errors.Is(exemplarErr, storage.ErrOutOfOrderExemplar):
				outOfOrderExemplars++
			default:
				// Since exemplar storage is still experimental, we don't fail the scrape on ingestion errors.
				sl.l.Debug("Error while adding exemplar in AddExemplar", "exemplar", fmt.Sprintf("%+v", e), "err", exemplarErr)
			}
		}
		if outOfOrderExemplars > 0 && outOfOrderExemplars == len(exemplars) {
			// Only report out of order exemplars if all are out of order, otherwise this was a partial update
			// to some existing set of exemplars.
			appErrs.numExemplarOutOfOrder += outOfOrderExemplars
			sl.l.Debug("Out of order exemplars", "count", outOfOrderExemplars, "latest", fmt.Sprintf("%+v", exemplars[len(exemplars)-1]))
			sl.metrics.targetScrapeExemplarOutOfOrder.Add(float64(outOfOrderExemplars))
		}

		if sl.appendMetadataToWAL && lastMeta != nil {
			// Is it new series OR did metadata change for this family?
			if !seriesCached || lastMeta.lastIterChange == sl.cache.iter {
				// In majority cases we can trust that the current series/histogram is matching the lastMeta and lastMFName.
				// However, optional TYPE etc metadata and broken OM text can break this, detect those cases here.
				// TODO(https://github.com/prometheus/prometheus/issues/17900): Move this to text and OM parser.
				if !lastMetaFlushed {
					lastMetaMD = sl.cache.metadataOf(lastMeta)
					lastMetaFlushed = true
				}
				if isSeriesPartOfFamily(lset.Get(model.MetricNameLabel), lastMFName, lastMetaMD.Type) {
					if _, merr := app.UpdateMetadata(ref, lset, lastMetaMD); merr != nil {
						// No need to fail the scrape on errors appending metadata.
						sl.l.Debug("Error when appending metadata in scrape loop", "ref", fmt.Sprintf("%d", ref), "metadata", fmt.Sprintf("%+v", lastMetaMD), "err", merr)
					}
				}
			}
		}
	}
	if sampleLimitErr != nil {
		if err == nil {
			err = sampleLimitErr
		}
		// We only want to increment this once per scrape, so this is Inc'd outside the loop.
		sl.metrics.targetScrapeSampleLimit.Inc()
	}
	if bucketLimitErr != nil {
		if err == nil {
			err = bucketLimitErr // If sample limit is hit, that error takes precedence.
		}
		// We only want to increment this once per scrape, so this is Inc'd outside the loop.
		sl.metrics.targetScrapeNativeHistogramBucketLimit.Inc()
	}
	if appErrs.numOutOfOrder > 0 {
		sl.l.Warn("Error on ingesting out-of-order samples", "num_dropped", appErrs.numOutOfOrder)
	}
	if appErrs.numDuplicates > 0 {
		sl.l.Warn("Error on ingesting samples with different value but same timestamp", "num_dropped", appErrs.numDuplicates)
	}
	if appErrs.numOutOfBounds > 0 {
		sl.l.Warn("Error on ingesting samples that are too old or are too far into the future", "num_dropped", appErrs.numOutOfBounds)
	}
	if appErrs.numExemplarOutOfOrder > 0 {
		sl.l.Warn("Error on ingesting out-of-order exemplars", "num_dropped", appErrs.numExemplarOutOfOrder)
	}
	if err == nil {
		err = sl.updateStaleMarkers(app, defTime)
	}
	return total, added, seriesAdded, err
}

// TODO(https://github.com/prometheus/prometheus/issues/17900): Move this to text and OM parser.
func isSeriesPartOfFamily(mName string, mfName []byte, typ model.MetricType) bool {
	return isSeriesPartOfFamilyStr(mName, yoloString(mfName), typ)
}

func isSeriesPartOfFamilyStr(mName, mfNameStr string, typ model.MetricType) bool {
	if !strings.HasPrefix(mName, mfNameStr) { // Fast path.
		return false
	}

	var (
		gotMFName string
		ok        bool
	)
	switch typ {
	case model.MetricTypeCounter:
		// Prometheus allows _total, cut it from mf name to support this case.
		mfNameStr, _ = strings.CutSuffix(mfNameStr, "_total")

		gotMFName, ok = strings.CutSuffix(mName, "_total")
		if !ok {
			gotMFName = mName
		}
	case model.MetricTypeHistogram:
		gotMFName, ok = strings.CutSuffix(mName, "_bucket")
		if !ok {
			gotMFName, ok = strings.CutSuffix(mName, "_sum")
			if !ok {
				gotMFName, ok = strings.CutSuffix(mName, "_count")
				if !ok {
					gotMFName = mName
				}
			}
		}
	case model.MetricTypeGaugeHistogram:
		gotMFName, ok = strings.CutSuffix(mName, "_bucket")
		if !ok {
			gotMFName, ok = strings.CutSuffix(mName, "_gsum")
			if !ok {
				gotMFName, ok = strings.CutSuffix(mName, "_gcount")
				if !ok {
					gotMFName = mName
				}
			}
		}
	case model.MetricTypeSummary:
		gotMFName, ok = strings.CutSuffix(mName, "_sum")
		if !ok {
			gotMFName, ok = strings.CutSuffix(mName, "_count")
			if !ok {
				gotMFName = mName
			}
		}
	case model.MetricTypeInfo:
		// Technically prometheus text does not support info type, but we might
		// accidentally allow info type in prom parse, so support metric family names
		// with the _info explicitly too.
		mfNameStr, _ = strings.CutSuffix(mfNameStr, "_info")

		gotMFName, ok = strings.CutSuffix(mName, "_info")
		if !ok {
			gotMFName = mName
		}
	default:
		gotMFName = mName
	}
	return mfNameStr == gotMFName
}

// Adds samples to the appender, checking the error, and then returns the # of samples added,
// whether the caller should continue to process more samples, and any sample or bucket limit errors.
// Switch error cases for Sample and Bucket limits are checked first since they're more common
// during normal operation (e.g., accidental cardinality explosion, sudden traffic spikes).
// Current case ordering prevents exercising other cases when limits are exceeded.
// Remaining error cases typically occur only a few times, often during initial setup.
func (sl *scrapeLoop) checkAddError(met []byte, exemplars []exemplar.Exemplar, err error, sampleLimitErr, bucketLimitErr *error, appErrs *appendErrors) (sampleAdded bool, _ error) {
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errSampleLimit):
		// Keep on parsing output if we hit the limit, so we report the correct
		// total number of samples scraped.
		*sampleLimitErr = err
		return false, nil
	case errors.Is(err, errBucketLimit):
		// Keep on parsing output if we hit the limit, so we report the bucket
		// total number of samples scraped.
		*bucketLimitErr = err
		return false, nil
	case errors.Is(err, storage.ErrOutOfOrderSample):
		appErrs.numOutOfOrder++
		sl.l.Debug("Out of order sample", "series", string(met))
		sl.metrics.targetScrapeSampleOutOfOrder.Inc()
		return false, nil
	case errors.Is(err, storage.ErrDuplicateSampleForTimestamp):
		appErrs.numDuplicates++
		sl.l.Debug("Duplicate sample for timestamp", "series", string(met))
		sl.metrics.targetScrapeSampleDuplicate.Inc()
		return false, nil
	case errors.Is(err, storage.ErrOutOfBounds):
		appErrs.numOutOfBounds++
		sl.l.Debug("Out of bounds metric", "series", string(met))
		sl.metrics.targetScrapeSampleOutOfBounds.Inc()
		return false, nil
	case errors.Is(err, storage.ErrNotFound):
		return false, storage.ErrNotFound
	default:
		// If nothing from the above, check for partial errors. Do this here to not alloc the pErr on a hot path.
		if pErr, ok := errors.AsType[*storage.AppendPartialError](err); ok {
			outOfOrderExemplars := 0
			for _, e := range pErr.ExemplarErrors {
				if errors.Is(e, storage.ErrOutOfOrderExemplar) {
					outOfOrderExemplars++
				}
				// Since exemplar storage is still experimental, we don't fail or check other errors.
				// Debug log is emitted in TSDB already.
			}
			if outOfOrderExemplars > 0 && outOfOrderExemplars == len(exemplars) {
				// Only report out of order exemplars if all are out of order, otherwise this was a partial update
				// to some existing set of exemplars.
				appErrs.numExemplarOutOfOrder += outOfOrderExemplars
				sl.l.Debug("Out of order exemplars", "count", outOfOrderExemplars, "latest", fmt.Sprintf("%+v", exemplars[len(exemplars)-1]))
				sl.metrics.targetScrapeExemplarOutOfOrder.Add(float64(outOfOrderExemplars))
			}
			return true, nil
		}
		return false, err
	}
}

// reportSample represents automatically generated timeseries documented in
// https://prometheus.io/docs/concepts/jobs_instances/#automatically-generated-labels-and-time-series.
type reportSample struct {
	metadata.Metadata
	// name is the metric name suffixed with the invalid \xff unicode rune to avoid
	// collisions with scraped metrics in the cache.
	name []byte
	// cacheKey, if non-empty, is used instead of name for scrapeCache lookups
	// (also suffixed with \xff). Used for report metrics that carry extra labels.
	cacheKey []byte
	// label, if non-empty, is added to the metric's label set.
	label labels.Label
}

type scrapeFailureArea uint8

const (
	scrapeFailureAreaNone scrapeFailureArea = iota
	scrapeFailureAreaTimeout
	scrapeFailureAreaNetworkTLS
	scrapeFailureAreaNetworkOther
	scrapeFailureAreaHTTP4xx
	scrapeFailureAreaHTTP5xx
	scrapeFailureAreaHTTPOther
	scrapeFailureAreaParse
	scrapeFailureAreaScrapeLimit
	scrapeFailureAreaOther
)

var scrapeFailedMetadata = metadata.Metadata{
	Type: model.MetricTypeGauge,
	Help: "The failure reason for the last scrape. The 'area' label indicates the failure reason.",
	Unit: "",
}

func newScrapeFailedMetric(area string) reportSample {
	return reportSample{
		name:     []byte("scrapes_failed" + "\xff"),
		cacheKey: []byte("scrapes_failed_" + area + "\xff"),
		label:    labels.Label{Name: "area", Value: area},
		Metadata: scrapeFailedMetadata,
	}
}

var scrapeFailedMetrics = [...]reportSample{
	scrapeFailureAreaTimeout:      newScrapeFailedMetric("timeout"),
	scrapeFailureAreaNetworkTLS:   newScrapeFailedMetric("network_tls"),
	scrapeFailureAreaNetworkOther: newScrapeFailedMetric("network_other"),
	scrapeFailureAreaHTTP4xx:      newScrapeFailedMetric("http_4xx"),
	scrapeFailureAreaHTTP5xx:      newScrapeFailedMetric("http_5xx"),
	scrapeFailureAreaHTTPOther:    newScrapeFailedMetric("http_other"),
	scrapeFailureAreaParse:        newScrapeFailedMetric("parse"),
	scrapeFailureAreaScrapeLimit:  newScrapeFailedMetric("scrape_limit"),
	scrapeFailureAreaOther:        newScrapeFailedMetric("other"),
}

// The constants are suffixed with the invalid \xff unicode rune to avoid collisions
// with scraped metrics in the cache.
var (
	scrapeHealthMetric = reportSample{
		name: []byte("up" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Health of the scrape target. 1 means the target is healthy, 0 if the scrape failed.",
			Unit: "targets",
		},
	}
	scrapeDurationMetric = reportSample{
		name: []byte("scrape_duration_seconds" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Duration of the last scrape in seconds.",
			Unit: "seconds",
		},
	}
	scrapeSamplesMetric = reportSample{
		name: []byte("scrape_samples_scraped" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Number of samples last scraped.",
			Unit: "samples",
		},
	}
	samplesPostRelabelMetric = reportSample{
		name: []byte("scrape_samples_post_metric_relabeling" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Number of samples remaining after metric relabeling was applied.",
			Unit: "samples",
		},
	}
	scrapeSeriesAddedMetric = reportSample{
		name: []byte("scrape_series_added" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "Number of series in the last scrape.",
			Unit: "series",
		},
	}
	scrapeTimeoutMetric = reportSample{
		name: []byte("scrape_timeout_seconds" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "The configured scrape timeout for a target.",
			Unit: "seconds",
		},
	}
	scrapeSampleLimitMetric = reportSample{
		name: []byte("scrape_sample_limit" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "The configured sample limit for a target. Returns zero if there is no limit configured.",
			Unit: "samples",
		},
	}
	scrapeBodySizeBytesMetric = reportSample{
		name: []byte("scrape_body_size_bytes" + "\xff"),
		Metadata: metadata.Metadata{
			Type: model.MetricTypeGauge,
			Help: "The uncompressed size of the last scrape response, if successful. Scrapes failing because body_size_limit is exceeded report -1, other scrape failures report 0.",
			Unit: "bytes",
		},
	}
)

func (sl *scrapeLoop) report(app scrapeLoopAppendAdapter, start time.Time, duration time.Duration, scraped, added, seriesAdded, bytes int, scrapeErr error) (err error) {
	sl.scraper.Report(start, duration, scrapeErr)

	ts := timestamp.FromTime(start)

	var health float64
	if scrapeErr == nil {
		health = 1
	}
	b := labels.NewBuilderWithSymbolTable(sl.symbolTable)

	if err = app.addReportSample(scrapeHealthMetric, ts, health, b, false); err != nil {
		return err
	}
	if err = app.addReportSample(scrapeDurationMetric, ts, duration.Seconds(), b, false); err != nil {
		return err
	}
	if err = app.addReportSample(scrapeSamplesMetric, ts, float64(scraped), b, false); err != nil {
		return err
	}
	if err = app.addReportSample(samplesPostRelabelMetric, ts, float64(added), b, false); err != nil {
		return err
	}
	if err = app.addReportSample(scrapeSeriesAddedMetric, ts, float64(seriesAdded), b, false); err != nil {
		return err
	}
	if sl.reportExtraMetrics {
		if err = app.addReportSample(scrapeTimeoutMetric, ts, sl.timeout.Seconds(), b, false); err != nil {
			return err
		}
		if err = app.addReportSample(scrapeSampleLimitMetric, ts, float64(sl.sampleLimit), b, false); err != nil {
			return err
		}
		if err = app.addReportSample(scrapeBodySizeBytesMetric, ts, float64(bytes), b, false); err != nil {
			return err
		}
		var activeArea scrapeFailureArea
		if scrapeErr != nil {
			activeArea = classifyScrapeError(scrapeErr)
			if err = app.addReportSample(scrapeFailedMetrics[activeArea], ts, 1.0, b, false); err != nil {
				return err
			}
		}
		if sl.cache.lastScrapeFailedArea != scrapeFailureAreaNone && sl.cache.lastScrapeFailedArea != activeArea {
			if err = app.addReportSample(scrapeFailedMetrics[sl.cache.lastScrapeFailedArea], ts, math.Float64frombits(value.StaleNaN), b, true); err != nil {
				return err
			}
		}
		sl.cache.lastScrapeFailedArea = activeArea
	}
	return err
}

func (sl *scrapeLoop) reportStale(app scrapeLoopAppendAdapter, start time.Time) (err error) {
	ts := timestamp.FromTime(start)
	stale := math.Float64frombits(value.StaleNaN)
	b := labels.NewBuilder(labels.EmptyLabels())

	if err = app.addReportSample(scrapeHealthMetric, ts, stale, b, true); err != nil {
		return err
	}
	if err = app.addReportSample(scrapeDurationMetric, ts, stale, b, true); err != nil {
		return err
	}
	if err = app.addReportSample(scrapeSamplesMetric, ts, stale, b, true); err != nil {
		return err
	}
	if err = app.addReportSample(samplesPostRelabelMetric, ts, stale, b, true); err != nil {
		return err
	}
	if err = app.addReportSample(scrapeSeriesAddedMetric, ts, stale, b, true); err != nil {
		return err
	}
	if sl.reportExtraMetrics {
		if err = app.addReportSample(scrapeTimeoutMetric, ts, stale, b, true); err != nil {
			return err
		}
		if err = app.addReportSample(scrapeSampleLimitMetric, ts, stale, b, true); err != nil {
			return err
		}
		if err = app.addReportSample(scrapeBodySizeBytesMetric, ts, stale, b, true); err != nil {
			return err
		}
		if sl.cache.lastScrapeFailedArea != scrapeFailureAreaNone {
			if err = app.addReportSample(scrapeFailedMetrics[sl.cache.lastScrapeFailedArea], ts, stale, b, true); err != nil {
				return err
			}
			sl.cache.lastScrapeFailedArea = scrapeFailureAreaNone
		}
	}
	return err
}

func classifyHTTPStatusArea(statusCode int) scrapeFailureArea {
	switch {
	case statusCode >= 400 && statusCode < 500:
		return scrapeFailureAreaHTTP4xx
	case statusCode >= 500 && statusCode < 600:
		return scrapeFailureAreaHTTP5xx
	default:
		return scrapeFailureAreaHTTPOther
	}
}

func classifyClientScrapeError(ctx context.Context, err error, tlsFailed bool) error {
	if isTimeoutError(err) {
		return &scrapeFailureError{area: scrapeFailureAreaTimeout, err: err}
	}
	if isScrapeLimitError(err) {
		return err
	}
	if _, ok := errors.AsType[*scrapeFailureError](err); ok {
		return err
	}
	if ctx.Err() == context.DeadlineExceeded {
		return &scrapeFailureError{area: scrapeFailureAreaTimeout, err: err}
	}
	if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
		return err
	}
	if tlsFailed || errors.Is(err, http.ErrSchemeMismatch) || isTLSAlertError(err) {
		return &scrapeFailureError{area: scrapeFailureAreaNetworkTLS, err: err}
	}
	return &scrapeFailureError{area: scrapeFailureAreaNetworkOther, err: err}
}

func classifyReadError(ctx context.Context, err, bodyErr error, compressed bool) error {
	if isTimeoutError(err) || (bodyErr != nil && isTimeoutError(bodyErr)) || ctx.Err() == context.DeadlineExceeded {
		return &scrapeFailureError{area: scrapeFailureAreaTimeout, err: err}
	}
	if errors.Is(err, context.Canceled) || (bodyErr != nil && errors.Is(bodyErr, context.Canceled)) || ctx.Err() == context.Canceled {
		return err
	}
	if isTLSAlertError(err) || (bodyErr != nil && isTLSAlertError(bodyErr)) {
		return &scrapeFailureError{area: scrapeFailureAreaNetworkTLS, err: err}
	}
	if bodyErr != nil || !compressed {
		return &scrapeFailureError{area: scrapeFailureAreaNetworkOther, err: err}
	}
	return &scrapeFailureError{area: scrapeFailureAreaParse, err: err}
}

func isTLSAlertError(err error) bool {
	if _, ok := errors.AsType[tls.AlertError](err); ok {
		return true
	}
	// In TLS 1.3, the client can complete its handshake (reporting nil to
	// httptrace.ClientTrace.TLSHandshakeDone) before the server sends a
	// post-handshake alert such as certificate_required or bad_certificate.
	// crypto/tls wraps those alerts in a *net.OpError with an unexported alert
	// error whose message is prefixed with "tls: ".
	for cur := err; cur != nil; {
		opErr, ok := errors.AsType[*net.OpError](cur)
		if !ok {
			break
		}
		if (opErr.Op == "remote error" || opErr.Op == "local error") &&
			opErr.Net == "" &&
			opErr.Err != nil &&
			strings.HasPrefix(opErr.Err.Error(), "tls: ") {
			return true
		}
		cur = errors.Unwrap(opErr)
	}
	return false
}

func isScrapeLimitError(err error) bool {
	return errors.Is(err, errBodySizeLimit) ||
		errors.Is(err, errSampleLimit) ||
		errors.Is(err, errBucketLimit) ||
		errors.Is(err, errLabelLimit) ||
		errors.Is(err, errLabelNameLengthLimit) ||
		errors.Is(err, errLabelValueLengthLimit) ||
		errors.Is(err, errTargetLimit)
}

func classifyScrapeError(err error) scrapeFailureArea {
	if isTimeoutError(err) {
		return scrapeFailureAreaTimeout
	}
	if isScrapeLimitError(err) {
		return scrapeFailureAreaScrapeLimit
	}
	if errors.Is(err, errNameLabelMandatory) || errors.Is(err, errZstdNotEnabled) {
		return scrapeFailureAreaParse
	}
	if fe, ok := errors.AsType[*scrapeFailureError](err); ok {
		return fe.area
	}
	return scrapeFailureAreaOther
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	// Walk nested net.Error values because (*url.Error).Timeout and (*net.OpError).Timeout
	// check only their direct Err field without unwrapping intermediate fmt.Errorf wrappers.
	for cur := err; cur != nil; {
		netErr, ok := errors.AsType[net.Error](cur)
		if !ok {
			break
		}
		if netErr.Timeout() {
			return true
		}
		cur = errors.Unwrap(netErr)
	}
	return false
}

func (sl *scrapeLoopAppender) addReportSample(s reportSample, t int64, v float64, b *labels.Builder, rejectOOO bool) (err error) {
	cacheKey := s.cacheKey
	if len(cacheKey) == 0 {
		cacheKey = s.name
	}
	metHash, ce, ok, _ := sl.cache.get(cacheKey)
	var ref storage.SeriesRef
	var lset labels.Labels
	if ok {
		ref = ce.ref
		lset = ce.lset
	} else {
		// The constants are suffixed with the invalid \xff unicode rune to avoid collisions
		// with scraped metrics in the cache.
		// We have to drop it when building the actual metric.
		b.Reset(labels.EmptyLabels())
		b.Set(model.MetricNameLabel, string(s.name[:len(s.name)-1]))
		if s.label.Name != "" {
			b.Set(s.label.Name, s.label.Value)
		}
		lset = sl.reportSampleMutator(b.Labels())
	}

	// This will be improved in AppenderV2.
	if rejectOOO {
		sl.SetOptions(&aOptionRejectEarlyOOO)
		ref, err = sl.Append(ref, lset, t, v)
		sl.SetOptions(nil)
	} else {
		ref, err = sl.Append(ref, lset, t, v)
	}

	switch {
	case err == nil:
		if !ok {
			sl.cache.addRef(metHash, ref, lset, nil)
			// We only need to add metadata once a scrape target appears.
			if sl.appendMetadataToWAL {
				if _, merr := sl.UpdateMetadata(ref, lset, s.Metadata); merr != nil {
					sl.l.Debug("Error when appending metadata in addReportSample", "ref", fmt.Sprintf("%d", ref), "metadata", fmt.Sprintf("%+v", s.Metadata), "err", merr)
				}
			}
		}
		return nil
	case errors.Is(err, storage.ErrOutOfOrderSample), errors.Is(err, storage.ErrDuplicateSampleForTimestamp):
		// Do not log here, as this is expected if a target goes away and comes back
		// again with a new scrape loop.
		return nil
	default:
		return err
	}
}

// zeroConfig returns a new scrape config that only contains configuration items
// that alter metrics.
func zeroConfig(c *config.ScrapeConfig) *config.ScrapeConfig {
	z := *c
	// We zero out the fields that for sure don't affect scrape.
	z.ScrapeInterval = 0
	z.ClearScrapeTimeout()
	z.SampleLimit = 0
	z.HTTPClientConfig = config_util.HTTPClientConfig{}
	return &z
}

// reusableCache compares two scrape config and tells whether the cache is still
// valid.
func reusableCache(r, l *config.ScrapeConfig) bool {
	if r == nil || l == nil {
		return false
	}
	return reflect.DeepEqual(zeroConfig(r), zeroConfig(l))
}

// CtxKey is a dedicated type for keys of context-embedded values propagated
// with the scrape context.
type ctxKey int

// Valid CtxKey values.
const (
	ctxKeyMetadata ctxKey = iota + 1
	ctxKeyTarget
)

func ContextWithMetricMetadataStore(ctx context.Context, s MetricMetadataStore) context.Context {
	return context.WithValue(ctx, ctxKeyMetadata, s)
}

func MetricMetadataStoreFromContext(ctx context.Context) (MetricMetadataStore, bool) {
	s, ok := ctx.Value(ctxKeyMetadata).(MetricMetadataStore)
	return s, ok
}

func ContextWithTarget(ctx context.Context, t *Target) context.Context {
	return context.WithValue(ctx, ctxKeyTarget, t)
}

func TargetFromContext(ctx context.Context) (*Target, bool) {
	t, ok := ctx.Value(ctxKeyTarget).(*Target)
	return t, ok
}

func pickSchema(bucketFactor float64) int32 {
	if bucketFactor <= 1 {
		bucketFactor = 1.00271
	}
	floor := math.Floor(-math.Log2(math.Log2(bucketFactor)))
	switch {
	case floor >= float64(histogram.ExponentialSchemaMax):
		return histogram.ExponentialSchemaMax
	case floor <= float64(histogram.ExponentialSchemaMin):
		return histogram.ExponentialSchemaMin
	default:
		return int32(floor)
	}
}

// UnixSocketLabel is the name of the label that holds the unix socket path
// to connect to for scraping. When set, the scrape client will connect via
// the specified Unix domain socket instead of the target's __address__.
const UnixSocketLabel = "__unix_socket__"

// newUnixSocketScrapeClient returns a scrape client that dials the given
// unix domain socket instead of the request URL host. Each socket path needs
// its own client: the HTTP transport pools idle connections by scheme and
// host:port only, so a client shared across sockets could reuse a connection
// dialed to a different socket.
func newUnixSocketScrapeClient(socketPath string, cfg config_util.HTTPClientConfig, name string, optFuncs ...config_util.HTTPClientOption) (*http.Client, error) {
	// Using WithDialContextFunc ensures the dial function is installed
	// during transport construction, before any auth or TLS file-watching
	// wrappers are applied. Prepend so that callers can override this
	// default via optFuncs.
	optFuncs = append([]config_util.HTTPClientOption{config_util.WithDialContextFunc(
		func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	)}, optFuncs...)
	return newScrapeClient(cfg, name, optFuncs...)
}

// failingRoundTripper fails every request with a fixed error. It stands in
// for a scrape client that could not be built, so that the affected targets
// fail to scrape instead of silently scraping the wrong endpoint.
type failingRoundTripper struct{ err error }

func (rt failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, &scrapeFailureError{area: scrapeFailureAreaOther, err: rt.err}
}

func newScrapeClient(cfg config_util.HTTPClientConfig, name string, optFuncs ...config_util.HTTPClientOption) (*http.Client, error) {
	client, err := config_util.NewClientFromConfig(cfg, name, optFuncs...)
	if err != nil {
		return nil, fmt.Errorf("error creating HTTP client: %w", err)
	}
	client.Transport = otelhttp.NewTransport(
		client.Transport,
		otelhttp.WithClientTrace(func(ctx context.Context) *httptrace.ClientTrace {
			return otelhttptrace.NewClientTrace(ctx, otelhttptrace.WithoutSubSpans())
		}),
	)
	return client, nil
}
