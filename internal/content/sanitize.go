package content

import (
	"html"
	"net/url"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// allowedSchemes are the only URL schemes permitted in rendered links and images.
var allowedSchemes = map[string]bool{
	"http":   true,
	"https":  true,
	"mailto": true,
}

// maxURLDecodePasses bounds how many times the scheme check re-decodes a
// destination. One pass covers a plain entity or percent-encoded payload; the
// extra passes cover double/triple encoding (%253A, &#38;#58;). The bound keeps
// a pathological destination from costing more than a constant amount of work.
const maxURLDecodePasses = 3

// linkSanitizer is a goldmark AST transformer that removes dangerous URL schemes.
type linkSanitizer struct{}

func (ls *linkSanitizer) Transform(node *ast.Document, reader text.Reader, pc parser.Context) {
	_ = ast.Walk(node, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Link:
			if !isSafeURL(v.Destination) {
				v.Destination = []byte("#blocked")
			}
		case *ast.Image:
			if !isSafeURL(v.Destination) {
				v.Destination = []byte("#blocked")
			}
		case *ast.AutoLink:
			if !isSafeURL(v.URL(reader.Source())) {
				replacement := ast.NewString(v.Label(reader.Source()))
				parent := n.Parent()
				parent.ReplaceChild(parent, n, replacement)
			}
		}
		return ast.WalkContinue, nil
	})
}

// isSafeURL checks if a URL uses an allowed scheme.
// Relative URLs (no scheme), fragment-only (#), and root-relative (/) are allowed.
//
// The destination is inspected *after* entity and percent decoding, because it
// arrives here exactly as the author typed it: the AST destination of
// `[x](javascript&#58;alert(1))` contains no literal ':' and would otherwise
// look like a harmless relative URL. goldmark's own dangerous-URL filter masks
// that today in safe mode, but the sanitizer must not depend on it — with raw
// HTML enabled the same destination renders as href="javascript:alert(1)".
func isSafeURL(dest []byte) bool {
	s := normalizeURLForSchemeCheck(string(dest))
	if s == "" || s[0] == '#' {
		return true // relative or fragment
	}
	if s[0] == '/' {
		return !strings.HasPrefix(s, "//") // root-relative only, not protocol-relative
	}
	// A scheme can only appear before the first '/', '?' or '#'. Anything
	// earlier means the destination is a relative reference, not a scheme.
	schemeEnd := strings.IndexAny(s, ":/?#")
	if schemeEnd < 0 || s[schemeEnd] != ':' {
		return true // no scheme = relative URL
	}
	scheme := strings.ToLower(s[:schemeEnd])
	return allowedSchemes[scheme]
}

// normalizeURLForSchemeCheck turns a link destination into the string a browser
// would effectively navigate to before its scheme is inspected: HTML character
// references and percent escapes are resolved, the ASCII control characters
// browsers strip from URLs (tab, CR, LF) are removed, surrounding whitespace is
// trimmed, and backslashes become slashes the way WHATWG URL parsing does for
// special schemes (so "\\\\host" cannot smuggle a protocol-relative URL past
// the leading-slash check).
//
// Decoding stops as soon as the value stops changing or maxURLDecodePasses is
// reached, so nested encodings cannot hide a scheme.
func normalizeURLForSchemeCheck(dest string) string {
	s := normalizeURLSeparators(stripURLControlChars(dest))
	for i := 0; i < maxURLDecodePasses; i++ {
		decoded := normalizeURLSeparators(stripURLControlChars(decodeURLOnce(s)))
		if decoded == s {
			break
		}
		s = decoded
	}
	return s
}

// decodeURLOnce resolves one layer of HTML character references (numeric and
// named) followed by one layer of percent escapes.
//
// Entity decoding uses html.UnescapeString rather than goldmark's
// util.ResolveNumericReferences because the goldmark helper parses numeric
// references with base 0, so an over-long leading-zero reference such as
// "&#0058;" (decimal 58, ':') fails to parse and is dropped instead of decoded.
// html.UnescapeString follows the HTML5/CommonMark rule: decimal, leading zeros
// ignored.
func decodeURLOnce(s string) string {
	s = html.UnescapeString(s)
	if unescaped, err := url.PathUnescape(s); err == nil {
		return unescaped
	}
	// Malformed percent escape: keep the raw value rather than dropping the
	// destination entirely, since a browser will not decode it either.
	return s
}

// normalizeURLSeparators rewrites backslashes to forward slashes.
func normalizeURLSeparators(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	return strings.ReplaceAll(s, "\\", "/")
}

// stripURLControlChars removes the characters a browser drops while parsing a
// URL (tab, CR, LF anywhere) and trims leading/trailing C0 controls and spaces.
func stripURLControlChars(s string) string {
	if strings.ContainsAny(s, "\t\n\r") {
		s = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(s)
	}
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}
