package handlers_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/khaines/blogflow"
	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/search"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// dateformatDeps builds Deps over the REAL embedded default theme (the shipped
// post-meta, list, search-result and search templates) with a layout source
// for displayDate. Search is enabled and the index is built, so all three
// surfaces render.
func dateformatDeps(t *testing.T, layout func() string, posts ...*content.Post) *handlers.Deps {
	t.Helper()
	eng, err := theme.NewEngine(blogflow.Defaults, theme.WithDateLayout(layout))
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	cfg := config.Default()
	cfg.Search.Enabled = true
	cfg.Search.MinQueryLength = 2
	idx := searchIndex(posts...)
	deps := handlers.NewDeps(cfg, idx, eng)
	deps.SetSearchEnabled(true)
	deps.SetSnapshot(1, idx, search.Build(context.Background(), idx, cfg.Search, 1))
	return deps
}

func mustDate(t *testing.T) time.Time {
	t.Helper()
	return time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC)
}

func renderSurface(t *testing.T, h http.HandlerFunc, target string, slug ...string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if len(slug) > 0 {
		req.SetPathValue("slug", slug[0])
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status = %d, want 200", target, rec.Code)
	}
	return rec.Body.String()
}

// A non-default layout reaches every claimed surface — the post page, the
// home list and the search results — while the datetime attribute keeps
// 2006-01-02 on all three.
func TestDateFormats_Surfaces(t *testing.T) {
	posts := []*content.Post{mkSearchPost("a", "Alpha", []string{"go"}, 30, "<p>alpha body text</p>")}
	deps := dateformatDeps(t, func() string { return "2 January 2006" }, posts...)

	surfaces := map[string]string{
		"post":   renderSurface(t, handlers.PostHandler(deps), "/posts/a", "a"),
		"list":   renderSurface(t, handlers.ListHandler(deps), "/"),
		"search": renderSurface(t, handlers.SearchHandler(deps), "/search?q=alpha"),
	}
	// "2 January 2006" is a layout whose month is the reference month name:
	// for 2026-03-30 it prints "30 March 2026" — day and year positions the
	// default layout "March 30, 2026" does not produce.
	for name, body := range surfaces {
		if !strings.Contains(body, "30 March 2026") {
			t.Errorf("%s surface: the rendered date is not the configured layout:\n%s", name, body)
		}
		if !strings.Contains(body, `datetime="2026-03-30"`) {
			t.Errorf("%s surface: the datetime attribute changed:\n%s", name, body)
		}
		if strings.Contains(body, "March 30, 2026") {
			t.Errorf("%s surface: the default layout still prints:\n%s", name, body)
		}
	}
}

// The real config.Loader normalizes a value with no date layout before it can
// reach the templates: the output shows the default layout, never the value.
// This test kills both "normalization removed" and "source ignored".
func TestDateFormats_ConfigToOutput(t *testing.T) {
	var logs bytes.Buffer
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("content:\n  date_format: \"YYYY-MM-DD\"\n")},
	}
	loader := config.NewLoader(fsys, config.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}

	eng, err := theme.NewEngine(blogflow.Defaults,
		theme.WithDateLayout(func() string { return loader.Get().Content.DateFormat }))
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	cfg := loader.Get()
	idx := searchIndex(mkSearchPost("a", "Alpha", []string{"go"}, 30, "<p>alpha body text</p>"))
	deps := handlers.NewDeps(cfg, idx, eng)
	deps.SetSearchEnabled(true)
	deps.SetSnapshot(1, idx, search.Build(context.Background(), idx, cfg.Search, 1))

	surfaces := map[string]string{
		"post":   renderSurface(t, handlers.PostHandler(deps), "/posts/a", "a"),
		"list":   renderSurface(t, handlers.ListHandler(deps), "/"),
		"search": renderSurface(t, handlers.SearchHandler(deps), "/search?q=alpha"),
	}
	for name, body := range surfaces {
		if !strings.Contains(body, "March 30, 2026") {
			t.Errorf("%s: the default layout does not print for a no-layout value:\n%s", name, body)
		}
		if strings.Contains(body, "YYYY-MM-DD") {
			t.Errorf("%s: the refused value reached the page:\n%s", name, body)
		}
	}
	if n := strings.Count(logs.String(), "content.date_format has no date layout"); n != 1 {
		t.Errorf("WARN count = %d, want 1:\n%s", n, logs.String())
	}
}

// A reload that changes content.date_format applies to the next render of the
// SAME engine, with no template re-parse. A reload whose settings fail
// validation publishes nothing: the previous format still renders and no
// date_format WARN is logged.
func TestDateFormats_ReloadApplies(t *testing.T) {
	var logs bytes.Buffer
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("content:\n  date_format: \"2 January 2006\"\n")},
	}
	loader := config.NewLoader(fsys, config.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	eng, err := theme.NewEngine(blogflow.Defaults,
		theme.WithDateLayout(func() string { return loader.Get().Content.DateFormat }))
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}

	cfg := loader.Get()
	idx := searchIndex(mkSearchPost("a", "Alpha", []string{"go"}, 30, "<p>alpha body text</p>"))
	deps := handlers.NewDeps(cfg, idx, eng)
	deps.SetSearchEnabled(true)
	deps.SetSnapshot(1, idx, search.Build(context.Background(), idx, cfg.Search, 1))

	body := renderSurface(t, handlers.PostHandler(deps), "/posts/a", "a")
	if !strings.Contains(body, "30 March 2026") {
		t.Fatalf("first render lacks the first layout:\n%s", body)
	}

	// A reload to a second valid layout: the same engine answers the new one.
	fsys["site.yaml"] = &fstest.MapFile{Data: []byte("content:\n  date_format: \"2006-01-02\"\n")}
	if _, err := loader.Load(); err != nil {
		t.Fatalf("second Load: %v", err)
	}
	body = renderSurface(t, handlers.PostHandler(deps), "/posts/a", "a")
	if !strings.Contains(body, "2026-03-30") {
		t.Errorf("the render after the reload does not show the new layout:\n%s", body)
	}

	// A reload whose settings fail validation: the previous format still
	// renders, and the no-layout WARN is not logged even though the refused
	// file carries a no-layout value.
	fsys["site.yaml"] = &fstest.MapFile{Data: []byte("content:\n  date_format: \"YYYY-MM-DD\"\n  posts_per_page: 0\n")}
	if _, err := loader.Load(); err == nil {
		t.Fatal("Load with an invalid config succeeded, want a refusal")
	}
	body = renderSurface(t, handlers.PostHandler(deps), "/posts/a", "a")
	if !strings.Contains(body, "2026-03-30") {
		t.Errorf("a failed reload changed the rendered format:\n%s", body)
	}
	if strings.Contains(logs.String(), "content.date_format has no date layout") {
		t.Errorf("a failed-Validate reload logged the date_format WARN:\n%s", logs.String())
	}
}

// Companion: a partial that writes the date with .Date.Format keeps its own
// layout whatever the setting says — across a config change the same engine
// renders the same text.
func TestDateFormats_HardcodedPartialUnchanged(t *testing.T) {
	var logs bytes.Buffer
	fsys := fstest.MapFS{
		"site.yaml": &fstest.MapFile{Data: []byte("content:\n  date_format: \"2 January 2006\"\n")},
		"templates/base.html": &fstest.MapFile{
			Data: []byte(`{{block "content" .}}{{end}}`),
		},
		"templates/page.html": &fstest.MapFile{
			Data: []byte(`{{define "content"}}<time>{{.Date.Format "January 2, 2006"}}</time>{{end}}`),
		},
	}
	loader := config.NewLoader(fsys, config.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	if _, err := loader.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	eng, err := theme.NewEngine(fsys,
		theme.WithDateLayout(func() string { return loader.Get().Content.DateFormat }))
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	data := map[string]any{"Date": mustDate(t)}

	before, err := eng.RenderToString(context.Background(), "templates/page.html", data)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	fsys["site.yaml"] = &fstest.MapFile{Data: []byte("content:\n  date_format: \"2006-01-02\"\n")}
	if _, err := loader.Load(); err != nil {
		t.Fatalf("second Load: %v", err)
	}
	after, err := eng.RenderToString(context.Background(), "templates/page.html", data)
	if err != nil {
		t.Fatalf("render after the config change: %v", err)
	}
	if before != after {
		t.Errorf("a hardcoded partial changed across the config change:\nbefore: %s\nafter:  %s", before, after)
	}
	if !strings.Contains(after, "March 30, 2026") {
		t.Errorf("the hardcoded layout does not print: %s", after)
	}
}

// A layout the setting keeps but that holds HTML metacharacters is escaped by
// html/template on every surface: the raw metacharacters from the layout never
// reach the page.
func TestDateFormats_EscapedLayout(t *testing.T) {
	posts := []*content.Post{mkSearchPost("a", "Alpha", []string{"go"}, 30, "<p>alpha body text</p>")}
	deps := dateformatDeps(t, func() string { return `2006"<script>` }, posts...)

	surfaces := map[string]string{
		"post":   renderSurface(t, handlers.PostHandler(deps), "/posts/a", "a"),
		"list":   renderSurface(t, handlers.ListHandler(deps), "/"),
		"search": renderSurface(t, handlers.SearchHandler(deps), "/search?q=alpha"),
	}
	for name, body := range surfaces {
		if !strings.Contains(body, `2026&#34;&lt;script&gt;`) {
			t.Errorf("%s surface: the escaped date is missing:\n%s", name, body)
		}
		if strings.Contains(body, `2026"<script>`) {
			t.Errorf("%s surface: the layout reached the page raw:\n%s", name, body)
		}
	}
}
