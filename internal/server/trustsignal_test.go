package server

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	blogotel "github.com/khaines/blogflow/internal/otel"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// startupLines returns the log lines of a start, without the leading timestamp.
func startupLines(t *testing.T, trusted []string) []string {
	t.Helper()
	var buf bytes.Buffer
	cfg := defaultTestConfig()
	cfg.Server.TrustedProxyCIDRs = trusted
	_ = New(cfg, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	var lines []string
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		lines = append(lines, logTimePrefix.ReplaceAllString(line, ""))
	}
	return lines
}

// trustedProxiesLines returns only the "trusted proxies" lines of a start.
func trustedProxiesLines(t *testing.T, trusted []string) []string {
	t.Helper()
	var out []string
	for _, line := range startupLines(t, trusted) {
		if strings.Contains(line, `msg="trusted proxies"`) {
			out = append(out, line)
		}
	}
	return out
}

// TestNew_LogsTrustedProxiesLine pins the whole line for every state the list can
// be in, including the two thresholds: shorter than /8 (IPv4) or /7 (IPv6).
func TestNew_LogsTrustedProxiesLine(t *testing.T) {
	const (
		noHint   = `level=INFO msg="trusted proxies" trusted_proxy_cidrs=none hint="correct if no proxy is in front of BlogFlow; otherwise client_ip is the proxy's address, and its request IDs and traces are not used: see Client IP resolution in the deployment guide"`
		wideHint = `hint="an entry this wide includes public addresses, so visitors can choose their own client_ip, request_id and trace, and get past webhook allowed_ips: list only your proxy's address and restart"`
	)
	tests := []struct {
		name    string
		trusted []string
		want    string
	}{
		{"empty list", nil, noHint},
		{"one address", []string{"172.30.0.10/32"}, `level=INFO msg="trusted proxies" trusted_proxy_cidrs=172.30.0.10/32`},
		{"one range", []string{"10.244.0.0/16"}, `level=INFO msg="trusted proxies" trusted_proxy_cidrs=10.244.0.0/16`},
		{
			"spellings of one list",
			[]string{"10.0.0.1", "10.0.0.1/32", " 10.0.0.0/8 ", "10.1.2.3/8"},
			`level=INFO msg="trusted proxies" trusted_proxy_cidrs=10.0.0.0/8,10.0.0.1/32`,
		},
		{"/8 IPv4 is silent", []string{"10.0.0.0/8"}, `level=INFO msg="trusted proxies" trusted_proxy_cidrs=10.0.0.0/8`},
		{"/7 IPv6 is silent", []string{"::/7"}, `level=INFO msg="trusted proxies" trusted_proxy_cidrs=::/7`},
		{"/7 IPv4 warns", []string{"10.0.0.0/7"}, `level=WARN msg="trusted proxies" trusted_proxy_cidrs=10.0.0.0/7 ` + wideHint},
		{"/6 IPv6 warns", []string{"::/6"}, `level=WARN msg="trusted proxies" trusted_proxy_cidrs=::/6 ` + wideHint},
		{"all IPv4", []string{"0.0.0.0/0"}, `level=WARN msg="trusted proxies" trusted_proxy_cidrs=0.0.0.0/0 ` + wideHint},
		{"all IPv6", []string{"::/0"}, `level=WARN msg="trusted proxies" trusted_proxy_cidrs=::/0 ` + wideHint},
		{"all IPv4 as a mapped prefix", []string{"::ffff:0:0/96"}, `level=WARN msg="trusted proxies" trusted_proxy_cidrs=0.0.0.0/0 ` + wideHint},
		{"both halves", []string{"0.0.0.0/0", "::/0"}, `level=WARN msg="trusted proxies" trusted_proxy_cidrs=0.0.0.0/0,::/0 ` + wideHint},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := trustedProxiesLines(t, tt.trusted)
			if len(got) != 1 {
				t.Fatalf("%d trusted proxies lines, want exactly 1: %v", len(got), got)
			}
			if got[0] != tt.want {
				t.Errorf("line = %q\nwant   %q", got[0], tt.want)
			}
		})
	}
}

// TestNew_LogsTrustedProxiesOncePerStart guards against the line appearing twice.
func TestNew_LogsTrustedProxiesOncePerStart(t *testing.T) {
	lines := startupLines(t, []string{"172.30.0.10/32"})
	n := 0
	for _, line := range lines {
		if strings.Contains(line, `msg="trusted proxies"`) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("trusted proxies line appears %d times, want 1: %v", n, lines)
	}
}

// TestLoggingMiddleware_AccessLineCarriesTraceID pins the log correlation the
// guide promises: the request line carries the trace and span it belongs to.
func TestLoggingMiddleware_AccessLineCarriesTraceID(t *testing.T) {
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

	var buf bytes.Buffer
	cfg := defaultTestConfig()
	// The production logger wraps the text handler, which is what puts the span's
	// IDs on the line (cmd/blogflow).
	s := New(cfg, slog.New(blogotel.TraceHandler(slog.NewTextHandler(&buf, nil))))
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	span := serverSpan(t, exp)
	if span.SpanContext.TraceID().String() == "" {
		t.Fatal("no trace ID on the server span")
	}

	var requestLine string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, "msg=request") {
			requestLine = line
		}
	}
	if requestLine == "" {
		t.Fatalf("no request line in the log:\n%s", buf.String())
	}
	if !strings.Contains(requestLine, "trace_id="+span.SpanContext.TraceID().String()) {
		t.Errorf("access line has no trace_id=%s:\n%s", span.SpanContext.TraceID(), requestLine)
	}
	if !strings.Contains(requestLine, "span_id="+span.SpanContext.SpanID().String()) {
		t.Errorf("access line has no span_id=%s:\n%s", span.SpanContext.SpanID(), requestLine)
	}
}
