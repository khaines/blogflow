package otel

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// spanAttributeDenylist names span attribute keys that never leave the
// process. It holds two classes of key:
//
//   - Reader-entered values. otelhttp (contrib v0.73+) records url.query on
//     server spans and url.full on client spans, and BlogFlow's search terms and
//     other reader-entered query values must not reach a trace backend; see
//     docs/engineering/design/001-full-text-search.md §7.3.
//   - Visitor addresses. otelhttp records client.address on server spans (a
//     visitor can send it in X-Forwarded-For) and network.peer.address and
//     network.peer.port from the connection (issue #394). An IP address is
//     normally personal data, and the trace backend is often another company, so
//     it is not exported. The access log keeps the resolved address instead.
//
// user_agent.original is deliberately not listed: the user agent stays on the
// span (docs/deployment-guide.md "Visitor data in logs and traces").
//
// Keys are dropped, not replaced with a placeholder. The suppression is always on
// and has no configuration switch.
var spanAttributeDenylist = map[attribute.Key]struct{}{
	"url.query": {},
	"url.full":  {},

	"client.address":       {},
	"network.peer.address": {},
	"network.peer.port":    {},
}

// redactingExporter wraps a SpanExporter and drops denylisted attributes from
// every span before export (design 001 §7.3). The attributes still exist in
// memory, where in-process samplers and span processors can see them. The
// denylist filters span attributes only: span events (names and attributes),
// links and status text are not filtered.
type redactingExporter struct {
	inner sdktrace.SpanExporter
}

func (e *redactingExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, s := range spans {
		out[i] = &redactedSpan{ReadOnlySpan: s}
	}
	return e.inner.ExportSpans(ctx, out)
}

func (e *redactingExporter) Shutdown(ctx context.Context) error {
	return e.inner.Shutdown(ctx)
}

// ForceFlush passes through to the wrapped exporter when it supports flushing.
func (e *redactingExporter) ForceFlush(ctx context.Context) error {
	if f, ok := e.inner.(interface{ ForceFlush(context.Context) error }); ok {
		return f.ForceFlush(ctx)
	}
	return nil
}

// redactedSpan embeds the real span and overrides Attributes() to drop the
// denylisted keys. Events, links and everything else pass through unchanged.
type redactedSpan struct {
	sdktrace.ReadOnlySpan
}

func (s *redactedSpan) Attributes() []attribute.KeyValue {
	attrs := s.ReadOnlySpan.Attributes()
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, kv := range attrs {
		if _, drop := spanAttributeDenylist[kv.Key]; drop {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// newTracerProvider builds the tracer provider with the redacting exporter in
// front of exp. Every exporter path goes through it.
func newTracerProvider(res *resource.Resource, exp sdktrace.SpanExporter) *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(&redactingExporter{inner: exp}),
		sdktrace.WithResource(res),
	)
}

// NewTracerProviderForTest exposes newTracerProvider so that tests in other
// packages can exercise the production redaction path over an in-memory
// exporter. It does not set the global provider. Test-only; the caller owns
// Shutdown.
func NewTracerProviderForTest(res *resource.Resource, exp sdktrace.SpanExporter) *sdktrace.TracerProvider {
	return newTracerProvider(res, exp)
}
