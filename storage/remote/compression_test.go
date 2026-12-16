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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/golang/snappy"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	remoteapi "github.com/prometheus/client_golang/exp/api/remote"
	config_util "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	writev2 "github.com/prometheus/prometheus/prompb/io/prometheus/write/v2"
	"github.com/prometheus/prometheus/tsdb/record"
)

func decodePayloadForTest(t *testing.T, enc string, body []byte) []byte {
	t.Helper()
	switch enc {
	case "snappy":
		out, err := snappy.Decode(nil, body)
		require.NoError(t, err)
		return out
	case "gzip":
		gr, err := gzip.NewReader(bytes.NewReader(body))
		require.NoError(t, err)
		out, err := io.ReadAll(gr)
		require.NoError(t, err)
		require.NoError(t, gr.Close())
		return out
	case "zstd":
		dec, err := zstd.NewReader(nil)
		require.NoError(t, err)
		defer dec.Close()
		out, err := dec.DecodeAll(body, nil)
		require.NoError(t, err)
		return out
	default:
		t.Fatalf("unexpected encoding %q", enc)
		return nil
	}
}

func TestRemoteWriteEncodeBuffer(t *testing.T) {
	payload := bytes.Repeat([]byte("metric_name{job=\"prometheus\",instance=\"localhost:9090\"} 42\n"), 20)

	buf := newRemoteWriteEncodeBuffer()
	t.Cleanup(buf.Close)

	for _, compr := range allowedRW2Compressions {
		t.Run("non-empty/"+string(compr), func(t *testing.T) {
			encoded1, err := buf.encode(compr, payload)
			require.NoError(t, err)
			require.NotEmpty(t, encoded1)
			require.Equal(t, payload, decodePayloadForTest(t, string(compr), encoded1))

			// Verify buffer reuse across consecutive calls.
			encoded2, err := buf.encode(compr, payload[:100])
			require.NoError(t, err)
			require.Equal(t, payload[:100], decodePayloadForTest(t, string(compr), encoded2))
		})

		t.Run("empty/"+string(compr), func(t *testing.T) {
			encoded, err := encodeRemoteWritePayload(compr, nil, nil)
			require.NoError(t, err)
			require.NotEmpty(t, encoded, "empty payload must still produce a valid compressed frame")
			require.Empty(t, decodePayloadForTest(t, string(compr), encoded))
		})
	}

	t.Run("unsupported compression returns error", func(t *testing.T) {
		_, err := buf.encode("deflate", payload)
		require.ErrorContains(t, err, "unsupported remote write compression")
	})
}

func TestParseAcceptEncodings(t *testing.T) {
	for _, tc := range []struct {
		name         string
		values       []string
		wantPresent  bool
		wantAccepted rw2EncodingSet
	}{
		{
			name:        "empty",
			values:      nil,
			wantPresent: false,
		},
		{
			name:        "whitespace and commas only",
			values:      []string{" , \t , "},
			wantPresent: false,
		},
		{
			name:         "snappy only",
			values:       []string{"snappy"},
			wantPresent:  true,
			wantAccepted: rw2EncodingSnappy,
		},
		{
			name:         "all three mixed case with whitespace",
			values:       []string{" SNAPPY , Gzip , zstd "},
			wantPresent:  true,
			wantAccepted: rw2EncodingAll,
		},
		{
			name:         "q=0 excludes encoding",
			values:       []string{"snappy;q=0, gzip;q=0.5, zstd;q=1.0"},
			wantPresent:  true,
			wantAccepted: rw2EncodingGzip | rw2EncodingZstd,
		},
		{
			name:         "wildcard accepts all except q=0",
			values:       []string{"*, zstd;q=0"},
			wantPresent:  true,
			wantAccepted: rw2EncodingSnappy | rw2EncodingGzip,
		},
		{
			name:         "unknown encoding only still marks present",
			values:       []string{"br"},
			wantPresent:  true,
			wantAccepted: 0,
		},
		{
			name:         "multiple header lines",
			values:       []string{"snappy", "zstd"},
			wantPresent:  true,
			wantAccepted: rw2EncodingSnappy | rw2EncodingZstd,
		},
		{
			name:         "duplicate encoding uses last valid q value",
			values:       []string{"snappy;q=1, snappy;q=0, gzip;q=0, gzip;q=0.5"},
			wantPresent:  true,
			wantAccepted: rw2EncodingGzip,
		},
		{
			name:         "invalid NaN q value is ignored",
			values:       []string{"snappy;q=NaN, gzip"},
			wantPresent:  true,
			wantAccepted: rw2EncodingGzip,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, present := parseAcceptEncodings(tc.values)
			require.Equal(t, tc.wantPresent, present)
			require.Equal(t, tc.wantAccepted, got)
		})
	}

	t.Run("zero allocations", func(t *testing.T) {
		values := []string{" SNAPPY , Gzip;q=0.5 , zstd;q=1.0 "}
		allocs := testing.AllocsPerRun(100, func() {
			got, present := parseAcceptEncodings(values)
			if !present || got != rw2EncodingAll {
				t.Fatalf("unexpected parse result: got=%v present=%v", got, present)
			}
		})
		require.Zero(t, allocs)
	})
}

func TestClient_StoreCompressionAnd415(t *testing.T) {
	t.Run("sets configured Content-Encoding header", func(t *testing.T) {
		for _, compr := range allowedRW2Compressions {
			t.Run(string(compr), func(t *testing.T) {
				var gotEncoding string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotEncoding = r.Header.Get("Content-Encoding")
					w.Header().Set("Accept-Encoding", "snappy, gzip, zstd")
					w.WriteHeader(http.StatusNoContent)
				}))
				t.Cleanup(server.Close)

				u, err := url.Parse(server.URL)
				require.NoError(t, err)
				c, err := NewWriteClient("test", &ClientConfig{
					URL:              &config_util.URL{URL: u},
					Timeout:          model.Duration(time.Second),
					WriteProtoMsg:    remoteapi.WriteV2MessageType,
					WriteCompression: compr,
				})
				require.NoError(t, err)

				_, err = c.Store(t.Context(), []byte("payload"), 0)
				require.NoError(t, err)
				require.Equal(t, string(compr), gotEncoding)
			})
		}
	})

	t.Run("rejects gzip and zstd with v1 protobuf message", func(t *testing.T) {
		u, err := url.Parse("http://localhost:9090/api/v1/write")
		require.NoError(t, err)
		for _, compr := range []remoteapi.Compression{config.RemoteWriteGzipCompression, config.RemoteWriteZstdCompression} {
			_, err := NewWriteClient("test", &ClientConfig{
				URL:              &config_util.URL{URL: u},
				Timeout:          model.Duration(time.Second),
				WriteProtoMsg:    remoteapi.WriteV1MessageType,
				WriteCompression: compr,
			})
			require.ErrorContains(t, err, "is only supported with protobuf_message")
		}
	})

	t.Run("2xx only parses Accept-Encoding when parseAdvertised is true", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Accept-Encoding", "snappy, gzip, zstd")
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(server.Close)

		u, err := url.Parse(server.URL)
		require.NoError(t, err)
		wc, err := NewWriteClient("test", &ClientConfig{
			URL:              &config_util.URL{URL: u},
			Timeout:          model.Duration(time.Second),
			WriteProtoMsg:    remoteapi.WriteV2MessageType,
			WriteCompression: config.RemoteWriteZstdCompression,
		})
		require.NoError(t, err)
		c := wc.(*Client)

		_, advertised, err := c.storeWithEncoding(t.Context(), []byte("payload"), config.RemoteWriteZstdCompression, 0, false)
		require.NoError(t, err)
		require.Equal(t, rw2EncodingSet(0), advertised)

		_, advertised, err = c.storeWithEncoding(t.Context(), []byte("payload"), config.RemoteWriteSnappyCompression, 0, true)
		require.NoError(t, err)
		require.Equal(t, rw2EncodingAll, advertised)
	})

	t.Run("415 classification per RW2 rc.7", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			sendCompr        remoteapi.Compression
			respAccept       string
			respAcceptEnc    string
			wantUnsupported  bool
			wantHasAcceptEnc bool
			wantAccepted     rw2EncodingSet
		}{
			{
				name:             "zstd with Accept-Encoding snappy triggers fallback",
				sendCompr:        config.RemoteWriteZstdCompression,
				respAcceptEnc:    "snappy",
				wantUnsupported:  true,
				wantHasAcceptEnc: true,
				wantAccepted:     rw2EncodingSnappy,
			},
			{
				name:             "gzip with bare 415 triggers fallback",
				sendCompr:        config.RemoteWriteGzipCompression,
				wantUnsupported:  true,
				wantHasAcceptEnc: false,
			},
			{
				name:             "zstd with both Accept and Accept-Encoding triggers fallback",
				sendCompr:        config.RemoteWriteZstdCompression,
				respAccept:       "application/x-protobuf;proto=io.prometheus.write.v2.Request",
				respAcceptEnc:    "snappy, gzip",
				wantUnsupported:  true,
				wantHasAcceptEnc: true,
				wantAccepted:     rw2EncodingSnappy | rw2EncodingGzip,
			},
			{
				name:            "zstd with Accept and no Accept-Encoding does not trigger fallback",
				sendCompr:       config.RemoteWriteZstdCompression,
				respAccept:      "application/x-protobuf;proto=io.prometheus.write.v2.Request",
				wantUnsupported: false,
			},
			{
				name:            "snappy 415 never triggers encoding fallback",
				sendCompr:       config.RemoteWriteSnappyCompression,
				respAcceptEnc:   "gzip",
				wantUnsupported: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.respAccept != "" {
						w.Header().Set("Accept", tc.respAccept)
					}
					if tc.respAcceptEnc != "" {
						w.Header().Set("Accept-Encoding", tc.respAcceptEnc)
					}
					http.Error(w, "unsupported", http.StatusUnsupportedMediaType)
				}))
				t.Cleanup(server.Close)

				u, err := url.Parse(server.URL)
				require.NoError(t, err)
				c, err := NewWriteClient("test", &ClientConfig{
					URL:              &config_util.URL{URL: u},
					Timeout:          model.Duration(time.Second),
					WriteProtoMsg:    remoteapi.WriteV2MessageType,
					WriteCompression: tc.sendCompr,
				})
				require.NoError(t, err)

				_, err = c.Store(t.Context(), []byte("payload"), 0)
				require.Error(t, err)
				var encErr unsupportedEncodingError
				if tc.wantUnsupported {
					require.ErrorAs(t, err, &encErr)
					require.Equal(t, tc.wantHasAcceptEnc, encErr.hasAcceptEncoding)
					require.Equal(t, tc.wantAccepted, encErr.acceptedEncodings)
				} else {
					require.NotErrorAs(t, err, &encErr)
				}
			})
		}
	})
}

func newV2HTTPQueueManager(t *testing.T, serverURL string, compr remoteapi.Compression) (*QueueManager, *queueManagerMetrics, func()) {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err)

	client, err := NewWriteClient("test", &ClientConfig{
		URL:              &config_util.URL{URL: u},
		Timeout:          model.Duration(5 * time.Second),
		WriteProtoMsg:    remoteapi.WriteV2MessageType,
		WriteCompression: compr,
	})
	require.NoError(t, err)

	cfg := config.DefaultQueueConfig
	cfg.MinShards = 1
	cfg.MaxShards = 1
	cfg.MaxSamplesPerSend = 1
	cfg.BatchSendDeadline = model.Duration(50 * time.Millisecond)

	mcfg := config.DefaultMetadataConfig
	mcfg.Send = false

	metrics := newQueueManagerMetrics(nil, "test", serverURL)
	qm := NewQueueManager(
		metrics, nil, nil, promslog.NewNopLogger(), t.TempDir(), newEWMARate(ewmaWeight, shardUpdateDuration),
		cfg, mcfg, labels.EmptyLabels(), nil, client, defaultFlushDeadline, newPool(), newHighestTimestampMetric(),
		nil, false, false, false, remoteapi.WriteV2MessageType, remoteapi.WriteModeNone, compr,
		record.NewBuffersPool(), false, false, -1, false,
	)
	qm.numShards = 1
	qm.shards.start(1)
	stop := sync.OnceFunc(qm.shards.stop)
	t.Cleanup(stop)
	return qm, metrics, stop
}

func TestQueueManager_RW2CompressionAnd415Fallback(t *testing.T) {
	sendOneSample := func(t *testing.T, qm *QueueManager, ts int64, val float64) {
		t.Helper()
		qm.StoreSeries([]record.RefSeries{{
			Ref:    1,
			Labels: labels.FromStrings("__name__", "up", "job", "test"),
		}}, 0)
		require.True(t, qm.Append([]record.RefSample{{Ref: 1, T: ts, V: val}}))
	}

	writeV2OK := func(w http.ResponseWriter, req *writev2.Request) {
		samples := 0
		for _, ts := range req.Timeseries {
			samples += len(ts.Samples)
		}
		w.Header().Set("X-Prometheus-Remote-Write-Samples-Written", strconv.Itoa(samples))
		w.Header().Set("X-Prometheus-Remote-Write-Histograms-Written", "0")
		w.Header().Set("X-Prometheus-Remote-Write-Exemplars-Written", "0")
		w.WriteHeader(http.StatusNoContent)
	}

	for _, compr := range []remoteapi.Compression{config.RemoteWriteGzipCompression, config.RemoteWriteZstdCompression} {
		t.Run("sends valid "+string(compr)+" payload", func(t *testing.T) {
			var (
				mu           sync.Mutex
				gotEncodings []string
				gotSamples   []float64
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				enc := r.Header.Get("Content-Encoding")
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				raw := decodePayloadForTest(t, enc, body)
				var req writev2.Request
				require.NoError(t, proto.Unmarshal(raw, &req))

				mu.Lock()
				gotEncodings = append(gotEncodings, enc)
				for _, ts := range req.Timeseries {
					for _, s := range ts.Samples {
						gotSamples = append(gotSamples, s.Value)
					}
				}
				mu.Unlock()
				writeV2OK(w, &req)
			}))
			t.Cleanup(server.Close)

			qm, _, stop := newV2HTTPQueueManager(t, server.URL, compr)
			sendOneSample(t, qm, 1000, 42.5)
			stop()

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []string{string(compr)}, gotEncodings)
			require.Equal(t, []float64{42.5}, gotSamples)
		})
	}

	t.Run("415 with Accept-Encoding snappy falls back immediately and caches snappy", func(t *testing.T) {
		var (
			mu           sync.Mutex
			gotEncodings []string
			gotValues    []float64
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enc := r.Header.Get("Content-Encoding")
			mu.Lock()
			gotEncodings = append(gotEncodings, enc)
			mu.Unlock()

			if enc != "snappy" {
				w.Header().Set("Accept-Encoding", "snappy")
				http.Error(w, "only snappy supported", http.StatusUnsupportedMediaType)
				return
			}
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			raw := decodePayloadForTest(t, enc, body)
			var req writev2.Request
			require.NoError(t, proto.Unmarshal(raw, &req))
			mu.Lock()
			for _, ts := range req.Timeseries {
				for _, s := range ts.Samples {
					gotValues = append(gotValues, s.Value)
				}
			}
			mu.Unlock()
			writeV2OK(w, &req)
		}))
		t.Cleanup(server.Close)

		qm, _, stop := newV2HTTPQueueManager(t, server.URL, config.RemoteWriteZstdCompression)
		sendOneSample(t, qm, 1000, 1)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(gotValues) == 1
		}, 5*time.Second, 10*time.Millisecond)

		// Second batch should go straight to snappy without another 415.
		sendOneSample(t, qm, 2000, 2)
		stop()

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"zstd", "snappy", "snappy"}, gotEncodings)
		require.Equal(t, []float64{1, 2}, gotValues)
	})

	t.Run("bare 415 without Accept or Accept-Encoding retries with snappy", func(t *testing.T) {
		var (
			mu           sync.Mutex
			gotEncodings []string
			gotValues    []float64
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enc := r.Header.Get("Content-Encoding")
			mu.Lock()
			gotEncodings = append(gotEncodings, enc)
			mu.Unlock()

			if enc != "snappy" {
				http.Error(w, "unsupported", http.StatusUnsupportedMediaType)
				return
			}
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			raw := decodePayloadForTest(t, enc, body)
			var req writev2.Request
			require.NoError(t, proto.Unmarshal(raw, &req))
			mu.Lock()
			for _, ts := range req.Timeseries {
				for _, s := range ts.Samples {
					gotValues = append(gotValues, s.Value)
				}
			}
			mu.Unlock()
			writeV2OK(w, &req)
		}))
		t.Cleanup(server.Close)

		qm, _, stop := newV2HTTPQueueManager(t, server.URL, config.RemoteWriteGzipCompression)
		sendOneSample(t, qm, 1000, 7)
		stop()

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"gzip", "snappy"}, gotEncodings)
		require.Equal(t, []float64{7}, gotValues)
	})

	t.Run("415 with Accept and no Accept-Encoding does not retry", func(t *testing.T) {
		var (
			mu           sync.Mutex
			gotEncodings []string
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotEncodings = append(gotEncodings, r.Header.Get("Content-Encoding"))
			mu.Unlock()
			w.Header().Set("Accept", "application/x-protobuf")
			http.Error(w, "unsupported content type", http.StatusUnsupportedMediaType)
		}))
		t.Cleanup(server.Close)

		qm, _, stop := newV2HTTPQueueManager(t, server.URL, config.RemoteWriteZstdCompression)
		sendOneSample(t, qm, 1000, 1)
		stop()

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"zstd"}, gotEncodings)
		require.Equal(t, config.RemoteWriteZstdCompression, qm.activeCompression())
	})

	t.Run("415 with Accept-Encoding gzip only retries with gzip", func(t *testing.T) {
		var (
			mu           sync.Mutex
			gotEncodings []string
			gotValues    []float64
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enc := r.Header.Get("Content-Encoding")
			mu.Lock()
			gotEncodings = append(gotEncodings, enc)
			mu.Unlock()

			if enc != "gzip" {
				w.Header().Set("Accept-Encoding", "gzip")
				http.Error(w, "only gzip", http.StatusUnsupportedMediaType)
				return
			}
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			raw := decodePayloadForTest(t, enc, body)
			var req writev2.Request
			require.NoError(t, proto.Unmarshal(raw, &req))
			mu.Lock()
			for _, ts := range req.Timeseries {
				for _, s := range ts.Samples {
					gotValues = append(gotValues, s.Value)
				}
			}
			mu.Unlock()
			writeV2OK(w, &req)
		}))
		t.Cleanup(server.Close)

		qm, _, stop := newV2HTTPQueueManager(t, server.URL, config.RemoteWriteZstdCompression)
		sendOneSample(t, qm, 1000, 9)
		stop()

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"zstd", "gzip"}, gotEncodings)
		require.Equal(t, []float64{9}, gotValues)
	})

	t.Run("415 on every encoding terminates without looping", func(t *testing.T) {
		var (
			mu           sync.Mutex
			gotEncodings []string
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotEncodings = append(gotEncodings, r.Header.Get("Content-Encoding"))
			mu.Unlock()
			w.Header().Set("Accept-Encoding", "snappy")
			http.Error(w, "always 415", http.StatusUnsupportedMediaType)
		}))
		t.Cleanup(server.Close)

		qm, _, stop := newV2HTTPQueueManager(t, server.URL, config.RemoteWriteZstdCompression)
		sendOneSample(t, qm, 1000, 1)
		stop()

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"zstd", "snappy"}, gotEncodings)
	})

	t.Run("restores configured compression when 2xx advertises it in Accept-Encoding", func(t *testing.T) {
		var (
			mu           sync.Mutex
			gotEncodings []string
			gotValues    []float64
			upgrade      bool
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enc := r.Header.Get("Content-Encoding")
			mu.Lock()
			gotEncodings = append(gotEncodings, enc)
			upgraded := upgrade
			mu.Unlock()

			if !upgraded && enc != "snappy" {
				w.Header().Set("Accept-Encoding", "snappy")
				http.Error(w, "only snappy", http.StatusUnsupportedMediaType)
				return
			}
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			raw := decodePayloadForTest(t, enc, body)
			var req writev2.Request
			require.NoError(t, proto.Unmarshal(raw, &req))
			if upgraded {
				w.Header().Set("Accept-Encoding", "snappy, gzip, zstd")
			}
			writeV2OK(w, &req)
			mu.Lock()
			for _, ts := range req.Timeseries {
				for _, s := range ts.Samples {
					gotValues = append(gotValues, s.Value)
				}
			}
			mu.Unlock()
		}))
		t.Cleanup(server.Close)

		qm, _, stop := newV2HTTPQueueManager(t, server.URL, config.RemoteWriteZstdCompression)

		// Batch 1: zstd rejected -> falls back to snappy.
		sendOneSample(t, qm, 1000, 1)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(gotValues) == 1
		}, 5*time.Second, 10*time.Millisecond)

		// Simulate receiver upgrade advertising zstd on 2xx responses.
		mu.Lock()
		upgrade = true
		mu.Unlock()

		// Batch 2: sent with snappy, 2xx advertises zstd -> restores zstd.
		sendOneSample(t, qm, 2000, 2)
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(gotValues) == 2
		}, 5*time.Second, 10*time.Millisecond)

		// Batch 3: sent with zstd again.
		sendOneSample(t, qm, 3000, 3)
		stop()

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"zstd", "snappy", "snappy", "zstd"}, gotEncodings)
		require.Equal(t, []float64{1, 2, 3}, gotValues)
	})

	t.Run("415 fallback followed by recoverable error keeps Retry-Attempt monotonic", func(t *testing.T) {
		var (
			mu               sync.Mutex
			gotEncodings     []string
			gotRetryAttempts []string
			gotValues        []float64
			failedSnappy     bool
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enc := r.Header.Get("Content-Encoding")
			mu.Lock()
			gotEncodings = append(gotEncodings, enc)
			gotRetryAttempts = append(gotRetryAttempts, r.Header.Get("Retry-Attempt"))
			shouldFailSnappy := enc == "snappy" && !failedSnappy
			if shouldFailSnappy {
				failedSnappy = true
			}
			mu.Unlock()

			if enc != "snappy" {
				w.Header().Set("Accept-Encoding", "snappy")
				http.Error(w, "only snappy", http.StatusUnsupportedMediaType)
				return
			}
			if shouldFailSnappy {
				http.Error(w, "transient error", http.StatusServiceUnavailable)
				return
			}
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			raw := decodePayloadForTest(t, enc, body)
			var req writev2.Request
			require.NoError(t, proto.Unmarshal(raw, &req))
			mu.Lock()
			for _, ts := range req.Timeseries {
				for _, s := range ts.Samples {
					gotValues = append(gotValues, s.Value)
				}
			}
			mu.Unlock()
			writeV2OK(w, &req)
		}))
		t.Cleanup(server.Close)

		qm, _, stop := newV2HTTPQueueManager(t, server.URL, config.RemoteWriteZstdCompression)
		sendOneSample(t, qm, 1000, 11)
		stop()

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []string{"zstd", "snappy", "snappy"}, gotEncodings)
		require.Equal(t, []string{"", "1", "2"}, gotRetryAttempts)
		require.Equal(t, []float64{11}, gotValues)
	})
}

func TestWriteStorage_ApplyConfigCompressionReload(t *testing.T) {
	s := NewWriteStorage(promslog.NewNopLogger(), nil, t.TempDir(), time.Second, nil, false, false, false, false)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	var gotCompressions []remoteapi.Compression
	s.newWriteClient = func(_ string, cfg *ClientConfig) (WriteClient, error) {
		gotCompressions = append(gotCompressions, cfg.WriteCompression)
		return NewNopWriteClient(), nil
	}

	rw1 := testRemoteWriteConfig()
	rw1.ProtobufMessage = remoteapi.WriteV2MessageType
	rw1.Compression = config.RemoteWriteZstdCompression
	require.NoError(t, s.ApplyConfig(&config.Config{RemoteWriteConfigs: []*config.RemoteWriteConfig{rw1}}))
	require.Len(t, s.queues, 1)
	var firstQueue *QueueManager
	for _, q := range s.queues {
		firstQueue = q
	}
	require.Equal(t, config.RemoteWriteZstdCompression, firstQueue.activeCompression())

	// Changing compression must change the config hash and recreate the queue.
	rw2 := testRemoteWriteConfig()
	rw2.ProtobufMessage = remoteapi.WriteV2MessageType
	rw2.Compression = config.RemoteWriteGzipCompression
	require.NoError(t, s.ApplyConfig(&config.Config{RemoteWriteConfigs: []*config.RemoteWriteConfig{rw2}}))
	require.Len(t, s.queues, 1)
	var secondQueue *QueueManager
	for _, q := range s.queues {
		secondQueue = q
	}
	require.NotSame(t, firstQueue, secondQueue)
	require.Equal(t, config.RemoteWriteGzipCompression, secondQueue.activeCompression())
	require.Equal(t, []remoteapi.Compression{config.RemoteWriteZstdCompression, config.RemoteWriteGzipCompression}, gotCompressions)
}

// Recommended CLI invocation:
/*
	export bench=rw2Encode && go test ./storage/remote/... \
		-run '^$' -bench '^BenchmarkRemoteWriteEncode' \
		-benchtime 1s -count 6 -cpu 2 -timeout 999m -benchmem \
		| tee ${bench}.txt
*/
func BenchmarkRemoteWriteEncode(b *testing.B) {
	noopLogger := promslog.NewNopLogger()
	perInstance := len(createDummyTimeSeries(1))
	for _, seriesCount := range []int{2000, 10000} {
		batch := createDummyTimeSeries((seriesCount + perInstance - 1) / perInstance)[:seriesCount]
		symbolTable := writev2.NewSymbolTable()
		seriesBuf := make([]writev2.TimeSeries, len(batch))
		for i := range seriesBuf {
			seriesBuf[i].Samples = []writev2.Sample{{}}
		}
		seriesIdx := make(map[uint64]exemplarTarget, len(batch))
		nSeries, _, _, _, _, _ := populateV2TimeSeries(&symbolTable, batch, seriesBuf, seriesIdx, false, false, false, remoteapi.WriteModeNone)
		var raw []byte
		if _, _, _, _, err := buildV2WriteRequest(noopLogger, seriesBuf[:nSeries], symbolTable.Symbols(), &raw, nil, nil, config.RemoteWriteSnappyCompression); err != nil {
			b.Fatal(err)
		}

		for _, compr := range allowedRW2Compressions {
			name := "series=" + strconv.Itoa(seriesCount) + "/compr=" + string(compr)
			b.Run(name, func(b *testing.B) {
				enc := newRemoteWriteEncodeBuffer()
				defer enc.Close()

				// Warm lazily allocated encoder state and output buffers.
				out, err := enc.encode(compr, raw)
				if err != nil {
					b.Fatal(err)
				}
				compressedLen := len(out)

				b.SetBytes(int64(len(raw)))
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					if _, err := enc.encode(compr, raw); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()

				b.ReportMetric(float64(len(raw)), "raw-B/op")
				b.ReportMetric(float64(compressedLen), "compressed-B/op")
				b.ReportMetric(float64(compressedLen)/float64(len(raw)), "ratio")

				const sampleEncoders = 20
				bufs := make([]*remoteWriteEncodeBuffer, sampleEncoders)
				runtime.GC()
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for i := range bufs {
					bufs[i] = newRemoteWriteEncodeBuffer()
					if _, err := bufs[i].encode(compr, raw); err != nil {
						b.Fatal(err)
					}
				}
				runtime.GC()
				runtime.GC()
				runtime.ReadMemStats(&after)
				if after.HeapAlloc > before.HeapAlloc {
					b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc)/sampleEncoders, "retained-B/shard")
				}
				for _, buf := range bufs {
					buf.Close()
				}
			})
		}
	}
}
