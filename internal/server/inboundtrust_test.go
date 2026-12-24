package server

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	blogotel "github.com/khaines/blogflow/internal/otel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// newTrustServer builds a server with the given trusted-proxy CIDRs and
// route options.
func newTrustServer(t *testing.T, trustedProxyCIDRs []string, opts RouteOptions) *Server {
	t.Helper()
	return newTrustServerWithLog(t, trustedProxyCIDRs, opts, io.Discard)
}

// newTrustServerWithLog is newTrustServer with a log destination, for the lines
// the trust boundary writes.
func newTrustServerWithLog(t *testing.T, trustedProxyCIDRs []string, opts RouteOptions, w io.Writer) *Server {
	t.Helper()
	cfg := defaultTestConfig()
	cfg.Server.TrustedProxyCIDRs = trustedProxyCIDRs
	s := New(cfg, slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})))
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
			// Every real proxy sends X-Forwarded-For. Trust must come from the
			// connection, not from the address that header names.
			name:         "a listed peer stays trusted when it sends X-Forwarded-For",
			trustedCIDRs: []string{"10.0.0.0/8"},
			remoteAddr:   "10.1.2.3:5678",
			xff:          "198.51.100.7",
			want:         true,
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
		{
			name:         "IPv4-mapped peer matches an IPv4 CIDR",
			trustedCIDRs: []string{"10.0.0.0/8"},
			remoteAddr:   "[::ffff:10.1.2.3]:5678",
			want:         true,
		},
		{
			name:         "0.0.0.0/0 trusts an IPv4 peer",
			trustedCIDRs: []string{"0.0.0.0/0"},
			remoteAddr:   "203.0.113.5:5678",
			want:         true,
		},
		{
			name:         "0.0.0.0/0 trusts an IPv4-mapped peer",
			trustedCIDRs: []string{"0.0.0.0/0"},
			remoteAddr:   "[::ffff:203.0.113.5]:5678",
			want:         true,
		},
		{
			name:         "0.0.0.0/0 does not trust an IPv6 peer",
			trustedCIDRs: []string{"0.0.0.0/0"},
			remoteAddr:   "[fd00::1]:5678",
			want:         false,
		},
		{
			name:         "::/0 trusts an IPv6 peer",
			trustedCIDRs: []string{"::/0"},
			remoteAddr:   "[fd00::1]:5678",
			want:         true,
		},
		{
			name:         "::/0 does not trust an IPv4 peer",
			trustedCIDRs: []string{"::/0"},
			remoteAddr:   "203.0.113.5:5678",
			want:         false,
		},
		{
			name:         "::/0 does not trust an IPv4-mapped peer",
			trustedCIDRs: []string{"::/0"},
			remoteAddr:   "[::ffff:203.0.113.5]:5678",
			want:         false,
		},
		{
			name:         "a zoned IPv6 peer never matches, even a matching range",
			trustedCIDRs: []string{"fe80::/10"},
			remoteAddr:   "[fe80::1%en0]:5678",
			want:         false,
		},
		{
			name:         "an empty RemoteAddr is not trusted",
			trustedCIDRs: []string{"0.0.0.0/0", "::/0"},
			remoteAddr:   "",
			want:         false,
		},
		{
			name:         "a unix socket RemoteAddr is not trusted",
			trustedCIDRs: []string{"0.0.0.0/0", "::/0"},
			remoteAddr:   "@",
			want:         false,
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

// --- the deletion set ------------------------------------------------------

// TestCorrelationHeadersComeFromThePropagator pins the deletion set to the
// propagator BlogFlow registers, so a propagator that gains a header cannot leave
// that header un-deleted. A hand-kept list would pass today and fail here once
// the propagator grows.
func TestCorrelationHeadersComeFromThePropagator(t *testing.T) {
	if len(correlationHeaders) == 0 || correlationHeaders[0] != requestIDHeader {
		t.Fatalf("correlationHeaders must start with %q, got %v", requestIDHeader, correlationHeaders)
	}
	want := append([]string(nil), blogotel.Propagator().Fields()...)
	sort.Strings(want)
	if got := correlationHeaders[1:]; !reflect.DeepEqual(got, want) {
		t.Errorf("correlationHeaders[1:] = %v, want the propagator's fields sorted %v", got, want)
	}
	for _, h := range []string{"traceparent", "tracestate", "baggage"} {
		if !containsHeader(correlationHeaders, h) {
			t.Errorf("correlationHeaders %v is missing the W3C name %q", correlationHeaders, h)
		}
	}
}

func containsHeader(list []string, want string) bool {
	for _, h := range list {
		if h == want {
			return true
		}
	}
	return false
}

// --- header scrubbing ------------------------------------------------------

// traceHeaderEcho returns a handler that records the headers it receives.
func traceHeaderEcho(seen *http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		*seen = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}
}

// correlationHeaderOracle is the independent list this test checks the
// middleware against: the four names written out, plus whatever the registered
// propagator says it reads. It is deliberately not correlationHeaders, so a name
// dropped from the production list fails here instead of shrinking the test.
func correlationHeaderOracle() []string {
	out := []string{requestIDHeader, "traceparent", "tracestate", "baggage"}
	for _, h := range blogotel.Propagator().Fields() {
		if !containsHeader(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// TestInboundTrustMiddleware_StripsCorrelationHeaders sends every header the
// middleware is meant to delete, one at a time, from an unlisted peer, with
// tracing on and off, to both listeners' chains, and asserts the handler never
// sees it.
func TestInboundTrustMiddleware_StripsCorrelationHeaders(t *testing.T) {
	for _, tracing := range []bool{true, false} {
		for _, listener := range []string{"main", "ops"} {
			for _, header := range correlationHeaderOracle() {
				t.Run(strings.Join([]string{listener, header, tracingName(tracing)}, "/"), func(t *testing.T) {
					if tracing {
						setupSpanRecorder(t)
					} else {
						otelOff(t)
					}
					var seen http.Header
					opts := testRouteOptions()
					opts.HomeHandler = traceHeaderEcho(&seen)
					s := newTrustServer(t, nil, opts)

					var handler http.Handler
					if listener == "main" {
						handler = s.httpServer.Handler
					} else {
						// The ops listener's Handler is s.middleware(opsMux); the
						// chain is what this test is about.
						handler = s.middleware(traceHeaderEcho(&seen))
					}

					req := httptest.NewRequest(http.MethodGet, "/", nil)
					req.RemoteAddr = "203.0.113.9:1234"
					req.Header.Set(header, "sentinel-value")
					rec := httptest.NewRecorder()
					handler.ServeHTTP(rec, req)

					if header == requestIDHeader {
						// X-Request-Id is the one header BlogFlow writes back: the
						// handler must see the generated ID, never the sent value.
						got := seen.Get(requestIDHeader)
						if got == "sentinel-value" {
							t.Errorf("unlisted peer: handler saw the caller's %s", header)
						}
						if !uuidV4Re.MatchString(got) {
							t.Errorf("unlisted peer: handler saw %s = %q, want a fresh UUID v4", header, got)
						}
						return
					}
					if got := seen.Values(header); len(got) != 0 {
						t.Errorf("unlisted peer: handler still saw %s = %v", header, got)
					}
				})
			}
		}
	}
}

func tracingName(on bool) string {
	if on {
		return "tracing-on"
	}
	return "tracing-off"
}

// TestInboundTrustMiddleware_ListedPeerKeepsHeaders is the other half: what a
// listed peer sends arrives intact.
func TestInboundTrustMiddleware_ListedPeerKeepsHeaders(t *testing.T) {
	var seen http.Header
	opts := testRouteOptions()
	opts.HomeHandler = traceHeaderEcho(&seen)
	s := newTrustServer(t, []string{"10.0.0.0/8"}, opts)

	parent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set(requestIDHeader, "proxy-request-id")
	req.Header.Set("traceparent", parent)
	req.Header.Set("tracestate", "vendor=value")
	req.Header.Set("baggage", "tenant=acme")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Code; got != http.StatusOK {
		t.Fatalf("status = %d, want %d", got, http.StatusOK)
	}
	if got := seen.Get("traceparent"); got != parent {
		t.Errorf("trusted peer: traceparent = %q, want %q", got, parent)
	}
	if got := seen.Get("tracestate"); got != "vendor=value" {
		t.Errorf("trusted peer: tracestate = %q, want %q", got, "vendor=value")
	}
	if got := seen.Get("baggage"); got != "tenant=acme" {
		t.Errorf("trusted peer: baggage = %q, want %q", got, "tenant=acme")
	}
	// requestIDMiddleware normalises the header to the ID in use.
	if got := seen.Get(requestIDHeader); got != "proxy-request-id" {
		t.Errorf("trusted peer: X-Request-Id = %q, want %q", got, "proxy-request-id")
	}
}

// --- end-to-end span parentage --------------------------------------------

// setupSpanRecorder installs a recording global tracer provider and the
// production propagator for the duration of the test.
func setupSpanRecorder(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(blogotel.Propagator())
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = tp.Shutdown(context.Background())
	})
	return exp
}

// otelOff restores the state of a process with tracing disabled: no recording
// provider, and no propagator that extracts anything.
func otelOff(t *testing.T) {
	t.Helper()
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(noop.NewTracerProvider())
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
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

// TestTraceContext_UnlistedPeerStartsNewRootSpan covers both listener chains: the
// inbound trace is not a parent, not a link, its tracestate is gone and no baggage
// arrives.
func TestTraceContext_UnlistedPeerStartsNewRootSpan(t *testing.T) {
	for _, listener := range []string{"main", "ops"} {
		t.Run(listener, func(t *testing.T) {
			exp := setupSpanRecorder(t)

			var baggageLen int
			var seen http.Header
			opts := testRouteOptions()
			opts.HomeHandler = func(w http.ResponseWriter, r *http.Request) {
				seen = r.Header.Clone()
				baggageLen = baggage.FromContext(r.Context()).Len()
				w.WriteHeader(http.StatusOK)
			}

			s := newTrustServer(t, nil, opts)

			handler := s.httpServer.Handler
			if listener == "ops" {
				handler = s.middleware(opts.HomeHandler)
			}

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "203.0.113.9:1234"
			req.Header.Set("traceparent", attackerTraceparent)
			req.Header.Set("tracestate", "vendor=secret")
			req.Header.Set("baggage", "tenant=attacker")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			span := serverSpan(t, exp)
			attackerTraceID, err := trace.TraceIDFromHex(attackerTraceIDHex)
			if err != nil {
				t.Fatalf("TraceIDFromHex: %v", err)
			}
			if span.SpanContext.TraceID() == attackerTraceID {
				t.Error("unlisted peer's traceparent was adopted; span must start a new trace")
			}
			if span.Parent.IsValid() {
				t.Errorf("unlisted peer's span context was adopted as parent: %v", span.Parent)
			}
			if len(span.Links) != 0 {
				t.Errorf("unlisted peer's span context was linked to the server span: %v", span.Links)
			}
			if ts := span.SpanContext.TraceState(); ts.Len() != 0 {
				t.Errorf("unlisted peer's tracestate survived on the span: %q", ts.String())
			}
			if baggageLen != 0 {
				t.Errorf("unlisted peer's baggage reached the handler (%d members)", baggageLen)
			}
			for _, h := range []string{"traceparent", "tracestate", "baggage"} {
				if got := seen.Values(h); len(got) != 0 {
					t.Errorf("unlisted peer: handler still saw %s = %v", h, got)
				}
			}
		})
	}
}

func TestTraceContext_ListedPeerJoinsInboundTrace(t *testing.T) {
	exp := setupSpanRecorder(t)

	var baggageLen int
	opts := testRouteOptions()
	opts.HomeHandler = func(w http.ResponseWriter, r *http.Request) {
		baggageLen = baggage.FromContext(r.Context()).Len()
		w.WriteHeader(http.StatusOK)
	}
	s := newTrustServer(t, []string{"10.0.0.0/8"}, opts)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set("X-Forwarded-For", "198.51.100.7") // what a listed proxy sends
	req.Header.Set("traceparent", attackerTraceparent)
	req.Header.Set("baggage", "tenant=acme")
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	span := serverSpan(t, exp)
	wantTraceID, err := trace.TraceIDFromHex(attackerTraceIDHex)
	if err != nil {
		t.Fatalf("TraceIDFromHex: %v", err)
	}
	if span.SpanContext.TraceID() != wantTraceID {
		t.Errorf("listed peer: trace_id = %s, want %s (inbound trace context must be joined)",
			span.SpanContext.TraceID(), wantTraceID)
	}
	wantParent, err := trace.SpanIDFromHex(attackerParentSpan)
	if err != nil {
		t.Fatalf("SpanIDFromHex: %v", err)
	}
	if span.Parent.SpanID() != wantParent {
		t.Errorf("listed peer: parent span_id = %s, want %s", span.Parent.SpanID(), wantParent)
	}
	if len(span.Links) != 0 {
		t.Errorf("listed peer: span must not carry links, got %v", span.Links)
	}
	if baggageLen != 1 {
		t.Errorf("listed peer: baggage members = %d, want 1", baggageLen)
	}
}

// --- the refusal line ------------------------------------------------------

// TestNoteUnlistedProxy_LogsOncePerProcess is the one signal an operator whose
// proxy is missing gets.
func TestNoteUnlistedProxy_LogsOncePerProcess(t *testing.T) {
	const sentinel = "SENTINEL-do-not-log-this"

	t.Run("two requests give one line, without the value", func(t *testing.T) {
		var buf bytes.Buffer
		s := newTrustServerWithLog(t, nil, testRouteOptions(), &buf)
		for range 2 {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "10.1.2.3:1234"
			req.Header.Set(requestIDHeader, sentinel)
			req.Header.Set("traceparent", attackerTraceparent)
			rec := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(rec, req)
		}
		log := buf.String()
		if got := strings.Count(log, "inbound correlation headers removed"); got != 1 {
			t.Fatalf("refusal line appears %d times, want exactly 1\n%s", got, log)
		}
		if !strings.Contains(log, "peer_ip=10.1.2.3 ") {
			t.Errorf("refusal line does not name the peer:\n%s", log)
		}
		if !strings.Contains(log, "headers="+requestIDHeader+","+"traceparent") {
			t.Errorf("refusal line does not name both headers, in list order:\n%s", log)
		}
		if strings.Contains(log, sentinel) {
			t.Errorf("refusal line carries the caller's header value:\n%s", log)
		}
	})

	t.Run("a request without a header, then one with, still writes the line", func(t *testing.T) {
		var buf bytes.Buffer
		s := newTrustServerWithLog(t, nil, testRouteOptions(), &buf)

		// The first request carries none of the four headers: it is not a
		// refusal, so it must not use up the one line.
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if strings.Contains(buf.String(), "inbound correlation headers removed") {
			t.Fatalf("a request without a header wrote the refusal line:\n%s", buf.String())
		}

		req = httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		req.Header.Set(requestIDHeader, "x")
		rec = httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if got := strings.Count(buf.String(), "inbound correlation headers removed"); got != 1 {
			t.Fatalf("refusal line appears %d times after a request without a header, want 1\n%s", got, buf.String())
		}
	})

	t.Run("a path the public guard answers does not use up the line", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := defaultTestConfig()
		cfg.Server.MetricsPublic = false
		s := New(cfg, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		s.RegisterRoutes(testRouteOptions())

		// /metrics is answered by publicPathGuard before the trust middleware runs.
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		req.Header.Set(requestIDHeader, "x")
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want the guard's 404", rec.Code)
		}
		if strings.Contains(buf.String(), "inbound correlation headers removed") {
			t.Fatalf("a guarded path wrote the refusal line:\n%s", buf.String())
		}

		req = httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		req.Header.Set(requestIDHeader, "x")
		rec = httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if got := strings.Count(buf.String(), "inbound correlation headers removed"); got != 1 {
			t.Fatalf("refusal line appears %d times after a guarded path, want 1\n%s", got, buf.String())
		}
	})

	t.Run("a public peer gives no line", func(t *testing.T) {
		var buf bytes.Buffer
		s := newTrustServerWithLog(t, nil, testRouteOptions(), &buf)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "203.0.113.9:1234"
		req.Header.Set(requestIDHeader, "x")
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if strings.Contains(buf.String(), "inbound correlation headers removed") {
			t.Errorf("a public peer must not produce the refusal line:\n%s", buf.String())
		}
	})

	t.Run("a listed peer gives no line", func(t *testing.T) {
		var buf bytes.Buffer
		s := newTrustServerWithLog(t, []string{"10.0.0.0/8"}, testRouteOptions(), &buf)
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		req.Header.Set(requestIDHeader, "x")
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if strings.Contains(buf.String(), "inbound correlation headers removed") {
			t.Errorf("a listed peer must not produce the refusal line:\n%s", buf.String())
		}
	})

	t.Run("the ops listener gives no line", func(t *testing.T) {
		var buf bytes.Buffer
		cfg := defaultTestConfig()
		cfg.Server.OpsPort = 19077
		s := New(cfg, slog.New(slog.NewTextHandler(&buf, nil)))
		s.RegisterRoutes(testRouteOptions())
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.RemoteAddr = "10.1.2.3:1234"
		req.Header.Set(requestIDHeader, "x")
		rec := httptest.NewRecorder()
		s.opsServer.Handler.ServeHTTP(rec, req)
		if strings.Contains(buf.String(), "inbound correlation headers removed") {
			t.Errorf("the ops listener must not produce the refusal line:\n%s", buf.String())
		}
	})
}

// TestIsPrivatePeerAddress pins the addresses that make the refusal line worth
// writing.
func TestIsPrivatePeerAddress(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"10.1.2.3", true},
		{"172.30.0.10", true},
		{"192.168.1.1", true},
		{"fd00::1", true},
		{"169.254.1.1", true},
		{"fe80::1", true},
		{"100.64.0.1", true},
		{"100.127.255.254", true},
		{"::ffff:100.64.0.1", true},
		{"::ffff:10.1.2.3", true},
		{"::ffff:127.0.0.1", true},
		{"203.0.113.9", false},
		{"198.51.100.1", false},
		{"2001:db8::1", false},
		{"100.128.0.1", false},
		{"fe80::1%en0", false},
		{"", false},
		{"@", false},
	}
	for _, tt := range tests {
		if got := isPrivatePeerAddress(tt.addr); got != tt.want {
			t.Errorf("isPrivatePeerAddress(%q) = %v, want %v", tt.addr, got, tt.want)
		}
	}
}
