package content

import (
	"html"
	"strings"
	"testing"
)

// dangerousCase is one destination that must never survive as an href/src, with
// a unique label so a failure names the spelling that got through.
type dangerousCase struct {
	label   string
	payload string
}

// dangerousDestinations are link and image destinations that must be blocked.
// They cover literal schemes, character references the emitter and HTML5 read
// differently, backslash escapes, control characters, percent escapes, nested
// encodings and protocol-relative forms.
var dangerousDestinations = []dangerousCase{
	// Literal schemes.
	{"literal-javascript", "javascript:alert(1)"},
	{"literal-javascript-upper", "JavaScript:alert(1)"},
	{"literal-vbscript", "vbscript:msgbox(1)"},
	{"literal-file", "file:///etc/passwd"},
	{"literal-data-html", "data:text/html;base64,PHNjcmlwdD4="},
	{"literal-ms-msdt", "ms-msdt:x"},
	{"literal-ftp", "ftp:x"},

	// Character-reference colons.
	{"entity-colon-named", "javascript&colon;alert(1)"},
	{"entity-colon-decimal", "javascript&#58;alert(1)"},
	{"entity-colon-hex", "javascript&#x3A;alert(1)"},
	{"entity-colon-leading-zero", "javascript&#0058;alert(1)"},
	{"entity-colon-backslash-after", `javascript&#58\;alert(1)`},
	{"entity-colon-backslash-before", `javascript\&colon;alert(1)`},
	{"entity-colon-double-encoded", "javascript&#38;colon;alert(1)"},

	// Numeric references the emitter reads as octal and HTML5 reads as decimal.
	{"entity-octal-072", "javascript&#072;alert(1)"},
	{"entity-octal-0072", "javascript&#0072;alert(1)"},
	{"entity-octal-00072", "javascript&#00072;alert(1)"},
	{"entity-octal-scheme-letter", "&#0152;avascript&colon;alert(1)"},

	// Encoded scheme letters.
	{"entity-scheme-letter", "&#106;avascript:alert(1)"},
	{"entity-scheme-letter-inside", "java&#115;cript&colon;alert(1)"},
	{"entity-scheme-all-hex", "&#x6A;&#x61;vascript:alert(1)"},

	// Control characters the URL parser drops.
	{"control-tab-entity", "jav&#x09;ascript:alert(1)"},
	{"control-lf-entity", "jav&#x0A;ascript:alert(1)"},
	{"control-tab-named", "java&Tab;script:alert(1)"},
	{"control-newline-named", "java&NewLine;script&colon;alert(1)"},
	{"control-tab-literal", "jav\tascript:alert(1)"},
	{"control-leading-space", "  javascript:alert(1)"},
	{"control-leading-tab", "\tjavascript:alert(1)"},
	{"control-trailing-space", "javascript:alert(1)  "},

	// Percent escapes.
	{"percent-colon", "javascript%3Aalert(1)"},
	{"percent-colon-double", "javascript%253Aalert(1)"},
	{"percent-scheme", "%6A%61%76%61%73%63%72%69%70%74%3Aalert(1)"},
	{"percent-with-bad-escape-after", "javascript%3Aalert(1)%zz"},
	{"percent-with-trailing-percent", "javascript%3Aalert(1)%"},

	// Backslash escapes the renderer unescapes before writing the attribute.
	{"backslash-colon", `javascript\:alert(1)`},
	{"backslash-inside-scheme", `java\script:alert(1)`},
	{"backslash-escape-entity-separator", `javascript&#58\;alert(1)`},

	// Protocol-relative forms, including slashes spelled as references.
	{"protocol-relative", "//evil.test/payload"},
	{"protocol-relative-entity", "&#47;&#47;evil.test/payload"},
	{"protocol-relative-entity-hex-wide", "&#x000000002F;&#x000000002F;evil.test/p.gif"},
	{"protocol-relative-entity-octal", "&#057;&#057;host"},
	{"protocol-relative-entity-named", "&sol;&sol;evil.test/payload"},
	{"protocol-relative-backslash", `\\evil.test/payload`},
	{"protocol-relative-mixed", `\/\/evil.test/payload`},
	{"protocol-relative-mixed-leading", `/\/evil.test/payload`},
	{"protocol-relative-slash-then-entity", "/&#47;host"},
	{"protocol-relative-slash-then-octal", "/&#057;host"},
	{"protocol-relative-triple-slash", "///evil.test/p"},

	// A backslash immediately before a reference: goldmark's renderer unescapes
	// punctuation *before* it resolves the reference, which is the only reason
	// these become dangerous. Nothing else in the table pins that order.
	{"backslash-before-entity-slash", `&\#47;&\#47;evil.test/p`},
	{"backslash-before-entity-slash-hex", `&\#x000000002F;&\#x000000002F;evil.test/p`},
	{"backslash-before-named-slash", `&sol\;&sol\;evil.test/p`},
	{"backslash-before-entity-colon", `javascript&\#58;alert(1)`},
	{"backslash-before-entity-colon-hex", `javascript&\#x000000003A;alert(1)`},
	{"backslash-before-named-colon", `javascript&colon\;alert(1)`},

	// Nested encodings past the decoder's bound.
	{"nested-four-layers", "javascript&#38;#38;#38;#58;alert(1)"},
	{"nested-percent-twelve-layers", "javascript" + nestedPercent(12) + "3Aalert(1)"},
}

// safeDestination is a legitimate destination and the exact href the renderer
// must produce for it. The expected value is written out rather than derived
// from the input, because escaping legitimately changes some of them.
type safeDestination struct {
	label string
	input string
	want  string
}

// safeDestinations must be allowed, and must survive into the output. Some of
// them are re-escaped by the renderer (a space becomes %20, a bare '%' becomes
// %25); that is normalisation, not blocking.
var safeDestinations = []safeDestination{
	{"https", "https://a.test", "https://a.test"},
	{"https-upper", "HTTPS://a.test/path?q=1", "HTTPS://a.test/path?q=1"},
	{"http-query", "http://a.test/a%20b?x=1&y=2", "http://a.test/a%20b?x=1&y=2"},
	{"mailto", "mailto:a@b.test", "mailto:a@b.test"},
	{"mailto-escaped-space", "mailto:a%20b@b.test", "mailto:a%20b@b.test"},
	{"root-relative", "/page", "/page"},
	{"root-relative-fragment", "/page#frag", "/page#frag"},
	{"fragment", "#id", "#id"},
	{"parent-relative", "../rel/path", "../rel/path"},
	{"dot-relative", "./rel/path", "./rel/path"},
	{"bare-relative", "images/pic.png", "images/pic.png"},
	{"query-trailing-percent", "?q=100%", "?q=100%25"},
	{"query-encoded-colon", "?q=%3A", "?q=%3A"},
	{"query-entity-colon", "search?q=&#58;", "search?q=:"},
	{"colon-after-path", "foo/bar:baz", "foo/bar:baz"},
	{"utf8", "https://a.test/%E2%9C%93", "https://a.test/%E2%9C%93"},
	// A relative filename that needs ./ so the colon cannot be read as a scheme.
	{"dot-relative-encoded-colon", "./foo%3Abar.html", "./foo%3Abar.html"},
	{"dot-relative-literal-colon", "./foo:bar.html", "./foo:bar.html"},
	// Nested encodings below the decode bound stay allowed.
	{"nested-below-bound", "./foo%25253Abar.html", "./foo%25253Abar.html"},
	{"https-nested-below-bound", "https://a.test/?q=%25253A", "https://a.test/?q=%25253A"},
	{"https-mixed-query", "https://a.test/s?x=1&y=%3A", "https://a.test/s?x=1&y=%3A"},
}

// knownOverBlocks are destinations that are not dangerous in a browser but are
// blocked anyway. They are listed so the conservatism is a decision, not an
// accident: relaxing one means editing this table with a reason.
var knownOverBlocks = []struct {
	label   string
	payload string
	why     string
}{
	{
		"percent-protocol-relative", "%2F%2Fevil.test/p.gif",
		"a browser treats %2F%2F as a same-origin path; blocked rather than reasoning about percent decoding",
	},
	{
		"encoded-colon-filename", "foo%3Abar.html",
		"the decoded reading sees a scheme-like prefix; write ./foo%3Abar.html instead",
	},
	{
		"encoded-colon-filename-2", "note%3A1.md",
		"same: a relative filename with an encoded colon needs a leading ./",
	},
	{
		"named-entity-slash", "foo&sol;bar:baz",
		"the as-written reading sees a scheme-like prefix before the colon",
	},
}

func TestIsSafeURL_DangerousDestinationsRejected(t *testing.T) {
	for _, tc := range dangerousDestinations {
		if isSafeURL([]byte(tc.payload)) {
			t.Errorf("%s: isSafeURL(%q) = true, want false", tc.label, tc.payload)
		}
	}
}

func TestIsSafeURL_SafeDestinationsAllowed(t *testing.T) {
	for _, tc := range safeDestinations {
		if !isSafeURL([]byte(tc.input)) {
			t.Errorf("%s: isSafeURL(%q) = false, want true", tc.label, tc.input)
		}
	}
}

func TestIsSafeURL_KnownOverBlocks(t *testing.T) {
	for _, tc := range knownOverBlocks {
		if isSafeURL([]byte(tc.payload)) {
			t.Errorf("%s: isSafeURL(%q) = true; it is on the known-over-block list (%s)",
				tc.label, tc.payload, tc.why)
		}
	}
}

// rendererModes are the two renderer configurations production and tests can
// use. Both must sanitize: the sanitizer must not depend on goldmark's own
// dangerous-URL filter, which only exists in safe mode.
func rendererModes() map[string]*Renderer {
	return map[string]*Renderer{
		"safe":   NewRenderer(),
		"unsafe": NewRenderer(WithUnsafeHTML()),
	}
}

// dangerousContexts puts one destination into every Markdown construct that
// renders an href or src. wantBlocked is the number of #blocked destinations
// the construct must contain.
func dangerousContexts(payload string) []struct {
	name        string
	markdown    string
	wantBlocked int
} {
	return []struct {
		name        string
		markdown    string
		wantBlocked int
	}{
		{"inline-link", "[x](<" + payload + ">)", 1},
		{"image", "![x](<" + payload + ">)", 1},
		{"image-in-link", "[![x](<" + payload + ">)](https://a.test/)", 1},
		{"reference-full", "[x][r]\n\n[r]: <" + payload + ">", 1},
		{"reference-collapsed", "[x][]\n\n[x]: <" + payload + ">", 1},
		{"reference-shortcut", "[x]\n\n[x]: <" + payload + ">", 1},
		{"table-cell", "| a |\n| --- |\n| [x](<" + payload + ">) |", 1},
		{"footnote-body", "note[^1]\n\n[^1]: [x](<" + payload + ">)", 1},
		{"after-replaced-sibling", "<foo:bar> [x](<" + payload + ">)", 1},
	}
}

// TestRender_BlockedInEveryContextAndSink renders every dangerous destination in
// every construct and both renderer modes. A destination is only considered
// blocked when the sanitizer replaced it: an href blanked by goldmark's own
// filter (href="") counts as a miss.
func TestRender_BlockedInEveryContextAndSink(t *testing.T) {
	for mode, renderer := range rendererModes() {
		for _, tc := range dangerousDestinations {
			for _, ctx := range dangerousContexts(tc.payload) {
				out, err := renderer.RenderString(ctx.markdown)
				if err != nil {
					t.Fatalf("%s/%s/%s: RenderString: %v", mode, tc.label, ctx.name, err)
				}
				attrs := destinationAttrs(out)
				if len(attrs) == 0 {
					t.Fatalf("%s/%s/%s: produced no href/src; the case cannot prove anything",
						mode, tc.label, ctx.name)
				}
				for _, attr := range attrs {
					if value := html.UnescapeString(attr); oracleDangerous(value) {
						t.Fatalf("%s/%s/%s: destination %q rendered as %q", mode, tc.label, ctx.name, tc.payload, value)
					}
				}
				if got := strings.Count(out, blockedURL); got < ctx.wantBlocked {
					t.Fatalf("%s/%s/%s: %d blocked destinations, want %d: %s",
						mode, tc.label, ctx.name, got, ctx.wantBlocked, out)
				}
			}
		}
	}
}

// TestRender_SafeDestinationsPreserved checks that legitimate destinations are
// not blocked and not rewritten.
func TestRender_SafeDestinationsPreserved(t *testing.T) {
	for mode, renderer := range rendererModes() {
		for _, tc := range safeDestinations {
			out, err := renderer.RenderString("[x](<" + tc.input + ">)")
			if err != nil {
				t.Fatalf("%s/%s: RenderString: %v", mode, tc.label, err)
			}
			attrs := destinationAttrs(out)
			if len(attrs) != 1 {
				t.Fatalf("%s/%s: %d destinations, want 1: %s", mode, tc.label, len(attrs), out)
			}
			if got := html.UnescapeString(attrs[0]); got != tc.want {
				t.Errorf("%s/%s: href = %q, want %q", mode, tc.label, got, tc.want)
			}
			if strings.Contains(out, blockedURL) {
				t.Errorf("%s/%s: legitimate destination blocked: %s", mode, tc.label, out)
			}
		}
	}
}

// nestedPercent spells a percent escape nested depth layers deep, e.g. depth 2
// is "%2525". One decoder pass removes exactly one layer.
func nestedPercent(depth int) string {
	return "%" + strings.Repeat("25", depth)
}

// TestDecodeBoundFailsClosed covers the decode bound: payloads at and past the
// bound are refused, while a literal allowed scheme is not refused for the bound
// alone.
func TestDecodeBoundFailsClosed(t *testing.T) {
	// Decoded to ':' within the bound.
	threeLayers := "javascript" + nestedPercent(3) + "3Aalert(1)"
	if isSafeURL([]byte(threeLayers)) {
		t.Errorf("three-layer payload %q was allowed", threeLayers)
	}
	// Still changing at the bound: refused because the emitted form cannot be
	// shown to be safe.
	pastBound := "javascript" + nestedPercent(12) + "3Aalert(1)"
	if isSafeURL([]byte(pastBound)) {
		t.Errorf("past-bound payload %q was allowed", pastBound)
	}
	// A literal allowed scheme is not refused for the bound alone: nesting
	// below an explicit https: cannot change the scheme.
	deepAllowed := "https://a.test/?q=" + nestedPercent(12) + "3A"
	if !isSafeURL([]byte(deepAllowed)) {
		t.Errorf("deep https destination %q was refused", deepAllowed)
	}
}

// TestDecodeURLFixedPointRunsToFixedPoint checks the loop itself: it reports a
// fixed point only when the value has stopped changing.
func TestDecodeURLFixedPointRunsToFixedPoint(t *testing.T) {
	tests := []struct {
		in       string
		want     string
		wantOK   bool
		comments string
	}{
		{"plain", "plain", true, "no encoding"},
		{"javascript&#58;alert(1)", "javascript:alert(1)", true, "one entity layer"},
		{"javascript%253Aalert(1)", "javascript:alert(1)", true, "two percent layers"},
		{"?q=100%", "?q=100%", true, "trailing percent is left alone"},
		{"javascript%3Aalert(1)%zz", "javascript:alert(1)%zz", true, "a bad escape does not stop the good one"},
		{"javascript" + nestedPercent(12) + "3Aalert(1)", "", false, "bound reached"},
	}
	for _, tt := range tests {
		got, ok := decodeURLFixedPoint(tt.in)
		if tt.wantOK != ok {
			t.Errorf("%s: decodeURLFixedPoint(%q) ok = %v, want %v (%q)", tt.comments, tt.in, ok, tt.wantOK, got)
		}
		if tt.wantOK && got != tt.want {
			t.Errorf("%s: decodeURLFixedPoint(%q) = %q, want %q", tt.comments, tt.in, got, tt.want)
		}
	}
}

// TestSanitizerChecksEverySibling pins #399: replacing a node during the AST
// walk used to detach it, so the walker skipped every following sibling.
func TestSanitizerChecksEverySibling(t *testing.T) {
	cases := []struct {
		name        string
		markdown    string
		wantBlocked int
		wantNoHref  []string
	}{
		{
			name:        "two-autolinks-then-link-and-image",
			markdown:    "<foo:bar> <foo:baz> [x](//evil.test/a) ![y](//evil.test/b.png)",
			wantBlocked: 2,
			wantNoHref:  []string{"//evil.test"},
		},
		{
			name:        "linkify-then-link",
			markdown:    "ftp://a.test/x [y](//evil.test/a)",
			wantBlocked: 1,
			wantNoHref:  []string{"//evil.test"},
		},
		{
			name:        "table-cell",
			markdown:    "| a |\n| --- |\n| <foo:bar> [x](//evil.test/a) |",
			wantBlocked: 1,
			wantNoHref:  []string{"//evil.test"},
		},
		{
			name:        "footnote",
			markdown:    "note[^1]\n\n[^1]: <foo:bar> [x](//evil.test/a)",
			wantBlocked: 1,
			wantNoHref:  []string{"//evil.test"},
		},
		{
			name:        "image-alt-text",
			markdown:    "![<foo:bar> x](//evil.test/b.png)",
			wantBlocked: 1,
			wantNoHref:  []string{"//evil.test"},
		},
	}
	for mode, renderer := range rendererModes() {
		for _, tc := range cases {
			out, err := renderer.RenderString(tc.markdown)
			if err != nil {
				t.Fatalf("%s/%s: RenderString: %v", mode, tc.name, err)
			}
			if got := strings.Count(out, blockedURL); got < tc.wantBlocked {
				t.Errorf("%s/%s: %d blocked destinations, want at least %d: %s",
					mode, tc.name, got, tc.wantBlocked, out)
			}
			for _, banned := range tc.wantNoHref {
				if strings.Contains(out, `href="`+banned) || strings.Contains(out, `src="`+banned) {
					t.Errorf("%s/%s: %q survived: %s", mode, tc.name, banned, out)
				}
			}
		}
	}
}

// TestSanitizerAutolinkBecomesText checks the autolink path: a blocked autolink
// keeps its label as text and produces no href.
func TestSanitizerAutolinkBecomesText(t *testing.T) {
	for mode, renderer := range rendererModes() {
		for _, md := range []string{`<ms-msdt:x>`, `<foo:bar>`, `<javascript:alert(1)>`} {
			out, err := renderer.RenderString(md)
			if err != nil {
				t.Fatalf("%s: RenderString(%q): %v", mode, md, err)
			}
			if attrs := destinationAttrs(out); len(attrs) != 0 {
				t.Errorf("%s: %q produced %v, want no destination", mode, md, attrs)
			}
			if !strings.Contains(out, "x") && !strings.Contains(out, "foo:bar") && !strings.Contains(out, "javascript:alert(1)") {
				t.Errorf("%s: %q lost its label: %s", mode, md, out)
			}
		}
	}
}

// TestParseFrontMatter_ImageAllowedAndRefused pins the front matter image check.
// The value is emitted literally by the template, so it is checked as written.
func TestParseFrontMatter_ImageAllowedAndRefused(t *testing.T) {
	allowed := []string{
		"shot%3A1.png",
		"images/hero.png",
		"/static/media/images/hero.png",
		"https://cdn.a.test/a.png?x=1&y=%3A",
	}
	for _, image := range allowed {
		doc := "---\ntitle: \"T\"\ndate: 2025-06-01\nimage: \"" + image + "\"\n---\nbody\n"
		fm, _, err := ParseFrontMatter([]byte(doc))
		if err != nil {
			t.Errorf("image %q: ParseFrontMatter error: %v", image, err)
			continue
		}
		if fm == nil || fm.Image != image {
			t.Errorf("image %q: not parsed (%+v)", image, fm)
		}
	}

	const wantErr = "front matter: image is not allowed: use an http or https URL, or a path such as /static/media/images/hero.png"
	// yaml is the already-escaped YAML scalar, so the parsed value is exactly
	// what the case is about (a double-quoted YAML scalar processes backslashes).
	refused := []struct {
		label string
		yaml  string
	}{
		{"protocol-relative", `"//h"`},
		{"two-backslashes", `"\\\\h"`},
		{"slash-backslash", `"/\\h"`},
		{"slash-tab-slash", `"/\t/h"`},
		{"javascript", `"javascript:alert(1)"`},
		// mailto is a link scheme, not an image scheme.
		{"mailto", `"mailto:a@b.test"`},
		{"mailto-upper", `"MAILTO:a@b.test"`},
		{"mailto-leading-space", `" mailto:a@b.test"`},
	}
	for _, tc := range refused {
		doc := "---\ntitle: \"T\"\ndate: 2025-06-01\nimage: " + tc.yaml + "\n---\nbody\n"
		_, _, err := ParseFrontMatter([]byte(doc))
		if err == nil {
			t.Errorf("%s: image was accepted, want refused", tc.label)
			continue
		}
		if err.Error() != wantErr {
			t.Errorf("%s: error = %q, want %q", tc.label, err.Error(), wantErr)
		}
	}
}

// TestSafeReadingOrder checks the ordering rule of the decision: a destination
// that is empty only after normalisation is a relative reference, not an index
// into an empty string.
func TestSafeReadingOrder(t *testing.T) {
	for _, in := range []string{"", " ", "&#32;", "\t", " \t\r\n "} {
		if !safeReading(in, allowedSchemes) {
			t.Errorf("safeReading(%q) = false, want true", in)
		}
	}
	for _, in := range []string{"//h", `\\h`, `/\h`, "/\t/h", "#frag", "/path", "javascript:", " mailto:a@b.test "} {
		want := in != "//h" && in != `\\h` && in != `/\h` && in != "/\t/h" && in != "javascript:"
		if got := safeReading(in, allowedSchemes); got != want {
			t.Errorf("safeReading(%q) = %v, want %v", in, got, want)
		}
	}
}
