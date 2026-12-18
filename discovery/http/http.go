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

//nolint:revive // Ingore package name that conflicts with stdlib.
package http

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alecthomas/units"
	"github.com/grafana/regexp"
	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/version"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/targetgroup"
)

const (
	httpSDURLLabel = model.MetaLabelPrefix + "url"

	// zstdMaxWindowSize caps the zstd decoder window to mitigate decompression bombs.
	zstdMaxWindowSize = 8 << 20

	// maxBackoffFloor is the minimum upper bound for error backoff.
	maxBackoffFloor = 5 * time.Minute
)

var (
	// DefaultSDConfig is the default HTTP SD configuration.
	DefaultSDConfig = SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		RefreshInterval:  model.Duration(60 * time.Second),
	}
	userAgent        = version.PrometheusUserAgent()
	matchContentType = regexp.MustCompile(`^(?i:application\/json(;\s*charset=("utf-8"|utf-8))?)$`)

	errBodySizeLimit = errors.New("HTTP SD response exceeded body_size_limit")

	zstdDecoderPool = sync.Pool{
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
)

func init() {
	discovery.RegisterConfig(&SDConfig{})
}

// SDConfig is the configuration for HTTP based discovery.
type SDConfig struct {
	HTTPClientConfig config.HTTPClientConfig `yaml:",inline"`
	RefreshInterval  model.Duration          `yaml:"refresh_interval,omitempty"`
	RequestTimeout   model.Duration          `yaml:"request_timeout,omitempty"`
	BodySizeLimit    units.Base2Bytes        `yaml:"body_size_limit,omitempty"`
	MaxStaleDuration model.Duration          `yaml:"max_stale_duration,omitempty"`
	CacheFile        string                  `yaml:"cache_file,omitempty"`
	URL              string                  `yaml:"url"`
}

// NewDiscovererMetrics implements discovery.Config.
func (*SDConfig) NewDiscovererMetrics(reg prometheus.Registerer, rmi discovery.RefreshMetricsInstantiator) discovery.DiscovererMetrics {
	return newDiscovererMetrics(reg, rmi)
}

// Name returns the name of the Config.
func (*SDConfig) Name() string { return "http" }

// NewDiscoverer returns a Discoverer for the Config.
func (c *SDConfig) NewDiscoverer(opts discovery.DiscovererOptions) (discovery.Discoverer, error) {
	return NewDiscovery(c, opts)
}

// SetDirectory joins any relative file paths with dir.
func (c *SDConfig) SetDirectory(dir string) {
	c.HTTPClientConfig.SetDirectory(dir)
	if c.CacheFile != "" {
		c.CacheFile = config.JoinDir(dir, c.CacheFile)
	}
}

// UnmarshalYAML implements the yaml.Unmarshaler interface.
func (c *SDConfig) UnmarshalYAML(unmarshal func(any) error) error {
	*c = DefaultSDConfig
	type plain SDConfig
	err := unmarshal((*plain)(c))
	if err != nil {
		return err
	}
	if c.URL == "" {
		return errors.New("URL is missing")
	}
	parsedURL, err := url.Parse(c.URL)
	if err != nil {
		return err
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return errors.New("URL scheme must be 'http' or 'https'")
	}
	if parsedURL.Host == "" {
		return errors.New("host is missing in URL")
	}
	if c.RequestTimeout < 0 {
		return errors.New("request_timeout must not be negative")
	}
	if c.BodySizeLimit < 0 {
		return errors.New("body_size_limit must not be negative")
	}
	if c.MaxStaleDuration < 0 {
		return errors.New("max_stale_duration must not be negative")
	}
	return c.HTTPClientConfig.Validate()
}

// Discovery provides service discovery functionality based
// on HTTP endpoints that return target groups in JSON format.
type Discovery struct {
	logger           *slog.Logger
	url              string
	client           *http.Client
	refreshInterval  time.Duration
	requestTimeout   time.Duration
	bodySizeLimit    int64
	maxStaleDuration time.Duration
	cacheFile        string
	tgLastLength     int
	activeGroups     map[string]*targetgroup.Group
	lastSuccess      time.Time
	etag             string
	lastModified     string
	metrics          *httpMetrics
	refreshMetrics   atomic.Pointer[discovery.RefreshMetrics]
}

// NewDiscovery returns a new HTTP discovery for the given config.
func NewDiscovery(conf *SDConfig, opts discovery.DiscovererOptions) (*Discovery, error) {
	m, ok := opts.Metrics.(*httpMetrics)
	if !ok {
		return nil, errors.New("invalid discovery metrics type")
	}

	if opts.Logger == nil {
		opts.Logger = promslog.NewNopLogger()
	}

	client, err := config.NewClientFromConfig(conf.HTTPClientConfig, "http", opts.HTTPClientOptions...)
	if err != nil {
		return nil, err
	}

	refreshInterval := time.Duration(conf.RefreshInterval)
	requestTimeout := time.Duration(conf.RequestTimeout)
	if requestTimeout <= 0 {
		requestTimeout = refreshInterval
	}

	d := &Discovery{
		logger:           opts.Logger,
		url:              conf.URL,
		client:           client,
		refreshInterval:  refreshInterval, // Stored to be sent as headers and govern polling.
		requestTimeout:   requestTimeout,
		bodySizeLimit:    int64(conf.BodySizeLimit),
		maxStaleDuration: time.Duration(conf.MaxStaleDuration),
		cacheFile:        conf.CacheFile,
		activeGroups:     make(map[string]*targetgroup.Group),
		metrics:          m,
	}
	d.UpdateSetName(opts.SetName)
	return d, nil
}

// UpdateSetName labels the refresh metrics with a new config name without restarting the discoverer.
func (d *Discovery) UpdateSetName(setName string) {
	d.refreshMetrics.Store(d.metrics.refreshMetrics.Instantiate("http", setName))
}

// Run implements discovery.Discoverer.
func (d *Discovery) Run(ctx context.Context, ch chan<- []*targetgroup.Group) {
	if cached := d.loadCache(time.Now()); len(cached) > 0 {
		select {
		case ch <- cached:
		case <-ctx.Done():
			return
		}
	}

	consecutiveFailures := 0

	for {
		now := time.Now()
		res, err := d.refreshPoll(ctx)
		rm := d.refreshMetrics.Load()
		rm.Duration.Observe(time.Since(now).Seconds())
		rm.DurationHistogram.Observe(time.Since(now).Seconds())

		var wait time.Duration
		if err != nil {
			rm.Failures.Inc()
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return
			}
			d.logger.Error("Unable to refresh target groups", "err", err.Error())
			if expired := d.expireIfStale(time.Now()); len(expired) > 0 {
				select {
				case ch <- expired:
				case <-ctx.Done():
					return
				}
			}
			consecutiveFailures++
			wait = d.errorWait(consecutiveFailures, res.retryAfter)
		} else {
			consecutiveFailures = 0
			wait = d.refreshInterval
			if !res.notModified {
				select {
				case ch <- res.tgs:
				case <-ctx.Done():
					return
				}
			}
		}

		if !d.waitWithStaleCheck(ctx, ch, wait) {
			return
		}
	}
}

func (d *Discovery) waitWithStaleCheck(ctx context.Context, ch chan<- []*targetgroup.Group, wait time.Duration) bool {
	if wait <= 0 {
		wait = time.Millisecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()

	for {
		var staleCh <-chan time.Time
		var staleTimer *time.Timer
		if rem, ok := d.timeUntilStale(time.Now()); ok {
			staleTimer = time.NewTimer(rem)
			staleCh = staleTimer.C
		}

		select {
		case <-timer.C:
			if staleTimer != nil {
				staleTimer.Stop()
			}
			return true
		case <-staleCh:
			if expired := d.expireIfStale(time.Now()); len(expired) > 0 {
				select {
				case ch <- expired:
				case <-ctx.Done():
					return false
				}
			}
		case <-ctx.Done():
			if staleTimer != nil {
				staleTimer.Stop()
			}
			return false
		}
	}
}

func (d *Discovery) timeUntilStale(now time.Time) (time.Duration, bool) {
	if d.maxStaleDuration <= 0 || d.lastSuccess.IsZero() || len(d.activeGroups) == 0 {
		return 0, false
	}
	rem := max(d.maxStaleDuration-now.Sub(d.lastSuccess), 0)
	return rem, true
}

func (d *Discovery) expireIfStale(now time.Time) []*targetgroup.Group {
	if d.maxStaleDuration <= 0 || d.lastSuccess.IsZero() || len(d.activeGroups) == 0 {
		return nil
	}
	if now.Sub(d.lastSuccess) < d.maxStaleDuration {
		return nil
	}

	sources := make([]string, 0, len(d.activeGroups))
	for src := range d.activeGroups {
		sources = append(sources, src)
	}
	slices.Sort(sources)

	expired := make([]*targetgroup.Group, 0, len(sources))
	for _, src := range sources {
		expired = append(expired, &targetgroup.Group{Source: src})
	}

	d.activeGroups = make(map[string]*targetgroup.Group)
	d.tgLastLength = 0
	// Clear cache validators so the next healthy response repopulates targets instead of returning 304.
	d.etag = ""
	d.lastModified = ""
	d.removeCache()
	d.metrics.staleExpirationsTotal.Inc()
	d.logger.Warn("Clearing stale HTTP SD targets after max_stale_duration elapsed", "age", now.Sub(d.lastSuccess), "max_stale_duration", d.maxStaleDuration)

	return expired
}

func (d *Discovery) errorWait(consecutiveFailures int, retryAfter time.Duration) time.Duration {
	base := d.refreshInterval
	if base <= 0 {
		base = time.Second
	}
	maxWait := max(maxBackoffFloor, 4*base)

	backoff := base
	for i := 1; i < consecutiveFailures && backoff < maxWait; i++ {
		if backoff > maxWait/2 {
			backoff = maxWait
			break
		}
		backoff *= 2
	}

	// Apply +/-10% jitter to avoid synchronized fleet retries.
	if backoff > 0 {
		jitterRange := backoff / 5
		if jitterRange > 0 {
			backoff = backoff - jitterRange/2 + time.Duration(rand.Int64N(int64(jitterRange)))
		}
	}

	if retryAfter > backoff {
		return retryAfter
	}
	return backoff
}

type pollResult struct {
	tgs         []*targetgroup.Group
	notModified bool
	retryAfter  time.Duration
}

// Refresh performs a single synchronous HTTP SD poll.
// When the endpoint replies with 304 Not Modified, Refresh returns (nil, nil).
func (d *Discovery) Refresh(ctx context.Context) ([]*targetgroup.Group, error) {
	res, err := d.refreshPoll(ctx)
	if err != nil {
		return nil, err
	}
	if res.notModified {
		return nil, nil
	}
	return res.tgs, nil
}

func (d *Discovery) refreshPoll(ctx context.Context) (pollResult, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if d.requestTimeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, d.requestTimeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, d.url, http.NoBody)
	if err != nil {
		return pollResult{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "zstd, gzip")
	req.Header.Set("X-Prometheus-Refresh-Interval-Seconds", strconv.FormatFloat(d.refreshInterval.Seconds(), 'f', -1, 64))
	sentConditional := false
	if d.etag != "" {
		req.Header.Set("If-None-Match", d.etag)
		sentConditional = true
	}
	if d.lastModified != "" {
		req.Header.Set("If-Modified-Since", d.lastModified)
		sentConditional = true
	}

	resp, err := d.client.Do(req)
	if err != nil {
		d.metrics.failuresCount.Inc()
		d.metrics.requestsCount.WithLabelValues("error").Inc()
		return pollResult{}, err
	}
	drainBody := true
	defer func() {
		if drainBody {
			// Drain a bounded prefix so small error/304 bodies still reuse keep-alive connections
			// without letting oversized responses stall or DoS the discoverer.
			_, _ = io.CopyN(io.Discard, resp.Body, 4096)
		}
		resp.Body.Close()
	}()

	d.metrics.requestsCount.WithLabelValues(strconv.Itoa(resp.StatusCode)).Inc()

	if resp.StatusCode == http.StatusNotModified && sentConditional {
		if etag := resp.Header.Get("ETag"); etag != "" {
			d.etag = etag
		}
		if lm := resp.Header.Get("Last-Modified"); lm != "" {
			d.lastModified = lm
		}
		now := time.Now()
		d.lastSuccess = now
		d.saveCache(now)
		return pollResult{notModified: true}, nil
	}

	if resp.StatusCode != http.StatusOK {
		d.metrics.failuresCount.Inc()
		var retryAfter time.Duration
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		}
		return pollResult{retryAfter: retryAfter}, fmt.Errorf("server returned HTTP status %s", resp.Status)
	}

	if !matchContentType.MatchString(strings.TrimSpace(resp.Header.Get("Content-Type"))) {
		d.metrics.failuresCount.Inc()
		return pollResult{}, fmt.Errorf("unsupported content type %q", resp.Header.Get("Content-Type"))
	}

	b, err := d.readResponseBody(resp)
	if err != nil {
		drainBody = false
		d.metrics.failuresCount.Inc()
		return pollResult{}, err
	}
	d.metrics.responseBytesTotal.Add(float64(len(b)))

	var targetGroups []*targetgroup.Group
	if err := json.Unmarshal(b, &targetGroups); err != nil {
		d.metrics.failuresCount.Inc()
		return pollResult{}, err
	}

	for i, tg := range targetGroups {
		if tg == nil {
			d.metrics.failuresCount.Inc()
			return pollResult{}, errors.New("nil target group item found")
		}

		tg.Source = urlSource(d.url, i)
		if tg.Labels == nil {
			tg.Labels = model.LabelSet{}
		}
		tg.Labels[httpSDURLLabel] = model.LabelValue(d.url)
	}

	targetGroups = d.applyV1Snapshot(targetGroups)

	// Update cache validators only after the response has been fully validated.
	d.etag = resp.Header.Get("ETag")
	d.lastModified = resp.Header.Get("Last-Modified")
	now := time.Now()
	d.lastSuccess = now
	d.saveCache(now)

	return pollResult{tgs: targetGroups}, nil
}

func (d *Discovery) applyV1Snapshot(targetGroups []*targetgroup.Group) []*targetgroup.Group {
	newActive := make(map[string]*targetgroup.Group, len(targetGroups))
	seen := make(map[string]struct{}, len(targetGroups))

	for _, tg := range targetGroups {
		seen[tg.Source] = struct{}{}
		if len(tg.Targets) > 0 {
			newActive[tg.Source] = tg
		}
	}

	// Generate empty updates for v1 index sources that disappeared.
	l := len(targetGroups)
	for i := l; i < d.tgLastLength; i++ {
		src := urlSource(d.url, i)
		seen[src] = struct{}{}
		targetGroups = append(targetGroups, &targetgroup.Group{Source: src})
	}

	// Generate empty updates for any other previously active sources (e.g. from cache).
	var extra []string
	for src := range d.activeGroups {
		if _, ok := seen[src]; !ok {
			extra = append(extra, src)
		}
	}
	slices.Sort(extra)
	for _, src := range extra {
		targetGroups = append(targetGroups, &targetgroup.Group{Source: src})
	}

	d.activeGroups = newActive
	d.tgLastLength = l
	return targetGroups
}

func (d *Discovery) readResponseBody(resp *http.Response) ([]byte, error) {
	reader, cleanup, err := decodeBody(resp.Body, resp.Header.Get("Content-Encoding"))
	if err != nil {
		return nil, err
	}
	defer cleanup()

	if d.bodySizeLimit > 0 {
		b, err := io.ReadAll(io.LimitReader(reader, d.bodySizeLimit+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > d.bodySizeLimit {
			return nil, errBodySizeLimit
		}
		return b, nil
	}

	return io.ReadAll(reader)
}

func decodeBody(body io.Reader, contentEncoding string) (io.Reader, func(), error) {
	switch strings.ToLower(strings.TrimSpace(contentEncoding)) {
	case "", "identity":
		return body, func() {}, nil
	case "gzip":
		gzr, err := gzip.NewReader(body)
		if err != nil {
			return nil, nil, err
		}
		return gzr, func() { _ = gzr.Close() }, nil
	case "zstd":
		zstdr := zstdDecoderPool.Get().(*zstd.Decoder)
		if err := zstdr.Reset(body); err != nil {
			_ = zstdr.Reset(nil)
			zstdDecoderPool.Put(zstdr)
			return nil, nil, err
		}
		return zstdr, func() {
			_ = zstdr.Reset(nil)
			zstdDecoderPool.Put(zstdr)
		}, nil
	default:
		return nil, nil, fmt.Errorf("unsupported content encoding %q", contentEncoding)
	}
}

func parseRetryAfter(val string, now time.Time) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

// urlSource returns a source ID for the i-th target group per URL.
func urlSource(url string, i int) string {
	return fmt.Sprintf("%s:%d", url, i)
}
