package content

import (
	"html/template"
	"strings"
	"testing"
	"testing/fstest"
)

// TestPost_PlainTextDerivedPerCall verifies that PlainText is derived from the
// current Content on every call and nothing is cached on the post: the index
// must not keep a copy of every body, and a post whose body is replaced must
// answer with the new text rather than a stale copy.
func TestPost_PlainTextDerivedPerCall(t *testing.T) {
	t.Parallel()

	p := &Post{Content: template.HTML(`<p>Hello <strong>world</strong> &amp; friends</p>`)} //nolint:gosec // test data
	want := "Hello world & friends"
	if got := p.PlainText(); got != want {
		t.Fatalf("PlainText = %q, want %q", got, want)
	}

	p.Content = template.HTML(`<p>mutated</p>`) //nolint:gosec // test data
	if got := p.PlainText(); got != "mutated" {
		t.Fatalf("PlainText after replacing the body = %q, want %q", got, "mutated")
	}
}

// TestPost_PlainTextEmptyBody verifies an empty body is reported as the empty
// string on every call.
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
