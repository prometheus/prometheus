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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gogo/protobuf/proto"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/snappy"
	"github.com/klauspost/compress/zstd"
	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/timestamp"
	"github.com/prometheus/prometheus/prompb"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/schema"
	"github.com/prometheus/prometheus/storage"
)

type writeHandler struct {
	logger       *slog.Logger
	appendableV2 storage.AppendableV2

	samplesWithInvalidLabelsTotal  prometheus.Counter
	samplesWithUnsortedLabelsTotal prometheus.Counter
	samplesAppendedWithoutMetadata prometheus.Counter

	enableTypeAndUnitLabels bool
	appendMetadata          bool
}

const (
	maxAheadTime = 10 * time.Minute

	// maxRemoteWriteDecodedSize limits compressed and decompressed remote write request bodies.
	// Matches client_golang/exp/api/remote's maxDecodedSize to protect against decompression bombs.
	maxRemoteWriteDecodedSize = 32 * 1024 * 1024
	// rwZstdMaxWindowSize bounds zstd decoder window allocation per RFC 8878/9659.
	rwZstdMaxWindowSize = 8 << 20
	// maxLoggedEncodingLen bounds untrusted Content-Encoding text echoed in logs and 415 bodies.
	maxLoggedEncodingLen = 64

	// TODO(bwplotka): Move gzip and zstd compression constants into client_golang/exp/api/remote.
	gzipCompression remoteapi.Compression = "gzip"
	zstdCompression remoteapi.Compression = "zstd"

	rw1AcceptEncodingHeader = string(remoteapi.SnappyBlockCompression)
	rw2AcceptEncodingHeader = string(remoteapi.SnappyBlockCompression) + ", " + string(gzipCompression) + ", " + string(zstdCompression)
)

type pooledGzipReader struct {
	br bytes.Reader
	gr gzip.Reader
}

type pooledZstdReader struct {
	br  bytes.Reader
	dec *zstd.Decoder
}

var (
	rwGzipReaderPool = sync.Pool{
		New: func() any {
			return &pooledGzipReader{}
		},
	}
	rwZstdDecoderPool = sync.Pool{
		New: func() any {
			// RW2 2.0-rc.7 forbids zstd dictionaries; omitting WithDecoderDicts rejects dictionary frames.
			// WithDecoderConcurrency(1) keeps Reset on *bytes.Reader synchronous with no background goroutines.
			dec, err := zstd.NewReader(
				nil,
				zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderMaxWindow(rwZstdMaxWindowSize),
				zstd.WithDecoderMaxMemory(maxRemoteWriteDecodedSize),
			)
			if err != nil {
				panic(err)
			}
			return &pooledZstdReader{dec: dec}
		},
	}
)

// NewWriteHandler creates a http.Handler that accepts remote write requests with
// the given message in acceptedMsgs and writes them to the provided appendableV2.
// The appendableV2's AppenderV2 must also implement storage.ExemplarAppenderV2.
//
// NOTE(bwplotka): When accepting v2 proto and spec, partial writes are possible
// as per https://prometheus.io/docs/specs/remote_write_spec_2_0/#partial-write.
func NewWriteHandler(logger *slog.Logger, reg prometheus.Registerer, appendableV2 storage.AppendableV2, acceptedMsgs remoteapi.MessageTypes, enableTypeAndUnitLabels, appendMetadata bool) http.Handler {
	if logger == nil {
		logger = promslog.NewNopLogger()
	}
	h := &writeHandler{
		logger:       logger,
		appendableV2: appendableV2,
		samplesWithInvalidLabelsTotal: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Namespace: "prometheus",
			Subsystem: "api",
			Name:      "remote_write_invalid_labels_samples_total",
			Help:      "The total number of received remote write samples and histogram samples which were rejected due to invalid labels.",
		}),
		samplesWithUnsortedLabelsTotal: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Namespace: "prometheus",
			Subsystem: "api",
			Name:      "remote_write_unsorted_labels_samples_total",
			Help:      "The total number of received remote write 1.0 samples and histogram samples whose labels were not sorted.",
		}),
		samplesAppendedWithoutMetadata: promauto.With(reg).NewCounter(prometheus.CounterOpts{
			Namespace: "prometheus",
			Subsystem: "api",
			Name:      "remote_write_without_metadata_appended_samples_total",
			Help:      "The total number of received remote write samples (and histogram samples) which were ingested without corresponding metadata.",
		}),

		enableTypeAndUnitLabels: enableTypeAndUnitLabels,
		appendMetadata:          appendMetadata,
	}
	return remoteapi.NewWriteHandler(
		h,
		acceptedMsgs,
		remoteapi.WithWriteHandlerLogger(logger),
		remoteapi.WithWriteHandlerMiddlewares(remoteWriteDecodeMiddleware(logger, acceptedMsgs)),
	)
}

// parseContentEncoding extracts a single RFC 9110 Section 8.4 content-coding token,
// trimming optional whitespace and ignoring empty list elements per RFC 9110 Section 5.6.1.2.
// It stops as soon as a second non-empty token is encountered to avoid unbounded buffering.
func parseContentEncoding(values []string) (first, second string, multiple bool) {
	for _, v := range values {
		for part := range strings.SplitSeq(v, ",") {
			enc := strings.Trim(part, " \t")
			if enc == "" {
				continue
			}
			if first == "" {
				first = enc
				continue
			}
			return first, enc, true
		}
	}
	return first, "", false
}

// asciiLower lowercases an ASCII token and reports false if s contains any non-ASCII byte.
func asciiLower(s string) (string, bool) {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return "", false
		}
	}
	return strings.ToLower(s), true
}

func truncateEncoding(s string) string {
	if len(s) <= maxLoggedEncodingLen {
		return s
	}
	n := maxLoggedEncodingLen
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// remoteWriteDecodeMiddleware validates Content-Encoding and decompresses remote write request bodies.
// For Remote-Write 1.0 (prometheus.WriteRequest), only snappy block compression is accepted.
// For Remote-Write 2.0-rc.7 (io.prometheus.write.v2.Request), snappy, gzip, and zstd are accepted.
func remoteWriteDecodeMiddleware(logger *slog.Logger, acceptedMsgs remoteapi.MessageTypes) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				next.ServeHTTP(w, r)
				return
			}

			// Validate Content-Type before Content-Encoding so unsupported Content-Type
			// responses carry Accept (and never Accept-Encoding) per RW2 2.0-rc.7, and
			// avoid decompressing requests that will be rejected anyway.
			contentType := r.Header.Get("Content-Type")
			if contentType == "" {
				contentType = appProtoContentType
			}
			msgType, _, err := remoteapi.ParseContentType(contentType)
			if err != nil || !acceptedMsgs.Contains(msgType) {
				next.ServeHTTP(w, r)
				return
			}

			// Default to snappy when Content-Encoding is absent or a single empty header value,
			// preserving remoteapi.SnappyDecodeMiddleware compatibility for zero-value clients.
			rawEncodings := r.Header.Values("Content-Encoding")
			enc := remoteapi.SnappyBlockCompression
			var firstEnc string
			if len(rawEncodings) > 0 && (len(rawEncodings) != 1 || rawEncodings[0] != "") {
				var secondEnc string
				var multiple bool
				firstEnc, secondEnc, multiple = parseContentEncoding(rawEncodings)
				if multiple {
					writeUnsupportedEncoding(w, logger, msgType, truncateEncoding(firstEnc)+", "+truncateEncoding(secondEnc))
					return
				}
				if firstEnc == "" {
					writeUnsupportedEncoding(w, logger, msgType, "empty")
					return
				}
				lower, ok := asciiLower(firstEnc)
				if !ok {
					writeUnsupportedEncoding(w, logger, msgType, firstEnc)
					return
				}
				enc = remoteapi.Compression(lower)
			}

			switch enc {
			case remoteapi.SnappyBlockCompression:
			case gzipCompression, zstdCompression:
				if msgType != remoteapi.WriteV2MessageType {
					writeUnsupportedEncoding(w, logger, msgType, firstEnc)
					return
				}
			default:
				writeUnsupportedEncoding(w, logger, msgType, firstEnc)
				return
			}

			bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxRemoteWriteDecodedSize+1))
			if err != nil {
				logger.Error("Error reading request body", "err", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(bodyBytes) > maxRemoteWriteDecodedSize {
				logger.Error("Request body exceeds the limit", "limitBytes", maxRemoteWriteDecodedSize)
				http.Error(w, fmt.Sprintf("request body exceeds the %d bytes limit", maxRemoteWriteDecodedSize), http.StatusRequestEntityTooLarge)
				return
			}

			var decompressed []byte
			switch enc {
			case remoteapi.SnappyBlockCompression:
				decompressed, err = decodeSnappyBody(bodyBytes, maxRemoteWriteDecodedSize)
			case gzipCompression:
				decompressed, err = decodeGzipBody(bodyBytes, maxRemoteWriteDecodedSize)
			case zstdCompression:
				decompressed, err = decodeZstdBody(bodyBytes, maxRemoteWriteDecodedSize)
			}
			if err != nil {
				logger.Error("Error decoding remote write request body", "encoding", enc, "err", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}

			r.Body = io.NopCloser(bytes.NewReader(decompressed))
			r.ContentLength = int64(len(decompressed))
			r.Header.Del("Content-Encoding")
			next.ServeHTTP(w, r)
		})
	}
}

func writeUnsupportedEncoding(w http.ResponseWriter, logger *slog.Logger, msgType remoteapi.WriteMessageType, got string) {
	acceptEnc := rw2AcceptEncodingHeader
	if msgType == remoteapi.WriteV1MessageType {
		acceptEnc = rw1AcceptEncodingHeader
	}
	err := fmt.Errorf("%s encoding (compression) is not accepted by this server; accepted encodings: %s", truncateEncoding(got), acceptEnc)
	logger.Error("Error decoding remote write request", "err", err)
	w.Header().Set("Accept-Encoding", acceptEnc)
	http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
}

func decodeSnappyBody(src []byte, maxSize int) ([]byte, error) {
	decodedSize, err := snappy.DecodedLen(src)
	if err != nil {
		return nil, err
	}
	if decodedSize > maxSize {
		return nil, fmt.Errorf("decoded size exceeds the %d bytes limit", maxSize)
	}
	return snappy.Decode(nil, src)
}

func readLimited(r io.Reader, maxSize int) ([]byte, error) {
	decompressed, err := io.ReadAll(io.LimitReader(r, int64(maxSize)+1))
	if err != nil {
		return nil, err
	}
	if len(decompressed) > maxSize {
		return nil, fmt.Errorf("decoded size exceeds the %d bytes limit", maxSize)
	}
	return decompressed, nil
}

func decodeGzipBody(src []byte, maxSize int) ([]byte, error) {
	entry := rwGzipReaderPool.Get().(*pooledGzipReader)
	entry.br.Reset(src)
	defer func() {
		// Release src before returning to pool so large request buffers are not pinned.
		entry.br.Reset(nil)
		rwGzipReaderPool.Put(entry)
	}()

	if err := entry.gr.Reset(&entry.br); err != nil {
		return nil, err
	}

	decompressed, err := readLimited(&entry.gr, maxSize)
	if err != nil {
		_ = entry.gr.Close()
		return nil, err
	}
	if err := entry.gr.Close(); err != nil {
		return nil, err
	}
	return decompressed, nil
}

// decodeZstdBody decodes zstd input via the synchronous streaming Reader path rather than
// DecodeAll, which enforces WithDecoderMaxMemory per frame when Frame_Content_Size is omitted.
func decodeZstdBody(src []byte, maxSize int) (_ []byte, err error) {
	if len(src) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	entry := rwZstdDecoderPool.Get().(*pooledZstdReader)
	entry.br.Reset(src)
	defer func() {
		// Release src before pooling, and drop decoders after errors so oversized window rings are not retained.
		_ = entry.dec.Reset(nil)
		entry.br.Reset(nil)
		if err == nil {
			rwZstdDecoderPool.Put(entry)
		}
	}()

	if err = entry.dec.Reset(&entry.br); err != nil {
		return nil, err
	}
	return readLimited(entry.dec, maxSize)
}

// isHistogramValidationError checks if the error is a native histogram validation error.
func isHistogramValidationError(err error) bool {
	var e histogram.Error
	return errors.As(err, &e)
}

func labelProtosOutOfOrder(lbls []prompb.Label) (current, previous string, ok bool) {
	for i, lbl := range lbls {
		if i > 0 && lbl.Name < previous {
			return lbl.Name, previous, true
		}
		previous = lbl.Name
	}
	return "", "", false
}

func labelRefsOutOfOrder(labelRefs []uint32, symbols []string) (current, previous string, ok bool) {
	for i := 0; i < len(labelRefs); i += 2 {
		name := symbols[labelRefs[i]]
		if i > 0 && name < previous {
			return name, previous, true
		}
		previous = name
	}
	return "", "", false
}

// Store implements remoteapi.writeStorage interface.
// WriteMode is currently ignored because the receiver accepts all modes and avoids the overhead of validating
// sender-side mode constraints.
// TODO(bwplotka): Consider optimizing ingestion when stateless or stateless-st mode is specified.
// TODO(bwplotka): Improve remoteapi.Store API. Right now it's confusing if PRWv1 flows should use WriteResponse or not.
// If it's not filled, it will be "confirmed zero" which caused partial error reporting on client side in the past.
// Temporary fix was done to only care about WriteResponse stats for PRW2 (see https://github.com/prometheus/client_golang/pull/1927
// but better approach would be to only confirm if explicit stats were injected.
func (h *writeHandler) Store(r *http.Request, msgType remoteapi.WriteMessageType, _ remoteapi.WriteMode) (*remoteapi.WriteResponse, error) {
	// Store receives request with decompressed content in body.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		h.logger.Error("Error reading remote write request body", "err", err.Error())
		return nil, err
	}

	wr := remoteapi.NewWriteResponse()
	if msgType == remoteapi.WriteV1MessageType {
		// PRW 1.0 flow has different proto message and no partial write handling.
		var req prompb.WriteRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			// TODO(bwplotka): Add more context to responded error?
			h.logger.Error("Error decoding v1 remote write request", "protobuf_message", msgType, "err", err.Error())
			wr.SetStatusCode(http.StatusBadRequest)
			return wr, err
		}
		if err = h.write(r.Context(), &req); err != nil {
			switch {
			case errors.Is(err, storage.ErrOutOfOrderSample), errors.Is(err, storage.ErrOutOfBounds), errors.Is(err, storage.ErrDuplicateSampleForTimestamp), errors.Is(err, storage.ErrTooOldSample):
				// Indicated an out-of-order sample is a bad request to prevent retries.
				wr.SetStatusCode(http.StatusBadRequest)
				return wr, err
			case isHistogramValidationError(err):
				wr.SetStatusCode(http.StatusBadRequest)
				return wr, err
			default:
				wr.SetStatusCode(http.StatusInternalServerError)
				return wr, err
			}
		}
		return wr, nil
	}

	// Remote Write 2.x proto message handling.
	var req writev2.Request
	if err := proto.Unmarshal(body, &req); err != nil {
		// TODO(bwplotka): Add more context to responded error?
		h.logger.Error("Error decoding v2 remote write request", "protobuf_message", msgType, "err", err.Error())
		wr.SetStatusCode(http.StatusBadRequest)
		return wr, err
	}

	respStats, errHTTPCode, err := h.writeV2(r.Context(), &req)
	// Add stats required X-Prometheus-Remote-Write-Written-* response headers.
	wr.Add(respStats)
	if err != nil {
		wr.SetStatusCode(errHTTPCode)
		return wr, err
	}
	// Advertise supported Content-Encoding values on 2xx RW2 responses per 2.0-rc.7.
	wr.SetExtraHeader("Accept-Encoding", rw2AcceptEncodingHeader)
	return wr, nil
}

func (h *writeHandler) write(ctx context.Context, req *prompb.WriteRequest) (err error) {
	outOfOrderExemplarErrs := 0
	samplesWithInvalidLabels := 0
	samplesWithUnsortedLabels := 0
	samplesAppended := 0

	appV2 := h.appendableV2.AppenderV2(ctx)
	defer func() {
		if err != nil {
			_ = appV2.Rollback()
			return
		}
		err = appV2.Commit()
		if err == nil {
			h.samplesAppendedWithoutMetadata.Add(float64(samplesAppended))
			h.samplesWithUnsortedLabelsTotal.Add(float64(samplesWithUnsortedLabels))
		}
	}()

	exemplarApp, ok := appV2.(storage.ExemplarAppenderV2)
	if !ok {
		return fmt.Errorf("remote write 1.0 receiver requires a storage.ExemplarAppenderV2, got %T", appV2)
	}
	app := newTimeLimitExemplarAppenderV2(exemplarApp, timestamp.FromTime(time.Now().Add(maxAheadTime)))

	b := labels.NewScratchBuilder(0)
	exemplars := make([]exemplar.Exemplar, 0, 1)
	for _, ts := range req.Timeseries {
		if _, _, outOfOrder := labelProtosOutOfOrder(ts.Labels); outOfOrder {
			// Remote write 1.0 receivers have historically normalized these
			// labels. Preserve that behavior while exposing non-compliant senders.
			samplesWithUnsortedLabels += len(ts.Samples) + len(ts.Histograms)
		}
		ls := ts.ToLabels(&b, nil)

		// TODO(bwplotka): Even as per 1.0 spec, this should be a 400 error, while other samples are
		// potentially written. Perhaps unify with fixed writeV2 implementation a bit.
		if !ls.Has(labels.MetricName) || !ls.IsValid(model.UTF8Validation) {
			h.logger.Warn("Invalid metric names or labels", "got", ls.String())
			samplesWithInvalidLabels++
			continue
		} else if duplicateLabel, hasDuplicate := ls.HasDuplicateLabelNames(); hasDuplicate {
			h.logger.Warn("Invalid labels for series.", "labels", ls.String(), "duplicated_label", duplicateLabel)
			samplesWithInvalidLabels++
			continue
		}

		ref, err := h.appendV1Samples(app, ts.Samples, ls)
		if err != nil {
			return err
		}
		samplesAppended += len(ts.Samples)

		ref, err = h.appendV1Histograms(app, ts.Histograms, ls, ref)
		if err != nil {
			return err
		}
		samplesAppended += len(ts.Histograms)

		if len(ts.Exemplars) > 0 {
			exemplars = exemplars[:0]
			for _, ep := range ts.Exemplars {
				exemplars = append(exemplars, ep.ToExemplar(&b, nil))
			}
			// AppendExemplars requires exemplars sorted by timestamp.
			slices.SortFunc(exemplars, exemplar.Compare)
			if _, err := app.AppendExemplars(ref, ls, exemplars); err != nil {
				if pErr, ok := errors.AsType[*storage.AppendPartialError](err); ok {
					for _, eErr := range pErr.ExemplarErrors {
						if errors.Is(eErr, storage.ErrOutOfOrderExemplar) {
							outOfOrderExemplarErrs++
						}
					}
				}
				// Since exemplar storage is still experimental, we don't fail the request on ingestion errors.
				h.logger.Debug("Error while adding exemplars", "series", ls.String(), "exemplars", fmt.Sprintf("%+v", exemplars), "err", err)
			}
		}
	}

	if outOfOrderExemplarErrs > 0 {
		h.logger.Warn("Error on ingesting out-of-order exemplars", "num_dropped", outOfOrderExemplarErrs)
	}
	if samplesWithInvalidLabels > 0 {
		h.samplesWithInvalidLabelsTotal.Add(float64(samplesWithInvalidLabels))
	}
	return nil
}

func (h *writeHandler) appendV1Samples(app storage.AppenderV2, ss []prompb.Sample, ls labels.Labels) (ref storage.SeriesRef, err error) {
	for _, s := range ss {
		ref, err = app.Append(ref, ls, 0, s.GetTimestamp(), s.GetValue(), nil, nil, storage.AOptions{})
		if err != nil && !errors.Is(err, (*storage.AppendPartialError)(nil)) {
			if errors.Is(err, storage.ErrOutOfOrderSample) ||
				errors.Is(err, storage.ErrOutOfBounds) ||
				errors.Is(err, storage.ErrDuplicateSampleForTimestamp) ||
				errors.Is(err, storage.ErrTooOldSample) {
				h.logger.Error("Out of order sample from remote write", "err", err.Error(), "series", ls.String(), "timestamp", s.Timestamp)
			}
			return ref, err
		}
	}
	return ref, nil
}

func (h *writeHandler) appendV1Histograms(app storage.AppenderV2, hh []prompb.Histogram, ls labels.Labels, ref storage.SeriesRef) (_ storage.SeriesRef, err error) {
	for _, hp := range hh {
		if hp.IsFloatHistogram() {
			ref, err = app.Append(ref, ls, 0, hp.Timestamp, 0, nil, hp.ToFloatHistogram(), storage.AOptions{})
		} else {
			ref, err = app.Append(ref, ls, 0, hp.Timestamp, 0, hp.ToIntHistogram(), nil, storage.AOptions{})
		}
		if err != nil && !errors.Is(err, (*storage.AppendPartialError)(nil)) {
			// Although Append does not currently return ErrDuplicateSampleForTimestamp for histograms there is
			// a note indicating its inclusion in the future.
			if errors.Is(err, storage.ErrOutOfOrderSample) ||
				errors.Is(err, storage.ErrOutOfBounds) ||
				errors.Is(err, storage.ErrDuplicateSampleForTimestamp) ||
				errors.Is(err, storage.ErrTooOldSample) {
				h.logger.Error("Out of order histogram from remote write", "err", err.Error(), "series", ls.String(), "timestamp", hp.Timestamp)
			}
			return ref, err
		}
	}
	return ref, nil
}

// writeV2 is similar to write, but it works with v2 proto message,
// allows partial 4xx writes and gathers statistics.
//
// writeV2 returns the statistics.
// In error cases, writeV2, also returns statistics, but also the error that
// should be propagated to the remote write sender and httpCode to use for status.
//
// NOTE(bwplotka): TSDB storage is NOT idempotent, so we don't allow "partial retry-able" errors.
// Once we have 5xx type of error, we immediately stop and rollback all appends.
func (h *writeHandler) writeV2(ctx context.Context, req *writev2.Request) (_ remoteapi.WriteResponseStats, errHTTPCode int, _ error) {
	appV2 := h.appendableV2.AppenderV2(ctx)
	exemplarApp, ok := appV2.(storage.ExemplarAppenderV2)
	if !ok {
		_ = appV2.Rollback()
		return remoteapi.WriteResponseStats{}, http.StatusInternalServerError, fmt.Errorf("remote write 2.x receiver requires a storage.ExemplarAppenderV2, got %T", appV2)
	}
	app := newTimeLimitExemplarAppenderV2(exemplarApp, timestamp.FromTime(time.Now().Add(maxAheadTime)))

	s := remoteapi.WriteResponseStats{}
	samplesWithoutMetadata, errHTTPCode, err := h.appendV2(app, req, &s)
	if err != nil {
		if errHTTPCode/5 == 100 {
			// On 5xx, we always rollback, because we expect
			// sender to retry and TSDB is not idempotent.
			if rerr := app.Rollback(); rerr != nil {
				h.logger.Error("writev2 rollback failed on retry-able error", "err", rerr)
			}
			return remoteapi.WriteResponseStats{}, errHTTPCode, err
		}

		// Non-retriable (e.g. bad request error case). Can be partially written.
		commitErr := app.Commit()
		if commitErr != nil {
			// Bad requests does not matter as we have internal error (retryable).
			return remoteapi.WriteResponseStats{}, http.StatusInternalServerError, commitErr
		}
		// Bad request error happened, but rest of data (if any) was written.
		h.samplesAppendedWithoutMetadata.Add(float64(samplesWithoutMetadata))
		return s, errHTTPCode, err
	}

	// All good just commit.
	if err := app.Commit(); err != nil {
		return remoteapi.WriteResponseStats{}, http.StatusInternalServerError, err
	}
	h.samplesAppendedWithoutMetadata.Add(float64(samplesWithoutMetadata))
	return s, 0, nil
}

func (h *writeHandler) appendV2(app *timeLimitExemplarAppenderV2, req *writev2.Request, rs *remoteapi.WriteResponseStats) (samplesWithoutMetadata, errHTTPCode int, err error) {
	var (
		badRequestErrs                                   []error
		outOfOrderExemplarErrs, samplesWithInvalidLabels int

		b         = labels.NewScratchBuilder(0)
		exemplars = make([]exemplar.Exemplar, 0, 1)
	)
	for _, ts := range req.Timeseries {
		ls, err := ts.ToLabels(&b, req.Symbols)
		if err != nil {
			badRequestErrs = append(badRequestErrs, fmt.Errorf("parsing labels for series %v: %w", ts.LabelsRefs, err))
			samplesWithInvalidLabels += len(ts.Samples) + len(ts.Histograms)
			continue
		}
		// Safe only after ts.ToLabels above: that rejects odd-length refs,
		// out-of-range symbol indexes, and duplicate names. Reordering these
		// checks could turn a malformed request into an index panic instead of a 400.
		// Remote write 2.0 rejects unsorted labels rather than normalizing them
		// (unlike the 1.0 path, which historically sorts and counts).
		if current, previous, outOfOrder := labelRefsOutOfOrder(ts.LabelsRefs, req.Symbols); outOfOrder {
			badRequestErrs = append(badRequestErrs, fmt.Errorf("labels are not sorted lexicographically: label name %q is not after %q", current, previous))
			samplesWithInvalidLabels += len(ts.Samples) + len(ts.Histograms)
			continue
		}

		m, err := ts.ToMetadata(req.Symbols)
		if err != nil {
			badRequestErrs = append(badRequestErrs, fmt.Errorf("parsing metadata for series %v: %w", ts.LabelsRefs, err))
			continue
		}
		if h.enableTypeAndUnitLabels && (m.Type != model.MetricTypeUnknown || m.Unit != "") {
			slb := labels.NewScratchBuilder(ls.Len() + 2) // +2 for __type__ and __unit__
			ls.Range(func(l labels.Label) {
				// Skip __type__ and __unit__ labels if they exist in the incoming labels.
				// They will be added from metadata to avoid duplicates.
				if l.Name != model.MetricTypeLabel && l.Name != model.MetricUnitLabel {
					slb.Add(l.Name, l.Value)
				}
			})
			schema.Metadata{Type: m.Type, Unit: m.Unit}.AddToLabels(&slb)
			slb.Sort()
			ls = slb.Labels()
		}

		// Validate series labels early.
		// NOTE(bwplotka): While spec allows UTF-8, Prometheus Receiver may impose
		// specific limits and follow https://prometheus.io/docs/specs/remote_write_spec_2_0/#invalid-samples case.
		if !ls.Has(labels.MetricName) || !ls.IsValid(model.UTF8Validation) {
			badRequestErrs = append(badRequestErrs, fmt.Errorf("invalid metric name or labels, got %v", ls.String()))
			samplesWithInvalidLabels += len(ts.Samples) + len(ts.Histograms)
			continue
		} else if duplicateLabel, hasDuplicate := ls.HasDuplicateLabelNames(); hasDuplicate {
			badRequestErrs = append(badRequestErrs, fmt.Errorf("invalid labels for series, labels %v, duplicated label %s", ls.String(), duplicateLabel))
			samplesWithInvalidLabels += len(ts.Samples) + len(ts.Histograms)
			continue
		}

		// Validate that the TimeSeries has at least one sample or histogram.
		if len(ts.Samples) == 0 && len(ts.Histograms) == 0 {
			badRequestErrs = append(badRequestErrs, fmt.Errorf("TimeSeries must contain at least one sample or histogram for series %v", ls.String()))
			continue
		}

		allSamplesSoFar := rs.AllSamples()
		var ref storage.SeriesRef
		// Only attach metadata if the metadata-wal-records feature is enabled; without it,
		// metadata is not persisted to WAL. It's attached to every sample/histogram append
		// of the series; implementations only persist a metadata WAL record when it changed.
		opts := storage.AOptions{}
		if h.appendMetadata {
			opts.Metadata = m
		}
		for _, s := range ts.Samples {
			ref, err = app.Append(ref, ls, s.StartTimestamp, s.GetTimestamp(), s.GetValue(), nil, nil, opts)
			if _, err = h.handleV2PartialErr(err, ls, &outOfOrderExemplarErrs, &badRequestErrs); err == nil {
				rs.Samples++
				continue
			}

			// Handle append error.
			if errors.Is(err, storage.ErrOutOfOrderSample) ||
				errors.Is(err, storage.ErrOutOfBounds) ||
				errors.Is(err, storage.ErrDuplicateSampleForTimestamp) ||
				errors.Is(err, storage.ErrTooOldSample) {
				// TODO(bwplotka): Not too spammy log?
				h.logger.Error("Out of order sample from remote write", "err", err.Error(), "series", ls.String(), "timestamp", s.Timestamp)
				badRequestErrs = append(badRequestErrs, fmt.Errorf("%w for series %v", err, ls.String()))
				continue
			}
			return 0, http.StatusInternalServerError, err
		}

		// Native Histograms.
		for _, hp := range ts.Histograms {
			if hp.IsFloatHistogram() {
				ref, err = app.Append(ref, ls, hp.StartTimestamp, hp.Timestamp, 0, nil, hp.ToFloatHistogram(), opts)
			} else {
				ref, err = app.Append(ref, ls, hp.StartTimestamp, hp.Timestamp, 0, hp.ToIntHistogram(), nil, opts)
			}
			if _, err = h.handleV2PartialErr(err, ls, &outOfOrderExemplarErrs, &badRequestErrs); err == nil {
				rs.Histograms++
				continue
			}
			// Handle append error.
			// Although Append does not currently return ErrDuplicateSampleForTimestamp for histograms there is
			// a note indicating its inclusion in the future.
			if errors.Is(err, storage.ErrOutOfOrderSample) ||
				errors.Is(err, storage.ErrOutOfBounds) ||
				errors.Is(err, storage.ErrDuplicateSampleForTimestamp) ||
				errors.Is(err, storage.ErrTooOldSample) {
				// TODO(bwplotka): Not too spammy log?
				h.logger.Error("Out of order histogram from remote write", "err", err.Error(), "series", ls.String(), "timestamp", hp.Timestamp)
				badRequestErrs = append(badRequestErrs, fmt.Errorf("%w for series %v", err, ls.String()))
				continue
			}
			if isHistogramValidationError(err) {
				h.logger.Error("Invalid histogram received", "err", err.Error(), "series", ls.String(), "timestamp", hp.Timestamp)
				badRequestErrs = append(badRequestErrs, fmt.Errorf("%w for series %v", err, ls.String()))
				continue
			}
			return 0, http.StatusInternalServerError, err
		}

		if m.IsEmpty() {
			samplesWithoutMetadata += rs.AllSamples() - allSamplesSoFar
		}

		// Exemplars.
		if len(ts.Exemplars) > 0 {
			exemplars = exemplars[:0]
			for _, ep := range ts.Exemplars {
				e, err := ep.ToExemplar(&b, req.Symbols)
				if err != nil {
					badRequestErrs = append(badRequestErrs, fmt.Errorf("parsing exemplar for series %v: %w", ls.String(), err))
					continue
				}
				exemplars = append(exemplars, e)
			}
			if len(exemplars) > 0 {
				// AppendExemplars requires exemplars sorted by timestamp.
				slices.SortFunc(exemplars, exemplar.Compare)

				_, err := app.AppendExemplars(ref, ls, exemplars)
				failedExemplars, err := h.handleV2PartialErr(err, ls, &outOfOrderExemplarErrs, &badRequestErrs)
				if err != nil {
					h.logger.Error("failed to ingest exemplars, emitting error log, but no error for PRW caller", "err", err.Error(), "series", ls.String())
				} else {
					rs.Exemplars += max(0, len(exemplars)-failedExemplars)
				}
			}
		}
	}

	if outOfOrderExemplarErrs > 0 {
		h.logger.Warn("Error on ingesting out-of-order exemplars", "num_dropped", outOfOrderExemplarErrs)
	}
	h.samplesWithInvalidLabelsTotal.Add(float64(samplesWithInvalidLabels))

	if len(badRequestErrs) == 0 {
		return samplesWithoutMetadata, 0, nil
	}
	// TODO(bwplotka): Better concat formatting? Perhaps add size limit?
	return samplesWithoutMetadata, http.StatusBadRequest, errors.Join(badRequestErrs...)
}

// handleV2PartialErr checks if err is a storage.AppendPartialError. If so, it logs
// and records any exemplar errors, and returns the number of failed exemplars
// along with a nil error (since a partial error indicates the sample or histogram
// itself was appended). Otherwise, it returns 0 and the original err.
func (h *writeHandler) handleV2PartialErr(err error, ls labels.Labels, outOfOrderExemplarErrs *int, badRequestErrs *[]error) (failedExemplars int, _ error) {
	if err == nil || !errors.Is(err, (*storage.AppendPartialError)(nil)) {
		return 0, err
	}
	pErr, ok := errors.AsType[*storage.AppendPartialError](err)
	if !ok {
		return 0, err
	}
	for _, eErr := range pErr.ExemplarErrors {
		if errors.Is(eErr, storage.ErrOutOfOrderExemplar) {
			*outOfOrderExemplarErrs++
			*badRequestErrs = append(*badRequestErrs, fmt.Errorf("%w for series %v", eErr, ls.String()))
			continue
		}
		// TODO(bwplotka): Add strict mode which would trigger rollback of everything if needed.
		// For now we keep the previously released flow (just error not debug level) of dropping them without rollback and 5xx.
		h.logger.Error("failed to ingest exemplar, emitting error log, but no error for PRW caller", "err", eErr.Error(), "series", ls.String())
	}
	return len(pErr.ExemplarErrors), nil
}

// timeLimitAppenderV2 ensures maxTime on appended samples, histograms and inlined exemplars.
type timeLimitAppenderV2 struct {
	storage.AppenderV2

	maxTime int64
}

func (app *timeLimitAppenderV2) Append(ref storage.SeriesRef, ls labels.Labels, st, t int64, v float64, h *histogram.Histogram, fh *histogram.FloatHistogram, opts storage.AOptions) (storage.SeriesRef, error) {
	if t > app.maxTime {
		return 0, fmt.Errorf("%w: timestamp is too far in the future", storage.ErrOutOfBounds)
	}

	if h != nil && histogram.IsExponentialSchemaReserved(h.Schema) && h.Schema > histogram.ExponentialSchemaMax {
		if err := h.ReduceResolution(histogram.ExponentialSchemaMax); err != nil {
			return 0, err
		}
	}
	if fh != nil && histogram.IsExponentialSchemaReserved(fh.Schema) && fh.Schema > histogram.ExponentialSchemaMax {
		if err := fh.ReduceResolution(histogram.ExponentialSchemaMax); err != nil {
			return 0, err
		}
	}

	var partialErr *storage.AppendPartialError
	if len(opts.Exemplars) > 0 {
		opts.Exemplars, partialErr = app.limitExemplars(opts.Exemplars)
	}
	ref, err := app.AppenderV2.Append(ref, ls, st, t, v, h, fh, opts)
	partialErr, err = partialErr.Handle(err)
	if err != nil {
		return ref, err
	}
	return ref, partialErr.ToError()
}

// limitExemplars returns the exemplars that are not too far in the future, and
// reports the index of each one it drops. Exemplars are sorted by timestamp, so the
// dropped ones come last and the kept ones keep their indexes.
func (app *timeLimitAppenderV2) limitExemplars(exemplars []exemplar.Exemplar) ([]exemplar.Exemplar, *storage.AppendPartialError) {
	var (
		futureErrs []storage.ExemplarError
		valid      = exemplars
	)
	for i, e := range exemplars {
		if e.Ts > app.maxTime {
			if futureErrs == nil {
				valid = make([]exemplar.Exemplar, 0, len(exemplars)-1)
				valid = append(valid, exemplars[:i]...)
			}
			futureErrs = append(futureErrs, storage.ExemplarError{
				Index: i,
				Err:   fmt.Errorf("%w: timestamp is too far in the future", storage.ErrOutOfBounds),
			})
			continue
		}
		if futureErrs != nil {
			valid = append(valid, e)
		}
	}
	if len(futureErrs) == 0 {
		return valid, nil
	}
	return valid, &storage.AppendPartialError{ExemplarErrors: futureErrs}
}

// timeLimitExemplarAppenderV2 ensures maxTime on appended samples, histograms and exemplars.
type timeLimitExemplarAppenderV2 struct {
	timeLimitAppenderV2
	exApp storage.ExemplarAppenderV2
}

func newTimeLimitExemplarAppenderV2(app storage.ExemplarAppenderV2, maxTime int64) *timeLimitExemplarAppenderV2 {
	return &timeLimitExemplarAppenderV2{
		timeLimitAppenderV2: timeLimitAppenderV2{AppenderV2: app, maxTime: maxTime},
		exApp:               app,
	}
}

// AppendExemplars rejects exemplars that are too far in the future, same as Append does
// for samples, before delegating the rest to the wrapped ExemplarAppenderV2.
func (app *timeLimitExemplarAppenderV2) AppendExemplars(ref storage.SeriesRef, ls labels.Labels, exemplars []exemplar.Exemplar) (storage.SeriesRef, error) {
	valid, partialErr := app.limitExemplars(exemplars)
	if len(valid) == 0 {
		return ref, partialErr.ToError()
	}

	ref, err := app.exApp.AppendExemplars(ref, ls, valid)
	partialErr, err = partialErr.Handle(err)
	if err != nil {
		return ref, err
	}
	return ref, partialErr.ToError()
}
