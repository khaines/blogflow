// Guards the premise of the strict default Content-Security-Policy: the default
// theme must stay renderable with style-src 'self' and script-src 'self' (no
// inline <style> blocks, no style="" attributes, no inline <script> bodies, no
// event-handler attributes), and the policy must live in the HTTP header only.
//
// The guard is structural, not literal. Matching the strings "<style", "style="
// and "<script>" let `script type="module"`, `STYLE="…"`, `style = "…"`,
// `onerror="…"`, `class="a"style=` and `<svg/onload=` through, so this file has
// one checker, a table of vectors that must be caught, and the walk over the
// embedded templates on top of it. It covers the embedded defaults only: an
// operator's theme is not walked here (the deployment guide's upgrade check is
// the one for that).
package theme_test

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/khaines/blogflow"
)

// The vectors a theme can use to smuggle an inline style or script past a
// literal-substring guard, and the findings each one must produce.
var (
	reScriptTag   = regexp.MustCompile(`(?i)<\s*script[^>]*>`)
	reScriptSrc   = regexp.MustCompile(`(?i)\ssrc\s*=`)
	reStyleAttr   = regexp.MustCompile(`(?i)[^\w-]style\s*=`)
	reStyleElem   = regexp.MustCompile(`(?i)<\s*style\b`)
	reEventAttr   = regexp.MustCompile(`(?i)[^\w-]on[a-z]+\s*=`)
	reJavascriptU = regexp.MustCompile(`(?i)javascript:`)
)

// inlineStyleFindings returns what in src would be blocked by the strict
// policy. Every <script> tag is judged on its own: one with a src is the allowed
// form and must not hide the inline one next to it.
func inlineStyleFindings(src string) []string {
	var found []string
	for _, tag := range reScriptTag.FindAllString(src, -1) {
		if !reScriptSrc.MatchString(tag) {
			found = append(found, "inline <script>")
			break
		}
	}
	if reStyleElem.MatchString(src) {
		found = append(found, "inline <style> block")
	}
	if reStyleAttr.MatchString(src) {
		found = append(found, "style attribute")
	}
	if reEventAttr.MatchString(src) {
		found = append(found, "event-handler attribute")
	}
	if reJavascriptU.MatchString(src) {
		found = append(found, "javascript: URL")
	}
	return found
}

func TestDefaultTemplatesHaveNoInlineStyles(t *testing.T) {
	t.Parallel()

	var files int
	err := fs.WalkDir(blogflow.Defaults, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(blogflow.Defaults, path)
		if err != nil {
			return err
		}
		files++
		if found := inlineStyleFindings(string(data)); len(found) > 0 {
			t.Errorf("%s uses %s; the default CSP allows no inline styles and no inline scripts — "+
				"move the CSS to static/css/ and the code to static/js/",
				path, strings.Join(found, ", "))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking default templates: %v", err)
	}
	// A walk that sees no files proves nothing. That is what a wrong root or a
	// renamed directory looks like, and it would leave this guard green.
	if files == 0 {
		t.Fatal("the walk found no templates; the guard checks nothing")
	}
}

// TestInlineStyleChecker pins the checker itself against the vectors that a
// literal "<style" / "style=" / "<script>" guard misses, and against markup that
// is allowed, so the guard stays usable.
func TestInlineStyleChecker(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"literal style block", `<style>body{}</style>`, []string{"inline <style> block"}},
		{"literal script body", `<script>alert(1)</script>`, []string{"inline <script>"}},
		{"script with a type attribute", `<script type="module">x()</script>`, []string{"inline <script>"}},
		{"script with defer", `<script defer>x()</script>`, []string{"inline <script>"}},
		{"script with a nonce", `<script nonce="a">x()</script>`, []string{"inline <script>"}},
		{"script with a src, then an inline one", `<script src="/static/js/a.js"></script><script>b()</script>`, []string{"inline <script>"}},
		{"event handler", `<div onerror="alert(1)">x</div>`, []string{"event-handler attribute"}},
		{"event handler on an svg child", `<svg><circle onload="x()"/></svg>`, []string{"event-handler attribute"}},
		{"svg shorthand", `<svg/onload=alert(1)>`, []string{"event-handler attribute"}},
		{"uppercase style attribute", `<div STYLE="color:red">x</div>`, []string{"style attribute"}},
		{"spaced style attribute", `<div style = "color:red">x</div>`, []string{"style attribute"}},
		{"attribute without a space before style", `<div class="a"style="color:red">x</div>`, []string{"style attribute"}},
		{"style attribute after a template action", `{{if .X}}style="color:red"{{end}}`, []string{"style attribute"}},
		{"style attribute after a newline", "<div\n style=\"color:red\">x</div>", []string{"style attribute"}},
		{"javascript URL", `<a href="javascript:void(0)">x</a>`, []string{"javascript: URL"}},

		// Allowed markup: the guard must not fire on any of these.
		{"external stylesheet", `<link rel="stylesheet" href="/static/css/main.css">`, nil},
		{"external script", `<script src="/static/js/mermaid-init.js"></script>`, nil},
		{"external module script", `<script type="module" src="/static/js/a.js"></script>`, nil},
		{"class that starts with on-", `<div class="on-sale"><span class="style-guide">x</span></div>`, nil},
		{"data attributes", `<div data-style="x" data-on-click="y">x</div>`, nil},
		{"class named style", `<span class="style">x</span>`, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := inlineStyleFindings(tc.src)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("inlineStyleFindings(%q) = %v, want %v", tc.src, got, tc.want)
			}
		})
	}
}

// TestDefaultTemplatesHaveNoMetaCSP: a <meta> policy is enforced in addition to
// the header (the intersection), so a copy in a template can only ever block
// more than the configured policy allows.
func TestDefaultTemplatesHaveNoMetaCSP(t *testing.T) {
	t.Parallel()

	var files int
	err := fs.WalkDir(blogflow.Defaults, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(blogflow.Defaults, path)
		if err != nil {
			return err
		}
		files++
		if reMetaCSP.MatchString(string(data)) {
			t.Errorf("%s repeats the policy in a <meta> tag; the HTTP header is the only policy — "+
				"a meta copy is enforced in addition to it and can only block more", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking default templates: %v", err)
	}
	if files == 0 {
		t.Fatal("the walk found no templates; the guard checks nothing")
	}
}

var reMetaCSP = regexp.MustCompile(`(?i)http-equiv\s*=\s*["']?content-security-policy`)
