package handlers_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/server/handlers"
)

// --------------- Feed caching tests ---------------

func TestFeedHandler_CacheHeaders(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(3)
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, idx, nil))

	req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q, want %q", cc, "public, max-age=3600")
	}
	if etag := rec.Header().Get("ETag"); etag == "" {
		t.Error("ETag header missing")
	}
	// No Last-Modified: the only date these documents could offer is the newest
	// post's, and comparing it to If-Modified-Since answered 304 for bodies that
	// had changed (#313).
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		t.Errorf("Last-Modified = %q, want no Last-Modified header", lm)
	}
}

func TestFeedHandler_ETag304(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(3)
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, idx, nil))

	// First request to obtain ETag.
	req1 := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)

	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag header missing from initial response")
	}

	// Conditional request with If-None-Match.
	req2 := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec2.Code)
	}
	if rec2.Body.Len() != 0 {
		t.Error("expected empty body on 304")
	}
}

// TestFeedHandler_IfModifiedSinceGetsTheWholeBody is
// TestFeedHandler_IfModifiedSince304 inverted. It used to assert a 304 that was
// wrong: the header carried the newest post's date, so editing a post or adding
// one with an older date answered "not modified" for a body that had changed.
// A date-only request now always gets the document, and it still carries no
// Last-Modified.
func TestFeedHandler_IfModifiedSinceGetsTheWholeBody(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(3)
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, idx, nil))

	// A date far in the future: the strongest possible "I have it already".
	future := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)

	req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	req.Header.Set("If-Modified-Since", future.UTC().Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("a date-only conditional request got %d, want 200 with the body", rec.Code)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("a 200 carried no body")
	}
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		t.Errorf("Last-Modified = %q, want no Last-Modified header", lm)
	}
}

func TestFeedHandler_IfModifiedSince200WhenNewer(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(3)
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, idx, nil))

	// Date well before the newest post.
	old := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	req.Header.Set("If-Modified-Since", old.UTC().Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

// --------------- Sitemap caching tests ---------------

func TestSitemapHandler_CacheHeaders(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(2)
	h := handlers.NewSitemapHandler(handlers.NewDeps(cfg, idx, nil))

	req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q, want %q", cc, "public, max-age=3600")
	}
	if etag := rec.Header().Get("ETag"); etag == "" {
		t.Error("ETag header missing")
	}
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		t.Errorf("Last-Modified = %q, want no Last-Modified header", lm)
	}
}

func TestSitemapHandler_ETag304(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(2)
	h := handlers.NewSitemapHandler(handlers.NewDeps(cfg, idx, nil))

	// First request to obtain ETag.
	req1 := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)

	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag header missing from initial response")
	}

	// Conditional request.
	req2 := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec2.Code)
	}
}

// TestSitemapHandler_IfModifiedSinceGetsTheWholeBody is
// TestSitemapHandler_IfModifiedSince304 inverted, for the same reason as the
// feed test above.
func TestSitemapHandler_IfModifiedSinceGetsTheWholeBody(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(2)
	h := handlers.NewSitemapHandler(handlers.NewDeps(cfg, idx, nil))

	future := time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)

	req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	req.Header.Set("If-Modified-Since", future.UTC().Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("a date-only conditional request got %d, want 200 with the body", rec.Code)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("a 200 carried no body")
	}
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		t.Errorf("Last-Modified = %q, want no Last-Modified header", lm)
	}
}

// --------------- RFC 7232 compliance tests ---------------

func TestFeedHandler_IfNoneMatchMultiValue(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(3)
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, idx, nil))

	// Get the real ETag.
	req1 := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	etag := rec1.Header().Get("ETag")

	// Send multi-value If-None-Match containing the real ETag.
	req2 := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	req2.Header.Set("If-None-Match", `"bogus", `+etag+`, "other"`)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusNotModified {
		t.Fatalf("expected 304 for multi-value If-None-Match, got %d", rec2.Code)
	}
}

// TestFeedHandler_WeakETagGets304 covers the form a compressing proxy puts on the
// wire: RFC 7232 §2.3.2 compares weakly, so W/"<etag>" must answer 304 for the
// strong tag the server issued.
func TestFeedHandler_WeakETagGets304(t *testing.T) {
	cfg := testConfig()
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, testIndex(3), nil))

	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/feed.xml", nil))
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("ETag header missing from the first response")
	}

	for _, header := range []string{"W/" + etag, `"other", W/` + etag} {
		req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
		req.Header.Set("If-None-Match", header)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Errorf("If-None-Match: %s answered %d, want 304", header, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("If-None-Match: %s carried a body", header)
		}
	}
}

func TestFeedHandler_IfNoneMatchWildcard(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(3)
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, idx, nil))

	req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	req.Header.Set("If-None-Match", "*")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 for wildcard If-None-Match, got %d", rec.Code)
	}
}

func TestFeedHandler_IfNoneMatchMiss_IgnoresIfModifiedSince(t *testing.T) {
	cfg := testConfig()
	idx := testIndex(3)
	h := handlers.NewFeedHandler(handlers.NewDeps(cfg, idx, nil))

	// Send mismatched ETag AND a future If-Modified-Since.
	// Per RFC 7232 §3.3, If-Modified-Since MUST be ignored when
	// If-None-Match is present. So the response MUST be 200.
	future := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)

	req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
	req.Header.Set("If-None-Match", `"wrong-etag"`)
	req.Header.Set("If-Modified-Since", future.UTC().Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 (ETag miss ignores IMS), got %d", rec.Code)
	}
}
