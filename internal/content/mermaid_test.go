package content

import (
	"html/template"
	"testing"
)

// HasMermaid must be true exactly for the bodies in which mermaid-init.js finds a
// pre code.language-mermaid (#428).
func TestPostHasMermaid(t *testing.T) {
	t.Parallel()

	fence := func(info string) string { return "```" + info + "\ngraph TD\n```\n" }
	for _, tc := range []struct {
		md   string
		want bool
	}{
		{fence("mermaid"), true},
		{fence(" mermaid"), true},
		{fence(`mermaid title="a"`), true},
		{fence("mermaid {nohl=true}"), true},
		{fence("merm&#97;id"), true},
		{fence("mermaid\ttitle"), true},
		{fence("mermaid&#32;x"), true},
		{fence("x&#32;language-mermaid"), true},
		{"~~~mermaid\ngraph TD\n~~~\n", true},
		{"- item\n\n  ```mermaid\n  graph TD\n  ```\n", true},
		{"> ```mermaid\n> graph TD\n> ```\n", true},
		{"a[^1]\n\n[^1]: b\n\n    ```mermaid\n    graph TD\n    ```\n", true},
		{"```mermaid\ngraph TD\n", true},
		{fence("Mermaid"), false},
		{fence("mermaid{.x}"), false},
		{fence("mermaid-foo"), false},
		{fence("go"), false},
		{"    ```mermaid\n    graph TD\n    ```\n", false},
		{"<pre><code class=\"language-mermaid\">graph TD</code></pre>\n", false},
		{"A `<pre><code class=\"language-mermaid\">` span.\n", false},
		{"<div class=\"mermaid\">graph TD</div>\n", false},
		{"```\n<pre><code class=\"language-mermaid\">\n```\n", false},
	} {
		body, err := NewRenderer().RenderString(tc.md)
		if err != nil {
			t.Fatalf("%q: %v", tc.md, err)
		}
		post := &Post{Content: template.HTML(body)} //nolint:gosec // rendered by the production pipeline
		if got := post.HasMermaid(); got != tc.want {
			t.Errorf("%q: HasMermaid() = %v, want %v:\n%s", tc.md, got, tc.want, body)
		}
	}
}
