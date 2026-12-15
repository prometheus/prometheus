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

package nomad

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/discovery"
)

type NomadSDTestSuite struct {
	Mock *SDMock
}

// SDMock is the interface for the nomad mock.
type SDMock struct {
	t      *testing.T
	Server *httptest.Server
	Mux    *http.ServeMux
}

// NewSDMock returns a new SDMock.
func NewSDMock(t *testing.T) *SDMock {
	return &SDMock{
		t: t,
	}
}

// Endpoint returns the URI to the mock server.
func (m *SDMock) Endpoint() string {
	return m.Server.URL + "/"
}

// Setup creates the mock server.
func (m *SDMock) Setup() {
	m.Mux = http.NewServeMux()
	m.Server = httptest.NewServer(m.Mux)
}

// ShutdownServer creates the mock server.
func (m *SDMock) ShutdownServer() {
	m.Server.Close()
}

func (s *NomadSDTestSuite) TearDownSuite() {
	s.Mock.ShutdownServer()
}

func (s *NomadSDTestSuite) SetupTest(t *testing.T) {
	s.Mock = NewSDMock(t)
	s.Mock.Setup()

	s.Mock.HandleServicesList()
	s.Mock.HandleServiceHashiCupsGet()
}

func (m *SDMock) HandleServicesList() {
	m.Mux.HandleFunc("/v1/services", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)

		fmt.Fprint(w, `
		[
			{
				"Namespace": "default",
				"Services": [
				{
					"ServiceName": "hashicups",
					"Tags": [
					"metrics"
					]
				}
				]
			}
		]`,
		)
	})
}

func (m *SDMock) HandleServiceHashiCupsGet() {
	m.Mux.HandleFunc("/v1/service/hashicups", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)

		fmt.Fprint(w, `
		[
			{
				"ID": "_nomad-task-6a1d5f0a-7362-3f5d-9baf-5ed438918e50-group-hashicups-hashicups-hashicups_ui",
				"ServiceName": "hashicups",
				"Namespace": "default",
				"NodeID": "d92fdc3c-9c2b-298a-e8f4-c33f3a449f09",
				"Datacenter": "dc1",
				"JobID": "dashboard",
				"AllocID": "6a1d5f0a-7362-3f5d-9baf-5ed438918e50",
				"Tags": [
				"metrics"
				],
				"Address": "127.0.0.1",
				"Port": 30456,
				"CreateIndex": 226,
				"ModifyIndex": 226
			}
		]`,
		)
	})
}

func TestConfiguredService(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name        string
		server      string
		token       string
		acceptedURL bool
	}{
		{"invalid hostname URL", "http://foo.bar:4646", "", true},
		{"invalid even though accepted by parsing", "foo.bar:4646", "", true},
		{"valid address URL", "http://172.30.29.23:4646", "", true},
		{"invalid URL", "172.30.29.23:4646", "", false},
		{"valid unix socket URL", "unix:///path/to/nomad.sock", "token", true},
		{"unix socket URL without token", "unix:///path/to/nomad.sock", "", false},
		{"unix socket URL with host", "unix://var/run/nomad.sock", "token", false},
		{"unix socket URL without path", "unix://", "token", false},
		{"unix socket URL without slashes", "unix:nomad.sock", "token", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conf := &SDConfig{
				Server:           tc.server,
				Token:            config.Secret(tc.token),
				HTTPClientConfig: config.DefaultHTTPClientConfig,
			}

			reg := prometheus.NewRegistry()
			refreshMetrics := discovery.NewRefreshMetrics(reg)
			metrics := conf.NewDiscovererMetrics(reg, refreshMetrics)
			require.NoError(t, metrics.Register())
			defer metrics.Unregister()

			_, err := NewDiscovery(conf, discovery.DiscovererOptions{
				Logger:  nil,
				Metrics: metrics,
				SetName: "nomad",
			})
			if tc.acceptedURL {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestUnmarshalYAMLServerValidation(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name        string
		server      string
		token       string
		tokenFile   string
		acceptedURL bool
	}{
		{"valid HTTP URL", "http://localhost:4646", "", "", true},
		{"valid HTTP URL with token file", "http://localhost:4646", "", "/tmp/nomad_token", true},
		{"valid unix socket URL", "unix:///path/to/nomad.sock", "token", "", true},
		{"valid unix socket URL with token file", "unix:///path/to/nomad.sock", "", "/tmp/nomad_token", true},
		{"unix socket URL without token", "unix:///path/to/nomad.sock", "", "", false},
		{"unix socket URL with host", "unix://var/run/nomad.sock", "token", "", false},
		{"unix socket URL without path", "unix://", "token", "", false},
		{"unix socket URL without slashes", "unix:nomad.sock", "token", "", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			input := "server: " + tc.server + "\n"
			if tc.token != "" {
				input += "token: " + tc.token + "\n"
			}
			if tc.tokenFile != "" {
				input += "token_file: " + tc.tokenFile + "\n"
			}

			var cfg SDConfig
			err := yaml.Unmarshal([]byte(input), &cfg)
			if tc.acceptedURL {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestUnmarshalYAMLValidation(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name    string
		input   string
		wantErr string
	}{
		{
			name: "token with authorization",
			input: `server: http://localhost:4646
token: token
authorization:
  credentials: credentials
`,
			wantErr: "at most one of token, authorization, or oauth2 can be configured",
		},
		{
			name: "token with oauth2",
			input: `server: http://localhost:4646
token: token
oauth2:
  client_id: client_id
  token_url: https://example.com/token
`,
			wantErr: "at most one of token, authorization, or oauth2 can be configured",
		},
		{
			name: "token with bearer_token",
			input: `server: http://localhost:4646
token: token
bearer_token: bearer-token
`,
			wantErr: "at most one of token, authorization, or oauth2 can be configured",
		},
		{
			name: "token with bearer_token_file",
			input: `server: http://localhost:4646
token: token
bearer_token_file: /tmp/does-not-exist
`,
			wantErr: "at most one of token, authorization, or oauth2 can be configured",
		},
		{
			name: "token and token_file",
			input: `server: unix:///path/to/nomad.sock
token: token
token_file: /tmp/nomad_token
`,
			wantErr: "at most one of token & token_file must be configured",
		},
		{
			name: "unix socket without token",
			input: `server: unix:///path/to/nomad.sock
`,
			wantErr: "requires a token",
		},
		{
			name: "unix socket with non-default http_config",
			input: `server: unix:///path/to/nomad.sock
token: token
follow_redirects: false
`,
			wantErr: "http_config must be omitted",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var cfg SDConfig
			err := yaml.Unmarshal([]byte(tc.input), &cfg)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestNomadSDRefresh(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		server    func(t *testing.T) string
		configure func(*SDConfig)
	}{
		{
			name: "http",
			server: func(t *testing.T) string {
				t.Helper()
				sdmock := &NomadSDTestSuite{}
				sdmock.SetupTest(t)
				t.Cleanup(sdmock.TearDownSuite)

				endpoint, err := url.Parse(sdmock.Mock.Endpoint())
				require.NoError(t, err)
				return endpoint.String()
			},
		},
		{
			name: "http with token",
			server: func(t *testing.T) string {
				t.Helper()

				mock := NewSDMock(t)
				mock.Mux = http.NewServeMux()
				mock.HandleServicesList()
				mock.HandleServiceHashiCupsGet()

				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Nomad-Token") != "nomad-token" {
						http.Error(w, "missing nomad token", http.StatusUnauthorized)
						return
					}
					mock.Mux.ServeHTTP(w, r)
				})

				srv := httptest.NewServer(handler)
				t.Cleanup(srv.Close)
				return srv.URL + "/"
			},
			configure: func(cfg *SDConfig) {
				cfg.Token = "nomad-token"
			},
		},
		{
			name: "unix",
			server: func(t *testing.T) string {
				t.Helper()
				if runtime.GOOS == "windows" {
					t.Skip("Unix domain sockets are not supported on Windows")
				}

				// The socket path must stay under the 104 byte sun_path limit,
				// so it is not derived from the test name.
				dir, err := os.MkdirTemp("", "nomad")
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })

				socketPath := filepath.Join(dir, "nomad.sock")
				l, err := net.Listen("unix", socketPath)
				require.NoError(t, err)

				mock := NewSDMock(t)
				mock.Mux = http.NewServeMux()
				mock.HandleServicesList()
				mock.HandleServiceHashiCupsGet()

				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Nomad-Token") != "nomad-token" {
						http.Error(w, "missing nomad token", http.StatusUnauthorized)
						return
					}
					mock.Mux.ServeHTTP(w, r)
				})

				srv := httptest.NewUnstartedServer(handler)
				require.NoError(t, srv.Listener.Close())
				srv.Listener = l
				srv.Start()
				t.Cleanup(srv.Close)

				return "unix://" + socketPath
			},
			configure: func(cfg *SDConfig) {
				cfg.Token = "nomad-token"
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := DefaultSDConfig
			cfg.Server = tc.server(t)
			if tc.configure != nil {
				tc.configure(&cfg)
			}

			reg := prometheus.NewRegistry()
			refreshMetrics := discovery.NewRefreshMetrics(reg)
			metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
			require.NoError(t, metrics.Register())
			defer metrics.Unregister()
			defer refreshMetrics.Unregister()

			d, err := NewDiscovery(&cfg, discovery.DiscovererOptions{
				Logger:  promslog.NewNopLogger(),
				Metrics: metrics,
				SetName: "nomad",
			})
			require.NoError(t, err)

			tgs, err := d.refresh(context.Background())
			require.NoError(t, err)

			require.Len(t, tgs, 1)

			tg := tgs[0]
			require.NotNil(t, tg)
			require.NotNil(t, tg.Targets)
			require.Len(t, tg.Targets, 1)

			lbls := model.LabelSet{
				"__address__":                  model.LabelValue("127.0.0.1:30456"),
				"__meta_nomad_address":         model.LabelValue("127.0.0.1"),
				"__meta_nomad_dc":              model.LabelValue("dc1"),
				"__meta_nomad_namespace":       model.LabelValue("default"),
				"__meta_nomad_node_id":         model.LabelValue("d92fdc3c-9c2b-298a-e8f4-c33f3a449f09"),
				"__meta_nomad_service":         model.LabelValue("hashicups"),
				"__meta_nomad_service_address": model.LabelValue("127.0.0.1"),
				"__meta_nomad_service_id":      model.LabelValue("_nomad-task-6a1d5f0a-7362-3f5d-9baf-5ed438918e50-group-hashicups-hashicups-hashicups_ui"),
				"__meta_nomad_service_port":    model.LabelValue("30456"),
				"__meta_nomad_tags":            model.LabelValue(",metrics,"),
			}
			require.Equal(t, lbls, tg.Targets[0])
		})
	}
}

func TestNomadSDRefreshTokenFileRotation(t *testing.T) {
	t.Parallel()

	tokenFile := filepath.Join(t.TempDir(), "nomad_token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("first-token\n"), 0o600))

	var mtx sync.Mutex
	var tokens []string

	mock := NewSDMock(t)
	mock.Mux = http.NewServeMux()
	mock.HandleServicesList()
	mock.HandleServiceHashiCupsGet()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mtx.Lock()
		tokens = append(tokens, r.Header.Get("X-Nomad-Token"))
		mtx.Unlock()
		mock.Mux.ServeHTTP(w, r)
	})

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cfg := DefaultSDConfig
	cfg.Server = srv.URL + "/"
	cfg.TokenFile = tokenFile

	reg := prometheus.NewRegistry()
	refreshMetrics := discovery.NewRefreshMetrics(reg)
	metrics := cfg.NewDiscovererMetrics(reg, refreshMetrics)
	require.NoError(t, metrics.Register())
	defer metrics.Unregister()
	defer refreshMetrics.Unregister()

	d, err := NewDiscovery(&cfg, discovery.DiscovererOptions{
		Logger:  promslog.NewNopLogger(),
		Metrics: metrics,
		SetName: "nomad",
	})
	require.NoError(t, err)

	_, err = d.refresh(context.Background())
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(tokenFile, []byte("second-token\n"), 0o600))

	_, err = d.refresh(context.Background())
	require.NoError(t, err)

	mtx.Lock()
	defer mtx.Unlock()
	// Each refresh makes a list request and a per-service request.
	require.Equal(t, []string{"first-token", "first-token", "second-token", "second-token"}, tokens)
}
