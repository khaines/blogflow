//! Git authentication configuration (port of `internal/gitops/auth.go`).

use blogflow_envfile::read_env_or_file;

use crate::error::GitopsError;

/// Git authentication method.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum AuthMethod {
    /// No authentication (public repos).
    None,
    /// SSH key authentication.
    Ssh,
    /// Token-based authentication (PAT).
    Token,
}

impl AuthMethod {
    /// Human-readable label.
    pub fn as_str(self) -> &'static str {
        match self {
            AuthMethod::Ssh => "ssh",
            AuthMethod::Token => "token",
            AuthMethod::None => "none",
        }
    }
}

/// Git authentication settings derived from environment variables.
#[derive(Debug, Clone)]
pub struct AuthConfig {
    /// Authentication method.
    pub method: AuthMethod,
    /// From `BLOGFLOW_GIT_SSH_KEY`.
    pub ssh_key_path: String,
    /// From `BLOGFLOW_GIT_TOKEN`.
    pub token: String,
}

impl Default for AuthConfig {
    fn default() -> Self {
        AuthConfig {
            method: AuthMethod::None,
            ssh_key_path: String::new(),
            token: String::new(),
        }
    }
}

/// Reads git authentication configuration from environment variables.
/// SSH key first (preferred), then token (supports `_FILE` suffix).
pub fn load_auth_from_env() -> Result<AuthConfig, GitopsError> {
    // Check SSH key first (preferred).
    if let Ok(key_path) = std::env::var("BLOGFLOW_GIT_SSH_KEY") {
        if !key_path.is_empty() {
            let cfg = AuthConfig {
                method: AuthMethod::Ssh,
                ssh_key_path: key_path,
                token: String::new(),
            };
            cfg.validate()?;
            return Ok(cfg);
        }
    }

    // Check token (supports _FILE suffix for mounted secrets).
    let resolution = read_env_or_file("BLOGFLOW_GIT_TOKEN")
        .map_err(|e| GitopsError::msg(format!("gitops: reading git token: {e}")))?;
    if let Some(token) = resolution.value {
        if !token.is_empty() {
            let cfg = AuthConfig {
                method: AuthMethod::Token,
                ssh_key_path: String::new(),
                token,
            };
            cfg.validate()?;
            return Ok(cfg);
        }
    }

    Ok(AuthConfig::default())
}

impl AuthConfig {
    /// Checks the auth configuration is usable (SSH key accessible with
    /// safe permissions, token non-empty).
    pub fn validate(&self) -> Result<(), GitopsError> {
        match self.method {
            AuthMethod::Ssh => {
                if self.ssh_key_path.is_empty() {
                    return Err(GitopsError::msg(
                        "gitops: SSH auth configured but key path is empty",
                    ));
                }
                let meta = std::fs::metadata(&self.ssh_key_path)
                    .map_err(|_| GitopsError::msg("gitops: SSH key not accessible"))?;
                #[cfg(unix)]
                {
                    use std::os::unix::fs::PermissionsExt;
                    let mode = meta.permissions().mode() & 0o077;
                    if mode != 0 {
                        return Err(GitopsError::msg(format!(
                            "gitops: SSH key {} has unsafe permissions; must be 0600 or 0400",
                            self.ssh_key_path
                        )));
                    }
                }
            }
            AuthMethod::Token => {
                if self.token.is_empty() {
                    return Err(GitopsError::msg(
                        "gitops: token auth configured but token is empty",
                    ));
                }
            }
            AuthMethod::None => {}
        }
        Ok(())
    }
}
