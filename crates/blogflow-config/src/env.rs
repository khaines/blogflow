//! `BLOGFLOW_*` environment overrides (port of `applyEnvOverrides` and
//! `envMap` in `internal/config/loader.go`), including the `_FILE`
//! secret convention via blogflow-envfile.

use blogflow_envfile;

use crate::config::Config;
use crate::goduration::parse_go_duration;

/// The env vars whose values are secrets (redacted in logs; loaded via
/// the `_FILE` convention).
pub const SECRET_ENV_VARS: &[&str] = &["BLOGFLOW_WEBHOOK_SECRET"];

/// Non-secret env vars that must parse as bool/int/duration; the rest are
/// plain strings. `(name, kind)` where kind indexes [`EnvKind`].
pub const ENV_VARS: &[(&str, EnvKind)] = &[
    ("BLOGFLOW_SITE_TITLE", EnvKind::String),
    ("BLOGFLOW_SITE_DESCRIPTION", EnvKind::String),
    ("BLOGFLOW_SITE_BASE_URL", EnvKind::String),
    ("BLOGFLOW_SITE_HOMEPAGE", EnvKind::String),
    ("BLOGFLOW_SERVER_PORT", EnvKind::Int),
    ("BLOGFLOW_SERVER_READ_TIMEOUT", EnvKind::Duration),
    ("BLOGFLOW_SERVER_WRITE_TIMEOUT", EnvKind::Duration),
    ("BLOGFLOW_SERVER_IDLE_TIMEOUT", EnvKind::Duration),
    ("BLOGFLOW_SERVER_TLS_TERMINATED", EnvKind::Bool),
    ("BLOGFLOW_SERVER_HSTS_MAX_AGE", EnvKind::Int),
    ("BLOGFLOW_SERVER_OPS_PORT", EnvKind::Int),
    ("BLOGFLOW_SERVER_METRICS_PORT", EnvKind::Int),
    ("BLOGFLOW_SERVER_PRIVATE_HEALTH", EnvKind::Bool),
    ("BLOGFLOW_CACHE_ENABLED", EnvKind::Bool),
    ("BLOGFLOW_SYNC_STRATEGY", EnvKind::String),
    ("BLOGFLOW_SYNC_REPO", EnvKind::String),
    ("BLOGFLOW_SYNC_BRANCH", EnvKind::String),
    ("BLOGFLOW_SYNC_POLL_INTERVAL", EnvKind::String),
    ("BLOGFLOW_SYNC_SPARSE_DIRS", EnvKind::StringList),
    ("BLOGFLOW_SYNC_CLONE_DEPTH", EnvKind::Int),
    ("BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT", EnvKind::Int),
    ("BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS", EnvKind::StringList),
    ("BLOGFLOW_FEED_TYPE", EnvKind::String),
    ("BLOGFLOW_CONTENT_POSTS_DIR", EnvKind::String),
    ("BLOGFLOW_CONTENT_PAGES_DIR", EnvKind::String),
];

/// How an env var value is interpreted.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EnvKind {
    /// Verbatim string.
    String,
    /// `strconv.Atoi`.
    Int,
    /// `strconv.ParseBool`.
    Bool,
    /// `time.ParseDuration`.
    Duration,
    /// Comma-split, trimmed, empties dropped.
    StringList,
}

/// Parse failures surface as this error message (Go wraps the strconv /
/// ParseDuration error).
#[derive(Debug)]
pub struct EnvError {
    /// Human-readable cause.
    pub message: String,
}

impl std::fmt::Display for EnvError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.message)
    }
}

impl std::error::Error for EnvError {}

/// Applies env overrides onto `cfg`, returning the sorted list of applied
/// (non-redacted) var names. Secret vars are resolved through
/// [`blogflow_envfile::read_env_or_file`] and never listed in redacted
/// form here (the caller redacts).
pub fn apply_env_overrides(cfg: &mut Config) -> Result<Vec<String>, EnvError> {
    let mut applied = Vec::new();

    // Secret env vars first (envfile resolution, `_FILE` wins with a
    // warning).
    for name in SECRET_ENV_VARS {
        match blogflow_envfile::read_env_or_file(name) {
            Ok(res) => {
                if let Some(v) = res.value {
                    cfg.sync.webhook.secret = v;
                    applied.push((*name).to_string());
                }
            }
            Err(e) => {
                return Err(EnvError { message: format!("applying environment overrides: {e}") });
            }
        }
    }

    for (name, kind) in ENV_VARS {
        let v = match std::env::var(name) {
            Ok(v) => v,
            Err(_) => continue,
        };
        match kind {
            EnvKind::String => match *name {
                "BLOGFLOW_SITE_TITLE" => cfg.site.title = v,
                "BLOGFLOW_SITE_DESCRIPTION" => cfg.site.description = v,
                "BLOGFLOW_SITE_BASE_URL" => cfg.site.base_url = v,
                "BLOGFLOW_SITE_HOMEPAGE" => cfg.site.homepage = v,
                "BLOGFLOW_SYNC_STRATEGY" => cfg.sync.strategy = v,
                "BLOGFLOW_SYNC_REPO" => cfg.sync.repo = v,
                "BLOGFLOW_SYNC_BRANCH" => cfg.sync.branch = v,
                "BLOGFLOW_SYNC_POLL_INTERVAL" => cfg.sync.poll_interval = v,
                "BLOGFLOW_FEED_TYPE" => cfg.feed.type_ = v,
                "BLOGFLOW_CONTENT_POSTS_DIR" => cfg.content.posts_dir = v,
                "BLOGFLOW_CONTENT_PAGES_DIR" => cfg.content.pages_dir = v,
                _ => unreachable!(),
            },
            EnvKind::Int => {
                let n: i64 = v
                    .trim()
                    .parse()
                    .map_err(|_| EnvError {
                        message: format!("cannot parse env var {name} as int"),
                    })?;
                match *name {
                    "BLOGFLOW_SERVER_PORT" => cfg.server.port = n,
                    "BLOGFLOW_SERVER_HSTS_MAX_AGE" => cfg.server.hsts_max_age = n,
                    "BLOGFLOW_SERVER_OPS_PORT" => cfg.server.ops_port = n,
                    "BLOGFLOW_SERVER_METRICS_PORT" => cfg.server.metrics_port = n,
                    "BLOGFLOW_SYNC_CLONE_DEPTH" => cfg.sync.clone_depth = n,
                    "BLOGFLOW_SYNC_WEBHOOK_RATE_LIMIT" => cfg.sync.webhook.rate_limit = n,
                    _ => unreachable!(),
                }
            }
            EnvKind::Bool => {
                let b = parse_go_bool(&v).ok_or_else(|| EnvError {
                    message: format!("cannot parse env var {name} as bool"),
                })?;
                match *name {
                    "BLOGFLOW_SERVER_TLS_TERMINATED" => cfg.server.tls_terminated = b,
                    "BLOGFLOW_SERVER_PRIVATE_HEALTH" => cfg.server.private_health = b,
                    "BLOGFLOW_CACHE_ENABLED" => cfg.cache.enabled = b,
                    _ => unreachable!(),
                }
            }
            EnvKind::Duration => {
                let d = parse_go_duration(&v).map_err(|_| EnvError {
                    message: format!("cannot parse env var {name} as duration"),
                })?;
                match *name {
                    "BLOGFLOW_SERVER_READ_TIMEOUT" => cfg.server.read_timeout = d,
                    "BLOGFLOW_SERVER_WRITE_TIMEOUT" => cfg.server.write_timeout = d,
                    "BLOGFLOW_SERVER_IDLE_TIMEOUT" => cfg.server.idle_timeout = d,
                    _ => unreachable!(),
                }
            }
            EnvKind::StringList => {
                let items: Vec<String> = if v.is_empty() {
                    Vec::new()
                } else {
                    v.split(',')
                        .map(str::trim)
                        .filter(|s| !s.is_empty())
                        .map(str::to_string)
                        .collect()
                };
                match *name {
                    "BLOGFLOW_SYNC_SPARSE_DIRS" => cfg.sync.sparse_dirs = items,
                    "BLOGFLOW_SYNC_WEBHOOK_ALLOWED_IPS" => {
                        cfg.sync.webhook.allowed_ips = items
                    }
                    _ => unreachable!(),
                }
            }
        }
        applied.push((*name).to_string());
    }

    applied.sort();
    Ok(applied)
}

/// `strconv.ParseBool` semantics: 1, t, T, TRUE, true, True, 0, f, F,
/// FALSE, false, False.
pub fn parse_go_bool(v: &str) -> Option<bool> {
    match v {
        "1" | "t" | "T" | "true" | "TRUE" | "True" => Some(true),
        "0" | "f" | "F" | "false" | "FALSE" | "False" => Some(false),
        _ => None,
    }
}