package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/overlayfs"
)

// newTwoLayerStaticServer builds a server over a theme layer above a content
// layer, so a refusal in the higher layer and an answer in the lower one can be
// observed apart.
func newTwoLayerStaticServer(t *testing.T, theme, content string) *Server {
	t.Helper()
	ofs, err := overlayfs.NewFromPaths(theme, content, "", nil)
	if err != nil {
		t.Fatalf("NewFromPaths: %v", err)
	}
	view, err := ofs.PublicSub("static")
	if err != nil {
		t.Fatalf("PublicSub: %v", err)
	}
	s := New(defaultTestConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	opts := testRouteOptions()
	opts.StaticFS = view
	s.RegisterRoutes(opts)
	return s
}

// TestStaticOverlay_LinkFallThrough is the limit the design doc states: a link
// whose target does not exist falls through to the next layer, so the answer can
// show whether the target exists, but never returns the target's bytes.
func TestStaticOverlay_LinkFallThrough(t *testing.T) {
	get := func(s *Server, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	t.Run("lower layer answers", func(t *testing.T) {
		theme := t.TempDir()
		content := t.TempDir()
		writeOverlayFile(t, filepath.Join(theme, ".env"), "SECRET_TOKEN=theme")
		if err := os.MkdirAll(filepath.Join(theme, "static"), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink("../.env", filepath.Join(theme, "static/l")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		writeOverlayFile(t, filepath.Join(content, "static/l"), "LOWER")
		s := newTwoLayerStaticServer(t, theme, content)

		// The target exists: the higher layer refuses, and no bytes come out.
		rec := get(s, "/static/l")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("target present: GET /static/l = %d, want 404", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "SECRET_TOKEN") || strings.Contains(rec.Body.String(), "LOWER") {
			t.Fatalf("target present: body = %q, want no bytes", rec.Body.String())
		}

		// The target is gone: the link falls through and the lower layer answers.
		if err := os.Remove(filepath.Join(theme, ".env")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		rec = get(s, "/static/l")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "LOWER") {
			t.Fatalf("target removed: GET /static/l = %d %q, want the lower layer's bytes", rec.Code, rec.Body.String())
		}
	})

	t.Run("link outside the layer", func(t *testing.T) {
		outside := t.TempDir()
		writeOverlayFile(t, filepath.Join(outside, "file"), "OUTSIDE")
		theme := t.TempDir()
		content := t.TempDir()
		if err := os.MkdirAll(filepath.Join(theme, "static"), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(filepath.Join(outside, "file"), filepath.Join(theme, "static/out")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		writeOverlayFile(t, filepath.Join(content, "static/out"), "LOWER")
		s := newTwoLayerStaticServer(t, theme, content)

		rec := get(s, "/static/out")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("target present: GET /static/out = %d, want 404", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "OUTSIDE") || strings.Contains(rec.Body.String(), "LOWER") {
			t.Fatalf("target present: body = %q, want no bytes", rec.Body.String())
		}

		// A link out of the layer is refused where the walk resolves it, so the
		// answer does not change when the target it points at disappears: the
		// lower layer is never consulted, and the answer says nothing about
		// whether the target exists.
		if err := os.Remove(filepath.Join(outside, "file")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		rec = get(s, "/static/out")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("target removed: GET /static/out = %d, want 404", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "OUTSIDE") || strings.Contains(rec.Body.String(), "LOWER") {
			t.Fatalf("target removed: body = %q, want no bytes", rec.Body.String())
		}
	})

	t.Run("lower layer cannot be entered", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("mode-000 fixtures say nothing when run as root")
		}
		theme := t.TempDir()
		content := t.TempDir()
		writeOverlayFile(t, filepath.Join(theme, ".env"), "SECRET_TOKEN=theme")
		if err := os.MkdirAll(filepath.Join(theme, "static"), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink("../.env", filepath.Join(theme, "static/l")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		writeOverlayFile(t, filepath.Join(content, "static/l"), "LOWER")
		if err := os.Chmod(filepath.Join(content, "static"), 0o000); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		//nolint:gosec // G302: a directory needs its execute bit back before cleanup
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(content, "static"), 0o750) })
		s := newTwoLayerStaticServer(t, theme, content)

		rec := get(s, "/static/l")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("target present: GET /static/l = %d, want 404", rec.Code)
		}
		if err := os.Remove(filepath.Join(theme, ".env")); err != nil {
			t.Fatalf("remove: %v", err)
		}
		rec = get(s, "/static/l")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("target removed: GET /static/l = %d, want the lower layer's 403", rec.Code)
		}
	})
}
