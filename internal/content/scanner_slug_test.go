package content

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// TestScan_RefusesSlugsNoLinkOpens pins which slug forms publish and which are
// skipped, for both origins of a slug: the front matter `slug`, and a file name
// with no front matter slug.
//
// Two forms are refused because no link to them opens: a slug of only dots, and
// a file named `.md`, whose stem is empty. The router removes a dot segment
// before it matches, so /posts/. redirects to /posts, and a browser normalises
// /posts/%2E to the same address; an empty slug is /posts/, a 404 in every
// form. Everything else in the table keeps publishing, including ". .", ".a" and
// "a.", which do resolve in a browser.
func TestScan_RefusesSlugsNoLinkOpens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		file      string
		body      string
		published bool
		wantErr   string
		// wantReason defaults to "slug"; the older front matter rule reports a
		// parse error instead.
		wantReason string
	}{
		{
			name:      "front matter single dot",
			file:      "posts/dot.md",
			body:      mkPost("Dot", ".", "2026-01-02", nil, false, "Body.\n"),
			published: false,
			wantErr:   errSlugOnlyDots.Error(),
		},
		{
			// Two or more dots still hold "..", which the front matter rule
			// has refused since before this release, with reason=parse.
			name:       "front matter two dots is refused by the older rule",
			file:       "posts/dots.md",
			body:       mkPost("Dots", "...", "2026-01-02", nil, false, "Body.\n"),
			published:  false,
			wantErr:    "front matter: slug must be a plain name such as my-post, without slashes, backslashes or two dots in a row",
			wantReason: "parse",
		},
		{
			name:      "front matter dot space dot stays",
			file:      "posts/dot-space-dot.md",
			body:      mkPost("Dot space dot", ". .", "2026-01-02", nil, false, "Body.\n"),
			published: true,
		},
		{
			name:      "front matter leading dot stays",
			file:      "posts/leading-dot.md",
			body:      mkPost("Leading dot", ".a", "2026-01-02", nil, false, "Body.\n"),
			published: true,
		},
		{
			name:      "front matter trailing dot stays",
			file:      "posts/trailing-dot.md",
			body:      mkPost("Trailing dot", "a.", "2026-01-02", nil, false, "Body.\n"),
			published: true,
		},
		{
			name:      "file named .md",
			file:      "posts/.md",
			body:      mkPost("Empty", "", "2026-01-02", nil, false, "Body.\n"),
			published: false,
			wantErr:   errInvalidSlug.Error(),
		},
		{
			name:      "file named ..md",
			file:      "posts/..md",
			body:      mkPost("Dot", "", "2026-01-02", nil, false, "Body.\n"),
			published: false,
			wantErr:   errInvalidSlug.Error(),
		},
		{
			name:      "page with a single dot slug",
			file:      "pages/dot.md",
			body:      mkPage("Page dot", ".", 0, "Body.\n"),
			published: false,
			wantErr:   errSlugOnlyDots.Error(),
		},
		{
			name:      "page with a leading dot slug stays",
			file:      "pages/leading-dot.md",
			body:      mkPage("Page leading dot", ".about", 0, "Body.\n"),
			published: true,
		},
		{
			name:      "file name with a space is still refused",
			file:      "posts/my post.md",
			body:      mkPost("Space", "", "2026-01-02", nil, false, "Body.\n"),
			published: false,
			wantErr:   errInvalidSlug.Error(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			contentFS := fstest.MapFS{
				tc.file: &fstest.MapFile{Data: []byte(tc.body)},
			}
			var buf bytes.Buffer
			idx, err := NewScanner(NewRenderer(), "", "", 200, testLogger(&buf)).Scan(contentFS)
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			published := len(idx.Posts)+len(idx.Pages) == 1
			if published != tc.published {
				t.Fatalf("published = %t (posts %d, pages %d), want %t; log:\n%s",
					published, len(idx.Posts), len(idx.Pages), tc.published, buf.String())
			}
			var skipLines []string
			for _, line := range strings.Split(buf.String(), "\n") {
				if strings.Contains(line, `msg="skipping file"`) {
					skipLines = append(skipLines, line)
				}
			}
			if tc.published {
				if len(skipLines) != 0 {
					t.Fatalf("published file logged a skip: %v", skipLines)
				}
				return
			}
			if len(skipLines) != 1 {
				t.Fatalf("skip lines = %d, want 1; log:\n%s", len(skipLines), buf.String())
			}
			line := skipLines[0]
			wantReason := tc.wantReason
			if wantReason == "" {
				wantReason = "slug"
			}
			if !strings.Contains(line, "reason="+wantReason) {
				t.Errorf("skip line does not say reason=%s: %s", wantReason, line)
			}
			// slog quotes an attribute value, so compare with its quoted form.
			if want := strconv.Quote(tc.wantErr); !strings.Contains(line, want) {
				t.Errorf("skip line does not carry %s: %s", want, line)
			}
			// The slug value itself is never echoed into the log.
			if strings.Contains(line, `"."`) || strings.Contains(line, `"..."`) {
				t.Errorf("skip line echoes the slug value: %s", line)
			}
		})
	}
}
