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

package tsdb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	stdatomic "sync/atomic" //nolint:depguard
	"time"
	"unique"

	"github.com/oklog/ulid/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promslog"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/index"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/tombstones"
	"github.com/prometheus/prometheus/tsdb/wlog"
	"github.com/prometheus/prometheus/util/zeropool"
)

var (
	// ErrInvalidSample is returned if an appended sample is not valid and can't
	// be ingested.
	ErrInvalidSample = errors.New("invalid sample")
	// ErrInvalidExemplar is returned if an appended exemplar is not valid and can't
	// be ingested.
	ErrInvalidExemplar = errors.New("invalid exemplar")
	// ErrAppenderClosed is returned if an appender has already be successfully
	// rolled back or committed.
	ErrAppenderClosed = errors.New("appender closed")

	// defaultIsolationDisabled is true if isolation is disabled by default.
	defaultIsolationDisabled = false

	defaultWALReplayConcurrency = runtime.GOMAXPROCS(0)
)

// Head handles reads and writes of time series data within a time window.
type Head struct {
	chunkRange     atomic.Int64
	numSeries      atomic.Uint64
	numStaleSeries atomic.Uint64
	// Native histogram counters, tracking the number of series whose most recent
	// in-order sample is a native histogram and the total number of buckets across
	// those series.
	numNativeHistogramSeries  atomic.Uint64
	numNativeHistogramBuckets atomic.Uint64

	minOOOTime, maxOOOTime   atomic.Int64 // TODO(jesusvazquez) These should be updated after garbage collection.
	minTime, maxTime         atomic.Int64 // Current min and max of the samples included in the head. minTime != math.MaxInt64 is used to determine whether the head has been initialized, so care must be taken that the initialized state only changes after maxTime is already updated.
	minValidTime             atomic.Int64 // Mint allowed to be added to the head. It shouldn't be lower than the maxt of the last persisted block.
	lastWALTruncationTime    atomic.Int64
	lastMemoryTruncationTime atomic.Int64
	lastSeriesID             atomic.Uint64
	// All the ooo m-map chunks should be after this. This is used to truncate old ooo m-map chunks.
	// This should be typecasted to chunks.ChunkDiskMapperRef after loading.
	minOOOMmapRef atomic.Uint64

	// Keep the embedded 64-bit atomics next to the other atomics above for
	// alignment on 32-bit platforms.
	shardBucketRepairStats shardBucketRepairStats

	metrics         *headMetrics
	opts            *HeadOptions
	wal, wbl        *wlog.WL
	exemplarMetrics *ExemplarMetrics
	exemplars       ExemplarStorage
	logger          *slog.Logger
	// TODO(bwplotka): Consider using record.Pools that's reused with WAL watchers.
	seriesRecordCandidatesPool zeropool.Pool[[]seriesRecordCandidate]
	floatsPool                 zeropool.Pool[[]record.RefSample]
	exemplarsPool              zeropool.Pool[[]exemplarWithSeries]
	histogramsPool             zeropool.Pool[[]record.RefHistogramSample]
	floatHistogramsPool        zeropool.Pool[[]record.RefFloatHistogramSample]
	metadataPool               zeropool.Pool[[]record.RefMetadata]
	seriesPool                 zeropool.Pool[[]*memSeries]
	typeMapPool                zeropool.Pool[map[chunks.HeadSeriesRef]sampleType]
	bytesPool                  zeropool.Pool[[]byte]
	memChunkPool               sync.Pool

	// These pools are only used during WAL/WBL replay and are reset at the end.
	// NOTE: Adjust resetWLReplayResources() upon changes to the pools.
	wlReplaySeriesPool          zeropool.Pool[[]record.RefSeries]
	wlReplaySamplesPool         zeropool.Pool[[]record.RefSample]
	wlReplaytStonesPool         zeropool.Pool[[]tombstones.Stone]
	wlReplayExemplarsPool       zeropool.Pool[[]record.RefExemplar]
	wlReplayHistogramsPool      zeropool.Pool[[]record.RefHistogramSample]
	wlReplayFloatHistogramsPool zeropool.Pool[[]record.RefFloatHistogramSample]
	wlReplayMetadataPool        zeropool.Pool[[]record.RefMetadata]
	wlReplayMmapMarkersPool     zeropool.Pool[[]record.RefMmapMarker]

	// All series addressable by their ID or hash.
	series *stripeSeries

	walExpiriesMtx sync.Mutex
	walExpiries    map[chunks.HeadSeriesRef]int64 // Series no longer in the head, and what time they must be kept until.

	// walSeriesMtx serializes selecting and logging series records with their first data record.
	// Lock order: walSeriesMtx, then the WAL's lock. Never take it while holding a series lock.
	walSeriesMtx sync.Mutex

	wblPinnedSeriesRefsMtx sync.Mutex
	// Series references that the WBL uses. WAL replay maps each one onto a
	// series that the head holds under a different reference. The mapping
	// exists only in memory. The records must stay in the WAL until
	// out-of-order compaction writes the WBL into a block.
	wblPinnedSeriesRefs map[chunks.HeadSeriesRef]struct{}

	// TODO(codesome): Extend MemPostings to return only OOOPostings, Set OOOStatus, ... Like an additional map of ooo postings.
	postings *index.MemPostings // Postings lists for terms.
	// seriesCreationMtx serialises series ID assignment with the postings insert.
	seriesCreationMtx sync.Mutex

	// Sorted series refs per shard hash bucket, used by ShardedPostings.
	// Nil when sharding is disabled.
	shardBuckets                 *shardBucketPostings
	shardPostingsBufferLifecycle *shardPostingsBufferLifecycle

	tombstones *tombstones.MemTombstones

	iso *isolation

	oooIso *oooIsolation

	cardinalityMutex      sync.Mutex
	cardinalityCache      *index.PostingsStats // Posting stats cache which will expire after 30sec.
	cardinalityCacheKey   string
	lastPostingsStatsCall time.Duration // Last posting stats call (PostingsCardinalityStats()) time for caching.

	// chunkDiskMapper is used to write and read Head chunks to/from disk.
	chunkDiskMapper *chunks.ChunkDiskMapper

	chunkSnapshotMtx sync.Mutex

	closedMtx sync.Mutex
	closed    bool

	// For running the background goroutine which updates series_state.json.
	seriesStateQuit chan struct{}
	seriesStateWg   sync.WaitGroup

	stats *HeadStats
	reg   prometheus.Registerer

	writeNotified wlog.WriteNotified

	memTruncationInProcess atomic.Bool
	memTruncationCallBack  func() // For testing purposes.
	// TODO: find a better solution than this test hook in production code.
	// testAfterSeriesLookup is invoked after a series lookup in appenders, before the
	// series is locked. Tests use it to race GC against a resolved pointer.
	testAfterSeriesLookup func(*memSeries)
	// TODO: find a better solution than this test hook in production code.
	// testAfterWaitingForReadersToEvictSeries is invoked by truncateSeries after it has waited for
	// the open readers, and before it removes the series. Tests use it to open a reader at the point
	// where a reader would otherwise not be waited for.
	testAfterWaitingForReadersToEvictSeries func()
	// TODO: find a better solution than this test hook in production code.
	// testBeforeDeletingPostings is invoked by gcSeries after it unlinked the series, and before it deletes
	// them from the postings, which is slow. Tests use it to pause the eviction there.
	testBeforeDeletingPostings func()

	// evictingSeries is the set of series that truncateSeries is removing, or nil if it is not running.
	// The readers of queries opened while it is set skip the chunks of those series that are removed
	// before they read them. See headChunkReader.evicting.
	evictingSeries atomic.Pointer[evictedSeries]
}

// pendingTombstones coordinates series eviction with the creation of replacement
// series. Its purpose is to put the evicted series' tombstone before the
// replacement's WAL series record in the WAL.
//
// Without this ordering, WAL replay can treat both references as one series
// and apply the old tombstone to the replacement's samples.
//
// Eviction calls reserve before unlinking series, registers each label hash via
// add under the stripe lock before removing its series from Head, and calls
// releaseAll once the WAL tombstone write finishes. Creation checks for a
// pending tombstone under the same stripe lock used for insertion.
//
// The zero value is ready to use. Only one eviction may run at a time;
// Head.chunkSnapshotMtx ensures this.
type pendingTombstones struct {
	// active is true while the set is not empty, so that creating a series does not lock mtx when no eviction is running.
	active atomic.Bool

	mtx      sync.Mutex
	hashes   map[uint64]struct{}
	released chan struct{} // Closed by releaseAll.
}

// reserve prepares the set for up to n hashes, so that adding them doesn't grow it. Call it before the first add
// of an eviction, with n the number of series that the eviction may remove.
func (p *pendingTombstones) reserve(n int) {
	p.mtx.Lock()
	p.hashes = make(map[uint64]struct{}, n)
	p.released = make(chan struct{})
	p.mtx.Unlock()
}

// add registers a label hash whose eviction tombstone is not in the WAL yet.
// It is a no-op unless reserve has been called for an active WAL-backed eviction.
// The caller must hold the hash's stripe lock and call add before unlinking
// the series from Head.
func (p *pendingTombstones) add(hash uint64) {
	p.mtx.Lock()
	if p.hashes != nil {
		p.hashes[hash] = struct{}{}
		p.active.Store(true)
	}
	p.mtx.Unlock()
}

// pending returns a channel if hash has a pending eviction tombstone.
// Otherwise, it returns nil, including for a nil receiver.
//
// Call pending with the hash's stripe lock held. If it returns nil,
// insert the series before releasing that lock.
//
// If it returns a channel, release the stripe lock and any held
// seriesCreationMtx, then wait for the channel to close.
// Once it closes, repeat the series lookup and pending check.
//
// The channel closes after the WAL write attempt finishes, even if it fails.
func (p *pendingTombstones) pending(hash uint64) <-chan struct{} {
	if p == nil || !p.active.Load() {
		return nil
	}
	p.mtx.Lock()
	defer p.mtx.Unlock()
	if _, ok := p.hashes[hash]; !ok {
		return nil
	}
	return p.released
}

// releaseAll clears the current eviction's pending hashes and wakes all
// creators waiting for it.
//
// Call it after the tombstone WAL write attempt finishes, even if writing
// failed, so creators are not left blocked. The next eviction must not start
// until releaseAll returns.
//
// It is safe to call when no hashes are pending.
func (p *pendingTombstones) releaseAll() {
	p.mtx.Lock()
	released := p.released
	p.hashes, p.released = nil, nil
	p.mtx.Unlock()
	p.active.Store(false)
	if released != nil {
		close(released)
	}
}

type ExemplarStorage interface {
	storage.ExemplarQueryable
	AddExemplar(labels.Labels, exemplar.Exemplar) error
	ValidateExemplar(labels.Labels, exemplar.Exemplar) error
	IterateExemplars(f func(seriesLabels labels.Labels, e exemplar.Exemplar) error) error
}

// HeadOptions are parameters for the Head block.
type HeadOptions struct {
	// Runtime reloadable option. At the top of the struct for 32 bit OS:
	// https://pkg.go.dev/sync/atomic#pkg-note-BUG
	MaxExemplars atomic.Int64

	OutOfOrderTimeWindow atomic.Int64
	OutOfOrderCapMax     atomic.Int64

	// EnableSTStorage determines whether databases (WAL/WBL, tsdb,
	// agent) should set a Start Time value per sample.
	// Represents 'st-storage' feature flag.
	EnableSTStorage atomic.Bool

	// FloatChunkEncoding is the encoding applied to new float chunks.
	// Updated atomically on config reload. Always initialise via DefaultHeadOptions();
	// the zero value (EncNone) is not a valid sentinel.
	// Store and load using uint32(chunkenc.Encoding) / chunkenc.Encoding(Load()).
	FloatChunkEncoding atomic.Uint32

	// EnableHistogramSTEncoding enables the ST-capable chunk encoding for
	// integer and float histograms (EncHistogramST and EncFloatHistogramST).
	// Represents the 'histograms-st-encoding' feature flag.
	EnableHistogramSTEncoding atomic.Bool

	ChunkRange int64
	// ChunkDirRoot is the parent directory of the chunks directory.
	ChunkDirRoot         string
	ChunkPool            chunkenc.Pool
	ChunkWriteBufferSize int
	ChunkWriteQueueSize  int

	SamplesPerChunk int

	// StripeSize sets the number of entries in the hash map, it must be a power of 2.
	// A larger StripeSize will allocate more memory up-front, but will increase performance when handling a large number of series.
	// A smaller StripeSize reduces the memory allocated, but can decrease performance with large number of series.
	StripeSize                     int
	SeriesCallback                 SeriesLifecycleCallback
	EnableExemplarStorage          bool
	EnableMemorySnapshotOnShutdown bool

	IsolationDisabled bool

	// Maximum number of CPUs that can simultaneously processes WAL replay.
	// The default value is GOMAXPROCS.
	// If it is set to a negative value or zero, the default value is used.
	WALReplayConcurrency int

	// EnableSharding enables ShardedPostings() support in the Head.
	EnableSharding bool

	// ShardedPostingsBuckets is the number of shard hash buckets the head
	// indexes series into for ShardedPostings. Positive values must be powers of
	// two; shard counts that are powers of two use the bucket index, with counts
	// larger than the bucket count served from a single bucket plus a hash
	// sub-filter. Other shard counts fall back to per-series filtering. 0 means
	// DefaultShardedPostingsBuckets, and negative values disable the bucket index
	// while keeping sharding enabled through the generic fallback.
	// Only used when EnableSharding is true.
	ShardedPostingsBuckets int

	// ShardedPostingsBufferRecycler optionally reuses dirty-repair buffers. A
	// recycler may be shared across Heads.
	ShardedPostingsBufferRecycler *ShardedPostingsBufferRecycler

	// EnableSTAsZeroSample represents 'created-timestamp-zero-ingestion' feature flag.
	// If true, ST, if non-empty and earlier than sample timestamp, will be stored
	// as a zero sample before the actual sample.
	//
	// The zero sample is best-effort, only debug log on failure is emitted.
	// NOTE(bwplotka): This feature might be deprecated and removed once PROM-60
	// is implemented.
	EnableSTAsZeroSample bool

	// EnableCommitStats makes appenders collect per-series CommitStats for
	// samples dropped at Commit. The duplicate samples metric is updated
	// either way.
	EnableCommitStats bool

	// EnableMetadataWALRecords represents 'metadata-wal-records' feature flag.
	// NOTE(bwplotka): This feature might be deprecated and removed once PROM-60
	// is implemented.
	EnableMetadataWALRecords bool

	// EnableFastStartup enables scraping in parallel with WAL replay but with queries still disabled.
	EnableFastStartup bool
}

const (
	// DefaultOutOfOrderCapMax is the default maximum size of an in-memory out-of-order chunk.
	DefaultOutOfOrderCapMax int64 = 32
	// DefaultSamplesPerChunk provides a default target number of samples per chunk.
	DefaultSamplesPerChunk = 120
)

func DefaultHeadOptions() *HeadOptions {
	ho := &HeadOptions{
		ChunkRange:             DefaultBlockDuration,
		ChunkDirRoot:           "",
		ChunkPool:              chunkenc.NewPool(),
		ChunkWriteBufferSize:   chunks.DefaultWriteBufferSize,
		ChunkWriteQueueSize:    chunks.DefaultWriteQueueSize,
		SamplesPerChunk:        DefaultSamplesPerChunk,
		StripeSize:             DefaultStripeSize,
		SeriesCallback:         &noopSeriesLifecycleCallback{},
		ShardedPostingsBuckets: DefaultShardedPostingsBuckets,
		IsolationDisabled:      defaultIsolationDisabled,
		WALReplayConcurrency:   defaultWALReplayConcurrency,
	}
	ho.OutOfOrderCapMax.Store(DefaultOutOfOrderCapMax)
	ho.FloatChunkEncoding.Store(uint32(chunkenc.EncXOR))
	return ho
}

// UseXOR2FloatEncoding reports whether new float chunks should use XOR2 encoding.
func (o *HeadOptions) UseXOR2FloatEncoding() bool {
	return chunkenc.Encoding(o.FloatChunkEncoding.Load()) == chunkenc.EncXOR2
}

func validateShardedPostingsBuckets(buckets int) error {
	if buckets > 0 && buckets&(buckets-1) != 0 {
		return fmt.Errorf("invalid sharded postings bucket count %d, must be a power of two", buckets)
	}
	return nil
}

// SeriesLifecycleCallback specifies a list of callbacks that will be called during a lifecycle of a series.
// It is always a no-op in Prometheus and mainly meant for external users who import TSDB.
// All the callbacks should be safe to be called concurrently.
// It is up to the user to implement soft or hard consistency by making the callbacks
// atomic or non-atomic. Atomic callbacks can cause degradation performance.
type SeriesLifecycleCallback interface {
	// PreCreation is called before creating a series to indicate if the series can be created.
	// A non nil error means the series should not be created.
	PreCreation(labels.Labels) error
	// PostCreation is called after creating a series to indicate a creation of series.
	PostCreation(labels.Labels)
	// PostDeletion is called after deletion of series.
	PostDeletion(map[chunks.HeadSeriesRef]labels.Labels)
}

// NewHead opens the head block in dir.
func NewHead(r prometheus.Registerer, l *slog.Logger, wal, wbl *wlog.WL, opts *HeadOptions, stats *HeadStats) (*Head, error) {
	var err error
	if l == nil {
		l = promslog.NewNopLogger()
	}

	if opts.OutOfOrderTimeWindow.Load() < 0 {
		opts.OutOfOrderTimeWindow.Store(0)
	}

	// Time window can be set on runtime. So the capMin and capMax should be valid
	// even if ooo is not enabled yet.
	capMax := opts.OutOfOrderCapMax.Load()
	if capMax <= 0 || capMax > 255 {
		return nil, fmt.Errorf("OOOCapMax of %d is invalid. must be > 0 and <= 255", capMax)
	}

	if opts.ChunkRange < 1 {
		return nil, fmt.Errorf("invalid chunk range %d", opts.ChunkRange)
	}
	if opts.SeriesCallback == nil {
		opts.SeriesCallback = &noopSeriesLifecycleCallback{}
	}
	if opts.EnableSharding {
		if opts.ShardedPostingsBuckets == 0 {
			opts.ShardedPostingsBuckets = DefaultShardedPostingsBuckets
		}
		if err := validateShardedPostingsBuckets(opts.ShardedPostingsBuckets); err != nil {
			return nil, err
		}
	}

	if stats == nil {
		stats = NewHeadStats()
	}

	if !opts.EnableExemplarStorage {
		opts.MaxExemplars.Store(0)
	}
	var shardPostingsBufferLifecycle *shardPostingsBufferLifecycle
	if opts.EnableSharding && opts.ShardedPostingsBuckets >= 0 {
		shardPostingsBufferLifecycle = newShardPostingsBufferLifecycle(opts.ShardedPostingsBufferRecycler)
	}

	h := &Head{
		wal:    wal,
		wbl:    wbl,
		logger: l,
		opts:   opts,
		memChunkPool: sync.Pool{
			New: func() any {
				return &memChunk{}
			},
		},
		stats:                        stats,
		reg:                          r,
		seriesStateQuit:              make(chan struct{}),
		shardPostingsBufferLifecycle: shardPostingsBufferLifecycle,
	}
	if err := h.resetInMemoryState(); err != nil {
		return nil, err
	}

	if opts.ChunkPool == nil {
		opts.ChunkPool = chunkenc.NewPool()
	}

	if opts.WALReplayConcurrency <= 0 {
		opts.WALReplayConcurrency = defaultWALReplayConcurrency
	}

	h.chunkDiskMapper, err = chunks.NewChunkDiskMapper(
		r,
		mmappedChunksDir(opts.ChunkDirRoot),
		opts.ChunkPool,
		opts.ChunkWriteBufferSize,
		opts.ChunkWriteQueueSize,
	)
	if err != nil {
		return nil, err
	}
	h.metrics = newHeadMetrics(h, r)

	return h, nil
}

func (h *Head) resetInMemoryState() error {
	var err error
	var em *ExemplarMetrics
	if h.exemplars != nil {
		ce, ok := h.exemplars.(*CircularExemplarStorage)
		if ok {
			em = ce.metrics
		}
	}
	if em == nil {
		em = NewExemplarMetrics(h.reg)
	}
	es, err := NewCircularExemplarStorage(h.opts.MaxExemplars.Load(), em, h.opts.OutOfOrderTimeWindow.Load())
	if err != nil {
		return err
	}

	if h.series != nil {
		// reset the existing series to make sure we call the appropriated hooks
		// and increment the series removed metrics
		fs := h.series.iterForDeletion(func(_ int, _ uint64, s *memSeries, flushedForCallback map[chunks.HeadSeriesRef]labels.Labels) {
			// All series should be flushed
			flushedForCallback[s.ref] = s.lset
		})
		h.metrics.seriesRemoved.Add(float64(fs))
	}

	h.series = newStripeSeries(h.opts.StripeSize, h.opts.SeriesCallback)
	h.iso = newIsolation(h.opts.IsolationDisabled)
	h.oooIso = newOOOIsolation()
	h.numSeries.Store(0)
	h.numNativeHistogramSeries.Store(0)
	h.numNativeHistogramBuckets.Store(0)
	h.exemplarMetrics = em
	h.exemplars = es
	h.postings = index.NewUnorderedMemPostings()
	h.shardBuckets = nil
	if h.opts.EnableSharding && h.opts.ShardedPostingsBuckets >= 0 {
		buckets := h.opts.ShardedPostingsBuckets
		if buckets == 0 {
			buckets = DefaultShardedPostingsBuckets
		}
		h.shardBuckets = newShardBucketPostings(buckets)
		h.shardBuckets.lifecycle = h.shardPostingsBufferLifecycle
		h.shardBuckets.repairStats = &h.shardBucketRepairStats
	}
	h.tombstones = tombstones.NewMemTombstones()
	h.walExpiries = map[chunks.HeadSeriesRef]int64{}
	h.wblPinnedSeriesRefs = map[chunks.HeadSeriesRef]struct{}{}
	h.chunkRange.Store(h.opts.ChunkRange)
	h.minTime.Store(math.MaxInt64)
	h.maxTime.Store(math.MinInt64)
	h.minOOOTime.Store(math.MaxInt64)
	h.maxOOOTime.Store(math.MinInt64)
	h.lastWALTruncationTime.Store(math.MinInt64)
	h.lastMemoryTruncationTime.Store(math.MinInt64)
	return nil
}

func (h *Head) resetWLReplayResources() {
	h.wlReplaySeriesPool = zeropool.Pool[[]record.RefSeries]{}
	h.wlReplaySamplesPool = zeropool.Pool[[]record.RefSample]{}
	h.wlReplaytStonesPool = zeropool.Pool[[]tombstones.Stone]{}
	h.wlReplayExemplarsPool = zeropool.Pool[[]record.RefExemplar]{}
	h.wlReplayHistogramsPool = zeropool.Pool[[]record.RefHistogramSample]{}
	h.wlReplayFloatHistogramsPool = zeropool.Pool[[]record.RefFloatHistogramSample]{}
	h.wlReplayMetadataPool = zeropool.Pool[[]record.RefMetadata]{}
	h.wlReplayMmapMarkersPool = zeropool.Pool[[]record.RefMmapMarker]{}
}

type headMetrics struct {
	activeAppenders            prometheus.Gauge
	appendersCreated           prometheus.Counter
	series                     prometheus.GaugeFunc
	staleSeries                prometheus.GaugeFunc
	nativeHistogramSeries      prometheus.GaugeFunc
	nativeHistogramBuckets     prometheus.GaugeFunc
	seriesCreated              prometheus.Counter
	seriesRemoved              prometheus.Counter
	seriesNotFound             prometheus.Counter
	chunkReadsOfRemovedSeries  prometheus.Counter
	pendingCommitUnderflow     prometheus.Counter
	shardedPostingsSubfiltered prometheus.Counter
	shardedPostingsFallback    prometheus.Counter
	shardedAllPostingsFallback prometheus.Counter
	shardBucketRepairs         prometheus.CounterFunc
	shardBucketAllocations     prometheus.CounterFunc
	shardBucketAllocatedBytes  prometheus.CounterFunc
	chunks                     prometheus.Gauge
	chunksCreated              prometheus.Counter
	chunksRemoved              prometheus.Counter
	gcDuration                 prometheus.Summary
	samplesAppended            *prometheus.CounterVec
	duplicateSamples           *prometheus.CounterVec
	outOfOrderSamplesAppended  *prometheus.CounterVec
	outOfBoundSamples          *prometheus.CounterVec
	outOfOrderSamples          *prometheus.CounterVec
	tooOldSamples              *prometheus.CounterVec
	walTruncateDuration        prometheus.Summary
	walCorruptionsTotal        prometheus.Counter
	dataTotalReplayDuration    prometheus.Gauge
	headTruncateFail           prometheus.Counter
	headTruncateTotal          prometheus.Counter
	checkpointDeleteFail       prometheus.Counter
	checkpointDeleteTotal      prometheus.Counter
	checkpointCreationFail     prometheus.Counter
	checkpointCreationTotal    prometheus.Counter
	mmapChunkCorruptionTotal   prometheus.Counter
	snapshotReplayErrorTotal   prometheus.Counter // Will be either 0 or 1.
	oooHistogram               prometheus.Histogram
	mmapChunksTotal            prometheus.Counter
	walReplayUnknownRefsTotal  *prometheus.CounterVec
	wblReplayUnknownRefsTotal  *prometheus.CounterVec
}

const (
	sampleMetricTypeFloat     = "float"
	sampleMetricTypeHistogram = "histogram"
)

func newHeadMetrics(h *Head, r prometheus.Registerer) *headMetrics {
	m := &headMetrics{
		activeAppenders: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "prometheus_tsdb_head_active_appenders",
			Help: "Number of currently active appender transactions",
		}),
		appendersCreated: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_appenders_created_total",
			Help: "Total number of appender transactions created.",
		}),
		series: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "prometheus_tsdb_head_series",
			Help: "Total number of series in the head block.",
		}, func() float64 {
			return float64(h.NumSeries())
		}),
		staleSeries: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "prometheus_tsdb_head_stale_series",
			Help: "Total number of stale series in the head block.",
		}, func() float64 {
			return float64(h.NumStaleSeries())
		}),
		nativeHistogramSeries: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "prometheus_tsdb_head_native_histogram_series",
			Help: "Number of series whose most recent in-order sample is a native histogram.",
		}, func() float64 {
			return float64(h.NumNativeHistogramSeries())
		}),
		nativeHistogramBuckets: prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "prometheus_tsdb_head_native_histogram_buckets",
			Help: "Number of positive and negative bucket entries in the most recent in-order native histogram sample of each series, including entries carried by staleness markers.",
		}, func() float64 {
			return float64(h.NumNativeHistogramBuckets())
		}),
		seriesCreated: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_series_created_total",
			Help: "Total number of series created in the head",
		}),
		seriesRemoved: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_series_removed_total",
			Help: "Total number of series removed in the head",
		}),
		seriesNotFound: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_series_not_found_total",
			Help: "Total number of requests for series that were not found.",
		}),
		chunkReadsOfRemovedSeries: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_chunk_reads_of_removed_series_total",
			Help: "Total number of chunks that queries tried to read from the head after their series or chunks were evicted. The chunks are skipped because their samples are available from blocks.",
		}),
		pendingCommitUnderflow: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_series_pending_commit_underflow_total",
			Help: "Total number of attempts to release a pending-sample reservation when none was held.",
		}),
		shardedPostingsSubfiltered: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_sharded_postings_subfiltered_total",
			Help: "Total number of ShardedPostings calls for a power-of-two shard count larger than the shard bucket count, served by sub-filtering the single candidate bucket.",
		}),
		shardedPostingsFallback: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_sharded_postings_fallback_total",
			Help: "Total number of ShardedPostings calls served by per-series filtering because the shard count is not a power of two or the shard bucket index is disabled.",
		}),
		shardedAllPostingsFallback: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_sharded_all_postings_fallback_total",
			Help: "Total number of ShardedAllPostings calls served by a full series scan because the shard count is not a power of two or the shard bucket index is disabled.",
		}),
		shardBucketRepairs: prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_shard_bucket_repairs_total",
			Help: "Total number of dirty shard buckets repaired.",
		}, func() float64 {
			return float64(h.shardBucketRepairStats.repairs.Load())
		}),
		shardBucketAllocations: prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_shard_bucket_repair_buffer_allocations_total",
			Help: "Total number of shard bucket repair buffers allocated.",
		}, func() float64 {
			return float64(h.shardBucketRepairStats.allocations.Load())
		}),
		shardBucketAllocatedBytes: prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_shard_bucket_repair_buffer_allocated_bytes_total",
			Help: "Total capacity in bytes of shard bucket repair buffers allocated.",
		}, func() float64 {
			return float64(h.shardBucketRepairStats.allocatedBytes.Load())
		}),
		chunks: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "prometheus_tsdb_head_chunks",
			Help: "Total number of chunks in the head block.",
		}),
		chunksCreated: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_chunks_created_total",
			Help: "Total number of chunks created in the head",
		}),
		chunksRemoved: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_chunks_removed_total",
			Help: "Total number of chunks removed in the head",
		}),
		gcDuration: prometheus.NewSummary(prometheus.SummaryOpts{
			Name: "prometheus_tsdb_head_gc_duration_seconds",
			Help: "Runtime of garbage collection in the head block.",
		}),
		walTruncateDuration: prometheus.NewSummary(prometheus.SummaryOpts{
			Name: "prometheus_tsdb_wal_truncate_duration_seconds",
			Help: "Duration of WAL truncation.",
		}),
		walCorruptionsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_wal_corruptions_total",
			Help: "Total number of WAL corruptions.",
		}),
		dataTotalReplayDuration: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "prometheus_tsdb_data_replay_duration_seconds",
			Help: "Time taken to replay the data on disk.",
		}),
		samplesAppended: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_samples_appended_total",
			Help: "Total number of appended samples.",
		}, []string{"type"}),
		duplicateSamples: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_duplicate_samples_total",
			Help: "Total number of samples rejected at Append or dropped at Commit because the series already had a sample at the same timestamp.",
		}, []string{"type"}),
		outOfOrderSamplesAppended: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_out_of_order_samples_appended_total",
			Help: "Total number of appended out of order samples.",
		}, []string{"type"}),
		outOfBoundSamples: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_out_of_bound_samples_total",
			Help: "Total number of out of bound samples ingestion failed attempts with out of order support disabled.",
		}, []string{"type"}),
		outOfOrderSamples: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_out_of_order_samples_total",
			Help: "Total number of out of order samples ingestion failed attempts due to out of order being disabled.",
		}, []string{"type"}),
		tooOldSamples: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_too_old_samples_total",
			Help: "Total number of out of order samples ingestion failed attempts with out of support enabled, but sample outside of time window.",
		}, []string{"type"}),
		headTruncateFail: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_truncations_failed_total",
			Help: "Total number of head truncations that failed.",
		}),
		headTruncateTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_head_truncations_total",
			Help: "Total number of head truncations attempted.",
		}),
		checkpointDeleteFail: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_checkpoint_deletions_failed_total",
			Help: "Total number of checkpoint deletions that failed.",
		}),
		checkpointDeleteTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_checkpoint_deletions_total",
			Help: "Total number of checkpoint deletions attempted.",
		}),
		checkpointCreationFail: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_checkpoint_creations_failed_total",
			Help: "Total number of checkpoint creations that failed.",
		}),
		checkpointCreationTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_checkpoint_creations_total",
			Help: "Total number of checkpoint creations attempted.",
		}),
		mmapChunkCorruptionTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_mmap_chunk_corruptions_total",
			Help: "Total number of memory-mapped chunk corruptions.",
		}),
		snapshotReplayErrorTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_snapshot_replay_error_total",
			Help: "Total number snapshot replays that failed.",
		}),
		oooHistogram: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "prometheus_tsdb_sample_ooo_delta",
			Help: "Delta in seconds by which a sample is considered out of order (reported regardless of OOO time window and whether sample is accepted or not).",
			Buckets: []float64{
				60 * 10,      // 10 min
				60 * 30,      // 30 min
				60 * 60,      // 60 min
				60 * 60 * 2,  // 2h
				60 * 60 * 3,  // 3h
				60 * 60 * 6,  // 6h
				60 * 60 * 12, // 12h
			},
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 1 * time.Hour,
		}),
		mmapChunksTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "prometheus_tsdb_mmap_chunks_total",
			Help: "Total number of chunks that were memory-mapped.",
		}),
		walReplayUnknownRefsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_wal_replay_unknown_refs_total",
			Help: "Total number of unknown series references encountered during WAL replay.",
		}, []string{"type"}),
		wblReplayUnknownRefsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "prometheus_tsdb_wbl_replay_unknown_refs_total",
			Help: "Total number of unknown series references encountered during WBL replay.",
		}, []string{"type"}),
	}

	if r != nil {
		r.MustRegister(
			m.activeAppenders,
			m.appendersCreated,
			m.series,
			m.staleSeries,
			m.nativeHistogramSeries,
			m.nativeHistogramBuckets,
			m.chunks,
			m.chunksCreated,
			m.chunksRemoved,
			m.seriesCreated,
			m.seriesRemoved,
			m.seriesNotFound,
			m.chunkReadsOfRemovedSeries,
			m.pendingCommitUnderflow,
			m.shardedPostingsSubfiltered,
			m.shardedPostingsFallback,
			m.shardedAllPostingsFallback,
			m.shardBucketRepairs,
			m.shardBucketAllocations,
			m.shardBucketAllocatedBytes,
			m.gcDuration,
			m.walTruncateDuration,
			m.walCorruptionsTotal,
			m.dataTotalReplayDuration,
			m.samplesAppended,
			m.duplicateSamples,
			m.outOfOrderSamplesAppended,
			m.outOfBoundSamples,
			m.outOfOrderSamples,
			m.tooOldSamples,
			m.headTruncateFail,
			m.headTruncateTotal,
			m.checkpointDeleteFail,
			m.checkpointDeleteTotal,
			m.checkpointCreationFail,
			m.checkpointCreationTotal,
			m.oooHistogram,
			m.mmapChunksTotal,
			m.mmapChunkCorruptionTotal,
			m.snapshotReplayErrorTotal,
			// Metrics bound to functions and not needed in tests
			// can be created and registered on the spot.
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "prometheus_tsdb_head_max_time",
				Help: "Maximum timestamp of the head block. The unit is decided by the library consumer.",
			}, func() float64 {
				return float64(h.MaxTime())
			}),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "prometheus_tsdb_head_min_time",
				Help: "Minimum time bound of the head block. The unit is decided by the library consumer.",
			}, func() float64 {
				return float64(h.MinTime())
			}),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "prometheus_tsdb_isolation_low_watermark",
				Help: "The lowest TSDB append ID that is still referenced.",
			}, func() float64 {
				return float64(h.iso.lowWatermark())
			}),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "prometheus_tsdb_isolation_high_watermark",
				Help: "The highest TSDB append ID that has been given out.",
			}, func() float64 {
				return float64(h.iso.lastAppendID())
			}),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "prometheus_tsdb_head_chunks_storage_size_bytes",
				Help: "Size of the chunks_head directory.",
			}, func() float64 {
				val, err := h.chunkDiskMapper.Size()
				if err != nil {
					h.logger.Error("Failed to calculate size of \"chunks_head\" dir",
						"err", err.Error())
				}
				return float64(val)
			}),
			m.walReplayUnknownRefsTotal,
			m.wblReplayUnknownRefsTotal,
		)
	}
	return m
}

func mmappedChunksDir(dir string) string { return filepath.Join(dir, "chunks_head") }

// HeadStats are the statistics for the head component of the DB.
type HeadStats struct {
	WALReplayStatus *WALReplayStatus
}

// NewHeadStats returns a new HeadStats object.
func NewHeadStats() *HeadStats {
	return &HeadStats{
		WALReplayStatus: &WALReplayStatus{},
	}
}

// WALReplayStatus contains status information about the WAL replay.
type WALReplayStatus struct {
	sync.RWMutex
	Min     int
	Max     int
	Current int
}

// GetWALReplayStatus returns the WAL replay status information.
func (s *WALReplayStatus) GetWALReplayStatus() WALReplayStatus {
	s.RLock()
	defer s.RUnlock()

	return WALReplayStatus{
		Min:     s.Min,
		Max:     s.Max,
		Current: s.Current,
	}
}

const cardinalityCacheExpirationTime = time.Duration(30) * time.Second

// Init loads data from the write ahead log and prepares the head for writes.
// It should be called before using an appender so that it
// limits the ingested samples to the head min valid time.
func (h *Head) Init(minValidTime int64) error {
	h.minValidTime.Store(minValidTime)
	defer h.resetWLReplayResources()
	defer func() {
		h.postings.EnsureOrder(h.opts.WALReplayConcurrency)
	}()
	defer h.gc() // After loading the wal remove the obsolete data from the head.
	defer func() {
		// Loading of m-mapped chunks and snapshot can make the mint of the Head
		// to go below minValidTime.
		if h.MinTime() < h.minValidTime.Load() {
			h.minTime.Store(h.minValidTime.Load())
		}
	}()

	h.logger.Info("Replaying on-disk memory mappable chunks if any")
	start := time.Now()

	snapIdx, snapOffset := -1, 0
	refSeries := make(map[chunks.HeadSeriesRef]*memSeries)

	snapshotLoaded := false
	var chunkSnapshotLoadDuration time.Duration
	if h.opts.EnableMemorySnapshotOnShutdown {
		h.logger.Info("Chunk snapshot is enabled, replaying from the snapshot")
		// If there are any WAL files, there should be at least one WAL file with an index that is current or newer
		// than the snapshot index. If the WAL index is behind the snapshot index somehow, the snapshot is assumed
		// to be outdated.
		loadSnapshot := true
		if h.wal != nil {
			_, endAt, err := wlog.Segments(h.wal.Dir())
			if err != nil {
				return fmt.Errorf("finding WAL segments: %w", err)
			}

			_, idx, _, err := LastChunkSnapshot(h.opts.ChunkDirRoot)
			if err != nil && !errors.Is(err, record.ErrNotFound) {
				h.logger.Error("Could not find last snapshot", "err", err)
			}

			if err == nil && endAt < idx {
				loadSnapshot = false
				h.logger.Warn("Last WAL file is behind snapshot, removing snapshots")
				if err := DeleteChunkSnapshots(h.opts.ChunkDirRoot, math.MaxInt, math.MaxInt); err != nil {
					h.logger.Error("Error while deleting snapshot directories", "err", err)
				}
			}
		}
		if loadSnapshot {
			var err error
			snapIdx, snapOffset, refSeries, err = h.loadChunkSnapshot()
			if err == nil {
				snapshotLoaded = true
				chunkSnapshotLoadDuration = time.Since(start)
				h.logger.Info("Chunk snapshot loading time", "duration", chunkSnapshotLoadDuration.String())
			} else {
				snapIdx, snapOffset = -1, 0
				refSeries = make(map[chunks.HeadSeriesRef]*memSeries)

				h.metrics.snapshotReplayErrorTotal.Inc()
				h.logger.Error("Failed to load chunk snapshot", "err", err)
				// We clear the partially loaded data to replay fresh from the WAL.
				if err := h.resetInMemoryState(); err != nil {
					return err
				}
			}
		}
	}

	mmapChunkReplayStart := time.Now()
	var (
		mmappedChunks    map[chunks.HeadSeriesRef][]*mmappedChunk
		oooMmappedChunks map[chunks.HeadSeriesRef][]*mmappedChunk
		lastMmapRef      chunks.ChunkDiskMapperRef
		err              error

		mmapChunkReplayDuration time.Duration
	)
	if snapshotLoaded || h.wal != nil {
		// If snapshot was not loaded and if there is no WAL, then m-map chunks will be discarded
		// anyway. So we only load m-map chunks when it won't be discarded.
		mmappedChunks, oooMmappedChunks, lastMmapRef, err = h.loadMmappedChunks(refSeries)
		if err != nil {
			// TODO(codesome): clear out all m-map chunks here for refSeries.
			h.logger.Error("Loading on-disk chunks failed", "err", err)
			if _, ok := errors.AsType[*chunks.ChunkCorruptionErr](err); ok {
				h.metrics.mmapChunkCorruptionTotal.Inc()
			}

			// Discard snapshot data since we need to replay the WAL for the missed m-map chunks data.
			snapIdx, snapOffset = -1, 0

			// If this fails, data will be recovered from WAL.
			// Hence we won't lose any data (given WAL is not corrupt).
			mmappedChunks, oooMmappedChunks, lastMmapRef, err = h.removeCorruptedMmappedChunks(err)
			if err != nil {
				return err
			}
		}
		mmapChunkReplayDuration = time.Since(mmapChunkReplayStart)
		h.logger.Info("On-disk memory mappable chunks replay completed", "duration", mmapChunkReplayDuration.String())
	}

	if h.wal == nil {
		h.logger.Info("WAL not found")
		return nil
	}

	h.logger.Info("Replaying WAL, this may take a while")

	checkpointReplayStart := time.Now()
	// Backfill the checkpoint first if it exists.
	dir, startFrom, err := wlog.LastCheckpoint(h.wal.Dir())
	if err != nil && !errors.Is(err, record.ErrNotFound) {
		return fmt.Errorf("find last checkpoint: %w", err)
	}

	// Find the last segment.
	_, endAt, e := wlog.Segments(h.wal.Dir())
	if e != nil {
		return fmt.Errorf("finding WAL segments: %w", e)
	}

	if h.opts.EnableFastStartup {
		state, err := h.readSeriesStateFile()
		if err != nil && !os.IsNotExist(err) {
			h.logger.Warn("Failed to read series state file, skipping the fast startup", "err", err)
		}
		if err == nil {
			if state.CleanShutdown {
				h.lastSeriesID.Store(state.LastSeriesID)
				h.logger.Info("Fast startup: clean shutdown detected, restored last series ID", "last_series_id", state.LastSeriesID)
			} else {
				h.logger.Info("Fast startup: unclean shutdown detected, performing WAL scan", "from_segment", state.LastWALSegment, "to_segment", endAt)
				id, scanErr := h.findLastSeriesID(state, endAt)
				if scanErr != nil {
					h.logger.Error("Fast startup: WAL scan failed, skipping fast startup", "err", scanErr)
				} else {
					h.lastSeriesID.Store(id)
					h.logger.Info("Fast startup: WAL scan completed", "last_series_id", id)
				}
			}
		}
	}

	h.startWALReplayStatus(startFrom, endAt)

	syms := labels.NewSymbolTable() // One table for the whole WAL.
	multiRef := map[chunks.HeadSeriesRef]chunks.HeadSeriesRef{}
	if err == nil && startFrom >= snapIdx {
		sr, err := wlog.NewSegmentsReader(dir)
		if err != nil {
			return fmt.Errorf("open checkpoint: %w", err)
		}
		defer func() {
			if err := sr.Close(); err != nil {
				h.logger.Warn("Error while closing the wal segments reader", "err", err)
			}
		}()

		// A corrupted checkpoint is a hard error for now and requires user
		// intervention. There's likely little data that can be recovered anyway.
		if err := h.loadWAL(wlog.NewReader(sr), syms, multiRef, mmappedChunks, oooMmappedChunks, lastMmapRef); err != nil {
			return fmt.Errorf("backfill checkpoint: %w", err)
		}
		h.updateWALReplayStatusRead(startFrom)
		startFrom++
		h.logger.Info("WAL checkpoint loaded")
	}
	checkpointReplayDuration := time.Since(checkpointReplayStart)

	walReplayStart := time.Now()

	if snapIdx > startFrom {
		startFrom = snapIdx
	}
	// Backfill segments from the most recent checkpoint onwards.
	for i := startFrom; i <= endAt; i++ {
		walSegmentStart := time.Now()
		s, err := wlog.OpenReadSegment(wlog.SegmentName(h.wal.Dir(), i))
		if err != nil {
			return fmt.Errorf("open WAL segment: %d: %w", i, err)
		}

		offset := 0
		if i == snapIdx {
			offset = snapOffset
		}
		sr, err := wlog.NewSegmentBufReaderWithOffset(offset, s)
		if errors.Is(err, io.EOF) {
			// File does not exist.
			continue
		}
		if err != nil {
			return fmt.Errorf("segment reader (offset=%d): %w", offset, err)
		}
		err = h.loadWAL(wlog.NewReader(sr), syms, multiRef, mmappedChunks, oooMmappedChunks, lastMmapRef)
		if err := sr.Close(); err != nil {
			h.logger.Warn("Error while closing the wal segments reader", "err", err)
		}
		if err != nil {
			return err
		}
		h.logger.Info("WAL segment loaded", "segment", i, "maxSegment", endAt, "duration", time.Since(walSegmentStart).String())
		h.updateWALReplayStatusRead(i)
	}
	walReplayDuration := time.Since(walReplayStart)

	wblReplayStart := time.Now()
	if h.wbl != nil {
		// Replay WBL.
		startFrom, endAt, e = wlog.Segments(h.wbl.Dir())
		if e != nil {
			return &errLoadWbl{fmt.Errorf("finding WBL segments: %w", e)}
		}
		h.startWALReplayStatus(startFrom, endAt)

		for i := startFrom; i <= endAt; i++ {
			s, err := wlog.OpenReadSegment(wlog.SegmentName(h.wbl.Dir(), i))
			if err != nil {
				return &errLoadWbl{fmt.Errorf("open WBL segment: %d: %w", i, err)}
			}

			sr := wlog.NewSegmentBufReader(s)
			err = h.loadWBL(wlog.NewReader(sr), syms, multiRef, lastMmapRef)
			if err := sr.Close(); err != nil {
				h.logger.Warn("Error while closing the wbl segments reader", "err", err)
			}
			if err != nil {
				return &errLoadWbl{err}
			}
			h.logger.Info("WBL segment loaded", "segment", i, "maxSegment", endAt)
			h.updateWALReplayStatusRead(i)
		}
	}

	wblReplayDuration := time.Since(wblReplayStart)

	totalReplayDuration := time.Since(start)
	h.metrics.dataTotalReplayDuration.Set(totalReplayDuration.Seconds())
	h.logger.Info(
		"WAL replay completed",
		"checkpoint_replay_duration", checkpointReplayDuration.String(),
		"wal_replay_duration", walReplayDuration.String(),
		"wbl_replay_duration", wblReplayDuration.String(),
		"chunk_snapshot_load_duration", chunkSnapshotLoadDuration.String(),
		"mmap_chunk_replay_duration", mmapChunkReplayDuration.String(),
		"total_replay_duration", totalReplayDuration.String(),
	)

	// TODO(RushabhMehta2005): Remove this 'if' block and always run the series state ticker when the feature is fully implemented.
	if h.opts.EnableFastStartup {
		// Start the background goroutine that writes to series_state.json.
		h.seriesStateWg.Add(1)
		go h.runSeriesStateTicker()
	}

	return nil
}

func (h *Head) loadMmappedChunks(refSeries map[chunks.HeadSeriesRef]*memSeries) (map[chunks.HeadSeriesRef][]*mmappedChunk, map[chunks.HeadSeriesRef][]*mmappedChunk, chunks.ChunkDiskMapperRef, error) {
	mmappedChunks := map[chunks.HeadSeriesRef][]*mmappedChunk{}
	oooMmappedChunks := map[chunks.HeadSeriesRef][]*mmappedChunk{}
	var lastRef, secondLastRef chunks.ChunkDiskMapperRef
	if err := h.chunkDiskMapper.IterateAllChunks(func(seriesRef chunks.HeadSeriesRef, chunkRef chunks.ChunkDiskMapperRef, mint, maxt int64, numSamples uint16, encoding chunkenc.Encoding, isOOO bool) error {
		secondLastRef = lastRef
		lastRef = chunkRef
		if !isOOO && maxt < h.minValidTime.Load() {
			return nil
		}

		// We ignore any chunk that doesn't have a valid encoding
		if !chunkenc.IsValidEncoding(encoding) {
			return nil
		}

		ms, ok := refSeries[seriesRef]

		if isOOO {
			if !ok {
				oooMmappedChunks[seriesRef] = append(oooMmappedChunks[seriesRef], &mmappedChunk{
					ref:        chunkRef,
					minTime:    mint,
					maxTime:    maxt,
					numSamples: numSamples,
					encoding:   encoding,
				})
				return nil
			}

			h.metrics.chunks.Inc()
			h.metrics.chunksCreated.Inc()

			if ms.ooo == nil {
				ms.ooo = &memSeriesOOOFields{}
			}

			ms.ooo.oooMmappedChunks = append(ms.ooo.oooMmappedChunks, &mmappedChunk{
				ref:        chunkRef,
				minTime:    mint,
				maxTime:    maxt,
				numSamples: numSamples,
				encoding:   encoding,
			})

			h.updateMinOOOMaxOOOTime(mint, maxt)
			return nil
		}

		if !ok {
			slice := mmappedChunks[seriesRef]
			if len(slice) > 0 && slice[len(slice)-1].maxTime >= mint {
				h.metrics.mmapChunkCorruptionTotal.Inc()
				return fmt.Errorf("out of sequence m-mapped chunk for series ref %d, last chunk: [%d, %d], new: [%d, %d]",
					seriesRef, slice[len(slice)-1].minTime, slice[len(slice)-1].maxTime, mint, maxt)
			}
			slice = append(slice, &mmappedChunk{
				ref:        chunkRef,
				minTime:    mint,
				maxTime:    maxt,
				numSamples: numSamples,
				encoding:   encoding,
			})
			mmappedChunks[seriesRef] = slice
			return nil
		}

		if len(ms.mmappedChunks) > 0 && ms.mmappedChunks[len(ms.mmappedChunks)-1].maxTime >= mint {
			h.metrics.mmapChunkCorruptionTotal.Inc()
			return fmt.Errorf("out of sequence m-mapped chunk for series ref %d, last chunk: [%d, %d], new: [%d, %d]",
				seriesRef, ms.mmappedChunks[len(ms.mmappedChunks)-1].minTime, ms.mmappedChunks[len(ms.mmappedChunks)-1].maxTime,
				mint, maxt)
		}

		h.metrics.chunks.Inc()
		h.metrics.chunksCreated.Inc()
		ms.mmappedChunks = append(ms.mmappedChunks, &mmappedChunk{
			ref:        chunkRef,
			minTime:    mint,
			maxTime:    maxt,
			numSamples: numSamples,
			encoding:   encoding,
		})
		h.updateMinMaxTime(mint, maxt)
		if ms.headChunks != nil && maxt >= ms.headChunks.minTime {
			// The most recent head chunk was completed and m-mapped after the snapshot
			// was taken, so its samples are now covered by the mmapped chunk we just
			// loaded. Drop the in-memory head chunk chain.
			ms.nextAt = 0
			if ms.headChunkCount.Load() >= 2 {
				h.series.decMmapReady(ms.ref)
			}
			ms.setHeadChunks(nil, 0)
			ms.app = nil
		}
		return nil
	}); err != nil {
		// secondLastRef because the lastRef caused an error.
		return nil, nil, secondLastRef, fmt.Errorf("iterate on-disk chunks: %w", err)
	}
	return mmappedChunks, oooMmappedChunks, lastRef, nil
}

// removeCorruptedMmappedChunks attempts to delete the corrupted mmapped chunks and if it fails, it clears all the previously
// loaded mmapped chunks.
func (h *Head) removeCorruptedMmappedChunks(err error) (map[chunks.HeadSeriesRef][]*mmappedChunk, map[chunks.HeadSeriesRef][]*mmappedChunk, chunks.ChunkDiskMapperRef, error) {
	h.logger.Info("Deleting mmapped chunk files")
	// We never want to preserve the in-memory series from snapshots if we are repairing m-map chunks.
	if err := h.resetInMemoryState(); err != nil {
		return map[chunks.HeadSeriesRef][]*mmappedChunk{}, map[chunks.HeadSeriesRef][]*mmappedChunk{}, 0, err
	}

	h.logger.Info("Deleting mmapped chunk files")

	if err := h.chunkDiskMapper.DeleteCorrupted(err); err != nil {
		h.logger.Info("Deletion of corrupted mmap chunk files failed, discarding chunk files completely", "err", err)
		if err := h.chunkDiskMapper.Truncate(math.MaxUint32); err != nil {
			h.logger.Error("Deletion of all mmap chunk files failed", "err", err)
		}
		return map[chunks.HeadSeriesRef][]*mmappedChunk{}, map[chunks.HeadSeriesRef][]*mmappedChunk{}, 0, nil
	}

	h.logger.Info("Deletion of mmap chunk files successful, reattempting m-mapping the on-disk chunks")
	mmappedChunks, oooMmappedChunks, lastRef, err := h.loadMmappedChunks(make(map[chunks.HeadSeriesRef]*memSeries))
	if err != nil {
		h.logger.Error("Loading on-disk chunks failed, discarding chunk files completely", "err", err)
		if err := h.chunkDiskMapper.Truncate(math.MaxUint32); err != nil {
			h.logger.Error("Deletion of all mmap chunk files failed after failed loading", "err", err)
		}
		mmappedChunks = map[chunks.HeadSeriesRef][]*mmappedChunk{}
	}

	return mmappedChunks, oooMmappedChunks, lastRef, nil
}

func (h *Head) ApplyConfig(cfg *config.Config, wbl *wlog.WL) {
	oooTimeWindow := int64(0)
	if cfg.StorageConfig.TSDBConfig != nil {
		oooTimeWindow = cfg.StorageConfig.TSDBConfig.OutOfOrderTimeWindow
	}
	if oooTimeWindow < 0 {
		oooTimeWindow = 0
	}

	h.SetOutOfOrderTimeWindow(oooTimeWindow, wbl)

	if !h.opts.EnableExemplarStorage {
		return
	}

	h.exemplars.(*CircularExemplarStorage).SetOutOfOrderTimeWindow(oooTimeWindow)

	// Head uses opts.MaxExemplars in combination with opts.EnableExemplarStorage
	// to decide if it should pass exemplars along to its exemplar storage, so we
	// need to update opts.MaxExemplars here.
	prevSize := h.opts.MaxExemplars.Load()
	h.opts.MaxExemplars.Store(cfg.StorageConfig.ExemplarsConfig.MaxExemplars)
	newSize := h.opts.MaxExemplars.Load()

	if prevSize == newSize {
		return
	}

	migrated := h.exemplars.(*CircularExemplarStorage).Resize(newSize)
	h.logger.Info("Exemplar storage resized", "from", prevSize, "to", newSize, "migrated", migrated)
}

// SetOutOfOrderTimeWindow updates the out of order related parameters.
// If the Head already has a WBL set, then the wbl will be ignored.
func (h *Head) SetOutOfOrderTimeWindow(oooTimeWindow int64, wbl *wlog.WL) {
	if oooTimeWindow > 0 && h.wbl == nil {
		h.wbl = wbl
	}

	h.opts.OutOfOrderTimeWindow.Store(oooTimeWindow)
}

// PostingsCardinalityStats returns highest cardinality stats by label and value names.
func (h *Head) PostingsCardinalityStats(statsByLabelName string, limit int) *index.PostingsStats {
	cacheKey := statsByLabelName + ";" + strconv.Itoa(limit)

	h.cardinalityMutex.Lock()
	defer h.cardinalityMutex.Unlock()
	if h.cardinalityCacheKey != cacheKey {
		h.cardinalityCache = nil
	} else {
		currentTime := time.Duration(time.Now().Unix()) * time.Second
		seconds := currentTime - h.lastPostingsStatsCall
		if seconds > cardinalityCacheExpirationTime {
			h.cardinalityCache = nil
		}
	}
	if h.cardinalityCache != nil {
		return h.cardinalityCache
	}
	h.cardinalityCacheKey = cacheKey
	h.cardinalityCache = h.postings.Stats(statsByLabelName, limit, labels.SizeOfLabels)
	h.lastPostingsStatsCall = time.Duration(time.Now().Unix()) * time.Second

	return h.cardinalityCache
}

// Expands the Head time bounds to include the provided in-order range.
// Concurrent updates retry with compare-and-swap so the bounds only move outward.
func (h *Head) updateMinMaxTime(mint, maxt int64) {
	for {
		lt := h.MinTime()
		if mint >= lt {
			break
		}
		if h.minTime.CompareAndSwap(lt, mint) {
			break
		}
	}
	for {
		ht := h.MaxTime()
		if maxt <= ht {
			break
		}
		if h.maxTime.CompareAndSwap(ht, maxt) {
			break
		}
	}
}

func (h *Head) updateMinOOOMaxOOOTime(mint, maxt int64) {
	for {
		lt := h.MinOOOTime()
		if mint >= lt {
			break
		}
		if h.minOOOTime.CompareAndSwap(lt, mint) {
			break
		}
	}
	for {
		ht := h.MaxOOOTime()
		if maxt <= ht {
			break
		}
		if h.maxOOOTime.CompareAndSwap(ht, maxt) {
			break
		}
	}
}

// SetMinValidTime sets the minimum timestamp the head can ingest.
func (h *Head) SetMinValidTime(minValidTime int64) {
	h.minValidTime.Store(minValidTime)
}

// Truncate removes old data before mint from the head and WAL.
func (h *Head) Truncate(mint int64) (err error) {
	initialized := h.initialized()
	if err := h.truncateMemory(mint); err != nil {
		return err
	}
	if !initialized {
		return nil
	}
	return h.truncateWAL(mint)
}

// OverlapsClosedInterval returns true if the head overlaps [mint, maxt].
func (h *Head) OverlapsClosedInterval(mint, maxt int64) bool {
	return h.MinTime() <= maxt && mint <= h.MaxTime()
}

// truncateMemory removes old data before mint from the head.
func (h *Head) truncateMemory(mint int64) (err error) {
	h.chunkSnapshotMtx.Lock()
	defer h.chunkSnapshotMtx.Unlock()

	defer func() {
		if err != nil {
			h.metrics.headTruncateFail.Inc()
		}
	}()

	initialized := h.initialized()

	if h.MinTime() >= mint && initialized {
		return nil
	}

	// The order of these two Store() should not be changed,
	// i.e. truncation time is set before in-process boolean.
	h.lastMemoryTruncationTime.Store(mint)
	h.memTruncationInProcess.Store(true)
	defer h.memTruncationInProcess.Store(false)

	if h.memTruncationCallBack != nil {
		h.memTruncationCallBack()
	}

	// We wait for pending queries to end that overlap with this truncation.
	if initialized {
		h.WaitForPendingReadersInTimeRange(h.MinTime(), mint)
	}

	h.minTime.Store(mint)
	h.minValidTime.Store(mint)

	// Ensure that max time is at least as high as min time.
	for h.MaxTime() < mint {
		h.maxTime.CompareAndSwap(h.MaxTime(), mint)
	}

	// This was an initial call to Truncate after loading blocks on startup.
	// We haven't read back the WAL yet, so do not attempt to truncate it.
	if !initialized {
		return nil
	}

	h.metrics.headTruncateTotal.Inc()
	return h.truncateSeriesAndChunkDiskMapper("truncateMemory")
}

// isSeriesWithoutOOO reports whether s has no pending out-of-order data.
func isSeriesWithoutOOO(s *memSeries) bool {
	return s.ooo == nil
}

// isStaleSeries reports whether s's most recent in-order sample is a stale-NaN marker.
func isStaleSeries(s *memSeries) bool {
	// Determine staleness from the series' current sample type. lastValue is not
	// cleared when a histogram is appended, so it must only be consulted when the
	// most recent sample is a float.
	switch {
	case s.lastHistogramValue != nil:
		return value.IsStaleNaN(s.lastHistogramValue.Sum)
	case s.lastFloatHistogramValue != nil:
		return value.IsStaleNaN(s.lastFloatHistogramValue.Sum)
	default:
		return value.IsStaleNaN(s.lastValue)
	}
}

// truncateStaleSeries removes the provided series as long as they're still stale and carry no
// out-of-order data -- both checked live, not from a stale snapshot. hasMutatedSinceSnapshot
// protects a series that changed after it was selected, including a fresh stale marker that
// isStaleSeries alone wouldn't flag.
func (h *Head) truncateStaleSeries(seriesRefs []storage.SeriesRef, maxt int64, fingerprints map[storage.SeriesRef]seriesFingerprint) error {
	_, err := h.truncateSeries(seriesRefs, maxt, func(s *memSeries) bool {
		return isSeriesWithoutOOO(s) && isStaleSeries(s) && !hasMutatedSinceSnapshot(s, fingerprints)
	})
	return err
}

// truncateSelectedSeries removes the series identified by the provided refs from the head. OOO
// data must first be flushed by CompactOOOHead before a series can be evicted; isSeriesWithoutOOO
// checks that live, not from a stale snapshot. hasMutatedSinceSnapshot protects a series that
// changed after its ref was collected.
func (h *Head) truncateSelectedSeries(seriesRefs []storage.SeriesRef, maxt int64, fingerprints map[storage.SeriesRef]seriesFingerprint) error {
	_, err := h.truncateSeries(seriesRefs, maxt, func(s *memSeries) bool {
		return isSeriesWithoutOOO(s) && !hasMutatedSinceSnapshot(s, fingerprints)
	})
	return err
}

// hasAppendIDAbove reports whether s contains any in-memory sample with an appendID greater
// than watermark. When isolation is disabled (s.txs == nil), it always returns false: in that
// mode there is no per-sample append-ID tracking to consult.
// Must be called with s.Lock held.
func hasAppendIDAbove(s *memSeries, watermark uint64) bool {
	if s.txs == nil {
		return false
	}
	it := s.txs.iterator()
	for i := uint32(0); i < s.txs.txIDCount; i++ {
		if it.At() > watermark {
			return true
		}
		it.Next()
	}
	return false
}

// seriesFingerprint is an isolation-independent snapshot of a series' in-order head chunk
// shape. Comparing two snapshots detects an in-order append in between, whether still in
// flight or already committed.
//
// currentChunkID identifies which chunk is the active (most recently created) one, not how
// many head chunks currently exist: a plain head-chunk count can return to a prior value after
// a chunk cut is followed by mmap moving the older chunk out of headChunks, even though the
// series was mutated in between. currentChunkID can't collide the same way, because mmap only
// moves a chunk from headChunks into mmappedChunks -- it never creates, destroys, or reorders
// one -- so the identity of "the newest chunk this series has" is unaffected by it. Only a
// genuinely new chunk (pushHeadChunk) advances currentChunkID.
//
// lastChunkSamples still catches the complementary case: a sample landing in that same active
// chunk without cutting a new one, which currentChunkID alone can't see.
//
// No field tracks OOO transitions: isSeriesWithoutOOO is re-evaluated live at eviction-check
// time, so a series that turns OOO after being selected is already caught there, for free.
// Likewise, no field tracks staleness: isStaleSeries is re-evaluated live too.
//
// watermarkViolatedAtSnapshot records whether, at snapshot time, this series already held a
// sample from a transaction that hadn't closed yet -- meaning that sample wasn't guaranteed to
// be in the block about to be written. Chunk shape alone can't see this, since the chunk looks
// the same either way. It has to be captured now, not re-checked later: an unrelated commit
// touching this series afterward can erase that exact evidence during its own routine cleanup,
// even though the sample it proved missing is still missing.
type seriesFingerprint struct {
	currentChunkID              chunks.HeadChunkID
	lastChunkSamples            int
	watermarkViolatedAtSnapshot bool
}

// currentChunkID returns the HeadChunkID of s's active (most recently created) chunk -- the
// last one, whether it's still in headChunks or has already been mmapped -- or the zero value
// if s has no chunks at all. Must be called with s.Lock held.
func currentChunkID(s *memSeries) chunks.HeadChunkID {
	total := len(s.mmappedChunks) + int(s.headChunkCount.Load())
	if total == 0 {
		return 0
	}
	return s.headChunkID(total - 1)
}

// snapshotFingerprint captures s's current fingerprint against appendIDWatermark. Must be
// called with s.Lock held.
func snapshotFingerprint(s *memSeries, appendIDWatermark uint64) seriesFingerprint {
	fp := seriesFingerprint{
		currentChunkID:              currentChunkID(s),
		watermarkViolatedAtSnapshot: hasAppendIDAbove(s, appendIDWatermark),
	}
	if s.headChunks != nil {
		fp.lastChunkSamples = s.headChunks.chunk.NumSamples()
	}
	return fp
}

// fingerprintChanged reports whether s's current fingerprint no longer matches fp. Must be
// called with s.Lock held.
func fingerprintChanged(s *memSeries, fp seriesFingerprint) bool {
	if currentChunkID(s) != fp.currentChunkID {
		return true
	}
	var lastChunkSamples int
	if s.headChunks != nil {
		lastChunkSamples = s.headChunks.chunk.NumSamples()
	}
	return lastChunkSamples != fp.lastChunkSamples
}

// hasMutatedSinceSnapshot reports whether s has been appended to since fingerprints were
// captured.
//
// fp.watermarkViolatedAtSnapshot is checked first: it's a durable fact recorded the moment the
// snapshot was taken, immune to s.txs being pruned by an unrelated commit's append-ID cleanup
// afterward -- see seriesFingerprint. It only catches a transaction that was already open at
// snapshot time, though, so any append arriving after the snapshot still needs a live check:
// fingerprintChanged. That's also what any such append would show up as -- a real append always
// changes the chunk in the same step it would add to s.txs, so there's nothing hasAppendIDAbove
// could still catch here that fingerprintChanged wouldn't, and unlike s.txs, chunk shape isn't
// something a later, unrelated commit can prune away.
//
// A missing fingerprint entry is treated as mutated -- retain rather than risk evicting --
// though every ref CompactSelectedSeries or CompactStaleHead passes through should have one.
// Must be called with s.Lock held.
func hasMutatedSinceSnapshot(s *memSeries, fingerprints map[storage.SeriesRef]seriesFingerprint) bool {
	fp, ok := fingerprints[storage.SeriesRef(s.ref)]
	if !ok {
		return true
	}
	if fp.watermarkViolatedAtSnapshot {
		return true
	}
	return fingerprintChanged(s, fp)
}

// snapshotFingerprints captures a seriesFingerprint per ref against appendIDWatermark, before
// the caller (CompactSelectedSeries or CompactStaleHead) writes any blocks. Each snapshot is
// taken under the series lock, but concurrent commits can run between snapshots. Cleanup cannot
// remove an open transaction's append ID; transactions that close before their series is
// snapshotted are visible to the subsequent block readers. See seriesFingerprint.
// Refs that no longer resolve to a live series are omitted.
func (h *Head) snapshotFingerprints(seriesRefs []storage.SeriesRef, appendIDWatermark uint64) map[storage.SeriesRef]seriesFingerprint {
	fingerprints := make(map[storage.SeriesRef]seriesFingerprint, len(seriesRefs))
	for _, ref := range seriesRefs {
		s := h.series.getByID(chunks.HeadSeriesRef(ref))
		if s == nil {
			continue
		}
		s.Lock()
		fingerprints[ref] = snapshotFingerprint(s, appendIDWatermark)
		s.Unlock()
	}
	return fingerprints
}

// truncateSeries removes the provided series from the head, taking the chunk-snapshot lock,
// waiting for in-flight readers in the affected time range to finish, and recording WAL
// tombstones so the deleted series are ignored on replay. shouldEvict is the per-series
// predicate that decides whether each ref is evicted; series that received fresh samples since
// the caller collected the ref list are skipped before the predicate is consulted.
// maxt is inclusive: it matches the highest sample timestamp that the caller has just persisted
// to a block, so a head whose MinTime equals maxt still has data eligible for eviction.
// seriesRefs must be sorted in ascending order.
// It returns the number of series that were actually evicted.
//
// The caller must have written the samples of the series to a block, and added the block to the DB, before
// calling it. The readers of queries that find a series removed skip its chunks, because they read the block.
// See headChunkReader.evicting.
func (h *Head) truncateSeries(seriesRefs []storage.SeriesRef, maxt int64, shouldEvict func(*memSeries) bool) (int, error) {
	h.chunkSnapshotMtx.Lock()
	defer h.chunkSnapshotMtx.Unlock()

	if h.MinTime() > maxt {
		return 0, nil
	}

	// Publish the series before waiting for the readers, so that the readers that are opened after the wait,
	// and are not waited for, know that the series may be removed while they read them.
	h.evictingSeries.Store(&evictedSeries{refs: seriesRefs})
	defer h.evictingSeries.Store(nil)

	// Also wait for the readers opened at maxt. Such a reader could otherwise skip a series removed by this eviction
	// and miss its newest samples, which are available only in the block written by this eviction.
	waitMaxt := min(maxt, math.MaxInt64-1) + 1
	h.WaitForPendingReadersInTimeRange(h.MinTime(), waitMaxt)

	if h.testAfterWaitingForReadersToEvictSeries != nil {
		h.testAfterWaitingForReadersToEvictSeries()
		h.testAfterWaitingForReadersToEvictSeries = nil
	}

	deleted, err := h.gcSeries(seriesRefs, maxt, shouldEvict)
	if err != nil {
		return 0, err
	}
	return len(deleted), nil
}

// WaitForPendingReadersInTimeRange waits for queries overlapping with given range to finish querying.
// The query timeout limits the max wait time of this function implicitly.
// The mint is inclusive and maxt is the truncation time hence exclusive.
func (h *Head) WaitForPendingReadersInTimeRange(mint, maxt int64) {
	maxt-- // Making it inclusive before checking overlaps.
	overlaps := func() bool {
		o := false
		h.iso.TraverseOpenReads(func(s *isolationState) bool {
			if s.mint <= maxt && mint <= s.maxt {
				// Overlaps with the truncation range.
				o = true
				return false
			}
			return true
		})
		return o
	}
	for overlaps() {
		time.Sleep(500 * time.Millisecond)
	}
}

// WaitForPendingReadersForOOOChunksAtOrBefore is like WaitForPendingReadersInTimeRange, except it waits for
// queries touching OOO chunks less than or equal to chunk to finish querying.
func (h *Head) WaitForPendingReadersForOOOChunksAtOrBefore(chunk chunks.ChunkDiskMapperRef) {
	for h.oooIso.HasOpenReadsAtOrBefore(chunk) {
		time.Sleep(500 * time.Millisecond)
	}
}

// WaitForAppendersOverlapping waits for appends overlapping maxt to finish.
func (h *Head) WaitForAppendersOverlapping(maxt int64) {
	for maxt >= h.iso.lowestAppendTime() {
		time.Sleep(500 * time.Millisecond)
	}
}

// IsQuerierCollidingWithTruncation returns if the current querier needs to be closed and if a new querier
// has to be created. Whenever shouldClose is true, newMint is the lowest time the querier may
// safely read from the in-order head (the truncation point): in-order data below it has been moved to a
// block. This methods helps preventing races with the truncation of in-memory data.
//
// NOTE: The querier should already be taken before calling this.
func (h *Head) IsQuerierCollidingWithTruncation(querierMint, querierMaxt int64) (shouldClose, getNew bool, newMint int64) {
	if !h.memTruncationInProcess.Load() {
		return false, false, 0
	}
	// Head truncation is in process. It also means that the block that was
	// created for this truncation range is also available.
	// Check if we took a querier that overlaps with this truncation.
	memTruncTime := h.lastMemoryTruncationTime.Load()
	if querierMaxt < memTruncTime {
		// Head compaction has happened and this time range is being truncated.
		// This query doesn't overlap with the Head any longer.
		// We should close this querier to avoid races and the data would be
		// available with the blocks below.
		// Cases:
		// 1.     |------truncation------|
		//   |---query---|
		// 2.     |------truncation------|
		//              |---query---|
		return true, false, memTruncTime
	}
	if querierMint < memTruncTime {
		// The truncation time is not same as head mint that we saw above but the
		// query still overlaps with the Head.
		// The truncation started after we got the querier. So it is not safe
		// to use this querier and/or might block truncation. We should get
		// a new querier for the new Head range while remaining will be available
		// in the blocks below.
		// Case:
		//      |------truncation------|
		//                        |----query----|
		// Turns into
		//      |------truncation------|
		//                             |---qu---|
		return true, true, memTruncTime
	}

	// Other case is this, which is a no-op
	//      |------truncation------|
	//                              |---query---|
	return false, false, 0
}

func (h *Head) getWALExpiry(id chunks.HeadSeriesRef) (int64, bool) {
	h.walExpiriesMtx.Lock()
	defer h.walExpiriesMtx.Unlock()

	keepUntil, ok := h.walExpiries[id]
	return keepUntil, ok
}

// updateWALExpiry updates the WAL expiry for a series, keeping the higher of the current value and keepUntil.
func (h *Head) updateWALExpiry(id chunks.HeadSeriesRef, keepUntil int64) {
	h.walExpiriesMtx.Lock()
	defer h.walExpiriesMtx.Unlock()

	h.walExpiries[id] = max(keepUntil, h.walExpiries[id])
}

// pinWBLSeriesRefs marks series references that the WBL uses. WAL replay maps
// each one onto a series that the head holds under a different reference. These
// series records must stay in the WAL until out-of-order compaction writes the
// WBL into a block. Nothing writes the mapping to disk.
func (h *Head) pinWBLSeriesRefs(refs map[chunks.HeadSeriesRef]struct{}) {
	h.wblPinnedSeriesRefsMtx.Lock()
	defer h.wblPinnedSeriesRefsMtx.Unlock()

	for ref := range refs {
		h.wblPinnedSeriesRefs[ref] = struct{}{}
	}
}

// isWBLPinnedSeriesRef reports whether the WBL uses id through a mapping that
// WAL replay made.
func (h *Head) isWBLPinnedSeriesRef(id chunks.HeadSeriesRef) bool {
	h.wblPinnedSeriesRefsMtx.Lock()
	defer h.wblPinnedSeriesRefsMtx.Unlock()

	_, ok := h.wblPinnedSeriesRefs[id]
	return ok
}

// releaseWBLPinnedSeriesRefs forgets every pinned reference. Call it only after
// truncation removes the WBL segments that use them.
func (h *Head) releaseWBLPinnedSeriesRefs() {
	h.wblPinnedSeriesRefsMtx.Lock()
	defer h.wblPinnedSeriesRefsMtx.Unlock()

	h.wblPinnedSeriesRefs = map[chunks.HeadSeriesRef]struct{}{}
}

// keepSeriesInWALCheckpointFn returns a function that is used to determine whether a series record should be kept in the checkpoint.
// mint is the time before which data in the WAL is being truncated.
func (h *Head) keepSeriesInWALCheckpointFn(mint int64) func(id chunks.HeadSeriesRef) bool {
	return func(id chunks.HeadSeriesRef) bool {
		// Keep the record if the series exists in the head.
		if h.series.getByID(id) != nil {
			return true
		}

		// Keep the record if the WBL uses this reference. The record resolves
		// the reference, so the out-of-order samples are lost if the WAL drops
		// it. The mint parameter cannot express this lifetime. An out-of-order
		// sample has a timestamp below the in-order data that the checkpoint
		// truncates.
		if h.isWBLPinnedSeriesRef(id) {
			return true
		}

		// Keep the record if the series has an expiry set.
		keepUntil, ok := h.getWALExpiry(id)
		return ok && keepUntil >= mint
	}
}

// truncateWAL removes old data before mint from the WAL.
func (h *Head) truncateWAL(mint int64) error {
	h.chunkSnapshotMtx.Lock()
	defer h.chunkSnapshotMtx.Unlock()

	if h.wal == nil || mint <= h.lastWALTruncationTime.Load() {
		return nil
	}
	start := time.Now()
	h.lastWALTruncationTime.Store(mint)

	first, last, err := wlog.Segments(h.wal.Dir())
	if err != nil {
		return fmt.Errorf("get segment range: %w", err)
	}
	// Start a new segment, so low ingestion volume TSDB don't have more WAL than
	// needed.
	if _, err := h.wal.NextSegment(); err != nil {
		return fmt.Errorf("next segment: %w", err)
	}
	last-- // Never consider last segment for checkpoint.
	if last < 0 {
		return nil // no segments yet.
	}
	// The lower two thirds of segments should contain mostly obsolete samples.
	// If we have less than two segments, it's not worth checkpointing yet.
	// With the default 2h blocks, this will keeping up to around 3h worth
	// of WAL segments.
	last = first + (last-first)*2/3
	if last <= first {
		return nil
	}

	h.metrics.checkpointCreationTotal.Inc()
	if _, err = wlog.Checkpoint(h.logger, h.wal, first, last, h.keepSeriesInWALCheckpointFn(mint), mint, h.opts.EnableSTStorage.Load()); err != nil {
		h.metrics.checkpointCreationFail.Inc()
		if _, ok := errors.AsType[*wlog.WLCorruptionErr](err); ok {
			h.metrics.walCorruptionsTotal.Inc()
		}
		return fmt.Errorf("create checkpoint: %w", err)
	}
	if err := h.wal.Truncate(last + 1); err != nil {
		// If truncating fails, we'll just try again at the next checkpoint.
		// Leftover segments will just be ignored in the future if there's a checkpoint
		// that supersedes them.
		h.logger.Error("truncating segments failed", "err", err)
	}

	// The checkpoint is written and data before mint is truncated, so stop tracking expired series.
	h.walExpiriesMtx.Lock()
	for ref, keepUntil := range h.walExpiries {
		if keepUntil < mint {
			delete(h.walExpiries, ref)
		}
	}
	h.walExpiriesMtx.Unlock()

	h.metrics.checkpointDeleteTotal.Inc()
	if err := wlog.DeleteCheckpoints(h.wal.Dir(), last); err != nil {
		// Leftover old checkpoints do not cause problems down the line beyond
		// occupying disk space.
		// They will just be ignored since a higher checkpoint exists.
		h.logger.Error("delete old checkpoints", "err", err)
		h.metrics.checkpointDeleteFail.Inc()
	}
	h.metrics.walTruncateDuration.Observe(time.Since(start).Seconds())

	h.logger.Info("WAL checkpoint complete",
		"first", first, "last", last, "duration", time.Since(start).String())

	return nil
}

// truncateOOO
//   - waits for any pending reads that potentially touch chunks less than or equal to newMinOOOMmapRef
//   - truncates the OOO WBL files whose index is strictly less than lastWBLFile.
//   - garbage collects all the m-map chunks from the memory that are less than or equal to newMinOOOMmapRef
//     and then deletes the series that do not have any data anymore.
//
// The caller is responsible for ensuring that no further queriers will be created that reference chunks less
// than or equal to newMinOOOMmapRef before calling truncateOOO.
func (h *Head) truncateOOO(lastWBLFile int, newMinOOOMmapRef chunks.ChunkDiskMapperRef) error {
	curMinOOOMmapRef := chunks.ChunkDiskMapperRef(h.minOOOMmapRef.Load())
	if newMinOOOMmapRef.GreaterThan(curMinOOOMmapRef) {
		h.WaitForPendingReadersForOOOChunksAtOrBefore(newMinOOOMmapRef)
		h.minOOOMmapRef.Store(uint64(newMinOOOMmapRef))

		if err := h.truncateSeriesAndChunkDiskMapper("truncateOOO"); err != nil {
			return err
		}
	}

	if h.wbl == nil {
		return nil
	}

	if err := h.wbl.Truncate(lastWBLFile); err != nil {
		return err
	}

	// The truncated segments held every WBL record from before the last replay.
	// No reference that the replay made is still necessary.
	h.releaseWBLPinnedSeriesRefs()
	return nil
}

// truncateSeriesAndChunkDiskMapper is a helper function for truncateMemory and truncateOOO.
// It runs GC on the Head and truncates the ChunkDiskMapper accordingly.
func (h *Head) truncateSeriesAndChunkDiskMapper(caller string) error {
	h.logger.Info("Head GC started", "caller", caller)
	start := time.Now()
	headMaxt := h.MaxTime()
	actualMint, minOOOTime, minMmapFile := h.gc()
	h.logger.Info("Head GC completed", "caller", caller, "duration", time.Since(start).String())
	h.metrics.gcDuration.Observe(time.Since(start).Seconds())

	if actualMint > h.minTime.Load() {
		// The actual mint of the head is higher than the one asked to truncate.
		appendableMinValidTime := h.appendableMinValidTime()
		if actualMint < appendableMinValidTime {
			h.minTime.Store(actualMint)
			h.minValidTime.Store(actualMint)
		} else {
			// The actual min time is in the appendable window.
			// So we set the mint to the appendableMinValidTime.
			h.minTime.Store(appendableMinValidTime)
			h.minValidTime.Store(appendableMinValidTime)
		}
	}
	if headMaxt-h.opts.OutOfOrderTimeWindow.Load() < minOOOTime {
		// The allowed OOO window is lower than the min OOO time seen during GC.
		// So it is possible that some OOO sample was inserted that was less that minOOOTime.
		// So we play safe and set it to the min that was possible.
		minOOOTime = headMaxt - h.opts.OutOfOrderTimeWindow.Load()
	}
	h.minOOOTime.Store(minOOOTime)

	// Truncate the chunk m-mapper.
	if err := h.chunkDiskMapper.Truncate(uint32(minMmapFile)); err != nil {
		return fmt.Errorf("truncate chunks.HeadReadWriter by file number: %w", err)
	}
	return nil
}

type Stats struct {
	NumSeries         uint64
	MinTime, MaxTime  int64
	IndexPostingStats *index.PostingsStats
}

// Stats returns important current HEAD statistics. Note that it is expensive to
// calculate these.
func (h *Head) Stats(statsByLabelName string, limit int) *Stats {
	return &Stats{
		NumSeries:         h.NumSeries(),
		MaxTime:           h.MaxTime(),
		MinTime:           h.MinTime(),
		IndexPostingStats: h.PostingsCardinalityStats(statsByLabelName, limit),
	}
}

// evictedSeries is the set of series that truncateSeries is removing from the head.
type evictedSeries struct {
	// refs are the refs of the series, sorted in ascending order.
	refs []storage.SeriesRef
}

// contains returns whether the series is one that is being removed. It is safe to call on a nil *evictedSeries.
func (e *evictedSeries) contains(ref chunks.HeadSeriesRef) bool {
	if e == nil {
		return false
	}
	_, ok := slices.BinarySearch(e.refs, storage.SeriesRef(ref))
	return ok
}

// RangeHead allows querying Head via an IndexReader, ChunkReader and tombstones.Reader
// but only within a restricted range.  Used for queries and compactions.
// Its readers, and queriers over it, are not safe for concurrent use from
// multiple goroutines.
type RangeHead struct {
	head       *Head
	mint, maxt int64

	isolationOff bool

	// skipEvictedSeries makes the chunk reader skip the chunks of the series that CompactSelectedSeries or
	// CompactStaleHead remove from the head after the reader selected them. It must be set only for the readers
	// used by queries. See headChunkReader.evicting.
	skipEvictedSeries bool
}

// NewRangeHead returns a *RangeHead.
// There are no restrictions on mint/maxt.
func NewRangeHead(head *Head, mint, maxt int64) *RangeHead {
	return &RangeHead{
		head: head,
		mint: mint,
		maxt: maxt,
	}
}

// NewRangeHeadWithIsolationDisabled returns a *RangeHead that does not create an isolationState.
func NewRangeHeadWithIsolationDisabled(head *Head, mint, maxt int64) *RangeHead {
	rh := NewRangeHead(head, mint, maxt)
	rh.isolationOff = true
	return rh
}

func (h *RangeHead) Index() (IndexReader, error) {
	return h.head.indexRange(h.mint, h.maxt), nil
}

func (h *RangeHead) Chunks() (ChunkReader, error) {
	var isoState *isolationState
	if !h.isolationOff {
		isoState = h.head.iso.State(h.mint, h.maxt)
	}
	cr, err := h.head.chunksRange(h.mint, h.maxt, isoState)
	if err != nil {
		return nil, err
	}
	// Load the series being evicted after the isolation state was created, so that a reader that is not waited
	// for by truncateSeries sees them.
	if h.skipEvictedSeries {
		cr.evicting = h.head.evictingSeries.Load()
	}
	return cr, nil
}

func (h *RangeHead) Tombstones() (tombstones.Reader, error) {
	return h.head.tombstones, nil
}

func (h *RangeHead) MinTime() int64 {
	return h.mint
}

// MaxTime returns the max time of actual data fetch-able from the head.
// This controls the chunks time range which is closed [b.MinTime, b.MaxTime].
func (h *RangeHead) MaxTime() int64 {
	return h.maxt
}

// BlockMaxTime returns the max time of the potential block created from this head.
// It's different to MaxTime as we need to add +1 millisecond to block maxt because block
// intervals are half-open: [b.MinTime, b.MaxTime). Block intervals are always +1 than the total samples it includes.
func (h *RangeHead) BlockMaxTime() int64 {
	return h.MaxTime() + 1
}

func (h *RangeHead) NumSeries() uint64 {
	return h.head.NumSeries()
}

var rangeHeadULID = ulid.MustParse("0000000000XXXXXXXRANGEHEAD")

func (h *RangeHead) Meta() BlockMeta {
	return BlockMeta{
		MinTime: h.MinTime(),
		MaxTime: h.MaxTime(),
		ULID:    rangeHeadULID,
		Stats: BlockStats{
			NumSeries: h.NumSeries(),
		},
	}
}

// String returns an human readable representation of the range head. It's important to
// keep this function in order to avoid the struct dump when the head is stringified in
// errors or logs.
func (h *RangeHead) String() string {
	return fmt.Sprintf("range head (mint: %d, maxt: %d)", h.MinTime(), h.MaxTime())
}

// SelectedSeriesHead allows querying a Head restricted to an explicit list of series
// references via an IndexReader, ChunkReader and tombstones.Reader.
// Used only for compactions.
type SelectedSeriesHead struct {
	RangeHead
	selectedSeriesRefs seriesRefs
}

// NewSelectedSeriesHead returns a *SelectedSeriesHead.
func NewSelectedSeriesHead(head *Head, mint, maxt int64, selectedSeriesRefs seriesRefs) *SelectedSeriesHead {
	return &SelectedSeriesHead{
		RangeHead: RangeHead{
			head: head,
			mint: mint,
			maxt: maxt,
		},
		selectedSeriesRefs: selectedSeriesRefs,
	}
}

func (h *SelectedSeriesHead) Index() (_ IndexReader, err error) {
	return h.head.selectedSeriesIndex(h.mint, h.maxt, h.selectedSeriesRefs)
}

func (h *SelectedSeriesHead) NumSeries() uint64 {
	return uint64(len(h.selectedSeriesRefs.sortedByRef))
}

var selectedSeriesHeadULID = ulid.MustParse("0000000000XXSELECTEDSERIES")

func (h *SelectedSeriesHead) Meta() BlockMeta {
	return BlockMeta{
		MinTime: h.MinTime(),
		MaxTime: h.MaxTime(),
		ULID:    selectedSeriesHeadULID,
		Stats: BlockStats{
			NumSeries: h.NumSeries(),
		},
	}
}

// String returns a human readable representation of the selected-series head. It's important to
// keep this function in order to avoid the struct dump when the head is stringified in
// errors or logs.
func (h *SelectedSeriesHead) String() string {
	return fmt.Sprintf("selected-series head (mint: %d, maxt: %d)", h.MinTime(), h.MaxTime())
}

// Delete all samples in the range of [mint, maxt] for series that satisfy the given
// label matchers.
func (h *Head) Delete(ctx context.Context, mint, maxt int64, ms ...*labels.Matcher) error {
	// Do not delete anything beyond the currently valid range.
	mint, maxt = clampInterval(mint, maxt, h.MinTime(), h.MaxTime())

	ir := h.indexRange(mint, maxt)

	p, err := PostingsForMatchers(ctx, ir, ms...)
	if err != nil {
		return fmt.Errorf("select series: %w", err)
	}

	var stones []tombstones.Stone
	for p.Next() {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("select series: %w", err)
		}

		series := h.series.getByID(chunks.HeadSeriesRef(p.At()))
		if series == nil {
			h.logger.Debug("Series not found in Head.Delete")
			continue
		}

		series.Lock()
		t0, t1 := series.minTime(), series.maxTime()
		series.Unlock()
		if t0 == math.MinInt64 || t1 == math.MinInt64 {
			continue
		}
		// Delete only until the current values and not beyond.
		t0, t1 = clampInterval(mint, maxt, t0, t1)
		stones = append(stones, tombstones.Stone{Ref: p.At(), Intervals: tombstones.Intervals{{Mint: t0, Maxt: t1}}})
	}
	if p.Err() != nil {
		return p.Err()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("select series: %w", err)
	}

	if h.wal != nil {
		enc := record.Encoder{EnableSTStorage: h.opts.EnableSTStorage.Load()}
		if err := h.wal.Log(enc.Tombstones(stones, nil)); err != nil {
			return err
		}
	}
	for _, s := range stones {
		h.tombstones.AddInterval(s.Ref, s.Intervals[0])
	}

	return nil
}

// gc removes data before the minimum timestamp from the head.
// It returns
// * The actual min times of the chunks present in the Head.
// * The min OOO time seen during the GC.
// * Min mmap file number seen in the series (in-order and out-of-order) after gc'ing the series.
func (h *Head) gc() (actualInOrderMint, minOOOTime int64, minMmapFile int) {
	// Only data strictly lower than this timestamp must be deleted.
	mint := h.MinTime()
	// Only ooo m-map chunks strictly lower than or equal to this ref
	// must be deleted.
	minOOOMmapRef := chunks.ChunkDiskMapperRef(h.minOOOMmapRef.Load())

	// Drop old chunks and remember series IDs and hashes if they can be
	// deleted entirely.
	deleted, deletedShardHashes, affected, chunksRemoved, staleSeriesDeleted, histogramSeriesDeleted, histogramBucketsDeleted, actualInOrderMint, minOOOTime, minMmapFile := h.series.gc(mint, minOOOMmapRef, h.shardBuckets != nil)
	seriesRemoved := len(deleted)

	h.metrics.seriesRemoved.Add(float64(seriesRemoved))
	h.metrics.chunksRemoved.Add(float64(chunksRemoved))
	h.metrics.chunks.Sub(float64(chunksRemoved))
	h.numSeries.Sub(uint64(seriesRemoved))
	h.numStaleSeries.Sub(uint64(staleSeriesDeleted))
	h.numNativeHistogramSeries.Sub(uint64(histogramSeriesDeleted))
	h.numNativeHistogramBuckets.Sub(uint64(histogramBucketsDeleted))

	// Remove deleted series IDs from the postings indexes.
	h.deletePostingsForSeries(deleted, deletedShardHashes, affected)

	// Remove tombstones referring to the deleted series.
	h.tombstones.DeleteTombstones(deleted)
	h.tombstones.TruncateBefore(mint)

	if h.wal != nil {
		h.walExpiriesMtx.Lock()
		// Samples for deleted series are likely still in the WAL, so flag that the deleted series records should be kept during
		// WAL checkpointing while the WAL contains data through actualInOrderMint.
		// If we didn't keep these series records then on start up when we replay the WAL, or any other code that reads the WAL,
		// wouldn't be able to use those samples since we would have no labels for that ref ID.
		for ref := range deleted {
			h.walExpiries[chunks.HeadSeriesRef(ref)] = actualInOrderMint
		}
		h.walExpiriesMtx.Unlock()
	}

	return actualInOrderMint, minOOOTime, minMmapFile
}

// deletePostingsForSeries removes deleted series from both head postings indexes.
func (h *Head) deletePostingsForSeries(deleted map[storage.SeriesRef]struct{}, deletedShardHashes map[storage.SeriesRef]uint64, affected map[labels.Label]struct{}) {
	h.postings.Delete(deleted, affected)
	h.shardBuckets.remove(deletedShardHashes)
}

// addPostingsForSeries adds a series to both head postings indexes.
func (h *Head) addPostingsForSeries(id chunks.HeadSeriesRef, shardHash uint64, lset labels.Labels) {
	// The series must be in its shard bucket before it becomes visible in the
	// postings index: ShardedPostings relies on every postings-visible ref being
	// present in its bucket. add is a no-op when the bucket index is disabled.
	h.shardBuckets.add(id, shardHash)
	h.postings.Add(storage.SeriesRef(id), lset)
}

// Tombstones returns a new reader over the head's tombstones.
func (h *Head) Tombstones() (tombstones.Reader, error) {
	return h.tombstones, nil
}

// NumSeries returns the number of series tracked in the head.
func (h *Head) NumSeries() uint64 {
	return h.numSeries.Load()
}

// NumStaleSeries returns the number of stale series in the head.
func (h *Head) NumStaleSeries() uint64 {
	return h.numStaleSeries.Load()
}

// updateStaleSeriesMetricOnAppend updates the stale-series gauge after an
// in-order append, given whether the series was stale before the append and
// whether the just-appended sample is a staleness marker.
func (h *Head) updateStaleSeriesMetricOnAppend(wasStale, isStale bool) {
	switch {
	case !wasStale && isStale:
		h.numStaleSeries.Inc()
	case wasStale && !isStale:
		h.numStaleSeries.Dec()
	}
}

// NumNativeHistogramSeries returns the number of series in the head whose most
// recent in-order sample is a native histogram.
func (h *Head) NumNativeHistogramSeries() uint64 {
	return h.numNativeHistogramSeries.Load()
}

// NumNativeHistogramBuckets returns the total positive and negative bucket
// entries in each series' most recent in-order native histogram, including
// entries carried by staleness markers.
func (h *Head) NumNativeHistogramBuckets() uint64 {
	return h.numNativeHistogramBuckets.Load()
}

// addNativeHistogramBuckets adjusts the native histogram bucket gauge by delta,
// which may be negative.
func (h *Head) addNativeHistogramBuckets(delta int) {
	if delta > 0 {
		h.numNativeHistogramBuckets.Add(uint64(delta))
		return
	}
	h.numNativeHistogramBuckets.Sub(uint64(-delta))
}

// updateNativeHistogramMetricsOnAppend updates the native histogram series and
// bucket gauges after an in-order sample was appended to a series. wasHistogram
// and oldBuckets must be captured before the append overwrote the series' last
// values. isHistogram reports whether the just-appended sample is a native
// histogram and newBuckets is its bucket count (both zero for a float sample).
func (h *Head) updateNativeHistogramMetricsOnAppend(wasHistogram, isHistogram bool, oldBuckets, newBuckets int) {
	switch {
	case !wasHistogram && isHistogram:
		h.numNativeHistogramSeries.Inc()
	case wasHistogram && !isHistogram:
		h.numNativeHistogramSeries.Dec()
	}
	if newBuckets != oldBuckets {
		h.addNativeHistogramBuckets(newBuckets - oldBuckets)
	}
}

var headULID = ulid.MustParse("0000000000XXXXXXXXXXXXHEAD")

// Meta returns meta information about the head.
// The head is dynamic so will return dynamic results.
func (h *Head) Meta() BlockMeta {
	return BlockMeta{
		MinTime: h.MinTime(),
		MaxTime: h.MaxTime(),
		ULID:    headULID,
		Stats: BlockStats{
			NumSeries: h.NumSeries(),
		},
	}
}

// MinTime returns the lowest time bound on visible data in the head. If this
// value is math.MaxInt64, we consider the head to be uninitialized.
func (h *Head) MinTime() int64 {
	return h.minTime.Load()
}

// MaxTime returns the highest timestamp seen in data of the head.
func (h *Head) MaxTime() int64 {
	return h.maxTime.Load()
}

// MinOOOTime returns the lowest time bound on visible data in the out of order
// head.
func (h *Head) MinOOOTime() int64 {
	return h.minOOOTime.Load()
}

// MaxOOOTime returns the highest timestamp on visible data in the out of order
// head.
func (h *Head) MaxOOOTime() int64 {
	return h.maxOOOTime.Load()
}

// initialized returns true if the head has a MinTime set, false otherwise.
func (h *Head) initialized() bool {
	return h.MinTime() != math.MaxInt64
}

// compactable returns whether the head has a compactable range.
// The head has a compactable range when the head time range is 1.5 times the chunk range.
// The 0.5 acts as a buffer of the appendable window.
func (h *Head) compactable() bool {
	if !h.initialized() {
		return false
	}

	return h.MaxTime()-h.MinTime() > h.chunkRange.Load()/2*3
}

// Close flushes the WAL and closes the head.
// It also takes a snapshot of in-memory chunks if enabled.
func (h *Head) Close() error {
	h.closedMtx.Lock()
	defer h.closedMtx.Unlock()
	h.closed = true

	// Stop the background series_state.json writer.
	if h.opts.EnableFastStartup && h.seriesStateQuit != nil {
		close(h.seriesStateQuit)
		h.seriesStateWg.Wait()
		h.seriesStateQuit = nil
		// Flush the final clean state.
		h.writeSeriesState(true)
	}

	// mmap all but last chunk in case we're performing snapshot since that only
	// takes samples from most recent head chunk.
	h.mmapHeadChunks()

	errs := h.chunkDiskMapper.Close()
	if h.wal != nil {
		errs = errors.Join(errs, h.wal.Close())
	}
	if h.wbl != nil {
		errs = errors.Join(errs, h.wbl.Close())
	}
	if errs == nil && h.opts.EnableMemorySnapshotOnShutdown {
		errs = errors.Join(errs, h.performChunkSnapshot())
	}
	return errs
}

// String returns an human readable representation of the TSDB head. It's important to
// keep this function in order to avoid the struct dump when the head is stringified in
// errors or logs.
func (*Head) String() string {
	return "head"
}

func (h *Head) getOrCreate(hash uint64, lset labels.Labels, pendingCommit bool) (*memSeries, bool, error) {
	s := h.series.getByHash(hash, lset)
	if s != nil {
		return s, false, nil
	}

	return h.getOrCreateWithOptionalID(0, hash, lset, pendingCommit)
}

// If id is zero, one will be allocated.
func (h *Head) getOrCreateWithOptionalID(id chunks.HeadSeriesRef, hash uint64, lset labels.Labels, pendingCommit bool) (*memSeries, bool, error) {
	if preCreationErr := h.series.seriesLifecycleCallback.PreCreation(lset); preCreationErr != nil {
		return nil, false, preCreationErr
	}

	shardHash := uint64(0)
	if h.opts.EnableSharding {
		shardHash = labels.StableHash(lset)
	}
	optimisticallyCreatedSeries := newMemSeries(lset, id, shardHash, h.opts.IsolationDisabled, pendingCommit)
	// Restored series and series created without a WAL need no new WAL series record.
	if !pendingCommit || h.wal == nil {
		optimisticallyCreatedSeries.walState.Store(seriesWALLogged)
	}

	assignID := id == 0
	for {
		if assignID {
			// Assigning the ID and adding to the postings under one lock keeps new IDs
			// in order in the postings, so MemPostings.Add does not have to repair the
			// order of lists that already hold every concurrently assigned higher ID.
			h.seriesCreationMtx.Lock()
			// Note this id is wasted in the case where a concurrent operation creates the same series first.
			id = chunks.HeadSeriesRef(h.lastSeriesID.Inc())
			optimisticallyCreatedSeries.ref = id
		}

		s, created, pending := h.series.setUnlessAlreadySet(hash, lset, optimisticallyCreatedSeries)
		if pending != nil {
			// A series with these labels was evicted, and its tombstone is not in the WAL yet. The WAL series record
			// of this replacement series must follow the tombstone in the WAL, which is written when the series is
			// committed. Waiting without the series creation lock does not block the creation of other series.
			if assignID {
				h.seriesCreationMtx.Unlock()
			}
			<-pending
			continue
		}
		if !created {
			if assignID {
				h.seriesCreationMtx.Unlock()
			}
			return s, false, nil
		}

		h.metrics.seriesCreated.Inc()
		h.numSeries.Inc()

		h.addPostingsForSeries(id, shardHash, lset)
		if assignID {
			h.seriesCreationMtx.Unlock()
		}

		// Adding the series in the postings marks the creation of series
		// as any further calls to this and the read methods would return that series.
		h.series.postCreation(lset)

		return s, true, nil
	}
}

// onChunkCreated bumps the head chunk metrics for any newly created chunk, in-order or OOO.
// If prevHeadChunkCount < 2 and series.headChunkCount == 2, the corresponding
// stripe's count of mmap ready series is incremented.
func (h *Head) onChunkCreated(series *memSeries, prevHeadChunkCount uint32) {
	h.metrics.chunks.Inc()
	h.metrics.chunksCreated.Inc()
	if prevHeadChunkCount < 2 && series.headChunkCount.Load() == 2 {
		h.series.incMmapReady(series.ref)
	}
}

// mmapHeadChunks iterates all memSeries stored on Head ready for m-mapping and calls
// mmapChunks() on each of them.
//
// There are two types of chunks that store samples for each memSeries:
// A) Head chunk - stored on Go heap, when new samples are appended they go there.
// B) M-mapped chunks - memory mapped chunks, kernel manages the memory for us on-demand, these chunks
// are read-only.
//
// M-mapping is serialised via the per-series lock and done away from the sample append path,
// since holding the lock during an append could delay the next scrape or cause query timeouts.
func (h *Head) mmapHeadChunks() {
	var count int
	// candidates is reused across stripes: mmapHeadChunks only ever runs on
	// one goroutine at a time, so it's safe to grow it once and keep reusing
	// the backing array instead of allocating a new slice per stripe.
	var candidates []*memSeries
	for i := range h.series.size {
		count += h.mmapHeadChunksInStripe(i, &candidates)
	}
	h.metrics.mmapChunksTotal.Add(float64(count))
}

// mmapHeadChunksInStripe m-maps chunks for the series in a single stripe that
// need it.
func (h *Head) mmapHeadChunksInStripe(i int, candidates *[]*memSeries) (count int) {
	ready := int(h.series.mmapReady[i].Load())
	if ready == 0 {
		return 0 // No series in this stripe need mmapping.
	}

	buf := (*candidates)[:0]
	if cap(buf) < ready {
		buf = make([]*memSeries, 0, ready)
	}

	for {
		var overflow bool
		h.series.locks[i].RLock()
		for _, series := range h.series.series[i] {
			if series.headChunkCount.Load() < 2 { // < 2 means 0 or 1 head chunks, nothing to mmap.
				continue
			}
			if len(buf) == cap(buf) {
				// More series became mmap-ready after ready was read. Avoid growing the buffer while holding the RLock.
				ready = len(h.series.series[i])
				overflow = true
				break
			}
			buf = append(buf, series)
		}
		h.series.locks[i].RUnlock()
		if !overflow {
			break
		}
		buf = make([]*memSeries, 0, ready)
	}
	*candidates = buf

	for _, series := range buf {
		n := h.mmapSeriesChunks(series)
		if n > 0 {
			count += n
			h.series.decMmapReady(series.ref)
		}
	}
	return count
}

func (h *Head) mmapSeriesChunks(s *memSeries) int {
	s.Lock()
	defer s.Unlock()
	if s.isGCed() {
		return 0
	}
	return s.mmapChunks(h.chunkDiskMapper)
}

// seriesHashmap lets TSDB find a memSeries by its label set, via a 64-bit hash.
// There is one map for the common case where the hash value is unique, and a
// second map for the case that two series have the same hash value.
// Each series is in only one of the maps.
// Its methods require the hash to be submitted with it to avoid re-computations throughout
// the code.
type seriesHashmap struct {
	unique    map[uint64]*memSeries
	conflicts map[uint64][]*memSeries
}

func (m *seriesHashmap) get(hash uint64, lset labels.Labels) *memSeries {
	if s, found := m.unique[hash]; found {
		if labels.Equal(s.labels(), lset) {
			return s
		}
	}
	for _, s := range m.conflicts[hash] {
		if labels.Equal(s.labels(), lset) {
			return s
		}
	}
	return nil
}

func (m *seriesHashmap) set(hash uint64, s *memSeries) {
	if existing, found := m.unique[hash]; !found || labels.Equal(existing.labels(), s.labels()) {
		m.unique[hash] = s
		return
	}
	if m.conflicts == nil {
		m.conflicts = make(map[uint64][]*memSeries)
	}
	l := m.conflicts[hash]
	for i, prev := range l {
		if labels.Equal(prev.labels(), s.labels()) {
			l[i] = s
			return
		}
	}
	m.conflicts[hash] = append(l, s)
}

func (m *seriesHashmap) del(hash uint64, ref chunks.HeadSeriesRef) {
	var rem []*memSeries
	unique, found := m.unique[hash]
	switch {
	case !found: // Supplied hash is not stored.
		return
	case unique.ref == ref:
		conflicts := m.conflicts[hash]
		if len(conflicts) == 0 { // Exactly one series with this hash was stored
			delete(m.unique, hash)
			return
		}
		m.unique[hash] = conflicts[0] // First remaining series goes in 'unique'.
		rem = conflicts[1:]           // Keep the rest.
	default: // The series to delete is somewhere in 'conflicts'. Keep all the ones that don't match.
		for _, s := range m.conflicts[hash] {
			if s.ref != ref {
				rem = append(rem, s)
			}
		}
	}
	if len(rem) == 0 {
		delete(m.conflicts, hash)
	} else {
		m.conflicts[hash] = rem
	}
}

const (
	// DefaultStripeSize is the default number of entries to allocate in the stripeSeries hash map.
	DefaultStripeSize = 1 << 14
)

// stripeSeries holds series by HeadSeriesRef ("ID") and also by hash of their labels.
// ID-based lookups via getByID() are preferred over getByHash() for performance reasons.
// It locks modulo ranges of IDs and hashes to reduce lock contention.
// The locks are padded to not be on the same cache line. Filling the padded space
// with the maps was profiled to be slower – likely due to the additional pointer
// dereferences.
type stripeSeries struct {
	size                    int
	series                  []map[chunks.HeadSeriesRef]*memSeries // Sharded by ref. A series ref is the value of `size` when the series was being newly added.
	hashes                  []seriesHashmap                       // Sharded by label hash.
	locks                   []stripeLock                          // Sharded by ref for series access, by label hash for hashes access.
	mmapReady               []paddedAtomicInt32                   // Per-stripe count of series with headChunkCount >= 2 (ready for mmapping).
	seriesLifecycleCallback SeriesLifecycleCallback

	// pendingTombstones holds the label hashes of series that gcSeries unlinked from the head
	// and whose tombstones are not in the WAL yet. A series with the same labels must not be
	// created until then.
	pendingTombstones pendingTombstones
}

type stripeLock struct {
	sync.RWMutex
	// Padding to avoid multiple locks being on the same cache line.
	_ [40]byte
}

// paddedAtomicInt32 is an atomic int32 padded to 64 bytes to avoid false sharing.
type paddedAtomicInt32 struct {
	stdatomic.Int32
	// Padding to avoid multiple counters being on the same cache line.
	_ [60]byte
}

func newStripeSeries(stripeSize int, seriesCallback SeriesLifecycleCallback) *stripeSeries {
	s := &stripeSeries{
		size:                    stripeSize,
		series:                  make([]map[chunks.HeadSeriesRef]*memSeries, stripeSize),
		hashes:                  make([]seriesHashmap, stripeSize),
		locks:                   make([]stripeLock, stripeSize),
		mmapReady:               make([]paddedAtomicInt32, stripeSize),
		seriesLifecycleCallback: seriesCallback,
	}

	for i := range s.series {
		s.series[i] = map[chunks.HeadSeriesRef]*memSeries{}
	}
	for i := range s.hashes {
		s.hashes[i] = seriesHashmap{
			unique:    map[uint64]*memSeries{},
			conflicts: nil, // Initialized on demand in set().
		}
	}
	return s
}

// gc garbage collects old chunks that are strictly before mint and removes
// series entirely that have no chunks left.
// note: returning map[chunks.HeadSeriesRef]struct{} would be more accurate,
// but the returned map goes into Head.deletePostingsForSeries() which expects a map[storage.SeriesRef]struct
// and there's no easy way to cast maps.
// minMmapFile is the min mmap file number seen in the series (in-order and out-of-order) after gc'ing the series.
func (s *stripeSeries) gc(mint int64, minOOOMmapRef chunks.ChunkDiskMapperRef, collectShardHashes bool) (_ map[storage.SeriesRef]struct{}, _ map[storage.SeriesRef]uint64, _ map[labels.Label]struct{}, _, _, _, _ int, _, _ int64, minMmapFile int) {
	var (
		deleted                 = map[storage.SeriesRef]struct{}{}
		deletedShardHashes      map[storage.SeriesRef]uint64
		affected                      = map[labels.Label]struct{}{}
		rmChunks                      = 0
		staleSeriesDeleted            = 0
		histogramSeriesDeleted        = 0
		histogramBucketsDeleted       = 0
		actualMint              int64 = math.MaxInt64
		minOOOTime              int64 = math.MaxInt64
	)
	if collectShardHashes {
		deletedShardHashes = map[storage.SeriesRef]uint64{}
	}
	minMmapFile = math.MaxInt32

	// For one series, truncate old chunks and check if any chunks left. If not, mark as deleted and collect the ID.
	check := func(hashShard int, hash uint64, series *memSeries, deletedForCallback map[chunks.HeadSeriesRef]labels.Labels) {
		series.Lock()
		defer series.Unlock()

		wasMmapReady := series.headChunkCount.Load() >= 2
		rmChunks += series.truncateChunksBefore(mint, minOOOMmapRef)
		if wasMmapReady && series.headChunkCount.Load() < 2 {
			s.decMmapReady(series.ref)
		}

		// Replay merges in-order chunks by timestamp, which need not match disk file order.
		for _, ch := range series.mmappedChunks {
			seq, _ := ch.ref.Unpack()
			if seq < minMmapFile {
				minMmapFile = seq
			}
		}
		if series.ooo != nil && len(series.ooo.oooMmappedChunks) > 0 {
			seq, _ := series.ooo.oooMmappedChunks[0].ref.Unpack()
			if seq < minMmapFile {
				minMmapFile = seq
			}
			for _, ch := range series.ooo.oooMmappedChunks {
				if ch.minTime < minOOOTime {
					minOOOTime = ch.minTime
				}
			}
		}
		if series.ooo != nil && series.ooo.oooHeadChunk != nil {
			if series.ooo.oooHeadChunk.minTime < minOOOTime {
				minOOOTime = series.ooo.oooHeadChunk.minTime
			}
		}
		if len(series.mmappedChunks) > 0 || series.headChunks != nil || series.hasPendingCommit() ||
			(series.ooo != nil && (len(series.ooo.oooMmappedChunks) > 0 || series.ooo.oooHeadChunk != nil)) {
			seriesMint := series.minTime()
			if seriesMint < actualMint {
				actualMint = seriesMint
			}
			return
		}
		// Exemplars are not persisted in blocks. Keep their series reference resolvable
		// until WAL truncation and replay can discard them by timestamp. An empty
		// series retained for exemplars must not affect the minimum sample time.
		if series.hasExemplar && series.lastExemplarTs >= mint {
			// Clear the appender so it does not retain the removed sample chunk.
			series.app = nil
			return
		}
		// The series is gone entirely. We need to keep the series lock
		// and make sure we have acquired the stripe locks for hash and ID of the
		// series alike.
		// If we don't hold them all, there's a very small chance that a series receives
		// samples again while we are half-way into deleting it.
		stripe := s.refStripe(series.ref)
		if hashShard != stripe {
			s.locks[stripe].Lock()
			defer s.locks[stripe].Unlock()
		}

		stale, isHist, buckets := series.sampleState()
		if stale {
			staleSeriesDeleted++
		}
		if isHist {
			histogramSeriesDeleted++
			histogramBucketsDeleted += buckets
		}

		ref := storage.SeriesRef(series.ref)
		deleted[ref] = struct{}{}
		if deletedShardHashes != nil {
			deletedShardHashes[ref] = series.shardHash
		}
		series.setGCed()
		series.lset.Range(func(l labels.Label) { affected[l] = struct{}{} })
		s.hashes[hashShard].del(hash, series.ref)
		delete(s.series[stripe], series.ref)
		deletedForCallback[series.ref] = series.lset // OK to access lset; series is locked at the top of this function.
	}

	s.iterForDeletion(check)

	if actualMint == math.MaxInt64 {
		actualMint = mint
	}

	return deleted, deletedShardHashes, affected, rmChunks, staleSeriesDeleted, histogramSeriesDeleted, histogramBucketsDeleted, actualMint, minOOOTime, minMmapFile
}

// gcSeries removes eligible series from the head index and updates head metrics,
// postings, tombstones and WAL expiries accordingly. Series with pending commits
// or samples after maxt are skipped. The caller's shouldEvict predicate runs under
// the series lock and must reject series with unpersisted samples or out-of-order data.
// Exemplars do not prevent eviction. Pending exemplars may be discarded, and
// exemplar recovery after a restart is not guaranteed.
//
// The returned references are the series that got deleted.
func (h *Head) gcSeries(seriesRefs []storage.SeriesRef, maxt int64, shouldEvict func(*memSeries) bool) (map[storage.SeriesRef]struct{}, error) {
	// Series with the labels of the removed ones can be created again once their tombstones are written, or if
	// writing them fails. They are released right after the series are unlinked below, and the deferred call
	// makes sure that they are also released if this function exits early.
	if h.wal != nil {
		h.series.pendingTombstones.reserve(len(seriesRefs))
		defer h.series.pendingTombstones.releaseAll()
	}
	deleted, deletedShardHashes, affected, lastExemplarTs, chunksRemoved, staleSeriesDeleted, histogramSeriesDeleted, histogramBucketsDeleted := h.series.gcSeries(seriesRefs, maxt, shouldEvict, h.shardBuckets != nil)

	// Record the deleted series refs in the WAL so that we can ignore them during replay. This is done as soon as
	// the series are unlinked, before deleting them from the postings, which takes long: the creation of series
	// with the same labels waits until the tombstones are written.
	var logErr error
	if h.wal != nil {
		stones := make([]tombstones.Stone, 0, len(deleted))
		// The encoder only reads the interval, so all the stones can share it.
		intervals := tombstones.Intervals{{Mint: math.MinInt64, Maxt: math.MaxInt64}}
		for ref := range deleted {
			stones = append(stones, tombstones.Stone{Ref: ref, Intervals: intervals})
		}
		var enc record.Encoder
		logErr = h.wal.Log(enc.Tombstones(stones, nil))
		h.series.pendingTombstones.releaseAll()
	}

	seriesRemoved := len(deleted)

	h.metrics.seriesRemoved.Add(float64(seriesRemoved))
	h.metrics.chunksRemoved.Add(float64(chunksRemoved))
	h.metrics.chunks.Sub(float64(chunksRemoved))
	h.numSeries.Sub(uint64(seriesRemoved))
	h.numStaleSeries.Sub(uint64(staleSeriesDeleted))
	h.numNativeHistogramSeries.Sub(uint64(histogramSeriesDeleted))
	h.numNativeHistogramBuckets.Sub(uint64(histogramBucketsDeleted))

	if h.testBeforeDeletingPostings != nil {
		h.testBeforeDeletingPostings()
	}

	// Remove deleted series IDs from the postings indexes.
	h.deletePostingsForSeries(deleted, deletedShardHashes, affected)

	// Remove tombstones referring to the deleted series.
	h.tombstones.DeleteTombstones(deleted)

	if h.wal != nil {
		h.walExpiriesMtx.Lock()
		// Retain series declarations while WAL samples up to maxt, or exemplars after it,
		// may still be replayed. Preserve any later expiry already recorded.
		for ref := range deleted {
			hRef := chunks.HeadSeriesRef(ref)
			h.walExpiries[hRef] = max(maxt, lastExemplarTs[hRef], h.walExpiries[hRef])
		}
		h.walExpiriesMtx.Unlock()
	}

	return deleted, logErr
}

// deleteSeriesByID deletes the series with the given reference.
// Only used for WAL replay.
func (h *Head) deleteSeriesByID(refs []chunks.HeadSeriesRef) {
	var (
		deleted                 = map[storage.SeriesRef]struct{}{}
		deletedShardHashes      map[storage.SeriesRef]uint64
		deletedForCallback      = map[chunks.HeadSeriesRef]labels.Labels{}
		affected                = map[labels.Label]struct{}{}
		staleSeriesDeleted      = 0
		histogramSeriesDeleted  = 0
		histogramBucketsDeleted = 0
		chunksRemoved           = 0
	)
	if h.shardBuckets != nil {
		deletedShardHashes = map[storage.SeriesRef]uint64{}
	}

	for _, ref := range refs {
		// Delete the reference from the series map.
		// Copying getByID here to avoid locking and unlocking twice.
		stripe := h.series.refStripe(ref)
		h.series.locks[stripe].Lock()
		series := h.series.series[stripe][ref]
		if series == nil {
			h.series.locks[stripe].Unlock()
			continue
		}
		delete(h.series.series[stripe], series.ref)
		h.series.locks[stripe].Unlock()

		// Delete the reference from the hash.
		hash := series.lset.Hash()
		hashStripe := int(hash) & (h.series.size - 1)
		h.series.locks[hashStripe].Lock()
		h.series.hashes[hashStripe].del(hash, series.ref)
		h.series.locks[hashStripe].Unlock()

		// Keep the series record in checkpoints until its last sample or exemplar time,
		// whichever is later, as the WAL may still hold records for this ref until then.
		// Exemplar timestamps are not bounded by sample timestamps.
		if h.wal != nil {
			keepUntil := series.maxTime()
			series.Lock()
			if series.hasExemplar {
				keepUntil = max(keepUntil, series.lastExemplarTs)
			}
			series.Unlock()
			if keepUntil != math.MinInt64 {
				h.updateWALExpiry(series.ref, keepUntil)
			}
		}

		stale, isHist, buckets := series.sampleState()
		if stale {
			staleSeriesDeleted++
		}
		if isHist {
			histogramSeriesDeleted++
			histogramBucketsDeleted += buckets
		}

		headChunkCount := series.headChunkCount.Load()
		chunksRemoved += len(series.mmappedChunks)
		chunksRemoved += int(headChunkCount)
		if headChunkCount >= 2 {
			h.series.decMmapReady(series.ref)
		}
		// Clear to prevent a double-subtraction from the chunksRemoved gauge if
		// resetSeriesWithMMappedChunks is queued on the same WAL-replay processor
		// after this deletion (it would otherwise subtract len(mmappedChunks) again).
		series.mmappedChunks = nil

		deletedRef := storage.SeriesRef(series.ref)
		deleted[deletedRef] = struct{}{}
		if deletedShardHashes != nil {
			deletedShardHashes[deletedRef] = series.shardHash
		}
		deletedForCallback[series.ref] = series.lset
		series.lset.Range(func(l labels.Label) { affected[l] = struct{}{} })
	}

	h.metrics.seriesRemoved.Add(float64(len(deleted)))
	h.metrics.chunksRemoved.Add(float64(chunksRemoved))
	h.metrics.chunks.Sub(float64(chunksRemoved))
	h.numSeries.Sub(uint64(len(deleted)))
	h.numStaleSeries.Sub(uint64(staleSeriesDeleted))
	h.numNativeHistogramSeries.Sub(uint64(histogramSeriesDeleted))
	h.numNativeHistogramBuckets.Sub(uint64(histogramBucketsDeleted))

	// Remove deleted series IDs from the postings indexes.
	h.deletePostingsForSeries(deleted, deletedShardHashes, affected)

	// Remove tombstones referring to the deleted series.
	h.tombstones.DeleteTombstones(deleted)

	if len(deletedForCallback) > 0 {
		h.series.seriesLifecycleCallback.PostDeletion(deletedForCallback)
	}
}

// gcSeries walks all series and removes those whose ref is in seriesRefs, whose maxTime is
// <= maxt, and for which shouldEvict returns true. Returns the set of deleted refs, their
// shard hashes, the set of label-name/value pairs whose postings are affected, the last
// exemplar timestamp of the deleted series whose exemplars are after maxt, the count of
// removed chunks, and the number of deleted series that carried a stale-NaN last value.
func (s *stripeSeries) gcSeries(seriesRefs []storage.SeriesRef, maxt int64, shouldEvict func(*memSeries) bool, collectShardHashes bool) (_ map[storage.SeriesRef]struct{}, _ map[storage.SeriesRef]uint64, _ map[labels.Label]struct{}, _ map[chunks.HeadSeriesRef]int64, _, _, _, _ int) {
	var (
		deleted                 = map[storage.SeriesRef]struct{}{}
		deletedShardHashes      map[storage.SeriesRef]uint64
		affected                = map[labels.Label]struct{}{}
		lastExemplarTs          map[chunks.HeadSeriesRef]int64
		rmChunks                = 0
		staleSeriesDeleted      = 0
		histogramSeriesDeleted  = 0
		histogramBucketsDeleted = 0
	)
	if collectShardHashes {
		deletedShardHashes = map[storage.SeriesRef]uint64{}
	}

	refsSet := map[storage.SeriesRef]struct{}{}
	for _, ref := range seriesRefs {
		refsSet[ref] = struct{}{}
	}

	check := func(hashShard int, hash uint64, series *memSeries, deletedForCallback map[chunks.HeadSeriesRef]labels.Labels) {
		if _, exists := refsSet[storage.SeriesRef(series.ref)]; !exists {
			// This series was not provided by the caller. Skip it.
			return
		}

		series.Lock()
		defer series.Unlock()

		if series.hasPendingCommit() || series.maxTime() > maxt {
			return
		}

		if !shouldEvict(series) {
			return
		}

		headChunkCount := series.headChunkCount.Load()
		rmChunks += int(headChunkCount)
		rmChunks += len(series.mmappedChunks)

		// The series is gone entirely. We need to keep the series lock
		// and make sure we have acquired the stripe locks for hash and ID of the
		// series alike.
		// If we don't hold them all, there's a very small chance that a series receives
		// samples again while we are half-way into deleting it.
		stripe := s.refStripe(series.ref)
		if headChunkCount >= 2 {
			s.decMmapReady(series.ref)
		}
		if hashShard != stripe {
			s.locks[stripe].Lock()
			defer s.locks[stripe].Unlock()
		}

		ref := storage.SeriesRef(series.ref)
		deleted[ref] = struct{}{}
		if deletedShardHashes != nil {
			deletedShardHashes[ref] = series.shardHash
		}
		// Exemplar timestamps are not bounded by sample timestamps.
		if series.hasExemplar && series.lastExemplarTs > maxt {
			if lastExemplarTs == nil {
				lastExemplarTs = map[chunks.HeadSeriesRef]int64{}
			}
			lastExemplarTs[series.ref] = series.lastExemplarTs
		}
		// Keep head chunks intact for readers that still reference the series.
		series.setGCed()
		stale, isHist, buckets := series.sampleState()
		if stale {
			staleSeriesDeleted++
		}
		if isHist {
			histogramSeriesDeleted++
			histogramBucketsDeleted += buckets
		}
		series.lset.Range(func(l labels.Label) { affected[l] = struct{}{} })
		// The stripe lock is held, so a series with these labels can only be created after this call.
		s.pendingTombstones.add(hash)
		s.hashes[hashShard].del(hash, series.ref)
		delete(s.series[stripe], series.ref)
		deletedForCallback[series.ref] = series.lset // OK to access lset; series is locked at the top of this function.
	}

	s.iterForDeletion(check)

	return deleted, deletedShardHashes, affected, lastExemplarTs, rmChunks, staleSeriesDeleted, histogramSeriesDeleted, histogramBucketsDeleted
}

// The iterForDeletion function iterates through all series, invoking the checkDeletedFunc for each.
// The checkDeletedFunc takes a map as input and should add to it all series that were deleted and should be included
// when invoking the PostDeletion hook.
func (s *stripeSeries) iterForDeletion(checkDeletedFunc func(int, uint64, *memSeries, map[chunks.HeadSeriesRef]labels.Labels)) int {
	seriesSetFromPrevStripe := 0
	totalDeletedSeries := 0
	// Run through all series shard by shard
	for i := 0; i < s.size; i++ {
		seriesSet := make(map[chunks.HeadSeriesRef]labels.Labels, seriesSetFromPrevStripe)
		s.locks[i].Lock()
		// Iterate conflicts first so f doesn't move them to the `unique` field,
		// after deleting `unique`.
		for hash, all := range s.hashes[i].conflicts {
			for _, series := range all {
				checkDeletedFunc(i, hash, series, seriesSet)
			}
		}

		for hash, series := range s.hashes[i].unique {
			checkDeletedFunc(i, hash, series, seriesSet)
		}
		s.locks[i].Unlock()
		s.seriesLifecycleCallback.PostDeletion(seriesSet)
		totalDeletedSeries += len(seriesSet)
		seriesSetFromPrevStripe = len(seriesSet)
	}
	return totalDeletedSeries
}

// refStripe returns the stripe index for the given series ref.
func (s *stripeSeries) refStripe(ref chunks.HeadSeriesRef) int {
	return int(uint64(ref) & uint64(s.size-1))
}

// incMmapReady increments the per-stripe mmap-ready counter for the given series.
func (s *stripeSeries) incMmapReady(ref chunks.HeadSeriesRef) {
	s.mmapReady[s.refStripe(ref)].Add(1)
}

// decMmapReady decrements the per-stripe mmap-ready counter for the given series.
func (s *stripeSeries) decMmapReady(ref chunks.HeadSeriesRef) {
	s.mmapReady[s.refStripe(ref)].Add(-1)
}

func (s *stripeSeries) getByID(id chunks.HeadSeriesRef) *memSeries {
	i := s.refStripe(id)

	s.locks[i].RLock()
	series := s.series[i][id]
	s.locks[i].RUnlock()

	return series
}

func (s *stripeSeries) getByHash(hash uint64, lset labels.Labels) *memSeries {
	i := hash & uint64(s.size-1)

	s.locks[i].RLock()
	series := s.hashes[i].get(hash, lset)
	s.locks[i].RUnlock()

	return series
}

// unlinkHash removes the series with the given ref from the hash index, but leaves it
// in the by-ref map so refs to it remain resolvable until it is fully deleted.
func (s *stripeSeries) unlinkHash(hash uint64, ref chunks.HeadSeriesRef) {
	i := hash & uint64(s.size-1)

	s.locks[i].Lock()
	defer s.locks[i].Unlock()
	s.hashes[i].del(hash, ref)
}

// setUnlessAlreadySet adds the series unless one with the same labels is already set, which is returned instead.
// If the labels hash is in pendingTombstones, nothing is added and the returned channel is non-nil: the caller must
// wait for it to be closed, and retry. The check is done with the lock of the stripe, so that it is atomic with the
// insertion.
func (s *stripeSeries) setUnlessAlreadySet(hash uint64, lset labels.Labels, series *memSeries) (*memSeries, bool, <-chan struct{}) {
	i := hash & uint64(s.size-1)
	s.locks[i].Lock()
	if prev := s.hashes[i].get(hash, lset); prev != nil {
		s.locks[i].Unlock()
		return prev, false, nil
	}
	if wait := s.pendingTombstones.pending(hash); wait != nil {
		s.locks[i].Unlock()
		return nil, false, wait
	}
	s.hashes[i].set(hash, series)
	s.locks[i].Unlock()

	stripe := s.refStripe(series.ref)

	s.locks[stripe].Lock()
	s.series[stripe][series.ref] = series
	s.locks[stripe].Unlock()

	return series, true, nil
}

func (s *stripeSeries) postCreation(lset labels.Labels) {
	s.seriesLifecycleCallback.PostCreation(lset)
}

type sample struct {
	st int64
	t  int64
	f  float64
	h  *histogram.Histogram
	fh *histogram.FloatHistogram
}

func newSample(st, t int64, v float64, h *histogram.Histogram, fh *histogram.FloatHistogram) chunks.Sample {
	return sample{st, t, v, h, fh}
}

func (s sample) T() int64 { return s.t }

func (s sample) ST() int64                     { return s.st }
func (s sample) F() float64                    { return s.f }
func (s sample) H() *histogram.Histogram       { return s.h }
func (s sample) FH() *histogram.FloatHistogram { return s.fh }

func (s sample) Type() chunkenc.ValueType {
	switch {
	case s.h != nil:
		return chunkenc.ValHistogram
	case s.fh != nil:
		return chunkenc.ValFloatHistogram
	default:
		return chunkenc.ValFloat
	}
}

func (s sample) Copy() chunks.Sample {
	c := sample{t: s.t, f: s.f}
	if s.h != nil {
		c.h = s.h.Copy()
	}
	if s.fh != nil {
		c.fh = s.fh.Copy()
	}
	return c
}

// memSeries is the in-memory representation of a series. None of its methods
// are goroutine safe and it is the caller's responsibility to lock it.
type memSeries struct {
	// Members up to the Mutex are not changed after construction, so can be accessed without a lock.
	ref chunks.HeadSeriesRef

	// Series labels hash to use for sharding purposes. The value is always 0 when sharding has not
	// been explicitly enabled in TSDB.
	shardHash uint64

	// Except for atomic fields, everything after here requires the lock.
	sync.Mutex

	lset labels.Labels // Locking required with -tags dedupelabels, not otherwise.
	meta unique.Handle[metadata.Metadata]

	// Latest accepted exemplar timestamp, including exemplars awaiting commit.
	// A rolled-back exemplar may conservatively delay eviction until this time.
	lastExemplarTs int64
	// Whether an exemplar timestamp has been recorded, including zero or negative timestamps.
	hasExemplar bool
	// Tracks the WAL series record's status before other records reference this series.
	// seriesWALUnlogged: The series record still needs to be logged.
	// seriesWALWriting: The WAL batch containing the series record is being prepared or written.
	// seriesWALLogged: The series record was logged successfully or is not needed.
	walState stdatomic.Uint32

	// Immutable chunks on disk that have not yet gone into a block, in order of ascending time stamps.
	// When compaction runs, chunks get moved into a block and all pointers are shifted like so:
	//
	//                                    /------- let's say these 2 chunks get stored into a block
	//                                    |  |
	// before compaction: mmappedChunks=[p5,p6,p7,p8,p9] firstChunkID=5
	//  after compaction: mmappedChunks=[p7,p8,p9]       firstChunkID=7
	//
	// pN is the pointer to the mmappedChunk referred to by HeadChunkID=N
	mmappedChunks []*mmappedChunk
	// Most recent chunks in memory that are still being built or waiting to be mmapped.
	// This is a linked list, headChunks points to the most recent chunk, headChunks.prev points
	// to older chunk and so on.
	// Please note the headChunkCount field tracking the number of headChunks.
	headChunks   *memChunk
	firstChunkID chunks.HeadChunkID // HeadChunkID for mmappedChunks[0]

	ooo *memSeriesOOOFields

	mmMaxTime int64 // Max time of any mmapped chunk, only used during WAL replay.

	nextAt int64 // Timestamp at which to cut the next chunk.
	// The state packs the pending-sample count and infrequent flags to avoid increasing memSeries size.
	state uint32
	// headChunkCount tracks the number of head chunks. All mutations of the
	// headChunks/headChunkCount pair go through pushHeadChunk and setHeadChunks.
	// Chunk counts are bounded by the 3-byte field in HeadChunkRef, so cannot overflow uint32.
	// Explicitly uses sync/atomic.Uint32 (4 bytes) so state and the chunk count
	// occupy one 8-byte word before lastValue.
	headChunkCount stdatomic.Uint32

	// We keep the last value here (in addition to appending it to the chunk) so we can check for duplicates.
	lastValue float64

	// We keep the last histogram value here (in addition to appending it to the chunk) so we can check for duplicates.
	lastHistogramValue      *histogram.Histogram
	lastFloatHistogramValue *histogram.FloatHistogram

	// Current appender for the head chunk. Set when a new head chunk is cut.
	// It is nil only if headChunks is nil. E.g. if there was an appender that created a new series, but rolled back the commit
	// (the first sample would create a headChunk, hence appender, but rollback skipped it while the Append() call would create a series).
	app chunkenc.Appender

	// txs is nil if isolation is disabled.
	txs *txRing
}

// Layout of memSeries.state. After construction, it is only read or written with
// the series lock held. Every pending-commit reservation must be released exactly
// once, and a series with a non-zero count must not be garbage collected.
const (
	seriesPendingCommitMask                    uint32 = (1 << 30) - 1
	seriesHistogramChunkHasComputedEndTimeFlag        = 1 << 30
	seriesGCedFlag                                    = 1 << 31
)

func (s *memSeries) hasPendingCommit() bool {
	return s.pendingCommitCount() != 0
}

func (s *memSeries) pendingCommitCount() uint32 {
	return s.state & seriesPendingCommitMask
}

func (s *memSeries) markPendingCommit() {
	if s.pendingCommitCount() == seriesPendingCommitMask {
		panic("pending commit counter overflow")
	}
	s.state++
}

// unmarkPendingCommit releases one pending-sample reservation, reporting whether
// there was one to release. A missing reservation means the series was left
// unprotected against GC while a sample was still in flight, so callers must
// surface it rather than let the counter wrap into the flag bits.
func (s *memSeries) unmarkPendingCommit() bool {
	if !s.hasPendingCommit() {
		return false
	}
	s.state--
	return true
}

func (s *memSeries) isGCed() bool {
	return s.state&seriesGCedFlag != 0
}

func (s *memSeries) setGCed() {
	s.state |= seriesGCedFlag
}

func (s *memSeries) hasComputedHistogramChunkEndTime() bool {
	return s.state&seriesHistogramChunkHasComputedEndTimeFlag != 0
}

func (s *memSeries) setComputedHistogramChunkEndTime(computed bool) {
	if computed {
		s.state |= seriesHistogramChunkHasComputedEndTimeFlag
		return
	}
	s.state &^= seriesHistogramChunkHasComputedEndTimeFlag
}

// sampleState reports the latest in-order sample's staleness, type, and bucket
// count. Floats have no buckets; histogram bucket entries are counted even when
// the sample is stale.
func (s *memSeries) sampleState() (isStale, isHistogram bool, buckets int) {
	switch {
	case s.lastHistogramValue != nil:
		return value.IsStaleNaN(s.lastHistogramValue.Sum), true, len(s.lastHistogramValue.PositiveBuckets) + len(s.lastHistogramValue.NegativeBuckets)
	case s.lastFloatHistogramValue != nil:
		return value.IsStaleNaN(s.lastFloatHistogramValue.Sum), true, len(s.lastFloatHistogramValue.PositiveBuckets) + len(s.lastFloatHistogramValue.NegativeBuckets)
	default:
		return value.IsStaleNaN(s.lastValue), false, 0
	}
}

// memSeriesOOOFields contains the fields required by memSeries
// to handle out-of-order data.
type memSeriesOOOFields struct {
	oooMmappedChunks []*mmappedChunk    // Immutable chunks on disk containing OOO samples.
	oooHeadChunk     *oooHeadChunk      // Most recent chunk for ooo samples in memory that's still being built.
	firstOOOChunkID  chunks.HeadChunkID // HeadOOOChunkID for oooMmappedChunks[0].
}

func newMemSeries(lset labels.Labels, id chunks.HeadSeriesRef, shardHash uint64, isolationDisabled, pendingCommit bool) *memSeries {
	s := &memSeries{
		lset:      lset,
		ref:       id,
		nextAt:    math.MinInt64,
		shardHash: shardHash,
	}
	if pendingCommit {
		s.markPendingCommit()
	}
	if !isolationDisabled {
		s.txs = newTxRing(0)
	}
	return s
}

// updateExemplarTimestamp records the latest exemplar time while holding the series lock.
func (s *memSeries) updateExemplarTimestamp(ts int64) {
	s.Lock()
	s.updateExemplarTimestampLocked(ts)
	s.Unlock()
}

// updateExemplarTimestampLocked records the latest exemplar time.
// Must be called with the series lock held.
func (s *memSeries) updateExemplarTimestampLocked(ts int64) {
	if !s.hasExemplar || ts > s.lastExemplarTs {
		s.lastExemplarTs = ts
	}
	s.hasExemplar = true
}

func (s *memSeries) minTime() int64 {
	if len(s.mmappedChunks) > 0 {
		return s.mmappedChunks[0].minTime
	}
	if s.headChunks != nil {
		return s.headChunks.oldest().minTime
	}
	return math.MinInt64
}

func (s *memSeries) maxTime() int64 {
	// The highest timestamps will always be in the regular (non-OOO) chunks, even if OOO is enabled.
	if s.headChunks != nil {
		return s.headChunks.maxTime
	}
	if len(s.mmappedChunks) > 0 {
		return s.mmappedChunks[len(s.mmappedChunks)-1].maxTime
	}
	return math.MinInt64
}

// pushHeadChunk prepends chk to the head-chunk list, keeping headChunkCount in
// sync with the list length. The invariant is that headChunkCount equals the
// list length whenever the series lock is released; direct prev unlinks
// (mmapChunks, truncateChunksBefore) must be immediately paired with a
// setHeadChunks call.
func (s *memSeries) pushHeadChunk(chk *memChunk) *memChunk {
	// Chunk IDs can only be 23 bits, so a series cannot hold more than 2^23 chunks
	// without two of them sharing an ID. This is not reachable in practice (head
	// compaction keeps the live set tiny); panic rather than serve an ambiguous ID.
	if len(s.mmappedChunks)+int(s.headChunkCount.Load()) >= oooChunkIDMask-1 {
		panic(fmt.Sprintf("too many in-order head chunks for series %s (%d)", s.lset.String(), s.ref))
	}

	chk.prev = s.headChunks
	s.headChunks = chk
	s.headChunkCount.Add(1)
	return chk
}

// setHeadChunks replaces the head-chunk list with head, which must be a list
// of count chunks, keeping headChunkCount in sync with the list length. See
// pushHeadChunk for the invariant.
func (s *memSeries) setHeadChunks(head *memChunk, count uint32) {
	s.headChunks = head
	s.headChunkCount.Store(count)
}

// truncateChunksBefore removes all chunks from the series that
// have no timestamp at or after mint.
// Chunk IDs remain unchanged.
func (s *memSeries) truncateChunksBefore(mint int64, minOOOMmapRef chunks.ChunkDiskMapperRef) int {
	var removedInOrder int
	if s.headChunks != nil {
		var i uint32
		var nextChk *memChunk
		chk := s.headChunks
		for chk != nil {
			if chk.maxTime < mint {
				// If any head chunk is truncated, we can truncate all mmapped chunks.
				removedInOrder = chk.len() + len(s.mmappedChunks)
				s.firstChunkID = wrapChunkID(s.firstChunkID + chunks.HeadChunkID(removedInOrder))
				if i == 0 {
					// This is the first chunk on the list so we need to remove the entire list.
					s.setHeadChunks(nil, 0)
				} else {
					// This is NOT the first chunk, unlink it from parent.
					nextChk.prev = nil
					s.setHeadChunks(s.headChunks, i)
				}
				s.mmappedChunks = nil
				break
			}
			nextChk = chk
			chk = chk.prev
			i++
		}
	}
	if len(s.mmappedChunks) > 0 {
		for i, c := range s.mmappedChunks {
			if c.maxTime >= mint {
				break
			}
			removedInOrder = i + 1
		}
		s.mmappedChunks = append(s.mmappedChunks[:0], s.mmappedChunks[removedInOrder:]...)
		s.firstChunkID = wrapChunkID(s.firstChunkID + chunks.HeadChunkID(removedInOrder))
	}

	var removedOOO int
	if s.ooo != nil && len(s.ooo.oooMmappedChunks) > 0 {
		for i, c := range s.ooo.oooMmappedChunks {
			if c.ref.GreaterThan(minOOOMmapRef) {
				break
			}
			removedOOO = i + 1
		}
		s.ooo.oooMmappedChunks = append(s.ooo.oooMmappedChunks[:0], s.ooo.oooMmappedChunks[removedOOO:]...)
		s.ooo.firstOOOChunkID = wrapChunkID(s.ooo.firstOOOChunkID + chunks.HeadChunkID(removedOOO))

		if len(s.ooo.oooMmappedChunks) == 0 && s.ooo.oooHeadChunk == nil {
			s.ooo = nil
		}
	}

	return removedInOrder + removedOOO
}

// cleanupAppendIDsBelow cleans up older appendIDs. Has to be called after
// acquiring lock.
func (s *memSeries) cleanupAppendIDsBelow(bound uint64) {
	if s.txs != nil {
		s.txs.cleanupAppendIDsBelow(bound)
	}
}

type memChunk struct {
	chunk            chunkenc.Chunk
	minTime, maxTime int64
	prev             *memChunk // Link to the previous element on the list.
}

// len returns the length of memChunk list, including the element it was called on.
func (mc *memChunk) len() (count int) {
	if mc.prev == nil {
		return 1
	}

	elem := mc
	for elem != nil {
		count++
		elem = elem.prev
	}
	return count
}

// collectHeadChunks walks the headChunks linked list once and returns a slice
// in oldest-first order (matching mmappedChunks ordering).
// For example, given head{t4} -> t3 -> t2 -> t1 -> t0, it returns [t0, t1, t2, t3, t4].
// buf must have length 0 but may have non-zero capacity for reuse; the
// returned slice's tail beyond its length is zeroed, so a reused, shrinking
// buffer does not pin chunks from a previous, longer collection.
func collectHeadChunks(head *memChunk, buf []*memChunk) []*memChunk {
	// Single walk: append newest-to-oldest (following prev pointers), then
	// reverse to oldest-to-newest. Pointer-chasing the linked list is the
	// expensive part; slices.Reverse on a contiguous array is essentially
	// free by comparison.
	hc := buf
	for elem := head; elem != nil; elem = elem.prev {
		hc = append(hc, elem)
	}
	slices.Reverse(hc)
	clear(hc[len(hc):cap(hc)])
	return hc
}

// oldest returns the oldest element on the list.
// For single element list this will be the same memChunk oldest() was called on.
func (mc *memChunk) oldest() (elem *memChunk) {
	if mc.prev == nil {
		return mc
	}
	elem = mc
	for elem.prev != nil {
		elem = elem.prev
	}
	return elem
}

type oooHeadChunk struct {
	chunk            *OOOChunk
	minTime, maxTime int64 // can probably be removed and pulled out of the chunk instead
}

// OverlapsClosedInterval returns true if the chunk overlaps [mint, maxt].
func (mc *oooHeadChunk) OverlapsClosedInterval(mint, maxt int64) bool {
	return overlapsClosedInterval(mc.minTime, mc.maxTime, mint, maxt)
}

// OverlapsClosedInterval returns true if the chunk overlaps [mint, maxt].
func (mc *memChunk) OverlapsClosedInterval(mint, maxt int64) bool {
	return overlapsClosedInterval(mc.minTime, mc.maxTime, mint, maxt)
}

func overlapsClosedInterval(mint1, maxt1, mint2, maxt2 int64) bool {
	return mint1 <= maxt2 && mint2 <= maxt1
}

// mmappedChunk describes a head chunk on disk that has been mmapped.
type mmappedChunk struct {
	ref              chunks.ChunkDiskMapperRef
	numSamples       uint16
	encoding         chunkenc.Encoding
	minTime, maxTime int64
}

// Returns true if the chunk overlaps [mint, maxt].
func (mc *mmappedChunk) OverlapsClosedInterval(mint, maxt int64) bool {
	return overlapsClosedInterval(mc.minTime, mc.maxTime, mint, maxt)
}

type noopSeriesLifecycleCallback struct{}

func (noopSeriesLifecycleCallback) PreCreation(labels.Labels) error                     { return nil }
func (noopSeriesLifecycleCallback) PostCreation(labels.Labels)                          {}
func (noopSeriesLifecycleCallback) PostDeletion(map[chunks.HeadSeriesRef]labels.Labels) {}

func (h *Head) Size() int64 {
	var walSize, wblSize int64
	if h.wal != nil {
		walSize, _ = h.wal.Size()
	}
	if h.wbl != nil {
		wblSize, _ = h.wbl.Size()
	}
	cdmSize, _ := h.chunkDiskMapper.Size()
	return walSize + wblSize + cdmSize
}

func (h *RangeHead) Size() int64 {
	return h.head.Size()
}

func (h *Head) startWALReplayStatus(startFrom, last int) {
	h.stats.WALReplayStatus.Lock()
	defer h.stats.WALReplayStatus.Unlock()

	h.stats.WALReplayStatus.Min = startFrom
	h.stats.WALReplayStatus.Max = last
	h.stats.WALReplayStatus.Current = startFrom
}

func (h *Head) updateWALReplayStatusRead(current int) {
	h.stats.WALReplayStatus.Lock()
	defer h.stats.WALReplayStatus.Unlock()

	h.stats.WALReplayStatus.Current = current
}

// The context check interval keeps fallback scan cancellation responsive while
// avoiding measurable overhead from checking around every stripe lock.
const shardedAllPostingsContextCheckInterval = 256

func (h *Head) shardedAllPostingsViaSeriesScan(ctx context.Context, shardIndex, shardCount uint64) index.Postings {
	h.metrics.shardedAllPostingsFallback.Inc()

	// Clamp before converting to int so 32-bit builds cannot overflow the
	// slice preallocation size.
	capacity := min(h.NumSeries()/shardCount, uint64(math.MaxInt))
	out := make([]storage.SeriesRef, 0, int(capacity))
	for i := range h.series.size {
		checkContext := i%shardedAllPostingsContextCheckInterval == 0
		if checkContext {
			if err := ctx.Err(); err != nil {
				return index.ErrPostings(err)
			}
		}
		h.series.locks[i].RLock()
		if checkContext {
			if err := ctx.Err(); err != nil {
				h.series.locks[i].RUnlock()
				return index.ErrPostings(err)
			}
		}
		for _, s := range h.series.hashes[i].unique {
			if s.shardHash%shardCount == shardIndex {
				out = append(out, storage.SeriesRef(s.ref))
			}
		}
		for _, all := range h.series.hashes[i].conflicts {
			for _, s := range all {
				if s.shardHash%shardCount == shardIndex {
					out = append(out, storage.SeriesRef(s.ref))
				}
			}
		}
		h.series.locks[i].RUnlock()
	}
	if err := ctx.Err(); err != nil {
		return index.ErrPostings(err)
	}
	slices.Sort(out)
	if err := ctx.Err(); err != nil {
		return index.ErrPostings(err)
	}
	return index.NewListPostings(out)
}
