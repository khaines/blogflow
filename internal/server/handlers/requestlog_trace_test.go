package handlers_test

import (
	"context"
	"encoding/xml"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/khaines/blogflow/internal/content"
	blogotel "github.com/khaines/blogflow/internal/otel"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
	"go.opentelemetry.io/otel/trace"
)

// These tests pin the log correlation the guide promises: a line written while
// a request is served carries the request's trace ID. The captures wrap the
// default logger in the TraceHandler the binary installs (cmd/blogflow),
// because that handler is what puts the span's IDs on the line. No test here
// runs in parallel: the default logger is process-wide.

// knownTraceID is the trace ID of the span knownSpanCtx carries.
const knownTraceID = "aa0102030405060708090a0b0c0d0e0f"

// knownSpanCtx returns a context carrying a known, sampled span. These tests
// run without the otelhttp middleware, so they put the span in the request
// context themselves.
func knownSpanCtx() context.Context {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0xaa, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f},
		SpanID:     trace.SpanID{0xbb, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07},
		TraceFlags: trace.FlagsSampled,
	})
	return trace.ContextWithSpanContext(context.Background(), sc)
}

// cancelledSpanCtx returns a cancelled context that still carries the known
// span: cancellation does not clear values.
func cancelledSpanCtx() context.Context {
	ctx, cancel := context.WithCancel(knownSpanCtx())
	cancel()
	return ctx
}

// traceCapture swaps in a default logger wrapped in the production
// TraceHandler and restores the previous default when the test ends.
func traceCapture(t *testing.T) *homeLog {
	t.Helper()
	prev := slog.Default()
	log := &homeLog{}
	slog.SetDefault(slog.New(blogotel.TraceHandler(slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return log
}

// findLogLine returns the one captured line whose message is msg.
func findLogLine(t *testing.T, log *homeLog, msg string) string {
	t.Helper()
	var found string
	for _, line := range strings.Split(log.String(), "\n") {
		if strings.Contains(line, `msg="`+msg+`"`) {
			if found != "" {
				t.Fatalf("more than one line with msg=%q:\n%s", msg, log.String())
			}
			found = line
		}
	}
	if found == "" {
		t.Fatalf("no line with msg=%q:\n%s", msg, log.String())
	}
	return found
}

// wantTraceLine returns the one line with msg, requiring it to carry the known
// trace ID exactly once: a hand-written field beside the injected one would be
// a second occurrence.
func wantTraceLine(t *testing.T, log *homeLog, msg string) string {
	t.Helper()
	line := findLogLine(t, log, msg)
	if n := strings.Count(line, "trace_id="+knownTraceID); n != 1 {
		t.Fatalf("the %q line carries trace_id=%s %d times, want exactly 1:\n%s", msg, knownTraceID, n, line)
	}
	return line
}

// TestRequestLog_HomepageFallbackLinesCarryTraceID covers the WARN lines
// HomeHandler writes when it falls back to the post list.
func TestRequestLog_HomepageFallbackLinesCarryTraceID(t *testing.T) {
	tests := []struct {
		name string
		deps func(t *testing.T) *handlers.Deps
		msg  string
	}{
		{
			name: "page not found",
			deps: func(t *testing.T) *handlers.Deps {
				return testDepsWithHomepage(t, nil, nil, "page:missing")
			},
			msg: "homepage page not found, falling back to post list",
		},
		{
			name: "overlay not configured",
			deps: func(t *testing.T) *handlers.Deps {
				return testDepsWithHomepage(t, nil, nil, "static:index.html")
			},
			msg: "static homepage: overlay FS not configured, falling back to post list",
		},
		{
			name: "file not found",
			deps: func(t *testing.T) *handlers.Deps {
				deps := testDepsWithHomepage(t, nil, nil, "static:missing.html")
				deps.Overlay = fstest.MapFS{"present.txt": &fstest.MapFile{Data: []byte("x")}}
				return deps
			},
			msg: "static homepage file not found, falling back to post list",
		},
		{
			name: "refused link",
			deps: func(t *testing.T) *handlers.Deps {
				root := t.TempDir()
				writeHomeFile(t, filepath.Join(root, ".env"), "SECRET_TOKEN=home")
				if err := os.MkdirAll(filepath.Join(root, "docs"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../.env", filepath.Join(root, "docs/index.html")); err != nil {
					t.Fatal(err)
				}
				return staticHomeDeps(t, root, "docs/index.html")
			},
			msg: "static homepage refused, falling back to post list",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := traceCapture(t)
			req := httptest.NewRequestWithContext(knownSpanCtx(), http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			handlers.HomeHandler(tt.deps(t)).ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET / = %d, want 200 (the fallback list)", rec.Code)
			}
			wantTraceLine(t, log, tt.msg)
		})
	}
}

// TestRequestLog_RenderAbortedCarriesTraceID: the DEBUG line renderTemplate
// writes when the render fails because the client disconnected.
func TestRequestLog_RenderAbortedCarriesTraceID(t *testing.T) {
	log := traceCapture(t)
	deps := testDepsWithHomepage(t, []*content.Post{makePost("a", "Alpha", nil)}, nil, "")
	req := httptest.NewRequestWithContext(cancelledSpanCtx(), http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handlers.HomeHandler(deps).ServeHTTP(rec, req)
	wantTraceLine(t, log, "render aborted: client disconnected")
}

// TestRequestLog_TemplateRenderFailedCarriesTraceID: the ERROR line
// renderTemplate writes when a template fails to render. A page template that
// does not compile is recorded with its error at load time, so the engine
// loads and the failure happens per request.
func TestRequestLog_TemplateRenderFailedCarriesTraceID(t *testing.T) {
	log := traceCapture(t)
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(`{{block "content" .}}{{end}}`)},
		"templates/list.html": &fstest.MapFile{Data: []byte("{{{")},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	deps := handlers.NewDeps(testConfig(), testIndex(1), eng)
	req := httptest.NewRequestWithContext(knownSpanCtx(), http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handlers.HomeHandler(deps).ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET / = %d, want 500", rec.Code)
	}
	wantTraceLine(t, log, "template render failed")
}

// TestRequestLog_SearchIndexUnavailableCarriesTraceID: the ERROR line for an
// unavailable index is logged under the search.Query span, a child of the
// request's span in production: the trace ID matches the request line's, the
// span ID is the search span's. The test installs a real provider so that span
// is valid; a noop provider would leave it invalid and the line would carry no
// trace ID at all.
func TestRequestLog_SearchIndexUnavailableCarriesTraceID(t *testing.T) {
	rec := installSearchTracer(t)
	log := traceCapture(t)
	deps := searchDeps(t, false, sampleCorpus()...)
	resp := doSearch(t, deps, "/search?q=go")
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /search?q=go = %d, want 503", resp.Code)
	}
	spans := rec.querySpans(t, "search index unavailable")
	line := findLogLine(t, log, "search index unavailable")
	traceID := spans[0].SpanContext.TraceID().String()
	if !strings.Contains(line, "trace_id="+traceID) {
		t.Errorf("the line carries no trace_id=%s:\n%s", traceID, line)
	}
	if n := strings.Count(line, "trace_id="); n != 1 {
		t.Errorf("the line carries %d trace_id fields, want exactly 1:\n%s", n, line)
	}
}

// TestRequestLog_SearchRenderAbortedCarriesTraceID: the DEBUG line
// renderSearch writes when the render fails because the client disconnected.
func TestRequestLog_SearchRenderAbortedCarriesTraceID(t *testing.T) {
	installSearchTracer(t)
	log := traceCapture(t)
	deps := searchDeps(t, true, sampleCorpus()...)
	req := httptest.NewRequestWithContext(cancelledSpanCtx(), http.MethodGet, "/search?q=", nil)
	rec := httptest.NewRecorder()
	handlers.SearchHandler(deps)(rec, req)
	wantTraceLine(t, log, "search render aborted: client disconnected")
}

// TestRequestLog_SitemapTruncatedCarriesTraceID: the WARN the sitemap builder
// writes on a cache MISS, under the trace ID of the request that built it —
// the builder receives the building request's context. A later request served
// from the cache logs nothing. The sitemap always starts with the homepage
// URL, so 50,000 posts produce total=50001, one over the 50,000 cap.
func TestRequestLog_SitemapTruncatedCarriesTraceID(t *testing.T) {
	log := traceCapture(t)
	deps := handlers.NewDeps(testConfig(), testIndex(50_000), nil)
	req := httptest.NewRequestWithContext(knownSpanCtx(), http.MethodGet, "/sitemap.xml", nil)
	rec := httptest.NewRecorder()
	handlers.NewSitemapHandler(deps).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /sitemap.xml = %d, want 200", rec.Code)
	}
	var set handlers.URLSet
	if err := xml.Unmarshal(rec.Body.Bytes(), &set); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := len(set.URLs); got != 50_000 {
		t.Fatalf("URL set holds %d URLs, want the 50,000 cap", got)
	}
	line := wantTraceLine(t, log, "sitemap truncated")
	if !strings.Contains(line, "total=50001") || !strings.Contains(line, "max=50000") {
		t.Errorf("the line does not name total=50001 and max=50000:\n%s", line)
	}
}
