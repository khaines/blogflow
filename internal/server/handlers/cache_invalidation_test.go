package handlers_test

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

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

// TestFeedHandler_RepeatedRequestsShareETag verifies the cache is actually hit:
// the same generation must produce a byte-identical body and ETag every time.
func TestFeedHandler_RepeatedRequestsShareETag(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, testIndex(3), nil)
	h := handlers.NewFeedHandler(deps)

	first := feedRequest(t, h, "")
	for range 3 {
		next := feedRequest(t, h, "")
		if next.Body.String() != first.Body.String() {
			t.Fatal("feed body changed between requests within one generation")
		}
		if got, want := next.Header().Get("ETag"), first.Header().Get("ETag"); got != want {
			t.Fatalf("ETag changed between requests: %q vs %q", got, want)
		}
		if got, want := next.Header().Get("Last-Modified"), first.Header().Get("Last-Modified"); got != want {
			t.Fatalf("Last-Modified changed between requests: %q vs %q", got, want)
		}
	}
}

// TestFeedHandler_EmptyIndexETagStableAcrossRequests verifies that the
// time-based "updated" fallback for an empty index no longer makes the ETag
// change on every request.
func TestFeedHandler_EmptyIndexETagStableAcrossRequests(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, testIndex(0), nil)
	h := handlers.NewFeedHandler(deps)

	first := feedRequest(t, h, "")
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag missing")
	}
	// A conditional request with the ETag must now return 304 rather than a
	// freshly timestamped 200 body.
	if rec := feedRequest(t, h, etag); rec.Code != http.StatusNotModified {
		t.Fatalf("empty-index conditional request status = %d, want 304", rec.Code)
	}
}

// TestFeedAndSitemapHandler_ConcurrentReloads exercises feed and sitemap
// requests racing with snapshot swaps. Every response must be internally
// consistent (a body from exactly one published generation), and the run must
// be race-free under -race.
func TestFeedAndSitemapHandler_ConcurrentReloads(t *testing.T) {
	cfg := testConfig()
	deps := handlers.NewDeps(cfg, testIndex(1), nil)
	feed := handlers.NewFeedHandler(deps)
	sitemap := handlers.NewSitemapHandler(deps)

	// validEntries is the set of post counts each generation can produce.
	validCounts := map[int]bool{1: true, 2: true, 4: true}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	wg.Add(1)
	go func() {
		defer wg.Done()
		counts := []int{2, 4, 1}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			deps.SetIndex(testIndex(counts[i%len(counts)]))
		}
	}()

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				rec := feedRequest(t, feed, "")
				var f handlers.AtomFeed
				if err := xml.Unmarshal(rec.Body.Bytes(), &f); err != nil {
					t.Errorf("feed XML: %v", err)
					return
				}
				if !validCounts[len(f.Entries)] {
					t.Errorf("feed entries = %d, not a published generation", len(f.Entries))
					return
				}

				rec = sitemapRequest(t, sitemap, "")
				var sm handlers.URLSet
				if err := xml.Unmarshal(rec.Body.Bytes(), &sm); err != nil {
					t.Errorf("sitemap XML: %v", err)
					return
				}
				if !validCounts[len(sm.URLs)-1] {
					t.Errorf("sitemap urls = %d, not a published generation", len(sm.URLs))
					return
				}
			}
		}()
	}

	// Let the reloader run while requests execute, then stop it.
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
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
