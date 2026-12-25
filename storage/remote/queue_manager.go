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

package remote

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unique"

	"github.com/gogo/protobuf/proto"
	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.21.0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/relabel"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/scrape"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
	"github.com/prometheus/prometheus/tsdb/wlog"
	"github.com/prometheus/prometheus/util/compression"
)

const (
	// We track samples in/out and how long pushes take using an Exponentially
	// Weighted Moving Average.
	ewmaWeight          = 0.2
	shardUpdateDuration = 10 * time.Second

	// Allow 30% too many shards before scaling down.
	shardToleranceFraction = 0.3

	reasonTooOld                     = "too_old"
	reasonDroppedSeries              = "dropped_series"
	reasonUnintentionalDroppedSeries = "unintentionally_dropped_series"
	reasonNHCBNotSupported           = "nhcb_in_rw1_not_supported"
	reasonNHCBConversionError        = "nhcb_to_classic_conversion_error"
	reasonClassicHistogramNotAllowed = "classic_histogram_not_allowed"
	reasonDetachedExemplarNotAllowed = "detached_exemplar_not_allowed"
	reasonMissingMetadataType        = "missing_metadata_type"
	reasonMissingStartTimestamp      = "missing_start_timestamp"
)

type queueManagerMetrics struct {
	reg prometheus.Registerer

	samplesTotal    prometheus.Counter
	exemplarsTotal  prometheus.Counter
	histogramsTotal prometheus.Counter
	metadataTotal   prometheus.Counter

	failedSamplesTotal     *prometheus.CounterVec
	failedExemplarsTotal   *prometheus.CounterVec
	failedHistogramsTotal  *prometheus.CounterVec
	retriedSamplesTotal    *prometheus.CounterVec
	retriedExemplarsTotal  *prometheus.CounterVec
	retriedHistogramsTotal *prometheus.CounterVec

	failedMetadataTotal    prometheus.Counter
	retriedMetadataTotal   prometheus.Counter
	droppedSamplesTotal    *prometheus.CounterVec
	droppedExemplarsTotal  *prometheus.CounterVec
	droppedHistogramsTotal *prometheus.CounterVec
	enqueueRetriesTotal    prometheus.Counter
	sentBatchDuration      prometheus.Histogram
	highestTimestamp       *maxTimestamp
	highestSentTimestamp   *maxTimestamp
	pendingSamples         prometheus.Gauge
	pendingExemplars       prometheus.Gauge
	pendingHistograms      prometheus.Gauge
	shardCapacity          prometheus.Gauge
	numShards              prometheus.Gauge
	maxNumShards           prometheus.Gauge
	minNumShards           prometheus.Gauge
	desiredNumShards       prometheus.Gauge
	sentBytesTotal         prometheus.Counter
	metadataBytesTotal     prometheus.Counter
	maxSamplesPerSend      prometheus.Gauge

	samplesMetadataTotal    *prometheus.CounterVec
	histogramsMetadataTotal *prometheus.CounterVec
	samplesMetadataType     prometheus.Counter
	samplesMetadataUnit     prometheus.Counter
	samplesMetadataHelp     prometheus.Counter
	histogramsMetadataType  prometheus.Counter
	histogramsMetadataUnit  prometheus.Counter
	histogramsMetadataHelp  prometheus.Counter
}

func newQueueManagerMetrics(r prometheus.Registerer, rn, e string) *queueManagerMetrics {
	m := &queueManagerMetrics{
		reg: r,
	}
	constLabels := prometheus.Labels{
		remoteName: rn,
		endpoint:   e,
	}

	m.samplesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "samples_total",
		Help:        "Total number of samples sent to remote storage.",
		ConstLabels: constLabels,
	})
	m.samplesMetadataTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "samples_metadata_total",
		Help:        "Total number of samples sent to remote storage using Remote Write 2.0 with the specified metadata field set.",
		ConstLabels: constLabels,
	}, []string{"field"})
	m.exemplarsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "exemplars_total",
		Help:        "Total number of exemplars sent to remote storage.",
		ConstLabels: constLabels,
	})
	m.histogramsTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "histograms_total",
		Help:        "Total number of histograms sent to remote storage.",
		ConstLabels: constLabels,
	})
	m.histogramsMetadataTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "histograms_metadata_total",
		Help:        "Total number of histograms sent to remote storage using Remote Write 2.0 with the specified metadata field set.",
		ConstLabels: constLabels,
	}, []string{"field"})
	m.samplesMetadataType = m.samplesMetadataTotal.WithLabelValues(metadataFieldType)
	m.samplesMetadataUnit = m.samplesMetadataTotal.WithLabelValues(metadataFieldUnit)
	m.samplesMetadataHelp = m.samplesMetadataTotal.WithLabelValues(metadataFieldHelp)
	m.histogramsMetadataType = m.histogramsMetadataTotal.WithLabelValues(metadataFieldType)
	m.histogramsMetadataUnit = m.histogramsMetadataTotal.WithLabelValues(metadataFieldUnit)
	m.histogramsMetadataHelp = m.histogramsMetadataTotal.WithLabelValues(metadataFieldHelp)
	m.metadataTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "metadata_total",
		Help:        "Total number of metadata entries sent to remote storage. Deprecated: This metric only applies to Remote Write 1.0.",
		ConstLabels: constLabels,
	})
	m.failedSamplesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "samples_failed_total",
		Help:        "Total number of samples which failed on send to remote storage, labeled by reason.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.failedExemplarsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "exemplars_failed_total",
		Help:        "Total number of exemplars which failed on send to remote storage, labeled by reason.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.failedHistogramsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "histograms_failed_total",
		Help:        "Total number of histograms which failed on send to remote storage, labeled by reason.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.failedMetadataTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "metadata_failed_total",
		Help:        "Total number of metadata entries which failed on send to remote storage, non-recoverable errors. Deprecated: This metric only applies to Remote Write 1.0.",
		ConstLabels: constLabels,
	})
	m.retriedSamplesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "samples_retried_total",
		Help:        "Total number of samples which failed on send to remote storage but were retried because the send error was recoverable.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.retriedExemplarsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "exemplars_retried_total",
		Help:        "Total number of exemplars which failed on send to remote storage but were retried because the send error was recoverable.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.retriedHistogramsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "histograms_retried_total",
		Help:        "Total number of histograms which failed on send to remote storage but were retried because the send error was recoverable.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.retriedMetadataTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "metadata_retried_total",
		Help:        "Total number of metadata entries which failed on send to remote storage but were retried because the send error was recoverable. Deprecated: This metric only applies to Remote Write 1.0.",
		ConstLabels: constLabels,
	})
	m.droppedSamplesTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "samples_dropped_total",
		Help:        "Total number of samples which were dropped after being read from the WAL before being sent via remote write, either via relabelling, due to being too old or unintentionally because of an unknown reference ID.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.droppedExemplarsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "exemplars_dropped_total",
		Help:        "Total number of exemplars which were dropped after being read from the WAL before being sent via remote write, either via relabelling, due to being too old or unintentionally because of an unknown reference ID.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.droppedHistogramsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "histograms_dropped_total",
		Help:        "Total number of histograms which were dropped after being read from the WAL before being sent via remote write, either via relabelling, due to being too old or unintentionally because of an unknown reference ID.",
		ConstLabels: constLabels,
	}, []string{"reason"})
	m.enqueueRetriesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "enqueue_retries_total",
		Help:        "Total number of times enqueue has failed because a shards queue was full.",
		ConstLabels: constLabels,
	})
	m.sentBatchDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace:                       namespace,
		Subsystem:                       subsystem,
		Name:                            "sent_batch_duration_seconds",
		Help:                            "Duration of send calls to the remote storage.",
		Buckets:                         append(prometheus.DefBuckets, 25, 60, 120, 300),
		ConstLabels:                     constLabels,
		NativeHistogramBucketFactor:     1.1,
		NativeHistogramMaxBucketNumber:  100,
		NativeHistogramMinResetDuration: 1 * time.Hour,
	})
	m.highestTimestamp = &maxTimestamp{
		Gauge: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "queue_highest_timestamp_seconds",
			Help:        "Highest timestamp that was enqueued, in seconds since epoch. Initialized to 0 when no data has been received yet.",
			ConstLabels: constLabels,
		}),
	}
	m.highestSentTimestamp = &maxTimestamp{
		Gauge: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace:   namespace,
			Subsystem:   subsystem,
			Name:        "queue_highest_sent_timestamp_seconds",
			Help:        "Highest timestamp sent by this queue, in seconds since epoch, including batches that failed with a non-recoverable error or were dropped by sample_age_limit. Initialized to 0 when no data has been sent yet.",
			ConstLabels: constLabels,
		}),
	}
	m.pendingSamples = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "samples_pending",
		Help:        "The number of samples pending in the queues shards to be sent to the remote storage.",
		ConstLabels: constLabels,
	})
	m.pendingExemplars = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "exemplars_pending",
		Help:        "The number of exemplars pending in the queues shards to be sent to the remote storage.",
		ConstLabels: constLabels,
	})
	m.pendingHistograms = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "histograms_pending",
		Help:        "The number of histograms pending in the queues shards to be sent to the remote storage.",
		ConstLabels: constLabels,
	})
	m.shardCapacity = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "shard_capacity",
		Help:        "The capacity of each shard of the queue used for parallel sending to the remote storage.",
		ConstLabels: constLabels,
	})
	m.numShards = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "shards",
		Help:        "The number of shards used for parallel sending to the remote storage.",
		ConstLabels: constLabels,
	})
	m.maxNumShards = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "shards_max",
		Help:        "The maximum number of shards that the queue is allowed to run.",
		ConstLabels: constLabels,
	})
	m.minNumShards = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "shards_min",
		Help:        "The minimum number of shards that the queue is allowed to run.",
		ConstLabels: constLabels,
	})
	m.desiredNumShards = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "shards_desired",
		Help:        "The number of shards that the queues shard calculation wants to run based on the rate of samples in vs. samples out.",
		ConstLabels: constLabels,
	})
	m.sentBytesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "bytes_total",
		Help:        "The total number of bytes of data sent by the queue after compression. For Remote Write 2.0, this includes metadata. Note that when exemplars over remote write is enabled the exemplars included in a remote write request count towards this metric.",
		ConstLabels: constLabels,
	})
	m.metadataBytesTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "metadata_bytes_total",
		Help:        "The total number of bytes of metadata sent by the queue after compression. Deprecated: This metric only applies to Remote Write 1.0.",
		ConstLabels: constLabels,
	})
	m.maxSamplesPerSend = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   namespace,
		Subsystem:   subsystem,
		Name:        "max_samples_per_send",
		Help:        "The maximum number of samples to be sent, in a single request, to the remote storage. Note that, when sending of exemplars over remote write is enabled, exemplars count towards this limit.",
		ConstLabels: constLabels,
	})

	return m
}

func (m *queueManagerMetrics) register(protoMsg remoteapi.WriteMessageType) {
	if m.reg != nil {
		m.reg.MustRegister(
			m.samplesTotal,
			m.exemplarsTotal,
			m.histogramsTotal,
			m.failedSamplesTotal,
			m.failedExemplarsTotal,
			m.failedHistogramsTotal,
			m.retriedSamplesTotal,
			m.retriedExemplarsTotal,
			m.retriedHistogramsTotal,
			m.droppedSamplesTotal,
			m.droppedExemplarsTotal,
			m.droppedHistogramsTotal,
			m.enqueueRetriesTotal,
			m.sentBatchDuration,
			m.highestTimestamp,
			m.highestSentTimestamp,
			m.pendingSamples,
			m.pendingExemplars,
			m.pendingHistograms,
			m.shardCapacity,
			m.numShards,
			m.maxNumShards,
			m.minNumShards,
			m.desiredNumShards,
			m.sentBytesTotal,
			m.maxSamplesPerSend,
		)
		if protoMsg == remoteapi.WriteV1MessageType {
			m.reg.MustRegister(
				m.metadataTotal,
				m.failedMetadataTotal,
				m.retriedMetadataTotal,
				m.metadataBytesTotal,
			)
		} else {
			m.reg.MustRegister(
				m.samplesMetadataTotal,
				m.histogramsMetadataTotal,
			)
		}
	}
}

func (m *queueManagerMetrics) unregister(protoMsg remoteapi.WriteMessageType) {
	if m.reg != nil {
		m.reg.Unregister(m.samplesTotal)
		m.reg.Unregister(m.exemplarsTotal)
		m.reg.Unregister(m.histogramsTotal)
		m.reg.Unregister(m.failedSamplesTotal)
		m.reg.Unregister(m.failedExemplarsTotal)
		m.reg.Unregister(m.failedHistogramsTotal)
		m.reg.Unregister(m.retriedSamplesTotal)
		m.reg.Unregister(m.retriedExemplarsTotal)
		m.reg.Unregister(m.retriedHistogramsTotal)
		m.reg.Unregister(m.droppedSamplesTotal)
		m.reg.Unregister(m.droppedExemplarsTotal)
		m.reg.Unregister(m.droppedHistogramsTotal)
		m.reg.Unregister(m.enqueueRetriesTotal)
		m.reg.Unregister(m.sentBatchDuration)
		m.reg.Unregister(m.highestTimestamp)
		m.reg.Unregister(m.highestSentTimestamp)
		m.reg.Unregister(m.pendingSamples)
		m.reg.Unregister(m.pendingExemplars)
		m.reg.Unregister(m.pendingHistograms)
		m.reg.Unregister(m.shardCapacity)
		m.reg.Unregister(m.numShards)
		m.reg.Unregister(m.maxNumShards)
		m.reg.Unregister(m.minNumShards)
		m.reg.Unregister(m.desiredNumShards)
		m.reg.Unregister(m.sentBytesTotal)
		m.reg.Unregister(m.maxSamplesPerSend)
		if protoMsg == remoteapi.WriteV1MessageType {
			m.reg.Unregister(m.metadataTotal)
			m.reg.Unregister(m.failedMetadataTotal)
			m.reg.Unregister(m.retriedMetadataTotal)
			m.reg.Unregister(m.metadataBytesTotal)
		} else {
			m.reg.Unregister(m.samplesMetadataTotal)
			m.reg.Unregister(m.histogramsMetadataTotal)
		}
	}
}

// WriteClient defines an interface for sending a batch of samples to an
// external timeseries database.
type WriteClient interface {
	// Store stores the given samples in the remote storage.
	Store(ctx context.Context, req []byte, retryAttempt int) (WriteResponseStats, error)
	// Name uniquely identifies the remote storage.
	Name() string
	// Endpoint is the remote read or write endpoint for the storage client.
	Endpoint() string
}

// QueueManager manages a queue of samples to be sent to the Storage
// indicated by the provided WriteClient. Implements writeTo interface
// used by WAL Watcher.
type QueueManager struct {
	lastSendTimestamp            atomic.Int64
	reshardDisableStartTimestamp atomic.Int64 // Time that reshard was disabled.
	reshardDisableEndTimestamp   atomic.Int64 // Time that reshard is disabled until.
	activeNHCBSeries             atomic.Int64

	logger                  *slog.Logger
	flushDeadline           time.Duration
	cfg                     config.QueueConfig
	mcfg                    config.MetadataConfig
	externalLabels          []labels.Label
	relabelConfigs          []*relabel.Config
	sendExemplars           bool
	sendNativeHistograms    bool
	enableTypeAndUnitLabels bool
	failedRequestLogging    bool
	convertNHCBToClassic    bool
	watcher                 *wlog.Watcher
	metadataWatcher         *MetadataWatcher

	clientMtx   sync.RWMutex
	storeClient WriteClient
	protoMsg    remoteapi.WriteMessageType
	mode        remoteapi.WriteMode
	compr       compression.Type

	shardByLabels   []string                        // Sorted, deduplicated label names for custom sharding; empty uses series ref.
	shardBucketSize int                             // Maximum series per label-group bucket before striping to a new bucket.
	shardKeyMtx     sync.RWMutex                    // Covers seriesShardKeys, shardGroups, and shardHashBuf.
	seriesShardKeys map[chunks.HeadSeriesRef]uint64 // Nil when shardByLabels is empty.
	shardGroups     map[uint64]shardGroup           // Nil when shardByLabels is empty; keyed by Labels.HashForLabels.
	shardHashBuf    []byte                          // Scratch space for Labels.HashForLabels.

	// Lock order when multiple mutexes are held: nhcbMtx -> seriesStore stripe mutex -> shardKeyMtx.
	series seriesStore

	nhcbMtx          sync.Mutex                           // Covers the NHCB fields and nhcbBuilder; never hold a seriesStore stripe lock while acquiring nhcbMtx.
	nhcbSeriesBounds map[chunks.HeadSeriesRef]*nhcbLayout // Layout of each converted NHCB series.
	nhcbLayouts      map[string]*nhcbLayout               // Keyed by the encoded bounds.
	nhcbLayoutKey    []byte                               // Scratch space for layout keys.
	nhcbCounts       []float64                            // Scratch space for bucket counts.
	nhcbBuilder      *labels.Builder

	shards      *shards
	numShards   int
	reshardChan chan int
	quit        chan struct{}
	wg          sync.WaitGroup

	dataIn, dataInExpanded, dataDropped, dataOut, dataOutDuration *ewmaRate

	metrics              *queueManagerMetrics
	interner             *pool
	highestRecvTimestamp *maxTimestamp
}

// NewQueueManager builds a new QueueManager and starts a new
// WAL watcher with queue manager as the WriteTo destination.
// The WAL watcher takes the dir parameter as the base directory
// for where the WAL shall be located. Note that the full path to
// the WAL directory will be constructed as <dir>/wal.
func NewQueueManager(
	metrics *queueManagerMetrics,
	watcherMetrics *wlog.WatcherMetrics,
	readerMetrics *wlog.LiveReaderMetrics,
	logger *slog.Logger,
	dir string,
	samplesIn *ewmaRate,
	cfg config.QueueConfig,
	mCfg config.MetadataConfig,
	externalLabels labels.Labels,
	relabelConfigs []*relabel.Config,
	client WriteClient,
	flushDeadline time.Duration,
	interner *pool,
	highestRecvTimestamp *maxTimestamp,
	sm ReadyScrapeManager,
	enableExemplarRemoteWrite bool,
	enableNativeHistogramRemoteWrite bool,
	enableTypeAndUnitLabels bool,
	protoMsg remoteapi.WriteMessageType,
	mode remoteapi.WriteMode,
	recordBuf *record.BuffersPool,
	failedRequestLogging bool,
	convertNHCBToClassic bool,
	startSegment int,
	enableSavepoint bool,
) *QueueManager {
	if logger == nil {
		logger = promslog.NewNopLogger()
	}

	// Copy externalLabels into a slice, which we need for processExternalLabels.
	extLabelsSlice := make([]labels.Label, 0, externalLabels.Len())
	externalLabels.Range(func(l labels.Label) {
		extLabelsSlice = append(extLabelsSlice, l)
	})

	var (
		shardByLabels   []string
		shardBucketSize int
		seriesShardKeys map[chunks.HeadSeriesRef]uint64
		shardGroups     map[uint64]shardGroup
	)
	if len(cfg.ShardByLabels) > 0 {
		shardByLabels = make([]string, len(cfg.ShardByLabels))
		for i, ln := range cfg.ShardByLabels {
			shardByLabels[i] = string(ln)
		}
		// Labels.HashForLabels requires label names to be sorted in ascending order.
		slices.Sort(shardByLabels)
		shardByLabels = slices.Compact(shardByLabels)
		shardBucketSize = cfg.MaxSamplesPerSend
		if shardBucketSize <= 0 {
			shardBucketSize = config.DefaultQueueConfig.MaxSamplesPerSend
		}
		seriesShardKeys = make(map[chunks.HeadSeriesRef]uint64)
		shardGroups = make(map[uint64]shardGroup)
	}

	logger = logger.With(remoteName, client.Name(), endpoint, client.Endpoint())
	t := &QueueManager{
		logger:                  logger,
		flushDeadline:           flushDeadline,
		cfg:                     cfg,
		mcfg:                    mCfg,
		externalLabels:          extLabelsSlice,
		relabelConfigs:          relabelConfigs,
		storeClient:             client,
		sendExemplars:           enableExemplarRemoteWrite,
		sendNativeHistograms:    enableNativeHistogramRemoteWrite,
		enableTypeAndUnitLabels: enableTypeAndUnitLabels,
		failedRequestLogging:    failedRequestLogging,
		shardByLabels:           shardByLabels,
		shardBucketSize:         shardBucketSize,

		seriesShardKeys:  seriesShardKeys,
		shardGroups:      shardGroups,
		nhcbSeriesBounds: make(map[chunks.HeadSeriesRef]*nhcbLayout),
		nhcbLayouts:      make(map[string]*nhcbLayout),
		nhcbBuilder:      labels.NewBuilder(labels.EmptyLabels()),

		numShards:   cfg.MinShards,
		reshardChan: make(chan int),
		quit:        make(chan struct{}),

		dataIn:          samplesIn,
		dataInExpanded:  newEWMARate(ewmaWeight, shardUpdateDuration),
		dataDropped:     newEWMARate(ewmaWeight, shardUpdateDuration),
		dataOut:         newEWMARate(ewmaWeight, shardUpdateDuration),
		dataOutDuration: newEWMARate(ewmaWeight, shardUpdateDuration),

		metrics:              metrics,
		interner:             interner,
		highestRecvTimestamp: highestRecvTimestamp,

		protoMsg: protoMsg,
		mode:     mode,
		compr:    compression.Snappy, // Hardcoded for now, but scaffolding exists for likely future use.

		convertNHCBToClassic: convertNHCBToClassic,
	}

	walMetadata := t.protoMsg != remoteapi.WriteV1MessageType

	t.watcher = wlog.NewWatcher(watcherMetrics, readerMetrics, logger, client.Name(), t, dir, enableExemplarRemoteWrite, enableNativeHistogramRemoteWrite || convertNHCBToClassic, walMetadata, recordBuf, startSegment, enableSavepoint)

	// The current MetadataWatcher implementation is mutually exclusive
	// with the new approach, which stores metadata as WAL records and
	// ships them alongside series. If both mechanisms are set, the new one
	// takes precedence by implicitly disabling the older one.
	if t.mcfg.Send && t.protoMsg != remoteapi.WriteV1MessageType {
		logger.Warn("'metadata_config.send' is ignored when using Remote Write 2.0; metadata is sent when --enable-feature=metadata-wal-records or --enable-feature=type-and-unit-labels is enabled")
		t.mcfg.Send = false
	}

	if t.mcfg.Send {
		t.metadataWatcher = NewMetadataWatcher(logger, sm, client.Name(), t, t.mcfg.SendInterval, flushDeadline)
	}
	t.shards = t.newShards()

	return t
}

// AppendWatcherMetadata sends metadata to the remote storage. Metadata is sent in batches, but is not parallelized.
// This is only used for the metadata_config.send setting and 1.x Remote Write.
func (t *QueueManager) AppendWatcherMetadata(ctx context.Context, metadata []scrape.MetricMetadata) {
	// no op for any newer proto format, which will cache metadata sent to it from the WAL watcher.
	if t.protoMsg != remoteapi.WriteV1MessageType {
		return
	}

	// 1.X will still get metadata in batches.
	mm := make([]prompb.MetricMetadata, 0, len(metadata))
	for _, entry := range metadata {
		mm = append(mm, prompb.MetricMetadata{
			MetricFamilyName: entry.MetricFamily,
			Help:             entry.Help,
			Type:             prompb.FromMetadataType(entry.Type),
			Unit:             entry.Unit,
		})
	}

	pBuf := proto.NewBuffer(nil)
	numSends := int(math.Ceil(float64(len(metadata)) / float64(t.mcfg.MaxSamplesPerSend)))
	for i := range numSends {
		last := min((i+1)*t.mcfg.MaxSamplesPerSend, len(metadata))
		err := t.sendMetadataWithBackoff(ctx, mm[i*t.mcfg.MaxSamplesPerSend:last], pBuf)
		if err != nil {
			t.metrics.failedMetadataTotal.Add(float64(last - (i * t.mcfg.MaxSamplesPerSend)))
			t.logger.Error("non-recoverable error while sending metadata", "count", last-(i*t.mcfg.MaxSamplesPerSend), "err", err)
		}
	}
}

func (t *QueueManager) sendMetadataWithBackoff(ctx context.Context, metadata []prompb.MetricMetadata, pBuf *proto.Buffer) error {
	// Build the WriteRequest with no samples (v1 flow).
	req, _, _, err := buildWriteRequest(nil, metadata, pBuf, nil, t.compr)
	if err != nil {
		return err
	}

	metadataCount := len(metadata)

	attemptStore := func(try int) error {
		cl := t.client()
		ctx, span := otel.Tracer("").Start(ctx, "Remote Metadata Send Batch")
		defer span.End()

		span.SetAttributes(
			attribute.Int("metadata", metadataCount),
			attribute.Int("try", try),
			attribute.String("remote_name", cl.Name()),
			attribute.String("remote_url", cl.Endpoint()),
		)
		// Attributes defined by OpenTelemetry semantic conventions.
		if try > 0 {
			span.SetAttributes(semconv.HTTPResendCount(try))
			t.metrics.retriedMetadataTotal.Add(float64(metadataCount))
		}

		begin := time.Now()
		// Ignoring WriteResponseStats, because there is nothing for metadata, since it's
		// embedded in v2 calls now, and we do v1 here.
		_, err := cl.Store(ctx, req, try)
		t.metrics.sentBatchDuration.Observe(time.Since(begin).Seconds())

		if err != nil {
			span.RecordError(err)
			return err
		}
		return nil
	}

	retry := func(_ retryReason) {
		t.metrics.retriedMetadataTotal.Add(float64(len(metadata)))
	}
	err = t.sendWriteRequestWithBackoff(ctx, attemptStore, retry)
	err = t.sendWriteRequestWithBackoff(ctx, attemptStore)
	if err != nil {
		return err
	}
	t.metrics.metadataTotal.Add(float64(len(metadata)))
	t.metrics.metadataBytesTotal.Add(float64(len(req)))
	return nil
}

func isSampleOld(baseTime time.Time, sampleAgeLimit time.Duration, ts int64) bool {
	if sampleAgeLimit == 0 {
		// If sampleAgeLimit is unset, then we never skip samples due to their age.
		return false
	}
	limitTs := baseTime.Add(-sampleAgeLimit)
	sampleTs := timestamp.Time(ts)
	return sampleTs.Before(limitTs)
}

// timeSeriesAgeChecker encapsulates the logic for checking if time series data is too old.
type timeSeriesAgeChecker struct {
	metrics        *queueManagerMetrics
	baseTime       time.Time
	sampleAgeLimit time.Duration
}

// checkAndRecordIfOld checks if a timestamp is too old and records the appropriate metric.
// Returns true if the data should be dropped.
func (c *timeSeriesAgeChecker) checkAndRecordIfOld(timestamp int64, dataType string) bool {
	if c.sampleAgeLimit == 0 {
		// If sampleAgeLimit is unset, then we never skip samples due to their age.
		return false
	}

	if !isSampleOld(c.baseTime, c.sampleAgeLimit, timestamp) {
		return false
	}

	// Record the drop in metrics.
	switch dataType {
	case "sample":
		c.metrics.droppedSamplesTotal.WithLabelValues(reasonTooOld).Inc()
	case "histogram":
		c.metrics.droppedHistogramsTotal.WithLabelValues(reasonTooOld).Inc()
	case "exemplar":
		c.metrics.droppedExemplarsTotal.WithLabelValues(reasonTooOld).Inc()
	}
	return true
}

func isTimeSeriesOldFilter(metrics *queueManagerMetrics, baseTime time.Time, sampleAgeLimit time.Duration) func(ts prompb.TimeSeries) bool {
	checker := &timeSeriesAgeChecker{
		metrics:        metrics,
		baseTime:       baseTime,
		sampleAgeLimit: sampleAgeLimit,
	}

	return func(ts prompb.TimeSeries) bool {
		// Only the first element should be set in the series, therefore we only check the first element.
		switch {
		case len(ts.Samples) > 0:
			return checker.checkAndRecordIfOld(ts.Samples[0].Timestamp, "sample")
		case len(ts.Histograms) > 0:
			return checker.checkAndRecordIfOld(ts.Histograms[0].Timestamp, "histogram")
		case len(ts.Exemplars) > 0:
			return checker.checkAndRecordIfOld(ts.Exemplars[0].Timestamp, "exemplar")
		default:
			return false
		}
	}
}

func isV2TimeSeriesOldFilter(metrics *queueManagerMetrics, baseTime time.Time, sampleAgeLimit time.Duration, mode remoteapi.WriteMode) func(ts *writev2.TimeSeries) bool {
	checker := &timeSeriesAgeChecker{
		metrics:        metrics,
		baseTime:       baseTime,
		sampleAgeLimit: sampleAgeLimit,
	}

	return func(ts *writev2.TimeSeries) bool {
		// Samples and histograms have at most one element per TimeSeries due to how populateV2TimeSeries builds the request; exemplars may be coalesced onto it.
		if len(ts.Samples) > 0 && checker.checkAndRecordIfOld(ts.Samples[0].Timestamp, "sample") {
			ts.Samples = ts.Samples[:0]
		}
		if len(ts.Histograms) > 0 && checker.checkAndRecordIfOld(ts.Histograms[0].Timestamp, "histogram") {
			ts.Histograms = ts.Histograms[:0]
		}
		if len(ts.Exemplars) > 0 {
			ts.Exemplars = slices.DeleteFunc(ts.Exemplars, func(e writev2.Exemplar) bool {
				return checker.checkAndRecordIfOld(e.Timestamp, "exemplar")
			})
		}

		if len(ts.Samples) > 0 || len(ts.Histograms) > 0 {
			return false
		}
		if len(ts.Exemplars) == 0 {
			return true
		}
		if mode == remoteapi.WriteModeNone {
			return false
		}

		if metrics != nil {
			metrics.droppedExemplarsTotal.WithLabelValues(reasonDetachedExemplarNotAllowed).Add(float64(len(ts.Exemplars)))
		}
		ts.Exemplars = ts.Exemplars[:0]
		return true
	}
}

// seriesMetricType returns the effective MetricType for a series from type-and-unit labels or cached WAL metadata.
func (t *QueueManager) seriesMetricType(lbls labels.Labels, meta unique.Handle[metadata.Metadata]) model.MetricType {
	if t.enableTypeAndUnitLabels {
		if mType := schema.NewMetadataFromLabels(lbls).Type; mType != model.MetricTypeUnknown {
			return mType
		}
	}
	if !metadata.IsZeroHandle(meta) {
		return meta.Value().Type
	}
	return model.MetricTypeUnknown
}

// shouldDropFloatSampleForMode checks whether a float sample violates the configured Remote-Write 2.0 mode.
func (t *QueueManager) shouldDropFloatSampleForMode(ref chunks.HeadSeriesRef, st int64, isStale bool, lbls labels.Labels, meta unique.Handle[metadata.Metadata]) bool {
	if t.mode != remoteapi.WriteModeStateless && t.mode != remoteapi.WriteModeStatelessST {
		return false
	}
	mType := t.seriesMetricType(lbls, meta)
	// NOTE(bwplotka): Separate scrape transactions log native histogram staleness markers to the WAL as float RefSample
	// records with StaleNaN before converting them in memory. Exempt isStale here so native histogram staleness markers
	// are not dropped. We accept that this also allows staleness markers for classic histograms; in practice we expect
	// this to be rare as users with classic histograms will notice their regular samples being dropped and should
	// either enable convert_classic_histograms_to_nhcb or drop them via write_relabel_configs.
	if !isStale && (mType == model.MetricTypeHistogram || mType == model.MetricTypeGaugeHistogram) {
		t.dataDropped.incr(1)
		t.metrics.droppedSamplesTotal.WithLabelValues(reasonClassicHistogramNotAllowed).Inc()
		t.logger.Debug("Dropped classic histogram float sample; remote_write mode requires structured native histograms; enable convert_classic_histograms_to_nhcb in scrape_config or drop the series via write_relabel_configs", "mode", t.mode, "ref", ref, "series", lbls, "type", mType)
		return true
	}
	// TODO(bwplotka): Consider inferring metric type from the metric name as recommended by
	// https://prometheus.io/docs/specs/prw/remote_write_spec_2_0/#stateless-mode.
	if writev2.FromMetadataType(mType) == writev2.Metadata_METRIC_TYPE_UNSPECIFIED {
		t.dataDropped.incr(1)
		t.metrics.droppedSamplesTotal.WithLabelValues(reasonMissingMetadataType).Inc()
		t.logger.Debug("Dropped sample with unknown metric type; remote_write mode does not allow untyped series; ensure the target exposes TYPE metadata, set __type__ via write_relabel_configs with --enable-feature=type-and-unit-labels, or drop the series via write_relabel_configs", "mode", t.mode, "ref", ref, "series", lbls, "type", mType)
		return true
	}
	// Staleness markers (isStale) are exempt from the start-timestamp check because scrape and recording rules emit StaleNaN with st=0.
	if t.mode == remoteapi.WriteModeStatelessST && st == 0 && !isStale {
		name := lbls.Get(model.MetricNameLabel)
		if mType == model.MetricTypeCounter || (mType == model.MetricTypeSummary && (strings.HasSuffix(name, "_sum") || strings.HasSuffix(name, "_count"))) {
			t.dataDropped.incr(1)
			t.metrics.droppedSamplesTotal.WithLabelValues(reasonMissingStartTimestamp).Inc()
			t.logger.Debug("Dropped sample without start timestamp; remote_write stateless-st mode requires start_timestamp for cumulative metrics; ensure the target exposes created timestamps, enable --enable-feature=st-synthesis, switch to stateless mode, or drop the series via write_relabel_configs", "mode", t.mode, "ref", ref, "series", lbls, "type", mType)
			return true
		}
	}
	return false
}

// shouldDropHistogramForMode checks whether a histogram sample violates the configured Remote-Write 2.0 mode.
// Staleness markers (isStale) are exempt from the start-timestamp check because staleness markers are emitted with st=0.
func (t *QueueManager) shouldDropHistogramForMode(ref chunks.HeadSeriesRef, st int64, isStale bool, lbls labels.Labels, meta unique.Handle[metadata.Metadata]) bool {
	if t.mode != remoteapi.WriteModeStateless && t.mode != remoteapi.WriteModeStatelessST {
		return false
	}
	mType := t.seriesMetricType(lbls, meta)
	// TODO(bwplotka): Consider inferring histogram or gaugehistogram type from the metric name or the native histogram's
	// counter reset hint (https://prometheus.io/docs/specs/native_histograms/#flavors) as recommended by
	// https://prometheus.io/docs/specs/prw/remote_write_spec_2_0/#stateless-mode.
	if mType != model.MetricTypeHistogram && mType != model.MetricTypeGaugeHistogram {
		t.dataDropped.incr(1)
		t.metrics.droppedHistogramsTotal.WithLabelValues(reasonMissingMetadataType).Inc()
		t.logger.Debug("Dropped histogram with missing or non-histogram metadata type; remote_write mode requires histogram or gaugehistogram metadata type; ensure the target exposes histogram TYPE metadata or set __type__ via write_relabel_configs with --enable-feature=type-and-unit-labels", "mode", t.mode, "ref", ref, "series", lbls, "type", mType)
		return true
	}
	if t.mode == remoteapi.WriteModeStatelessST && st == 0 && !isStale && mType == model.MetricTypeHistogram {
		t.dataDropped.incr(1)
		t.metrics.droppedHistogramsTotal.WithLabelValues(reasonMissingStartTimestamp).Inc()
		t.logger.Debug("Dropped histogram without start timestamp; remote_write stateless-st mode requires start_timestamp for cumulative histograms; ensure the target exposes created timestamps, enable --enable-feature=st-synthesis, switch to stateless mode, or drop the series via write_relabel_configs", "mode", t.mode, "ref", ref, "series", lbls, "type", mType)
		return true
	}
	return false
}

type shardedItem struct {
	shardKey uint64
	ts       timeSeries
}

type appendScratch struct {
	entries [lookupChunkSize]seriesEntry
	// usedEntries and usedItems track high-water marks written into entries and items
	// during a checkout so reset clears only touched slots before re-pooling.
	usedEntries int
	items       []shardedItem
	usedItems   int
	order       []int
	counts      []int
	offsets     []int
	cursors     []int
	timer       *time.Timer
}

// resetItems resets items to length zero while recording the high-water mark
// so reset clears every slot written during this checkout.
func (sc *appendScratch) resetItems() {
	sc.usedItems = max(sc.usedItems, len(sc.items))
	sc.items = sc.items[:0]
}

// reset clears only the entries and items slots written during this checkout.
func (sc *appendScratch) reset() {
	if sc.usedEntries > 0 {
		clear(sc.entries[:sc.usedEntries])
		sc.usedEntries = 0
	}
	if n := max(sc.usedItems, len(sc.items)); n > 0 {
		clear(sc.items[:n])
		sc.usedItems = 0
	}
	sc.items = sc.items[:0]
}

// release clears all written scratch slots and returns sc to appendScratchPool.
func (sc *appendScratch) release() {
	sc.reset()
	appendScratchPool.Put(sc)
}

func getAppendScratch() *appendScratch {
	return appendScratchPool.Get().(*appendScratch)
}

var (
	appendScratchPool = sync.Pool{
		New: func() any {
			return &appendScratch{
				items:   make([]shardedItem, 0, lookupChunkSize),
				order:   make([]int, lookupChunkSize),
				counts:  make([]int, 64),
				offsets: make([]int, 65),
				cursors: make([]int, 64),
			}
		},
	}
	lookupShardKeysPool = sync.Pool{
		New: func() any {
			return new([lookupChunkSize]uint64)
		},
	}
)

// dropCounts accumulates per-reason drops across a batch so metric label lookups
// and EWMA updates run once per chunk instead of per sample.
type dropCounts struct {
	tooOld           int
	nhcbNotSupported int
	dropped          int
	unintentional    int
}

func (t *QueueManager) flushDrops(metric *prometheus.CounterVec, c *dropCounts) {
	if c.tooOld > 0 {
		metric.WithLabelValues(reasonTooOld).Add(float64(c.tooOld))
		c.tooOld = 0
	}
	if c.nhcbNotSupported > 0 {
		metric.WithLabelValues(reasonNHCBNotSupported).Add(float64(c.nhcbNotSupported))
		c.nhcbNotSupported = 0
	}
	if droppedTotal := c.dropped + c.unintentional; droppedTotal > 0 {
		// Track dropped samples, exemplars, and histograms in the same EWMA for sharding calc.
		t.dataDropped.incr(int64(droppedTotal))
		if c.dropped > 0 {
			metric.WithLabelValues(reasonDroppedSeries).Add(float64(c.dropped))
			c.dropped = 0
		}
		if c.unintentional > 0 {
			metric.WithLabelValues(reasonUnintentionalDroppedSeries).Add(float64(c.unintentional))
			c.unintentional = 0
		}
	}
}

// Append queues a sample to be sent to the remote storage. Blocks until all samples are
// enqueued on their shards or a shutdown signal is received.
func (t *QueueManager) Append(samples []record.RefSample) bool {
	if len(samples) == 0 {
		return true
	}

	var (
		ageLimit  = time.Duration(t.cfg.SampleAgeLimit)
		checkAge  = ageLimit > 0
		limitTime time.Time
	)
	if checkAge {
		limitTime = time.Now().Add(-ageLimit)
	}

	sc := getAppendScratch()
	sc.usedEntries = min(len(samples), lookupChunkSize)
	defer sc.release()

	var shardKeys []uint64
	if t.seriesShardKeys != nil {
		shardKeysBuf := lookupShardKeysPool.Get().(*[lookupChunkSize]uint64)
		defer lookupShardKeysPool.Put(shardKeysBuf)
		shardKeys = shardKeysBuf[:]
	}

	var drops dropCounts

	for off := 0; off < len(samples); off += lookupChunkSize {
		chunk := samples[off:min(off+lookupChunkSize, len(samples))]
		t.series.lookupSamples(chunk, sc.entries[:len(chunk)], shardKeys, &t.shardKeyMtx, t.seriesShardKeys)

		sc.resetItems()
		var maxTS int64 = math.MinInt64
		checkNHCB := t.convertNHCBToClassic && t.activeNHCBSeries.Load() > 0

		for i, s := range chunk {
			if checkAge && timestamp.Time(s.T).Before(limitTime) {
				drops.tooOld++
				continue
			}
			entry := sc.entries[i]
			if entry.state != seriesStateActive {
				if entry.state == seriesStateDropped {
					drops.dropped++
				} else {
					t.logger.Info("Dropped sample for series that was not explicitly dropped via relabelling", "ref", s.Ref)
					drops.unintentional++
				}
				continue
			}
			// TODO(cstyan): Handle or at least log an error if no metadata is found.
			// See https://github.com/prometheus/prometheus/issues/14405
			lbls := entry.labels
			meta := entry.metadata
			shardKey := uint64(s.Ref)
			if shardKeys != nil {
				shardKey = shardKeys[i]
			}
			if checkNHCB {
				t.nhcbMtx.Lock()
				_, isTrackedNHCB := t.nhcbSeriesBounds[s.Ref]
				if isTrackedNHCB && len(sc.items) > 0 {
					t.nhcbMtx.Unlock()
					// Flush any preceding normal samples first so per-series ordering is preserved.
					t.flushDrops(t.metrics.droppedSamplesTotal, &drops)
					if !t.enqueueBatch(sc, tSample, maxTS, 5*time.Millisecond) {
						return false
					}
					sc.resetItems()
					maxTS = math.MinInt64
					t.nhcbMtx.Lock()
					_, isTrackedNHCB = t.nhcbSeriesBounds[s.Ref]
				}
				if isTrackedNHCB {
					t.flushDrops(t.metrics.droppedSamplesTotal, &drops)
					// A float sample for a converted NHCB series is either its stale marker or
					// a change of sample type. Both retire the classic series; a type change
					// also forwards the float, whose start time stays off the retired series.
					st := s.ST
					var replacement *timeSeries
					if !value.IsStaleNaN(s.V) {
						st = 0
						replacement = &timeSeries{seriesLabels: lbls, metadata: meta, startTimestamp: s.ST, timestamp: s.T, value: s.V, sType: tSample}
					}
					if !t.convertAndEnqueueNHCB(s.Ref, shardKey, st, s.T, nil, nil, true, lbls, meta, replacement) {
						return false
					}
					checkNHCB = t.activeNHCBSeries.Load() > 0
					continue
				}
				t.nhcbMtx.Unlock()
			}
			if t.mode != remoteapi.WriteModeNone && t.shouldDropFloatSampleForMode(s.Ref, s.ST, value.IsStaleNaN(s.V), lbls, meta) {
				continue
			}
			if s.T > maxTS {
				maxTS = s.T
			}
			sc.items = append(sc.items, shardedItem{
				shardKey: shardKey,
				ts: timeSeries{
					seriesLabels:   lbls,
					metadata:       meta,
					startTimestamp: s.ST,
					timestamp:      s.T,
					value:          s.V,
					sType:          tSample,
				},
			})
		}

		t.flushDrops(t.metrics.droppedSamplesTotal, &drops)
		if len(sc.items) > 0 {
			if !t.enqueueBatch(sc, tSample, maxTS, 5*time.Millisecond) {
				return false
			}
		}
	}
	return true
}

func (t *QueueManager) AppendExemplars(exemplars []record.RefExemplar) bool {
	if !t.sendExemplars || len(exemplars) == 0 {
		return true
	}
	currentTime := time.Now()
	sc := getAppendScratch()
	defer sc.release()

	var drops dropCounts
	var maxTS int64 = math.MinInt64

	for _, e := range exemplars {
		if isSampleOld(currentTime, time.Duration(t.cfg.SampleAgeLimit), e.T) {
			drops.tooOld++
			continue
		}
		entry, shardKey := t.series.lookupWithShardKey(e.Ref, &t.shardKeyMtx, t.seriesShardKeys)
		if entry.state != seriesStateActive {
			if entry.state == seriesStateDropped {
				drops.dropped++
			} else {
				t.logger.Info("Dropped exemplar for series that was not explicitly dropped via relabelling", "ref", e.Ref)
				drops.unintentional++
			}
			continue
		}
		lbls := entry.labels
		meta := entry.metadata
		if t.convertNHCBToClassic && t.activeNHCBSeries.Load() > 0 {
			t.nhcbMtx.Lock()
			if layout, ok := t.nhcbSeriesBounds[e.Ref]; ok {
				if baseName := lbls.Get(model.MetricNameLabel); baseName != "" {
					le := layout.le[len(layout.bounds)] // +Inf, for values above every bound.
					for i, b := range layout.bounds {
						if e.V <= b {
							le = layout.le[i]
							break
						}
					}
					t.nhcbBuilder.Reset(lbls)
					t.nhcbBuilder.Set(model.MetricNameLabel, baseName+"_bucket")
					t.nhcbBuilder.Set(model.BucketLabel, le)
					lbls = t.nhcbBuilder.Labels()
				}
			}
			t.nhcbMtx.Unlock()
		}
		if e.T > maxTS {
			maxTS = e.T
		}
		sc.items = append(sc.items, shardedItem{
			shardKey: shardKey,
			ts: timeSeries{
				seriesLabels:   lbls,
				metadata:       meta,
				timestamp:      e.T,
				value:          e.V,
				exemplarLabels: e.Labels,
				sType:          tExemplar,
			},
		})
	}

	t.flushDrops(t.metrics.droppedExemplarsTotal, &drops)
	if len(sc.items) > 0 {
		return t.enqueueBatch(sc, tExemplar, maxTS, time.Duration(t.cfg.MinBackoff))
	}
	return true
}

// nhcbLayout is a bucket layout shared by the NHCB series that use it.
type nhcbLayout struct {
	bounds []float64
	le     []string // Formatted bounds, followed by +Inf.
	key    string
	refs   int // Series sharing the layout.
}

// acquireNHCBLayout requires nhcbMtx and returns a new reference to the shared layout for bounds.
// Each reference must be released with releaseNHCBLayout.
func (t *QueueManager) acquireNHCBLayout(bounds []float64) *nhcbLayout {
	// The key is the bounds' exact bit patterns. Converting it inside the map index avoids an allocation.
	t.nhcbLayoutKey = t.nhcbLayoutKey[:0]
	for _, b := range bounds {
		t.nhcbLayoutKey = binary.LittleEndian.AppendUint64(t.nhcbLayoutKey, math.Float64bits(b))
	}
	layout, ok := t.nhcbLayouts[string(t.nhcbLayoutKey)]
	if !ok {
		// Copy the bounds, which belong to the caller's histogram.
		layout = &nhcbLayout{bounds: slices.Clone(bounds), le: make([]string, 0, len(bounds)+1), key: string(t.nhcbLayoutKey)}
		for _, b := range bounds {
			layout.le = append(layout.le, labels.FormatOpenMetricsFloat(b))
		}
		layout.le = append(layout.le, labels.FormatOpenMetricsFloat(math.Inf(1)))
		t.nhcbLayouts[layout.key] = layout
	}
	layout.refs++
	return layout
}

// releaseNHCBLayout requires nhcbMtx and drops a reference, forgetting the layout once unused.
func (t *QueueManager) releaseNHCBLayout(layout *nhcbLayout) {
	layout.refs--
	if layout.refs == 0 {
		delete(t.nhcbLayouts, layout.key)
	}
}

// convertAndEnqueueNHCB converts an NHCB histogram (using the already-relabeled seriesLabels)
// into classic _bucket, _count, and _sum samples while holding nhcbMtx, then enqueues them
// after releasing the lock. Caller must hold t.nhcbMtx on entry; this method unlocks it.
// A replacement follows the converted stale markers when changing sample type.
func (t *QueueManager) convertAndEnqueueNHCB(ref chunks.HeadSeriesRef, shardKey uint64, st, ts int64, nhcb any, customValues []float64, isStale bool, lbls labels.Labels, meta unique.Handle[metadata.Metadata], replacement *timeSeries) bool {
	prev, wasActive := t.nhcbSeriesBounds[ref]
	var prevBounds []float64
	if wasActive {
		prevBounds = prev.bounds
	}
	if nhcb == nil {
		customValues = prevBounds
		nhcb = &histogram.Histogram{
			Schema:       histogram.CustomBucketsSchema,
			CustomValues: prevBounds,
			Sum:          math.Float64frombits(value.StaleNaN),
		}
	}

	sameBounds := wasActive && slices.Equal(prevBounds, customValues)
	capacity := len(customValues) + 3
	if wasActive && !sameBounds {
		capacity += len(prevBounds)
	}
	if replacement != nil {
		capacity++
	}
	sc := getAppendScratch()
	defer sc.release()
	if cap(sc.items) < capacity {
		sc.items = make([]shardedItem, 0, capacity)
	}

	emit := func(bucketLabels labels.Labels, value float64) {
		sc.items = append(sc.items, shardedItem{
			shardKey: shardKey,
			ts: timeSeries{
				seriesLabels:   bucketLabels,
				metadata:       meta,
				startTimestamp: st,
				timestamp:      ts,
				value:          value,
				sType:          tSample,
			},
		})
	}
	baseName := lbls.Get(model.MetricNameLabel)
	var (
		count, sum float64
		err        error
	)
	if baseName == "" {
		err = errors.New("metric name label '__name__' is missing")
	} else {
		t.nhcbCounts, count, sum, err = histogram.ClassicBucketCounts(nhcb, t.nhcbCounts)
	}
	layout := prev
	if err == nil {
		if !sameBounds {
			layout = t.acquireNHCBLayout(customValues)
		}
		bucketName := baseName + "_bucket"
		for i, c := range t.nhcbCounts {
			t.nhcbBuilder.Reset(lbls)
			t.nhcbBuilder.Set(model.MetricNameLabel, bucketName)
			t.nhcbBuilder.Set(model.BucketLabel, layout.le[i])
			emit(t.nhcbBuilder.Labels(), c)
		}
		t.nhcbBuilder.Reset(lbls)
		t.nhcbBuilder.Set(model.MetricNameLabel, baseName+"_count")
		emit(t.nhcbBuilder.Labels(), count)
		t.nhcbBuilder.Reset(lbls)
		t.nhcbBuilder.Set(model.MetricNameLabel, baseName+"_sum")
		emit(t.nhcbBuilder.Labels(), sum)
	}
	if err == nil && wasActive && !sameBounds {
		staleVal := math.Float64frombits(value.StaleNaN)
		for i, prevBound := range prevBounds {
			if slices.Contains(customValues, prevBound) {
				continue
			}
			t.nhcbBuilder.Reset(lbls)
			t.nhcbBuilder.Set(model.MetricNameLabel, baseName+"_bucket")
			t.nhcbBuilder.Set(model.BucketLabel, prev.le[i])
			// Retired buckets get no start time; st belongs to the new layout.
			sc.items = append(sc.items, shardedItem{
				shardKey: shardKey,
				ts: timeSeries{
					seriesLabels:   t.nhcbBuilder.Labels(),
					metadata:       meta,
					startTimestamp: 0,
					timestamp:      ts,
					value:          staleVal,
					sType:          tSample,
				},
			})
		}
	}
	var replacementItem *shardedItem
	if err == nil {
		if isStale || t.series.lookup(ref).state != seriesStateActive {
			if !sameBounds {
				// A stale marker (or concurrently reset series) needed the new layout only for its labels.
				t.releaseNHCBLayout(layout)
			}
			if wasActive {
				t.releaseNHCBLayout(prev)
				delete(t.nhcbSeriesBounds, ref)
				t.activeNHCBSeries.Dec()
			}
		} else if !sameBounds {
			if wasActive {
				t.releaseNHCBLayout(prev)
			} else {
				t.activeNHCBSeries.Inc()
			}
			t.nhcbSeriesBounds[ref] = layout
		}
		if replacement != nil {
			if replacement.sType == tSample {
				sc.items = append(sc.items, shardedItem{shardKey: shardKey, ts: *replacement})
			} else {
				replacementItem = &shardedItem{shardKey: shardKey, ts: *replacement}
			}
		}
	}
	t.nhcbMtx.Unlock()
	if err != nil {
		t.logger.Error("Conversion error", "err", err)
		t.metrics.droppedHistogramsTotal.WithLabelValues(reasonNHCBConversionError).Inc()
		t.dataDropped.incr(1)
		return true
	}
	totalProduced := len(sc.items)
	if replacementItem != nil {
		totalProduced++
	}
	if totalProduced > 1 {
		// WriteStorage counts the incoming sample as a single item in dataIn;
		// account for the extra classic series produced by NHCB expansion here.
		t.dataInExpanded.incr(int64(totalProduced - 1))
	}
	if len(sc.items) > 0 {
		if !t.enqueueBatch(sc, tSample, ts, 5*time.Millisecond) {
			return false
		}
	}
	if replacementItem != nil {
		sc.resetItems()
		sc.items = append(sc.items, *replacementItem)
		if !t.enqueueBatch(sc, replacementItem.ts.sType, replacementItem.ts.timestamp, 5*time.Millisecond) {
			return false
		}
	}
	return true
}

func (t *QueueManager) AppendHistograms(histograms []record.RefHistogramSample) bool {
	if (!t.sendNativeHistograms && !t.convertNHCBToClassic) || len(histograms) == 0 {
		return true
	}
	currentTime := time.Now()
	sc := getAppendScratch()
	defer sc.release()

	var drops dropCounts
	var maxTS int64 = math.MinInt64

	for _, h := range histograms {
		isNHCB := h.H != nil && h.H.Schema == histogram.CustomBucketsSchema
		isStale := h.H != nil && value.IsStaleNaN(h.H.Sum)
		var isTrackedNHCB bool
		if t.convertNHCBToClassic && !isNHCB && t.activeNHCBSeries.Load() > 0 {
			t.nhcbMtx.Lock()
			_, isTrackedNHCB = t.nhcbSeriesBounds[h.Ref]
			t.nhcbMtx.Unlock()
		}
		convertNHCB := t.convertNHCBToClassic && (isNHCB || (isStale && isTrackedNHCB))
		transition := t.convertNHCBToClassic && isTrackedNHCB && !isNHCB && !isStale
		if !t.sendNativeHistograms && !convertNHCB && !transition {
			continue
		}
		if isSampleOld(currentTime, time.Duration(t.cfg.SampleAgeLimit), h.T) {
			drops.tooOld++
			continue
		}
		if !t.convertNHCBToClassic && t.protoMsg == remoteapi.WriteV1MessageType && isNHCB {
			// We cannot send native histograms with custom buckets (NHCB) via remote write v1.
			drops.nhcbNotSupported++
			t.logger.Warn("Dropped native histogram with custom buckets (NHCB) as remote write v1 does not support it", "ref", h.Ref)
			continue
		}
		entry, shardKey := t.series.lookupWithShardKey(h.Ref, &t.shardKeyMtx, t.seriesShardKeys)
		if entry.state != seriesStateActive {
			if entry.state == seriesStateDropped {
				drops.dropped++
			} else {
				t.logger.Info("Dropped histogram for series that was not explicitly dropped via relabelling", "ref", h.Ref)
				drops.unintentional++
			}
			continue
		}
		lbls := entry.labels
		meta := entry.metadata
		if transition || convertNHCB {
			t.flushDrops(t.metrics.droppedHistogramsTotal, &drops)
			if len(sc.items) > 0 {
				if !t.enqueueBatch(sc, tHistogram, maxTS, 5*time.Millisecond) {
					return false
				}
				sc.resetItems()
				maxTS = math.MinInt64
			}
			t.nhcbMtx.Lock()
			if !isNHCB {
				_, isTrackedNHCB = t.nhcbSeriesBounds[h.Ref]
				if !isTrackedNHCB {
					t.nhcbMtx.Unlock()
					if !t.sendNativeHistograms {
						continue
					}
				}
			}
			if isNHCB || isTrackedNHCB {
				if transition {
					var replacement *timeSeries
					if t.sendNativeHistograms {
						replacement = &timeSeries{seriesLabels: lbls, metadata: meta, startTimestamp: h.ST, timestamp: h.T, histogram: h.H, sType: tHistogram}
					}
					if !t.convertAndEnqueueNHCB(h.Ref, shardKey, 0, h.T, nil, nil, true, lbls, meta, replacement) {
						return false
					}
					continue
				}
				var nhcb any
				var customValues []float64
				if isNHCB {
					nhcb = h.H
					customValues = h.H.CustomValues
				}
				if !t.convertAndEnqueueNHCB(h.Ref, shardKey, h.ST, h.T, nhcb, customValues, isStale, lbls, meta, nil) {
					return false
				}
				continue
			}
		}
		if t.mode != remoteapi.WriteModeNone && t.shouldDropHistogramForMode(h.Ref, h.ST, isStale, lbls, meta) {
			continue
		}
		if h.T > maxTS {
			maxTS = h.T
		}
		sc.items = append(sc.items, shardedItem{
			shardKey: shardKey,
			ts: timeSeries{
				seriesLabels:   lbls,
				metadata:       meta,
				startTimestamp: h.ST,
				timestamp:      h.T,
				histogram:      h.H,
				sType:          tHistogram,
			},
		})
	}

	t.flushDrops(t.metrics.droppedHistogramsTotal, &drops)
	if len(sc.items) > 0 {
		return t.enqueueBatch(sc, tHistogram, maxTS, 5*time.Millisecond)
	}
	return true
}

func (t *QueueManager) AppendFloatHistograms(floatHistograms []record.RefFloatHistogramSample) bool {
	if (!t.sendNativeHistograms && !t.convertNHCBToClassic) || len(floatHistograms) == 0 {
		return true
	}
	currentTime := time.Now()
	sc := getAppendScratch()
	defer sc.release()

	var drops dropCounts
	var maxTS int64 = math.MinInt64

	for _, h := range floatHistograms {
		isNHCB := h.FH != nil && h.FH.Schema == histogram.CustomBucketsSchema
		isStale := h.FH != nil && value.IsStaleNaN(h.FH.Sum)
		var isTrackedNHCB bool
		if t.convertNHCBToClassic && !isNHCB && t.activeNHCBSeries.Load() > 0 {
			t.nhcbMtx.Lock()
			_, isTrackedNHCB = t.nhcbSeriesBounds[h.Ref]
			t.nhcbMtx.Unlock()
		}
		convertNHCB := t.convertNHCBToClassic && (isNHCB || (isStale && isTrackedNHCB))
		transition := t.convertNHCBToClassic && isTrackedNHCB && !isNHCB && !isStale
		if !t.sendNativeHistograms && !convertNHCB && !transition {
			continue
		}
		if isSampleOld(currentTime, time.Duration(t.cfg.SampleAgeLimit), h.T) {
			drops.tooOld++
			continue
		}
		if !t.convertNHCBToClassic && t.protoMsg == remoteapi.WriteV1MessageType && isNHCB {
			// We cannot send native histograms with custom buckets (NHCB) via remote write v1.
			drops.nhcbNotSupported++
			t.logger.Warn("Dropped float native histogram with custom buckets (NHCB) as remote write v1 does not support it", "ref", h.Ref)
			continue
		}
		entry, shardKey := t.series.lookupWithShardKey(h.Ref, &t.shardKeyMtx, t.seriesShardKeys)
		if entry.state != seriesStateActive {
			if entry.state == seriesStateDropped {
				drops.dropped++
			} else {
				t.logger.Info("Dropped histogram for series that was not explicitly dropped via relabelling", "ref", h.Ref)
				drops.unintentional++
			}
			continue
		}
		lbls := entry.labels
		meta := entry.metadata
		if transition || convertNHCB {
			t.flushDrops(t.metrics.droppedHistogramsTotal, &drops)
			if len(sc.items) > 0 {
				if !t.enqueueBatch(sc, tFloatHistogram, maxTS, 5*time.Millisecond) {
					return false
				}
				sc.resetItems()
				maxTS = math.MinInt64
			}
			t.nhcbMtx.Lock()
			if !isNHCB {
				_, isTrackedNHCB = t.nhcbSeriesBounds[h.Ref]
				if !isTrackedNHCB {
					t.nhcbMtx.Unlock()
					if !t.sendNativeHistograms {
						continue
					}
				}
			}
			if isNHCB || isTrackedNHCB {
				if transition {
					var replacement *timeSeries
					if t.sendNativeHistograms {
						replacement = &timeSeries{seriesLabels: lbls, metadata: meta, startTimestamp: h.ST, timestamp: h.T, floatHistogram: h.FH, sType: tFloatHistogram}
					}
					if !t.convertAndEnqueueNHCB(h.Ref, shardKey, 0, h.T, nil, nil, true, lbls, meta, replacement) {
						return false
					}
					continue
				}
				var nhcb any
				var customValues []float64
				if isNHCB {
					nhcb = h.FH
					customValues = h.FH.CustomValues
				}
				if !t.convertAndEnqueueNHCB(h.Ref, shardKey, h.ST, h.T, nhcb, customValues, isStale, lbls, meta, nil) {
					return false
				}
				continue
			}
		}
		if t.mode != remoteapi.WriteModeNone && t.shouldDropHistogramForMode(h.Ref, h.ST, isStale, lbls, meta) {
			continue
		}
		if h.T > maxTS {
			maxTS = h.T
		}
		sc.items = append(sc.items, shardedItem{
			shardKey: shardKey,
			ts: timeSeries{
				seriesLabels:   lbls,
				metadata:       meta,
				startTimestamp: h.ST,
				timestamp:      h.T,
				floatHistogram: h.FH,
				sType:          tFloatHistogram,
			},
		})
	}

	t.flushDrops(t.metrics.droppedHistogramsTotal, &drops)
	if len(sc.items) > 0 {
		return t.enqueueBatch(sc, tFloatHistogram, maxTS, 5*time.Millisecond)
	}
	return true
}

// Start the queue manager sending samples to the remote storage.
// Does not block.
func (t *QueueManager) Start() {
	// Register and initialise some metrics.
	t.metrics.register(t.protoMsg)
	t.metrics.shardCapacity.Set(float64(t.cfg.Capacity))
	t.metrics.maxNumShards.Set(float64(t.cfg.MaxShards))
	t.metrics.minNumShards.Set(float64(t.cfg.MinShards))
	t.metrics.desiredNumShards.Set(float64(t.cfg.MinShards))
	t.metrics.maxSamplesPerSend.Set(float64(t.cfg.MaxSamplesPerSend))

	t.shards.start(t.numShards)
	t.watcher.Start()
	if t.mcfg.Send {
		t.metadataWatcher.Start()
	}

	t.wg.Add(2)
	go t.updateShardsLoop()
	go t.reshardLoop()
}

// Stop stops sending samples to the remote storage and waits for pending
// sends to complete.
func (t *QueueManager) Stop() {
	t.logger.Info("Stopping remote storage...")
	defer t.logger.Info("Remote storage stopped.")

	close(t.quit)
	// Wait for all QueueManager routines to end before stopping shards, metadata watcher, and WAL watcher. This
	// is to ensure we don't end up executing a reshard and shards.stop() at the same time, which
	// causes a closed channel panic.
	t.wg.Wait()
	t.shards.stop()
	t.watcher.Stop()
	if t.mcfg.Send {
		t.metadataWatcher.Stop()
	}
	t.metrics.unregister(t.protoMsg)
}

// StoreSeries keeps track of which series we know about for lookups when sending samples to remote.
func (t *QueueManager) StoreSeries(series []record.RefSeries, index int) {
	var onKeep, onDelete func(chunks.HeadSeriesRef, labels.Labels)
	if t.seriesShardKeys != nil {
		onKeep = t.assignShardKey
		onDelete = t.deleteShardKey
	}
	t.series.storeSeries(series, index, t.externalLabels, t.relabelConfigs, onKeep, onDelete)
}

// assignShardKey caches the shard bucket for a newly kept series while holding
// its seriesStore stripe lock.
func (t *QueueManager) assignShardKey(ref chunks.HeadSeriesRef, lbls labels.Labels) {
	t.shardKeyMtx.Lock()
	// Keep an existing ref on its assigned shard bucket so repeated
	// StoreSeries calls cannot shift a live series mid-flight or
	// double-count group occupancy. Series matching none of
	// shardByLabels are omitted and fall back to uint64(ref) in shardKey.
	if _, ok := t.seriesShardKeys[ref]; !ok {
		if key, ok := t.computeShardKey(lbls); ok {
			t.seriesShardKeys[ref] = key
		}
	}
	t.shardKeyMtx.Unlock()
}

// deleteShardKey removes a reset series' cached shard bucket and updates group
// occupancy while holding its seriesStore stripe lock.
func (t *QueueManager) deleteShardKey(ref chunks.HeadSeriesRef, lbls labels.Labels) {
	t.shardKeyMtx.Lock()
	if shardKey, ok := t.seriesShardKeys[ref]; ok {
		t.releaseShardKey(lbls, shardKey)
		delete(t.seriesShardKeys, ref)
	}
	t.shardKeyMtx.Unlock()
}

// shardGroup tracks bounded bucket assignment for one label-hash group so
// groups larger than max_samples_per_send stripe across shards.
type shardGroup struct {
	bucketID uint64
	count    int // Series currently assigned to bucketID.
	active   int // Live series across all buckets of this group, for SeriesReset cleanup.
}

// computeShardKey assigns a bounded bucket ID for the configured shardByLabels
// on lbls. New groups start at the label hash so homogeneous targets slightly
// above shardBucketSize do not align their full and tail buckets on even/odd
// shards. Once a group fills shardBucketSize series (matching
// max_samples_per_send, where RW2 per-batch symbol tables already saturate),
// subsequent series roll over to g.bucketID+1 so large targets spread evenly
// across shards without losing per-batch locality or per-series ordering.
// Returns (0, false) when lbls matches none of shardByLabels so callers omit
// the map entry and fall back to uint64(ref).
// Caller must hold t.shardKeyMtx.
func (t *QueueManager) computeShardKey(lbls labels.Labels) (uint64, bool) {
	var h uint64
	h, t.shardHashBuf = lbls.HashForLabels(t.shardHashBuf, t.shardByLabels...)
	if len(t.shardHashBuf) == 0 {
		return 0, false
	}
	g, ok := t.shardGroups[h]
	if !ok {
		g.bucketID = h
	} else if g.count >= t.shardBucketSize {
		g.bucketID++
		g.count = 0
	}
	g.count++
	g.active++
	t.shardGroups[h] = g
	return g.bucketID, true
}

// releaseShardKey decrements group occupancy for an evicted series and removes
// empty groups so ephemeral label sets do not retain memory across checkpoints.
// Caller must hold t.shardKeyMtx.
func (t *QueueManager) releaseShardKey(lbls labels.Labels, shardKey uint64) {
	var h uint64
	h, t.shardHashBuf = lbls.HashForLabels(t.shardHashBuf, t.shardByLabels...)
	if len(t.shardHashBuf) == 0 {
		return
	}
	g, ok := t.shardGroups[h]
	if !ok {
		return
	}
	g.active--
	if shardKey == g.bucketID && g.count > 0 {
		g.count--
	}
	if g.active <= 0 {
		delete(t.shardGroups, h)
		return
	}
	t.shardGroups[h] = g
}

// shardKey returns the cached shard routing key for ref, or ref when custom
// label-based sharding is disabled or ref matched none of shardByLabels.
func (t *QueueManager) shardKey(ref chunks.HeadSeriesRef) uint64 {
	if t.seriesShardKeys == nil {
		return uint64(ref)
	}
	t.shardKeyMtx.RLock()
	key, ok := t.seriesShardKeys[ref]
	t.shardKeyMtx.RUnlock()
	if ok {
		return key
	}
	return uint64(ref)
}

// StoreMetadata keeps track of known series' metadata for lookups when sending samples to remote.
func (t *QueueManager) StoreMetadata(meta []record.RefMetadata) {
	if t.protoMsg == remoteapi.WriteV1MessageType {
		return
	}
	t.series.storeMetadata(meta)
}

// UpdateSeriesSegment updates the segment number held against the series,
// so we can trim older ones in SeriesReset.
func (t *QueueManager) UpdateSeriesSegment(series []record.RefSeries, index int) {
	t.series.updateSeriesSegment(series, index)
}

// SeriesReset is used when reading a checkpoint. WAL Watcher should have
// stored series records with the checkpoints index number, so we can now
// delete any ref ID's lower than that # from the series store.
func (t *QueueManager) SeriesReset(index int) {
	var onDelete func(chunks.HeadSeriesRef, labels.Labels)
	if t.seriesShardKeys != nil {
		onDelete = t.deleteShardKey
	}
	t.series.reset(index, onDelete)
	if !t.convertNHCBToClassic {
		return
	}
	// Always serialize with nhcbMtx when NHCB conversion is enabled so a concurrent
	// 0-to-1 activation cannot insert an already-evicted ref after reading activeNHCBSeries == 0.
	t.nhcbMtx.Lock()
	for k, layout := range t.nhcbSeriesBounds {
		if t.series.lookup(k).state != seriesStateActive {
			t.releaseNHCBLayout(layout)
			delete(t.nhcbSeriesBounds, k)
			t.activeNHCBSeries.Dec()
		}
	}
	t.nhcbMtx.Unlock()
}

// SetClient updates the client used by a queue. Used when only client specific
// fields are updated to avoid restarting the queue.
func (t *QueueManager) SetClient(c WriteClient) {
	t.clientMtx.Lock()
	t.storeClient = c
	t.clientMtx.Unlock()
}

func (t *QueueManager) client() WriteClient {
	t.clientMtx.RLock()
	defer t.clientMtx.RUnlock()
	return t.storeClient
}

// processExternalLabels merges externalLabels into b. If b contains
// a label in externalLabels, the value in b wins.
func processExternalLabels(b *labels.Builder, externalLabels []labels.Label) {
	for _, el := range externalLabels {
		if b.Get(el.Name) == "" {
			b.Set(el.Name, el.Value)
		}
	}
}

func (t *QueueManager) updateShardsLoop() {
	defer t.wg.Done()

	ticker := time.NewTicker(shardUpdateDuration)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			desiredShards := t.calculateDesiredShards()
			if !t.shouldReshard(desiredShards) {
				continue
			}
			// Resharding can take some time, and we want this loop
			// to stay close to shardUpdateDuration.
			select {
			case t.reshardChan <- desiredShards:
				t.logger.Info("Remote storage resharding", "from", t.numShards, "to", desiredShards)
				t.numShards = desiredShards
			default:
				t.logger.Info("Currently resharding, skipping.")
			}
		case <-t.quit:
			return
		}
	}
}

// shouldReshard returns whether resharding should occur.
func (t *QueueManager) shouldReshard(desiredShards int) bool {
	if desiredShards == t.numShards {
		return false
	}
	// We shouldn't reshard if Prometheus hasn't been able to send
	// since the last time it checked if it should reshard.
	minSendTimestamp := time.Now().Add(-1 * shardUpdateDuration).Unix()
	lsts := t.lastSendTimestamp.Load()
	if lsts < minSendTimestamp {
		t.logger.Warn("Skipping resharding, last successful send was beyond threshold", "lastSendTimestamp", lsts, "minSendTimestamp", minSendTimestamp)
		return false
	}
	if disableTimestamp := t.reshardDisableEndTimestamp.Load(); time.Now().Unix() < disableTimestamp {
		disabledAt := time.Unix(t.reshardDisableStartTimestamp.Load(), 0)
		disabledFor := time.Until(time.Unix(disableTimestamp, 0))

		t.logger.Warn("Skipping resharding, resharding is disabled while waiting for recoverable errors", "disabled_at", disabledAt, "disabled_for", disabledFor)
		return false
	}
	return true
}

// calculateDesiredShards returns the number of desired shards, which will be
// the current QueueManager.numShards if resharding should not occur for reasons
// outlined in this functions implementation. It is up to the caller to reshard, or not,
// based on the return value.
func (t *QueueManager) calculateDesiredShards() int {
	t.dataOut.tick()
	t.dataDropped.tick()
	t.dataOutDuration.tick()
	t.dataInExpanded.tick()

	// We use the number of incoming samples as a prediction of how much work we
	// will need to do next iteration.  We add to this any pending samples
	// (received - send) so we can catch up with any backlog. We use the average
	// outgoing batch latency to work out how many shards we need.
	var (
		dataInRate      = t.dataIn.rate() + t.dataInExpanded.rate()
		dataOutRate     = t.dataOut.rate()
		dataKeptRatio   = dataOutRate / (t.dataDropped.rate() + dataOutRate)
		dataOutDuration = t.dataOutDuration.rate() / float64(time.Second)
		dataPendingRate = dataInRate*dataKeptRatio - dataOutRate
		highestSent     = t.metrics.highestSentTimestamp.Get()
		highestRecv     = t.highestRecvTimestamp.Get()
		delay           = max(highestRecv-highestSent, 0) // Delay must never be negative.
		dataPending     = delay * dataInRate * dataKeptRatio
	)

	if dataOutRate <= 0 {
		return t.numShards
	}

	var (
		// When behind we will try to catch up on 5% of samples per second.
		backlogCatchup = 0.05 * dataPending
		// Calculate Time to send one sample, averaged across all sends done this tick.
		timePerSample = dataOutDuration / dataOutRate
		desiredShards = timePerSample * (dataInRate*dataKeptRatio + backlogCatchup)
	)
	t.metrics.desiredNumShards.Set(desiredShards)
	t.logger.Debug(
		"QueueManager.calculateDesiredShards",
		"dataInRate", dataInRate,
		"dataOutRate", dataOutRate,
		"dataKeptRatio", dataKeptRatio,
		"dataPendingRate", dataPendingRate,
		"dataPending", dataPending,
		"dataOutDuration", dataOutDuration,
		"timePerSample", timePerSample,
		"desiredShards", desiredShards,
		"highestSent", highestSent,
		"highestRecv", highestRecv,
	)

	// Changes in the number of shards must be greater than shardToleranceFraction.
	var (
		lowerBound = float64(t.numShards) * (1. - shardToleranceFraction)
		upperBound = float64(t.numShards) * (1. + shardToleranceFraction)
	)
	t.logger.Debug("QueueManager.updateShardsLoop",
		"lowerBound", lowerBound, "desiredShards", desiredShards, "upperBound", upperBound)

	desiredShards = math.Ceil(desiredShards) // Round up to be on the safe side.
	if lowerBound <= desiredShards && desiredShards <= upperBound {
		return t.numShards
	}

	numShards := int(desiredShards)
	// Do not downshard if we are more than ten seconds back.
	if numShards < t.numShards && delay > 10.0 {
		t.logger.Debug("Not downsharding due to being too far behind")
		return t.numShards
	}

	switch {
	case numShards > t.cfg.MaxShards:
		numShards = t.cfg.MaxShards
	case numShards < t.cfg.MinShards:
		numShards = t.cfg.MinShards
	}
	return numShards
}

func (t *QueueManager) reshardLoop() {
	defer t.wg.Done()

	for {
		select {
		case numShards := <-t.reshardChan:
			// We start the newShards after we have stopped (the therefore completely
			// flushed) the oldShards, to guarantee we only every deliver samples in
			// order.
			t.shards.stop()
			t.shards.start(numShards)
		case <-t.quit:
			return
		}
	}
}

func (t *QueueManager) newShards() *shards {
	s := &shards{
		qm:   t,
		done: make(chan struct{}),
	}
	return s
}

type shards struct {
	mtx sync.RWMutex // With the WAL, this is never actually contended.

	qm     *QueueManager
	queues []*queue
	// So we can accurately track how many of each are lost during shard shutdowns.
	enqueuedSamples    atomic.Int64
	enqueuedExemplars  atomic.Int64
	enqueuedHistograms atomic.Int64

	// Emulate a wait group with a channel and an atomic int, as you
	// cannot select on a wait group.
	done    chan struct{}
	running atomic.Int32

	// Soft shutdown context will prevent new enqueues and deadlocks.
	softShutdown chan struct{}

	// Hard shutdown context is used to terminate outgoing HTTP connections
	// after giving them a chance to terminate.
	hardShutdown                    context.CancelFunc
	samplesDroppedOnHardShutdown    atomic.Uint32
	exemplarsDroppedOnHardShutdown  atomic.Uint32
	histogramsDroppedOnHardShutdown atomic.Uint32
	metadataDroppedOnHardShutdown   atomic.Uint32
}

// start the shards; must be called before any call to enqueue.
func (s *shards) start(n int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()

	s.qm.metrics.pendingSamples.Set(0)
	s.qm.metrics.numShards.Set(float64(n))

	newQueues := make([]*queue, n)
	for i := range n {
		newQueues[i] = newQueue(s.qm.cfg.MaxSamplesPerSend, s.qm.cfg.Capacity)
	}

	s.queues = newQueues

	var hardShutdownCtx context.Context
	hardShutdownCtx, s.hardShutdown = context.WithCancel(context.Background())
	s.softShutdown = make(chan struct{})
	s.running.Store(int32(n))
	s.done = make(chan struct{})
	s.enqueuedSamples.Store(0)
	s.enqueuedExemplars.Store(0)
	s.enqueuedHistograms.Store(0)
	s.samplesDroppedOnHardShutdown.Store(0)
	s.exemplarsDroppedOnHardShutdown.Store(0)
	s.histogramsDroppedOnHardShutdown.Store(0)
	s.metadataDroppedOnHardShutdown.Store(0)
	for i := range n {
		go s.runShard(hardShutdownCtx, i, newQueues[i])
	}
}

// stop the shards; subsequent call to enqueue will return false.
func (s *shards) stop() {
	// Attempt a clean shutdown, but only wait flushDeadline for all the shards
	// to cleanly exit. As we're doing RPCs, enqueue can block indefinitely.
	// We must be able so call stop concurrently, hence we can only take the
	// RLock here.
	s.mtx.RLock()
	close(s.softShutdown)
	s.mtx.RUnlock()

	// Enqueue should now be unblocked, so we can take the write lock.  This
	// also ensures we don't race with writes to the queues, and get a panic:
	// send on closed channel.
	s.mtx.Lock()
	defer s.mtx.Unlock()
	for _, queue := range s.queues {
		go queue.FlushAndShutdown(s.done)
	}
	select {
	case <-s.done:
		return
	case <-time.After(s.qm.flushDeadline):
	}

	// Force an unclean shutdown.
	s.hardShutdown()
	<-s.done

	// Log error for any dropped samples, exemplars, or histograms.
	logDroppedError := func(t string, counter atomic.Uint32) {
		if dropped := counter.Load(); dropped > 0 {
			s.qm.logger.Error(fmt.Sprintf("Failed to flush all %s on shutdown", t), "count", dropped)
		}
	}
	logDroppedError("samples", s.samplesDroppedOnHardShutdown)
	logDroppedError("exemplars", s.exemplarsDroppedOnHardShutdown)
	logDroppedError("histograms", s.histogramsDroppedOnHardShutdown)
}

// enqueueBatch enqueues sc.items into their target shards, batching RWMutex, per-shard
// batchMtx, and pending/timestamp metric updates across the slice. When a shard's queue is
// full, it waits on that queue's drained notification channel rather than sleeping blindly.
func (t *QueueManager) enqueueBatch(sc *appendScratch, sType seriesType, maxTS int64, initBackoff time.Duration) bool {
	backoff := model.Duration(initBackoff)
	timerActive := false
	defer func() {
		if timerActive && !sc.timer.Stop() {
			select {
			case <-sc.timer.C:
			default:
			}
		}
	}()

	for len(sc.items) > 0 {
		select {
		case <-t.quit:
			return false
		default:
		}

		blockedQueue, softShutdown := t.shards.tryEnqueueBatch(sc, sType, maxTS)
		if len(sc.items) == 0 {
			return true
		}

		t.metrics.enqueueRetriesTotal.Inc()
		if backoff > t.cfg.MaxBackoff {
			backoff = t.cfg.MaxBackoff
		}
		if sc.timer == nil {
			sc.timer = time.NewTimer(time.Duration(backoff))
		} else {
			if !sc.timer.Stop() {
				select {
				case <-sc.timer.C:
				default:
				}
			}
			sc.timer.Reset(time.Duration(backoff))
		}
		timerActive = true

		if blockedQueue != nil {
			select {
			case <-t.quit:
				return false
			case <-blockedQueue.drained:
				// A batch was consumed from the full shard; retry immediately without increasing backoff.
				continue
			case <-softShutdown:
				// Shards are resharding or stopping; wait for timer so reshardLoop can swap queues.
				select {
				case <-t.quit:
					return false
				case <-sc.timer.C:
				}
			case <-sc.timer.C:
			}
		} else {
			// softShutdown was closed before any queue blocked; wait briefly for reshard or quit.
			select {
			case <-t.quit:
				return false
			case <-sc.timer.C:
			}
		}
		backoff = min(backoff*2, t.cfg.MaxBackoff)
	}
	return true
}

// tryEnqueueBatch attempts to enqueue sc.items under a single RLock and leaves any
// unaccepted items compacted in sc.items.
func (s *shards) tryEnqueueBatch(sc *appendScratch, sType seriesType, maxTS int64) (*queue, <-chan struct{}) {
	s.mtx.RLock()
	softShutdown := s.softShutdown
	select {
	case <-softShutdown:
		s.mtx.RUnlock()
		return nil, softShutdown
	default:
	}

	nQueues := len(s.queues)
	items := sc.items
	sc.usedItems = max(sc.usedItems, len(items))

	var (
		totalAccepted int
		blockedQueue  *queue
		acceptedMaxTS int64 = math.MinInt64
	)

	if nQueues == 1 {
		accepted := s.queues[0].appendShardedItems(items)
		totalAccepted = accepted
		if accepted == len(items) {
			acceptedMaxTS = maxTS
			sc.items = items[:0]
		} else {
			blockedQueue = s.queues[0]
			for i := range accepted {
				if items[i].ts.timestamp > acceptedMaxTS {
					acceptedMaxTS = items[i].ts.timestamp
				}
			}
			n := copy(items, items[accepted:])
			sc.items = items[:n]
		}
	} else {
		if cap(sc.order) < len(items) {
			sc.order = make([]int, len(items))
		} else {
			sc.order = sc.order[:len(items)]
		}
		if cap(sc.counts) < nQueues {
			sc.counts = make([]int, nQueues)
			sc.offsets = make([]int, nQueues+1)
			sc.cursors = make([]int, nQueues)
		} else {
			sc.counts = sc.counts[:nQueues]
			sc.offsets = sc.offsets[:nQueues+1]
			sc.cursors = sc.cursors[:nQueues]
			clear(sc.counts)
		}

		nQueuesU64 := uint64(nQueues)
		for i := range items {
			sc.counts[items[i].shardKey%nQueuesU64]++
		}
		sc.offsets[0] = 0
		for sh := range nQueues {
			sc.offsets[sh+1] = sc.offsets[sh] + sc.counts[sh]
		}
		copy(sc.cursors, sc.offsets[:nQueues])
		for i := range items {
			sh := int(items[i].shardKey % nQueuesU64)
			pos := sc.cursors[sh]
			sc.order[pos] = i
			sc.cursors[sh] = pos + 1
		}

		for sh := range nQueues {
			start, end := sc.offsets[sh], sc.offsets[sh+1]
			if start == end {
				continue
			}
			accepted := s.queues[sh].appendIndexed(items, sc.order[start:end])
			sc.cursors[sh] = accepted
			totalAccepted += accepted
			if accepted < end-start && blockedQueue == nil {
				blockedQueue = s.queues[sh]
			}
		}

		if totalAccepted == len(items) {
			acceptedMaxTS = maxTS
			sc.items = items[:0]
		} else {
			rem := 0
			for i := range items {
				sh := int(items[i].shardKey % nQueuesU64)
				if sc.cursors[sh] > 0 {
					sc.cursors[sh]--
					if items[i].ts.timestamp > acceptedMaxTS {
						acceptedMaxTS = items[i].ts.timestamp
					}
					continue
				}
				items[rem] = items[i]
				rem++
			}
			sc.items = items[:rem]
		}
	}

	if totalAccepted > 0 {
		switch sType {
		case tSample:
			s.qm.metrics.pendingSamples.Add(float64(totalAccepted))
			s.enqueuedSamples.Add(int64(totalAccepted))
		case tExemplar:
			s.qm.metrics.pendingExemplars.Add(float64(totalAccepted))
			s.enqueuedExemplars.Add(int64(totalAccepted))
		case tHistogram, tFloatHistogram:
			s.qm.metrics.pendingHistograms.Add(float64(totalAccepted))
			s.enqueuedHistograms.Add(int64(totalAccepted))
		}
		if acceptedMaxTS != math.MinInt64 {
			s.qm.metrics.highestTimestamp.Set(float64(acceptedMaxTS / 1000))
		}
	}

	s.mtx.RUnlock()
	return blockedQueue, softShutdown
}

type queue struct {
	// batchMtx covers operations appending to or publishing the partial batch.
	batchMtx   sync.Mutex
	batch      []timeSeries
	batchQueue chan []timeSeries
	// drained signals blocked producers when a batch has been consumed from batchQueue.
	drained chan struct{}

	// Since we know there are a limited number of batches out, using a stack
	// is easy and safe so a sync.Pool is not necessary.
	// poolMtx covers adding and removing batches from the batchPool.
	poolMtx   sync.Mutex
	batchPool [][]timeSeries
}

type timeSeries struct {
	seriesLabels              labels.Labels
	value                     float64
	histogram                 *histogram.Histogram
	floatHistogram            *histogram.FloatHistogram
	metadata                  unique.Handle[metadata.Metadata]
	startTimestamp, timestamp int64
	exemplarLabels            labels.Labels
	// The type of series: sample, exemplar, or histogram.
	sType seriesType
}

type seriesType uint8

const (
	tSample seriesType = iota
	tExemplar
	tHistogram
	tFloatHistogram
	tMetadata
)

func newQueue(batchSize, capacity int) *queue {
	batches := capacity / batchSize
	// Always create a buffered channel even if capacity is configured to be
	// less than max_samples_per_send.
	if batches == 0 {
		batches = 1
	}
	return &queue{
		batch:      make([]timeSeries, 0, batchSize),
		batchQueue: make(chan []timeSeries, batches),
		drained:    make(chan struct{}, 1),
		// batchPool should have capacity for everything in the channel + 1 for
		// the batch being processed.
		batchPool: make([][]timeSeries, 0, batches+1),
	}
}

func (q *queue) flushFullBatchLocked() bool {
	for {
		select {
		case q.batchQueue <- q.batch:
			q.batch = q.newBatch(cap(q.batch))
			return true
		default:
			// Clear any stale drain notification before unlocking so a blocked caller
			// waits for the next batch consumed by runShard. If a drain signal was
			// present, a slot in batchQueue may have opened after the send check above,
			// so retry sending once more before giving up.
			select {
			case <-q.drained:
				continue
			default:
			}
			// Remove the last sample we just appended so q.batch stays below capacity
			// and will trigger a flush when retried.
			q.batch = q.batch[:len(q.batch)-1]
			return false
		}
	}
}

// appendShardedItems appends as many items from src as fit into q without blocking,
// returning the number of items accepted.
func (q *queue) appendShardedItems(src []shardedItem) int {
	q.batchMtx.Lock()
	batchCap := cap(q.batch)
	for i := range src {
		q.batch = append(q.batch, src[i].ts)
		if len(q.batch) == batchCap && !q.flushFullBatchLocked() {
			q.batchMtx.Unlock()
			return i
		}
	}
	q.batchMtx.Unlock()
	return len(src)
}

// appendIndexed appends items[indices[0..]] directly into q.batch under a single lock,
// avoiding an intermediate copy of the 80-byte timeSeries struct.
func (q *queue) appendIndexed(items []shardedItem, indices []int) int {
	q.batchMtx.Lock()
	batchCap := cap(q.batch)
	for i, idx := range indices {
		// TODO(cstyan): Check if metadata now means we've reduced the total # of samples
		// we can batch together here, and if so find a way to not include metadata
		// in the batch size calculation.
		// See https://github.com/prometheus/prometheus/issues/14405
		q.batch = append(q.batch, items[idx].ts)
		if len(q.batch) == batchCap && !q.flushFullBatchLocked() {
			q.batchMtx.Unlock()
			return i
		}
	}
	q.batchMtx.Unlock()
	return len(indices)
}

func (q *queue) notifyDrained() {
	select {
	case q.drained <- struct{}{}:
	default:
	}
}

func (q *queue) Chan() <-chan []timeSeries {
	return q.batchQueue
}

// Batch returns the current batch and allocates a new batch.
func (q *queue) Batch() []timeSeries {
	q.batchMtx.Lock()
	defer q.batchMtx.Unlock()
	select {
	case batch := <-q.batchQueue:
		q.notifyDrained()
		return batch
	default:
		batch := q.batch
		q.batch = q.newBatch(cap(batch))
		return batch
	}
}

// ReturnForReuse adds the batch buffer back to the internal pool.
func (q *queue) ReturnForReuse(batch []timeSeries) {
	q.poolMtx.Lock()
	if len(q.batchPool) < cap(q.batchPool) {
		q.batchPool = append(q.batchPool, batch[:0])
	}
	q.poolMtx.Unlock()
}

// FlushAndShutdown stops the queue and flushes any samples. No appends can be
// made after this is called.
func (q *queue) FlushAndShutdown(done <-chan struct{}) {
loop:
	for q.tryEnqueueingBatch(done) {
		select {
		case <-done:
			break loop
		case <-q.drained:
		case <-time.After(time.Second):
		}
	}

	q.batchMtx.Lock()
	defer q.batchMtx.Unlock()
	q.batch = nil
	close(q.batchQueue)
}

// tryEnqueueingBatch tries to send a batch if necessary. If sending needs to
// be retried it will return true.
func (q *queue) tryEnqueueingBatch(done <-chan struct{}) bool {
	q.batchMtx.Lock()
	defer q.batchMtx.Unlock()
	if len(q.batch) == 0 {
		return false
	}

	for {
		select {
		case q.batchQueue <- q.batch:
			return false
		case <-done:
			// The shard has been hard shut down, so no more samples can be sent.
			// No need to try again as we will drop everything left in the queue.
			return false
		default:
			select {
			case <-q.drained:
				continue
			default:
			}
			// The batchQueue is full, so we need to try again later.
			return true
		}
	}
}

func (q *queue) newBatch(capacity int) []timeSeries {
	q.poolMtx.Lock()
	batches := len(q.batchPool)
	if batches > 0 {
		batch := q.batchPool[batches-1]
		q.batchPool = q.batchPool[:batches-1]
		q.poolMtx.Unlock()
		return batch
	}
	q.poolMtx.Unlock()
	return make([]timeSeries, 0, capacity)
}

func (s *shards) runShard(ctx context.Context, shardID int, queue *queue) {
	defer func() {
		if s.running.Dec() == 0 {
			close(s.done)
		}
	}()

	shardNum := strconv.Itoa(shardID)

	// Send batches of at most MaxSamplesPerSend samples to the remote storage.
	// If we have fewer samples than that, flush them out after a deadline anyways.
	var (
		maxCount = s.qm.cfg.MaxSamplesPerSend

		pBuf          *proto.Buffer
		pBufRaw       []byte
		encBuf        = compression.NewSyncEncodeBuffer()
		symbolTable   writev2.SymbolsTable
		pendingData   []prompb.TimeSeries
		pendingDataV2 []writev2.TimeSeries
	)
	// TODO(@tpaschalis) Should we also raise the max if we have WAL metadata?
	if s.qm.sendExemplars {
		maxCount += int(float64(maxCount) * 0.1)
	}

	// TODO: Dry all of this, we should make an interface/generic for the timeseries type.
	batchQueue := queue.Chan()
	switch s.qm.protoMsg {
	case remoteapi.WriteV1MessageType:
		pBuf = proto.NewBuffer(nil)
		pendingData = make([]prompb.TimeSeries, maxCount)
		samplesBacking := make([]prompb.Sample, maxCount)
		var exemplarsBacking []prompb.Exemplar
		if s.qm.sendExemplars {
			exemplarsBacking = make([]prompb.Exemplar, maxCount)
		}
		for i := range pendingData {
			pendingData[i].Samples = samplesBacking[i : i : i+1]
			if s.qm.sendExemplars {
				pendingData[i].Exemplars = exemplarsBacking[i : i : i+1]
			}
		}
	case remoteapi.WriteV2MessageType:
		symbolTable = writev2.NewSymbolTable()
		pendingDataV2 = make([]writev2.TimeSeries, maxCount)
		samplesBacking := make([]writev2.Sample, maxCount)
		for i := range pendingDataV2 {
			pendingDataV2[i].Samples = samplesBacking[i : i : i+1]
		}
	}
	var seriesIdx map[uint64]exemplarTarget
	if s.qm.protoMsg == remoteapi.WriteV2MessageType && s.qm.sendExemplars {
		seriesIdx = make(map[uint64]exemplarTarget)
	}

	timer := time.NewTimer(time.Duration(s.qm.cfg.BatchSendDeadline))
	stop := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	defer stop()

	sendBatch := func(batch []timeSeries, protoMsg remoteapi.WriteMessageType, compr compression.Type, timer bool) {
		switch protoMsg {
		case remoteapi.WriteV1MessageType:
			nPendingSamples, nPendingExemplars, nPendingHistograms := populateTimeSeries(batch, pendingData, s.qm.sendExemplars, s.qm.sendNativeHistograms)
			n := nPendingSamples + nPendingExemplars + nPendingHistograms
			if timer {
				s.qm.logger.Debug("runShard timer ticked, sending buffered data", "samples", nPendingSamples,
					"exemplars", nPendingExemplars, "shard", shardNum, "histograms", nPendingHistograms)
			}
			_ = s.sendSamples(ctx, pendingData[:n], nPendingSamples, nPendingExemplars, nPendingHistograms, pBuf, encBuf, compr)
		case remoteapi.WriteV2MessageType:
			nSeries, nPendingSamples, nPendingExemplars, nPendingHistograms, nUnexpectedMetadata, nDroppedExemplars := populateV2TimeSeries(&symbolTable, batch, pendingDataV2, seriesIdx, s.qm.sendExemplars, s.qm.sendNativeHistograms, s.qm.enableTypeAndUnitLabels, s.qm.mode)
			if nUnexpectedMetadata > 0 {
				s.qm.logger.Warn("unexpected metadata sType in populateV2TimeSeries", "count", nUnexpectedMetadata)
			}
			if nDroppedExemplars > 0 {
				s.qm.dataDropped.incr(int64(nDroppedExemplars))
				s.qm.metrics.droppedExemplarsTotal.WithLabelValues(reasonDetachedExemplarNotAllowed).Add(float64(nDroppedExemplars))
				s.qm.metrics.pendingExemplars.Sub(float64(nDroppedExemplars))
				s.enqueuedExemplars.Sub(int64(nDroppedExemplars))
				s.qm.logger.Debug("Dropped detached exemplars; remote_write mode requires exemplars to be attached to a series with samples or histograms in the same batch", "mode", s.qm.mode, "count", nDroppedExemplars)
			}
			if nSeries > 0 {
				_ = s.sendV2Samples(ctx, pendingDataV2[:nSeries], symbolTable.Symbols(), nPendingSamples, nPendingExemplars, nPendingHistograms, &pBufRaw, encBuf, compr)
			}
			symbolTable.Reset()
		}
	}

	for {
		select {
		case <-ctx.Done():
			// In this case we drop all samples in the buffer and the queue.
			// Remove them from pending and mark them as failed.
			droppedSamples := int(s.enqueuedSamples.Load())
			droppedExemplars := int(s.enqueuedExemplars.Load())
			droppedHistograms := int(s.enqueuedHistograms.Load())
			s.qm.metrics.pendingSamples.Sub(float64(droppedSamples))
			s.qm.metrics.pendingExemplars.Sub(float64(droppedExemplars))
			s.qm.metrics.pendingHistograms.Sub(float64(droppedHistograms))
			s.qm.metrics.failedSamplesTotal.WithLabelValues(string(reasonShutdown)).Add(float64(droppedSamples))
			s.qm.metrics.failedExemplarsTotal.WithLabelValues(string(reasonShutdown)).Add(float64(droppedExemplars))
			s.qm.metrics.failedHistogramsTotal.WithLabelValues(string(reasonShutdown)).Add(float64(droppedHistograms))
			s.samplesDroppedOnHardShutdown.Add(uint32(droppedSamples))
			s.exemplarsDroppedOnHardShutdown.Add(uint32(droppedExemplars))
			s.histogramsDroppedOnHardShutdown.Add(uint32(droppedHistograms))
			return

		case batch, ok := <-batchQueue:
			if !ok {
				return
			}
			queue.notifyDrained()

			sendBatch(batch, s.qm.protoMsg, s.qm.compr, false)
			// TODO(bwplotka): Previously the return was between popular and send.
			// Consider this when DRY-ing https://github.com/prometheus/prometheus/issues/14409
			queue.ReturnForReuse(batch)

			stop()
			timer.Reset(time.Duration(s.qm.cfg.BatchSendDeadline))

		case <-timer.C:
			batch := queue.Batch()
			if len(batch) > 0 {
				sendBatch(batch, s.qm.protoMsg, s.qm.compr, true)
			}
			queue.ReturnForReuse(batch)
			timer.Reset(time.Duration(s.qm.cfg.BatchSendDeadline))
		}
	}
}

func populateTimeSeries(batch []timeSeries, pendingData []prompb.TimeSeries, sendExemplars, sendNativeHistograms bool) (int, int, int) {
	var nPendingSamples, nPendingExemplars, nPendingHistograms int
	for nPending, d := range batch {
		pendingData[nPending].Samples = pendingData[nPending].Samples[:0]
		if sendExemplars {
			pendingData[nPending].Exemplars = pendingData[nPending].Exemplars[:0]
		}
		if sendNativeHistograms {
			pendingData[nPending].Histograms = pendingData[nPending].Histograms[:0]
		}

		// Number of pending samples is limited by the fact that sendSamples (via sendSamplesWithBackoff)
		// retries endlessly, so once we reach max samples, if we can never send to the endpoint we'll
		// stop reading from the queue. This makes it safe to reference pendingSamples by index.
		pendingData[nPending].Labels = prompb.FromLabels(d.seriesLabels, pendingData[nPending].Labels)

		switch d.sType {
		case tSample:
			pendingData[nPending].Samples = append(pendingData[nPending].Samples, prompb.Sample{
				Value:     d.value,
				Timestamp: d.timestamp,
			})
			nPendingSamples++
		case tExemplar:
			pendingData[nPending].Exemplars = append(pendingData[nPending].Exemplars, prompb.Exemplar{
				Labels:    prompb.FromLabels(d.exemplarLabels, nil),
				Value:     d.value,
				Timestamp: d.timestamp,
			})
			nPendingExemplars++
		case tHistogram:
			pendingData[nPending].Histograms = append(pendingData[nPending].Histograms, prompb.FromIntHistogram(d.timestamp, d.histogram))
			nPendingHistograms++
		case tFloatHistogram:
			pendingData[nPending].Histograms = append(pendingData[nPending].Histograms, prompb.FromFloatHistogram(d.timestamp, d.floatHistogram))
			nPendingHistograms++
		}
	}
	return nPendingSamples, nPendingExemplars, nPendingHistograms
}

func (s *shards) sendSamples(ctx context.Context, samples []prompb.TimeSeries, sampleCount, exemplarCount, histogramCount int, pBuf *proto.Buffer, buf compression.EncodeBuffer, compr compression.Type) error {
	begin := time.Now()
	accepted, tooOld, err := s.sendSamplesWithBackoff(ctx, samples, sampleCount, exemplarCount, histogramCount, pBuf, buf, compr)
	s.updateMetrics(ctx, err, sampleCount, exemplarCount, histogramCount, accepted, tooOld, time.Since(begin))
	return err
}

// TODO(bwplotka): DRY this (have one logic for both v1 and v2).
// See https://github.com/prometheus/prometheus/issues/14409
func (s *shards) sendV2Samples(ctx context.Context, samples []writev2.TimeSeries, labels []string, sampleCount, exemplarCount, histogramCount int, pBuf *[]byte, buf compression.EncodeBuffer, compr compression.Type) error {
	begin := time.Now()
	accepted, tooOld, err := s.sendV2SamplesWithBackoff(ctx, samples, labels, sampleCount, exemplarCount, histogramCount, pBuf, buf, compr)
	s.updateMetrics(ctx, err, sampleCount, exemplarCount, histogramCount, accepted, tooOld, time.Since(begin))
	return err
}

func (s *shards) updateMetrics(_ context.Context, err error, sampleCount, exemplarCount, histogramCount int, rs WriteResponseStats, duration time.Duration) {
	failureReason := reasonClientError
	if unrecoverableErr, ok := errors.AsType[unrecoverableError](err); ok {
		failureReason = unrecoverableErr.reason
	}
	if err == nil {
		failureReason = reasonPartialWrite
	}

	// Partial errors may happen -- account for that.
	sampleDiff := sampleCount - rs.Samples
func (s *shards) updateMetrics(_ context.Context, err error, sampleCount, exemplarCount, histogramCount int, accepted, tooOld WriteResponseStats, duration time.Duration) {
	// Partial errors may happen -- account for that. Data sample_age_limit dropped as too old
	// is already counted as dropped, so it isn't failed either.
	sampleDiff := sampleCount - accepted.Samples - tooOld.Samples
	if sampleDiff > 0 {
		s.qm.metrics.failedSamplesTotal.WithLabelValues(string(failureReason)).Add(float64(sampleDiff))
	}
	histogramDiff := histogramCount - accepted.Histograms - tooOld.Histograms
	if histogramDiff > 0 {
		s.qm.metrics.failedHistogramsTotal.WithLabelValues(string(failureReason)).Add(float64(histogramDiff))
	}
	exemplarDiff := exemplarCount - accepted.Exemplars - tooOld.Exemplars
	if exemplarDiff > 0 {
		s.qm.metrics.failedExemplarsTotal.WithLabelValues(string(failureReason)).Add(float64(exemplarDiff))
	}
	if err != nil {
		s.qm.logger.Error("non-recoverable error", "failedSampleCount", sampleDiff, "failedHistogramCount", histogramDiff, "failedExemplarCount", exemplarDiff, "err", err)
	} else if sampleDiff+exemplarDiff+histogramDiff > 0 {
		s.qm.logger.Error("we got 2xx status code from the Receiver yet statistics indicate some data was not written; investigation needed", "failedSampleCount", sampleDiff, "failedHistogramCount", histogramDiff, "failedExemplarCount", exemplarDiff)
	}

	// These counters are used to calculate the dynamic sharding, and as such
	// should be maintained irrespective of success or failure.
	// Count only queueable items so dataOut remains comparable with dataIn.
	// Remote write v2 copies cached metadata into outgoing series, potentially
	// many times per metadata update, so counting those copies would distort the
	// per-item send time and backlog estimates. Their actual cost is already
	// included in dataOutDuration. Remote write v1 sends metadata separately.
	// Data trimmed by sample_age_limit counts in neither dataOut nor dataDropped, even when
	// the whole batch is trimmed. A trim suggests the queue is lagging, and counting it as
	// dropped could keep shards low when we need to scale up to stop further trims.
	nTooOld := tooOld.Samples + tooOld.Exemplars + tooOld.Histograms
	if nSent := sampleCount + exemplarCount + histogramCount - nTooOld; nSent > 0 {
		s.qm.dataOut.incr(int64(nSent))
		s.qm.dataOutDuration.incr(int64(duration))
		s.qm.lastSendTimestamp.Store(time.Now().Unix())
	}

	// Pending samples/exemplars/histograms also should be subtracted, as an error means
	// they will not be retried.
	s.qm.metrics.pendingSamples.Sub(float64(sampleCount))
	s.qm.metrics.pendingExemplars.Sub(float64(exemplarCount))
	s.qm.metrics.pendingHistograms.Sub(float64(histogramCount))
	s.enqueuedSamples.Sub(int64(sampleCount))
	s.enqueuedExemplars.Sub(int64(exemplarCount))
	s.enqueuedHistograms.Sub(int64(histogramCount))
}

// sendSamplesWithBackoff to the remote storage with backoff for recoverable errors.
func (s *shards) sendSamplesWithBackoff(ctx context.Context, samples []prompb.TimeSeries, sampleCount, exemplarCount, histogramCount int, pBuf *proto.Buffer, buf compression.EncodeBuffer, compr compression.Type) (accepted, tooOld WriteResponseStats, _ error) {
	// Build the WriteRequest with no metadata.
	req, highest, lowest, err := buildWriteRequest(samples, nil, pBuf, buf, compr)
	if err != nil {
		// Failing to build the write request is non-recoverable, since it will
		// only error if marshaling the proto to bytes fails.
		return WriteResponseStats{}, WriteResponseStats{}, err
	}

	reqSize := len(req)
	sc := sendBatchContext{
		ctx:            ctx,
		sampleCount:    sampleCount,
		exemplarCount:  exemplarCount,
		histogramCount: histogramCount,
		reqSize:        reqSize,
	}

	metricsUpdater := batchMetricsUpdater{
		metrics: s.qm.metrics,
	}

	// Since we retry writes via attemptStore and sendWriteRequestWithBackoff we need
	// to track the total amount of accepted data across the various attempts.
	accumulatedStats := WriteResponseStats{}
	var accumulatedStatsMu sync.Mutex
	addStats := func(rs WriteResponseStats) {
		accumulatedStatsMu.Lock()
		accumulatedStats = accumulatedStats.Add(rs)
		accumulatedStatsMu.Unlock()
	}

	// An anonymous function allows us to defer the completion of our per-try spans
	// without causing a memory leak, and it has the nice effect of not propagating any
	// parameters for sendSamplesWithBackoff/3. It records what sample_age_limit trims
	// on retries in trimmedAll and trimmedStats.
	trimmedAll := false
	var trimmedStats WriteResponseStats
	attemptStore := func(try int) error {
		currentTime := time.Now()
		if isSampleOld(currentTime, time.Duration(s.qm.cfg.SampleAgeLimit), lowest) {
			// This will filter out old samples during retries. Filtering happens in place, so keep
			// the filtered slice: the rest of the backing array is zeroed and must not be sent again.
			var stats *timeSeriesStats
			samples, stats = buildTimeSeries(samples, isTimeSeriesOldFilter(s.qm.metrics, currentTime, time.Duration(s.qm.cfg.SampleAgeLimit)))
			trimmedStats = trimmedStats.Add(WriteResponseStats{Samples: stats.droppedSamples, Histograms: stats.droppedHistograms, Exemplars: stats.droppedExemplars})
			if stats.droppedSamples > 0 || stats.droppedExemplars > 0 || stats.droppedHistograms > 0 {
				s.qm.logger.Debug("dropped data due to their age", "droppedSamples", stats.droppedSamples, "droppedExemplars", stats.droppedExemplars, "droppedHistograms", stats.droppedHistograms)
			}
			if len(samples) == 0 {
				trimmedAll = true
				return nil
			}
			lowest = stats.lowest
			req2, _, _, err := buildWriteRequest(samples, nil, pBuf, buf, compr)
			if err != nil {
				return err
			}
			req = req2
			// Keep the sent and retried metrics to what's left after the trim.
			reqSize = len(req)
			sc.reqSize = reqSize
			sc.sampleCount -= stats.droppedSamples
			sc.exemplarCount -= stats.droppedExemplars
			sc.histogramCount -= stats.droppedHistograms
		}
		// Record the retry after the trim, so it counts only what is retried.
		if try > 0 {
			metricsUpdater.recordRetry(sc)
		}

		cl := s.qm.client()
		ctx, span := createBatchSpan(sc.ctx, sc, cl.Name(), cl.Endpoint(), try)
		defer span.End()

		begin := time.Now()
		metricsUpdater.recordBatchAttempt(sc)
		// Technically for v1, we will likely have empty response stats, but for
		// newer Receivers this might be not, so used it in a best effort.
		rs, err := cl.Store(ctx, req, try)
		metricsUpdater.recordLatency(begin)
		// TODO(bwplotka): Revisit this once we have Receivers doing retriable partial error
		// so far we don't have those, so it's ok to potentially skew statistics.
		addStats(rs)

		if err == nil {
			return nil
		}
		span.RecordError(err)
		return err
	}

	onRetry := func(reason retryReason) {
		metricsUpdater.recordRetry(sc, reason)
	}

	err = s.qm.sendWriteRequestWithBackoff(ctx, attemptStore, onRetry)
	err = s.qm.sendWriteRequestWithBackoff(ctx, attemptStore)
	if errors.Is(err, context.Canceled) {
		// When there is resharding, we cancel the context for this queue, which means the data is not sent.
		// So we exit early to not update the sent metrics.
		return accumulatedStats, trimmedStats, err
	}

	if !trimmedAll {
		s.qm.metrics.sentBytesTotal.Add(float64(reqSize))
	}
	s.qm.metrics.highestSentTimestamp.Set(float64(highest / 1000))

	if err == nil && !accumulatedStats.Confirmed {
		// No 2.0 response headers, and we sent v1 message, so likely it's 1.0 Receiver.
		// Assume success, don't rely on headers.
		return WriteResponseStats{
			Samples:    sampleCount - trimmedStats.Samples,
			Histograms: histogramCount - trimmedStats.Histograms,
			Exemplars:  exemplarCount - trimmedStats.Exemplars,
		}, trimmedStats, nil
	}
	return accumulatedStats, trimmedStats, err
}

// sendV2SamplesWithBackoff to the remote storage with backoff for recoverable errors.
func (s *shards) sendV2SamplesWithBackoff(ctx context.Context, samples []writev2.TimeSeries, labels []string, sampleCount, exemplarCount, histogramCount int, pBuf *[]byte, buf compression.EncodeBuffer, compr compression.Type) (accepted, tooOld WriteResponseStats, _ error) {
	// Build the WriteRequest with no metadata.
	req, v2Req, highest, lowest, err := buildV2WriteRequest(samples, labels, pBuf, buf, compr)
	if err != nil {
		// Failing to build the write request is non-recoverable, since it will
		// only error if marshaling the proto to bytes fails.
		return WriteResponseStats{}, WriteResponseStats{}, err
	}

	reqSize := len(req)
	sc := sendBatchContext{
		ctx:            ctx,
		sampleCount:    sampleCount,
		exemplarCount:  exemplarCount,
		histogramCount: histogramCount,
		reqSize:        reqSize,
	}

	metricsUpdater := batchMetricsUpdater{
		metrics: s.qm.metrics,
	}
	withMetadataCounts := countV2DataWithMetadata(samples)

	// Since we retry writes via attemptStore and sendWriteRequestWithBackoff we need
	// to track the total amount of accepted data across the various attempts.
	accumulatedStats := WriteResponseStats{}
	var accumulatedStatsMu sync.Mutex
	addStats := func(rs WriteResponseStats) {
		accumulatedStatsMu.Lock()
		accumulatedStats = accumulatedStats.Add(rs)
		accumulatedStatsMu.Unlock()
	}

	// An anonymous function allows us to defer the completion of our per-try spans
	// without causing a memory leak, and it has the nice effect of not propagating any
	// parameters for sendSamplesWithBackoff/3. It records what sample_age_limit trims
	// on retries in trimmedAll and trimmedStats.
	trimmedAll := false
	var trimmedStats WriteResponseStats
	attemptStore := func(try int) error {
		currentTime := time.Now()
		if isSampleOld(currentTime, time.Duration(s.qm.cfg.SampleAgeLimit), lowest) {
			// This will filter out old samples during retries. Filtering happens in place, so keep
			// the filtered slice.
			var stats *timeSeriesStats
			samples, stats = buildV2TimeSeries(samples, isV2TimeSeriesOldFilter(s.qm.metrics, currentTime, time.Duration(s.qm.cfg.SampleAgeLimit), s.qm.mode))
			trimmedStats = trimmedStats.Add(WriteResponseStats{Samples: stats.droppedSamples, Histograms: stats.droppedHistograms, Exemplars: stats.droppedExemplars})
			if stats.droppedSamples > 0 || stats.droppedExemplars > 0 || stats.droppedHistograms > 0 {
				s.qm.logger.Debug("dropped data due to their age", "droppedSamples", stats.droppedSamples, "droppedExemplars", stats.droppedExemplars, "droppedHistograms", stats.droppedHistograms)
			}
			if len(samples) == 0 {
				trimmedAll = true
				return nil
			}
			lowest = stats.lowest
			req2, v2Req2, _, _, err := buildV2WriteRequest(samples, labels, pBuf, buf, compr)
			if err != nil {
				return err
			}
			req = req2
			v2Req = v2Req2
			// Keep the sent and retried metrics to what's left after the trim.
			reqSize = len(req)
			sc.reqSize = reqSize
			sc.sampleCount -= stats.droppedSamples
			sc.exemplarCount -= stats.droppedExemplars
			sc.histogramCount -= stats.droppedHistograms
			withMetadataCounts = countV2DataWithMetadata(samples)
		}
		// Record the retry after the trim, so it counts only what is retried.
		if try > 0 {
			metricsUpdater.recordRetry(sc)
		}

		cl := s.qm.client()
		ctx, span := createBatchSpan(sc.ctx, sc, cl.Name(), cl.Endpoint(), try)
		defer span.End()

		begin := time.Now()
		metricsUpdater.recordBatchAttempt(sc)
		metricsUpdater.recordV2WithMetadataAttempt(withMetadataCounts)
		rs, err := cl.Store(ctx, req, try)
		metricsUpdater.recordLatency(begin)
		// TODO(bwplotka): Revisit this once we have Receivers doing retriable partial error
		// so far we don't have those, so it's ok to potentially skew statistics.
		addStats(rs)

		if err == nil {
			// Check the case mentioned in PRW 2.0
			// https://prometheus.io/docs/specs/remote_write_spec_2_0/#required-written-response-headers.
			if sc.sampleCount+sc.histogramCount+sc.exemplarCount > 0 && rs.NoDataWritten() {
				err = fmt.Errorf(
					"sent v2 request with %v samples, %v histograms and %v exemplars; got 2xx, but PRW 2.0 response header statistics indicate %v samples, %v histograms and %v exemplars were accepted;"+
						" assuming failure e.g. the target only supports PRW 1.0 prometheus.WriteRequest, but does not check the Content-Type header correctly",
					sc.sampleCount, sc.histogramCount, sc.exemplarCount,
					rs.Samples, rs.Histograms, rs.Exemplars,
				)
				span.RecordError(err)
				if s.qm.failedRequestLogging {
					s.qm.logger.Debug("Failed to send remote write v2 request", "req", v2Req, "err", err)
				}
				return err
			}
			return nil
		}
		span.RecordError(err)
		if s.qm.failedRequestLogging {
			s.qm.logger.Debug("Failed to send remote write v2 request", "req", v2Req, "err", err)
		}
		return err
	}

	onRetry := func(reason retryReason) {
		metricsUpdater.recordRetry(sc, reason)
	}

	err = s.qm.sendWriteRequestWithBackoff(ctx, attemptStore, onRetry)
	err = s.qm.sendWriteRequestWithBackoff(ctx, attemptStore)
	if errors.Is(err, context.Canceled) {
		// When there is resharding, we cancel the context for this queue, which means the data is not sent.
		// So we exit early to not update the sent metrics.
		return accumulatedStats, trimmedStats, err
	}

	if !trimmedAll {
		s.qm.metrics.sentBytesTotal.Add(float64(reqSize))
	}
	s.qm.metrics.highestSentTimestamp.Set(float64(highest / 1000))
	return accumulatedStats, trimmedStats, err
}

func initV2TimeSeriesMetadata(ts *writev2.TimeSeries, symbolTable *writev2.SymbolsTable, d *timeSeries, enableTypeAndUnitLabels bool) {
	var (
		mType = model.MetricTypeUnknown
		unit  string
		help  string
	)
	if !metadata.IsZeroHandle(d.metadata) {
		meta := d.metadata.Value()
		mType = meta.Type
		unit = meta.Unit
		help = meta.Help
	}
	if enableTypeAndUnitLabels {
		m := schema.NewMetadataFromLabels(d.seriesLabels)
		if m.Type != model.MetricTypeUnknown {
			mType = m.Type
		}
		if m.Unit != "" {
			unit = m.Unit
		}
	}
	ts.Metadata.Type = writev2.FromMetadataType(mType)
	ts.Metadata.UnitRef = symbolTable.Symbolize(unit)
	ts.Metadata.HelpRef = symbolTable.Symbolize(help)
}

func isStaleTimeSeries(d *timeSeries) bool {
	switch d.sType {
	case tSample:
		return value.IsStaleNaN(d.value)
	case tHistogram:
		return d.histogram != nil && value.IsStaleNaN(d.histogram.Sum)
	case tFloatHistogram:
		return d.floatHistogram != nil && value.IsStaleNaN(d.floatHistogram.Sum)
	default:
		return false
	}
}

// sparseExemplarLinearThreshold is the maximum number of exemplars in a batch
// for which reverse linear scanning with labels.Equal is used instead of
// hashing every live series into seriesIdx. The value 4 sits at the conservative
// worst-case break-even, where series share a long equal-length label prefix and
// exemplars are detached (flipping around 4-5 exemplars). Typical mixed-metric
// batches break even around 24+ exemplars, so using 4 avoids full-batch hashing
// for occasional exemplars without regressing worst-case batches.
const sparseExemplarLinearThreshold = 4

type exemplarTarget struct {
	batchIdx int
	dataIdx  int
}

// findExemplarTargetLinear scans batch in reverse and returns the pendingData index of the
// last non-stale sample or histogram TimeSeries matching seriesLabels, or -1 if none exists.
// Items are enqueued into batch in WAL order, so the last live entry is typically the most
// recent scrape (though batch order rather than timestamp ordering is used). Scanning in
// reverse lets us return on the first match while selecting the same last live entry as the
// forward-overwrite pass that builds seriesIdx.
func findExemplarTargetLinear(batch []timeSeries, nSeriesWithData int, seriesLabels labels.Labels) int {
	dataIdx := nSeriesWithData
	for i := len(batch) - 1; i >= 0; i-- {
		if batch[i].sType == tExemplar || batch[i].sType == tMetadata {
			continue
		}
		dataIdx--
		if !isStaleTimeSeries(&batch[i]) && labels.Equal(batch[i].seriesLabels, seriesLabels) {
			return dataIdx
		}
	}
	return -1
}

// findExemplarTargetIndex returns the pendingData index of the last non-stale
// sample or histogram TimeSeries in batch matching seriesLabels, or -1 if none exists.
// It matches on post-relabel seriesLabels rather than WAL HeadSeriesRef because
// convert_nhcb_to_classic expands one ref into multiple _bucket/_count/_sum series,
// write_relabel_configs can map distinct refs to identical label sets, and buffered
// timeSeries items do not carry HeadSeriesRef.
func findExemplarTargetIndex(batch []timeSeries, nSeriesWithData int, seriesIdx map[uint64]exemplarTarget, seriesLabels labels.Labels) int {
	if len(seriesIdx) == 0 {
		return -1
	}
	target, ok := seriesIdx[seriesLabels.Hash()]
	if !ok {
		return -1
	}
	if labels.Equal(batch[target.batchIdx].seriesLabels, seriesLabels) {
		return target.dataIdx
	}

	// Hash collision fallback: scan in reverse for the latest matching live TimeSeries.
	return findExemplarTargetLinear(batch, nSeriesWithData, seriesLabels)
}

func populateV2TimeSeries(symbolTable *writev2.SymbolsTable, batch []timeSeries, pendingData []writev2.TimeSeries, seriesIdx map[uint64]exemplarTarget, sendExemplars, sendNativeHistograms, enableTypeAndUnitLabels bool, mode remoteapi.WriteMode) (int, int, int, int, int, int) {
	var nSeries, nPendingSamples, nPendingExemplars, nPendingHistograms, nUnexpectedMetadata, nDroppedExemplars, nExemplars int

	for i := range batch {
		d := &batch[i]
		if d.sType == tExemplar {
			nExemplars++
			continue
		}
		if d.sType == tMetadata {
			nUnexpectedMetadata++
			continue
		}

		ts := &pendingData[nSeries]
		ts.Samples = ts.Samples[:0]
		if sendExemplars {
			ts.Exemplars = ts.Exemplars[:0]
		}
		if sendNativeHistograms {
			ts.Histograms = ts.Histograms[:0]
		}
		if !enableTypeAndUnitLabels && metadata.IsZeroHandle(d.metadata) {
			// Empty string is always symbol ref 0 in writev2.SymbolsTable.
			ts.Metadata = writev2.Metadata{}
		} else {
			initV2TimeSeriesMetadata(ts, symbolTable, d, enableTypeAndUnitLabels)
		}

		// Number of pending samples is limited by the fact that sendSamples (via sendSamplesWithBackoff)
		// retries endlessly, so once we reach max samples, if we can never send to the endpoint we'll
		// stop reading from the queue. This makes it safe to reference pendingSamples by index.
		ts.LabelsRefs = symbolTable.SymbolizeLabels(d.seriesLabels, ts.LabelsRefs)
		switch d.sType {
		case tSample:
			ts.Samples = append(ts.Samples, writev2.Sample{
				Value:          d.value,
				Timestamp:      d.timestamp,
				StartTimestamp: d.startTimestamp,
			})
			nPendingSamples++
		case tHistogram:
			ts.Histograms = append(ts.Histograms, writev2.FromIntHistogram(d.startTimestamp, d.timestamp, d.histogram))
			nPendingHistograms++
		case tFloatHistogram:
			ts.Histograms = append(ts.Histograms, writev2.FromFloatHistogram(d.startTimestamp, d.timestamp, d.floatHistogram))
			nPendingHistograms++
		}
		nSeries++
	}

	if nExemplars == 0 {
		return nSeries, nPendingSamples, nPendingExemplars, nPendingHistograms, nUnexpectedMetadata, nDroppedExemplars
	}

	// Freeze Pass 1's output count before detached exemplars in WriteModeNone increment nSeries.
	nSeriesWithData := nSeries
	useIndex := nSeriesWithData > 0 && nExemplars > sparseExemplarLinearThreshold
	if useIndex {
		if seriesIdx == nil {
			seriesIdx = make(map[uint64]exemplarTarget, nSeriesWithData)
		} else {
			clear(seriesIdx)
		}
		dataIdx := 0
		for i := range batch {
			if batch[i].sType == tExemplar || batch[i].sType == tMetadata {
				continue
			}
			if !isStaleTimeSeries(&batch[i]) {
				seriesIdx[batch[i].seriesLabels.Hash()] = exemplarTarget{batchIdx: i, dataIdx: dataIdx}
			}
			dataIdx++
		}
	}

	for i := range batch {
		d := &batch[i]
		if d.sType != tExemplar {
			continue
		}
		// Match against seriesLabels before symbolizing so dropped exemplars do not
		// pollute symbolTable (or writev2.Request.Symbols) and pendingData[nSeries] is only
		// indexed when emitting a detached TimeSeries.
		attachedIdx := -1
		if nSeriesWithData > 0 {
			if useIndex {
				attachedIdx = findExemplarTargetIndex(batch, nSeriesWithData, seriesIdx, d.seriesLabels)
			} else {
				attachedIdx = findExemplarTargetLinear(batch, nSeriesWithData, d.seriesLabels)
			}
		}
		if attachedIdx >= 0 {
			pendingData[attachedIdx].Exemplars = append(pendingData[attachedIdx].Exemplars, writev2.Exemplar{
				LabelsRefs: symbolTable.SymbolizeLabels(d.exemplarLabels, nil), // TODO(bwplotka): Reuse Exemplar.LabelsRefs slice across batches.
				Value:      d.value,
				Timestamp:  d.timestamp,
			})
			nPendingExemplars++
			continue
		}
		if mode != remoteapi.WriteModeNone {
			nDroppedExemplars++
			continue
		}
		ts := &pendingData[nSeries]
		ts.Samples = ts.Samples[:0]
		if sendNativeHistograms {
			ts.Histograms = ts.Histograms[:0]
		}
		ts.LabelsRefs = symbolTable.SymbolizeLabels(d.seriesLabels, ts.LabelsRefs)
		ts.Exemplars = append(ts.Exemplars[:0], writev2.Exemplar{
			LabelsRefs: symbolTable.SymbolizeLabels(d.exemplarLabels, nil), // TODO(bwplotka): Reuse Exemplar.LabelsRefs slice across batches.
			Value:      d.value,
			Timestamp:  d.timestamp,
		})
		if !enableTypeAndUnitLabels && metadata.IsZeroHandle(d.metadata) {
			ts.Metadata = writev2.Metadata{}
		} else {
			initV2TimeSeriesMetadata(ts, symbolTable, d, enableTypeAndUnitLabels)
		}
		nPendingExemplars++
		nSeries++
	}

	return nSeries, nPendingSamples, nPendingExemplars, nPendingHistograms, nUnexpectedMetadata, nDroppedExemplars
}

func (t *QueueManager) sendWriteRequestWithBackoff(ctx context.Context, attempt func(int) error, onRetry func(retryReason)) error {
func (t *QueueManager) sendWriteRequestWithBackoff(ctx context.Context, attempt func(int) error) error {
	backoff := t.cfg.MinBackoff
	sleepDuration := model.Duration(0)
	try := 0

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		err := attempt(try)

		if err == nil {
			return nil
		}

		// If the error is unrecoverable, we should not retry.
		var backoffErr RecoverableError
		if !errors.As(err, &backoffErr) {
			return err
		}
		sleepDuration = backoff
		switch {
		case backoffErr.retryAfter > 0:
			sleepDuration = backoffErr.retryAfter
			t.logger.Info("Retrying after duration specified by Retry-After header", "duration", sleepDuration)
		case backoffErr.retryAfter < 0:
			t.logger.Debug("retry-after cannot be in past, retrying using default backoff mechanism")
		}

		// We should never reshard for a recoverable error; increasing shards could
		// make the problem worse, particularly if we're getting rate limited.
		//
		// reshardDisableTimestamp holds the unix timestamp until which resharding
		// is disabled. We'll update that timestamp if the period we were just told
		// to sleep for is newer than the existing disabled timestamp.
		reshardWaitPeriod := time.Now().Add(time.Duration(sleepDuration) * 2)
		if oldTS, updated := setAtomicToNewer(&t.reshardDisableEndTimestamp, reshardWaitPeriod.Unix()); updated {
			// If the old timestamp was in the past, then resharding was previously
			// enabled. We want to track the time where it initially got disabled for
			// logging purposes.
			disableTime := time.Now().Unix()
			if oldTS < disableTime {
				t.reshardDisableStartTimestamp.Store(disableTime)
			}
		}

		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(sleepDuration)):
		}

		// If we make it this far, we've encountered a recoverable error and will retry.
		onRetry(backoffErr.reason)
		t.logger.Warn("Failed to send batch, retrying", "err", err)

		backoff = min(sleepDuration*2, t.cfg.MaxBackoff)

		try++
	}
}

// setAtomicToNewer atomically sets a value to the newer int64 between itself
// and the provided newValue argument. setAtomicToNewer returns whether the
// atomic value was updated and what the previous value was.
func setAtomicToNewer(value *atomic.Int64, newValue int64) (previous int64, updated bool) {
	for {
		current := value.Load()
		if current >= newValue {
			// If the current stored value is newer than newValue; abort.
			return current, false
		}

		// Try to swap the value. If the atomic value has changed, we loop back to
		// the beginning until we've successfully swapped out the value or the
		// value stored in it is newer than newValue.
		if value.CompareAndSwap(current, newValue) {
			return current, true
		}
	}
}

func buildTimeSeries(timeSeries []prompb.TimeSeries, filter func(prompb.TimeSeries) bool) ([]prompb.TimeSeries, *timeSeriesStats) {
	stats := newTimeSeriesStats()

	timeSeries = slices.DeleteFunc(timeSeries, func(ts prompb.TimeSeries) bool {
		if filter != nil && filter(ts) {
			stats.recordDropped(len(ts.Samples), len(ts.Exemplars), len(ts.Histograms))
			return true
		}

		// At the moment we only ever append a TimeSeries with a single sample or exemplar in it.
		if len(ts.Samples) > 0 {
			stats.updateTimestamp(ts.Samples[0].Timestamp)
		}
		if len(ts.Exemplars) > 0 {
			stats.updateTimestamp(ts.Exemplars[0].Timestamp)
		}
		if len(ts.Histograms) > 0 {
			stats.updateTimestamp(ts.Histograms[0].Timestamp)
		}
		return false
	})

	return timeSeries, stats
}

func buildWriteRequest(timeSeries []prompb.TimeSeries, metadata []prompb.MetricMetadata, pBuf *proto.Buffer, buf compression.EncodeBuffer, compr compression.Type) (_ []byte, highest, lowest int64, _ error) {
	timeSeries, stats := buildTimeSeries(timeSeries, nil)

	req := &prompb.WriteRequest{
		Timeseries: timeSeries,
		Metadata:   metadata,
	}

	if pBuf == nil {
		pBuf = proto.NewBuffer(nil) // For convenience in tests. Not efficient.
	} else {
		pBuf.Reset()
	}
	if err := pBuf.Marshal(req); err != nil {
		return nil, stats.highest, stats.lowest, err
	}

	compressed, err := compression.Encode(compr, pBuf.Bytes(), buf)
	if err != nil {
		return nil, stats.highest, stats.lowest, err
	}
	return compressed, stats.highest, stats.lowest, nil
}

func buildV2WriteRequest(samples []writev2.TimeSeries, labels []string, pBuf *[]byte, buf compression.EncodeBuffer, compr compression.Type) (compressed []byte, req *writev2.Request, highest, lowest int64, _ error) {
	timeSeries, stats := buildV2TimeSeries(samples, nil)

	req = &writev2.Request{
		Symbols:    labels,
		Timeseries: timeSeries,
	}

	if pBuf == nil {
		pBuf = &[]byte{} // For convenience in tests. Not efficient.
	}

	data, err := req.OptimizedMarshal(*pBuf)
	if err != nil {
		return nil, req, stats.highest, stats.lowest, err
	}
	*pBuf = data

	compressed, err = compression.Encode(compr, *pBuf, buf)
	if err != nil {
		return nil, req, stats.highest, stats.lowest, err
	}
	return compressed, req, stats.highest, stats.lowest, nil
}

func buildV2TimeSeries(timeSeries []writev2.TimeSeries, filter func(*writev2.TimeSeries) bool) ([]writev2.TimeSeries, *timeSeriesStats) {
	stats := newTimeSeriesStats()
	keepIdx := 0

	for i := range timeSeries {
		prevSamples := len(timeSeries[i].Samples)
		prevExemplars := len(timeSeries[i].Exemplars)
		prevHistograms := len(timeSeries[i].Histograms)
		if filter != nil && filter(&timeSeries[i]) {
			stats.recordDropped(prevSamples, prevExemplars, prevHistograms)
			continue
		}
		droppedSamples := prevSamples - len(timeSeries[i].Samples)
		droppedExemplars := prevExemplars - len(timeSeries[i].Exemplars)
		droppedHistograms := prevHistograms - len(timeSeries[i].Histograms)
		if droppedSamples > 0 || droppedExemplars > 0 || droppedHistograms > 0 {
			stats.recordDropped(droppedSamples, droppedExemplars, droppedHistograms)
		}

		ts := &timeSeries[i]
		for _, s := range ts.Samples {
			stats.updateTimestamp(s.Timestamp)
		}
		for _, e := range ts.Exemplars {
			stats.updateTimestamp(e.Timestamp)
		}
		for _, h := range ts.Histograms {
			stats.updateTimestamp(h.Timestamp)
		}

		if i != keepIdx {
			// We have to swap the kept timeseries with the one which should be dropped.
			// Copying any elements within timeSeries could cause data corruptions when reusing the slice in a next batch (shards.populateTimeSeries).
			timeSeries[keepIdx], timeSeries[i] = timeSeries[i], timeSeries[keepIdx]
		}
		keepIdx++
	}

	return timeSeries[:keepIdx], stats
}

// timeSeriesStats tracks statistics during time series processing.
type timeSeriesStats struct {
	highest           int64
	lowest            int64
	droppedSamples    int
	droppedExemplars  int
	droppedHistograms int
}

// newTimeSeriesStats creates a new timeSeriesStats with lowest initialized to MaxInt64.
func newTimeSeriesStats() *timeSeriesStats {
	return &timeSeriesStats{
		lowest: math.MaxInt64,
	}
}

// updateTimestamp updates highest and lowest timestamps if the given timestamp is valid.
func (s *timeSeriesStats) updateTimestamp(timestamp int64) {
	if timestamp > 0 {
		if timestamp > s.highest {
			s.highest = timestamp
		}
		if timestamp < s.lowest {
			s.lowest = timestamp
		}
	}
}

// recordDropped increments the dropped counters by the given counts.
func (s *timeSeriesStats) recordDropped(samples, exemplars, histograms int) {
	s.droppedSamples += samples
	s.droppedExemplars += exemplars
	s.droppedHistograms += histograms
}

// sendBatchContext encapsulates the common parameters for sending batches.
// This reduces the number of function arguments (addresses "too many arguments" issue).
type sendBatchContext struct {
	ctx            context.Context
	sampleCount    int
	exemplarCount  int
	histogramCount int
	reqSize        int
}

// batchMetricsUpdater encapsulates metrics update operations for batch sending.
type batchMetricsUpdater struct {
	metrics *queueManagerMetrics
}

const (
	metadataFieldType = "type"
	metadataFieldUnit = "unit"
	metadataFieldHelp = "help"
)

type metadataFieldCounts struct {
	typ  int
	unit int
	help int
}

type v2WithMetadataCounts struct {
	samples    metadataFieldCounts
	histograms metadataFieldCounts
}

func countV2DataWithMetadata(timeSeries []writev2.TimeSeries) v2WithMetadataCounts {
	var counts v2WithMetadataCounts
	for _, ts := range timeSeries {
		sampleCount := len(ts.Samples)
		histogramCount := len(ts.Histograms)

		if ts.Metadata.Type != writev2.Metadata_METRIC_TYPE_UNSPECIFIED {
			counts.samples.typ += sampleCount
			counts.histograms.typ += histogramCount
		}
		if ts.Metadata.UnitRef != 0 {
			counts.samples.unit += sampleCount
			counts.histograms.unit += histogramCount
		}
		if ts.Metadata.HelpRef != 0 {
			counts.samples.help += sampleCount
			counts.histograms.help += histogramCount
		}
	}
	return counts
}

// recordBatchAttempt records counter metrics for a batch send attempt.
func (b *batchMetricsUpdater) recordBatchAttempt(sc sendBatchContext) {
	b.metrics.samplesTotal.Add(float64(sc.sampleCount))
	b.metrics.exemplarsTotal.Add(float64(sc.exemplarCount))
	b.metrics.histogramsTotal.Add(float64(sc.histogramCount))
}

func (b *batchMetricsUpdater) recordV2WithMetadataAttempt(counts v2WithMetadataCounts) {
	b.metrics.samplesMetadataType.Add(float64(counts.samples.typ))
	b.metrics.samplesMetadataUnit.Add(float64(counts.samples.unit))
	b.metrics.samplesMetadataHelp.Add(float64(counts.samples.help))
	b.metrics.histogramsMetadataType.Add(float64(counts.histograms.typ))
	b.metrics.histogramsMetadataUnit.Add(float64(counts.histograms.unit))
	b.metrics.histogramsMetadataHelp.Add(float64(counts.histograms.help))
}

// recordLatency records the observed send duration for a batch attempt.
func (b *batchMetricsUpdater) recordLatency(begin time.Time) {
	b.metrics.sentBatchDuration.Observe(time.Since(begin).Seconds())
}

// recordRetry records retry metrics for a batch.
func (b *batchMetricsUpdater) recordRetry(sc sendBatchContext, reason retryReason) {
	b.metrics.retriedSamplesTotal.WithLabelValues(string(reason)).
		Add(float64(sc.sampleCount))
	b.metrics.retriedExemplarsTotal.WithLabelValues(string(reason)).
		Add(float64(sc.exemplarCount))
	b.metrics.retriedHistogramsTotal.WithLabelValues(string(reason)).
		Add(float64(sc.histogramCount))
}

// createBatchSpan creates and configures an OpenTelemetry span for batch sending.
func createBatchSpan(ctx context.Context, sc sendBatchContext, remoteName, remoteURL string, try int) (context.Context, trace.Span) {
	ctx, span := otel.Tracer("").Start(ctx, "Remote Send Batch")
	span.SetAttributes(
		attribute.Int("request_size", sc.reqSize),
		attribute.Int("samples", sc.sampleCount),
		attribute.Int("try", try),
		attribute.String("remote_name", remoteName),
		attribute.String("remote_url", remoteURL),
	)
	if sc.exemplarCount > 0 {
		span.SetAttributes(attribute.Int("exemplars", sc.exemplarCount))
	}
	if sc.histogramCount > 0 {
		span.SetAttributes(attribute.Int("histograms", sc.histogramCount))
	}
	return ctx, span
}
