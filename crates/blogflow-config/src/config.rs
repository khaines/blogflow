//! Configuration structs, embedded defaults and validation
//! (port of `internal/config/config.go` and the validation half of
//! `internal/config/loader.go`).

use std::time::Duration;

use serde::{Deserialize, Deserializer, Serialize};

use crate::goduration::parse_go_duration;

/// Config file size cap (Go `maxConfigFileSize`).
pub const MAX_CONFIG_FILE_SIZE: usize = 1 << 20; // 1 MB

/// Top-level BlogFlow configuration.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Config {
    #[serde(default)]
    pub site: SiteConfig,
    #[serde(default)]
    pub content: ContentConfig,
    #[serde(default)]
    pub theme: ThemeConfig,
    #[serde(default)]
    pub server: ServerConfig,
    #[serde(default)]
    pub cache: CacheConfig,
    #[serde(default)]
    pub sync: SyncConfig,
    #[serde(default)]
    pub feed: FeedConfig,
    #[serde(default)]
    pub search: SearchConfig,
}

/// Site identity settings.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SiteConfig {
    #[serde(default = "d_title")]
    pub title: String,
    #[serde(default = "d_description")]
    pub description: String,
    #[serde(default = "d_base_url")]
    pub base_url: String,
    #[serde(default = "d_language")]
    pub language: String,
    #[serde(default)]
    pub author: AuthorConfig,
    /// `"post_list"` (default), `"page:<slug>"`, or `"static:<path>"`.
    #[serde(default = "d_homepage")]
    pub homepage: String,
    #[serde(default)]
    pub social: SocialConfig,
}

impl Default for SiteConfig {
    fn default() -> Self {
        SiteConfig {
            title: d_title(),
            description: d_description(),
            base_url: d_base_url(),
            language: d_language(),
            author: AuthorConfig::default(),
            homepage: d_homepage(),
            social: SocialConfig::default(),
        }
    }
}

/// Social media account identifiers.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SocialConfig {
    /// Twitter/X username (without `@`).
    #[serde(default)]
    pub twitter: String,
}

/// Site author details.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AuthorConfig {
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub email: String,
}

/// Content directory and display settings.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ContentConfig {
    #[serde(default = "d_posts_dir")]
    pub posts_dir: String,
    #[serde(default = "d_pages_dir")]
    pub pages_dir: String,
    #[serde(default = "d_media_dir")]
    pub media_dir: String,
    #[serde(default = "d_posts_per_page")]
    pub posts_per_page: i64,
    #[serde(default = "d_date_format")]
    pub date_format: String,
    #[serde(default = "d_summary_length")]
    pub summary_length: i64,
}

impl Default for ContentConfig {
    fn default() -> Self {
        ContentConfig {
            posts_dir: d_posts_dir(),
            pages_dir: d_pages_dir(),
            media_dir: d_media_dir(),
            posts_per_page: d_posts_per_page(),
            date_format: d_date_format(),
            summary_length: d_summary_length(),
        }
    }
}

/// Theme selection settings.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ThemeConfig {
    #[serde(default = "d_theme_name")]
    pub name: String,
    #[serde(default)]
    pub path: String,
}

impl Default for ThemeConfig {
    fn default() -> Self {
        ThemeConfig {
            name: d_theme_name(),
            path: String::new(),
        }
    }
}

/// HTTP server settings.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ServerConfig {
    #[serde(default = "d_port")]
    pub port: i64,
    /// Internal ops/observability listener port; 0 = disabled.
    #[serde(default)]
    pub ops_port: i64,
    /// Deprecated alias for `ops_port`.
    #[serde(default)]
    pub metrics_port: i64,
    /// Remove health endpoints from the public listener.
    #[serde(default)]
    pub private_health: bool,
    #[serde(default = "d_read_timeout", deserialize_with = "dur")]
    pub read_timeout: Duration,
    #[serde(default = "d_write_timeout", deserialize_with = "dur")]
    pub write_timeout: Duration,
    #[serde(default = "d_idle_timeout", deserialize_with = "dur")]
    pub idle_timeout: Duration,
    #[serde(default)]
    pub tls_terminated: bool,
    #[serde(default = "d_hsts_max_age")]
    pub hsts_max_age: i64,
    #[serde(default)]
    pub trusted_proxy_cidrs: Vec<String>,
}

impl Default for ServerConfig {
    fn default() -> Self {
        ServerConfig {
            port: d_port(),
            ops_port: 0,
            metrics_port: 0,
            private_health: false,
            read_timeout: d_read_timeout(),
            write_timeout: d_write_timeout(),
            idle_timeout: d_idle_timeout(),
            tls_terminated: false,
            hsts_max_age: d_hsts_max_age(),
            trusted_proxy_cidrs: Vec::new(),
        }
    }
}

impl ServerConfig {
    /// The resolved ops port: `ops_port`, falling back to the deprecated
    /// `metrics_port` alias; 0 = no dedicated ops listener.
    pub fn effective_ops_port(&self) -> i64 {
        if self.ops_port != 0 {
            self.ops_port
        } else {
            self.metrics_port
        }
    }
}

/// Rendered content cache settings.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CacheConfig {
    #[serde(default = "d_cache_enabled")]
    pub enabled: bool,
    #[serde(default = "d_cache_ttl", deserialize_with = "dur")]
    pub ttl: Duration,
    #[serde(default = "d_cache_max_entries")]
    pub max_entries: i64,
}

impl Default for CacheConfig {
    fn default() -> Self {
        CacheConfig {
            enabled: d_cache_enabled(),
            ttl: d_cache_ttl(),
            max_entries: d_cache_max_entries(),
        }
    }
}

/// Content sync strategy settings.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SyncConfig {
    #[serde(default = "d_strategy")]
    pub strategy: String,
    #[serde(default)]
    pub repo: String,
    #[serde(default = "d_branch")]
    pub branch: String,
    /// git clone/pull depth; default 1.
    #[serde(default = "d_clone_depth")]
    pub clone_depth: i64,
    /// Go duration (e.g. `"5m"`); empty = disabled.
    #[serde(default)]
    pub poll_interval: String,
    /// Limit checkout to these dirs; empty = full checkout.
    #[serde(default)]
    pub sparse_dirs: Vec<String>,
    #[serde(default)]
    pub webhook: WebhookConfig,
}

impl Default for SyncConfig {
    fn default() -> Self {
        SyncConfig {
            strategy: d_strategy(),
            repo: String::new(),
            branch: d_branch(),
            clone_depth: d_clone_depth(),
            poll_interval: String::new(),
            sparse_dirs: Vec::new(),
            webhook: WebhookConfig::default(),
        }
    }
}

/// Webhook receiver settings. The secret is env-only (`yaml:"-"` in Go).
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WebhookConfig {
    #[serde(default = "d_webhook_path")]
    pub path: String,
    /// Never read from YAML; env `BLOGFLOW_WEBHOOK_SECRET` / `_FILE` only.
    #[serde(skip_deserializing, default)]
    pub secret: String,
    #[serde(default = "d_allowed_events")]
    pub allowed_events: Vec<String>,
    #[serde(default)]
    pub allowed_ips: Vec<String>,
    #[serde(default = "d_branch_filter")]
    pub branch_filter: String,
    #[serde(default = "d_rate_limit")]
    pub rate_limit: i64,
    /// Max POST body in bytes; 0 = default (1 MB).
    #[serde(default)]
    pub max_body_size: i64,
}

impl Default for WebhookConfig {
    fn default() -> Self {
        WebhookConfig {
            path: d_webhook_path(),
            secret: String::new(),
            allowed_events: d_allowed_events(),
            allowed_ips: Vec::new(),
            branch_filter: d_branch_filter(),
            rate_limit: d_rate_limit(),
            max_body_size: 0,
        }
    }
}

/// RSS/Atom feed settings.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FeedConfig {
    #[serde(default = "d_feed_enabled")]
    pub enabled: bool,
    #[serde(default = "d_feed_type", rename = "type")]
    pub type_: String,
    #[serde(default = "d_feed_items")]
    pub items: i64,
}

impl Default for FeedConfig {
    fn default() -> Self {
        FeedConfig {
            enabled: d_feed_enabled(),
            type_: d_feed_type(),
            items: d_feed_items(),
        }
    }
}

impl FeedConfig {
    /// The YAML `type` key.
    pub fn feed_type(&self) -> &str {
        &self.type_
    }
}

/// Full-text search settings (validated even when disabled).
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct SearchConfig {
    #[serde(default)]
    pub enabled: bool,
    #[serde(default = "d_max_results")]
    pub max_results: i64,
    #[serde(default = "d_max_query_length")]
    pub max_query_length: i64,
    #[serde(default = "d_min_query_length")]
    pub min_query_length: i64,
    #[serde(default = "d_max_query_terms")]
    pub max_query_terms: i64,
    #[serde(default = "d_excerpt_length")]
    pub excerpt_length: i64,
    #[serde(default = "d_max_docs")]
    pub max_docs: i64,
    #[serde(default = "d_max_tokens")]
    pub max_tokens: i64,
    #[serde(default = "d_max_index_bytes")]
    pub max_index_bytes: i64,
}

impl Default for SearchConfig {
    fn default() -> Self {
        SearchConfig {
            enabled: false,
            max_results: d_max_results(),
            max_query_length: d_max_query_length(),
            min_query_length: d_min_query_length(),
            max_query_terms: d_max_query_terms(),
            excerpt_length: d_excerpt_length(),
            max_docs: d_max_docs(),
            max_tokens: d_max_tokens(),
            max_index_bytes: d_max_index_bytes(),
        }
    }
}

// -- default value helpers (mirror Go `Default()`) ----------------------------

fn d_title() -> String {
    "My Blog".into()
}
fn d_description() -> String {
    "A blog powered by BlogFlow".into()
}
fn d_base_url() -> String {
    "http://localhost:8080".into()
}
fn d_language() -> String {
    "en".into()
}
fn d_homepage() -> String {
    "post_list".into()
}
fn d_posts_dir() -> String {
    "posts".into()
}
fn d_pages_dir() -> String {
    "pages".into()
}
fn d_media_dir() -> String {
    "media".into()
}
fn d_posts_per_page() -> i64 {
    10
}
fn d_date_format() -> String {
    "January 2, 2006".into()
}
fn d_summary_length() -> i64 {
    200
}
fn d_theme_name() -> String {
    "default".into()
}
fn d_port() -> i64 {
    8080
}
fn d_read_timeout() -> Duration {
    Duration::from_secs(5)
}
fn d_write_timeout() -> Duration {
    Duration::from_secs(10)
}
fn d_idle_timeout() -> Duration {
    Duration::from_secs(120)
}
fn d_hsts_max_age() -> i64 {
    63072000
}
fn d_cache_enabled() -> bool {
    true
}
fn d_cache_ttl() -> Duration {
    Duration::from_secs(3600)
}
fn d_cache_max_entries() -> i64 {
    1000
}
fn d_strategy() -> String {
    "watch".into()
}
fn d_branch() -> String {
    "main".into()
}
fn d_clone_depth() -> i64 {
    1
}
fn d_webhook_path() -> String {
    "/api/webhook".into()
}
fn d_allowed_events() -> Vec<String> {
    vec!["push".into()]
}
fn d_branch_filter() -> String {
    "main".into()
}
fn d_rate_limit() -> i64 {
    10
}
fn d_feed_enabled() -> bool {
    true
}
fn d_feed_type() -> String {
    "atom".into()
}
fn d_feed_items() -> i64 {
    20
}
fn d_max_results() -> i64 {
    20
}
fn d_max_query_length() -> i64 {
    128
}
fn d_min_query_length() -> i64 {
    2
}
fn d_max_query_terms() -> i64 {
    32
}
fn d_excerpt_length() -> i64 {
    200
}
fn d_max_docs() -> i64 {
    10000
}
fn d_max_tokens() -> i64 {
    2000000
}
fn d_max_index_bytes() -> i64 {
    67108864
}

/// Deserializes a Go-duration string (`"5s"`) into a [`Duration`].
fn dur<'de, D: Deserializer<'de>>(d: D) -> Result<Duration, D::Error> {
    let s = String::deserialize(d)?;
    parse_go_duration(&s).map_err(serde::de::Error::custom)
}

/// Returns a Config with sensible defaults (Go `Default()`).
pub fn default_config() -> Config {
    Config::default()
}

// -- validation ----------------------------------------------------------------

/// One validation failure.
#[derive(Debug, Clone)]
pub struct FieldError {
    /// Dotted config path.
    pub field: String,
    /// Rendered value (`[REDACTED]` for secrets).
    pub value: String,
    /// Human-readable constraint.
    pub message: String,
}

impl std::fmt::Display for FieldError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}: {}", self.field, self.message)
    }
}

/// Aggregated validation failures.
#[derive(Debug, Clone)]
pub struct ConfigError {
    /// All field errors, in validation order.
    pub errors: Vec<FieldError>,
}

impl std::fmt::Display for ConfigError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let msgs: Vec<String> = self.errors.iter().map(|e| e.to_string()).collect();
        write!(
            f,
            "config validation failed ({} errors): {}",
            self.errors.len(),
            msgs.join("; ")
        )
    }
}

impl std::error::Error for ConfigError {}

/// A YAML file containing a value matching a known secret pattern.
#[derive(Debug, Clone)]
pub struct SecretInYamlError {
    /// Where the pattern was found.
    pub field: String,
    /// Description of the matched pattern.
    pub pattern: String,
}

impl std::fmt::Display for SecretInYamlError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "secret pattern detected in config file: {} (pattern: {}) — use environment variables instead",
            self.field, self.pattern
        )
    }
}

impl std::error::Error for SecretInYamlError {}

fn field(field: &str, value: impl std::fmt::Display, message: &str) -> FieldError {
    FieldError {
        field: field.to_string(),
        value: value.to_string(),
        message: message.to_string(),
    }
}

/// Validates a redacted IP/CIDR entry.
fn validate_cidr_or_ip(s: &str) -> Result<(), FieldError> {
    let s = s.trim();
    if s.is_empty() {
        return Err(field("value", s, "must not be empty"));
    }
    if crate::netutil::parse_cidr(s).is_ok() || crate::netutil::parse_ip(s).is_some() {
        return Ok(());
    }
    Err(field(
        "<internal>",
        format!("{s:?}"),
        &format!("invalid IP or CIDR: {s:?}"),
    ))
}

/// Checks a Config for structural and semantic correctness (Go
/// `Validate`). Collected errors are never partial — the whole config is
/// rejected.
pub fn validate(cfg: &Config) -> Result<(), ConfigError> {
    let mut errs: Vec<FieldError> = Vec::new();

    if cfg.server.port < 1 || cfg.server.port > 65535 {
        errs.push(field(
            "server.port",
            cfg.server.port,
            "must be between 1 and 65535",
        ));
    }

    let ops_port = cfg.server.effective_ops_port();
    let mut ops_field = "server.ops_port";
    if cfg.server.ops_port == 0 && cfg.server.metrics_port != 0 {
        ops_field = "server.metrics_port";
    }
    if ops_port != 0 {
        if !(1..=65535).contains(&ops_port) {
            errs.push(field(ops_field, ops_port, "must be between 1 and 65535"));
        }
        if ops_port == cfg.server.port {
            errs.push(field(
                ops_field,
                ops_port,
                "must be different from server.port",
            ));
        }
    }
    if cfg.server.ops_port != 0
        && cfg.server.metrics_port != 0
        && cfg.server.ops_port != cfg.server.metrics_port
    {
        errs.push(field(
            "server.metrics_port",
            cfg.server.metrics_port,
            "conflicts with server.ops_port; set only one (metrics_port is a deprecated alias for ops_port)",
        ));
    }

    if cfg.server.private_health && ops_port == 0 {
        errs.push(field(
            "server.private_health",
            cfg.server.private_health,
            "requires server.ops_port (or the deprecated server.metrics_port) to be set (health & readiness are moved off the public port)",
        ));
    }

    if cfg.server.read_timeout.is_zero() {
        errs.push(field("server.read_timeout", "", "must be greater than 0"));
    }
    if cfg.server.write_timeout.is_zero() {
        errs.push(field("server.write_timeout", "", "must be greater than 0"));
    }
    if cfg.server.idle_timeout.is_zero() {
        errs.push(field("server.idle_timeout", "", "must be greater than 0"));
    }

    if !crate::netutil::valid_http_url(&cfg.site.base_url) {
        errs.push(field(
            "site.base_url",
            &cfg.site.base_url,
            "must be a valid URL with http or https scheme and a non-empty host",
        ));
    }

    let hp = &cfg.site.homepage;
    if !hp.is_empty() && hp != "post_list" {
        if let Some(slug) = hp.strip_prefix("page:") {
            if slug.is_empty() {
                errs.push(field(
                    "site.homepage",
                    hp,
                    r#"must be "post_list", "page:<slug>", or "static:<path>" with a non-empty value"#,
                ));
            }
        } else if let Some(sp) = hp.strip_prefix("static:") {
            if sp.is_empty() {
                errs.push(field(
                    "site.homepage",
                    hp,
                    "static: requires a non-empty file path",
                ));
            } else if !crate::netutil::valid_fs_path(sp) {
                errs.push(field(
                    "site.homepage",
                    hp,
                    r#"static path must be a clean, relative fs.FS path (no "..", no leading "/")"#,
                ));
            }
        } else {
            errs.push(field(
                "site.homepage",
                hp,
                r#"must be "post_list", "page:<slug>", or "static:<path>" with a non-empty value"#,
            ));
        }
    }

    for (f, value) in [
        ("content.posts_dir", &cfg.content.posts_dir),
        ("content.pages_dir", &cfg.content.pages_dir),
        ("content.media_dir", &cfg.content.media_dir),
    ] {
        if value.starts_with('/') {
            errs.push(field(f, value, "must be a relative path (no leading /)"));
        }
        if value.contains("..") {
            errs.push(field(f, value, "must not contain '..' (path traversal)"));
        }
    }

    if cfg.content.posts_per_page < 1 || cfg.content.posts_per_page > 100 {
        errs.push(field(
            "content.posts_per_page",
            cfg.content.posts_per_page,
            "must be between 1 and 100",
        ));
    }
    if cfg.content.date_format.is_empty() {
        errs.push(field("content.date_format", "", "must not be empty"));
    }
    if cfg.content.summary_length < 50 || cfg.content.summary_length > 1000 {
        errs.push(field(
            "content.summary_length",
            cfg.content.summary_length,
            "must be between 50 and 1000",
        ));
    }

    if !cfg.theme.path.is_empty() {
        if cfg.theme.path.starts_with('/') {
            errs.push(field(
                "theme.path",
                &cfg.theme.path,
                "must be a relative path (no leading /)",
            ));
        }
        if cfg.theme.path.contains("..") {
            errs.push(field(
                "theme.path",
                &cfg.theme.path,
                "must not contain '..' (path traversal)",
            ));
        }
    }

    if cfg.cache.max_entries < 0 || cfg.cache.max_entries > 100000 {
        errs.push(field(
            "cache.max_entries",
            cfg.cache.max_entries,
            "must be between 0 and 100000",
        ));
    }
    if cfg.cache.enabled
        && (cfg.cache.ttl.is_zero() || cfg.cache.ttl > Duration::from_secs(24 * 3600))
    {
        errs.push(field(
            "cache.ttl",
            "",
            "must be > 0 and <= 24h when cache is enabled",
        ));
    }

    if !matches!(
        cfg.sync.strategy.as_str(),
        "watch" | "webhook" | "sidecar" | "poll"
    ) {
        errs.push(field(
            "sync.strategy",
            &cfg.sync.strategy,
            "must be one of: watch, webhook, sidecar, poll",
        ));
    }

    if !cfg.sync.poll_interval.is_empty() {
        match parse_go_duration(&cfg.sync.poll_interval) {
            Err(_) => errs.push(field(
                "sync.poll_interval",
                &cfg.sync.poll_interval,
                r#"must be a valid Go duration (e.g. "5m")"#,
            )),
            Ok(d) if d < Duration::from_secs(30) => errs.push(field(
                "sync.poll_interval",
                &cfg.sync.poll_interval,
                "must be >= 30s to avoid excessive load",
            )),
            Ok(_) => {}
        }
    }
    if cfg.sync.strategy == "poll" && cfg.sync.poll_interval.is_empty() {
        errs.push(field(
            "sync.poll_interval",
            "",
            r#"must be set when strategy is "poll""#,
        ));
    }
    if cfg.sync.clone_depth < 1 {
        errs.push(field(
            "sync.clone_depth",
            cfg.sync.clone_depth,
            "must be >= 1",
        ));
    }

    if cfg.sync.strategy == "webhook" {
        let wh = &cfg.sync.webhook;
        if wh.secret.len() < 32 {
            errs.push(field(
                "sync.webhook.secret",
                "[REDACTED]",
                "must be >= 32 bytes (256 bits)",
            ));
        }
        if wh.allowed_events.is_empty() {
            errs.push(field(
                "sync.webhook.allowed_events",
                "[push]",
                "must not be empty when strategy is webhook",
            ));
        }
        for ev in &wh.allowed_events {
            if !matches!(
                ev.as_str(),
                "push" | "ping" | "pull_request" | "release" | "workflow_dispatch"
            ) {
                errs.push(field(
                    "sync.webhook.allowed_events",
                    ev,
                    "unknown event; allowed: push, ping, pull_request, release, workflow_dispatch",
                ));
            }
        }
        if !wh.path.starts_with('/') {
            errs.push(field("sync.webhook.path", &wh.path, "must start with /"));
        }
        if wh.rate_limit < 1 || wh.rate_limit > 100 {
            errs.push(field(
                "sync.webhook.rate_limit",
                wh.rate_limit,
                "must be between 1 and 100",
            ));
        }
        if wh.max_body_size < 0 || wh.max_body_size > 10 << 20 {
            errs.push(field(
                "sync.webhook.max_body_size",
                wh.max_body_size,
                "must be between 0 (default 1 MB) and 10485760 (10 MB)",
            ));
        }
        for (j, ip) in wh.allowed_ips.iter().enumerate() {
            if let Err(e) = validate_cidr_or_ip(ip) {
                errs.push(FieldError {
                    field: format!("sync.webhook.allowed_ips[{j}]"),
                    value: ip.clone(),
                    message: e.message,
                });
            }
        }
    }

    if cfg.server.hsts_max_age < 0 || cfg.server.hsts_max_age > 63072000 {
        errs.push(field(
            "server.hsts_max_age",
            cfg.server.hsts_max_age,
            "must be between 0 and 63072000 (2 years)",
        ));
    }

    for (i, cidr) in cfg.server.trusted_proxy_cidrs.iter().enumerate() {
        if let Err(e) = validate_cidr_or_ip(cidr) {
            errs.push(FieldError {
                field: format!("server.trusted_proxy_cidrs[{i}]"),
                value: cidr.clone(),
                message: e.message,
            });
        }
    }

    if cfg.feed.enabled {
        if !matches!(cfg.feed.type_.as_str(), "atom" | "rss") {
            errs.push(field(
                "feed.type",
                &cfg.feed.type_,
                "must be one of: atom, rss",
            ));
        }
        if cfg.feed.items < 1 || cfg.feed.items > 100 {
            errs.push(field(
                "feed.items",
                cfg.feed.items,
                "must be between 1 and 100",
            ));
        }
    }

    // Search tunables are validated even when search is disabled.
    if cfg.search.max_results < 1 || cfg.search.max_results > 100 {
        errs.push(field(
            "search.max_results",
            cfg.search.max_results,
            "must be between 1 and 100",
        ));
    }
    if cfg.search.min_query_length < 1 || cfg.search.min_query_length > 16 {
        errs.push(field(
            "search.min_query_length",
            cfg.search.min_query_length,
            "must be between 1 and 16",
        ));
    }
    if cfg.search.max_query_length < 8 || cfg.search.max_query_length > 1024 {
        errs.push(field(
            "search.max_query_length",
            cfg.search.max_query_length,
            "must be between 8 and 1024",
        ));
    }
    if cfg.search.max_query_length < cfg.search.min_query_length {
        errs.push(field(
            "search.max_query_length",
            cfg.search.max_query_length,
            "must be >= search.min_query_length",
        ));
    }
    if cfg.search.max_query_terms < 1 || cfg.search.max_query_terms > 128 {
        errs.push(field(
            "search.max_query_terms",
            cfg.search.max_query_terms,
            "must be between 1 and 128",
        ));
    }
    if cfg.search.excerpt_length < 50 || cfg.search.excerpt_length > 1000 {
        errs.push(field(
            "search.excerpt_length",
            cfg.search.excerpt_length,
            "must be between 50 and 1000",
        ));
    }
    if cfg.search.max_docs < 1 || cfg.search.max_docs > 1000000 {
        errs.push(field(
            "search.max_docs",
            cfg.search.max_docs,
            "must be between 1 and 1000000",
        ));
    }
    if cfg.search.max_tokens < 1 {
        errs.push(field(
            "search.max_tokens",
            cfg.search.max_tokens,
            "must be >= 1",
        ));
    }
    if cfg.search.max_index_bytes < 1 << 20 {
        errs.push(field(
            "search.max_index_bytes",
            cfg.search.max_index_bytes,
            "must be >= 1048576 (1 MiB)",
        ));
    }

    if errs.is_empty() {
        Ok(())
    } else {
        Err(ConfigError { errors: errs })
    }
}
