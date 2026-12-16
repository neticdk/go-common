package telemetry

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestConfigureTelemetryTracesExporterNone(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")

	shutdown, err := ConfigureTelemetry(0, "test", WithoutMetricsServer())
	require.NoError(t, err)
	assert.NoError(t, shutdown(context.Background()))

	_, isSDK := otel.GetTracerProvider().(*trace.TracerProvider)
	assert.False(t, isSDK, "tracer provider should stay the no-op default")
}

func TestNewWithPrometheusRegistry(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	ctx := context.Background()
	reg := promclient.NewRegistry()

	tel, err := New(ctx, WithServiceName("test-service"), WithPrometheusRegistry(reg, reg))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tel.Shutdown(ctx)) })

	counter, err := tel.MeterProvider.Meter("test").Int64Counter("requests")
	require.NoError(t, err)
	counter.Add(ctx, 3)

	families, err := reg.Gather()
	require.NoError(t, err)
	names := map[string]bool{}
	for _, f := range families {
		names[f.GetName()] = true
	}
	assert.True(t, names["requests_total"], "the registry holds the OpenTelemetry metric, got %v", names)

	rec := httptest.NewRecorder()
	tel.MetricsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Regexp(t, `(?m)^requests_total\{.*\} 3$`, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `service_name="test-service"`, "metrics carry the service resource")
	assert.Contains(t, rec.Body.String(), `telemetry_sdk_language="go"`, "metrics keep the SDK attributes")
}

func TestNewWithoutScopeInfo(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	ctx := context.Background()

	tests := []struct {
		name      string
		opts      []Option
		wantScope bool
	}{
		{name: "default", wantScope: true},
		{name: "without scope info", opts: []Option{WithoutScopeInfo()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := promclient.NewRegistry()
			tel, err := New(ctx, append([]Option{WithPrometheusRegistry(reg, reg)}, tt.opts...)...)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, tel.Shutdown(ctx)) })

			counter, err := tel.MeterProvider.Meter("test").Int64Counter("requests")
			require.NoError(t, err)
			counter.Add(ctx, 1)

			rec := httptest.NewRecorder()
			tel.MetricsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			assert.Regexp(t, `(?m)^requests_total`, rec.Body.String())
			assert.Equal(t, tt.wantScope, strings.Contains(rec.Body.String(), "otel_scope_name="), rec.Body.String())
		})
	}
}

func TestNewMetricsServer(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	ctx := context.Background()
	addr := freeAddr(t)

	tel, err := New(ctx, WithServiceName("test-service"), WithMetricsAddr(addr), WithPrometheusRegistry(promclient.NewRegistry(), promclient.NewRegistry()))
	require.NoError(t, err)

	resp, err := http.Get(fmt.Sprintf("http://%s/metrics", addr)) //nolint:noctx // test request
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	require.NoError(t, tel.Shutdown(ctx))
	assert.NoError(t, tel.Shutdown(ctx), "a second shutdown returns the first result")

	_, err = http.Get(fmt.Sprintf("http://%s/metrics", addr)) //nolint:noctx // test request
	assert.Error(t, err, "the server stops on shutdown")
}

func TestMetricsAddressInUse(t *testing.T) {
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	busy, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = busy.Close() })
	port := busy.Addr().(*net.TCPAddr).Port

	tests := []struct {
		name    string
		start   func() (func(context.Context) error, error)
		wantErr bool
	}{
		{
			name: "New returns the error",
			start: func() (func(context.Context) error, error) {
				tel, err := New(context.Background(), WithMetricsAddr(fmt.Sprintf(":%d", port)), WithPrometheusRegistry(promclient.NewRegistry(), nil))
				if err != nil {
					return nil, err
				}
				return tel.Shutdown, nil
			},
			wantErr: true,
		},
		{
			name: "ConfigureTelemetry logs it and keeps running",
			start: func() (func(context.Context) error, error) {
				return ConfigureTelemetry(port, "test", WithPrometheusRegistry(promclient.NewRegistry(), nil))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shutdown, err := tt.start()
			if tt.wantErr {
				require.Error(t, err)
				assert.True(t, strings.Contains(err.Error(), "starting metrics server"), err.Error())
				return
			}
			require.NoError(t, err)
			assert.NoError(t, shutdown(context.Background()))
		})
	}
}

func TestNewTraces(t *testing.T) {
	ctx := context.Background()
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })

	tel, err := New(ctx, WithServiceName("test-service"), WithPrometheusRegistry(promclient.NewRegistry(), nil))
	require.NoError(t, err)

	_, isSDK := tel.TracerProvider.(*trace.TracerProvider)
	assert.True(t, isSDK)
	assert.NotNil(t, tel.Propagator)
	assert.Contains(t, tel.Resource.String(), "service.name=test-service")

	assert.NoError(t, tel.Shutdown(ctx))
}

// freeAddr returns a local address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}
