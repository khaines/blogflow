package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// newTrustServer builds a server with the given trusted-proxy CIDRs and
// route options.
func newTrustServer(t *testing.T, trustedProxyCIDRs []string, opts RouteOptions) *Server {
	t.Helper()
	cfg := defaultTestConfig()
	cfg.Server.TrustedProxyCIDRs = trustedProxyCIDRs
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(opts)
	return s
}

// --- trust predicate -------------------------------------------------------

func TestIsTrustedPeer(t *testing.T) {
	tests := []struct {
		name         string
		trustedCIDRs []string
		remoteAddr   string
		xff          string
		want         bool
	}{
		{
			name:       "no trusted proxies, public peer",
			remoteAddr: "203.0.113.5:4321",
			want:       false,
		},
		{
			name:       "no trusted proxies, loopback peer",
			remoteAddr: "127.0.0.1:4321",
			want:       false,
		},
		{
			name:         "peer inside trusted CIDR",
			trustedCIDRs: []string{"10.0.0.0/8"},
			remoteAddr:   "10.1.2.3:5678",
			want:         true,
		},
		{
			name:         "peer outside trusted CIDR",
			trustedCIDRs: []string{"10.0.0.0/8"},
			remoteAddr:   "203.0.113.5:5678",
			want:         false,
		},
		{
			name:         "forwarded header does not grant trust",
			trustedCIDRs: []string{"10.0.0.0/8"},
			remoteAddr:   "203.0.113.5:5678",
			xff:          "10.0.0.1",
			want:         false,
		},
		{
			name:         "bare trusted IP matches peer port",
			trustedCIDRs: []string{"127.0.0.1"},
			remoteAddr:   "127.0.0.1:8080",
			want:         true,
		},
		{
			name:         "IPv6 trusted CIDR",
			trustedCIDRs: []string{"::1/128"},
			remoteAddr:   "[::1]:8080",
			want:         true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newRequestIDTestServer(t, tt.trustedCIDRs...)
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				req.Header.Set("X-Forwarded-For", tt.xff)
			}
			if got := s.isTrustedPeer(req); got != tt.want {
				t.Errorf("isTrustedPeer() = %v, want %v", got, tt.want)
			}
			if got := s.isPublicEndpoint(req); got == tt.want {
				t.Errorf("isPublicEndpoint() = %v, want %v", got, !tt.want)
			}
		})
	}
}

func TestIsTrustedPeer_NilResolver(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	if s.isTrustedPeer(req) {
		t.Fatal("server without a resolver must not trust any peer")
	}
}

// --- header scrubbing ------------------------------------------------------

// traceHeaderEcho returns a handler that records the headers it receives.
func traceHeaderEcho(seen *http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		*seen = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}
}

func TestInboundTrustMiddleware_UntrustedPeerStripsTraceHeaders(t *testing.T) {
	var seen http.Header
	opts := testRouteOptions()
	opts.HomeHandler = traceHeaderEcho(&seen)
	s := newTrustServer(t, nil, opts)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set(traceParentHeader, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req.Header.Set(traceStateHeader, "vendor=secret")
	req.Header.Set(baggageHeader, "tenant=attacker")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Code; got != http.StatusOK {
		t.Fatalf("status = %d, want %d", got, http.StatusOK)
	}
	for _, h := range inboundTraceHeaders {
		if got := seen.Get(h); got != "" {
			t.Errorf("untrusted peer: handler still saw %s = %q", h, got)
		}
	}
}

func TestInboundTrustMiddleware_TrustedPeerKeepsTraceHeaders(t *testing.T) {
	var seen http.Header
	opts := testRouteOptions()
	opts.HomeHandler = traceHeaderEcho(&seen)
	s := newTrustServer(t, []string{"10.0.0.0/8"}, opts)

	parent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set(traceParentHeader, parent)
	req.Header.Set(traceStateHeader, "vendor=value")
	req.Header.Set(baggageHeader, "tenant=acme")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Code; got != http.StatusOK {
		t.Fatalf("status = %d, want %d", got, http.StatusOK)
	}
	if got := seen.Get(traceParentHeader); got != parent {
		t.Errorf("trusted peer: traceparent = %q, want %q", got, parent)
	}
	if got := seen.Get(traceStateHeader); got != "vendor=value" {
		t.Errorf("trusted peer: tracestate = %q, want %q", got, "vendor=value")
	}
	if got := seen.Get(baggageHeader); got != "tenant=acme" {
		t.Errorf("trusted peer: baggage = %q, want %q", got, "tenant=acme")
	}
}

// --- end-to-end span parentage --------------------------------------------

// setupSpanRecorder installs a recording global tracer provider and the W3C
// trace-context + baggage propagators (what internal/otel installs when
// tracing is enabled) for the duration of the test.
func setupSpanRecorder(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = tp.Shutdown(context.Background())
	})
	return exp
}

const (
	attackerTraceIDHex  = "4bf92f3577b34da6a3ce929d0e0e4736"
	attackerParentSpan  = "00f067aa0ba902b7"
	attackerTraceparent = "00-" + attackerTraceIDHex + "-" + attackerParentSpan + "-01"
)

// serverSpan returns the span recorded for the BlogFlow server operation,
// ignoring any spans created by the handler itself.
func serverSpan(t *testing.T, exp *tracetest.InMemoryExporter) tracetest.SpanStub {
	t.Helper()
	spans := exp.GetSpans()
	if len(spans) == 0 {
		t.Fatal("no spans recorded")
	}
	var found *tracetest.SpanStub
	for i := range spans {
		if spans[i].SpanContext.IsValid() {
			found = &spans[i]
		}
	}
	if found == nil {
		t.Fatal("no valid server span recorded")
	}
	return *found
}

func TestTraceContext_UntrustedPeerStartsNewRootSpan(t *testing.T) {
	exp := setupSpanRecorder(t)

	var baggageLen int
	opts := testRouteOptions()
	opts.HomeHandler = func(w http.ResponseWriter, r *http.Request) {
		baggageLen = baggage.FromContext(r.Context()).Len()
		w.WriteHeader(http.StatusOK)
	}

	s := newTrustServer(t, nil, opts)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set(traceParentHeader, attackerTraceparent)
	req.Header.Set(baggageHeader, "tenant=attacker")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	span := serverSpan(t, exp)
	attackerTraceID, err := trace.TraceIDFromHex(attackerTraceIDHex)
	if err != nil {
		t.Fatalf("TraceIDFromHex: %v", err)
	}
	if span.SpanContext.TraceID() == attackerTraceID {
		t.Error("untrusted peer's traceparent was adopted; span must start a new trace")
	}
	if span.Parent.IsValid() && span.Parent.IsRemote() {
		t.Errorf("untrusted peer's span context was adopted as parent: %v", span.Parent)
	}
	if baggageLen != 0 {
		t.Errorf("untrusted peer's baggage reached the handler (%d members)", baggageLen)
	}
}

func TestTraceContext_TrustedPeerJoinsInboundTrace(t *testing.T) {
	exp := setupSpanRecorder(t)

	s := newTrustServer(t, []string{"10.0.0.0/8"}, testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set(traceParentHeader, attackerTraceparent)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	span := serverSpan(t, exp)
	wantTraceID, err := trace.TraceIDFromHex(attackerTraceIDHex)
	if err != nil {
		t.Fatalf("TraceIDFromHex: %v", err)
	}
	if span.SpanContext.TraceID() != wantTraceID {
		t.Errorf("trusted peer: trace_id = %s, want %s (inbound trace context must be joined)",
			span.SpanContext.TraceID(), wantTraceID)
	}
	wantParent, err := trace.SpanIDFromHex(attackerParentSpan)
	if err != nil {
		t.Fatalf("SpanIDFromHex: %v", err)
	}
	if span.Parent.SpanID() != wantParent {
		t.Errorf("trusted peer: parent span_id = %s, want %s", span.Parent.SpanID(), wantParent)
	}
}
