package urlpath_test

import (
	"fmt"
	"testing"

	"github.com/khaines/blogflow/internal/urlpath"
)

// TestPostPathIsEncoded pins the literal output of every function. The values
// are written out, not computed with a second escaper, so the table is the
// contract the feed, the sitemap, the search results and the templates rely on.
func TestPostPathIsEncoded(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"Post plain", urlpath.Post("hello-world"), "/posts/hello-world"},
		{"Post space", urlpath.Post("a b"), "/posts/a%20b"},
		{"Post question mark", urlpath.Post("a?b"), "/posts/a%3Fb"},
		{"Post hash", urlpath.Post("a#b"), "/posts/a%23b"},
		{"Post encoded slash in the slug", urlpath.Post("a%2Fb"), "/posts/a%252Fb"},
		{"Post percent", urlpath.Post("100%"), "/posts/100%25"},
		{"Post non-ASCII", urlpath.Post("ü"), "/posts/%C3%BC"},
		{"Post plus stays", urlpath.Post("a+b"), "/posts/a+b"},
		{"Post angle brackets", urlpath.Post("<x>"), "/posts/%3Cx%3E"},
		{"Post scheme", urlpath.Post("javascript:alert(1)"), "/posts/javascript:alert%281%29"},
		{"Post dot", urlpath.Post("."), "/posts/."},
		{"Post empty", urlpath.Post(""), "/posts/"},
		{"Post tab", urlpath.Post("a\tb"), "/posts/a%09b"},
		{"Post newline", urlpath.Post("a\nb"), "/posts/a%0Ab"},

		{"Page plain", urlpath.Page("about"), "/pages/about"},
		{"Page space", urlpath.Page("contact us"), "/pages/contact%20us"},
		{"Page hash", urlpath.Page("c#"), "/pages/c%23"},
		{"Page percent", urlpath.Page("100%"), "/pages/100%25"},

		{"Tag capital", urlpath.Tag("C#"), "/tags/c%23"},
		{"Tag lowercased", urlpath.Tag("Go"), "/tags/go"},
		{"Tag padded", urlpath.Tag("  go  "), "/tags/go"},
		{"Tag pluses", urlpath.Tag("c++"), "/tags/c++"},
		{"Tag slash", urlpath.Tag("ci/cd"), "/tags/ci%2Fcd"},
		{"Tag space", urlpath.Tag("a b"), "/tags/a%20b"},

		{"TagKey capital", urlpath.TagKey("Go"), "go"},
		{"TagKey padded", urlpath.TagKey("\t Go \n"), "go"},
		{"TagKey inner space kept", urlpath.TagKey(" a b "), "a b"},
		{"TagKey empty", urlpath.TagKey("   "), ""},

		{"Base plain", urlpath.Base("https://blog.test"), "https://blog.test"},
		{"Base one slash", urlpath.Base("https://blog.test/"), "https://blog.test"},
		{"Base two slashes", urlpath.Base("https://blog.test//"), "https://blog.test"},
		{"Base path", urlpath.Base("https://blog.test/blog/"), "https://blog.test/blog"},
		{"Base empty", urlpath.Base(""), ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.got != tc.want {
				t.Errorf("got %q, want %q", tc.got, tc.want)
			}
		})
	}
}

// TestUsableTag pins the keep/refuse rule of the scanner's tag filter: a tag
// is kept only when its key can have a working link. The kept rows are the
// tags a real site uses; the refused rows are the shapes the rule drops: an
// empty key, a dot segment, a bare slash, or a non-printing character inside
// the key.
func TestUsableTag(t *testing.T) {
	t.Parallel()
	tests := []struct {
		tag  string
		want bool
	}{
		// kept
		{" go ", true},
		// a trailing tab is trimmed by TagKey, so the key is "go" and the tag is
		// kept; an interior tab is refused (the "a\tb" row below).
		{"go\t", true},
		{".net", true},
		{"c++", true},
		{"ci/cd", true},
		{"%2F", true},
		{"...", true},
		{"a b", true},
		{"日本語", true},
		{"привет", true},
		// refused
		{"", false},
		{"   ", false},
		{".", false},
		{"..", false},
		{"/", false},
		{"a\tb", false},
		{"a\x1bb", false},
		{"a\u200bb", false},
		{"\u00a0", false},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%q", tc.tag), func(t *testing.T) {
			t.Parallel()
			if got := urlpath.UsableTag(tc.tag); got != tc.want {
				t.Errorf("UsableTag(%q) = %v, want %v", tc.tag, got, tc.want)
			}
		})
	}
}
