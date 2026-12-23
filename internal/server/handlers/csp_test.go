// Content-Security-Policy behavior of the content handlers: the two response
// shapes that are allowed to differ from the strict default policy are pages
// that render Mermaid diagrams, and an operator-authored static homepage.
package handlers_test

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
	"github.com/khaines/blogflow/internal/csp"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// cspDeps builds Deps whose post/page templates render the post body verbatim,
// which is what the Mermaid detection looks at.
func cspDeps(t *testing.T, posts, pages []*content.Post, cfg *config.Config, homepage string) *handlers.Deps {
	t.Helper()

	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		Pages:      pages,
		PageBySlug: make(map[string]*content.Post),
	}
	for _, p := range posts {
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[p.Slug] = p
	}
	for _, p := range pages {
		idx.PageBySlug[p.Slug] = p
	}

	tmplFS := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head></head><body>{{block "content" .}}{{end}}</body></html>`),
		},
		"templates/post.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}{{.Post.Content}}{{end}}`),
		},
		"templates/page.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}{{.Page.Content}}{{end}}`),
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
	return handlers.NewDeps(cfg, idx, eng)
}

func cspPost(slug string, body template.HTML) *content.Post {
	return &content.Post{
		FrontMatter: content.FrontMatter{Title: "Post " + slug, Date: time.Now()},
		Slug:        slug,
		Content:     body,
	}
}

// renderedBody renders Markdown with the production renderer, so a Mermaid
// fixture is what the content pipeline really emits rather than hand-written
// HTML that happens to look like it.
func renderedBody(t *testing.T, md string) template.HTML {
	t.Helper()
	out, err := content.NewRenderer().RenderString(md)
	if err != nil {
		t.Fatalf("rendering fixture: %v", err)
	}
	return template.HTML(out) //nolint:gosec // rendered by the production pipeline
}

func TestPostWithMermaidGetsInlineStyles(t *testing.T) {
	t.Parallel()
	body := renderedBody(t, "```mermaid\ngraph TD; A-->B;\n```\n")
	deps := cspDeps(t, []*content.Post{cspPost("diagram", body)}, nil, config.Default(), "post_list")

	req := httptest.NewRequest(http.MethodGet, "/posts/diagram", nil)
	req.SetPathValue("slug", "diagram")
	rec := httptest.NewRecorder()

	// The server's middleware sets the strict policy first; the handler may only
	// widen it. Simulate that floor.
	defaultPolicy := csp.Policy(deps.LoadConfig(), csp.Strict)
	rec.Header().Set("Content-Security-Policy", defaultPolicy)

	handlers.PostHandler(deps)(rec, req)

	got := rec.Header().Get("Content-Security-Policy")
	if got == defaultPolicy {
		t.Fatalf("a page rendering Mermaid must widen style-src, still got the strict policy: %s", got)
	}
	if !strings.Contains(got, "style-src 'self' 'unsafe-inline'") {
		t.Errorf("Mermaid page CSP must allow inline styles: %s", got)
	}
	if strings.Contains(got, "script-src 'self' 'unsafe-inline'") {
		t.Errorf("Mermaid page CSP must not widen script-src: %s", got)
	}
}

func TestPostWithoutMermaidKeepsStrictPolicy(t *testing.T) {
	t.Parallel()
	deps := cspDeps(t, []*content.Post{cspPost("plain", renderedBody(t, "hello\n"))}, nil, config.Default(), "post_list")

	req := httptest.NewRequest(http.MethodGet, "/posts/plain", nil)
	req.SetPathValue("slug", "plain")
	rec := httptest.NewRecorder()

	strict := csp.Policy(deps.LoadConfig(), csp.Strict)
	rec.Header().Set("Content-Security-Policy", strict)

	handlers.PostHandler(deps)(rec, req)

	if got := rec.Header().Get("Content-Security-Policy"); got != strict {
		t.Errorf("a page without Mermaid must not touch the CSP, got: %s", got)
	}
}

func TestStaticHomeGetsRelaxedPolicy(t *testing.T) {
	t.Parallel()
	deps := cspDeps(t, nil, nil, config.Default(), "static:index.html")
	deps.Overlay = fstest.MapFS{
		"index.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head><style>body{color:red}</style></head><body><script>1</script></body></html>`),
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Security-Policy", csp.Policy(deps.LoadConfig(), csp.Strict))

	handlers.HomeHandler(deps)(rec, req)

	got := rec.Header().Get("Content-Security-Policy")
	if got == "" {
		t.Fatal("static homepage must not drop the CSP header")
	}
	// Relaxed: operator HTML may carry its own inline script/style and CDN CSS.
	for _, want := range []string{
		"script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' https: data: blob:",
		"style-src 'self' 'unsafe-inline' https: data: blob:",
		"default-src 'self' https: data: blob:",
		"object-src 'none'",
		"frame-ancestors 'self'",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("static homepage CSP missing %q: %s", want, got)
		}
	}
}

func TestStaticHomeCachedResponseKeepsRelaxedPolicy(t *testing.T) {
	t.Parallel()
	deps := cspDeps(t, nil, nil, config.Default(), "static:index.html")
	deps.Overlay = fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(`<p>cached</p>`)},
	}

	// First request populates the staticHTML cache, second reads it back.
	for i := range 2 {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Security-Policy", csp.Policy(deps.LoadConfig(), csp.Strict))
		handlers.HomeHandler(deps)(rec, req)

		got := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(got, "script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'") {
			t.Errorf("request %d: cached static homepage lost the relaxed CSP: %s", i+1, got)
		}
		if body := rec.Body.String(); body != `<p>cached</p>` {
			t.Errorf("request %d: body = %q", i+1, body)
		}
	}
}

func TestStaticHomeHonoursConfiguredHosts(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Server.CSP.ImgSrc = []string{"'self'"}
	deps := cspDeps(t, nil, nil, cfg, "static:index.html")
	deps.Overlay = fstest.MapFS{
		"index.html": &fstest.MapFile{Data: []byte(`<p>img</p>`)},
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handlers.HomeHandler(deps)(rec, req)

	got := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(got, "img-src 'self'") {
		t.Errorf("static homepage CSP should use the configured img-src: %s", got)
	}
	if strings.Contains(got, "img-src 'self' https:") {
		t.Errorf("static homepage CSP should not fall back to the permissive img-src: %s", got)
	}
}

// The widening is recognized from the rendered HTML, so text that merely looks
// like Mermaid markup must not widen anything: a post whose title, paragraph,
// code span or code block contains the literal attribute is still plain text,
// and html/template escapes it into &#34; on the way out.
func TestMermaidTextDoesNotWidenThePolicy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, md string }{
		{"paragraph", "Some text with class=\"mermaid\" in it.\n"},
		{"code span", "A `class=\"mermaid\"` span.\n"},
		{"code block", "```\nclass=\"mermaid\"\n```\n"},
		{"fenced with the class in the info string only", "```text\nclass=\"language-mermaid\"\n```\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			post := cspPost("plain", renderedBody(t, tc.md))
			post.Title = `class="mermaid"` // the title is text too
			deps := cspDeps(t, []*content.Post{post}, nil, config.Default(), "post_list")

			req := httptest.NewRequest(http.MethodGet, "/posts/plain", nil)
			req.SetPathValue("slug", "plain")
			rec := httptest.NewRecorder()
			strict := csp.Policy(deps.LoadConfig(), csp.Strict)
			rec.Header().Set("Content-Security-Policy", strict)

			handlers.PostHandler(deps)(rec, req)

			if got := rec.Header().Get("Content-Security-Policy"); got != strict {
				t.Errorf("text that looks like Mermaid must not widen the policy, got: %s", got)
			}
		})
	}
}

// The search page is the one place that renders what a visitor typed. It keeps
// the strict policy even when its own template contains Mermaid markup, because
// widening style-src there would turn any escaping bug into a CSS-injection
// channel on the most exposed page.
func TestSearchPageNeverWidens(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	cfg.Search.Enabled = true
	deps := cspDeps(t, nil, nil, cfg, "post_list")
	// A theme whose search template renders a diagram, which is the shape that
	// would widen a post.
	deps.Theme = cspThemeWithSearch(t)

	req := httptest.NewRequest(http.MethodGet, "/search?q=class%3D%22mermaid%22", nil)
	rec := httptest.NewRecorder()
	strict := csp.Policy(cfg, csp.Strict)
	rec.Header().Set("Content-Security-Policy", strict)

	handlers.SearchHandler(deps)(rec, req)

	if got := rec.Header().Get("Content-Security-Policy"); got != strict {
		t.Errorf("the search page must keep the strict policy, got: %s", got)
	}
}

// cspThemeWithSearch builds a theme whose search template renders Mermaid markup
// and whose base template is plain, so a test can prove the search page keeps the
// strict policy even when its own HTML looks like a diagram.
func cspThemeWithSearch(t *testing.T) *theme.Engine {
	t.Helper()
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head></head><body>{{block "content" .}}{{end}}</body></html>`),
		},
		"templates/search.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}<pre><code class="language-mermaid">graph TD; A--&gt;B</code></pre><p class="mermaid">x</p>{{end}}`),
		},
	})
	if err != nil {
		t.Fatalf("creating theme engine: %v", err)
	}
	return eng
}
