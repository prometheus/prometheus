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

package http

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alecthomas/units"
	"github.com/klauspost/compress/zstd"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/discovery"
	"github.com/prometheus/prometheus/discovery/targetgroup"
)

func TestHTTPValidRefresh(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.FileServer(http.Dir("./fixtures")))
	t.Cleanup(ts.Close)

	cfg := SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL + "/http_sd.good.json",
		RefreshInterval:  model.Duration(30 * time.Second),
	}

	reg := prometheus.NewRegistry()
	refreshMetrics := discovery.NewRefreshMetrics(reg)
	defer refreshMetrics.Unregister()
	metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()

	d, err := NewDiscovery(&cfg, discovery.DiscovererOptions{
		Logger:            promslog.NewNopLogger(),
		HTTPClientOptions: nil,
		Metrics:           metrics,
		SetName:           "http",
	})
	require.NoError(t, err)

	ctx := context.Background()
	tgs, err := d.Refresh(ctx)
	require.NoError(t, err)

	expectedTargets := []*targetgroup.Group{
		{
			Targets: []model.LabelSet{
				{
					model.AddressLabel: model.LabelValue("127.0.0.1:9090"),
				},
			},
			Labels: model.LabelSet{
				model.LabelName("__meta_datacenter"): model.LabelValue("bru1"),
				model.LabelName("__meta_url"):        model.LabelValue(ts.URL + "/http_sd.good.json"),
			},
			Source: urlSource(ts.URL+"/http_sd.good.json", 0),
		},
	}
	require.Equal(t, expectedTargets, tgs)
	require.Equal(t, 0.0, getFailureCount(d.metrics.failuresCount))
}

func TestHTTPInvalidCode(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))

	t.Cleanup(ts.Close)

	cfg := SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(30 * time.Second),
	}

	reg := prometheus.NewRegistry()
	refreshMetrics := discovery.NewRefreshMetrics(reg)
	defer refreshMetrics.Unregister()
	metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()

	d, err := NewDiscovery(&cfg, discovery.DiscovererOptions{
		Logger:            promslog.NewNopLogger(),
		HTTPClientOptions: nil,
		Metrics:           metrics,
		SetName:           "http",
	})
	require.NoError(t, err)

	ctx := context.Background()
	_, err = d.Refresh(ctx)
	require.EqualError(t, err, "server returned HTTP status 400 Bad Request")
	require.Equal(t, 1.0, getFailureCount(d.metrics.failuresCount))
}

func TestHTTPInvalidFormat(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "{}")
	}))

	t.Cleanup(ts.Close)

	cfg := SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(30 * time.Second),
	}

	reg := prometheus.NewRegistry()
	refreshMetrics := discovery.NewRefreshMetrics(reg)
	defer refreshMetrics.Unregister()
	metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()

	d, err := NewDiscovery(&cfg, discovery.DiscovererOptions{
		Logger:            promslog.NewNopLogger(),
		HTTPClientOptions: nil,
		Metrics:           metrics,
		SetName:           "http",
	})
	require.NoError(t, err)

	ctx := context.Background()
	_, err = d.Refresh(ctx)
	require.EqualError(t, err, `unsupported content type "text/plain; charset=utf-8"`)
	require.Equal(t, 1.0, getFailureCount(d.metrics.failuresCount))
}

func getFailureCount(failuresCount prometheus.Counter) float64 {
	failureChan := make(chan prometheus.Metric)

	go func() {
		failuresCount.Collect(failureChan)
		close(failureChan)
	}()

	var counter dto.Metric
	for {
		metric, ok := <-failureChan
		if ok == false {
			break
		}
		metric.Write(&counter)
	}

	return *counter.Counter.Value
}

func TestContentTypeRegex(t *testing.T) {
	t.Parallel()
	cases := []struct {
		header string
		match  bool
	}{
		{
			header: "application/json;charset=utf-8",
			match:  true,
		},
		{
			header: "application/json;charset=UTF-8",
			match:  true,
		},
		{
			header: "Application/JSON;Charset=\"utf-8\"",
			match:  true,
		},
		{
			header: "application/json; charset=\"utf-8\"",
			match:  true,
		},
		{
			header: "application/json",
			match:  true,
		},
		{
			header: "application/jsonl; charset=\"utf-8\"",
			match:  false,
		},
		{
			header: "application/json;charset=UTF-9",
			match:  false,
		},
		{
			header: "application /json;charset=UTF-8",
			match:  false,
		},
		{
			header: "application/ json;charset=UTF-8",
			match:  false,
		},
		{
			header: "application/json;",
			match:  false,
		},
		{
			header: "charset=UTF-8",
			match:  false,
		},
	}

	for _, test := range cases {
		t.Run(test.header, func(t *testing.T) {
			require.Equal(t, test.match, matchContentType.MatchString(test.header))
		})
	}
}

func TestSourceDisappeared(t *testing.T) {
	t.Parallel()
	var stubResponse string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, stubResponse)
	}))
	t.Cleanup(ts.Close)

	cases := []struct {
		responses       []string
		expectedTargets [][]*targetgroup.Group
	}{
		{
			responses: []string{
				`[]`,
				`[]`,
			},
			expectedTargets: [][]*targetgroup.Group{{}, {}},
		},
		{
			responses: []string{
				`[{"labels": {"k": "1"}, "targets": ["127.0.0.1"]}]`,
				`[{"labels": {"k": "1"}, "targets": ["127.0.0.1"]}, {"labels": {"k": "2"}, "targets": ["127.0.0.1"]}]`,
			},
			expectedTargets: [][]*targetgroup.Group{
				{
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("1"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 0),
					},
				},
				{
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("1"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 0),
					},
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("2"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 1),
					},
				},
			},
		},
		{
			responses: []string{
				`[{"labels": {"k": "1"}, "targets": ["127.0.0.1"]}, {"labels": {"k": "2"}, "targets": ["127.0.0.1"]}]`,
				`[{"labels": {"k": "1"}, "targets": ["127.0.0.1"]}]`,
			},
			expectedTargets: [][]*targetgroup.Group{
				{
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("1"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 0),
					},
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("2"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 1),
					},
				},
				{
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("1"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 0),
					},
					{
						Targets: nil,
						Labels:  nil,
						Source:  urlSource(ts.URL, 1),
					},
				},
			},
		},
		{
			responses: []string{
				`[{"labels": {"k": "1"}, "targets": ["127.0.0.1"]}, {"labels": {"k": "2"}, "targets": ["127.0.0.1"]}, {"labels": {"k": "3"}, "targets": ["127.0.0.1"]}]`,
				`[{"labels": {"k": "1"}, "targets": ["127.0.0.1"]}]`,
				`[{"labels": {"k": "v"}, "targets": ["127.0.0.2"]}, {"labels": {"k": "vv"}, "targets": ["127.0.0.3"]}]`,
			},
			expectedTargets: [][]*targetgroup.Group{
				{
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("1"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 0),
					},
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("2"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 1),
					},
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("3"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 2),
					},
				},
				{
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.1"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("1"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 0),
					},
					{
						Targets: nil,
						Labels:  nil,
						Source:  urlSource(ts.URL, 1),
					},
					{
						Targets: nil,
						Labels:  nil,
						Source:  urlSource(ts.URL, 2),
					},
				},
				{
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.2"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("v"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 0),
					},
					{
						Targets: []model.LabelSet{
							{
								model.AddressLabel: model.LabelValue("127.0.0.3"),
							},
						},
						Labels: model.LabelSet{
							model.LabelName("k"):          model.LabelValue("vv"),
							model.LabelName("__meta_url"): model.LabelValue(ts.URL),
						},
						Source: urlSource(ts.URL, 1),
					},
				},
			},
		},
	}

	cfg := SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(1 * time.Second),
	}

	reg := prometheus.NewRegistry()
	refreshMetrics := discovery.NewRefreshMetrics(reg)
	defer refreshMetrics.Unregister()
	metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()

	d, err := NewDiscovery(&cfg, discovery.DiscovererOptions{
		Logger:            promslog.NewNopLogger(),
		HTTPClientOptions: nil,
		Metrics:           metrics,
		SetName:           "http",
	})
	require.NoError(t, err)
	for _, test := range cases {
		ctx := context.Background()
		for i, res := range test.responses {
			stubResponse = res
			tgs, err := d.Refresh(ctx)
			require.NoError(t, err)
			require.Equal(t, test.expectedTargets[i], tgs)
		}
	}
}

func newTestDiscovery(t *testing.T, cfg SDConfig) *Discovery {
	t.Helper()
	reg := prometheus.NewRegistry()
	refreshMetrics := discovery.NewRefreshMetrics(reg)
	t.Cleanup(refreshMetrics.Unregister)
	metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
	require.NoError(t, metrics.Register())
	t.Cleanup(metrics.Unregister)

	d, err := NewDiscovery(&cfg, discovery.DiscovererOptions{
		Logger:  promslog.NewNopLogger(),
		Metrics: metrics,
		SetName: "http",
	})
	require.NoError(t, err)
	return d
}

func TestHTTPConditionalGetNotModified(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	var sawIfNoneMatch, sawIfModifiedSince atomic.Bool
	lastMod := "Thu, 03 Dec 2026 12:00:00 GMT"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Header.Get("If-None-Match") == `"v1"` {
			sawIfNoneMatch.Store(true)
		}
		if r.Header.Get("If-Modified-Since") == lastMod {
			sawIfModifiedSince.Store(true)
		}

		switch n {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", lastMod)
			fmt.Fprintln(w, `[{"targets": ["127.0.0.1:9100"]}]`)
		case 2:
			w.Header().Set("ETag", `"v1"`)
			w.WriteHeader(http.StatusNotModified)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v2"`)
			fmt.Fprintln(w, `[{"targets": ["127.0.0.2:9100"]}]`)
		}
	}))
	t.Cleanup(ts.Close)

	d := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(30 * time.Second),
	})

	ctx := context.Background()

	// Initial 200 populates targets and stores ETag/Last-Modified.
	tgs, err := d.Refresh(ctx)
	require.NoError(t, err)
	require.Len(t, tgs, 1)
	require.Equal(t, model.LabelValue("127.0.0.1:9100"), tgs[0].Targets[0][model.AddressLabel])

	// Second request gets 304 Not Modified: returns nil without error.
	tgs, err = d.Refresh(ctx)
	require.NoError(t, err)
	require.Nil(t, tgs)
	require.True(t, sawIfNoneMatch.Load())
	require.True(t, sawIfModifiedSince.Load())
	require.Equal(t, 0.0, getFailureCount(d.metrics.failuresCount))
	require.Equal(t, 1.0, getFailureCount(d.metrics.requestsCount.WithLabelValues("304")))

	// Third request gets updated targets with new ETag.
	tgs, err = d.Refresh(ctx)
	require.NoError(t, err)
	require.Len(t, tgs, 1)
	require.Equal(t, model.LabelValue("127.0.0.2:9100"), tgs[0].Targets[0][model.AddressLabel])
}

func TestHTTPUnsolicitedNotModifiedFails(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(ts.Close)

	d := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(30 * time.Second),
	})

	_, err := d.Refresh(context.Background())
	require.EqualError(t, err, "server returned HTTP status 304 Not Modified")
	require.Equal(t, 1.0, getFailureCount(d.metrics.failuresCount))
}

func TestHTTPRunSkipsChannelSendOn304(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		switch {
		case n == 1:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v1"`)
			fmt.Fprintln(w, `[{"targets": ["10.0.0.1:9100"]}]`)
		case n <= 3 && r.Header.Get("If-None-Match") == `"v1"`:
			w.WriteHeader(http.StatusNotModified)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"v2"`)
			fmt.Fprintln(w, `[{"targets": ["10.0.0.2:9100"]}]`)
		}
	}))
	t.Cleanup(ts.Close)

	d := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(20 * time.Millisecond),
		RequestTimeout:   model.Duration(5 * time.Second),
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := make(chan []*targetgroup.Group, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx, ch)
	}()

	// First update arrives immediately.
	select {
	case first := <-ch:
		require.Len(t, first, 1)
		require.Equal(t, model.LabelValue("10.0.0.1:9100"), first[0].Targets[0][model.AddressLabel])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial targets")
	}

	// Next update must be the v2 payload (the two 304s must not emit on ch).
	select {
	case second := <-ch:
		require.Len(t, second, 1)
		require.Equal(t, model.LabelValue("10.0.0.2:9100"), second[0].Targets[0][model.AddressLabel])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for updated targets")
	}

	cancel()
	<-done
	require.GreaterOrEqual(t, getFailureCount(d.metrics.requestsCount.WithLabelValues("304")), 2.0)
}

func TestHTTPCompression(t *testing.T) {
	t.Parallel()
	payload := []byte(`[{"targets": ["127.0.0.1:9090"], "labels": {"env": "prod"}}]`)

	var gzipBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzipBuf)
	_, err := gzw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, gzw.Close())

	var zstdBuf bytes.Buffer
	zw, err := zstd.NewWriter(&zstdBuf)
	require.NoError(t, err)
	_, err = zw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	cases := []struct {
		name            string
		contentEncoding string
		body            []byte
		wantErr         string
	}{
		{
			name:            "gzip",
			contentEncoding: "gzip",
			body:            gzipBuf.Bytes(),
		},
		{
			name:            "zstd",
			contentEncoding: "zstd",
			body:            zstdBuf.Bytes(),
		},
		{
			name:            "unsupported",
			contentEncoding: "br",
			body:            payload,
			wantErr:         `unsupported content encoding "br"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var acceptEncoding string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				acceptEncoding = r.Header.Get("Accept-Encoding")
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", tc.contentEncoding)
				_, _ = w.Write(tc.body)
			}))
			t.Cleanup(ts.Close)

			d := newTestDiscovery(t, SDConfig{
				HTTPClientConfig: config.DefaultHTTPClientConfig,
				URL:              ts.URL,
				RefreshInterval:  model.Duration(30 * time.Second),
			})

			tgs, err := d.Refresh(context.Background())
			require.Equal(t, "zstd, gzip", acceptEncoding)
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, tgs, 1)
			require.Equal(t, model.LabelValue("127.0.0.1:9090"), tgs[0].Targets[0][model.AddressLabel])
			require.Equal(t, float64(len(payload)), getFailureCount(d.metrics.responseBytesTotal))
		})
	}
}

func TestHTTPBodySizeLimit(t *testing.T) {
	t.Parallel()
	payload := []byte(`[{"targets": ["127.0.0.1:9090"]}]`)

	var zstdBuf bytes.Buffer
	zw, err := zstd.NewWriter(&zstdBuf)
	require.NoError(t, err)
	_, err = zw.Write(payload)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	cases := []struct {
		name            string
		contentEncoding string
		body            []byte
		limit           units.Base2Bytes
		wantErr         bool
	}{
		{
			name:  "exact limit passes",
			body:  payload,
			limit: units.Base2Bytes(len(payload)),
		},
		{
			name:    "one byte over limit fails",
			body:    payload,
			limit:   units.Base2Bytes(len(payload) - 1),
			wantErr: true,
		},
		{
			name:            "compressed response checked after decompression",
			contentEncoding: "zstd",
			body:            zstdBuf.Bytes(),
			limit:           units.Base2Bytes(len(payload) - 1),
			wantErr:         true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.contentEncoding != "" {
					w.Header().Set("Content-Encoding", tc.contentEncoding)
				}
				_, _ = w.Write(tc.body)
			}))
			t.Cleanup(ts.Close)

			d := newTestDiscovery(t, SDConfig{
				HTTPClientConfig: config.DefaultHTTPClientConfig,
				URL:              ts.URL,
				RefreshInterval:  model.Duration(30 * time.Second),
				BodySizeLimit:    tc.limit,
			})

			tgs, err := d.Refresh(context.Background())
			if tc.wantErr {
				require.ErrorIs(t, err, errBodySizeLimit)
				return
			}
			require.NoError(t, err)
			require.Len(t, tgs, 1)
		})
	}
}

func TestHTTPRequestTimeoutIndependentOfRefreshInterval(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		close(release)
		ts.Close()
	})

	d := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(10 * time.Second),
		RequestTimeout:   model.Duration(50 * time.Millisecond),
	})

	start := time.Now()
	_, err := d.Refresh(context.Background())
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
}

func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		header string
		want   time.Duration
	}{
		{header: "", want: 0},
		{header: "120", want: 120 * time.Second},
		{header: "0", want: 0},
		{header: "-5", want: 0},
		{header: "Fri, 04 Dec 2026 10:02:00 GMT", want: 2 * time.Minute},
		{header: "Fri, 04 Dec 2026 09:59:00 GMT", want: 0},
		{header: "not-a-date", want: 0},
	}

	for _, tc := range cases {
		t.Run(tc.header, func(t *testing.T) {
			require.Equal(t, tc.want, parseRetryAfter(tc.header, now))
		})
	}
}

func TestSDConfigUnmarshalValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "valid with new tier1 options",
			yaml: "url: http://example.com/targets.json\nrequest_timeout: 5s\nbody_size_limit: 16MB\n",
		},
		{
			name:    "negative request_timeout",
			yaml:    "url: http://example.com/targets.json\nrequest_timeout: -1s\n",
			wantErr: "not a valid duration string",
		},
		{
			name:    "negative body_size_limit",
			yaml:    "url: http://example.com/targets.json\nbody_size_limit: -10B\n",
			wantErr: "body_size_limit must not be negative",
		},
		{
			name:    "unix scheme rejected",
			yaml:    "url: unix:///var/run/sd.sock\n",
			wantErr: "URL scheme must be 'http' or 'https'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg SDConfig
			err := yaml.Unmarshal([]byte(tc.yaml), &cfg)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, model.Duration(5*time.Second), cfg.RequestTimeout)
			require.Equal(t, units.Base2Bytes(16*1024*1024), cfg.BodySizeLimit)
		})
	}
}

func TestHTTPRunRetryAfterHonored(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	var secondAt atomic.Int64
	firstAt := time.Now()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		secondAt.Store(time.Now().UnixNano())
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `[{"targets": ["10.0.0.1:9100"]}]`)
	}))
	t.Cleanup(ts.Close)

	d := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(20 * time.Millisecond),
		RequestTimeout:   model.Duration(5 * time.Second),
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan []*targetgroup.Group, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx, ch)
	}()

	select {
	case tgs := <-ch:
		require.Len(t, tgs, 1)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for retry recovery")
	}
	cancel()
	<-done

	elapsed := time.Unix(0, secondAt.Load()).Sub(firstAt)
	require.GreaterOrEqual(t, elapsed, 900*time.Millisecond)
}
