package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestStaticOverlay_ContentTypeIsTheRequestedName pins what a link does to the
// content type: net/http picks it from Stat().Name(), so the handle and the
// Stat must report the address that was requested, not the name the link led to.
// Without it, a theme's `site.css -> build/site.4f3a` would be served as
// text/plain and the browser would not apply it.
func TestStaticOverlay_ContentTypeIsTheRequestedName(t *testing.T) {
	content := t.TempDir()
	writeOverlayFile(t, filepath.Join(content, "build/site.4f3a"), "body{color:red}")
	writeOverlayFile(t, filepath.Join(content, "build/page.txt"), "<p>hello</p>")
	if err := os.MkdirAll(filepath.Join(content, "static"), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for link, target := range map[string]string{
		"static/site.css":  "build/site.4f3a",
		"static/page.html": "build/page.txt",
	} {
		if err := os.Symlink(filepath.Join("..", target), filepath.Join(content, link)); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}

	s := newTwoLayerStaticServer(t, "", content)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	rec := get("/static/site.css")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/site.css = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "text/css") {
		t.Fatalf("GET /static/site.css Content-Type = %q, want text/css", got)
	}
	if body := rec.Body.String(); body != "body{color:red}" {
		t.Fatalf("GET /static/site.css body = %q", body)
	}

	rec = get("/static/page.html")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/page.html = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "text/html") {
		t.Fatalf("GET /static/page.html Content-Type = %q, want text/html", got)
	}

	// A file reached a directory down is still served in full.
	rec = get("/static/site.css")
	if rec.Body.Len() != len("body{color:red}") {
		t.Fatalf("GET /static/site.css served %d bytes, want %d", rec.Body.Len(), len("body{color:red}"))
	}
}
