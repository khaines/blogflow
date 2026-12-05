//! Three-layer config merge tests (port of the Go
//! `internal/config` layering suite): `BLOGFLOW_*` env over `site.yaml`
//! over embedded defaults, with strict unknown-key rejection and inline
//! secret rejection.

use std::collections::BTreeMap;
use std::sync::Arc;

use blogflow_config::{default_config, Loader};
use blogflow_overlayfs::{Fs, MemFs, OverlayFs};

static ENV_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

struct EnvVar(String, Option<String>);

impl EnvVar {
    fn set(key: &str, val: &str) -> EnvVar {
        let _guard = ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let prev = std::env::var(key).ok();
        std::env::set_var(key, val);
        EnvVar(key.to_string(), prev)
    }
}

impl Drop for EnvVar {
    fn drop(&mut self) {
        let _guard = ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        match &self.1 {
            Some(prev) => std::env::set_var(&self.0, prev),
            None => std::env::remove_var(&self.0),
        }
    }
}

fn memfs(files: &[(&str, &str)]) -> Arc<dyn Fs> {
    let mut map = BTreeMap::new();
    for (name, src) in files {
        map.insert((*name).to_string(), src.as_bytes().to_vec());
    }
    Arc::new(MemFs::new(map))
}

/// env overrides win over site yaml which wins over embedded defaults
/// The three-layer config merge yields embedded defaults under
/// `site.yaml` under `BLOGFLOW_*` env values.
#[test]
fn env_overrides_win_over_site_yaml_which_wins_over_embedded_defaults() {
    let defaults = memfs(&[(
        "site.yaml",
        "site:\n  title: \"From Defaults\"\nserver:\n  port: 8081\n",
    )]);
    let config = memfs(&[(
        "site.yaml",
        "site:\n  title: \"From Site Yaml\"\nserver:\n  port: 9090\n",
    )]);
    // config → defaults overlay: the config layer's site.yaml wins.
    let overlay = OverlayFs::new(vec![config, defaults]).with_layer_names(&["config", "defaults"]);
    let loader = Loader::new(Arc::new(overlay));

    // No env: site.yaml layer wins over embedded defaults; keys absent
    // from site.yaml keep the code-level defaults.
    let cfg = loader.load().unwrap();
    assert_eq!(cfg.site.title, "From Site Yaml");
    assert_eq!(cfg.server.port, 9090);
    // Untouched by any layer: code default.
    assert_eq!(cfg.content.date_format, "January 2, 2006");

    // Env beats both YAML layers.
    let env = EnvVar::set("BLOGFLOW_SITE_TITLE", "From Env");
    let env2 = EnvVar::set("BLOGFLOW_SERVER_PORT", "7070");
    let cfg = loader.load().unwrap();
    assert_eq!(cfg.site.title, "From Env");
    assert_eq!(cfg.server.port, 7070);
    drop(env);
    drop(env2);

    // Without env the YAML layer still wins.
    let cfg = loader.load().unwrap();
    assert_eq!(cfg.site.title, "From Site Yaml");
}

/// unknown yaml keys are rejected
/// An unknown YAML key is rejected rather than ignored.
#[test]
fn unknown_yaml_keys_are_rejected() {
    let fs = memfs(&[("site.yaml", "site:\n  titel: \"typo\"\n")]);
    let loader = Loader::new(fs);
    let err = loader.load().unwrap_err();
    let msg = err.to_string();
    assert!(msg.contains("parsing site.yaml"), "{msg}");
    assert!(
        msg.contains("titel") || msg.contains("unknown field"),
        "{msg}"
    );
}

/// inline secret patterns in config are rejected
/// A config file containing an inline secret pattern or a
/// `${BLOGFLOW_*}` reference fails to load.
#[test]
fn inline_secret_patterns_in_config_are_rejected() {
    // GitHub-PAT-shaped token.
    let fs = memfs(&[(
        "site.yaml",
        "sync:\n  repo: \"https://ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa@example.com/repo\"\n",
    )]);
    let err = Loader::new(fs).load().unwrap_err();
    assert!(
        err.to_string().contains("secret pattern detected"),
        "{}",
        err
    );

    // ${BLOGFLOW_*} placeholder reference.
    let fs = memfs(&[(
        "site.yaml",
        "site:\n  base_url: ${BLOGFLOW_SITE_BASE_URL}\n",
    )]);
    let err = Loader::new(fs).load().unwrap_err();
    assert!(err.to_string().contains("secret pattern detected"), "{err}");

    // Sensitive key with an inline value.
    let fs = memfs(&[("site.yaml", "deploy:\n  password: hunter2\n")]);
    let err = Loader::new(fs).load().unwrap_err();
    assert!(
        err.to_string().contains("secret pattern detected"),
        "unknown-key or secret rejection expected, got {err}"
    );

    // A clean config still loads.
    let fs = memfs(&[("site.yaml", "site:\n  title: clean\n")]);
    assert!(Loader::new(fs).load().is_ok());
}

/// Sanity: the code-level defaults match the Go `Default()` snapshot the
/// other layers merge into.
#[test]
fn defaults_snapshot() {
    let cfg = default_config();
    assert_eq!(cfg.site.title, "My Blog");
    assert_eq!(cfg.server.port, 8080);
    assert_eq!(cfg.sync.webhook.path, "/api/webhook");
    assert_eq!(cfg.feed.items, 20);
}
