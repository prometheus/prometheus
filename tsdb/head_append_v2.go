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
	"log/slog"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/prometheus/prometheus/tsdb/record"
)

// initAppenderV2 is a helper to initialize the time bounds of the head
// upon the first sample it receives.
type initAppenderV2 struct {
	app  *headAppenderV2
	head *Head
}

var (
	_ storage.GetRef             = &initAppenderV2{}
	_ storage.ExemplarAppenderV2 = &initAppenderV2{}
)

func (a *initAppenderV2) Append(ref storage.SeriesRef, ls labels.Labels, st, t int64, v float64, h *histogram.Histogram, fh *histogram.FloatHistogram, opts storage.AOptions) (storage.SeriesRef, error) {
	if a.app == nil {
		a.head.initTime(t)
		a.app = a.head.appenderV2()
	}
	return a.app.Append(ref, ls, st, t, v, h, fh, opts)
}

func (a *initAppenderV2) AppendExemplars(ref storage.SeriesRef, ls labels.Labels, exemplars []exemplar.Exemplar) (storage.SeriesRef, error) {
	if a.app == nil {
		if !a.head.initialized() {
			// AppendExemplars MUST be called after an Append for the same series,
			// which would have already initialized the head.
			return 0, fmt.Errorf("AppendExemplars called before any Append; no series exists yet: %w", storage.ErrNotFound)
		}
		a.app = a.head.appenderV2()
	}
	return a.app.AppendExemplars(ref, ls, exemplars)
}

func (a *initAppenderV2) GetRef(lset labels.Labels, hash uint64) (storage.SeriesRef, labels.Labels) {
	if a.app != nil {
		return a.app.GetRef(lset, hash)
	}
	return 0, labels.EmptyLabels()
}

func (a *initAppenderV2) Commit() error {
	if a.app == nil {
		a.head.metrics.activeAppenders.Dec()
		return nil
	}
	return a.app.Commit()
}

func (a *initAppenderV2) Rollback() error {
	if a.app == nil {
		a.head.metrics.activeAppenders.Dec()
		return nil
	}
	return a.app.Rollback()
}

// AppenderV2 returns a new AppenderV2 on the database.
func (h *Head) AppenderV2(context.Context) storage.AppenderV2 {
	h.metrics.activeAppenders.Inc()
	h.metrics.appendersCreated.Inc()

	// The head cache might not have a starting point yet. The init appender
	// picks up the first appended timestamp as the base.
	if !h.initialized() {
		return &initAppenderV2{
			head: h,
		}
	}
	return h.appenderV2()
}

func (h *Head) appenderV2() *headAppenderV2 {
	minValidTime := h.appendableMinValidTime()
	appendID, cleanupAppendIDsBelow := h.iso.newAppendID(minValidTime) // Every appender gets an ID that is cleared upon commit/rollback.
	return &headAppenderV2{
		headAppenderBase: headAppenderBase{
			head:                   h,
			minValidTime:           minValidTime,
			headMaxt:               h.MaxTime(),
			oooTimeWindow:          h.opts.OutOfOrderTimeWindow.Load(),
			seriesRecordCandidates: h.getSeriesRecordCandidateBuffer(),
			series:                 h.getSeriesBuffer(),
			typesInBatch:           h.getTypeMap(),
			appendID:               appendID,
			cleanupAppendIDsBelow:  cleanupAppendIDsBelow,
			storeST:                h.opts.EnableSTStorage.Load(),
			useXOR2:                h.opts.UseXOR2FloatEncoding(),
			useHistogramST:         h.opts.EnableHistogramSTEncoding.Load(),
		},
	}
}

type headAppenderV2 struct {
	headAppenderBase
}

func (a *headAppenderV2) Append(ref storage.SeriesRef, ls labels.Labels, st, t int64, v float64, h *histogram.Histogram, fh *histogram.FloatHistogram, opts storage.AOptions) (storage.SeriesRef, error) {
	var (
		// Avoid shadowing err variables for reliability.
		valErr, appErr, partialErr error
		sampleMetricType           = sampleMetricTypeFloat
		isStale                    bool
	)
	// Fail fast on incorrect histograms.

	switch {
	case fh != nil:
		sampleMetricType = sampleMetricTypeHistogram
		valErr = fh.Validate()
	case h != nil:
		sampleMetricType = sampleMetricTypeHistogram
		valErr = h.Validate()
	}
	if valErr != nil {
		return 0, valErr
	}

	// Fail fast if OOO is disabled and the sample is out of bounds.
	// Otherwise, a full check will be done later to decide if the sample is in-order or out-of-order.
	if a.oooTimeWindow == 0 && t < a.minValidTime {
		a.head.metrics.outOfBoundSamples.WithLabelValues(sampleMetricType).Inc()
		return 0, storage.ErrOutOfBounds
	}

	var s *memSeries
	if ref != 0 {
		s = a.head.series.getByID(chunks.HeadSeriesRef(ref))
	}
	if hook := a.head.testAfterSeriesLookup; hook != nil {
		hook(s)
	}
	if s == nil {
		var err error
		s, _, err = a.getOrCreate(ls)
		if err != nil {
			return 0, err
		}
	}

	if a.head.opts.EnableSTAsZeroSample && st != 0 {
		s = a.bestEffortAppendSTZeroSample(s, ls, st, t, h, fh)
	}

	var appended *memSeries
	switch {
	case fh != nil:
		isStale = value.IsStaleNaN(fh.Sum)
		appended, appErr = a.appendFloatHistogram(s, st, t, fh, opts.RejectOutOfOrder)
	case h != nil:
		isStale = value.IsStaleNaN(h.Sum)
		appended, appErr = a.appendHistogram(s, st, t, h, opts.RejectOutOfOrder)
	default:
		isStale = value.IsStaleNaN(v)
		if isStale {
			// If we have added a sample before with this same appender, we
			// can check the previously used type and turn a stale float
			// sample into a stale histogram sample or stale float histogram
			// sample as appropriate. This prevents an unnecessary creation
			// of a new batch. However, since other appenders might append
			// to the same series concurrently, this is not perfect but just
			// an optimization for the more likely case.
			switch a.typesInBatch[s.ref] {
			case stHistogram, stCustomBucketHistogram:
				return a.Append(storage.SeriesRef(s.ref), ls, st, t, 0, &histogram.Histogram{Sum: v}, nil, storage.AOptions{
					RejectOutOfOrder: opts.RejectOutOfOrder,
				})
			case stFloatHistogram, stCustomBucketFloatHistogram:
				return a.Append(storage.SeriesRef(s.ref), ls, st, t, 0, nil, &histogram.FloatHistogram{Sum: v}, storage.AOptions{
					RejectOutOfOrder: opts.RejectOutOfOrder,
				})
			}
			// Note that a series reference not yet in the map will come out
			// as stNone, but since we do not handle that case separately,
			// we do not need to check for the difference between "unknown
			// series" and "known series with stNone".
		}
		appended, appErr = a.appendFloat(s, st, t, v, opts.RejectOutOfOrder)
	}
	// Handle append error, if any.
	if appErr != nil {
		switch {
		case errors.Is(appErr, storage.ErrOutOfOrderSample):
			a.head.metrics.outOfOrderSamples.WithLabelValues(sampleMetricType).Inc()
		case errors.Is(appErr, storage.ErrTooOldSample):
			a.head.metrics.tooOldSamples.WithLabelValues(sampleMetricType).Inc()
		case errors.Is(appErr, errConflictingSample):
			a.head.metrics.duplicateSamples.WithLabelValues(sampleMetricType).Inc()
		}
		return 0, appErr
	}
	s = appended

	if isStale {
		// For stale values we never attempt to process metadata/exemplars, claim the success.
		return storage.SeriesRef(s.ref), nil
	}

	// Append exemplars if any and if storage was configured for it.
	if len(opts.Exemplars) > 0 && a.head.opts.EnableExemplarStorage && a.head.opts.MaxExemplars.Load() > 0 {
		// Currently only exemplars can return partial errors.
		s, partialErr = a.appendExemplars(s, opts.Exemplars)
	}
	if a.head.opts.EnableMetadataWALRecords && !opts.Metadata.IsEmpty() {
		s.Lock()
		metaChanged := metadata.IsZeroHandle(s.meta) || !s.meta.Value().Equals(opts.Metadata)
		if metaChanged {
			// Keep the series until the metadata record is committed or rolled back.
			s.markPendingCommit()
			// No need to call trackSeriesRecord here; the sample append above already
			// tracks any required WAL series record.
		}
		s.Unlock()
		if metaChanged {
			b := a.getCurrentBatch(stNone, s.ref)
			b.metadata = append(b.metadata, record.RefMetadata{
				Ref:  s.ref,
				Type: record.GetMetricType(opts.Metadata.Type),
				Unit: opts.Metadata.Unit,
				Help: opts.Metadata.Help,
			})
			b.metadataSeries = append(b.metadataSeries, s)
		}
	}
	return storage.SeriesRef(s.ref), partialErr
}

// AppendExemplars implements storage.ExemplarAppenderV2.
// The series identified by ref and/or ls MUST already exist (it MUST have been
// appended to via Append in the same or an earlier transaction).
func (a *headAppenderV2) AppendExemplars(ref storage.SeriesRef, ls labels.Labels, exemplars []exemplar.Exemplar) (storage.SeriesRef, error) {
	s := a.head.series.getByID(chunks.HeadSeriesRef(ref))
	if s == nil {
		ls = ls.WithoutEmpty()
		s = a.head.series.getByHash(ls.Hash(), ls)
	}
	if s == nil {
		return 0, fmt.Errorf("unknown HeadSeriesRef when trying to add exemplars: %d: %w", ref, storage.ErrNotFound)
	}
	if hook := a.head.testAfterSeriesLookup; hook != nil {
		hook(s)
	}
	if len(exemplars) == 0 || !a.head.opts.EnableExemplarStorage || a.head.opts.MaxExemplars.Load() <= 0 {
		return storage.SeriesRef(s.ref), nil
	}

	s, err := a.appendExemplars(s, exemplars)
	return storage.SeriesRef(s.ref), err
}

// appendFloat appends v to s, and returns the series the sample was appended to, which
// may differ from s if s was garbage-collected in the meantime (see lockForAppend).
func (a *headAppenderV2) appendFloat(s *memSeries, st, t int64, v float64, fastRejectOOO bool) (*memSeries, error) {
	s, err := a.lockForAppend(s)
	if err != nil {
		return nil, err
	}
	// TODO(codesome): If we definitely know at this point that the sample is ooo, then optimise
	// to skip that sample from the WAL and write only in the WBL.
	isOOO, delta, err := s.appendable(t, v, a.headMaxt, a.minValidTime, a.oooTimeWindow, a.head)
	if errors.Is(err, errExactDuplicateSample) {
		a.recordExactDuplicateAtAppend(s, sampleMetricTypeFloat)
		s.Unlock()
		return s, nil
	}
	if isOOO && fastRejectOOO {
		s.Unlock()
		return nil, storage.ErrOutOfOrderSample
	}
	if err == nil {
		s.markPendingCommit()
		a.trackSeriesRecord(s)
	}
	s.Unlock()
	if delta > 0 {
		a.head.metrics.oooHistogram.Observe(float64(delta) / 1000)
	}
	if err != nil {
		return nil, err
	}

	b := a.getCurrentBatch(stFloat, s.ref)
	b.floats = append(b.floats, record.RefSample{Ref: s.ref, ST: a.zeroOrST(st), T: t, V: v})
	b.floatSeries = append(b.floatSeries, s)
	return s, nil
}

// appendHistogram appends h to s, and returns the series the sample was appended to,
// which may differ from s if s was garbage-collected in the meantime (see lockForAppend).
func (a *headAppenderV2) appendHistogram(s *memSeries, st, t int64, h *histogram.Histogram, fastRejectOOO bool) (*memSeries, error) {
	s, err := a.lockForAppend(s)
	if err != nil {
		return nil, err
	}
	// TODO(codesome): If we definitely know at this point that the sample is ooo, then optimise
	// to skip that sample from the WAL and write only in the WBL.
	isOOO, delta, err := s.appendableHistogram(t, h, a.headMaxt, a.minValidTime, a.oooTimeWindow, a.head)
	if errors.Is(err, errExactDuplicateSample) {
		a.recordExactDuplicateAtAppend(s, sampleMetricTypeHistogram)
		s.Unlock()
		return s, nil
	}
	if isOOO && fastRejectOOO {
		s.Unlock()
		return nil, storage.ErrOutOfOrderSample
	}
	if err == nil {
		s.markPendingCommit()
		a.trackSeriesRecord(s)
	}
	s.Unlock()
	if delta > 0 {
		a.head.metrics.oooHistogram.Observe(float64(delta) / 1000)
	}
	if err != nil {
		return nil, err
	}
	sTyp := stHistogram
	if h.UsesCustomBuckets() {
		sTyp = stCustomBucketHistogram
	}
	b := a.getCurrentBatch(sTyp, s.ref)
	b.histograms = append(b.histograms, record.RefHistogramSample{Ref: s.ref, ST: a.zeroOrST(st), T: t, H: h})
	b.histogramSeries = append(b.histogramSeries, s)
	return s, nil
}

// appendFloatHistogram appends fh to s, and returns the series the sample was appended
// to, which may differ from s if s was garbage-collected in the meantime (see
// lockForAppend).
func (a *headAppenderV2) appendFloatHistogram(s *memSeries, st, t int64, fh *histogram.FloatHistogram, fastRejectOOO bool) (*memSeries, error) {
	s, err := a.lockForAppend(s)
	if err != nil {
		return nil, err
	}
	// TODO(codesome): If we definitely know at this point that the sample is ooo, then optimise
	// to skip that sample from the WAL and write only in the WBL.
	isOOO, delta, err := s.appendableFloatHistogram(t, fh, a.headMaxt, a.minValidTime, a.oooTimeWindow, a.head)
	if errors.Is(err, errExactDuplicateSample) {
		a.recordExactDuplicateAtAppend(s, sampleMetricTypeHistogram)
		s.Unlock()
		return s, nil
	}
	if isOOO && fastRejectOOO {
		s.Unlock()
		return nil, storage.ErrOutOfOrderSample
	}
	if err == nil {
		s.markPendingCommit()
		a.trackSeriesRecord(s)
	}
	s.Unlock()
	if delta > 0 {
		a.head.metrics.oooHistogram.Observe(float64(delta) / 1000)
	}
	if err != nil {
		return nil, err
	}
	sTyp := stFloatHistogram
	if fh.UsesCustomBuckets() {
		sTyp = stCustomBucketFloatHistogram
	}
	b := a.getCurrentBatch(sTyp, s.ref)
	b.floatHistograms = append(b.floatHistograms, record.RefFloatHistogramSample{Ref: s.ref, ST: a.zeroOrST(st), T: t, FH: fh})
	b.floatHistogramSeries = append(b.floatHistogramSeries, s)
	return s, nil
}

// appendExemplars appends the exemplars to s. It returns the series they were
// appended to, which may differ from s if s was garbage-collected in the
// meantime (see reserveSeriesForExemplar).
func (a *headAppenderV2) appendExemplars(s *memSeries, exemplars []exemplar.Exemplar) (*memSeries, error) {
	var errs []storage.ExemplarError
	for i, e := range exemplars {
		// Ensure no empty labels have gotten through.
		e.Labels = e.Labels.WithoutEmpty()
		if err := a.head.exemplars.ValidateExemplar(s.labels(), e); err != nil {
			if !errors.Is(err, storage.ErrDuplicateExemplar) && !errors.Is(err, storage.ErrExemplarsDisabled) {
				// Except duplicates, return partial errors.
				errs = append(errs, storage.ExemplarError{Index: i, Err: err})
				continue
			}
			if !errors.Is(err, storage.ErrOutOfOrderExemplar) {
				a.head.logger.Debug("Error while adding an exemplar on AppendSample", "exemplars", fmt.Sprintf("%+v", e), "err", err)
			}
			continue
		}
		reserved := a.reserveSeriesForExemplar(s, e.Ts)
		if reserved == nil {
			errs = append(errs, storage.ExemplarError{Index: i, Err: fmt.Errorf("unknown HeadSeriesRef when trying to add exemplars: %d: %w", s.ref, storage.ErrNotFound)})
			continue
		}
		s = reserved
		b := a.getCurrentBatch(stNone, s.ref)
		b.exemplars = append(b.exemplars, exemplarWithSeries{s, e})
	}
	if len(errs) > 0 {
		return s, &storage.AppendPartialError{ExemplarErrors: errs}
	}
	return s, nil
}

// NOTE(bwplotka): This feature might be deprecated and removed once PROM-60
// is implemented.
//
// ST is an experimental feature, we don't fail the append on errors, just debug log.
//
// It returns the series the zero sample was appended to, which may differ from s if s was
// garbage-collected in the meantime (see lockForAppend).
func (a *headAppenderV2) bestEffortAppendSTZeroSample(s *memSeries, ls labels.Labels, st, t int64, h *histogram.Histogram, fh *histogram.FloatHistogram) *memSeries {
	// NOTE: Use lset instead of s.lset to avoid locking memSeries. Using s.ref is acceptable without locking.
	if st >= t {
		a.logSTZeroSampleError(ls, st, t, storage.ErrSTNewerThanSample)
		return s
	}
	if st < a.minValidTime {
		a.logSTZeroSampleError(ls, st, t, storage.ErrOutOfBounds)
		return s
	}

	var (
		err      error
		appended *memSeries
	)
	// The zero sample's start timestamp is st too, matching the samples that follow,
	// so ST-capable chunks don't have to encode a start timestamp change.
	switch {
	case fh != nil:
		zeroFloatHistogram := &histogram.FloatHistogram{
			// The STZeroSample represents a counter reset by definition.
			CounterResetHint: histogram.CounterReset,
			// Replicate other fields to avoid needless chunk creation.
			Schema:        fh.Schema,
			ZeroThreshold: fh.ZeroThreshold,
			CustomValues:  fh.CustomValues,
		}
		appended, err = a.appendFloatHistogram(s, st, st, zeroFloatHistogram, true)
	case h != nil:
		zeroHistogram := &histogram.Histogram{
			// The STZeroSample represents a counter reset by definition.
			CounterResetHint: histogram.CounterReset,
			// Replicate other fields to avoid needless chunk creation.
			Schema:        h.Schema,
			ZeroThreshold: h.ZeroThreshold,
			CustomValues:  h.CustomValues,
		}
		appended, err = a.appendHistogram(s, st, st, zeroHistogram, true)
	default:
		appended, err = a.appendFloat(s, st, st, 0, true)
	}

	if err != nil {
		if errors.Is(err, storage.ErrOutOfOrderSample) {
			// OOO errors are common and expected (cumulative). Explicitly ignored.
			return s
		}
		a.logSTZeroSampleError(ls, st, t, err)
		return s
	}
	return appended
}

// logSTZeroSampleError logs at debug level why no zero sample was appended for st.
// It checks the level first, since it runs for every sample of long-running
// counters and building the log arguments allocates.
func (a *headAppenderV2) logSTZeroSampleError(ls labels.Labels, st, t int64, err error) {
	if !a.head.logger.Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	a.head.logger.Debug("Error when appending ST", "series", ls.String(), "st", st, "t", t, "err", err)
}

var (
	_ storage.GetRef             = &headAppenderV2{}
	_ storage.ExemplarAppenderV2 = &headAppenderV2{}
)
