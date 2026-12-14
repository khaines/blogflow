package content

import (
	"html/template"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// TestPost_PlainTextCached verifies that PlainText derives the text once and
// reuses it, so search does not re-strip the body for every query.
func TestPost_PlainTextCached(t *testing.T) {
	t.Parallel()

	p := &Post{Content: template.HTML(`<p>Hello <strong>world</strong> &amp; friends</p>`)} //nolint:gosec // test data
	want := "Hello world & friends"
	if got := p.PlainText(); got != want {
		t.Fatalf("PlainText = %q, want %q", got, want)
	}

	// The cached value is treated as immutable for the life of the post.
	p.Content = template.HTML(`<p>mutated</p>`) //nolint:gosec // test data
	if got := p.PlainText(); got != want {
		t.Fatalf("PlainText after mutation = %q, want cached %q", got, want)
	}
}

// TestPost_PlainTextEmptyBody verifies an empty body is cached but still
// reported as the empty string (the recompute path must not leak a nil pointer).
func TestPost_PlainTextEmptyBody(t *testing.T) {
	t.Parallel()

	p := &Post{}
	if got := p.PlainText(); got != "" {
		t.Fatalf("PlainText = %q, want empty", got)
	}
	if got := p.PlainText(); got != "" {
		t.Fatalf("second PlainText = %q, want empty", got)
	}
}

// TestPost_PlainTextConcurrent runs first-use PlainText calls concurrently to
// prove the cache is race-free (run with -race).
func TestPost_PlainTextConcurrent(t *testing.T) {
	t.Parallel()

	p := &Post{Content: template.HTML(`<div><p>concurrent <code>body</code></p></div>`)} //nolint:gosec // test data
	want := "concurrent body"

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := p.PlainText(); got != want {
				t.Errorf("PlainText = %q, want %q", got, want)
			}
		}()
	}
	wg.Wait()
}

// TestScan_PostPlainTextMatchesRenderedHTML verifies the scanner's output still
// reports plain text derived from the rendered body, and that repeated reads
// are consistent.
func TestScan_PostPlainTextMatchesRenderedHTML(t *testing.T) {
	t.Parallel()

	fsys := fstest.MapFS{
		"posts/hello.md": &fstest.MapFile{
			Data: []byte(mkPost("Hello World", "hello-world", "2025-06-01", nil, false,
				"Intro with **bold** and a [link](https://example.com).\n")),
		},
	}

	idx, err := newTestScanner().Scan(fsys)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(idx.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(idx.Posts))
	}

	post := idx.Posts[0]
	got := post.PlainText()
	if want := stripHTML(string(post.Content)); got != want {
		t.Fatalf("PlainText = %q, want %q", got, want)
	}
	if !strings.Contains(got, "Intro with bold and a link") {
		t.Fatalf("PlainText = %q, missing expected text", got)
	}
	if strings.Contains(got, "<") {
		t.Fatalf("PlainText = %q, still contains markup", got)
	}
}
