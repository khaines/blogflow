// Package config provides BlogFlow's configuration loading, validation,
// and access. It reads YAML files through a 2-layer overlay (config + defaults),
// applies environment variable overrides, and exposes an immutable Config struct.
package config

import (
	"log/slog"
	"net"
	"net/netip"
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
	Cache   retired       `yaml:"cache"`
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
	PostsDir      string  `yaml:"posts_dir"`
	PagesDir      string  `yaml:"pages_dir"`
	MediaDir      retired `yaml:"media_dir"`
	PostsPerPage  int     `yaml:"posts_per_page"`
	DateFormat    string  `yaml:"date_format"`
	SummaryLength int     `yaml:"summary_length"`
}

// ThemeConfig holds theme selection settings.
type ThemeConfig struct {
	Name retired `yaml:"name"`
	Path retired `yaml:"path"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	Port int `yaml:"port"`
	// OpsPort is the ops/observability listener. When > 0 it serves /metrics,
	// /healthz, /readyz and /readyz/content on a dedicated port, separate from
	// the public content port. It listens on every address unless OpsHost names
	// one, and has no authentication. Env: BLOGFLOW_SERVER_OPS_PORT.
	OpsPort int `yaml:"ops_port"`
	// OpsHost is the address that the ops listener binds; empty means every
	// address. Env: BLOGFLOW_SERVER_OPS_HOST.
	OpsHost string `yaml:"ops_host"`
	// MetricsPort is the deprecated alias for OpsPort, retained for backward
	// compatibility. Prefer OpsPort/ops_port. When OpsPort is unset and
	// MetricsPort is set, MetricsPort is used and a deprecation warning is
	// logged at load time. Scheduled for removal in v1.0.0.
	// Env: BLOGFLOW_SERVER_METRICS_PORT (deprecated).
	MetricsPort int `yaml:"metrics_port"`
	// PrivateHealth, when true, removes the /healthz, /readyz and
	// /readyz/content endpoints from the public listener and serves them only
	// on the ops-port listener. Requires the ops port (OpsPort, or the
	// deprecated MetricsPort alias) to be set. Use this so orchestrator probes
	// (which reach the container port directly) keep working while the public
	// internet cannot reach or flood these endpoints.
	// Restart-scoped: a reload that changes it logs a warning and has no effect
	// until the process restarts.
	PrivateHealth bool `yaml:"private_health"`
	// MetricsPublic, when true, exposes /metrics on the public content port.
	// It defaults to false, so the public content port does not serve metrics
	// unless an operator opts in. This does not protect the ops listener, which
	// has no authentication. With OpsPort set, /metrics is also served on the
	// ops listener; MetricsPublic adds the public listener on top of that. With
	// OpsPort unset and MetricsPublic false, /metrics is not served at all —
	// configure OpsPort (recommended) or opt in here.
	// Read once at startup: a reload that changes it logs a warning and has no
	// effect until the process restarts.
	// Env: BLOGFLOW_SERVER_METRICS_PUBLIC.
	MetricsPublic bool `yaml:"metrics_public"`

	ReadTimeout   time.Duration `yaml:"read_timeout"`
	WriteTimeout  time.Duration `yaml:"write_timeout"`
	IdleTimeout   time.Duration `yaml:"idle_timeout"`
	TLSTerminated bool          `yaml:"tls_terminated"`
	HSTSMaxAge    int           `yaml:"hsts_max_age"`
	// TrustedProxyCIDRs lists the reverse proxies (IP or CIDR, IPv4 or IPv6)
	// whose request headers are believed: the client IP (X-Forwarded-For /
	// X-Real-IP), the request ID (X-Request-Id) and the trace context
	// (traceparent, tracestate, baggage). Every peer in a listed range is
	// believed. 0.0.0.0/0 covers IPv4 peers only and ::/0 covers IPv6 peers
	// only. Read once at startup: a reload that changes it logs a warning and
	// has no effect until the process restarts. Configured in site.yaml only (no
	// environment override).
	TrustedProxyCIDRs []string `yaml:"trusted_proxy_cidrs"`
	// CSP holds the Content-Security-Policy source lists. Env overrides:
	// BLOGFLOW_SERVER_CSP_IMG_SRC, BLOGFLOW_SERVER_CSP_FONT_SRC and
	// BLOGFLOW_SERVER_CSP_STYLE_SRC (comma-separated).
	CSP CSPConfig `yaml:"csp"`
	// CrossOriginResourcePolicy says which pages may load what /static/ serves:
	// "same-origin" (default), "same-site" or "cross-origin". It changes no
	// other response. Read once at startup.
	// Env: BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY.
	CrossOriginResourcePolicy string `yaml:"cross_origin_resource_policy"`
}

// StaticResourcePolicy is the Cross-Origin-Resource-Policy value for /static/.
// Any other text in a Config built without Load means same-origin, because
// browsers ignore a value that they do not know.
func (s ServerConfig) StaticResourcePolicy() string {
	switch s.CrossOriginResourcePolicy {
	case "same-site", "cross-origin":
		return s.CrossOriginResourcePolicy
	}
	return "same-origin"
}

// CSPConfig holds the Content-Security-Policy source lists BlogFlow sends in
// the CSP response header. Each entry is one CSP source expression, for
// example "'self'", "https:", "data:" or "https://images.example.com".
//
// The defaults are permissive enough to keep existing blogs working: images
// may come from any https host (and data: URIs), fonts from any https host,
// and stylesheets from this origin only. Operators who want to limit which
// hosts images and fonts load from tighten these lists, e.g.
//
//	server:
//	  csp:
//	    img_src: ["'self'", "data:"]
//	    font_src: ["'self'"]
//
// An empty list is a validation error: omit the key to use the default, or list
// only 'none' (images and fonts) to allow nothing. style_src exists so a theme
// that ships inline <style> blocks can opt back into 'unsafe-inline' or list the
// hash of a block (the default theme needs neither; pages that show a Mermaid
// diagram from a post or page get 'unsafe-inline'). A list can hold 32 sources of
// up to 256 bytes each, and the three lists together at most 1536 bytes.
//
// The lists are read when the server is constructed — like tls_terminated and
// hsts_max_age — so a change takes effect on restart. A reload that would
// change the policy logs a warning the server cannot act on.
type CSPConfig struct {
	ImgSrc   []string `yaml:"img_src"`
	FontSrc  []string `yaml:"font_src"`
	StyleSrc []string `yaml:"style_src"`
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

// EffectiveOpsPort returns the resolved ops/observability port, preferring
// OpsPort and falling back to the deprecated MetricsPort alias.
// A return value of 0 means no separate ops listener: health and readiness stay
// on the main port, and /metrics is not served unless MetricsPublic is true.
func (s ServerConfig) EffectiveOpsPort() int {
	if s.OpsPort != 0 {
		return s.OpsPort
	}
	return s.MetricsPort
}

// OpsBindHost returns ops_host in the one form that the listener binds, or ""
// for every address. An IPv4-mapped address becomes the IPv4 address. "::"
// becomes "", because Go listens on every address for either. A value that is
// not an IP address is returned unchanged, never as "": Validate refuses it.
func (s ServerConfig) OpsBindHost() string {
	a, err := netip.ParseAddr(s.OpsHost)
	if err != nil {
		return s.OpsHost
	}
	if a = a.Unmap(); a == netip.IPv6Unspecified() {
		return ""
	}
	return a.String()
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
	// Path is where the Git provider posts. It must start with "/", and with
	// sync.strategy webhook it must not be /metrics: the public listener answers
	// that path with a 404 before any handler runs unless metrics are published,
	// and a delivery routed there is the wrong fix for that. The rule ignores
	// metrics_public on purpose: publishing metrics is not a reason to send
	// deliveries through that endpoint, and turning metrics_public off later —
	// the safe direction — would otherwise stop the next start on a path that
	// worked before. With private_health it must not be /healthz, /readyz or
	// /readyz/content either. Slash variants and percent-encoded forms are refused
	// too, because they reach the same route.
	Path          string   `yaml:"path"`
	Secret        string   `yaml:"-"` // never from YAML — env var or its _FILE variant
	AllowedEvents []string `yaml:"allowed_events"`
	AllowedIPs    []string `yaml:"allowed_ips"`
	BranchFilter  string   `yaml:"branch_filter"`
	RateLimit     int      `yaml:"rate_limit"`
	MaxBodySize   int64    `yaml:"max_body_size"` // max POST body in bytes; 0 = default (1 MB)
}

// redacted returns a copy with the secret masked. A new secret field of a
// webhook is masked here, and only here.
func (w WebhookConfig) redacted() WebhookConfig {
	if w.Secret != "" {
		w.Secret = "[REDACTED]"
	}
	return w
}

// LogValue implements log/slog.LogValuer. slog calls it only for a
// WebhookConfig or a *WebhookConfig that is itself the logged value; see
// SyncConfig.LogValue.
func (w WebhookConfig) LogValue() slog.Value {
	type noMethods WebhookConfig // break slog.LogValuer recursion
	return slog.AnyValue(noMethods(w.redacted()))
}

// redacted returns a copy with the repository URL and the webhook secret
// masked. The URL is masked whenever it is set: an accepted value may carry a
// username and password. An empty value stays empty, because "no content
// repository" is worth seeing.
func (s SyncConfig) redacted() SyncConfig {
	if s.Repo != "" {
		s.Repo = "[REDACTED]"
	}
	s.Webhook = s.Webhook.redacted() // slog does not call LogValue on a field
	return s
}

// LogValue implements slog.LogValuer. It masks the webhook secret and the
// repository URL; webhook.allowed_ips stays readable. It covers a SyncConfig or
// *SyncConfig that is itself the value of a slog attribute, also in a group. It
// does not cover fmt, encoding/json, or a SyncConfig held by a slice, a map or
// another struct (Config masks its own). Do not print those.
func (s SyncConfig) LogValue() slog.Value {
	type noMethods SyncConfig
	return slog.AnyValue(noMethods(s.redacted()))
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
			PostsPerPage:  10,
			DateFormat:    "January 2, 2006",
			SummaryLength: 200,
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
			CrossOriginResourcePolicy: "same-origin",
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

// LogValue implements slog.LogValuer, redacting sensitive fields as
// SyncConfig.LogValue does, with the same limits.
func (c Config) LogValue() slog.Value {
	type noMethods Config // break recursion
	r := noMethods(c)
	r.Sync = r.Sync.redacted()
	return slog.AnyValue(r)
}

// BlockedPublicPath reports whether the public listener answers a path with a
// 404 before any handler runs. cleaned is a decoded path after path.Clean. It is
// the one list behind that 404 and behind the paths that Validate refuses for
// sync.webhook.path.
func BlockedPublicPath(cleaned string, privateHealth, metricsPublic bool) bool {
	switch cleaned {
	case "/metrics":
		return !metricsPublic
	case "/healthz", "/readyz", "/readyz/content":
		return privateHealth
	}
	return false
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
		Message: "invalid IP or CIDR: use an address such as 192.0.2.10 or a range such as 192.0.2.0/24 ([0] is the first entry)",
	}
}
