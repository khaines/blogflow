package theme

import (
	"html/template"
	"strings"
	"testing"
)

// TestLinkFunctions pins the three link functions a theme uses: the path alone,
// the path under the site's base URL, and the tag key. They return a plain
// string, never template.URL, so html/template still escapes them for the
// context they land in.
func TestLinkFunctions(t *testing.T) {
	t.Parallel()
	fm := defaultFuncMap(nil)

	postURL, ok := fm["postURL"].(func(string, ...string) (string, error))
	if !ok {
		t.Fatalf("postURL has type %T", fm["postURL"])
	}
	pageURL, ok := fm["pageURL"].(func(string, ...string) (string, error))
	if !ok {
		t.Fatalf("pageURL has type %T", fm["pageURL"])
	}
	tagURL, ok := fm["tagURL"].(func(string) string)
	if !ok {
		t.Fatalf("tagURL has type %T", fm["tagURL"])
	}

	baseSlash := "https://blog.test/"
	tests := []struct {
		name string
		call func() (string, error)
		want string
	}{
		{"post path", func() (string, error) { return postURL("a b") }, "/posts/a%20b"},
		{"post path with base", func() (string, error) { return postURL("a b", baseSlash) }, "https://blog.test/posts/a%20b"},
		{"post path with empty base", func() (string, error) { return postURL("a b", "") }, "/posts/a%20b"},
		{"post path with base without slash", func() (string, error) { return postURL("plain", "https://blog.test") }, "https://blog.test/posts/plain"},
		{"page path", func() (string, error) { return pageURL("c#") }, "/pages/c%23"},
		{"page path with base", func() (string, error) { return pageURL("contact us", baseSlash) }, "https://blog.test/pages/contact%20us"},
		{"page path with empty slug", func() (string, error) { return pageURL("") }, "/pages/"},
		{"two bases are an error", func() (string, error) { return postURL("x", "a", "b") }, ""},
		{"two bases are an error for pages", func() (string, error) { return pageURL("x", "a", "b") }, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.call()
			if tc.want == "" {
				if err == nil {
					t.Fatalf("got %q and no error, want an error", got)
				}
				if !strings.Contains(err.Error(), "at most one base URL") {
					t.Errorf("error = %v, want it to name the base URL count", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	tagTests := []struct{ tag, want string }{
		{"Go", "/tags/go"},
		{"c#", "/tags/c%23"},
		{"c++", "/tags/c++"},
		{"ci/cd", "/tags/ci%2Fcd"},
		{" a b ", "/tags/a%20b"},
		{"", "/tags/"},
	}
	for _, tc := range tagTests {
		if got := tagURL(tc.tag); got != tc.want {
			t.Errorf("tagURL(%q) = %q, want %q", tc.tag, got, tc.want)
		}
	}
}

// TestLinkFunctionsInTemplates proves the functions work where a theme uses
// them, including the attribute context of og:url.
func TestLinkFunctionsInTemplates(t *testing.T) {
	t.Parallel()
	src := `<a href="{{ postURL .Slug }}">p</a>` +
		`{{ range .Tags }}` +
		`<a href="{{ tagURL . }}">t</a>{{ end }}` +
		`<meta property="og:url" content="{{ pageURL .Slug .Site.BaseURL }}">`
	tmpl, err := template.New("t").Funcs(defaultFuncMap(nil)).Parse(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var b strings.Builder
	data := struct {
		Slug string
		Tags []string
		Site struct{ BaseURL string }
	}{Slug: "a b", Tags: []string{"Go", "c#"}, Site: struct{ BaseURL string }{BaseURL: "https://blog.test/"}}
	if err := tmpl.Execute(&b, data); err != nil {
		t.Fatalf("execute: %v", err)
	}
	got := b.String()
	for _, want := range []string{
		`href="/posts/a%20b"`,
		`href="/tags/go"`,
		`href="/tags/c%23"`,
		`content="https://blog.test/pages/a%20b"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q does not contain %q", got, want)
		}
	}
}
