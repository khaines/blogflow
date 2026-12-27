package csp_test

import (
	"strings"
	"testing"

	"github.com/khaines/blogflow/internal/config"
	"github.com/khaines/blogflow/internal/csp"
)

func httpConfig() *config.Config {
	cfg := config.Default()
	cfg.Site.BaseURL = "http://localhost:8080"
	return cfg
}

// The three policy shapes are a public contract: an operator reads them in the
// deployment guide and a theme developer writes CSS against them. Pin each one by
// its exact string, so a stray directive or a changed order shows up here and not
// in a browser console.
func TestPolicyPinsEveryVariant(t *testing.T) {
	t.Parallel()

	if got, want := csp.Policy(httpConfig(), csp.Strict),
		"default-src 'none'; script-src 'self'; style-src 'self'; "+
			"img-src 'self' https: data:; font-src 'self' https:; connect-src 'none'; "+
			"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'self'"; got != want {
		t.Errorf("Policy(Strict) =\n  %s\nwant\n  %s", got, want)
	}

	if got, want := csp.Policy(httpConfig(), csp.InlineStyles),
		"default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; "+
			"img-src 'self' https: data:; font-src 'self' https:; connect-src 'none'; "+
			"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'self'"; got != want {
		t.Errorf("Policy(InlineStyles) =\n  %s\nwant\n  %s", got, want)
	}

	if got, want := csp.Policy(httpConfig(), csp.StaticPage), staticPageDefault; got != want {
		t.Errorf("Policy(StaticPage) =\n  %s\nwant\n  %s", got, want)
	}

	// The same shape with an operator style_src that holds an http:// host: the
	// operator's list comes first, then the three the page always needs, with no
	// duplicate.
	cfg := httpConfig()
	cfg.Server.CSP.StyleSrc = []string{"'self'", "https://cdn.example.com", "http://fonts.example.com"}
	if got, want := csp.Policy(cfg, csp.StaticPage),
		"default-src 'self' https: data: blob:; "+
			"script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' https: data: blob:; "+
			"style-src 'self' https://cdn.example.com http://fonts.example.com 'unsafe-inline' https: data: blob:; "+
			"img-src 'self' https: data:; font-src 'self' https:; "+
			"connect-src 'self' https: wss: data: blob:; object-src 'none'; base-uri 'self'; "+
			"form-action 'self' https: mailto:; frame-ancestors 'self'"; got != want {
		t.Errorf("Policy(StaticPage) with an operator style_src =\n  %s\nwant\n  %s", got, want)
	}

	// A list that already holds every entry the page adds must not repeat one.
	cfg = httpConfig()
	cfg.Server.CSP.StyleSrc = []string{"'self'", "'unsafe-inline'", "https:", "data:", "blob:"}
	if got := csp.Policy(cfg, csp.StaticPage); strings.Contains(got, "'unsafe-inline' 'unsafe-inline'") ||
		strings.Contains(got, "https: https:") {
		t.Errorf("the static page policy duplicated an entry: %s", got)
	}
}

// staticPageDefault is the static homepage policy with the default lists.
const staticPageDefault = "default-src 'self' https: data: blob:; " +
	"script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval' https: data: blob:; " +
	"style-src 'self' 'unsafe-inline' https: data: blob:; " +
	"img-src 'self' https: data:; font-src 'self' https:; " +
	"connect-src 'self' https: wss: data: blob:; " +
	"object-src 'none'; base-uri 'self'; form-action 'self' https: mailto:; frame-ancestors 'self'"

func TestPolicyStrictDefaultNoInlineNoUpgrade(t *testing.T) {
	t.Parallel()
	got := csp.Policy(httpConfig(), csp.Strict)
	if strings.Contains(got, "'unsafe-inline'") {
		t.Errorf("strict policy must not allow inline styles or scripts: %s", got)
	}
	if strings.Contains(got, "upgrade-insecure-requests") {
		t.Errorf("plain-HTTP site must not upgrade insecure requests: %s", got)
	}
}

func TestPolicyInlineStylesDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	cfg := httpConfig()
	cfg.Server.CSP.StyleSrc = []string{"'self'", "'unsafe-inline'"}

	got := csp.Policy(cfg, csp.InlineStyles)
	if strings.Contains(got, "'unsafe-inline' 'unsafe-inline'") {
		t.Errorf("InlineStyles policy duplicated 'unsafe-inline': %s", got)
	}
	if strings.Count(got, "'unsafe-inline'") != 1 {
		t.Errorf("expected exactly one 'unsafe-inline' token: %s", got)
	}
}

// A style list of 'none' is refused for style_src, so EffectiveCSPSources
// replaces it with 'self' before any variant sees it. Nothing has to strip
// 'none' afterwards, and this test is what fails if someone ever allows 'none'
// in the keyword list: the relaxed variants would then carry it next to
// 'unsafe-inline', where browsers ignore it.
func TestPolicyRelaxedVariantsReplaceNoneWithSelf(t *testing.T) {
	t.Parallel()
	cfg := httpConfig()
	cfg.Server.CSP.StyleSrc = []string{"'none'"} // refused at startup, reachable here

	for _, tc := range []struct {
		name    string
		variant csp.Variant
	}{
		{"inline styles", csp.InlineStyles},
		{"static page", csp.StaticPage},
	} {
		got := csp.Policy(cfg, tc.variant)
		if strings.Contains(got, "style-src 'none'") || strings.Contains(got, "'none' 'unsafe-inline'") {
			t.Errorf("%s: 'none' reached style-src: %s", tc.name, got)
		}
		if !strings.Contains(got, "style-src 'self' 'unsafe-inline'") {
			t.Errorf("%s: 'none' should be replaced by 'self' (the fallback for a refused list): %s", tc.name, got)
		}
	}
}

func TestPolicyConfiguredSources(t *testing.T) {
	t.Parallel()
	cfg := httpConfig()
	cfg.Server.CSP.ImgSrc = []string{"'self'", "data:"}
	cfg.Server.CSP.FontSrc = []string{"'self'", "https://fonts.example.com"}
	cfg.Server.CSP.StyleSrc = []string{"'self'", "https://cdn.example.com"}

	got := csp.Policy(cfg, csp.Strict)
	for _, want := range []string{
		"img-src 'self' data:",
		"font-src 'self' https://fonts.example.com",
		"style-src 'self' https://cdn.example.com",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("policy missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "img-src 'self' data: https:") {
		t.Errorf("configured img-src should replace the default https: entry: %s", got)
	}
}

func TestPolicyEmptySourcesFallBackToDefaults(t *testing.T) {
	t.Parallel()
	cfg := httpConfig()
	cfg.Server.CSP.ImgSrc = nil
	cfg.Server.CSP.FontSrc = nil
	cfg.Server.CSP.StyleSrc = nil

	got := csp.Policy(cfg, csp.Strict)
	for _, want := range []string{
		"style-src 'self'",
		"img-src 'self' https: data:",
		"font-src 'self' https:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("policy missing default %q: %s", want, got)
		}
	}
}

func TestPolicyUpgradeInsecureRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		mutate  func(*config.Config)
		want    bool
		wantWhy string
	}{
		{
			name:    "plain http",
			mutate:  func(c *config.Config) { c.Site.BaseURL = "http://blog.example.com" },
			want:    false,
			wantWhy: "plain-HTTP sites must not rewrite asset URLs to https://",
		},
		{
			name:    "https base url",
			mutate:  func(c *config.Config) { c.Site.BaseURL = "https://blog.example.com" },
			want:    true,
			wantWhy: "an https public URL means the site is served over TLS",
		},
		{
			name: "tls terminated",
			mutate: func(c *config.Config) {
				c.Server.TLSTerminated = true
			},
			want:    true,
			wantWhy: "tls_terminated is the signal HSTS uses",
		},
		{
			name:    "no scheme",
			mutate:  func(c *config.Config) { c.Site.BaseURL = "" },
			want:    false,
			wantWhy: "an unparseable/relative base_url must not enable upgrading",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := httpConfig()
			cfg.Site.BaseURL = "http://localhost:8080"
			tc.mutate(cfg)

			got := strings.Contains(csp.Policy(cfg, csp.Strict), "upgrade-insecure-requests")
			if got != tc.want {
				t.Errorf("upgrade-insecure-requests = %v, want %v (%s)", got, tc.want, tc.wantWhy)
			}
		})
	}
}

// A Config that never went through Load (CLI overrides, an embedder, a test) can
// hold a malformed list. Policy must not carry any of it into the header, and the
// degraded path must be the restrictive one: 'self', not the permissive default.
//
// The old behaviour kept the surviving entries and fell back to 'self' https:
// data:, so a Config with one typo silently allowed every https host (#371 F09).
func TestPolicyRefusedListFallsBackToSelf(t *testing.T) {
	t.Parallel()
	cfg := httpConfig()
	cfg.Server.CSP.ImgSrc = []string{"'self'", "https:; script-src 'unsafe-inline'", "data:,evil"}
	cfg.Server.CSP.FontSrc = []string{"https://x\r\nSet-Cookie: y"}

	got := csp.Policy(cfg, csp.Strict)
	if strings.Contains(got, "script-src 'unsafe-inline'") {
		t.Errorf("malformed img_src entry injected script-src: %s", got)
	}
	if strings.Contains(got, "\r") || strings.Contains(got, "\n") {
		t.Errorf("malformed font_src entry injected a header break: %q", got)
	}
	if !strings.Contains(got, "img-src 'self';") {
		t.Errorf("a refused img_src list must fall back to 'self': %s", got)
	}
	if !strings.Contains(got, "font-src 'self';") {
		t.Errorf("a refused font_src list must fall back to 'self': %s", got)
	}
}

func TestPolicyNilConfigUsesDefaults(t *testing.T) {
	t.Parallel()
	got := csp.Policy(nil, csp.Strict)
	if !strings.Contains(got, "default-src 'none'") || !strings.Contains(got, "img-src 'self' https: data:") {
		t.Errorf("nil config should fall back to defaults, got: %s", got)
	}
}

// Sources and WidestHostAllowed feed the one startup line. They must resolve the
// same way the policy does, or the line would describe a header that is not sent.
func TestSourcesAndWidestHost(t *testing.T) {
	t.Parallel()
	cfg := httpConfig()
	if got, want := csp.Sources(cfg, config.CSPImgSrc), "'self' https: data:"; got != want {
		t.Errorf("Sources(img_src) = %q, want %q", got, want)
	}
	if !csp.WidestHostAllowed(cfg) {
		t.Error("the default img_src allows any https host, so the hint must be on")
	}

	cfg.Server.CSP.ImgSrc = []string{"'self'", "https://images.example.com"}
	cfg.Server.CSP.FontSrc = []string{"'self'", "https://fonts.example.com"}
	if csp.WidestHostAllowed(cfg) {
		t.Error("two named hosts are a restriction, so the hint must be off")
	}

	cfg.Server.CSP.ImgSrc = []string{"'self'", "https://*"}
	if !csp.WidestHostAllowed(cfg) {
		t.Error("a host that is only * allows any host, so the hint must be on")
	}

	cfg.Server.CSP.ImgSrc = []string{"'self'"}
	cfg.Server.CSP.FontSrc = []string{"'self'", "http:"}
	if !csp.WidestHostAllowed(cfg) {
		t.Error("a bare http: scheme allows any host, so the hint must be on")
	}
}

// The three lists are capped at 1536 bytes together, so the largest accepted
// configuration must still produce a header a reverse proxy forwards. nginx's
// proxy_buffer_size defaults to 4k/8k; a header above it is a 502, not a page.
func TestPolicyAtTheLimitStaysBelowProxyBuffers(t *testing.T) {
	t.Parallel()

	// 253-byte entries: six of them plus five joining spaces is 1523 bytes, and
	// the style list adds 6 more, which is as close to the 1536-byte limit as a
	// valid configuration gets without breaking it.
	entry := func(tag string) string {
		pad := 253 - len("https://") - len(tag)
		return "https://" + tag + strings.Repeat("a", pad)
	}
	cfg := httpConfig()
	cfg.Server.CSP.ImgSrc = []string{entry("one"), entry("two"), entry("three")}
	cfg.Server.CSP.FontSrc = []string{entry("four"), entry("five"), entry("six")}
	cfg.Server.CSP.StyleSrc = []string{"'self'"}
	cfg.Site.BaseURL = "https://blog.example.com" // adds upgrade-insecure-requests

	all := append(append([]string{}, cfg.Server.CSP.ImgSrc...), cfg.Server.CSP.FontSrc...)
	all = append(all, cfg.Server.CSP.StyleSrc...)
	for _, v := range all {
		if len(v) > 256 {
			t.Fatalf("fixture entry is %d bytes, want at most 256", len(v))
		}
	}
	if total := config.CSPSerializedBytes(cfg.Server.CSP); total > 1536 {
		t.Fatalf("fixture lists are %d bytes together, want at most the 1536 limit", total)
	}
	if errs := config.ValidateCSPSources(cfg.Server.CSP); len(errs) != 0 {
		t.Fatalf("the fixture must be an accepted configuration, got: %v", errs)
	}

	for _, variant := range []struct {
		name string
		v    csp.Variant
	}{
		{"strict", csp.Strict},
		{"inline styles", csp.InlineStyles},
		{"static page", csp.StaticPage},
	} {
		got := csp.Policy(cfg, variant.v)
		if len(got) > 2048 {
			t.Errorf("%s policy is %d bytes, want at most 2048 (a list at the 1536-byte limit plus the directives)", variant.name, len(got))
		}
		if !strings.Contains(got, "upgrade-insecure-requests") {
			t.Errorf("%s: the fixture sets an https base_url, so the directive must be present: %s", variant.name, got)
		}
	}
}

// The operator's style_src must reach every variant, because a stylesheet that a
// theme allows is a stylesheet the Mermaid page and the static homepage need too.
func TestPolicyOperatorStyleSrcInEveryVariant(t *testing.T) {
	t.Parallel()

	cfg := httpConfig()
	cfg.Server.CSP.StyleSrc = []string{"'self'", "https://cdn.example.com"}

	for _, tc := range []struct {
		name    string
		variant csp.Variant
		want    string
	}{
		{"strict", csp.Strict, "style-src 'self' https://cdn.example.com;"},
		{"inline styles", csp.InlineStyles, "style-src 'self' https://cdn.example.com 'unsafe-inline';"},
		{"static page", csp.StaticPage, "style-src 'self' https://cdn.example.com 'unsafe-inline' https: data: blob:;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := csp.Policy(cfg, tc.variant)
			if !strings.Contains(got, tc.want) {
				t.Errorf("%s: expected %q in\n  %s", tc.name, tc.want, got)
			}
		})
	}
}

// Sources feeds the startup line, so it resolves through the same rule the policy
// does: a broken list reports 'self' and never the raw list.
func TestSourcesResolvesLikeThePolicy(t *testing.T) {
	t.Parallel()

	cfg := httpConfig()
	cfg.Server.CSP.FontSrc = []string{"https://x\r\nSet-Cookie: y"}
	if got := csp.Sources(cfg, config.CSPFontSrc); got != "'self'" {
		t.Errorf("Sources(font_src) for a broken list = %q, want 'self'", got)
	}
	cfg.Server.CSP.ImgSrc = []string{"'self'", "https://images.example.com"}
	if got, want := csp.Sources(cfg, config.CSPImgSrc), "'self' https://images.example.com"; got != want {
		t.Errorf("Sources(img_src) = %q, want %q", got, want)
	}
	if got, want := csp.Sources(nil, config.CSPStyleSrc), "'self'"; got != want {
		t.Errorf("Sources(style_src) for a nil config = %q, want %q", got, want)
	}
}

// The gate is a function so the startup line and the header cannot disagree.
func TestUpgradeInsecureRequestsGate(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		base   string
		tls    bool
		want   bool
		reason string
	}{
		{"plain http", "http://localhost:8080", false, false, "plain-HTTP sites must not rewrite asset URLs"},
		{"https base", "https://blog.example.com", false, true, "an https public URL means TLS"},
		{"uppercase https base", "HTTPS://blog.example.com", false, true, "the scheme is case-insensitive"},
		{"mixed case https base", "Https://blog.example.com", false, true, "the scheme is case-insensitive"},
		{"tls terminated", "http://blog.example.com", true, true, "tls_terminated is the HSTS signal"},
		{"empty base", "", false, false, "an empty base_url must not enable upgrading"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := httpConfig()
			cfg.Site.BaseURL = tc.base
			cfg.Server.TLSTerminated = tc.tls
			if got := csp.UpgradeInsecureRequests(cfg); got != tc.want {
				t.Errorf("UpgradeInsecureRequests() = %v, want %v (%s)", got, tc.want, tc.reason)
			}
			if strings.Contains(csp.Policy(cfg, csp.Strict), "upgrade-insecure-requests") != tc.want {
				t.Errorf("the header and the gate disagree for %s", tc.name)
			}
		})
	}
}

// Strict carries the operator's hashes. The two relaxed variants need
// 'unsafe-inline', which browsers ignore next to a hash, so they leave every
// hash out and keep the other sources. #426
func TestPolicyHashes(t *testing.T) {
	t.Parallel()

	const (
		h256 = "'sha256-K7gNU3sdo+OL0wNhqoVWhr3g6s1xYv72ol/pe4BsQO0='"
		h384 = "'sha384-oqVuAfXRKap7fdgcCY5uykM6+R9GqQ8K/uxy9rx7HNQlGYl1kPzQho1wx4JwY8wC'"
		h512 = "'sha512-z4PhNX7vuL3xVChQ1m2AB9Yg5AULVxXcg/SpIdNs6c5H0NE8XYXysP+DGNKHfuwvY7kxvUdBeoGlODJ6+SfaPg=='"
		host = "https://cdn.example.com"
	)
	themed := func(style string) string {
		return "default-src 'none'; script-src 'self'; style-src " + style + "; " +
			"img-src 'self' https: data:; font-src 'self' https:; connect-src 'none'; " +
			"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'self'"
	}
	static := func(style string) string {
		return strings.Replace(staticPageDefault, "style-src 'self' 'unsafe-inline' https: data: blob:;", "style-src "+style+";", 1)
	}

	for _, tc := range []struct {
		name                         string
		sources                      []string
		strict, inline, staticSource string
	}{
		{
			name:         "hashes before, between and after",
			sources:      []string{h256, "'self'", h384, host, h512},
			strict:       h256 + " 'self' " + h384 + " " + host + " " + h512,
			inline:       "'self' " + host + " 'unsafe-inline'",
			staticSource: "'self' " + host + " 'unsafe-inline' https: data: blob:",
		},
		{
			name:         "only a hash",
			sources:      []string{h256},
			strict:       h256,
			inline:       "'unsafe-inline'",
			staticSource: "'unsafe-inline' https: data: blob:",
		},
		{
			// A Config built without Load: the refused list falls back to 'self'.
			name:         "a hash next to 'unsafe-inline'",
			sources:      []string{h256, "'unsafe-inline'"},
			strict:       "'self'",
			inline:       "'self' 'unsafe-inline'",
			staticSource: "'self' 'unsafe-inline' https: data: blob:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := httpConfig()
			cfg.Server.CSP.StyleSrc = tc.sources

			// Strict comes last: building a relaxed policy must not change the list.
			if got, want := csp.Policy(cfg, csp.InlineStyles), themed(tc.inline); got != want {
				t.Errorf("Policy(InlineStyles) =\n  %s\nwant\n  %s", got, want)
			}
			if got, want := csp.Policy(cfg, csp.StaticPage), static(tc.staticSource); got != want {
				t.Errorf("Policy(StaticPage) =\n  %s\nwant\n  %s", got, want)
			}
			if got, want := csp.Policy(cfg, csp.Strict), themed(tc.strict); got != want {
				t.Errorf("Policy(Strict) =\n  %s\nwant\n  %s", got, want)
			}
		})
	}
}
