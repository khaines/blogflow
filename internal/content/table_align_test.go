package content

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	blogflow "github.com/khaines/blogflow"
)

// tableConstructs is the class of Markdown a post can hold, not one table: every
// extension BlogFlow enables renders here, and a table appears inside a list
// item, a blockquote and a footnote as well as on its own. The oracle is "the
// rendered HTML contains no inline style, no event handler and no <style>
// element", asserted for the whole class at once.
var tableConstructs = []struct{ name, md, want string }{
	{"aligned table", "| a | b | c |\n|:-:|--:|:-|\n| 1 | 2 | 3 |\n", `<th class="cell-align-center">a</th>`},
	{"unaligned table", "| a | b |\n|---|---|\n| 1 | 2 |\n", "<table>"},
	{"table in a list item", "- item\n\n  | a | b |\n  |:--|--:|\n  | 1 | 2 |\n", `<th class="cell-align-right">b</th>`},
	{"table in a blockquote", "> | a | b |\n> |:--|--:|\n> | 1 | 2 |\n", `<td class="cell-align-left">1</td>`},
	{"table in a footnote", "Text[^1]\n\n[^1]: note\n\n    | a | b |\n    |:--|--:|\n    | 1 | 2 |\n", `<td class="cell-align-right">2</td>`},
	{"row shorter than its header", "| a | b | c |\n|:-:|--:|:-|\n| 1 |\n", `<td class="cell-align-center">1</td>`},
	{"footnote", "Text[^1]\n\n[^1]: note\n", `class="footnotes"`},
	{"task list", "- [x] done\n- [ ] open\n", `type="checkbox"`},
	{"strikethrough", "~~gone~~\n", "<del>"},
	{"linkify", "see https://linkify-host.test/x\n", "<a href="},
	{"typographer", "\"quotes\" -- dash ... 'single'\n", "&ldquo;"},
	{"highlighted code", "```go\nfmt.Println(1)\n```\n", `class="chroma"`},
	{"highlighted code with linenos=table", "```go {linenos=table}\nx := 1\ny := 2\n```\n", `class="lntable"`},
	{"highlighted code with hl_lines", "```go {hl_lines=[1]}\nx := 1\ny := 2\n```\n", `class="line hl"`},
	{"highlighted code with hl_style", "```go {hl_lines=[1],hl_style=bg:#ff0}\nx := 1\n```\n", `class="line hl"`},
	{"unordered list", "* a\n* b\n", "<ul>"},
	{"ordered list", "3. three\n4. four\n", `<ol start="3">`},
	{"blockquote", "> quoted\n", "<blockquote>"},
	{"image", "![alt](/static/x.png \"t\")\n", "<img"},
	{"heading", "## Heading\n", "<h2"},
}

var (
	reInlineStyle = regexp.MustCompile(`(?i)\sstyle\s*=`)
	reEventAttr   = regexp.MustCompile(`(?i)\son[a-z]+\s*=`)
	reStyleElem   = regexp.MustCompile(`(?i)<\s*style\b`)
)

// The renderer must not emit an attribute the strict policy blocks. A GFM table
// with alignment markers used to render style="text-align:center", which
// style-src 'self' blocks cell by cell (#371 F02).
func TestRender_NoInlineStyles(t *testing.T) {
	t.Parallel()

	r := NewRenderer()
	for _, tc := range tableConstructs {
		out, err := r.RenderString(tc.md)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		// Each construct must have rendered as the construct it is, or the row
		// proves nothing: a table that stopped parsing is still not blank.
		if !strings.Contains(out, tc.want) {
			t.Fatalf("%s rendered without %q:\n%s", tc.name, tc.want, out)
		}
		if m := reInlineStyle.FindString(out); m != "" {
			t.Errorf("%s emitted an inline style attribute (%q): %s", tc.name, m, out)
		}
		if m := reEventAttr.FindString(out); m != "" {
			t.Errorf("%s emitted an event-handler attribute (%q): %s", tc.name, m, out)
		}
		if m := reStyleElem.FindString(out); m != "" {
			t.Errorf("%s emitted a <style> element (%q): %s", tc.name, m, out)
		}
	}
}

// An aligned table renders a class per cell, taken from the alignment markers.
func TestRender_TableAlignmentUsesClasses(t *testing.T) {
	t.Parallel()

	r := NewRenderer()
	out, err := r.RenderString("| a | b | c |\n|:-:|--:|:-|\n| 1 | 2 | 3 |\n")
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}

	for _, want := range []string{
		`<th class="cell-align-center">a</th>`,
		`<th class="cell-align-right">b</th>`,
		`<th class="cell-align-left">c</th>`,
		`<td class="cell-align-center">1</td>`,
		`<td class="cell-align-right">2</td>`,
		`<td class="cell-align-left">3</td>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered table is missing %q:\n%s", want, out)
		}
	}
}

// A table without alignment markers carries no class at all: the stylesheet's
// own `text-align: left` is what a plain table wants.
func TestRender_UnalignedTableHasNoClass(t *testing.T) {
	t.Parallel()

	r := NewRenderer()
	out, err := r.RenderString("| a | b |\n|---|---|\n| 1 | 2 |\n")
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	if strings.Contains(out, "cell-align-") {
		t.Errorf("an unaligned table must not carry an alignment class:\n%s", out)
	}
}

// The stylesheet has to give each class meaning under both wrappers, or an
// aligned column silently left-aligns. The class names are taken from what the
// renderer emits, so the two cannot drift apart.
func TestDefaultCSSHasTableAlignRules(t *testing.T) {
	t.Parallel()

	out, err := NewRenderer().RenderString("| a | b | c |\n|:-:|--:|:-|\n| 1 | 2 | 3 |\n")
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	// The classes come from what the renderer emits, so a rename in one place
	// cannot leave the stylesheet behind.
	bodies := map[string]string{}
	for _, m := range regexp.MustCompile(`class="(cell-align-[a-z]+)"`).FindAllStringSubmatch(out, -1) {
		bodies[m[1]] = "text-align: " + strings.TrimPrefix(m[1], "cell-align-") + ";"
	}
	if len(bodies) != 3 {
		t.Fatalf("the renderer emitted %d alignment classes, want 3: %v", len(bodies), bodies)
	}

	css := string(readDefaultCSS(t))

	for class, body := range bodies {
		for _, wrapper := range []string{".post-content", ".page-content"} {
			// Match the selector as a whole token, allow a selector list, and
			// read the declaration block. Exactly one rule, or a later override
			// could disagree with this one.
			pattern := regexp.MustCompile(regexp.QuoteMeta(wrapper+" ."+class) + `\s*(?:,[^{}]*)?\{([^{}]*)\}`)
			matches := pattern.FindAllStringSubmatch(css, -1)
			if len(matches) != 1 {
				t.Errorf("main.css has %d rules for %q, want exactly 1; a post or page table column with %s would not be reliable",
					len(matches), wrapper+" ."+class, class)
				continue
			}
			if got := strings.TrimSpace(strings.Join(strings.Fields(matches[0][1]), " ")); got != body {
				t.Errorf("%q declares %q, want %q", wrapper+" ."+class, got, body)
			}
		}
	}

	// The rules must come after the blanket `text-align: left`, and win on
	// specificity: two classes beat one class plus one type selector.
	alignLeft := strings.Index(css, "text-align: left;")
	rules := strings.Index(css, ".post-content .cell-align-left")
	if alignLeft < 0 || rules < 0 || rules < alignLeft {
		t.Errorf("the .cell-align-* rules must follow the text-align: left rule (left at %d, rules at %d)", alignLeft, rules)
	}
}

// readDefaultCSS returns the embedded default stylesheet.
func readDefaultCSS(t *testing.T) []byte {
	t.Helper()
	css, err := fs.ReadFile(blogflow.Defaults, "static/css/main.css")
	if err != nil {
		t.Fatalf("reading main.css: %v", err)
	}
	return css
}
