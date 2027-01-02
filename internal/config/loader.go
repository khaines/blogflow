package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/khaines/blogflow/internal/envfile"
)

const maxConfigFileSize = 1 << 20 // 1 MB

// ConfigError aggregates one or more validation failures.
type ConfigError struct { //nolint:revive // config.ConfigError is conventional for domain errors
	Errors []FieldError
}

func (e *ConfigError) Error() string {
	msgs := make([]string, len(e.Errors))
	for i, fe := range e.Errors {
		msgs[i] = fe.Error()
	}
	return fmt.Sprintf("config validation failed (%d errors): %s", len(e.Errors), strings.Join(msgs, "; "))
}

// FieldError describes a single validation failure.
type FieldError struct {
	Field   string
	Value   any
	Message string
}

func (e FieldError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// SecretInYAMLError is returned when a YAML file contains a value
// matching known secret patterns.
type SecretInYAMLError struct {
	Field   string
	Pattern string
}

func (e *SecretInYAMLError) Error() string {
	return fmt.Sprintf("secret pattern detected in config file: %s (pattern: %s) — use environment variables instead", e.Field, e.Pattern)
}

// Loader loads, validates, and manages configuration.
type Loader struct {
	configFS  fs.FS
	logger    *slog.Logger
	current   atomic.Pointer[Config]
	configDir string       // OS path for fsnotify watching
	reloadMu  sync.Mutex   // serializes Reload to prevent stale-callback races
	mu        sync.RWMutex // protects callbacks
	callbacks []func(*Config)
}

// LoaderOption configures optional Loader behaviour.
type LoaderOption func(*Loader)

// WithWatchDir sets the OS-level directory that Watch() monitors for
// site.yaml changes. Required only if Watch() will be called.
func WithWatchDir(dir string) LoaderOption {
	return func(l *Loader) { l.configDir = dir }
}

// WithLogger sets the structured logger for config operations.
// If not set, a no-op logger is used.
func WithLogger(logger *slog.Logger) LoaderOption {
	return func(l *Loader) { l.logger = logger }
}

// NewLoader creates a config loader backed by the given filesystem.
// The FS should be a 2-layer overlay (config + defaults) or a single
// defaults FS. NewLoader eagerly loads defaults so Get() never returns nil.
func NewLoader(configFS fs.FS, opts ...LoaderOption) *Loader {
	l := &Loader{configFS: configFS, logger: slog.New(discardHandler{})}
	for _, opt := range opts {
		opt(l)
	}
	// Eagerly store defaults so Get() is never nil.
	l.current.Store(Default())
	return l
}

// discardHandler is a slog.Handler that discards all log records.
type discardHandler struct{}

func (discardHandler) Enabled(_ context.Context, _ slog.Level) bool  { return false }
func (discardHandler) Handle(_ context.Context, _ slog.Record) error { return nil }
func (discardHandler) WithAttrs(_ []slog.Attr) slog.Handler          { return discardHandler{} }
func (discardHandler) WithGroup(_ string) slog.Handler               { return discardHandler{} }

// Get returns the current immutable Config. Safe for concurrent use.
// Never returns nil — defaults are loaded eagerly in NewLoader.
func (l *Loader) Get() *Config {
	return l.current.Load()
}

// Config returns the current immutable Config atomically. Alias for Get().
func (l *Loader) Config() *Config {
	return l.current.Load()
}

// Load reads site.yaml through the provided FS, applies env var
// overrides, validates the result, and stores it atomically.
func (l *Loader) Load() (*Config, error) {
	start := time.Now()
	cfg := Default()

	var data []byte
	f, err := l.configFS.Open("site.yaml")
	if err != nil && !isNotExist(err) {
		return nil, fmt.Errorf("reading site.yaml: %w", err)
	}

	if err == nil {
		defer func() { _ = f.Close() }()
		data, err = io.ReadAll(io.LimitReader(f, maxConfigFileSize+1))
		if err != nil {
			return nil, fmt.Errorf("reading site.yaml: %w", err)
		}
		if len(data) > maxConfigFileSize {
			return nil, fmt.Errorf("config file exceeded 1 MB limit (actual: %d bytes)", len(data))
		}

		// One order for every input check of site.yaml: size, then encoding,
		// then the secret scan, then the parse. A UTF-8 byte order mark is
		// allowed and is stripped once here, so the size check above counts the
		// file's real bytes and every check below sees the same bytes.
		sizeBytes := len(data)
		data = bytes.TrimPrefix(data, utf8BOM)
		// yaml.v3 decodes a UTF-16 file that carries a byte order mark, and the
		// secret scan is a byte scan over single-byte text: in UTF-16 a zero
		// byte sits between the letters, so the scan finds nothing. FF FE and
		// FE FF are not valid UTF-8; a UTF-16 file without a mark holds zero
		// bytes between its letters; no valid site.yaml holds a raw zero byte,
		// because yaml.v3 refuses U+0000 anywhere.
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return nil, errors.New("site.yaml is not UTF-8, or holds a zero byte: save the file as UTF-8, without a zero byte (a UTF-8 byte order mark is allowed); a UTF-16 file is not read")
		}

		if secretErr := scanForSecrets(data); secretErr != nil {
			return nil, secretErr
		}

		if len(bytes.TrimSpace(data)) > 0 {
			if err := decodeSiteYAML(data, cfg); err != nil {
				return nil, err
			}
		}

		l.logger.Info("config file loaded",
			"path", "site.yaml",
			"size_bytes", sizeBytes,
			"duration", time.Since(start),
		)
	} else {
		l.logger.Debug("no config file found, using defaults")
	}

	applied, ignored, envErr := applyEnvOverrides(cfg, l.logger)
	if envErr != nil {
		return nil, fmt.Errorf("applying environment overrides: %w", envErr)
	}
	if len(applied) > 0 {
		sort.Strings(applied)
		redacted := make([]string, len(applied))
		for i, name := range applied {
			if secretEnvVars[name] {
				redacted[i] = name + "=[REDACTED]"
			} else {
				redacted[i] = name
			}
		}
		l.logger.Info("env var overrides applied",
			"count", len(applied),
			"vars", redacted,
		)
	}
	if len(ignored) > 0 {
		sort.Strings(ignored)
		// Repeated at each reload on purpose: a reload can change what a variable falls back to.
		l.logger.Warn("empty env vars ignored", "count", len(ignored), "vars", ignored,
			"hint", "site.yaml or the default applies; write the value if you meant one, for example false or 0, or remove the variable")
	}

	if keys := retiredSettings(cfg); len(keys) > 0 {
		l.logger.Warn("settings without effect ignored", "count", len(keys), "settings", keys,
			"hint", "remove them; to use a theme directory, start BlogFlow with --theme; see \"Settings without effect\" in docs/content-authoring.md")
	}

	// Warn only when the deprecated alias is the effective source (ops_port
	// unset). If ops_port is set, metrics_port is either redundant (same value)
	// or a conflict caught by Validate — no deprecation nudge is needed.
	if cfg.Server.MetricsPort != 0 && cfg.Server.OpsPort == 0 {
		l.logger.Warn("server.metrics_port is deprecated; use server.ops_port (env BLOGFLOW_SERVER_OPS_PORT). The metrics_port alias is scheduled for removal in v1.0.0.",
			"metrics_port", cfg.Server.MetricsPort,
		)
	}

	if slices.Contains(applied, "BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS") && len(cfg.Sync.Webhook.AllowedIPs) == 0 {
		if cfg.Sync.Strategy == "webhook" {
			return nil, errors.New("env var BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS is set but lists no addresses. Remove it to use sync.webhook.allowed_ips from site.yaml, or give it a value. If you remove it and BlogFlow finds no list in site.yaml, it accepts signed deliveries from every address")
		}
		l.logger.Warn("BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS is set but resolved to no entries — webhook IP allowlist enforcement is disabled")
	}

	if err := Validate(cfg); err != nil {
		l.logger.Warn("config validation failed", "error", err)
		return nil, err
	}

	// content.date_format: a value with no Go date-format element would be
	// printed as it stands (YYYY-MM-DD prints YYYY-MM-DD), so it never reaches
	// the templates: replace it with the default layout and name the setting in
	// one WARN. "" is skipped — the Validate above already refuses it, and a
	// failed-Validate load returns before this point, so it logs no date_format
	// WARN. Runs on every Load, so startup and every reload each log one line
	// while such a value stands. No part of the value is echoed.
	if cfg.Content.DateFormat != "" && !hasDateLayout(cfg.Content.DateFormat) {
		l.logger.Warn("content.date_format has no date layout, so the default layout is used",
			"hint", `the value is a Go time layout, for example 2006-01-02 or January 2, 2006; see "Date Format" in docs/content-authoring.md`)
		cfg.Content.DateFormat = Default().Content.DateFormat
	}

	// No warning here about sync.allow_insecure_repo. Load runs before the flag
	// overrides and again on every reload, so a warning emitted here could name a
	// value that is not in use, or repeat itself. The process warns once at
	// startup for the effective repository (cmd/blogflow.applyRepoOverride) and
	// once per successful reload for the repository it is still pulling
	// (config.WarnIfInsecureRepoTransport).
	l.logger.Info("config validation passed",
		"duration", time.Since(start),
	)

	l.current.Store(cfg)
	return cfg, nil
}

// utf8BOM is the UTF-8 byte order mark, which a site.yaml may carry.
var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// dateLayoutProbes are two times differing in every field a Go layout token
// can render — year, month, day, hour, minute, second, fractional second,
// weekday and zone (one UTC, one a fixed non-UTC zone) — and neither carrying
// Go's reference values (no year 2006, no month 1 day 2, no 15:04:05).
var (
	dateLayoutProbeUTC    = time.Date(1987, 3, 4, 1, 23, 45, 678901000, time.UTC)
	dateLayoutProbeOffset = time.Date(2021, 11, 9, 12, 34, 56, 789012000, time.FixedZone("UTC-7", -7*60*60))
)

// hasDateLayout reports whether layout holds at least one Go date-format
// element. A layout with no element prints as it stands for every time
// ("YYYY-MM-DD" prints "YYYY-MM-DD"), so it fails the probe equality for
// BOTH probes; a layout with any element renders some part of at least one
// probe time and differs from its literal. Time-only layouts such as "3:04PM"
// hold an element (they print a real time) and are kept.
func hasDateLayout(layout string) bool {
	return dateLayoutProbeUTC.Format(layout) != layout ||
		dateLayoutProbeOffset.Format(layout) != layout
}

// secretPatterns are scanned against raw YAML bytes before parsing.
var secretPatterns = []struct {
	pattern *regexp.Regexp
	desc    string
}{
	{regexp.MustCompile(`ghp_[A-Za-z0-9]{36}`), "GitHub personal access token (ghp_)"},
	{regexp.MustCompile(`gho_[A-Za-z0-9]`), "GitHub OAuth token (gho_)"},
	{regexp.MustCompile(`ghu_[A-Za-z0-9]`), "GitHub user-to-server token (ghu_)"},
	{regexp.MustCompile(`ghs_[A-Za-z0-9]`), "GitHub server-to-server token (ghs_)"},
	{regexp.MustCompile(`ghr_[A-Za-z0-9]`), "GitHub refresh token (ghr_)"},
	{regexp.MustCompile(`github_pat_[A-Za-z0-9]`), "GitHub fine-grained PAT (github_pat_)"},
	{regexp.MustCompile(`glpat-[A-Za-z0-9]`), "GitLab token (glpat-)"},
	{regexp.MustCompile(`xoxb-[A-Za-z0-9]`), "Slack bot token (xoxb-)"},
	{regexp.MustCompile(`xoxp-[A-Za-z0-9]`), "Slack user token (xoxp-)"},
	{regexp.MustCompile(`sk-[A-Za-z0-9]{20,}`), "API key (sk-)"},
	{regexp.MustCompile(`-----BEGIN.*PRIVATE KEY-----`), "private key"},
	{regexp.MustCompile(`AKIA[0-9A-Z]{16}`), "AWS access key"},
	{regexp.MustCompile(`\$\{BLOGFLOW_\w+\}`), "env var placeholder in YAML (use env vars directly)"},
	{regexp.MustCompile(`dsn://`), "DSN connection string (dsn://)"},
	{regexp.MustCompile(`postgres://`), "PostgreSQL connection string (postgres://)"},
	{regexp.MustCompile(`mysql://`), "MySQL connection string (mysql://)"},
	{regexp.MustCompile(`redis://`), "Redis connection string (redis://)"},
	{regexp.MustCompile(`(?im)^\s*\w*(password|secret|token|credential|apikey|api_key)\w*\s*:\s*\S`), "sensitive YAML key with inline value"},
}

func scanForSecrets(data []byte) error {
	for _, sp := range secretPatterns {
		if sp.pattern.Match(data) {
			return &SecretInYAMLError{
				Field:   "yaml content",
				Pattern: sp.desc,
			}
		}
	}
	return nil
}

// envMap maps BLOGFLOW_* env var names to setter functions.
var envMap = map[string]func(*Config, string) error{
	"BLOGFLOW_SITE_TITLE": func(c *Config, v string) error {
		c.Site.Title = v
		return nil
	},
	"BLOGFLOW_SITE_DESCRIPTION": func(c *Config, v string) error {
		c.Site.Description = v
		return nil
	},
	"BLOGFLOW_SITE_BASE_URL": func(c *Config, v string) error {
		c.Site.BaseURL = v
		return nil
	},
	"BLOGFLOW_SERVER_PORT": func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_PORT as int: %w", err)
		}
		c.Server.Port = n
		return nil
	},
	"BLOGFLOW_SERVER_READ_TIMEOUT": func(c *Config, v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_READ_TIMEOUT as duration: %w", err)
		}
		c.Server.ReadTimeout = d
		return nil
	},
	"BLOGFLOW_SERVER_WRITE_TIMEOUT": func(c *Config, v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_WRITE_TIMEOUT as duration: %w", err)
		}
		c.Server.WriteTimeout = d
		return nil
	},
	"BLOGFLOW_SERVER_IDLE_TIMEOUT": func(c *Config, v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_IDLE_TIMEOUT as duration: %w", err)
		}
		c.Server.IdleTimeout = d
		return nil
	},
	"BLOGFLOW_CACHE_ENABLED": func(*Config, string) error { return nil }, // retired; see retiredSettings
	"BLOGFLOW_SYNC_STRATEGY": func(c *Config, v string) error {
		c.Sync.Strategy = v
		return nil
	},
	"BLOGFLOW_SYNC_REPO": func(c *Config, v string) error {
		c.Sync.Repo = v
		return nil
	},
	"BLOGFLOW_SYNC_BRANCH": func(c *Config, v string) error {
		c.Sync.Branch = v
		return nil
	},
	"BLOGFLOW_SYNC_ALLOW_INSECURE_REPO": func(c *Config, v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SYNC_ALLOW_INSECURE_REPO as bool: %w", err)
		}
		c.Sync.AllowInsecureRepo = b
		return nil
	},
	"BLOGFLOW_WEBHOOK_SECRET": func(c *Config, v string) error {
		c.Sync.Webhook.Secret = v
		return nil
	},
	"BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT": func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT as int: %w", err)
		}
		c.Sync.Webhook.RateLimit = n
		return nil
	},
	"BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS": func(c *Config, v string) error {
		if v == "" {
			c.Sync.Webhook.AllowedIPs = nil
			return nil
		}
		parts := strings.Split(v, ",")
		ips := make([]string, 0, len(parts))
		for _, p := range parts {
			if ip := strings.TrimSpace(p); ip != "" {
				ips = append(ips, ip)
			}
		}
		c.Sync.Webhook.AllowedIPs = ips
		return nil
	},
	"BLOGFLOW_SYNC_POLL_INTERVAL": func(c *Config, v string) error {
		c.Sync.PollInterval = v
		return nil
	},
	"BLOGFLOW_SYNC_SPARSE_DIRS": func(c *Config, v string) error {
		parts := strings.Split(v, ",")
		dirs := make([]string, 0, len(parts))
		for _, p := range parts {
			d := strings.TrimSpace(p)
			if d == "" {
				continue
			}
			// The same normalization the consumer runs (validateSparseDirs in
			// internal/gitops): a dot form names no directory, and an absolute
			// or traversing entry is refused here instead of at pull time.
			cleaned := path.Clean(d)
			if cleaned == "." || cleaned == "" {
				continue
			}
			if path.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
				return errors.New("env var BLOGFLOW_SYNC_SPARSE_DIRS is set but contains a directory entry that is absolute or leaves the repository. Remove it to use sync.sparse_dirs from site.yaml, or give it a value naming directories inside the repository. If you remove it and sync.sparse_dirs is not set, BlogFlow checks out the whole repository")
			}
			dirs = append(dirs, cleaned)
		}
		if len(dirs) == 0 {
			return errors.New("env var BLOGFLOW_SYNC_SPARSE_DIRS is set but lists no directories. Remove it to use sync.sparse_dirs from site.yaml, or give it a value. If you remove it and sync.sparse_dirs is not set, BlogFlow checks out the whole repository")
		}
		c.Sync.SparseDirs = dirs
		return nil
	},
	"BLOGFLOW_SYNC_CLONE_DEPTH": func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SYNC_CLONE_DEPTH as int: %w", err)
		}
		c.Sync.CloneDepth = n
		return nil
	},
	"BLOGFLOW_FEED_TYPE": func(c *Config, v string) error {
		c.Feed.Type = v
		return nil
	},
	"BLOGFLOW_SERVER_TLS_TERMINATED": func(c *Config, v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_TLS_TERMINATED as bool: %w", err)
		}
		c.Server.TLSTerminated = b
		return nil
	},
	"BLOGFLOW_SERVER_HSTS_MAX_AGE": func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_HSTS_MAX_AGE as int: %w", err)
		}
		c.Server.HSTSMaxAge = n
		return nil
	},
	"BLOGFLOW_SERVER_CSP_IMG_SRC": func(c *Config, v string) error {
		sources, err := splitCSPSources(v, "BLOGFLOW_SERVER_CSP_IMG_SRC")
		if err != nil {
			return err
		}
		c.Server.CSP.ImgSrc = sources
		return nil
	},
	"BLOGFLOW_SERVER_CSP_FONT_SRC": func(c *Config, v string) error {
		sources, err := splitCSPSources(v, "BLOGFLOW_SERVER_CSP_FONT_SRC")
		if err != nil {
			return err
		}
		c.Server.CSP.FontSrc = sources
		return nil
	},
	"BLOGFLOW_SERVER_CSP_STYLE_SRC": func(c *Config, v string) error {
		sources, err := splitCSPSources(v, "BLOGFLOW_SERVER_CSP_STYLE_SRC")
		if err != nil {
			return err
		}
		c.Server.CSP.StyleSrc = sources
		return nil
	},
	"BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY": func(c *Config, v string) error {
		c.Server.CrossOriginResourcePolicy = v
		return nil
	},
	"BLOGFLOW_SERVER_OPS_HOST": func(c *Config, v string) error {
		if strings.TrimSpace(v) == "" {
			return errors.New("env var BLOGFLOW_SERVER_OPS_HOST is set but has no address. Remove it to use server.ops_host from site.yaml, or give it a value. If you remove it and BlogFlow finds no server.ops_host in site.yaml, the ops port is open on every address")
		}
		c.Server.OpsHost = v
		return nil
	},
	"BLOGFLOW_SERVER_OPS_PORT": func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_OPS_PORT as int: %w", err)
		}
		c.Server.OpsPort = n
		return nil
	},
	"BLOGFLOW_SERVER_METRICS_PORT": func(c *Config, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_METRICS_PORT as int: %w", err)
		}
		c.Server.MetricsPort = n
		return nil
	},
	"BLOGFLOW_SERVER_PRIVATE_HEALTH": func(c *Config, v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_PRIVATE_HEALTH as bool: %w", err)
		}
		c.Server.PrivateHealth = b
		return nil
	},
	"BLOGFLOW_SERVER_METRICS_PUBLIC": func(c *Config, v string) error {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("cannot parse env var BLOGFLOW_SERVER_METRICS_PUBLIC as bool: %w", err)
		}
		c.Server.MetricsPublic = b
		return nil
	},
	"BLOGFLOW_SITE_HOMEPAGE": func(c *Config, v string) error {
		c.Site.Homepage = v
		return nil
	},
	"BLOGFLOW_CONTENT_POSTS_DIR": func(c *Config, v string) error {
		c.Content.PostsDir = v
		return nil
	},
	"BLOGFLOW_CONTENT_PAGES_DIR": func(c *Config, v string) error {
		c.Content.PagesDir = v
		return nil
	},
}

// secretEnvVars identifies env vars that should be redacted in logs.
var secretEnvVars = map[string]bool{
	"BLOGFLOW_WEBHOOK_SECRET": true,
}

// unsetWhenEmpty names the variables that count as not set when they are empty.
// An empty variable is in one of three classes; a new one states its class in
// TestEmptyEnvVarClasses:
//   - unset: int, bool, and duration by meaning (POLL_INTERVAL is a string in Go),
//     the webhook secret (through envfile), and a string or list whose empty
//     value would silently widen what is published or change what is served:
//     an empty SYNC_BRANCH is checked out as "main", an empty SYNC_SPARSE_DIRS
//     as the whole repository;
//   - refused: a string or list that limits who can reach BlogFlow, or what
//     browsers may load or embed (the allowlist only with the webhook strategy;
//     with any other it is a value, with a WARN);
//   - value: every other string or list.
var unsetWhenEmpty = map[string]bool{
	"BLOGFLOW_CACHE_ENABLED": true, "BLOGFLOW_SERVER_HSTS_MAX_AGE": true,
	"BLOGFLOW_SERVER_IDLE_TIMEOUT": true, "BLOGFLOW_SERVER_METRICS_PORT": true,
	"BLOGFLOW_SERVER_METRICS_PUBLIC": true, "BLOGFLOW_SERVER_OPS_PORT": true,
	"BLOGFLOW_SERVER_PORT": true, "BLOGFLOW_SERVER_PRIVATE_HEALTH": true,
	"BLOGFLOW_SERVER_READ_TIMEOUT": true, "BLOGFLOW_SERVER_TLS_TERMINATED": true,
	"BLOGFLOW_SERVER_WRITE_TIMEOUT": true, "BLOGFLOW_SYNC_ALLOW_INSECURE_REPO": true,
	"BLOGFLOW_SYNC_BRANCH": true, "BLOGFLOW_SYNC_CLONE_DEPTH": true,
	"BLOGFLOW_SYNC_POLL_INTERVAL": true, "BLOGFLOW_SYNC_SPARSE_DIRS": true,
	"BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT": true,
}

func applyEnvOverrides(cfg *Config, log *slog.Logger) (applied, ignored []string, err error) {
	for name, setter := range envMap {
		var v string
		var ok bool

		if secretEnvVars[name] {
			v, ok, err = envfile.ReadEnvOrFile(name, log)
			if err != nil {
				return nil, nil, err
			}
		} else {
			v, ok = os.LookupEnv(name)
		}

		if !ok {
			continue
		}
		if v == "" && unsetWhenEmpty[name] {
			ignored = append(ignored, name)
			continue
		}
		if err := setter(cfg, v); err != nil {
			return nil, nil, err
		}
		applied = append(applied, name)
	}
	return applied, ignored, nil
}

// splitCSPSources parses a comma-separated CSP source list from an env var.
// An empty result is an error rather than a silent fallback, so a typo in the
// env var cannot quietly re-open the default (permissive) list.
func splitCSPSources(v, name string) ([]string, error) {
	parts := strings.Split(v, ",")
	sources := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			sources = append(sources, s)
		}
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("env var %s is set but lists no sources. Remove it to use the default, or give it a value", name)
	}
	return sources, nil
}

// Package-level validation maps.
var (
	validStrategies    = map[string]bool{"watch": true, "webhook": true, "sidecar": true, "poll": true}
	validFeedTypes     = map[string]bool{"atom": true, "rss": true}
	validAllowedEvents = map[string]bool{
		"push": true, "ping": true, "pull_request": true,
		"release": true, "workflow_dispatch": true,
	}
)

// What a zero and a negative server timeout mean to net/http. They are appended
// to the validation error so the operator sees why the value is refused. For
// reads and writes: "A zero or negative value means there will be no timeout."
// For the idle timeout: "If zero, the value of ReadTimeout is used. If
// negative … there is no timeout."
const (
	readWriteNoLimit    = "zero or negative means no limit, so a slow client could hold a connection open indefinitely"
	idleZeroReusesRead  = "0 does not turn the limit off, it reuses server.read_timeout"
	idleNegativeNoLimit = "a negative value means no limit, so a client could hold an idle connection open indefinitely"
)

// webhookPathAsGuardSees returns the path the public listener will route, from
// the path an operator configured: percent-decoded, then cleaned, which is what
// net/http hands the guard and what the guard compares. A value that does not
// decode is cleaned as written rather than skipped: the check must run for every
// path, and an undecodable one is still compared in the form it arrives in.
func webhookPathAsGuardSees(configured string) string {
	decoded, err := url.PathUnescape(configured)
	if err != nil {
		decoded = configured
	}
	return path.Clean(decoded)
}

// webhookPathFormOK reports whether a configured sync.webhook.path is in the one
// form the router, the guard and this validator all see as the same string: / or
// / followed by segments of letters, digits, -, _, . and ~ (a whole segment may
// not be . or ..), optionally ending in ONE wildcard {name} or {name...} whose
// name is a valid ASCII Go identifier (a letter or _ first, then letters, digits
// or _), and at most one trailing /. No percent-encoding, no query, no empty or
// ./.. segments, no wildcard that is not the last segment: after this rule a
// value needs no decode and no clean except a trailing /, which webhookPathAsGuardSees
// drops and the router keeps as a subtree, so the validator, the guard
// (webhookPathAsGuardSees) and the router all see the same string. #503
func webhookPathFormOK(p string) bool {
	if p == "/" {
		return true
	}
	if !strings.HasPrefix(p, "/") {
		return false // the leading-slash rule reports this first; never reached here
	}
	trailing := strings.HasSuffix(p, "/")
	body := p
	if trailing {
		body = body[:len(body)-1] // strip at most one trailing slash
	}
	segs := strings.Split(body[1:], "/")
	for i, seg := range segs {
		if i == len(segs)-1 && !trailing && webhookPathWildcard(seg) {
			return true
		}
		if !webhookPathPlainSegment(seg) {
			return false
		}
	}
	return true
}

// webhookPathPlainSegment reports whether seg is one or more of letters, digits,
// -, _, . and ~, and not the whole segment . or .. (a clean would move it).
func webhookPathPlainSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.' || c == '~':
		default:
			return false
		}
	}
	return true
}

// webhookPathWildcard reports whether seg is {name} or {name...} with a name
// that is a valid ASCII Go identifier: the router's pattern parser refuses any
// other name with "bad wildcard name", a panic at route registration. {$},
// {...} and a name with - or a leading digit are therefore refused here. #503
func webhookPathWildcard(seg string) bool {
	if len(seg) < 3 || seg[0] != '{' || seg[len(seg)-1] != '}' {
		return false
	}
	name := seg[1 : len(seg)-1]
	name = strings.TrimSuffix(name, "...")
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9':
			if i == 0 {
				return false // a name may not start with a digit
			}
		default:
			return false
		}
	}
	return true
}

// Validate checks a Config for structural and semantic correctness.
func Validate(cfg *Config) error {
	var errs []FieldError

	// Server.Port: 1-65535
	if cfg.Server.Port < 1 || cfg.Server.Port > 65535 {
		errs = append(errs, FieldError{
			Field:   "server.port",
			Value:   cfg.Server.Port,
			Message: "must be between 1 and 65535",
		})
	}

	// Server.OpsPort (with the deprecated server.metrics_port alias):
	// 0 = no separate ops listener (health and readiness on the main port,
	// /metrics not served unless metrics_public is true); 1-65535 = separate
	// listener.
	opsPort := cfg.Server.EffectiveOpsPort()
	opsField := "server.ops_port"
	if cfg.Server.OpsPort == 0 && cfg.Server.MetricsPort != 0 {
		opsField = "server.metrics_port"
	}
	if opsPort != 0 {
		if opsPort < 1 || opsPort > 65535 {
			errs = append(errs, FieldError{
				Field:   opsField,
				Value:   opsPort,
				Message: "must be between 1 and 65535",
			})
		}
		if opsPort == cfg.Server.Port {
			errs = append(errs, FieldError{
				Field:   opsField,
				Value:   opsPort,
				Message: "must be different from server.port",
			})
		}
	}
	// Reject setting both the canonical ops_port and the deprecated alias to
	// conflicting values — the configuration would be ambiguous.
	if cfg.Server.OpsPort != 0 && cfg.Server.MetricsPort != 0 && cfg.Server.OpsPort != cfg.Server.MetricsPort {
		errs = append(errs, FieldError{
			Field:   "server.metrics_port",
			Value:   cfg.Server.MetricsPort,
			Message: "conflicts with server.ops_port; set only one (metrics_port is a deprecated alias for ops_port)",
		})
	}

	if host := cfg.Server.OpsHost; host != "" {
		if opsPort == 0 {
			errs = append(errs, FieldError{
				Field:   "server.ops_host",
				Value:   host,
				Message: "requires server.ops_port (or the deprecated server.metrics_port) to be set",
			})
		}
		// Go ignores the zone of a wildcard address and listens on every
		// address, so a zone is accepted only where it chooses an interface.
		if a, err := netip.ParseAddr(host); err != nil || (a.Zone() != "" && !a.IsLinkLocalUnicast()) {
			errs = append(errs, FieldError{
				Field:   "server.ops_host",
				Value:   host,
				Message: "must be an IP address such as 127.0.0.1 or ::1, without brackets or a port; a hostname is not accepted, and a zone such as %eth0 only with a link-local address (fe80::/10)",
			})
		}
	}

	// Server.MetricsPublic is an exposure control without structural constraints:
	// it is valid alone, alongside ops_port (metrics then also appear on the
	// public port) and alongside private_health (health stays private while
	// metrics are deliberately public), so it is not validated here.

	// Server.PrivateHealth requires a separate ops port: health and readiness
	// are removed from the public port, so they must have somewhere (the ops
	// listener) for orchestrator probes to reach them.
	if cfg.Server.PrivateHealth && opsPort == 0 {
		errs = append(errs, FieldError{
			Field:   "server.private_health",
			Value:   cfg.Server.PrivateHealth,
			Message: "requires server.ops_port (or the deprecated server.metrics_port) to be set (health & readiness are moved off the public port)",
		})
	}

	// Server.CSP: each source list must be non-empty (when set) and every
	// entry must be a syntactically safe CSP source expression. The values end
	// up in a response header, so anything that could terminate a directive
	// (whitespace, ';', ',') or split the header is rejected here.
	errs = append(errs, ValidateCSPSources(cfg.Server.CSP)...)

	if cfg.Server.CrossOriginResourcePolicy != cfg.Server.StaticResourcePolicy() {
		errs = append(errs, FieldError{
			Field:   "server.cross_origin_resource_policy",
			Message: "must be same-origin, same-site or cross-origin, in lower case. BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY, if it is set, replaces the value from site.yaml",
		})
	}

	// Server timeouts: every value must be at least MinServerTimeout. A sub-second
	// value is below any realistic request budget, and zero or negative values
	// have their own meaning in net/http, spelled out per field below. All of them
	// are rejected rather than clamped, so the running listeners never silently
	// differ from the configuration an operator wrote.
	for _, tc := range []struct {
		field string
		value time.Duration
		// atZero and belowZero say what this field's value means to net/http at
		// and below zero; they differ because idle_timeout: 0 falls back to
		// read_timeout instead of turning the limit off.
		atZero    string
		belowZero string
	}{
		{"server.read_timeout", cfg.Server.ReadTimeout, readWriteNoLimit, readWriteNoLimit},
		{"server.write_timeout", cfg.Server.WriteTimeout, readWriteNoLimit, readWriteNoLimit},
		{"server.idle_timeout", cfg.Server.IdleTimeout, idleZeroReusesRead, idleNegativeNoLimit},
	} {
		if tc.value >= MinServerTimeout {
			continue
		}
		msg := fmt.Sprintf("must be at least %s (got %s)", MinServerTimeout, tc.value)
		switch {
		case tc.value == 0:
			msg += " — " + tc.atZero
		case tc.value < 0:
			msg += " — " + tc.belowZero
		}
		errs = append(errs, FieldError{
			Field:   tc.field,
			Value:   tc.value,
			Message: msg,
		})
	}

	// Site.BaseURL: must have http/https scheme and non-empty host
	if u, err := url.Parse(cfg.Site.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, FieldError{
			Field:   "site.base_url",
			Value:   cfg.Site.BaseURL,
			Message: "must be a valid URL with http or https scheme and a non-empty host",
		})
	}

	// Site.Homepage: must be "post_list", "page:<slug>", or "static:<path>"
	if hp := cfg.Site.Homepage; hp != "" && hp != "post_list" {
		switch {
		case strings.HasPrefix(hp, "page:") && strings.TrimPrefix(hp, "page:") != "":
			// valid
		case strings.HasPrefix(hp, "static:"):
			sp := strings.TrimPrefix(hp, "static:")
			if sp == "" {
				errs = append(errs, FieldError{
					Field:   "site.homepage",
					Value:   hp,
					Message: `static: requires a non-empty file path`,
				})
			} else if !fs.ValidPath(sp) {
				errs = append(errs, FieldError{
					Field:   "site.homepage",
					Value:   hp,
					Message: `static path must be a clean, relative fs.FS path (no "..", no leading "/")`,
				})
			}
		default:
			errs = append(errs, FieldError{
				Field:   "site.homepage",
				Value:   hp,
				Message: `must be "post_list", "page:<slug>", or "static:<path>" with a non-empty value`,
			})
		}
	}

	// Content paths: no absolute paths, no ".."
	for _, pc := range []struct {
		field string
		value string
	}{
		{"content.posts_dir", cfg.Content.PostsDir},
		{"content.pages_dir", cfg.Content.PagesDir},
	} {
		if filepath.IsAbs(pc.value) {
			errs = append(errs, FieldError{
				Field:   pc.field,
				Value:   pc.value,
				Message: "must be a relative path (no leading /)",
			})
		}
		if strings.Contains(pc.value, "..") {
			errs = append(errs, FieldError{
				Field:   pc.field,
				Value:   pc.value,
				Message: "must not contain '..' (path traversal)",
			})
		}
	}

	// Content.PostsPerPage: 1-100
	if cfg.Content.PostsPerPage < 1 || cfg.Content.PostsPerPage > 100 {
		errs = append(errs, FieldError{
			Field:   "content.posts_per_page",
			Value:   cfg.Content.PostsPerPage,
			Message: "must be between 1 and 100",
		})
	}

	// Content.DateFormat: must not be empty
	if cfg.Content.DateFormat == "" {
		errs = append(errs, FieldError{
			Field:   "content.date_format",
			Value:   cfg.Content.DateFormat,
			Message: "must not be empty",
		})
	}

	// Content.SummaryLength: 50-1000
	if cfg.Content.SummaryLength < 50 || cfg.Content.SummaryLength > 1000 {
		errs = append(errs, FieldError{
			Field:   "content.summary_length",
			Value:   cfg.Content.SummaryLength,
			Message: "must be between 50 and 1000",
		})
	}

	// Sync.Strategy: must be watch, webhook, sidecar, or poll
	if !validStrategies[cfg.Sync.Strategy] {
		errs = append(errs, FieldError{
			Field:   "sync.strategy",
			Value:   cfg.Sync.Strategy,
			Message: "must be one of: watch, webhook, sidecar, poll",
		})
	}

	// Sync.PollInterval: if set, must be a valid duration >= 30s
	if cfg.Sync.PollInterval != "" {
		d, err := time.ParseDuration(cfg.Sync.PollInterval)
		if err != nil {
			errs = append(errs, FieldError{
				Field:   "sync.poll_interval",
				Value:   cfg.Sync.PollInterval,
				Message: "must be a valid Go duration (e.g. \"5m\")",
			})
		} else if d < 30*time.Second {
			errs = append(errs, FieldError{
				Field:   "sync.poll_interval",
				Value:   cfg.Sync.PollInterval,
				Message: "must be >= 30s to avoid excessive load",
			})
		}
	}

	// Sync.Strategy "poll" requires poll_interval
	if cfg.Sync.Strategy == "poll" && cfg.Sync.PollInterval == "" {
		errs = append(errs, FieldError{
			Field:   "sync.poll_interval",
			Value:   cfg.Sync.PollInterval,
			Message: "must be set when strategy is \"poll\"",
		})
	}

	// Sync.Repo: only encrypted transports (https://, ssh://, scp-style
	// user@host:path) unless sync.allow_insecure_repo opts into plaintext or
	// local sources for development. Credentials are never allowed over
	// plaintext http://, even with the opt-in (issue #322).
	if repoErr := ValidateRepoURL("sync.repo", cfg.Sync.Repo, cfg.Sync.AllowInsecureRepo); repoErr != nil {
		var fe *FieldError
		if errors.As(repoErr, &fe) {
			errs = append(errs, *fe)
		} else {
			errs = append(errs, FieldError{
				Field:   "sync.repo",
				Value:   "[REDACTED]",
				Message: repoErr.Error(),
			})
		}
	}

	// Sync.CloneDepth: must be >= 1
	if cfg.Sync.CloneDepth < 1 {
		errs = append(errs, FieldError{
			Field:   "sync.clone_depth",
			Value:   cfg.Sync.CloneDepth,
			Message: "must be >= 1",
		})
	}

	// Webhook-specific validation only when strategy is webhook
	if cfg.Sync.Strategy == "webhook" {
		if len(cfg.Sync.Webhook.Secret) < 32 {
			errs = append(errs, FieldError{
				Field:   "sync.webhook.secret",
				Value:   "[REDACTED]",
				Message: "must be >= 32 bytes (256 bits)",
			})
		}
		if len(cfg.Sync.Webhook.AllowedEvents) == 0 {
			errs = append(errs, FieldError{
				Field:   "sync.webhook.allowed_events",
				Value:   cfg.Sync.Webhook.AllowedEvents,
				Message: "must not be empty when strategy is webhook",
			})
		}
		for _, ev := range cfg.Sync.Webhook.AllowedEvents {
			if !validAllowedEvents[ev] {
				errs = append(errs, FieldError{
					Field:   "sync.webhook.allowed_events",
					Value:   ev,
					Message: "unknown event; allowed: push, ping, pull_request, release, workflow_dispatch",
				})
			}
		}
		// The path as the public listener's 404 rule sees it. metricsPublic is
		// false here on purpose, see below.
		routed := webhookPathAsGuardSees(cfg.Sync.Webhook.Path)
		if !strings.HasPrefix(cfg.Sync.Webhook.Path, "/") {
			errs = append(errs, FieldError{
				Field:   "sync.webhook.path",
				Value:   cfg.Sync.Webhook.Path,
				Message: "must start with /",
			})
		} else if BlockedPublicPath(routed, cfg.Server.PrivateHealth, false) {
			// The public listener answers such a path with a 404 before any
			// handler runs, so deliveries would be lost without an error.
			// /metrics is refused whatever metrics_public is: publishing metrics
			// is not a reason to route deliveries there, and turning it off later,
			// the safe direction, would otherwise stop the next start on a path
			// that used to work. #310 #355 #424
			msg := "must not be " + routed + " while server.private_health is true, because the public port answers that path with 404"
			if routed == "/metrics" {
				msg = "must not be /metrics, which is reserved for metrics"
			}
			errs = append(errs, FieldError{
				Field:   "sync.webhook.path",
				Value:   cfg.Sync.Webhook.Path,
				Message: msg + "; use another path, for example /api/webhook, and change the webhook URL at your Git provider too",
			})
		} else if !webhookPathFormOK(cfg.Sync.Webhook.Path) {
			// Every other shape either panics the router's pattern parser at
			// registration (an unclean path, a malformed wildcard) or never
			// receives a delivery (a query, an escape that does not decode, {$}).
			// The message never echoes the configured value: it can carry control
			// characters or arbitrary text. #503
			errs = append(errs, FieldError{
				Field:   "sync.webhook.path",
				Value:   cfg.Sync.Webhook.Path,
				Message: "must be / or a path of segments of letters, digits, -, _, . and ~, optionally ending in one {name} or {name...} wildcard whose name starts with a letter or _, and may end in one trailing /; use another path, for example /api/webhook, and change the webhook URL at your Git provider too",
			})
		}
		if cfg.Sync.Webhook.RateLimit < 1 || cfg.Sync.Webhook.RateLimit > 100 {
			errs = append(errs, FieldError{
				Field:   "sync.webhook.rate_limit",
				Value:   cfg.Sync.Webhook.RateLimit,
				Message: "must be between 1 and 100",
			})
		}
		// MaxBodySize: 0 means default (1 MB); if explicitly set, must be 1 B–10 MB.
		const maxAllowedBodySize int64 = 10 << 20 // 10 MB
		if cfg.Sync.Webhook.MaxBodySize < 0 || cfg.Sync.Webhook.MaxBodySize > maxAllowedBodySize {
			errs = append(errs, FieldError{
				Field:   "sync.webhook.max_body_size",
				Value:   cfg.Sync.Webhook.MaxBodySize,
				Message: "must be between 0 (default 1 MB) and 10485760 (10 MB)",
			})
		}
		// AllowedIPs: each entry must be a valid IP or CIDR
		for j, ip := range cfg.Sync.Webhook.AllowedIPs {
			if err := validateCIDROrIP(ip); err != nil {
				fe := err.(*FieldError)
				errs = append(errs, FieldError{
					Field:   fmt.Sprintf("sync.webhook.allowed_ips[%d]", j),
					Value:   ip,
					Message: fe.Message,
				})
			}
		}
	}

	// Server.HSTSMaxAge: 0–63072000 (2 years); only emitted when TLSTerminated
	if cfg.Server.HSTSMaxAge < 0 || cfg.Server.HSTSMaxAge > 63072000 {
		errs = append(errs, FieldError{
			Field:   "server.hsts_max_age",
			Value:   cfg.Server.HSTSMaxAge,
			Message: "must be between 0 and 63072000 (2 years)",
		})
	}

	// Server.TrustedProxyCIDRs: each entry must be a valid IP or CIDR
	for i, cidr := range cfg.Server.TrustedProxyCIDRs {
		if err := validateCIDROrIP(cidr); err != nil {
			fe := err.(*FieldError)
			errs = append(errs, FieldError{
				Field:   fmt.Sprintf("server.trusted_proxy_cidrs[%d]", i),
				Value:   cidr,
				Message: fe.Message,
			})
		}
	}

	// Feed validation only when feed is enabled
	if cfg.Feed.Enabled {
		// Feed.Type: must be atom or rss
		if !validFeedTypes[cfg.Feed.Type] {
			errs = append(errs, FieldError{
				Field:   "feed.type",
				Value:   cfg.Feed.Type,
				Message: "must be one of: atom, rss",
			})
		}

		// Feed.Items: 1-100
		if cfg.Feed.Items < 1 || cfg.Feed.Items > 100 {
			errs = append(errs, FieldError{
				Field:   "feed.items",
				Value:   cfg.Feed.Items,
				Message: "must be between 1 and 100",
			})
		}
	}

	// Search cap/tunable validation runs regardless of search.enabled. Unlike
	// feed/webhook settings (which are inert when disabled), search tunables are
	// consumed by the content reloader's index rebuild whenever the /search
	// route was registered at startup — search enablement is restart-scoped, so
	// a runtime reload keeps rebuilding with these caps. Validating them always
	// ensures an invalid runtime edit fails validation (retaining the last-good
	// config) instead of feeding unbounded/degenerate caps into the rebuild.
	{
		if cfg.Search.MaxResults < 1 || cfg.Search.MaxResults > 100 {
			errs = append(errs, FieldError{
				Field:   "search.max_results",
				Value:   cfg.Search.MaxResults,
				Message: "must be between 1 and 100",
			})
		}
		if cfg.Search.MinQueryLength < 1 || cfg.Search.MinQueryLength > 16 {
			errs = append(errs, FieldError{
				Field:   "search.min_query_length",
				Value:   cfg.Search.MinQueryLength,
				Message: "must be between 1 and 16",
			})
		}
		if cfg.Search.MaxQueryLength < 8 || cfg.Search.MaxQueryLength > 1024 {
			errs = append(errs, FieldError{
				Field:   "search.max_query_length",
				Value:   cfg.Search.MaxQueryLength,
				Message: "must be between 8 and 1024",
			})
		}
		if cfg.Search.MaxQueryLength < cfg.Search.MinQueryLength {
			errs = append(errs, FieldError{
				Field:   "search.max_query_length",
				Value:   cfg.Search.MaxQueryLength,
				Message: "must be >= search.min_query_length",
			})
		}
		if cfg.Search.MaxQueryTerms < 1 || cfg.Search.MaxQueryTerms > 128 {
			errs = append(errs, FieldError{
				Field:   "search.max_query_terms",
				Value:   cfg.Search.MaxQueryTerms,
				Message: "must be between 1 and 128",
			})
		}
		if cfg.Search.ExcerptLength < 50 || cfg.Search.ExcerptLength > 1000 {
			errs = append(errs, FieldError{
				Field:   "search.excerpt_length",
				Value:   cfg.Search.ExcerptLength,
				Message: "must be between 50 and 1000",
			})
		}
		if cfg.Search.MaxDocs < 1 || cfg.Search.MaxDocs > 1000000 {
			errs = append(errs, FieldError{
				Field:   "search.max_docs",
				Value:   cfg.Search.MaxDocs,
				Message: "must be between 1 and 1000000",
			})
		}
		if cfg.Search.MaxTokens < 1 {
			errs = append(errs, FieldError{
				Field:   "search.max_tokens",
				Value:   cfg.Search.MaxTokens,
				Message: "must be >= 1",
			})
		}
		const minSearchIndexBytes int64 = 1 << 20 // 1 MiB
		if cfg.Search.MaxIndexBytes < minSearchIndexBytes {
			errs = append(errs, FieldError{
				Field:   "search.max_index_bytes",
				Value:   cfg.Search.MaxIndexBytes,
				Message: "must be >= 1048576 (1 MiB)",
			})
		}
	}

	if len(errs) > 0 {
		return &ConfigError{Errors: errs}
	}
	return nil
}

func isNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}
