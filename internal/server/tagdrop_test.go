// End-to-end tests for the refused tags: real scanner, real handlers, real
// router. The scanner drops the tags that cannot have a working link, and the
// post meta, the lists, the tag pages and the log agree about it.
package server

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/khaines/blogflow/internal/content"
	"github.com/khaines/blogflow/internal/server/handlers"
	"github.com/khaines/blogflow/internal/theme"
)

// tagDropTheme renders the tags a post carries on its own page and on a list,
// so the response pins what the scanner kept.
func tagDropTheme(t *testing.T) *theme.Engine {
	t.Helper()
	eng, err := theme.NewEngine(fstest.MapFS{
		"templates/base.html": {Data: []byte(`<!DOCTYPE html><html><head></head><body>{{block "content" .}}{{end}}</body></html>`)},
		"templates/post.html": {Data: []byte(`{{define "content"}}{{range .Post.Tags}}[{{.}}]{{end}}{{end}}`)},
		"templates/list.html": {Data: []byte(`{{define "content"}}{{range .Posts}}{{range .Tags}}[{{.}}]{{end}}{{end}}{{end}}`)},
		"templates/404.html":  {Data: []byte(`{{define "content"}}not found{{end}}`)},
	})
	if err != nil {
		t.Fatalf("theme engine: %v", err)
	}
	return eng
}

// taggedContent is two posts, the interesting one second: the first carries no
// tags, the second the kept tags and the refused ones (a zero-width space,
// ".", "..").
func taggedContent() fstest.MapFS {
	return fstest.MapFS{
		"posts/first.md":  {Data: []byte("---\ntitle: First\ndate: 2026-01-03\n---\nfirst\n")},
		"posts/tagged.md": {Data: []byte("---\ntitle: Tagged\ndate: 2026-01-02\ntags: [kepttag, \".net\", ci/cd, \"\\u200b\", ., ..]\n---\nbody\n")},
	}
}

func TestTagDropEndToEnd(t *testing.T) {
	t.Parallel()

	idx, err := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil).Scan(taggedContent())
	if err != nil {
		t.Fatalf("scanning: %v", err)
	}

	// The scan level: the post keeps only the usable tags, and the tag index
	// holds no entry of a refused tag. Search reads post.Tags, so the search
	// results and index are covered by this assertion too.
	post := idx.BySlug["tagged"]
	if post == nil {
		t.Fatal("the tagged post is not in the index")
	}
	if got := strings.Join(post.Tags, ","); got != "kepttag,.net,ci/cd" {
		t.Errorf("post tags = %q, want the kept tags only", got)
	}
	for key := range idx.ByTag {
		switch key {
		case "", ".", "..", "\u200b":
			t.Errorf("the tag index holds a refused key %q", key)
		}
	}

	cfg := defaultTestConfig()
	cfg.Content.PostsPerPage = 10
	deps := handlers.NewDeps(cfg, idx, tagDropTheme(t))
	s := New(cfg, slog.New(slog.DiscardHandler))
	opts := testRouteOptions()
	opts.HomeHandler = handlers.HomeHandler(deps)
	opts.ListHandler = handlers.ListHandler(deps)
	opts.PostHandler = handlers.PostHandler(deps)
	opts.TagHandler = handlers.TagHandler(deps)
	s.RegisterRoutes(opts)

	// The post meta shows only the kept tags.
	postBody := serve(t, s, "/posts/tagged").Body.String()
	for _, want := range []string{"[kepttag]", "[.net]", "[ci/cd]"} {
		if !strings.Contains(postBody, want) {
			t.Errorf("the post meta does not show %s: %s", want, postBody)
		}
	}
	for _, refused := range []string{"\u200b", "[.]", "[..]"} {
		if strings.Contains(postBody, refused) {
			t.Errorf("the post meta shows the refused tag %q: %s", refused, postBody)
		}
	}

	// The list agrees, with the interesting post second.
	listBody := serve(t, s, "/").Body.String()
	if !strings.Contains(listBody, "[kepttag]") {
		t.Errorf("the list does not show the kept tag: %s", listBody)
	}
	if strings.Contains(listBody, "\u200b") || strings.Contains(listBody, "[..]") {
		t.Errorf("the list shows a refused tag: %s", listBody)
	}

	// The pages: the kept tags serve, and the refused zero-width space — whose
	// escaped link answered 200 before the filter — no longer serves. The dot
	// and slash shapes never reach the tag handler (/tags/. and /tags/..
	// redirect, /tags/%2F does not match the route), so they do not discriminate.
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/tags/kepttag", http.StatusOK},
		{"/tags/.net", http.StatusOK},
		{"/tags/ci%2Fcd", http.StatusOK},
		{"/tags/%E2%80%8B", http.StatusNotFound},
	} {
		if rec := serve(t, s, tc.path); rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
		}
	}
}

// The scan logs one WARN per published post or page that holds a refused tag:
// the file and the count, never the tag value, and never a kept tag either.
func TestTagDropLogNamesTheFileNotTheTag(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	_, err := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, logger).Scan(fstest.MapFS{
		"posts/two.md":   {Data: []byte("---\ntitle: Two\ndate: 2026-01-02\ntags: [\"..\", \"a\\u200bb\", keptmarker]\n---\nx\n")},
		"posts/one.md":   {Data: []byte("---\ntitle: One\ndate: 2026-01-03\ntags: [.]\n---\nx\n")},
		"posts/clean.md": {Data: []byte("---\ntitle: Clean\ndate: 2026-01-04\ntags: [fine]\n---\nx\n")},
	})
	if err != nil {
		t.Fatalf("scanning: %v", err)
	}

	out := buf.String()
	if got := strings.Count(out, "tags without a working link refused"); got != 2 {
		t.Errorf("the refused-tag WARN appears %d times, want one per file (2):\n%s", got, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "tags without a working link refused") && !strings.Contains(line, "level=WARN") {
			t.Errorf("the refused-tag line is not a WARN: %s", line)
		}
	}
	if !strings.Contains(out, "path=posts/two.md refused_tags=2") {
		t.Errorf("no line names posts/two.md with refused_tags=2:\n%s", out)
	}
	if !strings.Contains(out, "path=posts/one.md refused_tags=1") {
		t.Errorf("no line names posts/one.md with refused_tags=1:\n%s", out)
	}
	// The refused value — decoded and as written — and a kept tag from the same
	// file are nowhere in the log.
	for _, forbidden := range []string{"a\u200bb", `a\u200bb`, "keptmarker"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("the log holds %q:\n%s", forbidden, out)
		}
	}
}

// A post whose only tags are refused is still published, with an empty tag
// list: the scan never fails on a refused tag.
func TestTagDropNeverFailsTheScan(t *testing.T) {
	t.Parallel()

	idx, err := content.NewScanner(content.NewRenderer(), "posts", "pages", 200, nil).Scan(fstest.MapFS{
		"posts/only.md": {Data: []byte("---\ntitle: Only\ndate: 2026-01-02\ntags: [., .., /]\n---\nx\n")},
	})
	if err != nil {
		t.Fatalf("the scan failed on a refused tag: %v", err)
	}
	post := idx.BySlug["only"]
	if post == nil {
		t.Fatal("the post whose only tags are refused is not published")
	}
	if len(post.Tags) != 0 {
		t.Errorf("the post keeps %d tags, want an empty list", len(post.Tags))
	}
	if len(idx.ByTag) != 0 {
		t.Errorf("the tag index holds %d entries, want none", len(idx.ByTag))
	}
}
