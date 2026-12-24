// Package otel provides OpenTelemetry initialization and slog integration
// for BlogFlow. Tracing and metrics are opt-in: when OTEL_TRACES_EXPORTER
// and OTEL_METRICS_EXPORTER are unset or empty, Init returns a no-op
// shutdown with zero overhead.
package otel

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	prometheusbridge "go.opentelemetry.io/contrib/bridges/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	// Must match the semconv version imported by go.opentelemetry.io/otel/sdk/resource; a mismatch makes resource.Merge fail.
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
)

// Init configures the global OpenTelemetry tracer and meter providers.
//
// Tracing is enabled when OTEL_TRACES_EXPORTER is set (e.g. "otlp").
// Metrics bridging is enabled when OTEL_METRICS_EXPORTER is set (e.g. "otlp").
//
// When metrics are enabled, a Prometheus bridge translates existing Prometheus
// metrics (registered with the default gatherer) into OTel OTLP export. This
// provides dual-export: Prometheus scraping via /metrics continues to work,
// and OTel-compatible backends receive the same metrics via OTLP.
//
// The returned shutdown function flushes and releases all enabled providers.
func Init(ctx context.Context, serviceName, version string, logger *slog.Logger) (shutdown func(context.Context) error, err error) {
	noop := func(context.Context) error { return nil }

	res, err := buildResource(serviceName, version)
	if err != nil {
		return noop, err
	}

	var shutdowns []func(context.Context) error

	proto := strings.TrimSpace(strings.ToLower(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")))

	// --- Tracing ---
	if exp := os.Getenv("OTEL_TRACES_EXPORTER"); exp != "" {
		tp, tErr := initTracing(ctx, res, proto)
		if tErr != nil {
			return noop, tErr
		}
		shutdowns = append(shutdowns, tp.Shutdown)
		if logger != nil {
			logger.Info("otel: tracing enabled", "exporter", exp, "protocol", proto, "service", serviceName)
		}
	} else if logger != nil {
		logger.Debug("otel: tracing disabled (OTEL_TRACES_EXPORTER not set)")
	}

	// --- Metrics ---
	if exp := os.Getenv("OTEL_METRICS_EXPORTER"); exp != "" {
		mp, mErr := initMetrics(ctx, res, proto)
		if mErr != nil {
			_ = runShutdowns(ctx, shutdowns)
			return noop, mErr
		}
		shutdowns = append(shutdowns, mp.Shutdown)
		if logger != nil {
			logger.Info("otel: metrics bridge enabled", "exporter", exp, "protocol", proto, "service", serviceName)
		}
	} else if logger != nil {
		logger.Debug("otel: metrics bridge disabled (OTEL_METRICS_EXPORTER not set)")
	}

	if len(shutdowns) == 0 {
		return noop, nil
	}

	return func(ctx context.Context) error {
		return runShutdowns(ctx, shutdowns)
	}, nil
}

func buildResource(serviceName, version string) (*resource.Resource, error) {
	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			semconv.SchemaURL,
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(version),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("otel: create resource: %w", err)
	}
	return res, nil
}

func initTracing(ctx context.Context, res *resource.Resource, proto string) (*sdktrace.TracerProvider, error) {
	var (
		exp sdktrace.SpanExporter
		err error
	)
	switch proto {
	case "grpc":
		exp, err = otlptracegrpc.New(ctx)
	case "http/protobuf", "":
		exp, err = otlptracehttp.New(ctx)
	default:
		return nil, fmt.Errorf("otel: unsupported OTLP protocol %q (expected \"grpc\" or \"http/protobuf\")", proto)
	}
	if err != nil {
		return nil, fmt.Errorf("otel: create OTLP trace exporter: %w", err)
	}

	// Both exporter branches must reach this call: newTracerProvider applies the export denylist (design 001 §7.3).
	tp := newTracerProvider(res, exp)

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(Propagator())

	return tp, nil
}

// Propagator returns the text-map propagator BlogFlow registers when tracing is
// enabled: W3C trace context and OTel baggage, and nothing else.
//
// It is the one place the header names come from. In
// propagation.TextMapPropagator, Fields() lists the headers a propagator writes;
// for W3C trace context and baggage those are exactly the headers it reads too,
// so deleting them from a request removes everything this propagator could
// extract. A propagator that reads more than it writes (B3, for example) needs its
// extra header names added to the server's own list by hand.
//
// The server builds its deletion list from this function (see
// internal/server/inboundtrust.go), so a name added here reaches both the
// extraction and the deletion.
func Propagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}

func initMetrics(ctx context.Context, res *resource.Resource, proto string) (*metric.MeterProvider, error) {
	var (
		exp metric.Exporter
		err error
	)
	switch proto {
	case "grpc":
		exp, err = otlpmetricgrpc.New(ctx)
	case "http/protobuf", "":
		exp, err = otlpmetrichttp.New(ctx)
	default:
		return nil, fmt.Errorf("otel: unsupported OTLP protocol %q (expected \"grpc\" or \"http/protobuf\")", proto)
	}
	if err != nil {
		return nil, fmt.Errorf("otel: create OTLP metric exporter: %w", err)
	}

	// Bridge existing Prometheus metrics into OTel via the default gatherer.
	bridge := prometheusbridge.NewMetricProducer()

	reader := metric.NewPeriodicReader(exp,
		metric.WithInterval(30*time.Second),
		metric.WithProducer(bridge),
	)

	mp := metric.NewMeterProvider(
		metric.WithResource(res),
		metric.WithReader(reader),
	)

	otel.SetMeterProvider(mp)

	return mp, nil
}

// runShutdowns calls each function in reverse order (LIFO) so the
// last-initialised provider is shut down first, matching the OTel SDK's
// recommended teardown sequence.
func runShutdowns(ctx context.Context, fns []func(context.Context) error) error {
	var first error
	for i := len(fns) - 1; i >= 0; i-- {
		if err := fns[i](ctx); err != nil && first == nil {
			first = err
		}
	}
	return first
}
