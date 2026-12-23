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
}

// MinServerTimeout is the smallest value accepted for server.read_timeout,
// server.write_timeout and server.idle_timeout. Validate rejects any value
// below it, including zero and negative values, rather than clamping: clamping
// would run the server with a configuration different from the one the operator
// wrote, while rejection fails fast and says exactly what the minimum is.
//
// This is the only bound: there is no maximum and no rule between the fields,
// so a very large value is accepted and in practice means no limit
// (docs/engineering/design/configuration-system.md §2.4 and §9, decision 7).
// server.New copies the values into both listeners once, so a config reload
// cannot change them.
const MinServerTimeout = 1 * time.Second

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
	Strategy string `yaml:"strategy"`
	// Repo is the content repository. Only encrypted transports are accepted
	// by default: https://, ssh:// and the scheme-less scp-style user@host:path.
	// Plaintext (http://, git://) and local sources (file://, filesystem paths)
	// require AllowInsecureRepo. Plaintext is refused even then when the URL has
	// a username or password, or a git token is configured.
	//
	// All of that is enforced by Validate before anything is fetched, and again
	// for --content-repo in cmd/blogflow. The fetch path does not re-refuse this
	// value: it checks the URL the checkout was cloned from instead.
	Repo         string   `yaml:"repo"`
	Branch       string   `yaml:"branch"`
	CloneDepth   int      `yaml:"clone_depth"`   // git clone/pull depth; default 1, recommended 10
	PollInterval string   `yaml:"poll_interval"` // Go duration (e.g. "5m"); empty = disabled
	SparseDirs   []string `yaml:"sparse_dirs"`   // limit checkout to these dirs; empty = full checkout
	// AllowInsecureRepo, when true, permits plaintext (http://, git://) and
	// local (file://, bare path) repo sources for development. It does NOT
	// permit sending credentials over a plaintext transport.
	// Env: BLOGFLOW_SYNC_ALLOW_INSECURE_REPO. Default false.
	AllowInsecureRepo bool          `yaml:"allow_insecure_repo"`
	Webhook           WebhookConfig `yaml:"webhook"`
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

// LogValue implements slog.LogValuer, redacting sensitive fields. The repository
// URL is redacted whenever it is set: an accepted value may carry a username and
// password (https://user:token@host/...), so logging the config must not be a way
// to print one. An empty value stays empty, because "no content repository" is
// worth seeing in a log line.
func (c Config) LogValue() slog.Value {
	type noMethods Config // break recursion
	r := noMethods(c)
	if r.Sync.Webhook.Secret != "" {
		r.Sync.Webhook.Secret = "[REDACTED]"
	}
	if r.Sync.Repo != "" {
		r.Sync.Repo = "[REDACTED]"
	}
	return slog.AnyValue(r)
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
