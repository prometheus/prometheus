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
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/golang/snappy"
	config_util "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/promql/promqltest"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/teststorage"
)

func TestStreamReadV2EndToEnd(t *testing.T) {
	store := promqltest.LoadedStorage(t, `
		load 1m
			test_metric1{foo="bar1",baz="qux"} 0+100x119
			test_metric1{foo="bar2",baz="qux"} 0+100x120
			test_metric1{foo="bar3",baz="qux"} 0+100x240
	`)
	defer store.Close()

	addNativeHistogramsToTestSuite(t, store, 25)

	api := NewReadHandler(nil, nil, store, func() config.Config {
		return config.Config{
			GlobalConfig: config.GlobalConfig{
				// External labels should be merged with series labels taking precedence.
				ExternalLabels: labels.FromStrings("baz", "ext_override_ignored", "cluster", "eu-west-1", "env", "prod"),
			},
		}
	}, 1e6, 2, 1024)

	seenContentType := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r)
		select {
		case seenContentType <- w.Header().Get("Content-Type"):
		default:
		}
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	// Default AcceptedResponseTypes negotiates STREAMED_CHUNKS_V2 first.
	client, err := NewReadClient("v2-test", &ClientConfig{
		URL:              &config_util.URL{URL: serverURL},
		Timeout:          model.Duration(5 * time.Second),
		ChunkedReadLimit: config.DefaultChunkedReadLimit,
	})
	require.NoError(t, err)

	matcherFloat, err := labels.NewMatcher(labels.MatchEqual, "__name__", "test_metric1")
	require.NoError(t, err)
	matcherHist, err := labels.NewMatcher(labels.MatchEqual, "__name__", "test_histogram_metric1")
	require.NoError(t, err)

	q1, err := ToQuery(0, 14400001, []*labels.Matcher{matcherFloat}, nil)
	require.NoError(t, err)
	q2, err := ToQuery(0, 14400001, []*labels.Matcher{matcherHist}, nil)
	require.NoError(t, err)

	ss, err := client.ReadMultiple(t.Context(), []*prompb.Query{q1, q2}, false)
	require.NoError(t, err)
	require.Equal(t, chunkedReadV2ContentType, <-seenContentType)

	// Retain all returned Series before reading labels to ensure symbols are
	// copied independently of later symbol table evictions/advances.
	type gotSeries struct {
		labels      labels.Labels
		floatCount  int
		histCount   int
		firstSample float64
	}
	var all []gotSeries
	var iter chunkenc.Iterator
	for ss.Next() {
		s := ss.At()
		gs := gotSeries{labels: s.Labels()}
		iter = s.Iterator(iter)
		for vt := iter.Next(); vt != chunkenc.ValNone; vt = iter.Next() {
			switch vt {
			case chunkenc.ValFloat:
				if gs.floatCount == 0 {
					_, gs.firstSample = iter.At()
				}
				gs.floatCount++
			case chunkenc.ValHistogram, chunkenc.ValFloatHistogram:
				gs.histCount++
			}
		}
		require.NoError(t, iter.Err())
		all = append(all, gs)
	}
	require.NoError(t, ss.Err())

	// Series 3 spans >1024B across frames, so chunks split cleanly across frames.
	require.GreaterOrEqual(t, len(all), 4)
	countsByFoo := map[string]int{}
	histTotal := 0
	for _, gs := range all {
		require.Equal(t, "prod", gs.labels.Get("env"))
		require.Equal(t, "eu-west-1", gs.labels.Get("cluster"))
		if gs.labels.Get("__name__") == "test_metric1" {
			require.Equal(t, "qux", gs.labels.Get("baz"))
			countsByFoo[gs.labels.Get("foo")] += gs.floatCount
		} else {
			require.Equal(t, "test_histogram_metric1", gs.labels.Get("__name__"))
			histTotal += gs.histCount
		}
	}
	require.Equal(t, map[string]int{
		"bar1": 120,
		"bar2": 121,
		"bar3": 241,
	}, countsByFoo)
	require.Equal(t, 25, histTotal)
}

func TestStreamReadV2LRUEvictionAndRetainedLabels(t *testing.T) {
	const seriesCount = 120
	// Force aggressive LRU eviction: enough for common pinned slots plus cold turnover.
	symEnc := newStreamSymbolEncoder(16)

	chkBytes, err := buildXORChunkBytes(0, 10)
	require.NoError(t, err)

	input := make([]*prompb.ChunkedSeries, 0, seriesCount)
	expectedLabels := make([]labels.Labels, 0, seriesCount)
	for i := range seriesCount {
		l := []prompb.Label{
			{Name: "__name__", Value: "http_requests_total"},
			{Name: "env", Value: "prod"},
			{Name: "instance", Value: fmt.Sprintf("10.0.%d.%d:8080", i/256, i%256)},
			{Name: "job", Value: "api-server"},
		}
		input = append(input, &prompb.ChunkedSeries{
			Labels: l,
			Chunks: []prompb.Chunk{{
				MinTimeMs: 0,
				MaxTimeMs: 9,
				Type:      prompb.Chunk_XOR,
				Data:      chkBytes,
			}},
		})
		expectedLabels = append(expectedLabels, labels.FromStrings(
			"__name__", "http_requests_total",
			"env", "prod",
			"instance", fmt.Sprintf("10.0.%d.%d:8080", i/256, i%256),
			"job", "api-server",
		))
	}

	var buf bytes.Buffer
	cw := NewChunkedWriter(&buf, &mockedFlusher{})
	// Use small frame size to exercise multi-series batching plus multi-frame eviction.
	ws, err := StreamChunkedReadResponsesV2(cw, 0, newMockChunkSeriesSet(input), nil, 512, &sync.Pool{}, symEnc)
	require.Empty(t, ws)
	require.NoError(t, err)
	cw.Close()

	// Verify encoder state stayed bounded and used symbol_ids when evicting.
	require.LessOrEqual(t, len(symEnc.slots), 16)

	frames := 0
	evictionFrames := 0
	inspectReader := NewChunkedReader(bytes.NewReader(buf.Bytes()), config.DefaultChunkedReadLimit, nil)
	for {
		var frame prompb.ChunkedReadResponseV2
		err := inspectReader.NextProto(&frame)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		frames++
		if len(frame.SymbolIds) > 0 {
			evictionFrames++
		}
	}
	require.Greater(t, frames, 1)
	require.Less(t, frames, seriesCount)
	require.Positive(t, evictionFrames)

	// Decode entire stream and retain all series BEFORE checking labels after stream end.
	ss := NewChunkedV2SeriesSet(
		NewChunkedReader(bytes.NewReader(buf.Bytes()), config.DefaultChunkedReadLimit, nil),
		io.NopCloser(bytes.NewReader(nil)),
		0,
		100,
		func(error) {},
	)
	var decoded []storage.Series
	for ss.Next() {
		decoded = append(decoded, ss.At())
	}
	require.NoError(t, ss.Err())
	require.Len(t, decoded, seriesCount)

	for i, s := range decoded {
		require.Equal(t, expectedLabels[i], s.Labels())
	}
}

func TestStreamReadV2BackwardCompatibilityFallback(t *testing.T) {
	// Legacy client accepting only STREAMED_XOR_CHUNKS receives v1 response from new server.
	store := promqltest.LoadedStorage(t, `
		load 1m
			legacy_metric{job="a"} 1+1x4
	`)
	defer store.Close()

	api := NewReadHandler(nil, nil, store, func() config.Config { return config.Config{} }, 1e6, 1, 1048576)
	m, err := labels.NewMatcher(labels.MatchEqual, "__name__", "legacy_metric")
	require.NoError(t, err)
	q, err := ToQuery(0, 300000, []*labels.Matcher{m}, nil)
	require.NoError(t, err)

	reqBytes, err := proto.Marshal(&prompb.ReadRequest{
		Queries:               []*prompb.Query{q},
		AcceptedResponseTypes: []prompb.ReadRequest_ResponseType{prompb.ReadRequest_STREAMED_XOR_CHUNKS},
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/read", bytes.NewReader(snappy.Encode(nil, reqBytes)))
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/x-streamed-protobuf; proto=prometheus.ChunkedReadResponse", rec.Header().Get("Content-Type"))

	// New client calling an old server that returns v1 ChunkedReadResponse still succeeds.
	oldServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		raw, decodeErr := snappy.Decode(nil, body)
		require.NoError(t, decodeErr)
		var rr prompb.ReadRequest
		require.NoError(t, proto.Unmarshal(raw, &rr))
		// New client advertises STREAMED_CHUNKS_V2 before STREAMED_XOR_CHUNKS.
		require.Equal(t, []prompb.ReadRequest_ResponseType{
			prompb.ReadRequest_STREAMED_CHUNKS_V2,
			prompb.ReadRequest_STREAMED_XOR_CHUNKS,
			prompb.ReadRequest_SAMPLES,
		}, rr.AcceptedResponseTypes)

		// Old server picks STREAMED_XOR_CHUNKS.
		w.Header().Set("Content-Type", "application/x-streamed-protobuf; proto=prometheus.ChunkedReadResponse")
		cw := NewChunkedWriter(w, w.(http.Flusher))
		chkBytes, chkErr := buildXORChunkBytes(0, 1)
		require.NoError(t, chkErr)
		frameBytes, mErr := proto.Marshal(&prompb.ChunkedReadResponse{
			ChunkedSeries: []*prompb.ChunkedSeries{{
				Labels: []prompb.Label{{Name: "__name__", Value: "legacy_metric"}},
				Chunks: []prompb.Chunk{{MinTimeMs: 0, MaxTimeMs: 0, Type: prompb.Chunk_XOR, Data: chkBytes}},
			}},
		})
		require.NoError(t, mErr)
		_, _ = cw.Write(frameBytes)
		cw.Close()
	}))
	defer oldServer.Close()

	u, err := url.Parse(oldServer.URL)
	require.NoError(t, err)
	c, err := NewReadClient("compat-client", &ClientConfig{
		URL:              &config_util.URL{URL: u},
		Timeout:          model.Duration(5 * time.Second),
		ChunkedReadLimit: config.DefaultChunkedReadLimit,
	})
	require.NoError(t, err)

	ss, err := c.Read(t.Context(), q, false)
	require.NoError(t, err)
	require.True(t, ss.Next())
	require.Equal(t, "legacy_metric", ss.At().Labels().Get("__name__"))
	require.False(t, ss.Next())
	require.NoError(t, ss.Err())
}

func TestChunkedV2SeriesSetValidationErrors(t *testing.T) {
	chkBytes, err := buildXORChunkBytes(0, 1)
	require.NoError(t, err)
	validChunk := prompb.Chunk{MinTimeMs: 0, MaxTimeMs: 0, Type: prompb.Chunk_XOR, Data: chkBytes}

	for _, tc := range []struct {
		name string
		resp *prompb.ChunkedReadResponseV2
	}{
		{
			name: "mismatched symbol_ids length",
			resp: &prompb.ChunkedReadResponseV2{
				Symbols:   []string{"a", "b"},
				SymbolIds: []uint32{0},
				ChunkedSeries: []prompb.ChunkedSeriesV2{{
					LabelRefs: []uint32{0, 1},
					Chunks:    []prompb.Chunk{validChunk},
				}},
			},
		},
		{
			name: "out of bounds symbol_id",
			resp: &prompb.ChunkedReadResponseV2{
				Symbols:   []string{"a"},
				SymbolIds: []uint32{5},
				ChunkedSeries: []prompb.ChunkedSeriesV2{{
					LabelRefs: []uint32{0, 0},
					Chunks:    []prompb.Chunk{validChunk},
				}},
			},
		},
		{
			name: "empty chunked_series",
			resp: &prompb.ChunkedReadResponseV2{
				Symbols: []string{"a"},
			},
		},
		{
			name: "odd label_refs length",
			resp: &prompb.ChunkedReadResponseV2{
				Symbols: []string{"a"},
				ChunkedSeries: []prompb.ChunkedSeriesV2{{
					LabelRefs: []uint32{0},
					Chunks:    []prompb.Chunk{validChunk},
				}},
			},
		},
		{
			name: "label_ref out of symbol table bounds",
			resp: &prompb.ChunkedReadResponseV2{
				Symbols: []string{"a"},
				ChunkedSeries: []prompb.ChunkedSeriesV2{{
					LabelRefs: []uint32{0, 9},
					Chunks:    []prompb.Chunk{validChunk},
				}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			cw := NewChunkedWriter(&buf, &mockedFlusher{})
			b, err := proto.Marshal(tc.resp)
			require.NoError(t, err)
			_, err = cw.Write(b)
			require.NoError(t, err)
			cw.Close()

			ss := NewChunkedV2SeriesSet(
				NewChunkedReader(&buf, config.DefaultChunkedReadLimit, nil),
				io.NopCloser(bytes.NewReader(nil)),
				0,
				10,
				func(error) {},
			)
			require.False(t, ss.Next())
			require.Error(t, ss.Err())
		})
	}
}

func buildXORChunkBytes(startTs int64, samples int) ([]byte, error) {
	chk := chunkenc.NewXORChunk()
	app, err := chk.Appender()
	if err != nil {
		return nil, err
	}
	for i := range samples {
		app.Append(0, startTs+int64(i)*1000, float64(i))
	}
	return chk.Bytes(), nil
}

func BenchmarkStreamReadProtocolComparison(b *testing.B) {
	const (
		seriesCount     = 1000
		samplesPerChunk = 120
	)
	externalLabels := labels.FromStrings(
		"bar", "foo",
		"cluster", "prod-af-north-0",
		"env", "prod",
		"foo", "bar",
		"monitor", "codelab",
		"prometheus", "some-namespace/prometheus",
		"region", "europe",
		"replica", "1",
		"zone", "ie",
	)

	store := teststorage.New(b)
	app := store.AppenderV2(b.Context())
	for i := range seriesCount {
		lset := labels.FromStrings(
			"__name__", "test_metric",
			"instance", fmt.Sprintf("10.0.%d.%d:8080", i/256, i%256),
			"job", "test-namespace/test-service",
			"app", "app-server",
			"code", "200",
			"container", "server",
			"endpoint", "metrics",
			"handler", "/api/v1/query",
			"method", "GET",
			"namespace", "test-namespace",
			"service", "test-service",
		)
		for j := range samplesPerChunk {
			_, err := app.Append(0, lset, 0, int64(j)*60000, float64(j), nil, nil, storage.AOptions{})
			require.NoError(b, err)
		}
	}
	require.NoError(b, app.Commit())

	cfg := config.Config{GlobalConfig: config.GlobalConfig{ExternalLabels: externalLabels}}
	api := NewReadHandler(nil, nil, store, func() config.Config { return cfg }, 0, 1, 1048576)

	matcher, err := labels.NewMatcher(labels.MatchEqual, "__name__", "test_metric")
	require.NoError(b, err)
	query, err := ToQuery(0, samplesPerChunk*60000, []*labels.Matcher{matcher}, nil)
	require.NoError(b, err)

	for _, tc := range []struct {
		name         string
		responseType prompb.ReadRequest_ResponseType
	}{
		{name: "v1_streamed_xor_chunks", responseType: prompb.ReadRequest_STREAMED_XOR_CHUNKS},
		{name: "v2_streamed_chunks", responseType: prompb.ReadRequest_STREAMED_CHUNKS_V2},
	} {
		b.Run(tc.name, func(b *testing.B) {
			data, err := proto.Marshal(&prompb.ReadRequest{
				Queries:               []*prompb.Query{query},
				AcceptedResponseTypes: []prompb.ReadRequest_ResponseType{tc.responseType},
			})
			require.NoError(b, err)
			compressed := snappy.Encode(nil, data)
			request := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(compressed))

			recorder := httptest.NewRecorder()
			api.ServeHTTP(recorder, request)
			require.Equal(b, http.StatusOK, recorder.Code)
			wireBytes := recorder.Body.Len()

			var frames int
			reader := NewChunkedReader(bytes.NewReader(recorder.Body.Bytes()), config.DefaultChunkedReadLimit, nil)
			for {
				_, err := reader.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(b, err)
				frames++
			}

			b.ReportAllocs()
			for b.Loop() {
				request.Body = io.NopCloser(bytes.NewReader(compressed))
				rec := httptest.NewRecorder()
				api.ServeHTTP(rec, request)
				if rec.Code != http.StatusOK {
					b.Fatalf("unexpected status: %d", rec.Code)
				}
			}
			b.ReportMetric(float64(wireBytes), "wire-bytes/op")
			b.ReportMetric(float64(frames), "frames/op")
		})
	}
}

func BenchmarkStreamCodecV1VsV2(b *testing.B) {
	const seriesCount = 1000
	chkBytes, err := buildXORChunkBytes(0, 120)
	require.NoError(b, err)

	extLabels := []prompb.Label{
		{Name: "cluster", Value: "prod-eu-west-1"},
		{Name: "env", Value: "prod"},
		{Name: "monitor", Value: "codelab"},
		{Name: "prometheus", Value: "monitoring/k8s"},
		{Name: "region", Value: "eu-west-1"},
	}

	series := make([]*prompb.ChunkedSeries, seriesCount)
	for i := range seriesCount {
		series[i] = &prompb.ChunkedSeries{
			Labels: []prompb.Label{
				{Name: "__name__", Value: "http_request_duration_seconds_bucket"},
				{Name: "handler", Value: "/api/v1/query_range"},
				{Name: "instance", Value: fmt.Sprintf("10.0.%d.%d:8080", i/256, i%256)},
				{Name: "job", Value: "apiserver"},
				{Name: "le", Value: fmt.Sprintf("0.%03d", i%20)},
				{Name: "method", Value: "GET"},
				{Name: "namespace", Value: "prod-core"},
				{Name: "service", Value: "kube-apiserver"},
			},
			Chunks: []prompb.Chunk{{
				MinTimeMs: 0,
				MaxTimeMs: 119000,
				Type:      prompb.Chunk_XOR,
				Data:      chkBytes,
			}},
		}
	}

	pool := &sync.Pool{}

	b.Run("v1_StreamChunkedReadResponses", func(b *testing.B) {
		var buf bytes.Buffer
		cw := NewChunkedWriter(&buf, &mockedFlusher{})
		_, err := StreamChunkedReadResponses(cw, 0, newMockChunkSeriesSet(series), extLabels, 1048576, pool)
		require.NoError(b, err)
		cw.Close()
		wireBytes := buf.Len()

		b.ReportAllocs()
		for b.Loop() {
			buf.Reset()
			cw := NewChunkedWriter(&buf, &mockedFlusher{})
			_, err := StreamChunkedReadResponses(cw, 0, newMockChunkSeriesSet(series), extLabels, 1048576, pool)
			if err != nil {
				b.Fatal(err)
			}
			cw.Close()
		}
		b.ReportMetric(float64(wireBytes), "wire-bytes/op")
	})

	b.Run("v2_StreamChunkedReadResponsesV2", func(b *testing.B) {
		var buf bytes.Buffer
		symEnc := newStreamSymbolEncoder(defaultStreamSymbolTableSize)
		cw := NewChunkedWriter(&buf, &mockedFlusher{})
		_, err := StreamChunkedReadResponsesV2(cw, 0, newMockChunkSeriesSet(series), extLabels, 1048576, pool, symEnc)
		require.NoError(b, err)
		cw.Close()
		wireBytes := buf.Len()

		b.ReportAllocs()
		for b.Loop() {
			buf.Reset()
			symEnc.reset(defaultStreamSymbolTableSize)
			cw := NewChunkedWriter(&buf, &mockedFlusher{})
			_, err := StreamChunkedReadResponsesV2(cw, 0, newMockChunkSeriesSet(series), extLabels, 1048576, pool, symEnc)
			if err != nil {
				b.Fatal(err)
			}
			cw.Close()
		}
		b.ReportMetric(float64(wireBytes), "wire-bytes/op")
	})
}

func FuzzChunkedV2SeriesSet(f *testing.F) {
	var seed bytes.Buffer
	cw := NewChunkedWriter(&seed, &mockedFlusher{})
	if b, err := proto.Marshal(&prompb.ChunkedReadResponseV2{
		Symbols: []string{"__name__", "up", "job", "prom"},
		ChunkedSeries: []prompb.ChunkedSeriesV2{{
			LabelRefs: []uint32{0, 1, 2, 3},
			Chunks:    []prompb.Chunk{{MinTimeMs: 0, MaxTimeMs: 1, Type: prompb.Chunk_XOR}},
		}},
	}); err == nil {
		_, _ = cw.Write(b)
	}
	cw.Close()
	f.Add(seed.Bytes())

	f.Fuzz(func(_ *testing.T, data []byte) {
		ss := NewChunkedV2SeriesSet(
			NewChunkedReader(bytes.NewReader(data), 1<<20, nil),
			io.NopCloser(bytes.NewReader(nil)),
			0,
			1000,
			func(error) {},
		)
		for ss.Next() {
			_ = ss.At().Labels()
		}
		_ = ss.Err()
	})
}
