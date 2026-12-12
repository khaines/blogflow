package server

import (
	"encoding/xml"
	"html"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// sitemapRouteIndex builds an index with slugs that are legal front matter (a
// plain path segment) but not legal as a raw URL path segment, so every
// generated URL must be escaped to remain resolvable.
func sitemapRouteIndex() *content.Index {
	idx := &content.Index{
		BySlug:     make(map[string]*content.Post),
		ByTag:      make(map[string][]*content.Post),
		ByYear:     make(map[int][]*content.Post),
		PageBySlug: make(map[string]*content.Post),
	}

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	postSlugs := []string{"hello-world", "hello?world", "a b", "c#d", "<angle>"}
	for i, slug := range postSlugs {
		p := &content.Post{Slug: slug, Summary: "summary"}
		p.Title = "Post " + slug
		p.Date = base.AddDate(0, 0, -i)
		idx.Posts = append(idx.Posts, p)
		idx.BySlug[slug] = p
	}

	pageSlugs := []string{"about", "contact us"}
	for _, slug := range pageSlugs {
		p := &content.Post{Slug: slug, Summary: "summary"}
		p.Title = "Page " + slug
		p.Date = base
		idx.Pages = append(idx.Pages, p)
		idx.PageBySlug[slug] = p
	}

	return idx
}

// sitemapRouteTemplates is the minimal template set needed by the real content
// handlers so a resolved route renders instead of erroring.
func sitemapRouteTemplates(t *testing.T) *theme.Engine {
	t.Helper()
	tmplFS := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`{{block "content" .}}{{end}}`),
		},
		"templates/list.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}list:{{len .Posts}}{{end}}`),
		},
		"templates/post.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}post:{{.Post.Slug}}{{end}}`),
		},
		"templates/page.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}page:{{.Page.Slug}}{{end}}`),
		},
		"templates/404.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}404:{{.Title}}{{end}}`),
		},
	}
	eng, err := theme.NewEngine(tmplFS)
	if err != nil {
		t.Fatalf("theme.NewEngine: %v", err)
	}
	return eng
}

// TestSitemapURLsResolveToRoutes checks every <loc> in the generated sitemap
// against the real router: each URL must resolve to 200 and render the post or
// page it points at. This is the regression test for issue #325, where page
// URLs were emitted as baseURL/<slug> instead of baseURL/pages/<slug> and
// slugs were never escaped.
func TestSitemapURLsResolveToRoutes(t *testing.T) {
	t.Parallel()

	cfg := defaultTestConfig()
	cfg.Site.BaseURL = "https://example.com"
	cfg.Feed.Enabled = true

	idx := sitemapRouteIndex()
	deps := handlers.NewDeps(cfg, idx, sitemapRouteTemplates(t))

	srv := New(cfg, nil)
	opts := testRouteOptions()
	opts.HomeHandler = handlers.ListHandler(deps)
	opts.PostHandler = handlers.PostHandler(deps)
	opts.PageHandler = handlers.PageHandler(deps)
	opts.FeedHandler = handlers.NewFeedHandler(deps).ServeHTTP
	opts.SitemapHandler = handlers.NewSitemapHandler(deps).ServeHTTP
	srv.RegisterRoutes(opts)

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("sitemap status = %d, want 200", rec.Code)
	}

	var urlset handlers.URLSet
	if err := xml.Unmarshal(rec.Body.Bytes(), &urlset); err != nil {
		t.Fatalf("invalid sitemap XML: %v", err)
	}

	// home + 5 posts + 2 pages
	if len(urlset.URLs) != 8 {
		t.Fatalf("urls = %d, want 8", len(urlset.URLs))
	}

	var sawPost, sawPage bool
	for _, u := range urlset.URLs {
		if !strings.HasPrefix(u.Loc, cfg.Site.BaseURL+"/") {
			t.Errorf("loc %q does not start with base URL %q", u.Loc, cfg.Site.BaseURL)
			continue
		}

		res := httptest.NewRecorder()
		srv.httpServer.Handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, u.Loc, nil))
		if res.Code != http.StatusOK {
			t.Errorf("GET %s (from sitemap) = %d, want 200", u.Loc, res.Code)
			continue
		}

		body := res.Body.String()
		switch {
		case u.Loc == cfg.Site.BaseURL+"/":
			if !strings.Contains(body, "list:") {
				t.Errorf("GET %s did not render the post list, body = %q", u.Loc, body)
			}
		case strings.HasPrefix(u.Loc, cfg.Site.BaseURL+"/posts/"):
			sawPost = true
			want := "post:" + html.EscapeString(unescape(t, u.Loc, "/posts/"))
			if !strings.Contains(body, want) {
				t.Errorf("GET %s rendered %q, want it to contain %q", u.Loc, body, want)
			}
		case strings.HasPrefix(u.Loc, cfg.Site.BaseURL+"/pages/"):
			sawPage = true
			want := "page:" + html.EscapeString(unescape(t, u.Loc, "/pages/"))
			if !strings.Contains(body, want) {
				t.Errorf("GET %s rendered %q, want it to contain %q", u.Loc, body, want)
			}
		default:
			t.Errorf("unexpected sitemap loc %q", u.Loc)
		}
	}

	if !sawPost || !sawPage {
		t.Errorf("sitemap did not contain both post and page URLs (post=%t, page=%t)", sawPost, sawPage)
	}
}

// unescape decodes the escaped slug segment of a sitemap URL.
func unescape(t *testing.T, loc, prefix string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, loc, nil)
	slug, ok := strings.CutPrefix(req.URL.Path, prefix)
	if !ok || slug == "" {
		t.Fatalf("loc %q has no slug after prefix %q (path %q)", loc, prefix, req.URL.Path)
	}
	return slug
}
