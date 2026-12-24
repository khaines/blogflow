package theme

import (
	"bytes"
	"context"
	"testing"
	"time"

	blogflow "github.com/khaines/blogflow"
)

// renderPostOnce renders a post page through the shipped default theme with the
// engine as loaded.
func renderPostOnce(tb testing.TB, e *Engine, buf *bytes.Buffer, data any) {
	tb.Helper()
	buf.Reset()
	if err := e.Render(context.Background(), buf, "templates/post.html", data); err != nil {
		tb.Fatalf("render: %v", err)
	}
}

// TestRenderDoesNotClonePerRequest guards the optimisation this change exists
// for. Cloning the parsed set before executing it (the behaviour of v0.5.0 and
// 55b1255) makes html/template re-run its escaping analysis on the base template,
// its partials and the page template: more than a thousand allocations per
// render against under two hundred here. The bound is generous (600) so ordinary
// template edits do not trip it, but it is far below a clone per render.
func TestRenderDoesNotClonePerRequest(t *testing.T) {
	e, err := NewEngine(blogflow.Defaults)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	data := postPageData()
	var buf bytes.Buffer

	// Warm up: the first execute performs the lazy escaping analysis.
	renderPostOnce(t, e, &buf, data)

	allocs := testing.AllocsPerRun(50, func() {
		renderPostOnce(t, e, &buf, data)
	})
	if allocs > 600 {
		t.Fatalf("%v allocations per render, want under 600: the parsed set is being cloned per request", allocs)
	}
	t.Logf("allocations per render = %v", allocs)
}

// BenchmarkRender renders a post page through the shipped default theme.
func BenchmarkRender(b *testing.B) {
	e, err := NewEngine(blogflow.Defaults)
	if err != nil {
		b.Fatalf("NewEngine: %v", err)
	}
	data := postPageData()
	var buf bytes.Buffer
	renderPostOnce(b, e, &buf, data) // pay the lazy escaping analysis once

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		if err := e.Render(context.Background(), &buf, "templates/post.html", data); err != nil {
			b.Fatalf("render: %v", err)
		}
	}
}

// TestEmbeddedDefaultsLogNoTemplateErrors verifies that the templates BlogFlow
// ships load without a single "page template failed to parse" line: a syntax
// error in a default page would otherwise only show up in a test that looks for
// it.
func TestEmbeddedDefaultsLogNoTemplateErrors(t *testing.T) {
	logs := captureLogs(t)
	if _, err := NewEngine(blogflow.Defaults); err != nil {
		t.Fatalf("the embedded default theme does not load: %v", err)
	}
	if n := logs.lines("page template failed to parse"); n != 0 {
		t.Fatalf("the embedded default theme logged %d template parse errors:\n%s", n, logs.buf.String())
	}
}

// postPageData returns template data close enough to a real post page for the
// shipped templates: every field the default base, header, footer and post
// templates read.
func postPageData() any {
	type social struct {
		Twitter string
	}
	type site struct {
		Title       string
		Description string
		BaseURL     string
		Language    string
		Social      social
	}
	type post struct {
		Title       string
		Slug        string
		Description string
		Image       string
		Content     any
		Summary     string
		Date        any
		Tags        []string
		ReadingTime int
	}
	return struct {
		Site       site
		Feed       struct{ Enabled bool }
		Post       post
		Posts      []post
		Title      string
		Search     struct{ Enabled bool }
		Pagination *struct{}
	}{
		Site: site{
			Title:       "BlogFlow",
			Description: "A test page",
			BaseURL:     "https://blogflow.test",
			Language:    "en",
		},
		Feed:  struct{ Enabled bool }{Enabled: true},
		Title: "A post",
		Post: post{
			Title:       "A post",
			Slug:        "a-post",
			Description: "A post about rendering",
			Content:     "<p>Body text for the benchmark.</p>",
			Summary:     "Body text for the benchmark.",
			Date:        time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
			Tags:        []string{"go", "testing"},
			ReadingTime: 1,
		},
	}
}
