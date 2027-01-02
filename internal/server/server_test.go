package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	blogotel "github.com/khaines/blogflow/internal/otel"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func defaultTestConfig() *config.Config {
	cfg := config.Default()
	cfg.Feed.Enabled = true
	cfg.Sync.Strategy = "webhook"
	return cfg
}

func stubHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, body)
	}
}

func testRouteOptions() RouteOptions {
	return RouteOptions{
		HomeHandler:      stubHandler("home"),
		ListHandler:      stubHandler("list"),
		PostsListHandler: stubHandler("posts-list"),
		PostHandler:      stubHandler("post"),
		PageHandler:      stubHandler("page"),
		TagHandler:       stubHandler("tags"),
		FeedHandler:      stubHandler("feed"),
		SitemapHandler:   stubHandler("sitemap"),
		WebhookHandler:   stubHandler("webhook"),
	}
}

func newTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := defaultTestConfig()
	s := New(cfg, slog.Default())
	s.RegisterRoutes(testRouteOptions())
	return s
}

func TestNew_CreatesServer(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, nil)

	if s.httpServer == nil {
		t.Fatal("httpServer is nil")
	}
	if s.mux == nil {
		t.Fatal("mux is nil")
	}
	if s.config != cfg {
		t.Fatal("config not stored")
	}
	if s.logger == nil {
		t.Fatal("logger is nil — should fall back to slog.Default()")
	}

	wantAddr := fmt.Sprintf(":%d", cfg.Server.Port)
	if s.httpServer.Addr != wantAddr {
		t.Errorf("Addr = %q, want %q", s.httpServer.Addr, wantAddr)
	}
	if s.httpServer.ReadTimeout != cfg.Server.ReadTimeout {
		t.Errorf("ReadTimeout = %v, want %v", s.httpServer.ReadTimeout, cfg.Server.ReadTimeout)
	}
	if s.httpServer.WriteTimeout != cfg.Server.WriteTimeout {
		t.Errorf("WriteTimeout = %v, want %v", s.httpServer.WriteTimeout, cfg.Server.WriteTimeout)
	}
	if s.httpServer.IdleTimeout != cfg.Server.IdleTimeout {
		t.Errorf("IdleTimeout = %v, want %v", s.httpServer.IdleTimeout, cfg.Server.IdleTimeout)
	}
	if s.httpServer.ReadHeaderTimeout != 5*time.Second {
		t.Errorf("ReadHeaderTimeout = %v, want %v", s.httpServer.ReadHeaderTimeout, 5*time.Second)
	}
}

// logTimePrefix matches the leading "time=… " that slog's text handler puts in
// front of every line, so the rest of the line can be compared exactly.
var logTimePrefix = regexp.MustCompile(`^time=\S+ `)

// serverTestTimeouts returns a config whose three timeouts are distinct and are
// none of the defaults, so a swapped, dropped or constant field cannot pass.
func serverTestTimeouts() *config.Config {
	cfg := defaultTestConfig()
	cfg.Server.ReadTimeout = 6 * time.Second
	cfg.Server.WriteTimeout = 11 * time.Second
	cfg.Server.IdleTimeout = 30 * time.Second
	return cfg
}

// The one line that says the timeouts are in effect must be emitted here, where
// the values are bound into the listeners, exactly once, with the whole line
// spelled out. #326
func TestNew_LogsEffectiveServerTimeoutsOnce(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	_ = New(serverTestTimeouts(), logger)

	want := `level=INFO msg="server timeouts effective" read_timeout=6s write_timeout=11s idle_timeout=30s minimum=1s`
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		lines = append(lines, logTimePrefix.ReplaceAllString(line, ""))
	}
	var matches []string
	for _, line := range lines {
		if line == want {
			matches = append(matches, line)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("whole line %q appears %d times, want exactly 1\nlog:\n%s", want, len(matches), buf.String())
	}
	if got := strings.Count(buf.String(), "server timeouts effective"); got != 1 {
		t.Errorf("\"server timeouts effective\" appears %d times, want 1\n%s", got, buf.String())
	}
}

// Both listeners take the same three values from the config, each one on its own
// field, with distinct non-default values. #326
func TestNew_BindsTimeoutsOnBothListeners(t *testing.T) {
	cfg := serverTestTimeouts()
	cfg.Server.OpsPort = 19095

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if s.httpServer == nil || s.opsServer == nil {
		t.Fatal("expected both listeners to be configured")
	}
	for _, l := range []struct {
		name string
		srv  *http.Server
	}{
		{"public", s.httpServer},
		{"ops", s.opsServer},
	} {
		if l.srv.ReadTimeout != 6*time.Second {
			t.Errorf("%s ReadTimeout = %v, want 6s", l.name, l.srv.ReadTimeout)
		}
		if l.srv.WriteTimeout != 11*time.Second {
			t.Errorf("%s WriteTimeout = %v, want 11s", l.name, l.srv.WriteTimeout)
		}
		if l.srv.IdleTimeout != 30*time.Second {
			t.Errorf("%s IdleTimeout = %v, want 30s", l.name, l.srv.IdleTimeout)
		}
		if l.srv.ReadHeaderTimeout != 5*time.Second {
			t.Errorf("%s ReadHeaderTimeout = %v, want the fixed 5s", l.name, l.srv.ReadHeaderTimeout)
		}
	}
}

func TestHealthEndpoint(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ok" {
		t.Errorf("body = %q, want %q", body, "ok")
	}
}

func TestReadyEndpoint(t *testing.T) {
	s := newTestServer(t)

	// Before SetReady(true), should return 503.
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("before SetReady: status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if body := rec.Body.String(); !strings.Contains(body, "not ready") {
		t.Errorf("before SetReady: body = %q, want containing %q", body, "not ready")
	}

	// After SetReady(true), should return 200.
	s.SetReady(true)
	req = httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec = httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("after SetReady: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ready" {
		t.Errorf("after SetReady: body = %q, want %q", body, "ready")
	}
}

// stubContentChecker implements ContentChecker for tests.
type stubContentChecker struct {
	posts int
}

func (s *stubContentChecker) PostCount() int { return s.posts }

func TestReadyEndpoint_WithContent(t *testing.T) {
	s := newTestServer(t)
	s.SetReady(true)
	s.SetContentChecker(&stubContentChecker{posts: 5})

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ready" {
		t.Errorf("body = %q, want %q", body, "ready")
	}
}

func TestReadyEndpoint_NoContent_Graceful(t *testing.T) {
	s := newTestServer(t)
	s.SetReady(true)
	s.SetContentChecker(&stubContentChecker{posts: 0})

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ready (no content)" {
		t.Errorf("body = %q, want %q", body, "ready (no content)")
	}
}

func TestReadyEndpoint_NoContent_Strict(t *testing.T) {
	s := newTestServer(t)
	s.SetReady(true)
	s.SetContentChecker(&stubContentChecker{posts: 0})

	req := httptest.NewRequest(http.MethodGet, "/readyz?strict=true", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if body := rec.Body.String(); !strings.Contains(body, "no content") {
		t.Errorf("body = %q, want containing %q", body, "no content")
	}
}

func TestReadyEndpoint_StrictWithContent(t *testing.T) {
	s := newTestServer(t)
	s.SetReady(true)
	s.SetContentChecker(&stubContentChecker{posts: 3})

	req := httptest.NewRequest(http.MethodGet, "/readyz?strict=true", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ready" {
		t.Errorf("body = %q, want %q", body, "ready")
	}
}

func TestReadyEndpoint_NoContentChecker(t *testing.T) {
	s := newTestServer(t)
	s.SetReady(true)
	// No content checker set — should behave as before

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ready" {
		t.Errorf("body = %q, want %q", body, "ready")
	}
}

func TestReadyEndpoint_NoContentChecker_Strict(t *testing.T) {
	s := newTestServer(t)
	s.SetReady(true)
	// No content checker — strict should be ignored (backward compat)

	req := httptest.NewRequest(http.MethodGet, "/readyz?strict=true", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ready" {
		t.Errorf("body = %q, want %q", body, "ready")
	}
}

func TestReadyEndpoint_NilContentChecker(t *testing.T) {
	s := newTestServer(t)
	s.SetReady(true)
	s.SetContentChecker(nil) // must not panic on subsequent requests

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "ready" {
		t.Errorf("body = %q, want %q", body, "ready")
	}
}

func TestContentReadyEndpoint_WithContent(t *testing.T) {
	s := newTestServer(t)
	s.SetContentChecker(&stubContentChecker{posts: 5})

	req := httptest.NewRequest(http.MethodGet, "/readyz/content", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); body != "content available" {
		t.Errorf("body = %q, want %q", body, "content available")
	}
}

func TestContentReadyEndpoint_NoContent(t *testing.T) {
	s := newTestServer(t)
	s.SetContentChecker(&stubContentChecker{posts: 0})

	req := httptest.NewRequest(http.MethodGet, "/readyz/content", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if body := rec.Body.String(); body != "no content" {
		t.Errorf("body = %q, want %q", body, "no content")
	}
}

func TestContentReadyEndpoint_NoChecker(t *testing.T) {
	s := newTestServer(t)
	// No content checker set

	req := httptest.NewRequest(http.MethodGet, "/readyz/content", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if body := rec.Body.String(); body != "no content" {
		t.Errorf("body = %q, want %q", body, "no content")
	}
}

func TestSecurityHeaders(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	headers := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "SAMEORIGIN",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
	}
	for key, want := range headers {
		got := rec.Header().Get(key)
		if got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	csp := rec.Header().Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("Content-Security-Policy header missing")
	}
}

func TestPermissionsPolicyHeader(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	got := rec.Header().Get("Permissions-Policy")
	want := "camera=(), microphone=(), geolocation=(), payment=(), usb=(), browsing-topics=(), interest-cohort=()"
	if got != want {
		t.Errorf("Permissions-Policy = %q, want %q", got, want)
	}
}

func TestHSTSHeader_DefaultOff(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("HSTS should be absent by default, got %q", got)
	}
}

func TestHSTSHeader_EnabledWhenTLSTerminated(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.TLSTerminated = true
	cfg.Server.HSTSMaxAge = 63072000

	s := New(cfg, slog.Default())
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	got := rec.Header().Get("Strict-Transport-Security")
	want := "max-age=63072000; includeSubDomains"
	if got != want {
		t.Errorf("Strict-Transport-Security = %q, want %q", got, want)
	}
}

func TestCSPHeader(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	csp := rec.Header().Get("Content-Security-Policy")
	required := []string{
		"default-src 'none'",
		"script-src 'self'",
		"style-src 'self'",
		"img-src 'self' https: data:",
		"font-src 'self' https:",
		"connect-src 'none'",
		"frame-ancestors 'self'",
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self'",
	}
	for _, directive := range required {
		if !strings.Contains(csp, directive) {
			t.Errorf("CSP missing %q: %s", directive, csp)
		}
	}
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Errorf("CSP script-src must not contain 'unsafe-inline': %s", csp)
	}
	// The default theme ships its CSS in /static/css/main.css, so themed pages
	// must not need inline styles. For pages that show a Mermaid diagram from a
	// post or page, the handler widens this per response (see
	// handlers.renderTemplate).
	if strings.Contains(csp, "'unsafe-inline'") {
		t.Errorf("CSP must not allow 'unsafe-inline' by default: %s", csp)
	}
	// Plain-HTTP dev deployments must not upgrade same-origin subresources to
	// https:// — that would break every asset.
	if strings.Contains(csp, "upgrade-insecure-requests") {
		t.Errorf("CSP must not upgrade insecure requests when not on TLS: %s", csp)
	}
}

func TestCSPHeader_UpgradeInsecureRequestsWhenTLSTerminated(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.TLSTerminated = true

	s := New(cfg, slog.Default())
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "upgrade-insecure-requests") {
		t.Errorf("CSP missing upgrade-insecure-requests on TLS-terminated site: %s", csp)
	}
}

func TestCSPHeader_UpgradeInsecureRequestsWhenHTTPSBaseURL(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Site.BaseURL = "https://blog.example.com"

	s := New(cfg, slog.Default())
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "upgrade-insecure-requests") {
		t.Errorf("CSP missing upgrade-insecure-requests for https base_url: %s", csp)
	}
}

func TestCSPHeader_ConfigurableHosts(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.CSP.ImgSrc = []string{"'self'", "data:", "https://images.example.com"}
	cfg.Server.CSP.FontSrc = []string{"'self'"}

	s := New(cfg, slog.Default())
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	cspHeader := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"img-src 'self' data: https://images.example.com", "font-src 'self'"} {
		if !strings.Contains(cspHeader, want) {
			t.Errorf("CSP missing %q: %s", want, cspHeader)
		}
	}
	// The tightened list must replace, not extend, the permissive default.
	if strings.Contains(cspHeader, "font-src 'self' https:") {
		t.Errorf("font-src should not allow any https host when configured: %s", cspHeader)
	}
}

func TestCrossOriginIsolationHeaders(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	for key, want := range map[string]string{
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
	} {
		if got := rec.Header().Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestLoggingMiddleware(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg := defaultTestConfig()
	s := New(cfg, logger)
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	logged := buf.String()
	for _, want := range []string{"method", "path", "status", "duration"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log output missing %q: %s", want, logged)
		}
	}
}

func TestRecoveryMiddleware(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	panicOpts := testRouteOptions()
	panicOpts.HomeHandler = func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	}
	s.RegisterRoutes(panicOpts)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	// Must not panic — recovery middleware catches it.
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

// TestRecoveryMiddleware_PanicLineMatchesAccessLine pins the correlation the
// guide promises for the panic line: it carries the request's escaped path and,
// with tracing on, the same trace ID as the request line of the same request.
// The panic line reads the otelhttp span's context instead of logging without
// one.
func TestRecoveryMiddleware_PanicLineMatchesAccessLine(t *testing.T) {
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
	// The production logger wraps the text handler, which is what puts the
	// span's IDs on the line (cmd/blogflow).
	s := New(cfg, slog.New(blogotel.TraceHandler(slog.NewTextHandler(&buf, nil))))
	panicOpts := testRouteOptions()
	panicOpts.PostHandler = func(w http.ResponseWriter, r *http.Request) {
		panic("test panic")
	}
	s.RegisterRoutes(panicOpts)

	req := httptest.NewRequest(http.MethodGet, "/posts/x%3Fy", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	span := serverSpan(t, exp)
	traceID := span.SpanContext.TraceID().String()
	if traceID == "" {
		t.Fatal("no trace ID on the server span")
	}

	var requestLine, panicLine string
	for _, line := range strings.Split(buf.String(), "\n") {
		switch {
		case strings.Contains(line, "msg=request"):
			requestLine = line
		case strings.Contains(line, `msg="panic recovered"`):
			panicLine = line
		}
	}
	if requestLine == "" || panicLine == "" {
		t.Fatalf("no request or panic line in the log:\n%s", buf.String())
	}
	// The panic line holds the same escaped path as the request line, never
	// the decoded one.
	if !strings.Contains(panicLine, "path=/posts/x%3Fy") {
		t.Errorf("panic line has no path=/posts/x%%3Fy:\n%s", panicLine)
	}
	if strings.Contains(panicLine, "path=/posts/x?y") {
		t.Errorf("panic line logged the decoded path:\n%s", panicLine)
	}
	if !strings.Contains(requestLine, "path=/posts/x%3Fy") {
		t.Errorf("request line has no path=/posts/x%%3Fy:\n%s", requestLine)
	}
	// Both lines carry the request's trace ID.
	for name, line := range map[string]string{"panic": panicLine, "request": requestLine} {
		if !strings.Contains(line, "trace_id="+traceID) {
			t.Errorf("%s line has no trace_id=%s:\n%s", name, traceID, line)
		}
	}
}

func TestRecoveryMiddleware_HeadersAlreadySent(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	panicOpts := testRouteOptions()
	panicOpts.HomeHandler = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "partial")
		panic("late panic after headers sent")
	}
	s.RegisterRoutes(panicOpts)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	// Must not panic even when headers were already sent.
	s.httpServer.Handler.ServeHTTP(rec, req)

	// Status should be the original 200 since headers were already flushed;
	// the recovery middleware must not attempt http.Error.
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d (headers already sent)", rec.Code, http.StatusOK)
	}
}

func TestGracefulShutdown(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	// Start server on the already-open listener (no sleep needed).
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Serve(ln)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned unexpected error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not stop within timeout")
	}
}

func TestStaticFileServing(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	staticFS := fstest.MapFS{
		"css/style.css": &fstest.MapFile{
			Data: []byte("body { color: red; }"),
		},
	}

	opts := testRouteOptions()
	opts.StaticFS = staticFS
	s.RegisterRoutes(opts)

	req := httptest.NewRequest(http.MethodGet, "/static/css/style.css", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); !strings.Contains(body, "color: red") {
		t.Errorf("body = %q, want CSS content", body)
	}
}

func TestWebhookPathWithSpaces_Panics(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Sync.Strategy = "webhook"
	cfg.Sync.Webhook.Path = "/web hook"

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic for webhook path with spaces")
		}
		msg := fmt.Sprintf("%v", r)
		if !strings.Contains(msg, "contains spaces") {
			t.Errorf("panic message = %q, want containing %q", msg, "contains spaces")
		}
	}()

	s.RegisterRoutes(testRouteOptions())
}

func TestLoggingMiddleware_PathWithoutQuery(t *testing.T) {
	var buf bytes.Buffer
	cfg := defaultTestConfig()
	cfg.Search.Enabled = true
	s := New(cfg, slog.New(slog.NewJSONHandler(&buf, nil)))
	opts := testRouteOptions()
	opts.SearchHandler = stubHandler("results")
	opts.StaticFS = fstest.MapFS{"css/site.css": {Data: []byte("body{}")}}
	s.RegisterRoutes(opts)

	for _, tc := range []struct{ target, want string }{
		{"/search?q=CANARY", "/search"}, // control: was already redacted
		{"//search?q=CANARY", "//search"},
		{"/search/?q=CANARY", "/search/"},
		{"/x/../search?q=CANARY", "/x/../search"},
		{"/./search?q=CANARY", "/./search"},
		{"/posts/a?fbclid=CANARY", "/posts/a"},
		{"/?gclid=CANARY", "/"},
		{"/no/such/page?q=CANARY", "/no/such/page"},
		{"/static/css/site.css?v=CANARY", "/static/css/site.css"},
		{"http://blog.test/x?q=CANARY", "/x"},
		{"/tags/c%23?q=CANARY", "/tags/c%23"},
		{"/a%3Fb?q=CANARY", "/a%3Fb"},
		{"/a%0A%1Bb?q=CANARY", "/a%0A%1Bb"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			buf.Reset()
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			s.httpServer.Handler.ServeHTTP(httptest.NewRecorder(), req)

			if strings.Contains(buf.String(), "CANARY") {
				t.Errorf("query string in the log:\n%s", buf.String())
			}
			var paths []string
			for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
				var rec struct{ Msg, Path string }
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("log line %q: %v", line, err)
				}
				if rec.Msg == "request" {
					paths = append(paths, rec.Path)
				}
			}
			if len(paths) != 1 || paths[0] != tc.want || strings.Contains(paths[0], "?") {
				t.Errorf("request lines have path %q, want exactly [%q]", paths, tc.want)
			}
		})
	}
}

func TestHealthEndpoint_CacheControl(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-store")
	}
}

func TestReadyEndpoint_CacheControl(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-store")
	}
}

func TestReadyChannel_ClosedAfterStart(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.Port = 0 // let OS pick a free port
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Start()
	}()

	select {
	case <-s.Ready():
		// success — channel closed once listener is bound
	case err := <-errCh:
		t.Fatalf("Start returned before Ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Ready channel was not closed within timeout")
	}

	// Clean shutdown
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Start returned unexpected error: %v", err)
	}
}

func TestReadyChannel_ClosedAfterServe(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Serve(ln)
	}()

	select {
	case <-s.Ready():
		// success — channel closed when Serve is called with pre-bound listener
	case err := <-errCh:
		t.Fatalf("Serve returned before Ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Ready channel was not closed within timeout")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve returned unexpected error: %v", err)
	}
}

func TestReadyChannel_DoubleCloseProtection(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Serve(ln)
	}()

	select {
	case <-s.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("Ready channel was not closed within timeout")
	}

	// Calling Serve's close path again via shutdown+re-serve should not panic
	// thanks to sync.Once protection. Verify by directly invoking the ready
	// signal a second time through a second Serve on a new listener.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown error: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve returned unexpected error: %v", err)
	}

	// A second Serve on the same Server must not panic from double-close.
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen (2nd): %v", err)
	}
	errCh2 := make(chan error, 1)
	go func() {
		errCh2 <- s.Serve(ln2)
	}()

	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := s.Shutdown(ctx2); err != nil {
		t.Fatalf("Shutdown (2nd) error: %v", err)
	}
	if err := <-errCh2; err != nil {
		t.Fatalf("Serve (2nd) returned unexpected error: %v", err)
	}
}

func TestReadyChannel_NotClosedBeforeStart(t *testing.T) {
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	select {
	case <-s.Ready():
		t.Fatal("Ready channel should not be closed before Start/Serve")
	default:
		// expected — channel is still open
	}
}

// countWholeLinesIn counts log lines that equal want after the leading timestamp
// is removed (slog's text handler prefixes every line with time=…).
func countWholeLinesIn(out, want string) int {
	n := 0
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		if logTimePrefix.ReplaceAllString(line, "") == want {
			n++
		}
	}
	return n
}

// --- Metrics port tests ---

func TestMetricsNotOnMainPort_Default(t *testing.T) {
	// With the default config (no metrics_public, no ops port) /metrics must not
	// be reachable on the public listener: issue #310.
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if body := rec.Body.String(); strings.Contains(body, "go_goroutines") {
		t.Error("public /metrics must not expose prometheus metrics by default")
	}
}

// assertCheap404 requires the exact response the pre-middleware guard writes:
// status, body, the shape headers, and — the part that only an outermost guard
// satisfies — no request ID, no CSP and no access-log line. The request-ID header,
// the CSP and the log line are all added by middleware inside the guard, so each
// of them proves where the guard sits. #310
func assertCheap404(t *testing.T, s *Server, logs *bytes.Buffer, method, target string) {
	t.Helper()
	logs.Reset()

	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("%s %s: status = %d, want %d", method, target, rec.Code, http.StatusNotFound)
	}
	if body := rec.Body.String(); body != "not found\n" {
		t.Errorf("%s %s: body = %q, want %q", method, target, body, "not found\n")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("%s %s: Content-Type = %q, want %q", method, target, ct, "text/plain; charset=utf-8")
	}
	if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
		t.Errorf("%s %s: X-Content-Type-Options = %q, want %q", method, target, xcto, "nosniff")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("%s %s: Cache-Control = %q, want %q", method, target, cc, "no-store")
	}
	if xrid := rec.Header().Get("X-Request-Id"); xrid != "" {
		t.Errorf("%s %s: X-Request-Id = %q, want empty: the 404 must be written before the middleware chain", method, target, xrid)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); csp != "" {
		t.Errorf("%s %s: Content-Security-Policy = %q, want empty: the 404 must be written before the security headers", method, target, csp)
	}
	if logs.Len() != 0 {
		t.Errorf("%s %s: the guard logged %q; a public /metrics scrape must not reach the access log", method, target, logs.String())
	}
}

func TestMetricsNotOnMainPort_DefaultIsCheap404(t *testing.T) {
	// The public /metrics 404 is written before the middleware chain so scrapes
	// from the internet do not produce spans or access-log lines. #310
	var logs bytes.Buffer
	cfg := defaultTestConfig()
	s := New(cfg, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	s.RegisterRoutes(testRouteOptions())
	logs.Reset()

	for _, tc := range []struct{ method, target string }{
		{http.MethodGet, "/metrics"},
		{http.MethodGet, "/metrics/"},
		{http.MethodGet, "//metrics"},
		{http.MethodGet, "/metrics?x=1"},
		{http.MethodGet, "/%6Detrics"},
		{http.MethodHead, "/metrics"},
		{http.MethodPost, "/metrics"},
	} {
		assertCheap404(t, s, &logs, tc.method, tc.target)
	}

	// Positive control on the same server and buffer: an ordinary request does
	// reach the middleware, so an empty buffer above means "the guard answered
	// first", not "the logger was never attached".
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz: status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("X-Request-Id") == "" {
		t.Error("/healthz: X-Request-Id is empty; the request-ID middleware is not in the chain")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("/healthz: Content-Security-Policy is empty; the security headers are not in the chain")
	}
	if !strings.Contains(logs.String(), "msg=request") {
		t.Errorf("/healthz: no access-log line; the logging middleware is not in the chain\n%s", logs.String())
	}
}

// A webhook path that the guard blocks can never receive a delivery, so the
// validator refuses it. One list of paths drives both: Validate, and a request
// to the running guard. /metrics is refused even when it is published. #355 #424
//
// Since #503 the validator refuses a superset of the guard's list: three rows
// below are also invalid in FORM (an empty segment, a percent-encoded letter,
// a percent-encoded slash), so the router cannot register them or deliver to
// them even when the guard lets them through — the form rule refuses them
// whatever the flags are, and the request branch of those rows runs on the
// substituted /api/webhook.
func TestWebhookPath_GuardAndValidatorShareOneList(t *testing.T) {
	const metrics, health, free = "metrics", "health", "free"
	paths := map[string]string{
		"/metrics": metrics, "/metrics/": metrics, "//metrics": metrics, "/%6Detrics": metrics,
		"/healthz": health, "/healthz/": health, "//healthz": health, "/%68ealthz": health,
		"/readyz": health, "/readyz/content": health, "/readyz%2Fcontent": health,
		"/api/webhook": free, "/metrics-hook": free, "/metrics/hook": free, "/api/metrics": free,
		"/healthz-hook": free, "/healthz/hook": free,
	}
	formInvalid := map[string]bool{
		"//healthz": true, "/%68ealthz": true, "/readyz%2Fcontent": true,
	}
	for _, flags := range []struct{ private, public bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		for target, kind := range paths {
			t.Run(fmt.Sprintf("private=%t public=%t %s", flags.private, flags.public, target), func(t *testing.T) {
				refused := kind == metrics || kind == health && flags.private || formInvalid[target]
				blocked := kind == metrics && !flags.public || kind == health && flags.private

				cfg := defaultTestConfig()
				cfg.Sync.Webhook.Secret = strings.Repeat("k", 32)
				cfg.Sync.Webhook.Path = target
				cfg.Server.PrivateHealth, cfg.Server.MetricsPublic = flags.private, flags.public
				cfg.Server.OpsPort = 19120
				if err := config.Validate(cfg); (err != nil) != refused {
					t.Errorf("Validate: %v, want refused=%t", err, refused)
				}

				// A refused path is never registered, because the process stops
				// first. net/http cannot register an unclean one at all.
				registered := !refused && !strings.HasPrefix(target, "//")
				if !registered {
					cfg.Sync.Webhook.Path = "/api/webhook"
				}
				var logs bytes.Buffer
				s := New(cfg, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
				s.RegisterRoutes(testRouteOptions())

				if blocked {
					assertCheap404(t, s, &logs, http.MethodPost, target)
					return
				}
				rec := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, nil))
				if rec.Body.String() == "not found\n" {
					t.Error("the guard blocks the path")
				}
				if registered && rec.Body.String() != "webhook" {
					t.Errorf("status %d, body %q: the delivery did not reach the webhook handler", rec.Code, rec.Body.String())
				}
			})
		}
	}
}

// The two controls that decide what the public listener answers are independent,
// and every combination has a meaning: private health hides the health endpoints,
// metrics_public publishes /metrics. The last row (both on) is a combination this
// release creates, and no other test covers it. #310
func TestPublicPathGuard_FlagCombinations(t *testing.T) {
	tests := []struct {
		name          string
		privateHealth bool
		metricsPublic bool
		wantMetrics   string // "cheap404" or "metrics"
		wantHealthz   string
	}{
		{"default", false, false, "cheap404", "ok"},
		{"metrics public", false, true, "metrics", "ok"},
		{"private health", true, false, "cheap404", "cheap404"},
		{"both", true, true, "metrics", "cheap404"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := defaultTestConfig()
			cfg.Server.MetricsPublic = tt.metricsPublic
			cfg.Server.PrivateHealth = tt.privateHealth
			if tt.privateHealth {
				// private_health requires an ops port.
				cfg.Server.OpsPort = 19120
			}
			s := New(cfg, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			s.RegisterRoutes(testRouteOptions())

			switch tt.wantMetrics {
			case "cheap404":
				assertCheap404(t, s, &logs, http.MethodGet, "/metrics")
			case "metrics":
				logs.Reset()
				rec := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("public /metrics: status = %d, want 200", rec.Code)
				}
				if body := rec.Body.String(); !strings.Contains(body, "go_goroutines") {
					t.Error("public /metrics: response has no prometheus metrics")
				}
			}

			switch tt.wantHealthz {
			case "ok":
				rec := httptest.NewRecorder()
				s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
				if rec.Code != http.StatusOK {
					t.Errorf("public /healthz: status = %d, want 200", rec.Code)
				}
			case "cheap404":
				assertCheap404(t, s, &logs, http.MethodGet, "/healthz")
			}
		})
	}
}

// The registration gate is the first of the two layers that keep /metrics off the
// public listener: with no opt-in the route is not in the mux at all, whatever the
// guard does. Asserting the mux directly is the only way to see it, because the
// guard answers the request either way. The /posts control proves the assertion
// can see a registered route. #310 #355
func TestMetricsRegistrationOnPublicMux(t *testing.T) {
	tests := []struct {
		name          string
		opsPort       int
		metricsPort   int
		metricsPublic bool
		wantPattern   string
	}{
		{"default", 0, 0, false, ""},
		{"ops port", 19110, 0, false, ""},
		{"metrics port alias", 0, 19110, false, ""},
		{"metrics public", 0, 0, true, "GET /metrics"},
		{"metrics public and ops port", 19110, 0, true, "GET /metrics"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultTestConfig()
			cfg.Server.OpsPort = tt.opsPort
			cfg.Server.MetricsPort = tt.metricsPort
			cfg.Server.MetricsPublic = tt.metricsPublic
			s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			s.RegisterRoutes(testRouteOptions())

			_, pattern := s.mux.Handler(httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if pattern != tt.wantPattern {
				t.Errorf("mux.Handler(GET /metrics) pattern = %q, want %q", pattern, tt.wantPattern)
			}
			// Control: the same call sees a route that is always registered.
			if _, control := s.mux.Handler(httptest.NewRequest(http.MethodGet, "/posts", nil)); control != "GET /posts" {
				t.Errorf("mux.Handler(GET /posts) pattern = %q, want %q (the assertion cannot see registrations)", control, "GET /posts")
			}
		})
	}
}

// One line, in every state, saying where /metrics is served — and the line must
// agree with what the two listeners actually answer. #310 #355
func TestNew_LogsMetricsExposure(t *testing.T) {
	tests := []struct {
		name        string
		opsPort     int
		metricsPort int
		metricsPub  bool
		wantLine    string
		wantPublic  int
		wantOpsNil  bool
	}{
		{
			name:       "nothing served",
			wantLine:   `level=INFO msg="metrics exposure" served=none public=false ops_port=0 hint="/metrics is off; to scrape it, set server.ops_port and let only your scraper reach that port"`,
			wantPublic: http.StatusNotFound,
			wantOpsNil: true,
		},
		{
			name:       "ops port",
			opsPort:    19110,
			wantLine:   `level=INFO msg="metrics exposure" served=ops public=false ops_port=19110`,
			wantPublic: http.StatusNotFound,
		},
		{
			name:        "deprecated metrics port alias",
			metricsPort: 19111,
			wantLine:    `level=INFO msg="metrics exposure" served=ops public=false ops_port=19111`,
			wantPublic:  http.StatusNotFound,
		},
		{
			name:       "public opt-in",
			metricsPub: true,
			wantLine:   `level=WARN msg="metrics exposure" served=public public=true ops_port=0 hint="anyone who can open the site can read /metrics; use server.ops_port instead of server.metrics_public"`,
			wantPublic: http.StatusOK,
			wantOpsNil: true,
		},
		{
			name:       "public opt-in and ops port",
			opsPort:    19110,
			metricsPub: true,
			wantLine:   `level=WARN msg="metrics exposure" served=public+ops public=true ops_port=19110 hint="anyone who can open the site can read /metrics; use server.ops_port instead of server.metrics_public"`,
			wantPublic: http.StatusOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			cfg := defaultTestConfig()
			cfg.Server.OpsPort = tt.opsPort
			cfg.Server.MetricsPort = tt.metricsPort
			cfg.Server.MetricsPublic = tt.metricsPub
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			s := New(cfg, logger)
			s.RegisterRoutes(testRouteOptions())

			if got := countWholeLinesIn(logs.String(), tt.wantLine); got != 1 {
				t.Fatalf("whole line appears %d times, want exactly 1:\n%s\nlog:\n%s", got, tt.wantLine, logs.String())
			}
			if got := strings.Count(logs.String(), "metrics exposure"); got != 1 {
				t.Errorf("\"metrics exposure\" appears %d times, want 1\n%s", got, logs.String())
			}

			rec := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if rec.Code != tt.wantPublic {
				t.Errorf("public /metrics: status = %d, want %d — the log line says otherwise", rec.Code, tt.wantPublic)
			}
			if tt.wantOpsNil {
				if s.OpsServer() != nil {
					t.Error("OpsServer() is not nil, but the line says no ops port is configured")
				}
				return
			}
			if s.OpsServer() == nil {
				t.Fatal("OpsServer() is nil, but the line says an ops port is configured")
			}
			rec = httptest.NewRecorder()
			s.opsServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if rec.Code != http.StatusOK {
				t.Errorf("ops /metrics: status = %d, want 200 — the line says /metrics is served there", rec.Code)
			}
		})
	}
}

func TestMetricsOnMainPort_WhenMetricsPublic(t *testing.T) {
	// Explicit opt-in: server.metrics_public serves /metrics on the public port.
	cfg := defaultTestConfig()
	cfg.Server.MetricsPublic = true

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if body := rec.Body.String(); !strings.Contains(body, "go_goroutines") {
		t.Error("expected prometheus metrics in response body")
	}
}

func TestMetricsOnMainPort_WhenMetricsPublicAndOpsPort(t *testing.T) {
	// metrics_public is additive: metrics stay on the ops listener and are also
	// served on the public port when explicitly requested.
	cfg := defaultTestConfig()
	cfg.Server.OpsPort = 19110
	cfg.Server.MetricsPublic = true

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	if s.OpsServer() == nil {
		t.Fatal("OpsServer() should not be nil when OpsPort > 0")
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("public /metrics: status = %d, want %d", rec.Code, http.StatusOK)
	}

	rec = httptest.NewRecorder()
	s.opsServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("ops /metrics: status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestMetricsNotOnMainPort_WhenSeparatePort(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 9090

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	// /metrics should NOT be on the main mux
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d (metrics must only be on the ops port)", rec.Code, http.StatusNotFound)
	}
}

func TestMetricsOnSeparatePort(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 19091

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	if s.OpsServer() == nil {
		t.Fatal("OpsServer() should not be nil when MetricsPort > 0")
	}

	// Start the ops server on a random port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.opsServer.Serve(ln)
	}()

	// Make a request through the main server first so blogflow_http_requests_total
	// counter has at least one labeled observation (otherwise the metric has no
	// data lines and won't appear in the Prometheus exposition output).
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	// Request /metrics on the metrics listener
	resp, err := http.Get(fmt.Sprintf("http://%s/metrics", ln.Addr().String()))
	if err != nil {
		t.Fatalf("failed to GET /metrics: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("/metrics status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("/metrics body read error: %v", err)
	}
	if !strings.Contains(string(body), "blogflow_http_requests_total") {
		t.Error("/metrics body missing expected BlogFlow metric blogflow_http_requests_total")
	}

	// Shut down ops server
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.opsServer.Shutdown(ctx); err != nil {
		t.Fatalf("ops server shutdown error: %v", err)
	}
	if err := <-errCh; err != nil && err != http.ErrServerClosed {
		t.Fatalf("ops server returned unexpected error: %v", err)
	}
}

func TestHealthzOnMetricsPort(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 19092

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())

	// Start ops server on a random port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.opsServer.Serve(ln)
	}()

	// /healthz should be available on the metrics port
	resp, err := http.Get(fmt.Sprintf("http://%s/healthz", ln.Addr().String()))
	if err != nil {
		t.Fatalf("failed to GET /healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz on metrics port: status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	body := make([]byte, 64)
	n, _ := resp.Body.Read(body)
	if got := string(body[:n]); got != "ok" {
		t.Errorf("/healthz body = %q, want %q", got, "ok")
	}

	// /healthz should also still be on the main port
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("/healthz on main port: status = %d, want %d", rec.Code, http.StatusOK)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.opsServer.Shutdown(ctx); err != nil {
		t.Fatalf("ops server shutdown error: %v", err)
	}
	if err := <-errCh; err != nil && err != http.ErrServerClosed {
		t.Fatalf("ops server returned unexpected error: %v", err)
	}
}

func TestPrivateHealth(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 19093
	cfg.Server.PrivateHealth = true

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())
	s.SetReady(true)

	// Health & readiness must NOT be reachable on the public listener — including
	// slash and query-string variants and non-GET methods — and each blocked
	// response carries Cache-Control: no-store and nosniff.
	blocked := []struct {
		method string
		target string
	}{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/readyz"},
		{http.MethodGet, "/readyz/content"},
		{http.MethodGet, "/healthz/"},           // trailing slash
		{http.MethodGet, "/readyz?strict=true"}, // query string
		{http.MethodHead, "/healthz"},           // non-GET method
	}
	for _, b := range blocked {
		req := httptest.NewRequest(b.method, b.target, nil)
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("public %s %s: status = %d, want %d", b.method, b.target, rec.Code, http.StatusNotFound)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("public %s %s: Cache-Control = %q, want %q", b.method, b.target, got, "no-store")
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("public %s %s: X-Content-Type-Options = %q, want %q", b.method, b.target, got, "nosniff")
		}
	}

	// Doubled-slash variant must also be intercepted. Set Path directly because
	// httptest.NewRequest parses a "//..." target as a scheme-relative URL.
	{
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.URL.Path = "//healthz"
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("public //healthz: status = %d, want %d", rec.Code, http.StatusNotFound)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("public //healthz: Cache-Control = %q, want %q", got, "no-store")
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("public //healthz: X-Content-Type-Options = %q, want %q", got, "nosniff")
		}
	}

	// They must be served on the internal ops (metrics) listener.
	checks := []struct {
		path string
		want int
	}{
		{"/healthz", http.StatusOK},
		{"/readyz", http.StatusOK},
		{"/readyz/content", http.StatusServiceUnavailable}, // no content checker configured
	}
	for _, c := range checks {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		s.opsServer.Handler.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("ops %s: status = %d, want %d", c.path, rec.Code, c.want)
		}
	}

	// Public content routes must still work.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("public /: status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestReadyzOnMetricsPort(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 19094 // PrivateHealth stays false — default behavior

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())
	s.SetReady(true)

	// /readyz and /readyz/content are served on the ops/metrics listener even
	// when private_health is off (matches the deployment-guide port matrix).
	cases := []struct {
		path string
		want int
	}{
		{"/healthz", http.StatusOK},
		{"/readyz", http.StatusOK},
		{"/readyz/content", http.StatusServiceUnavailable}, // no content checker configured
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		s.opsServer.Handler.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("metrics %s: status = %d, want %d", c.path, rec.Code, c.want)
		}
	}

	// With private_health off, they also remain on the public listener.
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("public /readyz: status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestHealthzOnOpsPort(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.OpsPort = 19095 // canonical ops port, no metrics_port alias

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.RegisterRoutes(testRouteOptions())
	s.SetReady(true)

	if s.opsServer == nil {
		t.Fatal("expected ops listener to be configured when ops_port is set")
	}
	if got := s.opsServer.Addr; got != ":19095" {
		t.Errorf("ops listener Addr = %q, want %q", got, ":19095")
	}

	// The ops listener serves metrics + health + readiness.
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		s.opsServer.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("ops %s: status = %d, want %d", p, rec.Code, http.StatusOK)
		}
	}

	// When a separate ops port is configured, /metrics is not on the main mux.
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("main /metrics: status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestOpsServer_NilWhenPortZero(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 0

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if s.OpsServer() != nil {
		t.Error("OpsServer() should be nil when MetricsPort is 0")
	}
}

func TestStartOps_NilWhenPortZero(t *testing.T) {
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 0

	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// StartOps should return nil immediately when no ops server
	if err := s.StartOps(); err != nil {
		t.Errorf("StartOps() = %v, want nil", err)
	}
}
