//! blogflow-envfile: port of the Go `internal/envfile` package.
//!
//! Supports the Docker/K8s `_FILE` suffix convention for secrets. When
//! `FOO_FILE=/path/to/secret` is set, the value is read from the file
//! instead of the `FOO` env var. This keeps secrets out of `/proc/pid/environ`.
//!
//! The Go implementation logged warnings through `*slog.Logger`; this port
//! instead returns the warnings alongside the resolved value so callers can
//! log them (and tests can assert on them) without a logger dependency.

use std::fmt;
use std::fs::File;
use std::io::{self, Read};
use std::os::unix::fs::{FileTypeExt, MetadataExt};

/// Caps secret file reads at 1 MiB to prevent OOM from misconfigured paths
/// (e.g. pointing at a device or huge file). Mirrors Go's `maxSecretSize`.
const MAX_SECRET_SIZE: u64 = 1 << 20;

/// A non-fatal condition encountered while resolving an env var.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Warning {
    /// Both the plain var and the `_FILE` variant were set; `_FILE` won.
    BothSet {
        /// The plain env var key.
        key: String,
        /// The `_FILE`-suffixed env var key.
        file_key: String,
    },
    /// The secret file's permission bits are world-readable.
    WorldReadable {
        /// Path of the secret file.
        path: String,
        /// Octal permission bits, e.g. `0644`.
        mode: String,
    },
}

impl Warning {
    /// The human-readable warning message (matches the Go log messages).
    pub fn message(&self) -> &'static str {
        match self {
            Warning::BothSet { .. } => "both env var and _FILE variant set; using _FILE",
            Warning::WorldReadable { .. } => "secret file is world-readable; consider chmod 0600",
        }
    }
}

/// The result of resolving an env var via [`read_env_or_file`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Resolution {
    /// The resolved value, or `None` when neither the plain nor the `_FILE`
    /// variant was set to a non-empty value (Go's `ok == false`).
    pub value: Option<String>,
    /// Any warnings produced while resolving (both-variant and
    /// world-readable warnings).
    pub warnings: Vec<Warning>,
}

/// Errors from reading a secret file. Messages mirror the Go package:
/// open/stat/read failures are reported as `reading KEY="path": <cause>`.
#[derive(Debug)]
pub enum Error {
    /// The `_FILE` path could not be opened.
    Open {
        /// The `_FILE`-suffixed env var key.
        file_key: String,
        /// The path from the env var.
        path: String,
        /// The underlying OS error.
        source: io::Error,
    },
    /// The opened path's metadata could not be read.
    Stat {
        /// The `_FILE`-suffixed env var key.
        file_key: String,
        /// The path from the env var.
        path: String,
        /// The underlying OS error.
        source: io::Error,
    },
    /// The opened path is not a regular file.
    NotRegular {
        /// The `_FILE`-suffixed env var key.
        file_key: String,
        /// The path from the env var.
        path: String,
        /// Go-style file mode type character (`d`, `p`, `s`, or `?`).
        mode: String,
    },
    /// The file's reported size exceeds the limit (checked before reading).
    TooLarge {
        /// The `_FILE`-suffixed env var key.
        file_key: String,
        /// The path from the env var.
        path: String,
        /// Bytes reported by the file metadata.
        size: u64,
        /// The maximum allowed size in bytes.
        max: u64,
    },
    /// The file grew beyond the limit while being read.
    TooLargeRead {
        /// The `_FILE`-suffixed env var key.
        file_key: String,
        /// The path from the env var.
        path: String,
        /// Bytes actually read.
        size: u64,
        /// The maximum allowed size in bytes.
        max: u64,
    },
    /// Reading the file failed mid-stream.
    Read {
        /// The `_FILE`-suffixed env var key.
        file_key: String,
        /// The path from the env var.
        path: String,
        /// The underlying OS error.
        source: io::Error,
    },
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Open {
                file_key,
                path,
                source,
            } => write!(f, "reading {}={:?}: {}", file_key, path, source),
            Error::Stat {
                file_key,
                path,
                source,
            } => write!(f, "reading {}={:?}: {}", file_key, path, source),
            Error::NotRegular {
                file_key,
                path,
                mode,
            } => {
                write!(
                    f,
                    "reading {}={:?}: not a regular file (mode: {})",
                    file_key, path, mode
                )
            }
            Error::TooLarge {
                file_key,
                path,
                size,
                max,
            } => {
                write!(
                    f,
                    "reading {}={:?}: file too large ({} bytes, max {})",
                    file_key, path, size, max
                )
            }
            Error::TooLargeRead {
                file_key,
                path,
                size,
                max,
            } => {
                write!(
                    f,
                    "reading {}={:?}: file too large (read {} bytes, max {})",
                    file_key, path, size, max
                )
            }
            Error::Read {
                file_key,
                path,
                source,
            } => write!(f, "reading {}={:?}: {}", file_key, path, source),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Error::Open { source, .. } => Some(source),
            Error::Stat { source, .. } => Some(source),
            Error::Read { source, .. } => Some(source),
            _ => None,
        }
    }
}

/// Returns the value for the given env var key, supporting the `_FILE`
/// suffix convention (port of Go's `ReadEnvOrFile`):
///
/// 1. If `key + "_FILE"` is set to a non-empty path, read that file and
///    return its trimmed contents.
/// 2. Otherwise, fall back to the plain `key` env var.
/// 3. If both are set, `_FILE` wins and a [`Warning::BothSet`] is recorded.
///
/// The opened file must be a regular file and at most 1 MiB; a
/// world-readable secret file produces a [`Warning::WorldReadable`].
/// Returns `Resolution { value: None, .. }` if neither var is set to a
/// non-empty value.
pub fn read_env_or_file(key: &str) -> Result<Resolution, Error> {
    let file_key = format!("{}_FILE", key);
    let file_path = std::env::var(&file_key).ok().filter(|p| !p.is_empty());
    let plain_val = std::env::var(key).ok().filter(|v| !v.is_empty());

    let mut warnings = Vec::new();

    if let Some(path) = file_path {
        if plain_val.is_some() {
            warnings.push(Warning::BothSet {
                key: key.to_string(),
                file_key: file_key.clone(),
            });
        }
        let val = read_secret_file(&path, &file_key, &mut warnings)?;
        return Ok(Resolution {
            value: Some(val.trim().to_string()),
            warnings,
        });
    }

    if let Some(val) = plain_val {
        return Ok(Resolution {
            value: Some(val),
            warnings,
        });
    }

    Ok(Resolution {
        value: None,
        warnings,
    })
}

/// Opens `path`, validates it is a regular file within the size limit,
/// records a warning on overly permissive permissions, and returns the
/// contents. Uses `fstat` on the opened file (via [`File::metadata`]) to
/// avoid TOCTOU races.
fn read_secret_file(
    path: &str,
    file_key: &str,
    warnings: &mut Vec<Warning>,
) -> Result<String, Error> {
    // Path is operator-controlled via the env var; opening it is the whole point.
    let mut f = File::open(path).map_err(|e| Error::Open {
        file_key: file_key.to_string(),
        path: path.to_string(),
        source: e,
    })?;

    let meta = f.metadata().map_err(|e| Error::Stat {
        file_key: file_key.to_string(),
        path: path.to_string(),
        source: e,
    })?;

    if !meta.is_file() {
        return Err(Error::NotRegular {
            file_key: file_key.to_string(),
            path: path.to_string(),
            mode: mode_type_char(&meta).to_string(),
        });
    }

    let perm = meta.mode() & 0o777;
    if perm & 0o004 != 0 {
        warnings.push(Warning::WorldReadable {
            path: path.to_string(),
            mode: format!("{:04o}", perm),
        });
    }

    if meta.size() > MAX_SECRET_SIZE {
        return Err(Error::TooLarge {
            file_key: file_key.to_string(),
            path: path.to_string(),
            size: meta.size(),
            max: MAX_SECRET_SIZE,
        });
    }

    let mut data = Vec::new();
    f.by_ref()
        .take(MAX_SECRET_SIZE + 1)
        .read_to_end(&mut data)
        .map_err(|e| Error::Read {
            file_key: file_key.to_string(),
            path: path.to_string(),
            source: e,
        })?;

    if data.len() as u64 > MAX_SECRET_SIZE {
        return Err(Error::TooLargeRead {
            file_key: file_key.to_string(),
            path: path.to_string(),
            size: data.len() as u64,
            max: MAX_SECRET_SIZE,
        });
    }

    Ok(String::from_utf8_lossy(&data).into_owned())
}

/// Returns the Go `fs.FileMode.Type()` character for the metadata: `d` for
/// directories, `p` for FIFOs, `s` for sockets, `?` for anything else
/// non-regular.
fn mode_type_char(meta: &std::fs::Metadata) -> char {
    let ft = meta.file_type();
    if ft.is_dir() {
        'd'
    } else if ft.is_fifo() {
        'p'
    } else if ft.is_socket() {
        's'
    } else {
        '?'
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::{Path, PathBuf};
    use std::sync::Mutex;

    // std::env::set_var is process-global; serialize every test that touches
    // the environment.
    static ENV_LOCK: Mutex<()> = Mutex::new(());

    struct EnvVar(String, Option<String>);

    impl EnvVar {
        /// Sets the var under the global lock, restoring the previous value
        /// on drop (mirrors Go's `t.Setenv`).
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
            "blogflow-envfile-test-{}-{}",
            name,
            std::process::id()
        ));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    /// Writes a secret file with 0600 permissions, like Go's
    /// `os.WriteFile(path, data, 0o600)` (Rust's `fs::write` defaults to umask,
    /// i.e. 0644, which would trip the world-readable warning).
    fn write_secret(path: &Path, contents: &[u8]) {
        use std::os::unix::fs::PermissionsExt;
        std::fs::write(path, contents).unwrap();
        std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o600)).unwrap();
    }

    #[test]
    fn file_exists() {
        let dir = temp_dir("file-exists");
        let secret = dir.join("secret.txt");
        write_secret(&secret, b"  file-secret-value\n");

        let _plain = EnvVar::set("T1_TEST_SECRET", "");
        let _file = EnvVar::set("T1_TEST_SECRET_FILE", secret.to_str().unwrap());

        let res = read_env_or_file("T1_TEST_SECRET").unwrap();
        assert_eq!(res.value.as_deref(), Some("file-secret-value"));
        assert!(res.warnings.is_empty());
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn file_missing_falls_back_to_env() {
        let _plain = EnvVar::set("T2_TEST_SECRET", "env-value");
        let _file = EnvVar::set("T2_TEST_SECRET_FILE", "");

        let res = read_env_or_file("T2_TEST_SECRET").unwrap();
        assert_eq!(res.value.as_deref(), Some("env-value"));
    }

    #[test]
    fn both_set_file_wins_warning() {
        let dir = temp_dir("both-set");
        let secret = dir.join("secret.txt");
        write_secret(&secret, b"from-file");

        let _plain = EnvVar::set("T3_TEST_SECRET", "from-env");
        let _file = EnvVar::set("T3_TEST_SECRET_FILE", secret.to_str().unwrap());

        let res = read_env_or_file("T3_TEST_SECRET").unwrap();
        assert_eq!(res.value.as_deref(), Some("from-file")); // file should take precedence
        assert!(
            res.warnings
                .iter()
                .any(|w| matches!(w, Warning::BothSet { key, file_key }
                if key == "T3_TEST_SECRET" && file_key == "T3_TEST_SECRET_FILE")),
            "expected both-set warning, got {:?}",
            res.warnings
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn neither_set() {
        let _plain = EnvVar::set("T4_TEST_SECRET", "");
        let _file = EnvVar::set("T4_TEST_SECRET_FILE", "");

        let res = read_env_or_file("T4_TEST_SECRET").unwrap();
        assert!(res.value.is_none());
    }

    #[test]
    fn file_not_readable() {
        let _plain = EnvVar::set("T5_TEST_SECRET", "");
        let _file = EnvVar::set("T5_TEST_SECRET_FILE", "/nonexistent/path/secret.txt");

        let err = read_env_or_file("T5_TEST_SECRET").unwrap_err();
        assert!(
            err.to_string().contains("T5_TEST_SECRET_FILE"),
            "error should mention the env var, got: {}",
            err
        );
    }

    #[test]
    fn empty_file() {
        let dir = temp_dir("empty-file");
        let secret = dir.join("empty.txt");
        write_secret(&secret, b"   \n  ");

        let _plain = EnvVar::set("T6_TEST_SECRET", "");
        let _file = EnvVar::set("T6_TEST_SECRET_FILE", secret.to_str().unwrap());

        let res = read_env_or_file("T6_TEST_SECRET").unwrap();
        assert_eq!(res.value.as_deref(), Some(""));
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn rejects_directory() {
        let dir = temp_dir("rejects-dir");

        let _plain = EnvVar::set("T7_TEST_SECRET", "");
        let _file = EnvVar::set("T7_TEST_SECRET_FILE", dir.to_str().unwrap());

        let err = read_env_or_file("T7_TEST_SECRET").unwrap_err();
        assert!(
            err.to_string().contains("not a regular file"),
            "expected 'not a regular file' error, got: {}",
            err
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn world_readable_warning() {
        let dir = temp_dir("world-readable");
        let secret = dir.join("world-readable.txt");
        write_secret(&secret, b"secret");
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&secret, std::fs::Permissions::from_mode(0o644)).unwrap();

        let _plain = EnvVar::set("T8_TEST_SECRET", "");
        let _file = EnvVar::set("T8_TEST_SECRET_FILE", secret.to_str().unwrap());

        let res = read_env_or_file("T8_TEST_SECRET").unwrap();
        assert_eq!(res.value.as_deref(), Some("secret"));
        assert!(
            res.warnings
                .iter()
                .any(|w| matches!(w, Warning::WorldReadable { mode, .. } if mode == "0644")),
            "expected world-readable warning, got {:?}",
            res.warnings
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn restricted_perms_no_warning() {
        let dir = temp_dir("restricted");
        let secret = dir.join("restricted.txt");
        write_secret(&secret, b"secret");
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&secret, std::fs::Permissions::from_mode(0o600)).unwrap();

        let _plain = EnvVar::set("T9_TEST_SECRET", "");
        let _file = EnvVar::set("T9_TEST_SECRET_FILE", secret.to_str().unwrap());

        let res = read_env_or_file("T9_TEST_SECRET").unwrap();
        assert!(res.value.is_some());
        assert!(
            !res.warnings
                .iter()
                .any(|w| matches!(w, Warning::WorldReadable { .. })),
            "should not warn for 0600 file, got {:?}",
            res.warnings
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn file_too_large() {
        let dir = temp_dir("too-large");
        let secret = dir.join("huge.txt");
        // Write maxSecretSize + 1 byte
        let data = vec![0u8; MAX_SECRET_SIZE as usize + 1];
        write_secret(&secret, &data);

        let _plain = EnvVar::set("T10_TEST_SECRET", "");
        let _file = EnvVar::set("T10_TEST_SECRET_FILE", secret.to_str().unwrap());

        let err = read_env_or_file("T10_TEST_SECRET").unwrap_err();
        assert!(
            err.to_string().contains("file too large"),
            "expected 'file too large' error, got: {}",
            err
        );
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn symlink_followed() {
        let dir = temp_dir("symlink");
        let secret = dir.join("real-secret.txt");
        write_secret(&secret, b"symlink-value");
        let link = dir.join("link-secret.txt");
        std::os::unix::fs::symlink(&secret, &link).unwrap();

        let _plain = EnvVar::set("T11_TEST_SECRET", "");
        let _file = EnvVar::set("T11_TEST_SECRET_FILE", link.to_str().unwrap());

        let res = read_env_or_file("T11_TEST_SECRET").unwrap();
        assert_eq!(res.value.as_deref(), Some("symlink-value"));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
