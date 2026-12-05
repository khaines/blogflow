//! blogflow-config: port of the Go `internal/config` package.
//!
//! Loads `site.yaml` through a config → embedded-defaults overlay FS,
//! applies `BLOGFLOW_*` env overrides (with the `_FILE` secret convention
//! via blogflow-envfile), validates ranges, and stores the result
//! atomically. Strict unknown-key rejection mirrors Go's
//! `yaml.Decoder.KnownFields(true)`; webhook secrets are env-only.

pub mod config;
pub mod env;
mod goduration;
pub mod loader;
mod netutil;
mod secrets;

pub use config::{
    default_config, validate, CacheConfig, Config, ConfigError, ContentConfig, FeedConfig,
    FieldError, SearchConfig, SecretInYamlError, ServerConfig, SiteConfig, SyncConfig, ThemeConfig,
    WebhookConfig, MAX_CONFIG_FILE_SIZE,
};
pub use env::{apply_env_overrides, parse_go_bool, EnvError};
pub use goduration::parse_go_duration;
pub use loader::{LoadError, Loader};
