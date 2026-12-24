package theme

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// capturedLogs collects what the package logs, so a test can assert the one
// ERROR line a broken page template produces.
type capturedLogs struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	prev *slog.Logger
}

func captureLogs(t *testing.T) *capturedLogs {
	t.Helper()
	c := &capturedLogs{prev: slog.Default()}
	slog.SetDefault(slog.New(slog.NewTextHandler(&c.buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(c.prev) })
	return c
}

func (c *capturedLogs) lines(sub string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Count(c.buf.String(), sub)
}

// text returns everything logged so far.
func (c *capturedLogs) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// TestNewEngine_BrokenPageTemplateDegradesAndOtherPagesRender locks in that a
// page template that does not compile is recorded, logged once, and answers on
// its own route only: the rest of the site keeps serving, and BlogFlow starts.
func TestNewEngine_BrokenPageTemplateDegradesAndOtherPagesRender(t *testing.T) {
	logs := captureLogs(t)

	fsys := testFS(map[string]string{
		"templates/scratch.html": `{{define "content"}}<p>{{if}}</p>{{end}}`,
		"templates/post.html":    `{{define "content"}}post{{end}}`,
	})

	e, err := NewEngine(fsys)
	if err != nil {
		t.Fatalf("NewEngine rejected a theme with an unparsable page template: %v", err)
	}

	got, err := e.RenderToString(context.Background(), "templates/post.html", nil)
	if err != nil {
		t.Fatalf("a page that does parse failed to render: %v", err)
	}
	if !strings.Contains(got, "post") {
		t.Fatalf("rendered post = %q", got)
	}

	err = e.Render(context.Background(), &bytes.Buffer{}, "templates/scratch.html", nil)
	if err == nil {
		t.Fatal("rendering the unparsable page succeeded")
	}
	if !strings.Contains(err.Error(), "theme: parse page templates/scratch.html") {
		t.Fatalf("error = %v, want the parse error naming the file", err)
	}

	if n := logs.lines(`page template failed to parse`); n != 1 {
		t.Fatalf("logged %d \"page template failed to parse\" lines, want 1", n)
	}
	// It must be an ERROR naming the file and its error: at the default level a
	// DEBUG or WARN line is never read as an error, and the theme guide tells
	// operators to look for this line.
	if got := logs.text(); !strings.Contains(got, `level=ERROR msg="page template failed to parse" template=templates/scratch.html error="`) || strings.Contains(got, `error=""`) {
		t.Fatalf("the log does not carry an ERROR naming the file and its error:\n%s", got)
	}
}

// TestReload_PublishesPagesThatParse verifies a reload that meets a broken page
// template swaps in the complete new set: the pages that parse serve, the broken
// one answers with its parse error. It does not keep the previous set and it
// does not fail the reload.
func TestReload_PublishesPagesThatParse(t *testing.T) {
	m := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(`<html>{{block "content" .}}default{{end}}</html>`)},
		"templates/page.html": &fstest.MapFile{Data: []byte(`{{define "content"}}good{{end}}`)},
		"templates/post.html": &fstest.MapFile{Data: []byte(`{{define "content"}}post{{end}}`)},
	}

	e, err := NewEngine(m)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	m["templates/page.html"] = &fstest.MapFile{Data: []byte(`{{define "content"}}{{if}}{{end}}`)}
	m["templates/post.html"] = &fstest.MapFile{Data: []byte(`{{define "content"}}post version 2{{end}}`)}

	if err := e.Reload(); err != nil {
		t.Fatalf("Reload rejected a set because one page template is broken: %v", err)
	}

	// The new, good version of another page is serving: the set was replaced,
	// not kept.
	got, err := e.RenderToString(context.Background(), "templates/post.html", nil)
	if err != nil {
		t.Fatalf("render post after reload: %v", err)
	}
	if !strings.Contains(got, "post version 2") {
		t.Fatalf("post after reload = %q, want the new set", got)
	}

	err = e.Render(context.Background(), &bytes.Buffer{}, "templates/page.html", nil)
	if err == nil {
		t.Fatal("the broken page rendered after a reload")
	}
	if !strings.Contains(err.Error(), "templates/page.html") {
		t.Fatalf("error = %v, want the file name", err)
	}
}

// TestNewEngine_BrokenBaseTemplateStillFails verifies that an error in base.html
// or a partial is still fatal at start: every page depends on it, and that is
// what v0.5.0 and main do.
func TestNewEngine_BrokenBaseTemplateStillFails(t *testing.T) {
	for _, path := range []string{"templates/base.html", "templates/partials/header.html"} {
		fsys := testFS(map[string]string{path: `{{if}}`})
		if _, err := NewEngine(fsys); err == nil {
			t.Errorf("%s: NewEngine accepted a theme whose %s does not parse", path, path)
		}
	}
}

// TestReload_BrokenBaseTemplateKeepsPreviousSet verifies a reload that meets a
// broken base.html or partial aborts and keeps the previous templates serving.
func TestReload_BrokenBaseTemplateKeepsPreviousSet(t *testing.T) {
	m := fstest.MapFS{
		"templates/base.html":            &fstest.MapFile{Data: []byte(`<html>{{block "content" .}}default{{end}}</html>`)},
		"templates/partials/header.html": &fstest.MapFile{Data: []byte(`<header>ok</header>`)},
		"templates/page.html":            &fstest.MapFile{Data: []byte(`{{define "content"}}good{{end}}`)},
	}
	e, err := NewEngine(m)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	m["templates/partials/header.html"] = &fstest.MapFile{Data: []byte(`{{if}}`)}
	if err := e.Reload(); err == nil {
		t.Fatal("Reload accepted a broken partial")
	}
	got, err := e.RenderToString(context.Background(), "templates/page.html", nil)
	if err != nil {
		t.Fatalf("render after a failed reload: %v", err)
	}
	if got != "<html>good</html>" {
		t.Fatalf("render after a failed reload = %q, want the previous set", got)
	}
}

// unreadableFS returns fs.ErrPermission for one path and delegates the rest.
type unreadableFS struct {
	inner fs.FS
	path  string
}

func (u unreadableFS) Open(name string) (fs.File, error) {
	if name == u.path {
		return nil, fs.ErrPermission
	}
	return u.inner.Open(name)
}

// TestNewEngine_UnreadableTemplateIsFatal verifies that a template file which
// cannot be read stops the engine from loading, as it does on v0.5.0 and main:
// the reader cannot know whether the file matters, and every case that was run
// (an unreadable page file, a link to a file that does not exist) is fatal there
// too.
func TestNewEngine_UnreadableTemplateIsFatal(t *testing.T) {
	inner := fstest.MapFS{
		"templates/base.html": &fstest.MapFile{Data: []byte(`<html>{{block "content" .}}{{end}}</html>`)},
		"templates/post.html": &fstest.MapFile{Data: []byte(`{{define "content"}}post{{end}}`)},
	}
	if _, err := NewEngine(unreadableFS{inner: inner, path: "templates/post.html"}); err == nil {
		t.Fatal("NewEngine accepted a theme whose page template cannot be read")
	}
}

// TestRender_RepeatedRendersShareParsedTemplate verifies that concurrent renders
// produce identical output and report no error. It does not show that they share
// one parsed set: TestRenderDoesNotClonePerRequest does.
func TestRender_RepeatedRendersShareParsedTemplate(t *testing.T) {
	t.Parallel()

	fsys := testFS(map[string]string{
		"templates/partials/header.html": `<header>{{.SiteName}}</header>`,
		"templates/page.html":            `{{define "content"}}{{template "templates/partials/header.html" .}}<main>{{.Body}}</main>{{end}}`,
	})

	e, err := NewEngine(fsys)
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

// TestBrokenPageErrorIsNotTheNotFoundError keeps the two failure modes apart: a
// page that does not compile and a page that does not exist must not be reported
// as the same thing, or a theme author cannot tell them apart in the log.
func TestBrokenPageErrorIsNotTheNotFoundError(t *testing.T) {
	fsys := testFS(map[string]string{
		"templates/scratch.html": `{{define "content"}}{{if}}{{end}}`,
	})
	e, err := NewEngine(fsys)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	brokenErr := e.Render(context.Background(), &bytes.Buffer{}, "templates/scratch.html", nil)
	missingErr := e.Render(context.Background(), &bytes.Buffer{}, "templates/nope.html", nil)
	if brokenErr == nil || missingErr == nil {
		t.Fatalf("errors: broken=%v missing=%v, want both non-nil", brokenErr, missingErr)
	}
	if strings.Contains(brokenErr.Error(), "not found") {
		t.Fatalf("a broken page reports %q, want its parse error", brokenErr)
	}
	if !strings.Contains(missingErr.Error(), "not found") {
		t.Fatalf("a missing page reports %q, want \"not found\"", missingErr)
	}
	if errors.Is(brokenErr, missingErr) {
		t.Fatal("the two errors are indistinguishable")
	}
}
