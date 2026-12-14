package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

// TestXMLCache_ReusesWithinGeneration verifies that repeated requests for the
// same (generation, config) pair build the document exactly once and reuse the
// cached body and ETag.
func TestXMLCache_ReusesWithinGeneration(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	var cache xmlCache
	var builds atomic.Int64

	build := func() ([]byte, time.Time, error) {
		builds.Add(1)
		return []byte("<doc>body</doc>"), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), nil
	}

	first, err := cache.get(1, cfg, build)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for range 5 {
		doc, err := cache.get(1, cfg, build)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if doc != first {
			t.Fatal("expected the cached document to be reused within a generation")
		}
		if doc.etag != first.etag {
			t.Fatalf("etag changed within generation: %q vs %q", doc.etag, first.etag)
		}
	}

	if got := builds.Load(); got != 1 {
		t.Fatalf("builds = %d, want 1", got)
	}
}

// TestXMLCache_InvalidatesOnGenerationChange verifies that a new snapshot
// generation rebuilds the document, so a content reload cannot serve a stale
// feed or sitemap.
func TestXMLCache_InvalidatesOnGenerationChange(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	var cache xmlCache
	var builds atomic.Int64

	build := func(body string) func() ([]byte, time.Time, error) {
		return func() ([]byte, time.Time, error) {
			builds.Add(1)
			return []byte(body), time.Time{}, nil
		}
	}

	first, err := cache.get(1, cfg, build("<doc>gen1</doc>"))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	second, err := cache.get(2, cfg, build("<doc>gen2</doc>"))
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	if string(second.body) != "<doc>gen2</doc>" {
		t.Fatalf("body after generation change = %q, want the rebuilt document", second.body)
	}
	if second.etag == first.etag {
		t.Fatal("etag should change when the rebuilt body changes")
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("builds = %d, want 2", got)
	}

	// The previous generation must not be served again for the new one.
	again, err := cache.get(2, cfg, build("<doc>should-not-build</doc>"))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if again != second {
		t.Fatal("expected the new generation's document to be reused")
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("builds = %d, want 2", got)
	}
}

// TestXMLCache_InvalidatesOnConfigChange verifies that publishing a new config
// pointer (a config reload) rebuilds the document even when the content
// generation is unchanged.
func TestXMLCache_InvalidatesOnConfigChange(t *testing.T) {
	t.Parallel()

	cfgA := config.Default()
	cfgB := config.Default()
	cfgB.Site.BaseURL = "https://changed.example.com"

	var cache xmlCache
	var builds atomic.Int64

	build := func() ([]byte, time.Time, error) {
		builds.Add(1)
		return []byte("<doc>x</doc>"), time.Time{}, nil
	}

	if _, err := cache.get(7, cfgA, build); err != nil {
		t.Fatalf("get: %v", err)
	}
	doc, err := cache.get(7, cfgB, build)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got := builds.Load(); got != 2 {
		t.Fatalf("builds = %d, want 2 after a config change", got)
	}
	if doc.cfg != cfgB {
		t.Fatal("cached document should record the config it was built from")
	}
}

// TestXMLCache_ConcurrentMissesBuildOnce verifies that a burst of concurrent
// misses for the same generation costs exactly one build and that every caller
// receives the same document.
func TestXMLCache_ConcurrentMissesBuildOnce(t *testing.T) {
	t.Parallel()

	cfg := config.Default()
	var cache xmlCache
	var builds atomic.Int64

	build := func() ([]byte, time.Time, error) {
		builds.Add(1)
		time.Sleep(5 * time.Millisecond)
		return []byte("<doc>slow</doc>"), time.Time{}, nil
	}

	const workers = 32
	docs := make([]*cachedXML, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			doc, err := cache.get(3, cfg, build)
			if err != nil {
				t.Errorf("get: %v", err)
				return
			}
			docs[i] = doc
		}()
	}
	wg.Wait()

	if got := builds.Load(); got != 1 {
		t.Fatalf("builds = %d, want 1 (concurrent misses must not each rebuild)", got)
	}
	for i, doc := range docs {
		if doc == nil || doc != docs[0] {
			t.Fatalf("worker %d got a different document", i)
		}
	}
}

// TestWriteCachedXML_ConditionalRequests verifies that the cached writer keeps
// the RFC 7232 conditional semantics (ETag precedence over Last-Modified).
func TestWriteCachedXML_ConditionalRequests(t *testing.T) {
	t.Parallel()

	doc := &cachedXML{
		body:    []byte("<doc>cached</doc>"),
		etag:    `"abc123"`,
		lastMod: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC),
	}

	t.Run("plain", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeCachedXML(rec, httptest.NewRequest(http.MethodGet, "/feed.xml", nil), "application/xml; charset=utf-8", doc)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Body.String() != "<doc>cached</doc>" {
			t.Fatalf("body = %q", rec.Body.String())
		}
		if got := rec.Header().Get("ETag"); got != doc.etag {
			t.Fatalf("ETag = %q, want %q", got, doc.etag)
		}
	})

	t.Run("etag match", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
		req.Header.Set("If-None-Match", doc.etag)
		rec := httptest.NewRecorder()
		writeCachedXML(rec, req, "application/xml; charset=utf-8", doc)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("status = %d, want 304", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("304 body should be empty, got %q", rec.Body.String())
		}
	})

	t.Run("etag miss ignores if-modified-since", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
		req.Header.Set("If-None-Match", `"other"`)
		req.Header.Set("If-Modified-Since", time.Now().UTC().Add(48*time.Hour).Format(http.TimeFormat))
		rec := httptest.NewRecorder()
		writeCachedXML(rec, req, "application/xml; charset=utf-8", doc)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (If-Modified-Since must be ignored)", rec.Code)
		}
		if rec.Body.String() != "<doc>cached</doc>" {
			t.Fatalf("body = %q", rec.Body.String())
		}
	})

	t.Run("if-modified-since not newer", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/feed.xml", nil)
		req.Header.Set("If-Modified-Since", doc.lastMod.Add(-time.Hour).Format(http.TimeFormat))
		rec := httptest.NewRecorder()
		writeCachedXML(rec, req, "application/xml; charset=utf-8", doc)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})
}

// TestEncodeXML_HeaderAndIndent locks in the document framing the cached
// bodies rely on (XML declaration plus two-space indentation).
func TestEncodeXML_HeaderAndIndent(t *testing.T) {
	t.Parallel()

	body, err := encodeXML(URLSet{URLs: []URL{{Loc: "https://example.com/"}}})
	if err != nil {
		t.Fatalf("encodeXML: %v", err)
	}
	got := string(body)
	if !strings.HasPrefix(got, "<?xml") {
		t.Fatalf("missing XML declaration: %q", got)
	}
	if !strings.Contains(got, "\n  <url>") {
		t.Fatalf("expected indented output, got %q", got)
	}
}

// TestTruncateQueryEcho_BoundsRunes pins the helper's bounds, including a
// multi-byte boundary so truncation never splits a rune.
func TestTruncateQueryEcho_BoundsRunes(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("é", 100)
	got := truncateQueryEcho(long)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated echo %q missing ellipsis", got)
	}
	if n := len([]rune(strings.TrimSuffix(got, "…"))); n != maxEchoedQueryRunes {
		t.Fatalf("kept %d runes, want %d", n, maxEchoedQueryRunes)
	}
	if strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("truncation split a rune: %q", got)
	}

	short := "short query"
	if got := truncateQueryEcho(short); got != short {
		t.Fatalf("short query changed: %q", got)
	}
}
