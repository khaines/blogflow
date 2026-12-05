//! Integration tests for the `_FILE` secret-loading convention.
//!
//! Env vars are process-global, so every env-mutating test uses a unique
//! var name and runs under a single mutex.

use blogflow_envfile::{read_env_or_file, Warning};
use std::os::unix::fs::PermissionsExt;
use std::path::PathBuf;
use std::sync::Mutex;

static ENV_LOCK: Mutex<()> = Mutex::new(());

struct EnvVar(String, Option<String>);

impl EnvVar {
    /// Sets the var under the global lock, restoring the previous value on
    /// drop (mirrors Go's `t.Setenv`).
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

fn temp_dir(name: &str) -> PathBuf {
    let dir = std::env::temp_dir().join(format!(
        "blogflow-envfile-integration-{}-{}",
        name,
        std::process::id()
    ));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).unwrap();
    dir
}

const MAX_SECRET_SIZE: u64 = 1 << 20;

/// file env var wins over inline value and invalid files are refused
#[test]
fn file_env_var_wins_over_inline_value_and_invalid_files_are_refused() {
    // --- 1. FOO_FILE wins over FOO with a warning emitted.
    let dir = temp_dir("wins");
    let secret = dir.join("secret.txt");
    std::fs::write(&secret, "from-file").unwrap();

    let _foo = EnvVar::set("IT_A_FOO", "from-env");
    let _foo_file = EnvVar::set("IT_A_FOO_FILE", secret.to_str().unwrap());

    let res = read_env_or_file("IT_A_FOO").unwrap();
    assert_eq!(
        res.value.as_deref(),
        Some("from-file"),
        "_FILE should take precedence"
    );
    assert!(
        res.warnings
            .iter()
            .any(|w| matches!(w, Warning::BothSet { key, file_key }
                if key == "IT_A_FOO" && file_key == "IT_A_FOO_FILE")),
        "expected a both-set warning, got {:?}",
        res.warnings
    );

    // --- 2. Non-regular file (directory) is refused.
    let _dir_plain = EnvVar::set("IT_B_FOO", "");
    let _dir_file = EnvVar::set("IT_B_FOO_FILE", dir.to_str().unwrap());

    let err = read_env_or_file("IT_B_FOO").unwrap_err();
    assert!(
        err.to_string().contains("not a regular file"),
        "directory should be refused, got: {}",
        err
    );

    // --- 3. Oversized file (> 1 MiB) is refused.
    let huge = dir.join("huge.txt");
    std::fs::write(&huge, vec![0u8; MAX_SECRET_SIZE as usize + 1]).unwrap();

    let _big_plain = EnvVar::set("IT_C_FOO", "");
    let _big_file = EnvVar::set("IT_C_FOO_FILE", huge.to_str().unwrap());

    let err = read_env_or_file("IT_C_FOO").unwrap_err();
    assert!(
        err.to_string().contains("file too large"),
        "oversized file should be refused, got: {}",
        err
    );

    // --- 4. World-readable secret file is warned about (but still loaded).
    let loose = dir.join("loose.txt");
    std::fs::write(&loose, "sloppy").unwrap();
    std::fs::set_permissions(&loose, PermissionsExt::from_mode(0o644)).unwrap();

    let _loose_plain = EnvVar::set("IT_D_FOO", "");
    let _loose_file = EnvVar::set("IT_D_FOO_FILE", loose.to_str().unwrap());

    let res = read_env_or_file("IT_D_FOO").unwrap();
    assert_eq!(res.value.as_deref(), Some("sloppy"));
    assert!(
        res.warnings
            .iter()
            .any(|w| matches!(w, Warning::WorldReadable { mode, .. } if mode == "0644")),
        "expected a world-readable warning, got {:?}",
        res.warnings
    );

    let _ = std::fs::remove_dir_all(&dir);
}
