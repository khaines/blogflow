package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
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
	// must not need inline styles. Pages that render Mermaid upgrade this
	// per-response (see handlers.renderTemplate).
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

func TestLoggingMiddleware_RequestURI(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg := defaultTestConfig()
	s := New(cfg, logger)
	s.RegisterRoutes(testRouteOptions())

	req := httptest.NewRequest(http.MethodGet, "/healthz?foo=bar", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	logged := buf.String()
	if !strings.Contains(logged, "/healthz?foo=bar") {
		t.Errorf("log should contain full RequestURI, got: %s", logged)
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

// --- Metrics port tests ---

func TestMetricsOnMainPort_Default(t *testing.T) {
	// When MetricsPort is 0 (default), /metrics should be registered on the main mux.
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "go_goroutines") {
		t.Error("expected prometheus metrics in response body")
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

	// Go 1.22 ServeMux returns 405 for unmatched method or 404 for unmatched path.
	// /metrics is not registered, so we expect 404 or 405 — definitely not 200.
	if rec.Code == http.StatusOK {
		t.Error("expected /metrics NOT to be on main mux when MetricsPort is set")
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
