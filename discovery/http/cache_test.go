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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/prometheus/prometheus/discovery/targetgroup"
)

func TestHTTPMaxStaleDurationClearsTargetsAndETag(t *testing.T) {
	t.Parallel()

	var failServer atomic.Bool
	var sawIfNoneMatchAfterRecovery atomic.Bool
	var recovered atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failServer.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if recovered.Load() && r.Header.Get("If-None-Match") != "" {
			sawIfNoneMatchAfterRecovery.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"same-etag"`)
		fmt.Fprintln(w, `[{"targets": ["10.0.0.1:9100"], "labels": {"env": "prod"}}]`)
	}))
	t.Cleanup(ts.Close)

	cachePath := filepath.Join(t.TempDir(), "sd-cache.json")
	d := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(30 * time.Millisecond),
		RequestTimeout:   model.Duration(5 * time.Second),
		MaxStaleDuration: model.Duration(120 * time.Millisecond),
		CacheFile:        cachePath,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan []*targetgroup.Group, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Run(ctx, ch)
	}()

	// Initial targets arrive.
	select {
	case tgs := <-ch:
		require.Len(t, tgs, 1)
		require.Len(t, tgs[0].Targets, 1)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial targets")
	}

	// Simulate outage: server starts failing.
	failServer.Store(true)

	// Wait for stale expiration tombstone.
	select {
	case expired := <-ch:
		require.Len(t, expired, 1)
		require.Empty(t, expired[0].Targets)
		require.Equal(t, urlSource(ts.URL, 0), expired[0].Source)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stale target expiration")
	}
	require.Equal(t, 1.0, getFailureCount(d.metrics.staleExpirationsTotal))

	// Expired cache file must have been removed so restart does not resurrect stale targets.
	_, err := os.Stat(cachePath)
	require.True(t, os.IsNotExist(err))

	// Server recovers with the same ETag: Prometheus must not send stale If-None-Match and must repopulate.
	recovered.Store(true)
	failServer.Store(false)

	select {
	case repop := <-ch:
		require.Len(t, repop, 1)
		require.Len(t, repop[0].Targets, 1)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for target repopulation after recovery")
	}
	require.False(t, sawIfNoneMatchAfterRecovery.Load())

	cancel()
	<-done
}

func TestHTTPCacheFileColdStartAndConditionalRevalidation(t *testing.T) {
	t.Parallel()

	cachePath := filepath.Join(t.TempDir(), "nested", "http-sd-cache.json")

	// Phase 1: healthy server populates disk cache.
	var phase atomic.Int32
	var sawCachedETag atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch phase.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"cached-v1"`)
			fmt.Fprintln(w, `[{"targets": ["10.1.0.1:9100"], "labels": {"tier": "web"}}]`)
		case 1:
			// Server down during restart.
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			// Server up and honors ETag loaded from disk cache.
			if r.Header.Get("If-None-Match") == `"cached-v1"` {
				sawCachedETag.Store(true)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(ts.Close)

	d1 := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(5 * time.Second),
		RequestTimeout:   model.Duration(5 * time.Second),
		CacheFile:        cachePath,
	})
	tgs, err := d1.Refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, tgs, 1)

	// Phase 2: server is down; new Discovery starts from disk cache.
	phase.Store(1)
	d2 := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(50 * time.Millisecond),
		RequestTimeout:   model.Duration(5 * time.Second),
		CacheFile:        cachePath,
	})

	ctx2, cancel2 := context.WithCancel(context.Background())
	ch2 := make(chan []*targetgroup.Group, 4)
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		d2.Run(ctx2, ch2)
	}()

	select {
	case cached := <-ch2:
		require.Len(t, cached, 1)
		require.Equal(t, model.LabelValue("10.1.0.1:9100"), cached[0].Targets[0][model.AddressLabel])
		require.Equal(t, model.LabelValue("web"), cached[0].Labels["tier"])
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for disk-cached targets on cold start")
	}
	cancel2()
	<-done2

	// Phase 3: server accepts If-None-Match from disk cache and returns 304.
	phase.Store(2)
	d3 := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              ts.URL,
		RefreshInterval:  model.Duration(30 * time.Millisecond),
		RequestTimeout:   model.Duration(5 * time.Second),
		CacheFile:        cachePath,
	})

	ctx3, cancel3 := context.WithCancel(context.Background())
	ch3 := make(chan []*targetgroup.Group, 4)
	done3 := make(chan struct{})
	go func() {
		defer close(done3)
		d3.Run(ctx3, ch3)
	}()

	select {
	case cached := <-ch3:
		require.Len(t, cached, 1)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for disk-cached targets")
	}

	require.Eventually(t, func() bool {
		return sawCachedETag.Load() && getFailureCount(d3.metrics.requestsCount.WithLabelValues("304")) >= 1.0
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, 0.0, getFailureCount(d3.metrics.failuresCount))

	cancel3()
	<-done3
}

func TestHTTPCacheFileIgnoresMismatchedURLAndExpiredCache(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cachePath := filepath.Join(dir, "cache.json")

	raw, err := json.Marshal(diskCache{
		Version:   diskCacheVersion,
		URL:       "http://other.example.com/targets.json",
		UpdatedAt: time.Now(),
		Groups: []diskCacheGroup{
			{
				Source:  "http://other.example.com/targets.json:0",
				Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachePath, raw, 0o600))

	d := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              "http://expected.example.com/targets.json",
		RefreshInterval:  model.Duration(30 * time.Second),
		CacheFile:        cachePath,
	})
	require.Nil(t, d.loadCache(time.Now()))

	// Matching URL but expired relative to max_stale_duration must also be ignored.
	rawExpired, err := json.Marshal(diskCache{
		Version:   diskCacheVersion,
		URL:       "http://expected.example.com/targets.json",
		UpdatedAt: time.Now().Add(-10 * time.Minute),
		Groups: []diskCacheGroup{
			{
				Source:  "http://expected.example.com/targets.json:0",
				Targets: []model.LabelSet{{model.AddressLabel: "10.0.0.1:9100"}},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachePath, rawExpired, 0o600))

	dExpired := newTestDiscovery(t, SDConfig{
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		URL:              "http://expected.example.com/targets.json",
		RefreshInterval:  model.Duration(30 * time.Second),
		MaxStaleDuration: model.Duration(5 * time.Minute),
		CacheFile:        cachePath,
	})
	require.Nil(t, dExpired.loadCache(time.Now()))
}

func TestSDConfigSetDirectoryCacheFile(t *testing.T) {
	t.Parallel()
	cfg := SDConfig{
		URL:       "http://example.com/targets.json",
		CacheFile: "cache/http-sd.json",
	}
	cfg.SetDirectory("/etc/prometheus")
	require.Equal(t, filepath.FromSlash("/etc/prometheus/cache/http-sd.json"), cfg.CacheFile)
}
