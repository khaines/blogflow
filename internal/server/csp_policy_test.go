// End-to-end CSP tests: the header the middleware sets, and the two response
// shapes that handlers widen it for (Mermaid pages, static homepage).
package server

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// newPolicyTestServer wires real content handlers (not stubs) so the handler's
// CSP override and the middleware's CSP floor are exercised together.
func newPolicyTestServer(t *testing.T, cfg *config.Config, posts []*content.Post, homepage string) *Server {
	t.Helper()

	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	for _, p := range posts {
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[p.Slug] = p
	}

	tmplFS := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head></head><body>{{block "content" .}}{{end}}</body></html>`),
		},
		"templates/post.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}{{.Post.Content}}{{end}}`),
		},
		"templates/list.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}list{{end}}`),
		},
		"templates/404.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}not found{{end}}`),
		},
	}
	eng, err := theme.NewEngine(tmplFS)
	if err != nil {
		t.Fatalf("creating theme engine: %v", err)
	}

	cfg.Site.Homepage = homepage
	deps := handlers.NewDeps(cfg, idx, eng)
	deps.Overlay = fstest.MapFS{
		"index.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head><style>body{color:red}</style></head><body><script>1</script></body></html>`),
		},
	}

	s := New(cfg, nil)
	opts := testRouteOptions()
	opts.HomeHandler = handlers.HomeHandler(deps)
	opts.PostHandler = handlers.PostHandler(deps)
	opts.PageHandler = handlers.PageHandler(deps)
	opts.ListHandler = handlers.ListHandler(deps)
	opts.PostsListHandler = handlers.PostsListHandler(deps)
	opts.TagHandler = handlers.TagHandler(deps)
	opts.SearchHandler = handlers.SearchHandler(deps)
	s.RegisterRoutes(opts)
	return s
}

func policyTestPost(slug string, body template.HTML) *content.Post {
	return &content.Post{
		FrontMatter: content.FrontMatter{Title: "Post " + slug, Date: time.Now()},
		Slug:        slug,
		Content:     body,
	}
}

func TestCSPMermaidPageWidensInlineStyles(t *testing.T) {
	t.Parallel()
	cfg := defaultTestConfig()
	cfg.Feed.Enabled = false
	posts := []*content.Post{
		policyTestPost("diagram", template.HTML(`<pre><code class="language-mermaid">graph TD; A--&gt;B</code></pre>`)), //nolint:gosec // test data
	}
	s := newPolicyTestServer(t, cfg, posts, "post_list")

	req := httptest.NewRequest(http.MethodGet, "/posts/diagram", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	cspHeader := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(cspHeader, "style-src 'self' 'unsafe-inline'") {
		t.Errorf("Mermaid page must allow inline styles: %s", cspHeader)
	}
	if strings.Contains(cspHeader, "script-src 'self' 'unsafe-inline'") {
		t.Errorf("Mermaid page must not allow inline scripts: %s", cspHeader)
	}
}

func TestCSPPlainPageKeepsStrictPolicy(t *testing.T) {
	t.Parallel()
	cfg := defaultTestConfig()
	cfg.Feed.Enabled = false
	posts := []*content.Post{policyTestPost("plain", `<p>hello</p>`)}
	s := newPolicyTestServer(t, cfg, posts, "post_list")

	req := httptest.NewRequest(http.MethodGet, "/posts/plain", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	cspHeader := rec.Header().Get("Content-Security-Policy")
	if strings.Contains(cspHeader, "'unsafe-inline'") {
		t.Errorf("page without Mermaid must keep the strict policy: %s", cspHeader)
	}
}

func TestCSPStaticHomepageIsRelaxedNotRemoved(t *testing.T) {
	t.Parallel()
	cfg := defaultTestConfig()
	cfg.Feed.Enabled = false
	s := newPolicyTestServer(t, cfg, nil, "static:index.html")

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	cspHeader := rec.Header().Get("Content-Security-Policy")
	if cspHeader == "" {
		t.Fatal("static homepage must not drop the CSP header")
	}
	for _, want := range []string{
		"default-src 'self' https: data: blob:",
		"script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' https: data: blob:",
		"style-src 'self' 'unsafe-inline' https: data: blob:",
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self' https: mailto:",
		"frame-ancestors 'self'",
	} {
		if !strings.Contains(cspHeader, want) {
			t.Errorf("static homepage CSP missing %q: %s", want, cspHeader)
		}
	}
}
