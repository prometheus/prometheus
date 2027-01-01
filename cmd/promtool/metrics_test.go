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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/prompb"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
)

// setupTestServer creates a test server with a mock storage for remote write testing.
func setupTestServer(t *testing.T, supportedTypes remoteapi.MessageTypes) (*httptest.Server, *mockStorage, *url.URL) {
	t.Helper()

	store := &mockStorage{}
	handler := remoteapi.NewWriteHandler(store, supportedTypes)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	return server, store, serverURL
}

// createMetricsFile creates a temporary file with the given metrics data.
func createMetricsFile(t *testing.T, metricsData string) string {
	t.Helper()

	tmpFile := t.TempDir() + "/metrics.txt"
	err := os.WriteFile(tmpFile, []byte(metricsData), 0o644)
	require.NoError(t, err)

	return tmpFile
}

func TestPushMetrics(t *testing.T) {
	tests := []struct {
		name        string
		metricsData string
		protoMsg    string
		serverTypes remoteapi.MessageTypes
		// expSeries maps the labels of each expected series to its sample value.
		expSeries map[string]float64
		// expMetadata maps the labels of each expected series to its metadata,
		// which only Remote Write 2.0 carries per series.
		expMetadata map[string]metadata.Metadata
		// expTimestamp is the timestamp expected on every sample, if set.
		expTimestamp int64
	}{
		{
			name: "successful push with gauge metrics (V1)",
			metricsData: `# HELP test_metric A test metric
# TYPE test_metric gauge
test_metric{label="value1"} 42.0
test_metric{label="value2"} 43.0
`,
			protoMsg:    "prometheus.WriteRequest",
			serverTypes: remoteapi.MessageTypes{remoteapi.WriteV1MessageType},
			expSeries: map[string]float64{
				`{__name__="test_metric", job="test", label="value1"}`: 42,
				`{__name__="test_metric", job="test", label="value2"}`: 43,
			},
		},
		{
			name: "successful push with counter metrics (V1)",
			metricsData: `# HELP test_counter A test counter
# TYPE test_counter counter
test_counter 100
`,
			protoMsg:    "prometheus.WriteRequest",
			serverTypes: remoteapi.MessageTypes{remoteapi.WriteV1MessageType},
			expSeries: map[string]float64{
				`{__name__="test_counter", job="test"}`: 100,
			},
		},
		{
			name: "successful push with gauge metrics (V2)",
			metricsData: `# HELP test_metric A test metric
# TYPE test_metric gauge
test_metric{label="value1"} 42.0
test_metric{label="value2"} 43.0
`,
			protoMsg:    "io.prometheus.write.v2.Request",
			serverTypes: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
			expSeries: map[string]float64{
				`{__name__="test_metric", job="test", label="value1"}`: 42,
				`{__name__="test_metric", job="test", label="value2"}`: 43,
			},
			expMetadata: map[string]metadata.Metadata{
				`{__name__="test_metric", job="test", label="value1"}`: {Type: model.MetricTypeGauge, Help: "A test metric"},
				`{__name__="test_metric", job="test", label="value2"}`: {Type: model.MetricTypeGauge, Help: "A test metric"},
			},
		},
		{
			name: "successful push with histogram metrics (V2)",
			metricsData: `# HELP test_histogram A test histogram
# TYPE test_histogram histogram
test_histogram_bucket{le="1"} 2
test_histogram_bucket{le="+Inf"} 3
test_histogram_sum 4.5
test_histogram_count 3
`,
			protoMsg:    "io.prometheus.write.v2.Request",
			serverTypes: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
			expSeries: map[string]float64{
				`{__name__="test_histogram_bucket", job="test", le="1"}`:    2,
				`{__name__="test_histogram_bucket", job="test", le="+Inf"}`: 3,
				`{__name__="test_histogram_sum", job="test"}`:               4.5,
				`{__name__="test_histogram_count", job="test"}`:             3,
			},
			expMetadata: map[string]metadata.Metadata{
				`{__name__="test_histogram_bucket", job="test", le="1"}`:    {Type: model.MetricTypeHistogram, Help: "A test histogram"},
				`{__name__="test_histogram_bucket", job="test", le="+Inf"}`: {Type: model.MetricTypeHistogram, Help: "A test histogram"},
				`{__name__="test_histogram_sum", job="test"}`:               {Type: model.MetricTypeHistogram, Help: "A test histogram"},
				`{__name__="test_histogram_count", job="test"}`:             {Type: model.MetricTypeHistogram, Help: "A test histogram"},
			},
		},
		{
			name: "successful push with several metric families and timestamps (V2)",
			metricsData: `# HELP test_summary A test summary
# TYPE test_summary summary
test_summary{quantile="0.5"} 1 1700000000000
test_summary{quantile="0.9"} 2 1700000000000
test_summary_sum 10 1700000000000
test_summary_count 5 1700000000000
# HELP test_gauge A test gauge
# TYPE test_gauge gauge
test_gauge 7 1700000000000
test_untyped 3 1700000000000
`,
			protoMsg:    "io.prometheus.write.v2.Request",
			serverTypes: remoteapi.MessageTypes{remoteapi.WriteV2MessageType},
			expSeries: map[string]float64{
				`{__name__="test_summary", job="test", quantile="0.5"}`: 1,
				`{__name__="test_summary", job="test", quantile="0.9"}`: 2,
				`{__name__="test_summary_sum", job="test"}`:             10,
				`{__name__="test_summary_count", job="test"}`:           5,
				`{__name__="test_gauge", job="test"}`:                   7,
				`{__name__="test_untyped", job="test"}`:                 3,
			},
			expMetadata: map[string]metadata.Metadata{
				`{__name__="test_summary", job="test", quantile="0.5"}`: {Type: model.MetricTypeSummary, Help: "A test summary"},
				`{__name__="test_summary", job="test", quantile="0.9"}`: {Type: model.MetricTypeSummary, Help: "A test summary"},
				`{__name__="test_summary_sum", job="test"}`:             {Type: model.MetricTypeSummary, Help: "A test summary"},
				`{__name__="test_summary_count", job="test"}`:           {Type: model.MetricTypeSummary, Help: "A test summary"},
				`{__name__="test_gauge", job="test"}`:                   {Type: model.MetricTypeGauge, Help: "A test gauge"},
				`{__name__="test_untyped", job="test"}`:                 {Type: model.MetricTypeUnknown},
			},
			expTimestamp: 1700000000000,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, store, serverURL := setupTestServer(t, tc.serverTypes)
			tmpFile := createMetricsFile(t, tc.metricsData)

			status := PushMetrics(
				serverURL,
				http.DefaultTransport,
				map[string]string{},
				30*time.Second,
				tc.protoMsg,
				"/api/v1/write",
				map[string]string{"job": "test"},
				tmpFile,
			)

			require.Equal(t, successExitCode, status)
			require.True(t, store.called, "Handler should have been called")
			require.NoError(t, store.lastErr, "Handler should not have returned an error")
			require.NotEmpty(t, store.receivedData, "Request should contain data (compression and decompression successful)")
			require.Contains(t, store.receivedContentType, "application/x-protobuf", "Content-Type should be protobuf")

			// The payload must decode as the message announced in the Content-Type.
			gotSeries := map[string]float64{}
			switch tc.protoMsg {
			case "io.prometheus.write.v2.Request":
				var req writev2.Request
				require.NoError(t, req.Unmarshal(store.receivedData))
				require.NotEmpty(t, req.Symbols)
				require.Empty(t, req.Symbols[0], "The first symbol must be the empty string")
				gotMetadata := map[string]metadata.Metadata{}
				b := labels.NewScratchBuilder(0)
				for _, ts := range req.Timeseries {
					lset, err := ts.ToLabels(&b, req.Symbols)
					require.NoError(t, err)
					require.Len(t, ts.Samples, 1)
					gotSeries[lset.String()] = ts.Samples[0].Value
					if tc.expTimestamp != 0 {
						require.Equal(t, tc.expTimestamp, ts.Samples[0].Timestamp)
					}
					gotMetadata[lset.String()], err = ts.ToMetadata(req.Symbols)
					require.NoError(t, err)
				}
				require.Equal(t, tc.expMetadata, gotMetadata)
			default:
				var req prompb.WriteRequest
				require.NoError(t, req.Unmarshal(store.receivedData))
				b := labels.NewScratchBuilder(0)
				for _, ts := range req.Timeseries {
					require.Len(t, ts.Samples, 1)
					gotSeries[ts.ToLabels(&b, nil).String()] = ts.Samples[0].Value
					if tc.expTimestamp != 0 {
						require.Equal(t, tc.expTimestamp, ts.Samples[0].Timestamp)
					}
				}
			}
			require.Equal(t, tc.expSeries, gotSeries)
		})
	}
}

// mockStorage is a simple mock for testing the remote write handler.
type mockStorage struct {
	// reportNothingWritten makes the receiver report that no data was written.
	reportNothingWritten bool

	called              bool
	lastErr             error
	receivedData        []byte
	receivedContentType string
}

func (m *mockStorage) Store(req *http.Request, msgType remoteapi.WriteMessageType, _ remoteapi.WriteMode) (*remoteapi.WriteResponse, error) {
	m.called = true

	// Capture content-type header.
	m.receivedContentType = req.Header.Get("Content-Type")

	if req.Body != nil {
		data, err := io.ReadAll(req.Body)
		if err == nil {
			m.receivedData = data
		}
	}

	if m.lastErr != nil {
		return nil, m.lastErr
	}
	resp := remoteapi.NewWriteResponse()
	resp.SetStatusCode(http.StatusNoContent)
	if msgType == remoteapi.WriteV2MessageType {
		// A Remote Write 2.0 receiver reports how much it wrote.
		var stats remoteapi.WriteResponseStats
		var v2 writev2.Request
		if !m.reportNothingWritten && v2.Unmarshal(m.receivedData) == nil {
			for _, ts := range v2.Timeseries {
				stats.Samples += len(ts.Samples)
			}
		}
		resp.SetStats(stats)
	}
	return resp, nil
}

func TestPushMetricsInvalidProtoMsg(t *testing.T) {
	_, store, serverURL := setupTestServer(t, remoteapi.MessageTypes{remoteapi.WriteV1MessageType})
	tmpFile := createMetricsFile(t, "test_metric 1\n")

	status := PushMetrics(
		serverURL,
		http.DefaultTransport,
		map[string]string{},
		30*time.Second,
		"blablalba", // Invalid protoMsg.
		"/api/v1/write",
		map[string]string{"job": "test"},
		tmpFile,
	)

	require.Equal(t, failureExitCode, status)
	require.False(t, store.called, "Handler should not have been called for invalid protoMsg")
}

func TestPushMetricsV2NothingWritten(t *testing.T) {
	_, store, serverURL := setupTestServer(t, remoteapi.MessageTypes{remoteapi.WriteV2MessageType})
	store.reportNothingWritten = true
	tmpFile := createMetricsFile(t, "test_metric 1\n")

	status := PushMetrics(
		serverURL,
		http.DefaultTransport,
		map[string]string{},
		30*time.Second,
		"io.prometheus.write.v2.Request",
		"/api/v1/write",
		map[string]string{"job": "test"},
		tmpFile,
	)

	require.True(t, store.called, "Handler should have been called")
	require.Equal(t, failureExitCode, status, "A receiver that wrote nothing must not be reported as a success")
}
