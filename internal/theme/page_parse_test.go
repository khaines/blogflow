package theme

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// TestNewEngine_ParsesPageTemplatesAtLoad locks in that page templates are
// parsed once when the engine loads, not per render: a page template that does
// not parse is rejected at load time instead of failing every request.
func TestNewEngine_ParsesPageTemplatesAtLoad(t *testing.T) {
	t.Parallel()

	fs := testFS(map[string]string{
		"templates/broken.html": `{{define "content"}}<p>{{if}}</p>{{end}}`,
	})

	e, err := NewEngine(fs)
	if err == nil {
		t.Fatal("NewEngine accepted an unparsable page template")
	}
	if e != nil {
		t.Fatal("NewEngine returned an engine alongside an error")
	}
	if !strings.Contains(err.Error(), "parsing template templates/broken.html") {
		t.Fatalf("NewEngine error = %v, want a parse error naming the template", err)
	}
}

// TestReload_RejectsBrokenPageTemplateKeepsPreviousSet verifies a failed reload
// leaves the previously published templates intact (no half-swapped state).
func TestReload_RejectsBrokenPageTemplateKeepsPreviousSet(t *testing.T) {
	t.Parallel()

	m := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(`<html>{{block "content" .}}default{{end}}</html>`)},
		"templates/page.html": &fstest.MapFile{Data: []byte(`{{define "content"}}good{{end}}`)},
	}

	e, err := NewEngine(m)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	m["templates/page.html"] = &fstest.MapFile{Data: []byte(`{{define "content"}}{{if}}{{end}}`)}

	if err := e.Reload(); err == nil {
		t.Fatal("Reload accepted an unparsable page template")
	}

	got, err := e.RenderToString(context.Background(), "templates/page.html", nil)
	if err != nil {
		t.Fatalf("render after failed reload: %v", err)
	}
	if got != "<html>good</html>" {
		t.Fatalf("render after failed reload = %q, want the previous template set", got)
	}
}

// TestRender_RepeatedRendersShareParsedTemplate verifies concurrent renders
// execute the same parsed template set safely and produce identical output.
func TestRender_RepeatedRendersShareParsedTemplate(t *testing.T) {
	t.Parallel()

	fs := testFS(map[string]string{
		"templates/partials/header.html": `<header>{{.SiteName}}</header>`,
		"templates/page.html":            `{{define "content"}}{{template "templates/partials/header.html" .}}<main>{{.Body}}</main>{{end}}`,
	})

	e, err := NewEngine(fs)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	data := struct {
		SiteName string
		Body     string
	}{SiteName: "BlogFlow", Body: "hello"}

	want, err := e.RenderToString(context.Background(), "templates/page.html", data)
	if err != nil {
		t.Fatalf("RenderToString: %v", err)
	}
	if !strings.Contains(want, "<header>BlogFlow</header><main>hello</main>") {
		t.Fatalf("output = %q", want)
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := e.RenderToString(context.Background(), "templates/page.html", data)
			if err != nil {
				t.Errorf("concurrent render: %v", err)
				return
			}
			if got != want {
				t.Errorf("concurrent render = %q, want %q", got, want)
			}
		}()
	}
	wg.Wait()
}
