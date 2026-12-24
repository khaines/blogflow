package urlpath_test

import (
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
