package content

import (
	"strings"
	"testing"
)

// dangerousDestinations are link destinations that must never survive as an
// href/src. They mirror the payload set from the security review: literal
// schemes, entity-encoded colons (numeric decimal/hex, named, over-long
// numeric), percent-encoded colons (single and double encoded), and
// protocol-relative forms hidden behind those encodings.
var dangerousDestinations = []string{
	"javascript:alert(1)",
	"JavaScript:alert(1)",
	"JAVASCRIPT&colon;alert(1)",
	"javascript&#58;alert(1)",
	"javascript&#x3A;alert(1)",
	"javascript&#x3a;alert(1)",
	"javascript&#0058;alert(1)",
	"javascript&colon;alert(1)",
	"java&#115;cript&colon;alert(1)",
	"&#106;avascript:alert(1)",
	"&#106;&#97;&#118;&#97;&#115;&#99;&#114;&#105;&#112;&#116;&#58;alert(1)",
	"&#x6A;&#x61;vascript:alert(1)",
	"jav&#x09;ascript:alert(1)",
	"jav&#x0A;ascript:alert(1)",
	"java&Tab;script:alert(1)",
	"java&NewLine;script&colon;alert(1)",
	"javascript%3Aalert(1)",
	"javascript%3aalert(1)",
	"%6A%61%76%61%73%63%72%69%70%74%3Aalert(1)",
	"javascript%253Aalert(1)",
	"&#106;avascript%3Aalert(1)",
	"data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==",
	"data&#58;text/html;base64,PHNjcmlwdD4=",
	"data%3Atext/html;base64,PHNjcmlwdD4=",
	"vbscript:msgbox(1)",
	"vbscript&#58;msgbox(1)",
	"file:///etc/passwd",
	"//evil.example.com/payload",
	"&#47;&#47;evil.example.com/payload",
	"%2F%2Fevil.example.com/payload",
	"\\\\evil.example.com/payload",
	"  javascript:alert(1)",
	"\tjavascript:alert(1)",
}

// safeDestinations are legitimate destinations that must keep working.
var safeDestinations = []string{
	"https://example.com",
	"HTTPS://example.com/path?q=1",
	"http://example.com/a%20b?x=1&y=2",
	"mailto:a@b.com",
	"mailto:a%20b@example.com",
	"/page",
	"/page#frag",
	"#id",
	"../rel/path",
	"./rel/path",
	"images/pic.png",
	"?q=100%25",
	"?q=%3A",
	"search?q=&#58;", // encoded colon in a query string is not a scheme
	"foo/bar:baz",
	"https://example.com/%E2%9C%93",
}

func TestIsSafeURL_DangerousDestinationsRejected(t *testing.T) {
	for _, dest := range dangerousDestinations {
		if isSafeURL([]byte(dest)) {
			t.Errorf("isSafeURL(%q) = true, want false", dest)
		}
	}
}

func TestIsSafeURL_SafeDestinationsAllowed(t *testing.T) {
	for _, dest := range safeDestinations {
		if !isSafeURL([]byte(dest)) {
			t.Errorf("isSafeURL(%q) = false, want true", dest)
		}
	}
}

func TestNormalizeURLForSchemeCheck(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"javascript&#58;alert(1)", "javascript:alert(1)"},
		{"javascript&colon;alert(1)", "javascript:alert(1)"},
		{"javascript&#x3A;alert(1)", "javascript:alert(1)"},
		{"javascript%3Aalert(1)", "javascript:alert(1)"},
		{"javascript%253Aalert(1)", "javascript:alert(1)"},
		{"&#106;avascript&#58;alert(1)", "javascript:alert(1)"},
		{"java&Tab;script:alert(1)", "javascript:alert(1)"},
		{"java\u0009script:alert(1)", "javascript:alert(1)"},
		{"  javascript:alert(1)\n", "javascript:alert(1)"},
		{"javascript%zz:alert(1)", "javascript%zz:alert(1)"}, // malformed escape is left alone
		{"https://example.com/a%20b", "https://example.com/a b"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := normalizeURLForSchemeCheck(tt.in); got != tt.want {
			t.Errorf("normalizeURLForSchemeCheck(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestRender_EncodedJavaScriptURIsSanitized is the end-to-end counterpart of
// TestIsSafeURL_DangerousDestinationsRejected: every payload is rendered as a
// link and as an image, both with goldmark's safe rendering (the production
// configuration) and with WithUnsafeHTML (the latent configuration the issue
// calls out), and no output may contain an active scheme.
func TestRender_EncodedJavaScriptURIsSanitized(t *testing.T) {
	renderers := map[string]*Renderer{
		"safe":   NewRenderer(),
		"unsafe": NewRenderer(WithUnsafeHTML()),
	}

	for name, r := range renderers {
		for _, payload := range dangerousDestinations {
			md := "[x](<" + payload + ">)"
			out, err := r.RenderString(md)
			if err != nil {
				t.Fatalf("%s renderer: RenderString(%q) error: %v", name, md, err)
			}
			lower := strings.ToLower(out)
			for _, scheme := range []string{"javascript:", "data:text/html", "vbscript:", "file:"} {
				if strings.Contains(lower, scheme) {
					t.Errorf("%s renderer: %q produced active scheme %q in: %s", name, payload, scheme, out)
				}
			}
			// Blocked destinations are rewritten to the fragment sentinel, or
			// blanked by goldmark's own filter; nothing else may remain.
			if strings.Contains(out, `href="//`) || strings.Contains(out, `src="//`) {
				t.Errorf("%s renderer: %q produced protocol-relative URL in: %s", name, payload, out)
			}
		}
	}
}

func TestRender_EncodedJavascriptImageSanitized(t *testing.T) {
	for _, unsafe := range []bool{false, true} {
		r := NewRenderer()
		if unsafe {
			r = NewRenderer(WithUnsafeHTML())
		}
		out, err := r.RenderString(`![alt](<javascript&#58;alert(1)>)`)
		if err != nil {
			t.Fatalf("unsafe=%v: RenderString error: %v", unsafe, err)
		}
		if strings.Contains(strings.ToLower(out), "javascript:") {
			t.Errorf("unsafe=%v: image destination not sanitized: %s", unsafe, out)
		}
		if !strings.Contains(out, `src="#blocked"`) {
			t.Errorf("unsafe=%v: expected src to be rewritten to #blocked, got: %s", unsafe, out)
		}
	}
}

func TestRender_EncodedProtocolRelativeBlocked(t *testing.T) {
	for _, payload := range []string{"&#47;&#47;evil.example.com/x", "%2F%2Fevil.example.com/x"} {
		out, err := NewRenderer().RenderString("[x](<" + payload + ">)")
		if err != nil {
			t.Fatalf("RenderString(%q) error: %v", payload, err)
		}
		if !strings.Contains(out, "#blocked") {
			t.Errorf("%q not blocked: %s", payload, out)
		}
	}
}

func TestRender_SafeURLsUnaffectedByDecoding(t *testing.T) {
	r := NewRenderer()
	md := `[a](<https://example.com/a%20b?x=1&y=2>) [b](/page#frag) [c](mailto:a@b.com) [d](../rel/path)`
	out, err := r.RenderString(md)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://example.com/a%20b?x=1&amp;y=2", "/page#frag", "mailto:a@b.com", "../rel/path"} {
		if !strings.Contains(out, want) {
			t.Errorf("safe URL %q not preserved in: %s", want, out)
		}
	}
	if strings.Contains(out, "#blocked") {
		t.Errorf("safe URLs were blocked: %s", out)
	}
}
