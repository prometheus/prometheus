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

package tracing

import (
	"context"
	"testing"

	config_util "github.com/prometheus/common/config"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/prometheus/prometheus/config"
)

func TestBuildResource(t *testing.T) {
	attrMap := func(res *resource.Resource) map[string]string {
		m := make(map[string]string)
		for _, kv := range res.Attributes() {
			m[string(kv.Key)] = kv.Value.AsString()
		}
		return m
	}

	t.Run("defaults", func(t *testing.T) {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
		t.Setenv("OTEL_SERVICE_NAME", "")
		res, err := buildResource(context.Background())
		require.NoError(t, err)
		got := attrMap(res)
		require.Equal(t, "prometheus", got["service.name"])
		require.Contains(t, got, "telemetry.sdk.name")
		require.NotContains(t, got, "service.instance.id")
	})

	t.Run("env overrides built-ins", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "prometheus-team-a")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=replica-1,team=observability")
		res, err := buildResource(context.Background())
		require.NoError(t, err)
		got := attrMap(res)
		require.Equal(t, "prometheus-team-a", got["service.name"])
		require.Equal(t, "replica-1", got["service.instance.id"])
		require.Equal(t, "observability", got["team"])
		// Built-in attributes not overridden are preserved.
		require.Contains(t, got, "telemetry.sdk.name")
	})

	t.Run("OTEL_SERVICE_NAME takes precedence over OTEL_RESOURCE_ATTRIBUTES", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "from-service-name")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=from-attributes")
		res, err := buildResource(context.Background())
		require.NoError(t, err)
		require.Equal(t, "from-service-name", attrMap(res)["service.name"])
	})

	t.Run("empty env keeps the built-in default", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "  ")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
		res, err := buildResource(context.Background())
		require.NoError(t, err)
		require.Equal(t, "prometheus", attrMap(res)["service.name"])
	})

	t.Run("invalid entries are dropped, valid ones kept", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=replica-1,bogus")
		res, err := buildResource(context.Background())
		require.ErrorIs(t, err, resource.ErrPartialResource)
		got := attrMap(res)
		require.Equal(t, "prometheus", got["service.name"])
		require.Equal(t, "replica-1", got["service.instance.id"])
	})

	t.Run("empty service.name in OTEL_RESOURCE_ATTRIBUTES keeps the built-in default", func(t *testing.T) {
		t.Setenv("OTEL_SERVICE_NAME", "")
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.name=,service.instance.id=replica-1")
		res, err := buildResource(context.Background())
		require.NoError(t, err)
		got := attrMap(res)
		require.Equal(t, "prometheus", got["service.name"])
		require.Equal(t, "replica-1", got["service.instance.id"])
	})
}

func TestInstallingTracerProviderWithInvalidResourceAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.instance.id=replica-1,bogus")
	m := NewManager(promslog.NewNopLogger())
	cfg := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:1234",
			ClientType: config.TracingClientGRPC,
		},
	}

	// Invalid entries must not prevent the tracer provider from installing.
	require.NoError(t, m.ApplyConfig(&cfg))
}

func TestInstallingNewTracerProvider(t *testing.T) {
	tpBefore := otel.GetTracerProvider()

	m := NewManager(promslog.NewNopLogger())
	cfg := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:1234",
			ClientType: config.TracingClientGRPC,
		},
	}

	require.NoError(t, m.ApplyConfig(&cfg))
	require.NotEqual(t, tpBefore, otel.GetTracerProvider())
}

func TestReinstallingTracerProvider(t *testing.T) {
	m := NewManager(promslog.NewNopLogger())
	cfg := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:1234",
			ClientType: config.TracingClientGRPC,
			Headers:    map[string]string{"foo": "bar"},
		},
	}

	require.NoError(t, m.ApplyConfig(&cfg))
	tpFirstConfig := otel.GetTracerProvider()

	// Trying to apply the same config should not reinstall provider.
	require.NoError(t, m.ApplyConfig(&cfg))
	require.Equal(t, tpFirstConfig, otel.GetTracerProvider())

	cfg2 := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:1234",
			ClientType: config.TracingClientHTTP,
			Headers:    map[string]string{"bar": "foo"},
		},
	}

	require.NoError(t, m.ApplyConfig(&cfg2))
	require.NotEqual(t, tpFirstConfig, otel.GetTracerProvider())
	tpSecondConfig := otel.GetTracerProvider()

	// Setting previously unset option should reinstall provider.
	cfg2.TracingConfig.Compression = "gzip"
	require.NoError(t, m.ApplyConfig(&cfg2))
	require.NotEqual(t, tpSecondConfig, otel.GetTracerProvider())
}

func TestReinstallingTracerProviderWithTLS(t *testing.T) {
	m := NewManager(promslog.NewNopLogger())
	cfg := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:1234",
			ClientType: config.TracingClientGRPC,
			TLSConfig: config_util.TLSConfig{
				CAFile: "testdata/ca.cer",
			},
		},
	}

	require.NoError(t, m.ApplyConfig(&cfg))
	tpFirstConfig := otel.GetTracerProvider()

	// Trying to apply the same config with TLS should reinstall provider.
	require.NoError(t, m.ApplyConfig(&cfg))
	require.NotEqual(t, tpFirstConfig, otel.GetTracerProvider())
}

func TestUninstallingTracerProvider(t *testing.T) {
	m := NewManager(promslog.NewNopLogger())
	cfg := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:1234",
			ClientType: config.TracingClientGRPC,
		},
	}

	require.NoError(t, m.ApplyConfig(&cfg))
	require.NotEqual(t, noop.NewTracerProvider(), otel.GetTracerProvider())

	// Uninstall by passing empty config.
	cfg2 := config.Config{
		TracingConfig: config.TracingConfig{},
	}

	require.NoError(t, m.ApplyConfig(&cfg2))
	// Make sure we get a no-op tracer provider after uninstallation.
	require.Equal(t, noop.NewTracerProvider(), otel.GetTracerProvider())
}

func TestInstallingTracerProviderHTTPInsecure(t *testing.T) {
	m := NewManager(promslog.NewNopLogger())
	cfg := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:4318",
			ClientType: config.TracingClientHTTP,
			Insecure:   true,
		},
	}
	require.NoError(t, m.ApplyConfig(&cfg))
}

func TestTracerProviderShutdown(t *testing.T) {
	m := NewManager(promslog.NewNopLogger())
	cfg := config.Config{
		TracingConfig: config.TracingConfig{
			Endpoint:   "localhost:1234",
			ClientType: config.TracingClientGRPC,
		},
	}

	require.NoError(t, m.ApplyConfig(&cfg))
	m.Stop()

	// Check if we closed the done channel.
	_, ok := <-m.done
	require.False(t, ok)
}
