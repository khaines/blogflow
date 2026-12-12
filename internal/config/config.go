// Package config provides BlogFlow's configuration loading, validation,
// and access. It reads YAML files through a 2-layer overlay (config + defaults),
// applies environment variable overrides, and exposes an immutable Config struct.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"
)

// Config is the top-level BlogFlow configuration.
// Returned by Loader.Get() — treat as immutable after load.
type Config struct {
	Site    SiteConfig    `yaml:"site"`
	Content ContentConfig `yaml:"content"`
	Theme   ThemeConfig   `yaml:"theme"`
	Server  ServerConfig  `yaml:"server"`
	Cache   CacheConfig   `yaml:"cache"`
	Sync    SyncConfig    `yaml:"sync"`
	Feed    FeedConfig    `yaml:"feed"`
	Search  SearchConfig  `yaml:"search"`
}

// SiteConfig holds site identity settings.
type SiteConfig struct {
	Title       string       `yaml:"title"`
	Description string       `yaml:"description"`
	BaseURL     string       `yaml:"base_url"`
	Language    string       `yaml:"language"`
	Author      AuthorConfig `yaml:"author"`
	Homepage    string       `yaml:"homepage"` // "post_list" (default), "page:<slug>", or "static:<path>"
	Social      SocialConfig `yaml:"social"`
}

// SocialConfig holds social media account identifiers.
type SocialConfig struct {
	Twitter string `yaml:"twitter"` // Twitter/X username (without @)
}

// AuthorConfig holds the site author details.
type AuthorConfig struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email"`
}

// ContentConfig holds content directory and display settings.
type ContentConfig struct {
	PostsDir      string `yaml:"posts_dir"`
	PagesDir      string `yaml:"pages_dir"`
	MediaDir      string `yaml:"media_dir"`
	PostsPerPage  int    `yaml:"posts_per_page"`
	DateFormat    string `yaml:"date_format"`
	SummaryLength int    `yaml:"summary_length"`
}

// ThemeConfig holds theme selection settings.
type ThemeConfig struct {
	Name string `yaml:"name"`
	Path string `yaml:"path"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Port int `yaml:"port"`
	// OpsPort is the internal ops/observability listener. When > 0 it serves
	// /metrics, /healthz, /readyz and /readyz/content on a dedicated port,
	// separate from the public content port. Env: BLOGFLOW_SERVER_OPS_PORT.
	OpsPort int `yaml:"ops_port"`
	// MetricsPort is the deprecated alias for OpsPort, retained for backward
	// compatibility. Prefer OpsPort/ops_port. When OpsPort is unset and
	// MetricsPort is set, MetricsPort is used and a deprecation warning is
	// logged at load time. Scheduled for removal in v1.0.0.
	// Env: BLOGFLOW_SERVER_METRICS_PORT (deprecated).
	MetricsPort int `yaml:"metrics_port"`
	// PrivateHealth, when true, removes the /healthz, /readyz and
	// /readyz/content endpoints from the public listener and serves them only
	// on the internal ops-port listener. Requires the ops port (OpsPort, or the
	// deprecated MetricsPort alias) to be set. Use this so orchestrator probes
	// (which reach the container port directly) keep working while the public
	// internet cannot reach or flood these endpoints.
	PrivateHealth     bool          `yaml:"private_health"`
	ReadTimeout       time.Duration `yaml:"read_timeout"`
	WriteTimeout      time.Duration `yaml:"write_timeout"`
	IdleTimeout       time.Duration `yaml:"idle_timeout"`
	TLSTerminated     bool          `yaml:"tls_terminated"`
	HSTSMaxAge        int           `yaml:"hsts_max_age"`
	TrustedProxyCIDRs []string      `yaml:"trusted_proxy_cidrs"`
	// CSP holds the Content-Security-Policy source lists. Env overrides:
	// BLOGFLOW_SERVER_CSP_IMG_SRC, BLOGFLOW_SERVER_CSP_FONT_SRC and
	// BLOGFLOW_SERVER_CSP_STYLE_SRC (comma-separated).
	CSP CSPConfig `yaml:"csp"`
}

// CSPConfig holds the Content-Security-Policy source lists BlogFlow sends in
// the CSP response header. Each entry is one CSP source expression, for
// example "'self'", "https:", "data:" or "https://images.example.com".
//
// The defaults are permissive enough to keep existing blogs working: images
// may come from any https host (and data: URIs), fonts from any https host,
// and stylesheets from this origin only. Operators who want to stop
// third-party tracking beacons tighten these lists, e.g.
//
//	server:
//	  csp:
//	    img_src: ["'self'", "data:"]
//	    font_src: ["'self'"]
//
// An empty list falls back to the default. style_src exists so themes that ship
// inline <style> blocks can opt back into 'unsafe-inline' (the default theme
// does not need it; pages that render Mermaid diagrams get it automatically).
// The lists are read when the server is constructed — like tls_terminated and
// hsts_max_age — so a change takes effect on restart.
type CSPConfig struct {
	ImgSrc   []string `yaml:"img_src"`
	FontSrc  []string `yaml:"font_src"`
	StyleSrc []string `yaml:"style_src"`
}

// EffectiveOpsPort returns the resolved internal ops/observability port,
// preferring OpsPort and falling back to the deprecated MetricsPort alias.
// A return value of 0 means no dedicated ops port is configured (ops
// endpoints are served on the main port).
func (s ServerConfig) EffectiveOpsPort() int {
	if s.OpsPort != 0 {
		return s.OpsPort
	}
	return s.MetricsPort
}

// CacheConfig holds rendered content cache settings.
type CacheConfig struct {
	Enabled    bool          `yaml:"enabled"`
	TTL        time.Duration `yaml:"ttl"`
	MaxEntries int           `yaml:"max_entries"`
}

// SyncConfig holds content sync strategy settings.
type SyncConfig struct {
	Strategy     string        `yaml:"strategy"`
	Repo         string        `yaml:"repo"`
	Branch       string        `yaml:"branch"`
	CloneDepth   int           `yaml:"clone_depth"`   // git clone/pull depth; default 1, recommended 10
	PollInterval string        `yaml:"poll_interval"` // Go duration (e.g. "5m"); empty = disabled
	SparseDirs   []string      `yaml:"sparse_dirs"`   // limit checkout to these dirs; empty = full checkout
	Webhook      WebhookConfig `yaml:"webhook"`
}

// WebhookConfig holds webhook receiver settings.
// IP allowlisting is handled at the application layer via AllowedIPs ([]string); when
// non-empty, only IPs in the list are permitted (others receive HTTP 403). Empty or
// nil means no filtering — this mirrors the old note about infrastructure-layer allowlists
// still being recommended for defense-in-depth (reverse proxy, K8s NetworkPolicy).
type WebhookConfig struct {
	Path          string   `yaml:"path"`
	Secret        string   `yaml:"-"` // never from YAML — env var only
	AllowedEvents []string `yaml:"allowed_events"`
	AllowedIPs    []string `yaml:"allowed_ips"`
	BranchFilter  string   `yaml:"branch_filter"`
	RateLimit     int      `yaml:"rate_limit"`
	MaxBodySize   int64    `yaml:"max_body_size"` // max POST body in bytes; 0 = default (1 MB)
}

// LogValue implements log/slog.LogValuer to mask the Secret field when a
// WebhookConfig is logged directly (e.g. as an slog field). This prevents
// raw secret values from appearing in structured logs.
func (w WebhookConfig) LogValue() slog.Value {
	type noMethods WebhookConfig // break slog.LogValuer recursion
	r := noMethods(w)
	if r.Secret != "" {
		r.Secret = "[REDACTED]"
	}
	return slog.AnyValue(r)
}

// FeedConfig holds RSS/Atom feed settings.
type FeedConfig struct {
	Enabled bool   `yaml:"enabled"`
	Type    string `yaml:"type"`
	Items   int    `yaml:"items"`
}

// SearchConfig holds full-text search settings.
//
// Enabled is evaluated when the HTTP router is built (startup/restart). A
// runtime config reload that flips Enabled logs a warning and does not
// register or unregister the /search route until the process restarts. The
// remaining tunables reload together with content in a single snapshot
// generation. All rune-length limits are counted after Unicode NFC
// normalization and lower-casing.
type SearchConfig struct {
	Enabled        bool  `yaml:"enabled"`          // opt-in; startup/router-build only. Default false.
	MaxResults     int   `yaml:"max_results"`      // per-page result window. Default 20.
	MaxQueryLength int   `yaml:"max_query_length"` // max normalized query runes. Default 128.
	MinQueryLength int   `yaml:"min_query_length"` // min normalized query runes. Default 2.
	MaxQueryTerms  int   `yaml:"max_query_terms"`  // max unique normalized query terms. Default 32.
	ExcerptLength  int   `yaml:"excerpt_length"`   // excerpt display runes. Default 200.
	MaxDocs        int   `yaml:"max_docs"`         // max indexed posts. Default 10000.
	MaxTokens      int   `yaml:"max_tokens"`       // max posting occurrences. Default 2000000.
	MaxIndexBytes  int64 `yaml:"max_index_bytes"`  // logical index byte budget. Default 67108864 (64 MiB).
}

// Default returns a Config with sensible defaults.
// This is what the binary uses when no external config is provided.
func Default() *Config {
	return &Config{
		Site: SiteConfig{
			Title:       "My Blog",
			Description: "A blog powered by BlogFlow",
			BaseURL:     "http://localhost:8080",
			Language:    "en",
			Author:      AuthorConfig{}, // intentionally empty per design
			Homepage:    "post_list",
		},
		Content: ContentConfig{
			PostsDir:      "posts",
			PagesDir:      "pages",
			MediaDir:      "media",
			PostsPerPage:  10,
			DateFormat:    "January 2, 2006",
			SummaryLength: 200,
		},
		Theme: ThemeConfig{
			Name: "default",
		},
		Server: ServerConfig{
			Port:          8080,
			ReadTimeout:   5 * time.Second,
			WriteTimeout:  10 * time.Second,
			IdleTimeout:   120 * time.Second,
			TLSTerminated: false,
			HSTSMaxAge:    63072000, // 2 years
			CSP: CSPConfig{
				ImgSrc:   []string{"'self'", "https:", "data:"},
				FontSrc:  []string{"'self'", "https:"},
				StyleSrc: []string{"'self'"},
			},
		},
		Cache: CacheConfig{
			Enabled:    true,
			TTL:        1 * time.Hour,
			MaxEntries: 1000,
		},
		Sync: SyncConfig{
			Strategy:   "watch",
			Branch:     "main",
			CloneDepth: 1,
			Webhook: WebhookConfig{
				Path:          "/api/webhook",
				AllowedEvents: []string{"push"},
				BranchFilter:  "main",
				RateLimit:     10,
			},
		},
		Feed: FeedConfig{
			Enabled: true,
			Type:    "atom",
			Items:   20,
		},
		Search: SearchConfig{
			Enabled:        false,
			MaxResults:     20,
			MaxQueryLength: 128,
			MinQueryLength: 2,
			MaxQueryTerms:  32,
			ExcerptLength:  200,
			MaxDocs:        10000,
			MaxTokens:      2000000,
			MaxIndexBytes:  67108864, // 64 MiB
		},
	}
}

// LogValue implements slog.LogValuer, redacting sensitive fields.
func (c Config) LogValue() slog.Value {
	type noMethods Config // break recursion
	r := noMethods(c)
	if r.Sync.Webhook.Secret != "" {
		r.Sync.Webhook.Secret = "[REDACTED]"
	}
	return slog.AnyValue(r)
}

const (
	maxCSPSources     = 32
	maxCSPSourceBytes = 256
)

// validateCSPSources validates the operator-configurable CSP source lists.
// Each entry must be a single, syntactically safe source expression: the values
// are concatenated into a response header, so an entry containing whitespace,
// ';' or ',' could smuggle in an extra directive.
func validateCSPSources(c CSPConfig) []FieldError {
	var errs []FieldError
	for _, list := range []struct {
		field  string
		values []string
	}{
		{"server.csp.img_src", c.ImgSrc},
		{"server.csp.font_src", c.FontSrc},
		{"server.csp.style_src", c.StyleSrc},
	} {
		if len(list.values) == 0 {
			errs = append(errs, FieldError{
				Field:   list.field,
				Value:   list.values,
				Message: "must not be empty — omit the key to use the default, or list sources such as 'self'",
			})
			continue
		}
		if len(list.values) > maxCSPSources {
			errs = append(errs, FieldError{
				Field:   list.field,
				Value:   len(list.values),
				Message: fmt.Sprintf("must contain at most %d sources", maxCSPSources),
			})
		}
		for _, v := range list.values {
			if !ValidCSPSource(v) {
				errs = append(errs, FieldError{
					Field:   list.field,
					Value:   v,
					Message: "must be one CSP source expression (e.g. 'self', https:, data:, https://images.example.com) with no whitespace, \";\" or \",\"",
				})
			}
		}
	}
	return errs
}

// ValidCSPSource reports whether s is a single CSP source expression that is
// safe to concatenate into the Content-Security-Policy header value. It rejects
// anything that could terminate a directive (whitespace, ';') or split the
// header (','), so the policy builder can also use it as a last line of defence.
func ValidCSPSource(s string) bool {
	if s == "" || len(s) > maxCSPSourceBytes {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune(":/.-_*'%@~+", r):
		default:
			return false
		}
	}
	return true
}

// validateCIDROrIP checks that s is a valid IPv4 address, IPv6 address, or CIDR.
func validateCIDROrIP(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		return &FieldError{
			Field:   "value",
			Value:   s,
			Message: "must not be empty",
		}
	}
	if _, _, err := net.ParseCIDR(s); err == nil {
		return nil
	}
	if net.ParseIP(s) != nil {
		return nil
	}
	return &FieldError{
		Field:   "<internal>",
		Value:   s,
		Message: fmt.Sprintf("invalid IP or CIDR: %q", s),
	}
}
