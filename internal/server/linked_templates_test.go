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

	blogflow "github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/overlayfs"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// A post shows the partial of a linked templates directory; it never answers 500.
func TestLinkedPartialsServeAPost(t *testing.T) {
	themeDir, contentDir := t.TempDir(), t.TempDir()
	write := func(dir, name, body string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(themeDir, "shared/header.html", `{{define "partials/header.html"}}LINKED-PARTIAL{{end}}`)
	write(contentDir, "posts/hello.md", "---\ntitle: Hello\ndate: 2026-01-02\n---\nx\n")
	if err := os.MkdirAll(filepath.Join(themeDir, "templates"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../shared", filepath.Join(themeDir, "templates", "partials")); err != nil {
		t.Fatal(err)
	}

	overlay, err := overlayfs.NewFromPaths(themeDir, contentDir, "", blogflow.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := theme.NewEngine(overlay)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	idx, err := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, logger).Scan(overlay)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	deps := handlers.NewDeps(cfg, idx, engine)
	noop := func(http.ResponseWriter, *http.Request) {}
	srv := New(cfg, logger)
	srv.RegisterRoutes(RouteOptions{
		HomeHandler:      noop,
		ListHandler:      noop,
		PostsListHandler: noop,
		PostHandler:      handlers.PostHandler(deps),
		PageHandler:      noop,
		TagHandler:       noop,
		FeedHandler:      noop,
		SitemapHandler:   noop,
	})

	rec := httptest.NewRecorder()
	srv.httpServer.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/posts/hello", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "LINKED-PARTIAL") {
		t.Errorf("GET /posts/hello = %d, partial shown: %v", rec.Code, strings.Contains(rec.Body.String(), "LINKED-PARTIAL"))
	}
}
