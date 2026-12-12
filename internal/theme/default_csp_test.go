// Guards the premise of the strict default Content-Security-Policy: the
// default theme must stay renderable with style-src 'self' and script-src
// 'self' (no inline <style> blocks, no style="" attributes, no inline
// <script> bodies), and the policy must live in the HTTP header only.
package theme_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/khaines/blogflow"
)

func TestDefaultTemplatesHaveNoInlineStyles(t *testing.T) {
	t.Parallel()

	err := fs.WalkDir(blogflow.Defaults, "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(blogflow.Defaults, path)
		if err != nil {
			return err
		}
		src := string(data)

		if strings.Contains(src, "<style") {
			t.Errorf("%s contains an inline <style> block; the default CSP has no style-src 'unsafe-inline' — move the CSS to static/css/", path)
		}
		if strings.Contains(src, "style=") {
			t.Errorf("%s contains a style attribute; the default CSP has no style-src 'unsafe-inline' — use a CSS class instead", path)
		}
		if strings.Contains(src, "<script>") {
			t.Errorf("%s contains an inline <script>; the default CSP only allows script-src 'self' — serve it from static/js/", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking default templates: %v", err)
	}
}

func TestDefaultBaseTemplateHasNoMetaCSP(t *testing.T) {
	t.Parallel()

	data, err := fs.ReadFile(blogflow.Defaults, "templates/base.html")
	if err != nil {
		t.Fatalf("reading base.html: %v", err)
	}
	if strings.Contains(string(data), "http-equiv=\"Content-Security-Policy\"") {
		t.Error("base.html must not duplicate the CSP in a <meta> tag: a meta policy is enforced in addition to the header and would re-block the inline styles Mermaid pages need")
	}
}
