package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/neticdk/go-common/pkg/log"
	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.20.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// config holds the configuration for telemetry.
type config struct {
	serviceName string
	metricsAddr string
	startServer bool
	envConfig   bool
	registerer  promclient.Registerer
	gatherer    promclient.Gatherer
	noScopeInfo bool
	// logListenErrors keeps the metrics server's listen errors out of the
	// returned error, as ConfigureTelemetry has always done.
	logListenErrors bool
}

// Option is a functional option for configuring telemetry.
type Option func(*config)

// WithoutMetricsServer disables the startup of the metrics server.
func WithoutMetricsServer() Option {
	return func(c *config) {
		c.startServer = false
	}
}

// WithEnvConfig allows for OTLP trace client configuration via environment variables, overriding the default insecure gRPC connection.
func WithEnvConfig() Option {
	return func(c *config) {
		c.envConfig = true
	}
}

// WithServiceName sets the service.name resource attribute of all telemetry.
func WithServiceName(name string) Option {
	return func(c *config) {
		c.serviceName = name
	}
}

// WithMetricsAddr makes New serve metrics on /metrics at the given address, such as ":9090". Without it, New starts no metrics server; the handler
// is still available as Telemetry.MetricsHandler.
func WithMetricsAddr(addr string) Option {
	return func(c *config) {
		c.metricsAddr = addr
	}
}

// WithPrometheusRegistry registers the Prometheus exporter with reg instead of the default registerer, and serves metrics from gatherer instead of
// the default gatherer. Use it to add the metrics to a registry that another component already serves, usually together with WithoutMetricsServer.
// A prometheus.Registry is both, so it is typically passed twice.
func WithPrometheusRegistry(reg promclient.Registerer, gatherer promclient.Gatherer) Option {
	return func(c *config) {
		c.registerer = reg
		c.gatherer = gatherer
	}
}

// WithoutScopeInfo leaves the otel_scope_name, otel_scope_version and otel_scope_schema_url labels out of the Prometheus metrics. Use it when
// alerts or recording rules keep every label of a series and the labels would end up in their output.
func WithoutScopeInfo() Option {
	return func(c *config) {
		c.noScopeInfo = true
	}
}

// Telemetry holds the providers New configured. They are also set as the OpenTelemetry globals.
type Telemetry struct {
	// TracerProvider is a no-op provider when traces are disabled.
	TracerProvider trace.TracerProvider
	MeterProvider  metric.MeterProvider
	// Propagator is nil when traces are disabled, and the global propagator is then left unchanged.
	Propagator propagation.TextMapPropagator
	// Resource describes the service in every signal.
	Resource *resource.Resource
	// MetricsHandler serves the metrics in the Prometheus exposition format.
	MetricsHandler http.Handler

	shutdownFuncs []func(context.Context) error
	shutdownOnce  sync.Once
	shutdownErr   error
}

// Shutdown stops the metrics server and flushes and stops every provider. It is safe to call more than once; later calls return the result of the
// first.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	t.shutdownOnce.Do(func() {
		var errs []error
		// Stop in reverse order of creation, so the metrics server stops before the provider it serves.
		for _, shutdown := range slices.Backward(t.shutdownFuncs) {
			errs = append(errs, shutdown(ctx))
		}
		t.shutdownErr = errors.Join(errs...)
	})
	return t.shutdownErr
}

// ConfigureTelemetry will configure OpenTelemetry to expose metrics and traces using Prometheus export for metrics and OTEL grpc exporter for traces. The
// given port is the port to expose metrics, the given serviceName is the OTEL service name attribute associated with all traces. The function will return
// a shutdown function that can be called when shutting down the process. Setting OTEL_TRACES_EXPORTER=none disables traces and keeps metrics.
//
// ConfigureTelemetry only logs an error from the metrics server, so the process keeps running without it. Use New to get such errors returned.
func ConfigureTelemetry(metricsPort int, serviceName string, opts ...Option) (func(context.Context) error, error) {
	opts = append([]Option{
		WithServiceName(serviceName),
		WithMetricsAddr(fmt.Sprintf(":%d", metricsPort)),
		func(c *config) { c.logListenErrors = true },
	}, opts...)

	t, err := New(context.Background(), opts...)
	if err != nil {
		return nil, err
	}
	return t.Shutdown, nil
}

// New configures OpenTelemetry metrics, exported in the Prometheus format, and traces, exported with OTLP over gRPC, and sets the providers as the
// OpenTelemetry globals. Metrics and traces share one resource. Setting OTEL_TRACES_EXPORTER=none disables traces and keeps metrics.
//
// Call Telemetry.Shutdown when the process stops. If New fails, it stops whatever it had started before returning the error.
func New(ctx context.Context, opts ...Option) (*Telemetry, error) {
	cfg := &config{
		startServer: true,
	}
	for _, opt := range opts {
		opt(cfg)
	}

	t := &Telemetry{}
	if err := t.setup(ctx, cfg); err != nil {
		return nil, errors.Join(err, t.Shutdown(ctx))
	}
	return t, nil
}

func (t *Telemetry) setup(ctx context.Context, cfg *config) error {
	logger := slog.Default()

	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(
			semconv.ServiceName(cfg.serviceName),
		),
	)
	if err != nil {
		return fmt.Errorf("creating resource: %w", err)
	}
	t.Resource = res

	if err := t.setupMetrics(ctx, cfg, logger); err != nil {
		return err
	}

	// The global tracer provider stays a no-op, so spans are never recorded or exported.
	if os.Getenv("OTEL_TRACES_EXPORTER") == "none" {
		t.TracerProvider = noop.NewTracerProvider()
		return nil
	}

	tOpts := []otlptracegrpc.Option{}
	if !cfg.envConfig {
		tOpts = append(tOpts, otlptracegrpc.WithInsecure())
	}
	traceExporter, err := otlptracegrpc.New(ctx, tOpts...)
	if err != nil {
		return fmt.Errorf("creating trace exporter: %w", err)
	}

	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(traceExporter),
	)
	t.shutdownFuncs = append(t.shutdownFuncs, tracerProvider.Shutdown)
	t.TracerProvider = tracerProvider
	t.Propagator = propagation.TraceContext{}
	otel.SetTracerProvider(tracerProvider)
	otel.SetTextMapPropagator(t.Propagator)

	return nil
}

func (t *Telemetry) setupMetrics(ctx context.Context, cfg *config, logger *slog.Logger) error {
	var pOpts []prometheus.Option
	if cfg.registerer != nil {
		pOpts = append(pOpts, prometheus.WithRegisterer(cfg.registerer))
	}
	if cfg.noScopeInfo {
		pOpts = append(pOpts, prometheus.WithoutScopeInfo())
	}
	exporter, err := prometheus.New(pOpts...)
	if err != nil {
		return fmt.Errorf("creating prometheus exporter: %w", err)
	}

	meterProvider := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(exporter),
		sdkmetric.WithResource(t.Resource),
	)
	t.shutdownFuncs = append(t.shutdownFuncs, meterProvider.Shutdown)
	t.MeterProvider = meterProvider
	otel.SetMeterProvider(meterProvider)

	t.MetricsHandler = promhttp.Handler()
	if cfg.gatherer != nil {
		t.MetricsHandler = promhttp.HandlerFor(cfg.gatherer, promhttp.HandlerOpts{})
	}

	if !cfg.startServer || cfg.metricsAddr == "" {
		return nil
	}

	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.metricsAddr)
	if err != nil {
		if cfg.logListenErrors {
			logger.ErrorContext(ctx, "metrics listener failed", log.Error(err))
			return nil
		}
		return fmt.Errorf("starting metrics server: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", t.MetricsHandler)
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 3 * time.Second,
	}
	t.shutdownFuncs = append(t.shutdownFuncs, server.Shutdown)

	go func() {
		logger.InfoContext(ctx, "starting metrics server", slog.String("addr", listener.Addr().String()))
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.ErrorContext(ctx, "metrics server failed", log.Error(err))
		}
	}()

	return nil
}
