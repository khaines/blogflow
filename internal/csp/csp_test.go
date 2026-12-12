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

func TestPolicyStrictDefault(t *testing.T) {
	t.Parallel()
	got := csp.Policy(httpConfig(), csp.Strict)
	want := "default-src 'none'; script-src 'self'; style-src 'self'; " +
		"img-src 'self' https: data:; font-src 'self' https:; connect-src 'none'; " +
		"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'self'"
	if got != want {
		t.Fatalf("Policy(Strict) =\n  %s\nwant\n  %s", got, want)
	}
	if strings.Contains(got, "'unsafe-inline'") {
		t.Errorf("strict policy must not allow inline styles or scripts: %s", got)
	}
	if strings.Contains(got, "upgrade-insecure-requests") {
		t.Errorf("plain-HTTP site must not upgrade insecure requests: %s", got)
	}
}

func TestPolicyInlineStylesAddsUnsafeInline(t *testing.T) {
	t.Parallel()
	got := csp.Policy(httpConfig(), csp.InlineStyles)
	if !strings.Contains(got, "style-src 'self' 'unsafe-inline'") {
		t.Errorf("InlineStyles policy must allow inline styles: %s", got)
	}
	// Only style-src is widened.
	if strings.Contains(got, "script-src 'self' 'unsafe-inline'") {
		t.Errorf("InlineStyles policy must not widen script-src: %s", got)
	}
	if !strings.Contains(got, "connect-src 'none'") {
		t.Errorf("InlineStyles policy must keep connect-src locked down: %s", got)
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

func TestPolicyStaticPageIsRelaxed(t *testing.T) {
	t.Parallel()
	got := csp.Policy(httpConfig(), csp.StaticPage)

	// Still a policy: these stay locked down.
	for _, want := range []string{
		"default-src 'none'",
		"object-src 'none'",
		"base-uri 'self'",
		"form-action 'self'",
		"frame-ancestors 'self'",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("static page policy missing %q: %s", want, got)
		}
	}
	// Relaxed where a hand-written page needs it.
	for _, want := range []string{
		"script-src 'self' 'unsafe-inline'",
		"style-src 'self' 'unsafe-inline' https:",
		"connect-src 'self' https:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("static page policy missing %q: %s", want, got)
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

func TestPolicyDropsUnsafeSources(t *testing.T) {
	t.Parallel()
	// A Config constructed without going through Load() (CLI overrides, tests,
	// future embedders) can still hold a malformed entry. It must never reach
	// the header: no directive injection, no header splitting.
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
	if !strings.Contains(got, "img-src 'self'") {
		t.Errorf("valid img_src entries should survive filtering: %s", got)
	}
	// Every font_src entry was invalid, so the documented default applies.
	if !strings.Contains(got, "font-src 'self' https:") {
		t.Errorf("font-src should fall back to the default when all entries are invalid: %s", got)
	}
}

func TestPolicyNilConfigUsesDefaults(t *testing.T) {
	t.Parallel()
	got := csp.Policy(nil, csp.Strict)
	if !strings.Contains(got, "default-src 'none'") || !strings.Contains(got, "img-src 'self' https: data:") {
		t.Errorf("nil config should fall back to defaults, got: %s", got)
	}
}
