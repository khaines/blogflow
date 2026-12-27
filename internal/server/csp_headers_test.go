// End-to-end header tests: which policy and which cross-origin headers each
// response shape carries, and the one line the server logs about the policy at
// startup.
package server

import (
	"bytes"
	"html/template"
	"log/slog"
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

// cspRoutes builds a server whose handlers are real and whose content is a
// Mermaid post plus a plain one, with the given homepage.
func cspRoutes(t *testing.T, cfg *config.Config, homepage string) *Server {
	t.Helper()

	renderer := content.NewRenderer()
	mermaid, err := renderer.RenderString("```mermaid\ngraph TD; A-->B;\n```\n")
	if err != nil {
		t.Fatalf("rendering the Mermaid fixture: %v", err)
	}
	plain, err := renderer.RenderString("plain body\n")
	if err != nil {
		t.Fatalf("rendering the plain fixture: %v", err)
	}

	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}
	for _, p := range []*content.Post{
		{
			FrontMatter: content.FrontMatter{Title: "Diagram", Date: time.Now(), Tags: []string{"a"}},
			Slug:        "diagram",
			Content:     template.HTML(mermaid), //nolint:gosec // rendered by the production pipeline
		},
		{
			FrontMatter: content.FrontMatter{Title: "Plain", Date: time.Now(), Tags: []string{"a"}},
			Slug:        "plain",
			Content:     template.HTML(plain), //nolint:gosec // rendered by the production pipeline
		},
	} {
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[p.Slug] = p
		idx.ByTag["a"] = append(idx.ByTag["a"], p)
	}

	eng, err := theme.NewEngine(fstest.MapFS{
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
	})
	if err != nil {
		t.Fatalf("creating theme engine: %v", err)
	}

	cfg.Site.Homepage = homepage
	cfg.Feed.Enabled = false
	deps := handlers.NewDeps(cfg, idx, eng)
	deps.Overlay = fstest.MapFS{
		"index.html": &fstest.MapFile{
			Data: []byte(`<!DOCTYPE html><html><head><style>body{color:red}</style></head><body><script>1</script></body></html>`),
		},
	}

	s := New(cfg, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	opts := testRouteOptions()
	opts.HomeHandler = handlers.HomeHandler(deps)
	opts.PostHandler = handlers.PostHandler(deps)
	opts.PageHandler = handlers.PageHandler(deps)
	opts.ListHandler = handlers.ListHandler(deps)
	opts.PostsListHandler = handlers.PostsListHandler(deps)
	opts.TagHandler = handlers.TagHandler(deps)
	s.RegisterRoutes(opts)
	return s
}

func serve(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	s.httpServer.Handler.ServeHTTP(rec, req)
	return rec
}

// Every response shape carries the policy its class is documented to carry, and
// the cross-origin headers are pinned per class: COOP is same-origin everywhere
// except the static homepage, which allows its own pop-ups, and CORP is
// same-origin on every response in this table, also when
// server.cross_origin_resource_policy opens /static/ (#425).
func TestCSPPerPageClass(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	cfg.Server.CrossOriginResourcePolicy = "cross-origin"
	s := cspRoutes(t, cfg, "static:index.html")

	staticPage := csp.Policy(cfg, csp.StaticPage)
	strict := csp.Policy(cfg, csp.Strict)
	inline := csp.Policy(cfg, csp.InlineStyles)

	for _, tc := range []struct {
		path       string
		wantCSP    string
		wantCOOP   string
		label      string
		wantStatus int
	}{
		{"/posts/plain", strict, "same-origin", "a post without a diagram", http.StatusOK},
		{"/posts/diagram", inline, "same-origin", "a post with a diagram", http.StatusOK},
		{"/posts", strict, "same-origin", "the post list", http.StatusOK},
		{"/tags/a", strict, "same-origin", "a tag page", http.StatusOK},
		{"/nothing-here", strict, "same-origin", "the 404 page", http.StatusNotFound},
		{"/", staticPage, "same-origin-allow-popups", "the static homepage", http.StatusOK},
		{"/", staticPage, "same-origin-allow-popups", "the static homepage, cached", http.StatusOK},
	} {
		rec := serve(t, s, tc.path)
		if rec.Code != tc.wantStatus {
			t.Errorf("%s: status = %d, want %d", tc.label, rec.Code, tc.wantStatus)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != tc.wantCSP {
			t.Errorf("%s: Content-Security-Policy =\n  %s\nwant\n  %s", tc.label, got, tc.wantCSP)
		}
		if got := rec.Header().Get("Cross-Origin-Opener-Policy"); got != tc.wantCOOP {
			t.Errorf("%s: Cross-Origin-Opener-Policy = %q, want %q", tc.label, got, tc.wantCOOP)
		}
		if got := rec.Header().Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
			t.Errorf("%s: Cross-Origin-Resource-Policy = %q, want same-origin", tc.label, got)
		}
	}
}

// The static homepage falls back to the post list when the configured file is
// missing or refused. The fallback is a theme-rendered page, so it takes the
// strict policy and the ordinary COOP value back — the relaxed pair belongs to
// the operator's own HTML only.
func TestCSPStaticHomepageFallbackIsStrict(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	s := cspRoutes(t, cfg, "static:missing.html")

	rec := serve(t, s, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got, want := rec.Header().Get("Content-Security-Policy"), csp.Policy(cfg, csp.Strict); got != want {
		t.Errorf("fallback Content-Security-Policy =\n  %s\nwant\n  %s", got, want)
	}
	if got := rec.Header().Get("Cross-Origin-Opener-Policy"); got != "same-origin" {
		t.Errorf("fallback Cross-Origin-Opener-Policy = %q, want same-origin", got)
	}
}

// The Mermaid widening only ever touches style-src, and only for a response that
// really contains the rendered diagram.
func TestCSPMermaidWideningIsNarrow(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	s := cspRoutes(t, cfg, "static:index.html")
	got := serve(t, s, "/posts/diagram").Header().Get("Content-Security-Policy")

	for _, forbidden := range []string{
		"script-src 'self' 'unsafe-inline'",
		"connect-src 'self'",
		"frame-src",
	} {
		if strings.Contains(got, forbidden) {
			t.Errorf("the Mermaid widening must not add %q: %s", forbidden, got)
		}
	}
	if !strings.Contains(got, "style-src 'self' 'unsafe-inline'") {
		t.Errorf("the Mermaid page must allow inline styles: %s", got)
	}
}

// captureLogger returns a logger writing whole slog text lines into buf.
func captureLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// The startup line reports the effective lists, so an operator can see what the
// browser is told without reading the header. It is INFO in every state; the hint
// is only added while a list still allows any host.
func TestNew_LogsContentSecurityPolicyLine(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		mutate   func(*config.Config)
		wantLine string
	}{
		{
			name:   "defaults keep the hint",
			mutate: func(*config.Config) {},
			wantLine: `level=INFO msg="content security policy" img_src="'self' https: data:" ` +
				`font_src="'self' https:" style_src='self' upgrade_insecure_requests=false ` +
				`hint="visitors' browsers may load images or fonts from any host; to limit that, set BLOGFLOW_SERVER_CSP_IMG_SRC and BLOGFLOW_SERVER_CSP_FONT_SRC, then restart"`,
		},
		{
			name: "narrowed lists have no hint",
			mutate: func(c *config.Config) {
				c.Server.CSP.ImgSrc = []string{"'self'", "data:"}
				c.Server.CSP.FontSrc = []string{"'self'"}
			},
			wantLine: `level=INFO msg="content security policy" img_src="'self' data:" ` +
				`font_src='self' style_src='self' upgrade_insecure_requests=false`,
		},
		{
			name: "one named CDN host has no hint",
			mutate: func(c *config.Config) {
				c.Server.CSP.ImgSrc = []string{"'self'", "https://images.example.com"}
				c.Server.CSP.FontSrc = []string{"'self'", "https://fonts.example.com"}
			},
			wantLine: `level=INFO msg="content security policy" img_src="'self' https://images.example.com" ` +
				`font_src="'self' https://fonts.example.com" style_src='self' upgrade_insecure_requests=false`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := defaultTestConfig()
			tc.mutate(cfg)

			var buf bytes.Buffer
			New(cfg, captureLogger(&buf))

			if got := countLines(buf.String(), tc.wantLine); got != 1 {
				t.Errorf("the whole line appears %d times, want 1:\n  %s\nlog:\n%s", got, tc.wantLine, buf.String())
			}
			if got := strings.Count(buf.String(), `msg="content security policy"`); got != 1 {
				t.Errorf(`"content security policy" appears %d times, want exactly 1`, got)
			}
		})
	}
}

// countLines counts whole log lines equal to want, with the timestamp removed.
func countLines(out, want string) int {
	n := 0
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		if i := strings.Index(line, " level="); i >= 0 {
			line = line[i+1:]
		}
		if line == want {
			n++
		}
	}
	return n
}

// Only a diagram from a post or page allows inline styles (#428): Mermaid markup
// that a template writes does not, and a list does only if it prints the body of
// a diagram post. Real scanner, real handlers, real middleware.
func TestCSPMermaidFollowsTheContent(t *testing.T) {
	t.Parallel()

	const fence = "```mermaid\ngraph TD; A-->B;\n```\n"
	idx, err := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil).Scan(fstest.MapFS{
		"posts/plain.md":   {Data: []byte("---\ntitle: P\ndate: 2026-01-02\n---\ntext\n")},
		"posts/diagram.md": {Data: []byte("---\ntitle: D\ndate: 2026-01-01\n---\n" + fence)},
		"pages/about.md":   {Data: []byte("---\ntitle: A\n---\n" + fence)},
	})
	if err != nil {
		t.Fatalf("scanning: %v", err)
	}

	const markup = `<h2 class="mermaid">h</h2><p data-x='class="language-mermaid"'>p</p>` +
		`<div class="mermaid">graph TD</div><pre><code class="language-mermaid">graph TD</code></pre>`
	const summaries = `{{define "content"}}` + markup + `{{range .Posts}}{{.Summary}}{{end}}{{end}}`
	const fullPosts = `{{define "content"}}{{range .Posts}}{{.Content}}{{end}}{{end}}`

	for _, tc := range []struct {
		list, homepage, path string
		perPage              int
		diagram              bool
	}{
		{summaries, "post_list", "/posts/plain", 1, false},
		{summaries, "post_list", "/posts/diagram", 1, true},
		{summaries, "post_list", "/pages/about", 1, true},
		{summaries, "page:about", "/", 1, true},
		{summaries, "post_list", "/page/2", 1, false}, // lists the diagram post
		{summaries, "post_list", "/posts/missing", 1, false},
		{fullPosts, "post_list", "/", 1, false}, // prints the plain post
		{fullPosts, "post_list", "/page/2", 1, true},
		{fullPosts, "post_list", "/", 10, true}, // the diagram post is listed second
	} {
		cfg := defaultTestConfig()
		cfg.Site.Homepage = tc.homepage
		cfg.Content.PostsPerPage = tc.perPage
		eng, err := theme.NewEngine(fstest.MapFS{
			"templates/base.html": {Data: []byte(`<!DOCTYPE html><html><head></head><body>{{block "content" .}}{{end}}</body></html>`)},
			"templates/post.html": {Data: []byte(`{{define "content"}}` + markup + `{{.Post.Content}}{{end}}`)},
			"templates/page.html": {Data: []byte(`{{define "content"}}` + markup + `{{.Page.Content}}{{end}}`)},
			"templates/404.html":  {Data: []byte(`{{define "content"}}` + markup + `{{end}}`)},
			"templates/list.html": {Data: []byte(tc.list)},
		})
		if err != nil {
			t.Fatalf("creating theme engine: %v", err)
		}
		deps := handlers.NewDeps(cfg, idx, eng)
		s := New(cfg, slog.New(slog.DiscardHandler))
		opts := testRouteOptions()
		opts.HomeHandler = handlers.HomeHandler(deps)
		opts.ListHandler = handlers.ListHandler(deps)
		opts.PostHandler = handlers.PostHandler(deps)
		opts.PageHandler = handlers.PageHandler(deps)
		s.RegisterRoutes(opts)

		want := csp.Policy(cfg, csp.Strict)
		if tc.diagram {
			want = csp.Policy(cfg, csp.InlineStyles)
		}
		if got := serve(t, s, tc.path).Header().Get("Content-Security-Policy"); got != want {
			t.Errorf("%s (homepage %s, full posts %v, %d per page): Content-Security-Policy =\n  %s\nwant\n  %s",
				tc.path, tc.homepage, tc.list == fullPosts, tc.perPage, got, want)
		}
	}
}

// The startup line reports the gate's own answer, and the whole line is pinned:
// style_src from the operator, an https base_url (so upgrade_insecure_requests is
// true), and the hint while the default image and font lists are in place.
func TestNew_LogsStartupLineWithOperatorStyleSrc(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	cfg.Site.BaseURL = "https://blog.example.com"
	cfg.Server.TLSTerminated = false
	cfg.Server.CSP.StyleSrc = []string{"'self'", "'unsafe-inline'"}

	var buf bytes.Buffer
	New(cfg, captureLogger(&buf))

	want := `level=INFO msg="content security policy" img_src="'self' https: data:" ` +
		`font_src="'self' https:" style_src="'self' 'unsafe-inline'" upgrade_insecure_requests=true ` +
		`hint="visitors' browsers may load images or fonts from any host; to limit that, set BLOGFLOW_SERVER_CSP_IMG_SRC and BLOGFLOW_SERVER_CSP_FONT_SRC, then restart"`
	if got := countLines(buf.String(), want); got != 1 {
		t.Errorf("the whole line appears %d times, want 1:\n  %s\nlog:\n%s", got, want, buf.String())
	}
}
