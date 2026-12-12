// Package csp builds the Content-Security-Policy header value BlogFlow sends.
//
// The policy is composed in one place so every response variant — themed
// pages, pages that render Mermaid client-side, and the operator-authored
// static homepage — is assembled from the same directives and the same
// operator-configurable source lists (server.csp.*).
//
// The default theme ships all of its CSS in /static/css/main.css, so themed
// pages do not need style-src 'unsafe-inline'. The exception is a page that
// renders a Mermaid diagram: mermaid.js creates a <style> element inside the
// SVG it builds at runtime, and a CSP cannot whitelist a stylesheet that does
// not exist until the browser has already parsed it. Those pages — and only
// those pages — get Variant InlineStyles, which adds 'unsafe-inline' to
// style-src.
package csp

import (
	"strings"

	"github.com/khaines/blogflow/internal/config"
)

// Variant selects which of BlogFlow's policy shapes to build.
type Variant int

const (
	// Strict is the policy for theme-rendered pages. style-src comes from
	// server.csp.style_src (default 'self') with no inline styles.
	Strict Variant = iota

	// InlineStyles is Strict plus 'unsafe-inline' in style-src. It is used for
	// responses that run Mermaid, which injects a <style> element into its SVG
	// at runtime. Every other directive is unchanged.
	InlineStyles

	// StaticPage is the relaxed policy for an operator-authored static
	// homepage (site.homepage: "static:<path>"). Such a page is not wrapped by
	// a theme and manages its own markup, so inline scripts and styles stay
	// allowed, but object/plugin embedding, <base> rewriting, cross-origin
	// framing and form submission targets remain locked down.
	StaticPage
)

// Default source lists used when the corresponding config list is empty. They
// match the historical (pre-configuration) policy so existing blogs keep
// rendering third-party images and fonts until an operator opts into a
// tighter list.
var (
	defaultImgSrc   = []string{"'self'", "https:", "data:"}
	defaultFontSrc  = []string{"'self'", "https:"}
	defaultStyleSrc = []string{"'self'"}
)

// Policy returns the Content-Security-Policy header value for cfg.
func Policy(cfg *config.Config, v Variant) string {
	if cfg == nil {
		cfg = config.Default()
	}

	scriptSrc := []string{"'self'"}
	connectSrc := []string{"'none'"}
	styleSrc := nonEmpty(cfg.Server.CSP.StyleSrc, defaultStyleSrc)

	switch v {
	case Strict:
		// Defaults above.
	case InlineStyles:
		styleSrc = addMissing(styleSrc, "'unsafe-inline'")
	case StaticPage:
		scriptSrc = append(scriptSrc, "'unsafe-inline'")
		connectSrc = []string{"'self'", "https:"}
		styleSrc = addMissing(styleSrc, "'unsafe-inline'", "https:")
	}

	directives := []string{
		"default-src 'none'",
		"script-src " + strings.Join(scriptSrc, " "),
		"style-src " + strings.Join(styleSrc, " "),
		"img-src " + strings.Join(nonEmpty(cfg.Server.CSP.ImgSrc, defaultImgSrc), " "),
		"font-src " + strings.Join(nonEmpty(cfg.Server.CSP.FontSrc, defaultFontSrc), " "),
		"connect-src " + strings.Join(connectSrc, " "),
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self'",
		"frame-ancestors 'self'",
	}
	if upgradeInsecureRequests(cfg) {
		directives = append(directives, "upgrade-insecure-requests")
	}
	return strings.Join(directives, "; ")
}

// upgradeInsecureRequests reports whether the site is served over TLS, in which
// case every http:// subresource is upgraded before it is fetched. The
// directive is omitted for plain-HTTP deployments: browsers would rewrite
// same-origin http:// asset URLs to https:// and every stylesheet, script and
// image would fail to load. This matches how HSTS is gated.
func upgradeInsecureRequests(cfg *config.Config) bool {
	if cfg.Server.TLSTerminated {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.Site.BaseURL)), "https://")
}

// nonEmpty filters values down to the entries that are safe to place in the
// header, falling back to fallback when nothing survives. The config loader
// already rejects unsafe entries, but a Config can be built by other callers
// (CLI overrides, tests, future embedders); dropping a token here means a
// malformed source can never inject a directive into the header.
func nonEmpty(values, fallback []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if config.ValidCSPSource(v) {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}

// addMissing appends each entry of extra that is not already present.
func addMissing(values []string, extra ...string) []string {
	out := make([]string, len(values), len(values)+len(extra))
	copy(out, values)
	for _, e := range extra {
		found := false
		for _, v := range out {
			if v == e {
				found = true
				break
			}
		}
		if !found {
			out = append(out, e)
		}
	}
	return out
}
