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
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/golang/snappy"
	"github.com/google/go-cmp/cmp"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/client_golang/prometheus"
	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/prompb"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb"
	"github.com/prometheus/prometheus/util/compression"
	"github.com/prometheus/prometheus/util/testutil"
)

func TestRemoteWriteHandlerHeadersHandling_V1Message(t *testing.T) {
	payload, _, _, err := buildWriteRequest(nil, writeRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)

	for _, tc := range []struct {
		name         string
		reqHeaders   map[string]string
		expectedCode int
	}{
		// Generally Prometheus 1.0 Receiver never checked for existence of the headers, so
		// we keep things permissive.
		{
			name: "correct PRW 1.0 headers",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType],
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "missing remote write version",
			reqHeaders: map[string]string{
				"Content-Type":     remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType],
				"Content-Encoding": compression.Snappy,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name:         "no headers",
			reqHeaders:   map[string]string{},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "missing content-type",
			reqHeaders: map[string]string{
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "missing content-encoding",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType],
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "wrong content-type",
			reqHeaders: map[string]string{
				"Content-Type":           "yolo",
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusUnsupportedMediaType,
		},
		{
			name: "wrong content-type2",
			reqHeaders: map[string]string{
				"Content-Type":           appProtoContentType + ";proto=yolo",
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusUnsupportedMediaType,
		},
		{
			name: "not supported content-encoding (zstd on v1)",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType],
				"Content-Encoding":       "zstd",
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusUnsupportedMediaType,
		},
		{
			name: "not supported content-encoding (gzip on v1)",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType],
				"Content-Encoding":       "gzip",
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusUnsupportedMediaType,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)
			for k, v := range tc.reqHeaders {
				req.Header.Set(k, v)
			}

			appendable := &mockAppendable{}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			out, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, tc.expectedCode, resp.StatusCode, string(out))
			if tc.expectedCode/100 == 2 {
				require.Empty(t, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, resp.Header.Get("Accept"))
			}
		})
	}
}

func TestRemoteWriteHandlerHeadersHandling_V2Message(t *testing.T) {
	payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), writeV2RequestFixture.Timeseries, writeV2RequestFixture.Symbols, nil, nil, nil, "snappy")
	require.NoError(t, err)

	const expectedV2Accept = "application/x-protobuf;proto=io.prometheus.write.v2.Request, application/x-protobuf;proto=io.prometheus.write.v2.Request;mode=none, application/x-protobuf;proto=io.prometheus.write.v2.Request;mode=stateless, application/x-protobuf;proto=io.prometheus.write.v2.Request;mode=stateless-st"

	for _, tc := range []struct {
		name                   string
		reqHeaders             map[string]string
		expectedCode           int
		expectedError          string
		expectedAccept         string
		expectedAcceptEncoding string
	}{
		{
			name: "correct PRW 2.0 headers",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType],
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "correct PRW 2.0 headers with none mode",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType] + ";mode=none",
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "correct PRW 2.0 headers with stateless mode",
			reqHeaders: map[string]string{
				"Content-Type":           remoteapi.ContentTypeHeader(remoteapi.WriteV2MessageType, remoteapi.WriteModeStateless),
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "correct PRW 2.0 headers with stateless-st mode",
			reqHeaders: map[string]string{
				"Content-Type":           remoteapi.ContentTypeHeader(remoteapi.WriteV2MessageType, remoteapi.WriteModeStatelessST),
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "correct PRW 2.0 headers with RFC 9110 whitespace and case-insensitive params",
			reqHeaders: map[string]string{
				"Content-Type":           "application/x-protobuf; PROTO=\"io.prometheus.write.v2.Request\"; MODE=stateless",
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent,
		},
		{
			name: "missing remote write version",
			reqHeaders: map[string]string{
				"Content-Type":     remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType],
				"Content-Encoding": compression.Snappy,
			},
			expectedCode: http.StatusNoContent, // We don't check for now.
		},
		{
			name:           "no headers",
			reqHeaders:     map[string]string{},
			expectedCode:   http.StatusUnsupportedMediaType,
			expectedError:  "prometheus.WriteRequest protobuf message is not accepted by this server; only accepts io.prometheus.write.v2.Request",
			expectedAccept: expectedV2Accept,
		},
		{
			name: "missing content-type",
			reqHeaders: map[string]string{
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			// This only gives 415, because we explicitly only support 2.0. If we supported both
			// (default) it would be empty message parsed and ok response.
			// This is perhaps better, than 415 for previously working 1.0 flow with
			// no content-type.
			expectedCode:   http.StatusUnsupportedMediaType,
			expectedError:  "prometheus.WriteRequest protobuf message is not accepted by this server; only accepts io.prometheus.write.v2.Request",
			expectedAccept: expectedV2Accept,
		},
		{
			name: "missing content-encoding",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType],
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode: http.StatusNoContent, // Similar to 1.0 impl, we default to Snappy, so it works.
		},
		{
			name: "wrong content-type",
			reqHeaders: map[string]string{
				"Content-Type":           "yolo",
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode:   http.StatusUnsupportedMediaType,
			expectedError:  "expected application/x-protobuf as the first (media) part, got yolo content-type",
			expectedAccept: expectedV2Accept,
		},
		{
			name: "wrong content-type2",
			reqHeaders: map[string]string{
				"Content-Type":           appProtoContentType + ";proto=yolo",
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode:   http.StatusUnsupportedMediaType,
			expectedError:  "got application/x-protobuf;proto=yolo content type; unknown type for remote write protobuf message yolo, supported: prometheus.WriteRequest, io.prometheus.write.v2.Request",
			expectedAccept: expectedV2Accept,
		},
		{
			name: "unknown mode",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType] + ";mode=unknown",
				"Content-Encoding":       compression.Snappy,
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode:   http.StatusUnsupportedMediaType,
			expectedError:  "got application/x-protobuf;proto=io.prometheus.write.v2.Request;mode=unknown content type; unknown remote write mode \"unknown\", supported: none, stateless, stateless-st",
			expectedAccept: expectedV2Accept,
		},
		{
			name: "not supported content-encoding",
			reqHeaders: map[string]string{
				"Content-Type":           remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType],
				"Content-Encoding":       "deflate",
				RemoteWriteVersionHeader: RemoteWriteVersion20HeaderValue,
			},
			expectedCode:           http.StatusUnsupportedMediaType,
			expectedError:          "deflate encoding (compression) is not accepted by this server; accepted encodings: snappy, gzip, zstd",
			expectedAcceptEncoding: rw2AcceptEncodingHeader,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)
			for k, v := range tc.reqHeaders {
				req.Header.Set(k, v)
			}

			appendable := &mockAppendable{}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV2MessageType}, false, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			out, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			_ = resp.Body.Close()
			require.Equal(t, tc.expectedCode, resp.StatusCode, string(out))
			if tc.expectedCode/100 == 2 {
				require.Equal(t, rw2AcceptEncodingHeader, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, resp.Header.Get("Accept"))
				return
			}

			// Invalid request case - no samples should be written.
			require.Equal(t, tc.expectedError, strings.TrimSpace(string(out)))
			require.Equal(t, tc.expectedAccept, resp.Header.Get("Accept"))
			require.Equal(t, tc.expectedAcceptEncoding, resp.Header.Get("Accept-Encoding"))
			require.Empty(t, appendable.samples)
			require.Empty(t, appendable.histograms)
			require.Empty(t, appendable.exemplars)
		})
	}

	t.Run("unsupported v1 request", func(t *testing.T) {
		payload, _, _, err := buildWriteRequest(promslog.NewNopLogger(), writeRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
		require.NoError(t, err)
		for k, v := range map[string]string{
			"Content-Type":     remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType],
			"Content-Encoding": compression.Snappy,
		} {
			req.Header.Set(k, v)
		}

		appendable := &mockAppendable{}
		handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV2MessageType}, false, false)

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)

		resp := recorder.Result()
		out, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode, string(out))

		require.Equal(t, "prometheus.WriteRequest protobuf message is not accepted by this server; only accepts io.prometheus.write.v2.Request", strings.TrimSpace(string(out)))
		require.Empty(t, appendable.samples)
		require.Empty(t, appendable.histograms)
		require.Empty(t, appendable.exemplars)
	})
}

func TestRemoteWriteHandler_V1Message(t *testing.T) {
	payload, _, _, err := buildWriteRequest(nil, writeRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
	require.NoError(t, err)

	// NOTE: Strictly speaking, even for 1.0 we require headers, but we never verified those
	// in Prometheus, so keeping like this to not break existing 1.0 clients.

	appendable := &mockAppendable{}
	handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	resp := recorder.Result()
	require.Equal(t, http.StatusNoContent, resp.StatusCode)

	b := labels.NewScratchBuilder(0)
	i := 0
	j := 0
	k := 0
	for _, ts := range writeRequestFixture.Timeseries {
		labels := ts.ToLabels(&b, nil)
		for _, s := range ts.Samples {
			requireEqual(t, mockSample{l: labels, t: s.Timestamp, v: s.Value}, appendable.samples[i])
			i++
		}
		for _, e := range ts.Exemplars {
			exemplarLabels := e.ToExemplar(&b, nil).Labels
			requireEqual(t, mockExemplar{labels, exemplarLabels, e.Timestamp, e.Value}, appendable.exemplars[j])
			j++
		}
		for _, hp := range ts.Histograms {
			if hp.IsFloatHistogram() {
				fh := hp.ToFloatHistogram()
				requireEqual(t, mockHistogram{l: labels, t: hp.Timestamp, fh: fh}, appendable.histograms[k])
			} else {
				h := hp.ToIntHistogram()
				requireEqual(t, mockHistogram{l: labels, t: hp.Timestamp, h: h}, appendable.histograms[k])
			}

			k++
		}
	}
}

func requireV2FixtureAppended(t *testing.T, appendable *mockAppendable, ingestSTZeroSample, expectExemplars, expectMetadata bool) {
	t.Helper()

	var (
		b          = labels.NewScratchBuilder(0)
		i, j, k, m int
	)
	for _, ts := range writeV2RequestFixture.Timeseries {
		ls, err := ts.ToLabels(&b, writeV2RequestFixture.Symbols)
		require.NoError(t, err)

		for _, s := range ts.Samples {
			if s.StartTimestamp != 0 && ingestSTZeroSample {
				requireEqual(t, mockSample{l: ls, t: s.StartTimestamp, v: 0}, appendable.samples[i])
				i++
			}
			requireEqual(t, mockSample{l: ls, st: s.StartTimestamp, t: s.Timestamp, v: s.Value}, appendable.samples[i])
			i++
		}
		for _, hp := range ts.Histograms {
			if hp.IsFloatHistogram() {
				fh := hp.ToFloatHistogram()
				if hp.StartTimestamp != 0 && ingestSTZeroSample {
					requireEqual(t, mockHistogram{l: ls, t: hp.StartTimestamp, fh: &histogram.FloatHistogram{}}, appendable.histograms[k])
					k++
				}
				requireEqual(t, mockHistogram{l: ls, st: hp.StartTimestamp, t: hp.Timestamp, fh: fh}, appendable.histograms[k])
			} else {
				h := hp.ToIntHistogram()
				if hp.StartTimestamp != 0 && ingestSTZeroSample {
					requireEqual(t, mockHistogram{l: ls, t: hp.StartTimestamp, h: &histogram.Histogram{}}, appendable.histograms[k])
					k++
				}
				requireEqual(t, mockHistogram{l: ls, st: hp.StartTimestamp, t: hp.Timestamp, h: h}, appendable.histograms[k])
			}
			k++
		}
		if expectExemplars {
			for _, e := range ts.Exemplars {
				ex, err := e.ToExemplar(&b, writeV2RequestFixture.Symbols)
				require.NoError(t, err)
				requireEqual(t, mockExemplar{ls, ex.Labels, e.Timestamp, e.Value}, appendable.exemplars[j])
				j++
			}
		}
		if expectMetadata {
			expectedMeta, err := ts.ToMetadata(writeV2RequestFixture.Symbols)
			require.NoError(t, err)
			requireEqual(t, mockMetadata{ls, expectedMeta}, appendable.metadata[m])
			m++
		}
	}
	require.Len(t, appendable.samples, i)
	require.Len(t, appendable.histograms, k)
	require.Len(t, appendable.exemplars, j)
	require.Len(t, appendable.metadata, m)
}

func expectHeaderValue(t testing.TB, expected int, got string) {
	t.Helper()

	require.NotEmpty(t, got)
	i, err := strconv.Atoi(got)
	require.NoError(t, err)
	require.Equal(t, expected, i)
}

func TestRemoteWriteHandler_V2Message(t *testing.T) {
	// V2 supports partial writes for non-retriable errors, so test them.
	for _, tc := range []struct {
		desc             string
		input            []writev2.TimeSeries
		symbols          []string // Custom symbol table for tests that need it
		expectedCode     int
		expectedRespBody string

		commitErr             error
		appendSampleErr       error
		appendSTZeroSampleErr error
		appendHistogramErr    error
		appendExemplarErr     error
		updateMetadataErr     error

		ingestSTZeroSample      bool
		enableTypeAndUnitLabels bool
		appendMetadata          bool
		expectedLabels          labels.Labels // For verifying type/unit labels
	}{
		{
			desc:               "All timeseries accepted/ct_enabled",
			input:              writeV2RequestFixture.Timeseries,
			expectedCode:       http.StatusNoContent,
			ingestSTZeroSample: true,
		},
		{
			desc:         "All timeseries accepted/ct_disabled",
			input:        writeV2RequestFixture.Timeseries,
			expectedCode: http.StatusNoContent,
		},
		{
			desc: "Partial write; first series with invalid labels (no metric name)",
			input: append(
				// Series with test_metric1="test_metric1" labels.
				[]writev2.TimeSeries{{LabelsRefs: []uint32{2, 2}, Samples: []writev2.Sample{{Value: 1, Timestamp: 1}}}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "invalid metric name or labels, got {test_metric1=\"test_metric1\"}\n",
		},
		{
			desc: "Partial write; first series with invalid labels (empty metric name)",
			input: append(
				// Series with __name__="" labels.
				[]writev2.TimeSeries{{LabelsRefs: []uint32{1, 0}, Samples: []writev2.Sample{{Value: 1, Timestamp: 1}}}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "invalid metric name or labels, got {__name__=\"\"}\n",
		},
		{
			desc: "Partial write; first series with duplicate labels",
			input: append(
				// Series with __name__="test_metric1",test_metric1="test_metric1",test_metric1="test_metric1" labels.
				[]writev2.TimeSeries{{LabelsRefs: []uint32{1, 2, 2, 2, 2, 2}, Samples: []writev2.Sample{{Value: 1, Timestamp: 1}}}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "invalid labels for series, labels {__name__=\"test_metric1\", test_metric1=\"test_metric1\", test_metric1=\"test_metric1\"}, duplicated label test_metric1\n",
		},
		{
			desc: "Partial write; first series with unsorted labels",
			input: append(
				// Series with foo="bar",__name__="test_metric1" labels (unsorted).
				[]writev2.TimeSeries{{LabelsRefs: []uint32{9, 10, 1, 2}, Samples: []writev2.Sample{{Value: 1, Timestamp: 1}}}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "invalid labels for series, labels {__name__=\"test_metric1\", foo=\"bar\"}: labels are not sorted lexicographically\n",
		},
		{
			desc: "Partial write; first series with odd number of label refs",
			input: append(
				[]writev2.TimeSeries{{LabelsRefs: []uint32{1, 2, 3}, Samples: []writev2.Sample{{Value: 1, Timestamp: 1}}}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "parsing labels for series [1 2 3]: invalid labelRefs length 3\n",
		},
		{
			desc: "Partial write; first series with out-of-bounds symbol references",
			input: append(
				[]writev2.TimeSeries{{LabelsRefs: []uint32{1, 999}, Samples: []writev2.Sample{{Value: 1, Timestamp: 1}}}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "parsing labels for series [1 999]: labelRefs 1 (name) = 999 (value) outside of symbols table (size 18)\n",
		},
		{
			desc: "Partial write; first series with out-of-bounds metadata unit ref",
			input: append(
				[]writev2.TimeSeries{{
					LabelsRefs: []uint32{1, 2},
					Metadata: writev2.Metadata{
						Type:    writev2.Metadata_METRIC_TYPE_GAUGE,
						UnitRef: 999,
					},
					Samples: []writev2.Sample{{Value: 1, Timestamp: 1}},
				}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "parsing metadata for series [1 2]: metadata unit_ref 999 outside of symbols table (size 18)\n",
		},
		{
			desc: "Partial write; first series with out-of-bounds metadata help ref",
			input: append(
				[]writev2.TimeSeries{{
					LabelsRefs: []uint32{1, 2},
					Metadata: writev2.Metadata{
						Type:    writev2.Metadata_METRIC_TYPE_GAUGE,
						HelpRef: 999,
					},
					Samples: []writev2.Sample{{Value: 1, Timestamp: 1}},
				}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "parsing metadata for series [1 2]: metadata help_ref 999 outside of symbols table (size 18)\n",
		},
		{
			desc: "Partial write; TimeSeries with only exemplars (no samples or histograms)",
			input: append(
				// Series with only exemplars, no samples or histograms.
				[]writev2.TimeSeries{{
					LabelsRefs: []uint32{1, 2},
					Exemplars: []writev2.Exemplar{{
						LabelsRefs: []uint32{},
						Value:      1.0,
						Timestamp:  1,
					}},
				}},
				writeV2RequestFixture.Timeseries...,
			),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "TimeSeries must contain at least one sample or histogram for series {__name__=\"test_metric1\"}\n",
		},
		{
			desc: "Partial write; first series with one OOO sample",
			input: func() []writev2.TimeSeries {
				f := proto.Clone(writeV2RequestFixture).(*writev2.Request)
				f.Timeseries[0].Samples = append(f.Timeseries[0].Samples, writev2.Sample{Value: 2, Timestamp: 0})
				return f.Timeseries
			}(),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "out of order sample for series {__name__=\"test_metric1\", b=\"c\", baz=\"qux\", d=\"e\", foo=\"bar\"}\n",
		},
		{
			desc: "Partial write; first series with one dup sample",
			input: func() []writev2.TimeSeries {
				f := proto.Clone(writeV2RequestFixture).(*writev2.Request)
				f.Timeseries[0].Samples = append(f.Timeseries[0].Samples, f.Timeseries[0].Samples[0])
				return f.Timeseries
			}(),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "duplicate sample for timestamp for series {__name__=\"test_metric1\", b=\"c\", baz=\"qux\", d=\"e\", foo=\"bar\"}\n",
		},
		{
			desc: "Partial write; first series with one OOO histogram sample",
			input: func() []writev2.TimeSeries {
				f := proto.Clone(writeV2RequestFixture).(*writev2.Request)
				f.Timeseries[0].Histograms = append(f.Timeseries[0].Histograms, writev2.FromFloatHistogram(0, 1, testHistogram.ToFloat(nil)))
				return f.Timeseries
			}(),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "out of order sample for series {__name__=\"test_metric1\", b=\"c\", baz=\"qux\", d=\"e\", foo=\"bar\"}\n",
		},
		{
			desc: "Partial write; first series with one dup histogram sample",
			input: func() []writev2.TimeSeries {
				f := proto.Clone(writeV2RequestFixture).(*writev2.Request)
				f.Timeseries[0].Histograms = append(f.Timeseries[0].Histograms, f.Timeseries[0].Histograms[len(f.Timeseries[0].Histograms)-1])
				return f.Timeseries
			}(),
			expectedCode:     http.StatusBadRequest,
			expectedRespBody: "duplicate sample for timestamp for series {__name__=\"test_metric1\", b=\"c\", baz=\"qux\", d=\"e\", foo=\"bar\"}\n",
		},
		// Non retriable errors from various parts.
		{
			desc:            "Internal sample append error; rollback triggered",
			input:           writeV2RequestFixture.Timeseries,
			appendSampleErr: errors.New("some sample internal append error"),

			expectedCode:     http.StatusInternalServerError,
			expectedRespBody: "some sample internal append error\n",
		},
		{
			desc:               "Internal histogram sample append error; rollback triggered",
			input:              writeV2RequestFixture.Timeseries,
			appendHistogramErr: errors.New("some histogram sample internal append error"),

			expectedCode:     http.StatusInternalServerError,
			expectedRespBody: "some histogram sample internal append error\n",
		},
		{
			desc:              "Partial write; skipped exemplar; exemplar storage errs are noop",
			input:             writeV2RequestFixture.Timeseries,
			appendExemplarErr: errors.New("some exemplar internal append error"),

			expectedCode: http.StatusNoContent,
		},
		{
			desc:              "Partial write; skipped metadata; metadata storage errs are noop",
			input:             writeV2RequestFixture.Timeseries,
			updateMetadataErr: errors.New("some metadata update error"),

			expectedCode: http.StatusNoContent,
		},
		{
			desc:      "Internal commit error; rollback triggered",
			input:     writeV2RequestFixture.Timeseries,
			commitErr: errors.New("storage error"),

			expectedCode:     http.StatusInternalServerError,
			expectedRespBody: "storage error\n",
		},
		// Type and unit labels tests
		{
			desc: "Type and unit labels enabled with counter and bytes unit",
			input: func() []writev2.TimeSeries {
				symbolTable := writev2.NewSymbolTable()
				labelRefs := symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				unitRef := symbolTable.Symbolize("bytes")
				return []writev2.TimeSeries{
					{
						LabelsRefs: labelRefs,
						Metadata: writev2.Metadata{
							Type:    writev2.Metadata_METRIC_TYPE_COUNTER,
							UnitRef: unitRef,
						},
						Samples: []writev2.Sample{{Value: 1.0, Timestamp: 1000}},
					},
				}
			}(),
			symbols: func() []string {
				symbolTable := writev2.NewSymbolTable()
				symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				symbolTable.Symbolize("bytes")
				return symbolTable.Symbols()
			}(),
			expectedCode:            http.StatusNoContent,
			enableTypeAndUnitLabels: true,
			expectedLabels:          labels.FromStrings("__name__", "test_metric", "__type__", "counter", "__unit__", "bytes", "foo", "bar"),
		},
		{
			desc: "Type and unit labels enabled with gauge and seconds unit",
			input: func() []writev2.TimeSeries {
				symbolTable := writev2.NewSymbolTable()
				labelRefs := symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				unitRef := symbolTable.Symbolize("seconds")
				return []writev2.TimeSeries{
					{
						LabelsRefs: labelRefs,
						Metadata: writev2.Metadata{
							Type:    writev2.Metadata_METRIC_TYPE_GAUGE,
							UnitRef: unitRef,
						},
						Samples: []writev2.Sample{{Value: 1.0, Timestamp: 1000}},
					},
				}
			}(),
			symbols: func() []string {
				symbolTable := writev2.NewSymbolTable()
				symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				symbolTable.Symbolize("seconds")
				return symbolTable.Symbols()
			}(),
			expectedCode:            http.StatusNoContent,
			enableTypeAndUnitLabels: true,
			expectedLabels:          labels.FromStrings("__name__", "test_metric", "__type__", "gauge", "__unit__", "seconds", "foo", "bar"),
		},
		{
			desc: "Type and unit labels disabled - no metadata labels",
			input: func() []writev2.TimeSeries {
				symbolTable := writev2.NewSymbolTable()
				labelRefs := symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				unitRef := symbolTable.Symbolize("bytes")
				return []writev2.TimeSeries{
					{
						LabelsRefs: labelRefs,
						Metadata: writev2.Metadata{
							Type:    writev2.Metadata_METRIC_TYPE_COUNTER,
							UnitRef: unitRef,
						},
						Samples: []writev2.Sample{{Value: 1.0, Timestamp: 1000}},
					},
				}
			}(),
			symbols: func() []string {
				symbolTable := writev2.NewSymbolTable()
				symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				symbolTable.Symbolize("bytes")
				return symbolTable.Symbols()
			}(),
			expectedCode:            http.StatusNoContent,
			enableTypeAndUnitLabels: false,
			expectedLabels:          labels.FromStrings("__name__", "test_metric", "foo", "bar"),
		},
		{
			desc: "Metadata-wal-records disabled - metadata should not be stored in WAL",
			input: func() []writev2.TimeSeries {
				symbolTable := writev2.NewSymbolTable()
				labelRefs := symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric_wal", "instance", "localhost"), nil)
				helpRef := symbolTable.Symbolize("Test metric for WAL verification")
				unitRef := symbolTable.Symbolize("seconds")
				return []writev2.TimeSeries{
					{
						LabelsRefs: labelRefs,
						Metadata: writev2.Metadata{
							Type:    writev2.Metadata_METRIC_TYPE_GAUGE,
							HelpRef: helpRef,
							UnitRef: unitRef,
						},
						Samples: []writev2.Sample{{Value: 42.0, Timestamp: 2000}},
					},
				}
			}(),
			symbols: func() []string {
				symbolTable := writev2.NewSymbolTable()
				symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric_wal", "instance", "localhost"), nil)
				symbolTable.Symbolize("Test metric for WAL verification")
				symbolTable.Symbolize("seconds")
				return symbolTable.Symbols()
			}(),
			expectedCode:            http.StatusNoContent,
			enableTypeAndUnitLabels: false,
			appendMetadata:          false,
			expectedLabels:          labels.FromStrings("__name__", "test_metric_wal", "instance", "localhost"),
		},
		{
			desc: "Metadata-wal-records enabled - metadata stored via AppendV2Options",
			input: func() []writev2.TimeSeries {
				symbolTable := writev2.NewSymbolTable()
				labelRefs := symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric_wal", "instance", "localhost"), nil)
				helpRef := symbolTable.Symbolize("Test metric for WAL verification")
				unitRef := symbolTable.Symbolize("seconds")
				return []writev2.TimeSeries{
					{
						LabelsRefs: labelRefs,
						Metadata: writev2.Metadata{
							Type:    writev2.Metadata_METRIC_TYPE_GAUGE,
							HelpRef: helpRef,
							UnitRef: unitRef,
						},
						Samples: []writev2.Sample{{Value: 42.0, Timestamp: 2000}},
					},
				}
			}(),
			symbols: func() []string {
				symbolTable := writev2.NewSymbolTable()
				symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric_wal", "instance", "localhost"), nil)
				symbolTable.Symbolize("Test metric for WAL verification")
				symbolTable.Symbolize("seconds")
				return symbolTable.Symbols()
			}(),
			expectedCode:            http.StatusNoContent,
			enableTypeAndUnitLabels: false,
			appendMetadata:          true,
			expectedLabels:          labels.FromStrings("__name__", "test_metric_wal", "instance", "localhost"),
		},
		{
			desc: "Type and unit labels enabled but no metadata",
			input: func() []writev2.TimeSeries {
				symbolTable := writev2.NewSymbolTable()
				labelRefs := symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				return []writev2.TimeSeries{
					{
						LabelsRefs: labelRefs,
						Metadata: writev2.Metadata{
							Type:    writev2.Metadata_METRIC_TYPE_UNSPECIFIED,
							UnitRef: 0,
						},
						Samples: []writev2.Sample{{Value: 1.0, Timestamp: 1000}},
					},
				}
			}(),
			symbols: func() []string {
				symbolTable := writev2.NewSymbolTable()
				symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				return symbolTable.Symbols()
			}(),
			expectedCode:            http.StatusNoContent,
			enableTypeAndUnitLabels: true,
			expectedLabels:          labels.FromStrings("__name__", "test_metric", "foo", "bar"),
		},
		{
			desc: "Type and unit labels enabled with only unit (no type)",
			input: func() []writev2.TimeSeries {
				symbolTable := writev2.NewSymbolTable()
				labelRefs := symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				unitRef := symbolTable.Symbolize("milliseconds")
				return []writev2.TimeSeries{
					{
						LabelsRefs: labelRefs,
						Metadata: writev2.Metadata{
							Type:    writev2.Metadata_METRIC_TYPE_UNSPECIFIED,
							UnitRef: unitRef,
						},
						Samples: []writev2.Sample{{Value: 1.0, Timestamp: 1000}},
					},
				}
			}(),
			symbols: func() []string {
				symbolTable := writev2.NewSymbolTable()
				symbolTable.SymbolizeLabels(labels.FromStrings("__name__", "test_metric", "foo", "bar"), nil)
				symbolTable.Symbolize("milliseconds")
				return symbolTable.Symbols()
			}(),
			expectedCode:            http.StatusNoContent,
			enableTypeAndUnitLabels: true,
			expectedLabels:          labels.FromStrings("__name__", "test_metric", "__unit__", "milliseconds", "foo", "bar"),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			symbols := writeV2RequestFixture.Symbols
			if tc.symbols != nil {
				symbols = tc.symbols
			}
			payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), tc.input, symbols, nil, nil, nil, "snappy")
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)

			req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
			req.Header.Set("Content-Encoding", compression.Snappy)
			req.Header.Set(RemoteWriteVersionHeader, RemoteWriteVersion20HeaderValue)

			appendable := &mockAppendable{
				ingestSTZeroSample:    tc.ingestSTZeroSample,
				commitErr:             tc.commitErr,
				appendSampleErr:       tc.appendSampleErr,
				appendSTZeroSampleErr: tc.appendSTZeroSampleErr,
				appendHistogramErr:    tc.appendHistogramErr,
				appendExemplarErr:     tc.appendExemplarErr,
				updateMetadataErr:     tc.updateMetadataErr,
			}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV2MessageType}, tc.enableTypeAndUnitLabels, tc.appendMetadata)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			require.Equal(t, tc.expectedCode, resp.StatusCode)
			respBody, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.expectedRespBody, string(respBody))
			if tc.expectedCode/100 == 2 {
				require.Equal(t, rw2AcceptEncodingHeader, resp.Header.Get("Accept-Encoding"))
			} else {
				require.Empty(t, resp.Header.Get("Accept-Encoding"))
			}
			require.Empty(t, resp.Header.Get("Accept"))

			if tc.expectedCode == http.StatusInternalServerError {
				// We don't expect writes for partial writes with retry-able code.
				expectHeaderValue(t, 0, resp.Header.Get(rw20WrittenSamplesHeader))
				expectHeaderValue(t, 0, resp.Header.Get(rw20WrittenHistogramsHeader))
				expectHeaderValue(t, 0, resp.Header.Get(rw20WrittenExemplarsHeader))

				require.Empty(t, appendable.samples)
				require.Empty(t, appendable.histograms)
				require.Empty(t, appendable.exemplars)
				require.Empty(t, appendable.metadata)
				return
			}

			if !tc.expectedLabels.IsEmpty() {
				require.Len(t, appendable.samples, 1)
				testutil.RequireEqual(t, tc.expectedLabels, appendable.samples[0].l)
				if tc.appendMetadata && tc.updateMetadataErr == nil {
					expectedMeta, err := tc.input[0].ToMetadata(tc.symbols)
					require.NoError(t, err)
					requireEqual(t, []mockMetadata{{l: tc.expectedLabels, m: expectedMeta}}, appendable.metadata)
				} else if !tc.appendMetadata {
					require.Empty(t, appendable.metadata)
				}
				return
			}

			// Double check mandatory 2.0 stats.
			// writeV2RequestFixture has 2 series with 1 sample, 2 histograms, 1 exemplar each.
			expectHeaderValue(t, 2, resp.Header.Get(rw20WrittenSamplesHeader))
			expectHeaderValue(t, 8, resp.Header.Get(rw20WrittenHistogramsHeader))
			if tc.appendExemplarErr != nil {
				expectHeaderValue(t, 0, resp.Header.Get(rw20WrittenExemplarsHeader))
			} else {
				expectHeaderValue(t, 2, resp.Header.Get(rw20WrittenExemplarsHeader))
			}

			// Double check what was actually appended.
			requireV2FixtureAppended(t, appendable, tc.ingestSTZeroSample, tc.appendExemplarErr == nil, tc.appendMetadata && tc.updateMetadataErr == nil)

			// Verify that when the feature flag is disabled, no metadata is stored in WAL.
			if !tc.appendMetadata {
				require.Empty(t, appendable.metadata, "metadata should not be stored when appendMetadata (metadata-wal-records) is false")
			}
		})
	}
}

// TestRemoteWriteHandler_V2Message_NoDuplicateTypeAndUnitLabels verifies that when
// type-and-unit-labels feature is enabled, the receiver correctly handles cases where
// __type__ and __unit__ labels are already present in the incoming labels.
// Regression test for https://github.com/prometheus/prometheus/issues/17480.
func TestRemoteWriteHandler_V2Message_NoDuplicateTypeAndUnitLabels(t *testing.T) {
	for _, tc := range []struct {
		desc           string
		labelsToSend   labels.Labels
		metadataToSend writev2.Metadata
		expectedLabels labels.Labels
	}{
		{
			desc:         "Labels with __type__ and __unit__ should not be duplicated",
			labelsToSend: labels.FromStrings("__name__", "node_cpu_seconds_total", "__type__", "counter", "__unit__", "seconds", "cpu", "0", "mode", "idle"),
			metadataToSend: writev2.Metadata{
				Type: writev2.Metadata_METRIC_TYPE_COUNTER,
			},
			expectedLabels: labels.FromStrings("__name__", "node_cpu_seconds_total", "__type__", "counter", "__unit__", "seconds", "cpu", "0", "mode", "idle"),
		},
		{
			desc:         "Labels with __type__ only should not be duplicated",
			labelsToSend: labels.FromStrings("__name__", "test_gauge", "__type__", "gauge", "instance", "localhost"),
			metadataToSend: writev2.Metadata{
				Type: writev2.Metadata_METRIC_TYPE_GAUGE,
			},
			expectedLabels: labels.FromStrings("__name__", "test_gauge", "__type__", "gauge", "instance", "localhost"),
		},
		{
			desc:         "Labels with __unit__ only should not be duplicated when metadata has unit",
			labelsToSend: labels.FromStrings("__name__", "test_metric", "__unit__", "bytes", "job", "test"),
			metadataToSend: writev2.Metadata{
				Type: writev2.Metadata_METRIC_TYPE_GAUGE,
			},
			expectedLabels: labels.FromStrings("__name__", "test_metric", "__type__", "gauge", "__unit__", "bytes", "job", "test"),
		},
		{
			desc:         "Metadata type and unit override labels",
			labelsToSend: labels.FromStrings("__name__", "test_metric", "__type__", "counter", "__unit__", "seconds", "job", "test"),
			metadataToSend: writev2.Metadata{
				Type: writev2.Metadata_METRIC_TYPE_GAUGE,
			},
			expectedLabels: labels.FromStrings("__name__", "test_metric", "__type__", "gauge", "__unit__", "seconds", "job", "test"),
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			symbolTable := writev2.NewSymbolTable()
			labelRefs := symbolTable.SymbolizeLabels(tc.labelsToSend, nil)

			var unitRef uint32
			if unit := tc.labelsToSend.Get("__unit__"); unit != "" {
				unitRef = symbolTable.Symbolize(unit)
			}

			ts := []writev2.TimeSeries{
				{
					LabelsRefs: labelRefs,
					Metadata: writev2.Metadata{
						Type:    tc.metadataToSend.Type,
						UnitRef: unitRef,
					},
					Samples: []writev2.Sample{{Value: 42.0, Timestamp: 1000}},
				},
			}

			payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), ts, symbolTable.Symbols(), nil, nil, nil, "snappy")
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)

			req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
			req.Header.Set("Content-Encoding", compression.Snappy)
			req.Header.Set(RemoteWriteVersionHeader, RemoteWriteVersion20HeaderValue)

			appendable := &mockAppendable{}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV2MessageType}, true, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			require.Equal(t, http.StatusNoContent, resp.StatusCode)

			require.Len(t, appendable.samples, 1)
			receivedLabels := appendable.samples[0].l

			duplicateLabel, hasDuplicate := receivedLabels.HasDuplicateLabelNames()
			require.False(t, hasDuplicate, "Labels should NOT contain duplicates, but found duplicate label: %s\nReceived labels: %s", duplicateLabel, receivedLabels.String())

			require.Equal(t, tc.expectedLabels.String(), receivedLabels.String(), "Labels should match expected")

			if tc.expectedLabels.Get("__type__") != "" {
				require.NotEmpty(t, receivedLabels.Get("__type__"), "__type__ should be present in labels")
			}
		})
	}
}

// NOTE: V2 Message is tested in TestRemoteWriteHandler_V2Message.
func TestOutOfOrderSample_V1Message(t *testing.T) {
	for _, tc := range []struct {
		Name      string
		Timestamp int64
	}{
		{
			Name:      "historic",
			Timestamp: 0,
		},
		{
			Name:      "future",
			Timestamp: math.MaxInt64,
		},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			payload, _, _, err := buildWriteRequest(nil, []prompb.TimeSeries{{
				Labels:  []prompb.Label{{Name: "__name__", Value: "test_metric"}},
				Samples: []prompb.Sample{{Value: 1, Timestamp: tc.Timestamp}},
			}}, nil, nil, nil, nil, "snappy")
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)

			appendable := &mockAppendable{latestSample: map[uint64]int64{labels.FromStrings("__name__", "test_metric").Hash(): 100}}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

// This test case currently aims to verify that the WriteHandler endpoint
// don't fail on exemplar ingestion errors since the exemplar storage is
// still experimental.
// NOTE: V2 Message is tested in TestRemoteWriteHandler_V2Message.
func TestOutOfOrderExemplar_V1Message(t *testing.T) {
	tests := []struct {
		Name      string
		Timestamp int64
	}{
		{
			Name:      "historic",
			Timestamp: 0,
		},
		{
			Name:      "future",
			Timestamp: math.MaxInt64,
		},
	}

	for _, tc := range tests {
		t.Run(tc.Name, func(t *testing.T) {
			payload, _, _, err := buildWriteRequest(nil, []prompb.TimeSeries{{
				Labels:    []prompb.Label{{Name: "__name__", Value: "test_metric"}},
				Exemplars: []prompb.Exemplar{{Labels: []prompb.Label{{Name: "foo", Value: "bar"}}, Value: 1, Timestamp: tc.Timestamp}},
			}}, nil, nil, nil, nil, "snappy")
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)

			hash := labels.FromStrings("__name__", "test_metric").Hash()
			appendable := &mockAppendable{
				latestSample:   map[uint64]int64{hash: 100},
				latestExemplar: map[uint64]int64{hash: 100},
			}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			// TODO: update to require.Equal(t, http.StatusConflict, resp.StatusCode) once exemplar storage is not experimental.
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		})
	}
}

// NOTE: V2 Message is tested in TestRemoteWriteHandler_V2Message.
func TestOutOfOrderHistogram_V1Message(t *testing.T) {
	for _, tc := range []struct {
		Name      string
		Timestamp int64
	}{
		{
			Name:      "historic",
			Timestamp: 0,
		},
		{
			Name:      "future",
			Timestamp: math.MaxInt64,
		},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			payload, _, _, err := buildWriteRequest(nil, []prompb.TimeSeries{{
				Labels:     []prompb.Label{{Name: "__name__", Value: "test_metric"}},
				Histograms: []prompb.Histogram{prompb.FromIntHistogram(tc.Timestamp, &testHistogram), prompb.FromFloatHistogram(1, testHistogram.ToFloat(nil))},
			}}, nil, nil, nil, nil, "snappy")
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)

			appendable := &mockAppendable{latestSample: map[uint64]int64{labels.FromStrings("__name__", "test_metric").Hash(): 100}}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

func BenchmarkRemoteWriteHandler(b *testing.B) {
	labelStrings := []string{
		"__name__", "test_metric",
		"test_label_name", "abcdefg'hijlmn234!@#$%^&*()_+~`\"{}[],./<>?hello0123hiOlá你好Dzieńdobry9Zd8ra765v4stvuyte",
	}
	v1Labels := prompb.FromLabels(labels.FromStrings(labelStrings...), nil)

	testCases := []struct {
		name        string
		payloadFunc func() ([]byte, error)
		protoFormat remoteapi.WriteMessageType
	}{
		{
			name: "V1 Write",
			payloadFunc: func() ([]byte, error) {
				buf, _, _, err := buildWriteRequest(nil, []prompb.TimeSeries{{
					Labels:     v1Labels,
					Histograms: []prompb.Histogram{prompb.FromIntHistogram(0, &testHistogram)},
				}}, nil, nil, nil, nil, "snappy")
				return buf, err
			},
			protoFormat: remoteapi.WriteV1MessageType,
		},
		{
			name: "V2 Write",
			payloadFunc: func() ([]byte, error) {
				buf, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), []writev2.TimeSeries{{
					LabelsRefs: []uint32{0, 1, 2, 3},
					Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 0, &testHistogram)},
				}}, labelStrings,
					nil, nil, nil, "snappy")
				return buf, err
			},
			protoFormat: remoteapi.WriteV2MessageType,
		},
	}
	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			appendable := &mockAppendable{}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{tc.protoFormat}, false, false)
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				buf, err := tc.payloadFunc()
				require.NoError(b, err)
				req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(buf))
				require.NoError(b, err)
				b.StartTimer()

				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, req)
			}
		})
	}
}

func TestCommitErr_V1Message(t *testing.T) {
	payload, _, _, err := buildWriteRequest(nil, writeRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
	require.NoError(t, err)

	appendable := &mockAppendable{commitErr: errors.New("commit error")}
	handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	resp := recorder.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, "commit error\n", string(body))
}

func TestRemoteWriteV1SamplesAppendedWithoutMetadataMetric(t *testing.T) {
	payload, _, _, err := buildWriteRequest(nil, writeRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)

	expectedSamples := 0
	for _, ts := range writeRequestFixture.Timeseries {
		expectedSamples += len(ts.Samples) + len(ts.Histograms)
	}
	require.Positive(t, expectedSamples)

	for _, tc := range []struct {
		name         string
		commitErr    error
		expectedCode int
		expectedVal  int
	}{
		{
			name:         "successful commit increments counter",
			commitErr:    nil,
			expectedCode: http.StatusNoContent,
			expectedVal:  expectedSamples,
		},
		{
			name:         "failed commit does not increment counter",
			commitErr:    errors.New("commit error"),
			expectedCode: http.StatusInternalServerError,
			expectedVal:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)

			reg := prometheus.NewRegistry()
			appendable := &mockAppendable{commitErr: tc.commitErr}
			handler := NewWriteHandler(promslog.NewNopLogger(), reg, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			defer resp.Body.Close()
			require.Equal(t, tc.expectedCode, resp.StatusCode)

			expectedMetric := fmt.Sprintf(`
# HELP prometheus_api_remote_write_without_metadata_appended_samples_total The total number of received remote write samples (and histogram samples) which were ingested without corresponding metadata.
# TYPE prometheus_api_remote_write_without_metadata_appended_samples_total counter
prometheus_api_remote_write_without_metadata_appended_samples_total %d
`, tc.expectedVal)
			require.NoError(t, prom_testutil.GatherAndCompare(reg, strings.NewReader(expectedMetric), "prometheus_api_remote_write_without_metadata_appended_samples_total"))
		})
	}
}

// Regression test for https://github.com/prometheus/prometheus/issues/17206
func TestHistogramValidationErrorHandling(t *testing.T) {
	testCases := []struct {
		desc     string
		hist     histogram.Histogram
		expected string
	}{
		{
			desc: "count mismatch",
			hist: histogram.Histogram{
				Schema:          2,
				ZeroThreshold:   1e-128,
				ZeroCount:       1,
				Count:           10,
				Sum:             20,
				PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
				PositiveBuckets: []int64{2},
				NegativeSpans:   []histogram.Span{{Offset: 0, Length: 1}},
				NegativeBuckets: []int64{3},
				// Total: 1 (zero) + 2 (positive) + 3 (negative) = 6, but Count = 10
			},
			expected: "histogram's observation count should equal",
		},
		{
			desc: "custom buckets zero count",
			hist: histogram.Histogram{
				Schema:          histogram.CustomBucketsSchema,
				Count:           10,
				Sum:             20,
				ZeroCount:       1, // Invalid: custom buckets must have zero count of 0
				PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
				PositiveBuckets: []int64{10},
				CustomValues:    []float64{1.0},
			},
			expected: "custom buckets: must have zero count of 0",
		},
	}

	for _, protoMsg := range []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType} {
		protoName := "V1"
		if protoMsg == remoteapi.WriteV2MessageType {
			protoName = "V2"
		}

		for _, tc := range testCases {
			testName := fmt.Sprintf("%s %s", protoName, tc.desc)
			t.Run(testName, func(t *testing.T) {
				dir := t.TempDir()
				opts := tsdb.DefaultOptions()

				db, err := tsdb.Open(dir, nil, nil, opts, nil)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, db.Close()) })

				handler := NewWriteHandler(promslog.NewNopLogger(), nil, db.Head(), []remoteapi.WriteMessageType{protoMsg}, false, false)
				recorder := httptest.NewRecorder()

				var buf []byte
				if protoMsg == remoteapi.WriteV1MessageType {
					ts := []prompb.TimeSeries{{
						Labels:     []prompb.Label{{Name: "__name__", Value: "test"}},
						Histograms: []prompb.Histogram{prompb.FromIntHistogram(1, &tc.hist)},
					}}
					buf, _, _, err = buildWriteRequest(nil, ts, nil, nil, nil, nil, "snappy")
				} else {
					st := writev2.NewSymbolTable()
					ts := []writev2.TimeSeries{{
						LabelsRefs: st.SymbolizeLabels(labels.FromStrings("__name__", "test"), nil),
						Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 1, &tc.hist)},
					}}
					buf, _, _, _, err = buildV2WriteRequest(promslog.NewNopLogger(), ts, st.Symbols(), nil, nil, nil, "snappy")
				}
				require.NoError(t, err)

				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(buf))
				req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[protoMsg])
				req.Header.Set("Content-Encoding", "snappy")

				handler.ServeHTTP(recorder, req)

				require.Equal(t, http.StatusBadRequest, recorder.Code)
				require.Contains(t, recorder.Body.String(), tc.expected)
			})
		}
	}
}

func TestCommitErr_V2Message(t *testing.T) {
	payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), writeV2RequestFixture.Timeseries, writeV2RequestFixture.Symbols, nil, nil, nil, "snappy")
	require.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
	require.NoError(t, err)

	req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
	req.Header.Set("Content-Encoding", compression.Snappy)
	req.Header.Set(RemoteWriteVersionHeader, RemoteWriteVersion20HeaderValue)

	appendable := &mockAppendable{commitErr: errors.New("commit error")}
	handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV2MessageType}, false, false)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	resp := recorder.Result()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, "commit error\n", string(body))
}

func BenchmarkRemoteWriteOOOSamples(b *testing.B) {
	b.Skip("Not a valid benchmark (does not count to b.N)")
	dir := b.TempDir()

	opts := tsdb.DefaultOptions()
	opts.OutOfOrderCapMax = 30
	opts.OutOfOrderTimeWindow = 120 * time.Minute.Milliseconds()

	db, err := tsdb.Open(dir, nil, nil, opts, nil)
	require.NoError(b, err)

	b.Cleanup(func() {
		require.NoError(b, db.Close())
	})
	// TODO: test with other proto format(s)
	handler := NewWriteHandler(promslog.NewNopLogger(), nil, db.Head(), []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

	buf, _, _, err := buildWriteRequest(nil, genSeriesWithSample(1000, 200*time.Minute.Milliseconds()), nil, nil, nil, nil, "snappy")
	require.NoError(b, err)

	req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(buf))
	require.NoError(b, err)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	require.Equal(b, http.StatusNoContent, recorder.Code)
	require.Equal(b, uint64(1000), db.Head().NumSeries())

	var bufRequests [][]byte
	for i := range 100 {
		buf, _, _, err = buildWriteRequest(nil, genSeriesWithSample(1000, int64(80+i)*time.Minute.Milliseconds()), nil, nil, nil, nil, "snappy")
		require.NoError(b, err)
		bufRequests = append(bufRequests, buf)
	}

	b.ResetTimer()
	for i := range 100 {
		req, err = http.NewRequest("", "", bytes.NewReader(bufRequests[i]))
		require.NoError(b, err)

		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		require.Equal(b, http.StatusNoContent, recorder.Code)
		require.Equal(b, uint64(1000), db.Head().NumSeries())
	}
}

func genSeriesWithSample(numSeries int, ts int64) []prompb.TimeSeries {
	var series []prompb.TimeSeries
	for i := range numSeries {
		s := prompb.TimeSeries{
			Labels:  []prompb.Label{{Name: "__name__", Value: fmt.Sprintf("test_metric_%d", i)}},
			Samples: []prompb.Sample{{Value: float64(i), Timestamp: ts}},
		}
		series = append(series, s)
	}

	return series
}

// TODO(bwplotka): Delete and switch all to teststorage.Appendable.
type mockAppendable struct {
	latestSample    map[uint64]int64
	samples         []mockSample
	latestExemplar  map[uint64]int64
	exemplars       []mockExemplar
	latestHistogram map[uint64]int64
	latestFloatHist map[uint64]int64
	histograms      []mockHistogram
	metadata        []mockMetadata

	ingestSTZeroSample bool

	// optional errors to inject.
	commitErr             error
	appendSampleErr       error
	appendSTZeroSampleErr error
	appendHistogramErr    error
	appendExemplarErr     error
	updateMetadataErr     error
}

type mockSample struct {
	l  labels.Labels
	st int64
	t  int64
	v  float64
}

type mockExemplar struct {
	l  labels.Labels
	el labels.Labels
	t  int64
	v  float64
}

type mockHistogram struct {
	l  labels.Labels
	st int64
	t  int64
	h  *histogram.Histogram
	fh *histogram.FloatHistogram
}

type mockMetadata struct {
	l labels.Labels
	m metadata.Metadata
}

// Wrapper to instruct go-cmp package to compare a list of structs with unexported fields.
func requireEqual(t *testing.T, expected, actual any, msgAndArgs ...any) {
	t.Helper()

	testutil.RequireEqualWithOptions(t, expected, actual,
		[]cmp.Option{cmp.AllowUnexported(mockSample{}), cmp.AllowUnexported(mockExemplar{}), cmp.AllowUnexported(mockHistogram{}), cmp.AllowUnexported(mockMetadata{})},
		msgAndArgs...)
}

// AppenderV2 returns a storage.AppenderV2 (which also implements
// storage.ExemplarAppenderV2) that records into mockAppendable slices.
func (m *mockAppendable) AppenderV2(context.Context) storage.AppenderV2 {
	if m.latestSample == nil {
		m.latestSample = map[uint64]int64{}
	}
	if m.latestHistogram == nil {
		m.latestHistogram = map[uint64]int64{}
	}
	if m.latestFloatHist == nil {
		m.latestFloatHist = map[uint64]int64{}
	}
	if m.latestExemplar == nil {
		m.latestExemplar = map[uint64]int64{}
	}
	return (*mockAppenderV2)(m)
}

type mockAppenderV2 mockAppendable

func (a *mockAppenderV2) asV1() *mockAppendable {
	return (*mockAppendable)(a)
}

func (a *mockAppenderV2) Append(ref storage.SeriesRef, l labels.Labels, st, t int64, v float64, h *histogram.Histogram, fh *histogram.FloatHistogram, opts storage.AOptions) (storage.SeriesRef, error) {
	if a.ingestSTZeroSample && st != 0 && t != 0 {
		// Mirror a real AppenderV2 implementation, which owns ST zero-sample
		// injection internally and does not surface its errors to the caller
		// (e.g. TSDB head's bestEffortAppendSTZeroSample).
		if h != nil || fh != nil {
			_, _ = a.asV1().AppendHistogramSTZeroSample(ref, l, t, st, h, fh)
		} else {
			_, _ = a.asV1().AppendSTZeroSample(ref, l, t, st)
		}
	}

	var err error
	if h != nil || fh != nil {
		ref, err = a.asV1().AppendHistogram(ref, l, t, h, fh)
		if err == nil || errors.Is(err, (*storage.AppendPartialError)(nil)) {
			a.histograms[len(a.histograms)-1].st = st
		}
	} else {
		ref, err = a.asV1().Append(ref, l, t, v)
		if err == nil || errors.Is(err, (*storage.AppendPartialError)(nil)) {
			a.samples[len(a.samples)-1].st = st
		}
	}
	if err != nil && !errors.Is(err, (*storage.AppendPartialError)(nil)) {
		return ref, err
	}
	if !opts.Metadata.IsEmpty() {
		// Metadata is best-effort within Append; errors are not surfaced to the caller.
		_, _ = a.asV1().UpdateMetadata(ref, l, opts.Metadata)
	}
	if len(opts.Exemplars) > 0 {
		return a.AppendExemplars(ref, l, opts.Exemplars)
	}
	return ref, err
}

func (m *mockAppendable) seriesExists(hash uint64) bool {
	_, okS := m.latestSample[hash]
	_, okH := m.latestHistogram[hash]
	_, okFH := m.latestFloatHist[hash]
	return okS || okH || okFH
}

func (a *mockAppenderV2) AppendExemplars(ref storage.SeriesRef, l labels.Labels, exemplars []exemplar.Exemplar) (storage.SeriesRef, error) {
	m := a.asV1()
	hash := uint64(ref)
	if hash == 0 {
		hash = l.Hash()
	}
	if !m.seriesExists(hash) {
		return 0, fmt.Errorf("unknown series ref %d: %w", ref, storage.ErrNotFound)
	}
	ref = storage.SeriesRef(hash)
	var errs []storage.ExemplarError
	for i, e := range exemplars {
		if _, err := m.AppendExemplar(ref, l, e); err != nil && !errors.Is(err, storage.ErrDuplicateExemplar) {
			errs = append(errs, storage.ExemplarError{Index: i, Err: err})
		}
	}
	if len(errs) > 0 {
		return ref, &storage.AppendPartialError{ExemplarErrors: errs}
	}
	return ref, nil
}

func (a *mockAppenderV2) Commit() error {
	return a.asV1().Commit()
}

func (a *mockAppenderV2) Rollback() error {
	return a.asV1().Rollback()
}

func (m *mockAppendable) Append(_ storage.SeriesRef, l labels.Labels, t int64, v float64) (storage.SeriesRef, error) {
	if m.appendSampleErr != nil && !errors.Is(m.appendSampleErr, (*storage.AppendPartialError)(nil)) {
		return 0, m.appendSampleErr
	}
	hash := l.Hash()
	latestTs := m.latestSample[hash]
	if t < latestTs {
		return 0, storage.ErrOutOfOrderSample
	}
	if t == latestTs {
		return 0, storage.ErrDuplicateSampleForTimestamp
	}

	if l.IsEmpty() {
		return 0, tsdb.ErrInvalidSample
	}
	if _, hasDuplicates := l.HasDuplicateLabelNames(); hasDuplicates {
		return 0, tsdb.ErrInvalidSample
	}

	m.latestSample[hash] = t
	m.samples = append(m.samples, mockSample{l: l, t: t, v: v})
	return storage.SeriesRef(hash), m.appendSampleErr
}

func (m *mockAppendable) Commit() error {
	if m.commitErr != nil {
		_ = m.Rollback() // As per Commit method contract.
	}
	return m.commitErr
}

func (m *mockAppendable) Rollback() error {
	m.samples = m.samples[:0]
	m.exemplars = m.exemplars[:0]
	m.histograms = m.histograms[:0]
	m.metadata = m.metadata[:0]
	return nil
}

func (m *mockAppendable) AppendExemplar(ref storage.SeriesRef, l labels.Labels, e exemplar.Exemplar) (storage.SeriesRef, error) {
	if m.appendExemplarErr != nil {
		return 0, m.appendExemplarErr
	}
	hash := uint64(ref)
	if hash == 0 {
		hash = l.Hash()
	}

	latestTs, hasExemplar := m.latestExemplar[hash]
	if hasExemplar {
		if e.Ts < latestTs {
			return 0, storage.ErrOutOfOrderExemplar
		}
		if e.Ts == latestTs {
			return 0, storage.ErrDuplicateExemplar
		}
	}

	m.latestExemplar[hash] = e.Ts
	m.exemplars = append(m.exemplars, mockExemplar{l, e.Labels, e.Ts, e.Value})
	return storage.SeriesRef(hash), nil
}

func (m *mockAppendable) AppendHistogram(_ storage.SeriesRef, l labels.Labels, t int64, h *histogram.Histogram, fh *histogram.FloatHistogram) (storage.SeriesRef, error) {
	if m.appendHistogramErr != nil && !errors.Is(m.appendHistogramErr, (*storage.AppendPartialError)(nil)) {
		return 0, m.appendHistogramErr
	}
	hash := l.Hash()
	var latestTs int64
	if h != nil {
		latestTs = m.latestHistogram[hash]
	} else {
		latestTs = m.latestFloatHist[hash]
	}
	if t < latestTs {
		return 0, storage.ErrOutOfOrderSample
	}
	if t == latestTs {
		return 0, storage.ErrDuplicateSampleForTimestamp
	}

	if l.IsEmpty() {
		return 0, tsdb.ErrInvalidSample
	}
	if _, hasDuplicates := l.HasDuplicateLabelNames(); hasDuplicates {
		return 0, tsdb.ErrInvalidSample
	}

	if h != nil {
		m.latestHistogram[hash] = t
	} else {
		m.latestFloatHist[hash] = t
	}
	m.histograms = append(m.histograms, mockHistogram{l: l, t: t, h: h, fh: fh})
	return storage.SeriesRef(hash), m.appendHistogramErr
}

func (m *mockAppendable) AppendHistogramSTZeroSample(_ storage.SeriesRef, l labels.Labels, t, st int64, h *histogram.Histogram, _ *histogram.FloatHistogram) (storage.SeriesRef, error) {
	if m.appendSTZeroSampleErr != nil {
		return 0, m.appendSTZeroSampleErr
	}

	// Created Timestamp can't be higher than the original sample's timestamp.
	if st > t {
		return 0, storage.ErrOutOfOrderSample
	}
	hash := l.Hash()
	var latestTs int64
	if h != nil {
		latestTs = m.latestHistogram[hash]
	} else {
		latestTs = m.latestFloatHist[hash]
	}
	if st < latestTs {
		return 0, storage.ErrOutOfOrderSample
	}
	if st == latestTs {
		return 0, storage.ErrDuplicateSampleForTimestamp
	}

	if l.IsEmpty() {
		return 0, tsdb.ErrInvalidSample
	}

	if _, hasDuplicates := l.HasDuplicateLabelNames(); hasDuplicates {
		return 0, tsdb.ErrInvalidSample
	}

	if h != nil {
		m.latestHistogram[hash] = st
		m.histograms = append(m.histograms, mockHistogram{l: l, t: st, h: &histogram.Histogram{}})
	} else {
		m.latestFloatHist[hash] = st
		m.histograms = append(m.histograms, mockHistogram{l: l, t: st, fh: &histogram.FloatHistogram{}})
	}
	return storage.SeriesRef(hash), nil
}

func (m *mockAppendable) UpdateMetadata(ref storage.SeriesRef, l labels.Labels, mp metadata.Metadata) (storage.SeriesRef, error) {
	if m.updateMetadataErr != nil {
		return 0, m.updateMetadataErr
	}
	for _, md := range slices.Backward(m.metadata) {
		if labels.Equal(md.l, l) {
			if md.m.Equals(mp) {
				return ref, nil
			}
			break
		}
	}

	m.metadata = append(m.metadata, mockMetadata{l: l, m: mp})
	return ref, nil
}

func (m *mockAppendable) AppendSTZeroSample(_ storage.SeriesRef, l labels.Labels, t, st int64) (storage.SeriesRef, error) {
	if m.appendSTZeroSampleErr != nil {
		return 0, m.appendSTZeroSampleErr
	}

	// Created Timestamp can't be higher than the original sample's timestamp.
	if st > t {
		return 0, storage.ErrOutOfOrderSample
	}
	hash := l.Hash()
	latestTs := m.latestSample[hash]
	if st < latestTs {
		return 0, storage.ErrOutOfOrderSample
	}
	if st == latestTs {
		return 0, storage.ErrDuplicateSampleForTimestamp
	}

	if l.IsEmpty() {
		return 0, tsdb.ErrInvalidSample
	}
	if _, hasDuplicates := l.HasDuplicateLabelNames(); hasDuplicates {
		return 0, tsdb.ErrInvalidSample
	}

	m.latestSample[hash] = st
	m.samples = append(m.samples, mockSample{l: l, t: st, v: 0})
	return storage.SeriesRef(hash), nil
}

var (
	highSchemaHistogram = &histogram.Histogram{
		Schema: 10,
		PositiveSpans: []histogram.Span{
			{
				Offset: -1,
				Length: 2,
			},
		},
		PositiveBuckets: []int64{1, 2},
		NegativeSpans: []histogram.Span{
			{
				Offset: 0,
				Length: 1,
			},
		},
		NegativeBuckets: []int64{1},
	}
	reducedSchemaHistogram = &histogram.Histogram{
		Schema: 8,
		PositiveSpans: []histogram.Span{
			{
				Offset: 0,
				Length: 1,
			},
		},
		PositiveBuckets: []int64{4},
		NegativeSpans: []histogram.Span{
			{
				Offset: 0,
				Length: 1,
			},
		},
		NegativeBuckets: []int64{1},
	}
)

func TestHistogramsReduction(t *testing.T) {
	for _, protoMsg := range []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType} {
		t.Run(string(protoMsg), func(t *testing.T) {
			appendable := &mockAppendable{}
			handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, []remoteapi.WriteMessageType{protoMsg}, false, false)

			var (
				err     error
				payload []byte
			)

			if protoMsg == remoteapi.WriteV1MessageType {
				payload, _, _, err = buildWriteRequest(nil, []prompb.TimeSeries{
					{
						Labels:     []prompb.Label{{Name: "__name__", Value: "test_metric1"}},
						Histograms: []prompb.Histogram{prompb.FromIntHistogram(1, highSchemaHistogram)},
					},
					{
						Labels:     []prompb.Label{{Name: "__name__", Value: "test_metric2"}},
						Histograms: []prompb.Histogram{prompb.FromFloatHistogram(2, highSchemaHistogram.ToFloat(nil))},
					},
				}, nil, nil, nil, nil, "snappy")
			} else {
				payload, _, _, _, err = buildV2WriteRequest(promslog.NewNopLogger(), []writev2.TimeSeries{
					{
						LabelsRefs: []uint32{0, 1},
						Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 1, highSchemaHistogram)},
					},
					{
						LabelsRefs: []uint32{0, 2},
						Histograms: []writev2.Histogram{writev2.FromFloatHistogram(0, 2, highSchemaHistogram.ToFloat(nil))},
					},
				}, []string{"__name__", "test_metric1", "test_metric2"},
					nil, nil, nil, "snappy")
			}
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)

			req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[protoMsg])

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
			require.Empty(t, body)

			require.Len(t, appendable.histograms, 2)
			require.Equal(t, int64(1), appendable.histograms[0].t)
			require.Equal(t, reducedSchemaHistogram, appendable.histograms[0].h)
			require.Equal(t, int64(2), appendable.histograms[1].t)
			require.Equal(t, reducedSchemaHistogram.ToFloat(nil), appendable.histograms[1].fh)
		})
	}
}

// Regression test for https://github.com/prometheus/prometheus/issues/17659
func TestRemoteWriteHandler_ResponseStats(t *testing.T) {
	payloadV1, _, _, err := buildWriteRequest(nil, writeRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)
	payloadV2, _, _, _, err := buildV2WriteRequest(nil, writeV2RequestFixture.Timeseries, writeV2RequestFixture.Symbols, nil, nil, nil, "snappy")
	require.NoError(t, err)

	for _, tt := range []struct {
		msgType            remoteapi.WriteMessageType
		payload            []byte
		forceInjectHeaders bool
		expectHeaders      bool
	}{
		{
			msgType: remoteapi.WriteV1MessageType,
			payload: payloadV1,
		},
		{
			msgType:            remoteapi.WriteV1MessageType,
			payload:            payloadV1,
			forceInjectHeaders: true,
			expectHeaders:      true,
		},
		{
			msgType:       remoteapi.WriteV2MessageType,
			payload:       payloadV2,
			expectHeaders: true,
		},
	} {
		t.Run(fmt.Sprintf("msg=%v/force-inject-headers=%v", tt.msgType, tt.forceInjectHeaders), func(t *testing.T) {
			// Setup server side.
			appendable := &mockAppendable{}
			handler := NewWriteHandler(
				promslog.NewNopLogger(),
				nil,
				appendable,
				[]remoteapi.WriteMessageType{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType},
				false,
				false,
			)

			if tt.forceInjectHeaders {
				base := handler
				handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// Inject response header. This simulates PRWv1 server that uses PRWv2 response headers
					// for confirmation of samples. This is not against spec and we support it.
					w.Header().Set(rw20WrittenSamplesHeader, "2")

					base.ServeHTTP(w, r)
				})
			}

			srv := httptest.NewServer(handler)

			// Send message and do the parse response flow.
			c := &Client{Client: srv.Client(), urlString: srv.URL, timeout: 5 * time.Minute, writeProtoMsg: tt.msgType}

			stats, err := c.Store(t.Context(), tt.payload, 0)
			require.NoError(t, err)

			if tt.expectHeaders {
				require.True(t, stats.Confirmed)
				require.Equal(t, len(appendable.samples), stats.Samples)
			} else {
				require.False(t, stats.Confirmed)
			}
		})
	}
}

type mockAppendableV2Only struct {
	app *mockAppenderV2Only
}

type mockAppenderV2Only struct {
	storage.AppenderV2
	rolledBack bool
}

func (a *mockAppenderV2Only) Rollback() error {
	a.rolledBack = true
	return nil
}

func (m mockAppendableV2Only) AppenderV2(context.Context) storage.AppenderV2 {
	return m.app
}

func TestRemoteWriteHandler_RequiresExemplarAppenderV2(t *testing.T) {
	payloadV1, _, _, err := buildWriteRequest(nil, writeRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)
	payloadV2, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), writeV2RequestFixture.Timeseries, writeV2RequestFixture.Symbols, nil, nil, nil, "snappy")
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		msgType remoteapi.WriteMessageType
		payload []byte
	}{
		{name: "v1", msgType: remoteapi.WriteV1MessageType, payload: payloadV1},
		{name: "v2", msgType: remoteapi.WriteV2MessageType, payload: payloadV2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &mockAppenderV2Only{}
			handler := NewWriteHandler(
				promslog.NewNopLogger(),
				nil,
				mockAppendableV2Only{app: app},
				[]remoteapi.WriteMessageType{tc.msgType},
				false,
				false,
			)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(tc.payload))
			require.NoError(t, err)
			req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[tc.msgType])
			req.Header.Set("Content-Encoding", compression.Snappy)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			resp := recorder.Result()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			_ = resp.Body.Close()

			require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			require.Contains(t, string(body), "requires a storage.ExemplarAppenderV2")
			require.True(t, app.rolledBack)
		})
	}
}

func TestRemoteWriteHandler_HistogramWithExemplars(t *testing.T) {
	// Verify that for RW 1.0 and RW 2.0 requests containing only histograms and exemplars (no float samples),
	// histograms are appended before exemplars so that the series exists and its SeriesRef is passed
	// to AppendExemplars.
	for _, protoMsg := range []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType} {
		t.Run(string(protoMsg), func(t *testing.T) {
			appendable := &mockAppendable{}
			handler := NewWriteHandler(
				promslog.NewNopLogger(),
				nil,
				appendable,
				[]remoteapi.WriteMessageType{protoMsg},
				false,
				false,
			)

			lbls := labels.FromStrings("__name__", "hist_only_metric")
			var (
				payload []byte
				err     error
			)
			if protoMsg == remoteapi.WriteV1MessageType {
				payload, _, _, err = buildWriteRequest(nil, []prompb.TimeSeries{
					{
						Labels:     prompb.FromLabels(lbls, nil),
						Histograms: []prompb.Histogram{prompb.FromIntHistogram(1000, highSchemaHistogram)},
						Exemplars: []prompb.Exemplar{
							{
								Labels:    []prompb.Label{{Name: "trace_id", Value: "abc"}},
								Value:     1.5,
								Timestamp: 1000,
							},
						},
					},
				}, nil, nil, nil, nil, "snappy")
			} else {
				payload, _, _, _, err = buildV2WriteRequest(promslog.NewNopLogger(), []writev2.TimeSeries{
					{
						LabelsRefs: []uint32{0, 1},
						Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 1000, highSchemaHistogram)},
						Exemplars: []writev2.Exemplar{
							{
								LabelsRefs: []uint32{2, 3},
								Value:      1.5,
								Timestamp:  1000,
							},
						},
					},
				}, []string{"__name__", "hist_only_metric", "trace_id", "abc"}, nil, nil, nil, "snappy")
			}
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)
			req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[protoMsg])
			req.Header.Set("Content-Encoding", compression.Snappy)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			require.Equal(t, http.StatusNoContent, recorder.Result().StatusCode)

			require.Len(t, appendable.histograms, 1)
			require.Len(t, appendable.exemplars, 1)
			// Verify that AppendExemplar received the non-zero SeriesRef returned by AppendHistogram.
			require.Equal(t, int64(1000), appendable.latestExemplar[lbls.Hash()])
		})
	}
}

func TestRemoteWriteHandler_V2ExemplarOrderingAndRejectedSeries(t *testing.T) {
	t.Run("unsorted in-batch exemplars are sorted and ingested", func(t *testing.T) {
		appendable := &mockAppendable{}
		handler := NewWriteHandler(
			promslog.NewNopLogger(),
			nil,
			appendable,
			[]remoteapi.WriteMessageType{remoteapi.WriteV2MessageType},
			false,
			false,
		)
		payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), []writev2.TimeSeries{
			{
				LabelsRefs: []uint32{0, 1},
				Samples:    []writev2.Sample{{Timestamp: 2000, Value: 1}},
				Exemplars: []writev2.Exemplar{
					{LabelsRefs: []uint32{2, 3}, Value: 2, Timestamp: 2000},
					{LabelsRefs: []uint32{2, 4}, Value: 1, Timestamp: 1000},
				},
			},
		}, []string{"__name__", "test_metric", "trace_id", "t2", "t1"}, nil, nil, nil, "snappy")
		require.NoError(t, err)

		req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
		req.Header.Set("Content-Encoding", compression.Snappy)

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		resp := recorder.Result()
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		expectHeaderValue(t, 2, resp.Header.Get(rw20WrittenExemplarsHeader))
		require.Len(t, appendable.exemplars, 2)
		require.Equal(t, int64(1000), appendable.exemplars[0].t)
		require.Equal(t, int64(2000), appendable.exemplars[1].t)
	})

	t.Run("out of order exemplar vs earlier transaction returns 400", func(t *testing.T) {
		lbls := labels.FromStrings("__name__", "test_metric")
		appendable := &mockAppendable{
			latestSample:   map[uint64]int64{lbls.Hash(): 1000},
			latestExemplar: map[uint64]int64{lbls.Hash(): 1000},
		}
		handler := NewWriteHandler(
			promslog.NewNopLogger(),
			nil,
			appendable,
			[]remoteapi.WriteMessageType{remoteapi.WriteV2MessageType},
			false,
			false,
		)
		payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), []writev2.TimeSeries{
			{
				LabelsRefs: []uint32{0, 1},
				Samples:    []writev2.Sample{{Timestamp: 2000, Value: 1}},
				Exemplars: []writev2.Exemplar{
					{LabelsRefs: []uint32{2, 3}, Value: 1, Timestamp: 500},
				},
			},
		}, []string{"__name__", "test_metric", "trace_id", "t1"}, nil, nil, nil, "snappy")
		require.NoError(t, err)

		req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
		req.Header.Set("Content-Encoding", compression.Snappy)

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		resp := recorder.Result()
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		expectHeaderValue(t, 1, resp.Header.Get(rw20WrittenSamplesHeader))
		expectHeaderValue(t, 0, resp.Header.Get(rw20WrittenExemplarsHeader))
	})

	t.Run("new series with rejected sample does not ingest exemplar", func(t *testing.T) {
		appendable := &mockAppendable{}
		handler := NewWriteHandler(
			promslog.NewNopLogger(),
			nil,
			appendable,
			[]remoteapi.WriteMessageType{remoteapi.WriteV2MessageType},
			false,
			false,
		)
		payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), []writev2.TimeSeries{
			{
				LabelsRefs: []uint32{0, 1},
				Samples:    []writev2.Sample{{Timestamp: math.MaxInt64, Value: 1}},
				Exemplars: []writev2.Exemplar{
					{LabelsRefs: []uint32{2, 3}, Value: 1, Timestamp: 1000},
				},
			},
		}, []string{"__name__", "new_metric", "trace_id", "t1"}, nil, nil, nil, "snappy")
		require.NoError(t, err)

		req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
		req.Header.Set("Content-Encoding", compression.Snappy)

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		resp := recorder.Result()
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		expectHeaderValue(t, 0, resp.Header.Get(rw20WrittenSamplesHeader))
		expectHeaderValue(t, 0, resp.Header.Get(rw20WrittenExemplarsHeader))
		require.Empty(t, appendable.exemplars)
	})

	t.Run("AppendPartialError from Append still counts sample and histogram as written", func(t *testing.T) {
		appendable := &mockAppendable{
			appendSampleErr:    &storage.AppendPartialError{ExemplarErrors: []storage.ExemplarError{{Err: errors.New("some non-OOO exemplar error")}}},
			appendHistogramErr: &storage.AppendPartialError{ExemplarErrors: []storage.ExemplarError{{Err: storage.ErrOutOfOrderExemplar}}},
		}
		handler := NewWriteHandler(
			promslog.NewNopLogger(),
			nil,
			appendable,
			[]remoteapi.WriteMessageType{remoteapi.WriteV2MessageType},
			false,
			false,
		)
		payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), []writev2.TimeSeries{
			{
				LabelsRefs: []uint32{0, 1},
				Samples:    []writev2.Sample{{Timestamp: 1000, Value: 1}},
				Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 1000, highSchemaHistogram)},
			},
		}, []string{"__name__", "partial_err_metric"}, nil, nil, nil, "snappy")
		require.NoError(t, err)

		req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
		req.Header.Set("Content-Encoding", compression.Snappy)

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		resp := recorder.Result()
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		expectHeaderValue(t, 1, resp.Header.Get(rw20WrittenSamplesHeader))
		expectHeaderValue(t, 1, resp.Header.Get(rw20WrittenHistogramsHeader))
		require.Len(t, appendable.samples, 1)
		require.Len(t, appendable.histograms, 1)
	})
}

func TestTimeLimitAppenderV2_LimitExemplars(t *testing.T) {
	lbls := labels.FromStrings("__name__", "test_metric")

	t.Run("Append with inlined exemplars", func(t *testing.T) {
		appendable := &mockAppendable{
			latestExemplar: map[uint64]int64{lbls.Hash(): 500},
		}
		app := &timeLimitAppenderV2{
			AppenderV2: appendable.AppenderV2(t.Context()),
			maxTime:    1000,
		}

		input := []exemplar.Exemplar{
			{Labels: labels.FromStrings("id", "1"), Value: 1, Ts: 400},  // out of order (< 500)
			{Labels: labels.FromStrings("id", "2"), Value: 2, Ts: 2000}, // future (> maxTime)
			{Labels: labels.FromStrings("id", "3"), Value: 3, Ts: 900},  // valid (<= maxTime)
		}
		origFirstID := input[0].Labels.Get("id")
		origSecondID := input[1].Labels.Get("id")
		origThirdID := input[2].Labels.Get("id")

		_, err := app.Append(0, lbls, 0, 500, 1.0, nil, nil, storage.AOptions{Exemplars: input})
		var pErr *storage.AppendPartialError
		require.ErrorAs(t, err, &pErr)
		require.Len(t, pErr.ExemplarErrors, 2)
		require.ErrorIs(t, pErr.ExemplarErrors[0], storage.ErrOutOfBounds)
		require.Equal(t, 1, pErr.ExemplarErrors[0].Index)
		require.ErrorIs(t, pErr.ExemplarErrors[1], storage.ErrOutOfOrderExemplar)
		require.Equal(t, 0, pErr.ExemplarErrors[1].Index)

		// Caller's input slice must not be mutated in place.
		require.Equal(t, origFirstID, input[0].Labels.Get("id"))
		require.Equal(t, origSecondID, input[1].Labels.Get("id"))
		require.Equal(t, origThirdID, input[2].Labels.Get("id"))
		require.Len(t, appendable.samples, 1)
		require.Len(t, appendable.exemplars, 1)
		require.Equal(t, int64(900), appendable.exemplars[0].t)
	})

	t.Run("AppendExemplars", func(t *testing.T) {
		appendable := &mockAppendable{}
		baseApp := appendable.AppenderV2(t.Context()).(storage.ExemplarAppenderV2)
		app := newTimeLimitExemplarAppenderV2(baseApp, 1000)

		ref, err := app.Append(0, lbls, 0, 500, 1.0, nil, nil, storage.AOptions{})
		require.NoError(t, err)

		input := []exemplar.Exemplar{
			{Labels: labels.FromStrings("id", "1"), Value: 1, Ts: 2000}, // future (> maxTime)
			{Labels: labels.FromStrings("id", "2"), Value: 2, Ts: 900},  // valid (<= maxTime)
		}
		origFirstID := input[0].Labels.Get("id")
		origSecondID := input[1].Labels.Get("id")

		_, err = app.AppendExemplars(ref, lbls, input)
		var pErr *storage.AppendPartialError
		require.ErrorAs(t, err, &pErr)
		require.Len(t, pErr.ExemplarErrors, 1)
		require.ErrorIs(t, pErr.ExemplarErrors[0], storage.ErrOutOfBounds)

		// Caller's input slice must not be mutated in place.
		require.Equal(t, origFirstID, input[0].Labels.Get("id"))
		require.Equal(t, origSecondID, input[1].Labels.Get("id"))
		require.Len(t, appendable.exemplars, 1)
		require.Equal(t, int64(900), appendable.exemplars[0].t)
	})
}

func compressGzipForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	require.NoError(t, err)
	_, err = gw.Write(data)
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

func compressZstdForTest(t *testing.T, data []byte, opts ...zstd.EOption) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, opts...)
	require.NoError(t, err)
	defer enc.Close()
	return enc.EncodeAll(data, nil)
}

// compressZstdStreamForTest encodes data via the streaming writer so Frame_Content_Size is omitted.
func compressZstdStreamForTest(t *testing.T, data []byte, opts ...zstd.EOption) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, opts...)
	require.NoError(t, err)
	_, err = enc.Write(data)
	require.NoError(t, err)
	require.NoError(t, enc.Close())
	return buf.Bytes()
}

func TestRemoteWriteHandler_CompressionRC7(t *testing.T) {
	rawV2, err := writeV2RequestFixture.Marshal()
	require.NoError(t, err)
	rawV1, err := writeRequestFixture.Marshal()
	require.NoError(t, err)

	snappyV2 := snappy.Encode(nil, rawV2)
	gzipV2 := compressGzipForTest(t, rawV2)
	zstdV2 := compressZstdForTest(t, rawV2)
	mid := len(rawV2) / 2
	gzipConcatV2 := append(compressGzipForTest(t, rawV2[:mid]), compressGzipForTest(t, rawV2[mid:])...)
	zstdConcatV2 := append(compressZstdForTest(t, rawV2[:mid]), compressZstdForTest(t, rawV2[mid:])...)
	gzipV1 := compressGzipForTest(t, rawV1)
	zstdV1 := compressZstdForTest(t, rawV1)

	t.Run("v2 accepts snappy, gzip, and zstd with RFC 9110 header variations", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			headers []string
			body    []byte
		}{
			{name: "snappy", headers: []string{"snappy"}, body: snappyV2},
			{name: "gzip", headers: []string{"gzip"}, body: gzipV2},
			{name: "zstd", headers: []string{"zstd"}, body: zstdV2},
			{name: "concatenated gzip members", headers: []string{"gzip"}, body: gzipConcatV2},
			{name: "concatenated zstd frames", headers: []string{"zstd"}, body: zstdConcatV2},
			{name: "uppercase GZIP", headers: []string{"GZIP"}, body: gzipV2},
			{name: "mixed-case Zstd", headers: []string{"Zstd"}, body: zstdV2},
			{name: "whitespace around gzip", headers: []string{" \tgzip\t "}, body: gzipV2},
			{name: "empty list elements with zstd", headers: []string{", zstd, "}, body: zstdV2},
			{name: "empty header line plus gzip line", headers: []string{"", "gzip"}, body: gzipV2},
			{name: "omitted header defaults to snappy", headers: nil, body: snappyV2},
			{name: "single empty header defaults to snappy", headers: []string{""}, body: snappyV2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(tc.body))
				req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
				req.Header.Set(RemoteWriteVersionHeader, RemoteWriteVersion20HeaderValue)
				for _, h := range tc.headers {
					req.Header.Add("Content-Encoding", h)
				}

				appendable := &mockAppendable{}
				handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType}, false, false)

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				resp := rec.Result()
				t.Cleanup(func() { _ = resp.Body.Close() })
				out, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusNoContent, resp.StatusCode, string(out))
				require.Equal(t, rw2AcceptEncodingHeader, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, resp.Header.Get("Accept"))
				expectHeaderValue(t, 2, resp.Header.Get(rw20WrittenSamplesHeader))
				expectHeaderValue(t, 8, resp.Header.Get(rw20WrittenHistogramsHeader))
				expectHeaderValue(t, 2, resp.Header.Get(rw20WrittenExemplarsHeader))
				requireV2FixtureAppended(t, appendable, false, true, false)
			})
		}
	})

	t.Run("v1 rejects gzip and zstd with 415 and Accept-Encoding snappy", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			omitContentType bool
			enc             string
			body            []byte
		}{
			{name: "gzip", enc: "gzip", body: gzipV1},
			{name: "zstd", enc: "zstd", body: zstdV1},
			{name: "omitted content-type with gzip", omitContentType: true, enc: "gzip", body: gzipV1},
			{name: "stacked snappy and gzip", enc: "snappy, gzip", body: gzipV1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(tc.body))
				if !tc.omitContentType {
					req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType])
				}
				req.Header.Set("Content-Encoding", tc.enc)

				appendable := &mockAppendable{}
				handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV1MessageType, remoteapi.WriteV2MessageType}, false, false)

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				resp := rec.Result()
				t.Cleanup(func() { _ = resp.Body.Close() })
				require.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode)
				require.Equal(t, rw1AcceptEncodingHeader, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, resp.Header.Get("Accept"))
				require.Empty(t, appendable.samples)
			})
		}
	})

	t.Run("v2 rejects unsupported or stacked Content-Encoding with 415 and Accept-Encoding only", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			headers []string
		}{
			{name: "deflate", headers: []string{"deflate"}},
			{name: "multiple empty header lines", headers: []string{"", ""}},
			{name: "whitespace-only header value", headers: []string{" \t "}},
			{name: "comma-only header value", headers: []string{", \t ,"}},
			{name: "br", headers: []string{"br"}},
			{name: "identity", headers: []string{"identity"}},
			{name: "parameterized zstd", headers: []string{"zstd;q=1"}},
			{name: "non-ASCII Unicode fold gzip", headers: []string{"gz\u0130p"}},
			{name: "stacked snappy and gzip", headers: []string{"snappy, gzip"}},
			{name: "duplicate gzip", headers: []string{"gzip, gzip"}},
			{name: "multiple header lines", headers: []string{"snappy", "zstd"}},
			{name: "many stacked encodings truncated", headers: []string{strings.Repeat("a,", 1024)}},
			{name: "oversized single encoding truncated", headers: []string{strings.Repeat("x", maxLoggedEncodingLen*4)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader([]byte("test")))
				req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
				for _, h := range tc.headers {
					req.Header.Add("Content-Encoding", h)
				}

				appendable := &mockAppendable{}
				handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV2MessageType}, false, false)

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				resp := rec.Result()
				t.Cleanup(func() { _ = resp.Body.Close() })
				require.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode)
				require.Equal(t, rw2AcceptEncodingHeader, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, resp.Header.Get("Accept"))
				require.LessOrEqual(t, len(rec.Body.String()), maxLoggedEncodingLen+128)
			})
		}
	})

	t.Run("unsupported Content-Type returns 415 with Accept and no Accept-Encoding", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			acceptedMsgs remoteapi.MessageTypes
			contentType  string
		}{
			{
				name:         "malformed media type",
				acceptedMsgs: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
				contentType:  "application/json",
			},
			{
				name:         "unknown proto",
				acceptedMsgs: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
				contentType:  appProtoContentType + ";proto=unknown",
			},
			{
				name:         "unknown mode",
				acceptedMsgs: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
				contentType:  remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType] + ";mode=unknown",
			},
			{
				name:         "unaccepted v1 on v2-only handler",
				acceptedMsgs: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
				contentType:  remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType],
			},
			{
				name:         "omitted content-type on v2-only handler",
				acceptedMsgs: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
			},
			{
				name:         "unaccepted v2 on v1-only handler",
				acceptedMsgs: remoteapi.MessageTypes{remoteapi.WriteV1MessageType},
				contentType:  remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType],
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader([]byte("not-compressed")))
				if tc.contentType != "" {
					req.Header.Set("Content-Type", tc.contentType)
				}
				req.Header.Set("Content-Encoding", "br")

				appendable := &mockAppendable{}
				handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, tc.acceptedMsgs, false, false)

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				resp := rec.Result()
				t.Cleanup(func() { _ = resp.Body.Close() })
				require.Equal(t, http.StatusUnsupportedMediaType, resp.StatusCode)
				require.NotEmpty(t, resp.Header.Get("Accept"))
				require.Empty(t, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, appendable.samples)
			})
		}
	})

	t.Run("non-POST returns 405 even with unsupported Content-Encoding", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/write", http.NoBody)
		req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
		req.Header.Set("Content-Encoding", "br")

		appendable := &mockAppendable{}
		handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV2MessageType}, false, false)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		require.Empty(t, rec.Header().Get("Accept-Encoding"))
		require.Empty(t, rec.Header().Get("Accept"))
	})

	t.Run("malformed compressed bodies return 400 without Accept-Encoding", func(t *testing.T) {
		var framedSnappy bytes.Buffer
		sw := snappy.NewBufferedWriter(&framedSnappy)
		_, err := sw.Write(rawV2)
		require.NoError(t, err)
		require.NoError(t, sw.Close())

		dict := bytes.Repeat([]byte("prometheus_metric_label_"), 64)
		zstdWithDict := compressZstdForTest(t, rawV2, zstd.WithEncoderDictRaw(1, dict))
		zstdOversizedWindow := compressZstdForTest(
			t,
			make([]byte, rwZstdMaxWindowSize+1),
			zstd.WithWindowSize(rwZstdMaxWindowSize*2),
			zstd.WithSingleSegment(false),
		)

		gzipTrailingGarbage := append(append([]byte(nil), gzipV2...), []byte("garbage")...)
		zstdTrailingGarbage := append(append([]byte(nil), zstdV2...), []byte("garbage")...)

		for _, tc := range []struct {
			name    string
			enc     string
			body    []byte
			wantErr string
		}{
			{name: "snappy corrupt", enc: "snappy", body: []byte("not-snappy")},
			{name: "snappy empty body", enc: "snappy", body: nil},
			{name: "snappy truncated varint header", enc: "snappy", body: []byte{0xff, 0xff, 0xff, 0xff}},
			{name: "snappy framed format rejected", enc: "snappy", body: framedSnappy.Bytes()},
			{name: "gzip corrupt", enc: "gzip", body: []byte("not-gzip")},
			{name: "gzip truncated", enc: "gzip", body: gzipV2[:len(gzipV2)/2]},
			{name: "gzip empty body", enc: "gzip", body: nil},
			{name: "gzip trailing garbage", enc: "gzip", body: gzipTrailingGarbage},
			{name: "zstd corrupt", enc: "zstd", body: []byte("not-zstd")},
			{name: "zstd truncated", enc: "zstd", body: zstdV2[:len(zstdV2)/2]},
			{name: "zstd empty body", enc: "zstd", body: nil},
			{name: "zstd with dictionary rejected", enc: "zstd", body: zstdWithDict, wantErr: zstd.ErrUnknownDictionary.Error()},
			{name: "zstd window exceeding 8 MiB rejected", enc: "zstd", body: zstdOversizedWindow, wantErr: zstd.ErrWindowSizeExceeded.Error()},
			{name: "zstd trailing garbage", enc: "zstd", body: zstdTrailingGarbage},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(tc.body))
				req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
				req.Header.Set("Content-Encoding", tc.enc)

				appendable := &mockAppendable{}
				handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV2MessageType}, false, false)

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				resp := rec.Result()
				t.Cleanup(func() { _ = resp.Body.Close() })
				out, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				if tc.wantErr != "" {
					require.Contains(t, string(out), tc.wantErr)
				}
				require.Empty(t, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, resp.Header.Get("Accept"))
				require.Empty(t, appendable.samples)
			})
		}
	})

	t.Run("decompression bombs exceeding maxRemoteWriteDecodedSize return 400", func(t *testing.T) {
		zeros := make([]byte, maxRemoteWriteDecodedSize+1024)
		halfPlus := zeros[:maxRemoteWriteDecodedSize/2+1024]
		gzipMultiMemberBomb := append(compressGzipForTest(t, halfPlus), compressGzipForTest(t, halfPlus)...)
		zstdMultiFrameBomb := append(compressZstdStreamForTest(t, halfPlus), compressZstdStreamForTest(t, halfPlus)...)
		for _, tc := range []struct {
			name string
			enc  string
			body []byte
		}{
			{name: "snappy bomb", enc: "snappy", body: snappy.Encode(nil, zeros)},
			{name: "gzip bomb", enc: "gzip", body: compressGzipForTest(t, zeros)},
			{name: "gzip multi-member bomb", enc: "gzip", body: gzipMultiMemberBomb},
			{name: "zstd bomb", enc: "zstd", body: compressZstdForTest(t, zeros)},
			{name: "zstd streaming bomb (unknown frame size)", enc: "zstd", body: compressZstdStreamForTest(t, zeros)},
			{name: "zstd multi-frame streaming bomb", enc: "zstd", body: zstdMultiFrameBomb},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(tc.body))
				req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
				req.Header.Set("Content-Encoding", tc.enc)

				appendable := &mockAppendable{}
				handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV2MessageType}, false, false)

				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				resp := rec.Result()
				t.Cleanup(func() { _ = resp.Body.Close() })
				out, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				require.Equal(t, http.StatusBadRequest, resp.StatusCode)
				require.Contains(t, string(out), "decoded size exceeds")
				require.Empty(t, resp.Header.Get("Accept-Encoding"))
				require.Empty(t, resp.Header.Get("Accept"))
				require.Empty(t, appendable.samples)
			})
		}
	})

	t.Run("compressed body exceeding maxRemoteWriteDecodedSize returns 413", func(t *testing.T) {
		oversized := make([]byte, maxRemoteWriteDecodedSize+1)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(oversized))
		req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
		req.Header.Set("Content-Encoding", "gzip")

		appendable := &mockAppendable{}
		handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV2MessageType}, false, false)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.Empty(t, rec.Header().Get("Accept-Encoding"))
		require.Empty(t, rec.Header().Get("Accept"))
		require.Empty(t, appendable.samples)

		exactCompressed := oversized[:maxRemoteWriteDecodedSize]
		req = httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(exactCompressed))
		req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
		req.Header.Set("Content-Encoding", "gzip")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("exact maxRemoteWriteDecodedSize boundary", func(t *testing.T) {
		buf := make([]byte, maxRemoteWriteDecodedSize+1)
		exact := buf[:maxRemoteWriteDecodedSize]
		for _, tc := range []struct {
			name   string
			encode func([]byte) []byte
			decode func([]byte, int) ([]byte, error)
		}{
			{
				name:   "snappy",
				encode: func(b []byte) []byte { return snappy.Encode(nil, b) },
				decode: decodeSnappyBody,
			},
			{
				name:   "gzip",
				encode: func(b []byte) []byte { return compressGzipForTest(t, b) },
				decode: decodeGzipBody,
			},
			{
				name: "zstd",
				encode: func(b []byte) []byte {
					return compressZstdStreamForTest(t, b, zstd.WithWindowSize(rwZstdMaxWindowSize))
				},
				decode: decodeZstdBody,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, err := tc.decode(tc.encode(exact), maxRemoteWriteDecodedSize)
				require.NoError(t, err)
				require.Len(t, got, maxRemoteWriteDecodedSize)

				_, err = tc.decode(tc.encode(buf), maxRemoteWriteDecodedSize)
				require.ErrorContains(t, err, "decoded size exceeds")
			})
		}
	})

	t.Run("pooled decoders recover after errors and handle concurrent requests", func(t *testing.T) {
		zeros := make([]byte, maxRemoteWriteDecodedSize+1024)
		for _, tc := range []struct {
			enc   string
			bomb  []byte
			valid []byte
		}{
			{enc: "gzip", bomb: compressGzipForTest(t, zeros), valid: gzipV2},
			{enc: "zstd", bomb: compressZstdStreamForTest(t, zeros), valid: zstdV2},
		} {
			t.Run(tc.enc+" sequential reuse after error", func(t *testing.T) {
				appendable := &mockAppendable{}
				handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV2MessageType}, false, false)
				for _, bad := range [][]byte{[]byte("corrupt"), tc.bomb} {
					req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(bad))
					req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
					req.Header.Set("Content-Encoding", tc.enc)
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					require.Equal(t, http.StatusBadRequest, rec.Code)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(tc.valid))
				req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
				req.Header.Set("Content-Encoding", tc.enc)
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				require.Equal(t, http.StatusNoContent, rec.Code)
				require.Equal(t, rw2AcceptEncodingHeader, rec.Header().Get("Accept-Encoding"))
				requireV2FixtureAppended(t, appendable, false, true, false)
			})
		}

		t.Run("concurrent gzip and zstd decoding", func(t *testing.T) {
			const workers = 16
			errs := make(chan error, workers)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Go(func() {
					st := writev2.NewSymbolTable()
					name := fmt.Sprintf("concurrent_metric_%d", i)
					refs := st.SymbolizeLabels(labels.FromStrings(labels.MetricName, name), nil)
					raw, err := (&writev2.Request{
						Symbols:    st.Symbols(),
						Timeseries: []writev2.TimeSeries{{LabelsRefs: refs, Samples: []writev2.Sample{{Value: float64(i), Timestamp: 1000}}}},
					}).Marshal()
					if err != nil {
						errs <- err
						return
					}
					enc := "gzip"
					var body []byte
					if i%2 == 0 {
						var buf bytes.Buffer
						gw := gzip.NewWriter(&buf)
						if _, err = gw.Write(raw); err != nil {
							errs <- err
							return
						}
						if err = gw.Close(); err != nil {
							errs <- err
							return
						}
						body = buf.Bytes()
					} else {
						enc = "zstd"
						zw, err := zstd.NewWriter(nil)
						if err != nil {
							errs <- err
							return
						}
						body = zw.EncodeAll(raw, nil)
						if err = zw.Close(); err != nil {
							errs <- err
							return
						}
					}
					appendable := &mockAppendable{}
					handler := NewWriteHandler(promslog.NewNopLogger(), nil, appendable, remoteapi.MessageTypes{remoteapi.WriteV2MessageType}, false, false)
					req := httptest.NewRequest(http.MethodPost, "/api/v1/write", bytes.NewReader(body))
					req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
					req.Header.Set("Content-Encoding", enc)
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)
					if rec.Code != http.StatusNoContent {
						errs <- fmt.Errorf("worker %d (%s): status %d: %s", i, enc, rec.Code, rec.Body.String())
						return
					}
					if got := rec.Header().Get("Accept-Encoding"); got != rw2AcceptEncodingHeader {
						errs <- fmt.Errorf("worker %d (%s): Accept-Encoding=%q", i, enc, got)
						return
					}
					if len(appendable.samples) != 1 || appendable.samples[0].l.Get(labels.MetricName) != name || appendable.samples[0].v != float64(i) {
						errs <- fmt.Errorf("worker %d (%s): unexpected samples %+v", i, enc, appendable.samples)
					}
				})
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				require.NoError(t, err)
			}
		})
	})
}

func TestRemoteWriteHandler_SortedLabels(t *testing.T) {
	t.Run("v1", func(t *testing.T) {
		sendV1 := func(t *testing.T, timeseries []prompb.TimeSeries) (*httptest.ResponseRecorder, *mockAppendable, prometheus.Gatherer) {
			t.Helper()
			payload, _, _, err := buildWriteRequest(nil, timeseries, nil, nil, nil, nil, "snappy")
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)
			req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV1MessageType])
			req.Header.Set("Content-Encoding", compression.Snappy)

			reg := prometheus.NewRegistry()
			appendable := &mockAppendable{}
			handler := NewWriteHandler(promslog.NewNopLogger(), reg, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV1MessageType}, false, false)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			return recorder, appendable, reg
		}

		t.Run("sorted labels with sample, histogram, and exemplar succeed", func(t *testing.T) {
			rec, app, reg := sendV1(t, []prompb.TimeSeries{
				{
					Labels: []prompb.Label{
						{Name: "__name__", Value: "test_metric"},
						{Name: "a", Value: "1"},
						{Name: "b", Value: "2"},
					},
					Samples:    []prompb.Sample{{Value: 1, Timestamp: 100}},
					Histograms: []prompb.Histogram{prompb.FromIntHistogram(200, &testHistogram)},
					Exemplars: []prompb.Exemplar{{
						Labels:    []prompb.Label{{Name: "a", Value: "1"}, {Name: "trace_id", Value: "abc"}},
						Value:     1.5,
						Timestamp: 100,
					}},
				},
			})
			require.Equal(t, http.StatusNoContent, rec.Code)
			require.Len(t, app.samples, 1)
			require.Len(t, app.histograms, 1)
			require.Len(t, app.exemplars, 1)
			require.Equal(t, float64(0), counterValue(t, reg, "prometheus_api_remote_write_invalid_labels_samples_total"))
		})

		t.Run("unsorted series labels with sample rejected with 400", func(t *testing.T) {
			rec, app, reg := sendV1(t, []prompb.TimeSeries{
				{
					Labels: []prompb.Label{
						{Name: "b", Value: "2"},
						{Name: "__name__", Value: "test_metric"},
					},
					Samples: []prompb.Sample{{Value: 1, Timestamp: 100}, {Value: 2, Timestamp: 200}},
				},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), errUnsortedLabels.Error())
			require.Empty(t, app.samples)
			require.Equal(t, float64(2), counterValue(t, reg, "prometheus_api_remote_write_invalid_labels_samples_total"))
		})

		t.Run("unsorted series labels with histogram rejected with 400", func(t *testing.T) {
			rec, app, reg := sendV1(t, []prompb.TimeSeries{
				{
					Labels: []prompb.Label{
						{Name: "z", Value: "1"},
						{Name: "__name__", Value: "test_hist"},
					},
					Histograms: []prompb.Histogram{prompb.FromIntHistogram(200, &testHistogram)},
				},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), errUnsortedLabels.Error())
			require.Empty(t, app.histograms)
			require.Equal(t, float64(1), counterValue(t, reg, "prometheus_api_remote_write_invalid_labels_samples_total"))
		})

		t.Run("unsorted series rolls back prior valid series in v1 batch", func(t *testing.T) {
			rec, app, reg := sendV1(t, []prompb.TimeSeries{
				{
					Labels:  []prompb.Label{{Name: "__name__", Value: "valid_metric"}, {Name: "a", Value: "1"}},
					Samples: []prompb.Sample{{Value: 1, Timestamp: 100}},
				},
				{
					Labels:  []prompb.Label{{Name: "b", Value: "2"}, {Name: "__name__", Value: "unsorted_metric"}},
					Samples: []prompb.Sample{{Value: 2, Timestamp: 200}},
				},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), errUnsortedLabels.Error())
			require.Empty(t, app.samples)
			require.Equal(t, float64(1), counterValue(t, reg, "prometheus_api_remote_write_invalid_labels_samples_total"))
		})

		t.Run("unsorted exemplar labels are dropped while valid series sample is ingested", func(t *testing.T) {
			rec, app, _ := sendV1(t, []prompb.TimeSeries{
				{
					Labels:  []prompb.Label{{Name: "__name__", Value: "test_metric"}},
					Samples: []prompb.Sample{{Value: 1, Timestamp: 100}},
					Exemplars: []prompb.Exemplar{
						{
							Labels:    []prompb.Label{{Name: "z", Value: "1"}, {Name: "a", Value: "2"}},
							Value:     1.5,
							Timestamp: 100,
						},
						{
							Labels:    []prompb.Label{{Name: "a", Value: "2"}, {Name: "z", Value: "1"}},
							Value:     2.5,
							Timestamp: 200,
						},
					},
				},
			})
			require.Equal(t, http.StatusNoContent, rec.Code)
			require.Len(t, app.samples, 1)
			require.Len(t, app.exemplars, 1)
			require.Equal(t, int64(200), app.exemplars[0].t)
		})
	})

	t.Run("v2", func(t *testing.T) {
		sendV2 := func(t *testing.T, timeseries []writev2.TimeSeries, symbols []string, enableTypeAndUnitLabels, appendMetadata bool) (*httptest.ResponseRecorder, *mockAppendable, prometheus.Gatherer) {
			t.Helper()
			payload, _, _, _, err := buildV2WriteRequest(promslog.NewNopLogger(), timeseries, symbols, nil, nil, nil, "snappy")
			require.NoError(t, err)

			req, err := http.NewRequest(http.MethodPost, "", bytes.NewReader(payload))
			require.NoError(t, err)
			req.Header.Set("Content-Type", remoteWriteContentTypeHeaders[remoteapi.WriteV2MessageType])
			req.Header.Set("Content-Encoding", compression.Snappy)
			req.Header.Set(RemoteWriteVersionHeader, RemoteWriteVersion20HeaderValue)

			reg := prometheus.NewRegistry()
			appendable := &mockAppendable{}
			handler := NewWriteHandler(promslog.NewNopLogger(), reg, appendable, []remoteapi.WriteMessageType{remoteapi.WriteV2MessageType}, enableTypeAndUnitLabels, appendMetadata)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			return recorder, appendable, reg
		}

		// Symbols: 0="", 1="__name__", 2="test_metric", 3="a", 4="1", 5="b", 6="2",
		// 7="trace_id", 8="abc", 9="seconds", 10="help text"
		symbols := []string{"", "__name__", "test_metric", "a", "1", "b", "2", "trace_id", "abc", "seconds", "help text"}

		t.Run("sorted labels with sample, histogram, exemplar, and metadata succeed", func(t *testing.T) {
			rec, app, reg := sendV2(t, []writev2.TimeSeries{
				{
					LabelsRefs: []uint32{1, 2, 3, 4, 5, 6},
					Metadata: writev2.Metadata{
						Type:    writev2.Metadata_METRIC_TYPE_COUNTER,
						HelpRef: 10,
						UnitRef: 9,
					},
					Samples:    []writev2.Sample{{Timestamp: 100, Value: 1}},
					Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 200, &testHistogram)},
					Exemplars: []writev2.Exemplar{{
						LabelsRefs: []uint32{3, 4, 7, 8},
						Value:      1.5,
						Timestamp:  100,
					}},
				},
			}, symbols, true, true)
			require.Equal(t, http.StatusNoContent, rec.Code)
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenSamplesHeader))
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenHistogramsHeader))
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenExemplarsHeader))
			require.Len(t, app.samples, 1)
			require.Len(t, app.histograms, 1)
			require.Len(t, app.exemplars, 1)
			require.Len(t, app.metadata, 1)
			require.Equal(t, float64(0), counterValue(t, reg, "prometheus_api_remote_write_invalid_labels_samples_total"))
		})

		t.Run("unsorted series labels with sample, histogram, metadata, and type-and-unit-labels rejected with 400", func(t *testing.T) {
			rec, app, reg := sendV2(t, []writev2.TimeSeries{
				{
					// b="2", __name__="test_metric" (unsorted)
					LabelsRefs: []uint32{5, 6, 1, 2},
					Metadata: writev2.Metadata{
						Type:    writev2.Metadata_METRIC_TYPE_COUNTER,
						HelpRef: 10,
						UnitRef: 9,
					},
					Samples:    []writev2.Sample{{Timestamp: 100, Value: 1}},
					Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 200, &testHistogram)},
					Exemplars: []writev2.Exemplar{{
						LabelsRefs: []uint32{7, 8},
						Value:      1.5,
						Timestamp:  100,
					}},
				},
			}, symbols, true, true)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), errUnsortedLabels.Error())
			expectHeaderValue(t, 0, rec.Header().Get(rw20WrittenSamplesHeader))
			expectHeaderValue(t, 0, rec.Header().Get(rw20WrittenHistogramsHeader))
			expectHeaderValue(t, 0, rec.Header().Get(rw20WrittenExemplarsHeader))
			require.Empty(t, app.samples)
			require.Empty(t, app.histograms)
			require.Empty(t, app.exemplars)
			require.Empty(t, app.metadata)
			require.Equal(t, float64(2), counterValue(t, reg, "prometheus_api_remote_write_invalid_labels_samples_total"))
		})

		t.Run("partial write rejects unsorted series while ingesting valid series", func(t *testing.T) {
			rec, app, reg := sendV2(t, []writev2.TimeSeries{
				{
					// Unsorted: a="1", __name__="test_metric"
					LabelsRefs: []uint32{3, 4, 1, 2},
					Samples:    []writev2.Sample{{Timestamp: 100, Value: 1}},
					Histograms: []writev2.Histogram{writev2.FromFloatHistogram(0, 200, testHistogram.ToFloat(nil))},
				},
				{
					// Sorted: __name__="test_metric", b="2"
					LabelsRefs: []uint32{1, 2, 5, 6},
					Metadata: writev2.Metadata{
						Type:    writev2.Metadata_METRIC_TYPE_GAUGE,
						HelpRef: 10,
					},
					Samples:    []writev2.Sample{{Timestamp: 300, Value: 3}},
					Histograms: []writev2.Histogram{writev2.FromIntHistogram(0, 400, &testHistogram)},
					Exemplars: []writev2.Exemplar{{
						LabelsRefs: []uint32{7, 8},
						Value:      1.5,
						Timestamp:  300,
					}},
				},
			}, symbols, false, true)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), errUnsortedLabels.Error())
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenSamplesHeader))
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenHistogramsHeader))
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenExemplarsHeader))
			require.Len(t, app.samples, 1)
			testutil.RequireEqual(t, labels.FromStrings("__name__", "test_metric", "b", "2"), app.samples[0].l)
			require.Len(t, app.histograms, 1)
			require.Len(t, app.exemplars, 1)
			require.Len(t, app.metadata, 1)
			require.Equal(t, float64(2), counterValue(t, reg, "prometheus_api_remote_write_invalid_labels_samples_total"))
		})

		t.Run("unsorted exemplar labels rejected with 400 while valid sample and sorted exemplar succeed", func(t *testing.T) {
			rec, app, _ := sendV2(t, []writev2.TimeSeries{
				{
					LabelsRefs: []uint32{1, 2, 3, 4},
					Samples:    []writev2.Sample{{Timestamp: 100, Value: 1}},
					Exemplars: []writev2.Exemplar{
						{
							// Unsorted: trace_id="abc", a="1"
							LabelsRefs: []uint32{7, 8, 3, 4},
							Value:      1.5,
							Timestamp:  100,
						},
						{
							// Sorted: a="1", trace_id="abc"
							LabelsRefs: []uint32{3, 4, 7, 8},
							Value:      2.5,
							Timestamp:  200,
						},
					},
				},
			}, symbols, false, false)
			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), errUnsortedLabels.Error())
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenSamplesHeader))
			expectHeaderValue(t, 1, rec.Header().Get(rw20WrittenExemplarsHeader))
			require.Len(t, app.samples, 1)
			require.Len(t, app.exemplars, 1)
			require.Equal(t, int64(200), app.exemplars[0].t)
		})
	})
}

func counterValue(t *testing.T, g prometheus.Gatherer, name string) float64 {
	t.Helper()
	mfs, err := g.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == name {
			require.Len(t, mf.GetMetric(), 1)
			return mf.GetMetric()[0].GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s not found", name)
	return 0
}
