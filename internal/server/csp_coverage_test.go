// CSP coverage gap tests per test-gap-analysis.md security requirements
// Addresses Critical item #1: CSP missing on non-HTML endpoints (404s, /metrics)
package server

import (
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
)

func newCSPTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := defaultTestConfig()
	cfg.Site.Title = "CSP Test Blog"
	cfg.Site.Description = "CSP coverage test blog"
	cfg.Site.BaseURL = "https://example.com"
	cfg.Site.Author.Name = "CSP Tester"
	cfg.Feed.Type = "atom"
	cfg.Feed.Items = 20
	// Opt in to public metrics: these tests assert headers on main-mux
	// endpoints, including /metrics (off by default since issue #310).
	cfg.Server.MetricsPublic = true

	s := New(cfg, nil)
	opts := testRouteOptions()
	deps := handlers.NewDeps(cfg, cspTestIndex(), nil)
	opts.FeedHandler = handlers.NewFeedHandler(deps).ServeHTTP
	opts.SitemapHandler = handlers.NewSitemapHandler(deps).ServeHTTP
	opts.StaticFS = fstest.MapFS{
		"css/main.css": {Data: []byte("body { color: #111; }\n")},
	}
	s.RegisterRoutes(opts)
	return s
}

func cspTestIndex() *content.Index {
	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	base := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	for i := range 2 {
		p := &content.Post{
			Slug:    fmt.Sprintf("csp-post-%d", i+1),
			Summary: fmt.Sprintf("Summary for CSP post %d", i+1),
			Content: template.HTML(fmt.Sprintf("<p>CSP content %d</p>", i+1)), //nolint:gosec
		}
		p.Title = fmt.Sprintf("CSP Post %d", i+1)
		p.Date = base.AddDate(0, 0, -i)
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[p.Slug] = p
	}
	return idx
}

func resultCSP(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	return res.Header.Get("Content-Security-Policy")
}

func assertCompleteCSP(t *testing.T, csp, endpoint string) {
	t.Helper()
	if csp == "" {
		t.Fatalf("CSP header missing on %s response", endpoint)
	}
	directives := []string{
		"default-src", "script-src", "style-src", "img-src", "font-src",
		"connect-src", "frame-ancestors", "base-uri", "form-action", "object-src",
	}
	for _, d := range directives {
		if !strings.Contains(csp, d) {
			t.Errorf("%s CSP missing directive: %s", endpoint, d)
		}
	}
}

func assertPrometheusBody(t *testing.T, endpoint, body string) {
	t.Helper()
	if body == "" {
		t.Fatalf("%s body is empty", endpoint)
	}
	if !strings.Contains(body, "# HELP") && !strings.Contains(body, "# TYPE") {
		t.Errorf("%s body does not contain valid Prometheus format markers (expected # HELP or # TYPE, got: %q)", endpoint, body[:min(200, len(body))])
	}
}

func TestCSPOn404(t *testing.T) {
	t.Parallel()
	s := newCSPTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/nonexistent-page", nil)
	resp := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(resp, req)
	assertCompleteCSP(t, resultCSP(t, resp), "404 handler")
	if n := resp.Code; n != http.StatusNotFound {
		t.Errorf("status = %d, want 404", n)
	}
}

func TestCSPOnSeparateMetricsPort(t *testing.T) {
	t.Parallel()
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 9090
	s := New(cfg, nil)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	resp := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(resp, req)
	csp := resultCSP(t, resp)
	if csp == "" {
		t.Fatal("CSP header missing on main server response when MetricsPort is set")
	}
}

// TestCSPViaMiddlewareOnOpsServer verifies that the dedicated ops
// port also carries security headers (CSP, X-Frame-Options, etc.) via the
// same middleware chain as the main server.
func TestCSPViaMiddlewareOnOpsServer(t *testing.T) {
	t.Parallel()
	cfg := defaultTestConfig()
	cfg.Server.MetricsPort = 9090
	s := New(cfg, nil)

	ms := s.OpsServer()
	if ms == nil {
		t.Fatal("OpsServer() should not be nil when MetricsPort > 0")
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	resp := httptest.NewRecorder()
	ms.Handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Errorf("/metrics status = %d, want %d", resp.Code, http.StatusOK)
	}

	assertPrometheusBody(t, "/metrics", resp.Body.String())

	assertCompleteCSP(t, resultCSP(t, resp), "/metrics (dedicated server)")

	// Also verify other security headers arrive identically on metrics port.
	wantHeaders := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "SAMEORIGIN",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
		"Permissions-Policy":     "camera=(), microphone=(), geolocation=(), payment=(), usb=(), browsing-topics=(), interest-cohort=()",
	}
	for key, want := range wantHeaders {
		got := resp.Header().Get(key)
		if got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestCSPDirectiveCompleteness(t *testing.T) {
	t.Parallel()
	s := newCSPTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	resp := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(resp, req)
	assertCompleteCSP(t, resultCSP(t, resp), "/")
}

func TestCSPOnMainMuxMetrics(t *testing.T) {
	t.Parallel()
	s := newCSPTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	resp := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Errorf("/metrics status = %d, want %d", resp.Code, http.StatusOK)
	}
	assertPrometheusBody(t, "/metrics", resp.Body.String())
	assertCompleteCSP(t, resultCSP(t, resp), "/metrics")
}

func TestCSPOnNonHTMLEndpoints(t *testing.T) {
	t.Parallel()
	s := newCSPTestServer(t)
	for _, tc := range []struct {
		name    string
		path    string
		want2xx bool
	}{
		{name: "feed", path: "/feed.xml", want2xx: true},
		{name: "sitemap", path: "/sitemap.xml", want2xx: true},
		{name: "readyz-content", path: "/readyz/content"},
		{name: "static", path: "/static/css/main.css"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			resp := httptest.NewRecorder()
			s.httpServer.Handler.ServeHTTP(resp, req)
			if tc.want2xx && (resp.Code < 200 || resp.Code >= 300) {
				t.Errorf("%s status = %d, want 2xx", tc.path, resp.Code)
			}
			assertCompleteCSP(t, resultCSP(t, resp), tc.path)
		})
	}
}

func TestCSPOnHealthzEndpoint(t *testing.T) {
	t.Parallel()
	s := newCSPTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	resp := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(resp, req)
	csp := resultCSP(t, resp)
	if csp == "" {
		t.Fatal("CSP header missing on /healthz response")
	}
}

func TestCSPOnReadyzEndpoint(t *testing.T) {
	t.Parallel()
	s := newCSPTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	resp := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(resp, req)
	csp := resultCSP(t, resp)
	if csp == "" {
		t.Fatal("CSP header missing on /readyz response")
	}
}
