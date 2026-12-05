//! Config loader: reads `site.yaml` through the overlay FS, applies env
//! overrides, validates and stores atomically (port of
//! `internal/config/loader.go`'s `Loader`).

use std::sync::{Arc, Mutex, RwLock};

use blogflow_overlayfs::{Fs, FsError};

use crate::config::{
    default_config, validate, Config, ConfigError, SecretInYamlError, MAX_CONFIG_FILE_SIZE,
};
use crate::env::apply_env_overrides;
use crate::secrets::{scan_for_anchors_aliases, scan_for_secrets};

/// Any failure while loading configuration.
#[derive(Debug)]
pub enum LoadError {
    /// Reading `site.yaml` failed.
    Read(FsError),
    /// The file exceeded the 1 MB cap.
    TooLarge(usize),
    /// A secret pattern was detected in the raw bytes.
    Secret(SecretInYamlError),
    /// A YAML anchor/alias was detected.
    Anchor(String),
    /// YAML parsing (or unknown-key rejection) failed.
    Parse(String),
    /// An env override failed to parse.
    Env(String),
    /// Validation failed.
    Validation(ConfigError),
}

impl std::fmt::Display for LoadError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            LoadError::Read(e) => write!(f, "reading site.yaml: {e}"),
            LoadError::TooLarge(n) => {
                write!(f, "config file exceeded 1 MB limit (actual: {n} bytes)")
            }
            LoadError::Secret(e) => write!(f, "{e}"),
            LoadError::Anchor(m) => write!(f, "{m}"),
            LoadError::Parse(m) => write!(f, "parsing site.yaml: {m}"),
            LoadError::Env(m) => write!(f, "applying environment overrides: {m}"),
            LoadError::Validation(e) => write!(f, "{e}"),
        }
    }
}

impl std::error::Error for LoadError {}

type Callback = Arc<dyn Fn(&Config) + Send + Sync>;

/// Loads, validates and manages configuration.
pub struct Loader {
    config_fs: Arc<dyn Fs>,
    current: RwLock<Arc<Config>>,
    reload_lock: Mutex<()>,
    callbacks: Mutex<Vec<Callback>>,
}

impl Loader {
    /// Creates a config loader backed by the given FS (a 2-layer overlay
    /// of config + defaults, or a single defaults FS). Defaults are stored
    /// eagerly so [`Loader::get`] is never empty.
    pub fn new(config_fs: Arc<dyn Fs>) -> Loader {
        Loader {
            config_fs,
            current: RwLock::new(Arc::new(default_config())),
            reload_lock: Mutex::new(()),
            callbacks: Mutex::new(Vec::new()),
        }
    }

    /// The current immutable Config. Safe for concurrent use.
    pub fn get(&self) -> Arc<Config> {
        self.current.read().expect("config poisoned").clone()
    }

    /// Reads `site.yaml` through the FS, applies env overrides, validates
    /// the result, and stores it atomically.
    pub fn load(&self) -> Result<Config, LoadError> {
        let mut cfg = default_config();

        match self.config_fs.open("site.yaml") {
            Err(e) if e.is_not_exist() => {}
            Err(e) => return Err(LoadError::Read(e)),
            Ok(handle) => {
                let data = handle.read_all().map_err(LoadError::Read)?;
                if data.len() > MAX_CONFIG_FILE_SIZE {
                    return Err(LoadError::TooLarge(data.len()));
                }
                scan_for_secrets(&data).map_err(LoadError::Secret)?;
                scan_for_anchors_aliases(&data).map_err(LoadError::Anchor)?;
                if !data.iter().all(|b| b.is_ascii_whitespace()) {
                    let text = String::from_utf8_lossy(&data).into_owned();
                    cfg = serde_yaml::from_str::<Config>(&text)
                        .map_err(|e| LoadError::Parse(clean_yaml_error(&e)))?;
                }
            }
        }

        let _applied = apply_env_overrides(&mut cfg).map_err(|e| LoadError::Env(e.message))?;

        validate(&cfg).map_err(LoadError::Validation)?;

        *self.current.write().expect("config poisoned") = Arc::new(cfg.clone());
        Ok(cfg)
    }

    /// Re-reads and re-validates; on success fires all registered
    /// `OnChange` callbacks. On failure the previous config is preserved
    /// and the error is returned.
    pub fn reload(&self) -> Result<Config, LoadError> {
        let _guard = self.reload_lock.lock().unwrap_or_else(|e| e.into_inner());
        let cfg = self.load()?;
        let callbacks = self
            .callbacks
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .clone();
        for cb in callbacks {
            cb(&cfg);
        }
        Ok(cfg)
    }

    /// Registers a callback invoked after every successful `reload`.
    pub fn on_change(&self, f: impl Fn(&Config) + Send + Sync + 'static) {
        self.callbacks
            .lock()
            .unwrap_or_else(|e| e.into_inner())
            .push(Arc::new(f));
    }
}

/// serde_yaml nests errors; lift the useful line of the message.
fn clean_yaml_error(e: &serde_yaml::Error) -> String {
    e.to_string()
}
