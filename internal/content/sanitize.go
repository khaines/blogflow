package content

import (
	"html"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// allowedSchemes are the only URL schemes permitted in rendered link and image
// destinations.
var allowedSchemes = map[string]bool{
	"http":   true,
	"https":  true,
	"mailto": true,
}

// imageSchemes are the schemes a front matter `image` may use. `mailto:` is not
// one of them: the default theme writes the value only into the social-card tags
// (og:image, twitter:image), where a mailto is useless, and the pre-hardening
// check let it through because it shared the link allowlist.
var imageSchemes = map[string]bool{
	"http":  true,
	"https": true,
}

// blockedURL replaces a destination that failed the check. A fragment keeps the
// rendered link inert without removing the author's text.
const blockedURL = "#blocked"

// maxURLDecodePasses bounds how many times the fully decoded reading of a
// destination is re-decoded. Nested encodings (%253A, &#38;#58;) need one pass
// per layer; a value that is still changing at the bound is treated as unsafe
// (see isSafeURL), so the bound costs a constant amount of work and never lets
// a decoder-difference become an allow.
const maxURLDecodePasses = 8

// blockedCountKey carries the number of destinations Transform blocked for one
// render. It is created once at package level because goldmark sizes a parser
// context from a global counter; the count is per render, never per sanitizer.
var blockedCountKey = parser.NewContextKey()

// linkSanitizer is a goldmark AST transformer that removes dangerous URL schemes.
//
// The walk only classifies nodes that need a structural change (*ast.AutoLink)
// and applies those replacements after ast.Walk returns. Replacing a node while
// the walker is iterating detaches it (RemoveChild clears its next-sibling
// pointer), and the walker advances with NextSibling, so every sibling after the
// replaced node would be left unchecked (#399).
type linkSanitizer struct{}

func (ls *linkSanitizer) Transform(node *ast.Document, reader text.Reader, pc parser.Context) {
	var blockedAutolinks []*ast.AutoLink
	blocked := 0

	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Link:
			if !isSafeURL(v.Destination) {
				v.Destination = []byte(blockedURL)
				blocked++
			}
		case *ast.Image:
			if !isSafeURL(v.Destination) {
				v.Destination = []byte(blockedURL)
				blocked++
			}
		case *ast.AutoLink:
			if !isSafeURL(v.URL(reader.Source())) {
				blockedAutolinks = append(blockedAutolinks, v)
				blocked++
			}
		}
		return ast.WalkContinue, nil
	})

	for _, v := range blockedAutolinks {
		parent := v.Parent()
		if parent == nil {
			continue
		}
		parent.ReplaceChild(parent, v, ast.NewString(v.Label(reader.Source())))
	}

	// Counting only observes the decisions above: nothing here, in isSafeURL or in
	// the logger may consult the count.
	pc.Set(blockedCountKey, blocked)
}

// isSafeURL reports whether a link or image destination may be published.
//
// Guarantee: no Markdown link, image or autolink renders an href/src that a
// browser resolves to a scheme outside http/https/mailto, or to a
// protocol-relative URL that leaves the site, in either renderer mode
// (safe and WithUnsafeHTML), whatever its siblings are. Raw HTML passed through
// by WithUnsafeHTML() is out of scope: it is not a Markdown destination.
//
// The destination is checked in three readings, and any one of them being
// unsafe blocks it:
//
//   - as written, which catches literal javascript: and //host;
//   - as goldmark's HTML renderer emits it (util.URLEscape), because that is the
//     string the browser's URL parser sees. The renderer resolves backslash
//     escapes and character references and percent-escapes the rest, so the
//     emitted form can differ from the source in the one place that decides the
//     scheme: `javascript\:alert(1)` is emitted as `javascript:alert(1)`, and
//     `&#072;` is emitted as `:` (the renderer reads a leading-zero numeric
//     reference as octal, HTML5 reads it as decimal 72 = 'H');
//   - fully decoded (character references and percent escapes to a fixed point),
//     which blocks nested encodings a later renderer or a proxy might resolve.
//
// Reading 2 is not extra conservatism: it is the destination the browser
// actually parses for a link or an image, so it is the reading that matters.
// Reading 3 is the deliberately stricter one, and it is why some legitimate but
// ambiguous destinations (for example a relative filename containing %3A) have
// to be written as ./name%3A.md.
func isSafeURL(dest []byte) bool {
	raw := string(dest)
	decoded, ok := decodeURLFixedPoint(raw)
	if !ok && !hasLiteralAllowedScheme(raw) {
		// Still changing at the bound: we cannot show the emitted form is safe.
		return false
	}
	return safeReading(raw, allowedSchemes) &&
		safeReading(string(util.URLEscape(dest, true)), allowedSchemes) &&
		safeReading(decoded, allowedSchemes)
}

// isSafeImageURL reports whether a front matter `image` value may be published.
//
// Guarantee: the value is either an http or https URL, or a path on this site
// (root-relative, relative, or a `#fragment`); anything a browser would read as
// protocol-relative — `//host`, `\\host`, `/\host`, `/<tab>/host` — and any
// other scheme, `mailto:` included, is refused, and a refused value skips the
// whole post.
//
// It has its own guarantee because the value does not go through goldmark: the
// default theme emits it literally into the social-card tags, so the only string
// a browser can see is the one as written. Checking it with the
// full isSafeURL readings would refuse legitimate filenames such as
// shot%3A1.png, which are same-origin paths; sharing the link allowlist would
// accept `mailto:`, which is not an image.
func isSafeImageURL(raw string) bool {
	return safeReading(raw, imageSchemes)
}

// safeReading decides one reading of a destination.
//
// Tabs, CR and LF are dropped and surrounding control characters and spaces
// trimmed. An empty value or a fragment is allowed. One leading `/` or `\` is
// allowed; two or more, in any mix, are refused. Otherwise a scheme exists only
// if `:` comes before any `/`, `?` or `#`, and it must be in `schemes`. This
// allows `foo/bar:baz` and `?q=a:b`, which the earlier check refused; a browser
// reads both as relative.
//
// `schemes` is a parameter because a front matter image and a Markdown link do
// not allow the same set: an image cannot use mailto:.
func safeReading(s string, schemes map[string]bool) bool {
	// Normalisation before every branch: browsers drop tab/CR/LF and trim
	// surrounding C0 controls and spaces before they parse a URL, so a
	// destination that is empty only after normalisation must not be indexed.
	s = stripURLControlChars(s)
	if s == "" {
		return true // empty destination: relative to this page
	}
	if s[0] == '#' {
		return true // fragment
	}
	if s[0] == '/' || s[0] == '\\' {
		// Root-relative is fine; two or more leading separators (in any mix of
		// '/' and '\', since the page is served over a special scheme) inherit
		// the scheme from the page and point off-site.
		separators := 0
		for separators < len(s) && (s[separators] == '/' || s[separators] == '\\') {
			separators++
		}
		return separators < 2
	}
	// Anything before the first '/', '?' or '#' is the scheme position. If the
	// first of those is not ':', this is a relative reference.
	i := strings.IndexAny(s, ":/?#")
	if i < 0 || s[i] != ':' {
		return true
	}
	return schemes[strings.ToLower(s[:i])]
}

// hasLiteralAllowedScheme reports whether s already begins with an allowed
// scheme, ignoring case and surrounding control characters. It is used to keep
// a legitimate absolute URL from being refused only because it is nested deep
// enough to exceed maxURLDecodePasses; the other readings still apply.
func hasLiteralAllowedScheme(s string) bool {
	s = strings.ToLower(stripURLControlChars(s))
	for scheme := range allowedSchemes {
		if strings.HasPrefix(s, scheme+":") {
			return true
		}
	}
	return false
}

// stripURLControlChars removes the characters a browser drops while parsing a
// URL (tab, CR, LF anywhere) and trims leading/trailing C0 controls and spaces.
func stripURLControlChars(s string) string {
	if strings.ContainsAny(s, "\t\n\r") {
		s = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(s)
	}
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

// decodeURLFixedPoint resolves HTML character references (numeric and named) and
// percent escapes until the value stops changing.
//
// ok is false when the value was still changing at maxURLDecodePasses; the
// returned string is then the value after the last pass.
func decodeURLFixedPoint(s string) (decoded string, ok bool) {
	for pass := 0; ; pass++ {
		next := unescapePercentTolerant(html.UnescapeString(s))
		if next == s {
			return s, true
		}
		if pass+1 >= maxURLDecodePasses {
			return next, false
		}
		s = next
	}
}

// unescapePercentTolerant decodes every valid %XX escape on its own and leaves
// invalid ones (a trailing '%', '%zz') alone. Decoding all-or-nothing would let
// one malformed escape anywhere in a destination suppress decoding of the colon
// that decides the scheme.
func unescapePercentTolerant(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHexDigit(s[i+1]) && isHexDigit(s[i+2]) {
			b.WriteByte(unhexDigit(s[i+1])<<4 | unhexDigit(s[i+2]))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func unhexDigit(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}
