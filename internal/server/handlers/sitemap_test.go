package handlers_test

import (
	"encoding/xml"
	"html/template"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
)

func TestSitemapHandler(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(2)

	// Add a page.
	page := &content.Post{
		Slug:    "about",
		Summary: "About page",
		Content: template.HTML("<p>About</p>"), //nolint:gosec
	}
	page.Title = "About"
	page.Date = time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC)
	idx.Pages = append(idx.Pages, page)
	idx.PageBySlug["about"] = page

	h := handlers.NewSitemapHandler(handlers.NewDeps(cfg, idx, nil))

	req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if ct != "application/xml; charset=utf-8" {
		t.Fatalf("unexpected Content-Type: %s", ct)
	}

	var urlset handlers.URLSet
	if err := xml.Unmarshal(rec.Body.Bytes(), &urlset); err != nil {
		t.Fatalf("invalid sitemap XML: %v", err)
	}

	// home + 2 posts + 1 page = 4
	if len(urlset.URLs) != 4 {
		t.Fatalf("urls = %d, want 4", len(urlset.URLs))
	}

	// First URL is home page with lastmod from most recent post.
	if urlset.URLs[0].Loc != "https://example.com/" {
		t.Errorf("home loc = %q", urlset.URLs[0].Loc)
	}
	if urlset.URLs[0].Priority != "1.0" {
		t.Errorf("home priority = %q, want 1.0", urlset.URLs[0].Priority)
	}
	if urlset.URLs[0].LastMod != "2025-01-15" {
		t.Errorf("home lastmod = %q, want 2025-01-15", urlset.URLs[0].LastMod)
	}

	// Posts.
	if urlset.URLs[1].Loc != "https://example.com/posts/post-1" {
		t.Errorf("post loc = %q", urlset.URLs[1].Loc)
	}
	if urlset.URLs[1].LastMod != "2025-01-15" {
		t.Errorf("post-1 lastmod = %q, want 2025-01-15", urlset.URLs[1].LastMod)
	}

	// Page. Static pages are served at /pages/{slug}; a bare /{slug} 404s.
	if urlset.URLs[3].Loc != "https://example.com/pages/about" {
		t.Errorf("page loc = %q", urlset.URLs[3].Loc)
	}
}

// TestSitemapHandler_EscapesSlugs covers slugs that are legal front matter
// (a plain path segment) but illegal in a raw URL path: '?', '#', spaces and
// '<' must be percent-encoded so the emitted <loc> stays a parseable URL.
func TestSitemapHandler_EscapesSlugs(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(0)
	base := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)

	postSlugs := []string{"hello?world", "a b", "c#d", "<angle>", "100%"}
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
		idx.Pages = append(idx.Pages, p)
		idx.PageBySlug[slug] = p
	}

	h := handlers.NewSitemapHandler(handlers.NewDeps(cfg, idx, nil))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))

	var urlset handlers.URLSet
	if err := xml.Unmarshal(rec.Body.Bytes(), &urlset); err != nil {
		t.Fatalf("invalid sitemap XML: %v", err)
	}

	// home + 5 posts + 2 pages
	if len(urlset.URLs) != 8 {
		t.Fatalf("urls = %d, want 8", len(urlset.URLs))
	}

	wantPosts := []string{
		"https://example.com/posts/hello%3Fworld",
		"https://example.com/posts/a%20b",
		"https://example.com/posts/c%23d",
		"https://example.com/posts/%3Cangle%3E",
		"https://example.com/posts/100%25",
	}
	for i, want := range wantPosts {
		if got := urlset.URLs[i+1].Loc; got != want {
			t.Errorf("post %d loc = %q, want %q", i, got, want)
		}
	}

	wantPages := []string{
		"https://example.com/pages/about",
		"https://example.com/pages/contact%20us",
	}
	for i, want := range wantPages {
		if got := urlset.URLs[i+6].Loc; got != want {
			t.Errorf("page %d loc = %q, want %q", i, got, want)
		}
	}
}

func TestSitemapHandler_Empty(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(0)
	h := handlers.NewSitemapHandler(handlers.NewDeps(cfg, idx, nil))

	req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	var urlset handlers.URLSet
	if err := xml.Unmarshal(rec.Body.Bytes(), &urlset); err != nil {
		t.Fatalf("invalid sitemap XML: %v", err)
	}
	// Only home URL.
	if len(urlset.URLs) != 1 {
		t.Fatalf("urls = %d, want 1", len(urlset.URLs))
	}
	if urlset.URLs[0].Loc != "https://example.com/" {
		t.Errorf("home loc = %q", urlset.URLs[0].Loc)
	}
}
