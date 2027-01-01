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

package consul

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	consul "github.com/hashicorp/consul/api"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
)

func TestExposedPathTargets(t *testing.T) {
	const config = `
scrape_configs:
  - job_name: consul-exposed-metrics
    consul_sd_configs:
      - server: localhost:8500
        role: service_exposed_paths
        services: [app-sidecar-proxy]
    relabel_configs:
      - source_labels: [__meta_consul_proxy_exposed_path_protocol]
        regex: http
        action: keep
      - source_labels: [__meta_consul_proxy_exposed_path]
        regex: /metrics
        action: keep
      - source_labels: [__meta_consul_proxy_exposed_path]
        target_label: __metrics_path__
`
	var example struct {
		ScrapeConfigs []struct {
			JobName         string            `yaml:"job_name"`
			ConsulSDConfigs []*SDConfig       `yaml:"consul_sd_configs"`
			RelabelConfigs  []*relabel.Config `yaml:"relabel_configs"`
		} `yaml:"scrape_configs"`
	}
	require.NoError(t, yaml.UnmarshalStrict([]byte(config), &example))
	require.Len(t, example.ScrapeConfigs, 1)
	job := example.ScrapeConfigs[0]
	require.Equal(t, "consul-exposed-metrics", job.JobName)
	require.Len(t, job.ConsulSDConfigs, 1)
	require.Equal(t, []string{"app-sidecar-proxy"}, job.ConsulSDConfigs[0].Services)
	require.NotEmpty(t, job.RelabelConfigs)
	for _, rule := range job.RelabelConfigs {
		require.NoError(t, rule.Validate(model.UTF8Validation))
	}
	for _, tc := range []struct{ name, serviceAddress, nodeAddress string }{
		{"service-address", "proxy-21000.example", "192.0.2.1"},
		{"node-fallback", "", "192.0.2.2"},
		{"service-ipv6", "2001:db8::21000", "192.0.2.3"},
		{"node-ipv6", "", "2001:db8::2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := []consul.ExposePath{
				{Path: "/metrics", ListenerPort: 21500, LocalPathPort: 9100},
				{Path: "/debug", ListenerPort: 21500, LocalPathPort: 9200},
				{Path: "/metrics", ListenerPort: 21500, LocalPathPort: 9200, Protocol: "http2"},
				{Path: "/custom", ListenerPort: 21600, LocalPathPort: 9300, Protocol: "custom"},
			}
			proxy := &consul.AgentServiceConnectProxyConfig{
				DestinationServiceName: "app", DestinationServiceID: "app-1",
				LocalServiceAddress: "127.0.0.1", LocalServicePort: 8080,
				Expose: consul.ExposeConfig{Paths: paths},
			}
			entry := &consul.ServiceEntry{
				Node:    &consul.Node{Node: "node", Address: tc.nodeAddress, Meta: map[string]string{"rack.name": "r1"}, TaggedAddresses: map[string]string{"lan": "192.0.2.9"}},
				Service: &consul.AgentService{Kind: consul.ServiceKindConnectProxy, ID: "proxy-1", Service: "app-sidecar-proxy", Address: tc.serviceAddress, Port: 21000, Namespace: "ns", Partition: "part", Tags: []string{"tag", "a", "b"}, Meta: map[string]string{"owner.name": "team", "enabled": "true"}, Proxy: proxy},
				Checks:  consul.HealthChecks{&consul.HealthCheck{Status: consul.HealthPassing}},
			}
			// Ordinary services and gateways must not become path targets even if they
			// happen to carry proxy data. Nil proxies and check-only exposure are safe.
			entries := []*consul.ServiceEntry{entry}
			for _, kind := range []consul.ServiceKind{"", consul.ServiceKindTerminatingGateway} {
				other := *entry
				service := *entry.Service
				service.Kind = kind
				other.Service = &service
				entries = append(entries, &other)
			}
			for _, p := range []*consul.AgentServiceConnectProxyConfig{nil, {Expose: consul.ExposeConfig{Checks: true}}} {
				other := *entry
				service := *entry.Service
				service.Proxy = p
				other.Service = &service
				entries = append(entries, &other)
			}
			stub, update := newExposedPathServer(t, entries)
			conf := *job.ConsulSDConfigs[0]
			conf.Server = strings.TrimPrefix(stub.URL, "http://")
			conf.ServiceTags = []string{"tag"}
			conf.HealthFilter = "Service.Meta.enabled == true"
			conf.RefreshInterval = model.Duration(10 * time.Millisecond)
			host := tc.serviceAddress
			if host == "" {
				host = tc.nodeAddress
			}
			base := model.LabelSet{
				model.AddressLabel:      model.LabelValue(net.JoinHostPort(host, "21500")),
				"__meta_consul_address": model.LabelValue(tc.nodeAddress), "__meta_consul_node": "node",
				"__meta_consul_namespace": "ns", "__meta_consul_partition": "part", "__meta_consul_tags": ",tag,a,b,",
				"__meta_consul_service_address": model.LabelValue(tc.serviceAddress), "__meta_consul_service_port": "21000", "__meta_consul_service_id": "proxy-1", "__meta_consul_health": "passing",
				"__meta_consul_metadata_rack_name": "r1", "__meta_consul_service_metadata_owner_name": "team", "__meta_consul_service_metadata_enabled": "true", "__meta_consul_tagged_address_lan": "192.0.2.9",
				"__meta_consul_service_kind": "connect-proxy", "__meta_consul_proxy_service": "app", "__meta_consul_proxy_service_id": "app-1", "__meta_consul_proxy_service_address": "127.0.0.1", "__meta_consul_proxy_service_port": "8080",
			}

			t.Run("exposed-paths", func(t *testing.T) {
				ch := runExposedPathDiscovery(t, &conf)
				group := receiveExposedPathGroup(t, ch)
				require.Equal(t, "app-sidecar-proxy", group.Source)
				require.Equal(t, model.LabelSet{serviceLabel: "app-sidecar-proxy", datacenterLabel: "test-dc"}, group.Labels)
				require.Len(t, group.Targets, len(paths), "only explicit connect-proxy paths produce targets")
				for i, path := range paths {
					expected := base.Clone()
					expected[model.AddressLabel] = model.LabelValue(net.JoinHostPort(host, strconv.Itoa(path.ListenerPort)))
					expected["__meta_consul_proxy_exposed_path"] = model.LabelValue(path.Path)
					expected["__meta_consul_proxy_exposed_path_port"] = model.LabelValue(strconv.Itoa(path.ListenerPort))
					expected["__meta_consul_proxy_exposed_path_local_port"] = model.LabelValue(strconv.Itoa(path.LocalPathPort))
					protocol := path.Protocol
					if protocol == "" {
						protocol = "http"
					}
					expected["__meta_consul_proxy_exposed_path_protocol"] = model.LabelValue(protocol)
					require.Equal(t, expected, group.Targets[i])
				}
				var scraped []labels.Labels
				for _, target := range group.Targets {
					values := make(map[string]string, len(target))
					for name, value := range target {
						values[string(name)] = string(value)
					}
					builder := labels.NewBuilder(labels.FromMap(values))
					if relabel.ProcessBuilder(builder, job.RelabelConfigs...) {
						scraped = append(scraped, builder.Labels())
					}
				}
				require.Len(t, scraped, 1, "the relabel rules keep only the HTTP metrics path")
				require.Equal(t, net.JoinHostPort(host, "21500"), scraped[0].Get(string(model.AddressLabel)))
				require.Equal(t, "/metrics", scraped[0].Get(string(model.MetricsPathLabel)))
				require.Equal(t, "http", scraped[0].Get("__meta_consul_proxy_exposed_path_protocol"))
				require.Empty(t, scraped[0].Get(string(model.SchemeLabel)), "Consul protocol must not become a scrape URL scheme")
				group.Targets[0]["mutation"] = "first-only"
				require.NotContains(t, group.Targets[1], model.LabelName("mutation"))

				withoutPaths := *entry
				service := *entry.Service
				proxyWithoutPaths := *proxy
				proxyWithoutPaths.Expose.Paths = nil
				service.Proxy = &proxyWithoutPaths
				withoutPaths.Service = &service
				update([]*consul.ServiceEntry{&withoutPaths})
				require.Empty(t, receiveExposedPathGroup(t, ch).Targets, "removing paths from a nonempty service update clears targets")
				update(nil)
				require.Empty(t, receiveExposedPathGroup(t, ch).Targets, "an empty service update clears targets")
			})

			for _, tc := range []struct {
				name string
				role Role
			}{
				{"default-role", ""},
				{"service-role", RoleService},
			} {
				t.Run(tc.name, func(t *testing.T) {
					update(entries)
					serviceConf := conf
					serviceConf.Role = tc.role
					ch := runExposedPathDiscovery(t, &serviceConf)
					group := receiveExposedPathGroup(t, ch)
					require.Equal(t, "app-sidecar-proxy", group.Source)
					require.Equal(t, model.LabelSet{serviceLabel: "app-sidecar-proxy", datacenterLabel: "test-dc"}, group.Labels)
					require.Len(t, group.Targets, len(entries))
					for i, entry := range entries {
						expected := base.Clone()
						expected[model.AddressLabel] = model.LabelValue(net.JoinHostPort(host, "21000"))
						if entry.Service.Kind == "" {
							delete(expected, "__meta_consul_service_kind")
						} else {
							expected["__meta_consul_service_kind"] = model.LabelValue(entry.Service.Kind)
						}
						if entry.Service.Kind != consul.ServiceKindConnectProxy || entry.Service.Proxy == nil {
							delete(expected, "__meta_consul_proxy_service")
							delete(expected, "__meta_consul_proxy_service_id")
							delete(expected, "__meta_consul_proxy_service_address")
							delete(expected, "__meta_consul_proxy_service_port")
						} else {
							expected["__meta_consul_proxy_service"] = model.LabelValue(entry.Service.Proxy.DestinationServiceName)
							expected["__meta_consul_proxy_service_id"] = model.LabelValue(entry.Service.Proxy.DestinationServiceID)
							expected["__meta_consul_proxy_service_address"] = model.LabelValue(entry.Service.Proxy.LocalServiceAddress)
							expected["__meta_consul_proxy_service_port"] = model.LabelValue(strconv.Itoa(entry.Service.Proxy.LocalServicePort))
						}
						require.Equal(t, expected, group.Targets[i])
					}
				})
			}
		})
	}
}

func newExposedPathServer(t *testing.T, entries []*consul.ServiceEntry) (*httptest.Server, func([]*consul.ServiceEntry)) {
	t.Helper()
	var mu sync.Mutex
	var response []byte
	var index uint64
	var agentRequests, catalogRequests, healthRequests int
	update := func(entries []*consul.ServiceEntry) {
		t.Helper()
		body, err := json.Marshal(entries)
		require.NoError(t, err)
		mu.Lock()
		response = body
		index++
		mu.Unlock()
	}
	update(entries)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		switch r.URL.Path {
		case "/v1/agent/self":
			mu.Lock()
			agentRequests++
			mu.Unlock()
			body = []byte(AgentAnswer)
		case "/v1/catalog/services":
			mu.Lock()
			catalogRequests++
			mu.Unlock()
			w.Header().Set("X-Consul-Index", "1")
			body = []byte(`{"app-sidecar-proxy":["tag"]}`)
		case "/v1/health/service/app-sidecar-proxy":
			if got := r.URL.Query().Get("tag"); got != "tag" {
				t.Errorf("unexpected Consul health tag: got %q, want tag", got)
			}
			if got := r.URL.Query().Get("filter"); got != "Service.Meta.enabled == true" {
				t.Errorf("unexpected Consul health filter: %q", got)
			}
			mu.Lock()
			healthRequests++
			body = response
			responseIndex := index
			mu.Unlock()
			w.Header().Set("X-Consul-Index", strconv.FormatUint(responseIndex, 10))
		default:
			t.Errorf("unexpected Consul request: %s", r.URL)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		if _, err := w.Write(body); err != nil && r.Context().Err() == nil {
			t.Errorf("writing Consul response: %v", err)
		}
	}))
	t.Cleanup(func() {
		stub.Close()
		mu.Lock()
		defer mu.Unlock()
		require.Positive(t, agentRequests)
		require.Positive(t, catalogRequests)
		require.Positive(t, healthRequests)
	})
	return stub, update
}

func runExposedPathDiscovery(t *testing.T, conf *SDConfig) <-chan []*targetgroup.Group {
	t.Helper()
	d := newDiscovery(t, conf)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	ch := make(chan []*targetgroup.Group)
	done := make(chan struct{})
	go func() {
		d.Run(ctx, ch)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for Consul discovery shutdown")
		}
	})
	return ch
}

func receiveExposedPathGroup(t *testing.T, ch <-chan []*targetgroup.Group) *targetgroup.Group {
	t.Helper()
	select {
	case groups := <-ch:
		require.Len(t, groups, 1)
		return groups[0]
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Consul discovery update")
		return nil
	}
}

func BenchmarkExposedPathSkippedServices(b *testing.B) {
	// Include HTTP decoding in both revisions while keeping the response identical.
	// Each response has 300 entries that cannot produce exposed-path targets.
	entries := make([]*consul.ServiceEntry, 0, 300)
	for range 100 {
		for _, service := range []*consul.AgentService{
			{ID: "ordinary", Service: "app", Port: 8080},
			{ID: "nil-proxy", Kind: consul.ServiceKindConnectProxy, Service: "app-sidecar-proxy", Port: 21000},
			{ID: "empty-paths", Kind: consul.ServiceKindConnectProxy, Service: "app-sidecar-proxy", Port: 21000, Proxy: &consul.AgentServiceConnectProxyConfig{}},
		} {
			service.Tags = []string{"metrics", "production"}
			service.Meta = map[string]string{"owner.name": "team", "environment": "production"}
			entries = append(entries, &consul.ServiceEntry{
				Node:    &consul.Node{Node: "node", Address: "192.0.2.1", Meta: map[string]string{"rack.name": "rack1"}, TaggedAddresses: map[string]string{"lan": "192.0.2.1"}},
				Service: service,
				Checks:  consul.HealthChecks{&consul.HealthCheck{Status: consul.HealthPassing}},
			})
		}
	}
	response, err := json.Marshal(entries)
	require.NoError(b, err)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/health/service/app-sidecar-proxy" {
			b.Errorf("unexpected Consul request: %s", r.URL)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		w.Header().Set("X-Consul-Index", "1")
		if _, err := w.Write(response); err != nil {
			b.Errorf("writing Consul response: %v", err)
		}
	}))
	b.Cleanup(stub.Close)
	httpClient := &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone(), Timeout: 5 * time.Second}
	client, err := consul.NewClient(&consul.Config{Address: stub.URL, HttpClient: httpClient})
	require.NoError(b, err)
	b.Cleanup(httpClient.CloseIdleConnections)
	var conf SDConfig
	require.NoError(b, yaml.UnmarshalStrict([]byte("role: service_exposed_paths"), &conf))
	srv := &consulService{
		name: "app-sidecar-proxy", discovery: &Discovery{role: conf.Role}, tagSeparator: ",",
		logger:             promslog.NewNopLogger(),
		rpcFailuresCount:   prometheus.NewCounter(prometheus.CounterOpts{Name: "benchmark_consul_rpc_failures"}),
		serviceRPCDuration: prometheus.NewHistogram(prometheus.HistogramOpts{Name: "benchmark_consul_rpc_duration_seconds"}),
	}
	health := client.Health()
	ch := make(chan []*targetgroup.Group, 1)
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	b.ReportAllocs()
	for b.Loop() {
		var lastIndex uint64
		srv.watch(ctx, ch, health, &lastIndex)
		select {
		case groups := <-ch:
			if len(groups) != 1 || len(groups[0].Targets) != 0 || lastIndex != 1 {
				b.Fatalf("unexpected discovery update: index=%d, groups=%+v", lastIndex, groups)
			}
		default:
			b.Fatal("Consul watch did not emit a clearing update")
		}
	}
}
