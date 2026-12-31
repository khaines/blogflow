package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
	"github.com/prometheus/client_golang/prometheus"
)

// TestContentReloaderDropsRemovedViewSeries drives the real reloader and the
// real TagHandler and HomeHandler. The tag request spells the tag in mixed
// case, so the slug the recorder stores and the slug the prune calls live must
// agree; the homepage is a page, so its series proves the home live key.
// Removing the tagged post drops its tag series and keeps the live home
// series; removing the homepage page drops the home series too. The default
// registry is shared, so this test never runs in parallel.
func TestContentReloaderDropsRemovedViewSeries(t *testing.T) {
	files := fstest.MapFS{
		"posts/go.md":    {Data: []byte("---\ntitle: Go\ndate: 2026-01-02\ntags: [Go]\n---\nx\n")},
		"pages/about.md": {Data: []byte("---\ntitle: About\n---\nx\n")},
	}
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": {Data: []byte(`{{block "content" .}}{{end}}`)},
		"templates/post.html": {Data: []byte(`{{define "content"}}post{{end}}`)},
		"templates/page.html": {Data: []byte(`{{define "content"}}page{{end}}`)},
		"templates/list.html": {Data: []byte(`{{define "content"}}list{{end}}`)},
		"templates/404.html":  {Data: []byte(`{{define "content"}}not found{{end}}`)},
	})
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	cfg := config.Default()
	cfg.Site.Homepage = "page:about"
	scanner := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil)
	idx, err := scanner.Scan(files)
	if err != nil {
		t.Fatalf("initial scan: %v", err)
	}
	deps := handlers.NewDeps(cfg, idx, eng)
	reloader := newContentReloader(scanner, files, deps, nil, nil, slog.New(slog.DiscardHandler))

	// Record both series through the real handlers.
	tagRec := httptest.NewRecorder()
	tagReq := httptest.NewRequest(http.MethodGet, "/tags/Go", nil)
	tagReq.SetPathValue("tag", "Go")
	handlers.TagHandler(deps)(tagRec, tagReq)
	if tagRec.Code != http.StatusOK {
		t.Fatalf("GET /tags/Go = %d, want 200", tagRec.Code)
	}
	homeRec := httptest.NewRecorder()
	handlers.HomeHandler(deps)(homeRec, httptest.NewRequest(http.MethodGet, "/", nil))
	if homeRec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", homeRec.Code)
	}
	if !hasViewSeries(handlers.ContentTypeTag, "go") {
		t.Fatal("the tag series is not recorded before the reload")
	}
	if !hasViewSeries(handlers.ContentTypeHome, "about") {
		t.Fatal("the home series is not recorded before the reload")
	}

	// Record the post series too, then one no-op reload: a live tag and post
	// series must survive a reload that changes nothing, which is the live-set
	// contract the mixed-case /tags/Go row above only implies.
	postRec := httptest.NewRecorder()
	postReq := httptest.NewRequest(http.MethodGet, "/posts/go", nil)
	postReq.SetPathValue("slug", "go")
	handlers.PostHandler(deps)(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("GET /posts/go = %d, want 200", postRec.Code)
	}
	if !hasViewSeries(handlers.ContentTypePost, "go") {
		t.Fatal("the post series is not recorded before the no-op reload")
	}
	if err := reloader(); err != nil {
		t.Fatalf("the no-op reload: %v", err)
	}
	if !hasViewSeries(handlers.ContentTypeTag, "go") {
		t.Error("the live tag series did not survive the no-op reload")
	}
	if !hasViewSeries(handlers.ContentTypePost, "go") {
		t.Error("the live post series did not survive the no-op reload")
	}

	// Remove the tagged post: the tag leaves the index, so its series goes.
	delete(files, "posts/go.md")
	if err := reloader(); err != nil {
		t.Fatalf("reload after removing the post: %v", err)
	}
	if hasViewSeries(handlers.ContentTypeTag, "go") {
		t.Error("the tag series of the removed post survived the reload")
	}
	if !hasViewSeries(handlers.ContentTypeHome, "about") {
		t.Error("the live home series did not survive the reload")
	}

	// Remove the homepage page: the home series goes too.
	delete(files, "pages/about.md")
	if err := reloader(); err != nil {
		t.Fatalf("reload after removing the homepage page: %v", err)
	}
	if hasViewSeries(handlers.ContentTypeHome, "about") {
		t.Error("the home series survived the removal of its page")
	}
}

// hasViewSeries reports whether the default registry holds the series of one
// content type and slug.
func hasViewSeries(contentType, slug string) bool {
	fams, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return false
	}
	for _, fam := range fams {
		if fam.GetName() != "blogflow_content_views_total" {
			continue
		}
		for _, m := range fam.GetMetric() {
			var ctype, slugValue string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "type":
					ctype = lp.GetValue()
				case "slug":
					slugValue = lp.GetValue()
				}
			}
			if ctype == contentType && slugValue == slug {
				return true
			}
		}
	}
	return false
}
