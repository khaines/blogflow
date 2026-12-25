package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// TestStaticOverlay_DotElementsAndUnreadableFiles pins over HTTP what a "." in a
// link target does and what a file the process may not read answers. A "." must
// not reach the caller's rule as "static/./main.css", and an unreadable public
// file is 403, as the deployment guide promises.
func TestStaticOverlay_DotElementsAndUnreadableFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("mode-000 fixtures say nothing when run as root")
	}
	content := t.TempDir()
	writeOverlayFile(t, filepath.Join(content, "static/main.css"), "MAIN")
	writeOverlayFile(t, filepath.Join(content, "static/sub/a.css"), "SUB")
	writeOverlayFile(t, filepath.Join(content, "static/locked.css"), "LOCKED")
	writeOverlayFile(t, filepath.Join(content, "images/logo.svg"), "LOGO")
	if err := os.Chmod(filepath.Join(content, "static/locked.css"), 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	//nolint:gosec // G302: the file needs its read bit back before cleanup
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(content, "static/locked.css"), 0o600) })
	if err := os.MkdirAll(filepath.Join(content, "static"), 0o750 /* test fixture */); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for link, target := range map[string]string{
		"static/dot.css":       "./main.css",
		"static/middot.css":    "sub/./a.css",
		"static/dotdot.css":    "./sub/../main.css",
		"static/updot.svg":     "./../images/logo.svg",
		"static/dbl.css":       "sub//a.css",
		"static/dirdot":        "./sub",
		"static/tolocked.css":  "locked.css",
		"static/dotlocked.css": "./locked.css",
	} {
		if err := os.Symlink(target, filepath.Join(content, link)); err != nil {
			t.Fatalf("symlink %s: %v", link, err)
		}
	}

	s := newTwoLayerStaticServer(t, "", content)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	served := map[string]string{
		"/static/dot.css":      "MAIN",
		"/static/middot.css":   "SUB",
		"/static/dotdot.css":   "MAIN",
		"/static/updot.svg":    "LOGO",
		"/static/dbl.css":      "SUB",
		"/static/dirdot/a.css": "SUB",
	}
	for path, want := range served {
		rec := get(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		if rec.Body.String() != want {
			t.Fatalf("GET %s = %q, want %q", path, rec.Body.String(), want)
		}
	}

	// A layer directory the process may read but not enter is 403 too, not 500.
	noEnter := os.FileMode(0o444)
	restorable := os.FileMode(0o750)
	if err := os.Chmod(content, noEnter); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(content, restorable) })
	if rec := get("/static/main.css"); rec.Code != http.StatusForbidden {
		t.Fatalf("GET /static/main.css with a layer directory it may not enter = %d, want 403", rec.Code)
	}
	if err := os.Chmod(content, restorable); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	// A file the process may not read is 403, with and without a link, and with a
	// "." in the link's target.
	for _, path := range []string{"/static/locked.css", "/static/tolocked.css", "/static/dotlocked.css"} {
		rec := get(path)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s = %d %q, want 403", path, rec.Code, rec.Body.String())
		}
		if rec.Body.String() == "LOCKED" {
			t.Fatalf("GET %s served the file it may not read", path)
		}
	}
}
