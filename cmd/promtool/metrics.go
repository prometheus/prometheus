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
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/prompb"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/util/fmtutil"
)

// PushMetrics to a prometheus remote write (for testing purpose only).
func PushMetrics(url *url.URL, roundTripper http.RoundTripper, headers map[string]string, timeout time.Duration, protoMsg, apiPath string, labels map[string]string, files ...string) int {
	addressURL, err := url.Parse(url.String())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return failureExitCode
	}

	// Build HTTP client with custom transport for headers.
	httpClient := &http.Client{
		Transport: &setHeadersTransport{
			RoundTripper: roundTripper,
			headers:      headers,
		},
		Timeout: timeout,
	}

	// Create remote write API client.
	writeAPI, err := remoteapi.NewAPI(
		addressURL.String(),
		remoteapi.WithAPIPath(apiPath),
		remoteapi.WithAPIHTTPClient(httpClient),
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return failureExitCode
	}

	// Determine message type based on protobuf_message flag.
	var messageType remoteapi.WriteMessageType
	switch protoMsg {
	case "io.prometheus.write.v2.Request":
		messageType = remoteapi.WriteV2MessageType
	case "prometheus.WriteRequest":
		messageType = remoteapi.WriteV1MessageType
	default:
		fmt.Fprintf(os.Stderr, "  FAILED: invalid protobuf message %q, must be prometheus.WriteRequest or io.prometheus.write.v2.Request\n", protoMsg)
		return failureExitCode
	}

	var data []byte
	var failed bool

	if len(files) == 0 {
		data, err = io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "  FAILED:", err)
			return failureExitCode
		}
		fmt.Print("Parsing standard input\n")
		if parseAndPushMetrics(writeAPI, messageType, data, labels) {
			fmt.Print("  SUCCESS: metrics pushed to remote write.\n")
			return successExitCode
		}
		return failureExitCode
	}

	for _, file := range files {
		data, err = os.ReadFile(file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "  FAILED:", err)
			failed = true
			continue
		}

		fmt.Printf("Parsing metrics file %s\n", file)
		if parseAndPushMetrics(writeAPI, messageType, data, labels) {
			fmt.Printf("  SUCCESS: metrics file %s pushed to remote write.\n", file)
			continue
		}
		failed = true
	}

	if failed {
		return failureExitCode
	}

	return successExitCode
}

func parseAndPushMetrics(writeAPI *remoteapi.API, messageType remoteapi.WriteMessageType, data []byte, labels map[string]string) bool {
	metricsData, err := fmtutil.MetricTextToWriteRequest(bytes.NewReader(data), labels)
	if err != nil {
		fmt.Fprintln(os.Stderr, "  FAILED:", err)
		return false
	}

	// The payload has to be the message announced by messageType: remoteapi.Write
	// marshals whatever it is given and only uses messageType for the headers.
	var msg any = metricsData
	if messageType == remoteapi.WriteV2MessageType {
		msg = writeRequestToV2(metricsData)
	}

	// Use remoteapi.Write which handles marshaling and compression internally.
	stats, err := writeAPI.Write(context.Background(), messageType, remoteapi.WriteModeNone, msg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "  FAILED:", err)
		return false
	}
	// remoteapi.Write does not know whether the payload was empty, so it accepts
	// a 2xx response whose Remote Write 2.0 statistics report nothing written.
	// Check that case the same way as storage/remote/queue_manager.go.
	// https://prometheus.io/docs/specs/remote_write_spec_2_0/#required-written-response-headers
	if messageType == remoteapi.WriteV2MessageType && len(metricsData.Timeseries) > 0 && !stats.Async && stats.NoDataWritten() {
		fmt.Fprintf(os.Stderr, "  FAILED: sent %d series, but the receiver reported that no samples, histograms or exemplars were written\n", len(metricsData.Timeseries))
		return false
	}

	return true
}

// writeRequestToV2 converts a Remote Write 1.0 request built by fmtutil into a
// Remote Write 2.0 request. It assumes what fmtutil produces: series that carry
// only float samples, and one metadata entry per metric family.
func writeRequestToV2(v1 *prompb.WriteRequest) *writev2.Request {
	metadata := make(map[string]prompb.MetricMetadata, len(v1.Metadata))
	for _, m := range v1.Metadata {
		metadata[m.MetricFamilyName] = m
	}

	symbols := writev2.NewSymbolTable()
	v2 := &writev2.Request{
		Timeseries: make([]writev2.TimeSeries, 0, len(v1.Timeseries)),
	}
	for _, ts := range v1.Timeseries {
		var (
			name string
			out  = writev2.TimeSeries{
				LabelsRefs: make([]uint32, 0, 2*len(ts.Labels)),
				Samples:    make([]writev2.Sample, 0, len(ts.Samples)),
			}
		)
		for _, l := range ts.Labels {
			if l.Name == model.MetricNameLabel {
				name = l.Value
			}
			out.LabelsRefs = append(out.LabelsRefs, symbols.Symbolize(l.Name), symbols.Symbolize(l.Value))
		}
		for _, s := range ts.Samples {
			out.Samples = append(out.Samples, writev2.Sample{Value: s.Value, Timestamp: s.Timestamp})
		}

		// Metadata is keyed by metric family, while the series of histograms
		// and summaries carry a suffix on top of the family name.
		m, ok := metadata[name]
		if !ok {
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				if family, found := strings.CutSuffix(name, suffix); found {
					m, ok = metadata[family]
					break
				}
			}
		}
		if ok {
			// Both protocol versions use the same numbers for the metric types.
			out.Metadata = writev2.Metadata{
				Type:    writev2.Metadata_MetricType(m.Type),
				HelpRef: symbols.Symbolize(m.Help),
				UnitRef: symbols.Symbolize(m.Unit),
			}
		}
		v2.Timeseries = append(v2.Timeseries, out)
	}
	v2.Symbols = symbols.Symbols()
	return v2
}

type setHeadersTransport struct {
	http.RoundTripper
	headers map[string]string
}

func (s *setHeadersTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for key, value := range s.headers {
		req.Header.Set(key, value)
	}
	return s.RoundTripper.RoundTrip(req)
}
