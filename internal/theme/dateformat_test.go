package theme

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/khaines/blogflow/internal/config"
)

// The fallback layout, the live source and the config default are one value:
// the engine's literal equals config.Default().Content.DateFormat. Changing
// the theme literal fails this test.
func TestDisplayDate_FallbackMatchesConfigDefault(t *testing.T) {
	if defaultDateLayout != config.Default().Content.DateFormat {
		t.Errorf("theme fallback %q != config default %q", defaultDateLayout, config.Default().Content.DateFormat)
	}
}

func displayDateFS() map[string]string {
	return map[string]string{
		"templates/partials/date.html": `{{define "date"}}{{displayDate .Date}}{{end}}`,
		"templates/page.html":          `{{define "content"}}{{template "date" .}}{{end}}`,
	}
}

// An engine built without WithDateLayout falls back to the default layout.
func TestDisplayDate_FallbackRendersDefault(t *testing.T) {
	e, err := NewEngine(testFS(displayDateFS()))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	got, err := e.RenderToString(context.Background(), "templates/page.html",
		map[string]any{"Date": time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatalf("RenderToString: %v", err)
	}
	if !strings.Contains(got, "March 30, 2026") {
		t.Errorf("fallback render %q lacks %q", got, "March 30, 2026")
	}
}

// A source that answers empty falls back too.
func TestDisplayDate_EmptySourceFallsBack(t *testing.T) {
	e, err := NewEngine(testFS(displayDateFS()), WithDateLayout(func() string { return "" }))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	got, err := e.RenderToString(context.Background(), "templates/page.html",
		map[string]any{"Date": time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatalf("RenderToString: %v", err)
	}
	if !strings.Contains(got, "March 30, 2026") {
		t.Errorf("render with an empty source %q lacks %q", got, "March 30, 2026")
	}
}

// The source is read at render time: displayDate uses the layout the getter
// answers NOW, and a changed getter value applies to the next render of the
// same parsed template — no re-parse, no func-map swap.
func TestDisplayDate_ReadsSourceAtRenderTime(t *testing.T) {
	layout := "2 January 2006"
	e, err := NewEngine(testFS(displayDateFS()), WithDateLayout(func() string { return layout }))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	data := map[string]any{"Date": time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC)}

	got, err := e.RenderToString(context.Background(), "templates/page.html", data)
	if err != nil {
		t.Fatalf("RenderToString: %v", err)
	}
	if !strings.Contains(got, "30 March 2026") {
		t.Errorf("first render %q lacks %q", got, "30 March 2026")
	}

	// The config reload publishes a new value; the same engine, with the same
	// parsed templates, answers the new layout on the next render.
	layout = "2006-01-02"
	got, err = e.RenderToString(context.Background(), "templates/page.html", data)
	if err != nil {
		t.Fatalf("RenderToString after the change: %v", err)
	}
	if !strings.Contains(got, "2026-03-30") {
		t.Errorf("render after the layout changed %q lacks %q", got, "2026-03-30")
	}
}
