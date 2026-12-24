package handlers_test

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"testing"

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// feedRequest performs one feed request through the handler.
func feedRequest(t *testing.T, h http.Handler, inm string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	if inm != "" {
		req.Header.Set("If-None-Match", inm)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// sitemapRequest performs one sitemap request through the handler.
func sitemapRequest(t *testing.T, h http.Handler, inm string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	if inm != "" {
		req.Header.Set("If-None-Match", inm)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestFeedHandler_ContentReloadInvalidatesCache verifies that a new snapshot
// generation (content reload) rebuilds the cached feed: a post added by the
// reload must appear, and the stale ETag must not produce a 304.
func TestFeedHandler_ContentReloadInvalidatesCache(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, testIndex(2), nil)
	h := handlers.NewFeedHandler(deps)

	before := feedRequest(t, h, "")
	if before.Code != http.StatusOK {
		t.Fatalf("initial status = %d", before.Code)
	}
	var first handlers.AtomFeed
	if err := xml.Unmarshal(before.Body.Bytes(), &first); err != nil {
		t.Fatalf("initial feed XML: %v", err)
	}
	if len(first.Entries) != 2 {
		t.Fatalf("initial entries = %d, want 2", len(first.Entries))
	}
	staleETag := before.Header().Get("ETag")

	// Content reload: a third post is published in a new generation.
	deps.SetIndex(testIndex(3))

	after := feedRequest(t, h, staleETag)
	if after.Code != http.StatusOK {
		t.Fatalf("status after reload = %d, want 200 (stale ETag must not 304)", after.Code)
	}
	var second handlers.AtomFeed
	if err := xml.Unmarshal(after.Body.Bytes(), &second); err != nil {
		t.Fatalf("feed XML after reload: %v", err)
	}
	if len(second.Entries) != 3 {
		t.Fatalf("entries after reload = %d, want 3", len(second.Entries))
	}
	if got := after.Header().Get("ETag"); got == staleETag {
		t.Fatalf("ETag did not change after a content reload (still %q)", got)
	}
}

// TestSitemapHandler_ContentReloadInvalidatesCache verifies the same cache
// invalidation contract for the sitemap.
func TestSitemapHandler_ContentReloadInvalidatesCache(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, testIndex(2), nil)
	h := handlers.NewSitemapHandler(deps)

	before := sitemapRequest(t, h, "")
	if before.Code != http.StatusOK {
		t.Fatalf("initial status = %d", before.Code)
	}
	var first handlers.URLSet
	if err := xml.Unmarshal(before.Body.Bytes(), &first); err != nil {
		t.Fatalf("initial sitemap XML: %v", err)
	}
	// home + 2 posts
	if len(first.URLs) != 3 {
		t.Fatalf("initial urls = %d, want 3", len(first.URLs))
	}
	staleETag := before.Header().Get("ETag")

	deps.SetIndex(testIndex(4))

	after := sitemapRequest(t, h, staleETag)
	if after.Code != http.StatusOK {
		t.Fatalf("status after reload = %d, want 200 (stale ETag must not 304)", after.Code)
	}
	var second handlers.URLSet
	if err := xml.Unmarshal(after.Body.Bytes(), &second); err != nil {
		t.Fatalf("sitemap XML after reload: %v", err)
	}
	// home + 4 posts
	if len(second.URLs) != 5 {
		t.Fatalf("urls after reload = %d, want 5", len(second.URLs))
	}
}

// TestFeedHandler_ReloadAfterThemeReload is a guard that a theme reload cannot
// pin a stale feed body: the feed cache is keyed on snapshot+config only, and a
// content reload still invalidates it.
func TestFeedHandler_ReloadAfterThemeReload(t *testing.T) {
	eng, err := theme.NewEngine(blogflow.Defaults)
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, testIndex(1), eng)
	h := handlers.NewFeedHandler(deps)

	if rec := feedRequest(t, h, ""); rec.Code != http.StatusOK {
		t.Fatalf("initial status = %d", rec.Code)
	}

	deps.SetIndex(testIndex(2))
	if err := eng.Reload(); err != nil {
		t.Fatalf("theme reload: %v", err)
	}

	rec := feedRequest(t, h, "")
	var f handlers.AtomFeed
	if err := xml.Unmarshal(rec.Body.Bytes(), &f); err != nil {
		t.Fatalf("feed XML: %v", err)
	}
	if len(f.Entries) != 2 {
		t.Fatalf("entries = %d, want 2 after content reload", len(f.Entries))
	}
}
