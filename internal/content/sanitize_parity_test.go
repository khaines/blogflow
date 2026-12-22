package content

import (
	"html"
	"regexp"
	"strings"
	"testing"

	"github.com/yuin/goldmark/util"
)

// The oracles below are the independent side of the sanitizer tests. They share
// no code with internal/content/sanitize.go: the emitter oracle uses goldmark's
// own util.URLEscape/EscapeHTML (the functions that actually write the
// attribute), the browser oracle uses the standard library's decoder, and the
// decision is a regex blocklist rather than the sanitizer's allowlist.

// oracleDangerousSchemes matches destinations a browser would treat as an active
// or externally-fetched scheme. It is deliberately a blocklist: it is written
// from the browser's side, not from the sanitizer's allowlist.
const oracleDangerousSchemes = `^(?i)(?:javascript|vbscript|data|file|ms-msdt|ftp|tel|blob|about|jar|ms-help|search-ms|hcp|res|ldap|ws|wss|chrome|view-source):`

var oracleDangerousScheme = regexp.MustCompile(oracleDangerousSchemes)

// oracleProtocolRelative matches a destination that inherits the scheme from the
// page, which loads from another origin.
var oracleProtocolRelative = regexp.MustCompile(`^[\s\x00-\x20]*[\\/]{2}`)

// oracleDangerous is the independent decision applied to one reading.
func oracleDangerous(s string) bool {
	return oracleDangerousScheme.MatchString(s) || oracleProtocolRelative.MatchString(s)
}

// emitterReading returns what a browser sees after goldmark's renderer writes
// the destination into the attribute: util.URLEscape resolves backslash escapes,
// character references and percent escapes, util.EscapeHTML escapes the result
// for the attribute, and the browser unescapes the attribute once.
func emitterReading(dest string) string {
	return html.UnescapeString(string(util.EscapeHTML(util.URLEscape([]byte(dest), true))))
}

// browserReading resolves the destination the way a browser would if every layer
// of encoding were honoured, using only the standard library. It has its own
// tolerant percent decoder so it does not inherit url.PathUnescape's
// all-or-nothing behaviour, which is the blind spot that would otherwise hide a
// payload behind one malformed escape.
func browserReading(dest string) string {
	const bound = 16
	for pass := 0; pass < bound; pass++ {
		next := oraclePercentDecode(html.UnescapeString(dest))
		if next == dest {
			return dest
		}
		dest = next
	}
	return dest
}

func oraclePercentDecode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHexByte(s[i+1]) && isHexByte(s[i+2]) {
			b.WriteByte(hexNibble(s[i+1])<<4 | hexNibble(s[i+2]))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexNibble(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// destinationAttrs extracts every href and src attribute value from rendered
// HTML, in document order.
var destinationAttr = regexp.MustCompile(`(?:href|src)="([^"]*)"`)

func destinationAttrs(rendered string) []string {
	matches := destinationAttr.FindAllStringSubmatch(rendered, -1)
	attrs := make([]string, 0, len(matches))
	for _, m := range matches {
		attrs = append(attrs, m[1])
	}
	return attrs
}

// generatorAxes are the dimensions of the deterministic destination generator.
// Each axis is a family of spellings for the same structural position; the
// product is what a payload list cannot give you, because it crosses the
// encodings that decoders disagree about instead of enumerating a few of them.
var generatorAxes = struct {
	prefix []string
	scheme []string
	sep    []string
	tail   []string
}{
	// Every non-empty prefix must be a *double* separator: a single one emits
	// `/host`, which is a root-relative path and proves nothing. The last three
	// carry a backslash before the reference, which only becomes a separator
	// because the renderer unescapes punctuation before resolving references.
	prefix: []string{
		"",
		"//",
		"&#47;&#47;",
		"&sol;&sol;",
		`\/\/`,
		`/\/`,
		"&#x000000002F;&#x000000002F;",
		"&#057;&#057;",
		`&\#47;&\#47;`,
		`&\#x000000002F;&\#x000000002F;`,
		`&sol\;&sol\;`,
	},
	scheme: []string{
		"javascript",
		"ms-msdt",
		"ftp",
		"vbscript",
		"data",
		"http",
		"https",
		"mailto",
		"&#0152;avascript",
		"java&#115;cript",
	},
	sep: []string{
		":",
		"&#58;",
		`&#58\;`,
		`\&colon;`,
		"&#38;colon;",
		"&colon;",
		"&#x3A;",
		"&#x000000003A;",
		"&#072;",
		"&#057;",
		"%3A",
		"%253A",
		`\:`,
		"&#92;:",
		"&#x09;:",
		`&\#58;`,
		`&\#x000000003A;`,
		`&colon\;`,
	},
	tail: []string{"alert(1)", "host/p.gif", "%zz", "%", ""},
}

// separatorControlList are the separators that cannot make a destination
// dangerous on their own, with the reason. They are exempt from the
// exhaustiveness check only because the emitter provably neutralises them; they
// still generate cases and still have to be refused if a reading says so.
var separatorControlList = map[string]string{
	"&#057;":  "octal slash: emits javascript/alert(1), a relative path",
	"%3A":     "the renderer keeps %3A as written, so the scheme never forms",
	"%253A":   "same, one layer further encoded",
	"&#92;:":  "emits a literal backslash before the colon, so no scheme parses",
	"&#x09;:": "emits a percent-escaped tab before the colon, so no scheme parses",
}

// generateDestinations returns the full product of generatorAxes, de-duplicated.
// It is deterministic: same axes, same destinations, same order, no random seed.
func generateDestinations() []string {
	seen := make(map[string]struct{}, 4096)
	var out []string
	add := func(dest string) {
		if _, ok := seen[dest]; ok {
			return
		}
		seen[dest] = struct{}{}
		out = append(out, dest)
	}
	for _, prefix := range generatorAxes.prefix {
		for _, scheme := range generatorAxes.scheme {
			for _, sep := range generatorAxes.sep {
				for _, tail := range generatorAxes.tail {
					add(prefix + scheme + sep + tail)
					if prefix != "" {
						// The prefix alone is the protocol-relative form; the
						// scheme-and-separator is noise in that case.
						add(prefix + tail)
					}
				}
			}
		}
	}
	return out
}

// TestGeneratorAxesProveSomething fails when an axis value generates no case the
// emitter oracle calls dangerous. Without it an axis entry can look thorough
// while proving nothing: a single `&#x000000002F;` prefix emits `/host`, which is
// a safe root-relative path, so the whole family was decorative.
func TestGeneratorAxesProveSomething(t *testing.T) {
	isDangerous := func(dest string) bool { return oracleDangerous(emitterReading(dest)) }

	// A prefix must be dangerous on its own, with nothing but a tail after it.
	// Scanning the full product for `HasPrefix` let a single-slash prefix pass on
	// the strength of a doubled one elsewhere in the product, which is exactly the
	// hole this check exists to catch: `/` emits `/alert(1)`, a safe path.
	for _, prefix := range generatorAxes.prefix {
		if prefix == "" {
			continue
		}
		proven := false
		for _, tail := range generatorAxes.tail {
			if isDangerous(prefix + tail) {
				proven = true
				break
			}
		}
		if !proven {
			t.Errorf("prefix %q generates no destination the emitter oracle calls dangerous on its own", prefix)
		}
	}

	for _, sep := range generatorAxes.sep {
		if reason, exempt := separatorControlList[sep]; exempt {
			if reason == "" {
				t.Errorf("separator %q is exempt without a reason", sep)
			}
			// An exempt separator must be harmless in fact, not only in name.
			for _, scheme := range generatorAxes.scheme {
				for _, tail := range generatorAxes.tail {
					if isDangerous(scheme + sep + tail) {
						t.Errorf("separator %q is on the control list but %q is dangerous to the emitter",
							sep, scheme+sep+tail)
					}
				}
			}
			continue
		}
		proven := false
		for _, scheme := range generatorAxes.scheme {
			for _, tail := range generatorAxes.tail {
				if isDangerous(scheme + sep + tail) {
					proven = true
					break
				}
			}
			if proven {
				break
			}
		}
		if !proven {
			t.Errorf("separator %q generates no destination the emitter oracle calls dangerous", sep)
		}
	}
}

// TestIsSafeURLParityWithEmitter is the main pin: for every generated
// destination, if the string the emitter writes (or a browser's fully decoded
// reading) is dangerous, isSafeURL must refuse it.
func TestIsSafeURLParityWithEmitter(t *testing.T) {
	all := generateDestinations()
	var dangerous int
	for _, dest := range all {
		emitted := oracleDangerous(emitterReading(dest))
		browser := oracleDangerous(browserReading(dest))
		if !emitted && !browser {
			continue
		}
		dangerous++
		if isSafeURL([]byte(dest)) {
			source := "emitter"
			if !emitted {
				source = "browser"
			}
			t.Fatalf("isSafeURL(%q) = true; %s oracle sees %q (emitted %q, browser %q)",
				dest, source,
				func() string {
					if emitted {
						return emitterReading(dest)
					}
					return browserReading(dest)
				}(),
				emitterReading(dest), browserReading(dest))
		}
	}
	if dangerous == 0 {
		t.Fatal("generator produced no dangerous destinations; the parity pin would pass vacuously")
	}
	t.Logf("parity: %d destinations, %d dangerous, all refused", len(all), dangerous)
}

// TestIsSafeURLParityThroughRenderer bounds the same property end to end: every
// generated destination that the oracles call dangerous must come back as
// #blocked from the renderer, in one document, under WithUnsafeHTML. The whole
// product is rendered: no stride, no cap, so no family can be skipped.
func TestIsSafeURLParityThroughRenderer(t *testing.T) {
	dests := generateDestinations()

	var md strings.Builder
	for _, dest := range dests {
		md.WriteString("[x](<" + dest + ">)\n\n")
	}
	rendered, err := NewRenderer(WithUnsafeHTML()).RenderString(md.String())
	if err != nil {
		t.Fatalf("RenderString: %v", err)
	}

	attrs := destinationAttrs(rendered)
	if len(attrs) != len(dests) {
		t.Fatalf("rendered %d destinations for %d inputs; a destination did not parse", len(attrs), len(dests))
	}
	blocked := 0
	for i, dest := range dests {
		attr := html.UnescapeString(attrs[i])
		if oracleDangerous(attr) {
			t.Fatalf("destination %q rendered as %q, which the oracle calls dangerous", dest, attr)
		}
		if oracleDangerous(emitterReading(dest)) {
			if attr != blockedURL {
				t.Fatalf("dangerous destination %q was not blocked: rendered %q", dest, attr)
			}
			blocked++
		}
	}
	if blocked == 0 {
		t.Fatal("no destination was dangerous; the render pass would prove nothing")
	}
	t.Logf("render: %d destinations, %d dangerous and blocked", len(dests), blocked)
}

// FuzzRenderSanitizer drives the whole pipeline with arbitrary destinations.
// CI runs the seeds only (never -fuzz); the seeds are drawn from the generator.
func FuzzRenderSanitizer(f *testing.F) {
	seeds := generateDestinations()
	for i := 0; i < len(seeds); i += 97 {
		f.Add(seeds[i])
	}
	f.Add(blockedURL)
	f.Add("https://example.com/a?b=c#d")

	f.Fuzz(func(t *testing.T, dest string) {
		if strings.ContainsAny(dest, "<>\n\r") {
			// Not a single-line angle-bracket destination; out of scope.
			t.Skip()
		}
		rendered, err := NewRenderer(WithUnsafeHTML()).RenderString("[x](<" + dest + ">)")
		if err != nil {
			t.Skip()
		}
		for _, attr := range destinationAttrs(rendered) {
			if value := html.UnescapeString(attr); oracleDangerous(value) {
				t.Fatalf("destination %q rendered as %q", dest, value)
			}
		}
	})
}
