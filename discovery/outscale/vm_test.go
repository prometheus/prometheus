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

package outscale

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go/aws-http-auth/credentials"
	"github.com/aws/smithy-go/aws-http-auth/sigv4"
	osc "github.com/outscale/osc-sdk-go/services/osc/v3"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/version"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

func strptr(s string) *string { return &s }

func TestVmsToLabelSets(t *testing.T) {
	t.Parallel()
	cfg := &SDConfig{
		Region: "eu-west-2",
		Port:   9090,
	}

	t.Run("empty", func(t *testing.T) {
		out := vmsToLabelSets(nil, cfg)
		require.Empty(t, out)
		out = vmsToLabelSets([]osc.Vm{}, cfg)
		require.Empty(t, out)
	})

	t.Run("skip_no_ip", func(t *testing.T) {
		vms := []osc.Vm{
			{VmId: "i-1", State: osc.VmStateRunning}, // no PrivateIp nor PublicIp
		}
		out := vmsToLabelSets(vms, cfg)
		require.Empty(t, out)
	})

	t.Run("private_ip_preferred", func(t *testing.T) {
		vms := []osc.Vm{
			{
				VmId:      "i-abc",
				State:     osc.VmStateRunning,
				PrivateIp: "10.1.2.3",
				PublicIp:  strptr("1.2.3.4"),
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("10.1.2.3:9090"), out[0][model.AddressLabel])
		require.Equal(t, model.LabelValue("i-abc"), out[0][vmLabelInstanceID])
		require.Equal(t, model.LabelValue("eu-west-2"), out[0][vmLabelRegion])
		require.Equal(t, model.LabelValue("running"), out[0][vmLabelState])
		require.Equal(t, model.LabelValue("10.1.2.3"), out[0][vmLabelPrivateIP])
		require.Equal(t, model.LabelValue("1.2.3.4"), out[0][vmLabelPublicIP])
	})

	t.Run("public_ip_fallback", func(t *testing.T) {
		vms := []osc.Vm{
			{
				VmId:     "i-pub",
				State:    osc.VmStateRunning,
				PublicIp: strptr("203.0.113.10"),
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("203.0.113.10:9090"), out[0][model.AddressLabel])
		require.Equal(t, model.LabelValue("203.0.113.10"), out[0][vmLabelPublicIP])
		_, hasPrivate := out[0][vmLabelPrivateIP]
		require.False(t, hasPrivate)
	})

	t.Run("subregion_and_tags", func(t *testing.T) {
		vms := []osc.Vm{
			{
				VmId:      "i-tagged",
				State:     osc.VmStateStopped,
				PrivateIp: "10.0.0.5",
				Placement: osc.Placement{SubregionName: "eu-west-2a"},
				Tags: []osc.ResourceTag{
					{Key: "Name", Value: "my-vm"},
					{Key: "env", Value: "prod"},
				},
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("eu-west-2a"), out[0][vmLabelSubregion])
		require.Equal(t, model.LabelValue("my-vm"), out[0][vmLabelTag+model.LabelName("Name")])
		require.Equal(t, model.LabelValue("prod"), out[0][vmLabelTag+model.LabelName("env")])
	})

	t.Run("skips_empty_tag_key_or_value", func(t *testing.T) {
		vms := []osc.Vm{
			{
				VmId:      "i-tags",
				PrivateIp: "10.0.0.1",
				Tags: []osc.ResourceTag{
					{Key: "Good", Value: "yes"},
					{Key: "", Value: "skip"},
					{Key: "EmptyVal", Value: ""},
				},
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("yes"), out[0][vmLabelTag+model.LabelName("Good")])
		_, hasBad := out[0][vmLabelTag+model.LabelName("")]
		require.False(t, hasBad)
		_, hasEmptyVal := out[0][vmLabelTag+model.LabelName("EmptyVal")]
		require.False(t, hasEmptyVal)
	})
}

func testSDConfig(endpoint, accessKey, secretKey string) *SDConfig {
	return &SDConfig{
		Endpoint:         endpoint,
		Region:           "eu-west-2",
		AccessKey:        accessKey,
		SecretKey:        config.Secret(secretKey),
		Port:             80,
		RefreshInterval:  model.Duration(time.Minute),
		HTTPClientConfig: config.DefaultHTTPClientConfig,
	}
}

func writeReadVmsResponse(t *testing.T, w http.ResponseWriter, vms []map[string]any, nextPageToken string) {
	t.Helper()
	body := map[string]any{"Vms": vms}
	if nextPageToken != "" {
		body["NextPageToken"] = nextPageToken
	}
	w.Header().Set("Content-Type", "application/json")
	require.NoError(t, json.NewEncoder(w).Encode(body))
}

func TestRefreshHTTP(t *testing.T) {
	const accessKey = "ABCDEFGHIJKLMNOPQRST"
	const secretKey = "secret-key-value"
	const envAccessKey = "ENVACCESSKEYNOTUSEDXX"
	t.Setenv("OSC_ACCESS_KEY", envAccessKey)
	t.Setenv("OSC_SECRET_KEY", "env-secret-should-not-be-used")

	var sawPath, sawAuth, sawUA atomic.Bool
	var pages atomic.Int32
	var authHeader atomic.String

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/ReadVms" {
			sawPath.Store(true)
		}
		auth := r.Header.Get("Authorization")
		authHeader.Store(auth)
		if strings.Contains(auth, accessKey) && strings.HasPrefix(auth, "AWS4-HMAC-SHA256") {
			sawAuth.Store(true)
		}
		if r.Header.Get("User-Agent") == version.PrometheusUserAgent() {
			sawUA.Store(true)
		}

		var req osc.ReadVmsRequest
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(b, &req))

		n := pages.Add(1)
		switch {
		case n == 1 && (req.NextPageToken == nil || *req.NextPageToken == ""):
			writeReadVmsResponse(t, w, []map[string]any{
				{"VmId": "i-page1", "State": "running", "PrivateIp": "10.0.0.1"},
			}, "token-page-2")
		case n == 2 && req.NextPageToken != nil && *req.NextPageToken == "token-page-2":
			writeReadVmsResponse(t, w, []map[string]any{
				{"VmId": "i-page2", "State": "stopped", "PrivateIp": "10.0.0.2"},
			}, "")
		default:
			http.Error(w, "unexpected pagination request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := testSDConfig(srv.URL+"/api/v1", accessKey, secretKey)
	// Use a region other than the default to check that the configured region is signed.
	cfg.Region = "us-east-2"
	d, err := newVMDiscovery(cfg)
	require.NoError(t, err)

	tgs, err := d.refresh(context.Background())
	require.NoError(t, err)
	require.True(t, sawPath.Load(), "expected request path /api/v1/ReadVms")
	require.True(t, sawAuth.Load(), "expected SigV4 Authorization header containing the access key")
	require.True(t, sawUA.Load(), "expected Prometheus User-Agent")
	auth := authHeader.Load()
	require.True(t, strings.HasPrefix(auth, "AWS4-HMAC-SHA256"))
	cred := sigv4Credential(auth)
	require.True(t, strings.HasPrefix(cred, accessKey+"/"), "expected configured access key in Credential, got %q", cred)
	require.True(t, strings.HasSuffix(cred, "/us-east-2/api/aws4_request"), "expected configured region in signing scope with service api, got %q", cred)
	require.NotContains(t, auth, envAccessKey, "OSC_ACCESS_KEY must not be used for signing")
	require.Equal(t, int32(2), pages.Load())
	require.Len(t, tgs, 1)
	require.Len(t, tgs[0].Targets, 2)
	require.Equal(t, model.LabelValue("i-page1"), tgs[0].Targets[0][vmLabelInstanceID])
	require.Equal(t, model.LabelValue("i-page2"), tgs[0].Targets[1][vmLabelInstanceID])
}

func TestRefreshHTTPError(t *testing.T) {
	t.Run("plain 500", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		cfg := testSDConfig(srv.URL+"/api/v1", "ABCDEFGHIJKLMNOPQRST", "secret")
		d, err := newVMDiscovery(cfg)
		require.NoError(t, err)

		_, err = d.refresh(context.Background())
		require.Error(t, err)
		require.Contains(t, err.Error(), "outscale ReadVms")
		require.Contains(t, err.Error(), "unexpected response status 500 Internal Server Error: boom")
	})

	t.Run("JSON 400", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, err := w.Write([]byte(`{"Errors":[{"Code":"4224","Type":"InvalidParameterValue","Details":"invalid NextPageToken"}]}`))
			require.NoError(t, err)
		}))
		t.Cleanup(srv.Close)

		cfg := testSDConfig(srv.URL+"/api/v1", "ABCDEFGHIJKLMNOPQRST", "secret")
		d, err := newVMDiscovery(cfg)
		require.NoError(t, err)

		_, err = d.refresh(context.Background())
		require.Error(t, err)
		require.EqualError(t, err, "outscale ReadVms: HTTP 400: 4224/InvalidParameterValue: invalid NextPageToken")
	})
}

func TestRefreshSecretKeyFileReload(t *testing.T) {
	const accessKey = "ABCDEFGHIJKLMNOPQRST"
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "secret")
	require.NoError(t, os.WriteFile(secretFile, []byte("first-secret\n"), 0o600))

	var captured []capturedHTTPRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = append(captured, captureHTTPRequest(t, r))
		writeReadVmsResponse(t, w, []map[string]any{
			{"VmId": "i-1", "State": "running", "PrivateIp": "10.0.0.1"},
		}, "")
	}))
	t.Cleanup(srv.Close)

	cfg := testSDConfig(srv.URL+"/api/v1", accessKey, "")
	cfg.SecretKey = ""
	cfg.SecretKeyFile = secretFile

	d, err := newVMDiscovery(cfg)
	require.NoError(t, err)

	_, err = d.refresh(context.Background())
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(secretFile, []byte("second-secret\n"), 0o600))
	_, err = d.refresh(context.Background())
	require.NoError(t, err)

	require.Len(t, captured, 2)
	require.Equal(t, signCapturedSigV4(t, captured[0], accessKey, "first-secret", cfg.Region), captured[0].Header.Get("Authorization"))
	require.Equal(t, signCapturedSigV4(t, captured[1], accessKey, "second-secret", cfg.Region), captured[1].Header.Get("Authorization"))
	require.NotEqual(t, signCapturedSigV4(t, captured[1], accessKey, "first-secret", cfg.Region), captured[1].Header.Get("Authorization"),
		"second request must not verify with the first secret")
}

func TestNewVMDiscoveryInvalidHTTPClientConfig(t *testing.T) {
	cfg := testSDConfig("https://example.com/api/v1", "ABCDEFGHIJKLMNOPQRST", "secret")
	cfg.HTTPClientConfig.TLSConfig.CAFile = "/no/such/ca.pem"
	_, err := newVMDiscovery(cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "outscale SD client config")
}

type capturedHTTPRequest struct {
	Method string
	Host   string
	URI    string
	Header http.Header
	Body   []byte
}

func captureHTTPRequest(t *testing.T, r *http.Request) capturedHTTPRequest {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	return capturedHTTPRequest{
		Method: r.Method,
		Host:   r.Host,
		URI:    r.URL.RequestURI(),
		Header: r.Header.Clone(),
		Body:   body,
	}
}

func sigv4Credential(auth string) string {
	_, rest, ok := strings.Cut(auth, "Credential=")
	if !ok {
		return ""
	}
	rest, _, _ = strings.Cut(rest, ",")
	return strings.TrimSpace(rest)
}

func signCapturedSigV4(t *testing.T, captured capturedHTTPRequest, accessKey, secretKey, region string) string {
	t.Helper()
	date := captured.Header.Get("X-Amz-Date")
	tm, err := time.Parse("20060102T150405Z", date)
	require.NoError(t, err)

	req, err := http.NewRequest(captured.Method, "http://"+captured.Host+captured.URI, bytes.NewReader(captured.Body))
	require.NoError(t, err)
	req.Header = captured.Header.Clone()
	req.Header.Del("Authorization")

	sum := sha256.Sum256(captured.Body)
	err = sigv4.New().SignRequest(&sigv4.SignRequestInput{
		Request:     req,
		PayloadHash: sum[:],
		Credentials: credentials.Credentials{
			AccessKeyID:     accessKey,
			SecretAccessKey: secretKey,
		},
		Service: "api",
		Region:  region,
		Time:    tm,
	})
	require.NoError(t, err)
	return req.Header.Get("Authorization")
}
