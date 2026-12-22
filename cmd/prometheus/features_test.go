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
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/util/testutil"
)

var updateFeatures = flag.Bool("update-features", false, "update features.json golden file")

func TestFeaturesAPI(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}
	t.Parallel()

	tmpDir := t.TempDir()
	configFile := filepath.Join(tmpDir, "prometheus.yml")
	require.NoError(t, os.WriteFile(configFile, []byte{}, 0o644))

	port := testutil.RandomUnprivilegedPort(t)
	prom := prometheusCommandWithLogging(
		t,
		configFile,
		port,
		fmt.Sprintf("--storage.tsdb.path=%s", tmpDir),
	)
	require.NoError(t, prom.Start())

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	waitForPrometheusReady(t, port)

	// Fetch features from the API.
	resp, err := http.Get(baseURL + "/api/v1/features")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	// Parse API response.
	var apiResponse struct {
		Status string                     `json:"status"`
		Data   map[string]map[string]bool `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &apiResponse))
	require.Equal(t, "success", apiResponse.Status)

	goldenPath := filepath.Join("testdata", "features.json")

	// If update flag is set, write the current features to the golden file.
	if *updateFeatures {
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		require.NoError(t, encoder.Encode(apiResponse.Data))
		// Ensure testdata directory exists.
		require.NoError(t, os.MkdirAll(filepath.Dir(goldenPath), 0o755))
		require.NoError(t, os.WriteFile(goldenPath, buf.Bytes(), 0o644))
		t.Logf("Updated golden file: %s", goldenPath)
		return
	}

	// Load golden file.
	goldenData, err := os.ReadFile(goldenPath)
	require.NoError(t, err, "Failed to read golden file %s. Run 'make update-features-testdata' to generate it.", goldenPath)

	var expectedFeatures map[string]map[string]bool
	require.NoError(t, json.Unmarshal(goldenData, &expectedFeatures))

	// The labels implementation depends on build tags (stringlabels, slicelabels, or dedupelabels).
	// We need to update the expected features to match the current build.
	if prometheusFeatures, ok := expectedFeatures["prometheus"]; ok {
		// Remove all label implementation features from expected.
		delete(prometheusFeatures, "stringlabels")
		delete(prometheusFeatures, "slicelabels")
		delete(prometheusFeatures, "dedupelabels")
		// Add the current implementation.
		if actualPrometheus, ok := apiResponse.Data["prometheus"]; ok {
			for _, impl := range []string{"stringlabels", "slicelabels", "dedupelabels"} {
				if actualPrometheus[impl] {
					prometheusFeatures[impl] = true
				}
			}
		}
	}

	// Compare the features data with the golden file.
	require.Equal(t, expectedFeatures, apiResponse.Data, "Features mismatch. Run 'make update-features-testdata' to update the golden file.")
}

// TestSetFeatureListOptions_MetadataWALRecords is a regression test: enabling
// metadata-wal-records used to only flip the scrape and web AppendMetadata
// options, never tsdb.EnableMetadataWALRecords. AppenderV2, which the scrape
// manager prefers whenever the storage implements it, gates on that TSDB
// option, so metadata was silently never recorded via the default scrape
// path regardless of the flag.
func TestSetFeatureListOptions_MetadataWALRecords(t *testing.T) {
	c := &flagConfig{featureList: []string{"metadata-wal-records"}}
	require.NoError(t, c.setFeatureListOptions(promslog.NewNopLogger()))

	require.True(t, c.scrape.AppendMetadata)
	require.True(t, c.web.AppendMetadata)
	require.True(t, c.tsdb.EnableMetadataWALRecords)
	require.True(t, c.agent.EnableMetadataWALRecords)
}

func TestSetFeatureListOptions_MetadataDefaultTimeRange(t *testing.T) {
	for _, tc := range []struct {
		name      string
		features  []string
		flagValue model.Duration
		want      time.Duration
		wantErr   string
	}{
		{name: "disabled", flagValue: model.Duration(time.Hour)},
		{name: "enabled", features: []string{"metadata-default-time-range"}, flagValue: model.Duration(30 * time.Minute), want: 30 * time.Minute},
		{name: "enabled with zero range", features: []string{"metadata-default-time-range"}, wantErr: "--web.metadata.default-time-range must be greater than 0 when metadata-default-time-range is enabled; got 0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &flagConfig{featureList: tc.features, metadataDefaultTimeRange: tc.flagValue}
			err := c.setFeatureListOptions(promslog.NewNopLogger())
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, c.web.MetadataDefaultTimeRange)
		})
	}
}

func TestSetFeatureListOptions_AutoRecordingMetadata(t *testing.T) {
	c := &flagConfig{featureList: []string{"auto-recording-metadata"}}
	require.NoError(t, c.setFeatureListOptions(promslog.NewNopLogger()))

	require.True(t, c.enableAutoRecordingMetadata)
}

func TestSetFeatureListOptions_OTLPDeltaToCumulativeDeprecated(t *testing.T) {
	var output bytes.Buffer
	logger := promslog.New(&promslog.Config{Writer: &output})
	c := &flagConfig{featureList: []string{"otlp-deltatocumulative"}}
	require.NoError(t, c.setFeatureListOptions(logger))

	require.True(t, c.web.ConvertOTLPDelta)
	require.Contains(t, output.String(), "otlp-deltatocumulative")
	require.Contains(t, output.String(), "deprecated")
	require.Contains(t, output.String(), "Use otlp-native-delta-ingestion instead")
}

func TestSetFeatureListOptions_OTLPOpenMetricsFloatLabels(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []string
		want     bool
	}{
		{name: "disabled by default", want: false},
		{name: "enabled", features: []string{"otlp-openmetrics-float-labels"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &flagConfig{featureList: tc.features}
			require.NoError(t, c.setFeatureListOptions(promslog.NewNopLogger()))
			require.Equal(t, tc.want, c.web.EnableOTLPOpenMetricsFloatLabels)
		})
	}
}

func TestSetFeatureListOptions_WarnDuplicateTargets(t *testing.T) {
	var defaults flagConfig
	require.NoError(t, defaults.setFeatureListOptions(promslog.NewNopLogger()))
	require.False(t, defaults.scrape.WarnDuplicateTargets)

	enabled := flagConfig{featureList: []string{"warn-duplicate-targets"}}
	require.NoError(t, enabled.setFeatureListOptions(promslog.NewNopLogger()))
	require.True(t, enabled.scrape.WarnDuplicateTargets)
}
