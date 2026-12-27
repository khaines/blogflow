// Package csp builds the Content-Security-Policy header value BlogFlow sends.
//
// The policy is composed in one place so every response variant — pages a theme
// renders, pages that show a Mermaid diagram from a post or page, and the
// operator-authored static homepage — is assembled from the same directives and
// the same operator-configurable source lists (server.csp.*).
//
// The default theme ships all of its CSS in /static/css/main.css and the
// Markdown renderer marks aligned table cells with a class, so a themed page
// needs no style-src 'unsafe-inline'. Two shapes are different.
//
// A page that shows a Mermaid diagram from a post or page gets Variant
// InlineStyles: mermaid.js writes the diagram's CSS into a <style> element while
// it draws, in the browser, so the rule text does not exist when the header is
// sent and its hash cannot be known in advance. BlogFlow also sends no
// per-response nonce, which a nonce would have to match.
//
// A static: homepage gets Variant StaticPage. It is not wrapped by a theme and
// manages its own markup, so it may run its own scripts, load its own files and
// pull anything from https:, data: and blob: addresses.
package csp

import (
	"slices"
	"strings"

	"github.com/khaines/blogflow/internal/config"
)

// Variant selects which of BlogFlow's policy shapes to build.
type Variant int

const (
	// Strict is the policy for theme-rendered pages, feeds, sitemaps, search,
	// error pages and public assets. style-src comes from server.csp.style_src
	// (default 'self') with no inline styles unless that list allows them.
	Strict Variant = iota

	// InlineStyles is Strict with 'unsafe-inline' in style-src and without its
	// hashes. It is used for responses that show a Mermaid diagram from a post or
	// page, because Mermaid injects a <style> element into its SVG at runtime.
	// Every other directive is unchanged.
	InlineStyles

	// StaticPage is the relaxed policy for an operator-authored static homepage
	// (site.homepage: "static:<path>"). Such a page is not wrapped by a theme and
	// manages its own markup, so its own scripts and styles, its own files, and
	// anything from an https:, data: or blob: address stay allowed, while
	// plugins/objects, <base> rewriting and anything loaded from an http://
	// address on another site remain blocked. form-action allows 'self', https:
	// and mailto:, so a form may post to another site over https or open a mail
	// client; only an http:// target elsewhere is blocked.
	//
	// Like InlineStyles, it leaves out the hashes of style_src.
	//
	// The directive set is fixed rather than derived from the other variants:
	// this page has no theme to fall back on, and default-src carries the
	// https:, data: and blob: allowance that frame-src, media-src, manifest-src
	// and worker-src would otherwise need to repeat.
	StaticPage
)

// Policy returns the Content-Security-Policy header value for cfg.
//
// Every source list is resolved through config.EffectiveCSPSources, which is the
// same rule the loader applies at startup: an absent list means the documented
// default, and a list that breaks any rule means 'self'. A Config built without
// Load therefore cannot widen the policy by accident.
func Policy(cfg *config.Config, v Variant) string {
	if cfg == nil {
		cfg = config.Default()
	}

	defaultSrc := []string{"'none'"}
	scriptSrc := []string{"'self'"}
	connectSrc := []string{"'none'"}
	styleSrc := config.EffectiveCSPSources(config.CSPStyleSrc, cfg.Server.CSP.StyleSrc)
	var formAction []string

	switch v {
	case Strict:
		// Defaults above.
	case InlineStyles:
		styleSrc = addMissing(withoutHashes(styleSrc), "'unsafe-inline'")
	case StaticPage:
		defaultSrc = []string{"'self'", "https:", "data:", "blob:"}
		scriptSrc = []string{"'self'", "'unsafe-inline'", "'wasm-unsafe-eval'", "https:", "data:", "blob:"}
		styleSrc = addMissing(withoutHashes(styleSrc), "'unsafe-inline'", "https:", "data:", "blob:")
		connectSrc = []string{"'self'", "https:", "wss:", "data:", "blob:"}
		formAction = []string{"'self'", "https:", "mailto:"}
	}

	if formAction == nil {
		formAction = []string{"'self'"}
	}

	directives := []string{
		"default-src " + strings.Join(defaultSrc, " "),
		"script-src " + strings.Join(scriptSrc, " "),
		"style-src " + strings.Join(styleSrc, " "),
		"img-src " + strings.Join(config.EffectiveCSPSources(config.CSPImgSrc, cfg.Server.CSP.ImgSrc), " "),
		"font-src " + strings.Join(config.EffectiveCSPSources(config.CSPFontSrc, cfg.Server.CSP.FontSrc), " "),
		"connect-src " + strings.Join(connectSrc, " "),
		"object-src 'none'",
		"base-uri 'self'",
		"form-action " + strings.Join(formAction, " "),
		"frame-ancestors 'self'",
	}
	if upgradeInsecureRequests(cfg) {
		directives = append(directives, "upgrade-insecure-requests")
	}
	return strings.Join(directives, "; ")
}

// Sources returns the space-joined list a directive will carry, for the startup
// log line. It is the effective list, not the configured one, so the line cannot
// disagree with what the browser is told.
func Sources(cfg *config.Config, list config.CSPList) string {
	if cfg == nil {
		cfg = config.Default()
	}
	var values []string
	switch list {
	case config.CSPImgSrc:
		values = cfg.Server.CSP.ImgSrc
	case config.CSPFontSrc:
		values = cfg.Server.CSP.FontSrc
	default:
		values = cfg.Server.CSP.StyleSrc
	}
	return strings.Join(config.EffectiveCSPSources(list, values), " ")
}

// WidestHostAllowed reports whether the effective image or font list lets any
// host load, which is the state the startup hint warns about.
func WidestHostAllowed(cfg *config.Config) bool {
	if cfg == nil {
		cfg = config.Default()
	}
	return config.AllowsAnyHost(cfg.Server.CSP)
}

// UpgradeInsecureRequests reports whether the policy carries
// upgrade-insecure-requests. The startup line reads it, so the line and the
// header cannot disagree about the gate.
func UpgradeInsecureRequests(cfg *config.Config) bool {
	if cfg == nil {
		cfg = config.Default()
	}
	return upgradeInsecureRequests(cfg)
}

// upgradeInsecureRequests reports whether the site is served over TLS, in which
// case every http:// subresource is upgraded before it is fetched.
//
// The directive is omitted for plain-HTTP deployments: browsers would rewrite
// same-origin http:// asset URLs to https:// and every stylesheet, script and
// image would fail to load. The signal is a superset of the one HSTS uses — HSTS
// is gated on server.tls_terminated alone (internal/server), while this also
// accepts an https:// site.base_url, because a proxy that terminates TLS usually
// does not set tls_terminated and the directive is then the only protection.
func upgradeInsecureRequests(cfg *config.Config) bool {
	if cfg.Server.TLSTerminated {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.Site.BaseURL)), "https://")
}

// withoutHashes returns the list without its hashes: browsers ignore
// 'unsafe-inline' next to one, and the relaxed variants need 'unsafe-inline'
// for styles that scripts write.
func withoutHashes(values []string) []string {
	return slices.DeleteFunc(slices.Clone(values), config.IsCSPHash)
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
